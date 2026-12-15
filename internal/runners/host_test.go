package runners

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afittestide/asimi/internal/repo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testGrace is the injected TERM→KILL grace and pipe-drain bound for the
// reaper tests: they pin *that* a process dies, not how long production waits
// before killing it.
const testGrace = 100 * time.Millisecond

// shortGraceRunner returns a host runner whose grace and pipe-drain bound are
// testGrace, with the given command/approval timeouts.
func shortGraceRunner(t *testing.T, dir string, timeouts HostTimeouts) *HostRunner {
	t.Helper()
	timeouts.Grace = testGrace
	r := NewHostRunner(0, dir)
	r.SetTimeouts(timeouts)
	return r
}

// testReapDeadline bounds the poll for a killed process. It is generous
// against testGrace so a loaded machine cannot make a reaping test flaky,
// while still failing fast if the process is never reaped at all.
const testReapDeadline = 2 * time.Second

// TestHostRunnerGraceSeamDefaultIsProduction pins the invariant the injected
// grace depends on: a zero (or unset) HostTimeouts.Grace must leave the
// production killGrace in force. Every test seam in this package shortens the
// grace, so without this the production value could be replaced by a test
// value and no test would notice — a reaping test would stay green while
// production stopped giving children their full grace period.
func TestHostRunnerGraceSeamDefaultIsProduction(t *testing.T) {
	t.Run("untouched runner", func(t *testing.T) {
		r := NewHostRunner(0, "")
		assert.Equal(t, killGrace, r.killGraceOrDefault(),
			"a runner whose timeouts were never set must use the production grace")
	})

	t.Run("zero grace keeps production", func(t *testing.T) {
		r := NewHostRunner(0, "")
		// Command/Approval set, Grace deliberately left zero: the shape of
		// production wiring (see ResolveHostTimeouts, which never sets Grace).
		r.SetTimeouts(HostTimeouts{Command: time.Minute, Approval: time.Minute})
		assert.Equal(t, killGrace, r.killGraceOrDefault(),
			"a zero Grace must not overwrite the production grace")
	})

	t.Run("explicit grace wins", func(t *testing.T) {
		r := NewHostRunner(0, "")
		r.SetTimeouts(HostTimeouts{Command: time.Minute, Grace: 5 * time.Millisecond})
		assert.Equal(t, 5*time.Millisecond, r.killGraceOrDefault(),
			"an explicitly injected grace must be the one in force")
	})
}

func TestHostRunner(t *testing.T) {
	runner := NewHostRunner(0, "")
	require.NotNil(t, runner)
	assert.Equal(t, "host", runner.RunnerType())
}

func TestHostRunnerRunWithBypassApproval(t *testing.T) {
	runner := NewHostRunner(0, t.TempDir())

	output, err := runner.Run(context.Background(), Input{
		Command:        "echo hello",
		BypassApproval: true,
	})

	require.NoError(t, err)
	assert.Contains(t, output.Output, "hello")
	assert.Equal(t, "0", output.ExitCode)
}

// A spawned command must observe the non-interactive git env so no
// child can emit a credential prompt.
func TestHostRunnerForcesNonInteractiveGitEnv(t *testing.T) {
	runner := NewHostRunner(0, t.TempDir())

	output, err := runner.Run(context.Background(), Input{
		Command:        "printenv GIT_TERMINAL_PROMPT; printenv GIT_ASKPASS; printenv SSH_ASKPASS; printenv GCM_INTERACTIVE",
		BypassApproval: true,
	})

	require.NoError(t, err)
	assert.Equal(t, "0", output.ExitCode)
	assert.Contains(t, output.Output, "0")
	assert.Contains(t, output.Output, "/bin/false")
	assert.Contains(t, output.Output, "never")
}

// GoCacheEnv pins GOCACHE to the project root so worktrees share one cache.
func TestGoCacheEnv(t *testing.T) {
	assert.Nil(t, GoCacheEnv(""), "empty root must yield no GOCACHE fragment")
	got := GoCacheEnv("/repo")
	assert.Equal(t, []string{"GOCACHE=/repo/.gocache"}, got)
}

// EnvWithout removes every matching NAME=... entry so an override cannot be
// shadowed by a duplicate key.
func TestEnvWithout(t *testing.T) {
	env := []string{"PATH=/usr/bin", "GOCACHE=/dev/cache", "HOME=/root", "GOCACHE=/other"}
	got := EnvWithout(env, "GOCACHE")
	assert.NotContains(t, got, "GOCACHE=/dev/cache")
	assert.NotContains(t, got, "GOCACHE=/other")
	assert.Contains(t, got, "PATH=/usr/bin")
	assert.Contains(t, got, "HOME=/root")
}

