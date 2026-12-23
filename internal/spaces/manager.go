// Package spaces runs the hub's Spaces as processes on this computer, each in its own uv-made Python environment.
package spaces

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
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
	StageSleeping     = "SLEEPING" // stopped after a time without visitors; a visit starts it again
)

type Config struct {
	HubURL      string            // hub base URL as Space apps reach it (their HF_ENDPOINT)
	URLTemplate string            // public app URL, with {subdomain} replaced, e.g. http://{subdomain}.localhost:7860
	WorkDir     string            // where Spaces, their environments and the downloaded tools live
	BuildArgs   map[string]string // PIP_INDEX_URL and PIP_EXTRA_INDEX_URL for installing a Space's requirements
	StartupWait time.Duration     // how long an app may take to listen; 0 means 30 minutes
	CUDAShim    bool              // map CUDA calls to MPS or the CPU when there is no usable CUDA GPU
	ExtraEnv    []string          // added to every Space's environment
	ToolsDir    string            // downloaded uv and hf-mount-nfs, and their caches; WorkDir/tools when empty
	Sandbox     bool              // on macOS, run each app under sandbox-exec
	IdleTimeout time.Duration     // how long a running Space without visitors keeps running; 0 means forever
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
	Memory       *MemoryNeed     `json:"memory,omitempty"`
	Warnings     []string        `json:"warnings,omitempty"`
}

type RuntimeHardware struct {
	Current   *string `json:"current"`
	Requested *string `json:"requested"`
}

type space struct {
	id, subdomain string
	stage, err    string
	sha           string
	ref, addr     string // the running instance and its app address
	mounts        []Mount
	memory        *MemoryNeed
	warnings      []string
	visitors      int       // requests its app is answering
	lastVisit     time.Time // when the last one ended, or the app started
	buildLog      *logBuffer
	cancel        context.CancelFunc
	gen           int
	starting      sync.Mutex // held while the runner starts or cleans up this Space
}

type Manager struct {
	cfg    Config
	rn     runner
	hub    *hubClient
	mu     sync.Mutex
	spaces map[string]*space // by repository id
	bySub  map[string]*space
	// How often a running app is checked; also the startup probe interval.
	watchEvery time.Duration
	building   chan struct{} // one Space installs at a time: installs are what uses most memory and disk
	memory     func() memory
}

