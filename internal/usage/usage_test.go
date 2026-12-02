package usage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/matrixhub-ai/hfd/pkg/repository"
	"github.com/matrixhub-ai/hfd/pkg/storage"
)

type fakeObjects struct {
	mu       sync.Mutex
	stored   map[string]bool
	mirrors  map[string]bool
	unlinked []string
}

func (o *fakeObjects) FileHash(_ context.Context, oid string) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stored[oid] {
		return "xet"
	}
	return ""
}

func (o *fakeObjects) Unlink(_ context.Context, oid string) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	was := o.stored[oid]
	delete(o.stored, oid)
	o.unlinked = append(o.unlinked, oid)
	return was, nil
}

func (o *fakeObjects) IsMirror(_ context.Context, name string) bool { return o.mirrors[name] }

func pointer(oid string, size int) string {
	return "version https://git-lfs.github.com/spec/v1\noid sha256:" + oid + "\nsize " + strconv.Itoa(size) + "\n"
}

func seed(t *testing.T, st *storage.Storage, name string, files map[string]string) {
	t.Helper()
	ctx := context.Background()
	fs := st.RepositoriesFS()
	path := repository.ResolvePath(name)
	if err := fs.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	repo, err := repository.Init(ctx, fs, path, "main")
	if err != nil {
		t.Fatal(err)
	}
	var ops []repository.CommitOperation
	for p, c := range files {
		ops = append(ops, repository.CommitOperation{Type: repository.CommitOperationAdd, Path: p, Content: []byte(c)})
	}
	if _, err := repo.CreateCommit(ctx, "main", "seed", "t", "t@example.com", ops, ""); err != nil {
		t.Fatal(err)
	}
}

var (
	a, b, c, d = strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64)
)

func setup(t *testing.T) (*Scanner, *fakeObjects) {
	st, err := storage.NewStorage(storage.WithRootDir(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	seed(t, st, "org/big", map[string]string{"README.md": "# big\n", "w1.bin": pointer(a, 1000), "w2.bin": pointer(b, 500), "dup.bin": pointer(a, 1000)})
	seed(t, st, "org/small", map[string]string{"shared.bin": pointer(b, 500)})
	seed(t, st, "datasets/other/data", map[string]string{"x.parquet": pointer(c, 300), "y.parquet": pointer(d, 200)})
	objects := &fakeObjects{stored: map[string]bool{a: true, b: true, c: true}, mirrors: map[string]bool{"org/big": true, "datasets/other/data": true}}
	return NewScanner(st.RepositoriesFS(), objects, time.Minute), objects
}

func TestReportRanksReposAndOrgs(t *testing.T) {
	s, _ := setup(t)
	r, err := s.Report(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, repo := range r.Repos {
		ids = append(ids, repo.Type+":"+repo.ID)
	}
	if !slices.Equal(ids, []string{"model:org/big", "model:org/small", "dataset:other/data"}) && !slices.Equal(ids, []string{"model:org/big", "dataset:other/data", "model:org/small"}) {
		t.Errorf("order %v", ids)
	}
	big := r.Repos[0]
	if big.LFS != (Count{2, 1500}) || big.Stored != (Count{2, 1500}) || big.Exclusive != 1000 || !big.Mirror || big.Git <= 0 {
		t.Errorf("big %+v", big)
	}
	var data Repo
	for _, repo := range r.Repos {
		if repo.ID == "other/data" {
			data = repo
		}
	}
	if data.LFS != (Count{2, 500}) || data.Stored != (Count{1, 300}) || data.Exclusive != 300 {
		t.Errorf("dataset %+v", data)
	}
	if len(r.Orgs) != 2 || r.Orgs[0].Name != "org" || r.Orgs[0].Repos != 2 || r.Orgs[0].Stored.Bytes != 2000 || r.Orgs[0].Exclusive != 1000 {
		t.Errorf("orgs %+v", r.Orgs)
	}
	again, _ := s.Report(t.Context())
	if again != r {
		t.Error("report not cached")
	}
}

func TestEvictDropsOnlyExclusiveStoredObjectsOfMirrors(t *testing.T) {
	s, objects := setup(t)
	if _, err := s.Evict(t.Context(), "model", "org/small"); err != ErrNotMirror {
		t.Errorf("evicted a local repository: %v", err)
	}
	out, err := s.Evict(t.Context(), "model", "org/big")
	if err != nil || out.Unlinked != (Count{1, 1000}) {
		t.Fatalf("evict %+v %v", out, err)
	}
	if !slices.Equal(objects.unlinked, []string{a}) || !objects.stored[b] {
		t.Errorf("unlinked %v, b stored %v", objects.unlinked, objects.stored[b])
	}
	r, _ := s.Report(t.Context())
	if r.Repos[0].ID == "org/big" && r.Repos[0].Stored.Bytes != 500 {
		t.Errorf("report not refreshed: %+v", r.Repos[0])
	}
}

func TestHandler(t *testing.T) {
	s, _ := setup(t)
	allow := true
	h := s.Handler(func(w http.ResponseWriter, r *http.Request) bool {
		if !allow {
			http.Error(w, "no", http.StatusUnauthorized)
		}
		return allow
	}, http.NotFoundHandler())
	get := func(method, target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
		return rec
	}
	var repo Repo
	rec := get(http.MethodGet, "/api/datasets/other/data/storage")
	if err := json.Unmarshal(rec.Body.Bytes(), &repo); err != nil || repo.Type != "dataset" || repo.LFS.Bytes != 500 || repo.Stored.Bytes != 300 {
		t.Errorf("repo storage %d %s", rec.Code, rec.Body)
	}
	if rec := get(http.MethodGet, "/api/models/org/missing/storage"); rec.Code != http.StatusNotFound {
		t.Errorf("missing repo: %d", rec.Code)
	}
	if rec := get(http.MethodGet, "/api/hub/storage"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"orgs"`) {
		t.Errorf("report %d %s", rec.Code, rec.Body)
	}
	if rec := get(http.MethodPost, "/api/hub/storage/model/org/small/evict"); rec.Code != http.StatusConflict {
		t.Errorf("evict local: %d", rec.Code)
	}
	if rec := get(http.MethodPost, "/api/hub/storage/dataset/other/data/evict"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"bytes":300`) {
		t.Errorf("evict mirror: %d %s", rec.Code, rec.Body)
	}
	allow = false
	if rec := get(http.MethodGet, "/api/hub/storage"); rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthorized report: %d", rec.Code)
	}
	if rec := get(http.MethodGet, "/api/models/org/big/storage"); rec.Code != http.StatusOK {
		t.Errorf("repo storage is public: %d", rec.Code)
	}
}
