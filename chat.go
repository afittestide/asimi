package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/afittestide/asimi/court"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/internal/utils"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/reflow/wordwrap"
)

// MessageType indicates the type/source of a chat message
type MessageType int

// FlushDirty forces a synchronous UpdateContent when content is dirty.
// Used by the TUI's chatRenderTickMsg handler and anywhere that needs an
// immediate render (resize, addMessage, finalize, etc.).
func (c *ChatComponent) FlushDirty() {
	if c.contentDirty {
		c.UpdateContent()
	}
}

const (
	MessageTypeSystem      MessageType = iota // System messages (tool calls, status, etc.)
	MessageTypeUser                           // User input
	MessageTypeAI                             // AI response (streaming, not finalized)
	MessageTypeAISuccess                      // AI response completed successfully
	MessageTypeAIFailure                      // AI response completed with failure
	MessageTypeThinking                       // AI thinking/reasoning content
	MessageTypeShell                          // The `$ command` prompt line
	MessageTypeShellOutput                    // Streamed output of a running shell command
	MessageTypeGreeting                       // Welcome/onboarding messages
	MessageTypeMarkdown                       // expression/step replies rendered through the shared markdown path
)

// ChatMessage represents a single message with its indent level
type ChatMessage struct {
	Content string
	Indent  int
	Type    MessageType // Type of message for proper rendering

	// Owner is the attribution token (ling id) of the ling stream block or tool
	// call that produced this message, and OwnerMinister the minister it ran
	// under. Any non-empty Owner always renders with its compact per-tab ordinal
	// prefix ("[L1] ", "[L2] ", ...). Empty for unattributed output (interactive
	// sessions, non-ling ritual steps), which renders unchanged without a prefix.
	Owner         string
	OwnerMinister string

	// Table, when set, carries the raw markdown_table envelope so the table can
	// be re-laid-out from its cells at the live component width on every render
	// (and therefore on resize). Content then caches the latest rendering.
	Table *tableMessage

	// buf is the growable buffer behind a streaming message's Content.
	// Pointer-held, nil means "no streaming buffer": ChatMessage is copied by
	// value everywhere (range loops, append, composites), and a copied
	// strings.Builder panics, so the buffer must never be embedded by value.
	// The zero-value ChatMessage stays usable without a constructor. Content
	// stays the readable string; writeContent keeps the two in step.
	buf *strings.Builder
}

// writeContent is the one write path for ChatMessage.Content. With appendChunk
// set the text is appended through the message's growable buffer, so a
// streaming chunk does not reallocate the accumulated content; otherwise the
// content is replaced and any buffer is dropped. Content is a full string after
// every write — reads (and the render cache key) never touch the buffer, so
// messageBodyKey can never see a stale body.
func (m *ChatMessage) writeContent(text string, appendChunk bool) {
	if !appendChunk {
		m.buf = nil
		m.Content = text
		return
	}
	// Content is the source of truth at read time. If it was replaced behind
	// the buffer's back (a direct Content assignment of a different length),
	// rebuild the buffer from Content rather than appending onto stale bytes.
	// Production has no raw Content writes left: every site goes through
	// writeContent; this guard is defence for direct field assignment.
	if m.buf == nil || m.buf.Len() != len(m.Content) {
		m.buf = new(strings.Builder)
		m.buf.WriteString(m.Content)
	}
	m.buf.WriteString(text)
	m.Content = m.buf.String()
}

// appendContent appends a streamed chunk through the message's buffer.
func (m *ChatMessage) appendContent(chunk string) { m.writeContent(chunk, true) }

// setContent replaces the message's content and drops any streaming buffer.
func (m *ChatMessage) setContent(s string) { m.writeContent(s, false) }

// tableMessage is a markdown_table tool result kept in raw form: the envelope
// is retained so the table can be rebuilt at the live width, and Fallback is
// the tool's plain summary used when the component cannot hold a table.
type tableMessage struct {
	Env      resultEnvelope
	Fallback string
}

// ChatComponent represents the chat view
type ChatComponent struct {
	Viewport     viewport.Model
	Messages     []ChatMessage
	Width        int
	Height       int
	Style        lipgloss.Style
	AutoScroll   bool          // Track if auto-scrolling is enabled
	UserScrolled bool          // Track if user has manually scrolled
	ScrollLocked bool          // Prevent auto-scroll when user is in scroll mode
	GetStatus    func() string // Callback to get current status/mode from caller

	// Touch gesture support
	TouchStartY      int  // Y coordinate where touch/drag started
	TouchDragging    bool // Whether we're currently in a touch drag
	TouchScrollSpeed int  // Sensitivity for touch scrolling

	// Markdown rendering
	markdownRenderer *glamour.TermRenderer
	markdownEnabled  bool

	// Raw session history for debugging/inspection
	rawSessionHistory []string

	// Tool call tracking - maps tool call ID to chat message index
	toolCallMessageIndex map[string]int

	// Per-tab ling ordinal assignment: maps ling_id -> 1-based ordinal (L1, L2, ...)
	lingOrdinals    map[string]int
	nextLingOrdinal int
	// Lings whose stream error was already rendered via StreamErrorMsg, so a
	// follow-up EventLingFailed does not emit a duplicate error banner.
	lingErrorReported map[string]bool

	// Indentation for nested workflow output
	Indent     int
	blockLines [][]int

	// Debounced rendering: content mutations set contentDirty=true. The
	// TUI's chatRenderTickMsg handler flushes dirty chats via UpdateContent.
	contentDirty bool

	// Per-message render cache: renderCache[i] is the rendered viewport string
	// for Messages[i] together with the inputs it was produced from. A message
	// is re-rendered only when its key changes, so a flush costs O(changed
	// messages) renderer work instead of O(all messages). Keyed by value, not
	// by identity, so a structural shift can never serve an entry for the
	// wrong message.
	renderCache []cachedRender

	// messageRenders counts per-message renderer invocations of this
	// component. Tests observe its delta to pin that a flush renders only the
	// messages whose inputs changed.
	messageRenders int

	// Live streamed-output block for the one foreground `:!` command: the
	// index into Messages holding its output, the command it belongs to, and
	// whether such a block exists. Progress chunks append here (rendered as
	// output lines, never glued to the `$ command` line), and the result
	// replaces the block with the authoritative capture so bytes never double.
	shellStreamIdx int    // valid only when hasShellStream
	shellStreamCmd string // command the live block belongs to
	hasShellStream bool
}

const (
	userPrefix            = "👑  "
	approvalPrefix        = "🙋"
	asimiPrefix           = "🎏  "
	completeSuccessPrefix = "🐉  "
	completeFailurePrefix = "🦐  "
	failureToken          = "[[FAILURE]]"
	sealPrefix            = "🥂  "
	systemPrefix          = "🛠️  "
	checkPrefix           = "✓"
	treeFinalPrefix       = " ╰ "
	treeMidPrefix         = " │ "

	// Court court branding
	courtPrefix    = "🏯  "  // Court in session
	greetingPrefix = "🏯  "  // Greeting message block
	edictPrefix    = "📜  "  // Edict received
	ministerPrefix = "🔱  "  // Minister invoked
	ritualPrefix   = "⛩️  " // Ritual enacted

	// revisionPassPrefix labels the pass a Ruler revision opened, so a return
	// to drafting reads as a revision pass rather than the ritual resetting.
	revisionPassPrefix = "✎ revision pass:"
)

// LingLabel assigns (on first sight) and returns the compact per-tab ordinal
// label for a ling ("L1", "L2", ...). Returns "" when lingID is empty so
// unattributed output stays unprefixed.
func (c *ChatComponent) LingLabel(lingID string) string {
	if lingID == "" {
		return ""
	}
	if c.lingOrdinals == nil {
		c.lingOrdinals = make(map[string]int)
	}
	ord, ok := c.lingOrdinals[lingID]
	if !ok {
		c.nextLingOrdinal++
		ord = c.nextLingOrdinal
		c.lingOrdinals[lingID] = ord
	}
	return fmt.Sprintf("L%d", ord)
}

// lingPrefix renders the compact attribution prefix ("[L1] ") for a ling-owned
// block, tool call, or banner. Returns "" when lingID is empty.
func (c *ChatComponent) lingPrefix(lingID string) string {
	label := c.LingLabel(lingID)
	if label == "" {
		return ""
	}
	return "[" + label + "] "
}

// MarkLingErrorReported records that a stream error banner has already been
// rendered for lingID so a subsequent EventLingFailed does not duplicate it.
func (c *ChatComponent) MarkLingErrorReported(lingID string) {
	if lingID == "" {
		return
	}
	if c.lingErrorReported == nil {
		c.lingErrorReported = make(map[string]bool)
	}
	c.lingErrorReported[lingID] = true
}

// ClearLingErrorReported resets the reported-error flag for lingID (e.g. on
// EventLingStarted).
func (c *ChatComponent) ClearLingErrorReported(lingID string) {
	delete(c.lingErrorReported, lingID)
}

// LingErrorReported reports whether a stream error was already rendered for
// lingID.
func (c *ChatComponent) LingErrorReported(lingID string) bool {
	return c.lingErrorReported[lingID]
}

