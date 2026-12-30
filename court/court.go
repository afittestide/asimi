package court

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	courtmcp "github.com/afittestide/asimi/court/mcp"
	"github.com/afittestide/asimi/court/skills"
	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/internal"
	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/internal/types"
	"github.com/afittestide/asimi/internal/worktree"
	"github.com/afittestide/asimi/storage"
	"github.com/maximhq/bifrost/core/schemas"
	"gorm.io/gorm"
)

// MCPServerStatus is a wire-safe snapshot of a configured MCP server and its
// discovered tools.
type MCPServerStatus = courtmcp.ServerStatus

// MCPToolStatus is a wire-safe snapshot of a single discovered MCP tool's
// classification and registration state.
type MCPToolStatus = courtmcp.ToolStatus

// Event is a dispatched event carrying type, edict key, and payload.
type Event struct {
	Type     storage.CourtEvent
	EdictKey storage.EdictKey
	Payload  map[string]interface{}
}

// EventHandler handles dispatched events.
type EventHandler func(event Event)

// EventRegistry manages event subscriptions and dispatch.
type EventRegistry struct {
	mu          sync.RWMutex
	subscribers map[storage.CourtEvent][]EventHandler
}

// NewEventRegistry creates a new event registry.
func NewEventRegistry() *EventRegistry {
	return &EventRegistry{
		subscribers: make(map[storage.CourtEvent][]EventHandler),
	}
}

// Subscribe registers a handler for an event type.
func (r *EventRegistry) Subscribe(eventType storage.CourtEvent, handler EventHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.subscribers[eventType] = append(r.subscribers[eventType], handler)
}

// Dispatch sends an event to all registered handlers asynchronously.
func (r *EventRegistry) Dispatch(event Event) {
	r.mu.RLock()
	handlers := r.subscribers[event.Type]
	r.mu.RUnlock()

	for _, handler := range handlers {
		go handler(event)
	}
}

// DrainedEvent describes a single event recovered from the DB at startup.
type DrainedEvent struct {
	EventType storage.CourtEvent     `msgpack:"event_type"`
	EdictKey  storage.EdictKey       `msgpack:"edict_key"`
	Payload   map[string]interface{} `msgpack:"payload,omitempty"`
}

// EventsDrainedMsg notifies the TUI that crash-recovery drained events from the DB.
type EventsDrainedMsg struct {
	ChannelID string         `msgpack:"channel_id,omitempty"`
	Events    []DrainedEvent `msgpack:"events"`
}

// Court coordinates ministers and manages lifecycle.
type Court struct {
	db     *gorm.DB
	logger *slog.Logger
	config *config.CourtConfig
	runner runners.Runner

	// username is the Court's ledger-scope identity. It is resolved from the
	// OS user at construction — never from committed or user config, which a
	// repository could otherwise use to re-scope the session onto another
	// user's ledger (edict 1006). On the daemon path the socket is per-uid
	// (asimi-<uid>.sock, mode 0700), so the verified peer is necessarily this
	// same OS user.
	username string

	ministers   map[string]Minister
	ritualGuard *RitualGuard

	// ministerLabels maps a minister id to its English Title (def.Label()) for
	// export headings. Derived from the same defs the ministers were built
	// from, so it never duplicates a title literal in the export path.
	ministerLabels map[string]string

	// toolRegistry holds the central tool registry with permission classifications.
	// Ministers use it via ForPermissions() to get their tool sets.
	toolRegistry *tools.ToolRegistry

	// toolCtxRepoInfo is the shared *repo.RepoInfo backing all ToolContext
	// instances. Updated by SetRepoInfo so tools see live project root.
	toolCtxRepoInfo *repo.RepoInfo

	notify        internal.NotifyFunc
	drainedEvents []DrainedEvent // events recovered from DB at startup

	// persister, if set, is attached to interactive sessions when they
	// are created so messages flow into durable storage in near-real time.
	persister SessionPersister

	// hostChecker determines whether a command should run on the host
	// (from config run_on_host/safe_run_on_host patterns, gated on the
	// mandate's host-execution grant). A non-nil error refuses the command.
	// Owned by the Court and passed into ToolRegistrationOpts.
	hostChecker func(string) (bool, bool, error)

	// zhengming holds the Court-owned pending zhengming dispatch state,
	// replacing the per-MinisterBase map that was previously accessed
	// through the chancellor.
	zhengming *zhengmingDispatch

	// msgChan is the approval channel for ephemeral HostRunner instances
	// used by the shell tool. Set by SetRunnerMessageChannel (via Subscribe).
	// All holders (tools, ministers) access this via pointer so they see
	// the updated value without explicit propagation.
	msgChan chan<- runners.Msg

	// idAllocator, if set, allocates new edict IDs instead of local MAX(id)+1.
	// Used as the seam for external multi-user ID allocators (GitHub Issues / Mandate).
	idAllocator func() (uint, error)

	ctx    context.Context
	cancel context.CancelFunc

	// Per-channel cancel registry; CancelTab(channelID) invokes the
	// corresponding cancel func. Populated by CancellableStreamCtx.
	tabCancelsMu sync.Mutex
	tabCancels   map[string]context.CancelCauseFunc

	// sessionCfg holds the session-level config (sandbox, LLM, agents file)
	// set via ConfigureModel. Used by CheckHostCommand for RunOnHost patterns
	// and by hostTimeouts for host command/approval deadlines.
	sessionCfg *SessionConfig

	// isolatedHost, when true, runs all shell commands on the host
	// without podman sandbox or approval gates. Set from CourtConfig.
	isolatedHost bool

	// llmClient holds the current LLM provider (typically *bifrost.Bifrost)
	// so the court can serve ListAllModels requests from the TUI.
	llmClient LLMProvider

	// lingIgniteMu guards lingIgniting, the per-edict mutexes that serialize
	// ling ignition so overlapping insert_ling triggers never double-run a ling.
	lingIgniteMu sync.Mutex
	lingIgniting map[uint]*sync.Mutex

	// lingCancelMu guards lingCancels, the per-edict cancel funcs of the
	// edict's current ling ignition run. A park cancels the whole edict's
	// ling work through this, not just the ritual goroutine.
	lingCancelMu  sync.Mutex
	lingCancels   map[uint]lingCancel
	lingCancelSeq uint64

	// lingCommitMu guards lingCommitting, the per-edict mutexes that serialize
	// the commit step of an edict's concurrent lings so they never collide on
	// the shared worktree's .git/index (e923, ruler ruling R4).
	lingCommitMu   sync.Mutex
	lingCommitting map[uint]*sync.Mutex

	// edictRunnersMu guards edictRunners/edictRunnerLastUsed, the per-edict
	// shell runners (and their containers). Each edict gets its own runner so
	// two edicts run concurrently without colliding on shared runner state.
	edictRunnersMu        sync.Mutex
	edictRunners          map[uint]runners.Runner
	edictRunnerLastUsed   map[uint]time.Time
	newEdictRunner        func(edictID uint, base repo.RepoInfo) (runners.Runner, error)
	runnerFlatlineTimeout time.Duration

	// mutationRunner overrides the runner used for repo mutations (worktree
	// creation, seal-time merge/remove). Nil in production, where
	// repoMutationRunner hands out a fresh host runner; tests inject a runner
	// to observe the commands a mutation would run.
	mutationRunner runners.Runner

	// mandateMu guards mandate, clientPID and requestedConfig. The Court's
	// mandate is read while an edict's container is being built and written
	// when the Ruler answers the trust dialog or a daemon client reconnects;
	// internal/rpc dispatches every request in its own goroutine, so the two
	// genuinely overlap (edict 1036).
	mandateMu sync.RWMutex

	// requestedConfig is the session config exactly as the committed files
	// request it — the *request*, never a grant. The mandate strips it.
	requestedConfig *config.Config

	// mandate is the single session-authority concept: the requested config
	// narrowed to what the Ruler granted, plus the grant record (edict 1036).
	// It is a *reference* held here and on the runner; nil means a mandate has
	// not yet been bound and the runner falls back to its own config.
	//
	// A published mandate is IMMUTABLE: re-binding (a reconnect) replaces the
	// pointer with a new mandate rather than writing through the old one, so a
	// reader that snapshotted it never sees a half-updated grant.
	mandate *config.Mandate

	// clientPID is the PID of the client process that established this
	// session — the process that got the mandate. In daemon mode the Court
	// lives inside the daemon, so os.Getpid() would name the daemon: a
	// mandate owned by that PID would outlive the client that granted it.
	// Set by the transport (the daemon's socket peer); 0 falls back to
	// os.Getpid() for in-process courts (edict 1036).
	clientPID int

	// proposalRegistry holds registered ProposalHandlers for the general propose
	// tool (edict 661). Proposals are validated before Zhengming and applied
	// ONLY by HandleZhengmingResponse on Ruler approval.
	proposalRegistry *tools.ProposalRegistry

	// MCP bridge lifecycle state. mcpLifecycleMu serializes start/stop/reconfig
	// transitions; mcpMu guards mcpConfig, mcpActiveConfig, mcpBridge, mcpErr,
	// mcpParentCtx, mcpBootCtx, and mcpBootCancel without blocking status
	// readers on I/O.
	mcpLifecycleMu     sync.Mutex
	mcpMu              sync.RWMutex
	mcpConfig          config.MCPConfig // requested config (dialed once a mandate is bound)
	mcpActiveConfig    config.MCPConfig // currently dialed config
	mcpActiveAuthority string           // authority fingerprint the active bridge dialed under
	mcpBridge          *courtmcp.Bridge
	mcpErr             error
	mcpParentCtx       context.Context
	mcpBootCtx         context.Context
	mcpBootCancel      context.CancelFunc
	mcpBootWg          sync.WaitGroup
	mcpManagerFactory  func(ctx context.Context, cfg schemas.MCPConfig) (courtmcp.MCPClientManager, error)
}

// SetClientPID records the PID of the client process that established the
// session. The mandate is owned by this PID and dies with it (edict 1036).
//
// An already-bound mandate is REPLACED with an owner-corrected copy rather than
// mutated in place: a published mandate is immutable, so a reader that
// snapshotted it (the container builder stamping the owner label) never sees a
// half-updated struct. The grant record and the granted config are carried over
// untouched — a reconnect moves the owner, it never re-widens or narrows the
// authority the Ruler granted.
func (s *Court) SetClientPID(pid int) {
	if s == nil || pid <= 0 {
		return
	}
	s.mandateMu.Lock()
	prev := s.mandate
	s.clientPID = pid
	rebind := prev != nil && prev.OwnerPID != pid
	var next *config.Mandate
	if rebind {
		next = prev.WithOwner(pid)
		s.mandate = next
	}
	s.mandateMu.Unlock()

	if rebind {
		s.propagateMandate(next)
	}
}

// SessionOwnerPID returns the PID that owns this session's authority: the
// client process's PID when the transport supplied it (daemon mode), else this
// process's PID (in-process/loopback courts). It is the PID stamped on the
// session's sandbox containers and on the mandate (edict 1036).
func (s *Court) SessionOwnerPID() int {
	if s == nil {
		return 0
	}
	s.mandateMu.RLock()
	pid := s.clientPID
	s.mandateMu.RUnlock()
	if pid > 0 {
		return pid
	}
	return os.Getpid()
}

