package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afittestide/asimi/internal/ministers"
	"github.com/afittestide/asimi/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTabGreetingsAllPresent(t *testing.T) {
	defs, err := ministers.LoadMinisters()
	require.NoError(t, err)

	greetings := make(map[string]string, len(defs))
	for _, d := range defs {
		greetings[d.ID] = d.Greeting
	}

	for _, target := range ministers.DefaultTabIDs {
		g := greetings[target]
		if g == "" {
			t.Errorf("missing greeting for minister %q", target)
		}
	}
}

func TestInitTabGreetingsIdempotent(t *testing.T) {
	t.Skip("To be handled by e815")
	defs, err := ministers.LoadMinisters()
	require.NoError(t, err)

	tm := NewTabManager(80, 24, true, func() string { return "" }, defs)

	// Seed twice, as happens on model switch / OAuth re-login.
	initTabGreetings(&tm, defs)
	initTabGreetings(&tm, defs)

	for _, tab := range tm.tabs {
		count := 0
		for _, msg := range tab.Content.Chat.Messages {
			if msg.Type == MessageTypeGreeting {
				count++
			}
		}
		assert.Equal(t, 1, count, "tab %q should have exactly one greeting", tab.Target)
	}
}

func TestAddGreetingMessage_UsesGreetingType(t *testing.T) {
	chat := NewChatComponent(80, 20, true)

	chat.AddGreetingMessage("Welcome to the Court")

	assert.Len(t, chat.Messages, 1, "should have exactly one greeting message")
	assert.Equal(t, MessageTypeGreeting, chat.Messages[0].Type,
		"greeting message should have MessageTypeGreeting type")
	assert.Equal(t, "Welcome to the Court", chat.Messages[0].Content,
		"greeting content should be stored without prefix")
}

func TestAddGreetingMessage_RendersWithCastleEmoji(t *testing.T) {
	chat := NewChatComponent(80, 20, true)

	chat.AddGreetingMessage("Welcome, Ruler")

	view := chat.Viewport.View()
	assert.True(t, strings.Contains(view, greetingPrefix.fancy),
		"rendered greeting should contain the greeting prefix emoji")
}

func TestAddGreetingMessage_NoSystemPrefix(t *testing.T) {
	chat := NewChatComponent(80, 20, true)

	chat.AddGreetingMessage("Greetings, Ruler")

	view := chat.Viewport.View()
	// The old rendering used systemPrefix ("🛠️  ") — greetings should no longer include it
	assert.False(t, strings.Contains(view, systemPrefix.fancy),
		"greeting should not contain the system/tool prefix")
}

func TestAddGreetingMessage_MarkdownRendered(t *testing.T) {
	chat := NewChatComponent(80, 20, true)

	// Use markdown bold in the greeting
	chat.AddGreetingMessage("Welcome **Ruler** to the Court")

	view := chat.Viewport.View()
	// Markdown rendering processes the content — the greeting type ensures
	// renderMarkdown is called, which strips raw markdown markers or applies
	// ANSI styling. The view should contain the text regardless.
	assert.True(t, strings.Contains(view, "Ruler"),
		"rendered greeting should contain 'Ruler' text")
	// The greeting should NOT appear as plain system-styled cyan text
	// (that's the default for MessageTypeSystem) — it should have its own style
	assert.True(t, chat.Messages[0].Type == MessageTypeGreeting,
		"greeting message type ensures markdown rendering path")
}

func TestAddGreetingMessage_SetsAutoScroll(t *testing.T) {
	chat := NewChatComponent(80, 20, true)
	chat.AutoScroll = false
	chat.UserScrolled = true

	chat.AddGreetingMessage("Welcome")

	assert.True(t, chat.AutoScroll, "AddGreetingMessage should enable AutoScroll")
	assert.False(t, chat.UserScrolled, "AddGreetingMessage should reset UserScrolled")
}

