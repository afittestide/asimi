package main

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/afittestide/asimi/court"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/charmbracelet/lipgloss"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ===== Debounced Chat Render Tests =====

func TestAddAIChunk_SetsDirtyWithoutImmediateUpdate(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	// Baseline: viewport should have the initial session message
	baseline := chat.Viewport.View()

	chat.AddAIChunk("hello from AI")

	// contentDirty must be true
	assert.True(t, chat.contentDirty, "AddAIChunk should set contentDirty=true")

	// Viewport content should be stale (unchanged from baseline)
	assert.Equal(t, baseline, chat.Viewport.View(),
		"AddAIChunk should NOT immediately update the viewport")

	// After UpdateContent, viewport reflects the new message
	chat.UpdateContent()
	assert.Contains(t, chat.Viewport.View(), "hello from AI",
		"viewport should contain the AI chunk after UpdateContent")
}

func TestAddThinkingChunk_SetsDirtyWithoutImmediateUpdate(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	baseline := chat.Viewport.View()

	chat.AddThinkingChunk("pondering deeply")

	assert.True(t, chat.contentDirty, "AddThinkingChunk should set contentDirty=true")
	assert.Equal(t, baseline, chat.Viewport.View(),
		"AddThinkingChunk should NOT immediately update the viewport")

	chat.UpdateContent()
	assert.Contains(t, chat.Viewport.View(), "pondering deeply",
		"viewport should contain the thinking chunk after UpdateContent")
}

func TestAddAIChunk_AccumulatesContent(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.AddAIChunk("first ")
	chat.AddAIChunk("second ")
	chat.AddAIChunk("third")

	// All chunks should be accumulated in the last AI message
	assert.Len(t, chat.Messages, 1, "chunks should append to the same AI message")
	assert.Equal(t, "first second third", chat.Messages[0].Content,
		"chunks should accumulate in order")
	assert.Equal(t, MessageTypeAI, chat.Messages[0].Type)
}

func TestAddAIChunk_CreatesNewMessageAfterDifferentType(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.AddAIChunk("ai part one")
	chat.AddUserMessage("user interrupt")
	chat.AddAIChunk("ai part two")

	// Should have 3 messages: AI, User, AI
	assert.Len(t, chat.Messages, 3)
	assert.Equal(t, MessageTypeAI, chat.Messages[0].Type)
	assert.Equal(t, MessageTypeUser, chat.Messages[1].Type)
	assert.Equal(t, MessageTypeAI, chat.Messages[2].Type)
	assert.Equal(t, "ai part one", chat.Messages[0].Content)
	assert.Equal(t, "ai part two", chat.Messages[2].Content)
}

func TestUpdateContent_ViewportMatchesMessages(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.AddAIChunk("chunk1")
	chat.AddAIChunk(" chunk2")

	// Before UpdateContent, viewport is stale
	assert.False(t, strings.Contains(chat.Viewport.View(), "chunk1"),
		"viewport should be stale before UpdateContent")

	chat.UpdateContent()

	// After UpdateContent, viewport contains the accumulated content
	view := chat.Viewport.View()
	assert.True(t, strings.Contains(view, "chunk1"), "viewport should contain 'chunk1'")
	assert.True(t, strings.Contains(view, "chunk2"), "viewport should contain 'chunk2'")
}

func TestContentDirty_FalseAfterUpdateContent(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.AddAIChunk("dirty data")
	assert.True(t, chat.contentDirty, "should be dirty after AddAIChunk")

	chat.UpdateContent()
	assert.False(t, chat.contentDirty, "contentDirty should be false after UpdateContent")
}

func TestContentDirty_FalseAfterFlushDirty(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.AddAIChunk("dirty data")
	assert.True(t, chat.contentDirty, "should be dirty after AddAIChunk")

	chat.FlushDirty()
	assert.False(t, chat.contentDirty, "contentDirty should be false after FlushDirty")
	assert.Contains(t, chat.Viewport.View(), "dirty data",
		"viewport should reflect content after FlushDirty")
}

func TestAddMessage_SynchronousUpdate_BackwardCompatibility(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.AddMessage("sync message")

	// AddMessage calls UpdateContent synchronously, so contentDirty should remain false
	assert.False(t, chat.contentDirty,
		"AddMessage should not leave contentDirty=true")

	// Viewport should already reflect the message (no deferred render needed)
	assert.Contains(t, chat.Viewport.View(), "sync message",
		"AddMessage should synchronously update the viewport")
}

func TestAddUserMessage_SynchronousUpdate_BackwardCompatibility(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.AddUserMessage("user says hi")

	assert.False(t, chat.contentDirty,
		"AddUserMessage should not leave contentDirty=true")
	assert.Contains(t, chat.Viewport.View(), "user says hi",
		"AddUserMessage should synchronously update the viewport")
}

func TestAddThinkingChunk_SkipsEmptyChunks(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	msgCountBefore := len(chat.Messages)

	chat.AddThinkingChunk("   ")
	assert.False(t, chat.contentDirty,
		"whitespace-only thinking chunks should not mark content dirty")
	assert.Len(t, chat.Messages, msgCountBefore,
		"no new message should be added for empty thinking chunks")
}

// ===== Batched (dirty-flag) Append API Tests (edict 771) =====

func TestAppendStringMessage_SetsDirtyWithoutImmediateRender(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	baseline := chat.Viewport.View()

	chat.AppendStringMessage("batched system message")

	// Appended but NOT eagerly rendered — viewport stays stale.
	assert.True(t, chat.contentDirty, "AppendStringMessage should set contentDirty=true")
	assert.Len(t, chat.Messages, 1)
	assert.Equal(t, MessageTypeSystem, chat.Messages[0].Type)
	assert.Equal(t, baseline, chat.Viewport.View(),
		"AppendStringMessage should NOT immediately update the viewport")

	chat.FlushDirty()
	assert.Contains(t, chat.Viewport.View(), "batched system message",
		"viewport should reflect the message after FlushDirty")
}

func TestAppendUserMessage_SetsContentDirtyWithoutImmediateRender(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	baseline := chat.Viewport.View()

	chat.AppendUserMessage("batched user text")

	assert.True(t, chat.contentDirty, "AppendUserMessage should set contentDirty=true")
	assert.Len(t, chat.Messages, 1)
	assert.Equal(t, MessageTypeUser, chat.Messages[0].Type)
	assert.Equal(t, "batched user text", chat.Messages[0].Content)
	assert.Equal(t, baseline, chat.Viewport.View(),
		"AppendUserMessage should NOT immediately update the viewport")

	chat.FlushDirty()
	assert.Contains(t, chat.Viewport.View(), "batched user text",
		"viewport should reflect the message after FlushDirty")
}

func TestAppendToolCallMessage_SetsContentDirtyWithoutImmediateRender(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	baseline := chat.Viewport.View()

	chat.AppendToolCallMessage("tool call line")

	assert.True(t, chat.contentDirty, "AppendToolCallMessage should set contentDirty=true")
	assert.Len(t, chat.Messages, 1)
	assert.Equal(t, MessageTypeSystem, chat.Messages[0].Type)
	assert.Equal(t, baseline, chat.Viewport.View(),
		"AppendToolCallMessage should NOT immediately update the viewport")

	chat.FlushDirty()
	assert.Contains(t, chat.Viewport.View(), "tool call line",
		"viewport should reflect the tool call line after FlushDirty")
}

func TestAppendBatch_SetsDirtyOnceAndPreservesTypes(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	baseline := chat.Viewport.View()

	msgs := []ChatMessage{
		{Content: "user one", Type: MessageTypeUser},
		{Content: "ai response", Type: MessageTypeAISuccess},
		{Content: "thinking…", Type: MessageTypeThinking},
		{Content: "tool line", Type: MessageTypeSystem},
	}
	chat.AppendBatch(msgs)

	// All appended in one call, contentDirty set once.
	assert.True(t, chat.contentDirty, "AppendBatch should set contentDirty=true")
	assert.Len(t, chat.Messages, 4, "AppendBatch should append all messages in one call")
	assert.Equal(t, MessageTypeUser, chat.Messages[0].Type)
	assert.Equal(t, MessageTypeAISuccess, chat.Messages[1].Type)
	assert.Equal(t, MessageTypeThinking, chat.Messages[2].Type)
	assert.Equal(t, MessageTypeSystem, chat.Messages[3].Type)
	assert.Equal(t, "user one", chat.Messages[0].Content)
	assert.Equal(t, baseline, chat.Viewport.View(),
		"AppendBatch should NOT immediately update the viewport")

	chat.FlushDirty()
	assert.Contains(t, chat.Viewport.View(), "user one",
		"viewport should reflect the batch after FlushDirty")
	assert.Contains(t, chat.Viewport.View(), "ai response")
}

func TestAppendMethods_DoNotWeakenSynchronousContract(t *testing.T) {
	// The batched Append* methods must NOT alter the behaviour of the
	// existing synchronous AddMessage/AddUserMessage: those still update the
	// viewport eagerly and leave contentDirty=false.
	chat := NewChatComponent(80, 20, false)

	chat.AddMessage("sync system")
	assert.False(t, chat.contentDirty, "AddMessage must remain synchronous (contentDirty=false)")
	assert.Contains(t, chat.Viewport.View(), "sync system")

	chat.AddUserMessage("sync user")
	assert.False(t, chat.contentDirty, "AddUserMessage must remain synchronous (contentDirty=false)")
	assert.Contains(t, chat.Viewport.View(), "sync user")
}

// ===== Clear() Tests =====

func TestClear_ResetsMessagesAndState(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	chat.AddUserMessage("some content")
	chat.AddMessage("another message")
	chat.AutoScroll = false
	chat.UserScrolled = true
	chat.ScrollLocked = true

	chat.Clear()

	assert.Empty(t, chat.Messages, "Clear should empty Messages")
	assert.True(t, chat.AutoScroll, "Clear should reset AutoScroll to true")
	assert.False(t, chat.UserScrolled, "Clear should reset UserScrolled")
	assert.False(t, chat.ScrollLocked, "Clear should reset ScrollLocked")
	assert.Empty(t, chat.rawSessionHistory, "Clear should clear rawSessionHistory")
	assert.Empty(t, chat.toolCallMessageIndex, "Clear should clear toolCallMessageIndex")
}

func TestClear_SynchronouslyUpdatesViewport(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	chat.AddUserMessage("this should disappear after Clear")

	chat.Clear()

	// Clear() now calls UpdateContent(), so viewport should reflect the empty state
	assert.False(t, chat.contentDirty,
		"Clear should not leave contentDirty=true — it calls UpdateContent()")
	assert.False(t, strings.Contains(chat.Viewport.View(), "this should disappear after Clear"),
		"viewport should not contain old messages after Clear")
}

func TestClear_ViewportAtTop(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	// Add enough messages to scroll
	for i := 0; i < 50; i++ {
		chat.AddMessage("line " + string(rune('A'+i%26)))
	}
	chat.Viewport.GotoBottom()

	chat.Clear()

	assert.True(t, chat.Viewport.AtTop(),
		"Clear should scroll viewport to top via GotoTop")
}

func TestClear_AllowsSubsequentMessages(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	chat.AddUserMessage("before clear")
	chat.Clear()
	chat.AddUserMessage("after clear")

	assert.Len(t, chat.Messages, 1, "should have exactly one message after Clear + AddUserMessage")
	assert.Equal(t, "after clear", chat.Messages[0].Content)
	assert.Contains(t, chat.Viewport.View(), "after clear",
		"viewport should show new messages after Clear")
}

// ===== Original Tests =====

