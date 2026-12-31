package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/afittestide/asimi/court"
	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/courtapi"
	"github.com/afittestide/asimi/internal/ministers"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/internal/types"
	"github.com/afittestide/asimi/internal/utils"
	"github.com/afittestide/asimi/storage"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/maximhq/bifrost/core/schemas"
)

// TUIModel represents the bubbletea model for the TUI
type TUIModel struct {
	config        *Config
	width, height int
	theme         *Theme // Add theme here

	// UI Components
	status      StatusComponent
	prompts     map[string]*PromptComponent // keyed by tab Target
	tabs        TabManager
	completions CompletionDialog
	commandLine *CommandLineComponent
	modal       *BaseModal

	// UI Flags & State
	Mode                 string // Current UI mode for status display
	showCompletionDialog bool
	completionMode       string // "file" or "command"
	sessionActive        bool
	rawMode              bool // Toggle between chat and raw session view
	updateAvailable      bool // True when a newer version is available
	configCreated        bool // True when config file was created on first run
	onboardingDeclined   bool // True when user declined model selection onboarding

	streamCompleteCallback func(*TUIModel) tea.Cmd // Optional callback to run after stream completes

	// Command registry
	commandRegistry CommandRegistry

	// Application services (passed in, not owned)
	sessionStore *SessionStore
	db           *storage.DB
	scheduler    *runners.CoreToolScheduler
	court        courtapi.Client

	// Court integration
	currentEdictKey storage.EdictKey // Tracks current edict for multi-turn conversations

	// creatingTab is non-zero when restoring a session onto an e<N> tab
	// or a minister's tab. The session is routed to the tab identified by this key
	// instead of switching to the minister's original interactive tab.
	// If pendingPrompt is also set, it is submitted to the minister after restore.
	creatingTab   string
	pendingPrompt string

	// pendingGateDismiss is non-nil while the operator is typing the reason
	// for dismissing one gate from the :gates selection view.
	pendingGateDismiss *GateItem

	// gateAnsweredRequests records requests whose answering dialog was opened
	// from the :gates selection view, so answering them opens the session tab
	// (the Ruler's amendment of 2026-11-17).
	gateAnsweredRequests map[string]bool

	// Prompt history and rollback management
	// sessionPromptHistory stores prompts with snapshots for current session rollback
	sessionPromptHistory          []promptHistoryEntry
	historyCursor                 int
	historySaved                  bool
	historyPendingPrompt          string
	historyPresentSessionSnapshot int
	historyPresentChatSnapshot    int

	// Persistent history stores (survive app restarts)
	persistentPromptHistory  *PromptHistory
	persistentCommandHistory *CommandHistory

	// Waiting indicator state
	waitingForResponse bool
	waitingStart       time.Time

	ctrlCLastPress  time.Time // Time of last Ctrl-C press for double-press detection
	oscFilterActive time.Time // Tracks when we last filtered an OSC/CSI response

	// In-flight `:!` shell command tracking (issues #169/#170): a live
	// command owns a cancellable context so CTRL-C can kill it. At most
	// one interactive `:!` command runs at a time.
	shellCmdCancel context.CancelCauseFunc

	// Host command approval state (FIFO queue of commands awaiting approval)
	pendingHostApprovals []*runners.ApprovalRequestMsg
	// yesNoQueue is the single FIFO queue of every yes/no prompt the command
	// line carries or holds, oldest first — consent gates included. The head is
	// the question the line is showing: a yesNoResponseMsg carries no request
	// id, so it resolves to the head and can never answer a question the
	// Ruler is not looking at. The only difference between entries is the
	// question text and the callback the answer triggers: a gate entry names
	// the Court request it seals, a plain entry carries its handsoff
	// auto-answer. A prompt arriving while another owns the line is queued,
	// never displaced and never dropped. A consent gate is asked on the command
	// line, never in the dialog, so it is deliberately absent from
	// pendingZhengmingByChannel.
	yesNoQueue []yesNoPrompt
	// yesNoInFlight counts yes/no prompts whose answer the line is still
	// working through: the line is showing one, or handsoff has returned its
	// auto-answer. The next queued prompt is revealed only when that answer is
	// handled, never earlier, so one prompt's answer cannot race the next onto
	// the line and be read as its answer. A counter, not a bool: several
	// prompts can be in flight at once and must not clear one another's mark.
	yesNoInFlight int
	// consentAnswerInFlight is set between a consent answer leaving the command
	// line and its AnsweredMsg/AnsweringCancelMsg being handled. The next
	// queued prompt is revealed only by that handler, so the answer that just
	// left the line can never be read as the answer to the gate that replaced
	// it.
	consentAnswerInFlight bool
	// Ritual enactment confirmation state
	pendingRitualEnact *pendingRitualEnact
	// Seal override confirmation state
	pendingSealOverride *pendingSealOverride
	pendingEdictCancel  *pendingEdictCancel
	// Onboarding model selection confirmation state
	pendingOnboarding bool
	// pendingIsolatedHostApproval is set when the YESNO asks the Ruler to
	// approve host execution under --isolated-host.
	pendingIsolatedHostApproval bool
	// trustDialog is the launch-time asset chooser (gh #180 / edict 1036).
	// It is non-nil only while the Ruler is answering it; its answers become
	// the session mandate.
	trustDialog *TrustDialog
	// Handsoff mode: auto-answer YESNO prompts and skip the $EDITOR review
	// (printing the document in full instead). It does NOT auto-answer
	// zhengming gates: handsoff is honoured only when a plain prompt is
	// revealed, and a gate entry is never auto-answered — the Ruler's consent
	// is asked for real.
	handsoff     bool
	isolatedHost bool

	// pendingZhengmingChatRequestID is armed when the Ruler selects "Chat" in
	// a zhengming prompt. The next submitted prompt is delivered as the
	// zhengming answer to this request instead of starting a new turn.
	pendingZhengmingChatRequestID string
	// renderedZhengmingBodies tracks request IDs whose full question text has
	// already been appended to the routed tab's chat viewport.
	renderedZhengmingBodies map[string]bool
	// presentedGates holds the gate message each on-screen prompt is asking
	// about, keyed by request ID. It exists so the tab-copy decision can be
	// RE-MADE when the geometry changes: the "shown whole" verdict is recomputed
	// on every render, so a terminal resize (or a tab re-activation) can turn a
	// fitting document into a windowed one after the fact. Without the message
	// there is nothing to reconcile against, and the prompt ends up promising a
	// tab copy that was never written (R5, e1146).
	presentedGates map[string]court.ZhengmingPendingMsg
	// gateTabByRequest remembers which tab a gate was routed to, so reconcile
	// writes the copy into the chat that owns it rather than whichever tab
	// happens to be active when the resize arrives.
	gateTabByRequest map[string]string
	// pendingZhengmingByChannel maps a zhengming request's routing channel
	// (e.g. a ritual tab "e892") to the request IDs awaiting an answer on it.
	// It is a list, not a single ID: a second request on the same channel must
	// not erase the first, or the Ruler loses a gate it was never shown.
	pendingZhengmingByChannel map[string][]string
	// Pending API key input: set when user selects a login_required non-OpenAI provider
	pendingAPIKeyProvider string
	// Pending model name entry: set when user selects a manual_entry model
	pendingModelNameProvider string
	// Pending raw "provider/model" entry: set when the ruler picks the pinned
	// "Type a model name…" row.
	pendingModelNameRaw bool
	repoInfo            *repo.RepoInfo

	// Debounced render tick: prevents stacking multiple 50ms tick commands
	renderTickPending bool
	// lastFlushCost is the wall time the last chatRenderTickMsg flush took.
	// maybeScheduleRenderTick paces the next tick off it so a flush never
	// occupies most of the interval it is scheduled on (edict 1189).
	lastFlushCost time.Duration

	// Progressive session resume state. On sessionSelectedMsg the full chat
	// rebuild is spread across resumeRebuildBatchMsg ticks (a few messages per
	// tick) so the UI stays responsive. The cursor over the prepared display
	// messages is kept here; the final batch flushes dirty chats and submits
	// the pending prompt exactly as the old synchronous path did.
	resumeRebuildMessages []ChatMessage
	resumeRebuildCursor   int
	resumeRebuildSession  *court.Session
	resumeRebuildActive   bool

	// Connection drop recovery state. When the transport drops during an
	// active stream, each streaming tab's prompt is saved here for
	// auto-retry after reconnect.
	connDropPendingRetry map[string]pendingRetry

	// streamingLings tracks, per channel, the ling ids whose streams are still
	// in flight. Several lings of one edict share the "e<N>" tab, so a single
	// tab-level Streaming flag cannot tell whether the whole tab is done: the
	// first ling's StreamCompleteMsg must not stop the tab (dropping the other
	// lings' chunks) nor finalize their blocks.
	streamingLings map[string]map[string]bool

	// tabExecutionIDs records, per channel, the ritual execution the tab is
	// currently streaming (from RitualStepMsg.ExecutionID). It lets a terminal
	// event replayed by daemon startup recovery for a stale/sealed edict be
	// told apart from the execution on the tab it lands on, so recovery never
	// renders as the result of the retried prompt (incident 6c763d82ec035aa6).
	tabExecutionIDs map[string]string
}

// pendingRetry stores the prompt text and context files from a stream
// that was in-flight when the connection dropped, so the TUI can
// re-submit it after reconnect.
type pendingRetry struct {
	prompt       string
	contextFiles map[string]string
}

// retryDisposition is the verdict on whether a saved prompt may be retried
// after reconnect.
type retryDisposition int

const (
	retryAllowed retryDisposition = iota
	retryDaemonRestarted
)

// classifyRetry decides whether in-flight prompts may be retried on the fresh
// connection. A transient socket drop keeps the same server process, which
// still owns the ritual, so the saved prompts are resubmitted (today's
// behaviour). A reconnect that lands on a different instance — or on a server
// that will not identify itself after having identified a different one — means
// the daemon restarted and lost all in-flight state: the tab's stream is dead
// and resubmitting would produce a phantom result (incident 6c763d82ec035aa6).
func classifyRetry(courtClient courtapi.Client) retryDisposition {
	oracle, ok := courtClient.(sessionOracle)
	if !ok {
		// No process identity available (e.g. LoopbackCourt, in-process
		// Court): no restart can be distinguished, so keep retrying.
		return retryAllowed
	}
	instanceID, restarted := oracle.SessionInfo()
	if restarted {
		return retryDaemonRestarted
	}
	if instanceID == "" {
		// The server never identified itself, so liveness cannot be asserted.
		// Blindly retrying is exactly the defect: report the restart honestly.
		slog.Warn("tui: reconnect with unknown daemon instance; not retrying")
		return retryDaemonRestarted
	}
	return retryAllowed
}

// prompt returns the PromptComponent for the active tab, creating one if needed.
func (m *TUIModel) prompt() *PromptComponent {
	target := m.tabs.ActiveTab().Target
	p, ok := m.prompts[target]
	if !ok {
		np := NewPromptComponent(m.width, 5)
		if m.config != nil && m.config.UI.PromptExpandedHeight > 0 {
			np.SetExpandedHeight(m.config.UI.PromptExpandedHeight)
		}
		p = &np
		m.prompts[target] = p
	}
	return p
}

// addTab creates a new tab if one doesn't already exist for target,
// then calls onReady(tab) to handle post-creation behavior.
// Idempotent: if the tab already exists, onReady is not called.
func (m *TUIModel) addTab(label string, tabType TabType, target string, onReady func(tab *Tab) tea.Cmd) tea.Cmd {
	if m.tabs.TabByTarget(target) != nil {
		return nil
	}
	m.tabs.Add(label, tabType, target)
	tab := m.tabs.TabByTarget(target)
	if onReady != nil {
		return onReady(tab)
	}
	return nil
}

type promptHistoryEntry struct {
	Prompt          string
	SessionSnapshot int
	ChatSnapshot    int
}

type tickMsg struct{}

// connectionLostMsg is sent when the underlying RPC connection drops.
// The TUI uses it to detect mid-stream drops and trigger auto-retry.
type connectionLostMsg struct{}

// connectionRestoredMsg is sent after the RPC connection is re-established
// following a drop. The TUI uses it to re-submit pending prompts.
type connectionRestoredMsg struct{}

// connectionReconnectFailedMsg is sent when the connection drops and the
// ReconnectingClient fails to reconnect within the timeout window.
type connectionReconnectFailedMsg struct{}

// chatRenderTickMsg is produced by a debounce tick to flush dirty chat content.
// Only one tick is pending at a time (guarded by TUIModel.renderTickPending).
type chatRenderTickMsg struct{}

// resumeRebuildBatchMsg is produced by a tea.Tick while progressively rebuilding
// a resumed session's chat history. It carries the prepared display messages and
// the current index cursor so each tick appends a small batch without blocking
// the TUI update loop.
type resumeRebuildBatchMsg struct {
	messages []ChatMessage
	cursor   int
}

type shellCommandResultMsg struct {
	command  string
	output   string
	exitCode string
	err      error
	// target is the submitting tab's Target, captured when the `:!` command
	// was submitted. The result is rendered on that tab even if the Ruler
	// switched tabs while the command ran — a completed command must never
	// straddle two tabs.
	target string
}

// commandTimerTickMsg re-renders the status bar while a shell command is in
// flight so its stopwatch advances at the configured interval.
type commandTimerTickMsg struct{}

// editorResultMsg is sent after tea.ExecProcess finishes running the editor.
// OrigBytes is the pre-edit content: the outcome is decided by comparing it to
// what the editor left on disk, never by file mtime.
type editorResultMsg struct {
	ResultChan chan tools.EditorResult
	TmpPath    string
	OrigBytes  []byte
	Err        error
}

// pendingRitualEnact tracks state when waiting for Ruler confirmation to enact swift-strike
type pendingRitualEnact struct {
	edictID uint
	intent  string
}

// pendingSealOverride tracks state when waiting for Ruler confirmation to seal without prerequisites
type pendingSealOverride struct {
	edictID uint
	notes   string
}

// pendingEdictCancel tracks state when waiting for Ruler confirmation to cancel an edict
type pendingEdictCancel struct {
	edictID uint
}

// showEdictDashboardMsg requests showing the edict dashboard view
type showEdictDashboardMsg struct {
	content string
}

// peekPendingHostApproval returns the head of the approval queue, or nil.
func (m *TUIModel) peekPendingHostApproval() *runners.ApprovalRequestMsg {
	if len(m.pendingHostApprovals) == 0 {
		return nil
	}
	return m.pendingHostApprovals[0]
}

// popPendingHostApproval removes and returns the head of the approval queue.
func (m *TUIModel) popPendingHostApproval() *runners.ApprovalRequestMsg {
	pending := m.peekPendingHostApproval()
	if pending != nil {
		m.pendingHostApprovals = m.pendingHostApprovals[1:]
	}
	return pending
}

// yesNoPrompt is one entry in the yes/no queue. The only difference between
// entries is the question text and the callback the answer triggers: a gate
// entry (requestID != "") routes the answer to the Court as intent approval
// or its dismissal; a plain entry dispatches to handleYesNoResponse's state
// machine and carries its handsoff auto-answer.
type yesNoPrompt struct {
	question   string
	autoAnswer bool
	requestID  string // "" for a plain prompt; the Court request a gate seals
	edictID    uint
}

// pendingGateCount reports how many consent gates await an answer behind the
// one the command line is showing. A consent gate is a Ruler request even
// though it is never a dialog, so the "more requests" toast must count it.
func (m *TUIModel) pendingGateCount() int {
	n := 0
	for _, p := range m.yesNoQueue {
		if p.requestID != "" {
			n++
		}
	}
	if m.showingGate() {
		return n - 1
	}
	return n
}

// showingGate reports whether the question the command line is showing right
// now is a consent gate.
func (m *TUIModel) showingGate() bool {
	return len(m.yesNoQueue) > 0 && m.yesNoQueue[0].requestID != "" &&
		m.yesNoInFlight == 0 &&
		m.commandLine != nil && m.commandLine.IsInYesNoMode()
}

// gateOwnsAnswer reports whether the queue head is a consent gate that owns
// the answer slot: the line is showing it, or its answer has left the line
// (esc or enter exits yes/no mode before the answer message arrives) and is
// on its way to the handler that retires it. A gate queued behind a plain
// prompt whose answer is in flight does not own the slot, so that answer can
// never be read as consent for it.
func (m *TUIModel) gateOwnsAnswer() bool {
	return len(m.yesNoQueue) > 0 && m.yesNoQueue[0].requestID != "" &&
		m.yesNoInFlight == 0 && !m.consentAnswerInFlight
}

// commandLineIdle reports whether the command line is free to carry a yes/no
// question: idle in the component's own sense and not inside a TUI mode that
// owns the keyboard.
func (m *TUIModel) commandLineIdle() bool {
	if m.commandLine == nil || !m.commandLine.IsIdle() {
		return false
	}
	switch m.Mode {
	case "help", "models", "resume", "select", "scroll", "learning", "replace":
		return false
	}
	return true
}

// enqueueConsentGate records an intent-approval gate in the yes/no queue and
// shows it if the head may be shown now.
func (m *TUIModel) enqueueConsentGate(msg court.ZhengmingPendingMsg) tea.Cmd {
	if msg.RequestID == "" {
		return nil
	}
	if m.showingGate() && m.yesNoQueue[0].requestID == msg.RequestID {
		return nil
	}
	for _, p := range m.yesNoQueue {
		if p.requestID == msg.RequestID {
			return nil
		}
	}
	m.yesNoQueue = append(m.yesNoQueue, yesNoPrompt{
		question:  fmt.Sprintf("Seal edict %d's intent?", msg.EdictKey.ID),
		requestID: msg.RequestID,
		edictID:   msg.EdictKey.ID,
	})
	return m.showNextYesNo()
}

// showNextYesNo puts the queue head on the command line when the line is
// free, and otherwise leaves it held. The two entries differ only in how
// their answer is triggered: a plain prompt is auto-answered under handsoff
// without touching the line, while a gate entry is never auto-answered — the
// Ruler's consent is asked for real, and only once every answer in flight has
// been handled.
func (m *TUIModel) showNextYesNo() tea.Cmd {
	if m.commandLine == nil || len(m.yesNoQueue) == 0 {
		return nil
	}
	next := m.yesNoQueue[0]
	if next.requestID != "" {
		// A gate takes the line only when it is idle and no answer is still
		// being handled, or the answer that just left the line could be read
		// as consent for it.
		if m.yesNoInFlight > 0 || m.consentAnswerInFlight || !m.commandLineIdle() {
			return nil
		}
		return m.commandLine.EnterYesNoMode(next.question)
	}
	// A plain prompt under handsoff needs no line: its answer fires as soon
	// as it reaches the head, even while another plain answer is in flight.
	if m.handsoff {
		m.yesNoQueue = m.yesNoQueue[1:]
		m.yesNoInFlight++
		slog.Info("handsoff: auto-answering yesno", "question", next.question, "answer", next.autoAnswer)
		return func() tea.Msg { return yesNoResponseMsg{answer: next.autoAnswer} }
	}
	// An answer still in flight owns the line: never race the next prompt's
	// question onto it. A line left in yes/no mode with nothing in flight
	// holds only a stale question, so the head may take it; any other mode
	// owns the keyboard and is waited out.
	if m.yesNoInFlight > 0 || (!m.commandLineIdle() && !m.commandLine.IsInYesNoMode()) {
		return nil
	}
	m.yesNoQueue = m.yesNoQueue[1:]
	m.yesNoInFlight++
	return m.commandLine.EnterYesNoMode(next.question)
}

// sweepRetiredGates drops consent gates the Court no longer holds as
// pending — retired by a reconnect triage pass before the Ruler answered. A
// gate that is gone from the Court must never be asked or answered: its queue
// entry, its resume mark and its showing state all go, and the next queued
// prompt takes the line if it was the one showing.
func (m *TUIModel) sweepRetiredGates() tea.Cmd {
	if m.court == nil || len(m.yesNoQueue) == 0 {
		return nil
	}
	showingRetired := false
	for _, p := range append([]yesNoPrompt(nil), m.yesNoQueue...) {
		if p.requestID == "" {
			continue
		}
		req, err := m.court.GetZhengming(p.requestID)
		// An unreadable Court is not evidence of retirement: keep the gate
		// rather than guess, and let the Ruler answer or dismiss it.
		if err != nil || req.Status == storage.ZhengmingPending {
			continue
		}
		if m.showingGate() && m.yesNoQueue[0].requestID == p.requestID {
			showingRetired = true
		}
		delete(m.gateAnsweredRequests, p.requestID)
		m.retireAnsweredGate(p.requestID)
	}
	if showingRetired && m.commandLine != nil && m.commandLine.IsInYesNoMode() {
		return tea.Batch(m.commandLine.ExitYesNoMode(), m.showNextYesNo())
	}
	return m.showNextYesNo()
}

// removeGate forgets requestID in the yes/no queue without deciding what to
// show next.
func (m *TUIModel) removeGate(requestID string) {
	for i, p := range m.yesNoQueue {
		if p.requestID == requestID {
			m.yesNoQueue = append(m.yesNoQueue[:i], m.yesNoQueue[i+1:]...)
			break
		}
	}
}

// answerGate routes a command-line yes/no answer to the gate that is showing.
// The line carries no request id, so the queue head is the only gate the
// answer can belong to; the outcome then travels as AnsweredMsg or
// AnsweringCancelMsg so cleanup, resume and the edict-action guard come from
// the one handler.
func (m *TUIModel) answerGate(msg yesNoResponseMsg) tea.Cmd {
	if !m.gateOwnsAnswer() {
		return nil
	}
	gate := m.yesNoQueue[0]
	// The gate leaves the queue now; the next one is shown by the AnsweredMsg
	// or AnsweringCancelMsg handler, so the answer that just left the line can
	// never be delivered to the gate that replaces it.
	m.consentAnswerInFlight = true
	m.removeGate(gate.requestID)
	if msg.dismissed {
		// A dismissal is never an answer: no seal, no cancellation and no
		// session resume — the edict stays untouched (client-contract §5.3).
		delete(m.gateAnsweredRequests, gate.requestID)
		return func() tea.Msg { return AnsweringCancelMsg{RequestID: gate.requestID} }
	}
	answers := []string{tools.AnswerCancelEdict}
	if msg.answer {
		answers = []string{tools.AnswerApproveIntent}
	}
	return func() tea.Msg { return AnsweredMsg{RequestID: gate.requestID, Answers: answers} }
}

// enterYesNoOrAuto enqueues a plain yes/no prompt and reveals it when it
// reaches the head of the queue. When handsoff is on, the prompt is
// auto-answered with the given answer via a yesNoResponseMsg instead of being
// asked. While another prompt owns the line the question is queued behind it:
// one prompt's answer must never be read as the answer to another.
func (m *TUIModel) enterYesNoOrAuto(question string, autoAnswer bool) tea.Cmd {
	m.yesNoQueue = append(m.yesNoQueue, yesNoPrompt{question: question, autoAnswer: autoAnswer})
	return m.showNextYesNo()
}

// NewTUIModel creates a new TUI model
// NewTUIModelWithStores creates a new TUI model with provided stores (for fx injection)
func NewTUIModel(cfg *Config, repoInfo *repo.RepoInfo, promptHistory *PromptHistory, commandHistory *CommandHistory, sessionStore *SessionStore, db *storage.DB, scheduler *runners.CoreToolScheduler, courtClient courtapi.Client) *TUIModel {

	registry := NewCommandRegistry()
	theme := NewTheme()

	// keyed by tab Target
	prompts := map[string]*PromptComponent{}

	// Create status component and set repo info
	status := NewStatusComponent(80)
	status.SetRepoInfo(repoInfo)

	markdownEnabled := false
	if cfg != nil {
		markdownEnabled = cfg.UI.MarkdownEnabled
	}

	model := &TUIModel{
		config: cfg,
		theme:  theme,

		repoInfo: repoInfo,
		// Initialize components
		status:      status,
		prompts:     prompts,
		completions: NewCompletionDialog(),
		commandLine: NewCommandLineComponent(),
		modal:       nil,

		// UI Flags
		Mode:                 ViModeInsert, // Start in insert mode
		showCompletionDialog: false,
		completionMode:       "",
		sessionActive:        false,
		rawMode:              false,
		configCreated:        config.ConfigCreated, // Set from global flag

		// Command registry
		commandRegistry: registry,

		// Application services (injected)
		sessionStore:             sessionStore,
		db:                       db,
		scheduler:                scheduler,
		court:                    courtClient,
		waitingForResponse:       false,
		persistentPromptHistory:  promptHistory,
		persistentCommandHistory: commandHistory,
		connDropPendingRetry:     make(map[string]pendingRetry),
		tabExecutionIDs:          make(map[string]string),
		handsoff:                 cli.Handsoff,
		isolatedHost:             cli.IsolatedHost,
	}

	// Initialize tab system with default tabs built from minister defs
	projectDir := ""
	if repoInfo != nil {
		projectDir = repoInfo.ProjectRoot
	}
	ms, err := ministers.LoadAllMinisters(projectDir)
	if err != nil {
		slog.Warn("failed to load minister ms for tabs, using builtins", "error", err)
		ms, _ = ministers.LoadMinisters()
	}
	model.tabs = NewTabManager(80, 18, markdownEnabled, func() string { return model.Mode }, ms)
	// Wire loadSessionFn so :resume reuses the shared session store
	model.tabs.SetLoadSessionFn(func(sessionID string) tea.Cmd {
		return model.tabs.Content().resume.LoadSession(sessionID, model.sessionStore)
	})
	// Wire welcome screen notification callbacks
	model.tabs.getUpdateAvail = func() bool { return model.updateAvailable }
	model.tabs.getConfigCreated = func() bool { return model.configCreated }
	// Set up tab switch callback to update the status bar for the new tab
	model.tabs.onTabSwitch = func() {
		if state, ok := model.currentSessionState(); ok {
			model.status.ContextPercent = state.ContextUsagePercent
		} else {
			// No active session for this tab - context usage is 0%
			model.status.ContextPercent = 0
		}
		// Sync waiting/stopwatch state from the active tab's streaming flag
		if tab := model.tabs.ActiveTab(); tab != nil && tab.Streaming {
			model.status.StartWaiting()
			model.waitingForResponse = true
			model.waitingStart = time.Now()
		} else {
			model.status.StopWaiting()
			model.status.ResetStreamRate()
			model.waitingForResponse = false
		}
	}

	// Set initial status info - show disconnected state initially
	model.status.SetProvider(cfg.LLM.Provider, cfg.LLM.Model, false)
	model.initHistory()

	return model
}

// initHistory resets prompt history bookkeeping to its initial state and loads persistent history
func (m *TUIModel) initHistory() {
	m.sessionPromptHistory = make([]promptHistoryEntry, 0)
	m.historyCursor = 0
	m.historySaved = false
	m.historyPendingPrompt = ""
	m.historyPresentSessionSnapshot = 0
	m.historyPresentChatSnapshot = 0

	// Load persistent prompt history from disk
	if m.persistentPromptHistory != nil {
		entries, err := m.persistentPromptHistory.Load()
		if err != nil {
			slog.Warn("failed to load prompt history", "error", err)
		} else {
			// Convert persistent entries to in-memory format
			// Note: SessionSnapshot and ChatSnapshot are set to 0 for loaded entries
			// as they're only meaningful for the current session
			for _, entry := range entries {
				m.sessionPromptHistory = append(m.sessionPromptHistory, promptHistoryEntry{
					Prompt:          entry.Content,
					SessionSnapshot: 0,
					ChatSnapshot:    0,
				})
			}
			m.historyCursor = len(m.sessionPromptHistory)
			slog.Debug("loaded prompt history", "count", len(entries))
		}
	}

	// Load persistent command history from disk
	if m.persistentCommandHistory != nil {
		entries, err := m.persistentCommandHistory.Load()
		if err != nil {
			slog.Warn("failed to load command history", "error", err)
		} else {
			m.commandLine.LoadHistory(entries)
			slog.Debug("loaded command history", "count", len(entries))
		}
	}
}

// getCurrentSession returns the current court session based on active tab's target minister.
func (m *TUIModel) getCurrentSession() *court.Session {
	if m.court == nil {
		return nil
	}
	tab := m.tabs.ActiveTab()
	minister := m.court.GetMinister(string(tab.Type))
	if minister == nil {
		return nil
	}
	return minister.GetSession(tab.Target)
}

// currentTabTarget returns the target identifier of the active tab, or "".
func (m *TUIModel) currentTabTarget() string {
	if m.tabs.ActiveTab() == nil {
		return ""
	}
	return m.tabs.ActiveTab().Target
}

// currentSessionState returns a snapshot of the active tab's session.
// The bool reports whether a session actually exists for that tab.
func (m *TUIModel) currentSessionState() (court.SessionState, bool) {
	if m.court == nil {
		return court.SessionState{}, false
	}
	target := m.currentTabTarget()
	if target == "" {
		return court.SessionState{}, false
	}
	state := m.court.SessionState(target)
	return state, state.Exists
}