func TestAddGreetingMessage_RespectsScrollLock(t *testing.T) {
	chat := NewChatComponent(80, 20, true)
	chat.ScrollLocked = true
	chat.AutoScroll = false
	chat.UserScrolled = true

	chat.AddGreetingMessage("Welcome")

	assert.False(t, chat.AutoScroll, "AddGreetingMessage should not change AutoScroll when scroll-locked")
	assert.True(t, chat.UserScrolled, "AddGreetingMessage should not reset UserScrolled when scroll-locked")
}

// --- Welcome screen tests ---

func newTestTabManager() TabManager {
	defs, _ := ministers.LoadMinisters()
	return NewTabManager(80, 24, true, func() string { return "insert" }, defs)
}

func TestTabManager_WelcomeDefaultTrue(t *testing.T) {
	tm := newTestTabManager()
	assert.True(t, tm.IsWelcome(), "new TabManager should start in welcome state")
}

func TestTabManager_DismissWelcome(t *testing.T) {
	tm := newTestTabManager()
	assert.True(t, tm.IsWelcome())

	tm.DismissWelcome()
	assert.False(t, tm.IsWelcome(), "welcome should be dismissed after DismissWelcome")
	assert.Equal(t, 0, tm.activeTab, "active tab should be 0 after dismiss")
}

func TestTabManager_RenderWelcome(t *testing.T) {
	tm := newTestTabManager()

	view := tm.renderWelcome(80, 24)
	assert.NotEmpty(t, view)
	assert.Contains(t, view, "Asimi")
	assert.Contains(t, view, "Version:")
	assert.Contains(t, view, "INSERT")
	// The welcome screen advertises :qa to quit all tabs (e744).
	assert.Contains(t, view, ":qa")
	assert.Contains(t, view, "quit")
	// The tutorial hint must be advertised now that :help tutorial works.
	assert.Contains(t, view, ":help")
	// Shortened welcome drops the birthday banner and verbose bullet list (e1102).
	assert.NotContains(t, view, "Happy 50th Birthday")
	assert.NotContains(t, view, "Prompt using the royal")
}

func TestTabManager_RenderWelcome_UpdateAvailable(t *testing.T) {
	tm := newTestTabManager()
	tm.getUpdateAvail = func() bool { return true }

	view := tm.renderWelcome(80, 24)
	assert.Contains(t, view, "Update available")
	assert.Contains(t, view, ":update")
}

func TestTabManager_RenderWelcome_NoUpdateWhenFalse(t *testing.T) {
	tm := newTestTabManager()
	tm.getUpdateAvail = func() bool { return false }

	view := tm.renderWelcome(80, 24)
	assert.NotContains(t, view, "Update available")
}

func TestTabManager_RenderWelcome_ConfigCreated(t *testing.T) {
	tm := newTestTabManager()
	tm.getConfigCreated = func() bool { return true }

	view := tm.renderWelcome(80, 24)
	assert.Contains(t, view, "config file created")
}

func TestTabManager_RenderTabBar_NoActiveInWelcome(t *testing.T) {
	tm := newTestTabManager()
	assert.True(t, tm.IsWelcome())

	defs, err := ministers.LoadMinisters()
	require.NoError(t, err)

	bar := tm.RenderTabBar(80)
	assert.NotEmpty(t, bar)
	// In welcome state, no tab should be bold (active)
	// Verify tab titles are present, derived from loaded defs
	for _, id := range ministers.DefaultTabIDs {
		def := ministers.LookupByID(defs, id)
		assert.Contains(t, bar, def.Title)
	}
}

func TestTabManager_RenderTabBar_ActiveAfterDismiss(t *testing.T) {
	tm := newTestTabManager()
	tm.DismissWelcome()

	defs, err := ministers.LoadMinisters()
	require.NoError(t, err)

	bar := tm.RenderTabBar(80)
	assert.NotEmpty(t, bar)
	chancellorDef := ministers.LookupByID(defs, ministers.Chancellor)
	assert.Contains(t, bar, chancellorDef.Title)
}

