package runners

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"al.essio.dev/pkg/shellescape"
	"go.podman.io/podman/v6/pkg/api/handlers"
	"go.podman.io/podman/v6/pkg/bindings/containers"

	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/repo"
)

// SandboxTarget describes a sandbox container well enough for another process
// to address it under the same authority. The MCP stdio relay rebuilds a
// PodmanRunner from it (edict 1166).
type SandboxTarget struct {
	Container   string
	ProjectRoot string
	Workdir     string
	ImageName   string
	Slug        string
	OwnerPID    int
	EdictID     uint
	NoCleanup   bool
	Sandbox     config.SandboxConfig
}

// SandboxTarget reports the container this runner executes commands in.
//
// This is the dispatch rule the MCP bridge consults (edict 1166): an MCP stdio
// child is sandboxed iff the Court's base runner is a *PodmanRunner whose
// container is live or creatable. Host spawn happens only under genuine
// isolated-host — i.e. when the runner is a HostRunner because --isolated-host /
// Cloud Run / headless chose it. "podman unavailable" is not that case:
// InitShellRunner returns a *PodmanRunner with a nil fallback there, precisely
// so execution fails closed with SandboxMissingError.
func (r *PodmanRunner) SandboxTarget() SandboxTarget {
	if r == nil {
		return SandboxTarget{}
	}
	r.mu.Lock()
	imageName, edictID, noCleanup := r.imageName, r.edictID, r.noCleanup
	r.mu.Unlock()
	r.repoMu.RLock()
	projectRoot := r.repoInfo.ProjectRoot
	r.repoMu.RUnlock()

	sandbox := *r.effectiveSandbox()
	return SandboxTarget{
		Container:   r.containerName,
		ProjectRoot: projectRoot,
		Workdir:     r.projectWorkingRoot(),
		ImageName:   imageName,
		Slug:        r.repoSlug(),
		OwnerPID:    r.ownerPIDForContainer(),
		EdictID:     edictID,
		NoCleanup:   noCleanup,
		Sandbox:     sandbox,
	}
}

// NewSandboxExecClient rebuilds a runner in another process (the MCP stdio
// relay) that addresses exactly the same container and carries the same
// authority: the mandate's owner pid and the granted sandbox config are
// restored, so initialize's void-mandate refusal and the container-ownership
// check behave as they do in the Court's process (edicts 1036, 1166).
func NewSandboxExecClient(target SandboxTarget) *PodmanRunner {
	m := &config.Mandate{
		OwnerPID: target.OwnerPID,
		Config:   &config.Config{Sandbox: target.Sandbox},
	}
	r := &PodmanRunner{
		imageName:     target.ImageName,
		containerName: target.Container,
		projectSlug:   target.Slug,
		ownerPID:      os.Getpid(),
		edictID:       target.EdictID,
		noCleanup:     target.NoCleanup,
		config:        &config.SandboxConfig{},
		repoInfo:      repo.RepoInfo{ProjectRoot: target.ProjectRoot, Slug: target.Slug},
		mandate:       m,
	}
	r.establishConn = r.establishConnection
	r.checkImage = r.defaultCheckImage
	return r
}

// EnsureContainer brings the container up or adopts the live one through the
// same authority checks Run uses: a void mandate is refused, and a container
// created under a different authority is never adopted (edict 1036).
//
// MCP dialing calls it before the first spawn so a lazily created container
// cannot turn the first handshake into a silent hang (edict 1166).
func (r *PodmanRunner) EnsureContainer(ctx context.Context) error {
	return r.initialize(ctx)
}

// ContainerName names the container, for per-server log lines.
func (r *PodmanRunner) ContainerName() string {
	if r == nil {
		return ""
	}
	return r.containerName
}