// GOCACHE is anchored on the main project root even after the runner is
// re-targeted at a worktree, so all edicts share one build cache.
func TestHostRunnerGoCacheAnchorsOnProjectRoot(t *testing.T) {
	root := t.TempDir()
	wt := filepath.Join(root, ".agents", "worktrees", "e42")
	require.NoError(t, os.MkdirAll(wt, 0o755))

	runner := NewHostRunner(0, root)
	runner.SetRepoInfo(repo.RepoInfo{
		ProjectRoot:  root,
		WorktreePath: filepath.Join(".agents", "worktrees", "e42"),
		IsWorktree:   true,
	})

	// A stale inherited GOCACHE must not shadow the pinned value.
	t.Setenv("GOCACHE", filepath.Join(wt, ".gocache"))
	out, err := runner.Run(context.Background(), Input{Command: "printenv GOCACHE", BypassApproval: true})
	require.NoError(t, err)
	assert.Equal(t, "0", out.ExitCode)
	assert.Contains(t, out.Output, filepath.Join(root, ".gocache"))
	assert.NotContains(t, out.Output, filepath.Join(wt, ".gocache"))
}

// The fragment must not clobber env vars the child legitimately needs.
func TestHostRunnerEnvPreservesPath(t *testing.T) {
	runner := NewHostRunner(0, t.TempDir())

	output, err := runner.Run(context.Background(), Input{
		Command:        "printenv PATH",
		BypassApproval: true,
	})

	require.NoError(t, err)
	assert.Equal(t, "0", output.ExitCode)
	assert.NotEmpty(t, output.Output)
}

func TestHostRunnerRunExitCode(t *testing.T) {
	runner := NewHostRunner(0, t.TempDir())

	output, err := runner.Run(context.Background(), Input{
		Command:        "exit 42",
		BypassApproval: true,
	})

	require.NoError(t, err)
	assert.Equal(t, "42", output.ExitCode)
}

func TestHostRunnerRunWithStderr(t *testing.T) {
	runner := NewHostRunner(0, t.TempDir())

	output, err := runner.Run(context.Background(), Input{
		Command:        "echo 'stdout' && echo 'stderr' >&2",
		BypassApproval: true,
	})

	require.NoError(t, err)
	assert.Contains(t, output.Output, "stdout")
	assert.Contains(t, output.Output, "stderr")
	assert.Equal(t, "0", output.ExitCode)
}

func TestHostRunnerApprovalRequest(t *testing.T) {
	runner := NewHostRunner(0, "")
	msgChan := make(chan Msg, 10)
	runner.SetMessageChannel(msgChan)

	// Start a goroutine to handle the approval request
	go func() {
		select {
		case msg := <-msgChan:
			approvalReq, ok := msg.(ApprovalRequestMsg)
			require.True(t, ok, "Expected ApprovalRequestMsg, got %T", msg)
			assert.Equal(t, "echo hello", approvalReq.Command)
			approvalReq.ResponseChan <- true
		case <-time.After(5 * time.Second):
			t.Error("Timeout waiting for approval request")
		}
	}()

	output, err := runner.Run(context.Background(), Input{
		Command:        "echo hello",
		BypassApproval: false, // Requires approval
	})

	require.NoError(t, err)
	assert.Contains(t, output.Output, "hello")
	assert.Equal(t, "0", output.ExitCode)
}

func TestHostRunnerApprovalDenied(t *testing.T) {
	runner := NewHostRunner(0, "")
	msgChan := make(chan Msg, 10)
	runner.SetMessageChannel(msgChan)

	// Start a goroutine to deny the approval request
	go func() {
		select {
		case msg := <-msgChan:
			approvalReq, ok := msg.(ApprovalRequestMsg)
			require.True(t, ok, "Expected ApprovalRequestMsg, got %T", msg)
			approvalReq.ResponseChan <- false // Deny
		case <-time.After(5 * time.Second):
			t.Error("Timeout waiting for approval request")
		}
	}()

	output, err := runner.Run(context.Background(), Input{
		Command:        "echo hello",
		BypassApproval: false,
	})

	require.Error(t, err)
	_, ok := err.(CommandDeniedError)
	assert.True(t, ok, "Expected CommandDeniedError, got %T", err)
	assert.Equal(t, "1", output.ExitCode)
}

