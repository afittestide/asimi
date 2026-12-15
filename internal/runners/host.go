package runners

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/afittestide/asimi/internal/repo"
)

const (
	// DefaultCommandTimeout bounds host commands when no timeout is configured.
	// It mirrors PodmanRunner's default so both runners share the same
	// timeout discipline.
	DefaultCommandTimeout = 10 * time.Minute
	// DefaultApprovalTimeout bounds how long a host command waits for a
	// user approval decision before failing.
	DefaultApprovalTimeout = 2 * time.Minute
	// killGrace bounds the wait for a TERM'd child to exit before it is
	// killed outright.
	killGrace = 2 * time.Second
	// progressInterval coalesces live-output notifications so a chatty
	// command cannot flood the UI.
	progressInterval = 500 * time.Millisecond
	// waitDelayNote is appended to the output when WaitDelay force-closed
	// inherited output descriptors: the capture may be incomplete, and the
	// agent must not mistake it for the command's whole result.
	waitDelayNote = "\n[note: inherited output descriptors were closed after the pipe-drain grace period; output may be truncated]"
)

// HostRunner runs commands directly on the host system
type HostRunner struct {
	projectRoot     string
	cacheRoot       string       // main project root; GOCACHE anchor (never a worktree)
	rootMu          sync.RWMutex // guards projectRoot (re-targeted on worktree entry)
	msgChan         chan<- Msg
	timeout         time.Duration // per-command deadline (0 → DefaultCommandTimeout)
	approvalTimeout time.Duration // approval wait deadline (0 → DefaultApprovalTimeout)
	grace           time.Duration // TERM→KILL + pipe-drain grace (0 → killGrace)
}

// NewHostRunner creates a new HostRunner
func NewHostRunner(connID uint64, projectRoot string) *HostRunner {
	return &HostRunner{
		projectRoot:     projectRoot,
		cacheRoot:       projectRoot,
		timeout:         DefaultCommandTimeout,
		approvalTimeout: DefaultApprovalTimeout,
	}
}

// SetTimeouts configures the command and approval-wait deadlines. Zero or
// negative values fall back to the respective defaults.
func (r *HostRunner) SetTimeouts(timeouts HostTimeouts) {
	if timeouts.Command <= 0 {
		timeouts.Command = DefaultCommandTimeout
	}
	if timeouts.Approval <= 0 {
		timeouts.Approval = DefaultApprovalTimeout
	}
	r.timeout = timeouts.Command
	r.approvalTimeout = timeouts.Approval
	if timeouts.Grace > 0 {
		r.grace = timeouts.Grace
	}
}

// killGraceOrDefault is the grace actually in force for this runner.
func (r *HostRunner) killGraceOrDefault() time.Duration {
	if r.grace > 0 {
		return r.grace
	}
	return killGrace
}

func (r *HostRunner) SetMessageChannel(msgChan chan<- Msg) {
	r.msgChan = msgChan
}

// channelProgress returns a callback forwarding command output to the
// runner's message channel as CommandProgressMsg values, so an agent-side
// host command streams to the TUI like a sandboxed one. Delivery never
// blocks the command: a full channel drops the chunk.
func (r *HostRunner) channelProgress(command string, channelID string) ProgressFunc {
	return func(chunk string) {
		select {
		case r.msgChan <- CommandProgressMsg{Command: command, Chunk: chunk, ChannelID: channelID}:
		default:
		}
	}
}

// SetRepoInfo re-targets the runner at a different working root (e.g. the
// edict's worktree) so host shell commands execute inside the worktree.
// cacheRoot stays anchored on the main project root so GOCACHE remains shared.
func (r *HostRunner) SetRepoInfo(repoInfo repo.RepoInfo) {
	r.rootMu.Lock()
	defer r.rootMu.Unlock()
	if repoInfo.ProjectRoot != "" {
		r.cacheRoot = repoInfo.ProjectRoot
	}
	r.projectRoot = repoInfo.EffectiveRoot()
}

