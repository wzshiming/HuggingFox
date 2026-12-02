package spaces

import (
	"archive/tar"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// handlerTransport serves requests from an in-process handler, streaming the body through a pipe.
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	pr, pw := io.Pipe()
	w := &pipeWriter{header: http.Header{}, pw: pw, ready: make(chan struct{})}
	go func() {
		defer func() {
			w.WriteHeader(http.StatusOK)
			pw.Close()
		}()
		t.h.ServeHTTP(w, req)
	}()
	select {
	case <-w.ready:
	case <-req.Context().Done():
		pr.CloseWithError(req.Context().Err())
		return nil, req.Context().Err()
	}
	return &http.Response{StatusCode: w.status, Header: w.sent, Body: pr, Request: req, ContentLength: -1}, nil
}

type pipeWriter struct {
	header http.Header
	sent   http.Header
	status int
	pw     *io.PipeWriter
	ready  chan struct{}
}

func (w *pipeWriter) Header() http.Header { return w.header }

func (w *pipeWriter) WriteHeader(status int) {
	if w.sent != nil {
		return
	}
	w.status, w.sent = status, w.header.Clone()
	close(w.ready)
}

func (w *pipeWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.pw.Write(p)
}

// hubClient reads repositories through the hub's own HTTP API, so mirrors pull and LFS resolves as for any client.
type hubClient struct {
	client *http.Client
}

func newHubClient(h http.Handler) *hubClient {
	return &hubClient{client: &http.Client{Transport: handlerTransport{h}}}
}

func (c *hubClient) get(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://hub"+path, nil)
	if err != nil {
		return nil, err
	}
	res, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
		res.Body.Close()
		return nil, &hubError{Status: res.StatusCode, Path: path, Body: strings.TrimSpace(string(body))}
	}
	return res, nil
}

type hubError struct {
	Status int
	Path   string
	Body   string
}

func (e *hubError) Error() string { return fmt.Sprintf("GET %s: %d %s", e.Path, e.Status, e.Body) }

func (c *hubClient) getJSON(ctx context.Context, path string, out any) error {
	res, err := c.get(ctx, path)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return json.NewDecoder(res.Body).Decode(out)
}

func escapeID(id string) string {
	ns, name, _ := strings.Cut(id, "/")
	return url.PathEscape(ns) + "/" + url.PathEscape(name)
}

// revision returns the commit a repository's ref points at.
func (c *hubClient) revision(ctx context.Context, repoType, id, ref string) (string, error) {
	var info struct{ SHA string }
	if err := c.getJSON(ctx, "/api/"+repoType+"/"+escapeID(id)+"/revision/"+url.PathEscape(ref), &info); err != nil {
		return "", err
	}
	if info.SHA == "" {
		return "", fmt.Errorf("%s %s has no commit", repoType, id)
	}
	return info.SHA, nil
}

type treeEntry struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	LFS  *struct {
		Size int64 `json:"size"`
	} `json:"lfs"`
}

// download writes every file of the Space at sha under dir and returns their paths.
func (c *hubClient) download(ctx context.Context, id, sha, dir string) ([]string, error) {
	var entries []treeEntry
	if err := c.getJSON(ctx, "/api/spaces/"+escapeID(id)+"/tree/"+sha+"?recursive=true", &entries); err != nil {
		return nil, err
	}
	// The whole listing is checked before anything is written.
	var files []string
	for _, e := range entries {
		if e.Type != "file" {
			continue
		}
		clean := filepath.Clean(filepath.FromSlash(e.Path))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
			return nil, fmt.Errorf("unsafe path %q", e.Path)
		}
		files = append(files, e.Path)
	}
	for _, f := range files {
		dst := filepath.Join(dir, filepath.Clean(filepath.FromSlash(f)))
		if err := c.downloadFile(ctx, "/spaces/"+escapeID(id)+"/resolve/"+sha+"/"+escapePath(f), dst); err != nil {
			return nil, err
		}
	}
	return files, nil
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

func (c *hubClient) downloadFile(ctx context.Context, path, dst string) error {
	res, err := c.get(ctx, path)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, res.Body); err != nil {
		f.Close()
		return fmt.Errorf("download %s: %w", path, err)
	}
	return f.Close()
}

// tarDir streams dir as a tar archive, plus extra files given by name and content.
func tarDir(w io.Writer, dir string, extra map[string][]byte) error {
	tw := tar.NewWriter(w)
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || path == dir {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if _, ok := extra[filepath.ToSlash(rel)]; ok {
			return nil
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(tw, f)
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	names := make([]string, 0, len(extra))
	for name := range extra {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(extra[name]))}); err != nil {
			return err
		}
		if _, err := tw.Write(extra[name]); err != nil {
			return err
		}
	}
	return tw.Close()
}

// Mount is a repository mounted read-only into a Space container.
type Mount struct {
	Type     string `json:"type"` // models or datasets
	ID       string `json:"id"`
	Revision string `json:"revision"`
}

var (
	repoLiteral    = regexp.MustCompile(`["']([A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*)["']`)
	datasetLiteral = regexp.MustCompile(`load_dataset\(\s*["']([A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*)["']`)
	idPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

const maxMounts = 8

// discoverMounts lists the repositories a Space uses: those named in its card, then "namespace/name"
// literals in its Python sources that resolve on the hub, the way Spaces infers linked models.
func (c *hubClient) discoverMounts(ctx context.Context, card Card, dir string, files []string) []Mount {
	type candidate struct{ repoType, id string }
	var candidates []candidate
	seen := map[candidate]bool{}
	add := func(repoType, id string) {
		k := candidate{repoType, id}
		if idPattern.MatchString(id) && !seen[k] {
			seen[k] = true
			candidates = append(candidates, k)
		}
	}
	for _, id := range card.Models {
		add("models", id)
	}
	for _, id := range card.Datasets {
		add("datasets", id)
	}
	for _, f := range files {
		if !strings.HasSuffix(f, ".py") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
		if err != nil || len(src) > 1<<20 {
			continue
		}
		for _, m := range datasetLiteral.FindAllSubmatch(src, -1) {
			add("datasets", string(m[1]))
		}
		for _, m := range repoLiteral.FindAllSubmatch(src, -1) {
			if id := string(m[1]); !seen[candidate{"datasets", id}] && !looksLikePath(id) {
				add("models", id)
			}
		}
	}
	var mounts []Mount
	for _, k := range candidates {
		if len(mounts) == maxMounts {
			break
		}
		sha, err := c.revision(ctx, k.repoType, k.id, "main")
		if err != nil {
			continue
		}
		mounts = append(mounts, Mount{Type: k.repoType, ID: k.id, Revision: sha})
	}
	return mounts
}

// looksLikePath skips literals such as "text/plain" or "images/cat.png" before asking the hub.
func looksLikePath(id string) bool {
	_, name, _ := strings.Cut(id, "/")
	for _, ext := range []string{".png", ".jpg", ".jpeg", ".gif", ".txt", ".json", ".csv", ".py", ".md", ".html", ".wav", ".mp3", ".mp4", ".pt", ".bin", ".safetensors", ".onnx"} {
		if strings.HasSuffix(strings.ToLower(name), ext) {
			return true
		}
	}
	ns, _, _ := strings.Cut(id, "/")
	switch strings.ToLower(ns) {
	case "text", "image", "audio", "video", "application", "multipart", "http:", "https:":
		return true
	}
	return false
}
