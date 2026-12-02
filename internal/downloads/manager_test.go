package downloads

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeStore struct {
	mu     sync.Mutex
	stored map[string][]byte
	fail   error
}

func (s *fakeStore) FileHash(_ context.Context, oid string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.stored[oid]; ok {
		return "xet-" + oid[:8]
	}
	return ""
}

func (s *fakeStore) PutObject(_ context.Context, oid string, r io.Reader, size int64) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != oid || int64(len(data)) != size {
		return fmt.Errorf("content does not match %s", oid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	s.stored[oid] = data
	return nil
}

// source serves files with Range support; each file streams in chunks gated by its own channel when gated.
type source struct {
	srv    *httptest.Server
	mu     sync.Mutex
	files  map[string][]byte
	gates  map[string]chan struct{}
	ranges []string
	hits   atomic.Int32
	active atomic.Int32 // handlers still serving
}

func newSource(t *testing.T) *source {
	s := &source{files: map[string][]byte{}, gates: map[string]chan struct{}{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		s.active.Add(1)
		defer s.active.Add(-1)
		if r.Header.Get("Authorization") != "Bearer pt" {
			http.Error(w, "no token", http.StatusUnauthorized)
			return
		}
		s.mu.Lock()
		data, ok := s.files[r.URL.Path]
		gate := s.gates[r.URL.Path]
		s.ranges = append(s.ranges, r.URL.Path+" "+r.Header.Get("Range"))
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		start := 0
		if rg := r.Header.Get("Range"); rg != "" {
			start, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
			w.WriteHeader(http.StatusPartialContent)
		}
		for i := start; i < len(data); i += 1024 {
			if gate != nil {
				select {
				case <-gate:
				case <-r.Context().Done():
					return
				}
			}
			w.Write(data[i:min(i+1024, len(data))])
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *source) add(path string, data []byte, gated bool) Item {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files["/"+path] = data
	if gated {
		s.gates["/"+path] = make(chan struct{})
	}
	sum := sha256.Sum256(data)
	repo, file, _ := strings.Cut(path, "/resolve/c1/")
	return Item{Repo: repo, Commit: "c1", Path: file, OID: hex.EncodeToString(sum[:]), Size: int64(len(data))}
}

// release lets n chunks of a gated file through.
func (s *source) release(path string, n int) {
	s.mu.Lock()
	gate := s.gates["/"+path]
	s.mu.Unlock()
	for range n {
		gate <- struct{}{}
	}
}

func (s *source) Request(ctx context.Context, repo, commit, path string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.srv.URL+"/"+repo+"/resolve/"+commit+"/"+path, nil)
	if err == nil {
		req.Header.Set("Authorization", "Bearer pt")
	}
	return req, err
}

type fakeEngine struct {
	mu sync.Mutex
	m  map[string]int64
}

func (e *fakeEngine) Spooled() map[string]int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[string]int64{}
	for k, v := range e.m {
		out[k] = v
	}
	return out
}

func blob(n int, seed byte) []byte { return bytes.Repeat([]byte{seed}, n) }

func newManager(t *testing.T, dir string, src *source, store *fakeStore, engine Engine, concurrency int) *Manager {
	t.Helper()
	m, err := New(Config{Dir: dir, Concurrency: concurrency, Tick: 10 * time.Millisecond}, store, src, engine)
	if err != nil {
		t.Fatal(err)
	}
	m.Start(context.Background())
	t.Cleanup(m.Close)
	return m
}

func job(m *Manager, id string) Job {
	for _, j := range m.Snapshot().Jobs {
		if j.ID == id {
			return j
		}
	}
	return Job{}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestQueueRunsInOrderWithinConcurrencyAndStores(t *testing.T) {
	src := newSource(t)
	store := &fakeStore{stored: map[string][]byte{}}
	a := src.add("org/m/resolve/c1/a.bin", blob(4096, 'a'), true)
	b := src.add("org/m/resolve/c1/b.bin", blob(4096, 'b'), true)
	c := src.add("datasets/org/d/resolve/c1/c.bin", blob(2048, 'c'), false)
	m := newManager(t, t.TempDir(), src, store, nil, 1)
	added, err := m.Add(t.Context(), []Item{a, b, c, a})
	if err != nil || len(added) != 3 {
		t.Fatalf("added %v %v", added, err)
	}
	// c jumps the queue but a already runs in the only slot.
	waitFor(t, "a running", func() bool { return job(m, added[0].ID).State == Running })
	if err := m.Move(added[2].ID, "top"); err != nil {
		t.Fatal(err)
	}
	if job(m, added[2].ID).State != Queued || job(m, added[1].ID).State != Queued {
		t.Errorf("concurrency 1 started more: %+v", m.Snapshot().Jobs)
	}
	src.release("org/m/resolve/c1/a.bin", 4)
	waitFor(t, "a stored", func() bool { return job(m, added[0].ID).State == Done })
	waitFor(t, "c stored", func() bool { return job(m, added[2].ID).State == Done })
	waitFor(t, "b running after c", func() bool { return job(m, added[1].ID).State == Running })
	src.release("org/m/resolve/c1/b.bin", 4)
	waitFor(t, "b stored", func() bool { return job(m, added[1].ID).State == Done })
	if store.FileHash(t.Context(), c.OID) == "" || job(m, added[2].ID).Downloaded != 2048 {
		t.Errorf("c not stored: %+v", job(m, added[2].ID))
	}
	if again, _ := m.Add(t.Context(), []Item{a}); len(again) != 0 {
		t.Errorf("stored object queued again: %v", again)
	}
	m.ClearFinished()
	if n := len(m.Snapshot().Jobs); n != 0 {
		t.Errorf("%d jobs after clear", n)
	}
}

func TestPauseKeepsPartialAndResumeContinuesWithRange(t *testing.T) {
	src := newSource(t)
	store := &fakeStore{stored: map[string][]byte{}}
	data := append(blob(3*1024, 'x'), blob(1024, 'y')...)
	it := src.add("org/m/resolve/c1/w.bin", data, true)
	dir := t.TempDir()
	m := newManager(t, dir, src, store, nil, 2)
	added, _ := m.Add(t.Context(), []Item{it})
	id := added[0].ID
	src.release("org/m/resolve/c1/w.bin", 2)
	waitFor(t, "2 KiB downloaded", func() bool { return job(m, id).Downloaded == 2048 })
	if err := m.Pause(id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "paused", func() bool { return job(m, id).State == Paused })
	if fi, err := os.Stat(filepath.Join(dir, it.OID+".part")); err != nil || fi.Size() != 2048 {
		t.Fatalf("partial file %v %v", fi, err)
	}
	waitFor(t, "paused request gone", func() bool { return src.active.Load() == 0 })
	if err := m.Resume(id); err != nil {
		t.Fatal(err)
	}
	src.release("org/m/resolve/c1/w.bin", 2)
	waitFor(t, "stored", func() bool { return job(m, id).State == Done })
	if !bytes.Equal(store.stored[it.OID], data) {
		t.Error("stored bytes differ")
	}
	src.mu.Lock()
	ranges := slices.Clone(src.ranges)
	src.mu.Unlock()
	if !slices.Equal(ranges, []string{"/org/m/resolve/c1/w.bin ", "/org/m/resolve/c1/w.bin bytes=2048-"}) {
		t.Errorf("requests %q", ranges)
	}
	if _, err := os.Stat(filepath.Join(dir, it.OID+".part")); !os.IsNotExist(err) {
		t.Errorf("partial file left: %v", err)
	}
}

func TestQueueSurvivesRestartAndResumesFromPartial(t *testing.T) {
	src := newSource(t)
	store := &fakeStore{stored: map[string][]byte{}}
	it := src.add("org/m/resolve/c1/w.bin", blob(4096, 'z'), true)
	paused := src.add("org/m/resolve/c1/p.bin", blob(1024, 'p'), false)
	dir := t.TempDir()
	m, err := New(Config{Dir: dir, Concurrency: 3, Tick: 10 * time.Millisecond}, store, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Start(context.Background())
	added, _ := m.Add(t.Context(), []Item{it, paused})
	m.Pause(added[1].ID)
	src.release("org/m/resolve/c1/w.bin", 1)
	waitFor(t, "1 KiB", func() bool { return job(m, added[0].ID).Downloaded == 1024 })
	m.Close()
	// The cancelled request's handler must let go of the gate before chunks are released for the next one.
	waitFor(t, "old request gone", func() bool { return src.active.Load() == 0 })

	var saved struct {
		Concurrency int
		Jobs        []Job
	}
	data, _ := os.ReadFile(filepath.Join(dir, "queue.json"))
	if err := json.Unmarshal(data, &saved); err != nil || saved.Concurrency != 3 || len(saved.Jobs) != 2 {
		t.Fatalf("saved %s %v", data, err)
	}
	m2 := newManager(t, dir, src, store, nil, 1)
	if v := m2.Snapshot(); v.Concurrency != 3 || job(m2, added[1].ID).State != Paused {
		t.Errorf("reloaded %+v", v)
	}
	src.release("org/m/resolve/c1/w.bin", 3)
	waitFor(t, "stored after restart", func() bool { return job(m2, added[0].ID).State == Done })
	src.mu.Lock()
	last := src.ranges[len(src.ranges)-1]
	src.mu.Unlock()
	if last != "/org/m/resolve/c1/w.bin bytes=1024-" {
		t.Errorf("restart request %q", last)
	}
}

func TestWaitsForTheMirrorsOwnDownload(t *testing.T) {
	src := newSource(t)
	store := &fakeStore{stored: map[string][]byte{}}
	it := src.add("org/m/resolve/c1/w.bin", blob(4096, 'w'), false)
	engine := &fakeEngine{m: map[string]int64{it.OID: 1000}}
	m := newManager(t, t.TempDir(), src, store, engine, 1)
	added, _ := m.Add(t.Context(), []Item{it})
	id := added[0].ID
	waitFor(t, "waiting", func() bool { return job(m, id).State == Waiting })
	engine.mu.Lock()
	engine.m[it.OID] = 3000
	engine.mu.Unlock()
	waitFor(t, "engine progress", func() bool { return job(m, id).Downloaded == 3000 })
	if v := m.Snapshot(); len(v.Engine) != 0 {
		t.Errorf("a waited-on download is listed twice: %+v", v.Engine)
	}
	store.mu.Lock()
	store.stored[it.OID] = blob(4096, 'w')
	store.mu.Unlock()
	engine.mu.Lock()
	delete(engine.m, it.OID)
	engine.mu.Unlock()
	waitFor(t, "done via the mirror", func() bool { return job(m, id).State == Done })
	if src.hits.Load() != 0 {
		t.Errorf("source fetched %d times while the mirror downloaded", src.hits.Load())
	}

	other := src.add("org/m/resolve/c1/o.bin", blob(100, 'o'), false)
	engine.mu.Lock()
	engine.m[strings.Repeat("e", 64)] = 7
	engine.mu.Unlock()
	if v := m.Snapshot(); len(v.Engine) != 1 || v.Engine[0].Downloaded != 7 {
		t.Errorf("engine downloads %+v", v.Engine)
	}
	_ = other
}

func TestFailuresAndRemoval(t *testing.T) {
	src := newSource(t)
	store := &fakeStore{stored: map[string][]byte{}}
	missing := Item{Repo: "org/m", Commit: "c1", Path: "gone.bin", OID: strings.Repeat("a", 64), Size: 10}
	corrupt := src.add("org/m/resolve/c1/bad.bin", blob(100, 'b'), false)
	corrupt.OID = strings.Repeat("b", 64)
	dir := t.TempDir()
	m := newManager(t, dir, src, store, nil, 2)
	if _, err := m.Add(t.Context(), []Item{{Repo: "org/m", Commit: "c1", Path: "x", OID: "nope", Size: 1}}); err == nil {
		t.Error("invalid oid accepted")
	}
	added, _ := m.Add(t.Context(), []Item{missing, corrupt})
	waitFor(t, "both failed", func() bool {
		return job(m, added[0].ID).State == Failed && job(m, added[1].ID).State == Failed
	})
	if !strings.Contains(job(m, added[0].ID).Error, "404") || !strings.Contains(job(m, added[1].ID).Error, "does not match") {
		t.Errorf("errors %+v", m.Snapshot().Jobs)
	}
	if _, err := os.Stat(filepath.Join(dir, corrupt.OID+".part")); !os.IsNotExist(err) {
		t.Error("corrupt partial file kept")
	}
	if err := m.Pause(added[0].ID); err == nil {
		t.Error("paused a failed download")
	}
	if err := m.Remove(added[0].ID); err != nil || len(m.Snapshot().Jobs) != 1 {
		t.Errorf("remove: %v %+v", err, m.Snapshot().Jobs)
	}
	if err := m.Remove("missing"); err != ErrNotFound {
		t.Errorf("remove missing: %v", err)
	}
	if err := m.Move(added[1].ID, "sideways"); err == nil {
		t.Error("invalid move accepted")
	}
	if n := m.SetConcurrency(99); n != MaxConcurrency {
		t.Errorf("concurrency %d", n)
	}
}

func TestPauseAllAndResumeAll(t *testing.T) {
	src := newSource(t)
	store := &fakeStore{stored: map[string][]byte{}}
	a := src.add("org/m/resolve/c1/a.bin", blob(2048, 'a'), true)
	b := src.add("org/m/resolve/c1/b.bin", blob(2048, 'b'), true)
	m := newManager(t, t.TempDir(), src, store, nil, 1)
	added, _ := m.Add(t.Context(), []Item{a, b})
	waitFor(t, "a running", func() bool { return job(m, added[0].ID).State == Running })
	m.PauseAll()
	for _, j := range m.Snapshot().Jobs {
		if j.State != Paused {
			t.Errorf("%s %s after pause-all", j.Path, j.State)
		}
	}
	waitFor(t, "paused request gone", func() bool { return src.active.Load() == 0 })
	m.ResumeAll()
	src.release("org/m/resolve/c1/a.bin", 2)
	src.release("org/m/resolve/c1/b.bin", 2)
	waitFor(t, "all done", func() bool {
		return job(m, added[0].ID).State == Done && job(m, added[1].ID).State == Done
	})
}
