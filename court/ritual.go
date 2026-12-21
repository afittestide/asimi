package court

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"text/template"
	"time"

	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/internal"
	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/internal/utils"
	"github.com/afittestide/asimi/storage"
	"gopkg.in/yaml.v3"
	"gorm.io/gorm"
)

// defaultStepIdleTimeout is the max silence allowed during a ritual step
// before it is aborted. The timer resets on every notification from the
// minister (stream chunks, tool calls, etc.), so a minister that is
// actively producing output will never hit this limit.
const defaultStepIdleTimeout = 5 * time.Minute

// mergeWorktreeRitual is the name of the ritual that lands a sealed edict's
// worktree. It is special-cased in two engine places: the edict-status gate
// (a sealed edict is its precondition, not a reason to abort) and the terminal
// failure path (which publishes EventWorktreeMergeFailed). The name is a
// stable, load-bearing identifier — the ritual is a builtin defined in
// builtin_rituals.yaml — so a string comparison is acceptable here; a rename
// must be accompanied by these two references.
const (
	mergeWorktreeRitual = "merge-worktree"
	draftingRitual      = "drafting"
	printEdictRitual    = "print-edict"
)

// defaultStepHeartbeat is how often a running step refreshes its execution's
// liveness timestamp in the DB. A step boundary (saveExecution) is the only
// other writer of updated_at, so a step that legitimately runs longer than
// defaultFlatlineAge — a full `go test`, say — is otherwise indistinguishable
// from a hung one.
//
// This interval is only half of the liveness margin; the other half is
// defaultFlatlineAge (ritual_manager.go). The pair is sized against a
// *starved scheduler*, not against how long a step "should" take: the burst
// behind edict 1025 (four concurrent Go forgings on a 4-core host, load 7.5)
// stretched every scheduling unit by ~100x and missed ~10 consecutive beats,
// closing the old 30s/5m (10x) margin on a live goroutine. The ratio is 60x
// now. Widening it is safe because age is only the backstop: a stalled step is
// normally caught by defaultStepIdleTimeout, and a live lock holder is spared
// at any age regardless.
const defaultStepHeartbeat = 30 * time.Second

//go:embed dotagents/Justfile
var dotagentsJustfile string

//go:embed dotagents/sandbox/Dockerfile
var dotagentsDockerfile string

//go:embed dotagents/sandbox/bashrc
var dotagentsBashrc string

//go:embed dotagents/sandbox/asimi_runtime.sh
var dotagentsAsimiRuntime string

// RitualStepMsg notifies the UI of ritual step progress
type RitualStepMsg struct {
	ChannelID   string `msgpack:"channel_id"`
	RitualName  string `msgpack:"ritual_name"`
	ExecutionID string `msgpack:"execution_id"`
	EdictID     uint   `msgpack:"edict_id,omitempty"`
	StepName    string `msgpack:"step_name,omitempty"`
	MinisterID  string `msgpack:"minister_id,omitempty"` // minister running the current step
	StepIndex   int    `msgpack:"step_index"`
	TotalSteps  int    `msgpack:"total_steps"`
	ForkItem    string `msgpack:"fork_item,omitempty"` // e.g. "1/3" — item index within the fork
	Status      string `msgpack:"status,omitempty"`
	Message     string `msgpack:"message,omitempty"`
	// RevisionPass marks a started notification belonging to the pass a Ruler
	// revision opened, so the frame labels it instead of showing a bare
	// "step: 1/2: drafting" that reads as a ritual reset.
	RevisionPass bool `msgpack:"revision_pass,omitempty"`
	QueueLen     int  `msgpack:"queue_len,omitempty"` // number of rituals waiting (including this one), when Status=="queued"
	// WaitOn names what a queued ritual is waiting for: "" (another ritual of
	// the same edict) or "the blessed branch". It keeps the blessed-branch
	// wait from rendering as "waiting for another ritual to finish", which
	// would be untrue.
	WaitOn string `msgpack:"wait_on,omitempty"`

	// Stats carries the ritual stats breakdown (ritual_completed only) so
	// both renderers print the multi-line summary without re-reading state
	// from the Tian event.
	Stats *RitualStats `msgpack:"stats,omitempty"`
}

// RitualStats is the breakdown carried to the notification layer on
// ritual_completed: where the ritual's wall-clock time actually went, plus
// the model usage and per-step retries (#186). ModelTime and RulerWait are
// measured; OtherTime is the remainder of the total duration — everything
// else (worktree prep, lease/pause waits, DB saves, fork-item time), not a
// tool-call measurement.
type RitualStats struct {
	ModelTime    time.Duration `msgpack:"model_time" json:"model_time"`
	OtherTime    time.Duration `msgpack:"other_time" json:"other_time"`
	RulerWait    time.Duration `msgpack:"ruler_wait" json:"ruler_wait"`
	InputTokens  int           `msgpack:"input_tokens" json:"input_tokens"`
	OutputTokens int           `msgpack:"output_tokens" json:"output_tokens"`
	// StepRetries lists steps that retried, in ritual order.
	StepRetries []StepRetries `msgpack:"step_retries,omitempty" json:"step_retries,omitempty"`
}

// StepRetries is a single step's retry count, kept as an ordered pair rather
// than a map so the summary lists retries in ritual order.
type StepRetries struct {
	Step  string `msgpack:"step" json:"step"`
	Count int    `msgpack:"count" json:"count"`
}

// BlessedBranchWaitOn is the WaitOn value marking a wait for the repo-scoped
// blessed-branch lease (as opposed to a same-edict queue wait).
const BlessedBranchWaitOn = "the blessed branch"

// RitualState represents the current state of a ritual execution
type RitualState string

const (
	RitualStatePending    RitualState = "pending" // maybe replace with the number of seconds till activation
	RitualStateRunning    RitualState = "running"
	RitualStateStopped    RitualState = "stopped"
	RitualStateCompleted  RitualState = "completed"
	RitualStateFailed     RitualState = "failed"
	RitualStateAborted    RitualState = "aborted"
	RitualStateRecovering RitualState = "recovering" // user approved recovery, skip zhengming prompt
	RitualStateDismissed  RitualState = "dismissed"  // user chose "Pass" at recovery prompt
)

// OnFailureAction defines what happens when a step fails
type OnFailureAction string

const (
	OnFailureRetry     OnFailureAction = "retry"
	OnFailureZhengming OnFailureAction = "zhengming"
	OnFailureGoto      OnFailureAction = "goto"
	OnFailureAbort     OnFailureAction = "abort"
)

// ErrZhengmingPending is returned by runBuiltinThen when a zhengming request
// has been created and the ritual must block until the ruler answers.
var ErrZhengmingPending = errors.New("zhengming pending")

// ErrRulerRevisionRequested is returned when the ruler responds to an intent
// approval gate with freeform revision feedback rather than approving or
// cancelling. executeStep returns ("", err) so exec.Data["error"] carries the
// ruler's feedback instead of the previous step's commentary.
var ErrRulerRevisionRequested = errors.New("ruler requested revisions")

// RulerRevisionError carries ErrRulerRevisionRequested together with what the
// Ruler's revision persisted. It exists so the presentation layer can name the
// byte count and build the ✎ revision notice without reading it back out of a
// sentence: the revision path is identified by the error, never by its wording.
type RulerRevisionError struct {
	// Bytes is the size of the text the Ruler's $EDITOR save persisted. It is
	// zero for the freeform-answer carrier, which saves no text of its own.
	Bytes int
	// Answer is the Ruler's freeform feedback at the gate, empty for the edit
	// carrier.
	Answer string
}

// Error keeps the sentence the ledger and the step message have always carried.
func (e *RulerRevisionError) Error() string {
	if detail := e.Detail(); detail != "" {
		return ErrRulerRevisionRequested.Error() + ": " + detail
	}
	return ErrRulerRevisionRequested.Error()
}

// Unwrap makes errors.Is(err, ErrRulerRevisionRequested) hold for every carrier.
func (e *RulerRevisionError) Unwrap() error { return ErrRulerRevisionRequested }

// Detail is the honest sentence describing the revision, without the
// "ruler requested revisions: " prefix.
func (e *RulerRevisionError) Detail() string {
	if e.Bytes > 0 {
		return fmt.Sprintf("the Ruler's edited intent was saved (%d bytes) and the edict is back with the Chancellor", e.Bytes)
	}
	return e.Answer
}

// rulerRevision returns the Ruler revision err carries, or nil for an ordinary
// failure. A bare ErrRulerRevisionRequested still counts as a revision.
func rulerRevision(err error) *RulerRevisionError {
	var rev *RulerRevisionError
	if errors.As(err, &rev) {
		return rev
	}
	if errors.Is(err, ErrRulerRevisionRequested) {
		return &RulerRevisionError{}
	}
	return nil
}

// RulerRevisionPrefix prefixes the line a Ruler revision renders in the frame.
const RulerRevisionPrefix = "✎"

// RulerRevisionNotice is the line the frame and the ledger show for a Ruler
// revision: his own act, named as one.
func RulerRevisionNotice(rev *RulerRevisionError) string {
	if rev == nil {
		return ""
	}
	if rev.Bytes > 0 {
		return fmt.Sprintf("Ruler revised the intent — saved (%s bytes), back with the Chancellor",
			utils.GroupDigits(rev.Bytes))
	}
	if rev.Answer != "" {
		return "Ruler revised the intent — back with the Chancellor: " + utils.TruncateMiddle(rev.Answer, 200)
	}
	return "Ruler revised the intent — back with the Chancellor"
}

// RulerRevisionMsg settles the scheduled tool call a Ruler revision interrupts.
// The ritual emits it in place of a ToolCallErrorMsg: the call did not fail, the
// Ruler decided, so the 📋 line becomes the ✎ revision notice.
type RulerRevisionMsg struct {
	ChannelID string `msgpack:"channel_id"`
	CallID    string `msgpack:"call_id"`
	Message   string `msgpack:"message"`
}

// ErrRitualPaused is returned by executeMinisterStep when the step was
// interrupted by a ruler interjection (PauseRitual). It signals that the
// ritual should retry the step from the beginning rather than treating
// the interruption as a real failure.
var ErrRitualPaused = errors.New("ritual paused for ruler interjection")

// ZhengmingAnswer carries the ruler's response to a pending zhengming request.
type ZhengmingAnswer struct {
	RequestID string
	Answer    string
	EdictID   uint
}

// Context-cause sentinels. A cancelled step or ritual context alone cannot
// say *why* it was cancelled: context.Canceled is the generic sentinel for a
// ruler interrupt, a flatline reap, a sandbox/exec death and a daemon
// shutdown alike. Every site that cancels a governed context therefore
// attaches its own cause (Go 1.20 context.WithCancelCause), and
// describeFailure names the mechanism the cause identifies. Reporting
// "cancelled by ruler" for anything but errRulerInterrupt is the e1024 bug.
var (
	// errRulerInterrupt is the cause attached when the TUI/ruler path aborts
	// a ritual (tab close / :abort / CancelTab). Only this cause justifies the
	// "cancelled by ruler" label and the silent-abort control flow.
	errRulerInterrupt = errors.New("ruler interrupt")
	// errFlatlineReaped is the cause attached by the stale-ritual sweep when
	// it aborts a row past the flatline age, so a reaped ritual is never
	// reported as a ruler interrupt.
	errFlatlineReaped = errors.New("ritual reaped: exceeded flatline age")
	// errEdictStateAbort is the cause attached when a sweep stops a ritual
	// because its edict was sealed or cancelled mid-run.
	errEdictStateAbort = errors.New("ritual aborted: edict state changed")
	// errRitualPaused is the cause attached when a step is cancelled to
	// interrupt the LLM stream for a ruler interjection (PauseRitual).
	errRitualPaused = errors.New("step interrupted for ruler interjection")
	// errStepIdleTimeout is the cause attached when the step's idle timer
	// fires — the minister went silent past the idle window.
	errStepIdleTimeout = errors.New("step aborted: idle timeout exceeded")
)

// contextCauseError carries a cancellation together with the cause that
// cancelled the governing context, so a caller holding only the error (not
// the context) can still classify the cancellation honestly.
type contextCauseError struct {
	err   error
	cause error
}

func (e *contextCauseError) Error() string { return e.err.Error() }
func (e *contextCauseError) Unwrap() error { return e.err }
func (e *contextCauseError) Cause() error  { return e.cause }

// withContextCause returns err unchanged unless it is a context cancellation
// with a specific cause, in which case the cause rides along on the error.
func withContextCause(err error, ctx context.Context) error {
	if err == nil || ctx == nil || ctx.Err() == nil {
		return err
	}
	cause := context.Cause(ctx)
	if cause == nil || errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return err
	}
	return &contextCauseError{err: err, cause: cause}
}

// contextCause resolves the reason a cancellation happened: the cause carried
// by err (if any), else the cause of ctx, else nil when neither can say.
func contextCause(err error, ctx context.Context) error {
	var ce interface{ Cause() error }
	if errors.As(err, &ce) {
		if c := ce.Cause(); c != nil {
			return c
		}
	}
	if ctx != nil {
		return context.Cause(ctx)
	}
	return nil
}

// elide shortens s to at most n bytes for one-line display, marking the cut
// with "...". It returns s unchanged when it already fits.
func elide(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}

// describeFailure returns an honest, recorded failure reason for err.
//
// For a cancelled context it classifies by cause, never by the bare
// context.Canceled sentinel: the cause names the mechanism that actually
// cancelled the context (ruler interrupt, flatline reap, sandbox/exec death,
// idle timeout). An unattributable cancel reads "cancelled (cause unknown)"
// together with the underlying error rather than being generalized into
// "cancelled by ruler". Non-context errors are returned verbatim.
func describeFailure(err error, ctx context.Context) string {
	if err == nil {
		return ""
	}
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return err.Error()
	}
	switch cause := contextCause(err, ctx); {
	case errors.Is(cause, errRulerInterrupt):
		return "cancelled by ruler"
	case errors.Is(cause, errFlatlineReaped):
		return "ritual reaped: exceeded flatline age"
	case errors.Is(cause, errEdictStateAbort):
		return "ritual aborted: edict state changed"
	case errors.Is(cause, errStepIdleTimeout):
		return "step cancelled: idle timeout exceeded"
	case cause != nil && !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded):
		return "step cancelled: " + cause.Error()
	default:
		return "cancelled (cause unknown): " + err.Error()
	}
}

// isRulerInterrupt reports whether err is a context cancellation whose cause
// is the ruler-interrupt sentinel. Only then may a caller take the benign
// "the ruler pressed abort" path — skip the ritual_failed notification, log
// the human cancellation. Any other cause is a genuine failure.
func isRulerInterrupt(err error, ctx context.Context) bool {
	if !errors.Is(err, context.Canceled) {
		return false
	}
	return errors.Is(contextCause(err, ctx), errRulerInterrupt)
}