func TestChatComponent_StartBlock(t *testing.T) {
	t.Run("starts block with height limit", func(t *testing.T) {
		chat := NewChatComponent(80, 20, false)
		// Start with one message
		chat.AddMessage("header message")

		// Start a block with height limit of 5
		// Block records len(messages)-1 = 0
		chat.StartBlock(5)

		assert.Len(t, chat.blockLines, 1)
		assert.Equal(t, 0, chat.blockLines[0][0]) // Starting line index
		assert.Equal(t, 5, chat.blockLines[0][1]) // Height limit
	})

	t.Run("starts block with unlimited height (0)", func(t *testing.T) {
		chat := NewChatComponent(80, 20, false)
		chat.AddMessage("first")

		// Start an unlimited block
		chat.StartBlock(0)

		assert.Len(t, chat.blockLines, 1)
		assert.Equal(t, 0, chat.blockLines[0][0])
		assert.Equal(t, 0, chat.blockLines[0][1]) // Unlimited
	})

	t.Run("multiple blocks with different heights", func(t *testing.T) {
		chat := NewChatComponent(80, 20, false)

		// First block: after 2 messages, block starts at index 1
		chat.AddMessage("block1-msg1")
		chat.AddMessage("block1-msg2")
		chat.StartBlock(3)

		// Second block: after 4 total messages, block starts at index 3
		chat.AddMessage("block2-msg1")
		chat.AddMessage("block2-msg2")
		chat.StartBlock(5)

		assert.Len(t, chat.blockLines, 2)
		// First block starts after 2 messages (at index 1)
		assert.Equal(t, 1, chat.blockLines[0][0])
		assert.Equal(t, 3, chat.blockLines[0][1])
		// Second block starts after 4 messages (at index 3)
		assert.Equal(t, 3, chat.blockLines[1][0])
		assert.Equal(t, 5, chat.blockLines[1][1])
	})

	t.Run("start block on empty chat", func(t *testing.T) {
		chat := NewChatComponent(80, 20, false)
		// No messages added yet
		chat.StartBlock(10)

		assert.Len(t, chat.blockLines, 1)
		assert.Equal(t, -1, chat.blockLines[0][0]) // No messages yet, so -1
		assert.Equal(t, 10, chat.blockLines[0][1])
	})
}

// ===== Tool Call Handler Tests (edict 780) =====
//
// These tests verify that the HandleToolCall* methods use a debounced
// contentDirty flag instead of forcing synchronous re-renders. The TUI's
// chatRenderTickMsg debounce flushes the dirty content at 50ms intervals.

func TestHandleToolCallScheduled_SetsContentDirtyAndRegistersIndex(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	baseline := chat.Viewport.View()

	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID:    "tc-1",
		ToolName:  "read_file",
		Formatted: "read_file: test.go",
	})

	// Must mark dirty (deferred render), NOT update content synchronously
	assert.True(t, chat.contentDirty,
		"HandleToolCallScheduled should set contentDirty=true (deferred render)")
	assert.Len(t, chat.Messages, 1,
		"Scheduled tool call should append exactly one message")
	assert.Equal(t, glyphToolScheduled.fancy+"read_file: test.go", chat.Messages[0].Content,
		"Scheduled message content should include the 📋 prefix")

	// Viewport must be stale (not yet rendered)
	assert.Equal(t, baseline, chat.Viewport.View(),
		"Scheduled tool call should NOT immediately update the viewport")

	// Index should be registered for subsequent handlers
	idx, exists := chat.GetToolCallMessageIndex("tc-1")
	assert.True(t, exists, "tool call index should be registered")
	assert.Equal(t, 0, idx, "index should point to the first message")

	// After FlushDirty, viewport reflects the scheduled tool call
	chat.FlushDirty()
	assert.Contains(t, chat.Viewport.View(), "read_file: test.go",
		"viewport should show the scheduled tool call after FlushDirty")
}

func TestHandleToolCallExecuting_UpdatesExistingAndMarksDirty(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	// Seed with a scheduled message
	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "tc-2", ToolName: "write_file", Formatted: "write_file: x.go",
	})
	// Reset contentDirty so we can verify the executing handler marks it again
	chat.FlushDirty()
	assert.False(t, chat.contentDirty, "precondition: contentDirty should be false after flush")

	// Sent executing message for the same call
	chat.HandleToolCallExecuting(runners.ToolCallExecutingMsg{
		CallID: "tc-2", ToolName: "write_file", Input: "x.go", Formatted: "write_file: running",
	})

	assert.True(t, chat.contentDirty, "executing should set contentDirty=true")
	assert.Len(t, chat.Messages, 1, "executing should update existing message, not append a new one")
	assert.Equal(t, glyphToolExecuting.fancy+"write_file: running", chat.Messages[0].Content,
		"executing should replace message content with the ⚙️-prefixed format")
}

func TestHandleToolCallExecuting_FallbackWhenNoIndex(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	baseline := chat.Viewport.View()

	// No toolCallMessageIndex set for tc-99 → falls back to append
	chat.HandleToolCallExecuting(runners.ToolCallExecutingMsg{
		CallID: "tc-99", ToolName: "unknown", Formatted: "unknown: noindex",
	})

	assert.True(t, chat.contentDirty, "fallback should use AppendToolCallMessage → dirty")
	assert.Len(t, chat.Messages, 1, "fallback should append a new message")
	assert.Equal(t, glyphToolExecuting.fancy+"unknown: noindex", chat.Messages[0].Content)
	assert.Equal(t, baseline, chat.Viewport.View(),
		"fallback should NOT synchronously update the viewport")
}

func TestHandleToolCallSuccess_UpdatesAndClearsIndex(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	// Build with a scheduled message first
	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "tc-3", ToolName: "grep", Formatted: "grep: foo",
	})
	chat.UpdateContent() // clear dirty flag from scheduled

	// Success with same CallID
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-3", ToolName: "grep", Input: "foo", Result: "match",
		Formatted: "grep: match",
	})

	assert.True(t, chat.contentDirty, "success should set contentDirty=true")
	assert.Len(t, chat.Messages, 1, "success should update existing message, not append")
	assert.Equal(t, checkPrefix.fancy+" grep: match", chat.Messages[0].Content,
		"success should add the check prefix to the formatted content")

	// Index mapping must be cleaned up on success
	_, exists := chat.GetToolCallMessageIndex("tc-3")
	assert.False(t, exists, "tool call index should be removed after success")
}

func TestHandleToolCallSuccess_FallbackWhenNoIndex(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-unknown", ToolName: "shell", Result: "ok", Formatted: "shell: ok",
	})

	assert.True(t, chat.contentDirty, "fallback success should mark contentDirty=true")
	assert.Len(t, chat.Messages, 1, "fallback should append a new message")
	assert.Equal(t, checkPrefix.fancy+" shell: ok", chat.Messages[0].Content)
}

// TestHandleToolCallSuccess_MarkdownTableEnvelope verifies the generic
// markdown_table opt-in: an envelope result is rendered as a table sized
// within the component width, and the tool-agnostic path needs no tool check.
func TestHandleToolCallSuccess_MarkdownTableEnvelope(t *testing.T) {
	envelope := `{"format":"markdown_table","title":"Heaven Ledger",` +
		`"columns":["id","edict_id","event_type","created_at","detail"],` +
		`"rows":[["1","5","ritual_started","2026-10-11T10:00:00Z","swift-strike"],` +
		`["2","5","step_started","2026-10-11T10:00:01Z","forge"]]}`

	chat := NewChatComponent(80, 20, true)
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-table", ToolName: "tian_ledger",
		Result: envelope, Formatted: "Found 2 events",
	})

	content := chat.Messages[0].Content
	assert.Contains(t, content, "Heaven Ledger", "title must be rendered")
	assert.Contains(t, content, "ritual_started", "row cells must be rendered")
	assert.Contains(t, content, "2026-10-11T10:00:00Z", "row cells must be rendered")
	assert.Contains(t, content, "forge", "row cells must be rendered")
	assert.NotContains(t, content, "Found 2 events",
		"the formatted summary must be overridden by the table")

	for _, line := range strings.Split(content, "\n") {
		assert.LessOrEqual(t, lipgloss.Width(line), chat.Width,
			"rendered table width must not exceed the component width")
	}
}

// TestHandleToolCallSuccess_MarkdownTableNarrowWidth verifies the table keeps
// fitting (by truncating cells) when the component is narrower than the
// natural table width.
func TestHandleToolCallSuccess_MarkdownTableNarrowWidth(t *testing.T) {
	envelope := `{"format":"markdown_table","title":"Heaven Ledger",` +
		`"columns":["id","edict_id","event_type","created_at","detail"],` +
		`"rows":[["1","5","ritual_started","2026-10-11T10:00:00Z","swift-strike"]]}`

	chat := NewChatComponent(50, 20, true)
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-narrow", ToolName: "tian_ledger",
		Result: envelope, Formatted: "Found 1 events",
	})

	content := chat.Messages[0].Content
	assert.Contains(t, content, "Heaven Ledger")
	for _, line := range strings.Split(content, "\n") {
		assert.LessOrEqual(t, lipgloss.Width(line), chat.Width,
			"narrow table width must not exceed the component width")
	}
}

// TestHandleToolCallSuccess_NonEnvelopeUsesFormatted guards that an ordinary
// result (or an envelope with an unknown format) keeps the old path.
func TestHandleToolCallSuccess_NonEnvelopeUsesFormatted(t *testing.T) {
	cases := map[string]string{
		"plain":          `not json at all`,
		"bare array":     `[{"id":1,"event_type":"x"}]`,
		"wrong format":   `{"format":"plain_text","title":"T","columns":["a"],"rows":[["1"]]}`,
		"missing cols":   `{"format":"markdown_table","title":"T","rows":[["1"]]}`,
		"unrelated obj":  `{"foo":"bar"}`,
		"empty markdown": `{"format":"markdown"}`,
	}
	for name, result := range cases {
		t.Run(name, func(t *testing.T) {
			chat := NewChatComponent(80, 20, true)
			chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
				CallID: "tc-" + name, ToolName: "some_tool",
				Result: result, Formatted: "tool: summary",
			})
			assert.Equal(t, checkPrefix.fancy+" tool: summary", chat.Messages[0].Content,
				"non-envelope results must fall back to the Formatted line")
			assert.Equal(t, MessageTypeSystem, chat.Messages[0].Type,
				"non-envelope results keep MessageTypeSystem")
		})
	}
}

// TestHandleToolCallSuccess_MarkdownEnvelope verifies the generic markdown
// opt-in: an envelope's content is retained raw and rendered through the shared
// renderer, overriding the tool's Formatted step name.
func TestHandleToolCallSuccess_MarkdownEnvelope(t *testing.T) {
	envelope := `{"format":"markdown","content":"# Title\n\nbody"}`
	md, ok := markdownEnvelopeContent(envelope)
	assert.True(t, ok, "a markdown envelope must be recognized")
	assert.Equal(t, "# Title\n\nbody", md, "raw markdown must be returned verbatim")

	chat := NewChatComponent(80, 20, true)
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-md", ToolName: "edict",
		Result: envelope, Formatted: "the edict details",
	})

	assert.Equal(t, "# Title\n\nbody", chat.Messages[0].Content,
		"the raw markdown must be retained as Content")
	assert.Equal(t, MessageTypeMarkdown, chat.Messages[0].Type,
		"a markdown envelope must yield MessageTypeMarkdown")

	rendered := chat.Messages[0].Content
	chat.UpdateContent()
	rendered = chat.Viewport.View()
	assert.Contains(t, rendered, "Title", "the markdown title must be rendered")
	assert.Contains(t, rendered, "body", "the markdown body must be rendered")
	assert.NotContains(t, rendered, "the edict details",
		"the Formatted step name must be overridden by the markdown block")
}

