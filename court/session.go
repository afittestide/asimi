package court

import (
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/internal"
	"github.com/afittestide/asimi/internal/atif"
	internalconfig "github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/internal/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/vmihailenco/msgpack/v5"
)

// atifRecorder is satisfied by *atif.TrajectoryRecorder. We use a local
// interface aliasing the atif package to avoid coupling the court
// package to the atif serialization types while still matching methods.
type atifRecorder = atif.AtifRecorder

// atifRecorderMessage is an alias for the atif recorder message type.
type atifRecorderMessage = atif.RecorderMessage

// atifRecorderContentBlock is an alias for the atif content block type.
type atifRecorderContentBlock = atif.RecorderContentBlock

// atifRecorderUsage is an alias for the atif usage type.
type atifRecorderUsage = atif.RecorderUsage

// atifRecorderCost is an alias for the atif cost type.
type atifRecorderCost = atif.RecorderCost

// atifRecorderToolResult is an alias for the atif tool result type.
type atifRecorderToolResult = atif.RecorderToolResult

// SessionPersister durably stores a Session. The court calls it as
// messages are added so :resume sees the conversation in near-real time.
// Implementations must be non-blocking: SaveSession is invoked from the
// streaming goroutine and must not stall it (the in-tree implementation
// queues onto a worker channel).
type SessionPersister interface {
	SaveSession(*Session)
}

func strPtr(s string) *string { return &s }
func textContent(s string) *schemas.ChatMessageContent {
	return &schemas.ChatMessageContent{ContentStr: &s}
}

// bifrostErrorToGoError extracts a non-nil error from a *schemas.BifrostError.
// Bifrost's ErrorField.Error is `error` tagged json:"-", so when the failure
// comes back from an HTTP response only ErrorField.Message is populated.
// Returning bifrostErr.Error.Error directly would silently drop the failure.
func bifrostErrorToGoError(be *schemas.BifrostError) error {
	if be == nil {
		return nil
	}
	if be.Error != nil {
		if be.Error.Error != nil {
			return be.Error.Error
		}
		if be.Error.Message != "" {
			return fmt.Errorf("%s", RedactProviderErrorMessage(be.Error.Message))
		}
	}
	return fmt.Errorf("bifrost error: %s", RedactProviderErrorMessage(be.String()))
}

// contextOverflowPhrases are provider phrasings that indicate the request
// was rejected because the prompt exceeds the model's context window. Match
// is case-insensitive; status 400/413 narrows non-overflow 400s out.
var contextOverflowPhrases = []string{
	"exceeds the available context size",
	"context_length_exceeded",
	"maximum context length",
	"too many tokens",
}

// httpStatusPattern captures the HTTP status embedded in a wrapped provider
// error ("... , status 400): ..." or "status 413: ..."). Shared by the
// context-overflow and transient-error classifiers.
var httpStatusPattern = regexp.MustCompile(`status (\d{3})\b`)

// isContextOverflowError reports whether err is a provider rejection caused
// by the prompt exceeding the context window. It matches when a known
// overflow phrase is present; when the error carries an HTTP status, only
// 400/413 qualify, so an unrelated 400 (no phrase) is never classified.
func isContextOverflowError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	hasPhrase := false
	for _, phrase := range contextOverflowPhrases {
		if strings.Contains(msg, phrase) {
			hasPhrase = true
			break
		}
	}
	if !hasPhrase {
		return false
	}
	// When a status made it onto the error string, it must be client-error
	// 400/413. Errors whose status never crossed the wire (bare stream
	// message) still classify on the phrase alone.
	if m := httpStatusPattern.FindStringSubmatch(msg); len(m) == 2 {
		if m[1] != "400" && m[1] != "413" {
			return false
		}
	}
	return true
}

// contextOverflowLimitPattern matches the token count in a provider message
// of the form "exceeds the available context size (131072 tokens)". The
// capture is the integer token count.
var contextOverflowLimitPattern = regexp.MustCompile(`exceeds the available context size \((\d+)\s+tokens?\)`)

// parseContextOverflowLimit extracts the provider-reported context window
// from a context-overflow error message. It returns 0 when the message does
// not carry a well-formed count, so a malformed message never fabricates a
// window.
func parseContextOverflowLimit(err error) int {
	if err == nil {
		return 0
	}
	m := contextOverflowLimitPattern.FindStringSubmatch(strings.ToLower(err.Error()))
	if len(m) < 2 {
		return 0
	}
	n, convErr := strconv.Atoi(m[1])
	if convErr != nil || n <= 0 {
		return 0
	}
	return n
}

// autoRecoveryCompactPrompt is the summarisation instruction used when Asimi
// auto-recovers from a context-overflow rejection. The interactive :compact
// command supplies its own prompt.
const autoRecoveryCompactPrompt = `The conversation exceeded the model's context window and must be compacted to continue.

Summarize the conversation history below so it can replace the history while preserving all essential information:
1. Capture the user's outstanding request and any pending work verbatim.
2. Preserve key decisions, file paths, code snippets, and changes made.
3. Maintain the chronological flow of work.
4. Exclude redundant tool calls and intermediate steps.

Format the response as a clear, well-organized summary that allows the conversation to continue seamlessly.`

// contextOverflowError is a classified context-window overflow. It is
// intentionally not rendered as a generic model error: the TUI maps it to a
// dedicated stream message and the session stays usable.
type contextOverflowError struct {
	Window int
	Cause  error
}

func (e *contextOverflowError) Error() string {
	if e.Window > 0 {
		return fmt.Sprintf("context window %d exceeded — use :compact or :new", e.Window)
	}
	return "context window exceeded — use :compact or :new"
}

func (e *contextOverflowError) Unwrap() error { return e.Cause }

// contextOverflowWindow reports whether err is (or wraps) a classified
// context-overflow error, returning its window when known.
func contextOverflowWindow(err error) (int, bool) {
	var coe *contextOverflowError
	if errors.As(err, &coe) {
		return coe.Window, true
	}
	return 0, false
}

// requestContext identifies the provider endpoint this session's
// completions target, for rendering failures with their request context.
func (s *Session) requestContext() ProviderRequestContext {
	baseURL := ""
	if s.config != nil {
		baseURL = s.config.BaseURL
	}
	return ChatRequestContext(s.Provider, baseURL)
}

// wrapBifrostError attaches request context (provider, effective base URL,
// method/path, HTTP status when present) to a provider failure.
// Never includes credentials or request payloads.
func (s *Session) wrapBifrostError(be *schemas.BifrostError) error {
	return s.requestContext().WrapBifrost("POST", be)
}

func bifrostStatusCode(be *schemas.BifrostError) *int {
	if be == nil {
		return nil
	}
	return be.StatusCode
}

// responseChoice holds the result of an LLM generation
type responseChoice struct {
	Content          string
	ReasoningContent string
	StopReason       string
	ToolCalls        []schemas.ChatAssistantMessageToolCall
	PromptTokens     int // actual prompt token count from provider (0 if unavailable)
	CompletionTokens int // actual completion token count from provider (0 if unavailable)

	CacheRead  int // prompt cache-read tokens from provider (0 if unavailable)
	CacheWrite int // prompt cache-write tokens from provider (0 if unavailable)
	Reasoning  int // reasoning/output token count from provider (0 if unavailable)
	InputCost  float64
	OutputCost float64
	TotalCost  float64
}

// --- Stream notification message types ---
//
// These carry across the RPC wire as MessagePack notifications. Field
// tags match the canonical JSON-ish on-wire names; keep them stable.

// StreamChunkMsg contains a streaming text chunk from the LLM.
//
// LingID and MinisterID attribute the chunk to the per-ling ignition session
// that produced it. Every ling session is attributed unconditionally: the
// court cannot know how many lings will end up sharing one "e<N>" tab (lings are
// inserted and ignited progressively), so the decision belongs to the renderer,
// which shows the visible token only when two or more owners actually landed.
// Interactive sessions and ritual steps leave both empty and render exactly as
// before.
type StreamChunkMsg struct {
	ChannelID          string  `msgpack:"channel_id"`
	Text               string  `msgpack:"text"`
	Reasoning          string  `msgpack:"reasoning,omitempty"`
	PercentContextUsed float64 `msgpack:"percent_context_used,omitempty"`
	LingID             string  `msgpack:"ling_id,omitempty"`
	MinisterID         string  `msgpack:"minister_id,omitempty"`
}

// StreamStartMsg signals that streaming has begun
type StreamStartMsg struct {
	ChannelID string `msgpack:"channel_id"`
	EdictID   uint   `msgpack:"edict_id,omitempty"`
}

// StreamCompleteMsg signals that streaming has completed successfully.
//
// LingID identifies the ling whose stream finished, so the TUI finalizes only
// that ling's block when several lings share one "e<N>" tab. Set on every ling
// session (attribution is unconditional); empty for streams that are not a
// ling's — interactive sessions and ritual steps — whose state is channel-wide.
type StreamCompleteMsg struct {
	ChannelID string `msgpack:"channel_id"`
	LingID    string `msgpack:"ling_id,omitempty"`
}

// StreamInterruptedMsg signals that streaming was interrupted.
//
// LingID identifies the ling whose stream was interrupted (see
// StreamCompleteMsg); empty for unattributed streams, whose state is
// channel-wide.
type StreamInterruptedMsg struct {
	ChannelID      string `msgpack:"channel_id"`
	PartialContent string `msgpack:"partial_content,omitempty"`
	LingID         string `msgpack:"ling_id,omitempty"`
}

// StreamErrorMsg signals an error during streaming. Err crosses the wire
// as a string; decoded values reconstruct a simple errors.New error.
// PartialContent carries any text accumulated before the failure.
//
// LingID identifies the ling whose stream failed, so a sibling ling's stream
// is not cancelled by it. Empty means the failure is channel-wide.
type StreamErrorMsg struct {
	ChannelID      string `msgpack:"-"`
	Err            error  `msgpack:"-"`
	PartialContent string `msgpack:"-"`
	LingID         string `msgpack:"-"`
}

type streamErrorMsgWire struct {
	ChannelID      string `msgpack:"channel_id"`
	Err            string `msgpack:"err,omitempty"`
	PartialContent string `msgpack:"partial_content,omitempty"`
	LingID         string `msgpack:"ling_id,omitempty"`
}

// MarshalMsgpack encodes StreamErrorMsg with Err as a plain string.
func (s StreamErrorMsg) MarshalMsgpack() ([]byte, error) {
	w := streamErrorMsgWire{
		ChannelID:      s.ChannelID,
		PartialContent: s.PartialContent,
		LingID:         s.LingID,
	}
	if s.Err != nil {
		w.Err = s.Err.Error()
	}
	return msgpack.Marshal(w)
}

// UnmarshalMsgpack decodes StreamErrorMsg, reconstructing Err via errors.New.
func (s *StreamErrorMsg) UnmarshalMsgpack(b []byte) error {
	var w streamErrorMsgWire
	if err := msgpack.Unmarshal(b, &w); err != nil {
		return err
	}
	s.ChannelID = w.ChannelID
	s.PartialContent = w.PartialContent
	s.LingID = w.LingID
	if w.Err != "" {
		s.Err = errors.New(w.Err)
	}
	return nil
}

// StreamMaxTokensReachedMsg signals that the response was truncated due to token limit
type StreamMaxTokensReachedMsg struct {
	ChannelID string `msgpack:"channel_id"`
	Content   string `msgpack:"content,omitempty"`
	LingID    string `msgpack:"ling_id,omitempty"`
}

// StreamRetryWarnMsg warns that a transient provider error occurred and the
// session is retrying with backoff. Unlike StreamErrorMsg it does not mark
// the session failed: no error status, no forgotten lings, the tab keeps
// streaming. Attempt is 1-based; Max is the retry budget (llm.max_retries);
// Backoff is the pause before the next attempt.
type StreamRetryWarnMsg struct {
	ChannelID string        `msgpack:"-"`
	Attempt   int           `msgpack:"-"`
	Max       int           `msgpack:"-"`
	Backoff   time.Duration `msgpack:"-"`
	Err       error         `msgpack:"-"`
	LingID    string        `msgpack:"-"`
}

type streamRetryWarnMsgWire struct {
	ChannelID string `msgpack:"channel_id"`
	Attempt   int    `msgpack:"attempt"`
	Max       int    `msgpack:"max"`
	BackoffMS int64  `msgpack:"backoff_ms"`
	Err       string `msgpack:"err,omitempty"`
	LingID    string `msgpack:"ling_id,omitempty"`
}

// MarshalMsgpack encodes StreamRetryWarnMsg for the notification wire.
func (s StreamRetryWarnMsg) MarshalMsgpack() ([]byte, error) {
	w := streamRetryWarnMsgWire{
		ChannelID: s.ChannelID,
		Attempt:   s.Attempt,
		Max:       s.Max,
		BackoffMS: int64(s.Backoff / time.Millisecond),
		LingID:    s.LingID,
	}
	if s.Err != nil {
		w.Err = s.Err.Error()
	}
	return msgpack.Marshal(w)
}

// UnmarshalMsgpack decodes StreamRetryWarnMsg from the notification wire.
func (s *StreamRetryWarnMsg) UnmarshalMsgpack(b []byte) error {
	var w streamRetryWarnMsgWire
	if err := msgpack.Unmarshal(b, &w); err != nil {
		return err
	}
	s.ChannelID = w.ChannelID
	s.Attempt = w.Attempt
	s.Max = w.Max
	s.Backoff = time.Duration(w.BackoffMS) * time.Millisecond
	s.LingID = w.LingID
	if w.Err != "" {
		s.Err = errors.New(w.Err)
	}
	return nil
}

// StreamContextOverflowMsg signals that a provider rejected the request
// because the prompt exceeds the context window, and that recovery could not
// fit. Unlike StreamErrorMsg it does not render a generic "Model Error:" nor
// mark the session failed — the session stays alive and the prompt remains
// recoverable. Window is the (provider-reported or parsed) window size when
// known, 0 otherwise.
type StreamContextOverflowMsg struct {
	ChannelID string `msgpack:"channel_id"`
	Window    int    `msgpack:"window,omitempty"`
	LingID    string `msgpack:"ling_id,omitempty"`
}

// SessionConfig holds configuration for minister sessions
type SessionConfig struct {
	LLM             internalconfig.LLMConfig
	AgentsFile      string
	Sandbox         internalconfig.SandboxConfig
	RunShellCommand internalconfig.RunShellCommandConfig
	WorkingDir      string
	AtifAgentName   string // non-empty enables ATIF trajectory recording
	RepoInfo        repo.RepoInfo
	// Runner is the edict's shell runner (worktree-aware when the edict is
	// routed into one). It is carried into each tool call's context so
	// run_shell_command executes in the edict's effective root instead of the
	// Court-wide runner bound to the project root. Nil falls back to the
	// Court-wide runner, preserving system-ritual (edict <= 1) behavior.
	Runner runners.Runner
}

