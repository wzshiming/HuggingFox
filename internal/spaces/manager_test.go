package spaces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/matrixhub-ai/hfd/pkg/authenticate"
)

const (
	spaceSHA = "1111111111111111111111111111111111111111"
	modelSHA = "2222222222222222222222222222222222222222"
	otherSHA = "3333333333333333333333333333333333333333"
)

// fakeHub serves the hub routes the runner reads, for the gradio Space alice/demo.
func fakeHub(t *testing.T) http.Handler {
	return fakeHubFiles(t, map[string]string{
		"README.md":    "---\nsdk: gradio\nmodels:\n  - org/model\n---\n",
		"app.py":       "pipeline(model='org/other')\nheaders={'type': 'text/plain'}\nopen('img/cat.png')\nload('nobody/missing')\n",
		"sub/data.txt": "x",
	})
}

// fakeHubFiles serves the Space alice/demo with files.
func fakeHubFiles(t *testing.T, files map[string]string) http.Handler {
	revisions := map[string]string{"spaces/alice/demo": spaceSHA, "models/org/model": modelSHA, "models/org/other": otherSHA}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/{type}/{ns}/{repo}/revision/main", func(w http.ResponseWriter, r *http.Request) {
		sha, ok := revisions[r.PathValue("type")+"/"+r.PathValue("ns")+"/"+r.PathValue("repo")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"sha": sha})
	})
	mux.HandleFunc("GET /api/spaces/alice/demo/tree/"+spaceSHA, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("recursive") != "true" {
			t.Errorf("tree listed without recursive=true: %s", r.URL)
		}
		out := []map[string]any{{"type": "directory", "path": "sub"}}
		for path, content := range files {
			out = append(out, map[string]any{"type": "file", "path": path, "size": len(content)})
		}
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("GET /spaces/alice/demo/resolve/"+spaceSHA+"/{path...}", func(w http.ResponseWriter, r *http.Request) {
		content, ok := files[r.PathValue("path")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, content)
	})
	mux.HandleFunc("GET /api/spaces/alice/demo", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Etag", `"stale"`)
		io.WriteString(w, `{"id":"alice/demo","sha":"`+spaceSHA+`"}`)
	})
	return mux
}

// fakeRunner stands in for the host runner: every app it starts is served by one test server.
type fakeRunner struct {
	addr    string
	mu      sync.Mutex
	jobs    []job
	files   [][]string // files on disk at each start
	n       int
	running map[string]bool
	exit    map[string]error
	stopped []string
	found   []adopted
}

func newFakeRunner(addr string) *fakeRunner {
	return &fakeRunner{addr: addr, running: map[string]bool{}, exit: map[string]error{}}
}

func (f *fakeRunner) start(_ context.Context, j *job) (instance, error) {
	if j.card.SDK == "docker" {
		return instance{}, atStage(StageConfigError, errors.New("docker Spaces are not supported"))
	}
	var onDisk []string
	filepath.WalkDir(j.dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(j.dir, path)
			onDisk = append(onDisk, filepath.ToSlash(rel))
		}
		return nil
	})
	slices.Sort(onDisk)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	ref := fmt.Sprintf("r%d", f.n)
	f.running[ref] = true
	f.jobs = append(f.jobs, *j)
	f.files = append(f.files, onDisk)
	fmt.Fprintf(j.log, "Started %s\n", ref)
	return instance{ref: ref, addr: f.addr, mounts: j.mounts}, nil
}

func (f *fakeRunner) alive(_ context.Context, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.running[ref] {
		return nil
	}
	if err := f.exit[ref]; err != nil {
		return err
	}
	return errStopped
}

func (f *fakeRunner) die(ref string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running[ref], f.exit[ref] = false, err
}

func (f *fakeRunner) logs(context.Context, string, int) (string, error) {
	return "booting\nTraceback: boom\n", nil
}

func (f *fakeRunner) stop(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for ref := range f.running {
		f.running[ref] = false
	}
	f.stopped = append(f.stopped, id)
	return nil
}

func (f *fakeRunner) adopt(context.Context) ([]adopted, error) { return f.found, nil }
func (f *fakeRunner) mounts() bool                             { return true }
func (f *fakeRunner) hardware() string                         { return "local-cpu" }

func newTestManager(t *testing.T, hub http.Handler, rn *fakeRunner) *Manager {
	m := NewManager(Config{HubURL: "http://127.0.0.1:8080", URLTemplate: "http://{subdomain}.localhost:7860", WorkDir: t.TempDir()}, hub)
	m.rn = rn
	m.watchEvery = 50 * time.Millisecond
	return m
}

