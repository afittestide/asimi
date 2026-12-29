package runners

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	spec "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/repo"
	"go.podman.io/podman/v6/pkg/api/handlers"
	"go.podman.io/podman/v6/pkg/bindings"
	"go.podman.io/podman/v6/pkg/bindings/containers"
	"go.podman.io/podman/v6/pkg/specgen"
)

// PodmanRunner executes shell commands in a podman container using per-command
// `podman exec` sessions.
type PodmanRunner struct {
	imageName        string
	containerName    string
	projectSlug      string
	ownerPID         int
	edictID          uint
	allowFallback    bool
	noCleanup        bool
	config           *Config
	mandateMu        sync.RWMutex    // guards mandate (re-bound on client reconnect)
	mandate          *config.Mandate // when non-nil, the granted authority that governs mounts/env
	mandateAlive     func(int) bool  // liveness probe for the mandate owner; nil = processAlive
	repoInfo         repo.RepoInfo
	repoMu           sync.RWMutex // guards repoInfo (re-targeted on worktree entry)
	msgChan          chan<- Msg
	fallback         Runner
	mu               sync.Mutex
	initMu           sync.Mutex // serializes initialize(): one goroutine ensures the container at a time
	conn             context.Context
	establishConn    func(ctx context.Context) (context.Context, error)
	checkImage       func(ctx context.Context) error
	containerStarted bool
}

// MandateVoidError is returned when a mandate's owner process is gone. A
// mandate dies with the client that obtained it, so no new container may be
// created under it (edict 1036).
type MandateVoidError struct {
	OwnerPID int
}

func (e MandateVoidError) Error() string {
	return fmt.Sprintf("mandate is void: owner process %d is gone", e.OwnerPID)
}

// healthcheckTimeout is the maximum time to wait for a healthcheck command.
const healthcheckTimeout = 5 * time.Second

// NewPodmanRunner creates a new PodmanRunner. identifier is used verbatim as
// the container name suffix: connections pass the connection ID (numeric), and
// per-edict runners pass "e{ID}" so each edict gets its own container
// (asimi-shell-{slug}-{identifier}). The "e{ID}" form also yields the edict
// label; the connection runner carries no edict label.
func NewPodmanRunner(cfg *Config, repoInfo repo.RepoInfo, identifier string, fallback Runner) *PodmanRunner {
	imageName := cfg.ImageName
	if imageName == "" {
		imageName = fmt.Sprintf("localhost/asimi/sandbox/%s:latest", repoInfo.Slug)
	}

	containerName := fmt.Sprintf("asimi-shell-%s-%s", repo.SanitizeSegment(repoInfo.Slug), identifier)
	slog.Debug("NewPodmanRunner", "containerName", containerName, "imageName", imageName, "slug", repoInfo.Slug)

	r := &PodmanRunner{
		imageName:     imageName,
		containerName: containerName,
		projectSlug:   repoInfo.Slug,
		ownerPID:      os.Getpid(),
		edictID:       edictIDFromIdentifier(identifier),
		allowFallback: cfg.AllowHostFallback,
		noCleanup:     cfg.NoCleanup,
		config:        cfg,
		repoInfo:      repoInfo,
		fallback:      fallback,
	}
	r.establishConn = r.establishConnection
	r.checkImage = r.defaultCheckImage
	return r
}

// edictIDFromIdentifier parses the "e{ID}" per-edict identifier form. The
// connection runner's numeric identifier returns 0 (no edict).
func edictIDFromIdentifier(identifier string) uint {
	rest, ok := strings.CutPrefix(identifier, "e")
	if !ok || rest == "" {
		return 0
	}
	id, err := strconv.ParseUint(rest, 10, 64)
	if err != nil {
		return 0
	}
	return uint(id)
}

// SetMessageChannel installs the approval/notification channel. When the
// runner also streams progress, each command Run installs a bridging
// callback that turns throttled output chunks into CommandProgressMsg
// values on that channel (nil-safe).
func (r *PodmanRunner) SetMessageChannel(msgChan chan<- Msg) {
	r.msgChan = msgChan
}

// newProgressThrottleFor returns a live-output throttle forwarding captured
// chunks to the runner's message channel as CommandProgressMsg values.
// Coalesced by progressInterval so a chatty command cannot flood the TUI. A
// nil channel disables streaming (nil throttle).
//
// The throttle is returned, never stored on the runner: CoreToolScheduler runs
// up to maxConcurrency tool calls at once and they all share one runner, so a
// runner field would be written by every Run and read by every concurrent
// execCommand — a data race, and output attributed to the wrong command.
func (r *PodmanRunner) newProgressThrottleFor(msgChan chan<- Msg, command string, channelID string) *progressThrottle {
	if msgChan == nil {
		return nil
	}
	fn := func(chunk string) {
		// Never block the command on UI delivery: a full channel drops
		// the chunk rather than stalling the pipeline.
		select {
		case msgChan <- CommandProgressMsg{Command: command, Chunk: chunk, ChannelID: channelID}:
		default:
		}
	}
	return newProgressThrottle(fn, progressInterval)
}

// RunnerName returns the container name this runner executes commands in. The
// Court uses it to scope scheduler aborts (ClearSchedulerMsg) to the sessions
// bound to the restarted runner.
func (r *PodmanRunner) RunnerName() string {
	return r.containerName
}

// SetRepoInfo re-targets the runner at a different working root (e.g. the
// edict's worktree). projectWorkingRoot() derives the exec working directory
// from repoInfo, so this routes subsequent shell commands into the worktree.
func (r *PodmanRunner) SetRepoInfo(repoInfo repo.RepoInfo) {
	r.repoMu.Lock()
	defer r.repoMu.Unlock()
	r.repoInfo = repoInfo
}

