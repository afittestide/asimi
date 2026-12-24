package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/afittestide/asimi/court"
	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/internal/utils"
	"github.com/afittestide/asimi/storage"
	"github.com/charmbracelet/lipgloss"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPlainModeDaemonToolOutputASCII guards the daemon→client boundary: in
// the default deployment the daemon formats multi-line tool output through
// utils.MsgBlockBuilder (which wraps lines in the tree prefixes) and sends
// the string over the socket; the client renders it with its own ui.fancy.
// The daemon never reads the client's setting, so a plain client must still
// render ASCII only — the tree prefixes are in-scope box-drawing glyphs.
func TestPlainModeDaemonToolOutputASCII(t *testing.T) {
	defer SetFancy(true)
	SetFancy(false)

	// The daemon is a separate invocation that never calls SetFancy: it
	// composes tool blocks with utils' fancy tree prefixes and sends the
	// string over the socket unchanged. The client translates it at the
	// display surface.
	daemonFormatted := utils.NewMsgBlockBuilder("Read File").Writef(" a.go").WriteLn().Writef("Read 3 lines").String() + "\n"
	require.Contains(t, daemonFormatted, treeFinalPrefix.fancy,
		"the daemon composes tool output with the fancy tree prefix")

	chat := NewChatComponent(80, 20, false)
	chat.Clear()
	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "tc-daemon", ToolName: "read_file", Formatted: "Read File a.go",
	})
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-daemon", ToolName: "read_file", Formatted: daemonFormatted, Result: "ok",
	})
	chat.UpdateContent()
	assertPlainExportASCII(t, "daemon tool output in a plain client", stripANSI(chat.Viewport.View()))
}

// TestPlainModeDaemonMarkdownTableASCII guards the markdown-table display
// path, which bypasses renderSystemMessage (see the comment on
// renderMessageBody): a table envelope's Fallback is the daemon's
// tree-prefixed Formatted line, and its cells can carry court-composed text.
// Plain mode must render ASCII only on this path too.
func TestPlainModeDaemonMarkdownTableASCII(t *testing.T) {
	defer SetFancy(true)
	defer func() { cachedMarkdownRenderer = nil }()
	SetFancy(false)
	cachedMarkdownRenderer = nil

	daemonFormatted := utils.NewMsgBlockBuilder("Heaven Ledger").WriteLn().Writef("Found 3 events").String() + "\n"
	require.Contains(t, daemonFormatted, treeFinalPrefix.fancy,
		"the daemon composes tool output with the fancy tree prefix")
	envelope := `{"format":"markdown_table","title":"Heaven Ledger","columns":["edict_id","event","time","detail"],"rows":[["9","zhengming_requested","12:00","📜 Edict 9 intent ready for Ruler approval"]]}`

	render := func(width int) string {
		chat := NewChatComponent(width, 20, true)
		chat.Clear()
		chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
			CallID: "tc-table", ToolName: "tian_ledger", Formatted: "tian_ledger()",
		})
		chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
			CallID: "tc-table", ToolName: "tian_ledger", Formatted: daemonFormatted, Result: envelope,
		})
		chat.UpdateContent()
		return stripANSI(chat.Viewport.View())
	}

	assertPlainExportASCII(t, "wide markdown table", render(120))
	assertPlainExportASCII(t, "narrow markdown table fallback", render(8))
}

// TestBorderFor pins the single border source: fancy keeps lipgloss's rounded
// border (today's look), and plain is an ASCII border built from + - |.
func TestBorderFor(t *testing.T) {
	defer SetFancy(true)

	SetFancy(true)
	assert.Equal(t, lipgloss.RoundedBorder(), borderFor(), "fancy keeps the rounded border")

	SetFancy(false)
	plain := borderFor()
	for name, s := range map[string]string{
		"top": plain.Top, "bottom": plain.Bottom, "left": plain.Left, "right": plain.Right,
		"top-left": plain.TopLeft, "top-right": plain.TopRight,
		"bottom-left": plain.BottomLeft, "bottom-right": plain.BottomRight,
		"middle-left": plain.MiddleLeft, "middle-right": plain.MiddleRight,
		"middle": plain.Middle, "middle-top": plain.MiddleTop, "middle-bottom": plain.MiddleBottom,
	} {
		require.NotEmpty(t, s, "plain border %s must be set", name)
		for _, r := range s {
			assert.True(t, strings.ContainsRune("+-|", r),
				"plain border %s = %q must be ASCII from + - |", name, s)
		}
	}

	assert.Equal(t, "+", plain.TopLeft)
	assert.Equal(t, "+", plain.TopRight)
	assert.Equal(t, "+", plain.BottomLeft)
	assert.Equal(t, "+", plain.BottomRight)
	assert.Equal(t, "-", plain.Top)
	assert.Equal(t, "-", plain.Bottom)
	assert.Equal(t, "|", plain.Left)
	assert.Equal(t, "|", plain.Right)
}

