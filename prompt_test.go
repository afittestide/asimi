package main

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/muesli/reflow/wordwrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/afittestide/asimi/court"
	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/storage"
)

// TestPromptHeightGrowsTo10LinesForMultilineInput tests that prompt grows to 10 lines
// when user input is more than one line (issue #31)
func TestPromptHeightGrowsTo10LinesForMultilineInput(t *testing.T) {
	prompt := NewPromptComponent(80, 5)
	prompt.SetScreenHeight(40) // Set screen height so MaxHeight = 20

	tests := []struct {
		name           string
		value          string
		mode           string
		expectedHeight int
	}{
		{
			name:           "empty prompt returns 2 lines",
			value:          "",
			mode:           ViModeInsert,
			expectedHeight: 2,
		},
		{
			name:           "single line content returns 2 lines",
			value:          "Hello World",
			mode:           ViModeInsert,
			expectedHeight: 2,
		},
		{
			name:           "two lines of content grows to 10 lines",
			value:          "Line 1\nLine 2",
			mode:           ViModeInsert,
			expectedHeight: 10,
		},
		{
			name:           "multiple lines of content grows to 10 lines",
			value:          "Line 1\nLine 2\nLine 3\nLine 4",
			mode:           ViModeInsert,
			expectedHeight: 10,
		},
		{
			name:           "scroll mode returns 2 lines regardless of content",
			value:          "Line 1\nLine 2\nLine 3",
			mode:           ViModeScroll,
			expectedHeight: 2,
		},
		{
			name:           "scroll mode with empty content returns 2 lines",
			value:          "",
			mode:           ViModeScroll,
			expectedHeight: 2,
		},
		{
			name:           "normal mode with multiline grows to 10 lines",
			value:          "Line 1\nLine 2",
			mode:           ViModeNormal,
			expectedHeight: 10,
		},
		{
			name:           "long text that wraps grows to 10 lines",
			value:          "This is a very long line of text that should wrap to multiple lines because it exceeds the width of the prompt component which is set to 80 characters",
			mode:           ViModeInsert,
			expectedHeight: 10,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prompt.SetValue(tt.value)
			prompt.ViCurrentMode = tt.mode

			height := prompt.CalculateDesiredHeight()
			if height != tt.expectedHeight {
				t.Errorf("CalculateDesiredHeight() = %d, want %d", height, tt.expectedHeight)
			}
		})
	}
}

// TestPromptHeightRespectsMaxHeight tests that the 10-line expansion respects MaxHeight
func TestPromptHeightRespectsMaxHeight(t *testing.T) {
	prompt := NewPromptComponent(80, 5)
	// Set a small screen height so MaxHeight = 4 (50% of 8)
	prompt.SetScreenHeight(8)

	// Multi-line content should be capped at MaxHeight
	prompt.SetValue("Line 1\nLine 2\nLine 3")
	prompt.ViCurrentMode = ViModeInsert

	height := prompt.CalculateDesiredHeight()
	if height != 4 {
		t.Errorf("CalculateDesiredHeight() = %d, want %d (MaxHeight)", height, 4)
	}
}

// TestPromptHeightConfigurableExpandedHeight tests that ExpandedHeight can be configured
func TestPromptHeightConfigurableExpandedHeight(t *testing.T) {
	prompt := NewPromptComponent(80, 5)
	prompt.SetScreenHeight(40) // MaxHeight = 20

	// Set custom expanded height
	prompt.SetExpandedHeight(15)

	// Multi-line content should grow to configured expanded height
	prompt.SetValue("Line 1\nLine 2")
	prompt.ViCurrentMode = ViModeInsert

	height := prompt.CalculateDesiredHeight()
	if height != 15 {
		t.Errorf("CalculateDesiredHeight() = %d, want %d (custom ExpandedHeight)", height, 15)
	}
}

// TestPromptHeightClearedReturnsToMinimum tests that clearing the prompt returns height to 2
func TestPromptHeightClearedReturnsToMinimum(t *testing.T) {
	prompt := NewPromptComponent(80, 5)
	prompt.SetScreenHeight(40)

	// Start with multiline content
	prompt.SetValue("Line 1\nLine 2\nLine 3")
	prompt.ViCurrentMode = ViModeInsert

	height := prompt.CalculateDesiredHeight()
	if height != 10 {
		t.Errorf("CalculateDesiredHeight() with multiline = %d, want 10", height)
	}

	// Clear the prompt
	prompt.SetValue("")

	height = prompt.CalculateDesiredHeight()
	if height != 2 {
		t.Errorf("CalculateDesiredHeight() after clear = %d, want 2", height)
	}
}

// TestArrowKeysInViNormalMode tests that arrow keys work in vi normal mode
func TestArrowKeysInViNormalMode(t *testing.T) {
	prompt := NewPromptComponent(80, 5)

	// Set some initial text
	prompt.SetValue("Hello World")

	// Enter normal mode
	prompt.EnterViNormalMode()

	// Test that we're in normal mode
	if !prompt.IsViNormalMode() {
		t.Fatal("Expected to be in vi normal mode")
	}

	// Move cursor to start
	prompt.TextArea.SetCursor(0)

	// Test right arrow key
	rightMsg := tea.KeyMsg{Type: tea.KeyRight}
	prompt, _ = prompt.Update(rightMsg)

	// The cursor should have moved (we can't directly check cursor position,
	// but we can verify the update didn't fail and we're still in normal mode)
	if !prompt.IsViNormalMode() {
		t.Error("Should still be in normal mode after right arrow")
	}

	// Test left arrow key
	leftMsg := tea.KeyMsg{Type: tea.KeyLeft}
	prompt, _ = prompt.Update(leftMsg)

	if !prompt.IsViNormalMode() {
		t.Error("Should still be in normal mode after left arrow")
	}

	// Test down arrow key
	downMsg := tea.KeyMsg{Type: tea.KeyDown}
	prompt, _ = prompt.Update(downMsg)

	if !prompt.IsViNormalMode() {
		t.Error("Should still be in normal mode after down arrow")
	}

	// Test up arrow key
	upMsg := tea.KeyMsg{Type: tea.KeyUp}
	prompt, _ = prompt.Update(upMsg)

	if !prompt.IsViNormalMode() {
		t.Error("Should still be in normal mode after up arrow")
	}
}

// TestViMovementKeys tests that vi movement keys (h, j, k, l) work in normal mode
func TestViMovementKeys(t *testing.T) {
	prompt := NewPromptComponent(80, 5)

	// Set some initial text with multiple lines
	prompt.SetValue("Line 1\nLine 2\nLine 3")

	// Enter normal mode
	prompt.EnterViNormalMode()

	// Test h (left)
	hMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'h'}}
	prompt, _ = prompt.Update(hMsg)
	if !prompt.IsViNormalMode() {
		t.Error("Should still be in normal mode after 'h'")
	}

	// Test l (right)
	lMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'l'}}
	prompt, _ = prompt.Update(lMsg)
	if !prompt.IsViNormalMode() {
		t.Error("Should still be in normal mode after 'l'")
	}

	// Test j (down)
	jMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}}
	prompt, _ = prompt.Update(jMsg)
	if !prompt.IsViNormalMode() {
		t.Error("Should still be in normal mode after 'j'")
	}

	// Test k (up)
	kMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}}
	prompt, _ = prompt.Update(kMsg)
	if !prompt.IsViNormalMode() {
		t.Error("Should still be in normal mode after 'k'")
	}
}

// TestTextInputBlockedInNormalMode tests that regular text input is blocked in normal mode
func TestTextInputBlockedInNormalMode(t *testing.T) {
	prompt := NewPromptComponent(80, 5)

	// Set some initial text
	initialText := "Hello"
	prompt.SetValue(initialText)

	// Enter normal mode
	prompt.EnterViNormalMode()

	// Try to type a regular character (should be blocked)
	aMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}}
	prompt, _ = prompt.Update(aMsg)

	// The text should not have changed (unless 'a' triggered insert mode)
	// Since 'a' is an action key that enters insert mode, let's test with a different character

	// Reset to normal mode
	prompt.SetValue(initialText)
	prompt.EnterViNormalMode()

	// Try a character that should be blocked (like 'z' which has no vi command)
	zMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'z'}}
	prompt, _ = prompt.Update(zMsg)

	// Should still be in normal mode
	if !prompt.IsViNormalMode() {
		t.Error("Should still be in normal mode after blocked character")
	}

	// Text should not have changed
	if prompt.Value() != initialText {
		t.Errorf("Text should not have changed. Expected %q, got %q", initialText, prompt.Value())
	}
}

// TestArrowKeysInInsertMode tests that arrow keys work in insert mode
func TestArrowKeysInInsertMode(t *testing.T) {
	prompt := NewPromptComponent(80, 5)

	// Set some initial text
	prompt.SetValue("Hello World")

	// Should start in insert mode
	if !prompt.IsViInsertMode() {
		t.Fatal("Expected to start in vi insert mode")
	}

	// Test right arrow key
	rightMsg := tea.KeyMsg{Type: tea.KeyRight}
	prompt, _ = prompt.Update(rightMsg)

	if !prompt.IsViInsertMode() {
		t.Error("Should still be in insert mode after right arrow")
	}

	// Test left arrow key
	leftMsg := tea.KeyMsg{Type: tea.KeyLeft}
	prompt, _ = prompt.Update(leftMsg)

	if !prompt.IsViInsertMode() {
		t.Error("Should still be in insert mode after left arrow")
	}
}

