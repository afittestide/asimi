//go:build !windows

package runners

import (
	"errors"
	"os/exec"
	"syscall"
)

// setProcessGroup runs cmd in its own process group and kills the whole group
// on cancel, so a shell's children (e.g. sleep in `sleep 5; echo`) die too.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// processAlive reports whether pid is a live process. EPERM counts as alive:
// the process exists but belongs to another user.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