// ExecStreamSpec is a stdio-attached command to run inside the container.
type ExecStreamSpec struct {
	// Argv is executed without a shell, so the child is exactly the configured
	// command — nothing is re-parsed by bash on the way in.
	Argv []string
	// Workdir is the in-container working directory.
	Workdir string
	// Env is the exec environment as KEY=value entries.
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// ExecStream runs a command inside the container with stdin/stdout/stderr
// attached to the supplied streams, and returns its exit code.
//
// It is the sandboxing primitive behind the MCP stdio relay: the child's
// authority is the container's, not the host's. It goes through initialize, so
// the mandate-void refusal and container-ownership rule apply exactly as they
// do for Run — and unlike Run it never falls back to the host, because a
// fallback would grant strictly more authority than the mandate allowed.
func (r *PodmanRunner) ExecStream(ctx context.Context, spec ExecStreamSpec) (int, error) {
	if len(spec.Argv) == 0 || spec.Argv[0] == "" {
		return -1, errors.New("exec stream: empty command")
	}
	if err := r.initialize(ctx); err != nil {
		return -1, err
	}

	// Podman client calls must be derived from the runner's connection context
	// (it carries the bindings client), not from the caller's plain context.
	conn := r.currentConn()
	if conn == nil {
		return -1, fmt.Errorf("exec stream in %s: podman connection unavailable", r.containerName)
	}
	clientCtx, cancel := context.WithCancel(conn)
	defer cancel()
	go func() {
		select {
		case <-ctx.Done():
			cancel()
		case <-clientCtx.Done():
		}
	}()

	// The same base environment a shell command gets, so an MCP child warms the
	// cache the project actually shares (GOCACHE pinned to <projectRoot>, a host
	// bind mount every container of this project sees) rather than a
	// container-local one that dies with the container (edict 1166).
	env := r.baseExecEnv()
	env = append(env, spec.Env...)

	execConfig := &handlers.ExecCreateConfig{
		ExecCreateRequest: struct {
			User         string
			Privileged   bool
			Tty          bool
			ConsoleSize  *[2]uint `json:",omitempty"`
			AttachStdin  bool
			AttachStderr bool
			AttachStdout bool
			DetachKeys   string
			Env          []string
			WorkingDir   string
			Cmd          []string
		}{
			Cmd:          spec.Argv,
			WorkingDir:   spec.Workdir,
			Env:          env,
			Tty:          false,
			AttachStdin:  spec.Stdin != nil,
			AttachStdout: spec.Stdout != nil,
			AttachStderr: spec.Stderr != nil,
		},
	}

	execID, err := containers.ExecCreate(clientCtx, r.containerName, execConfig)
	if err != nil {
		return -1, fmt.Errorf("exec create in %s: %w", r.containerName, err)
	}
	defer func() {
		// Best-effort: the session is over either way. A leftover exec record
		// would otherwise accumulate per MCP server restart.
		_ = containers.ExecRemove(context.WithoutCancel(clientCtx), execID, nil)
	}()

	opts := (&containers.ExecStartAndAttachOptions{}).
		WithAttachInput(spec.Stdin != nil).
		WithAttachOutput(spec.Stdout != nil).
		WithAttachError(spec.Stderr != nil).
		WithOutputStream(spec.Stdout).
		WithErrorStream(spec.Stderr)
	if spec.Stdin != nil {
		opts = opts.WithInputStream(*bufio.NewReader(spec.Stdin))
	}

	// Each attach gets a cloned connection: upstream's newUpgradeRequest
	// mutates conn.Client.Transport in place without synchronization.
	attachCtx, cleanup := isolateAttachConn(clientCtx)
	attachErr := containers.ExecStartAndAttach(attachCtx, execID, opts)
	cleanup()

	if attachErr != nil {
		if ctx.Err() != nil {
			return -1, ctx.Err()
		}
		return -1, fmt.Errorf("exec start in %s: %w", r.containerName, attachErr)
	}

	inspect, err := containers.ExecInspect(context.WithoutCancel(clientCtx), execID, nil)
	if err != nil {
		return -1, fmt.Errorf("exec inspect in %s: %w", r.containerName, err)
	}
	return inspect.ExitCode, nil
}

// RunInSandbox runs a short command inside the container and returns its
// combined output. It exists for the bridge's pre-dial probes (binary lookup,
// env resolution); it never falls back to the host.
func (r *PodmanRunner) RunInSandbox(ctx context.Context, argv []string) (string, int, error) {
	var out bytes.Buffer
	code, err := r.ExecStream(ctx, ExecStreamSpec{Argv: argv, Stdout: &out, Stderr: &out})
	return out.String(), code, err
}

// ContainerLookPath resolves binary to an absolute path inside the container,
// or reports that it is not there. A binary absent from the image must never
// present as a silent 0-tool server, so the bridge refuses to dial on this
// error and logs it loudly (edict 1166).
func (r *PodmanRunner) ContainerLookPath(ctx context.Context, binary string) (string, error) {
	out, code, err := r.RunInSandbox(ctx, []string{"sh", "-c", "command -v -- " + shellescape.Quote(binary)})
	path := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	if err != nil {
		return "", fmt.Errorf("resolve %q in sandbox container %s: %w", binary, r.containerName, err)
	}
	if code != 0 || path == "" {
		return "", fmt.Errorf("binary not found in sandbox container %s", r.containerName)
	}
	return path, nil
}

// ContainerEnv reads the named variables from the container's own environment.
//
// The MCP bridge needs this because BiFrost rejects a non-inline Envs entry
// whose name is unset in the HOST os.Getenv — a check that is meaningless for a
// child that runs in the sandbox, where the variable may exist and the host's
// copy may not (edict 1166). Records are 0x1e-delimited with name and value
// split on 0x1f, so a value containing newlines survives.
func (r *PodmanRunner) ContainerEnv(ctx context.Context, names []string) (map[string]string, error) {
	out := make(map[string]string, len(names))
	if len(names) == 0 {
		return out, nil
	}
	var script strings.Builder
	for _, name := range names {
		q := shellescape.Quote(name)
		script.WriteString("if v=$(printenv " + q + "); then printf '\\036%s\\037%s' " + q + " \"$v\"; fi\n")
	}
	stdout, code, err := r.RunInSandbox(ctx, []string{"sh", "-c", script.String()})
	if err != nil {
		return nil, fmt.Errorf("read env in sandbox container %s: %w", r.containerName, err)
	}
	if code != 0 {
		return nil, fmt.Errorf("read env in sandbox container %s: exit %d", r.containerName, code)
	}
	for _, record := range strings.Split(stdout, "\x1e") {
		name, value, ok := strings.Cut(record, "\x1f")
		if !ok || name == "" {
			continue
		}
		out[name] = value
	}
	return out, nil
}