func (r *HostRunner) Run(ctx context.Context, input Input) (Output, error) {
	var output Output

	// Check if approval is required
	if !input.BypassApproval {
		approved, err := r.requestApproval(ctx, input.Command)
		if err != nil {
			output.Output = fmt.Sprintf("Error requesting approval: %v", err)
			output.ExitCode = "1"
			return output, err
		}

		if !approved {
			output.Output = "Command execution denied by user"
			output.ExitCode = "1"
			return output, CommandDeniedError{Command: input.Command}
		}
	}

	// Bound the command with a deadline so a never-exiting streaming
	// command cannot hang the caller forever (mirrors PodmanRunner).
	runCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	// Report the bound that actually fires, exactly as PodmanRunner does:
	// when the caller hands down a shorter deadline, that is the tool's cap,
	// and naming r.timeout would misstate a 500ms cap as the 10m default.
	// Two runners with one job must not disagree about the answer they give
	// the agent, so the classification below uses effectiveTimeout, not
	// r.timeout.
	effectiveTimeout := r.timeout
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 && remaining < effectiveTimeout {
			effectiveTimeout = remaining
		}
	}

	// Retarget the effective working root before building the child env:
	// the working directory is the (possibly worktree) root, but GOCACHE is
	// pinned to the main project root so all worktrees share one cache.
	r.rootMu.RLock()
	projectRoot := r.projectRoot
	goCacheRoot := r.cacheRoot
	r.rootMu.RUnlock()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(runCtx, "cmd.exe", "/c", input.Command)
	} else {
		cmd = exec.CommandContext(runCtx, "bash", "-c", input.Command)
	}
	// TERM -> KILL escalation and a hard reap deadline: a hung child must
	// never outlive its timeout (issue #170). WaitDelay bounds both the
	// kill wait and the pipe drain — a backgrounded child holding the
	// pipes cannot stall the tool call past the deadline either.
	//
	// Cancelling signals the direct child and its descendants by explicit
	// PID. A process group is never signalled: an agent wrapper may share
	// the daemon's PGID, so `kill -- -PGID` would kill the Court.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Snapshot the tree before signalling: once the direct child dies
		// its children are reparented and become unfindable. Empty on
		// Windows, where a recycled PID cannot be verified safe to signal.
		descendants := descendantPIDs(cmd.Process.Pid)
		grace := r.killGraceOrDefault()
		if err := terminate(cmd.Process); err != nil {
			// Already dead or gone: not ours to report.
			return os.ErrProcessDone
		}
		for _, pid := range descendants {
			signalPID(pid)
		}
		go func() {
			<-time.After(grace)
			_ = cmd.Process.Kill()
			for _, pid := range descendants {
				if processAlive(pid) {
					killPID(pid)
				}
			}
		}()
		return nil
	}
	cmd.WaitDelay = r.killGraceOrDefault()

	// Children must never emit interactive credential prompts; see
	// NonInteractiveGitEnv for why. GOCACHE is pinned to the project root so
	// every edict worktree reuses one shared build cache (see GoCacheEnv);
	// any inherited GOCACHE is dropped first so our value is authoritative.
	cmd.Env = EnvWithout(os.Environ(), "GOCACHE")
	cmd.Env = append(cmd.Env, NonInteractiveGitEnv()...)
	cmd.Env = append(cmd.Env, GoCacheEnv(goCacheRoot)...)

	var stdout, stderr bytes.Buffer
	// Live progress: tee both capture pipes through one throttle (nil-safe,
	// and safe to share: os/exec copies each stream in its own goroutine)
	// so the ruler sees a command's progress instead of silent waiting. The
	// bound message channel is the transport; no channel means no streaming.
	var progress ProgressFunc
	if r.msgChan != nil {
		progress = r.channelProgress(input.Command, input.ChannelID)
	}
	throttle := newProgressThrottle(progress, progressInterval)
	cmd.Stdout = newTeeWriter(&stdout, throttle)
	cmd.Stderr = newTeeWriter(&stderr, throttle)

	if projectRoot != "" {
		cmd.Dir = projectRoot
	}

	runErr := cmd.Run()
	throttle.Flush()
	output.Output = stdout.String() + "\n" + stderr.String()

	if runErr != nil {
		// Deadline exceeded is a *result*, not an error — the LLM sees the
		// timeout message and can adapt (exit code 124, like timeout(1)).
		if runCtx.Err() == context.DeadlineExceeded {
			slog.Warn("host command timed out",
				"command", input.Command, "timeout", effectiveTimeout)
			// Append, never replace: the partial capture is exactly the
			// diagnostic a hung pipeline's `... | tail -80` was for.
			note := fmt.Sprintf("Command timed out after %v", effectiveTimeout)
			if strings.TrimSpace(output.Output) != "" {
				output.Output += note
			} else {
				output.Output = note
			}
			output.ExitCode = "124"
			return output, nil
		}
		if ctx.Err() != nil {
			// Same contract as the podman runner: a cancellation is 130
			// (SIGINT), so the agent sees one answer per keystroke.
			output.Output = "Command cancelled"
			output.ExitCode = "130"
			return output, ctx.Err()
		}
		// The child exited on its own; only its inherited output
		// descriptors outlived it, and WaitDelay closed them. The child's
		// own status is the answer — never -1, never 124 — with a note
		// that the capture may be truncated. This must be classified
		// before the *exec.ExitError branch, which reports a child that
		// actually failed.
		if errors.Is(runErr, exec.ErrWaitDelay) && cmd.ProcessState != nil {
			output.Output += waitDelayNote
			output.ExitCode = fmt.Sprintf("%d", cmd.ProcessState.ExitCode())
			return output, nil
		}
		if exitErr, ok := runErr.(*exec.ExitError); ok {
			output.ExitCode = fmt.Sprintf("%d", exitErr.ExitCode())
		} else {
			output.ExitCode = "-1"
		}
	} else {
		if cmd.ProcessState != nil {
			output.ExitCode = fmt.Sprintf("%d", cmd.ProcessState.ExitCode())
		} else {
			output.ExitCode = "0"
		}
	}

	return output, nil
}

