package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Host-child stub (edict 1172).
//
// The bridge spawns this test binary in place of a real MCP server. The stub
// answers the MCP handshake and then forks a grandchild that ignores SIGTERM
// and sleeps — the shape gopls produces with its detached telemetry child, at
// least as far as the transport's Close is concerned: only the direct child is
// signalled, so a grandchild survives any delay of the run.
const (
	hostChildStubEnv           = "ASIMI_TEST_MCP_HOST_CHILD"
	hostChildGrandchildEnv     = "ASIMI_TEST_MCP_HOST_GRANDCHILD"
	hostChildGrandchildPIDFn   = "ASIMI_TEST_MCP_HOST_GRANDCHILD_PID_FILE"
	hostChildGrandchildReadyFn = "ASIMI_TEST_MCP_HOST_GRANDCHILD_READY_FILE"
	hostChildSleeperEnv        = "ASIMI_TEST_MCP_HOST_SLEEPER"
)

func TestMain(m *testing.M) {
	switch {
	case os.Getenv(hostChildSleeperEnv) == "1":
		// A plain child: default SIGTERM disposition, no marker, no writes.
		time.Sleep(60 * time.Second)
		os.Exit(0)
	case os.Getenv(hostChildGrandchildEnv) == "1":
		runHostChildGrandchild()
		os.Exit(0)
	case os.Getenv(hostChildStubEnv) == "1":
		runHostChildStub()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runHostChildStub spawns the grandchild, records its PID, then serves the
// minimum MCP protocol the dial needs until stdin closes.
func runHostChildStub() {
	grandchild := exec.Command(os.Args[0], "-test.run=^$")
	grandchild.Env = append(os.Environ(), hostChildStubEnv+"=0", hostChildGrandchildEnv+"=1")
	if err := grandchild.Start(); err != nil {
		return
	}
	if pidFile := os.Getenv(hostChildGrandchildPIDFn); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(grandchild.Process.Pid)), 0o600)
	}
	serveMCPStdioStub()
}

// runHostChildGrandchild ignores SIGTERM so only SIGKILL clears it, then waits.
// It writes the ready file only after the ignore is installed, so a test can
// wait for it before calling Stop and be sure the SIGKILL escalation runs.
func runHostChildGrandchild() {
	signal.Ignore(syscall.SIGTERM)
	if readyFile := os.Getenv(hostChildGrandchildReadyFn); readyFile != "" {
		_ = os.WriteFile(readyFile, []byte("ready"), 0o600)
	}
	if home := os.Getenv("HOME"); home != "" {
		dir := filepath.Join(home, ".cache", "go-build")
		_ = os.MkdirAll(dir, 0o755)
		// Keep rewriting: this is the write that makes t.TempDir's RemoveAll
		// race the still-running child (the CI ENOTEMPTY signature).
		for {
			_ = os.WriteFile(filepath.Join(dir, "grandchild.tmp"), []byte("x"), 0o600)
			time.Sleep(50 * time.Millisecond)
		}
	}
	select {}
}

