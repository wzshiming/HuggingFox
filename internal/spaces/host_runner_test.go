//go:build unix

package spaces

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeUV stands in for uv: `venv` links the test's python3 into the venv, `pip install` records its arguments.
func fakeUV(t *testing.T) (uv, calls string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	uv = filepath.Join(dir, "uv")
	script := `#!/bin/sh
echo "$*" >> ` + calls + `
if [ "$1" = venv ]; then
  for last; do :; done
  mkdir -p "$last/bin" && ln -s ` + python + ` "$last/bin/python"
fi
`
	if err := os.WriteFile(uv, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return uv, calls
}

// A gradio Space runs as a process on the host, with a clean environment and the shim, and stops on pause.
func TestHostRunnerLifecycle(t *testing.T) {
	uv, calls := fakeUV(t)
	app := `import os, http.server
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = " ".join(f"{k}={os.environ.get(k, '')}" for k in ("SPACE_ID", "HF_ENDPOINT", "HUGGINGFOX_TOKEN", "HFX_CUDA_TARGET", "SPACE_HOST")).encode()
        self.send_response(200); self.end_headers(); self.wfile.write(body)
print("listening", flush=True)
http.server.HTTPServer((os.environ["GRADIO_SERVER_NAME"], int(os.environ["GRADIO_SERVER_PORT"])), H).serve_forever()
`
	hub := fakeHubFiles(t, map[string]string{
		"README.md":        "---\nsdk: gradio\nsdk_version: 5.0.0\npython_version: '3.12'\n---\n",
		"app.py":           app,
		"requirements.txt": "numpy\n",
		"packages.txt":     "ffmpeg\n",
	})
	t.Setenv("HUGGINGFOX_TOKEN", "secret")
	work := t.TempDir()
	m := NewManager(Config{HubURL: "http://127.0.0.1:8080", URLTemplate: "http://{subdomain}.localhost:7860", WorkDir: work, CUDAShim: true}, hub)
	m.rn.(*hostRunner).tools.found["uv"] = uv
	m.watchEvery = 50 * time.Millisecond
	t.Cleanup(func() { m.Pause(context.Background(), "alice/demo") })

	m.Restart("alice/demo")
	rt := waitStage(t, m, "alice/demo", StageRunning, StageBuildError, StageRuntimeError, StageConfigError)
	if rt.Stage != StageRunning {
		t.Fatalf("stage %s: %s\n%s", rt.Stage, rt.ErrorMessage, m.BuildLog("alice/demo"))
	}
	if rt.Hardware.Current == nil || *rt.Hardware.Current == "" {
		t.Error("no hardware reported")
	}
	log := m.BuildLog("alice/demo")
	for _, want := range []string{"Skipping packages.txt", "Started process"} {
		if !strings.Contains(log, want) {
			t.Errorf("build log lacks %q:\n%s", want, log)
		}
	}
	data, _ := os.ReadFile(calls)
	for _, want := range []string{"venv --python 3.12 --seed", "-r requirements.txt", "gradio[oauth,mcp]==5.0.0 spaces huggingface_hub requests"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("uv calls lack %q:\n%s", want, data)
		}
	}

	_, addr, ok := m.target("alice-demo")
	if !ok {
		t.Fatal("no app address")
	}
	res, err := http.Get("http://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if got := string(body); got != "SPACE_ID=alice/demo HF_ENDPOINT=http://127.0.0.1:8080 HUGGINGFOX_TOKEN= HFX_CUDA_TARGET=auto SPACE_HOST=alice-demo.localhost:7860" {
		t.Errorf("app environment: %s", got)
	}
	if out, _ := m.RunLog(context.Background(), "alice/demo"); !strings.Contains(out, "listening") {
		t.Errorf("run log %q", out)
	}
	if _, err := os.Stat(filepath.Join(work, "host", "alice-demo", "state.json")); err != nil {
		t.Errorf("no state.json: %v", err)
	}

	// A second hub adopts the running app.
	m2 := NewManager(Config{WorkDir: work}, hub)
	if err := m2.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rt := m2.Runtime("alice/demo"); rt.Stage != StageRunning {
		t.Errorf("adopted stage %s", rt.Stage)
	}

	// A restart with the same requirements reuses the venv.
	m.Restart("alice/demo")
	waitStage(t, m, "alice/demo", StageRunning)
	if !strings.Contains(m.BuildLog("alice/demo"), "Reusing the Python environment") {
		t.Errorf("venv not reused:\n%s", m.BuildLog("alice/demo"))
	}

	if _, err := m.Pause(context.Background(), "alice/demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := http.Get("http://" + addr); err == nil {
		t.Error("app still answers after pause")
	}
	if _, err := os.Stat(filepath.Join(work, "host", "alice-demo", "state.json")); !os.IsNotExist(err) {
		t.Errorf("state.json kept after pause: %v", err)
	}
}