// ChatMsgBuilder builds multi-line messages with tree prefixes.
// It mimics strings.Builder but automatically adds treeMidPrefix to intermediate
// lines and treeFinalPrefix to the last line when String() is called.
type ChatMsgBuilder struct {
	prefix      string
	lines       []string
	currentLine strings.Builder
}

// NewChatMsgBuilder creates a new ChatMsgBuilder with the given prefix for the first line
func NewChatMsgBuilder(prefix string) *ChatMsgBuilder {
	return &ChatMsgBuilder{
		prefix: prefix,
		lines:  make([]string, 0),
	}
}

// WriteString appends text to the current line (without ending it)
func (b *ChatMsgBuilder) WriteString(s string) *ChatMsgBuilder {
	b.currentLine.WriteString(s)
	return b
}

// Writef appends formatted text to the current line (without ending it)
func (b *ChatMsgBuilder) Writef(format string, args ...interface{}) *ChatMsgBuilder {
	b.currentLine.WriteString(fmt.Sprintf(format, args...))
	return b
}

// WriteLn ends the current line and starts a new one.
// If called with arguments, appends them to the current line first.
func (b *ChatMsgBuilder) WriteLn(s ...string) *ChatMsgBuilder {
	for _, str := range s {
		b.currentLine.WriteString(str)
	}
	b.lines = append(b.lines, b.currentLine.String())
	b.currentLine.Reset()
	return b
}

// WriteLnf appends formatted text to the current line and ends it
func (b *ChatMsgBuilder) WriteLnf(format string, args ...interface{}) *ChatMsgBuilder {
	b.currentLine.WriteString(fmt.Sprintf(format, args...))
	b.lines = append(b.lines, b.currentLine.String())
	b.currentLine.Reset()
	return b
}

// String returns the formatted message with tree prefixes.
// The first line gets the configured prefix, intermediate lines get treeMidPrefix,
// and the last line gets treeFinalPrefix.
func (b *ChatMsgBuilder) String() string {
	// Include any pending content in currentLine
	lines := b.lines
	if b.currentLine.Len() > 0 {
		lines = append(lines, b.currentLine.String())
	}

	if len(lines) == 0 {
		return ""
	}

	if len(lines) == 1 {
		return b.prefix + lines[0]
	}

	var result strings.Builder
	result.WriteString(b.prefix)
	result.WriteString(lines[0])

	for i := 1; i < len(lines)-1; i++ {
		result.WriteString("\n")
		result.WriteString(treeMidPrefix)
		result.WriteString(lines[i])
	}

	result.WriteString("\n")
	result.WriteString(treeFinalPrefix)
	result.WriteString(lines[len(lines)-1])

	return result.String()
}

// cachedMarkdownRenderer is created once at first use and reused across all
// ChatComponent and HelpWindow instances. This prevents glamour.WithAutoStyle()
// from sending an OSC 11 background-color query every time a new tab is created.
var cachedMarkdownRenderer *glamour.TermRenderer

// getOrCreateGlamourRenderer returns the cached glamour renderer, creating it
// on first call. Shared by ChatComponent and HelpWindow so that NewHelpWindow
// never triggers a new OSC 11 query.
func getOrCreateGlamourRenderer() *glamour.TermRenderer {
	if cachedMarkdownRenderer != nil {
		return cachedMarkdownRenderer
	}
	rendererStart := time.Now()
	renderer, err := glamour.NewTermRenderer(
		glamour.WithAutoStyle(),
		glamour.WithWordWrap(0), // 0 disables glamour's word wrapping
	)
	slog.Debug("[TIMING] Markdown renderer initialized", "load time", time.Since(rendererStart), "err", err)
	if err == nil {
		cachedMarkdownRenderer = renderer
	}
	return renderer
}

// NewChatComponent creates a new chat component
func NewChatComponent(width, height int, markdownEnabled bool) *ChatComponent {
	return NewChatComponentWithStatus(width, height, markdownEnabled, func() string { return "insert" })
}

func NewChatComponentWithStatus(width, height int, markdownEnabled bool, getStatus func() string) *ChatComponent {
	// Viewport is 1 column narrower to leave room for the gutter
	vp := viewport.New(width-1, height)

	var renderer *glamour.TermRenderer
	if markdownEnabled {
		renderer = getOrCreateGlamourRenderer()
	}

	ret := &ChatComponent{
		Viewport:             vp,
		Width:                width,
		Height:               height,
		AutoScroll:           true,  // Enable auto-scroll by default
		UserScrolled:         false, // User hasn't scrolled yet
		GetStatus:            getStatus,
		TouchStartY:          0, // Initialize touch tracking
		TouchDragging:        false,
		TouchScrollSpeed:     3,        // Lines to scroll per touch movement unit
		markdownRenderer:     renderer, // Only set when markdown rendering is enabled
		markdownEnabled:      markdownEnabled,
		rawSessionHistory:    make([]string, 0),
		toolCallMessageIndex: make(map[string]int),
		Style: lipgloss.NewStyle().
			Width(width).
			Height(height),
	}

	// Initialize with the new session message
	ret.Clear()

	return ret
}

// Clear resets the chat component to its initial state without recreating the markdown renderer.
// This is much faster than creating a new ChatComponent when you just need to clear the chat.
func (c *ChatComponent) Clear() {
	c.Messages = []ChatMessage{}
	c.AutoScroll = true
	c.UserScrolled = false
	c.ScrollLocked = false
	c.TouchStartY = 0
	c.TouchDragging = false
	c.rawSessionHistory = make([]string, 0)
	c.toolCallMessageIndex = make(map[string]int)
	c.lingOrdinals = make(map[string]int)
	c.nextLingOrdinal = 0
	c.lingErrorReported = make(map[string]bool)
	c.Viewport.GotoTop()
	c.UpdateContent()
}

// SetSize updates the width & height of the chat component
func (c *ChatComponent) SetSize(width, height int) {
	if height < 0 {
		height = 0
	}

	needsRender := c.Width != width || c.Height != height

	c.Width = width
	c.Style = c.Style.Width(width)
	// Viewport is 1 column narrower to leave room for the gutter
	c.Viewport.Width = width - 1
	c.Height = height
	c.Style = c.Style.Height(c.Height)
	c.Viewport.Height = c.Height

	if !needsRender {
		return
	}
	c.UpdateContent()
}

// StartBlock starts a block of messages with a height limit. use 0 for unlimited
func (c *ChatComponent) StartBlock(height int) {
	currentLine := len(c.Messages) - 1
	c.blockLines = append(c.blockLines, []int{currentLine, height})
}

// AddMessage adds a new message to the chat component
func (c *ChatComponent) AddMessage(message string) {
	c.Messages = append(c.Messages, ChatMessage{Content: message, Indent: c.Indent, Type: MessageTypeSystem})
	c.UpdateContent()
	// Reset auto-scroll when new message is added
	if !c.ScrollLocked {
		c.AutoScroll = true
		c.UserScrolled = false
	}
}

// AddAIChunk adds or appends to an AI response message (used during streaming).
// Sets contentDirty=true; the TUI's debounce tick flushes via UpdateContent.
func (c *ChatComponent) AddAIChunk(chunk string) {
	// Check if last message is an AI message we can append to
	if len(c.Messages) > 0 && c.Messages[len(c.Messages)-1].Type == MessageTypeAI &&
		c.Messages[len(c.Messages)-1].Owner == "" {
		c.Messages[len(c.Messages)-1].appendContent(chunk)
	} else {
		// Start a new AI message
		c.Messages = append(c.Messages, ChatMessage{
			Content: chunk,
			Indent:  c.Indent,
			Type:    MessageTypeAI,
		})
	}
	if !c.ScrollLocked {
		c.AutoScroll = true
		c.UserScrolled = false
	}
	c.contentDirty = true
}

// AddAIChunkOwned appends a streamed AI chunk attributed to owner (a ling id
// and its minister). A new message block starts whenever the owner changes, so
// the chunks of concurrent lings sharing one tab never merge into a single
// unattributable block. An empty owner behaves exactly like AddAIChunk.
func (c *ChatComponent) AddAIChunkOwned(chunk, owner, minister string) {
	if owner == "" {
		c.AddAIChunk(chunk)
		return
	}
	if len(c.Messages) > 0 {
		last := &c.Messages[len(c.Messages)-1]
		if last.Type == MessageTypeAI && last.Owner == owner {
			last.appendContent(chunk)
			if !c.ScrollLocked {
				c.AutoScroll = true
				c.UserScrolled = false
			}
			c.contentDirty = true
			return
		}
	}
	c.Messages = append(c.Messages, ChatMessage{
		Content:       chunk,
		Indent:        c.Indent,
		Type:          MessageTypeAI,
		Owner:         owner,
		OwnerMinister: minister,
	})
	if !c.ScrollLocked {
		c.AutoScroll = true
		c.UserScrolled = false
	}
	c.contentDirty = true
}

// AddUserMessage adds a user message to the chat component
func (c *ChatComponent) AddUserMessage(text string) {
	c.Messages = append(c.Messages, ChatMessage{
		Content: text,
		Indent:  c.Indent,
		Type:    MessageTypeUser,
	})
	c.UpdateContent()
	if !c.ScrollLocked {
		c.AutoScroll = true
		c.UserScrolled = false
	}
}