// serveMCPStdioStub answers initialize and tools/list, declines server/discover
// (so the client falls back to the legacy handshake), and exits when stdin
// closes — the lifetime a real stdio server has.
func serveMCPStdioStub() {
	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for {
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id,omitempty"`
			Method  string          `json:"method"`
			Params  struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"params"`
		}
		if err := dec.Decode(&req); err != nil {
			if err == io.EOF {
				return
			}
			return
		}
		// Notifications carry no id and expect no reply.
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}
		switch req.Method {
		case "initialize":
			proto := req.Params.ProtocolVersion
			if proto == "" {
				proto = "2025-11-25"
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"protocolVersion": proto,
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "hostchild-stub", "version": "1.0.0"},
				},
			})
		case "tools/list":
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{}},
			})
		default:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{"code": -32601, "message": "method not found"},
			})
		}
	}
}

// TestBridge_StopReapsHostChildTree is the acceptance check (edict 1172): a
// host-spawned server whose process tree outlives the direct child must be
// gone before Stop returns. On the pre-fix tree Stop closed only the direct
// child, so the grandchild was still alive — and still writing into the run's
// HOME — when the run returned.
func TestBridge_StopReapsHostChildTree(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the host-child scan needs /proc; Linux is where CI runs")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")

	exe, err := os.Executable()
	require.NoError(t, err)
	cfg := config.MCPConfig{
		Servers: []config.MCPServerConfig{{
			ID:      "hostchild",
			Command: []string{exe, "-test.run=^$"},
			Env: []string{
				hostChildStubEnv + "=1",
				hostChildGrandchildPIDFn + "=" + pidFile,
			},
		}},
	}
	bridge, err := NewBridge(BridgeOpts{Config: cfg, Runner: runners.NewHostRunner(0, t.TempDir())})
	require.NoError(t, err)
	require.NoError(t, bridge.Start(context.Background()))

	var grandchildPID int
	require.Eventually(t, func() bool {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || pid <= 0 {
			return false
		}
		grandchildPID = pid
		return true
	}, 15*time.Second, 50*time.Millisecond,
		"the stub must have spawned its grandchild before Stop is called")

	require.NoError(t, bridge.Stop())

	assert.False(t, processAlive(grandchildPID),
		"Bridge.Stop must not return while a host-spawned MCP child's grandchild (%d) is still alive", grandchildPID)
	assert.Empty(t, LiveHostChildrenUnder(home),
		"no process carrying a host-child marker may outlive the stopped bridge")
}

// TestBridge_StopEscalatesToSigkill pins the escalation half of the reap: a
// detached descendant that IGNORES SIGTERM (gopls's telemetry child calls
// setsid and is the reason a process-group kill was rejected) must still be
// dead when Stop returns. The base acceptance test cannot prove this — its
// grandchild is signalled before it installs the ignore, so only the SIGTERM
// path runs; deleting the whole SIGKILL branch left the suite green.
func TestBridge_StopEscalatesToSigkill(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the host-child scan needs /proc; Linux is where CI runs")
	}

	// Millisecond graces, not production's two seconds each (edict 1159).
	origTerm, origKill := hostChildTermGrace, hostChildKillGrace
	hostChildTermGrace, hostChildKillGrace = 50*time.Millisecond, 2*time.Second
	t.Cleanup(func() { hostChildTermGrace, hostChildKillGrace = origTerm, origKill })

	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	readyFile := filepath.Join(dir, "grandchild.ready")

	exe, err := os.Executable()
	require.NoError(t, err)
	cfg := config.MCPConfig{Servers: []config.MCPServerConfig{{
		ID:      "hostchild",
		Command: []string{exe, "-test.run=^$"},
		Env: []string{
			hostChildStubEnv + "=1",
			hostChildGrandchildPIDFn + "=" + pidFile,
			hostChildGrandchildReadyFn + "=" + readyFile,
		},
	}}}
	bridge, err := NewBridge(BridgeOpts{Config: cfg, Runner: runners.NewHostRunner(0, t.TempDir())})
	require.NoError(t, err)
	require.NoError(t, bridge.Start(context.Background()))

	// The ready file is written only after signal.Ignore(SIGTERM) is installed.
	require.Eventually(t, func() bool {
		_, err := os.Stat(readyFile)
		return err == nil
	}, 15*time.Second, 20*time.Millisecond,
		"the grandchild must have installed its SIGTERM ignore before Stop is called")

	raw, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	grandchildPID, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, err)

	require.NoError(t, bridge.Stop())

	assert.False(t, processAlive(grandchildPID),
		"a SIGTERM-ignoring descendant (%d) must be SIGKILLed before Stop returns", grandchildPID)
	assert.Empty(t, LiveHostChildrenUnder(home),
		"no marked process may outlive the stopped bridge")
}

// TestBridge_StopReapsHostChildrenWhenCleanupFails pins the reap on Stop's
// error branch: a manager whose Cleanup fails must still have its host-child
// tree reaped before Stop returns the error, or a failed cleanup leaves an
// orphan writing into the run's HOME.
func TestBridge_StopReapsHostChildrenWhenCleanupFails(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the host-child scan needs /proc; Linux is where CI runs")
	}

	origTerm, origKill := hostChildTermGrace, hostChildKillGrace
	hostChildTermGrace, hostChildKillGrace = 50*time.Millisecond, 2*time.Second
	t.Cleanup(func() { hostChildTermGrace, hostChildKillGrace = origTerm, origKill })

	home := t.TempDir()
	t.Setenv("HOME", home)
	const token = "test-dial-cleanup-fails"
	readyFile := filepath.Join(t.TempDir(), "grandchild.ready")

	// A marked, SIGTERM-ignoring descendant — the state a host dial leaves.
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(),
		hostChildStubEnv+"=0",
		hostChildGrandchildEnv+"=1",
		hostChildGrandchildReadyFn+"="+readyFile,
		markerEnv(token),
		"HOME="+home,
	)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	require.Eventually(t, func() bool {
		_, err := os.Stat(readyFile)
		return err == nil
	}, 15*time.Second, 20*time.Millisecond, "the descendant must be ready before Stop")

	bridge, err := NewBridge(BridgeOpts{
		Config: config.MCPConfig{Servers: []config.MCPServerConfig{
			{ID: "hostchild", Command: []string{os.Args[0], "-test.run=^$"}},
		}},
		Runner: runners.NewHostRunner(0, t.TempDir()),
	})
	require.NoError(t, err)
	bridge.managerFactory = func(context.Context, schemas.MCPConfig) (MCPClientManager, error) {
		return &fakeMCPManager{cleanupErr: errors.New("cleanup boom")}, nil
	}
	require.NoError(t, bridge.Start(context.Background()))

	// Bind the bridge to the marker of the descendant spawned above: Start
	// minted its own token for the dial, but the fake manager spawned nothing.
	bridge.mu.Lock()
	bridge.hostChildToken = token
	bridge.mu.Unlock()

	err = bridge.Stop()
	require.Error(t, err, "Stop must still report the manager's Cleanup failure")
	assert.Contains(t, err.Error(), "cleanup boom")
	assert.False(t, processAlive(cmd.Process.Pid),
		"a failed Cleanup must not leave the host-child tree alive")
}

// TestWaitMarkedGoneWaitsForKnownPIDsWithoutMarker pins the fix in the second
// pass of edict 1172. A process drops its /proc/<pid>/environ block as soon as
// it starts exiting, so a reap loop that rediscovers its victims by marker
// alone reports the tree empty while a signalled child is still alive and
// still holding its cache files — the flake reproduced at ~20% before the fix.
//
// The known PID here deliberately carries NO marker: it can only be waited on
// because waitMarkedGone remembers the PIDs it was given. A loop that rebuilds
// its victim set from a marker scan returns immediately with the process still
// alive, which is what this asserts against.
func TestWaitMarkedGoneWaitsForKnownPIDsWithoutMarker(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the host-child scan needs /proc; Linux is where CI runs")
	}

	// Default SIGTERM disposition, no marker in its environment, sleeps long.
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, hostChildMarkerVar+"=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, hostChildSleeperEnv+"=1")

	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = env
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })

	pid := cmd.Process.Pid
	require.True(t, processAlive(pid), "the sleeper must be alive before the reap")
	require.Empty(t, markedPIDs("token-for-a-process-with-no-marker"),
		"the sleeper must not be discoverable by any marker scan")

	known := map[int]bool{pid: true}
	left := waitMarkedGone("token-for-a-process-with-no-marker", known, syscall.SIGTERM, 2*time.Second)

	assert.Zero(t, left, "waitMarkedGone must not give up on a known PID that carries no marker")
	assert.False(t, processAlive(pid),
		"waitMarkedGone returned while the remembered PID (%d) was still alive", pid)
	assert.Empty(t, known, "a PID that has exited must be dropped from the known set")
}

// TestHostDialConfigMarksEveryHostClient pins the tagging half: every client a
// host dial spawns carries the per-dial marker, and the bridge's constructor
// config is not mutated (the marker is a property of one dial).
func TestHostDialConfigMarksEveryHostClient(t *testing.T) {
	in, err := TranslateConfig(config.MCPConfig{Servers: []config.MCPServerConfig{
		{ID: "gopls", Command: []string{"gopls", "mcp"}},
		{ID: "ht-mcp", Command: []string{"ht-mcp", "--debug"}, Env: []string{"FOO=bar"}},
	}})
	require.NoError(t, err)
	const token = "dial-token-1"

	out := hostDialConfig(in, token)

	require.Len(t, out.ClientConfigs, len(in.ClientConfigs))
	for i, client := range out.ClientConfigs {
		require.NotNil(t, client.StdioConfig)
		assert.Contains(t, client.StdioConfig.Envs, markerEnv(token),
			"client %d must carry the host-child marker", i)
		assert.NotContains(t, in.ClientConfigs[i].StdioConfig.Envs, markerEnv(token),
			"the bridge's own config must not be mutated by one dial")
	}
	assert.Contains(t, out.ClientConfigs[1].StdioConfig.Envs, "FOO=bar",
		"the configured env must survive the marker")
}
