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

// The embedded shim must at least be valid Python; its behaviour is checked against real torch by hand.
func TestShimCompiles(t *testing.T) {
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
	cmd := exec.Command(python, "-c", "import sys; print(any(type(f).__name__ == '_PatchHook' for f in sys.meta_path), 'torch' in sys.modules)")
	cmd.Env = append(os.Environ(), "PYTHONPATH="+filepath.Dir(path))
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "True False" {
		t.Errorf("startup with the shim: %q %v", out, err)
	}
}

// Patches survive a library probing for a module before importing it, and move hard-coded ports and
// public tunnels. The modules are stand-ins; the torch, transformers and diffusers patches are checked by hand.
func TestShimPatches(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	dir := t.TempDir()
	for name, content := range map[string]string{
		"shim/sitecustomize.py":   string(cudaShim),
		"lib/uvicorn/__init__.py": "",
		"lib/uvicorn/config.py":   "class Config:\n    def __init__(self, app, host='127.0.0.1', port=8000, log=None):\n        self.got = host, port, log\n",
		"lib/gradio/__init__.py":  "",
		"lib/gradio/blocks.py":    "class Blocks:\n    def launch(self, inline=None, share=False, server_name=None, server_port=None, **kwargs):\n        return share, server_name, server_port, kwargs\n",
		"lib/gradio/helpers.py":   "def create_examples(examples, cache_examples=None):\n    return cache_examples\n",
		"app.py": `import importlib.util
importlib.util.find_spec("uvicorn.config")
from uvicorn.config import Config
print(Config(None, "0.0.0.0", 7860, log=1).got, Config(None, port=9999).got)
from gradio.blocks import Blocks
print(Blocks().launch(None, True, server_port=7000, theme=2), Blocks().launch(server_port=7001))
from gradio.helpers import create_examples
print(create_examples([], cache_examples=True), create_examples([]))
`,
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(python, filepath.Join(dir, "app.py"))
	cmd.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(dir, "shim")+string(os.PathListSeparator)+filepath.Join(dir, "lib"), "PORT=4321")
	out, err := cmd.Output()
	want := "('127.0.0.1', 4321, 1) ('127.0.0.1', 9999, None)\n(False, '127.0.0.1', 4321, {'theme': 2}) (False, None, 7001, {})\nFalse None\n"
	if err != nil || string(out) != want {
		t.Errorf("got %q (%v), want %q", out, err, want)
	}
}
