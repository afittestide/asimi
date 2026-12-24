package main

import (
	"strings"
	"sync/atomic"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/lipgloss"

	"github.com/afittestide/asimi/internal/utils"
)

// glyphEntry is one row of the glyph table: the fancy column (today's emoji
// or icon) and the plain column (ASCII only). One place to consult, one place
// to change.
type glyphEntry struct {
	fancy string
	plain string
}

// String returns the column for the current mode.
func (g glyphEntry) String() string {
	if fancyMode.Load() {
		return g.fancy
	}
	return g.plain
}

// fancyMode selects the glyph column. It is fixed once at startup by SetFancy;
// there is no live toggle. The zero value would be plain, so init sets the
// default to fancy.
var fancyMode atomic.Bool

func init() {
	SetFancy(true)
}

// SetFancy fixes the glyph column for the process: true keeps emoji and icons,
// false selects the plain ASCII column. Call it at startup before any render.
func SetFancy(on bool) {
	fancyMode.Store(on)
}

// The glyph table. Call sites render these entries, never string literals.
var (
	glyphCheck    = glyphEntry{fancy: "✓", plain: "+"}
	glyphCross    = glyphEntry{fancy: "✗", plain: "x"}
	glyphScroll   = glyphEntry{fancy: "📜", plain: "#"}
	glyphRevision = glyphEntry{fancy: "✎", plain: "*"}

	// glyphHourglass marks work the client is waiting on, such as an
	// outstanding Ruler request.
	glyphHourglass = glyphEntry{fancy: "⏳", plain: "..."}
	// glyphSelection marks the highlighted row in a list.
	glyphSelection = glyphEntry{fancy: "▶", plain: ">"}
	// glyphScale marks a consent gate, where the Ruler is asked to weigh in.
	glyphScale = glyphEntry{fancy: "⚖", plain: "!"}
	// glyphJudgeSeal marks a judge's seal on an edict row. Its plain column
	// matches the one TranslateText maps 👩‍⚖️ to, so court text and the edict
	// select window agree.
	glyphJudgeSeal = glyphEntry{fancy: "👩‍⚖️", plain: "J"}
	// glyphChancellorSeal marks a chancellor's seal on an edict row. Its plain
	// column matches TranslateText's mapping for ☯️.
	glyphChancellorSeal = glyphEntry{fancy: "☯️", plain: "C"}
	// glyphWarning marks a model in an error or diagnostic state.
	glyphWarning = glyphEntry{fancy: "⚠", plain: "!"}
	// glyphManualEntry marks a model the Ruler typed in by hand.
	glyphManualEntry = glyphEntry{fancy: "✏️", plain: "*"}
	// glyphOnScreen marks a Ruler gate that is currently on screen.
	glyphOnScreen = glyphEntry{fancy: "◉", plain: "@"}
	// glyphPromptGutter is the textarea's left gutter, printed before every
	// input line. The textarea's own default, so the table still names it.
	glyphPromptGutter = glyphEntry{fancy: "┃ ", plain: "| "}

	// Gutter scroll arrows, shown when the viewport has content off-screen.
	glyphGutterUp   = glyphEntry{fancy: "⇡", plain: "^"}
	glyphGutterDown = glyphEntry{fancy: "⇣", plain: "v"}

	// Tool-call icons, one per tool-call state.
	glyphToolScheduled = glyphEntry{fancy: "📋 ", plain: "- "}
	glyphToolExecuting = glyphEntry{fancy: "⚙️ ", plain: "* "}
	glyphToolError     = glyphEntry{fancy: "⁉️", plain: "?"}
	glyphToolDenied    = glyphEntry{fancy: "⛔︎", plain: "!"}
	glyphToolAborted   = glyphEntry{fancy: "🚫 ", plain: "x "}

	// The remaining Ruler-facing status glyphs, one row each.
	glyphError   = glyphEntry{fancy: "❌", plain: "x"}
	glyphOK      = glyphEntry{fancy: "✅", plain: "+"}
	glyphRequest = glyphEntry{fancy: "❓", plain: "?"}
	glyphWarn    = glyphEntry{fancy: "⚠️  ", plain: "!  "}
	glyphCompact = glyphEntry{fancy: "🗜️  ", plain: "[] "}
	glyphPause   = glyphEntry{fancy: "⏸️  ", plain: "||  "}
	glyphChat    = glyphEntry{fancy: "💬", plain: ">"}
	glyphNote    = glyphEntry{fancy: "📝", plain: "*"}
	glyphHammer  = glyphEntry{fancy: "🔨", plain: "*"}
	glyphForbid  = glyphEntry{fancy: "⛔", plain: "x"}
	glyphFork    = glyphEntry{fancy: "⚙", plain: "*"}
	glyphWave    = glyphEntry{fancy: "✋", plain: "x"}
	glyphWhale   = glyphEntry{fancy: "🐳", plain: "C"}
	glyphRocket  = glyphEntry{fancy: "🚀", plain: "!"}
	glyphBullet  = glyphEntry{fancy: "•", plain: "*"}
	glyphNoSeal  = glyphEntry{fancy: "○", plain: "o"}

	// Status-bar glyphs.
	glyphNoGit     = glyphEntry{fancy: "🪾no-git", plain: "no-git"}
	glyphBranch    = glyphEntry{fancy: "🌴 ", plain: "@ "}
	glyphStopwatch = glyphEntry{fancy: "⏱ ", plain: "T "}
	glyphSandbox   = glyphEntry{fancy: "🏖️ ", plain: "S "}
	glyphContainer = glyphEntry{fancy: "📦 ", plain: "C "}
	glyphHostWarn  = glyphEntry{fancy: "⚠ host", plain: "! host"}
	glyphBucket    = glyphEntry{fancy: "🪣", plain: "%"}

	// Context-bar glyphs.
	glyphContextTree    = glyphEntry{fancy: "⎿", plain: "`"}
	glyphContextFull    = glyphEntry{fancy: "⛁", plain: "#"}
	glyphContextPartial = glyphEntry{fancy: "⛀", plain: "+"}
	glyphContextFree    = glyphEntry{fancy: "⛶", plain: "."}
	glyphContextBuffer  = glyphEntry{fancy: "⛝", plain: ":"}
)