// autoCompactIfNeeded triggers a synchronous compaction pass when free
// context tokens drop below 10% and the conversation has more than two
// messages. Chat status messages are written directly to the active chat.
func (m *TUIModel) autoCompactIfNeeded(state court.SessionState) {
	info := state.ContextInfo
	threshold := float64(info.TotalTokens) * 0.10
	if float64(info.FreeTokens) >= threshold || state.MessageCount <= 2 {
		return
	}
	slog.Info("auto-compacting conversation", "free_tokens", info.FreeTokens, "threshold", threshold)
	m.tabs.Content().Chat.AddMessage("🗜️  Auto-compacting conversation history (low on context)...")

	ctx := context.Background()
	if _, err := m.court.CompactSession(ctx, m.currentTabTarget(), compactPrompt); err != nil {
		slog.Warn("auto-compaction failed", "error", err)
		m.tabs.Content().Chat.AddMessage(fmt.Sprintf("⚠️  Auto-compaction failed: %v", err))
		return
	}
	newState, ok := m.currentSessionState()
	if !ok {
		return
	}
	newInfo := newState.ContextInfo
	m.tabs.Content().Chat.AddMessage(fmt.Sprintf("✅ Conversation compacted! Context usage: %s/%s tokens (%.1f%%)",
		formatTokenCount(newInfo.UsedTokens),
		formatTokenCount(newInfo.TotalTokens),
		percentage(newInfo.UsedTokens, newInfo.TotalTokens)))
	slog.Info("auto-compaction completed", "old_used", info.UsedTokens, "new_used", newInfo.UsedTokens, "saved", info.UsedTokens-newInfo.UsedTokens)
}

// SetSession configures the Court with an LLM model from a session.
func (m *TUIModel) SetSession(session *court.Session) {
	if session != nil {
		m.status.SetProvider(m.config.LLM.Provider, m.config.LLM.Model, true)
		if m.court != nil {
			model := session.GetModel()
			if model != nil {
				cfg := &court.SessionConfig{
					LLM: config.LLMConfig{
						MaxTurns:          m.config.LLM.MaxTurns,
						MaxThinkingTokens: m.config.LLM.MaxThinkingTokens,
						Provider:          m.config.LLM.Provider,
						Model:             m.config.LLM.Model,
					},
				}
				repoInfo := repo.RepoInfo{
					ProjectRoot: func() string {
						if m.repoInfo != nil {
							return m.repoInfo.ProjectRoot
						}
						return ""
					}(),
					// Preserve the authoritative gitless-ground detection —
					// a zeroed HasVCS would make the RitualRunner treat a
					// real git repository as gitless.
					HasVCS: func() bool {
						if m.repoInfo != nil {
							return m.repoInfo.HasVCS
						}
						return false
					}(),
				}
				m.court.ConfigureModel(model, cfg, repoInfo)
			}
		}
	} else {
		m.status.SetProvider(m.config.LLM.Provider, m.config.LLM.Model, false)
	}
}

// switchModel asks the Court to rebuild its Bifrost client with the
// current config. In daemon mode this happens over the wire; in
// single-process mode it happens inline.
func (m *TUIModel) switchModel() tea.Cmd {
	return func() tea.Msg {
		if m.court == nil {
			return llmInitErrorMsg{err: fmt.Errorf("court not initialised")}
		}
		// If using OpenAI OAuth credentials, check if the token needs refresh
		if m.config.LLM.Provider == "openai" {
			if key, err := GetAPIKeyFromKeyring("openai"); err == nil && key != "" {
				if cred, ok := parseCodexOAuthCredential(key); ok {
					if time.Now().Unix() >= cred.ExpiresAt {
						refreshed, err := refreshCodexToken()
						if err != nil {
							slog.Warn("failed to refresh Codex token during model switch", "error", err)
						} else {
							m.config.LLM.APIKey = refreshed
						}
					} else {
						m.config.LLM.APIKey = cred.AccessToken
					}
				}
			}
		}
		slog.Info("switching LLM model", "provider", m.config.LLM.Provider, "model", m.config.LLM.Model)
		if err := m.court.SetContext(context.Background(), m.setContextParams()); err != nil {
			return llmInitErrorMsg{err: err}
		}
		slog.Info("LLM model switched successfully")
		return llmInitSuccessMsg{fromSwitch: true}
	}
}

// setContextParams builds the params for a SetContext call from the TUI's
// current state. APIKeys is always populated from environment variables
// so that daemon mode receives the keys on every call (e.g., model switch).
func (m *TUIModel) setContextParams() types.SetContextParams {
	return buildSetContextParams(m.repoInfo)
}

// collectAPIKeys gathers API keys from environment variables and the OS keyring
// for all supported providers. Environment variables take precedence over keyring.
// This runs in the TUI process and passes keys to the daemon via SetContext,
// since the daemon no longer reads env vars directly.
//
// Uses convention: PROVIDER_API_KEY for env vars, with special cases for
// googleai (GEMINI_API_KEY / GOOGLE_API_KEY) and bedrock (AWS credential pair).
// The map uses Bifrost provider strings ("gemini" for Google AI).
func collectAPIKeys() map[string]string {
	keys := make(map[string]string)

	// Collect keys for all standard providers using convention-based env vars
	for _, sp := range schemas.StandardProviders {
		bifrostProvider := string(sp)
		asimiProvider := bifrostProviderToAsimi(bifrostProvider)
		envVar := providerEnvVar(asimiProvider)

		// Bedrock uses AWS credential pairs, not single API keys
		if bifrostProvider == "bedrock" {
			continue
		}
		// Vertex uses gcloud ADC, not a single API key
		if bifrostProvider == "vertex" {
			continue
		}
		// Ollama is keyless
		if bifrostProvider == "ollama" {
			continue
		}

		// Google AI: check both GEMINI_API_KEY and GOOGLE_API_KEY
		if asimiProvider == "googleai" {
			key := os.Getenv("GEMINI_API_KEY")
			if key == "" {
				key = os.Getenv("GOOGLE_API_KEY")
			}
			if key == "" {
				if krKey, err := GetAPIKeyFromKeyring("googleai"); err == nil {
					key = krKey
				}
			}
			if key != "" {
				keys["gemini"] = key
			}
			continue
		}

		// Standard convention: env var first, then keyring
		key := os.Getenv(envVar)
		if key == "" {
			if krKey, err := GetAPIKeyFromKeyring(asimiProvider); err == nil && krKey != "" {
				key = krKey
			}
		}

		if key != "" {
			// OpenAI: if the keyring value is a JSON OAuth credential, extract
			// just the access token. The account ID is handled separately
			// via getCodexAccountID().
			if asimiProvider == "openai" {
				if cred, ok := parseCodexOAuthCredential(key); ok {
					keys["openai"] = cred.AccessToken
				} else {
					keys["openai"] = key
				}
			} else {
				keys[bifrostProvider] = key
			}
		}
	}

	// AWS credentials for Bedrock
	court.AWSKeysFromEnv(keys)

	// gcloud credentials for Vertex AI (Application Default Credentials).
	// The project falls back to gcloud's active config so a user who only ran
	// `gcloud auth application-default login` still gets a usable vertex key.
	if key := utils.GCloudProject(); key != "" {
		keys["GOOGLE_CLOUD_PROJECT"] = key
	}
	if key := os.Getenv("GOOGLE_CLOUD_REGION"); key != "" {
		keys["GOOGLE_CLOUD_REGION"] = key
	}
	if key := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"); key != "" {
		keys["GOOGLE_APPLICATION_CREDENTIALS"] = key
	}

	return keys
}

// getCodexAccountID extracts the Codex account ID from the OpenAI keyring
// credential if it's an OAuth JSON blob. Returns empty string for plain API keys.
func getCodexAccountID() string {
	// Env var API key takes precedence — no account ID for plain keys
	if os.Getenv("OPENAI_API_KEY") != "" {
		return ""
	}
	raw, err := GetAPIKeyFromKeyring("openai")
	if err != nil || raw == "" {
		return ""
	}
	if cred, ok := parseCodexOAuthCredential(raw); ok {
		return cred.AccountID
	}
	return ""
}

func (m *TUIModel) saveSession() {
	if m.sessionStore == nil || !m.config.Session.Enabled || !m.config.Session.AutoSave {
		return
	}
	if m.court == nil {
		return
	}

	tab := m.tabs.ActiveTab()
	if tab == nil {
		return
	}

	minister := m.court.GetMinister(string(tab.Type))
	if minister == nil {
		return
	}

	session := minister.GetSession(tab.Target)
	if session == nil {
		return
	}

	m.sessionStore.SaveSession(session)
	slog.Debug("session auto-saved", "tab", tab.Target)
}

// shutdown performs graceful shutdown of the TUI, ensuring all pending saves complete
func (m *TUIModel) shutdown() {
	// Save the current session before closing
	m.saveSession()

	if m.sessionStore != nil {
		m.sessionStore.Close()
	}
}

// onboardingPromptMsg triggers the YES/NO model selection prompt on the home view.
type onboardingPromptMsg struct{}

// onboardingState determines what onboarding step is needed based on config.
const (
	onboardingNeedsLogin = "needs_login"
	onboardingNeedsModel = "needs_model"
	onboardingConfigured = "configured"
)

func onboardingState(config *Config) string {
	if config == nil || config.LLM.Provider == "" {
		return onboardingNeedsLogin
	}
	if config.LLM.Model == "" {
		return onboardingNeedsModel
	}
	return onboardingConfigured
}

// onboardingPromptText returns the appropriate prompt message for the current onboarding state.
func onboardingPromptText(state string) string {
	switch state {
	case onboardingNeedsLogin:
		return "No provider is configured. Would you like to log in now?"
	default:
		return "No model is configured. Would you like to select one now?"
	}
}

// Init implements bubbletea.Model. It asks the court to build its
// Bifrost client (daemon-side in daemon mode, inline otherwise).
func (m TUIModel) Init() tea.Cmd {
	tick := tea.Tick(time.Second, func(time.Time) tea.Msg { return tickMsg{} })
	llmInit := func() tea.Msg {
		if m.court == nil {
			return llmInitErrorMsg{err: fmt.Errorf("court not initialised")}
		}
		slog.Info("connecting to LLM", "provider", m.config.LLM.Provider)
		if err := m.court.SetContext(context.Background(), m.setContextParams()); err != nil {
			return llmInitErrorMsg{err: err}
		}
		slog.Info("LLM client connected")
		return llmInitSuccessMsg{}
	}

	// On first run or unconfigured, show the onboarding prompt shortly after startup
	if m.configCreated || onboardingState(m.config) != onboardingConfigured {
		return tea.Batch(llmInit, tick, func() tea.Msg { return onboardingPromptMsg{} }, watchConnDrop(m.court))
	}
	return tea.Batch(llmInit, tick, watchConnDrop(m.court))
}

// Update implements bubbletea.Model
func (m TUIModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	start := time.Now()

	// Log all messages in debug mode

	defer func() {
		duration := time.Since(start)
		if duration > 100*time.Millisecond {
			slog.Warn("[bubbletea] Update() SLOW", "duration", duration, "msg_type", fmt.Sprintf("%T", msg))
		}
	}()

	// Update command line to remove expired toasts
	m.commandLine.Update()

	switch msg := msg.(type) {
	case tea.KeyMsg:
		return m.handleKeyMsg(msg)

	case tea.MouseMsg:
		// Handle mouse wheel scrolling - switch to SCROLL mode when scrolling up
		if msg.Type == tea.MouseWheelUp && m.Mode != "scroll" && m.tabs.Content().GetActiveView() == ViewChat {
			// Only enter scroll mode if we're not already at the top
			if !m.tabs.Content().Chat.Viewport.AtTop() {
				// First, let the content handle the scroll
				contentCmd := m.tabs.UpdateContent(msg)
				// Then enter scroll mode
				enterScrollCmd := func() tea.Msg { return ChangeModeMsg{NewMode: "scroll"} }
				return m, tea.Batch(contentCmd, enterScrollCmd)
			}
		}
		contentCmd := m.tabs.UpdateContent(msg)
		return m, contentCmd

	case tea.WindowSizeMsg:
		return m.handleWindowSizeMsg(msg)

	default:
		return m.handleCustomMessages(msg)
	}
}

// handleKeyMsg processes keyboard input filtering out escape sequences
func (m TUIModel) handleKeyMsg(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Filter out terminal escape sequences that shouldn't be processed.
	// These are responses to terminal queries (background color, cursor position, etc.)
	// They arrive as key events in alt-screen mode and would otherwise be typed
	// into the prompt textarea, producing garbage characters like `bg:1e1e/1e1e/1e1e`.
	keyStr := msg.String()

	// Swallow the lone backslash from an OSC String Terminator (ST = ESC \).
	// When the terminal responds to an OSC 11 query, the response ends with \x1b\
	// (the ST). Bubble Tea delivers the main response body and the trailing \ as
	// separate key events. The body is caught by the filters below, but the lone
	// backslash would otherwise be typed into the prompt.
	if keyStr == "\\" && time.Since(m.oscFilterActive) < 200*time.Millisecond {
		return m, nil
	}

	// Ignore OSC (Operating System Command) responses like ]11;rgb:...
	// Also catch `bg:` — some terminals truncate the leading `r` from `rgb:`,
	// leaving the response as `bg:1e1e/1e1e/1e1e`.
	if strings.HasPrefix(keyStr, "]") ||
		strings.Contains(keyStr, "rgb:") ||
		strings.Contains(keyStr, ";rgb") ||
		strings.Contains(keyStr, "bg:") {
		m.oscFilterActive = time.Now()
		return m, nil
	}

	// Ignore CSI (Control Sequence Introducer) responses like cursor position
	// reports [1;1R. Pattern: starts with `[`, ends with `R`, contains `;`.
	if (strings.HasPrefix(keyStr, "[") || strings.HasPrefix(keyStr, "\x1b[")) &&
		strings.HasSuffix(keyStr, "R") && strings.Contains(keyStr, ";") {
		m.oscFilterActive = time.Now()
		return m, nil
	}

	// Ignore any key containing an escape character that isn't the normal
	// escape key. This catches malformed or partial terminal responses.
	if len(keyStr) > 3 && strings.Contains(keyStr, "\x1b") {
		if keyStr != "esc" && keyStr != "escape" {
			m.oscFilterActive = time.Now()
			return m, nil
		}
	}

	// Always handle Ctrl+C first
	var cmd tea.Cmd

	// ...except while an authorization prompt is up. YESNO mode owns the
	// keyboard: CTRL-C must exit the prompt and answer it (issue #138), not
	// fall through to handleCtrlC, which would do nothing on the first press
	// and quit the whole application on the second (the double-press branch).
	if keyStr == "ctrl+c" && m.commandLine.IsInYesNoMode() {
		handledCmd, _ := m.commandLine.HandleKey(msg)
		return m, handledCmd
	}

	// On a rendered consent gate ctrl+c is a dismissal — the edict is left
	// untouched and nothing is answered — and is exempt from the double-press
	// quit for that gate only.
	if keyStr == "ctrl+c" && m.prompt().RenderedDeliberateAnswer() {
		var cmd tea.Cmd
		*m.prompt(), cmd = m.prompt().Update(msg)
		return m, cmd
	}

	if keyStr == "ctrl+c" {
		return m.handleCtrlC()
	}

	// Handle Ctrl+Z for background mode
	if keyStr == "ctrl+z" {
		return m.handleCtrlZ()
	}

	// Dismiss the welcome screen on any keypress
	if m.tabs.IsWelcome() {
		m.tabs.DismissWelcome()
	}

	// Handle command line input when in command mode or yes/no mode - MUST be before other handlers
	if m.commandLine.IsInCommandMode() || m.commandLine.IsInYesNoMode() || m.commandLine.IsInInputMode() || m.commandLine.IsInSearchMode() {
		cmd, handled := m.commandLine.HandleKey(msg)
		if handled {
			// Component handled the key
			return m, cmd
		}
		return m, nil
	}

	// The trust dialog owns the keyboard while it is up. It is presented once
	// per client process, before any session work can run.
	if m.trustDialog != nil {
		if newModel, cmd, handled := m.handleTrustDialogKey(keyStr); handled {
			return newModel, cmd
		}
	}

	// Handle non-chat views (help, models, resume)
	if m.tabs.Content().GetActiveView() != ViewChat {
		// Allow `:` to enter command line mode even in non-chat views
		if keyStr == ":" {
			m.prompt().Blur()
			return m, m.commandLine.EnterCommandMode("")
		}
		// Vi-style search in models view
		if m.tabs.Content().GetActiveView() == ViewModels {
			if keyStr == "/" {
				m.prompt().Blur()
				return m, m.commandLine.EnterSearchMode(1) // forward
			}
			if keyStr == "?" {
				m.prompt().Blur()
				return m, m.commandLine.EnterSearchMode(-1) // backward
			}
		}
		cmd = m.tabs.UpdateContent(msg)
		// If view switched back to chat, restore focus to prompt
		if m.tabs.Content().GetActiveView() == ViewChat {
			m.prompt().Focus()
		}
		return m, cmd
	}

	// Handle modal close with 'q' or 'esc'
	if m.modal != nil && (keyStr == "q" || keyStr == "esc") {
		m.modal = nil
		// If esc was pressed, continue to handleEscape to clear completion dialog
		if keyStr == "esc" {
			// Don't return early - let handleEscape() also process this
		} else {
			// For 'q', return immediately
			return m, nil
		}
	}

	// Scroll mode activation and handling
	if (keyStr == "ctrl+b" || keyStr == "ctrl+f") && m.Mode != "scroll" {
		return m.enterScrollMode()
	}
	if m.Mode == "scroll" {
		if newModel, cmd, handled := m.handleScrollModeKey(msg); handled {
			return newModel, cmd
		}
	}

	// Route ESC to a rendered answering gate before any vi-mode handling. The
	// PromptComponent binds esc to AnsweringCancelMsg (a dismissal, never an
	// answer), but the TUI otherwise consumes "esc" for vi-mode transitions
	// before any key reaches the prompt — so Esc would merely toggle vi mode
	// while the gate stayed armed (e1138). While a gate is on screen, esc
	// belongs to the gate.
	if keyStr == "esc" && m.prompt().ActiveAnsweringRequest() != "" {
		var cmd tea.Cmd
		*m.prompt(), cmd = m.prompt().Update(msg)
		return m, cmd
	}

	// The deliberate keys of a rendered consent gate reach the dialog before
	// vi-mode handling: handleViNormalMode intercepts Enter and drops y/n into
	// its textarea arm, so a gate on screen in normal mode would silently
	// refuse them. The event does not change m.Mode. Every other key still
	// reaches its usual handler, so the dialog stays operable. A visible
	// completion popup keeps the whole key set — including enter.
	if m.prompt().RenderedDeliberateAnswer() && !m.showCompletionDialog {
		switch keyStr {
		case "y", "Y", "n", "N", "enter":
			var cmd tea.Cmd
			*m.prompt(), cmd = m.prompt().Update(msg)
			return m, cmd
		}
	}

	// Handle escape key for vi mode transitions BEFORE other escape handling
	// ESC in Insert mode -> Normal mode
	if keyStr == "esc" && m.Mode == "insert" {
		// Also clear completion dialog and modal if present
		m.modal = nil
		if m.showCompletionDialog {
			m.showCompletionDialog = false
			m.completions.Hide()
			m.completionMode = ""
		}
		return m, func() tea.Msg { return ChangeModeMsg{NewMode: "normal"} }
	}
	// ESC in Visual mode -> Normal mode
	if keyStr == "esc" && m.Mode == "visual" {
		// Also clear completion dialog and modal if present
		m.modal = nil
		if m.showCompletionDialog {
			m.showCompletionDialog = false
			m.completions.Hide()
			m.completionMode = ""
		}
		return m, func() tea.Msg { return ChangeModeMsg{NewMode: "normal"} }
	}
	// ESC in Command-line mode -> Normal mode
	if keyStr == "esc" && m.Mode == "command" {
		// Hide completion dialog
		m.showCompletionDialog = false
		m.completions.Hide()
		m.completionMode = ""
		return m, func() tea.Msg { return ChangeModeMsg{NewMode: "normal"} }
	}
	// ESC in Learning mode -> Normal mode
	if keyStr == "esc" && m.Mode == "learning" {
		m.prompt().SetValue("")
		// Also clear completion dialog and modal if present
		m.modal = nil
		if m.showCompletionDialog {
			m.showCompletionDialog = false
			m.completions.Hide()
			m.completionMode = ""
		}
		return m, func() tea.Msg { return ChangeModeMsg{NewMode: "normal"} }
	}
	// ESC in Replace mode -> Normal mode
	if keyStr == "esc" && m.Mode == "replace" {
		return m, func() tea.Msg { return ChangeModeMsg{NewMode: "normal"} }
	}
	// ESC in Normal mode -> Insert mode (issue #70)
	if keyStr == "esc" && m.prompt().IsViNormalMode() {
		m.prompt().EnterViInsertMode()
		return m, func() tea.Msg { return ChangeModeMsg{NewMode: "insert"} }
	}

	// Handle escape key after modals have had a chance to process it
	if keyStr == "esc" {
		return m.handleEscape()
	}

	// Handle completion dialog
	if m.showCompletionDialog {
		return m.handleCompletionDialog(msg)
	}

	// Global Tab / Shift+Tab tab navigation for chat view
	if m.tabs.Content().GetActiveView() == ViewChat &&
		!m.showCompletionDialog &&
		m.modal == nil {
		switch keyStr {
		case "tab":
			m.tabs.NextTab()
			// The tab the Ruler moved to may hold a gate whose prompt now owns
			// the screen; its tab copy must reflect the geometry it will be
			// drawn at (R5, e1146).
			m.reconcilePresentedGates()
			return m, nil
		case "shift+tab":
			m.tabs.PrevTab()
			m.reconcilePresentedGates()
			return m, nil
		}
	}

	// Allow scrolling the active chat viewport while Answering mode is open
	// (including in vi normal mode) so the Ruler can read long edict intents
	// without leaving or dismissing the Zhengming prompt.
	if m.prompt().ActiveAnsweringRequest() != "" {
		if chat := m.tabs.Content().Chat; chat != nil {
			switch keyStr {
			case "pgup":
				chat.ScrollPageUp()
				return m, nil
			case "pgdown":
				chat.ScrollPageDown()
				return m, nil
			case "ctrl+u":
				chat.ScrollHalfPageUp()
				return m, nil
			case "ctrl+d":
				chat.ScrollHalfPageDown()
				return m, nil
			}
		}
	}

	// Handle vi mode key bindings when in normal or visual mode
	if m.Mode == "normal" || m.Mode == "visual" {
		return m.handleViNormalMode(msg)
	}

	// Handle replace mode - replace character under cursor with next typed character
	if m.Mode == "replace" {
		return m.handleViReplaceMode(msg)
	}

	// Handle command-line mode
	if m.Mode == "command" {
		return m.handleViCommandLineMode(msg)
	}

	// Handle regular key input (when in insert mode)
	// Arrow keys only move cursor within the prompt (no history navigation in insert mode)
	switch keyStr {
	case "ctrl+o":
		m.rawMode = !m.rawMode
		return m, nil
	case ":":
		// Only enter command mode if at the beginning of input
		if m.prompt().Value() == "" {
			return m.handleColonKey(msg)
		}
		// Otherwise, just insert the colon character
		var cmd tea.Cmd
		*m.prompt(), cmd = m.prompt().Update(msg)
		return m, cmd
	case "@":
		return m.handleAtKey(msg)
	default:
		var cmd tea.Cmd
		*m.prompt(), cmd = m.prompt().Update(msg)
		return m, cmd
	}

}

func (m TUIModel) enterScrollMode() (tea.Model, tea.Cmd) {
	if m.Mode == "scroll" || m.tabs.Content().GetActiveView() != ViewChat {
		return m, nil
	}
	chat := m.tabs.Content().Chat
	if chat.Viewport.AtBottom() {
		chat.ScrollHalfPageUp()
	}
	if m.showCompletionDialog {
		m.showCompletionDialog = false
		m.completions.Hide()
		m.completionMode = ""
	}
	return m, func() tea.Msg { return ChangeModeMsg{NewMode: "scroll"} }
}

func (m TUIModel) exitScrollModeToInsert() (tea.Model, tea.Cmd) {
	if m.Mode != "scroll" {
		return m, nil
	}
	if m.showCompletionDialog {
		m.showCompletionDialog = false
		m.completions.Hide()
		m.completionMode = ""
	}
	m.prompt().Focus()
	return m, func() tea.Msg { return ChangeModeMsg{NewMode: "insert"} }
}

func (m TUIModel) handleScrollModeKey(msg tea.KeyMsg) (tea.Model, tea.Cmd, bool) {
	if m.Mode != "scroll" {
		return m, nil, false
	}
	chat := m.tabs.Content().Chat

	// Handle pending 'g' prefix in scroll mode
	if m.tabs.IsPendingG() {
		m.status.ViPendingOp = ""
		m.tabs.HandlePendingG(msg.String(), func() { chat.ScrollToTop() })
		return m, nil, true
	}

	switch msg.String() {
	case "ctrl+f":
		chat.ScrollPageDown()
		return m, nil, true
	case "ctrl+b":
		chat.ScrollPageUp()
		return m, nil, true
	case "ctrl+d":
		chat.ScrollHalfPageDown()
		return m, nil, true
	case "ctrl+u":
		chat.ScrollHalfPageUp()
		return m, nil, true
	case "G":
		chat.ScrollToBottom()
		return m, nil, true
	case "g":
		// Start pending g-prefix for gt/gT/gg
		m.tabs.SetPendingG()
		m.status.ViPendingOp = "g"
		return m, nil, true
	case "j", "down":
		chat.ScrollDownOneLine()
		return m, nil, true
	case "k", "up":
		chat.ScrollUpOneLine()
		return m, nil, true
	case ":":
		// Exit scroll mode before entering command mode
		// The command mode will be set by handleColonKey
		newModel, cmd := m.handleColonKey(msg)
		return newModel, cmd, true
	case "esc", "escape", "i":
		newModel, cmd := m.exitScrollModeToInsert()
		return newModel, cmd, true
	}

	return m, nil, false
}