// plainExportAllowlist is the punctuation the plain-mode funnel leaves
// untouched (out of scope per the edict's ruling: typographic marks). Named
// here so the boundary is falsifiable. It is the OUT set only — no glyph-table
// entry (⇡ ⇣ among them) belongs here, or a leak would pass silently.
const plainExportAllowlist = "…—¦·→←↑↓"

// assertPlainExportASCII fails when a plain-mode surface carries any
// non-ASCII rune outside the explicit allowlist.
func assertPlainExportASCII(t *testing.T, surface, text string) {
	t.Helper()
	require.NotEmpty(t, text, "%s must render something", surface)
	for _, r := range text {
		if r < 128 {
			continue
		}
		if strings.ContainsRune(plainExportAllowlist, r) {
			continue
		}
		t.Errorf("%s: plain-mode output contains non-ASCII rune %q (U+%04X), allowed: %q\noutput:\n%s",
			surface, r, r, plainExportAllowlist, text)
	}
}

// TestPlainModeExportASCII is the bar of edict 16: with ui.fancy off every main
// Ruler-visible surface renders ASCII only, outside the named allowlist. It is
// a cross-surface export check, not a re-pin: fancy mode is spot-checked at the
// end to confirm it still renders today's glyphs.
func TestPlainModeExportASCII(t *testing.T) {
	defer SetFancy(true)
	defer func() { cachedMarkdownRenderer = nil }()
	SetFancy(false)
	cachedMarkdownRenderer = nil

	// 1. TUI frame: prompt box, status line, chat with a prefix, a tool-call
	// line and a markdown bullet. NewTUIModel fixes the mode from ui.fancy,
	// so the config carries fancy=false, like a real startup.
	cfg := mockConfig()
	cfg.UI.Fancy = false
	model := newTestModelWithConfig(t, cfg)
	model.width = 100
	model.height = 30
	// The mode is fixed before NewTheme runs, so the Theme's Border is the
	// plain border too (it is built from borderFor() at construction).
	assert.Equal(t, borderFor(), model.theme.Border.GetBorderStyle(),
		"Theme.Border must come from borderFor() in plain mode")
	assert.Equal(t, "+", model.theme.Border.GetBorderStyle().TopLeft,
		"Theme.Border carries the plain '+' corner when ui.fancy is false")
	assert.Equal(t, "-", model.theme.Border.GetBorderStyle().Top,
		"Theme.Border carries the plain '-' top when ui.fancy is false")

	chat := model.tabs.Content().Chat
	chat.Clear()
	chat.AddUserMessage("hello ruler")
	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "tc-export", ToolName: "read_file", Formatted: "read_file(a.go)",
	})
	chat.Messages = append(chat.Messages, ChatMessage{
		Content: "- bullet one\n- bullet two", Type: MessageTypeMarkdown,
	})
	chat.UpdateContent()
	assertPlainExportASCII(t, "tui frame", stripANSI(model.View()))

	// 2. Completion menu.
	completion := NewCompletionDialog()
	completion.SetOptions([]string{":help", ":model"})
	completion.Show()
	assertPlainExportASCII(t, "completion menu", stripANSI(completion.View()))

	// 3. Login (base modal) and trust dialog.
	modal := NewBaseModal("Login", "Sign in to the Court", 40, 10)
	assertPlainExportASCII(t, "login modal", stripANSI(modal.Render()))

	trustModel := newTestModelWithConfig(t, cfg)
	trustModel.width = 100
	trustModel.height = 30
	trustModel.trustDialog = NewUnreadTrustDialog(assert.AnError)
	assertPlainExportASCII(t, "trust dialog", stripANSI(trustModel.renderTrustDialog(80, 24)))

	// 4. Model picker.
	models := NewModelsWindow()
	models.SetSize(80, 10)
	models.SetModels([]Model{
		{ID: "claude-3-5-sonnet-latest", DisplayName: "Claude 3.5 Sonnet", Provider: "anthropic", Status: "active"},
		{ID: "gpt-4o", DisplayName: "GPT-4o", Provider: "openai", Status: "error"},
	}, "claude-3-5-sonnet-latest", nil)
	assertPlainExportASCII(t, "model picker", stripANSI(models.RenderList(0, 0, models.GetVisibleSlots())))

	// 5. Edict select window.
	edicts := NewEdictSelectWindow()
	edicts.SetSize(80, 10)
	edicts.SetItems([]storage.ActiveEdict{
		{Edict: storage.Edict{ID: 1, Intent: "Fix the login bug"}, HasJudgeSeal: true, HasChancellorSeal: true},
		{Edict: storage.Edict{ID: 2, Intent: "Add new feature"}},
	})
	assertPlainExportASCII(t, "edict select window", stripANSI(edicts.RenderList(0, 0, edicts.GetVisibleSlots())))

	// 6. Seal chain and context bar.
	assertPlainExportASCII(t, "seal chain", stripANSI(renderSealChain([]storage.Seal{
		{MinisterID: "judge", Realm: "earth", SealID: "j1"},
	}, 80)))
	assertPlainExportASCII(t, "context bar", stripANSI(renderContextBar(ContextInfo{
		TotalTokens: 100, UsedTokens: 55, FreeTokens: 25, AutocompactBuffer: 20,
	})))

	// 7. Headless event run, including court text that begins with a glyph.
	sink := newHeadlessSink(nil)
	sink.handsoff = true
	var out strings.Builder
	sink.stdout = &out
	sink.handle(court.RulerRevisionMsg{CallID: "tc-export", Message: "Ruler revised the intent"})
	sink.handleRitualStep(court.RitualStepMsg{
		RitualName: "swift-strike", StepName: "forging", Status: "completed", Message: "forging done",
	})
	sink.handleRitualStep(court.RitualStepMsg{
		RitualName: "swift-strike", StepName: "judging", Status: "failed", Message: "tests failed",
	})
	sink.printSuggestedEdict(court.ZhengmingPendingMsg{
		RequestID:  "req-export",
		MinisterID: "secretary",
		Kind:       storage.ZhengmingKindEdictSuggestion,
		Questions: storage.ZhengmingQuestions{{
			Text:    "📜 Edict 9 intent ready for Ruler approval",
			Summary: "Add login page",
			Options: []string{tools.AnswerApproveEdict},
		}},
	})
	assertPlainExportASCII(t, "headless run", stripANSI(out.String()))

	// Flipping fancy back keeps today's look: a couple of spot checks.
	SetFancy(true)
	cachedMarkdownRenderer = nil
	assert.Contains(t, renderSealChain([]storage.Seal{
		{MinisterID: "judge", Realm: "earth", SealID: "j1"},
	}, 80), glyphCheck.fancy)
	assert.Equal(t, lipgloss.Border(lipgloss.RoundedBorder()), borderFor())
}