// Session represents a chat session for a minister
type Session struct {
	ID          string    `json:"id"`
	CreatedAt   time.Time `json:"created_at"`
	LastUpdated time.Time `json:"last_updated"`
	FirstPrompt string    `json:"first_prompt"`
	Provider    string    `json:"provider"`
	Model       string    `json:"model"`
	WorkingDir  string    `json:"working_dir"`
	ProjectSlug string    `json:"project_slug,omitempty"`
	TabType     string    `json:"tab_type,omitempty"`

	// RepoInfo is the edict's repo info (worktree-aware) carried into each tool
	// call's context so 地 file tools resolve against the edict's effective root.
	// Runtime state, not part of the persisted public contract.
	RepoInfo repo.RepoInfo `json:"-"`

	// runner is the edict's shell runner, carried into each tool call's context
	// so run_shell_command executes in the edict's effective root. Nil means
	// "use the tool's registered (Court-wide) runner".
	runner runners.Runner `json:"-"`

	// permissions holds the calling minister's parsed Three Realms permissions,
	// propagated into each tool call's context via tools.PermissionsKey so
	// tools (such as MCPToolAdapter) can enforce execution-time permission gating.
	permissions    tools.Permissions `json:"-"`
	hasPermissions bool              `json:"-"`

	// bindMu guards RepoInfo, runner, and permissions once the session is live:
	// the Court re-binds unbound sessions when it is re-rooted (a `:switch`),
	// which can race a tool dispatch on the streaming goroutine.
	bindMu sync.RWMutex

	// ReasoningEffort, when non-empty, sets the reasoning.effort parameter on
	// outgoing chat requests ("low" | "medium" | "high"). Set by ritual steps
	// via their `effort:` key. Cleared automatically is not done here — callers
	// own the lifecycle (per-step, per-turn, etc.).
	ReasoningEffort string `json:"reasoning_effort,omitempty"`

	model  LLMProvider // LLM client (implements ChatCompletionRequest/ChatCompletionStreamRequest)
	config *internalconfig.LLMConfig

	// Per-session model context-size memo. Holds the resolved window for the
	// current provider:model (including registry/default resolutions) so the
	// TUI's per-render GetContextInfo() never re-probes bifrost on each
	// keystroke. Unlike the package-level modelContextByKey cache, a registry
	// or "guessed" default is stored here and never shared across sessions;
	// a model change displaces it. See getModelContextSize.
	//
	// ctxSizeApprox records whether the memoized window is a provider-reported
	// fact (false) or a registry estimate (true). Only a provider-reported
	// value or a token count parsed from a provider error is ever exact.
	ctxSizeKey    string
	ctxSize       int
	ctxSizeSet    bool
	ctxSizeApprox bool

	// providerWatchdog bounds a single provider request (chat or list-models
	// probe) so a wedged provider surfaces as a context error instead of
	// hanging the run forever (e1075). Zero disables it (tests).
	providerWatchdog time.Duration

	// retryFirstBackoff and retryBackoffCap are timing seams for the
	// transient-error retry schedule. Zero means "derive as production does":
	// firstRetryBackoff for the first pause and the config's
	// max_retry_backoff_seconds for the cap. Tests set millisecond values so a
	// retry-bound assertion does not sleep out the real schedule.
	retryFirstBackoff time.Duration
	retryBackoffCap   time.Duration

	// contextRecoveryDone guards the single context-overflow recovery and
	// retry per turn. It is set while recovering so the compaction request it
	// issues cannot itself trigger another recursive recovery.
	contextRecoveryDone bool
	atifRecorder        atifRecorder // ATIF trajectory recorder (non-nil when --atif is set)

	// Per-session output-cap memo. maxOut is the resolved cap for the current
	// provider:model (0 = provider reports none); maxOutSet guards it so the
	// unresolved case is memoized per session instead of re-probing bifrost on
	// every keystroke. Only a provider-reported value ever reaches
	// modelMaxOutputByKey; a "none" answer stays session-local. The memo feeds
	// outputReserve only — it is never sent on a request.
	maxOutKey    string
	maxOut       int
	maxOutSet    bool
	tools        []Tool
	messages     []schemas.ChatMessage
	notify       internal.NotifyFunc
	systemPrompt string
	channelID    string

	// lingID / ministerID attribute this session's stream chunks and tool call
	// notifications (propagated to CoreToolScheduler) to the ling that owns
	// them. The TUI always renders attributed ling output with its compact
	// per-tab ordinal prefix ("[L1] ", "[L2] ", ...). Empty for interactive
	// sessions and non-ling ritual steps, which render unchanged without a
	// prefix.
	lingID     string
	ministerID string

	// Tool execution.
	//
	// toolMu guards toolCatalog, toolDefs, tools, and excludedTools.
	// RegisterCourtTools and ReplaceCourtTools are the writers (the latter
	// refreshes live sessions when MCP tools are registered or revoked), and
	// the streaming paths below read the same state. Holding the lock keeps
	// that contract race-free for live refreshes.
	toolMu        sync.RWMutex
	toolCatalog   map[string]Tool
	toolDefs      []schemas.ChatTool
	excludedTools map[string]bool
	scheduler     *runners.CoreToolScheduler

	// Streaming
	accumulatedContent strings.Builder

	// Loop detection
	lastToolCallKey         string
	toolCallRepetitionCount int
	toolCallLoopHits        int

	// MessageCount is the number of messages (used for display in session listings)
	MessageCount int `json:"message_count,omitempty"`

	// PersistedMsgCount tracks how many messages have been persisted to DB.
	// Used by the incremental upsert save strategy to avoid re-inserting
	// messages that are already stored, and to prevent data loss when a
	// save fails mid-way.
	PersistedMsgCount int `json:"-"`

	// Context files - dynamically added via @ references
	ContextFiles map[string]string `json:"context_files"`

	// Transient scratchpad — injected once into the next user message and
	// cleared. Never persisted. Used by the Court to carry structured data
	// (e.g. precedent feedback) across turns without baking it into the
	// immutable system prompt.
	scratchpad string

	// Write protection - track files read during session
	filesRead map[string]bool

	// Token counts - updated when messages/context changes
	systemPromptTokens int
	systemToolsTokens  int
	memoryFilesTokens  int
	messagesTokens     int

	// Provider-reported token usage (from last LLM response)
	lastPromptTokens int // total input tokens reported by provider

	// Cumulative LLM usage counters for the whole session: every provider
	// response (streamed or not) adds its request wall time and its
	// provider-reported input/output tokens. The ritual runner reads them
	// once a step session finishes. usageMu guards the three totals —
	// appendMessage writes them from the streaming goroutine while readers
	// (e.g. the ritual runner at step end) read from another.
	usageMu           sync.Mutex
	totalModelTime    time.Duration
	totalInputTokens  int
	totalOutputTokens int

	// Session timing
	startTime time.Time

	// persister, if set, receives the session after every message append.
	// Sessions without a persister are ephemeral; see persist().
	// Implementations are expected to snapshot synchronously — the
	// streaming goroutine is the sole writer of messages, so reading
	// inside SaveSession before returning avoids races with later appends.
	persister SessionPersister
}

// NewSession creates a new minister session
func NewSession(
	model LLMProvider,
	cfg *SessionConfig,
	tools []Tool,
	scheduler *runners.CoreToolScheduler,
	notify internal.NotifyFunc,
	systemPrompt string,
	channelID string,
) (*Session, error) {
	now := time.Now()
	workingDir := ""
	if cfg != nil && cfg.WorkingDir != "" {
		workingDir = cfg.WorkingDir
	}

	session := &Session{
		ID:           GenerateID("session", now.String()),
		CreatedAt:    now,
		LastUpdated:  now,
		WorkingDir:   workingDir,
		model:        model,
		tools:        tools,
		messages:     []schemas.ChatMessage{},
		notify:       notify,
		systemPrompt: systemPrompt,
		channelID:    channelID,
		toolCatalog:  make(map[string]Tool),
		ContextFiles: make(map[string]string),
		filesRead:    make(map[string]bool),
		startTime:    now,
	}

	// Set config
	if cfg != nil {
		session.config = &cfg.LLM
		session.Provider = cfg.LLM.Provider
		session.Model = cfg.LLM.Model
		session.RepoInfo = cfg.RepoInfo
		session.runner = cfg.Runner
		// The resolved reasoning effort (CLI flag > env var > config > default)
		// becomes the session's default. Ritual-level `effort:` overrides (set on
		// the session per step) take precedence for the steps that declare one.
		session.ReasoningEffort = cfg.LLM.ReasoningEffort
	} else {
		session.config = &internalconfig.LLMConfig{}
	}
	if session.config.MaxTurns <= 0 {
		session.config.MaxTurns = 999
	}

	// Add system prompt as first message
	if systemPrompt != "" {
		session.messages = append(session.messages, schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleSystem,
			Content: textContent(systemPrompt),
		})
	}

	// Build tool catalog and definitions
	session.toolDefs, session.toolCatalog = buildLLMTools(tools)

	// Use provided scheduler or create a new one
	if scheduler != nil {
		session.scheduler = scheduler
		session.scheduler.SetNotify(notify, channelID)
	} else {
		session.scheduler = runners.NewCoreToolScheduler(notify)
		session.scheduler.SetNotify(notify, channelID)
	}

	// Initialize token counts
	session.updateTokenCounts()

	return session, nil
}

// GetModel returns the LLM client for this session
func (s *Session) GetModel() LLMProvider {
	return s.model
}

// Messages returns the session messages
func (s *Session) Messages() []schemas.ChatMessage {
	return s.messages
}

// SetMessages replaces the session messages (used when loading from storage).
// Does not trigger persist — restored sessions shouldn't immediately write
// themselves back to the DB.
func (s *Session) SetMessages(msgs []schemas.ChatMessage) {
	s.messages = msgs
}

// SetPersister attaches a persister; subsequent message appends will
// trigger a save. Call after SetMessages on restore so the load itself
// doesn't generate a write.
func (s *Session) SetPersister(p SessionPersister) {
	s.persister = p
}

// SetLingAttribution marks this session as the stream owner of a ling, so its
// StreamChunkMsgs and tool call notifications carry the ling and minister
// identity to the TUI. A blank lingID clears the attribution (plain
// interactive or ritual-step session).
func (s *Session) SetLingAttribution(lingID, ministerID string) {
	s.lingID = lingID
	s.ministerID = ministerID
	if s.scheduler != nil {
		s.scheduler.SetLingAttribution(lingID, ministerID)
	}
}

// SetAtifRecorder attaches an ATIF trajectory recorder. The recorder is
// started when the session is created and closed on session teardown.
func (s *Session) SetAtifRecorder(r atifRecorder) {
	s.atifRecorder = r
	if r != nil {
		r.Start()
	}
}

// UpdateModel sets the session's provider/model. When the model actually
// changes (or is first set after a recorder is attached) it records an
// ATIF model_change so downstream consumers observe the switch.
func (s *Session) UpdateModel(provider, modelID string) {
	if s.Provider != provider || s.Model != modelID {
		s.Provider = provider
		s.Model = modelID
		// The resolved context window is keyed by provider:model; a change must
		// displace the stale per-session memo so the next lookup resolves fresh.
		s.ctxSizeSet = false
		s.atifModelChanged(provider, modelID)
	}
}

// binding returns the session's tree binding (RepoInfo and runner) under the
// lock that re-binding takes.
func (s *Session) binding() (repo.RepoInfo, runners.Runner) {
	s.bindMu.RLock()
	defer s.bindMu.RUnlock()
	return s.RepoInfo, s.runner
}

// SetPermissions attaches the calling minister's parsed Three Realms
// permissions to the session so every tool call receives them via
// tools.PermissionsKey.
func (s *Session) SetPermissions(perm tools.Permissions) {
	if s == nil {
		return
	}
	s.bindMu.Lock()
	s.permissions = perm
	s.hasPermissions = true
	s.bindMu.Unlock()
}

// Permissions returns the minister permissions attached to this session and
// true, or the zero value and false if none were attached.
func (s *Session) Permissions() (tools.Permissions, bool) {
	if s == nil {
		return tools.Permissions{}, false
	}
	s.bindMu.RLock()
	defer s.bindMu.RUnlock()
	return s.permissions, s.hasPermissions
}

// bindToTree points the session at the Court's current tree. It is called when
// the Court is re-rooted (a `:switch`) on interactive minister sessions only:
// those hold no tree of their own, and a session cached before the switch
// would otherwise keep dispatching file tools against the previous tree.
// Ritual-step and ling sessions are never re-bound — their binding is the
// edict's worktree, deliberately narrower than the Court's.
func (s *Session) bindToTree(repoInfo repo.RepoInfo) {
	if s == nil || repoInfo.ProjectRoot == "" {
		return
	}
	s.bindMu.Lock()
	defer s.bindMu.Unlock()
	s.RepoInfo = repoInfo
}

// UpdateReasoningEffort sets the session's reasoning-effort level and
// records an ATIF thinking_level_change when the value changes.
func (s *Session) UpdateReasoningEffort(level string) {
	if level != "" && level != s.ReasoningEffort {
		s.ReasoningEffort = level
		s.atifThinkingLevelChanged(level)
	}
}

// Closeat recordings if attached.
func (s *Session) closeAtif() {
	if s.atifRecorder != nil {
		s.atifRecorder.Close()
		s.atifRecorder = nil
	}
}

// persist asks the persister to save the session. Called from the
// streaming goroutine after every message-list mutation. Sessions with
// no persister attached (ephemeral ritual tasks, sage diff reviews,
// forge/judge inner task sessions) silently skip; the call sites in
// chancellor.go, sage.go, MinisterBase.ProcessPrompt and Court.runLing are
// the only places that attach one. A ling session persists with an empty
// TabType so its transcript is durable without posing as a minister tab.
func (s *Session) persist() {
	if s.persister == nil {
		return
	}
	s.LastUpdated = time.Now()
	if s.FirstPrompt == "" {
		s.FirstPrompt = s.ExtractFirstPrompt()
	}
	s.persister.SaveSession(s)
}

// SetNotify updates the session's notify function and the scheduler's notify
func (s *Session) SetNotify(notify internal.NotifyFunc, channelID string) {
	s.notify = notify
	if channelID != "" {
		s.channelID = channelID
	}
	if s.scheduler != nil {
		s.scheduler.SetNotify(notify, s.channelID)
	}
}

// ChannelID returns the routing destination for stream messages
func (s *Session) ChannelID() string {
	return s.channelID
}

// SetChannelID updates the routing destination for stream messages
func (s *Session) SetChannelID(channelID string) {
	s.channelID = channelID
}

