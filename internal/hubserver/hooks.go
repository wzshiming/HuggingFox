package hubserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/matrixhub-ai/hfd/pkg/authenticate"
	backendhf "github.com/matrixhub-ai/hfd/pkg/backend/hf"
	"github.com/matrixhub-ai/hfd/pkg/mirror"
	"github.com/matrixhub-ai/hfd/pkg/receive"
	"github.com/matrixhub-ai/hfd/pkg/repository"
	"github.com/matrixhub-ai/hfd/pkg/storage"

	"github.com/wzshiming/HuggingFox/internal/hub"
)

var (
	// Anonymous writes answer 403, as hfd's permission layer did, so git and browsers are not prompted for credentials.
	errAnonymousWrite = fmt.Errorf("writes require authentication: %w", iofs.ErrPermission)
	errReadOnlyMirror = fmt.Errorf("its owner exists on the mirror source, so it is a read-only mirror; create repositories under an owner the source does not have: %w", iofs.ErrPermission)
)

// hooks is the single-operator policy over hfd's hook points, after upstream's default hooks:
// anyone reads, only authenticated callers write, pull-only mirrors stay read-only,
// and a mirror source is pulled before opens at most once per pullTTL.
type hooks struct {
	storage    *storage.Storage
	mirror     *mirror.Mirror
	proxyToken string
	pullTTL    time.Duration
	lastPull   sync.Map
	onChange   func()      // after a push, so cached storage figures refresh
	namespaces *namespaces // which owners a pull mirror takes from its source; nil without one
}

func requireWriter(ctx context.Context) error {
	if authenticate.IsAnonymous(authenticate.IdentityFrom(ctx)) {
		return errAnonymousWrite
	}
	return nil
}

// preOpen admits a repository request; a refused write never reaches the upstream.
func (h *hooks) preOpen(ctx context.Context, repoName string, write bool) error {
	slog.InfoContext(ctx, "Pre-open", "user", authenticate.IdentityFrom(ctx).Name(), "repo", repoName, "write", write)
	if write {
		if err := requireWriter(ctx); err != nil {
			return err
		}
	}
	if h.mirror == nil {
		return nil
	}
	repoPath := repository.ResolvePath(repoName)
	if repoPath == "" {
		return nil
	}
	isMirror, err := h.mirror.IsMirrorSource(ctx, repoName)
	if err != nil || !isMirror {
		return err
	}
	if write {
		if err := h.checkWritable(ctx, repoName); err != nil {
			return err
		}
	}
	if h.pullTTL > 0 {
		if last, ok := h.lastPull.Load(repoPath); ok && time.Since(last.(time.Time)) < h.pullTTL {
			return nil
		}
	}
	if err := h.mirror.PullFromRemote(context.Background(), repoPath, repoName, nil); err != nil {
		return err
	}
	if h.pullTTL > 0 {
		h.lastPull.Store(repoPath, time.Now())
	}
	return nil
}

// authorize is the hub extensions' gate: the same policy as preOpen, without the mirror pull, which hub runs through preOpen.
func (h *hooks) authorize(ctx context.Context, op hub.Operation, name string, _ hub.Context) error {
	if !op.IsUpdate() {
		return nil
	}
	if err := requireWriter(ctx); err != nil {
		return err
	}
	return h.checkWritable(ctx, name)
}

// checkWritable refuses writes to a mirror source that is not also a push destination.
func (h *hooks) checkWritable(ctx context.Context, repoName string) error {
	if h.mirror == nil {
		return nil
	}
	src, err := h.mirror.IsMirrorSource(ctx, repoName)
	if err != nil || !src {
		return err
	}
	dst, err := h.mirror.IsMirrorDestination(ctx, repoName)
	if err != nil || dst {
		return err
	}
	return fmt.Errorf("repository %q: %w", repoName, errReadOnlyMirror)
}