// ===== Buffered (dirty-flag) Append API =====
//
// These batched methods are used ONLY by the bulk rebuild/resume path. Unlike
// AddMessage/AddUserMessage they do NOT force an immediate full re-render;
// instead they set contentDirty=true and let the TUI's debounce render tick
// (chatRenderTickMsg) flush them, keeping the loop responsive.

// AppendStringMessage appends a system message without re-rendering, marking
// the content dirty for the debounced flush.
func (c *ChatComponent) AppendStringMessage(content string) {
	c.Messages = append(c.Messages, ChatMessage{Content: content, Indent: c.Indent, Type: MessageTypeSystem})
	if !c.ScrollLocked {
		c.AutoScroll = true
		c.UserScrolled = false
	}
	c.contentDirty = true
}

// AppendUserMessage appends a user message without re-rendering, marking the
// content dirty for the debounced flush.
func (c *ChatComponent) AppendUserMessage(text string) {
	c.Messages = append(c.Messages, ChatMessage{Content: text, Indent: c.Indent, Type: MessageTypeUser})
	if !c.ScrollLocked {
		c.AutoScroll = true
		c.UserScrolled = false
	}
	c.contentDirty = true
}

// AppendToolCallMessage appends a formatted tool-call line (like AddMessage)
// but without re-rendering, marking the content dirty for the debounced flush.
func (c *ChatComponent) AppendToolCallMessage(formatted string) {
	c.Messages = append(c.Messages, ChatMessage{Content: formatted, Indent: c.Indent, Type: MessageTypeSystem})
	if !c.ScrollLocked {
		c.AutoScroll = true
		c.UserScrolled = false
	}
	c.contentDirty = true
}

// AppendBatch appends a prepared slice of messages in one go, setting
// contentDirty=true once so the debounced render tick flushes them together.
// Used only by the bulk resume rebuild path.
func (c *ChatComponent) AppendBatch(msgs []ChatMessage) {
	for _, m := range msgs {
		c.Messages = append(c.Messages, ChatMessage{Content: m.Content, Indent: c.Indent, Type: m.Type})
	}
	if !c.ScrollLocked {
		c.AutoScroll = true
		c.UserScrolled = false
	}
	c.contentDirty = true
}

// AddThinkingChunk adds or appends to a thinking/reasoning message (used during streaming).
// Sets contentDirty=true; the TUI's debounce tick flushes via UpdateContent.
func (c *ChatComponent) AddThinkingChunk(chunk string) {
	if strings.TrimSpace(chunk) == "" {
		return // Skip empty thinking chunks
	}
	// Check if last message is a thinking message we can append to
	if len(c.Messages) > 0 && c.Messages[len(c.Messages)-1].Type == MessageTypeThinking &&
		c.Messages[len(c.Messages)-1].Owner == "" {
		c.Messages[len(c.Messages)-1].appendContent(chunk)
	} else {
		// Start a new thinking message
		c.Messages = append(c.Messages, ChatMessage{
			Content: chunk,
			Indent:  c.Indent,
			Type:    MessageTypeThinking,
		})
	}
	if !c.ScrollLocked {
		c.AutoScroll = true
		c.UserScrolled = false
	}
	c.contentDirty = true
}

// AddThinkingChunkOwned appends a streamed reasoning chunk attributed to
// owner (a ling id and its minister), starting a new thinking block when the
// owner changes. An empty owner behaves exactly like AddThinkingChunk.
func (c *ChatComponent) AddThinkingChunkOwned(chunk, owner, minister string) {
	if strings.TrimSpace(chunk) == "" {
		return
	}
	if owner == "" {
		c.AddThinkingChunk(chunk)
		return
	}
	if len(c.Messages) > 0 {
		last := &c.Messages[len(c.Messages)-1]
		if last.Type == MessageTypeThinking && last.Owner == owner {
			last.appendContent(chunk)
			if !c.ScrollLocked {
				c.AutoScroll = true
				c.UserScrolled = false
			}
			c.contentDirty = true
			return
		}
	}
	c.Messages = append(c.Messages, ChatMessage{
		Content:       chunk,
		Indent:        c.Indent,
		Type:          MessageTypeThinking,
		Owner:         owner,
		OwnerMinister: minister,
	})
	if !c.ScrollLocked {
		c.AutoScroll = true
		c.UserScrolled = false
	}
	c.contentDirty = true
}

// SetScrollLock toggles scroll locking (prevents auto-scroll when true)
func (c *ChatComponent) SetScrollLock(lock bool) {
	c.ScrollLocked = lock
	if lock {
		c.AutoScroll = false
		c.UserScrolled = true
		return
	}
	if c.Viewport.AtBottom() {
		c.AutoScroll = true
		c.UserScrolled = false
	}
}

// IsScrollLocked returns true if the chat is currently scroll-locked
func (c *ChatComponent) IsScrollLocked() bool {
	return c.ScrollLocked
}

// ScrollHalfPageUp scrolls the viewport up by half a page
func (c *ChatComponent) ScrollHalfPageUp() {
	c.Viewport.HalfPageUp()
	c.UserScrolled = true
}

// ScrollHalfPageDown scrolls the viewport down by half a page
func (c *ChatComponent) ScrollHalfPageDown() {
	c.Viewport.HalfPageDown()
	if c.Viewport.AtBottom() {
		c.UserScrolled = false
		if !c.ScrollLocked {
			c.AutoScroll = true
		}
	} else {
		c.UserScrolled = true
	}
}

// ScrollPageUp scrolls the viewport up by a full page
func (c *ChatComponent) ScrollPageUp() {
	c.Viewport.PageUp()
	c.UserScrolled = true
}

// ScrollPageDown scrolls the viewport down by a full page
func (c *ChatComponent) ScrollPageDown() {
	c.Viewport.PageDown()
	if c.Viewport.AtBottom() {
		c.UserScrolled = false
		if !c.ScrollLocked {
			c.AutoScroll = true
		}
	} else {
		c.UserScrolled = true
	}
}

// ScrollToTop scrolls to the beginning of the chat history
func (c *ChatComponent) ScrollToTop() {
	c.Viewport.GotoTop()
	c.UserScrolled = true
}

// ScrollToBottom scrolls to the latest message
func (c *ChatComponent) ScrollToBottom() {
	c.Viewport.GotoBottom()
	c.UserScrolled = false
	// Always enable autoscroll when user explicitly goes to bottom (e.g., pressing 'G')
	// This is an intentional action meaning "follow new content"
	c.AutoScroll = true
}

// ScrollUpOneLine scrolls up by one line
func (c *ChatComponent) ScrollUpOneLine() {
	c.Viewport.ScrollUp(1)
	c.UserScrolled = true
}

// ScrollDownOneLine scrolls down by one line
func (c *ChatComponent) ScrollDownOneLine() {
	c.Viewport.ScrollDown(1)
	if c.Viewport.AtBottom() {
		c.UserScrolled = false
		if !c.ScrollLocked {
			c.AutoScroll = true
		}
	} else {
		c.UserScrolled = true
	}
}

// AddShellCommandInput adds the entered shell command at column 0
func (c *ChatComponent) AddShellCommandInput(command string) {
	c.Messages = append(c.Messages, ChatMessage{
		Content: command,
		Indent:  c.Indent,
		Type:    MessageTypeShell,
	})
	c.UpdateContent()
	/*
		if !c.ScrollLocked {
			c.AutoScroll = true
			c.UserScrolled = false
		}
	*/
}

// AppendShellProgress appends a live output chunk for a running shell command
// so the ruler sees progress instead of silent waiting. Output goes into its
// own MessageTypeShellOutput block — never glued onto the `$ command` line —
// and successive chunks of the same command share one block. It keeps its
// synchronous UpdateContent (edict 1189: the shell-progress path is cheaper
// than the AI stream and the ruler expects progress immediately), but the
// chunk now goes through the message's growable buffer, so a long stream no
// longer reallocates its accumulated content per chunk.
func (c *ChatComponent) AppendShellProgress(command, chunk string) {
	if chunk == "" {
		return
	}
	if c.hasShellStream && c.shellStreamIdx >= 0 && c.shellStreamIdx < len(c.Messages) {
		if m := &c.Messages[c.shellStreamIdx]; m.Type == MessageTypeShellOutput && c.shellStreamCmd == command {
			m.appendContent(chunk)
			c.UpdateContent()
			return
		}
	}
	c.Messages = append(c.Messages, ChatMessage{
		Content: chunk,
		Indent:  c.Indent,
		Type:    MessageTypeShellOutput,
	})
	c.shellStreamIdx = len(c.Messages) - 1
	c.shellStreamCmd = command
	c.hasShellStream = true
	c.UpdateContent()
}