// TestHandleToolCallSuccess_MarkdownEnvelopeReflowsOnResize pins the edict's
// width-sizing invariant for the markdown reply: the block is re-rendered from
// its raw Content at the live component width, so a narrow component re-wraps
// it rather than clipping it.
func TestHandleToolCallSuccess_MarkdownEnvelopeReflowsOnResize(t *testing.T) {
	long := strings.Repeat("word ", 40)
	envelope := `{"format":"markdown","content":"` + strings.TrimSpace(long) + `"}`

	chat := NewChatComponent(30, 20, true)
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-md-narrow", ToolName: "edict",
		Result: envelope, Formatted: "the edict details",
	})
	chat.UpdateContent()

	for _, line := range strings.Split(chat.Viewport.View(), "\n") {
		assert.LessOrEqual(t, lipgloss.Width(line), chat.Width,
			"narrow markdown block must not exceed the component width")
	}
	assert.Contains(t, chat.Messages[0].Content, "word word",
		"the raw Content must stay unwrapped so it can reflow")
}

// TestHandleToolCallSuccess_MarkdownEnvelopeUpdatesInPlace covers the branch
// where a scheduled tool call is updated in place with a markdown envelope:
// the message must flip to MessageTypeMarkdown, keep the raw markdown as
// Content (so it re-renders at the live width), and not append a duplicate.
func TestHandleToolCallSuccess_MarkdownEnvelopeUpdatesInPlace(t *testing.T) {
	envelope := `{"format":"markdown","content":"# Title\n\nbody"}`

	chat := NewChatComponent(80, 20, true)
	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "tc-md-upd", ToolName: "edict", Formatted: "the edict details",
	})
	chat.UpdateContent()
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-md-upd", ToolName: "edict",
		Result: envelope, Formatted: "the edict details",
	})

	assert.Len(t, chat.Messages, 1, "update-in-place must not append a new message")
	assert.Equal(t, MessageTypeMarkdown, chat.Messages[0].Type,
		"the updated message must flip to MessageTypeMarkdown")
	assert.Equal(t, "# Title\n\nbody", chat.Messages[0].Content,
		"the raw markdown must be retained as Content")

	chat.UpdateContent()
	assert.Contains(t, chat.Viewport.View(), "Title", "the markdown title must be rendered")
	assert.NotContains(t, chat.Viewport.View(), "the edict details",
		"the Formatted step name must be overridden on the update path too")
}

// TestHandleToolCallSuccess_MalformedEnvelopeFallsBack ensures malformed JSON
// degrades gracefully rather than panicking or dropping the result.
func TestHandleToolCallSuccess_MalformedEnvelopeFallsBack(t *testing.T) {
	chat := NewChatComponent(80, 20, true)
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-bad", ToolName: "tian_ledger",
		Result: `{"format":"markdown_table","columns":["a",`, Formatted: "Found events",
	})
	assert.Equal(t, checkPrefix.fancy+" Found events", chat.Messages[0].Content)
}

// TestHandleToolCallSuccess_MarkdownTableTooNarrowFallsBack covers the
// degrade path the edict requires when the component cannot hold even a
// minimal table: the caller must fall back to the plain Formatted line rather
// than emit a broken table.
func TestHandleToolCallSuccess_MarkdownTableTooNarrowFallsBack(t *testing.T) {
	envelope := `{"format":"markdown_table","title":"Heaven Ledger",` +
		`"columns":["id","edict_id","event_type","created_at","detail"],` +
		`"rows":[["1","5","ritual_started","2026-10-11T10:00:00Z","swift-strike"]]}`

	chat := NewChatComponent(10, 20, true)
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-too-narrow", ToolName: "tian_ledger",
		Result: envelope, Formatted: "Found 1 events",
	})
	assert.Equal(t, checkPrefix.fancy+" Found 1 events", chat.Messages[0].Content,
		"a component too narrow for a minimal table must fall back to Formatted")
}

// TestHandleToolCallSuccess_MarkdownTableEscapesPipes covers the cell-escaping
// the edict requires so that a pipe inside a cell cannot open a phantom column
// or push the row past the component width.
func TestHandleToolCallSuccess_MarkdownTableEscapesPipes(t *testing.T) {
	envelope := `{"format":"markdown_table","title":"T",` +
		`"columns":["a","b"],"rows":[["x|y","z"],["p q","r|s"]]}`

	chat := NewChatComponent(40, 20, true)
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-pipe", ToolName: "some_tool",
		Result: envelope, Formatted: "F",
	})
	content := chat.Messages[0].Content
	for _, line := range strings.Split(content, "\n") {
		assert.LessOrEqual(t, lipgloss.Width(line), chat.Width,
			"an escaped pipe must not push a row past the component width")
	}
	assert.Contains(t, content, "x|y", "cell content must survive escaping")
	assert.Contains(t, content, "r|s", "cell content must survive escaping")
}

// TestHandleToolCallSuccess_MarkdownTableReflowsOnResize pins the edict's
// width-sizing invariant: "rendered table width ≤ component width, and it
// re-lays-out on resize". The table is built from the live component width, so
// growing must reveal previously truncated cells and shrinking must produce a
// single-row header (not a word-wrapped fragment of the old layout).
func TestHandleToolCallSuccess_MarkdownTableReflowsOnResize(t *testing.T) {
	envelope := `{"format":"markdown_table","title":"Heaven Ledger",` +
		`"columns":["id","edict_id","event_type","created_at","detail"],` +
		`"rows":[["1","5","ritual_started","2026-10-11T10:00:00Z","swift-strike"]]}`

	chat := NewChatComponent(50, 20, true)
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-resize", ToolName: "tian_ledger",
		Result: envelope, Formatted: "Found 1 events",
	})

	// Grow: the wider component must re-lay-out the table, so no cell is still
	// truncated from the narrow render.
	chat.SetSize(120, 20)
	content := chat.Messages[0].Content
	assert.NotContains(t, content, "…",
		"growing the component must re-lay-out the table, not keep narrow truncation")
	assert.Contains(t, content, "edict_id", "header must be whole after growing")
	assert.Contains(t, content, "created_at", "header must be whole after growing")

	// Shrink: the table must re-lay-out to the new width — one header row, one
	// separator, one data row — while still fitting the component.
	chat.SetSize(60, 20)
	content = chat.Messages[0].Content
	tableLines := 0
	for _, line := range strings.Split(content, "\n") {
		assert.LessOrEqual(t, lipgloss.Width(line), chat.Width,
			"re-laid-out table must not exceed the component width")
		if strings.Contains(line, "|") {
			tableLines++
		}
	}
	assert.Equal(t, 3, tableLines,
		"shrinking must re-lay-out to header + separator + one row, got wrapped fragments")
}

// TestHandleToolCallSuccess_MarkdownTableReflowsOnUpdatePath covers the branch
// where a scheduled message is updated in place: the table must still be
// retained on the message so it re-lays-out on resize.
func TestHandleToolCallSuccess_MarkdownTableReflowsOnUpdatePath(t *testing.T) {
	envelope := `{"format":"markdown_table","title":"Heaven Ledger",` +
		`"columns":["id","edict_id","event_type","created_at","detail"],` +
		`"rows":[["1","5","ritual_started","2026-10-11T10:00:00Z","swift-strike"]]}`

	chat := NewChatComponent(50, 20, true)
	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "tc-upd", ToolName: "tian_ledger", Formatted: "scheduled",
	})
	chat.UpdateContent()
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-upd", ToolName: "tian_ledger",
		Result: envelope, Formatted: "Found 1 events",
	})
	assert.Len(t, chat.Messages, 1, "update-in-place must not append a new message")
	assert.NotNil(t, chat.Messages[0].Table, "in-place update must retain the envelope")

	chat.SetSize(120, 20)
	assert.NotContains(t, chat.Messages[0].Content, "…",
		"growing must re-lay-out the table on the update path too")
	assert.Contains(t, chat.Messages[0].Content, "created_at",
		"header must be whole after growing")
}

// TestHandleToolCallSuccess_MarkdownTableWideGlyphWidth pins the §3 invariant
// for the ledger's real data: `detail` is derived from the event payload's
// `intent` (see tianEventDetail), which routinely carries wide glyphs — CJK and
// emoji are present in ~10% of this court's edict intents. A cell's width must
// be measured in display columns, not runes, or a 2-column glyph overruns the
// component and the separator wraps, corrupting the table.
func TestHandleToolCallSuccess_MarkdownTableWideGlyphWidth(t *testing.T) {
	// 17 CJK glyphs = 34 display columns but only 17 runes.
	envelope := `{"format":"markdown_table","title":"Heaven Ledger",` +
		`"columns":["id","edict_id","event_type","created_at","detail"],` +
		`"rows":[["26","26","edict_created","2026-10-14T11:40:32Z","三界正名与封印链天书台宽度自适应"]]}`

	chat := NewChatComponent(80, 20, true)
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-cjk", ToolName: "tian_ledger",
		Result: envelope, Formatted: "Found 1 events",
	})
	chat.UpdateContent()

	for _, line := range strings.Split(chat.Messages[0].Content, "\n") {
		assert.LessOrEqual(t, lipgloss.Width(line), chat.Width,
			"a wide-glyph cell must not push the rendered table past the component width")
	}
}

func TestHandleToolCallError_UpdatesAndClearsIndex(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "tc-4", ToolName: "shell", Formatted: "shell: run",
	})
	chat.UpdateContent() // clear scheduled dirty

	chat.HandleToolCallError(runners.ToolCallErrorMsg{
		CallID: "tc-4", ToolName: "shell", Error: "boom", Formatted: "shell: boom",
	})

	assert.True(t, chat.contentDirty, "error should set contentDirty=true")
	assert.Len(t, chat.Messages, 1, "error should update existing message, not append")
	assert.Contains(t, chat.Messages[0].Content, "shell: boom",
		"error message should include the formatted content")
	assert.Contains(t, chat.Messages[0].Content, glyphToolError.fancy,
		"error message should have a warning icon")

	_, exists := chat.GetToolCallMessageIndex("tc-4")
	assert.False(t, exists, "tool call index should be removed after error")
}

func TestHandleToolCallError_UserDeniedUsesBlockedIcon(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.HandleToolCallError(runners.ToolCallErrorMsg{
		CallID: "tc-deny", ToolName: "shell",
		Error:     "command denied by user",
		Formatted: "shell: denied",
	})

	assert.Contains(t, chat.Messages[0].Content, glyphToolDenied.fancy,
		"user-denied errors should use the ⛔ blocker icon")
	assert.True(t, chat.contentDirty, "denied error should mark content dirty")
}

func TestHandleToolCallError_RendersTheStatedReason(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "tc-reason", ToolName: "run_shell_command", Formatted: "run this",
	})

	// A reason the formatted call does not already carry must reach the frame:
	// the Ruler cannot act on an error he cannot read.
	chat.HandleToolCallError(runners.ToolCallErrorMsg{
		CallID:    "tc-reason",
		ToolName:  "run_shell_command",
		Formatted: "run this",
		Error:     "request ruler intent approval",
	})

	assert.Contains(t, chat.Messages[0].Content, glyphToolError.fancy)
	assert.Contains(t, chat.Messages[0].Content, "request ruler intent approval",
		"the stated error must be rendered, not discarded")

	// A reason the formatted call already carries is not duplicated.
	chat.HandleToolCallError(runners.ToolCallErrorMsg{
		CallID:    "tc-dup",
		ToolName:  "shell",
		Formatted: "shell: boom",
		Error:     "boom",
	})
	assert.Equal(t, glyphToolError.fancy+" shell: boom", chat.Messages[len(chat.Messages)-1].Content,
		"an error already in the formatted line must not be appended twice")
}