func (h *hooks) preReceive(ctx context.Context, repoName string, updates []receive.RefUpdate) (bool, error) {
	for _, e := range updates {
		slog.InfoContext(ctx, "Pre-receive hook", "user", authenticate.IdentityFrom(ctx).Name(), "repo", repoName, "event", e.String(),
			"ref", e.RefName(), "old", e.OldRev(), "new", e.NewRev())
	}
	return true, nil
}

// postReceive pushes branch and tag changes to the push mirror.
func (h *hooks) postReceive(ctx context.Context, repoName string, updates []receive.RefUpdate) error {
	shouldPush := false
	for _, e := range updates {
		slog.InfoContext(ctx, "Post-receive hook", "user", authenticate.IdentityFrom(ctx).Name(), "repo", repoName, "event", e.String(),
			"ref", e.RefName(), "old", e.OldRev(), "new", e.NewRev())
		shouldPush = shouldPush || branchOrTag(e.RefName())
	}
	if h.onChange != nil {
		h.onChange()
	}
	if h.mirror == nil || !shouldPush {
		return nil
	}
	repoPath := repository.ResolvePath(repoName)
	if repoPath == "" {
		slog.WarnContext(ctx, "Cannot resolve repo path for push mirror", "repo", repoName)
		return nil
	}
	return h.mirror.PushToRemote(context.Background(), repoPath, repoName, nil)
}

func branchOrTag(ref string) bool {
	return strings.HasPrefix(ref, "refs/heads/") || strings.HasPrefix(ref, "refs/tags/")
}

func (h *hooks) gitOutput(ctx context.Context, repoName string) io.Writer {
	return os.Stdout
}

func (h *hooks) syncUserInfo(ctx context.Context, repoName string) (*url.Userinfo, error) {
	if h.proxyToken != "" {
		return url.UserPassword("git", h.proxyToken), nil
	}
	return nil, nil
}

func (h *hooks) mirrorRefFilter(ctx context.Context, repoName string, remoteRefs []string) ([]string, error) {
	var filtered []string
	for _, ref := range remoteRefs {
		if branchOrTag(ref) {
			filtered = append(filtered, ref)
		}
	}
	return filtered, nil
}

// createRepo initializes a bare repository with the default .gitattributes; an existing one is left as is.
func (h *hooks) createRepo(ctx context.Context, repoName string, request backendhf.CreateRepoRequest) ([]receive.RefUpdate, error) {
	if err := requireWriter(ctx); err != nil {
		return nil, err
	}
	if err := h.checkWritable(ctx, repoName); err != nil {
		return nil, err
	}
	user := authenticate.IdentityFrom(ctx)
	slog.InfoContext(ctx, "Create repository", "user", user.Name(), "repo", repoName, "private", request.Private)
	fs := h.storage.RepositoriesFS()
	repoPath := repository.ResolvePath(repoName)
	if repoPath == "" {
		return nil, fmt.Errorf("invalid repository name %q", repoName)
	}
	if repository.IsRepository(fs, repoPath) {
		return nil, nil
	}
	if err := fs.MkdirAll(filepath.Dir(repoPath), 0o755); err != nil {
		return nil, fmt.Errorf("create repository directory: %w", err)
	}
	const defaultBranch = "main"
	repo, err := repository.Init(ctx, fs, repoPath, defaultBranch)
	if err != nil {
		return nil, fmt.Errorf("initialize repository: %w", err)
	}
	commitHash, err := repo.CreateCommit(context.Background(), defaultBranch, "Initial commit", user.Name(), user.Email(), []repository.CommitOperation{{
		Type:    repository.CommitOperationAdd,
		Path:    repository.GitattributesFileName,
		Content: repository.GitattributesText,
	}}, "")
	if err != nil {
		_ = repo.Remove()
		return nil, fmt.Errorf("create initial commit: %w", err)
	}
	if h.namespaces != nil {
		h.namespaces.claim(repoName)
	}
	return []receive.RefUpdate{repo.RefUpdate(receive.ZeroHash, commitHash, "refs/heads/"+defaultBranch)}, nil
}