// isCourtAbortCause reports whether cause marks an abort the court already
// recorded (a flatline reap or an edict-state abort), as opposed to a failure
// that still needs a ritual_failed event of its own.
func isCourtAbortCause(cause error) bool {
	return errors.Is(cause, errFlatlineReaped) || errors.Is(cause, errEdictStateAbort)
}

// RitualDef represents a YAML-defined ritual
type RitualDef struct {
	Name        string              `yaml:"name"`
	Description string              `yaml:"description"`
	Triggers    []RitualTrigger     `yaml:"triggers,omitempty"`
	Inputs      map[string]InputDef `yaml:"inputs,omitempty"`
	Background  []string            `yaml:"background,omitempty"`  // Shared given steps that run before every execution
	OnFailure   string              `yaml:"on_failure,omitempty"`  // Default on_failure for all steps
	MaxRetries  int                 `yaml:"max_retries,omitempty"` // Default max_retries for all steps
	Steps       []RitualStep        `yaml:"steps"`
	Then        []string            `yaml:"then,omitempty"` // Ritual-level then steps (run after all steps succeed)
}

// Rituals is a list of ritual definitions.
type Rituals []*RitualDef

// RitualTrigger defines when a ritual can be invoked. The flat Type/Action
// fields behave exactly like match entries: anchored-regex filters against
// the event payload's "type" and "action" values.
type RitualTrigger struct {
	Event  string            `yaml:"event,omitempty"`  // Event type that triggers this ritual
	Type   string            `yaml:"type,omitempty"`   // Flat filter on payload "type" (anchored regex)
	Action string            `yaml:"action,omitempty"` // Flat filter on payload "action" (anchored regex)
	Filter map[string]string `yaml:"match,omitempty"`  // payload matching; empty = no filtering
}

// InputDef defines an input parameter for a ritual
type InputDef struct {
	Type        string `yaml:"type"` // string, int, bool
	Required    bool   `yaml:"required,omitempty"`
	Default     string `yaml:"default,omitempty"`
	Description string `yaml:"description,omitempty"`
}

// RitualStep defines a single step in a ritual (Given → Act → Then)
type RitualStep struct {
	Name            string            `yaml:"name"`
	Minister        string            `yaml:"minister,omitempty"`          // Minister to dispatch to
	Given           []string          `yaml:"given,omitempty"`             // Given steps: "!" prefix = bash, else matched via step registry
	Act             string            `yaml:"act,omitempty"`               // The action: task text, command, or prompt
	Then            []string          `yaml:"then,omitempty"`              // Then steps: "!" prefix = bash, else matched via step registry
	Out             string            `yaml:"out,omitempty"`               // Output template rendered after then steps
	Task            string            `yaml:"task,omitempty"`              // Alias for Act (backward compat)
	OnFailure       string            `yaml:"on_failure,omitempty"`        // retry, zhengming, goto, abort
	OnFailureTarget string            `yaml:"on_failure_target,omitempty"` // Target step for goto
	MaxRetries      int               `yaml:"max_retries,omitempty"`       // Override default retries
	Scope           string            `yaml:"scope,omitempty"`             // Execution scope (e.g., "edict", "global")
	Model           string            `yaml:"model,omitempty"`             // LLM model override for this step
	Temperature     float64           `yaml:"temperature,omitempty"`       // LLM temperature override
	Effort          string            `yaml:"effort,omitempty"`            // Reasoning effort: "low", "medium" (default), "high" (provider/model must support reasoning)
	Env             map[string]string `yaml:"env,omitempty"`               // Environment variables for this step
	Fork            *ForkDef          `yaml:"fork,omitempty"`              // Fork/join parallel execution
	Work            []RitualStep      `yaml:"work,omitempty"`              // Steps to execute for each fork item
}

// ForkDef defines fork/join parallel execution
type ForkDef struct {
	Over      string `yaml:"over"`       // Output key to iterate over
	BatchSize int    `yaml:"batch_size"` // Number of concurrent workers: 0=default parallel, 1=sequential, >1=parallel
	Limit     string `yaml:"limit"`      // Max items to process (0 = unlimited)
}

// RitualRegistry stores loaded rituals
type RitualRegistry struct {
	mu      sync.RWMutex
	rituals map[string]*RitualDef
	byEvent map[string][]*RitualDef
}

// NewRitualRegistry creates a new ritual registry
func NewRitualRegistry() *RitualRegistry {
	return &RitualRegistry{
		rituals: make(map[string]*RitualDef),
		byEvent: make(map[string][]*RitualDef),
	}
}

// Register adds a ritual to the registry
func (r *RitualRegistry) Register(ritual *RitualDef) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if ritual.Name == "" {
		return fmt.Errorf("ritual name is required")
	}

	r.rituals[ritual.Name] = ritual

	// Index by event triggers
	for _, trigger := range ritual.Triggers {
		if trigger.Event != "" {
			r.byEvent[trigger.Event] = append(r.byEvent[trigger.Event], ritual)
		}
	}

	return nil
}

// Get retrieves a ritual by name
func (r *RitualRegistry) Get(name string) *RitualDef {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.rituals[name]
}

// GetByEvent retrieves all rituals triggered by an event
func (r *RitualRegistry) GetByEvent(event string) []*RitualDef {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.byEvent[event]
}

// GetByEventAndPayload retrieves the rituals triggered by an event whose
// trigger also matches the event payload. A trigger matches iff its Event
// equals event and every Filter[k] matches fmt.Sprint(payload[k]) as an
// anchored regular expression. A trigger with an empty/nil Filter matches
// every payload (today's behaviour for unfiltered triggers). This lets one
// event (e.g. seal_granted) drive different rituals depending on who emitted
// it.
func (r *RitualRegistry) GetByEventAndPayload(event string, payload storage.JSON) []*RitualDef {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var matched []*RitualDef
	for _, ritual := range r.byEvent[event] {
		for _, trigger := range ritual.Triggers {
			if trigger.Event == event && trigger.matchesPayload(payload) {
				matched = append(matched, ritual)
				break
			}
		}
	}
	return matched
}

// matchesPayload reports whether every declared Filter key matches the
// payload's value. A missing key stringifies to "<nil>"; an empty Filter is a
// wildcard. Filter values are Go regular expressions, anchored so that
// "ruler" matches exactly "ruler" (not "rulership") and "ruler|judge" matches
// either. Validation rejects uncompilable patterns at load time, so a compile
// error here can only mean a programmatically-registered trigger; treat it as
// a non-match rather than a panic.
func (t RitualTrigger) matchesPayload(payload storage.JSON) bool {
	for k, pattern := range t.flatFilters() {
		re, err := regexp.Compile("^(?:" + pattern + ")$")
		if err != nil {
			return false
		}
		if !re.MatchString(fmt.Sprint(payload[k])) {
			return false
		}
	}
	return true
}

// flatFilters returns the trigger's effective payload filters: the match map
// plus the flat type/action fields, all behaving as anchored-regex filters
// against the same payload keys.
func (t RitualTrigger) flatFilters() map[string]string {
	if t.Type == "" && t.Action == "" {
		return t.Filter
	}
	filters := make(map[string]string, len(t.Filter)+2)
	for k, v := range t.Filter {
		filters[k] = v
	}
	if t.Type != "" {
		filters["type"] = t.Type
	}
	if t.Action != "" {
		filters["action"] = t.Action
	}
	return filters
}

// Clear removes all registered rituals.
func (r *RitualRegistry) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rituals = make(map[string]*RitualDef)
	r.byEvent = make(map[string][]*RitualDef)
}

// List returns all registered ritual names
func (r *RitualRegistry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	names := make([]string, 0, len(r.rituals))
	for name := range r.rituals {
		names = append(names, name)
	}
	return names
}

// Summaries returns a formatted list of all rituals with their descriptions.
// Returns "None loaded\n" if the registry is empty.
func (r *RitualRegistry) Summaries() string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if len(r.rituals) == 0 {
		return "None loaded\n"
	}

	var b strings.Builder
	// Sort names for deterministic output
	names := make([]string, 0, len(r.rituals))
	for name := range r.rituals {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		ritual := r.rituals[name]
		if ritual != nil {
			fmt.Fprintf(&b, "- %s: %s\n", name, ritual.Description)
		}
	}
	return b.String()
}

// ParseRitual parses YAML content into a RitualDef
func ParseRitual(content []byte) (*RitualDef, error) {
	var ritual RitualDef
	if err := yaml.Unmarshal(content, &ritual); err != nil {
		return nil, fmt.Errorf("failed to parse ritual YAML: %w", err)
	}
	return &ritual, nil
}

// ValidateRitual validates a ritual definition
func ValidateRitual(def *RitualDef) error {
	if def.Name == "" {
		return fmt.Errorf("ritual name is required")
	}

	if len(def.Steps) == 0 {
		return fmt.Errorf("ritual %q has no steps", def.Name)
	}

	// Build step name set for validation
	stepNames := make(map[string]bool)
	for _, step := range def.Steps {
		if step.Name == "" {
			return fmt.Errorf("ritual %q: step name is required", def.Name)
		}
		if stepNames[step.Name] {
			return fmt.Errorf("ritual %q: duplicate step name %q", def.Name, step.Name)
		}
		stepNames[step.Name] = true
	}

	// Validate trigger payload filters: an uncompilable regex must be a
	// load-time error, not a silent never-match.
	for _, trigger := range def.Triggers {
		for key, pattern := range trigger.flatFilters() {
			if _, err := regexp.Compile("^(?:" + pattern + ")$"); err != nil {
				return fmt.Errorf("ritual %q: trigger filter %q has invalid regex %q: %w",
					def.Name, key, pattern, err)
			}
		}
	}

	// Validate step references
	for _, step := range def.Steps {
		// Validate on_failure_target
		onFailure := step.OnFailure
		if onFailure == "" {
			onFailure = def.OnFailure
		}
		if onFailure == "goto" && step.OnFailureTarget != "" {
			if !stepNames[step.OnFailureTarget] {
				return fmt.Errorf("ritual %q: step %q on_failure_target references unknown step %q", def.Name, step.Name, step.OnFailureTarget)
			}
		}

		// Validate fork steps vs regular steps
		if step.Fork != nil {
			// Fork step: requires work steps, no minister/act
			if len(step.Work) == 0 {
				return fmt.Errorf("ritual %q: fork step %q requires work steps", def.Name, step.Name)
			}
			if step.Fork.Over == "" {
				return fmt.Errorf("ritual %q: fork step %q requires 'over' field", def.Name, step.Name)
			}
			// Validate work steps recursively
			for i, workStep := range step.Work {
				if workStep.Name == "" {
					return fmt.Errorf("ritual %q: fork step %q work[%d] requires name", def.Name, step.Name, i)
				}
				if workStep.Minister == "" {
					return fmt.Errorf("ritual %q: fork step %q work[%d] requires minister", def.Name, step.Name, i)
				}
				if workStep.Act == "" && workStep.Task == "" {
					return fmt.Errorf("ritual %q: fork step %q work[%d] requires act or task", def.Name, step.Name, i)
				}
			}
		}
	}

	return nil
}

// LoadRitualsFromDir loads all .yaml/.yml files from a directory
func LoadRitualsFromDir(dir string) (Rituals, error) {
	var rituals []*RitualDef

	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return rituals, nil // No rituals directory is OK
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read rituals directory: %w", err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		ext := filepath.Ext(entry.Name())
		if ext != ".yaml" && ext != ".yml" {
			continue
		}

		path := filepath.Join(dir, entry.Name())
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("failed to read ritual file %s: %w", path, err)
		}

		ritual, err := ParseRitual(content)
		if err != nil {
			return nil, fmt.Errorf("failed to parse ritual file %s: %w", path, err)
		}

		if err := ValidateRitual(ritual); err != nil {
			return nil, fmt.Errorf("invalid ritual file %s: %w", path, err)
		}

		rituals = append(rituals, ritual)
	}

	return rituals, nil
}

// RitualRunner executes rituals
type RitualRunner struct {
	registry        *RitualRegistry
	stepDefs        *StepDefRegistry
	getMinister     func(id string) Minister
	publishEvent    func(key storage.EdictKey, eventType storage.CourtEvent, payload storage.JSON) uint
	onRunnerUpgrade func(runners.Runner) // propagates runner changes back to court
	db              *gorm.DB
	runner          runners.Runner
	logger          *slog.Logger
	maxRetries      int
	repoInfo        repo.RepoInfo
	// cfgMu guards the injected session configuration: sandboxConfig,
	// mandate, projectSlug and repoInfo. ConfigureModel and SetMandate push
	// these from the Court while a ritual step may be reading them (e.g.
	// verifySandboxReady rebuilding the connection runner), and Court
	// requests are dispatched concurrently. Guarding them together keeps a
	// step's view consistent across the whole injected set (edict 1036).
	cfgMu             sync.RWMutex
	sandboxConfig     *config.SandboxConfig                                                                                                                                                                          // injected by ConfigureModel
	mandate           *config.Mandate                                                                                                                                                                                // injected by SetMandate (edict 1036)
	projectSlug       string                                                                                                                                                                                         // injected by ConfigureModel
	idleTimeout       time.Duration                                                                                                                                                                                  // max silence before a step is aborted (0 = default)
	heartbeatInterval time.Duration                                                                                                                                                                                  // liveness touch interval during a step (0 = default)
	waitZhengming     func(ctx context.Context, requestID string) (string, error)                                                                                                                                    // injected by Court
	requestZhengming  func(ctx context.Context, key storage.EdictKey, questions storage.ZhengmingQuestions, kind storage.ZhengmingKind, priority storage.ZhengmingPriority, callerMinisterID string) (string, error) // injected by Court
	// updateDraftIntent persists an intent the Ruler edited in $EDITOR. It is
	// injected by the Court so the gate never writes the edict row itself: the
	// Court's path refuses a non-draft target and invalidates the seals earned
	// against the old text. nil means the edit cannot be saved, which is an
	// error, never a silent drop (R2, e1146).
	updateDraftIntent func(key storage.EdictKey, intent string) error
	// reviewOut receives the document when a review is required but no notify
	// seam exists to reach an editor. Defaults to os.Stderr: a nil notify is
	// not a review and not consent, so the Ruler still sees the text (R3,
	// e1146).
	reviewOut     io.Writer
	isolatedHost  bool   // skip sandbox steps when true
	atifAgentName string // ATIF agent name for ritual step sessions
	// getRunner resolves the per-edict runner for an execution. Injected by
	// the Court; nil falls back to the Court-wide runner (r.runner).
	getRunner func(edictID uint) (runners.Runner, error)
	// onRitualDone is called when a ritual reaches a terminal state, so the
	// Court can stamp the edict runner's last-used time (never flatline a
	// just-finished ritual).
	onRitualDone func(edictID uint)

	// onRitualCompleted runs once a ritual reaches the terminal completed
	// state. The RitualGuard uses it to retire abort prompts that this
	// completed run superseded, so a stale prompt cannot outlive the chain it
	// described (e1010).
	onRitualCompleted func()
	// mutationRunner resolves the runner used for repository mutations
	// (worktree rebase/squash-merge/remove). Injected by the Court so
	// mutations run on the host, never the sandbox: the container
	// bind-mounts a single worktree, so a sandboxed shell cannot mutate the
	// shared repo safely (incident 9f8b980c998a6c32, edict 984). nil falls
	// back to r.runner for directly-constructed runners (tests).
	mutationRunner func(root string) runners.Runner
	// sweepLingWorktrees removes legacy per-ling worktrees nested under an
	// edict's worktree before the parent is removed. Injected by the Court;
	// nil is a no-op.
	sweepLingWorktrees func(ctx context.Context, edictID uint)
	// closeEdictRunner tears down an edict's runner after its worktree has
	// been landed and removed. Injected by the Court; nil is a safe no-op so
	// a directly-constructed runner never fails a landed merge.
	closeEdictRunner func(ctx context.Context, edictID uint)
	// blessedBranchLock resolves the repo-scoped lease that serializes
	// rituals mutating the repository root (see RitualGuard.blessedBranchLock).
	// Injected by the Court; nil means no lease is available.
	blessedBranchLock func(root string) *sync.Mutex
	// blessedWaiters counts rituals waiting for a blessed-branch lease,
	// independent of the guard's per-edict queuedCount.
	blessedWaiters *atomic.Int32

	// Pause/resume for ruler interjection. When the ruler prompts on a ritual
	// tab, the ritual pauses: the step context is cancelled (stopping the
	// LLM stream) but the ritual goroutine blocks on pauseChan until
	// resumeChan fires (:continue) or the parent context is cancelled (:abort).
	pauseMu     sync.Mutex
	pauseChans  map[string]chan struct{}           // keyed by channelID ("e633")
	stepCancels map[string]context.CancelCauseFunc // keyed by channelID — cancels the active step's context with a cause
}