// NewCourt creates a new Court coordinator.
func NewCourt(db *gorm.DB, cfg *config.CourtConfig, runner runners.Runner, logger *slog.Logger) *Court {
	s := &Court{
		db:                  db,
		logger:              logger,
		config:              cfg,
		runner:              runner,
		ministers:           make(map[string]Minister),
		zhengming:           newZhengmingDispatch(),
		isolatedHost:        cfg != nil && cfg.IsolatedHost,
		edictRunners:        make(map[uint]runners.Runner),
		edictRunnerLastUsed: make(map[uint]time.Time),
		lingIgniting:        make(map[uint]*sync.Mutex),
		lingCommitting:      make(map[uint]*sync.Mutex),
		lingCancels:         make(map[uint]lingCancel),
	}
	if cfg != nil {
		s.runnerFlatlineTimeout = cfg.RunnerFlatlineTimeout
	}
	s.ensureDefaults()
	// Scope identity is resolved from the OS, never from config (edict 1006).
	s.username = config.OSUsername()

	// Ensure the legacy court infrastructure edict (edict 1) exists. The
	// reservation is being drawn down: new work should not use edict 1;
	// system-level invariants use the id-0 Court key.
	s.ensureCourtInfrastructureEdict()

	// Create all ministers — each needs its own base (channels/maps are reference types).
	// publish uses a closure so it works even before ritualGuard is assigned.
	newBase := func() *MinisterBase {
		base := NewMinisterBase(db, runner, logger, s.username, s.config.Project, &s.msgChan)
		base.publish = func(key storage.EdictKey, eventType storage.CourtEvent, payload storage.JSON) uint {
			return s.PublishEvent(key, eventType, payload)
		}
		return base
	}

	// Load minister definitions from YAML (builtin + user + project overrides)
	defs, err := LoadAllMinisters("")
	if err != nil {
		s.logger.Warn("failed to load minister definitions, using builtin defaults", "error", err)
		defs, _ = LoadMinisters()
	}

	// Construct all ministers from the YAML defs — each gets its own base.
	s.ministerLabels = make(map[string]string, len(defs))
	for _, def := range defs {
		m := NewMinister(def, newBase())
		s.ministers[m.ID()] = m
		s.ministerLabels[m.ID()] = def.Label()
	}

	// Wire up the ritual guard — it owns all ritual/event infrastructure
	s.ritualGuard = NewRitualGuard(RitualGuardOpts{
		Base:            newBase(),
		Runner:          runner,
		GetMinister:     s.GetMinister,
		OnRunnerUpgrade: s.SetRunner,
		// Each ritual startup gets a fresh cancellable ctx registered
		// under the ritual's edict channel (e.g. "e123"). Edict 1
		// (court infrastructure) uses "e1" and routes to its own
		// per-edict tab. A subsequent ritual on the same channel
		// replaces it; an explicit CancelTab from the TUI stops the
		// current one.
		StreamingCtx: func(channelID string) context.Context {
			return s.CancellableStreamCtx(channelID)
		},
		CancelRitual:     s.CancelTabCause,
		WaitForZhengming: s.WaitForZhengming,
		RequestZhengming: s.RequestZhengming,
		DeliverZhengming: s.DeliverZhengmingAnswer,
		UpdateDraftIntent: func(key storage.EdictKey, intent string) error {
			return s.UpdateDraftEdict(key.ID, intent, "", "")
		},
		FlatlineRunners: s.flatlineIdleRunners,
	})
	// These seams are set from the OUTSIDE on the guard the Court just built,
	// deliberately and permanently: two of them are the guard's OWN
	// blessed-branch lease (blessedBranchLock, blessedWaiters), which cannot be
	// handed to NewRitualGuard because the guard that owns them does not exist
	// until it returns. The rest reach Court methods and fields that only exist
	// once the Court is fully constructed. This wiring is the Court's, not the
	// guard's — do not move it into the constructor.
	s.ritualGuard.ritualRunner.isolatedHost = s.isolatedHost
	// Rituals resolve their own per-edict runner and stamp last-used on
	// completion so an idle container is never flatlined mid-ritual.
	s.ritualGuard.ritualRunner.SetRunnerResolver(s.RunnerForEdict, s.TouchEdictRunner)
	// The merge-worktree ritual lands a sealed edict's worktree. Its git
	// mutations must run on the host (never the sandbox), it must sweep
	// legacy per-ling worktrees before removing the parent, and it tears the
	// edict's runner down once the worktree is gone. Inject those Court
	// seams so the step-def never reaches back into Court internals.
	s.ritualGuard.ritualRunner.mutationRunner = s.repoMutationRunner
	s.ritualGuard.ritualRunner.sweepLingWorktrees = s.sweepLingWorktrees
	s.ritualGuard.ritualRunner.closeEdictRunner = s.CloseEdictRunner
	// The blessed-branch lease serializes rituals that mutate the repository
	// root. It lives on the guard so it is process-wide and repo-scoped.
	s.ritualGuard.ritualRunner.blessedBranchLock = s.ritualGuard.blessedBranchLock
	s.ritualGuard.ritualRunner.blessedWaiters = &s.ritualGuard.blessedWaiters

	// The ruler's seal is landed by the merge-worktree ritual, which is
	// triggered by the seal_granted{minister_id: ruler} event (see
	// builtin_rituals.yaml and the payload filter in RitualTrigger). There is
	// no imperative merge handler: the ritual is the single path.

	// Handle zhengming_answered events: merged handler for ritual delivery, edict creation, and legacy path
	s.ritualGuard.Subscribe(storage.EventZhengmingAnswered, func(e Event) {
		requestID, _ := e.Payload["request_id"].(string)
		answer, _ := e.Payload["answer"].(string)
		key := e.EdictKey

		// 1. Try to deliver to a waiting caller via the Court's dispatch
		if requestID != "" {
			zhAnswer := ZhengmingAnswer{RequestID: requestID, Answer: answer, EdictID: key.ID}
			if s.DeliverZhengmingAnswer(zhAnswer) {
				s.logger.Info("zhengming answer delivered via court dispatch",
					"request_id", requestID, "edict_id", key.ID)
				return
			}
		}

		// 1b. Post-restart fallback for persisted intent-approval gates (no live waiter)
		if requestID != "" {
			var req storage.Zhengming
			if err := s.db.First(&req, "request_id = ?", requestID).Error; err == nil && IsIntentApprovalRequest(&req) && req.EdictID > 0 {
				edictKey := storage.EdictKey{ID: req.EdictID, Username: req.Username, Project: req.Project}
				switch answer {
				case tools.AnswerApproveIntent:
					status, statusErr := s.GetSealService().GetEdictStatus(edictKey)
					if statusErr == nil && status != storage.EdictCancelled && status != storage.EdictSealed {
						if err := s.GrantIntentSeal(req.EdictID, "ruler", nil); err != nil {
							s.logger.Warn("failed to grant ruler intent seal from persisted zhengming",
								"edict_id", req.EdictID, "request_id", requestID, "error", err)
						}
					}
					return
				case tools.AnswerCancelEdict:
					if err := s.CancelEdict(req.EdictID); err != nil {
						s.logger.Warn("failed to cancel edict from persisted intent-approval zhengming",
							"edict_id", req.EdictID, "request_id", requestID, "error", err)
					} else {
						s.ritualGuard.PublishEvent(edictKey, storage.EventEdictCancelled, storage.JSON{})
					}
					return
				case tools.AnswerChat:
					s.logger.Info("persisted intent-approval zhengming dismissed",
						"edict_id", req.EdictID, "request_id", requestID)
					return
				default:
					s.logger.Info("persisted intent-approval zhengming received revision feedback without live waiter",
						"edict_id", req.EdictID, "request_id", requestID, "feedback", answer)
					return
				}
			}
		}

		// 1c. Abort-recovery gate with no live waiter (the boot prompt's
		// goroutine is gone after a restart, or a prompt raised in-session was
		// abandoned). Its answer applies the Ruler's decision to the execution
		// and goes nowhere else — never the Secretary's resume work order.
		if requestID != "" {
			var req storage.Zhengming
			if err := s.db.First(&req, "request_id = ?", requestID).Error; err == nil {
				if execID := promptExecID(&req); execID != "" {
					var exec RitualExecution
					if err := s.db.First(&exec, "id = ?", execID).Error; err == nil {
						s.ritualGuard.applyAbortRecoveryAnswer(&exec, answer)
						return
					}
				}
			}
		}

		// 2. Handle "Approve edict" for suggestion-based edict creation or replacement
		if answer == tools.AnswerApproveEdict {
			var req storage.Zhengming
			if err := s.db.First(&req, "request_id = ?", requestID).Error; err == nil {
				if len(req.Questions) > 0 {
					suggestion := req.Questions[0].Text
					summary := req.Questions[0].Summary
					// Strip the metadata annotations the tools add so the
					// stored intent carries the suggestion, not the envelope.
					issueRef := stripIssueRef(&suggestion)
					if idx := strings.Index(suggestion, "\n\nEvidence:"); idx != -1 {
						suggestion = suggestion[:idx]
					}
					if req.EdictID > 0 {
						// Replace an existing edict's intent. Only a request
						// raised by replace_edict (an edict suggestion with a
						// target) may replace — the handler branches on the
						// request kind, never on EdictID > 0 alone, which
						// conflates "has a target" with "means to replace"
						// (ask_ruler gates carry targets too).
						key := storage.EdictKey{ID: req.EdictID, Username: req.Username, Project: req.Project}
						if !isEdictReplacementRequest(&req) {
							s.reportRefusedApproval(&req, key, "not a replacement request", nil)
						} else if status, statusErr := s.GetSealService().GetEdictStatus(key); statusErr != nil {
							// Approval-time eligibility guard (defense in depth, Defect 5):
							// a prompt can slip past the call-time guard (an older pending
							// prompt, a direct DB row) and must not write to a dead target.
							s.reportRefusedApproval(&req, key, "unknown", statusErr)
						} else if status == storage.EdictCancelled || status == storage.EdictSealed {
							s.reportRefusedApproval(&req, key, string(status), nil)
						} else if err := s.setIntentFor(key, suggestion, "", issueRef); err != nil {
							// A failed write is also visible, never silent.
							s.reportFailedApproval(&req, key, err)
						} else {
							s.logger.Info("replaced edict intent from approved suggestion",
								"edict_id", req.EdictID, "request_id", requestID)
						}
					} else {
						// Create new edict from the suggestion
						edict, err := s.CreateEdict(issueRef, suggestion, req.SessionID)
						if err != nil {
							s.logger.Warn("failed to create edict from zhengming approval", "error", err)
						} else if summary != "" {
							if saveErr := s.db.Model(edict).Update("summary", summary).Error; saveErr != nil {
								s.logger.Warn("failed to save edict summary", "edict_id", edict.ID, "error", saveErr)
							}
						}
					}
				}
			}
			return
		}

		// 2b. Handle rejection — user dismissed the suggestion
		if answer == tools.AnswerReject || answer == tools.AnswerChat {
			s.logger.Info("zhengming suggestion rejected", "request_id", requestID)
			return
		}

		// 3. Handle system ritual path (e.g., wakeup) — no edict, user chose a path forward.
		// Guard: a free-text ("Chat") answer to an edict-suggestion request
		// must NOT spawn an edict. Only an explicit "Approve edict" (handled
		// in case 2 above) creates one. Without this guard the Ruler's typed
		// reply to a suggestion zhengming falls through here and creates a
		// spurious edict (incident 75f262766657b094, edicts 892/893).
		if key.ID == 0 && answer != "" {
			var req storage.Zhengming
			sessionID := ""
			known := s.db.First(&req, "request_id = ?", requestID).Error == nil
			if known {
				sessionID = req.SessionID
			}
			if known && (isEdictSuggestionRequest(&req) || isProposalRequest(&req)) {
				s.logger.Info("ignoring non-approval answer to edict suggestion or proposal", "request_id", requestID, "answer", answer)
				return
			}
			if edict, err := s.CreateEdict("", answer, sessionID); err != nil {
				s.logger.Warn("failed to create edict from zhengming answer", "error", err)
			} else {
				s.logger.Info("created edict from zhengming answer", "edict_id", edict.ID, "answer", answer)
			}
			return
		}

		// 4. Forward to chancellor as fallback for legacy path
		s.logger.Info("Default forwarding zhengming answer to secretary")
		work := fmt.Sprintf("Resume edict %d with clarification: %s", key.ID, answer)
		if ch := s.GetMinister("secretary"); ch != nil {
			if rs, ok := ch.(interface {
				ResumeEdict(context.Context, storage.EdictKey, string)
			}); ok {
				go rs.ResumeEdict(s.ctx, key, work)
			}
		}
	})

	// Build and populate the tool registry with permission classifications.
	s.toolRegistry = s.buildToolRegistry()

	return s
}

// buildToolRegistry creates a ToolRegistry, registers all builtin tools with
// permission classifications, and returns it. Called once during NewCourt
// after all ministers are constructed.
func (s *Court) buildToolRegistry() *tools.ToolRegistry {
	registry := tools.NewToolRegistry()

	// Determine DBPath for asimisql
	dbPath := storage.DBPath(s.db)

	// Shared ToolContext — RepoInfo is a pointer so all tools see live state
	// (project root is set later via SetRepoInfo).
	repoInfo := &repo.RepoInfo{}
	ctx := tools.ToolContext{
		RepoInfo:    repoInfo,
		Username:    s.username,
		Project:     s.config.Project,
		DB:          s.db,
		OutputLimit: s.config.OutputLimit,
	}

	// The Court owns the runtime-dispatch interfaces directly — no type
	// assertion from the chancellor's MinisterBase. The Court has access
	// to the notification function, minister map, ritual runner, and the
	// zhengming dispatch state.
	hostChecker := s.CheckHostCommand
	s.hostChecker = hostChecker

	// RitualLauncher is only meaningful when a ritual runner exists.
	var ritualLauncher tools.RitualLauncher
	if s.GetRitualRunner() != nil {
		ritualLauncher = s
	}

	// NotifyFn — lazy getter for the current notify, used by the edict tools
	notifyFn := func() func(any) { return s.notify }

	// Collect registered minister IDs so tool descriptions can list them dynamically.
	ministerIDs := make([]string, 0, len(s.ministers))
	for id := range s.ministers {
		ministerIDs = append(ministerIDs, id)
	}

	// Initialize the Court's general proposal registry and register the
	// built-in MCP tool classification handler (edict 661).
	if s.proposalRegistry == nil {
		s.proposalRegistry = tools.NewProposalRegistry()
	}
	_ = s.proposalRegistry.Register(&courtmcp.ClassificationProposalHandler{
		BridgeGetter: s.currentMCPBridge,
	})

	opts := tools.ToolRegistrationOpts{
		Ctx:                ctx,
		DBPath:             dbPath,
		Runner:             s.runner,
		HostChecker:        hostChecker,
		MsgChan:            &s.msgChan,
		Timeouts:           s.hostTimeouts,
		ZhengmingRequester: s,
		WaitForZhengming:   s.WaitForZhengming,
		NotifyFn:           notifyFn,
		MinisterConsultant: s,
		RitualLauncher:     ritualLauncher,
		LingIgniter:        s,
		MinisterIDs:        ministerIDs,
		// The Court implements tools.ZhengmingDisposer so a minister can close
		// a superseded prompt without direct SQL (e1010).
		ZhengmingDisposer: s,
		DraftCreator:      s,
		DraftUpdater:      s,
		ProposalRegistry:  s.proposalRegistry,
	}

	tools.RegisterBuiltinTools(registry, opts)

	// Propagate registry to all ministers so they can use ForPermissions
	for _, m := range s.ministers {
		if base, ok := m.(interface{ SetToolRegistry(*tools.ToolRegistry) }); ok {
			base.SetToolRegistry(registry)
		}
	}

	// Store repoInfo pointer so SetRepoInfo can update it later.
	s.toolCtxRepoInfo = repoInfo

	return registry
}

// updateProjectRootTools re-registers file and shell tools with the new project root.
// Called when SetRepoInfo receives a non-empty ProjectRoot after initial construction.
func (s *Court) updateProjectRootTools(projectRoot string) {
	if s == nil || s.toolRegistry == nil || projectRoot == "" {
		return
	}

	// Earth/Read — file exploration tools
	s.toolRegistry.Update(tools.NewReadFileTool(projectRoot))
	s.toolRegistry.Update(tools.ReadFileTool{ProjectRoot: projectRoot})
	s.toolRegistry.Update(tools.GlobTool{ProjectRoot: projectRoot})
	s.toolRegistry.Update(tools.GrepTool{ProjectRoot: projectRoot})

	// Earth/Write — file modification tools
	s.toolRegistry.Update(tools.WriteFileTool{ProjectRoot: projectRoot})
	s.toolRegistry.Update(tools.ReplaceTextTool{ProjectRoot: projectRoot})

	// Earth/Execute — shell command execution (needs runner)
	if s.runner != nil {
		s.toolRegistry.Update(tools.NewRunShellCommand(s.hostChecker, s.runner, &s.msgChan, projectRoot, s.hostTimeouts))
	}

	s.logger.Debug("updated project-root-dependent tools", "projectRoot", projectRoot)
}

// GetToolRegistry returns the central tool registry.
func (s *Court) GetToolRegistry() *tools.ToolRegistry {
	if s == nil {
		return nil
	}
	return s.toolRegistry
}

// SetSessionPersister wires a persister into the court. Sessions
// created afterwards (and any currently held by interactive ministers)
// receive it. Sessions it never reaches stay ephemeral; a persisted
// session with an empty TabType (a ling transcript) is durable without
// ever listing as a minister tab. Idempotent — safe to call again.
func (s *Court) SetSessionPersister(p SessionPersister) {
	if s == nil {
		return
	}
	s.persister = p
	for _, minister := range s.Ministers() {
		if setter, ok := minister.(interface{ SetSessionPersister(SessionPersister) }); ok {
			setter.SetSessionPersister(p)
		}
	}
}

// SetNotify sets the notification callback for all ministers.
func (s *Court) SetNotify(notify internal.NotifyFunc) {
	if s == nil {
		return
	}
	s.notify = notify
	if s.ritualGuard != nil {
		s.ritualGuard.SetNotify(notify)
	}
	for _, minister := range s.Ministers() {
		if base, ok := minister.(interface{ SetNotify(internal.NotifyFunc) }); ok {
			base.SetNotify(notify)
		}
	}

	// Send deferred drain notification if events were recovered at startup.
	// Use goroutine because notify may call program.Send before program.Run.
	if len(s.drainedEvents) > 0 {
		events := s.drainedEvents
		go func() { notify(EventsDrainedMsg{Events: events}) }()
	}

	// A request raised while the UI was disconnected sits pending in the DB,
	// invisible to the Ruler. On reconnect, triage first — e1037's
	// triagePendingZhengming retires the rows whose reason to exist has
	// ended — then deliver a dialog only for the survivors that still block
	// ascent. Replaying every pending row would stack one dialog per row
	// (e1043).
	if notify != nil {
		go func() {
			survivors, counts, ok := s.triagePendingZhengming()
			if !ok {
				return
			}
			s.deliverPendingZhengming(notify, survivors, counts)
		}()
	}
}

// Start initializes the Court lifecycle.
func (s *Court) Start(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.ensureDefaults()
	if ctx == nil {
		ctx = context.Background()
	}
	s.ctx, s.cancel = context.WithCancel(ctx)

	// Reap sandbox containers left by dead processes before this process
	// starts handing out runners. Runs off the startup path so a slow or
	// unavailable podman daemon cannot delay the Court. The runner is
	// captured here, synchronously, because SetRunner may replace it while
	// the sweep runs (edict 1166).
	go s.reconcileSandboxOrphans(s.ctx, s.runner)

	// Load rituals
	if err := s.ritualGuard.LoadRituals(); err != nil {
		s.logger.Warn("failed to load rituals", "error", err)
	}

	for _, minister := range s.Ministers() {
		go minister.Run(s.ctx)
	}

	// Wire minister lookup into all MinisterBase instances so ConsultMinister works
	for _, minister := range s.Ministers() {
		if base, ok := minister.(interface{ SetMinisterLookup(func(string) Minister) }); ok {
			base.SetMinisterLookup(s.GetMinister)
		}
	}

	// Inject ritual summaries hook into the secretary so its Scratchpad
	// includes available rituals.
	if ch := s.GetMinister("secretary"); ch != nil {
		if base, ok := ch.(interface{ SetRitualSummaries(func() string) }); ok {
			base.SetRitualSummaries(func() string {
				if s.GetRitualRegistry() == nil {
					return "None loaded\n"
				}
				return s.GetRitualRegistry().Summaries()
			})
		}
	}

	// Discover and inject skills into all ministers.
	s.injectSkills()

	// Enforce the startup invariant before the guard's recovery scanner runs:
	// no execution may remain `running` unless a live process owns it. A daemon
	// that died mid-ritual leaves orphans that would otherwise block
	// re-enactment and mint phantom abort prompts. This is best-effort and
	// never fatal — a reconcile failure must not prevent the Court from
	// starting.
	s.ritualGuard.reconcileOrphanedRituals()

	if s.ritualGuard != nil {
		go s.ritualGuard.Run(s.ctx)
	}

	// Boot external MCP servers asynchronously so startup never blocks on
	// stdio server initialization or pending Zhengming responses.
	s.startMCPBridgeAsync(s.ctx)

	s.logger.Info("court started",
		"ministers", s.ministerIDs(),
		"rituals", s.ritualGuard.RitualRegistry().List())

	return nil
}

// SetRepoInfo sets the repo info on the court and all ministers.
// This must be called before Start() to ensure rituals load from the
// correct project root. ConfigureModel will also set repoInfo, but
// that happens after Start() in the normal flow.
func (s *Court) SetRepoInfo(repoInfo repo.RepoInfo) {
	if s == nil {
		return
	}
	for _, minister := range s.Ministers() {
		if base, ok := minister.(interface{ SetRepoInfo(repo.RepoInfo) }); ok {
			base.SetRepoInfo(repoInfo)
		}
	}
	if s.ritualGuard != nil {
		s.ritualGuard.repoInfo = repoInfo
	}
	s.rerootToolsAndRunner(repoInfo)
}