// AddShellCommandResult formats and displays the result of an inline shell command
func (c *ChatComponent) AddShellCommandResult(msg shellCommandResultMsg) {
	c.AddToRawHistory("SHELL_RESULT", fmt.Sprintf("Command: %s\nExit Code: %s\nOutput: %s\n",
		msg.command, msg.exitCode, msg.output))

	// A live-progress block for this command already showed (part of) its
	// output. The authoritative capture below supersedes it, so drop the live
	// block first: the ruler sees the output once, never glued and never
	// doubled. A block for a different command is left untouched.
	c.dropShellStream(msg.command)

	if msg.err != nil {
		c.AddMessage(renderShellLines([]string{fmt.Sprintf("bash: Error executing command: %v", msg.err)}))
		return
	}

	var lines []string

	// The output is cleaned here, at insertion, BEFORE the per-line tree
	// prefixes are attached: collapsing a CR-bearing line after a prefix was
	// written would take the prefix with the discarded segments. The
	// UpdateContent seam still cleans the finished message — idempotently —
	// but this message type is only ever built from clean lines.
	if msg.output != "" {
		lines = append(lines, splitShellLines(sanitizeMessageContent(msg.output))...)
	}

	if len(lines) == 0 {
		lines = append(lines, fmt.Sprintf("Command `%s` completed with no output (exit code: %s)",
			msg.command, msg.exitCode))
	} else if msg.exitCode != "0" {
		lines = append(lines, fmt.Sprintf("(exit code: %s)", msg.exitCode))
	}

	c.AddMessage(renderShellLines(lines))
}

// dropShellStream removes the live-output block belonging to command, if one
// exists, and clears the tracking. It reports whether a block was removed.
func (c *ChatComponent) dropShellStream(command string) bool {
	if !c.hasShellStream {
		return false
	}
	idx := c.shellStreamIdx
	removed := false
	if c.shellStreamCmd == command && idx >= 0 && idx < len(c.Messages) &&
		c.Messages[idx].Type == MessageTypeShellOutput {
		c.Messages = append(c.Messages[:idx], c.Messages[idx+1:]...)
		removed = true
	}
	c.hasShellStream = false
	c.shellStreamCmd = ""
	c.shellStreamIdx = 0
	return removed
}