// AddMessage adds a message to the session
func (s *Session) AddMessage(role schemas.ChatMessageRole, content string) {
	s.messages = append(s.messages, schemas.ChatMessage{
		Role:    role,
		Content: textContent(content),
	})
	s.LastUpdated = time.Now()
	s.persist()
}

// RegisterCourtTools adds court-specific tools to the session's tool catalog.
// Re-registering a tool with the same name replaces it in place (catalog entry
// and tool definition) instead of appending a duplicate def, so a session that
// is handed a refreshed tool set stays consistent.
//
// Safe for concurrent use with the streaming goroutine: holds toolMu so a
// live re-registration cannot race the readers below.
func (s *Session) RegisterCourtTools(tools []Tool) {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()
	for _, tool := range tools {
		if tool == nil {
			continue
		}
		s.toolCatalog[tool.Name()] = tool
		def := toolDef(tool)
		replaced := false
		for i := range s.toolDefs {
			if s.toolDefs[i].Function != nil && s.toolDefs[i].Function.Name == tool.Name() {
				s.toolDefs[i] = def
				replaced = true
				break
			}
		}
		if !replaced {
			s.toolDefs = append(s.toolDefs, def)
		}
	}
}

// setExcludedTools records tool names excluded from this session (from
// CreateSessionOpts.ExcludeTools) so live ReplaceCourtTools refreshes never
// reintroduce excluded tools.
func (s *Session) setExcludedTools(names []string) {
	if s == nil || len(names) == 0 {
		return
	}
	excluded := make(map[string]bool, len(names))
	for _, name := range names {
		excluded[name] = true
	}
	s.toolMu.Lock()
	s.excludedTools = excluded
	s.toolMu.Unlock()
}

// ReplaceCourtTools atomically replaces the session's toolDefs and toolCatalog
// under toolMu. Unlike RegisterCourtTools, removed tools are dropped so MCP
// revocations, permission narrowings, and disconnects take effect immediately
// on live sessions.
//
// Safe for concurrent use with the streaming goroutine.
func (s *Session) ReplaceCourtTools(newTools []Tool) {
	if s == nil {
		return
	}
	s.toolMu.RLock()
	excluded := s.excludedTools
	s.toolMu.RUnlock()

	filtered := make([]Tool, 0, len(newTools))
	for _, tool := range newTools {
		if tool == nil {
			continue
		}
		if len(excluded) > 0 && excluded[tool.Name()] {
			continue
		}
		filtered = append(filtered, tool)
	}
	defs, catalog := buildLLMTools(filtered)

	s.toolMu.Lock()
	s.tools = filtered
	s.toolDefs = defs
	s.toolCatalog = catalog
	s.toolMu.Unlock()
}

// toolDefsSnapshot returns a copy of the tool definitions slice. The copy
// matters: RegisterCourtTools replaces defs in place, so handing out the
// shared backing array would race the writer once a caller marshals it
// outside toolMu (e.g. while building an LLM request).
func (s *Session) toolDefsSnapshot() []schemas.ChatTool {
	s.toolMu.RLock()
	defer s.toolMu.RUnlock()
	if len(s.toolDefs) == 0 {
		return nil
	}
	out := make([]schemas.ChatTool, len(s.toolDefs))
	copy(out, s.toolDefs)
	return out
}

// lookupTool resolves a tool by name from the session's catalog.
func (s *Session) lookupTool(name string) (Tool, bool) {
	s.toolMu.RLock()
	defer s.toolMu.RUnlock()
	tool, ok := s.toolCatalog[name]
	return tool, ok
}

// toolDef builds the LLM-facing definition for a tool.
func toolDef(tool Tool) schemas.ChatTool {
	desc := tool.Description()

	var params *schemas.ToolFunctionParameters
	if paramSchema := tool.ParameterSchema(); paramSchema != nil {
		if data, err := json.Marshal(paramSchema); err == nil {
			params = &schemas.ToolFunctionParameters{}
			json.Unmarshal(data, params)
		}
	}

	return schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:        tool.Name(),
			Description: &desc,
			Parameters:  params,
		},
	}
}

// AddTools adds court tools to the session
func (s *Session) AddTools(tools []Tool) {
	slog.Info("adding court tools to session", "count", len(tools))
	s.RegisterCourtTools(tools)
}

// --- Context Files Management ---

// AddContextFile adds file content to the context for the next prompt
func (s *Session) AddContextFile(path, content string) {
	s.ContextFiles[path] = content
	s.updateTokenCounts()
}

// ClearContext removes all dynamically added file content from the context
func (s *Session) ClearContext() {
	s.ContextFiles = make(map[string]string)
	s.updateTokenCounts()
}

// HasContextFiles returns true if there are files in the context
func (s *Session) HasContextFiles() bool {
	return len(s.ContextFiles) > 0
}

// GetContextFiles returns a copy of the context files map
func (s *Session) GetContextFiles() map[string]string {
	result := make(map[string]string)
	for k, v := range s.ContextFiles {
		result[k] = v
	}
	return result
}

// --- Session Persistence Helpers ---

// HasUserContent returns true if the session contains any Human or AI messages.
// Used to skip saving empty sessions.
func (s *Session) HasUserContent() bool {
	for _, msg := range s.messages {
		if msg.Role == schemas.ChatMessageRoleUser || msg.Role == schemas.ChatMessageRoleAssistant {
			return true
		}
	}
	return false
}

// ExtractFirstPrompt returns the text of the first Human message,
// truncated to 100 characters with "..." appended if longer.
func (s *Session) ExtractFirstPrompt() string {
	for _, msg := range s.messages {
		if msg.Role == schemas.ChatMessageRoleUser {
			if msg.Content != nil && msg.Content.ContentStr != nil {
				return *msg.Content.ContentStr
			}
		}
	}
	return ""
}

// --- Write Protection ---

// MarkFileAsRead records that a file has been read during this session
func (s *Session) MarkFileAsRead(path string) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = path
	}
	s.filesRead[absPath] = true
	slog.Debug("file marked as read", "path", absPath)
}

// HasFileBeenRead checks if a file has been read during this session
func (s *Session) HasFileBeenRead(path string) bool {
	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = path
	}
	return s.filesRead[absPath]
}

// CanWriteFile checks if a file can be written based on session rules:
// - File does not exist (new file)
// - OR file was read earlier in this session
func (s *Session) CanWriteFile(path string) (bool, string) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false, fmt.Sprintf("cannot resolve path: %v", err)
	}

	// Check if file exists
	_, err = os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return true, ""
		}
		return false, fmt.Sprintf("cannot check file status: %v", err)
	}

	// File exists - check if it was read in this session
	if s.HasFileBeenRead(absPath) {
		return true, ""
	}

	return false, fmt.Sprintf("file '%s' already exists and was not read in this session. Use read_file first to review the existing content", filepath.Base(path))
}

// --- Rollback Support ---

// GetMessageSnapshot returns the current size of the message history for rollback purposes
func (s *Session) GetMessageSnapshot() int {
	return len(s.messages)
}

// RollbackTo truncates the message history back to the provided snapshot index
func (s *Session) RollbackTo(snapshot int) {
	if snapshot < 1 {
		snapshot = 1 // always preserve the system prompt
	}
	if snapshot > len(s.messages) {
		snapshot = len(s.messages)
	}
	if snapshot < len(s.messages) {
		s.messages = s.messages[:snapshot]
		s.updateTokenCounts()
	}

	// Reset tool loop detection state when rolling back
	s.lastToolCallKey = ""
	s.toolCallRepetitionCount = 0
	s.toolCallLoopHits = 0
}

// Rollback discards all messages except the system prompt, keeping token counts updated
func (s *Session) Rollback() {
	s.RollbackTo(1)
}

// ClearHistory clears the conversation history but keeps the system message
func (s *Session) ClearHistory() {
	if len(s.messages) > 0 && s.messages[0].Role == schemas.ChatMessageRoleSystem {
		s.messages = s.messages[:1]
	} else {
		s.messages = []schemas.ChatMessage{}
	}
	s.lastToolCallKey = ""
	s.toolCallRepetitionCount = 0
	s.toolCallLoopHits = 0
	s.updateTokenCounts()
	s.startTime = time.Now()
	s.ClearContext()
}

// --- Token Counting ---

const (
	contextBarWidth          = 10
	autocompactBufferRatio   = 0.225
	memoryFileOverheadTokens = 20
	defaultUnknownContextRef = 8192
)

// modelContextRule pairs a compiled regexp with a context window size.
// Rules are matched in order and the first match wins.
type modelContextRule struct {
	pattern *regexp.Regexp
	size    int
}

// modelContextSizes maps a "<provider>:<model>" key to a context window size.
// Rules are matched in order and the first match wins, so per-model custom
// sizes must be listed before their family general size, and family sizes
// before the provider-level fallback. OpenRouter models carry their own base
// provider inside the model half ("provider/model"), while direct providers
// use the bare model name; the optional provider prefix keeps one rule able to
// match a family across both delivery routes.
var modelContextSizes = []modelContextRule{
	// --- Per-model overrides (before family defaults) ---
	// Gemini 1.5 Pro: a 2M window (rest of the gemini family is 1M).
	{regexp.MustCompile(`^[^:]+:(google/)?gemini-1\.5-pro.*$`), 2_000_000},
	// Moonshot Kimi k2.6: a 262k window (rest of the kimi family is 128k).
	{regexp.MustCompile(`^[^:]+:moonshotai/kimi-k2\.6$`), 262_000},
	// OpenAI gpt-4o: 128k (below the openai default and the 1M gpt-4.1 line).
	{regexp.MustCompile(`^[^:]+:(openai/)?gpt-4o$`), 128_000},
	// DeepSeek v3.2 and R1: 128k (below the 1M deepseek-v4 line).
	{regexp.MustCompile(`^[^:]+:deepseek/(deepseek-)?v3\.2$`), 128_000},
	{regexp.MustCompile(`^[^:]+:deepseek/(deepseek-)?r1$`), 128_000},
	// MiniMax (AWS Bedrock bedrock-mantle endpoint, dotted form): 196k.
	{regexp.MustCompile(`^[^:]+:minimax\.minimax-m2\.5$`), 196_000},

	// --- General family sizes (shared across providers) ---
	// DeepSeek v4 line: 1M.
	{regexp.MustCompile(`deepseek-v4`), 1_000_000},
	{regexp.MustCompile(`kimi-k3`), 1_000_000},
	{regexp.MustCompile(`glm-5\.[23]`), 1_000_000},
	// Anthropic Claude: 200k.
	{regexp.MustCompile(`^[^:]+:(anthropic/)?claude-.*$`), 200_000},
	// OpenAI gpt-4.1 line: 1M.
	{regexp.MustCompile(`^[^:]+:(openai/)?gpt-4\.1.*$`), 1_000_000},
	// Google Gemini (broad family): 1M.
	{regexp.MustCompile(`^[^:]+:(google/)?gemini-.*$`), 1_000_000},
	// MiniMax via OpenRouter (slash form): 1M.
	{regexp.MustCompile(`^[^:]+:minimax/minimax-m2\.[57]$`), 1_000_000},
	{regexp.MustCompile(`^[^:]+:mistralai/.*$`), 128_000},
	{regexp.MustCompile(`^[^:]+:qwen/qwen3\.5-397b-a17b$`), 128_000},

	// --- General provider fallbacks ---
	{regexp.MustCompile(`^anthropic:.*$`), 200_000},
	{regexp.MustCompile(`^bedrock:.*$`), 200_000},
	{regexp.MustCompile(`^openai:.*$`), 128_000},
	{regexp.MustCompile(`^openrouter:.*$`), 128_000},
	{regexp.MustCompile(`^googleai:.*$`), 1_000_000},
}

// modelMaxOutputTokens caps the output reserve for models with provider-side
// output limits below the default. It never reaches the wire — chat requests
// send no MaxCompletionTokens. Key matches the model ID exactly.
var modelMaxOutputTokens = map[string]int{
	"minimax.minimax-m2.5": 8192,
}

// ContextInfo holds information about context usage.
type ContextInfo struct {
	Model              string
	TotalTokens        int
	TotalTokensApprox  bool // TotalTokens is a registry estimate, not provider-reported
	UsedTokens         int
	SystemPromptTokens int
	SystemToolsTokens  int
	MemoryFilesTokens  int
	MessagesTokens     int
	FreeTokens         int
	AutocompactBuffer  int
}

// GetContextInfo returns detailed information about context usage.
func (s *Session) GetContextInfo() ContextInfo {
	info := ContextInfo{
		Model:              s.getModelName(),
		TotalTokens:        s.getModelContextSize(),
		TotalTokensApprox:  s.contextSizeIsApprox(),
		SystemPromptTokens: s.systemPromptTokens,
		SystemToolsTokens:  s.systemToolsTokens,
		MemoryFilesTokens:  s.memoryFilesTokens,
		MessagesTokens:     s.messagesTokens,
	}

	// Use provider-reported token count when available (more accurate than estimation)
	if s.lastPromptTokens > 0 {
		info.UsedTokens = s.lastPromptTokens
	} else {
		info.UsedTokens = info.SystemPromptTokens + info.SystemToolsTokens + info.MemoryFilesTokens + info.MessagesTokens
	}

	buffer := int(math.Round(float64(info.TotalTokens) * autocompactBufferRatio))
	maxBuffer := info.TotalTokens - info.UsedTokens
	if maxBuffer < 0 {
		maxBuffer = 0
	}
	if buffer > maxBuffer {
		buffer = maxBuffer
	}
	info.AutocompactBuffer = buffer

	free := info.TotalTokens - info.UsedTokens - info.AutocompactBuffer
	if free < 0 {
		free = 0
	}
	info.FreeTokens = free

	return info
}

// getModelName returns the configured model name when available.
func (s *Session) getModelName() string {
	if s.config != nil && s.config.Model != "" {
		return s.config.Model
	}
	return "Unknown"
}

// matchContextRule returns the first rule whose pattern matches the full
// "<provider>:<model>" key, or 0 when no rule matches.
func matchContextRule(rules []modelContextRule, key string) int {
	for _, r := range rules {
		if r.pattern.MatchString(key) {
			return r.size
		}
	}
	return 0
}

// ApproximateContextSize resolves an approximate context window for a
// provider:model key from the same registry getModelContextSize uses. It
// returns 0 when no rule matches. Callers must present a non-zero result as
// an estimate, never as a provider-reported value.
func ApproximateContextSize(provider, model string) int {
	model = strings.ToLower(model)
	if idx := strings.Index(model, ":"); idx > 0 {
		model = model[:idx]
	}
	return matchContextRule(modelContextSizes, strings.ToLower(provider)+":"+model)
}

// modelContextByKey caches provider-reported context window sizes, keyed
// "provider:model". Lazily populated on first miss from the provider probe
// or from a value parsed out of a provider error. It holds exact values
// only — a registry estimate is never shared here, so no session can
// inherit a guess as fact. Shared across all sessions — one network call
// per model.
var modelContextByKey sync.Map // map[string]int

