package spaces

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// installPolicy is part of every environment's hash: raise it when what this file decides changes, so
// existing environments are remade.
const installPolicy = 1

// machine is what the choice of packages depends on.
type machine struct {
	os, arch string // GOOS, GOARCH
	gpu      string // "nvidia", "amd" or empty
}

// requirements is a Space's requirements.txt made installable on this computer.
type requirements struct {
	lines      []string
	names      map[string]bool // normalized names of the packages it lists; true when it asks for versions
	notes      []string        // what was changed, for the build log
	otherIndex bool            // it brings package indexes of its own
	read       map[string]bool // files read so far
}

func (r requirements) text() []byte { return []byte(strings.Join(r.lines, "\n") + "\n") }

var (
	requirementName = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]*)\s*(\[[^\]]*\])?\s*(.*)$`)
	nameSeparators  = regexp.MustCompile(`[-_.]+`)
	torchBuildTag   = regexp.MustCompile(`\+(cu[0-9]+|cpu|rocm[0-9.]+)\b`)
	torchWheelURL   = regexp.MustCompile(`download\.pytorch\.org/.*?/([a-z]+)-([0-9][0-9A-Za-z.]*)[^/]*\.whl`)
	linuxWheelURL   = regexp.MustCompile(`(manylinux|linux)[A-Za-z0-9_.]*\.whl`)
	importsSpaces   = regexp.MustCompile(`(?m)^\s*(import|from)\s+spaces\b`)
	importsTorch    = regexp.MustCompile(`(?m)^\s*(import|from)\s+torch\b`)
	importsDatasets = regexp.MustCompile(`(?m)^\s*(import|from)\s+datasets\b`)
)

func normalizeName(s string) string {
	return strings.ToLower(nameSeparators.ReplaceAllString(s, "-"))
}

// cudaOnly are packages that need an NVIDIA GPU, or its compiler, and that libraries use only when present.
var cudaOnly = []string{"flash-attn", "xformers", "triton", "deepspeed", "apex", "tensorrt"}

func isCUDAOnly(name string) bool {
	return slices.Contains(cudaOnly, name) ||
		strings.HasPrefix(name, "nvidia-") && name != "nvidia-ml-py" ||
		strings.HasPrefix(name, "cuda-") || strings.HasPrefix(name, "cupy")
}

// withoutGPU are the packages that do the same without a GPU.
var withoutGPU = map[string]string{
	"onnxruntime-gpu":  "onnxruntime",
	"tensorflow-gpu":   "tensorflow",
	"paddlepaddle-gpu": "paddlepaddle",
	"faiss-gpu":        "faiss-cpu",
}

// readRequirements reads a requirements file of the Space in dir, with the files it includes, and drops
// or replaces what cannot be installed on m. A missing file has no requirements.
func readRequirements(dir, name string, m machine) requirements {
	r := requirements{names: map[string]bool{}, read: map[string]bool{}}
	r.include(dir, name, m)
	return r
}

func (r *requirements) include(dir, name string, m machine) {
	if r.read[name] {
		return
	}
	r.read[name] = true
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		return
	}
	text := strings.ReplaceAll(strings.TrimPrefix(string(data), "\ufeff"), "\r\n", "\n")
	for _, line := range strings.Split(strings.ReplaceAll(text, "\\\n", " "), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i := strings.Index(line, " #"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if strings.HasPrefix(line, "-") {
			r.option(dir, line, m)
		} else if line = r.requirement(line, m); line != "" {
			r.lines = append(r.lines, line)
		}
	}
}

func (r *requirements) option(dir, line string, m machine) {
	i := strings.IndexAny(line, " =\t")
	if i < 0 {
		r.lines = append(r.lines, line)
		return
	}
	opt, value := line[:i], strings.TrimSpace(strings.TrimLeft(line[i:], " =\t"))
	switch opt {
	case "-r", "--requirement":
		// Included files get the same treatment. Paths in them are relative to them, so only a neighbour is inlined.
		if filepath.IsLocal(filepath.FromSlash(value)) && path.Dir(value) == "." {
			r.include(dir, path.Clean(value), m)
			return
		}
	case "-i", "--index-url", "--extra-index-url", "-f", "--find-links":
		if strings.HasPrefix(value, "-") {
			r.notef("Dropping %q: it names no address", line)
			return
		}
		// Without an NVIDIA GPU these hold the wrong builds, and uv would look for other packages there too.
		if m.gpu != "nvidia" && strings.Contains(value, "download.pytorch.org") {
			r.notef("Dropping %q: PyTorch comes from where this computer's build is", line)
			return
		}
		r.otherIndex = true
	case "--trusted-host", "--use-feature", "--prefer-binary":
		return // pip's; uv rejects or ignores them
	}
	r.lines = append(r.lines, line)
}

func (r *requirements) requirement(line string, m machine) string {
	if m.gpu != "nvidia" {
		if w := torchWheelURL.FindStringSubmatch(line); w != nil {
			r.notef("Replacing the CUDA build %s with %s==%s", line, w[1], w[2])
			line = w[1] + "==" + w[2]
		}
	}
	if m.os != "linux" && linuxWheelURL.MatchString(line) {
		r.notef("Dropping %s: it is built for Linux", line)
		return ""
	}
	parts := requirementName.FindStringSubmatch(line)
	if parts == nil || strings.Contains(parts[1], "://") || strings.HasPrefix(parts[3], "://") || strings.HasPrefix(parts[3], "+") || strings.HasPrefix(parts[3], "/") {
		return line // an address or a path
	}
	name, rest := normalizeName(parts[1]), parts[3]
	if m.gpu != "nvidia" {
		if isCUDAOnly(name) {
			r.notef("Dropping %s: it needs an NVIDIA GPU", name)
			return ""
		}
		if with, ok := withoutGPU[name]; ok {
			if name == "faiss-gpu" { // its versions are not faiss-cpu's
				rest = ""
			}
			r.notef("Replacing %s with %s", name, with)
			name, line = with, with+rest
		}
		if !strings.HasPrefix(rest, "@") {
			if plain := torchBuildTag.ReplaceAllString(line, ""); plain != line {
				r.notef("Replacing %s with %s", line, plain)
				line = plain
			}
		}
	}
	if m.os == "darwin" {
		switch name {
		case "decord": // no wheels for Apple silicon
			r.notef("Replacing decord with eva-decord")
			line = "eva-decord"
		case "bitsandbytes": // macOS wheels start at 0.49
			if rest != "" {
				r.notef("Replacing %s with a bitsandbytes that has a macOS build", line)
				line = "bitsandbytes>=0.49"
			}
		}
	}
	r.names[name] = r.names[name] || strings.ContainsAny(rest, "=<>~@")
	return line
}

func (r *requirements) notef(format string, args ...any) {
	r.notes = append(r.notes, fmt.Sprintf(format, args...))
}

// sdkPackages is what a Space gets on top of its requirements, as on huggingface.co, and the
// SDK's pinned name there, which wins over requirements.txt.
func sdkPackages(c Card, dir string, files []string, listed map[string]bool) (packages []string, pin string) {
	version := ""
	if c.SDKVersion != "" {
		version = "==" + c.SDKVersion
	}
	switch c.SDK {
	case "gradio":
		packages = []string{"gradio[oauth,mcp]" + version, "huggingface_hub", "requests"}
		if version != "" {
			pin = packages[0] // an override replaces the extras too
		}
	case "streamlit":
		packages = []string{"streamlit" + version, "huggingface_hub", "requests"}
		if version != "" {
			pin = packages[0]
		}
	default:
		return nil, ""
	}
	// huggingface.co's images have these; here only the Spaces that use them pay for them.
	for _, extra := range []struct {
		name    string
		imports *regexp.Regexp
	}{{"spaces", importsSpaces}, {"datasets", importsDatasets}} {
		if _, ok := listed[extra.name]; !ok && importedBy(dir, files, extra.imports) {
			packages = append(packages, extra.name)
		}
	}
	// ZeroGPU Spaces find PyTorch installed.
	if _, ok := listed["torch"]; !ok && importedBy(dir, files, importsSpaces) && importedBy(dir, files, importsTorch) {
		packages = append(packages, "torch")
	}
	// pkg_resources, which many older packages import, left setuptools in version 82.
	if _, ok := listed["setuptools"]; !ok {
		packages = append(packages, "setuptools<81")
	}
	return packages, pin
}

func importedBy(dir string, files []string, pattern *regexp.Regexp) bool {
	for _, f := range files {
		if !strings.HasSuffix(f, ".py") {
			continue
		}
		if src, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f))); err == nil && pattern.Match(src) {
			return true
		}
	}
	return false
}

// sdkFamily are the packages gradio and streamlit are built on, mostly without an upper bound: later
// releases of them removed what earlier SDKs use. An old SDK gets them as they were at its release.
var sdkFamily = []string{
	"gradio-client", "huggingface-hub", "fastapi", "starlette", "pydantic", "pydantic-core", "uvicorn", "httpx", "httpcore", "websockets",
	"python-multipart", "jinja2", "markupsafe", "altair", "matplotlib", "numpy", "pandas", "protobuf", "aiohttp",
}

// sdkCaps bound the same packages where the SDK's release date is unknown or its date cannot be met.
func sdkCaps(c Card) []string {
	if c.SDK != "gradio" || c.SDKVersion == "" {
		return nil
	}
	var v [2]int
	for i, s := range strings.SplitN(c.SDKVersion, ".", 3) {
		if i < 2 {
			v[i], _ = strconv.Atoi(s)
		}
	}
	before := func(major, minor int) bool { return v[0] < major || v[0] == major && v[1] < minor }
	var caps []string
	if before(5, 7) {
		caps = append(caps, "huggingface-hub<1") // HfFolder
	}
	if before(5, 3) {
		caps = append(caps, "starlette<1", "pydantic<2.11")
	}
	if before(4, 0) {
		caps = append(caps, "gradio-client<0.8", "httpx<0.28", "numpy<2")
	}
	if before(3, 40) {
		caps = append(caps, "pydantic<2")
	}
	return caps
}

// attempt is one way to resolve a Space's requirements.
type attempt struct {
	why  string
	args []string
	caps []string
	// split installs the SDK after the requirements instead of with them, whatever the two disagree on:
	// huggingface.co did so for years, and Spaces with such conflicts run there.
	split bool
}

// torchIndexStart: the PyTorch index dates everything older than this with this day, so an earlier
// cutoff would leave no PyTorch at all.
var torchIndexStart = time.Date(2023, 10, 15, 0, 0, 0, 0, time.UTC)

// attempts lists how to resolve packages, most faithful first: as of the Space's last commit, which is
// what it was built and tested with, down to today's packages. Packages that do not go together fail to
// resolve within seconds, and the next attempt asks for less.
func attempts(card Card, listed map[string]bool, committed, sdkReleased time.Time) []attempt {
	day := func(t time.Time) string { return t.UTC().AddDate(0, 0, 1).Format(time.DateOnly) }
	caps := sdkCaps(card)
	var out []attempt
	if !committed.IsZero() {
		args := []string{"--exclude-newer", day(committed)}
		if committed.Before(torchIndexStart) {
			for _, p := range []string{"torch", "torchvision", "torchaudio"} {
				args = append(args, "--exclude-newer-package", p+"="+day(torchIndexStart))
			}
		}
		// Room for the fixes that follow a release.
		if era := sdkReleased.AddDate(0, 0, 30); !sdkReleased.IsZero() && era.Before(committed) {
			family := slices.Clone(args)
			for _, p := range sdkFamily {
				if !listed[p] { // versions the Space asks for are as recent as its last commit
					family = append(family, "--exclude-newer-package", p+"="+day(era))
				}
			}
			out = append(out, attempt{
				why:  fmt.Sprintf("packages as of the Space's last commit (%s), and %s's own as of its release (%s)", committed.Format(time.DateOnly), card.SDK, sdkReleased.Format(time.DateOnly)),
				args: family,
			})
		}
		out = append(out, attempt{why: fmt.Sprintf("packages as of the Space's last commit (%s)", committed.Format(time.DateOnly)), args: args, caps: caps})
		if card.SDKVersion != "" {
			out = append(out, attempt{why: fmt.Sprintf("packages as of the Space's last commit, then %s %s over them", card.SDK, card.SDKVersion), args: args, split: true})
		}
	} else if len(caps) > 0 {
		out = append(out, attempt{why: "today's packages, within what this " + card.SDK + " works with", caps: caps})
	}
	if len(caps) > 0 {
		out = append(out, attempt{why: "today's packages, within what this " + card.SDK + " works with, then " + card.SDK + " over them", caps: caps, split: true})
	}
	return append(out, attempt{why: "today's packages", split: card.SDKVersion != ""})
}

// released returns when a package version was published, from a package index (PEP 691 and 700); zero when
// it does not say.
func released(ctx context.Context, index, name, version string) time.Time {
	if name == "" || version == "" {
		return time.Time{}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	index = strings.TrimSuffix(cmp.Or(index, "https://pypi.org/simple"), "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, index+"/"+url.PathEscape(name)+"/", nil)
	if err != nil {
		return time.Time{}
	}
	req.Header.Set("Accept", "application/vnd.pypi.simple.v1+json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return time.Time{}
	}
	defer res.Body.Close()
	var project struct {
		Files []struct {
			Filename   string    `json:"filename"`
			UploadTime time.Time `json:"upload-time"`
		} `json:"files"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&project) != nil {
		return time.Time{}
	}
	for _, f := range project.Files {
		if strings.HasPrefix(f.Filename, name+"-"+version+"-") || f.Filename == name+"-"+version+".tar.gz" {
			return f.UploadTime
		}
	}
	return time.Time{}
}

// writeLines writes a file of one entry a line, for uv's --overrides, --excludes and --constraints.
func writeLines(path string, lines []string) error {
	var b bytes.Buffer
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
	return os.WriteFile(path, b.Bytes(), 0o644)
}