// handleViNormalMode handles key presses when in vi normal or visual mode
func (m TUIModel) handleViNormalMode(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	// Handle pending 'g' prefix for tab navigation (gt/gT)
	if m.tabs.IsPendingG() {
		m.status.ViPendingOp = ""
		scrollToTop := func() {
			if m.tabs.Content().GetActiveView() == ViewChat {
				m.tabs.Content().Chat.ScrollToTop()
			}
		}
		m.tabs.HandlePendingG(key, scrollToTop)
		// gt/gT activate a tab exactly as tab/shift+tab do, so they need the
		// same reconciliation: the tab the Ruler moved to may hold a gate whose
		// prompt now owns the screen, and its tab copy must reflect the
		// geometry it will be drawn at (R5, e1146).
		m.reconcilePresentedGates()
		return m, nil
	}

	// Handle history navigation with arrow keys first
	// When prompt is empty, always try history navigation
	promptEmpty := m.prompt().Value() == ""
	switch key {
	case "up", "k":
		// Handle history navigation if prompt is empty or we're on the first line
		if promptEmpty || m.prompt().TextArea.Line() == 0 {
			if handled := m.handleHistoryNavigation(-1); handled {
				return m, nil
			}
		}
		// If not handled by history, pass to textarea for navigation
		var cmd tea.Cmd
		*m.prompt(), cmd = m.prompt().Update(msg)
		return m, cmd
	case "down", "j":
		// Handle history navigation if prompt is empty or we're on the last line
		lineCount := m.prompt().TextArea.LineCount()
		if promptEmpty || lineCount == 0 || m.prompt().TextArea.Line() == lineCount-1 {
			if handled := m.handleHistoryNavigation(1); handled {
				return m, nil
			}
		}
		// If not handled by history, pass to textarea for navigation
		var cmd tea.Cmd
		*m.prompt(), cmd = m.prompt().Update(msg)
		return m, cmd
	case "enter":
		// Only submit from actual normal mode to avoid interfering with visual selections
		if m.Mode != "normal" {
			break
		}
		if m.prompt().Value() == "" {
			return m, nil
		}
		return m.handleEnterKey()
	}

	// Handle mode switching keys
	switch key {
	case "i":
		// Enter insert mode at cursor
		m.prompt().EnterViInsertMode()
		return m, func() tea.Msg { return ChangeModeMsg{NewMode: "insert"} }
	case "I":
		// Enter insert mode at beginning of line
		m.prompt().TextArea.CursorStart()
		m.prompt().EnterViInsertMode()
		return m, func() tea.Msg { return ChangeModeMsg{NewMode: "insert"} }
	case "a":
		// Enter insert mode after cursor (move cursor forward first)
		// Note: In vi, 'a' appends after the current character
		m.prompt().EnterViInsertMode()
		return m, func() tea.Msg { return ChangeModeMsg{NewMode: "insert"} }
	case "A":
		// Enter insert mode at end of line
		m.prompt().TextArea.CursorEnd()
		m.prompt().EnterViInsertMode()
		return m, func() tea.Msg { return ChangeModeMsg{NewMode: "insert"} }
	case "o":
		// Open new line below and enter insert mode
		m.prompt().TextArea.CursorEnd()
		m.prompt().TextArea.InsertString("\n")
		m.prompt().EnterViInsertMode()
		return m, func() tea.Msg { return ChangeModeMsg{NewMode: "insert"} }
	case "O":
		// Open new line above and enter insert mode
		m.prompt().TextArea.CursorStart()
		m.prompt().TextArea.InsertString("\n")
		m.prompt().TextArea.CursorUp()
		m.prompt().EnterViInsertMode()
		return m, func() tea.Msg { return ChangeModeMsg{NewMode: "insert"} }
	case ":":
		// Enter command mode in the command line (bottom of screen)
		enterCmd := m.commandLine.EnterCommandMode("")
		m.prompt().Blur()
		return m, enterCmd
	case "?":
		// Show help modal
		helpText := "\n\n"
		helpText += "  j/↓     - Next history\n"
		helpText += "  k/↑     -  Previous history\n"
		helpText += "  :       - Enter command mode\n"
		helpText += "  i       - Insert mode at cursor\n"
		helpText += "  I       - Insert mode at line start\n"
		helpText += "  a       - Insert mode after cursor\n"
		helpText += "  A       - Insert mode at line end\n"
		helpText += "  o       - Open new line below\n"
		helpText += "  O       - Open new line above\n"
		helpText += "  Tab     - Next tab\n"
		helpText += "  Shift+Tab - Previous tab\n"
		helpText += "  gt      - Next tab\n"
		helpText += "  gT      - Previous tab\n"
		helpText += "  gg      - Scroll to top\n"
		helpText += "  ?       - Show this help\n\n"
		m.modal = NewBaseModal("Shortcuts Help", helpText, 80, 30)
		return m, nil
	case "#":
		// Enter learning mode
		m.prompt().EnterViLearningMode()
		m.prompt().SetValue("#")
		return m, func() tea.Msg { return ChangeModeMsg{NewMode: "learning"} }
	case "r":
		// Enter replace mode - next character will replace char under cursor
		if m.prompt().Value() != "" {
			return m, func() tea.Msg { return ChangeModeMsg{NewMode: "replace"} }
		}
		return m, nil
	case "g":
		// Start pending g-prefix for tab navigation (gt/gT) and gg
		m.tabs.SetPendingG()
		m.status.ViPendingOp = "g"
		return m, nil
	default:
		// Pass other keys to the textarea for navigation
		var cmd tea.Cmd
		*m.prompt(), cmd = m.prompt().Update(msg)
		return m, cmd
	}
}

// handleViReplaceMode handles the replace mode where next character replaces char under cursor
func (m TUIModel) handleViReplaceMode(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Only handle printable runes
	if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
		replacement := msg.Runes[0]

		// Get current value and cursor position
		value := m.prompt().Value()
		lineInfo := m.prompt().TextArea.LineInfo()
		row := m.prompt().TextArea.Line()
		col := lineInfo.StartColumn + lineInfo.ColumnOffset

		// Convert to absolute position in the string
		lines := strings.Split(value, "\n")
		if row >= 0 && row < len(lines) {
			lineRunes := []rune(lines[row])
			if col >= 0 && col < len(lineRunes) {
				// Replace the character at cursor position
				lineRunes[col] = replacement
				lines[row] = string(lineRunes)
				newValue := strings.Join(lines, "\n")
				m.prompt().SetValue(newValue)

				// Restore cursor position (SetValue resets it)
				m.prompt().TextArea.SetCursor(0)
				currentRow := m.prompt().TextArea.Line()
				for currentRow < row {
					m.prompt().TextArea.CursorDown()
					currentRow = m.prompt().TextArea.Line()
				}
				m.prompt().TextArea.SetCursor(col)
			}
		}
	}

	// Return to normal mode after any key (including non-printable)
	return m, func() tea.Msg { return ChangeModeMsg{NewMode: "normal"} }
}

// handleViCommandLineMode handles key presses when in vi command-line mode
func (m TUIModel) handleViCommandLineMode(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	switch key {
	case "enter":
		// Execute the command and return to insert mode
		content := m.prompt().Value()
		if strings.HasPrefix(content, ":") {
			// Parse the command (keep the : prefix for display)
			parts := strings.Fields(content)
			if len(parts) > 0 {
				cmdName := parts[0]
				m.tabs.Content().Chat.AddToRawHistory("COMMAND", content)
				cmd, exists := m.commandRegistry.GetCommand(cmdName)
				if exists {
					command := cmd.Handler(&m, parts[1:])
					m.prompt().SetValue("")
					m.prompt().EnterViInsertMode() // Return to insert mode after command
					// Hide completion dialog
					m.showCompletionDialog = false
					m.completions.Hide()
					m.completionMode = ""
					return m, command
				}
				m.commandLine.AddToast(fmt.Sprintf("Unknown command: %s", cmdName), "error", time.Second*3)
				m.prompt().SetValue("")
				m.prompt().EnterViInsertMode()
				// Hide completion dialog
				m.showCompletionDialog = false
				m.completions.Hide()
				m.completionMode = ""
				return m, nil
			}
		}
		// If no command, just return to insert mode
		m.prompt().SetValue("")
		m.prompt().EnterViInsertMode()
		// Hide completion dialog
		m.showCompletionDialog = false
		m.completions.Hide()
		m.completionMode = ""
		return m, nil
	default:
		// Pass other keys to the textarea for editing the command
		var cmd tea.Cmd
		*m.prompt(), cmd = m.prompt().Update(msg)
		// Update completion dialog if it's shown
		if m.showCompletionDialog && m.completionMode == "command" {
			m.updateCommandCompletions()
		}
		return m, cmd
	}
}

// handleCtrlZ handles Ctrl+Z to send the application to background
func (m TUIModel) handleCtrlZ() (tea.Model, tea.Cmd) {
	// TODO: Fix Ctrl+Z message not showing. tea.Println doesn't work here.
	// Need to investigate proper way to show message before suspension.
	return m, tea.Sequence(
		tea.Println("⏸️  Asimi is now in the background. Use `fg` to restore."),
		tea.Suspend,
	)
}

// cancelShellCommand kills the in-flight `:!` command (issue #169): cancels
// its context (the runner sends the interrupt to the running command) and
// records the abort so the eventual result renders as cancelled.
func (m *TUIModel) cancelShellCommand() {
	if m.shellCmdCancel == nil {
		return
	}
	cancel := m.shellCmdCancel
	m.shellCmdCancel = nil
	cancel(errShellCommandCancelled)
}

// errShellCommandCancelled labels a CTRL-C'd `:!` command. cancelShellCommand
// passes it as the cancel cause; handleShellCommand's run closure re-attaches
// it via context.Cause because the runner collapses it to context.Canceled;
// the shellCommandResultMsg handler branches on it to render the interrupt as
// a cancellation rather than a runner error.
var errShellCommandCancelled = errors.New("shell command cancelled by ruler")

// handleCtrlC implements the "quiet period" detection for CTRL-C handling.
// iOS and some terminals send multiple CTRL-C events for a single keypress.
// This state machine waits for a quiet period to determine when a "burst" of
// events represents a single intentional press.
//
// State machine:
//
//	Idle -> InBurst: First CTRL-C received, start quiet period timer
//	InBurst -> InBurst: More CTRL-C events, reset quiet period timer
//	InBurst -> WaitingSecond: Quiet period elapsed, first press completed
//	WaitingSecond -> InBurst: Second burst started
//	InBurst (from WaitingSecond) -> Quit: Second press completed
//	WaitingSecond -> Idle: Window expired without second press
//
// handleCtrlC: single press stops streaming, double press quits.
// Debounce ignores duplicate events arriving within CtrlCDebounceTime (terminals
// and iOS sometimes send multiple KeyCtrlC for a single physical press).
func (m TUIModel) handleCtrlC() (tea.Model, tea.Cmd) {
	now := time.Now()
	debounce := m.config.UI.CtrlCDebounceTime
	windowTime := m.config.UI.CtrlCWindowTime

	// Ignore duplicate events within debounce window
	if !m.ctrlCLastPress.IsZero() && now.Sub(m.ctrlCLastPress) < debounce {
		return m, nil
	}

	// Double press within window — quit
	if !m.ctrlCLastPress.IsZero() && now.Sub(m.ctrlCLastPress) <= windowTime {
		slog.Info("CTRL-C: double press, quitting")
		m.stopStreaming()
		m.shutdown()
		return m, tea.Quit
	}

	// Single press — cancel streaming on active tab only.
	// The daemon emits the ABORTED chat line on StreamInterruptedMsg once
	// the session actually stops; the toast below confirms the keystroke.
	m.ctrlCLastPress = now

	// A running `:!` shell command is the foreground command: kill it
	// first (issue #169) — CTRL-C during `sleep 5` must not wait out the
	// command, and the abort paths below would leave it orphaned.
	if m.shellCmdCancel != nil {
		m.cancelShellCommand()
		m.commandLine.AddToast("Command cancelled", "warning", windowTime)
		return m, nil
	}

	activeTab := m.tabs.ActiveTab()
	if activeTab.Streaming {
		// On a ritual tab, pause instead of killing the ritual goroutine.
		// This cancels only the step's LLM stream, keeping the ritual alive
		// for :continue / :abort.
		if activeTab.Type == "ritual" && isRitualChannel(activeTab.Target) && m.court != nil {
			if m.court.PauseRitual(activeTab.Target) {
				m.tabs.SetTabChatMode(activeTab.Target, true)
				chat := m.tabs.ChatByTab(activeTab.Target)
				ministerID := activeTab.CurrentMinister
				if ministerID == "" {
					ministerID = "chancellor"
				}
				chat.AddMessage(fmt.Sprintf("%s💬 Now chatting with %s — use `:continue` to resume the ritual or `:abort` to cancel",
					systemPrefix, ministerID))
			} else {
				// PauseRitual returned false — already paused.
				// Fall back to stopStreamingTab to abort the ritual.
				slog.Info("ctrl_c_ritual_not_paused_no_active_step", "tab", activeTab.Target)
				m.stopStreamingTab(activeTab.Target)
			}
		} else {
			slog.Info("ctrl_c_during_streaming", "cancelling_active_tab", activeTab.Target)
			m.stopStreamingTab(activeTab.Target)
		}
	}

	m.commandLine.AddToast(
		fmt.Sprintf("Press CTRL-C again within %.1fs to exit", windowTime.Seconds()),
		"info",
		windowTime,
	)
	return m, nil
}

// handleEscape handles the escape key and the first ctrl-c
func (m TUIModel) handleEscape() (tea.Model, tea.Cmd) {
	activeTab := m.tabs.ActiveTab()
	if activeTab.Streaming {
		// On a ritual tab, pause instead of killing the ritual goroutine.
		if activeTab.Type == "ritual" && isRitualChannel(activeTab.Target) && m.court != nil {
			if m.court.PauseRitual(activeTab.Target) {
				m.tabs.SetTabChatMode(activeTab.Target, true)
				chat := m.tabs.ChatByTab(activeTab.Target)
				ministerID := activeTab.CurrentMinister
				if ministerID == "" {
					ministerID = "chancellor"
				}
				chat.AddMessage(fmt.Sprintf("%s💬 Now chatting with %s — use `:continue` to resume the ritual or `:abort` to cancel",
					systemPrefix, ministerID))
			} else {
				// PauseRitual returned false — already paused.
				// Fall back to stopStreamingTab to abort the ritual.
				slog.Info("escape_ritual_not_paused_no_active_step", "tab", activeTab.Target)
				m.stopStreamingTab(activeTab.Target)
			}
		} else {
			slog.Info("escape_during_streaming", "cancelling_active_tab", activeTab.Target)
			m.stopStreamingTab(activeTab.Target)
		}
		return m, nil
	}

	m.modal = nil
	if m.showCompletionDialog {
		m.showCompletionDialog = false
		m.completions.Hide()
		m.completionMode = ""
	}
	return m, nil
}

// handleCompletionDialog handles the completion dialog interactions
func (m TUIModel) handleCompletionDialog(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "enter", "tab":
		return m.handleCompletionSelection()
	case "down":
		m.completions.SelectNext()
		return m, nil
	case "up":
		m.completions.SelectPrev()
		return m, nil
	default:
		// Any other key press updates the completion list. The deliberate keys
		// of a rendered gate belong to the popup, not the gate, while the
		// popup is visible (requirement 7, e21): they reach the prompt's
		// textarea exactly as they do for any other question.
		var cmd tea.Cmd
		switch msg.String() {
		case "y", "Y", "n", "N":
			if m.prompt().RenderedDeliberateAnswer() {
				m.prompt().TextArea, cmd = m.prompt().TextArea.Update(msg)
				break
			}
			*m.prompt(), cmd = m.prompt().Update(msg)
		default:
			*m.prompt(), cmd = m.prompt().Update(msg)
		}
		if m.completionMode == "file" {
			files, err := utils.GetFileTree(".")
			if err == nil {
				m.updateFileCompletions(files)
			}
		} else if m.completionMode == "command" {
			m.updateCommandCompletions()
		}
		return m, cmd
	}
}

// handleCompletionSelection handles when a completion is selected
func (m TUIModel) handleCompletionSelection() (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	selected := m.completions.GetSelected()
	if selected != "" {
		if m.completionMode == "file" {
			filePath := selected
			content, err := os.ReadFile(filePath)
			if err != nil {
				m.commandLine.AddToast(fmt.Sprintf("Error reading file: %v", err), "error", time.Second*3)
			} else if m.court != nil {
				if err := m.court.AddSessionContextFile(m.currentTabTarget(), filePath, string(content)); err == nil {
					m.tabs.Content().Chat.AddMessage(fmt.Sprintf("Loaded file: %s", filePath))
				}
			}
			currentValue := m.prompt().Value()
			lastAt := strings.LastIndex(currentValue, "@")
			if lastAt != -1 {
				// Ensure we correctly handle the text before the @
				prefix := currentValue[:lastAt]
				// Find the end of the word being completed
				wordEnd := -1
				for i := lastAt + 1; i < len(currentValue); i++ {
					if currentValue[i] == ' ' {
						wordEnd = i
						break
					}
				}
				if wordEnd == -1 {
					wordEnd = len(currentValue)
				}
				// Replace the partial file name with the full one
				newValue := prefix + "@" + selected + " " + currentValue[wordEnd:]
				m.prompt().SetValue(strings.TrimSpace(newValue) + " ")
			} else {
				// Fallback, though we should always find an @
				m.prompt().SetValue("@" + selected + " ")
			}
		} else if m.completionMode == "command" {
			// Get command name (already has : prefix)
			cmdName := selected

			// It's a command completion
			cmd, exists := m.commandRegistry.GetCommand(cmdName)
			if exists {
				// Execute command
				cmds = append(cmds, cmd.Handler(&m, []string{}))
			}
			m.prompt().SetValue("")
		}
	}
	m.showCompletionDialog = false
	m.completions.Hide()
	m.completionMode = ""
	return m, tea.Batch(cmds...)
}

func (m *TUIModel) maybeScheduleRenderTick(chat *ChatComponent) tea.Cmd {
	if chat != nil && chat.contentDirty && !m.renderTickPending {
		m.renderTickPending = true
		// Debounce re-renders while streaming to coalesce rapid content updates.
		interval := 100 * time.Millisecond
		if m.config != nil && m.config.UI.TickInterval > 0 {
			interval = m.config.UI.TickInterval
		}
		return tea.Tick(renderTickInterval(interval, m.lastFlushCost), func(time.Time) tea.Msg { return chatRenderTickMsg{} })
	}
	return nil
}

// renderTickInterval is the next render tick's delay: the configured floor,
// paced by the measured flush cost so a tick never re-arms faster than a flush
// can be served (edict 1189). With the old cadence a 117 ms median flush ran
// back to back inside a 100 ms interval and saturated the UI loop.
func renderTickInterval(floor, lastFlushCost time.Duration) time.Duration {
	if want := lastFlushCost * 2; want > floor {
		return want
	}
	return floor
}

func (m *TUIModel) startWaitingForResponse() tea.Cmd {
	if m.waitingForResponse {
		return nil
	}
	now := time.Now()
	m.waitingForResponse = true
	m.waitingStart = now
	m.status.StartWaiting()
	return nil
}

func (m *TUIModel) stopWaitingForResponse() {
	if !m.waitingForResponse {
		return
	}
	m.waitingForResponse = false
	m.status.StopWaiting()
	m.status.ResetStreamRate()
}

// connErrorStrings are the raw Go error strings from rpc.ErrPeerDisconnected
// and rpc.ErrClosed. We match by string because StreamErrorMsg.Err crosses
// the wire as a plain string (reconstructed via errors.New), losing the
// original error type.
var connErrorStrings = map[string]bool{
	"rpc: peer disconnected": true,
	"rpc: conn closed":       true,
}

// isConnError returns true if err is a connection-level failure
// (rpc.ErrPeerDisconnected or rpc.ErrClosed), matched by string content.
func isConnError(err error) bool {
	if err == nil {
		return false
	}
	return connErrorStrings[err.Error()]
}

// isRitualChannel returns true if channelID matches the "e<digits>" pattern
// used by per-edict ritual channels (e.g. "e123"). All edicts, including
// edict 1 ("e1"), use this pattern for per-edict ritual tabs.
func isRitualChannel(channelID string) bool {
	if len(channelID) < 2 || channelID[0] != 'e' {
		return false
	}
	_, err := strconv.ParseUint(channelID[1:], 10, 64)
	return err == nil
}

// lingAttributed tags raw-history text with the ling that produced it, so the
// debug history of a multi-ling edict tab stays attributable too. Unattributed
// chunks pass through unchanged.
func lingAttributed(msg court.StreamChunkMsg, text string) string {
	if msg.LingID == "" {
		return text
	}
	if msg.MinisterID != "" {
		return fmt.Sprintf("[%s/%s] %s", msg.MinisterID, msg.LingID, text)
	}
	return fmt.Sprintf("[%s] %s", msg.LingID, text)
}

// lingBanner prefixes a terminal banner with its compact per-tab ling ordinal
// ("[L1] "), preserving any leading newlines so the prefix sits on the banner
// line itself. When lingID is empty (non-ling ritual steps and interactive
// tabs), the text passes through unchanged.
func lingBanner(chat *ChatComponent, lingID, text string) string {
	if lingID == "" {
		return text
	}
	trimmed := strings.TrimLeft(text, "\n")
	lead := text[:len(text)-len(trimmed)]
	return lead + chat.lingPrefix(lingID) + trimmed
}

// formatLingStartBanner formats the one-line mapping banner emitted when a ling
// starts: "[L1] <minister> · <shortID> — <description>", omitting missing
// fields cleanly.
func formatLingStartBanner(label, minister, lingID, desc string) string {
	shortID := lingID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	var head []string
	if minister != "" {
		head = append(head, minister)
	}
	if shortID != "" {
		head = append(head, shortID)
	}
	line := "[" + label + "]"
	if len(head) > 0 {
		line += " " + strings.Join(head, " · ")
	}
	if desc != "" {
		line += " — " + desc
	}
	return line
}

// isTerminalRitualStatus reports whether a RitualStepMsg status ends the
// ritual execution it belongs to. Recovery replays exactly these for stale
// executions at daemon startup.
func isTerminalRitualStatus(status string) bool {
	switch status {
	case "ritual_completed", "ritual_failed", "ritual_aborted":
		return true
	default:
		return false
	}
}

// ritualTabLabel returns the display label for a ritual tab.
// Edict 1 is the reserved Court Infrastructure edict, so its
// tab shows as "Court" instead of "e1".
func ritualTabLabel(channelID string) string {
	if channelID == "e1" {
		return "e1·Court"
	}
	return channelID
}

// setPendingZhengming records that a zhengming request is awaiting an answer
// on the given routing channel (e.g. a ritual tab "e892"). Multiple requests can
// be open on one channel; adding one never evicts another.
func (m *TUIModel) setPendingZhengming(channelID, requestID string) {
	if channelID == "" || requestID == "" {
		return
	}
	if m.pendingZhengmingByChannel == nil {
		m.pendingZhengmingByChannel = make(map[string][]string)
	}
	for _, id := range m.pendingZhengmingByChannel[channelID] {
		if id == requestID {
			return
		}
	}
	m.pendingZhengmingByChannel[channelID] = append(m.pendingZhengmingByChannel[channelID], requestID)
}

// clearPendingZhengming forgets requestID for channelID, leaving any other
// request open on that channel untouched.
func (m *TUIModel) clearPendingZhengming(channelID, requestID string) {
	if channelID == "" || m.pendingZhengmingByChannel == nil {
		return
	}
	ids := m.pendingZhengmingByChannel[channelID]
	for i, id := range ids {
		if id == requestID {
			ids = append(ids[:i], ids[i+1:]...)
			break
		}
	}
	if len(ids) == 0 {
		delete(m.pendingZhengmingByChannel, channelID)
		return
	}
	m.pendingZhengmingByChannel[channelID] = ids
}

// clearPendingZhengmingByRequest forgets any channel mapping pointing at
// requestID — called when the request is answered through another path.
func (m *TUIModel) clearPendingZhengmingByRequest(requestID string) {
	if requestID == "" {
		return
	}
	for channelID := range m.pendingZhengmingByChannel {
		m.clearPendingZhengming(channelID, requestID)
	}
}