// rerootToolsAndRunner re-points everything that resolves against the Court's
// working root at repoInfo: the shared ToolContext RepoInfo, the Court-wide
// shell runner, and the registered project-root-dependent tools.
//
// It exists as one helper because there are two authorities that hand the
// Court a new root — SetRepoInfo (daemon first handshake, single-process) and
// ConfigureModel (every subsequent handshake, i.e. every `:switch`). Copying
// this sequence into both is how the two drifted apart in the first place
// (edict 1051): after `:switch` the registry kept the first handshake's root.
func (s *Court) rerootToolsAndRunner(repoInfo repo.RepoInfo) {
	if s == nil {
		return
	}
	// Update the shared ToolContext RepoInfo so all tools see the new root
	if s.toolCtxRepoInfo != nil {
		*s.toolCtxRepoInfo = repoInfo
	}
	// Re-target the shell runner so commands execute in the effective root
	// (the edict's worktree when one is set) rather than always the main tree.
	if setter, ok := s.runner.(runners.RepoInfoSetter); ok {
		setter.SetRepoInfo(repoInfo)
	}
	// Update project-root-dependent tools when the effective root is available.
	// This is also what stops the "project root not set" error being reachable
	// after a successful SetContext: the registered fallback root becomes
	// EffectiveRoot(), never the empty construction-time value.
	if root := repoInfo.EffectiveRoot(); root != "" {
		s.updateProjectRootTools(root)
	}
	// Live interactive sessions must follow the re-root too: a session cached
	// before a `:switch` would otherwise keep dispatching file tools against
	// the previous tree. Ritual-step and ling sessions ("e<N>") keep their own
	// binding — their tree is deliberately narrower than the Court's.
	for _, m := range s.ministers {
		if gs, ok := m.(interface{ GetSessions() map[string]*Session }); ok {
			for _, sess := range gs.GetSessions() {
				if sess != nil && !isRitualChannelID(sess.ChannelID()) {
					sess.bindToTree(repoInfo)
				}
			}
		}
	}
}

// injectSkills discovers skills and injects them into all ministers.
func (s *Court) injectSkills() {
	// Use repoInfo from the first minister — all share the same project root.
	projectRoot := ""
	for _, m := range s.Ministers() {
		if m.RepoInfo().ProjectRoot != "" {
			projectRoot = m.RepoInfo().ProjectRoot
			break
		}
	}
	if projectRoot == "" {
		return
	}

	skillsMap := skills.Discover(projectRoot)
	if skillsMap == nil {
		return
	}

	for _, m := range s.Ministers() {
		if base, ok := m.(interface {
			SetSkills(func(ministerID string) string)
		}); ok {
			minID := m.ID()
			base.SetSkills(func(ministerID string) string {
				// Always use the actual minister ID from the closure
				mid := minID
				if ministerID != "" {
					mid = ministerID
				}
				matchingSkills := skills.ForMinister(skillsMap, mid)
				return skills.FormatIndex(matchingSkills)
			})
		}
	}
}

// Stop gracefully shuts down the Court.
func (s *Court) Stop() error {
	if s == nil {
		return nil
	}
	if s.cancel != nil {
		s.cancel()
	}
	if err := s.stopMCPBridge(true); err != nil {
		s.logger.Warn("MCP bridge stop failed", "error", err)
	}
	// Close the runner — stops and removes any sandbox containers
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if s.runner != nil {
		if err := s.runner.Close(ctx); err != nil {
			s.logger.Warn("runner close failed", "error", err)
		}
	}
	// Close every per-edict runner so no edict container is leaked on shutdown.
	s.edictRunnersMu.Lock()
	edictIDs := make([]uint, 0, len(s.edictRunners))
	for id := range s.edictRunners {
		edictIDs = append(edictIDs, id)
	}
	s.edictRunnersMu.Unlock()
	for _, id := range edictIDs {
		s.CloseEdictRunner(ctx, id)
	}
	s.logger.Info("court stopped")
	return nil
}

// GetMinister returns a minister by ID.
func (s *Court) GetMinister(id string) Minister {
	if s == nil || id == "" {
		return nil
	}
	for _, minister := range s.Ministers() {
		if minister.ID() == id {
			return minister
		}
	}
	return nil
}

// hostTimeouts resolves the host command/approval deadlines from the
// session config, falling back to runner defaults when unset.
func (s *Court) hostTimeouts() runners.HostTimeouts {
	if s == nil || s.sessionCfg == nil {
		return runners.HostTimeouts{}
	}
	return runners.ResolveHostTimeouts(
		s.sessionCfg.RunShellCommand.TimeoutMinutes,
		s.sessionCfg.Sandbox.ApprovalTimeout,
	)
}

// ConfigureModel sets the LLM client for all ministers.
// This should be called once the LLM client is initialized.
func (s *Court) ConfigureModel(client LLMProvider, config *SessionConfig, repoInfo repo.RepoInfo) {
	if s == nil {
		return
	}
	s.llmClient = client
	// Stamp the authoritative repoInfo onto the session config before anyone
	// can create a session from it. Interactive sessions are built from
	// s.sessionCfg, so a zero RepoInfo here means every interactive Minister
	// dispatches its file tools with no binding at all and they silently fall
	// back to a registered root (edict 1051). ConfigureModel is the one funnel
	// both interactive construction sites go through, so the value it was
	// handed wins — never a re-derivation.
	if config != nil && repoInfo.ProjectRoot != "" {
		cloned := *config
		cloned.RepoInfo = repoInfo
		config = &cloned
	}
	s.sessionCfg = config
	if config != nil {
		// Re-broadcast the resolved provider/model to live sessions so they
		// record an ATIF model_change when the switch actually happens (the
		// recorder lives on the session, not the court), and propagate the
		// reasoning-effort level as a thinking_level_change.
		s.propagateModelToSessions(config)
	}
	// Record the requested config so the trust dialog can enumerate the
	// concrete seams the committed files request. This is a request only; the
	// Ruler's grant (ApplyMandate) strips it into the mandate. The SessionConfig
	// carries the sandbox section, which is where every grantable seam lives.
	s.recordRequestedConfigFromSession(config)

	// Bind the most-restrictive mandate first. A mandate is only ever widened
	// by an explicit Ruler grant (ApplyMandate) — never by a repository file —
	// so between this point and the trust dialog's answer the session holds no
	// additional host authority. Guarded on nil: a later ConfigureModel (model
	// switch) must not clobber a mandate the Ruler already granted.
	if s.Mandate() == nil {
		s.ApplyRestrictiveMandate()
	}
	// Re-root the tools and the Court runner here as well as in SetRepoInfo:
	// on the daemon path SetRepoInfo runs only for the first handshake, so
	// every later `:switch` lands in this function alone and the registry
	// would otherwise keep the first handshake's root forever. A caller that
	// passes no repoInfo leaves the existing root alone rather than erasing it.
	if repoInfo.ProjectRoot != "" {
		s.rerootToolsAndRunner(repoInfo)
	}
	for _, minister := range s.Ministers() {
		if base, ok := minister.(interface {
			SetMinisterConfig(LLMProvider, *SessionConfig, repo.RepoInfo)
		}); ok {
			base.SetMinisterConfig(client, config, repoInfo)
		}
	}
	// Propagate sandbox config, project slug, and repoInfo to the
	// RitualRunner so it never needs to reload config from disk.
	// repoInfo is especially important because the runner is created
	// with an empty ProjectRoot at daemon
	// startup and only receives the real root via SetContext/ConfigureModel.
	if s.ritualGuard != nil && s.ritualGuard.RitualRunner() != nil {
		sandboxCfg := &config.Sandbox
		projectSlug := ""
		if s.config != nil {
			projectSlug = s.config.Project
		}
		s.ritualGuard.RitualRunner().SetConfig(sandboxCfg, projectSlug, repoInfo, s.config)
		if config != nil {
			s.ritualGuard.RitualRunner().SetAtifAgentName(config.AtifAgentName)
		}
	}

	// Wire the per-edict runner factory. Each edict gets its own runner so
	// concurrent edicts never share the container or the mutable repoInfo that
	// routes commands into the edict's worktree.
	if config != nil && repoInfo.ProjectRoot != "" {
		s.newEdictRunner = func(edictID uint, base repo.RepoInfo) (runners.Runner, error) {
			if base.ProjectRoot == "" {
				base = repoInfo
			}
			if s.isolatedHost {
				host := runners.NewHostRunner(0, base.ProjectRoot)
				host.SetTimeouts(s.hostTimeouts())
				return host, nil
			}
			r := runners.NewPodmanRunner(s.effectiveSandboxConfig(), base, fmt.Sprintf("e%d", edictID), nil)
			r.SetMessageChannel(s.msgChan)
			r.SetMandate(s.Mandate())
			return r, nil
		}
	}
	// Update repoInfo on the RitualGuard (not covered by the Ministers
	// loop since RitualGuard is stored separately) and reload rituals
	// when the project root becomes available for the first time.
	// Start() skips loading if repoInfo.ProjectRoot was empty, so we
	// retry here once SetContext/ConfigureModel has the real root.
	// We only reload when the registry is still empty (i.e., no one
	// has manually registered rituals since Start).
	if s.ritualGuard != nil && repoInfo.ProjectRoot != "" {
		wasEmpty := s.ritualGuard.repoInfo.ProjectRoot == ""
		s.ritualGuard.repoInfo = repoInfo
		if wasEmpty && len(s.ritualGuard.RitualRegistry().List()) == 0 {
			if err := s.ritualGuard.LoadRituals(); err != nil {
				s.logger.Warn("failed to load rituals after ConfigureModel", "error", err)
			}
		}
	}

	// Inject skills when project root becomes available the first time
	s.injectSkills()

	// Once the LLM client is ready, retry any MCP tool classifications that
	// were discovered before ConfigureModel ran.
	if client != nil {
		s.retryPendingMCPClassifications()
	}

	s.logger.Info("court model configured", "ministers", s.ministerIDs())
}

// propagateModelToSessions broadcasts the resolved provider/model and
// reasoning-effort level to every live minister session so the attached
// ATIF recorder can emit model_change / thinking_level_change events.
func (s *Court) propagateModelToSessions(config *SessionConfig) {
	for _, minister := range s.Ministers() {
		gs, ok := minister.(interface{ GetSessions() map[string]*Session })
		if !ok {
			continue
		}
		for _, sess := range gs.GetSessions() {
			if sess == nil {
				continue
			}
			sess.UpdateModel(config.LLM.Provider, config.LLM.Model)
			sess.UpdateReasoningEffort(config.LLM.ReasoningEffort)
		}
	}
}

// SetContext reconfigures the Court with the given credentials and
// project context. In single-process mode this initialises Bifrost
// inline using the APIKeys from the params. It is idempotent — each
// call re-initialises the LLM client.
func (s *Court) SetContext(ctx context.Context, params types.SetContextParams) error {
	if s == nil {
		return fmt.Errorf("court not initialised")
	}

	// Load project config from ProjectRoot.
	projectRoot := params.ProjectRoot
	if projectRoot == "" {
		projectRoot = "."
	}
	// Validate that the path exists and is a directory before loading config.
	if info, err := os.Stat(projectRoot); err != nil {
		return fmt.Errorf("invalid project_root %q: %w", projectRoot, err)
	} else if !info.IsDir() {
		return fmt.Errorf("invalid project_root %q: not a directory", projectRoot)
	}

	projectCfg, err := config.LoadProjectConfig(projectRoot, false)
	if err != nil {
		return fmt.Errorf("load project config: %w", err)
	}

	// Apply per-run CLI/model overrides handed through the handshake.
	// These take precedence over config-file values (and env vars, which
	// have already been folded into the config by LoadProjectConfig).
	if params.Model != "" {
		projectCfg.LLM.Model = params.Model
	}
	if params.Provider != "" {
		projectCfg.LLM.Provider = params.Provider
	}
	if params.ReasoningEffort != "" {
		if err := config.ValidateReasoningEffort(params.ReasoningEffort); err != nil {
			return err
		}
		projectCfg.LLM.ReasoningEffort = params.ReasoningEffort
	}

	// When params.Project is empty (e.g., during init before config
	// exists), derive the slug from the git remote so the sandbox image
	// name is always correctly derived. This mirrors what loopback.go
	// does — it passes repoInfo.Slug from repo.GetRepoInfo().
	slug := params.Project
	if slug == "" && params.ProjectRoot != "" {
		slug = repo.GetRepoInfoForRoot(params.ProjectRoot).Slug
	}

	// HasVCS is the single authoritative gitless-ground flag and SetContextParams
	// does not carry it over the wire — re-derive it here so the RepoInfo pushed
	// into the RitualRunner via ConfigureModel never treats a real git repository
	// as gitless ground (which would skip staging/commit steps and lie in
	// earth expressions).
	var hasVCS bool
	if params.ProjectRoot != "" {
		hasVCS = repo.GetRepoInfoForRoot(params.ProjectRoot).HasVCS
	}

	repoInfo := repo.RepoInfo{
		ProjectRoot:  params.ProjectRoot,
		WorktreePath: params.WorktreePath,
		Branch:       params.Branch,
		HasVCS:       hasVCS,
		Slug:         slug,
	}

	// Init Bifrost with the APIKeys provided by the client.
	bifrostClient, err := InitBifrost(
		ctx,
		projectCfg.LLM.RequestTimeoutSeconds,
		projectCfg.LLM.StreamIdleTimeoutSeconds,
		projectCfg.LLM.MaxRetries,
		projectCfg.LLM.BaseURL,
		params.APIKeys,
		params.CodexAccountID,
		projectCfg.LLM.AllowPrivateNetwork,
	)
	if err != nil {
		return fmt.Errorf("init bifrost: %w", err)
	}

	sessionCfg := &SessionConfig{
		LLM:             projectCfg.LLM,
		Sandbox:         projectCfg.Sandbox,
		RunShellCommand: projectCfg.RunShellCommand,
		AgentsFile:      projectCfg.Session.AgentsFile,
		WorkingDir:      params.ProjectRoot,
		AtifAgentName:   params.AtifAgentName,
		// Interactive Ministers build their sessions from this config, so the
		// authoritative RepoInfo must ride on it. Without it an interactive
		// session dispatches its file tools unbound and they fall back to the
		// registry root — a tree the Court may no longer be in (edict 1051).
		RepoInfo: repoInfo,
	}

	s.ConfigureModel(bifrostClient, sessionCfg, repoInfo)
	return nil
}

// ListModels delegates to the configured LLM provider (bifrost) to list
// models for a specific provider. Returns an error if the LLM client has
// not been initialized yet.
func (s *Court) ListModels(provider string) (*schemas.BifrostListModelsResponse, error) {
	if s.llmClient == nil {
		return nil, fmt.Errorf("LLM client not initialized — use :login to configure a provider")
	}
	ctx := schemas.NewBifrostContext(s.ctx, schemas.NoDeadline)
	bifrostProvider := schemas.ModelProvider(asimiProviderToBifrostCourt(provider))
	resp, bifrostErr := s.llmClient.ListModelsRequest(ctx, &schemas.BifrostListModelsRequest{
		Provider: bifrostProvider,
	})
	if bifrostErr != nil {
		return nil, bifrostErrorToGoError(bifrostErr)
	}
	// Bifrost prefixes every listed model ID with the queried provider key
	// ("openai/deepseek-v4.1-flash"), while chat requests send Model verbatim.
	// Strip exactly that prefix here so a model chosen from the list is stored
	// in the form the provider accepts. A model whose own name starts with a
	// provider key (OpenRouter-style "openai/gpt-4o" listed as
	// "openai/openai/gpt-4o") keeps exactly one segment. Copy rather than
	// mutate: the response may be shared, and re-stripping a cached
	// double-prefixed ID would eat a second segment.
	prefix := string(bifrostProvider) + "/"
	models := make([]schemas.Model, len(resp.Data))
	for i, m := range resp.Data {
		m.ID = strings.TrimPrefix(m.ID, prefix)
		models[i] = m
	}
	resp.Data = models
	return resp, nil
}

// asimiProviderToBifrostCourt maps an asimi provider key to bifrost's provider string.
func asimiProviderToBifrostCourt(asimiProvider string) string {
	switch asimiProvider {
	case "googleai":
		return "gemini"
	default:
		return asimiProvider
	}
}

// ApproximateContextSize resolves an approximate context window for a
// provider:model from the regex registry, returning 0 when unknown. Exposed
// to the TUI (over RPC) so metadata-poor providers can show an estimated
// context size instead of duplicating the registry in package main.
func (s *Court) ApproximateContextSize(provider, model string) int {
	return ApproximateContextSize(provider, model)
}

// Ministers returns the active ministers.
func (s *Court) Ministers() []Minister {
	if s == nil || s.ministers == nil {
		return nil
	}

	active := make([]Minister, 0, len(s.ministers))
	for _, minister := range s.ministers {
		if minister != nil {
			active = append(active, minister)
		}
	}
	return active
}

// Config returns a copy of the Court's resolved configuration.
func (s *Court) Config() config.CourtConfig {
	if s == nil || s.config == nil {
		return config.CourtConfig{}
	}
	return *s.config
}

// EdictKey returns the current context as an EdictKey with the given edict ID.
func (s *Court) EdictKey(edictID uint) storage.EdictKey {
	return storage.EdictKey{ID: edictID, Username: s.username, Project: s.config.Project}
}