// TestHandleRulerRevision_SettlesTheScheduledCall pins the frame half of a
// Ruler revision: the 📋 scheduled call becomes the ✎ notice, with no error
// icon and no leftover index to settle later.
func TestHandleRulerRevision_SettlesTheScheduledCall(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "tc-rev", ToolName: "request_ruler_intent_approval",
		Formatted: "request ruler intent approval",
	})

	chat.HandleRulerRevision(court.RulerRevisionMsg{
		CallID:  "tc-rev",
		Message: "Ruler revised the intent — saved (21,386 bytes), back with the Chancellor",
	})

	assert.Len(t, chat.Messages, 1, "the revision settles the scheduled line, it does not add one")
	assert.Equal(t,
		glyphRevision.fancy+" Ruler revised the intent — saved (21,386 bytes), back with the Chancellor",
		chat.Messages[0].Content)
	_, exists := chat.GetToolCallMessageIndex("tc-rev")
	assert.False(t, exists, "the scheduled call is settled, not left dangling")
}

// TestHandleToolCallError_BoundsTheReasonForAnElidedGiven pins the PROPERTY the
// failed-given path depends on: the renderer bounds the reason it appends, so a
// stated error carrying the whole given cannot undo the deliberate elision of
// the chat line. The fields stay full; only the rendered line is bounded.
func TestHandleToolCallError_BoundsTheReasonForAnElidedGiven(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	// The exact shape court/ritual.go produces for a failed `given`: an elided
	// line plus a reason naming the raw text in full.
	raw := "!echo " + strings.Repeat("x", 300)
	chat.HandleToolCallError(runners.ToolCallErrorMsg{
		CallID:    "tc-given",
		ToolName:  "echo",
		Formatted: raw[:57] + "...",
		Input:     raw,
		Error:     `given "` + raw + `" failed: boom`,
	})

	require.Len(t, chat.Messages, 1)
	rendered := chat.Messages[0].Content
	// Unbounded, the append would be ~400 bytes (the whole given twice). The
	// rendered line must stay well under that.
	if len(rendered) >= len(raw) {
		t.Errorf("the rendered line must not carry the raw given in full (%d bytes): %q",
			len(rendered), rendered)
	}
	// The bound is exactly reasonChatLimit runes for the appended reason, on
	// top of the icon, the elided form and the separator.
	limit := utf8.RuneCountInString(glyphToolError.fancy+" ") + 60 + len(": ") + reasonChatLimit
	if got := utf8.RuneCountInString(rendered); got > limit {
		t.Errorf("the rendered line must stay bounded (<=%d runes), got %d", limit, got)
	}
	// The cause at the tail survives truncation, so the line still says why.
	assert.Contains(t, rendered, "boom",
		"a bounded reason must keep its tail, where the cause lives")
}

func TestHandleToolCallAborted_UpdatesAndClearsIndex(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "tc-5", ToolName: "shell", Formatted: "shell: run",
	})
	chat.UpdateContent()

	chat.HandleToolCallAborted(runners.ToolCallAbortedMsg{
		CallID: "tc-5", ToolName: "shell", Reason: "restart", Formatted: "shell: aborted",
	})

	assert.True(t, chat.contentDirty, "aborted should set contentDirty=true")
	assert.Len(t, chat.Messages, 1, "aborted should update existing message, not append")
	assert.Contains(t, chat.Messages[0].Content, glyphToolAborted.fancy+"shell: aborted",
		"aborted message should have the 🚫 icon and formatted content")

	_, exists := chat.GetToolCallMessageIndex("tc-5")
	assert.False(t, exists, "tool call index should be removed after abort")
}

func TestHandleToolCallFallbacks_AllUseAppendToolCallMsg(t *testing.T) {
	// When no toolCallMessageIndex is found, all handlers should fall back to
	// AppendingToolCallMessage (deferred render) rather than AddMessage (sync render).
	chat := NewChatComponent(80, 20, false)
	baseline := chat.Viewport.View()

	// No index set → fallback append
	chat.HandleToolCallAborted(runners.ToolCallAbortedMsg{
		CallID: "x", ToolName: "tool", Reason: "r", Formatted: "tool: aborted",
	})

	assert.True(t, chat.contentDirty, "fallback must mark contentDirty")
	assert.Len(t, chat.Messages, 1)
	assert.Equal(t, baseline, chat.Viewport.View(),
		"deferred rendering must NOT synchronously update viewport")

	chat.FlushDirty()
	assert.Contains(t, chat.Viewport.View(), "tool: aborted",
		"viewport should reflect the appended message after flush")
}

// TestToolCallHandlers_ConsistentDirtyStateAfterFlush verifies that after
// FlushDirty (simulating the debounce tick), contentDirty is cleared and the
// viewport is up to date.
func TestToolCallHandlers_ConsistentDirtyStateAfterFlush(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "tc-6", ToolName: "shell", Formatted: "shell: run",
	})
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-6", ToolName: "shell", Result: "ok", Formatted: "shell: ok",
	})

	assert.True(t, chat.contentDirty, "after handlers, contentDirty should be true")

	chat.FlushDirty()
	assert.False(t, chat.contentDirty, "after flush, contentDirty should be false")
	assert.Contains(t, chat.Viewport.View(), "shell: ok",
		"viewport should show the final tool call result")
}

// ===== Ling output attribution tests =====

// TestAddAIChunkOwned_KeepsConcurrentLingsSeparate verifies the core
// attribution property: chunks from different lings never merge into one
// anonymous block, so a reader can tell which ling produced which text.
func TestAddAIChunkOwned_KeepsConcurrentLingsSeparate(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.AddAIChunkOwned("forge ", "ling-a", "forge")
	chat.AddAIChunkOwned("work", "ling-a", "forge")
	chat.AddAIChunkOwned("judge ", "ling-b", "judge")
	chat.AddAIChunkOwned("verdict", "ling-b", "judge")
	chat.AddAIChunkOwned(" done", "ling-a", "forge")

	assert.Len(t, chat.Messages, 3, "owner change must start a new block")
	assert.Equal(t, "forge work", chat.Messages[0].Content)
	assert.Equal(t, "ling-a", chat.Messages[0].Owner)
	assert.Equal(t, "forge", chat.Messages[0].OwnerMinister)
	assert.Equal(t, "judge verdict", chat.Messages[1].Content)
	assert.Equal(t, "ling-b", chat.Messages[1].Owner)
	assert.Equal(t, " done", chat.Messages[2].Content)
	assert.Equal(t, "ling-a", chat.Messages[2].Owner)
}

// TestAddAIChunkOwned_EmptyOwnerIsUnchanged locks backwards compatibility:
// an unattributed chunk renders and accumulates exactly like AddAIChunk.
func TestAddAIChunkOwned_EmptyOwnerIsUnchanged(t *testing.T) {
	owned := NewChatComponent(80, 20, false)
	plain := NewChatComponent(80, 20, false)

	owned.AddAIChunkOwned("hello ", "", "")
	owned.AddAIChunkOwned("world", "", "")
	plain.AddAIChunk("hello ")
	plain.AddAIChunk("world")

	assert.Len(t, owned.Messages, 1)
	assert.Equal(t, plain.Messages[0].Content, owned.Messages[0].Content)
	assert.Empty(t, owned.Messages[0].Owner)
	owned.UpdateContent()
	plain.UpdateContent()
	assert.Equal(t, plain.Viewport.View(), owned.Viewport.View(),
		"unattributed output must render identically to before")
}

// TestRenderSystemMessage_LingPrefixOnlyWhenAttributed verifies the visible
// token: attributed blocks are labelled with compact per-tab ordinals ([L1],
// [L2], ...); unattributed blocks carry no prefix at all.
func TestRenderSystemMessage_LingPrefixOnlyWhenAttributed(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	attributed := chat.renderSystemMessage("text", MessageTypeAI, "ling-a")
	assert.Contains(t, attributed, "[L1] ")

	unattributed := chat.renderSystemMessage("text", MessageTypeAI, "")
	assert.NotContains(t, unattributed, "[")
}

// TestRenderSystemMessage_SingleOwnerShowsOrdinalPrefix verifies that even a
// single-ling run displays [L1] on its prose and thinking blocks, while
// unowned (Owner == "") messages remain byte-for-byte unprefixed.
func TestRenderSystemMessage_SingleOwnerShowsOrdinalPrefix(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	chat.AddAIChunkOwned("solo answer", "ling-solo", "forge")
	chat.AddThinkingChunkOwned("solo reasoning", "ling-solo", "forge")

	require.True(t, chat.HasAttributedMessages(), "the ling is attributed on the wire")
	chat.UpdateContent()

	view := chat.Viewport.View()
	assert.Contains(t, view, "[L1] ", "a single ling still shows its compact ordinal prefix")
	assert.Contains(t, view, "solo answer")
	assert.Contains(t, view, "solo reasoning")

	// A second owner receives L2 while the first keeps L1.
	chat.AddAIChunkOwned("second answer", "ling-two", "judge")
	chat.UpdateContent()
	view = chat.Viewport.View()
	assert.Contains(t, view, "[L1] ")
	assert.Contains(t, view, "[L2] ")

	// Block splitting itself is unconditional, even for one owner.
	assert.Len(t, chat.Messages, 3, "per-owner blocks are always separate")
}

// TestFinalizeLingAIMessages_SingleOwnerChannelWide pins the behaviour delta of
// unconditional attribution: a single-ling tab takes the attributed
// channel-wide finalize path (FinalizeLingAIMessages("")) rather than
// FinalizeLastAIMessage. Both end with the block complete and no owner left
// streaming-looking, which is what the TUI's StreamCompleteMsg path relies on.
func TestFinalizeLingAIMessages_SingleOwnerChannelWide(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	chat.AddAIChunkOwned("only answer", "ling-solo", "forge")

	require.True(t, chat.HasAttributedMessages(),
		"a single-ling tab is attributed, so the TUI takes the attributed path")
	assert.False(t, chat.FinalizeLingAIMessages(""))

	require.Len(t, chat.Messages, 1)
	assert.Equal(t, MessageTypeAISuccess, chat.Messages[0].Type,
		"the sole block is finalized exactly as FinalizeLastAIMessage would")
	assert.Equal(t, "only answer", chat.Messages[0].Content)
	assert.Equal(t, "ling-solo", chat.Messages[0].Owner)
}

// TestFinalizeLingAIMessages_OnlyFinalizesThatLing verifies that one ling's
// completion leaves the other concurrent lings' blocks still streaming, and
// that a channel-wide finalize clears whatever remains.
func TestFinalizeLingAIMessages_OnlyFinalizesThatLing(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.AddAIChunkOwned("a", "ling-a", "forge")
	chat.AddAIChunkOwned("b", "ling-b", "forge")
	require.True(t, chat.HasAttributedMessages())

	assert.False(t, chat.FinalizeLingAIMessages("ling-a"))
	assert.Equal(t, MessageTypeAISuccess, chat.Messages[0].Type)
	assert.Equal(t, MessageTypeAI, chat.Messages[1].Type,
		"another ling's block must stay streaming")

	assert.False(t, chat.FinalizeLingAIMessages(""))
	assert.Equal(t, MessageTypeAISuccess, chat.Messages[1].Type)
}

