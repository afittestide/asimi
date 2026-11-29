package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/rpc"
	"github.com/afittestide/asimi/internal/types"
	"github.com/afittestide/asimi/internal/wire"
	tea "github.com/charmbracelet/bubbletea"
)

// autostartReadyTimeout bounds how long the TUI waits for a spawned
// daemon to bind its listener. Generous; podman init on a cold macOS
// machine can be slow, but much past this and something's wrong.
const autostartReadyTimeout = 10 * time.Second

// spawnDaemon is the process-spawning seam. Production re-execs this binary as
// "asimi daemon"; tests substitute a stub.
//
// A unit test cannot spawn for real: os.Executable() is the test binary, so the
// child re-runs this entire suite instead of becoming a daemon, never signals
// ready, and the parent pays the full autostartReadyTimeout (recursively, for
// each test that reaches this path).
var spawnDaemon = spawnDaemonAndWait

// connectOrStartDaemon resolves the default socket path and returns a
// live, serving rpc.Conn — reusing a running daemon only if it proves
// responsive, otherwise spawning a fresh one (self-exec "asimi daemon").
//
// A bare unix-socket Dial is not proof of life: the kernel completes the
// connection into the listen backlog even when the daemon process is
// frozen (SIGSTOP) or otherwise wedged. So a successful Dial is followed
// by a liveness probe, and a daemon that fails it is evicted and
// replaced. Errors from the spawn path are annotated so the user knows
// whether the bind, the dial, or the readiness timeout failed.
func connectOrStartDaemon(ctx context.Context) (*rpc.Conn, string, error) {
	path, err := rpc.SocketPath()
	if err != nil {
		return nil, "", fmt.Errorf("resolve socket path: %w", err)
	}

	// Fast path: a running daemon that actually answers a request.
	if c, err := rpc.Dial(path); err == nil {
		conn := rpc.New(c, rpc.Options{})
		go func() {
			if err := conn.Serve(); err != nil {
				slog.Warn("autostart: conn.Serve error (fast path)", "err", err)
			}
		}()
		res := daemonResponds(ctx, conn)
		if res.Err == nil && !rpc.ProtocolCompatible(res.Result) {
			// Alive but speaks a different protocol — every method this
			// build calls could fail with CodeUnknownMethod for the life
			// of the session. Refuse rather than adopt: evict and respawn
			// from this binary (edict 1056).
			mismatch := &rpc.ProtocolMismatchError{
				Got:      res.Result.Protocol,
				Want:     rpc.CurrentProtocol,
				Version:  res.Result.Version,
				Instance: res.Result.InstanceID,
			}
			slog.Warn("autostart: evicting incompatible daemon", "socket", path, "reason", mismatch)
			_ = conn.Close()
			evictWedgedDaemon(path)
			// Fall through to spawn. If the respawn fails, the error
			// still names the stale daemon that was refused.
			if spawnErr := spawnDaemon(ctx, path); spawnErr != nil {
				return nil, path, fmt.Errorf("%w; respawn also failed: %v", mismatch, spawnErr)
			}
			return dialFreshDaemon(path)
		}
		if res.Err == nil {
			return conn, path, nil
		}
		// Dialed but unresponsive — frozen or wedged. Evict and respawn.
		_ = conn.Close()
		evictWedgedDaemon(path)
	} else if !isSocketAbsent(err) {
		// Stale socket file (nothing listening) gives ECONNREFUSED;
		// fall through and spawn. Any other dial error is fatal.
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, path, fmt.Errorf("dial %s: %w", path, err)
		}
	}

	if err := spawnDaemon(ctx, path); err != nil {
		return nil, path, err
	}
	return dialFreshDaemon(path)
}

// dialFreshDaemon dials the (just-respawned) daemon and returns a
// serving conn. Called after a spawn or eviction-respawn.
func dialFreshDaemon(path string) (*rpc.Conn, string, error) {
	c, err := rpc.Dial(path)
	if err != nil {
		return nil, path, fmt.Errorf("dial after spawn: %w", err)
	}
	conn := rpc.New(c, rpc.Options{})
	go func() {
		if err := conn.Serve(); err != nil {
			slog.Warn("autostart: conn.Serve error (after spawn)", "err", err)
		}
	}()
	return conn, path, nil
}

// isSocketAbsent reports whether err indicates the socket file isn't
// there yet (vs. there but not accepting).
func isSocketAbsent(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT)
}