// CourtEdictKey returns the Court/system edict key (id 0), used for
// system-level events like startup. It is not edict 1.
func (s *Court) CourtEdictKey() storage.EdictKey {
	return storage.EdictKey{ID: 0, Username: s.username, Project: s.config.Project}
}

// SetEdictIDAllocator installs a custom edict ID allocator (e.g. GitHub Issues
// or Mandate server). Passing nil restores the default local MAX(id)+1 allocator.
func (s *Court) SetEdictIDAllocator(fn func() (uint, error)) {
	s.idAllocator = fn
}

// nextEdictID returns the next available edict ID, delegating to idAllocator
// when configured or falling back to local MAX(id)+1.
func (s *Court) nextEdictID() (uint, error) {
	if s.idAllocator != nil {
		return s.idAllocator()
	}
	var maxID uint
	s.db.Model(&storage.Edict{}).Select("COALESCE(MAX(id), 0)").Scan(&maxID)
	return maxID + 1, nil
}

// CreateDraftEdict creates a new draft edict (no ruler intent seal, so
// GetEdictStatus derives EdictDraft) and publishes storage.EventEdictDrafted.
// intent may be empty for title-first drafts; the drafting ritual authors or
// reviews it through the Chancellor before presenting it to the Ruler.
func (s *Court) CreateDraftEdict(summary, issueRef, intent, sessionID string) (*storage.Edict, error) {
	id, err := s.nextEdictID()
	if err != nil {
		return nil, fmt.Errorf("allocate edict id: %w", err)
	}
	edict := storage.Edict{
		ID:        id,
		Username:  s.username,
		Project:   s.config.Project,
		Summary:   summary,
		IssueRef:  issueRef,
		Intent:    intent,
		SessionID: sessionID,
	}
	if err := s.db.Create(&edict).Error; err != nil {
		return nil, fmt.Errorf("failed to create draft edict: %w", err)
	}
	s.PublishEvent(edict.Key(), storage.EventEdictDrafted, storage.JSON{
		"id":      edict.ID,
		"summary": summary,
		"intent":  intent,
	})
	return &edict, nil
}

// CreateEdict creates a new active edict record in the database and publishes storage.EventEdictCreated.
// sessionID links the edict to the chat session that suggested it (empty for direct ruler-created edicts).
//
// The summary is NOT a parameter: the one caller that has one (approved
// new_edict/replace_edict) writes it with a follow-up Update, so adding the parameter
// would mean threading it through the RPC CreateEdict contract and every test
// fixture for a single write. That remains the shape until a second caller
// needs it.
func (s *Court) CreateEdict(issueRef, intent, sessionID string) (*storage.Edict, error) {
	edict, err := s.createEdict(issueRef, intent, sessionID)
	if err != nil {
		return nil, err
	}
	s.PublishEvent(edict.Key(), storage.EventEdictCreated, storage.JSON{
		"intent": intent,
		"id":     edict.ID,
	})
	return edict, nil
}

// CreateEdictSilent creates an edict without publishing EventEdictCreated.
// Use this when the caller already knows which ritual to run and will
// dispatch it directly, so routing through the chancellor LLM would be
// redundant and would double-start the ritual.
func (s *Court) CreateEdictSilent(issueRef, intent, sessionID string) (*storage.Edict, error) {
	return s.createEdict(issueRef, intent, sessionID)
}

func (s *Court) createEdict(issueRef, intent, sessionID string) (*storage.Edict, error) {
	id, err := s.nextEdictID()
	if err != nil {
		return nil, fmt.Errorf("allocate edict id: %w", err)
	}
	edict := storage.Edict{
		ID:        id,
		Username:  s.username,
		Project:   s.config.Project,
		IssueRef:  issueRef,
		Intent:    intent,
		SessionID: sessionID,
	}
	if err := s.db.Create(&edict).Error; err != nil {
		return nil, fmt.Errorf("failed to create edict: %w", err)
	}
	if sealer := s.GetSealService(); sealer != nil {
		if err := sealer.GrantSeal(edict.Key(), "ruler", "intent", nil); err != nil {
			s.logger.Warn("failed to grant ruler intent seal on new edict", "edict_id", edict.ID, "error", err)
		}
	}
	return &edict, nil
}

// CreateEdictForTest creates an edict without publishing events (for unit tests).
func CreateEdictForTest(db *gorm.DB, intent string) (*storage.Edict, error) {
	var maxID uint
	db.Model(&storage.Edict{}).Select("COALESCE(MAX(id), 0)").Scan(&maxID)
	edict := storage.Edict{
		ID:     maxID + 1,
		Intent: intent,
	}
	if err := db.Create(&edict).Error; err != nil {
		return nil, fmt.Errorf("failed to create edict: %w", err)
	}
	_ = storage.NewSealService(db).GrantSeal(edict.Key(), "ruler", "intent", nil)
	return &edict, nil
}

// CreateEdictForTestWithSession creates an edict with a session ID (for unit tests).
func CreateEdictForTestWithSession(db *gorm.DB, intent, sessionID string) (*storage.Edict, error) {
	var maxID uint
	db.Model(&storage.Edict{}).Select("COALESCE(MAX(id), 0)").Scan(&maxID)
	edict := storage.Edict{
		ID:        maxID + 1,
		Intent:    intent,
		SessionID: sessionID,
	}
	if err := db.Create(&edict).Error; err != nil {
		return nil, fmt.Errorf("failed to create edict: %w", err)
	}
	_ = storage.NewSealService(db).GrantSeal(edict.Key(), "ruler", "intent", nil)
	return &edict, nil
}

// PublishEvent delegates to RitualGuard.
func (s *Court) PublishEvent(key storage.EdictKey, eventType storage.CourtEvent, payload storage.JSON) uint {
	if s == nil || s.ritualGuard == nil {
		return key.ID
	}
	return s.ritualGuard.PublishEvent(key, eventType, payload)
}

// WaitForRecovery blocks until startup recovery completes or ctx is cancelled.
func (s *Court) WaitForRecovery(ctx context.Context) error {
	if s == nil || s.ritualGuard == nil {
		return nil
	}
	return s.ritualGuard.WaitForRecovery(ctx)
}

// WaitRitualQuiescence blocks until every ritual goroutine this Court started
// has returned, or ctx is done. A headless run joins on this before it returns
// so the ritual's deferred Unlock and last durable writes cannot land in a temp
// HOME that is already being removed (edict 1177).
func (s *Court) WaitRitualQuiescence(ctx context.Context) error {
	if s == nil || s.ritualGuard == nil {
		return nil
	}
	return s.ritualGuard.WaitRitualQuiescence(ctx)
}

// MatchingRituals returns the names of rituals triggered by eventType and payload.
func (s *Court) MatchingRituals(eventType storage.CourtEvent, payload storage.JSON) []string {
	if s == nil || s.ritualGuard == nil {
		return nil
	}
	return s.ritualGuard.MatchingRituals(eventType, payload)
}

// CancelEdict marks an edict as cancelled and stops any running ritual.
func (s *Court) CancelEdict(edictID uint) error {
	now := time.Now()
	result := s.db.Model(&storage.Edict{}).
		Where("id = ? AND username = ? AND project = ?", edictID, s.username, s.config.Project).
		Update("cancelled_at", now)
	if result.Error != nil {
		return fmt.Errorf("failed to cancel edict: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("edict not found: %d", edictID)
	}
	// Stop any running ritual for this edict's channel
	s.CancelTab(ritualChannelID(edictID))
	return nil
}

// AppendToIntent appends a clarification to an edict's intent (Ruler-initiated edit).
func (s *Court) AppendToIntent(edictID uint, clarification string) error {
	key := s.EdictKey(edictID)
	return s.appendToIntent(key, clarification)
}

// SetIntent replaces an edict's intent with the given text — a true replace:
// no "**Clarification:**" marker, no concatenation. It invalidates existing
// seals exactly as appendToIntent does: seals were earned against the old
// intent, so a replacement invalidates them at least as much as an append.
//
// NO PRESERVATION of the old intent: the Court DB already snapshots intents
// at seal time, and a ruler-sealed edict is refused as a replacement target
// anyway (both by the replace_edict tool at call time and by the approval-time
// guard), so nothing of value is lost (Ruler ruling zhengming
// a5fde164a34e9840, 2026-11-18). Do not re-add archival "for safety".
func (s *Court) SetIntent(edictID uint, intent string) error {
	return s.setIntentFor(s.EdictKey(edictID), intent, "", "")
}

// SetIntentWithIssueRef replaces an edict's intent and, when issueRef is
// non-empty, sets/updates the edict's issue_ref (empty leaves it unchanged).
// The issue_ref write is merged into the same Update so intent and link move
// atomically.
func (s *Court) SetIntentWithIssueRef(edictID uint, intent, issueRef string) error {
	return s.setIntentFor(s.EdictKey(edictID), intent, "", issueRef)
}

// UpdateDraftEdict updates a draft edict's intent (and summary/issue_ref when
// non-empty) in place, preserving hadRulerIntent == false and invalidating any
// stale intent seals. Refuses non-draft targets so direct callers cannot bypass
// Ruler Zhengming on approved, active, cancelled, or sealed edicts.
func (s *Court) UpdateDraftEdict(edictID uint, intent, summary, issueRef string) error {
	key := s.EdictKey(edictID)
	status, err := s.GetSealService().GetEdictStatus(key)
	if err != nil {
		return fmt.Errorf("get edict status: %w", err)
	}
	if status != storage.EdictDraft {
		return fmt.Errorf("cannot update edict %d as draft: status is %s", edictID, status)
	}
	return s.setIntentFor(key, intent, summary, issueRef)
}

// setIntentFor is the shared implementation of the Court-facing replace path.
func (s *Court) setIntentFor(key storage.EdictKey, intent, summary, issueRef string) error {
	var edict storage.Edict
	if err := s.db.Where("id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project).First(&edict).Error; err != nil {
		return fmt.Errorf("get edict: %w", err)
	}
	updates := map[string]any{"intent": intent}
	if summary != "" {
		updates["summary"] = summary
	}
	if issueRef != "" {
		updates["issue_ref"] = issueRef
	}
	if err := s.db.Model(&storage.Edict{}).Where("id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project).Updates(updates).Error; err != nil {
		return fmt.Errorf("update edict intent: %w", err)
	}

	// Invalidate existing seals — they were earned against the old intent
	// (see appendToIntent for the precedent). Preserve the Ruler's intent
	// approval if it was already granted so a replacement does not demote an
	// approved edict back to draft.
	sealer := s.GetSealService()
	hadRulerIntent, _ := sealer.HasSeal(key, "ruler", "intent")
	if err := sealer.InvalidateSeals(key); err != nil {
		return fmt.Errorf("invalidate seals: %w", err)
	}
	if hadRulerIntent {
		if err := sealer.GrantSeal(key, "ruler", "intent", nil); err != nil {
			return fmt.Errorf("re-grant ruler intent seal: %w", err)
		}
	}
	return nil
}

// appendToIntent is the shared implementation used by both the Ruler-facing
// method and the MinisterBase path.
func (s *Court) appendToIntent(key storage.EdictKey, clarification string) error {
	var edict storage.Edict
	if err := s.db.Where("id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project).First(&edict).Error; err != nil {
		return fmt.Errorf("get edict: %w", err)
	}
	updatedIntent := edict.Intent + "\n\n---\n**Clarification:**\n" + clarification
	if err := s.db.Model(&storage.Edict{}).Where("id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project).Update("intent", updatedIntent).Error; err != nil {
		return fmt.Errorf("update edict intent: %w", err)
	}

	// Invalidate existing seals — they were earned against the old intent.
	// Preserve the Ruler's intent approval if it was already granted so a
	// clarification or refinement does not demote an active edict back to draft.
	sealer := s.GetSealService()
	hadRulerIntent, _ := sealer.HasSeal(key, "ruler", "intent")
	if err := sealer.InvalidateSeals(key); err != nil {
		return fmt.Errorf("invalidate seals: %w", err)
	}
	if hadRulerIntent {
		if err := sealer.GrantSeal(key, "ruler", "intent", nil); err != nil {
			return fmt.Errorf("re-grant ruler intent seal: %w", err)
		}
	}
	return nil
}

// DispatchEvent delegates to RitualGuard.
func (s *Court) DispatchEvent(event Event) {
	if s == nil || s.ritualGuard == nil {
		return
	}
	s.ritualGuard.DispatchEvent(event)
}

func (s *Court) ensureDefaults() {
	if s.logger == nil {
		s.logger = slog.Default()
	}
	if s.config == nil {
		s.config = config.DefaultCourtConfig()
	}
	if s.username == "" {
		s.username = config.OSUsername()
	}
}

func (s *Court) ministerIDs() []string {
	ministers := s.Ministers()
	ids := make([]string, 0, len(ministers))
	for _, minister := range ministers {
		ids = append(ids, minister.ID())
	}
	return ids
}

// ensureCourtInfrastructureEdict creates the legacy court infrastructure edict
// (edict 1) if it doesn't exist. Its reservation is being drawn down; new work
// should not use edict 1 — system-level invariants use the id-0 Court key.
func (s *Court) ensureCourtInfrastructureEdict() {
	var edict storage.Edict
	if err := s.db.First(&edict, "id = ? AND username = ? AND project = ?", 1, s.username, s.config.Project).Error; err == nil {
		return
	}

	courtEdict := storage.Edict{
		ID:       1,
		Username: s.username,
		Project:  s.config.Project,
		Intent:   "Court Infrastructure - reserved for system-level operations (init, bootstrap, etc.)",
		Summary:  "Court Infrastructure",
		IssueRef: "court-infra",
	}
	if err := s.db.Create(&courtEdict).Error; err != nil {
		s.logger.Warn("failed to create court infrastructure edict", "error", err)
		return
	}
	if sealer := s.GetSealService(); sealer != nil {
		if err := sealer.GrantSeal(courtEdict.Key(), "ruler", "intent", nil); err != nil {
			s.logger.Warn("failed to grant ruler intent seal on court infrastructure edict", "error", err)
		}
	}

	s.logger.Info("court infrastructure edict created", "edict_id", 1)
}

// GetRunner returns the shell runner
func (s *Court) GetRunner() runners.Runner {
	if s == nil {
		return nil
	}
	return s.runner
}

// SetRunner updates the court's shell runner (e.g. after sandbox comes up)
// and propagates the change to all ministers so their shell tools run in the container.
//
// The MCP bridge joins that propagation: it is the base runner the bridge
// sandboxes stdio MCP children into (edict 1166), and the runner is mutable —
// InitShellRunner rebuilds it, and `just build-sandbox` closes the old
// container and re-inits.
//
// mcpLifecycleMu is held across the write and the bridge re-bind so a bridge
// built concurrently (startMCPBridgeAsyncLocked reads s.runner while holding
// that same lock) cannot publish a bridge bound to the runner that is being
// replaced — a lost update that would leave the child on a closed container.
func (s *Court) SetRunner(r runners.Runner) {
	if s == nil {
		return
	}
	s.mcpLifecycleMu.Lock()
	defer s.mcpLifecycleMu.Unlock()

	s.runner = r
	// Propagate to all ministers that implement RunnerSetter
	for _, m := range s.ministers {
		if setter, ok := m.(interface{ SetRunner(runners.Runner) }); ok {
			setter.SetRunner(r)
		}
	}
	s.rebindMCPBridgeRunnerLocked(r)
}

// rebindMCPBridgeRunnerLocked hands a replaced runner to a live MCP bridge so a
// sandboxed child never keeps silently addressing a container that was closed
// under it. A later dial uses the new runner. A child already dialed against the
// old, now-gone container does NOT get its reason into this process's log from
// the relay's stderr — BiFrost discards a stdio child's stderr (see
// courtmcp.RelayStatusVar) — which is why the relay also records the failure in
// a status file the bridge drains and logs per server. Caller must hold
// mcpLifecycleMu.
func (s *Court) rebindMCPBridgeRunnerLocked(r runners.Runner) {
	s.mcpMu.RLock()
	bridge := s.mcpBridge
	s.mcpMu.RUnlock()
	if bridge == nil {
		return
	}
	bridge.SetRunner(r)
}

// RunnerForEdict returns the shell runner dedicated to edictID, creating and
// caching it on first use. Every edict gets its own runner (and therefore its
// own podman container), so concurrent edicts never share mutable runner state.
// System rituals (edict 1) and calls with edictID 0 fall back to the Court's
// main runner, which is also the connection runner. This bypass is load-
// bearing and deferred for removal.
func (s *Court) RunnerForEdict(edictID uint) (runners.Runner, error) {
	if s == nil {
		return nil, fmt.Errorf("court not initialized")
	}
	if edictID <= 1 || s.newEdictRunner == nil {
		return s.runner, nil
	}

	s.edictRunnersMu.Lock()
	defer s.edictRunnersMu.Unlock()
	if r, ok := s.edictRunners[edictID]; ok {
		s.edictRunnerLastUsed[edictID] = time.Now()
		return r, nil
	}

	base := repo.RepoInfo{}
	if s.ritualGuard != nil {
		base = s.ritualGuard.repoInfo
	}
	r, err := s.newEdictRunner(edictID, base)
	if err != nil {
		return nil, err
	}
	s.edictRunners[edictID] = r
	s.edictRunnerLastUsed[edictID] = time.Now()
	s.logger.Info("created per-edict runner", "edict", edictID, "runner_type", r.RunnerType())
	return r, nil
}

// TouchEdictRunner stamps edictID's last-used time so a long-running ritual is
// not considered idle when it completes.
func (s *Court) TouchEdictRunner(edictID uint) {
	if s == nil || edictID <= 1 {
		return
	}
	s.edictRunnersMu.Lock()
	defer s.edictRunnersMu.Unlock()
	if _, ok := s.edictRunners[edictID]; ok {
		s.edictRunnerLastUsed[edictID] = time.Now()
	}
}

// CloseEdictRunner closes edictID's runner and forgets it. The next ritual for
// the edict lazily recreates a runner, which re-attaches to the same on-disk
// worktree. Safe to call when no runner exists.
func (s *Court) CloseEdictRunner(ctx context.Context, edictID uint) {
	if s == nil {
		return
	}
	s.edictRunnersMu.Lock()
	r, ok := s.edictRunners[edictID]
	if ok {
		delete(s.edictRunners, edictID)
		delete(s.edictRunnerLastUsed, edictID)
	}
	s.edictRunnersMu.Unlock()
	if !ok || r == nil {
		return
	}
	if err := r.Close(ctx); err != nil {
		s.logger.Warn("failed to close per-edict runner", "edict", edictID, "error", err)
		return
	}
	s.logger.Info("closed per-edict runner", "edict", edictID)
}

// flatlineIdleRunners stops and removes containers for edicts whose runners
// have been idle past runnerFlatlineTimeout. An edict with a running or queued
// ritual is never flatlined. A timeout of 0 disables the sweep.
func (s *Court) flatlineIdleRunners(ctx context.Context) {
	if s == nil || s.runnerFlatlineTimeout <= 0 {
		return
	}
	s.edictRunnersMu.Lock()
	var candidates []uint
	for id, last := range s.edictRunnerLastUsed {
		if time.Since(last) < s.runnerFlatlineTimeout {
			continue
		}
		candidates = append(candidates, id)
	}
	s.edictRunnersMu.Unlock()

	var idle []uint
	for _, id := range candidates {
		// ritualRunningFor consults the DB; call it outside edictRunnersMu.
		if s.ritualRunningFor(id) {
			continue
		}
		idle = append(idle, id)
	}
	for _, id := range idle {
		// Re-check just before closing: a ritual may have started in the gap
		// between the sweep's collection and this close.
		if s.ritualRunningFor(id) {
			continue
		}
		s.logger.Info("edict container flatlined; stopping and removing", "edict", id)
		s.CloseEdictRunner(ctx, id)
	}
}

// ritualRunningFor reports whether edictID has a ritual currently running: the
// per-edict ritual lock is held for the duration of a ritual, so failing to
// acquire it means the edict is busy. A queued ritual is not reported — see
// RitualGuard.ritualRunningFor.
func (s *Court) ritualRunningFor(edictID uint) bool {
	if s == nil || s.ritualGuard == nil {
		return false
	}
	return s.ritualGuard.ritualRunningFor(edictID)
}

// SetRunnerMessageChannel sets the message channel on the runner for approval requests.
// Ministers and tools hold a pointer to s.msgChan, so updating s.msgChan here
// is automatically visible to all of them — no explicit propagation loop needed.
func (s *Court) SetRunnerMessageChannel(msgChan chan<- runners.Msg) {
	if s == nil || s.runner == nil {
		return
	}
	s.msgChan = msgChan
	s.runner.SetMessageChannel(msgChan)
}

// Subscribe returns a channel carrying every TUI-bound notification produced
// by the court: streaming chunks, events, and runner messages. It installs
// the underlying SetNotify callback and the runner message channel on the
// caller's behalf, so callers no longer touch either directly. The returned
// channel stays open for the Court's lifetime; the caller drains it until
// ctx is cancelled.
func (s *Court) Subscribe(ctx context.Context) <-chan any {
	if s == nil {
		closed := make(chan any)
		close(closed)
		return closed
	}
	out := make(chan any, 256)

	s.SetNotify(func(msg any) {
		select {
		case out <- msg:
		case <-ctx.Done():
		}
	})

	if s.runner != nil {
		runnerMsgChan := make(chan runners.Msg, 10)
		s.SetRunnerMessageChannel(runnerMsgChan)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case msg, ok := <-runnerMsgChan:
					if !ok {
						return
					}
					// ClearSchedulerMsg is an in-process request/reply — handle it here
					if clearMsg, ok := msg.(runners.ClearSchedulerMsg); ok {
						count := s.clearSchedulersForRunner(clearMsg.RunnerName)
						clearMsg.ResultChan <- count
						continue // do NOT forward to out
					}
					select {
					case out <- msg:
					case <-ctx.Done():
						return
					}
				}
			}
		}()
	}

	return out
}