// TestHandleZhengmingPendingAppendsChat verifies that HandleZhengmingPending
// appends only "Chat" (and not "Edit") to each question's Options.
func TestHandleZhengmingPendingAppendsChat(t *testing.T) {
	prompt := NewPromptComponent(80, 10)

	msg := court.ZhengmingPendingMsg{
		RequestID:  "zhengming-1",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindClarification,
		Questions: storage.ZhengmingQuestions{
			{Text: "Which approach?", Summary: "Approach?", Options: []string{"Option A", "Option B"}},
			{Text: "Confirm?", Summary: "Confirm?", Options: []string{"Yes", "No"}},
		},
	}
	prompt.HandleZhengmingPending(msg)

	if prompt.answering == nil {
		t.Fatal("Expected answering state to be set")
	}
	if prompt.answering.RequestID != "zhengming-1" {
		t.Errorf("Expected RequestID 'zhengming-1', got %q", prompt.answering.RequestID)
	}
	if len(prompt.answering.Questions) != 2 {
		t.Fatalf("Expected 2 questions, got %d", len(prompt.answering.Questions))
	}

	for i, q := range prompt.answering.Questions {
		expected := len(msg.Questions[i].Options) + 1 // +Chat
		if len(q.Options) != expected {
			t.Errorf("Question %d: expected %d options, got %d", i, expected, len(q.Options))
		}
		if q.Options[len(q.Options)-1] != "Chat" {
			t.Errorf("Question %d: expected last option 'Chat', got %q", i, q.Options[len(q.Options)-1])
		}
		for _, opt := range q.Options {
			if opt == "Edit" {
				t.Errorf("Question %d: unexpected 'Edit' option in %v", i, q.Options)
			}
		}
	}
}

// TestAnsweringModeChatOption verifies that selecting "Chat" arms chat-capture
// instead of immediately answering with the AnswerChat sentinel.
func TestAnsweringModeChatOption(t *testing.T) {
	prompt := NewPromptComponent(80, 10)

	state := &AnsweringState{
		RequestID: "test-chat-1",
		Title:     "Zhengming: Sage asks",
		Questions: []AnsweringQuestion{
			{
				Text:     "Pick one",
				Summary:  "Pick",
				Options:  []string{"Accept", tools.AnswerReject, "Chat"},
				Selected: 0,
			},
		},
		Answers: make([]string, 1),
	}
	prompt.EnterAnsweringMode(state)
	// A gate is answerable only once it has been rendered (R1, e1138).
	prompt.View()

	// Navigate to "Chat" (index 2)
	downMsg := tea.KeyMsg{Type: tea.KeyDown}
	prompt, _ = prompt.Update(downMsg) // Selected = 1
	prompt, _ = prompt.Update(downMsg) // Selected = 2 (Chat)

	// Press Enter to select Chat
	enterMsg := tea.KeyMsg{Type: tea.KeyEnter}
	_, cmd := prompt.Update(enterMsg)

	if cmd == nil {
		t.Fatal("Expected cmd to emit AnsweringChatMsg")
	}
	msg := cmd()
	chatMsg, ok := msg.(AnsweringChatMsg)
	if !ok {
		t.Fatalf("Expected AnsweringChatMsg, got %T", msg)
	}
	if chatMsg.RequestID != "test-chat-1" {
		t.Errorf("Expected RequestID 'test-chat-1', got %q", chatMsg.RequestID)
	}
}

// TestCalculateDesiredHeightAnsweringMode verifies the height calculation in answering mode.
func TestCalculateDesiredHeightAnsweringMode(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.SetScreenHeight(40) // MaxHeight = 20

	state := &AnsweringState{
		RequestID: "test-height-1",
		Title:     "Zhengming",
		Questions: []AnsweringQuestion{
			{
				Text:    "Question?",
				Summary: "Q?",
				Options: []string{"A", "B", "C"},
			},
		},
		Answers: make([]string, 1),
	}
	prompt.EnterAnsweringMode(state)

	// Expected: 3 (title + blank + question) + 3 (options) = 6
	height := prompt.CalculateDesiredHeight()
	if height != 6 {
		t.Errorf("Expected height 6 (3 + 3 options), got %d", height)
	}
}

// getCursorPos returns the current (row, col) of the textarea cursor.
func getCursorPos(p PromptComponent) (int, int) {
	row := p.TextArea.Line()
	li := p.TextArea.LineInfo()
	col := li.StartColumn + li.ColumnOffset
	return row, col
}

// TestWordBackwardEmptyBuffer tests that wordBackward on an empty buffer
// does not infinite-loop (the original bubbles wordLeft() bug).
func TestWordBackwardEmptyBuffer(t *testing.T) {
	prompt := NewPromptComponent(80, 5)
	prompt.SetValue("")
	prompt.TextArea.SetCursor(0)

	// This should return immediately without hanging
	prompt.wordBackward()

	row, col := getCursorPos(prompt)
	if row != 0 || col != 0 {
		t.Errorf("Expected cursor at (0,0), got (%d,%d)", row, col)
	}
}

// TestWordBackwardLeadingWhitespace tests wordBackward with leading whitespace
// at (0,0) — another trigger for the original infinite-loop bug.
func TestWordBackwardLeadingWhitespace(t *testing.T) {
	prompt := NewPromptComponent(80, 5)
	prompt.SetValue("   hello")
	prompt.TextArea.SetCursor(0)

	prompt.wordBackward()

	row, col := getCursorPos(prompt)
	if row != 0 || col != 0 {
		t.Errorf("Expected cursor at (0,0), got (%d,%d)", row, col)
	}
}

// TestWordBackwardSimpleWord moves cursor from end of "hello world" to start of "hello".
func TestWordBackwardSimpleWord(t *testing.T) {
	prompt := NewPromptComponent(80, 5)
	prompt.SetValue("hello world")
	prompt.TextArea.SetCursor(len("hello world")) // cursor at end

	prompt.wordBackward()

	row, col := getCursorPos(prompt)
	if row != 0 || col != 6 { // "world" starts at index 6
		t.Errorf("Expected cursor at (0,6), got (%d,%d)", row, col)
	}

	// Move back once more to reach "hello"
	prompt.wordBackward()

	row, col = getCursorPos(prompt)
	if row != 0 || col != 0 {
		t.Errorf("Expected cursor at (0,0), got (%d,%d)", row, col)
	}
}

// TestWordBackwardMultiline tests wordBackward crossing line boundaries.
func TestWordBackwardMultiline(t *testing.T) {
	prompt := NewPromptComponent(80, 5)
	prompt.SetValue("foo bar\nbaz qux")
	prompt.TextArea.SetCursor(0)
	// Move cursor to "qux" on line 1 (col 8 = "baz qux", "qux" starts at index 4)
	prompt.TextArea.SetCursor(4) // on line 0, col 4
	// Move down to line 1
	prompt.TextArea.CursorDown()

	prompt.wordBackward()

	row, col := getCursorPos(prompt)
	// "baz" starts at index 0 on line 1
	if row != 1 || col != 0 {
		t.Errorf("Expected cursor at (1,0), got (%d,%d)", row, col)
	}

	// Move back again — should cross to end of line 0
	prompt.wordBackward()

	row, col = getCursorPos(prompt)
	// "bar" starts at index 4 on line 0
	if row != 0 || col != 4 {
		t.Errorf("Expected cursor at (0,4), got (%d,%d)", row, col)
	}
}

// TestWordBackwardInsertModeAltLeft tests the alt+left key binding in insert mode.
func TestWordBackwardInsertModeAltLeft(t *testing.T) {
	prompt := NewPromptComponent(80, 5)
	prompt.SetValue("hello world")
	prompt.TextArea.SetCursor(len("hello world"))

	// Press alt+left in insert mode
	prompt, _ = prompt.Update(tea.KeyMsg{
		Type: tea.KeyLeft,
		Alt:  true,
	})

	row, col := getCursorPos(prompt)
	if row != 0 || col != 6 {
		t.Errorf("Expected cursor at (0,6) after alt+left, got (%d,%d)", row, col)
	}
}

// TestWordBackwardNormalModeB tests the "b" key in vi normal mode.
func TestWordBackwardNormalModeB(t *testing.T) {
	prompt := NewPromptComponent(80, 5)
	prompt.SetValue("hello world")
	prompt.TextArea.SetCursor(len("hello world"))
	prompt.EnterViNormalMode()

	// Press "b" in normal mode
	bMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'b'}}
	prompt, _ = prompt.Update(bMsg)

	row, col := getCursorPos(prompt)
	if row != 0 || col != 6 {
		t.Errorf("Expected cursor at (0,6) after 'b', got (%d,%d)", row, col)
	}
}

// TestWordBackwardNormalModeBEmptyBuffer tests that "b" in normal mode
// with an empty buffer doesn't hang.
func TestWordBackwardNormalModeBEmptyBuffer(t *testing.T) {
	prompt := NewPromptComponent(80, 5)
	prompt.SetValue("")
	prompt.EnterViNormalMode()

	bMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'b'}}
	prompt, _ = prompt.Update(bMsg)

	if !prompt.IsViNormalMode() {
		t.Error("Should still be in normal mode")
	}
}