// SetMandate binds the granted authority to this runner. When set, the
// container is built from mandate.Config (the Ruler's granted, stripped config)
// rather than the raw requested config, and the mandate's owner PID and the
// authority fingerprint are stamped on the container. A nil mandate keeps the
// legacy behavior: the runner's config is used as-is (tests and any
// pre-mandate path).
//
// It may be called on a runner that is already in use: the Court re-binds a
// reconnected client's mandate onto live per-edict runners, and the trust
// dialog binds a restrictive mandate first and the Ruler's granted one after
// it answers. When the grant changes the container that was built under the
// old grant cannot be kept — its mounts and env are baked into the podman spec
// — so containerStarted is cleared and the next initialize re-runs the
// authority check, which recreates it (edict 1166).
func (r *PodmanRunner) SetMandate(m *config.Mandate) {
	r.mandateMu.Lock()
	previous := r.mandate
	r.mandate = m
	before := SandboxAuthority(sandboxOf(previous))
	after := SandboxAuthority(sandboxOf(m))
	r.mandateMu.Unlock()

	if before == after {
		return
	}
	r.mu.Lock()
	r.containerStarted = false
	r.mu.Unlock()
}

// sandboxOf returns the granted sandbox config of a mandate, or nil. It reads
// m.Config only — a nil mandate grants nothing and yields an empty fingerprint.
func sandboxOf(m *config.Mandate) *Config {
	if m == nil || m.Config == nil {
		return nil
	}
	return &m.Config.Sandbox
}

// Mandate returns the authority bound by SetMandate, or nil. It exists so the
// Court can assert that every runner it hands out is under the session's
// mandate rather than the raw requested config (edict 1036).
func (r *PodmanRunner) Mandate() *config.Mandate {
	if r == nil {
		return nil
	}
	r.mandateMu.RLock()
	defer r.mandateMu.RUnlock()
	return r.mandate
}

// currentMandate returns the bound mandate under the read lock. Callers must
// not retain the pointer across a re-bind; use the accessors below instead.
func (r *PodmanRunner) currentMandate() *config.Mandate {
	r.mandateMu.RLock()
	defer r.mandateMu.RUnlock()
	return r.mandate
}

// effectiveSandbox returns the sandbox config that governs container creation.
// With a mandate bound it is the mandate's granted (stripped) config — the
// single source of truth. Without one the runner's own config is used, so
// non-mandate callers (and tests) are unaffected.
func (r *PodmanRunner) effectiveSandbox() *Config {
	if m := r.currentMandate(); m != nil && m.Config != nil {
		sb := m.Config.Sandbox
		return &sb
	}
	return r.config
}

// ownerPIDForContainer is the PID stamped as the container owner: the mandate's
// owner when bound, else this process. A mandate whose owner is gone must never
// reach here (see voidMandate).
func (r *PodmanRunner) ownerPIDForContainer() int {
	if m := r.currentMandate(); m != nil && m.OwnerPID > 0 {
		return m.OwnerPID
	}
	return r.ownerPID
}

// voidMandate reports a bound mandate whose owner process is gone, or nil. A
// mandate dies with the client that obtained it, so a void mandate must never
// create a container (edict 1036). It takes one snapshot of the binding, so a
// concurrent re-bind cannot make the check and the error disagree.
func (r *PodmanRunner) voidMandate() *config.Mandate {
	m := r.currentMandate()
	if m == nil {
		return nil
	}
	alive := r.mandateAlive
	if alive == nil {
		alive = processAlive
	}
	if m.OwnerAlive(alive) {
		return nil
	}
	return m
}

// containerAuthorityMatches reports whether an existing container's labels
// record the same authority this runner would stamp. A container created under
// a different owner (another client process, a dead session, or before
// ownership was labelled) or under a different grant (a restrictive mandate
// bound before the trust dialog answered, then widened when the Ruler's grant
// arrived) carries mounts baked in at create time, so it must be recreated
// rather than reused — otherwise a declined grant would be inherited from
// whoever created it (edict 1036) and a later grant would never land (e1166).
//
// The comparison is against the mandate's owner when bound, else this process,
// and against the fingerprint of the granted mounts/env. An unlabelled
// container (created before labels existed) never matches: it cannot prove
// which authority it was built under, and recreating it is cheap compared with
// silently enforcing an unknown grant.
func (r *PodmanRunner) containerAuthorityMatches(labels map[string]string) bool {
	recorded, err := strconv.Atoi(labels[SandboxLabelOwnerPID])
	if err != nil {
		return false
	}
	if recorded != r.ownerPIDForContainer() {
		return false
	}
	return labels[SandboxLabelAuthority] == SandboxAuthority(r.effectiveSandbox())
}

func (r *PodmanRunner) initialize(ctx context.Context) error {
	slog.Debug("initializing podman shell runner")

	// A mandate whose owner is gone is void: it may not create a container AND
	// it may not adopt an existing one. Mounts are baked into a container's
	// spec at create time, so a reused container keeps whatever authority it
	// was created with — gating only the create path would let a dead session's
	// read-write bind outlive the grant that authorised it (edict 1036).
	if m := r.voidMandate(); m != nil {
		return MandateVoidError{OwnerPID: m.OwnerPID}
	}

	conn := r.currentConn()

	if conn == nil {
		if err := r.preflightSandbox(ctx); err != nil {
			return err
		}

		slog.Debug("establishing podman connection")
		var err error
		conn, err = r.establishConn(context.Background())
		if err != nil {
			return fmt.Errorf("failed to connect to podman: %w", err)
		}
		r.mu.Lock()
		r.conn = conn
		r.mu.Unlock()
		slog.Debug("podman connection established")
	} else if conn.Err() != nil {
		slog.Info("podman connection cancelled, re-establishing", "error", conn.Err())

		var err error
		conn, err = r.establishConn(context.Background())
		if err != nil {
			return fmt.Errorf("failed to reconnect to podman: %w", err)
		}
		r.mu.Lock()
		r.conn = conn
		r.mu.Unlock()
		slog.Debug("podman connection re-established")
	}

	// Fast path: the container this runner already started is still running
	// and healthy. Every shell command passes here, so it must not take
	// initMu — serializing it would queue concurrent tool calls behind one
	// another.
	if r.fastHealthy(ctx, conn) {
		return nil
	}

	// Ensure path: exactly one goroutine reconciles containerStarted with
	// podman at a time. Two callers that both saw "not started" would each
	// create a container under the same name; the loser's "remove stale
	// container" then deleted the winner's container mid-create and the
	// winner's Start failed with lstat .../overlay-containers/<id>: no such
	// file or directory (daemon log, 2026-12-22 08:14:54).
	r.initMu.Lock()
	defer r.initMu.Unlock()
	return r.ensureStarted(ctx, conn)
}

