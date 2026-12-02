// Package spaces builds and runs the hub's Spaces as local Docker containers.
package spaces

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Runtime stages, as the Hub reports them.
const (
	StageStopped      = "STOPPED"
	StagePaused       = "PAUSED"
	StageBuilding     = "BUILDING"
	StageAppStarting  = "APP_STARTING"
	StageRunning      = "RUNNING"
	StageBuildError   = "BUILD_ERROR"
	StageRuntimeError = "RUNTIME_ERROR"
	StageConfigError  = "CONFIG_ERROR"
)

const (
	labelSpace = "huggingfox.space"
	labelPort  = "huggingfox.space.port"
	labelSHA   = "huggingfox.space.sha"
)

type Config struct {
	Docker       string            // Engine API socket
	Network      string            // network Space containers join; the hub must reach them on it
	BuildNetwork string            // network for build steps, e.g. host behind a local proxy; Docker's default when empty
	HubURL       string            // hub base URL as seen from inside Space containers (their HF_ENDPOINT)
	URLTemplate  string            // public app URL, with {subdomain} replaced, e.g. http://{subdomain}.localhost:7860
	HFMount      string            // hf-mount-fuse binary; empty disables mounting linked repositories
	Entrypoint   string            // static huggingfox binary copied into containers that mount
	WorkDir      string            // scratch space for build contexts
	BuildArgs    map[string]string // passed to every build, e.g. PIP_EXTRA_INDEX_URL
	StartupWait  time.Duration     // how long an app may take to listen; 0 means 30 minutes
	GPUs         string            // NVIDIA GPUs for Space containers: "all" or device IDs; empty for none
	AMDGPUs      string            // AMD GPUs through ROCm: "all" or /dev/dri render nodes (renderD128,...); empty for none
	CUDAShim     bool              // map CUDA calls to the CPU in containers without a usable GPU
	ExtraEnv     []string          // added to every Space container, e.g. HSA_OVERRIDE_GFX_VERSION
}

// Runtime is the Hub's SpaceRuntime.
type Runtime struct {
	Stage        string          `json:"stage"`
	Hardware     RuntimeHardware `json:"hardware"`
	ErrorMessage string          `json:"errorMessage,omitempty"`
	SHA          string          `json:"sha,omitempty"`
	Host         string          `json:"host,omitempty"`
	Subdomain    string          `json:"subdomain,omitempty"`
	Mounts       []Mount         `json:"mounts,omitempty"`
}

type RuntimeHardware struct {
	Current   *string `json:"current"`
	Requested *string `json:"requested"`
}

type space struct {
	id, subdomain string
	stage, err    string
	sha           string
	ip            string
	port          int
	container     string
	mounts        []Mount
	buildLog      *logBuffer
	cancel        context.CancelFunc
	gen           int
}

type Manager struct {
	cfg    Config
	docker *Docker
	hub    *hubClient
	mu     sync.Mutex
	spaces map[string]*space // by repository id
	bySub  map[string]*space
	// How often a running container is checked; also the startup probe interval.
	watchEvery time.Duration
}

// ErrTwoGPUVendors rejects a configuration passing both NVIDIA and AMD GPUs.
var ErrTwoGPUVendors = errors.New("spaces: NVIDIA and AMD GPUs cannot both be passed to Space containers")

func NewManager(cfg Config, hub http.Handler) *Manager {
	if cfg.Network == "" {
		cfg.Network = "bridge"
	}
	if cfg.StartupWait == 0 {
		cfg.StartupWait = 30 * time.Minute
	}
	return &Manager{cfg: cfg, docker: NewDocker(cfg.Docker), hub: newHubClient(hub), spaces: map[string]*space{}, bySub: map[string]*space{}, watchEvery: 5 * time.Second}
}

var nonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// Subdomain derives the app host label from a Space id the way huggingface.co does: gradio/hello_world -> gradio-hello-world.
func Subdomain(id string) string {
	s := strings.Trim(nonAlnum.ReplaceAllString(strings.ToLower(id), "-"), "-")
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-")
	}
	return s
}