func TestHostRunnerNoMsgChannel(t *testing.T) {
	runner := NewHostRunner(0, "")

	// Without a message channel and requiring approval, it should fail
	output, err := runner.Run(context.Background(), Input{
		Command:        "echo hello",
		BypassApproval: false,
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no approval mechanism configured")
	assert.Equal(t, "1", output.ExitCode)
}

func TestHostRunnerRestart(t *testing.T) {
	runner := NewHostRunner(0, "")

	// Restart should be a no-op for host runner
	err := runner.Restart(context.Background())
	assert.NoError(t, err)
}

func TestHostRunnerClose(t *testing.T) {
	runner := NewHostRunner(0, "")

	// Close should be a no-op for host runner
	err := runner.Close(context.Background())
	assert.NoError(t, err)
}

func TestHostRunnerContextCancellation(t *testing.T) {
	runner := NewHostRunner(0, "")

	ctx, cancel := context.WithCancel(context.Background())

	// Cancel the context while sleep is still running
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	_, err := runner.Run(ctx, Input{
		Command:        "sleep 10",
		BypassApproval: true,
	})

	require.Error(t, err)
	assert.Equal(t, context.Canceled, err)
}

func TestHostRunnerSetsWorkingDirectory(t *testing.T) {
	tmpDir := t.TempDir()

	// Write a file in the temp directory
	testContent := "hello-from-project-root"
	err := os.WriteFile(filepath.Join(tmpDir, "testfile.txt"), []byte(testContent), 0644)
	require.NoError(t, err)

	runner := NewHostRunner(0, tmpDir)

	output, err := runner.Run(context.Background(), Input{
		Command:        "cat testfile.txt",
		BypassApproval: true,
	})

	require.NoError(t, err)
	assert.Contains(t, output.Output, testContent)
	assert.Equal(t, "0", output.ExitCode)
}

// A long-running command must hit the configured deadline and return the
// timeout message with exit code 124 — a result, not an error, mirroring
// PodmanRunner's semantics. sleep 5, not `sleep infinity`: BSD sleep
// rejects `infinity`; 5s is far beyond the 100ms deadline yet bounded if
// the deadline ever breaks.
func TestHostRunnerCommandTimeout(t *testing.T) {
	runner := NewHostRunner(0, t.TempDir())
	runner.SetTimeouts(HostTimeouts{Command: 100 * time.Millisecond})

	start := time.Now()
	output, err := runner.Run(context.Background(), Input{
		Command:        "sleep 5",
		BypassApproval: true,
	})
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Equal(t, "124", output.ExitCode)
	assert.Contains(t, output.Output, "Command timed out after")
	assert.Less(t, elapsed, 10*time.Second, "command should return at the deadline, not hang")
}

// TestHostRunnerTimeoutNamesCallerCap pins the cross-runner contract the
// Chancellor required: when the caller hands down a deadline shorter than the
// configured timeout, the message must name the cap that actually fired, not
// the 10-minute configuration default. The podman sibling carries the same
// assertion; two runners with one job must not disagree about the answer.
func TestHostRunnerTimeoutNamesCallerCap(t *testing.T) {
	runner := NewHostRunner(0, t.TempDir())
	// A long configured timeout so only the caller's short deadline can fire.
	runner.SetTimeouts(HostTimeouts{Command: 10 * time.Minute})

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	output, err := runner.Run(ctx, Input{
		Command:        "sleep 5",
		BypassApproval: true,
	})

	require.NoError(t, err)
	assert.Equal(t, "124", output.ExitCode)
	assert.Contains(t, output.Output, "Command timed out after")
	assert.NotContains(t, output.Output, "10m",
		"the message must name the caller's shorter cap, not the 10m configuration default")
}

// timeout_minutes=0 (zero value) must fall back to the 10-minute default.
func TestHostRunnerTimeoutDefaults(t *testing.T) {
	runner := NewHostRunner(0, "")
	assert.Equal(t, DefaultCommandTimeout, runner.timeout)
	assert.Equal(t, DefaultApprovalTimeout, runner.approvalTimeout)

	// Explicit zero/negative values also fall back to defaults.
	runner.SetTimeouts(HostTimeouts{Command: 0, Approval: -time.Second})
	assert.Equal(t, DefaultCommandTimeout, runner.timeout)
	assert.Equal(t, DefaultApprovalTimeout, runner.approvalTimeout)
}

// An approval request that is never answered must fail with the
// approval-timeout error after approval_timeout instead of blocking forever.
func TestHostRunnerApprovalTimeout(t *testing.T) {
	runner := NewHostRunner(0, "")
	runner.SetTimeouts(HostTimeouts{Approval: 100 * time.Millisecond})
	msgChan := make(chan Msg, 10)
	runner.SetMessageChannel(msgChan)

	start := time.Now()
	_, err := runner.Run(context.Background(), Input{
		Command:        "echo hello",
		BypassApproval: false,
	})
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "approval timed out after")
	assert.Contains(t, err.Error(), "echo hello")
	assert.Less(t, elapsed, 10*time.Second, "approval wait should return at the deadline, not hang")
}

// An approval arriving before the deadline still succeeds.
func TestHostRunnerApprovalBeforeDeadline(t *testing.T) {
	runner := NewHostRunner(0, "")
	runner.SetTimeouts(HostTimeouts{Approval: 5 * time.Second})
	msgChan := make(chan Msg, 10)
	runner.SetMessageChannel(msgChan)

	go func() {
		select {
		case msg := <-msgChan:
			approvalReq, ok := msg.(ApprovalRequestMsg)
			require.True(t, ok, "Expected ApprovalRequestMsg, got %T", msg)
			time.Sleep(50 * time.Millisecond)
			approvalReq.ResponseChan <- true
		case <-time.After(5 * time.Second):
			t.Error("Timeout waiting for approval request")
		}
	}()

	output, err := runner.Run(context.Background(), Input{
		Command:        "echo hello",
		BypassApproval: false,
	})

	require.NoError(t, err)
	assert.Contains(t, output.Output, "hello")
	assert.Equal(t, "0", output.ExitCode)
}

// TestHostRunnerSetRepoInfoRoutesToWorktree proves the isolation lever reaches
// the host execution layer: after SetRepoInfo with a WorktreePath, host commands
// run inside the worktree, not the main tree.
func TestHostRunnerSetRepoInfoRoutesToWorktree(t *testing.T) {
	root := t.TempDir()
	wt := filepath.Join(root, ".agents", "worktrees", "e42")
	require.NoError(t, os.MkdirAll(wt, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wt, "marker.txt"), []byte("in-worktree"), 0o644))

	runner := NewHostRunner(0, root)

	// Before: commands resolve against the main tree (marker absent).
	out, err := runner.Run(context.Background(), Input{Command: "cat marker.txt", BypassApproval: true})
	require.NoError(t, err)
	assert.NotEqual(t, "0", out.ExitCode, "marker must not exist on the main tree")

	// After: the runner is re-targeted at the edict's worktree.
	runner.SetRepoInfo(repo.RepoInfo{
		ProjectRoot:  root,
		WorktreePath: filepath.Join(".agents", "worktrees", "e42"),
		IsWorktree:   true,
	})
	out, err = runner.Run(context.Background(), Input{Command: "cat marker.txt", BypassApproval: true})
	require.NoError(t, err)
	assert.Equal(t, "0", out.ExitCode)
	assert.Contains(t, out.Output, "in-worktree")
}