// NewRitualRunner creates a new ritual runner
func NewRitualRunner(
	registry *RitualRegistry,
	getMinister func(id string) Minister,
	publishEvent func(key storage.EdictKey, eventType storage.CourtEvent, payload storage.JSON) uint,
	db *gorm.DB,
	runner runners.Runner,
	logger *slog.Logger,
	repoInfo repo.RepoInfo,
) *RitualRunner {
	if logger == nil {
		logger = slog.Default()
	}
	return &RitualRunner{
		registry:     registry,
		stepDefs:     NewStepDefRegistry(),
		getMinister:  getMinister,
		publishEvent: publishEvent,
		db:           db,
		runner:       runner,
		logger:       logger,
		maxRetries:   3,
		repoInfo:     repoInfo,
		reviewOut:    os.Stderr,
	}
}

// SetConfig injects sandbox and project configuration from the court's
// SessionConfig. This is called by ConfigureModel so that the RitualRunner
// never needs to reload config from disk.
func (r *RitualRunner) SetConfig(sandboxCfg *config.SandboxConfig, projectSlug string, repoInfo repo.RepoInfo, courtCfg *config.CourtConfig) {
	r.cfgMu.Lock()
	r.sandboxConfig = sandboxCfg
	r.projectSlug = projectSlug
	if repoInfo.ProjectRoot != "" {
		r.repoInfo = repoInfo
	}
	r.cfgMu.Unlock()
	if courtCfg != nil && courtCfg.StepIdleTimeout > 0 {
		r.idleTimeout = courtCfg.StepIdleTimeout
	}
}

// SetMandate records the session mandate so the sandbox runner this RitualRunner
// rebuilds (verifySandboxReady) carries the Ruler's granted authority rather
// than the raw requested config (edict 1036).
func (r *RitualRunner) SetMandate(m *config.Mandate) {
	if r == nil {
		return
	}
	r.cfgMu.Lock()
	r.mandate = m
	r.cfgMu.Unlock()
}

// Mandate returns the mandate recorded by SetMandate, or nil.
func (r *RitualRunner) Mandate() *config.Mandate {
	if r == nil {
		return nil
	}
	r.cfgMu.RLock()
	defer r.cfgMu.RUnlock()
	return r.mandate
}

// sessionConfig returns the injected sandbox config, mandate and repoInfo as
// one consistent snapshot, so a mid-ritual rebuild never pairs a config from
// before a re-injection with a mandate from after it (edict 1036).
func (r *RitualRunner) sessionConfig() (*config.SandboxConfig, *config.Mandate, repo.RepoInfo) {
	r.cfgMu.RLock()
	defer r.cfgMu.RUnlock()
	return r.sandboxConfig, r.mandate, r.repoInfo
}

// SetRunnerResolver injects the per-edict runner resolver and the
// terminal-state hook used to stamp an edict runner's last-used time. It must
// be called before any ritual runs.
func (r *RitualRunner) SetRunnerResolver(getRunner func(edictID uint) (runners.Runner, error), onDone func(edictID uint)) {
	r.getRunner = getRunner
	r.onRitualDone = onDone
}

// SetRitualCompletedHook injects the callback run when a ritual reaches the
// terminal completed state. The guard uses it to retire abort prompts the
// completed run superseded (e1010).
func (r *RitualRunner) SetRitualCompletedHook(onCompleted func()) {
	r.onRitualCompleted = onCompleted
}

// SetAtifAgentName sets the ATIF agent name so ritual step sessions get an
// ATIF trajectory recorder, matching the main/interactive sessions.
func (r *RitualRunner) SetAtifAgentName(name string) {
	r.atifAgentName = name
}

// waitForZhengming delegates to the Court's blocking wait.
// It pauses the ritual execution until the answer arrives.
func (r *RitualRunner) waitForZhengming(ctx context.Context, exec *RitualExecution, requestID string) (ZhengmingAnswer, error) {
	if r.waitZhengming == nil {
		return ZhengmingAnswer{}, fmt.Errorf("waitZhengming not wired on ritual runner")
	}

	exec.State = RitualStateStopped
	r.saveExecution(exec)
	r.logger.Info("ritual paused waiting for zhengming",
		"ritual", exec.RitualName,
		"step", exec.CurrentStep,
		"execution_id", exec.ID,
		"request_id", requestID)

	waitStart := time.Now()
	answerText, err := r.waitZhengming(ctx, requestID)
	exec.RulerWait += time.Since(waitStart)

	exec.State = RitualStateRunning
	r.saveExecution(exec)

	if err != nil {
		return ZhengmingAnswer{}, err
	}

	r.logger.Info("ritual resumed after zhengming",
		"ritual", exec.RitualName,
		"execution_id", exec.ID,
		"request_id", requestID,
		"answer", answerText)
	return ZhengmingAnswer{RequestID: requestID, Answer: answerText}, nil
}

// RitualExecution tracks a running ritual instance
type RitualExecution struct {
	ID          string       `gorm:"primaryKey;column:id"`
	RitualName  string       `gorm:"column:ritual_name"`
	EdictID     uint         `gorm:"column:edict_id;index"`
	Username    string       `gorm:"column:username"`
	Project     string       `gorm:"column:project"`
	SessionID   string       `gorm:"column:session_id"`
	CurrentStep int          `gorm:"column:current_step"`
	State       RitualState  `gorm:"column:state"`
	Data        storage.JSON `gorm:"column:data;type:json"`
	// OwnerPID is the process that owns this execution (os.Getpid at start).
	// It is the explicit ownership stamp the startup reconciler uses: a
	// `running` row whose owner_pid is not a live process is an orphan left by
	// a daemon restart. 0 means ownership is unknown (legacy row or a
	// non-process owner), and such rows are never reconciled away.
	OwnerPID  int64     `gorm:"column:owner_pid"`
	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime"`
	UpdatedAt time.Time `gorm:"column:updated_at;autoUpdateTime"`

	// Runtime (not persisted)
	def        *RitualDef
	stepStates []RitualStepState
	notify     internal.NotifyFunc

	// runner and repoInfo are this execution's own shell runner and the
	// repoInfo it has been re-targeted with (worktree isolation). They are
	// per-execution so concurrent edicts never share runner state.
	runner   runners.Runner `gorm:"-"`
	repoInfo repo.RepoInfo  `gorm:"-"`

	// Recovery tracking (not persisted)
	PreviousExecutionID string `gorm:"-"` // ID of the aborted execution being recovered
	RecoveryMode        bool   `gorm:"-"` // True if this execution is a recovery

	// failureNotified records that Run already sent the terminal
	// ritual_failed notification for this execution, so its caller
	// (RitualGuard.startRitual) does not send a second one. See
	// markFailureNotified.
	failureNotified bool

	// Fork execution context (not persisted)
	forkItemLabel string // e.g. "1/3" — set by executeForkItem, read by Notify
	forkWorkIndex int    // index of current work step within the fork
	forkWorkTotal int    // total work steps in the fork
	forkItem      bool   // true for a per-item fork context; owns its state and never persists

	// RevisionPass marks the pass a Ruler revision opened: the Secretary's
	// drafting step and the Chancellor's reviewing step that follow a saved
	// edit are labelled a revision pass. RevisionPassStep is the index of the
	// revised step, so the label clears when that step completes — never tied
	// to exec.Data["ruler_edited"], which drafting's own success clears
	// (R2, e1146). Runtime only.
	RevisionPass     bool `gorm:"-"`
	RevisionPassStep int  `gorm:"-"`

	// repoLease is this run's blessed-branch lease, stamped by the
	// acquire_blessed_branch_lock background given and released when Run
	// unwinds. It is a POINTER deliberately: saveExecution copies the
	// execution (`snapshot := *exec`), so storing a sync.Mutex by value here
	// would copy a mutex (go vet copylocks). The mutex stays owned by the
	// guard's map; the execution holds only this pointer plus the key.
	// Runtime-only: not persisted, not a DB column.
	repoLease *repoLease `gorm:"-"`

	// Cumulative LLM usage for this execution (runtime only, not
	// persisted). It accumulates across steps AND retries — a re-run
	// adds its usage rather than resetting the totals. Written only by
	// the Run goroutine via collectStepUsage; read after Run returns.
	modelTime    time.Duration `gorm:"-"`
	inputTokens  int           `gorm:"-"`
	outputTokens int           `gorm:"-"`
	// RulerWait accumulates the time the execution spent paused in a
	// waitForZhengming (read by ritualStats). It is persisted as the
	// ritual_executions.ruler_wait column, so the total survives a process
	// restart and the abort-recovery prompt can fold a dead execution's wait
	// into the execution that recovers it. Limitation (#211): fork items run
	// in a private execution copy whose time is never folded back, so a
	// per-execution ruler-wait total is not fork-complete.
	RulerWait time.Duration `gorm:"column:ruler_wait"`
}

// repoLease is one ritual run's hold on the repository root (the blessed
// branch). Release is idempotent so a double release cannot Unlock an
// unlocked mutex; it is called exactly once by Run's unwind defer.
type repoLease struct {
	lock *sync.Mutex
	root string
	once sync.Once
}

// Release frees the lease. Safe to call more than once.
func (l *repoLease) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.lock != nil {
			l.lock.Unlock()
		}
	})
}

// forkStepStates returns a private copy of the parent's step states for a
// single fork item. The copy resets Session so each item creates its own
// minister session — sharing a *Session across concurrent items would itself
// be a data race. The copy gives every item sole ownership of its slice, so no
// goroutine in the fork path can read or write a sibling's state.
func forkStepStates(states []RitualStepState) []RitualStepState {
	out := make([]RitualStepState, len(states))
	copy(out, states)
	for i := range out {
		out[i].Session = nil
	}
	return out
}

// collectStepUsage folds the current step session's model time and token
// usage into the execution's cumulative totals. Because a step session is
// reused across retries, only the delta since the last collection is added —
// a re-run adds its own usage rather than resetting or double-counting.
func (r *RitualRunner) collectStepUsage(exec *RitualExecution) {
	if exec.CurrentStep < 0 || exec.CurrentStep >= len(exec.stepStates) {
		return
	}
	state := &exec.stepStates[exec.CurrentStep]
	sess := state.Session
	if sess == nil {
		return
	}
	modelTime, inputTokens, outputTokens := sess.totalUsage()

	exec.modelTime += modelTime - state.collectedModelTime
	exec.inputTokens += inputTokens - state.collectedInputTokens
	exec.outputTokens += outputTokens - state.collectedOutputTokens

	state.collectedModelTime = modelTime
	state.collectedInputTokens = inputTokens
	state.collectedOutputTokens = outputTokens
}

// ritualStats snapshots the execution's runtime accounting into the
// RitualStats the notification layer renders. OtherTime is the duration
// remainder after model time and ruler wait — everything else the ritual
// spent, not a tool-call measurement. It is floored at zero: a recovered
// execution carries the predecessor's folded ruler_wait, which precedes its
// own CreatedAt, so the remainder can be negative (Ruler ruling, edict 8).
func ritualStats(exec *RitualExecution, duration time.Duration) *RitualStats {
	stats := &RitualStats{
		ModelTime:    exec.modelTime.Round(time.Millisecond),
		RulerWait:    exec.RulerWait.Round(time.Millisecond),
		InputTokens:  exec.inputTokens,
		OutputTokens: exec.outputTokens,
	}
	other := (duration - stats.RulerWait - stats.ModelTime).Round(time.Millisecond)
	if other < 0 {
		other = 0
	}
	stats.OtherTime = other
	for i := range exec.stepStates {
		state := &exec.stepStates[i]
		if state.RetryCount > 0 {
			stats.StepRetries = append(stats.StepRetries, StepRetries{
				Step:  state.Name,
				Count: state.RetryCount,
			})
		}
	}
	return stats
}

// Summary renders the multi-line stats breakdown both surfaces print after
// the completion line (#186): model time, ruler wait, then the remainder
// labelled as what it is. Fork steps' model time and ruler wait are not
// captured (#211), so the remainder is deliberately "other", not "tools".
// Plain ASCII only.
func (s *RitualStats) Summary() []string {
	if s == nil {
		return nil
	}
	lines := []string{
		fmt.Sprintf("  model %s, ruler wait %s, other %s",
			s.ModelTime, s.RulerWait, s.OtherTime),
	}
	tokenLine := fmt.Sprintf("  tokens: %d in / %d out", s.InputTokens, s.OutputTokens)
	parts := make([]string, 0, len(s.StepRetries))
	for _, sr := range s.StepRetries {
		if sr.Count > 0 {
			parts = append(parts, fmt.Sprintf("%s: %d", sr.Step, sr.Count))
		}
	}
	if len(parts) > 0 {
		tokenLine += " - retries: " + strings.Join(parts, ", ")
	}
	lines = append(lines, tokenLine)
	return lines
}

// TableName returns the table name for RitualExecution
func (RitualExecution) TableName() string {
	return "ritual_executions"
}