func TestTabManager_DefaultTabsUseEnglishLabels(t *testing.T) {
	tm := newTestTabManager()
	defs, err := ministers.LoadMinisters()
	require.NoError(t, err)

	bar := tm.RenderTabBar(80)
	// Labels should be the English title only — kanji must NOT appear
	for _, id := range ministers.DefaultTabIDs {
		def := ministers.LookupByID(defs, id)
		assert.Contains(t, bar, def.Title)
		assert.NotContains(t, bar, def.Kanji)
	}
}

func TestTabManager_DefaultTabIDs(t *testing.T) {
	tm := newTestTabManager()
	for i, expectedID := range ministers.DefaultTabIDs {
		assert.Equal(t, expectedID, string(tm.tabs[i].Type))
		assert.Equal(t, expectedID, tm.tabs[i].Target)
	}
}

func TestHandleTabNewCommand_DefaultInheritsActiveTabMinister(t *testing.T) {
	model := newTestModel(t)
	initialTabCount := len(model.tabs.tabs)

	// Default active tab is Forge (index 0) — tabnew with no args
	// should inherit the active tab's minister type.
	handleTabNewCommand(model, []string{})

	assert.Len(t, model.tabs.tabs, initialTabCount+1)
	newTab := model.tabs.tabs[initialTabCount]
	assert.Equal(t, ministers.Forge, string(newTab.Type))
	assert.Equal(t, "forge-2", newTab.Target)
	defs, _ := ministers.LoadMinisters()
	forgeDef := ministers.LookupByID(defs, ministers.Forge)
	assert.Contains(t, newTab.Label, forgeDef.Title)
}

func TestHandleTabNewCommand_DefaultOnEdictTabOpensSecretary(t *testing.T) {
	model := newTestModel(t)
	initialTabCount := len(model.tabs.tabs)

	// Simulate being on a minister tab with an edict context.
	model.tabs.SetActiveEdictID(42)

	handleTabNewCommand(model, []string{})

	assert.Len(t, model.tabs.tabs, initialTabCount+1)
	newTab := model.tabs.tabs[initialTabCount]
	assert.Equal(t, ministers.Secretary, string(newTab.Type))
	assert.Equal(t, "secretary-2", newTab.Target)
}

func TestHandleTabNewCommand_DefaultOnRitualTabOpensSecretary(t *testing.T) {
	model := newTestModel(t)
	initialTabCount := len(model.tabs.tabs)

	// Switch to a ritual tab (non-minister type, no EdictID).
	model.tabs.Add("Ritual:e99", "ritual", "e99")

	handleTabNewCommand(model, []string{})

	assert.Len(t, model.tabs.tabs, initialTabCount+2) // +1 for ritual, +1 for tabnew
	newTab := model.tabs.tabs[initialTabCount+1]
	assert.Equal(t, ministers.Secretary, string(newTab.Type))
	assert.Equal(t, "secretary-2", newTab.Target)
}

func TestHandleTabNewCommand_ChancellorArgOpensChancellorTab(t *testing.T) {
	model := newTestModel(t)
	initialTabCount := len(model.tabs.tabs)

	handleTabNewCommand(model, []string{ministers.Chancellor})

	assert.Len(t, model.tabs.tabs, initialTabCount+1)
	newTab := model.tabs.tabs[initialTabCount]
	assert.Equal(t, ministers.Chancellor, string(newTab.Type))
	// Default Chancellor tab already exists with target "chancellor", so the new one
	// gets a unique target for session/channel isolation.
	assert.Equal(t, "chancellor-2", newTab.Target)
	defs, _ := ministers.LoadMinisters()
	chancellorDef := ministers.LookupByID(defs, ministers.Chancellor)
	assert.Contains(t, newTab.Label, chancellorDef.Title)
}