// TestHostRunnerDescendantHoldingStdoutIsBounded pins issue #170's real
// freeze: the direct child exits, but a backgrounded descendant inherits
// fd 1/fd 2 and keeps the capture pipe open, so Wait would otherwise join
// the copier past the deadline. WaitDelay force-closes the pipes, bounding
// the call. The wall-clock bound is asserted below the descendant's own
// lifetime, not merely below the process timeout.
func TestHostRunnerDescendantHoldingStdoutIsBounded(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("bash job control; not applicable on windows")
	}
	runner := shortGraceRunner(t, t.TempDir(), HostTimeouts{Command: 60 * time.Second})

	start := time.Now()
	output, err := runner.Run(context.Background(), Input{
		Command:        "bash -c '(sleep 30 &); echo done'",
		BypassApproval: true,
	})
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Contains(t, output.Output, "done")
	assert.Contains(t, output.Output, "truncated",
		"the output must carry the truncation note when WaitDelay closed inherited pipes")
	assert.Less(t, elapsed, 5*time.Second,
		"a descendant holding the capture pipes must not outlive the command (issue #170)")
}

// TestHostRunnerErrWaitDelayKeepsChildExitCode pins the exit-code contract:
// a child that exits 0 while a descendant holds stdout must report 0 — not
// -1 (the *exec.ExitError misclassification) and not 124 (a timeout that
// never happened).
func TestHostRunnerErrWaitDelayKeepsChildExitCode(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("bash job control; not applicable on windows")
	}
	runner := shortGraceRunner(t, t.TempDir(), HostTimeouts{Command: 60 * time.Second})

	output, err := runner.Run(context.Background(), Input{
		Command:        "bash -c '(sleep 30 &); exit 0'",
		BypassApproval: true,
	})

	require.NoError(t, err)
	assert.Equal(t, "0", output.ExitCode,
		"a successful child must keep its own exit code when only its pipes were closed")
	assert.Contains(t, output.Output, "truncated")
}