// The chat surface's prefixes: one row per prefix, so each has a fancy and a
// plain column. failureToken in chat.go is a data sentinel, not a glyph, and
// has no row here.
var (
	userPrefix            = glyphEntry{fancy: "👑  ", plain: "R   "}
	approvalPrefix        = glyphEntry{fancy: "🙋", plain: "?"}
	asimiPrefix           = glyphEntry{fancy: "🎏  ", plain: "A   "}
	completeSuccessPrefix = glyphEntry{fancy: "🐉  ", plain: "+   "}
	completeFailurePrefix = glyphEntry{fancy: "🦐  ", plain: "x   "}
	sealPrefix            = glyphEntry{fancy: "🥂  ", plain: "S   "}
	systemPrefix          = glyphEntry{fancy: "🛠️  ", plain: ">   "}
	checkPrefix           = glyphCheck
	// The tree prefixes are the daemon's output: utils composes multi-line
	// tool blocks with them and cannot import package main, so its constants
	// are the fancy column's single literal source. The client translates
	// them through TranslateText when ui.fancy is off.
	treeFinalPrefix = glyphEntry{fancy: utils.TreeFinalPrefix, plain: " `- "}
	treeMidPrefix   = glyphEntry{fancy: utils.TreeMidPrefix, plain: " | "}
	thinkingPrefix  = glyphEntry{fancy: "💭   ", plain: "~   "}

	// Court branding
	courtPrefix    = glyphEntry{fancy: "🏯  ", plain: "C   "}  // Court in session
	greetingPrefix = glyphEntry{fancy: "🏯  ", plain: "C   "}  // Greeting message block
	edictPrefix    = glyphEntry{fancy: "📜  ", plain: "#   "}  // Edict received
	ministerPrefix = glyphEntry{fancy: "🔱  ", plain: "M   "}  // Minister invoked
	ritualPrefix   = glyphEntry{fancy: "⛩️  ", plain: "T   "} // Ritual enacted

	// revisionPassPrefix labels the pass a Ruler revision opened, so a return
	// to drafting reads as a revision pass rather than the ritual resetting.
	revisionPassPrefix = glyphEntry{fancy: "✎ revision pass:", plain: "* revision pass:"}
)

