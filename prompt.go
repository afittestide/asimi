package main

import (
	"fmt"
	"log/slog"
	"strings"
	"unicode"

	"github.com/afittestide/asimi/court"
	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/storage"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/reflow/wordwrap"
)

// Vi mode constants
const (
	ViModeInsert      = "insert"
	ViModeNormal      = "normal"
	ViModeVisual      = "visual"
	ViModeScroll      = "scroll"
	ViModeCommandLine = "command"
	ViModeLearning    = "learning"
	ViModeAnswering   = "answering"
)

// Placeholder text constants
const (
	PlaceholderDefault = "Type your message here. Enter to send, ESC to change mode"
)

// PromptComponent represents the user input text area
type PromptComponent struct {
	TextArea         textarea.Model
	Placeholder      string
	Height           int
	Width            int
	MaxHeight        int // Maximum height (50% of screen height)
	ScreenHeight     int // Total screen height
	ExpandedHeight   int // Height to grow to when multiline (default: 10)
	Style            lipgloss.Style
	ViCurrentMode    string // Current vi mode: insert, normal, or command
	viPendingOp      string // Track pending operation (e.g., "d" or "c")
	viNormalKeyMap   textarea.KeyMap
	viInsertKeyMap   textarea.KeyMap
	answering        *AnsweringState   // currently rendered answering state
	pendingAnswering []*AnsweringState // Ruler requests waiting to be rendered
	// renderedAnsweringRequest is the request ID last drawn by View. Answering
	// input is accepted only for a gate that has actually been drawn: a gate
	// that is armed but not on screen must never consume a keystroke (R1,
	// e1138). "Armed but invisible" is therefore not answerable, not merely
	// discouraged.
	renderedAnsweringRequest string
	// pendingMenu holds at most one local UI affordance (the edict action
	// menu) that is not on screen. It lives in its own slot, never in the
	// Ruler-request queue: a menu is not a decision awaiting an answer, so it
	// must not be counted, listed, or selected as one — and it must not be able
	// to strand the request set. At most one is kept, so reopening the menu
	// refreshes it instead of stacking duplicates.
	pendingMenu *AnsweringState
}

// SubmitPromptMsg is a message sent when the user submits a prompt
type SubmitPromptMsg struct {
	Prompt string
}

// AnsweredMsg is emitted when the user finishes answering all questions
type AnsweredMsg struct {
	RequestID string
	Answers   []string // option text or free-text per question
}

// AnsweringCancelMsg is emitted when the user cancels answering
type AnsweringCancelMsg struct {
	RequestID string
}

// AnsweringChatMsg is emitted when the user selects "Chat" in answering mode.
// It returns control to the chat input; the next submitted message is then
// delivered as the zhengming answer rather than opening a new turn.
type AnsweringChatMsg struct {
	RequestID string
}

// AnsweringState holds state for the answering mode UI
type AnsweringState struct {
	RequestID string
	Title     string
	Questions []AnsweringQuestion
	Answers   []string // collected answers
	Current   int      // index of current question being answered
	// Consent marks a Ruler consent gate (an intent approval, or a gate whose
	// kind could not be established). Such a gate is a YESNO question: the
	// Ruler chooses y or n and confirms with Enter. A bare Enter never answers
	// it: consent cannot be given by accident (R2).
	Consent bool
	// ConsentHint is set when the Ruler pressed a key a consent gate refuses
	// (a bare Enter) so the prompt can say what deliberate consent looks like.
	ConsentHint bool
	// YesNoInput holds the pending y/n choice of a consent gate ("y", "n" or
	// "" before a choice is made). It is shown on the caption line, so what
	// Enter will confirm is legible before Enter is pressed.
	YesNoInput string
	// NotARequest marks a local answering state that is not a Court
	// zhengming request (the edict action menu): it is a UI affordance, not a
	// decision awaiting the Ruler's answer. Such states are shown but never
	// counted or listed as open Ruler requests, and answering them is not an
	// answer to any request.
	NotARequest bool
	// Kind is the gate's class, threaded from the Court's ZhengmingPendingMsg
	// (R5, e1146). The display decision reads this field and nothing else — it
	// never consults option position, which is the identity e1138's R6
	// abolished. An absent kind fails closed: the document is rendered rather
	// than its summary.
	Kind storage.ZhengmingKind
	// renderMax is the dialog's line budget, set by the two callers of
	// answeringQuestionDisplay so height and render agree on where a long
	// document is windowed. 0 means unbounded.
	renderMax int
	// documentShownWhole records whether the last display computation showed
	// the whole document, so the TUI can skip the tab's duplicate body render.
	documentShownWhole bool
}

// answeringStateFromPending builds the answering state the dialog shows for msg.
//
// Both HandleZhengmingPending and the tab-suppression probe use it, so the probe
// prices exactly the state the renderer draws. Building a partial synthetic
// state (no "Chat" option, no Consent bit) is off by the lines those two cost
// and produces a probe that disagrees with the dialog it predicts (e1146).
func answeringStateFromPending(msg court.ZhengmingPendingMsg) *AnsweringState {
	// The consent class comes from the kind, never from option position or
	// wording (R6). Consent-class is the `Consent` bit set below: a Ruler
	// consent gate is a YESNO question with no option rows, and it carries no
	// in-prompt ask path (no client-side "Chat" option). Ordinary gates keep
	// their option rows and the appended "Chat".
	consent := msg.Kind.IsRulerConsent() || msg.Kind == storage.ZhengmingKindUnspecified
	aq := make([]AnsweringQuestion, len(msg.Questions))
	for i, q := range msg.Questions {
		opts := q.Options
		if !consent {
			opts = append(append([]string{}, opts...), "Chat")
		}
		aq[i] = AnsweringQuestion{
			Text:    q.Text,
			Summary: q.Summary,
			Options: opts,
		}
	}
	return &AnsweringState{
		RequestID: msg.RequestID,
		Title:     fmt.Sprintf("Zhengming: %s asks", msg.MinisterID),
		Questions: aq,
		Answers:   make([]string, len(aq)),
		// Fail closed on an absent kind (R6, e1138): "absent" must never read as
		// "ordinary". A gate whose class could not be established — a legacy row,
		// or a client on a daemon that predates the kind field — is treated as
		// consent-requiring, so it can never be answered by an accidental keypress.
		// This mirrors IsAutoAnswerable's failure to close on the empty kind.
		// Only a Court gate built here ever gets the bit: a locally-constructed
		// AnsweringState and a NotARequest menu are never consent-class.
		Consent: consent,
		Kind:    msg.Kind,
	}
}

// AnsweringQuestion holds a single question with selectable options
type AnsweringQuestion struct {
	Text     string
	Summary  string   // Short display text; Text is used if empty
	Options  []string // 2-4 options from LLM; "Other..." appended automatically
	Selected int      // cursor position (includes "Other..." entry)
}

// answeringQuestionDisplay returns the text the answering dialog shows for q.
//
// Both CalculateDesiredHeight and viewAnswering call it, so the box cannot be
// sized for one thing and render another (R5, e1146). Summary substitution
// survives for operational gates only: a consent gate must show the document
// it asks the Ruler to consent to, and so must a gate whose kind could not be
// established (fail closed — a legacy row must not lose its body to a summary).
// For a consent gate the summary is rendered as the YESNO caption ABOVE this
// body (consentCaption), never in place of it.
func answeringQuestionDisplay(a *AnsweringState, q *AnsweringQuestion, contentWidth int) string {
	if a == nil {
		// No state means no gate identity: fail closed and show the document.
		return windowAnsweringDocument(a, q, contentWidth)
	}
	if a.Kind != "" && !a.Kind.IsRulerConsent() && q.Summary != "" {
		return wordwrap.String(q.Summary, contentWidth)
	}
	return windowAnsweringDocument(a, q, contentWidth)
}