// modelMaxOutputByKey caches provider-reported output caps, keyed
// "provider:model". Lazily populated on first miss from the provider probe;
// it sizes the compaction reserve only and is never sent on a request. It
// holds exact provider-reported values only — never a registry estimate.
// Shared across all sessions — one network call per model.
var modelMaxOutputByKey sync.Map // map[string]int

// providerModelInfo is the result of a list-models probe: the advertised
// context window and output cap, either of which may be 0 (unreported).
type providerModelInfo struct {
	ContextLength int
	MaxOutput     int
}

// The provider-model probe is a network-touching, runtime provider-queue
// creation risk (e1075): an unsupported provider must never be probed, and a
// failed or empty probe must never be retried on a render loop. isProbedProvider
// short-circuits unsupported keys (no network call, no bifrost provider
// queue), and providerModelInfoByKey memoizes failed probes per provider:model
// so they are never repeated.
var providerModelInfoByKey sync.Map // map[string]providerModelInfo

// isProbedProvider reports whether a provider key can possibly answer a
// list-models probe: a bifrost standard provider, or a custom provider
// configured via its <PROVIDER>_BASE_URL environment variable. Any other key
// is unsupported — probing it would make bifrost lazily create a provider
// queue for an uninitialized provider, and the resulting queue send wedges
// the request forever (e1075).
func isProbedProvider(provider string) bool {
	if provider == "" {
		return false
	}
	if isStandardProvider(schemas.ModelProvider(provider)) {
		return true
	}
	return getBaseURLFromEnv(provider) != ""
}

// lookupProviderModel resolves the providerModelInfo for a provider:model,
// probing the provider at most once. An unsupported provider resolves to
// zeros without touching the network or creating a bifrost provider queue;
// a failed/empty probe is memoized so the key is never re-probed; a
// successful probe's exact values are shared via modelContextByKey /
// modelMaxOutputByKey by the callers.
func (s *Session) lookupProviderModel(provider, modelName string) providerModelInfo {
	if !isProbedProvider(provider) {
		// Unsupported provider: resolved without probing. Bifrost would
		// lazily create a provider queue for an uninitialized provider, and
		// the resulting queue send wedges the request forever — fail fast
		// with zeros and never touch the network (e1075).
		return providerModelInfo{}
	}
	if s.model == nil || s.config == nil {
		return providerModelInfo{}
	}
	key := provider + ":" + modelName
	if v, ok := providerModelInfoByKey.Load(key); ok {
		return v.(providerModelInfo)
	}
	info := s.listProviderModel(provider, modelName)
	if info.ContextLength == 0 && info.MaxOutput == 0 {
		// Failed/empty probe: memoize the failure so this key is never
		// re-probed — a bogus or unreachable provider must never trigger a
		// second probe (and, for unsupported keys, a runtime provider-queue
		// creation) (e1075).
		providerModelInfoByKey.Store(key, info)
	}
	return info
}

// defaultProviderWatchdog bounds a single provider request when the config
// supplies no explicit value. Generous against slow-but-alive providers;
// finite so a wedged provider never hangs a headless run forever (e1075).
const defaultProviderWatchdog = 10 * time.Minute

// watchdogCtx derives the request context for a provider call. A zero
// providerWatchdog uses the default. The derived context keeps the parent's
// values (slog etc.) and cancellation while adding the watchdog deadline.
func (s *Session) watchdogCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	d := s.providerWatchdog
	if d <= 0 {
		d = defaultProviderWatchdog
	}
	return context.WithTimeout(ctx, d)
}

// listProviderModel queries the LLM provider for the named model's metadata
// (context window and output cap). Best-effort: on any error, empty result,
// or unknown model it returns zero values.
func (s *Session) listProviderModel(provider, modelName string) providerModelInfo {
	if s.model == nil || s.config == nil || s.config.Provider == "" || s.config.Model == "" {
		return providerModelInfo{}
	}

	probeCtx, cancelProbe := s.watchdogCtx(context.Background())
	defer cancelProbe()
	ctx := schemas.NewBifrostContext(probeCtx, schemas.NoDeadline)
	prov := schemas.ModelProvider(asimiProviderToBifrostCourt(strings.ToLower(provider)))
	resp, bifrostErr := s.model.ListModelsRequest(ctx, &schemas.BifrostListModelsRequest{
		Provider: prov,
	})
	if bifrostErr != nil {
		slog.Debug("failed to list models from bifrost", "error", bifrostErrorToGoError(bifrostErr))
		return providerModelInfo{}
	}
	if resp == nil {
		return providerModelInfo{}
	}

	for _, m := range resp.Data {
		if m.ID != modelName {
			continue
		}
		info := providerModelInfo{}
		if m.ContextLength != nil && *m.ContextLength > 0 {
			info.ContextLength = *m.ContextLength
		} else if m.MaxInputTokens != nil && m.MaxOutputTokens != nil &&
			*m.MaxInputTokens > 0 && *m.MaxOutputTokens > 0 {
			info.ContextLength = *m.MaxInputTokens + *m.MaxOutputTokens
		}
		if m.MaxOutputTokens != nil && *m.MaxOutputTokens > 0 {
			info.MaxOutput = *m.MaxOutputTokens
		}
		return info
	}
	return providerModelInfo{}
}

// currentContextKey returns the normalized "<provider>:<model>" cache key
// for the active session model, with any routing tag (":nitro", ":free")
// stripped from the model half. provider and model are the normalized parts.
func (s *Session) currentContextKey() (key, provider, modelName string) {
	modelName = strings.ToLower(s.getModelName())
	if idx := strings.Index(modelName, ":"); idx > 0 {
		modelName = modelName[:idx]
	}
	if s.config != nil {
		provider = strings.ToLower(s.config.Provider)
	}
	return provider + ":" + modelName, provider, modelName
}

// getModelContextSize returns the context window size for the current model.
// Otherwise the provider-reported window (bifrost list-models) is the source
// of truth and is probed first; only when the provider reports nothing does
// the registry supply an approximate fallback. Exact values are shared via
// modelContextByKey; an estimate is memoized per-session only.
func (s *Session) getModelContextSize() int {
	key, provider, modelName := s.currentContextKey()

	// Per-session fast path: the window was already resolved for this exact
	// provider:model during this session's lifetime. This is what keeps the
	// TUI's per-render GetContextInfo() from re-probing bifrost on keystrokes.
	if s.ctxSizeSet && s.ctxSizeKey == key {
		return s.ctxSize
	}

	// Explicit operator override wins over everything — including what the
	// endpoint advertises. Gateways commonly advertise stale or default
	// windows (e.g. context_window=8192 for a 1M-token model) that would
	// otherwise starve the autocompact budget and misreport free space.
	if s.config != nil && s.config.ContextWindow > 0 {
		slog.Info("using context size from config override", "size", s.config.ContextWindow)
		s.rememberContextSize(key, s.config.ContextWindow, false)
		return s.config.ContextWindow
	}

	// Shared lazy path: a provider-reported value already learned for this
	// provider:model. Exact only — a registry guess never lands here.
	if size, ok := modelContextByKey.Load(key); ok {
		s.rememberContextSize(key, size.(int), false)
		return size.(int)
	}

	// Provider-reported window first — the authoritative source of truth.
	// The registry can overestimate for self-hosted OpenAI-compatible
	// proxies, so it must never win over what the endpoint advertises.
	// The same probe carries the advertised output cap; seed it into
	// modelMaxOutputByKey so outputReserve never re-probes.
	// An unsupported provider resolves to zeros here without any probe
	// (e1075): no network call, no bifrost runtime provider queue.
	if info := s.lookupProviderModel(provider, modelName); info.ContextLength > 0 {
		if info.MaxOutput > 0 {
			modelMaxOutputByKey.Store(key, info.MaxOutput)
		}
		modelContextByKey.Store(key, info.ContextLength) // real provider value, safe to share
		s.rememberContextSize(key, info.ContextLength, false)
		slog.Info("using context size reported by provider", "size", info.ContextLength)
		return info.ContextLength
	}

	// Provider reported nothing: fall back to the deterministic registry and
	// mark the result approximate so callers never present it as exact.
	if size := matchContextRule(modelContextSizes, key); size > 0 {
		slog.Info("using approximate context size from registry", "size", size)
		s.rememberContextSize(key, size, true)
		return size
	}

	// Unresolvable. A "guessed" default must never enter the shared package
	// cache (a later session would inherit a fabricated value), but we still
	// memoize it per-session so the render loop doesn't re-probe bifrost on
	// every keystroke.
	slog.Warn("context window unknown; not guessing", "provider", provider, "model", modelName)
	s.rememberContextSize(key, defaultUnknownContextRef, true)
	return defaultUnknownContextRef
}

// contextSizeIsApprox reports whether the current session's memoized window
// is a registry estimate rather than a provider-reported fact.
func (s *Session) contextSizeIsApprox() bool {
	key, _, _ := s.currentContextKey()
	if s.ctxSizeSet && s.ctxSizeKey == key {
		return s.ctxSizeApprox
	}
	return false
}

// rememberContextSize memoizes the resolved window size for the active
// provider:model in the per-session cache. Only the current key is kept; a
// provider/model change naturally displaces the stale entry. approx marks
// a registry estimate (never to be shown as exact).
func (s *Session) rememberContextSize(key string, size int, approx bool) {
	s.ctxSizeKey = key
	s.ctxSize = size
	s.ctxSizeSet = true
	s.ctxSizeApprox = approx
}

// learnContextSizeFromError seeds the per-session and shared caches with an
// authoritative window parsed from a provider context-length error. Values
// parsed here override any registry guess; a non-positive size is ignored so
// a malformed message can never fabricate a window.
func (s *Session) learnContextSizeFromError(size int) {
	if size <= 0 {
		return
	}
	key, _, _ := s.currentContextKey()
	modelContextByKey.Store(key, size)
	s.rememberContextSize(key, size, false)
	slog.Info("learned context window from provider error", "size", size)
}

// updateTokenCounts recalculates and stores token counts for all context components
func (s *Session) updateTokenCounts() {
	s.systemPromptTokens = s.countSystemPromptTokens()
	s.systemToolsTokens = s.countSystemToolsTokens()
	s.memoryFilesTokens = s.countMemoryFilesTokens()
	s.messagesTokens = s.countMessagesTokens()
}

// countSystemPromptTokens counts tokens in the system prompt.
func (s *Session) countSystemPromptTokens() int {
	if len(s.messages) == 0 {
		return 0
	}
	if s.messages[0].Role != schemas.ChatMessageRoleSystem {
		return 0
	}

	if s.messages[0].Content != nil && s.messages[0].Content.ContentStr != nil {
		return s.countTokens(*s.messages[0].Content.ContentStr)
	}
	return 0
}

// countSystemToolsTokens counts tokens in tool definitions.
func (s *Session) countSystemToolsTokens() int {
	defs := s.toolDefsSnapshot()
	if len(defs) == 0 {
		return 0
	}
	toolsJSON, err := json.Marshal(defs)
	if err != nil {
		return 0
	}
	return s.countTokens(string(toolsJSON))
}

// countMemoryFilesTokens counts tokens in dynamically added context files.
func (s *Session) countMemoryFilesTokens() int {
	if len(s.ContextFiles) == 0 {
		return 0
	}
	totalTokens := 0
	for path, content := range s.ContextFiles {
		totalTokens += s.countTokens(path)
		totalTokens += s.countTokens(content)
		totalTokens += memoryFileOverheadTokens
	}
	return totalTokens
}

// countMessagesTokens counts tokens in conversation history (excluding the system message).
func (s *Session) countMessagesTokens() int {
	if len(s.messages) <= 1 {
		return 0
	}
	totalTokens := 0
	for i := 1; i < len(s.messages); i++ {
		msg := s.messages[i]
		if msg.Content != nil && msg.Content.ContentStr != nil {
			totalTokens += s.countTokens(*msg.Content.ContentStr)
		}
		if msg.ChatAssistantMessage != nil {
			for _, tc := range msg.ChatAssistantMessage.ToolCalls {
				if tc.Function.Name != nil {
					totalTokens += s.countTokens(*tc.Function.Name)
				}
				totalTokens += s.countTokens(tc.Function.Arguments)
			}
		}
		if msg.ChatToolMessage != nil && msg.ChatToolMessage.ToolCallID != nil {
			totalTokens += s.countTokens(*msg.ChatToolMessage.ToolCallID)
		}
	}
	return totalTokens
}

// countTokens provides a simple word-based token estimation.
func (s *Session) countTokens(text string) int {
	if text == "" {
		return 0
	}
	return len(strings.Fields(text)) * 4 / 3
}

// GetContextUsagePercent returns the percentage of context used (0-100)
func (s *Session) GetContextUsagePercent() float64 {
	info := s.GetContextInfo()
	if info.TotalTokens <= 0 {
		return 0
	}
	return (float64(info.UsedTokens) / float64(info.TotalTokens)) * 100
}

// --- History Compaction ---

// Bounds for the summary request built by CompactHistory. The prompt handed
// to the model must fit the same window that triggered the overflow, leaving
// room for the system prompt and the model's output cap. minCompactContentTokens
// keeps at least a token of conversation in pathological tiny-window cases.
const (
	minCompactContentTokens = 256
	compactSectionOverhead  = 16
)

// outputReserve returns the number of output tokens withheld from the window
// when sizing the compaction budget. It is never sent on a request: chat
// requests leave MaxCompletionTokens nil so bifrost supplies the provider's
// model-aware default. Reserve order: provider-reported MaxOutputTokens
// (exact, shared via modelMaxOutputByKey), else the hardcoded
// modelMaxOutputTokens map, else the 262144 default — always the minimum of
// what applies.
func (s *Session) outputReserve() int {
	maxTokens := 262144
	if s.config != nil {
		key, provider, modelName := s.currentContextKey()
		// Per-session fast path: already resolved for this provider:model.
		if !s.maxOutSet || s.maxOutKey != key {
			out := 0
			if v, ok := modelMaxOutputByKey.Load(key); ok {
				out = v.(int)
			} else if info := s.lookupProviderModel(provider, modelName); info.MaxOutput > 0 {
				out = info.MaxOutput
				modelMaxOutputByKey.Store(key, out) // real provider value, safe to share
			}
			s.maxOutKey, s.maxOut, s.maxOutSet = key, out, true
		}
		if s.maxOut > 0 && s.maxOut < maxTokens {
			maxTokens = s.maxOut
		}
	}
	if cap, ok := modelMaxOutputTokens[s.Model]; ok && cap < maxTokens {
		maxTokens = cap
	}
	return maxTokens
}

