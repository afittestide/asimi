package mcp

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// Host-child containment (edict 1172).
//
// A host-spawned MCP server is a process tree, not one process. gopls forks
// `go list`/`go env` workers that write $HOME/.cache/go-build, plus a detached
// telemetry child that calls setsid (its PGID and SID equal its own PID). The
// transport's Close signals the direct child only, so bridge teardown returned
// while grandchildren were still alive and still writing — a headless event run
// returned before its MCP child had stopped (edict 1172).
//
// Every host-dialed client is therefore tagged with a per-dial marker env
// entry. The tag is inherited by the whole tree, including children that
// detach into their own session (which a process-group kill would miss), so
// teardown can find every process belonging to this dial, signal it, and wait
// until it is gone — before the run returns.
const (
	// hostChildMarkerVar is the environment variable carrying the per-dial
	// marker.
	hostChildMarkerVar = "ASIMI_MCP_CHILD"

	hostChildPoll = 20 * time.Millisecond
)

// hostChildTermGrace bounds the wait after SIGTERM before escalating to
// SIGKILL; hostChildKillGrace bounds the wait after SIGKILL. Both mirror the
// transport's own shutdown budget. Vars rather than consts so a test injects
// millisecond timings instead of sleeping out production grace (edict 1159).
var (
	hostChildTermGrace = 2 * time.Second
	hostChildKillGrace = 2 * time.Second
)

func markerEnv(token string) string { return hostChildMarkerVar + "=" + token }

// hostDialConfig returns cfg with the per-dial marker appended to every
// host-spawned stdio child's environment.
//
// It deep-copies the client configs: the Bridge keeps its constructor-time
// bifrostCfg for status and redial decisions, and the marker is a property of
// one dial, not of the configured server.
func hostDialConfig(cfg schemas.MCPConfig, token string) schemas.MCPConfig {
	out := cfg
	out.ClientConfigs = make([]*schemas.MCPClientConfig, 0, len(cfg.ClientConfigs))
	for _, client := range cfg.ClientConfigs {
		clone := *client
		if client.StdioConfig != nil {
			stdio := *client.StdioConfig
			stdio.Envs = append(append([]string(nil), client.StdioConfig.Envs...), markerEnv(token))
			clone.StdioConfig = &stdio
		}
		out.ClientConfigs = append(out.ClientConfigs, &clone)
	}
	return out
}

// reapHostChildren terminates every process carrying token's marker and
// returns once none is left. It escalates from SIGTERM to SIGKILL and reports
// the survivors if any outlive both graces.
//
// A process drops its /proc/<pid>/environ block as soon as it starts exiting,
// before it is gone — so a scan for the marker alone would report the tree
// empty while a signalled child is still alive. The PIDs seen when the reap
// starts are therefore remembered and waited on until they actually die
// (edict 1172).
//
// On a platform without /proc the scan finds nothing, so this degrades to what
// the transport's own Close already does: it closes the direct child. Linux —
// where CI and the sandboxes run — reaps the full tree.
func reapHostChildren(token string) error {
	if token == "" {
		return nil
	}
	known := make(map[int]bool)
	collectMarked(token, known)
	if len(known) == 0 {
		return nil
	}

	if left := waitMarkedGone(token, known, syscall.SIGTERM, hostChildTermGrace); left > 0 {
		if left := waitMarkedGone(token, known, syscall.SIGKILL, hostChildKillGrace); left > 0 {
			return fmt.Errorf("mcp host child: %d process(es) still alive after SIGKILL", left)
		}
	}
	return nil
}

// collectMarked adds every marked pid not already in known to known.
func collectMarked(token string, known map[int]bool) {
	for _, pid := range markedPIDs(token) {
		known[pid] = true
	}
}

// waitMarkedGone signals every known pid with sig, re-scans for newly appeared
// descendants (signalling them too), and returns once every known pid has
// actually exited — or returns the survivor count when grace runs out.
func waitMarkedGone(token string, known map[int]bool, sig syscall.Signal, grace time.Duration) int {
	deadline := time.Now().Add(grace)
	for {
		for pid := range known {
			if !processAlive(pid) {
				delete(known, pid)
			}
		}
		collectMarked(token, known)
		if len(known) == 0 {
			return 0
		}
		for pid := range known {
			signalPID(pid, sig)
		}
		if !time.Now().Before(deadline) {
			return len(known)
		}
		time.Sleep(hostChildPoll)
	}
}

func signalPID(pid int, sig syscall.Signal) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Signal(sig)
	}
}

// processAlive reports whether pid is a live (non-zombie) process. A zombie is
// not alive: it holds no file handles and writes nothing.
func processAlive(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	close := bytes.LastIndexByte(stat, ')')
	if close < 0 || close+2 >= len(stat) {
		return false
	}
	fields := bytes.Fields(stat[close+1:])
	if len(fields) == 0 {
		return false
	}
	return string(fields[0]) != "Z"
}

// LiveHostChildrenUnder reports the PIDs of live processes carrying a host-child
// marker whose HOME is home. After a headless run returns it must be empty: the
// run must not return while a host-spawned MCP child (or any descendant) is
// still alive (edict 1172).
//
// Scoping by HOME lets a test assert the invariant over the processes its run
// spawned without tripping over a marked child belonging to another test.
func LiveHostChildrenUnder(home string) []int {
	if home == "" {
		return nil
	}
	prefix := []byte(hostChildMarkerVar + "=")
	wantHome := []byte("HOME=" + home)
	return markedPIDsWhereAll(func(env [][]byte) bool {
		var hasMarker, hasHome bool
		for _, kv := range env {
			if bytes.HasPrefix(kv, prefix) {
				hasMarker = true
			}
			if bytes.Equal(kv, wantHome) {
				hasHome = true
			}
		}
		return hasMarker && hasHome
	})
}

// markedPIDs lists the live processes whose environment carries token's marker.
//
// A zombie is not listed: its environment block is gone, and a zombie holds no
// file handles and writes nothing.
func markedPIDs(token string) []int {
	if token == "" {
		return nil
	}
	want := []byte(markerEnv(token))
	return markedPIDsWhere(func(kv []byte) bool { return bytes.Equal(kv, want) })
}

func markedPIDsWhere(match func([]byte) bool) []int {
	return markedPIDsWhereAll(func(env [][]byte) bool {
		for _, kv := range env {
			if match(kv) {
				return true
			}
		}
		return false
	})
}

func markedPIDsWhereAll(match func(env [][]byte) bool) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		environ, err := os.ReadFile("/proc/" + entry.Name() + "/environ")
		if err != nil {
			continue
		}
		if match(bytes.Split(environ, []byte{0})) {
			pids = append(pids, pid)
		}
	}
	return pids
}