func (m *Manager) host(sub string) string {
	if m.cfg.URLTemplate == "" {
		return ""
	}
	return strings.ReplaceAll(m.cfg.URLTemplate, "{subdomain}", sub)
}

func (m *Manager) get(id string) *space {
	s, ok := m.spaces[id]
	if !ok {
		s = &space{id: id, subdomain: Subdomain(id), stage: StageStopped, buildLog: newLogBuffer(1 << 20)}
		m.spaces[id] = s
		if _, taken := m.bySub[s.subdomain]; !taken {
			m.bySub[s.subdomain] = s
		}
	}
	return s
}

// accelerator names the hardware Space containers get, as the runtime's current hardware.
func (m *Manager) accelerator() string {
	switch {
	case m.cfg.GPUs != "":
		return "local-nvidia"
	case m.cfg.AMDGPUs != "":
		return "local-amd"
	}
	return "local-cpu"
}

// Runtime reports a Space's state; a Space never started here is STOPPED.
func (m *Manager) Runtime(id string) Runtime {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.get(id)
	requested, current := "local", m.accelerator()
	rt := Runtime{Stage: s.stage, ErrorMessage: s.err, SHA: s.sha, Subdomain: s.subdomain, Mounts: s.mounts, Hardware: RuntimeHardware{Requested: &requested}}
	if s.stage == StageRunning || s.stage == StageAppStarting {
		rt.Hardware.Current = &current
	}
	rt.Host = m.host(s.subdomain)
	return rt
}

// Reconcile adopts Space containers left running by an earlier process and removes stopped ones.
func (m *Manager) Reconcile(ctx context.Context) error {
	ids, err := m.docker.List(ctx, labelSpace)
	if err != nil {
		return err
	}
	for _, cid := range ids {
		info, err := m.docker.Inspect(ctx, cid, m.cfg.Network)
		if err != nil {
			continue
		}
		id := info.Config.Labels[labelSpace]
		port, _ := strconv.Atoi(info.Config.Labels[labelPort])
		if !info.State.Running || id == "" || port == 0 || info.IP == "" {
			_ = m.docker.Remove(ctx, cid)
			continue
		}
		m.mu.Lock()
		s := m.get(id)
		s.stage, s.container, s.ip, s.port, s.sha = StageRunning, cid, info.IP, port, info.Config.Labels[labelSHA]
		s.gen++
		gen := s.gen
		runCtx, cancel := context.WithCancel(context.Background())
		s.cancel = cancel
		m.mu.Unlock()
		slog.InfoContext(ctx, "Adopted running Space", "space", id, "container", shortID(cid))
		go m.watch(runCtx, id, gen)
	}
	return nil
}

// Restart (re)builds a Space from its default branch and starts it; the work continues in the background.
func (m *Manager) Restart(id string) Runtime {
	m.mu.Lock()
	s := m.get(id)
	if s.cancel != nil {
		s.cancel()
	}
	s.gen++
	gen := s.gen
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.stage, s.err, s.mounts = StageBuilding, "", nil
	s.buildLog.Reset()
	m.mu.Unlock()
	go m.run(ctx, id, gen)
	return m.Runtime(id)
}

// Pause stops a Space and removes its container.
func (m *Manager) Pause(ctx context.Context, id string) (Runtime, error) {
	m.mu.Lock()
	s := m.get(id)
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.gen++
	s.stage, s.err, s.ip = StagePaused, "", ""
	m.mu.Unlock()
	err := m.removeContainers(ctx, id)
	return m.Runtime(id), err
}