func (r *HostRunner) Restart(ctx context.Context) error {
	// No-op for host shell runner
	return nil
}

func (r *HostRunner) Close(ctx context.Context) error {
	// No-op for host shell runner
	return nil
}

func (r *HostRunner) RunnerType() string {
	return "host"
}

func (r *HostRunner) GetOS() string {
	return runtime.GOOS
}

func (r *HostRunner) AllowFallback(allow bool) {
}

// HealthCheck returns nil — the host is always healthy.
func (r *HostRunner) HealthCheck(ctx context.Context) error {
	return nil
}

// requestApproval sends an approval request via the message channel and waits for response
func (r *HostRunner) requestApproval(ctx context.Context, command string) (bool, error) {
	if r.msgChan == nil {
		// No message channel configured - deny by default for safety
		slog.Warn("Host command approval requested but no message channel configured", "command", command)
		return false, fmt.Errorf("no approval mechanism configured")
	}

	responseChan := make(chan bool, 1)
	request := ApprovalRequestMsg{
		Command:      command,
		ResponseChan: responseChan,
	}

	// Send the approval request
	select {
	case r.msgChan <- request:
		// Request sent successfully
	case <-ctx.Done():
		return false, ctx.Err()
	}

	// Wait for the response, bounded by the approval timeout so a lost or
	// unanswered prompt fails loudly instead of hanging the turn forever.
	// responseChan is buffered (capacity 1), so a late human approval after
	// timeout is safely dropped.
	approvalCtx, cancel := context.WithTimeout(ctx, r.approvalTimeout)
	defer cancel()
	select {
	case approved := <-responseChan:
		return approved, nil
	case <-approvalCtx.Done():
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		slog.Warn("host command approval timed out",
			"command", command, "timeout", r.approvalTimeout)
		return false, fmt.Errorf("approval timed out after %v for command: %s", r.approvalTimeout, command)
	}
}

// teeWriter copies every write to a primary writer and appends the text to
// a progress throttle. The throttle is nil-safe: a nil receiver ignores
// writes, so callers never branch on whether progress is installed. One
// throttle is shared by the stdout and stderr writers, which os/exec drives
// from two goroutines — progressThrottle serializes its own state.
type teeWriter struct {
	primary  io.Writer
	throttle *progressThrottle
}

func newTeeWriter(primary io.Writer, throttle *progressThrottle) *teeWriter {
	return &teeWriter{primary: primary, throttle: throttle}
}

func (w *teeWriter) Write(p []byte) (int, error) {
	if w.throttle != nil {
		w.throttle.Add(string(p))
	}
	return w.primary.Write(p)
}
