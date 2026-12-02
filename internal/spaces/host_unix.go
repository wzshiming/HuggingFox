//go:build unix

package spaces

import (
	"errors"
	"os/exec"
	"path/filepath"
	"syscall"
)

// detach starts cmd in its own process group, so the hub's terminal signals miss it and it can outlive the hub.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// signalGroup signals the process group led by pid.
func signalGroup(pid int, sig syscall.Signal) error {
	if pid <= 0 {
		return errors.New("no process")
	}
	return syscall.Kill(-pid, sig)
}

// pidAlive reports whether a process exists with pid.
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// isMountPoint reports whether dir sits on another filesystem than its parent.
func isMountPoint(dir string) bool {
	var st, parent syscall.Stat_t
	if syscall.Stat(dir, &st) != nil || syscall.Stat(filepath.Dir(dir), &parent) != nil {
		return false
	}
	return uint64(st.Dev) != uint64(parent.Dev) //nolint:unconvert // Dev is int32 on darwin
}