// TestAddThinkingChunkOwned_KeepsConcurrentLingsSeparate covers the reasoning
// half of attribution: thinking chunks of two lings sharing one tab must not
// merge, and each block must be labelled with its compact per-tab ordinal
// ("[L1]", "[L2]"). Without this a reader sees one long "💭" block and cannot
// tell who reasoned.
func TestAddThinkingChunkOwned_KeepsConcurrentLingsSeparate(t *testing.T) {
	chat := NewChatComponent(80, 20, false)

	chat.AddThinkingChunkOwned("weighing ", "ling-a", "forge")
	chat.AddThinkingChunkOwned("evidence", "ling-a", "forge")
	chat.AddThinkingChunkOwned("judging ", "ling-b", "judge")
	chat.AddThinkingChunkOwned("slowly", "ling-b", "judge")

	require.Len(t, chat.Messages, 2, "owner change must start a new thinking block")
	assert.Equal(t, "weighing evidence", chat.Messages[0].Content)
	assert.Equal(t, "ling-a", chat.Messages[0].Owner)
	assert.Equal(t, "forge", chat.Messages[0].OwnerMinister)
	assert.Equal(t, MessageTypeThinking, chat.Messages[1].Type)
	assert.Equal(t, "judging slowly", chat.Messages[1].Content)

	chat.UpdateContent()
	view := chat.Viewport.View()
	assert.Contains(t, view, "[L1] "+thinkingPrefix.fancy+"weighing evidence", "attributed reasoning must be labelled")
	assert.Contains(t, view, "[L2] "+thinkingPrefix.fancy+"judging slowly")
}

// TestAddThinkingChunkOwned_EmptyOwnerAndBlankChunk locks the two delegating
// branches: a ritual step (no owner) must render exactly like AddThinkingChunk,
// and a blank chunk is dropped before any block is created.
func TestAddThinkingChunkOwned_EmptyOwnerAndBlankChunk(t *testing.T) {
	owned := NewChatComponent(80, 20, false)
	plain := NewChatComponent(80, 20, false)

	owned.AddThinkingChunkOwned("pondering", "", "")
	plain.AddThinkingChunk("pondering")
	owned.AddThinkingChunkOwned("   ", "ling-a", "forge")

	require.Len(t, owned.Messages, 1, "blank reasoning must not open a block")
	assert.Empty(t, owned.Messages[0].Owner)
	owned.UpdateContent()
	plain.UpdateContent()
	assert.Equal(t, plain.Viewport.View(), owned.Viewport.View(),
		"unattributed reasoning must render exactly as before")
}

// TestFinalizeLastAIMessage_FailureToken pins the success/failure split that the
// finalize refactor now shares between the last-message and per-ling paths: a
// block prefixed with the failure token must become an AI failure block with
// the token stripped, and no other block may be touched.
func TestFinalizeLastAIMessage_FailureToken(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	chat.AddAIChunk(failureToken + " the tool failed")

	require.True(t, chat.FinalizeLastAIMessage(), "failure token marks the block as failed")
	assert.Equal(t, MessageTypeAIFailure, chat.Messages[0].Type)
	assert.Equal(t, "the tool failed", chat.Messages[0].Content,
		"the failure token must not leak into the rendered text")
}

// TestFinalizeLingAIMessages_FailureToken verifies the per-ling path keeps the
// same failure semantics as the channel-wide path, and that only the named
// ling's block is finalized.
func TestFinalizeLingAIMessages_FailureToken(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	chat.AddAIChunkOwned(failureToken+" ling one broke", "ling-1", "forge")
	chat.AddAIChunkOwned("ling two is fine", "ling-2", "forge")

	require.True(t, chat.FinalizeLingAIMessages("ling-1"))
	assert.Equal(t, MessageTypeAIFailure, chat.Messages[0].Type)
	assert.Equal(t, "ling one broke", chat.Messages[0].Content)
	assert.Equal(t, MessageTypeAI, chat.Messages[1].Type, "an unrelated ling must not be finalized")
}

// TestHasAttributedMessages_FalseForUnattributedChat verifies the predicate that
// routes the channel-wide completion path: an ordinary single-ling or ritual
// chat holds no owned block, so the old FinalizeLastAIMessage path is used.
func TestHasAttributedMessages_FalseForUnattributedChat(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	chat.AddAIChunk("plain streaming")
	assert.False(t, chat.HasAttributedMessages())

	chat.AddAIChunkOwned("owned", "ling-1", "forge")
	assert.True(t, chat.HasAttributedMessages(), "any owned block makes the tab attributed")
}

// TestFinalizeDeadLingAIMessages_ClosesOnlyDeadLings covers the terminal-path
// helper: blocks of lings still live must keep streaming, every other owned
// block is closed — as failure on error/cancel paths, as success otherwise.
func TestFinalizeDeadLingAIMessages_ClosesOnlyDeadLings(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	chat.AddAIChunkOwned("dead one", "ling-1", "forge")
	chat.AddAIChunkOwned("still running", "ling-2", "forge")
	chat.AddAIChunkOwned("dead two", "ling-3", "judge")

	live := map[string]bool{"ling-2": true}
	assert.True(t, chat.FinalizeDeadLingAIMessages(live, true))
	assert.Equal(t, MessageTypeAIFailure, chat.Messages[0].Type)
	assert.Equal(t, MessageTypeAI, chat.Messages[1].Type, "a live ling must keep streaming")
	assert.Equal(t, MessageTypeAIFailure, chat.Messages[2].Type)

	// Unattributed blocks are never touched: they are not a ling's to close.
	plain := NewChatComponent(80, 20, false)
	plain.AddAIChunk("plain streaming")
	assert.False(t, plain.FinalizeDeadLingAIMessages(nil, true))
	assert.Equal(t, MessageTypeAI, plain.Messages[0].Type)
}

// TestLingLabel_FirstSeenOrdinalsAndClear verifies per-tab ordinal assignment
// (L1, L2, ...) in first-seen order and that Clear() resets the numbering.
func TestLingLabel_FirstSeenOrdinalsAndClear(t *testing.T) {
	c := NewChatComponent(80, 20, false)
	assert.Equal(t, "", c.LingLabel(""))
	assert.Equal(t, "", c.lingPrefix(""))

	assert.Equal(t, "L1", c.LingLabel("ling-a"))
	assert.Equal(t, "L2", c.LingLabel("ling-b"))
	assert.Equal(t, "L1", c.LingLabel("ling-a"), "repeated lookup returns the same ordinal")
	assert.Equal(t, "[L2] ", c.lingPrefix("ling-b"))

	c.Clear()
	assert.Equal(t, "L1", c.LingLabel("ling-b"), "Clear resets per-tab ordinals")
}

// TestLingBanner_AlwaysPrefixesLingOutputs verifies that lingBanner always
// prepends the compact [L1] / [L2] prefix when lingID != "" (even on a
// single-ling tab), while channel-wide banners (lingID == "") stay unchanged.
func TestLingBanner_AlwaysPrefixesLingOutputs(t *testing.T) {
	single := NewChatComponent(80, 20, false)
	single.AddAIChunkOwned("a", "ling-1", "forge")
	single.UpdateContent()
	assert.Equal(t, "[L1] ABORTED", lingBanner(single, "ling-1", "ABORTED"),
		"even a lone ling's banner carries its compact ordinal prefix")
	assert.Equal(t, "\n[L1] ❌ Model Error: boom", lingBanner(single, "ling-1", "\n❌ Model Error: boom"),
		"leading newlines stay before the prefix so the ordinal sits on the banner line")
	assert.Equal(t, "\n\n[L1] ABORTED", lingBanner(single, "ling-1", "\n\nABORTED"))

	multi := NewChatComponent(80, 20, false)
	multi.AddAIChunkOwned("a", "ling-1", "forge")
	multi.AddAIChunkOwned("b", "ling-2", "judge")
	multi.UpdateContent()
	assert.Equal(t, "[L1] ABORTED", lingBanner(multi, "ling-1", "ABORTED"))
	assert.Equal(t, "[L2] ABORTED", lingBanner(multi, "ling-2", "ABORTED"))

	// A ling with no prior block still gets an ordinal assigned on first sight.
	assert.Equal(t, "[L3] ABORTED", lingBanner(multi, "ling-9", "ABORTED"))

	assert.Equal(t, "ABORTED", lingBanner(multi, "", "ABORTED"),
		"a channel-wide event has no ling to name")
}

// TestOwnerMinisterFor_ResolvesFromTheLingsOwnBlocks pins the resolver that
// looks up the minister recorded on a ling's blocks.
func TestOwnerMinisterFor_ResolvesFromTheLingsOwnBlocks(t *testing.T) {
	c := NewChatComponent(80, 20, false)
	c.AddAIChunkOwned("a", "ling-1", "forge")
	c.AddAIChunkOwned("b", "ling-2", "judge")

	assert.Equal(t, "forge", c.OwnerMinisterFor("ling-1"))
	assert.Equal(t, "judge", c.OwnerMinisterFor("ling-2"))

	assert.Empty(t, c.OwnerMinisterFor(""), "no ling, no minister")
	assert.Empty(t, c.OwnerMinisterFor("ling-unknown"), "an unknown ling has no minister")

	bare := NewChatComponent(80, 20, false)
	bare.AddAIChunkOwned("a", "ling-3", "")
	assert.Empty(t, bare.OwnerMinisterFor("ling-3"))
	assert.Equal(t, "[L1] ", bare.lingPrefix("ling-3"))
}

// TestToolCallLingAttribution verifies that attributed tool calls render with
// [L1] / [L2] across all lifecycle states (scheduled, executing, success,
// markdown, table, error, aborted), while unattributed tool calls render
// unchanged without any prefix.
func TestToolCallLingAttribution(t *testing.T) {
	c := NewChatComponent(80, 20, false)

	// Unattributed tool call stays unprefixed.
	c.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID:    "c0",
		Formatted: "read_file(a.go)",
	})
	c.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID:    "c0",
		Formatted: "read_file(a.go)",
		Result:    "ok",
	})

	// Attributed tool call for ling-1 -> [L1]
	c.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID:     "c1",
		LingID:     "ling-1",
		MinisterID: "forge",
		Formatted:  "read_file(b.go)",
	})
	c.UpdateContent()
	assert.Contains(t, c.Viewport.View(), "[L1] "+glyphToolScheduled.fancy+"read_file(b.go)")

	c.HandleToolCallExecuting(runners.ToolCallExecutingMsg{
		CallID:     "c1",
		LingID:     "ling-1",
		MinisterID: "forge",
		Formatted:  "read_file(b.go)",
	})
	c.UpdateContent()
	assert.Contains(t, c.Viewport.View(), "[L1] "+glyphToolExecuting.fancy+"read_file(b.go)")

	c.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID:     "c1",
		LingID:     "ling-1",
		MinisterID: "forge",
		Formatted:  "read_file(b.go)",
		Result:     "ok",
	})
	c.UpdateContent()
	assert.Contains(t, c.Viewport.View(), "[L1] "+checkPrefix.fancy+" read_file(b.go)")

	// Attributed error for ling-2 -> [L2]
	c.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID:     "c2",
		LingID:     "ling-2",
		MinisterID: "judge",
		Formatted:  "run_shell_command(go test)",
	})
	c.HandleToolCallError(runners.ToolCallErrorMsg{
		CallID:     "c2",
		LingID:     "ling-2",
		MinisterID: "judge",
		Formatted:  "run_shell_command(go test)",
		Error:      "exit status 1",
	})
	c.UpdateContent()
	assert.Contains(t, c.Viewport.View(), "[L2] "+glyphToolError.fancy+" run_shell_command(go test)")

	// Attributed abort for ling-1 -> [L1]
	c.HandleToolCallAborted(runners.ToolCallAbortedMsg{
		CallID:     "c3",
		LingID:     "ling-1",
		MinisterID: "forge",
		Formatted:  "write_file(c.go)",
		Reason:     "sandbox restarted",
	})
	c.UpdateContent()
	assert.Contains(t, c.Viewport.View(), "[L1] "+glyphToolAborted.fancy+"write_file(c.go)")

	// Unattributed c0 has no "[L" prefix.
	assert.Contains(t, c.Viewport.View(), checkPrefix.fancy+" read_file(a.go)")
	assert.NotContains(t, c.Viewport.View(), "[L1] "+checkPrefix.fancy+" read_file(a.go)")

	// Attributed markdown tool result: indexed update path and unindexed fallback.
	mdPayload := `{"format":"markdown","content":"hello md"}`
	c.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID:     "c-md-idx",
		LingID:     "ling-1",
		MinisterID: "forge",
		Formatted:  "md_tool()",
	})
	c.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID:     "c-md-idx",
		LingID:     "ling-1",
		MinisterID: "forge",
		Formatted:  "md_tool()",
		Result:     mdPayload,
	})
	c.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID:     "c-md-fallback",
		LingID:     "ling-2",
		MinisterID: "judge",
		Formatted:  "md_tool2()",
		Result:     mdPayload,
	})
	c.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID:    "c-md-unowned",
		Formatted: "md_plain()",
		Result:    `{"format":"markdown","content":"plain md"}`,
	})
	c.UpdateContent()
	view := c.Viewport.View()
	assert.Contains(t, view, "[L1] "+checkPrefix.fancy+" hello md")
	assert.Contains(t, view, "[L2] "+checkPrefix.fancy+" hello md")
	assert.Contains(t, view, checkPrefix.fancy+" plain md")
	assert.NotContains(t, view, "[L1] "+checkPrefix.fancy+" plain md")

	// Attributed table tool result: wide table rendering (indexed + fallback) and narrow fallback.
	tblPayload := `{"format":"markdown_table","columns":["Col"],"rows":[["Val"]]}`
	tc := NewChatComponent(80, 20, false)
	tc.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID:     "t-idx",
		LingID:     "ling-1",
		MinisterID: "forge",
		Formatted:  "tbl_idx()",
	})
	tc.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID:     "t-idx",
		LingID:     "ling-1",
		MinisterID: "forge",
		Formatted:  "tbl_idx()",
		Result:     tblPayload,
	})
	tc.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID:     "t-fb",
		LingID:     "ling-2",
		MinisterID: "judge",
		Formatted:  "tbl_fb()",
		Result:     tblPayload,
	})
	tc.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID:    "t-unowned",
		Formatted: "tbl_plain()",
		Result:    tblPayload,
	})
	tc.UpdateContent()
	wideView := tc.Viewport.View()
	assert.Contains(t, wideView, "[L1] "+checkPrefix.fancy+" ")
	assert.Contains(t, wideView, "[L2] "+checkPrefix.fancy+" ")
	assert.Contains(t, wideView, "Val")
	assert.Equal(t, "", tc.Messages[2].Owner)

	// Narrow width degrades to fallback summary while keeping [L1]/[L2] prefix on owned tables.
	tc.SetSize(5, 20)
	tc.UpdateContent()
	assert.Contains(t, tc.Messages[0].Content, "[L1] "+checkPrefix.fancy+" tbl_idx()")
	assert.Contains(t, tc.Messages[1].Content, "[L2] "+checkPrefix.fancy+" tbl_fb()")
	assert.Equal(t, checkPrefix.fancy+" tbl_plain()", tc.Messages[2].Content)
}