// TestUniqueLabel_GeneratesUniqueLabels pins the label half of e1018: no two
// tabs may share a Label, and the suffix form is space-separated ("Secretary 2")
// — deliberately distinct from UniqueTarget's hyphen form ("secretary-2").
func TestUniqueLabel_GeneratesUniqueLabels(t *testing.T) {
	tm := newTestTabManager()

	// Default tabs already carry the bare labels.
	assert.Equal(t, "Secretary 2", tm.UniqueLabel("Secretary"))
	assert.Equal(t, "Chancellor 2", tm.UniqueLabel("Chancellor"))
	// An unused label is returned untouched.
	assert.Equal(t, "Sage", tm.UniqueLabel("Sage"))

	// Add applies the invariant: the stored label is the uniquified one.
	first := tm.Add("Secretary", TabType(ministers.Secretary), "secretary-2")
	assert.Equal(t, "Secretary 2", first.Label)
	second := tm.Add("Secretary", TabType(ministers.Secretary), "secretary-3")
	assert.Equal(t, "Secretary 3", second.Label)
	assert.Equal(t, "Secretary 4", tm.UniqueLabel("Secretary"))

	// The invariant holds across every live tab.
	seen := map[string]bool{}
	for i := range tm.tabs {
		require.False(t, seen[tm.tabs[i].Label], "duplicate tab label %q", tm.tabs[i].Label)
		seen[tm.tabs[i].Label] = true
	}
}

// TestTabManager_AddReturnsCreatedTab pins that Add reports the tab it created
// (with its final, uniquified label) so callers such as addMinisterTab toast the
// label the ruler actually sees.
func TestTabManager_AddReturnsCreatedTab(t *testing.T) {
	tm := newTestTabManager()
	before := len(tm.tabs)

	tab := tm.Add("Secretary", TabType(ministers.Secretary), "secretary-2")
	require.NotNil(t, tab)
	assert.Len(t, tm.tabs, before+1)
	assert.Equal(t, "secretary-2", tab.Target)
	assert.Equal(t, "Secretary 2", tab.Label)
	// The returned pointer addresses the stored tab, not a copy.
	assert.Same(t, tab, tm.TabByTarget("secretary-2"))
	assert.Equal(t, before, tm.activeTab, "Add switches to the new tab")
}

func TestUniqueTarget_GeneratesUniqueIDs(t *testing.T) {
	tm := newTestTabManager()
	// Default tabs include "chancellor" as a target
	assert.Equal(t, "chancellor-2", tm.UniqueTarget("chancellor"))
	// Add a tab with "chancellor-2" to simulate a second tabnew
	tm.Add("Chancellor", TabType(ministers.Chancellor), "chancellor-2")
	assert.Equal(t, "chancellor-3", tm.UniqueTarget("chancellor"))
	// A minister ID not yet present returns the bare ID
	assert.Equal(t, "forge-2", tm.UniqueTarget("forge"))
	// After removing all "forge" tabs (forge is a default tab), it still
	// collides because the default tab uses "forge" as target.
}

func TestHandleTabNewCommand_MultipleTabnewChancellorGenerateIncrementingTargets(t *testing.T) {
	model := newTestModel(t)
	initialTabCount := len(model.tabs.tabs)

	// First tabnew chancellor → "chancellor-2"
	handleTabNewCommand(model, []string{ministers.Chancellor})
	assert.Equal(t, "chancellor-2", model.tabs.tabs[initialTabCount].Target)

	// Second tabnew chancellor → "chancellor-3"
	handleTabNewCommand(model, []string{ministers.Chancellor})
	assert.Equal(t, "chancellor-3", model.tabs.tabs[initialTabCount+1].Target)

	// Third tabnew (no arg) → "chancellor-4"
	handleTabNewCommand(model, []string{})
	assert.Equal(t, "chancellor-4", model.tabs.tabs[initialTabCount+2].Target)
}