// TestWordBackwardNormalModeBLeadingWhitespace tests "b" in normal mode
// with leading whitespace at (0,0).
func TestWordBackwardNormalModeBLeadingWhitespace(t *testing.T) {
	prompt := NewPromptComponent(80, 5)
	prompt.SetValue("   hello")
	prompt.TextArea.SetCursor(0)
	prompt.EnterViNormalMode()

	bMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'b'}}
	prompt, _ = prompt.Update(bMsg)

	row, col := getCursorPos(prompt)
	if row != 0 || col != 0 {
		t.Errorf("Expected cursor at (0,0), got (%d,%d)", row, col)
	}
}

// TestWordBackwardDoesNotInterfereWithDB verifies that pressing "b" after "d"
// is treated as a compound command (db), not as a standalone word-backward.
func TestWordBackwardDoesNotInterfereWithDB(t *testing.T) {
	prompt := NewPromptComponent(80, 5)
	prompt.SetValue("hello world")
	prompt.TextArea.SetCursor(len("hello world"))
	prompt.EnterViNormalMode()

	// Press "d" to start a compound command
	dMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}}
	prompt, _ = prompt.Update(dMsg)

	if prompt.viPendingOp != "d" {
		t.Fatalf("Expected pending op 'd', got %q", prompt.viPendingOp)
	}

	// Press "b" — should be consumed as part of "db", not as word-backward
	bMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'b'}}
	prompt, _ = prompt.Update(bMsg)

	// The pending op should be cleared (compound command completed)
	if prompt.viPendingOp != "" {
		t.Errorf("Expected pending op cleared, got %q", prompt.viPendingOp)
	}

	// Should still be in normal mode
	if !prompt.IsViNormalMode() {
		t.Error("Should still be in normal mode after db")
	}
}

// TestCalculateDesiredHeightAnsweringModeLongOptions tests that the height
// calculation accounts for word-wrapped multi-line option text.
func TestCalculateDesiredHeightAnsweringModeLongOptions(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.SetScreenHeight(40) // MaxHeight = 20

	// Width = 80, contentWidth = 78, optionWidth = 74
	// A 140-char option should wrap to 2 lines at width 74
	longOption := strings.Repeat("word ", 28) // ~140 chars
	shortQuestion := "Pick one"

	state := &AnsweringState{
		RequestID: "test-long-opts",
		Title:     "Zhengming",
		Questions: []AnsweringQuestion{
			{
				Text:    shortQuestion,
				Summary: shortQuestion,
				Options: []string{longOption, "Short", longOption},
			},
		},
		Answers: make([]string, 1),
	}
	prompt.EnterAnsweringMode(state)

	// title(1) + blank(1) + question(1) + option[0](2) + option[1](1) + option[2](2) = 8
	height := prompt.CalculateDesiredHeight()
	if height != 8 {
		t.Errorf("Expected height 8 (accounting for wrapped options), got %d", height)
	}
}

// TestViewAnsweringHeightMatchesCalculateDesiredHeight verifies that the
// rendered viewAnswering() output height matches CalculateDesiredHeight()
// when options are long and wrap to multiple lines.
func TestViewAnsweringHeightMatchesCalculateDesiredHeight(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.SetScreenHeight(40)

	longOption := strings.Repeat("word ", 28) // ~140 chars

	state := &AnsweringState{
		RequestID: "test-view-height",
		Title:     "Zhengming: Sage asks",
		Questions: []AnsweringQuestion{
			{
				Text:    "Which approach do you prefer for handling the edge case?",
				Summary: "Which approach?",
				Options: []string{longOption, "Short option", longOption},
			},
		},
		Answers: make([]string, 1),
	}
	prompt.EnterAnsweringMode(state)

	desired := prompt.CalculateDesiredHeight()
	prompt.SetHeight(desired) // simulate what View() in TUIModel does

	// Render the view and count content lines (inside the border)
	view := prompt.View()
	// The view is rendered with a bordered style. Strip ANSI and count lines.
	plain := stripANSI(view)
	// lipgloss adds border lines (top and bottom), so content lines = total - 2
	totalLines := strings.Count(plain, "\n") + 1
	contentLines := totalLines - 2 // subtract top and bottom border

	if contentLines != desired {
		t.Errorf("viewAnswering content height %d != CalculateDesiredHeight %d", contentLines, desired)
	}
}

// TestCalculateDesiredHeightAnsweringModeLongQuestion tests that the height
// calculation accounts for word-wrapped multi-line question text. This is
// the case the original e643 fix was feared to miss — when the question
// itself (not just the options) spans more than one line.
func TestCalculateDesiredHeightAnsweringModeLongQuestion(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.SetScreenHeight(40) // MaxHeight = 20

	// Width = 80, contentWidth = 78
	// A 200-char question wraps to 3 lines at width 78
	longQuestion := strings.Repeat("word ", 40) // ~200 chars

	state := &AnsweringState{
		RequestID: "test-long-q",
		Title:     "Zhengming",
		Questions: []AnsweringQuestion{
			{
				Text:    longQuestion,
				Summary: longQuestion,
				Options: []string{"Yes", "No"},
			},
		},
		Answers: make([]string, 1),
	}
	prompt.EnterAnsweringMode(state)

	// Count the wrapped question lines
	wrapped := wordwrap.String(longQuestion, 78)
	questionLines := strings.Count(wrapped, "\n") + 1

	// title(1) + blank(1) + questionLines + option[0](1) + option[1](1)
	expected := 2 + questionLines + 2

	height := prompt.CalculateDesiredHeight()
	if height != expected {
		t.Errorf("Expected height %d (2 + %d question lines + 2 options), got %d",
			expected, questionLines, height)
	}
}

// TestViewAnsweringHeightMatchesCalculateDesiredHeightLongQuestion verifies
// that the rendered viewAnswering() output height matches
// CalculateDesiredHeight() when the question text wraps to multiple lines.
func TestViewAnsweringHeightMatchesCalculateDesiredHeightLongQuestion(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.SetScreenHeight(40)

	longQuestion := strings.Repeat("word ", 40) // ~200 chars, wraps to 3 lines

	state := &AnsweringState{
		RequestID: "test-view-long-q",
		Title:     "Zhengming: Sage asks",
		Questions: []AnsweringQuestion{
			{
				Text:    longQuestion,
				Summary: longQuestion,
				Options: []string{"Accept", "Reject", "Chat"},
			},
		},
		Answers: make([]string, 1),
	}
	prompt.EnterAnsweringMode(state)

	desired := prompt.CalculateDesiredHeight()
	prompt.SetHeight(desired)

	view := prompt.View()
	plain := stripANSI(view)
	totalLines := strings.Count(plain, "\n") + 1
	contentLines := totalLines - 2 // subtract borders

	if contentLines != desired {
		t.Errorf("viewAnswering content height %d != CalculateDesiredHeight %d (long question)",
			contentLines, desired)
	}
}

// TestCalculateDesiredHeightAnsweringModeExplicitNewlineQuestion tests that
// a question with explicit \n characters is properly counted as multi-line.
func TestCalculateDesiredHeightAnsweringModeExplicitNewlineQuestion(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.SetScreenHeight(40)

	multiLineQuestion := "First line of question\nSecond line of question\nThird line of question"

	state := &AnsweringState{
		RequestID: "test-newline-q",
		Title:     "Zhengming",
		Questions: []AnsweringQuestion{
			{
				Text:    multiLineQuestion,
				Summary: multiLineQuestion,
				Options: []string{"Yes", "No"},
			},
		},
		Answers: make([]string, 1),
	}
	prompt.EnterAnsweringMode(state)

	// 3 explicit lines + 2 (title+blank) + 2 (options) = 7
	height := prompt.CalculateDesiredHeight()
	if height != 7 {
		t.Errorf("Expected height 7 (2 + 3 question lines + 2 options), got %d", height)
	}

	// Verify rendered output matches
	prompt.SetHeight(height)
	view := prompt.View()
	plain := stripANSI(view)
	totalLines := strings.Count(plain, "\n") + 1
	contentLines := totalLines - 2

	if contentLines != height {
		t.Errorf("viewAnswering content height %d != CalculateDesiredHeight %d (explicit newlines)",
			contentLines, height)
	}
}