// Provider icons, one row per provider in providerMeta. Unknown providers get
// the blank default in provider_meta.go.
var providerGlyphs = map[string]glyphEntry{
	"anthropic":  {fancy: "🅰️ ", plain: "An"},
	"openai":     {fancy: "🤖", plain: "AI"},
	"googleai":   {fancy: "🔷", plain: "Gm"},
	"openrouter": {fancy: "🔀", plain: "OR"},
	"ollama":     {fancy: "🦙", plain: "Ol"},
	"bedrock":    {fancy: "☁️ ", plain: "AW"},
	"vertex":     {fancy: "🗻", plain: "Vx"},
	"azure":      {fancy: "🅱️ ", plain: "Az"},
	"cohere":     {fancy: "🔗", plain: "Co"},
	"mistral":    {fancy: "🌬️", plain: "Mi"},
	"groq":       {fancy: "⚡", plain: "Gr"},
	"perplexity": {fancy: "🔍", plain: "Px"},
	"xai":        {fancy: "✖️ ", plain: "XA"},
	"deepinfra":  {fancy: "🏗️ ", plain: "DI"},
	"fireworks":  {fancy: "🎆", plain: "Fw"},
	"together":   {fancy: "🤝", plain: "To"},
}

// borderFor returns the box border for the current glyph mode: the rounded
// border in fancy, and an ASCII border built from + - | in plain.
func borderFor() lipgloss.Border {
	if fancyMode.Load() {
		return lipgloss.RoundedBorder()
	}
	return lipgloss.Border{
		Top:          "-",
		Bottom:       "-",
		Left:         "|",
		Right:        "|",
		TopLeft:      "+",
		TopRight:     "+",
		BottomLeft:   "+",
		BottomRight:  "+",
		MiddleLeft:   "+",
		MiddleRight:  "+",
		Middle:       "+",
		MiddleTop:    "+",
		MiddleBottom: "+",
	}
}

// glamourStyle selects the markdown renderer style for the current glyph
// mode: the auto style in fancy (today's look), and a style with ASCII list,
// quote, task and definition prefixes in plain. Like the glyph mode, the
// renderer is built once at startup and cached.
func glamourStyle() glamour.TermRendererOption {
	if fancyMode.Load() {
		return glamour.WithAutoStyle()
	}
	return glamour.WithStyles(plainMarkdownStyle())
}

// plainMarkdownStyle is the dark palette with every markdown marker that
// carries a glyph replaced by an ASCII equivalent.
func plainMarkdownStyle() ansi.StyleConfig {
	s := styles.DarkStyleConfig
	s.Item.BlockPrefix = "- "
	quote := "| "
	s.BlockQuote.IndentToken = &quote
	s.Task.Ticked = "[x] "
	s.DefinitionDescription.BlockPrefix = "\n* "
	pipe, dash := "|", "-"
	s.Table.CenterSeparator = &pipe
	s.Table.ColumnSeparator = &pipe
	s.Table.RowSeparator = &dash
	return s
}

// courtGlyphs are the Ruler-facing codepoints the court composes into its own
// text. The daemon emits and stores that text unchanged and decides nothing;
// the display surface translates it with TranslateText. Longer sequences come
// first so their variation selectors are consumed with them.
//
// The tree-drawing prefixes are here for the same reason: the daemon's
// utils.MsgBlockBuilder composes multi-line tool blocks with the fancy column
// and a plain-mode client must still render ASCII. It owns those prefixes, so
// the client translates them rather than the daemon changing its output.
var courtGlyphs = []glyphEntry{
	glyphRevision,
	glyphScroll,
	{fancy: "✅", plain: "+"},
	{fancy: "❌", plain: "x"},
	{fancy: "⚠️", plain: "!"},
	{fancy: "⚠", plain: "!"},
	{fancy: "👑", plain: "R"},
	{fancy: "🪶", plain: "F"},
	{fancy: "🔏", plain: "S"},
	glyphChancellorSeal,
	{fancy: "☯", plain: "C"},
	glyphJudgeSeal,
	treeFinalPrefix,
	treeMidPrefix,
}

// TranslateText maps the court-composed Ruler-facing codepoints to their plain
// counterparts when ui.fancy is off, and returns s unchanged in fancy mode.
func TranslateText(s string) string {
	if fancyMode.Load() {
		return s
	}
	for _, g := range courtGlyphs {
		s = strings.ReplaceAll(s, g.fancy, g.plain)
	}
	return s
}
