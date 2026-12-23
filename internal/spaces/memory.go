package spaces

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// memory is this computer's memory in bytes, zero where unknown.
type memory struct{ total, available int64 }

// readMemory reads /proc/meminfo, within the container's limit if there is one.
func readMemory() memory {
	var m memory
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return darwinMemory()
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 {
			continue
		}
		kb, _ := strconv.ParseInt(f[1], 10, 64)
		switch f[0] {
		case "MemTotal:":
			m.total = kb << 10
		case "MemAvailable:":
			m.available = kb << 10
		}
	}
	number := func(path string) (int64, bool) {
		b, err := os.ReadFile(path)
		if err != nil {
			return 0, false
		}
		n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64) // "max" is no limit
		return n, err == nil
	}
	if limit, ok := number("/sys/fs/cgroup/memory.max"); ok && limit < m.total {
		m.total = limit
		if used, ok := number("/sys/fs/cgroup/memory.current"); ok {
			m.available = min(m.available, max(limit-used, 0))
		}
	}
	return m
}

var vmStatLine = regexp.MustCompile(`(?m)^Pages (free|inactive|speculative|purgeable):\s+([0-9]+)\.`)

// darwinMemory asks sysctl and vm_stat, which every macOS has.
func darwinMemory() memory {
	var m memory
	out, err := exec.Command("/usr/sbin/sysctl", "-n", "hw.memsize", "hw.pagesize").Output()
	if err != nil {
		return m
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return m
	}
	m.total, _ = strconv.ParseInt(f[0], 10, 64)
	page, _ := strconv.ParseInt(f[1], 10, 64)
	if out, err := exec.Command("/usr/bin/vm_stat").Output(); err == nil {
		m.available = vmStatPages(out) * page
	}
	return m
}

func vmStatPages(out []byte) (pages int64) {
	for _, l := range vmStatLine.FindAllSubmatch(out, -1) {
		n, _ := strconv.ParseInt(string(l[2]), 10, 64)
		pages += n
	}
	return pages
}

// MemoryNeed compares the weights of a Space's models with this computer's memory.
type MemoryNeed struct {
	Model       string `json:"model"`      // the largest model
	ModelBytes  int64  `json:"modelBytes"` // its weights, as stored
	TotalBytes  int64  `json:"totalBytes"` // the weights of every model the Space names, which it may not load together
	MemoryBytes int64  `json:"memoryBytes"`
	Blocked     bool   `json:"blocked"` // the Space was not started because of it
}

var (
	runsModels = regexp.MustCompile(`(?m)^\s*(?:import|from)\s+(torch|transformers|diffusers|sentence_transformers|onnxruntime|tensorflow|llama_cpp|vllm|jax|timm|mlx_lm)\b`)
	quantizes  = regexp.MustCompile(`load_in_[48]bit|BitsAndBytesConfig|GGUF|gguf|quantiz|TorchAoConfig`)
)

// modelLibraries are the packages that load models into memory, or bring one that does.
var modelLibraries = []string{
	"torch", "transformers", "diffusers", "accelerate", "sentence-transformers", "onnxruntime", "onnxruntime-gpu", "tensorflow",
	"llama-cpp-python", "vllm", "jax", "timm", "mlx-lm", "peft", "optimum", "ultralytics", "torchvision", "torchaudio",
}

// loadsModels reports whether a Space runs models itself: it installs a library for that and imports one. Many
// only name models, to list them or to call them elsewhere, some with import statements in the text they show.
func loadsModels(dir string, files []string) bool {
	names := readRequirements(dir, "requirements.txt", machine{gpu: "nvidia"}).names
	for _, lib := range modelLibraries {
		if _, ok := names[lib]; ok {
			return importedBy(dir, files, runsModels)
		}
	}
	return importedBy(dir, files, importsSpaces) && importedBy(dir, files, runsModels)
}