// ===== Content cleaning at the pipeline entry (edict 1167) =====

// TestAppendShellProgress_CRCollapseAcrossChunkSplit feeds a CR-updated
// progress stream the way production delivers it: the CR is the last byte of
// one chunk and the redraw opens the next. The rendered frame must contain no
// bare carriage return, and the settled line must show the final progress
// value exactly once. A per-chunk collapse reproduces the bug this catches:
// cleaning only chunk N leaves the CR to be swallowed with its prefix.
func TestAppendShellProgress_CRCollapseAcrossChunkSplit(t *testing.T) {
	chat := NewChatComponent(100, 30, false)
	chat.Clear()

	chat.AppendShellProgress("git checkout --progress .", "Updating files:  27% (2824/10459)\r")
	chat.AppendShellProgress("git checkout --progress .", "Updating files: 100% (10459/10459), done.\n")
	chat.UpdateContent()

	frame := chat.Viewport.View()
	assert.NotContains(t, frame, "\r", "no bare carriage return may reach the frame")
	assert.NotContains(t, frame, "\x1b", "no control character may reach the frame")
	assert.Equal(t, 1, strings.Count(frame, "Updating files: 100% (10459/10459), done."),
		"the settled line must show the final progress value once")
	assert.NotContains(t, frame, "2824/10459", "the superseded segment must be gone")
}

// TestAppendShellProgress_MultiLineCRCollapsePerLine proves the collapse is
// per line: a genuine multi-line command keeps its earlier lines, and only the
// CR-bearing line settles to its last segment. A "drop everything before the
// last CR in the message" hack fails this assertion.
func TestAppendShellProgress_MultiLineCRCollapsePerLine(t *testing.T) {
	chat := NewChatComponent(100, 30, false)
	chat.Clear()

	chat.AppendShellProgress("cmd", "first line\nsecond: 10%\rsecond: 50%\rsecond: 100%\nthird line\n")
	chat.UpdateContent()

	frame := chat.Viewport.View()
	assert.NotContains(t, frame, "\r")
	assert.Contains(t, frame, "first line", "earlier lines must survive")
	assert.Contains(t, frame, "second: 100%", "the CR-bearing line settles to its last segment")
	assert.NotContains(t, frame, "second: 10%", "earlier segments of that line are gone")
	assert.Contains(t, frame, "third line", "later lines must survive")
}

// TestRenderCleansNonProgressContent pins the seam, not the shell path: a
// streamed chunk (non-progress) carrying a non-CR control character and an
// escape sequence must be cleaned where content enters the render pipeline.
func TestRenderCleansNonProgressContent(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	chat.Clear()

	chat.AddAIChunk("hello\x07 world \x1b[31mred\x1b[0m")
	chat.UpdateContent()

	frame := chat.Viewport.View()
	assert.NotContains(t, frame, "\x07", "a bell control character must not reach the frame")
	assert.NotContains(t, frame, "\x1b", "a user escape sequence must not reach the frame")
	assert.Contains(t, frame, "hello world red", "printable text survives the cleaning")

	// The tool-result path is cleaned at the same seam.
	chat2 := NewChatComponent(80, 20, false)
	chat2.Clear()
	chat2.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID:    "c1",
		ToolName:  "grep",
		Formatted: "grep: ok\x1b[0m",
		Result:    "\x1b[32mgreen\x1b[0m\x07",
	})
	chat2.UpdateContent()
	frame2 := chat2.Viewport.View()
	assert.NotContains(t, frame2, "\x1b")
	assert.NotContains(t, frame2, "\x07")
}

// TestSanitizeMessageContent_Direct pins the ordering and idempotency of the
// sanitizer itself: CRLF first, then per-line last-segment collapse, then
// control stripping; running it twice changes nothing.
func TestSanitizeMessageContent_Direct(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"crlf normalised", "a\r\nb", "a\nb"},
		{"cr collapses to last segment", "a\rb", "b"},
		{"cr inside one line, lines kept", "x\ny\rz\nw", "x\nz\nw"},
		{"trailing cr keeps visible text", "a\r", "a"},
		{"control characters stripped, tab and newline kept", "a\x01\tb\x7fc\n", "a\tbc\n"},
		{"escape sequence stripped with its payload", "a\x1b[31mb\x1b[0mc", "abc"},
		{"idempotent", "a\rb\x07c", "bc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeMessageContent(tc.in)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, got, sanitizeMessageContent(got), "must be idempotent")
		})
	}
}

// TestUpdateContent_CleansTableToolResult pins the content boundary for the
// table branch of UpdateContent: a markdown_table tool result carries raw
// title/column/cell strings (tian_ledger's detail column is ritual step
// output, which carries ANSI), and they reach the frame without passing
// through renderSystemMessage. No carriage return and no terminal control
// character may reach the frame from a table either.
func TestUpdateContent_CleansTableToolResult(t *testing.T) {
	// Escapes are JSON-encoded so the envelope decodes to real control bytes.
	// The payload sequences are named exactly, so the assertion is robust
	// against renderer-emitted styling in markdown mode.
	const envelope = `{"format":"markdown_table","title":"Heads\rup",` +
		`"columns":["id","det\u0007ail"],` +
		`"rows":[["1","ok\u001b[31mred\u001b[0m\u0007bell"]]}`

	for _, md := range []bool{false, true} {
		name := "plain"
		if md {
			name = "markdown"
		}
		t.Run(name, func(t *testing.T) {
			chat := NewChatComponent(100, 30, md)
			chat.Clear()
			chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
				CallID: "tc-table-clean", ToolName: "tian_ledger",
				Result: envelope, Formatted: "Found 1 events",
			})
			chat.UpdateContent()

			frame := chat.Viewport.View()
			assert.NotContains(t, frame, "\r", "no carriage return may reach the frame via a table")
			assert.NotContains(t, frame, "\x1b[31m", "no escape sequence may reach the frame via a table")
			assert.NotContains(t, frame, "\x07", "no control character may reach the frame via a table")
			assert.Contains(t, frame, "ok", "printable table text survives the cleaning")
			assert.Contains(t, frame, "detail", "the cleaned column header survives")
		})
	}

	// A component too narrow for even a minimal table degrades to the tool's
	// Formatted line (renderTableMessage's Fallback). That line is
	// tool-controlled too and must be cleaned on the same boundary.
	t.Run("narrow fallback", func(t *testing.T) {
		chat := NewChatComponent(10, 20, true)
		chat.Clear()
		chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
			CallID: "tc-table-narrow", ToolName: "tian_ledger",
			Result:    envelope,
			Formatted: "Found \x1b[31m1\x07 event\r",
		})
		chat.UpdateContent()

		frame := chat.Viewport.View()
		assert.Contains(t, frame, "Found 1",
			"too narrow for a table: the Formatted fallback line is what renders")
		assert.NotContains(t, frame, "detail",
			"the column header must not render when the fallback branch is taken")
		assert.NotContains(t, frame, "\x1b[31m", "a narrow fallback must not carry an escape sequence")
		assert.NotContains(t, frame, "\x07", "a narrow fallback must not carry a control character")
		assert.NotContains(t, frame, "\r", "a narrow fallback must not carry a carriage return")
	})
}

// TestShellCommandResult_CleanedBeforePrefixAndRawHistoryRaw pins the two
// consequences the edict states for AddShellCommandResult: output is cleaned
// before the per-line tree prefixes are attached (a collapse after prefixing
// would eat the prefix), and raw history stays byte-for-byte raw so the record
// of what the command really emitted survives for diagnosis.
func TestShellCommandResult_CleanedBeforePrefixAndRawHistoryRaw(t *testing.T) {
	chat := NewChatComponent(100, 30, false)
	chat.Clear()

	const rawOutput = "Updating files:  27% (2824/10459)\rUpdating files: 100% (10459/10459), done.\nsecond line\n"
	chat.AddShellCommandResult(shellCommandResultMsg{
		command:  "git checkout --progress .",
		output:   rawOutput,
		exitCode: "0",
	})

	frame := chat.Viewport.View()
	assert.NotContains(t, frame, "\r", "no carriage return may reach the frame")
	assert.NotContains(t, frame, "2824/10459", "the superseded segment must be gone")
	assert.Contains(t, frame, treeMidPrefix.fancy+"Updating files: 100% (10459/10459), done.",
		"the tree prefix must survive the collapse — cleaning happens before prefixing")
	assert.Contains(t, frame, treeFinalPrefix.fancy+"second line",
		"line structure is preserved and the final line keeps its final prefix")

	raw := strings.Join(chat.GetRawHistory(), "\n")
	assert.Contains(t, raw, "2824/10459)\rUpdating files",
		"raw history must stay byte-for-byte raw")
}

// ===== Per-Message Render Cache Tests (edict 1185) =====