// TestHandleZhengmingPendingDoesNotClobber is defect B's regression guard: two
// consecutive suggestions must produce two Ruler-visible gates. The second
// request must not erase the first, and both must remain answerable.
func TestHandleZhengmingPendingDoesNotClobber(t *testing.T) {
	prompt := NewPromptComponent(80, 10)

	first := court.ZhengmingPendingMsg{
		RequestID:  "zhengming-1",
		MinisterID: "secretary",
		Questions: storage.ZhengmingQuestions{
			{Text: "First suggestion", Summary: "First?", Options: []string{"Approve edict", "Reject"}},
		},
	}
	second := court.ZhengmingPendingMsg{
		RequestID:  "zhengming-2",
		MinisterID: "secretary",
		Questions: storage.ZhengmingQuestions{
			{Text: "Second suggestion", Summary: "Second?", Options: []string{"Approve edict", "Reject"}},
		},
	}

	prompt.HandleZhengmingPending(first)
	prompt.HandleZhengmingPending(second)

	// The first gate stays active; the second is held, not dropped.
	if prompt.answering == nil || prompt.answering.RequestID != "zhengming-1" {
		t.Fatalf("first gate must stay active, got %+v", prompt.answering)
	}
	if got := prompt.PendingAnsweringCount(); got != 1 {
		t.Fatalf("expected 1 queued gate, got %d", got)
	}
	if got := prompt.OpenAnsweringRequests(); len(got) != 2 {
		t.Fatalf("expected both gates open, got %v", got)
	}

	// Answering the first must surface the second, still answerable.
	prompt.ResolveAnswering("zhengming-1")
	if prompt.answering == nil || prompt.answering.RequestID != "zhengming-2" {
		t.Fatalf("second gate must become active after the first is answered, got %+v", prompt.answering)
	}
	if prompt.ViCurrentMode != ViModeAnswering {
		t.Errorf("expected answering mode for the queued gate, got %q", prompt.ViCurrentMode)
	}

	// The question text of the surviving gate is intact.
	if prompt.answering.Questions[0].Text != "Second suggestion" {
		t.Errorf("second gate lost its question text: %q", prompt.answering.Questions[0].Text)
	}

	prompt.ResolveAnswering("zhengming-2")
	if prompt.answering != nil || prompt.PendingAnsweringCount() != 0 {
		t.Fatalf("all gates should be retired, got %+v (queued %d)", prompt.answering, prompt.PendingAnsweringCount())
	}
	if prompt.ViCurrentMode != ViModeInsert {
		t.Errorf("expected insert mode after all gates are answered, got %q", prompt.ViCurrentMode)
	}
}

// TestAnsweringRotateMakesEveryGateSelectable verifies the Ruler can switch
// between open gates instead of answering them only in arrival order.
func TestAnsweringRotateMakesEveryGateSelectable(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	for _, id := range []string{"gate-1", "gate-2", "gate-3"} {
		prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
			RequestID:  id,
			MinisterID: "secretary",
			Questions: storage.ZhengmingQuestions{
				{Text: id, Summary: id, Options: []string{"Approve edict", "Reject"}},
			},
		})
	}

	if got := prompt.ActiveAnsweringRequest(); got != "gate-1" {
		t.Fatalf("expected gate-1 active, got %q", got)
	}
	if !prompt.RotateAnswering(true) {
		t.Fatal("rotation should report a change")
	}
	if got := prompt.ActiveAnsweringRequest(); got != "gate-2" {
		t.Fatalf("expected gate-2 active after rotate, got %q", got)
	}
	prompt.RotateAnswering(true)
	if got := prompt.ActiveAnsweringRequest(); got != "gate-3" {
		t.Fatalf("expected gate-3 active after rotate, got %q", got)
	}
	prompt.RotateAnswering(false)
	if got := prompt.ActiveAnsweringRequest(); got != "gate-2" {
		t.Fatalf("expected gate-2 active after rotating back, got %q", got)
	}

	// Nothing is lost: all three remain open.
	if got := len(prompt.OpenAnsweringRequests()); got != 3 {
		t.Fatalf("expected 3 open gates, got %d", got)
	}
}

// TestAnsweringParkPromotesNextGate verifies parking the active gate (Chat) leaves the *other* open gates answerable. A parked gate is not retired,
// but it also must not strand the queue: with answering==nil the prompt renders
// the plain textarea and the queued requests are neither visible nor reachable.
func TestAnsweringParkPromotesNextGate(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	for _, id := range []string{"gate-1", "gate-2"} {
		prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
			RequestID:  id,
			MinisterID: "secretary",
			Questions: storage.ZhengmingQuestions{
				{Text: id, Summary: id, Options: []string{"Approve edict", "Reject"}},
			},
		})
	}

	// The Ruler chooses Chat on the active gate.
	prompt.ParkAnswering("gate-1")

	if got := prompt.OpenAnsweringRequests(); len(got) != 2 {
		t.Fatalf("parking must not retire a gate: open=%v", got)
	}
	if got := prompt.ActiveAnsweringRequest(); got != "gate-2" {
		t.Fatalf("a queued gate must stay answerable after a park (active=%q, open=%v)", got, prompt.OpenAnsweringRequests())
	}
	if prompt.ViCurrentMode != ViModeAnswering {
		t.Errorf("expected answering mode for the promoted gate, got %q", prompt.ViCurrentMode)
	}
}

// TestSingleParkedGateStaysVisibleAndReachable verifies that when the only open
// gate is parked (the Ruler chose Chat), the typable prompt still says a
// request is outstanding and ctrl+n returns to it. A parked gate that is neither
// shown nor reachable is a lost gate.
func TestSingleParkedGateStaysVisibleAndReachable(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate-1",
		MinisterID: "secretary",
		Questions: storage.ZhengmingQuestions{
			{Text: "q", Summary: "q", Options: []string{"A", "B"}},
		},
	})
	prompt.ParkAnswering("gate-1")

	if got := prompt.ActiveAnsweringRequest(); got != "" {
		t.Fatalf("expected no active gate after parking the only one, got %q", got)
	}
	if got := prompt.OpenAnsweringRequests(); len(got) != 1 || got[0] != "gate-1" {
		t.Fatalf("the parked gate must remain open, got %v", got)
	}
	view := stripANSI(prompt.View())
	if !strings.Contains(view, "awaiting an answer") {
		t.Fatalf("a parked gate must stay visible on the typable prompt, got: %s", view)
	}
	if strings.Contains(view, "Zhengming:") {
		t.Fatalf("the parked gate must not be rendered as the active gate: %s", view)
	}

	// ctrl+n brings it back.
	updated, _ := prompt.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	if got := updated.ActiveAnsweringRequest(); got != "gate-1" {
		t.Fatalf("ctrl+n must return to the parked gate, got %q", got)
	}
	if updated.ViCurrentMode != ViModeAnswering {
		t.Errorf("expected answering mode after returning to the gate, got %q", updated.ViCurrentMode)
	}
}

// TestParkedHintLineIsAccountedForInHeight verifies the parked-gate hint is
// accounted for: it adds exactly one line to the typable prompt, and it never
// pushes the desired height past MaxHeight.
func TestParkedHintLineIsAccountedForInHeight(t *testing.T) {
	build := func(screenHeight int) *PromptComponent {
		prompt := NewPromptComponent(80, 5)
		prompt.SetScreenHeight(screenHeight)
		prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
			RequestID:  "gate-1",
			MinisterID: "secretary",
			Questions: storage.ZhengmingQuestions{
				{Text: "q", Summary: "q", Options: []string{"A"}},
			},
		})
		return &prompt
	}

	prompt := build(40) // MaxHeight = 20
	prompt.ParkAnswering("gate-1")
	parked := prompt.CalculateDesiredHeight()
	prompt.ResolveAnswering("gate-1") // no gates left → bare prompt
	bare := prompt.CalculateDesiredHeight()

	if parked != bare+1 {
		t.Fatalf("the parked hint must add exactly one line: bare=%d parked=%d", bare, parked)
	}

	// It must never exceed MaxHeight even at the cap.
	capped := build(12) // MaxHeight = 6
	capped.ParkAnswering("gate-1")
	if got := capped.CalculateDesiredHeight(); got > capped.MaxHeight {
		t.Fatalf("desired height %d exceeds MaxHeight %d", got, capped.MaxHeight)
	}
}

// TestHandleZhengmingPendingIgnoresDuplicate verifies a redelivered request does
// not queue twice behind itself.
func TestHandleZhengmingPendingIgnoresDuplicate(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	msg := court.ZhengmingPendingMsg{
		RequestID:  "zhengming-1",
		MinisterID: "secretary",
		Questions: storage.ZhengmingQuestions{
			{Text: "Only suggestion", Summary: "Only?", Options: []string{"Approve edict", "Reject"}},
		},
	}
	prompt.HandleZhengmingPending(msg)
	prompt.HandleZhengmingPending(msg)

	if got := prompt.OpenAnsweringRequests(); len(got) != 1 {
		t.Fatalf("duplicate delivery must not queue twice, got %v", got)
	}
}

// TestEdictMenuIsNotAnOpenRulerRequest verifies a local UI affordance (the edict
// action menu, marked NotARequest) is never reported as a Ruler decision
// awaiting an answer: it is not counted, not listed, and the switch keys skip
// it so ctrl+n always lands on a real gate.
func TestEdictMenuIsNotAnOpenRulerRequest(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate-1",
		MinisterID: "secretary",
		Questions: storage.ZhengmingQuestions{
			{Text: "q", Summary: "q", Options: []string{"A", "B"}},
		},
	})
	// A second real gate, so rotation has somewhere to go.
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate-2",
		MinisterID: "secretary",
		Questions: storage.ZhengmingQuestions{
			{Text: "q2", Summary: "q2", Options: []string{"A", "B"}},
		},
	})
	// The edict menu is a local state, not a request.
	prompt.EnterAnsweringMode(&AnsweringState{
		RequestID:   "edict-42",
		Title:       "Edict 42",
		Questions:   []AnsweringQuestion{{Text: "Choose", Summary: "Choose", Options: []string{"Status"}}},
		Answers:     []string{""},
		NotARequest: true,
	})

	// gate-1 is active; gate-2 is the only *waiting* real request (the menu is
	// not a request, so it does not inflate the count).
	if got := prompt.PendingAnsweringCount(); got != 1 {
		t.Fatalf("the menu must not be counted as a waiting request: got %d", got)
	}
	if got := prompt.OpenRulerRequests(); len(got) != 2 {
		t.Fatalf("expected the two real gates only, got %v", got)
	}
	for _, id := range prompt.OpenRulerRequests() {
		if id == "edict-42" {
			t.Fatal("the edict menu must never be reported as a Ruler request")
		}
	}
	// All three states are still tracked (nothing was dropped).
	if got := prompt.OpenAnsweringRequests(); len(got) != 3 {
		t.Fatalf("expected all three answering states to be held, got %v", got)
	}

	// Rotation must skip the menu and land on a real gate.
	if !prompt.RotateAnswering(true) {
		t.Fatal("rotation should reach the next real gate")
	}
	if got := prompt.ActiveAnsweringRequest(); got == "edict-42" {
		t.Fatal("ctrl+n must never surface the edict menu as the active request")
	}
	if got := prompt.ActiveAnsweringRequest(); got != "gate-2" && got != "gate-1" {
		t.Fatalf("expected a real gate active, got %q", got)
	}
}

