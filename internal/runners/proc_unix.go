//go:build !windows

package runners

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// processAlive reports whether pid is a live process. EPERM counts as alive:
// the process exists but belongs to another user.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// terminate asks p to exit gracefully. SIGTERM is timeout(1)-style: the
// escalation to SIGKIL happens after killGrace (see HostRunner.Run).
func terminate(p *os.Process) error {
	return p.Signal(syscall.SIGTERM)
}

// signalPID asks one explicit PID to exit gracefully, ignoring a dead or
// vanished process.
func signalPID(pid int) {
	if pid <= 0 {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Signal(syscall.SIGTERM)
	}
}

// killPID force-kills one explicit PID, ignoring a dead process.
func killPID(pid int) {
	if pid <= 0 {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

// descendantPIDs returns the live descendants of pid, discovered by walking
// the /proc parent links. This serves whole-pipeline reaping (issue #170): a
// hung worker must not outlive its timeout. It is NOT part of the pipe-EOF
// bound — WaitDelay alone bounds that by closing the capture pipes.
//
// Killing targets these PIDs explicitly; it must never be replaced by a
// process-group signal, because an agent wrapper may share the daemon's
// PGID and `kill -- -PGID` would kill the Court.
//
// The snapshot is best-effort: a process that exits between the walk and the
// signal is simply gone, and an unavailable /proc (a stripped container) just
// yields no descendants — cancellation then degrades to the direct child.
func descendantPIDs(pid int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	children := make(map[int][]int)
	for _, e := range entries {
		child, convErr := strconv.Atoi(e.Name())
		if convErr != nil {
			continue
		}
		stat, readErr := os.ReadFile("/proc/" + e.Name() + "/stat")
		if readErr != nil {
			continue // raced with an exit
		}
		parent, ok := statPPID(string(stat))
		if !ok || parent <= 0 {
			continue
		}
		children[parent] = append(children[parent], child)
	}

	var out []int
	queue := children[pid]
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		out = append(out, next)
		queue = append(queue, children[next]...)
	}
	return out
}

// statPPID extracts the parent PID from a /proc/<pid>/stat line. The comm
// field may contain spaces and parentheses, so parsing starts after the last
// ')' — the fields there are space-separated with ppid third.
func statPPID(stat string) (int, bool) {
	close := strings.LastIndexByte(stat, ')')
	if close < 0 || close+2 >= len(stat) {
		return 0, false
	}
	fields := strings.Fields(stat[close+1:])
	if len(fields) < 2 { // state, ppid, ...
		return 0, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, false
	}
	return ppid, true
}