// compactBudget returns the token budget the assembled summary prompt must
// respect: the known window minus the system prompt and an output reserve,
// where the reserve never swallows more than a quarter of the window.
func (s *Session) compactBudget() int {
	window := s.getModelContextSize()
	reserve := s.outputReserve()
	if quarter := window / 4; quarter > 0 && reserve > quarter {
		reserve = quarter
	}
	budget := window - s.systemPromptTokens - reserve
	if budget < minCompactContentTokens {
		budget = minCompactContentTokens
	}
	return budget
}

// truncationMarker marks a truncated piece of text. Its tokens are charged
// against the truncation budget so the result never exceeds maxTokens.
const truncationMarker = "\n…[truncated]"

// truncateToTokens truncates text to at most maxTokens estimated tokens,
// cutting on a word boundary and marking the cut. It returns text unchanged
// when it already fits. The returned string's countTokens is guaranteed to be
// ≤ maxTokens: the marker's tokens are reserved up front and the kept-word
// count is shrunk until the assembled text verifiably fits.
func (s *Session) truncateToTokens(text string, maxTokens int) string {
	if maxTokens <= 0 {
		return ""
	}
	if s.countTokens(text) <= maxTokens {
		return text
	}

	// Reserve the marker's tokens; if even the bare marker cannot fit, return
	// nothing (the caller drops the piece) rather than exceed the bound.
	markerTokens := s.countTokens(truncationMarker)
	if markerTokens >= maxTokens {
		return ""
	}
	contentBudget := maxTokens - markerTokens

	words := strings.Fields(text)
	// countTokens is len(words)*4/3, so contentBudget tokens ≈ contentBudget*3/4
	// words. Start there and shrink until the fully assembled result verifies
	// ≤ maxTokens, because integer truncation in countTokens can round up.
	keep := contentBudget * 3 / 4
	if keep < 1 {
		keep = 1
	}
	if keep > len(words) {
		keep = len(words)
	}
	for keep > 0 {
		result := strings.Join(words[:keep], " ") + truncationMarker
		if s.countTokens(result) <= maxTokens {
			return result
		}
		keep--
	}
	return truncationMarker
}

// summarizableMessageText renders a single history message for the summary
// prompt. Tool results are included but are the first candidates for trimming
// because they are the usual source of bulk.
func (s *Session) summarizableMessageText(msg schemas.ChatMessage) string {
	switch msg.Role {
	case schemas.ChatMessageRoleUser:
		if msg.Content != nil && msg.Content.ContentStr != nil {
			return "**User:**\n" + *msg.Content.ContentStr + "\n\n"
		}
	case schemas.ChatMessageRoleAssistant:
		if msg.Content != nil && msg.Content.ContentStr != nil {
			return "**Assistant:**\n" + *msg.Content.ContentStr + "\n\n"
		}
	case schemas.ChatMessageRoleTool:
		if msg.Content != nil && msg.Content.ContentStr != nil {
			return "**Tool result:**\n" + *msg.Content.ContentStr + "\n\n"
		}
	}
	return ""
}

// buildCompactContent assembles the conversation content to summarize within
// contentBudget tokens. It keeps the most recent messages and drops or
// truncates older/large ones until the content fits. The returned string is
// guaranteed to be ≤ contentBudget in estimated tokens.
func (s *Session) buildCompactContent(contentBudget int) string {
	var b strings.Builder

	// appendWithin adds text only while the cumulative string fits the
	// budget. countTokens is not additive across joins (integer *4/3), so the
	// check runs against the real accumulated string: after truncating on a
	// word boundary, content words are dropped from the end until it verifies
	// (the trailing truncation marker is preserved throughout).
	appendWithin := func(text string) {
		if text == "" {
			return
		}
		base := b.String()
		if s.countTokens(base+text) <= contentBudget {
			b.WriteString(text)
			return
		}
		// Reserve one token for the non-additivity across the join boundary.
		allowed := contentBudget - s.countTokens(base) - 1
		if allowed <= 0 {
			return
		}
		text = s.truncateToTokens(text, allowed)

		marker := ""
		if strings.HasSuffix(text, truncationMarker) {
			marker = truncationMarker
			text = strings.TrimSuffix(text, truncationMarker)
		}
		for {
			if s.countTokens(base+text+marker) <= contentBudget {
				b.WriteString(text + marker)
				return
			}
			words := strings.Fields(text)
			if len(words) == 0 {
				return
			}
			text = strings.Join(words[:len(words)-1], " ")
		}
	}

	// File changes are valuable but bulky, so they share the budget. Every
	// section is routed through appendWithin so even a tiny budget cannot be
	// overrun by a header.
	appendWithin("## File Changes and Diffs\n\n")
	fileChanges := s.extractFileChanges()
	if len(fileChanges) > 0 {
		for path, changes := range fileChanges {
			appendWithin(fmt.Sprintf("### %s\n\n", path))
			for _, change := range changes {
				appendWithin(change + "\n\n")
			}
		}
	} else {
		appendWithin("No file changes recorded.\n\n")
	}

	appendWithin("## Conversation History\n\n")

	// Keep the most recent messages: walk backwards collecting rendered
	// pieces until nothing more fits, then emit them oldest-first.
	remaining := contentBudget - s.countTokens(b.String())
	pieces := make([]string, 0, len(s.messages))
	for i := len(s.messages) - 1; i >= 1 && remaining > 0; i-- {
		text := s.summarizableMessageText(s.messages[i])
		if text == "" {
			continue
		}
		tokens := s.countTokens(text)
		if tokens > remaining {
			text = s.truncateToTokens(text, remaining)
			tokens = s.countTokens(text)
		}
		if text == "" {
			continue
		}
		pieces = append(pieces, text)
		remaining -= tokens
	}
	for i := len(pieces) - 1; i >= 0; i-- {
		appendWithin(pieces[i])
	}

	return b.String()
}

// CompactHistory summarizes the conversation history to reduce context usage.
// The assembled summary request is bounded against the known context window
// (minus the system prompt and output reserve); when the conversation is too
// large to summarize whole, older/large messages and tool results are trimmed
// so the request itself fits the window that triggered the overflow. When the
// conversation already fits, the content is summarized in full (:compact).
func (s *Session) CompactHistory(ctx context.Context, compactPrompt string) (string, error) {
	if len(s.messages) <= 2 {
		return "", fmt.Errorf("not enough conversation history to compact")
	}

	// Reserve room for the compact instructions themselves before sizing the
	// conversation content.
	contentBudget := s.compactBudget() - s.countTokens(compactPrompt) - compactSectionOverhead
	if contentBudget < minCompactContentTokens {
		contentBudget = minCompactContentTokens
	}

	fullPrompt := fmt.Sprintf("%s\n\n---\n\n%s", compactPrompt, s.buildCompactContent(contentBudget))

	originalMessages := s.messages
	systemMessage := s.messages[0]

	s.messages = []schemas.ChatMessage{
		systemMessage,
		{
			Role:    schemas.ChatMessageRoleUser,
			Content: textContent(fullPrompt),
		},
	}

	choice, err := s.generateLLMResponse(ctx, false)
	if err != nil {
		s.messages = originalMessages
		s.updateTokenCounts()
		return "", fmt.Errorf("failed to generate summary: %w", err)
	}

	summary := choice.Content
	if choice.ReasoningContent != "" {
		summary = choice.ReasoningContent + "\n\n" + choice.Content
	}

	s.messages = []schemas.ChatMessage{
		systemMessage,
		{
			Role:    schemas.ChatMessageRoleUser,
			Content: textContent("Previous conversation summary:\n\n" + summary),
		},
		{
			Role:    schemas.ChatMessageRoleAssistant,
			Content: textContent("I understand. I have the context from the previous conversation and am ready to continue."),
		},
	}

	s.lastToolCallKey = ""
	s.toolCallRepetitionCount = 0
	s.toolCallLoopHits = 0
	s.updateTokenCounts()

	return summary, nil
}

// pendingUserTurn returns the content of the most recent user message, or ""
// when the history has none. At overflow time the final message may be a
// tool result (a large read_file/shell output blowing past the window inside
// a tool loop), so recovery must look back past trailing assistant/tool turns
// to recover the outstanding request being retried.
func (s *Session) pendingUserTurn() string {
	for i := len(s.messages) - 1; i >= 0; i-- {
		msg := s.messages[i]
		if msg.Role != schemas.ChatMessageRoleUser {
			continue
		}
		if msg.Content != nil && msg.Content.ContentStr != nil {
			return *msg.Content.ContentStr
		}
		return ""
	}
	return ""
}

// extractFileChanges extracts all file changes from tool call responses
func (s *Session) extractFileChanges() map[string][]string {
	changes := make(map[string][]string)

	for _, msg := range s.messages {
		if msg.Role != schemas.ChatMessageRoleTool {
			continue
		}

		if msg.Content != nil && msg.Content.ContentStr != nil {
			content := *msg.Content.ContentStr
			if strings.Contains(content, "Successfully") || strings.Contains(content, "wrote") {
				lines := strings.Split(content, "\n")
				for _, line := range lines {
					if strings.Contains(line, "Successfully") || strings.Contains(line, "wrote") {
						changes["file-changes"] = append(changes["file-changes"], content)
						break
					}
				}
			}
		}
	}

	return changes
}

// --- Session Duration ---

// GetSessionDuration returns the duration since the session started
func (s *Session) GetSessionDuration() time.Duration {
	return time.Since(s.startTime)
}

// --- Export Support ---

// GetID returns the session ID (for ExportableSession interface)
func (s *Session) GetID() string {
	return s.ID
}

// GetAssistantLabel satisfies ExportableSession. A *Session has no owning
// minister (ministerID is set only for ling sessions) and is never the export
// source — commands route exclusively through Court.GetSessionExport — so it
// returns the empty label and the exporter falls back to "Assistant".
func (s *Session) GetAssistantLabel() string {
	return ""
}

// GetMessages returns the session messages (for ExportableSession interface)
func (s *Session) GetMessages() []schemas.ChatMessage {
	return s.messages
}

// FormatMetadata returns formatted metadata for export (for ExportableSession interface)
// Note: exportType is a string here to avoid circular import with main package
func (s *Session) FormatMetadata(exportType, exportedAt string) string {
	var b strings.Builder
	exported := exportedAt

	b.WriteString(fmt.Sprintf("**Export Type:** %s\n", exportType))
	b.WriteString(fmt.Sprintf("**Session ID:** %s | **Working Directory:** %s\n", s.ID, s.WorkingDir))
	b.WriteString(fmt.Sprintf("**Provider:** %s | **Model:** %s\n", s.Provider, s.Model))
	b.WriteString(fmt.Sprintf("**Created:** %s | **Last Updated:** %s | **Exported:** %s\n",
		s.CreatedAt.Format("2006-01-02 15:04:05"),
		s.LastUpdated.Format("2006-01-02 15:04:05"),
		exported))
	if s.ProjectSlug != "" {
		b.WriteString(fmt.Sprintf("**Project:** %s\n", s.ProjectSlug))
	}

	return b.String()
}

// --- Streaming Support ---

// resetStreamBuffer safely resets the accumulated content buffer
func (s *Session) resetStreamBuffer() {
	s.accumulatedContent.Reset()
}

// getStreamBuffer returns the current accumulated content
func (s *Session) getStreamBuffer() string {
	return s.accumulatedContent.String()
}

// --- Message Preparation ---

// sanitizeMessages removes any trailing assistant messages with tool calls
// that don't have corresponding tool responses, and any trailing tool
// responses without a preceding assistant tool-call message. This prevents
// API errors when the agent is interrupted mid-execution.
func (s *Session) sanitizeMessages() {
	if s.config != nil && s.config.DisableContextSanitization {
		return
	}

	for len(s.messages) > 0 {
		lastIdx := len(s.messages) - 1
		lastMsg := s.messages[lastIdx]

		// Remove trailing assistant messages that carry tool calls
		if lastMsg.Role == schemas.ChatMessageRoleAssistant && lastMsg.ChatAssistantMessage != nil && len(lastMsg.ChatAssistantMessage.ToolCalls) > 0 {
			slog.Debug("removing unmatched tool call from context")
			s.messages = s.messages[:lastIdx]
			continue
		}

		// Remove trailing tool responses that are orphaned
		if lastMsg.Role == schemas.ChatMessageRoleTool {
			if lastIdx == 0 {
				slog.Debug("removing tool result without prior messages")
				s.messages = s.messages[:lastIdx]
				continue
			}

			// Look backwards past other tool messages to find the AI message with tool calls
			var aiMsg *schemas.ChatMessage
			for i := lastIdx - 1; i >= 0; i-- {
				if s.messages[i].Role == schemas.ChatMessageRoleAssistant {
					aiMsg = &s.messages[i]
					break
				}
				if s.messages[i].Role != schemas.ChatMessageRoleTool {
					break
				}
			}

			if aiMsg == nil || aiMsg.ChatAssistantMessage == nil || len(aiMsg.ChatAssistantMessage.ToolCalls) == 0 {
				slog.Debug("removing tool result without prior AI tool call")
				s.messages = s.messages[:lastIdx]
				continue
			}

			// Build set of tool call IDs from the AI message
			toolCallIDs := make(map[string]struct{})
			for _, tc := range aiMsg.ChatAssistantMessage.ToolCalls {
				if tc.ID != nil && *tc.ID != "" {
					toolCallIDs[*tc.ID] = struct{}{}
				}
			}

			// Check that the tool response references one of those IDs
			valid := len(toolCallIDs) > 0
			if lastMsg.ChatToolMessage != nil && lastMsg.ChatToolMessage.ToolCallID != nil {
				if _, exists := toolCallIDs[*lastMsg.ChatToolMessage.ToolCallID]; !exists || *lastMsg.ChatToolMessage.ToolCallID == "" {
					valid = false
				}
			}

			if !valid {
				slog.Debug("removing dangling tool result from context")
				s.messages = s.messages[:lastIdx]
				continue
			}
		}

		return
	}
}

// prepareUserMessage builds the prompt with context and adds it to the message history
func (s *Session) prepareUserMessage(prompt string, contextFiles map[string]string) {
	// Before adding a new user message, remove any unmatched tool calls
	s.sanitizeMessages()

	// Reset loop detection for new user prompt
	s.toolCallRepetitionCount = 0
	s.lastToolCallKey = ""
	s.toolCallLoopHits = 0

	fullPrompt := buildPromptWithContext(prompt, contextFiles)
	if s.scratchpad != "" {
		fullPrompt = s.scratchpad + "\n\n" + fullPrompt
		s.scratchpad = ""
	}
	s.messages = append(s.messages, schemas.ChatMessage{
		Role:    schemas.ChatMessageRoleUser,
		Content: textContent(fullPrompt),
	})
	s.persist()
}