// TestShowMenuNeverEntersTheRequestQueue pins the property the menu slot exists
// for: a local affordance must never be counted, listed, or rotated as a Ruler
// request. It is held aside while a request owns the screen, and reopened menus
// refresh that slot instead of stacking duplicates.
func TestShowMenuNeverEntersTheRequestQueue(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate-1",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "q", Summary: "q", Options: []string{"A"}}},
	})
	menu := func(id string) *AnsweringState {
		return &AnsweringState{
			RequestID: id,
			Title:     "Edict",
			Questions: []AnsweringQuestion{{Text: "Choose", Summary: "Choose", Options: []string{"Status"}}},
			Answers:   []string{""},
		}
	}

	// A request owns the screen: the menu is held aside, not queued.
	prompt.ShowMenu(menu("edict-42"))
	require.Equal(t, "gate-1", prompt.ActiveAnsweringRequest(), "a request keeps the screen")
	assert.Equal(t, []string{"gate-1"}, prompt.OpenRulerRequests(),
		"the menu must never appear in the Ruler-request set")
	assert.Equal(t, 0, prompt.PendingAnsweringCount(),
		"a held menu is not a waiting request")

	// Reopening refreshes the slot rather than stacking.
	prompt.ShowMenu(menu("edict-43"))
	assert.Equal(t, []string{"gate-1"}, prompt.OpenRulerRequests())
	assert.NotContains(t, prompt.OpenAnsweringRequests(), "edict-42",
		"the superseded menu must not linger")

	// Rotation only ever lands on requests.
	for i := 0; i < 3; i++ {
		prompt.RotateAnswering(true)
		assert.NotEqual(t, "edict-43", prompt.ActiveAnsweringRequest(),
			"ctrl+n must never surface a local affordance")
	}
	assert.Equal(t, []string{"gate-1"}, prompt.OpenRulerRequests(),
		"rotation must not drop the real request")
}

// TestShowMenuIsDroppedRatherThanStranded verifies the answer to last round's
// defect: once no request needs the screen the held menu is discarded instead of
// being revived as invisible state. A menu is regenerable with :edict, so
// dropping it costs the Ruler nothing; stranding it costs them their bearings.
func TestShowMenuIsDroppedRatherThanStranded(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate-1",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "q", Summary: "q", Options: []string{"A"}}},
	})
	prompt.ShowMenu(&AnsweringState{
		RequestID: "edict-42",
		Title:     "Edict 42",
		Questions: []AnsweringQuestion{{Text: "Choose", Options: []string{"Status"}}},
		Answers:   []string{""},
	})
	require.Equal(t, []string{"gate-1", "edict-42"}, prompt.OpenAnsweringRequests(),
		"precondition: the menu is held beside the request")

	// The Ruler answers the request.
	prompt.ResolveAnswering("gate-1")

	assert.Empty(t, prompt.OpenAnsweringRequests(),
		"nothing may be held once no request needs the screen")
	assert.Equal(t, "", prompt.ActiveAnsweringRequest())
	if prompt.ViCurrentMode != ViModeInsert {
		t.Errorf("expected the typable prompt after the last request closed, got %q", prompt.ViCurrentMode)
	}
	assert.False(t, prompt.RotateAnswering(true), "there is nothing left to rotate to")
}

// TestShowAnsweringTakesTheScreenFromAMenu verifies a Ruler request always
// outranks a local affordance: if a menu is on screen when a request arrives, the
// request is what the Ruler sees, and the menu moves to its own slot.
func TestShowAnsweringTakesTheScreenFromAMenu(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.ShowMenu(&AnsweringState{
		RequestID: "edict-42",
		Title:     "Edict 42",
		Questions: []AnsweringQuestion{{Text: "Choose", Options: []string{"Status"}}},
		Answers:   []string{""},
	})
	require.Equal(t, "", prompt.ActiveAnsweringRequest(),
		"a menu is not a request, so nothing is being asked")

	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate-1",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "q", Summary: "q", Options: []string{"A"}}},
	})

	assert.Equal(t, "gate-1", prompt.ActiveAnsweringRequest(),
		"a request must take the screen from a menu")
	assert.Equal(t, []string{"gate-1"}, prompt.OpenRulerRequests())
	assert.Contains(t, prompt.OpenAnsweringRequests(), "edict-42",
		"the menu is held, not silently destroyed")
}

// stripANSI removes ANSI escape sequences from a string for line counting.
func stripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			// Skip escape sequence
			i += 2
			for i < len(s) && s[i] != 'm' {
				i++
			}
			if i < len(s) {
				i++ // skip 'm'
			}
		} else {
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String()
}

// TestGateNotAnswerableUntilRendered is the acceptance test for R1 (e1138): a
// gate cannot be armed without being rendered, and a keypress does not answer a
// gate that was not rendered. "Armed but invisible" is therefore unanswerable.
func TestGateNotAnswerableUntilRendered(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "invisible-gate",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindIntentApproval,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Approve intent?",
			Summary: "Approve intent?",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	})

	// The gate is armed but has not been rendered yet.
	require.Equal(t, "invisible-gate", prompt.ActiveAnsweringRequest())

	// A keystroke meant for something else must not answer it.
	answered, cmd := prompt.Update(tea.KeyMsg{Type: tea.KeyEnter})
	assert.Nil(t, cmd, "a keypress must not answer a gate that was not rendered")
	assert.Contains(t, answered.OpenAnsweringRequests(), "invisible-gate",
		"the gate must still be open and unanswered")

	// Once rendered it answers — by an explicit y then Enter, so consent
	// cannot be given by accident (R2).
	_ = answered.View()
	answered, cmd = answered.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	require.Nil(t, cmd, "y only records the pending choice; Enter commits it")
	_, cmd = answered.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.NotNil(t, cmd, "a rendered intent gate must be answerable by y then Enter")
	msg, ok := cmd().(AnsweredMsg)
	require.True(t, ok)
	assert.Equal(t, []string{tools.AnswerApproveIntent}, msg.Answers)
}

// TestConsentGateRefusesBareEnter is the acceptance test for R2 (e1138): an
// intent-consent gate is not answerable by a bare Enter. The gate renders no
// option rows, so Enter with no pending y/n commits nothing at all.
func TestConsentGateRefusesBareEnter(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "consent-enter",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindIntentApproval,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Approve intent?",
			Summary: "Approve intent for edict 7: short",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	})
	require.NotNil(t, prompt.answering)
	assert.Empty(t, prompt.answering.Questions[0].Options,
		"a deliberate-answer gate renders no option rows")
	_ = prompt.View() // render it so it is answerable at all

	view := stripANSI(prompt.View())
	assert.NotContains(t, view, "Chat", "a deliberate gate must not offer a Chat row")

	_, cmd := prompt.Update(tea.KeyMsg{Type: tea.KeyEnter})
	assert.Nil(t, cmd, "a bare Enter commits nothing on a consent gate")

	// The hint is legible: it names what y, n and Esc do.
	assert.Contains(t, view, "y approve the intent", "the consent gate must name what y does")
	assert.Contains(t, view, "n cancel the edict", "the consent gate must name what n does")
	assert.Contains(t, view, "Esc dismisses", "the consent gate must name Esc as dismissal")

	// An explicit n then Enter cancels; y then Enter approves.
	_, cmd = prompt.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	require.Nil(t, cmd)
	_, cmd = prompt.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.NotNil(t, cmd)
	msg, ok := cmd().(AnsweredMsg)
	require.True(t, ok)
	assert.Equal(t, []string{tools.AnswerApproveIntent}, msg.Answers)

	prompt = NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "consent-enter",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindIntentApproval,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Approve intent?",
			Summary: "Approve intent for edict 7: short",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	})
	_ = prompt.View()
	_, cmd = prompt.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	require.Nil(t, cmd)
	_, cmd = prompt.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.NotNil(t, cmd)
	msg, ok = cmd().(AnsweredMsg)
	require.True(t, ok)
	assert.Equal(t, []string{tools.AnswerCancelEdict}, msg.Answers)
}

