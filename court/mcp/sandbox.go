package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/maximhq/bifrost/core/schemas"
)

// SandboxStreamer is the part of a runner the bridge needs in order to spawn an
// MCP stdio child inside the sandbox instead of on the host.
// *runners.PodmanRunner implements it; *runners.HostRunner deliberately does
// not.
//
// The dispatch rule (edict 1166): an MCP stdio child is sandboxed iff the
// Court's base runner is a *PodmanRunner whose container is live (or
// creatable). Host spawn happens only under genuine isolated-host — i.e. when
// the runner is a HostRunner because --isolated-host / Cloud Run / headless
// chose it. "podman unavailable" is not that case: InitShellRunner returns a
// *PodmanRunner with a nil fallback there so execution fails closed.
type SandboxStreamer interface {
	SandboxTarget() runners.SandboxTarget
	EnsureContainer(ctx context.Context) error
	ContainerEnv(ctx context.Context, names []string) (map[string]string, error)
	ContainerLookPath(ctx context.Context, binary string) (string, error)
	ExecStream(ctx context.Context, spec runners.ExecStreamSpec) (int, error)
}

// errNotSandboxStreamer reports a runner that claims to be a podman runner but
// cannot be driven as one. It is an error, not a "use the host" signal: a
// runner that reports podman is, by the rule above, a sandboxed runner, so the
// only safe reading of "podman but not streamable" is a refusal.
type errNotSandboxStreamer struct{ runnerType string }

func (e errNotSandboxStreamer) Error() string {
	return fmt.Sprintf("runner reports type %q but cannot stream into its sandbox; "+
		"refusing to spawn the MCP child on the host", e.runnerType)
}

// sandboxStreamer classifies the base runner.
//
//   - ok=true  — sandboxed: the child must be relayed into the container.
//   - ok=false, err=nil — a genuine host runner (isolated host: no sandbox
//     exists), so a local spawn is correct and unchanged.
//   - err != nil — the runner claims podman but cannot be driven as a sandbox.
//     This FAILS CLOSED: the caller must dial nothing, because falling through
//     to a host spawn would grant strictly more authority than the mandate
//     allowed — the invariant this edict calls load-bearing.
func sandboxStreamer(r runners.Runner) (SandboxStreamer, bool, error) {
	if r == nil || r.RunnerType() != "podman" {
		return nil, false, nil
	}
	s, ok := r.(SandboxStreamer)
	if !ok {
		return nil, false, errNotSandboxStreamer{runnerType: r.RunnerType()}
	}
	return s, true, nil
}

// nonInlineEnvNames returns the server's Envs entries that name a variable
// rather than carrying an inline KEY=value. BiFrost rejects those against the
// HOST os.Getenv before spawning, which is meaningless for a child that runs in
// the sandbox: the variable may exist there and not on the host (edict 1166).
func nonInlineEnvNames(env []string) []string {
	var names []string
	for _, entry := range env {
		if strings.Contains(entry, "=") {
			continue
		}
		if name := strings.TrimSpace(entry); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// relayExecutable is the asimi binary the transport spawns for a sandboxed
// server. It is the running process's own executable, so the relay is always
// the same build (and the same authority) as the Court.
func relayExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve asimi executable for mcp relay: %w", err)
	}
	return exe, nil
}

// sandboxDialConfig builds the Bifrost config whose stdio clients are asimi
// relays into the container, and returns the servers that could not be dialed
// (with the reason) so the bridge can log them per server.
//
// It runs at dial time, not construction time: the container does not exist yet
// when the bridge is built (PodmanRunner.initialize creates it lazily on first
// use), so the container is ensured and the binaries resolved here first.
func (b *Bridge) sandboxDialConfig(ctx context.Context, streamer SandboxStreamer) (schemas.MCPConfig, map[string]error) {
	target := streamer.SandboxTarget()
	failures := make(map[string]error)

	if err := streamer.EnsureContainer(ctx); err != nil {
		b.logger.Error("mcp sandbox container unavailable; sandboxed servers will not be dialed",
			"container", target.Container, "error", err)
		for _, srv := range b.cfg.Servers {
			failures[srv.ID] = fmt.Errorf("sandbox container %s unavailable: %w", target.Container, err)
		}
		return schemas.MCPConfig{}, failures
	}

	exe, exeErr := relayExecutable()
	if exeErr != nil {
		for _, srv := range b.cfg.Servers {
			failures[srv.ID] = exeErr
		}
		return schemas.MCPConfig{}, failures
	}

	out := schemas.MCPConfig{
		ClientConfigs:     make([]*schemas.MCPClientConfig, 0, len(b.cfg.Servers)),
		ToolManagerConfig: b.bifrostCfg.ToolManagerConfig,
	}
	for i, srv := range b.cfg.Servers {
		if i >= len(b.bifrostCfg.ClientConfigs) {
			break
		}
		relay, err := b.relayTarget(ctx, streamer, srv)
		if err != nil {
			failures[srv.ID] = err
			continue
		}
		relayEnv, err := relay.RelayEnvironment()
		if err != nil {
			failures[srv.ID] = err
			continue
		}

		client := *b.bifrostCfg.ClientConfigs[i]
		stdio := *client.StdioConfig
		stdio.Command = exe
		stdio.Args = []string{RelaySubcommand}
		// Only the relay target travels as env; the child's own environment is
		// inside it, resolved from the sandbox. BiFrost's host-side os.Getenv
		// check therefore never sees a sandbox-only variable.
		stdio.Envs = relayEnv
		client.StdioConfig = &stdio
		out.ClientConfigs = append(out.ClientConfigs, &client)

		b.mu.Lock()
		b.relayStatusPaths[srv.ID] = relay.StatusPath
		b.mu.Unlock()
	}
	return out, failures
}

