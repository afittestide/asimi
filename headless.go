package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/afittestide/asimi/court"
	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/internal/types"
	"github.com/afittestide/asimi/internal/utils"
	"github.com/afittestide/asimi/storage"
	"go.uber.org/fx"
)

// headlessRunWatchdog bounds the whole headless run (e1075): a wedged
// provider (or a stuck court event chain) must surface as a non-zero exit
// instead of hanging the process forever.
const headlessRunWatchdog = 60 * time.Minute

// runHeadlessMode executes a prompt or a webhook event non-interactively
// through one shared headless path: initializes the Court via fx DI, then
// either sends the prompt to the secretary (cli.Prompt) or — when --event
// is given — waits for recovery, arms the matching rituals, and publishes
// the parsed delivery as a webhook event. Returns exit code 0 on success,
// 1 on failure.
func runHeadlessModeImpl() int {
	var eventPayload storage.JSON
	if cli.Event != "" {
		var err error
		eventPayload, err = parseWebhookEvent(cli.Event)
		if err != nil {
			fmt.Fprintf(os.Stderr, "asimi: invalid --event: %v\n", err)
			return 1
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var c *court.Court
	var cfg *Config
	var repoInfo repo.RepoInfo

	app := fx.New(
		fx.NopLogger,
		fx.Provide(
			ProvideLogger,
			ProvideRepoInfo,
			ProvideConfig,
			ProvideStorage,
			ProvideGormDB,
			ProvideScheduler,
			ProvideShellRunner,
			ProvideCourt,
		),
		fx.Populate(&c, &cfg, &repoInfo),
	)

	if err := app.Start(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "asimi: failed to start: %v\n", err)
		return 1
	}
	defer app.Stop(context.Background())

	// Initialize the LLM client (same as TUI's Init → SetContext)
	if err := c.SetContext(ctx, headlessContextParams(&repoInfo)); err != nil {
		fmt.Fprintf(os.Stderr, "asimi: LLM init failed: %v\n", err)
		return 1
	}

	sink := newHeadlessSink(c)
	sink.handsoff = cli.Handsoff
	if eventPayload != nil {
		sink.eventMode = true
	}

	subCtx, cancelSub := context.WithCancel(ctx)
	defer cancelSub()
	events := c.Subscribe(subCtx)
	go sink.drain(events)

	// Signal court_started so event-driven rituals and health checks fire.
	// Published after the sink subscribes so it also receives the
	// notification; the RitualGuard triggers rituals either way.
	c.PublishEvent(c.CourtEdictKey(), storage.EventCourtStarted, storage.JSON{
		"current_version": utils.AsimiVersion,
	})

	// Headless watchdog (e1075): a headless run must never hang forever on a
	// wedged provider request. When the overall budget expires, the sink is
	// finished with a non-zero exit so the process exits instead of blocking
	// forever. Generous by design: a legitimate swift-strike run with
	// landings takes many minutes; the guard exists only against a wedged
	// run, and composes with the per-request provider watchdogs in the
	// Session.
	// joinCtx bounds the ritual join below: a watchdog abort must not be
	// defeated by a wedged ritual goroutine the join is waiting on (e1177).
	joinCtx, cancelJoin := context.WithCancel(ctx)
	defer cancelJoin()
	watchdog := time.AfterFunc(headlessRunWatchdog, func() {
		fmt.Fprintf(os.Stderr, "asimi: headless watchdog fired after %s; aborting\n", headlessRunWatchdog)
		cancelJoin()
		sink.finish(1)
	})
	defer watchdog.Stop()

	if eventPayload == nil {
		// Submit the prompt to the secretary (same as TUI's SubmitPromptMsg path)
		prompt := &court.Prompt{
			Ctx:       ctx,
			Message:   cli.Prompt,
			ChannelID: "secretary",
		}
		if err := c.SubmitPrompt("secretary", prompt); err != nil {
			fmt.Fprintf(os.Stderr, "asimi: failed to submit prompt: %v\n", err)
			return 1
		}
		return sink.waitAndJoin(joinCtx)
	}

	// Event-driven run (--event): feed the event to the court like any
	// other event publisher and wait for every triggered ritual to reach a
	// terminal state.
	if err := c.WaitForRecovery(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "asimi: failed waiting for recovery: %v\n", err)
		return 1
	}

	matched := c.MatchingRituals(storage.EventWebhook, eventPayload)
	if len(matched) == 0 {
		eventType, _ := eventPayload["type"].(string)
		githubDelivery, _ := eventPayload["github_delivery"].(string)
		fmt.Fprintf(sink.out(), "asimi: no ritual matched webhook (type=%q, github_delivery=%q)\n", eventType, githubDelivery)
		// No matched ritual, but court_started may have started one (a
		// project or user rituals.yaml can trigger on it), and the invariant
		// is over the run, not over one exit (edict 1177).
		if err := c.WaitRitualQuiescence(joinCtx); err != nil {
			fmt.Fprintf(sink.errOut(), "asimi: ritual goroutine did not unwind before exit: %v\n", err)
			return 1
		}
		return 0
	}

	sink.armEventRituals(matched)
	c.PublishEvent(c.CourtEdictKey(), storage.EventWebhook, eventPayload)
	return sink.waitAndJoin(joinCtx)
}

// webhookDelivery is the online service's --event shape: a flat delivery
// record whose payload carries the full webhook body.
type webhookDelivery struct {
	Provider   string          `json:"provider"`
	EventType  string          `json:"event_type"`
	DeliveryID string          `json:"delivery_id"`
	ReceivedAt string          `json:"received_at"`
	Payload    json.RawMessage `json:"payload"`
}