// fastHealthy reports whether the container this runner already started is
// still running and passes the healthcheck. It never mutates containerStarted:
// a false result sends the caller to ensureStarted, which serializes recovery.
func (r *PodmanRunner) fastHealthy(ctx context.Context, conn context.Context) bool {
	r.mu.Lock()
	started := r.containerStarted
	r.mu.Unlock()
	if !started {
		return false
	}

	inspectData, err := containers.Inspect(conn, r.containerName, nil)
	if err != nil || !inspectData.State.Running {
		return false
	}
	if err := r.healthcheck(ctx); err != nil {
		return false
	}
	slog.Debug("container already started, skipping checks", "containerName", r.containerName)
	slog.Info("existing container is healthy", "containerName", r.containerName)
	slog.Debug("initialization complete")
	return true
}

// ensureStarted runs under initMu: it claims the container, adopts or creates
// one as the authority check allows, and recovers from a stopped, missing or
// unhealthy container. A reset clears containerStarted and retries the loop
// rather than recursing, so the claimed flag is never observed in a
// half-created state by another goroutine.
func (r *PodmanRunner) ensureStarted(ctx context.Context, conn context.Context) error {
	for {
		existingRunning := false
		containerWasAlreadyStarted := false

		r.mu.Lock()
		if !r.containerStarted {
			r.containerStarted = true
			r.mu.Unlock()

			slog.Debug("ensuring container for this instance", "containerName", r.containerName)

			inspectData, err := containers.Inspect(conn, r.containerName, nil)
			// A container created under a different authority may not be adopted:
			// its mounts were baked in at create time, so reusing it would enforce
			// someone else's grant. Remove it and create a fresh one from THIS
			// runner's mandate (edict 1036).
			var recordedLabels map[string]string
			if err == nil && inspectData.Config != nil {
				recordedLabels = inspectData.Config.Labels
			}
			adoptable := err == nil && r.containerAuthorityMatches(recordedLabels)
			if err == nil && !adoptable {
				slog.Info("removing container created under a different authority",
					"containerName", r.containerName,
					"ownerLabel", recordedLabels[SandboxLabelOwnerPID],
					"wantOwner", strconv.Itoa(r.ownerPIDForContainer()))
				forceTrue := true
				volumesTrue := true
				if _, rmErr := containers.Remove(conn, r.containerName, &containers.RemoveOptions{Force: &forceTrue, Volumes: &volumesTrue}); rmErr != nil {
					r.markNotStarted()
					return fmt.Errorf("failed to remove container created under a different authority: %w", rmErr)
				}
			}
			if adoptable {
				if inspectData.State.Running {
					slog.Debug("container already running", "containerName", r.containerName)
					existingRunning = true
					r.sendContainerLaunched(fmt.Sprintf("%d", inspectData.State.Pid))
				} else {
					slog.Debug("starting existing container", "containerName", r.containerName)
					if err := containers.Start(conn, r.containerName, nil); err != nil {
						r.markNotStarted()
						return fmt.Errorf("failed to start existing container: %w", err)
					}
					slog.Debug("existing container started", "containerName", r.containerName)
					startedInspect, err := containers.Inspect(conn, r.containerName, nil)
					if err != nil {
						r.markNotStarted()
						return fmt.Errorf("failed to inspect started container: %w", err)
					}
					r.sendContainerLaunched(fmt.Sprintf("%d", startedInspect.State.Pid))
				}
			} else {
				slog.Debug("container doesn't exist, creating new one", "containerName", r.containerName)
				containerID, err := r.createContainer(ctx)
				if err != nil {
					r.markNotStarted()
					return err
				}
				r.sendContainerLaunched(containerID)
			}
		} else {
			r.mu.Unlock()

			inspectData, err := containers.Inspect(conn, r.containerName, nil)
			if err != nil {
				slog.Info("container inspect failed, resetting", "error", err)
				r.markNotStarted()
				continue
			}
			if !inspectData.State.Running {
				slog.Info("container stopped externally, resetting for re-creation", "containerName", r.containerName)
				r.markNotStarted()
				continue
			}

			containerWasAlreadyStarted = true
			slog.Debug("container already started, skipping checks", "containerName", r.containerName)
		}

		// Healthcheck: when reusing an already-running container.
		if existingRunning || containerWasAlreadyStarted {
			if err := r.healthcheck(ctx); err != nil {
				slog.Info("container unhealthy, force-killing and recreating", "containerName", r.containerName, "error", err)

				forceTrue := true
				volumesTrue := true
				if _, rmErr := containers.Remove(conn, r.containerName, &containers.RemoveOptions{Force: &forceTrue, Volumes: &volumesTrue}); rmErr != nil {
					return fmt.Errorf("failed to remove unhealthy container: %w", rmErr)
				}

				r.markNotStarted()

				if r.msgChan != nil {
					r.msgChan <- SandboxUnhealthyMsg{
						Message:       "🔄 Stale container detected and recreated",
						ContainerName: r.containerName,
					}
				}

				continue
			}
			slog.Info("existing container is healthy", "containerName", r.containerName)
		}

		slog.Debug("initialization complete")
		return nil
	}
}