func (h *hooks) openRepo(repoName string) (*repository.Repository, error) {
	repo, err := repository.Open(h.storage.RepositoriesFS(), repository.ResolvePath(repoName))
	if errors.Is(err, repository.ErrRepositoryNotExists) {
		return nil, fmt.Errorf("repository %q not found: %w", repoName, err)
	}
	if err != nil {
		return nil, fmt.Errorf("open repository %q: %w", repoName, err)
	}
	return repo, nil
}

func (h *hooks) deleteRepo(ctx context.Context, repoName string) error {
	if err := requireWriter(ctx); err != nil {
		return err
	}
	slog.InfoContext(ctx, "Delete repository", "user", authenticate.IdentityFrom(ctx).Name(), "repo", repoName)
	repo, err := h.openRepo(repoName)
	if err != nil {
		return err
	}
	if err := repo.Remove(); err != nil {
		return fmt.Errorf("delete repository %q: %w", repoName, err)
	}
	return nil
}

// newRepoTarget checks a move or duplicate: authenticated, both ends writable, destination free.
func (h *hooks) newRepoTarget(ctx context.Context, fromName, toName string) (*repository.Repository, string, error) {
	if err := requireWriter(ctx); err != nil {
		return nil, "", err
	}
	if err := h.checkWritable(ctx, toName); err != nil {
		return nil, "", err
	}
	repo, err := h.openRepo(fromName)
	if err != nil {
		return nil, "", err
	}
	toPath := repository.ResolvePath(toName)
	if toPath == "" {
		return nil, "", fmt.Errorf("invalid repository name %q", toName)
	}
	if repository.IsRepository(h.storage.RepositoriesFS(), toPath) {
		return nil, "", fmt.Errorf("destination repository %q: %w", toName, repository.ErrRepositoryAlreadyExists)
	}
	return repo, toPath, nil
}

func (h *hooks) moveRepo(ctx context.Context, fromName, toName string) error {
	repo, toPath, err := h.newRepoTarget(ctx, fromName, toName)
	if err != nil {
		return err
	}
	if err := h.checkWritable(ctx, fromName); err != nil {
		return err
	}
	slog.InfoContext(ctx, "Move repository", "user", authenticate.IdentityFrom(ctx).Name(), "from", fromName, "to", toName)
	if err := repo.Move(toPath); err != nil {
		return fmt.Errorf("move repository: %w", err)
	}
	return nil
}

func (h *hooks) duplicateRepo(ctx context.Context, fromName, toName string, request backendhf.DuplicateRepoRequest) error {
	repo, toPath, err := h.newRepoTarget(ctx, fromName, toName)
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "Duplicate repository", "user", authenticate.IdentityFrom(ctx).Name(), "from", fromName, "to", toName)
	if _, err := repo.Duplicate(ctx, toPath); err != nil {
		return fmt.Errorf("duplicate repository: %w", err)
	}
	return nil
}

// updateRepoSettings accepts the payload for a writable repository; private and gated are not enforced.
func (h *hooks) updateRepoSettings(ctx context.Context, repoName string, _ backendhf.RepoSettings) error {
	if err := requireWriter(ctx); err != nil {
		return err
	}
	if err := h.checkWritable(ctx, repoName); err != nil {
		return err
	}
	_, err := h.openRepo(repoName)
	return err
}

// whoami describes the authenticated caller; anonymous callers get 401.
func (h *hooks) whoami(ctx context.Context) (*backendhf.WhoamiResponse, error) {
	user := authenticate.IdentityFrom(ctx)
	if authenticate.IsAnonymous(user) {
		return nil, authenticate.ErrUnauthenticated
	}
	return &backendhf.WhoamiResponse{
		Type:     "user",
		ID:       user.Name(),
		Name:     user.Name(),
		Fullname: user.Name(),
		Email:    user.Email(),
		Orgs:     []any{},
		Auth: backendhf.WhoamiAuth{
			AccessToken: backendhf.WhoamiAccessToken{DisplayName: "token", Role: "write"},
		},
	}, nil
}
