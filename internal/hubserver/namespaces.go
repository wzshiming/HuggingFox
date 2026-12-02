package hubserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// namespaces decides, per owner, whether a pull mirror's repositories come from the source:
// an owner (user or organization) that exists at the source is mirrored, read-only; any other is a
// local namespace where repositories are created and written here.
//
// A source owner is remembered for good, and so is a local owner once a repository was created in it,
// so neither flips later (an organization registered at the source afterwards keeps its local
// repositories). An owner that is merely absent is remembered for negativeTTL, so it can still appear.
type namespaces struct {
	base, token string
	client      *http.Client
	file        string
	negativeTTL time.Duration
	// existsLocally reports whether a repository is on disk; one under a source owner that the source
	// lacks was created here before the mirror was enabled, and stays local.
	existsLocally func(repoName string) bool

	saveMu   sync.Mutex // serializes file writes
	mu       sync.Mutex
	saved    map[string]string // owner, or "repo:" + repository -> "source" | "local"
	absent   map[string]time.Time
	inflight map[string]*nsLookup
}

type nsLookup struct {
	done   chan struct{}
	source bool
	err    error
}

const (
	nsSource = "source"
	nsLocal  = "local"
)

func newNamespaces(base, token, file string) (*namespaces, error) {
	n := &namespaces{
		base: base, token: token, file: file, negativeTTL: 10 * time.Minute,
		client:   &http.Client{Timeout: 15 * time.Second},
		saved:    map[string]string{},
		absent:   map[string]time.Time{},
		inflight: map[string]*nsLookup{},
	}
	data, err := os.ReadFile(file)
	switch {
	case os.IsNotExist(err):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, &n.saved); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
	}
	return n, nil
}

// owner returns the namespace of a storage name: owner/name, datasets/owner/name, spaces/owner/name.
func owner(repoName string) string {
	parts := strings.Split(strings.Trim(repoName, "/"), "/")
	if len(parts) == 3 && (parts[0] == "datasets" || parts[0] == "spaces" || parts[0] == "kernels") {
		return parts[1]
	}
	return parts[0]
}

// fromSource reports whether repoName comes from the mirror source: its owner exists there, and it is
// not a repository created here before the mirror was enabled.
func (n *namespaces) fromSource(ctx context.Context, repoName string) (bool, error) {
	src, err := n.ownerFromSource(ctx, repoName)
	if err != nil || !src || n.existsLocally == nil || !n.existsLocally(repoName) {
		return src, err
	}
	key := "repo:" + strings.Trim(repoName, "/")
	n.mu.Lock()
	v, decided := n.saved[key]
	n.mu.Unlock()
	if decided {
		return v == nsSource, nil
	}
	upstream, err := n.repoAtSource(ctx, repoName)
	if err != nil {
		return false, err
	}
	n.mu.Lock()
	n.saved[key] = map[bool]string{true: nsSource, false: nsLocal}[upstream]
	n.mu.Unlock()
	n.save()
	return upstream, nil
}

// repoAtSource asks the source for a repository; huggingface.co answers 401 or 404 for one it lacks.
func (n *namespaces) repoAtSource(ctx context.Context, repoName string) (bool, error) {
	path := "models/" + strings.Trim(repoName, "/")
	for _, kind := range []string{"datasets", "spaces"} {
		if rest, ok := strings.CutPrefix(strings.Trim(repoName, "/"), kind+"/"); ok {
			path = kind + "/" + rest
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.base+"/api/"+path, nil)
	if err != nil {
		return false, err
	}
	if n.token != "" {
		req.Header.Set("Authorization", "Bearer "+n.token)
	}
	res, err := n.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("ask the mirror source about %s: %w", repoName, err)
	}
	res.Body.Close()
	switch {
	case res.StatusCode < 300:
		return true, nil
	case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusUnauthorized:
		return false, nil
	}
	return false, fmt.Errorf("ask the mirror source about %s: %s", repoName, res.Status)
}