// parseWebhookEvent parses the --event flag value (the online service's
// delivery format: {"provider", "event_type", "delivery_id", "received_at",
// "payload"}) into a normalized storage.JSON payload for EventWebhook.
// Validation is strict: a malformed delivery is an error, never a silent
// no-match. The delivery flattens to short, payload-level keys: "type" (from
// event_type), "action" (from payload.action), and "pr" (from
// payload.pull_request.number on pull_request deliveries). Known event types
// map explicitly; unknown events keep today's behavior — never a guess.
func parseWebhookEvent(raw string) (storage.JSON, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if obj == nil {
		return nil, fmt.Errorf("expected a JSON object")
	}

	var d webhookDelivery
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return nil, fmt.Errorf("invalid webhook delivery: %w", err)
	}
	if d.EventType == "" {
		return nil, fmt.Errorf("event_type must not be empty")
	}
	rawPayload, ok := obj["payload"]
	if !ok {
		return nil, fmt.Errorf("payload must be present and a JSON object")
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(rawPayload, &payload); err != nil {
		return nil, fmt.Errorf("payload must be a JSON object: %w", err)
	}
	if payload == nil {
		return nil, fmt.Errorf("payload must be present and a JSON object")
	}

	// Ritual inputs are string-valued, so the payload is re-serialized as a
	// compact JSON string (event_json keeps the verbatim original).
	compact, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize payload: %w", err)
	}

	normalized := storage.JSON{
		"event_json":      raw,
		"type":            d.EventType,
		"github_delivery": d.DeliveryID,
		"provider":        d.Provider,
		"received_at":     d.ReceivedAt,
		"body":            string(compact),
	}

	// Flatten known payload-level keys for the event types that carry them:
	// action, and the PR number on pull_request deliveries.
	if rawAction, ok := payload["action"]; ok {
		var action string
		if err := json.Unmarshal(rawAction, &action); err == nil {
			normalized["action"] = action
		}
	}
	if d.EventType == "pull_request" {
		if rawPR, ok := payload["pull_request"]; ok {
			var prBody struct {
				Number int `json:"number"`
			}
			if err := json.Unmarshal(rawPR, &prBody); err == nil && prBody.Number > 0 {
				normalized["pr"] = strconv.Itoa(prBody.Number)
			}
		}
	}

	return normalized, nil
}

// buildSetContextParams extracts SetContextParams from repo info. Shared by
// both the TUI (TUIModel.setContextParams) and headless mode
// (headlessContextParams) to keep the two paths in sync. The config is not a
// source of scope: project and username are derived from the checkout and the
// OS user (edicts 1005/1006).
func buildSetContextParams(ri *repo.RepoInfo) types.SetContextParams {
	projectRoot := ""
	worktreePath := ""
	branch := ""
	if ri != nil {
		projectRoot = ri.ProjectRoot
		worktreePath = ri.WorktreePath
		branch = ri.Branch
	}
	// Fallback to CWD when repoInfo is unavailable or ProjectRoot is empty
	// (e.g., outside a git repo). The daemon's "." would resolve to its own
	// launch directory, so we must provide an absolute path here.
	if projectRoot == "" {
		if cwd, err := os.Getwd(); err == nil {
			projectRoot = cwd
		}
	}
	// The project slug is derived from the checkout, never from a committed
	// [court] project (edict 1005). The daemon re-derives it anyway; sending it
	// here keeps the two paths consistent. An origin-less ambiguity is logged
	// rather than aborting the handshake — the daemon is the authority and will
	// refuse if it truly cannot resolve.
	project := ""
	if ri != nil {
		project = ri.Slug
	}
	// The handshake username is resolved from the OS user, never from config:
	// a committed [court] username must not choose scope (edict 1006).
	username := ""
	if u, err := user.Current(); err == nil {
		username = u.Username
	}
	if username == "" {
		username = "guest"
		slog.Warn("failed to get current user, running as guest")
	}
	// Determine agent name for ATIF
	atifAgentName := atifAgentName()

	return types.SetContextParams{
		Project:         project,
		Username:        username,
		ProjectRoot:     projectRoot,
		WorktreePath:    worktreePath,
		Branch:          branch,
		APIKeys:         collectAPIKeys(),
		CodexAccountID:  getCodexAccountID(),
		IsolatedHost:    cli.IsolatedHost,
		AtifAgentName:   atifAgentName,
		Provider:        cli.Provider,
		Model:           cli.Model,
		ReasoningEffort: cli.ReasoningEffort,
	}
}

// headlessContextParams builds SetContextParams for headless mode.
func headlessContextParams(ri *repo.RepoInfo) types.SetContextParams {
	return buildSetContextParams(ri)
}

// handsoffSealCourt is the narrow Court seam the handsoff seal pass needs: it
// lists the court-scoped active edicts and grants the Ruler's seal. It exists
// so the pass can be driven by a fake in tests without a live git repo or the
// full Court machinery; *court.Court satisfies it in production.
type handsoffSealCourt interface {
	ListActiveEdicts() ([]storage.ActiveEdict, error)
	GrantRulerSeal(edictID uint, notes string) error
}