// SetScratchpad sets the transient scratchpad buffer. Its content is injected
// once into the next user message and then cleared automatically.
func (s *Session) SetScratchpad(content string) {
	s.scratchpad = content
}

// GetScratchpad returns the transient scratchpad buffer ("" if unset).
func (s *Session) GetScratchpad() string {
	return s.scratchpad
}

// buildPromptWithContext builds a prompt that includes all file content
func buildPromptWithContext(userPrompt string, contextFiles map[string]string) string {
	if len(contextFiles) == 0 {
		return userPrompt
	}

	var fileContents []string
	for path, content := range contextFiles {
		fileContents = append(fileContents, fmt.Sprintf("--- Context from: %s ---\n%s\n--- End of Context from: %s ---", path, content, path))
	}

	return strings.Join(fileContents, "\n\n") + "\n" + userPrompt
}

// --- LLM Response Generation ---

// sessionRetryDefaults are the fallbacks when the config leaves them unset.
const (
	defaultMaxRetries          = 3
	defaultMaxRetryBackoffSecs = 60
	firstRetryBackoff          = time.Second
)

// retryBudget returns the session retry budget and backoff cap from config.
func (s *Session) retryBudget() (maxRetries int, backoffCap time.Duration) {
	maxRetries = defaultMaxRetries
	capSecs := defaultMaxRetryBackoffSecs
	if s.config != nil {
		if s.config.MaxRetries > 0 {
			maxRetries = s.config.MaxRetries
		}
		if s.config.MaxRetryBackoffSeconds > 0 {
			capSecs = s.config.MaxRetryBackoffSeconds
		}
	}
	backoffCap = time.Duration(capSecs) * time.Second
	if s.retryBackoffCap > 0 {
		backoffCap = s.retryBackoffCap
	}
	return maxRetries, backoffCap
}

// firstBackoff returns the pause before the first retry. Zero means the
// production default; tests shorten it so a retry-bound assertion does not
// sleep out the real schedule.
func (s *Session) firstBackoff() time.Duration {
	if s.retryFirstBackoff > 0 {
		return s.retryFirstBackoff
	}
	return firstRetryBackoff
}

// generateLLMResponse calls the LLM and returns the response. When stream is
// true it takes the streaming path, emitting content and reasoning chunks via
// s.notify as deltas arrive.
//
// Transient provider failures (5xx, 408/429, mid-stream network drops) are
// retried with exponential backoff (1s doubling, capped at
// llm.max_retry_backoff_seconds) for up to llm.max_retries attempts, warning
// via StreamRetryWarnMsg instead of failing the session. When retries are
// exhausted the error surfaces unchanged.
//
// On a provider context-overflow rejection it recovers once: it learns the
// real window from the error, runs a bounded compaction that fits within that
// window, and re-sends the current request. If recovery cannot fit, it
// returns an actionable contextOverflowError instead of a raw provider error
// so the caller can keep the session alive.
func (s *Session) generateLLMResponse(ctx context.Context, stream bool) (*responseChoice, error) {
	maxRetries, backoffCap := s.retryBudget()
	backoff := s.firstBackoff()
	var choice *responseChoice
	var err error
	for attempt := 0; ; attempt++ {
		choice, err = s.doGenerateLLMResponse(ctx, stream)
		if err == nil {
			return choice, nil
		}
		// Context overflow keeps its dedicated recovery path; the transient
		// retry loop must never swallow it.
		if isContextOverflowError(err) {
			break
		}
		if !isTransientProviderError(err) || attempt >= maxRetries {
			return nil, err
		}
		if s.notify != nil {
			s.notify(StreamRetryWarnMsg{
				ChannelID: s.channelID,
				Attempt:   attempt + 1,
				Max:       maxRetries,
				Backoff:   backoff,
				Err:       err,
				LingID:    s.lingID,
			})
		}
		// Honor ctx cancellation during the backoff: a cancelled session
		// must not spend its budget sleeping.
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		// A partial streamed response must not be duplicated on the retry.
		if stream {
			s.resetStreamBuffer()
		}
		backoff *= 2
		if backoff > backoffCap {
			backoff = backoffCap
		}
	}
	return s.recoverContextOverflow(ctx, stream, err)
}

// recoverContextOverflow is the single-retry context-overflow recovery: learn
// the true window from the error, compact history to fit, and re-send the
// current request. Called by generateLLMResponse with the overflow error in
// hand.
func (s *Session) recoverContextOverflow(ctx context.Context, stream bool, err error) (*responseChoice, error) {
	// The provider just told us the true window; trust it over any registry
	// estimate before doing anything else.
	if size := parseContextOverflowLimit(err); size > 0 {
		s.learnContextSizeFromError(size)
	}
	window := s.getModelContextSize()

	// A single recovery per call. The guard is also set while CompactHistory
	// issues its own summary request, so that request cannot recurse.
	if s.contextRecoveryDone {
		return nil, s.classifyOverflow(window, err)
	}
	s.contextRecoveryDone = true
	defer func() { s.contextRecoveryDone = false }()

	// Remember the outstanding user turn before compaction: CompactHistory
	// rebuilds history ending in an assistant ack, so the request being
	// retried would otherwise be dropped from the payload entirely. This must
	// look past trailing assistant/tool turns: the edict's motivating case is
	// a large tool result overflowing the window mid-tool-loop, where the last
	// message is a tool result, not the user turn.
	pending := s.pendingUserTurn()

	if _, cerr := s.CompactHistory(ctx, autoRecoveryCompactPrompt); cerr != nil {
		slog.Warn("context overflow recovery could not compact", "error", cerr)
		return nil, s.classifyOverflow(window, err)
	}

	// Re-append the outstanding request so the retried payload ends on the
	// user's turn rather than the compaction ack. Bound it to the room left
	// after the summary so a large prompt cannot immediately re-overflow.
	if pending != "" {
		room := s.compactBudget() - s.countMessagesTokens()
		if room < 1 {
			room = 1
		}
		s.messages = append(s.messages, schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleUser,
			Content: textContent(s.truncateToTokens(pending, room)),
		})
		s.updateTokenCounts()
	}

	// Re-send the current request now that history fits. Discard any partial
	// streamed content from the overflowed attempt so the retry's output is
	// what the caller sees.
	if stream {
		s.resetStreamBuffer()
	}
	retryChoice, retryErr := s.doGenerateLLMResponse(ctx, stream)
	if retryErr != nil && isContextOverflowError(retryErr) {
		if size := parseContextOverflowLimit(retryErr); size > 0 {
			s.learnContextSizeFromError(size)
		}
		return nil, s.classifyOverflow(s.getModelContextSize(), retryErr)
	}
	return retryChoice, retryErr
}

// classifyOverflow wraps a raw provider overflow error as a non-halting,
// actionable contextOverflowError carrying the known window (0 when unknown).
func (s *Session) classifyOverflow(window int, cause error) error {
	return &contextOverflowError{Window: window, Cause: cause}
}

// doGenerateLLMResponse performs a single provider request without overflow
// recovery.
func (s *Session) doGenerateLLMResponse(ctx context.Context, stream bool) (choice *responseChoice, err error) {
	requestStart := time.Now()
	defer func() {
		// Every attempt spends real wall time on the provider, successful or
		// not — the session's model-time total sums them all.
		s.addModelTime(time.Since(requestStart))
	}()
	// Remove any unmatched tool calls from context before sending to API
	s.sanitizeMessages()

	if s.model == nil {
		return nil, fmt.Errorf("LLM model not configured")
	}

	autoStr := "auto"
	// MaxCompletionTokens is deliberately left nil so bifrost supplies the
	// provider's model-aware default (GetMaxOutputTokensOrDefault). Sending a
	// value we resolved ourselves invented a ceiling above real model limits
	// and triggered over-cap 400s. Omitting it on a self-hosted
	// OpenAI-compatible proxy with no model metadata means the proxy's own
	// default applies — often 4096 or lower, smaller than we may want for
	// agentic output. That is the accepted cost of eliminating the over-cap
	// rejection class. A pointer to 0 is not the same thing: it serializes an
	// explicit zero, which openai clamps to 16 tokens and anthropic treats as
	// an invalid mandatory max_tokens.
	params := &schemas.ChatParameters{}
	if defs := s.toolDefsSnapshot(); len(defs) > 0 {
		params.Tools = defs
		params.ToolChoice = &schemas.ChatToolChoice{ChatToolChoiceStr: &autoStr}
	}
	if s.ReasoningEffort != "" {
		effort := s.ReasoningEffort
		params.Reasoning = &schemas.ChatReasoning{Effort: &effort}
	}

	req := &schemas.BifrostChatRequest{
		Provider: schemas.ModelProvider(s.Provider),
		Model:    s.Model,
		Input:    s.messages,
		Params:   params,
	}

	if stream {
		// Streaming path. The watchdog bounds the whole stream: a wedged
		// provider (queue send that never completes, chunk that never
		// arrives) surfaces as a context error instead of a hang (e1075).
		watchdogCtx, cancelWatchdog := s.watchdogCtx(ctx)
		defer cancelWatchdog()
		bifrostCtx := schemas.NewBifrostContext(watchdogCtx, schemas.NoDeadline)
		ch, bifrostErr := s.model.ChatCompletionStreamRequest(bifrostCtx, req)
		if bifrostErr != nil {
			return nil, s.wrapBifrostError(bifrostErr)
		}

		var content strings.Builder
		var reasoning strings.Builder
		var toolCalls []schemas.ChatAssistantMessageToolCall
		var finishReason string
		var promptTokens, completionTokens int
		var promptDetails *schemas.ChatPromptTokensDetails
		var completionDetails *schemas.ChatCompletionTokensDetails
		var reportedCost *schemas.BifrostCost
		toolCallMap := make(map[int]*schemas.ChatAssistantMessageToolCall)

	streamLoop:
		for {
			var chunk *schemas.BifrostStreamChunk
			var ok bool
			select {
			case <-ctx.Done():
				// Free the minister loop even if Bifrost never closes ch
				// (e.g., provider HTTP hang that doesn't honor context).
				return nil, ctx.Err()
			case chunk, ok = <-ch:
				if !ok {
					break streamLoop
				}
			}
			if chunk.BifrostError != nil {
				return nil, s.wrapBifrostError(chunk.BifrostError)
			}
			if chunk.BifrostChatResponse == nil || len(chunk.BifrostChatResponse.Choices) == 0 {
				// Check for usage on chunks without choices (some providers send usage separately)
				if chunk.BifrostChatResponse != nil && chunk.BifrostChatResponse.Usage != nil {
					promptTokens = chunk.BifrostChatResponse.Usage.PromptTokens
					completionTokens = chunk.BifrostChatResponse.Usage.CompletionTokens
					promptDetails = chunk.BifrostChatResponse.Usage.PromptTokensDetails
					completionDetails = chunk.BifrostChatResponse.Usage.CompletionTokensDetails
					reportedCost = chunk.BifrostChatResponse.Usage.Cost
				}
				continue
			}
			// Capture usage from any chunk that has it
			if chunk.BifrostChatResponse.Usage != nil {
				promptTokens = chunk.BifrostChatResponse.Usage.PromptTokens
				completionTokens = chunk.BifrostChatResponse.Usage.CompletionTokens
				promptDetails = chunk.BifrostChatResponse.Usage.PromptTokensDetails
				completionDetails = chunk.BifrostChatResponse.Usage.CompletionTokensDetails
				reportedCost = chunk.BifrostChatResponse.Usage.Cost
			}
			choice := chunk.BifrostChatResponse.Choices[0]
			if choice.FinishReason != nil {
				finishReason = *choice.FinishReason
			}
			if choice.ChatStreamResponseChoice == nil || choice.ChatStreamResponseChoice.Delta == nil {
				continue
			}
			delta := choice.ChatStreamResponseChoice.Delta

			// Emit reasoning and content as separate fields in a single
			// StreamChunkMsg per delta for consistent ordering in the TUI.
			var chunkReasoning, chunkContent string
			if delta.Reasoning != nil && *delta.Reasoning != "" {
				reasoning.WriteString(*delta.Reasoning)
				chunkReasoning = *delta.Reasoning
			}
			if delta.Content != nil && *delta.Content != "" {
				content.WriteString(*delta.Content)
				s.accumulatedContent.WriteString(*delta.Content)
				chunkContent = *delta.Content
			}
			if (chunkReasoning != "" || chunkContent != "") && s.notify != nil {
				s.notify(StreamChunkMsg{
					ChannelID:          s.channelID,
					Reasoning:          chunkReasoning,
					Text:               chunkContent,
					PercentContextUsed: s.GetContextUsagePercent(),
					LingID:             s.lingID,
					MinisterID:         s.ministerID,
				})
			}

			// Accumulate tool calls from deltas
			for _, tc := range delta.ToolCalls {
				idx := int(tc.Index)
				existing, ok := toolCallMap[idx]
				if !ok {
					newTC := schemas.ChatAssistantMessageToolCall{
						Index: tc.Index,
						ID:    tc.ID,
						Type:  tc.Type,
						Function: schemas.ChatAssistantMessageToolCallFunction{
							Name:      tc.Function.Name,
							Arguments: tc.Function.Arguments,
						},
					}
					toolCallMap[idx] = &newTC
				} else {
					if tc.ID != nil {
						existing.ID = tc.ID
					}
					if tc.Type != nil {
						existing.Type = tc.Type
					}
					if tc.Function.Name != nil {
						existing.Function.Name = tc.Function.Name
					}
					existing.Function.Arguments += tc.Function.Arguments
				}
			}
		}

		// Collect tool calls in order
		for i := 0; i < len(toolCallMap); i++ {
			if tc, ok := toolCallMap[i]; ok {
				toolCalls = append(toolCalls, *tc)
			}
		}

		return &responseChoice{
			Content:          content.String(),
			ReasoningContent: reasoning.String(),
			StopReason:       finishReason,
			ToolCalls:        toolCalls,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			CacheRead:        cacheReadTokens(promptDetails),
			CacheWrite:       cacheWriteTokens(promptDetails),
			Reasoning:        reasoningTokens(completionDetails),
			InputCost:        usageCost(reportedCost, func(c *schemas.BifrostCost) float64 { return c.InputCost }),
			OutputCost:       usageCost(reportedCost, func(c *schemas.BifrostCost) float64 { return c.OutputCost }),
			TotalCost:        usageCost(reportedCost, func(c *schemas.BifrostCost) float64 { return c.TotalCost }),
		}, nil
	}

	// Non-streaming path, under the same watchdog.
	watchdogCtx, cancelWatchdog := s.watchdogCtx(ctx)
	defer cancelWatchdog()
	bifrostCtx := schemas.NewBifrostContext(watchdogCtx, schemas.NoDeadline)
	resp, bifrostErr := s.model.ChatCompletionRequest(bifrostCtx, req)
	if bifrostErr != nil {
		return nil, s.wrapBifrostError(bifrostErr)
	}
	if len(resp.Choices) == 0 {
		return nil, fmt.Errorf("empty response choices")
	}

	respChoice := resp.Choices[0]
	result := &responseChoice{}
	if respChoice.FinishReason != nil {
		result.StopReason = *respChoice.FinishReason
	}
	if respChoice.ChatNonStreamResponseChoice != nil && respChoice.ChatNonStreamResponseChoice.Message != nil {
		msg := respChoice.ChatNonStreamResponseChoice.Message
		if msg.Content != nil && msg.Content.ContentStr != nil {
			result.Content = *msg.Content.ContentStr
		}
		if msg.ChatAssistantMessage != nil {
			result.ToolCalls = msg.ChatAssistantMessage.ToolCalls
			if msg.ChatAssistantMessage.Reasoning != nil {
				result.ReasoningContent = *msg.ChatAssistantMessage.Reasoning
			}
		}
	}
	if resp.Usage != nil {
		result.PromptTokens = resp.Usage.PromptTokens
		result.CompletionTokens = resp.Usage.CompletionTokens
		result.CacheRead = cacheReadTokens(resp.Usage.PromptTokensDetails)
		result.CacheWrite = cacheWriteTokens(resp.Usage.PromptTokensDetails)
		result.Reasoning = reasoningTokens(resp.Usage.CompletionTokensDetails)
		result.InputCost = usageCost(resp.Usage.Cost, func(c *schemas.BifrostCost) float64 { return c.InputCost })
		result.OutputCost = usageCost(resp.Usage.Cost, func(c *schemas.BifrostCost) float64 { return c.OutputCost })
		result.TotalCost = usageCost(resp.Usage.Cost, func(c *schemas.BifrostCost) float64 { return c.TotalCost })
	}
	return result, nil
}