// TestHostRunnerDeadlineReapsDescendants pins the item-2 cap: when the
// deadline fires, the direct child is reaped (TERM then KILL after the
// grace period) and the call returns 124 at deadline + WaitDelay — never
// after the descendant's lifetime. Reaping targets explicit descendant
// PIDs; a process group is never signalled (an agent wrapper may share the
// daemon's PGID).
func TestHostRunnerDeadlineReapsDescendants(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("signal trap; not applicable on windows")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	runner := shortGraceRunner(t, dir, HostTimeouts{Command: 300 * time.Millisecond})

	start := time.Now()
	output, err := runner.Run(context.Background(), Input{
		// The direct child ignores TERM, so only the KILL escalation can
		// end it; the backgrounded sleep is a pipe-holding descendant.
		Command:        "trap '' TERM; echo $$ > " + pidFile + "; sleep 30 & wait",
		BypassApproval: true,
	})
	elapsed := time.Since(start)

	require.NoError(t, err, "the deadline is a result, not an error")
	assert.Equal(t, "124", output.ExitCode)
	assert.Contains(t, output.Output, "Command timed out after")
	assert.Less(t, elapsed, 300*time.Millisecond+3*testGrace,
		"the call must return at deadline + WaitDelay, not at the descendant's lifetime")

	// The direct child is reaped by cmd.Wait itself, so it must be gone
	// (not merely zombie) by the time Run returns.
	pid := readPID(t, pidFile)
	waitForDeath(t, pid,
		"the direct child must be reaped by the time Run returns")
}

// TestHostRunnerHungPipelineReapedAtCap pins criterion 10 through the
// runner: a pipeline whose workers hang is fully reaped at the cap, and the
// timeout result is returned at cap time — not after reaping.
func TestHostRunnerHungPipelineReapedAtCap(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("bash pipelines; not applicable on windows")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "worker.pid")
	runner := shortGraceRunner(t, dir, HostTimeouts{Command: 300 * time.Millisecond})

	start := time.Now()
	output, err := runner.Run(context.Background(), Input{
		Command:        "sh -c 'echo $$ > " + pidFile + "; sleep 1800' | tail -80",
		BypassApproval: true,
	})
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Equal(t, "124", output.ExitCode)
	assert.Contains(t, output.Output, "Command timed out after")
	assert.Less(t, elapsed, 300*time.Millisecond+3*testGrace,
		"the tool must return at cap time, not after the hung worker is reaped")

	pid := readPID(t, pidFile)
	waitForTerminated(t, pid,
		"the hung pipeline worker must be terminated: Run returns at cap time, the KILL escalation follows killGrace later")
}

// TestHostRunnerStraightCommandUnchanged pins criterion 5: without a
// pipe-holding descendant, exit code and output are byte-identical to the
// pre-WaitDelay behaviour.
func TestHostRunnerStraightCommandUnchanged(t *testing.T) {
	runner := NewHostRunner(0, t.TempDir())

	output, err := runner.Run(context.Background(), Input{
		Command:        "echo hello",
		BypassApproval: true,
	})

	require.NoError(t, err)
	assert.Equal(t, "0", output.ExitCode)
	assert.Equal(t, "hello\n\n", output.Output,
		"stdout + separator + stderr, exactly as before")
}

// TestHostRunnerStdinObservesEOF pins criterion 6 — a guard rail, not a
// fix: this is already green because os/exec supplies os.DevNull when
// cmd.Stdin is nil. The test documents the invariant, so a future change
// that wires an interactive stdin is caught here.
func TestHostRunnerStdinObservesEOF(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash builtin read; not applicable on windows")
	}
	runner := NewHostRunner(0, t.TempDir())

	start := time.Now()
	output, err := runner.Run(context.Background(), Input{
		Command:        "bash -c 'read x; echo GOT:$x:$?'",
		BypassApproval: true,
	})
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Contains(t, output.Output, "GOT::1",
		"read must observe EOF on the null device, not block")
	assert.Equal(t, "0", output.ExitCode)
	assert.Less(t, elapsed, 5*time.Second, "a stdin read must never hang the tool")
}