// windowAnsweringDocument shows as much of q's text as the dialog has room for,
// computed from the document and the available height — never from the summary
// it replaces. The returned text is already word-wrapped. When the text fits, it
// is shown whole and the tab render is suppressed so the document is rendered
// in full exactly once.
func windowAnsweringDocument(a *AnsweringState, q *AnsweringQuestion, contentWidth int) string {
	lines := strings.Split(wordwrap.String(q.Text, contentWidth), "\n")
	budget := answeringDocumentBudget(a, q, contentWidth)
	if a != nil {
		// "Shown whole" is only claimed against a real budget. An unsized
		// dialog (no MaxHeight) cannot establish that a document fits, so it
		// never suppresses the tab copy: unknown is not evidence.
		a.documentShownWhole = budget > 0 && len(lines) <= budget
	}
	if budget == 0 || len(lines) <= budget {
		return strings.Join(lines, "\n")
	}
	if budget <= 1 {
		return "… (full text in the tab)"
	}
	return strings.Join(lines[:budget-1], "\n") + "\n… (full text in the tab)"
}

// consentYesNoLabels returns the two answers a consent gate's y and n commit.
//
// The mapping is bound to the gate's KIND, never to option position (R6): an
// intent-approval gate approves on y and cancels the edict on n, even when its
// options are listed in the opposite order. A gate whose kind could not be
// established (fail-closed consent class) commits its own Options[0]/Options[1]
// — never an invented wire constant, because the Court's persisted intent
// handler keys on the effective kind. ok is false when such a gate offers fewer
// than two options: then y/n commit nothing and only Esc is available.
func consentYesNoLabels(a *AnsweringState, q *AnsweringQuestion) (yes, no string, ok bool) {
	if a.Kind.IsRulerConsent() {
		return tools.AnswerApproveIntent, tools.AnswerCancelEdict, true
	}
	if len(q.Options) >= 2 {
		return q.Options[0], q.Options[1], true
	}
	return "", "", false
}

// consentAnswerFor maps a pending choice ("y" or "n") to the answer it commits.
func consentAnswerFor(a *AnsweringState, q *AnsweringQuestion, choice string) (string, bool) {
	yes, no, ok := consentYesNoLabels(a, q)
	if !ok {
		return "", false
	}
	switch choice {
	case "y":
		return yes, true
	case "n":
		return no, true
	}
	return "", false
}

// consentCaption is the YESNO question line of a consent gate: the question's
// Summary when non-empty (the intent gate's Summary already reads "Approve
// intent for edict N: <summary>"), followed by "(y/n) <pending>", mirroring the
// command-line YESNO prompt. The pending choice is always visible, so what
// Enter will confirm is legible before Enter is pressed. The summary is a
// caption here and never replaces the document body below it.
func consentCaption(q *AnsweringQuestion, pending string, contentWidth int) string {
	// The pending suffix is reserved out of the wrap width and appended AFTER
	// wrapping, so the caption's line count — and therefore its priced height —
	// is the SAME whether or not the Ruler has chosen. This keeps
	// GateShowsDocumentWhole (which prices the empty-choice state) in agreement
	// with the dialog's verdict after y or n: choosing never turns a whole
	// document windowed (R5, e1146), and the verdict is not "widened" by
	// declaring whole renders windowed at rest.
	const pendingSuffix = " y" // widest suffix: a space + one pending character
	prefix := "(y/n)"
	if q.Summary != "" {
		prefix = q.Summary + " (y/n)"
	}
	wrapWidth := contentWidth - len(pendingSuffix)
	if wrapWidth < 1 {
		wrapWidth = 1
	}
	lines := strings.Split(wordwrap.String(prefix, wrapWidth), "\n")
	lines[len(lines)-1] += " " + pending
	return strings.Join(lines, "\n")
}

// consentHint is the single hint line of a consent gate. It names what y and n
// do, says that Enter confirms, and says that Esc dismisses without answering.
// Once a bare Enter was refused it switches to the legible refusal instead, so
// the refusal is never a dead key.
func consentHint(a *AnsweringState, q *AnsweringQuestion, contentWidth int) string {
	yes, no, ok := consentYesNoLabels(a, q)
	var hint string
	switch {
	case !ok:
		hint = "This gate offers fewer than two answers — only Esc dismisses without answering"
	case a.ConsentHint:
		hint = "Choose y or n first, then Enter — Esc dismisses without answering"
	default:
		hint = fmt.Sprintf("y = %s, n = %s — Enter confirms the chosen answer; Esc dismisses without answering", yes, no)
	}
	// The hint block's height is priced at the tallest of the three states and
	// the drawn hint is padded to it, so the block's line count is INDEPENDENT
	// of the gate's state. A refused bare Enter swaps the default hint for the
	// shorter refusal; without this the document budget would grow by a line
	// and a document windowed at rest (with its tab copy written) would fit
	// whole in the prompt — a duplicate (R5, e1146). Height, render and the
	// GateShowsDocumentWhole probe all call this one function, so they agree by
	// construction in every state.
	worst := 0
	for _, variant := range []string{
		hint,
		"This gate offers fewer than two answers — only Esc dismisses without answering",
		"Choose y or n first, then Enter — Esc dismisses without answering",
		fmt.Sprintf("y = %s, n = %s — Enter confirms the chosen answer; Esc dismisses without answering", yes, no),
	} {
		if n := countVisualLines(wordwrap.String(variant, contentWidth)); n > worst {
			worst = n
		}
	}
	wrapped := wordwrap.String(hint, contentWidth)
	if lines := countVisualLines(wrapped); lines < worst {
		wrapped += strings.Repeat("\n", worst-lines)
	}
	return wrapped
}

// answeringDocumentBudget returns the number of lines available to the
// question text, or 0 when the dialog is unbounded.
func answeringDocumentBudget(a *AnsweringState, q *AnsweringQuestion, contentWidth int) int {
	if a == nil || a.renderMax <= 0 {
		return 0
	}
	optionWidth := contentWidth - 4
	if optionWidth <= 0 {
		optionWidth = 1
	}
	// title + blank, then the caption, the hint, and — for an ordinary gate
	// only — the option rows. A consent gate renders no option rows and appends
	// no "Chat" option (it is a YESNO question), so those are not subtracted.
	h := a.renderMax - 2
	if a.Consent {
		h -= countVisualLines(consentCaption(q, a.YesNoInput, contentWidth))
		h -= countVisualLines(consentHint(a, q, contentWidth))
	} else {
		for _, opt := range q.Options {
			h -= countVisualLines(wordwrap.String(opt, optionWidth))
		}
	}
	if h < 1 {
		h = 1
	}
	return h
}