// headlessSink receives court events and writes plain text to stdout.
// When handsoff is true, it auto-answers zhengming requests, auto-enacts
// swift-strike rituals, and — once the initial ritual run completes — seals
// every pending-ascension edict and waits for its merge-worktree landing.
// When handsoff is false, zhengming requests are answered interactively:
// each question is printed as a numbered menu and the user selects from stdin.
type headlessSink struct {
	court              *court.Court
	handsoff           bool
	done               chan int
	enactedSet         map[uint]bool // tracks edicts we've already auto-enacted
	pendingSuggestions int           // number of edict suggestions awaiting edict creation
	stdin              io.Reader     // for interactive zhengming prompts
	stdout             io.Writer     // for interactive zhengming menus and ritual output
	stderr             io.Writer     // for error output
	streaming          bool          // true while the LLM is streaming (StreamStart→StreamComplete)
	streamingEdictID   uint          // edict bound to the active stream, 0 when none (from StreamStartMsg)

	// sealCourt is the Court seam used by the handsoff seal pass. Nil for a
	// bare sink with no court (nothing to seal).
	sealCourt handsoffSealCourt
	// landingTimeout bounds how long the handsoff seal pass waits per sealed
	// edict for its terminal landing event. Defaults to handsoffLandingTimeout;
	// overridable so tests can exercise the bound without waiting minutes.
	landingTimeout time.Duration

	// Seal-pass state (handsoff only), guarded by mu. The pass runs once when
	// the initial ritual completes: it seals every pending-ascension edict and
	// waits for their merge-worktree landings before the run exits.
	mu                  sync.Mutex
	eventMode           bool           // true when driven by --event
	eventRitualsArmed   bool           // true once pendingEventRituals is populated
	pendingEventRituals map[string]int // matched ritual name -> remaining count awaiting terminal state
	eventRitualError    bool           // true if any triggered ritual failed in eventMode
	sealPassStarted     bool           // the initial ritual completed and the pass was entered
	sealPassPending     bool           // the pass is still discovering/sealing and must not be exited
	sealPassFailed      bool           // the pass could not enumerate pending edicts
	handsoffSealed      map[uint]bool  // edicts the pass sealed, awaiting a terminal landing event
	handsoffLanded      map[uint]bool  // sealed edicts whose landing reported edict_sealed
	handsoffFailed      map[uint]bool  // sealed edicts whose landing terminally failed or timed out
}

func newHeadlessSink(c *court.Court) *headlessSink {
	s := &headlessSink{
		court:          c,
		handsoff:       true, // default true for backward compat; overridden in runHeadlessMode
		done:           make(chan int, 1),
		enactedSet:     make(map[uint]bool),
		handsoffSealed: make(map[uint]bool),
		handsoffLanded: make(map[uint]bool),
		handsoffFailed: make(map[uint]bool),
		landingTimeout: handsoffLandingTimeout,
		stdin:          os.Stdin,
		stdout:         os.Stdout,
	}
	if c != nil {
		s.sealCourt = c
	}
	return s
}

// drain reads events from the subscription channel and dispatches them.
func (s *headlessSink) drain(events <-chan any) {
	for msg := range events {
		s.handle(msg)
	}
}

// wait blocks until the ritual completes or fails.
func (s *headlessSink) wait() int {
	return <-s.done
}

// waitAndJoin waits for the sink's exit code and then joins the ritual
// goroutines the run started. The sink exits on the terminal ritual message,
// which the runner sends before its deferred per-edict unlock and before the
// goroutine retires — and before any runner-spawned report_failure goroutine
// has finished — so returning on the sink alone can hand the run's HOME back
// while a ritual is still unwinding (edict 1177). The join is bounded by
// joinCtx so the watchdog can still abort a wedged run; a bound that expires
// with a ritual still unwinding is reported and turns a would-be 0 into 1.
func (s *headlessSink) waitAndJoin(joinCtx context.Context) int {
	code := s.wait()
	if s.court != nil {
		if err := s.court.WaitRitualQuiescence(joinCtx); err != nil {
			fmt.Fprintf(s.errOut(), "asimi: ritual goroutine did not unwind before exit: %v\n", err)
			if code == 0 {
				code = 1
			}
		}
	}
	return code
}