// renderUncachedContent reproduces the pre-cache UpdateContent body verbatim,
// including the indent pass inline, and returns the assembled content. It is
// the oracle the cached path's viewport must match exactly.
func renderUncachedContent(c *ChatComponent) string {
	var messageViews []string
	for msgIdx, msg := range c.Messages {
		msg := msg
		var rendered string
		message := msg.Content
		if msg.Table != nil {
			rendered = c.renderTableMessage(sanitizeTableMessage(msg.Table), msg.Owner)
		} else {
			message = sanitizeMessageContent(message)
			rendered = c.renderSystemMessage(message, msg.Type, msg.Owner)
		}
		if msg.Indent > 0 {
			isLastAtIndent := msgIdx == len(c.Messages)-1 || c.Messages[msgIdx+1].Indent < msg.Indent
			indent := strings.Repeat(treeMidPrefix.String(), msg.Indent)
			lines := strings.Split(rendered, "\n")
			var nonEmptyLines []string
			for _, line := range lines {
				if strings.TrimSpace(line) != "" {
					nonEmptyLines = append(nonEmptyLines, line)
				}
			}
			lines = nonEmptyLines
			for lineIdx, line := range lines {
				if line != "" {
					if isLastAtIndent && lineIdx == len(lines)-1 {
						finalIndent := strings.Repeat(treeMidPrefix.String(), msg.Indent-1) + treeFinalPrefix.String()
						lines[lineIdx] = finalIndent + line
					} else {
						lines[lineIdx] = indent + line
					}
				}
			}
			rendered = strings.Join(lines, "\n")
		}
		messageViews = append(messageViews, rendered)
	}
	return lipgloss.JoinVertical(lipgloss.Left, messageViews...)
}

// uncachedView renders the oracle content through a copy of the component's
// viewport (same width/height and scroll behaviour), yielding the exact view a
// cache-free UpdateContent would have produced.
func uncachedView(c *ChatComponent) string {
	vp := c.Viewport
	vp.SetContent(renderUncachedContent(c))
	if c.AutoScroll && !c.UserScrolled {
		vp.GotoBottom()
	}
	return vp.View()
}

// renderDelta returns how many message bodies the last UpdateContent rendered.
func renderDelta(before, after int) int { return after - before }

// buildRepresentativeChat fills chat through the public adders with every
// message type the renderer handles, so the equivalence test covers them all.
func buildRepresentativeChat(chat *ChatComponent) {
	chat.Clear()
	chat.AddGreetingMessage("Welcome to the Court")
	chat.AddUserMessage("please summarise the ledger")
	chat.AddAIChunkOwned("thinking", "ling-a", "forge")
	chat.AddThinkingChunkOwned("weighing evidence", "ling-a", "forge")
	chat.AddAIChunkOwned("answer body", "ling-a", "forge")
	chat.FinalizeLingAIMessages("ling-a")
	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "c1", LingID: "ling-a", MinisterID: "forge",
		Formatted: "read_file(a.go)",
	})
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "c1", LingID: "ling-a", MinisterID: "forge",
		Formatted: "read_file(a.go)", Result: "ok",
	})
	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "c2", LingID: "ling-b", MinisterID: "judge",
		Formatted: "run_shell_command(go test)",
	})
	chat.HandleToolCallError(runners.ToolCallErrorMsg{
		CallID: "c2", LingID: "ling-b", MinisterID: "judge",
		Formatted: "run_shell_command(go test)", Error: "exit status 1",
	})
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "c-md", LingID: "ling-b", MinisterID: "judge",
		Formatted: "edict", Result: `{"format":"markdown","content":"# Heading\n\nbody"}`,
	})
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "c-tbl", LingID: "ling-a", MinisterID: "forge",
		Formatted: "Found 1 events",
		Result: `{"format":"markdown_table","title":"Heaven Ledger",` +
			`"columns":["id","detail"],"rows":[["1","ritual_started"]]}`,
	})
	chat.AddShellCommandInput("git status")
	chat.AddShellCommandResult(shellCommandResultMsg{
		command: "git status", output: "clean\nsecond line\n", exitCode: "0",
	})
	chat.UpdateContent()
}

// TestUpdateContent_SingleMessageChangeRendersOnlyThatMessage covers
// acceptance criterion 1: mutating one message's content and flushing renders
// that one message, not N.
func TestUpdateContent_SingleMessageChangeRendersOnlyThatMessage(t *testing.T) {
	chat := NewChatComponent(80, 20, true)
	chat.Clear()
	for i := 0; i < 20; i++ {
		chat.AppendStringMessage(fmt.Sprintf("message number %d", i))
	}
	chat.UpdateContent()

	chat.Messages[7].Content = "message number 7, edited"
	before := chat.messageRenders
	chat.UpdateContent()
	assert.Equal(t, 1, renderDelta(before, chat.messageRenders),
		"a single-message change must render exactly one message view")
}

// TestUpdateContent_UnchangedFlushRendersNothing covers criterion 3: a flush
// with no message changed does no renderer work and reproduces the viewport
// byte-for-byte.
func TestUpdateContent_UnchangedFlushRendersNothing(t *testing.T) {
	chat := NewChatComponent(80, 20, true)
	buildRepresentativeChat(chat)

	first := chat.Viewport.View()
	before := chat.messageRenders
	chat.UpdateContent()
	assert.Equal(t, 0, renderDelta(before, chat.messageRenders),
		"an unchanged flush must render zero messages")
	assert.Equal(t, first, chat.Viewport.View(),
		"an unchanged flush must reproduce the same viewport content")
}

// TestUpdateContent_ResizeInvalidatesEverything covers criterion 2: a width
// change re-renders every message and matches the uncached rendering at the
// new width.
func TestUpdateContent_ResizeInvalidatesEverything(t *testing.T) {
	chat := NewChatComponent(80, 20, true)
	buildRepresentativeChat(chat)

	before := chat.messageRenders
	chat.SetSize(40, 20)
	assert.Equal(t, len(chat.Messages), renderDelta(before, chat.messageRenders),
		"a resize must re-render every message")
	assert.Equal(t, uncachedView(chat), chat.Viewport.View(),
		"the resized viewport must equal the uncached rendering at the new width")
}

// TestUpdateContent_IndentBlockEndCoversNeighbourChange covers criterion 4:
// appending a deeper message flips the previous message's final-line prefix
// from the block-end prefix to the continuing prefix, and popping restores it.
func TestUpdateContent_IndentBlockEndCoversNeighbourChange(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	chat.Clear()

	chat.Messages = append(chat.Messages,
		ChatMessage{Content: "block line", Indent: 1, Type: MessageTypeSystem},
		ChatMessage{Content: "first child", Indent: 2, Type: MessageTypeSystem},
	)
	chat.UpdateContent()
	assert.Equal(t, uncachedView(chat), chat.Viewport.View())

	// Append a deeper sibling: the previous message is no longer the last at
	// its indent, so its final line must swap treeFinalPrefix for treeMidPrefix.
	chat.Messages = append(chat.Messages,
		ChatMessage{Content: "second child", Indent: 2, Type: MessageTypeSystem})
	chat.UpdateContent()
	assert.Equal(t, uncachedView(chat), chat.Viewport.View())
	assert.NotContains(t, chat.Viewport.View(), treeFinalPrefix.fancy+"first child",
		"a mid-block message must not keep the block-end prefix")

	// Pop it again: the first child becomes last at its indent again.
	chat.Messages = chat.Messages[:len(chat.Messages)-1]
	chat.UpdateContent()
	assert.Equal(t, uncachedView(chat), chat.Viewport.View())
	assert.Contains(t, chat.Viewport.View(), treeFinalPrefix.fancy+"first child",
		"popping the deeper sibling must restore the block-end prefix")
}

// TestUpdateContent_StructuralMutationKeepsIndicesHonest covers criterion 5:
// an interior removal and TruncateTo shift indices, and Clear resets the cache,
// all leaving the viewport identical to the uncached render.
func TestUpdateContent_StructuralMutationKeepsIndicesHonest(t *testing.T) {
	chat := NewChatComponent(80, 20, true)
	buildRepresentativeChat(chat)
	assert.Equal(t, uncachedView(chat), chat.Viewport.View())

	// Interior removal via dropShellStream's message-slice effect.
	chat.Clear()
	chat.AddShellCommandInput("cmd")
	chat.AppendShellProgress("cmd", "live output\n")
	chat.AddMessage("after the block")
	chat.UpdateContent()
	require.True(t, chat.hasShellStream)
	chat.dropShellStream("cmd")
	chat.UpdateContent()
	assert.Equal(t, uncachedView(chat), chat.Viewport.View(),
		"interior removal must not serve an entry for the shifted message")

	chat.Clear()
	buildRepresentativeChat(chat)
	chat.TruncateTo(3)
	assert.Equal(t, uncachedView(chat), chat.Viewport.View(),
		"TruncateTo must leave the viewport identical to the uncached render")

	chat.Clear()
	chat.UpdateContent()
	assert.Equal(t, uncachedView(chat), chat.Viewport.View(),
		"Clear must reset the cache with the messages")
}

// TestUpdateContent_NewLingOrdinalCoversOwnerChange covers criterion 6: a
// message whose owner receives a new ordinal renders with its [L<n>] prefix,
// and an already-rendered message is invalidated when its owner's ordinal is
// assigned.
func TestUpdateContent_NewLingOrdinalCoversOwnerChange(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	chat.Clear()
	chat.Messages = append(chat.Messages,
		ChatMessage{Content: "owned block", Indent: 0, Type: MessageTypeSystem})
	chat.UpdateContent()
	assert.Equal(t, uncachedView(chat), chat.Viewport.View())

	// Attribute the rendered message; it must be invalidated and pick up [L1].
	chat.Messages[0].Owner = "ling-new"
	chat.UpdateContent()
	assert.Contains(t, chat.Viewport.View(), "[L1] owned block",
		"a message attributed after rendering must re-render with its ordinal")
	assert.Equal(t, uncachedView(chat), chat.Viewport.View())
}

// TestUpdateContent_LingNumberingOrderIsCacheIndependent covers criterion 7:
// ordinals are handed out in message order regardless of cache state, and a
// cache hit never suppresses an assignment.
func TestUpdateContent_LingNumberingOrderIsCacheIndependent(t *testing.T) {
	// Build the same transcript twice: one where the first ling's block is
	// already rendered (cached) before the second ling arrives, and one where
	// nothing was flushed until the end.
	incremental := NewChatComponent(80, 20, false)
	incremental.Clear()
	incremental.AddAIChunkOwned("first ling answer", "ling-a", "forge")
	incremental.UpdateContent() // caches ling-a as L1
	incremental.AddAIChunkOwned("second ling answer", "ling-b", "judge")
	incremental.UpdateContent()

	batched := NewChatComponent(80, 20, false)
	batched.Clear()
	batched.AddAIChunkOwned("first ling answer", "ling-a", "forge")
	batched.AddAIChunkOwned("second ling answer", "ling-b", "judge")
	batched.UpdateContent()

	assert.Equal(t, incremental.lingOrdinals, batched.lingOrdinals,
		"ling numbering must be cache-independent")
	assert.Equal(t, "[L1] ", incremental.lingPrefix("ling-a"))
	assert.Equal(t, "[L2] ", incremental.lingPrefix("ling-b"))
	assert.Equal(t, uncachedView(batched), batched.Viewport.View())
}