// TestNoProcessGroupSignalling pins criterion 7 and the hard constraint: an
// agent wrapper may share the daemon's PGID, so a blind `kill -- -PGID`
// would kill the Court. Cancellation targets explicit PIDs only.
func TestNoProcessGroupSignalling(t *testing.T) {
	forbidden := regexp.MustCompile(`Setpgid|Setsid|Kill\(-|processGroup`)
	// The scan must not match the pattern literals in this very test.
	self := "host_test.go"
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "vendor", ".git", "node_modules", ".agents":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || d.Name() == self {
			return nil
		}
		src, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if loc := forbidden.FindIndex(src); loc != nil {
			t.Errorf("%s: forbidden process-group signalling %q — signal explicit descendant PIDs instead",
				path, src[loc[0]:loc[1]])
		}
		return nil
	})
	require.NoError(t, err)
}

// TestHostRunnerStreamsProgressToMsgChan verifies the agent-side host path
// streams live output to the TUI: a bound message channel receives
// CommandProgressMsg values while the command runs.
func TestHostRunnerStreamsProgressToMsgChan(t *testing.T) {
	runner := NewHostRunner(0, t.TempDir())
	msgChan := make(chan Msg, 10)
	runner.SetMessageChannel(msgChan)

	_, err := runner.Run(context.Background(), Input{
		Command:        "echo streamed",
		BypassApproval: true,
		ChannelID:      "chan-e1158",
	})
	require.NoError(t, err)

	for {
		select {
		case msg := <-msgChan:
			progress, ok := msg.(CommandProgressMsg)
			if !ok {
				continue
			}
			assert.Contains(t, progress.Chunk, "streamed")
			assert.Equal(t, "chan-e1158", progress.ChannelID,
				"progress must carry the originating channel")
			return
		case <-time.After(5 * time.Second):
			t.Fatal("host command output must stream to the message channel")
		}
	}
}

