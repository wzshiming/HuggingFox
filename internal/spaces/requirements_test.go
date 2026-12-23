package spaces

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestReadRequirements(t *testing.T) {
	linux, mac, nvidia := machine{os: "linux", arch: "amd64"}, machine{os: "darwin", arch: "arm64"}, machine{os: "linux", gpu: "nvidia"}
	for _, tc := range []struct {
		name, in   string
		m          machine
		want       []string
		otherIndex bool
	}{
		{"plain", "numpy==1.26 # why\n\n# note\nrequests>=2\r\n", linux, []string{"numpy==1.26", "requests>=2"}, false},
		{"CUDA pins", "--extra-index-url https://download.pytorch.org/whl/cu118\n-f https://download.pytorch.org/whl/torch_stable.html\ntorch==2.1.0+cu118\ntorchvision == 0.16.0+cu118\n", linux, []string{"torch==2.1.0", "torchvision == 0.16.0"}, false},
		{"CUDA wheel", "https://download.pytorch.org/whl/cu121/torch-2.3.1%2Bcu121-cp310-cp310-linux_x86_64.whl\n", mac, []string{"torch==2.3.1"}, false},
		{"kept with a GPU", "--extra-index-url https://download.pytorch.org/whl/cu118\ntorch==2.1.0+cu118\nxformers\n", nvidia, []string{"--extra-index-url https://download.pytorch.org/whl/cu118", "torch==2.1.0+cu118", "xformers"}, true},
		{"CUDA only", "flash_attn==2.5\nxFormers\nnvidia-cublas-cu12\ncupy-cuda12x\nnvidia-ml-py\ntriton>=2\n", linux, []string{"nvidia-ml-py"}, false},
		{"replacements", "onnxruntime-gpu==1.18\nonnxruntime-gpu[cuda]\nfaiss-gpu==1.7.2\ndecord\nbitsandbytes==0.41\n", mac, []string{"onnxruntime==1.18", "onnxruntime", "faiss-cpu", "eva-decord", "bitsandbytes>=0.49"}, false},
		{"Linux keeps its builds", "decord\nbitsandbytes==0.41\n", linux, []string{"decord", "bitsandbytes==0.41"}, false},
		{"Linux wheel", "./gsplat-1.0-cp310-cp310-linux_x86_64.whl\nhttps://x.example/a-1-cp310-manylinux_2_17_x86_64.whl\nnumpy\n", mac, []string{"numpy"}, false},
		{"addresses", "git+https://github.com/openai/CLIP.git\nclip @ git+https://github.com/openai/CLIP.git\n-e .\n", linux, []string{"git+https://github.com/openai/CLIP.git", "clip @ git+https://github.com/openai/CLIP.git", "-e ."}, false},
		{"malformed option", "-f --extra-index-url https://x.example\nnumpy\n", linux, []string{"numpy"}, false},
		{"other index", "--extra-index-url=https://x.example/simple\nnumpy\n", linux, []string{"--extra-index-url=https://x.example/simple", "numpy"}, true},
		{"included", "-r more.txt\n-r ../../etc/passwd\n", linux, []string{"torch==2.0", "-r ../../etc/passwd"}, false},
	} {
		dir := t.TempDir()
		for name, content := range map[string]string{"requirements.txt": tc.in, "more.txt": "torch==2.0+cu117\n-r more.txt\n"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		got := readRequirements(dir, "requirements.txt", tc.m)
		if !slices.Equal(got.lines, tc.want) || got.otherIndex != tc.otherIndex {
			t.Errorf("%s: %q (other index %v), want %q", tc.name, got.lines, got.otherIndex, tc.want)
		}
	}
	if got := readRequirements(t.TempDir(), "requirements.txt", linux); len(got.lines) != 0 {
		t.Errorf("missing file: %q", got.lines)
	}
}

func TestSDKPackages(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte("import gradio\nimport spaces\nfrom datasets import load_dataset\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		card   Card
		listed map[string]bool
		want   []string
		pin    string
	}{
		{Card{SDK: "gradio", SDKVersion: "5.31.0"}, map[string]bool{"datasets": false}, []string{"gradio[oauth,mcp]==5.31.0", "huggingface_hub", "requests", "spaces", "setuptools<81"}, "gradio[oauth,mcp]==5.31.0"},
		{Card{SDK: "streamlit"}, map[string]bool{"setuptools": true, "spaces": true, "datasets": true}, []string{"streamlit", "huggingface_hub", "requests"}, ""},
		{Card{SDK: "static"}, nil, nil, ""},
	} {
		if got, pin := sdkPackages(tc.card, dir, []string{"app.py"}, tc.listed); !slices.Equal(got, tc.want) || pin != tc.pin {
			t.Errorf("sdkPackages(%+v) = %q %q, want %q %q", tc.card, got, pin, tc.want, tc.pin)
		}
	}
}

func TestAttempts(t *testing.T) {
	date := func(s string) time.Time { d, _ := time.Parse(time.DateOnly, s); return d }
	gradio := Card{SDK: "gradio", SDKVersion: "3.27.0"}
	got := attempts(gradio, map[string]bool{"numpy": true, "pandas": false}, date("2023-08-01"), date("2023-04-15"))
	if len(got) != 5 {
		t.Fatalf("%d attempts: %+v", len(got), got)
	}
	first := strings.Join(got[0].args, " ")
	for _, want := range []string{"--exclude-newer 2023-08-02", "torch=2023-10-16", "gradio-client=2023-05-16", "pandas=2023-05-16"} {
		if !strings.Contains(first, want) {
			t.Errorf("first attempt lacks %q: %s", want, first)
		}
	}
	if strings.Contains(first, "numpy=") {
		t.Errorf("a version the Space asks for is cut off: %s", first)
	}
	if !slices.Contains(got[1].caps, "pydantic<2") || !got[2].split || len(got[2].args) == 0 || !got[3].split || len(got[3].args) != 0 || len(got[3].caps) == 0 || len(got[4].args)+len(got[4].caps) != 0 {
		t.Errorf("later attempts %+v", got[1:])
	}
	// Recent commits keep PyTorch's own dates, and a current SDK needs no date of its own.
	got = attempts(Card{SDK: "gradio", SDKVersion: "6.0.0"}, nil, date("2026-01-10"), date("2026-01-01"))
	if len(got) != 3 || !slices.Equal(got[0].args, []string{"--exclude-newer", "2026-01-11"}) {
		t.Errorf("current Space: %+v", got)
	}
	if got := attempts(gradio, nil, time.Time{}, time.Time{}); len(got) != 3 || len(got[0].caps) == 0 {
		t.Errorf("without dates: %+v", got)
	}
	if got := attempts(Card{SDK: "streamlit"}, nil, time.Time{}, time.Time{}); len(got) != 1 {
		t.Errorf("without dates: %+v", got)
	}
}

func TestMissingPrograms(t *testing.T) {
	none := func(string) (string, error) { return "", errors.New("not found") }
	if got := missingPrograms("ffmpeg\nlibgl1 espeak-ng=1.5 # voices\n", "darwin", none); got != "The Space uses ffmpeg, espeak-ng, which this computer lacks. Install with: brew install ffmpeg; brew install espeak-ng" {
		t.Error(got)
	}
	if got := missingPrograms("ffmpeg\n", "linux", func(string) (string, error) { return "/usr/bin/ffmpeg", nil }); got != "" {
		t.Error(got)
	}
}

func TestWeightBytes(t *testing.T) {
	f := func(path string, size int64) treeEntry { return treeEntry{Type: "file", Path: path, Size: size} }
	for name, tc := range map[string]struct {
		entries []treeEntry
		want    int64
	}{
		"sharded, with copies":  {[]treeEntry{f("model-1.safetensors", 5), f("model-2.safetensors", 4), f("pytorch_model.bin", 9), f("consolidated.safetensors", 9), f("original/x.pth", 9), f("config.json", 100)}, 9},
		"diffusers pipeline":    {[]treeEntry{f("model_index.json", 1), f("flux.safetensors", 24), f("transformer/a.safetensors", 24), f("transformer/a.fp16.safetensors", 12), f("vae/b.safetensors", 1)}, 25},
		"only a half precision": {[]treeEntry{f("model_index.json", 1), f("unet/a.fp16.safetensors", 12)}, 12},
		"one file a precision":  {[]treeEntry{f("m-Q8.gguf", 8), f("m-Q4.gguf", 4), f("m-f16.gguf", 16)}, 4},
		"alternatives":          {[]treeEntry{f("small.pt", 1), f("large.pt", 3)}, 3},
		"no weights":            {[]treeEntry{f("README.md", 3)}, 0},
	} {
		if got := weightBytes(tc.entries); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
}

func TestVMStat(t *testing.T) {
	out := "Mach Virtual Memory Statistics: (page size of 16384 bytes)\nPages free:                    100.\nPages active:                  900.\nPages inactive:                 50.\nPages speculative:               5.\nPages purgeable:                 1.\n"
	if n := vmStatPages([]byte(out)); n != 156 {
		t.Errorf("%d pages", n)
	}
}