// GateShowsDocumentWhole reports whether the answering dialog would display
// msg's FIRST question in full, priced against the state the dialog actually
// builds and the geometry it actually renders at. The TUI uses it to decide
// whether the tab needs its own copy of that question's body, so a gate's
// document is rendered in full exactly once (R5, e1146).
//
// The verdict is about Questions[0] and nothing else: the dialog shows one
// question at a time, so it can only ever claim to show that one whole. A
// caller with several questions must apply the verdict to the first question
// and keep the tab copy of every other — suppressing the whole tab render on a
// verdict about one question renders the rest nowhere (e1146).
//
// It prices answeringStateFromPending — the same constructor
// HandleZhengmingPending uses — so the probe cannot disagree with the renderer
// by omitting any line the render draws: the caption, the hint, and the option
// rows present for that gate's class (a consent gate's YESNO caption and hint;
// an ordinary gate's "Chat" option and option rows). A windowed document is
// claimed whole only when it genuinely fits the render its class produces.
//
// When the dialog's geometry is not established (no MaxHeight yet) the answer is
// false: unknown is not evidence that the document fits, so the tab keeps the
// safe full copy. Callers that know their size must establish it first
// (see establishAnsweringGeometry) so this case does not arise for a gate on
// screen.
func (p *PromptComponent) GateShowsDocumentWhole(msg court.ZhengmingPendingMsg) bool {
	if len(msg.Questions) == 0 || p.MaxHeight <= 0 {
		return false
	}
	contentWidth := p.Width - 2
	if contentWidth <= 0 {
		contentWidth = 1
	}
	a := answeringStateFromPending(msg)
	a.renderMax = p.MaxHeight
	answeringQuestionDisplay(a, &a.Questions[0], contentWidth)
	return a.documentShownWhole
}

// establishAnsweringGeometry syncs the prompt's answering geometry from the
// screen size the caller knows, exactly as View() would on the next frame, so a
// geometry-dependent question asked before the first render is asked of the
// geometry the render will actually use.
//
// It syncs unconditionally, because View() does (tui.go sizes the active prompt
// every frame). Guarding on MaxHeight <= 0 made this a no-op on an already-sized
// prompt, so a prompt holding another window's geometry — only the active prompt
// is re-sized on a resize — kept the stale height, and the duplication probe
// priced the gate against a window that no longer existed (R5, e1146).
func (p *PromptComponent) establishAnsweringGeometry(screenHeight, width int) {
	if screenHeight > 0 {
		p.SetScreenHeight(screenHeight)
	}
	if width > 0 && p.Width != width {
		p.SetWidth(width)
	}
}

// NewPromptComponent creates a new prompt component
func NewPromptComponent(width, height int) PromptComponent {
	ta := textarea.New()
	ta.Placeholder = PlaceholderDefault
	ta.ShowLineNumbers = false

	// Remove background color from textarea styles
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.BlurredStyle.CursorLine = lipgloss.NewStyle()

	ta.Focus()

	// Set the dimensions
	ta.SetWidth(width - 2) // Account for borders
	ta.SetHeight(height)   // Account for borders

	// Create a vi normal mode keymap (navigation only, no text input)
	viNormalKeyMap := textarea.KeyMap{
		CharacterBackward:          key.NewBinding(key.WithKeys("h", "left")),
		CharacterForward:           key.NewBinding(key.WithKeys("l", "right")),
		DeleteAfterCursor:          key.NewBinding(key.WithKeys("D")),
		DeleteBeforeCursor:         key.NewBinding(key.WithKeys("d0")),
		DeleteCharacterBackward:    key.NewBinding(key.WithKeys("X")),
		DeleteCharacterForward:     key.NewBinding(key.WithKeys("x")),
		DeleteWordBackward:         key.NewBinding(key.WithKeys("db")),
		DeleteWordForward:          key.NewBinding(key.WithKeys("dw")),
		InsertNewline:              key.NewBinding(key.WithKeys()), // Disabled in normal mode
		LineEnd:                    key.NewBinding(key.WithKeys("$", "end")),
		LineStart:                  key.NewBinding(key.WithKeys("0", "^", "home")),
		LineNext:                   key.NewBinding(key.WithKeys("j", "down")),
		LinePrevious:               key.NewBinding(key.WithKeys("k", "up")),
		Paste:                      key.NewBinding(key.WithKeys("p")),
		WordBackward:               key.NewBinding(key.WithKeys("b")),
		WordForward:                key.NewBinding(key.WithKeys("w")),
		InputBegin:                 key.NewBinding(key.WithKeys("gg")),
		InputEnd:                   key.NewBinding(key.WithKeys("G")),
		UppercaseWordForward:       key.NewBinding(key.WithKeys()), // Disabled
		LowercaseWordForward:       key.NewBinding(key.WithKeys()), // Disabled
		CapitalizeWordForward:      key.NewBinding(key.WithKeys()), // Disabled
		TransposeCharacterBackward: key.NewBinding(key.WithKeys()), // Disabled
	}

	// Create a vi insert mode keymap (similar to normal editing)
	viInsertKeyMap := textarea.KeyMap{
		CharacterBackward:          key.NewBinding(key.WithKeys("left")),
		CharacterForward:           key.NewBinding(key.WithKeys("right")),
		DeleteAfterCursor:          key.NewBinding(key.WithKeys("ctrl+k")),
		DeleteBeforeCursor:         key.NewBinding(key.WithKeys("ctrl+u")),
		DeleteCharacterBackward:    key.NewBinding(key.WithKeys("backspace", "ctrl+h")),
		DeleteCharacterForward:     key.NewBinding(key.WithKeys("delete")),
		DeleteWordBackward:         key.NewBinding(key.WithKeys("ctrl+w")),
		DeleteWordForward:          key.NewBinding(key.WithKeys("alt+d")),
		InsertNewline:              key.NewBinding(key.WithKeys("enter", "ctrl+m")),
		LineEnd:                    key.NewBinding(key.WithKeys("end")),
		LineStart:                  key.NewBinding(key.WithKeys("home")),
		LineNext:                   key.NewBinding(key.WithKeys("down")),
		LinePrevious:               key.NewBinding(key.WithKeys("up")),
		Paste:                      key.NewBinding(key.WithKeys("ctrl+v")),
		WordBackward:               key.NewBinding(key.WithKeys("alt+left")),
		WordForward:                key.NewBinding(key.WithKeys("alt+right")),
		InputBegin:                 key.NewBinding(key.WithKeys("ctrl+home")),
		InputEnd:                   key.NewBinding(key.WithKeys("ctrl+end")),
		UppercaseWordForward:       key.NewBinding(key.WithKeys("ctrl+alt+u")),
		LowercaseWordForward:       key.NewBinding(key.WithKeys("ctrl+alt+l")),
		CapitalizeWordForward:      key.NewBinding(key.WithKeys("ctrl+alt+c")),
		TransposeCharacterBackward: key.NewBinding(key.WithKeys("ctrl+t")),
	}

	// Ensure globalTheme is initialized (for tests)
	if globalTheme == nil {
		globalTheme = NewTheme()
	}

	prompt := PromptComponent{
		TextArea:       ta,
		Height:         height,
		Width:          width,
		ExpandedHeight: 10,           // Default expanded height, can be overridden by config
		ViCurrentMode:  ViModeInsert, // Start in insert mode
		viPendingOp:    "",           // No pending operation
		viNormalKeyMap: viNormalKeyMap,
		viInsertKeyMap: viInsertKeyMap,
		Style: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(globalTheme.PromptOnBorder). // Use theme's on border for insert mode
			Width(width).
			Height(height),
	}

	// Set insert mode keymap
	prompt.TextArea.KeyMap = viInsertKeyMap

	return prompt
}

// SetWidth updates the width of the prompt component
func (p *PromptComponent) SetWidth(width int) {
	p.Width = width
	p.Style = p.Style.Width(width)
	p.TextArea.SetWidth(width - 2)
}

// SetHeight updates the height of the prompt component
// Height is constrained to MaxHeight (50% of screen)
func (p *PromptComponent) SetHeight(height int) {
	// Apply max height constraint if set
	if p.MaxHeight > 0 && height > p.MaxHeight {
		height = p.MaxHeight
	}
	p.Height = height
	p.Style = p.Style.Height(height)
	p.TextArea.SetHeight(height)
}