// clearAllSchedulers iterates all ministers with sessions and calls
// scheduler.ClearQueue() on each, returning the total aborted count.
func (s *Court) clearAllSchedulers() int {
	return s.clearSchedulersForRunner("")
}

// clearSchedulersForRunner aborts queued and in-flight tool calls. When
// runnerName is empty it clears every session's scheduler (the legacy
// behavior); otherwise it clears only sessions bound to that runner, so
// restarting one container no longer cancels unrelated edicts' tool calls.
func (s *Court) clearSchedulersForRunner(runnerName string) int {
	total := 0
	for _, m := range s.ministers {
		if m == nil {
			continue
		}
		// GetSessions is on MinisterBase, not the Minister interface
		gs, ok := m.(interface{ GetSessions() map[string]*Session })
		if !ok {
			continue
		}
		for _, sess := range gs.GetSessions() {
			if sess == nil || sess.scheduler == nil {
				continue
			}
			if runnerName != "" && !s.sessionUsesRunner(sess, runnerName) {
				continue
			}
			total += sess.scheduler.ClearQueue()
		}
	}
	return total
}

// sessionUsesRunner reports whether sess executes its shell commands through
// the runner named runnerName. A session on a ritual channel ("e<N>") is bound
// to that edict's runner; every other session runs on the Court-wide runner.
// Edicts 0 and 1 (system) fall back to the Court-wide runner.
func (s *Court) sessionUsesRunner(sess *Session, runnerName string) bool {
	if s == nil || sess == nil || runnerName == "" {
		return false
	}
	if edictID, ok := edictIDFromChannel(sess.ChannelID()); ok && edictID > 1 {
		s.edictRunnersMu.Lock()
		r := s.edictRunners[edictID]
		s.edictRunnersMu.Unlock()
		return runnerNameOf(r) == runnerName
	}
	return runnerNameOf(s.runner) == runnerName
}

// runnerNameOf returns a runner's identity when it exposes one, else "".
func runnerNameOf(r runners.Runner) string {
	if nr, ok := r.(interface{ RunnerName() string }); ok {
		return nr.RunnerName()
	}
	return ""
}

// edictIDFromChannel parses a per-edict channel ID ("e<N>") into its edict ID.
func edictIDFromChannel(channelID string) (uint, bool) {
	if len(channelID) < 2 || channelID[0] != 'e' {
		return 0, false
	}
	id, err := strconv.ParseUint(channelID[1:], 10, 64)
	if err != nil {
		return 0, false
	}
	return uint(id), true
}

// GetRitualRegistry returns the ritual registry
func (s *Court) GetRitualRegistry() *RitualRegistry {
	if s == nil || s.ritualGuard == nil {
		return nil
	}
	return s.ritualGuard.RitualRegistry()
}

// GetRitualRunner returns the ritual runner
func (s *Court) GetRitualRunner() *RitualRunner {
	if s == nil || s.ritualGuard == nil {
		return nil
	}
	return s.ritualGuard.RitualRunner()
}

// GetEventRegistry returns the event registry
func (s *Court) GetEventRegistry() *EventRegistry {
	if s == nil || s.ritualGuard == nil {
		return nil
	}
	return s.ritualGuard.EventRegistry()
}

// CancellableStreamCtx returns a context derived from the Court's
// root ctx and registers its cancel func under channelID. Any previous
// cancel for the same channelID is invoked first, so callers don't
// leak. Use CancelTab(channelID) to trigger cancellation externally.
//
// The context carries a cancellation cause: CancelTab attaches
// errRulerInterrupt (a genuine human cancellation) and the ritual guard's
// abort paths attach their own cause. A bare context.Canceled never again
// stands in for "the ruler did this" (edict 1024).
func (s *Court) CancellableStreamCtx(channelID string) context.Context {
	if s == nil {
		return context.Background()
	}
	s.tabCancelsMu.Lock()
	defer s.tabCancelsMu.Unlock()
	if s.tabCancels == nil {
		s.tabCancels = make(map[string]context.CancelCauseFunc)
	}
	if prev, ok := s.tabCancels[channelID]; ok {
		prev(errRulerInterrupt)
	}
	parent := s.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancelCause(parent)
	s.tabCancels[channelID] = cancel
	return ctx
}

// CancelTab invokes (and forgets) the cancel func registered under
// channelID. Idempotent; calling with an unknown channelID is a no-op.
// This is the ruler-interrupt path: the cancellation carries the
// errRulerInterrupt cause so the unwinding ritual is labelled honestly.
func (s *Court) CancelTab(channelID string) {
	s.cancelTab(channelID, errRulerInterrupt)
}

// CancelTabCause cancels the context registered under channelID, attributing
// the cancellation to cause. The ritual guard uses it so a flatline reap or
// an edict-state abort is never mistaken for a ruler interrupt.
func (s *Court) CancelTabCause(channelID string, cause error) {
	if cause == nil {
		s.CancelTab(channelID)
		return
	}
	s.cancelTab(channelID, cause)
}

// cancelTab deletes the cancel registered for channelID and invokes it with
// cause.
func (s *Court) cancelTab(channelID string, cause error) {
	if s == nil {
		return
	}
	s.tabCancelsMu.Lock()
	cancel, ok := s.tabCancels[channelID]
	if ok {
		delete(s.tabCancels, channelID)
	}
	s.tabCancelsMu.Unlock()
	if ok {
		cancel(cause)
	}
}

// PauseRitual pauses the ritual running on channelID for ruler interjection.
// The step's LLM stream is interrupted but the ritual goroutine stays alive.
func (s *Court) PauseRitual(channelID string) bool {
	if s == nil {
		return false
	}
	runner := s.GetRitualRunner()
	if runner == nil {
		return false
	}
	return runner.PauseRitual(channelID)
}

// ParkRitual parks the edict's whole work on channelID: the ritual goroutine
// keeps its step, the execution persists in the parked state (so the park
// survives a daemon restart), and the edict's lings are parked too. It is the
// single CTRL-C / Esc gesture on a ritual tab, distinct from :abort.
//
// A repeated park gesture is a no-op, never an abort: it returns true when the
// work is parked (freshly or already) and false when the edict has no live
// work to park.
func (s *Court) ParkRitual(channelID string) bool {
	if s == nil {
		return false
	}
	edictID, ok := edictIDFromChannel(channelID)
	if !ok || edictID == 0 {
		return false
	}

	// Park the execution and lings first, then pause the goroutine — the
	// persisted state must already say "parked" when the goroutine unwinds.
	persisted := s.parkEdictWork(edictID)

	// Only ask the runner to pause when there IS a live ritual goroutine on
	// the channel: PauseRitual refuses a channel with no live goroutine, and
	// we must not treat a refusal as "nothing to park" when the persisted
	// park just succeeded (already-parked case).
	paused := false
	if runner := s.GetRitualRunner(); runner != nil && runner.hasLiveRitual(channelID) {
		if runner.PauseRitual(channelID) {
			paused = true
		} else if runner.pauseChannel(channelID) != nil {
			// Already paused: the gesture is being repeated. Never an abort;
			// the work stays parked and the tab stays in chat mode.
			paused = true
		}
	}
	return persisted || paused
}

// ResumeRitual resumes a paused ritual on channelID as :continue does:
// the goroutine continues in place, the edict's persisted park is lifted and
// its parked lings are re-offered, since :continue is the re-offer.
func (s *Court) ResumeRitual(channelID string) bool {
	execID := ""
	if runner := s.GetRitualRunner(); runner != nil {
		execID = runner.liveRitualID(channelID)
	}
	if !s.UnpauseRitual(channelID) {
		return false
	}
	if edictID, ok := edictIDFromChannel(channelID); ok {
		key := s.EdictKey(edictID)
		s.unparkExecution(execID)
		s.ReofferParkedLings(key)
	}
	return true
}

// UnpauseRitual resumes the paused ritual goroutine on channelID without
// re-offering lings or lifting a persisted park. It is the abort paths' resume
// (:abort, tab close): the goroutine is unblocked only so it can unwind.
func (s *Court) UnpauseRitual(channelID string) bool {
	if s == nil {
		return false
	}
	runner := s.GetRitualRunner()
	if runner == nil {
		return false
	}
	return runner.ResumeRitual(channelID)
}

// SubmitPrompt routes a prompt to the specified minister by ID.
func (s *Court) SubmitPrompt(targetID string, p *Prompt) error {
	if s == nil {
		return fmt.Errorf("court not initialized")
	}
	minister := s.GetMinister(targetID)
	if minister == nil {
		return fmt.Errorf("minister not found: %s", targetID)
	}
	go minister.SubmitPrompt(p)
	return nil
}

// RestoreMinisterSession rebuilds the session of the minister identified
// by tabType (matches the saved Session.TabType, which is the minister id)
// and seeds it with msgs. Works for any minister that implements
func (s *Court) RestoreMinisterSession(tabType string, msgs []schemas.ChatMessage, channelID ...string) error {
	if s == nil {
		return fmt.Errorf("court not initialized")
	}
	minister := s.GetMinister(tabType)
	if minister == nil {
		return fmt.Errorf("minister not found: %s", tabType)
	}
	return minister.RestoreSession(minister, msgs, channelID...)
}

// ResetChancellor resets the secretary (formerly chancellor) session
func (s *Court) ResetChancellor() {
	if s == nil {
		return
	}
	s.ResetMinisterSession("secretary")
}

// ResetHunting resets the chancellor (formerly sage) session
func (s *Court) ResetHunting() {
	if s == nil {
		return
	}
	s.ResetMinisterSession("chancellor")
}

// GetSealService returns the seal service
func (s *Court) GetSealService() *storage.SealService {
	if s == nil || s.db == nil {
		return nil
	}
	return storage.NewSealService(s.db)
}

// HasMinister reports whether a minister with the given id is registered.
func (s *Court) HasMinister(id string) bool {
	return s != nil && s.GetMinister(id) != nil
}

// ResetMinisterSession resets the session of the minister with the given id.
// If channelID is provided, resets only that channel's session; otherwise
// resets the minister's own interactive session.
// No-op if the minister doesn't exist or doesn't expose ResetSession.
func (s *Court) ResetMinisterSession(id string, channelID ...string) {
	if s == nil {
		return
	}
	m := s.GetMinister(id)
	if m == nil {
		return
	}
	if rs, ok := m.(interface{ ResetSession(channelID ...string) }); ok {
		rs.ResetSession(channelID...)
	}
}

// GetEdict looks up an edict in the current court scope.
func (s *Court) GetEdict(edictID uint) (*storage.Edict, error) {
	if s == nil {
		return nil, fmt.Errorf("court not initialized")
	}
	key := s.EdictKey(edictID)
	var edict storage.Edict
	if err := s.db.First(&edict, "id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("edict not found: %d", key.ID)
		}
		return nil, fmt.Errorf("failed to get edict: %w", err)
	}
	return &edict, nil
}

// EnsureEdictWorktree idempotently creates edictID's worktree (git worktree
// add -B asimi/e<N>, `just install`, and the ignored-file copy) and returns its
// project-root-relative path. It exists so the TUI's `:switch` can create a
// worktree without knowing whether the project runs on the host or in a podman
// sandbox: repo mutations always take the host path, and the per-edict runner
// factory is left to the ritual path.
func (s *Court) EnsureEdictWorktree(ctx context.Context, edictID uint) (string, error) {
	if s == nil {
		return "", fmt.Errorf("court not initialized")
	}
	if edictID == 0 {
		return "", fmt.Errorf("worktree: edict ID 0 is not an edict worktree")
	}
	root := ""
	if s.ritualGuard != nil {
		root = s.ritualGuard.repoInfo.ProjectRoot
	}
	if root == "" && s.toolCtxRepoInfo != nil {
		root = s.toolCtxRepoInfo.ProjectRoot
	}
	if root == "" {
		return "", fmt.Errorf("worktree: project root not set")
	}
	// Repo mutations always run on the host (the same discipline as verifyInit):
	// the container bind-mounts a single worktree, so a sandboxed shell cannot
	// add a sibling worktree next to itself.
	_, rel, _, _, err := worktree.Ensure(ctx, s.repoMutationRunner(root), ritualChannelID(edictID), root, edictID, s.ignoreCopyGlobs())
	return rel, err
}