func splitShellLines(text string) []string {
	if text == "" {
		return nil
	}

	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// sanitizeMessageContent cleans message content at the boundary where it
// enters the rendering pipeline, so no command, tool or model can steer the
// frame with terminal control characters.
//
// Order matters: CRLF is normalised first, so a remaining CR inside a line
// means "return to column 0" and the line's CR-separated segments collapse to
// the one a terminal would have shown once the redraw settled — the last
// non-empty segment. Line structure is preserved (only within a line do
// earlier segments disappear), the collapse is computed over the whole
// content, and the result is idempotent: cleaning an already-clean string
// returns it unchanged.
//
// Edge: a line made only of CRs (e.g. "\r\r") settles to "", since every
// segment is empty.
func sanitizeMessageContent(text string) string {
	if text == "" {
		return text
	}
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	changed := normalized != text
	for i, line := range lines {
		if j := strings.LastIndexByte(line, '\r'); j >= 0 {
			// Collapse to the last non-empty segment: "a\rb" shows "b", and a
			// trailing CR ("a\r") leaves "a" visible, as a terminal would.
			segments := strings.Split(line, "\r")
			for k := len(segments) - 1; k >= 0; k-- {
				if segments[k] != "" {
					line = segments[k]
					break
				}
				line = ""
			}
			changed = true
		}
		stripped := stripTerminalControls(line)
		if stripped != line {
			line = stripped
			changed = true
		}
		lines[i] = line
	}
	if !changed {
		return text
	}
	return strings.Join(lines, "\n")
}

// stripTerminalControls removes every terminal control character except tab
// and newline, and removes the escape sequences (CSI, OSC and two-byte
// escapes) that an ESC introduces. Tab and newline are layout, not control.
func stripTerminalControls(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			i = skipEscapeSequence(s, i)
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r < 0x20 && r != '\t') || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			i += size
			continue
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

// skipEscapeSequence returns the index just past the escape sequence starting
// at s[i] (an ESC byte). An unterminated sequence runs to the end of the
// string — there is no safe way to resume mid-sequence.
func skipEscapeSequence(s string, i int) int {
	if i+1 >= len(s) {
		return len(s)
	}
	switch s[i+1] {
	case '[': // CSI: parameter/intermediate bytes then a final byte 0x40–0x7E
		for j := i + 2; j < len(s); j++ {
			if s[j] >= 0x40 && s[j] <= 0x7e {
				return j + 1
			}
		}
		return len(s)
	case ']', 'P', 'X', '^', '_': // OSC, DCS, SOS, PM, APC: run to BEL or ST
		for j := i + 2; j < len(s); j++ {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
		}
		return len(s)
	default:
		return i + 2
	}
}

func renderShellLines(lines []string) string {
	if len(lines) == 0 {
		return treeFinalPrefix + "\n"
	}

	var builder strings.Builder
	for i, line := range lines {
		prefix := treeMidPrefix
		if i == len(lines)-1 {
			prefix = treeFinalPrefix
		}
		builder.WriteString(prefix)
		builder.WriteString(line)
		builder.WriteString("\n")
	}
	return builder.String()
}

// TruncateTo keeps only the first count messages and refreshes the viewport
func (c *ChatComponent) TruncateTo(count int) {
	if count < 0 {
		count = 0
	}
	if count > len(c.Messages) {
		count = len(c.Messages)
	}
	c.Messages = append([]ChatMessage(nil), c.Messages[:count]...)
	c.UpdateContent()
}

// AppendToLastMessage appends text to the last message (for streaming)
func (c *ChatComponent) AppendToLastMessage(text string) {
	if len(c.Messages) == 0 {
		c.AddMessage(text)
		return
	}
	c.Messages[len(c.Messages)-1].appendContent(text)
	c.UpdateContent()
}

// FinalizeLastAIMessage marks the last AI message as complete, checking for failure token.
// If the message contains [[FAILURE]], it's marked as a failure response.
// Returns true if the message was a failure, false otherwise.
func (c *ChatComponent) FinalizeLastAIMessage() bool {
	if len(c.Messages) == 0 {
		return false
	}

	lastMsg := &c.Messages[len(c.Messages)-1]
	if lastMsg.Type != MessageTypeAI {
		return false
	}
	isFailure := finalizeAIMessage(lastMsg)
	c.UpdateContent()
	return isFailure
}

// FinalizeLingAIMessages finalizes the streaming AI blocks belonging to owner
// (a ling id). Ling-attributed tabs interleave several lings' blocks, so a
// channel-wide "last message" finalize would mark another ling's still-streaming
// block complete. An empty owner finalizes every streaming block.
// Returns true when any finalized block was marked as a failure.
func (c *ChatComponent) FinalizeLingAIMessages(owner string) bool {
	anyFailure := false
	finalized := false
	for i := range c.Messages {
		if c.Messages[i].Type != MessageTypeAI {
			continue
		}
		if owner != "" && c.Messages[i].Owner != owner {
			continue
		}
		finalized = true
		if finalizeAIMessage(&c.Messages[i]) {
			anyFailure = true
		}
	}
	if finalized {
		c.UpdateContent()
	}
	return anyFailure
}

// FinalizeDeadLingAIMessages finalizes the streaming AI blocks of every ling
// that is NOT in live. It is the terminal-path counterpart of
// FinalizeLingAIMessages: when a ling fails or its stream is interrupted, no
// StreamCompleteMsg will follow, so its block must be closed here or it would
// stay MessageTypeAI (and look like it is still working) forever. asFailure
// marks the closed blocks as failures rather than successes. Returns true when
// any block was closed.
func (c *ChatComponent) FinalizeDeadLingAIMessages(live map[string]bool, asFailure bool) bool {
	closed := false
	for i := range c.Messages {
		if c.Messages[i].Type != MessageTypeAI {
			continue
		}
		owner := c.Messages[i].Owner
		if owner == "" || live[owner] {
			continue
		}
		closed = true
		if asFailure {
			c.Messages[i].Type = MessageTypeAIFailure
		} else {
			finalizeAIMessage(&c.Messages[i])
		}
	}
	if closed {
		c.UpdateContent()
	}
	return closed
}

// finalizeAIMessage converts one streaming AI message into its final
// success/failure form, returning true when it carried the failure token.
func finalizeAIMessage(lastMsg *ChatMessage) bool {
	isFailure := strings.HasPrefix(lastMsg.Content, failureToken)
	if isFailure {
		lastMsg.setContent(strings.TrimSpace(strings.TrimPrefix(lastMsg.Content, failureToken)))
		lastMsg.Type = MessageTypeAIFailure
	} else {
		lastMsg.Type = MessageTypeAISuccess
	}
	return isFailure
}

// HasAttributedMessages reports whether the chat holds any ling-attributed
// stream block. The court attributes every ling (it cannot know how many will
// share the tab), so this is true even for a single-ling edict: use it to pick
// the finalization strategy, not to decide whether to show a prefix.
func (c *ChatComponent) HasAttributedMessages() bool {
	for i := range c.Messages {
		if c.Messages[i].Owner != "" {
			return true
		}
	}
	return false
}

// OwnerMinisterFor returns the minister a ling's blocks ran under, as recorded
// on any of its blocks.
func (c *ChatComponent) OwnerMinisterFor(lingID string) string {
	if lingID == "" {
		return ""
	}
	for i := range c.Messages {
		if c.Messages[i].Owner == lingID && c.Messages[i].OwnerMinister != "" {
			return c.Messages[i].OwnerMinister
		}
	}
	return ""
}

// UpdateContent updates the viewport content based on the messages.
// Clears contentDirty — this is the work the flag tracks.
//
// Each message's rendered view is cached under the inputs it was produced from
// (its own fields, the live width, the theme, the ling ordinal, the neighbour's
// indent) and reused until one of them changes. The per-message render —
// sanitize, glamour, wordwrap, lipgloss, table layout, indent — therefore runs
// only for messages whose inputs changed. The transcript join itself is a
// plain strings.Join: it measures no line widths and pads no line, so a flush
// costs O(total bytes) with no per-line work.
func (c *ChatComponent) UpdateContent() {
	c.contentDirty = false
	// Ordinal assignment must not depend on cache state: hand out every
	// attributed ling's ordinal on a pass that always runs, in message order,
	// before any key is formed. A cache hit then never suppresses an
	// assignment and a later ling can never take a lower number.
	c.ensureLingOrdinals()
	themeGen := themeGeneration.Load()

	cache := make([]cachedRender, len(c.Messages))
	messageViews := make([]string, 0, len(c.Messages))
	for msgIdx, msg := range c.Messages {
		// The indent pass decides isLastAtIndent from the NEXT message's
		// Indent, so the neighbour's indent is part of this message's view
		// key: a block ending or a new sibling shifts the previous message's
		// final-line prefix without changing its body.
		isLastAtIndent := msg.Indent > 0 &&
			(msgIdx == len(c.Messages)-1 || c.Messages[msgIdx+1].Indent < msg.Indent)
		bodyKey := c.messageBodyKey(msg, themeGen)
		viewKey := bodyKey
		viewKey.indent = msg.Indent
		viewKey.isLastAtIndent = isLastAtIndent

		var entry cachedRender
		if msgIdx < len(c.renderCache) {
			entry = c.renderCache[msgIdx]
		}

		var body, rendered string
		switch {
		case entry.viewKey == viewKey:
			// Nothing this message's view depends on changed: reuse it.
			body, rendered = entry.body, entry.rendered
		default:
			if entry.bodyKey == bodyKey {
				// Only the indent inputs changed; skip the expensive render.
				body = entry.body
			} else {
				body = c.renderMessageBody(msg)
				// Table messages keep the raw envelope as the source of truth;
				// Content caches the latest rendering. The body key for a table
				// ignores Content, so this write-back cannot defeat the cache.
				if msg.Table != nil {
					c.Messages[msgIdx].setContent(body)
				}
			}
			rendered = applyIndent(body, msg.Indent, isLastAtIndent)
		}
		cache[msgIdx] = cachedRender{
			bodyKey:  bodyKey,
			body:     body,
			viewKey:  viewKey,
			rendered: rendered,
		}
		messageViews = append(messageViews, rendered)
	}
	c.renderCache = cache

	// Branch (a): drop the padding. The messages are joined with a bare
	// newline join — no per-line width measurement and no trailing padding —
	// so each line keeps its own width. The viewport pads the visible frame to
	// its width on render, so what the ruler sees is unchanged.
	content := strings.Join(messageViews, "\n")
	c.Viewport.SetContent(content)

	// Only auto-scroll if user hasn't manually scrolled
	if c.AutoScroll && !c.UserScrolled {
		c.Viewport.GotoBottom()
	}
}

// cachedRender is one message's rendered viewport string and the inputs that
// produced it. The expensive body render (sanitize, glamour, wordwrap,
// lipgloss, table layout) and the cheap indent pass are cached separately, so
// a neighbour-indent change re-runs only the indent pass. Both are keyed by
// value (not by index identity), so a structural shift of Messages can never
// serve an entry for the wrong message.
type cachedRender struct {
	bodyKey  renderKey // inputs of the body render
	body     string    // body render, before indentation
	viewKey  renderKey // bodyKey plus the indent inputs (Indent, isLastAtIndent)
	rendered string    // final viewport string for this message
}

// renderKey is the complete set of inputs a render depends on. Two keys are
// equal only when the render is guaranteed byte-identical.
type renderKey struct {
	content        string // raw Content; unused (empty) for table messages
	msgType        MessageType
	owner          string
	ownerLabel     string // the "[Ln]" ordinal baked in by lingPrefix
	indent         int
	isLastAtIndent bool
	width          int
	themeGen       uint64
	markdown       bool
	tableSig       string // raw table envelope; empty for non-table messages
}

// messageBodyKey forms the cache key for msg's body render at the live width
// under the current theme. It covers every render input except the indent
// pass: the message's own fields and table envelope, the component width, the
// theme generation, and the assigned ling ordinal.
func (c *ChatComponent) messageBodyKey(msg ChatMessage, themeGen uint64) renderKey {
	key := renderKey{
		msgType:  msg.Type,
		owner:    msg.Owner,
		width:    c.Width,
		themeGen: themeGen,
		markdown: c.markdownEnabled && c.markdownRenderer != nil,
	}
	if msg.Owner != "" && messageConsumesOwner(msg) {
		key.ownerLabel = c.LingLabel(msg.Owner)
	}
	if msg.Table != nil {
		key.tableSig = tableSignature(msg.Table)
	} else {
		key.content = msg.Content
	}
	return key
}

// messageConsumesOwner reports whether a message's renderer reads its Owner
// (through lingPrefix). Owner writes on other message types must not consume
// an ordinal, exactly as before the cache.
func messageConsumesOwner(msg ChatMessage) bool {
	if msg.Table != nil {
		return true
	}
	switch msg.Type {
	case MessageTypeShell, MessageTypeShellOutput, MessageTypeUser, MessageTypeGreeting:
		return false
	}
	return true
}

// tableSignature collapses a raw table envelope into a comparable string so
// the cache key covers every cell the table layout reads.
func tableSignature(tm *tableMessage) string {
	var b strings.Builder
	writePart := func(s string) {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
	}
	writePart(tm.Fallback)
	writePart(tm.Env.Format)
	writePart(tm.Env.Title)
	writePart(tm.Env.Content)
	b.WriteString(strconv.Itoa(len(tm.Env.Columns)))
	for _, col := range tm.Env.Columns {
		writePart(col)
	}
	b.WriteString(strconv.Itoa(len(tm.Env.Rows)))
	for _, row := range tm.Env.Rows {
		b.WriteString(strconv.Itoa(len(row)))
		for _, cell := range row {
			writePart(cell)
		}
	}
	return b.String()
}

// ensureLingOrdinals assigns every attributed ling's ordinal on a pass that
// runs for each message regardless of cache state, in message order — the
// same order the renderers used to assign them lazily. That keeps numbering
// cache-independent: a hit never suppresses an assignment.
func (c *ChatComponent) ensureLingOrdinals() {
	for i := range c.Messages {
		msg := c.Messages[i]
		if msg.Owner == "" || !messageConsumesOwner(msg) {
			continue
		}
		c.LingLabel(msg.Owner)
	}
}

// renderMessageBody runs the expensive per-message render: the table layout or
// the type-specific renderer, over sanitized content. It is called only on a
// cache miss.
func (c *ChatComponent) renderMessageBody(msg ChatMessage) string {
	c.messageRenders++
	if msg.Table != nil {
		// Re-lay-out the table from its raw cells at the live width so it
		// reflows on resize. The raw Title/Columns/Rows/Fallback strings are
		// cleaned first, at the same content boundary as every other message —
		// they are tool-controlled (tian_ledger's detail column carries ritual
		// step output) and never pass through renderSystemMessage.
		return c.renderTableMessage(sanitizeTableMessage(msg.Table), msg.Owner)
	}
	// The content boundary: whatever produced this message — shell output, a
	// tool result, a streamed chunk — is cleaned here, once, before any
	// renderer or wordwrap sees it. The collapse runs over the WHOLE
	// accumulated content (never per chunk) and is idempotent, and the stored
	// Content is left raw so a CR that ends chunk N can still settle against
	// the redraw that opens chunk N+1.
	return c.renderSystemMessage(sanitizeMessageContent(msg.Content), msg.Type, msg.Owner)
}

// applyIndent applies the tree indentation pass to a rendered message.
// isLastAtIndent gives the last line the block-end prefix (treeFinalPrefix)
// instead of treeMidPrefix.
func applyIndent(rendered string, indentLevel int, isLastAtIndent bool) string {
	if indentLevel <= 0 {
		return rendered
	}
	indent := strings.Repeat(treeMidPrefix, indentLevel)
	lines := strings.Split(rendered, "\n")

	// Filter out empty lines to reduce blank line clutter
	nonEmptyLines := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			nonEmptyLines = append(nonEmptyLines, line)
		}
	}
	lines = nonEmptyLines

	for lineIdx, line := range lines {
		if line == "" {
			continue
		}
		if isLastAtIndent && lineIdx == len(lines)-1 {
			// Replace the last treeMidPrefix with treeFinalPrefix
			finalIndent := strings.Repeat(treeMidPrefix, indentLevel-1) + treeFinalPrefix
			lines[lineIdx] = finalIndent + line
		} else {
			lines[lineIdx] = indent + line
		}
	}
	return strings.Join(lines, "\n")
}

