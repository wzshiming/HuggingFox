package spaces

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Paths inside a Space container.
const (
	toolsDir   = "/.hfx"
	mountRoot  = "/mnt/hf"
	hubCache   = "/var/cache/hfx/hub"
	mountCache = "/var/cache/hfx/mount"

	envMounts = "HFX_MOUNTS"
	envHub    = "HFX_HUB_ENDPOINT"
	envUser   = "HFX_RUN_AS"
)

// Entrypoint runs as root as a Space container's PID 1: it mounts the linked repositories with
// hf-mount, links each mount into the Hugging Face cache as the snapshot of its revision, so
// huggingface_hub, transformers and datasets read the mounted files instead of downloading them,
// then drops to the image's user and execs the original command in args.
func Entrypoint(args []string) error {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		return errors.New("space-entrypoint: no command")
	}
	uid, gid, home, err := lookupUser(os.Getenv(envUser))
	if err != nil {
		return err
	}
	var mounts []Mount
	if v := os.Getenv(envMounts); v != "" {
		if err := json.Unmarshal([]byte(v), &mounts); err != nil {
			return fmt.Errorf("space-entrypoint: %s: %w", envMounts, err)
		}
	}
	for _, m := range mounts {
		if err := mountRepo(m, os.Getenv(envHub), uid, gid); err != nil {
			fmt.Fprintf(os.Stderr, "space-entrypoint: %s %s is not mounted, it will be downloaded instead: %v\n", m.Type, m.ID, err)
		}
	}
	if err := chownTree(hubCache, uid, gid); err != nil {
		fmt.Fprintf(os.Stderr, "space-entrypoint: chown cache: %v\n", err)
	}
	for _, k := range []string{envMounts, envHub, envUser} {
		os.Unsetenv(k)
	}
	if uid != 0 {
		os.Setenv("HOME", home)
	}
	path, err := exec.LookPath(args[0])
	if err != nil {
		return fmt.Errorf("space-entrypoint: %w", err)
	}
	if uid != 0 || gid != 0 {
		if err := syscall.Setgroups(nil); err != nil {
			return fmt.Errorf("space-entrypoint: setgroups: %w", err)
		}
		if err := syscall.Setgid(gid); err != nil {
			return fmt.Errorf("space-entrypoint: setgid: %w", err)
		}
		if err := syscall.Setuid(uid); err != nil {
			return fmt.Errorf("space-entrypoint: setuid: %w", err)
		}
	}
	return syscall.Exec(path, args, os.Environ())
}

func cacheName(m Mount) string {
	kind := "models"
	if m.Type == "datasets" {
		kind = "datasets"
	}
	return kind + "--" + strings.ReplaceAll(m.ID, "/", "--")
}

func mountPoint(m Mount) string { return filepath.Join(mountRoot, m.Type, m.ID) }

func validMount(m Mount) error {
	if !idPattern.MatchString(m.ID) || (m.Type != "models" && m.Type != "datasets") || m.Revision == "" || strings.ContainsAny(m.Revision, "/.") {
		return fmt.Errorf("invalid mount %+v", m)
	}
	return nil
}

func mountRepo(m Mount, hub string, uid, gid int) error {
	if err := validMount(m); err != nil {
		return err
	}
	mp := mountPoint(m)
	if err := os.MkdirAll(mp, 0o755); err != nil {
		return err
	}
	repo := m.ID
	if m.Type == "datasets" {
		repo = "datasets/" + m.ID
	}
	cmd := exec.Command(filepath.Join(toolsDir, "hf-mount-fuse"),
		"--hub-endpoint", hub,
		"--cache-dir", filepath.Join(mountCache, cacheName(m)),
		"--uid", strconv.Itoa(uid), "--gid", strconv.Itoa(gid),
		"repo", repo, mp, "--revision", m.Revision)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.After(2 * time.Minute)
	for !mounted(mp) {
		select {
		case err := <-exited:
			return fmt.Errorf("hf-mount exited: %v", err)
		case <-deadline:
			_ = cmd.Process.Kill()
			return errors.New("timed out waiting for hf-mount")
		case <-time.After(200 * time.Millisecond):
		}
	}
	fmt.Fprintf(os.Stderr, "space-entrypoint: mounted %s %s@%s at %s\n", m.Type, m.ID, m.Revision, mp)
	return linkSnapshot(hubCache, m, mp)
}

// linkSnapshot makes a mounted repository the cached snapshot of its revision in a Hugging Face cache,
// so huggingface_hub reads the mount instead of downloading.
func linkSnapshot(cache string, m Mount, mp string) error {
	dir := filepath.Join(cache, cacheName(m))
	for _, d := range []string{"refs", "snapshots"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "refs", "main"), []byte(m.Revision), 0o644); err != nil {
		return err
	}
	link := filepath.Join(dir, "snapshots", m.Revision)
	_ = os.Remove(link)
	return os.Symlink(mp, link)
}

func mounted(dir string) bool {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if f := strings.Fields(line); len(f) > 4 && f[4] == dir {
			return true
		}
	}
	return false
}

func chownTree(root string, uid, gid int) error {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	if uid == 0 && gid == 0 {
		return nil
	}
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(path, uid, gid)
	})
}

// The image's account databases; variables for tests.
var passwdFile, groupFile = "/etc/passwd", "/etc/group"

// lookupUser resolves a Docker USER value (name or uid, optionally :group or :gid) against the image's passwd and group files.
func lookupUser(spec string) (uid, gid int, home string, err error) {
	if spec == "" || spec == "root" || spec == "0" {
		return 0, 0, "/root", nil
	}
	userPart, groupPart, hasGroup := strings.Cut(spec, ":")
	uid, gid, home = -1, -1, "/"
	if n, err := strconv.Atoi(userPart); err == nil {
		uid = n
	}
	_ = scanColon(passwdFile, func(f []string) bool {
		if len(f) < 6 || (f[0] != userPart && f[2] != userPart) {
			return false
		}
		uid, _ = strconv.Atoi(f[2])
		gid, _ = strconv.Atoi(f[3])
		home = f[5]
		return true
	})
	if uid < 0 {
		return 0, 0, "", fmt.Errorf("space-entrypoint: unknown user %q", userPart)
	}
	if hasGroup {
		gid = -1
		if n, err := strconv.Atoi(groupPart); err == nil {
			gid = n
		}
		_ = scanColon(groupFile, func(f []string) bool {
			if len(f) < 3 || f[0] != groupPart {
				return false
			}
			gid, _ = strconv.Atoi(f[2])
			return true
		})
		if gid < 0 {
			return 0, 0, "", fmt.Errorf("space-entrypoint: unknown group %q", groupPart)
		}
	}
	if gid < 0 {
		gid = uid
	}
	return uid, gid, home, nil
}

func scanColon(path string, match func([]string) bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if match(strings.Split(s.Text(), ":")) {
			return nil
		}
	}
	return s.Err()
}