// daemonProbeTimeout bounds the liveness probe against a daemon we
// dialed successfully. Ping is pure — no LLM, DB, or I/O — so a
// healthy daemon answers well within this; exceeding it means the daemon
// is frozen or wedged.
const daemonProbeTimeout = 2 * time.Second

// probeResult carries the outcome of the liveness probe: the decoded
// PingResult when the daemon answered, or the error when it did not.
type probeResult struct {
	Result rpc.PingResult
	Err    error
}

// daemonResponds probes the daemon behind conn with a cheap request
// before daemonProbeTimeout elapses. It reports both the liveness
// verdict (Err) and the identity the daemon declared, so the caller
// can also check protocol compatibility (edict 1056).
func daemonResponds(ctx context.Context, conn *rpc.Conn) probeResult {
	probeCtx, cancel := context.WithTimeout(ctx, daemonProbeTimeout)
	defer cancel()
	raw, err := conn.Call(probeCtx, rpc.MethodPing, nil)
	if err != nil {
		return probeResult{Err: err}
	}
	var res rpc.PingResult
	if err := wire.Decode(raw, &res); err != nil {
		return probeResult{Err: fmt.Errorf("decode ping: %w", err)}
	}
	return probeResult{Result: res}
}

// evictWedgedDaemon clears a daemon that owns the socket at path but
// stopped answering, so a freshly spawned one can bind. It SIGKILLs the
// PID from the daemon's pidfile — SIGKILL reaches even SIGSTOP'd
// processes, unlike the SIGTERM `pkill` sends — and removes the socket
// file, since rpc.Listen's own stale-socket check is fooled by the same
// backlog behaviour that fools Dial.
func evictWedgedDaemon(path string) {
	pidPath := path + ".pid"
	if data, err := os.ReadFile(pidPath); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 1 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	_ = os.Remove(path)
	_ = os.Remove(pidPath)
}

// daemonLogPath resolves where the spawned daemon's stdout/stderr go:
// asimi-daemon.log under logDir() (same resolution as initLogger:
// $ASIMI_HOME, or cwd in --debug, else ~/.local/share/asimi).
func daemonLogPath() (string, error) {
	dir := logDir()
	if dir == "" {
		return "", fmt.Errorf("could not resolve log directory")
	}
	return filepath.Join(dir, "asimi-daemon.log"), nil
}

// openDaemonLog opens (append/create) the daemon log file, creating its
// directory as needed. On any failure it returns os.Stdout/os.Stderr so
// daemon startup never fails over logging — the previous behaviour is
// the fallback, and the caller should log a warning on err != nil.
func openDaemonLog() (stdout, stderr *os.File, err error) {
	path, err := daemonLogPath()
	if err != nil {
		return os.Stdout, os.Stderr, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return os.Stdout, os.Stderr, err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return os.Stdout, os.Stderr, err
	}
	return f, f, nil
}