// markNotStarted clears the claimed flag so the next ensureStarted reconciles
// containerStarted with podman again.
func (r *PodmanRunner) markNotStarted() {
	r.mu.Lock()
	r.containerStarted = false
	r.mu.Unlock()
}

// preflightTimeout bounds the whole image check. The local `podman image
// exists` probe is bounded separately (imageExistsTimeout); this outer budget
// exists so a pull-on-miss — not a 5s operation — is not silently timed out.
const preflightTimeout = 5 * time.Minute

func (r *PodmanRunner) preflightSandbox(ctx context.Context) error {
	if err := r.checkSandboxFiles(); err != nil {
		return err
	}

	probeCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	return r.checkImage(probeCtx)
}

func (r *PodmanRunner) defaultCheckImage(ctx context.Context) error {
	r.repoMu.RLock()
	root := r.repoInfo.ProjectRoot
	r.repoMu.RUnlock()
	return CheckSandboxImageAvailable(ctx, r.imageName, root)
}

func (r *PodmanRunner) checkSandboxFiles() error {
	root := r.projectWorkingRoot()
	if root == "" {
		return nil
	}

	required := []string{
		".agents/sandbox",
		".agents/sandbox/Dockerfile",
		".agents/sandbox/bashrc",
	}
	for _, rel := range required {
		if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
			return SandboxSetupMissingError{}
		}
	}

	return nil
}

func (r *PodmanRunner) projectWorkingRoot() string {
	r.repoMu.RLock()
	repoInfo := r.repoInfo
	r.repoMu.RUnlock()
	if repoInfo.ProjectRoot == "" {
		return ""
	}
	if repoInfo.WorktreePath != "" {
		return filepath.Join(repoInfo.ProjectRoot, repoInfo.WorktreePath)
	}
	return repoInfo.ProjectRoot
}

// projectCacheRoot returns the main project root (never the worktree), the
// anchor for the shared GOCACHE. The main root is bind-mounted into the
// container at the same absolute path, so <ProjectRoot>/.gocache is stable
// from inside the container regardless of the worktree the shell runs in.
func (r *PodmanRunner) projectCacheRoot() string {
	r.repoMu.RLock()
	defer r.repoMu.RUnlock()
	return r.repoInfo.ProjectRoot
}

// repoSlug returns the project slug (e.g. "owner/repo") without holding the
// lock for callers that only need a snapshot.
func (r *PodmanRunner) repoSlug() string {
	r.repoMu.RLock()
	defer r.repoMu.RUnlock()
	return r.repoInfo.Slug
}

// cacheVolumeName expands a cache_volumes source pattern into a concrete
// volume name. The "<slug>" placeholder becomes the sanitized project slug —
// the same sanitize path the container name uses, and necessary because a raw
// "owner/repo" slug contains "/" which is illegal in a volume name. Keying by
// slug (not by path) is what makes the cache shared across edicts and
// worktrees of one project while different projects stay separate.
func cacheVolumeName(source, slug string) string {
	return strings.ReplaceAll(source, "<slug>", repo.SanitizeSegment(slug))
}

// namedCacheVolumes builds the named volumes for a set of cache_volumes
// entries. Destinations are absolute in-container paths: no host stat and no
// worktree-relative resolution happens, unlike PlatformOverlays. Nil entries
// yield nil, so an empty CacheVolumes is a strict no-op.
func namedCacheVolumes(cacheVolumes []Mount, slug string) []*specgen.NamedVolume {
	if len(cacheVolumes) == 0 {
		return nil
	}
	volumes := make([]*specgen.NamedVolume, 0, len(cacheVolumes))
	for _, cv := range cacheVolumes {
		volumes = append(volumes, &specgen.NamedVolume{
			Name: cacheVolumeName(cv.Source, slug),
			Dest: cv.Destination,
		})
	}
	return volumes
}