// TestDeliberateGateWithNoOptionsDoesNotPanic guards requirement 2 (e21): a
// deliberate gate with zero option rows is a legal state. Cursor keys are a
// no-op and Enter with no pending choice never indexes the empty slice.
func TestDeliberateGateWithNoOptionsDoesNotPanic(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "zero-rows",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindIntentApproval,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Approve intent?",
			Summary: "Approve intent?",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	})
	_ = prompt.View()
	require.Empty(t, prompt.answering.Questions[0].Options)

	for _, key := range []tea.KeyMsg{
		{Type: tea.KeyRunes, Runes: []rune{'j'}},
		{Type: tea.KeyDown},
		{Type: tea.KeyRunes, Runes: []rune{'k'}},
		{Type: tea.KeyUp},
		{Type: tea.KeyEnter},
	} {
		p, cmd := prompt.Update(key)
		prompt = p
		assert.Nil(t, cmd, "%s must commit nothing on a zero-option deliberate gate", key.String())
	}
	_ = prompt.View()
	assert.Equal(t, "zero-rows", prompt.ActiveAnsweringRequest(), "the gate stays open")
}

// TestCommitAnswerWithNoOptionsCommitsNothing covers commitAnswer's empty-option
// guard directly: a question with no rows never indexes an empty slice.
func TestCommitAnswerWithNoOptionsCommitsNothing(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	state := &AnsweringState{
		RequestID: "empty-rows",
		Title:     "Zhengming",
		Questions: []AnsweringQuestion{{Text: "Approve?", Selected: 0}},
		Answers:   make([]string, 1),
	}
	prompt.EnterAnsweringMode(state)
	_ = prompt.View()

	_, cmd := prompt.commitAnswer(state, &state.Questions[0])
	assert.Nil(t, cmd, "commitAnswer with no options commits nothing")
	assert.Equal(t, "", state.Answers[0], "no answer is recorded")
}

// TestCursorKeysMoveTheSelectionOnAGateWithOptions cover the k/up and j/down
// arms for a gate with option rows: the cursor wraps and never divides by zero.
func TestCursorKeysMoveTheSelectionOnAGateWithOptions(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "rows-cursor",
		MinisterID: "secretary",
		Kind:       storage.ZhengmingKindClarification,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Proceed?",
			Options: []string{"Yes", "No"},
		}},
	})
	_ = prompt.View()
	require.Len(t, prompt.answering.Questions[0].Options, 3) // two wire + Chat

	p, _ := prompt.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
	prompt = p
	assert.Equal(t, 2, prompt.answering.Questions[0].Selected, "k wraps to the last option")
	p, _ = prompt.Update(tea.KeyMsg{Type: tea.KeyUp})
	prompt = p
	assert.Equal(t, 1, prompt.answering.Questions[0].Selected, "up moves back one")
	p, _ = prompt.Update(tea.KeyMsg{Type: tea.KeyDown})
	prompt = p
	assert.Equal(t, 2, prompt.answering.Questions[0].Selected, "down moves forward one")
}

// TestUnspecifiedKindAnswersByItsOwnOptions asserts an unlabelled gate fails
// closed: it is a DeliberateAnswer gate and answers y -> Options[0],
// n -> Options[1], never an invented wire constant.
func TestUnspecifiedKindAnswersByOwnOptions(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "unlabelled-answer",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindUnspecified,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Approve?",
			Summary: "Unlabelled question",
			Options: []string{"Option A", "Option B"},
		}},
	})
	_ = prompt.View()

	view := stripANSI(prompt.View())
	assert.Contains(t, view, "y Option A, n Option B",
		"an unlabelled deliberate gate must name its own options in the hint")

	_, cmd := prompt.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	require.Nil(t, cmd)
	_, cmd = prompt.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.NotNil(t, cmd)
	msg, ok := cmd().(AnsweredMsg)
	require.True(t, ok)
	assert.Equal(t, []string{"Option A"}, msg.Answers, "y maps to the gate's own Options[0]")

	prompt = NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "unlabelled-answer",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindUnspecified,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Approve?",
			Summary: "Unlabelled question",
			Options: []string{"Option A", "Option B"},
		}},
	})
	_ = prompt.View()
	_, cmd = prompt.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	require.Nil(t, cmd)
	_, cmd = prompt.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.NotNil(t, cmd)
	msg, ok = cmd().(AnsweredMsg)
	require.True(t, ok)
	assert.Equal(t, []string{"Option B"}, msg.Answers, "n maps to the gate's own Options[1]")
}

// TestDeliberateChoiceDoesNotLeakAcrossQuestions guards the invariant that a
// bare Enter never answers a deliberate gate: the pending y/n is a choice for
// ONE question and must be spent when that question is committed. On a gate
// with two questions, a fresh y/n is required for the second.
func TestDeliberateChoiceDoesNotLeakAcrossQuestions(t *testing.T) {
	for _, key := range []rune{'y', 'n'} {
		prompt := NewPromptComponent(80, 10)
		prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
			RequestID:  "multi-question",
			MinisterID: "chancellor",
			Kind:       storage.ZhengmingKindUnspecified,
			Questions: storage.ZhengmingQuestions{
				{Text: "First?", Summary: "First?", Options: []string{"A1", "B1"}},
				{Text: "Second?", Summary: "Second?", Options: []string{"A2", "B2"}},
			},
		})
		_ = prompt.View()

		var p = prompt
		_, cmd := p.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{key}})
		require.Nil(t, cmd)
		p, cmd = p.Update(tea.KeyMsg{Type: tea.KeyEnter})
		require.Nil(t, cmd, "%q: the first question is answered; the gate is not finished", key)

		// The second question has had no y/n: a bare Enter must not answer it.
		p, cmd = p.Update(tea.KeyMsg{Type: tea.KeyEnter})
		if cmd != nil {
			if ans, ok := cmd().(AnsweredMsg); ok {
				t.Fatalf("%q chosen for the first question leaked: a bare Enter on the second answered the gate with %v", key, ans.Answers)
			}
		}
	}
}

// TestDeliberatePendingChoiceIsVisibleBeforeEnter asserts the Ruler can see
// which choice Enter would commit before committing it (R2).
func TestDeliberatePendingChoiceIsVisibleBeforeEnter(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "visible-choice",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindIntentApproval,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Approve intent?",
			Summary: "Approve intent for edict 7: short",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	})
	_ = prompt.View()

	var p = prompt
	_, cmd := p.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	require.Nil(t, cmd, "y only records the pending choice")
	view := stripANSI(p.View())
	assert.Contains(t, view, "y chosen", "the pending choice must be visible before Enter")
	assert.Contains(t, view, "approve the intent", "the pending choice must name what it commits")
}

// TestDeliberatePendingNoChoiceIsVisibleBeforeEnter asserts the hint names the
// pending n choice too, so neither pending choice is invisible before Enter (R2).
func TestDeliberatePendingNoChoiceIsVisibleBeforeEnter(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "visible-no-choice",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindIntentApproval,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Approve intent?",
			Summary: "Approve intent for edict 7: short",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	})
	_ = prompt.View()

	var p = prompt
	_, cmd := p.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	require.Nil(t, cmd, "n only records the pending choice")
	view := stripANSI(p.View())
	assert.Contains(t, view, "n chosen", "the pending n choice must be visible before Enter")
	assert.Contains(t, view, "cancel the edict", "the pending n choice must name what it commits")
}

// TestYiKeyDoesNotAnswerAnOrdinaryGate asserts y and n are inert on an ordinary
// gate: only a deliberate gate maps them, and an ordinary gate must not be
// hijacked by a stray letter.
func TestYiKeyDoesNotAnswerAnOrdinaryGate(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "ordinary-yn",
		MinisterID: "secretary",
		Kind:       storage.ZhengmingKindClarification,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Proceed?",
			Summary: "Proceed?",
			Options: []string{"Yes", "No"},
		}},
	})
	_ = prompt.View()

	var p = prompt
	for _, key := range []rune{'y', 'n'} {
		_, cmd := p.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{key}})
		require.Nil(t, cmd, "%q must not answer an ordinary gate", key)
	}
	_, cmd := p.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.NotNil(t, cmd)
	msg, ok := cmd().(AnsweredMsg)
	require.True(t, ok, "a bare Enter still answers an ordinary gate")
	assert.Equal(t, []string{"Yes"}, msg.Answers)
}

// TestCtrlCOnOrdinaryGateIsNotADismissal asserts ctrl+c on an ordinary gate
// does not dismiss it: the dismissal exemption is for a deliberate gate only,
// and everywhere else ctrl+c keeps its existing meaning.
func TestCtrlCOnOrdinaryGateIsNotADismissal(t *testing.T) {
	model := newTestModel(t)
	model.tabs.DismissWelcome()
	nm, _ := model.handleCustomMessages(court.ZhengmingPendingMsg{
		RequestID:  "ordinary-ctrlc",
		MinisterID: "secretary",
		Kind:       storage.ZhengmingKindClarification,
		Questions:  storage.ZhengmingQuestions{{Text: "Proceed?", Summary: "Proceed?", Options: []string{"Yes", "No"}}},
	})
	m := nm.(TUIModel)
	_ = m.prompt().View()

	_, cmd := pressKey(t, &m, tea.KeyMsg{Type: tea.KeyCtrlC})
	if cmd != nil {
		_, dismissed := cmd().(AnsweringCancelMsg)
		assert.False(t, dismissed, "ctrl+c must not dismiss an ordinary gate")
	}
	assert.Equal(t, "ordinary-ctrlc", m.prompt().ActiveAnsweringRequest(),
		"the ordinary gate stays open on ctrl+c")
}