// getLastStepOutput returns the full output of the last step that produced a message.
func getLastStepOutput(exec *RitualExecution) string {
	if out, ok := exec.Data["act_result"].(string); ok {
		return out
	}
	return ""
}

// EdictKey returns the storage.EdictKey for this execution.
func (e *RitualExecution) EdictKey() storage.EdictKey {
	return storage.EdictKey{ID: e.EdictID, Username: e.Username, Project: e.Project}
}

// ChannelID returns the streaming channel ID for this ritual's edict.
// All edicts use the "e<N>" convention matching commit message suffixes,
// including edict 1 (court infrastructure), which uses "e1". An unattributable
// edict has no number to name, so it renders through the single label helper.
func (e *RitualExecution) ChannelID() string {
	return ritualChannelID(e.EdictID)
}

// Notify sends a ritual step message, pre-filling common fields from e.
// If no notify function is set, this is a no-op.
func (e *RitualExecution) Notify(msg RitualStepMsg) {
	if e.notify != nil {
		msg.ChannelID = e.ChannelID()
		msg.RitualName = e.RitualName
		msg.ExecutionID = e.ID
		msg.EdictID = e.EdictID
		if e.forkItemLabel != "" {
			msg.ForkItem = e.forkItemLabel
			msg.TotalSteps = e.forkWorkTotal
			msg.StepIndex = e.forkWorkIndex
		} else if e.def != nil {
			msg.TotalSteps = len(e.def.Steps)
		}
		e.notify(msg)
	}
}

// markFailureNotified stamps the execution so its caller knows the terminal
// ritual_failed notification has already been sent. Run calls it on every
// path that notifies a ritual_failed (background given failure, step
// failure); the guard's catch-all in startRitual checks it to avoid the
// duplicate "🦐 Ritual <name> failed" line in the TUI (e1060).
func (e *RitualExecution) markFailureNotified() {
	e.failureNotified = true
}

// notifyAny sends an arbitrary message via the notify function.
// If no notify function is set, this is a no-op.
func (e *RitualExecution) notifyAny(msg any) {
	if e.notify != nil {
		e.notify(msg)
	}
}

// hasNotify reports whether this execution can reach a host seam. A missing
// seam means no editor can be opened, so a review must be shown through
// RitualRunner.reviewOut instead of silently skipped (R3, e1146).
func (e *RitualExecution) hasNotify() bool {
	return e.notify != nil
}

// RitualStepState tracks the state of a step within an execution
type RitualStepState struct {
	ID          uint   `gorm:"primaryKey;autoIncrement"`
	ExecutionID string `gorm:"column:execution_id;index"`
	StepIndex   int    `gorm:"column:step_index"`
	Name        string `gorm:"column:name"`
	Status      string `gorm:"column:status"` // "pending", "completed", "failed", "revised"
	SessionID   string `gorm:"column:session_id"`
	RetryCount  int    `gorm:"column:retry_count"`
	Message     string `gorm:"column:message"`

	// Runtime only (not persisted)
	Session *Session `gorm:"-"` // LLM session for multi-turn
	Output  string   `gorm:"-"` // Step output (preserved on failure)

	// usageCollected* remember how much of the session's cumulative usage
	// this step already reported into the execution totals. Step sessions
	// are reused across retries, so a re-run adds only its delta rather
	// than re-counting the whole session (runtime only, not persisted).
	collectedModelTime    time.Duration `gorm:"-"`
	collectedInputTokens  int           `gorm:"-"`
	collectedOutputTokens int           `gorm:"-"`
}

// TableName returns the table name for RitualStepState
func (RitualStepState) TableName() string {
	return "ritual_step_states"
}

// Start begins execution of a ritual
func (r *RitualRunner) Start(ctx context.Context, ritualName string, key storage.EdictKey, inputs map[string]string, notify internal.NotifyFunc) (*RitualExecution, error) {
	def := r.registry.Get(ritualName)
	// Validate required inputs
	if def == nil {
		return nil, fmt.Errorf("failed to get ritual %s", ritualName)
	}
	for name, inputDef := range def.Inputs {
		if _, ok := inputs[name]; !ok {
			if inputDef.Default != "" {
				inputs[name] = inputDef.Default
			} else if inputDef.Required {
				return nil, fmt.Errorf("required input %q not provided", name)
			}
		}
	}

	// Create execution record
	_, _, execRepoInfo := r.sessionConfig()
	exec := &RitualExecution{
		ID:          GenerateID("ritual", ritualName, fmt.Sprint(key.ID), time.Now().String()),
		RitualName:  ritualName,
		EdictID:     key.ID,
		Username:    key.Username,
		Project:     key.Project,
		CurrentStep: 0,
		State:       RitualStatePending,
		Data:        storage.JSON{"inputs": inputs},
		OwnerPID:    int64(os.Getpid()),
		def:         def,
		notify:      notify,
		repoInfo:    execRepoInfo,
	}

	// Resolve this execution's runner. Per-edict runners give each edict its
	// own container; the Court-wide runner serves system rituals and the
	// fallback when no resolver is wired (tests, direct construction).
	exec.runner = r.runner
	if r.getRunner != nil {
		if runner, err := r.getRunner(key.ID); err == nil && runner != nil {
			exec.runner = runner
		} else if err != nil {
			r.logger.Warn("failed to resolve per-edict runner; using court runner", "edict_id", key.ID, "error", err)
		}
	}

	// Check for and recover from previous aborted/paused execution
	if _, err := r.recoverFromPreviousExec(ctx, ritualName, key, def, exec); err != nil {
		return nil, err
	}

	// Initialize step states
	exec.stepStates = make([]RitualStepState, len(def.Steps))
	for i, step := range def.Steps {
		exec.stepStates[i] = RitualStepState{
			ExecutionID: exec.ID,
			StepIndex:   i,
			Name:        step.Name,
			Status:      "pending",
		}
	}

	// Save to database
	if err := r.db.Save(exec).Error; err != nil {
		return nil, fmt.Errorf("failed to create ritual execution: %w", err)
	}

	for i := range exec.stepStates {
		if err := r.db.Save(&exec.stepStates[i]).Error; err != nil {
			return nil, fmt.Errorf("failed to create step state: %w", err)
		}
	}

	if exec.RecoveryMode {
		r.logger.Info("ritual started (recovery mode)",
			"ritual", ritualName,
			"execution_id", exec.ID,
			"edict_id", key.ID,
			"from_step", exec.CurrentStep)
	} else {
		r.logger.Info("ritual started",
			"ritual", ritualName,
			"execution_id", exec.ID,
			"edict_id", key.ID)
	}

	steps := 0
	if exec.def != nil {
		steps = len(exec.def.Steps)
	}

	exec.Notify(RitualStepMsg{
		TotalSteps: steps,
		Status:     "started",
	})
	return exec, nil
}

