package spaces

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// hostRunner runs each Space as a process on this computer, in a uv-made Python environment.
//
// A Space lives in <WorkDir>/host/<subdomain>/: app/ (its files at the running commit), venv/,
// home/ (its HOME and caches), hf-cache/ (HF_HUB_CACHE, where mounted repositories are linked in),
// mnt/ (hf-mount-nfs mount points), run.log and state.json, which lets a restarted hub adopt it.
// On macOS each app runs under sandbox-exec, which keeps its writes inside its own directory and
// hides the user's credentials from it.
type hostRunner struct {
	cfg     Config
	host    func(sub string) string
	tools   *toolBox
	sandbox bool

	mu    sync.Mutex
	procs map[string]*hostProc // by subdomain, for apps this process started
}

// hostProc is an app this hub started, so its exit status is known.
type hostProc struct {
	pid   int
	done  chan struct{}
	state *os.ProcessState
}

// hostState is a running Space's state.json.
type hostState struct {
	ID     string      `json:"id"`
	SHA    string      `json:"sha"`
	PID    int         `json:"pid"`
	Port   int         `json:"port"`
	Env    string      `json:"env"` // hash of what the venv was made from
	Mounts []hostMount `json:"mounts,omitempty"`
}

type hostMount struct {
	Mount
	Dir string `json:"dir"`
	PID int    `json:"pid"`
}

func newHostRunner(cfg Config, host func(sub string) string) *hostRunner {
	dir := cfg.ToolsDir
	if dir == "" {
		dir = filepath.Join(cfg.WorkDir, "tools")
	}
	r := &hostRunner{cfg: cfg, host: host, tools: newToolBox(dir), procs: map[string]*hostProc{}}
	switch {
	case cfg.Sandbox && runtime.GOOS == "darwin":
		r.sandbox = true
	case cfg.Sandbox:
		slog.Info("Spaces run unsandboxed: the host runner's sandbox needs macOS", "os", runtime.GOOS)
	}
	return r
}

func (r *hostRunner) toolsDir() string { return r.tools.dir }

func (r *hostRunner) spaceDir(sub string) string { return filepath.Join(r.cfg.WorkDir, "host", sub) }

func (r *hostRunner) mounts() bool { return hfMountNFSTool.supported() }

func (r *hostRunner) hardware() string {
	exists := func(path string) bool { _, err := os.Stat(path); return err == nil }
	switch {
	case runtime.GOOS == "darwin" && runtime.GOARCH == "arm64":
		return "local-mps"
	case exists("/dev/nvidiactl"):
		return "local-nvidia"
	case exists("/dev/kfd"):
		return "local-amd"
	}
	return "local-cpu"
}

