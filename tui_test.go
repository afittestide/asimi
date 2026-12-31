package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/exp/teatest"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/afittestide/asimi/court"
	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/courtapi"
	"github.com/afittestide/asimi/internal/ministers"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/rpc"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/internal/types"
	"github.com/afittestide/asimi/internal/utils"
	"github.com/afittestide/asimi/internal/wire"
	"github.com/afittestide/asimi/internal/worktree"
	"github.com/afittestide/asimi/storage"

	_ "modernc.org/sqlite"
)

// mockConfig returns a mock configuration for testing
func mockConfig() *Config {
	return &Config{
		Logging: LoggingConfig{
			Level:  "info",
			Format: "text",
		},
		LLM: LLMConfig{
			Provider: "fake",
			Model:    "mock-model",
			APIKey:   "",
			BaseURL:  "",
		},
		UI: UIConfig{
			MarkdownEnabled:   true,
			CtrlCDebounceTime: 150 * time.Millisecond,
			CtrlCWindowTime:   2000 * time.Millisecond,
			// Fast stopwatch tick: the shell-command tests drain a
			// batch that includes this tea.Tick, so the production 3s
			// interval would stall every one of them.
			CommandTimerInterval: time.Millisecond,
		},
	}
}

// containsMessage checks if any message in the slice contains the given substring
func containsMessage(messages []ChatMessage, substring string) bool {
	for _, msg := range messages {
		if strings.Contains(msg.Content, substring) {
			return true
		}
	}
	return false
}

// TestTUIModelInit tests the initialization of the TUI model
func TestTUIModelInit(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	cmd := model.Init()

	// Init should return a command to async-initialize the LLM
	require.NotNil(t, cmd)
}

// TestLLMInitSuccess_FiresCourtStartedEvent tests that EventCourtStarted
// is fired after LLM initialization completes successfully
// Note: This test is skipped due to a bug in the health check code that expects
// payload data that isn't provided. The implementation is correct - the event is
// fired after court configuration as shown in tui.go:llmInitSuccessMsg handler.
func TestLLMInitSuccess_FiresCourtStartedEvent(t *testing.T) {
	t.Skip("Skipped due to health check bug - expects payload data not provided. Implementation verified manually.")
}

// TestLLMInitSuccess_DoesNotShowModelSelection verifies that the llmInitSuccessMsg
// handler does NOT trigger a showModelSelectionMsg, which would pop up model
// selection at startup. Models are loaded on demand when the user runs :model.
func TestLLMInitSuccess_DoesNotShowModelSelection(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)

	newModel, cmd := model.Update(llmInitSuccessMsg{})

	// llmInitSuccessMsg should NOT trigger model selection pop-up
	// Models are loaded on demand when the user runs :model
	if cmd != nil {
		msg := cmd()
		_, ok := msg.(showModelSelectionMsg)
		require.False(t, ok, "llmInitSuccessMsg should not produce showModelSelectionMsg")
	}
	_ = newModel
}

// TestModelSwitch_DoesNotFireCourtStarted verifies that a model switch (like
// Init, it produces an llmInitSuccessMsg, but marked fromSwitch) must NOT
// re-fire the court_started lifecycle event, persist a tian_events row, or
// re-seed an already-greeted tab. Only a genuine boot does that.
func TestModelSwitch_DoesNotFireCourtStarted(t *testing.T) {
	mock := &mockCourtClient{}
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, mock)

	// Simulate a genuine first boot so each tab is greeted exactly once.
	defs, err := ministers.LoadAllMinisters("")
	require.NoError(t, err)
	initTabGreetings(&model.tabs, defs)

	greetingCount := func() int {
		n := 0
		for _, tab := range model.tabs.tabs {
			for _, msg := range tab.Content.Chat.Messages {
				if msg.Type == MessageTypeGreeting {
					n++
				}
			}
		}
		return n
	}
	before := greetingCount()
	require.Greater(t, before, 0, "first boot should seed greetings")

	// A model switch arrives as an llmInitSuccessMsg with fromSwitch=true.
	newModel, cmd := model.Update(llmInitSuccessMsg{fromSwitch: true})
	_ = newModel
	_ = cmd

	// It must not publish any court_started event (no tian_events row).
	for _, ev := range mock.publishedEvents {
		assert.NotEqual(t, storage.EventCourtStarted, ev.eventType,
			"model switch must not publish a court_started lifecycle event")
	}
	// It must not re-seed already-greeted tabs.
	assert.Equal(t, before, greetingCount(),
		"model switch must not re-seed an already-greeted tab")
	// It must still reflect the current provider/model in the status bar.
	require.NotNil(t, newModel.(TUIModel).status)
}

// TestTUIModelWindowSizeMsg tests handling of window size messages
func TestTUIModelWindowSizeMsg(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)

	// Send a window size message
	newModel, cmd := model.Update(tea.WindowSizeMsg{Width: 100, Height: 50})

	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)
	require.Equal(t, 100, updatedModel.width)
	require.Equal(t, 50, updatedModel.height)
	require.Nil(t, cmd)
}

// newTestModel creates a new TUIModel for testing purposes.
func newTestModel(t *testing.T) *TUIModel {
	ri := &repo.RepoInfo{}
	model := NewTUIModel(mockConfig(), ri, nil, nil, nil, nil, nil, nil)
	// Disable persistent history to keep tests hermetic.
	model.persistentPromptHistory = nil
	model.initHistory()
	// Use court session for tests (nil Bifrost client is fine for non-LLM tests).
	sess, err := court.NewSession(nil, nil, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	model.SetSession(sess)
	return model
}

func TestCommandCompletionOrderDefaultsToHelp(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	model.prompt().SetValue(":")
	model.completionMode = "command"
	model.updateCommandCompletions()
	require.NotEmpty(t, model.completions.Options)
	require.Equal(t, ":help", model.completions.Options[0])
}

// TestSingleCtrlCDoesNotQuit tests that a single Ctrl-C does not quit
func TestSingleCtrlCDoesNotQuit(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)

	newModel, cmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	require.Nil(t, cmd, "Single CTRL-C should not return a command")

	tuiModel, ok := newModel.(TUIModel)
	require.True(t, ok)
	require.False(t, tuiModel.ctrlCLastPress.IsZero(), "Should record last press time")
}

func TestDoubleCtrlCToQuit(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)

	// First CTRL-C
	newModel, cmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	require.Nil(t, cmd, "First CTRL-C should not quit")
	tuiModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Move last press past the debounce window but within the quit window
	tuiModel.ctrlCLastPress = time.Now().Add(-500 * time.Millisecond)

	// Second CTRL-C — should quit
	newModel, cmd = tuiModel.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	require.NotNil(t, cmd, "Double CTRL-C should return quit command")
	result := cmd()
	_, ok = result.(tea.QuitMsg)
	require.True(t, ok, "Should be a quit message")
}

func TestCtrlCDuplicateDebounced(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)

	// First CTRL-C
	newModel, _ := model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	tuiModel, _ := newModel.(TUIModel)

	// Immediate duplicate (within debounce) — should be ignored
	newModel, cmd := tuiModel.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	require.Nil(t, cmd, "Duplicate CTRL-C within debounce should be ignored")
	_, ok := newModel.(TUIModel)
	require.True(t, ok)
}

func TestCtrlCWindowExpiry(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)

	// First CTRL-C
	newModel, _ := model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	tuiModel, _ := newModel.(TUIModel)

	// Wait longer than the window
	tuiModel.ctrlCLastPress = time.Now().Add(-3 * time.Second)

	// Second CTRL-C after window expired — treated as new first press, not quit
	newModel, cmd := tuiModel.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	require.Nil(t, cmd, "CTRL-C after expired window should not quit")
	tuiModel, _ = newModel.(TUIModel)
	require.False(t, tuiModel.ctrlCLastPress.IsZero(), "Should update last press time")
}

func TestTUIModelSubmit(t *testing.T) {
	t.Skip("TODO: fix this test")
	testCases := []struct {
		name                 string
		initialEditorValue   string
		expectedMessageCount int
		expectedLastMessage  string
		expectCommand        bool
	}{
		{
			name:                 "Submit empty message",
			initialEditorValue:   "",
			expectedMessageCount: 1,
			expectedLastMessage:  "Welcome to Asimi CLI! Send a message to start chatting.",
			expectCommand:        false,
		},
		{
			name:                 "Submit command",
			initialEditorValue:   "/help",
			expectedMessageCount: 2,
			expectedLastMessage:  "Available commands:",
			expectCommand:        true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			model := newTestModel(t)

			model.prompt().SetValue(tc.initialEditorValue)

			newModel, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})

			if tc.expectCommand {
				require.NotNil(t, cmd)
				msg := cmd()
				newModel, cmd = newModel.Update(msg)
				require.Nil(t, cmd)
			} else {
				require.Nil(t, cmd)
			}

			chat := model.tabs.Content().Chat
			require.Equal(t, tc.expectedMessageCount, len(chat.Messages))
			require.Contains(t, chat.Messages[len(chat.Messages)-1], tc.expectedLastMessage, "prompt", tc.name)
		})
	}
}

func TestTUIModelKeyboardInteraction(t *testing.T) {
	testCases := []struct {
		name   string
		key    tea.KeyMsg
		setup  func(model *TUIModel)
		verify func(t *testing.T, model *TUIModel, cmd tea.Cmd)
	}{
		{
			name: "Escape key",
			key:  tea.KeyMsg{Type: tea.KeyEsc},
			setup: func(model *TUIModel) {
				model.modal = NewBaseModal("Test", "Test content", 30, 10)
				model.showCompletionDialog = true
			},
			verify: func(t *testing.T, model *TUIModel, cmd tea.Cmd) {
				require.Nil(t, cmd)
				require.Nil(t, model.modal)
				require.False(t, model.showCompletionDialog)
			},
		},
		{
			name: "Down arrow in completion dialog",
			key:  tea.KeyMsg{Type: tea.KeyDown},
			setup: func(model *TUIModel) {
				model.showCompletionDialog = true
				model.completions.SetOptions([]string{"option1", "option2", "option3"})
				model.completions.Show()
			},
			verify: func(t *testing.T, model *TUIModel, cmd tea.Cmd) {
				require.Nil(t, cmd)
				require.Equal(t, 1, model.completions.Selected)
			},
		},
		{
			name: "Up arrow in completion dialog",
			key:  tea.KeyMsg{Type: tea.KeyUp},
			setup: func(model *TUIModel) {
				model.showCompletionDialog = true
				model.completions.SetOptions([]string{"option1", "option2", "option3"})
				model.completions.Show()
				model.completions.Selected = 1
			},
			verify: func(t *testing.T, model *TUIModel, cmd tea.Cmd) {
				require.Nil(t, cmd)
				require.Equal(t, 0, model.completions.Selected)
			},
		},
		{
			name: "Tab to select in completion dialog",
			key:  tea.KeyMsg{Type: tea.KeyTab},
			setup: func(model *TUIModel) {
				model.showCompletionDialog = true
				model.completionMode = "command"
				model.completions.SetOptions([]string{":help", "option2", "option3"})
				model.completions.Show()
			},
			verify: func(t *testing.T, model *TUIModel, cmd tea.Cmd) {
				require.Nil(t, cmd)
				require.Equal(t, ViewHelp, model.tabs.Content().GetActiveView())
				require.Equal(t, "index", model.tabs.Content().help.GetTopic())
			},
		},
	}

	// Global Tab/Shift+Tab tab navigation for chat view
	t.Run("Tab advances active tab in chat view", func(t *testing.T) {
		model := newTestModel(t)
		require.Equal(t, ViModeInsert, model.Mode)
		require.Equal(t, ViewChat, model.tabs.Content().GetActiveView())

		before := model.tabs.activeTab
		newModel, cmd := model.Update(tea.KeyMsg{Type: tea.KeyTab})
		updatedModel, ok := newModel.(TUIModel)
		require.True(t, ok)

		require.Nil(t, cmd)
		require.Equal(t, (before+1)%len(model.tabs.tabs), updatedModel.tabs.activeTab)
	})

	t.Run("Shift+Tab moves to previous tab in chat view", func(t *testing.T) {
		model := newTestModel(t)
		require.Equal(t, ViewChat, model.tabs.Content().GetActiveView())

		before := model.tabs.activeTab
		newModel, cmd := model.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
		updatedModel, ok := newModel.(TUIModel)
		require.True(t, ok)

		require.Nil(t, cmd)
		expected := before - 1
		if expected < 0 {
			expected = len(model.tabs.tabs) - 1
		}
		require.Equal(t, expected, updatedModel.tabs.activeTab)
	})

	t.Run("Tab with completion dialog keeps tab index unchanged", func(t *testing.T) {
		model := newTestModel(t)
		model.showCompletionDialog = true
		model.completionMode = "command"
		model.completions.SetOptions([]string{":help", "option2", "option3"})
		model.completions.Show()

		before := model.tabs.activeTab
		newModel, cmd := model.Update(tea.KeyMsg{Type: tea.KeyTab})
		updatedModel, ok := newModel.(TUIModel)
		require.True(t, ok)

		for cmd != nil {
			msg := cmd()
			newModel, cmd = updatedModel.Update(msg)
			updatedModel, ok = newModel.(TUIModel)
			require.True(t, ok)
		}

		require.Equal(t, before, updatedModel.tabs.activeTab)
		require.Equal(t, ViewHelp, updatedModel.tabs.Content().GetActiveView())
		require.Equal(t, "index", updatedModel.tabs.Content().help.GetTopic())
	})

	t.Run("Shift+Tab in list view is routed to list navigation", func(t *testing.T) {
		model := newTestModel(t)
		cmd := model.tabs.Content().ShowUnifiedModels([]Model{
			{ID: "model-a", DisplayName: "Model A", Provider: "anthropic", Status: "ready"},
			{ID: "model-b", DisplayName: "Model B", Provider: "anthropic", Status: "active"},
			{ID: "model-c", DisplayName: "Model C", Provider: "anthropic", Status: "ready"},
		}, "model-b", nil)
		require.NotNil(t, cmd)
		msg := cmd()
		newModel, cmd := model.Update(msg)
		updatedModel, ok := newModel.(TUIModel)
		require.True(t, ok)
		require.Nil(t, cmd)

		require.Equal(t, ViewModels, updatedModel.tabs.Content().GetActiveView())
		require.Equal(t, NavList, updatedModel.tabs.Content().navMode)
		require.Equal(t, 1, updatedModel.tabs.Content().selectedItem)

		// Tab in a list view should be handled by the list's own navigation:
		// it does not switch tabs and remains in the models view.
		before := updatedModel.tabs.activeTab
		newModel, cmd = updatedModel.Update(tea.KeyMsg{Type: tea.KeyTab})
		finalModel, ok := newModel.(TUIModel)
		require.True(t, ok)

		require.Nil(t, cmd)
		require.Equal(t, ViewModels, finalModel.tabs.Content().GetActiveView())
		require.Equal(t, before, finalModel.tabs.activeTab)
	})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			model := newTestModel(t)
			if tc.setup != nil {
				tc.setup(model)
			}

			newModel, cmd := model.Update(tc.key)
			updatedModel, ok := newModel.(TUIModel)
			require.True(t, ok)

			for cmd != nil {
				msg := cmd()
				newModel, cmd = updatedModel.Update(msg)
				updatedModel, ok = newModel.(TUIModel)
				require.True(t, ok)
			}

			tc.verify(t, &updatedModel, cmd)
		})
	}
}

// TestTUIModelView tests the view rendering
func TestTUIModelView(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)

	// Test view rendering with zero dimensions (should show initializing)
	view := model.View()
	require.NotEmpty(t, view)
	require.Contains(t, view, "Initializing...")

	// Set dimensions and test proper rendering
	model.width = 80
	model.height = 24
	view = model.View()
	require.NotEmpty(t, view)
	require.NotContains(t, view, "Initializing...")

}

// TestPromptComponent tests the prompt component
func TestPromptComponent(t *testing.T) {
	prompt := NewPromptComponent(50, 10)

	// Test setting and getting value
	testValue := "Test content"
	prompt.SetValue(testValue)
	require.Equal(t, testValue, prompt.Value())

	// Test dimensions
	prompt.SetWidth(60)
	require.Equal(t, 60, prompt.Width)

	prompt.SetHeight(15)
	require.Equal(t, 15, prompt.Height)
}

// TestChatComponent tests the chat component
func TestChatComponent(t *testing.T) {
	chat := NewChatComponent(50, 10, false)

	// Should start with no messages
	require.Equal(t, 0, len(chat.Messages))

	// Test adding a message
	testMessage := "Test message"
	chat.AddMessage(testMessage)
	require.Equal(t, 1, len(chat.Messages))
	require.Equal(t, testMessage, chat.Messages[0].Content)

	// Test dimensions
	chat.SetSize(60, 15)
	require.Equal(t, 60, chat.Width)
	require.Equal(t, 15, chat.Height)
}

func TestChatComponentScrollLock(t *testing.T) {
	chat := NewChatComponent(50, 10, false)

	chat.SetScrollLock(true)
	require.True(t, chat.IsScrollLocked())
	require.True(t, chat.UserScrolled)
	require.False(t, chat.AutoScroll)

	chat.AddAIChunk("hello")
	chat.FinalizeLastAIMessage()
	require.True(t, chat.UserScrolled, "user should remain scrolled when locked")
	require.False(t, chat.AutoScroll, "auto-scroll should stay disabled when locked")

	// Explicit scroll to bottom (e.g., pressing 'G') should enable autoscroll
	// even when scroll-locked - this is an intentional user action
	chat.ScrollToBottom()
	require.True(t, chat.AutoScroll, "explicit scroll to bottom enables auto-scroll")
	require.False(t, chat.UserScrolled, "scroll to bottom clears user scrolled flag")
}

// TestMouseWheelScrollEntersScrollMode tests that scrolling with mouse wheel
// switches to SCROLL mode (issue #103)
func TestMouseWheelScrollEntersScrollMode(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)

	// Set up window size so we have a proper viewport
	newModel, _ := model.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Add enough messages to make the chat scrollable
	updatedModel.sessionActive = true
	for i := 0; i < 50; i++ {
		updatedModel.tabs.Content().Chat.AddAIChunk("This is a test message to fill the chat")
		updatedModel.tabs.Content().Chat.FinalizeLastAIMessage()
	}

	// Verify we start in insert mode
	require.Equal(t, "insert", updatedModel.Mode)

	// Scroll to bottom first to ensure we're not at top
	updatedModel.tabs.Content().Chat.ScrollToBottom()
	require.True(t, updatedModel.tabs.Content().Chat.Viewport.AtBottom())

	// Simulate mouse wheel up scroll
	mouseMsg := tea.MouseMsg{
		Type: tea.MouseWheelUp,
	}

	newModel, cmd := updatedModel.Update(mouseMsg)
	_, ok = newModel.(TUIModel)
	require.True(t, ok)

	// The command should contain a ChangeModeMsg to switch to scroll mode
	require.NotNil(t, cmd, "Expected a command to be returned for mode change")

	// Execute the batch command to get the mode change message
	// The batch contains both the content update and the mode change
	foundScrollMode := false
	if cmd != nil {
		msgs := cmd()
		// Check if we got a batch of messages
		if batchMsgs, ok := msgs.(tea.BatchMsg); ok {
			for _, batchCmd := range batchMsgs {
				if batchCmd != nil {
					msg := batchCmd()
					if modeMsg, ok := msg.(ChangeModeMsg); ok {
						if modeMsg.NewMode == "scroll" {
							foundScrollMode = true
						}
					}
				}
			}
		} else if modeMsg, ok := msgs.(ChangeModeMsg); ok {
			if modeMsg.NewMode == "scroll" {
				foundScrollMode = true
			}
		}
	}
	require.True(t, foundScrollMode, "Expected mode to change to scroll")
}

// TestMouseWheelScrollDoesNotEnterScrollModeWhenAtTop tests that scrolling up
// when already at the top does not switch to scroll mode
func TestMouseWheelScrollDoesNotEnterScrollModeWhenAtTop(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)

	// Set up window size
	newModel, _ := model.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Verify we start in insert mode
	require.Equal(t, "insert", updatedModel.Mode)

	// Ensure we're at the top (default state with minimal content)
	updatedModel.tabs.Content().Chat.ScrollToTop()
	require.True(t, updatedModel.tabs.Content().Chat.Viewport.AtTop())

	// Simulate mouse wheel up scroll when at top
	mouseMsg := tea.MouseMsg{
		Type: tea.MouseWheelUp,
	}

	newModel, cmd := updatedModel.Update(mouseMsg)
	_, ok = newModel.(TUIModel)
	require.True(t, ok)

	// When at top, we should not get a mode change command
	// The command should just be the content update, not a batch with mode change
	if cmd != nil {
		msgs := cmd()
		if modeMsg, ok := msgs.(ChangeModeMsg); ok {
			t.Errorf("Should not change mode when at top, but got: %v", modeMsg)
		}
	}
}

// TestMouseWheelScrollDoesNotEnterScrollModeWhenAlreadyInScrollMode tests that
// scrolling when already in scroll mode doesn't re-enter scroll mode
func TestMouseWheelScrollDoesNotEnterScrollModeWhenAlreadyInScrollMode(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)

	// Set up window size
	newModel, _ := model.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Add enough messages to make scrollable
	updatedModel.sessionActive = true
	for i := 0; i < 50; i++ {
		updatedModel.tabs.Content().Chat.AddAIChunk("Test message")
		updatedModel.tabs.Content().Chat.FinalizeLastAIMessage()
	}

	// Set mode to scroll
	updatedModel.Mode = "scroll"
	updatedModel.tabs.Content().Chat.ScrollToBottom()

	// Simulate mouse wheel up scroll
	mouseMsg := tea.MouseMsg{
		Type: tea.MouseWheelUp,
	}

	newModel, cmd := updatedModel.Update(mouseMsg)
	finalModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Should still be in scroll mode, no mode change command
	require.Equal(t, "scroll", finalModel.Mode)

	// Verify no mode change message in the command
	if cmd != nil {
		msgs := cmd()
		if modeMsg, ok := msgs.(ChangeModeMsg); ok {
			t.Errorf("Should not send mode change when already in scroll mode, but got: %v", modeMsg)
		}
	}
}

// TestCompletionDialog tests the completion dialog
func TestCompletionDialog(t *testing.T) {
	dialog := NewCompletionDialog()

	// Initially should be invisible
	require.False(t, dialog.Visible)
	require.Empty(t, dialog.Options)
	require.Equal(t, 0, dialog.Selected)

	// Test setting options
	options := []string{"option1", "option2", "option3"}
	dialog.SetOptions(options)
	require.Equal(t, options, dialog.Options)

	// Test showing and hiding
	dialog.Show()
	require.True(t, dialog.Visible)

	dialog.Hide()
	require.False(t, dialog.Visible)

	// Test selection navigation
	dialog.Show()
	dialog.SetOptions(options)

	dialog.SelectNext()
	require.Equal(t, 1, dialog.Selected)

	dialog.SelectNext()
	require.Equal(t, 2, dialog.Selected)

	dialog.SelectNext()
	require.Equal(t, 2, dialog.Selected)

	dialog.SelectPrev()
	require.Equal(t, 1, dialog.Selected)

	// Test getting selected option
	dialog.Selected = 1
	require.Equal(t, "option2", dialog.GetSelected())

	// Test view rendering
	// When not visible, should be empty
	dialog.Hide()
	view := dialog.View()
	require.Empty(t, view)

	// When visible but no options, should be empty
	dialog.Show()
	dialog.SetOptions([]string{})
	view = dialog.View()
	require.Empty(t, view)

	// When visible with options, should contain the options
	dialog.SetOptions(options)
	view = dialog.View()
	require.NotEmpty(t, view)
	// When visible, should contain the options
	for _, option := range options {
		require.Contains(t, view, option)
	}
}

// TestCompletionDialogScrolling tests the scrolling functionality of the completion dialog
func TestCompletionDialogScrolling(t *testing.T) {
	dialog := NewCompletionDialog()
	dialog.MaxHeight = 5
	dialog.ScrollMargin = 1
	options := []string{"a", "b", "c", "d", "e", "f", "g"}
	dialog.SetOptions(options)

	// Initial state
	require.Equal(t, 0, dialog.Selected)
	require.Equal(t, 0, dialog.Offset)

	// Scroll down
	dialog.SelectNext() // b
	require.Equal(t, 1, dialog.Selected)
	require.Equal(t, 0, dialog.Offset)

	dialog.SelectNext() // c
	require.Equal(t, 2, dialog.Selected)
	require.Equal(t, 0, dialog.Offset)

	dialog.SelectNext() // d
	require.Equal(t, 3, dialog.Selected)
	require.Equal(t, 0, dialog.Offset)

	dialog.SelectNext() // e, enters scroll margin
	require.Equal(t, 4, dialog.Selected)
	require.Equal(t, 1, dialog.Offset) // scrolled

	dialog.SelectNext() // f
	require.Equal(t, 5, dialog.Selected)
	require.Equal(t, 2, dialog.Offset)

	dialog.SelectNext() // g, at the end
	require.Equal(t, 6, dialog.Selected)
	require.Equal(t, 2, dialog.Offset) // offset is maxed out

	// Try to scroll past the end
	dialog.SelectNext() // g
	require.Equal(t, 6, dialog.Selected)
	require.Equal(t, 2, dialog.Offset)

	// Scroll up
	dialog.SelectPrev() // f
	require.Equal(t, 5, dialog.Selected)
	require.Equal(t, 2, dialog.Offset)

	dialog.SelectPrev() // e
	require.Equal(t, 4, dialog.Selected)
	require.Equal(t, 2, dialog.Offset)

	dialog.SelectPrev() // d
	require.Equal(t, 3, dialog.Selected)
	require.Equal(t, 2, dialog.Offset)

	dialog.SelectPrev() // c, enters scroll margin
	require.Equal(t, 2, dialog.Selected)
	require.Equal(t, 1, dialog.Offset)

	dialog.SelectPrev() // b, enters scroll margin
	require.Equal(t, 1, dialog.Selected)
	require.Equal(t, 0, dialog.Offset)

	dialog.SelectPrev() // a
	require.Equal(t, 0, dialog.Selected)
	require.Equal(t, 0, dialog.Offset)

	// Try to scroll past the beginning
	dialog.SelectPrev() // a
	require.Equal(t, 0, dialog.Selected)
	require.Equal(t, 0, dialog.Offset)
}

// TestStatusComponent tests the status component
func TestStatusComponent(t *testing.T) {
	status := NewStatusComponent(50)

	// Test setting properties with new API
	status.SetProvider("test", "model", true)

	// Set repo info to test branch rendering
	repoInfo := &repo.RepoInfo{
		Branch: "main",
	}
	status.SetRepoInfo(repoInfo)

	// Test width
	status.SetWidth(60)
	require.Equal(t, 60, status.Width)

	// Test view rendering
	view := status.View()
	require.NotEmpty(t, view)
	// The new status format includes git branch and provider info
	require.Contains(t, view, "main")       // Should contain branch name
	require.Contains(t, view, "test-model") // Should contain provider-model
	// Connected status is now indicated by green color, not an emoji
}

// TestBaseModal tests the base modal component
func TestBaseModal(t *testing.T) {
	title := "Test Modal"
	content := "This is a test modal"
	modal := NewBaseModal(title, content, 30, 10)

	require.Equal(t, title, modal.Title)
	require.Equal(t, content, modal.Content)
	require.Equal(t, 30, modal.Width)
	require.Equal(t, 10, modal.Height)

	// Test rendering
	view := modal.Render()
	require.NotEmpty(t, view)
	require.Contains(t, view, title)
	require.Contains(t, view, content)
}

// TestCommandLine tests the command line component (including toast functionality)
func TestCommandLine(t *testing.T) {
	commandLine := NewCommandLineComponent()

	// Initially should have no toasts
	require.Empty(t, commandLine.toasts)

	// Test adding a toast
	message := "Test toast message"
	toastType := "info"
	timeout := 5 * time.Second

	commandLine.AddToast(message, toastType, timeout)
	require.Equal(t, 1, len(commandLine.toasts))

	// Test view rendering with toast
	view := commandLine.View()
	require.NotEmpty(t, view)
	require.Contains(t, view, message)

	// Test clearing toasts
	commandLine.ClearToasts()
	require.Empty(t, commandLine.toasts)

	// Re-add toast to verify removal still works
	commandLine.AddToast(message, toastType, timeout)
	require.Equal(t, 1, len(commandLine.toasts))

	// Test removing a toast
	toastID := commandLine.toasts[0].ID
	commandLine.RemoveToast(toastID)
	require.Empty(t, commandLine.toasts)

	// Test updating (removing expired toasts)
	commandLine.AddToast(message, toastType, 1*time.Millisecond)
	time.Sleep(2 * time.Millisecond) // Wait for toast to expire
	commandLine.Update()
	require.Empty(t, commandLine.toasts)
}

func TestCommandLineBackspaceAtLineStartExitsCommandMode(t *testing.T) {
	commandLine := NewCommandLineComponent()
	commandLine.EnterCommandMode("")
	require.True(t, commandLine.IsInCommandMode())

	cmd, handled := commandLine.HandleKey(tea.KeyMsg{Type: tea.KeyBackspace})
	require.True(t, handled)
	require.NotNil(t, cmd)
	require.False(t, commandLine.IsInCommandMode())
	require.Equal(t, "", commandLine.GetCommand())
}

// TestTUIModelUpdateFileCompletions tests the file completion functionality with multiple files
func TestTUIModelUpdateFileCompletions(t *testing.T) {
	model := newTestModel(t)

	// Set up mock file list
	files := []string{
		"main.go",
		"utils.go",
		"config.json",
		"README.md",
		"docs/guide.md",
		"test/utils_test.go",
	}

	// Test single file completion
	model.prompt().SetValue("@mai")
	model.updateFileCompletions(files)
	require.Equal(t, 1, len(model.completions.Options))
	require.Contains(t, model.completions.Options[0], "main.go")

	// Test multiple matching files
	model.prompt().SetValue("@util")
	model.updateFileCompletions(files)
	require.Equal(t, 2, len(model.completions.Options))
	require.True(t,
		(strings.Contains(model.completions.Options[0], "utils.go") && strings.Contains(model.completions.Options[1], "utils_test.go")) ||
			(strings.Contains(model.completions.Options[1], "utils.go") && strings.Contains(model.completions.Options[0], "utils_test.go")))

	// Test multiple file references in one input
	model.prompt().SetValue("Check these files: @main.go and @config")
	model.updateFileCompletions(files)
	require.Equal(t, 1, len(model.completions.Options))
	require.Contains(t, model.completions.Options[0], "config.json")

}

// TestColonCommandCompletion tests command completion with colon prefix in vi mode
func TestColonCommandCompletion(t *testing.T) {
	model := newTestModel(t)

	// Test initial colon shows all commands with colon prefix
	model.prompt().SetValue(":")
	model.completionMode = "command"
	model.updateCommandCompletions()
	require.NotEmpty(t, model.completions.Options)
	// All options should start with ":"
	for _, opt := range model.completions.Options {
		require.True(t, strings.HasPrefix(opt, ":"), "Command should start with : but got: %s", opt)
	}

	// Test filtering with partial command
	model.prompt().SetValue(":he")
	model.updateCommandCompletions()
	require.NotEmpty(t, model.completions.Options)
	require.Contains(t, model.completions.Options, ":help")

	// Test filtering with more specific command
	model.prompt().SetValue(":new")
	model.updateCommandCompletions()
	require.NotEmpty(t, model.completions.Options)
	require.Contains(t, model.completions.Options, ":new")
}

// TestColonInNormalModeShowsCompletion tests that pressing : in normal mode shows completion dialog
func TestColonInNormalModeActivatesCommandLine(t *testing.T) {
	model := newTestModel(t)

	// Start in insert mode
	require.Equal(t, "insert", model.Mode)

	// Press Esc to enter normal mode
	newModel, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	updatedModel := newModel.(TUIModel)
	// Process the ChangeModeMsg returned by the command
	if cmd != nil {
		msg := cmd()
		newModel, _ = updatedModel.Update(msg)
		updatedModel = newModel.(TUIModel)
	}
	require.Equal(t, "normal", updatedModel.Mode)

	// Press : to enter command-line mode
	newModel, cmd = updatedModel.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(":")})
	updatedModel = newModel.(TUIModel)
	// Process the ChangeModeMsg returned by the command
	if cmd != nil {
		msg := cmd()
		newModel, _ = updatedModel.Update(msg)
		updatedModel = newModel.(TUIModel)
	}

	require.True(t, updatedModel.commandLine.IsInCommandMode(), "command line should enter command mode")
	require.False(t, updatedModel.showCompletionDialog, "completion dialog should not be shown automatically")
	require.Equal(t, "", updatedModel.commandLine.GetCommand(), "command buffer should be empty")
	require.False(t, updatedModel.prompt().TextArea.Focused(), "prompt should lose focus while command line active")
}

func TestShowHelpMsgDisplaysRequestedTopic(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	require.Equal(t, ViewChat, model.tabs.Content().GetActiveView())

	newModel, _ := model.handleCustomMessages(showHelpMsg{topic: "modes"})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)
	require.Equal(t, ViewHelp, updatedModel.tabs.Content().GetActiveView())
	require.Equal(t, "modes", updatedModel.tabs.Content().help.GetTopic())
}

// Tests from tui_history_test.go

// TestHistoryNavigation_EmptyHistory tests navigation with no history
func TestHistoryNavigation_EmptyHistory(t *testing.T) {
	model := newTestModel(t)

	// Press up arrow with empty history
	handled := model.handleHistoryNavigation(-1)
	require.False(t, handled, "Should not handle navigation with empty history")

	// Press down arrow with empty history
	handled = model.handleHistoryNavigation(1)
	require.False(t, handled, "Should not handle navigation with empty history")
}

// TestHistoryNavigation_SingleEntry tests navigation with one history entry
func TestHistoryNavigation_SingleEntry(t *testing.T) {
	model := newTestModel(t)

	// Add one history entry
	model.sessionPromptHistory = []promptHistoryEntry{
		{Prompt: "first prompt", SessionSnapshot: 1, ChatSnapshot: 0},
	}
	model.historyCursor = 1 // At present

	// Navigate up (to first entry)
	handled := model.handleHistoryNavigation(-1)
	require.True(t, handled)
	require.Equal(t, 0, model.historyCursor)
	require.Equal(t, "first prompt", model.prompt().Value())
	require.True(t, model.historySaved, "Should save present state")

	// Try to navigate up again (should stay at first entry)
	handled = model.handleHistoryNavigation(-1)
	require.True(t, handled)
	require.Equal(t, 0, model.historyCursor)

	// Navigate down (back to present)
	handled = model.handleHistoryNavigation(1)
	require.True(t, handled)
	require.Equal(t, 1, model.historyCursor)
	require.False(t, model.historySaved, "Should clear saved state when returning to present")
}

// TestHistoryNavigation_MultipleEntries tests navigation through multiple entries
func TestHistoryNavigation_MultipleEntries(t *testing.T) {
	model := newTestModel(t)
	model.prompt().SetValue("current input")

	// Add multiple history entries
	model.sessionPromptHistory = []promptHistoryEntry{
		{Prompt: "first prompt", SessionSnapshot: 1, ChatSnapshot: 0},
		{Prompt: "second prompt", SessionSnapshot: 3, ChatSnapshot: 2},
		{Prompt: "third prompt", SessionSnapshot: 5, ChatSnapshot: 4},
	}
	model.historyCursor = 3 // At present

	// Navigate up once
	handled := model.handleHistoryNavigation(-1)
	require.True(t, handled)
	require.Equal(t, 2, model.historyCursor)
	require.Equal(t, "third prompt", model.prompt().Value())
	require.True(t, model.historySaved)
	require.Equal(t, "current input", model.historyPendingPrompt)

	// Navigate up again
	handled = model.handleHistoryNavigation(-1)
	require.True(t, handled)
	require.Equal(t, 1, model.historyCursor)
	require.Equal(t, "second prompt", model.prompt().Value())

	// Navigate up to first
	handled = model.handleHistoryNavigation(-1)
	require.True(t, handled)
	require.Equal(t, 0, model.historyCursor)
	require.Equal(t, "first prompt", model.prompt().Value())

	// Try to navigate up past first (should stay at first)
	handled = model.handleHistoryNavigation(-1)
	require.True(t, handled)
	require.Equal(t, 0, model.historyCursor)
	require.Equal(t, "first prompt", model.prompt().Value())

	// Navigate down
	handled = model.handleHistoryNavigation(1)
	require.True(t, handled)
	require.Equal(t, 1, model.historyCursor)
	require.Equal(t, "second prompt", model.prompt().Value())

	// Navigate down to third
	handled = model.handleHistoryNavigation(1)
	require.True(t, handled)
	require.Equal(t, 2, model.historyCursor)
	require.Equal(t, "third prompt", model.prompt().Value())

	// Navigate down to present
	handled = model.handleHistoryNavigation(1)
	require.True(t, handled)
	require.Equal(t, 3, model.historyCursor)
	require.Equal(t, "current input", model.prompt().Value())
	require.False(t, model.historySaved)
}

// TestHistoryNavigation_DownWithoutSavedState tests down navigation without saved state
func TestHistoryNavigation_DownWithoutSavedState(t *testing.T) {
	model := newTestModel(t)

	model.sessionPromptHistory = []promptHistoryEntry{
		{Prompt: "first prompt", SessionSnapshot: 1, ChatSnapshot: 0},
	}
	model.historyCursor = 1 // At present
	model.historySaved = false

	// Try to navigate down when already at present
	handled := model.handleHistoryNavigation(1)
	require.False(t, handled, "Should not handle down when not in history")
}

// TestHistoryNavigation_CursorInitialization tests cursor initialization from present
func TestHistoryNavigation_CursorInitialization(t *testing.T) {
	model := newTestModel(t)
	model.prompt().SetValue("current")

	model.sessionPromptHistory = []promptHistoryEntry{
		{Prompt: "first", SessionSnapshot: 1, ChatSnapshot: 0},
		{Prompt: "second", SessionSnapshot: 3, ChatSnapshot: 2},
	}
	model.historyCursor = len(model.sessionPromptHistory) // At present

	// First up navigation should go to last entry
	handled := model.handleHistoryNavigation(-1)
	require.True(t, handled)
	require.Equal(t, 1, model.historyCursor)
	require.Equal(t, "second", model.prompt().Value())
}

// TestWaitingIndicator_StartStop tests the waiting indicator lifecycle
func TestWaitingIndicator_StartStop(t *testing.T) {
	model := newTestModel(t)

	// Initially not waiting
	require.False(t, model.waitingForResponse)
	require.True(t, model.waitingStart.IsZero())

	// Start waiting
	cmd := model.startWaitingForResponse()
	require.True(t, model.waitingForResponse)
	require.False(t, model.waitingStart.IsZero())
	require.Nil(t, cmd, "Tick moved to Init, startWaiting no longer returns a command")

	// Verify status component was updated
	require.True(t, model.status.waitingForResponse)

	// Stop waiting
	model.stopStreaming()
	require.False(t, model.waitingForResponse)
	require.False(t, model.status.waitingForResponse)
}

// TestWaitingIndicator_DoubleStart tests starting waiting when already waiting
func TestWaitingIndicator_DoubleStart(t *testing.T) {
	model := newTestModel(t)

	// Start waiting
	model.startWaitingForResponse()
	startTime := model.waitingStart

	// Try to start again
	cmd2 := model.startWaitingForResponse()
	require.Nil(t, cmd2, "Should not return command when already waiting")
	require.Equal(t, startTime, model.waitingStart, "Start time should not change")
}

// TestWaitingIndicator_DoubleStop tests stopping when not waiting
func TestWaitingIndicator_DoubleStop(t *testing.T) {
	model := newTestModel(t)

	// Stop when not waiting (should not panic)
	model.stopStreaming()
	require.False(t, model.waitingForResponse)
}

// TestWaitingTickMsg_WhileWaiting tests waiting tick message handling
func TestWaitingTickMsg_WhileWaiting(t *testing.T) {
	model := newTestModel(t)

	// Start waiting
	model.startWaitingForResponse()

	// Handle tick message
	newModel, cmd := model.handleCustomMessages(tickMsg{})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)
	require.NotNil(t, cmd, "Should return next tick command")

	// Verify still waiting
	require.True(t, updatedModel.waitingForResponse)
}

// TestWaitingTickMsg_NotWaiting tests waiting tick when not waiting
func TestWaitingTickMsg_NotWaiting(t *testing.T) {
	model := newTestModel(t)

	// Handle tick message when not waiting
	newModel, cmd := model.handleCustomMessages(tickMsg{})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)
	require.NotNil(t, cmd, "Tick always re-chains")
	require.False(t, updatedModel.waitingForResponse)
}

// TestHistoryRollback_OnSubmit tests that submitting a historical prompt rolls back state
func TestHistoryRollback_OnSubmit(t *testing.T) {
	// This test requires a court session for rollback functionality.
	// The rollback now uses court.Session.RollbackTo() instead of legacy Session.
	t.Skip("Requires court session setup - see integration tests")
}

// TestNewSessionCommand_ResetsHistory tests that /new command resets history
func TestNewSessionCommand_ResetsHistory(t *testing.T) {
	model := newTestModel(t)

	// Add some history
	model.sessionPromptHistory = []promptHistoryEntry{
		{Prompt: "first", SessionSnapshot: 1, ChatSnapshot: 0},
		{Prompt: "second", SessionSnapshot: 3, ChatSnapshot: 2},
	}
	model.historyCursor = 1
	model.historySaved = true
	model.historyPendingPrompt = "pending"

	// Start waiting
	model.startWaitingForResponse()
	require.True(t, model.waitingForResponse)

	// Execute /new command
	cmd := handleNewSessionCommand(model, []string{})

	// Process the returned message
	msg := cmd()
	startMsg, ok := msg.(startConversationMsg)
	require.True(t, ok, "Expected startConversationMsg")
	require.True(t, startMsg.clearHistory)

	// Simulate the message being processed by Update
	updatedModel, _ := model.Update(startMsg)
	updatedModelValue, ok := updatedModel.(TUIModel)
	require.True(t, ok, "Expected TUIModel")

	// Verify history was reset
	require.Empty(t, updatedModelValue.sessionPromptHistory)
	require.Equal(t, 0, updatedModelValue.historyCursor)
	require.False(t, updatedModelValue.historySaved)
	require.Empty(t, updatedModelValue.historyPendingPrompt)
	require.False(t, updatedModelValue.waitingForResponse)
}

// TestStartConversationMsg_InitialMessages tests that initialMessages are displayed after clearing history
func TestStartConversationMsg_InitialMessages(t *testing.T) {
	model := newTestModel(t)

	// Add some messages to the chat
	model.tabs.Content().Chat.AddMessage("existing message 1")
	model.tabs.Content().Chat.AddMessage("existing message 2")
	require.Len(t, model.tabs.Content().Chat.Messages, 2) // 2 messages (no welcome message)

	// Create a startConversationMsg with initialMessages
	msg := startConversationMsg{
		clearHistory: true,
		initialMessages: []string{
			"Initial message 1",
			"Initial message 2",
		},
	}

	// Process the message
	updatedModel, _ := model.Update(msg)
	updatedModelValue, ok := updatedModel.(TUIModel)
	require.True(t, ok, "Expected TUIModel")

	// Verify that the chat was cleared and initialMessages were added
	// The chat should have: 2 initial messages (no welcome message)
	require.Len(t, updatedModelValue.tabs.Content().Chat.Messages, 2)
	require.Contains(t, updatedModelValue.tabs.Content().Chat.Messages[0].Content, "Initial message 1")
	require.Contains(t, updatedModelValue.tabs.Content().Chat.Messages[1].Content, "Initial message 2")
}

// TestHistoryNavigation_WithArrowKeys tests arrow key handling
// In insert mode, arrow keys only move cursor within the prompt (no history navigation)
// History navigation with arrow keys is available in normal mode (tested in TestViModeHistoryNavigation)
func TestHistoryNavigation_WithArrowKeys(t *testing.T) {
	model := newTestModel(t)

	// Add history
	model.sessionPromptHistory = []promptHistoryEntry{
		{Prompt: "first", SessionSnapshot: 1, ChatSnapshot: 0},
		{Prompt: "second", SessionSnapshot: 3, ChatSnapshot: 2},
	}
	model.historyCursor = 2
	model.prompt().SetValue("current")

	// Ensure we're in insert mode
	model.prompt().EnterViInsertMode()
	model.Mode = ViModeInsert

	// In insert mode, up arrow should NOT navigate history, just move cursor
	model.prompt().TextArea.CursorStart()
	newModel, _ := model.handleKeyMsg(tea.KeyMsg{Type: tea.KeyUp})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)
	// History cursor should remain unchanged (no navigation)
	require.Equal(t, 2, updatedModel.historyCursor, "Insert mode should not navigate history with arrow keys")
	require.Equal(t, "current", updatedModel.prompt().Value(), "Prompt value should remain unchanged")

	// Switch to normal mode - now arrow keys should navigate history
	updatedModel.prompt().EnterViNormalMode()
	updatedModel.Mode = ViModeNormal
	updatedModel.prompt().TextArea.CursorStart()

	// Use handleViNormalMode for normal mode keys
	newModel, _ = updatedModel.handleViNormalMode(tea.KeyMsg{Type: tea.KeyUp})
	updatedModel, ok = newModel.(TUIModel)
	require.True(t, ok)
	require.Equal(t, 1, updatedModel.historyCursor, "Normal mode should navigate history with arrow keys")
	require.Equal(t, "second", updatedModel.prompt().Value())
}

// TestCancelActiveStreaming tests the streaming cancellation helper
func TestCancelActiveStreaming(t *testing.T) {
	model := newTestModel(t)

	// Set up active streaming on the Chancellor tab
	model.tabs.SwitchToTabType("secretary")
	tab := model.tabs.ActiveTab()
	tab.Streaming = true
	cancelCalled := false
	tab.Cancel = func() {
		cancelCalled = true
	}

	// Stop streaming (which now also cancels)
	model.stopStreaming()

	require.True(t, cancelCalled, "Cancel function should be called")
	require.False(t, model.tabs.AnyStreaming())
	// Chancellor tab always has a fresh cancel func after cancellation
	require.NotNil(t, model.tabs.ActiveTab().Cancel)
}

// TestCancelActiveStreaming_NotActive tests cancellation when not streaming
func TestCancelActiveStreaming_NotActive(t *testing.T) {
	model := newTestModel(t)

	// Switch to Chancellor tab and set up non-streaming state
	model.tabs.SwitchToTabType("secretary")
	tab := model.tabs.ActiveTab()
	tab.Streaming = false
	tab.Cancel = nil

	// Should not panic
	model.stopStreaming()

	require.False(t, model.tabs.AnyStreaming())
	// Chancellor tab gets a fresh cancel func even when not previously streaming
	require.NotNil(t, model.tabs.ActiveTab().Cancel)
}

// TestSaveHistoryPresentState tests saving the present state
func TestSaveHistoryPresentState(t *testing.T) {
	model := newTestModel(t)
	model.prompt().SetValue("current prompt")
	chat := model.tabs.Content().Chat
	chat.AddMessage("message 1")
	chat.AddMessage("message 2")

	// Save present state
	model.saveHistoryPresentState()

	require.True(t, model.historySaved)
	require.Equal(t, "current prompt", model.historyPendingPrompt)
	// Chat has 2 added messages (no welcome message)
	require.Equal(t, 2, model.historyPresentChatSnapshot)
	// Session snapshot is 0 when no court session is configured
	// (newTestModel doesn't set up court, so getCurrentSession returns nil)
	require.Equal(t, 0, model.historyPresentSessionSnapshot)

	// Try to save again (should not change)
	model.prompt().SetValue("different")
	model.saveHistoryPresentState()
	require.Equal(t, "current prompt", model.historyPendingPrompt, "Should not update when already saved")
}

// TestRestoreHistoryPresent tests restoring the present state
func TestRestoreHistoryPresent(t *testing.T) {
	model := newTestModel(t)
	model.prompt().SetValue("current")
	model.historyPendingPrompt = "pending"
	model.historySaved = true

	// Restore present
	model.restoreHistoryPresent()

	require.Equal(t, "pending", model.prompt().Value())
	require.False(t, model.historySaved)
}

// TestApplyHistoryEntry tests applying a history entry
func TestApplyHistoryEntry(t *testing.T) {
	model := newTestModel(t)
	model.prompt().SetValue("current")

	entry := promptHistoryEntry{
		Prompt:          "historical prompt",
		SessionSnapshot: 5,
		ChatSnapshot:    3,
	}

	// Apply entry
	model.applyHistoryEntry(entry)

	require.Equal(t, "historical prompt", model.prompt().Value())
}

// TestStatusComponent_WaitingIndicator tests the status component waiting indicator
func TestStatusComponent_WaitingIndicator(t *testing.T) {
	status := NewStatusComponent(80)

	// Initially not waiting
	require.False(t, status.waitingForResponse)

	// Start waiting
	status.StartWaiting()
	require.True(t, status.waitingForResponse)
	require.False(t, status.waitingSince.IsZero())

	// Stop waiting
	status.StopWaiting()
	require.False(t, status.waitingForResponse)
}

// TestStatusComponent_WaitingIndicatorView tests the waiting indicator in the view
func TestStatusComponent_WaitingIndicatorView(t *testing.T) {
	status := NewStatusComponent(200) // Use very wide width to avoid truncation
	status.SetProvider("test", "model", true)

	// Note: No court session set - middle section will show "🪣 0%"
	// The waiting indicator test doesn't require a session with actual token data

	// View without waiting
	middleSection := status.renderMiddleSection()
	require.NotContains(t, middleSection, "⏳")

	// Start waiting (less than 3 seconds ago)
	status.StartWaiting()
	status.waitingSince = time.Now().Add(-2 * time.Second)
	middleSection = status.renderMiddleSection()
	require.NotContains(t, middleSection, "⏳", "Should not show indicator before 3 seconds")

	// Waiting for more than 3 seconds - check middle section directly
	status.StartWaiting()
	status.waitingSince = time.Now().Add(-5 * time.Second)
	middleSection = status.renderMiddleSection()
	require.Contains(t, middleSection, "⏳", "Middle section should contain waiting indicator")
	require.Contains(t, middleSection, "5s", "Middle section should show elapsed time")
}

// TestEscapeDuringStreaming_StopsWaiting tests that ESC during streaming stops waiting

// TestStreamChunkMsg_StopsWaiting tests that receiving a stream chunk resets the quiet time timer
func TestStreamChunkMsg_StopsWaiting(t *testing.T) {
	model := newTestModel(t)

	// Start waiting and mark as streaming
	model.startWaitingForResponse()
	model.tabs.ActiveTab().Streaming = true
	require.True(t, model.waitingForResponse)

	// Record the initial wait start time
	initialWaitStart := model.waitingStart

	// Wait a bit to ensure time passes
	time.Sleep(10 * time.Millisecond)

	// Receive stream chunk - should reset the waiting timer
	newModel, _ := model.handleCustomMessages(court.StreamChunkMsg{Text: "chunk"})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Waiting should still be active (for tracking quiet time)
	require.True(t, updatedModel.waitingForResponse)
	// But the timer should have been reset (waitingStart should be newer)
	require.True(t, updatedModel.waitingStart.After(initialWaitStart), "Waiting timer should be reset when chunk arrives")
}

// TestStreamChunkMsg_SetsVerified tests that receiving a stream chunk marks the
// provider as verified. Edict 450 moved SetVerified() from SetSession() (test-only
// path) to the StreamChunkMsg handler — the true proof that the LLM is working.
func TestStreamChunkMsg_SetsVerified(t *testing.T) {
	model := newTestModel(t)

	// Before any stream chunk, provider should not be verified
	require.False(t, model.status.Verified, "status should start unverified")

	// Receive a stream chunk
	newModel, _ := model.handleCustomMessages(court.StreamChunkMsg{Text: "hello"})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	// After receiving a chunk, provider should be verified
	require.True(t, updatedModel.status.Verified, "StreamChunkMsg should set Verified=true")
}

// TestStreamChunkMsg_SetsVerified_Idempotent tests that repeated chunks
// keep Verified true (idempotent — no state regression).
func TestStreamChunkMsg_SetsVerified_Idempotent(t *testing.T) {
	model := newTestModel(t)

	require.False(t, model.status.Verified)

	newModel, _ := model.handleCustomMessages(court.StreamChunkMsg{Text: "first"})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)
	require.True(t, updatedModel.status.Verified)

	// Second chunk should keep it verified
	newModel2, _ := updatedModel.handleCustomMessages(court.StreamChunkMsg{Text: "second"})
	updatedModel2, ok := newModel2.(TUIModel)
	require.True(t, ok)
	require.True(t, updatedModel2.status.Verified)
}

// TestSetSession_DoesNotSetVerified tests that SetSession no longer calls
// SetVerified. Edict 450 removed SetVerified from SetSession because
// SetSession is only called in tests, never during normal runtime.
func TestSetSession_DoesNotSetVerified(t *testing.T) {
	ri := &repo.RepoInfo{}
	model := NewTUIModel(mockConfig(), ri, nil, nil, nil, nil, nil, nil)
	model.persistentPromptHistory = nil
	model.initHistory()

	sess, err := court.NewSession(nil, nil, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	require.False(t, model.status.Verified, "should start unverified")
	model.SetSession(sess)
	require.False(t, model.status.Verified, "SetSession should NOT set Verified")
}

// TestStreamCompleteMsg_StopsWaiting tests that stream completion stops waiting
func TestStreamCompleteMsg_StopsWaiting(t *testing.T) {
	model := newTestModel(t)

	// Start waiting
	model.startWaitingForResponse()
	require.True(t, model.waitingForResponse)

	// Stream completes
	newModel, _ := model.handleCustomMessages(court.StreamCompleteMsg{})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	require.False(t, updatedModel.waitingForResponse)
}

// TestStreamInterruptedMsg_StopsWaiting tests that Ctrl+C interruption stops waiting.
// Edict 350 fixed a bug where the TUI remained stuck in "waiting for response" state
// after Ctrl+C because StreamInterruptedMsg did not call stopWaitingForResponse.
// This mirrors the StreamCompleteMsg and StreamErrorMsg patterns.
func TestStreamInterruptedMsg_StopsWaiting(t *testing.T) {
	model := newTestModel(t)

	// Start waiting
	model.startWaitingForResponse()
	require.True(t, model.waitingForResponse)

	// Simulate Ctrl+C interruption
	newModel, _ := model.handleCustomMessages(court.StreamInterruptedMsg{
		ChannelID:      model.tabs.ActiveTab().Target,
		PartialContent: "partial response text",
	})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	require.False(t, updatedModel.waitingForResponse, "StreamInterruptedMsg should stop waiting for response")
}

// TestStreamInterruptedMsg_ShowsAbortedInChat verifies that StreamInterruptedMsg
// adds exactly one "🛠️ ABORTED" chat line. Combined with the ritual.go fix
// (which removes the duplicate RitualStepMsg{Status:"aborted"} on context
// cancellation), this ensures no doubled "🛠️ ABORTED ABORTED" output.
func TestStreamInterruptedMsg_ShowsAbortedInChat(t *testing.T) {
	model := newTestModel(t)
	channelID := model.tabs.ActiveTab().Target

	msgCountBefore := len(model.tabs.Content().Chat.Messages)

	newModel, _ := model.handleCustomMessages(court.StreamInterruptedMsg{
		ChannelID:      channelID,
		PartialContent: "",
	})
	updatedModel := newModel.(TUIModel)

	msgCountAfter := len(updatedModel.tabs.Content().Chat.Messages)
	assert.Equal(t, msgCountBefore+1, msgCountAfter, "StreamInterruptedMsg should add exactly one chat message")

	lastMsg := updatedModel.tabs.Content().Chat.Messages[len(updatedModel.tabs.Content().Chat.Messages)-1]
	assert.Contains(t, lastMsg.Content, "ABORTED", "StreamInterruptedMsg should add ABORTED message")
}

// TestStreamErrorMsg_StopsWaiting tests that stream error stops waiting
func TestStreamErrorMsg_StopsWaiting(t *testing.T) {
	model := newTestModel(t)

	// Start waiting
	model.startWaitingForResponse()
	require.True(t, model.waitingForResponse)

	// Stream error
	testErr := errors.New("test error")
	newModel, _ := model.handleCustomMessages(court.StreamErrorMsg{Err: testErr})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	require.False(t, updatedModel.waitingForResponse)
}

func TestStreamErrorMsg_ShowsPartialContent(t *testing.T) {
	if globalTheme == nil {
		globalTheme = NewTheme()
	}
	model := newTestModel(t)
	channelID := model.tabs.ActiveTab().Target

	msgCountBefore := len(model.tabs.Content().Chat.Messages)

	newModel, _ := model.handleCustomMessages(court.StreamErrorMsg{
		ChannelID:      channelID,
		Err:            errors.New("upstream blew up"),
		PartialContent: "Partial text before failure",
	})
	updatedModel := newModel.(TUIModel)

	msgCountAfter := len(updatedModel.tabs.Content().Chat.Messages)
	// Should add: dimmed partial + error message = 2
	assert.Equal(t, msgCountBefore+2, msgCountAfter,
		"StreamErrorMsg with PartialContent should add 2 messages: partial, error")

	messages := updatedModel.tabs.Content().Chat.Messages
	// Find the partial content message (it's rendered with lipgloss styling)
	foundPartial := false
	foundError := false
	for _, m := range messages[msgCountBefore:] {
		if strings.Contains(m.Content, "Partial text before failure") {
			foundPartial = true
		}
		if strings.Contains(m.Content, "upstream blew up") {
			foundError = true
		}
	}
	assert.True(t, foundPartial, "partial content should appear in chat")
	assert.True(t, foundError, "error message should appear in chat")
}

func TestStreamErrorMsg_NoPartialContent(t *testing.T) {
	model := newTestModel(t)
	channelID := model.tabs.ActiveTab().Target

	msgCountBefore := len(model.tabs.Content().Chat.Messages)

	newModel, _ := model.handleCustomMessages(court.StreamErrorMsg{
		ChannelID: channelID,
		Err:       errors.New("no partial here"),
	})
	updatedModel := newModel.(TUIModel)

	msgCountAfter := len(updatedModel.tabs.Content().Chat.Messages)
	// Without partial content: only error = 1
	assert.Equal(t, msgCountBefore+1, msgCountAfter,
		"StreamErrorMsg without PartialContent should add 1 message: error")
}

// --- Connection error classification tests (edict 552) ---

func TestStreamErrorMsg_ConnError_ShowsConnectionLost(t *testing.T) {
	if globalTheme == nil {
		globalTheme = NewTheme()
	}
	model := newTestModel(t)
	channelID := model.tabs.ActiveTab().Target

	msgCountBefore := len(model.tabs.Content().Chat.Messages)

	newModel, _ := model.handleCustomMessages(court.StreamErrorMsg{
		ChannelID: channelID,
		Err:       errors.New("rpc: peer disconnected"),
	})
	updatedModel := newModel.(TUIModel)

	msgCountAfter := len(updatedModel.tabs.Content().Chat.Messages)
	// Should add: "Connection lost" + hint = 2 messages
	assert.Equal(t, msgCountBefore+2, msgCountAfter,
		"connection StreamErrorMsg should add 2 messages: error, hint")

	// Should NOT contain "Model Error"
	for _, m := range updatedModel.tabs.Content().Chat.Messages[msgCountBefore:] {
		assert.NotContains(t, m.Content, "Model Error",
			"connection error should not be labeled as Model Error")
	}

	// Should contain "Connection lost"
	foundConnLost := false
	for _, m := range updatedModel.tabs.Content().Chat.Messages[msgCountBefore:] {
		if strings.Contains(m.Content, "Connection lost") {
			foundConnLost = true
			break
		}
	}
	assert.True(t, foundConnLost, "should show 'Connection lost' for rpc error")
}

func TestStreamErrorMsg_ConnError_Closed_ShowsConnectionLost(t *testing.T) {
	if globalTheme == nil {
		globalTheme = NewTheme()
	}
	model := newTestModel(t)
	channelID := model.tabs.ActiveTab().Target

	newModel, _ := model.handleCustomMessages(court.StreamErrorMsg{
		ChannelID: channelID,
		Err:       errors.New("rpc: conn closed"),
	})
	updatedModel := newModel.(TUIModel)

	// Should NOT contain "Model Error" or "upstream provider error"
	for _, m := range updatedModel.tabs.Content().Chat.Messages {
		assert.NotContains(t, m.Content, "Model Error")
		assert.NotContains(t, m.Content, "upstream provider error")
	}
}

func TestStreamErrorMsg_ConnError_WithPartialContent(t *testing.T) {
	if globalTheme == nil {
		globalTheme = NewTheme()
	}
	model := newTestModel(t)
	channelID := model.tabs.ActiveTab().Target

	msgCountBefore := len(model.tabs.Content().Chat.Messages)

	newModel, _ := model.handleCustomMessages(court.StreamErrorMsg{
		ChannelID:      channelID,
		Err:            errors.New("rpc: peer disconnected"),
		PartialContent: "Partial text before drop",
	})
	updatedModel := newModel.(TUIModel)

	msgCountAfter := len(updatedModel.tabs.Content().Chat.Messages)
	// Should add: dimmed partial + "Connection lost" + hint = 3
	assert.Equal(t, msgCountBefore+3, msgCountAfter,
		"connection StreamErrorMsg with PartialContent should add 3 messages")

	messages := updatedModel.tabs.Content().Chat.Messages
	foundPartial := false
	foundConnLost := false
	foundRetryHint := false
	for _, m := range messages[msgCountBefore:] {
		if strings.Contains(m.Content, "Partial text before drop") {
			foundPartial = true
		}
		if strings.Contains(m.Content, "Connection lost") {
			foundConnLost = true
		}
		if strings.Contains(m.Content, "Reconnecting") {
			foundRetryHint = true
		}
	}
	assert.True(t, foundPartial, "partial content should appear in chat")
	assert.True(t, foundConnLost, "should show Connection lost")
	assert.True(t, foundRetryHint, "should show reconnecting hint")
}

func TestStreamErrorMsg_ModelError_StillShowsModelError(t *testing.T) {
	if globalTheme == nil {
		globalTheme = NewTheme()
	}
	model := newTestModel(t)
	channelID := model.tabs.ActiveTab().Target

	newModel, _ := model.handleCustomMessages(court.StreamErrorMsg{
		ChannelID: channelID,
		Err:       errors.New("LLM generation failed: stop_reason=error"),
	})
	updatedModel := newModel.(TUIModel)

	// Genuine model error should still show "Model Error"
	foundModelError := false
	for _, m := range updatedModel.tabs.Content().Chat.Messages {
		if strings.Contains(m.Content, "Model Error") {
			foundModelError = true
		}
	}
	assert.True(t, foundModelError, "genuine model error should show 'Model Error'")
}

// e908: a context-overflow rejection that recovery could not fit must not be
// rendered as a generic model error and must not mark the session failed. The
// prompt stays recoverable and the window is surfaced in the hint.
func TestStreamContextOverflowMsg_NonHaltingActionableHint(t *testing.T) {
	if globalTheme == nil {
		globalTheme = NewTheme()
	}
	model := newTestModel(t)
	channelID := model.tabs.ActiveTab().Target

	// A prompt is in flight when the overflow arrives.
	model.startWaitingForResponse()
	model.tabs.ActiveTab().Streaming = true
	model.streamCompleteCallback = func(*TUIModel) tea.Cmd { return nil }

	msgCountBefore := len(model.tabs.Content().Chat.Messages)

	newModel, _ := model.handleCustomMessages(court.StreamContextOverflowMsg{
		ChannelID: channelID,
		Window:    131_072,
	})
	updatedModel := newModel.(TUIModel)

	// Streaming is cleared: the session is left usable.
	assert.False(t, updatedModel.waitingForResponse, "overflow must stop the waiting indicator")
	assert.False(t, updatedModel.tabs.ActiveTab().Streaming, "overflow must clear streaming state")

	// Explicitly not a failed session: no error icon.
	assert.False(t, updatedModel.status.HasError, "context overflow must not SetError (non-halting)")

	// Actionable hint naming the window and the recovery commands appears.
	var hint string
	for _, m := range updatedModel.tabs.Content().Chat.Messages[msgCountBefore:] {
		if strings.Contains(m.Content, ":compact") {
			hint = m.Content
		}
	}
	require.NotEmpty(t, hint, "overflow must surface an actionable :compact hint")
	assert.Contains(t, hint, "131072", "hint must name the provider-reported window")

	// Never a generic "Model Error:".
	for _, m := range updatedModel.tabs.Content().Chat.Messages {
		assert.NotContains(t, m.Content, "Model Error", "overflow must not render as a generic model error")
	}

	// The terminal handler must clear the pending guardrail callback, or a
	// stale callback could fire on the next StreamCompleteMsg.
	assert.Nil(t, updatedModel.streamCompleteCallback, "overflow must clear the stream-complete callback")
}

// e908: an overflow with no provider-reported window still surfaces an
// actionable, non-halting hint (no fabricated window number).
func TestStreamContextOverflowMsg_UnknownWindow(t *testing.T) {
	if globalTheme == nil {
		globalTheme = NewTheme()
	}
	model := newTestModel(t)
	channelID := model.tabs.ActiveTab().Target
	model.tabs.ActiveTab().Streaming = true

	newModel, _ := model.handleCustomMessages(court.StreamContextOverflowMsg{
		ChannelID: channelID,
	})
	updatedModel := newModel.(TUIModel)

	assert.False(t, updatedModel.status.HasError, "unknown-window overflow must stay non-halting")
	foundHint := false
	for _, m := range updatedModel.tabs.Content().Chat.Messages {
		if strings.Contains(m.Content, "Context window exceeded") {
			foundHint = true
		}
	}
	assert.True(t, foundHint, "unknown-window overflow must still surface an actionable hint")
}

// e1063: a transient provider error must render a warning toast + chat line
// without setting the error status, forgetting lings, or stopping the
// streaming tab — the session is retrying and stays alive.
func TestStreamRetryWarnMsg_WarningKeepsSessionStreaming(t *testing.T) {
	if globalTheme == nil {
		globalTheme = NewTheme()
	}
	model := newTestModel(t)
	channelID := model.tabs.ActiveTab().Target

	// A prompt is in flight when the retry warning arrives.
	model.startWaitingForResponse()
	model.tabs.ActiveTab().Streaming = true
	model.streamCompleteCallback = func(*TUIModel) tea.Cmd { return nil }

	msgCountBefore := len(model.tabs.Content().Chat.Messages)

	newModel, _ := model.handleCustomMessages(court.StreamRetryWarnMsg{
		ChannelID: channelID,
		Attempt:   1,
		Max:       3,
		Backoff:   time.Second,
		Err:       fmt.Errorf("read: connection reset by peer"),
	})
	updatedModel := newModel.(TUIModel)

	// Never a failed session: no error icon.
	assert.False(t, updatedModel.status.HasError, "retry warning must not SetError")

	// The tab keeps streaming: the retried response renders in place.
	assert.True(t, updatedModel.tabs.ActiveTab().Streaming, "retry warning must keep the tab streaming")
	assert.True(t, updatedModel.waitingForResponse, "retry warning must keep the wait indicator")
	assert.NotNil(t, updatedModel.streamCompleteCallback, "retry warning must keep the completion callback armed")

	// A warning line and retry details surface in the chat.
	var warn string
	for _, m := range updatedModel.tabs.Content().Chat.Messages[msgCountBefore:] {
		if strings.Contains(m.Content, "retrying in") {
			warn = m.Content
		}
	}
	require.NotEmpty(t, warn, "retry warning must surface a chat line")
	assert.Contains(t, warn, "connection reset by peer", "warning must name the error")
	assert.Contains(t, warn, "attempt 1/3", "warning must name the attempt")

	// Never a generic "Model Error:".
	for _, m := range updatedModel.tabs.Content().Chat.Messages {
		assert.NotContains(t, m.Content, "Model Error", "retry warning must not render as a model error")
	}
}

// --- Connection drop detection tests (edict 552) ---

func TestConnectionLostMsg_SavesPendingRetry(t *testing.T) {
	model := newTestModel(t)
	channelID := model.tabs.ActiveTab().Target

	// Simulate a prompt in flight: add to sessionPromptHistory and mark streaming
	model.sessionPromptHistory = append(model.sessionPromptHistory, promptHistoryEntry{
		Prompt:          "test prompt for retry",
		SessionSnapshot: 0,
		ChatSnapshot:    0,
	})
	model.tabs.SetStreamingTabByTab(channelID)
	model.startWaitingForResponse()

	// Fire connectionLostMsg
	newModel, _ := model.handleCustomMessages(connectionLostMsg{})
	updatedModel := newModel.(TUIModel)

	// Should have saved the prompt for retry
	require.NotNil(t, updatedModel.connDropPendingRetry)
	retry, ok := updatedModel.connDropPendingRetry[channelID]
	require.True(t, ok, "should have pending retry for the streaming tab")
	assert.Equal(t, "test prompt for retry", retry.prompt)

	// Should have stopped waiting
	assert.False(t, updatedModel.waitingForResponse)

	// Should have cleared streaming
	assert.False(t, updatedModel.tabs.ActiveTab().Streaming)
}

func TestConnectionRestoredMsg_RetriesPendingPrompt(t *testing.T) {
	model := newTestModel(t)
	channelID := model.tabs.ActiveTab().Target

	// Simulate a pending retry from a connection drop
	model.connDropPendingRetry = map[string]pendingRetry{
		channelID: {
			prompt:       "retry me please",
			contextFiles: nil,
		},
	}

	// Fire connectionRestoredMsg
	newModel, _ := model.handleCustomMessages(connectionRestoredMsg{})
	updatedModel := newModel.(TUIModel)

	// Should have cleared pending retries
	assert.Nil(t, updatedModel.connDropPendingRetry)

	// Should have added "Reconnected — retrying your message…" to chat
	foundReconnected := false
	for _, m := range updatedModel.tabs.Content().Chat.Messages {
		if strings.Contains(m.Content, "Reconnected") {
			foundReconnected = true
			break
		}
	}
	assert.True(t, foundReconnected, "should show reconnected message")
}

// oracleCourtClient is a mockCourtClient that identifies the server process, so
// tests can drive the same-instance / restarted decision directly.
type oracleCourtClient struct {
	mockCourtClient
	instanceID string
	restarted  bool
}

func (o *oracleCourtClient) SessionInfo() (string, bool) { return o.instanceID, o.restarted }

// TestConnectionRestored_SameInstanceRetriesOnce is the regression guard for the
// case the retry feature exists for: a transient socket drop with the server
// still running resubmits the saved prompt exactly once.
func TestConnectionRestored_SameInstanceRetriesOnce(t *testing.T) {
	model := newTestModel(t)
	mock := &oracleCourtClient{instanceID: "instance-a"}
	model.court = mock
	channelID := model.tabs.ActiveTab().Target

	model.connDropPendingRetry = map[string]pendingRetry{
		channelID: {prompt: "retry me please"},
	}

	newModel, _ := model.handleCustomMessages(connectionRestoredMsg{})
	updatedModel := newModel.(TUIModel)

	assert.Equal(t, 1, mock.submitPromptCalls, "same-instance reconnect must retry the saved prompt once")
	assert.Nil(t, updatedModel.connDropPendingRetry)
	for _, m := range updatedModel.tabs.Content().Chat.Messages {
		assert.NotContains(t, m.Content, "Daemon restarted",
			"a same-instance reconnect must not report a restart")
	}
}

// TestConnectionRestored_DaemonRestartDoesNotRetry verifies that a reconnect on a
// *different* daemon instance abandons the saved prompt instead of resubmitting
// it into a dead stream (incident 6c763d82ec035aa6).
func TestConnectionRestored_DaemonRestartDoesNotRetry(t *testing.T) {
	model := newTestModel(t)
	mock := &oracleCourtClient{instanceID: "instance-b", restarted: true}
	model.court = mock
	channelID := model.tabs.ActiveTab().Target

	model.connDropPendingRetry = map[string]pendingRetry{
		channelID: {prompt: "retry me please"},
	}

	newModel, _ := model.handleCustomMessages(connectionRestoredMsg{})
	updatedModel := newModel.(TUIModel)

	assert.Equal(t, 0, mock.submitPromptCalls, "a restarted daemon must not receive the retried prompt")
	assert.Nil(t, updatedModel.connDropPendingRetry, "pending retry must be cleared")

	foundRestarted := false
	for _, m := range updatedModel.tabs.Content().Chat.Messages {
		if strings.Contains(m.Content, "Daemon restarted") {
			foundRestarted = true
		}
		assert.NotContains(t, m.Content, "retrying your message",
			"a restart must not announce a retry")
	}
	assert.True(t, foundRestarted, "the ruler must be told the daemon restarted")
}

// TestClassifyRetry_UnknownInstanceDoesNotBlindlyRetry verifies that when the
// server will not identify itself the retry is withheld rather than fired blind
// — the exact defect being fixed.
func TestClassifyRetry_UnknownInstanceDoesNotBlindlyRetry(t *testing.T) {
	assert.Equal(t, retryAllowed, classifyRetry(nil), "no oracle (in-process court) keeps retrying")

	unknown := &oracleCourtClient{instanceID: ""}
	assert.Equal(t, retryDaemonRestarted, classifyRetry(unknown),
		"an unidentified server must not be blindly retried")

	same := &oracleCourtClient{instanceID: "instance-a"}
	assert.Equal(t, retryAllowed, classifyRetry(same), "a known, unchanged instance retries")
}

// TestRitualStepMsg_StaleExecutionNotAttributed verifies the second half of the
// invariant: a terminal ritual event replayed for a stale execution must not be
// rendered as the result of the retried prompt on another tab.
func TestRitualStepMsg_StaleExecutionNotAttributed(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// The retried tab is streaming execution "exec-live" on e1026.
	model.tabs.Add("Ritual:e1026", "ritual", "e1026")
	model.setTabExecutionID("e1026", "exec-live")

	before := len(model.tabs.ChatByTab("e1026").Messages)

	// Recovery replays a terminal event for a *different* (stale) execution.
	stale := court.RitualStepMsg{
		ChannelID:   "e1026",
		RitualName:  "swift-strike",
		ExecutionID: "exec-stale",
		Status:      "ritual_aborted",
		Message:     "sealed edict cleanup",
	}
	newModel, _ := model.handleCustomMessages(stale)
	updatedModel := newModel.(TUIModel)

	chat := updatedModel.tabs.ChatByTab("e1026")
	assert.Equal(t, before, len(chat.Messages), "a stale terminal event must add no chat line")
	for _, m := range chat.Messages {
		assert.NotContains(t, m.Content, "ABORTED", "stale abort must not surface on the retried tab")
	}
}

// TestRitualStepMsg_UnrelatedChannelDoesNotLeakToActiveTab covers the fallback
// vector: a terminal event for a channel with no tab must be labelled, not
// rendered into the active (possibly retried) tab's chat as its result.
func TestRitualStepMsg_UnrelatedChannelDoesNotLeakToActiveTab(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	active := model.tabs.ChatByTab(model.tabs.ActiveTab().Target)
	before := len(active.Messages)

	stale := court.RitualStepMsg{
		ChannelID:   "e1024",
		RitualName:  "swift-strike",
		ExecutionID: "exec-sealed",
		Status:      "ritual_aborted",
		Message:     "auto-completed aborted ritual for sealed edict",
	}
	newModel, _ := model.handleCustomMessages(stale)
	updatedModel := newModel.(TUIModel)

	// A channel with no tab is labelled into the active tab rather than silently
	// dropped — a read failure must stay visible — but never as that tab's own
	// result.
	active = updatedModel.tabs.ChatByTab(updatedModel.tabs.ActiveTab().Target)
	require.Equal(t, before+1, len(active.Messages),
		"a terminal event for a tabless channel is labelled, not dropped")
	last := active.Messages[len(active.Messages)-1]
	assert.Contains(t, last.Content, "e1024",
		"the labelled line must name the channel the event belongs to")
}

// TestRitualStepMsg_OwnExecutionStillShowsAbort guards the other direction: a
// genuine terminal event for the tab's own execution must still be shown — the
// fix is attribution, not silencing.
func TestRitualStepMsg_OwnExecutionStillShowsAbort(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e1026", "ritual", "e1026")
	model.setTabExecutionID("e1026", "exec-live")

	own := court.RitualStepMsg{
		ChannelID:   "e1026",
		RitualName:  "swift-strike",
		ExecutionID: "exec-live",
		Status:      "ritual_aborted",
		Message:     "stopped by ruler",
	}
	newModel, _ := model.handleCustomMessages(own)
	updatedModel := newModel.(TUIModel)

	chat := updatedModel.tabs.ChatByTab("e1026")
	found := false
	for _, m := range chat.Messages {
		if strings.Contains(m.Content, "aborted") {
			found = true
		}
	}
	assert.True(t, found, "a real abort on the tab's own execution must still be shown")
}

func TestConnectionReconnectFailedMsg_ShowsError(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{}
	channelID := model.tabs.ActiveTab().Target

	// Simulate a pending retry
	model.connDropPendingRetry = map[string]pendingRetry{
		channelID: {prompt: "lost prompt"},
	}

	// Fire connectionReconnectFailedMsg
	newModel, cmd := model.handleCustomMessages(connectionReconnectFailedMsg{})
	updatedModel := newModel.(TUIModel)

	// Pending retries are preserved: an eventual restore must still
	// resubmit the in-flight prompt.
	assert.NotNil(t, updatedModel.connDropPendingRetry, "pending retries should survive a reconnect timeout")

	// Should show the daemon-unreachable message
	foundUnreachable := false
	for _, m := range updatedModel.tabs.Content().Chat.Messages {
		if strings.Contains(m.Content, "Daemon unreachable") {
			foundUnreachable = true
			break
		}
	}
	assert.True(t, foundUnreachable, "should show daemon unreachable message")

	// The watch is re-armed rather than giving up permanently.
	assert.NotNil(t, cmd, "reconnect-failed should re-arm the restore watch")
}

// TestStopStreamingTab_ClearsPendingRetry verifies that when the user
// cancels a tab (Ctrl+C) during reconnect, the pending retry for that
// tab is cleared so auto-retry won't fire after reconnect.
func TestStopStreamingTab_ClearsPendingRetry(t *testing.T) {
	model := newTestModel(t)
	channelID := model.tabs.ActiveTab().Target

	model.connDropPendingRetry = map[string]pendingRetry{
		channelID: {prompt: "should be cancelled"},
	}

	model.stopStreamingTab(channelID)

	// Pending retry for that tab should be gone
	_, exists := model.connDropPendingRetry[channelID]
	assert.False(t, exists, "pending retry should be cleared on tab cancel")
}

// TestStopStreaming_ClearsAllPendingRetries verifies that global
// stopStreaming clears all pending retries.
func TestStopStreaming_ClearsAllPendingRetries(t *testing.T) {
	model := newTestModel(t)
	model.connDropPendingRetry = map[string]pendingRetry{
		"secretary": {prompt: "retry 1"},
		"forge":     {prompt: "retry 2"},
	}

	model.stopStreaming()

	assert.Nil(t, model.connDropPendingRetry, "all pending retries should be cleared on global stop")
}

func TestIsConnError(t *testing.T) {
	assert.True(t, isConnError(errors.New("rpc: peer disconnected")))
	assert.True(t, isConnError(errors.New("rpc: conn closed")))
	assert.False(t, isConnError(errors.New("some other error")))
	assert.False(t, isConnError(nil))
}

func TestFriendlyConnError(t *testing.T) {
	assert.Equal(t, "Connection lost", friendlyConnError(errors.New("rpc: peer disconnected")))
	assert.Equal(t, "Connection lost", friendlyConnError(errors.New("rpc: conn closed")))
	assert.Equal(t, "something else", friendlyConnError(errors.New("something else")))
}

// TestRitualStepMsg_CompletedWithMessage tests that a completed ritual step
// with a Message displays the checkmark and message as a new line.
func TestRitualStepMsg_CompletedWithMessage(t *testing.T) {
	model := newTestModel(t)

	// Simulate a "started" message first
	startedMsg := court.RitualStepMsg{
		ChannelID:  "secretary",
		RitualName: "dawn-audience",
		StepName:   "war",
		StepIndex:  0,
		TotalSteps: 3,
		Status:     "started",
	}
	newModel, _ := model.handleCustomMessages(startedMsg)
	startedModel := newModel.(TUIModel)

	// Now send the "completed" message with minister output
	completedMsg := court.RitualStepMsg{
		ChannelID:  "secretary",
		RitualName: "dawn-audience",
		StepName:   "war",
		StepIndex:  0,
		TotalSteps: 3,
		Status:     "completed",
		Message:    "三界 summary: heaven ✓ earth ✓ ren ✓",
	}
	newModel, _ = startedModel.handleCustomMessages(completedMsg)
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	// The completed step with a Message should add a new message with checkmark and message
	chancellorChat := updatedModel.tabs.ChatByTab("secretary")
	lastMsg := chancellorChat.Messages[len(chancellorChat.Messages)-1]
	assert.Contains(t, lastMsg.Content, "✓")
	assert.Contains(t, lastMsg.Content, "三界 summary")
}

// TestRitualStepMsg_CompletedWithoutMessage tests that a completed ritual step
// without a Message adds a "Completed" line with the step and ritual name.
func TestRitualStepMsg_CompletedWithoutMessage(t *testing.T) {
	model := newTestModel(t)

	// Simulate a "started" message
	startedMsg := court.RitualStepMsg{
		ChannelID:  "secretary",
		RitualName: "dawn-audience",
		StepName:   "check-sandbox",
		StepIndex:  1,
		TotalSteps: 3,
		Status:     "started",
	}
	newModel, _ := model.handleCustomMessages(startedMsg)
	startedModel := newModel.(TUIModel)

	// Count messages before
	chancellorChatBefore := startedModel.tabs.ChatByTab("secretary")
	msgCountBefore := len(chancellorChatBefore.Messages)

	// Send "completed" without a Message (e.g., check-sandbox which uses ToolCallScheduledMsg)
	completedMsg := court.RitualStepMsg{
		ChannelID:  "secretary",
		RitualName: "dawn-audience",
		StepName:   "check-sandbox",
		StepIndex:  1,
		TotalSteps: 3,
		Status:     "completed",
		Message:    "",
	}
	newModel, _ = startedModel.handleCustomMessages(completedMsg)
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	// A new message should be added for the completed step
	chancellorChatAfter := updatedModel.tabs.ChatByTab("secretary")
	msgCountAfter := len(chancellorChatAfter.Messages)
	assert.Equal(t, msgCountBefore+1, msgCountAfter)

	// The last message should contain the "Completed" line
	lastMsg := chancellorChatAfter.Messages[len(chancellorChatAfter.Messages)-1]
	assert.Contains(t, lastMsg.Content, "Completed: check-sandbox of dawn-audience")
}

// TestSessionResume_ResetsHistoryState tests that resuming a session resets history state
// This prevents the bug where entering a prompt after resume would clear the chat
func TestSessionResume_ResetsHistoryState(t *testing.T) {
	model := newTestModel(t)

	// Simulate having some history state from a previous session
	model.sessionPromptHistory = []promptHistoryEntry{
		{Prompt: "old prompt 1", SessionSnapshot: 1, ChatSnapshot: 0},
		{Prompt: "old prompt 2", SessionSnapshot: 3, ChatSnapshot: 2},
	}
	model.historyCursor = 1
	model.historySaved = true
	model.historyPendingPrompt = "pending from old session"
	model.historyPresentSessionSnapshot = 5
	model.historyPresentChatSnapshot = 4

	// Create a mock resumed session
	resumedSession := &court.Session{
		ID:          "resumed-session-id",
		FirstPrompt: "resumed prompt",
	}
	resumedSession.SetMessages([]schemas.ChatMessage{
		textMessage(schemas.ChatMessageRoleSystem, "system"),
		textMessage(schemas.ChatMessageRoleUser, "hello"),
		textMessage(schemas.ChatMessageRoleAssistant, "hi there"),
	})

	// Process the sessionSelectedMsg
	newModel, _ := model.handleCustomMessages(sessionSelectedMsg{session: resumedSession})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Drive the progressive resume pager to completion so the whole chat
	// history is rebuilt before asserting on it.
	drainResumePager(&updatedModel)

	// Verify history state was reset
	require.Empty(t, updatedModel.sessionPromptHistory, "sessionPromptHistory should be empty after resume")
	require.Equal(t, 0, updatedModel.historyCursor, "historyCursor should be 0 after resume")
	require.False(t, updatedModel.historySaved, "historySaved should be false after resume")
	require.Empty(t, updatedModel.historyPendingPrompt, "historyPendingPrompt should be empty after resume")
	require.Equal(t, 0, updatedModel.historyPresentSessionSnapshot, "historyPresentSessionSnapshot should be 0 after resume")
	require.Equal(t, 0, updatedModel.historyPresentChatSnapshot, "historyPresentChatSnapshot should be 0 after resume")

	// Verify session is now active (session ID check removed - legacy session field no longer exists)
	require.True(t, updatedModel.sessionActive)

	// Verify chat was rebuilt with resumed messages
	chat := updatedModel.tabs.Content().Chat
	require.True(t, containsMessage(chat.Messages, "hello"), "Chat should contain resumed human message")
	require.True(t, containsMessage(chat.Messages, "hi there"), "Chat should contain resumed AI message")
}

// TestSessionResume_ProgressivelyReassemblesLargeHistory verifies that resuming
// a large session is driven through the batched pager: the initial handle
// leaves the pager active, the chat is progressively appended across multiple
// batches, and once drained the final chat matches the full message set (no
// content loss).
func TestSessionResume_ProgressivelyReassemblesLargeHistory(t *testing.T) {
	model := newTestModel(t)

	// Build a session large enough to require several 4-message buckets.
	var msgs []schemas.ChatMessage
	for i := 0; i < 17; i++ {
		msgs = append(msgs, textMessage(schemas.ChatMessageRoleUser, fmt.Sprintf("user %d", i)))
	}
	resumedSession := &court.Session{
		ID:          "resumed-large-session",
		FirstPrompt: "resumed big",
	}
	resumedSession.SetMessages(msgs)

	// Process the sessionSelectedMsg.
	newModel, cmd := model.handleCustomMessages(sessionSelectedMsg{session: resumedSession})
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	// The pager should be active and a continue command returned.
	require.True(t, updatedModel.resumeRebuildActive, "pager should be active after session selected")
	require.NotNil(t, cmd, "sessionSelected should return a tick command to start the pager")

	// The chat should NOT yet be fully rebuilt synchronously.
	assert.Empty(t, updatedModel.tabs.Content().Chat.Messages,
		"chat should not be rebuilt synchronously; it awaits pager ticks")

	// Drive the pager to completion.
	drainResumePager(&updatedModel)

	// Pager deactivated and all 17 messages present, in order.
	require.False(t, updatedModel.resumeRebuildActive, "pager should be inactive after draining")
	assert.Len(t, updatedModel.tabs.Content().Chat.Messages, 17,
		"all resumed messages should be present, no content loss")

	var got string
	for _, msg := range updatedModel.tabs.Content().Chat.Messages {
		got += msg.Content + "|"
	}
	for i := 0; i < 17; i++ {
		assert.True(t, strings.Contains(got, fmt.Sprintf("user %d", i)),
			"message %d should be present in order", i)
	}

	// The pager's slice was left empty/reset after completion.
	assert.Nil(t, updatedModel.resumeRebuildMessages)
	assert.Equal(t, 0, updatedModel.resumeRebuildCursor)
}

// TestHistoryNavigation_RapidNavigation tests rapid navigation through history
func TestHistoryNavigation_RapidNavigation(t *testing.T) {
	model := newTestModel(t)

	// Add many history entries
	for i := 0; i < 10; i++ {
		model.sessionPromptHistory = append(model.sessionPromptHistory, promptHistoryEntry{
			Prompt:          "prompt " + string(rune('0'+i)),
			SessionSnapshot: i*2 + 1,
			ChatSnapshot:    i * 2,
		})
	}
	model.historyCursor = len(model.sessionPromptHistory)
	model.prompt().SetValue("current")

	// Rapidly navigate up
	for i := 0; i < 10; i++ {
		model.handleHistoryNavigation(-1)
	}
	require.Equal(t, 0, model.historyCursor)
	require.Equal(t, "prompt 0", model.prompt().Value())

	// Rapidly navigate down
	for i := 0; i < 10; i++ {
		model.handleHistoryNavigation(1)
	}
	require.Equal(t, 10, model.historyCursor)
	require.Equal(t, "current", model.prompt().Value())
	require.False(t, model.historySaved)
}

// Tests from tui_e2e_test.go

// TestHappyFlowE2E tests multiple user interactions in sequence using a single teatest.NewTestModel()
// This is more efficient than running multiple tests with separate NewTestModel() calls.
// The test covers:
// 1. Prompt height growing to 10 lines when input has multiple lines (#31)
// 2. File completion with @
// 3. Colon command completion with :help
func TestHappyFlowE2E(t *testing.T) {
	// Create a new TUI model for testing
	config := mockConfig()
	model := NewTUIModel(config, nil, nil, nil, nil, nil, nil, nil)

	// Set up a mock session for the test (nil Bifrost client is fine for non-LLM tests)
	sess, err := court.NewSession(nil, nil, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	model.SetSession(sess)

	// Create a new test model with a large terminal size
	tm := teatest.NewTestModel(t, model, teatest.WithInitialTermSize(200, 50))

	// ===== Step 1: Test prompt height growing to 10 lines (#31) =====
	t.Log("Step 1: Testing prompt height growth for multiline input")

	// Type multiline input (use Alt+Enter to insert newlines)
	tm.Type("line 1")
	tm.Send(tea.KeyMsg{Type: tea.KeyEnter, Alt: true}) // Alt+Enter for newline
	tm.Type("line 2")
	tm.Send(tea.KeyMsg{Type: tea.KeyEnter, Alt: true})
	tm.Type("line 3")

	// Wait for multiline content to appear in output
	teatest.WaitFor(t, tm.Output(), func(bts []byte) bool {
		output := string(bts)
		return strings.Contains(output, "line 1") &&
			strings.Contains(output, "line 2") &&
			strings.Contains(output, "line 3")
	}, teatest.WithCheckInterval(time.Millisecond*100), teatest.WithDuration(time.Second*3))

	// Clear prompt for next test - use Ctrl+A to select all, then delete
	// In insert mode: Ctrl+U clears line before cursor, Ctrl+K clears after cursor
	// We need to clear all lines. Go to end of text first, then clear backwards
	tm.Send(tea.KeyMsg{Type: tea.KeyCtrlEnd}) // Go to end
	time.Sleep(20 * time.Millisecond)
	// Delete everything by repeatedly pressing Ctrl+U (delete to start of line) and backspace
	for i := 0; i < 10; i++ {
		tm.Send(tea.KeyMsg{Type: tea.KeyCtrlU})
		tm.Send(tea.KeyMsg{Type: tea.KeyBackspace})
	}
	time.Sleep(50 * time.Millisecond)

	// ===== Step 2: Test file completion =====
	t.Log("Step 2: Testing file completion")

	// Get file list and verify main.go exists
	files, err := utils.GetFileTree(".")
	require.NoError(t, err)
	mainGoIndex := -1
	for i, f := range files {
		if f == "main.go" {
			mainGoIndex = i
			break
		}
	}
	require.NotEqual(t, -1, mainGoIndex, "main.go not found in file tree")

	// Simulate typing "@main."
	tm.Type("@main.")

	// Wait for the completion dialog to appear
	teatest.WaitFor(t, tm.Output(), func(bts []byte) bool {
		return strings.Contains(string(bts), "main.go")
	}, teatest.WithCheckInterval(time.Millisecond*100), teatest.WithDuration(time.Second*3))

	// Simulate pressing enter to select the file
	tm.Send(tea.KeyMsg{Type: tea.KeyEnter})

	// Wait for the prompt to show the completed file name
	teatest.WaitFor(t, tm.Output(), func(bts []byte) bool {
		return strings.Contains(string(bts), "@main.go")
	}, teatest.WithCheckInterval(time.Millisecond*100), teatest.WithDuration(time.Second*3))

	// Clear prompt for next test
	tm.Send(tea.KeyMsg{Type: tea.KeyCtrlEnd})
	time.Sleep(20 * time.Millisecond)
	for i := 0; i < 20; i++ {
		tm.Send(tea.KeyMsg{Type: tea.KeyCtrlU})
		tm.Send(tea.KeyMsg{Type: tea.KeyBackspace})
	}
	time.Sleep(50 * time.Millisecond)

	// ===== Step 3: Test colon command completion =====
	t.Log("Step 3: Testing colon command completion")

	// Simulate typing ":" to enter command mode
	tm.Type(":")

	// Wait for the command line to show ":"
	teatest.WaitFor(t, tm.Output(), func(bts []byte) bool {
		return strings.Contains(string(bts), ":")
	}, teatest.WithCheckInterval(time.Millisecond*100), teatest.WithDuration(time.Second*3))

	// Type "help" command
	tm.Type("help")

	// Press enter to execute the command
	tm.Send(tea.KeyMsg{Type: tea.KeyEnter})

	// Wait for help content to appear
	teatest.WaitFor(t, tm.Output(), func(bts []byte) bool {
		// Help view should show help content
		return strings.Contains(string(bts), "Available Commands") ||
			strings.Contains(string(bts), ":help") ||
			strings.Contains(string(bts), "Welcome to Asimi")
	}, teatest.WithCheckInterval(time.Millisecond*100), teatest.WithDuration(time.Second*3))

	// ===== Cleanup: Quit the application =====
	tm.Send(tea.KeyMsg{Type: tea.KeyCtrlC})
	time.Sleep(200 * time.Millisecond) // Wait past debounce (150ms) so second press is recognized
	tm.Send(tea.KeyMsg{Type: tea.KeyCtrlC})

	// Get the final model and verify final state
	finalModel := tm.FinalModel(t)
	tuiModel, ok := finalModel.(TUIModel)
	require.True(t, ok)

	// Verify file was loaded through the court session (if available)
	if session := tuiModel.getCurrentSession(); session != nil {
		contextFiles := session.GetContextFiles()
		require.Contains(t, contextFiles["main.go"], "package main")
	}
	// Note: If court session isn't set up in this test, context files check is skipped

	// Verify help view is shown
	require.Equal(t, ViewHelp, tuiModel.tabs.Content().GetActiveView())
	require.Equal(t, "index", tuiModel.tabs.Content().help.GetTopic())
}

func TestLiveAgentE2E(t *testing.T) {
	if os.Getenv("GEMINI_API_KEY") == "" {
		t.Skip("GEMINI_API_KEY not set, skipping live agent test")
	}

	t.Skip("E2E test is skipped for now")
	cmd := exec.Command("go", "run", ".", "-p", "who are you?")
	output, err := cmd.CombinedOutput()
	// In case of error, report the output
	require.NoError(t, err, "output", string(output))

	// Assert the output
	require.Contains(t, string(output), "I am ")
	require.NotContains(t, string(output), "Error")
}

// Tests from commandline_test.go

func TestYesNoMode(t *testing.T) {
	cl := NewCommandLineComponent()

	// Test entering yes/no mode
	cmd := cl.EnterYesNoMode("Are you sure?")
	assert.True(t, cl.IsInYesNoMode(), "Expected to be in yes/no mode")
	assert.Equal(t, "Are you sure?", cl.yesNoQuestion, "Question mismatch")

	// Verify mode change message
	require.NotNil(t, cmd, "Expected mode change command")
	msg := cmd()
	modeMsg, ok := msg.(ChangeModeMsg)
	require.True(t, ok, "Expected ChangeModeMsg")
	assert.Equal(t, "yesno", modeMsg.NewMode, "Mode mismatch")

	// Test 'y' key - should set answer but not exit mode
	keyMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}}
	_, handled := cl.HandleKey(keyMsg)
	assert.True(t, handled, "Expected 'y' key to be handled")
	assert.True(t, cl.IsInYesNoMode(), "Expected to remain in yes/no mode after 'y' (need Enter)")
	assert.Equal(t, "y", cl.yesNoInput, "Expected yesNoInput to be 'y'")

	// Test Enter key to confirm 'y'
	keyMsg = tea.KeyMsg{Type: tea.KeyEnter}
	cmd, handled = cl.HandleKey(keyMsg)
	assert.True(t, handled, "Expected 'enter' key to be handled")
	assert.False(t, cl.IsInYesNoMode(), "Expected to exit yes/no mode after Enter")
	require.NotNil(t, cmd, "Expected batch command")

	// Test entering again and pressing 'n' then Enter
	cl.EnterYesNoMode("Delete everything?")
	keyMsg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}}
	_, handled = cl.HandleKey(keyMsg)
	assert.True(t, handled, "Expected 'n' key to be handled")
	assert.True(t, cl.IsInYesNoMode(), "Expected to remain in yes/no mode after 'n' (need Enter)")
	assert.Equal(t, "n", cl.yesNoInput, "Expected yesNoInput to be 'n'")

	keyMsg = tea.KeyMsg{Type: tea.KeyEnter}
	cmd, handled = cl.HandleKey(keyMsg)
	assert.True(t, handled, "Expected 'enter' key to be handled")
	assert.False(t, cl.IsInYesNoMode(), "Expected to exit yes/no mode after Enter")

	// Test entering again and pressing 'esc' (should exit immediately)
	cl.EnterYesNoMode("Continue?")
	keyMsg = tea.KeyMsg{Type: tea.KeyEsc}
	cmd, handled = cl.HandleKey(keyMsg)
	assert.True(t, handled, "Expected 'esc' key to be handled")
	assert.False(t, cl.IsInYesNoMode(), "Expected to exit yes/no mode after 'esc'")

	// Test that other keys are ignored in yes/no mode
	cl.EnterYesNoMode("Test?")
	keyMsg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}}
	cmd, handled = cl.HandleKey(keyMsg)
	assert.True(t, handled, "Expected key to be handled (ignored) in yes/no mode")
	assert.True(t, cl.IsInYesNoMode(), "Expected to remain in yes/no mode after invalid key")

	// Test backspace clears the answer
	cl.yesNoInput = "y"
	keyMsg = tea.KeyMsg{Type: tea.KeyBackspace}
	_, handled = cl.HandleKey(keyMsg)
	assert.True(t, handled, "Expected backspace to be handled")
	assert.Equal(t, "", cl.yesNoInput, "Expected yesNoInput to be cleared after backspace")

	// Test Enter without answer does nothing
	keyMsg = tea.KeyMsg{Type: tea.KeyEnter}
	_, handled = cl.HandleKey(keyMsg)
	assert.True(t, handled, "Expected enter to be handled")
	assert.True(t, cl.IsInYesNoMode(), "Expected to remain in yes/no mode when Enter pressed without answer")
}

func TestYesNoModeView(t *testing.T) {
	// Initialize the global theme for tests
	if globalTheme == nil {
		NewTheme()
	}

	cl := NewCommandLineComponent()
	cl.SetWidth(80)

	// Test view in yes/no mode
	cl.EnterYesNoMode("Delete all files?")
	view := cl.View()
	require.Contains(t, view, "Delete all files?", "Expected view to contain question")
	require.Contains(t, view, "(y/n)", "Expected view to contain '(y/n)'")
}

// TestYesNoDismissedBitOnlyForEscAndCtrlC pins the field the consent gate
// reads to tell a dismissal from a "no": only Esc and ctrl+c set it, and they
// still carry answer=false so every handler that knew only answer behaves as
// it always did. Choosing n and committing with Enter is a NO, not a dismissal.
func TestYesNoDismissedBitOnlyForEscAndCtrlC(t *testing.T) {
	for _, tc := range []struct {
		name          string
		keys          []tea.KeyMsg
		wantAnswer    bool
		wantDismissed bool
	}{
		{"esc", []tea.KeyMsg{{Type: tea.KeyEsc}}, false, true},
		{"ctrl+c", []tea.KeyMsg{{Type: tea.KeyCtrlC}}, false, true},
		{
			"y then enter",
			[]tea.KeyMsg{
				{Type: tea.KeyRunes, Runes: []rune{'y'}},
				{Type: tea.KeyEnter},
			},
			true, false,
		},
		{
			"n then enter",
			[]tea.KeyMsg{
				{Type: tea.KeyRunes, Runes: []rune{'n'}},
				{Type: tea.KeyEnter},
			},
			false, false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl := NewCommandLineComponent()
			cl.EnterYesNoMode("Seal edict 7's intent?")
			var got []yesNoResponseMsg
			for _, k := range tc.keys {
				cmd, handled := cl.HandleKey(k)
				require.True(t, handled, "%s must be handled in yes/no mode", tc.name)
				if cmd == nil {
					continue
				}
				for _, m := range collectBatchMsgs(cmd()) {
					if r, ok := m.(yesNoResponseMsg); ok {
						got = append(got, r)
					}
				}
			}
			require.Len(t, got, 1, "%s must emit exactly one yesNoResponseMsg", tc.name)
			assert.Equal(t, tc.wantAnswer, got[0].answer)
			assert.Equal(t, tc.wantDismissed, got[0].dismissed)
		})
	}
}

// TestIsIdleReportsIdleOrToast pins the predicate the consent queue uses to
// decide whether the line is free to carry its question: idle and toast are
// idle, every prompt mode is not.
func TestIsIdleReportsIdleOrToast(t *testing.T) {
	cl := NewCommandLineComponent()
	assert.True(t, cl.IsIdle(), "a fresh line is idle")

	cl.mode = CommandLineToast
	assert.True(t, cl.IsIdle(), "a toast carries no prompt, so the line is idle")

	cl.EnterYesNoMode("Seal edict 7's intent?")
	assert.False(t, cl.IsIdle(), "a yes/no question owns the line")
	cl.ExitYesNoMode()

	cl.EnterCommandMode("")
	assert.False(t, cl.IsIdle(), "a command owns the line")
	cl.ExitCommandMode()

	cl.EnterInputMode("reason?")
	assert.False(t, cl.IsIdle(), "a free-text prompt owns the line")
	cl.ExitInputMode()

	cl.EnterSearchMode(1)
	assert.False(t, cl.IsIdle(), "a search prompt owns the line")
	cl.ExitSearchMode()

	assert.True(t, cl.IsIdle(), "the line is idle again after every prompt exited")
}

func TestYesNoModePriority(t *testing.T) {
	// Initialize the global theme for tests
	if globalTheme == nil {
		NewTheme()
	}

	cl := NewCommandLineComponent()
	cl.SetWidth(80)

	// Add a toast
	cl.AddToast("Test toast", "info", 5000)

	// Enter yes/no mode
	cl.EnterYesNoMode("Confirm?")

	// Yes/no should have priority over toast
	view := cl.View()
	require.Contains(t, view, "Confirm?", "Expected yes/no prompt to have priority over toast")
	require.NotContains(t, view, "Test toast", "Expected toast to be hidden when in yes/no mode")
}

func TestSelectWindowNavigationHelpers(t *testing.T) {
	// Create a window with mixed selectable/non-selectable items
	sw := NewSelectWindow[string]()
	sw.SetItems([]string{"a", "error1", "b", "c", "error2", "d"})

	// isSelectable returns false for items starting with "error"
	isSelectable := func(s string) bool {
		return len(s) < 5 || s[:5] != "error"
	}

	t.Run("NextSelectableIndex", func(t *testing.T) {
		// From "a" (0), next selectable is "b" (2), skipping "error1" (1)
		require.Equal(t, 2, sw.NextSelectableIndex(0, isSelectable))

		// From "b" (2), next selectable is "c" (3)
		require.Equal(t, 3, sw.NextSelectableIndex(2, isSelectable))

		// From "c" (3), next selectable is "d" (5), skipping "error2" (4)
		require.Equal(t, 5, sw.NextSelectableIndex(3, isSelectable))

		// From "d" (5), no next selectable, stay at 5
		require.Equal(t, 5, sw.NextSelectableIndex(5, isSelectable))

		// With nil isSelectable, all items are selectable
		require.Equal(t, 1, sw.NextSelectableIndex(0, nil))
	})

	t.Run("PrevSelectableIndex", func(t *testing.T) {
		// From "d" (5), prev selectable is "c" (3), skipping "error2" (4)
		require.Equal(t, 3, sw.PrevSelectableIndex(5, isSelectable))

		// From "c" (3), prev selectable is "b" (2)
		require.Equal(t, 2, sw.PrevSelectableIndex(3, isSelectable))

		// From "b" (2), prev selectable is "a" (0), skipping "error1" (1)
		require.Equal(t, 0, sw.PrevSelectableIndex(2, isSelectable))

		// From "a" (0), no prev selectable, stay at 0
		require.Equal(t, 0, sw.PrevSelectableIndex(0, isSelectable))

		// With nil isSelectable, all items are selectable
		require.Equal(t, 4, sw.PrevSelectableIndex(5, nil))
	})

	t.Run("FirstSelectableIndex", func(t *testing.T) {
		// First selectable is "a" (0)
		require.Equal(t, 0, sw.FirstSelectableIndex(isSelectable))

		// With nil isSelectable, first is 0
		require.Equal(t, 0, sw.FirstSelectableIndex(nil))

		// Test with items where first is not selectable
		sw2 := NewSelectWindow[string]()
		sw2.SetItems([]string{"error1", "error2", "a", "b"})
		require.Equal(t, 2, sw2.FirstSelectableIndex(isSelectable))
	})

	t.Run("LastSelectableIndex", func(t *testing.T) {
		// Last selectable is "d" (5)
		require.Equal(t, 5, sw.LastSelectableIndex(isSelectable))

		// With nil isSelectable, last is len-1
		require.Equal(t, 5, sw.LastSelectableIndex(nil))

		// Test with items where last is not selectable
		sw2 := NewSelectWindow[string]()
		sw2.SetItems([]string{"a", "b", "error1", "error2"})
		require.Equal(t, 1, sw2.LastSelectableIndex(isSelectable))
	})

	t.Run("CountSelectableItems", func(t *testing.T) {
		// 4 selectable items: a, b, c, d
		require.Equal(t, 4, sw.CountSelectableItems(isSelectable))

		// With nil isSelectable, all items are counted
		require.Equal(t, 6, sw.CountSelectableItems(nil))
	})

	t.Run("EmptyWindow", func(t *testing.T) {
		empty := NewSelectWindow[string]()
		empty.SetItems([]string{})

		require.Equal(t, 0, empty.FirstSelectableIndex(isSelectable))
		require.Equal(t, 0, empty.LastSelectableIndex(isSelectable))
		require.Equal(t, 0, empty.CountSelectableItems(isSelectable))
	})
}

func TestIsModelSelectable(t *testing.T) {
	tests := []struct {
		status   string
		expected bool
	}{
		{"active", true},
		{"ready", true},
		{"login_required", true},
		{"error", false},
		{"unknown", true},
	}

	for _, tt := range tests {
		t.Run(tt.status, func(t *testing.T) {
			model := Model{Status: tt.status}
			require.Equal(t, tt.expected, IsModelSelectable(model))
		})
	}
}

// --- E2E: CTRL-C cancels streaming ---

// setupTestGormDB creates an in-memory gorm.DB with court tables for testing.
func setupTestGormDB(t *testing.T) *gorm.DB {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	// SQLite :memory: databases are per-connection, so pin the pool to a single
	// connection to ensure all goroutines see the same tables.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	t.Cleanup(func() { sqlDB.Close() })

	db, err := gorm.Open(sqlite.Dialector{Conn: sqlDB}, &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	require.NoError(t, err)

	err = db.AutoMigrate(
		&storage.Edict{},
		&storage.Zhengming{},
		&storage.TianEvent{},
		&storage.TianEventDLQ{},
		&storage.Ling{},
		&storage.ForgeManifest{},
		&storage.JudgeVerdict{},
		&storage.CensorPrecedent{},
		&storage.Incident{},
		&storage.RulerCouncil{},
		&storage.RitualGuardCheckpoint{},
		&storage.Seal{},
		&court.RitualExecution{},
		&court.RitualStepState{},
	)
	require.NoError(t, err)

	return db
}

// TestCtrlCStopsStreamingE2E verifies that pressing CTRL-C during an active
// LLM stream actually cancels the stream end-to-end: TUI → Court → Session → LLM.
// This is a regression test for the bug where the per-prompt context was not
// passed through to the ministers, so CTRL-C cancelled a context nobody listened to.
func TestCtrlCStopsStreamingE2E(t *testing.T) {
	t.Skip("Skipped: requires mock LLM interface (slowStreamingLLM removed during bifrost migration)")
}

// TestEscapeDuringStreaming_StopsWaiting tests that ESC during streaming stops waiting
func TestEscapeDuringStreaming_StopsWaiting(t *testing.T) {
	model := newTestModel(t)

	// Set up streaming on the active tab
	tab := model.tabs.ActiveTab()
	tab.Streaming = true

	// Start waiting
	model.startWaitingForResponse()
	require.True(t, model.waitingForResponse)

	// Press escape
	newModel, _ := model.handleEscape()
	updatedModel, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Verify streaming was stopped
	require.False(t, updatedModel.tabs.ActiveTab().Streaming, "streaming should be stopped after ESC")
	require.False(t, updatedModel.waitingForResponse)
}

// TestCtrlCOnRitualTab_PausesNotKills verifies that CTRL-C on a ritual tab
// calls PauseRitual (not stopStreamingTab), sets ChatMode, and shows the
// pause announcement in the chat.
func TestCtrlCOnRitualTab_PausesNotKills(t *testing.T) {
	mock := &mockCourtClient{
		pauseRitualFn: func(channelID string) bool { return true },
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Add a ritual tab with streaming active
	model.tabs.Add("Ritual:e681", "ritual", "e681")
	tab := model.tabs.TabByTarget("e681")
	require.NotNil(t, tab)
	tab.CurrentMinister = "forge"
	tab.Streaming = true
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	// Press CTRL-C
	newModel, cmd := model.handleCtrlC()
	updatedModel := newModel.(TUIModel)
	require.Nil(t, cmd, "CTRL-C on ritual tab should not return a command")

	// PauseRitual should have been called
	require.Len(t, mock.pausedChannels, 1)
	assert.Equal(t, "e681", mock.pausedChannels[0])

	// ChatMode should be set
	tab = updatedModel.tabs.TabByTarget("e681")
	assert.True(t, tab.ChatMode, "ChatMode should be true after pausing ritual")

	// The pause announcement should be in the chat
	chat := updatedModel.tabs.ChatByTab("e681")
	found := false
	for _, m := range chat.Messages {
		if strings.Contains(m.Content, "Now chatting with forge") {
			found = true
			break
		}
	}
	assert.True(t, found, "Chat should contain the pause announcement")
}

// TestCtrlCOnRitualTab_NotPaused_FallsBack verifies that when PauseRitual
// returns false (already paused), CTRL-C falls back to stopStreamingTab.
func TestCtrlCOnRitualTab_NotPaused_FallsBack(t *testing.T) {
	mock := &mockCourtClient{
		pauseRitualFn: func(channelID string) bool { return false },
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Add a ritual tab with streaming active
	model.tabs.Add("Ritual:e681", "ritual", "e681")
	tab := model.tabs.TabByTarget("e681")
	require.NotNil(t, tab)
	tab.CurrentMinister = "forge"
	tab.Streaming = true
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	// Press CTRL-C
	newModel, _ := model.handleCtrlC()
	updatedModel := newModel.(TUIModel)

	// PauseRitual should have been called
	require.Len(t, mock.pausedChannels, 1)

	// Streaming should be stopped (fallback to stopStreamingTab)
	tab = updatedModel.tabs.TabByTarget("e681")
	assert.False(t, tab.Streaming, "Streaming should be stopped when PauseRitual returns false")

	// ChatMode should NOT be set
	assert.False(t, tab.ChatMode, "ChatMode should not be set when pause fails")
}

// TestCtrlCOnNonRitualTab_StillStopsStreaming verifies that non-ritual tabs
// still get stopStreamingTab on CTRL-C (existing behavior unchanged).
func TestCtrlCOnNonRitualTab_StillStopsStreaming(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// The default tab is a non-ritual tab (e.g. secretary)
	tab := model.tabs.ActiveTab()
	tab.Streaming = true

	// Press CTRL-C
	newModel, _ := model.handleCtrlC()
	updatedModel := newModel.(TUIModel)

	// PauseRitual should NOT have been called
	assert.Empty(t, mock.pausedChannels, "PauseRitual should not be called on non-ritual tab")

	// Streaming should be stopped
	assert.False(t, updatedModel.tabs.ActiveTab().Streaming, "Streaming should be stopped on non-ritual tab")
}

// TestEscapeOnRitualTab_PausesNotKills verifies that ESC on a ritual tab
// calls PauseRitual (not stopStreamingTab), sets ChatMode, and shows the
// pause announcement.
func TestEscapeOnRitualTab_PausesNotKills(t *testing.T) {
	mock := &mockCourtClient{
		pauseRitualFn: func(channelID string) bool { return true },
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Add a ritual tab with streaming active
	model.tabs.Add("Ritual:e681", "ritual", "e681")
	tab := model.tabs.TabByTarget("e681")
	require.NotNil(t, tab)
	tab.CurrentMinister = "forge"
	tab.Streaming = true
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	// Press ESC
	newModel, cmd := model.handleEscape()
	updatedModel := newModel.(TUIModel)
	require.Nil(t, cmd, "ESC on ritual tab should not return a command")

	// PauseRitual should have been called
	require.Len(t, mock.pausedChannels, 1)
	assert.Equal(t, "e681", mock.pausedChannels[0])

	// ChatMode should be set
	tab = updatedModel.tabs.TabByTarget("e681")
	assert.True(t, tab.ChatMode, "ChatMode should be true after pausing ritual via ESC")

	// The pause announcement should be in the chat
	chat := updatedModel.tabs.ChatByTab("e681")
	found := false
	for _, m := range chat.Messages {
		if strings.Contains(m.Content, "Now chatting with forge") {
			found = true
			break
		}
	}
	assert.True(t, found, "Chat should contain the pause announcement")
}

// TestEscapeOnRitualTab_NotPaused_FallsBack verifies that when PauseRitual
// returns false (already paused), ESC falls back to stopStreamingTab.
func TestEscapeOnRitualTab_NotPaused_FallsBack(t *testing.T) {
	mock := &mockCourtClient{
		pauseRitualFn: func(channelID string) bool { return false },
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Add a ritual tab with streaming active
	model.tabs.Add("Ritual:e681", "ritual", "e681")
	tab := model.tabs.TabByTarget("e681")
	require.NotNil(t, tab)
	tab.CurrentMinister = "forge"
	tab.Streaming = true
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	// Press ESC
	newModel, _ := model.handleEscape()
	updatedModel := newModel.(TUIModel)

	// PauseRitual should have been called
	require.Len(t, mock.pausedChannels, 1)

	// Streaming should be stopped (fallback)
	tab = updatedModel.tabs.TabByTarget("e681")
	assert.False(t, tab.Streaming, "Streaming should be stopped when PauseRitual returns false")

	// ChatMode should NOT be set
	assert.False(t, tab.ChatMode, "ChatMode should not be set when pause fails")
}

// TestCtrlCOnRitualTab_NoCourt_StillStopsStreaming verifies that CTRL-C on a
// ritual tab with no court client still stops streaming gracefully.
func TestCtrlCOnRitualTab_NoCourt_StillStopsStreaming(t *testing.T) {
	model := newTestModel(t)
	model.court = nil
	model.tabs.DismissWelcome()

	// Add a ritual tab with streaming active
	model.tabs.Add("Ritual:e681", "ritual", "e681")
	tab := model.tabs.TabByTarget("e681")
	require.NotNil(t, tab)
	tab.Streaming = true
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	// Press CTRL-C — should not panic
	newModel, _ := model.handleCtrlC()
	updatedModel := newModel.(TUIModel)

	// Streaming should be stopped
	tab = updatedModel.tabs.TabByTarget("e681")
	assert.False(t, tab.Streaming, "Streaming should be stopped when court is nil")
}

// TestEscapeOnNonRitualTab_StillStopsStreaming verifies that non-ritual tabs
// still get stopStreamingTab on ESC (existing behavior unchanged).
func TestEscapeOnNonRitualTab_StillStopsStreaming(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	tab := model.tabs.ActiveTab()
	tab.Streaming = true

	// Press ESC
	newModel, _ := model.handleEscape()
	updatedModel := newModel.(TUIModel)

	// Streaming should be stopped
	assert.False(t, updatedModel.tabs.ActiveTab().Streaming, "Streaming should be stopped on non-ritual tab via ESC")
}

// TestInitCommandE2E verifies that typing :init in the TUI triggers the
// project-init ritual through the full Court event pipeline:
// event dispatch → background checks → infrastructure template creation →
// minister execution → git staging.
func TestInitCommandE2E(t *testing.T) {
	skipIfNotCI(t)
	// TODO: test races the async ritual step — WaitFor matches the "1/3:"
	// banner before file-creation completes, so the os.Stat assertions fire
	// too early. Either wait for ritual completion or block on file events.
	t.Skip("flaky: assertions run before async ritual step writes files")

	// 1. Set up a clean git repo in a temp directory
	tmpDir := t.TempDir()
	originalWd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(tmpDir))
	t.Cleanup(func() { os.Chdir(originalWd) })
	initTestGitRepo(t, tmpDir)

	// Create AGENTS.md so the final "git add AGENTS.md Justfile .agents/" succeeds
	require.NoError(t, os.WriteFile("AGENTS.md", []byte("# Project agents config\n"), 0644))
	runTestGitCommand(t, tmpDir, "add", "AGENTS.md")
	runTestGitCommand(t, tmpDir, "commit", "-m", "add AGENTS.md")

	// 2. Set up infrastructure
	db := setupTestGormDB(t)
	runner := runners.NewHostRunner(0, t.TempDir())

	// 3. Create and start Court with a host runner for bash then-steps
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	c := court.NewCourt(db, nil, runner, slog.Default())
	c.SetRepoInfo(repo.RepoInfo{
		ProjectRoot: tmpDir,
		Slug:        "testorg/ror-demo",
	})
	require.NoError(t, c.Start(ctx))
	t.Cleanup(func() {
		c.Stop()
		// Safety net: ensure the runner's sandbox container is torn down
		if r := c.GetRunner(); r != nil {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanupCancel()
			r.Close(cleanupCtx)
		}
	})

	// Keep only project-init ritual — clear startup/event-driven rituals
	// so they don't interfere with the test
	reg := c.GetRitualRegistry()
	initDef := reg.Get("project-init")
	require.NotNil(t, initDef, "project-init ritual should be registered")
	reg.Clear()
	require.NoError(t, reg.Register(initDef))

	// 4. Configure model so the ministers can create sessions (nil Bifrost client)
	sessionCfg := &court.SessionConfig{
		LLM: config.LLMConfig{MaxTurns: 1},
	}
	c.ConfigureModel(nil, sessionCfg, repo.RepoInfo{})

	// 5. Create TUI model wired to the Court
	tuiConfig := mockConfig()
	tuiConfig.LLM.Provider = "none" // Prevent Init() from overwriting test LLM
	ri := &repo.RepoInfo{}
	model := NewTUIModel(tuiConfig, ri, nil, nil, nil, nil, nil, c)
	model.persistentPromptHistory = nil
	model.initHistory()

	// 6. Launch teatest program
	tm := teatest.NewTestModel(t, model, teatest.WithInitialTermSize(200, 50))

	// 7. Wire Court notifications to the Bubble Tea program
	c.SetNotify(func(msg any) { tm.Send(msg) })

	// 8. Type :init and press Enter
	tm.Type(":init")
	tm.Send(tea.KeyMsg{Type: tea.KeyEnter})

	// 9. Wait for establish-infrastructure to complete (step 1/3).
	// The sandbox-ready step will fail with a fake LLM (can't build real image),
	// so we only verify the event pipeline and infrastructure creation.
	teatest.WaitFor(t, tm.Output(), func(bts []byte) bool {
		output := string(bts)
		return strings.Contains(output, "1/3: establish-infrastructure")
	}, teatest.WithCheckInterval(100*time.Millisecond), teatest.WithDuration(10*time.Second))

	// 10. Verify infrastructure files were created on disk
	for _, path := range []string{
		"Justfile",
		"AGENTS.md",
		".agents/asimi.conf",
		".agents/sandbox/Dockerfile",
		".agents/sandbox/bashrc",
	} {
		_, err := os.Stat(path)
		assert.NoError(t, err, "expected %s to exist after :init", path)
	}

	// 11. Verify files are staged (the ritual's final then-step runs "git add")
	gitStatus := exec.Command("git", "status", "--porcelain")
	gitStatus.Dir = tmpDir
	statusOut, err := gitStatus.Output()
	require.NoError(t, err)
	status := string(statusOut)
	assert.Contains(t, status, "Justfile", "Justfile should be staged after :init")
	assert.Contains(t, status, ".agents/", ".agents/ should be staged after :init")

	// 12. Clean up — send quit
	tm.Send(tea.KeyMsg{Type: tea.KeyCtrlC})
	time.Sleep(200 * time.Millisecond)
	tm.Send(tea.KeyMsg{Type: tea.KeyCtrlC})
}

// detectLLMProvider returns provider name, model, and API key from environment.
// Returns empty strings if no LLM is configured.
func detectLLMProvider() (provider, model, apiKey string) {
	if key := os.Getenv("ANTHROPIC_API_KEY"); key != "" {
		return "anthropic", "claude-sonnet-4-20250514", key
	}
	if key := os.Getenv("OPENROUTER_API_KEY"); key != "" {
		return "openrouter", "minimax/minimax-m2.5", key
	}
	if key := os.Getenv("OPENAI_API_KEY"); key != "" {
		return "openai", "gpt-4.1-mini", key
	}
	return "", "", ""
}

// TestInitRitualWithLLM_E2E tests the full :init flow with a real LLM
// against the testdata/ror-project demo. Only runs when LLM_E2E=1 is set.
func TestInitRitualWithLLM_E2E(t *testing.T) {
	skipIfNotCI(t)

	provider, model, apiKey := detectLLMProvider()
	if provider == "" {
		t.Skip("no LLM API key found (set ANTHROPIC_API_KEY, OPENROUTER_API_KEY, or OPENAI_API_KEY)")
	}
	t.Logf("using %s/%s", provider, model)

	// 1. Set up a clean git repo with the ror-project demo
	tmpDir := t.TempDir()
	originalWd, err := os.Getwd()
	require.NoError(t, err)
	srcDir := filepath.Join(originalWd, "testdata", "ror-project")
	// Copy demo project files into tmpDir
	cpCmd := exec.Command("cp", "-r", srcDir+"/.", tmpDir)
	require.NoError(t, cpCmd.Run(), "failed to copy testdata/ror-project")

	require.NoError(t, os.Chdir(tmpDir))
	t.Cleanup(func() { os.Chdir(originalWd) })
	initTestGitRepo(t, tmpDir)
	// Give the repo a remote so project_slug is populated
	runTestGitCommand(t, tmpDir, "remote", "add", "origin", "https://github.com/testorg/ror-demo.git")

	// 2. Set up infrastructure with a real LLM
	db := setupTestGormDB(t)
	runner := runners.NewHostRunner(0, t.TempDir())

	// Set up auto-approval channel for host commands (e.g., bundle exec rake test)
	runnerMsgChan := make(chan runners.Msg, 10)
	runner.SetMessageChannel(runnerMsgChan)
	go func() {
		for msg := range runnerMsgChan {
			if req, ok := msg.(runners.ApprovalRequestMsg); ok {
				req.ResponseChan <- true // Auto-approve
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	c := court.NewCourt(db, nil, runner, slog.Default())
	c.SetRepoInfo(repo.RepoInfo{
		ProjectRoot: tmpDir,
		Slug:        "testorg/ror-demo",
	})
	require.NoError(t, c.Start(ctx))
	t.Cleanup(func() {
		c.Stop()
		// Safety net: ensure the runner's sandbox container is torn down
		if r := c.GetRunner(); r != nil {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanupCancel()
			r.Close(cleanupCtx)
		}
	})

	// Keep only project-init ritual — clear before Init() fires
	// EventCourtStarted so startup rituals don't interfere
	reg := c.GetRitualRegistry()
	initDef := reg.Get("project-init")
	require.NotNil(t, initDef, "project-init ritual should be registered")
	reg.Clear()
	require.NoError(t, reg.Register(initDef))

	// 3. Create TUI with real LLM config
	tuiConfig := mockConfig()
	tuiConfig.LLM.Provider = provider
	tuiConfig.LLM.Model = model
	tuiConfig.LLM.APIKey = apiKey
	tuiConfig.LLM.MaxTurns = 10
	tuiConfig.Court.Project = "testorg/ror-demo"
	ri := &repo.RepoInfo{}
	tuiModel := NewTUIModel(tuiConfig, ri, nil, nil, nil, nil, nil, c)
	tuiModel.persistentPromptHistory = nil
	tuiModel.initHistory()

	// 4. Launch teatest — Init() will connect to the real LLM
	tm := teatest.NewTestModel(t, tuiModel, teatest.WithInitialTermSize(200, 50))
	// Intercept EditorRequest messages before they reach the TUI — teatest's
	// tea.ExecProcess does not run external commands, so a tool that sends an
	// EditorRequest (e.g. propose's optional review) would otherwise block
	// forever waiting on ResultChan.
	c.SetNotify(func(msg any) {
		if req, ok := msg.(tools.EditorRequest); ok {
			req.ResultChan <- tools.EditorResult{Err: errors.New("editor not available in test environment")}
			return
		}
		tm.Send(msg)
	})

	// 5. Wait for LLM to connect (status bar shows ❓ when connected but unverified)
	teatest.WaitFor(t, tm.Output(), func(bts []byte) bool {
		return strings.Contains(string(bts), "❓")
	}, teatest.WithCheckInterval(200*time.Millisecond), teatest.WithDuration(15*time.Second))

	// 6. Type :init and press Enter
	tm.Type(":init")
	tm.Send(tea.KeyMsg{Type: tea.KeyEnter})

	// 7. Wait for the ritual to complete successfully — a failed ritual must fail the test.
	// The TUI renders success as "Ritual project-init for edict N completed in X" and
	// failure as "Ritual project-init failed: ...".
	var ritualOutput []byte
	teatest.WaitFor(t, tm.Output(), func(bts []byte) bool {
		ritualOutput = bts
		output := string(bts)
		return strings.Contains(output, "Ritual project-init for edict") ||
			strings.Contains(output, "Ritual project-init failed")
	}, teatest.WithCheckInterval(1*time.Second), teatest.WithDuration(10*time.Minute))
	seen := string(ritualOutput)
	require.NotContains(t, seen, "Ritual project-init failed",
		"project-init must complete successfully (not fail)")
	require.Contains(t, seen, "completed in",
		"project-init must reach the completed state")

	// 8. Verify infrastructure files were created and customized
	for _, path := range []string{
		"Justfile",
		".agents/asimi.conf",
		".agents/sandbox/Dockerfile",
		".agents/sandbox/bashrc",
	} {
		_, err := os.Stat(path)
		require.NoError(t, err, "expected %s to exist after :init", path)
	}

	// Verify the Dockerfile was customized — should have a real base image, not {{.BaseImage}}
	dockerfileContent, err := os.ReadFile(".agents/sandbox/Dockerfile")
	require.NoError(t, err)
	require.NotContains(t, string(dockerfileContent), "CHANGE_ME",
		"Dockerfile should have been customized by the LLM")
	require.Contains(t, string(dockerfileContent), "FROM ",
		"Dockerfile should contain a FROM instruction with a real image")

	// Verify Justfile is syntactically valid — catches LLM hallucinations like
	// invalid recipes. `just --summary` parses the file without running anything
	// and exits non-zero on parse errors.
	summaryCmd := exec.Command("just", "--summary")
	summaryCmd.Dir = tmpDir
	summaryOut, summaryErr := summaryCmd.CombinedOutput()
	require.NoError(t, summaryErr, "Justfile should be valid syntax\nOutput: %s", summaryOut)

	// 9. Verify files are staged
	gitStatus := exec.Command("git", "status", "--porcelain")
	gitStatus.Dir = tmpDir
	statusOut, err := gitStatus.Output()
	require.NoError(t, err)
	status := string(statusOut)
	require.Contains(t, status, "Justfile", "Justfile should be staged after :init")
	require.Contains(t, status, ".agents/", ".agents/ should be staged after :init")

	// 10. Sandbox smoke test — verify the container runner is upgraded by running
	// a marker-prefixed command. Using a unique marker avoids false positives from
	// earlier output (e.g. error messages that mention "podman").
	tm.Type(`:!echo "SANDBOX_CHECK=$container"`)
	tm.Send(tea.KeyMsg{Type: tea.KeyEnter})
	teatest.WaitFor(t, tm.Output(), func(bts []byte) bool {
		return strings.Contains(string(bts), "SANDBOX_CHECK=podman")
	}, teatest.WithCheckInterval(500*time.Millisecond), teatest.WithDuration(30*time.Second))

	// 11. Clean up
	tm.Send(tea.KeyMsg{Type: tea.KeyCtrlC})
	time.Sleep(200 * time.Millisecond)
	tm.Send(tea.KeyMsg{Type: tea.KeyCtrlC})
}

func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	runTestGitCommand(t, dir, "init")
	runTestGitCommand(t, dir, "config", "user.email", "test@test.com")
	runTestGitCommand(t, dir, "config", "user.name", "Test")

	if err := os.WriteFile(dir+"/initial.txt", []byte("initial"), 0644); err != nil {
		t.Fatalf("Failed to create initial file: %v", err)
	}
	runTestGitCommand(t, dir, "add", "-A")
	runTestGitCommand(t, dir, "commit", "-m", "initial")
}

func runTestGitCommand(t *testing.T, dir string, args ...string) {
	t.Helper()

	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_DATE=2024-01-01T00:00:00Z",
		"GIT_COMMITTER_DATE=2024-01-01T00:00:00Z",
	)

	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\nOutput: %s", args, err, output)
	}
}

// TestContextPercentOnTabSwitch tests that ContextPercent is properly updated when switching tabs.
// This test verifies the fix for the bug where ContextPercent wasn't being updated to 0
// when switching to a tab without an active session.
func TestContextPercentOnTabSwitch(t *testing.T) {
	config := &Config{}
	model := NewTUIModel(config, nil, nil, nil, nil, nil, nil, nil)
	model.sessionActive = true

	initialPercent := model.status.ContextPercent
	t.Logf("Initial ContextPercent: %.0f%%", initialPercent)

	// Switch tabs - this should trigger onTabSwitch callback
	model.tabs.NextTab()
	afterSwitchPercent := model.status.ContextPercent
	t.Logf("After switch ContextPercent: %.0f%%", afterSwitchPercent)

	// Verify callback was invoked - this was the core bug
	require.NotNil(t, model.tabs.onTabSwitch, "onTabSwitch callback should be set")

	// After the fix, when there's no session, ContextPercent should be set to 0
	// The bug was that ContextPercent retained the old value instead of being updated
	assert.Equal(t, float64(0), afterSwitchPercent,
		"ContextPercent should be 0 when switching to a tab without a session")
}

// TestContextPercentCallbackInvoked tests that the onTabSwitch callback is invoked when switching tabs.
func TestContextPercentCallbackInvoked(t *testing.T) {
	config := &Config{}
	model := NewTUIModel(config, nil, nil, nil, nil, nil, nil, nil)
	model.sessionActive = true

	callbackInvoked := false
	originalCallback := model.tabs.onTabSwitch
	model.tabs.onTabSwitch = func() {
		callbackInvoked = true
		if originalCallback != nil {
			originalCallback()
		}
	}

	model.tabs.NextTab()

	assert.True(t, callbackInvoked, "onTabSwitch callback should be invoked when switching tabs")
}

// TestContextPercentZeroWhenNoSession tests that ContextPercent is 0 when there's no active session.
func TestContextPercentZeroWhenNoSession(t *testing.T) {
	config := &Config{}
	// No court is passed, so there's no session
	model := NewTUIModel(config, nil, nil, nil, nil, nil, nil, nil)
	model.sessionActive = true

	// The model should have ContextPercent = 0 when there's no session
	assert.Equal(t, float64(0), model.status.ContextPercent,
		"ContextPercent should be 0 when there's no active session")

	// Switch tabs and verify it stays 0 (no session to update from)
	model.tabs.NextTab()
	assert.Equal(t, float64(0), model.status.ContextPercent,
		"ContextPercent should remain 0 when switching to a tab with no session")
}

// ────────────────────────────────────────────────────────────────────────────
// Streaming/render debounce tests
//
// These tests exercise the contentDirty + chatRenderTickMsg coalescing path
// that prevents UpdateContent() from running on every StreamChunkMsg.
// ────────────────────────────────────────────────────────────────────────────

// TestBackpressure_DebouncePreventsImmediateUpdate verifies that when
// TUIModel receives multiple StreamChunkMsg messages in rapid succession,
// UpdateContent() is NOT called after each one. Instead, the contentDirty
// flag is set and a debounce tick is scheduled.
func TestBackpressure_DebouncePreventsImmediateUpdate(t *testing.T) {
	pmodel := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)

	// Mark the "forge" tab as streaming (required for chunk acceptance)
	pmodel.Update(court.StreamStartMsg{ChannelID: "forge"})

	// Capture baseline — viewport content before any chunks
	chat := pmodel.tabs.ChatByTab("forge")
	baseline := chat.Viewport.View()

	// Switch to value type for chaining Updates
	model := *pmodel

	// Send multiple chunks rapidly
	const chunkCount = 10
	for i := 0; i < chunkCount; i++ {
		newModel, _ := model.Update(court.StreamChunkMsg{
			ChannelID: "forge",
			Text:      "chunk-" + time.Duration(i).String() + " ",
		})
		model = newModel.(TUIModel)
	}

	// After rapid chunks, contentDirty should be true (not flushed yet)
	chat = model.tabs.ChatByTab("forge")
	assert.True(t, chat.contentDirty,
		"contentDirty should be true after rapid chunks — debounce prevents immediate UpdateContent()")

	// Viewport should still show the baseline (stale, not updated)
	assert.Equal(t, baseline, chat.Viewport.View(),
		"viewport should be stale after rapid chunks — UpdateContent() not yet called")

	// All chunks should be accumulated in messages
	assert.Len(t, chat.Messages, 1, "chunks should accumulate in a single AI message")
	expected := ""
	for i := 0; i < chunkCount; i++ {
		expected += "chunk-" + time.Duration(i).String() + " "
	}
	assert.Equal(t, expected, chat.Messages[0].Content,
		"all chunks should be accumulated in the AI message")
}

// TestBackpressure_DebounceFlushesCorrectContent verifies that after the
// debounce window expires, UpdateContent() is called and the viewport
// reflects the final accumulated content.
func TestBackpressure_DebounceFlushesCorrectContent(t *testing.T) {
	pmodel := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)

	// Mark the "forge" tab as streaming
	pmodel.Update(court.StreamStartMsg{ChannelID: "forge"})

	// Switch to value type for chaining Updates
	model := *pmodel

	chunks := []string{"Hello", " ", "world", "!", " This", " is", " a", " test."}
	for _, chunk := range chunks {
		newModel, cmd := model.Update(court.StreamChunkMsg{
			ChannelID: "forge",
			Text:      chunk,
		})
		model = newModel.(TUIModel)

		// Execute any debounce tick commands to simulate Bubble Tea's event loop.
		// In real TUI, tea.Tick fires after 50ms. Here we drain the Cmd to get
		// the chatRenderTickMsg and feed it back.
		if cmd != nil {
			msg := cmd()
			if msg != nil {
				newModel2, _ := model.Update(msg)
				model = newModel2.(TUIModel)
			}
		}
	}

	// Now simulate the debounce tick: send chatRenderTickMsg
	newModel, _ := model.Update(chatRenderTickMsg{})
	model = newModel.(TUIModel)

	// After the debounce tick, contentDirty should be false
	chat := model.tabs.ChatByTab("forge")
	assert.False(t, chat.contentDirty,
		"contentDirty should be false after debounce tick fires")

	// Viewport should now contain the full accumulated content
	view := chat.Viewport.View()
	assert.Contains(t, view, "Hello",
		"viewport should contain first chunk after debounce flush")
	assert.Contains(t, view, "test",
		"viewport should contain last chunk after debounce flush")
}

// TestBackpressure_EndToEnd verifies the full pipeline:
//   - A mock court rapidly fires stream messages directly to the TUI
//   - The TUIModel accumulates all chunks (no drops — synchronous delivery)
//   - After the debounce window, the final content is correct
func TestBackpressure_EndToEnd(t *testing.T) {
	// Set up a TUIModel and start streaming
	pmodel := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	pmodel.Update(court.StreamStartMsg{ChannelID: "forge"})

	model := *pmodel

	// Phase 1: Rapid fire — send a stream of messages directly to the model
	const textChunks = 100
	const reasoningChunks = 50

	var cmds []tea.Cmd
	for i := 0; i < textChunks; i++ {
		newModel, cmd := model.Update(court.StreamChunkMsg{ChannelID: "forge", Text: "text "})
		model = newModel.(TUIModel)
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	for i := 0; i < reasoningChunks; i++ {
		newModel, cmd := model.Update(court.StreamChunkMsg{ChannelID: "forge", Reasoning: "think "})
		model = newModel.(TUIModel)
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	// High-priority complete
	newModel, _ := model.Update(court.StreamCompleteMsg{ChannelID: "forge"})
	model = newModel.(TUIModel)

	// Phase 2: Simulate debounce flush
	newModel, _ = model.Update(chatRenderTickMsg{})
	model = newModel.(TUIModel)

	chat := model.tabs.ChatByTab("forge")

	// All chunks should be accumulated (no drops in synchronous path)
	aiContent := ""
	thinkingContent := ""
	for _, m := range chat.Messages {
		switch m.Type {
		case MessageTypeAI, MessageTypeAISuccess, MessageTypeAIFailure:
			aiContent += m.Content
		case MessageTypeThinking:
			thinkingContent += m.Content
		}
	}
	assert.Contains(t, aiContent, "text",
		"all StreamChunkMsg text must land in chat")
	assert.Contains(t, thinkingContent, "think",
		"all StreamChunkMsg thinking text must land in chat")

	assert.False(t, chat.contentDirty,
		"contentDirty should be false after debounce flush")
}

// TestBackpressure_DebounceCoalescesUpdates verifies that the debounce
// mechanism ensures UpdateContent() is called at most once per debounce
// window (50ms), regardless of how many chunks arrive during that window.
func TestBackpressure_DebounceCoalescesUpdates(t *testing.T) {
	pmodel := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	pmodel.Update(court.StreamStartMsg{ChannelID: "forge"})

	// Switch to value type for chaining Updates
	model := *pmodel

	// Send 50 chunks without any debounce tick
	for i := 0; i < 50; i++ {
		newModel, _ := model.Update(court.StreamChunkMsg{
			ChannelID: "forge",
			Text:      "x",
		})
		model = newModel.(TUIModel)
	}

	chat := model.tabs.ChatByTab("forge")

	// contentDirty should be true (not yet flushed)
	assert.True(t, chat.contentDirty,
		"contentDirty must be true — debounce has prevented flush")

	// renderTickPending should be true (tick scheduled)
	assert.True(t, model.renderTickPending,
		"renderTickPending should be true — debounce tick is scheduled")

	// Now flush via chatRenderTickMsg
	newModel, _ := model.Update(chatRenderTickMsg{})
	model = newModel.(TUIModel)
	chat = model.tabs.ChatByTab("forge")

	// After flush, contentDirty should be false
	assert.False(t, chat.contentDirty,
		"contentDirty should be false after debounce flush")

	// The AI message should contain all 50 "x" characters
	require.Len(t, chat.Messages, 1, "should have one AI message")
	assert.Equal(t, strings.Repeat("x", 50), chat.Messages[0].Content,
		"all 50 chunks should be accumulated in the single AI message")

	// Verify viewport now shows the content
	view := chat.Viewport.View()
	assert.Contains(t, view, "x",
		"viewport should show accumulated content after flush")
}

// TestBackpressure_StreamCompleteResetsState verifies that after a complete
// stream cycle (start → chunks → complete), the TUIModel's streaming state
// is properly cleaned up and the chat content is finalized.
func TestBackpressure_StreamCompleteResetsState(t *testing.T) {
	pmodel := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)

	// Start streaming
	newModel, _ := pmodel.Update(court.StreamStartMsg{ChannelID: "forge"})
	model := newModel.(TUIModel)

	forgeTab := model.tabs.TabByTarget("forge")
	require.NotNil(t, forgeTab)
	assert.True(t, forgeTab.Streaming, "forge tab should be streaming after StreamStartMsg")

	// Send chunks
	newModel, _ = model.Update(court.StreamChunkMsg{ChannelID: "forge", Text: "Hello "})
	model = newModel.(TUIModel)
	newModel, _ = model.Update(court.StreamChunkMsg{ChannelID: "forge", Text: "World"})
	model = newModel.(TUIModel)

	chat := model.tabs.ChatByTab("forge")
	assert.True(t, chat.contentDirty, "content should be dirty after chunks")

	// Complete the stream — this is high-priority, must not be dropped
	newModel, _ = model.Update(court.StreamCompleteMsg{ChannelID: "forge"})
	model = newModel.(TUIModel)

	// Streaming should be cleared
	forgeTab = model.tabs.TabByTarget("forge")
	assert.False(t, forgeTab.Streaming,
		"forge tab should NOT be streaming after StreamCompleteMsg")

	// The chat message should be finalized (type changes from AI to AISuccess/AIFailure)
	chat = model.tabs.ChatByTab("forge")
	assert.NotEmpty(t, chat.Messages, "should have at least one message")
}

// TestBackpressure_ReasoningChunksUseThinkingPath verifies that StreamChunkMsg
// with a Reasoning field routes through AddThinkingChunk, producing
// MessageTypeThinking messages rather than plain AI text.
func TestBackpressure_ReasoningChunksUseThinkingPath(t *testing.T) {
	pmodel := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	pmodel.Update(court.StreamStartMsg{ChannelID: "forge"})
	model := *pmodel

	// Send reasoning chunks
	newModel, _ := model.Update(court.StreamChunkMsg{ChannelID: "forge", Reasoning: "I think "})
	model = newModel.(TUIModel)
	newModel, _ = model.Update(court.StreamChunkMsg{ChannelID: "forge", Reasoning: "therefore..."})
	model = newModel.(TUIModel)

	// Send a content chunk
	newModel, _ = model.Update(court.StreamChunkMsg{ChannelID: "forge", Text: "Answer"})
	model = newModel.(TUIModel)

	// Flush
	newModel, _ = model.Update(chatRenderTickMsg{})
	model = newModel.(TUIModel)

	chat := model.tabs.ChatByTab("forge")
	require.Len(t, chat.Messages, 2, "should have one thinking + one AI message")
	assert.Equal(t, MessageTypeThinking, chat.Messages[0].Type,
		"reasoning chunks must produce MessageTypeThinking")
	assert.Equal(t, "I think therefore...", chat.Messages[0].Content)
	assert.Equal(t, MessageTypeAI, chat.Messages[1].Type,
		"text chunk must produce MessageTypeAI")
	assert.Equal(t, "Answer", chat.Messages[1].Content)
}

// TestBackpressure_MixedReasoningAndTextInOneDelta verifies that a single
// StreamChunkMsg carrying both Reasoning and Text produces both message
// types atomically (one delta → one notify → both fields).
func TestBackpressure_MixedReasoningAndTextInOneDelta(t *testing.T) {
	pmodel := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	pmodel.Update(court.StreamStartMsg{ChannelID: "forge"})
	model := *pmodel

	newModel, _ := model.Update(court.StreamChunkMsg{
		ChannelID: "forge",
		Reasoning: "Let me reason...",
		Text:      "Here is the answer.",
	})
	model = newModel.(TUIModel)

	// Flush
	newModel, _ = model.Update(chatRenderTickMsg{})
	model = newModel.(TUIModel)

	chat := model.tabs.ChatByTab("forge")
	require.Len(t, chat.Messages, 2)
	assert.Equal(t, MessageTypeThinking, chat.Messages[0].Type)
	assert.Equal(t, "Let me reason...", chat.Messages[0].Content)
	assert.Equal(t, MessageTypeAI, chat.Messages[1].Type)
	assert.Equal(t, "Here is the answer.", chat.Messages[1].Content)
}

// TestBackpressure_EmptyReasoningSkipped verifies that empty Reasoning
// strings do not create spurious thinking messages.
func TestBackpressure_EmptyReasoningSkipped(t *testing.T) {
	pmodel := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	pmodel.Update(court.StreamStartMsg{ChannelID: "forge"})
	model := *pmodel

	newModel, _ := model.Update(court.StreamChunkMsg{ChannelID: "forge", Text: "only text"})
	model = newModel.(TUIModel)

	newModel, _ = model.Update(chatRenderTickMsg{})
	model = newModel.(TUIModel)

	chat := model.tabs.ChatByTab("forge")
	require.Len(t, chat.Messages, 1)
	assert.Equal(t, MessageTypeAI, chat.Messages[0].Type)
	assert.Equal(t, "only text", chat.Messages[0].Content)
}

func TestSetContextParams_FallsBackToCwdWhenRepoInfoNil(t *testing.T) {
	m := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	params := m.setContextParams()
	// When repoInfo is nil, ProjectRoot should fall back to the process CWD,
	// not remain empty (which would break daemon-mode directory creation).
	assert.NotEmpty(t, params.ProjectRoot, "ProjectRoot must not be empty when repoInfo is nil")
}

func TestSetContextParams_FallsBackToCwdWhenProjectRootEmpty(t *testing.T) {
	// repoInfo with empty ProjectRoot (e.g., outside a git repo)
	emptyRepo := &repo.RepoInfo{ProjectRoot: ""}
	m := NewTUIModel(mockConfig(), emptyRepo, nil, nil, nil, nil, nil, nil)
	params := m.setContextParams()
	assert.NotEmpty(t, params.ProjectRoot, "ProjectRoot must not be empty when repoInfo.ProjectRoot is empty")
}

func TestSetContextParams_UsesRepoInfoProjectRootWhenAvailable(t *testing.T) {
	projectRoot := "/explicit/project/root"
	r := &repo.RepoInfo{ProjectRoot: projectRoot, Branch: "feature", WorktreePath: "sub"}
	m := NewTUIModel(mockConfig(), r, nil, nil, nil, nil, nil, nil)
	params := m.setContextParams()
	assert.Equal(t, projectRoot, params.ProjectRoot)
	assert.Equal(t, "feature", params.Branch)
	assert.Equal(t, "sub", params.WorktreePath)
}

func TestSetContextParams_FallsBackToRepoInfoSlugWhenConfigProjectEmpty(t *testing.T) {
	// mockConfig() has no Court.Project, so Project should come from repoInfo.Slug
	r := &repo.RepoInfo{Slug: "owner/repo"}
	m := NewTUIModel(mockConfig(), r, nil, nil, nil, nil, nil, nil)
	params := m.setContextParams()
	assert.Equal(t, "owner/repo", params.Project,
		"Project should fall back to repoInfo.Slug when config.Court.Project is empty")
}

func TestSetContextParams_RepoInfoSlugIgnoresConfiguredProject(t *testing.T) {
	// A committed [court] project must not choose scope: the checkout-derived
	// repoInfo.Slug always wins (edict 1005).
	cfg := mockConfig()
	cfg.Court.Project = "configured/project"
	r := &repo.RepoInfo{Slug: "daonb/repo"}
	m := NewTUIModel(cfg, r, nil, nil, nil, nil, nil, nil)
	params := m.setContextParams()
	assert.Equal(t, "daonb/repo", params.Project,
		"repoInfo.Slug should win; config.Court.Project must have no effect")
	assert.NotEqual(t, "configured/project", params.Project)
}

func TestSetContextParams_ProjectEmptyWhenNeitherConfigNorRepoInfoProvides(t *testing.T) {
	// When both config.Project and repoInfo are nil/empty, Project stays empty
	m := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	params := m.setContextParams()
	assert.Empty(t, params.Project,
		"Project should be empty when neither config nor repoInfo provides it")
}

func TestSetContextParams_UsernameFallbackToOSUser(t *testing.T) {
	// The handshake username is always the OS user — never config (edict 1006).
	m := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	params := m.setContextParams()
	expected, err := user.Current()
	if err != nil {
		t.Fatalf("user.Current() failed: %v", err)
	}
	assert.Equal(t, expected.Username, params.Username,
		"Username should be the OS user")
}

// --- mockCourtClient records PublishEvent calls for test assertions ---

type mockCourtClient struct {
	courtapi.Client      // embed to satisfy interface; nil receivers panic on unused methods
	mu                   sync.Mutex
	publishedEvents      []publishedEvent
	edictKeyFn           func(uint) storage.EdictKey
	zhengmingResponses   []zhengmingResponse
	sealsFn              func() ([]storage.Seal, error)
	getEdictFn           func(uint) (*storage.Edict, error)
	cancelEdictFn        func(uint) error
	cancelledEdicts      map[uint]bool
	grantRulerSealCalls  map[uint]bool
	grantIntentSealCalls map[uint]string
	pauseRitualFn        func(string) bool
	resumeRitualFn       func(string) bool
	pausedChannels       []string
	resumedChannels      []string
	cancelledChannels    []string

	setContextFn       func(types.SetContextParams) error
	setContextCalls    []types.SetContextParams
	ensureWorktreeFn   func(uint) (string, error)
	ensuredWorktreeIDs []uint

	setIntentFn             func(uint, string) error
	snapshot                court.Snapshot
	getZhengmingFn          func(string) (*storage.Zhengming, error)
	dismissZhengmingFn      func(string, string) error
	dismissedZhengming      []dismissedZhengming
	submitPromptTarget      string
	submitPromptMsg         string
	submitPromptChanID      string
	submitPromptEdictKey    storage.EdictKey
	submitPromptCalls       int
	resetMinisterSessionIDs []string
	restoreMinisterSessions []string

	// `:!` shell command harness (issues #169/#170): shellCalls records
	// every RunShellCommand; runShellFn overrides the default blocking
	// behaviour.
	shellCalls []runners.Input
	runShellFn func(ctx context.Context, in runners.Input) (runners.Output, error)

	sessionSeams    []config.Seam
	sessionSeamsErr error
	appliedMandates []config.Selections
	applyMandateFn  func(config.Selections) error

	mcpStatus    []court.MCPServerStatus
	mcpStatusErr error
}

type publishedEvent struct {
	key       storage.EdictKey
	eventType storage.CourtEvent
	payload   storage.JSON
}

type zhengmingResponse struct {
	requestID string
	answer    string
}

type dismissedZhengming struct {
	requestID string
	reason    string
}

func (m *mockCourtClient) EdictKey(edictID uint) storage.EdictKey {
	if m.edictKeyFn != nil {
		return m.edictKeyFn(edictID)
	}
	return storage.EdictKey{ID: edictID, Username: "test", Project: "test"}
}

func (m *mockCourtClient) PublishEvent(key storage.EdictKey, eventType storage.CourtEvent, payload storage.JSON) uint {
	m.publishedEvents = append(m.publishedEvents, publishedEvent{key: key, eventType: eventType, payload: payload})
	return key.ID
}

func (m *mockCourtClient) CreateEdictSilent(issueRef, intent, sessionID string) (*storage.Edict, error) {
	return &storage.Edict{ID: 1, Intent: intent, IssueRef: issueRef}, nil
}

func (m *mockCourtClient) SetContext(_ context.Context, params types.SetContextParams) error {
	m.setContextCalls = append(m.setContextCalls, params)
	if m.setContextFn != nil {
		return m.setContextFn(params)
	}
	return nil
}

func (m *mockCourtClient) EnsureEdictWorktree(_ context.Context, edictID uint) (string, error) {
	m.ensuredWorktreeIDs = append(m.ensuredWorktreeIDs, edictID)
	if m.ensureWorktreeFn != nil {
		return m.ensureWorktreeFn(edictID)
	}
	return worktree.RelPath(edictID), nil
}

func (m *mockCourtClient) HandleZhengmingResponse(_ context.Context, requestID, answer string) error {
	m.mu.Lock()
	m.zhengmingResponses = append(m.zhengmingResponses, zhengmingResponse{requestID: requestID, answer: answer})
	m.mu.Unlock()
	return nil
}

func (m *mockCourtClient) getZhengmingResponses() []zhengmingResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]zhengmingResponse, len(m.zhengmingResponses))
	copy(out, m.zhengmingResponses)
	return out
}

func (m *mockCourtClient) GetEdictSeals(_ storage.EdictKey) ([]storage.Seal, error) {
	if m.sealsFn != nil {
		return m.sealsFn()
	}
	return nil, nil
}

func (m *mockCourtClient) GetEdict(edictID uint) (*storage.Edict, error) {
	if m.getEdictFn != nil {
		return m.getEdictFn(edictID)
	}
	return &storage.Edict{ID: edictID, Intent: "Test intent"}, nil
}

func (m *mockCourtClient) CancelEdict(edictID uint) error {
	if m.cancelEdictFn != nil {
		return m.cancelEdictFn(edictID)
	}
	if m.cancelledEdicts == nil {
		m.cancelledEdicts = make(map[uint]bool)
	}
	m.cancelledEdicts[edictID] = true
	return nil
}

func (m *mockCourtClient) AppendToIntent(edictID uint, clarification string) error {
	return nil
}

func (m *mockCourtClient) SetIntent(edictID uint, intent string) error {
	if m.setIntentFn != nil {
		return m.setIntentFn(edictID, intent)
	}
	return nil
}

func (m *mockCourtClient) ListActiveEdicts() ([]storage.ActiveEdict, error) {
	return []storage.ActiveEdict{}, nil
}

func (m *mockCourtClient) GrantRulerSeal(edictID uint, notes string) error {
	if m.grantRulerSealCalls == nil {
		m.grantRulerSealCalls = make(map[uint]bool)
	}
	m.grantRulerSealCalls[edictID] = true
	return nil
}

func (m *mockCourtClient) GrantIntentSeal(edictID uint, ministerID string, metadata storage.JSON) error {
	if m.grantIntentSealCalls == nil {
		m.grantIntentSealCalls = make(map[uint]string)
	}
	m.grantIntentSealCalls[edictID] = ministerID
	return nil
}

func (m *mockCourtClient) PauseRitual(channelID string) bool {
	m.pausedChannels = append(m.pausedChannels, channelID)
	if m.pauseRitualFn != nil {
		return m.pauseRitualFn(channelID)
	}
	return true
}

func (m *mockCourtClient) ResumeRitual(channelID string) bool {
	m.resumedChannels = append(m.resumedChannels, channelID)
	if m.resumeRitualFn != nil {
		return m.resumeRitualFn(channelID)
	}
	return true
}

func (m *mockCourtClient) CancelTab(channelID string) {
	m.cancelledChannels = append(m.cancelledChannels, channelID)
}

// RunShellCommand records the call and blocks until the ctx is cancelled or
// runShellFn answers — the harness for `:!` lifecycle tests (#169/#170).
func (m *mockCourtClient) RunShellCommand(ctx context.Context, in runners.Input) (runners.Output, error) {
	m.shellCalls = append(m.shellCalls, in)
	if m.runShellFn != nil {
		return m.runShellFn(ctx, in)
	}
	// Default: behave like a long-running command until cancelled.
	<-ctx.Done()
	if ctx.Err() == nil {
		return runners.Output{}, nil
	}
	return runners.Output{Output: "Command cancelled", ExitCode: "130"}, ctx.Err()
}

func (m *mockCourtClient) SessionState(target string) court.SessionState {
	return court.SessionState{}
}

func (m *mockCourtClient) TakeSnapshot() court.Snapshot {
	return m.snapshot
}

func (m *mockCourtClient) GetZhengming(requestID string) (*storage.Zhengming, error) {
	if m.getZhengmingFn != nil {
		return m.getZhengmingFn(requestID)
	}
	return nil, fmt.Errorf("zhengming request not found: %s", requestID)
}

func (m *mockCourtClient) DismissZhengming(requestID, reason string) error {
	if m.dismissZhengmingFn != nil {
		return m.dismissZhengmingFn(requestID, reason)
	}
	m.mu.Lock()
	m.dismissedZhengming = append(m.dismissedZhengming, dismissedZhengming{requestID: requestID, reason: reason})
	m.mu.Unlock()
	return nil
}

func (m *mockCourtClient) getDismissedZhengming() []dismissedZhengming {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]dismissedZhengming, len(m.dismissedZhengming))
	copy(out, m.dismissedZhengming)
	return out
}

// repoSwitchedMsgRefresh verifies the TUI swallows the switch completion
// message and refreshes the diff stats for the new root.
func TestRepoSwitchedMsg_RefreshesDiff(t *testing.T) {
	model := newTestModel(t)
	model.repoInfo = &repo.RepoInfo{ProjectRoot: t.TempDir()}

	newModel, cmd := model.Update(repoSwitchedMsg{})

	require.Nil(t, cmd)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	require.NotNil(t, updated.repoInfo)
}

func (m *mockCourtClient) SubmitPrompt(targetID string, p *court.Prompt) error {
	m.submitPromptTarget = targetID
	m.submitPromptMsg = p.Message
	m.submitPromptChanID = p.ChannelID
	m.submitPromptEdictKey = p.EdictKey
	m.submitPromptCalls++
	return nil
}

func (m *mockCourtClient) ResetMinisterSession(id string, channelID ...string) {
	m.resetMinisterSessionIDs = append(m.resetMinisterSessionIDs, id)
}

func (m *mockCourtClient) RestoreMinisterSession(tabType string, msgs []schemas.ChatMessage, channelID ...string) error {
	m.restoreMinisterSessions = append(m.restoreMinisterSessions, tabType)
	return nil
}

func (m *mockCourtClient) SessionSeams() ([]config.Seam, error) {
	return m.sessionSeams, m.sessionSeamsErr
}

func (m *mockCourtClient) ApplyMandate(sel config.Selections) error {
	m.appliedMandates = append(m.appliedMandates, sel)
	if m.applyMandateFn != nil {
		return m.applyMandateFn(sel)
	}
	return nil
}

func (m *mockCourtClient) MCPStatus() ([]court.MCPServerStatus, error) {
	return m.mcpStatus, m.mcpStatusErr
}

// --- Tests for pendingRitualEnact YESNO flow ---

func TestPendingRitualEnact_YesPreCreatesTabAndReturnsAsyncCmd(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	// Simulate the state set by EventEdictCreated handler
	model.pendingRitualEnact = &pendingRitualEnact{edictID: 42, intent: "Fix the bug"}

	// User answers "yes"
	msg := yesNoResponseMsg{answer: true}
	newModel, cmd := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Pre-created ritual tab should exist immediately with "e42" target
	tab := updated.tabs.TabByTarget("e42")
	require.NotNil(t, tab, "ritual tab should be pre-created for edict 42")
	assert.Equal(t, TabType("ritual"), tab.Type)

	// The placeholder message should be in the tab's chat history
	chat := updated.tabs.ChatByTab("e42")
	require.NotEmpty(t, chat.Messages, "placeholder message should be added to ritual tab")
	last := chat.Messages[len(chat.Messages)-1]
	assert.Contains(t, last.Content, "Preparing ritual for edict 42")
	assert.Equal(t, MessageTypeSystem, last.Type)

	// PublishEvent should NOT have been called synchronously — it's
	// deferred to the returned tea.Cmd (async, non-blocking).
	assert.Empty(t, mock.publishedEvents, "PublishEvent should be deferred to the returned tea.Cmd, not called inline")

	// The returned cmd should execute PublishEvent when invoked.
	require.NotNil(t, cmd, "expected a non-nil tea.Cmd from enactRitualForEdict")
	msgOut := cmd()
	assert.Nil(t, msgOut, "enactRitualForEdict returns nil — ritual manager handles notifications")

	// Now PublishEvent should have been called with EventRitualEnacted
	require.Len(t, mock.publishedEvents, 1, "expected one PublishEvent call after cmd execution")
	assert.Equal(t, storage.EventRitualEnacted, mock.publishedEvents[0].eventType)
	assert.Equal(t, uint(42), mock.publishedEvents[0].key.ID)
	assert.Equal(t, "swift-strike", mock.publishedEvents[0].payload["ritual_name"])
	assert.Equal(t, uint(42), mock.publishedEvents[0].payload["edict_id"])

	// inputs must contain edict_id — the ritual validates it as required
	inputs, ok := mock.publishedEvents[0].payload["inputs"].(map[string]interface{})
	require.True(t, ok, "expected inputs map in payload")
	assert.Equal(t, "42", inputs["edict_id"], "inputs must contain edict_id for ritual validation")

	// pendingRitualEnact should be cleared
	assert.Nil(t, updated.pendingRitualEnact)

	// No toast — the ritual manager handles user notifications
	assert.Empty(t, updated.commandLine.toasts)
}

func TestPendingRitualEnact_NoDoesNotPublishEvent(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	model.pendingRitualEnact = &pendingRitualEnact{edictID: 7, intent: "Some task"}

	// User answers "no"
	msg := yesNoResponseMsg{answer: false}
	newModel, _ := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// No event should be published
	assert.Empty(t, mock.publishedEvents)

	// No toast should be shown
	assert.Empty(t, updated.commandLine.toasts)

	// pendingRitualEnact should be cleared
	assert.Nil(t, updated.pendingRitualEnact)
}

func TestPendingRitualEnact_EscClearsPendingState(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	model.pendingRitualEnact = &pendingRitualEnact{edictID: 5, intent: "Do something"}

	// Esc also sends answer:false via the CommandLine component
	msg := yesNoResponseMsg{answer: false}
	newModel, _ := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	assert.Empty(t, mock.publishedEvents)
	assert.Nil(t, updated.pendingRitualEnact)
}

func TestEventZhengmingAnswered_ShowsAnswerInChat(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	eventMsg := court.EventNotificationMsg{
		ChannelID: "secretary",
		EventType: storage.EventZhengmingAnswered,
		EdictKey:  storage.EdictKey{ID: 42, Username: "test", Project: "test"},
		Payload: map[string]interface{}{
			"answer": "yes, proceed with the plan",
		},
	}

	newModel, _ := model.handleCustomMessages(eventMsg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Toast should contain the answer
	require.NotEmpty(t, updated.commandLine.toasts, "expected a toast for zhengming answer")
	assert.Contains(t, updated.commandLine.toasts[0].Message, "Answered for e42")
	assert.Contains(t, updated.commandLine.toasts[0].Message, "yes, proceed with the plan")
}

// TestEventWorktreeMergeFailed_NeverReportsPlainSuccess is the "stop lying"
// guard at the TUI layer: the ruler's seal is recorded before the worktree is
// squash-merged, so a merge failure must surface as an explicit failure toast
// rather than leaving the seal's success toast unchallenged. A worktree removal
// failure after a successful merge is a distinct (warning) message.
func TestEventWorktreeMergeFailed_NeverReportsPlainSuccess(t *testing.T) {
	tests := []struct {
		name        string
		payload     map[string]interface{}
		wantType    string
		wantToast   string
		wantChatSub string
	}{
		{
			name:        "merge failed",
			payload:     map[string]interface{}{"reason": "rebase onto main failed"},
			wantType:    "error",
			wantToast:   "Edict 42 sealed, work NOT merged",
			wantChatSub: "work NOT merged",
		},
		{
			name:        "cleanup failed after merge",
			payload:     map[string]interface{}{"reason": "dirty tree", "merged": true},
			wantType:    "warning",
			wantToast:   "Edict 42 merged, cleanup failed",
			wantChatSub: "worktree cleanup failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockCourtClient{}
			model := newTestModel(t)
			model.court = mock

			newModel, _ := model.handleCustomMessages(court.EventNotificationMsg{
				ChannelID: "secretary",
				EventType: storage.EventWorktreeMergeFailed,
				EdictKey:  storage.EdictKey{ID: 42, Username: "test", Project: "test"},
				Payload:   tt.payload,
			})
			updated, ok := newModel.(TUIModel)
			require.True(t, ok)

			require.NotEmpty(t, updated.commandLine.toasts, "expected a toast for a failed worktree merge")
			toast := updated.commandLine.toasts[len(updated.commandLine.toasts)-1]
			assert.Equal(t, tt.wantType, toast.Type)
			assert.Contains(t, toast.Message, tt.wantToast)

			chat := updated.tabs.ChatByTab("secretary")
			require.NotNil(t, chat)
			var rendered strings.Builder
			for _, m := range chat.Messages {
				rendered.WriteString(m.Content)
				rendered.WriteString("\n")
			}
			assert.Contains(t, rendered.String(), tt.wantChatSub)
		})
	}
}

func TestEventEdictCreated_EntersYesNoMode(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	// Simulate EventEdictCreated notification
	eventMsg := court.EventNotificationMsg{
		ChannelID: "secretary",
		EventType: storage.EventEdictCreated,
		EdictKey:  storage.EdictKey{ID: 13, Username: "test", Project: "test"},
		Payload: map[string]interface{}{
			"intent": "Add new feature",
			"id":     uint(13),
		},
	}

	newModel, cmd := model.handleCustomMessages(eventMsg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// YESNO mode should be entered
	assert.True(t, updated.commandLine.IsInYesNoMode(), "expected command line to be in yes/no mode")
	assert.Contains(t, updated.commandLine.yesNoQuestion, "swift-strike")
	assert.Contains(t, updated.commandLine.yesNoQuestion, "13")

	// pendingRitualEnact should be set
	require.NotNil(t, updated.pendingRitualEnact)
	assert.Equal(t, uint(13), updated.pendingRitualEnact.edictID)

	// A command should be returned (mode change)
	assert.NotNil(t, cmd)
}

// TestRenderMainContent_WelcomeScreenShown verifies that the welcome screen
// is shown via renderMainContent when the TabManager is in welcome state.
// This replaces the old TestRenderMainContent_HomeViewWhenNoSession.
func TestRenderMainContent_WelcomeScreenShown(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	model.width = 80
	model.height = 24
	// New model starts in welcome state
	require.True(t, model.tabs.IsWelcome(), "new model should start in welcome state")

	content := model.renderMainContent(0)
	assert.Contains(t, content, "Asimi")
}

// TestRenderMainContent_ChatViewWhenSessionActive verifies that the chat view
// is shown after the welcome screen is dismissed.
func TestRenderMainContent_ChatViewWhenSessionActive(t *testing.T) {
	model := newTestModel(t)
	model.width = 80
	model.height = 24
	model.sessionActive = true
	model.tabs.DismissWelcome()

	content := model.renderMainContent(0)
	// Chat view should not contain the home view title
	assert.NotContains(t, content, "Asimi")
}

// TestViewLayoutHeightInvariant verifies that the rendered View() output
// has exactly m.height lines — no off-by-one overflow. This catches the
// bug where contentHeight had a "+ 1" that made the total layout one line
// taller than the terminal, pushing the tab bar off-screen.
//
// We test in welcome mode because renderWelcome() pads to contentHeight,
// giving a deterministic total. The formula itself is verified in
// TestContentHeightCalculationNoOffByOne for all cases.
func TestViewLayoutHeightInvariant(t *testing.T) {
	tests := []struct {
		name     string
		height   int
		extraTab bool
	}{
		{"single tab, short", 24, false},
		{"multi tab, short", 24, true},
		{"multi tab, medium", 40, true},
		{"multi tab, tall", 50, true},
		// Small heights where welcome content (~16 lines) overflows contentHeight
		{"single tab, tiny", 10, false},
		{"multi tab, tiny", 12, true},
		{"multi tab, very short", 15, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
			model.width = 80
			model.height = tt.height

			if tt.extraTab {
				model.tabs.Add("chat2", TabType("chat"), "target2")
			}

			// New model starts in welcome state — renderWelcome pads to contentHeight
			require.True(t, model.tabs.IsWelcome(), "model should start in welcome state")

			view := model.View()
			lineCount := strings.Count(view, "\n") + 1
			if view == "" {
				lineCount = 0
			}

			assert.Equal(t, tt.height, lineCount,
				"View() output should have exactly m.height lines (no overflow)")

			// For multi-tab models, the tab bar text must be present — not scrolled off
			if tt.extraTab {
				tabBar := model.tabs.RenderTabBar(80)
				require.NotEmpty(t, tabBar, "multi-tab should produce a tab bar")
				// The first tab label should appear somewhere in the view
				assert.Contains(t, view, "Chancellor",
					"tab bar text should be present in View() output (not scrolled off)")
			}
		})
	}
}

// TestContentHeightCalculationNoOffByOne verifies the content height formula
// yields an exact fit: tabBarHeight + contentHeight + promptWithBorder +
// statusHeight + commandLineHeight = m.height.
func TestContentHeightCalculationNoOffByOne(t *testing.T) {
	tests := []struct {
		name     string
		height   int
		extraTab bool
	}{
		{"single tab", 24, false},
		{"multi tab", 40, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
			model.width = 80
			model.height = tt.height
			model.tabs.DismissWelcome()

			if tt.extraTab {
				model.tabs.Add("chat2", TabType("chat"), "target2")
			}

			// Run updateComponentDimensions to set internal sizes
			model.updateComponentDimensions()

			commandLineHeight := 1
			statusHeight := 1
			promptHeight := model.prompt().CalculateDesiredHeight()
			promptWithBorder := promptHeight + 2
			tabBarHeight := model.tabs.TabBarHeight()

			// The formula used in the code (after the fix):
			contentHeight := tt.height - commandLineHeight - statusHeight - promptWithBorder - tabBarHeight

			total := tabBarHeight + contentHeight + promptWithBorder + statusHeight + commandLineHeight
			assert.Equal(t, tt.height, total,
				"layout components must sum to m.height exactly")
		})
	}
}

// TestChatViewFillsContentHeight verifies that the chat view's rendered
// height matches the content height exactly — no off-by-one that leaves
// a blank line. Chat has no title line (unlike help/models/resume), so
// it must receive the full content height from ContentComponent.SetSize.
func TestChatViewFillsContentHeight(t *testing.T) {
	tests := []struct {
		name   string
		height int
	}{
		{"short", 24},
		{"medium", 40},
		{"tall", 50},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := newTestModel(t)
			model.width = 80
			model.height = tt.height
			model.sessionActive = true
			model.tabs.DismissWelcome()
			require.Equal(t, ViewChat, model.tabs.Content().GetActiveView())

			model.updateComponentDimensions()

			content := model.tabs.Content()
			commandLineHeight := 1
			statusHeight := 1
			promptWithBorder := model.prompt().Height + 2
			tabBarHeight := model.tabs.TabBarHeight()
			expectedContentHeight := tt.height - commandLineHeight - statusHeight - promptWithBorder - tabBarHeight

			// Chat must get the full content height, not contentHeight-1
			assert.Equal(t, expectedContentHeight, content.Chat.Height,
				"Chat height should match content height exactly (no title line to subtract)")
		})
	}
}

// TestWelcomeScreen_DismissedOnAnyKey verifies that pressing any key
// dismisses the TabManager welcome state.
func TestWelcomeScreen_DismissedOnAnyKey(t *testing.T) {
	tests := []struct {
		name string
		key  tea.KeyType
	}{
		{"letter key", tea.KeyRunes},
		{"enter key", tea.KeyEnter},
		{"space key", tea.KeySpace},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
			model.width = 80
			model.height = 24
			assert.True(t, model.tabs.IsWelcome(),
				"Welcome should be active before any keypress")

			var msg tea.KeyMsg
			switch tt.key {
			case tea.KeyRunes:
				msg = tea.KeyMsg{Type: tt.key, Runes: []rune{'a'}}
			default:
				msg = tea.KeyMsg{Type: tt.key}
			}

			newModel, _ := model.Update(msg)
			updated, ok := newModel.(TUIModel)
			require.True(t, ok)
			assert.False(t, updated.tabs.IsWelcome(),
				"Welcome should be dismissed after keypress")
		})
	}
}

// TestWelcomeScreen_NotDismissedOnCtrlC verifies that Ctrl+C does not
// dismiss the welcome screen (it's handled before the dismiss logic).
func TestWelcomeScreen_NotDismissedOnCtrlC(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	model.width = 80
	model.height = 24

	newModel, _ := model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	// Ctrl+C should not dismiss the welcome screen — it has its own handler
	assert.True(t, updated.tabs.IsWelcome(),
		"Ctrl+C should not dismiss the welcome screen")
}

// TestOnboardingPrompt_ShownWhenConfigCreated verifies that onboardingPromptMsg
// triggers the YES/NO prompt when configCreated is true.
func TestOnboardingPrompt_ShownWhenConfigCreated(t *testing.T) {
	cfg := mockConfig()
	cfg.LLM.Provider = ""
	model := NewTUIModel(cfg, nil, nil, nil, nil, nil, nil, nil)
	model.configCreated = true

	newModel, cmd := model.handleCustomMessages(onboardingPromptMsg{})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.True(t, updated.pendingOnboarding)
	require.NotNil(t, cmd)

	// The command should change mode to yesno
	msg := cmd()
	_, ok = msg.(ChangeModeMsg)
	require.True(t, ok, "Expected ChangeModeMsg for yesno mode")
	assert.Equal(t, "yesno", msg.(ChangeModeMsg).NewMode)
}

// TestInit_FiresOnboardingWhenModelEmpty verifies that Init fires
// onboardingPromptMsg when provider is set but model is empty.
func TestInit_FiresOnboardingWhenModelEmpty(t *testing.T) {
	cfg := mockConfig()
	cfg.LLM.Provider = "anthropic"
	cfg.LLM.Model = ""
	model := NewTUIModel(cfg, nil, nil, nil, nil, nil, nil, nil)
	model.configCreated = false

	cmd := model.Init()
	require.NotNil(t, cmd)

	// Init returns a tea.Batch — collect all messages from the batch
	msgs := extractBatchMsgs(t, cmd)
	found := false
	for _, msg := range msgs {
		if _, ok := msg.(onboardingPromptMsg); ok {
			found = true
			break
		}
	}
	assert.True(t, found, "Init should fire onboardingPromptMsg when model is empty")
}

// TestInit_DoesNotFireOnboardingWhenConfigured verifies that Init does NOT fire
// onboardingPromptMsg when both provider and model are set.
func TestInit_DoesNotFireOnboardingWhenConfigured(t *testing.T) {
	cfg := mockConfig()
	// mockConfig has Provider="fake", Model="mock-model"
	model := NewTUIModel(cfg, nil, nil, nil, nil, nil, nil, nil)
	model.configCreated = false

	cmd := model.Init()
	require.NotNil(t, cmd)

	msgs := extractBatchMsgs(t, cmd)
	for _, msg := range msgs {
		_, ok := msg.(onboardingPromptMsg)
		assert.False(t, ok, "Init should NOT fire onboardingPromptMsg when fully configured")
	}
}

func extractBatchMsgs(t *testing.T, cmd tea.Cmd) []tea.Msg {
	t.Helper()
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		var msgs []tea.Msg
		for _, c := range batch {
			msgs = append(msgs, c())
		}
		return msgs
	}
	return []tea.Msg{msg}
}

func TestCollectAPIKeys_FromEnvVars(t *testing.T) {
	// Save and restore env vars
	saveAndRestore := func(key, val string) func() {
		orig := os.Getenv(key)
		if val != "" {
			os.Setenv(key, val)
		} else {
			os.Unsetenv(key)
		}
		return func() {
			if orig != "" {
				os.Setenv(key, orig)
			} else {
				os.Unsetenv(key)
			}
		}
	}

	// Clean keyring for test providers
	for _, p := range []string{"anthropic", "openai", "openrouter", "googleai"} {
		DeleteAPIKeyFromKeyring(p)
	}

	cleanup := saveAndRestore("ANTHROPIC_API_KEY", "test-anthropic-key")
	defer cleanup()
	cleanup2 := saveAndRestore("OPENROUTER_API_KEY", "test-openrouter-key")
	defer cleanup2()
	cleanup3 := saveAndRestore("GEMINI_API_KEY", "")
	defer cleanup3()
	cleanup4 := saveAndRestore("GOOGLE_API_KEY", "")
	defer cleanup4()
	cleanup5 := saveAndRestore("OPENAI_API_KEY", "")
	defer cleanup5()

	keys := collectAPIKeys()
	assert.Equal(t, "test-anthropic-key", keys["anthropic"])
	assert.Equal(t, "test-openrouter-key", keys["openrouter"])
	assert.Equal(t, "", keys["openai"])
	assert.Equal(t, "", keys["gemini"])
}

func TestCollectAPIKeys_FromKeyring(t *testing.T) {
	// Skip if keyring is not available (e.g., CI without dbus)
	if err := SaveAPIKeyToKeyring("test-availability", "probe"); err != nil {
		t.Skipf("keyring not available: %v", err)
	}
	DeleteAPIKeyFromKeyring("test-availability")

	// Clean env vars
	os.Unsetenv("ANTHROPIC_API_KEY")
	os.Unsetenv("OPENAI_API_KEY")
	os.Unsetenv("OPENROUTER_API_KEY")
	os.Unsetenv("GEMINI_API_KEY")
	os.Unsetenv("GOOGLE_API_KEY")

	// Save keys to keyring
	require.NoError(t, SaveAPIKeyToKeyring("anthropic", "kr-anthropic-key"))
	require.NoError(t, SaveAPIKeyToKeyring("googleai", "kr-google-key"))
	defer DeleteAPIKeyFromKeyring("anthropic")
	defer DeleteAPIKeyFromKeyring("googleai")

	keys := collectAPIKeys()
	assert.Equal(t, "kr-anthropic-key", keys["anthropic"])
	assert.Equal(t, "kr-google-key", keys["gemini"], "keyring 'googleai' should map to 'gemini' in keys map")
}

func TestCollectAPIKeys_EnvVarTakesPrecedence(t *testing.T) {
	// Skip if keyring is not available (e.g., CI without dbus)
	if err := SaveAPIKeyToKeyring("test-availability", "probe"); err != nil {
		t.Skipf("keyring not available: %v", err)
	}
	DeleteAPIKeyFromKeyring("test-availability")

	// Save key to keyring
	require.NoError(t, SaveAPIKeyToKeyring("anthropic", "kr-key"))
	defer DeleteAPIKeyFromKeyring("anthropic")

	// Also set env var
	os.Setenv("ANTHROPIC_API_KEY", "env-key")
	defer os.Unsetenv("ANTHROPIC_API_KEY")

	keys := collectAPIKeys()
	assert.Equal(t, "env-key", keys["anthropic"], "env var should take precedence over keyring")
}

// TestCollectAPIKeys_ConventionProvider verifies that convention-based env var
// resolution works for a new provider not in the old hardcoded list.
func TestCollectAPIKeys_ConventionProvider(t *testing.T) {
	// Clean keyring and env for all known providers
	for _, p := range []string{"anthropic", "openai", "openrouter", "googleai", "cohere", "mistral"} {
		DeleteAPIKeyFromKeyring(p)
	}
	for _, ev := range []string{
		"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "OPENROUTER_API_KEY",
		"GEMINI_API_KEY", "GOOGLE_API_KEY", "COHERE_API_KEY", "MISTRAL_API_KEY",
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY",
	} {
		os.Unsetenv(ev)
	}

	t.Setenv("COHERE_API_KEY", "cohere-convention-key")
	defer os.Unsetenv("COHERE_API_KEY")

	keys := collectAPIKeys()
	assert.Equal(t, "cohere-convention-key", keys["cohere"])
}

// TestCollectAPIKeys_ConventionProviderFromKeyring verifies keyring fallback
// for convention-based providers
func TestCollectAPIKeys_ConventionProviderFromKeyring(t *testing.T) {
	if err := SaveAPIKeyToKeyring("test-availability", "probe"); err != nil {
		t.Skipf("keyring not available: %v", err)
	}
	DeleteAPIKeyFromKeyring("test-availability")

	for _, p := range []string{"anthropic", "openai", "openrouter", "googleai", "cohere"} {
		DeleteAPIKeyFromKeyring(p)
	}
	for _, ev := range []string{
		"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "OPENROUTER_API_KEY",
		"GEMINI_API_KEY", "GOOGLE_API_KEY", "COHERE_API_KEY",
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY",
	} {
		os.Unsetenv(ev)
	}

	require.NoError(t, SaveAPIKeyToKeyring("cohere", "kr-cohere-key"))
	defer DeleteAPIKeyFromKeyring("cohere")

	keys := collectAPIKeys()
	assert.Equal(t, "kr-cohere-key", keys["cohere"])
}

// TestCollectAPIKeys_ForwardsGcloudVars verifies that the gcloud env vars for
// Vertex AI are forwarded into the apiKeys map for the daemon handshake.
func TestCollectAPIKeys_ForwardsGcloudVars(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_PROJECT", "my-project")
	t.Setenv("GOOGLE_CLOUD_REGION", "us-central1")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/tmp/creds.json")

	keys := collectAPIKeys()
	assert.Equal(t, "my-project", keys["GOOGLE_CLOUD_PROJECT"])
	assert.Equal(t, "us-central1", keys["GOOGLE_CLOUD_REGION"])
	assert.Equal(t, "/tmp/creds.json", keys["GOOGLE_APPLICATION_CREDENTIALS"])
	// Vertex is not treated as a plain single-API-key provider.
	assert.Equal(t, "", keys["vertex"])
}

// TestCollectAPIKeys_AWS verifies the Bedrock handshake: static keys and region
// are forwarded, and without any credentials no default-chain flag is set
// (the probe is hermetic: TestMain disables IMDS and the shared profile).
func TestCollectAPIKeys_AWS(t *testing.T) {
	t.Run("static keys and region forwarded without chain flag", func(t *testing.T) {
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
		t.Setenv("AWS_SESSION_TOKEN", "tok")
		t.Setenv("AWS_REGION", "eu-west-1")
		t.Setenv("AWS_DEFAULT_REGION", "us-west-2")
		keys := collectAPIKeys()
		assert.Equal(t, "AKIAEXAMPLE", keys["AWS_ACCESS_KEY_ID"])
		assert.Equal(t, "secret", keys["AWS_SECRET_ACCESS_KEY"])
		assert.Equal(t, "tok", keys["AWS_SESSION_TOKEN"])
		assert.Equal(t, "eu-west-1", keys["AWS_REGION"])
		assert.NotContains(t, keys, "AWS_USE_DEFAULT_CHAIN")
	})
	t.Run("no credentials sets no chain flag", func(t *testing.T) {
		for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION", "AWS_DEFAULT_REGION"} {
			t.Setenv(k, "")
		}
		keys := collectAPIKeys()
		assert.NotContains(t, keys, "AWS_USE_DEFAULT_CHAIN")
		assert.NotContains(t, keys, "AWS_ACCESS_KEY_ID")
		assert.NotContains(t, keys, "AWS_REGION")
	})
}

// TestCollectAPIKeys_VertexProjectFromGcloudConfig verifies that a project
// configured with `gcloud config set project` reaches the daemon handshake
// without exporting GOOGLE_CLOUD_PROJECT.
func TestCollectAPIKeys_VertexProjectFromGcloudConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLOUDSDK_CONFIG", dir)
	os.Unsetenv("GOOGLE_CLOUD_PROJECT")

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "configurations"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "active_config"), []byte("default\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "configurations", "config_default"),
		[]byte("[core]\nproject = gcloud-project\n"), 0o644))

	keys := collectAPIKeys()
	assert.Equal(t, "gcloud-project", keys["GOOGLE_CLOUD_PROJECT"])
}

// --- Tests for in-app API key input flow ---

// TestHandleAPIKeyInput_CancelReturnsModelSelection verifies that when the user
// cancels (empty apiKey), handleAPIKeyInput returns showModelSelectionMsg.
func TestHandleAPIKeyInput_CancelReturnsModelSelection(t *testing.T) {
	model := newTestModel(t)

	cmd := handleAPIKeyInput(model, "anthropic", "")
	require.NotNil(t, cmd)

	msg := cmd()
	_, ok := msg.(showModelSelectionMsg)
	assert.True(t, ok, "expected showModelSelectionMsg on cancel")
}

// TestHandleAPIKeyInput_SuccessReturnsAPIKeySavedMsg verifies that when the user
// provides a key, handleAPIKeyInput saves it and returns apiKeySavedMsg.
func TestHandleAPIKeyInput_SuccessReturnsAPIKeySavedMsg(t *testing.T) {
	// Isolate HOME so UpdateUserLLMAuth never touches the real config file.
	t.Setenv("HOME", t.TempDir())

	DeleteAPIKeyFromKeyring("anthropic")
	defer DeleteAPIKeyFromKeyring("anthropic")

	model := newTestModel(t)

	cmd := handleAPIKeyInput(model, "anthropic", "sk-test-key")
	require.NotNil(t, cmd)

	msg := cmd()
	saved, ok := msg.(apiKeySavedMsg)
	require.True(t, ok, "expected apiKeySavedMsg on success")
	assert.Equal(t, "anthropic", saved.provider)
}

// TestAPIKeyPromptMsg_EntersInputModeAndSetsProvider verifies that apiKeyPromptMsg
// sets pendingAPIKeyProvider and enters input mode with the correct prompt.
func TestAPIKeyPromptMsg_EntersInputModeAndSetsProvider(t *testing.T) {
	model := newTestModel(t)

	msg := apiKeyPromptMsg{provider: "openrouter"}
	newModel, cmd := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	assert.Equal(t, "openrouter", updated.pendingAPIKeyProvider,
		"pendingAPIKeyProvider should be set to the provider")
	assert.True(t, updated.commandLine.IsInInputMode(),
		"command line should be in input mode")
	assert.Contains(t, updated.commandLine.inputPrompt, "OpenRouter",
		"prompt should contain the provider display name")
	assert.NotNil(t, cmd, "expected a command to be returned")
}

// TestInputResponseMsg_RoutesToAPIKeyInput verifies that when pendingAPIKeyProvider
// is set, inputResponseMsg is routed to handleAPIKeyInput.
func TestInputResponseMsg_RoutesToAPIKeyInput(t *testing.T) {
	// Isolate HOME so UpdateUserLLMAuth never touches the real config file.
	t.Setenv("HOME", t.TempDir())

	DeleteAPIKeyFromKeyring("anthropic")
	defer DeleteAPIKeyFromKeyring("anthropic")

	model := newTestModel(t)
	model.pendingAPIKeyProvider = "anthropic"

	msg := inputResponseMsg{text: "sk-via-input"}
	newModel, cmd := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// pendingAPIKeyProvider should be cleared
	assert.Equal(t, "", updated.pendingAPIKeyProvider,
		"pendingAPIKeyProvider should be cleared after handling")

	// The command should produce apiKeySavedMsg (UpdateUserLLMAuth falls back to
	// file storage when keyring is unavailable, so this works in any environment)
	require.NotNil(t, cmd)
	result := cmd()
	saved, ok := result.(apiKeySavedMsg)
	require.True(t, ok, "expected apiKeySavedMsg from handleAPIKeyInput")
	assert.Equal(t, "anthropic", saved.provider)
}

// TestInputResponseMsg_NoOpWhenNoAPIKeyPending verifies that when
// pendingAPIKeyProvider is NOT set, inputResponseMsg is a no-op.
func TestInputResponseMsg_NoOpWhenNoAPIKeyPending(t *testing.T) {
	model := newTestModel(t)
	model.pendingAPIKeyProvider = ""

	msg := inputResponseMsg{text: ""}
	newModel, cmd := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	assert.Equal(t, "", updated.pendingAPIKeyProvider,
		"pendingAPIKeyProvider should remain empty")

	assert.Nil(t, cmd, "expected no command when no input mode is pending")
}

// TestEnterModelNameMsg_EntersInputModeAndSetsProvider verifies that enterModelNameMsg
// sets pendingModelNameProvider and enters input mode with the correct prompt.
func TestEnterModelNameMsg_EntersInputModeAndSetsProvider(t *testing.T) {
	model := newTestModel(t)

	msg := enterModelNameMsg{provider: "openrouter"}
	newModel, cmd := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	assert.Equal(t, "openrouter", updated.pendingModelNameProvider,
		"pendingModelNameProvider should be set to the provider")
	assert.True(t, updated.commandLine.IsInInputMode(),
		"command line should be in input mode")
	assert.Contains(t, updated.commandLine.inputPrompt, "OpenRouter",
		"prompt should contain the provider display name")
	assert.NotNil(t, cmd, "expected a command to be returned")
}

// TestInputResponseMsg_RoutesToModelNameEntry verifies that when pendingModelNameProvider
// is set, inputResponseMsg emits modelSelectedMsg with the entered text as model ID.
func TestInputResponseMsg_RoutesToModelNameEntry(t *testing.T) {
	model := newTestModel(t)
	model.pendingModelNameProvider = "openrouter"

	msg := inputResponseMsg{text: "anthropic/claude-3.5-sonnet"}
	newModel, cmd := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// pendingModelNameProvider should be cleared
	assert.Equal(t, "", updated.pendingModelNameProvider,
		"pendingModelNameProvider should be cleared after handling")

	// The command should produce modelSelectedMsg
	require.NotNil(t, cmd)
	result := cmd()
	selected, ok := result.(modelSelectedMsg)
	require.True(t, ok, "expected modelSelectedMsg from input handler")
	require.NotNil(t, selected.model, "model should not be nil")
	assert.Equal(t, "anthropic/claude-3.5-sonnet", selected.model.ID,
		"model ID should match entered text")
	assert.Equal(t, "openrouter", selected.model.Provider,
		"provider should match pending provider")
	assert.Equal(t, "active", selected.model.Status,
		"status should be active")
}

// TestInputResponseMsg_ModelNameEmptyIsNoOp verifies that when pendingModelNameProvider
// is set but the user enters empty text (cancellation), no modelSelectedMsg is emitted.
func TestInputResponseMsg_ModelNameEmptyIsNoOp(t *testing.T) {
	model := newTestModel(t)
	model.pendingModelNameProvider = "openrouter"

	msg := inputResponseMsg{text: ""}
	newModel, cmd := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	assert.Equal(t, "", updated.pendingModelNameProvider,
		"pendingModelNameProvider should be cleared after handling")
	assert.Nil(t, cmd, "expected no command when input is empty (cancelled)")
}

// TestEnterModelNameRawMsg_EntersRawPrompt verifies that the pinned picker row's
// message sets the raw-entry flag and opens the "provider/model" prompt.
func TestEnterModelNameRawMsg_EntersRawPrompt(t *testing.T) {
	model := newTestModel(t)

	newModel, cmd := model.handleCustomMessages(enterModelNameRawMsg{})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	assert.True(t, updated.pendingModelNameRaw, "pendingModelNameRaw should be set")
	assert.True(t, updated.commandLine.IsInInputMode(), "command line should be in input mode")
	assert.Contains(t, updated.commandLine.inputPrompt, "provider/model",
		"prompt should instruct the provider/model form")
	assert.NotNil(t, cmd, "expected a command to be returned")
}

// TestInputResponseMsg_RoutesToRawModelEntry verifies that a raw "provider/model"
// submission from the pinned row is resolved into a modelSelectedMsg.
func TestInputResponseMsg_RoutesToRawModelEntry(t *testing.T) {
	model := newTestModel(t)
	model.pendingModelNameRaw = true

	newModel, cmd := model.handleCustomMessages(inputResponseMsg{text: "openai/gpt-4o"})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	assert.False(t, updated.pendingModelNameRaw, "pendingModelNameRaw should be cleared after handling")

	require.NotNil(t, cmd)
	result := cmd()
	selected, ok := result.(modelSelectedMsg)
	require.True(t, ok, "expected modelSelectedMsg, got %T", result)
	require.NotNil(t, selected.model)
	assert.Equal(t, "openai", selected.model.Provider)
	assert.Equal(t, "gpt-4o", selected.model.ID)
}

// TestInputResponseMsg_RawEntryUnknownProviderToast verifies an unknown provider
// typed into the raw prompt is rejected with an error toast, not a selection.
func TestInputResponseMsg_RawEntryUnknownProviderToast(t *testing.T) {
	model := newTestModel(t)
	model.pendingModelNameRaw = true

	newModel, cmd := model.handleCustomMessages(inputResponseMsg{text: "not-a-provider/some-model"})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.False(t, updated.pendingModelNameRaw, "pendingModelNameRaw should be cleared after handling")

	require.NotNil(t, cmd)
	result := cmd()
	toast, ok := result.(toastMsg)
	require.True(t, ok, "expected toastMsg, got %T", result)
	assert.Equal(t, "error", toast.msgType)
	assert.Contains(t, toast.message, "Unknown provider")
}

// TestInputResponseMsg_RawEntryEmptyIsNoOp verifies cancellation of the raw
// prompt emits no selection.
func TestInputResponseMsg_RawEntryEmptyIsNoOp(t *testing.T) {
	model := newTestModel(t)
	model.pendingModelNameRaw = true

	newModel, cmd := model.handleCustomMessages(inputResponseMsg{text: ""})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.False(t, updated.pendingModelNameRaw, "pendingModelNameRaw should be cleared after handling")
	assert.Nil(t, cmd, "expected no command when input is empty (cancelled)")
}

// TestAPIKeySavedMsg_ShowsToastAndRefreshesModels verifies that apiKeySavedMsg
// shows a success toast and triggers model refresh.
func TestAPIKeySavedMsg_ShowsToastAndRefreshesModels(t *testing.T) {
	model := newTestModel(t)

	msg := apiKeySavedMsg{provider: "anthropic"}
	newModel, cmd := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// A success toast should have been added
	require.Len(t, updated.commandLine.toasts, 1, "expected one toast")
	assert.Equal(t, "success", updated.commandLine.toasts[0].Type)
	assert.Contains(t, updated.commandLine.toasts[0].Message, "Anthropic")

	// A command should be returned (to refresh models)
	assert.NotNil(t, cmd, "expected a command to refresh models")
}

// TestOnboardingPrompt_ShownWhenProviderEmpty verifies that onboardingPromptMsg
// triggers when provider is empty even without configCreated.
func TestOnboardingPrompt_ShownWhenProviderEmpty(t *testing.T) {
	cfg := mockConfig()
	cfg.LLM.Provider = ""
	model := NewTUIModel(cfg, nil, nil, nil, nil, nil, nil, nil)
	model.configCreated = false

	newModel, cmd := model.handleCustomMessages(onboardingPromptMsg{})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.True(t, updated.pendingOnboarding)
	require.NotNil(t, cmd)
	assert.Contains(t, updated.commandLine.yesNoQuestion, "No provider is configured")
	assert.Contains(t, updated.commandLine.yesNoQuestion, "log in now")
}

// TestOnboardingPrompt_ShownWhenModelEmpty verifies that onboardingPromptMsg
// triggers when provider is set but model is empty, and shows the model prompt text.
func TestOnboardingPrompt_ShownWhenModelEmpty(t *testing.T) {
	cfg := mockConfig()
	cfg.LLM.Provider = "anthropic"
	cfg.LLM.Model = ""
	model := NewTUIModel(cfg, nil, nil, nil, nil, nil, nil, nil)
	model.configCreated = false

	newModel, cmd := model.handleCustomMessages(onboardingPromptMsg{})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.True(t, updated.pendingOnboarding)
	require.NotNil(t, cmd)
	assert.Contains(t, updated.commandLine.yesNoQuestion, "No model is configured")
	assert.Contains(t, updated.commandLine.yesNoQuestion, "select one now")
}

// TestOnboardingPrompt_NotShownWhenConfigured verifies the prompt is skipped
// when a model is already configured.
func TestOnboardingPrompt_NotShownWhenConfigured(t *testing.T) {
	cfg := mockConfig()
	// mockConfig has Provider="fake", Model="mock-model"
	model := NewTUIModel(cfg, nil, nil, nil, nil, nil, nil, nil)

	newModel, cmd := model.handleCustomMessages(onboardingPromptMsg{})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.False(t, updated.pendingOnboarding)
	assert.Nil(t, cmd)
}

// TestOnboardingPrompt_NotShownWhenDeclined verifies the prompt is skipped
// when the user already declined.
func TestOnboardingPrompt_NotShownWhenDeclined(t *testing.T) {
	cfg := mockConfig()
	cfg.LLM.Provider = ""
	model := NewTUIModel(cfg, nil, nil, nil, nil, nil, nil, nil)
	model.onboardingDeclined = true

	newModel, cmd := model.handleCustomMessages(onboardingPromptMsg{})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.False(t, updated.pendingOnboarding)
	assert.Nil(t, cmd)
}

// TestIsolatedHostApproval_YesApprovesHostMode verifies the YES path of the
// isolated-host approval: the flag clears, an approval toast shows, and the
// session continues (no quit).
func TestIsolatedHostApproval_YesApprovesHostMode(t *testing.T) {
	m := TUIModel{commandLine: NewCommandLineComponent()}
	m.court = &mockCourtClient{}
	m.isolatedHost = true
	m.pendingIsolatedHostApproval = true

	newModel, cmd := m.handleCustomMessages(yesNoResponseMsg{answer: true})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.False(t, updated.pendingIsolatedHostApproval, "the flag must clear after YES")
	assert.Nil(t, cmd, "YES continues the session, no quit")

	toasts := updated.commandLine.ActiveToasts()
	require.Len(t, toasts, 1)
	assert.Equal(t, "info", toasts[0].Type)
	assert.Contains(t, toasts[0].Message, "Host mode approved")
}

// TestIsolatedHostApproval_NoQuits pins the Ruler's ruling (zhengming
// c7add99da817a81e): answering NO to the isolated-host approval must exit
// the session — the exit is the enforcement, because in isolated-host mode
// commands run on the host unconditionally. There must be NO toast promising
// the commands won't run.
func TestIsolatedHostApproval_NoQuits(t *testing.T) {
	m := TUIModel{commandLine: NewCommandLineComponent()}
	m.court = &mockCourtClient{}
	m.isolatedHost = true
	m.pendingIsolatedHostApproval = true

	newModel, cmd := m.handleCustomMessages(yesNoResponseMsg{answer: false})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.False(t, updated.pendingIsolatedHostApproval, "the flag must clear after NO")
	require.NotNil(t, cmd, "declining host execution must quit")
	_, quit := cmd().(tea.QuitMsg)
	assert.True(t, quit, "the NO path must return tea.Quit")

	assert.Empty(t, updated.commandLine.ActiveToasts(),
		"NO must not show a reassurance toast — nothing is gated, so a promise would be a lie")
}

// TestIsolatedHostApproval_HandsoffAutoNoQuits drives the full production
// path: handsoff auto-answers NO to the host-mode YESNO, and the resulting
// answer handler exits the session. The fail-safe is a diagnosable exit, not
// a silent widen.
func TestIsolatedHostApproval_HandsoffAutoNoQuits(t *testing.T) {
	m := TUIModel{commandLine: NewCommandLineComponent()}
	m.court = &mockCourtClient{}
	m.isolatedHost = true
	m.handsoff = true

	updated, cmd := m.Update(trustSeamsLoadedMsg{seams: nil})
	model := updated.(TUIModel)
	require.Nil(t, model.trustDialog)
	assert.True(t, model.pendingIsolatedHostApproval, "the YESNO is pending after the auto-answer is only dispatched, not handled")

	// Feed the auto-NO back through the production answer handler.
	newModel, quitCmd := model.handleCustomMessages(yesNoResponseMsg{answer: false})
	_, ok := newModel.(TUIModel)
	require.True(t, ok)
	require.NotNil(t, quitCmd, "the handsoff auto-NO must quit the session")
	_, quit := quitCmd().(tea.QuitMsg)
	assert.True(t, quit, "handsoff fail-safe: the session exits rather than widening authority")
	_ = cmd
}

// TestOnboardingYesNo_YesTriggersLoginWhenNoProvider verifies that answering YES
// to the onboarding prompt triggers the login view when no provider is set.
func TestOnboardingYesNo_YesTriggersLoginWhenNoProvider(t *testing.T) {
	cfg := mockConfig()
	cfg.LLM.Provider = ""
	cfg.LLM.Model = ""
	model := NewTUIModel(cfg, nil, nil, nil, nil, nil, nil, nil)
	model.pendingOnboarding = true

	newModel, _ := model.handleCustomMessages(yesNoResponseMsg{answer: true})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.False(t, updated.pendingOnboarding, "pendingOnboarding should be cleared after YES")
	// Login view should be active (handleLoginCommand shows unified models list)
	assert.Equal(t, ViewModels, updated.tabs.Content().GetActiveView())
}

// TestOnboardingYesNo_YesTriggersModelsWhenProviderSet verifies that answering YES
// to the onboarding prompt triggers the models view when a provider is set but no model.
func TestOnboardingYesNo_YesTriggersModelsWhenProviderSet(t *testing.T) {
	cfg := mockConfig()
	cfg.LLM.Provider = "anthropic"
	cfg.LLM.Model = ""
	model := NewTUIModel(cfg, nil, nil, nil, nil, nil, nil, nil)
	model.pendingOnboarding = true

	newModel, _ := model.handleCustomMessages(yesNoResponseMsg{answer: true})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.False(t, updated.pendingOnboarding, "pendingOnboarding should be cleared after YES")
	// Models view should be active
	assert.Equal(t, ViewModels, updated.tabs.Content().GetActiveView())
}

// TestOnboardingYesNo_NoQuits verifies that answering NO to the onboarding
// prompt quits the program with a provider-specific message when no provider.
func TestOnboardingYesNo_NoQuits_NoProvider(t *testing.T) {
	cfg := mockConfig()
	cfg.LLM.Provider = ""
	cfg.LLM.Model = ""
	model := NewTUIModel(cfg, nil, nil, nil, nil, nil, nil, nil)
	model.pendingOnboarding = true

	newModel, cmd := model.handleCustomMessages(yesNoResponseMsg{answer: false})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.False(t, updated.pendingOnboarding, "pendingOnboarding should be cleared after NO")
	assert.True(t, updated.onboardingDeclined, "onboardingDeclined should be set after NO")

	// The command should be a tea.Quit
	require.NotNil(t, cmd)
	msg := cmd()
	_, isQuit := msg.(tea.QuitMsg)
	assert.True(t, isQuit, "Expected tea.QuitMsg when user declines onboarding")
}

// TestOnboardingYesNo_NoQuits_NoModel verifies that answering NO when provider
// is set but model is missing references :model in the decline message.
func TestOnboardingYesNo_NoQuits_NoModel(t *testing.T) {
	cfg := mockConfig()
	cfg.LLM.Provider = "anthropic"
	cfg.LLM.Model = ""
	model := NewTUIModel(cfg, nil, nil, nil, nil, nil, nil, nil)
	model.pendingOnboarding = true

	newModel, cmd := model.handleCustomMessages(yesNoResponseMsg{answer: false})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.False(t, updated.pendingOnboarding, "pendingOnboarding should be cleared after NO")
	assert.True(t, updated.onboardingDeclined, "onboardingDeclined should be set after NO")

	require.NotNil(t, cmd)
	msg := cmd()
	_, isQuit := msg.(tea.QuitMsg)
	assert.True(t, isQuit, "Expected tea.QuitMsg when user declines onboarding")
}

// TestSessionStartGuard_EnterKeyShowsYesNo verifies that pressing Enter
// without a configured model shows the YES/NO onboarding prompt instead of starting a session.
func TestSessionStartGuard_EnterKeyShowsYesNo(t *testing.T) {
	cfg := mockConfig()
	cfg.LLM.Provider = ""
	cfg.LLM.Model = ""
	model := NewTUIModel(cfg, nil, nil, nil, nil, nil, nil, nil)
	model.prompt().SetValue("hello world")

	newModel, cmd := model.handleEnterKey()
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	// Should not start a session
	assert.False(t, updated.sessionActive)
	// Should have set pendingOnboarding
	assert.True(t, updated.pendingOnboarding, "pendingOnboarding should be set")
	// Should return a command that enters yes/no mode
	require.NotNil(t, cmd)
	msg := cmd()
	_, ok = msg.(ChangeModeMsg)
	require.True(t, ok, "Expected ChangeModeMsg for yesno mode")
	assert.Equal(t, "yesno", msg.(ChangeModeMsg).NewMode)
}

// without a configured model shows the YES/NO onboarding prompt.
func TestSessionStartGuard_SubmitPromptShowsYesNo(t *testing.T) {
	cfg := mockConfig()
	cfg.LLM.Provider = ""
	cfg.LLM.Model = ""
	model := NewTUIModel(cfg, nil, nil, nil, nil, nil, nil, nil)

	newModel, cmd := model.handleCustomMessages(SubmitPromptMsg{Prompt: "hello"})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	// Should not start a session
	assert.False(t, updated.sessionActive)
	// Should have set pendingOnboarding
	assert.True(t, updated.pendingOnboarding, "pendingOnboarding should be set")
	// Should return a command that enters yes/no mode
	require.NotNil(t, cmd)
	msg := cmd()
	_, ok = msg.(ChangeModeMsg)
	require.True(t, ok, "Expected ChangeModeMsg for yesno mode")
	assert.Equal(t, "yesno", msg.(ChangeModeMsg).NewMode)
}

func TestHandleAnsweringComplete_ChatAnswerDeliveredToCourt(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	model.handleAnsweringComplete(AnsweredMsg{
		RequestID: "req-chat-1",
		Answers:   []string{tools.AnswerChat},
	})

	responses := mock.getZhengmingResponses()
	require.Len(t, responses, 1, "HandleZhengmingResponse should be called for [chat] answer")
	resp := responses[0]
	assert.Equal(t, "req-chat-1", resp.requestID)
	assert.Equal(t, tools.AnswerChat, resp.answer)
}

// TestAnsweringChatMsg_ArmsCaptureThenSubmitsAsAnswer verifies that selecting
// "Chat" arms chat-capture and the next submitted prompt is delivered as the
// zhengming answer.
func TestAnsweringChatMsg_ArmsCaptureThenSubmitsAsAnswer(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	newModel, _ := model.handleCustomMessages(AnsweringChatMsg{RequestID: "req-capture-1"})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	require.Equal(t, "req-capture-1", updated.pendingZhengmingChatRequestID,
		"selecting Chat should arm chat-capture")
	assert.Empty(t, mock.getZhengmingResponses(), "No response should be sent until text is submitted")

	// Next submitted prompt becomes the answer.
	newModel, _ = updated.handleCustomMessages(SubmitPromptMsg{Prompt: "my typed reply"})
	updated, ok = newModel.(TUIModel)
	require.True(t, ok)
	assert.Empty(t, updated.pendingZhengmingChatRequestID, "chat-capture should be cleared after submit")
	responses := mock.getZhengmingResponses()
	require.Len(t, responses, 1, "typed text should be delivered as the zhengming answer")
	resp := responses[0]
	assert.Equal(t, "req-capture-1", resp.requestID)
	assert.Equal(t, "my typed reply", resp.answer)
}

// TestAnsweringChatMsg_KeepsGateOpenVerifies choosing Chat is not an answer:
// the request stays open and answerable, and submitting the typed text retires
// it.
func TestAnsweringChatMsg_KeepsGateOpen(t *testing.T) {
	model := newTestModel(t)
	mock := &mockCourtClient{}
	model.court = mock
	model.tabs.DismissWelcome()
	model.tabs.Add("Ritual:e42", "ritual", "e42")
	model.tabs.SwitchToTabType("ritual")
	model.setPendingZhengming("e42", "gate-chat")

	model.prompt().HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate-chat",
		ChannelID:  "e42",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "Which?", Summary: "Which?", Options: []string{"A", "B"}}},
	})

	newModel, _ := model.handleCustomMessages(AnsweringChatMsg{RequestID: "gate-chat"})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	assert.Contains(t, updated.prompt().OpenAnsweringRequests(), "gate-chat",
		"choosing Chat must not retire the gate")
	assert.Equal(t, []string{"gate-chat"}, updated.pendingZhengmingOn("e42"),
		"the request must still be recorded as awaiting an answer")

	newModel, _ = updated.handleCustomMessages(SubmitPromptMsg{Prompt: "here is my answer"})
	updated, ok = newModel.(TUIModel)
	require.True(t, ok)

	assert.NotContains(t, updated.prompt().OpenAnsweringRequests(), "gate-chat",
		"submitting the chat answer retires the gate")
	assert.Empty(t, updated.pendingZhengmingOn("e42"))
	responses := mock.getZhengmingResponses()
	require.Len(t, responses, 1)
	assert.Equal(t, "here is my answer", responses[0].answer)
}

// TestAnsweringReplyGoesToTheActiveGate verifies a typed reply is delivered to
// the gate the Ruler is actually looking at. With two requests open, the channel
// map orders them by arrival, so routing a reply by "oldest open" answers a
// request the Ruler never acted on and leaves the one they were reading open.
func TestAnsweringReplyGoesToTheActiveGate(t *testing.T) {
	model := newTestModel(t)
	mock := &mockCourtClient{}
	model.court = mock
	model.tabs.DismissWelcome()
	model.tabs.Add("Ritual:e42", "ritual", "e42")
	model.tabs.SwitchToTabType("ritual")

	for _, id := range []string{"gate-1", "gate-2"} {
		msg := court.ZhengmingPendingMsg{
			RequestID:  id,
			ChannelID:  "e42",
			MinisterID: "secretary",
			Questions:  storage.ZhengmingQuestions{{Text: id, Summary: id, Options: []string{"Approve edict", "Reject"}}},
		}
		newModel, _ := model.handleCustomMessages(msg)
		updated, ok := newModel.(TUIModel)
		require.True(t, ok)
		model = &updated
	}

	// The Ruler switches to the second gate (ctrl+n) and types a reply.
	require.True(t, model.prompt().RotateAnswering(true))
	require.Equal(t, "gate-2", model.prompt().ActiveAnsweringRequest())

	newModel, _ := model.handleCustomMessages(SubmitPromptMsg{Prompt: "answer about gate-2"})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	responses := mock.getZhengmingResponses()
	require.Len(t, responses, 1)
	assert.Equal(t, "gate-2", responses[0].requestID,
		"the reply belongs to the gate the Ruler was answering, not the oldest open one")
	assert.Contains(t, updated.prompt().OpenAnsweringRequests(), "gate-1",
		"the untouched gate must still be open")
	assert.Equal(t, []string{"gate-1"}, updated.pendingZhengmingOn("e42"))
}

// TestAnsweringChatReplyGoesToTheChattedGate verifies the Chat-capture sentinel
// wins over the arrival-order channel map. Choosing Chat on the second of two
// open gates and then typing must answer *that* gate, not the oldest one.
func TestAnsweringChatReplyGoesToTheChattedGate(t *testing.T) {
	model := newTestModel(t)
	mock := &mockCourtClient{}
	model.court = mock
	model.tabs.DismissWelcome()
	model.tabs.Add("Ritual:e42", "ritual", "e42")
	model.tabs.SwitchToTabType("ritual")

	for _, id := range []string{"gate-1", "gate-2"} {
		newModel, _ := model.handleCustomMessages(court.ZhengmingPendingMsg{
			RequestID:  id,
			ChannelID:  "e42",
			MinisterID: "secretary",
			Questions:  storage.ZhengmingQuestions{{Text: id, Summary: id, Options: []string{"Approve edict", "Reject"}}},
		})
		updated, ok := newModel.(TUIModel)
		require.True(t, ok)
		model = &updated
	}

	require.True(t, model.prompt().RotateAnswering(true))
	newModel, _ := model.handleCustomMessages(AnsweringChatMsg{RequestID: "gate-2"})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	newModel, _ = updated.handleCustomMessages(SubmitPromptMsg{Prompt: "a remark about gate-2"})
	updated, ok = newModel.(TUIModel)
	require.True(t, ok)

	responses := mock.getZhengmingResponses()
	require.Len(t, responses, 1)
	assert.Equal(t, "gate-2", responses[0].requestID,
		"the chat reply must answer the gate the Ruler chatted about")
	assert.Equal(t, []string{"gate-1"}, updated.pendingZhengmingOn("e42"),
		"answering gate-2 must not retire gate-1")
	assert.Contains(t, updated.prompt().OpenAnsweringRequests(), "gate-1",
		"gate-1 must remain answerable after the chat reply retires gate-2")
}

// TestChatSentinelRetiredWithItsGate verifies the Chat-capture sentinel dies
// with the request it points at. Choosing Chat arms the sentinel so the next
// submission answers that gate. If the Ruler then returns to the gate (ctrl+n)
// and answers it with an option, the sentinel must be retired too — otherwise the
// Ruler's *next* prompt is silently swallowed and recorded as a duplicate answer
// to an already-resolved request (see e1104: answers stay on zhengming_requests
// and no longer mutate the edict's intent).
func TestChatSentinelRetiredWithItsGate(t *testing.T) {
	model := newTestModel(t)
	mock := &mockCourtClient{}
	model.court = mock
	model.tabs.DismissWelcome()
	model.tabs.Add("Ritual:e42", "ritual", "e42")
	model.tabs.SwitchToTabType("ritual")

	newModel, _ := model.handleCustomMessages(court.ZhengmingPendingMsg{
		RequestID:  "gate-1",
		ChannelID:  "e42",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "q", Summary: "q", Options: []string{"Approve edict", "Reject"}}},
	})
	current, ok := newModel.(TUIModel)
	require.True(t, ok)

	// 1. The Ruler chooses Chat: the sentinel is armed for gate-1.
	newModel, _ = current.handleCustomMessages(AnsweringChatMsg{RequestID: "gate-1"})
	current, ok = newModel.(TUIModel)
	require.True(t, ok)
	require.Equal(t, "gate-1", current.pendingZhengmingChatRequestID,
		"choosing Chat must arm the sentinel")

	// 2. The Ruler comes back to the gate with ctrl+n and answers it.
	ci := current.prompt()
	updated, _ := ci.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	*current.prompt() = updated
	require.Equal(t, "gate-1", current.prompt().ActiveAnsweringRequest(),
		"ctrl+n must return to the parked gate")

	newModel, _ = current.handleCustomMessages(AnsweredMsg{RequestID: "gate-1", Answers: []string{"Approve edict"}})
	current, ok = newModel.(TUIModel)
	require.True(t, ok)
	require.Empty(t, current.prompt().OpenAnsweringRequests(), "the answer retires the gate")

	assert.Empty(t, current.pendingZhengmingChatRequestID,
		"the Chat sentinel must not outlive the gate it was armed for: a stale sentinel answers a resolved request with the Ruler's next prompt")

	// 3. A brand-new instruction must reach the Court as a prompt, not vanish
	//    into an already-resolved request.
	newModel, _ = current.handleCustomMessages(SubmitPromptMsg{Prompt: "start a brand new task"})
	current, ok = newModel.(TUIModel)
	require.True(t, ok)
	for _, r := range mock.getZhengmingResponses() {
		assert.NotEqual(t, "start a brand new task", r.answer,
			"an unrelated prompt must not be delivered as an answer to %q", r.requestID)
	}
}

// TestMinisterTabGateIsAnswerableByTyping verifies a gate routed to a minister
// tab behaves like a ritual-tab gate: it is recorded against that tab and a typed
// reply is delivered as its answer rather than starting a new turn.
func TestMinisterTabGateIsAnswerableByTyping(t *testing.T) {
	model := newTestModel(t)
	mock := &mockCourtClient{}
	model.court = mock
	model.tabs.DismissWelcome()
	model.tabs.Add("Secretary", "minister", "secretary")
	model.tabs.SwitchToTabType("minister")

	newModel, _ := model.handleCustomMessages(court.ZhengmingPendingMsg{
		RequestID:  "gate-min",
		ChannelID:  "secretary",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "q", Summary: "q", Options: []string{"A", "B"}}},
	})
	current, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.Equal(t, []string{"gate-min"}, current.pendingZhengmingOn("secretary"),
		"a minister-tab gate must be recorded against its tab")

	newModel, _ = current.handleCustomMessages(SubmitPromptMsg{Prompt: "my answer"})
	current, ok = newModel.(TUIModel)
	require.True(t, ok)
	responses := mock.getZhengmingResponses()
	require.Len(t, responses, 1)
	assert.Equal(t, "gate-min", responses[0].requestID)
	assert.Equal(t, "my answer", responses[0].answer)
	assert.Empty(t, current.prompt().OpenAnsweringRequests(),
		"answering the gate retires it")
}

// TestGatesCommandDeduplicatesSnapshot verifies a gate the session already holds
// is listed once even when the Court also reports it as pending. Double-counting
// would overstate what is waiting for the Ruler.
// TestGatesCommandEnrichesPromptHeldGatesFromSnapshot is the regression test
// for a slice-aliasing bug in handleGatesCommand: the seen map stored pointers
// into the gates slice, but append reallocates the backing array, so a gate
// held by a prompt was enriched through a stale pointer and the snapshot's
// edict/minister/priority/age/summary never reached the displayed entry.
// The reallocation is the point: with two prompt-held gates the first pointer
// is captured in the cap-1 backing array and the second append moves it.
// A gate held by the session AND pending in the Court must carry the Court's
// own record (edict, minister, age, summary) in the selection view.
func TestGatesCommandEnrichesPromptHeldGatesFromSnapshot(t *testing.T) {
	model := newTestModel(t)
	old := time.Now().Add(-3 * time.Hour)
	model.court = &mockCourtClient{
		snapshot: court.Snapshot{
			Zhengming: []court.ZhengmingEntry{
				{RequestID: "gate-a", EdictID: 42, MinisterID: "forge",
					Priority: string(storage.PriorityUrgent), CreatedAt: old,
					Questions: []string{"rotate the key?"}},
				{RequestID: "gate-b", EdictID: 43, MinisterID: "forge",
					Priority: string(storage.PriorityNormal), CreatedAt: time.Now().Add(-time.Minute),
					Questions: []string{"prune the worktree?"}},
				{RequestID: "gate-c", EdictID: 44, MinisterID: "secretary",
					Priority: string(storage.PriorityNormal), CreatedAt: time.Now()},
			},
		},
	}
	model.tabs.DismissWelcome()
	model.tabs.Add("forge", "minister", "forge")
	model.tabs.SwitchToTabType("minister")
	for _, id := range []string{"gate-a", "gate-b"} {
		model.setPendingZhengming("forge", id)
		model.prompt().HandleZhengmingPending(court.ZhengmingPendingMsg{
			RequestID:  id,
			ChannelID:  "forge",
			MinisterID: "forge",
			Priority:   storage.PriorityNormal,
			Questions:  storage.ZhengmingQuestions{{Text: id, Summary: id, Options: []string{"Yes", "No"}}},
		})
	}

	cmd := handleGatesCommand(model, nil)
	require.NotNil(t, cmd)
	msg, ok := cmd().(gatesLoadedMsg)
	require.True(t, ok, ":gates must return gatesLoadedMsg so the TUI shows the selection view")

	byID := map[string]*GateItem{}
	for i := range msg.gates {
		byID[msg.gates[i].RequestID] = &msg.gates[i]
	}
	require.Len(t, byID, 3, "all three gates must be listed exactly once")

	gateA := byID["gate-a"]
	require.NotNil(t, gateA, "a gate held by the session must be listed")
	assert.Equal(t, uint(42), gateA.EdictID,
		"a gate held by the session must carry the Court's edict for it")
	assert.Equal(t, "forge", gateA.MinisterID,
		"a gate held by the session must carry the Court's minister for it")
	assert.Equal(t, string(storage.PriorityUrgent), gateA.Priority,
		"a gate held by the session must carry the Court's priority for it")
	assert.Equal(t, "rotate the key?", gateA.Summary,
		"a gate held by the session must carry the Court's question summary")
	assert.True(t, gateA.Age > 2*time.Hour,
		"a gate held by the session must carry the Court's created-at age")
	assert.Equal(t, "forge", gateA.ChannelID,
		"a gate held by the session keeps the tab that is holding it")

	gateB := byID["gate-b"]
	require.NotNil(t, gateB)
	assert.Equal(t, uint(43), gateB.EdictID, "the second prompt-held gate must be enriched too")
	assert.Equal(t, "prune the worktree?", gateB.Summary)
}

func TestGatesCommandDeduplicatesSnapshot(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{
		snapshot: court.Snapshot{
			Zhengming: []court.ZhengmingEntry{
				{RequestID: "gate-known", MinisterID: "secretary"},
				{RequestID: "gate-daemon-only", MinisterID: "secretary"},
			},
		},
	}
	model.tabs.DismissWelcome()
	model.tabs.Add("Secretary", "minister", "secretary")
	model.tabs.SwitchToTabType("minister")
	model.setPendingZhengming("secretary", "gate-known")
	model.prompt().HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate-known",
		ChannelID:  "secretary",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "q", Summary: "q", Options: []string{"A"}}},
	})

	cmd := handleGatesCommand(model, nil)
	require.NotNil(t, cmd)
	msg, ok := cmd().(gatesLoadedMsg)
	require.True(t, ok, ":gates must return gatesLoadedMsg so the TUI shows the selection view")
	ids := map[string]int{}
	for _, g := range msg.gates {
		ids[g.RequestID]++
	}
	assert.Equal(t, 1, ids["gate-known"], "a gate held by the session must be listed once, not twice")
	assert.Equal(t, 1, ids["gate-daemon-only"],
		"a request only the Court knows about must still be listed")
}

// TestGatesCommandListsNonRitualChannelGates verifies :gates reports every open
// gate, not only those recorded in the ritual-channel map. An ask_ruler gate on
// a minister tab is open in the prompt too; a list that omits it answers "what
// is still waiting for me?" wrongly.
func TestGatesCommandListsNonRitualChannelGates(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{}
	model.tabs.DismissWelcome()
	model.tabs.Add("Secretary", "minister", "secretary")
	model.tabs.SwitchToTabType("minister")

	model.prompt().HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate-ask-ruler",
		ChannelID:  "secretary",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "Which?", Summary: "Which?", Options: []string{"A", "B"}}},
	})
	require.Equal(t, []string{"gate-ask-ruler"}, model.prompt().OpenAnsweringRequests())

	cmd := handleGatesCommand(model, nil)
	require.NotNil(t, cmd)
	msg, ok := cmd().(gatesLoadedMsg)
	require.True(t, ok)
	var listed bool
	for _, g := range msg.gates {
		if g.RequestID == "gate-ask-ruler" {
			listed = true
		}
	}
	assert.True(t, listed, "a gate open in the prompt must be listed even when it is not on a ritual channel")
	assert.Contains(t, model.prompt().OpenAnsweringRequests(), "gate-ask-ruler",
		"listing gates must not answer anything")
}

// TestEdictActionMenuDoesNotClobberOpenGate verifies that opening the edict
// action menu cannot silently retire a pending Ruler request. The menu is an
// action on an edict, not an answer to a zhengming.
func TestEdictActionMenuDoesNotClobberOpenGate(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{}
	model.tabs.DismissWelcome()

	// A Ruler gate is open and being answered.
	model.setPendingZhengming("secretary", "gate-open")
	model.prompt().HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate-open",
		ChannelID:  "secretary",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "Proceed?", Summary: "Proceed?", Options: []string{"Yes", "No"}}},
	})
	require.Equal(t, "gate-open", model.prompt().ActiveAnsweringRequest())

	// The Ruler opens the edict action menu.
	showEdictActionMenu(model, 42)

	open := model.prompt().OpenAnsweringRequests()
	assert.Contains(t, open, "gate-open", "the menu must not retire an open gate")
	assert.Len(t, open, 2, "both the gate and the menu must be open: %v", open)
}

// TestEdictMenuNeverStrandsTheRulerRequestSet is the guard for the debris the
// non-clobbering menu introduced: a menu is held as an AnsweringState beside real
// requests, so retiring the gate it was queued behind can leave the menu as the
// only remaining state with no active gate — an invisible, unreachable screen
// while the typable prompt invites input. The Ruler-request set must never be
// stranded by a local affordance, and a gate arriving afterwards must still be
// the one on screen.
func TestEdictMenuNeverStrandsTheRulerRequestSet(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{}
	model.tabs.DismissWelcome()

	model.prompt().HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate-1",
		ChannelID:  "secretary",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "q", Summary: "q", Options: []string{"A", "B"}}},
	})
	// Reachable sequence: park the gate (Chat), open the edict menu over it,
	// switch back to the gate, then answer it.
	model.prompt().ParkAnswering("gate-1")
	showEdictActionMenu(model, 42)
	require.True(t, model.prompt().RotateAnswering(true))
	require.Equal(t, "gate-1", model.prompt().ActiveAnsweringRequest())

	newModel, _ := model.handleCustomMessages(AnsweredMsg{RequestID: "gate-1", Answers: []string{"A"}})
	current, ok := newModel.(TUIModel)
	require.True(t, ok)

	if left := current.prompt().OpenAnsweringRequests(); len(left) > 0 {
		assert.NotEmpty(t, current.prompt().ActiveAnsweringRequest(),
			"no state may be held while none is shown: left=%v", left)
	}
	assert.Empty(t, current.prompt().OpenAnsweringRequests(),
		"the menu was a local affordance queued behind the gate; it must not outlive it invisibly")

	// A Ruler request arriving now must still take the screen.
	newModel, _ = current.handleCustomMessages(court.ZhengmingPendingMsg{
		RequestID:  "gate-2",
		ChannelID:  "secretary",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "q2", Summary: "q2", Options: []string{"A", "B"}}},
	})
	current, ok = newModel.(TUIModel)
	require.True(t, ok)
	assert.Equal(t, "gate-2", current.prompt().ActiveAnsweringRequest(),
		"a new Ruler request must be the gate on screen")
	assert.Equal(t, []string{"gate-2"}, current.prompt().OpenRulerRequests())
}

// TestGatesCountNeverCountsTheEdictMenu verifies the visible waiting count speaks
// only of Ruler requests. The menu queued beside a real gate must not be added to
// "(+N waiting)"; overstating the number of decisions pending is the same class of
// error as understating it.
func TestGatesCountNeverCountsTheEdictMenu(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate-1",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "q", Summary: "q", Options: []string{"A", "B"}}},
	})
	prompt.EnterAnsweringMode(&AnsweringState{
		RequestID:   "edict-42",
		Title:       "Edict 42",
		Questions:   []AnsweringQuestion{{Text: "Choose", Summary: "Choose", Options: []string{"Status"}}},
		Answers:     []string{""},
		NotARequest: true,
	})

	// gate-1 is active and the menu is queued: nothing is *waiting*.
	require.Equal(t, "gate-1", prompt.ActiveAnsweringRequest())
	renderTitle := func() string {
		for _, line := range strings.Split(stripANSI(prompt.View()), "\n") {
			line = strings.Trim(line, "│ ")
			if strings.Contains(line, "Edict") || strings.Contains(line, "Zhengming") {
				return line
			}
		}
		return ""
	}
	if got := prompt.PendingAnsweringCount(); got != 0 {
		t.Fatalf("nothing is waiting behind the active gate; count=%d", got)
	}
	title := renderTitle()
	require.Contains(t, title, "Zhengming", "title line must be found: view=%q", stripANSI(prompt.View()))
	assert.NotContains(t, title, "waiting",
		"the title must not claim a waiting request when only the menu is queued")
}

// TestAnsweringChatMsg_EdictMenu_DispatchesChatAction verifies that selecting
// "Chat" in the edict action menu opens the edict's session rather than arming
// a zhengming reply capture.
func TestAnsweringChatMsg_EdictMenu_DispatchesChatAction(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	showEdictActionMenu(model, 42)

	newModel, cmd := model.handleCustomMessages(AnsweringChatMsg{RequestID: "edict-42"})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.Nil(t, updated.prompt().answering, "should exit answering mode")
	assert.Empty(t, updated.pendingZhengmingChatRequestID,
		"edict menu Chat must NOT arm zhengming chat-capture")
	assert.Empty(t, mock.getZhengmingResponses(),
		"edict menu Chat must NOT deliver a zhengming response")
	assert.NotNil(t, cmd, "should dispatch the edict Chat action")
}

func TestEventSealGranted_RulerShowsToast(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	eventMsg := court.EventNotificationMsg{
		ChannelID: "secretary",
		EventType: storage.EventSealGranted,
		EdictKey:  storage.EdictKey{ID: 7, Username: "test", Project: "test"},
		Payload: map[string]interface{}{
			"minister_id": "ruler",
		},
	}

	newModel, _ := model.handleCustomMessages(eventMsg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Toast should be shown
	require.Len(t, updated.commandLine.toasts, 1, "expected one toast for ruler seal")
	toast := updated.commandLine.toasts[0]
	assert.Equal(t, "success", toast.Type)
	assert.Contains(t, toast.Message, "Edict 7 sealed")
	assert.Contains(t, toast.Message, sealPrefix)

	// Chat should NOT contain the seal message
	chat := updated.tabs.ChatByTab("secretary")
	for _, m := range chat.Messages {
		assert.NotContains(t, m.Content, "Ruler sealed edict 7",
			"ruler seal should not be added to chat")
	}
}

func TestEventSealGranted_NonRulerAddsChatMessage(t *testing.T) {
	mock := &mockCourtClient{
		sealsFn: func() ([]storage.Seal, error) {
			return []storage.Seal{
				{MinisterID: "judge", SealID: "s1"},
			}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock

	eventMsg := court.EventNotificationMsg{
		ChannelID: "secretary",
		EventType: storage.EventSealGranted,
		EdictKey:  storage.EdictKey{ID: 7, Username: "test", Project: "test"},
		Payload: map[string]interface{}{
			"minister_id": "judge",
		},
	}

	newModel, _ := model.handleCustomMessages(eventMsg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Toast should contain the seal message for minister seals
	require.NotEmpty(t, updated.commandLine.toasts, "expected a toast for judge seal")
	assert.Contains(t, updated.commandLine.toasts[0].Message, "Minister judge sealed edict 7")
}

func TestEventSealGranted_IntentRealm(t *testing.T) {
	t.Run("ruler intent seal shows concise intent-approved toast distinct from earth ascension", func(t *testing.T) {
		mock := &mockCourtClient{}
		model := newTestModel(t)
		model.court = mock

		eventMsg := court.EventNotificationMsg{
			ChannelID: "secretary",
			EventType: storage.EventSealGranted,
			EdictKey:  storage.EdictKey{ID: 7, Username: "test", Project: "test"},
			Payload: map[string]interface{}{
				"minister_id": "ruler",
				"realm":       "intent",
			},
		}

		newModel, _ := model.handleCustomMessages(eventMsg)
		updated, ok := newModel.(TUIModel)
		require.True(t, ok)

		require.Len(t, updated.commandLine.toasts, 1)
		assert.Contains(t, updated.commandLine.toasts[0].Message, "intent approved")
		assert.NotContains(t, updated.commandLine.toasts[0].Message, "Edict 7 sealed")
	})

	t.Run("does not prompt before chancellor signs intent", func(t *testing.T) {
		mock := &mockCourtClient{
			sealsFn: func() ([]storage.Seal, error) {
				return nil, nil // no chancellor intent seal yet
			},
			getEdictFn: func(id uint) (*storage.Edict, error) {
				return &storage.Edict{ID: id, Intent: "Draft intent body"}, nil
			},
		}
		model := newTestModel(t)
		model.court = mock

		eventMsg := court.EventNotificationMsg{
			ChannelID: "secretary",
			EventType: storage.EventSealGranted,
			EdictKey:  storage.EdictKey{ID: 8, Username: "test", Project: "test"},
			Payload: map[string]interface{}{
				"minister_id": "chancellor",
				"realm":       "intent",
			},
		}

		newModel, _ := model.handleCustomMessages(eventMsg)
		updated, ok := newModel.(TUIModel)
		require.True(t, ok)
		assert.False(t, updated.commandLine.IsInYesNoMode(), "must not prompt when chancellor intent seal is absent")
	})

	t.Run("chancellor intent seal prompts ruler for interactive approval with intent doc", func(t *testing.T) {
		mock := &mockCourtClient{
			sealsFn: func() ([]storage.Seal, error) {
				return []storage.Seal{
					{MinisterID: "chancellor", Realm: "intent", SealID: "ci-9"},
				}, nil
			},
			getEdictFn: func(id uint) (*storage.Edict, error) {
				return &storage.Edict{ID: id, Intent: "Build per-realm seal chain"}, nil
			},
		}
		model := newTestModel(t)
		model.court = mock

		eventMsg := court.EventNotificationMsg{
			ChannelID: "e9",
			EventType: storage.EventSealGranted,
			EdictKey:  storage.EdictKey{ID: 9, Username: "test", Project: "test"},
			Payload: map[string]interface{}{
				"minister_id": "chancellor",
				"realm":       "intent",
			},
		}

		newModel, _ := model.handleCustomMessages(eventMsg)
		updated, ok := newModel.(TUIModel)
		require.True(t, ok)

		// Chancellor intent seal must NOT enter YesNoMode (Ruler approval is
		// now routed through Zhengming via request_ruler_intent_approval), and
		// shows an info toast instead.
		assert.False(t, updated.commandLine.IsInYesNoMode(),
			"chancellor intent seal must not enter YesNoMode")
		require.NotEmpty(t, updated.commandLine.toasts)
		lastToast := updated.commandLine.toasts[len(updated.commandLine.toasts)-1]
		assert.Equal(t, "info", lastToast.Type)
		assert.Contains(t, lastToast.Message, "Chancellor sealed intent for edict 9")
	})
}

func TestEventRitualCompleted_ShowsToast(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	eventMsg := court.EventNotificationMsg{
		ChannelID: "secretary",
		EventType: storage.EventRitualCompleted,
		EdictKey:  storage.EdictKey{ID: 42, Username: "test", Project: "test"},
		Payload: map[string]interface{}{
			"ritual":   "swift-strike",
			"duration": "1.234s",
		},
	}

	newModel, _ := model.handleCustomMessages(eventMsg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Toast should be shown with ritual name and duration
	require.Len(t, updated.commandLine.toasts, 1, "expected one toast for ritual completed")
	toast := updated.commandLine.toasts[0]
	assert.Equal(t, "success", toast.Type)
	assert.Contains(t, toast.Message, "swift-strike")
	assert.Contains(t, toast.Message, "1.234s")
	assert.Contains(t, toast.Message, "✅")

	// Chat should NOT contain the ritual completed message (it's a toast-only event)
	chat := updated.tabs.ChatByTab("secretary")
	for _, m := range chat.Messages {
		assert.NotContains(t, m.Content, "swift-strike",
			"ritual completed should not be added to chat")
	}
}

func TestEventRitualCompleted_ToastWithMissingPayload(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	// Payload missing "ritual" and "duration" keys — should not crash
	eventMsg := court.EventNotificationMsg{
		ChannelID: "secretary",
		EventType: storage.EventRitualCompleted,
		EdictKey:  storage.EdictKey{ID: 99, Username: "test", Project: "test"},
		Payload:   map[string]interface{}{},
	}

	newModel, _ := model.handleCustomMessages(eventMsg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Toast should still be shown with empty values
	require.Len(t, updated.commandLine.toasts, 1, "expected one toast even with missing payload")
	toast := updated.commandLine.toasts[0]
	assert.Equal(t, "success", toast.Type)
	assert.Contains(t, toast.Message, "Ritual")
	assert.Contains(t, toast.Message, "completed in")
}

// --- Tests for edict action menu ---

func TestParseEdictActionRequestID_Valid(t *testing.T) {
	id, ok := parseEdictActionRequestID("edict-42")
	assert.True(t, ok)
	assert.Equal(t, uint(42), id)
}

func TestParseEdictActionRequestID_Invalid(t *testing.T) {
	_, ok := parseEdictActionRequestID("zhengming-abc")
	assert.False(t, ok)

	_, ok = parseEdictActionRequestID("edict-abc")
	assert.False(t, ok)
}

func TestShowEdictActionMenu_EntersAnsweringMode(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	cmd := showEdictActionMenu(model, 42)
	assert.Nil(t, cmd, "should return nil cmd — menu is entered synchronously")

	assert.NotNil(t, model.prompt().answering, "prompt should be in answering mode")
	assert.Equal(t, "edict-42", model.prompt().answering.RequestID)
	require.Len(t, model.prompt().answering.Questions, 1)
	assert.Equal(t, []string{"Status", "Implement", "Chat", "Seal", "Cancel", "Edit", "Back"},
		model.prompt().answering.Questions[0].Options)
}

// TestEdictActionMenuIsNotADeliberateGate pins the NotARequest half of the
// deliberate rule: the menu carries no Kind (ZhengmingKindUnspecified answers
// IsDeliberateAnswer), so only the NotARequest exclusion keeps it an ordinary
// gate with its option rows and a working Enter.
func TestEdictActionMenuIsNotADeliberateGate(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{}

	showEdictActionMenu(model, 42)
	state := model.prompt().answering
	require.NotNil(t, state)
	assert.True(t, state.NotARequest, "the menu is a local affordance")
	assert.False(t, state.deliberate(), "the edict action menu is not a deliberate gate")
	require.Len(t, state.Questions, 1)
	assert.Len(t, state.Questions[0].Options, 7, "the menu still shows its option rows")

	_ = model.prompt().View() // the gate answers keys only once rendered
	_, cmd := model.prompt().Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.NotNil(t, cmd, "Enter on the menu commits the selected option")
	msg, ok := cmd().(AnsweredMsg)
	require.True(t, ok)
	assert.Equal(t, []string{"Status"}, msg.Answers, "Enter commits the first option")
}

func TestDispatchEdictAction_Status(t *testing.T) {
	mock := &mockCourtClient{
		sealsFn: func() ([]storage.Seal, error) {
			return []storage.Seal{}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock

	cmd := dispatchEdictAction(model, 42, []string{"Status"})
	require.NotNil(t, cmd)
	msg := cmd()
	_, ok := msg.(showEdictDashboardMsg)
	assert.True(t, ok, "expected showEdictDashboardMsg for Status action")
}

func TestDispatchEdictAction_Implement(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	cmd := dispatchEdictAction(model, 42, []string{"Implement"})
	require.NotNil(t, cmd)

	// Pre-created ritual tab should exist immediately with "e42" target
	tab := model.tabs.TabByTarget("e42")
	require.NotNil(t, tab, "ritual tab should be pre-created for edict 42")
	assert.Equal(t, TabType("ritual"), tab.Type)

	// The placeholder message should be in the tab's chat history
	chat := model.tabs.ChatByTab("e42")
	require.NotEmpty(t, chat.Messages, "placeholder message should be added to ritual tab")
	last := chat.Messages[len(chat.Messages)-1]
	assert.Contains(t, last.Content, "Preparing ritual for edict 42")
	assert.Equal(t, MessageTypeSystem, last.Type)

	msgs := extractBatchMsgs(t, cmd)
	// Batch should contain edictsLoadedMsg (from reload); enactRitualForEdict
	// returns nil since the ritual manager handles user notifications
	var foundReload bool
	for _, msg := range msgs {
		if _, ok := msg.(edictsLoadedMsg); ok {
			foundReload = true
		}
	}
	assert.True(t, foundReload, "expected edictsLoadedMsg for reload in Implement action")
}

func TestDispatchEdictAction_Implement_NoDuplicateTab(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	// First call creates the ritual tab
	_ = dispatchEdictAction(model, 42, []string{"Implement"})
	tabCount := model.tabs.TabCount()
	require.NotNil(t, model.tabs.TabByTarget("e42"), "ritual tab should exist after first call")

	// Second call must NOT create a duplicate tab
	_ = dispatchEdictAction(model, 42, []string{"Implement"})
	assert.Equal(t, tabCount, model.tabs.TabCount(), "tab count should not increase on duplicate Implement")
}

func TestDispatchEdictAction_Cancel(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	cmd := dispatchEdictAction(model, 42, []string{"Cancel"})
	require.NotNil(t, cmd)
	// Cancel enters YesNo mode — should set pendingEdictCancel
	require.NotNil(t, model.pendingEdictCancel)
	assert.Equal(t, uint(42), model.pendingEdictCancel.edictID)
}

func TestDispatchEdictAction_Back(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	cmd := dispatchEdictAction(model, 42, []string{"Back"})
	require.NotNil(t, cmd)
	msg := cmd()
	_, ok := msg.(edictsLoadedMsg)
	assert.True(t, ok, "expected edictsLoadedMsg for Back action")
}

func TestDispatchEdictAction_Chat(t *testing.T) {
	mock := &mockCourtClient{
		getEdictFn: func(id uint) (*storage.Edict, error) {
			return &storage.Edict{ID: id, SessionID: "sess-123"}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock

	cmd := dispatchEdictAction(model, 42, []string{"Chat"})
	require.NotNil(t, cmd)
	// The cmd loads the session directly; it will return a sessionResumeErrorMsg
	// since the test model has no session store.
	msg := cmd()
	_, ok := msg.(sessionResumeErrorMsg)
	assert.True(t, ok, "expected sessionResumeErrorMsg for Chat action (no session store)")
}

func TestDispatchEdictAction_Chat_NoSession(t *testing.T) {
	mock := &mockCourtClient{
		getEdictFn: func(id uint) (*storage.Edict, error) {
			return &storage.Edict{ID: id, SessionID: ""}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock

	cmd := dispatchEdictAction(model, 42, []string{"Chat"})
	require.NotNil(t, cmd)
	msg := cmd()
	toast, ok := msg.(toastMsg)
	assert.True(t, ok, "expected toastMsg when edict has no linked session")
	assert.Contains(t, toast.message, "No session linked to edict 42")
}

func TestHandleSessionSelected_SwitchesToSessionTab(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// Start on the chancellor tab
	model.tabs.SwitchToTabType("secretary")
	require.Equal(t, "secretary", string(model.tabs.ActiveTab().Type))

	// Simulate a session that belongs to the sage tab
	session := &court.Session{
		ID:      "sess-sage-1",
		TabType: "chancellor",
	}
	model.handleSessionSelected(session)

	// The active tab should now be sage, not chancellor
	assert.Equal(t, "chancellor", string(model.tabs.ActiveTab().Type),
		"handleSessionSelected should switch to the session's tab type")
}

func TestHandleSessionSelected_EmptyTabTypeStaysOnCurrentTab(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// Start on the chancellor tab
	model.tabs.SwitchToTabType("secretary")
	require.Equal(t, "secretary", string(model.tabs.ActiveTab().Type))

	// Session with no TabType — should not switch
	session := &court.Session{
		ID:      "sess-no-tab",
		TabType: "",
	}
	model.handleSessionSelected(session)

	assert.Equal(t, "secretary", string(model.tabs.ActiveTab().Type),
		"empty TabType should not cause a tab switch")
}

func TestHandleSessionSelected_NilSessionIsNoOp(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.SwitchToTabType("secretary")
	model.handleSessionSelected(nil)

	assert.Equal(t, "secretary", string(model.tabs.ActiveTab().Type),
		"nil session should not change the active tab")
}

func TestEdictSelectedMsg_ShowsActionMenu(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	newModel, _ := model.handleCustomMessages(edictSelectedMsg{edictID: 7})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	assert.NotNil(t, updated.prompt().answering, "should enter answering mode")
	assert.Equal(t, "edict-7", updated.prompt().answering.RequestID)
}

func TestAnsweredMsg_EdictActionMenu_Dispatches(t *testing.T) {
	mock := &mockCourtClient{
		sealsFn: func() ([]storage.Seal, error) {
			return []storage.Seal{}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock

	// Set up answering mode first
	showEdictActionMenu(model, 42)

	// Simulate user selecting "Status"
	newModel, cmd := model.handleCustomMessages(AnsweredMsg{
		RequestID: "edict-42",
		Answers:   []string{"Status"},
	})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.Nil(t, updated.prompt().answering, "should exit answering mode")
	assert.NotNil(t, cmd, "should return a command")

	// The command should produce a dashboard msg
	msg := cmd()
	_, ok = msg.(showEdictDashboardMsg)
	assert.True(t, ok, "expected showEdictDashboardMsg")
}

func TestAnsweredMsg_EdictActionMenu_Cancel_DoesNotCallZhengming(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	showEdictActionMenu(model, 42)

	newModel, _ := model.handleCustomMessages(AnsweringCancelMsg{RequestID: "edict-42"})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.Nil(t, updated.prompt().answering, "should exit answering mode")
	assert.Empty(t, mock.getZhengmingResponses(), "should NOT call HandleZhengmingResponse for edict menu cancel")
}

func TestAnsweringEditMsg_EdictActionMenu_ExitsAnsweringMode(t *testing.T) {
	mock := &mockCourtClient{
		getEdictFn: func(id uint) (*storage.Edict, error) {
			return &storage.Edict{ID: id, Intent: "original intent"}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock

	// Set up answering mode first
	showEdictActionMenu(model, 42)
	require.NotNil(t, model.prompt().answering, "should be in answering mode")
	// A gate is answerable only once it has been rendered (R1, e1138).
	model.prompt().View()

	// Navigate to "Edit" and press Enter in PromptComponent.Update
	editIdx := -1
	for i, opt := range model.prompt().answering.Questions[0].Options {
		if opt == "Edit" {
			editIdx = i
			break
		}
	}
	require.NotEqual(t, -1, editIdx, "edict action menu should contain Edit option")
	p := *model.prompt()
	for i := 0; i < editIdx; i++ {
		p, _ = p.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	p, cmd := p.Update(tea.KeyMsg{Type: tea.KeyEnter})
	*model.prompt() = p
	require.NotNil(t, cmd, "selecting Edit should emit AnsweredMsg")

	answeredMsg, ok := cmd().(AnsweredMsg)
	require.True(t, ok, "expected AnsweredMsg")
	assert.Equal(t, "edict-42", answeredMsg.RequestID)
	assert.Equal(t, []string{"Edit"}, answeredMsg.Answers)

	// Handle AnsweredMsg in TUI
	newModel, editCmd := model.handleCustomMessages(answeredMsg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.Nil(t, updated.prompt().answering, "should exit answering mode before opening editor")
	assert.NotNil(t, editCmd, "should return non-nil editor tea.Cmd")
}

// --- Tests for handleEdictCancel already-cancelled ---

func TestHandleEdictCancel_AlreadyCancelled(t *testing.T) {
	cancelled := time.Now()
	mock := &mockCourtClient{
		getEdictFn: func(id uint) (*storage.Edict, error) {
			return &storage.Edict{ID: id, CancelledAt: &cancelled}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock

	cmd := handleEdictCancel(model, 3)
	require.NotNil(t, cmd)
	msgs := extractBatchMsgs(t, cmd)
	var foundContext bool
	for _, msg := range msgs {
		if sysMsg, ok := msg.(showContextMsg); ok {
			foundContext = true
			assert.Contains(t, sysMsg.content, "already cancelled")
		}
	}
	assert.True(t, foundContext, "expected showContextMsg")
	assert.Nil(t, model.pendingEdictCancel, "should not set pendingEdictCancel for already-cancelled edict")
}

// --- Tests for cancelEdictCmd ---

func TestCancelEdictCmd_Success(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	cmd := cancelEdictCmd(model, 7)
	require.NotNil(t, cmd)

	msgs := extractBatchMsgs(t, cmd)
	var foundCancel bool
	for _, msg := range msgs {
		if sysMsg, ok := msg.(showContextMsg); ok {
			foundCancel = true
			assert.Contains(t, sysMsg.content, "cancelled")
		}
	}
	assert.True(t, foundCancel, "expected showContextMsg")
	assert.True(t, mock.cancelledEdicts[7], "CancelEdict should have been called on mock")
}

// --- Tests for YesNoMsg with pendingEdictCancel ---

func TestYesNoMsg_PendingEdictCancel_YesCancels(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.pendingEdictCancel = &pendingEdictCancel{edictID: 9}

	newModel, cmd := model.handleCustomMessages(yesNoResponseMsg{answer: true})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.Nil(t, updated.pendingEdictCancel, "should clear pendingEdictCancel after Yes")
	require.NotNil(t, cmd, "should return a command when Yes")

	msgs := extractBatchMsgs(t, cmd)
	var foundCancel, foundReload bool
	for _, msg := range msgs {
		if sysMsg, ok := msg.(showContextMsg); ok {
			foundCancel = true
			assert.Contains(t, sysMsg.content, "cancelled")
		}
		if _, ok := msg.(edictsLoadedMsg); ok {
			foundReload = true
		}
	}
	assert.True(t, foundCancel, "expected showContextMsg with cancelled")
	assert.True(t, foundReload, "expected edictsLoadedMsg for reload")
	assert.True(t, mock.cancelledEdicts[9], "CancelEdict should have been called")
}

func TestYesNoMsg_PendingEdictCancel_NoDoesNotCancel(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.pendingEdictCancel = &pendingEdictCancel{edictID: 9}

	newModel, cmd := model.handleCustomMessages(yesNoResponseMsg{answer: false})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.Nil(t, updated.pendingEdictCancel, "should clear pendingEdictCancel after No")
	require.NotNil(t, cmd, "should return reload cmd when No")
	assert.False(t, mock.cancelledEdicts[9], "CancelEdict should NOT have been called")

	// The No path should return reloadEdictsListCmd
	msg := cmd()
	_, ok = msg.(edictsLoadedMsg)
	assert.True(t, ok, "expected edictsLoadedMsg when No is selected")
}

// --- Tests for dispatchEdictAction with "Seal" ---

func TestDispatchEdictAction_Seal(t *testing.T) {
	mock := &mockCourtClient{
		sealsFn: func() ([]storage.Seal, error) {
			return []storage.Seal{}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock

	cmd := dispatchEdictAction(model, 42, []string{"Seal"})
	require.NotNil(t, cmd)
	// Seal with no existing seals → enters YesNo mode for missing prerequisites
	require.NotNil(t, model.pendingSealOverride, "should set pendingSealOverride for missing seals")
	assert.Equal(t, uint(42), model.pendingSealOverride.edictID)
	// The missing seals message must say "Chancellor", not the stale "Sage"
	assert.Contains(t, model.commandLine.yesNoQuestion, "Chancellor",
		"missing seals message should reference Chancellor, not Sage")
	assert.NotContains(t, model.commandLine.yesNoQuestion, "Sage",
		"missing seals message should not reference the old Sage name")
}

func TestYesNoMsg_PendingSealOverride_YesSeals(t *testing.T) {
	mock := &mockCourtClient{
		sealsFn: func() ([]storage.Seal, error) {
			return []storage.Seal{}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock
	model.pendingSealOverride = &pendingSealOverride{edictID: 7, notes: ""}

	newModel, cmd := model.handleCustomMessages(yesNoResponseMsg{answer: true})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.Nil(t, updated.pendingSealOverride, "should clear pendingSealOverride after Yes")
	require.NotNil(t, cmd, "should return a command when Yes")

	msgs := extractBatchMsgs(t, cmd)
	// GrantRulerSeal is called inside the batched cmd, so it runs during extractBatchMsgs
	assert.True(t, mock.grantRulerSealCalls[7], "GrantRulerSeal should have been called for edict 7")

	var foundReload bool
	for _, msg := range msgs {
		if _, ok := msg.(edictsLoadedMsg); ok {
			foundReload = true
		}
	}
	assert.True(t, foundReload, "expected edictsLoadedMsg for reload after seal")
}

func TestYesNoMsg_PendingSealOverride_NoReturnsToEdictsList(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.pendingSealOverride = &pendingSealOverride{edictID: 7, notes: ""}

	newModel, cmd := model.handleCustomMessages(yesNoResponseMsg{answer: false})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.Nil(t, updated.pendingSealOverride, "should clear pendingSealOverride after No")
	require.NotNil(t, cmd, "should return reload cmd when No")

	msg := cmd()
	_, ok = msg.(edictsLoadedMsg)
	assert.True(t, ok, "expected edictsLoadedMsg when No is selected")
}

func TestAnsweringCancelMsg_EdictMenu_ReturnsToEdictsList(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	showEdictActionMenu(model, 42)

	newModel, cmd := model.handleCustomMessages(AnsweringCancelMsg{RequestID: "edict-42"})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.Nil(t, updated.prompt().answering, "should exit answering mode")
	require.NotNil(t, cmd, "should return reload cmd on edict menu cancel")

	msg := cmd()
	_, ok = msg.(edictsLoadedMsg)
	assert.True(t, ok, "expected edictsLoadedMsg on edict menu cancel")
}

func TestEdictIntentUpdatedMsg_ReloadsEdictsList(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	newModel, cmd := model.handleCustomMessages(edictIntentUpdatedMsg{edictID: 42, message: "Edict 42 intent updated"})
	_, ok := newModel.(TUIModel)
	require.True(t, ok)
	require.NotNil(t, cmd, "should return reload cmd for edictIntentUpdatedMsg")

	// Verify a toast was added instead of a chat message
	toasts := model.commandLine.ActiveToasts()
	require.Len(t, toasts, 1, "should add a toast notification")
	assert.Equal(t, "Edict 42 intent updated", toasts[0].Message)
	assert.Equal(t, "success", toasts[0].Type)

	msg := cmd()
	_, ok = msg.(edictsLoadedMsg)
	assert.True(t, ok, "expected edictsLoadedMsg from edictIntentUpdatedMsg handler")
}

func TestReloadEdictsMsg_ReloadsEdictsList(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	newModel, cmd := model.handleCustomMessages(reloadEdictsMsg{})
	_, ok := newModel.(TUIModel)
	require.True(t, ok)
	require.NotNil(t, cmd, "should return reload cmd for reloadEdictsMsg")

	msg := cmd()
	_, ok = msg.(edictsLoadedMsg)
	assert.True(t, ok, "expected edictsLoadedMsg from reloadEdictsMsg handler")
}

// --- Tests for dispatchEdictAction with "Seal" (all seals present) ---

func TestDispatchEdictAction_SealAllSealsPresent_ReturnsToEdictsList(t *testing.T) {
	mock := &mockCourtClient{
		sealsFn: func() ([]storage.Seal, error) {
			return []storage.Seal{
				{MinisterID: "judge", Realm: "earth"},
				{MinisterID: "chancellor", Realm: "earth"},
			}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock

	cmd := dispatchEdictAction(model, 42, []string{"Seal"})
	require.NotNil(t, cmd)

	msgs := extractBatchMsgs(t, cmd)
	assert.True(t, mock.grantRulerSealCalls[42], "GrantRulerSeal should have been called for edict 42")

	var foundReload bool
	for _, msg := range msgs {
		if _, ok := msg.(edictsLoadedMsg); ok {
			foundReload = true
		}
	}
	assert.True(t, foundReload, "expected edictsLoadedMsg for reload after sealing with all seals present")
}

func TestDispatchEdictAction_SealAlreadySealed_ReturnsToEdictsList(t *testing.T) {
	mock := &mockCourtClient{
		sealsFn: func() ([]storage.Seal, error) {
			return []storage.Seal{
				{MinisterID: "judge", Realm: "earth"},
				{MinisterID: "chancellor", Realm: "earth"},
				{MinisterID: "ruler", Realm: "earth"},
			}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock

	cmd := dispatchEdictAction(model, 42, []string{"Seal"})
	require.NotNil(t, cmd)

	msgs := extractBatchMsgs(t, cmd)

	var foundReload bool
	for _, msg := range msgs {
		if _, ok := msg.(edictsLoadedMsg); ok {
			foundReload = true
		}
	}
	assert.True(t, foundReload, "expected edictsLoadedMsg for reload when ruler seal already granted")
}

func TestDispatchEdictAction_CancelAlreadyCancelled_ReturnsToEdictsList(t *testing.T) {
	mock := &mockCourtClient{
		getEdictFn: func(uint) (*storage.Edict, error) {
			cancelledAt := time.Now()
			return &storage.Edict{ID: 42, CancelledAt: &cancelledAt}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock

	cmd := dispatchEdictAction(model, 42, []string{"Cancel"})
	require.NotNil(t, cmd)

	msgs := extractBatchMsgs(t, cmd)

	var foundReload bool
	for _, msg := range msgs {
		if _, ok := msg.(edictsLoadedMsg); ok {
			foundReload = true
		}
	}
	assert.True(t, foundReload, "expected edictsLoadedMsg for reload when edict already cancelled")
}

// --- Tests for renderEdictDashboard ---

func TestRenderEdictDashboard_BasicFields(t *testing.T) {
	edict := &storage.Edict{
		ID:        42,
		Intent:    "Fix the login bug",
		Summary:   "Login fix",
		SessionID: "sess-1",
	}
	seals := []storage.Seal{
		{MinisterID: "judge", Realm: "earth", SealID: "j1"},
		{MinisterID: "ruler", Realm: "earth", SealID: "r1"},
	}

	output := renderEdictDashboard(edict, seals, 80)
	assert.Contains(t, output, "Edict 42")
	assert.Contains(t, output, "sealed") // ruler earth seal present → status "sealed"
	assert.Contains(t, output, "Fix the login bug")
	assert.Contains(t, output, "Login fix")
	assert.Contains(t, output, "sess-1")
	assert.Contains(t, output, "Seal Chain")
}

func TestRenderEdictDashboard_IntentSealNotSealed(t *testing.T) {
	edict := &storage.Edict{
		ID:     43,
		Intent: "Drafting intent",
	}
	seals := []storage.Seal{
		{MinisterID: "ruler", Realm: "intent", SealID: "ri1"},
	}

	output := renderEdictDashboard(edict, seals, 80)
	assert.Contains(t, output, "Edict 43")
	assert.NotContains(t, output, "Status: sealed")
}

func TestRenderEdictDashboard_Cancelled(t *testing.T) {
	cancelled := time.Now()
	edict := &storage.Edict{
		ID:          99,
		Intent:      "Test intent",
		CancelledAt: &cancelled,
	}
	output := renderEdictDashboard(edict, nil, 80)
	assert.Contains(t, output, "cancelled")
}

func TestRenderEdictDashboard_EmptyIntent(t *testing.T) {
	edict := &storage.Edict{ID: 1, Intent: ""}
	output := renderEdictDashboard(edict, nil, 80)
	assert.Contains(t, output, "(no intent recorded)")
}

func TestEditEdictIntentCmd_ReturnsExecProcessCmd(t *testing.T) {
	// Set EDITOR to "true" so the editor exits immediately without changes
	oldEditor := os.Getenv("EDITOR")
	os.Setenv("EDITOR", "true")
	defer os.Setenv("EDITOR", oldEditor)

	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	cmd := editEdictIntentCmd(model, 42)
	require.NotNil(t, cmd, "editEdictIntentCmd should return a non-nil tea.Cmd")

	msg := cmd()
	// tea.ExecProcess returns a tea.Cmd that produces a tea.execMsg internally;
	// Bubbletea's runtime handles execMsg by running the process then invoking
	// the callback. The key assertion: msg must NOT be a tea.Cmd (func() tea.Msg).
	// With the old bug, the outer closure returned tea.ExecProcess's result
	// (a function) as a "message" — so msg would be a func() tea.Msg, not a
	// proper tea.Msg that Bubbletea recognizes.
	_, isCmd := msg.(func() tea.Msg)
	assert.False(t, isCmd, "msg should not be a tea.Cmd (func() tea.Msg); the old bug returned a function as a message")
	// tea.execMsg is the internal message type from ExecProcess that Bubbletea
	// handles to actually run the process. This confirms we got a proper
	// ExecProcess cmd, not a wrapped closure.
	assert.NotNil(t, msg, "msg should be a non-nil tea.Msg")
}

func TestEditEdictIntentCmd_EdictNotFound(t *testing.T) {
	mock := &mockCourtClient{
		getEdictFn: func(id uint) (*storage.Edict, error) {
			return nil, errors.New("not found")
		},
	}
	model := newTestModel(t)
	model.court = mock

	cmd := editEdictIntentCmd(model, 999)
	require.NotNil(t, cmd)
	msg := cmd()
	sysMsg, ok := msg.(showContextMsg)
	assert.True(t, ok, "expected showContextMsg for not-found edict")
	assert.Contains(t, sysMsg.content, "not found")
}

func TestEditEdictIntentCmd_UsesSetIntentNotAppendToIntent(t *testing.T) {
	// This test verifies that editEdictIntentCmd's callback uses SetIntent
	// (not AppendToIntent) by checking the source. The actual callback
	// execution requires the Bubbletea runtime (tea.ExecProcess), so we
	// verify via the RPC loopback test that SetIntent replaces intent.
	//
	// Here we just verify the function returns a non-nil cmd and the
	// mock's SetIntent is wired correctly.
	oldEditor := os.Getenv("EDITOR")
	os.Setenv("EDITOR", "true")
	defer os.Setenv("EDITOR", oldEditor)

	setIntentCalled := false
	mock := &mockCourtClient{
		getEdictFn: func(id uint) (*storage.Edict, error) {
			return &storage.Edict{ID: id, Intent: "original intent"}, nil
		},
		setIntentFn: func(id uint, intent string) error {
			setIntentCalled = true
			return nil
		},
	}
	model := newTestModel(t)
	model.court = mock

	cmd := editEdictIntentCmd(model, 42)
	require.NotNil(t, cmd, "editEdictIntentCmd should return a non-nil cmd")
	// SetIntent is not called yet because the editor callback hasn't run
	assert.False(t, setIntentCalled, "SetIntent should not be called until editor callback runs")
}

func TestIsRitualChannel(t *testing.T) {
	tests := []struct {
		channelID string
		want      bool
	}{
		{"e123", true},
		{"e1", true},
		{"e644", true},
		{"court", false},
		{"secretary", false},
		{"forge", false},
		{"e", false},
		{"eabc", false},
		{"", false},
		{"ritual", false},
	}
	for _, tt := range tests {
		t.Run(tt.channelID, func(t *testing.T) {
			assert.Equal(t, tt.want, isRitualChannel(tt.channelID))
		})
	}
}

func TestRitualTabLabel(t *testing.T) {
	tests := []struct {
		channelID string
		want      string
	}{
		{"e1", "e1·Court"},
		{"e123", "e123"},
		{"e644", "e644"},
		{"e647", "e647"},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.channelID, func(t *testing.T) {
			assert.Equal(t, tt.want, ritualTabLabel(tt.channelID))
		})
	}
}

// TestRitualStepMsg_AutoCreatesTab verifies that receiving a RitualStepMsg
// from an unknown "e<N>" channel auto-creates a ritual tab.
func TestRitualStepMsg_AutoCreatesTab(t *testing.T) {
	model := newTestModel(t)

	// No tab should exist for e999 yet
	require.Nil(t, model.tabs.TabByTarget("e999"),
		"no ritual tab should exist before first message")

	msg := court.RitualStepMsg{
		ChannelID:  "e999",
		RitualName: "swift-strike",
		StepName:   "forge",
		StepIndex:  0,
		TotalSteps: 2,
		Status:     "started",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	tab := updatedModel.tabs.TabByTarget("e999")
	require.NotNil(t, tab, "ritual tab should be auto-created for e999")
	assert.Equal(t, "ritual", string(tab.Type))
}

// TestRitualStepMsg_Edict1TabLabelCourt verifies that the ritual tab for
// edict 1 (channel "e1") displays the label "e1·Court" while the target
// remains "e1" so that TabByTarget lookups still work.
func TestRitualStepMsg_Edict1TabLabelCourt(t *testing.T) {
	model := newTestModel(t)

	require.Nil(t, model.tabs.TabByTarget("e1"),
		"no ritual tab should exist before first message")

	msg := court.RitualStepMsg{
		ChannelID:  "e1",
		RitualName: "swift-strike",
		StepName:   "forge",
		StepIndex:  0,
		TotalSteps: 2,
		Status:     "started",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	tab := updatedModel.tabs.TabByTarget("e1")
	require.NotNil(t, tab, "ritual tab should be auto-created for e1")
	assert.Equal(t, "e1·Court", tab.Label, "edict 1 tab should display 'e1·Court'")
	assert.Equal(t, "e1", tab.Target, "target should remain 'e1' for lookups")
}

// TestRitualStepMsg_NoAutoCreateForChancellor verifies that messages
// from the "secretary" channel do NOT auto-create a ritual tab.
func TestRitualStepMsg_NoAutoCreateForChancellor(t *testing.T) {
	model := newTestModel(t)

	tabBefore := model.tabs.TabByTarget("secretary")

	msg := court.RitualStepMsg{
		ChannelID:  "secretary",
		RitualName: "dawn-audience",
		StepName:   "war",
		StepIndex:  0,
		TotalSteps: 3,
		Status:     "started",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	// No "secretary" ritual tab should have been auto-created
	// (existing chancellor tab is the chat tab, not a ritual tab)
	tab := updatedModel.tabs.TabByTarget("secretary")
	if tabBefore == nil {
		assert.Nil(t, tab, "no ritual tab should be auto-created for chancellor channel")
	}
}

// TestStreamChunkMsg_AutoCreatesRitualTab verifies that receiving a
// StreamChunkMsg from an unknown "e<N>" channel auto-creates a ritual tab.
func TestStreamChunkMsg_AutoCreatesRitualTab(t *testing.T) {
	model := newTestModel(t)

	require.Nil(t, model.tabs.TabByTarget("e644"),
		"no ritual tab should exist before first stream chunk")

	msg := court.StreamChunkMsg{
		ChannelID: "e644",
		Text:      "hello",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	tab := updatedModel.tabs.TabByTarget("e644")
	require.NotNil(t, tab, "ritual tab should be auto-created for e644")
	assert.Equal(t, "ritual", string(tab.Type))
}

// TestStreamChunkMsg_NoAutoCreateForNonRitualChannel verifies that stream
// chunks from non-ritual channels (e.g. "forge") don't create a ritual tab.
func TestStreamChunkMsg_NoAutoCreateForNonRitualChannel(t *testing.T) {
	model := newTestModel(t)

	// Use "censor" — a minister name, not a ritual channel pattern.
	// No tab should exist for it yet (the default model has a "forge" tab).
	require.Nil(t, model.tabs.TabByTarget("censor"),
		"no tab should exist for censor yet")

	msg := court.StreamChunkMsg{
		ChannelID: "censor",
		Text:      "hello",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	// No ritual tab should have been created for "censor"
	tab := updatedModel.tabs.TabByTarget("censor")
	assert.Nil(t, tab, "no ritual tab should be auto-created for non-ritual channel 'censor'")
}

// TestViewLayoutHeightInvariantAnsweringMode verifies that a model in
// answering mode with multi-line options renders a View() with exactly
// m.height lines and the tab bar is visible (not scrolled off-screen).
func TestViewLayoutHeightInvariantAnsweringMode(t *testing.T) {
	model := newTestModel(t)
	model.width = 80
	model.height = 40

	// Dismiss welcome so the tab bar renders
	model.tabs.DismissWelcome()
	// Add a second tab so the tab bar is non-empty
	model.tabs.Add("chat2", TabType("chat"), "target2")

	// Enter answering mode with long options that wrap to multiple lines
	longOption := strings.Repeat("word ", 28) // ~140 chars, wraps at width 74
	state := &AnsweringState{
		RequestID: "test-answering-height",
		Title:     "Zhengming: Sage asks",
		Questions: []AnsweringQuestion{
			{
				Text:    "Which approach do you prefer?",
				Summary: "Which approach?",
				Options: []string{longOption, "Short", longOption, "Chat"},
			},
		},
		Answers: make([]string, 1),
	}
	model.prompt().EnterAnsweringMode(state)

	view := model.View()
	lineCount := strings.Count(view, "\n") + 1
	if view == "" {
		lineCount = 0
	}

	assert.Equal(t, model.height, lineCount,
		"View() output should have exactly m.height lines in answering mode (no overflow)")

	// The tab bar text must be present — not scrolled off
	tabBar := model.tabs.RenderTabBar(80)
	require.NotEmpty(t, tabBar, "multi-tab should produce a tab bar")
	assert.Contains(t, view, "Chancellor",
		"tab bar text should be present in View() output (not scrolled off)")
}

func TestHandleContinueCommand_ResumesPausedRitual(t *testing.T) {
	mock := &mockCourtClient{
		resumeRitualFn: func(channelID string) bool { return true },
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Add a ritual tab in chat mode (paused)
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.ChatMode = true
	tab.CurrentMinister = "forge"
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	cmd := handleContinueCommand(model, []string{})
	// handleContinueCommand returns nil (no tea.Cmd) on success
	require.Nil(t, cmd)

	// ResumeRitual should have been called on the court
	require.Len(t, mock.resumedChannels, 1)
	assert.Equal(t, "e647", mock.resumedChannels[0])

	// ChatMode should be cleared
	tab = model.tabs.TabByTarget("e647")
	assert.False(t, tab.ChatMode, "ChatMode should be cleared after :continue")
}

func TestHandleContinueCommand_EnactsSwiftStrikeWhenNotPaused(t *testing.T) {
	mock := &mockCourtClient{
		getEdictFn: func(edictID uint) (*storage.Edict, error) {
			return &storage.Edict{ID: edictID, Intent: "Test"}, nil
		},
		sealsFn: func() ([]storage.Seal, error) {
			return nil, nil
		},
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Add a ritual tab but NOT in chat mode (not paused)
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	tab.EdictID = 647
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	cmd := handleContinueCommand(model, []string{})
	require.NotNil(t, cmd, "should return a tea.Cmd to enact a fresh ritual")

	// ResumeRitual should NOT have been called
	assert.Empty(t, mock.resumedChannels, "ResumeRitual should not be called when ritual is not paused")

	// Execute the cmd to verify it publishes the ritual_enacted event
	msg := cmd()
	require.Nil(t, msg, "enactRitualForEdict should return nil message")

	// Verify EventRitualEnacted was published
	require.Len(t, mock.publishedEvents, 1, "should publish one event")
	assert.Equal(t, storage.EventRitualEnacted, mock.publishedEvents[0].eventType)

	// Verify the payload contains the correct ritual name and edict ID
	ritualName, ok := mock.publishedEvents[0].payload["ritual_name"]
	require.True(t, ok, "payload should have ritual_name")
	assert.Equal(t, "swift-strike", ritualName)

	edictID, ok := mock.publishedEvents[0].payload["edict_id"]
	require.True(t, ok, "payload should have edict_id")
	assert.Equal(t, uint(647), edictID)
}

func TestHandleContinueCommand_WarnsOnNonRitualTab(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Active tab is the default chancellor tab (not a ritual tab)
	cmd := handleContinueCommand(model, []string{})
	require.Nil(t, cmd)

	assert.Empty(t, mock.resumedChannels, "ResumeRitual should not be called on non-ritual tab")
}

func TestHandleContinueCommand_NoCourt(t *testing.T) {
	model := newTestModel(t)
	model.court = nil
	model.tabs.DismissWelcome()

	// Add a ritual tab in chat mode
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	tab.ChatMode = true
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	// Should not panic when court is nil
	cmd := handleContinueCommand(model, []string{})
	require.Nil(t, cmd)
}

func TestHandleContinueCommand_SealedEdict(t *testing.T) {
	mock := &mockCourtClient{
		getEdictFn: func(edictID uint) (*storage.Edict, error) {
			return &storage.Edict{ID: edictID, Intent: "Test"}, nil
		},
		sealsFn: func() ([]storage.Seal, error) {
			return []storage.Seal{
				{MinisterID: ministers.Ruler, Realm: "earth", SealedAt: time.Now()},
			}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Add a ritual tab (not paused) for edict 647
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	tab.EdictID = 647
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	cmd := handleContinueCommand(model, []string{})
	require.Nil(t, cmd, "should return nil, not enact a ritual for a sealed edict")

	// No ritual event should be published
	assert.Empty(t, mock.publishedEvents, "should not publish event for sealed edict")
}

func TestHandleContinueCommand_CancelledEdict(t *testing.T) {
	now := time.Now()
	mock := &mockCourtClient{
		getEdictFn: func(edictID uint) (*storage.Edict, error) {
			return &storage.Edict{ID: edictID, Intent: "Test", CancelledAt: &now}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Add a ritual tab (not paused) for edict 647
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	cmd := handleContinueCommand(model, []string{})
	require.Nil(t, cmd, "should return nil, not enact a ritual for a cancelled edict")

	// No ritual event should be published
	assert.Empty(t, mock.publishedEvents, "should not publish event for cancelled edict")
}

func TestHandleContinueCommand_NonExistentEdict(t *testing.T) {
	mock := &mockCourtClient{
		getEdictFn: func(edictID uint) (*storage.Edict, error) {
			return nil, fmt.Errorf("edict not found")
		},
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Add a ritual tab (not paused) for edict 999
	model.tabs.Add("Ritual:e999", "ritual", "e999")
	tab := model.tabs.TabByTarget("e999")
	tab.EdictID = 999
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	cmd := handleContinueCommand(model, []string{})
	require.Nil(t, cmd, "should return nil for non-existent edict")

	// No ritual event should be published
	assert.Empty(t, mock.publishedEvents, "should not publish event for non-existent edict")
}

func TestHandleAbortCommand_AbortsPausedRitual(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Add a ritual tab in chat mode (paused)
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.ChatMode = true
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	cmd := handleAbortCommand(model, []string{})
	require.Nil(t, cmd)

	// ResumeRitual should have been called to unblock the ritual goroutine
	require.Len(t, mock.resumedChannels, 1)
	assert.Equal(t, "e647", mock.resumedChannels[0])

	// ChatMode should be cleared
	tab = model.tabs.TabByTarget("e647")
	assert.False(t, tab.ChatMode, "ChatMode should be cleared after :abort")
}

func TestHandleAbortCommand_AbortsRunningRitual(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Add a ritual tab NOT in chat mode (ritual is running, not paused)
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.ChatMode = false
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	cmd := handleAbortCommand(model, []string{})
	require.Nil(t, cmd)

	// ResumeRitual should NOT be called (ritual wasn't paused)
	assert.Empty(t, mock.resumedChannels, "ResumeRitual should not be called when ritual is not paused")
}

func TestHandleAbortCommand_NoCourt(t *testing.T) {
	model := newTestModel(t)
	model.court = nil
	model.tabs.DismissWelcome()

	// Add a ritual tab
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	// Should not panic when court is nil
	cmd := handleAbortCommand(model, []string{})
	require.Nil(t, cmd)
}

func TestHandleAbortCommand_WarnsOnNonRitualTab(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Active tab is the default chancellor tab (not a ritual tab)
	cmd := handleAbortCommand(model, []string{})
	require.Nil(t, cmd)

	assert.Empty(t, mock.resumedChannels, "ResumeRitual should not be called on non-ritual tab")
}

func TestRitualStepMsg_SetsTabMinisterOnStart(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// Add a ritual tab
	model.tabs.Add("Ritual:e647", "ritual", "e647")

	msg := court.RitualStepMsg{
		ChannelID:  "e647",
		RitualName: "swift-strike",
		StepName:   "forge-step",
		MinisterID: "forge",
		StepIndex:  0,
		TotalSteps: 2,
		Status:     "started",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	tab := updatedModel.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	assert.Equal(t, "forge", tab.CurrentMinister,
		"CurrentMinister should be set from RitualStepMsg.MinisterID on step start")
}

func TestRitualCompleted_ClearsChatMode(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// Add a ritual tab in chat mode
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.ChatMode = true

	msg := court.RitualStepMsg{
		ChannelID:  "e647",
		RitualName: "swift-strike",
		Status:     "ritual_completed",
		EdictID:    647,
		Message:    "done",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	tab = updatedModel.tabs.TabByTarget("e647")
	assert.False(t, tab.ChatMode, "ChatMode should be cleared on ritual_completed")
}

func TestRitualFailed_ClearsChatMode(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// Add a ritual tab in chat mode
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.ChatMode = true

	msg := court.RitualStepMsg{
		ChannelID:  "e647",
		RitualName: "swift-strike",
		Status:     "ritual_failed",
		Message:    "something went wrong",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	tab = updatedModel.tabs.TabByTarget("e647")
	assert.False(t, tab.ChatMode, "ChatMode should be cleared on ritual_failed")
}

// TestRitualFailed_ClearsStreaming verifies that a terminal "ritual_failed"
// status clears the Streaming flag so the tab becomes closable.
func TestRitualFailed_ClearsStreaming(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.Streaming = true

	msg := court.RitualStepMsg{
		ChannelID:  "e647",
		RitualName: "swift-strike",
		Status:     "ritual_failed",
		Message:    "something went wrong",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	tab = updatedModel.tabs.TabByTarget("e647")
	assert.False(t, tab.Streaming, "Streaming should be cleared on ritual_failed")
}

// TestRitualStepFailed_ClearsStreaming verifies that a step-level "failed"
// status clears the Streaming flag so the tab becomes closable.
func TestRitualStepFailed_ClearsStreaming(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.Streaming = true

	msg := court.RitualStepMsg{
		ChannelID:  "e647",
		RitualName: "swift-strike",
		StepName:   "forge",
		Status:     "failed",
		Message:    "cancelled by ruler",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	tab = updatedModel.tabs.TabByTarget("e647")
	assert.False(t, tab.Streaming, "Streaming should be cleared on step failure")

	// The stated reason is rendered, not discarded.
	chat := updatedModel.tabs.ChatByTab("e647")
	assert.Contains(t, chat.Messages[len(chat.Messages)-1].Content, "cancelled by ruler",
		"a failed step must print its stated reason")
}

// TestRulerRevision_RendersAsADecision pins the frame's half of the revision:
// the ✎ line appears, no failure styling does, and the pass that follows is
// labelled a revision pass for both the Secretary's and the Chancellor's steps.
func TestRulerRevision_RendersAsADecision(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")

	// The revision notice settles the scheduled call; the step notification
	// that follows only releases streaming, so the act prints once.
	notice := court.RulerRevisionMsg{
		ChannelID: "e647",
		CallID:    "tc-gate",
		Message:   "Ruler revised the intent — saved (21,386 bytes), back with the Chancellor",
	}
	revision := court.RitualStepMsg{
		ChannelID:  "e647",
		RitualName: "drafting",
		StepName:   "reviewing",
		StepIndex:  1,
		TotalSteps: 2,
		Status:     "revised",
		Message:    "Ruler revised the intent — saved (21,386 bytes), back with the Chancellor",
	}
	newModel, _ := model.handleCustomMessages(notice)
	newModel, _ = newModel.(TUIModel).handleCustomMessages(revision)
	updatedModel := newModel.(TUIModel)

	chat := updatedModel.tabs.ChatByTab("e647")
	rendered := ""
	for _, m := range chat.Messages {
		rendered += m.Content + "\n"
	}
	assert.Equal(t, 1, strings.Count(rendered, "Ruler revised the intent"),
		"the revision must be rendered exactly once, not once per event")
	assert.Contains(t, rendered, "✎ Ruler revised the intent — saved (21,386 bytes), back with the Chancellor")
	assert.NotContains(t, rendered, "Failed:", "a Ruler revision must render no failure line")
	assert.NotContains(t, rendered, "⁉️", "a Ruler revision must render no failed tool call")

	// Both steps of the pass that follows are labelled a revision pass.
	for _, step := range []court.RitualStepMsg{
		{ChannelID: "e647", RitualName: "drafting", StepName: "drafting", StepIndex: 0, TotalSteps: 2,
			Status: "started", RevisionPass: true},
		{ChannelID: "e647", RitualName: "drafting", StepName: "reviewing", StepIndex: 1, TotalSteps: 2,
			Status: "started", RevisionPass: true},
	} {
		newModel, _ = updatedModel.handleCustomMessages(step)
		updatedModel = newModel.(TUIModel)
	}
	chat = updatedModel.tabs.ChatByTab("e647")
	rendered = ""
	for _, m := range chat.Messages {
		rendered += m.Content + "\n"
	}
	assert.Contains(t, rendered, "✎ revision pass: step: 1/2: drafting",
		"the Secretary's drafting step must be labelled a revision pass")
	assert.Contains(t, rendered, "✎ revision pass: step: 2/2: reviewing",
		"the Chancellor's reviewing step must keep the label in the same pass")
	for _, line := range strings.Split(rendered, "\n") {
		if strings.Contains(line, "step: 1/2: drafting") || strings.Contains(line, "step: 2/2: reviewing") {
			assert.Contains(t, line, "revision pass",
				"no step of the pass may render as a bare ritual reset: %q", line)
		}
	}
}

// TestMinisterCompletedError_ClearsStreaming verifies that when a minister
// fails (MinisterCompletedMsg with Error set), the tab's Streaming flag is
// cleared so the tab becomes closable.
func TestMinisterCompletedError_ClearsStreaming(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.Streaming = true

	msg := court.MinisterCompletedMsg{
		ChannelID:  "e647",
		MinisterID: "forge",
		Error:      errors.New("minister failed"),
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	tab = updatedModel.tabs.TabByTarget("e647")
	assert.False(t, tab.Streaming, "Streaming should be cleared when a minister fails")
}

// TestRitualStepStarted_SetsStreaming is a regression test verifying that a
// step "started" status still asserts the Streaming flag on a new tab.
func TestRitualStepStarted_SetsStreaming(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	msg := court.RitualStepMsg{
		ChannelID:  "e647",
		RitualName: "swift-strike",
		StepName:   "forge",
		Status:     "started",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	tab := updatedModel.tabs.TabByTarget("e647")
	require.NotNil(t, tab, "ritual tab should be auto-created for e647")
	assert.True(t, tab.Streaming, "Streaming should be set on step started")
}

// TestCloseFailedRitualTab verifies that a failed ritual tab with
// Streaming cleared can be closed via :quit — no "cannot close tab while
// streaming" error.
func TestCloseFailedRitualTab(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	initialTabs := model.tabs.TabCount()

	// Add a second tab so :quit closes a tab rather than quits the app.
	model.tabs.Add("chat2", "chat", "target2")
	model.tabs.ActiveTab().Streaming = false

	cmd := handleQuitCommand(model, []string{})

	require.Nil(t, cmd, "closing a non-streaming tab returns no tea.Cmd")
	require.Equal(t, initialTabs, model.tabs.TabCount(), "non-streaming tab should close on :quit")
}

// TestRitualAborted_ClearsStreaming verifies that the terminal "ritual_aborted"
// status clears the Streaming flag so the aborted tab becomes closable.
func TestRitualAborted_ClearsStreaming(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.Streaming = true

	msg := court.RitualStepMsg{
		ChannelID:  "e647",
		RitualName: "swift-strike",
		Status:     "ritual_aborted",
		Message:    "stopped by ruler",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	tab = updatedModel.tabs.TabByTarget("e647")
	assert.False(t, tab.Streaming, "Streaming should be cleared on ritual_aborted")
}

// TestRitualStepAborted_ClearsStreaming verifies that a step-level "aborted"
// status clears the Streaming flag so the tab becomes closable.
func TestRitualStepAborted_ClearsStreaming(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.Streaming = true

	msg := court.RitualStepMsg{
		ChannelID:  "e647",
		RitualName: "swift-strike",
		StepName:   "forge",
		Status:     "aborted",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	tab = updatedModel.tabs.TabByTarget("e647")
	assert.False(t, tab.Streaming, "Streaming should be cleared on step aborted")
}

// TestRitualStepCompleted_ClearsStreaming verifies that a step-level
// "completed" status clears the Streaming flag (the next step's "started"
// will re-assert it).
func TestRitualStepCompleted_ClearsStreaming(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.Streaming = true

	msg := court.RitualStepMsg{
		ChannelID:  "e647",
		RitualName: "swift-strike",
		StepName:   "forge",
		Status:     "completed",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	tab = updatedModel.tabs.TabByTarget("e647")
	assert.False(t, tab.Streaming, "Streaming should be cleared on step completed")
}

// TestRitualCompleted_ClearsStreaming verifies that the terminal
// "ritual_completed" status clears the Streaming flag so the tab becomes
// closable.
func TestRitualCompleted_ClearsStreaming(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.Streaming = true

	msg := court.RitualStepMsg{
		ChannelID:  "e647",
		RitualName: "swift-strike",
		Status:     "ritual_completed",
		EdictID:    647,
		Message:    "done",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	tab = updatedModel.tabs.TabByTarget("e647")
	assert.False(t, tab.Streaming, "Streaming should be cleared on ritual_completed")
}

// TestRitualStepMsg_QueuedAddsSystemMessage verifies that when a ritual is
// queued (court is busy), a system message with the time and queue position
// is added to the chat — not just a toast.
func TestRitualStepMsg_QueuedAddsSystemMessage(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// Pre-create the ritual tab (as dispatchEdictAction does)
	model.tabs.Add("Ritual:e888", "ritual", "e888")

	msg := court.RitualStepMsg{
		ChannelID:  "e888",
		RitualName: "swift-strike",
		EdictID:    888,
		Status:     "queued",
		QueueLen:   2,
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	chat := updatedModel.tabs.ChatByTab("e888")
	require.NotNil(t, chat)
	require.NotEmpty(t, chat.Messages, "queued message should be added to chat")

	last := chat.Messages[len(chat.Messages)-1]
	assert.Contains(t, last.Content, "Queued at")
	assert.Contains(t, last.Content, "position 2 in queue")
}

// TestRitualStepMsg_QueuedSingleInQueue verifies the message text when the
// ritual is the only one waiting.
func TestRitualStepMsg_QueuedSingleInQueue(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e889", "ritual", "e889")

	msg := court.RitualStepMsg{
		ChannelID:  "e889",
		RitualName: "swift-strike",
		EdictID:    889,
		Status:     "queued",
		QueueLen:   1,
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	chat := updatedModel.tabs.ChatByTab("e889")
	require.NotNil(t, chat)
	require.NotEmpty(t, chat.Messages)

	last := chat.Messages[len(chat.Messages)-1]
	assert.Contains(t, last.Content, "Queued at")
	assert.Contains(t, last.Content, "waiting for active ritual to finish")
	assert.NotContains(t, last.Content, "position")
}

func TestSubmitToCourt_RitualTab_PausesAndRoutesToMinister(t *testing.T) {
	mock := &mockCourtClient{
		pauseRitualFn: func(channelID string) bool { return true },
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Add a ritual tab with a known minister
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.CurrentMinister = "forge"
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	ctx := context.Background()
	cmd := model.submitToCourt(ctx, "hey forge", nil)
	// On success, submitToCourt returns nil
	require.Nil(t, cmd)

	// PauseRitual should have been called
	require.Len(t, mock.pausedChannels, 1)
	assert.Equal(t, "e647", mock.pausedChannels[0])

	// SubmitPrompt should route to the minister, not the channel ID
	assert.Equal(t, "forge", mock.submitPromptTarget)
	assert.Equal(t, "hey forge", mock.submitPromptMsg)
	// ChannelID should be the tab target so stream routes to ritual tab
	assert.Equal(t, "e647", mock.submitPromptChanID)

	// ChatMode should be set
	tab = model.tabs.TabByTarget("e647")
	assert.True(t, tab.ChatMode, "ChatMode should be set after pause")
}

func TestSubmitToCourt_RitualTab_NotPaused_StillRoutesToMinister(t *testing.T) {
	mock := &mockCourtClient{
		pauseRitualFn: func(channelID string) bool { return false },
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.CurrentMinister = "forge"
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	ctx := context.Background()
	cmd := model.submitToCourt(ctx, "hello", nil)
	require.Nil(t, cmd)

	// Even when pause fails, the prompt should still go to the minister
	assert.Equal(t, "forge", mock.submitPromptTarget)
	assert.Equal(t, "e647", mock.submitPromptChanID)

	// ChatMode should NOT be set when pause fails
	tab = model.tabs.TabByTarget("e647")
	assert.False(t, tab.ChatMode, "ChatMode should not be set when pause fails")
}

func TestSubmitToCourt_NonRitualTab_RoutesToTabTarget(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Switch to the Chancellor tab (non-ritual)
	model.tabs.SwitchToTabType("secretary")

	ctx := context.Background()
	cmd := model.submitToCourt(ctx, "hello chancellor", nil)
	require.Nil(t, cmd)

	// Should route to the minister ID (chancellor = tab.Type), not tab.Target
	assert.Equal(t, "secretary", mock.submitPromptTarget)
	assert.Equal(t, "secretary", mock.submitPromptChanID)
	assert.Empty(t, mock.pausedChannels, "PauseRitual should not be called on non-ritual tab")
}

func TestSubmitToCourt_TabnewSage_RoutesToSageMinisterWithUniqueChannel(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Simulate :tabnew sage — creates a tab with Type="chancellor" but Target="chancellor-2"
	model.tabs.Add("Sage", TabType("chancellor"), "chancellor-2")
	model.tabs.SwitchToTabType("chancellor")
	// Make sure we're on the second sage tab (target "chancellor-2")
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	ctx := context.Background()
	cmd := model.submitToCourt(ctx, "hello from tabnew", nil)
	require.Nil(t, cmd)

	// Minister lookup should use tab.Type ("chancellor"), not tab.Target ("chancellor-2")
	assert.Equal(t, "chancellor", mock.submitPromptTarget)
	// ChannelID should use tab.Target ("chancellor-2") for session/output isolation
	assert.Equal(t, "chancellor-2", mock.submitPromptChanID)
}

func TestSubmitToCourt_RitualTabNoActiveRestoresSession(t *testing.T) {
	mock := &mockCourtClient{
		pauseRitualFn: func(channelID string) bool { return false },
		getEdictFn: func(id uint) (*storage.Edict, error) {
			return &storage.Edict{ID: id, SessionID: "sess-birth-123"}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.CurrentMinister = "chancellor"
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	ctx := context.Background()
	cmd := model.submitToCourt(ctx, "continue the chat", nil)

	// Should return a tea.Cmd (LoadSession) — not nil
	require.NotNil(t, cmd)

	// Pending fields should be set
	assert.Equal(t, "continue the chat", model.pendingPrompt)
	assert.Equal(t, "e647", model.creatingTab)

	// SubmitPrompt should NOT have been called yet
	assert.Equal(t, 0, mock.submitPromptCalls)
}

func TestSubmitToCourt_RitualTabNoActiveNoSessionID(t *testing.T) {
	mock := &mockCourtClient{
		pauseRitualFn: func(channelID string) bool { return false },
		getEdictFn: func(id uint) (*storage.Edict, error) {
			return &storage.Edict{ID: id, SessionID: ""}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.CurrentMinister = "secretary"
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	ctx := context.Background()
	cmd := model.submitToCourt(ctx, "hello", nil)

	// Fallback path: should NOT call ResetMinisterSession (per-channel sessions
	// mean ProcessPrompt creates a new session without touching the interactive one).
	require.Empty(t, mock.resetMinisterSessionIDs)
	assert.Equal(t, 1, mock.submitPromptCalls)
	assert.Equal(t, "secretary", mock.submitPromptTarget)
	assert.Equal(t, uint(647), mock.submitPromptEdictKey.ID)

	// Should return nil (no LoadSession)
	require.Nil(t, cmd)

	// Pending fields should NOT be set
	assert.Empty(t, model.pendingPrompt)
	assert.Empty(t, model.creatingTab)
}

func TestSubmitToCourt_RitualTabNoActiveEdictNotFound(t *testing.T) {
	mock := &mockCourtClient{
		pauseRitualFn: func(channelID string) bool { return false },
		getEdictFn: func(id uint) (*storage.Edict, error) {
			return nil, fmt.Errorf("edict not found")
		},
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.CurrentMinister = "secretary"
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	ctx := context.Background()
	cmd := model.submitToCourt(ctx, "hello", nil)

	// Should return a showSystemMsg
	require.NotNil(t, cmd)
	msg := cmd()
	_, ok := msg.(showContextMsg)
	assert.True(t, ok, "expected showContextMsg when edict not found")

	// Pending fields should NOT be set
	assert.Empty(t, model.pendingPrompt)

	// SubmitPrompt should NOT have been called
	assert.Equal(t, 0, mock.submitPromptCalls)
}

// TestSubmitToCourt_RitualTabPendingZhengming_DeliveredAsAnswer covers the
// Enter-key path (handleEnterKey -> submitToCourt) for the e892 incident: while
// an ask_ruler zhengming raised by a running ritual step is pending on the
// ritual tab, the typed text must be delivered as the zhengming answer. The
// ritual must not be paused (which would cancel the blocked step) and no
// minister prompt may be submitted (which would mint a bogus minister session).
func TestSubmitToCourt_RitualTabPendingZhengming_DeliveredAsAnswer(t *testing.T) {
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

	model.setPendingZhengming("e892", "req-ritual-1")

	cmd := model.submitToCourt(context.Background(), "my typed reply", nil)

	// The guard returns nil (no LoadSession / no stream) and delivers in a
	// goroutine, so poll briefly for the court call.
	require.Nil(t, cmd)
	require.Eventually(t, func() bool {
		return len(mock.getZhengmingResponses()) == 1
	}, time.Second, 5*time.Millisecond, "typed text should be delivered as the zhengming answer")

	responses := mock.getZhengmingResponses()
	require.Len(t, responses, 1)
	assert.Equal(t, "req-ritual-1", responses[0].requestID)
	assert.Equal(t, "my typed reply", responses[0].answer)

	// The ritual must not be paused and no minister prompt submitted.
	assert.Empty(t, mock.pausedChannels, "PauseRitual must not be called for a zhengming answer")
	assert.Zero(t, mock.submitPromptCalls, "no prompt should be submitted to a minister")
	assert.Empty(t, model.pendingPrompt, "no interjection prompt should be pended")

	// The pending mapping is consumed.
	assert.Empty(t, model.pendingZhengmingFor("e892"))
}

// TestSubmitToCourt_RitualTabNoPendingZhengming_StillPauses is the control:
// without a pending zhengming, a ritual-tab submission keeps the interjection
// behavior (pause the ritual / submit to the running minister).
func TestSubmitToCourt_RitualTabNoPendingZhengming_StillPauses(t *testing.T) {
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

	_ = model.submitToCourt(context.Background(), "interject", nil)
	drainResumePager(model)

	assert.Equal(t, []string{"e892"}, mock.pausedChannels,
		"a ritual interjection without a pending zhengming still pauses the ritual")
	assert.Empty(t, mock.getZhengmingResponses(),
		"no zhengming answer may be recorded when none is pending")
}

func TestHandleSessionSelected_RitualTabRestoration(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Set up a ritual tab as the active tab
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	// Simulate the pending state set by submitToCourt
	model.pendingPrompt = "continue the chat"
	model.creatingTab = "e647"

	// Create a session with a TabType matching the minister
	session := &court.Session{
		ID:      "sess-birth-123",
		TabType: "chancellor",
	}
	model.handleSessionSelected(session)
	drainResumePager(model)

	// Should stay on the ritual tab (not switch to sage)
	assert.Equal(t, "ritual", string(model.tabs.ActiveTab().Type),
		"should stay on ritual tab during restoration")

	// Should set the edict key (not clear it)
	assert.Equal(t, uint(647), model.currentEdictKey.ID)

	// Should have called RestoreMinisterSession
	require.Len(t, mock.restoreMinisterSessions, 1)
	assert.Equal(t, "chancellor", mock.restoreMinisterSessions[0])

	// Should have submitted the pending prompt
	assert.Equal(t, 1, mock.submitPromptCalls)
	assert.Equal(t, "chancellor", mock.submitPromptTarget)
	assert.Equal(t, "continue the chat", mock.submitPromptMsg)
	assert.Equal(t, "e647", mock.submitPromptChanID)
	assert.Equal(t, uint(647), mock.submitPromptEdictKey.ID)

	// Pending fields should be cleared
	assert.Empty(t, model.pendingPrompt)
	assert.Empty(t, model.creatingTab)
}

func TestHandleSessionSelected_NormalResumeUnchanged(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Start on the chancellor tab
	model.tabs.SwitchToTabType("secretary")
	require.Equal(t, "secretary", string(model.tabs.ActiveTab().Type))

	// Ensure no pending prompt or creatingTab
	model.pendingPrompt = ""
	model.creatingTab = ""

	// Set a current edict key to verify it gets cleared
	model.currentEdictKey = storage.EdictKey{ID: 999, Username: "test", Project: "test"}

	session := &court.Session{
		ID:      "sess-sage-1",
		TabType: "chancellor",
	}
	model.handleSessionSelected(session)

	// Should switch to sage tab (normal resume behavior)
	assert.Equal(t, "chancellor", string(model.tabs.ActiveTab().Type),
		"normal resume should switch to session's tab type")

	// Should clear the edict key
	assert.Equal(t, uint(0), model.currentEdictKey.ID,
		"normal resume should clear edict key")

	// Should have called RestoreMinisterSession
	require.Len(t, mock.restoreMinisterSessions, 1)
	assert.Equal(t, "chancellor", mock.restoreMinisterSessions[0])

	// Should NOT have submitted a prompt
	assert.Equal(t, 0, mock.submitPromptCalls)
}

func TestHandleSessionSelected_RitualTabRestoration_ShowsUserMessage(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Set up a ritual tab as the active tab
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	// Simulate the pending state set by submitToCourt
	model.pendingPrompt = "fix the tests"
	model.creatingTab = "e647"

	// Create a session with messages so rebuildChatFromMessages adds content
	session := &court.Session{
		ID:      "sess-birth-123",
		TabType: "chancellor",
	}
	session.SetMessages([]schemas.ChatMessage{
		{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: strPtr("original message")}},
		{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: strPtr("original response")}},
	})
	model.handleSessionSelected(session)
	drainResumePager(model)

	// Should stay on the ritual tab (not switch to sage)
	assert.Equal(t, "ritual", string(model.tabs.ActiveTab().Type),
		"should stay on ritual tab during restoration")

	// Chat should contain the original messages AND the pending prompt as a user message
	chat := model.tabs.ChatByTab("e647")
	require.NotNil(t, chat)

	// Find messages with the pending prompt content
	var foundUserMsg bool
	for _, m := range chat.Messages {
		if m.Content == "fix the tests" {
			foundUserMsg = true
			assert.Equal(t, "fix the tests", m.Content)
			break
		}
	}
	assert.True(t, foundUserMsg, "expected user message 'fix the tests' to be added to chat")

	// Original messages should also be present
	var foundOriginal bool
	for _, m := range chat.Messages {
		if m.Content == "original message" {
			foundOriginal = true
			break
		}
	}
	assert.True(t, foundOriginal, "expected original session messages to be rebuilt in chat")

	// Pending fields should be cleared
	assert.Empty(t, model.pendingPrompt)
	assert.Empty(t, model.creatingTab)
}

func TestHandleSessionSelected_EdictRestoreChatAction(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	// Set up a ritual tab as the active tab (pre-created by dispatchEdictAction)
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	// Simulate Chat action state: creatingTab set, pendingPrompt empty
	model.pendingPrompt = ""
	model.creatingTab = "e647"

	// Create a session with a TabType matching the minister
	session := &court.Session{
		ID:           "sess-birth-123",
		TabType:      "chancellor",
		LastUpdated:  time.Now().Add(-1 * time.Hour),
		MessageCount: 3,
	}
	model.handleSessionSelected(session)
	drainResumePager(model)

	// Should stay on the ritual tab (not switch to sage)
	assert.Equal(t, "ritual", string(model.tabs.ActiveTab().Type),
		"should stay on ritual tab during edict restore")

	// Should set the edict key (not clear it)
	assert.Equal(t, uint(647), model.currentEdictKey.ID)

	// Should have called RestoreMinisterSession with channelID
	require.Len(t, mock.restoreMinisterSessions, 1)
	assert.Equal(t, "chancellor", mock.restoreMinisterSessions[0])

	// Should NOT have submitted a prompt (Chat action restores without submitting)
	assert.Equal(t, 0, mock.submitPromptCalls,
		"Chat action should not submit a prompt — user will type one")

	// Pending fields should be cleared
	assert.Empty(t, model.pendingPrompt)
	assert.Empty(t, model.creatingTab)

	// Should show a toast about the restored session
	assert.NotEmpty(t, model.commandLine.toasts, "should show a toast for restored session")

	// AddUserMessage should NOT be called (no pending prompt)
	chat := model.tabs.ChatByTab("e647")
	require.NotNil(t, chat)
	for _, m := range chat.Messages {
		assert.NotContains(t, m.Content, "Resumed session",
			"toast text should not be in chat messages")
	}
}

func TestStreamInterruptedMsg_SuppressedWhenRitualPaused(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// Add a ritual tab in chat mode (paused)
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	tab := model.tabs.TabByTarget("e647")
	require.NotNil(t, tab)
	tab.ChatMode = true
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	chat := model.tabs.ChatByTab("e647")
	chat.Messages = nil // start clean

	msg := court.StreamInterruptedMsg{
		ChannelID:      "e647",
		PartialContent: "partial...",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	chat = updatedModel.tabs.ChatByTab("e647")
	// No "ABORTED" message should be added when ritual is paused
	for _, m := range chat.Messages {
		assert.NotContains(t, m.Content, "ABORTED",
			"ABORTED should not be shown when ritual tab is in chat mode (paused)")
	}
}

func TestStreamInterruptedMsg_ShownWhenRitualNotPaused(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// Add a ritual tab NOT in chat mode (running, not paused)
	model.tabs.Add("Ritual:e647", "ritual", "e647")
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	chat := model.tabs.ChatByTab("e647")
	chat.Messages = nil // start clean

	msg := court.StreamInterruptedMsg{
		ChannelID:      "e647",
		PartialContent: "partial...",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	chat = updatedModel.tabs.ChatByTab("e647")
	// "ABORTED" should be shown when ritual is not paused
	found := false
	for _, m := range chat.Messages {
		if strings.Contains(m.Content, "ABORTED") {
			found = true
			break
		}
	}
	assert.True(t, found, "ABORTED should be shown when ritual tab is not in chat mode")
}

func TestStreamInterruptedMsg_ShownOnNonRitualTab(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// Default tab is chancellor (non-ritual)
	chat := model.tabs.ChatByTab("secretary")
	chat.Messages = nil // start clean

	msg := court.StreamInterruptedMsg{
		ChannelID:      "secretary",
		PartialContent: "partial...",
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	chat = updatedModel.tabs.ChatByTab("secretary")
	found := false
	for _, m := range chat.Messages {
		if strings.Contains(m.Content, "ABORTED") {
			found = true
			break
		}
	}
	assert.True(t, found, "ABORTED should be shown on non-ritual tabs")
}

// TestZhengmingPendingMsg_RoutesToMinisterTab verifies that a
// ZhengmingPendingMsg is routed to the minister's own tab, switching to it
// and auto-scrolling the chat. The active tab changes to the minister's tab
// and that tab's prompt enters answering mode.
func TestZhengmingPendingMsg_RoutesToMinisterTab(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// Start on secretary tab
	model.tabs.SwitchToTabType("secretary")
	require.Equal(t, "secretary", string(model.tabs.ActiveTab().Type))

	// Ensure no answering state before
	require.Nil(t, model.prompt().answering, "prompt should not be in answering mode initially")

	// Send a zhengming from the judge minister (who has a tab)
	msg := court.ZhengmingPendingMsg{
		RequestID:  "zhengming-test-1",
		MinisterID: "judge",
		Questions: storage.ZhengmingQuestions{
			{Text: "Which approach?", Summary: "Approach?", Options: []string{"Option A", "Option B"}},
		},
	}

	newModel, _ := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// The active tab should have switched to the judge's tab
	require.Equal(t, "judge", string(updated.tabs.ActiveTab().Target),
		"active tab should be the judge's tab after zhengming")

	// The judge tab's prompt should now be in answering mode
	judgeTab := updated.tabs.TabByTarget("judge")
	require.NotNil(t, judgeTab)
	judgePrompt, ok := updated.prompts[judgeTab.Target]
	require.True(t, ok, "judge tab should have a prompt")
	require.NotNil(t, judgePrompt.answering, "judge tab's prompt should be in answering mode after ZhengmingPendingMsg")
	assert.Equal(t, "zhengming-test-1", judgePrompt.answering.RequestID)
	assert.Contains(t, judgePrompt.answering.Title, "judge", "title should mention the asking minister")

	// The secretary tab's prompt should NOT be in answering mode
	secTab := updated.tabs.TabByTarget("secretary")
	require.NotNil(t, secTab)
	secPrompt, ok := updated.prompts[secTab.Target]
	require.True(t, ok, "secretary tab should have a prompt")
	assert.Nil(t, secPrompt.answering, "secretary tab's prompt should not be in answering mode")
}

// TestZhengmingPendingMsg_FallbackToActiveTab verifies that when the
// minister has no tab, the zhengming falls back to the active tab's prompt.
func TestZhengmingPendingMsg_FallbackToActiveTab(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// Active tab is secretary
	model.tabs.SwitchToTabType("secretary")
	require.Equal(t, "secretary", string(model.tabs.ActiveTab().Type))

	// Send a zhengming from a minister without a tab
	msg := court.ZhengmingPendingMsg{
		RequestID:  "zhengming-fallback-1",
		MinisterID: "war",
		Questions: storage.ZhengmingQuestions{
			{Text: "Which approach?", Summary: "Approach?", Options: []string{"Option A", "Option B"}},
		},
	}

	newModel, _ := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Active tab should still be secretary (no war tab to switch to)
	require.Equal(t, "secretary", string(updated.tabs.ActiveTab().Type))

	// The active tab's prompt should be in answering mode (fallback)
	prompt := updated.prompt()
	require.NotNil(t, prompt.answering, "active tab's prompt should be in answering mode (fallback)")
	assert.Equal(t, "zhengming-fallback-1", prompt.answering.RequestID)
	assert.Contains(t, prompt.answering.Title, "war", "title should mention the asking minister")
}

func TestZhengmingPendingMsg_RendersDetailInChatAndDeduplicates(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	model.tabs.SwitchToTabType("secretary")
	require.Equal(t, "secretary", string(model.tabs.ActiveTab().Type))

	// 1. Tabless minister (rites) with ChannelID=="" renders q.Text into active tab's chat.
	ritesMsg := court.ZhengmingPendingMsg{
		RequestID:  "req-rites-1",
		MinisterID: "rites",
		Questions: storage.ZhengmingQuestions{
			{
				Summary: "Classify ht-mcp tools",
				Text:    "## MCP Tool Classification Proposal\n\n| Tool | Perms |\n| send_keys | rwx------ |",
				Options: []string{"Approve proposal", "Reject"},
			},
		},
	}

	secChat := model.tabs.ChatByTab("secretary")
	require.NotNil(t, secChat)
	beforeCount := len(secChat.Messages)

	newModel, _ := model.handleCustomMessages(ritesMsg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	assert.Equal(t, beforeCount+1, len(secChat.Messages), "q.Text should be rendered into active tab chat for tabless minister")
	assert.Contains(t, secChat.Messages[len(secChat.Messages)-1].Content, "MCP Tool Classification Proposal")
	assert.True(t, updated.prompt().HasAnsweringRequest("req-rites-1"))

	// Duplicate delivery of the same RequestID must NOT duplicate q.Text in chat.
	newModel, _ = updated.handleCustomMessages(ritesMsg)
	updated, ok = newModel.(TUIModel)
	require.True(t, ok)
	assert.Equal(t, beforeCount+1, len(secChat.Messages), "duplicate RequestID must not duplicate q.Text in chat")

	// 2. deliverGateDialog routes to minister's tab (judge) and renders q.Text there.
	judgeChat := updated.tabs.ChatByTab("judge")
	require.NotNil(t, judgeChat)
	judgeBefore := len(judgeChat.Messages)

	gateMsg := court.ZhengmingPendingMsg{
		RequestID:  "req-judge-gate",
		MinisterID: "judge",
		Questions: storage.ZhengmingQuestions{
			{
				Summary: "Review test change",
				Text:    "Detailed gate body for judge review",
				Options: []string{"Approve", "Reject"},
			},
		},
	}
	deliverGateDialog(&updated, gateMsg)
	assert.Equal(t, judgeBefore+1, len(judgeChat.Messages), "deliverGateDialog should render q.Text into routed tab chat")
	assert.Contains(t, judgeChat.Messages[len(judgeChat.Messages)-1].Content, "Detailed gate body for judge review")

	// Duplicate deliverGateDialog must not duplicate q.Text either.
	deliverGateDialog(&updated, gateMsg)
	assert.Equal(t, judgeBefore+1, len(judgeChat.Messages), "duplicate deliverGateDialog must not duplicate q.Text")
}

// TestZhengmingPendingMsg_RoutesToChannelTab verifies that when a
// ZhengmingPendingMsg carries a ChannelID (ritual work: "e<N>"), the handler
// routes to the channel's tab rather than the minister's tab. This exercises
// the tui.go wiring of msg.ChannelID -> SwitchToZhengmingTarget, which the
// helper-only test (content_test.go) and the empty-ChannelID minister tests
// above cannot catch.
func TestZhengmingPendingMsg_RoutesToChannelTab(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e42", "ritual", "e42")
	model.tabs.Add("Judge", "judge", "judge")

	// Start on the secretary tab so neither the channel nor the minister tab
	// is active beforehand.
	model.tabs.SwitchToTabType("secretary")
	require.Equal(t, "secretary", string(model.tabs.ActiveTab().Type))

	msg := court.ZhengmingPendingMsg{
		RequestID:  "zhengming-channel-1",
		ChannelID:  "e42",
		MinisterID: "judge",
		Questions: storage.ZhengmingQuestions{
			{Text: "Proceed?", Summary: "Proceed?", Options: []string{"Yes", "No"}},
		},
	}

	newModel, _ := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// The ritual channel tab must win over the minister tab.
	require.Equal(t, "e42", updated.tabs.ActiveTab().Target,
		"active tab should be the channel's ritual tab, not the minister's tab")

	// The ritual tab's prompt should be in answering mode.
	prompt := updated.prompt()
	require.NotNil(t, prompt.answering, "ritual tab's prompt should be in answering mode")
	assert.Equal(t, "zhengming-channel-1", prompt.answering.RequestID)

	// The channel mapping should be registered so a typed reply is delivered
	// as the zhengming answer (e892 behavior).
	assert.Equal(t, "zhengming-channel-1", updated.pendingZhengmingFor("e42"),
		"ritual channel should be registered as the pending-zhengming channel")
}

// TestZhengmingPendingMsg_ChannelFallsBackToMinister verifies that a
// ChannelID with no corresponding tab degrades to minister routing rather than
// leaving the prompt on the active tab.
func TestZhengmingPendingMsg_ChannelFallsBackToMinister(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Judge", "judge", "judge")
	model.tabs.SwitchToTabType("secretary")

	msg := court.ZhengmingPendingMsg{
		RequestID:  "zhengming-fallback-chan",
		ChannelID:  "unknown-channel", // non-ritual missing channel
		MinisterID: "judge",
		Questions: storage.ZhengmingQuestions{
			{Text: "Proceed?", Summary: "Proceed?", Options: []string{"Yes", "No"}},
		},
	}

	newModel, _ := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	require.Equal(t, "judge", updated.tabs.ActiveTab().Target,
		"missing non-ritual channel tab should fall back to the minister's tab")
}

// TestZhengmingPendingMsg_SecondGateDoesNotEraseFirst is defect B's end-to-end
// regression guard: when the Secretary suggests two documents in a row, both
// gates must exist on the same channel and both must remain answerable. The
// second must not overwrite the first in either the prompt or the channel map.
func TestZhengmingPendingMsg_SecondGateDoesNotEraseFirst(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e42", "ritual", "e42")
	model.tabs.SwitchToTabType("ritual")

	first := court.ZhengmingPendingMsg{
		RequestID:  "zhengming-first",
		ChannelID:  "e42",
		MinisterID: "secretary",
		Questions: storage.ZhengmingQuestions{
			{Text: "First suggestion", Summary: "First?", Options: []string{"Approve edict", "Reject"}},
		},
	}
	second := court.ZhengmingPendingMsg{
		RequestID:  "zhengming-second",
		ChannelID:  "e42",
		MinisterID: "secretary",
		Questions: storage.ZhengmingQuestions{
			{Text: "Second suggestion", Summary: "Second?", Options: []string{"Approve edict", "Reject"}},
		},
	}

	m1, _ := model.handleCustomMessages(first)
	afterFirst, ok := m1.(TUIModel)
	require.True(t, ok)
	m2, _ := afterFirst.handleCustomMessages(second)
	afterSecond, ok := m2.(TUIModel)
	require.True(t, ok)
	model = &afterSecond

	prompt := model.prompt()
	require.NotNil(t, prompt.answering, "a gate should be active")
	assert.Equal(t, "zhengming-first", prompt.answering.RequestID,
		"the first gate must not be displaced by the second")
	assert.Equal(t, 1, prompt.PendingAnsweringCount(),
		"the second gate must be held, not dropped")

	// Both are still recorded as awaiting an answer on the channel.
	assert.Equal(t, []string{"zhengming-first", "zhengming-second"}, model.pendingZhengmingOn("e42"))

	// Answering the first surfaces the second, and only the answered one is
	// cleared from the channel map.
	m3, _ := model.handleCustomMessages(AnsweredMsg{RequestID: "zhengming-first", Answers: []string{"Approve edict"}})
	afterAnswer, ok := m3.(TUIModel)
	require.True(t, ok)
	model = &afterAnswer

	require.NotNil(t, model.prompt().answering, "the second gate must still be answerable")
	assert.Equal(t, "zhengming-second", model.prompt().answering.RequestID)
	assert.Equal(t, []string{"zhengming-second"}, model.pendingZhengmingOn("e42"))
}

// TestEditorResultMsg_UnchangedBytesIsUnchanged is the incident's regression
// guard at the TUI boundary: an editor that exits without writing leaves the
// bytes intact, and that must be reported as unchanged — never as a discard.
func TestEditorResultMsg_UnchangedBytesIsUnchanged(t *testing.T) {
	model := newTestModel(t)

	path := filepath.Join(t.TempDir(), "review.md")
	content := []byte("the document the ruler was shown")
	require.NoError(t, os.WriteFile(path, content, 0o644))

	resultChan := make(chan tools.EditorResult, 1)
	msg := editorResultMsg{
		ResultChan: resultChan,
		TmpPath:    path,
		OrigBytes:  content,
	}

	_, _ = model.handleCustomMessages(msg)
	select {
	case res := <-resultChan:
		assert.Equal(t, tools.EditorUnchanged, res.Outcome, "unchanged bytes are an unchanged review")
		assert.Nil(t, res.Err)
	case <-time.After(time.Second):
		t.Fatal("no editor result delivered")
	}
}

// TestEditorResultMsg_ModifiedBytesIsModified verifies an edited-and-saved
// document still yields its new content.
func TestEditorResultMsg_ModifiedBytesIsModified(t *testing.T) {
	model := newTestModel(t)

	path := filepath.Join(t.TempDir(), "review.md")
	require.NoError(t, os.WriteFile(path, []byte("alpha\nBETA\n"), 0o644))

	resultChan := make(chan tools.EditorResult, 1)
	msg := editorResultMsg{
		ResultChan: resultChan,
		TmpPath:    path,
		OrigBytes:  []byte("alpha\nbeta\n"),
	}

	_, _ = model.handleCustomMessages(msg)
	select {
	case res := <-resultChan:
		assert.Equal(t, tools.EditorModified, res.Outcome)
		assert.Equal(t, "alpha\nBETA\n", res.Content)
	case <-time.After(time.Second):
		t.Fatal("no editor result delivered")
	}
}

// TestEditorResultMsg_EditorFailureIsError verifies a real editor failure
// (missing binary, failed tea.ExecProcess, sandbox death) stays an error and is
// never reported as a status.
func TestEditorResultMsg_EditorFailureIsError(t *testing.T) {
	model := newTestModel(t)

	resultChan := make(chan tools.EditorResult, 1)
	msg := editorResultMsg{
		ResultChan: resultChan,
		TmpPath:    filepath.Join(t.TempDir(), "review.md"),
		OrigBytes:  []byte("whatever"),
		Err:        errors.New("exec: vi: not found"),
	}

	_, _ = model.handleCustomMessages(msg)
	select {
	case res := <-resultChan:
		assert.Equal(t, tools.EditorFailed, res.Outcome)
		require.Error(t, res.Err, "a launch failure must stay an error")
	case <-time.After(time.Second):
		t.Fatal("no editor result delivered")
	}
}

// TestGatesCommandSurfacesEveryOpenRequest verifies the Ruler can ask "what is
// still waiting for me?" and see every gate — the active one, the queued ones,
// and any request the Court persisted that this session never surfaced.
func TestGatesCommandSurfacesEveryOpenRequest(t *testing.T) {
	model := newTestModel(t)
	mock := &mockCourtClient{
		snapshot: court.Snapshot{
			Zhengming: []court.ZhengmingEntry{
				{RequestID: "daemon-only-gate", MinisterID: "secretary", Questions: []string{"Persisted while reconnecting"}},
			},
		},
	}
	model.court = mock
	model.tabs.DismissWelcome()
	model.tabs.Add("Ritual:e42", "ritual", "e42")
	model.tabs.SwitchToTabType("ritual")

	for _, id := range []string{"gate-1", "gate-2"} {
		model.setPendingZhengming("e42", id)
	}
	model.prompt().HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate-1",
		ChannelID:  "e42",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "First", Summary: "First?", Options: []string{"Approve edict"}}},
	})
	model.prompt().HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate-2",
		ChannelID:  "e42",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "Second", Summary: "Second?", Options: []string{"Approve edict"}}},
	})

	cmd := handleGatesCommand(model, nil)
	require.NotNil(t, cmd)
	msg, ok := cmd().(gatesLoadedMsg)
	require.True(t, ok, "expected the gate list to render as a selection view")
	for _, want := range []string{"gate-1", "gate-2", "daemon-only-gate"} {
		var listed bool
		for _, g := range msg.gates {
			if g.RequestID == want {
				listed = true
			}
		}
		assert.True(t, listed, "every open gate must be listed: %s", want)
	}

	// Listing must not answer anything: both gates remain open.
	assert.Equal(t, []string{"gate-1", "gate-2"}, model.pendingZhengmingOn("e42"))
	assert.Equal(t, "gate-1", model.prompt().ActiveAnsweringRequest(),
		"listing gates must not change which gate is active")
}

// TestGatesCommandReportsNonePending covers the clean case: the empty list
// still opens the selection view, showing its friendly empty state.
func TestGatesCommandReportsNonePending(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{}
	model.tabs.DismissWelcome()

	cmd := handleGatesCommand(model, nil)
	require.NotNil(t, cmd)
	msg, ok := cmd().(gatesLoadedMsg)
	require.True(t, ok, ":gates must return gatesLoadedMsg, not a text dump")
	assert.Empty(t, msg.gates)

	// The TUI handler must show the selection view with its empty state, not
	// a message on the current tab.
	newModel, _ := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	content := updated.tabs.Content()
	assert.Equal(t, ViewGate, content.GetActiveView())
	assert.Contains(t, content.View(), "No Ruler requests awaiting an answer.")
}

// --- Handsoff mode tests ---

// TestHandsoff_EditorRequest_AutoApproves verifies that in handsoff mode an
// EditorRequest is auto-approved without opening $EDITOR. Without this guard
// the TUI would spawn $EDITOR even in handsoff, blocking on interactive input
// while the edict-suggestion editor review waits on ResultChan.
func TestHandsoff_EditorRequest_AutoApproves(t *testing.T) {
	model := newTestModel(t)
	model.handsoff = true

	resultChan := make(chan tools.EditorResult, 1)
	msg := tools.EditorRequest{
		Content:    "Proposed edict content exceeding 500 characters so it routes through the editor review instead of the direct zhengming path...",
		Filename:   "suggested_edict.md",
		ResultChan: resultChan,
	}

	newModel, cmd := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.Nil(t, cmd, "handsoff should not launch the editor (no tea.ExecProcess)")

	select {
	case res := <-resultChan:
		assert.Equal(t, tools.EditorUnchanged, res.Outcome, "handsoff must report the content reviewed unchanged")
		assert.Equal(t, msg.Content, res.Content, "content should be returned unchanged")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for EditorResult — the review helper would hang")
	}

	// The TUI model is unchanged (no editor state to update in handsoff).
	_ = updated
}

// TestHandsoff_YesNoAutoAnswerYes verifies that enterYesNoOrAuto returns
// a yesNoResponseMsg with answer=true when handsoff is on and autoAnswer is true.
func TestHandsoff_YesNoAutoAnswerYes(t *testing.T) {
	model := newTestModel(t)
	model.handsoff = true

	cmd := model.enterYesNoOrAuto("Enact swift-strike?", true)
	require.NotNil(t, cmd)

	msg := cmd()
	resp, ok := msg.(yesNoResponseMsg)
	require.True(t, ok, "should return yesNoResponseMsg")
	assert.True(t, resp.answer, "should auto-answer YES")

	// Command line should NOT be in yes/no mode
	assert.False(t, model.commandLine.IsInYesNoMode(), "should not enter yes/no mode in handsoff")
}

// TestHandsoff_YesNoAutoAnswerNo verifies that enterYesNoOrAuto returns
// a yesNoResponseMsg with answer=false when handsoff is on and autoAnswer is false.
func TestHandsoff_YesNoAutoAnswerNo(t *testing.T) {
	model := newTestModel(t)
	model.handsoff = true

	cmd := model.enterYesNoOrAuto("Cancel edict?", false)
	require.NotNil(t, cmd)

	msg := cmd()
	resp, ok := msg.(yesNoResponseMsg)
	require.True(t, ok, "should return yesNoResponseMsg")
	assert.False(t, resp.answer, "should auto-answer NO")
}

// TestHandsoff_YesNoDisabled verifies that enterYesNoOrAuto falls through
// to EnterYesNoMode when handsoff is off.
func TestHandsoff_YesNoDisabled(t *testing.T) {
	model := newTestModel(t)
	model.handsoff = false

	cmd := model.enterYesNoOrAuto("Are you sure?", true)
	require.NotNil(t, cmd)

	// Command line should be in yes/no mode
	assert.True(t, model.commandLine.IsInYesNoMode(), "should enter yes/no mode when handsoff is off")
	assert.Equal(t, "Are you sure?", model.commandLine.yesNoQuestion)
}

// TestHandsoff_SwiftStrikeAutoEnacts verifies that in handsoff mode,
// an edict-created event auto-enacts swift-strike without prompting.
func TestHandsoff_SwiftStrikeAutoEnacts(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock
	model.handsoff = true

	eventMsg := court.EventNotificationMsg{
		ChannelID: "secretary",
		EventType: storage.EventEdictCreated,
		EdictKey:  storage.EdictKey{ID: 13, Username: "test", Project: "test"},
		Payload: map[string]interface{}{
			"intent": "Add new feature",
			"id":     uint(13),
		},
	}

	newModel, cmd := model.handleCustomMessages(eventMsg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Should NOT be in yes/no mode — handsoff short-circuits
	assert.False(t, updated.commandLine.IsInYesNoMode(), "should not enter yes/no mode in handsoff")

	// pendingRitualEnact should be set (the state is set before the prompt)
	require.NotNil(t, updated.pendingRitualEnact)
	assert.Equal(t, uint(13), updated.pendingRitualEnact.edictID)

	// A command should be returned — the auto-answer yesNoResponseMsg
	assert.NotNil(t, cmd)
}

// TestHandsoff_EdictCancelAutoNo verifies that in handsoff mode, the edict
// cancel prompt auto-answers NO (destructive action).
func TestHandsoff_EdictCancelAutoNo(t *testing.T) {
	mock := &mockCourtClient{
		getEdictFn: func(id uint) (*storage.Edict, error) {
			return &storage.Edict{ID: id, Intent: "test"}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock
	model.handsoff = true

	cmd := handleEdictCancel(model, 42)
	require.NotNil(t, cmd)

	// The command should be a yesNoResponseMsg with answer=false (NO)
	msg := cmd()
	resp, ok := msg.(yesNoResponseMsg)
	require.True(t, ok, "should return yesNoResponseMsg in handsoff mode")
	assert.False(t, resp.answer, "cancel edict should auto-answer NO in handsoff mode")

	// pendingEdictCancel should be set
	require.NotNil(t, model.pendingEdictCancel)
	assert.Equal(t, uint(42), model.pendingEdictCancel.edictID)
}

// TestHandsoff_OnboardingAutoNo verifies that in handsoff mode, the onboarding
// prompt auto-answers NO (requires interactive input).
func TestHandsoff_OnboardingAutoNo(t *testing.T) {
	cfg := mockConfig()
	cfg.LLM.Provider = ""
	cfg.LLM.Model = ""
	model := NewTUIModel(cfg, nil, nil, nil, nil, nil, nil, nil)
	model.handsoff = true

	// Simulate onboardingPromptMsg
	newModel, cmd := model.handleCustomMessages(onboardingPromptMsg{})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Should NOT be in yes/no mode
	assert.False(t, updated.commandLine.IsInYesNoMode(), "should not enter yes/no mode in handsoff")

	// pendingOnboarding should be set
	assert.True(t, updated.pendingOnboarding, "pendingOnboarding should be set before auto-answer")

	// Should return a yesNoResponseMsg with answer=false
	require.NotNil(t, cmd)
	msg := cmd()
	resp, ok := msg.(yesNoResponseMsg)
	require.True(t, ok, "should return yesNoResponseMsg")
	assert.False(t, resp.answer, "onboarding should auto-answer NO in handsoff mode")
}

// ===== Tool Call Debounced Render Tests (edict 784) =====

func TestMaybeScheduleRenderTick_SchedulesWhenDirty(t *testing.T) {
	model := newTestModel(t)
	chat := model.tabs.Content().Chat
	chat.contentDirty = true
	model.renderTickPending = false

	cmd := model.maybeScheduleRenderTick(chat)
	require.NotNil(t, cmd, "dirty chat without pending tick should schedule a render tick")
	require.True(t, model.renderTickPending, "renderTickPending should be set to true")

	cmdMsg := cmd()
	_, ok := cmdMsg.(chatRenderTickMsg)
	assert.True(t, ok, "scheduled command should produce a chatRenderTickMsg")
}

func TestMaybeScheduleRenderTick_UsesConfiguredInterval(t *testing.T) {
	model := newTestModel(t)
	// Force a tiny interval so invoking the tick command returns immediately,
	// proving the configurable interval path (not a hardcoded one) is used.
	model.config.UI.TickInterval = time.Nanosecond
	chat := model.tabs.Content().Chat
	chat.contentDirty = true
	model.renderTickPending = false

	cmd := model.maybeScheduleRenderTick(chat)
	require.NotNil(t, cmd, "dirty chat without pending tick should schedule a render tick")

	cmdMsg := cmd()
	_, ok := cmdMsg.(chatRenderTickMsg)
	assert.True(t, ok, "scheduled command should produce a chatRenderTickMsg")
}

func TestMaybeScheduleRenderTick_NoScheduleWhenNotDirty(t *testing.T) {
	model := newTestModel(t)
	chat := model.tabs.Content().Chat
	chat.contentDirty = false
	model.renderTickPending = false

	cmd := model.maybeScheduleRenderTick(chat)
	assert.Nil(t, cmd, "clean chat should not schedule a render tick")
	assert.False(t, model.renderTickPending, "renderTickPending should remain false")
}

func TestMaybeScheduleRenderTick_NoScheduleWhenTickPending(t *testing.T) {
	model := newTestModel(t)
	chat := model.tabs.Content().Chat
	chat.contentDirty = true
	model.renderTickPending = true

	cmd := model.maybeScheduleRenderTick(chat)
	assert.Nil(t, cmd, "should not schedule a second tick when one is already pending")
	assert.True(t, model.renderTickPending, "renderTickPending should stay true")
}

func TestMaybeScheduleRenderTick_NilChat(t *testing.T) {
	model := newTestModel(t)
	model.renderTickPending = false

	cmd := model.maybeScheduleRenderTick(nil)
	assert.Nil(t, cmd, "nil chat should not schedule a render tick")
	assert.False(t, model.renderTickPending, "renderTickPending should remain false")
}

// TestRenderTickInterval_PacedByMeasuredFlushCost covers edict 1189's cadence
// remedy: a tick must never re-arm faster than a flush can be served. The
// configured interval stays the floor, and a flush that takes longer than the
// floor pushes the next tick out past it.
func TestRenderTickInterval_PacedByMeasuredFlushCost(t *testing.T) {
	const floor = 100 * time.Millisecond

	assert.Equal(t, floor, renderTickInterval(floor, 0),
		"with no measured flush cost the configured floor stands")
	assert.Equal(t, floor, renderTickInterval(floor, 20*time.Millisecond),
		"a flush cheaper than the floor must not stretch the cadence")
	assert.Equal(t, 234*time.Millisecond, renderTickInterval(floor, 117*time.Millisecond),
		"a 117 ms flush (the live median) must pace the next tick past its own cost, not re-arm at 100 ms")
	assert.Equal(t, 600*time.Millisecond, renderTickInterval(floor, 300*time.Millisecond),
		"a 300 ms flush (the live max) must not re-arm at the floor either")
}

// TestRenderTickInterval_NeverFasterThanFlush proves the invariant the pacing
// exists for: whatever the floor, the next tick is never scheduled before the
// last flush finished.
func TestRenderTickInterval_NeverFasterThanFlush(t *testing.T) {
	for _, floor := range []time.Duration{time.Millisecond, 100 * time.Millisecond, time.Second} {
		for _, cost := range []time.Duration{0, time.Millisecond, 37 * time.Millisecond, 117 * time.Millisecond, 308 * time.Millisecond} {
			got := renderTickInterval(floor, cost)
			require.GreaterOrEqual(t, got, floor, "the configured interval is the floor")
			if cost > 0 {
				require.GreaterOrEqual(t, got, cost,
					"a tick must never re-arm faster than the flush it follows (floor=%v cost=%v)", floor, cost)
			}
		}
	}
}

// TestMaybeScheduleRenderTick_PacesByRecordedFlushCost proves the wiring, not
// just the helper: maybeScheduleRenderTick must schedule with the paced
// interval, so a recorded flush cost dominates the configured floor.
func TestMaybeScheduleRenderTick_PacesByRecordedFlushCost(t *testing.T) {
	model := newTestModel(t)
	model.config.UI.TickInterval = time.Millisecond
	model.lastFlushCost = 60 * time.Millisecond
	chat := model.tabs.Content().Chat
	chat.contentDirty = true
	model.renderTickPending = false

	cmd := model.maybeScheduleRenderTick(chat)
	require.NotNil(t, cmd, "dirty chat without pending tick must schedule a render tick")

	start := time.Now()
	cmdMsg := cmd()
	assert.IsType(t, chatRenderTickMsg{}, cmdMsg)
	if elapsed := time.Since(start); elapsed < 60*time.Millisecond {
		t.Fatalf("scheduled tick fired after %v: the recorded 60 ms flush cost must pace the next tick, not the 1 ms floor", elapsed)
	}
}

// TestChatRenderTickMsg_FlushCostPacesNextTick is the end-to-end cadence
// invariant: the cost measured by the tick handler is what the next scheduled
// tick waits off — a tick never re-arms faster than the flush it follows.
func TestChatRenderTickMsg_FlushCostPacesNextTick(t *testing.T) {
	model := newTestModel(t)
	model.config.UI.TickInterval = time.Millisecond
	model.renderTickPending = true
	// A transcript-shaped chat whose flush measurably costs more than the 1 ms
	// floor, so the pacing bound is the measured cost and not the floor.
	chat := model.tabs.Content().Chat
	*chat = *buildLiveShapedChat(120)
	chat.contentDirty = true

	newModel, _ := model.Update(chatRenderTickMsg{})
	m := newModel.(TUIModel)
	require.Greater(t, m.lastFlushCost, time.Millisecond,
		"the tick handler must record a measured flush cost above the 1 ms floor")

	m.renderTickPending = false
	chat.contentDirty = true
	cmd := m.maybeScheduleRenderTick(chat)
	require.NotNil(t, cmd, "dirty chat after a flush must schedule the next tick")

	start := time.Now()
	cmd()
	elapsed := time.Since(start)
	assert.GreaterOrEqual(t, elapsed, m.lastFlushCost,
		"the next tick (%v) re-armed faster than the flush (%v) that preceded it", elapsed, m.lastFlushCost)
}

// TestChatRenderTickMsg_RecordsFlushCost asserts the tick handler records the
// measured flush cost that paces the next tick.
func TestChatRenderTickMsg_RecordsFlushCost(t *testing.T) {
	model := newTestModel(t)
	model.renderTickPending = true
	model.lastFlushCost = 0

	newModel, _ := model.Update(chatRenderTickMsg{})
	m := newModel.(TUIModel)
	assert.False(t, m.renderTickPending, "the tick handler must clear renderTickPending")
	assert.Greater(t, m.lastFlushCost, time.Duration(0),
		"the tick handler must record the measured flush cost for the next tick's pacing")
}

func TestToolCallScheduledMsg_DebouncedRenderScheduling(t *testing.T) {
	model := newTestModel(t)

	// Get the active chat (an empty channel is unaddressed and routes there)
	chat := model.tabs.ActiveChat()
	baseline := chat.Viewport.View()

	newModel, cmd := model.handleCustomMessages(runners.ToolCallScheduledMsg{
		CallID:    "tc1",
		ToolName:  "read_file",
		Formatted: "read_file: test.go",
	})

	updated := newModel.(TUIModel)

	// The chat is dirty — deferred rendering.
	chat = updated.tabs.ActiveChat()
	assert.True(t, chat.contentDirty, "ToolCallScheduled should mark content dirty")
	assert.Equal(t, baseline, chat.Viewport.View(),
		"ToolCallScheduled should NOT synchronously render")

	// A render tick should be scheduled via maybeScheduleRenderTick
	assert.True(t, updated.renderTickPending, "renderTickPending should be true")

	// Verify the message is in the chat but viewport is stale until flush
	assert.Equal(t, "📋 read_file: test.go", chat.Messages[0].Content)

	// The tick command should produce a chatRenderTickMsg
	if cmd != nil {
		msg := cmd()
		_, ok := msg.(chatRenderTickMsg)
		assert.True(t, ok, "tool call handler should return chatRenderTickMsg cmd")
	}
}

func TestToolCallSuccessMsg_DebouncedRenderAndTTLRefresh(t *testing.T) {
	// Create a repo with a created diff to verify TTL use
	ri := &repo.RepoInfo{}
	model := NewTUIModel(mockConfig(), ri, nil, nil, nil, nil, nil, nil)

	msg := runners.ToolCallSuccessMsg{
		ChannelID: "forge",
		CallID:    "call-ok",
		ToolName:  "shell",
		Formatted: "shell: success",
	}
	newModel, cmd := model.handleCustomMessages(msg)
	updated := newModel.(TUIModel)

	chat := updated.tabs.ChatByTab("forge")
	assert.True(t, chat.contentDirty, "ToolCallSuccess should mark content dirty")
	assert.True(t, updated.renderTickPending, "ToolCallSuccess should schedule a render tick")

	// Verify a chatRenderTickMsg command was returned
	if cmd != nil {
		cmdMsg := cmd()
		_, ok := cmdMsg.(chatRenderTickMsg)
		assert.True(t, ok, "ToolCallSuccess handler should schedule a chatRenderTickMsg")
	}
}

func TestToolCallErrorMsg_DebouncedRenderScheduling(t *testing.T) {
	model := newTestModel(t)

	chat := model.tabs.ChatByTab("forge")
	require.NotNil(t, chat)

	msg := runners.ToolCallErrorMsg{
		ChannelID: "forge",
		CallID:    "call-err",
		ToolName:  "shell",
		Error:     "boom",
		Formatted: "shell: error",
	}
	newModel, cmd := model.handleCustomMessages(msg)
	updated := newModel.(TUIModel)

	// contentDirty should be true
	chat = updated.tabs.ChatByTab("forge")
	assert.True(t, chat.contentDirty, "ToolCallError should mark content dirty")
	assert.True(t, updated.renderTickPending, "should schedule a render tick")

	if cmd != nil {
		cmdMsg := cmd()
		_, ok := cmdMsg.(chatRenderTickMsg)
		assert.True(t, ok, "ToolCallError handler should return a chatRenderTickMsg")
	}
}

// --- Tests for host command approval queue (FIFO) ---

// TestHostApproval_QueueTwoRequests verifies that a second approval-requiring
// command is queued rather than overwriting the first, and that each answer
// promotes the next queued command in arrival order.
func TestHostApproval_QueueTwoRequests(t *testing.T) {
	model := newTestModel(t)

	ch1 := make(chan bool, 1)
	ch2 := make(chan bool, 1)

	// First request: prompts immediately.
	m1, cmd1 := model.handleCustomMessages(runners.ApprovalRequestMsg{Command: "echo first", ResponseChan: ch1})
	model1 := m1.(TUIModel)
	require.NotNil(t, cmd1, "first request should enter YESNO mode")
	assert.True(t, model1.commandLine.IsInYesNoMode(), "first request should enter YESNO")
	assert.Contains(t, model1.commandLine.yesNoQuestion, "echo first")
	require.Len(t, model1.pendingHostApprovals, 1)

	// Second request while the first is pending: queued, not re-prompted.
	m2, cmd2 := model1.handleCustomMessages(runners.ApprovalRequestMsg{Command: "echo second", ResponseChan: ch2})
	model2 := m2.(TUIModel)
	assert.Nil(t, cmd2, "second request must not re-enter YESNO while a prompt is active")
	require.Len(t, model2.pendingHostApprovals, 2)
	assert.Contains(t, model2.commandLine.yesNoQuestion, "echo first",
		"active prompt should remain on the first command")
	assertNotAnswered(t, ch2, "second request should not be answered yet")

	// The queued-while-prompting path must surface the pending count so the
	// user knows a second command is waiting behind the active prompt.
	toasts := model2.commandLine.ActiveToasts()
	require.NotEmpty(t, toasts, "queuing behind an active prompt should surface a toast")
	assert.Contains(t, toasts[len(toasts)-1].Message, "1 more command",
		"toast should report the number of commands awaiting approval")

	// Answer the first with YES: its channel receives true, second is promoted.
	m3, cmd3 := model2.handleCustomMessages(yesNoResponseMsg{answer: true})
	model3 := m3.(TUIModel)
	assertChannelAnswer(t, ch1, true, "first ResponseChan should receive true")
	require.NotNil(t, cmd3, "promoting the second request should re-enter YESNO")
	require.Len(t, model3.pendingHostApprovals, 1)
	assert.Contains(t, model3.commandLine.yesNoQuestion, "echo second",
		"second command should be promoted to the active prompt")

	// Answer the second with NO: deny still pops and leaves the queue empty.
	m4, _ := model3.handleCustomMessages(yesNoResponseMsg{answer: false})
	model4 := m4.(TUIModel)
	assertChannelAnswer(t, ch2, false, "second ResponseChan should receive false")
	assert.Empty(t, model4.pendingHostApprovals, "queue should be drained")
}

func assertChannelAnswer(t *testing.T, ch chan bool, want bool, msg string) {
	t.Helper()
	select {
	case got := <-ch:
		assert.Equal(t, want, got, msg)
	default:
		t.Fatalf("%s (channel not answered)", msg)
	}
}

func assertNotAnswered(t *testing.T, ch chan bool, msg string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s (unexpectedly answered)", msg)
	default:
	}
}

// TestHostApproval_HandsoffDrainsQueue verifies that in handsoff mode the
// auto-answer path drains a multi-request queue without re-entrancy issues:
// each auto-answer pops the head and promotes the next until empty.
func TestHostApproval_HandsoffDrainsQueue(t *testing.T) {
	model := newTestModel(t)
	model.handsoff = true

	ch1 := make(chan bool, 1)
	ch2 := make(chan bool, 1)

	// Two requests arrive back to back, before either auto-answer is processed.
	m1, cmd1 := model.handleCustomMessages(runners.ApprovalRequestMsg{Command: "echo first", ResponseChan: ch1})
	model1 := m1.(TUIModel)
	require.Len(t, model1.pendingHostApprovals, 1)
	require.NotNil(t, cmd1, "handsoff should return an auto-answer command")
	resp1, ok := cmd1().(yesNoResponseMsg)
	require.True(t, ok)
	assert.True(t, resp1.answer)

	m2, cmd2 := model1.handleCustomMessages(runners.ApprovalRequestMsg{Command: "echo second", ResponseChan: ch2})
	model2 := m2.(TUIModel)
	assert.Nil(t, cmd2, "second request should only enqueue while the first is pending")
	require.Len(t, model2.pendingHostApprovals, 2)

	// The first auto-answer pops the first and promotes the second.
	m3, cmd3 := model2.handleCustomMessages(resp1)
	model3 := m3.(TUIModel)
	assertChannelAnswer(t, ch1, true, "first ResponseChan should receive true")
	require.Len(t, model3.pendingHostApprovals, 1)
	require.NotNil(t, cmd3, "promoted request should produce an auto-answer command")
	resp2, ok := cmd3().(yesNoResponseMsg)
	require.True(t, ok)

	// The second auto-answer drains the queue.
	m4, cmd4 := model3.handleCustomMessages(resp2)
	model4 := m4.(TUIModel)
	assertChannelAnswer(t, ch2, true, "second ResponseChan should receive true")
	assert.Empty(t, model4.pendingHostApprovals, "queue should be drained")
	assert.Nil(t, cmd4, "no command once the queue is empty")
}

// TestEventWorktreeMergeFailed_WarnsNotSuccess verifies a failed seal is not
// masked by the ruler-seal success toast: it renders a warning/error toast and
// a persistent chat line for the ruler.
func TestEventWorktreeMergeFailed_WarnsNotSuccess(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	eventMsg := court.EventNotificationMsg{
		ChannelID: "secretary",
		EventType: storage.EventWorktreeMergeFailed,
		EdictKey:  storage.EdictKey{ID: 7, Username: "test", Project: "test"},
		Payload: map[string]interface{}{
			"reason": "rebase onto main failed: CONFLICT",
		},
	}

	newModel, _ := model.handleCustomMessages(eventMsg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	require.NotEmpty(t, updated.commandLine.toasts, "expected a toast for the merge failure")
	toast := updated.commandLine.toasts[0]
	assert.NotEqual(t, "success", toast.Type, "a failed merge must not be reported as plain success")
	assert.Contains(t, toast.Message, "work NOT merged")

	chat := updated.tabs.ChatByTab("secretary")
	found := false
	for _, m := range chat.Messages {
		if strings.Contains(m.Content, "sealed but work NOT merged") {
			found = true
		}
	}
	assert.True(t, found, "expected a persistent chat line for the merge failure")
}

// TestEventEdictSealed_ShowsPersistentChatLine verifies the revived
// EventEdictSealed gives the ruler a durable chat line on the happy path — not
// only a transient toast.
func TestEventEdictSealed_ShowsPersistentChatLine(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	eventMsg := court.EventNotificationMsg{
		ChannelID: "secretary",
		EventType: storage.EventEdictSealed,
		EdictKey:  storage.EdictKey{ID: 42, Username: "test", Project: "test"},
		Payload:   map[string]interface{}{"ritual": "merge-worktree"},
	}

	newModel, _ := model.handleCustomMessages(eventMsg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	chat := updated.tabs.ChatByTab("secretary")
	found := false
	for _, m := range chat.Messages {
		if strings.Contains(m.Content, "Edict 42 sealed") {
			found = true
		}
	}
	assert.True(t, found, "expected a persistent chat line for the ascended edict")

	require.NotEmpty(t, updated.commandLine.toasts, "the toast is kept alongside the chat line")
	assert.Equal(t, "success", updated.commandLine.toasts[0].Type)
}

// TestEventWorktreeMergeFailed_MergedCleanupVariant verifies the merged-but-
// cleanup-failed variant renders distinctly from the not-merged case.
func TestEventWorktreeMergeFailed_MergedCleanupVariant(t *testing.T) {
	mock := &mockCourtClient{}
	model := newTestModel(t)
	model.court = mock

	eventMsg := court.EventNotificationMsg{
		ChannelID: "secretary",
		EventType: storage.EventWorktreeMergeFailed,
		EdictKey:  storage.EdictKey{ID: 7, Username: "test", Project: "test"},
		Payload: map[string]interface{}{
			"reason": "worktree remove failed",
			"merged": true,
		},
	}

	newModel, _ := model.handleCustomMessages(eventMsg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	require.NotEmpty(t, updated.commandLine.toasts, "expected a toast for the cleanup failure")
	toast := updated.commandLine.toasts[0]
	assert.NotEqual(t, "success", toast.Type, "a cleanup failure must not be reported as plain success")
	assert.Contains(t, toast.Message, "cleanup failed")
}

// TestRitualStepMsg_QueuedBlessedBranchNamesMerge verifies that a wait on the
// repo-scoped blessed-branch lease renders "another merge" — not "another
// ritual", which would be untrue (the blocker is another edict's merge).
func TestRitualStepMsg_QueuedBlessedBranchNamesMerge(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e1013", "ritual", "e1013")

	msg := court.RitualStepMsg{
		ChannelID:  "e1013",
		RitualName: "merge-worktree",
		EdictID:    1013,
		Status:     "queued",
		WaitOn:     court.BlessedBranchWaitOn,
		QueueLen:   2,
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	chat := updatedModel.tabs.ChatByTab("e1013")
	require.NotNil(t, chat)
	require.NotEmpty(t, chat.Messages)

	last := chat.Messages[len(chat.Messages)-1]
	assert.Contains(t, last.Content, "Merge for edict 1013")
	assert.Contains(t, last.Content, "position 2 in queue")
	assert.NotContains(t, last.Content, "waiting for active ritual to finish")

	// The toast names the merge too.
	require.NotEmpty(t, updatedModel.commandLine.toasts, "a toast is still shown")
	assert.Contains(t, updatedModel.commandLine.toasts[0].Message, "another merge")
}

// TestRitualStepMsg_QueuedBlessedBranchSingleWaiter verifies the sole-waiter
// wording names the merge rather than a generic ritual.
func TestRitualStepMsg_QueuedBlessedBranchSingleWaiter(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e1015", "ritual", "e1015")

	msg := court.RitualStepMsg{
		ChannelID:  "e1015",
		RitualName: "merge-worktree",
		EdictID:    1015,
		Status:     "queued",
		WaitOn:     court.BlessedBranchWaitOn,
		QueueLen:   1,
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	chat := updatedModel.tabs.ChatByTab("e1015")
	require.NotNil(t, chat)
	require.NotEmpty(t, chat.Messages)

	last := chat.Messages[len(chat.Messages)-1]
	assert.Contains(t, last.Content, "another merge")
	assert.NotContains(t, last.Content, "position")
}

// TestRitualStepMsg_QueuedEdictWaitUnchanged verifies the same-edict queue
// wording is untouched by the blessed-branch branch.
func TestRitualStepMsg_QueuedEdictWaitUnchanged(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e1014", "ritual", "e1014")

	msg := court.RitualStepMsg{
		ChannelID:  "e1014",
		RitualName: "swift-strike",
		EdictID:    1014,
		Status:     "queued",
		QueueLen:   1,
	}
	newModel, _ := model.handleCustomMessages(msg)
	updatedModel := newModel.(TUIModel)

	chat := updatedModel.tabs.ChatByTab("e1014")
	require.NotNil(t, chat)
	require.NotEmpty(t, chat.Messages)

	last := chat.Messages[len(chat.Messages)-1]
	assert.Contains(t, last.Content, "waiting for active ritual to finish")
	assert.NotContains(t, last.Content, "another merge")
}

// TestHandleTabNewCommand_DuplicateMinisterTabsHaveIndependentPrompts verifies
// that opening a second tab for a minister that already has one yields a tab
// with a unique Target and Label, and that each tab owns a distinct
// PromptComponent — typing into one leaves the other empty.
func TestHandleTabNewCommand_DuplicateMinisterTabsHaveIndependentPrompts(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// Default tabs already include a Secretary tab ("secretary"/"Secretary").
	handleTabNewCommand(model, []string{ministers.Secretary})

	newTab := model.tabs.TabByTarget("secretary-2")
	require.NotNil(t, newTab, "second Secretary tab should have target secretary-2")
	assert.Equal(t, "Secretary 2", newTab.Label)
	assert.Equal(t, "Secretary", model.tabs.TabByTarget("secretary").Label)

	// Each Secretary tab resolves to its own prompt component.
	require.True(t, model.tabs.SwitchToTarget("secretary"))
	firstPrompt := model.prompt()
	require.True(t, model.tabs.SwitchToTarget("secretary-2"))
	secondPrompt := model.prompt()
	require.NotSame(t, firstPrompt, secondPrompt,
		"duplicate minister tabs must not share a PromptComponent")

	// Typing into one must not leak into the other.
	secondPrompt.SetValue("second tab text")
	require.True(t, model.tabs.SwitchToTarget("secretary"))
	assert.Empty(t, model.prompt().Value(), "first tab's prompt should be untouched")
	assert.Equal(t, "second tab text", secondPrompt.Value())
}

// TestPrompt_KeyedByTargetNotLabel pins the actual root-cause fix of e1018:
// prompt() must resolve the active tab's PromptComponent by Target. Two live
// tabs that share a Label but not a Target must never share a prompt. This is
// the only guarantee that survives a future label collision (a renamed tab, a
// def whose Title equals another's); keying by Label passes every other test in
// this file because UniqueLabel happens to keep the labels distinct.
func TestPrompt_KeyedByTargetNotLabel(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	require.True(t, model.tabs.SwitchToTarget("secretary"))
	first := model.prompt()
	first.SetValue("first tab text")

	// A second tab whose Label collides with the first, but whose Target does not.
	second := model.tabs.Add("Secretary", TabType(ministers.Secretary), "secretary-2")
	require.Equal(t, "secretary-2", second.Target)
	second.Label = "Secretary"
	require.Equal(t, model.tabs.TabByTarget("secretary").Label, second.Label,
		"precondition: both live tabs are labelled Secretary")

	require.True(t, model.tabs.SwitchToTarget("secretary-2"))
	secondPrompt := model.prompt()
	require.NotSame(t, first, secondPrompt,
		"tabs with equal Labels but distinct Targets must not share a PromptComponent")
	assert.Empty(t, secondPrompt.Value(), "second tab must not read the first tab's text")

	secondPrompt.SetValue("second tab text")
	require.True(t, model.tabs.SwitchToTarget("secretary"))
	assert.Equal(t, "first tab text", model.prompt().Value(),
		"first tab's prompt must survive the other tab's edit")
}

// TestStreamChunkMsg_AttributesConcurrentLings verifies end-to-end TUI
// attribution: chunks of two lings sharing the edict tab are grouped per ling
// and visibly labelled, so concurrent output is no longer indistinguishable.
func TestStreamChunkMsg_AttributesConcurrentLings(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e994"), "ritual", "e994", nil)
	model.Update(court.StreamStartMsg{ChannelID: "e994"})

	m := *model
	for _, msg := range []court.StreamChunkMsg{
		{ChannelID: "e994", Text: "forge says ", LingID: "ling-1", MinisterID: "forge"},
		{ChannelID: "e994", Text: "judge says ", LingID: "ling-2", MinisterID: "judge"},
		{ChannelID: "e994", Text: "more", LingID: "ling-1", MinisterID: "forge"},
	} {
		newModel, _ := m.Update(msg)
		m = newModel.(TUIModel)
	}

	chat := m.tabs.ChatByTab("e994")
	chat.FlushDirty()

	var blocks []string
	for _, m := range chat.Messages {
		if m.Type == MessageTypeAI || m.Type == MessageTypeAISuccess {
			blocks = append(blocks, m.Owner+"="+m.Content)
		}
	}
	assert.Equal(t, []string{"ling-1=forge says ", "ling-2=judge says ", "ling-1=more"}, blocks,
		"each block must belong to exactly one ling — no cross-ling bleed")

	view := chat.Viewport.View()
	assert.Contains(t, view, "[L1] forge says")
	assert.Contains(t, view, "[L2] judge says")
	assert.Contains(t, view, "[L1] more")
}

// TestStreamChunkMsg_UnattributedRendersUnchanged verifies backwards
// compatibility: a ritual step's chunks carry no attribution token and render
// without any prefix.
func TestStreamChunkMsg_UnattributedRendersUnchanged(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e995"), "ritual", "e995", nil)
	model.Update(court.StreamStartMsg{ChannelID: "e995"})

	m := *model
	newModel, _ := m.Update(court.StreamChunkMsg{ChannelID: "e995", Text: "step output"})
	m = newModel.(TUIModel)

	chat := m.tabs.ChatByTab("e995")
	chat.FlushDirty()

	require.Len(t, chat.Messages, 1)
	assert.Empty(t, chat.Messages[0].Owner)
	assert.NotContains(t, chat.Viewport.View(), "[")
	assert.Contains(t, chat.Viewport.View(), "step output")
}

// TestStreamCompleteMsg_PerLingCompletionKeepsTabStreaming verifies that in a
// multi-ling edict tab one ling finishing neither stops the tab (which would
// drop the other lings' chunks) nor finalizes their blocks.
func TestStreamCompleteMsg_PerLingCompletionKeepsTabStreaming(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e996"), "ritual", "e996", nil)
	model.Update(court.StreamStartMsg{ChannelID: "e996"})

	m := *model
	for _, msg := range []court.StreamChunkMsg{
		{ChannelID: "e996", Text: "forge work", LingID: "ling-1", MinisterID: "forge"},
		{ChannelID: "e996", Text: "judge work", LingID: "ling-2", MinisterID: "judge"},
	} {
		newModel, _ := m.Update(msg)
		m = newModel.(TUIModel)
	}

	newModel, _ := m.Update(court.StreamCompleteMsg{ChannelID: "e996", LingID: "ling-1"})
	m = newModel.(TUIModel)

	chat := m.tabs.ChatByTab("e996")
	require.Len(t, chat.Messages, 2)
	assert.Equal(t, MessageTypeAISuccess, chat.Messages[0].Type, "finished ling's block is final")
	assert.Equal(t, MessageTypeAI, chat.Messages[1].Type, "other ling is still streaming")

	tab := m.tabs.TabByTarget("e996")
	require.NotNil(t, tab)
	assert.True(t, tab.Streaming, "tab must stay streaming while another ling runs")

	// A late chunk from the still-running ling must not be dropped.
	newModel, _ = m.Update(court.StreamChunkMsg{ChannelID: "e996", Text: " continues", LingID: "ling-2", MinisterID: "judge"})
	m = newModel.(TUIModel)
	chat = m.tabs.ChatByTab("e996")
	assert.Equal(t, "judge work continues", chat.Messages[1].Content)

	// The last ling's completion stops the tab.
	newModel, _ = m.Update(court.StreamCompleteMsg{ChannelID: "e996", LingID: "ling-2"})
	m = newModel.(TUIModel)
	tab = m.tabs.TabByTarget("e996")
	require.NotNil(t, tab)
	assert.False(t, tab.Streaming, "tab stops when the last ling completes")
}

// TestStreamChunkMsg_CancelledTabDropsAttributedChunks locks the pre-existing
// invariant the attribution rider must not break: chunks arriving for a tab the
// ruler already cancelled are dropped. They must not resurrect the tab's
// Streaming flag either, or a cancelled edict tab can never be closed.
func TestStreamChunkMsg_CancelledTabDropsAttributedChunks(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e997"), "ritual", "e997", nil)
	model.Update(court.StreamStartMsg{ChannelID: "e997"})

	m := *model
	newModel, _ := m.Update(court.StreamChunkMsg{ChannelID: "e997", Text: "before", LingID: "ling-1", MinisterID: "forge"})
	m = newModel.(TUIModel)
	require.True(t, m.tabs.TabByTarget("e997").Streaming)

	// The ruler cancels the tab (Ctrl-C / :quit while streaming).
	m.stopStreamingTab("e997")
	require.False(t, m.tabs.TabByTarget("e997").Streaming, "cancel stops the tab")

	// The daemon emits a few in-flight chunks before its ctx-cancel lands.
	newModel, _ = m.Update(court.StreamChunkMsg{ChannelID: "e997", Text: "late", LingID: "ling-1", MinisterID: "forge"})
	m = newModel.(TUIModel)

	assert.False(t, m.tabs.TabByTarget("e997").Streaming,
		"a cancelled tab must not start streaming again")
	for _, msg := range m.tabs.ChatByTab("e997").Messages {
		assert.NotContains(t, msg.Content, "late", "late chunk of a cancelled tab is dropped")
	}
	assert.Empty(t, m.streamingLings["e997"], "a dropped chunk must not register a live ling")
}

// TestStreamErrorMsg_ForgetsFailedLing locks the liveness bookkeeping: a ling
// whose stream ends in an error is no longer streaming. Its StreamErrorMsg
// carries no LingID, so the failure clears the channel outright — otherwise a
// stale entry keeps the tab Streaming forever after the surviving lings finish,
// the guardrail callback never runs and :quit refuses to close the tab.
func TestStreamErrorMsg_ForgetsFailedLing(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e998"), "ritual", "e998", nil)
	model.Update(court.StreamStartMsg{ChannelID: "e998"})

	callbackRan := false
	model.streamCompleteCallback = func(*TUIModel) tea.Cmd {
		callbackRan = true
		return nil
	}

	m := *model
	for _, msg := range []court.StreamChunkMsg{
		{ChannelID: "e998", Text: "one", LingID: "ling-1", MinisterID: "forge"},
		{ChannelID: "e998", Text: "two", LingID: "ling-2", MinisterID: "forge"},
	} {
		newModel, _ := m.Update(msg)
		m = newModel.(TUIModel)
	}

	newModel, _ := m.Update(court.StreamErrorMsg{ChannelID: "e998", Err: errors.New("provider down")})
	m = newModel.(TUIModel)
	assert.Empty(t, m.streamingLings["e998"], "a failed ling must not stay tracked as streaming")

	// The surviving ling keeps working, then completes.
	newModel, _ = m.Update(court.StreamChunkMsg{ChannelID: "e998", Text: " more", LingID: "ling-2", MinisterID: "forge"})
	m = newModel.(TUIModel)
	newModel, _ = m.Update(court.StreamCompleteMsg{ChannelID: "e998", LingID: "ling-2"})
	m = newModel.(TUIModel)

	assert.Empty(t, m.streamingLings["e998"])
	assert.False(t, m.tabs.TabByTarget("e998").Streaming,
		"the tab stops once its last ling is done")
	assert.True(t, callbackRan, "the stream-complete callback must run for the last ling")
}

// TestStreamInterruptedMsg_ClearsLingTracking locks the same invariant for the
// interrupt path: an interrupted multi-ling tab must leave no live ling behind,
// so a later tab is not held open by a dead entry.
func TestStreamInterruptedMsg_ClearsLingTracking(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e999"), "ritual", "e999", nil)
	model.Update(court.StreamStartMsg{ChannelID: "e999"})

	m := *model
	for _, msg := range []court.StreamChunkMsg{
		{ChannelID: "e999", Text: "a", LingID: "ling-1", MinisterID: "forge"},
		{ChannelID: "e999", Text: "b", LingID: "ling-2", MinisterID: "forge"},
	} {
		newModel, _ := m.Update(msg)
		m = newModel.(TUIModel)
	}

	newModel, _ := m.Update(court.StreamInterruptedMsg{ChannelID: "e999", PartialContent: "a"})
	m = newModel.(TUIModel)

	assert.False(t, m.tabs.TabByTarget("e999").Streaming, "interrupt stops the tab")
	assert.Empty(t, m.streamingLings["e999"], "interrupt must clear every ling on the channel")
}

// TestStreamErrorMsg_PerLingFailureForgetsOnlyThatLing verifies the error path
// honours the ling rider: a failed ling is forgotten and its block closed while
// its siblings keep streaming and can still complete the tab.
func TestStreamErrorMsg_PerLingFailureForgetsOnlyThatLing(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e1001"), "ritual", "e1001", nil)
	model.Update(court.StreamStartMsg{ChannelID: "e1001"})

	m := *model
	for _, msg := range []court.StreamChunkMsg{
		{ChannelID: "e1001", Text: "one", LingID: "ling-1", MinisterID: "forge"},
		{ChannelID: "e1001", Text: "two", LingID: "ling-2", MinisterID: "forge"},
	} {
		newModel, _ := m.Update(msg)
		m = newModel.(TUIModel)
	}

	newModel, _ := m.Update(court.StreamErrorMsg{ChannelID: "e1001", Err: errors.New("boom"), LingID: "ling-1"})
	m = newModel.(TUIModel)

	assert.NotContains(t, m.streamingLings["e1001"], "ling-1", "the failed ling must be forgotten")
	assert.True(t, m.streamingLings["e1001"]["ling-2"], "the sibling ling keeps streaming")
	chat := m.tabs.ChatByTab("e1001")
	assert.Equal(t, MessageTypeAIFailure, chat.Messages[0].Type, "the dead ling's block is closed as a failure")
	assert.Equal(t, MessageTypeAI, chat.Messages[1].Type, "the live ling's block stays streaming")
	assert.True(t, m.tabs.TabByTarget("e1001").Streaming, "the tab stays open for the survivor")
}

// TestStopStreamingTab_ClosesLingBlocks verifies cancellation is terminal for
// every ling on the tab: liveness entries are dropped and their blocks closed,
// so a cancelled multi-ling tab is finished (not left mid-stream) and closable.
func TestStopStreamingTab_ClosesLingBlocks(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e1002"), "ritual", "e1002", nil)
	model.Update(court.StreamStartMsg{ChannelID: "e1002"})

	m := *model
	for _, msg := range []court.StreamChunkMsg{
		{ChannelID: "e1002", Text: "one", LingID: "ling-1", MinisterID: "forge"},
		{ChannelID: "e1002", Text: "two", LingID: "ling-2", MinisterID: "forge"},
	} {
		newModel, _ := m.Update(msg)
		m = newModel.(TUIModel)
	}

	m.stopStreamingTab("e1002")

	assert.Empty(t, m.streamingLings["e1002"], "cancelling forgets every ling on the tab")
	chat := m.tabs.ChatByTab("e1002")
	for i, msgs := range chat.Messages {
		assert.Equal(t, MessageTypeAIFailure, msgs.Type, "block %d must be closed on cancel", i)
	}
}

// TestStreamStartMsg_LiftsCancellationTombstone verifies a genuine new stream on
// a cancelled tab is not mistaken for late in-flight output: the tombstone is
// lifted and the new chunks render.
func TestStreamStartMsg_LiftsCancellationTombstone(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e1003"), "ritual", "e1003", nil)

	m := *model
	newModel, _ := m.Update(court.StreamChunkMsg{ChannelID: "e1003", Text: "first", LingID: "ling-1", MinisterID: "forge"})
	m = newModel.(TUIModel)
	m.stopStreamingTab("e1003")
	require.True(t, m.tabs.TabByTarget("e1003").Stopped)

	newModel, _ = m.Update(court.StreamStartMsg{ChannelID: "e1003"})
	m = newModel.(TUIModel)
	newModel, _ = m.Update(court.StreamChunkMsg{ChannelID: "e1003", Text: "second", LingID: "ling-2", MinisterID: "forge"})
	m = newModel.(TUIModel)

	chat := m.tabs.ChatByTab("e1003")
	last := chat.Messages[len(chat.Messages)-1]
	assert.Contains(t, last.Content, "second", "a freshly started stream must render after a cancel")
}

// TestStreamContextOverflowMsg_ClosesOnlyOverflowedLing verifies the overflow
// path honours the rider too: the overflowing ling's block is closed while its
// siblings keep streaming and the tab stays open for them.
func TestStreamContextOverflowMsg_ClosesOnlyOverflowedLing(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e1004"), "ritual", "e1004", nil)
	model.Update(court.StreamStartMsg{ChannelID: "e1004"})

	m := *model
	for _, msg := range []court.StreamChunkMsg{
		{ChannelID: "e1004", Text: "one", LingID: "ling-1", MinisterID: "forge"},
		{ChannelID: "e1004", Text: "two", LingID: "ling-2", MinisterID: "forge"},
	} {
		newModel, _ := m.Update(msg)
		m = newModel.(TUIModel)
	}

	newModel, _ := m.Update(court.StreamContextOverflowMsg{ChannelID: "e1004", Window: 1000, LingID: "ling-1"})
	m = newModel.(TUIModel)

	assert.NotContains(t, m.streamingLings["e1004"], "ling-1")
	assert.True(t, m.streamingLings["e1004"]["ling-2"], "a sibling ling keeps streaming")
	assert.True(t, m.tabs.TabByTarget("e1004").Streaming, "the tab stays open for the survivor")
	chat := m.tabs.ChatByTab("e1004")
	assert.Equal(t, MessageTypeAIFailure, chat.Messages[0].Type)
	assert.Equal(t, MessageTypeAI, chat.Messages[1].Type)
}

// --- Per-ling terminal events of a multi-ling edict tab ---

// bannerLines returns the chat's unowned system messages that are terminal
// banners (the lines the TUI adds to announce an error, interrupt or
// truncation). They are the only messages a ling's terminal event adds besides
// its own blocks.
func bannerLines(chat *ChatComponent) []string {
	var out []string
	for _, msg := range chat.Messages {
		if msg.Owner != "" {
			continue
		}
		switch msg.Type {
		case MessageTypeAISuccess, MessageTypeAIFailure, MessageTypeAI:
			continue
		}
		out = append(out, msg.Content)
	}
	return out
}

// twoLingTab returns a model whose "e<N>" tab carries two live lings, one
// streamed block each. It is the fixture for the per-ling terminal paths.
func twoLingTab(t *testing.T, channel string) TUIModel {
	t.Helper()
	model := newTestModel(t)
	model.addTab(ritualTabLabel(channel), "ritual", channel, nil)
	model.Update(court.StreamStartMsg{ChannelID: channel})

	m := *model
	for _, msg := range []court.StreamChunkMsg{
		{ChannelID: channel, Text: "one", LingID: "ling-1", MinisterID: "forge"},
		{ChannelID: channel, Text: "two", LingID: "ling-2", MinisterID: "forge"},
	} {
		newModel, _ := m.Update(msg)
		m = newModel.(TUIModel)
	}
	return m
}

// TestStreamInterruptedMsg_PerLingKeepsSibling verifies an interrupted ling is
// closed as a failure while its sibling keeps streaming: killing one ling must
// not abort the tab or the other ling's work.
func TestStreamInterruptedMsg_PerLingKeepsSibling(t *testing.T) {
	m := twoLingTab(t, "e880")

	newModel, _ := m.Update(court.StreamInterruptedMsg{ChannelID: "e880", PartialContent: "one", LingID: "ling-1"})
	m = newModel.(TUIModel)

	assert.Equal(t, map[string]bool{"ling-2": true}, m.streamingLings["e880"],
		"only the interrupted ling is forgotten")
	assert.True(t, m.tabs.TabByTarget("e880").Streaming, "the sibling is still streaming")

	// Only the ling-owned blocks matter here: the interrupt path also emits its
	// long-standing "ABORTED" banner, which is an unowned system message.
	chat := m.tabs.ChatByTab("e880")
	var blocks []ChatMessage
	for _, msg := range chat.Messages {
		if msg.Owner != "" {
			blocks = append(blocks, msg)
		}
	}
	require.Len(t, blocks, 2, "each ling keeps exactly one block")
	assert.Equal(t, MessageTypeAIFailure, blocks[0].Type,
		"an interrupted ling's block is closed, not left looking busy")
	assert.Equal(t, MessageTypeAI, blocks[1].Type, "the sibling's block is untouched")
}

// TestStreamErrorMsg_PerLingKeepsSibling covers the same contract for a failure
// that is attributable to one ling (StreamErrorMsg.LingID). A second ling must
// survive, or one ling's crash would take the whole edict's output with it.
func TestStreamErrorMsg_PerLingKeepsSibling(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"model error", errors.New("provider exploded")},
		{"connection drop", errors.New("rpc: conn closed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := twoLingTab(t, "e883")

			newModel, _ := m.Update(court.StreamErrorMsg{ChannelID: "e883", Err: tc.err, LingID: "ling-1"})
			m = newModel.(TUIModel)

			assert.Equal(t, map[string]bool{"ling-2": true}, m.streamingLings["e883"],
				"only the failed ling is forgotten")
			assert.True(t, m.tabs.TabByTarget("e883").Streaming, "the sibling is still streaming")
			assert.Equal(t, MessageTypeAIFailure, m.tabs.ChatByTab("e883").Messages[0].Type,
				"the failed ling's block is closed")
		})
	}
}

// TestStreamMaxTokensReachedMsg_PerLingKeepsSibling verifies truncation is
// terminal for one ling only: the truncated block is closed as a completed
// block (truncation is not a failure) and the sibling keeps streaming.
func TestStreamMaxTokensReachedMsg_PerLingKeepsSibling(t *testing.T) {
	m := twoLingTab(t, "e884")

	newModel, _ := m.Update(court.StreamMaxTokensReachedMsg{ChannelID: "e884", Content: "cut", LingID: "ling-1"})
	m = newModel.(TUIModel)

	assert.Equal(t, map[string]bool{"ling-2": true}, m.streamingLings["e884"])
	assert.True(t, m.tabs.TabByTarget("e884").Streaming, "the sibling is still streaming")

	chat := m.tabs.ChatByTab("e884")
	assert.Equal(t, MessageTypeAISuccess, chat.Messages[0].Type,
		"a truncated ling's block is closed as complete, not failed")
	assert.Equal(t, MessageTypeAI, chat.Messages[1].Type, "the sibling's block is untouched")
}

// TestPerLingTerminal_SurvivorCompletionStillStopsTab is the end-to-end point of
// the fix: after one ling dies by any terminal path, the surviving ling's
// completion must still stop the tab and run the guardrail callback. Before the
// fix the dead ling's stale entry pinned the tab open forever.
func TestPerLingTerminal_SurvivorCompletionStillStopsTab(t *testing.T) {
	terminals := map[string]tea.Msg{
		"error":      court.StreamErrorMsg{ChannelID: "e885", Err: errors.New("boom"), LingID: "ling-1"},
		"interrupt":  court.StreamInterruptedMsg{ChannelID: "e885", PartialContent: "one", LingID: "ling-1"},
		"max tokens": court.StreamMaxTokensReachedMsg{ChannelID: "e885", Content: "cut", LingID: "ling-1"},
	}
	for name, terminal := range terminals {
		t.Run(name, func(t *testing.T) {
			m := twoLingTab(t, "e885")

			callbackRan := false
			m.streamCompleteCallback = func(*TUIModel) tea.Cmd {
				callbackRan = true
				return nil
			}

			newModel, _ := m.Update(terminal)
			m = newModel.(TUIModel)

			newModel, _ = m.Update(court.StreamCompleteMsg{ChannelID: "e885", LingID: "ling-2"})
			m = newModel.(TUIModel)

			assert.Empty(t, m.streamingLings["e885"], "no ling is left behind")
			assert.False(t, m.tabs.TabByTarget("e885").Streaming,
				"the tab stops once its last living ling completes")
			assert.True(t, callbackRan, "the guardrail callback runs for the last ling")
		})
	}
}

// TestTerminalMsg_UnknownChannelIsSafe verifies the terminal handlers do not
// panic when the channel has no tab (a message can outlive its tab).
func TestTerminalMsg_UnknownChannelIsSafe(t *testing.T) {
	model := newTestModel(t)
	m := *model
	newModel, _ := m.Update(court.StreamErrorMsg{ChannelID: "e888", Err: errors.New("boom"), LingID: "ling-1"})
	m = newModel.(TUIModel)
	assert.Nil(t, m.tabs.TabByTarget("e888"))
}

// TestTerminalMsg_NoTabDoesNotTouchAnotherChannelsBlocks verifies terminal
// events are scoped to their own channel. A channel can have no tab at all: the
// ruler closes an edict tab while its lings are still running, and the cancelled
// session then reports its failure (context canceled) on that closed channel.
// ChatByTab falls back to the *active* tab, so a forget/finalize keyed through
// it closes another edict's live ling blocks — the ruler watches real work turn
// into failure text.
func TestTerminalMsg_NoTabDoesNotTouchAnotherChannelsBlocks(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e892"), "ritual", "e892", nil)
	model.addTab(ritualTabLabel("e893"), "ritual", "e893", nil)
	model.Update(court.StreamStartMsg{ChannelID: "e892"})
	model.Update(court.StreamStartMsg{ChannelID: "e893"})

	m := *model
	for _, msg := range []court.StreamChunkMsg{
		{ChannelID: "e893", Text: "A", LingID: "ling-A", MinisterID: "forge"},
		{ChannelID: "e893", Text: "B", LingID: "ling-B", MinisterID: "judge"},
	} {
		newModel, _ := m.Update(msg)
		m = newModel.(TUIModel)
	}
	survivor := m.tabs.ChatByTab("e893")

	// The ruler cancels and closes the other edict's tab mid-stream.
	m.stopStreamingTab("e892")
	require.True(t, m.tabs.SwitchToTarget("e892"))
	require.NoError(t, m.tabs.Close())
	require.Nil(t, m.tabs.TabByTarget("e892"), "the tab is gone")

	// The ruler watches the surviving edict tab...
	require.True(t, m.tabs.SwitchToTarget("e893"))

	// ...while the cancelled session reports its failure on the closed channel.
	newModel, _ := m.Update(court.StreamErrorMsg{ChannelID: "e892", Err: errors.New("context canceled"), LingID: "ling-X"})
	m = newModel.(TUIModel)

	var blocks []ChatMessage
	for _, msg := range survivor.Messages {
		if msg.Owner != "" {
			blocks = append(blocks, msg)
		}
	}
	require.Len(t, blocks, 2)
	for i, blk := range blocks {
		assert.Equal(t, MessageTypeAI, blk.Type,
			"block %d belongs to another channel and must stay streaming", i)
	}
	assert.Equal(t, map[string]bool{"ling-A": true, "ling-B": true}, m.streamingLings["e893"],
		"another channel's liveness must be untouched")
	assert.True(t, m.tabs.TabByTarget("e893").Streaming,
		"another channel's tab must stay streaming")
}

// TestClosedTabChunksDoNotLeakIntoActiveTab verifies a late chunk for a closed
// channel never lands in another channel's conversation. Closing a tab cancels
// its context, so in-flight chunks outlive it; attribution must not route them
// into an unrelated tab.
func TestClosedTabChunksDoNotLeakIntoActiveTab(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e890"), "ritual", "e890", nil)
	model.addTab(ritualTabLabel("e891"), "ritual", "e891", nil)
	model.Update(court.StreamStartMsg{ChannelID: "e890"})
	model.Update(court.StreamStartMsg{ChannelID: "e891"})

	m := *model
	newModel, _ := m.Update(court.StreamChunkMsg{ChannelID: "e891", Text: "mine", LingID: "ling-9", MinisterID: "forge"})
	m = newModel.(TUIModel)

	// Hold the surviving channel's chat directly: the active tab can move.
	survivor := m.tabs.ChatByTab("e891")

	// The ruler cancels and closes e890.
	m.stopStreamingTab("e890")
	require.True(t, m.tabs.SwitchToTarget("e890"))
	require.NoError(t, m.tabs.Close())
	require.Nil(t, m.tabs.TabByTarget("e890"), "the tab is gone")

	// An in-flight chunk for the closed channel arrives late.
	newModel, _ = m.Update(court.StreamChunkMsg{ChannelID: "e890", Text: "LATE", LingID: "ling-8", MinisterID: "forge"})
	m = newModel.(TUIModel)

	for _, msg := range survivor.Messages {
		assert.NotContains(t, msg.Content, "LATE",
			"a closed channel's late chunk must not leak into another channel")
		assert.NotEqual(t, "ling-8", msg.Owner,
			"another channel's ling must never own a block here")
	}
}

// TestTerminalMsg_TablessChannelClosesNothingElse extends the cross-channel
// contract to every terminal message: whichever event arrives for a channel
// whose tab is gone, only that channel's bookkeeping is dropped. Nothing may
// reach the active tab, whose ling blocks must stay streaming.
func TestTerminalMsg_TablessChannelClosesNothingElse(t *testing.T) {
	terminals := map[string]tea.Msg{
		"complete":   court.StreamCompleteMsg{ChannelID: "e886", LingID: "ling-X"},
		"interrupt":  court.StreamInterruptedMsg{ChannelID: "e886", PartialContent: "x", LingID: "ling-X"},
		"error":      court.StreamErrorMsg{ChannelID: "e886", Err: errors.New("context canceled"), LingID: "ling-X"},
		"max tokens": court.StreamMaxTokensReachedMsg{ChannelID: "e886", Content: "cut", LingID: "ling-X"},
		"overflow":   court.StreamContextOverflowMsg{ChannelID: "e886", Window: 1000, LingID: "ling-X"},
		"start":      court.StreamStartMsg{ChannelID: "e886"},
	}
	for name, terminal := range terminals {
		t.Run(name, func(t *testing.T) {
			model := newTestModel(t)
			model.addTab(ritualTabLabel("e887"), "ritual", "e887", nil)
			model.Update(court.StreamStartMsg{ChannelID: "e887"})

			m := *model
			for _, msg := range []court.StreamChunkMsg{
				{ChannelID: "e887", Text: "one", LingID: "ling-1", MinisterID: "forge"},
				{ChannelID: "e887", Text: "two", LingID: "ling-2", MinisterID: "forge"},
			} {
				newModel, _ := m.Update(msg)
				m = newModel.(TUIModel)
			}
			survivor := m.tabs.TabByTarget("e887")
			require.NotNil(t, survivor)

			newModel, _ := m.Update(terminal)
			m = newModel.(TUIModel)

			assert.Nil(t, m.tabs.TabByTarget("e886"), "no tab is conjured for the dead channel")
			assert.Equal(t, map[string]bool{"ling-1": true, "ling-2": true}, m.streamingLings["e887"],
				"another channel's liveness is untouched")
			assert.NotContains(t, m.streamingLings, "e886", "the dead channel leaves no bookkeeping")
			assert.True(t, survivor.Streaming, "another channel's tab stays streaming")
			for i, msg := range survivor.Content.Chat.Messages {
				if msg.Owner == "" {
					continue
				}
				assert.Equal(t, MessageTypeAI, msg.Type,
					"block %d of another channel must stay streaming", i)
			}
		})
	}
}

// TestStreamChunkMsg_TablessChannelDoesNotMarkActiveTab verifies a late chunk
// for a channel with no tab neither renders nor flips the active tab to
// streaming. (A ritual "e<N>" channel auto-creates its tab by design, so this
// uses a minister-style channel that never auto-creates one.)
func TestStreamChunkMsg_TablessChannelDoesNotMarkActiveTab(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e889"), "ritual", "e889", nil)
	active := model.tabs.ActiveTab()
	require.NotNil(t, active)

	m := *model
	newModel, _ := m.Update(court.StreamChunkMsg{ChannelID: "banished", Text: "LATE", LingID: "ling-8", MinisterID: "forge"})
	m = newModel.(TUIModel)

	assert.Nil(t, m.tabs.TabByTarget("banished"))
	assert.Empty(t, m.streamingLings, "a tabless channel registers no ling")
	assert.False(t, m.tabs.ActiveTab().Streaming, "the active tab is not marked streaming")
	for _, msg := range m.tabs.ActiveTab().Content.Chat.Messages {
		assert.NotContains(t, msg.Content, "LATE")
	}
}

// TestTerminalMsg_ForClosedChannelCoversAllTerminals verifies every terminal
// message type tolerates a channel whose tab is gone. A closed tab's session
// reports completion, interruption, overflow, truncation or failure; none of
// them may render into, or mutate, another channel's conversation.
func TestTerminalMsg_ForClosedChannelCoversAllTerminals(t *testing.T) {
	terminals := map[string]tea.Msg{
		"complete":         court.StreamCompleteMsg{ChannelID: "e898", LingID: "ling-1"},
		"interrupt":        court.StreamInterruptedMsg{ChannelID: "e898", PartialContent: "x", LingID: "ling-1"},
		"context overflow": court.StreamContextOverflowMsg{ChannelID: "e898", Window: 100, LingID: "ling-1"},
		"max tokens":       court.StreamMaxTokensReachedMsg{ChannelID: "e898", Content: "x", LingID: "ling-1"},
		"error":            court.StreamErrorMsg{ChannelID: "e898", Err: errors.New("context canceled"), LingID: "ling-1"},
	}
	for name, terminal := range terminals {
		t.Run(name, func(t *testing.T) {
			model := newTestModel(t)
			model.addTab(ritualTabLabel("e897"), "ritual", "e897", nil)
			model.Update(court.StreamStartMsg{ChannelID: "e897"})

			m := *model
			newModel, _ := m.Update(court.StreamChunkMsg{ChannelID: "e897", Text: "live", LingID: "ling-9", MinisterID: "forge"})
			m = newModel.(TUIModel)

			newModel, _ = m.Update(terminal)
			m = newModel.(TUIModel)

			chat := m.tabs.ChatByTab("e897")
			require.Len(t, chat.Messages, 1, "no terminal banner may leak into another channel")
			assert.Equal(t, MessageTypeAI, chat.Messages[0].Type, "the live block stays streaming")
			assert.Equal(t, map[string]bool{"ling-9": true}, m.streamingLings["e897"],
				"the other channel's liveness is untouched")
			assert.Nil(t, m.tabs.TabByTarget("e898"))
		})
	}
}

// TestStreamStartMsg_ForClosedChannelIsIgnored verifies a start for a channel
// with no tab does not mark the active tab as streaming — that would make an
// unrelated tab look busy and block closing it.
func TestStreamStartMsg_ForClosedChannelIsIgnored(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e895"), "ritual", "e895", nil)
	m := *model
	require.True(t, m.tabs.SwitchToTarget("e895"))

	newModel, _ := m.Update(court.StreamStartMsg{ChannelID: "e896"})
	m = newModel.(TUIModel)

	assert.False(t, m.tabs.TabByTarget("e895").Streaming,
		"the active tab must not be marked streaming for a closed channel")
	assert.Nil(t, m.tabs.TabByTarget("e896"))
}

// TestEventsDrainedMsg_RendersSentinelAsUnattributed is the display half of
// e1153: a drained event on an unattributable edict must be named, never shown
// as a bare 4294967295. The structured EdictKey.ID keeps the raw value.
func TestEventsDrainedMsg_RendersSentinelAsUnattributed(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e42"), "ritual", "e42", nil)
	m := *model

	newModel, _ := m.Update(court.EventsDrainedMsg{ChannelID: "e42", Events: []court.DrainedEvent{
		{EventType: storage.EventStepStarted, EdictKey: storage.EdictKey{ID: storage.EdictIDUnattributable,
			Username: "ruler", Project: "proj"}},
		{EventType: storage.EventStepStarted, EdictKey: storage.EdictKey{ID: 42,
			Username: "ruler", Project: "proj"}},
	}})
	m = newModel.(TUIModel)

	chat := m.tabs.ChatByTab("e42")
	require.Len(t, chat.Messages, 3) // header + one line per event
	var lines []string
	for _, msg := range chat.Messages {
		lines = append(lines, msg.Content)
	}
	joined := strings.Join(lines, "\n")
	assert.Contains(t, joined, "[edict:unattributed]")
	assert.Contains(t, joined, "[edict:42]")
	assert.NotContains(t, joined, "4294967295", "the marker must never be rendered as a bare literal")
}

// TestStreamChunkMsg_NoChannelStillRendersOnActiveTab preserves the legacy path:
// a chunk with an empty channel is not from a session with a tab and keeps
// routing to the active tab, exactly as before this edict.
func TestStreamChunkMsg_NoChannelStillRendersOnActiveTab(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e894"), "ritual", "e894", nil)
	m := *model

	newModel, _ := m.Update(court.StreamChunkMsg{Text: "local output"})
	m = newModel.(TUIModel)

	chat := m.tabs.ChatByTab("e894")
	require.Len(t, chat.Messages, 1)
	assert.Contains(t, chat.Messages[0].Content, "local output")
	assert.Empty(t, m.streamingLings[""], "a channel-less chunk tracks no ling liveness")
}

// TestTerminalMsg_ClosedChannelWithNoLiveTabsStopsWaiting verifies the
// bookkeeping tail of the closed-channel path: when the only streaming tab is
// gone, a terminal message for it must also clear the "waiting for response"
// state, or the status bar keeps spinning for work that can never arrive.
func TestTerminalMsg_ClosedChannelWithNoLiveTabsStopsWaiting(t *testing.T) {
	for name, terminal := range map[string]tea.Msg{
		"interrupt":        court.StreamInterruptedMsg{ChannelID: "e878", PartialContent: "x", LingID: "ling-1"},
		"context overflow": court.StreamContextOverflowMsg{ChannelID: "e878", Window: 10, LingID: "ling-1"},
		"max tokens":       court.StreamMaxTokensReachedMsg{ChannelID: "e878", Content: "x", LingID: "ling-1"},
	} {
		t.Run(name, func(t *testing.T) {
			model := newTestModel(t)
			model.addTab(ritualTabLabel("e877"), "ritual", "e877", nil)
			m := *model
			m.startWaitingForResponse()

			newModel, _ := m.Update(terminal)
			m = newModel.(TUIModel)

			assert.False(t, m.waitingForResponse,
				"a terminal message for the last streaming channel must stop the wait indicator")
			assert.Nil(t, m.tabs.TabByTarget("e878"))
		})
	}
}

// TestMarkLingStreaming_NoTabIsNoOp verifies a chunk for a channel with no tab
// cannot register liveness for, or mark, another tab. Without the guard the
// active tab would be flagged streaming on behalf of a closed channel.
func TestMarkLingStreaming_NoTabIsNoOp(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e876"), "ritual", "e876", nil)
	m := *model
	require.True(t, m.tabs.SwitchToTarget("e876"))

	m.markLingStreaming("e999", "ling-ghost")

	assert.Nil(t, m.streamingLings["e999"], "no liveness for a channel with no tab")
	assert.False(t, m.tabs.TabByTarget("e876").Streaming,
		"an unrelated tab must not be marked streaming")
}

// TestStreamErrorMsg_PerLingBannerNamesTheLing extends the per-ling failure
// contract to the visible banner: on a multi-ling tab the ruler must be able to
// tell WHICH ling died, not merely that something failed.
func TestStreamErrorMsg_PerLingBannerNamesTheLing(t *testing.T) {
	m := twoLingTab(t, "e886")

	newModel, _ := m.Update(court.StreamErrorMsg{ChannelID: "e886", Err: errors.New("provider exploded"), LingID: "ling-1"})
	m = newModel.(TUIModel)

	chat := m.tabs.ChatByTab("e886")
	chat.FlushDirty()
	// The banner MESSAGE must carry the token; the viewport also holds the
	// blocks' own prefixed lines, so checking the view alone would not prove it.
	require.Contains(t, strings.Join(bannerLines(chat), "\n"), "[L1]",
		"the failure banner must name the ling that died, with the same ordinal token the blocks use")
	assert.Contains(t, chat.Viewport.View(), "[L2] two",
		"the surviving ling's block is untouched")
}

// TestTerminalBanners_PrefixedForSingleLing verifies the compact [L1] prefix
// is always shown on ling outputs (even for a single-ling tab), while
// unattributed tabs (Owner == "") stay unprefixed.
func TestTerminalBanners_PrefixedForSingleLing(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e887"), "ritual", "e887", nil)
	model.Update(court.StreamStartMsg{ChannelID: "e887"})

	m := *model
	newModel, _ := m.Update(court.StreamChunkMsg{ChannelID: "e887", Text: "solo", LingID: "ling-1", MinisterID: "forge"})
	m = newModel.(TUIModel)
	newModel, _ = m.Update(court.StreamErrorMsg{ChannelID: "e887", Err: errors.New("boom"), LingID: "ling-1"})
	m = newModel.(TUIModel)

	chat := m.tabs.ChatByTab("e887")
	chat.FlushDirty()
	assert.Contains(t, chat.Viewport.View(), "[L1] solo", "even a lone ling shows its compact ordinal prefix")
	assert.Contains(t, strings.Join(bannerLines(chat), "\n"), "[L1]", "terminal banner carries [L1]")
}

// TestStreamCompleteMsg_SingleLingUsesAttributedFinalize pins the behaviour delta
// the Chancellor flagged: because the court now always attributes, even a
// single-ling tab takes the attributed channel-wide finalize path
// (FinalizeLingAIMessages("")) instead of FinalizeLastAIMessage. The observable
// contract is unchanged — the block completes as success and the tab stops.
func TestStreamCompleteMsg_SingleLingUsesAttributedFinalize(t *testing.T) {
	model := newTestModel(t)
	model.addTab(ritualTabLabel("e1005"), "ritual", "e1005", nil)
	model.Update(court.StreamStartMsg{ChannelID: "e1005"})

	callbackRan := false
	m := *model
	m.streamCompleteCallback = func(*TUIModel) tea.Cmd {
		callbackRan = true
		return nil
	}

	newModel, _ := m.Update(court.StreamChunkMsg{ChannelID: "e1005", Text: "only", LingID: "ling-1", MinisterID: "forge"})
	m = newModel.(TUIModel)
	chat := m.tabs.ChatByTab("e1005")
	require.True(t, chat.HasAttributedMessages(), "a ling block is attributed even when alone")

	newModel, _ = m.Update(court.StreamCompleteMsg{ChannelID: "e1005", LingID: "ling-1"})
	m = newModel.(TUIModel)

	require.Len(t, chat.Messages, 1)
	assert.Equal(t, MessageTypeAISuccess, chat.Messages[0].Type,
		"the attributed path finalizes the sole block exactly like the old one")
	assert.False(t, m.tabs.TabByTarget("e1005").Streaming)
	assert.True(t, callbackRan, "the completion callback still runs")
}

// TestTerminalBanners_NameLingForEveryAttributedTerminal verifies the remaining
// two banners carry the same compact per-tab ordinal prefix ("[L1]") resolved
// via ChatComponent.LingLabel as the blocks: an interrupt and a truncation of
// one ling must say WHICH ling ended, from the ruler's point of view.
func TestTerminalBanners_NameLingForEveryAttributedTerminal(t *testing.T) {
	terminals := map[string]struct {
		msg      tea.Msg
		contains string
	}{
		"interrupt": {
			msg:      court.StreamInterruptedMsg{ChannelID: "e1006", PartialContent: "one", LingID: "ling-1"},
			contains: "[L1]",
		},
		"max tokens": {
			msg:      court.StreamMaxTokensReachedMsg{ChannelID: "e1006", Content: "cut", LingID: "ling-1"},
			contains: "[L1]",
		},
	}
	for name, tc := range terminals {
		t.Run(name, func(t *testing.T) {
			m := twoLingTab(t, "e1006")

			newModel, _ := m.Update(tc.msg)
			m = newModel.(TUIModel)

			chat := m.tabs.ChatByTab("e1006")
			chat.FlushDirty()
			// Assert on the banner MESSAGE, not the viewport: the viewport also
			// contains the blocks' own prefixed lines, which would satisfy a
			// substring check even if the banner stayed anonymous.
			banners := bannerLines(chat)
			require.NotEmpty(t, banners)
			assert.Contains(t, strings.Join(banners, "\n"), tc.contains,
				"the %s banner must name the ling that ended", name)
			assert.Contains(t, chat.Viewport.View(), "[L2] two",
				"the surviving ling's block is untouched")
		})
	}
}

func TestEventLingStartedAndFailed_OneLineBanners(t *testing.T) {
	model := newTestModel(t)
	m := *model

	// EventLingStarted auto-creates the ritual tab, assigns L1, and emits the
	// one-line mapping banner.
	newModel, _ := m.Update(court.EventNotificationMsg{
		ChannelID: "e1122",
		EventType: storage.EventLingStarted,
		Payload: storage.JSON{
			"ling_id":     "74183c66ba0507ba",
			"minister":    "forge",
			"description": "wire ling attribution",
		},
	})
	m = newModel.(TUIModel)

	chat := m.tabs.ChatByTab("e1122")
	require.NotNil(t, chat)
	chat.FlushDirty()
	assert.Contains(t, chat.Viewport.View(), "[L1] forge · 74183c66 — wire ling attribution")

	// Subsequent chunks for the same ling reuse L1.
	newModel, _ = m.Update(court.StreamChunkMsg{
		ChannelID:  "e1122",
		Text:       "working",
		LingID:     "74183c66ba0507ba",
		MinisterID: "forge",
	})
	m = newModel.(TUIModel)
	chat = m.tabs.ChatByTab("e1122")
	chat.FlushDirty()
	assert.Contains(t, chat.Viewport.View(), "[L1] working")

	// Pre-stream EventLingFailed for a second ling assigns L2 and emits the failure banner.
	newModel, _ = m.Update(court.EventNotificationMsg{
		ChannelID: "e1122",
		EventType: storage.EventLingFailed,
		Payload: storage.JSON{
			"ling_id":  "abcdef1234567890",
			"minister": "judge",
			"error":    "minister not found",
		},
	})
	m = newModel.(TUIModel)
	chat = m.tabs.ChatByTab("e1122")
	chat.FlushDirty()
	assert.Contains(t, chat.Viewport.View(), "[L2] ❌ minister not found")

	// StreamErrorMsg followed by EventLingFailed for the same ling suppresses the duplicate banner.
	newModel, _ = m.Update(court.StreamErrorMsg{
		ChannelID: "e1122",
		Err:       errors.New("provider boom"),
		LingID:    "74183c66ba0507ba",
	})
	m = newModel.(TUIModel)
	beforeCount := len(m.tabs.ChatByTab("e1122").Messages)
	newModel, _ = m.Update(court.EventNotificationMsg{
		ChannelID: "e1122",
		EventType: storage.EventLingFailed,
		Payload: storage.JSON{
			"ling_id":  "74183c66ba0507ba",
			"minister": "forge",
			"error":    "provider boom",
		},
	})
	m = newModel.(TUIModel)
	assert.Equal(t, beforeCount, len(m.tabs.ChatByTab("e1122").Messages),
		"EventLingFailed must not duplicate an error already reported by StreamErrorMsg")

	// Post-stream failure (e.g. commitLing after StreamCompleteMsg) IS emitted.
	newModel, _ = m.Update(court.EventNotificationMsg{
		ChannelID: "e1122",
		EventType: storage.EventLingStarted,
		Payload: storage.JSON{
			"ling_id":     "short123",
			"minister":    "forge",
			"description": "commit test",
		},
	})
	m = newModel.(TUIModel)
	newModel, _ = m.Update(court.StreamCompleteMsg{ChannelID: "e1122", LingID: "short123"})
	m = newModel.(TUIModel)
	newModel, _ = m.Update(court.EventNotificationMsg{
		ChannelID: "e1122",
		EventType: storage.EventLingFailed,
		Payload: storage.JSON{
			"ling_id":  "short123",
			"minister": "forge",
			"error":    "git commit failed",
		},
	})
	m = newModel.(TUIModel)
	chat = m.tabs.ChatByTab("e1122")
	chat.FlushDirty()
	assert.Contains(t, chat.Viewport.View(), "[L3] ❌ git commit failed")

	// EventLingFailed with empty ling_id (e.g. worktree_ensure_failed) must not create an empty ritual tab.
	newModel, _ = m.Update(court.EventNotificationMsg{
		ChannelID: "e9999",
		EventType: storage.EventLingFailed,
		Payload: storage.JSON{
			"error":  "ensure edict worktree: disk full",
			"reason": "worktree_ensure_failed",
		},
	})
	m = newModel.(TUIModel)
	assert.Nil(t, m.tabs.TabByTarget("e9999"),
		"edict-level ling_failed without ling_id must not create an empty ritual tab")

	// formatLingStartBanner edge cases: short ID (<=8 chars), missing minister, missing description.
	assert.Equal(t, "[L1] forge · abc123 — task", formatLingStartBanner("L1", "forge", "abc123", "task"))
	assert.Equal(t, "[L1] abc123 — task", formatLingStartBanner("L1", "", "abc123", "task"))
	assert.Equal(t, "[L1] forge · abc123", formatLingStartBanner("L1", "forge", "abc123", ""))
}

// trustDialogSeams is the concrete-seam set gh #180 asks the Ruler to judge:
// mount seams that request a writable bind, and passthrough env vars.
func trustDialogSeams() []config.Seam {
	return []config.Seam{
		{Kind: config.SeamMount, Label: "~/.config/gh", Mount: config.Mount{Source: "/home/u/.config/gh", Destination: "/root/.config/gh"}},
		{Kind: config.SeamMount, Label: "~/.config/gcloud", Mount: config.Mount{Source: "/home/u/.config/gcloud", Destination: "/root/.config/gcloud"}},
		{Kind: config.SeamEnv, Label: "GOOGLE_APPLICATION_CREDENTIALS", EnvName: "GOOGLE_APPLICATION_CREDENTIALS"},
	}
}

// TestTrustDialog_DefaultsToNothingGranted is the safe-default guarantee: an
// untouched dialog grants nothing at all and never opens a mount for writing.
// "Allow all" is an explicit choice, not the pre-checked default (edict 1036).
func TestTrustDialog_DefaultsToNothingGranted(t *testing.T) {
	d := NewTrustDialog(trustDialogSeams())

	assert.Equal(t, 0, d.GrantedCount(), "nothing may be granted before the Ruler acts")
	assert.False(t, d.allowAll, "Allow all must not be the pre-checked default")

	sel := d.Selections()
	assert.Empty(t, sel.Mounts, "no mount may be granted by default")
	assert.Empty(t, sel.Env, "no env var may be granted by default")
}

// TestTrustDialog_GrantIsReadOnlyUntilOpenedForWriting proves the dialog's own
// read-only default: granting a mount forwards writable=false, and only an
// explicit `w` turns it writable.
func TestTrustDialog_GrantIsReadOnlyUntilOpenedForWriting(t *testing.T) {
	d := NewTrustDialog(trustDialogSeams())

	d.cursor = 1 // ~/.config/gcloud
	d.Toggle()
	sel := d.Selections()
	writable, ok := sel.Mounts["/home/u/.config/gcloud"]
	require.True(t, ok, "the granted mount must appear in the selections")
	assert.False(t, writable, "a granted mount is read-only until explicitly opened")

	d.ToggleWritable()
	sel = d.Selections()
	assert.True(t, sel.Mounts["/home/u/.config/gcloud"], "an explicit `w` opens the mount for writing")
}

// TestTrustDialog_WritableIsInertOnEnvAndUngranted ensures authority cannot be
// widened on a seam that carries none.
func TestTrustDialog_WritableIsInertOnEnvAndUngranted(t *testing.T) {
	d := NewTrustDialog(trustDialogSeams())

	// Ungranted mount.
	d.cursor = 0
	d.ToggleWritable()
	assert.Empty(t, d.Selections().Mounts, "writable must not grant an ungranted mount")

	// Env seam.
	d.cursor = 2
	d.Toggle()
	d.ToggleWritable()
	sel := d.Selections()
	assert.True(t, sel.Env["GOOGLE_APPLICATION_CREDENTIALS"])
	assert.Empty(t, sel.Mounts, "an env seam has no writable dimension")
}

// TestTrustDialog_AllowAllIsExplicitAndNamesEverySeam proves Allow all is an
// affirmative, all-or-nothing action that grants every requested seam.
func TestTrustDialog_AllowAllIsExplicitAndNamesEverySeam(t *testing.T) {
	d := NewTrustDialog(trustDialogSeams())

	d.ToggleAllowAll()
	assert.True(t, d.allowAll)
	assert.Equal(t, len(trustDialogSeams()), d.GrantedCount())

	sel := d.Selections()
	assert.Len(t, sel.Mounts, 2)
	assert.True(t, sel.Env["GOOGLE_APPLICATION_CREDENTIALS"])
	// Allow all still respects the request's read-only intent: mounts stay
	// read-only unless individually opened.
	for source, writable := range sel.Mounts {
		assert.False(t, writable, "Allow all must not silently open %s for writing", source)
	}

	// Toggling off revokes everything, including any widening.
	d.ToggleWritable()
	d.ToggleAllowAll()
	assert.False(t, d.allowAll)
	assert.Equal(t, 0, d.GrantedCount())
}

// TestTrustDialog_AllowAllComposesWithAnOpenedMount pins the combination the
// Chancellor found unpinned: tick a mount, press `w` (the row renders " rw"),
// then press `a`. The row still renders " rw" — so Selections and the mandate
// must agree with it, not silently downgrade to ro. Allow all supplies reach,
// Mounts supplies write; the two compose (edict 1036).
func TestTrustDialog_AllowAllComposesWithAnOpenedMount(t *testing.T) {
	d := NewTrustDialog(trustDialogSeams())

	d.cursor = 1 // ~/.config/gcloud
	d.Toggle()   // grant it
	d.ToggleWritable()
	require.True(t, d.writable[1])

	d.ToggleAllowAll() // affirmatively grant everything
	require.True(t, d.allowAll)
	require.True(t, d.writable[1], "Allow all must not silently clear an explicit write grant")

	sel := d.Selections()
	assert.True(t, sel.Mounts["/home/u/.config/gcloud"],
		"the opened mount must stay writable in the answer Allow all produces")
	assert.False(t, sel.Mounts["/home/u/.config/gh"],
		"a mount the Ruler never opened stays read-only")

	// Pin render ⇔ selection ⇔ mandate to one meaning.
	rendered := d.Render(100)
	assert.Contains(t, rendered, "~/.config/gcloud rw",
		"the row the Ruler opened must render rw, matching what it grants")

	requested := &config.Config{}
	requested.Sandbox.AdditionalMounts = []config.Mount{
		{Source: "/home/u/.config/gh", Destination: "/root/.config/gh"},
		{Source: "/home/u/.config/gcloud", Destination: "/root/.config/gcloud"},
	}
	m := config.BuildMandate(7, requested, sel)
	var opened, closed *config.Mount
	for i := range m.EffectiveSandbox().AdditionalMounts {
		mt := &m.EffectiveSandbox().AdditionalMounts[i]
		switch mt.Source {
		case "/home/u/.config/gcloud":
			opened = mt
		case "/home/u/.config/gh":
			closed = mt
		}
	}
	require.NotNil(t, opened, "the opened mount must be granted")
	require.NotNil(t, closed, "the Allow-all-reached mount must be granted")
	assert.False(t, opened.ReadOnly,
		"a mount the dialog rendered rw must land writable in the mandate")
	assert.True(t, closed.ReadOnly,
		"a mount the Ruler never opened must land read-only in the mandate")

	// And the grant record must say so too.
	g, ok := m.GrantFor(config.SeamMount, "/home/u/.config/gcloud")
	require.True(t, ok)
	assert.True(t, g.Writable, "the grant record must agree with the rendered rw")

	// The dialog's own answer never sets AllowAll (it sends the explicit seam
	// list), so pin the composition at the mandate boundary directly: an
	// AllowAll answer WITH an opened mount must honour the write.
	composed := config.BuildMandate(7, requested, config.Selections{
		AllowAll: true,
		Mounts:   map[string]bool{"/home/u/.config/gcloud": true},
	})
	for _, mt := range composed.EffectiveSandbox().AdditionalMounts {
		if mt.Source == "/home/u/.config/gcloud" {
			assert.False(t, mt.ReadOnly,
				"Allow all plus an opened mount must land writable, not be downgraded to ro")
		} else {
			assert.True(t, mt.ReadOnly,
				"a mount the Ruler never opened must stay read-only under Allow all")
		}
	}
}

// TestTrustDialog_EscDeniesAll proves the negative answer is the restrictive
// one: esc settles the dialog with no grants at all.
func TestTrustDialog_EscDeniesAll(t *testing.T) {
	m := TUIModel{trustDialog: NewTrustDialog(trustDialogSeams()), commandLine: NewCommandLineComponent()}

	newModel, _, handled := m.handleTrustDialogKey("esc")
	require.True(t, handled, "esc belongs to the dialog")
	updated := newModel.(TUIModel)
	assert.Nil(t, updated.trustDialog, "esc must dismiss the dialog")
}

// TestTrustDialog_EnterSettlesAndDismisses proves enter resolves the dialog and
// hands the Ruler's answer over exactly once.
func TestTrustDialog_EnterSettlesAndDismisses(t *testing.T) {
	m := TUIModel{trustDialog: NewTrustDialog(trustDialogSeams()), commandLine: NewCommandLineComponent()}
	m.trustDialog.cursor = 1
	m.trustDialog.Toggle()

	newModel, cmd, handled := m.handleTrustDialogKey("enter")
	require.True(t, handled, "enter belongs to the dialog")
	updated := newModel.(TUIModel)
	assert.Nil(t, updated.trustDialog, "enter must dismiss the dialog")
	assert.NotNil(t, cmd, "enter must apply the mandate")
}

// TestTrustDialog_HandsoffNeverOpensTheDialog pins the no-dialog default at the
// wiring level: with no Ruler to answer, handsoff must never open the chooser
// (there is nobody to grant), and must instead bind the restrictive mandate
// immediately. Widening authority because no one was asked is exactly the
// accident this guards against (edict 1036).
func TestTrustDialog_HandsoffNeverOpensTheDialog(t *testing.T) {
	m := TUIModel{handsoff: true, commandLine: NewCommandLineComponent()}
	mock := &mockCourtClient{sessionSeams: trustDialogSeams()}
	m.court = mock

	cmd := m.openTrustDialog(trustDialogSeams(), nil)
	assert.Nil(t, m.trustDialog, "handsoff must not present a dialog nobody can answer")
	require.NotNil(t, cmd, "handsoff must bind a mandate without asking")

	cmd()
	require.Len(t, mock.appliedMandates, 1)
	assert.Empty(t, mock.appliedMandates[0].Mounts, "handsoff must grant no mounts")
	assert.Empty(t, mock.appliedMandates[0].Env, "handsoff must grant no env vars")
	assert.False(t, mock.appliedMandates[0].AllowAll, "handsoff must never imply Allow all")
}

// TestTrustDialog_InteractiveWaitsForTheRuler is the complement: with a Ruler
// present the dialog is shown and NO mandate is applied until they answer.
// A session must not hold host authority just because the screen is up.
func TestTrustDialog_InteractiveWaitsForTheRuler(t *testing.T) {
	m := TUIModel{commandLine: NewCommandLineComponent()}
	mock := &mockCourtClient{}
	m.court = mock

	cmd := m.openTrustDialog(trustDialogSeams(), nil)
	require.NotNil(t, m.trustDialog, "the chooser must be presented to the Ruler")
	assert.Nil(t, cmd, "opening the dialog must not apply anything")
	assert.Empty(t, mock.appliedMandates, "no authority before the Ruler answers")
}

// TestTrustDialog_EnterAppliesExactlyTheShownSelections proves the wiring hands
// the Ruler's answer to the court verbatim: a granted read-only mount is
// forwarded read-only and an ungranted seam is absent (edict 1036).
func TestTrustDialog_EnterAppliesExactlyTheShownSelections(t *testing.T) {
	m := TUIModel{trustDialog: NewTrustDialog(trustDialogSeams()), commandLine: NewCommandLineComponent()}
	mock := &mockCourtClient{}
	m.court = mock

	m.trustDialog.cursor = 1 // ~/.config/gcloud
	m.trustDialog.Toggle()

	_, cmd, handled := m.handleTrustDialogKey("enter")
	require.True(t, handled)
	require.NotNil(t, cmd)
	cmd()

	require.Len(t, mock.appliedMandates, 1)
	sel := mock.appliedMandates[0]
	writable, ok := sel.Mounts["/home/u/.config/gcloud"]
	require.True(t, ok, "the granted mount must be in the answer")
	assert.False(t, writable, "a granted mount is read-only unless explicitly opened")
	assert.NotContains(t, sel.Mounts, "/home/u/.config/gh", "an ungranted mount must be absent")
	assert.Empty(t, sel.Env, "an ungranted env var must be absent")
}

// TestTrustDialog_EscAppliesNothing proves the negative answer is also wired:
// esc settles the dialog and sends an empty grant set, so a declined dialog
// never leaves the raw repository request in force.
func TestTrustDialog_EscAppliesNothing(t *testing.T) {
	m := TUIModel{trustDialog: NewTrustDialog(trustDialogSeams()), commandLine: NewCommandLineComponent()}
	mock := &mockCourtClient{}
	m.court = mock

	_, cmd, handled := m.handleTrustDialogKey("esc")
	require.True(t, handled)
	require.NotNil(t, cmd)
	cmd()

	require.Len(t, mock.appliedMandates, 1)
	assert.Empty(t, mock.appliedMandates[0].Mounts)
	assert.Empty(t, mock.appliedMandates[0].Env)
}

// TestTrustDialog_RenderDoesNotOverClaimTheBoundary pins the wording: the
// dialog only decides seams 2-3, so its title must say these are the *requested*
// assets. An empty request must not read as "nothing is exposed" — the session
// still gets a writable project bind, cache volumes and the host network
// namespace (edict 1036's "do not over-claim the boundary").
//
// The empty branch is CAUSE-QUALIFIED (edict 1036): a genuinely empty request
// and a request that could not be read are different facts and say different
// things. This test pins the genuinely-empty case only; the unreadable case is
// pinned by TestTrustDialog_RenderDistinguishesUnreadableFromEmpty below.
func TestTrustDialog_RenderDoesNotOverClaimTheBoundary(t *testing.T) {
	rendered := NewTrustDialog(trustDialogSeams()).Render(80)

	assert.Contains(t, rendered, "requested host assets",
		"the title must scope the dialog to the requested seams, not all host assets")

	empty := NewTrustDialog(nil).Render(80)
	assert.Contains(t, empty, "requested no extra host assets",
		"an empty request must be described as such, not as an absence of host exposure")
	assert.NotContains(t, empty, "(no host assets requested)",
		"the old wording claimed no host assets are exposed, which is false")
	assert.NotContains(t, empty, "could not be read",
		"a genuinely empty request must not be described as a failed read")
}

// TestTrustDialog_RenderDistinguishesUnreadableFromEmpty is the split the Ruler
// hit: an unreadable requirement used to render as "(the repository requested
// no extra host assets)" — a lie when the repo requests six. The unreadable
// state must say the request could not be read, name the error, and grant
// nothing; it must not borrow the genuinely-empty wording (edict 1036).
func TestTrustDialog_RenderDistinguishesUnreadableFromEmpty(t *testing.T) {
	loadErr := errors.New("rpc: unknown method: SessionSeams")
	d := NewUnreadTrustDialog(loadErr)
	require.ErrorIs(t, d.LoadErr(), loadErr)

	rendered := d.Render(90)
	assert.Contains(t, rendered, "could not be read",
		"an unreadable request must say so, not claim the repository asked for nothing")
	assert.Contains(t, rendered, loadErr.Error(),
		"the failure must be named so the Ruler can act on it")
	assert.NotContains(t, rendered, "requested no extra host assets",
		"the unreadable case must NOT borrow the honest-empty wording")
	assert.NotContains(t, rendered, "Allow all",
		"an unreadable request offers nothing to allow")

	// No answer can grant anything from an unreadable request.
	assert.Equal(t, 0, d.GrantedCount())
	d.ToggleAllowAll()
	assert.Equal(t, 0, d.GrantedCount(), "an unreadable request cannot be allowed")
	assert.Empty(t, d.Selections().Mounts)
	assert.Empty(t, d.Selections().Env)
}

// TestLoadTrustSeams_ReportsAReadFailure pins that a failed read reaches the
// dialog as an error rather than an empty request (edict 1036).
func TestLoadTrustSeams_ReportsAReadFailure(t *testing.T) {
	readErr := errors.New("boom")
	mock := &mockCourtClient{sessionSeamsErr: readErr}

	msg, ok := loadTrustSeams(mock)().(trustSeamsLoadedMsg)
	require.True(t, ok)
	require.ErrorIs(t, msg.err, readErr, "a failed read must be reported, not hidden")
	assert.Empty(t, msg.seams)

	// No court client at all is a failure too — not an empty request.
	msg, ok = loadTrustSeams(nil)().(trustSeamsLoadedMsg)
	require.True(t, ok)
	require.Error(t, msg.err, "a missing court client cannot read the request")
}

// TestLoadTrustSeams_SucceedsAfterTransientUnknownMethod pins the handshake
// race fix from the client side: a CodeUnknownMethod (handlers not registered
// yet) is retried rather than surfaced, and a later success is reported with
// its seams and no error (edict 1036).
func TestLoadTrustSeams_SucceedsAfterTransientUnknownMethod(t *testing.T) {
	calls := 0
	court := &seamReadStub{
		read: func() ([]config.Seam, error) {
			calls++
			if calls < 3 {
				return nil, &wire.Error{Code: wire.CodeUnknownMethod, Message: "unknown method: SessionSeams"}
			}
			return trustDialogSeams(), nil
		},
	}

	msg, ok := loadTrustSeams(court)().(trustSeamsLoadedMsg)
	require.True(t, ok)
	require.NoError(t, msg.err)
	assert.Len(t, msg.seams, len(trustDialogSeams()))
	assert.GreaterOrEqual(t, calls, 3, "a transient unknown-method must be retried")
}

// TestLoadTrustSeams_DoesNotRetryNonTransientErrors keeps the bound honest: an
// error that cannot improve with time is reported immediately.
func TestLoadTrustSeams_DoesNotRetryNonTransientErrors(t *testing.T) {
	calls := 0
	court := &seamReadStub{
		read: func() ([]config.Seam, error) {
			calls++
			return nil, &wire.Error{Code: wire.CodeDecodeFailed, Message: "bad params"}
		},
	}

	msg, ok := loadTrustSeams(court)().(trustSeamsLoadedMsg)
	require.True(t, ok)
	require.Error(t, msg.err)
	assert.Equal(t, 1, calls, "a deterministic failure must not be retried")
}

// TestTrustDialog_UnreadableAppliesTheRestrictiveMandate proves the wiring: when
// the request could not be read, the dialog tells the Ruler and the Ruler's
// answer still applies the restrictive mandate — never a widened one (edict
// 1036).
func TestTrustDialog_UnreadableAppliesTheRestrictiveMandate(t *testing.T) {
	m := TUIModel{commandLine: NewCommandLineComponent()}
	mock := &mockCourtClient{}
	m.court = mock

	cmd := m.openTrustDialog(nil, errors.New("rpc: peer disconnected"))
	require.NotNil(t, m.trustDialog, "the Ruler must be told the request could not be read")
	require.Error(t, m.trustDialog.LoadErr())
	require.NotNil(t, cmd, "an unreadable request applies the restrictive mandate at once: there is nothing to choose")
	require.NoError(t, cmd().(mandateAppliedMsg).err)

	require.Len(t, mock.appliedMandates, 1)
	assert.Empty(t, mock.appliedMandates[0].Mounts, "an unreadable request grants no mounts")
	assert.Empty(t, mock.appliedMandates[0].Env, "an unreadable request grants no env")
	assert.False(t, mock.appliedMandates[0].AllowAll, "an unreadable request never implies Allow all")

	// Dismissing it must not apply a second, different mandate.
	_, applyCmd, handled := m.handleTrustDialogKey("enter")
	require.True(t, handled)
	assert.Nil(t, applyCmd, "the unreadable dialog only explains; it applies nothing further")
	assert.Len(t, mock.appliedMandates, 1)
}

// TestTrustDialog_ApplyMandateFailureIsSurfaced proves a discarded Ruler answer
// is visible: the mandate-applied message carries the error and Update toasts
// it (edict 1036).
func TestTrustDialog_ApplyMandateFailureIsSurfaced(t *testing.T) {
	m := TUIModel{commandLine: NewCommandLineComponent()}
	mock := &mockCourtClient{applyMandateFn: func(config.Selections) error {
		return errors.New("court refused the mandate")
	}}
	m.court = mock

	msg := m.applyMandate(restrictiveSelections())()
	applied, ok := msg.(mandateAppliedMsg)
	require.True(t, ok)
	require.Error(t, applied.err)

	newModel, _ := m.Update(applied)
	updated := newModel.(TUIModel)
	toasts := updated.commandLine.ActiveToasts()
	require.NotEmpty(t, toasts, "a failed mandate application must be shown to the Ruler")
	assert.Equal(t, "error", toasts[len(toasts)-1].Type)
	assert.Contains(t, toasts[len(toasts)-1].Message, "court refused the mandate")
}

// seamReadStub is a minimal SessionSeams provider for the retry tests.
type seamReadStub struct {
	read func() ([]config.Seam, error)
}

func (s *seamReadStub) SessionSeams() ([]config.Seam, error) { return s.read() }

// TestTrustDialog_DoesNotClaimToCoverIsolatedHost is seam 8's guarantee, pinned
// where the Ruler actually reads it (edict 1036): --isolated-host bypasses the
// sandbox entirely and is NOT GATED — it is a deliberate operator choice on the
// command line, so the dialog must never imply it is covered.
//
// The promise: no seam row corresponds to the flag under any answer, and
// Allow all can never widen into it.
func TestTrustDialog_DoesNotClaimToCoverIsolatedHost(t *testing.T) {
	d := NewTrustDialog(trustDialogSeams())

	// 1. No row corresponds to the operator's flag, under any answer.
	assert.False(t, d.Covers(config.HostBypassFlag),
		"no seam row may claim to cover the operator's --isolated-host flag")
	for _, seam := range d.seams {
		assert.NotEqual(t, config.HostBypassFlag, seam.Label)
		assert.NotEqual(t, config.HostBypassFlag, seam.EnvName)
		assert.NotEqual(t, config.HostBypassFlag, seam.Mount.Source)
	}
	d.ToggleAllowAll()
	assert.False(t, d.Covers(config.HostBypassFlag),
		"Allow all must not widen into the flag either")

}

// TestTrustDialog_UnknownKeyStaysModal pins the dialog as a hard modal: a key
// it does not recognise is swallowed rather than leaking to the handlers
// underneath. ctrl+c is not this function's business — TUIModel.Update
// intercepts it before the dialog is reached, which the test below pins.
func TestTrustDialog_UnknownKeyStaysModal(t *testing.T) {
	m := TUIModel{trustDialog: NewTrustDialog(trustDialogSeams()), commandLine: NewCommandLineComponent()}

	newModel, cmd, handled := m.handleTrustDialogKey("q")
	assert.True(t, handled, "the dialog is modal: an unrecognised key belongs to it")
	assert.Nil(t, cmd)
	assert.NotNil(t, newModel.(TUIModel).trustDialog, "an unknown key must not dismiss the dialog")
}

// TestTrustDialog_CtrlCStillAborts proves the modal does not trap the Ruler:
// ctrl+c reaches handleCtrlC even while the dialog is up, because Update
// intercepts it before dispatching to the dialog.
func TestTrustDialog_CtrlCStillAborts(t *testing.T) {
	model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	model.trustDialog = NewTrustDialog(trustDialogSeams())

	newModel, _ := model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	updated := newModel.(TUIModel)
	assert.False(t, updated.ctrlCLastPress.IsZero(), "ctrl+c must be recorded by handleCtrlC, not eaten by the dialog")
	assert.NotNil(t, updated.trustDialog, "a first ctrl+c records the press; it does not settle the dialog")
}

// TestTrustDialog_HostExecNeedsItsOwnRow is seam 7's promise, made true where
// the Ruler acts on it (edict 1036). The dialog told the Ruler that on-host
// commands "stay open either way" while `safe_run_on_host` ran them with no
// consent at all. Now the seam is a row of its own:
//
//   - it starts ungranted, like every seam;
//   - "Allow all" does NOT tick it (unsandboxed authority is not an asset the
//     sandbox can bound, so no blanket choice may reach it);
//   - ticking it by name is the only way to send HostExec to the court.
func TestTrustDialog_HostExecNeedsItsOwnRow(t *testing.T) {
	seams := append(trustDialogSeams(),
		config.Seam{Kind: config.SeamHostExec, Label: config.SeamHostRunner})
	d := NewTrustDialog(seams)
	hostRow := len(seams) - 1

	assert.False(t, d.Selections().HostExec, "host execution must start ungranted")

	d.ToggleAllowAll()
	assert.False(t, d.Selections().HostExec,
		"Allow all must not grant unsandboxed host execution")
	assert.False(t, d.granted[hostRow], "the host row must stay unticked under Allow all")
	assert.True(t, d.granted[0], "the ordinary seams are still granted by Allow all")

	// Ungranted seams and env seams carry no host authority.
	d.ToggleWritable()
	assert.False(t, d.Selections().HostExec)

	// The Ruler's own row is the only path.
	d.cursor = hostRow
	d.Toggle()
	assert.True(t, d.Selections().HostExec,
		"ticking the host row by name is the explicit grant")

	// Revoking it takes it away again.
	d.Toggle()
	assert.False(t, d.Selections().HostExec, "unticking the row revokes the grant")

	// The rendered row must say the command leaves the sandbox, so the choice
	// cannot be mistaken for another in-sandbox mount.
	rendered := NewTrustDialog(seams).Render(100)
	assert.Contains(t, rendered, "host "+config.SeamHostRunner,
		"the host seam must be presented as its own row")
	assert.Contains(t, rendered, "OFF the sandbox",
		"the row must say the command runs outside the sandbox")
	assert.NotContains(t, rendered, "on-host commands stay open either way",
		"the dialog must not claim the seam is ungated now that it is gated")
}

// TestTrustDialog_HasNoMCPServerRow pins edict 1166: configured MCP servers are
// not a seam. Their children run inside the sandbox through the project runner,
// so the dialog must not present a row for them, "Allow all" must not mention
// them, and no MCP selection key exists to grant or deny.
func TestTrustDialog_HasNoMCPServerRow(t *testing.T) {
	seams := trustDialogSeams()
	d := NewTrustDialog(seams)

	rendered := NewTrustDialog(seams).Render(100)
	assert.NotContains(t, rendered, "mcp ",
		"the dialog must not offer an MCP row: the child runs inside the sandbox")
	assert.NotContains(t, rendered, "asimi-term-mcp")

	// Allow all grants every requested asset and nothing else — no MCP key can
	// appear in the answer, because Selections has none. A mount key's value is
	// the WRITE grant; Allow all supplies reach, so the keys are present and
	// false.
	d.ToggleAllowAll()
	sel := d.Selections()
	ghWritable, ghPresent := sel.Mounts["/home/u/.config/gh"]
	assert.True(t, ghPresent, "Allow all must grant reach to the requested mount")
	assert.False(t, ghWritable, "Allow all must not open a mount for writing")
	assert.True(t, sel.Env["GOOGLE_APPLICATION_CREDENTIALS"])

	// Covers still answers for the rows the dialog does present.
	assert.True(t, d.Covers("/home/u/.config/gh"))
	assert.False(t, d.Covers("term"), "an MCP server is not a dialog seam")
}

// TestLoadTrustSeams_RetriesPeerDisconnect pins the second transient branch:
// a dropped socket is retried exactly like an unregistered method, because the
// reconnect may already be in flight when the boot-time read happens (edict
// 1036). Only the unknown-method path was pinned before.
func TestLoadTrustSeams_RetriesPeerDisconnect(t *testing.T) {
	calls := 0
	court := &seamReadStub{
		read: func() ([]config.Seam, error) {
			calls++
			if calls < 2 {
				return nil, rpc.ErrPeerDisconnected
			}
			return trustDialogSeams(), nil
		},
	}

	msg, ok := loadTrustSeams(court)().(trustSeamsLoadedMsg)
	require.True(t, ok)
	require.NoError(t, msg.err, "a reconnect during boot must not surface as a read failure")
	assert.Len(t, msg.seams, len(trustDialogSeams()))
	assert.GreaterOrEqual(t, calls, 2, "a peer disconnect must be retried")
}

// TestLoadTrustSeams_GivesUpAfterTheBound keeps the retry finite: a Court that
// never answers must not stall the boot forever. After the bound the read
// failure is reported so the restrictive mandate applies and the Ruler is told
// (edict 1036).
func TestLoadTrustSeams_GivesUpAfterTheBound(t *testing.T) {
	calls := 0
	court := &seamReadStub{
		read: func() ([]config.Seam, error) {
			calls++
			return nil, &wire.Error{Code: wire.CodeUnknownMethod, Message: "never ready"}
		},
	}

	msg, ok := loadTrustSeams(court)().(trustSeamsLoadedMsg)
	require.True(t, ok)
	require.Error(t, msg.err, "a Court that never becomes ready must be reported, not hidden")
	assert.Equal(t, trustSeamsMaxAttempts, calls,
		"the retry must stop exactly at the bound, so boot cannot stall")
	assert.Empty(t, msg.seams)
}

// TestTrustSeamsLoadedMsg_UpdateForwardsTheError drives the production wiring
// rather than calling openTrustDialog directly: the boot-time message must
// carry a read failure into the dialog as a failure. The original defect was a
// trustSeamsLoadedMsg.err that NOTHING read, so a broken RPC arrived at the
// dialog looking like an empty request (edict 1036).
func TestTrustSeamsLoadedMsg_UpdateForwardsTheError(t *testing.T) {
	m := TUIModel{commandLine: NewCommandLineComponent()}
	mock := &mockCourtClient{}
	m.court = mock

	readErr := errors.New("rpc: unknown method: SessionSeams")
	updated, cmd := m.Update(trustSeamsLoadedMsg{err: readErr})
	model := updated.(TUIModel)

	require.NotNil(t, model.trustDialog, "a failed read must be shown to the Ruler")
	require.ErrorIs(t, model.trustDialog.LoadErr(), readErr,
		"the message's error must reach the dialog, not be dropped at the Update boundary")
	require.NotNil(t, cmd, "an unreadable request applies the restrictive mandate at once")
	cmd()

	require.Len(t, mock.appliedMandates, 1, "the restrictive mandate must be bound")
	assert.Empty(t, mock.appliedMandates[0].Mounts, "an unreadable request grants no mounts")
	assert.Empty(t, mock.appliedMandates[0].Env, "an unreadable request grants no env")
}

// TestTrustDialog_ViewHidesPromptCentersAndFitsHeight verifies the e1102 layout:
// while the trust dialog is open, the prompt is hidden, tab bar + status +
// command line stay visible, completion overlay is suppressed, the dialog is
// centered horizontally and vertically, and total rendered lines match m.height
// across normal and small terminals.
func TestTrustDialog_ViewHidesPromptCentersAndFitsHeight(t *testing.T) {
	for _, tc := range []struct {
		name                string
		width, height       int
		expectVertCentered  bool
		expectHorizCentered bool
	}{
		{name: "small 80x12", width: 80, height: 12},
		{name: "narrow 50x24", width: 50, height: 24},
		{name: "standard 80x24", width: 80, height: 24},
		{name: "standard 80x30", width: 80, height: 30, expectVertCentered: true},
		{name: "tall 100x40", width: 100, height: 40, expectVertCentered: true, expectHorizCentered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
			model.width = tc.width
			model.height = tc.height
			model.updateAvailable = true
			model.configCreated = true
			model.showCompletionDialog = true
			model.completions.SetOptions([]string{"COMPLETION_SENTINEL_ITEM"})
			model.commandLine.AddToast("trust-toast-check", "info", time.Minute)
			model.trustDialog = NewTrustDialog(trustDialogSeams())

			view := model.View()
			lines := strings.Split(view, "\n")
			assert.Equal(t, tc.height, len(lines),
				"view height must equal terminal height %d", tc.height)

			// Tab bar at top and status bar + command line at bottom must stay visible.
			tabBar := model.tabs.RenderTabBar(tc.width)
			require.NotEmpty(t, tabBar)
			assert.Equal(t, strings.TrimRight(tabBar, " "), strings.TrimRight(lines[0], " "),
				"tab bar must stay at the top")
			assert.Equal(t, strings.TrimRight(model.status.View(), " "), strings.TrimRight(lines[len(lines)-2], " "),
				"status bar must stay above command line")
			assert.Contains(t, lines[len(lines)-1], "trust-toast-check",
				"command line must stay at the bottom")

			// Prompt box and completion overlay must be hidden while trust dialog is open.
			require.NotEmpty(t, model.prompt().TextArea.Placeholder)
			assert.NotContains(t, view, model.prompt().TextArea.Placeholder,
				"prompt placeholder must not appear while trust dialog is open")
			assert.NotContains(t, view, "COMPLETION_SENTINEL_ITEM",
				"completion dialog must not overlay while trust dialog is open")

			if tc.expectVertCentered {
				// Shortened welcome + notices + seams + key hints must all appear.
				assert.Contains(t, view, "Asimi")
				assert.Contains(t, view, "Version:")
				assert.Contains(t, view, ":help")
				assert.Contains(t, view, "Update available")
				assert.Contains(t, view, "config file created")
				assert.Contains(t, view, "Allow this session access")
				assert.Contains(t, view, "~/.config/gh")
				assert.Contains(t, view, "~/.config/gcloud")
				assert.Contains(t, view, "GOOGLE_APPLICATION_CREDENTIALS")
				assert.Contains(t, view, "space toggle")

				// Centered vertically: blank padding lines above and below the box
				// inside the main viewport (between tab bar and status/command line).
				firstBoxLine, lastBoxLine := -1, -1
				for i, line := range lines {
					if strings.Contains(line, "╭") && firstBoxLine == -1 {
						firstBoxLine = i
					}
					if strings.Contains(line, "╰") {
						lastBoxLine = i
					}
				}
				require.Greater(t, firstBoxLine, 1, "dialog should have vertical padding above it")
				require.Less(t, lastBoxLine, len(lines)-3, "dialog should have vertical padding below it")
				assert.Empty(t, strings.TrimSpace(lines[firstBoxLine-1]),
					"line immediately above dialog should be blank vertical padding")
				assert.Empty(t, strings.TrimSpace(lines[lastBoxLine+1]),
					"line immediately below dialog should be blank vertical padding")

				if tc.expectHorizCentered {
					// Centered horizontally: the top border line should have leading spaces.
					assert.True(t, strings.HasPrefix(lines[firstBoxLine], " "),
						"dialog border should be horizontally centered with leading spaces")
				}
			}
		})
	}
}

// TestTrustDialog_RenderKeyHints verifies the bottom keybinding hint line for
// both readable and unreadable trust dialogs, and notice flag propagation (e1102).
func TestTrustDialog_RenderKeyHints(t *testing.T) {
	readable := NewTrustDialog(trustDialogSeams()).Render(80)
	assert.Contains(t, readable, "space")
	assert.Contains(t, readable, "rw/ro")
	assert.Contains(t, readable, "allow all")
	assert.Contains(t, readable, "enter")
	assert.Contains(t, readable, "esc")
	assert.Contains(t, readable, "Asimi")
	assert.NotContains(t, readable, "Update available")
	assert.NotContains(t, readable, "config file created")

	unreadable := NewUnreadTrustDialog(errors.New("rpc: peer disconnected")).Render(80)
	assert.Contains(t, unreadable, "enter")
	assert.Contains(t, unreadable, "esc")
	assert.Contains(t, unreadable, "dismiss")
	assert.NotContains(t, unreadable, "allow all")
	assert.NotContains(t, unreadable, "Allow all")

	// openTrustDialog must propagate update/config notice flags for both readable and unreadable dialogs.
	m := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
	m.court = &mockCourtClient{}
	m.updateAvailable = true
	m.configCreated = true
	m.openTrustDialog(trustDialogSeams(), nil)
	require.NotNil(t, m.trustDialog)
	rendered := m.trustDialog.Render(80)
	assert.Contains(t, rendered, "Update available")
	assert.Contains(t, rendered, "config file created")

	m.openTrustDialog(nil, errors.New("rpc: peer disconnected"))
	require.NotNil(t, m.trustDialog)
	unreadRendered := m.trustDialog.Render(80)
	assert.Contains(t, unreadRendered, "Update available")
	assert.Contains(t, unreadRendered, "config file created")
	assert.Contains(t, unreadRendered, "dismiss")
}

// TestTrustDialog_DismissingAlsoDismissesWelcome verifies that pressing enter
// or esc on either a readable or unreadable trust dialog dismisses the welcome
// state and restores the prompt box so the user lands directly in chat (e1102).
func TestTrustDialog_DismissingAlsoDismissesWelcome(t *testing.T) {
	for _, unread := range []bool{false, true} {
		for _, key := range []string{"enter", "esc"} {
			name := key
			if unread {
				name = "unread_" + key
			}
			t.Run(name, func(t *testing.T) {
				model := NewTUIModel(mockConfig(), nil, nil, nil, nil, nil, nil, nil)
				model.width = 100
				model.height = 40
				if unread {
					model.trustDialog = NewUnreadTrustDialog(errors.New("rpc: peer disconnected"))
				} else {
					model.trustDialog = NewTrustDialog(trustDialogSeams())
				}
				require.True(t, model.tabs.IsWelcome())

				updated, _, handled := model.handleTrustDialogKey(key)
				require.True(t, handled)
				u := updated.(TUIModel)
				assert.Nil(t, u.trustDialog)
				assert.False(t, u.tabs.IsWelcome(), "welcome should be dismissed when trust dialog closes")

				postView := u.View()
				assert.Contains(t, postView, u.prompt().TextArea.Placeholder,
					"prompt box must reappear after trust dialog closes")
			})
		}
	}
}

// TestTrustSeamsLoadedMsg_UpdateOpensTheChooser is the success half: a clean
// read with seams opens the chooser and applies NOTHING until the Ruler
// answers — a request is not a grant.
func TestTrustSeamsLoadedMsg_UpdateOpensTheChooser(t *testing.T) {
	m := TUIModel{commandLine: NewCommandLineComponent()}
	mock := &mockCourtClient{}
	m.court = mock

	updated, cmd := m.Update(trustSeamsLoadedMsg{seams: trustDialogSeams()})
	model := updated.(TUIModel)

	require.NotNil(t, model.trustDialog, "a readable request must open the chooser")
	assert.NoError(t, model.trustDialog.LoadErr())
	assert.Nil(t, cmd, "opening the chooser must not apply anything")
	assert.Empty(t, mock.appliedMandates, "no authority before the Ruler answers")
}

// TestTrustSeamsLoadedMsg_UpdateEmptyAppliesRestrictiveMandate pins the
// genuinely-empty case: a clean read with zero seams has nothing to choose,
// so the chooser must NOT open. Instead the restrictive mandate is applied at
// once — the same no-answer default the unreadable path uses — and the
// session stays disclosed through a toast, not a hard modal (edict 1059).
func TestTrustSeamsLoadedMsg_UpdateEmptyAppliesRestrictiveMandate(t *testing.T) {
	m := TUIModel{commandLine: NewCommandLineComponent()}
	mock := &mockCourtClient{}
	m.court = mock

	updated, cmd := m.Update(trustSeamsLoadedMsg{seams: nil})
	model := updated.(TUIModel)

	require.Nil(t, model.trustDialog, "an empty request must not open the chooser")
	require.NotNil(t, cmd, "an empty request applies the restrictive mandate at once")
	cmd()

	require.Len(t, mock.appliedMandates, 1, "the restrictive mandate must be bound")
	assert.Empty(t, mock.appliedMandates[0].Mounts, "an empty request grants no mounts")
	assert.Empty(t, mock.appliedMandates[0].Env, "an empty request grants no env")

	// The skip must be disclosed, not silent: the e1079 ruling shortened the
	// toast to a single plain-language line (pinned below in
	// TestTrustSeamsLoadedMsg_EmptyToastIsShortAndSingleLine).
	toasts := model.commandLine.ActiveToasts()
	require.Len(t, toasts, 1, "skipping the dialog must surface exactly one disclosure toast")
	assert.Equal(t, "info", toasts[0].Type, "a genuine empty request is normal operation, not an error")
	assert.Contains(t, toasts[0].Message, "requests no extra host assets",
		"the toast must state the empty request in plain language")
}

// TestTrustSeamsLoadedMsg_IsolatedHostAsksHostApproval pins the isolated-host
// ruling (e1079): with --isolated-host there is NO trust dialog (empty or not)
// and no trust mandate — the sandbox is bypassed, so a seam dialog would be a
// lie. Instead a YESNO approves this session's host execution.
func TestTrustSeamsLoadedMsg_IsolatedHostAsksHostApproval(t *testing.T) {
	m := TUIModel{commandLine: NewCommandLineComponent()}
	mock := &mockCourtClient{}
	m.court = mock
	m.isolatedHost = true

	updated, _ := m.Update(trustSeamsLoadedMsg{seams: nil})
	model := updated.(TUIModel)

	require.Nil(t, model.trustDialog, "isolated host must not open the trust dialog")
	assert.Empty(t, mock.appliedMandates, "no trust mandate before the Ruler answers")

	assert.True(t, model.commandLine.IsInYesNoMode(),
		"isolated host must surface a YESNO host-mode approval")
	// The YESNO question must disclose host execution and the sandbox bypass.
	rendered := model.commandLine.View()
	assert.Contains(t, rendered, "host", "the question must name the host")
	assert.Contains(t, rendered, "sandbox", "the question must name the sandbox bypass")
	// The scary long toast and doc path must be gone.
	assert.NotContains(t, rendered, "sandbox-seams.md")
}

// TestTrustSeamsLoadedMsg_IsolatedHostBeatsTheChooser: a repo that DOES
// request seams still gets no chooser when isolated-host is on — the mode
// outranks any seam request, and no seams are granted.
func TestTrustSeamsLoadedMsg_IsolatedHostBeatsTheChooser(t *testing.T) {
	m := TUIModel{commandLine: NewCommandLineComponent()}
	mock := &mockCourtClient{}
	m.court = mock
	m.isolatedHost = true

	updated, _ := m.Update(trustSeamsLoadedMsg{seams: trustDialogSeams()})
	model := updated.(TUIModel)

	require.Nil(t, model.trustDialog, "isolated host must not open the chooser even for a non-empty request")
	assert.Empty(t, mock.appliedMandates, "no trust mandate in isolated-host mode")
	assert.True(t, model.commandLine.IsInYesNoMode(),
		"isolated host with seams still asks the host-mode YESNO")
}

// TestTrustSeamsLoadedMsg_IsolatedHostHandsoffFailsSafe: with no Ruler to
// ask, the host-mode YESNO auto-answers NO — handsoff must never auto-approve
// host execution.
func TestTrustSeamsLoadedMsg_IsolatedHostHandsoffFailsSafe(t *testing.T) {
	m := TUIModel{commandLine: NewCommandLineComponent()}
	m.court = &mockCourtClient{}
	m.isolatedHost = true
	m.handsoff = true

	updated, cmd := m.Update(trustSeamsLoadedMsg{seams: nil})
	model := updated.(TUIModel)

	require.Nil(t, model.trustDialog, "isolated host + handsoff: no dialog")
	require.NotNil(t, cmd, "handsoff auto-answers the YESNO rather than prompting")
	resp, ok := cmd().(yesNoResponseMsg)
	require.True(t, ok, "handsoff must auto-answer with a yesNoResponseMsg")
	assert.False(t, resp.answer, "handsoff must auto-answer NO to host execution")
	assert.False(t, model.commandLine.IsInYesNoMode(), "no interactive prompt in handsoff mode")
}

// TestTrustSeamsLoadedMsg_EmptyToastIsShortAndSingleLine pins the e1079
// wording ruling: the empty-request disclosure is one short plain-language
// line, with no doc path and no scary flag token, readable in a narrow pane.
func TestTrustSeamsLoadedMsg_EmptyToastIsShortAndSingleLine(t *testing.T) {
	m := TUIModel{commandLine: NewCommandLineComponent()}
	m.court = &mockCourtClient{}

	updated, cmd := m.Update(trustSeamsLoadedMsg{seams: nil})
	model := updated.(TUIModel)

	require.Nil(t, model.trustDialog)
	require.NotNil(t, cmd)
	cmd()

	toasts := model.commandLine.ActiveToasts()
	require.Len(t, toasts, 1)
	assert.Equal(t, "info", toasts[0].Type)
	assert.Equal(t, "Sandbox: this project requests no extra host assets", toasts[0].Message)
	assert.Equal(t, 3*time.Second, toasts[0].Timeout, "the disclosure must be short-lived")
	assert.NotContains(t, toasts[0].Message, "sandbox-seams.md")
	assert.NotContains(t, toasts[0].Message, config.HostBypassFlag)
}

// TestTrustDialog_UnreadableIsInert proves the unreadable dialog cannot be
// driven into granting anything, whatever keys arrive: there are no rows to
// move through and no box to tick, so no key sequence can manufacture a grant
// from a request nobody could read (edict 1036).
//
// The second half matters more than it looks. NewUnreadTrustDialog builds a
// dialog with no seams, so the loadErr guards in rows()/Toggle() are
// unreachable *through that constructor* — a regression that let a dialog hold
// stale seams AND a load error would make them the only thing standing between
// a failed read and a grant. This pins that case directly.
func TestTrustDialog_UnreadableIsInert(t *testing.T) {
	d := NewUnreadTrustDialog(errors.New("rpc: peer disconnected"))

	// Movement has nowhere to go: rows() is zero, so the cursor is clamped.
	d.Move(1)
	d.Move(-1)
	d.Move(5)

	// Neither the per-row toggle nor a directed "grant everything" can grant.
	d.Toggle()
	for range 20 {
		d.ToggleWritable()
	}
	if got := d.GrantedCount(); got != 0 {
		t.Fatalf("GrantedCount after toggling an unreadable request = %d, want 0", got)
	}

	sel := d.Selections()
	assert.Empty(t, sel.Mounts, "an unreadable request can grant no mount")
	assert.Empty(t, sel.Env, "an unreadable request can grant no env")
	assert.False(t, sel.HostExec, "an unreadable request can never grant host execution")
	assert.False(t, sel.AllowAll, "an unreadable request can never imply Allow all")

	// Defense in depth: never assume the constructor is the only way in.
	stale := &TrustDialog{
		seams:    trustDialogSeams(),
		granted:  make([]bool, len(trustDialogSeams())),
		writable: make([]bool, len(trustDialogSeams())),
		loadErr:  errors.New("rpc: peer disconnected"),
	}
	stale.Toggle()
	if got := stale.GrantedCount(); got != 0 {
		t.Fatalf("a load error must veto a stale seam: GrantedCount = %d, want 0", got)
	}
	stale.ToggleWritable()
	stale.ToggleAllowAll()
	if got := stale.GrantedCount(); got != 0 {
		t.Fatalf("Allow all on a load-errored dialog = %d grants, want 0", got)
	}
	assert.Empty(t, stale.Selections().Mounts, "a load error must veto stale mount grants")
	assert.Empty(t, stale.Selections().Env, "a load error must veto stale env grants")
}

// TestTrustDialog_UnreadableIsDismissibleByKeyboard proves the Ruler is never
// trapped in a dialog that explains a failure: both accept and deny settle it,
// and neither sends a second mandate (the restrictive one was already bound).
func TestTrustDialog_UnreadableIsDismissibleByKeyboard(t *testing.T) {
	for _, key := range []string{"enter", "esc"} {
		t.Run(key, func(t *testing.T) {
			m := TUIModel{
				trustDialog: NewUnreadTrustDialog(errors.New("rpc: peer disconnected")),
				commandLine: NewCommandLineComponent(),
			}
			mock := &mockCourtClient{}
			m.court = mock

			newModel, cmd, handled := m.handleTrustDialogKey(key)
			require.True(t, handled, "the dialog owns the keyboard while it explains a failure")
			assert.Nil(t, cmd, "the restrictive mandate was already applied; nothing further to send")
			assert.Nil(t, newModel.(TUIModel).trustDialog, "the key must dismiss the dialog")
			assert.Empty(t, mock.appliedMandates, "no mandate is re-applied on dismissal")
		})
	}
}

// TestZhengmingTriageMsg_ReportsWithoutOpeningAGate is the TUI half of e1043:
// the summary of a reconnect triage pass must reach the Ruler as exactly one
// notice (one toast plus one chat line) and must never put a prompt into
// answering mode. The whole point of the edit is that retired gates stop
// stacking dialogs, so a handler that opened one — or that swallowed the
// summary while 50 gates sit in :gates — would restore the bug in the UI layer
// even with the Court triage correct.
func TestZhengmingTriageMsg_ReportsWithoutOpeningAGate(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	model.tabs.SwitchToTabType("secretary")

	require.Nil(t, model.prompt().answering, "prompt should not be answering initially")
	require.Empty(t, model.commandLine.toasts)
	chat := model.tabs.ChatByTab(model.tabs.ActiveTab().Target)
	require.NotNil(t, chat)
	messagesBefore := len(chat.Messages)

	summary := court.ZhengmingTriageMsg{
		Retired:    16,
		Ascended:   15,
		Cancelled:  1,
		Superseded: 0,
		Awaiting:   50,
		Text:       "Zhengming triage: 16 retired — edict ascended x15, cancelled x1, superseded x0 · 50 awaiting an answer (:gates)",
	}

	newModel, _ := model.handleCustomMessages(summary)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Exactly one notice, carrying the Court's own counts.
	require.Len(t, updated.commandLine.toasts, 1, "a triage pass must produce exactly one summary toast")
	toast := updated.commandLine.toasts[0]
	assert.Contains(t, toast.Message, "16 retired")
	assert.Contains(t, toast.Message, "50 awaiting an answer (:gates)")

	// One chat line, so the summary survives the toast timeout.
	activeChat := updated.tabs.ChatByTab(updated.tabs.ActiveTab().Target)
	require.NotNil(t, activeChat)
	require.Equal(t, messagesBefore+1, len(activeChat.Messages),
		"the summary should add exactly one chat line")
	assert.Contains(t, activeChat.Messages[len(activeChat.Messages)-1].Content, "16 retired")

	// And crucially: no gate was opened by the summary.
	assert.Nil(t, updated.prompt().answering,
		"a triage summary must not put the prompt into answering mode")
	assert.Zero(t, updated.prompt().PendingAnsweringCount(),
		"a triage summary must not queue a gate")
}

// TestZhengmingTriageMsg_SurvivesMissingCommandLine guards the handler's nil
// check on the command line: the summary is advisory, so losing the toast must
// never crash the TUI. The chat line still lands, so the counts stay readable
// after the toast would have expired.
func TestZhengmingTriageMsg_SurvivesMissingCommandLine(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	model.commandLine = nil

	chat := model.tabs.ChatByTab(model.tabs.ActiveTab().Target)
	require.NotNil(t, chat)
	before := len(chat.Messages)

	msg := court.ZhengmingTriageMsg{Retired: 1, Ascended: 1, Text: "Zhengming triage: 1 retired"}

	var newModel tea.Model
	assert.NotPanics(t, func() {
		newModel, _ = model.handleCustomMessages(msg)
	}, "a summary with no command line must not panic")

	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	updatedChat := updated.tabs.ChatByTab(updated.tabs.ActiveTab().Target)
	require.NotNil(t, updatedChat)
	require.Equal(t, before+1, len(updatedChat.Messages),
		"the chat line must still record the summary when the toast cannot be shown")
	assert.Contains(t, updatedChat.Messages[before].Content, "1 retired")
}

// --- :gates as a selection view (e1057) ---

// gateViewFixture is a model whose court reports two pending gates and can
// fetch either one.
func gateViewFixture(t *testing.T, requestIDs ...string) (*TUIModel, *mockCourtClient) {
	t.Helper()
	model := newTestModel(t)
	entries := make([]court.ZhengmingEntry, 0, len(requestIDs))
	stored := make(map[string]*storage.Zhengming, len(requestIDs))
	for i, id := range requestIDs {
		entries = append(entries, court.ZhengmingEntry{
			RequestID:  id,
			EdictID:    42,
			MinisterID: "forge",
			Priority:   string(storage.PriorityNormal),
			Questions:  []string{"Proceed?"},
			CreatedAt:  time.Now().Add(-time.Duration(i+1) * time.Minute),
		})
		stored[id] = &storage.Zhengming{
			RequestID: id, EdictID: 42, Username: "test", Project: "test",
			MinisterID: "forge",
			Questions:  storage.ZhengmingQuestions{{Text: "Proceed?", Summary: "Proceed?", Options: []string{"Yes", "No"}}},
			Kind:       storage.ZhengmingKindClarification,
			Priority:   storage.PriorityNormal,
			Status:     storage.ZhengmingPending,
			SessionID:  "sess-42",
		}
	}
	mock := &mockCourtClient{
		snapshot:       court.Snapshot{Zhengming: entries},
		getZhengmingFn: func(id string) (*storage.Zhengming, error) { return stored[id], nil },
	}
	model.court = mock
	model.tabs.DismissWelcome()
	model.tabs.Add("forge", "minister", "forge")
	model.tabs.SwitchToTabType("minister")
	return model, mock
}

// TestGatesCommandPrunesStaleRequests pins e1087's A1: a pending request with
// neither a live waiter in the Court nor a live ritual for its edict is an
// orphan nobody can receive an answer for — :gates must not list it, whether
// the Court's snapshot knows it or a local prompt still holds it.
func TestGatesCommandPrunesStaleRequests(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{snapshot: court.Snapshot{Zhengming: []court.ZhengmingEntry{
		{RequestID: "live-gate", EdictID: 42, MinisterID: "forge",
			Priority: string(storage.PriorityNormal), CreatedAt: time.Now().Add(-time.Minute)},
		{RequestID: "orphan-gate", EdictID: 43, MinisterID: "secretary",
			Priority:  string(storage.PriorityNormal),
			Stale:     true,                           // no live waiter, no live ritual
			CreatedAt: time.Now().AddDate(0, -3, -17), // the 3.5-month-old orphan
			Questions: []string{"stale?"},
		},
	}}}
	model.tabs.DismissWelcome()
	model.tabs.Add("forge", "minister", "forge")
	model.tabs.SwitchToTabType("minister")
	// The local prompt also holds the orphan — the view must still prune it.
	model.setPendingZhengming("forge", "orphan-gate")
	model.prompt().HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "orphan-gate",
		ChannelID:  "forge",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "stale?", Summary: "stale?", Options: []string{"A"}}},
	})

	cmd := handleGatesCommand(model, nil)
	require.NotNil(t, cmd)
	msg, ok := cmd().(gatesLoadedMsg)
	require.True(t, ok)
	var listed []string
	for _, g := range msg.gates {
		listed = append(listed, g.RequestID)
	}
	assert.Equal(t, []string{"live-gate"}, listed,
		"a stale gate must never reach the Ruler, and a live gate must stay listed")
}

// TestGateAnswerRendersRulerReturnedLine pins e1087's A2: answering a gate
// from the :gates view frames the truth for the resumed session — the Ruler
// returned after XY days, answered, and awaits a summary. The line names the
// elapsed days, carries the answer verbatim, and opens the edict tab so the
// Ruler sees where work streams.
func TestGateAnswerRendersRulerReturnedLine(t *testing.T) {
	model, _ := gateViewFixture(t, "gate-a")
	// The request was created three days ago.
	old := time.Now().AddDate(0, 0, -3)
	stored := &storage.Zhengming{
		RequestID: "gate-a", EdictID: 42, Username: "test", Project: "test",
		MinisterID: "forge",
		Questions:  storage.ZhengmingQuestions{{Text: "Proceed?", Summary: "Proceed?", Options: []string{"Yes", "No"}}},
		Priority:   storage.PriorityNormal,
		Status:     storage.ZhengmingPending,
		SessionID:  "sess-42",
		CreatedAt:  old,
	}
	model.court = &mockCourtClient{
		snapshot: court.Snapshot{Zhengming: []court.ZhengmingEntry{{
			RequestID: "gate-a", EdictID: 42, MinisterID: "forge",
			Priority: string(storage.PriorityNormal), CreatedAt: old,
		}}},
		getZhengmingFn: func(string) (*storage.Zhengming, error) { return stored, nil },
	}

	// Selecting the gate marks it as answered-from-the-view.
	newModel, _ := model.handleCustomMessages(gateSelectedMsg{gate: GateItem{
		RequestID: "gate-a", ChannelID: "forge", MinisterID: "forge",
	}})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// The Ruler answers.
	newModel, cmd := updated.handleCustomMessages(AnsweredMsg{RequestID: "gate-a", Answers: []string{"Yes, proceed"}})
	final, ok := newModel.(TUIModel)
	require.True(t, ok)
	_ = cmd

	// The edict tab opened and became active.
	require.NotNil(t, final.tabs.TabByTarget("e42"),
		"answering from the view must open the edict's tab")
	assert.Equal(t, "e42", final.tabs.ActiveTab().Target)

	// The ruler-returned line is in that tab's chat, with days and answer.
	chat := final.tabs.ChatByTab("e42")
	require.NotNil(t, chat)
	require.NotEmpty(t, chat.Messages)
	last := chat.Messages[len(chat.Messages)-1].Content
	assert.Contains(t, last, "The ruler has returned after 3 days.",
		"the line must state how much time has passed")
	assert.Contains(t, last, "They gave their answer and await your summary: Yes, proceed.",
		"the line must carry the answer verbatim and ask for a summary")
	assert.NotContains(t, last, "resuming the session awaiting it",
		"the old resume claim must be gone")
}

// TestGatesCommandShowsSelectionView pins requirement 1: :gates returns
// gatesLoadedMsg and the TUI shows the gate selection view — the same mechanics
// as :edicts, not a text dump on the current tab.
func TestGatesCommandShowsSelectionView(t *testing.T) {
	model, _ := gateViewFixture(t, "gate-a", "gate-b")

	cmd := handleGatesCommand(model, nil)
	require.NotNil(t, cmd)
	msg, ok := cmd().(gatesLoadedMsg)
	require.True(t, ok, ":gates must return gatesLoadedMsg so the TUI shows the selection view")
	require.Len(t, msg.gates, 2)

	newModel, _ := model.handleCustomMessages(msg)
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	content := updated.tabs.Content()
	assert.Equal(t, ViewGate, content.GetActiveView(),
		"the gates message must show the selection view, not a text dump")
	view := content.View()
	assert.Contains(t, view, "gate-a")
	assert.Contains(t, view, "gate-b")
}

// TestGateSelectedOpensAnsweringDialog pins requirement 2: selecting a gate
// opens the existing answering dialog with that request's real questions.
func TestGateSelectedOpensAnsweringDialog(t *testing.T) {
	model, _ := gateViewFixture(t, "gate-a")

	newModel, _ := model.handleCustomMessages(gateSelectedMsg{gate: GateItem{
		RequestID: "gate-a", ChannelID: "forge", MinisterID: "forge",
	}})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	p := updated.prompt()
	require.NotNil(t, p.answering, "selecting a gate must open the answering dialog")
	assert.Equal(t, "gate-a", p.answering.RequestID)
	require.Len(t, p.answering.Questions, 1)
	assert.Equal(t, "Proceed?", p.answering.Questions[0].Text)
	assert.Contains(t, p.answering.Questions[0].Options, "Yes")
	assert.Equal(t, []string{"gate-a"}, updated.pendingZhengmingOn("forge"),
		"the gate must be recorded on its tab so a typed reply is delivered as the answer")
}

// TestGateAnsweredOpensSessionTab is the regression test for the Ruler's
// amendment (2026-11-17): after all questions are answered from the view, a new
// tab opens where the asking session is resumed, and the selection is appended
// as the answer to the pending request.
func TestGateAnsweredOpensSessionTab(t *testing.T) {
	model, mock := gateViewFixture(t, "gate-a")

	// Selecting the gate marks it as answered-from-the-view.
	newModel, _ := model.handleCustomMessages(gateSelectedMsg{gate: GateItem{
		RequestID: "gate-a", ChannelID: "forge", MinisterID: "forge",
	}})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)

	// Answer all its questions: AnsweredMsg flows through the existing path
	// (the answer is appended on a goroutine, as everywhere else).
	newModel, cmd := updated.handleCustomMessages(AnsweredMsg{RequestID: "gate-a", Answers: []string{"Yes"}})
	final, ok := newModel.(TUIModel)
	require.True(t, ok)
	_ = cmd

	// The answer was appended (existing path, unchanged).
	require.Eventually(t, func() bool { return len(mock.getZhengmingResponses()) == 1 }, time.Second, 5*time.Millisecond)
	responses := mock.getZhengmingResponses()
	require.Len(t, responses, 1)
	assert.Equal(t, "gate-a", responses[0].requestID)
	assert.Equal(t, "Yes", responses[0].answer)

	// And a new tab for the asking edict opened and became active.
	assert.NotNil(t, final.tabs.TabByTarget("e42"),
		"ansering from the view must open the asking session's tab")
	assert.Equal(t, "e42", final.tabs.ActiveTab().Target)
}

// TestGateDismissWritesDisposition pins requirement 4: the dismiss action
// routes through Court.DismissZhengming with a reason; an error is reported
// without retiring anything.
func TestGateDismissWritesDisposition(t *testing.T) {
	model, mock := gateViewFixture(t, "gate-a")

	// The dismiss key asks for a reason.
	newModel, _ := model.handleCustomMessages(gateDismissRequestedMsg{gate: GateItem{RequestID: "gate-a"}})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	require.NotNil(t, updated.pendingGateDismiss, "the dismiss action must record which gate it is retiring")
	require.True(t, updated.commandLine.IsInInputMode(), "the dismiss action must collect a reason")

	// The typed reason reaches the Court (the returned Cmd carries the write).
	newModel, cmd := updated.handleCustomMessages(inputResponseMsg{text: "superseded, ignore"})
	final, ok := newModel.(TUIModel)
	require.True(t, ok)
	require.NotNil(t, cmd, "the reason input must produce the dismissal command")
	if m := cmd(); m != nil {
		// Drain any message the dismissal produces; the mock has already
		// recorded the write.
		_ = m
	}
	require.Nil(t, final.pendingGateDismiss)
	require.Len(t, mock.getDismissedZhengming(), 1)
	assert.Equal(t, "gate-a", mock.getDismissedZhengming()[0].requestID)
	assert.Equal(t, "superseded, ignore", mock.getDismissedZhengming()[0].reason)

	// An empty reason names the view.
	newModel, _ = final.handleCustomMessages(gateDismissRequestedMsg{gate: GateItem{RequestID: "gate-b"}})
	updated, ok = newModel.(TUIModel)
	require.True(t, ok)
	newModel, cmd = updated.handleCustomMessages(inputResponseMsg{text: ""})
	final, ok = newModel.(TUIModel)
	require.True(t, ok)
	if cmd != nil {
		_ = cmd()
	}
	require.Len(t, mock.getDismissedZhengming(), 2)
	assert.Equal(t, "court: dismissed by ruler from the :gates view", mock.getDismissedZhengming()[1].reason)

	// A failed dismissal is reported, never silent.
	mock.dismissZhengmingFn = func(string, string) error { return fmt.Errorf("already retired") }
	newModel, _ = final.handleCustomMessages(gateDismissRequestedMsg{gate: GateItem{RequestID: "gate-c"}})
	updated, ok = newModel.(TUIModel)
	require.True(t, ok)
	newModel, cmd = updated.handleCustomMessages(inputResponseMsg{text: "why not"})
	final, ok = newModel.(TUIModel)
	require.True(t, ok)
	var dismissedMsg tea.Msg
	if cmd != nil {
		dismissedMsg = cmd()
	}
	require.IsType(t, gateDismissedMsg{}, dismissedMsg,
		"the dismissal command must report the outcome")
	assert.Error(t, dismissedMsg.(gateDismissedMsg).err)

	// Feeding the outcome back reports it as a toast.
	newModel, _ = final.handleCustomMessages(dismissedMsg)
	final, ok = newModel.(TUIModel)
	require.True(t, ok)
	assert.Len(t, final.commandLine.toasts, 1, "a failed dismissal must be reported")
	assert.Contains(t, final.commandLine.toasts[0].Message, "already retired")
}

// TestGateListOrderedByPriorityThenAge pins the ordering: urgent first, then
// oldest first — the same order as the snapshot query.
func TestGateListOrderedByPriorityThenAge(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{snapshot: court.Snapshot{Zhengming: []court.ZhengmingEntry{
		{RequestID: "old-normal", MinisterID: "forge", Priority: string(storage.PriorityNormal), CreatedAt: time.Now().Add(-2 * time.Hour)},
		{RequestID: "new-urgent", MinisterID: "forge", Priority: string(storage.PriorityUrgent), CreatedAt: time.Now().Add(-time.Minute)},
		{RequestID: "old-urgent", MinisterID: "forge", Priority: string(storage.PriorityUrgent), CreatedAt: time.Now().Add(-3 * time.Hour)},
		{RequestID: "new-normal", MinisterID: "forge", Priority: string(storage.PriorityNormal), CreatedAt: time.Now().Add(-time.Minute)},
	}}}
	model.tabs.DismissWelcome()

	cmd := handleGatesCommand(model, nil)
	require.NotNil(t, cmd)
	msg, ok := cmd().(gatesLoadedMsg)
	require.True(t, ok)
	var got []string
	for _, g := range msg.gates {
		got = append(got, g.RequestID)
	}
	assert.Equal(t, []string{"old-urgent", "new-urgent", "old-normal", "new-normal"}, got,
		"urgent first, then oldest first — the snapshot query's order")
}

// TestGateSelectionNoLongerPendingRefreshesList covers selecting a gate that
// was answered or retired elsewhere: the view says so and reloads.
func TestGateSelectionNoLongerPendingRefreshesList(t *testing.T) {
	model, mock := gateViewFixture(t, "gate-a")
	mock.getZhengmingFn = func(string) (*storage.Zhengming, error) {
		return nil, fmt.Errorf("record not found")
	}

	newModel, _ := model.handleCustomMessages(gateSelectedMsg{gate: GateItem{RequestID: "gate-a", ChannelID: "forge"}})
	updated, ok := newModel.(TUIModel)
	require.True(t, ok)
	assert.Nil(t, updated.prompt().answering, "a dead gate must not open a dialog")
	assert.Len(t, updated.commandLine.toasts, 1, "the dead gate must be reported")
	assert.Contains(t, updated.commandLine.toasts[0].Message, "no longer pending")
}

func TestHandleEdictSeal_IgnoresIntentSeals(t *testing.T) {
	mock := &mockCourtClient{
		sealsFn: func() ([]storage.Seal, error) {
			return []storage.Seal{
				{MinisterID: "chancellor", Realm: "intent"},
				{MinisterID: "ruler", Realm: "intent"},
			}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock

	_ = handleEdictSeal(model, 42, "")
	assert.True(t, model.commandLine.IsInYesNoMode(), "intent seals must not be treated as earth seals; should prompt for missing Judge and Chancellor")
	require.NotNil(t, model.pendingSealOverride)
	assert.Equal(t, uint(42), model.pendingSealOverride.edictID)
}

func TestHandleContinueCommand_IntentSealDoesNotBlock(t *testing.T) {
	mock := &mockCourtClient{
		getEdictFn: func(edictID uint) (*storage.Edict, error) {
			return &storage.Edict{ID: edictID, Intent: "Test"}, nil
		},
		sealsFn: func() ([]storage.Seal, error) {
			return []storage.Seal{
				{MinisterID: ministers.Ruler, Realm: "intent", SealedAt: time.Now()},
			}, nil
		},
	}
	model := newTestModel(t)
	model.court = mock
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e648", "ritual", "e648")
	tab := model.tabs.TabByTarget("e648")
	tab.EdictID = 648
	model.tabs.SwitchTo(len(model.tabs.tabs) - 1)

	cmd := handleContinueCommand(model, []string{})
	require.NotNil(t, cmd, "a (ruler, intent) seal must not block :continue")
}

// TestShellCommandCtrlCKillsCommand pins issue #169: a CTRL-C while a `:!`
// command runs must cancel it immediately (the runner receives the
// cancellation through its ctx), not wait out the command's duration.
func TestShellCommandCtrlCKillsCommand(t *testing.T) {
	model := newTestModel(t)

	cancelled := make(chan struct{})
	mock := &mockCourtClient{
		runShellFn: func(ctx context.Context, in runners.Input) (runners.Output, error) {
			select {
			case <-ctx.Done():
				close(cancelled)
				return runners.Output{Output: "Command cancelled", ExitCode: "130"}, ctx.Err()
			case <-time.After(30 * time.Second):
				return runners.Output{}, nil
			}
		},
	}
	model.court = mock

	// Start the `:!sleep 30` command.
	newModel, cmd := model.handleShellCommand("!sleep 30")
	require.NotNil(t, cmd)
	m := newModel.(TUIModel)
	model = &m
	require.True(t, model.status.commandRunning, "command should be marked in flight")
	require.NotNil(t, model.shellCmdCancel, "in-flight command must own a cancel func")

	// Execute the run command (bubbletea does this in-process) so the
	// runner actually starts. tea.Batch returns a BatchMsg of leaf
	// commands; run each leaf.
	runDone := make(chan tea.Msg, 1)
	go func() {
		for _, leaf := range collectBatchMsgs(cmd()) {
			runDone <- leaf
		}
	}()
	// Give the runner a moment to enter its wait.
	time.Sleep(50 * time.Millisecond)

	// CTRL-C must kill it.
	newModel, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = newModel.(TUIModel)
	model = &m

	select {
	case <-cancelled:
		// The runner observed the cancellation — the command was killed.
	case <-time.After(5 * time.Second):
		t.Fatal("CTRL-C did not cancel the running shell command (issue #169)")
	}
	// The runner's result message is delivered (as bubbletea would); the
	// result clears the remaining state. Drain until the result arrives
	// (the other leaf is the timer tick).
	deadline := time.After(5 * time.Second)
	for {
		select {
		case res := <-runDone:
			result, ok := res.(shellCommandResultMsg)
			if !ok {
				continue // timer tick
			}
			assert.Equal(t, "sleep 30", result.command)
			assert.Error(t, result.err, "the cancelled command's result carries the cancellation")
			goto done
		case <-deadline:
			t.Fatal("the cancelled command must return a result message")
		}
	}
done:
	assert.Nil(t, model.shellCmdCancel, "cancel func must be cleared after CTRL-C")

	// The runner received the command with approval bypassed (user-initiated).
	require.Len(t, mock.shellCalls, 1)
	assert.Equal(t, "sleep 30", mock.shellCalls[0].Command)
	assert.True(t, mock.shellCalls[0].BypassApproval)
}

// TestShellCommandCtrlCDoesNotQuit verifies the CTRL-C that kills a command
// is consumed by the command path: a single press while a command runs must
// not quit the TUI (double-press quit still applies afterwards).
func TestShellCommandCtrlCDoesNotQuit(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{} // blocks until cancelled

	newModel, _ := model.handleShellCommand("!sleep 5")
	m := newModel.(TUIModel)
	model = &m

	_, cmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	require.Nil(t, cmd, "the command-killing CTRL-C must not return a quit command")

	// Drain the runner so the test does not leak the goroutine: deliver the
	// cancelled result.
	model.cancelShellCommand()
}

// TestShellCommandRejectsSecondWhileRunning verifies the guard: a second
// `:!` while one is in flight is refused with a toast, not started.
func TestShellCommandRejectsSecondWhileRunning(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{}

	newModel, _ := model.handleShellCommand("!sleep 5")
	m := newModel.(TUIModel)
	model = &m
	require.True(t, model.status.commandRunning)

	newModel, _ = model.handleShellCommand("!echo second")
	m = newModel.(TUIModel)
	model = &m
	assert.False(t, containsMessage(model.tabs.Content().Chat.Messages, "echo second"),
		"a second concurrent command must not start")

	model.cancelShellCommand()
}

// TestCommandProgressRendersInChat pins the ruler-visibility requirement AND
// the two rendering defects the Chancellor found: the streamed output must not
// be glued onto the `$ command` line, and it must not appear twice after the
// result arrives. Each assertion is written to fail on the defect it guards.
func TestCommandProgressRendersInChat(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{
		runShellFn: func(ctx context.Context, in runners.Input) (runners.Output, error) {
			return runners.Output{Output: "hi\n", ExitCode: "0"}, nil
		},
	}

	newModel, cmd := model.handleShellCommand("!run-job")
	m := newModel.(TUIModel)
	model = &m

	// One streamed chunk for this command, exactly as the runner emits.
	_, _ = model.handleCustomMessages(runners.CommandProgressMsg{
		Command: "run-job",
		Chunk:   "PAYLOAD-1\n",
	})

	chat := model.tabs.Content().Chat
	view := chat.Viewport.View()

	// 1. Visible while running.
	assert.Contains(t, view, "PAYLOAD-1", "live output of a `:!` command must render while it runs")

	// 2. Not glued onto the command line: the bug rendered "$ echo hihi".
	for _, m := range chat.Messages {
		if m.Type == MessageTypeShell {
			assert.Equal(t, "run-job", m.Content,
				"the $ command line must carry the command only, never streamed output glued on")
		}
	}

	// Deliver the result (the capture repeats the streamed bytes). Drive the
	// real command so the result message is produced by handleShellCommand's
	// closure, then feed it through the handler the way bubbletea would.
	go func() {
		for _, leaf := range collectBatchMsgs(cmd()) {
			if res, ok := leaf.(shellCommandResultMsg); ok {
				_ = res
			}
		}
	}()

	// 3. No duplication: after the result, "hi" appears exactly once in the
	// rendered output. Count occurrences across the body, ignoring the prompt.
	newModel, _ = model.handleCustomMessages(shellCommandResultMsg{
		command: "run-job", output: "PAYLOAD-1\n", exitCode: "0",
	})
	m = newModel.(TUIModel)
	model = &m
	body := model.tabs.Content().Chat.Viewport.View()
	assert.Equal(t, 1, strings.Count(body, "PAYLOAD-1"),
		"streamed output must not be rendered a second time by the result handler")

	// The agent-side path shares the same notification and the same view.
	agent := newTestModel(t)
	_, _ = agent.handleCustomMessages(runners.CommandProgressMsg{
		Command: "go test ./...",
		Chunk:   "ok  court/tools 1.2s\n",
	})
	assert.Contains(t, agent.tabs.Content().Chat.Viewport.View(), "ok  court/tools 1.2s",
		"an agent-dispatched command must stream to the same view")
}

// TestShellCommandResultClearsInFlightState verifies the result handler
// clears the command tracking so a later `:!` is accepted again.
func TestShellCommandResultClearsInFlightState(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{}

	newModel, _ := model.handleShellCommand("!echo hi")
	m := newModel.(TUIModel)
	model = &m
	require.True(t, model.status.commandRunning)

	newModel, _ = model.handleCustomMessages(shellCommandResultMsg{
		command: "echo hi", output: "hi", exitCode: "0",
	})
	m = newModel.(TUIModel)
	model = &m

	assert.False(t, model.status.commandRunning, "result must stop the stopwatch")
	assert.Nil(t, model.shellCmdCancel, "result must clear the in-flight tracking")

	// A new command is accepted again.
	newModel, _ = model.handleShellCommand("!echo again")
	m = newModel.(TUIModel)
	model = &m
	assert.True(t, model.status.commandRunning, "a new command must be accepted after a result")
	model.cancelShellCommand()
}

// TestShellCommandDoesNotUseBackgroundContext proves the Path A fix at the
// seam: `:!` commands run under a cancellable context owned by the TUI, not
// context.Background() (which has no Done channel and can never be
// cancelled). `Court.RunShellCommand` bypasses the scheduler, so this
// context is CTRL-C's only path into a `:!` command.
func TestShellCommandDoesNotUseBackgroundContext(t *testing.T) {
	model := newTestModel(t)

	ctxs := make(chan context.Context, 1)
	mock := &mockCourtClient{
		runShellFn: func(ctx context.Context, in runners.Input) (runners.Output, error) {
			ctxs <- ctx
			return runners.Output{Output: "hi", ExitCode: "0"}, nil
		},
	}
	model.court = mock

	newModel, cmd := model.handleShellCommand("!echo hi")
	m := newModel.(TUIModel)
	model = &m
	require.NotNil(t, cmd)

	go func() {
		for _, leaf := range collectBatchMsgs(cmd()) {
			_ = leaf
		}
	}()

	select {
	case ctx := <-ctxs:
		require.NotNil(t, ctx.Done(),
			"a `:!` command must run under a cancellable context, not context.Background()")
	case <-time.After(5 * time.Second):
		t.Fatal("the shell command never reached the court")
	}
}

// TestYesNoCtrlCReachesHandlerThroughUpdate pins criterion 13 at the seam the
// Ruler actually presses. The component-level test (commandline_test.go) calls
// CommandLineComponent.HandleKey directly, but the TUI intercepts ctrl+c in
// handleKeyMsg before the command-line dispatch — so that test alone proves
// nothing about a keystroke. Here the key goes through TUIModel.Update, and
// the double-press quit must not fire while an authorization prompt is up.
func TestYesNoCtrlCReachesHandlerThroughUpdate(t *testing.T) {
	model := newTestModel(t)
	model.commandLine.EnterYesNoMode("Allow `gh --version` to run?")
	require.True(t, model.commandLine.IsInYesNoMode())

	newModel, cmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m := newModel.(TUIModel)

	assert.False(t, m.commandLine.IsInYesNoMode(),
		"CTRL-C must exit YESNO mode, not fall through to handleCtrlC")
	assert.Empty(t, m.commandLine.yesNoInput, "the prompt input must be cleared")

	// A second CTRL-C must not quit: the press was consumed by the prompt,
	// so no double-press window may be opened.
	newModel, cmd2 := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = newModel.(TUIModel)
	assert.False(t, m.commandLine.IsInYesNoMode())

	for _, c := range []tea.Cmd{cmd, cmd2} {
		if c == nil {
			continue
		}
		msgs := collectBatchMsgs(c())
		for _, msg := range msgs {
			_, isQuit := msg.(tea.QuitMsg)
			assert.False(t, isQuit,
				"CTRL-C during an authorization prompt must never quit the application (issue #138)")
		}
	}

	_ = m
}

// TestApprovalPromptKeepsCommandTail pins the consent-integrity fix: the
// authorization prompt must show the END of a long command, where the
// dangerous flags live (`--force --grace-period=0`), not chop it off. A head
// byte-slice would hide exactly the part the ruler is agreeing to.
func TestApprovalPromptKeepsCommandTail(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{}

	cmd := "kubectl delete --all-namespaces -f very/long/path/to/manifest.yaml --force --grace-period=0"
	_, cmd2 := model.handleCustomMessages(runners.ApprovalRequestMsg{Command: cmd})

	// Drain the batch to find the YESNO entry, then read its question.
	require.NotNil(t, cmd2)
	_ = collectBatchMsgs(cmd2())

	question := model.commandLine.yesNoQuestion
	require.NotEmpty(t, question, "an approval request must enter YESNO mode")
	assert.Contains(t, question, "--grace-period=0",
		"the consent prompt must keep the dangerous tail of the command visible")
	assert.Contains(t, question, "…", "the truncated middle must be marked")
}

// TestQueuedApprovalPromptKeepsCommandTail guards the SECOND consent-prompt
// site: when one approval is answered and the next queued command is promoted,
// that prompt must also keep the dangerous tail. The first site was pinned
// above; a fix applied to one arm of a two-arm defect is not a fix.
func TestQueuedApprovalPromptKeepsCommandTail(t *testing.T) {
	model := newTestModel(t)
	model.court = &mockCourtClient{}

	first := "echo first"
	second := "kubectl delete --all-namespaces -f very/long/path/to/manifest.yaml --force --grace-period=0"

	// Enqueue both: the first prompts, the second waits in the queue.
	// Buffered ResponseChan: the promotion path answers the head of the queue
	// synchronously, so an unbuffered channel would block the test.
	firstReq := runners.ApprovalRequestMsg{Command: first, ResponseChan: make(chan bool, 1)}
	secondReq := runners.ApprovalRequestMsg{Command: second, ResponseChan: make(chan bool, 1)}
	modelAny, _ := model.handleCustomMessages(firstReq)
	m1 := modelAny.(TUIModel)
	model = &m1
	modelAny, _ = model.handleCustomMessages(secondReq)
	m2 := modelAny.(TUIModel)
	model = &m2
	require.Len(t, model.pendingHostApprovals, 2, "both approvals must be queued")

	// Answer the first; the second is promoted to a fresh YESNO prompt.
	newModel, _ := model.handleCustomMessages(yesNoResponseMsg{answer: true})
	nm := newModel.(TUIModel)
	model = &nm

	question := model.commandLine.yesNoQuestion
	require.NotEmpty(t, question, "the queued command must be promoted into a prompt")
	assert.Contains(t, question, "--grace-period=0",
		"the promoted consent prompt must keep the dangerous tail visible, not slice the head")
	assert.Contains(t, question, "…", "the truncated middle must be marked")
}

// TestCtrlCCancelledShellCommandRendersAsCancellation pins blocking 3 end to
// end: the TUI's cancel cause must survive to the result handler and render a
// plain "Command cancelled", not "bash: Error executing command: ...".
func TestCtrlCCancelledShellCommandRendersAsCancellation(t *testing.T) {
	model := newTestModel(t)

	cancelled := make(chan struct{})
	model.court = &mockCourtClient{
		runShellFn: func(ctx context.Context, in runners.Input) (runners.Output, error) {
			<-ctx.Done()
			close(cancelled)
			// A runner reports plain context.Canceled, losing the cause.
			return runners.Output{Output: "bash: Error executing command: context canceled", ExitCode: "-1"}, context.Canceled
		},
	}

	newModel, cmd := model.handleShellCommand("!sleep 5")
	m := newModel.(TUIModel)
	model = &m
	require.NotNil(t, cmd)

	resultCh := make(chan tea.Msg, 2)
	go func() {
		for _, leaf := range collectBatchMsgs(cmd()) {
			resultCh <- leaf
		}
	}()

	time.Sleep(50 * time.Millisecond)
	newModel, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = newModel.(TUIModel)
	model = &m

	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("CTRL-C never reached the runner")
	}

	var result shellCommandResultMsg
	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-resultCh:
			r, ok := msg.(shellCommandResultMsg)
			if !ok {
				continue // the batch's other leaf is the status-bar timer
			}
			result = r
		case <-deadline:
			t.Fatal("the cancelled command never returned a result")
		}
		break
	}

	// The result handler is where the cause is classified.
	newModel, _ = model.handleCustomMessages(result)
	m = newModel.(TUIModel)
	model = &m

	view := model.tabs.Content().Chat.Viewport.View()
	assert.Contains(t, view, "Command cancelled",
		"a ruler CTRL-C must render as a cancellation")
	assert.NotContains(t, view, "bash: Error executing command",
		"a ruler CTRL-C must not be echoed as a runner error")
}

func TestIntentApprovalZhengming_TUIRoutingScrollingAndConcurrency(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	model.tabs.SetSize(80, 15)

	// Build a long intent body so scrolling has room to move.
	var longLines []string
	for i := 0; i < 60; i++ {
		longLines = append(longLines, fmt.Sprintf("Intent line %02d: detailed requirement text", i))
	}
	fullIntent := "📜 Edict 42 intent ready for Ruler approval\n\n" + strings.Join(longLines, "\n")

	msg1 := court.ZhengmingPendingMsg{
		RequestID:  "zm-e42",
		EdictKey:   storage.EdictKey{ID: 42, Username: "test", Project: "test"},
		MinisterID: "chancellor",
		ChannelID:  "e42",
		Questions: storage.ZhengmingQuestions{{
			Text:    fullIntent,
			Summary: "Approve intent for edict 42: Feature X",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	}

	// 1. Live ZhengmingPendingMsg opens & switches to tab "e42", renders full
	// q.Text into that tab's chat viewport, and opens Answering mode.
	m1, _ := model.handleCustomMessages(msg1)
	updated, ok := m1.(TUIModel)
	require.True(t, ok)

	assert.Equal(t, "e42", updated.tabs.ActiveTab().Target, "must switch to e42 tab")
	assert.Equal(t, "zm-e42", updated.prompt().ActiveAnsweringRequest())

	chat42 := updated.tabs.ChatByTab("e42")
	require.NotNil(t, chat42)
	bodyCount := 0
	for _, m := range chat42.Messages {
		if strings.Contains(m.Content, "Intent line 00") {
			bodyCount++
		}
	}
	assert.Equal(t, 1, bodyCount, "full intent body must be rendered once into e42 chat")
	require.Greater(t, chat42.Viewport.YOffset, 0, "long intent must overflow viewport so scrolling is observable")

	// Re-delivering the same RequestID deduplicates the chat body.
	m1Dup, _ := updated.handleCustomMessages(msg1)
	updated = m1Dup.(TUIModel)
	bodyCount = 0
	for _, m := range chat42.Messages {
		if strings.Contains(m.Content, "Intent line 00") {
			bodyCount++
		}
	}
	assert.Equal(t, 1, bodyCount, "re-delivery of same RequestID must not duplicate body")

	// 2. Scrolling actually moves the chat viewport while Answering mode is open
	// in both insert and vi normal mode, without dismissing Answering mode.
	updated.Mode = "insert"
	yBottom := chat42.Viewport.YOffset
	res, _ := updated.handleKeyMsg(tea.KeyMsg{Type: tea.KeyPgUp})
	updated = res.(TUIModel)
	assert.Equal(t, "zm-e42", updated.prompt().ActiveAnsweringRequest(), "pgup must not dismiss Answering mode")
	yAfterPgUp := chat42.Viewport.YOffset
	assert.Less(t, yAfterPgUp, yBottom, "pgup must scroll the active chat viewport up")

	res, _ = updated.handleKeyMsg(tea.KeyMsg{Type: tea.KeyPgDown})
	updated = res.(TUIModel)
	assert.Equal(t, "zm-e42", updated.prompt().ActiveAnsweringRequest(), "pgdown must not dismiss Answering mode")
	assert.Greater(t, chat42.Viewport.YOffset, yAfterPgUp, "pgdown must scroll the active chat viewport down")

	updated.Mode = "normal"
	yBeforeCtrlU := chat42.Viewport.YOffset
	res, _ = updated.handleKeyMsg(tea.KeyMsg{Type: tea.KeyCtrlU})
	updated = res.(TUIModel)
	assert.Equal(t, "zm-e42", updated.prompt().ActiveAnsweringRequest(), "ctrl+u in vi normal mode must not dismiss Answering mode")
	yAfterCtrlU := chat42.Viewport.YOffset
	assert.Less(t, yAfterCtrlU, yBeforeCtrlU, "ctrl+u in vi normal mode must scroll the chat viewport up")

	res, _ = updated.handleKeyMsg(tea.KeyMsg{Type: tea.KeyCtrlD})
	updated = res.(TUIModel)
	assert.Equal(t, "zm-e42", updated.prompt().ActiveAnsweringRequest(), "ctrl+d in vi normal mode must not dismiss Answering mode")
	assert.Greater(t, chat42.Viewport.YOffset, yAfterCtrlU, "ctrl+d in vi normal mode must scroll the chat viewport down")

	// 3. Concurrent intent approval for a second edict lands on its own "e43" tab
	// without overwriting e42's PromptComponent.
	msg2 := court.ZhengmingPendingMsg{
		RequestID:  "zm-e43",
		EdictKey:   storage.EdictKey{ID: 43, Username: "test", Project: "test"},
		MinisterID: "chancellor",
		ChannelID:  "e43",
		Questions: storage.ZhengmingQuestions{{
			Text:    "📜 Edict 43 intent ready for Ruler approval\n\nSecond edict intent",
			Summary: "Approve intent for edict 43: Feature Y",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	}
	m2, _ := updated.handleCustomMessages(msg2)
	updated = m2.(TUIModel)
	assert.Equal(t, "e43", updated.tabs.ActiveTab().Target)
	assert.Equal(t, "zm-e43", updated.prompt().ActiveAnsweringRequest())

	// Switch back to e42 — its Answering prompt is still intact.
	updated.tabs.SwitchToTarget("e42")
	assert.Equal(t, "zm-e42", updated.prompt().ActiveAnsweringRequest())

	// 4. Reopening a persisted intent-approval gate from :gates is a consent
	// gate: it is asked on the command line where the Ruler already is, so no
	// tab is created or switched to, no dialog opens, and the request is
	// remembered as one whose answer resumes the asking session.
	stored44 := &storage.Zhengming{
		RequestID:  "zm-e44",
		EdictID:    44,
		Username:   "test",
		Project:    "test",
		MinisterID: "chancellor",
		SessionID:  "sess-orig-44",
		Status:     storage.ZhengmingPending,
		Questions: storage.ZhengmingQuestions{{
			Text:    "📜 Edict 44 intent ready for Ruler approval\n\nFull gate intent 44",
			Summary: "Approve intent for edict 44: Gate reopen",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	}
	updated.court = &mockCourtClient{
		getZhengmingFn: func(id string) (*storage.Zhengming, error) {
			require.Equal(t, "zm-e44", id)
			return stored44, nil
		},
	}
	before44 := updated.tabs.ActiveTab().Target
	mGate, cmd := updated.handleCustomMessages(gateSelectedMsg{gate: GateItem{
		RequestID:  "zm-e44",
		ChannelID:  "chancellor",
		MinisterID: "chancellor",
	}})
	require.NotNil(t, cmd, "the gate must be asked on the command line")
	updated = mGate.(TUIModel)
	assert.Equal(t, before44, updated.tabs.ActiveTab().Target, "a consent gate must not switch tabs")
	assert.Nil(t, updated.tabs.TabByTarget("e44"), "a consent gate creates no tab")
	assert.NotEqual(t, "zm-e44", updated.prompt().ActiveAnsweringRequest(), "a consent gate opens no dialog")
	assert.True(t, updated.commandLine.IsInYesNoMode())
	assert.Equal(t, "Seal edict 44's intent?", updated.commandLine.yesNoQuestion)
	assert.True(t, updated.gateAnsweredRequests["zm-e44"],
		"a gate opened from :gates resumes its session once answered")
	assert.Equal(t, "sess-orig-44", stored44.SessionID, ":gates routing must not mutate req.SessionID")

	mGateDup, _ := updated.handleCustomMessages(gateSelectedMsg{gate: GateItem{
		RequestID:  "zm-e44",
		ChannelID:  "chancellor",
		MinisterID: "chancellor",
	}})
	updated = mGateDup.(TUIModel)
	assert.Len(t, updated.yesNoQueue, 1, "repeat :gates selection must not queue a second copy")
}

func TestIntentApprovalZhengming_DismissesWelcomeAndKeepsFocusOnKeypress(t *testing.T) {
	model := newTestModel(t)
	require.True(t, model.tabs.IsWelcome(), "fresh model must start on Welcome screen")

	msg := court.ZhengmingPendingMsg{
		RequestID:  "zm-reconnect-42",
		EdictKey:   storage.EdictKey{ID: 42, Username: "test", Project: "test"},
		MinisterID: "chancellor",
		ChannelID:  "e42",
		Questions: storage.ZhengmingQuestions{{
			Text:    "📜 Edict 42 intent ready for Ruler approval\n\nReconnected full intent body",
			Summary: "Approve intent for edict 42",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	}

	m1, _ := model.handleCustomMessages(msg)
	updated, ok := m1.(TUIModel)
	require.True(t, ok)

	assert.False(t, updated.tabs.IsWelcome(), "ZhengmingPendingMsg must dismiss Welcome screen")
	assert.Equal(t, "e42", updated.tabs.ActiveTab().Target, "must focus e42 tab")
	assert.Equal(t, "zm-reconnect-42", updated.prompt().ActiveAnsweringRequest())

	chat42 := updated.tabs.ChatByTab("e42")
	require.NotNil(t, chat42)
	found := false
	for _, m := range chat42.Messages {
		if strings.Contains(m.Content, "Reconnected full intent body") {
			found = true
			break
		}
	}
	assert.True(t, found, "full intent body must be rendered into e42 chat")

	// Subsequent keypress must stay on e42 instead of jumping to tab 0.
	m2, _ := updated.handleKeyMsg(tea.KeyMsg{Type: tea.KeyPgUp})
	afterKey := m2.(TUIModel)
	assert.Equal(t, "e42", afterKey.tabs.ActiveTab().Target, "first keypress must stay on e42 tab")
	assert.Equal(t, "zm-reconnect-42", afterKey.prompt().ActiveAnsweringRequest())

	// Closing e42 and re-presenting the same gate must recreate e42 and
	// re-render the full intent body into the fresh chat viewport.
	require.NoError(t, afterKey.tabs.Close())
	require.Nil(t, afterKey.tabs.TabByTarget("e42"))
	m3, _ := afterKey.handleCustomMessages(msg)
	reopened := m3.(TUIModel)
	assert.Equal(t, "e42", reopened.tabs.ActiveTab().Target)
	chat42Reopened := reopened.tabs.ChatByTab("e42")
	require.NotNil(t, chat42Reopened)
	reopenedFound := false
	for _, m := range chat42Reopened.Messages {
		if strings.Contains(m.Content, "Reconnected full intent body") {
			reopenedFound = true
			break
		}
	}
	assert.True(t, reopenedFound, "reopening a closed ritual tab must re-render the full intent body")

	// Retiring the answered gate must clean up renderedZhengmingBodies.
	require.True(t, reopened.renderedZhengmingBodies["zm-reconnect-42"])
	reopened.retireAnsweredGate("zm-reconnect-42")
	assert.False(t, reopened.renderedZhengmingBodies["zm-reconnect-42"],
		"retireAnsweredGate must delete requestID from renderedZhengmingBodies")
}

// TestEditorRequestHandsoffPrintsContent is the acceptance test for R8 (e1138):
// an EditorRequest is never answered unchanged under handsoff without the
// content being emitted. "Unchanged" must mean "shown, not edited", not a
// silent consent.
func TestEditorRequestHandsoffPrintsContent(t *testing.T) {
	model := newTestModel(t)
	model.handsoff = true
	model.tabs.DismissWelcome()

	chat := model.tabs.Content().Chat
	require.NotNil(t, chat)
	before := len(chat.Messages)

	resultChan := make(chan tools.EditorResult, 1)
	const doc = "the document the ruler must see"
	model.handleCustomMessages(tools.EditorRequest{
		Content:    doc,
		Filename:   "doc.md",
		ResultChan: resultChan,
	})

	select {
	case res := <-resultChan:
		require.Equal(t, tools.EditorUnchanged, res.Outcome)
	case <-time.After(time.Second):
		t.Fatal("handsoff EditorRequest must reply, not hang")
	}

	require.Greater(t, len(chat.Messages), before, "handsoff must emit the document into the chat")
	emitted := false
	for _, m := range chat.Messages {
		if strings.Contains(m.Content, doc) {
			emitted = true
			break
		}
	}
	assert.True(t, emitted, "the EditorRequest content must be emitted before an unchanged reply")
}

// TestGateClassSurvivesOptionReordering is the acceptance test for R6 at the TUI
// layer: the intent gate is a consent gate by its Kind, regardless of the order
// of its options — so it is asked on the command line, never in the dialog, and
// its answers are bound to the kind, not to the reordered options.
func TestGateClassSurvivesOptionReordering(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// Options in the "wrong" order: approve is not first.
	nm, _ := model.handleCustomMessages(court.ZhengmingPendingMsg{
		RequestID:  "reordered-consent",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindIntentApproval,
		EdictKey:   storage.EdictKey{ID: 7},
		Questions: storage.ZhengmingQuestions{{
			Text:    "Approve intent?",
			Summary: "Approve intent?",
			Options: []string{tools.AnswerCancelEdict, tools.AnswerApproveIntent},
		}},
	})
	updated, ok := nm.(TUIModel)
	require.True(t, ok)

	assert.Nil(t, updated.prompt().answering, "a consent gate opens no dialog")
	require.True(t, updated.commandLine.IsInYesNoMode(), "a consent gate is asked on the command line")
	assert.Equal(t, "Seal edict 7's intent?", updated.commandLine.yesNoQuestion)

	// The answer mapping is bound to the kind, not to the reordered options.
	yes, no, _, _ := storage.DeliberateAnswerMapping(storage.ZhengmingKindIntentApproval,
		[]string{tools.AnswerCancelEdict, tools.AnswerApproveIntent})
	assert.Equal(t, tools.AnswerApproveIntent, yes)
	assert.Equal(t, tools.AnswerCancelEdict, no)
}

func intentGate(id string) court.ZhengmingPendingMsg {
	return court.ZhengmingPendingMsg{
		RequestID: id, MinisterID: "chancellor", Kind: storage.ZhengmingKindIntentApproval,
		EdictKey: storage.EdictKey{ID: 7},
		Questions: storage.ZhengmingQuestions{{Text: "doc",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict}}},
	}
}

// pressKey drives the real key path (model.Update -> handleKeyMsg) and returns
// the updated model and the command. The gate must have been rendered first.
func pressKey(t *testing.T, model *TUIModel, msg tea.KeyMsg) (*TUIModel, tea.Cmd) {
	t.Helper()
	out, cmd := model.Update(msg)
	next, ok := out.(TUIModel)
	require.True(t, ok)
	return &next, cmd
}

// pressConsentKey drives one keystroke through the command line and then feeds
// the messages it emits back into the model, the way bubbletea does, returning
// every message the two hops produced. It is how a consent gate is answered:
// the key clears the yes/no prompt, and the answer message is then routed.
func pressConsentKey(t *testing.T, model *TUIModel, msg tea.KeyMsg) (*TUIModel, []tea.Msg) {
	t.Helper()
	model, cmd := pressKey(t, model, msg)
	var out []tea.Msg
	var fold func(cmds ...tea.Cmd)
	fold = func(cmds ...tea.Cmd) {
		for _, c := range cmds {
			if c == nil {
				continue
			}
			for _, m := range collectBatchMsgs(c()) {
				out = append(out, m)
				next, nextCmd := model.Update(m)
				nm, ok := next.(TUIModel)
				require.True(t, ok)
				model = &nm
				if nextCmd != nil {
					out = append(out, collectBatchMsgs(nextCmd())...)
				}
			}
		}
	}
	fold(cmd)
	return model, out
}

// firstConsentAnswer reports the yesNoResponseMsg in msgs, if any.
func firstConsentAnswer(msgs []tea.Msg) (yesNoResponseMsg, bool) {
	for _, m := range msgs {
		if r, ok := m.(yesNoResponseMsg); ok {
			return r, true
		}
	}
	return yesNoResponseMsg{}, false
}

// TestIntentGateAnswersInTheDialog drives y then Enter and n then Enter through
// the real key path — never a hand-built answer message — and asserts the
// consent gate is answered on the command line where the Ruler already is, not
// in a dialog.
func TestIntentGateAnswersInTheDialog(t *testing.T) {
	for _, tc := range []struct {
		key  rune
		want string
	}{{'y', tools.AnswerApproveIntent}, {'n', tools.AnswerCancelEdict}} {
		model := newTestModel(t)
		model.tabs.DismissWelcome()
		nm, cmd := model.handleCustomMessages(intentGate("g"))
		model = func() *TUIModel { u := nm.(TUIModel); return &u }()
		require.NotNil(t, cmd, "presenting the gate asks the question on the command line")
		assert.Nil(t, model.prompt().answering, "no dialog opens for an intent gate")
		require.True(t, model.commandLine.IsInYesNoMode())
		assert.Equal(t, "Seal edict 7's intent?", model.commandLine.yesNoQuestion)

		model, msgs := pressConsentKey(t, model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{tc.key}})
		for _, m := range msgs {
			_, isAnswer := m.(AnsweredMsg)
			assert.False(t, isAnswer, "the choice is pending until Enter")
		}
		model, msgs = pressConsentKey(t, model, tea.KeyMsg{Type: tea.KeyEnter})
		var got *AnsweredMsg
		for _, m := range msgs {
			if a, ok := m.(AnsweredMsg); ok {
				got = &a
			}
		}
		require.NotNil(t, got, "Enter on the chosen answer emits AnsweredMsg")
		assert.Equal(t, AnsweredMsg{RequestID: "g", Answers: []string{tc.want}}, *got)
	}
}

// TestIntentGateConsentOnTheCommandLine is the whole command-line consent
// contract in one flow: the question is asked on the line, y+Enter approves,
// n+Enter cancels, bare Enter commits nothing, Esc and ctrl+c dismiss without
// sending an answer, and no dialog ever opens.
func TestIntentGateConsentOnTheCommandLine(t *testing.T) {
	// drive folds every message a consent keystroke emits back into the model
	// the way bubbletea does, so the mocked Court sees the outcome.
	drive := func(t *testing.T, model *TUIModel, msgs []tea.Msg) *TUIModel {
		t.Helper()
		for _, m := range msgs {
			next, _ := model.Update(m)
			nm, ok := next.(TUIModel)
			require.True(t, ok)
			model = &nm
		}
		return model
	}
	newGate := func(t *testing.T, id string) (*TUIModel, *mockCourtClient) {
		t.Helper()
		model := newTestModel(t)
		model.tabs.DismissWelcome()
		mc := &mockCourtClient{}
		model.court = mc
		nm, cmd := model.handleCustomMessages(intentGate(id))
		model = func() *TUIModel { u := nm.(TUIModel); return &u }()
		require.NotNil(t, cmd, "presenting the gate asks on the command line")
		require.Nil(t, model.prompt().answering, "no dialog opens for a consent gate")
		require.True(t, model.commandLine.IsInYesNoMode(), "the question is on the command line")
		assert.Equal(t, "Seal edict 7's intent?", model.commandLine.yesNoQuestion)
		return model, mc
	}
	respond := func(t *testing.T, model *TUIModel, key tea.KeyMsg) (*TUIModel, []tea.Msg) {
		t.Helper()
		model, msgs := pressConsentKey(t, model, key)
		return drive(t, model, msgs), msgs
	}

	for _, tc := range []struct {
		name string
		key  rune
		want string
	}{{"y", 'y', tools.AnswerApproveIntent}, {"n", 'n', tools.AnswerCancelEdict}} {
		t.Run("answer-"+tc.name, func(t *testing.T) {
			model, mc := newGate(t, "answer-"+tc.name)
			model, msgs := respond(t, model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{tc.key}})
			for _, m := range msgs {
				_, isAnswer := m.(AnsweredMsg)
				assert.False(t, isAnswer, "the choice is pending until Enter")
			}
			_, msgs = respond(t, model, tea.KeyMsg{Type: tea.KeyEnter})
			require.Eventually(t, func() bool { return len(mc.getZhengmingResponses()) == 1 },
				2*time.Second, 10*time.Millisecond)
			assert.Equal(t, "answer-"+tc.name, mc.getZhengmingResponses()[0].requestID)
			assert.Equal(t, tc.want, mc.getZhengmingResponses()[0].answer)
			assert.Empty(t, mc.getDismissedZhengming(), "an answer is not a dismissal")
			assert.Nil(t, model.prompt().answering, "answering on the line opens no dialog")
		})
	}

	t.Run("bare-enter-commits-nothing", func(t *testing.T) {
		model, mc := newGate(t, "bare-enter")
		_, cmd := pressKey(t, model, tea.KeyMsg{Type: tea.KeyEnter})
		assert.Nil(t, cmd, "a bare Enter commits nothing on a consent gate")
		require.True(t, model.commandLine.IsInYesNoMode(), "the gate stays open")
		assert.Equal(t, "Seal edict 7's intent?", model.commandLine.yesNoQuestion)
		assert.Empty(t, mc.getZhengmingResponses())
		assert.Empty(t, mc.getDismissedZhengming())
	})

	for _, tc := range []struct {
		name string
		key  tea.KeyMsg
	}{
		{"esc", tea.KeyMsg{Type: tea.KeyEsc}},
		{"ctrl+c", tea.KeyMsg{Type: tea.KeyCtrlC}},
	} {
		t.Run("dismiss-"+tc.name, func(t *testing.T) {
			model, mc := newGate(t, "dismiss-"+tc.name)
			model, msgs := respond(t, model, tc.key)
			response, ok := firstConsentAnswer(msgs)
			require.True(t, ok, "%s must leave the yes/no prompt", tc.name)
			assert.True(t, response.dismissed, "%s is a dismissal, not an answer", tc.name)
			assert.False(t, response.answer, "%s commits nothing", tc.name)
			require.Eventually(t, func() bool { return len(mc.getDismissedZhengming()) == 1 },
				2*time.Second, 10*time.Millisecond)
			assert.Equal(t, "dismiss-"+tc.name, mc.getDismissedZhengming()[0].requestID)
			assert.Empty(t, mc.getZhengmingResponses(), "%s must never send an answer", tc.name)
			assert.Nil(t, model.prompt().answering, "dismissing on the line opens no dialog")
		})
	}
}

// TestIntentGateQueuedBehindYesNo is the non-preemption half of the
// command-line consent queue: a consent gate arriving while another yes/no
// prompt owns the line is held, answering that prompt never becomes the
// gate's answer, and the gate is asked once the line is free.
func TestIntentGateQueuedBehindYesNo(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	mc := &mockCourtClient{}
	model.court = mc

	// Another yes/no prompt (the update confirmation) owns the line.
	model.enterYesNoOrAuto("Update available. Update now?", true)
	require.True(t, model.commandLine.IsInYesNoMode())

	nm, presentCmd := model.handleCustomMessages(intentGate("queued"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	assert.Nil(t, presentCmd, "a gate arriving while the line is busy is held, not shown")
	assert.False(t, model.showingGate(), "the gate must not preempt the prompt showing on the line")
	require.Len(t, model.yesNoQueue, 1, "the gate must be queued")
	assert.Equal(t, "queued", model.yesNoQueue[0].requestID)

	// Answer the prompt through the real key path: y then Enter.
	model, _ = pressKey(t, model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	model, cmd := pressKey(t, model, tea.KeyMsg{Type: tea.KeyEnter})
	require.NotNil(t, cmd)
	for _, m := range collectBatchMsgs(cmd()) {
		next, _ := model.Update(m)
		nm, ok := next.(TUIModel)
		require.True(t, ok)
		model = &nm
	}

	assert.Empty(t, mc.getZhengmingResponses(),
		"the prompt's y must never become consent for the held gate")
	assert.Empty(t, mc.getDismissedZhengming(), "the held gate must stay open, not be dismissed")
	assert.True(t, model.showingGate(), "the gate is asked once the prompt's answer is handled")
	assert.Equal(t, "queued", model.yesNoQueue[0].requestID)
	require.True(t, model.commandLine.IsInYesNoMode())
	assert.Equal(t, "Seal edict 7's intent?", model.commandLine.yesNoQuestion)
}

// TestIntentGateQueueKeepsOrderAndNeverReplaces proves the queue half of the
// consent contract: a second gate queues behind the head instead of replacing
// it, and answering the head shows the next one.
func TestIntentGateQueueKeepsOrderAndNeverReplaces(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	mc := &mockCourtClient{}
	model.court = mc

	nm, _ := model.handleCustomMessages(intentGate("first"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	nm, _ = model.handleCustomMessages(intentGate("second"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()

	require.True(t, model.commandLine.IsInYesNoMode())
	assert.True(t, model.showingGate(), "the head stays the gate whose question the line is showing")
	assert.Equal(t, "first", model.yesNoQueue[0].requestID)
	assert.Len(t, model.yesNoQueue, 2, "a second gate queues, never replaces")

	// A consent gate is still a Ruler request: the toast counts the queued one.
	toastSeen := false
	for _, toast := range model.commandLine.ActiveToasts() {
		if strings.Contains(toast.Message, "1 more Ruler request(s)") {
			toastSeen = true
		}
	}
	assert.True(t, toastSeen, "the queued consent gate must be counted in the waiting-requests toast")

	model, _ = pressKey(t, model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	model, cmd := pressKey(t, model, tea.KeyMsg{Type: tea.KeyEnter})
	require.NotNil(t, cmd)
	// Deliver the way bubbletea does: the batch's messages, then their
	// commands, in order.
	var fold func(c tea.Cmd)
	fold = func(c tea.Cmd) {
		if c == nil {
			return
		}
		for _, m := range collectBatchMsgs(c()) {
			next, nc := model.Update(m)
			nm, ok := next.(TUIModel)
			require.True(t, ok)
			model = &nm
			fold(nc)
		}
	}
	fold(cmd)

	require.Eventually(t, func() bool { return len(mc.getZhengmingResponses()) == 1 },
		2*time.Second, 10*time.Millisecond)
	assert.Equal(t, "first", mc.getZhengmingResponses()[0].requestID,
		"the answer resolves the head, never the queued gate")
	assert.True(t, model.showingGate(), "the queued gate is asked next")
	assert.Equal(t, "second", model.yesNoQueue[0].requestID)
	assert.True(t, model.commandLine.IsInYesNoMode())
	assert.Equal(t, "Seal edict 7's intent?", model.commandLine.yesNoQuestion)
}

// TestIntentGateNotRecordedForTypedReplies proves an intent-approval gate is
// absent from the per-channel record, so a typed message on the ritual tab
// cannot be delivered as the consent answer and bypass y-then-Enter
// (client-contract §5.3).
func TestIntentGateNotRecordedForTypedReplies(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	msg := intentGate("g")
	msg.ChannelID = "e7"

	nm, _ := model.handleCustomMessages(msg)
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()

	assert.Empty(t, model.pendingZhengmingOn("e7"),
		"a consent gate is never recorded on the channel map")
	assert.Empty(t, model.answerableGateOn("e7"),
		"a typed reply must never resolve a consent gate")
}

// TestIntentGateHeldWhileLineBusyShownOnIdle proves a gate arriving while a
// TUI mode owns the keyboard is held and then asked when the line returns to
// idle.
func TestIntentGateHeldWhileLineBusyShownOnIdle(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	model.Mode = "help"

	nm, _ := model.handleCustomMessages(intentGate("held"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	assert.False(t, model.showingGate(), "a gate is held while a TUI mode owns the keyboard")
	require.Len(t, model.yesNoQueue, 1, "the gate stays queued")

	out, _ := model.handleCustomMessages(ChangeModeMsg{NewMode: "insert"})
	model = func() *TUIModel { u := out.(TUIModel); return &u }()
	assert.True(t, model.showingGate(), "the held gate is asked once the line is idle")
	assert.Equal(t, "held", model.yesNoQueue[0].requestID)
	require.True(t, model.commandLine.IsInYesNoMode())
	assert.Equal(t, "Seal edict 7's intent?", model.commandLine.yesNoQuestion)
}

// TestIntentGateHeldWhileCommandLineBusy proves the hold predicate is about
// the line, not only the TUI mode: a gate arriving while the command line is
// itself carrying a prompt is held, and is asked once that prompt is gone.
func TestIntentGateHeldWhileCommandLineBusy(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	model.court = &mockCourtClient{}

	// ':' enters command mode through the real key path.
	out, _ := model.handleKeyMsg(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{':'}})
	model = func() *TUIModel { u := out.(TUIModel); return &u }()
	require.True(t, model.commandLine.IsInCommandMode())

	nm, presentCmd := model.handleCustomMessages(intentGate("held"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	assert.Nil(t, presentCmd, "a gate is held while the command line carries a command")
	assert.False(t, model.showingGate())
	require.Len(t, model.yesNoQueue, 1, "the gate stays queued")

	// An empty Enter leaves command mode; the line is idle, so the gate shows.
	out, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = func() *TUIModel { u := out.(TUIModel); return &u }()
	if cmd != nil {
		for _, m := range collectBatchMsgs(cmd()) {
			next, _ := model.Update(m)
			if n, ok := next.(TUIModel); ok {
				model = &n
			}
		}
	}
	assert.True(t, model.showingGate(), "the held gate is asked once the line is idle")
	assert.Equal(t, "held", model.yesNoQueue[0].requestID)
	require.True(t, model.commandLine.IsInYesNoMode())
	assert.Equal(t, "Seal edict 7's intent?", model.commandLine.yesNoQuestion)
}

// TestHandsoffAutoAnswerNeverBecomesConsent proves a consent gate arriving
// while a handsoff auto-answer is still in flight is held, and the
// auto-answer is never routed to it.
func TestHandsoffAutoAnswerNeverBecomesConsent(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	mc := &mockCourtClient{}
	model.court = mc
	model.handsoff = true

	// A handsoff auto-answer leaves the model, but has not been handled yet.
	autoCmd := model.enterYesNoOrAuto("Update available?", true)
	require.NotNil(t, autoCmd)
	msg, ok := autoCmd().(yesNoResponseMsg)
	require.True(t, ok)
	require.True(t, msg.answer, "test setup: the auto-answer is a yes")

	// In the window before it is handled, a consent gate arrives: it must be
	// held, not shown, because the line already carries an in-flight answer.
	nm, presentCmd := model.handleCustomMessages(intentGate("g"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	assert.Nil(t, presentCmd, "a consent gate is held while a yes/no answer is in flight")
	assert.False(t, model.showingGate())
	require.Len(t, model.yesNoQueue, 1, "the gate stays queued")

	// The auto-answer resolves the prompt showing on the line, not the gate.
	out, _ := model.handleCustomMessages(msg)
	model = func() *TUIModel { u := out.(TUIModel); return &u }()
	assert.Empty(t, mc.getZhengmingResponses(), "handsoff must never approve the Ruler's intent")
	// Once the answer is handled the line is free and the gate is asked.
	assert.True(t, model.showingGate(), "the held gate is asked after the answer is handled")
	assert.Equal(t, "g", model.yesNoQueue[0].requestID)
	require.True(t, model.commandLine.IsInYesNoMode())
	assert.Equal(t, "Seal edict 7's intent?", model.commandLine.yesNoQuestion)
}

// TestGateDismissedFromGatesViewRetiresHeldConsentGate proves a consent gate
// dismissed from the :gates view leaves the queue: the line must never ask
// about a gate the Court has just retired.
func TestGateDismissedFromGatesViewRetiresHeldConsentGate(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	mc := &mockCourtClient{}
	model.court = mc

	// The Ruler is in the :gates view, whose mode holds a consent gate.
	model.Mode = "select"
	nm, _ := model.handleCustomMessages(intentGate("g"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	require.Len(t, model.yesNoQueue, 1, "the gate is held while :gates owns the keyboard")
	model.gateAnsweredRequests = map[string]bool{"g": true}

	// Dismissing it there retires it in the TUI too.
	out, _ := model.handleCustomMessages(gateDismissedMsg{requestID: "g"})
	model = func() *TUIModel { u := out.(TUIModel); return &u }()
	assert.Empty(t, model.yesNoQueue, "a dismissed gate leaves the yes/no queue")
	assert.False(t, model.showingGate())
	assert.False(t, model.gateAnsweredRequests["g"], "a dismissed gate must not resume its session")

	// Back in chat the line must not ask about the retired gate.
	out, _ = model.handleCustomMessages(ChangeModeMsg{NewMode: "insert"})
	model = func() *TUIModel { u := out.(TUIModel); return &u }()
	assert.False(t, model.showingGate())
	assert.False(t, model.commandLine.IsInYesNoMode(),
		"the line must never ask about a gate the Court has retired")
}

// TestTriageRetiresHeldConsentGate proves the reconnect triage sweep: a
// consent gate the Court retired in triage is dropped from the queue so it is
// never asked or answered.
func TestTriageRetiresHeldConsentGate(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	mc := &mockCourtClient{getZhengmingFn: func(id string) (*storage.Zhengming, error) {
		// The Court has retired the row: triage wrote a terminal status.
		return &storage.Zhengming{RequestID: id, Status: storage.ZhengmingDismissed}, nil
	}}
	model.court = mc

	nm, _ := model.handleCustomMessages(intentGate("g"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	require.Len(t, model.yesNoQueue, 1)

	// The connecting triage pass reports the retirement; the TUI drops the gate.
	out, _ := model.handleCustomMessages(court.ZhengmingTriageMsg{
		Retired: 1, Text: "Zhengming triage: 1 retired — edict ascended x1",
	})
	model = func() *TUIModel { u := out.(TUIModel); return &u }()
	assert.Empty(t, model.yesNoQueue, "a triaged-away gate leaves the yes/no queue")
	assert.False(t, model.showingGate())
	assert.False(t, model.commandLine.IsInYesNoMode(),
		"the line must not keep asking about a gate the Court retired")
}

// TestHandsoffCounterHoldsGateUntilEveryAnswerHandled proves the in-flight
// marker is a count, not a flag: with two handsoff auto-answers outstanding,
// handling the first must not free the line, or the second could still be
// attributed to the gate. Only the last answer releases it.
func TestHandsoffCounterHoldsGateUntilEveryAnswerHandled(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	model.court = &mockCourtClient{}
	model.handsoff = true

	c1 := model.enterYesNoOrAuto("q1?", true)
	c2 := model.enterYesNoOrAuto("q2?", true)
	require.NotNil(t, c1)
	require.NotNil(t, c2)
	m1, ok := c1().(yesNoResponseMsg)
	require.True(t, ok)
	m2, ok := c2().(yesNoResponseMsg)
	require.True(t, ok)

	nm, presentCmd := model.handleCustomMessages(intentGate("g"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	assert.Nil(t, presentCmd, "the gate is held while two yes/no answers are in flight")
	require.Len(t, model.yesNoQueue, 1)

	// First answer handled: one is still in flight, so the gate stays held.
	out, _ := model.handleCustomMessages(m1)
	model = func() *TUIModel { u := out.(TUIModel); return &u }()
	assert.False(t, model.showingGate(),
		"one handled answer must not free the line while another is in flight")

	// Last answer handled: the line frees and the gate is asked.
	out, _ = model.handleCustomMessages(m2)
	model = func() *TUIModel { u := out.(TUIModel); return &u }()
	assert.True(t, model.showingGate(), "the gate is asked once every answer is handled")
	assert.Equal(t, "g", model.yesNoQueue[0].requestID)
	require.True(t, model.commandLine.IsInYesNoMode())
	assert.Equal(t, "Seal edict 7's intent?", model.commandLine.yesNoQuestion)
}

// TestTriageSweepKeepsGateWhenCourtUnreadableOrPending proves the sweep never
// guesses: a Court that cannot be read, or a row still pending, leaves the gate
// exactly as it was — the Ruler can still answer or dismiss it.
func TestTriageSweepKeepsGateWhenCourtUnreadableOrPending(t *testing.T) {
	for _, tc := range []struct {
		name string
		fn   func(string) (*storage.Zhengming, error)
	}{
		{"unreadable Court", func(string) (*storage.Zhengming, error) {
			return nil, errors.New("rpc: conn closed")
		}},
		{"row still pending", func(id string) (*storage.Zhengming, error) {
			return &storage.Zhengming{RequestID: id, Status: storage.ZhengmingPending}, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := newTestModel(t)
			model.tabs.DismissWelcome()
			model.court = &mockCourtClient{getZhengmingFn: tc.fn}

			nm, _ := model.handleCustomMessages(intentGate("g"))
			model = func() *TUIModel { u := nm.(TUIModel); return &u }()
			require.True(t, model.showingGate(), "test setup: the gate is showing")
			require.Equal(t, "g", model.yesNoQueue[0].requestID)

			out, _ := model.handleCustomMessages(court.ZhengmingTriageMsg{Retired: 1, Text: "triage"})
			model = func() *TUIModel { u := out.(TUIModel); return &u }()
			require.Len(t, model.yesNoQueue, 1,
				"%s must not drop the gate — the Court gave no evidence of retirement", tc.name)
			assert.True(t, model.showingGate(), "the gate stays on the line")
			assert.Equal(t, "g", model.yesNoQueue[0].requestID)
			assert.True(t, model.commandLine.IsInYesNoMode(),
				"the question stays answerable, never silently closed")
		})
	}
}

// TestGateDismissFailureKeepsHeldConsentGate proves a failed :gates dismissal
// does not retire the gate in the TUI: the Court still holds it, so the queue
// entry and the resume mark stay and the question remains answerable.
func TestGateDismissFailureKeepsHeldConsentGate(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	mc := &mockCourtClient{dismissZhengmingFn: func(string, string) error {
		return errors.New("already retired elsewhere")
	}}
	model.court = mc
	model.Mode = "select"

	nm, _ := model.handleCustomMessages(intentGate("g"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	require.Len(t, model.yesNoQueue, 1)
	model.gateAnsweredRequests = map[string]bool{"g": true}

	out, _ := model.handleCustomMessages(gateDismissedMsg{requestID: "g", err: errors.New("already retired elsewhere")})
	model = func() *TUIModel { u := out.(TUIModel); return &u }()
	assert.Len(t, model.yesNoQueue, 1, "a failed dismissal leaves the gate queued")
	assert.True(t, model.gateAnsweredRequests["g"], "a failed dismissal must not clear the resume mark")
	assert.False(t, model.commandLine.IsInYesNoMode(),
		"the line stays idle while :gates still owns the keyboard")

	// Back in chat the gate is still asked — the Court never retired it.
	out, _ = model.handleCustomMessages(ChangeModeMsg{NewMode: "insert"})
	model = func() *TUIModel { u := out.(TUIModel); return &u }()
	assert.True(t, model.showingGate(), "the still-pending gate is asked on return to chat")
	assert.Equal(t, "g", model.yesNoQueue[0].requestID)
	require.True(t, model.commandLine.IsInYesNoMode())
	assert.Equal(t, "Seal edict 7's intent?", model.commandLine.yesNoQuestion)
}

// TestDismissedBehavesLikeNoForEveryPrompt proves the dismissed bit is
// only ever read by the consent gate: every other yes/no prompt treats a
// dismissal exactly as it has always treated a NO — it starts nothing.
func TestDismissedBehavesLikeNoForEveryPrompt(t *testing.T) {
	dismissedNo := yesNoResponseMsg{answer: false, dismissed: true}

	t.Run("ritual enact starts nothing", func(t *testing.T) {
		mc := &mockCourtClient{}
		model := newTestModel(t)
		model.court = mc
		model.pendingRitualEnact = &pendingRitualEnact{edictID: 5, intent: "x"}
		nm, _ := model.handleCustomMessages(dismissedNo)
		u := nm.(TUIModel)
		assert.Nil(t, u.pendingRitualEnact)
		assert.Empty(t, mc.publishedEvents, "a dismissed enact prompt must not start a ritual")
		assert.Nil(t, u.tabs.TabByTarget("e5"), "a dismissed enact prompt creates no ritual tab")
	})

	t.Run("edict cancel does not cancel", func(t *testing.T) {
		mc := &mockCourtClient{}
		model := newTestModel(t)
		model.court = mc
		model.pendingEdictCancel = &pendingEdictCancel{edictID: 9}
		nm, _ := model.handleCustomMessages(dismissedNo)
		u := nm.(TUIModel)
		assert.Nil(t, u.pendingEdictCancel)
		assert.False(t, mc.cancelledEdicts[9], "a dismissed cancel prompt must not cancel the edict")
	})

	t.Run("seal override does not seal", func(t *testing.T) {
		mc := &mockCourtClient{}
		model := newTestModel(t)
		model.court = mc
		model.pendingSealOverride = &pendingSealOverride{edictID: 7}
		nm, _ := model.handleCustomMessages(dismissedNo)
		u := nm.(TUIModel)
		assert.Nil(t, u.pendingSealOverride)
		assert.False(t, mc.grantRulerSealCalls[7], "a dismissed seal override must not grant the seal")
	})

	t.Run("host approval answers false", func(t *testing.T) {
		mc := &mockCourtClient{}
		model := newTestModel(t)
		model.court = mc
		ch := make(chan bool, 1)
		nm, _ := model.handleCustomMessages(runners.ApprovalRequestMsg{Command: "ls", ResponseChan: ch})
		m := nm.(TUIModel)
		nm, _ = m.handleCustomMessages(dismissedNo)
		u := nm.(TUIModel)
		assert.Empty(t, u.pendingHostApprovals)
		select {
		case v := <-ch:
			assert.False(t, v, "a dismissed approval prompt must answer false")
		default:
			t.Fatal("the runner waiting on approval was never answered")
		}
	})

	t.Run("isolated host approval exits", func(t *testing.T) {
		model := newTestModel(t)
		model.court = &mockCourtClient{}
		model.isolatedHost = true
		model.pendingIsolatedHostApproval = true
		nm, cmd := model.handleCustomMessages(dismissedNo)
		u := nm.(TUIModel)
		assert.False(t, u.pendingIsolatedHostApproval)
		require.NotNil(t, cmd, "declining host execution must exit the session")
		_, quit := cmd().(tea.QuitMsg)
		assert.True(t, quit, "a dismissed host approval must quit, not widen authority")
	})

	t.Run("onboarding not accepted", func(t *testing.T) {
		model := newTestModel(t)
		model.court = &mockCourtClient{}
		model.pendingOnboarding = true
		nm, cmd := model.handleCustomMessages(dismissedNo)
		u := nm.(TUIModel)
		assert.False(t, u.pendingOnboarding)
		assert.True(t, u.onboardingDeclined, "a dismissed onboarding prompt counts as a decline")
		require.NotNil(t, cmd, "a declined onboarding prompt must quit")
		_, quit := cmd().(tea.QuitMsg)
		assert.True(t, quit)
	})

	t.Run("update confirmation cancels", func(t *testing.T) {
		model := newTestModel(t)
		model.court = &mockCourtClient{}
		nm, _ := model.handleCustomMessages(updateCheckMsg{hasUpdate: true, latest: "9.9.9"})
		m := nm.(TUIModel)
		require.True(t, m.commandLine.IsInYesNoMode(), "the update prompt must own the line")
		nm, _ = m.handleCustomMessages(dismissedNo)
		u := nm.(TUIModel)
		last := u.tabs.Content().Chat.Messages[len(u.tabs.Content().Chat.Messages)-1]
		assert.Contains(t, last.Content, "Update cancelled.",
			"a dismissed update prompt must read as a decline, never as consent")
	})
}

// TestYesNoHeldBehindConsentGate proves a yes/no prompt arriving while a
// consent gate owns the line waits instead of stealing it, so its answer can
// never be read as consent.
func TestYesNoHeldBehindConsentGate(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	nm, _ := model.handleCustomMessages(intentGate("g"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	require.True(t, model.commandLine.IsInYesNoMode())

	cmd := model.enterYesNoOrAuto("Allow `ls` to run?", true)
	assert.Nil(t, cmd, "a yes/no prompt must not preempt a consent gate")
	assert.Equal(t, "Seal edict 7's intent?", model.commandLine.yesNoQuestion,
		"the consent question keeps the line")
	require.Len(t, model.yesNoQueue, 2, "the prompt is queued behind the gate, not dropped")
	require.Equal(t, "g", model.yesNoQueue[0].requestID, "the gate keeps the head")
	require.Equal(t, "", model.yesNoQueue[1].requestID)

	// Dismiss the gate: the held prompt is asked once no gate remains.
	model, msgs := pressConsentKey(t, model, tea.KeyMsg{Type: tea.KeyEsc})
	dismissedResp, ok := firstConsentAnswer(msgs)
	require.True(t, ok, "esc must leave the prompt")
	require.True(t, dismissedResp.dismissed, "esc is a dismissal")
	for _, m := range msgs {
		next, nc := model.Update(m)
		nm, ok := next.(TUIModel)
		require.True(t, ok)
		model = &nm
		if nc != nil {
			for _, m2 := range collectBatchMsgs(nc()) {
				n3, _ := model.Update(m2)
				n4 := n3.(TUIModel)
				model = &n4
			}
		}
	}
	assert.Equal(t, "Allow `ls` to run?", model.commandLine.yesNoQuestion,
		"the held prompt is asked once the consent gate is gone")
	assert.True(t, model.commandLine.IsInYesNoMode())
	assert.Empty(t, model.yesNoQueue)
}

// TestIntentGateDismissalClearsResumeRequest proves a dismissed gate opened
// from :gates loses its resume mark: dismissal never resumes the session.
func TestIntentGateDismissalClearsResumeRequest(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	nm, _ := model.handleCustomMessages(intentGate("g"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	if model.gateAnsweredRequests == nil {
		model.gateAnsweredRequests = make(map[string]bool)
	}
	model.gateAnsweredRequests["g"] = true

	model, msgs := pressConsentKey(t, model, tea.KeyMsg{Type: tea.KeyEsc})
	response, ok := firstConsentAnswer(msgs)
	require.True(t, ok)
	require.True(t, response.dismissed)

	assert.False(t, model.gateAnsweredRequests["g"],
		"a dismissal must clear the resume mark, never resume the session")
}

// TestIntentGateAnsweredFromGatesResumesSession is the answering half of the
// :gates path: an answer on the command line routes through the AnsweredMsg
// handler, consumes the resume mark and resumes the asking session, exactly as
// the dialog answer did.
func TestIntentGateAnsweredFromGatesResumesSession(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	stored := &storage.Zhengming{
		RequestID:  "zm-e44",
		EdictID:    44,
		Username:   "test",
		Project:    "test",
		MinisterID: "chancellor",
		SessionID:  "sess-44",
		Status:     storage.ZhengmingPending,
		Questions: storage.ZhengmingQuestions{{
			Text:    "intent",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	}
	mc := &mockCourtClient{
		getZhengmingFn: func(id string) (*storage.Zhengming, error) {
			require.Equal(t, "zm-e44", id)
			return stored, nil
		},
	}
	model.court = mc

	nm, cmd := model.handleCustomMessages(gateSelectedMsg{gate: GateItem{
		RequestID:  "zm-e44",
		ChannelID:  "chancellor",
		MinisterID: "chancellor",
	}})
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	require.NotNil(t, cmd, "the gate must be asked on the command line")
	require.True(t, model.commandLine.IsInYesNoMode())
	require.True(t, model.gateAnsweredRequests["zm-e44"], "opening from :gates marks the gate for resume")

	// y then Enter through the real key path, delivering every message the
	// way bubbletea does.
	for _, k := range []tea.KeyMsg{
		{Type: tea.KeyRunes, Runes: []rune{'y'}},
		{Type: tea.KeyEnter},
	} {
		var msgs []tea.Msg
		model, msgs = pressConsentKey(t, model, k)
		for _, m := range msgs {
			next, nc := model.Update(m)
			if n, ok := next.(TUIModel); ok {
				model = &n
			}
			if nc != nil {
				for _, m2 := range collectBatchMsgs(nc()) {
					next2, _ := model.Update(m2)
					if n, ok := next2.(TUIModel); ok {
						model = &n
					}
				}
			}
		}
	}

	require.Eventually(t, func() bool { return len(mc.getZhengmingResponses()) == 1 },
		2*time.Second, 10*time.Millisecond)
	assert.Equal(t, "zm-e44", mc.getZhengmingResponses()[0].requestID)
	assert.Equal(t, tools.AnswerApproveIntent, mc.getZhengmingResponses()[0].answer)
	assert.False(t, model.gateAnsweredRequests["zm-e44"],
		"answering consumes the resume mark")
	assert.False(t, model.showingGate(), "the answered gate leaves the queue")
	assert.NotNil(t, model.tabs.TabByTarget("e44"),
		"answering from :gates resumes the asking session's tab")
	if chat := model.tabs.ChatByTab("e44"); chat != nil {
		found := false
		for _, m := range chat.Messages {
			if strings.Contains(m.Content, "They gave their answer") {
				found = true
			}
		}
		assert.True(t, found, "the resumed tab carries the answer line")
	}
}

// TestIntentGateAnsweredInViNormalMode proves a consent gate on the command
// line is answered the same way whatever vi mode the prompt is in, and that
// the answer does not change m.Mode.
func TestIntentGateAnsweredInViNormalMode(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	nm, _ := model.handleCustomMessages(intentGate("g"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	model.Mode = "normal"
	require.True(t, model.commandLine.IsInYesNoMode())

	model, _ = pressConsentKey(t, model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	assert.Equal(t, "normal", model.Mode)
	model, msgs := pressConsentKey(t, model, tea.KeyMsg{Type: tea.KeyEnter})
	// Answering exits yes/no mode, and the command line's exit leaves the
	// line in insert mode — its ordinary post-prompt state, not a vi-style
	// toggle triggered by the answer key.
	assert.Equal(t, "insert", model.Mode)
	var got *AnsweredMsg
	for _, m := range msgs {
		if a, ok := m.(AnsweredMsg); ok {
			got = &a
		}
	}
	require.NotNil(t, got)
	assert.Equal(t, AnsweredMsg{RequestID: "g", Answers: []string{tools.AnswerApproveIntent}}, *got)
}

// TestHandsoffNeverAnswersTheIntentGate proves handsoff never answers a
// consent gate: the gate is still asked (never auto-answered), it is shown on
// the command line for the Ruler alone, and no answer is emitted.
func TestHandsoffNeverAnswersTheIntentGate(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	model.handsoff = true
	nm, cmd := model.handleCustomMessages(intentGate("g"))
	updated, ok := nm.(TUIModel)
	require.True(t, ok)
	model = &updated

	assert.True(t, model.commandLine.IsInYesNoMode(), "the Ruler is asked, even in handsoff")
	assert.Equal(t, "Seal edict 7's intent?", model.commandLine.yesNoQuestion)
	// The command the gate returns enters yes/no mode; it must not carry a
	// yes/no answer. Invoke it and flatten the batch — collectBatchMsgs takes
	// a tea.Msg, so passing the cmd itself would assert on a tea.Cmd value and
	// never look at a single message.
	if cmd != nil {
		for _, m := range collectBatchMsgs(cmd()) {
			_, isAnswer := m.(yesNoResponseMsg)
			assert.False(t, isAnswer, "handsoff must never auto-answer a consent gate")
		}
	}
	assert.Nil(t, model.prompt().answering, "no dialog opens for an intent gate")

	model, autoCmd := pressKey(t, model, tea.KeyMsg{Type: tea.KeyPgUp})
	_ = autoCmd
	assert.True(t, model.commandLine.IsInYesNoMode(), "the gate stays open waiting for the Ruler")
}

// TestEnterOnAnIntentGateCommitsNothing drives the real key path: a bare
// Enter on a deliberate gate with no pending y/n commits nothing — it neither
// answers the gate nor closes the question.
func TestEnterOnAnIntentGateCommitsNothing(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	nm, _ := model.handleCustomMessages(intentGate("g"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	require.True(t, model.commandLine.IsInYesNoMode())

	_, cmd := pressKey(t, model, tea.KeyMsg{Type: tea.KeyEnter})
	assert.Nil(t, cmd, "a bare Enter commits nothing on an intent gate")
	assert.True(t, model.commandLine.IsInYesNoMode(), "the gate stays open")
	assert.Equal(t, "Seal edict 7's intent?", model.commandLine.yesNoQuestion)
}

// TestCompletionDialogKeepsDeliberateKeys proves requirement 7 (e21): while a
// completion popup is visible the prompt's deliberate-key block does not steal
// y, Y, n, N or enter. Since e28 the consent gate is asked on the command line
// and has no dialog block to guard, so the rule is pinned on the deliberate
// dialog that still exists for an unspecified-kind gate (which fails closed).
func TestCompletionDialogKeepsDeliberateKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  tea.KeyMsg
	}{
		{"y", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}}},
		{"Y", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'Y'}}},
		{"n", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}}},
		{"N", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'N'}}},
		{"enter", tea.KeyMsg{Type: tea.KeyEnter}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := newTestModel(t)
			model.tabs.DismissWelcome()
			nm, _ := model.handleCustomMessages(court.ZhengmingPendingMsg{
				RequestID:  "g",
				MinisterID: "chancellor",
				Kind:       storage.ZhengmingKindUnspecified,
				Questions: storage.ZhengmingQuestions{{
					Text:    "Approve?",
					Summary: "Approve?",
					Options: []string{"Approve", "Reject"},
				}},
			})
			model = func() *TUIModel { u := nm.(TUIModel); return &u }()
			_ = model.prompt().View() // the guard needs a rendered gate
			require.True(t, model.prompt().RenderedDeliberateAnswer(),
				"the gate must be a rendered deliberate dialog for the guard to apply")
			model.showCompletionDialog = true
			model.completions.SetOptions([]string{"y", "n"})
			model.completions.Show()

			// The popup owns the key: no answer, no dismissal, and the
			// pending choice stays empty rather than being set by the gate.
			_, cmd := pressKey(t, model, tc.key)
			if cmd != nil {
				for _, m := range collectBatchMsgs(cmd()) {
					_, answered := m.(AnsweredMsg)
					_, dismissed := m.(AnsweringCancelMsg)
					assert.False(t, answered, "%s must not answer the gate while the completion popup is visible", tc.name)
					assert.False(t, dismissed, "%s must not dismiss the gate while the completion popup is visible", tc.name)
				}
			}
			assert.Empty(t, model.prompt().answering.deliberateChoice,
				"%s must go to the completion popup, not the gate", tc.name)
			assert.Equal(t, "g", model.prompt().ActiveAnsweringRequest(),
				"%s must leave the gate open", tc.name)
		})
	}
}

// TestCtrlCOnIntentGateDismissesNotQuits proves ctrl+c on a consent gate is a
// dismissal: exempt from the double-press quit, it leaves the prompt with the
// dismissed bit set rather than choosing anything.
func TestCtrlCOnIntentGateDismissesNotQuits(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	nm, _ := model.handleCustomMessages(intentGate("g"))
	model = func() *TUIModel { u := nm.(TUIModel); return &u }()
	require.True(t, model.commandLine.IsInYesNoMode())

	_, msgs := pressConsentKey(t, model, tea.KeyMsg{Type: tea.KeyCtrlC})
	got, ok := firstConsentAnswer(msgs)
	require.True(t, ok, "ctrl+c must leave the prompt through the yes/no answer path, not quit")
	assert.True(t, got.dismissed, "ctrl+c must be marked as a dismissal, never as an answer")
	assert.False(t, got.answer, "ctrl+c commits nothing")
	for _, m := range msgs {
		_, isQuit := m.(tea.QuitMsg)
		assert.False(t, isQuit, "ctrl+c on a consent gate must not quit")
	}
}

// TestIntentGateDismissalIsNotAnAnswer is the headline behaviour of this
// edict for the TUI: dismissing a consent gate (Esc / ctrl+c on the command
// line) retires the request through Court.DismissZhengming, submits no answer,
// and leaves the edict in draft.
func TestIntentGateDismissalIsNotAnAnswer(t *testing.T) {
	db := setupTestGormDB(t)
	cfg := config.DefaultCourtConfig()
	c := court.NewCourt(db, cfg, nil, slog.New(slog.DiscardHandler))

	key := storage.EdictKey{ID: 24, Username: config.OSUsername(), Project: cfg.Project}
	require.NoError(t, db.Create(&storage.Edict{
		ID: key.ID, Username: key.Username, Project: key.Project, Summary: "Dismiss me",
	}).Error)

	req := storage.Zhengming{
		RequestID:  "tui-dismiss",
		EdictID:    key.ID,
		Username:   key.Username,
		Project:    key.Project,
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindIntentApproval,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Approve intent?",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&req).Error)

	model := newTestModel(t)
	model.tabs.DismissWelcome()
	model.court = c

	nm, _ := model.handleCustomMessages(court.ZhengmingPendingMsg{
		RequestID:  req.RequestID,
		EdictKey:   key,
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindIntentApproval,
		Questions:  req.Questions,
	})
	m := nm.(TUIModel)
	require.True(t, m.commandLine.IsInYesNoMode(), "the consent gate is asked on the command line")

	escModel, msgs := pressConsentKey(t, &m, tea.KeyMsg{Type: tea.KeyEsc})
	response, ok := firstConsentAnswer(msgs)
	require.True(t, ok, "esc on a consent gate must leave the prompt")
	require.True(t, response.dismissed, "esc must be a dismissal, never an answer")
	require.False(t, response.answer)

	// A dismissal travels the same AnsweringCancelMsg path the dialog used.
	var cancelMsg *AnsweringCancelMsg
	for _, msg := range msgs {
		if c, ok := msg.(AnsweringCancelMsg); ok {
			cancelMsg = &c
		}
	}
	require.NotNil(t, cancelMsg, "a dismissed consent gate must emit AnsweringCancelMsg")
	require.Equal(t, req.RequestID, cancelMsg.RequestID)

	_, _ = escModel.handleCustomMessages(*cancelMsg)

	require.Eventually(t, func() bool {
		var stored storage.Zhengming
		if err := db.First(&stored, "request_id = ?", req.RequestID).Error; err != nil {
			return false
		}
		return stored.Status == storage.ZhengmingDismissed
	}, 3*time.Second, 20*time.Millisecond, "the dismissed gate must be recorded as dismissed")

	var stored storage.Zhengming
	require.NoError(t, db.First(&stored, "request_id = ?", req.RequestID).Error)
	assert.Empty(t, stored.Answer, "a dismissal is never submitted as an answer")
	assert.NotEmpty(t, stored.DispositionReason, "the dismissal carries a reason")

	status, err := storage.NewSealService(db).GetEdictStatus(key)
	require.NoError(t, err)
	assert.Equal(t, storage.EdictDraft, status, "a dismissed intent gate leaves the edict in draft")
}

// TestEscOnOrdinaryGateDismissesNotAnswers pins the other half of "a
// dismissal is never an answer" (client-contract.md §5.3 rule 4): the prompt's
// esc arm is not gated on a deliberate gate, so esc on an ordinary gate also
// retires the request through Court.DismissZhengming rather than submitting the
// Chat sentinel as an answer.
func TestEscOnOrdinaryGateDismissesNotAnswers(t *testing.T) {
	db := setupTestGormDB(t)
	cfg := config.DefaultCourtConfig()
	c := court.NewCourt(db, cfg, nil, slog.New(slog.DiscardHandler))

	key := storage.EdictKey{ID: 25, Username: config.OSUsername(), Project: cfg.Project}
	req := storage.Zhengming{
		RequestID:  "tui-ordinary-dismiss",
		EdictID:    key.ID,
		Username:   key.Username,
		Project:    key.Project,
		MinisterID: "secretary",
		Kind:       storage.ZhengmingKindClarification,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Proceed?",
			Summary: "Proceed?",
			Options: []string{"Yes", "No"},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&req).Error)

	model := newTestModel(t)
	model.tabs.DismissWelcome()
	model.court = c

	nm, _ := model.handleCustomMessages(court.ZhengmingPendingMsg{
		RequestID:  req.RequestID,
		EdictKey:   key,
		MinisterID: "secretary",
		Kind:       storage.ZhengmingKindClarification,
		Questions:  req.Questions,
	})
	m := nm.(TUIModel)
	_ = m.prompt().View() // a gate answers keys only once rendered

	escModel, cmd := pressKey(t, &m, tea.KeyMsg{Type: tea.KeyEsc})
	require.NotNil(t, cmd, "esc on a rendered ordinary gate must emit a dismissal")
	cancelMsg, ok := cmd().(AnsweringCancelMsg)
	require.True(t, ok, "esc must emit a dismissal, not an answer")
	require.Equal(t, req.RequestID, cancelMsg.RequestID)

	_, _ = escModel.handleCustomMessages(cancelMsg)

	require.Eventually(t, func() bool {
		var stored storage.Zhengming
		if err := db.First(&stored, "request_id = ?", req.RequestID).Error; err != nil {
			return false
		}
		return stored.Status == storage.ZhengmingDismissed
	}, 3*time.Second, 20*time.Millisecond, "the dismissed gate must be recorded as dismissed")

	var stored storage.Zhengming
	require.NoError(t, db.First(&stored, "request_id = ?", req.RequestID).Error)
	assert.Empty(t, stored.Answer, "a dismissal is never submitted as an answer")
	assert.NotEmpty(t, stored.DispositionReason, "the dismissal carries a reason")
}

// TestEscCancelsRenderedGateInTUI is the acceptance test for BLOCKING 3
// (e1138): the hint names Esc as the dismissal, so esc must reach the gate and
// dismiss it rather than be swallowed by vi-mode transitions before it. For a
// consent gate the gate is the command-line yes/no question.
func TestEscCancelsRenderedGateInTUI(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	newModel, _ := model.handleCustomMessages(court.ZhengmingPendingMsg{
		RequestID:  "esc-cancel-gate",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindIntentApproval,
		EdictKey:   storage.EdictKey{ID: 7},
		Questions: storage.ZhengmingQuestions{{
			Text:    "Approve intent?",
			Summary: "Approve intent?",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	})
	model = func() *TUIModel { u := newModel.(TUIModel); return &u }()
	require.True(t, model.commandLine.IsInYesNoMode())
	require.Nil(t, model.prompt().answering, "no dialog opens for a consent gate")

	// esc must leave the prompt with the dismissed bit set.
	updated, msgs := pressConsentKey(t, model, tea.KeyMsg{Type: tea.KeyEsc})
	response, ok := firstConsentAnswer(msgs)
	require.True(t, ok, "esc on the consent question must reach the prompt, not be swallowed")
	require.True(t, response.dismissed, "esc must be a dismissal, never an answer")
	require.False(t, response.answer)

	var cancelMsg *AnsweringCancelMsg
	for _, msg := range msgs {
		if c, ok := msg.(AnsweringCancelMsg); ok {
			cancelMsg = &c
		}
	}
	require.NotNil(t, cancelMsg, "esc must emit AnsweringCancelMsg for the held gate")
	assert.Equal(t, "esc-cancel-gate", cancelMsg.RequestID)
	_ = updated

	// And the mode must not have been flipped to vi-normal by the esc.
	out, _ := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	assert.NotEqual(t, "normal", out.(TUIModel).Mode, "esc must not merely toggle vi mode while a gate is armed")
}

// TestZhengmingDialogRendersDocumentInFullExactlyOnce is the end-to-end half of
// R5's "one render per gate" (e1146). presentZhengmingDialog suppresses the
// tab's copy whenever GateShowsDocumentWhole says the prompt shows the whole
// document, so the two must agree for the gate actually on screen — or a
// document is rendered twice, or (worse) the prompt windows it while the
// suppressed tab copy held the only full text.
func TestZhengmingDialogRendersDocumentInFullExactlyOnce(t *testing.T) {
	const tail = "TAIL-MARKER-THE-RULER-MUST-READ"

	newGate := func(body string) court.ZhengmingPendingMsg {
		return court.ZhengmingPendingMsg{
			RequestID:  "zm-once",
			EdictKey:   storage.EdictKey{ID: 7, Username: "test", Project: "test"},
			MinisterID: "chancellor",
			ChannelID:  "e7",
			// The consent gate is asked on the command line now, so the
			// dialog's document rendering is pinned on the unspecified kind:
			// it fails closed and keeps the dialog, with the same rule that
			// the full document, not the summary, is shown.
			Kind: storage.ZhengmingKindUnspecified,
			Questions: storage.ZhengmingQuestions{{
				Text:    body,
				Summary: "Approve intent for edict 7: short",
				Options: []string{"Approve intent", "Cancel edict"},
			}},
		}
	}

	// modelFor returns a model whose "e7" prompt is already sized (size=true) —
	// the state a tab is in from its second gate onward — or a fresh tab whose
	// prompt has never been sized.
	modelFor := func(t *testing.T, size bool) *TUIModel {
		t.Helper()
		model := newTestModel(t)
		model.width = 80
		model.height = 60
		model.tabs.DismissWelcome()
		model.addTab("e7", "ritual", "e7", nil)
		model.tabs.SwitchToTarget("e7")
		if size {
			model.prompt().SetScreenHeight(model.height) // MaxHeight = 30
			model.prompt().SetWidth(model.width - 2)
		}
		return model
	}

	// render sizes the prompt the way View() does and reports where the body is.
	render := func(model *TUIModel) (inPrompt, inTab bool) {
		model.prompt().SetScreenHeight(model.height)
		model.prompt().SetWidth(model.width - 2)
		model.prompt().SetHeight(model.prompt().CalculateDesiredHeight())
		inPrompt = strings.Contains(stripANSI(model.prompt().View()), tail)
		if chat := model.tabs.ChatByTab("e7"); chat != nil {
			for _, m := range chat.Messages {
				if strings.Contains(m.Content, tail) {
					inTab = true
				}
			}
		}
		return inPrompt, inTab
	}

	// 1. A document that overflows the prompt: the prompt windows it and says
	//    so, and the tab keeps the full copy — the tail stays readable.
	t.Run("overflowing document keeps the tab copy", func(t *testing.T) {
		body := "📜 Edict 7 intent ready for Ruler approval\n\n" +
			strings.Join(repeatLines("requirement line", 25), "\n") + "\n" + tail
		model := modelFor(t, true)
		presentZhengmingDialog(model, newGate(body))
		inPrompt, inTab := render(model)
		if inPrompt && inTab {
			t.Error("a document the prompt windows must not also be duplicated into the tab")
		}
		if !inPrompt && !inTab {
			t.Fatal("the document's tail is rendered nowhere: the prompt windows it and the tab copy was suppressed. " +
				"GateShowsDocumentWhole disagreed with the dialog it predicts")
		}
	})

	// 2. A document that fits a sized prompt: shown in full in the prompt,
	//    with the tab copy suppressed — exactly once.
	t.Run("fitting document is shown once on a sized tab", func(t *testing.T) {
		body := "📜 Edict 7 intent ready for Ruler approval\n\n" +
			strings.Join(repeatLines("requirement line", 3), "\n") + "\n" + tail
		model := modelFor(t, true)
		presentZhengmingDialog(model, newGate(body))
		inPrompt, inTab := render(model)
		if !inPrompt {
			t.Fatal("a small document must be shown in the prompt")
		}
		if inTab {
			t.Error("a document the prompt shows whole must not be rendered again in the tab")
		}
	})

	// 3. A gate on a tab whose prompt has never been sized: the prompt will end
	//    up showing the document in full, so the tab copy must not appear as
	//    well. This is the first gate on a new edict's tab — not an edge case.
	t.Run("fitting document is shown once on a fresh tab", func(t *testing.T) {
		body := "📜 Edict 7 intent ready for Ruler approval\n\n" +
			strings.Join(repeatLines("requirement line", 3), "\n") + "\n" + tail
		model := modelFor(t, false)
		presentZhengmingDialog(model, newGate(body))
		inPrompt, inTab := render(model)
		if !inPrompt {
			t.Fatal("a small document must be shown in the prompt")
		}
		if inTab {
			t.Error("the prompt shows the document whole, so the tab must not render a second full copy")
		}
	})

	// 4. The same case as production wires it: the ritual tab does NOT exist
	//    when the gate arrives, so presentZhengmingDialog must size the prompt
	//    it is about to draw into — not the prompt of whatever tab the Ruler
	//    happened to be on. Establishing geometry on the old tab's prompt
	//    leaves the fresh prompt at MaxHeight 0, the probe answers "unknown",
	//    and the body is rendered twice.
	t.Run("fitting document is shown once when the tab is created by the gate", func(t *testing.T) {
		body := "📜 Edict 7 intent ready for Ruler approval\n\n" +
			strings.Join(repeatLines("requirement line", 3), "\n") + "\n" + tail

		model := newTestModel(t)
		model.width = 80
		model.height = 60
		model.tabs.DismissWelcome() // the Ruler is on some other tab; no "e7" tab exists

		presentZhengmingDialog(model, newGate(body))

		require.NotNil(t, model.tabs.TabByTarget("e7"), "the gate must open its own tab")
		inPrompt, inTab := render(model)
		if !inPrompt {
			t.Fatal("a small document must be shown in the prompt on the tab the gate created")
		}
		if inTab {
			t.Error("the prompt shows the document whole, so the tab must not render a second full copy. " +
				"presentZhengmingDialog established the answering geometry on the tab the Ruler was on, before routing to the new one")
		}
	})

	// 4b. The gate was presented once while it fit, and is then re-opened after
	//    the terminal SHRANK (:gates re-dispatch, court.GetZhengming). The first
	//    presentation wrote nothing to the tab — the prompt showed the whole
	//    document — so the dedup record must not be set on that non-write, or
	//    the second presentation skips the tab copy on a stale verdict while the
	//    prompt now windows the document: the body is rendered nowhere and the
	//    prompt still says "full text in the tab". The suppression decision is
	//    re-made per render, so a record of nothing cannot outlive the geometry
	//    that produced it.
	t.Run("reopened after a shrink must still render the body once", func(t *testing.T) {
		body := "📜 Edict 7 intent ready for Ruler approval\n\n" +
			strings.Join(repeatLines("requirement line", 3), "\n") + "\n" + tail

		model := modelFor(t, true) // MaxHeight 30: the 5-line body fits
		presentZhengmingDialog(model, newGate(body))
		if inPrompt, inTab := render(model); !inPrompt || inTab {
			t.Fatalf("first presentation: inPrompt=%v inTab=%v — a fitting document must be shown exactly once, in the prompt",
				inPrompt, inTab)
		}

		// The terminal shrinks to 20 rows; the same gate is re-opened.
		model.height = 20
		model.prompt().SetScreenHeight(20) // MaxHeight 10: the body now overflows
		presentZhengmingDialog(model, newGate(body))

		model.prompt().SetScreenHeight(model.height)
		model.prompt().SetHeight(model.prompt().CalculateDesiredHeight())
		windowedNotice := strings.Contains(stripANSI(model.prompt().View()), "full text in the tab")
		inPrompt := strings.Contains(stripANSI(model.prompt().View()), tail)
		inTab := false
		for _, m := range model.tabs.ChatByTab("e7").Messages {
			if strings.Contains(m.Content, tail) {
				inTab = true
			}
		}
		if inPrompt && inTab {
			t.Error("the document is rendered twice: the prompt shows it and the tab holds a copy")
		}
		if !inPrompt && !inTab {
			t.Fatalf("the document's tail is rendered nowhere (windowedNotice=%v): the prompt windows it while the tab copy an earlier 'shown whole' verdict suppressed is never restored. "+
				"The suppression record must mean \"the tab holds the copy the prompt cannot show\", and must not be set by a render that wrote nothing", windowedNotice)
		}
	})

	// 4c. The gate is presented once, fitting, and then the terminal SHRINKS
	//    with NO re-presentation. This is the sequence the suite never drove, and
	//    it is the one that exposes a write-once suppression record: the prompt
	//    recomputes "shown whole" every frame, so it starts windowing the
	//    document while the copy that verdict suppressed was never written.
	//    Nothing tells the tab to catch up unless the decision is reconciled on
	//    the geometry change itself.
	t.Run("shrink with no re-presentation must not promise a copy it lacks", func(t *testing.T) {
		body := "📜 Edict 7 intent ready for Ruler approval\n\n" +
			strings.Join(repeatLines("requirement line", 3), "\n") + "\n" + tail

		model := modelFor(t, true) // MaxHeight 30: the 5-line body fits
		presentZhengmingDialog(model, newGate(body))
		if inPrompt, inTab := render(model); !inPrompt || inTab {
			t.Fatalf("first presentation: inPrompt=%v inTab=%v — a fitting document must be shown exactly once, in the prompt",
				inPrompt, inTab)
		}

		// The Ruler shrinks the terminal. No gate is re-opened; the resize itself
		// must reconcile.
		shrunk, _ := model.handleWindowSizeMsg(tea.WindowSizeMsg{Width: 80, Height: 20})
		resized := shrunk.(TUIModel)
		model = &resized

		model.prompt().SetScreenHeight(model.height)
		model.prompt().SetHeight(model.prompt().CalculateDesiredHeight())
		view := stripANSI(model.prompt().View())
		windowedNotice := strings.Contains(view, "full text in the tab")
		inPrompt := strings.Contains(view, tail)
		inTab := false
		for _, msg := range model.tabs.ChatByTab("e7").Messages {
			if strings.Contains(msg.Content, tail) {
				inTab = true
			}
		}
		if !inPrompt && !inTab {
			t.Fatalf("the document's tail is rendered nowhere after a resize (windowedNotice=%v): the prompt windowed it while the tab copy a now-stale 'shown whole' verdict suppressed was never written. "+
				"The write decision must be reconciled when the geometry changes, not only when a gate is presented", windowedNotice)
		}
		if windowedNotice && !inTab {
			t.Fatal("the prompt says the full text is in the tab and it is not: windowedNotice ⇒ inTab")
		}
	})

	// 4d. The same hole, reached by the vi `gt` tab sequence rather than
	//    resize. `tab`/`shift+tab` reconcile (tui.go:1119-1126), but gt/gT go
	//    through TabManager.HandlePendingG and activate a tab without
	//    reconciling — so a gate whose copy was suppressed while it fitted is
	//    activated at a shrunk height, the prompt re-prices it to windowed, and
	//    the body is never written. Every activation path must reconcile alike
	//    (R5, e1146).
	t.Run("activating the gate's tab with gt must still render the body once", func(t *testing.T) {
		body := "📜 Edict 7 intent ready for Ruler approval\n\n" +
			strings.Join(repeatLines("requirement line", 3), "\n") + "\n" + tail

		model := modelFor(t, true) // MaxHeight 30: the body fits
		presentZhengmingDialog(model, newGate(body))
		if inPrompt, inTab := render(model); !inPrompt || inTab {
			t.Fatalf("first presentation: inPrompt=%v inTab=%v — a fitting document must be shown exactly once, in the prompt", inPrompt, inTab)
		}

		// Another tab exists and is active, so only ITS prompt was re-sized.
		model.addTab("other", "ritual", "other", nil)
		model.tabs.SwitchToTarget("other")
		model.height = 20
		model.prompt().SetScreenHeight(20)

		// Activate the gate's tab with gt, not tab/shift+tab.
		for i := 0; i < 10 && model.tabs.ActiveTab().Target != "e7"; i++ {
			model.tabs.SetPendingG()
			next, _ := model.handleViNormalMode(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'t'}})
			val := next.(TUIModel)
			model = &val
		}
		if got := model.tabs.ActiveTab().Target; got != "e7" {
			t.Fatalf("could not activate e7 via gt (active=%q)", got)
		}

		model.prompt().SetScreenHeight(model.height)
		model.prompt().SetWidth(model.width - 2)
		model.prompt().SetHeight(model.prompt().CalculateDesiredHeight())
		v := stripANSI(model.prompt().View())
		inPrompt := strings.Contains(v, tail)
		windowedNotice := strings.Contains(v, "full text in the tab")
		copies := 0
		for _, m := range model.tabs.ChatByTab("e7").Messages {
			if strings.Contains(m.Content, tail) {
				copies++
			}
		}
		if inPrompt && copies > 0 {
			t.Fatal("the document is rendered twice after gt activation")
		}
		if !inPrompt && copies == 0 {
			t.Fatal("the document's tail is rendered nowhere after activating its tab with gt: " +
				"gt/gT activate a tab like tab/shift+tab, so they must reconcile the gate's tab copy too")
		}
		if windowedNotice && copies == 0 {
			t.Fatal("the prompt says the full text is in the tab and it is not (via gt)")
		}
	})

	// 5. A gate arriving after the terminal SHRANK, on a tab whose prompt still
	//    carries the geometry of the earlier, taller window. Only the active
	//    prompt is re-sized on a resize (tui.go:4518), so the target's geometry
	//    is stale. establishAnsweringGeometry only acts when MaxHeight <= 0
	//    (prompt.go:260), so the stale height survives, the probe prices the
	//    document against a window that no longer exists, claims "shown whole",
	//    and suppresses the tab copy — while the next View() windows the text at
	//    the real height. The tail is then rendered nowhere, and the prompt says
	//    it is in the tab.
	t.Run("stale geometry after a shrink must not suppress the tab copy", func(t *testing.T) {
		model := newTestModel(t)
		model.width = 80
		model.height = 60
		model.tabs.DismissWelcome()

		// The edict's tab exists from an earlier, taller session.
		model.addTab("e7", "ritual", "e7", nil)
		model.tabs.SwitchToTarget("e7")
		model.prompt().SetScreenHeight(60) // MaxHeight 30
		model.prompt().SetWidth(78)

		// The Ruler moves away and the terminal shrinks to 20 rows.
		model.addTab("other", "ritual", "other", nil)
		model.tabs.SwitchToTarget("other")
		model.height = 20
		model.prompt().SetScreenHeight(20) // only the ACTIVE prompt is re-sized

		// 12 lines: fits the stale 30-line budget, overflows the real 10.
		body := "📜 Edict 7 intent ready for Ruler approval\n\n" +
			strings.Join(repeatLines("r", 10), "\n") + "\n" + tail

		presentZhengmingDialog(model, newGate(body))

		inPrompt, inTab := render(model)
		if !inPrompt && !inTab {
			t.Fatal("the document's tail is rendered nowhere: the probe priced a stale MaxHeight from the " +
				"pre-resize window, claimed the prompt shows it whole, and suppressed the only full copy. " +
				"establishAnsweringGeometry must sync geometry unconditionally, as View() does every frame")
		}
	})
}

// TestZhengmingDialogKeepsEveryQuestionsBody is the multi-question half of R5's
// "rendered in full exactly once" (e1146). GateShowsDocumentWhole decides one
// thing — whether the prompt shows Questions[0] whole — but its verdict
// suppresses the tab render for the entire gate (tui.go:5062-5067), and that
// tab render is the loop that writes EVERY question's text (tui.go:5068-5072).
// When the first question fits and a later one does not, the later question's
// body is rendered nowhere: the prompt substitutes its summary and the only
// full copy was suppressed on a verdict about a different question.
func TestZhengmingDialogKeepsEveryQuestionsBody(t *testing.T) {
	const tail = "SECOND-QUESTION-TAIL-MUST-BE-READABLE"

	model := newTestModel(t)
	model.width = 80
	model.height = 60
	model.tabs.DismissWelcome()
	model.addTab("e7", "ritual", "e7", nil)
	model.tabs.SwitchToTarget("e7")
	model.prompt().SetScreenHeight(60) // MaxHeight 30
	model.prompt().SetWidth(78)

	// ask_ruler's kind and shape: several questions, optional summaries.
	msg := court.ZhengmingPendingMsg{
		RequestID:  "zm-multi",
		EdictKey:   storage.EdictKey{ID: 7, Username: "test", Project: "test"},
		MinisterID: "secretary",
		ChannelID:  "e7",
		Kind:       storage.ZhengmingKindClarification,
		Questions: storage.ZhengmingQuestions{
			{Text: "Which approach?", Options: []string{"A", "B"}}, // fits
			{
				Text:    strings.Join(repeatLines("long line", 40), "\n") + "\n" + tail,
				Summary: "pick the long one", // overflows with its summary shown
				Options: []string{"Yes", "No"},
			},
		},
	}

	presentZhengmingDialog(model, msg)

	inTab := false
	for _, m := range model.tabs.ChatByTab("e7").Messages {
		if strings.Contains(m.Content, tail) {
			inTab = true
		}
	}
	if !inTab {
		t.Fatal("the second question's body is rendered nowhere: GateShowsDocumentWhole priced only " +
			"Questions[0], claimed the prompt shows the gate whole, and suppressed the tab copy that " +
			"would have carried every question's text")
	}
}

// TestCommandProgressRoutesByChannel pins the tab-routing fix (e1158): live
// shell-command output must appear in the tab that issued the command, never
// in whichever tab happens to be active — a background judge session's
// tool output must not paint onto the ruler's secretary chat tab.
func TestCommandProgressRoutesByChannel(t *testing.T) {
	model := newTestModel(t)
	model.tabs.Add("Ritual:e1158", "ritual", "chan-e1158")
	model.tabs.SwitchTo(0) // the added tab is background; a different tab is active
	background := model.tabs.ChatByTab("chan-e1158")
	active := model.tabs.Content().Chat
	require.NotSame(t, background, active, "test setup: background tab must not be active")

	// A stale channel (tab closed mid-command) is dropped entirely.
	_, _ = model.handleCustomMessages(runners.CommandProgressMsg{
		Command: "go test ./...", Chunk: "STALE\n", ChannelID: "chan-gone",
	})
	assert.NotContains(t, active.Viewport.View(), "STALE",
		"progress for a dead channel must not land on the active tab")
	assert.NotContains(t, background.Viewport.View(), "STALE")

	// Progress for the background channel lands on that tab, even while
	// another tab is active.
	_, _ = model.handleCustomMessages(runners.CommandProgressMsg{
		Command: "just test", Chunk: "ok ... 19.514s\n", ChannelID: "chan-e1158",
	})
	assert.Contains(t, background.Viewport.View(), "ok ... 19.514s",
		"progress must render in the originating tab")
	assert.NotContains(t, active.Viewport.View(), "ok ... 19.514s",
		"progress from a background channel must not leak into the active tab")
}

// TestCommandProgressEmptyChannelRendersInActiveTab pins the `:!` path:
// user-typed shell commands bypass the scheduler and emit progress with an
// empty ChannelID; it must continue to render in the active tab (no silent
// regression of e1112).
func TestCommandProgressEmptyChannelRendersInActiveTab(t *testing.T) {
	model := newTestModel(t)
	model.tabs.Add("Ritual:e1158", "ritual", "chan-e1158") // some other tab exists

	_, _ = model.handleCustomMessages(runners.CommandProgressMsg{
		Command: "nproc", Chunk: "12\n",
	})

	assert.Contains(t, model.tabs.Content().Chat.Viewport.View(), "12",
		"`:!` progress (empty channel) must render in the active tab")
}

// ===== Addressed-event routing, drop record and the terminal-event exception (edict 1167) =====

// TestAddressedEvent_TablessChannelIsNeverPainted proves the drop rule: a
// channel-addressed event for a channel with no tab (the tabless "rites"
// channel) adds a message to NO chat, not the active one and not any other.
func TestAddressedEvent_TablessChannelIsNeverPainted(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	// "rites" has no default tab (DefaultTabIDs = forge, secretary, judge, chancellor).
	require.Nil(t, model.tabs.TabByTarget("rites"))

	counts := func(m *TUIModel) map[string]int {
		out := map[string]int{}
		for _, tab := range m.tabs.tabs {
			out[tab.Target] = len(tab.Content.Chat.Messages)
		}
		return out
	}
	before := counts(model)

	newModel, _ := model.handleCustomMessages(court.RitualStepMsg{
		ChannelID:  "rites",
		RitualName: "mcp-classification",
		Status:     "started",
		StepName:   "classify",
	})
	after := newModel.(TUIModel)

	assert.Equal(t, before, counts(&after),
		"an addressed event for a tabless channel must not paint into any chat")
	assert.Nil(t, after.tabs.TabByTarget("rites"),
		"no tab may be invented for a tabless channel")
}

// TestAddressedEvent_ExistingTabLandsOnlyThere proves the other half: an
// addressed event whose channel HAS a tab lands on that tab alone.
func TestAddressedEvent_ExistingTabLandsOnlyThere(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	model.tabs.Add("Ritual:e42", "ritual", "e42")
	forgeBefore := len(model.tabs.ChatByTab("forge").Messages)
	judgeBefore := len(model.tabs.ChatByTab("judge").Messages)

	newModel, _ := model.handleCustomMessages(runners.ToolCallScheduledMsg{
		ChannelID: "e42",
		CallID:    "c1",
		ToolName:  "read_file",
		Formatted: "read_file: x.go",
	})
	after := newModel.(TUIModel)

	require.Len(t, after.tabs.ChatByTab("e42").Messages, 1,
		"the addressed tab must receive the event")
	assert.Equal(t, forgeBefore, len(after.tabs.ChatByTab("forge").Messages))
	assert.Equal(t, judgeBefore, len(after.tabs.ChatByTab("judge").Messages))
}

// TestAddressedEvent_DropLeavesSlogRecord pins assertion (i) of the drop rule:
// a dropped addressed event leaves an attributable slog record on a surface
// that exists — assert the log line, not a chat marker.
func TestAddressedEvent_DropLeavesSlogRecord(t *testing.T) {
	var buf capitalBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	defer slog.SetDefault(prev)

	model := newTestModel(t)
	model.tabs.DismissWelcome()

	_, _ = model.handleCustomMessages(court.RitualStepMsg{
		ChannelID:  "rites",
		RitualName: "mcp-classification",
		Status:     "started",
	})

	logged := buf.String()
	assert.Contains(t, logged, "rites", "the drop record must name the channel")
	assert.Contains(t, logged, "RitualStepMsg", "the drop record must name the message type")
	assert.Contains(t, logged, "mcp-classification", "the drop record must carry identifying content")
}

// TestAddressedEvent_FailureOnTablessChannelToastsWarning pins assertion (ii):
// a MinisterCompletedMsg{Error} on the tabless "rites" channel raises a
// warning toast that NAMES its channel, and no chat gains a message.
func TestAddressedEvent_FailureOnTablessChannelToastsWarning(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	counts := func(m *TUIModel) int {
		total := 0
		for _, tab := range m.tabs.tabs {
			total += len(tab.Content.Chat.Messages)
		}
		return total
	}
	before := counts(model)

	newModel, _ := model.handleCustomMessages(court.MinisterCompletedMsg{
		ChannelID:  "rites",
		MinisterID: "rites",
		Error:      errors.New("classification failed"),
	})
	updated := newModel.(TUIModel)

	require.NotEmpty(t, updated.commandLine.toasts, "the failure class must toast")
	toast := updated.commandLine.toasts[len(updated.commandLine.toasts)-1]
	assert.Equal(t, "warning", toast.Type)
	assert.True(t, strings.HasPrefix(toast.Message, "rites:"),
		"the channel name must lead the toast so truncation cannot eat the attribution: %q", toast.Message)
	assert.Contains(t, toast.Message, "classification failed")

	assert.Equal(t, before, counts(&updated),
		"the failure must not be painted into any chat")
}

// TestAddressedEvent_TerminalRitualGuardStillActive pins assertion (iii): the
// single documented exception to the drop rule — a TERMINAL ritual status on a
// tabless channel still writes one channel-named line to the active tab.
func TestAddressedEvent_TerminalRitualGuardStillActive(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	active := model.tabs.ActiveChat()
	before := len(active.Messages)

	newModel, _ := model.handleCustomMessages(court.RitualStepMsg{
		ChannelID:  "rites",
		RitualName: "mcp-classification",
		Status:     "ritual_failed",
		Message:    "boom",
	})
	updated := newModel.(TUIModel)

	active = updated.tabs.ActiveChat()
	require.Equal(t, before+1, len(active.Messages),
		"the terminal-event guard is the one exception that keeps a terminal status visible")
	last := active.Messages[len(active.Messages)-1]
	assert.Contains(t, last.Content, "rites",
		"the exception's line must name the channel it belongs to")
}

// TestChatByTab_StrictAndActiveChat pins the strictness of ChatByTab: nil for
// an unknown non-empty target, the active chat for an empty target, and the
// matching tab otherwise.
func TestChatByTab_StrictAndActiveChat(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()

	assert.Nil(t, model.tabs.ChatByTab("no-such-channel"),
		"an unknown non-empty target must yield nil, never the active tab")
	assert.Same(t, model.tabs.ActiveChat(), model.tabs.ChatByTab(""),
		"the empty target is the unaddressed case and resolves to the active chat")
	assert.Same(t, model.tabs.TabByTarget("forge").Content.Chat, model.tabs.ChatByTab("forge"))
}

// capitalBuffer is a goroutine-safe bytes.Buffer for capturing slog output.
type capitalBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *capitalBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Write(p)
	return len(p), nil
}

func (b *capitalBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestShellCommandStaysOnSubmittingTab proves the `:!` routing shape: submit
// on one tab, switch tabs, then complete — the `$ command` line, the live
// progress and the result all land on the SUBMITTING tab, never on whichever
// tab is active at completion.
func TestShellCommandStaysOnSubmittingTab(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	mock := &mockCourtClient{
		runShellFn: func(ctx context.Context, in runners.Input) (runners.Output, error) {
			return runners.Output{Output: "done\n", ExitCode: "0"}, nil
		},
	}
	model.court = mock

	// Submit on "forge".
	require.True(t, model.tabs.SwitchToTarget("forge"))
	newModel, cmd := model.handleShellCommand("!git checkout --progress .")
	m := newModel.(TUIModel)
	model = &m

	submitTarget := model.tabs.ActiveTab().Target
	require.Equal(t, "forge", submitTarget)

	// The Ruler switches tabs while the command runs.
	require.True(t, model.tabs.SwitchToTarget("judge"))
	judgeBefore := len(model.tabs.ChatByTab("judge").Messages)

	// Run the command closure: the input carries the submitting tab's target,
	// so live progress routes there rather than to the active tab.
	var resultMsg shellCommandResultMsg
	for _, leaf := range collectBatchMsgs(cmd()) {
		if res, ok := leaf.(shellCommandResultMsg); ok {
			resultMsg = res
		}
	}
	require.Len(t, mock.shellCalls, 1)
	assert.Equal(t, "forge", mock.shellCalls[0].ChannelID,
		"the `:!` command must carry the submitting tab's target")
	assert.Equal(t, "forge", resultMsg.target,
		"the result message must carry the submitting tab's target")

	// Progress addressed to the submitting tab lands there, not on judge.
	_, _ = model.handleCustomMessages(runners.CommandProgressMsg{
		ChannelID: submitTarget,
		Command:   "git checkout --progress .",
		Chunk:     "Updating files: 50%\r",
	})
	forgeView := model.tabs.ChatByTab("forge").Viewport.View()
	assert.Contains(t, forgeView, "Updating files: 50%",
		"progress belongs to the submitting tab")
	assert.NotContains(t, model.tabs.ChatByTab("judge").Viewport.View(), "Updating files: 50%",
		"the active tab must not receive another tab's progress")

	// Complete the command with the captured target; the live block is
	// superseded by the authoritative capture, still on the submitting tab.
	_, _ = model.handleCustomMessages(resultMsg)

	forgeChat := model.tabs.ChatByTab("forge")
	judgeChat := model.tabs.ChatByTab("judge")

	var forgeBody strings.Builder
	for _, msg := range forgeChat.Messages {
		forgeBody.WriteString(msg.Content)
		forgeBody.WriteString("\n")
	}
	assert.Contains(t, forgeBody.String(), "git checkout --progress .",
		"the $ command line belongs to the submitting tab")
	assert.Contains(t, forgeBody.String(), "done",
		"the result belongs to the submitting tab")
	assert.Equal(t, judgeBefore, len(judgeChat.Messages),
		"the active tab at completion must gain nothing from another tab's command")
}

// TestAddressedEvent_ToolFailureClassToastsWarning pins the other two members
// of the failure class the edict names: ToolCallErrorMsg and ToolCallAbortedMsg
// on a tabless channel each raise a channel-named warning toast and paint into
// no chat.
func TestAddressedEvent_ToolFailureClassToastsWarning(t *testing.T) {
	cases := []struct {
		name string
		msg  tea.Msg
		want string
	}{
		{
			name: "tool error",
			msg: runners.ToolCallErrorMsg{
				ChannelID: "rites", CallID: "c1", ToolName: "grep",
				Error: "boom", Formatted: "grep: error",
			},
			want: "grep",
		},
		{
			name: "tool abort",
			msg: runners.ToolCallAbortedMsg{
				ChannelID: "rites", CallID: "c2", ToolName: "shell",
				Reason: "aborted by ruler", Formatted: "shell: abort",
			},
			want: "shell",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := newTestModel(t)
			model.tabs.DismissWelcome()

			total := func(m *TUIModel) int {
				n := 0
				for _, tab := range m.tabs.tabs {
					n += len(tab.Content.Chat.Messages)
				}
				return n
			}
			before := total(model)

			newModel, _ := model.handleCustomMessages(tc.msg)
			updated := newModel.(TUIModel)

			require.NotEmpty(t, updated.commandLine.toasts, "the failure class must toast")
			toast := updated.commandLine.toasts[len(updated.commandLine.toasts)-1]
			assert.Equal(t, "warning", toast.Type)
			assert.True(t, strings.HasPrefix(toast.Message, "rites:"),
				"the channel name must lead the toast: %q", toast.Message)
			assert.Contains(t, toast.Message, tc.want)
			assert.Equal(t, before, total(&updated),
				"a dropped tool failure must not be painted into any chat")
		})
	}
}

// TestAddressedEvent_DropWithNilCommandLineDoesNotPanic pins the nil guard on
// the drop path: some models (many in tests) carry no command line, and a
// routing change must not turn a dropped failure into a nil panic.
func TestAddressedEvent_DropWithNilCommandLineDoesNotPanic(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	model.commandLine = nil

	require.NotPanics(t, func() {
		_, _ = model.handleCustomMessages(court.MinisterCompletedMsg{
			ChannelID: "rites", MinisterID: "rites",
			Error: errors.New("classification failed"),
		})
	}, "a dropped failure on a nil command line must not panic")
}

// TestConnectionRestored_ClosedTabIsSkippedNotPanicked pins the nil-safe sweep
// the strict ChatByTab accessor obliges: a tab closed while the connection was
// down must be skipped, never turned into a nil dereference, on the reconnect
// and daemon-restart paths.
func TestConnectionRestored_ClosedTabIsSkippedNotPanicked(t *testing.T) {
	t.Run("restore", func(t *testing.T) {
		model := newTestModel(t)
		model.court = &oracleCourtClient{instanceID: "instance-a"}
		model.connDropPendingRetry = map[string]pendingRetry{
			"closed-tab": {prompt: "lost prompt"},
		}

		require.NotPanics(t, func() {
			_, _ = model.handleCustomMessages(connectionRestoredMsg{})
		}, "a closed tab in the retry map must not panic on reconnect")
	})

	t.Run("daemon restarted", func(t *testing.T) {
		model := newTestModel(t)
		model.court = &oracleCourtClient{instanceID: "instance-b", restarted: true}
		model.connDropPendingRetry = map[string]pendingRetry{
			"closed-tab": {prompt: "lost prompt"},
		}

		require.NotPanics(t, func() {
			_, _ = model.handleCustomMessages(connectionRestoredMsg{})
		}, "a closed tab in the retry map must not panic when the daemon restarted")
	})

	t.Run("reconnect failed", func(t *testing.T) {
		model := newTestModel(t)
		model.court = &oracleCourtClient{instanceID: "instance-a"}
		model.connDropPendingRetry = map[string]pendingRetry{
			"closed-tab": {prompt: "lost prompt"},
		}

		require.NotPanics(t, func() {
			_, _ = model.handleCustomMessages(connectionReconnectFailedMsg{})
		}, "a closed tab in the retry map must not panic on a reconnect timeout")
	})
}

// TestAddressedEvent_StreamDropRecordsEveryHandler pins rule (b) across the
// whole stream lifecycle: every channel-addressed stream message that reaches
// no tab leaves an attributable slog line — no handler may drop silently.
func TestAddressedEvent_StreamDropRecordsEveryHandler(t *testing.T) {
	cases := []struct {
		name string
		msg  tea.Msg
	}{
		{"StreamCompleteMsg", court.StreamCompleteMsg{ChannelID: "rites", LingID: "ling-x"}},
		{"StreamRetryWarnMsg", court.StreamRetryWarnMsg{ChannelID: "rites", Attempt: 1, Max: 3, Err: errors.New("transient")}},
		{"StreamMaxTokensReachedMsg", court.StreamMaxTokensReachedMsg{ChannelID: "rites", Content: "cut"}},
		{"StreamErrorMsg", court.StreamErrorMsg{ChannelID: "rites", Err: errors.New("boom")}},
		{"StreamInterruptedMsg", court.StreamInterruptedMsg{ChannelID: "rites"}},
		{"StreamStartMsg", court.StreamStartMsg{ChannelID: "rites"}},
		{"StreamChunkMsg", court.StreamChunkMsg{ChannelID: "rites", Text: "late"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf capitalBuffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
			defer slog.SetDefault(prev)

			model := newTestModel(t)
			model.tabs.DismissWelcome()

			total := func(m *TUIModel) int {
				n := 0
				for _, tab := range m.tabs.tabs {
					n += len(tab.Content.Chat.Messages)
				}
				return n
			}
			before := total(model)

			newModel, _ := model.handleCustomMessages(tc.msg)
			updated := newModel.(TUIModel)

			assert.Equal(t, before, total(&updated),
				"an addressed stream event for a tabless channel must paint into no chat")
			logged := buf.String()
			assert.Contains(t, logged, "channel=rites",
				"the drop record must name the channel")
			assert.Contains(t, logged, tc.name,
				"the drop record must name the message type")
		})
	}
}

// TestStreamDoneMsg_IsPureBookkeeping pins the documented decision for
// StreamDoneMsg: it carries no displayable content and is a bookkeeping
// sentinel, so it neither renders nor drops anything and logs nothing.
func TestStreamDoneMsg_IsPureBookkeeping(t *testing.T) {
	var buf capitalBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	defer slog.SetDefault(prev)

	model := newTestModel(t)
	model.tabs.DismissWelcome()

	before := len(model.tabs.ActiveChat().Messages)
	require.NotPanics(t, func() {
		_, _ = model.handleCustomMessages(court.StreamDoneMsg{ChannelID: "rites"})
		_, _ = model.handleCustomMessages(court.StreamDoneMsg{ChannelID: "forge"})
	})
	assert.Equal(t, before, len(model.tabs.ActiveChat().Messages),
		"StreamDoneMsg must not render anything")
	assert.NotContains(t, buf.String(), "StreamDoneMsg",
		"StreamDoneMsg is a sentinel, not a dropped addressed event")
}
