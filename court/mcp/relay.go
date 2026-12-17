package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/runners"
)

// RelaySubcommand is the asimi subcommand serving one sandboxed MCP stdio child.
// BiFrost's transport spawns a process and speaks JSON-RPC over its pipes; that
// process is this relay, which execs the real server inside the Court's sandbox
// container and forwards both streams. The server therefore inherits the
// container's authority, never the host's (edict 1166).
const RelaySubcommand = "mcp-relay"

// RelayEnvVar carries the JSON-encoded RelayTarget to the relay process. It is
// an INLINE KEY=value entry on the transport config on purpose: BiFrost rejects
// a bare env name that is unset in the host os.Getenv before spawning, and the
// relay's own configuration must never be subject to a host-side check.
const RelayEnvVar = "ASIMI_MCP_RELAY_TARGET"

// RelayTarget is everything a relay needs in order to reach the same container
// under the same authority as the Court's own runner: the container identity,
// the mandate's owner pid (so the edict-1036 void-mandate refusal still applies
// in the relay), and the granted sandbox config.
type RelayTarget struct {
	ServerID    string               `json:"server_id"`
	Container   string               `json:"container"`
	Workdir     string               `json:"workdir"`
	ProjectRoot string               `json:"project_root"`
	ImageName   string               `json:"image_name"`
	Slug        string               `json:"slug"`
	OwnerPID    int                  `json:"owner_pid"`
	EdictID     uint                 `json:"edict_id,omitempty"`
	NoCleanup   bool                 `json:"no_cleanup,omitempty"`
	Sandbox     config.SandboxConfig `json:"sandbox"`
	Command     []string             `json:"command"`
	Args        []string             `json:"args,omitempty"`
	Env         []string             `json:"env,omitempty"`
	// StatusPath is where the relay records its diagnostics. It is inside the
	// target because the transport env must carry both, as one inline entry.
	StatusPath string `json:"status_path,omitempty"`
}

// RelayEnvironment renders the inline env entries that carry the target and
// the diagnostics path.
func (t RelayTarget) RelayEnvironment() ([]string, error) {
	raw, err := json.Marshal(t)
	if err != nil {
		return nil, fmt.Errorf("encode mcp relay target: %w", err)
	}
	envs := []string{RelayEnvVar + "=" + string(raw)}
	if t.StatusPath != "" {
		envs = append(envs, RelayStatusVar+"="+t.StatusPath)
	}
	return envs, nil
}

// UnmarshalRelayTarget decodes a relay target from its JSON form.
func UnmarshalRelayTarget(raw string) (RelayTarget, error) {
	var t RelayTarget
	if err := json.Unmarshal([]byte(raw), &t); err != nil {
		return RelayTarget{}, fmt.Errorf("decode mcp relay target: %w", err)
	}
	return t, nil
}

// RunRelayFromEnv reads the target from the environment and relays stdio to the
// sandboxed child.
func RunRelayFromEnv(ctx context.Context) error {
	raw := os.Getenv(RelayEnvVar)
	if raw == "" {
		return fmt.Errorf("%s is not set", RelayEnvVar)
	}
	target, err := UnmarshalRelayTarget(raw)
	if err != nil {
		return err
	}
	return RunRelay(ctx, target)
}

// relayLogger writes the relay's own diagnostics to its stderr. That stream is
// for a human running the relay by hand: under BiFrost the child's stderr is
// drained into a ring buffer nothing reads and then closed, so it does NOT
// reach the Court's log (see RelayStatusVar). The status file is the channel
// the Court actually reads.
//
// Stderr is still the right stream locally, and never stdout: stdout is the
// JSON-RPC channel the transport parses.
func relayLogger(target RelayTarget) *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})).With("subsystem", "mcp-relay", "server_id", target.ServerID, "container", target.Container)
}

// RelayStatusVar names the file the relay writes its diagnostics to. It travels
// as an inline env entry alongside the target, because the relay's own stderr
// is NOT a channel the Court can read: BiFrost builds the child transport with
// `transport.NewStdio` and no options (clientmanager.go:4146), so mcp-go's
// stderrWriter stays nil, `drainStderrIntoRing` only fills a 64 KiB ring buffer
// that nothing in bifrost/core ever drains (Stdio.Stderr has zero callers), and
// the ring is closed when the child exits. Anything the relay writes to stderr
// is therefore dropped (edict 1166, chancellor's finding 1).
//
// The file is the channel that is actually read: the relay appends one JSON
// line per failure, and the bridge drains and logs it per server. A file also
// survives the case the edict names explicitly — the container replaced
// mid-flight — where the relay dies with the transport and nothing else remains.
const RelayStatusVar = "ASIMI_MCP_RELAY_STATUS"

// RelayDiagnostic is one line of the relay's status file.
type RelayDiagnostic struct {
	ServerID   string `json:"server_id"`
	Container  string `json:"container"`
	Phase      string `json:"phase"`
	Error      string `json:"error"`
	OccurredAt string `json:"occurred_at"`
}