// healthcheck runs a simple exec command to verify the container is responsive.
func (r *PodmanRunner) healthcheck(ctx context.Context) error {
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()

	// Derive from conn (has podman client) with timeout, but also respect
	// the caller's ctx for cancellation.
	hcCtx, cancel := context.WithTimeout(conn, healthcheckTimeout)
	defer cancel()

	go func() {
		select {
		case <-ctx.Done():
			cancel()
		case <-hcCtx.Done():
		}
	}()

	// A probe that asserts nothing is not a probe. The sentinel exists so it
	// can be asserted, and a zero exit status with no output is worse than a
	// failure: initialize() treats a nil error as "existing container is
	// healthy" and reuses it, so the whole court would run on a dead shell.
	output, exitCode, err := r.execCommand(hcCtx, "echo __ASIMI_HEALTHY", nil)
	if err != nil {
		return fmt.Errorf("healthcheck: exec failed: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("healthcheck: probe exited with status %d", exitCode)
	}
	if !strings.Contains(output, "__ASIMI_HEALTHY") {
		return fmt.Errorf("healthcheck: probe produced no sentinel (exit 0, output %q) — the exec attach path may be silently discarding streams", output)
	}
	slog.Info("healthcheck passed")
	return nil
}

func (r *PodmanRunner) establishConnection(ctx context.Context) (context.Context, error) {
	slog.Debug("attempting to establish podman connection")

	// An explicit CONTAINER_HOST wins: it is the podman-standard way to name
	// the service socket, and it is how CI points the client at the rootless
	// socket it started ($XDG_RUNTIME_DIR/podman/podman.sock). The platform
	// probes below would otherwise dial /var/run/podman/podman.sock, which a
	// rootless `podman system service` never creates — the client and the
	// socket would disagree on the path. Honoring it here (rather than only
	// inside bindings, which the explicit URIs below bypass) is what makes the
	// exported variable meaningful.
	if host := os.Getenv("CONTAINER_HOST"); host != "" {
		slog.Debug("connecting via CONTAINER_HOST", "host", host)
		conn, err := bindings.NewConnection(context.Background(), host)
		if err == nil {
			slog.Debug("successfully connected via CONTAINER_HOST")
			return conn, nil
		}
		slog.Debug("failed to connect via CONTAINER_HOST", "host", host, "error", err)
		return nil, err
	}

	currentUser, err := user.Current()
	if err != nil {
		return nil, fmt.Errorf("failed to get current user: %w", err)
	}

	// macOS applehv machine sockets live under $TMPDIR/podman/ (podman 4.x+ on Apple Silicon)
	tmpPodmanDir := filepath.Join(os.TempDir(), "podman")
	if matches, err := filepath.Glob(filepath.Join(tmpPodmanDir, "*-api.sock")); err == nil {
		// Try the default machine socket first, then any others
		var sorted []string
		defaultSock := filepath.Join(tmpPodmanDir, "podman-machine-default-api.sock")
		for _, m := range matches {
			if m == defaultSock {
				sorted = append([]string{m}, sorted...)
			} else {
				sorted = append(sorted, m)
			}
		}
		for _, sock := range sorted {
			slog.Debug("trying macOS applehv podman socket", "socket", sock)
			conn, err := bindings.NewConnection(context.Background(), "unix://"+sock)
			if err == nil {
				slog.Debug("successfully connected via macOS applehv socket", "socket", sock)
				return conn, nil
			}
			slog.Debug("failed to connect via macOS applehv socket", "socket", sock, "error", err)
		}
	}

	// macOS qemu machine socket (older podman installations)
	macOSSocket := filepath.Join(currentUser.HomeDir, ".local/share/containers/podman/machine/podman.sock")
	slog.Debug("trying macOS qemu podman socket", "socket", macOSSocket)
	if _, err := os.Stat(macOSSocket); err == nil {
		conn, err := bindings.NewConnection(context.Background(), "unix://"+macOSSocket)
		if err == nil {
			slog.Debug("successfully connected via macOS qemu socket")
			return conn, nil
		}
		slog.Debug("failed to connect via macOS socket", "error", err)
	}

	// Linux: user runtime socket
	userSocket := fmt.Sprintf("unix:///run/user/%s/podman/podman.sock", currentUser.Uid)
	slog.Debug("trying user socket", "socket", userSocket)
	if conn, err := bindings.NewConnection(context.Background(), userSocket); err == nil {
		slog.Debug("successfully connected via user socket")
		return conn, nil
	}

	// Linux: root system socket
	slog.Debug("trying system socket")
	conn, err := bindings.NewConnection(context.Background(), "unix:///var/run/podman/podman.sock")
	if err != nil {
		slog.Debug("failed to connect via system socket", "error", err)
		return nil, err
	}

	slog.Debug("successfully connected via system socket")
	return conn, nil
}

func (r *PodmanRunner) createContainer(ctx context.Context) (string, error) {
	slog.Debug("creating new container", "image", r.imageName, "containerName", r.containerName, "noCleanup", r.noCleanup)

	// A mandate whose owner is gone is void: refuse to create a container under
	// it. The owner is the client that obtained the mandate, and the mandate
	// does not outlive it (edict 1036).
	if m := r.voidMandate(); m != nil {
		return "", MandateVoidError{OwnerPID: m.OwnerPID}
	}

	sandboxCfg := r.effectiveSandbox()

	// Reclaim build artifacts first when the podman store is tight; a full VM
	// makes `podman build`/create fail with ENOSPC.
	r.ensureSandboxDiskHeadroom(ctx)

	s := specgen.NewSpecGenerator(r.imageName, false)
	s.Name = r.containerName
	autoRemove := !r.noCleanup
	s.Remove = &autoRemove
	if r.noCleanup {
		slog.Info("Container will NOT be auto-removed on exit (--no-cleanup flag set)")
	}

	terminal := false
	s.Terminal = &terminal
	s.Env = map[string]string{"TERM": "dumb"}
	s.Labels = SandboxLabels(r.projectSlug, r.ownerPIDForContainer(), r.edictID, SandboxAuthority(sandboxCfg))
	for _, kv := range NonInteractiveGitEnv() {
		name, val, _ := strings.Cut(kv, "=")
		s.Env[name] = val
	}
	for _, name := range sandboxCfg.PassthroughEnv {
		if val, ok := os.LookupEnv(name); ok {
			s.Env[name] = val
		}
	}
	s.NetNS = specgen.Namespace{NSMode: specgen.Host}
	s.Command = []string{"sleep", "infinity"}

	r.repoMu.RLock()
	projectRoot := r.repoInfo.ProjectRoot
	r.repoMu.RUnlock()
	absPath, err := filepath.Abs(projectRoot)
	if err != nil {
		return "", fmt.Errorf("failed to get absolute path: %w", err)
	}

	slog.Debug("mounting directory to container", "source", absPath, "destination", absPath)

	mounts := []spec.Mount{
		{
			Type:        "bind",
			Source:      absPath,
			Destination: absPath,
		},
	}

	for _, m := range sandboxCfg.AdditionalMounts {
		if _, err := os.Stat(m.Source); err != nil {
			// Never hand podman a missing bind source: it silently creates an
			// empty root-owned directory on the host, which then shadows the
			// real config dir (e.g. ~/.config/gcloud) on the next attempt.
			slog.Warn("skipping additional mount with a missing source",
				"source", m.Source, "destination", m.Destination, "error", err)
			continue
		}
		slog.Debug("adding additional mount", "source", m.Source, "destination", m.Destination, "readOnly", m.ReadOnly)
		mount := spec.Mount{
			Type:        "bind",
			Source:      m.Source,
			Destination: m.Destination,
		}
		// A host path is read-only unless the Ruler's grant opened it for
		// writing. This is the property that closes the gcloud hole: the repo
		// can request a writable bind, but only an explicit grant emits one
		// without "ro" (edict 1036). ReadOnly defaults to true for
		// additional_mounts (see config.applyMountReadOnlyDefaults).
		if m.ReadOnly {
			mount.Options = []string{"ro"}
		}
		mounts = append(mounts, mount)
	}

	for _, relPath := range sandboxCfg.PlatformOverlays {
		overlayDest := filepath.Join(absPath, relPath)
		info, err := os.Stat(overlayDest)
		if err != nil {
			slog.Warn("platform overlay host path does not exist", "path", overlayDest, "overlay", relPath)
			continue
		}
		if info.IsDir() {
			volumeName := fmt.Sprintf("asimi-overlay-%s-%s", md5Hash(absPath), sanitizePath(relPath))
			slog.Debug("adding directory overlay as named volume", "volume", volumeName, "destination", overlayDest)
			s.Volumes = append(s.Volumes, &specgen.NamedVolume{
				Name: volumeName,
				Dest: overlayDest,
			})
		} else {
			overlayDataDir, err := overlayFileDir(absPath)
			if err != nil {
				return "", fmt.Errorf("failed to create overlay data directory: %w", err)
			}
			overlayFilePath := filepath.Join(overlayDataDir, sanitizePath(relPath))
			if _, err := os.Stat(overlayFilePath); err != nil {
				if err := os.WriteFile(overlayFilePath, nil, 0644); err != nil {
					return "", fmt.Errorf("failed to create overlay file: %w", err)
				}
			}
			slog.Debug("adding file overlay as bind mount", "source", overlayFilePath, "destination", overlayDest)
			mounts = append(mounts, spec.Mount{
				Type:        "bind",
				Source:      overlayFilePath,
				Destination: overlayDest,
			})
		}
	}

	// Cache volumes: absolute-destination named volumes, no host stat and no
	// worktree-relative resolution. The name is keyed by project slug (not by
	// path), so all edicts of a project share one cache and it survives
	// container removal — Remove passes Volumes:true, which reaps only
	// anonymous volumes.
	for _, v := range namedCacheVolumes(sandboxCfg.CacheVolumes, r.repoSlug()) {
		slog.Debug("adding cache volume", "volume", v.Name, "destination", v.Dest)
		s.Volumes = append(s.Volumes, v)
	}

	s.Mounts = mounts

	conn := r.currentConn()

	slog.Debug("calling CreateWithSpec")
	createResponse, err := containers.CreateWithSpec(conn, s, nil)
	if err != nil {
		if strings.Contains(err.Error(), "is already in use") {
			slog.Info("container name already in use, removing stale container", "containerName", r.containerName)
			force := true
			volumes := true
			if _, rmErr := containers.Remove(conn, r.containerName, &containers.RemoveOptions{Force: &force, Volumes: &volumes}); rmErr != nil {
				return "", fmt.Errorf("failed to remove stale container: %w", rmErr)
			}
			slog.Info("stale container removed, retrying creation", "containerName", r.containerName)
			createResponse, err = containers.CreateWithSpec(conn, s, nil)
			if err != nil {
				return "", fmt.Errorf("failed to create container after removing stale one: %w", err)
			}
		} else {
			return "", fmt.Errorf("failed to create container: %w", err)
		}
	}
	slog.Debug("container created", "containerID", createResponse.ID)

	slog.Debug("starting container", "containerID", createResponse.ID)
	if err := containers.Start(conn, createResponse.ID, nil); err != nil {
		return "", fmt.Errorf("failed to start container: %w", err)
	}
	slog.Debug("container started successfully", "containerID", createResponse.ID)

	return createResponse.ID, nil
}

// sendContainerLaunched notifies the TUI that a container is running.
func (r *PodmanRunner) sendContainerLaunched(containerID string) {
	if r.msgChan != nil {
		r.msgChan <- ContainerLaunchedMsg{
			Message:     "🐳 Container launched",
			ContainerID: containerID,
		}
	}
}

// baseExecEnv is the environment every in-container exec starts from: the
// sandbox's shell bootstrap, non-interactive git, the GOCACHE pin, and the
// granted passthrough variables.
//
// It lives here, shared by execCommand (shell commands) and ExecStream (the MCP
// stdio relay), because a difference between the two is a difference in what a
// child can see: pinning GOCACHE only on the shell path would leave an MCP
// server warming a cache nobody else reads (edict 1166).
func (r *PodmanRunner) baseExecEnv() []string {
	env := []string{"BASH_ENV=/root/.bashrc", "TERM=dumb"}
	env = append(env, NonInteractiveGitEnv()...)
	// Pin GOCACHE to the main project root (never the worktree) so every
	// edict's worktree reuses one shared, bind-mounted Go build cache.
	env = append(env, GoCacheEnv(r.projectCacheRoot())...)
	for _, name := range r.effectiveSandbox().PassthroughEnv {
		if name == "GOCACHE" {
			// GOCACHE is pinned by the runner (shared worktree cache); a
			// passthrough value would be a duplicate env key with
			// implementation-defined precedence.
			continue
		}
		if val, ok := os.LookupEnv(name); ok {
			env = append(env, fmt.Sprintf("%s=%s", name, val))
		}
	}
	return env
}

// execCommand creates a podman exec session, starts and attaches to it,
// collects stdout/stderr, inspects the exit code, and removes the session.
// The caller is responsible for deriving ctx from r.conn with the appropriate
// timeout and cancellation forwarding (see Run and healthcheck).
// Returns the combined output and the exit code.
func (r *PodmanRunner) execCommand(ctx context.Context, command string, progress *progressThrottle) (string, int, error) {
	env := r.baseExecEnv()

	workingDir := r.projectWorkingRoot()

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
			Cmd:          []string{"bash", "-c", command},
			WorkingDir:   workingDir,
			Env:          env,
			Tty:          false,
			AttachStdout: true,
			AttachStderr: true,
		},
	}

	slog.Debug("creating exec session", "command", command)
	execID, err := containers.ExecCreate(ctx, r.containerName, execConfig)
	if err != nil {
		return "", -1, fmt.Errorf("exec create failed: %w", err)
	}

	var stdoutBuf, stderrBuf bytes.Buffer

	// Live progress: tee both streams through the throttle (nil-safe).
	opts := (&containers.ExecStartAndAttachOptions{}).
		WithOutputStream(newTeeWriter(&stdoutBuf, progress)).
		WithErrorStream(newTeeWriter(&stderrBuf, progress)).
		WithAttachOutput(true).
		WithAttachError(true)

	slog.Debug("starting exec session", "execID", execID)

	// Known limitation, not fixed here: ExecStartAndAttach returns only when
	// the attach stream closes, so an in-container descendant holding the
	// exec's stdout keeps *that call* open. The select below still bounds
	// the wait at ctx: the tool returns at the deadline/cancellation even
	// while the attach goroutine lingers until its socket closes. Ending
	// the in-container wait itself would need a container-scoped kill (and
	// `init: true` in the sandbox spec) — a follow-up edict, not this one.
	// The exit code stays recoverable because ExecInspect runs afterwards.
	//
	// Upstream podman's newUpgradeRequest mutates conn.Client.Transport in
	// place without synchronization and never restores it, so each attach
	// gets a cloned connection; its cleanup runs with the goroutine, which
	// may outlive this function when ctx dies first.
	attachDone := make(chan error, 1)
	go func() {
		attachCtx, cleanupAttach := isolateAttachConn(ctx)
		attachErr := containers.ExecStartAndAttach(attachCtx, execID, opts)
		cleanupAttach()
		attachDone <- attachErr
	}()

	// The deadline/cancellation must be enforced regardless of child
	// liveness (issue #170): the attach can outlast ctx and, when it does
	// return, carries no error of its own (the demux loop fails only on
	// socket errors, and ctx cancellation injects none). Returning at
	// ctx.Done() is what makes the cap real — the tool answers at the cap,
	// not after the socket closes. The abandoned goroutine keeps writing
	// only into its own buffers, which we must NOT read here.
	var attachErr error
	select {
	case attachErr = <-attachDone:
	case <-ctx.Done():
		// Dead ctx: deadline (124) or a ruler's cancellation (130) is
		// Run's call. ctx.Err() is the unwrapped cause, so the two stay
		// distinguishable — one "any dead ctx" sentinel would erase that.
		return "", -1, ctx.Err()
	}
	if attachErr == nil && ctx.Err() != nil {
		// The attach won the race but the ctx died; same classification.
		return "", -1, ctx.Err()
	}
	if attachErr != nil {
		return "", -1, fmt.Errorf("exec start failed: %w", attachErr)
	}

	inspectData, err := containers.ExecInspect(ctx, execID, nil)
	if err != nil {
		return "", -1, fmt.Errorf("exec inspect failed: %w", err)
	}

	// Cleanup exec session (best-effort).
	if rmErr := containers.ExecRemove(ctx, execID, nil); rmErr != nil {
		slog.Debug("exec remove failed (non-fatal)", "execID", execID, "error", rmErr)
	}

	output := stdoutBuf.String()
	if stderrBuf.Len() > 0 {
		if output != "" {
			output += "\n"
		}
		output += stderrBuf.String()
	}

	return output, inspectData.ExitCode, nil
}