func waitStage(t *testing.T, m *Manager, id string, want ...string) Runtime {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		rt := m.Runtime(id)
		if slices.Contains(want, rt.Stage) {
			return rt
		}
		if time.Now().After(deadline) {
			t.Fatalf("stage %s (%s), want %v\n%s", rt.Stage, rt.ErrorMessage, want, m.BuildLog(id))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func authed(r *http.Request) *http.Request {
	return r.WithContext(authenticate.WithIdentity(r.Context(), authenticate.NewIdentity("tester", "")))
}

func TestSpaceLifecycle(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "hello from %s %s fwd=%s", r.Host, r.URL.Path, r.Header.Get("X-Forwarded-Host"))
	}))
	t.Cleanup(app.Close)
	rn := newFakeRunner(strings.TrimPrefix(app.URL, "http://"))
	hub := fakeHub(t)
	m := newTestManager(t, hub, rn)
	api := m.Handler(hub)

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/spaces/alice/demo/restart", nil))
	if rec.Code != http.StatusForbidden {
		t.Errorf("anonymous restart: %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, authed(httptest.NewRequest(http.MethodPost, "/api/spaces/alice/nope/restart", nil)))
	if rec.Code != http.StatusNotFound {
		t.Errorf("restart of a missing Space: %d %s", rec.Code, rec.Body)
	}

	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, authed(httptest.NewRequest(http.MethodPost, "/api/spaces/alice/demo/restart", nil)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"stage":"BUILDING"`) {
		t.Fatalf("restart: %d %s", rec.Code, rec.Body)
	}
	rt := waitStage(t, m, "alice/demo", StageRunning)
	if rt.Host != "http://alice-demo.localhost:7860" || rt.SHA != spaceSHA || rt.Hardware.Current == nil || *rt.Hardware.Current != "local-cpu" || *rt.Hardware.Requested != "local" {
		t.Errorf("runtime %+v", rt)
	}
	wantMounts := []Mount{{"models", "org/model", modelSHA}, {"models", "org/other", otherSHA}}
	if !slices.Equal(rt.Mounts, wantMounts) {
		t.Errorf("mounts %+v, want %+v", rt.Mounts, wantMounts)
	}
	rn.mu.Lock()
	j, files := rn.jobs[0], rn.files[0]
	rn.mu.Unlock()
	if j.id != "alice/demo" || j.sub != "alice-demo" || j.sha != spaceSHA || j.card.SDK != "gradio" || j.card.AppFile != "app.py" {
		t.Errorf("job %+v", j)
	}
	if !slices.Equal(files, []string{"README.md", "app.py", "sub/data.txt"}) {
		t.Errorf("files handed to the runner %v", files)
	}

	// The app proxy routes by subdomain, keeping the browser's Host.
	res := httptest.NewRecorder()
	m.AppProxy().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "http://alice-demo.localhost:7860/queue?x=1", nil))
	if res.Code != http.StatusOK || res.Body.String() != "hello from alice-demo.localhost:7860 /queue fwd=alice-demo.localhost:7860" {
		t.Errorf("proxied: %d %q", res.Code, res.Body)
	}
	res = httptest.NewRecorder()
	m.AppProxy().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "http://bob-other.localhost:7860/", nil))
	if res.Code != http.StatusServiceUnavailable {
		t.Errorf("unknown subdomain: %d", res.Code)
	}

	// Space info carries the live runtime and app host, as on huggingface.co.
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/spaces/alice/demo", nil))
	var info map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil || info["host"] != "http://alice-demo.localhost:7860" || info["subdomain"] != "alice-demo" || rec.Header().Get("Etag") != "" {
		t.Errorf("info %s %v", rec.Body, err)
	}
	if info["runtime"].(map[string]any)["stage"] != StageRunning {
		t.Errorf("info runtime %v", info["runtime"])
	}

	// An app that dies turns the Space into RUNTIME_ERROR with the runner's reason.
	rn.die("r1", errors.New("the app exited with code 1\nTraceback: boom"))
	rt = waitStage(t, m, "alice/demo", StageRuntimeError)
	if !strings.Contains(rt.ErrorMessage, "exited with code 1") || !strings.Contains(rt.ErrorMessage, "Traceback: boom") {
		t.Errorf("runtime error %q", rt.ErrorMessage)
	}
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/spaces/alice/demo/logs/run", nil))
	if !strings.Contains(rec.Body.String(), "booting\nTraceback: boom\n") {
		t.Errorf("run logs %q", rec.Body)
	}
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/spaces/alice/demo/logs/build", nil))
	if !strings.Contains(rec.Body.String(), "Fetching alice/demo@"+spaceSHA) || !strings.Contains(rec.Body.String(), "Started r1") {
		t.Errorf("build logs %q", rec.Body)
	}

	// Restart starts a new instance from a fresh download of its own; pause stops it.
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, authed(httptest.NewRequest(http.MethodPost, "/api/spaces/alice/demo/restart", nil)))
	waitStage(t, m, "alice/demo", StageRunning)
	// Restarting while running: the replaced run, ending, must not remove the new run's files.
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, authed(httptest.NewRequest(http.MethodPost, "/api/spaces/alice/demo/restart", nil)))
	waitStage(t, m, "alice/demo", StageRunning)
	rn.mu.Lock()
	jobs, starts := slices.Clone(rn.jobs), slices.Clone(rn.files)
	rn.mu.Unlock()
	for i, onDisk := range starts {
		if !slices.Equal(onDisk, []string{"README.md", "app.py", "sub/data.txt"}) {
			t.Errorf("start %d got files %v", i, onDisk)
		}
	}
	if len(jobs) != 3 || jobs[1].dir == jobs[2].dir {
		t.Errorf("runs share a build directory: %d jobs", len(jobs))
	}
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, authed(httptest.NewRequest(http.MethodPost, "/api/spaces/alice/demo/pause", nil)))
	if !strings.Contains(rec.Body.String(), `"stage":"PAUSED"`) {
		t.Errorf("pause: %s", rec.Body)
	}
	rn.mu.Lock()
	running, stopped := rn.running["r3"], slices.Clone(rn.stopped)
	rn.mu.Unlock()
	if running || !slices.Contains(stopped, "alice/demo") {
		t.Errorf("after pause: r3 running %v, stopped %v", running, stopped)
	}
	res = httptest.NewRecorder()
	m.AppProxy().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "http://alice-demo.localhost:7860/", nil))
	if res.Code != http.StatusServiceUnavailable {
		t.Errorf("paused Space still proxied: %d", res.Code)
	}
}

func TestReconcileAdoptsRunningApps(t *testing.T) {
	rn := newFakeRunner("127.0.0.1:1")
	rn.running["alice-demo"] = true
	rn.found = []adopted{{id: "alice/demo", sha: spaceSHA, instance: instance{ref: "alice-demo", addr: "127.0.0.1:1", mounts: []Mount{{"models", "org/model", modelSHA}}}}}
	m := newTestManager(t, http.NotFoundHandler(), rn)
	if err := m.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rt := m.Runtime("alice/demo"); rt.Stage != StageRunning || rt.SHA != spaceSHA || len(rt.Mounts) != 1 {
		t.Errorf("adopted %+v", rt)
	}
	if rt := m.Runtime("bob/gone"); rt.Stage != StageStopped {
		t.Errorf("unknown Space %+v", rt)
	}
}

func TestBuildFailureAndConfigErrors(t *testing.T) {
	hub := http.NewServeMux()
	hub.HandleFunc("GET /api/spaces/alice/demo/revision/main", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"sha":"`+spaceSHA+`"}`)
	})
	hub.HandleFunc("GET /api/spaces/alice/demo/tree/"+spaceSHA, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"type":"file","path":"README.md"},{"type":"file","path":"../escape"}]`)
	})
	m := newTestManager(t, hub, newFakeRunner("127.0.0.1:1"))
	m.Restart("alice/demo")
	if rt := waitStage(t, m, "alice/demo", StageBuildError); !strings.Contains(rt.ErrorMessage, "unsafe path") {
		t.Errorf("unsafe path accepted: %+v", rt)
	}
	m.Restart("alice/none")
	waitStage(t, m, "alice/none", StageConfigError)

	// A gradio Space without its app file, and a docker Space, are configuration errors.
	m = newTestManager(t, fakeHubFiles(t, map[string]string{"README.md": "---\nsdk: gradio\n---\n"}), newFakeRunner("127.0.0.1:1"))
	m.Restart("alice/demo")
	if rt := waitStage(t, m, "alice/demo", StageConfigError, StageRunning); !strings.Contains(rt.ErrorMessage, "app_file") {
		t.Errorf("missing app file: %+v", rt)
	}
	m = newTestManager(t, fakeHubFiles(t, map[string]string{"README.md": "---\nsdk: docker\n---\n"}), newFakeRunner("127.0.0.1:1"))
	m.Restart("alice/demo")
	if rt := waitStage(t, m, "alice/demo", StageConfigError, StageRunning); !strings.Contains(rt.ErrorMessage, "docker") {
		t.Errorf("docker Space: %+v", rt)
	}
}

func TestLooksLikePath(t *testing.T) {
	for id, want := range map[string]bool{
		"org/model":         false,
		"text/plain":        true,
		"images/cat.png":    true,
		"weights/model.bin": true,
		"Qwen/Qwen2.5-7B":   false,
	} {
		if looksLikePath(id) != want {
			t.Errorf("looksLikePath(%q) != %v", id, want)
		}
	}
}