// Run executes a ritual to completion
func (r *RitualRunner) Run(ctx context.Context, exec *RitualExecution) error {
	if exec.def == nil {
		exec.def = r.registry.Get(exec.RitualName)
		if exec.def == nil {
			err := fmt.Errorf("ritual definition not found: %s", exec.RitualName)
			r.emitEvent(exec.EdictKey(), storage.EventRitualFailed, storage.JSON{
				"ritual":       exec.RitualName,
				"execution_id": exec.ID,
				"error":        err.Error(),
			})
			return err
		}
	}

	exec.State = RitualStateRunning
	r.saveExecution(exec)

	// Terminal-state stamp: a long-running ritual that finishes at T must not
	// be considered idle until T+timeout, so refresh the edict runner's
	// last-used time when the ritual unwinds.
	if r.onRitualDone != nil && exec.EdictID > 1 {
		defer r.onRitualDone(exec.EdictID)
	}

	// The blessed-branch lease is released when the run unwinds, whatever the
	// outcome. Registered before background handling: the acquire step runs
	// inside that loop, and an early return from a later background given must
	// not leak the lease. Reads exec.repoLease at unwind time, so it is correct
	// whether the lease is stamped before or after this defer is registered.
	//
	// Deliberately NOT gated on exec.EdictID > 1 the way onRitualDone is:
	// release unconditionally when a lease exists — a leaked lease wedges every
	// subsequent merge. A PAUSED ritual keeps the lease (the ruling is
	// whole-run): the forge is mid-resolution and its worktree must not be
	// rebased under it.
	defer func() {
		if exec.repoLease != nil {
			exec.repoLease.Release()
			exec.repoLease = nil
		}
	}()

	// Emit ritual_started Tian event
	execKey := exec.EdictKey()
	r.emitEvent(execKey, storage.EventRitualStarted, storage.JSON{
		"ritual":       exec.RitualName,
		"execution_id": exec.ID,
	})

	// Abort up front if the edict is already sealed or cancelled: background
	// given steps and every step below would only waste work on a dead edict.
	// This runs before background handling (it used to run per-step, after
	// background steps had already fired).
	//
	// The merge-worktree ritual is the one exception: it runs *because* the
	// edict was just sealed, so a sealed status is its normal precondition.
	if exec.EdictID != 0 {
		sealService := storage.NewSealService(r.db)
		if status, err := sealService.GetEdictStatus(execKey); err == nil {
			if exec.RitualName != mergeWorktreeRitual && (status == storage.EdictSealed || status == storage.EdictCancelled) {
				r.logger.Info("aborting ritual: edict state changed",
					"ritual", exec.RitualName,
					"edict_id", exec.EdictID,
					"edict_status", status)
				exec.State = RitualStateAborted
				r.saveExecution(exec)
				return fmt.Errorf("ritual aborted: edict %d is %s", exec.EdictID, status)
			}
			if status == storage.EdictDraft && exec.RitualName != draftingRitual && exec.RitualName != printEdictRitual {
				r.logger.Info("aborting ritual: edict is still a draft",
					"ritual", exec.RitualName,
					"edict_id", exec.EdictID,
					"edict_status", status)
				exec.State = RitualStateAborted
				r.saveExecution(exec)
				return fmt.Errorf("ritual aborted: edict %d is %s (only %s is allowed before ruler intent approval)", exec.EdictID, status, draftingRitual)
			}
		}
	}

	// === BACKGROUND ===
	for _, raw := range exec.def.Background {
		entry, err := r.resolveStepDef(raw)
		if err != nil {
			exec.State = RitualStateFailed
			r.saveExecution(exec)
			exec.Notify(RitualStepMsg{
				StepName: raw,
				Status:   "ritual_failed",
				Message:  describeFailure(err, ctx),
			})
			exec.markFailureNotified()
			r.emitEvent(execKey, storage.EventRitualFailed, storage.JSON{
				"ritual":       exec.RitualName,
				"execution_id": exec.ID,
				"step":         raw,
				"error":        describeFailure(err, ctx),
			})
			return fmt.Errorf("background given %q failed: %w", raw, err)
		}
		callID := GenerateID("ritualcmd", exec.ID, entry.Key, raw)
		exec.notifyAny(runners.ToolCallScheduledMsg{
			ChannelID: exec.ChannelID(),
			CallID:    callID,
			ToolName:  entry.Key,
			Input:     raw,
			Formatted: raw,
		})
		result, err := r.runGivenStep(ctx, exec, entry)
		if err != nil {
			// A ruler interrupt is benign here: the session layer already sent
			// StreamInterruptedMsg, which surfaces as 🛑 ABORTED in the TUI, so
			// skip the ritual_failed notification. Any other cancellation (a
			// sandbox death, a flatline reap, resource starvation) is a real
			// failure and must fall through to the labeled failure path below —
			// translating it to "cancelled by ruler" is what hid the e1010 bug.
			if isRulerInterrupt(err, ctx) {
				exec.State = RitualStateAborted
				r.saveExecution(exec)
				return withContextCause(fmt.Errorf("background given %q failed: %w", raw, err), ctx)
			}
			exec.State = RitualStateFailed
			r.saveExecution(exec)
			exec.notifyAny(runners.ToolCallErrorMsg{
				ChannelID: exec.ChannelID(),
				CallID:    callID,
				ToolName:  entry.Key,
				Input:     raw,
				Error:     err.Error(),
				Formatted: raw,
			})
			exec.Notify(RitualStepMsg{
				StepName: entry.Key,
				Status:   "ritual_failed",
				Message:  describeFailure(err, ctx),
			})
			exec.markFailureNotified()
			r.emitEvent(execKey, storage.EventRitualFailed, storage.JSON{
				"ritual":       exec.RitualName,
				"execution_id": exec.ID,
				"step":         entry.Key,
				"error":        describeFailure(err, ctx),
			})
			return withContextCause(fmt.Errorf("background given %q failed: %w", raw, err), ctx)
		}
		success := runners.ToolCallSuccessMsg{
			ChannelID: exec.ChannelID(),
			CallID:    callID,
			ToolName:  entry.Key,
			Input:     raw,
			Formatted: raw,
		}
		stored := result
		if de, ok := result.(displayEnvelope); ok {
			success.Result = formatMarkdownResult(de.Markdown)
			stored = de.Data
		}
		exec.notifyAny(success)
		storeGivenResult(exec, entry.Key, stored)
	}

	for exec.CurrentStep < len(exec.def.Steps) {
		select {
		case <-ctx.Done():
			// The between-steps boundary: the context was cancelled while no
			// step was running. Attach the cancellation's cause so the recorded
			// outcome names the mechanism. Only a ruler interrupt logs the
			// "aborted by user" line; a court abort (flatline reap, edict-state
			// change) is already recorded by its own abort path.
			exec.State = RitualStateAborted
			r.saveExecution(exec)
			cause := context.Cause(ctx)
			if isCourtAbortCause(cause) {
				r.logger.Info("ritual aborted",
					"ritual", exec.RitualName,
					"execution_id", exec.ID,
					"reason", cause.Error())
			} else {
				exec.Notify(RitualStepMsg{
					Status:  "ritual_aborted",
					Message: "aborted by user",
				})
			}
			return withContextCause(ctx.Err(), ctx)
		default:
		}

		// Check if paused between steps (CTRL-C when no step is running).
		if err := r.waitIfPaused(ctx, exec.ChannelID()); err != nil {
			exec.State = RitualStateAborted
			r.saveExecution(exec)
			return withContextCause(ctx.Err(), ctx)
		}
		r.clearPause(exec.ChannelID())

		step := exec.def.Steps[exec.CurrentStep]
		result, err := r.executeStep(ctx, exec, step)
		// Fold this step session's LLM usage into the execution totals
		// whether the step succeeded or failed — a failed attempt spent
		// real model time and tokens, and a retry adds only its delta.
		r.collectStepUsage(exec)
		if err != nil {
			err = withContextCause(err, ctx)
			// A Ruler revision at the intent gate is a decision, not a failure:
			// the step is recorded as revised (never "failed"), the ledger gets
			// ruler_revised_intent instead of step_failed, and the loop's return
			// to drafting is labelled a revision pass. Everything else about the
			// path — retry accounting, the goto, report_failure at exhaustion —
			// is unchanged.
			rev := rulerRevision(err)
			status := "failed"
			stepNotice := describeFailure(err, ctx)
			if rev != nil {
				// A Ruler decision reads as one, never as a failure line.
				status = "revised"
				stepNotice = RulerRevisionNotice(rev)
				exec.RevisionPass = true
				exec.RevisionPassStep = exec.CurrentStep
			} else {
				// A genuine failure ends the revision pass it interrupted: the
				// loop may still goto back to drafting, but it is no longer the
				// pass the Ruler's revision opened.
				exec.RevisionPass = false
			}
			exec.stepStates[exec.CurrentStep].Status = status
			exec.stepStates[exec.CurrentStep].Message = err.Error()
			exec.stepStates[exec.CurrentStep].Output = result

			// Publish the failure into template data so a conditional act (the
			// merge-worktree `resolving` step) can render {{ .error }}. Prefer
			// the step's captured output, which carries git's message; fall
			// back to the error itself.
			if exec.Data == nil {
				exec.Data = storage.JSON{}
			}
			if result != "" {
				exec.Data["error"] = result
			} else {
				exec.Data["error"] = err.Error()
			}

			// A ruler interrupt is benign: the session layer already sent
			// StreamInterruptedMsg, which surfaces as 🛑 ABORTED in the TUI.
			// Any other cancellation is a genuine failure and must run on to
			// the labeled failure path — the old test (ctx.Err() != nil) treated
			// a sandbox death or a reap as a silent ruler abort.
			if ctx.Err() != nil && isRulerInterrupt(err, ctx) {
				exec.State = RitualStateAborted
				r.saveExecution(exec)
				return err
			}

			// A court abort (flatline reap / edict state change) already recorded
			// its own ritual_aborted event; unwinding quietly avoids a second,
			// misleading failure for the same decision.
			if cause := contextCause(err, ctx); isCourtAbortCause(cause) {
				exec.State = RitualStateAborted
				r.saveExecution(exec)
				return err
			}

			// Ritual was paused for ruler interjection and resumed via
			// :continue. Re-run the current step from scratch.
			if errors.Is(err, ErrRitualPaused) {
				exec.stepStates[exec.CurrentStep].Status = "pending"
				exec.stepStates[exec.CurrentStep].Message = ""
				continue
			}

			exec.Notify(RitualStepMsg{
				StepName:  step.Name,
				StepIndex: exec.CurrentStep,
				Status:    status,
				Message:   stepNotice,
			})

			if rev != nil {
				// A Ruler decision: record it as such, never as a step failure.
				r.emitEvent(execKey, storage.EventRulerRevisedIntent, storage.JSON{
					"ritual":       exec.RitualName,
					"execution_id": exec.ID,
					"step":         step.Name,
					"step_index":   exec.CurrentStep,
					"bytes":        rev.Bytes,
					"message":      RulerRevisionNotice(rev),
				})
			} else {
				// Emit step_failed Tian event
				r.emitEvent(execKey, storage.EventStepFailed, storage.JSON{
					"ritual":       exec.RitualName,
					"execution_id": exec.ID,
					"step":         step.Name,
					"step_index":   exec.CurrentStep,
					"error":        err.Error(),
				})
			}

			// Handle failure action
			if !r.handleFailure(ctx, exec, step, err) {
				// The loop is over, so the revision pass it may have been
				// running is over too.
				exec.RevisionPass = false
				exec.State = RitualStateFailed
				r.saveExecution(exec)
				exec.Notify(RitualStepMsg{
					StepName:  step.Name,
					StepIndex: exec.CurrentStep,
					Status:    "ritual_failed",
					Message:   describeFailure(err, ctx),
				})
				exec.markFailureNotified()
				// Emit ritual_failed Tian event
				lastStepOutput := getLastStepOutput(exec)
				r.emitEvent(execKey, storage.EventRitualFailed, storage.JSON{
					"ritual":           exec.RitualName,
					"execution_id":     exec.ID,
					"step":             step.Name,
					"error":            describeFailure(err, ctx),
					"last_step_output": lastStepOutput,
				})
				return err
			}
			continue
		}

		// Fork steps send their own "completed" notification with a summary,
		// so skip the duplicate here.
		if step.Fork == nil {
			exec.Notify(RitualStepMsg{
				StepName:  step.Name,
				StepIndex: exec.CurrentStep,
				Status:    "completed",
			})
		}
		// Emit step_completed Tian event
		r.emitEvent(execKey, storage.EventStepCompleted, storage.JSON{
			"ritual":       exec.RitualName,
			"execution_id": exec.ID,
			"step":         step.Name,
			"step_index":   exec.CurrentStep,
		})

		// Update step state
		exec.stepStates[exec.CurrentStep].Status = "completed"
		exec.stepStates[exec.CurrentStep].Message = result

		// The revision pass ends when the step whose Ruler revision opened it
		// completes: from then on the loop is ordinary again (the next gate has
		// been raised, or the pass moves on), so the label must not linger.
		if exec.RevisionPass && exec.CurrentStep == exec.RevisionPassStep {
			exec.RevisionPass = false
		}

		// A successful attempt clears any stale failure so a later conditional
		// act cannot render a previous attempt's error. The Ruler-edit flag is
		// one-shot in the same place: once a drafting step has run against the
		// Ruler's text, a later Chancellor-triggered revision must not render
		// the "preserve the Ruler's words" branch (R2, e1146).
		if exec.Data != nil {
			delete(exec.Data, "error")
			delete(exec.Data, "ruler_edited")
		}

		// Move to next step (considering dependencies)
		exec.CurrentStep++
		r.saveExecution(exec)
	}

	// === RITUAL-LEVEL THEN ===
	for _, raw := range exec.def.Then {
		entry, err := r.resolveStepDef(raw)
		if err != nil {
			r.logger.Warn("ritual-level then failed to resolve", "raw", raw, "error", err)
			continue
		}
		callID := GenerateID("ritualcmd", exec.ID, entry.Key, raw)
		exec.notifyAny(runners.ToolCallScheduledMsg{
			ChannelID: exec.ChannelID(),
			CallID:    callID,
			ToolName:  entry.Key,
			Input:     raw,
			Formatted: raw,
		})
		if err := r.runThenStep(ctx, exec, entry); errors.Is(err, ErrZhengmingPending) {
			requestID, ok := exec.Data["pending_zhengming"].(string)
			if !ok || requestID == "" {
				r.logger.Error("zhengming pending but no request_id in execution data")
				continue
			}
			answer, waitErr := r.waitForZhengming(ctx, exec, requestID)
			if waitErr != nil {
				r.logger.Warn("ritual-level then zhengming wait failed", "raw", raw, "error", waitErr)
				continue
			}
			if answer.Answer == tools.AnswerReject {
				r.logger.Warn("ritual-level then zhengming rejected", "raw", raw)
				continue
			}
		} else if err != nil {
			if rev := rulerRevision(err); rev != nil {
				// A Ruler decision is not a failed call, wherever the gate sits
				// in the ritual: settle the 📋 line with the ✎ notice.
				exec.notifyAny(RulerRevisionMsg{
					ChannelID: exec.ChannelID(),
					CallID:    callID,
					Message:   RulerRevisionNotice(rev),
				})
				exec.RevisionPass = true
				exec.RevisionPassStep = exec.CurrentStep
				continue
			}
			exec.notifyAny(runners.ToolCallErrorMsg{
				ChannelID: exec.ChannelID(),
				CallID:    callID,
				ToolName:  entry.Key,
				Input:     raw,
				Error:     err.Error(),
				Formatted: raw,
			})
			r.logger.Warn("ritual-level then step failed", "raw", raw, "error", err)
			continue
		}
		exec.notifyAny(runners.ToolCallSuccessMsg{
			ChannelID: exec.ChannelID(),
			CallID:    callID,
			ToolName:  entry.Key,
			Input:     raw,
			Result:    "",
			Formatted: raw,
		})
	}

	exec.State = RitualStateCompleted
	r.saveExecution(exec)

	// Retire any abort prompts this completed run superseded before the
	// completion event fans out, so the pending row is already gone when the
	// completed chain is evaluated (e1010).
	if r.onRitualCompleted != nil {
		r.onRitualCompleted()
	}

	duration := time.Since(exec.CreatedAt).Round(time.Millisecond)

	stats := ritualStats(exec, duration)

	exec.Notify(RitualStepMsg{
		StepIndex: len(exec.def.Steps),
		Status:    "ritual_completed",
		Message:   duration.String(),
		Stats:     stats,
	})
	// Emit ritual_completed Tian event
	lastStepOutput := getLastStepOutput(exec)
	r.emitEvent(execKey, storage.EventRitualCompleted, storage.JSON{
		"ritual":           exec.RitualName,
		"execution_id":     exec.ID,
		"last_step_output": lastStepOutput,
		"duration":         duration.String(),
		"stats":            stats,
	})

	r.logger.Info("ritual completed",
		"ritual", exec.RitualName,
		"execution_id", exec.ID,
		"edict_id", exec.EdictID,
		"duration", duration,
		"stats", stats)

	return nil
}

// resolveOnFailure returns the step's on_failure or the ritual-level default
func (step *RitualStep) resolveOnFailure(def *RitualDef) string {
	if step.OnFailure != "" {
		return step.OnFailure
	}
	return def.OnFailure
}

// resolveMaxRetries returns the step's max_retries or the ritual-level default
func (step *RitualStep) resolveMaxRetries(def *RitualDef) int {
	if step.MaxRetries > 0 {
		return step.MaxRetries
	}
	if def.MaxRetries > 0 {
		return def.MaxRetries
	}
	return 0
}

// executeStep runs a single ritual step using the Given → Act → Then model
func (r *RitualRunner) executeStep(ctx context.Context, exec *RitualExecution, step RitualStep) (string, error) {
	execKey := exec.EdictKey()

	// === GIVEN === (runs before fork check so fork steps can load data into exec.Data)
	if len(step.Given) > 0 {
		for _, raw := range step.Given {
			entry, err := r.resolveStepDef(raw)
			if err != nil {
				return "", fmt.Errorf("given %q failed: %w", raw, err)
			}
			callID := GenerateID("ritualcmd", exec.ID, entry.Key, raw)
			exec.notifyAny(runners.ToolCallScheduledMsg{
				ChannelID: exec.ChannelID(),
				CallID:    callID,
				ToolName:  entry.Key,
				Input:     raw,
				Formatted: raw,
			})
			result, err := r.runGivenStep(ctx, exec, entry)
			if err != nil {
				// The TUI shows `Formatted` in the chat line, so the raw given
				// (which can be a whole heredoc) is elided there; Input keeps
				// the full text for the raw history and the returned error.
				exec.notifyAny(runners.ToolCallErrorMsg{
					ChannelID: exec.ChannelID(),
					CallID:    callID,
					ToolName:  entry.Key,
					Input:     raw,
					Error:     err.Error(),
					Formatted: elide(raw, 60),
				})
				return "", fmt.Errorf("given %q failed: %w", raw, err)
			}
			success := runners.ToolCallSuccessMsg{
				ChannelID: exec.ChannelID(),
				CallID:    callID,
				ToolName:  entry.Key,
				Input:     raw,
				Formatted: raw,
			}
			stored := result
			if de, ok := result.(displayEnvelope); ok {
				success.Result = formatMarkdownResult(de.Markdown)
				stored = de.Data
			}
			exec.notifyAny(success)
			storeGivenResult(exec, entry.Key, stored)
		}
	}

	// Check if this is a fork step
	if step.Fork != nil {
		return r.executeForkStep(ctx, exec, step)
	}

	// Edict status is checked once, at the top of the ritual (before
	// background handling), so a mid-run seal/cancel is caught there rather
	// than re-queried on every step. The ticker-path stale-ritual sweep covers
	// an edict that changes state while a long ritual is in flight.

	r.saveExecution(exec)

	r.logger.Debug("executing ritual step",
		"ritual", exec.RitualName,
		"step", step.Name,
		"minister", step.Minister)

	exec.Notify(RitualStepMsg{
		StepName:     step.Name,
		MinisterID:   step.Minister,
		StepIndex:    exec.CurrentStep,
		Status:       "started",
		RevisionPass: exec.RevisionPass,
	})
	// Emit step_started Tian event
	r.emitEvent(execKey, storage.EventStepStarted, storage.JSON{
		"ritual":       exec.RitualName,
		"execution_id": exec.ID,
		"step":         step.Name,
		"step_index":   exec.CurrentStep,
	})

	// === ACT ===
	actResult, err := r.executeMinisterStep(ctx, exec, step)
	if err != nil {
		return actResult, err
	}
	if exec.Data == nil {
		r.logger.Debug("exec.Data is nil")
		exec.Data = storage.JSON{}
	}
	r.logger.Debug("act_result", "act_result", actResult[:min(60, len(actResult))])
	exec.Data["act_result"] = actResult
	exec.Data[step.Name] = actResult

	// === THEN ===
	for _, raw := range step.Then {
		entry, err := r.resolveStepDef(raw)
		if err != nil {
			return actResult, fmt.Errorf("then %q failed: %w", raw, err)
		}
		callID := GenerateID("ritualcmd", exec.ID, entry.Key, raw)
		exec.notifyAny(runners.ToolCallScheduledMsg{
			ChannelID: exec.ChannelID(),
			CallID:    callID,
			ToolName:  entry.Key,
			Input:     raw,
			Formatted: raw,
		})
		if err := r.runThenStep(ctx, exec, entry); errors.Is(err, ErrZhengmingPending) {
			// Block until the ruler answers the zhengming
			requestID, ok := exec.Data["pending_zhengming"].(string)
			if !ok || requestID == "" {
				r.logger.Error("zhengming pending but no request_id in execution data")
				continue
			}
			answer, waitErr := r.waitForZhengming(ctx, exec, requestID)
			if waitErr != nil {
				return actResult, fmt.Errorf("then %q zhengming wait failed: %w", raw, waitErr)
			}
			if answer.Answer == tools.AnswerReject {
				return actResult, fmt.Errorf("then %q zhengming rejected by ruler", raw)
			}
		} else if err != nil {
			if rev := rulerRevision(err); rev != nil {
				// The call did not fail: the Ruler decided. Settle the 📋 line
				// with the ✎ revision notice and emit no ToolCallErrorMsg.
				exec.notifyAny(RulerRevisionMsg{
					ChannelID: exec.ChannelID(),
					CallID:    callID,
					Message:   RulerRevisionNotice(rev),
				})
				return "", err
			}
			exec.notifyAny(runners.ToolCallErrorMsg{
				ChannelID: exec.ChannelID(),
				CallID:    callID,
				ToolName:  entry.Key,
				Input:     raw,
				Error:     err.Error(),
				Formatted: raw,
			})
			return actResult, err
		}
		exec.notifyAny(runners.ToolCallSuccessMsg{
			ChannelID: exec.ChannelID(),
			CallID:    callID,
			ToolName:  entry.Key,
			Input:     raw,
			Result:    "",
			Formatted: raw,
		})
	}

	// === OUT ===
	if step.Out != "" {
		out := r.expandTemplate(step.Out, exec)
		exec.Notify(RitualStepMsg{
			StepName:  step.Name,
			StepIndex: exec.CurrentStep,
			Status:    "info",
			Message:   out,
		})
	}

	return actResult, nil
}