// pendingZhengmingFor returns the oldest request ID awaiting an answer on
// channelID, or "" when no zhengming is pending for that channel.
func (m *TUIModel) pendingZhengmingFor(channelID string) string {
	if channelID == "" {
		return ""
	}
	ids := m.pendingZhengmingByChannel[channelID]
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// pendingZhengmingOn returns every request ID awaiting an answer on channelID.
func (m *TUIModel) pendingZhengmingOn(channelID string) []string {
	if channelID == "" {
		return nil
	}
	return append([]string(nil), m.pendingZhengmingByChannel[channelID]...)
}

// isZhengmingRequestID reports whether id names a real Court zhengming request.
// Synthetic answering states (the edict action menu, "edict-<n>") are not
// requests and must never be answered through the zhengming path.
func isZhengmingRequestID(id string) bool {
	if id == "" {
		return false
	}
	_, isMenu := parseEdictActionRequestID(id)
	return !isMenu
}

// answerableGateOn returns the request a typed reply on target belongs to: the
// gate that prompt is actively showing, else the oldest request recorded for a
// ritual channel. The active gate wins because that is the one the Ruler is
// looking at — answering by arrival order delivers a decision to a request they
// never acted on.
func (m *TUIModel) answerableGateOn(target string) string {
	if target == "" {
		return ""
	}
	if p, ok := m.prompts[target]; ok && p != nil {
		if id := p.ActiveAnsweringRequest(); isZhengmingRequestID(id) {
			return id
		}
		// A request is open on this tab but none is active (the Ruler is
		// parking or editing), so the typed text is not an answer to any of
		// them. Falling back to arrival order here would answer a request they
		// are not on.
		if len(p.OpenRulerRequests()) > 0 {
			return ""
		}
	}
	if isRitualChannel(target) {
		if id := m.pendingZhengmingFor(target); id != "" {
			return id
		}
	}
	return ""
}

// handleYesNoResponse routes a yes/no answer for every prompt that is not a
// consent gate: onboarding, ritual enactment, isolated-host approval, seal
// override, edict cancel, host command approval and the update confirmation.
// A dismissal is treated exactly like a "no" here — these prompts only ever
// knew true and false, and a dismissal must never start anything.
func (m TUIModel) handleYesNoResponse(msg yesNoResponseMsg) (tea.Model, tea.Cmd) {
	// Check if this is a response to the onboarding model selection prompt
	if m.pendingOnboarding {
		m.pendingOnboarding = false
		if msg.answer {
			if onboardingState(m.config) == onboardingNeedsLogin {
				return m, handleLoginCommand(&m, nil)
			}
			return m, handleModelsCommand(&m, nil)
		}
		// User declined — quit with a clear message
		m.onboardingDeclined = true
		if onboardingState(m.config) == onboardingNeedsLogin {
			fmt.Fprintln(os.Stderr, "Asimi needs a provider to function. Run `asimi` again and use :login, or edit ~/.config/asimi/asimi.conf manually.")
		} else {
			fmt.Fprintln(os.Stderr, "Asimi needs a model to function. Run `asimi` again and use :model, or edit ~/.config/asimi/asimi.conf manually.")
		}
		return m, tea.Quit
	}

	// Check if this is a response to a ritual enactment request
	if m.pendingRitualEnact != nil {
		edictID := m.pendingRitualEnact.edictID
		m.pendingRitualEnact = nil
		if msg.answer {
			// User confirmed - pre-create the ritual tab immediately
			// for instant visual feedback, then delegate PublishEvent
			// to the async tea.Cmd wrapper (same pattern as the
			// "Implement" action path).
			channelID := fmt.Sprintf("e%d", edictID)
			m.addTab(ritualTabLabel(channelID), "ritual", channelID, func(tab *Tab) tea.Cmd {
				chat := m.tabs.ChatByTab(channelID)
				chat.AddMessage(fmt.Sprintf("%sPreparing ritual for edict %d…", ritualPrefix, edictID))
				return nil
			})
			return m, enactRitualForEdict(&m, edictID, "swift-strike")
		}
		// No explicit "declined" message needed; the 📜 notification already shows
		return m, nil
	}

	// Check if this is a response to the isolated-host approval prompt.
	// The exit IS the enforcement: isolated-host mode runs commands on the
	// host unconditionally, so declining host execution can only mean
	// ending the session (zhengming c7add99da817a81e).
	if m.pendingIsolatedHostApproval {
		m.pendingIsolatedHostApproval = false
		if msg.answer {
			m.commandLine.AddToast("Host mode approved: commands run directly on the host", "info", 3*time.Second)
			return m, nil
		}
		slog.Warn("isolated host mode declined: exiting the session")
		return m, tea.Quit
	}

	// Check if this is a response to a seal override request
	if m.pendingSealOverride != nil {
		if msg.answer {
			// User confirmed - proceed with sealing, then return to edicts list
			edictID := m.pendingSealOverride.edictID
			notes := m.pendingSealOverride.notes
			m.pendingSealOverride = nil
			return m, grantRulerSealCmd(&m, edictID, notes)
		} else {
			// User declined — go back to edicts list
			m.pendingSealOverride = nil
			return m, reloadEdictsListCmd(&m)
		}
	}

	// Check if this is a response to an edict cancel request
	if m.pendingEdictCancel != nil {
		edictID := m.pendingEdictCancel.edictID
		m.pendingEdictCancel = nil
		if msg.answer {
			return m, cancelEdictCmd(&m, edictID)
		}
		return m, reloadEdictsListCmd(&m)
	}

	// Check if this is a response to a host command approval request
	if m.peekPendingHostApproval() != nil {
		// Answer the head of the queue
		pending := m.popPendingHostApproval()
		pending.ResponseChan <- msg.answer
		if msg.answer {
			// User approved - update the emoji to ⚙️ (executing)
			m.tabs.Content().Chat.UpdateLastToolCallEmoji(pending.Command, "⚙️")
		} else {
			// User denied - update the emoji to ⛔︎
			m.tabs.Content().Chat.UpdateLastToolCallEmoji(pending.Command, "⛔︎")
		}

		// Promote the next queued command to the active prompt
		if next := m.peekPendingHostApproval(); next != nil {
			// Truncate the MIDDLE, not the head: `--force --grace-period=0`
			// at the end of a long command must stay visible, or the ruler
			// would answer yes to a command they cannot see. TruncateMiddle
			// is rune-safe, so it never splits a multi-byte character.
			displayCmd := utils.TruncateMiddle(next.Command, 50)
			return m, m.enterYesNoOrAuto(fmt.Sprintf("Allow `%s` to run?", displayCmd), true)
		}
		return m, nil
	}

	// Otherwise, this is an update confirmation
	if msg.answer {
		// User confirmed update
		return m, handleUpdateConfirm(&m)
	}
	// User declined
	cancelMsg := NewChatMsgBuilder(systemPrefix)
	cancelMsg.WriteLn("Update cancelled.")
	cancelMsg.WriteLn("Please run :update again when ready")
	m.tabs.Content().Chat.AddMessage(cancelMsg.String())
	return m, nil
}

// retireAnsweredGate retires requestID everywhere it is still held open: the
// channel maps, every tab's prompt, and the Chat-capture sentinel if it points
// at this request. The Ruler acted on this request, so it must not stay listed
// as awaiting an answer anywhere — and no later prompt may be delivered as an
// answer to a decision already made.
func (m *TUIModel) retireAnsweredGate(requestID string) {
	if requestID == "" {
		return
	}
	if m.pendingZhengmingChatRequestID == requestID {
		m.pendingZhengmingChatRequestID = ""
	}
	for _, p := range m.prompts {
		if p != nil {
			p.ResolveAnswering(requestID)
		}
	}
	m.clearPendingZhengmingByRequest(requestID)
	delete(m.renderedZhengmingBodies, requestID)
	// Drop the retained gate too: the request is answered, so there is nothing
	// left to reconcile and no resize may resurrect its body (e1146).
	delete(m.presentedGates, requestID)
	delete(m.gateTabByRequest, requestID)
	// A consent gate retires from its own queue whichever way it ended
	// (answered or dismissed), so no stale entry can later be shown as the
	// Ruler's question, and the answer that just left the line is no longer in
	// flight.
	m.consentAnswerInFlight = false
	m.removeGate(requestID)
}

// friendlyConnError converts a raw RPC connection error string into a
// user-friendly message.
func friendlyConnError(err error) string {
	switch err.Error() {
	case "rpc: peer disconnected":
		return "Connection lost"
	case "rpc: conn closed":
		return "Connection lost"
	default:
		return err.Error()
	}
}

// connRestoreTimeout bounds how long waitForConnRestore waits for a fresh
// conn before reporting the daemon unreachable.
const connRestoreTimeout = 30 * time.Second

// restorable is implemented by clients that signal each successful reconnect
// by closing a channel, e.g. *rpc.ReconnectingClient.
type restorable interface {
	Restored() <-chan struct{}
}

// sessionOracle is implemented by clients that can identify the server
// process behind the current connection, e.g. *rpc.ReconnectingClient. A
// reconnect that lands on a different instance id means the daemon restarted
// and lost all in-flight state, so the retry path must not blindly resubmit.
type sessionOracle interface {
	SessionInfo() (instanceID string, restarted bool)
}

// watchConnDrop returns a tea.Cmd that blocks on the court's ConnDone
// channel and emits connectionLostMsg when it fires. In
// loopback/in-process mode the channel never closes, so the goroutine
// idles. After a drop the caller re-arms it via handleConnectionLost so
// a later drop is observed too.
func watchConnDrop(courtClient courtapi.Client) tea.Cmd {
	if courtClient == nil {
		return nil
	}
	return func() tea.Msg {
		<-courtClient.ConnDone()
		slog.Debug("tui: connection dropped")
		return connectionLostMsg{}
	}
}

// waitForConnRestore returns a tea.Cmd that waits for the court's
// reconnecting client to swap in a fresh conn after a drop, emitting
// connectionRestoredMsg once it has. Clients that signal the swap via
// Restored() are awaited on that signal; clients without one (e.g.
// LoopbackCourt) fall back to polling. If no reconnect happens within
// connRestoreTimeout it emits connectionReconnectFailedMsg so the TUI
// can tell the user the daemon is unreachable instead of stranding them
// in "Reconnecting…" forever.
func waitForConnRestore(courtClient courtapi.Client) tea.Cmd {
	if courtClient == nil {
		return nil
	}
	return func() tea.Msg {
		if r, ok := courtClient.(restorable); ok {
			restored := r.Restored()
			select {
			case <-courtClient.ConnDone():
				// The old conn is still the current one; wait for the
				// reconnecting client to close the captured channel when
				// it swaps in a fresh conn.
			default:
				// A reconnect already landed before we armed.
				slog.Debug("tui: connection restored")
				return connectionRestoredMsg{}
			}
			select {
			case <-restored:
				slog.Debug("tui: connection restored")
				return connectionRestoredMsg{}
			case <-time.After(connRestoreTimeout):
				slog.Warn("tui: reconnect timed out; daemon appears unreachable")
				return connectionReconnectFailedMsg{}
			}
		}

		// Poll at 200ms intervals — reconnect backoff reaches 5s.
		for i := 0; i < 150; i++ { // 30s max
			time.Sleep(200 * time.Millisecond)
			select {
			case <-courtClient.ConnDone():
				// Still down, keep polling.
			default:
				slog.Debug("tui: connection restored")
				return connectionRestoredMsg{}
			}
		}
		slog.Warn("tui: reconnect timed out; daemon appears unreachable")
		return connectionReconnectFailedMsg{}
	}
}

// submitToCourt sends a prompt to the appropriate minister based on active tab
// and returns a command that listens for streaming responses.
func (m *TUIModel) submitToCourt(ctx context.Context, prompt string, contextFiles map[string]string) tea.Cmd {
	if m.court == nil {
		return func() tea.Msg {
			return court.StreamErrorMsg{Err: fmt.Errorf("Court not initialized")}
		}
	}

	tab := m.tabs.ActiveTab()

	p := &court.Prompt{
		Ctx:          ctx,
		Message:      prompt,
		EdictKey:     m.currentEdictKey,
		ChannelID:    tab.Target,
		ContextFiles: contextFiles,
	}

	// On a ritual tab, route the prompt to the minister running the current
	// step (ruler interjection). The ritual is paused so the ruler can chat
	// with the minister. Stream output routes back to the ritual tab via
	// ChannelID = tab.Target (e.g. "e633").
	if tab.Type == "ritual" && isRitualChannel(tab.Target) {
		// A zhengming raised by the running step (e.g. ask_ruler) is awaiting
		// the Ruler's answer on this channel. Deliver the typed text as that
		// answer instead of pausing the ritual — pausing cancels the blocked
		// step's context and aborts the ritual (incident 75f262766657b094).
		// The gate the Ruler is looking at wins over arrival order.
		if requestID := m.answerableGateOn(tab.Target); requestID != "" {
			m.retireAnsweredGate(requestID)
			go m.handleAnsweringComplete(AnsweredMsg{RequestID: requestID, Answers: []string{prompt}})
			return nil
		}

		ministerID := tab.CurrentMinister
		if ministerID == "" {
			ministerID = "secretary" // fallback
		}

		// Try to pause the ritual — cancels the step's LLM stream but keeps
		// the ritual goroutine alive waiting for :continue or :abort.
		paused := false
		if m.court != nil {
			paused = m.court.PauseRitual(tab.Target)
		}
		if paused {
			m.tabs.SetTabChatMode(tab.Target, true)
			chat := m.tabs.ChatByTab(tab.Target)
			chat.AddMessage(fmt.Sprintf("%s💬 Now chatting with %s — use `:continue` to resume the ritual or `:abort` to cancel",
				systemPrefix, ministerID))

			// Submit the prompt to the minister, not the channel ID.
			// ChannelID stays as tab.Target so stream chunks route to the ritual tab.
			if err := m.court.SubmitPrompt(ministerID, p); err != nil {
				return func() tea.Msg {
					return court.StreamErrorMsg{Err: err}
				}
			}
			m.tabs.SetStreamingTabByTab(tab.Target)
			return nil
		}

		// No active ritual — restore the edict's birth session so the Ruler
		// can continue the conversation that created the edict.
		edictID, err := strconv.ParseUint(tab.Target[1:], 10, 64)
		if err != nil {
			return func() tea.Msg {
				return showSystemMsg(fmt.Sprintf("Invalid edict channel: %s", tab.Target))
			}
		}
		edict, err := m.court.GetEdict(uint(edictID))
		if err != nil || edict == nil {
			return func() tea.Msg {
				return showSystemMsg(fmt.Sprintf("Edict not found: %d", edictID))
			}
		}

		if edict.SessionID != "" {
			// Store pending prompt and creatingTab for handleSessionSelected
			m.creatingTab = tab.Target
			m.pendingPrompt = prompt
			// Trigger session loading → sessionSelectedMsg → handleSessionSelected
			return m.tabs.Content().resume.LoadSession(edict.SessionID, m.sessionStore)
		}

		// Fallback: no birth session — create a fresh session with edict context.
		// ProcessPrompt will create a new session under channelID (e.g. "e633")
		// without touching the minister's interactive session.
		p.EdictKey = m.court.EdictKey(uint(edictID))
		if err := m.court.SubmitPrompt(ministerID, p); err != nil {
			return func() tea.Msg {
				return court.StreamErrorMsg{Err: err}
			}
		}
		m.tabs.SetStreamingTabByTab(tab.Target)
		chat := m.tabs.ChatByTab(tab.Target)
		chat.AddMessage(fmt.Sprintf("%sStarted new session for edict %d (no prior session found).",
			systemPrefix, edictID))
		return nil
	}

	if err := m.court.SubmitPrompt(string(tab.Type), p); err != nil {
		return func() tea.Msg {
			return court.StreamErrorMsg{Err: err}
		}
	}

	// Mark the target tab as streaming after successful submission
	m.tabs.SetStreamingTabByTab(tab.Target)

	return nil
}

func (m *TUIModel) saveHistoryPresentState() {
	if m.historySaved {
		return
	}
	m.historyPendingPrompt = m.prompt().Value()
	if state, ok := m.currentSessionState(); ok {
		m.historyPresentSessionSnapshot = state.MessageSnapshot
	} else {
		m.historyPresentSessionSnapshot = 0
	}
	m.historyPresentChatSnapshot = len(m.tabs.Content().Chat.Messages)
	m.historySaved = true
}

func (m *TUIModel) applyHistoryEntry(entry promptHistoryEntry) {
	// Only set the prompt value, don't rollback session/chat yet
	// That will happen when user presses Enter
	m.prompt().SetValue(entry.Prompt)
	m.prompt().TextArea.CursorEnd()
}

func (m *TUIModel) restoreHistoryPresent() {
	// Only restore the prompt value, don't rollback session/chat yet
	// That will happen when user presses Enter
	if m.historySaved {
		m.prompt().SetValue(m.historyPendingPrompt)
		m.prompt().TextArea.CursorEnd()
		m.historySaved = false
		return
	}

	m.prompt().SetValue(m.historyPendingPrompt)
	m.prompt().TextArea.CursorEnd()
}

func (m *TUIModel) handleHistoryNavigation(direction int) bool {
	if len(m.sessionPromptHistory) == 0 {
		return false
	}

	switch {
	case direction < 0:
		// Navigate backwards in history (older prompts)
		if !m.historySaved {
			m.saveHistoryPresentState()
		}
		if m.historyCursor == len(m.sessionPromptHistory) {
			m.historyCursor = len(m.sessionPromptHistory) - 1
		} else if m.historyCursor > 0 {
			m.historyCursor--
		}
		if m.historyCursor >= 0 && m.historyCursor < len(m.sessionPromptHistory) {
			m.applyHistoryEntry(m.sessionPromptHistory[m.historyCursor])
			return true
		}
	case direction > 0:
		// Navigate forwards in history (newer prompts)
		if !m.historySaved {
			return false
		}
		if m.historyCursor < len(m.sessionPromptHistory)-1 {
			m.historyCursor++
			m.applyHistoryEntry(m.sessionPromptHistory[m.historyCursor])
			return true
		}
		// Reached the end of history, restore the present state
		m.historyCursor = len(m.sessionPromptHistory)
		m.restoreHistoryPresent()
		return true
	}

	return false
}

// handleEnterKey handles the enter key press
func (m TUIModel) handleEnterKey() (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	content := m.prompt().Value()
	if content == "" {
		return m, nil
	}

	// Guard: block session start if not fully configured — show YES/NO
	// prompt (same as startup onboarding) instead of a toast
	state := onboardingState(m.config)
	if state != onboardingConfigured {
		m.pendingOnboarding = true
		return m, m.enterYesNoOrAuto(onboardingPromptText(state), false)
	}

	// Handle learning mode - append to agents file
	if m.Mode == "learning" {
		// Remove the leading "#" and trim whitespace
		learningNote := strings.TrimSpace(strings.TrimPrefix(content, "#"))
		if learningNote != "" {
			// Determine agents file from config
			agentsPath := "AGENTS.md"
			if m.config != nil && m.config.Session.AgentsFile != "" {
				agentsPath = m.config.Session.AgentsFile
			}
			f, err := os.OpenFile(agentsPath, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0644)
			if err != nil {
				m.commandLine.AddToast(fmt.Sprintf("Failed to open %s: %v", agentsPath, err), "error", time.Second*3)
			} else {
				defer f.Close()
				_, err = f.WriteString("\n" + learningNote + "\n")
				if err != nil {
					m.commandLine.AddToast(fmt.Sprintf("Failed to write to %s: %v", agentsPath, err), "error", time.Second*3)
				} else {
					m.commandLine.AddToast(fmt.Sprintf("Added to %s", agentsPath), "success", time.Second*2)
					m.tabs.Content().Chat.AddMessage(fmt.Sprintf("📝 Learning added: %s", learningNote))
					m.sessionActive = true
				}
			}
		}
		// Return to normal mode
		m.prompt().EnterViNormalMode()
		m.prompt().SetValue("")
		return m, func() tea.Msg { return ChangeModeMsg{NewMode: "normal"} }
	}

	if strings.HasPrefix(content, ":") {
		// Parse the command (keep the : prefix for display)
		parts := strings.Fields(content)
		if len(parts) > 0 {
			cmdName := parts[0]
			m.tabs.Content().Chat.AddToRawHistory("COMMAND", content)
			cmd, exists := m.commandRegistry.GetCommand(cmdName)
			if exists {
				command := cmd.Handler(&m, parts[1:])
				cmds = append(cmds, command)
				m.prompt().SetValue("")
				m.prompt().EnterViInsertMode()
				cmds = append(cmds, func() tea.Msg { return ChangeModeMsg{NewMode: "insert"} })
				// Ensure prompt has focus after command
				m.prompt().Focus()
			} else {
				m.commandLine.AddToast(fmt.Sprintf("Unknown command: %s", cmdName), "error", time.Second*3)
			}
		}
	} else {
		// Clear any lingering toast notifications before handling a new prompt
		m.commandLine.ClearToasts()
		m.repoInfo.RefreshDiff()

		// Check if we're submitting a historical prompt (user navigated history)
		if m.historySaved && m.historyCursor < len(m.sessionPromptHistory) {
			// User is submitting a historical prompt - rollback to that state
			entry := m.sessionPromptHistory[m.historyCursor]
			m.stopStreamingTab(m.tabs.ActiveTab().Target)
			if m.court != nil {
				_ = m.court.RollbackSession(m.currentTabTarget(), entry.SessionSnapshot)
			}
			m.tabs.Content().Chat.TruncateTo(entry.ChatSnapshot)
			m.tabs.Content().Chat.ClearToolCallMessageIndex()

			// Now continue with the normal flow from this rolled-back state
			m.historySaved = false
		}

		// Add user input to raw history
		m.tabs.Content().Chat.AddToRawHistory("USER", content)
		chatSnapshot := len(m.tabs.Content().Chat.Messages)
		state, hasSession := m.currentSessionState()
		var sessionSnapshot int
		if hasSession {
			sessionSnapshot = state.MessageSnapshot
		}
		if m.historyCursor < len(m.sessionPromptHistory) {
			m.sessionPromptHistory = m.sessionPromptHistory[:m.historyCursor]
		}
		m.tabs.Content().Chat.AddUserMessage(content)
		if m.court != nil {
			// Check if we need to auto-compact before sending the prompt (#54)
			if hasSession {
				m.autoCompactIfNeeded(state)
			}

			m.sessionActive = true
			m.prompt().SetValue("")
			// In vi mode, stay in insert mode for continued conversation
			if waitCmd := m.startWaitingForResponse(); waitCmd != nil {
				cmds = append(cmds, waitCmd)
			}
			ctx := m.tabs.ActiveTab().Ctx

			// Get context files from session (populated via @ references)
			var contextFiles map[string]string
			if hasSession {
				contextFiles = state.ContextFiles
			}
			courtCmd := m.submitToCourt(ctx, content, contextFiles)
			cmds = append(cmds, courtCmd)
		} else {
			m.commandLine.AddToast("No model configured, use :model to configure a model", "error", time.Second*5)
			m.prompt().SetValue("")
		}
		m.sessionPromptHistory = append(m.sessionPromptHistory, promptHistoryEntry{
			Prompt:          content,
			SessionSnapshot: sessionSnapshot,
			ChatSnapshot:    chatSnapshot,
		})
		m.historyCursor = len(m.sessionPromptHistory)
		m.historySaved = false
		m.historyPendingPrompt = ""

		// Save to persistent history
		if m.persistentPromptHistory != nil {
			if err := m.persistentPromptHistory.Append(content); err != nil {
				slog.Warn("failed to save prompt to history", "error", err)
			}
		}
	}
	return m, tea.Batch(cmds...)
}

// handleColonKey handles the colon key - enters command mode in command line
func (m TUIModel) handleColonKey(_ tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Enter command mode in the command line
	enterCmd := m.commandLine.EnterCommandMode("")
	m.prompt().Blur()

	// Show command completions immediately
	m.updateCommandLineCompletions()

	return m, enterCmd
}

// handleAtKey handles the @ key for file completion
func (m TUIModel) handleAtKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	*m.prompt(), _ = m.prompt().Update(msg)
	// Show completion dialog with files
	m.showCompletionDialog = true
	m.completionMode = "file"
	files, err := utils.GetFileTree(".")
	if err != nil {
		m.tabs.Content().Chat.AddMessage(fmt.Sprintf("Error scanning files: %v", err))
	} else {
		m.updateFileCompletions(files)
	}
	m.completions.Show()
	return m, nil
}

// handleShellCommand executes a shell command using the run_shell_command tool
func (m TUIModel) handleShellCommand(command string) (tea.Model, tea.Cmd) {
	// Extract the shell command (everything after !)
	shellCmd := strings.TrimSpace(strings.TrimPrefix(command, "!"))
	if shellCmd == "" {
		m.commandLine.AddToast("No command specified after !", "error", time.Second*3)
		m.prompt().Focus()
		return m, nil
	}

	// One interactive command at a time: a second `:!` while one runs would
	// orphan the first command's cancel func and confuse the progress view.
	if m.status.commandRunning {
		m.commandLine.AddToast("A shell command is already running — CTRL-C to cancel it", "warning", 3*time.Second)
		m.prompt().Focus()
		return m, nil
	}

	// The submitting tab is captured once, at submit time: the `$ command`
	// line, live progress and the eventual result all belong to this tab, even
	// if the Ruler switches tabs while the command runs.
	submitTarget := m.tabs.ActiveTab().Target

	m.tabs.Content().Chat.AddToRawHistory("SHELL_COMMAND", shellCmd)

	// Make session active so chat is visible (not welcome screen)
	m.sessionActive = true

	// Display the command in chat similar to a shell prompt
	m.tabs.Content().Chat.AddShellCommandInput(shellCmd)

	// Start the stopwatch shown in the status bar.
	m.status.StartCommand()
	timerTick := m.commandTimerCmd()

	// The command runs under a cancellable context so CTRL-C kills the
	// running command immediately (issue #169).
	cmdCtx, cancel := context.WithCancelCause(context.Background())
	m.shellCmdCancel = cancel

	court := m.court
	// Execute the shell command using the current shell runner (sandbox or host)
	run := func() tea.Msg {
		// User-initiated commands never need approval. ChannelID routes the
		// live CommandProgressMsg to the submitting tab, exactly like an
		// agent tool call's progress.
		params := runners.Input{
			Command:        shellCmd,
			Description:    "User shell command",
			BypassApproval: true, // User explicitly requested this command
			ChannelID:      submitTarget,
		}

		output, err := court.RunShellCommand(cmdCtx, params)

		// The runner reports a plain context.Canceled, which cannot tell a
		// ruler interrupt from any other cancellation. The TUI owned the
		// cancel cause, so it re-attaches it here and the result handler can
		// then render a CTRL-C as "Command cancelled" instead of a runner
		// error.
		if cause := context.Cause(cmdCtx); cause != nil {
			err = cause
		}

		return shellCommandResultMsg{
			command:  shellCmd,
			output:   output.Output,
			exitCode: output.ExitCode,
			err:      err,
			target:   submitTarget,
		}
	}

	return m, tea.Batch(timerTick, run)
}

// commandTimerInterval is the stopwatch refresh actually in force for this
// model: the configured interval when set, else the production default. Tests
// shorten it so a tick-driven assertion does not wait out the real interval.
func (m *TUIModel) commandTimerInterval() time.Duration {
	if m.config != nil && m.config.UI.CommandTimerInterval > 0 {
		return m.config.UI.CommandTimerInterval
	}
	return config.DefaultCommandTimerInterval
}

// commandTimerCmd schedules the next stopwatch refresh while a shell command
// is in flight. It stops re-arming once the command finishes.
func (m *TUIModel) commandTimerCmd() tea.Cmd {
	if !m.status.commandRunning {
		return nil
	}
	return tea.Tick(m.commandTimerInterval(), func(time.Time) tea.Msg { return commandTimerTickMsg{} })
}

// handleWindowSizeMsg handles window resize events
func (m TUIModel) handleWindowSizeMsg(msg tea.WindowSizeMsg) (tea.Model, tea.Cmd) {
	m.width = msg.Width
	m.height = msg.Height
	m.updateComponentDimensions()

	// A resize changes the answering geometry, so the "shown whole" verdict a
	// gate's tab copy was suppressed on may no longer hold. Re-make the decision
	// against the new geometry: without this the prompt can start windowing a
	// document whose only full copy was never written (R5, e1146).
	m.reconcilePresentedGates()

	return m, nil
}

