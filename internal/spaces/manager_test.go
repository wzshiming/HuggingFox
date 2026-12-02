package spaces

import (
	"archive/tar"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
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

// fakeHub serves the hub routes the runner reads, for the Space alice/demo.
func fakeHub(t *testing.T, appPort int) http.Handler {
	return fakeHubFiles(t, map[string]string{
		"README.md":    fmt.Sprintf("---\nsdk: docker\napp_port: %d\nmodels:\n  - org/model\n---\n", appPort),
		"Dockerfile":   "FROM python:3.12-slim\n",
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

// fakeDocker is the Engine API subset the runner uses; containers listen at appAddr.
type fakeDocker struct {
	t        *testing.T
	appIP    string
	mu       sync.Mutex
	builds   []map[string]string // build context files per build
	query    []string
	created  []map[string]any
	copied   []string
	removed  []string
	running  map[string]bool
	labels   map[string]map[string]string
	exitCode int
	oom      bool
}

func newFakeDocker(t *testing.T, appIP string) (*fakeDocker, string) {
	d := &fakeDocker{t: t, appIP: appIP, running: map[string]bool{}, labels: map[string]map[string]string{}}
	sock := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: d.routes()}}
	srv.Start()
	t.Cleanup(srv.Close)
	return d, sock
}

func readTar(r io.Reader) map[string]string {
	out := map[string]string{}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err != nil {
			return out
		}
		data, _ := io.ReadAll(tr)
		out[hdr.Name] = string(data)
	}
}

func (d *fakeDocker) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /build", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.builds = append(d.builds, readTar(r.Body))
		d.query = append(d.query, r.URL.RawQuery)
		d.mu.Unlock()
		io.WriteString(w, `{"stream":"Step 1/1 : FROM python\n"}`+"\n"+`{"stream":"Successfully built\n"}`+"\n")
	})
	mux.HandleFunc("GET /images/{name}/json", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"Config":{"Entrypoint":["/bin/sh","-c"],"Cmd":["python app.py"],"User":"user","Env":["PATH=/usr/bin","PYTHONPATH=/opt/lib"]}}`)
	})
	mux.HandleFunc("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		body["name"] = r.URL.Query().Get("name")
		d.mu.Lock()
		id := fmt.Sprintf("c%011d", len(d.created)+1)
		d.created = append(d.created, body)
		labels := map[string]string{}
		for k, v := range body["Labels"].(map[string]any) {
			labels[k] = v.(string)
		}
		d.labels[id] = labels
		d.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]string{"Id": id})
	})
	mux.HandleFunc("PUT /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("path") != "/" {
			d.t.Errorf("archive path %q", r.URL.Query().Get("path"))
		}
		d.mu.Lock()
		for name := range readTar(r.Body) {
			d.copied = append(d.copied, name)
		}
		d.mu.Unlock()
	})
	mux.HandleFunc("POST /containers/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.running[r.PathValue("id")] = true
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /containers/{id}/json", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		id := r.PathValue("id")
		labels, ok := d.labels[id]
		if !ok {
			http.Error(w, `{"message":"no such container"}`, http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"Id":              id,
			"State":           map[string]any{"Running": d.running[id], "ExitCode": d.exitCode, "OOMKilled": d.oom},
			"Config":          map[string]any{"Labels": labels},
			"NetworkSettings": map[string]any{"Networks": map[string]any{"spaces": map[string]string{"IPAddress": d.appIP}}},
		})
	})
	mux.HandleFunc("GET /containers/json", func(w http.ResponseWriter, r *http.Request) {
		var filters map[string][]string
		json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters)
		d.mu.Lock()
		defer d.mu.Unlock()
		var out []map[string]string
		for id, labels := range d.labels {
			for _, f := range filters["label"] {
				key, value, hasValue := strings.Cut(f, "=")
				if v, ok := labels[key]; ok && (!hasValue || v == value) {
					out = append(out, map[string]string{"Id": id})
				}
			}
		}
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("DELETE /containers/{id}", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		id := r.PathValue("id")
		if _, ok := d.labels[id]; !ok {
			http.Error(w, `{"message":"no such container"}`, http.StatusNotFound)
			return
		}
		delete(d.labels, id)
		delete(d.running, id)
		d.removed = append(d.removed, id)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /containers/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		for _, line := range []string{"booting\n", "Traceback: boom\n"} {
			hdr := make([]byte, 8)
			hdr[0] = 2
			binary.BigEndian.PutUint32(hdr[4:], uint32(len(line)))
			w.Write(hdr)
			io.WriteString(w, line)
		}
	})
	return mux
}

func (d *fakeDocker) stop(id string, code int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.running[id], d.exitCode = false, code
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
	appHost, appPort, _ := net.SplitHostPort(strings.TrimPrefix(app.URL, "http://"))
	var port int
	fmt.Sscan(appPort, &port)

	docker, sock := newFakeDocker(t, appHost)
	tools := t.TempDir()
	for _, name := range []string{"huggingfox", "hf-mount-fuse"} {
		os.WriteFile(filepath.Join(tools, name), []byte("#!"+name), 0o755)
	}
	hub := fakeHub(t, port)
	m := NewManager(Config{
		Docker:      sock,
		Network:     "spaces",
		HubURL:      "http://huggingfox:8080",
		URLTemplate: "http://{subdomain}.localhost:7860",
		HFMount:     filepath.Join(tools, "hf-mount-fuse"),
		Entrypoint:  filepath.Join(tools, "huggingfox"),
		WorkDir:     t.TempDir(),
		BuildArgs:   map[string]string{"PIP_EXTRA_INDEX_URL": "https://download.pytorch.org/whl/cpu"},
		GPUs:        "all",
		CUDAShim:    true,
	}, hub)
	m.watchEvery = 50 * time.Millisecond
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
	if rt.Host != "http://alice-demo.localhost:7860" || rt.SHA != spaceSHA || rt.Hardware.Current == nil || *rt.Hardware.Current != "local-nvidia" || *rt.Hardware.Requested != "local" {
		t.Errorf("runtime %+v", rt)
	}
	wantMounts := []Mount{{"models", "org/model", modelSHA}, {"models", "org/other", otherSHA}}
	if !slices.Equal(rt.Mounts, wantMounts) {
		t.Errorf("mounts %+v, want %+v", rt.Mounts, wantMounts)
	}

	docker.mu.Lock()
	build, query, created, copied := docker.builds[0], docker.query[0], docker.created[0], slices.Clone(docker.copied)
	docker.mu.Unlock()
	for _, f := range []string{"README.md", "Dockerfile", "app.py", "sub/data.txt"} {
		if _, ok := build[f]; !ok {
			t.Errorf("build context lacks %s: %v", f, build)
		}
	}
	if strings.Contains(query, "dockerfile=") || !strings.Contains(query, "PIP_EXTRA_INDEX_URL") || !strings.Contains(query, "t=huggingfox-space-alice-demo%3A111111111111") {
		t.Errorf("build query %s", query)
	}
	if name := created["name"].(string); !strings.HasPrefix(name, "huggingfox-space-alice-demo-1111111-") {
		t.Errorf("container name %q", name)
	}
	if got := fmt.Sprintln(created["Entrypoint"], created["Cmd"], created["User"]); got != "[/.hfx/huggingfox space-entrypoint --] [/bin/sh -c python app.py] 0:0\n" {
		t.Errorf("entrypoint wrapping: %s", got)
	}
	host := created["HostConfig"].(map[string]any)
	if fmt.Sprint(host["DeviceRequests"]) != "[map[Capabilities:[[gpu]] Count:-1 Driver:nvidia]]" {
		t.Errorf("GPU request %v", host["DeviceRequests"])
	}
	if host["NetworkMode"] != "spaces" || host["Init"] != true || fmt.Sprint(host["CapAdd"]) != "[SYS_ADMIN]" || !strings.Contains(fmt.Sprint(host["Devices"]), "/dev/fuse") {
		t.Errorf("host config %v", host)
	}
	env := fmt.Sprint(created["Env"])
	for _, want := range []string{"PYTHONPATH=/.hfx/python:/opt/lib", "HF_ENDPOINT=http://huggingfox:8080", "SPACE_ID=alice/demo", "SPACE_HOST=alice-demo.localhost:7860", "HFX_RUN_AS=user", "HF_HUB_CACHE=/var/cache/hfx/hub", `HFX_MOUNTS=[{"type":"models","id":"org/model"`} {
		if !strings.Contains(env, want) {
			t.Errorf("env lacks %q: %s", want, env)
		}
	}
	slices.Sort(copied)
	if !slices.Equal(copied, []string{".hfx/", ".hfx/hf-mount-fuse", ".hfx/huggingfox", ".hfx/python/", ".hfx/python/sitecustomize.py"}) {
		t.Errorf("copied tools %v", copied)
	}

	// The app proxy routes by subdomain, keeping the browser's Host.
	res := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://alice-demo.localhost:7860/queue?x=1", nil)
	m.AppProxy().ServeHTTP(res, req)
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

	// A container that dies turns the Space into RUNTIME_ERROR with its last output.
	docker.stop("c00000000001", 1)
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
	if !strings.Contains(rec.Body.String(), "Successfully built") || !strings.Contains(rec.Body.String(), "Mounting models org/model@"+modelSHA) {
		t.Errorf("build logs %q", rec.Body)
	}

	// Restart replaces the container under a new name; pause removes it.
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, authed(httptest.NewRequest(http.MethodPost, "/api/spaces/alice/demo/restart", nil)))
	waitStage(t, m, "alice/demo", StageRunning)
	// A container the kernel killed for memory says so.
	docker.mu.Lock()
	docker.oom = true
	docker.mu.Unlock()
	docker.stop("c00000000002", 137)
	if rt := waitStage(t, m, "alice/demo", StageRuntimeError); !strings.Contains(rt.ErrorMessage, "ran out of memory") {
		t.Errorf("OOM error %q", rt.ErrorMessage)
	}
	docker.mu.Lock()
	docker.oom = false
	docker.mu.Unlock()
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, authed(httptest.NewRequest(http.MethodPost, "/api/spaces/alice/demo/pause", nil)))
	if !strings.Contains(rec.Body.String(), `"stage":"PAUSED"`) {
		t.Errorf("pause: %s", rec.Body)
	}
	docker.mu.Lock()
	removed, left := slices.Clone(docker.removed), len(docker.labels)
	docker.mu.Unlock()
	if !slices.Equal(removed, []string{"c00000000001", "c00000000002"}) || left != 0 {
		t.Errorf("removed %v, %d left", removed, left)
	}
	res = httptest.NewRecorder()
	m.AppProxy().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "http://alice-demo.localhost:7860/", nil))
	if res.Code != http.StatusServiceUnavailable {
		t.Errorf("paused Space still proxied: %d", res.Code)
	}
}

func TestReconcileAdoptsRunningContainers(t *testing.T) {
	docker, sock := newFakeDocker(t, "127.0.0.1")
	docker.labels["c1"] = map[string]string{labelSpace: "alice/demo", labelPort: "7860", labelSHA: spaceSHA}
	docker.running["c1"] = true
	docker.labels["c2"] = map[string]string{labelSpace: "bob/gone", labelPort: "7860"}
	m := NewManager(Config{Docker: sock, Network: "spaces", URLTemplate: "http://{subdomain}.localhost:7860"}, http.NotFoundHandler())
	if err := m.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rt := m.Runtime("alice/demo"); rt.Stage != StageRunning || rt.SHA != spaceSHA {
		t.Errorf("adopted %+v", rt)
	}
	if rt := m.Runtime("bob/gone"); rt.Stage != StageStopped {
		t.Errorf("stopped container left %+v", rt)
	}
	if !slices.Equal(docker.removed, []string{"c2"}) {
		t.Errorf("removed %v", docker.removed)
	}
}

func TestBuildFailureAndConfigErrors(t *testing.T) {
	_, sock := newFakeDocker(t, "127.0.0.1")
	hub := http.NewServeMux()
	hub.HandleFunc("GET /api/spaces/alice/demo/revision/main", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"sha":"`+spaceSHA+`"}`)
	})
	hub.HandleFunc("GET /api/spaces/alice/demo/tree/"+spaceSHA, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"type":"file","path":"README.md"},{"type":"file","path":"../escape"}]`)
	})
	m := NewManager(Config{Docker: sock, WorkDir: t.TempDir()}, hub)
	m.Restart("alice/demo")
	if rt := waitStage(t, m, "alice/demo", StageBuildError); !strings.Contains(rt.ErrorMessage, "unsafe path") {
		t.Errorf("unsafe path accepted: %+v", rt)
	}
	m.Restart("alice/none")
	waitStage(t, m, "alice/none", StageConfigError)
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

func TestContainerSpecForAMDGPUsAndTheShimAlone(t *testing.T) {
	docker, sock := newFakeDocker(t, "127.0.0.1")
	d := NewDocker(sock)
	if _, err := d.Create(t.Context(), containerSpec{Name: "x", Image: "i", Network: "n", AMDGPUs: "renderD128, /dev/dri/renderD129", Fuse: true, Labels: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	host := docker.created[0]["HostConfig"].(map[string]any)
	if got := fmt.Sprint(host["Devices"]); got != "[map[CgroupPermissions:rwm PathInContainer:/dev/fuse PathOnHost:/dev/fuse] map[CgroupPermissions:rwm PathInContainer:/dev/kfd PathOnHost:/dev/kfd] map[CgroupPermissions:rwm PathInContainer:/dev/dri/renderD128 PathOnHost:/dev/dri/renderD128] map[CgroupPermissions:rwm PathInContainer:/dev/dri/renderD129 PathOnHost:/dev/dri/renderD129]]" {
		t.Errorf("devices %s", got)
	}
	if fmt.Sprint(host["GroupAdd"], host["SecurityOpt"]) != "[video] [apparmor=unconfined seccomp=unconfined]" || host["DeviceRequests"] != nil {
		t.Errorf("host config %v", host)
	}
	if _, err := d.Create(t.Context(), containerSpec{Name: "y", Image: "i", AMDGPUs: "all", Labels: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(docker.created[1]["HostConfig"].(map[string]any)["Devices"]); !strings.Contains(got, "PathOnHost:/dev/dri]") {
		t.Errorf("all AMD GPUs: %s", got)
	}

	m := NewManager(Config{AMDGPUs: "all", CUDAShim: true}, http.NotFoundHandler())
	if m.rn.hardware() != "local-amd" || NewManager(Config{}, http.NotFoundHandler()).rn.hardware() != "local-cpu" {
		t.Error("accelerator labels")
	}
	var buf bytes.Buffer
	if err := m.rn.(*dockerRunner).toolsArchive(&buf, false, true); err != nil {
		t.Fatal(err)
	}
	files := readTar(&buf)
	if _, ok := files[".hfx/huggingfox"]; ok || files[".hfx/python/sitecustomize.py"] != string(cudaShim) || !strings.Contains(string(cudaShim), "def _patch(torch)") {
		t.Errorf("shim-only archive %v", slices.Sorted(maps.Keys(files)))
	}
}