// renderSystemMessage routes a non-table message to its type-specific
// renderer. Split out of UpdateContent so the table-reflow path stays clear.
// owner is the ling attribution of a streamed block or tool call. When empty
// the rendering is byte-for-byte what it has always been.
func (c *ChatComponent) renderSystemMessage(message string, msgType MessageType, owner string) string {
	switch msgType {
	case MessageTypeShell:
		// Shell command input styling
		messageStyle := lipgloss.NewStyle().
			Foreground(globalTheme.PromptBorder)
		return messageStyle.Render(fmt.Sprintf("$ %s", message))

	case MessageTypeShellOutput:
		// Streamed output of a running shell command: indented output lines
		// under the `$ command` prompt, never glued onto it.
		return renderShellLines(splitShellLines(message))

	case MessageTypeThinking:
		// Thinking/reasoning content styling
		thinkingStyle := lipgloss.NewStyle().
			Foreground(globalTheme.ThinkingColor)
		attrib := c.lingPrefix(owner)
		builder := NewChatMsgBuilder(attrib + "💭   ")
		// Word wrap and split into lines (c.Width-1 for gutter, -6 for prefix,
		// minus the attribution token when this ling's block is tagged)
		wrapped := wordwrap.String(message, c.Width-7-len(attrib))
		lines := strings.Split(wrapped, "\n")
		for i, line := range lines {
			if i < len(lines)-1 {
				builder.WriteLn(line)
			} else {
				builder.WriteString(line)
			}
		}
		return thinkingStyle.Render(builder.String())

	case MessageTypeUser:
		// User message styling
		messageStyle := lipgloss.NewStyle().
			Foreground(globalTheme.PromptBorder)

		wrapWidth := c.Width - 1 // -1 for gutter
		const indentSpaces = 0
		if wrapWidth > indentSpaces {
			wrapWidth -= indentSpaces
		}
		if wrapWidth < 1 {
			wrapWidth = 1
		}

		wrapped := wordwrap.String(message, wrapWidth)
		userIndent := strings.Repeat(" ", indentSpaces)
		lines := strings.Split(wrapped, "\n")
		for i := range lines {
			lines[i] = userIndent + lines[i]
		}

		return messageStyle.Render(fmt.Sprintf("%s %s", userPrefix, strings.Join(lines, "\n")))

	case MessageTypeAI, MessageTypeAISuccess, MessageTypeAIFailure:
		// Render AI messages with markdown using Type field
		var prefix string
		switch msgType {
		case MessageTypeAISuccess:
			prefix = lipgloss.NewStyle().Bold(true).Render(completeSuccessPrefix)
		case MessageTypeAIFailure:
			prefix = lipgloss.NewStyle().Bold(true).Render(completeFailurePrefix)
		default: // MessageTypeAI (streaming, not finalized)
			prefix = lipgloss.NewStyle().Bold(true).Render(asimiPrefix)
		}
		attrib := c.lingPrefix(owner)
		return prefix + attrib + c.renderMarkdown(message)

	case MessageTypeGreeting:
		builder := NewChatMsgBuilder(greetingPrefix + " ")
		// Word wrap and split into lines (c.Width-1 for gutter, -6 for prefix)
		wrapped := wordwrap.String(message, c.Width-7)
		lines := strings.Split(wrapped, "\n")
		for i, line := range lines {
			if i < len(lines)-1 {
				builder.WriteLn(line)
			} else {
				builder.WriteString(line)
			}
		}
		return c.renderMarkdown(builder.String())

	case MessageTypeMarkdown:
		// Raw markdown re-rendered on every UpdateContent via the shared
		// cached renderer, so it reflows at the live width on resize —
		// exactly like MessageTypeAI.
		attrib := c.lingPrefix(owner)
		return attrib + checkPrefix + " " + c.renderMarkdown(message)
	}

	// Other messages (system, tool calls, etc.)
	attrib := c.lingPrefix(owner)
	messageStyle := lipgloss.NewStyle().
		Foreground(globalTheme.TextColor)
	return messageStyle.Render(wordwrap.String(attrib+message, c.Width-1)) // -1 for gutter
}

// renderMarkdown renders markdown content with glamour
func (c *ChatComponent) renderMarkdown(content string) string {
	if !c.markdownEnabled || c.markdownRenderer == nil {
		return c.renderPlainText(content)
	}

	rendered, err := c.markdownRenderer.Render(content)
	if err != nil {
		// Fallback to plain text on error
		return c.renderPlainText(content)
	}

	// Apply word wrapping to the rendered output.
	// Glamour is configured with WordWrap(0) to disable its internal wrapping,
	// so we wrap here using the current viewport width.
	// wordwrap.String() preserves ANSI escape sequences, allowing proper
	// re-wrapping on terminal resize without recreating the renderer.
	// c.Width-1 for gutter, -2 for padding
	wrapped := wordwrap.String(rendered, c.Width-3)

	return strings.TrimSpace(wrapped)
}

// markdownTableFormat is the generic envelope opt-in. A daemon-side tool that
// wants the TUI to lay its result out as a width-aware markdown table returns
// a JSON object carrying this format rather than a bare value.
const markdownTableFormat = "markdown_table"

// markdownFormat is the result-envelope opt-in for a bare markdown block: the
// TUI renders Content through the shared markdown pipeline.
const markdownFormat = "markdown"

// resultEnvelope is the generic result shape a tool may emit to ask the TUI
// to render it as a markdown table. Columns and rows are plain strings so the
// tool stays free of any layout concern; the TUI owns widths.
type resultEnvelope struct {
	Format  string     `json:"format"`
	Title   string     `json:"title,omitempty"`
	Columns []string   `json:"columns,omitempty"`
	Rows    [][]string `json:"rows,omitempty"`
	Content string     `json:"content,omitempty"` // markdownFormat body
}

// markdownEnvelopeContent returns the markdown carried by a "markdown"
// result envelope, or ok=false for any other result.
func markdownEnvelopeContent(result string) (string, bool) {
	var env resultEnvelope
	if err := json.Unmarshal([]byte(result), &env); err != nil {
		return "", false
	}
	if env.Format != markdownFormat || env.Content == "" {
		return "", false
	}
	return env.Content, true
}

// formatToolResult builds the line shown for a successful tool call. A result
// that opts into markdown_table rendering is laid out as a table sized to the
// component; anything else falls back to the tool's plain Formatted line.
//
// When the result is a table envelope, the returned tableMessage retains the
// raw envelope so the table can be re-laid-out at the live width on later
// renders and resizes.
func (c *ChatComponent) formatToolResult(msg runners.ToolCallSuccessMsg) (string, *tableMessage) {
	var env resultEnvelope
	if err := json.Unmarshal([]byte(msg.Result), &env); err != nil ||
		env.Format != markdownTableFormat || len(env.Columns) == 0 {
		return checkPrefix + " " + msg.Formatted, nil
	}
	table := &tableMessage{Env: env, Fallback: checkPrefix + " " + msg.Formatted}
	return c.renderTableMessage(table, msg.LingID), table
}

// sanitizeTableMessage returns a copy of tm whose raw strings are cleaned at
// the content boundary, before any renderer sees them. A table envelope is
// tool-controlled data (tian_ledger's detail column carries ritual step
// output) and never passes through renderSystemMessage, so it needs its own
// pass through sanitizeMessageContent. The stored envelope is left untouched
// so a later render re-cleans idempotently from the same raw cells.
func sanitizeTableMessage(tm *tableMessage) *tableMessage {
	clean := *tm
	clean.Fallback = sanitizeMessageContent(tm.Fallback)
	clean.Env.Title = sanitizeMessageContent(tm.Env.Title)
	clean.Env.Columns = make([]string, len(tm.Env.Columns))
	for i, c := range tm.Env.Columns {
		clean.Env.Columns[i] = sanitizeMessageContent(c)
	}
	clean.Env.Rows = make([][]string, len(tm.Env.Rows))
	for i, row := range tm.Env.Rows {
		clean.Env.Rows[i] = make([]string, len(row))
		for j, cell := range row {
			clean.Env.Rows[i][j] = sanitizeMessageContent(cell)
		}
	}
	return &clean
}

// renderTableMessage renders a retained table envelope at the live component
// width, degrading to the tool's plain summary when the component is too narrow
// to hold a table. Because it reads c.Width here, every render and resize
// re-lays-out the table from its raw cells.
func (c *ChatComponent) renderTableMessage(tm *tableMessage, owner string) string {
	attrib := c.lingPrefix(owner)
	table, ok := c.markdownTable(tm.Env)
	if !ok {
		return attrib + tm.Fallback
	}
	return attrib + checkPrefix + " " + c.renderMarkdown(table)
}