// handle processes a single court event message.
func (s *headlessSink) handle(msg any) {
	switch m := msg.(type) {
	case court.StreamChunkMsg:
		if m.Text != "" {
			fmt.Print(m.Text)
		}

	case court.StreamDoneMsg:
		// Secretary finished streaming. If no ritual was enacted (plain
		// chat without edict creation), the session is done. If a ritual
		// is running — whether auto-enacted by the sink or enacted by
		// the secretary via enact_ritual — completion will be signaled
		// by ritual_completed/ritual_failed events.
		// If an edict suggestion is pending auto-approval (async chain:
		// auto-answer → zhengzhang answered → EdictCreated → ritual), the
		// edict creation hasn't landed yet, so wait rather than exit now.
		// maybeFinish keeps this stream-phase exit mutually exclusive with
		// the handsoff seal-pass exit.
		if !s.eventMode && len(s.enactedSet) == 0 && s.pendingSuggestions == 0 {
			s.maybeFinish()
		}

	case court.StreamErrorMsg:
		fmt.Fprintf(s.errOut(), "\nError: %v\n", m.Err)
		if !s.eventMode {
			s.finish(1)
		}

	case court.ZhengmingPendingMsg:
		// No automation may answer a Ruler consent gate (R4, e1138). The
		// auto-answer path (handsoff) must be structurally unable to reach such
		// a gate: refuse loudly and leave it open for the Ruler. This is the
		// headless-in-handsoff hazard, distinct from the 1137 event. The
		// non-handsoff (interactive stdin) path remains available — it is a
		// human answering deliberately, not automation.
		if s.handsoff {
			if m.Kind.IsRulerConsent() {
				s.refuseConsentGate(m)
				return
			}
			// In handsoff mode an edict suggestion is auto-approved. Before
			// answering, surface the proposed edict so the ruler can see it,
			// and register it as pending so StreamDoneMsg doesn't exit before
			// the async edict-creation chain completes.
			if isEdictSuggestion(m) {
				s.printSuggestedEdict(m)
				s.pendingSuggestions++
			}
			s.autoAnswerZhengming(m)
		} else {
			s.interactiveAnswerZhengming(m)
		}

	case tools.EditorRequest:
		// An editor review request (e.g. from new_edict/replace_edict for payloads >500
		// chars) blocks on ResultChan. Headless has no interactive editor, so it
		// cannot honestly claim the content was reviewed. R8 (e1138): print the
		// document in full in every mode — "unchanged" must never be answered
		// for content the user was not shown — then report it un-reviewed.
		fmt.Fprintf(s.stdout, "\n--- Document for review (no editor available; shown in full) ---\n%s\n--- End ---\n", m.Content)
		slog.Info("headless: editor review requested; document printed, reported unchanged (no editor)",
			"filename", m.Filename, "bytes", len(m.Content))
		m.ResultChan <- tools.EditorResult{Content: m.Content, Outcome: tools.EditorUnchanged}
	case court.EventNotificationMsg:
		s.handleEvent(m)

	case court.RitualStepMsg:
		s.handleRitualStep(m)

	case court.RulerRevisionMsg:
		// The Ruler's revision is a decision, not a failure: print the notice
		// without any ✗ marker.
		fmt.Fprintf(s.out(), "  %s %s\n", court.RulerRevisionPrefix, m.Message)

	case court.MinisterInvokingMsg:
		fmt.Printf("\n[%s] ", m.MinisterID)

	case court.MinisterCompletedMsg:
		if m.Error != nil {
			fmt.Printf(" failed: %v\n", m.Error)
		} else {
			fmt.Println(" done")
		}

	case runners.ToolCallSuccessMsg:
		if md, ok := markdownEnvelopeContent(m.Result); ok {
			if md != "" {
				fmt.Printf("\n[%s]\n%s\n", m.ToolName, md)
			}
		} else if m.Result != "" {
			fmt.Printf("\n[%s] %s\n", m.ToolName, m.Result)
		}

	case runners.ToolCallErrorMsg:
		fmt.Printf("\n[%s error] %s\n", m.ToolName, m.Error)

	case runners.ToolCallScheduledMsg:
		// Progress-only signal (the TUI shows a spinner); headless prints
		// the outcome via ToolCallSuccessMsg/ToolCallErrorMsg. Consume at
		// debug level so a swift-strike ritual doesn't flood the log with
		// unhandled-event warnings.
		slog.Debug("headless: tool call scheduled", "tool", m.ToolName)

	case runners.ToolCallExecutingMsg:
		slog.Debug("headless: tool call executing", "tool", m.ToolName)

	case court.StreamStartMsg:
		// Mirror the TUI's streaming-tab tracking: mark the stream active and
		// capture the edict ID for future use. Never warn — this is routine.
		s.streaming = true
		s.streamingEdictID = m.EdictID
		slog.Debug("headless: stream started", "edict_id", m.EdictID)

	case court.StreamCompleteMsg:
		s.streaming = false
		s.streamingEdictID = 0
		slog.Debug("headless: stream completed")

	case court.StreamInterruptedMsg:
		// The session already stopped; just reset streaming state (the
		// partial content was already printed via StreamChunkMsg).
		s.streaming = false
		s.streamingEdictID = 0
		slog.Debug("headless: stream interrupted")

	default:
		// Unhandled message types used to be silently dropped (e.g. the
		// EditorRequest hang before we added its case). Warn so a flapping
		// or missing handler is caught early rather than deadlocking tools.
		slog.Warn("headless: unhandled event", "type", fmt.Sprintf("%T", msg))
	}
}

// handleEvent processes EventNotificationMsg, auto-enacting swift-strike
// when an edict is created (mirrors TUI handsoff behavior).
func (s *headlessSink) handleEvent(msg court.EventNotificationMsg) {
	switch msg.EventType {
	case storage.EventRitualEnacted:
		// Track rituals enacted by the secretary (via enact_ritual tool).
		// This prevents StreamDoneMsg from finishing early while the
		// ritual goroutine is still running. The sink's own auto-enact
		// path (EventEdictCreated → enactSwiftStrike) already adds to
		// enactedSet before publishing this event, so we only add here
		// if not already present.
		edictID := msg.EdictKey.ID
		if edictID != 0 && !s.enactedSet[edictID] {
			s.enactedSet[edictID] = true
		}

	case storage.EventEdictCreated:
		edictID := msg.EdictKey.ID
		if edictID == 0 {
			return
		}
		if s.pendingSuggestions > 0 {
			s.pendingSuggestions--
		}
		if s.enactedSet[edictID] {
			return
		}
		s.enactedSet[edictID] = true
		intent, _ := msg.Payload["intent"].(string)
		if intent == "" {
			intent = "New edict"
		}
		if len(intent) > 60 {
			intent = intent[:57] + "..."
		}
		fmt.Printf("\n[edict %d created] %s\n", edictID, intent)
		if s.handsoff {
			s.enactSwiftStrike(edictID)
		}

	case storage.EventRitualCompleted:
		fmt.Fprintf(s.stdout, "\n[ritual completed for edict %d]\n", msg.EdictKey.ID)
		if !s.eventMode {
			s.onRitualCompleted()
		}

	case storage.EventRitualFailed:
		errMsg, _ := msg.Payload["error"].(string)
		fmt.Fprintf(os.Stderr, "\n[ritual failed for edict %d: %s]\n", msg.EdictKey.ID, errMsg)
		if !s.eventMode {
			s.finish(1)
		}

	case storage.EventEdictSealed:
		fmt.Printf("\n[edict %d sealed — ascended to Heaven]\n", msg.EdictKey.ID)
		s.recordLanding(msg.EdictKey.ID, true)

	case storage.EventWorktreeMergeFailed:
		s.handleMergeFailed(msg)
	}
}