func (r *PodmanRunner) Run(ctx context.Context, input Input) (Output, error) {
	slog.Debug("Run called", "command", input.Command)

	if err := r.initialize(ctx); err != nil {
		slog.Error("failed to initialize", "error", err)
		// A void mandate is a REFUSAL, not an outage: the mandate granted no
		// authority at all, so falling back to the host would grant strictly
		// more than it allowed. Return it before the fallback check.
		var voidErr MandateVoidError
		if errors.As(err, &voidErr) {
			return Output{}, voidErr
		}
		if r.allowFallback && r.fallback != nil {
			slog.Warn("sandbox unavailable, falling back to host shell", "command", input.Command)
			out, fallbackErr := r.fallback.Run(ctx, input)
			return out, SandboxFallbackError{Err: err, FallbackErr: fallbackErr}
		}
		return Output{}, err
	}

	timeoutMinutes := 10
	if r.config.TimeoutMinutes > 0 {
		timeoutMinutes = r.config.TimeoutMinutes
	}
	timeout := time.Duration(timeoutMinutes) * time.Minute
	// Report the bound that actually fires: when the caller (the scheduler)
	// hands down a shorter deadline, that is the tool's cap, and naming the
	// configuration's 10m would misstate a 500ms cap in the message.
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 && remaining < timeout {
			timeout = remaining
		}
	}

	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()

	// Derive from conn (has podman client) with timeout, but also respect
	// the caller's ctx for cancellation.
	execCtx, cancel := context.WithTimeout(conn, timeout)
	defer cancel()

	go func() {
		select {
		case <-ctx.Done():
			cancel()
		case <-execCtx.Done():
		}
	}()

	// Live output for the ruler. The throttle is local to this Run: concurrent
	// tool calls share the runner, so it must not live on the struct.
	progress := r.newProgressThrottleFor(r.msgChan, input.Command, input.ChannelID)

	output, exitCode, err := r.execCommand(execCtx, input.Command, progress)
	progress.Flush()
	if err != nil {
		// Deadline and cancellation are distinct results. A deadline is 124
		// (timeout(1)) whether it is the runner's own config timeout
		// (execCtx) or the caller's cap (ctx) — the latter is what the
		// scheduler hands down, and it must be reported *at* the cap, never
		// after the child's attach closes. A plain cancellation is only the
		// caller's (execCtx is merely derived from it), and it is the
		// ruler's keystroke: 130 / "Command cancelled". Checking the
		// caller's ctx first is what keeps a CTRL-C from being rendered as
		// a fabricated "timed out after 10m" on a 300ms-old command.
		if execCtx.Err() == context.DeadlineExceeded || ctx.Err() == context.DeadlineExceeded {
			return Output{
				Output:   fmt.Sprintf("Command timed out after %v", timeout),
				ExitCode: "124",
			}, nil
		}
		if ctx.Err() != nil {
			return Output{
				Output:   "Command cancelled",
				ExitCode: "130",
			}, ctx.Err()
		}
		return Output{}, err
	}

	return Output{
		Output:   output,
		ExitCode: fmt.Sprintf("%d", exitCode),
	}, nil
}