// memoryNeed estimates what the models of a Space take. nil means it loads none that the hub knows of.
func (c *hubClient) memoryNeed(ctx context.Context, models []Mount, dir string, files []string, total int64) *MemoryNeed {
	if total == 0 || !loadsModels(dir, files) {
		return nil
	}
	need := MemoryNeed{MemoryBytes: total}
	for _, m := range models {
		if m.Type != "models" {
			continue
		}
		var entries []treeEntry
		if err := c.getJSON(ctx, "/api/models/"+escapeID(m.ID)+"/tree/"+m.Revision+"?recursive=true", &entries); err != nil {
			continue
		}
		size := weightBytes(entries)
		need.TotalBytes += size
		if size > need.ModelBytes {
			need.Model, need.ModelBytes = m.ID, size
		}
	}
	if need.ModelBytes == 0 {
		return nil
	}
	// Only what cannot work is held back: one model larger than the memory, with nothing in the
	// Space's code that shrinks it.
	need.Blocked = need.ModelBytes > total && !importedBy(dir, files, quantizes)
	return &need
}

// tight reports whether the models fit only in the precision they are stored in: as float32, the default of
// older libraries, a half-precision model takes twice its size.
func (n *MemoryNeed) tight() bool { return n != nil && 2*n.ModelBytes > n.MemoryBytes*6/10 }

func (n *MemoryNeed) String() string {
	return fmt.Sprintf("%s has %s of weights and this computer has %s of memory", n.Model, gigabytes(n.ModelBytes), gigabytes(n.MemoryBytes))
}

func gigabytes(n int64) string { return fmt.Sprintf("%.1f GB", float64(n)/(1<<30)) }

// weightBytes is the size of the weights loading a model reads. Repositories hold the same weights in
// several formats and precisions, so this counts one of them, and the smaller where it cannot tell.
func weightBytes(entries []treeEntry) int64 {
	if n := countWeights(entries, true); n > 0 {
		return n
	}
	return countWeights(entries, false) // nothing but variants
}

func countWeights(entries []treeEntry, skipVariants bool) int64 {
	pipeline := false
	for _, e := range entries {
		pipeline = pipeline || e.Path == "model_index.json"
	}
	type group struct{ sum, largest, smallest int64 }
	formats := map[string]map[string]*group{} // extension, then folder
	for _, e := range entries {
		ext := strings.ToLower(filepath.Ext(e.Path))
		dir, name := path.Dir(e.Path), path.Base(e.Path)
		size := e.Size
		if e.LFS != nil {
			size = e.LFS.Size
		}
		switch ext {
		case ".safetensors", ".bin", ".pt", ".pth", ".ckpt", ".onnx", ".gguf", ".h5":
		default:
			continue
		}
		// diffusers pipelines load their components' folders; at the top are copies for other programs.
		if pipeline && dir == "." || !pipeline && dir != "." && ext != ".onnx" && ext != ".gguf" {
			continue
		}
		if strings.HasPrefix(name, "consolidated") || strings.HasPrefix(name, "training_args") || skipVariants && (strings.Contains(name, ".fp16.") || strings.Contains(name, "non_ema")) {
			continue
		}
		if formats[ext] == nil {
			formats[ext] = map[string]*group{}
		}
		g := formats[ext][dir]
		if g == nil {
			g = &group{smallest: size}
			formats[ext][dir] = g
		}
		g.sum += size
		g.largest, g.smallest = max(g.largest, size), min(g.smallest, size)
	}
	for _, ext := range []string{".safetensors", ".bin", ".gguf", ".onnx", ".pth", ".pt", ".ckpt", ".h5"} {
		var total int64
		for _, g := range formats[ext] {
			switch ext {
			case ".safetensors", ".bin":
				total += g.sum
			case ".gguf": // one file per precision
				if total == 0 || g.smallest < total {
					total = g.smallest
				}
			default: // alternatives
				total = max(total, g.largest)
			}
		}
		if total > 0 {
			return total
		}
	}
	return 0
}