// markdownTable builds a GitHub-style markdown table whose columns are
// truncated to fit the component. Glamour lays a table out to the natural
// width of its cells and adds 3 framing columns per column plus 1, so the
// total cell budget is capped to keep the rendered table within c.Width-3.
// The live c.Width is read here, so a resize re-lays-out the table.
//
// ok is false when the component is too narrow to hold even one rune per
// column; the caller then falls back rather than emitting a broken table.
func (c *ChatComponent) markdownTable(env resultEnvelope) (string, bool) {
	cols := env.Columns
	n := len(cols)
	budget := c.Width - 3 - (3*n + 1)
	if budget < n {
		return "", false
	}
	widths := columnWidths(cols, env.Rows)

	// Separators require at least one dash; also cap columns to a sane width
	// so a single long column does not starve the rest before shrinking.
	minWidth := budget / n
	if minWidth > 3 {
		minWidth = 3
	}
	shrinkColumns(widths, budget, minWidth)

	var b strings.Builder
	if env.Title != "" {
		b.WriteString("**")
		b.WriteString(env.Title)
		b.WriteString("**\n\n")
	}

	writeRow := func(cells []string) {
		b.WriteString("|")
		for i, w := range widths {
			var cell string
			if i < len(cells) {
				cell = cells[i]
			}
			b.WriteString(" ")
			b.WriteString(mdCell(cell, w))
			b.WriteString(" |")
		}
		b.WriteString("\n")
	}

	writeRow(cols)
	b.WriteString("|")
	for _, w := range widths {
		b.WriteString(strings.Repeat("-", w))
		b.WriteString("|")
	}
	b.WriteString("\n")
	for _, row := range env.Rows {
		writeRow(row)
	}
	return b.String(), true
}

// escapeCell escapes the characters that would break the markdown table
// structure: pipes (which would open a new column) and the newlines that
// strings.Fields has already collapsed to single spaces.
func escapeCell(cell string) string {
	return strings.ReplaceAll(strings.Join(strings.Fields(cell), " "), "|", "\\|")
}

// columnWidths returns the natural content width of each column: the widest of
// its header and every cell, measured in display columns on the escaped cell
// that is actually rendered. Display columns (not rune count) are required
// because wide glyphs — CJK and emoji, which appear in real event `detail`
// text — occupy two columns each.
func columnWidths(cols []string, rows [][]string) []int {
	widths := make([]int, len(cols))
	for i, c := range cols {
		widths[i] = lipgloss.Width(escapeCell(c))
	}
	for _, row := range rows {
		for i := range widths {
			if i >= len(row) {
				continue
			}
			if n := lipgloss.Width(escapeCell(row[i])); n > widths[i] {
				widths[i] = n
			}
		}
	}
	return widths
}

// shrinkColumns narrows the widest column repeatedly until the total fits
// within budget, never below minWidth.
func shrinkColumns(widths []int, budget, minWidth int) {
	total := 0
	for _, w := range widths {
		total += w
	}
	for total > budget {
		widest := 0
		for i := 1; i < len(widths); i++ {
			if widths[i] > widths[widest] {
				widest = i
			}
		}
		if widths[widest] <= minWidth {
			return
		}
		widths[widest]--
		total--
	}
}