func (s *headlessSink) out() io.Writer {
	if s.stdout != nil {
		return s.stdout
	}
	return os.Stdout
}

func (s *headlessSink) errOut() io.Writer {
	if s.stderr != nil {
		return s.stderr
	}
	return os.Stderr
}

// handleRitualStep processes RitualStepMsg, watching for completion/failure.
func (s *headlessSink) handleRitualStep(msg court.RitualStepMsg) {
	switch msg.Status {
	case "started":
		if msg.StepName == "" {
			fmt.Fprintf(s.out(), "\n[ritual %s started for edict %d]\n", msg.RitualName, msg.EdictID)
		} else if msg.ForkItem != "" {
			fmt.Fprintf(s.out(), "\n  %s [%s]: %s\n", msg.StepName, msg.ForkItem, msg.Message)
		} else if msg.TotalSteps > 1 {
			label := ""
			if msg.RevisionPass {
				label = " (revision pass)"
			}
			fmt.Fprintf(s.out(), "\n  step %d/%d: %s%s\n", msg.StepIndex+1, msg.TotalSteps, msg.StepName, label)
		} else {
			// A single-step ritual is still a pass, so a revision pass label
			// must not depend on there being more than one step.
			label := ""
			if msg.RevisionPass {
				label = " (revision pass)"
			}
			fmt.Fprintf(s.out(), "\n  step: %s%s\n", msg.StepName, label)
		}
	case "info":
		fmt.Fprintln(s.out(), msg.Message)
	case "completed":
		if msg.Message != "" {
			fmt.Fprintf(s.out(), "  ✓ %s\n", msg.Message)
		}
	case "failed":
		text := fmt.Sprintf("  ✗ Failed: %s", msg.StepName)
		if msg.Message != "" {
			text += " - " + msg.Message
		}
		fmt.Fprintln(s.out(), text)
	case "revised":
		// A Ruler revision is a decision, not a failure, and the ✎ notice that
		// settles the scheduled call (RulerRevisionMsg) already printed it: no
		// second line, and certainly no ✗.

	case "ritual_completed":
		fmt.Fprintf(s.out(), "\n[ritual %s completed in %s]\n", msg.RitualName, msg.Message)
		if s.eventMode {
			s.onEventRitualDone(msg.RitualName, msg.EdictID, false)
		} else {
			s.onRitualCompleted()
		}
	case "ritual_failed":
		fmt.Fprintf(s.errOut(), "\n[ritual %s failed: %s]\n", msg.RitualName, msg.Message)
		if s.eventMode {
			s.onEventRitualDone(msg.RitualName, msg.EdictID, true)
		} else {
			s.finish(1)
		}
	}
}

func (s *headlessSink) armEventRituals(names []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingEventRituals = make(map[string]int, len(names))
	for _, name := range names {
		s.pendingEventRituals[name]++
	}
	s.eventRitualsArmed = true
}

func (s *headlessSink) onEventRitualDone(ritualName string, edictID uint, failed bool) {
	s.mu.Lock()
	if !s.eventRitualsArmed || edictID != 0 || s.pendingEventRituals[ritualName] <= 0 {
		s.mu.Unlock()
		return
	}
	if failed {
		s.eventRitualError = true
	}
	s.pendingEventRituals[ritualName]--
	if s.pendingEventRituals[ritualName] == 0 {
		delete(s.pendingEventRituals, ritualName)
	}
	done := len(s.pendingEventRituals) == 0
	exitCode := 0
	if s.eventRitualError {
		exitCode = 1
	}
	s.mu.Unlock()
	if done {
		s.finish(exitCode)
	}
}

// onRitualCompleted is the single funnel for "the initial ritual run
// finished". In handsoff it enters the seal pass (seal every pending-ascension
// edict and wait for its landing) instead of exiting; otherwise it finishes as
// before. The pass runs at most once per run, so a later ritual completion
// cannot restart it.
func (s *headlessSink) onRitualCompleted() {
	if !s.handsoff {
		s.maybeFinish()
		return
	}
	s.mu.Lock()
	if s.sealPassStarted {
		s.mu.Unlock()
		s.maybeFinish()
		return
	}
	s.sealPassStarted = true
	s.sealPassPending = true
	s.mu.Unlock()
	s.sealPendingEdicts()
}

// maybeFinish is the only place the run exits. It refuses while the handsoff
// seal pass is still sealing or while any sealed edict still owes a terminal
// landing event; otherwise it emits the exit code once, derived from the state
// accumulated at that moment (0 unless a landing failed). Being the sole
// sender keeps the stream-phase exit and the seal-pass exit mutually exclusive,
// and a late event cannot downgrade a code already sent: finish keeps the first
// value, and the code is decided from accumulated state at the moment of the
// (only) send.
func (s *headlessSink) maybeFinish() {
	s.mu.Lock()
	pending := s.sealPassPending || s.awaitingLandingLocked() > 0
	code := 0
	if s.sealPassFailed || len(s.handsoffFailed) > 0 {
		code = 1
	}
	s.mu.Unlock()
	if pending {
		return
	}
	s.finish(code)
}

// awaitingLandingLocked counts sealed edicts that have not yet reported a
// terminal landing. Caller holds s.mu.
func (s *headlessSink) awaitingLandingLocked() int {
	return len(s.handsoffSealed) - len(s.handsoffLanded) - len(s.handsoffFailed)
}