func NewManager(cfg Config, hub http.Handler) *Manager {
	if cfg.StartupWait == 0 {
		cfg.StartupWait = 30 * time.Minute
	}
	m := &Manager{cfg: cfg, hub: newHubClient(hub), spaces: map[string]*space{}, bySub: map[string]*space{}, watchEvery: 5 * time.Second,
		building: make(chan struct{}, 1), memory: readMemory}
	m.rn = newHostRunner(cfg, m.host)
	return m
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

// Runtime reports a Space's state; a Space never started here is STOPPED.
func (m *Manager) Runtime(id string) Runtime {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.get(id)
	requested, current := "local", m.rn.hardware()
	rt := Runtime{Stage: s.stage, ErrorMessage: s.err, SHA: s.sha, Subdomain: s.subdomain, Mounts: s.mounts, Memory: s.memory, Warnings: s.warnings, Hardware: RuntimeHardware{Requested: &requested}}
	if s.stage == StageRunning || s.stage == StageAppStarting {
		rt.Hardware.Current = &current
	}
	rt.Host = m.host(s.subdomain)
	return rt
}

// Reconcile adopts Space instances left running by an earlier process.
func (m *Manager) Reconcile(ctx context.Context) error {
	// Downloads a stopped hub left behind; running apps live elsewhere.
	_ = os.RemoveAll(filepath.Join(m.cfg.WorkDir, "build"))
	found, err := m.rn.adopt(ctx)
	if err != nil {
		return err
	}
	for _, a := range found {
		m.mu.Lock()
		s := m.get(a.id)
		s.stage, s.ref, s.addr, s.sha, s.mounts = StageRunning, a.ref, a.addr, a.sha, a.mounts
		s.lastVisit = time.Now()
		s.gen++
		gen := s.gen
		runCtx, cancel := context.WithCancel(context.Background())
		s.cancel = cancel
		m.mu.Unlock()
		slog.InfoContext(ctx, "Adopted running Space", "space", a.id, "instance", a.ref)
		go m.watch(runCtx, a.id, gen)
	}
	return nil
}

// Restart (re)builds a Space from its default branch and starts it; the work continues in the background.
// force starts it even when its models are larger than the memory.
func (m *Manager) Restart(id string, force bool) Runtime {
	m.mu.Lock()
	m.launch(m.get(id), "", force)
	m.mu.Unlock()
	return m.Runtime(id)
}

// launch starts a run of a Space at sha, or its latest commit when empty. The caller holds m.mu.
func (m *Manager) launch(s *space, sha string, force bool) {
	if s.cancel != nil {
		s.cancel()
	}
	s.gen++
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.stage, s.err, s.addr, s.mounts, s.memory, s.warnings = StageBuilding, "", "", nil, nil, nil
	s.buildLog.Reset()
	go m.run(ctx, s.id, s.gen, sha, force)
}

// wake starts a sleeping Space at the commit it ran at: a visitor may start only what a signed-in user did.
func (m *Manager) wake(sub string) (stage string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.bySub[sub]
	if !ok {
		return ""
	}
	if s.stage == StageSleeping {
		slog.Info("Waking Space", "space", s.id)
		m.launch(s, s.sha, true)
	}
	return s.stage
}

// sleep stops a running Space that nobody is visiting, unless that changed since.
func (m *Manager) sleep(id string, gen int, idle time.Duration) bool {
	m.mu.Lock()
	s := m.get(id)
	if s.gen != gen || s.stage != StageRunning || s.visitors > 0 || time.Since(s.lastVisit) < idle {
		m.mu.Unlock()
		return false
	}
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.gen++
	s.stage, s.addr = StageSleeping, ""
	m.mu.Unlock()
	slog.Info("Space sleeps", "space", id)
	if err := m.rn.stop(context.Background(), id); err != nil {
		slog.Warn("Could not stop a sleeping Space", "space", id, "error", err)
	}
	return true
}

// justUsed is how recent a visit keeps a Space from being put to sleep for another one.
const justUsed = time.Minute

// makeRoom puts Spaces nobody is visiting to sleep, longest unvisited first, until need bytes are free.
func (m *Manager) makeRoom(id string, need int64, log io.Writer) {
	for {
		if free := m.memory(); free.available == 0 || free.available >= need {
			return
		}
		m.mu.Lock()
		var oldest *space
		for _, s := range m.spaces {
			if s.id != id && s.stage == StageRunning && s.visitors == 0 && time.Since(s.lastVisit) > justUsed && (oldest == nil || s.lastVisit.Before(oldest.lastVisit)) {
				oldest = s
			}
		}
		var other string
		var gen int
		if oldest != nil {
			other, gen = oldest.id, oldest.gen
		}
		m.mu.Unlock()
		if other == "" {
			return
		}
		if m.sleep(other, gen, justUsed) {
			fmt.Fprintf(log, "Put %s to sleep to free memory\n", other)
		}
	}
}

// Pause stops a Space's app.
func (m *Manager) Pause(ctx context.Context, id string) (Runtime, error) {
	m.mu.Lock()
	s := m.get(id)
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.gen++
	s.stage, s.err, s.addr = StagePaused, "", ""
	m.mu.Unlock()
	err := m.rn.stop(ctx, id)
	return m.Runtime(id), err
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

// failRunning reports a Space whose app does not work, and stops what is left of it: a process that
// never listened, or the mounts of one that ended, would keep using memory. Its log stays.
func (m *Manager) failRunning(id string, gen int, err error) {
	m.fail(id, gen, StageRuntimeError, err)
	m.cleanUp(id, gen)
}

// cleanUp stops a Space's instance unless a newer run took over.
func (m *Manager) cleanUp(id string, gen int) {
	m.mu.Lock()
	s := m.get(id)
	m.mu.Unlock()
	s.starting.Lock()
	defer s.starting.Unlock()
	m.mu.Lock()
	current := s.gen == gen
	m.mu.Unlock()
	if !current {
		return
	}
	if err := m.rn.stop(context.Background(), id); err != nil {
		slog.Warn("Could not stop a failed Space", "space", id, "error", err)
	}
}

func (m *Manager) run(ctx context.Context, id string, gen int, sha string, force bool) {
	m.mu.Lock()
	s := m.get(id)
	log, sub := s.buildLog, s.subdomain
	m.mu.Unlock()

	if sha == "" {
		var err error
		if sha, err = m.hub.revision(ctx, "spaces", id, "main"); err != nil {
			m.fail(id, gen, StageConfigError, err)
			return
		}
	}
	m.update(id, gen, func(s *space) { s.sha = sha })
	fmt.Fprintf(log, "Fetching %s@%s\n", id, sha)
	// Each run downloads into a directory of its own: a restart's new run must not share it with the
	// run it replaces, which removes its directory when it ends.
	buildRoot := filepath.Join(m.cfg.WorkDir, "build")
	if err := os.MkdirAll(buildRoot, 0o755); err != nil {
		m.fail(id, gen, StageBuildError, err)
		return
	}
	dir, err := os.MkdirTemp(buildRoot, sub+"-")
	if err != nil {
		m.fail(id, gen, StageBuildError, err)
		return
	}
	defer os.RemoveAll(dir)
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
	if card.SDK != "docker" {
		if _, err := os.Stat(filepath.Join(dir, card.AppFile)); err != nil {
			m.fail(id, gen, StageConfigError, fmt.Errorf("app_file %q is missing", card.AppFile))
			return
		}
	}
	linked := m.hub.discoverMounts(ctx, card, dir, files)
	need := m.hub.memoryNeed(ctx, linked, dir, files, m.memory().total)
	if need != nil {
		need.Blocked = need.Blocked && !force
		m.update(id, gen, func(s *space) { s.memory = need })
		fmt.Fprintf(log, "Largest model: %s\n", need)
		if need.Blocked {
			m.fail(id, gen, StageConfigError, fmt.Errorf("not started: %s", need))
			return
		}
	}
	j := &job{id: id, sub: sub, sha: sha, committed: m.hub.committed(ctx, "spaces", id, sha), dir: dir, files: files, card: card, log: log, lowMemory: need.tight()}
	if m.rn.mounts() {
		j.mounts = linked
	}

	select {
	case m.building <- struct{}{}:
	default:
		fmt.Fprintln(log, "Waiting for another Space to finish installing")
		select {
		case m.building <- struct{}{}:
		case <-ctx.Done():
			return
		}
	}
	inst, ok := m.start(ctx, s, gen, j, need)
	<-m.building
	_ = os.RemoveAll(dir) // the runner has taken what it needs
	if !ok {
		return
	}

	deadline := time.Now().Add(m.cfg.StartupWait)
	for {
		if ctx.Err() != nil {
			return
		}
		if err := m.rn.alive(ctx, inst.ref); err != nil {
			m.failRunning(id, gen, err)
			return
		}
		if conn, err := net.DialTimeout("tcp", inst.addr, time.Second); err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			m.failRunning(id, gen, fmt.Errorf("the app did not listen on %s within %s", inst.addr, m.cfg.StartupWait))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
	if m.update(id, gen, func(s *space) { s.stage, s.lastVisit = StageRunning, time.Now() }) {
		slog.Info("Space running", "space", id, "host", m.host(sub))
		m.watch(ctx, id, gen)
	}
}

// start hands a Space to the runner. One start per Space runs at a time, so an instance whose run was
// paused or replaced meanwhile can be stopped without touching the next one's.
func (m *Manager) start(ctx context.Context, s *space, gen int, j *job, need *MemoryNeed) (instance, bool) {
	s.starting.Lock()
	defer s.starting.Unlock()
	if ctx.Err() != nil {
		return instance{}, false
	}
	const app = 1 << 30 // Python with a web framework, and PyTorch
	want := int64(app)
	if need != nil {
		want += need.ModelBytes
	}
	m.makeRoom(j.id, want, j.log)
	inst, err := m.rn.start(ctx, j)
	if err != nil {
		if ctx.Err() == nil {
			m.update(j.id, gen, func(s *space) { s.warnings = j.warnings })
			m.fail(j.id, gen, stageOf(err), err)
		}
		return instance{}, false
	}
	if !m.update(j.id, gen, func(s *space) {
		s.stage, s.ref, s.addr, s.mounts, s.warnings = StageAppStarting, inst.ref, inst.addr, inst.mounts, j.warnings
	}) {
		if err := m.rn.stop(context.Background(), j.id); err != nil {
			slog.Warn("Could not stop a replaced Space", "space", j.id, "error", err)
		}
		return instance{}, false
	}
	return inst, true
}

// watch marks a running Space RUNTIME_ERROR when its instance stops.
func (m *Manager) watch(ctx context.Context, id string, gen int) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(m.watchEvery):
		}
		m.mu.Lock()
		ref := m.get(id).ref
		m.mu.Unlock()
		err := m.rn.alive(ctx, ref)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			m.failRunning(id, gen, err)
			return
		}
		if m.cfg.IdleTimeout > 0 && m.sleep(id, gen, m.cfg.IdleTimeout) {
			return
		}
	}
}

// BuildLog returns the latest build output of a Space.
func (m *Manager) BuildLog(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.get(id).buildLog.String()
}

// RunLog returns the tail of a Space's app output.
func (m *Manager) RunLog(ctx context.Context, id string) (string, error) {
	m.mu.Lock()
	ref := m.get(id).ref
	m.mu.Unlock()
	if ref == "" {
		return "", nil
	}
	return m.rn.logs(ctx, ref, 1000)
}

// visit is target for a request to the app: the Space counts as in use until done is called.
func (m *Manager) visit(sub string) (id, addr string, done func(), ok bool) {
	if id, addr, ok = m.target(sub); !ok {
		return "", "", nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.get(id)
	s.visitors++
	return id, addr, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		s.visitors--
		s.lastVisit = time.Now()
	}, true
}

// target returns the address of the running app behind a subdomain.
func (m *Manager) target(sub string) (id, addr string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, found := m.bySub[sub]
	if !found || s.stage != StageRunning || s.addr == "" {
		return "", "", false
	}
	return s.id, s.addr, true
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