// SetScreenHeight updates the screen height and recalculates max height
func (p *PromptComponent) SetScreenHeight(screenHeight int) {
	p.ScreenHeight = screenHeight
	// Max height is 50% of screen height
	p.MaxHeight = screenHeight / 2
	// Re-apply height constraint
	if p.Height > p.MaxHeight {
		p.SetHeight(p.Height)
	}
}

// SetExpandedHeight sets the height the prompt grows to when content is multiline
func (p *PromptComponent) SetExpandedHeight(height int) {
	p.ExpandedHeight = height
}

// countVisualLines returns the number of visual lines a (possibly multi-line)
// string occupies when rendered. Each \n-separated line counts as one row
// minimum. Empty strings count as one line.
func countVisualLines(s string) int {
	if s == "" {
		return 1
	}
	return strings.Count(s, "\n") + 1
}

// CalculateDesiredHeight returns the desired height based on content
// When user input is more than one line (including wrapped lines), grows to ExpandedHeight lines (if screen allows)
// Goes back to 2-line height when in scroll mode or when prompt is cleared
func (p *PromptComponent) CalculateDesiredHeight() int {
	// Scroll mode always minimizes to 2 lines
	if p.ViCurrentMode == ViModeScroll {
		return 2
	}

	// In answering mode, size for: title + question + options (accounting for word-wrap)
	if p.answering != nil && p.answering.Current < len(p.answering.Questions) {
		q := p.answering.Questions[p.answering.Current]

		// Content width inside the border
		contentWidth := p.Width - 2
		if contentWidth <= 0 {
			contentWidth = 1
		}
		// Options are indented by 4 chars ("▶ " or "    ")
		optionWidth := contentWidth - 4
		if optionWidth <= 0 {
			optionWidth = 1
		}

		// 1 title + 1 blank + question visual lines + sum of option visual lines
		h := 2

		// Count visual lines for the displayed question text. One display
		// function, used by both height and render, so a document cannot be
		// sized for its summary and then rendered in full (R5, e1146).
		p.answering.renderMax = p.MaxHeight
		displayText := answeringQuestionDisplay(p.answering, &q, contentWidth)
		h += countVisualLines(displayText)

		if p.answering.Consent {
			// A consent gate is a YESNO question: caption + hint, no option rows.
			h += countVisualLines(consentCaption(&q, p.answering.YesNoInput, contentWidth))
			h += countVisualLines(consentHint(p.answering, &q, contentWidth))
		} else {
			// Count visual lines for each option
			for _, opt := range q.Options {
				h += countVisualLines(wordwrap.String(opt, optionWidth))
			}
		}

		if p.MaxHeight > 0 && h > p.MaxHeight {
			return p.MaxHeight
		}
		return h
	}

	value := p.TextArea.Value()

	// Return to minimum height (2 lines) when prompt is cleared (empty)
	if value == "" {
		return p.withParkedHint(2)
	}

	// Calculate the number of visual lines (accounting for word wrap)
	// The textarea width minus some padding for the cursor
	textWidth := p.Width - 4 // Account for borders and cursor
	if textWidth <= 0 {
		textWidth = 1
	}

	visualLines := 0
	for _, line := range strings.Split(value, "\n") {
		if len(line) == 0 {
			visualLines++
		} else {
			// Calculate how many visual rows this line takes
			visualLines += (len(line) + textWidth - 1) / textWidth
		}
	}

	// Return to minimum height (2 lines) when content fits in a single line
	if visualLines <= 1 {
		return p.withParkedHint(2)
	}

	// When content is more than one line, grow to ExpandedHeight
	expandedHeight := p.ExpandedHeight
	if expandedHeight <= 0 {
		expandedHeight = 10 // Fallback default
	}

	// Apply max height constraint (50% of screen height)
	if p.MaxHeight > 0 && expandedHeight > p.MaxHeight {
		return p.MaxHeight
	}

	return p.withParkedHint(expandedHeight)
}

// withParkedHint grows a desired height by the rendered parked-gate hint line,
// so the hint cannot push the layout past its allotted space.
func (p PromptComponent) withParkedHint(height int) int {
	if p.PendingAnsweringCount() == 0 {
		return height
	}
	height++
	if p.MaxHeight > 0 && height > p.MaxHeight {
		return p.MaxHeight
	}
	return height
}

// SetValue sets the text value of the prompt
func (p *PromptComponent) SetValue(value string) {
	p.TextArea.SetValue(value)
}

// Value returns the current text value
func (p PromptComponent) Value() string {
	return p.TextArea.Value()
}

// Focus gives focus to the prompt
func (p *PromptComponent) Focus() {
	p.TextArea.Focus()
}

// Blur removes focus from the prompt
func (p *PromptComponent) Blur() {
	p.TextArea.Blur()
}

// EnterViNormalMode switches to vi normal mode (for navigation)
func (p *PromptComponent) EnterViNormalMode() {
	p.ViCurrentMode = ViModeNormal
	p.viPendingOp = ""
	p.TextArea.KeyMap = p.viNormalKeyMap
	p.TextArea.Placeholder = "i for insert mode, : for commands, ↑↓ for history"
	p.updateViModeStyle()
}

// EnterViInsertMode switches to vi insert mode
func (p *PromptComponent) EnterViInsertMode() {
	p.ViCurrentMode = ViModeInsert
	p.viPendingOp = ""
	p.TextArea.KeyMap = p.viInsertKeyMap
	p.TextArea.Placeholder = PlaceholderDefault
	p.updateViModeStyle()
}

// EnterViCommandLineMode switches to vi command-line mode
func (p *PromptComponent) EnterViCommandLineMode() {
	p.ViCurrentMode = ViModeCommandLine
	p.viPendingOp = ""
	// Use insert keymap for command-line editing
	p.TextArea.KeyMap = p.viInsertKeyMap
	p.TextArea.Placeholder = "Enter command below..."
	p.updateViModeStyle()
}

// IsViNormalMode returns true if in vi normal mode
func (p PromptComponent) IsViNormalMode() bool {
	return p.ViCurrentMode == ViModeNormal
}

// IsViInsertMode returns true if in vi insert mode
func (p PromptComponent) IsViInsertMode() bool {
	return p.ViCurrentMode == ViModeInsert
}

// IsViCommandLineMode returns true if in vi command-line mode
func (p PromptComponent) IsViCommandLineMode() bool {
	return p.ViCurrentMode == ViModeCommandLine
}

// EnterViLearningMode switches to vi learning mode
func (p *PromptComponent) EnterViLearningMode() {
	p.ViCurrentMode = ViModeLearning
	p.viPendingOp = ""
	// Use insert keymap for learning mode editing
	p.TextArea.KeyMap = p.viInsertKeyMap
	p.TextArea.Placeholder = "Enter learning note (will be appended to project's memory file)"
	p.updateViModeStyle()
}

// IsViLearningMode returns true if in vi learning mode
func (p PromptComponent) IsViLearningMode() bool {
	return p.ViCurrentMode == ViModeLearning
}

// EnterViScrollMode switches to vi scroll mode (for scrolling chat history)
func (p *PromptComponent) EnterViScrollMode() {
	p.ViCurrentMode = ViModeScroll
	p.viPendingOp = ""
	// Use normal keymap for scroll mode (no text editing)
	p.TextArea.KeyMap = p.viNormalKeyMap
	p.TextArea.Placeholder = "G for bottom | j/k to scroll | CTRL-f/b & d/u as in vi | i/:/ESC to stop scrolling"
	p.updateViModeStyle()
}