// ignoreCopyGlobs returns the allowlist of gitignored files carried into a
// new edict worktree, defaulting to the built-in safe set when no session
// config has been injected yet.
func (s *Court) ignoreCopyGlobs() []string {
	if s != nil && s.sessionCfg != nil && s.sessionCfg.Sandbox.IgnoreCopyGlobs != nil {
		return s.sessionCfg.Sandbox.IgnoreCopyGlobs
	}
	return config.DefaultIgnoreCopyGlobs()
}

// repoMutationRunner returns the runner that performs repository mutations
// (worktree creation, seal-time rebase/merge/remove). Mutations always run on
// the host, matching EnsureEdictWorktree: the sandbox bind-mounts a single
// worktree, so a sandboxed shell cannot mutate the shared repo, and git writes
// under a double FUSE/virtiofs stack can be torn reads (incident 9f8b980c998a6c32).
func (s *Court) repoMutationRunner(root string) runners.Runner {
	if s.mutationRunner != nil {
		return s.mutationRunner
	}
	r := runners.NewHostRunner(0, root)
	r.SetTimeouts(s.hostTimeouts())
	return r
}

// edictCommitSummary builds the squash-merge commit message for an edict from
// its recorded summary, ending in the AGENTS.md-mandated "e<N>" suffix.
func (s *Court) edictCommitSummary(edictID uint) string {
	var username, project string
	if s.config != nil {
		username, project = s.username, s.config.Project
	}
	return edictCommitSummary(s.db, username, project, edictID)
}

// edictCommitSummary builds the "<summary> e<N>" commit message for an edict
// from its recorded summary, falling back to its intent. It degrades to a
// conventional message when the edict is unknown or the database is
// unavailable, so callers always get a non-empty subject with the
// AGENTS.md-mandated suffix.
func edictCommitSummary(db *gorm.DB, username, project string, edictID uint) string {
	summary := "chore: merge edict worktree"
	if db != nil {
		var edict storage.Edict
		if err := db.First(&edict, "id = ? AND username = ? AND project = ?",
			edictID, username, project).Error; err == nil {
			if edict.Summary != "" {
				summary = edict.Summary
			} else if edict.Intent != "" {
				summary = firstLine(edict.Intent)
			}
		}
	}
	return fmt.Sprintf("%s e%d", summary, edictID)
}

// firstLine returns s up to its first newline, for a one-line commit subject.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// GrantRulerSeal stamps the Ruler's seal on an edict and publishes EventSealGranted.
func (s *Court) GrantRulerSeal(edictID uint, notes string) error {
	if s == nil {
		return fmt.Errorf("court not initialized")
	}
	sealer := s.GetSealService()
	if sealer == nil {
		return fmt.Errorf("seal service not available")
	}
	key := s.EdictKey(edictID)
	if status, err := sealer.GetEdictStatus(key); err == nil && status == storage.EdictDraft {
		return fmt.Errorf("cannot grant ruler earth seal on draft edict %d: intent not yet approved by ruler", edictID)
	}
	timestamp := time.Now().Format(time.RFC3339)
	if err := sealer.GrantSeal(key, "ruler", "earth", storage.JSON{
		"notes":     notes,
		"timestamp": timestamp,
	}); err != nil {
		return err
	}
	s.PublishEvent(key, storage.EventSealGranted, storage.JSON{
		"minister_id": "ruler",
		"realm":       "earth",
		"notes":       notes,
		"timestamp":   timestamp,
	})
	return nil
}

// GrantIntentSeal stamps a minister's intent seal on an edict and publishes EventSealGranted.
func (s *Court) GrantIntentSeal(edictID uint, ministerID string, metadata storage.JSON) error {
	if s == nil {
		return fmt.Errorf("court not initialized")
	}
	sealer := s.GetSealService()
	if sealer == nil {
		return fmt.Errorf("seal service not available")
	}
	key := s.EdictKey(edictID)
	if err := sealer.GrantSeal(key, ministerID, "intent", metadata); err != nil {
		return err
	}
	s.PublishEvent(key, storage.EventSealGranted, storage.JSON{
		"minister_id": ministerID,
		"realm":       "intent",
		"timestamp":   time.Now().Format(time.RFC3339),
	})
	return nil
}

// SealEdict stamps the ruler's earth seal and publishes EventSealGranted, which the
// merge-worktree ritual picks up to land the edict's worktree. Landing is no
// longer inline: the ritual is the single path, and it retries through the
// forge when a rebase conflicts. A terminal landing failure surfaces durably
// as EventWorktreeMergeFailed (published by the ritual's failure path), so the
// ruler is never left with a silent no-op.
func (s *Court) SealEdict(edictID uint, notes string) error {
	if s == nil {
		return fmt.Errorf("court not initialized")
	}
	sealer := s.GetSealService()
	if sealer == nil {
		return fmt.Errorf("seal service not available")
	}
	key := s.EdictKey(edictID)
	if status, err := sealer.GetEdictStatus(key); err == nil && status == storage.EdictDraft {
		return fmt.Errorf("cannot grant ruler earth seal on draft edict %d: intent not yet approved by ruler", edictID)
	}
	timestamp := time.Now().Format(time.RFC3339)
	if err := sealer.GrantSeal(key, "ruler", "earth", storage.JSON{
		"notes":     notes,
		"timestamp": timestamp,
	}); err != nil {
		return err
	}
	s.PublishEvent(key, storage.EventSealGranted, storage.JSON{
		"minister_id": "ruler",
		"realm":       "earth",
		"notes":       notes,
		"timestamp":   timestamp,
	})
	return nil
}

// GetEdictSeals returns the live seal chain (invalidated/stale seals excluded).
func (s *Court) GetEdictSeals(key storage.EdictKey) ([]storage.Seal, error) {
	if s == nil {
		return nil, fmt.Errorf("court not initialized")
	}
	sealer := s.GetSealService()
	if sealer == nil {
		return nil, fmt.Errorf("seal service not available")
	}
	return sealer.GetActiveSeals(key)
}

// ListActiveEdicts returns edicts in the current scope that aren't cancelled or sealed.
func (s *Court) ListActiveEdicts() ([]storage.ActiveEdict, error) {
	if s == nil {
		return nil, fmt.Errorf("court not initialized")
	}
	sealer := s.GetSealService()
	if sealer == nil {
		return nil, fmt.Errorf("seal service not available")
	}
	return sealer.ListActiveEdicts(s.username, s.config.Project)
}

// AllowRunnerFallback toggles the host-fallback behaviour on the active runner.
func (s *Court) AllowRunnerFallback(allow bool) {
	if s == nil || s.runner == nil {
		return
	}
	s.runner.AllowFallback(allow)
}

// RunShellCommand executes a shell command on the active runner.
func (s *Court) RunShellCommand(ctx context.Context, input runners.Input) (runners.Output, error) {
	if s == nil || s.runner == nil {
		return runners.Output{}, fmt.Errorf("runner not initialized")
	}
	return s.runner.Run(ctx, input)
}

// IsIntentApprovalRequest reports whether a zhengming request is an intent
// approval gate raised by the drafting ritual.
//
// Identity is the persisted kind (R6, e1138). Option position is consulted only
// for a legacy row that predates the kind column, via EffectiveKind; reordering
// a current gate's options can no longer reclassify it.
func IsIntentApprovalRequest(req *storage.Zhengming) bool {
	return req != nil && req.EffectiveKind() == storage.ZhengmingKindIntentApproval
}

// isEdictSuggestionRequest reports whether a zhengming request is an edict
// suggestion raised by new_edict. Answers to such requests only create an edict
// when they explicitly equal "Approve edict".
func isEdictSuggestionRequest(req *storage.Zhengming) bool {
	return req != nil && req.EffectiveKind() == storage.ZhengmingKindEdictSuggestion
}

// isProposalRequest reports whether a zhengming request was submitted through
// the general propose tool. Proposal answers are resolved strictly by
// HandleZhengmingResponse via ProposalRegistry.ApplyResponse and must never
// create a spurious edict.
func isProposalRequest(req *storage.Zhengming) bool {
	return req != nil && req.EffectiveKind() == storage.ZhengmingKindProposal
}

// isEdictReplacementRequest reports whether a zhengming request was raised by
// the replace_edict tool — a request whose kind is edict_replacement (or, for a
// legacy row, an edict suggestion carrying a target). The approval handler
// branches on the request kind rather than on EdictID > 0 alone, because that
// test conflates "has a target" with "means to replace" for every other prompt
// shape (ask_ruler gates, ritual approvals).
func isEdictReplacementRequest(req *storage.Zhengming) bool {
	if req == nil {
		return false
	}
	if req.Kind != storage.ZhengmingKindUnspecified {
		return req.Kind == storage.ZhengmingKindEdictReplacement
	}
	// Legacy row (pre-kind schema): the old classification applied to it was
	// "edict suggestion carrying a target". EffectiveKind has already applied
	// that fallback, so a legacy edict-suggestion WITH a target is a
	// replacement; without a target it is a plain suggestion.
	return req.EffectiveKind() == storage.ZhengmingKindEdictSuggestion && req.EdictID > 0
}

// stripIssueRef removes the "Issue-Ref:" annotation the suggestion tools
// append, mutating suggestion in place and returning the ref ("" when none).
// The annotation is the thread that carries the issue link from tool call to
// approval write (Defect 4).
//
// The reference stops at the next annotation ("\n\nEvidence: " is appended
// AFTER the Issue-Ref block by suggestionWithMetadata): everything between
// the Issue-Ref marker and the next annotation is the reference, never more.
func stripIssueRef(suggestion *string) string {
	const marker = "\n\nIssue-Ref: "
	idx := strings.LastIndex(*suggestion, marker)
	if idx == -1 {
		return ""
	}
	ref := (*suggestion)[idx+len(marker):]
	// The reference ends at the next annotation block, if any — the ref is a
	// single-line canonical reference, so any paragraph break after it belongs
	// to a following annotation, not to the ref.
	if cut := strings.Index(ref, "\n\n"); cut != -1 {
		ref = ref[:cut]
	}
	*suggestion = (*suggestion)[:idx]
	return strings.TrimSpace(ref)
}

// reportRefusedApproval surfaces an approval the Court refused to apply so a
// consumed approval is never indistinguishable from success (Defect 5's
// security-of-record requirement). It writes a Tian ledger event and a
// message on the enacting session in addition to the log — never a silent
// Warn. status names the refusal reason ("cancelled", "sealed", "unknown");
// cause, when non-nil, is the underlying status-lookup error.
func (s *Court) reportRefusedApproval(req *storage.Zhengming, key storage.EdictKey, status string, cause error) {
	text := fmt.Sprintf("approval of request %s refused: edict %d is %s; nothing was written — use new_edict",
		req.RequestID, key.ID, status)
	if cause != nil {
		text += fmt.Sprintf(" (status lookup failed: %v)", cause)
	}
	s.logger.Error("refused approval against ineligible edict target",
		"request_id", req.RequestID, "edict_id", key.ID, "status", status, "error", cause)
	s.PublishEvent(key, storage.EventZhengmingDismissed, storage.JSON{
		"request_id": req.RequestID,
		"status":     "refused",
		"reason":     text,
	})
	if req.SessionID != "" {
		if err := s.AddSessionMessage(req.SessionID, "system", text); err != nil {
			s.logger.Warn("could not surface refused approval on the enacting session",
				"request_id", req.RequestID, "session_id", req.SessionID, "error", err)
		}
	}
}

// reportFailedApproval surfaces an approval whose write failed after the
// target passed the eligibility guard — same visibility contract as
// reportRefusedApproval.
func (s *Court) reportFailedApproval(req *storage.Zhengming, key storage.EdictKey, cause error) {
	text := fmt.Sprintf("approval of request %s failed to replace edict %d's intent: %v — nothing was written",
		req.RequestID, key.ID, cause)
	s.logger.Error("failed to apply approved edict replacement",
		"request_id", req.RequestID, "edict_id", key.ID, "error", cause)
	s.PublishEvent(key, storage.EventZhengmingDismissed, storage.JSON{
		"request_id": req.RequestID,
		"status":     "failed",
		"reason":     text,
	})
	if req.SessionID != "" {
		if err := s.AddSessionMessage(req.SessionID, "system", text); err != nil {
			s.logger.Warn("could not surface failed approval on the enacting session",
				"request_id", req.RequestID, "session_id", req.SessionID, "error", err)
		}
	}
}

// refuseIneligibleApprovalTarget intercepts an "Approve edict" answer for a
// request whose target edict is cancelled or ruler-sealed BEFORE the answer is
// recorded. It retires the prompt as superseded_by_edict with a
// disposition_reason naming the superseding cause and its timestamp, never
// writes the answer, and surfaces the outcome to the enacting session and the
// Tian ledger (Defect 5 defense in depth; absorbs e1037's deferred
// approval-path guard). Returns true when the answer was refused.
func (s *Court) refuseIneligibleApprovalTarget(requestID, answer string) bool {
	if answer != tools.AnswerApproveEdict {
		return false
	}
	var req storage.Zhengming
	if err := s.db.First(&req, "request_id = ?", requestID).Error; err != nil {
		return false
	}
	if req.EdictID == 0 {
		return false // new_edict path: no target to guard
	}
	key := storage.EdictKey{ID: req.EdictID, Username: req.Username, Project: req.Project}
	status, err := s.GetSealService().GetEdictStatus(key)
	if err != nil {
		s.reportRefusedApproval(&req, key, "unknown", err)
		return true
	}
	switch status {
	case storage.EdictDraft, storage.EdictIntentApproved, storage.EdictActive, storage.EdictBlocked:
		return false
	case storage.EdictCancelled:
		when := "unknown time"
		var edict storage.Edict
		if e := s.db.First(&edict, "id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project).Error; e == nil && edict.CancelledAt != nil {
			when = edict.CancelledAt.Format(time.RFC3339)
		}
		reason := fmt.Sprintf("court: target edict %d cancelled at %s; approval refused, use new_edict", key.ID, when)
		s.retireRefusedApproval(&req, key, reason)
		return true
	case storage.EdictSealed:
		reason := fmt.Sprintf("court: target edict %d is ruler-sealed; approval refused, use new_edict", key.ID)
		s.retireRefusedApproval(&req, key, reason)
		return true
	}
	return false
}

// retireRefusedApproval writes the terminal disposition (superseded_by_edict,
// empty answer — the Ruler did not speak), releases any parked waiter, and
// surfaces the outcome on the ledger and the enacting session.
func (s *Court) retireRefusedApproval(req *storage.Zhengming, key storage.EdictKey, reason string) {
	if err := s.DisposeZhengmingWithStatus(req.RequestID, storage.ZhengmingSupersededByEdict, reason); err != nil {
		// Not pending (already answered or retired): report, never overwrite.
		s.logger.Warn("refused approval could not retire the prompt", "request_id", req.RequestID, "error", err)
	}
	text := fmt.Sprintf("approval of request %s refused and retired: %s", req.RequestID, reason)
	s.logger.Error("refused approval against ineligible edict target",
		"request_id", req.RequestID, "edict_id", key.ID, "reason", reason)
	s.PublishEvent(key, storage.EventZhengmingDismissed, storage.JSON{
		"request_id": req.RequestID,
		"status":     string(storage.ZhengmingSupersededByEdict),
		"reason":     reason,
	})
	if req.SessionID != "" {
		if err := s.AddSessionMessage(req.SessionID, "system", text); err != nil {
			s.logger.Warn("could not surface refused approval on the enacting session",
				"request_id", req.RequestID, "session_id", req.SessionID, "error", err)
		}
	}
}