// relayTarget resolves one server's sandbox facts: the binary's absolute path
// inside the container and its env values read from the container itself.
func (b *Bridge) relayTarget(ctx context.Context, streamer SandboxStreamer, srv config.MCPServerConfig) (RelayTarget, error) {
	target := streamer.SandboxTarget()
	if len(srv.Command) == 0 {
		return RelayTarget{}, fmt.Errorf("server %q has no stdio command", srv.ID)
	}

	statusPath, err := relayStatusPath(target.ProjectRoot, srv.ID)
	if err != nil {
		// A missing project root costs the file diagnostics, not the dial: the
		// relay still runs and still refuses correctly, it just cannot report
		// back. Say so rather than failing a server that would otherwise work.
		b.logger.Warn("mcp relay diagnostics unavailable; failures inside the relay will not reach this log",
			"server_id", srv.ID, "container", target.Container, "error", err)
	}

	binary, err := streamer.ContainerLookPath(ctx, srv.Command[0])
	if err != nil {
		b.logger.Error("binary not found in sandbox",
			"server_id", srv.ID, "container", target.Container,
			"command", srv.Command[0], "error", err)
		return RelayTarget{}, err
	}

	env := make([]string, 0, len(srv.Env))
	for _, entry := range srv.Env {
		if strings.Contains(entry, "=") {
			env = append(env, entry)
		}
	}
	names := nonInlineEnvNames(srv.Env)
	if len(names) > 0 {
		values, envErr := streamer.ContainerEnv(ctx, names)
		if envErr != nil {
			b.logger.Error("resolve mcp server env in sandbox failed",
				"server_id", srv.ID, "container", target.Container, "error", envErr)
			return RelayTarget{}, envErr
		}
		for _, name := range names {
			value, ok := values[name]
			if !ok {
				b.logger.Warn("mcp server env var is not set in the sandbox",
					"server_id", srv.ID, "container", target.Container, "env", name)
				continue
			}
			env = append(env, name+"="+value)
		}
	}

	return RelayTarget{
		ServerID:    srv.ID,
		Container:   target.Container,
		Workdir:     target.Workdir,
		ProjectRoot: target.ProjectRoot,
		ImageName:   target.ImageName,
		Slug:        target.Slug,
		OwnerPID:    target.OwnerPID,
		EdictID:     target.EdictID,
		NoCleanup:   target.NoCleanup,
		Sandbox:     target.Sandbox,
		Command:     []string{binary},
		Args:        append([]string(nil), srv.Command[1:]...),
		Env:         env,
		StatusPath:  statusPath,
	}, nil
}

// relayStatusPath gives each server its own diagnostics file under the project
// root, so the relay's failures reach a channel the Court reads instead of the
// dead stderr pipe BiFrost leaves (see RelayStatusVar). It lives beside the
// project root — not in a temp dir — so a relay that dies with its container
// still leaves the reason behind for the bridge's next drain.
func relayStatusPath(projectRoot, serverID string) (string, error) {
	if projectRoot == "" {
		return "", fmt.Errorf("no project root for the mcp relay status file of %q", serverID)
	}
	dir := filepath.Join(projectRoot, ".asimi", "mcp-relay")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create mcp relay status dir %s: %w", dir, err)
	}
	return filepath.Join(dir, sanitizeFileName(serverID)+".log"), nil
}

// sanitizeFileName keeps a server id from escaping the status directory.
func sanitizeFileName(id string) string {
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "server"
	}
	return b.String()
}