// removeContainers removes every container of a Space; each start gets a fresh name, so one that
// resists removal does not block the next.
func (m *Manager) removeContainers(ctx context.Context, id string) error {
	ids, err := m.docker.List(ctx, labelSpace+"="+id)
	if err != nil {
		return err
	}
	var errs []error
	for _, cid := range ids {
		if err := m.docker.Remove(ctx, cid); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// update applies f to the Space unless a newer Restart or Pause superseded gen.
func (m *Manager) update(id string, gen int, f func(*space)) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.get(id)
	if s.gen != gen {
		return false
	}
	f(s)
	return true
}

func (m *Manager) fail(id string, gen int, stage string, err error) {
	slog.Warn("Space failed", "space", id, "stage", stage, "error", err)
	m.update(id, gen, func(s *space) {
		s.stage, s.err = stage, err.Error()
		fmt.Fprintf(s.buildLog, "\n%s: %v\n", stage, err)
	})
}

func shortID(id string) string { return id[:min(12, len(id))] }

func containerName(sub, sha string) string {
	var suffix [3]byte
	_, _ = rand.Read(suffix[:])
	return fmt.Sprintf("huggingfox-space-%s-%s-%x", sub, sha[:7], suffix)
}

func (m *Manager) run(ctx context.Context, id string, gen int) {
	m.mu.Lock()
	s := m.get(id)
	log, sub := s.buildLog, s.subdomain
	m.mu.Unlock()

	sha, err := m.hub.revision(ctx, "spaces", id, "main")
	if err != nil {
		m.fail(id, gen, StageConfigError, err)
		return
	}
	m.update(id, gen, func(s *space) { s.sha = sha })
	fmt.Fprintf(log, "Fetching %s@%s\n", id, sha)
	dir := filepath.Join(m.cfg.WorkDir, "build", sub)
	if err := os.RemoveAll(dir); err != nil {
		m.fail(id, gen, StageBuildError, err)
		return
	}
	files, err := m.hub.download(ctx, id, sha, dir)
	if err != nil {
		m.fail(id, gen, StageBuildError, err)
		return
	}
	readme, err := os.ReadFile(filepath.Join(dir, "README.md"))
	if err != nil {
		m.fail(id, gen, StageConfigError, errors.New("the Space has no README.md"))
		return
	}
	card, err := ParseCard(readme)
	if err != nil {
		m.fail(id, gen, StageConfigError, err)
		return
	}
	has := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))
		return err == nil
	}
	port, dockerfile, extra := 7860, "", map[string][]byte{}
	if card.SDK == "docker" {
		if !has("Dockerfile") {
			m.fail(id, gen, StageConfigError, errors.New("a docker Space needs a Dockerfile"))
			return
		}
		port = card.AppPort
	} else {
		if !has(card.AppFile) {
			m.fail(id, gen, StageConfigError, fmt.Errorf("app_file %q is missing", card.AppFile))
			return
		}
		dockerfile = ".huggingfox.Dockerfile"
		needsGit := false
		for _, name := range []string{"requirements.txt", "pre-requirements.txt"} {
			if data, err := os.ReadFile(filepath.Join(dir, name)); err == nil && strings.Contains(string(data), "git+") {
				needsGit = true
			}
		}
		extra[dockerfile] = []byte(card.dockerfile(has, needsGit))
		fmt.Fprintf(log, "Generated %s for sdk %s %s:\n%s\n", dockerfile, card.SDK, card.SDKVersion, extra[dockerfile])
	}

	tag := "huggingfox-space-" + sub + ":" + sha[:12]
	fmt.Fprintf(log, "Building %s\n", tag)
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(tarDir(pw, dir, extra)) }()
	err = m.docker.Build(ctx, pr, tag, dockerfile, m.cfg.BuildNetwork, m.cfg.BuildArgs, log)
	pr.Close()
	if err != nil {
		m.fail(id, gen, StageBuildError, err)
		return
	}

	var mounts []Mount
	if m.cfg.HFMount != "" && m.cfg.Entrypoint != "" {
		mounts = m.hub.discoverMounts(ctx, card, dir, files)
		for _, mt := range mounts {
			fmt.Fprintf(log, "Mounting %s %s@%s at %s\n", mt.Type, mt.ID, mt.Revision, mountPoint(mt))
		}
	}
	_ = os.RemoveAll(dir)

	if err := m.removeContainers(ctx, id); err != nil {
		fmt.Fprintf(log, "Could not remove the previous container: %v\n", err)
	}
	name := containerName(sub, sha)
	ns, repo, _ := strings.Cut(id, "/")
	spec := containerSpec{
		Name:  name,
		Image: tag,
		Env: []string{
			"HF_ENDPOINT=" + m.cfg.HubURL,
			"SPACE_ID=" + id,
			"SPACE_AUTHOR_NAME=" + ns,
			"SPACE_REPO_NAME=" + repo,
			"SPACE_HOST=" + strings.TrimPrefix(strings.TrimPrefix(m.host(sub), "https://"), "http://"),
			"PORT=" + strconv.Itoa(port),
		},
		Labels:  map[string]string{labelSpace: id, labelPort: strconv.Itoa(port), labelSHA: sha},
		Network: m.cfg.Network,
		GPUs:    m.cfg.GPUs,
		AMDGPUs: m.cfg.AMDGPUs,
	}
	var img imageConfig
	if len(mounts) > 0 || m.cfg.CUDAShim {
		if img, err = m.docker.ImageConfig(ctx, tag); err != nil {
			m.fail(id, gen, StageRuntimeError, err)
			return
		}
	}
	spec.Env = append(spec.Env, m.cfg.ExtraEnv...)
	if m.cfg.CUDAShim {
		pythonPath := shimDir
		for _, kv := range img.Env {
			if v, ok := strings.CutPrefix(kv, "PYTHONPATH="); ok && v != "" {
				pythonPath += ":" + v
			}
		}
		spec.Env = append(spec.Env, "PYTHONPATH="+pythonPath)
	}
	if len(mounts) > 0 {
		raw, _ := json.Marshal(mounts)
		spec.Entrypoint = []string{toolsDir + "/huggingfox", "space-entrypoint", "--"}
		spec.Cmd = append(append([]string{}, img.Entrypoint...), img.Cmd...)
		spec.User = "0:0"
		spec.Fuse = true
		spec.Env = append(spec.Env, envMounts+"="+string(raw), envHub+"="+m.cfg.HubURL, envUser+"="+img.User, "HF_HUB_CACHE="+hubCache)
	}
	cid, err := m.docker.Create(ctx, spec)
	if err != nil {
		m.fail(id, gen, StageRuntimeError, err)
		return
	}
	if len(mounts) > 0 || m.cfg.CUDAShim {
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(m.toolsArchive(pw, len(mounts) > 0, m.cfg.CUDAShim)) }()
		err := m.docker.CopyTo(ctx, cid, "/", pr)
		pr.Close()
		if err != nil {
			m.fail(id, gen, StageRuntimeError, fmt.Errorf("copy tools into the container: %w", err))
			return
		}
	}
	if err := m.docker.Start(ctx, cid); err != nil {
		m.fail(id, gen, StageRuntimeError, err)
		return
	}
	info, err := m.docker.Inspect(ctx, cid, m.cfg.Network)
	if err != nil {
		m.fail(id, gen, StageRuntimeError, err)
		return
	}
	if !m.update(id, gen, func(s *space) {
		s.stage, s.container, s.ip, s.port, s.mounts = StageAppStarting, cid, info.IP, port, mounts
	}) {
		return
	}
	fmt.Fprintf(log, "Started container %s at %s:%d\n", shortID(cid), info.IP, port)

	deadline := time.Now().Add(m.cfg.StartupWait)
	for {
		if ctx.Err() != nil {
			return
		}
		st, err := m.docker.Inspect(ctx, cid, m.cfg.Network)
		if err != nil || !st.State.Running {
			m.fail(id, gen, StageRuntimeError, m.exitError(cid, st, err))
			return
		}
		if conn, err := net.DialTimeout("tcp", net.JoinHostPort(st.IP, strconv.Itoa(port)), time.Second); err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			m.fail(id, gen, StageRuntimeError, fmt.Errorf("the app did not listen on port %d within %s", port, m.cfg.StartupWait))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
	if m.update(id, gen, func(s *space) { s.stage = StageRunning }) {
		slog.Info("Space running", "space", id, "host", m.host(sub))
		m.watch(ctx, id, gen)
	}
}