// inScopeGlyphRunes returns the set of in-scope glyph runes: every non-ASCII
// rune in the glyph table's fancy column, plus the box-drawing set and
// glamour's markdown markers, minus the explicit OUT allowlist.
func inScopeGlyphRunes(t *testing.T) map[rune]bool {
	t.Helper()
	src, err := os.ReadFile("glyphs.go")
	require.NoError(t, err)

	in := map[rune]bool{}
	for _, m := range regexp.MustCompile(`fancy:\s*"([^"]*)"`).FindAllStringSubmatch(string(src), -1) {
		for _, r := range m[1] {
			if r > 127 {
				in[r] = true
			}
		}
	}
	for _, r := range "╭╮╰╯─│•┃▌" {
		in[r] = true
	}
	// The variation selector is not a glyph on its own; it travels with the
	// base emoji, which is already in the set.
	for _, r := range plainExportAllowlist {
		delete(in, r)
	}
	return in
}

// TestNoResidualGlyphLiterals is the funnel's residue guard: scanning the
// production Go files (outside vendor/, .agents/ and testdata/), an in-scope
// glyph literal that is not produced by the glyph table is a leak. Comments and
// doc strings are not rendered and are not inspected. court/ is skipped by the
// Ruler's ruling: the daemon composes and emits its text unchanged and decides
// nothing; the display surface translates it with TranslateText.
func TestNoResidualGlyphLiterals(t *testing.T) {
	inScope := inScopeGlyphRunes(t)

	fset := token.NewFileSet()
	var leaks []string
	err := filepath.WalkDir(".", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "vendor", ".agents", "testdata", ".git", "court":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		if path == "glyphs.go" {
			return nil
		}
		// internal/utils is the daemon's side of the boundary: it cannot
		// import package main, so its two tree-prefix constants are the
		// daemon's single source (utils.TreeFinalPrefix/TreeMidPrefix). The
		// daemon emits them unchanged; the client's TranslateText maps them
		// to the table's plain column, and TestPlainModeDaemonToolOutputASCII
		// proves the plain render is ASCII.
		if path == filepath.Join("internal", "utils", "messages.go") {
			return nil
		}
		file, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return perr
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || (lit.Kind != token.STRING && lit.Kind != token.CHAR) {
				return true
			}
			for _, r := range lit.Value {
				if inScope[r] {
					pos := fset.Position(lit.Pos())
					leaks = append(leaks, fmt.Sprintf("%s:%d: in-scope glyph literal %q", pos.Filename, pos.Line, string(r)))
					break
				}
			}
			return true
		})
		return nil
	})
	require.NoError(t, err)
	assert.Empty(t, leaks, "in-scope glyph literals must come from the glyph table, not string literals")
}