// writeDiagnostic appends one JSON line to the relay's status file, best-effort:
// a failure to record must never mask the failure being recorded.
func writeDiagnostic(path string, d RelayDiagnostic) {
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	line, err := json.Marshal(d)
	if err != nil {
		return
	}
	_, _ = f.Write(append(line, '\n'))
}

// RunRelay dials the runner, ensures the container, verifies the binary inside
// it, and executes the configured command with this process's stdio attached.
//
// Every failure mode named in edict 1166 surfaces here, loudly, with the server
// id and the container name: an unreachable runner, a container that cannot be
// brought up, a container replaced or removed mid-flight, and a binary absent
// from the image. None of them falls back to a host exec — falling back would
// grant strictly more authority than the mandate allowed.
//
// The diagnostics go to the status FILE (RelayStatusVar), which the bridge
// drains and logs, and to stderr as a fallback for an operator running the relay
// by hand. Stderr alone is not enough: see RelayStatusVar.
func RunRelay(ctx context.Context, target RelayTarget) error {
	logger := relayLogger(target)
	statusPath := os.Getenv(RelayStatusVar)

	fail := func(phase string, err error) error {
		logger.Error("mcp sandbox relay failed",
			"server_id", target.ServerID, "container", target.Container,
			"phase", phase, "error", err)
		fmt.Fprintf(os.Stderr, "asimi %s: server %q in container %q: %v\n",
			RelaySubcommand, target.ServerID, target.Container, err)
		writeDiagnostic(statusPath, RelayDiagnostic{
			ServerID:   target.ServerID,
			Container:  target.Container,
			Phase:      phase,
			Error:      err.Error(),
			OccurredAt: time.Now().UTC().Format(time.RFC3339Nano),
		})
		return err
	}

	if len(target.Command) == 0 || target.Command[0] == "" {
		return fail("config", fmt.Errorf("no command configured"))
	}

	runner := runners.NewSandboxExecClient(runners.SandboxTarget{
		Container:   target.Container,
		ProjectRoot: target.ProjectRoot,
		Workdir:     target.Workdir,
		ImageName:   target.ImageName,
		Slug:        target.Slug,
		OwnerPID:    target.OwnerPID,
		EdictID:     target.EdictID,
		NoCleanup:   target.NoCleanup,
		Sandbox:     target.Sandbox,
	})

	if err := runner.EnsureContainer(ctx); err != nil {
		return fail("container", fmt.Errorf("sandbox container unavailable: %w", err))
	}

	binary, err := runner.ContainerLookPath(ctx, target.Command[0])
	if err != nil {
		return fail("binary", err)
	}

	argv := append([]string{binary}, target.Args...)
	logger.Info("mcp stdio child relayed into sandbox",
		"server_id", target.ServerID, "container", target.Container,
		"command", strings.Join(argv, " "))

	// ctx dies when the parent transport closes our stdin pipe or the Court
	// tears the bridge down; ExecStream's attach returns then, so no orphan
	// child survives the relay.
	if _, err := runner.ExecStream(ctx, runners.ExecStreamSpec{
		Argv:    argv,
		Workdir: target.Workdir,
		Env:     target.Env,
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
	}); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fail("exec", fmt.Errorf("relay exec: %w", err))
	}
	return nil
}

// drainRelayDiagnostics reads every sandboxed server's relay status file and
// logs each new line with the server id and the container name, then truncates
// the file. It is the Court-facing half of the relay's diagnostics: the relay
// cannot reach this logger directly, and its stderr is dropped by BiFrost.
//
// The read is whole-file-then-truncate, so a relay appending during the drain
// can lose at most one line — acceptable for a diagnostic channel, and the
// alternative (a pipe with reader ordering guarantees) is exactly what BiFrost
// does not give us.
func (b *Bridge) drainRelayDiagnostics() {
	b.mu.RLock()
	paths := make(map[string]string, len(b.relayStatusPaths))
	for id, path := range b.relayStatusPaths {
		paths[id] = path
	}
	b.mu.RUnlock()
	if len(paths) == 0 {
		return
	}

	for serverID, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil || len(data) == 0 {
			continue
		}
		// Truncate first: a failure while logging must not replay old lines
		// forever.
		if err := os.Truncate(path, 0); err != nil {
			continue
		}
		for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var d RelayDiagnostic
			if err := json.Unmarshal([]byte(line), &d); err != nil {
				b.logger.Warn("mcp relay wrote an unparseable diagnostic",
					"server_id", serverID, "line", line)
				continue
			}
			if d.ServerID == "" {
				d.ServerID = serverID
			}
			b.logger.Error("mcp relay reported a failure",
				"server_id", d.ServerID, "container", d.Container,
				"phase", d.Phase, "occurred_at", d.OccurredAt, "error", d.Error)
		}
	}
}