// watch marks a running Space RUNTIME_ERROR when its container stops.
func (m *Manager) watch(ctx context.Context, id string, gen int) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(m.watchEvery):
		}
		m.mu.Lock()
		cid := m.get(id).container
		m.mu.Unlock()
		st, err := m.docker.Inspect(ctx, cid, m.cfg.Network)
		if ctx.Err() != nil {
			return
		}
		if err != nil || !st.State.Running {
			m.fail(id, gen, StageRuntimeError, m.exitError(cid, st, err))
			return
		}
	}
}

func (m *Manager) exitError(cid string, st containerInfo, err error) error {
	if err != nil {
		return err
	}
	tail, _ := m.docker.Logs(context.Background(), cid, 20)
	reason := fmt.Sprintf("the app exited with code %d", st.State.ExitCode)
	switch {
	case st.State.OOMKilled:
		reason = "the app ran out of memory and was killed (exit 137): give Docker more memory, or run a smaller model"
	case st.State.ExitCode == 137:
		reason = "the app was killed (exit 137), most often because it ran out of memory: give Docker more memory, or run a smaller model"
	}
	return fmt.Errorf("%s\n%s", reason, strings.TrimSpace(tail))
}

// toolsArchive packs what a container gets under /.hfx: the mount tools when it mounts, the CUDA shim when on.
func (m *Manager) toolsArchive(w io.Writer, mountTools, shim bool) error {
	tw := tar.NewWriter(w)
	dir := strings.TrimPrefix(toolsDir, "/")
	if err := tw.WriteHeader(&tar.Header{Name: dir + "/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		return err
	}
	if mountTools {
		for name, src := range map[string]string{"huggingfox": m.cfg.Entrypoint, "hf-mount-fuse": m.cfg.HFMount} {
			f, err := os.Open(src)
			if err != nil {
				return err
			}
			fi, err := f.Stat()
			if err != nil {
				f.Close()
				return err
			}
			if err := tw.WriteHeader(&tar.Header{Name: dir + "/" + name, Mode: 0o755, Size: fi.Size()}); err != nil {
				f.Close()
				return err
			}
			_, err = io.Copy(tw, f)
			f.Close()
			if err != nil {
				return err
			}
		}
	}
	if shim {
		py := strings.TrimPrefix(shimDir, "/")
		if err := tw.WriteHeader(&tar.Header{Name: py + "/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: py + "/sitecustomize.py", Mode: 0o644, Size: int64(len(cudaShim))}); err != nil {
			return err
		}
		if _, err := tw.Write(cudaShim); err != nil {
			return err
		}
	}
	return tw.Close()
}

// BuildLog returns the latest build output of a Space.
func (m *Manager) BuildLog(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.get(id).buildLog.String()
}

// RunLog returns the tail of a Space container's output.
func (m *Manager) RunLog(ctx context.Context, id string) (string, error) {
	m.mu.Lock()
	cid := m.get(id).container
	m.mu.Unlock()
	if cid == "" {
		return "", nil
	}
	return m.docker.Logs(ctx, cid, 1000)
}

// target returns the address of the running app behind a subdomain.
func (m *Manager) target(sub string) (id, addr string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, found := m.bySub[sub]
	if !found || s.stage != StageRunning || s.ip == "" {
		return "", "", false
	}
	return s.id, net.JoinHostPort(s.ip, strconv.Itoa(s.port)), true
}

// logBuffer keeps the last max bytes written.
type logBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newLogBuffer(max int) *logBuffer { return &logBuffer{max: max} }

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - b.max; over > 0 {
		b.buf = append(b.buf[:0], b.buf[over:]...)
	}
	return len(p), nil
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func (b *logBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = b.buf[:0]
}
