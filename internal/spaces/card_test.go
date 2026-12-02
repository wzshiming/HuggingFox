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

func TestSDKPackages(t *testing.T) {
	for _, tc := range []struct {
		card Card
		want []string
	}{
		{Card{SDK: "gradio", SDKVersion: "5.31.0"}, []string{"gradio[oauth,mcp]==5.31.0", "spaces", "huggingface_hub", "requests"}},
		{Card{SDK: "streamlit"}, []string{"streamlit", "huggingface_hub", "requests"}},
		{Card{SDK: "static"}, nil},
	} {
		if got := sdkPackages(tc.card); !slices.Equal(got, tc.want) {
			t.Errorf("sdkPackages(%+v) = %q, want %q", tc.card, got, tc.want)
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