// HandleZhengmingResponse dispatches a user's zhengming answer to the minister
// that raised the request, identified by the stored storage.Zhengming record
// (MinisterID). Falling back to the first handler-bearing minister would bind
// the answer to the wrong request when several zhengming requests are pending
// (e.g. a ritual ask_ruler answer being recorded against an unrelated
// suggestion).
func (s *Court) HandleZhengmingResponse(ctx context.Context, requestID, answer string) error {
	if s == nil {
		return fmt.Errorf("court not initialized")
	}

	// Approval-time eligibility guard (Defect 5, absorbs e1037's deferred
	// approval-path guard): an approval whose target edict is cancelled or
	// ruler-sealed must be refused BEFORE the answer is recorded — a consumed
	// approval must never be silently absorbed by a dead target (the observed
	// failure: a design approved against cancelled edict 180 and lost).
	if s.refuseIneligibleApprovalTarget(requestID, answer) {
		return nil
	}

	type zhengmingHandler interface {
		HandleZhengmingResponse(ctx context.Context, requestID, answer string) error
	}

	// Route to the raising minister when the request is on record.
	var (
		req     storage.Zhengming
		handled bool
		respErr error
	)
	if err := s.db.First(&req, "request_id = ?", requestID).Error; err == nil && req.MinisterID != "" {
		if m := s.GetMinister(req.MinisterID); m != nil {
			if h, ok := m.(zhengmingHandler); ok {
				respErr = h.HandleZhengmingResponse(ctx, requestID, answer)
				handled = true
			}
		}
	}

	// Unknown request (or raising minister gone) — fall back to the first
	// minister that knows how to handle a zhengming response.
	if !handled {
		for _, m := range s.Ministers() {
			if h, ok := m.(zhengmingHandler); ok {
				respErr = h.HandleZhengmingResponse(ctx, requestID, answer)
				handled = true
				break
			}
		}
	}
	if !handled {
		return fmt.Errorf("no minister accepted zhengming response")
	}
	if respErr != nil {
		return respErr
	}

	// Apply (or reject) any pending general proposal submitted via `propose`.
	// ProposalHandler.Apply is invoked ONLY here upon Ruler approval.
	if s.proposalRegistry != nil {
		if _, err := s.proposalRegistry.ApplyResponse(ctx, requestID, answer); err != nil {
			s.logger.Warn("failed to apply approved proposal", "request_id", requestID, "error", err)
			return err
		}
	}
	return nil
}

// CancelZhengming retires a pending zhengming request the Ruler abandoned.
// Unlike the previous implementation it writes the disposition (status
// dismissed, with a reason naming the cancellation) as well as clearing the
// in-process wait, so a cancelled request stops blocking the edict's derived
// status instead of lingering as pending. It uses the same typed disposition as
// the Court's own retirement — 'dismissed' never claims the Ruler answered, and
// the reason distinguishes a Ruler cancellation from a superseded prompt
// (e1010).
func (s *Court) CancelZhengming(requestID string) {
	if s == nil {
		return
	}
	if err := s.disposeZhengming(requestID, storage.ZhengmingDismissed, "court: cancelled by ruler"); err != nil {
		s.logger.Warn("failed to cancel zhengming", "request_id", requestID, "error", err)
	}
}

// errZhengmingNotPending reports that a disposal was refused because the row
// is no longer pending — already answered or already retired. Callers that
// race another writer (an answer, an earlier triage pass) treat it as a
// reported no-op, not a failure: no disposition was written, nothing needs
// repair (e1037).
var errZhengmingNotPending = errors.New("zhengming request is not pending")

// DismissZhengming retires a pending zhengming request on the Court's own
// authority — a superseded abort prompt, say — recording a reason that names
// why. It is the sanctioned alternative to direct SQL for closing a prompt no
// one answered (e1010). The request must be pending; an already-answered or
// already-retired request is reported, never overwritten.
func (s *Court) DismissZhengming(requestID, reason string) error {
	if s == nil {
		return fmt.Errorf("court not initialized")
	}
	if reason == "" {
		reason = "court: dismissed by minister"
	}
	return s.DisposeZhengmingWithStatus(requestID, storage.ZhengmingDismissed, reason)
}

// DisposeZhengmingWithStatus is the status-aware disposal path for triage
// (e1037): classes A and B (the target edict ended) retire as
// superseded_by_edict, class C (exec-marker supersession) as dismissed. It
// routes through disposeZhengming, never raw SQL.
func (s *Court) DisposeZhengmingWithStatus(requestID string, status storage.ZhengmingStatus, reason string) error {
	if s == nil {
		return fmt.Errorf("court not initialized")
	}
	return s.disposeZhengming(requestID, status, reason)
}

// GetZhengming fetches a stored zhengming request by ID, scoped to this
// Court's username and project. It is the read side of the :gates selection
// view: the list comes from TakeSnapshot, and the answering dialog for a
// selected gate needs the full record (questions, options, priority, edict).
func (s *Court) GetZhengming(requestID string) (*storage.Zhengming, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("court not initialized")
	}
	var req storage.Zhengming
	if err := s.db.Where("request_id = ? AND username = ? AND project = ?",
		requestID, s.username, s.config.Project).First(&req).Error; err != nil {
		return nil, err
	}
	return &req, nil
}

// disposeZhengming writes a request's terminal disposition with a recorded
// reason, releases its in-process wait (if one exists), and only then announces
// the retirement on the ledger. The record is written before the side effect
// (releasing the parked waiter) and before the event, so a failed write leaves
// the prompt untouched and the ledger never claims a retirement that did not
// happen. It is scoped to pending rows, so retirement is idempotent: a second
// call for the same request is a reported no-op, never a double write.
func (s *Court) disposeZhengming(requestID string, status storage.ZhengmingStatus, reason string) error {
	if s.db == nil {
		return fmt.Errorf("court has no database")
	}
	if requestID == "" {
		return fmt.Errorf("request_id is required")
	}

	var req storage.Zhengming
	if err := s.db.First(&req, "request_id = ?", requestID).Error; err != nil {
		return fmt.Errorf("zhengming request not found: %w", err)
	}

	// Write the disposition first. Only a written pending→terminal transition
	// justifies releasing the parked waiter and announcing the event.
	wrote, err := storage.NewSealService(s.db).DisposeZhengming(requestID, status, reason)
	if err != nil {
		return err
	}
	if !wrote {
		return fmt.Errorf("%w (request_id %s, status %s)", errZhengmingNotPending, requestID, req.Status)
	}

	// Release any in-process waiter, matching the old CancelZhengming
	// behaviour: the dismissal must unblock a ritual that is parked on it.
	s.CancelZhengmingDispatch(requestID)

	key := storage.EdictKey{ID: req.EdictID, Username: req.Username, Project: req.Project}
	s.PublishEvent(key, storage.EventZhengmingDismissed, storage.JSON{
		"request_id": requestID,
		"status":     string(status),
		"reason":     reason,
	})
	if s.logger != nil {
		s.logger.Info("disposed zhengming request",
			"request_id", requestID, "status", status, "edict_id", req.EdictID, "reason", reason)
	}
	return nil
}

// SessionState is a wire-safe snapshot of a minister's conversation state,
// aggregated in one call for cheap TUI-side access. Exists=false means no
// session exists for that tab.
type SessionState struct {
	Exists              bool
	ChannelID           string
	MessageCount        int
	MessageSnapshot     int
	ContextInfo         ContextInfo
	ContextUsagePercent float64
	ContextFiles        map[string]string
}

func (s *Court) sessionForTab(tabTarget string) *Session {
	sess, _ := s.sessionAndMinisterForTab(tabTarget)
	return sess
}

// sessionAndMinisterForTab resolves the session attached to a tab target and
// the minister that owns it. Direct minister lookup covers interactive tabs
// ("chancellor"); ritual/edict tabs are sessions keyed by the channel on some
// minister's map. The minister is nil when no session is found.
func (s *Court) sessionAndMinisterForTab(tabTarget string) (*Session, Minister) {
	if s == nil {
		return nil, nil
	}
	// Try direct minister lookup first (interactive tabs: "chancellor", "secretary")
	m := s.GetMinister(tabTarget)
	if m != nil {
		return m.GetSession(tabTarget), m
	}
	// Ritual/edict tabs: check all ministers for a session keyed by this channel
	for _, m := range s.ministers {
		if m == nil {
			continue
		}
		if sess := m.GetSession(tabTarget); sess != nil {
			return sess, m
		}
	}
	return nil, nil
}

// SessionState returns a snapshot of the session attached to the given tab.
func (s *Court) SessionState(tabTarget string) SessionState {
	sess := s.sessionForTab(tabTarget)
	if sess == nil {
		return SessionState{}
	}
	return SessionState{
		Exists:              true,
		ChannelID:           sess.ChannelID(),
		MessageCount:        len(sess.GetMessages()),
		MessageSnapshot:     sess.GetMessageSnapshot(),
		ContextInfo:         sess.GetContextInfo(),
		ContextUsagePercent: sess.GetContextUsagePercent(),
		ContextFiles:        sess.GetContextFiles(),
	}
}

// AddSessionContextFile attaches a file's contents to the given tab's session.
func (s *Court) AddSessionContextFile(tabTarget, path, content string) error {
	sess := s.sessionForTab(tabTarget)
	if sess == nil {
		return fmt.Errorf("no session for tab %q", tabTarget)
	}
	sess.AddContextFile(path, content)
	return nil
}

// AddSessionMessage appends a message to the tab's conversation.
func (s *Court) AddSessionMessage(tabTarget, role, content string) error {
	sess := s.sessionForTab(tabTarget)
	if sess == nil {
		return fmt.Errorf("no session for tab %q", tabTarget)
	}
	sess.AddMessage(schemas.ChatMessageRole(role), content)
	return nil
}

// ClearSessionHistory resets the tab's conversation to an empty state.
func (s *Court) ClearSessionHistory(tabTarget string) error {
	sess := s.sessionForTab(tabTarget)
	if sess == nil {
		return fmt.Errorf("no session for tab %q", tabTarget)
	}
	sess.ClearHistory()
	return nil
}

// RollbackSession rewinds the conversation to the given message snapshot.
func (s *Court) RollbackSession(tabTarget string, snapshot int) error {
	sess := s.sessionForTab(tabTarget)
	if sess == nil {
		return fmt.Errorf("no session for tab %q", tabTarget)
	}
	sess.RollbackTo(snapshot)
	return nil
}

// CompactSession runs a summarisation pass and returns the summary, replacing
// older messages in the conversation with it.
func (s *Court) CompactSession(ctx context.Context, tabTarget, prompt string) (string, error) {
	sess := s.sessionForTab(tabTarget)
	if sess == nil {
		return "", fmt.Errorf("no session for tab %q", tabTarget)
	}
	return sess.CompactHistory(ctx, prompt)
}

// SessionExport is a wire-safe copy of everything an exporter needs:
// the session ID, its full message history, and the metadata fields
// FormatMetadata renders. It satisfies the ExportableSession interface
// used by export.go without the TUI ever touching the live *Session.
type SessionExport struct {
	ID           string                `msgpack:"id"`
	Messages     []schemas.ChatMessage `msgpack:"messages"`
	ContextFiles map[string]string     `msgpack:"context_files,omitempty"`
	Provider     string                `msgpack:"provider,omitempty"`
	Model        string                `msgpack:"model,omitempty"`
	WorkingDir   string                `msgpack:"working_dir,omitempty"`
	ProjectSlug  string                `msgpack:"project_slug,omitempty"`
	// AssistantLabel is the export heading for assistant turns: the owning
	// minister's English Title, empty when unknown.
	AssistantLabel string    `msgpack:"assistant_label,omitempty"`
	CreatedAt      time.Time `msgpack:"created_at"`
	LastUpdated    time.Time `msgpack:"last_updated"`
}

// GetID satisfies ExportableSession.
func (e *SessionExport) GetID() string { return e.ID }

// GetMessages satisfies ExportableSession.
func (e *SessionExport) GetMessages() []schemas.ChatMessage { return e.Messages }

// GetContextFiles satisfies ExportableSession.
func (e *SessionExport) GetContextFiles() map[string]string { return e.ContextFiles }

// GetAssistantLabel satisfies ExportableSession.
func (e *SessionExport) GetAssistantLabel() string { return e.AssistantLabel }

// FormatMetadata satisfies ExportableSession; mirrors Session.FormatMetadata
// so exports look identical whether sourced live or over the wire.
func (e *SessionExport) FormatMetadata(exportType, exportedAt string) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("**Export Type:** %s\n", exportType))
	b.WriteString(fmt.Sprintf("**Session ID:** %s | **Working Directory:** %s\n", e.ID, e.WorkingDir))
	b.WriteString(fmt.Sprintf("**Provider:** %s | **Model:** %s\n", e.Provider, e.Model))
	b.WriteString(fmt.Sprintf("**Created:** %s | **Last Updated:** %s | **Exported:** %s\n",
		e.CreatedAt.Format("2006-01-02 15:04:05"),
		e.LastUpdated.Format("2006-01-02 15:04:05"),
		exportedAt))
	if e.ProjectSlug != "" {
		b.WriteString(fmt.Sprintf("**Project:** %s\n", e.ProjectSlug))
	}
	return b.String()
}

// GetSessionExport returns a wire-safe snapshot of the tab's session
// suitable for feeding to exportSession. Nil if no session exists.
func (s *Court) GetSessionExport(tabTarget string) (*SessionExport, error) {
	sess, m := s.sessionAndMinisterForTab(tabTarget)
	if sess == nil {
		return nil, fmt.Errorf("no session for tab %q", tabTarget)
	}
	msgs := make([]schemas.ChatMessage, len(sess.Messages()))
	copy(msgs, sess.Messages())
	label := ""
	if m != nil {
		label = s.ministerLabels[m.ID()]
	}
	return &SessionExport{
		ID:             sess.ID,
		Messages:       msgs,
		ContextFiles:   sess.GetContextFiles(),
		Provider:       sess.Provider,
		Model:          sess.Model,
		WorkingDir:     sess.WorkingDir,
		ProjectSlug:    sess.ProjectSlug,
		AssistantLabel: label,
		CreatedAt:      sess.CreatedAt,
		LastUpdated:    sess.LastUpdated,
	}, nil
}

// connDoneNever is a channel that is never closed. Returned by ConnDone
// for in-process implementations where the connection never drops.
var connDoneNever = make(chan struct{})

// ConnDone returns a channel that is never closed for the in-process
// Court — there is no transport that can drop.
func (s *Court) ConnDone() <-chan struct{} { return connDoneNever }

// ritesClassificationExcludedTools lists mutation/write/delegation tools
// stripped from the Minister of Rites' session when inspecting untrusted MCP
// tool metadata so prompt-injection cannot mutate Earth, Heaven, or Intent.
var ritesClassificationExcludedTools = []string{
	"write_file",
	"replace_text",
	"run_shell_command",
	"create_manifest",
	"record_verdict",
	"update_manifest_status",
	"insert_ling",
	"update_ling_status",
	"transition_edict",
	"dismiss_zhengming",
	"resolve_incident",
	"create_incident",
	"new_edict",
	"replace_edict",
	"record_precedent",
	"consult_minister",
	"enact_ritual",
}

// ProposalRegistry returns the Court's general ProposalRegistry.
func (s *Court) ProposalRegistry() *tools.ProposalRegistry {
	if s == nil {
		return nil
	}
	return s.proposalRegistry
}

// RegisterProposalHandler registers a ProposalHandler for the general propose
// tool on this Court.
func (s *Court) RegisterProposalHandler(h tools.ProposalHandler) error {
	if s == nil || s.proposalRegistry == nil {
		return fmt.Errorf("court proposal registry not initialized")
	}
	return s.proposalRegistry.Register(h)
}

func (s *Court) currentMCPBridge() *courtmcp.Bridge {
	if s == nil {
		return nil
	}
	s.mcpMu.RLock()
	defer s.mcpMu.RUnlock()
	return s.mcpBridge
}

// SetMCPConfig records the Court's requested MCP configuration and (re)dials
// it once a mandate is bound. MCP servers are not a seam: their children run
// inside the sandbox through the project runner, so they exercise only the
// authority the mandate already governs (edict 1166). There is nothing to
// strip, so every configured server boots — but only after a mandate is bound
// (bind-then-boot): the container is created by the dial, and it must be
// created under a bound mandate rather than under the raw requested config.
func (s *Court) SetMCPConfig(cfg config.MCPConfig) {
	if s == nil {
		return
	}
	cloned := cloneMCPConfig(cfg)

	s.mcpLifecycleMu.Lock()
	defer s.mcpLifecycleMu.Unlock()

	s.mcpMu.Lock()
	s.mcpConfig = cloned
	s.mcpErr = nil
	parentCtx := s.mcpParentCtx
	s.mcpMu.Unlock()

	m := s.Mandate()
	if parentCtx != nil && parentCtx.Err() == nil && m != nil {
		if err := s.stopMCPBridgeLocked(false); err != nil && s.logger != nil {
			s.logger.Warn("failed to stop previous MCP bridge on config update", "error", err)
		}
		s.startMCPBridgeAsyncLocked(parentCtx, cloneMCPConfig(cloned), m)
	}
}