func (r *PodmanRunner) Restart(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	slog.Info("restarting container attachment", "containerName", r.containerName)

	r.containerStarted = false

	if r.msgChan != nil {
		resultChan := make(chan int, 1)
		r.msgChan <- ClearSchedulerMsg{RunnerName: r.containerName, ResultChan: resultChan}
		abortedCount := <-resultChan
		if abortedCount > 0 {
			slog.Info("aborted pending tool calls during restart", "count", abortedCount)
		}
	}

	slog.Info("container attachment restarted - will reconnect on next command")
	return nil
}

// isolatedConnCtx wraps a podman bindings context so bindings.GetClient
// receives a per-attach *bindings.Connection without exposing the unexported
// bindings clientKey.
type isolatedConnCtx struct {
	context.Context
	conn *bindings.Connection
}

func (c isolatedConnCtx) Value(key any) any {
	v := c.Context.Value(key)
	if _, ok := v.(*bindings.Connection); ok {
		return c.conn
	}
	return v
}

// isolateAttachConn clones the *bindings.Connection and *http.Client stored in
// ctx so upstream podman's newUpgradeRequest can mutate Client.Transport
// without racing against concurrent API calls on the shared runner connection.
func isolateAttachConn(ctx context.Context) (context.Context, func()) {
	orig, err := bindings.GetClient(ctx)
	if err != nil || orig == nil || orig.Client == nil {
		return ctx, func() {}
	}
	clientCopy := *orig.Client
	connCopy := *orig
	connCopy.Client = &clientCopy
	cleanup := func() {
		if t, ok := connCopy.Client.Transport.(*http.Transport); ok && t != orig.Client.Transport {
			t.CloseIdleConnections()
		}
	}
	return isolatedConnCtx{Context: ctx, conn: &connCopy}, cleanup
}

