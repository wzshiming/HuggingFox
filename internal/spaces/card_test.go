package spaces

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseCardDefaultsAndValidation(t *testing.T) {
	c, err := ParseCard([]byte("\ufeff---\ntitle: x\nsdk: Gradio\nsdk_version: 5.31.0\nmodels: org/a\n---\n# body\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.SDK != "gradio" || c.AppFile != "app.py" || c.AppPort != 7860 || c.PythonVersion != "3.10" || !slices.Equal(c.Models, []string{"org/a"}) {
		t.Errorf("card %+v", c)
	}
	c, err = ParseCard([]byte("---\nsdk: docker\napp_port: 8501\ndatasets: [a/b, c/d]\npython_version: '3.12'\n---\n"))
	if err != nil || c.AppPort != 8501 || c.AppFile != "" || c.PythonVersion != "3.12" || len(c.Datasets) != 2 {
		t.Errorf("docker card %+v %v", c, err)
	}
	if c, err := ParseCard([]byte("---\nsdk: static\n---\n")); err != nil || c.AppFile != "index.html" {
		t.Errorf("static card %+v %v", c, err)
	}
	for readme, want := range map[string]string{
		"# no front matter":                               "no sdk",
		"---\nsdk: [\n---\n":                              "invalid README front matter",
		"---\nsdk: flask\n---\n":                          "unsupported sdk",
		"---\nsdk: gradio\nsdk_version: '1; rm -rf'\n---": "invalid sdk_version",
		"---\nsdk: gradio\npython_version: '2.7'\n---":    "invalid python_version",
		"---\nsdk: gradio\napp_file: ../../etc/x\n---":    "invalid app_file",
		"---\nsdk: gradio\napp_file: 'a\"b.py'\n---":      "invalid app_file",
	} {
		if _, err := ParseCard([]byte(readme)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", readme, err, want)
		}
	}
}

func TestGeneratedDockerfiles(t *testing.T) {
	none := func(string) bool { return false }
	all := func(string) bool { return true }

	gradio := Card{SDK: "gradio", SDKVersion: "5.31.0", AppFile: "app.py", PythonVersion: "3.10"}.dockerfile(none, false)
	for _, want := range []string{"FROM python:3.10-slim", "ARG PIP_EXTRA_INDEX_URL", `pip install "gradio[oauth,mcp]==5.31.0" spaces huggingface_hub requests`, "GRADIO_SERVER_NAME=0.0.0.0", `CMD ["python", "app.py"]`} {
		if !strings.Contains(gradio, want) {
			t.Errorf("gradio Dockerfile lacks %q:\n%s", want, gradio)
		}
	}
	if strings.Contains(gradio, "apt-get") || strings.Contains(gradio, "requirements") {
		t.Errorf("gradio Dockerfile installs what the Space does not ask for:\n%s", gradio)
	}

	streamlit := Card{SDK: "streamlit", AppFile: "src/app.py", PythonVersion: "3.11"}.dockerfile(all, true)
	for _, want := range []string{
		"FROM python:3.11-slim",
		"apt-get install -y --no-install-recommends git git-lfs $(grep -v '^#' /tmp/packages.txt",
		"pip install -r /tmp/pre-requirements.txt",
		"pip install -r /tmp/requirements.txt",
		`pip install "streamlit" huggingface_hub requests`,
		`CMD ["streamlit", "run", "src/app.py", "--server.port=7860"`,
	} {
		if !strings.Contains(streamlit, want) {
			t.Errorf("streamlit Dockerfile lacks %q:\n%s", want, streamlit)
		}
	}
	if strings.Index(streamlit, "requirements.txt") > strings.Index(streamlit, "COPY . .") {
		t.Error("dependencies must install before the sources are copied, so edits keep the layer cache")
	}

	static := Card{SDK: "static", AppFile: "site/index.html", PythonVersion: "3.10"}.dockerfile(all, false)
	if !strings.Contains(static, `"--directory", "site"`) || strings.Contains(static, "apt-get") {
		t.Errorf("static Dockerfile:\n%s", static)
	}
}

func TestSubdomain(t *testing.T) {
	for id, want := range map[string]string{
		"gradio/hello_world": "gradio-hello-world",
		"Org/My.Space--v2":   "org-my-space-v2",
		strings.Repeat("a", 40) + "/" + strings.Repeat("b", 40): strings.Repeat("a", 40) + "-" + strings.Repeat("b", 22),
	} {
		if got := Subdomain(id); got != want {
			t.Errorf("Subdomain(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestLookupUser(t *testing.T) {
	dir := t.TempDir()
	passwdFile, groupFile = filepath.Join(dir, "passwd"), filepath.Join(dir, "group")
	t.Cleanup(func() { passwdFile, groupFile = "/etc/passwd", "/etc/group" })
	os.WriteFile(passwdFile, []byte("root:x:0:0:root:/root:/bin/sh\nuser:x:1000:1000::/home/user:/bin/bash\n"), 0o644)
	os.WriteFile(groupFile, []byte("root:x:0:\nstaff:x:50:\n"), 0o644)
	for spec, want := range map[string][3]any{
		"":           {0, 0, "/root"},
		"root":       {0, 0, "/root"},
		"user":       {1000, 1000, "/home/user"},
		"1000":       {1000, 1000, "/home/user"},
		"user:staff": {1000, 50, "/home/user"},
		"2000":       {2000, 2000, "/"},
		"2000:3000":  {2000, 3000, "/"},
	} {
		uid, gid, home, err := lookupUser(spec)
		if err != nil || uid != want[0] || gid != want[1] || home != want[2] {
			t.Errorf("lookupUser(%q) = %d %d %q %v, want %v", spec, uid, gid, home, err, want)
		}
	}
	for _, spec := range []string{"nobody", "user:nogroup"} {
		if _, _, _, err := lookupUser(spec); err == nil {
			t.Errorf("lookupUser(%q) accepted", spec)
		}
	}
}

func TestLogBufferKeepsTheTail(t *testing.T) {
	b := newLogBuffer(8)
	b.Write([]byte("0123456789"))
	b.Write([]byte("ab"))
	if b.String() != "456789ab" {
		t.Errorf("tail %q", b.String())
	}
	b.Reset()
	if b.String() != "" {
		t.Error("reset kept output")
	}
}

// The embedded CUDA shim must at least be valid Python; its behaviour is checked against real torch by hand.
func TestCUDAShimCompiles(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	path := filepath.Join(t.TempDir(), "sitecustomize.py")
	if err := os.WriteFile(path, cudaShim, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(python, "-c", "import sys, py_compile; py_compile.compile(sys.argv[1], doraise=True)", path).CombinedOutput(); err != nil {
		t.Fatalf("shim does not compile: %v\n%s", err, out)
	}
	// It installs its import hook at startup and imports nothing heavy by itself.
	cmd := exec.Command(python, "-c", "import sys; print(any(type(f).__name__ == '_TorchHook' for f in sys.meta_path), 'torch' in sys.modules)")
	cmd.Env = append(os.Environ(), "PYTHONPATH="+filepath.Dir(path))
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "True False" {
		t.Errorf("startup with the shim: %q %v", out, err)
	}
}