func TestHostRunnerReportsExitsAndRefusesDocker(t *testing.T) {
	uv, _ := fakeUV(t)
	hub := fakeHubFiles(t, map[string]string{
		"README.md": "---\nsdk: gradio\n---\n",
		"app.py":    "import sys\nprint('boom', flush=True)\nsys.exit(3)\n",
	})
	m := NewManager(Config{WorkDir: t.TempDir(), StartupWait: 10 * time.Second}, hub)
	m.rn.(*hostRunner).tools.found["uv"] = uv
	m.Restart("alice/demo")
	rt := waitStage(t, m, "alice/demo", StageRuntimeError, StageRunning)
	if rt.Stage != StageRuntimeError || !strings.Contains(rt.ErrorMessage, "exited with code 3") || !strings.Contains(rt.ErrorMessage, "boom") {
		t.Errorf("stage %s: %q", rt.Stage, rt.ErrorMessage)
	}

	m = NewManager(Config{WorkDir: t.TempDir()}, fakeHubFiles(t, map[string]string{"README.md": "---\nsdk: docker\n---\n"}))
	m.Restart("alice/demo")
	rt = waitStage(t, m, "alice/demo", StageConfigError, StageBuildError, StageRunning)
	if rt.Stage != StageConfigError || !strings.Contains(rt.ErrorMessage, "docker Spaces are not supported") {
		t.Errorf("docker Space on the host: %s %q", rt.Stage, rt.ErrorMessage)
	}
}

func TestSandboxProfile(t *testing.T) {
	p := sandboxProfile([]string{"/data/spaces/host/a", `/odd "dir"`}, "/Users/me")
	for _, want := range []string{
		"(allow default)",
		"(deny file-write*)",
		`(subpath "/data/spaces/host/a")`,
		`(subpath "/odd \"dir\"")`,
		`(subpath "/Users/me/.ssh")`,
		`(subpath "/Users/me/Library/Keychains")`,
	} {
		if !strings.Contains(p, want) {
			t.Errorf("profile lacks %s:\n%s", want, p)
		}
	}
	// Later rules win: the credential denials come after the write allowances.
	if strings.Index(p, ".ssh") < strings.Index(p, "(allow file-write*") {
		t.Errorf("credential denials precede the write allowances:\n%s", p)
	}
}

func TestToolDownloadChecksum(t *testing.T) {
	content := []byte("#!/bin/sh\necho tool\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(content) }))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(content)
	mk := func() tool {
		return tool{name: "hfx-test-tool-not-on-path", version: "1", url: func(a string) string { return srv.URL + "/" + a },
			assets: map[string][2]string{}}
	}
	b := newToolBox(t.TempDir())
	if err := b.download(context.Background(), mk(), "tool", strings.Repeat("0", 64), filepath.Join(b.dir, "bad", "tool")); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Errorf("checksum mismatch accepted: %v", err)
	}
	dst := filepath.Join(b.dir, "good", "tool")
	if err := b.download(context.Background(), mk(), "tool", hex.EncodeToString(sum[:]), dst); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode()&0o100 == 0 {
		t.Errorf("downloaded tool %v %v", fi, err)
	}
}