// IsViScrollMode returns true if in vi scroll mode
func (p PromptComponent) IsViScrollMode() bool {
	return p.ViCurrentMode == ViModeScroll
}

// ViModeStatus returns current vi mode status for display components
func (p PromptComponent) ViModeStatus() (enabled bool, mode string, pending string) {
	return true, p.ViCurrentMode, p.viPendingOp
}

// HandleZhengmingPending parses a ZhengmingPendingMsg and states it in
// answering mode.
//
// It never clobbers an unanswered request: if another gate is already open, the
// new one is queued behind it and becomes active when the current one is
// resolved. A Ruler gate may only be considered satisfied when the Ruler acted
// on that specific request, so dropping one on the floor is not allowed.
func (p *PromptComponent) HandleZhengmingPending(msg court.ZhengmingPendingMsg) {
	p.ShowAnswering(answeringStateFromPending(msg))
}

// HasAnsweringRequest reports whether requestID is currently active or already
// queued in answering mode.
func (p *PromptComponent) HasAnsweringRequest(requestID string) bool {
	if p.answering != nil && !p.answering.NotARequest && p.answering.RequestID == requestID {
		return true
	}
	return p.hasPending(requestID)
}

// hasPending reports whether requestID is already queued.
func (p *PromptComponent) hasPending(requestID string) bool {
	for _, st := range p.pendingAnswering {
		if st.RequestID == requestID {
			return true
		}
	}
	return false
}

// PendingAnsweringCount returns how many Ruler requests are open behind the one
// on screen. This is the number the Ruler is told is waiting. A local affordance
// lives in its own slot and is never counted.
func (p *PromptComponent) PendingAnsweringCount() int {
	return len(p.pendingAnswering)
}

// RotateAnswering switches the screen to the next (or previous) open request,
// sending the one on screen to the back of the queue. Every open request is
// therefore selectable: a Ruler facing several pending decisions can choose
// which to answer first instead of being forced through them in arrival order.
// When no request is on screen (the Ruler parked the last one, or a local menu
// is showing) rotation brings a request back. Reports whether anything changed.
func (p *PromptComponent) RotateAnswering(forward bool) bool {
	if p.answering == nil || p.answering.NotARequest {
		if len(p.pendingAnswering) == 0 {
			return false
		}
		p.pendingMenu = nil // a request takes the screen; the menu is regenerable
		next := p.pendingAnswering[0]
		p.pendingAnswering = p.pendingAnswering[1:]
		p.activateAnswering(next)
		return true
	}
	if len(p.pendingAnswering) == 0 {
		return false
	}
	if forward {
		p.pendingAnswering = append(p.pendingAnswering, p.answering)
		p.answering = p.pendingAnswering[0]
		p.pendingAnswering = p.pendingAnswering[1:]
	} else {
		last := p.pendingAnswering[len(p.pendingAnswering)-1]
		p.pendingAnswering = p.pendingAnswering[:len(p.pendingAnswering)-1]
		p.pendingAnswering = append([]*AnsweringState{p.answering}, p.pendingAnswering...)
		p.answering = last
	}
	p.viPendingOp = ""
	p.syncAnsweringMode()
	return true
}

// RenderedConsentGate reports whether the prompt is showing a rendered
// consent-class gate (a Ruler YESNO question). The class comes from the state's
// Consent bit — set only by answeringStateFromPending for a Court gate — never
// from an empty Kind, so a locally-built state or a NotARequest menu is never
// consent-class and keeps its option rows, plain-Enter answering and heights.
// A gate counts only once rendered (R1).
func (p *PromptComponent) RenderedConsentGate() bool {
	return p.answering != nil && p.answering.RequestID == p.renderedAnsweringRequest && p.answering.Consent
}

// ActiveAnsweringRequest returns the Ruler request on screen, or "" when none is
// (nothing is open, a request is only parked, or a local menu is showing).
func (p *PromptComponent) ActiveAnsweringRequest() string {
	if p.answering == nil || p.answering.NotARequest {
		return ""
	}
	return p.answering.RequestID
}

// OpenAnsweringRequests returns the IDs of every state this prompt holds — the
// one on screen first, then queued requests, then a held local affordance. Used
// to assert nothing was silently dropped.
func (p *PromptComponent) OpenAnsweringRequests() []string {
	var out []string
	if p.answering != nil {
		out = append(out, p.answering.RequestID)
	}
	for _, st := range p.pendingAnswering {
		out = append(out, st.RequestID)
	}
	if p.pendingMenu != nil {
		out = append(out, p.pendingMenu.RequestID)
	}
	return out
}

// OpenRulerRequests returns the IDs of the Ruler requests this prompt holds — on
// screen or queued. This is what "awaiting the Ruler's answer" means; local UI
// states are excluded by construction.
func (p *PromptComponent) OpenRulerRequests() []string {
	var out []string
	if p.answering != nil && !p.answering.NotARequest {
		out = append(out, p.answering.RequestID)
	}
	for _, st := range p.pendingAnswering {
		out = append(out, st.RequestID)
	}
	return out
}

// ShowAnswering states a Ruler request without clobbering an open one. A request
// always outranks a local affordance for the screen: the newcomer is shown and a
// menu is moved to its own slot. If another request already owns the screen the
// newcomer is queued behind it, so a new request can never retire an unanswered
// one.
func (p *PromptComponent) ShowAnswering(state *AnsweringState) {
	if state == nil {
		return
	}
	if p.answering == nil {
		p.activateAnswering(state)
		return
	}
	if p.answering.NotARequest {
		p.pendingMenu = p.answering
		p.activateAnswering(state)
		return
	}
	if p.answering.RequestID == state.RequestID || p.hasPending(state.RequestID) {
		return
	}
	p.pendingAnswering = append(p.pendingAnswering, state)
}

// EnterAnsweringMode displays a state. Local affordances (NotARequest) are
// routed through ShowMenu so they can never masquerade as a request; real
// requests go through ShowAnswering, which preserves anything already open.
func (p *PromptComponent) EnterAnsweringMode(state *AnsweringState) {
	if state == nil {
		return
	}
	if state.NotARequest {
		p.ShowMenu(state)
		return
	}
	p.ShowAnswering(state)
}

// ShowMenu shows a local UI affordance (the edict action menu). It is not a
// Ruler request: it lives in its own slot, is never counted, listed, or selected
// as one, and can neither displace an open request nor be stranded by the
// request set. A request always keeps the screen; the menu waits in the slot and
// is dropped as soon as no request needs the screen (it is regenerable with
// :edict). At most one menu is retained, so reopening refreshes it.
func (p *PromptComponent) ShowMenu(state *AnsweringState) {
	if state == nil {
		return
	}
	state.NotARequest = true
	if p.answering == nil {
		p.activateAnswering(state)
		return
	}
	if p.answering.NotARequest {
		p.activateAnswering(state)
		return
	}
	// A request owns the screen: hold the menu aside without displacing it.
	p.pendingMenu = state
}

// activateAnswering makes state the one on screen. The newly shown state is
// not yet rendered: answering input stays refused until View has drawn it
// (R1, e1138), so a gate can never be answered in the frame before the Ruler
// could see it.
func (p *PromptComponent) activateAnswering(state *AnsweringState) {
	p.answering = state
	p.renderedAnsweringRequest = ""
	p.ViCurrentMode = ViModeAnswering
	p.viPendingOp = ""
	p.TextArea.Blur()
	p.Style = p.Style.BorderForeground(globalTheme.PromptOnBorder)
}