// ownerFromSource reports whether repoName's owner exists at the mirror source.
func (n *namespaces) ownerFromSource(ctx context.Context, repoName string) (bool, error) {
	ns := owner(repoName)
	if ns == "" {
		return false, nil
	}
	n.mu.Lock()
	if v, ok := n.saved[ns]; ok {
		n.mu.Unlock()
		return v == nsSource, nil
	}
	if at, ok := n.absent[ns]; ok && time.Since(at) < n.negativeTTL {
		n.mu.Unlock()
		return false, nil
	}
	l, waiting := n.inflight[ns]
	if !waiting {
		l = &nsLookup{done: make(chan struct{})}
		n.inflight[ns] = l
	}
	n.mu.Unlock()
	if waiting {
		select {
		case <-l.done:
			return l.source, l.err
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}

	l.source, l.err = n.lookup(ctx, ns)
	n.mu.Lock()
	delete(n.inflight, ns)
	switch {
	case l.err != nil:
	case l.source:
		n.saved[ns] = nsSource
	default:
		n.absent[ns] = time.Now()
	}
	n.mu.Unlock()
	close(l.done)
	if l.err == nil && l.source {
		n.save()
	}
	return l.source, l.err
}

// lookup asks the source whether ns is a user or an organization there.
func (n *namespaces) lookup(ctx context.Context, ns string) (bool, error) {
	for _, kind := range []string{"users", "organizations"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.base+"/api/"+kind+"/"+url.PathEscape(ns)+"/overview", nil)
		if err != nil {
			return false, err
		}
		if n.token != "" {
			req.Header.Set("Authorization", "Bearer "+n.token)
		}
		res, err := n.client.Do(req)
		if err != nil {
			return false, fmt.Errorf("ask the mirror source about %q: %w", ns, err)
		}
		res.Body.Close()
		switch {
		case res.StatusCode < 300: // redirects are followed: a renamed user still exists
			return true, nil
		case res.StatusCode == http.StatusNotFound:
		default:
			return false, fmt.Errorf("ask the mirror source about %q: %s", ns, res.Status)
		}
	}
	return false, nil
}

// claim records an owner as local for good, once a repository was created in it.
func (n *namespaces) claim(repoName string) {
	ns := owner(repoName)
	n.mu.Lock()
	if _, ok := n.saved[ns]; ok || ns == "" {
		n.mu.Unlock()
		return
	}
	n.saved[ns] = nsLocal
	delete(n.absent, ns)
	n.mu.Unlock()
	n.save()
}

func (n *namespaces) save() {
	n.saveMu.Lock()
	defer n.saveMu.Unlock()
	n.mu.Lock()
	data, err := json.MarshalIndent(n.saved, "", "  ")
	n.mu.Unlock()
	if err != nil {
		return
	}
	tmp := n.file + ".tmp"
	if err := os.MkdirAll(filepath.Dir(n.file), 0o755); err == nil {
		if err := os.WriteFile(tmp, data, 0o644); err == nil {
			_ = os.Rename(tmp, n.file)
		}
	}
}

// explainSourceOwners refuses creating a repository under an owner the mirror source has, saying why;
// hfd answers such a refusal with a bare "permission denied".
func (n *namespaces) explainSourceOwners(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/repos/create" {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var req struct{ Type, Name, Organization string }
		if json.Unmarshal(body, &req) != nil || req.Name == "" {
			next.ServeHTTP(w, r)
			return
		}
		org, name := req.Organization, req.Name
		if org == "" {
			org, name, _ = strings.Cut(req.Name, "/")
		}
		repoName := org + "/" + name
		switch req.Type {
		case "dataset":
			repoName = "datasets/" + repoName
		case "space":
			repoName = "spaces/" + repoName
		}
		if src, err := n.fromSource(r.Context(), repoName); err == nil && src {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf(
				"%s exists on the mirror source, so its repositories are read-only mirrors; create the repository under an owner the source does not have", org)})
			return
		}
		next.ServeHTTP(w, r)
	})
}
