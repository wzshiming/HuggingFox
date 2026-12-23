package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/matrixhub-ai/hfd/pkg/authenticate"
	backendinternalapi "github.com/matrixhub-ai/hfd/pkg/backend/internalapi"
	"github.com/matrixhub-ai/hfd/pkg/gc"
	"github.com/matrixhub-ai/hfd/pkg/gc/xetstore"
	"github.com/matrixhub-ai/hfd/pkg/mirror"
	"github.com/matrixhub-ai/hfd/pkg/repository"
	"github.com/matrixhub-ai/hfd/pkg/storage"
	xetclient "github.com/wzshiming/xet/client"
	xetmirror "github.com/wzshiming/xet/mirror"
	"github.com/wzshiming/xet/mirror/spool"

	"github.com/wzshiming/HuggingFox/internal/downloads"
	"github.com/wzshiming/HuggingFox/internal/hub"
	"github.com/wzshiming/HuggingFox/internal/usage"
)

// objects adapts the mirror and Xet storage to the usage report and the download queue.
type objects struct {
	m  *mirror.Mirror
	st *storage.Storage
}

func (o objects) FileHash(ctx context.Context, oid string) string { return o.m.FileHash(ctx, oid) }

func (o objects) PutObject(ctx context.Context, oid string, r io.Reader, size int64) error {
	return o.m.PutObject(ctx, oid, r, size)
}

func (o objects) Unlink(ctx context.Context, oid string) (bool, error) {
	if !sha256Hex.MatchString(oid) {
		return false, fmt.Errorf("invalid oid %q", oid)
	}
	return o.st.XETStorage().DeleteSHA256IndexEntry(ctx, oid)
}

func (o objects) IsMirror(ctx context.Context, repoName string) bool {
	src, err := o.m.IsMirrorSource(ctx, repoName)
	return err == nil && src
}

// upstream builds requests for files at the pull mirror's source.
type upstream struct {
	base, token string
}

func (u upstream) Request(ctx context.Context, repo, commit, path string) (*http.Request, error) {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.base+"/"+repo+"/resolve/"+url.PathEscape(commit)+"/"+strings.Join(parts, "/"), nil)
	if err != nil {
		return nil, err
	}
	if u.token != "" {
		req.Header.Set("Authorization", "Bearer "+u.token)
	}
	return req, nil
}

// engineSpool lists the mirror's own downloads in flight off its spool (see spooledBytes).
type engineSpool struct{ dir string }

func (e engineSpool) Spooled() map[string]int64 {
	out := map[string]int64{}
	entries, err := os.ReadDir(e.dir)
	if err != nil {
		return out
	}
	for _, ent := range entries {
		name, ok := strings.CutSuffix(ent.Name(), ".spool")
		if !ok || len(name) < 65 || name[len(name)-65] != '-' {
			continue
		}
		oid := name[len(name)-64:]
		if !sha256Hex.MatchString(oid) {
			continue
		}
		if fi, err := ent.Info(); err == nil {
			out[oid] = max(out[oid], fi.Size())
		}
	}
	return out
}

type lfsFile struct {
	repo, path string
	size       int64
}

// oidIndex names LFS objects by the mirrored repositories' default branches, rebuilt at most every ttl.
type oidIndex struct {
	st      *storage.Storage
	objects objects
	ttl     time.Duration

	mu    sync.Mutex
	built time.Time
	files map[string]lfsFile
}

func (x *oidIndex) lookup(ctx context.Context, oid string) (string, string, int64, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	f, ok := x.files[oid]
	if !ok && time.Since(x.built) > x.ttl {
		x.files, x.built = map[string]lfsFile{}, time.Now()
		for _, dir := range []string{"models", "datasets", "spaces"} {
			refs, _ := hub.ListRepos(ctx, x.st.RepositoriesFS(), dir)
			for _, ref := range refs {
				name := ref.ID
				if dir != "models" {
					name = dir + "/" + ref.ID
				}
				if !x.objects.IsMirror(ctx, name) {
					continue
				}
				files, _, err := lfsFiles(x.st, name, "")
				if err != nil {
					continue
				}
				for _, it := range files {
					if _, seen := x.files[it.OID]; !seen {
						x.files[it.OID] = lfsFile{repo: name, path: it.Path, size: it.Size}
					}
				}
			}
		}
		f, ok = x.files[oid]
	}
	return f.repo, f.path, f.size, ok
}

// lfsFiles lists the LFS files of a repository at rev (default branch when empty).
func lfsFiles(st *storage.Storage, name, rev string) ([]downloads.Item, string, error) {
	repo, err := repository.Open(st.RepositoriesFS(), repository.ResolvePath(name))
	if err != nil {
		return nil, "", err
	}
	hash, err := repo.ResolveRevision(rev)
	if err != nil {
		return nil, "", err
	}
	entries, err := repo.Tree(hash, "", &repository.TreeOptions{Recursive: true})
	if err != nil {
		return nil, "", err
	}
	var out []downloads.Item
	for _, e := range entries {
		if e.Type() != repository.EntryTypeFile {
			continue
		}
		blob, err := e.Blob()
		if err != nil {
			continue
		}
		if ptr, _ := blob.LFSPointer(); ptr != nil {
			out = append(out, downloads.Item{Repo: name, Commit: hash, Path: e.Path(), OID: ptr.OID(), Size: ptr.Size()})
		}
	}
	return out, hash, nil
}