// TestUpdateContent_OutputEquivalence covers criterion 8: for a representative
// chat built through the public adders, the cached path is byte-identical to
// the uncached path across mutations and at two widths.
func TestUpdateContent_OutputEquivalence(t *testing.T) {
	chat := NewChatComponent(80, 20, true)
	buildRepresentativeChat(chat)
	assert.Equal(t, uncachedView(chat), chat.Viewport.View(),
		"initial render must equal the uncached path")

	// Mutate one message, append, and resize; compare at each step.
	chat.Messages[2].Content += " (streamed more)"
	chat.UpdateContent()
	assert.Equal(t, uncachedView(chat), chat.Viewport.View())

	chat.AppendShellProgress("git status", "modified: chat.go\n")
	chat.UpdateContent()
	assert.Equal(t, uncachedView(chat), chat.Viewport.View())

	chat.SetSize(30, 20)
	assert.Equal(t, uncachedView(chat), chat.Viewport.View(),
		"narrow width must equal the uncached path")

	chat.SetSize(110, 20)
	assert.Equal(t, uncachedView(chat), chat.Viewport.View(),
		"wide width must equal the uncached path")
}

// TestUpdateContent_RenderWorkIndependentOfMessageCount covers criterion 9
// deterministically: for a fixed-size single-message change, the number of
// per-message body renders is 1 regardless of how many messages the chat
// holds. (The whole-transcript JoinVertical/SetContent stays O(total bytes) and
// is out of scope.)
func TestUpdateContent_RenderWorkIndependentOfMessageCount(t *testing.T) {
	for _, n := range []int{10, 200} {
		chat := NewChatComponent(80, 20, false)
		chat.Clear()
		for i := 0; i < n; i++ {
			chat.AppendStringMessage(fmt.Sprintf("message %d", i))
		}
		chat.UpdateContent()

		chat.Messages[n/2].Content = "edited"
		before := chat.messageRenders
		chat.UpdateContent()
		assert.Equal(t, 1, renderDelta(before, chat.messageRenders),
			"with %d messages, one message's change must render exactly one view", n)
	}
}

// BenchmarkUpdateContent_SingleMessageChange reports the per-message render
// work for a single-message flush at two chat sizes. "renders/op" must stay
// at 1 for both, showing the render work does not scale with N.
func BenchmarkUpdateContent_SingleMessageChange(b *testing.B) {
	for _, n := range []int{10, 200} {
		b.Run(fmt.Sprintf("messages=%d", n), func(b *testing.B) {
			chat := NewChatComponent(80, 20, false)
			chat.Clear()
			for i := 0; i < n; i++ {
				chat.AppendStringMessage(fmt.Sprintf("message %d", i))
			}
			chat.UpdateContent()

			renders := 0
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				chat.Messages[n/2].Content = fmt.Sprintf("edited %d", i)
				before := chat.messageRenders
				chat.UpdateContent()
				renders += renderDelta(before, chat.messageRenders)
			}
			b.StopTimer()
			b.ReportMetric(float64(renders)/float64(b.N), "renders/op")
		})
	}
}

// TestUpdateContent_ThemeChangeInvalidatesAll covers the theme input: a new
// theme must invalidate every cached render, so output is never painted in the
// previous theme's colours.
func TestUpdateContent_ThemeChangeInvalidatesAll(t *testing.T) {
	prev := globalTheme
	defer func() { globalTheme = prev }()
	NewTheme()

	chat := NewChatComponent(80, 20, false)
	chat.Clear()
	chat.AddAIChunk("themed body")
	chat.AddUserMessage("themed prompt")
	chat.UpdateContent()

	before := chat.messageRenders
	NewTheme()
	chat.UpdateContent()
	assert.Equal(t, len(chat.Messages), renderDelta(before, chat.messageRenders),
		"a theme change must invalidate every cached render")
	assert.Equal(t, uncachedView(chat), chat.Viewport.View(),
		"the re-rendered viewport must equal the uncached render")
}

// fullViewportContent renders the component's stored viewport content without
// the height clip: View() only returns the visible window, so a stale render
// above the fold would otherwise escape an equality check against the oracle.
func fullViewportContent(chat *ChatComponent) string {
	vp := chat.Viewport
	vp.Height = 100000
	vp.SetYOffset(0)
	return vp.View()
}

// fullUncachedView is the unclipped viewport view of the uncached render,
// using the same viewport geometry as fullViewportContent.
func fullUncachedView(chat *ChatComponent) string {
	vp := chat.Viewport
	vp.Height = 100000
	vp.SetContent(renderUncachedContent(chat))
	vp.SetYOffset(0)
	return vp.View()
}

// TestUpdateContent_MessageTypeChangeInvalidatesTheView covers the Type input
// of the cache key: a streaming block that is finalized (Type AI -> AISuccess)
// with its Content unchanged must re-render with the completed prefix, not keep
// the streaming one.
func TestUpdateContent_MessageTypeChangeInvalidatesTheView(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	chat.Clear()
	chat.AddAIChunkOwned("answer", "ling-a", "forge")
	chat.UpdateContent()
	require.Contains(t, chat.Viewport.View(), asimiPrefix.fancy,
		"a streaming block carries the streaming prefix")

	assert.False(t, chat.FinalizeLingAIMessages("ling-a"))
	assert.Contains(t, chat.Viewport.View(), completeSuccessPrefix.fancy,
		"a finalized block must pick up the completed prefix")
	assert.NotContains(t, chat.Viewport.View(), asimiPrefix.fancy,
		"the streaming prefix must not survive finalization")
	assert.Equal(t, uncachedView(chat), chat.Viewport.View(),
		"the finalized view must equal the uncached render")
}

// TestUpdateContent_IndentChangeInvalidatesTheView covers the Indent input of
// the view key: a message whose indentation changes (here, by shifting to a
// different index over an identical Content) must re-run the indent pass, even
// though its rendered body is identical to the entry that preceded it.
func TestUpdateContent_IndentChangeInvalidatesTheView(t *testing.T) {
	chat := NewChatComponent(80, 20, false)
	chat.Clear()
	chat.Messages = append(chat.Messages,
		ChatMessage{Content: "dup", Indent: 2, Type: MessageTypeSystem},
		ChatMessage{Content: "dup", Indent: 1, Type: MessageTypeSystem},
	)
	chat.UpdateContent()
	assert.Equal(t, uncachedView(chat), chat.Viewport.View())

	// Removing the first message shifts the indent-1 message to index 0. Its
	// body is byte-identical to the entry that was cached at index 0, so a
	// view key that ignores Indent would serve the indent-2 rendering.
	chat.Messages = chat.Messages[1:]
	chat.UpdateContent()
	assert.Equal(t, uncachedView(chat), chat.Viewport.View(),
		"the shifted message must be re-indented, not served the indent-2 entry")
	assert.NotContains(t, chat.Viewport.View(), treeMidPrefix.fancy+" "+treeFinalPrefix.fancy,
		"an indent-2 prefix must not survive on an indent-1 message")
}

// TestUpdateContent_TableEnvelopeMutationInvalidatesTheView covers the raw
// table envelope input of the cache key: the envelope's cells are the source of
// truth for a table render, so mutating a cell must re-lay-out the table.
func TestUpdateContent_TableEnvelopeMutationInvalidatesTheView(t *testing.T) {
	chat := NewChatComponent(80, 20, true)
	chat.Clear()
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "t-mut", LingID: "ling-a", MinisterID: "forge", Formatted: "Found rows",
		Result: `{"format":"markdown_table","title":"T","columns":["id"],"rows":[["before_cell"]]}`,
	})
	chat.UpdateContent()
	require.Contains(t, chat.Viewport.View(), "before_cell")

	idx := -1
	for i := range chat.Messages {
		if chat.Messages[i].Table != nil {
			idx = i
		}
	}
	require.NotEqual(t, -1, idx, "the table envelope must be retained on the message")
	chat.Messages[idx].Table.Env.Rows[0][0] = "after_cell"
	chat.UpdateContent()

	assert.Equal(t, uncachedView(chat), chat.Viewport.View(),
		"a table cell change must re-lay-out the table")
	assert.Contains(t, chat.Viewport.View(), "after_cell",
		"the mutated cell must be what renders")
	assert.NotContains(t, chat.Viewport.View(), "before_cell",
		"the stale cell must not survive the cache")
}

// TestUpdateContent_FullTranscriptEquivalenceIgnoresViewportClip is the
// whole-transcript version of the output-equivalence criterion: it compares the
// unclipped viewport content against the uncached oracle after a transcript
// grows past the window, so a stale render above the fold cannot hide.
func TestUpdateContent_FullTranscriptEquivalenceIgnoresViewportClip(t *testing.T) {
	chat := NewChatComponent(80, 20, true)
	buildRepresentativeChat(chat)
	chat.Messages[2].Content += " (streamed more)"
	chat.UpdateContent()
	chat.AppendShellProgress("git status", "modified: chat.go\n")
	chat.UpdateContent()
	require.Greater(t, strings.Count(renderUncachedContent(chat), "\n")+1, chat.Viewport.Height,
		"the transcript must exceed the window so the clip is exercised")

	assert.Equal(t, fullUncachedView(chat), fullViewportContent(chat),
		"the full cached transcript must equal the uncached render line for line")

	chat.Messages[1].Content = "an edited top-of-transcript message"
	chat.UpdateContent()
	assert.Equal(t, fullUncachedView(chat), fullViewportContent(chat),
		"an edit above the fold must still invalidate its cached entry")
}

// ===== Plain-mode glyph funnel (edict 16) =====

// plainChatAllowlist is the punctuation the plain-mode funnel leaves
// untouched: typographic marks that are not glyphs (out of scope per the
// edict's ruling).
const plainChatAllowlist = "…—¦·→←↑↓"

// assertPlainChatASCII fails when text carries any non-ASCII rune outside the
// explicit allowlist.
func assertPlainChatASCII(t *testing.T, text string) {
	t.Helper()
	for _, r := range text {
		if r < 128 {
			continue
		}
		if strings.ContainsRune(plainChatAllowlist, r) {
			continue
		}
		t.Errorf("plain-mode chat output contains non-ASCII rune %q (U+%04X), allowed: %q\noutput:\n%s",
			r, r, plainChatAllowlist, text)
	}
}

// TestChatPlainModeASCII verifies that with ui.fancy off a chat frame carrying
// a message prefix, a tool call and a markdown bullet emits ASCII only, and
// that a fancy-mode render keeps today's emoji.
func TestChatPlainModeASCII(t *testing.T) {
	defer SetFancy(true)
	defer func() { cachedMarkdownRenderer = nil }()
	SetFancy(false)
	cachedMarkdownRenderer = nil

	chat := NewChatComponent(80, 20, true)
	chat.Clear()
	chat.AddUserMessage("hello")
	chat.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "tc-plain", ToolName: "read_file", Formatted: "read_file(a.go)",
	})
	chat.HandleToolCallSuccess(runners.ToolCallSuccessMsg{
		CallID: "tc-plain", ToolName: "read_file", Formatted: "read_file(a.go)", Result: "ok",
	})
	chat.Messages = append(chat.Messages, ChatMessage{
		Content: "- bullet one\n- bullet two", Type: MessageTypeMarkdown,
	})
	chat.UpdateContent()

	view := chat.Viewport.View()
	assert.Contains(t, view, "bullet")
	assertPlainChatASCII(t, view)

	// Flipping fancy back restores today's prefix column; the renderer is
	// cached and fixed at startup, so a fresh one is built for this check.
	SetFancy(true)
	cachedMarkdownRenderer = nil
	fancy := NewChatComponent(80, 20, true)
	fancy.Clear()
	fancy.HandleToolCallScheduled(runners.ToolCallScheduledMsg{
		CallID: "tc-fancy", ToolName: "read_file", Formatted: "read_file(a.go)",
	})
	fancy.Messages = append(fancy.Messages, ChatMessage{Content: "- bullet", Type: MessageTypeMarkdown})
	fancy.UpdateContent()
	fancyView := fancy.Viewport.View()
	assert.Contains(t, fancyView, "•")
	assert.Contains(t, fancyView, glyphToolScheduled.fancy)
}