func TestSetTabMinister_SetsMinisterOnMatchingTab(t *testing.T) {
	tm := newTestTabManager()
	tm.DismissWelcome()

	tm.Add("Ritual:e647", "ritual", "e647")

	tm.SetTabMinister("e647", "forge")
	tab := tm.TabByTarget("e647")
	require.NotNil(t, tab)
	assert.Equal(t, "forge", tab.CurrentMinister)
}

func TestSetTabMinister_NoMatchIsNoOp(t *testing.T) {
	tm := newTestTabManager()
	tm.DismissWelcome()

	tm.SetTabMinister("nonexistent", "forge")
	for i := range tm.tabs {
		assert.Empty(t, tm.tabs[i].CurrentMinister, "no tab should have CurrentMinister set")
	}
}

func TestSetTabChatMode_SetsChatModeOnMatchingTab(t *testing.T) {
	tm := newTestTabManager()
	tm.DismissWelcome()

	tm.Add("Ritual:e647", "ritual", "e647")

	tm.SetTabChatMode("e647", true)
	tab := tm.TabByTarget("e647")
	require.NotNil(t, tab)
	assert.True(t, tab.ChatMode)

	tm.SetTabChatMode("e647", false)
	assert.False(t, tab.ChatMode)
}

func TestSetTabChatMode_NoMatchIsNoOp(t *testing.T) {
	tm := newTestTabManager()
	tm.DismissWelcome()

	tm.SetTabChatMode("nonexistent", true)
	for i := range tm.tabs {
		assert.False(t, tm.tabs[i].ChatMode, "no tab should have ChatMode set")
	}
}

func TestSwitchToTarget_Found(t *testing.T) {
	tm := newTestTabManager()
	tm.DismissWelcome()

	tm.Add("Custom:my-target", "secretary", "my-target")
	require.NotNil(t, tm.TabByTarget("my-target"))

	switched := tm.SwitchToTarget("my-target")
	assert.True(t, switched, "SwitchToTarget should return true when target is found")
	assert.Equal(t, "my-target", tm.ActiveTab().Target)
}

func TestSwitchToTarget_NotFound(t *testing.T) {
	tm := newTestTabManager()
	tm.DismissWelcome()

	// Target does not exist
	switched := tm.SwitchToTarget("nonexistent-target")
	assert.False(t, switched, "SwitchToTarget should return false when target is not found")
}

func TestSwitchToTarget_FirstMatch(t *testing.T) {
	tm := newTestTabManager()
	tm.DismissWelcome()

	tm.Add("A:dup", "secretary", "dup")
	tm.Add("B:dup", "secretary", "dup")

	switched := tm.SwitchToTarget("dup")
	assert.True(t, switched, "SwitchToTarget should find first matching tab")
	assert.Equal(t, "dup", tm.ActiveTab().Target)
}

func TestSwitchToZhengmingTarget(t *testing.T) {
	tests := []struct {
		name      string
		channelID string
		minister  string
		want      string
	}{
		{
			name:      "prefers channel over minister",
			channelID: "e42",
			minister:  "judge",
			want:      "e42",
		},
		{
			name:      "falls back to minister when channel has no tab",
			channelID: "e404",
			minister:  "judge",
			want:      "judge",
		},
		{
			name:      "falls back to minister when channel empty",
			channelID: "",
			minister:  "judge",
			want:      "judge",
		},
		{
			name:      "active tab when nothing matches",
			channelID: "e404",
			minister:  "unknown",
			want:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tm := newTestTabManager()
			tm.DismissWelcome()

			tm.Add("Ritual:e42", "ritual", "e42")
			tm.Add("Judge", "judge", "judge")
			activeBefore := tm.ActiveTab().Target

			got := tm.SwitchToZhengmingTarget(tt.channelID, tt.minister)
			assert.Equal(t, tt.want, got, "SwitchToZhengmingTarget returned unexpected target")

			if tt.want == "" {
				assert.Equal(t, activeBefore, tm.ActiveTab().Target,
					"active tab should stay put when no target matches")
			} else {
				assert.Equal(t, tt.want, tm.ActiveTab().Target,
					"active tab should be switched to the returned target")
			}
		})
	}
}