// handleCustomMessages handles all custom message types
func (m TUIModel) handleCustomMessages(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case SubmitPromptMsg:
		var cmds []tea.Cmd
		content := msg.Prompt

		// Chat-capture wins: the Ruler chose "Chat" on a specific gate, so the
		// next submitted prompt belongs to *that* request. Checked before the
		// channel map so a two-gate session cannot answer the older one.
		if m.pendingZhengmingChatRequestID != "" {
			requestID := m.pendingZhengmingChatRequestID
			m.pendingZhengmingChatRequestID = ""
			m.retireAnsweredGate(requestID)
			m.tabs.Content().Chat.AddUserMessage(content)
			m.tabs.Content().Chat.AddToRawHistory("USER", content)
			m.handleAnsweringComplete(AnsweredMsg{RequestID: requestID, Answers: []string{content}})
			return m, nil
		}

		// A zhengming is pending on the active ritual tab: deliver the typed
		// text as the answer before anything else. Do not pause the ritual,
		// load a session, or submit a prompt — the blocked ask_ruler resumes
		// when answered. The active gate wins over arrival order, so a reply is
		// never delivered to a request the Ruler was not looking at.
		if tab := m.tabs.ActiveTab(); tab != nil {
			if requestID := m.answerableGateOn(tab.Target); requestID != "" {
				m.retireAnsweredGate(requestID)
				m.tabs.ChatByTab(tab.Target).AddUserMessage(content)
				m.tabs.ChatByTab(tab.Target).AddToRawHistory("USER", content)
				m.handleAnsweringComplete(AnsweredMsg{RequestID: requestID, Answers: []string{content}})
				return m, nil
			}
		}

		// Guard: block session start if not fully configured — show YES/NO
		// prompt (same as startup onboarding) instead of a toast
		obState := onboardingState(m.config)
		if obState != onboardingConfigured {
			m.pendingOnboarding = true
			return m, m.enterYesNoOrAuto(onboardingPromptText(obState), false)
		}

		// This logic is adapted from handleEnterKey
		m.commandLine.ClearToasts()
		m.repoInfo.RefreshDiff()

		if m.historySaved && m.historyCursor < len(m.sessionPromptHistory) {
			entry := m.sessionPromptHistory[m.historyCursor]
			m.stopStreamingTab(m.tabs.ActiveTab().Target)
			if m.court != nil {
				_ = m.court.RollbackSession(m.currentTabTarget(), entry.SessionSnapshot)
			}
			m.tabs.Content().Chat.TruncateTo(entry.ChatSnapshot)
			m.tabs.Content().Chat.ClearToolCallMessageIndex()
			m.historySaved = false
		}

		m.tabs.Content().Chat.AddToRawHistory("USER", content)
		chatSnapshot := len(m.tabs.Content().Chat.Messages)
		state, hasSession := m.currentSessionState()
		var sessionSnapshot int
		if hasSession {
			sessionSnapshot = state.MessageSnapshot
		}
		if m.historyCursor < len(m.sessionPromptHistory) {
			m.sessionPromptHistory = m.sessionPromptHistory[:m.historyCursor]
		}
		m.tabs.Content().Chat.AddUserMessage(content)
		if m.court != nil {
			if hasSession {
				m.autoCompactIfNeeded(state)
			}

			m.sessionActive = true
			if waitCmd := m.startWaitingForResponse(); waitCmd != nil {
				cmds = append(cmds, waitCmd)
			}
			ctx := m.tabs.ActiveTab().Ctx

			// Get context files from session (populated via @ references)
			var contextFiles map[string]string
			if hasSession {
				contextFiles = state.ContextFiles
			}
			courtCmd := m.submitToCourt(ctx, content, contextFiles)
			cmds = append(cmds, courtCmd)
		} else {
			m.commandLine.AddToast("No model configured. Use :model to select a model", "error", time.Second*5)
		}
		m.sessionPromptHistory = append(m.sessionPromptHistory, promptHistoryEntry{
			Prompt:          content,
			SessionSnapshot: sessionSnapshot,
			ChatSnapshot:    chatSnapshot,
		})
		m.historyCursor = len(m.sessionPromptHistory)
		m.historySaved = false
		m.historyPendingPrompt = ""

		if m.persistentPromptHistory != nil {
			if err := m.persistentPromptHistory.Append(content); err != nil {
				slog.Warn("failed to save prompt to history", "error", err)
			}
		}

		return m, tea.Batch(cmds...)

	case runners.ToolCallScheduledMsg:
		chat, ok := m.addressedChat(msg.ChannelID, "ToolCallScheduledMsg", msg.ToolName)
		if !ok {
			return m, nil
		}
		chat.AddToRawHistory("TOOL_SCHEDULED", fmt.Sprintf("%s with input: %s", msg.ToolName, msg.Input))
		chat.HandleToolCallScheduled(msg)
		return m, m.maybeScheduleRenderTick(chat)

	case runners.ToolCallExecutingMsg:
		chat, ok := m.addressedChat(msg.ChannelID, "ToolCallExecutingMsg", msg.ToolName)
		if !ok {
			return m, nil
		}
		chat.AddToRawHistory("TOOL_EXECUTING", fmt.Sprintf("%s with input: %s", msg.ToolName, msg.Input))
		chat.HandleToolCallExecuting(msg)
		return m, m.maybeScheduleRenderTick(chat)

	case runners.ToolCallSuccessMsg:
		chat, ok := m.addressedChat(msg.ChannelID, "ToolCallSuccessMsg", msg.ToolName)
		if !ok {
			return m, nil
		}
		chat.AddToRawHistory("TOOL_SUCCESS", fmt.Sprintf("%s\nInput: %s\nOutput: %s", msg.ToolName, msg.Input, msg.Result))
		chat.HandleToolCallSuccess(msg)
		m.repoInfo.RefreshDiffWithTTL(500 * time.Millisecond)
		return m, m.maybeScheduleRenderTick(chat)

	case runners.ToolCallErrorMsg:
		chat, ok := m.addressedChat(msg.ChannelID, "ToolCallErrorMsg", msg.ToolName+": "+msg.Error)
		if !ok {
			m.toastDroppedFailure(msg.ChannelID, fmt.Sprintf("tool %s failed: %s", msg.ToolName, msg.Error))
			return m, nil
		}
		chat.AddToRawHistory("TOOL_ERROR", fmt.Sprintf("%s\nInput: %s\nError: %v", msg.ToolName, msg.Input, msg.Error))
		chat.HandleToolCallError(msg)
		return m, m.maybeScheduleRenderTick(chat)

	case court.RulerRevisionMsg:
		// The Ruler's revision settles the scheduled tool call it interrupted:
		// the 📋 line becomes the ✎ revision notice.
		chat, ok := m.addressedChat(msg.ChannelID, "RulerRevisionMsg", msg.Message)
		if !ok {
			return m, nil
		}
		chat.AddToRawHistory("RULER_REVISION", msg.Message)
		chat.HandleRulerRevision(msg)
		return m, m.maybeScheduleRenderTick(chat)

	case runners.ToolCallAbortedMsg:
		chat, ok := m.addressedChat(msg.ChannelID, "ToolCallAbortedMsg", msg.ToolName+": "+msg.Reason)
		if !ok {
			m.toastDroppedFailure(msg.ChannelID, fmt.Sprintf("tool %s aborted: %s", msg.ToolName, msg.Reason))
			return m, nil
		}
		chat.AddToRawHistory("TOOL_ABORTED", fmt.Sprintf("%s\nInput: %s\nReason: %s", msg.ToolName, msg.Input, msg.Reason))
		chat.HandleToolCallAborted(msg)
		return m, m.maybeScheduleRenderTick(chat)

	case errMsg:
		chat := m.tabs.Content().Chat
		chat.AddToRawHistory("ERROR", fmt.Sprintf("%v", msg.err))
		chat.AddMessage(fmt.Sprintf("Error: %v", msg.err))

	case court.StreamStartMsg:
		// A start can outlive its tab (the ruler closed it mid-stream).
		// Ignore it: SetStreamingTabByTab would otherwise mark the active tab.
		if m.tabs.TabByTarget(msg.ChannelID) == nil {
			if msg.ChannelID != "" {
				logAddressedDrop(msg.ChannelID, "StreamStartMsg", "")
			}
			return m, nil
		}
		// Streaming has started — capture edict ID for multi-turn
		m.tabs.SetStreamingTabByTab(msg.ChannelID)
		if msg.EdictID != 0 {
			m.currentEdictKey = m.court.EdictKey(msg.EdictID)
			m.tabs.SetActiveEdictID(msg.EdictID)
		}
		chat := m.tabs.ChatByTab(msg.ChannelID)
		chat.AddToRawHistory("STREAM_START", "AI streaming response started")
		slog.Debug("streamStartMsg", "starting_stream", true, "edict_id", msg.EdictID)
		m.status.ClearError() // Clear any previous error state

	case court.StreamCompleteMsg:
		tab := m.tabs.TabByTarget(msg.ChannelID)
		if tab == nil {
			// The tab is gone; only drop this channel's bookkeeping — the
			// addressed event still leaves its record.
			if msg.ChannelID != "" {
				logAddressedDrop(msg.ChannelID, "StreamCompleteMsg", msg.LingID)
			}
			m.forgetLings(msg.ChannelID, false)
			if !m.tabs.AnyStreaming() {
				m.stopWaitingForResponse()
			}
			return m, nil
		}
		chat := tab.Content.Chat
		chat.AddToRawHistory("STREAM_COMPLETE", "AI streaming response completed")
		slog.Debug("streamCompleteMsg", "messages_count", len(chat.Messages))

		// A multi-ling edict tab interleaves several lings' blocks. Only the
		// ling named by the message is done: finalize its block alone and keep
		// the tab streaming until the last ling finishes.
		if msg.LingID != "" && m.clearLingStreaming(msg.ChannelID, msg.LingID) {
			if isFailure := chat.FinalizeLingAIMessages(msg.LingID); isFailure {
				slog.Debug("AI response marked as failure", "ling_id", msg.LingID)
			}
			return m, nil
		}

		m.tabs.ClearStreamingByTab(msg.ChannelID)
		m.forgetLings(msg.ChannelID, false) // channel-wide completion closes any leftover blocks
		if !m.tabs.AnyStreaming() {
			m.stopWaitingForResponse()
		}

		// Finalize the last AI message with success/failure prefix. An
		// attributed tab may still hold earlier lings' blocks, so finalize them
		// all rather than only whichever landed last.
		var isFailure bool
		if chat.HasAttributedMessages() {
			isFailure = chat.FinalizeLingAIMessages("")
		} else {
			isFailure = chat.FinalizeLastAIMessage()
		}
		if isFailure {
			slog.Debug("AI response marked as failure")
		}

		// Run guardrail callback if one was set
		var guardrailCmd tea.Cmd
		if m.streamCompleteCallback != nil {
			slog.Debug("running stream complete callback")
			guardrailCmd = m.streamCompleteCallback(&m)
			m.streamCompleteCallback = nil // Clear after running
		}

		m.saveSession()
		m.repoInfo.RefreshDiff()

		return m, guardrailCmd

	case court.StreamInterruptedMsg:
		// Session already stopped — just reset UI state, don't re-cancel ctx.
		tab := m.tabs.TabByTarget(msg.ChannelID)
		if tab == nil {
			// Closed mid-stream: drop bookkeeping only, never the active tab's.
			if msg.ChannelID != "" {
				logAddressedDrop(msg.ChannelID, "StreamInterruptedMsg", msg.LingID)
			}
			m.forgetLings(msg.ChannelID, true)
			if !m.tabs.AnyStreaming() {
				m.stopWaitingForResponse()
			}
			m.streamCompleteCallback = nil
			return m, nil
		}
		chat := tab.Content.Chat
		chat.AddToRawHistory("STREAM_INTERRUPTED", fmt.Sprintf("AI streaming interrupted, partial content: %s", msg.PartialContent))
		// Suppress the "ABORTED" message when the ritual tab is in chat mode
		// (paused for ruler interjection) — the step was intentionally
		// interrupted, not aborted. The pause message already told the user.
		if isRitualChannel(msg.ChannelID) {
			if tab := m.tabs.TabByTarget(msg.ChannelID); tab != nil && tab.ChatMode {
				slog.Debug("streamInterruptedMsg suppressed (ritual paused)", "channel", msg.ChannelID)
			} else {
				chat.AddMessage(lingBanner(chat, msg.LingID, systemPrefix+"ABORTED"))
			}
		} else {
			chat.AddMessage(lingBanner(chat, msg.LingID, systemPrefix+"ABORTED"))
		}
		slog.Debug("streamInterruptedMsg", "partial_content_length", len(msg.PartialContent))
		if msg.LingID != "" && m.forgetLing(msg.ChannelID, msg.LingID, true) {
			// Sibling lings are still working: keep the tab (and the wait
			// indicator) alive, and leave the completion callback armed for
			// whichever ling finishes last.
			m.repoInfo.RefreshDiff()
			return m, nil
		}
		m.tabs.ClearStreamingByTab(msg.ChannelID)
		m.forgetLings(msg.ChannelID, true) // channel-wide interrupt closes every ling's block
		if !m.tabs.AnyStreaming() {
			m.stopWaitingForResponse()
		}
		m.streamCompleteCallback = nil // Clear callback on interrupt
		m.repoInfo.RefreshDiff()

	case court.StreamContextOverflowMsg:
		// Context overflow that recovery could not fit. Distinct from a
		// generic model error: the session stays alive, the prompt is
		// recoverable, and we show an actionable hint instead of SetError.
		tab := m.tabs.TabByTarget(msg.ChannelID)
		if tab == nil {
			if msg.ChannelID != "" {
				logAddressedDrop(msg.ChannelID, "StreamContextOverflowMsg", msg.LingID)
			}
			m.forgetLings(msg.ChannelID, true)
			if !m.tabs.AnyStreaming() {
				m.stopWaitingForResponse()
			}
			m.streamCompleteCallback = nil
			return m, nil
		}
		chat := tab.Content.Chat
		chat.AddToRawHistory("STREAM_CONTEXT_OVERFLOW", fmt.Sprintf("context window exceeded: %d", msg.Window))
		slog.Warn("court.StreamContextOverflowMsg", "window", msg.Window, "channel", msg.ChannelID)

		var hint string
		if msg.Window > 0 {
			hint = fmt.Sprintf("Context window %d exceeded — use :compact or :new", msg.Window)
		} else {
			hint = "Context window exceeded — use :compact or :new"
		}
		chat.AddMessage(fmt.Sprintf("\n%s⚠️  %s", systemPrefix, hint))
		m.commandLine.AddToast(hint, "warning", time.Second*5)
		// Leave the session usable: reset streaming state but do not SetError.
		// A ling that overflowed is dead and its block must be closed;
		// sibling lings are untouched and still finish normally.
		if msg.LingID != "" && m.forgetLing(msg.ChannelID, msg.LingID, true) {
			m.repoInfo.RefreshDiff()
			return m, nil
		}
		m.forgetLings(msg.ChannelID, true)
		m.clearStreamingTab(msg.ChannelID)
		m.streamCompleteCallback = nil // Clear callback on overflow (no completion will follow)
		m.repoInfo.RefreshDiff()

	case court.StreamRetryWarnMsg:
		// Transient provider error; the session is retrying with backoff.
		// Warning only: no error status, no forgotten lings, the tab keeps
		// streaming so the retried response renders in place.
		tab := m.tabs.TabByTarget(msg.ChannelID)
		if tab == nil {
			if msg.ChannelID != "" {
				logAddressedDrop(msg.ChannelID, "StreamRetryWarnMsg", msg.LingID)
			}
			return m, nil
		}
		chat := tab.Content.Chat
		chat.AddToRawHistory("STREAM_RETRY_WARN", fmt.Sprintf("transient provider error: %v", msg.Err))
		slog.Warn("court.StreamRetryWarnMsg", "error", msg.Err, "attempt", msg.Attempt, "max", msg.Max, "backoff", msg.Backoff, "channel", msg.ChannelID)
		warn := fmt.Sprintf("⚠️  transient provider error (%v), retrying in %s (attempt %d/%d)",
			msg.Err, msg.Backoff, msg.Attempt, msg.Max)
		chat.AddMessage(lingBanner(chat, msg.LingID, fmt.Sprintf("\n%s%s", systemPrefix, warn)))
		m.commandLine.AddToast(warn, "warning", 3*time.Second)

	case court.StreamErrorMsg:
		tab := m.tabs.TabByTarget(msg.ChannelID)
		if tab == nil {
			// The tab was closed mid-stream (a cancel reports back as an
			// error). Drop this channel's bookkeeping and never render into
			// another channel's conversation.
			if msg.ChannelID != "" {
				logAddressedDrop(msg.ChannelID, "StreamErrorMsg", fmt.Sprintf("%v", msg.Err))
			}
			m.forgetLings(msg.ChannelID, true)
			if !m.tabs.AnyStreaming() {
				m.stopWaitingForResponse()
			}
			m.streamCompleteCallback = nil
			return m, nil
		}
		chat := tab.Content.Chat
		chat.AddToRawHistory("STREAM_ERROR", fmt.Sprintf("AI streaming error: %v", msg.Err))
		slog.Error("court.StreamErrorMsg", "error", msg.Err)
		if msg.LingID != "" {
			chat.MarkLingErrorReported(msg.LingID)
		}

		connErr := isConnError(msg.Err)

		// Show partial content as a dimmed block if any was accumulated
		if strings.TrimSpace(msg.PartialContent) != "" {
			dimStyle := lipgloss.NewStyle().Foreground(globalTheme.DimTextColor)
			chat.AddMessage(dimStyle.Render(msg.PartialContent))
		}

		if connErr {
			friendlyErr := friendlyConnError(msg.Err)
			chat.AddMessage(lingBanner(chat, msg.LingID, fmt.Sprintf("\n%s⚠️  %s", systemPrefix, friendlyErr)))
			chat.AddMessage(fmt.Sprintf("%s[Reconnecting… Your last message will be retried.]", systemPrefix))
			m.commandLine.AddToast(friendlyErr+" — Reconnecting…", "warning", time.Second*5)
			// Reset status but don't show error icon for connection drops.
			// Only the failed ling is forgotten; its siblings keep streaming.
			if msg.LingID != "" && m.forgetLing(msg.ChannelID, msg.LingID, true) {
				m.repoInfo.RefreshDiff()
				return m, nil
			}
			m.forgetLings(msg.ChannelID, true) // channel-wide failure closes every ling's block
			m.clearStreamingTab(msg.ChannelID)
			m.repoInfo.RefreshDiff()
		} else {
			fullError := fmt.Sprintf("Model Error: %v", msg.Err)
			chat.AddMessage(lingBanner(chat, msg.LingID, fmt.Sprintf("\n%s❌ %s", systemPrefix, fullError)))
			m.commandLine.AddToast(fullError, "error", time.Second*5)
			m.status.SetError()
			// A ling failure is not the tab's failure: forget just that ling
			// and let its siblings finish, so a later completion still stops
			// the tab and runs the guardrail callback.
			if msg.LingID != "" && m.forgetLing(msg.ChannelID, msg.LingID, true) {
				m.repoInfo.RefreshDiff()
				return m, nil
			}
			m.forgetLings(msg.ChannelID, true) // channel-wide failure closes every ling's block
			m.clearStreamingTab(msg.ChannelID)
			m.repoInfo.RefreshDiff()
		}

		// Struck by the Chancellor's ruling on edict 994: this commented-out
		// branch referenced a streamMaxTurnsExceededMsg type that does not exist
		// anywhere in the tree, so it could never be enabled as written. A
		// max-turns feature needs a design (and its own edict), not a TODO.
	case court.StreamMaxTokensReachedMsg:
		// Max tokens reached, mark session as inactive and show warning
		tab := m.tabs.TabByTarget(msg.ChannelID)
		if tab == nil {
			if msg.ChannelID != "" {
				logAddressedDrop(msg.ChannelID, "StreamMaxTokensReachedMsg", msg.LingID)
			}
			m.forgetLings(msg.ChannelID, false)
			if !m.tabs.AnyStreaming() {
				m.stopWaitingForResponse()
			}
			m.streamCompleteCallback = nil
			return m, nil
		}
		chat := tab.Content.Chat
		chat.AddToRawHistory("STREAM_MAX_TOKENS_REACHED", fmt.Sprintf("AI response truncated due to length limit: %s", msg.Content))
		slog.Warn("streamMaxTokensReachedMsg", "content_length", len(msg.Content))
		chat.AddMessage(lingBanner(chat, msg.LingID, "\n\n⚠️  Response truncated due to length limit"))
		// Session already stopped — just reset UI state, don't re-cancel ctx.
		// The truncated ling is done; close its block and leave siblings alone.
		if msg.LingID != "" && m.forgetLing(msg.ChannelID, msg.LingID, false) {
			m.repoInfo.RefreshDiff()
			return m, nil
		}
		m.forgetLings(msg.ChannelID, false)
		m.clearStreamingTab(msg.ChannelID)
		m.streamCompleteCallback = nil // Clear callback on max tokens
		m.repoInfo.RefreshDiff()

	// Court streaming message handlers
	case court.StreamChunkMsg:
		// Auto-create a ritual tab for "e<N>" channels that don't have one yet
		if isRitualChannel(msg.ChannelID) {
			m.addTab(ritualTabLabel(msg.ChannelID), "ritual", msg.ChannelID, nil)
		}
		// A chunk is only ever delivered to its own channel's tab. When the
		// ruler closed that tab mid-stream, the daemon may still emit a few
		// in-flight chunks; ChatByTab would fall back to the ACTIVE tab and
		// plant one edict's output in another edict's conversation. Drop them.
		// A chunk with no channel is not from a session at all (tests, local
		// callers); it keeps routing to the active tab as it always did.
		tab := m.tabs.TabByTarget(msg.ChannelID)
		if tab == nil && msg.ChannelID != "" {
			logAddressedDrop(msg.ChannelID, "StreamChunkMsg", msg.LingID)
			return m, nil
		}
		// Drop chunks for tabs the ruler already cancelled; the daemon may
		// still emit a few in-flight chunks before its ctx-cancel lands. This
		// holds for attributed chunks too: a cancelled tab must not be
		// resurrected by a ling's late output.
		//   * Cancelled is tracked explicitly (Tab.Stopped), never inferred:
		//     a "never started" tab (a fresh ritual tab, a ling's very first
		//     chunk) is not cancelled and must accept its output.
		//   * Unattributed chunks additionally keep the old "only while
		//     streaming" rule, so no existing rendering path changes.
		if tab != nil && (tab.Stopped || (msg.LingID == "" && !tab.Streaming)) {
			return m, nil
		}
		if msg.LingID != "" && msg.ChannelID != "" {
			m.markLingStreaming(msg.ChannelID, msg.LingID)
		}
		// Handle text chunks from Court — route to correct tab
		chat := m.tabs.ChatByTab(msg.ChannelID)
		if msg.Reasoning != "" {
			chat.AddToRawHistory("COURT_REASONING", lingAttributed(msg, msg.Reasoning))
			chat.AddThinkingChunkOwned(msg.Reasoning, msg.LingID, msg.MinisterID)
		}
		if msg.Text != "" {
			chat.AddToRawHistory("COURT_TEXT", lingAttributed(msg, msg.Text))
			chat.AddAIChunkOwned(msg.Text, msg.LingID, msg.MinisterID)
		}
		m.status.AddStreamChars(len(msg.Text) + len(msg.Reasoning))
		m.status.SetVerified() // LLM returned content — provider is confirmed working
		m.status.ContextPercent = msg.PercentContextUsed
		var cmds []tea.Cmd
		// Schedule the debounce tick if dirty and none pending
		if cmd := m.maybeScheduleRenderTick(chat); cmd != nil {
			cmds = append(cmds, cmd)
		}
		if m.tabs.AnyStreaming() {
			m.waitingStart = time.Now()
			if !m.waitingForResponse {
				cmds = append(cmds, m.startWaitingForResponse())
			}
		}
		return m, tea.Batch(cmds...)

	case chatRenderTickMsg:
		// Debounce tick fired — flush every dirty chat. Chunks can land on a
		// non-active tab, so flushing only Content().Chat misses them.
		m.renderTickPending = false
		flushStart := time.Now()
		m.tabs.FlushDirtyChats()
		m.lastFlushCost = time.Since(flushStart)

	case court.MinisterInvokingMsg:
		chat, ok := m.addressedChat(msg.ChannelID, "MinisterInvokingMsg", msg.MinisterID)
		if !ok {
			return m, nil
		}
		chat.AddToRawHistory("MINISTER_INVOKING",
			fmt.Sprintf("Minister %s invoked for edict %d", msg.MinisterID, msg.EdictKey.ID))
		taskPreview := msg.Task
		if len(taskPreview) > 60 {
			taskPreview = taskPreview[:57] + "..."
		}
		chat.AddMessage(fmt.Sprintf("%s:  %s", msg.MinisterID, taskPreview))
		chat.Indent++
		return m, nil

	case court.MinisterCompletedMsg:
		chat, ok := m.addressedChat(msg.ChannelID, "MinisterCompletedMsg", msg.MinisterID)
		if !ok {
			if msg.Error != nil {
				m.toastDroppedFailure(msg.ChannelID, fmt.Sprintf("minister %s failed: %v", msg.MinisterID, msg.Error))
			}
			m.clearStreamingTab(msg.ChannelID)
			return m, nil
		}
		if msg.Error != nil {
			chat.AddToRawHistory("MINISTER_FAILED",
				fmt.Sprintf("Minister %s failed: %v", msg.MinisterID, msg.Error))
			chat.AddMessage(fmt.Sprintf("%s%s %s failed: %v", systemPrefix, completeFailurePrefix, msg.MinisterID, msg.Error))
			// A failed minister's session has already stopped; release the
			// streaming flag so the tab becomes closable.
			m.clearStreamingTab(msg.ChannelID)
		} else {
			chat.AddToRawHistory("MINISTER_COMPLETED",
				fmt.Sprintf("Minister %s completed", msg.MinisterID))
			chat.AddMessage(fmt.Sprintf("%s%s %s completed", systemPrefix, checkPrefix, msg.MinisterID))
		}
		if chat.Indent > 0 {
			chat.Indent--
		}
		return m, nil

	case court.RitualStepMsg:
		// Attribution guard (incident 6c763d82ec035aa6): daemon startup
		// recovery replays terminal events for stale/sealed edicts, and those
		// must never render as a different tab's result.
		if isTerminalRitualStatus(msg.Status) {
			// A terminal event for an execution this tab is provably not
			// streaming: drop the chat rendering, keeping only a raw-history
			// note so the debug trail shows it was seen and attributed away.
			if m.staleTerminalEvent(msg.ChannelID, msg.ExecutionID) {
				slog.Debug("ritual terminal event ignored (stale execution)",
					"channel", msg.ChannelID, "status", msg.Status,
					"event_execution_id", msg.ExecutionID,
					"tab_execution_id", m.tabExecutionIDs[msg.ChannelID])
				return m, nil
			}
			// No tab of its own: label the event with its channel in the active
			// chat rather than falling through onto the current tab and dressing
			// a stale recovery event as that tab's result. A real terminal
			// failure stays visible; attribution is explicit.
			if m.tabs.TabByTarget(msg.ChannelID) == nil {
				active := m.tabs.Content().Chat
				active.AddToRawHistory("RITUAL_STEP_UNROUTED",
					fmt.Sprintf("Ritual %s on %s: %s", msg.RitualName, msg.ChannelID, msg.Status))
				active.AddMessage(fmt.Sprintf("%s⚠️  Ritual %s [%s] %s — this event belongs to another channel",
					systemPrefix, msg.RitualName, msg.ChannelID, msg.Status))
				return m, nil
			}
		}
		// Auto-create a ritual tab for "e<N>" channels that don't have one yet
		if isRitualChannel(msg.ChannelID) {
			m.addTab(ritualTabLabel(msg.ChannelID), "ritual", msg.ChannelID, nil)
		}
		// A non-terminal step for a channel with no tab (e.g. "rites") is
		// dropped with a slog record — never painted into the active tab.
		chat, ok := m.addressedChat(msg.ChannelID, "RitualStepMsg", msg.RitualName+"/"+msg.Status)
		if !ok {
			return m, nil
		}
		chat.AddToRawHistory("RITUAL_STEP",
			fmt.Sprintf("Ritual %s step %s [%d/%d] %s",
				msg.RitualName, msg.StepName, msg.StepIndex+1, msg.TotalSteps, msg.Status))
		switch msg.Status {
		// The status-string switch here is a pending Msg-type refactor: tracked
		// as ling 28c7117530f074f0, deliberately not folded into this routing
		// change.
		case "info":
			chat.AddMessage(fmt.Sprintf("  %s", msg.Message))
		case "queued":
			if msg.WaitOn == court.BlessedBranchWaitOn {
				// A repo-scoped wait: name the blessed branch, not "another
				// ritual" — the blocker is another edict's merge, not this
				// edict's own ritual.
				text := fmt.Sprintf("⏳ Merge for edict %d queued — waiting for another merge to finish", msg.EdictID)
				m.commandLine.AddToast(text, "warning", 3*time.Second)
				queueMsg := fmt.Sprintf("⏳ Merge for edict %d queued at %s", msg.EdictID, time.Now().Format("15:04:05"))
				if msg.QueueLen > 1 {
					queueMsg += fmt.Sprintf(" — position %d in queue", msg.QueueLen)
				} else {
					queueMsg += " — waiting for another merge to finish"
				}
				chat.AddMessage(queueMsg)
				break
			}
			text := fmt.Sprintf("⏳ Ritual %s queued for edict %d — waiting for another ritual to finish",
				msg.RitualName, msg.EdictID)
			m.commandLine.AddToast(text, "warning", 3*time.Second)
			queueMsg := fmt.Sprintf("⏳ Queued at %s", time.Now().Format("15:04:05"))
			if msg.QueueLen > 1 {
				queueMsg += fmt.Sprintf(" — position %d in queue", msg.QueueLen)
			} else {
				queueMsg += " — waiting for active ritual to finish"
			}
			chat.AddMessage(queueMsg)
		case "started":
			// Track the minister running the current step for ruler interjection
			if msg.MinisterID != "" {
				m.tabs.SetTabMinister(msg.ChannelID, msg.MinisterID)
			}
			// Record which execution this tab is streaming, so terminal events
			// replayed for another (stale) execution can be recognised as such.
			m.setTabExecutionID(msg.ChannelID, msg.ExecutionID)
			text := ""
			if msg.StepName == "" {
				text = fmt.Sprintf("%sRitual %s started",
					ritualPrefix, msg.RitualName)
				if msg.EdictID != 0 {
					text = fmt.Sprintf("%s for edict %d",
						text, msg.EdictID)
				}
				// Mark the tab as streaming so CTRL-C can cancel the ritual
				m.tabs.SetStreamingTabByTab(msg.ChannelID)
			} else if msg.ForkItem != "" {
				text = fmt.Sprintf("  ⚙ %s [%s]: %s", msg.StepName, msg.ForkItem, msg.Message)
				// Re-set streaming flag for each step, since a prior step's
				// StreamCompleteMsg clears it and would cause chunks to drop.
				m.tabs.SetStreamingTabByTab(msg.ChannelID)
			} else {
				if msg.TotalSteps == 1 {
					text = fmt.Sprintf("single step: %s", msg.StepName)
				} else {
					text = fmt.Sprintf("step: %d/%d: %s",
						msg.StepIndex+1, msg.TotalSteps, msg.StepName)
					if msg.Message != "" {
						text = text + " - " + msg.Message
					}
				}
				// A pass opened by the Ruler's revision reads as a revision pass,
				// not as the ritual resetting to step 1.
				if msg.RevisionPass {
					text = revisionPassPrefix + " " + text
				}
				// Re-set streaming flag for each step, since a prior step's
				// StreamCompleteMsg clears it and would cause chunks to drop.
				m.tabs.SetStreamingTabByTab(msg.ChannelID)
			}
			chat.AddMessage(text)
			if msg.StepName == "" {
				chat.Indent++
			}
		case "completed":
			if msg.Message != "" {
				chat.AddMessage(fmt.Sprintf("  %s %s", checkPrefix, msg.Message))
			} else {
				chat.AddMessage(fmt.Sprintf("  Completed: %s of %s", msg.StepName, msg.RitualName))
			}
			// Step finished; release the streaming flag (next step's
			// "started" will re-assert it).
			m.clearStreamingTab(msg.ChannelID)
		case "failed":
			text := fmt.Sprintf("  Failed: %s of %s", msg.StepName, msg.RitualName)
			if msg.Message != "" {
				text += " - " + msg.Message
			}
			chat.AddMessage(text)
			m.clearStreamingTab(msg.ChannelID)
		case "revised":
			// A Ruler revision is his decision, not a step failure, and it is
			// already rendered by the ✎ revision notice that settles the
			// scheduled tool call (RulerRevisionMsg) — printing it again here
			// would show the act twice. Only the streaming flag is released.
			m.clearStreamingTab(msg.ChannelID)
		case "aborted":
			chat.AddMessage(fmt.Sprintf("  Aborted: %s of %s", msg.StepName, msg.RitualName))
			m.clearStreamingTab(msg.ChannelID)
		case "retrying":
			chat.AddMessage(fmt.Sprintf("  Retrying: %s of %s", msg.StepName, msg.RitualName))
		case "ritual_completed":
			m.tabs.SetTabChatMode(msg.ChannelID, false)
			text := fmt.Sprintf("%sRitual %s for edict %d completed in %s",
				ritualPrefix, msg.RitualName, msg.EdictID, msg.Message)
			chat.AddMessage(text)
			chat.Indent--
			m.clearStreamingTab(msg.ChannelID)
			m.clearTabExecutionID(msg.ChannelID)
		case "ritual_failed":
			m.tabs.SetTabChatMode(msg.ChannelID, false)
			chat.AddMessage(fmt.Sprintf("%s Ritual %s failed: %s", completeFailurePrefix, msg.RitualName, msg.Message))
			if chat.Indent > 0 {
				chat.Indent--
			}
			m.clearStreamingTab(msg.ChannelID)
			m.clearTabExecutionID(msg.ChannelID)
		case "ritual_aborted":
			m.tabs.SetTabChatMode(msg.ChannelID, false)
			chat.AddMessage(fmt.Sprintf("%s Ritual %s aborted: %s", completeFailurePrefix, msg.RitualName, msg.Message))
			if chat.Indent > 0 {
				chat.Indent--
			}
			m.clearStreamingTab(msg.ChannelID)
			m.clearTabExecutionID(msg.ChannelID)
		}
		return m, nil

	case court.EventNotificationMsg:
		// Court-wide notifications carry an edict's channel as a correlation
		// key, not as an address: the edict-created prompt must fire for an
		// edict that has no tab yet, and seal/gate notices belong on whatever
		// the Ruler is looking at. This handler is therefore deliberately NOT
		// converted to per-channel drop routing in edict 1167 — it lands on
		// the channel's own tab when one exists and on the active tab
		// otherwise, as it always has. The TODO marker at the intent-truncation
		// below stays out of scope for the same reason.
		chat := m.tabs.ChatByTab(msg.ChannelID)
		if chat == nil {
			chat = m.tabs.ActiveChat()
		}
		var cmds []tea.Cmd

		switch msg.EventType {
		case storage.EventCourtStarted:
			projectDir := ""
			if m.repoInfo != nil {
				projectDir = m.repoInfo.ProjectRoot
			}
			ms, err := ministers.LoadAllMinisters(projectDir)
			if err != nil {
				slog.Warn("failed to load ministers for greetings", "error", err)
			}
			initTabGreetings(&m.tabs, ms)
			return m, nil
		case storage.EventCourtReady:
			text := fmt.Sprintf("%sREADY at %s", courtPrefix, time.Now().Format("2 January, 3:04 PM MST"))
			chat.AddToRawHistory("CONTEXT", text)
			m.commandLine.AddToast(text, "info", 3*time.Second)
		case storage.EventEdictCreated:
			intent, _ := msg.Payload["intent"].(string)
			id := msg.EdictKey.ID
			if intent == "" {
				intent = "New edict"
			}
			// Truncate long intents for display
			// TODO: Replace it with and edict's summary
			if len(intent) > 60 {
				intent = intent[:57] + "..."
			}
			text := fmt.Sprintf("%sEdict %d Created: %s", "📜 ", id, intent)
			chat.AddToRawHistory("CONTEXT", text)
			m.commandLine.AddToast(text, "info", 3*time.Second)
			// Prompt the ruler to enact swift-strike
			m.pendingRitualEnact = &pendingRitualEnact{edictID: id, intent: intent}
			cmds = append(cmds, m.enterYesNoOrAuto(fmt.Sprintf("Enact swift-strike for edict %d?", id), true))
		case storage.EventEdictSealed:
			text := fmt.Sprintf("✅ Edict %d sealed and ascended to Heaven", msg.EdictKey.ID)
			chat.AddToRawHistory("CONTEXT", text)
			chat.AddMessage(text)
			m.commandLine.AddToast(text, "success", 3*time.Second)
		case storage.EventSealGranted:
			minister, _ := msg.Payload["minister_id"].(string)
			if minister == "" {
				minister = "Unknown"
			}
			realm, _ := msg.Payload["realm"].(string)
			if realm == "intent" {
				if minister == "ruler" {
					m.commandLine.AddToast(
						fmt.Sprintf("%s Edict %d intent approved", sealPrefix, msg.EdictKey.ID),
						"success", 4*time.Second,
					)
					return m, nil
				}
				if minister == "chancellor" {
					m.commandLine.AddToast(
						fmt.Sprintf("%s Chancellor sealed intent for edict %d", sealPrefix, msg.EdictKey.ID),
						"info", 4*time.Second,
					)
				}
				return m, nil
			}
			if minister == "ruler" {
				// Ruler's earth seal is final — show an ephemeral toast instead of
				// a lingering chat message.
				m.commandLine.AddToast(
					fmt.Sprintf("%s Edict %d sealed", sealPrefix, msg.EdictKey.ID),
					"success", 4*time.Second,
				)
				return m, nil
			}
			text := fmt.Sprintf("%sMinister %s sealed edict %d", sealPrefix, minister, msg.EdictKey.ID)
			// Re-query seals to show fresh seal chain with the minister's seal
			updatedSeals, err := m.court.GetEdictSeals(msg.EdictKey)
			if err != nil {
				text += fmt.Sprintf("\n  (failed to refresh seal chain: %v)", err)
			} else {
				text += fmt.Sprintf("\n  %s", renderSealChain(updatedSeals, 60))
			}
			chat.AddToRawHistory("CONTEXT", text)
			m.commandLine.AddToast(text, "success", 3*time.Second)
		case storage.EventLingStarted:
			if isRitualChannel(msg.ChannelID) {
				m.addTab(ritualTabLabel(msg.ChannelID), "ritual", msg.ChannelID, nil)
				chat = m.tabs.ChatByTab(msg.ChannelID)
			}
			lingID, _ := msg.Payload["ling_id"].(string)
			minister, _ := msg.Payload["minister"].(string)
			desc, _ := msg.Payload["description"].(string)
			if lingID != "" {
				chat.ClearLingErrorReported(lingID)
				banner := formatLingStartBanner(chat.LingLabel(lingID), minister, lingID, desc)
				chat.AddToRawHistory("LING_STARTED", banner)
				chat.AddMessage(banner)
			}
		case storage.EventLingFailed:
			lingID, _ := msg.Payload["ling_id"].(string)
			errText, _ := msg.Payload["error"].(string)
			if lingID != "" && errText != "" {
				if isRitualChannel(msg.ChannelID) {
					m.addTab(ritualTabLabel(msg.ChannelID), "ritual", msg.ChannelID, nil)
					chat = m.tabs.ChatByTab(msg.ChannelID)
				}
				if !chat.LingErrorReported(lingID) {
					banner := chat.lingPrefix(lingID) + "❌ " + errText
					chat.AddToRawHistory("LING_FAILED", banner)
					chat.AddMessage(banner)
				}
			}
		case storage.EventRitualCompleted:
			ritualName, _ := msg.Payload["ritual"].(string)
			duration, _ := msg.Payload["duration"].(string)
			m.commandLine.AddToast(
				fmt.Sprintf("✅ Ritual %s completed in %s", ritualName, duration),
				"success", 4*time.Second,
			)
			return m, nil
		case storage.EventManifestCommitted:
			text := fmt.Sprintf("🔨 Forge committed manifest for edict %d", msg.EdictKey.ID)
			chat.AddToRawHistory("CONTEXT", text)
			m.commandLine.AddToast(text, "info", 3*time.Second)
		case storage.EventZhengmingNeeded:
			summary, _ := msg.Payload["summary"].(string)
			if summary == "" {
				summary = "clarification needed"
			}
			chat.AddToRawHistory("EVENT_NOTIFICATION",
				fmt.Sprintf("Zhengming requested for edict %d: %s", msg.EdictKey.ID, summary))
			chat.AddMessage(fmt.Sprintf("❓ Zhengming requested for edict %d: %s", msg.EdictKey.ID, summary))
		case storage.EventZhengmingAnswered:
			if msg.EdictKey.ID == 0 {
				text := checkPrefix + " Zhengming answered for the court"
				chat.AddToRawHistory("CONTEXT", text)
				m.commandLine.AddToast(text, "info", 3*time.Second)
			} else {
				answer, _ := msg.Payload["answer"].(string)
				text := fmt.Sprintf("%sAnswered for e%d: %s", checkPrefix, msg.EdictKey.ID, answer)
				chat.AddToRawHistory("CONTEXT", text)
				m.commandLine.AddToast(text, "info", 3*time.Second)
			}
		case storage.EventEdictCancelled:
			text := fmt.Sprintf("⛔ Edict %d cancelled", msg.EdictKey.ID)
			chat.AddToRawHistory("CONTEXT", text)
			m.commandLine.AddToast(text, "info", 3*time.Second)
		case storage.EventWorktreeMergeFailed:
			// The seal is already recorded, so a bare success toast would hide
			// that the work never landed. Warn with a persistent chat line and
			// a longer-lived warning/error toast.
			reason, _ := msg.Payload["reason"].(string)
			if merged, _ := msg.Payload["merged"].(bool); merged {
				text := fmt.Sprintf("⚠️  Edict %d sealed; work merged but worktree cleanup failed: %s",
					msg.EdictKey.ID, reason)
				chat.AddToRawHistory("CONTEXT", text)
				chat.AddMessage(text)
				m.commandLine.AddToast(
					fmt.Sprintf("⚠️  Edict %d merged, cleanup failed", msg.EdictKey.ID),
					"warning", 8*time.Second)
				return m, nil
			}
			text := fmt.Sprintf("⚠️  Edict %d sealed but work NOT merged: %s", msg.EdictKey.ID, reason)
			chat.AddToRawHistory("CONTEXT", text)
			chat.AddMessage(text)
			m.commandLine.AddToast(
				fmt.Sprintf("⚠️  Edict %d sealed, work NOT merged", msg.EdictKey.ID),
				"error", 8*time.Second)
			return m, nil
		}

		if len(cmds) > 0 {
			return m, tea.Batch(cmds...)
		}
		return m, nil

	case court.StreamDoneMsg:
		// Pure bookkeeping sentinel: it carries no displayable content and is
		// consumed by the Court's own streaming lifecycle, so there is nothing
		// to render and nothing dropped to record — this handler's sole job is
		// to let the message pass without noise. The user-visible end of a
		// stream is StreamCompleteMsg, which does record a dropped tabless
		// channel (see above).
		return m, nil

	case court.EventsDrainedMsg:
		chat, ok := m.addressedChat(msg.ChannelID, "EventsDrainedMsg", fmt.Sprintf("%d event(s)", len(msg.Events)))
		if !ok {
			return m, nil
		}
		chat.AddMessage(fmt.Sprintf("%sRecovered %d event(s) from previous session:", systemPrefix, len(msg.Events)))
		for _, ev := range msg.Events {
			detail := fmt.Sprintf("%s  %s", systemPrefix, ev.EventType)
			if ev.EdictKey.ID != 0 {
				detail += fmt.Sprintf(" [edict:%s]", storage.EdictIDLabel(ev.EdictKey.ID))
			}
			chat.AddMessage(detail)
		}
		return m, nil

	case court.ZhengmingPendingMsg:
		// Present the gate, then record that it was presented (R3, e1138).
		// Presenting it is what makes it answerable; the presentation is logged
		// here (client side, visible by default) and, for daemon-delivered
		// gates, on the row by the Court's delivery path.
		presentCmd := presentZhengmingDialog(&m, msg)
		slog.Info("zhengming gate presented to Ruler",
			"request_id", msg.RequestID, "kind", string(msg.Kind), "minister_id", msg.MinisterID)
		if n := m.prompt().PendingAnsweringCount() + m.pendingGateCount(); n > 0 && m.commandLine != nil {
			m.commandLine.AddToast(
				fmt.Sprintf("%d more Ruler request(s) awaiting an answer (ctrl+n/ctrl+p to switch, :gates to list)", n),
				"info", 5*time.Second)
		}
		return m, presentCmd

	case court.ZhengmingTriageMsg:
		// A reconnect triage pass retired stale gates and delivered dialogs
		// only for survivors that still block ascent. Everything else is
		// listed by :gates, so one summary toast is the Ruler's whole notice —
		// no dialog per surviving row (e1043).
		if m.commandLine != nil {
			m.commandLine.AddToast(msg.Text, "info", 8*time.Second)
		}
		if tab := m.tabs.ActiveTab(); tab != nil {
			if chat := m.tabs.ChatByTab(tab.Target); chat != nil {
				chat.AddMessage(systemPrefix + msg.Text)
			}
		}
		// Triage may have retired a consent gate the Ruler had not answered;
		// drop it so the line never asks about a gate the Court has retired.
		return m, m.sweepRetiredGates()

	case AnsweredMsg:
		m.retireAnsweredGate(msg.RequestID)
		// Check if this is an edict action menu response
		if edictID, ok := parseEdictActionRequestID(msg.RequestID); ok {
			return m, dispatchEdictAction(&m, edictID, msg.Answers)
		}
		// The Ruler answered from the :gates selection view: open the tab
		// where the asking session resumes and watches the answer land.
		var gateCmd tea.Cmd
		if m.gateAnsweredRequests[msg.RequestID] {
			delete(m.gateAnsweredRequests, msg.RequestID)
			gateCmd = resumeGateSession(&m, msg.RequestID, msg.Answers)
		}
		go m.handleAnsweringComplete(msg)
		if next := m.showNextYesNo(); next != nil {
			gateCmd = tea.Batch(gateCmd, next)
		}
		if gateCmd != nil {
			return m, gateCmd
		}
		return m, nil

	case AnsweringCancelMsg:
		m.retireAnsweredGate(msg.RequestID)
		// Edict action menu cancel — return to edicts list
		if _, ok := parseEdictActionRequestID(msg.RequestID); ok {
			return m, reloadEdictsListCmd(&m)
		}
		// A dismissal is never an answer: the request is retired through
		// Court.DismissZhengming with a reason, never submitted as Chat.
		go m.dismissZhengming(msg.RequestID)
		return m, m.showNextYesNo()

	case AnsweringChatMsg:
		// Edict action menu "Chat" — open the edict's session, not a
		// zhengming reply capture. The menu is retired: choosing an action is
		// the Ruler acting on it.
		if edictID, ok := parseEdictActionRequestID(msg.RequestID); ok {
			m.retireAnsweredGate(msg.RequestID)
			return m, dispatchEdictAction(&m, edictID, []string{"Chat"})
		}
		// A zhengming request is not answered by choosing Chat: park it so it
		// stays open and answerable while the conversation happens. The next
		// submitted prompt is delivered as its answer, retiring it then.
		m.prompt().ParkAnswering(msg.RequestID)
		m.pendingZhengmingChatRequestID = msg.RequestID
		return m, nil

	case tools.EditorRequest:
		// In handsoff mode there is no editor to open. R8 (e1138): "unchanged"
		// must never be answered for content the Ruler was not shown, so the
		// document is printed in full before replying unchanged. An unchanged
		// reply then means "shown, not edited", not "silently consented".
		if m.handsoff {
			if chat := m.tabs.Content().Chat; chat != nil {
				chat.AddMessage(fmt.Sprintf("%sDocument sent for editor review (handsoff: no editor). Shown in full:\n%s",
					systemPrefix, msg.Content))
			}
			slog.Info("handsoff: editor review has no editor; document printed, reported unchanged",
				"filename", msg.Filename, "bytes", len(msg.Content))
			msg.ResultChan <- tools.EditorResult{Content: msg.Content, Outcome: tools.EditorUnchanged}
			return m, nil
		}
		// A tool wants to open content in $EDITOR — TUI owns the temp-file
		// lifecycle so the host running the editor doesn't need to share a
		// filesystem with whoever generated the content (daemon case).
		editor := os.Getenv("EDITOR")
		if editor == "" {
			editor = "vi"
		}
		ext := ".md"
		if msg.Filename != "" {
			if i := strings.LastIndex(msg.Filename, "."); i >= 0 {
				ext = msg.Filename[i:]
			}
		}
		f, err := os.CreateTemp("", "editor_review_*"+ext)
		if err != nil {
			msg.ResultChan <- tools.EditorResult{Outcome: tools.EditorFailed, Err: fmt.Errorf("create temp file: %w", err)}
			return m, nil
		}
		tmpPath := f.Name()
		f.Close()
		orig := []byte(msg.Content)
		if err := os.WriteFile(tmpPath, orig, 0644); err != nil {
			os.Remove(tmpPath)
			msg.ResultChan <- tools.EditorResult{Outcome: tools.EditorFailed, Err: fmt.Errorf("write temp file: %w", err)}
			return m, nil
		}
		cmd := exec.Command(editor, tmpPath)
		resultChan := msg.ResultChan
		return m, tea.ExecProcess(cmd, func(err error) tea.Msg {
			return editorResultMsg{
				ResultChan: resultChan,
				TmpPath:    tmpPath,
				OrigBytes:  orig,
				Err:        err,
			}
		})

	case editorResultMsg:
		defer os.Remove(msg.TmpPath)
		if msg.Err != nil {
			msg.ResultChan <- tools.EditorResult{Outcome: tools.EditorFailed, Err: msg.Err}
			return m, nil
		}
		// Always read the file: the outcome is whether the bytes changed, not
		// whether an mtime moved. An unmoved mtime only means the bytes were
		// not rewritten — true for a deliberate :q! *and* for an editor that
		// never really attached a terminal (lost tty after a sandbox/daemon
		// restart, non-interactive $EDITOR, vi fallback quitting). Inferring a
		// rejection from it invents a decision the Ruler never made, so a
		// no-write exit is reported as unchanged.
		content, err := os.ReadFile(msg.TmpPath)
		if err != nil {
			msg.ResultChan <- tools.EditorResult{Outcome: tools.EditorFailed, Err: fmt.Errorf("read after edit: %w", err)}
			return m, nil
		}
		if bytes.Equal(content, msg.OrigBytes) {
			// No positive evidence of a deliberate discard exists here: a
			// `:q!` and a tty-less editor exit look identical from the
			// filesystem. Report the honest thing (reviewed, unchanged) rather
			// than inventing EditorDiscarded and thereby a rejection.
			msg.ResultChan <- tools.EditorResult{Outcome: tools.EditorUnchanged}
			return m, nil
		}
		msg.ResultChan <- tools.EditorResult{Content: string(content), Outcome: tools.EditorModified}
		return m, nil

	case showHelpMsg:
		// Show the help viewer with the requested topic
		return m, m.tabs.Content().ShowHelp(msg.topic)

	case showContextMsg:
		m.tabs.Content().Chat.AddToRawHistory("CONTEXT", msg.content)
		m.tabs.Content().Chat.AddMessage(msg.content)
		m.sessionActive = true

	case toastMsg:
		m.commandLine.AddToast(msg.message, msg.msgType, msg.timeout)

	case repoSwitchedMsg:
		if m.repoInfo != nil {
			m.repoInfo.RefreshDiff()
		}
		return m, nil

	case updateCheckMsg:
		if msg.err != nil {
			m.tabs.Content().Chat.AddMessage(fmt.Sprintf("%s❌ Failed to check for updates: %v", systemPrefix, msg.err))
			return m, nil
		}

		if !msg.hasUpdate {
			m.tabs.Content().Chat.AddMessage(fmt.Sprintf("%s✓ You're running the latest version (%s)", systemPrefix, msg.latest))
			return m, nil
		}

		// Update available - ask for confirmation
		question := fmt.Sprintf("%sUpdate available: %s → %s. Do you want to update now?", systemPrefix, utils.AsimiVersion, msg.latest)
		return m, m.enterYesNoOrAuto(question, true)

	case updateAvailableMsg:
		// Background update check found a new version - just set the flag
		// The home view will display the notification
		m.updateAvailable = true
		return m, nil

	case onboardingPromptMsg:
		// Show YES/NO prompt on home view when unconfigured (first run or missing provider/model)
		state := onboardingState(m.config)
		if m.onboardingDeclined || state == onboardingConfigured {
			return m, nil
		}
		m.pendingOnboarding = true
		return m, m.enterYesNoOrAuto(onboardingPromptText(state), false)

	case yesNoResponseMsg:
		// The answer can only belong to the question the line is showing:
		// when a consent gate is the head and owns the answer slot, this
		// answer is its consent — never the answer to anything queued behind
		// it. The slot survives esc and enter clearing the question off the
		// line, so the answer they emit still routes to the gate.
		if m.gateOwnsAnswer() {
			return m, m.answerGate(msg)
		}
		// The prompt whose answer this is has now been handled; the queue's
		// next prompt may take the line.
		if m.yesNoInFlight > 0 {
			m.yesNoInFlight--
		}
		next, cmd := m.handleYesNoResponse(msg)
		if nm, ok := next.(TUIModel); ok {
			m = nm
		}
		if revealCmd := m.showNextYesNo(); revealCmd != nil {
			cmd = tea.Batch(cmd, revealCmd)
		}
		return m, cmd

	case inputResponseMsg:
		// Handle a gate dismissal reason from the :gates view
		if m.pendingGateDismiss != nil {
			gate := *m.pendingGateDismiss
			m.pendingGateDismiss = nil
			reason := strings.TrimSpace(msg.text)
			if reason == "" {
				reason = "court: dismissed by ruler from the :gates view"
			}
			court := m.court
			requestID := gate.RequestID
			return m, func() tea.Msg {
				err := court.DismissZhengming(requestID, reason)
				return gateDismissedMsg{requestID: requestID, err: err}
			}
		}

		// Handle API key input if pending
		if m.pendingAPIKeyProvider != "" {
			provider := m.pendingAPIKeyProvider
			m.pendingAPIKeyProvider = ""
			return m, handleAPIKeyInput(&m, provider, msg.text)
		}

		// Handle manual model name entry if pending
		if m.pendingModelNameProvider != "" {
			provider := m.pendingModelNameProvider
			m.pendingModelNameProvider = ""
			if msg.text == "" {
				return m, nil
			}
			return m, func() tea.Msg {
				return modelSelectedMsg{model: &Model{ID: msg.text, Provider: provider, Status: "active"}}
			}
		}

		// Handle raw "provider/model" entry from the pinned picker row
		if m.pendingModelNameRaw {
			m.pendingModelNameRaw = false
			if msg.text == "" {
				return m, nil
			}
			return m, selectModelDirect(&m, []string{msg.text})
		}

	case apiKeyPromptMsg:
		m.pendingAPIKeyProvider = msg.provider
		prompt := fmt.Sprintf("Enter your %s API key:", providerDisplayName(msg.provider))
		return m, m.commandLine.EnterInputMode(prompt)

	case enterModelNameMsg:
		m.pendingModelNameProvider = msg.provider
		prompt := fmt.Sprintf("Enter model name for %s:", providerDisplayName(msg.provider))
		return m, m.commandLine.EnterInputMode(prompt)

	case enterModelNameRawMsg:
		m.pendingModelNameRaw = true
		return m, m.commandLine.EnterInputMode("Enter model as provider/model>")

	case runners.ApprovalRequestMsg:
		// Queue the approval request. Only prompt when nothing was pending.
		wasEmpty := len(m.pendingHostApprovals) == 0
		m.pendingHostApprovals = append(m.pendingHostApprovals, &msg)
		m.tabs.Content().Chat.UpdateLastToolCallEmoji(msg.Command, approvalPrefix)
		if !wasEmpty {
			m.commandLine.AddToast(fmt.Sprintf("%d more command(s) awaiting approval", len(m.pendingHostApprovals)-1), "info", 3000)
			return m, nil
		}
		// Truncate the MIDDLE, not the head (see the sibling site): a consent
		// prompt must show the dangerous end of the command, and TruncateMiddle
		// is rune-safe.
		displayCmd := utils.TruncateMiddle(msg.Command, 50)
		return m, m.enterYesNoOrAuto(fmt.Sprintf("Allow `%s` to run?", displayCmd), true)

	case updateCompleteMsg:
		if msg.err != nil {
			errMsg := NewChatMsgBuilder(systemPrefix)
			errMsg.WriteLnf("❌ Update failed: %v", msg.err)
			errMsg.WriteLnf("Try updating manually with: %s", GetUpdateCommand())
			m.tabs.Content().Chat.AddMessage(errMsg.String())
			return m, nil
		}

		successMsg := NewChatMsgBuilder(systemPrefix)
		successMsg.WriteLn("✓ Update successful!")
		successMsg.WriteLn("Please restart asimi to use the new version.")
		m.tabs.Content().Chat.AddMessage(successMsg.String())
		return m, nil

	case tickMsg:
		return m, tea.Tick(time.Second, func(time.Time) tea.Msg { return tickMsg{} })

	case showOauthFailed:
		m.tabs.Content().Chat.AddToRawHistory("OAUTH_ERROR", msg.err)
		errToast := fmt.Sprintf("OAuth failed: %s", msg.err)
		m.commandLine.AddToast(errToast, "error", 4000)
		m.tabs.Content().Chat.AddMessage(errToast)
		m.sessionActive = false

	case modelSelectedMsg:
		if msg.onSelect != nil {
			return m, msg.onSelect
		}
		oldProvider := m.config.LLM.Provider
		oldModel := m.config.LLM.Model

		// Update provider and model
		m.config.LLM.Provider = msg.model.Provider
		m.config.LLM.Model = msg.model.ID

		// Load API key for the new provider if needed
		if msg.model.Provider != oldProvider {
			// Clear existing API key when switching providers
			m.config.LLM.APIKey = ""

			// Credentials will be loaded by getModelClient() from keyring
		}

		// Save config and reinitialize session
		if err := config.SaveConfig(m.config); err != nil {
			slog.Error("Failed to save config", "error", err)
			m.commandLine.AddToast("Failed to save config", "error", 4000)
			// Revert changes
			m.config.LLM.Provider = oldProvider
			m.config.LLM.Model = oldModel
		} else {
			modelName := msg.model.DisplayName
			if modelName == "" {
				modelName = msg.model.ID
			}
			providerChanged := ""
			if msg.model.Provider != oldProvider {
				providerChanged = fmt.Sprintf(" (switched to %s)", msg.model.Provider)
			}
			m.commandLine.AddToast(fmt.Sprintf("Model changed to %s%s", modelName, providerChanged), "success", 3000)
			return m, m.switchModel()
		}
		return m, nil

	case modelsLoadedMsg:
		return m, m.tabs.Content().ShowUnifiedModels(msg.models, m.config.LLM.Model, msg.Diagnostics)

	case showModelSelectionMsg:
		// Trigger model selection after login completes
		return m, handleModelsCommand(&m, nil)

	case apiKeySavedMsg:
		m.commandLine.AddToast(fmt.Sprintf("API key saved for %s", providerDisplayName(msg.provider)), "success", 3000)
		return m, handleModelsCommand(&m, nil)

	case modelsLoadErrorMsg:
		m.tabs.Content().SetModelsError(msg.error)

	case searchExecutedMsg:
		c := m.tabs.Content()
		newIndex := c.models.Search(msg.pattern, msg.direction, c.selectedItem)
		if newIndex < 0 {
			m.commandLine.AddToast("Pattern not found", "warning", 3*time.Second)
		} else {
			c.selectedItem = newIndex
			visibleSlots := c.models.GetVisibleSlots()
			if c.selectedItem < c.scrollOffset {
				c.scrollOffset = c.selectedItem
			} else if c.selectedItem >= c.scrollOffset+visibleSlots {
				c.scrollOffset = c.selectedItem - visibleSlots + 1
			}
			total := c.models.MatchCount()
			cur := c.models.CurrentMatchNumber()
			m.commandLine.AddToast(fmt.Sprintf("Match %d/%d: %q", cur, total, msg.pattern), "info", 3*time.Second)
		}
		return m, nil

	case searchCancelledMsg:
		// No-op, stay in models view
		return m, nil

	case sessionsLoadedMsg:
		return m, m.tabs.Content().ShowResume(msg.sessions)

	case edictsLoadedMsg:
		return m, m.tabs.Content().ShowEdictSelection(msg.edicts)

	case gatesLoadedMsg:
		return m, m.tabs.Content().ShowGateSelection(msg.gates)

	case gateSelectedMsg:
		// Open the existing answering dialog with this request's real
		// questions, routed the way a native ZhengmingPendingMsg would be.
		return m, openGateAnswering(&m, msg.gate)

	case gateDismissRequestedMsg:
		// Dismiss one gate at a time, with an operator-typed reason (empty
		// names the view). Never bulk, never an answer.
		gate := msg.gate
		m.pendingGateDismiss = &gate
		return m, m.commandLine.EnterInputMode(fmt.Sprintf(
			"Dismiss %s — reason (empty = dismissed from :gates):", msg.gate.RequestID))

	case gateDismissedMsg:
		if msg.err != nil {
			m.commandLine.AddToast(fmt.Sprintf("Gate not dismissed: %v", msg.err), "warning", 4*time.Second)
		} else {
			m.commandLine.AddToast(fmt.Sprintf("Gate %s dismissed", msg.requestID), "info", 3*time.Second)
			// The Court just retired this request: the TUI must forget it in
			// every record, or a held consent gate would be asked about a gate
			// that no longer exists and its answer would go nowhere.
			delete(m.gateAnsweredRequests, msg.requestID)
			m.retireAnsweredGate(msg.requestID)
		}
		// Return to the refreshed list either way.
		return m, tea.Batch(handleGatesCommand(&m, nil), m.showNextYesNo())

	case edictSelectedMsg:
		// Show the edict action menu for the selected edict
		return m, showEdictActionMenu(&m, msg.edictID)

	case showEdictDashboardMsg:
		return m, m.tabs.Content().ShowEdictDashboard(msg.content)

	case edictIntentUpdatedMsg:
		m.tabs.Content().Chat.AddToRawHistory("CONTEXT", systemPrefix+msg.message)
		toastType := "success"
		switch {
		case strings.Contains(msg.message, "Failed"):
			toastType = "error"
		case strings.Contains(msg.message, "No changes"):
			toastType = "info"
		}
		m.commandLine.AddToast(msg.message, toastType, 3*time.Second)
		m.sessionActive = true
		return m, reloadEdictsListCmd(&m)

	case reloadEdictsMsg:
		return m, reloadEdictsListCmd(&m)

	case ChangeModeMsg:
		// Centralized mode change handling
		oldMode := m.Mode
		newMode := msg.NewMode

		// Update mode
		m.Mode = newMode
		m.status.SetMode(newMode)

		if newMode != "command" && newMode != "yesno" && newMode != "input" {
			m.commandLine.Blur()
		}

		// Handle scroll lock state changes
		if oldMode == "scroll" && newMode != "scroll" {
			m.tabs.Content().Chat.SetScrollLock(false)
		} else if oldMode != "scroll" && newMode == "scroll" {
			m.tabs.Content().Chat.SetScrollLock(true)
		}

		// Update prompt component based on new mode
		switch newMode {
		case "insert":
			m.prompt().EnterViInsertMode()
		case "normal":
			m.prompt().EnterViNormalMode()
		case "visual":
			// Visual mode uses normal keymap but different styling
			m.prompt().ViCurrentMode = ViModeVisual
			m.prompt().TextArea.KeyMap = m.prompt().viNormalKeyMap
			m.prompt().TextArea.Placeholder = "Visual selection mode"
			// Trigger style update by calling the private method via a public interface
			// For now, we'll just set it directly since we're in the same package
			if globalTheme != nil {
				m.prompt().Style = m.prompt().Style.BorderForeground(globalTheme.PromptOffBorder)
			}
		case "scroll":
			m.prompt().Blur()
			m.prompt().EnterViScrollMode()
		case "command":
			m.prompt().EnterViCommandLineMode()
		case "yesno":
			m.prompt().Style = m.prompt().Style.BorderForeground(globalTheme.PromptOffBorder)
		case "input":
			// Input mode - hide prompt to show command line input
			m.prompt().Blur()
		case "learning":
			m.prompt().EnterViLearningMode()
		case "search":
			m.prompt().Blur()
			m.prompt().Style = m.prompt().Style.BorderForeground(globalTheme.PromptOffBorder)
		case "models":
			m.prompt().Blur()
			m.prompt().TextArea.Placeholder = "j/k navigate | /? search | n/N next match | Enter to select | ESC to abort"
			m.prompt().Style = m.prompt().Style.BorderForeground(globalTheme.PromptOffBorder)
		case "select", "resume", "help":
			// These modes don't need prompt updates, just placeholder changes
			m.prompt().Blur()
			m.prompt().TextArea.Placeholder = "j/k, CTRL-D/U to navigate | Enter to select | ESC to abort"
			m.prompt().Style = m.prompt().Style.BorderForeground(globalTheme.PromptOffBorder)
		}

		// The line may just have come back to idle: the next queued yes/no
		// prompt — gate or plain — takes it now.
		if cmd := m.showNextYesNo(); cmd != nil {
			return m, cmd
		}
		return m, nil

	case commandReadyMsg:
		// Command ready from command line component
		// Hide completion dialog
		m.showCompletionDialog = false
		m.completions.Hide()
		m.completionMode = ""

		// Save to persistent command history
		if m.persistentCommandHistory != nil {
			if err := m.persistentCommandHistory.Append(msg.command); err != nil {
				slog.Warn("failed to save command to history", "error", err)
			}
		}

		// Check if this is a shell command (starts with !)
		if strings.HasPrefix(msg.command, "!") {
			return m.handleShellCommand(msg.command)
		}

		// Parse and execute the command
		parts := strings.Fields(":" + msg.command)
		if len(parts) > 0 {
			cmdName := parts[0]
			m.tabs.Content().Chat.AddToRawHistory("COMMAND", ":"+msg.command)

			// Use FindCommand for vim-style partial matching
			cmd, matches, found := m.commandRegistry.FindCommand(cmdName)
			if found {
				c := cmd.Handler(&m, parts[1:])
				m.prompt().Focus()
				return m, c
			} else if len(matches) > 1 {
				// Ambiguous command
				displayMatches := make([]string, len(matches))
				for i, match := range matches {
					displayMatches[i] = ":" + strings.TrimPrefix(match, "/")
				}
				errorMsg := fmt.Sprintf("Ambiguous command '%s'. Matches: %s",
					strings.TrimPrefix(cmdName, ":"),
					strings.Join(displayMatches, ", "))
				m.commandLine.AddToast(errorMsg, "error", time.Second*3)
			} else {
				// Unknown command
				m.commandLine.AddToast(fmt.Sprintf("Unknown command: %s", strings.TrimPrefix(cmdName, ":")), "error", time.Second*3)
			}
		}
		m.prompt().Focus()
		return m, nil

	case commandCancelledMsg:
		// Command cancelled - hide completions and restore focus
		m.showCompletionDialog = false
		m.completions.Hide()
		m.completionMode = ""
		m.prompt().Focus()
		return m, nil

	case commandTextChangedMsg:
		// Command text changed - update completions
		m.updateCommandLineCompletions()
		return m, nil

	case navigateCompletionMsg:
		// Navigate completion dialog
		if msg.direction < 0 {
			m.completions.SelectPrev()
		} else {
			m.completions.SelectNext()
		}
		return m, nil

	case navigateHistoryMsg:
		// Navigate completion if visible, otherwise do nothing
		if m.showCompletionDialog {
			if msg.direction < 0 {
				m.completions.SelectPrev()
			} else {
				m.completions.SelectNext()
			}
		}
		return m, nil

	case acceptCompletionMsg:
		// Accept completion if visible
		if m.showCompletionDialog {
			selected := m.completions.GetSelected()
			if selected != "" {
				// Set the command text to the selected completion (without the : prefix)
				cmdText := strings.TrimPrefix(selected, ":")
				m.commandLine.SetCommand(cmdText)
			}
		}
		return m, nil

	case sessionSelectedMsg:
		cmd := m.handleSessionSelected(msg.session)
		if cmd != nil {
			return m, cmd
		}
		return m, nil

	case resumeRebuildBatchMsg:
		cmd := m.handleResumeRebuildBatch(msg)
		if cmd != nil {
			return m, cmd
		}
		return m, nil

	case sessionResumeErrorMsg:
		m.commandLine.AddToast(fmt.Sprintf("Failed to resume session: %v", msg.err), "error", 4000)
		return m, m.tabs.Content().ShowChat()

	case llmInitSuccessMsg:
		// LLM is configured daemon-side by now; just reflect readiness
		// in the status bar. Client init success doesn't mean verified.
		m.status.SetProvider(m.config.LLM.Provider, m.config.LLM.Model, false)

		// Only a genuine boot fires the court_started lifecycle event (which
		// triggers the wakeup ritual and seeds new-tab greetings). A mid-session
		// model switch must not re-fire it: doing so would re-seed already-greeted
		// tabs and persist duplicate tian_events rows. The daemon-side ConfigureModel
		// already records an ATIF model_change on the live sessions.
		if msg.fromSwitch {
			return m, nil
		}

		// Present the launch-time trust dialog once per client process (gh #180,
		// edict 1036). The requested seams only exist after SetContext loaded
		// the project config, so they are fetched here rather than at Init.
		seamsCmd := loadTrustSeams(m.court)

		// Fire court_started event to trigger wakeup ritual and health checks
		latest, hasUpdate, err := utils.CheckForUpdates(context.Background())
		latestVersion := ""
		if err == nil {
			latestVersion = latest.Version
		}
		m.raiseCourtEvent(storage.EventCourtStarted, storage.JSON{
			"latest_version":  latestVersion,
			"has_update":      hasUpdate,
			"current_version": utils.AsimiVersion})

		if seamsCmd != nil {
			return m, seamsCmd
		}
		return m, nil

	case trustSeamsLoadedMsg:
		return m, m.openTrustDialog(msg.seams, msg.err)

	case mandateAppliedMsg:
		if msg.err != nil {
			slog.Warn("failed to apply mandate", "error", msg.err)
			m.commandLine.AddToast(fmt.Sprintf("Trust: the mandate was not applied (%v)", msg.err), "error", 5*time.Second)
		}
		return m, nil

	case llmInitErrorMsg:
		slog.Warn("LLM initialization failed", "error", msg.err)
		m.commandLine.AddToast("Running without a model, use `:help models` to configure", "warning", 5000)

	case startConversationMsg:
		// Handle starting a new conversation (used by init, new, and other commands)
		slog.Debug("got startConversationMsg", "RunOnHost", msg.RunOnHost, "tryUpgradeToSandbox", msg.tryUpgradeToSandbox)

		// Clear history if requested - this can happen even without court
		if msg.clearHistory {
			m.sessionActive = true
			// Clear the chat instead of creating a new component to avoid re-initializing the markdown renderer
			m.tabs.Content().Chat.Clear()

			// Reset prompt history and waiting state
			m.initHistory()
			m.stopStreamingTab(m.tabs.ActiveTab().Target)

			// Reset session conversation history
			if m.court != nil {
				_ = m.court.ClearSessionHistory(m.currentTabTarget())
			}
		}

		// Display initial messages after clearing history (before streaming starts)
		for _, initialMsg := range msg.initialMessages {
			m.tabs.Content().Chat.AddMessage(initialMsg)
		}

		// The rest of the operations require a court
		if m.court == nil {
			m.commandLine.AddToast("No LLM session available", "error", 4000)
			return m, nil
		}

		// Set the shell runner based on RunOnHost flag
		if msg.RunOnHost {
			slog.Debug("using host shell runner for this conversation")
			m.court.AllowRunnerFallback(true)

			// Wrap the caller's func with code to restore the previous runner
			originalCallback := msg.onStreamComplete
			msg.onStreamComplete = func(model *TUIModel) tea.Cmd {
				model.court.AllowRunnerFallback(false)

				// Call the original callback if it exists
				if originalCallback != nil {
					return originalCallback(model)
				}
				return nil
			}
		}

		// Store the callback for later use
		m.streamCompleteCallback = msg.onStreamComplete

		// Try to upgrade from host to sandbox if requested (async)
		var upgradeCmd tea.Cmd
		if msg.tryUpgradeToSandbox {
			upgradeCmd = func() tea.Msg {
				upgraded := false // TODO: fix tryUpgradeToSandbox(m.config)
				return sandboxUpgradeMsg{upgraded: upgraded}
			}
		}

		// Add initialization message if this is an init command (has a prompt and callback)
		// If there's a prompt, send it to the AI
		if msg.prompt != "" {
			ctx := m.tabs.ActiveTab().Ctx
			m.sessionActive = true

			var streamCmd tea.Cmd
			// Route through Court
			streamCmd = m.submitToCourt(ctx, msg.prompt, nil)

			if waitCmd := m.startWaitingForResponse(); waitCmd != nil {
				return m, tea.Batch(waitCmd, streamCmd, upgradeCmd)
			} else if streamCmd != nil {
				return m, tea.Batch(streamCmd, upgradeCmd)
			}
		} else {
			// If RunOnHost is true and restoration callback is set, restore runner immediately
			if msg.RunOnHost && msg.onStreamComplete != nil {
				msg.onStreamComplete(&m)
			}
		}

		if upgradeCmd != nil {
			return m, upgradeCmd
		}
		return m, nil

	case sandboxUpgradeMsg:
		// Handle sandbox upgrade result
		if msg.upgraded {
			slog.Info("successfully upgraded from host to sandbox runner")
			m.commandLine.AddToast("🐳 Sandbox now available", "info", 3000)
			// Refresh the first message to show the updated sandbox status
			/* TODO: Remove
			if len(m.tabs.Content().Chat.Messages) > 0 {
				m.tabs.Content().Chat.Messages[0] = ChatMessage{Content: newSessionMessage(), Indent: 0}
				m.tabs.Content().Chat.UpdateContent()
			}
			*/
		}
		return m, nil

	case compactConversationMsg:
		// Handle conversation compaction
		slog.Debug("got compactConversationMsg")

		target := m.currentTabTarget()
		if _, ok := m.currentSessionState(); !ok {
			m.commandLine.AddToast("No LLM session available for compaction", "error", 4000)
			return m, nil
		}

		// Add a message to show we're compacting
		compactMsg := NewChatMsgBuilder("🗜️  Compacting conversation history...")
		compactMsg.WriteLn("This may take a moment as the model summarizes the chat.")
		m.tabs.Content().Chat.AddMessage(compactMsg.String())

		// Perform the compaction in a goroutine
		go func() {
			ctx := context.Background()
			summary, err := m.court.CompactSession(ctx, target, compactPrompt)
			if err != nil {
				if program != nil {
					program.Send(compactErrorMsg{err: err})
				}
				return
			}
			if program != nil {
				program.Send(compactCompleteMsg{summary: summary})
			}
		}()

	case compactCompleteMsg:
		// Compaction completed successfully
		slog.Debug("compaction completed")

		var info ContextInfo

		if state, ok := m.currentSessionState(); ok {
			si := state.ContextInfo
			info = ContextInfo{
				Model:              si.Model,
				TotalTokens:        si.TotalTokens,
				TotalTokensApprox:  si.TotalTokensApprox,
				UsedTokens:         si.UsedTokens,
				SystemPromptTokens: si.SystemPromptTokens,
				SystemToolsTokens:  si.SystemToolsTokens,
				MemoryFilesTokens:  si.MemoryFilesTokens,
				MessagesTokens:     si.MessagesTokens,
				FreeTokens:         si.FreeTokens,
				AutocompactBuffer:  si.AutocompactBuffer,
			}
		}

		// Add success message
		m.tabs.Content().Chat.AddMessage(fmt.Sprintf("✅ Conversation compacted successfully!\n\nContext usage: %s/%s tokens (%.1f%%)",
			formatTokenCount(info.UsedTokens),
			formatTokenCount(info.TotalTokens),
			percentage(info.UsedTokens, info.TotalTokens)))

		m.commandLine.AddToast("Conversation history compacted", "success", 3000)

	case compactErrorMsg:
		// Compaction failed
		slog.Warn("compaction failed", "error", msg.err)
		m.tabs.Content().Chat.AddMessage(fmt.Sprintf("❌ Failed to compact conversation: %v\n\nYour conversation context was left unchanged.", msg.err))
		m.commandLine.AddToast("Compaction failed - context unchanged", "error", 3000)

	case runners.ContainerLaunchedMsg:
		// Container launch notification
		m.commandLine.AddToast(msg.Message, "info", 3*time.Second)
		// Update shell runner info in status bar
		m.status.ContainerID = msg.ContainerID
		return m, nil

	case shellCommandResultMsg:
		// Shell command execution completed
		m.status.StopCommand()
		m.shellCmdCancel = nil
		if errors.Is(msg.err, errShellCommandCancelled) {
			// A ruler CTRL-C is not a failure: say so plainly instead of
			// echoing "bash: Error executing command: context canceled".
			msg.err = nil
			msg.exitCode = "130"
			msg.output = "Command cancelled"
		}
		// Render the result on the tab that submitted the command. target is
		// empty only for synthesised messages (tests, local callers), which
		// keep the active-tab behaviour.
		chat, ok := m.addressedChat(msg.target, "shellCommandResultMsg", msg.command)
		if !ok {
			m.repoInfo.RefreshDiff()
			m.prompt().Focus()
			return m, nil
		}
		chat.AddShellCommandResult(msg)
		m.repoInfo.RefreshDiff()
		m.prompt().Focus()
		return m, nil

	case runners.CommandProgressMsg:
		// Live output for a running shell command — a `:!` command and an
		// agent tool call both stream it over the runner channel, so the
		// ruler sees progress instead of silent waiting.
		//
		// Route by channel. A `:!` command carries the submitting tab's
		// target (captured at submit time), so it routes like any other
		// progress instead of relying on the active tab. A non-empty channel
		// with no matching tab is stale — the tab closed mid-command — and
		// is dropped with a record rather than painted onto the active tab.
		chat, ok := m.addressedChat(msg.ChannelID, "CommandProgressMsg", msg.Command)
		if !ok {
			return m, nil
		}
		chat.AppendShellProgress(msg.Command, msg.Chunk)
		return m, nil

	case commandTimerTickMsg:
		return m, m.commandTimerCmd()

	case connectionLostMsg:
		return m.handleConnectionLost()

	case connectionRestoredMsg:
		return m.handleConnectionRestored()

	case connectionReconnectFailedMsg:
		// Reconnect did not complete within the poll window — tell the
		// user the daemon is unreachable (rather than stranding them in
		// "Reconnecting…"), keep the pending retries so an eventual
		// restore still resubmits them, and re-arm the watcher rather
		// than giving up permanently.
		for tabTarget := range m.connDropPendingRetry {
			// The tab may have been closed while the connection was down;
			// ChatByTab is strict now, so a closed tab yields nil.
			if chat := m.tabs.ChatByTab(tabTarget); chat != nil {
				chat.AddMessage(fmt.Sprintf("%s❌ Daemon unreachable — still trying to reconnect…", systemPrefix))
			}
		}
		m.commandLine.AddToast("Daemon unreachable — still trying to reconnect…", "error", time.Second*10)
		m.status.SetError()
		return m, waitForConnRestore(m.court)

	}

	// Restore focus to prompt if no modals are active and view is chat
	if !m.commandLine.IsInCommandMode() &&
		m.tabs.Content().GetActiveView() == ViewChat {
		m.prompt().Focus()
	}

	// Update content (which handles chat updates)
	contentCmd := m.tabs.UpdateContent(msg)
	return m, contentCmd
}