// TestCtrlCAtThePromptOnAnOrdinaryGateIsInert pins the prompt-level guard: the
// ctrl+c dismissal arm of updateAnswering is for a deliberate gate only, so on
// an ordinary gate ctrl+c neither answers nor dismisses it.
func TestCtrlCAtThePromptOnAnOrdinaryGateIsInert(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "ordinary-prompt-ctrlc",
		MinisterID: "secretary",
		Kind:       storage.ZhengmingKindClarification,
		Questions:  storage.ZhengmingQuestions{{Text: "Proceed?", Summary: "Proceed?", Options: []string{"Yes", "No"}}},
	})
	_ = prompt.View()

	_, cmd := prompt.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	assert.Nil(t, cmd, "ctrl+c must not dismiss an ordinary gate at the prompt")
	assert.Equal(t, "ordinary-prompt-ctrlc", prompt.ActiveAnsweringRequest(),
		"the ordinary gate stays open")
}

// TestCtrlNRotatesRenderedConsentGate asserts gate rotation stays reachable
// while a consent gate is up (requirement 5): the deliberate guard covers only
// y, n and enter, so ctrl+n reaches the prompt and rotates.
func TestCtrlNRotatesRenderedConsentGate(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	for _, id := range []string{"gate-a", "gate-b"} {
		prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
			RequestID:  id,
			MinisterID: "chancellor",
			Kind:       storage.ZhengmingKindIntentApproval,
			Questions: storage.ZhengmingQuestions{{
				Text:    "Approve intent?",
				Summary: "Approve intent for edict 7: short",
				Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
			}},
		})
	}
	_ = prompt.View()
	require.Equal(t, "gate-a", prompt.ActiveAnsweringRequest())

	var p PromptComponent = prompt
	p, cmd := p.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	require.Nil(t, cmd, "ctrl+n only rotates; it never answers")
	assert.Equal(t, "gate-b", p.ActiveAnsweringRequest(),
		"ctrl+n must rotate to the next consent gate")
}

// TestNonConsentGateStillAnswersWithEnter guards against over-reach: an ordinary
// gate keeps the plain Enter binding.
func TestNonConsentGateStillAnswersWithEnter(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "ordinary-gate",
		MinisterID: "secretary",
		Kind:       storage.ZhengmingKindClarification,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Proceed?",
			Summary: "Proceed?",
			Options: []string{"Yes", "No"},
		}},
	})
	_ = prompt.View()

	_, cmd := prompt.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.NotNil(t, cmd, "an ordinary gate must still answer with Enter")
	msg, ok := cmd().(AnsweredMsg)
	require.True(t, ok)
	assert.Equal(t, []string{"Yes"}, msg.Answers)
}

// TestUnrenderedOrdinaryGateIsNotAnswerable closes a hole in the R1 coverage
// (e1138). TestGateNotAnswerableUntilRendered uses a CONSENT gate, so after the
// latch is removed the bare Enter is still refused by R2's consent guard and the
// test passes for the wrong reason: it never proves the gate was unanswerable
// *because it had not been rendered*. An ordinary (non-consent) gate has no such
// second guard, so only this test can fail when the render latch is removed.
// R1's invariant is "no keystroke answers a gate the Ruler cannot see" — for
// every gate, not only the consent class.
func TestUnrenderedOrdinaryGateIsNotAnswerable(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "ordinary-unrendered",
		MinisterID: "secretary",
		Kind:       storage.ZhengmingKindClarification,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Proceed?",
			Summary: "Proceed?",
			Options: []string{"Yes", "No"},
		}},
	})
	require.Equal(t, "ordinary-unrendered", prompt.ActiveAnsweringRequest(),
		"the gate is armed")

	// Nothing has been drawn yet. The answer key of an ordinary gate is a bare
	// Enter, so this is exactly the keystroke that must be inert until then.
	_, cmd := prompt.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.Nil(t, cmd, "an ordinary gate must not be answerable before it is rendered")

	// Once drawn, the same key answers it: the latch blocks only the invisible
	// window, it does not break ordinary gates.
	rendered := prompt.View()
	require.Contains(t, stripANSI(rendered), "Proceed?", "the gate must be on screen")

	_, cmd = prompt.Update(tea.KeyMsg{Type: tea.KeyEnter})
	require.NotNil(t, cmd, "a rendered ordinary gate must answer with Enter")
	msg, ok := cmd().(AnsweredMsg)
	require.True(t, ok)
	assert.Equal(t, []string{"Yes"}, msg.Answers)
}

// TestUnspecifiedKindIsTreatedAsConsent is the acceptance test for BLOCKING 1
// (e1138): "absent" must never read as "ordinary" at the render point. A gate
// whose kind is the empty/unspecified value — a legacy row, or a client on a
// daemon that predates the kind field — is a DeliberateAnswer gate, so a bare
// Enter cannot answer it.
func TestUnspecifiedKindIsTreatedAsConsent(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	// No Kind set: the zero value is ZhengmingKindUnspecified.
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "unlabelled-gate",
		MinisterID: "chancellor",
		Questions: storage.ZhengmingQuestions{{
			Text:    "Approve intent?",
			Summary: "Approve intent?",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	})
	require.NotNil(t, prompt.answering)
	assert.True(t, prompt.answering.DeliberateAnswer,
		"an unlabelled gate must be answered deliberately, not by a bare Enter")

	_ = prompt.View() // render it
	_, cmd := prompt.Update(tea.KeyMsg{Type: tea.KeyEnter})
	assert.Nil(t, cmd, "a bare Enter commits nothing on an unlabelled gate")
}

// TestUnlabelledGateWithoutOptionsSaysItCannotBeConfirmed asserts a deliberate
// gate with no y/n mapping (an unlabelled gate carrying fewer than two options)
// does not advertise y/n as if they worked: y and n are inert, so the hint
// must say so rather than print empty substitutions.
func TestUnlabelledGateWithoutOptionsSaysItCannotBeConfirmed(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "no-mapping-gate",
		MinisterID: "chancellor",
		Questions: storage.ZhengmingQuestions{{
			Text:    "Approve intent?",
			Summary: "Unlabelled question",
			Options: []string{"OnlyChoice"},
		}},
	})
	require.True(t, prompt.answering.DeliberateAnswer, "it still fails closed")

	view := stripANSI(prompt.View())
	assert.Contains(t, view, "cannot be confirmed by y/n",
		"the hint must say y/n do not confirm a gate with no mapping")
	assert.NotContains(t, view, "y , n", "the hint must not print empty substitutions")

	_, cmd := prompt.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	assert.Nil(t, cmd, "y is inert without a mapping")
	_, cmd = prompt.Update(tea.KeyMsg{Type: tea.KeyEnter})
	assert.Nil(t, cmd, "a bare Enter still commits nothing on a gate with no mapping")
}

// TestCtrlYOnOrdinaryGateIsInert pins the invariant that an ordinary gate
// must not be answered by ctrl+y: the mode, the gate and the "no answer"
// outcome are all asserted.
func TestCtrlYOnOrdinaryGateIsInert(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "ordinary-ctrl-y",
		MinisterID: "secretary",
		Kind:       storage.ZhengmingKindClarification,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Proceed?",
			Summary: "Proceed?",
			Options: []string{"Yes", "No"},
		}},
	})
	_ = prompt.View() // render so the gate is answerable at all

	modeBefore := prompt.ViCurrentMode
	_, cmd := prompt.Update(tea.KeyMsg{Type: tea.KeyCtrlY})
	require.Nil(t, cmd, "ctrl+y must not answer an ordinary gate")
	assert.Equal(t, "ordinary-ctrl-y", prompt.ActiveAnsweringRequest(),
		"the ordinary gate must remain armed after ctrl+y")
	assert.Equal(t, modeBefore, prompt.ViCurrentMode,
		"ctrl+y must not change the prompt mode")
}

// TestCtrlYOnConsentGateIsInert pins that ctrl+y answers nothing on a consent
// gate either: only an explicit y or n then Enter answers it.
func TestCtrlYOnConsentGateIsInert(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "consent-ctrl-y",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindIntentApproval,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Approve intent?",
			Summary: "Approve intent?",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	})
	_ = prompt.View()

	_, cmd := prompt.Update(tea.KeyMsg{Type: tea.KeyCtrlY})
	require.Nil(t, cmd, "ctrl+y must not answer a consent gate")
	assert.Equal(t, "consent-ctrl-y", prompt.ActiveAnsweringRequest())
}

// TestAnsweringPromptConsentGateShowsDocument asserts a DeliberateAnswer gate
// renders the wire Summary as a caption line of its own and still renders the
// document in full below it (R5, e1146).
func TestAnsweringPromptConsentGateShowsDocument(t *testing.T) {
	intent := "# Edict intent\n\nThe full body of the document."
	summary := "Approve intent for edict 7: tiny summary"

	for _, kind := range []storage.ZhengmingKind{
		storage.ZhengmingKindIntentApproval, // a consent gate
		storage.ZhengmingKindUnspecified,    // absent → fail closed
	} {
		prompt := NewPromptComponent(80, 10)
		prompt.SetScreenHeight(60)
		prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
			RequestID:  "gate",
			MinisterID: "chancellor",
			Kind:       kind,
			Questions: storage.ZhengmingQuestions{
				{Text: intent, Summary: summary, Options: []string{"Approve intent", "Cancel edict"}},
			},
		})
		view := stripANSI(prompt.View())
		if !strings.Contains(view, "tiny summary") {
			t.Errorf("kind %q: the prompt must render the wire summary as a caption line", kind)
		}
		if !strings.Contains(view, "The full body of the document.") {
			t.Errorf("kind %q: the prompt must still show the document in full", kind)
		}
	}
}