// spawnDaemonAndWait starts `asimi daemon` as a child process, hands
// it a readiness pipe via the ASIMI_READY_FD env var, and blocks until
// the child writes a byte (up to autostartReadyTimeout).
//
// The daemon's stdout/stderr must not be the live terminal: the daemon
// itself writes there (internal/daemon/server.go's ready line), and any
// child it spawns — a host-fallback command, a nested git invocation
// emitting a credential prompt — would paint directly over the TUI.
// Both fds are redirected to daemonLogPath() instead.
func spawnDaemonAndWait(ctx context.Context, socketPath string) error {
	selfPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate self exec: %w", err)
	}

	readR, readW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("pipe: %w", err)
	}
	defer readR.Close()

	args := []string{"daemon"}
	if cli.Debug {
		args = append(args, "--debug")
	}
	cmd := exec.CommandContext(ctx, selfPath, args...)
	cmd.Env = append(os.Environ(), "ASIMI_READY_FD=3")
	cmd.ExtraFiles = []*os.File{readW}

	daemonOut, daemonErr, logErr := openDaemonLog()
	if logErr != nil {
		slog.Warn("could not open daemon log; daemon inherits terminal", "error", logErr)
	}
	cmd.Stdout = daemonOut
	cmd.Stderr = daemonErr

	closeDaemonLog := func() {
		if logErr == nil {
			_ = daemonOut.Close()
			// daemonErr aliases daemonOut; closing once is enough.
		}
	}
	if err := cmd.Start(); err != nil {
		_ = readW.Close()
		closeDaemonLog()
		return fmt.Errorf("spawn daemon: %w", err)
	}
	// Parent closes its copy of the write end so the child's close on
	// that fd actually hits EOF in the reader.
	_ = readW.Close()

	// Detach so the daemon outlives this TUI. Go's os/exec will
	// otherwise reap the child process via Wait, which we don't want
	// to do from the TUI.
	go func() { _ = cmd.Wait() }()

	ready := make(chan error, 1)
	go func() {
		buf := make([]byte, 1)
		_, err := io.ReadFull(readR, buf)
		ready <- err
	}()

	// The child holds its own dup of the log fds from the moment of
	// Start; the parent's copies are closed once the readiness wait
	// completes, in every arm of the select below.
	defer closeDaemonLog()

	select {
	case err := <-ready:
		if err != nil {
			return fmt.Errorf("daemon never signalled ready: %w", err)
		}
		return nil
	case <-time.After(autostartReadyTimeout):
		return fmt.Errorf("daemon did not become ready within %s", autostartReadyTimeout)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// installDaemonAutostart wires the TUI to a daemon, spawning one if
// no live socket is found. Symmetrical to installDaemonSocket but
// responsible for starting the daemon.
//
// This is the default wire mode for the TUI. The conn is wrapped in a
// ReconnectingClient so a dropped connection is re-established — and a
// dead daemon respawned — without the user restarting anything. The
// factory reuses connectOrStartDaemon, which already spawns on demand
// and evicts wedged daemons; it also re-runs the SetContext handshake,
// which the daemon requires on every new conn.
func installDaemonAutostart(ctx context.Context, model *TUIModel) (func(*tea.Program), error) {
	if model == nil || model.court == nil {
		return nil, fmt.Errorf("installDaemonAutostart: tui model or court is nil")
	}

	local := model.court
	factory := func() (*rpc.Conn, error) {
		conn, _, err := connectOrStartDaemon(ctx)
		if err != nil {
			return nil, err
		}
		if err := daemonSetContext(ctx, conn); err != nil {
			conn.Close()
			return nil, err
		}
		return conn, nil
	}

	rc := rpc.NewReconnectingClient(factory, local)
	if err := rc.Start(); err != nil {
		return nil, fmt.Errorf("installDaemonAutostart: start: %w", err)
	}

	model.court = rc

	return func(p *tea.Program) {
		rc.RegisterHandler(func(conn *rpc.Conn) {
			rpc.RegisterApprovalHandler(conn, teaSender{p})
			rpc.RegisterEditorHandler(conn, teaSender{p})
		})
	}, nil
}

// daemonSetContext sends the SetContext handshake required before any
// other RPC call on a freshly connected daemon. The daemon disconnects
// clients that fail to handshake within 30s, so every new conn — initial
// or reconnected — must run it.
func daemonSetContext(ctx context.Context, conn *rpc.Conn) error {
	repoInfo := repo.GetRepoInfo()
	username := "guest"
	if u, err := user.Current(); err == nil {
		username = u.Username
	}
	// Resolve the project from the checkout only: a committed [court] project
	// is client-controlled data and must not choose scope (edict 1005). The
	// error is surfaced so an origin-less, ambiguous checkout refuses the
	// handshake instead of silently scoping writes to the wrong project.
	project, err := repo.ResolveProjectSlug(repoInfo.ProjectRoot, repoInfo.HasVCS)
	if err != nil {
		return fmt.Errorf("resolve project scope: %w", err)
	}
	if err := rpc.NewCourtClient(conn).SetContext(ctx, types.SetContextParams{
		Project:         project,
		Username:        username,
		ProjectRoot:     repoInfo.ProjectRoot,
		WorktreePath:    repoInfo.WorktreePath,
		Branch:          repoInfo.Branch,
		APIKeys:         collectAPIKeys(),
		CodexAccountID:  getCodexAccountID(),
		IsolatedHost:    cli.IsolatedHost,
		AtifAgentName:   atifAgentName(),
		Provider:        cli.Provider,
		Model:           cli.Model,
		ReasoningEffort: cli.ReasoningEffort,
	}); err != nil {
		return fmt.Errorf("handshake failed: %w", err)
	}
	return nil
}