// ForkResult holds the result of a single fork item execution
type ForkResult struct {
	Item     interface{}
	Output   string
	Error    error
	_unitIdx int // internal: index in workUnits list for DAG tracking
}

// executeForkStep executes a fork/join parallel step
func (r *RitualRunner) executeForkStep(ctx context.Context, exec *RitualExecution, step RitualStep) (string, error) {
	execKey := exec.EdictKey()
	r.saveExecution(exec)

	r.logger.Info("executing fork step",
		"ritual", exec.RitualName,
		"step", step.Name,
		"over", step.Fork.Over)

	// Notify: fork started
	exec.Notify(RitualStepMsg{
		StepName:  step.Name,
		StepIndex: exec.CurrentStep,
		Status:    "started",
		Message:   fmt.Sprintf("fork over %s", step.Fork.Over),
	})

	// Emit step_started Tian event
	r.emitEvent(execKey, storage.EventStepStarted, storage.JSON{
		"ritual":       exec.RitualName,
		"execution_id": exec.ID,
		"step":         step.Name,
		"step_index":   exec.CurrentStep,
		"fork":         true,
	})

	// Get the work units to iterate over
	workUnits, err := r.getForkWorkUnits(exec, step.Fork.Over)
	if err != nil {
		return "", fmt.Errorf("failed to get fork work units: %w", err)
	}

	// Apply limit if specified
	limit := 0
	if step.Fork.Limit != "" {
		limitStr := r.expandTemplate(step.Fork.Limit, exec)
		if limitStr != "" {
			limit, _ = strconv.Atoi(limitStr)
		}
	}
	if limit > 0 && len(workUnits) > limit {
		workUnits = workUnits[:limit]
	}

	r.logger.Info("fork work units",
		"total", len(workUnits),
		"limit", limit,
		"batch_size", step.Fork.BatchSize)

	// Determine execution mode based on BatchSize:
	// BatchSize==0 → default parallel (5 workers)
	// BatchSize==1 → sequential (topological order for DAG items)
	// BatchSize>1 → parallel with specified batch size
	batchSize := step.Fork.BatchSize
	if batchSize == 0 {
		batchSize = 5 // default batch size
	}
	results, err := r.executeForkDAG(ctx, exec, step, workUnits, batchSize)
	if err != nil {
		return "", err
	}

	// Store fork results in execution context
	forkOut := []ForkResult{}
	forkErr := []ForkResult{}
	for _, res := range results {
		if res.Error != nil {
			forkErr = append(forkErr, res)
		} else {
			forkOut = append(forkOut, res)
		}
	}

	if exec.Data == nil {
		exec.Data = storage.JSON{}
	}
	exec.Data["fork"] = map[string]interface{}{
		"out": forkOut,
		"err": forkErr,
	}

	// Build summary result
	summary := fmt.Sprintf("Fork completed: %d successful, %d failed", len(forkOut), len(forkErr))

	// Notify: fork completed
	exec.Notify(RitualStepMsg{
		StepName:  step.Name,
		StepIndex: exec.CurrentStep,
		Status:    "completed",
		Message:   summary,
	})

	// Emit step_completed Tian event
	r.emitEvent(execKey, storage.EventStepCompleted, storage.JSON{
		"ritual":       exec.RitualName,
		"execution_id": exec.ID,
		"step":         step.Name,
		"step_index":   exec.CurrentStep,
		"fork":         true,
		"success":      len(forkOut),
		"failed":       len(forkErr),
	})

	return summary, nil
}

// getForkWorkUnits retrieves the work units from execution context
func (r *RitualRunner) getForkWorkUnits(exec *RitualExecution, over string) ([]interface{}, error) {
	var keys []string
	if exec.Data != nil {
		for k := range exec.Data {
			keys = append(keys, k)
		}
	}
	r.logger.Debug("resolving fork work units",
		"ritual", exec.RitualName,
		"step_index", exec.CurrentStep,
		"over", over,
		"data_keys", keys)

	// Look directly in exec.Data
	if exec.Data != nil {
		if val, ok := exec.Data[over]; ok {
			r.logger.Debug("found fork work units in exec.Data",
				"ritual", exec.RitualName,
				"over", over,
				"type", fmt.Sprintf("%T", val))
			return r.toInterfaceSlice(val)
		}
		// Also check step_results
		if stepResults, ok := exec.Data["step_results"].(map[string]interface{}); ok {
			if val, ok := stepResults[over]; ok {
				r.logger.Debug("found fork work units in step_results",
					"ritual", exec.RitualName,
					"over", over,
					"type", fmt.Sprintf("%T", val))
				return r.toInterfaceSlice(val)
			}
		}
	}
	r.logger.Warn("fork work units key not found in context",
		"ritual", exec.RitualName,
		"over", over,
		"data_keys", keys)
	return nil, fmt.Errorf("work units key %q not found in context", over)
}

// toInterfaceSlice converts various slice types to []interface{}
func (r *RitualRunner) toInterfaceSlice(val interface{}) ([]interface{}, error) {
	switch v := val.(type) {
	case []interface{}:
		r.logger.Debug("converted work units from []interface{}",
			"count", len(v))
		return v, nil
	case []map[string]interface{}:
		result := make([]interface{}, len(v))
		for i, m := range v {
			result[i] = m
		}
		r.logger.Debug("converted work units from []map[string]interface{}",
			"count", len(result))
		return result, nil
	case string:
		// A bash given step returns its stdout as a string, and a minister
		// act returns Result.Output (also a string). Forking over one of
		// these is the `!find ... | fork` idiom, so strings must decompose.
		return r.stringToWorkUnits(v)
	default:
		r.logger.Debug("converting work units via JSON",
			"type", fmt.Sprintf("%T", val))
		// Try to convert via JSON marshaling
		data, err := json.Marshal(val)
		if err != nil {
			return nil, fmt.Errorf("cannot convert work units: %w", err)
		}
		var result []interface{}
		if err := json.Unmarshal(data, &result); err != nil {
			return nil, fmt.Errorf("cannot unmarshal work units: %w", err)
		}
		r.logger.Debug("converted work units via JSON",
			"count", len(result))
		return result, nil
	}
}

// stringToWorkUnits decomposes a string work-unit set. JSON arrays are tried
// first so that minister output shaped like fix-lint's
// [{"file": ..., "errors": [...]}] keeps its keys; anything else falls back to
// xargs-style tokenization. Newline-separated input (from `find`) is the
// documented, space-safe feeding convention, and whitespace splitting matches
// POSIX xargs — the loose split is intentional.
func (r *RitualRunner) stringToWorkUnits(s string) ([]interface{}, error) {
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "[") {
		var decoded []interface{}
		if err := json.Unmarshal([]byte(trimmed), &decoded); err == nil {
			r.logger.Debug("converted work units from JSON-array string",
				"count", len(decoded))
			return decoded, nil
		}
	}
	tokens := splitXargsArgs(s)
	result := make([]interface{}, len(tokens))
	for i, tok := range tokens {
		result[i] = tok
	}
	r.logger.Debug("converted work units from xargs-style string",
		"count", len(result))
	return result, nil
}

// splitXargsArgs tokenizes s the way POSIX xargs does by default: items are
// separated by blanks (space, tab, newline); single and double quotes group
// runs of characters including blanks; a backslash escapes the next character
// (including a newline, giving line continuation); consecutive blanks collapse
// and leading/trailing blanks are skipped. Empty input yields no tokens.
func splitXargsArgs(s string) []string {
	var tokens []string
	var cur strings.Builder
	inToken := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			i++
			// A backslash-newline is a line continuation: the newline is
			// consumed, joining the two runs into one token.
			if s[i] != '\n' {
				cur.WriteByte(s[i])
			}
			inToken = true
		case c == '\'':
			inToken = true
			i++
			for i < len(s) && s[i] != '\'' {
				cur.WriteByte(s[i])
				i++
			}
		case c == '"':
			inToken = true
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				cur.WriteByte(s[i])
				i++
			}
		case c == ' ' || c == '\t' || c == '\n':
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

// executeForkDAG executes work units respecting dependency ordering by driving
// the shared dagEngine. Items with no dependencies are immediately ready;
// items with dependencies wait until all their deps are done (as recorded in
// the DB via "record the ling completed"). Concurrency is bounded by batchSize.
func (r *RitualRunner) executeForkDAG(ctx context.Context, exec *RitualExecution, step RitualStep, workUnits []interface{}, batchSize int) ([]ForkResult, error) {
	units := buildDependencyMap(workUnits)

	if len(units) == 0 {
		r.logger.Debug("fork DAG has no work units", "ritual", exec.RitualName, "step", step.Name)
		return nil, nil
	}

	// Build a set of IDs for quick lookup when seeding completed lings from DB.
	idSet := make(map[string]bool, len(units))
	for _, u := range units {
		idSet[u.ID] = true
		r.logger.Debug("fork DAG unit",
			"ritual", exec.RitualName,
			"step", step.Name,
			"unit_id", u.ID,
			"dependencies", u.DepIDs)
	}

	var mu sync.Mutex
	results := make([]ForkResult, 0, len(units))

	engine := &dagEngine{
		units:     units,
		batchSize: batchSize,
		name:      "fork",
		seedDone: func(done map[string]bool) {
			doneBefore := len(done)
			r.queryDoneLings(exec, idSet, done)
			r.logger.Debug("fork DAG seeded done lings from DB",
				"ritual", exec.RitualName,
				"step", step.Name,
				"already_done", len(done)-doneBefore,
				"total_units", len(units))
		},
		refresh: func(done map[string]bool) {
			r.queryDoneLings(exec, idSet, done)
		},
		run: func(ctx context.Context, u dagUnit) error {
			r.markLingInProgress(exec, u)
			res := r.executeForkItem(ctx, exec, step, u.Item, u.Index, len(units))
			res._unitIdx = u.Index
			mu.Lock()
			results = append(results, res)
			mu.Unlock()
			errStr := ""
			if res.Error != nil {
				errStr = res.Error.Error()
			}
			r.logger.Debug("fork DAG unit finished",
				"ritual", exec.RitualName,
				"step", step.Name,
				"unit_id", u.ID,
				"unit_index", u.Index,
				"error", errStr)
			return res.Error
		},
	}

	if _, err := engine.execute(ctx); err != nil {
		return results, err
	}
	return results, nil
}

// queryDoneLings queries the DB for lings associated with this execution
// that have status "done", and populates the done map.
func (r *RitualRunner) queryDoneLings(exec *RitualExecution, idSet map[string]bool, done map[string]bool) {
	if exec.EdictID == 0 || r.db == nil {
		return
	}
	key := exec.EdictKey()
	var lings []storage.Ling
	if err := r.db.Where("edict_id = ? AND username = ? AND project = ? AND status = ?",
		key.ID, key.Username, key.Project, storage.LingDone).
		Find(&lings).Error; err != nil {
		return
	}
	for _, l := range lings {
		if idSet[l.LingID] {
			done[l.LingID] = true
		}
	}
}

// markLingInProgress updates the ling status to in_progress when the
// DAG executor dispatches it. This is a lifecycle transition owned by
// the executor for scheduling purposes.
func (r *RitualRunner) markLingInProgress(exec *RitualExecution, unit dagUnit) {
	if exec.EdictID == 0 || r.db == nil {
		return
	}
	// Skip auto-generated IDs (non-ling items)
	if strings.HasPrefix(unit.ID, "_fork_") {
		return
	}
	key := exec.EdictKey()
	r.db.Model(&storage.Ling{}).
		Where("ling_id = ? AND username = ? AND project = ? AND status = ?",
			unit.ID, key.Username, key.Project, storage.LingPending).
		Update("status", storage.LingInProgress)
}

// executeForkItem executes a single fork item
func (r *RitualRunner) executeForkItem(ctx context.Context, exec *RitualExecution, step RitualStep, item interface{}, itemIndex, totalItems int) ForkResult {
	itemID := ""
	if m, ok := item.(map[string]interface{}); ok {
		if id, ok := m["ling_id"].(string); ok {
			itemID = id
		}
	}
	r.logger.Debug("fork item starting",
		"ritual", exec.RitualName,
		"step", step.Name,
		"item_id", itemID,
		"item_index", itemIndex,
		"total_items", totalItems)

	// Create a fork-specific execution context. Each item gets its own copy of
	// Data and stepStates so no goroutine in the fork path shares mutable state
	// with the parent or with a sibling item. Data values are still shallow-copied
	// (matching the previous behaviour); only the map itself is per-item.
	forkExec := &RitualExecution{
		ID:            exec.ID,
		RitualName:    exec.RitualName,
		EdictID:       exec.EdictID,
		Username:      exec.Username,
		Project:       exec.Project,
		Data:          storage.JSON{},
		def:           exec.def,
		stepStates:    forkStepStates(exec.stepStates),
		notify:        exec.notify,
		CurrentStep:   exec.CurrentStep,
		forkItemLabel: fmt.Sprintf("%d/%d", itemIndex+1, totalItems),
		forkItem:      true,
		runner:        exec.runner,
		repoInfo:      exec.repoInfo,
	}

	// Copy existing context
	if exec.Data != nil {
		forkExec.Data = storage.JSON{}
		for k, v := range exec.Data {
			forkExec.Data[k] = v
		}
	}

	// Add .item to the context
	if forkExec.Data == nil {
		forkExec.Data = storage.JSON{}
	}
	forkExec.Data["item"] = item

	result := ForkResult{Item: item}

	// Execute each work step
	for i, workStep := range step.Work {
		// Track position within the fork's work list so Notify can override
		// StepIndex/TotalSteps to reflect the fork item context.
		forkExec.forkWorkIndex = i
		forkExec.forkWorkTotal = len(step.Work)

		// Execute the work step
		output, err := r.executeStep(ctx, forkExec, workStep)

		if err != nil {
			result.Error = err
			result.Output = output
			r.logger.Warn("fork item failed",
				"item", item,
				"step", workStep.Name,
				"error", err)
			break
		}
		result.Output = output
	}

	errStr := ""
	if result.Error != nil {
		errStr = result.Error.Error()
	}
	r.logger.Debug("fork item completed",
		"ritual", exec.RitualName,
		"step", step.Name,
		"item_id", itemID,
		"item_index", itemIndex,
		"total_items", totalItems,
		"error", errStr)

	return result
}