func (m *TUIModel) updateFileCompletions(files []string) {
	inputValue := m.prompt().Value()

	// Find the last @ character to determine what we're completing
	lastAt := strings.LastIndex(inputValue, "@")
	if lastAt == -1 {
		m.completions.SetOptions([]string{})
		return
	}

	// Extract the text after the last @ for completion
	searchQuery := inputValue[lastAt+1:]

	// If there's a space in the search query, we're likely starting a new file reference
	if spaceIndex := strings.Index(searchQuery, " "); spaceIndex != -1 {
		searchQuery = searchQuery[spaceIndex+1:]
	}

	var filteredFiles []string
	for _, file := range files {
		if strings.Contains(strings.ToLower(file), strings.ToLower(searchQuery)) {
			filteredFiles = append(filteredFiles, file)
		}
	}

	// Sort by the position of the search query
	sort.Slice(filteredFiles, func(i, j int) bool {
		s1 := filteredFiles[i]
		s2 := filteredFiles[j]
		lowerS1 := strings.ToLower(s1)
		lowerS2 := strings.ToLower(s2)
		lowerSearch := strings.ToLower(searchQuery)

		i1 := strings.Index(lowerS1, lowerSearch)
		i2 := strings.Index(lowerS2, lowerSearch)

		if i1 == i2 {
			return s1 < s2
		}

		return i1 < i2
	})

	var options []string
	for _, file := range filteredFiles {
		options = append(options, file)
	}
	m.completions.SetOptions(options)
}