// promoteNextAnswering brings the next queued request on screen when none is.
// When no request remains the prompt returns to the typable state and any held
// menu is discarded, so no state is ever held while nothing is shown.
func (p *PromptComponent) promoteNextAnswering() {
	if p.answering != nil {
		return
	}
	if len(p.pendingAnswering) > 0 {
		next := p.pendingAnswering[0]
		p.pendingAnswering = p.pendingAnswering[1:]
		p.pendingMenu = nil
		p.activateAnswering(next)
		return
	}
	p.pendingMenu = nil
	p.EnterViInsertMode()
	p.TextArea.Focus()
}

// syncAnsweringMode makes the prompt's vi mode match whether something is on
// screen.
func (p *PromptComponent) syncAnsweringMode() {
	if p.answering != nil {
		p.ViCurrentMode = ViModeAnswering
		p.TextArea.Blur()
		p.Style = p.Style.BorderForeground(globalTheme.PromptOnBorder)
		return
	}
	p.EnterViInsertMode()
	p.TextArea.Focus()
}

// ParkAnswering takes requestID off screen without retiring it: the Ruler chose
// an intermediate action (Chat) and has not acted on the request yet. The
// request stays open. If another request is queued it takes the screen so it
// stays visible and reachable; the parked request goes to the back of the queue.
// When it is the only open request, the typable prompt answers it.
func (p *PromptComponent) ParkAnswering(requestID string) {
	if p.answering == nil || p.answering.RequestID != requestID {
		return
	}
	parked := p.answering
	p.answering = nil
	// The parked request must not be re-promoted onto the screen it just left:
	// only a *different* waiting request may take over.
	if len(p.pendingAnswering) > 0 {
		next := p.pendingAnswering[0]
		p.pendingAnswering = p.pendingAnswering[1:]
		p.pendingAnswering = append(p.pendingAnswering, parked)
		p.pendingMenu = nil
		p.activateAnswering(next)
		return
	}
	p.pendingAnswering = append(p.pendingAnswering, parked)
	p.pendingMenu = nil
	p.EnterViInsertMode()
	p.TextArea.Focus()
}

// ResolveAnswering retires requestID — the Ruler acted on it (answered,
// cancelled, or rewrote it). If it was on screen and another request is queued,
// that one takes the screen so it stays answerable; otherwise the prompt returns
// to the typable state. A menu is discarded rather than revived, so nothing is
// ever held while nothing is shown.
func (p *PromptComponent) ResolveAnswering(requestID string) {
	p.pendingAnswering = removeAnswering(p.pendingAnswering, requestID)
	if p.pendingMenu != nil && p.pendingMenu.RequestID == requestID {
		p.pendingMenu = nil
	}
	if p.answering == nil || p.answering.RequestID != requestID {
		return
	}
	p.answering = nil
	p.promoteNextAnswering()
}

// removeAnswering returns states without requestID.
func removeAnswering(states []*AnsweringState, requestID string) []*AnsweringState {
	out := states[:0]
	for _, st := range states {
		if st.RequestID != requestID {
			out = append(out, st)
		}
	}
	return out
}

// updateViModeStyle updates the border color based on vi mode state
// Uses globalTheme.promptOnBorder when focused on prompt (INSERT/COMMAND/LEARNING)
// Uses globalTheme.promptOffBorder when focused away from prompt (NORMAL/VISUAL/SCROLL)
func (p *PromptComponent) updateViModeStyle() {
	switch p.ViCurrentMode {
	case ViModeInsert, ViModeNormal, ViModeLearning:
		// Focus on prompt input - use "on" border
		p.Style = p.Style.BorderForeground(globalTheme.PromptOnBorder)
	default:
		// Focus away from prompt (NORMAL/VISUAL/SCROLL/etc) - use "off" border
		p.Style = p.Style.BorderForeground(globalTheme.PromptOffBorder)
	}
}

// handleViCommand processes vi commands like dd, dw, cc, cw, etc.
func (p *PromptComponent) handleViCommand(key string) (bool, tea.Cmd) {
	// Handle pending operations
	if p.viPendingOp != "" {
		command := p.viPendingOp + key
		p.viPendingOp = "" // Clear pending operation

		switch command {
		case "dd":
			// Delete current line
			return p.deleteCurrentLine()
		case "dw":
			// Delete word forward
			return p.deleteWordForward()
		case "db":
			// Delete word backward
			var cmd tea.Cmd
			p.TextArea, cmd = p.TextArea.Update(tea.KeyMsg{Type: tea.KeyCtrlW})
			return true, cmd
		case "d$", "dD":
			// Delete to end of line
			var cmd tea.Cmd
			p.TextArea, cmd = p.TextArea.Update(tea.KeyMsg{Type: tea.KeyCtrlK})
			return true, cmd
		case "d0", "d^":
			// Delete to beginning of line
			var cmd tea.Cmd
			p.TextArea, cmd = p.TextArea.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
			return true, cmd
		case "cc":
			// Change current line (delete line and enter insert mode)
			handled, cmd := p.deleteCurrentLine()
			if handled {
				p.EnterViInsertMode()
			}
			return handled, cmd
		case "cw":
			// Change word forward (delete word and enter insert mode)
			handled, cmd := p.deleteWordForward()
			if handled {
				p.EnterViInsertMode()
			}
			return handled, cmd
		case "cb":
			// Change word backward (delete word and enter insert mode)
			var cmd tea.Cmd
			p.TextArea, cmd = p.TextArea.Update(tea.KeyMsg{Type: tea.KeyCtrlW})
			p.EnterViInsertMode()
			return true, cmd
		case "c$", "cD":
			// Change to end of line
			var cmd tea.Cmd
			p.TextArea, cmd = p.TextArea.Update(tea.KeyMsg{Type: tea.KeyCtrlK})
			p.EnterViInsertMode()
			return true, cmd
		case "c0", "c^":
			// Change to beginning of line
			var cmd tea.Cmd
			p.TextArea, cmd = p.TextArea.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
			p.EnterViInsertMode()
			return true, cmd
		default:
			// Unknown command, ignore
			return false, nil
		}
	}

	// Check if this is the start of a compound command
	if key == "d" || key == "c" {
		p.viPendingOp = key
		return true, nil
	}

	return false, nil
}

// deleteCurrentLine deletes the current line
func (p *PromptComponent) deleteCurrentLine() (bool, tea.Cmd) {
	lines := strings.Split(p.TextArea.Value(), "\n")
	row := p.TextArea.Line()
	lineInfo := p.TextArea.LineInfo()
	col := lineInfo.StartColumn + lineInfo.ColumnOffset

	if row >= 0 && row < len(lines) {
		// Delete the current line
		newLines := append(lines[:row], lines[row+1:]...)
		newValue := strings.Join(newLines, "\n")
		p.TextArea.SetValue(newValue)

		// Determine target row after deletion
		targetRow := row
		if targetRow >= len(newLines) {
			targetRow = len(newLines) - 1
		}
		if targetRow < 0 {
			targetRow = 0
		}

		// Determine target column, clamped to line length
		targetCol := 0
		if targetRow >= 0 && targetRow < len(newLines) {
			if col < len(newLines[targetRow]) {
				targetCol = col
			} else {
				targetCol = len(newLines[targetRow])
			}
		}

		// Move cursor to target row
		p.TextArea.SetCursor(0)
		currentRow := p.TextArea.Line()
		for currentRow > targetRow {
			p.TextArea.CursorUp()
			currentRow = p.TextArea.Line()
		}
		for currentRow < targetRow {
			p.TextArea.CursorDown()
			currentRow = p.TextArea.Line()
		}

		// Set cursor to target column
		p.TextArea.SetCursor(targetCol)

		return true, nil
	}

	return false, nil
}