// executeMinisterStep invokes a minister for a task, reusing the session on
// retry so the LLM retains its full conversation history (tool calls, edits,
// reasoning) from the previous attempt.
func (r *RitualRunner) executeMinisterStep(ctx context.Context, exec *RitualExecution, step RitualStep) (string, error) {
	actTemplate := step.Act
	if actTemplate == "" {
		actTemplate = step.Task
	}
	act := r.expandTemplate(actTemplate, exec)

	// Skip minister call when act is empty. Trim first: a template block that
	// renders only whitespace (e.g. a `|` literal block whose sole content is a
	// newline) must be a no-op, not a spurious minister turn.
	if strings.TrimSpace(act) == "" {
		return "", nil
	}

	minister := r.getMinister(step.Minister)
	if minister == nil {
		return "", fmt.Errorf("minister not found: %s", step.Minister)
	}

	// Forward all messages to the TUI via the ritual's notify
	baseNotify := func(msg any) {
		if exec.notify == nil {
			return
		}
		switch m := msg.(type) {
		case RitualStepMsg:
			exec.Notify(m)
		case StreamChunkMsg:
			m.ChannelID = exec.ChannelID()
			exec.notify(m)
		default:
			exec.notify(msg)
		}
	}

	// Idle timeout: the step is aborted if the minister produces no output
	// for idleTimeout. The timer resets on every notification (stream chunks,
	// tool calls, etc.), so a minister that is actively working — even if
	// slowly — will never hit this limit. Only truly stuck steps abort.
	idleTimeout := r.idleTimeout
	if idleTimeout == 0 {
		idleTimeout = defaultStepIdleTimeout
	}

	stepTimer := time.NewTimer(idleTimeout)
	defer stepTimer.Stop()

	var timerMu sync.Mutex
	var paused bool

	pauseTimer := func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if paused {
			return
		}
		if !stepTimer.Stop() {
			select {
			case <-stepTimer.C:
			default:
			}
		}
		paused = true
		r.logger.Debug("idle timer paused for zhengming", "step", step.Name)
	}

	resumeTimer := func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if !paused {
			return
		}
		// Fresh idle window after zhengming — the minister just got an
		// answer and will start producing output again.
		stepTimer.Reset(idleTimeout)
		paused = false
		r.logger.Debug("idle timer resumed after zhengming", "step", step.Name, "idle_timeout", idleTimeout)
	}

	// Wrap notify to reset the idle timer on every message from the minister.
	notify := func(msg any) {
		timerMu.Lock()
		if !paused {
			stepTimer.Reset(idleTimeout)
		}
		timerMu.Unlock()
		baseNotify(msg)
	}

	// Reuse session on retry / goto re-invocation so the LLM keeps its full
	// conversation history. Create a new one only on the first invocation.
	actSession := exec.stepStates[exec.CurrentStep].Session
	if actSession == nil {
		cfg := minister.GetConfig()
		sessionConfig := &SessionConfig{
			LLM:           cfg,
			WorkingDir:    exec.repoInfo.EffectiveRoot(),
			AtifAgentName: r.atifAgentName,
			RepoInfo:      exec.repoInfo,
			// Carry the execution's (worktree-aware) runner into every tool
			// call so run_shell_command executes in the edict's effective
			// root — the registered Court-wide runner is bound to ProjectRoot.
			Runner: exec.runner,
		}
		var err error
		actSession, err = CreateSession(minister, minister.Model(), sessionConfig, notify, exec.ChannelID(), exec.EdictKey())
		if err != nil {
			return "", fmt.Errorf("failed to create session for %s: %w", step.Minister, err)
		}
		exec.stepStates[exec.CurrentStep].Session = actSession
	}
	actSession.SetNotify(notify, exec.ChannelID())
	// The session is created with the user-configured reasoning effort as
	// its default (NewSession applies LLM.ReasoningEffort). A step that
	// declares an explicit `effort:` key takes precedence over that default;
	// a step with no `effort:` key inherits the user-configured default
	// rather than forcing a hard-coded "medium".
	if step.Effort != "" {
		actSession.ReasoningEffort = step.Effort
	}

	// Load court history into the scratchpad for this step.
	// The scratchpad is injected as a one-shot prefix to the next user message
	// and cleared automatically, so it never pollutes the system prompt.
	// Every participant also receives the full ritual script: IRL ritual
	// performers rehearse for hours observing the other participants' motions,
	// so a minister must know what the steps after its own will do with its
	// output — and which commands (e.g. "!just test") the judge will run.
	if exec.EdictID > 1 {
		scratchpad := composeStepScratchpad(renderRitualScript(exec.def, step.Name), r.buildStepScratchpad(exec, step))
		if scratchpad != "" {
			actSession.SetScratchpad(scratchpad)
		}
	}

	// Build work prompt with ritual context and previous step results
	prompt := r.buildWorkPrompt(exec, act)

	// Wire zhengming callbacks on the minister (if it supports them).
	// Access MinisterBase methods through the promoted interface.
	type zhengmingPauser interface {
		SetOnZhengmingRaised(func())
		SetOnZhengmingResolved(func())
	}
	if mb, ok := minister.(zhengmingPauser); ok {
		mb.SetOnZhengmingRaised(pauseTimer)
		mb.SetOnZhengmingResolved(resumeTimer)
		// Clear callbacks after the step to avoid stale references
		defer mb.SetOnZhengmingRaised(nil)
		defer mb.SetOnZhengmingResolved(nil)
	}

	// Create step context that cancels when the timer expires. "pause" governs
	// a ruler interjection (PauseRitual), so unwinding the step can say why it
	// was interrupted instead of looking like a bare context.Canceled.
	stepCtx, cancelCause := context.WithCancelCause(ctx)
	defer func() { cancelCause(nil) }()

	// Register the step cancel so PauseRitual can interrupt the LLM stream
	// without cancelling the parent ritual context.
	channelID := exec.ChannelID()
	r.pauseMu.Lock()
	if r.stepCancels == nil {
		r.stepCancels = make(map[string]context.CancelCauseFunc)
	}
	r.stepCancels[channelID] = cancelCause
	r.pauseMu.Unlock()
	defer func() {
		r.pauseMu.Lock()
		delete(r.stepCancels, channelID)
		r.pauseMu.Unlock()
	}()

	go func() {
		select {
		case <-stepTimer.C:
			cancelCause(errStepIdleTimeout)
		case <-stepCtx.Done():
			// Step completed or parent context cancelled
		}
	}()

	// Heartbeat: refresh the execution's liveness while the step runs, so a
	// step that crosses no boundary is not mistaken for a hung one. Skipped
	// while paused for zhengming — a wait on the Ruler is not a hang, and the
	// idle timer governing that case is paused too.
	heartbeatInterval := r.heartbeatInterval
	if heartbeatInterval == 0 {
		heartbeatInterval = defaultStepHeartbeat
	}
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()
	go func() {
		for {
			select {
			case <-stepCtx.Done():
				return
			case <-heartbeat.C:
				timerMu.Lock()
				isPaused := paused
				timerMu.Unlock()
				if !isPaused {
					r.touchExecution(exec.ID)
				}
			}
		}
	}()

	// Route act through Task pattern to enable minister processing.
	// This ensures processTask runs, which handles failed verdicts and streams work through the LLM.
	doneCh := make(chan Result, 1)
	task := &Task{
		Ctx:      stepCtx,
		EdictKey: exec.EdictKey(),
		Work:     prompt,
		Session:  actSession,
		Done:     doneCh,
		Notify:   notify,
	}

	select {
	case minister.Tasks() <- task:
		// Wait for result on doneCh
		result, ok := <-doneCh
		if !ok {
			return "", fmt.Errorf("task done channel closed for step %s", step.Name)
		}

		// If the ritual was paused for ruler interjection, block here until
		// resumed (:continue) or the parent context is cancelled (:abort).
		// The step's LLM stream was interrupted by PauseRitual cancelling
		// stepCtx, so result.Err will be a context-cancelled error.
		if r.pauseChannel(channelID) != nil {
			pausedErr := r.waitIfPaused(ctx, channelID)
			r.clearPause(channelID)
			if pausedErr != nil {
				// Parent context cancelled (:abort) — return the original error
				return result.Output, withContextCause(result.Err, ctx)
			}
			// Resumed via :continue — return ErrRitualPaused so the ritual
			// loop retries the step from scratch.
			return result.Output, ErrRitualPaused
		}

		if result.Err != nil {
			return result.Output, withContextCause(result.Err, stepCtx)
		}
		// Update session for potential reuse in next turn
		if result.Session != nil {
			exec.stepStates[exec.CurrentStep].Session = result.Session
		}
		return result.Output, nil
	default:
		return "", fmt.Errorf("minister %s task channel full", step.Minister)
	}
}

// workPromptTmpl is the template for building dynamic work messages.
// Task comes first so the model reads the instruction before the data.
var workPromptTmpl = template.Must(template.New("work").Parse(
	`# Task
{{ .Act }}
{{ if .previous_failure }}
---
# ⚠️ Previous Attempt Failed — Fix and Retry
Your previous attempt at this step failed with the following error. Analyze the
error carefully and CHANGE YOUR APPROACH this time — repeating the same edits
will fail the same way.

{{ .previous_failure }}
{{ end }}{{ if .step_results }}
---
# Reference Data
The following information has already been gathered for you. Use it directly — do NOT call tools to re-fetch this data.
{{ if .step_results }}
## Previous Step Results
{{ range $name, $result := .step_results }}
### {{ $name }}
{{ $result }}
{{ end }}{{ end }}{{ end }}`))

// buildWorkPrompt builds the dynamic work message from step results, given context, and the act.
// This is rebuilt on every invocation so goto re-invocations get fresh context.
func (r *RitualRunner) buildWorkPrompt(exec *RitualExecution, act string) string {
	data := map[string]interface{}{
		"Act": act,
	}
	// Check if this is a retry/goto - if so, don't include step_results since they're
	// already in the session history from the previous attempt.
	isRetry := false
	if exec.CurrentStep < len(exec.stepStates) {
		curState := exec.stepStates[exec.CurrentStep]
		if curState.RetryCount > 0 {
			isRetry = true
			// Surface the prior failure so the LLM can correct its approach
			if curState.Message != "" {
				data["previous_failure"] = curState.Message
			}
		}
	}
	// Previous step results (use != to include steps after CurrentStep that ran before a goto)
	// Skip on retry/goto to avoid duplicating context already in session history
	if !isRetry {
		for i, ss := range exec.stepStates {
			if ss.Message != "" && i != exec.CurrentStep {
				if data["step_results"] == nil {
					data["step_results"] = map[string]string{}
				}
				data["step_results"].(map[string]string)[ss.Name] = ss.Message
			}
		}
	}
	var buf bytes.Buffer
	if err := workPromptTmpl.Execute(&buf, data); err != nil {
		r.logger.Warn("failed to execute work prompt template", "error", err)
		return act
	}
	return buf.String()
}

// buildStepScratchpad queries the edict's court history and returns a markdown
// block suitable for the transient scratchpad. On goto retry (step has prior
// failure), rejected precedents are shown prominently with principle and
// justification so the LLM sees exactly what the Chancellor objected to.
func (r *RitualRunner) buildStepScratchpad(exec *RitualExecution, step RitualStep) string {
	key := exec.EdictKey()
	var parts []string

	// Precedents — show all, with rejected ones highlighted on retry
	precedents, _ := r.arrangeGetPrecedents(key)
	if preclist, ok := precedents.([]interface{}); ok && len(preclist) > 0 {
		var buf strings.Builder
		buf.WriteString("## Court Precedents\n")
		for _, p := range preclist {
			if pm, ok := p.(map[string]interface{}); ok {
				ruling, _ := pm["ruling"].(string)
				principle, _ := pm["principle"].(string)
				justification, _ := pm["justification"].(string)
				manifestID, _ := pm["manifest_id"].(string)

				isRejected := ruling == string(storage.PrecedentRejected)

				// Check if we're on a retry — highlight rejected precedents
				isRetry := exec.CurrentStep < len(exec.stepStates) &&
					exec.stepStates[exec.CurrentStep].RetryCount > 0

				if isRejected && isRetry {
					buf.WriteString(fmt.Sprintf("\n### ⚠️ Rejected (manifest: %s)\n", manifestID))
					buf.WriteString(fmt.Sprintf("- **Principle:** %s\n", principle))
					buf.WriteString(fmt.Sprintf("- **Justification:** %s\n", justification))
				} else {
					buf.WriteString(fmt.Sprintf("\n- **%s** (%s)", manifestID, ruling))
					if principle != "" {
						buf.WriteString(fmt.Sprintf(" — %s", principle))
					}
				}
				buf.WriteString("\n")
			}
		}
		parts = append(parts, buf.String())
	}

	// Manifests
	manifests, _ := r.arrangeGetManifests(key)
	if manlist, ok := manifests.([]map[string]interface{}); ok && len(manlist) > 0 {
		var buf strings.Builder
		buf.WriteString("## Manifests\n")
		for _, m := range manlist {
			filePath, _ := m["file_path"].(string)
			status, _ := m["status"].(string)
			funcName, _ := m["func_name"].(string)
			buf.WriteString(fmt.Sprintf("- **%s** (%s)", filePath, status))
			if funcName != "" {
				buf.WriteString(fmt.Sprintf(" — %s", funcName))
			}
			buf.WriteString("\n")
		}
		parts = append(parts, buf.String())
	}

	// Verdicts
	verdicts, _ := r.arrangeGetVerdicts(key)
	if verlist, ok := verdicts.([]map[string]interface{}); ok && len(verlist) > 0 {
		var buf strings.Builder
		buf.WriteString("## Verdicts\n")
		for _, v := range verlist {
			verdictID, _ := v["verdict_id"].(string)
			outcome, _ := v["outcome"].(string)
			buf.WriteString(fmt.Sprintf("- **%s**: %s\n", verdictID, outcome))
		}
		parts = append(parts, buf.String())
	}

	// Seals — show live earth-realm seals (the ascension chain) with minister and timestamp.
	// Intent seals are excluded so ministers never mistake (ruler, intent) for Earth ascension.
	seals, _ := r.arrangeGetSeals(key)
	if sealist, ok := seals.([]map[string]interface{}); ok && len(sealist) > 0 {
		var earthSeals []map[string]interface{}
		for _, s := range sealist {
			if realm, _ := s["realm"].(string); realm == "earth" {
				earthSeals = append(earthSeals, s)
			}
		}
		if len(earthSeals) > 0 {
			var buf strings.Builder
			buf.WriteString("## Seals (Seal Chain)\n")
			for _, s := range earthSeals {
				ministerID, _ := s["minister_id"].(string)
				sealedAt, _ := s["sealed_at"].(time.Time)
				var icon string
				switch ministerID {
				case "judge":
					icon = "🪶"
				case "chancellor":
					icon = "📜"
				case "ruler":
					icon = "👑"
				default:
					icon = "🔏"
				}
				buf.WriteString(fmt.Sprintf("- %s **%s** — sealed %s\n", icon, ministerID, sealedAt.Format(time.RFC3339)))
			}
			parts = append(parts, buf.String())
		}
	}

	// Lings — show all sub-tasks with their status
	lings, _ := r.arrangeGetLings(key)
	if linglist, ok := lings.([]map[string]interface{}); ok && len(linglist) > 0 {
		var buf strings.Builder
		buf.WriteString("## Lings (Sub-tasks)\n")
		for _, l := range linglist {
			lingID, _ := l["ling_id"].(string)
			desc, _ := l["description"].(string)
			status, _ := l["status"].(string)
			buf.WriteString(fmt.Sprintf("- **%s** (%s) — %s\n", lingID[:8], status, desc))
		}
		parts = append(parts, buf.String())
	}

	if len(parts) == 0 {
		return ""
	}
	return "---\n# Court History\n" + strings.Join(parts, "\n")
}