// updateCommandCompletions filters commands based on current input
func (m *TUIModel) updateCommandCompletions() {
	inputValue := m.prompt().Value()

	// Determine if we're using vi mode colon commands or regular slash commands
	var prefix string
	var searchQuery string

	if strings.HasPrefix(inputValue, "/") {
		prefix = "/"
		searchQuery = strings.ToLower(inputValue[1:])
	} else if strings.HasPrefix(inputValue, ":") {
		prefix = ":"
		searchQuery = strings.ToLower(inputValue[1:])
	} else {
		// No command prefix found
		m.completions.SetOptions([]string{})
		return
	}

	// Get all command names and filter them
	var filteredCommands []string
	for _, name := range m.commandRegistry.order {
		// Commands are now stored without prefix
		// Check if the command starts with the search query
		if strings.HasPrefix(strings.ToLower(name), searchQuery) {
			// Format the command with the appropriate prefix for display
			if prefix == ":" {
				filteredCommands = append(filteredCommands, ":"+name)
			} else {
				filteredCommands = append(filteredCommands, "/"+name)
			}
		}
	}

	m.completions.SetOptions(filteredCommands)
}

// updateCommandLineCompletions filters commands based on command line input
func (m *TUIModel) updateCommandLineCompletions() {
	commandText := m.commandLine.GetCommand()
	searchQuery := strings.ToLower(commandText)

	// Get all command names and filter them
	var filteredCommands []string
	for _, name := range m.commandRegistry.order {
		// Commands are now stored without prefix
		// Check if the command starts with the search query
		if strings.HasPrefix(strings.ToLower(name), searchQuery) {
			// Format with : prefix for command line mode
			filteredCommands = append(filteredCommands, ":"+name)
		}
	}

	m.completions.SetOptions(filteredCommands)

	// Show completion dialog if we have matches
	if len(filteredCommands) > 0 {
		m.showCompletionDialog = true
		m.completionMode = "command"
		m.completions.Show()
	} else {
		m.showCompletionDialog = false
		m.completions.Hide()
		m.completionMode = ""
	}
}

// updateComponentDimensions updates the dimensions of all components based on the window size
func (m *TUIModel) updateComponentDimensions() {
	// Calculate dimensions for vi-like layout (bottom to top):
	// - Command line: 1 line at bottom
	// - Status line: 1 line above command line
	// - Prompt: auto-growing (max 50% screen height)
	// - Empty line: 1 line above prompt
	// - Chat/File viewer: remaining space

	commandLineHeight := 1
	statusHeight := 1
	width := m.width - 2

	// Set screen height for prompt to calculate max height (50%)
	m.prompt().SetScreenHeight(m.height)

	// Calculate desired prompt height based on content
	promptHeight := m.prompt().CalculateDesiredHeight()

	// Account for borders (2 lines for top and bottom border)
	promptWithBorder := promptHeight + 2

	// Calculate chat height (account for tab bar when multiple tabs)
	tabBarHeight := m.tabs.TabBarHeight()
	contentHeight := m.height - commandLineHeight - statusHeight - promptWithBorder - tabBarHeight
	if contentHeight < 0 {
		contentHeight = 0
	}

	// Update component widths
	m.status.SetWidth(width + 2)
	m.commandLine.SetWidth(width + 2)

	// Full width layout - content handles chat and other views
	m.tabs.SetSize(width, contentHeight)

	m.prompt().SetWidth(width)
	m.prompt().SetHeight(promptHeight)

	// Update status info
	/* TODO: move this to a proper place and drop the currentEdictKey
	if m.court != nil && m.currentEdictKey.ID != 0 {
		m.status.SetProvider(m.config.LLM.Provider, m.config.LLM.Model, true)
	} else { */
	m.status.SetProvider(m.config.LLM.Provider, m.config.LLM.Model, false)
	// }
	slog.Debug("Updated dimensions", "m.height", m.height, "prompt height", promptHeight, "content height", contentHeight)
}

// View implements bubbletea.Model
func (m TUIModel) View() string {
	start := time.Now()

	defer func() {
		duration := time.Since(start)
		if duration > 100*time.Millisecond {
			slog.Warn("[bubbletea] View() SLOW", "duration", duration)
		}
	}()

	if m.width == 0 || m.height == 0 {
		return "Initializing..."
	}

	commandLineHeight := 1
	statusHeight := 1
	tabBarHeight := m.tabs.TabBarHeight()

	var promptWithBorder int
	var promptView string
	if m.trustDialog == nil {
		// Update prompt dimensions based on content before rendering
		// This ensures the prompt grows to 10 lines when multiline (#31)
		// SetWidth ensures the active tab's prompt matches the terminal width
		// (prompts are per-tab, but only the active one is sized on WindowSizeMsg)
		m.prompt().SetScreenHeight(m.height)
		m.prompt().SetWidth(m.width - 2)
		promptHeight := m.prompt().CalculateDesiredHeight()
		m.prompt().SetHeight(promptHeight)
		promptWithBorder = promptHeight + 2
		promptView = m.prompt().View()
	}

	// Recalculate content height based on new prompt height
	contentHeight := m.height - commandLineHeight - statusHeight - promptWithBorder - tabBarHeight
	if contentHeight < 0 {
		contentHeight = 0
	}
	m.tabs.SetSize(m.width-2, contentHeight)

	modalHeight := 0
	if m.modal != nil {
		modalHeight = lipgloss.Height(m.modal.Render())
	}
	mainContent := m.renderMainContent(modalHeight)
	commandLineView := m.commandLine.View()
	view := m.composeBaseView(mainContent, promptView, commandLineView)
	if m.showCompletionDialog && m.trustDialog == nil {
		view = m.overlayCompletionDialog(view, promptView, commandLineView)
	}

	// Note: m.modal (BaseModal) is now rendered in composeBaseView above the prompt

	return view
}

func (m TUIModel) renderMainContent(modalHeight int) string {
	// Account for prompt, status, vi mode/toast line, and command line dynamically
	commandLineHeight := 1
	statusHeight := 1
	promptWithBorder := 0
	if m.trustDialog == nil {
		promptWithBorder = m.prompt().Height + 2
	}
	tabBarHeight := m.tabs.TabBarHeight()
	contentHeight := m.height - commandLineHeight - statusHeight - promptWithBorder - tabBarHeight - modalHeight
	if contentHeight < 0 {
		contentHeight = 0
	}

	if m.trustDialog != nil {
		return m.renderTrustDialog(m.width, contentHeight)
	}

	// First check if we're viewing help/models/resume - these take precedence
	if m.tabs.Content().GetActiveView() != ViewChat {
		return m.tabs.Content().View()
	}

	// Then check for special modes
	switch {
	case m.rawMode:
		return m.renderRawSessionView(m.width, contentHeight)
	case m.tabs.IsWelcome():
		return m.tabs.renderWelcome(m.width, contentHeight)
	default:
		// Use content component which handles chat view
		// TODO: why doesn't it accept height?
		return m.tabs.Content().View()
	}
}

func (m TUIModel) composeBaseView(mainContent, promptView, commandLineView string) string {
	tabBar := m.tabs.RenderTabBar(m.width)
	statusView := m.status.View()

	// Build layout parts
	var layoutParts []string
	if tabBar != "" {
		layoutParts = append(layoutParts, tabBar)
	}
	layoutParts = append(layoutParts, mainContent)

	if m.modal != nil {
		modalRender := m.modal.Render()
		layoutParts = append(layoutParts, modalRender, "")
	}

	if promptView != "" {
		layoutParts = append(layoutParts, promptView)
	}
	layoutParts = append(layoutParts, statusView, commandLineView)

	return lipgloss.JoinVertical(lipgloss.Left, layoutParts...)
}

func (m TUIModel) overlayCompletionDialog(baseView, promptView, commandLineView string) string {
	dialog := m.completions.View()
	if dialog == "" {
		return baseView
	}

	// 1 is for the status line
	// TODO: bring it down and cover part of the prompt. Need to wait for bubbletea 2.0
	bottomOffset := 2 + lipgloss.Height(promptView)

	dialogHeight := lipgloss.Height(dialog)
	yPos := m.height - bottomOffset - dialogHeight

	// TODO: fix the overlaying so it looks good
	dialogOverlay := lipgloss.Place(m.width, m.height, lipgloss.Left, lipgloss.Top, baseView)
	dialogPositioned := lipgloss.Place(m.width, dialogHeight, lipgloss.Left, lipgloss.Top, dialog)

	lines := strings.Split(dialogOverlay, "\n")
	dialogLines := strings.Split(dialogPositioned, "\n")

	if yPos >= 0 && yPos < len(lines) {
		for i, dialogLine := range dialogLines {
			if yPos+i < len(lines) {
				lines[yPos+i] = dialogLine
			}
		}
	}

	return strings.Join(lines, "\n")
}

// renderRawSessionView renders the raw session view showing complete unfiltered history
func (m TUIModel) renderRawSessionView(width, height int) string {
	rawHistory := m.tabs.Content().Chat.GetRawHistory()
	if len(rawHistory) == 0 {
		// Show empty state
		emptyStyle := lipgloss.NewStyle().
			Foreground(globalTheme.TextError).
			Align(lipgloss.Center).
			Width(width)

		emptyContent := emptyStyle.Render("Raw session history is empty\nPress Ctrl+O to return to chat")

		container := lipgloss.NewStyle().
			Width(width).
			Height(height).
			Align(lipgloss.Center, lipgloss.Center).
			Render(emptyContent)

		return container
	}

	// Create title
	titleStyle := lipgloss.NewStyle().
		Bold(true).
		Foreground(globalTheme.ChatBorder).
		Align(lipgloss.Center).
		Width(width)

	title := titleStyle.Render("Raw Session History (Press Ctrl+O to return to chat)")

	// Style for raw history entries
	entryStyle := lipgloss.NewStyle().
		Foreground(globalTheme.TextColor).
		PaddingLeft(1).
		Width(width - 2)

	// Render all history entries
	var historyViews []string
	for _, entry := range rawHistory {
		// Word wrap long entries to fit the width
		wrappedEntry := entry
		if len(entry) > width-4 {
			// Simple word wrap - in real implementation you might use wordwrap.String
			for len(wrappedEntry) > width-4 {
				breakPoint := width - 4
				// Try to break at a space
				for i := breakPoint; i > breakPoint-20 && i > 0; i-- {
					if wrappedEntry[i] == ' ' {
						breakPoint = i
						break
					}
				}
				historyViews = append(historyViews, entryStyle.Render(wrappedEntry[:breakPoint]))
				wrappedEntry = "    " + wrappedEntry[breakPoint:] // Indent continuation lines
			}
			if len(wrappedEntry) > 0 {
				historyViews = append(historyViews, entryStyle.Render(wrappedEntry))
			}
		} else {
			historyViews = append(historyViews, entryStyle.Render(wrappedEntry))
		}
		historyViews = append(historyViews, "") // Add spacing between entries
	}

	historyContent := lipgloss.JoinVertical(lipgloss.Left, historyViews...)

	// Combine title and content
	content := lipgloss.JoinVertical(lipgloss.Left, title, "", historyContent)

	// Create scrollable container
	container := lipgloss.NewStyle().
		Width(width).
		Height(height).
		Render(content)

	return container
}

// stopStreamingTab cancels streaming on a single tab by target ID.
// Local tab context is cancelled for TUI-side state; CancelTab is
// forwarded so the daemon's ritual/stream context (registered under
// the same channelID via CancellableStreamCtx) also tears down.
func (m *TUIModel) stopStreamingTab(tabTarget string) {
	m.tabs.CancelTabByID(tabTarget)
	// Cancelling is terminal for every ling on the tab: drop their liveness
	// entries and close their blocks, or late in-flight chunks would keep
	// resurrecting state and the blocks would never finalize.
	m.forgetLings(tabTarget, true)
	if m.court != nil {
		m.court.CancelTab(tabTarget)
	}
	if !m.tabs.AnyStreaming() {
		m.stopWaitingForResponse()
	}
	// Clear pending retry for this tab — user cancelled
	if m.connDropPendingRetry != nil {
		delete(m.connDropPendingRetry, tabTarget)
	}
}