// deleteWordForward deletes from cursor to the end of the current word
func (p *PromptComponent) deleteWordForward() (bool, tea.Cmd) {
	value := p.TextArea.Value()
	if len(value) == 0 {
		return false, nil
	}

	// Get cursor position
	lineInfo := p.TextArea.LineInfo()
	row := p.TextArea.Line()
	col := lineInfo.ColumnOffset

	// Split into lines
	lines := strings.Split(value, "\n")
	if row < 0 || row >= len(lines) {
		return false, nil
	}

	currentLine := lines[row]
	if col >= len(currentLine) {
		// At end of line, delete the newline if there's a next line
		if row < len(lines)-1 {
			lines[row] = currentLine + lines[row+1]
			lines = append(lines[:row+1], lines[row+2:]...)
			newValue := strings.Join(lines, "\n")
			p.TextArea.SetValue(newValue)

			// Restore cursor position
			p.TextArea.SetCursor(0)
			currentRow := p.TextArea.Line()
			for currentRow < row {
				p.TextArea.CursorDown()
				currentRow = p.TextArea.Line()
			}
			p.TextArea.SetCursor(col)
			return true, nil
		}
		return false, nil
	}

	// Find the end of the current word
	endCol := col

	// Skip any leading whitespace
	for endCol < len(currentLine) && (currentLine[endCol] == ' ' || currentLine[endCol] == '\t') {
		endCol++
	}

	// Now find the end of the word
	if endCol < len(currentLine) {
		for endCol < len(currentLine) && currentLine[endCol] != ' ' && currentLine[endCol] != '\t' {
			endCol++
		}
	}

	// If we didn't move at all, just delete one character
	if endCol == col {
		endCol = col + 1
	}

	// Delete from col to endCol
	newLine := currentLine[:col] + currentLine[endCol:]
	lines[row] = newLine
	newValue := strings.Join(lines, "\n")
	p.TextArea.SetValue(newValue)

	// Restore cursor position
	p.TextArea.SetCursor(0)
	currentRow := p.TextArea.Line()
	for currentRow < row {
		p.TextArea.CursorDown()
		currentRow = p.TextArea.Line()
	}
	// Set cursor to the column position
	targetCol := col
	if targetCol > len(lines[row]) {
		targetCol = len(lines[row])
	}
	p.TextArea.SetCursor(targetCol)

	return true, nil
}

// wordBackward moves the cursor one word to the left using the textarea public API.
// This replaces the built-in textarea wordLeft() which has an infinite loop bug
// when the cursor is at (0,0) with an empty buffer or leading whitespace.
func (p *PromptComponent) wordBackward() {
	value := p.TextArea.Value()
	if value == "" {
		return
	}

	lines := strings.Split(value, "\n")
	row := p.TextArea.Line()
	lineInfo := p.TextArea.LineInfo()
	col := lineInfo.StartColumn + lineInfo.ColumnOffset

	// Already at the very beginning
	if row == 0 && col == 0 {
		return
	}

	for {
		// Move left by one character
		if col > 0 {
			col--
		} else if row > 0 {
			// Move to end of previous line
			row--
			col = len(lines[row])
			continue
		} else {
			// At (0,0), can't go further
			return
		}

		// Skip whitespace: if current char is not whitespace, we've found a word
		if col < len(lines[row]) && !unicode.IsSpace(rune(lines[row][col])) {
			break
		}
	}

	// Now skip backwards over the word (non-whitespace chars)
	for col > 0 && !unicode.IsSpace(rune(lines[row][col-1])) {
		col--
	}

	// Position the cursor
	p.TextArea.SetCursor(0)
	currentRow := p.TextArea.Line()
	for currentRow > row {
		p.TextArea.CursorUp()
		currentRow = p.TextArea.Line()
	}
	for currentRow < row {
		p.TextArea.CursorDown()
		currentRow = p.TextArea.Line()
	}
	p.TextArea.SetCursor(col)
}

// Update handles messages for the prompt component
func (p PromptComponent) Update(msg interface{}) (PromptComponent, tea.Cmd) {
	var cmd tea.Cmd

	if keyMsg, ok := msg.(tea.KeyMsg); ok {
		// Answering input is accepted only for a gate that has actually been
		// drawn. A gate that is armed but not on screen must never consume a
		// keystroke as its answer (R1, e1138): the interception is conditional
		// on the gate having been rendered, so "armed but invisible" is not
		// answerable rather than merely discouraged.
		if p.answering != nil && p.answering.RequestID == p.renderedAnsweringRequest {
			return p.updateAnswering(keyMsg)
		}
		// No gate is on screen but some are parked (the Ruler chose Chat on the
		// last one). Offer the same switch keys so those gates stay reachable
		// instead of becoming invisible.
		if p.PendingAnsweringCount() > 0 {
			switch keyMsg.String() {
			case "ctrl+n":
				p.RotateAnswering(true)
				return p, nil
			case "ctrl+p":
				p.RotateAnswering(false)
				return p, nil
			}
		}
		if p.IsViInsertMode() || p.IsViNormalMode() {
			// Shift+Enter inserts a newline instead of submitting
			if keyMsg.Type == tea.KeyEnter && keyMsg.Alt {
				p.TextArea.InsertString("\n")
				return p, nil
			}
			if keyMsg.Type == tea.KeyEnter && !keyMsg.Alt {
				promptContent := strings.TrimSpace(p.TextArea.Value())
				if promptContent != "" {
					p.TextArea.SetValue("")
					p.TextArea.SetCursor(0)
					return p, func() tea.Msg { return SubmitPromptMsg{Prompt: promptContent} }
				}
				// If prompt is empty, consume the Enter key
				return p, nil
			}
		}
		// Intercept word-backward to bypass the buggy textarea.wordLeft()
		if p.IsViInsertMode() && keyMsg.String() == "alt+left" {
			p.wordBackward()
			return p, nil
		}
		if p.IsViNormalMode() {
			keyStr := keyMsg.String()

			// Always allow arrow keys and navigation keys, regardless of mode
			navigationKeys := map[string]bool{
				"up": true, "down": true, "left": true, "right": true,
				"home": true, "end": true,
				"pgup": true, "pgdown": true,
			}

			// If it's a navigation key, pass it through immediately
			if navigationKeys[keyStr] {
				p.TextArea, cmd = p.TextArea.Update(msg)
				return p, cmd
			}

			// Handle vi commands (d, c, dd, dw, cc, cw, etc.)
			handled, viCmd := p.handleViCommand(keyStr)
			if handled {
				return p, viCmd
			}

			// Intercept "b" (word-backward) to bypass the buggy textarea.wordLeft()
			if keyStr == "b" && p.viPendingOp == "" {
				p.wordBackward()
				return p, nil
			}

			// Allow only specific navigation and command keys in normal mode
			allowedKeys := map[string]bool{
				// Navigation (vi keys)
				"h": true, "j": true, "k": true, "l": true,
				"w": true, "b": true, "e": true,
				"0": true, "^": true, "$": true,
				"gg": true, "G": true,
				// Deletion (single character)
				"x": true, "X": true,
				// Capital commands
				"D": true, // Delete to end of line
				// Other
				"p": true,                                                        // paste
				":": true,                                                        // command mode (handled in tui.go)
				"i": true, "I": true, "a": true, "A": true, "o": true, "O": true, // insert mode triggers
			}

			// If it's not an allowed key and it's a single character (potential text input),
			// ignore it to prevent text insertion in normal mode
			if !allowedKeys[keyStr] && len(keyStr) == 1 && p.viPendingOp == "" {
				// Ignore this key in normal mode
				return p, nil
			}
		}
	}

	p.TextArea, cmd = p.TextArea.Update(msg)
	return p, cmd
}