// expand resolves an enqueue request to the pending LFS files of a pull-mirrored repository.
func expand(st *storage.Storage, o objects, h *hooks) func(context.Context, downloads.EnqueueRequest) ([]downloads.Item, error) {
	return func(ctx context.Context, req downloads.EnqueueRequest) ([]downloads.Item, error) {
		ns, name, _ := strings.Cut(req.ID, "/")
		if !validID(ns, name) || (req.Type != "model" && req.Type != "dataset" && req.Type != "space") {
			return nil, &downloads.StatusError{Status: http.StatusBadRequest, Err: errors.New("invalid repository")}
		}
		repoName := usage.StorageName(req.Type, req.ID)
		if !o.IsMirror(ctx, repoName) {
			return nil, &downloads.StatusError{Status: http.StatusConflict, Err: fmt.Errorf("%s is not pulled from a mirror source", req.ID)}
		}
		if err := h.preOpen(ctx, repoName, false); err != nil {
			return nil, &downloads.StatusError{Status: http.StatusBadGateway, Err: err}
		}
		files, _, err := lfsFiles(st, repoName, req.Revision)
		if errors.Is(err, repository.ErrRepositoryNotExists) {
			return nil, &downloads.StatusError{Status: http.StatusNotFound, Err: fmt.Errorf("%s not found", req.ID)}
		}
		if err != nil {
			return nil, &downloads.StatusError{Status: http.StatusNotFound, Err: err}
		}
		if len(req.Paths) > 0 {
			files = slices.DeleteFunc(files, func(it downloads.Item) bool {
				return !slices.ContainsFunc(req.Paths, func(p string) bool {
					p = strings.Trim(p, "/")
					return it.Path == p || strings.HasPrefix(it.Path, p+"/")
				})
			})
		}
		return slices.DeleteFunc(files, func(it downloads.Item) bool { return o.FileHash(ctx, it.OID) != "" }), nil
	}
}

func validID(ns, name string) bool {
	ok := func(s string) bool { return s != "" && s != "." && s != ".." && !strings.Contains(s, "/") }
	return ok(ns) && ok(name)
}

// operatorOnly refuses anonymous callers on the management routes; the internal API has no checks of its own.
func operatorOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (strings.HasPrefix(r.URL.Path, "/api/hub/") || strings.HasPrefix(r.URL.Path, "/internal/")) &&
			authenticate.IsAnonymous(authenticate.IdentityFrom(r.Context())) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "sign in to manage the hub"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// management holds the operator features: storage report and eviction, the download queue and hfd's GC.
type management struct {
	usage     *usage.Scanner
	downloads *downloads.Manager // nil without a pull mirror
	internal  []backendinternalapi.Option
	expand    func(context.Context, downloads.EnqueueRequest) ([]downloads.Item, error)
	index     *oidIndex
	cache     *xetclient.Cache
	cacheCap  int64
}

func newManagement(cfg Config, st *storage.Storage, m *mirror.Mirror, sp *spool.Spool, engine *xetmirror.Mirror, cache *xetclient.Cache, h *hooks) (*management, error) {
	o := objects{m: m, st: st}
	mg := &management{
		cache:    cache,
		cacheCap: cfg.ProxyDownloadCacheSize,
		usage:    usage.NewScanner(st.RepositoriesFS(), o, time.Minute),
		internal: []backendinternalapi.Option{
			backendinternalapi.WithGC(gc.NewGC(st.RepositoriesFS(), xetstore.New(st.XETStorage()))),
			backendinternalapi.WithStorage(st.XETStorage()),
			backendinternalapi.WithSpool(sp),
			backendinternalapi.WithGCGrace(time.Hour),
		},
		expand: expand(st, o, h),
		index:  &oidIndex{st: st, objects: o, ttl: 30 * time.Second},
	}
	if engine != nil {
		mg.internal = append(mg.internal, backendinternalapi.WithMirror(engine))
	}
	if base := strings.TrimSuffix(cfg.PullMirrorURL, "/"); base != "" {
		dl, err := downloads.New(downloads.Config{Dir: filepath.Join(cfg.DataDir, "downloads"), Concurrency: cfg.DownloadsConcurrency, OnStored: mg.usage.Invalidate},
			o, upstream{base: base, token: cfg.ProxyToken}, engineSpool{dir: st.XETSpoolDir()})
		if err != nil {
			return nil, err
		}
		mg.downloads = dl
	}
	return mg, nil
}

// queued returns the bytes the download queue holds of an object; nil-safe.
func (mg *management) queued(oid string) int64 {
	if mg == nil || mg.downloads == nil {
		return 0
	}
	n, _ := mg.downloads.Downloaded(oid)
	return n
}

// cacheHandler reports the mirror's chunk cache of upstream downloads: LRU-evicted past its cap, not
// part of the Xet store, so GC does not touch it.
func (mg *management) cacheHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/hub/storage/cache" || r.Method != http.MethodGet {
			next.ServeHTTP(w, r)
			return
		}
		out := map[string]any{"count": 0, "bytes": 0, "limit": mg.cacheCap}
		if mg.cache != nil {
			u, err := mg.cache.Usage(r.Context())
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			out["count"], out["bytes"] = u.Download.Count, u.Download.Bytes
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(out)
	})
}

// handler serves the management routes behind operatorOnly, ahead of next.
func (mg *management) handler(next http.Handler) http.Handler {
	if mg.downloads != nil {
		next = mg.downloads.Handler(downloads.HandlerOptions{Expand: mg.expand, Name: mg.index.lookup, Next: next})
	}
	next = mg.usage.Handler(func(http.ResponseWriter, *http.Request) bool { return true }, mg.cacheHandler(next))
	next = backendinternalapi.NewHandler(append(slices.Clone(mg.internal), backendinternalapi.WithNext(next))...)
	return operatorOnly(next)
}