// markLingStreaming records that lingID is streaming on channel, and keeps the
// tab itself streaming so chunks are not dropped while another ling finishes.
// It is a no-op for a channel with no tab: SetStreamingTabByTab would otherwise
// mark the active tab as streaming on behalf of a closed channel.
func (m *TUIModel) markLingStreaming(channel, lingID string) {
	if m.tabs.TabByTarget(channel) == nil {
		return
	}
	if m.streamingLings == nil {
		m.streamingLings = make(map[string]map[string]bool)
	}
	if m.streamingLings[channel] == nil {
		m.streamingLings[channel] = make(map[string]bool)
	}
	m.streamingLings[channel][lingID] = true
	m.tabs.SetStreamingTabByTab(channel)
}

// clearLingStreaming marks lingID done on channel. It reports whether other
// lings on the same channel are still streaming.
func (m *TUIModel) clearLingStreaming(channel, lingID string) bool {
	lings := m.streamingLings[channel]
	if lings == nil {
		return false
	}
	delete(lings, lingID)
	if len(lings) > 0 {
		return true
	}
	delete(m.streamingLings, channel)
	return false
}

// forgetLings drops the channel's liveness bookkeeping for every ling and
// closes the blocks of the lings that are now dead. asFailure marks those
// blocks failed (error/cancel paths). The survivors keep streaming.
//
// The chat is resolved strictly by channel: a channel with no tab left (the
// ruler closed the edict tab mid-stream) must not fall back to the active tab,
// or one edict's closure would finalize another edict's live ling blocks.
func (m *TUIModel) forgetLings(channel string, asFailure bool) {
	delete(m.streamingLings, channel)
	if tab := m.tabs.TabByTarget(channel); tab != nil && tab.Content.Chat != nil {
		tab.Content.Chat.FinalizeDeadLingAIMessages(m.streamingLings[channel], asFailure)
	}
}

// forgetLing drops one ling from the channel's bookkeeping and closes its block
// if it was the last one there. It reports whether other lings remain streaming.
// Like forgetLings it never resolves the chat through the active-tab fallback.
func (m *TUIModel) forgetLing(channel, lingID string, asFailure bool) bool {
	remaining := m.clearLingStreaming(channel, lingID)
	if tab := m.tabs.TabByTarget(channel); tab != nil && tab.Content.Chat != nil {
		tab.Content.Chat.FinalizeDeadLingAIMessages(m.streamingLings[channel], asFailure)
	}
	return remaining
}

// logAddressedDrop records a channel-addressed event that reached no tab. This
// slog line is the drop's record: toasts are transient and only the newest
// renders, so without the log a dropped event would vanish.
func logAddressedDrop(channel, msgType, detail string) {
	slog.Info("dropped addressed event: channel has no tab",
		"channel", channel, "message_type", msgType, "detail", detail)
}

// addressedChat resolves the chat a channel-addressed event belongs to, or
// reports the drop. A non-empty channel with no tab is NEVER re-addressed to
// the active tab: the event is recorded in slog (channel, message type and the
// identifying content), and failure-bearing events additionally raise a
// channel-named warning toast. An empty channel is the genuinely unaddressed
// case (local callers, tests) and keeps routing to the active tab.
//
// It returns (chat, true) when the event may be rendered, (nil, false) when it
// was dropped. Callers must not write to any chat on the false branch.
func (m *TUIModel) addressedChat(channel, msgType, detail string) (*ChatComponent, bool) {
	if channel == "" {
		return m.tabs.ActiveChat(), true
	}
	if chat := m.tabs.ChatByTab(channel); chat != nil {
		return chat, true
	}
	logAddressedDrop(channel, msgType, detail)
	return nil, false
}

// toastDroppedFailure raises the channel-named warning toast that accompanies
// a dropped failure-bearing event (the failure class: a failed minister, a
// tool error or a tool abort). The channel name leads the toast because the
// command line truncates to its width; the slog line from addressedChat is the
// record, this toast is the notice. Nil-guarded: many models in tests carry no
// command line.
func (m *TUIModel) toastDroppedFailure(channel, summary string) {
	if m.commandLine == nil {
		return
	}
	m.commandLine.AddToast(fmt.Sprintf("%s: %s", channel, summary), "warning", 6*time.Second)
}

// clearStreamingTab resets UI streaming state for a tab without touching its
// context. Use this when the session has already stopped itself (interrupted,
// errored, max-tokens) — cancelling again only creates feedback loops.
//
// It deliberately leaves ling liveness alone: it is also reached by non-terminal
// bookkeeping (a ritual step completing), where no ling died. The error and
// interrupt paths call forgetLings explicitly so a dead ling's block is closed
// and its entry cannot keep the tab Streaming forever.
func (m *TUIModel) clearStreamingTab(tabTarget string) {
	m.tabs.ClearStreamingByTab(tabTarget)
	if !m.tabs.AnyStreaming() {
		m.stopWaitingForResponse()
	}
}

// setTabExecutionID records the ritual execution a tab is streaming. An empty
// executionID (a live ritual step message always carries one) is ignored so a
// tab's known execution is not lost to a bookkeeping message that lacks it.
func (m *TUIModel) setTabExecutionID(channel, executionID string) {
	if channel == "" || executionID == "" {
		return
	}
	if m.tabExecutionIDs == nil {
		m.tabExecutionIDs = make(map[string]string)
	}
	m.tabExecutionIDs[channel] = executionID
}

// clearTabExecutionID drops a tab's tracked execution once it has reached a
// terminal state, so a later unrelated event for the same channel is not
// misattributed to an execution that has already ended.
func (m *TUIModel) clearTabExecutionID(channel string) {
	delete(m.tabExecutionIDs, channel)
}

// staleTerminalEvent reports whether a terminal ritual event carrying
// executionID belongs to an execution the client is not waiting on, so it must
// not be rendered into the tab's chat. It is the attribution guard incident
// 6c763d82ec035aa6 demands: daemon startup recovery replays terminal events for
// stale/sealed edicts, and those must never be rendered as the result of a
// freshly retried prompt.
//
// True only when the channel has a tab whose tracked execution provably differs
// from the event's. A tab with no tracked execution is not guessed at — a real
// terminal failure must stay visible.
func (m *TUIModel) staleTerminalEvent(channel, executionID string) bool {
	if channel == "" || executionID == "" {
		return false
	}
	current := m.tabExecutionIDs[channel]
	return current != "" && current != executionID
}

// stopStreaming cancels all streaming globally (used for shutdown).
func (m *TUIModel) stopStreaming() {
	m.tabs.CancelAllTabs()
	for channel := range m.streamingLings {
		m.forgetLings(channel, true)
	}
	m.stopWaitingForResponse()
	// Clear pending connection-drop retries — user cancelled
	m.connDropPendingRetry = nil
}

// handleConnectionLost is called when the RPC connection drops. It saves
// the prompt text and context files from every actively streaming tab
// for auto-retry after reconnect, resets streaming state, shows a toast,
// and starts watching for reconnect.
func (m TUIModel) handleConnectionLost() (tea.Model, tea.Cmd) {
	if m.connDropPendingRetry == nil {
		m.connDropPendingRetry = make(map[string]pendingRetry)
	}

	// Save the last prompt for each streaming tab. We pull from
	// sessionPromptHistory — the most recent entry is the in-flight one.
	for i := range m.tabs.tabs {
		tab := &m.tabs.tabs[i]
		if !tab.Streaming {
			continue
		}

		// Find the last prompt submitted for this tab. The sessionPromptHistory
		// is tab-agnostic (appended in handleEnterKey), so we use the last entry.
		if len(m.sessionPromptHistory) > 0 {
			last := m.sessionPromptHistory[len(m.sessionPromptHistory)-1]
			// Gather context files from the current session state
			var ctxFiles map[string]string
			if state, ok := m.currentSessionState(); ok {
				ctxFiles = state.ContextFiles
			}
			m.connDropPendingRetry[tab.Target] = pendingRetry{
				prompt:       last.Prompt,
				contextFiles: ctxFiles,
			}
			slog.Debug("connection lost: saved prompt for retry", "tab", tab.Target, "prompt_len", len(last.Prompt))
		}

		chat := m.tabs.ChatByTab(tab.Target)
		chat.AddMessage(fmt.Sprintf("%s⚠️  Connection lost", systemPrefix))
		chat.AddMessage(fmt.Sprintf("%s[Reconnecting… Your message will be retried.]", systemPrefix))
		chat.AddToRawHistory("CONN_LOST", "connection dropped during stream")
	}

	m.tabs.CancelAllTabs()
	m.stopWaitingForResponse()
	m.commandLine.AddToast("Connection lost — Reconnecting…", "warning", time.Second*5)

	// Wait for the reconnecting client to swap in a fresh conn. The
	// drop watcher is re-armed by handleConnectionRestored, once the new
	// open conn exists (re-arming now would grab the dead conn's closed
	// channel and fire again immediately).
	return m, waitForConnRestore(m.court)
}

// handleConnectionRestored is called after the RPC connection is re-established.
// It re-submits the prompt for each tab that was streaming when the connection
// dropped — but only when the reconnect landed on the same server process. A
// different instance id means the daemon restarted, so the saved prompts are
// dropped with an honest message rather than resubmitted into a dead stream.
func (m TUIModel) handleConnectionRestored() (tea.Model, tea.Cmd) {
	// The reconnecting client has swapped in a fresh conn; re-arm the
	// drop watcher so the next connection loss is detected too.
	var cmds []tea.Cmd
	cmds = append(cmds, watchConnDrop(m.court))

	if len(m.connDropPendingRetry) == 0 {
		// No pending retries — connectivity is back, nothing to resubmit.
		return m, tea.Batch(cmds...)
	}

	if classifyRetry(m.court) == retryDaemonRestarted {
		return m.handleDaemonRestarted(cmds)
	}

	for tabTarget, retry := range m.connDropPendingRetry {
		// The tab may have been closed while the connection was down.
		if chat := m.tabs.ChatByTab(tabTarget); chat != nil {
			chat.AddMessage(fmt.Sprintf("%s✓ Reconnected — retrying your message…", systemPrefix))
		}

		ctx := context.Background()
		if tab := m.tabs.TabByTarget(tabTarget); tab != nil {
			ctx = tab.Ctx
		}
		cmd := m.submitToCourt(ctx, retry.prompt, retry.contextFiles)
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	// Clear pending retries
	m.connDropPendingRetry = nil

	// Restart waiting indicator
	if waitCmd := m.startWaitingForResponse(); waitCmd != nil {
		cmds = append(cmds, waitCmd)
	}

	return m, tea.Batch(cmds...)
}

// handleDaemonRestarted abandons the saved retries after a reconnect that
// landed on a new daemon process. The restarted server has no memory of the
// in-flight streams, so resubmitting would attach a terminal event from a
// stale execution to the retried prompt — the phantom ABORTED of incident
// 6c763d82ec035aa6. Tell the ruler plainly instead.
func (m TUIModel) handleDaemonRestarted(cmds []tea.Cmd) (tea.Model, tea.Cmd) {
	const notice = "⚠️  Daemon restarted — your message was not retried; re-send"
	for tabTarget := range m.connDropPendingRetry {
		// The tab may have been closed while the connection was down.
		if chat := m.tabs.ChatByTab(tabTarget); chat != nil {
			chat.AddMessage(fmt.Sprintf("%s%s", systemPrefix, notice))
			chat.AddToRawHistory("CONN_RESTARTED", "daemon restarted; pending retry abandoned")
		}
	}
	m.connDropPendingRetry = nil
	m.commandLine.AddToast(notice, "warning", time.Second*10)
	m.stopWaitingForResponse()
	return m, tea.Batch(cmds...)
}

// handleAnsweringComplete closes the zhengming waiter and updates the DB.
// Runs in a goroutine from the Update loop.
func (m *TUIModel) handleAnsweringComplete(msg AnsweredMsg) {
	if m.court == nil {
		return
	}
	answer := strings.Join(msg.Answers, "; ")
	slog.Debug("handleAnsweringComplete: calling HandleZhengmingResponse",
		"request_id", msg.RequestID,
		"answer", answer,
		"court_type", fmt.Sprintf("%T", m.court))
	if err := m.court.HandleZhengmingResponse(context.Background(), msg.RequestID, answer); err != nil {
		slog.Error("failed to handle zhengming response", "error", err)
	}
}

// dismissZhengming retires a gate the Ruler dismissed (Esc / ctrl+c) without
// answering it. Runs in a goroutine from the Update loop.
func (m *TUIModel) dismissZhengming(requestID string) {
	if m.court == nil {
		return
	}
	if err := m.court.DismissZhengming(requestID, "court: dismissed by ruler"); err != nil {
		slog.Error("failed to dismiss zhengming", "request_id", requestID, "error", err)
	}
}

// openGateAnswering opens the existing answering dialog for a gate selected in
// the :gates view, routed the way a native ZhengmingPendingMsg would be: the
// gate's tab (or the minister's tab) receives it, so the answer flows through
// the AnsweredMsg path exactly as if the dialog had opened natively.
func openGateAnswering(m *TUIModel, gate GateItem) tea.Cmd {
	// Only a Court-pending request can be fetched and answered. A gate the
	// prompts hold but the Court no longer has as pending was answered or
	// retired elsewhere; the refreshed list is the truth.
	req, err := m.court.GetZhengming(gate.RequestID)
	if err != nil {
		if m.commandLine != nil {
			m.commandLine.AddToast(fmt.Sprintf("Gate %s is no longer pending: %v", gate.RequestID, err), "warning", 4*time.Second)
		}
		return handleGatesCommand(m, nil)
	}

	channelID := gate.ChannelID
	if !isRitualChannel(channelID) && court.IsIntentApprovalRequest(req) && req.EdictID > 0 {
		channelID = fmt.Sprintf("e%d", req.EdictID)
	}
	msg := court.ZhengmingPendingMsg{
		RequestID:  req.RequestID,
		EdictKey:   storage.EdictKey{ID: req.EdictID, Username: req.Username, Project: req.Project},
		MinisterID: req.MinisterID,
		ChannelID:  channelID,
		Questions:  req.Questions,
		Kind:       req.EffectiveKind(),
		Priority:   req.Priority,
	}
	if m.gateAnsweredRequests == nil {
		m.gateAnsweredRequests = make(map[string]bool)
	}
	m.gateAnsweredRequests[req.RequestID] = true
	return deliverGateDialog(m, msg)
}

// presentZhengmingDialog opens/switches to the routed tab, renders each
// question's full body text into that tab's chat viewport (deduplicated per
// RequestID) when a concise Summary is shown in the prompt, records the
// pending request on the tab, and opens Answering mode.
//
// It is the single funnel every delivery path converges on, so the consent
// branch lives here: an intent-approval gate is asked on the command line
// where the Ruler already is, never in the dialog. Its tab is not created or
// switched to, its body is not written, and it is never recorded on a prompt's
// answering state — a typed message on the ritual tab must not become a
// consent answer, bypassing the y-then-Enter that §5.3 makes normative.
func presentZhengmingDialog(m *TUIModel, msg court.ZhengmingPendingMsg) tea.Cmd {
	if msg.Kind.IsRulerConsent() {
		return m.enqueueConsentGate(msg)
	}
	if m.tabs.IsWelcome() {
		m.tabs.DismissWelcome()
	}
	createdTab := false
	if isRitualChannel(msg.ChannelID) && m.tabs.TabByTarget(msg.ChannelID) == nil {
		m.addTab(ritualTabLabel(msg.ChannelID), "ritual", msg.ChannelID, nil)
		createdTab = true
	}
	target := m.tabs.SwitchToZhengmingTarget(msg.ChannelID, msg.MinisterID)
	var chat *ChatComponent
	if target != "" {
		chat = m.tabs.ChatByTab(target)
	} else {
		chat = m.tabs.Content().Chat
	}
	// Establish the answering geometry AFTER routing, never before: m.prompt()
	// resolves through the active tab, so asking before the switch sizes the
	// prompt of the tab the Ruler is leaving and leaves this gate's fresh prompt
	// at MaxHeight 0 — the probe then answers "unknown", the tab keeps a copy, and
	// the next View() renders the document again (R5, e1146).
	m.prompt().establishAnsweringGeometry(m.height, m.width-2)

	// Remember the gate so the tab-copy decision can be re-made when the
	// geometry moves under it (resize, tab re-activation). The verdict is
	// recomputed every frame; the copy is written once, so the record and the
	// reality must be reconciled rather than trusted.
	if m.presentedGates == nil {
		m.presentedGates = make(map[string]court.ZhengmingPendingMsg)
	}
	if m.gateTabByRequest == nil {
		m.gateTabByRequest = make(map[string]string)
	}
	m.presentedGates[msg.RequestID] = msg
	if target != "" {
		m.gateTabByRequest[msg.RequestID] = target
	}
	if createdTab {
		// The record means "the routed chat holds the copy". A tab this gate
		// just created holds nothing, so a record left over from a closed tab
		// would suppress the only write into an empty viewport (e1146).
		delete(m.renderedZhengmingBodies, msg.RequestID)
	}

	if chat != nil {
		m.reconcileGateBody(msg, chat)
		chat.ScrollToBottom()
	}
	if target != "" {
		m.setPendingZhengming(target, msg.RequestID)
	}
	m.prompt().HandleZhengmingPending(msg)
	return nil
}

// reconcileGateBody makes the tab hold the full body of a gate exactly when the
// prompt cannot show it whole, and records the write so the two are not
// duplicated.
//
// It is idempotent and it is called from more than one frame, because the
// "shown whole" verdict is not a constant: answeringQuestionDisplay recomputes
// it on every render from the available height, so a terminal shrink can turn a
// fitting document into a windowed one after the copy was suppressed. A
// decision made once at presentation time then outlives the geometry that
// justified it, and the prompt promises "full text in the tab" about a tab the
// body was never written to (R5, e1146).
//
// The direction of error is deliberate: a body written when the prompt already
// shows it is a benign duplicate the Ruler can ignore, while a body lost to a
// shrink is a document the Ruler cannot read. So callers may reconcile whenever
// in doubt; this only ever writes.
func (m *TUIModel) reconcileGateBody(msg court.ZhengmingPendingMsg, chat *ChatComponent) {
	if chat == nil || msg.RequestID == "" {
		return
	}
	if m.renderedZhengmingBodies == nil {
		m.renderedZhengmingBodies = make(map[string]bool)
	}
	// The copy already exists: writing again would be the duplicate this
	// invariant forbids.
	if m.renderedZhengmingBodies[msg.RequestID] {
		return
	}
	// Price the verdict against the geometry the next View() will use. The
	// probe reads the prompt that owns the gate, so resolve it explicitly
	// rather than assuming the active tab.
	gatePrompt := m.promptForGate(msg.RequestID)
	if gatePrompt == nil {
		gatePrompt = m.prompt()
	}
	gatePrompt.establishAnsweringGeometry(m.height, m.width-2)

	// The probe prices the question the dialog is SHOWING (the first). Its
	// verdict therefore covers that question only: applying it to the whole
	// loop suppressed every later question's body as well, and a gate whose
	// first question fits while a later one does not rendered the later one
	// nowhere (e1146).
	shownWhole := gatePrompt.GateShowsDocumentWhole(msg)
	wroteAny := false
	for i, q := range msg.Questions {
		if i == 0 && shownWhole {
			// The prompt shows this one whole; a tab copy would be the second
			// render of the same document.
			continue
		}
		if q.Summary != "" && q.Text != "" && q.Text != q.Summary {
			chat.AddToRawHistory("CONTEXT", q.Text)
			chat.AddMessage(q.Text)
			wroteAny = true
		}
	}
	if wroteAny {
		m.renderedZhengmingBodies[msg.RequestID] = true
	}
}

// promptForGate returns the prompt holding requestID's answering state, or nil
// when the gate is not on any prompt (it was answered, retired, or parked on a
// tab this model no longer has).
func (m *TUIModel) promptForGate(requestID string) *PromptComponent {
	if requestID == "" {
		return nil
	}
	// The routing record is the direct answer: the tab the gate was delivered
	// to owns its prompt.
	if target := m.gateTabByRequest[requestID]; target != "" {
		if p, ok := m.prompts[target]; ok && p != nil {
			return p
		}
	}
	for _, p := range m.prompts {
		if p != nil && p.holdsAnswering(requestID) {
			return p
		}
	}
	return nil
}

// holdsAnswering reports whether requestID is the request this prompt is
// showing or has parked. It is a read-only probe: the gate reconciliation asks
// which prompt owns a request without disturbing that prompt's state.
func (p *PromptComponent) holdsAnswering(requestID string) bool {
	if requestID == "" {
		return false
	}
	if p.answering != nil && p.answering.RequestID == requestID {
		return true
	}
	return p.hasPending(requestID)
}

// reconcilePresentedGates re-makes every on-screen gate's tab-copy decision
// against the current geometry. It runs after the terminal size changes and
// after a tab is activated, the two moments that can invalidate a verdict the
// prompt made earlier (R5, e1146).
func (m *TUIModel) reconcilePresentedGates() {
	for requestID, msg := range m.presentedGates {
		target := m.gateTabByRequest[requestID]
		if target == "" {
			continue
		}
		chat := m.tabs.ChatByTab(target)
		if chat == nil {
			continue
		}
		m.reconcileGateBody(msg, chat)
	}
}

// deliverGateDialog routes a gate dialog to its tab and marks the request as
// pending there, the same steps the ZhengmingPendingMsg handler performs
// for a native dialog.
func deliverGateDialog(m *TUIModel, msg court.ZhengmingPendingMsg) tea.Cmd {
	return presentZhengmingDialog(m, msg)
}

// resumeGateSession is the Ruler's amendment (2026-11-17, reworded e1087):
// after all questions are answered from the :gates view, a new tab opens
// where the asking session is resumed so the Ruler watches the unblocked work
// continue. The resumed session learns the truth: time has passed, the Ruler
// is back and answered, and a summary is what is awaited — answers is the
// verbatim answer text (the DB row may not be written yet; the write happens
// in a goroutine after this runs).
func resumeGateSession(m *TUIModel, requestID string, answers []string) tea.Cmd {
	req, err := m.court.GetZhengming(requestID)
	if err != nil {
		return handleGatesCommand(m, nil)
	}

	channelID := fmt.Sprintf("e%d", req.EdictID)
	if m.tabs.TabByTarget(channelID) == nil {
		m.addTab(ritualTabLabel(channelID), "ritual", channelID, nil)
	} else {
		m.tabs.SwitchToTarget(channelID)
	}
	if chat := m.tabs.ChatByTab(channelID); chat != nil {
		days := int(time.Since(req.CreatedAt).Hours() / 24)
		if days < 1 {
			days = 1
		}
		chat.AddMessage(fmt.Sprintf("%sThe ruler has returned after %d days. They gave their answer and await your summary: %s.",
			systemPrefix, days, strings.Join(answers, "; ")))
	}

	if req.SessionID == "" || m.sessionStore == nil {
		// No birth session to restore (or no store in this mode); the tab is
		// still where the unblocked ritual's step output will stream to.
		return nil
	}

	m.creatingTab = channelID
	if loadFn := m.tabs.Content().loadSessionFn; loadFn != nil {
		return loadFn(req.SessionID)
	}
	return nil
}

// parseEdictActionRequestID checks if a RequestID is a synthetic edict action
// menu ID (format: "edict-<id>") and returns the edict ID.
func parseEdictActionRequestID(requestID string) (uint, bool) {
	if !strings.HasPrefix(requestID, "edict-") {
		return 0, false
	}
	parsed, err := strconv.ParseUint(strings.TrimPrefix(requestID, "edict-"), 10, 64)
	if err != nil {
		return 0, false
	}
	return uint(parsed), true
}

// dispatchEdictAction dispatches to the appropriate edict subcommand based on
// the selected menu option.
func dispatchEdictAction(m *TUIModel, edictID uint, answers []string) tea.Cmd {
	if len(answers) == 0 {
		return nil
	}
	action := answers[0]
	switch action {
	case "Status":
		return loadEdictDashboardCmd(m, edictID)
	case "Implement":
		// Pre-create the ritual tab immediately so the user sees instant
		// feedback rather than waiting for the daemon-side ritual manager
		// to send the first RitualStepMsg back. The ritual channel ID
		// follows the "e<N>" convention (see ritualChannelID).
		channelID := fmt.Sprintf("e%d", edictID)
		m.addTab(ritualTabLabel(channelID), "ritual", channelID, func(tab *Tab) tea.Cmd {
			chat := m.tabs.ChatByTab(channelID)
			chat.AddMessage(fmt.Sprintf("%sPreparing ritual for edict %d…", ritualPrefix, edictID))
			return nil
		})
		return tea.Batch(enactRitualForEdict(m, edictID, "swift-strike"), reloadEdictsListCmd(m))
	case "Chat":
		// Pre-create the edict tab and set restore flags so the session is
		// restored on the edict tab ("e<id>") instead of the minister's
		// original interactive tab.
		channelID := fmt.Sprintf("e%d", edictID)
		m.addTab(ritualTabLabel(channelID), "ritual", channelID, func(tab *Tab) tea.Cmd {
			chat := m.tabs.ChatByTab(channelID)
			chat.AddMessage(fmt.Sprintf("%sRestoring session for edict %d…", systemPrefix, edictID))
			return nil
		})
		m.creatingTab = channelID
		m.pendingPrompt = ""
		edict, err := m.court.GetEdict(edictID)
		if err != nil {
			return func() tea.Msg {
				return showToast(fmt.Sprintf("Edict not found: %d", edictID), "error", 3*time.Second)
			}
		}
		if edict.SessionID == "" {
			return func() tea.Msg {
				return showToast(fmt.Sprintf("No session linked to edict %d", edictID), "warning", 3*time.Second)
			}
		}
		if loadFn := m.tabs.Content().loadSessionFn; loadFn != nil {
			return loadFn(edict.SessionID)
		}
		return nil
	case "Seal":
		return handleEdictSeal(m, edictID, "")
	case "Cancel":
		return handleEdictCancel(m, edictID)
	case "Edit":
		return editEdictIntentCmd(m, edictID)
	case "Back":
		return reloadEdictsListCmd(m)
	default:
		return nil
	}
}

// editEdictIntentCmd opens the edict intent in $EDITOR and calls SetIntent
// with the modified text.
func editEdictIntentCmd(m *TUIModel, edictID uint) tea.Cmd {
	edict, err := m.court.GetEdict(edictID)
	if err != nil {
		return func() tea.Msg {
			return showSystemMsg(fmt.Sprintf("Edict not found: %d", edictID))
		}
	}
	originalText := edict.Intent

	tmpFile, err := os.CreateTemp("", "edict_edit_*.md")
	if err != nil {
		return func() tea.Msg {
			return showSystemMsg(fmt.Sprintf("Failed to create temp file: %v", err))
		}
	}
	tmpPath := tmpFile.Name()
	tmpFile.Close()

	if err := os.WriteFile(tmpPath, []byte(originalText), 0644); err != nil {
		os.Remove(tmpPath)
		return func() tea.Msg {
			return showSystemMsg(fmt.Sprintf("Failed to write temp file: %v", err))
		}
	}

	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = "vi"
	}

	cmd := exec.Command(editor, tmpPath)
	return tea.ExecProcess(cmd, func(err error) tea.Msg {
		defer os.Remove(tmpPath)
		if err != nil {
			return showSystemMsg(fmt.Sprintf("Editor failed: %v", err))
		}

		content, err := os.ReadFile(tmpPath)
		if err != nil {
			return showSystemMsg(fmt.Sprintf("Failed to read edited file: %v", err))
		}

		modified := strings.TrimRight(string(content), " \t\n\r")
		original := strings.TrimRight(originalText, " \t\n\r")
		if modified == original {
			return edictIntentUpdatedMsg{edictID: edictID, message: "No changes made to edict intent"}
		}

		if err := m.court.SetIntent(edictID, modified); err != nil {
			return edictIntentUpdatedMsg{edictID: edictID, message: fmt.Sprintf("Failed to update edict: %v", err)}
		}
		return edictIntentUpdatedMsg{edictID: edictID, message: fmt.Sprintf("Edict %d intent updated", edictID)}
	})
}

func (m *TUIModel) raiseCourtEvent(event storage.CourtEvent, params storage.JSON) {
	if m.court == nil {
		slog.Warn("Failed to raise event as court is nil", "event", event)
		return
	}
	var key storage.EdictKey
	switch event {
	case storage.EventCourtStarted, storage.EventCourtReady:
		key = m.court.CourtEdictKey()
	default:
		// Derive edict key from payload instead of stale currentEdictKey
		if edictID, ok := params["edict_id"].(uint); ok {
			key = m.court.EdictKey(edictID)
		} else {
			key = m.currentEdictKey // fallback for backward compatibility
		}
	}
	m.court.PublishEvent(key, event, params)
}