// waitForDeath polls until pid is gone, bounded by the escalation grace.
// Run deliberately returns at cap time, before the TERM -> KILL escalation
// finishes, so a reaping assertion must allow that grace.
func waitForDeath(t *testing.T, pid int, msg string) {
	t.Helper()
	deadline := time.Now().Add(testReapDeadline)
	for processAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("%s (pid %d still alive)", msg, pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitForTerminated polls until pid stops running. Unlike waitForDeath it
// accepts a zombie: an orphaned descendant is reparented to the sandbox's
// pid 1, which may never reap it, and a zombie cannot hold a pipe or burn
// CPU — it only keeps a PID reserved.
func waitForTerminated(t *testing.T, pid int, msg string) {
	t.Helper()
	deadline := time.Now().Add(testReapDeadline)
	for processRunning(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("%s (pid %d still running)", msg, pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// processRunning reports whether pid is a live, running (non-zombie)
// process. An unknown state counts as running, so the wait fails loud.
func processRunning(pid int) bool {
	if !processAlive(pid) {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	close := strings.LastIndexByte(string(stat), ')')
	if close < 0 || close+2 >= len(stat) {
		return true
	}
	fields := strings.Fields(string(stat)[close+1:])
	return len(fields) == 0 || fields[0] != "Z"
}

// readPID reads a PID a test command wrote to path.
func readPID(t *testing.T, path string) int {
	t.Helper()
	// The file is written by the child; poll briefly for the race between
	// the child's write and the workspace being reaped.
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil && len(strings.TrimSpace(string(data))) > 0 {
			pid, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
			require.NoError(t, convErr)
			return pid
		}
		if time.Now().After(deadline) {
			require.NoError(t, err, "test command never wrote its pid")
			t.Fatalf("pid file %s is empty", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestHostRunnerBackgroundedCommandReturnsPromptly pins issue #170's first
// defect: a backgrounded `nohup ... &` command must return promptly. The
// wrapper's capture pipes stay open in the backgrounded child, but
// WaitDelay bounds the pipe drain after the wrapper exits, so the tool
// call cannot hang for hours. The job itself is real and short; the grace is
// injected so the assertion pins the prompt return, not the production wait.
func TestHostRunnerBackgroundedCommandReturnsPromptly(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("bash job control; not applicable on windows")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "bg.log")
	runner := shortGraceRunner(t, dir, HostTimeouts{})

	start := time.Now()
	output, err := runner.Run(context.Background(), Input{
		Command:        "nohup sh -c 'sleep 0.5; echo done > " + log + "' >/dev/null 2>&1 &",
		Description:    "backgrounded job",
		BypassApproval: true,
	})
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Equal(t, "0", output.ExitCode,
		"the wrapper exits 0 once the job is backgrounded")
	assert.Less(t, elapsed, 300*time.Millisecond,
		"the call must return before the backgrounded job's own lifetime: only WaitDelay's bounded pipe drain may hold it (issue #170)")

	// The job must survive and still write its log.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, statErr := os.Stat(log); statErr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("backgrounded job did not write its log before the deadline")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestHostRunnerTimeoutReapsTermIgnoringChild pins issue #170's second
// defect: a child that ignores SIGTERM must still be reaped by the
// deadline — Cancel escalates TERM -> KILL, and WaitDelay bounds the whole
// shutdown, so Run returns at (not after) the cap.
func TestHostRunnerTimeoutReapsTermIgnoringChild(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("signal trap; not applicable on windows")
	}
	runner := shortGraceRunner(t, t.TempDir(), HostTimeouts{Command: 300 * time.Millisecond})

	start := time.Now()
	output, err := runner.Run(context.Background(), Input{
		Command:        "trap '' TERM; sleep 30",
		Description:    "term-ignoring child",
		BypassApproval: true,
	})
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Equal(t, "124", output.ExitCode)
	assert.Contains(t, output.Output, "Command timed out after")
	assert.Less(t, elapsed, 10*time.Second,
		"a TERM-ignoring child must not outlive its timeout (issue #170)")
}

// TestHostRunnerCancelledKillsForegroundCommand pins issue #169: context
// cancellation (the TUI's CTRL-C path) must terminate the running
// foreground command promptly, not wait for it to finish.
func TestHostRunnerCancelledKillsForegroundCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signal semantics; not applicable on windows")
	}
	runner := NewHostRunner(0, t.TempDir())

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := runner.Run(ctx, Input{
		Command:        "sleep 10",
		Description:    "cancellable sleep",
		BypassApproval: true,
	})
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Less(t, elapsed, 5*time.Second,
		"CTRL-C must kill sleep immediately, not wait out the command (issue #169)")
}

// TestProgressThrottleConcurrentStreams drives one throttle from two
// goroutines at once — the shape os/exec uses for a command's stdout and
// stderr, which share a single throttle. Run it under -race; without the
// mutex in progressThrottle this reports a data race on buf/last. Every
// chunk must still arrive: coalescing may merge, never drop.
func TestProgressThrottleConcurrentStreams(t *testing.T) {
	var mu sync.Mutex
	var total strings.Builder
	// interval 0 = pass-through, so every Add notifies and nothing hides
	// behind coalescing.
	th := newProgressThrottle(func(chunk string) {
		mu.Lock()
		defer mu.Unlock()
		total.WriteString(chunk)
	}, 0)

	const n = 200
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			th.Add("o")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			th.Add("e")
		}
	}()
	wg.Wait()
	th.Flush()

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 2*n, len(total.String()),
		"concurrent writes to one throttle must lose no chunk")
	assert.Equal(t, n, strings.Count(total.String(), "o"))
	assert.Equal(t, n, strings.Count(total.String(), "e"))
}

// TestHostRunnerCommandProgressStreamsBothStreams exercises the same
// concurrency through the public runner path: a command writing to stdout
// and stderr together streams both to the message channel. Run under
// -race, this is the end-to-end guard for the shared throttle.
func TestHostRunnerCommandProgressStreamsBothStreams(t *testing.T) {
	runner := NewHostRunner(0, t.TempDir())
	msgChan := make(chan Msg, 256)
	runner.SetMessageChannel(msgChan)

	_, err := runner.Run(context.Background(), Input{
		// `seq` to both fds, unpiped, so os/exec runs two copy goroutines
		// writing to the same throttle.
		Command:        "for i in $(seq 1 200); do echo out$i; echo err$i >&2; done",
		Description:    "both streams",
		BypassApproval: true,
	})
	require.NoError(t, err)

	var sawOut, sawErr bool
	deadline := time.After(5 * time.Second)
	for !sawOut || !sawErr {
		select {
		case msg := <-msgChan:
			progress, ok := msg.(CommandProgressMsg)
			if !ok {
				continue
			}
			if strings.Contains(progress.Chunk, "out1") {
				sawOut = true
			}
			if strings.Contains(progress.Chunk, "err1") {
				sawErr = true
			}
		case <-deadline:
			t.Fatalf("missing progress from a stream: stdout=%v stderr=%v", sawOut, sawErr)
		}
	}
}

// TestProgressThrottleCoalesces verifies the throttle batches rapid chunks
// into fewer notifications rather than one per write.
func TestProgressThrottleCoalesces(t *testing.T) {
	var mu sync.Mutex
	var count int
	var total strings.Builder
	fn := ProgressFunc(func(chunk string) {
		mu.Lock()
		defer mu.Unlock()
		count++
		total.WriteString(chunk)
	})

	th := newProgressThrottle(fn, time.Hour) // never elapses mid-test
	th.Add("a")
	th.Add("b")
	th.Add("c")
	// First Add emits immediately; the rest coalesce.
	mu.Lock()
	first := count
	mu.Unlock()
	assert.Equal(t, 1, first, "first chunk must notify immediately")

	th.Flush()
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 2, count, "coalesced remainder must emit once on Flush")
	assert.Equal(t, "abc", total.String(), "no chunk may be lost")
}

// TestProgressThrottleNilSafe pins the nil contract: a nil throttle (no
// progress installed) must be a silent no-op, never a panic.
func TestProgressThrottleNilSafe(t *testing.T) {
	var th *progressThrottle
	assert.NotPanics(t, func() {
		th.Add("chunk")
		th.Flush()
	})
	assert.Nil(t, newProgressThrottle(nil, time.Second),
		"a nil callback must yield a nil throttle")
}

// TestHostRunnerCancelReturnsForForkedChild adopts PR #192's regression
// shape (contributor jay23606, issue #169), corrected so the command really
// forks: a plain `sleep 300; echo done` leaves a single direct child that
// CommandContext already reaps on its own, so it never exercises a surviving
// descendant. The backgrounded subshell `(sleep 300 &)` is the fork that
// outlives the parent and holds the capture pipe. The bound is tightened
// below the descendant's lifetime, per criterion 1. The mechanism is not
// #192's process-group kill — cancellation signals the direct child and its
// explicit descendants, and WaitDelay closes the pipes.
func TestHostRunnerCancelReturnsForForkedChild(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("forked child + signals; not applicable on windows")
	}
	runner := shortGraceRunner(t, t.TempDir(), HostTimeouts{})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := runner.Run(ctx, Input{
		Command:        "bash -c '(sleep 300 &); echo done'",
		BypassApproval: true,
	})
	elapsed := time.Since(start)

	require.ErrorIs(t, err, context.Canceled)
	assert.Less(t, elapsed, 5*time.Second,
		"cancellation must not wait for the forked child's lifetime (issue #169)")
}

// TestHostRunnerTimeoutKeepsPartialCapture pins the diagnostic contract on a
// deadline overrun: the timeout message is appended to what the command had
// already printed, never replacing it. A hung `... | tail -80` is exactly the
// case where the partial capture matters, and discarding it throws away the
// reason the agent ran the command.
func TestHostRunnerTimeoutKeepsPartialCapture(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash pipeline; not applicable on windows")
	}
	runner := NewHostRunner(0, t.TempDir())
	runner.SetTimeouts(HostTimeouts{Command: 300 * time.Millisecond})

	output, err := runner.Run(context.Background(), Input{
		Command:        "echo DIAGNOSTIC-BEFORE-HANG; sleep 30",
		BypassApproval: true,
	})

	require.NoError(t, err)
	assert.Equal(t, "124", output.ExitCode)
	assert.Contains(t, output.Output, "DIAGNOSTIC-BEFORE-HANG",
		"the partial capture must survive the timeout")
	assert.Contains(t, output.Output, "Command timed out after")
}

// TestHostRunnerCancellationExitCode pins the cross-runner contract: a
// cancelled command answers 130 (the SIGINT convention) on both runners, so
// the agent sees one answer per keystroke rather than -1 from the host and
// 130 from the sandbox.
func TestHostRunnerCancellationExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signal semantics; not applicable on windows")
	}
	runner := NewHostRunner(0, t.TempDir())

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	output, err := runner.Run(ctx, Input{
		Command:        "sleep 10",
		BypassApproval: true,
	})

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, "130", output.ExitCode,
		"a cancellation must report 130, matching the podman runner")
	assert.Equal(t, "Command cancelled", output.Output)
}