// --- ATIF usage helpers ---

// usageCost returns the cost component identified by sel, or 0 when the
// provider did not report a cost breakdown.
func usageCost(c *schemas.BifrostCost, sel func(*schemas.BifrostCost) float64) float64 {
	if c == nil {
		return 0
	}
	return sel(c)
}

// cacheReadTokens extracts prompt cache-read tokens from prompt details.
func cacheReadTokens(d *schemas.ChatPromptTokensDetails) int {
	if d == nil {
		return 0
	}
	return d.CachedReadTokens
}

// cacheWriteTokens extracts prompt cache-write tokens from prompt details.
func cacheWriteTokens(d *schemas.ChatPromptTokensDetails) int {
	if d == nil {
		return 0
	}
	return d.CachedWriteTokens
}

// reasoningTokens extracts output reasoning tokens from completion details.
func reasoningTokens(d *schemas.ChatCompletionTokensDetails) int {
	if d == nil {
		return 0
	}
	return d.ReasoningTokens
}

// appendMessage adds LLM response content and tool calls to the message history
func (s *Session) appendMessage(choice *responseChoice) {
	if choice == nil {
		return
	}

	msg := schemas.ChatMessage{
		Role: schemas.ChatMessageRoleAssistant,
	}

	if strings.TrimSpace(choice.Content) != "" {
		msg.Content = textContent(choice.Content)
	}

	if len(choice.ToolCalls) > 0 {
		msg.ChatAssistantMessage = &schemas.ChatAssistantMessage{
			ToolCalls: choice.ToolCalls,
		}
	}

	if msg.Content != nil || msg.ChatAssistantMessage != nil {
		s.messages = append(s.messages, msg)
		s.persist()
	}

	// Update token counts from provider-reported usage
	if choice.PromptTokens > 0 {
		s.lastPromptTokens = choice.PromptTokens
	}

	// Accumulate provider-reported usage across every response in the
	// session (streamed usage included — it lands here the same way, on the
	// choice). Retries within generateLLMResponse that error out never
	// produce a choice, so nothing is double-counted.
	s.recordUsage(choice)
}

// recordUsage adds one response's provider-reported input/output tokens to
// the session's cumulative totals.
func (s *Session) recordUsage(choice *responseChoice) {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	s.totalInputTokens += choice.PromptTokens
	s.totalOutputTokens += choice.CompletionTokens
}

// addModelTime adds one request's wall time to the session's model-time total.
func (s *Session) addModelTime(d time.Duration) {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	s.totalModelTime += d
}

// TotalModelTime returns the sum of LLM request wall time for the session.
func (s *Session) TotalModelTime() time.Duration {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	return s.totalModelTime
}

// TotalInputTokens returns the sum of provider-reported input tokens across
// all responses in the session.
func (s *Session) TotalInputTokens() int {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	return s.totalInputTokens
}

// TotalOutputTokens returns the sum of provider-reported output tokens across
// all responses in the session.
func (s *Session) TotalOutputTokens() int {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	return s.totalOutputTokens
}

// --- Tool Call Loop Detection ---

// getToolCallKey generates a unique key for a tool call based on name and arguments
func (s *Session) getToolCallKey(name, argsJSON string) string {
	keyString := fmt.Sprintf("%s:%s", name, argsJSON)
	hash := sha256.Sum256([]byte(keyString))
	return hex.EncodeToString(hash[:])
}

// checkToolCallLoop detects if the same tool call is being repeated
func (s *Session) checkToolCallLoop(name, argsJSON string) bool {
	const toolCallLoopThreshold = 3

	key := s.getToolCallKey(name, argsJSON)
	if s.lastToolCallKey == key {
		s.toolCallRepetitionCount++
	} else {
		s.lastToolCallKey = key
		s.toolCallRepetitionCount = 1
	}

	if s.toolCallRepetitionCount >= toolCallLoopThreshold {
		slog.Warn("tool call loop detected", "tool", name, "count", s.toolCallRepetitionCount)
		s.toolCallRepetitionCount = 0
		s.lastToolCallKey = ""
		s.toolCallLoopHits++
		return true
	}

	return false
}

// --- Tool Execution ---

// toolCallIDCounter is used to generate unique tool call IDs when provider doesn't supply one
var toolCallIDCounter int64

// ensureToolCallID returns the tool call ID if valid, or generates a synthetic one.
func ensureToolCallID(tc *schemas.ChatAssistantMessageToolCall, index int) string {
	if tc.ID != nil && *tc.ID != "" {
		return *tc.ID
	}
	toolCallIDCounter++
	syntheticID := fmt.Sprintf("synthetic_%d_%d", time.Now().UnixNano(), toolCallIDCounter)
	tc.ID = &syntheticID
	name := ""
	if tc.Function.Name != nil {
		name = *tc.Function.Name
	}
	slog.Debug("generated synthetic tool call ID", "tool", name, "synthetic_id", syntheticID)
	slog.Warn("provider returned empty tool_call_id, using synthetic ID",
		"index", index,
		"tool", name,
		"synthetic_id", syntheticID)
	return syntheticID
}

// hasToolCallResponse checks if toolMessages already contains a response for the given tool call ID
func hasToolCallResponse(toolMessages []schemas.ChatMessage, toolCallID string) bool {
	for _, msg := range toolMessages {
		if msg.Role != schemas.ChatMessageRoleTool {
			continue
		}
		if msg.ChatToolMessage != nil && msg.ChatToolMessage.ToolCallID != nil && *msg.ChatToolMessage.ToolCallID == toolCallID {
			return true
		}
	}
	return false
}

// executeToolCall executes a single tool call and returns the response content
func (s *Session) executeToolCall(ctx context.Context, tool Tool, toolCallID, toolName, argsJSON string) schemas.ChatMessage {
	ctx = context.WithValue(ctx, tools.SessionIDKey{}, s.ID)
	ctx = context.WithValue(ctx, tools.ChannelIDKey{}, s.channelID)
	repoInfo, runner := s.binding()
	if repoInfo.ProjectRoot != "" {
		ctx = context.WithValue(ctx, tools.RepoInfoKey{}, repoInfo)
	}
	if runner != nil {
		ctx = context.WithValue(ctx, tools.RunnerKey{}, runner)
	}
	if perm, ok := s.Permissions(); ok {
		ctx = context.WithValue(ctx, tools.PermissionsKey{}, perm)
	}
	var out string
	var callErr error

	if s.scheduler != nil {
		ch := s.scheduler.Schedule(ctx, tool, argsJSON)
		res := <-ch
		out, callErr = res.Output, res.Error
	} else {
		out, callErr = tool.Call(ctx, argsJSON)
	}

	if callErr != nil {
		return schemas.ChatMessage{
			Role:            schemas.ChatMessageRoleTool,
			Content:         textContent(utils.SanitizeUTF8(fmt.Sprintf("Error: %v", callErr))),
			ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: strPtr(toolCallID)},
		}
	}

	// Apply centralized output sizing as safety net
	maxOutput := runners.DefaultMaxOutputSize
	if s.config != nil && s.config.MaxToolOutput > 0 {
		maxOutput = s.config.MaxToolOutput
	}
	out = finalizeToolOutput(out, maxOutput)

	return schemas.ChatMessage{
		Role:            schemas.ChatMessageRoleTool,
		Content:         textContent(out),
		ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: strPtr(toolCallID)},
	}
}

// finalizeToolOutput is the single boundary where raw tool bytes become a
// message sent to the provider. Sanitizing must come before the length
// decision: replacement runs may be wider than the invalid bytes they replace,
// so a later size cap has to see the sanitized string.
func finalizeToolOutput(out string, maxOutput int) string {
	return TruncateOutput(utils.SanitizeUTF8(out), maxOutput)
}

// processToolCalls handles executing tool calls and building response messages.
// Valid tool calls are dispatched concurrently using a fan-out/collect pattern,
// preserving the original message order in the result.
func (s *Session) processToolCalls(ctx context.Context, toolCalls []schemas.ChatAssistantMessageToolCall) ([]schemas.ChatMessage, bool) {
	// results[i] holds the response for toolCalls[i], or nil if skipped.
	results := make([]*schemas.ChatMessage, len(toolCalls))

	// Phase 1: Pre-validation — filter, check for loops, unknown tools, and
	// context cancellation. This must be sequential because loop detection
	// depends on stateful counters.
	type pendingCall struct {
		index int
		id    string
		tool  Tool
		args  string
	}
	var pending []pendingCall

	for i := range toolCalls {
		tc := &toolCalls[i]
		if tc.Function.Name == nil {
			continue
		}

		name := *tc.Function.Name
		if name == "" {
			slog.Debug("skipping tool call with empty name", "index", i)
			continue
		}

		ensureToolCallID(tc, i)
		argsJSON := tc.Function.Arguments

		// Malformed arguments poison history: providers reject a tool_call
		// whose function.arguments is not valid JSON on every later request,
		// wedging the session. Normalize in place — toolCalls shares backing
		// storage with the assistant message appended by appendMessage — and
		// remember the original for the error result.
		argsInvalid := !json.Valid([]byte(argsJSON))
		originalArgs := argsJSON
		if argsInvalid {
			tc.Function.Arguments = "{}"
			argsJSON = "{}"
		}

		// Check for context cancellation
		select {
		case <-ctx.Done():
			slog.Debug("context cancelled during tool execution", "completed", i, "total", len(toolCalls))

			for j := i; j < len(toolCalls); j++ {
				remainingTC := &toolCalls[j]
				if remainingTC.Function.Name == nil {
					continue
				}
				remainingID := ""
				if remainingTC.ID != nil {
					remainingID = *remainingTC.ID
				}
				if results[j] == nil {
					msg := schemas.ChatMessage{
						Role:            schemas.ChatMessageRoleTool,
						Content:         textContent("error: session aborted by user"),
						ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: strPtr(remainingID)},
					}
					results[j] = &msg
				}
			}

			return collectMessages(results), true
		default:
		}

		// Check for tool call loops
		if s.checkToolCallLoop(name, argsJSON) {
			msg := schemas.ChatMessage{
				Role:            schemas.ChatMessageRoleTool,
				Content:         textContent(fmt.Sprintf("error: tool call loop detected (intervention #%d), please try a different approach", s.toolCallLoopHits)),
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: tc.ID},
			}
			results[i] = &msg
			return collectMessages(results), false
		}

		// The call had malformed arguments; report the error instead of
		// dispatching the normalized "{}" so the model learns the call failed.
		if argsInvalid {
			msg := schemas.ChatMessage{
				Role:            schemas.ChatMessageRoleTool,
				Content:         textContent(fmt.Sprintf("Error: invalid input: arguments were not valid JSON and were replaced with {}: %s", originalArgs)),
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: tc.ID},
			}
			results[i] = &msg
			continue
		}

		tool, ok := s.lookupTool(name)
		if !ok {
			msg := schemas.ChatMessage{
				Role:            schemas.ChatMessageRoleTool,
				Content:         textContent(fmt.Sprintf("error: unknown tool %q", name)),
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: tc.ID},
			}
			results[i] = &msg
			continue
		}

		pending = append(pending, pendingCall{
			index: i,
			id:    *tc.ID,
			tool:  tool,
			args:  argsJSON,
		})
	}

	// Phase 2: Concurrent dispatch — execute all validated tool calls in parallel.
	if len(pending) > 0 {
		var wg sync.WaitGroup

		for _, pc := range pending {
			wg.Add(1)
			go func(p pendingCall) {
				defer wg.Done()
				msg := s.executeToolCall(ctx, p.tool, p.id, p.tool.Name(), p.args)
				results[p.index] = &msg
				slog.Debug("Called a tool", "tool", p.tool.Name(), "args", p.args)
				slog.Debug("creating tool response message", "tool_call_id", p.id, "tool_name", p.tool.Name())
			}(pc)
		}

		wg.Wait()
	}

	return collectMessages(results), false
}

// collectMessages gathers non-nil entries from a slice of message pointers,
// preserving order.
func collectMessages(results []*schemas.ChatMessage) []schemas.ChatMessage {
	msgs := make([]schemas.ChatMessage, 0, len(results))
	for _, m := range results {
		if m != nil {
			msgs = append(msgs, *m)
		}
	}
	return msgs
}

// --- Main API Methods ---