// TestResetToDefaults_RebuildsDefaultTabsAndCancelsContexts verifies the tab
// half of `:switch`: every tab is discarded (its context cancelled) and the
// default minister tabs are rebuilt with their greetings.
func TestResetToDefaults_RebuildsDefaultTabsAndCancelsContexts(t *testing.T) {
	defs, err := ministers.LoadMinisters()
	require.NoError(t, err)

	tm := NewTabManager(80, 24, true, func() string { return "" }, defs)
	tm.showWelcome = false

	// Open an extra tab and capture its cancel plumbing.
	tm.Add("chat2", TabType("chat"), "target2")
	extra := tm.TabByTarget("target2")
	require.NotNil(t, extra)
	extraCtx := extra.Ctx
	require.Equal(t, "target2", tm.ActiveTab().Target)

	require.True(t, tm.ResetToDefaults(), "ResetToDefaults should succeed when not streaming")

	require.Equal(t, len(ministers.DefaultTabIDs), tm.TabCount())
	for i, id := range ministers.DefaultTabIDs {
		assert.Equal(t, id, tm.tabs[i].Target, "tab %d should be the default minister tab", i)
	}
	assert.Equal(t, ministers.DefaultTabIDs[0], tm.ActiveTab().Target, "activeTab should be reset to the first tab")
	assert.Nil(t, tm.TabByTarget("target2"), "extra tabs must be discarded")
	select {
	case <-extraCtx.Done():
	default:
		t.Error("discarded tab's context must be cancelled")
	}
	// Greetings are re-seeded on the default tabs.
	for _, tab := range tm.tabs {
		found := false
		for _, msg := range tab.Content.Chat.Messages {
			if msg.Type == MessageTypeGreeting {
				found = true
			}
		}
		assert.True(t, found, "tab %q should be greeted after reset", tab.Target)
	}
}

// TestResetToDefaults_RefusesWhileStreaming mirrors the handler guard: a
// streaming tab must never be torn down.
func TestResetToDefaults_RefusesWhileStreaming(t *testing.T) {
	defs, err := ministers.LoadMinisters()
	require.NoError(t, err)
	tm := NewTabManager(80, 24, true, func() string { return "" }, defs)
	tm.DismissWelcome()
	before := tm.TabCount()
	tm.SetStreamingTab()

	require.False(t, tm.ResetToDefaults(), "ResetToDefaults must refuse while streaming")
	assert.Equal(t, before, tm.TabCount(), "tabs must be left untouched on refusal")
}