// View renders the prompt component. It records which gate was actually drawn:
// answering input is accepted only for a gate that has been rendered (R1,
// e1138), so an armed-but-invisible gate cannot consume a keystroke.
func (p *PromptComponent) View() string {
	if p.answering != nil {
		p.renderedAnsweringRequest = p.answering.RequestID
		return p.viewAnswering()
	}
	p.renderedAnsweringRequest = ""
	content := p.TextArea.View()
	// Parked gates are still open requests. Say so on the typable prompt so the
	// Ruler knows a decision is outstanding and how to get back to it.
	if n := p.PendingAnsweringCount(); n > 0 {
		hint := fmt.Sprintf("⏳ %d Ruler request(s) awaiting an answer — ctrl+n to switch, :gates to list", n)
		content = hint + "\n" + content
	}
	return p.Style.Render(wordwrap.String(content, p.Width))
}

// viewAnswering renders the answering mode UI
func (p PromptComponent) viewAnswering() string {
	a := p.answering
	if a.Current >= len(a.Questions) {
		return p.Style.Render("Submitting answers...")
	}
	q := a.Questions[a.Current]

	contentWidth := p.Width - 2
	if contentWidth <= 0 {
		contentWidth = 1
	}
	optionWidth := contentWidth - 4
	if optionWidth <= 0 {
		optionWidth = 1
	}

	var b strings.Builder
	// Title. A queued-request count keeps further open requests visible: they are
	// not hidden behind the one on screen, they are simply answered in turn. The
	// count speaks only of Ruler requests — a local affordance is never "waiting".
	title := a.Title
	if n := p.PendingAnsweringCount(); n > 0 {
		title = fmt.Sprintf("%s (+%d waiting)", title, n)
	}
	b.WriteString(lipgloss.NewStyle().Bold(true).Render(title))
	b.WriteByte('\n')

	// A consent gate is a YESNO question: caption, then the document body, then
	// the hint. Its option rows are not rendered and no Chat option exists
	// (§3). An ordinary gate renders its question and option rows as before.
	if a.Consent {
		b.WriteString(consentCaption(&q, a.YesNoInput, contentWidth))
		b.WriteByte('\n')
		a.renderMax = p.MaxHeight
		displayText := answeringQuestionDisplay(a, &q, contentWidth)
		b.WriteString(displayText)
		b.WriteByte('\n')
		b.WriteString(lipgloss.NewStyle().Bold(true).Render(consentHint(a, &q, contentWidth)))
		return p.Style.Render(b.String())
	}

	// Question text for an ordinary gate. A consent gate never reaches here —
	// it returned above with its YESNO caption and document body.
	a.renderMax = p.MaxHeight
	displayText := answeringQuestionDisplay(a, &q, contentWidth)
	b.WriteString(displayText)
	b.WriteByte('\n')

	// Render options
	for i, opt := range q.Options {
		wrappedOpt := wordwrap.String(opt, optionWidth)
		if i == q.Selected {
			b.WriteString(lipgloss.NewStyle().Bold(true).Foreground(globalTheme.PromptOnBorder).Render(fmt.Sprintf("  ▶ %s", wrappedOpt)))
		} else {
			b.WriteString(fmt.Sprintf("    %s", wrappedOpt))
		}
		if i < len(q.Options)-1 {
			b.WriteByte('\n')
		}
	}

	return p.Style.Render(b.String())
}

// updateAnswering handles key input in answering mode
func (p PromptComponent) updateAnswering(keyMsg tea.KeyMsg) (PromptComponent, tea.Cmd) {
	a := p.answering
	if a == nil || a.Current >= len(a.Questions) {
		return p, nil
	}
	q := &a.Questions[a.Current]

	// Option selection mode
	totalOptions := len(q.Options)
	key := keyMsg.String()
	// A consent gate is a YESNO question: y/n choose, Enter confirms, Esc
	// dismisses. It renders no option rows, so the cursor keys (j/k/up/down)
	// have nothing to move and stay inert — moving a cursor must never answer.
	if a.Consent {
		switch key {
		case "y", "Y":
			a.YesNoInput = "y"
			a.ConsentHint = false
			return p, nil
		case "n", "N":
			a.YesNoInput = "n"
			a.ConsentHint = false
			return p, nil
		case "backspace", "ctrl+h":
			a.YesNoInput = ""
			return p, nil
		case "enter":
			// A bare Enter never answers a consent gate: refuse it and say what
			// is required, so the refusal is legible rather than a dead key.
			if a.YesNoInput == "" {
				a.ConsentHint = true
				slog.Info("refused enter on consent gate without a pending choice", "request_id", a.RequestID)
				return p, nil
			}
			answer, ok := consentAnswerFor(a, q, a.YesNoInput)
			if !ok {
				a.ConsentHint = true
				return p, nil
			}
			slog.Info("consent gate answered", "request_id", a.RequestID, "answer", answer)
			return p.advanceAnswer(answer)
		case "esc":
			return p, func() tea.Msg { return AnsweringCancelMsg{RequestID: a.RequestID} }
		case "ctrl+n":
			p.RotateAnswering(true)
			return p, nil
		case "ctrl+p":
			p.RotateAnswering(false)
			return p, nil
		}
		// ctrl+y is retired for consent gates and every other unbound key
		// answers nothing.
		return p, nil
	}

	switch key {
	case "j", "down":
		q.Selected = (q.Selected + 1) % totalOptions
	case "k", "up":
		q.Selected = (q.Selected - 1 + totalOptions) % totalOptions
	case "enter":
		slog.Info("User hit enter in answering", "selected", q.Selected, "len", len(q.Options))
		return p.commitAnswer(a, q)
	case "esc":
		return p, func() tea.Msg { return AnsweringCancelMsg{RequestID: a.RequestID} }
	case "ctrl+n":
		// Switch to the next open gate (see RotateAnswering).
		p.RotateAnswering(true)
		return p, nil
	case "ctrl+p":
		p.RotateAnswering(false)
		return p, nil
	}
	return p, nil
}

// commitAnswer applies the selected option: Chat arms chat capture, anything
// else is recorded as the answer.
func (p PromptComponent) commitAnswer(a *AnsweringState, q *AnsweringQuestion) (PromptComponent, tea.Cmd) {
	if q.Options[q.Selected] == "Chat" {
		requestID := a.RequestID
		return p, func() tea.Msg {
			return AnsweringChatMsg{RequestID: requestID}
		}
	}
	return p.advanceAnswer(q.Options[q.Selected])
}

// advanceAnswer records the answer and moves to the next question or completes
func (p PromptComponent) advanceAnswer(answer string) (PromptComponent, tea.Cmd) {
	a := p.answering
	a.Answers[a.Current] = answer
	a.Current++
	// The pending choice and the refusal flag belong to the question they were
	// made for: clearing them on advance keeps a consent gate's state
	// per-question, so question 2 never inherits question 1's y (a bare Enter on
	// it would otherwise commit a by-inheritance answer — the accident R2
	// exists to prevent) and the caption shows no stale choice.
	a.YesNoInput = ""
	a.ConsentHint = false

	if a.Current >= len(a.Questions) {
		answers := make([]string, len(a.Answers))
		copy(answers, a.Answers)
		requestID := a.RequestID
		return p, func() tea.Msg {
			return AnsweredMsg{RequestID: requestID, Answers: answers}
		}
	}
	return p, nil
}