// handsoffLandingTimeout is the default per-edict budget for the seal pass to
// wait for a landing. Landings retry through merge-worktree (max_retries: 3)
// and can stall on a live git operation, so an unbounded wait would hang an
// autonomous run forever. Matching the generous host timeouts elsewhere in the
// court, the budget is a few minutes per sealed edict (scaled by the number of
// edicts); on expiry the pass reports the outstanding edicts and exits
// non-zero rather than exiting silently green.
const handsoffLandingTimeout = 5 * time.Minute

// sealPendingEdicts is the handsoff seal pass. It runs once when the initial
// ritual run completes, sweeping *all* edicts in the court's scope that carry
// both the Judge's and the Chancellor's seals and no Ruler's seal (pending
// ascension). Each is granted the Ruler's seal, which publishes
// seal_granted{minister_id: ruler} and triggers the merge-worktree landing;
// the run then waits (bounded by landingTimeout per edict) for those landings
// before exiting, with code 0 only when every selected edict reached
// edict_sealed. ListActiveEdicts already excludes ruler-sealed and cancelled
// edicts, so re-running never double-seals or re-lands anything.
//
// Sealing is synchronous (fast, bounded by the number of pending edicts) and
// registers each edict as awaiting its landing BEFORE granting the seal, so a
// terminal event that races ahead of the bookkeeping is never dropped. Only the
// timeout watchdog runs in a goroutine, so the drain loop keeps handling the
// landing events the pass is waiting on.
func (s *headlessSink) sealPendingEdicts() {
	sealed, err := s.sealableEdicts()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[handsoff] seal pass failed: %v\n", err)
		s.mu.Lock()
		s.sealPassFailed = true
		s.mu.Unlock()
	}

	for _, edictID := range sealed {
		fmt.Printf("[handsoff] sealing edict %d (judge+chancellor present)\n", edictID)
	}

	s.mu.Lock()
	s.sealPassPending = false
	outstanding := s.awaitingLandingLocked() > 0
	s.mu.Unlock()

	// maybeFinish both handles the no-edicts case and releases an edict whose
	// landing event raced ahead of sealing (it is already terminal).
	s.maybeFinish()
	if outstanding {
		go s.watchLandingTimeout()
	}
}

// watchLandingTimeout fails the pass if its sealed edicts never report a
// terminal landing within landingTimeout each (scaled by the edict count).
// Outstanding edicts are reported and counted as failures so an autonomous run
// that left work unlanded exits non-zero.
func (s *headlessSink) watchLandingTimeout() {
	s.mu.Lock()
	timeout := s.landingTimeout
	count := len(s.handsoffSealed)
	s.mu.Unlock()
	if timeout <= 0 {
		timeout = handsoffLandingTimeout
	}
	if count < 1 {
		count = 1
	}
	time.Sleep(timeout * time.Duration(count))

	s.mu.Lock()
	var outstanding []uint
	for id := range s.handsoffSealed {
		if !s.handsoffLanded[id] && !s.handsoffFailed[id] {
			s.handsoffFailed[id] = true
			outstanding = append(outstanding, id)
		}
	}
	s.mu.Unlock()
	if len(outstanding) == 0 {
		return
	}
	sort.Slice(outstanding, func(i, j int) bool { return outstanding[i] < outstanding[j] })
	fmt.Fprintf(os.Stderr, "[handsoff] landing timed out for edicts %v\n", outstanding)
	s.maybeFinish()
}

// sealableEdicts grants the Ruler's seal to every edict the pass must seal and
// returns their IDs: rows from the court's scoped active list that carry both
// the Judge's and the Chancellor's seals. Each edict is registered as awaiting
// its landing before the seal is granted, so an event cannot race ahead of the
// bookkeeping. Rows lacking either seal are half-sealed and left to the normal
// flow; edicts 0/1 (system and court infrastructure) are never sealed. A nil
// court (bare test sink) has nothing to seal.
func (s *headlessSink) sealableEdicts() ([]uint, error) {
	if s.sealCourt == nil {
		return nil, nil
	}
	active, err := s.sealCourt.ListActiveEdicts()
	if err != nil {
		return nil, err
	}
	sealed := make([]uint, 0, len(active))
	for _, e := range active {
		if !e.HasJudgeSeal || !e.HasChancellorSeal {
			continue
		}
		if e.ID <= 1 {
			continue // reserved infrastructure edict
		}
		s.mu.Lock()
		s.handsoffSealed[e.ID] = true
		s.mu.Unlock()
		if err := s.sealCourt.GrantRulerSeal(e.ID, "handsoff auto-seal"); err != nil {
			s.mu.Lock()
			delete(s.handsoffSealed, e.ID)
			s.handsoffFailed[e.ID] = true
			s.mu.Unlock()
			fmt.Fprintf(os.Stderr, "[handsoff] failed to seal edict %d: %v\n", e.ID, err)
			continue
		}
		sealed = append(sealed, e.ID)
	}
	return sealed, nil
}

// recordLanding records a terminal landing event for a sealed edict: ok true
// for edict_sealed, false for a terminal failure. An event for an edict the
// pass did not seal, or a second terminal event for an edict that already has
// one, is ignored idempotently.
func (s *headlessSink) recordLanding(edictID uint, ok bool) {
	s.mu.Lock()
	if !s.handsoffSealed[edictID] || s.handsoffLanded[edictID] || s.handsoffFailed[edictID] {
		s.mu.Unlock()
		return
	}
	if ok {
		s.handsoffLanded[edictID] = true
	} else {
		s.handsoffFailed[edictID] = true
	}
	s.mu.Unlock()
	s.maybeFinish()
}