func (r *PodmanRunner) currentConn() context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.conn
}

func (r *PodmanRunner) Close(ctx context.Context) error {
	slog.Debug("closing podman shell runner", "noCleanup", r.noCleanup)

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.conn != nil && r.containerStarted {
		timeout := uint(1)
		slog.Debug("stopping container", "containerName", r.containerName, "timeout", timeout)
		if err := containers.Stop(r.conn, r.containerName, &containers.StopOptions{Timeout: &timeout}); err != nil {
			slog.Debug("stop returned error (may already be stopped)", "error", err)
		}

		if !r.noCleanup {
			slog.Debug("removing container", "containerName", r.containerName)
			force := true
			volumes := true
			if _, err := containers.Remove(r.conn, r.containerName, &containers.RemoveOptions{
				Force:   &force,
				Volumes: &volumes,
			}); err != nil {
				slog.Debug("remove returned error", "error", err)
			} else {
				slog.Debug("container removed successfully", "containerName", r.containerName)
			}
		} else {
			slog.Info("Container NOT removed (--no-cleanup flag set)", "containerName", r.containerName)
			slog.Info("To manually remove the container later, run:", "command", fmt.Sprintf("podman rm -f %s", r.containerName))
		}
	}

	r.containerStarted = false

	slog.Debug("podman shell runner closed successfully")
	return nil
}

func (r *PodmanRunner) RunnerType() string {
	return "podman"
}

func (r *PodmanRunner) GetOS() string {
	return "linux"
}

func (r *PodmanRunner) ContainerID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.containerStarted {
		return r.containerName
	}
	return ""
}

func (r *PodmanRunner) GetImageName() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.imageName
}

func (r *PodmanRunner) AllowFallback(allow bool) {
	r.allowFallback = allow
}

// HealthCheck verifies the sandbox container is healthy by running uname
// and checking that "Linux" appears in the output.
func (r *PodmanRunner) HealthCheck(ctx context.Context) error {
	result, err := r.Run(ctx, Input{
		Command:     "uname",
		Description: "sandbox health check",
	})
	if err != nil {
		return fmt.Errorf("sandbox health check failed: %w", err)
	}
	if result.ExitCode != "0" {
		return fmt.Errorf("sandbox health check failed: uname exited with %s", result.ExitCode)
	}
	if !strings.Contains(result.Output, "Linux") {
		return fmt.Errorf("sandbox health check failed: expected Linux in output, got: %s", result.Output)
	}
	return nil
}

// md5Hash returns the hex MD5 hash of s.
func md5Hash(s string) string {
	h := md5.Sum([]byte(s))
	return fmt.Sprintf("%x", h)
}

// overlayFileDir computes and creates the per-platform data directory for file overlays.
func overlayFileDir(absPath string) (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get user home directory: %w", err)
	}
	dir := filepath.Join(homeDir, ".local", "share", "asimi", "overlays", md5Hash(absPath))
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("failed to create overlay data directory: %w", err)
	}
	return dir, nil
}

// sanitizePath replaces non-alphanumeric characters with underscores.
func sanitizePath(p string) string {
	var b strings.Builder
	for _, r := range p {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