// AskWithStreaming sends a user prompt and streams the response while blocking.
// It streams chunks to the UI via the notify callback.
func (s *Session) AskWithStreaming(ctx context.Context, prompt string, contextFiles map[string]string) (string, error) {
	s.prepareUserMessage(prompt, contextFiles)

	// ATIF: turn_start
	s.atifTurnStarted()

	// ATIF: user message_start
	s.atifMessageStarted(atifRecorderMessage{
		Role: "user",
		Content: []atifRecorderContentBlock{
			{Type: "text", Text: strPtr(prompt)},
		},
	})

	// ATIF: user message_end
	s.atifMessageEnded(atifRecorderMessage{
		Role: "user",
		Content: []atifRecorderContentBlock{
			{Type: "text", Text: strPtr(prompt)},
		},
	})

	var finalText string
	maxTurns := s.config.MaxTurns

	// ATIF: the turn that started above must close with exactly one turn_end
	// describing the last assistant message on every return path (ctx cancel,
	// error, max-turns, tool-loop-max, and normal stop). We accumulate the
	// assistant message and all tool results across the tool loop and emit
	// a single turn_end via defer so no early return leaves the turn open.
	var lastAssistant atifRecorderMessage
	var allToolResults []atifRecorderToolResult
	turnEnded := false
	defer func() {
		if !turnEnded {
			turnEnded = true
			s.atifTurnEnded(lastAssistant, allToolResults)
		}
	}()

	for i := 0; i < maxTurns; i++ {
		s.resetStreamBuffer()

		// Check for cancellation
		select {
		case <-ctx.Done():
			accumulatedText := s.getStreamBuffer()
			if s.notify != nil {
				s.notify(StreamInterruptedMsg{ChannelID: s.channelID, PartialContent: accumulatedText, LingID: s.lingID})
			}
			return accumulatedText, ctx.Err()
		default:
		}

		// Re-check for cancellation before making expensive LLM call
		select {
		case <-ctx.Done():
			accumulatedText := s.getStreamBuffer()
			if s.notify != nil {
				s.notify(StreamInterruptedMsg{ChannelID: s.channelID, PartialContent: accumulatedText, LingID: s.lingID})
			}
			return accumulatedText, ctx.Err()
		default:
		}

		// ATIF: assistant message_start (pending)
		stopReason := "pending"
		s.atifMessageStarted(atifRecorderMessage{
			Role:       "assistant",
			Provider:   s.Provider,
			Model:      s.Model,
			StopReason: stopReason,
			Usage: &atifRecorderUsage{
				Input:       0,
				Output:      0,
				TotalTokens: 0,
			},
		})

		choice, err := s.generateLLMResponse(ctx, true)
		if err != nil {
			if ctx.Err() != nil {
				accumulatedText := s.getStreamBuffer()
				if s.notify != nil {
					s.notify(StreamInterruptedMsg{ChannelID: s.channelID, PartialContent: accumulatedText, LingID: s.lingID})
				}
				return accumulatedText, ctx.Err()
			}
			// A context overflow that recovery could not fit is surfaced as a
			// distinct, non-halting message: no generic "Model Error:" and no
			// session failure — the prompt stays recoverable.
			if window, ok := contextOverflowWindow(err); ok {
				if s.notify != nil {
					s.notify(StreamContextOverflowMsg{ChannelID: s.channelID, Window: window, LingID: s.lingID})
				}
				return "", err
			}
			if s.notify != nil {
				s.notify(StreamErrorMsg{ChannelID: s.channelID, Err: err, LingID: s.lingID})
			}
			return "", err
		}

		if choice == nil {
			slog.Error("generateLLMResponse returned nil choice with no error")
			return "", fmt.Errorf("unexpected nil response from LLM")
		}

		responseContent := s.getStreamBuffer()

		// Check if response was truncated
		if choice.StopReason == "max_tokens" {
			if s.notify != nil {
				s.notify(StreamMaxTokensReachedMsg{ChannelID: s.channelID, Content: responseContent, LingID: s.lingID})
			}
			s.appendMessage(choice)
			// ATIF: assistant message_end (max_tokens)
			finalMsg := s.buildAssistantMsg(choice, responseContent)
			lastAssistant = finalMsg
			s.atifMessageEnded(finalMsg)
			turnEnded = true
			s.atifTurnEnded(finalMsg, nil)
			return responseContent + "\n\n[Response truncated due to length limit]", nil
		}

		// Check if LLM returned an error stop reason
		if choice.StopReason == "error" || choice.StopReason == "content_filter" {
			err := fmt.Errorf("LLM generation error (%s/%s): stop_reason=%s", s.Provider, s.Model, choice.StopReason)
			slog.Error("LLM returned error stop reason",
				"provider", s.Provider,
				"model", s.Model,
				"stop_reason", choice.StopReason,
				"content_length", len(responseContent),
			)
			if s.notify != nil {
				s.notify(StreamErrorMsg{ChannelID: s.channelID, Err: err, PartialContent: responseContent, LingID: s.lingID})
			}
			// ATIF: assistant message_end (error)
			errMsg := err.Error()
			msg := s.buildAssistantMsg(choice, responseContent)
			msg.StopReason = "error"
			msg.ErrorMessage = &errMsg
			lastAssistant = msg
			s.atifMessageEnded(msg)
			turnEnded = true
			s.atifTurnEnded(msg, nil)
			return responseContent, err
		}

		if strings.TrimSpace(responseContent) != "" {
			finalText = responseContent
		}

		// Ensure tool call IDs before appending to message history
		for i := range choice.ToolCalls {
			if choice.ToolCalls[i].Function.Name != nil && *choice.ToolCalls[i].Function.Name != "" {
				ensureToolCallID(&choice.ToolCalls[i], i)
			}
		}

		// ATIF: assistant message_end
		assistantMsg := s.buildAssistantMsg(choice, responseContent)
		lastAssistant = assistantMsg
		s.atifMessageEnded(assistantMsg)

		s.appendMessage(choice)

		// Handle tool calls - if no tool calls, we're done
		if len(choice.ToolCalls) == 0 {
			lastAssistant = assistantMsg
			break
		}

		// Process tool calls
		// ATIF: report tool exec started
		var toolResults []atifRecorderToolResult
		for _, tc := range choice.ToolCalls {
			toolCallID := ""
			if tc.ID != nil {
				toolCallID = *tc.ID
			}
			toolName := ""
			if tc.Function.Name != nil {
				toolName = *tc.Function.Name
			}
			argsJSON := tc.Function.Arguments

			// ATIF: tool_execution_start
			var args any
			if argsJSON != "" {
				var parsedArgs any
				if err := json.Unmarshal([]byte(argsJSON), &parsedArgs); err == nil {
					args = parsedArgs
				} else {
					args = argsJSON
				}
			}
			s.atifToolExecutionStarted(toolCallID, toolName, args)
		}

		toolMessages, shouldReturn := s.processToolCalls(ctx, choice.ToolCalls)
		if len(toolMessages) > 0 {
			s.messages = append(s.messages, toolMessages...)
			s.persist()
		}

		// ATIF: tool_execution_end + toolResult messages for each tool call
		for _, tm := range toolMessages {
			if tm.Role != schemas.ChatMessageRoleTool {
				continue
			}
			toolCallID := ""
			if tm.ChatToolMessage != nil && tm.ChatToolMessage.ToolCallID != nil {
				toolCallID = *tm.ChatToolMessage.ToolCallID
			}

			// Find the tool name from the original tool calls
			toolName := ""
			for _, tc := range choice.ToolCalls {
				tcID := ""
				if tc.ID != nil {
					tcID = *tc.ID
				}
				if tcID == toolCallID && tc.Function.Name != nil {
					toolName = *tc.Function.Name
					break
				}
			}

			content := ""
			isError := false
			if tm.Content != nil && tm.Content.ContentStr != nil {
				content = *tm.Content.ContentStr
				if strings.HasPrefix(content, "Error:") {
					isError = true
				}
			}

			// ATIF: tool_execution_end
			s.atifToolExecutionEnded(toolCallID, toolName, content, isError)

			// ATIF: toolResult message_start + message_end
			trMsg := atifRecorderMessage{
				Role:       "toolResult",
				ToolCallID: toolCallID,
				ToolName:   toolName,
				IsError:    isError,
				Content: []atifRecorderContentBlock{
					{Type: "text", Text: strPtr(content)},
				},
			}
			s.atifMessageStarted(trMsg)
			s.atifMessageEnded(trMsg)

			toolResults = append(toolResults, atifRecorderToolResult{
				Role:       "toolResult",
				ToolCallID: toolCallID,
				ToolName:   toolName,
				Content: []atifRecorderContentBlock{
					{Type: "text", Text: strPtr(content)},
				},
				IsError:   isError,
				Timestamp: time.Now().UnixMilli(),
			})
		}

		if shouldReturn {
			allToolResults = append(allToolResults, toolResults...)
			if s.notify != nil {
				s.notify(StreamCompleteMsg{ChannelID: s.channelID, LingID: s.lingID})
			}
			turnEnded = true
			s.atifTurnEnded(lastAssistant, allToolResults)
			return finalText, nil
		}

		if s.toolCallLoopHits >= 3 {
			err := fmt.Errorf("tool call loop persisted after %d interventions", s.toolCallLoopHits)
			if s.notify != nil {
				s.notify(StreamErrorMsg{ChannelID: s.channelID, Err: err, LingID: s.lingID})
			}
			allToolResults = append(allToolResults, toolResults...)
			turnEnded = true
			s.atifTurnEnded(lastAssistant, allToolResults)
			return "", err
		}

		if len(toolMessages) > 0 {
			allToolResults = append(allToolResults, toolResults...)
			continue
		}

		break
	}

	if s.notify != nil {
		s.notify(StreamCompleteMsg{ChannelID: s.channelID, LingID: s.lingID})
	}

	return finalText, nil
}

// --- Helper Functions ---

// buildLLMTools returns the LLM tool definitions and a catalog by name for execution.
func buildLLMTools(tools []Tool) ([]schemas.ChatTool, map[string]Tool) {
	execCatalog := map[string]Tool{}
	defs := make([]schemas.ChatTool, 0, len(tools))

	for _, tool := range tools {
		execCatalog[tool.Name()] = tool
		defs = append(defs, toolDef(tool))
	}

	return defs, execCatalog
}

// --- Tool Input Types (for JSON parsing) ---

// ReadFileInput represents the input for read_file tool
type ReadFileInput struct {
	Path string `json:"path"`
}

// ReadManyFilesInput represents the input for read_many_files tool
type ReadManyFilesInput struct {
	Paths []string `json:"paths"`
}

// WriteFileInput represents the input for write_file tool
type WriteFileInput struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// ToolResult represents a tool execution result
type ToolResult struct {
	Output string
	Error  error
}

// --- JSON Helper ---

// JSON is a map for storing arbitrary JSON data
type JSON = map[string]any

// --- ATIF helper methods ---

// atifTurnStarted records a turn_start event if the recorder is attached.
func (s *Session) atifTurnStarted() {
	if s.atifRecorder != nil {
		s.atifRecorder.TurnStarted()
	}
}

// atifTurnEnded records a turn_end event if the recorder is attached.
func (s *Session) atifTurnEnded(msg atifRecorderMessage, toolResults []atifRecorderToolResult) {
	if s.atifRecorder != nil {
		s.atifRecorder.TurnEnded(msg, toolResults)
	}
}

// atifMessageStarted records a message_start event if the recorder is attached.
func (s *Session) atifMessageStarted(msg atifRecorderMessage) {
	if s.atifRecorder != nil {
		s.atifRecorder.MessageStarted(msg)
	}
}

// atifMessageEnded records a message_end event if the recorder is attached.
func (s *Session) atifMessageEnded(msg atifRecorderMessage) {
	if s.atifRecorder != nil {
		s.atifRecorder.MessageEnded(msg)
	}
}

// atifToolExecutionStarted records a tool_execution_start event if the recorder is attached.
func (s *Session) atifToolExecutionStarted(toolCallID, toolName string, args any) {
	if s.atifRecorder != nil {
		s.atifRecorder.ToolExecutionStarted(toolCallID, toolName, args)
	}
}

// atifToolExecutionEnded records a tool_execution_end event if the recorder is attached.
func (s *Session) atifToolExecutionEnded(toolCallID, toolName string, result string, isError bool) {
	if s.atifRecorder != nil {
		s.atifRecorder.ToolExecutionEnded(toolCallID, toolName, result, isError)
	}
}

// atifModelChanged records a provider/model switch on the recorder.
func (s *Session) atifModelChanged(provider, modelID string) {
	if s.atifRecorder != nil {
		s.atifRecorder.ModelChanged(provider, modelID)
	}
}

// atifThinkingLevelChanged records a thinking-level change on the recorder.
func (s *Session) atifThinkingLevelChanged(level string) {
	if s.atifRecorder != nil {
		s.atifRecorder.ThinkingLevelChanged(level)
	}
}

// buildAssistantMsg builds an atifRecorderMessage from a responseChoice.
func (s *Session) buildAssistantMsg(choice *responseChoice, responseContent string) atifRecorderMessage {
	msg := atifRecorderMessage{
		Role:          "assistant",
		Provider:      s.Provider,
		Model:         s.Model,
		StopReason:    choice.StopReason,
		RawStopReason: choice.StopReason,
	}

	// Content blocks
	if responseContent != "" {
		msg.Content = append(msg.Content, atifRecorderContentBlock{
			Type: "text",
			Text: strPtr(responseContent),
		})
	}
	if choice.ReasoningContent != "" {
		msg.Content = append(msg.Content, atifRecorderContentBlock{
			Type:     "thinking",
			Thinking: strPtr(choice.ReasoningContent),
		})
	}
	for _, tc := range choice.ToolCalls {
		toolCallID := ""
		toolName := ""
		if tc.ID != nil {
			toolCallID = *tc.ID
		}
		if tc.Function.Name != nil {
			toolName = *tc.Function.Name
		}
		var args any
		if tc.Function.Arguments != "" {
			var parsedArgs any
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &parsedArgs); err == nil {
				args = parsedArgs
			} else {
				args = tc.Function.Arguments
			}
		}
		msg.Content = append(msg.Content, atifRecorderContentBlock{
			Type:       "toolCall",
			ToolCallID: toolCallID,
			ToolName:   toolName,
			Arguments:  args,
		})
	}

	// Usage
	totalTokens := choice.PromptTokens + choice.CompletionTokens
	msg.Usage = &atifRecorderUsage{
		Input:       choice.PromptTokens,
		Output:      choice.CompletionTokens,
		CacheRead:   choice.CacheRead,
		CacheWrite:  choice.CacheWrite,
		Reasoning:   choice.Reasoning,
		TotalTokens: totalTokens,
	}
	if choice.InputCost != 0 || choice.OutputCost != 0 || choice.TotalCost != 0 {
		msg.Usage.Cost = &atifRecorderCost{
			Input:  choice.InputCost,
			Output: choice.OutputCost,
			Total:  choice.TotalCost,
		}
	}

	return msg
}

func GenerateSessionID() string {
	timestamp := time.Now().Format("2006-01-02-150405")

	randomBytes := make([]byte, 4)
	crand.Read(randomBytes)
	suffix := hex.EncodeToString(randomBytes)

	return fmt.Sprintf("%s-%s", timestamp, suffix)
}

// TruncateOutput caps s at maxBytes, keeping the first and last lines with a
// "... +N lines ..." marker in the middle. Returns s unchanged if within limit.
func TruncateOutput(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}

	return "result is too long, please improve your call"
}