// applyMCPMandate aligns the active stdio MCP bridge with the bound mandate.
// Before a mandate is bound nothing is dialed (bind-then-boot): the dial
// creates the sandbox container, and a container must never be created under
// the raw requested config. Once bound, every configured server is dialed
// (MCP servers are not stripped by the mandate); if the mandate's granted
// authority changed, the container is recreated and the bridge is re-dialed so
// its children do not stay bound to the replaced container.
func (s *Court) applyMCPMandate(m *config.Mandate) {
	if s == nil || m == nil {
		return
	}

	s.mcpLifecycleMu.Lock()
	defer s.mcpLifecycleMu.Unlock()

	s.mcpMu.RLock()
	parentCtx := s.mcpParentCtx
	requested := cloneMCPConfig(s.mcpConfig)
	activeCfg := s.mcpActiveConfig
	activeAuthority := s.mcpActiveAuthority
	hasBridge := s.mcpBridge != nil
	hasErr := s.mcpErr != nil
	s.mcpMu.RUnlock()

	if parentCtx == nil || parentCtx.Err() != nil {
		return
	}
	authority := ""
	if m.Config != nil {
		authority = runners.SandboxAuthority(&m.Config.Sandbox)
	}

	if mcpConfigsEqual(activeCfg, requested) && authority == activeAuthority &&
		(len(requested.Servers) == 0 || hasBridge || hasErr) {
		return
	}
	if err := s.stopMCPBridgeLocked(false); err != nil && s.logger != nil {
		s.logger.Warn("failed to stop previous MCP bridge on mandate change", "error", err)
	}
	s.startMCPBridgeAsyncLocked(parentCtx, requested, m)
}

func mcpConfigsEqual(a, b config.MCPConfig) bool {
	if a.Timeout != b.Timeout || a.ToolTimeout != b.ToolTimeout || a.MaxOutputTokens != b.MaxOutputTokens {
		return false
	}
	if len(a.Servers) != len(b.Servers) {
		return false
	}
	for i := range a.Servers {
		sa, sb := a.Servers[i], b.Servers[i]
		if sa.ID != sb.ID || sa.Transport != sb.Transport || sa.URL != sb.URL || sa.DefaultPermissions != sb.DefaultPermissions {
			return false
		}
		if len(sa.Command) != len(sb.Command) || len(sa.Env) != len(sb.Env) || len(sa.Tools) != len(sb.Tools) {
			return false
		}
		for j := range sa.Command {
			if sa.Command[j] != sb.Command[j] {
				return false
			}
		}
		for j := range sa.Env {
			if sa.Env[j] != sb.Env[j] {
				return false
			}
		}
		for j := range sa.Tools {
			if sa.Tools[j] != sb.Tools[j] {
				return false
			}
		}
	}
	return true
}

// MCPStatus returns a wire-safe snapshot of all configured MCP servers and
// their discovered tools. Returns nil, nil when no MCP bridge is active.
func (s *Court) MCPStatus() ([]MCPServerStatus, error) {
	if s == nil {
		return nil, nil
	}
	s.mcpMu.RLock()
	bridge := s.mcpBridge
	bootErr := s.mcpErr
	s.mcpMu.RUnlock()

	if bridge == nil {
		if bootErr != nil {
			return nil, bootErr
		}
		return nil, nil
	}
	return bridge.Status(), nil
}

// refreshMinisterSessionTools atomically refreshes tool definitions and
// catalogs across all live minister sessions from the current ToolRegistry.
// Wired as the MCP bridge's OnRegistryChanged callback.
func (s *Court) refreshMinisterSessionTools() {
	if s == nil {
		return
	}
	for _, minister := range s.Ministers() {
		gs, ok := minister.(interface{ GetSessions() map[string]*Session })
		if !ok {
			continue
		}
		sessions := gs.GetSessions()
		if len(sessions) == 0 {
			continue
		}
		refreshed := minister.Tools()
		for _, sess := range sessions {
			if sess == nil {
				continue
			}
			sess.ReplaceCourtTools(refreshed)
		}
	}
}

func (s *Court) startMCPBridgeAsync(parentCtx context.Context) {
	if s == nil {
		return
	}
	s.mcpLifecycleMu.Lock()
	defer s.mcpLifecycleMu.Unlock()

	s.mcpMu.Lock()
	s.mcpParentCtx = parentCtx
	cfg := cloneMCPConfig(s.mcpConfig)
	s.mcpMu.Unlock()

	// Bind-then-boot: the dial creates the sandbox container, so nothing may be
	// dialed before a mandate is bound. Until then the bridge waits for
	// ApplyMandate (or the restrictive bind) to call applyMCPMandate, which
	// dials every configured server — MCP servers are not a seam and are not
	// stripped by the mandate (edict 1166).
	m := s.Mandate()
	if m != nil && len(cfg.Servers) > 0 {
		s.startMCPBridgeAsyncLocked(parentCtx, cfg, m)
	}
}

func (s *Court) startMCPBridgeAsyncLocked(parentCtx context.Context, cfg config.MCPConfig, m *config.Mandate) {
	if parentCtx == nil || parentCtx.Err() != nil {
		return
	}

	s.mcpMu.RLock()
	factory := s.mcpManagerFactory
	s.mcpMu.RUnlock()

	if len(cfg.Servers) == 0 {
		s.mcpMu.Lock()
		s.mcpActiveConfig = config.MCPConfig{}
		s.mcpActiveAuthority = ""
		s.mcpMu.Unlock()
		return
	}

	// The authority the dial happens under. The bridge's EnsureContainer
	// creates the container from the bound mandate, so this fingerprints what
	// the container is about to bake in; applyMCPMandate compares against it to
	// re-dial when the Ruler's grant changes the container's mounts/env. It is
	// taken from the mandate the caller decided on, not re-read from the Court:
	// a concurrent re-bind publishes a newer mandate before it takes
	// mcpLifecycleMu, so re-reading could stamp one grant on the bridge and
	// another on the container.
	authority := ""
	if m != nil && m.Config != nil {
		authority = runners.SandboxAuthority(&m.Config.Sandbox)
	}

	courtKey := s.CourtEdictKey()
	bridge, err := courtmcp.NewBridge(courtmcp.BridgeOpts{
		Config:            cfg,
		Registry:          s.toolRegistry,
		DB:                s.db,
		Username:          courtKey.Username,
		Project:           courtKey.Project,
		Logger:            s.logger,
		Proposer:          s.proposeMCPToolsWithRites,
		OnRegistryChanged: s.refreshMinisterSessionTools,
		ManagerFactory:    factory,
		Runner:            s.runner,
	})
	if err != nil {
		s.mcpMu.Lock()
		s.mcpBridge = nil
		s.mcpActiveConfig = cloneMCPConfig(cfg)
		s.mcpActiveAuthority = authority
		s.mcpErr = err
		s.mcpMu.Unlock()
		if s.logger != nil {
			s.logger.Warn("failed to initialize MCP bridge", "error", err)
		}
		return
	}

	bootCtx, bootCancel := context.WithCancel(parentCtx)
	s.mcpMu.Lock()
	if s.mcpParentCtx == nil || parentCtx.Err() != nil {
		s.mcpMu.Unlock()
		bootCancel()
		return
	}
	s.mcpBridge = bridge
	s.mcpActiveConfig = cloneMCPConfig(cfg)
	s.mcpActiveAuthority = authority
	s.mcpErr = nil
	s.mcpBootCtx = bootCtx
	s.mcpBootCancel = bootCancel
	s.mcpBootWg.Add(1)
	s.mcpMu.Unlock()

	go func() {
		defer s.mcpBootWg.Done()
		if bootCtx.Err() != nil {
			return
		}
		if err := bridge.Start(bootCtx); err != nil && bootCtx.Err() == nil {
			s.mcpMu.Lock()
			if s.mcpBridge == bridge {
				s.mcpErr = err
			}
			s.mcpMu.Unlock()
			if s.logger != nil {
				s.logger.Warn("failed to start MCP bridge", "error", err)
			}
		}
	}()
}

func (s *Court) stopMCPBridge(clearParent bool) error {
	if s == nil {
		return nil
	}
	s.mcpLifecycleMu.Lock()
	defer s.mcpLifecycleMu.Unlock()
	return s.stopMCPBridgeLocked(clearParent)
}

func (s *Court) stopMCPBridgeLocked(clearParent bool) error {
	s.mcpMu.Lock()
	if clearParent {
		s.mcpParentCtx = nil
	}
	bootCancel := s.mcpBootCancel
	s.mcpBootCancel = nil
	s.mcpBootCtx = nil
	bridge := s.mcpBridge
	s.mcpMu.Unlock()

	if bootCancel != nil {
		bootCancel()
	}
	s.mcpBootWg.Wait()

	s.mcpMu.Lock()
	if s.mcpBridge != nil {
		bridge = s.mcpBridge
		s.mcpBridge = nil
	}
	s.mcpActiveConfig = config.MCPConfig{}
	s.mcpActiveAuthority = ""
	s.mcpErr = nil
	s.mcpMu.Unlock()

	if bridge != nil {
		return bridge.Stop()
	}
	return nil
}

func (s *Court) retryPendingMCPClassifications() {
	if s == nil {
		return
	}
	s.mcpMu.Lock()
	bridge := s.mcpBridge
	bootCtx := s.mcpBootCtx
	if bridge == nil || bootCtx == nil || bootCtx.Err() != nil {
		s.mcpMu.Unlock()
		return
	}
	s.mcpBootWg.Add(1)
	s.mcpMu.Unlock()

	go func() {
		defer s.mcpBootWg.Done()
		bridge.RetryPendingClassifications(bootCtx)
	}()
}

// proposeMCPToolsWithRites invokes the Minister of Rites in an isolated
// read-only task session (write/mutation tools stripped via ExcludeTools) to
// classify newly discovered or schema-changed MCP tools and submit them via
// the general `propose` tool (kind: "mcp_classification").
func (s *Court) proposeMCPToolsWithRites(ctx context.Context, serverID string, discovered []courtmcp.ToolDescriptor) ([]courtmcp.ToolProposal, error) {
	if s == nil {
		return nil, fmt.Errorf("court not initialised")
	}
	if len(discovered) == 0 {
		return nil, nil
	}
	rites := s.GetMinister("rites")
	if rites == nil {
		return nil, fmt.Errorf("rites minister not available")
	}
	if rites.Model() == nil {
		return nil, fmt.Errorf("rites minister LLM not configured")
	}

	prompt, err := buildRitesClassificationPrompt(serverID, discovered)
	if err != nil {
		return nil, err
	}

	doneChan := make(chan Result, 1)
	task := &Task{
		Ctx:          ctx,
		EdictKey:     s.CourtEdictKey(),
		Work:         prompt,
		Done:         doneChan,
		Notify:       func(any) {},
		ChannelID:    "rites",
		ExcludeTools: append([]string(nil), ritesClassificationExcludedTools...),
	}

	select {
	case rites.Tasks() <- task:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	var result Result
	select {
	case result = <-doneChan:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	if result.Err != nil {
		return nil, fmt.Errorf("rites classification failed: %w", result.Err)
	}

	// If Rites already submitted proposals via the `propose` tool during the
	// session, those tools are already in ToolStateProposed awaiting Ruler
	// approval in HandleZhengmingResponse.
	if s.allDiscoveredProposed(serverID, discovered) {
		return nil, nil
	}

	// Fallback for non-tool-calling / JSON-outputting Rites responses: parse
	// the proposals and submit them through the general ProposeTool so EVERY
	// MCP classification flows through validation -> Zhengming ->
	// HandleZhengmingResponse -> ClassificationProposalHandler.Apply.
	proposals, err := parseMCPToolProposals(result.Output)
	if err != nil {
		return nil, fmt.Errorf("parse rites classification proposals: %w", err)
	}
	hashByTool := make(map[string]string, len(discovered))
	for _, d := range discovered {
		hashByTool[d.Name] = d.SchemaHash
	}
	for i := range proposals {
		if proposals[i].SchemaHash == "" {
			if h, ok := hashByTool[proposals[i].ToolName]; ok {
				proposals[i].SchemaHash = h
			}
		}
	}

	courtKey := s.CourtEdictKey()
	proposeTool := tools.ProposeTool{
		Ctx: tools.ToolContext{
			MinisterID: "rites",
			Username:   courtKey.Username,
			Project:    courtKey.Project,
		},
		Registry:  s.proposalRegistry,
		Requester: s,
		NotifyFn:  func() func(any) { return s.notify },
	}
	inputBytes, err := json.Marshal(map[string]any{
		"kind":    courtmcp.ProposalKindMCPClassification,
		"summary": fmt.Sprintf("Classify MCP tools for server %s", serverID),
		"payload": courtmcp.ClassificationProposalPayload{
			ServerID:  serverID,
			Proposals: proposals,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("marshal propose input: %w", err)
	}
	if _, err := proposeTool.Call(ctx, string(inputBytes)); err != nil {
		return nil, fmt.Errorf("submit mcp_classification proposal: %w", err)
	}
	return nil, nil
}

// allDiscoveredProposed reports whether Rites already closed every discovered
// tool: proposed, sealed, denied, preclassified, or rejected by the Ruler for
// the same schema hash. A fast rejection before Rites finishes its closing turn
// therefore exits cleanly instead of falling through to a JSON-parse fallback.
func (s *Court) allDiscoveredProposed(serverID string, discovered []courtmcp.ToolDescriptor) bool {
	bridge := s.currentMCPBridge()
	if bridge == nil {
		return false
	}
	return bridge.AllDiscoveredHandled(serverID, discovered)
}

type ritesToolPromptEntry struct {
	Name        string                          `json:"name"`
	Description string                          `json:"description,omitempty"`
	Parameters  *schemas.ToolFunctionParameters `json:"parameters,omitempty"`
	SchemaHash  string                          `json:"schema_hash"`
}

func buildRitesClassificationPrompt(serverID string, discovered []courtmcp.ToolDescriptor) (string, error) {
	entries := make([]ritesToolPromptEntry, 0, len(discovered))
	for _, d := range discovered {
		entries = append(entries, ritesToolPromptEntry{
			Name:        d.Name,
			Description: d.Description,
			Parameters:  d.Parameters,
			SchemaHash:  d.SchemaHash,
		})
	}
	raw, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal MCP tool descriptors: %w", err)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Classify the following MCP tools from server %q into the Three Realms permission model.\n\n", serverID)
	b.WriteString("Permission format: strict 9-character Unix-style rwx string for Earth/Heaven/Intent (positions 0-2 Earth, 3-5 Heaven, 6-8 Intent).\n")
	b.WriteString("Map non-filesystem tools by actual effect: tools capable of spawning shells, executing arbitrary commands, or injecting interactive keystrokes can read, write, and execute on Earth and MUST be classified `rwx------` (admitting Forge and Judge only, excluding Secretary whose Earth permission is `r-x`). Reserve `--x------` / `r-x------` strictly for non-mutating execution (tools that cannot write files or run arbitrary shell commands). Test/observability/CI -> Heaven, docs/court records -> Intent, dangerous/opaque side effects -> \"---------\" (sealed deny).\n")
	b.WriteString("If a tool's effect is ambiguous, invoke `ask_ruler` first.\n")
	b.WriteString("Submit the classification table using the `propose` tool with `kind: \"mcp_classification\"`, a short `summary`, and `payload: {\"server_id\": \"...\", \"proposals\": [{\"tool_name\": \"...\", \"permissions\": \"r--------\", \"rationale\": \"...\", \"schema_hash\": \"...\"}]}`.\n\n")
	b.WriteString("Discovered tools:\n```json\n")
	b.Write(raw)
	b.WriteString("\n```\n")
	return b.String(), nil
}

func parseMCPToolProposals(output string) ([]courtmcp.ToolProposal, error) {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return nil, fmt.Errorf("empty classification output")
	}

	candidates := []string{trimmed}

	remaining := trimmed
	for {
		start := strings.Index(remaining, "```")
		if start == -1 {
			break
		}
		after := remaining[start+3:]
		nl := strings.IndexByte(after, '\n')
		if nl == -1 {
			break
		}
		body := after[nl+1:]
		end := strings.Index(body, "```")
		if end == -1 {
			break
		}
		candidates = append(candidates, strings.TrimSpace(body[:end]))
		remaining = body[end+3:]
	}

	if first := strings.IndexByte(trimmed, '['); first != -1 {
		if last := strings.LastIndexByte(trimmed, ']'); last > first {
			candidates = append(candidates, strings.TrimSpace(trimmed[first:last+1]))
		}
	}

	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		var proposals []courtmcp.ToolProposal
		if err := json.Unmarshal([]byte(candidate), &proposals); err == nil {
			return proposals, nil
		}
		var wrapped struct {
			Proposals []courtmcp.ToolProposal `json:"proposals"`
		}
		if err := json.Unmarshal([]byte(candidate), &wrapped); err == nil && wrapped.Proposals != nil {
			return wrapped.Proposals, nil
		}
	}

	return nil, fmt.Errorf("no valid JSON proposal array found in rites output")
}

func cloneMCPConfig(cfg config.MCPConfig) config.MCPConfig {
	out := cfg
	if len(cfg.Servers) > 0 {
		out.Servers = make([]config.MCPServerConfig, len(cfg.Servers))
		for i, srv := range cfg.Servers {
			cp := srv
			if len(srv.Command) > 0 {
				cp.Command = append([]string(nil), srv.Command...)
			}
			if len(srv.Env) > 0 {
				cp.Env = append([]string(nil), srv.Env...)
			}
			if len(srv.Tools) > 0 {
				cp.Tools = append([]config.MCPToolOverride(nil), srv.Tools...)
			}
			out.Servers[i] = cp
		}
	}
	return out
}