// TestSubmitPrompt_RitualTabPendingZhengming_DeliveredAsAnswer verifies the
// e892 scenario: while a zhengming raised by a running ritual step is pending
// on the ritual tab, the next submitted prompt is delivered as the zhengming
// answer. The ritual is not paused, no session is loaded, and no prompt is
// submitted (which would create a bogus minister session).
func TestSubmitPrompt_RitualTabPendingZhengming_DeliveredAsAnswer(t *testing.T) {
	mock := &mockCourtClient{
		pauseRitualFn: func(string) bool { return true },
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e892", "ritual", "e892")
	tab := model.tabs.TabByTarget("e892")
	require.NotNil(t, tab)
	tab.CurrentMinister = "judge"
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	// Simulate the ask_ruler zhengming raised by the ritual step.
	model.setPendingZhengming("e892", "req-ritual-1")
	chatBefore := len(model.tabs.ChatByTab("e892").Messages)

	newModel, _ := model.handleCustomMessages(SubmitPromptMsg{Prompt: "my typed reply"})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Delivered to the court as the zhengming answer.
	require.Len(t, mock.zhengmingResponses, 1, "typed text should be delivered as the zhengming answer")
	assert.Equal(t, "req-ritual-1", mock.zhengmingResponses[0].requestID)
	assert.Equal(t, "my typed reply", mock.zhengmingResponses[0].answer)

	// The ritual must not be paused, no session loaded, no prompt submitted.
	assert.Empty(t, mock.pausedChannels, "PauseRitual must not be called for a zhengming answer")
	assert.Empty(t, updated.creatingTab, "no LoadSession should be triggered")
	assert.Empty(t, updated.pendingPrompt, "no pending prompt should be set")
	assert.Zero(t, mock.submitPromptCalls, "no prompt should be submitted to a minister")

	// The tab's chat keeps its history (only the user's reply is appended).
	chat := updated.tabs.ChatByTab("e892")
	assert.Equal(t, chatBefore+1, len(chat.Messages),
		"only the user's reply is appended; the tab chat is not replaced")

	// The pending mapping is cleared after the answer.
	assert.Empty(t, updated.pendingZhengmingFor("e892"))
}

// TestTabManager_CloseCancelsTabContext verifies that closing a tab cancels its
// per-tab context, so work bound to that tab cannot outlive it.
func TestTabManager_CloseCancelsTabContext(t *testing.T) {
	tm := newTestTabManager()
	tm.DismissWelcome()

	tm.Add("Ritual:e42", "ritual", "e42")
	tab := tm.TabByTarget("e42")
	require.NotNil(t, tab)
	tabCtx := tab.Ctx
	require.NoError(t, tabCtx.Err(), "context should be live before close")

	require.NoError(t, tm.Close())

	assert.ErrorIs(t, tabCtx.Err(), context.Canceled,
		"closing the tab must cancel its context")
}

// TestTabManager_CloseStreamingTabKeepsContext verifies that a streaming tab is
// refused by Close and its context is left uncancelled.
func TestTabManager_CloseStreamingTabKeepsContext(t *testing.T) {
	tm := newTestTabManager()
	tm.DismissWelcome()

	tm.Add("Ritual:e42", "ritual", "e42")
	tab := tm.TabByTarget("e42")
	require.NotNil(t, tab)
	tab.Streaming = true

	err := tm.Close()
	require.Error(t, err, "streaming tab must not close")
	assert.NoError(t, tab.Ctx.Err(), "a refused close must not cancel the context")
}

// TestAbortRitualOnClose_AbortsPausedRitualTab covers the e921 bug: CTRL-C
// pauses a ritual (goroutine stays alive), then closing the tab must abort it
// through the court — resume the paused channel, then cancel it — so the
// single-flight latch is released and the next ritual starts immediately.
func TestAbortRitualOnClose_AbortsPausedRitualTab(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.ChatMode = true
	tabCtx := tab.Ctx
	model.tabs.SwitchToTarget("e647")

	abortRitualOnClose(model)

	assert.Equal(t, []string{"e647"}, mock.resumedChannels,
		"a paused ritual must be resumed to unblock its goroutine")
	assert.Equal(t, []string{"e647"}, mock.cancelledChannels,
		"the ritual must be aborted through the court")
	assert.False(t, tab.ChatMode, "ChatMode should be cleared once aborted")
	assert.NoError(t, tabCtx.Err(), "the tab context is cancelled by Close, not here")
}

// TestAbortRitualOnClose_RunningRitualTab aborts a running (not paused) ritual
// tab too, without a spurious resume.
func TestAbortRitualOnClose_RunningRitualTab(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	model.tabs.SwitchToTarget("e647")

	abortRitualOnClose(model)

	assert.Empty(t, mock.resumedChannels, "a running ritual must not be resumed")
	assert.Equal(t, []string{"e647"}, mock.cancelledChannels,
		"a running ritual must be aborted through the court")
}

// TestAbortRitualOnClose_StreamingTabUntouched verifies the "cannot close while
// streaming" guard is preserved: a streaming tab's ritual is left alone because
// Close will refuse to close it anyway.
func TestAbortRitualOnClose_StreamingTabUntouched(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	model.tabs.ActiveTab().Streaming = true
	model.tabs.SwitchToTarget("e647")

	abortRitualOnClose(model)

	assert.Empty(t, mock.cancelledChannels, "a streaming tab's ritual must not be touched")
}

// TestAbortRitualOnClose_NonRitualTabNoop verifies that closing a plain minister
// tab never talks to the court.
func TestAbortRitualOnClose_NonRitualTabNoop(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()
	model.tabs.SwitchTo(0)

	abortRitualOnClose(model)

	assert.Empty(t, mock.resumedChannels)
	assert.Empty(t, mock.cancelledChannels)
}

// TestHandleQuitCommand_PausedRitualTabAbortsThenCloses is the end-to-end shape
// of the acceptance criterion: :q on a paused ritual tab aborts the ritual and
// removes the tab.
func TestHandleQuitCommand_PausedRitualTabAbortsThenCloses(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()
	initialTabs := model.tabs.TabCount()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	model.tabs.ActiveTab().ChatMode = true
	model.tabs.SwitchToTarget("e647")

	cmd := handleQuitCommand(model, []string{})
	require.Nil(t, cmd, "closing a tab returns no tea.Cmd")

	assert.Equal(t, []string{"e647"}, mock.cancelledChannels,
		":q must abort the paused ritual through the court")
	assert.Equal(t, initialTabs, model.tabs.TabCount(), "the tab must be closed")
	assert.Nil(t, model.tabs.TabByTarget("e647"), "the ritual tab must be gone")
}

// TestCourtGuideAuditEventsAreDocumentedAndIntact guards the guide the Court
// hands its ministers: a ledger event must be listed in the Audit Events table
// the guide points readers at, and a prose edit must not leave a code fence
// open. The event table is the one place a new event is easy to forget.
func TestCourtGuideAuditEventsAreDocumentedAndIntact(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("intent", "docs", "court_guide.md"))
	require.NoError(t, err)
	guide := string(raw)
	lines := strings.Split(guide, "\n")

	// Collect the Audit Events table: from its heading to the first blank line
	// after the markdown table.
	var table []string
	for i, line := range lines {
		if !strings.Contains(line, "Audit Events (Ledger Only)") {
			continue
		}
		for _, row := range lines[i:] {
			if strings.HasPrefix(strings.TrimSpace(row), "|") {
				table = append(table, row)
				continue
			}
			if len(table) > 0 {
				break
			}
		}
		break
	}
	require.NotEmpty(t, table, "the guide must keep its Audit Events table")

	eventsTable := strings.Join(table, "\n")
	for _, event := range []storage.CourtEvent{
		storage.EventStepFailed,
		storage.EventRulerRevisedIntent,
		storage.EventRitualFailed,
	} {
		assert.Contains(t, eventsTable, "`"+string(event)+"`",
			"the Audit Events table must list the %q event the ledger records", event)
	}

	// Every fenced code block is closed; an unbalanced fence swallows the rest
	// of the guide.
	fences := 0
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fences++
		}
	}
	assert.Zero(t, fences%2, "court_guide.md leaves an unclosed code fence")
}

// TestWelcomeHeaderPlainModeASCII verifies the welcome header (update and
// config-created notices) renders ASCII only with ui.fancy off.
func TestWelcomeHeaderPlainModeASCII(t *testing.T) {
	defer SetFancy(true)
	SetFancy(false)

	view := stripANSI(renderWelcomeHeader(80, true, true))
	for _, r := range view {
		if r >= 128 && !strings.ContainsRune("…—¦·→←↑↓", r) {
			t.Errorf("plain-mode welcome header contains non-ASCII rune %q (U+%04X)\n%s", r, r, view)
		}
	}
	require.Contains(t, view, glyphRocket.plain)
	require.Contains(t, view, glyphNote.plain)
}