func (r *hostRunner) start(ctx context.Context, j *job) (instance, error) {
	if j.card.SDK == "docker" {
		return instance{}, atStage(StageConfigError, errors.New("docker Spaces are not supported: Spaces run as processes on this computer, without Docker"))
	}
	base := r.spaceDir(j.sub)
	if err := r.stop(ctx, j.id); err != nil {
		fmt.Fprintf(j.log, "Could not stop the previous run: %v\n", err)
	}
	for _, d := range []string{"home", "hf-cache", "mnt"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
			return instance{}, atStage(StageBuildError, err)
		}
	}
	if _, err := os.Stat(filepath.Join(j.dir, "packages.txt")); err == nil {
		fmt.Fprintln(j.log, "Skipping packages.txt: Debian packages are not installed on the host; install what the Space needs yourself")
	}

	envHash, err := r.prepare(ctx, j, base)
	if err != nil {
		return instance{}, err
	}
	app := filepath.Join(base, "app")
	if err := os.RemoveAll(app); err != nil {
		return instance{}, atStage(StageBuildError, err)
	}
	if err := os.Rename(j.dir, app); err != nil {
		return instance{}, atStage(StageBuildError, err)
	}

	st := hostState{ID: j.id, SHA: j.sha, Env: envHash}
	for _, m := range j.mounts {
		hm, err := r.mount(ctx, base, m, j.log)
		if err != nil {
			fmt.Fprintf(j.log, "Not mounting %s %s, the app downloads it instead: %v\n", m.Type, m.ID, err)
			continue
		}
		st.Mounts = append(st.Mounts, hm)
	}

	port, err := freePort()
	if err != nil {
		return instance{}, atStage(StageRuntimeError, err)
	}
	st.Port = port
	argv, env := r.command(j, base, port)
	if r.sandbox {
		profile := filepath.Join(base, "sandbox.sb")
		if err := os.WriteFile(profile, []byte(sandboxProfile(r.writable(base), realHome())), 0o644); err != nil {
			return instance{}, atStage(StageRuntimeError, err)
		}
		argv = append([]string{"/usr/bin/sandbox-exec", "-f", profile}, argv...)
	}
	logFile, err := os.Create(filepath.Join(base, "run.log"))
	if err != nil {
		return instance{}, atStage(StageRuntimeError, err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = app, env, logFile, logFile
	detach(cmd)
	err = cmd.Start()
	logFile.Close()
	if err != nil {
		r.unmountAll(st.Mounts)
		return instance{}, atStage(StageRuntimeError, err)
	}
	st.PID = cmd.Process.Pid
	p := &hostProc{pid: st.PID, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		p.state = cmd.ProcessState
		close(p.done)
	}()
	r.mu.Lock()
	r.procs[j.sub] = p
	r.mu.Unlock()
	if err := writeJSON(filepath.Join(base, "state.json"), st); err != nil {
		fmt.Fprintf(j.log, "Could not save the run state, a restarted hub will not adopt it: %v\n", err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	sandboxed := ""
	if r.sandbox {
		sandboxed = ", sandboxed"
	}
	fmt.Fprintf(j.log, "Started process %d at %s%s\n", st.PID, addr, sandboxed)
	var mounted []Mount
	for _, hm := range st.Mounts {
		mounted = append(mounted, hm.Mount)
	}
	return instance{ref: j.sub, addr: addr, mounts: mounted}, nil
}

// prepare makes or reuses the Space's venv; it is remade only when what it was made from changes.
func (r *hostRunner) prepare(ctx context.Context, j *job, base string) (string, error) {
	read := func(name string) []byte {
		data, _ := os.ReadFile(filepath.Join(j.dir, name))
		return data
	}
	pins := sdkPackages(j.card)
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%q\x00", j.card.PythonVersion, j.card.SDK, pins)
	h.Write(read("pre-requirements.txt"))
	h.Write([]byte{0})
	h.Write(read("requirements.txt"))
	envHash := hex.EncodeToString(h.Sum(nil))

	venv := filepath.Join(base, "venv")
	var prev hostState
	_ = readJSON(filepath.Join(base, "env.json"), &prev)
	if prev.Env == envHash {
		if _, err := os.Stat(venvPython(venv)); err == nil {
			fmt.Fprintln(j.log, "Reusing the Python environment: requirements are unchanged")
			return envHash, nil
		}
	}

	uv, err := r.tools.path(ctx, uvTool, j.log)
	if err != nil {
		return "", atStage(StageBuildError, err)
	}
	_ = os.Remove(filepath.Join(base, "env.json"))
	if err := os.RemoveAll(venv); err != nil {
		return "", atStage(StageBuildError, err)
	}
	run := func(args ...string) error {
		fmt.Fprintf(j.log, "$ uv %s\n", strings.Join(args, " "))
		cmd := exec.CommandContext(ctx, uv, args...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = j.dir, j.log, j.log
		cmd.Env = append(os.Environ(),
			"UV_CACHE_DIR="+filepath.Join(r.toolsDir(), "uv-cache"),
			"UV_PYTHON_INSTALL_DIR="+filepath.Join(r.toolsDir(), "python"),
			"UV_NO_PROGRESS=1",
		)
		if v := r.cfg.BuildArgs["PIP_INDEX_URL"]; v != "" {
			cmd.Env = append(cmd.Env, "UV_DEFAULT_INDEX="+v)
		}
		if v := r.cfg.BuildArgs["PIP_EXTRA_INDEX_URL"]; v != "" {
			cmd.Env = append(cmd.Env, "UV_INDEX="+v)
		}
		return cmd.Run()
	}
	py := venvPython(venv)
	steps := [][]string{{"venv", "--python", j.card.PythonVersion, "--seed", venv}}
	for _, name := range []string{"pre-requirements.txt", "requirements.txt"} {
		if len(read(name)) > 0 {
			steps = append(steps, []string{"pip", "install", "--python", py, "-r", name})
		}
	}
	if len(pins) > 0 {
		// As on Spaces, the SDK pin wins over requirements.txt.
		steps = append(steps, append([]string{"pip", "install", "--python", py}, pins...))
	}
	for _, args := range steps {
		if err := run(args...); err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", atStage(StageBuildError, fmt.Errorf("uv %s: %w", args[0], err))
		}
	}
	if err := writeJSON(filepath.Join(base, "env.json"), hostState{Env: envHash}); err != nil {
		return "", atStage(StageBuildError, err)
	}
	return envHash, nil
}

// sdkPackages is what a Space's SDK adds on top of its requirements, as huggingface.co does.
func sdkPackages(c Card) []string {
	pin := func(pkg string) string {
		if c.SDKVersion == "" {
			return pkg
		}
		return pkg + "==" + c.SDKVersion
	}
	switch c.SDK {
	case "gradio":
		return []string{pin("gradio[oauth,mcp]"), "spaces", "huggingface_hub", "requests"}
	case "streamlit":
		return []string{pin("streamlit"), "huggingface_hub", "requests"}
	}
	return nil
}

func venvPython(venv string) string { return filepath.Join(venv, "bin", "python") }

// command is the app's command line and environment; the environment starts clean, so the hub's own
// secrets (its token, HF_TOKEN) do not reach the Space.
func (r *hostRunner) command(j *job, base string, port int) ([]string, []string) {
	venv := filepath.Join(base, "venv")
	py := venvPython(venv)
	p := strconv.Itoa(port)
	var argv []string
	switch j.card.SDK {
	case "gradio":
		argv = []string{py, j.card.AppFile}
	case "streamlit":
		argv = []string{filepath.Join(venv, "bin", "streamlit"), "run", j.card.AppFile,
			"--server.port=" + p, "--server.address=127.0.0.1", "--server.headless=true",
			"--server.enableCORS=false", "--server.enableXsrfProtection=false", "--browser.gatherUsageStats=false"}
	default: // static
		dir := "."
		if i := strings.LastIndex(j.card.AppFile, "/"); i >= 0 {
			dir = j.card.AppFile[:i]
		}
		argv = []string{py, "-m", "http.server", p, "--bind", "127.0.0.1", "--directory", dir}
	}
	ns, repo, _ := strings.Cut(j.id, "/")
	home := filepath.Join(base, "home")
	env := []string{
		"PATH=" + filepath.Join(venv, "bin") + string(os.PathListSeparator) + cmp.Or(os.Getenv("PATH"), "/usr/bin:/bin"),
		"HOME=" + home,
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"VIRTUAL_ENV=" + venv,
		"PYTHONUNBUFFERED=1",
		"HF_ENDPOINT=" + r.cfg.HubURL,
		"HF_HUB_CACHE=" + filepath.Join(base, "hf-cache"),
		"HF_HUB_DISABLE_TELEMETRY=1",
		"SPACE_ID=" + j.id,
		"SPACE_AUTHOR_NAME=" + ns,
		"SPACE_REPO_NAME=" + repo,
		"SPACE_HOST=" + strings.TrimPrefix(strings.TrimPrefix(r.host(j.sub), "https://"), "http://"),
		"PORT=" + p,
		"GRADIO_SERVER_NAME=127.0.0.1",
		"GRADIO_SERVER_PORT=" + p,
		"GRADIO_ANALYTICS_ENABLED=False",
		"PYTORCH_ENABLE_MPS_FALLBACK=1",
	}
	for _, k := range []string{"LANG", "LC_ALL", "TMPDIR", "TZ", "USER", "LOGNAME", "SHELL", "TERM"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	if r.cfg.CUDAShim {
		if dir, err := r.shimDir(); err == nil {
			env = append(env, "PYTHONPATH="+dir, "HFX_CUDA_TARGET=auto")
		} else {
			fmt.Fprintf(j.log, "Running without the CUDA shim: %v\n", err)
		}
	}
	env = append(env, r.cfg.ExtraEnv...)
	return argv, env
}

// shimDir writes the CUDA shim where Space processes import it from.
func (r *hostRunner) shimDir() (string, error) {
	dir := filepath.Join(r.toolsDir(), "python-shim")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "sitecustomize.py")
	if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, cudaShim) {
		return dir, nil
	}
	return dir, os.WriteFile(path, cudaShim, 0o644)
}

// writable is where a sandboxed app may write: its own directory, temporary directories and devices.
func (r *hostRunner) writable(base string) []string {
	dirs := []string{base, "/private/tmp", "/private/var/folders", "/dev"}
	if t := os.Getenv("TMPDIR"); t != "" {
		dirs = append(dirs, t)
	}
	for i, d := range dirs {
		if real, err := filepath.EvalSymlinks(d); err == nil {
			dirs[i] = real
		}
	}
	return dirs
}

func realHome() string {
	home, _ := os.UserHomeDir()
	if real, err := filepath.EvalSymlinks(home); err == nil {
		return real
	}
	return home
}

// secretPaths are under the user's home and hidden from sandboxed apps.
var secretPaths = []string{
	".ssh", ".gnupg", ".aws", ".azure", ".config/gcloud", ".config/gh", ".kube", ".docker",
	".netrc", ".git-credentials", ".npmrc", ".pypirc", ".cache/huggingface", ".huggingface",
	"Library/Keychains", "Library/Cookies", "Library/Mail", "Library/Messages",
	"Library/Application Support/Google/Chrome", "Library/Application Support/Firefox",
	"Library/Safari",
}

// sandboxProfile is the sandbox-exec profile of a Space: everything is allowed, as for any program the user
// runs, except writing outside writable and reading the user's credentials.
func sandboxProfile(writable []string, home string) string {
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n(deny file-write*)\n(allow file-write*\n")
	for _, d := range writable {
		fmt.Fprintf(&b, "  (subpath %s)\n", sbString(d))
	}
	b.WriteString(")\n")
	if home != "" && home != "/" {
		b.WriteString("(deny file-read* file-write*\n")
		for _, p := range secretPaths {
			fmt.Fprintf(&b, "  (subpath %s)\n", sbString(filepath.Join(home, p)))
		}
		b.WriteString(")\n")
	}
	return b.String()
}

// sbString quotes a path for a sandbox profile.
func sbString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// mount mounts a linked repository with hf-mount-nfs and links it into the Space's HF cache.
func (r *hostRunner) mount(ctx context.Context, base string, m Mount, log io.Writer) (hostMount, error) {
	if err := validMount(m); err != nil {
		return hostMount{}, err
	}
	bin, err := r.tools.path(ctx, hfMountNFSTool, log)
	if err != nil {
		return hostMount{}, err
	}
	mp := filepath.Join(base, "mnt", m.Type, m.ID)
	if isMountPoint(mp) {
		unmount(mp)
	}
	if err := os.MkdirAll(mp, 0o755); err != nil {
		return hostMount{}, err
	}
	repo := m.ID
	if m.Type == "datasets" {
		repo = "datasets/" + m.ID
	}
	logFile, err := os.OpenFile(filepath.Join(base, "mount.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return hostMount{}, err
	}
	defer logFile.Close()
	cmd := exec.Command(bin, "--hub-endpoint", r.cfg.HubURL,
		"--cache-dir", filepath.Join(r.toolsDir(), "mount-cache", cacheName(m)),
		"--read-only", "repo", repo, mp, "--revision", m.Revision)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.Env = append(os.Environ(), "HF_TOKEN=") // the hub serves its repositories to anonymous readers
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return hostMount{}, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.After(2 * time.Minute)
	for !isMountPoint(mp) {
		select {
		case err := <-exited:
			tail, _ := tailFile(filepath.Join(base, "mount.log"), 5)
			return hostMount{}, fmt.Errorf("hf-mount-nfs exited: %v\n%s", err, tail)
		case <-deadline:
			_ = signalGroup(cmd.Process.Pid, syscall.SIGKILL)
			return hostMount{}, errors.New("timed out waiting for hf-mount-nfs")
		case <-ctx.Done():
			_ = signalGroup(cmd.Process.Pid, syscall.SIGKILL)
			return hostMount{}, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	hm := hostMount{Mount: m, Dir: mp, PID: cmd.Process.Pid}
	if err := linkSnapshot(filepath.Join(base, "hf-cache"), m, mp); err != nil {
		r.unmountAll([]hostMount{hm})
		return hostMount{}, err
	}
	fmt.Fprintf(log, "Mounted %s %s@%s at %s\n", m.Type, m.ID, m.Revision, mp)
	return hm, nil
}

func unmount(dir string) {
	args := []string{"-l", dir} // lazy: a process still reading does not keep the mount
	if runtime.GOOS == "darwin" {
		args = []string{"-f", dir}
	}
	if err := exec.Command("umount", args...).Run(); err != nil && isMountPoint(dir) {
		slog.Warn("Could not unmount a Space's repository", "dir", dir, "error", err)
	}
}

func (r *hostRunner) unmountAll(mounts []hostMount) {
	for _, hm := range mounts {
		if isMountPoint(hm.Dir) {
			unmount(hm.Dir)
		}
		if pidAlive(hm.PID) {
			_ = signalGroup(hm.PID, syscall.SIGTERM)
		}
	}
}

func (r *hostRunner) alive(_ context.Context, sub string) error {
	base := r.spaceDir(sub)
	r.mu.Lock()
	p := r.procs[sub]
	r.mu.Unlock()
	tail := func() string {
		t, _ := tailFile(filepath.Join(base, "run.log"), 20)
		return strings.TrimSpace(t)
	}
	if p != nil {
		select {
		case <-p.done:
		default:
			return nil
		}
		reason := errStopped.Error()
		if ws, ok := p.state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			reason = fmt.Sprintf("the app was killed by %s", ws.Signal())
			if ws.Signal() == syscall.SIGKILL {
				reason += ", most often because it ran out of memory: close other programs, or run a smaller model"
			}
		} else if p.state != nil {
			reason = fmt.Sprintf("the app exited with code %d", p.state.ExitCode())
		}
		return fmt.Errorf("%s\n%s", reason, tail())
	}
	var st hostState
	if err := readJSON(filepath.Join(base, "state.json"), &st); err != nil || !pidAlive(st.PID) {
		return fmt.Errorf("%s\n%s", errStopped, tail())
	}
	return nil
}

func (r *hostRunner) logs(_ context.Context, sub string, tail int) (string, error) {
	return tailFile(filepath.Join(r.spaceDir(sub), "run.log"), tail)
}

// stop ends a Space's app (SIGTERM, then SIGKILL after 10s) and unmounts its repositories.
func (r *hostRunner) stop(ctx context.Context, id string) error {
	sub := Subdomain(id)
	base := r.spaceDir(sub)
	var st hostState
	err := readJSON(filepath.Join(base, "state.json"), &st)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	r.mu.Lock()
	p := r.procs[sub]
	delete(r.procs, sub)
	r.mu.Unlock()
	exited := func() bool {
		if p != nil {
			select {
			case <-p.done:
				return true
			default:
				return false
			}
		}
		return !pidAlive(st.PID)
	}
	if !exited() {
		_ = signalGroup(st.PID, syscall.SIGTERM)
		deadline := time.Now().Add(10 * time.Second)
		for !exited() && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if !exited() {
			_ = signalGroup(st.PID, syscall.SIGKILL)
		}
	}
	r.unmountAll(st.Mounts)
	return os.Remove(filepath.Join(base, "state.json"))
}

// adopt takes over apps a previous hub left running, and cleans up after those that stopped.
func (r *hostRunner) adopt(ctx context.Context) ([]adopted, error) {
	entries, err := os.ReadDir(filepath.Join(r.cfg.WorkDir, "host"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []adopted
	for _, e := range entries {
		var st hostState
		if !e.IsDir() || readJSON(filepath.Join(r.spaceDir(e.Name()), "state.json"), &st) != nil {
			continue
		}
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(st.Port))
		if st.ID != "" && Subdomain(st.ID) == e.Name() && pidAlive(st.PID) {
			if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
				conn.Close()
				inst := instance{ref: e.Name(), addr: addr}
				for _, hm := range st.Mounts {
					inst.mounts = append(inst.mounts, hm.Mount)
				}
				out = append(out, adopted{id: st.ID, sha: st.SHA, instance: inst})
				continue
			}
		}
		if st.ID != "" {
			_ = r.stop(ctx, st.ID)
		}
	}
	return out, nil
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// tailFile returns the last n lines of a file, read from at most its last 256 KiB.
func tailFile(path string, n int) (string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	const window = 256 << 10
	if fi, err := f.Stat(); err == nil && fi.Size() > window {
		if _, err := f.Seek(-window, io.SeekEnd); err != nil {
			return "", err
		}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	lines := strings.SplitAfter(string(data), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, ""), nil
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}