// handleMergeFailed surfaces a terminal landing failure for an edict the
// handsoff pass sealed, so the run exits non-zero instead of hiding the red.
// The payload's `merged` flag distinguishes a merge that succeeded but whose
// worktree cleanup failed from one that never landed. Events for edicts the
// pass did not seal — including every merge failure when handsoff is off — are
// ignored, so the print never leaks into a non-handsoff run and a second
// terminal event for an already-terminal edict does not print twice.
func (s *headlessSink) handleMergeFailed(msg court.EventNotificationMsg) {
	edictID := msg.EdictKey.ID
	if !s.handsoffAwaitingLanding(edictID) {
		return
	}
	reason, _ := msg.Payload["reason"].(string)
	merged, _ := msg.Payload["merged"].(bool)
	if merged {
		fmt.Fprintf(os.Stderr, "[handsoff] edict %d land failed: %s (landed but cleanup failed)\n", edictID, reason)
	} else {
		fmt.Fprintf(os.Stderr, "[handsoff] edict %d land failed: %s (NOT merged)\n", edictID, reason)
	}
	s.recordLanding(edictID, false)
}

// handsoffAwaitingLanding reports whether the pass sealed edictID and has not
// yet recorded its terminal landing event. Guarded by s.mu.
func (s *headlessSink) handsoffAwaitingLanding(edictID uint) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handsoffSealed[edictID] && !s.handsoffLanded[edictID] && !s.handsoffFailed[edictID]
}

// isEdictSuggestion reports whether a zhengming request is an edict
// suggestion (as created by the new_edict tool). Identity is the gate's kind
// (R6, e1138), never the position of an option: reordering a gate's options
// must not change which class it belongs to.
//
// This predicate governs *printing* and `pendingSuggestions` only — i.e. the
// pre-answer "Suggested New Edict" surface and the StreamDone gate. It does not
// govern whether the gate is answered: the auto-answerer refuses only
// non-auto-answerable kinds, and edict_replacement IS auto-answerable, so a
// replacement is auto-approved in handsoff too. That is pre-existing behaviour
// (the old predicate merely excluded replacements from being *printed*); do not
// read this function as a claim that replacements escape handsoff.
func isEdictSuggestion(msg court.ZhengmingPendingMsg) bool {
	return msg.Kind == storage.ZhengmingKindEdictSuggestion
}

// printSuggestedEdict prints a formatted block showing the proposed edict to
// stdout before the handsoff auto-answer approves it.
func (s *headlessSink) printSuggestedEdict(msg court.ZhengmingPendingMsg) {
	q := msg.Questions[0]
	fmt.Fprintf(s.stdout, "\n📜 Suggested New Edict\n")
	if q.Summary != "" {
		fmt.Fprintf(s.stdout, "%s\n", q.Summary)
	}
	fmt.Fprintf(s.stdout, "%s\n", q.Text)
	fmt.Fprintf(s.stdout, "[handsoff] Approving...\n")
}

// refuseConsentGate reports, loudly, that a Ruler consent gate reached an
// automated answer path and was refused. The gate is left open: only the Ruler
// may answer it. This is the headless-in-handsoff hazard (R4, e1138) — it must
// never be confused with the 1137 incident, which was a human Enter in the TUI.
func (s *headlessSink) refuseConsentGate(msg court.ZhengmingPendingMsg) {
	text := fmt.Sprintf("[headless] REFUSED to auto-answer Ruler consent gate %s (kind=%s): only the Ruler may answer it. The gate remains open.",
		msg.RequestID, msg.Kind)
	fmt.Fprintf(s.errOut(), "\n%s\n", text)
	slog.Warn("headless: refused to auto-answer a Ruler consent gate",
		"request_id", msg.RequestID, "kind", string(msg.Kind), "hazard", "headless-in-handsoff")
}

// autoAnswerZhengming answers with the recommended option (option[0]) for
// each question, mirroring the TUI's handsoff mode.
//
// No automation may answer a Ruler consent gate (R4, e1138), and no answer may
// be given silently: the question and the chosen answer are printed and logged
// before the answer is submitted (R5, e1138). A gate whose kind cannot be
// established is refused rather than guessed — silence plus a decision is not
// allowed, and neither is a guess.
func (s *headlessSink) autoAnswerZhengming(msg court.ZhengmingPendingMsg) {
	// Refuse a non-auto-answerable gate BEFORE any nil-court short-circuit: the
	// refusal must not depend on a usable Court, or a test (or a degraded
	// process) could pass by never reaching the guard (D2, e1138).
	if !msg.Kind.IsAutoAnswerable() {
		s.refuseConsentGate(msg)
		return
	}
	if s.court == nil {
		return
	}
	answers := make([]string, len(msg.Questions))
	for i, q := range msg.Questions {
		if len(q.Options) > 0 {
			answers[i] = q.Options[0]
		}
	}
	answer := strings.Join(answers, "; ")

	// Print the decision to the user's terminal before making it: a silent
	// automatic answer is indistinguishable from the Ruler's own. Guard the
	// index, as the selection loop above does — an optionless question must not
	// panic the automation choke point (R5, e1138).
	for _, q := range msg.Questions {
		if len(q.Options) == 0 {
			continue
		}
		label := q.Summary
		if label == "" {
			label = q.Text
		}
		fmt.Fprintf(s.stdout, "\n[headless] Auto-answering %q with %q\n", label, q.Options[0])
	}
	slog.Info("headless: auto-answering zhengming",
		"request_id", msg.RequestID, "kind", string(msg.Kind), "answer", answer)

	go func() {
		if err := s.court.HandleZhengmingResponse(context.Background(), msg.RequestID, answer); err != nil {
			slog.Error("headless: failed to answer zhengming", "error", err)
		}
	}()
}