// TestDeliberateHintIsWrappedToTheWidthItIsPricedAt pins the sizing invariant
// the surrounding code states (R5, e1146): the deliberate hint is priced
// wrapped to contentWidth in answeringDocumentBudget and
// CalculateDesiredHeight, so it must be rendered wrapped to contentWidth too —
// the box must not be sized for one line count and drawn as another. Every
// other line in the box fits inside contentWidth; the hint must as well.
func TestDeliberateHintIsWrappedToTheWidthItIsPricedAt(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind storage.ZhengmingKind
		opts []string
		keys []rune
	}{
		{"consent", storage.ZhengmingKindIntentApproval, []string{"Approve intent", "Cancel edict"}, nil},
		{"consent-y-chosen", storage.ZhengmingKindIntentApproval, []string{"Approve intent", "Cancel edict"}, []rune{'y'}},
		{"consent-n-chosen", storage.ZhengmingKindIntentApproval, []string{"Approve intent", "Cancel edict"}, []rune{'n'}},
		{"unmapped", storage.ZhengmingKindUnspecified, []string{"Only"}, nil},
	} {
		for _, width := range []int{65, 76, 80, 96, 97, 98, 99, 100, 110} {
			prompt := NewPromptComponent(width, 40)
			prompt.SetScreenHeight(80)
			prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
				RequestID:  "wrapped-hint",
				MinisterID: "chancellor",
				Kind:       tc.kind,
				Questions: storage.ZhengmingQuestions{{
					Text:    "Approve intent?",
					Summary: "Approve intent for edict 7: short",
					Options: tc.opts,
				}},
			})
			var p PromptComponent = prompt
			_ = p.View() // the gate answers keys only once rendered
			for _, k := range tc.keys {
				p, _ = p.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{k}})
			}
			view := stripANSI(p.View())
			lines := strings.Split(view, "\n")
			if len(lines) < 2 {
				t.Fatalf("%s width %d: expected a bordered box", tc.name, width)
			}
			contentWidth := width - 2
			for i, line := range lines[1 : len(lines)-1] {
				inner := strings.TrimPrefix(line, "│")
				inner = strings.TrimSuffix(inner, "│")
				inner = strings.TrimRight(inner, " ")
				if got := len([]rune(inner)); got > contentWidth {
					t.Errorf("%s width %d: content line %d is %d runes, over contentWidth %d: %q",
						tc.name, width, i, got, contentWidth, inner)
				}
			}
		}
	}
}

// TestAnsweringPromptOperationalGateKeepsSummary asserts summary substitution
// survives for an operational gate (no regression to e1138's compact display).
func TestAnsweringPromptOperationalGateKeepsSummary(t *testing.T) {
	prompt := NewPromptComponent(80, 10)
	prompt.SetScreenHeight(60)
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate",
		MinisterID: "secretary",
		Kind:       storage.ZhengmingKindClarification,
		Questions: storage.ZhengmingQuestions{
			{Text: "A very long operational question body", Summary: "Short?", Options: []string{"Yes", "No"}},
		},
	})
	view := stripANSI(prompt.View())
	if !strings.Contains(view, "Short?") {
		t.Error("an operational gate still shows its summary")
	}
}

// TestAnsweringGateHeightMatchesRenderForConsentDocument asserts height and
// render agree for a consent gate, and that a gate's document is rendered in
// full exactly once (prompt for a small document, tab for a large one).
func TestAnsweringGateHeightMatchesRenderForConsentDocument(t *testing.T) {
	intent := "# Intent\n\nFirst requirement.\nSecond requirement.\nThird requirement."
	prompt := NewPromptComponent(80, 10)
	prompt.SetScreenHeight(60) // MaxHeight = 30
	prompt.HandleZhengmingPending(court.ZhengmingPendingMsg{
		RequestID:  "gate",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindIntentApproval,
		Questions: storage.ZhengmingQuestions{
			{Text: intent, Summary: "summary", Options: []string{"Approve intent", "Cancel edict"}},
		},
	})

	desired := prompt.CalculateDesiredHeight()
	prompt.SetHeight(desired)
	plain := stripANSI(prompt.View())
	contentLines := strings.Count(plain, "\n") + 1 - 2 // minus borders
	if contentLines != desired {
		t.Errorf("consent gate view height %d != CalculateDesiredHeight %d", contentLines, desired)
	}
	if !prompt.GateShowsDocumentWhole(court.ZhengmingPendingMsg{
		RequestID:  "gate",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindIntentApproval,
		Questions: storage.ZhengmingQuestions{
			{Text: intent, Summary: "summary", Options: []string{"Approve intent", "Cancel edict"}},
		},
	}) {
		t.Error("a small document fits the prompt, so the tab copy must be suppressed")
	}

	// A document far larger than the prompt's budget must not claim to be shown
	// whole, so the tab keeps the full copy.
	huge := strings.Repeat("A requirement line.\n", 200)
	if prompt.GateShowsDocumentWhole(court.ZhengmingPendingMsg{
		RequestID:  "gate-2",
		MinisterID: "chancellor",
		Kind:       storage.ZhengmingKindIntentApproval,
		Questions: storage.ZhengmingQuestions{
			{Text: huge, Summary: "summary", Options: []string{"Approve intent", "Cancel edict"}},
		},
	}) {
		t.Error("a document over the prompt's budget must be windowed, leaving the tab the full copy")
	}
}

// TestGateShowsDocumentWholeAgreesWithDialog is the boundary test for R5's
// "rendered in full exactly once" (e1146). GateShowsDocumentWhole decides
// whether the tab keeps its own copy of the body, so its verdict must agree with
// what the dialog actually renders for the SAME gate. If it claims "shown
// whole" for a document the dialog windows, the tab copy is suppressed and the
// document's tail is rendered nowhere — while the prompt says it is in the tab.
func TestGateShowsDocumentWholeAgreesWithDialog(t *testing.T) {
	makeGate := func(text string) court.ZhengmingPendingMsg {
		return court.ZhengmingPendingMsg{
			RequestID:  "gate-budget",
			MinisterID: "chancellor",
			Kind:       storage.ZhengmingKindIntentApproval,
			Questions: storage.ZhengmingQuestions{
				{Text: text, Summary: "summary", Options: []string{"Approve intent", "Cancel edict"}},
			},
		}
	}

	// Walk across the boundary rather than testing one length: a probe that is
	// off by a line or two must not pass by luck.
	for _, lines := range []int{3, 20, 23, 24, 25, 26, 27, 28, 30, 40} {
		body := strings.Join(repeatLines("requirement", lines), "\n")

		prompt := NewPromptComponent(78, 10)
		prompt.SetScreenHeight(60) // MaxHeight = 30
		claimsWhole := prompt.GateShowsDocumentWhole(makeGate(body))

		// The real dialog, sized the way View() sizes the prompt.
		prompt.HandleZhengmingPending(makeGate(body))
		prompt.SetScreenHeight(60)
		prompt.SetWidth(78)
		prompt.SetHeight(prompt.CalculateDesiredHeight())
		dialogWindowed := strings.Contains(stripANSI(prompt.View()), "full text in the tab")

		if claimsWhole && dialogWindowed {
			t.Fatalf("%d-line document: GateShowsDocumentWhole says the prompt shows it whole, but the dialog windows it. "+
				"The tab copy is suppressed on that word, so the document's tail is rendered nowhere", lines)
		}
		if !claimsWhole && !dialogWindowed && lines <= 3 {
			t.Fatalf("%d-line document: a document that fits must not be rendered twice", lines)
		}
	}
}

// repeatLines returns n identical lines.
func repeatLines(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

// TestEstablishAnsweringGeometryMatchesView pins the contract its own comment
// states: establishAnsweringGeometry must sync geometry "exactly as View() would
// on the next frame" (prompt.go:256-258). View() calls SetScreenHeight and
// SetWidth unconditionally every frame (tui.go:4519-4520), so a prompt holding
// geometry from an earlier, larger window MUST be re-sized. As forged it only
// acts when MaxHeight <= 0 (prompt.go:260), so a stale height survives and the
// duplication probe prices the gate against a window that no longer exists.
func TestEstablishAnsweringGeometryMatchesView(t *testing.T) {
	// A prompt sitting on geometry from a tall window.
	stale := NewPromptComponent(78, 10)
	stale.SetScreenHeight(60) // MaxHeight 30
	stale.SetWidth(78)

	// View() then runs at a 20-row window.
	asView := stale
	asView.SetScreenHeight(20)
	asView.SetWidth(78)

	// The helper is asked the same question.
	helped := stale
	helped.establishAnsweringGeometry(20, 78)

	if helped.MaxHeight != asView.MaxHeight {
		t.Fatalf("establishAnsweringGeometry left MaxHeight=%d while View() would use %d: "+
			"a stale geometry makes the duplication probe disagree with the renderer it predicts",
			helped.MaxHeight, asView.MaxHeight)
	}
	if helped.Width != asView.Width {
		t.Fatalf("establishAnsweringGeometry left Width=%d while View() would use %d", helped.Width, asView.Width)
	}
}