// mdCell renders one table cell: flattened and escaped, then truncated to fit
// the column width measured in display columns. Truncation can cut between an
// escape backslash and its pipe, leaving a bare pipe that would open a phantom
// column; such a survivor is swapped for a broken bar (same width) so the row
// keeps its shape.
func mdCell(cell string, width int) string {
	out := strings.TrimRight(truncateDisplay(escapeCell(cell), width), "\\")

	var b strings.Builder
	escaped := false
	for _, r := range out {
		switch {
		case r == '\\':
			escaped = true
		case r == '|' && !escaped:
			r = '¦'
			escaped = false
		default:
			escaped = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// truncateDisplay cuts s to at most width display columns, keeping the head and
// tail around an ellipsis. utils.TruncateMiddle does the cutting but counts
// runes, so its rune budget is stepped down until the rendered width (in display
// columns) fits — otherwise a cell of wide glyphs would overrun its column.
func truncateDisplay(s string, width int) string {
	if lipgloss.Width(s) <= width {
		return s
	}
	if width <= 0 {
		return ""
	}
	lo, hi := 0, len([]rune(s))
	best := ""
	for lo <= hi {
		mid := (lo + hi) / 2
		candidate := utils.TruncateMiddle(s, mid)
		if lipgloss.Width(candidate) <= width {
			best = candidate
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return best
}

func (c *ChatComponent) renderPlainText(content string) string {
	width := c.Width - 3 // -1 for gutter, -2 for padding
	if width < 1 {
		width = 1
	}
	return strings.TrimSpace(wordwrap.String(content, width))
}

// Update handles messages for the chat component
func (c ChatComponent) Update(msg tea.Msg) (ChatComponent, tea.Cmd) {
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case tea.MouseMsg:
		switch msg.Type {
		case tea.MouseWheelUp:
			c.Viewport.ScrollUp(1)
			c.UserScrolled = true // User manually scrolled
		case tea.MouseWheelDown:
			c.Viewport.ScrollDown(1)
			// Check if we're at the bottom after scrolling down
			if c.Viewport.AtBottom() {
				c.UserScrolled = false
			} else {
				c.UserScrolled = true
			}
		case tea.MouseLeft:
			// Start of touch/drag gesture
			if msg.Action == tea.MouseActionPress {
				c.TouchStartY = msg.Y
				c.TouchDragging = true
			} else if msg.Action == tea.MouseActionRelease {
				c.TouchDragging = false
			}
		case tea.MouseMotion:
			// Handle touch drag scrolling
			if c.TouchDragging {
				deltaY := c.TouchStartY - msg.Y
				if deltaY != 0 {
					// Calculate scroll amount based on delta
					scrollLines := deltaY / c.TouchScrollSpeed
					if scrollLines > 0 {
						// Scroll down
						for i := 0; i < scrollLines; i++ {
							c.Viewport.ScrollDown(1)
						}
						// Check if we're at the bottom after scrolling down
						if c.Viewport.AtBottom() {
							c.UserScrolled = false
						} else {
							c.UserScrolled = true
						}
					} else if scrollLines < 0 {
						// Scroll up
						for i := 0; i < -scrollLines; i++ {
							c.Viewport.ScrollUp(1)
						}
						c.UserScrolled = true
					}
					// Update start position for next motion event
					c.TouchStartY = msg.Y
				}
			}
		}
	case tea.KeyMsg:
		// Track keyboard scrolling as well
		switch msg.String() {
		case "up", "k":
			c.Viewport.ScrollUp(1)
			c.UserScrolled = true
		case "down", "j":
			c.Viewport.ScrollDown(1)
			// Check if we're at the bottom after scrolling down
			if c.Viewport.AtBottom() {
				c.UserScrolled = false
			} else {
				c.UserScrolled = true
			}
		case "pgup":
			c.Viewport.HalfPageUp()
			c.UserScrolled = true
		case "pgdown":
			c.Viewport.HalfPageDown()
			// Check if we're at the bottom after page down
			if c.Viewport.AtBottom() {
				c.UserScrolled = false
			} else {
				c.UserScrolled = true
			}
		case "home":
			c.Viewport.GotoTop()
			c.UserScrolled = true
		case "end":
			c.Viewport.GotoBottom()
			// Always enable auto-scroll when user explicitly goes to bottom
			c.UserScrolled = false
		}
	}
	if c.Viewport.AtBottom() && !c.ScrollLocked {
		c.AutoScroll = true
	}
	c.Viewport, cmd = c.Viewport.Update(msg)
	return c, cmd
}

// View renders the chat component
func (c ChatComponent) View() string {
	// Get the viewport content
	viewportContent := c.Viewport.View()

	// Adjust height
	c.Style = c.Style.Height(c.Height)
	c.Viewport.Height = c.Height

	// Add gutter column
	lines := strings.Split(viewportContent, "\n")
	hasScrollback := c.Viewport.YOffset > 0
	hasMoreBelow := !c.Viewport.AtBottom()

	gutterStyle := lipgloss.NewStyle().Foreground(globalTheme.Warning)

	for i := range lines {
		var gutterChar string
		if i == 0 && hasScrollback {
			gutterChar = "⇡"
		} else if i == len(lines)-1 && hasMoreBelow {
			gutterChar = "⇣"
		} else {
			gutterChar = " "
		}
		lines[i] = gutterStyle.Render(gutterChar) + lines[i]
	}

	contentWithGutter := strings.Join(lines, "\n")

	return c.Style.Render(contentWithGutter)
}

// ===== Raw History Management =====

// AddToRawHistory adds an entry to the raw session history with a timestamp
func (c *ChatComponent) AddToRawHistory(prefix, content string) {
	timestamp := time.Now().Format("15:04:05")
	entry := fmt.Sprintf("[%s] %s: %s", timestamp, prefix, content)
	c.rawSessionHistory = append(c.rawSessionHistory, entry)
}

// GetRawHistory returns the raw session history
func (c *ChatComponent) GetRawHistory() []string {
	return c.rawSessionHistory
}

// ClearRawHistory clears the raw session history
func (c *ChatComponent) ClearRawHistory() {
	c.rawSessionHistory = make([]string, 0)
}

// ===== Tool Call Tracking =====

// SetToolCallMessageIndex stores the message index for a tool call ID
func (c *ChatComponent) SetToolCallMessageIndex(toolCallID string, messageIndex int) {
	c.toolCallMessageIndex[toolCallID] = messageIndex
}

// GetToolCallMessageIndex retrieves the message index for a tool call ID
func (c *ChatComponent) GetToolCallMessageIndex(toolCallID string) (int, bool) {
	idx, exists := c.toolCallMessageIndex[toolCallID]
	return idx, exists
}

// DeleteToolCallMessageIndex removes the message index mapping for a tool call ID
func (c *ChatComponent) DeleteToolCallMessageIndex(toolCallID string) {
	delete(c.toolCallMessageIndex, toolCallID)
}

// ClearToolCallMessageIndex clears all tool call message index mappings
func (c *ChatComponent) ClearToolCallMessageIndex() {
	c.toolCallMessageIndex = make(map[string]int)
}

// ===== Tool Call Message Handling =====

// HandleToolCallScheduled handles a scheduled tool call message
func (c *ChatComponent) HandleToolCallScheduled(msg runners.ToolCallScheduledMsg) {
	c.AppendToolCallMessage("📋 " + msg.Formatted)
	idx := len(c.Messages) - 1
	c.Messages[idx].Owner = msg.LingID
	c.Messages[idx].OwnerMinister = msg.MinisterID
	c.SetToolCallMessageIndex(msg.CallID, idx)
}

// HandleToolCallExecuting handles an executing tool call message
func (c *ChatComponent) HandleToolCallExecuting(msg runners.ToolCallExecutingMsg) {
	formatted := "⚙️ " + msg.Formatted
	// Update the existing message if we have its index
	if idx, exists := c.GetToolCallMessageIndex(msg.CallID); exists && idx < len(c.Messages) {
		c.Messages[idx].setContent(formatted)
		if msg.LingID != "" {
			c.Messages[idx].Owner = msg.LingID
			c.Messages[idx].OwnerMinister = msg.MinisterID
		}
		c.contentDirty = true
	} else {
		// Fallback: add a new message if we don't have the index
		c.AppendToolCallMessage(formatted)
		c.Messages[len(c.Messages)-1].Owner = msg.LingID
		c.Messages[len(c.Messages)-1].OwnerMinister = msg.MinisterID
	}
}

// HandleToolCallSuccess handles a successful tool call message
func (c *ChatComponent) HandleToolCallSuccess(msg runners.ToolCallSuccessMsg) {
	md, isMD := markdownEnvelopeContent(msg.Result)
	formatted, table := c.formatToolResult(msg)
	if isMD {
		formatted = md // raw; rendered by renderSystemMessage on every pass
	}

	// Update the existing message if we have its index
	if idx, exists := c.GetToolCallMessageIndex(msg.CallID); exists && idx < len(c.Messages) {
		c.Messages[idx].setContent(formatted)
		c.Messages[idx].Table = table
		if msg.LingID != "" {
			c.Messages[idx].Owner = msg.LingID
			c.Messages[idx].OwnerMinister = msg.MinisterID
		}
		if isMD {
			c.Messages[idx].Type = MessageTypeMarkdown
		} else {
			c.Messages[idx].Type = MessageTypeSystem
		}
		c.contentDirty = true
		// Clean up the index mapping
		c.DeleteToolCallMessageIndex(msg.CallID)
	} else if table != nil {
		// Fallback: append a new message retaining the raw envelope so the
		// table re-lays-out on later renders and resizes.
		c.Messages = append(c.Messages, ChatMessage{
			Content: formatted, Indent: c.Indent, Type: MessageTypeSystem, Table: table,
			Owner: msg.LingID, OwnerMinister: msg.MinisterID,
		})
		if !c.ScrollLocked {
			c.AutoScroll = true
			c.UserScrolled = false
		}
		c.contentDirty = true
	} else if isMD {
		// Fallback: append the raw markdown so it re-renders at the live width.
		c.Messages = append(c.Messages, ChatMessage{
			Content: md, Indent: c.Indent, Type: MessageTypeMarkdown,
			Owner: msg.LingID, OwnerMinister: msg.MinisterID,
		})
		if !c.ScrollLocked {
			c.AutoScroll = true
			c.UserScrolled = false
		}
		c.contentDirty = true
	} else {
		// Fallback: add a new message if we don't have the index
		c.AppendToolCallMessage(formatted)
		c.Messages[len(c.Messages)-1].Owner = msg.LingID
		c.Messages[len(c.Messages)-1].OwnerMinister = msg.MinisterID
	}
}

// HandleToolCallError handles a failed tool call message. The stated reason is
// rendered on the line: a failed call whose error is invisible tells the Ruler
// nothing about what went wrong.
func (c *ChatComponent) HandleToolCallError(msg runners.ToolCallErrorMsg) {
	icon := "⁉️"
	if strings.Contains(msg.Error, "command denied by user") {
		icon = "⛔︎"
	}
	c.setToolCallLine(msg.CallID, msg.LingID, msg.MinisterID, icon+" "+withReason(msg.Formatted, msg.Error))
}

// HandleRulerRevision settles the scheduled tool call a Ruler revision
// interrupted with the ✎ revision notice: the Ruler decided, the call did not
// fail.
func (c *ChatComponent) HandleRulerRevision(msg court.RulerRevisionMsg) {
	c.setToolCallLine(msg.CallID, "", "", court.RulerRevisionPrefix+" "+msg.Message)
}

// reasonChatLimit bounds what withReason appends to the chat line. A failed
// tool call's error can carry the whole input verbatim (the failed `given` path
// formats an elided line but reports "given %q failed: …"), so appending it
// unbounded would undo that elision and flood the frame with a heredoc. The
// full text stays in msg.Error/msg.Input for the raw history; only the rendered
// line is bounded.
const reasonChatLimit = 200

// withReason appends a tool call's stated error to its formatted line, unless
// the formatted text already carries it. The appended reason is bounded with
// TruncateMiddle — head and tail both survive, so a cause at the end of a long
// error is still readable.
func withReason(formatted, reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" || strings.Contains(formatted, reason) {
		return formatted
	}
	return formatted + ": " + utils.TruncateMiddle(reason, reasonChatLimit)
}

// setToolCallLine replaces an already-scheduled tool call line with formatted,
// or appends it when the call was never scheduled here.
func (c *ChatComponent) setToolCallLine(callID, lingID, ministerID, formatted string) {
	// Update the existing message if we have its index
	if idx, exists := c.GetToolCallMessageIndex(callID); exists && idx < len(c.Messages) {
		c.Messages[idx].setContent(formatted)
		if lingID != "" {
			c.Messages[idx].Owner = lingID
			c.Messages[idx].OwnerMinister = ministerID
		}
		c.contentDirty = true
		// Clean up the index mapping
		c.DeleteToolCallMessageIndex(callID)
	} else {
		// Fallback: add a new message if we don't have the index
		c.AppendToolCallMessage(formatted)
		c.Messages[len(c.Messages)-1].Owner = lingID
		c.Messages[len(c.Messages)-1].OwnerMinister = ministerID
	}
}

// HandleToolCallAborted handles an aborted tool call message (e.g., due to sandbox restart)
func (c *ChatComponent) HandleToolCallAborted(msg runners.ToolCallAbortedMsg) {
	formatted := "🚫 " + msg.Formatted
	// Update the existing message if we have its index
	if idx, exists := c.GetToolCallMessageIndex(msg.CallID); exists && idx < len(c.Messages) {
		c.Messages[idx].setContent(formatted)
		if msg.LingID != "" {
			c.Messages[idx].Owner = msg.LingID
			c.Messages[idx].OwnerMinister = msg.MinisterID
		}
		c.contentDirty = true
		// Clean up the index mapping
		c.DeleteToolCallMessageIndex(msg.CallID)
	} else {
		// Fallback: add a new message if we don't have the index
		c.AppendToolCallMessage(formatted)
		c.Messages[len(c.Messages)-1].Owner = msg.LingID
		c.Messages[len(c.Messages)-1].OwnerMinister = msg.MinisterID
	}
}
func (c *ChatComponent) AddMarkdownMessage(message string) {
	c.AddMessage(c.renderMarkdown(message))
}

// AddGreetingMessage adds a greeting/onboarding message rendered as a
// markdown block with the 🏯 prefix, matching AI output rendering style.
func (c *ChatComponent) AddGreetingMessage(message string) {
	c.Messages = append(c.Messages, ChatMessage{Content: message, Indent: 0, Type: MessageTypeGreeting})
	c.UpdateContent()
	if !c.ScrollLocked {
		c.AutoScroll = true
		c.UserScrolled = false
	}
}

// UpdateLastToolCallEmoji finds the last tool call message containing the given command
// and updates its emoji. Returns true if a message was found and updated.
func (c *ChatComponent) UpdateLastToolCallEmoji(command string, newEmoji string) bool {
	// Search from the end of messages to find the most recent matching tool call
	searchPattern := "$ " + command
	for i := len(c.Messages) - 1; i >= 0; i-- {
		msg := c.Messages[i].Content
		// Check if this message contains the command (tool call messages have "$ <command>")
		if strings.Contains(msg, searchPattern) {
			// Update the emoji at the start of the message
			// Tool call messages start with an emoji followed by space
			if len(msg) > 0 {
				// Find the first space to locate the emoji
				spaceIdx := strings.Index(msg, " ")
				if spaceIdx > 0 {
					// Replace the emoji (everything before the first space)
					c.Messages[i].setContent(newEmoji + msg[spaceIdx:])
					c.UpdateContent()
					return true
				}
			}
		}
	}
	return false
}

// formatToolCallByName formats a tool call when only the tool name is available (e.g., resume)
func formatToolCallByName(toolName, icon string, input, result string, err error) string {
	display := result
	if err != nil {
		display = err.Error()
	}
	return fmt.Sprintf("%s %s: %s", icon, toolName, truncateSnippet(display, 120))
}