// glyphTableEntries lists every row of the glyph table by reading glyphs.go,
// so the table assertions below cover entries added later too.
func glyphTableEntries(t *testing.T) []glyphEntry {
	t.Helper()
	src, err := os.ReadFile("glyphs.go")
	require.NoError(t, err)
	var entries []glyphEntry
	re := regexp.MustCompile(`\{fancy:\s*"([^"]*)",\s*plain:\s*"([^"]*)"\}`)
	for _, m := range re.FindAllStringSubmatch(string(src), -1) {
		entries = append(entries, glyphEntry{fancy: m[1], plain: m[2]})
	}
	require.NotEmpty(t, entries, "glyph table must have entries")
	return entries
}

// TestGlyphTableColumns pins the two columns of the table: every plain-column
// entry is ASCII only, every entry has a fancy column, and SetFancy selects
// one column at a time and can be flipped back.
func TestGlyphTableColumns(t *testing.T) {
	defer SetFancy(true)

	entries := glyphTableEntries(t)
	// Aliased entries (checkPrefix = glyphCheck) resolve to a glyphEntry var,
	// not a literal; add the named rows by inspecting the live vars instead.
	entries = append(entries,
		userPrefix, approvalPrefix, asimiPrefix, completeSuccessPrefix, completeFailurePrefix,
		sealPrefix, systemPrefix, checkPrefix, treeFinalPrefix, treeMidPrefix, thinkingPrefix,
		courtPrefix, greetingPrefix, edictPrefix, ministerPrefix, ritualPrefix, revisionPassPrefix,
	)

	for _, g := range entries {
		require.NotEmpty(t, g.fancy, "every row has a fancy column")
		require.NotEmpty(t, g.plain, "every row has a plain column (fancy=%q)", g.fancy)
		for _, r := range g.plain {
			assert.True(t, r < 128, "plain column %q of fancy %q must be ASCII", g.plain, g.fancy)
		}
	}

	SetFancy(true)
	assert.Equal(t, "✓", glyphCheck.String(), "fancy column keeps today's codepoint")
	assert.Equal(t, "📜", glyphScroll.String())
	SetFancy(false)
	assert.Equal(t, glyphCheck.plain, glyphCheck.String(), "SetFancy(false) selects the plain column")
	assert.Equal(t, glyphScroll.plain, glyphScroll.String())
	SetFancy(true)
	assert.Equal(t, "✓", glyphCheck.String(), "SetFancy(true) restores the fancy column")
}

// TestTranslateText pins the court-text translation: identity in fancy mode,
// and the plain column for known court-composed codepoints in plain mode with
// prose punctuation left untouched.
func TestTranslateText(t *testing.T) {
	defer SetFancy(true)

	prose := "Edict ready — see … ¦ · →"
	courtText := "✎ 📜 ✅ ❌ ⚠️ 👑 🪶 🔏 ☯️ 👩‍⚖️"

	SetFancy(true)
	assert.Equal(t, courtText, TranslateText(courtText), "fancy mode is the identity")
	assert.Equal(t, prose, TranslateText(prose))

	SetFancy(false)
	plain := TranslateText(courtText)
	for _, r := range plain {
		assert.True(t, r < 128, "plain translation of %q contains non-ASCII %q", courtText, r)
	}
	assert.Equal(t, prose, TranslateText(prose), "prose punctuation is untouched")
	assert.Contains(t, plain, glyphScroll.plain)
	assert.Contains(t, plain, glyphJudgeSeal.plain)

	// The daemon composes tree prefixes with the fancy column; the client
	// translates them to the table's plain column.
	daemonBlock := utils.NewMsgBlockBuilder("Read File").WriteString(" a.go").WriteLn().WriteString("mid").WriteLn().WriteString("3 lines").String()
	assert.Equal(t, treeFinalPrefix.fancy, utils.TreeFinalPrefix, "the daemon's constants are the fancy column's source")
	assert.Equal(t, treeMidPrefix.fancy, utils.TreeMidPrefix)
	translated := TranslateText(daemonBlock)
	assert.Contains(t, translated, treeFinalPrefix.plain+"3 lines")
	assert.Contains(t, translated, treeMidPrefix.plain+"mid")
	for _, r := range translated {
		assert.True(t, r < 128, "translated daemon block contains non-ASCII %q", r)
	}
}