// interactiveAnswerZhengming prints each question and reads the user's answer
// from stdin, then submits the answers via HandleZhengmingResponse. A
// deliberate-answer gate asks the same yes/no question the TUI does; any other
// gate keeps its numbered menu. Invalid input re-prompts the same question.
//
// If the input ends before an answer is given (EOF, or a deliberate gate with
// no y/n mapping), that is a dismissal, never an answer: the request is
// retired through Court.DismissZhengming and nothing is submitted.
func (s *headlessSink) interactiveAnswerZhengming(msg court.ZhengmingPendingMsg) {
	if s.court == nil {
		return
	}
	answers := make([]string, len(msg.Questions))
	for i, q := range msg.Questions {
		var (
			answer string
			ok     bool
		)
		if msg.Kind.IsDeliberateAnswer() {
			answer, ok = s.promptDeliberateQuestion(msg.Kind, q)
		} else {
			answer, ok = s.promptQuestion(q)
		}
		if !ok {
			slog.Info("headless: interactive zhengming dismissed", "request_id", msg.RequestID)
			go func() {
				if err := s.court.DismissZhengming(msg.RequestID, "headless: input ended without an answer"); err != nil {
					slog.Error("headless: failed to dismiss zhengming", "error", err)
				}
			}()
			return
		}
		answers[i] = answer
	}
	answer := strings.Join(answers, "; ")
	slog.Info("headless: interactive zhengming answered", "request_id", msg.RequestID, "answer", answer)
	go func() {
		if err := s.court.HandleZhengmingResponse(context.Background(), msg.RequestID, answer); err != nil {
			slog.Error("headless: failed to answer zhengming", "error", err)
		}
	}()
}

// promptDeliberateQuestion asks a deliberate-answer gate the same yes/no
// question the TUI does — no numbered option menu, only a deliberate y or n
// accepted. A bare newline re-prompts: it never answers the gate. It returns
// ok=false when no answer can be read — EOF, or a gate with no y/n mapping —
// which the caller records as a dismissal.
func (s *headlessSink) promptDeliberateQuestion(kind storage.ZhengmingKind, q storage.ZhengmingQuestion) (answer string, ok bool) {
	label := q.Text
	if q.Summary != "" {
		label = q.Summary
	}
	yes, no, yesLabel, noLabel := storage.DeliberateAnswerMapping(kind, q.Options)
	fmt.Fprintf(s.stdout, "\n%s\n", label)
	if yes == "" || no == "" {
		// No y/n mapping exists: y and n are inert, so only ending input
		// remains — and that is a dismissal, not an answer.
		fmt.Fprintf(s.stdout, "this gate cannot be confirmed by y/n — end input (EOF) to dismiss\n")
		return "", false
	}
	for {
		fmt.Fprintf(s.stdout, "%s — type y or n and press Enter (EOF dismisses)\n> ",
			storage.DeliberateChoiceHint(yesLabel, noLabel, ""))

		var input string
		_, err := fmt.Fscanln(s.stdin, &input)
		if err != nil {
			// EOF: no answer can be read; an empty line re-prompts instead.
			if err == io.EOF {
				return "", false
			}
			continue
		}
		switch strings.ToLower(strings.TrimSpace(input)) {
		case "y":
			return yes, true
		case "n":
			return no, true
		}
		fmt.Fprintf(s.stdout, "Invalid answer. Please enter y or n.\n")
	}
}

// promptQuestion prints a numbered menu for a single question and reads
// the user's selection from stdin, re-prompting on invalid input. It returns
// ok=false on end of input (EOF): that is a dismissal, never an answer.
func (s *headlessSink) promptQuestion(q storage.ZhengmingQuestion) (answer string, ok bool) {
	label := q.Text
	if q.Summary != "" {
		label = q.Summary
	}
	fmt.Fprintf(s.stdout, "\n%s\n", label)
	for {
		for j, opt := range q.Options {
			if j > 0 {
				fmt.Fprint(s.stdout, "  ")
			}
			fmt.Fprintf(s.stdout, "%d) %s", j+1, opt)
		}
		fmt.Fprint(s.stdout, "\n> ")

		var input string
		if _, err := fmt.Fscanln(s.stdin, &input); err != nil {
			if err == io.EOF {
				return "", false
			}
			continue
		}

		n, err := strconv.Atoi(input)
		if err != nil || n < 1 || n > len(q.Options) {
			fmt.Fprintf(s.stdout, "Invalid selection. Please enter a number 1-%d.\n", len(q.Options))
			continue
		}
		return q.Options[n-1], true
	}
}

// enactSwiftStrike publishes EventRitualEnacted to trigger the swift-strike
// ritual for the given edict, mirroring the TUI's enactRitualForEdict.
func (s *headlessSink) enactSwiftStrike(edictID uint) {
	if s.court == nil {
		return
	}
	key := s.court.EdictKey(edictID)
	payload := storage.JSON{
		"ritual_name": "swift-strike",
		"edict_id":    edictID,
		"inputs": map[string]interface{}{
			"edict_id": fmt.Sprintf("%d", edictID),
		},
	}
	fmt.Printf("[enacting swift-strike for edict %d]\n", edictID)
	s.court.PublishEvent(key, storage.EventRitualEnacted, payload)
}

// finish sends the exit code to the done channel (once).
func (s *headlessSink) finish(code int) {
	select {
	case s.done <- code:
	default:
	}
}