// renderRitualScript renders the full choreography of the ritual as a
// markdown script: every step in order — who performs it, what given
// commands/data it receives, what it does, what must hold when it finishes,
// and where failures route. It marks the step being performed so the
// minister knows its place in the ceremony. This is the rehearsal: a
// minister that knows the whole script never has to mine its own binary
// (or guess) to learn what the judging step will do with its work.
func renderRitualScript(def *RitualDef, currentStepName string) string {
	if def == nil {
		return ""
	}
	var buf strings.Builder
	buf.WriteString(fmt.Sprintf("## Ritual Script: %s\n", def.Name))
	if def.Description != "" {
		buf.WriteString(def.Description + "\n")
	}
	buf.WriteString("\nThe full choreography — all ministers observe each other's motions:\n")
	for i, step := range def.Steps {
		marker := " "
		if step.Name == currentStepName {
			marker = "▶"
		}
		name := step.Name
		if step.Fork != nil {
			name = fmt.Sprintf("%s (fork over %s, batch_size %d)", name, step.Fork.Over, step.Fork.BatchSize)
		}
		buf.WriteString(fmt.Sprintf("\n%s %d. **%s**", marker, i+1, name))
		if step.Minister != "" {
			buf.WriteString(fmt.Sprintf(" — minister: %s", step.Minister))
		}
		if len(step.Given) > 0 {
			buf.WriteString(fmt.Sprintf("\n   - given: %q", step.Given))
		}
		act := step.Act
		if act == "" {
			act = step.Task // Task is a legacy alias for Act
		}
		if act != "" {
			summary := strings.Join(strings.Fields(act), " ")
			if len(summary) > 200 {
				summary = summary[:200] + "…"
			}
			buf.WriteString(fmt.Sprintf("\n   - act: %s", summary))
		}
		if len(step.Then) > 0 {
			buf.WriteString(fmt.Sprintf("\n   - then: %v", step.Then))
		}
		if onFailure := step.resolveOnFailure(def); onFailure != "" {
			line := fmt.Sprintf("\n   - on_failure: %s", onFailure)
			if step.OnFailure == "goto" && step.OnFailureTarget != "" {
				line += fmt.Sprintf(" → %s", step.OnFailureTarget)
			}
			buf.WriteString(line)
		}
	}
	buf.WriteString("\n\nYou are performing the marked (▶) step. Steps after yours will consume your output — leave it in the shape they expect.")
	return buf.String()
}

// composeStepScratchpad joins the ritual script and court history blocks,
// skipping empty ones.
func composeStepScratchpad(parts ...string) string {
	nonEmpty := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	if len(nonEmpty) == 0 {
		return ""
	}
	return strings.Join(nonEmpty, "\n\n")
}

// handleFailure handles step failure based on on_failure action
func (r *RitualRunner) handleFailure(ctx context.Context, exec *RitualExecution, step RitualStep, err error) bool {
	action := OnFailureAction(step.resolveOnFailure(exec.def))
	if action == "" {
		action = OnFailureAbort
	}

	// Don't retry if context was cancelled (e.g. user pressed CTRL-C)
	if ctx.Err() != nil {
		return false
	}

	switch action {
	case OnFailureRetry:
		maxRetries := step.resolveMaxRetries(exec.def)
		if maxRetries == 0 {
			maxRetries = r.maxRetries
		}
		if exec.stepStates[exec.CurrentStep].RetryCount < maxRetries {
			exec.stepStates[exec.CurrentStep].RetryCount++
			// Notify: retrying
			exec.Notify(RitualStepMsg{
				StepName:  step.Name,
				StepIndex: exec.CurrentStep,
				Status:    "retrying",
				Message:   fmt.Sprintf("attempt %d/%d", exec.stepStates[exec.CurrentStep].RetryCount, maxRetries),
			})
			r.logger.Info("retrying step",
				"step", step.Name,
				"attempt", exec.stepStates[exec.CurrentStep].RetryCount)
			return true
		}
		// Retries exhausted — invoke report_failure ritual
		r.invokeReportFailure(ctx, exec, step, err)
		return false

	case OnFailureZhengming:
		// Request clarification
		r.logger.Info("requesting zhengming for failed step", "step", step.Name)
		// This would create a zhengming request
		return false

	case OnFailureGoto:
		if step.OnFailureTarget != "" {
			targetIdx := r.stepIndex(exec.def, step.OnFailureTarget)
			if targetIdx != -1 {
				maxRetries := step.resolveMaxRetries(exec.def)
				if maxRetries == 0 {
					maxRetries = r.maxRetries
				}
				state := &exec.stepStates[exec.CurrentStep]
				if state.RetryCount >= maxRetries {
					r.logger.Info("goto retries exhausted, aborting",
						"step", step.Name,
						"attempts", state.RetryCount,
						"max", maxRetries)
					r.invokeReportFailure(ctx, exec, step, err)
					return false
				}
				state.RetryCount++
				// A Ruler revision is a decision, not a failure: its state
				// already carries the honest "saved (N bytes)" sentence, so the
				// goto must not rewrite it into "failed with error". Retry
				// accounting and the jump below are unchanged.
				if state.Status != "revised" {
					if state.Output != "" {
						state.Message = fmt.Sprintf("Step '%s' failed.\n\nOutput:\n%s\n\nError: %s",
							step.Name, state.Output, err.Error())
					} else {
						state.Message = fmt.Sprintf("Step '%s' failed with error: %s",
							step.Name, err.Error())
					}
				}
				exec.CurrentStep = targetIdx
				r.logger.Info("jumping to step on failure",
					"from", step.Name,
					"to", step.OnFailureTarget,
					"attempt", state.RetryCount,
					"max", maxRetries)
				return true
			}
		}
		return false

	case OnFailureAbort:
		return false

	default:
		return false
	}
}

// emitEvent records a Tian event from the ritual runner.
// Routes through publishEvent for channel delivery when available.
func (r *RitualRunner) emitEvent(key storage.EdictKey, eventType storage.CourtEvent, payload storage.JSON) {
	if r.publishEvent != nil {
		r.publishEvent(key, eventType, payload)
		return
	}
	// Fallback: DB-only (for tests without court)
	event := storage.TianEvent{
		EdictID:   key.ID,
		Username:  key.Username,
		Project:   key.Project,
		EventType: eventType,
		Payload:   payload,
	}
	if err := r.db.Create(&event).Error; err != nil {
		r.logger.Warn("failed to emit ritual event", "type", eventType, "error", err)
	}
}

// invokeReportFailure triggers the report_failure ritual when retries are exhausted
func (r *RitualRunner) invokeReportFailure(ctx context.Context, exec *RitualExecution, step RitualStep, err error) {
	if r.registry.Get("report_failure") == nil {
		return
	}
	inputs := map[string]string{
		"edict_id":    fmt.Sprint(exec.EdictID),
		"ritual_name": exec.RitualName,
		"step_name":   step.Name,
		"error":       err.Error(),
	}
	go func() {
		failKey := exec.EdictKey()
		failExec, startErr := r.Start(ctx, "report_failure", failKey, inputs, nil)
		if startErr != nil {
			r.logger.Warn("failed to start report_failure ritual", "error", startErr)
			return
		}
		if runErr := r.Run(ctx, failExec); runErr != nil {
			r.logger.Warn("report_failure ritual failed", "error", runErr)
		}
	}()
}

// stepIndex returns the index of a step by name
func (r *RitualRunner) stepIndex(def *RitualDef, name string) int {
	for i, step := range def.Steps {
		if step.Name == name {
			return i
		}
	}
	return -1
}

// expandTemplate expands Go text/template syntax in a string
func (r *RitualRunner) expandTemplate(text string, exec *RitualExecution) string {
	data := map[string]interface{}{
		"edict_id": exec.EdictID,
	}

	// Copy all exec.Data into template context
	for k, v := range exec.Data {
		data[k] = v
	}

	// Flatten inputs into top-level template context.
	// Inputs may be map[string]string (in-memory from Start) or
	// map[string]interface{} (after DB round-trip via storage.JSON.Scan).
	switch inputs := exec.Data["inputs"].(type) {
	case map[string]interface{}:
		for k, v := range inputs {
			data[k] = v
		}
	case map[string]string:
		for k, v := range inputs {
			data[k] = v
		}
	}

	// Build step_results from completed steps
	stepResults := map[string]interface{}{}
	for i, ss := range exec.stepStates {
		if ss.Message != "" && i != exec.CurrentStep {
			stepResults[ss.Name] = ss.Message
		}
	}
	data["step_results"] = stepResults

	tmpl, err := template.New("ritual").Parse(text)
	if err != nil {
		r.logger.Warn("failed to parse template", "error", err, "text", text)
		return text
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		r.logger.Warn("failed to execute template", "error", err, "text", text)
		return text
	}
	return strings.TrimSpace(buf.String())
}

// PauseRitual signals the ritual running on channelID to pause.
// It cancels the active step's context (stopping the LLM stream) and
// creates a pause channel that the ritual goroutine will block on.
// Returns false if already paused.
func (r *RitualRunner) PauseRitual(channelID string) bool {
	r.pauseMu.Lock()
	defer r.pauseMu.Unlock()
	if r.pauseChans == nil {
		r.pauseChans = make(map[string]chan struct{})
	}
	if r.stepCancels == nil {
		r.stepCancels = make(map[string]context.CancelCauseFunc)
	}
	if _, ok := r.pauseChans[channelID]; ok {
		return false // already paused
	}
	r.pauseChans[channelID] = make(chan struct{})
	// Cancel the active step's context if one is running, to interrupt the
	// LLM stream. The cause marks this as a ruler interjection, not a failure.
	// The ritual goroutine stays alive because we don't cancel the parent
	// context.
	if cancel, ok := r.stepCancels[channelID]; ok {
		cancel(errRitualPaused)
	}
	return true
}

// ResumeRitual signals the paused ritual on channelID to continue.
// Returns false if no ritual is paused on that channel.
func (r *RitualRunner) ResumeRitual(channelID string) bool {
	r.pauseMu.Lock()
	defer r.pauseMu.Unlock()
	ch, ok := r.pauseChans[channelID]
	if !ok {
		return false
	}
	close(ch)
	delete(r.pauseChans, channelID)
	return true
}

// waitIfPaused blocks if the ritual on channelID has been asked to pause.
// Returns nil when resumed, or ctx.Err() if the context is cancelled.
func (r *RitualRunner) waitIfPaused(ctx context.Context, channelID string) error {
	r.pauseMu.Lock()
	ch, ok := r.pauseChans[channelID]
	r.pauseMu.Unlock()
	if !ok {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pauseChannel returns the pause channel for channelID, or nil if none.
func (r *RitualRunner) pauseChannel(channelID string) chan struct{} {
	r.pauseMu.Lock()
	defer r.pauseMu.Unlock()
	return r.pauseChans[channelID]
}

// clearPause removes the pause channel for channelID (cleanup on step exit).
func (r *RitualRunner) clearPause(channelID string) {
	r.pauseMu.Lock()
	defer r.pauseMu.Unlock()
	delete(r.pauseChans, channelID)
}

// saveExecution persists execution state to database. Fork items never persist:
// they own only item-private state, and persisting shared rows concurrently
// would race. The parent execution is saved once all fork items complete.
//
// Persistence operates on snapshots: gorm's Save writes back generated
// columns (ids, timestamps) into the struct it is given, and those writes to
// live state would race with concurrent readers. Copies absorb them instead.
func (r *RitualRunner) saveExecution(exec *RitualExecution) {
	if exec.forkItem {
		return
	}
	exec.UpdatedAt = time.Now()

	snapshot := *exec
	if err := r.db.Save(&snapshot).Error; err != nil {
		r.logger.Warn("failed to save ritual execution", "error", err)
	}

	for i := range exec.stepStates {
		state := exec.stepStates[i]
		if err := r.db.Save(&state).Error; err != nil {
			r.logger.Warn("failed to save step state", "error", err)
		}
	}
}

// touchExecution refreshes only the execution's updated_at timestamp. A step
// that runs long (a full `go test`) crosses no step boundary, so saveExecution
// never runs; this narrow update is the step's heartbeat and keeps the row
// younger than flatlineAge. Failure is logged, never fatal to the step.
func (r *RitualRunner) touchExecution(execID string) {
	if r.db == nil || execID == "" {
		return
	}
	if err := r.db.Model(&RitualExecution{}).
		Where("id = ?", execID).
		Update("updated_at", time.Now()).Error; err != nil {
		r.logger.Warn("failed to heartbeat ritual execution", "execution_id", execID, "error", err)
	}
}

// GetExecution retrieves an execution by ID, scoped to username/project
func (r *RitualRunner) GetExecution(executionID, username, project string) (*RitualExecution, error) {
	var exec RitualExecution
	if err := r.db.First(&exec, "id = ? AND username = ? AND project = ?", executionID, username, project).Error; err != nil {
		return nil, err
	}

	// Load step states
	var states []RitualStepState
	if err := r.db.Where("execution_id = ?", executionID).Order("step_index").Find(&states).Error; err != nil {
		return nil, err
	}
	exec.stepStates = states

	// Load definition
	exec.def = r.registry.Get(exec.RitualName)

	return &exec, nil
}

// ListExecutions lists executions for an edict.
// When key.ID is zero, it lists all executions scoped to key.Username/key.Project.
func (r *RitualRunner) ListExecutions(key storage.EdictKey) ([]RitualExecution, error) {
	var executions []RitualExecution
	query := r.db.Order("created_at DESC")
	if key.ID != 0 {
		query = query.Where("edict_id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project)
	} else {
		// Even without an edict ID, scope by username/project to avoid cross-project leaks
		query = query.Where("username = ? AND project = ?", key.Username, key.Project)
	}
	if err := query.Find(&executions).Error; err != nil {
		return nil, err
	}
	return executions, nil
}
