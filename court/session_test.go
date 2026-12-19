package court

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"log/slog"

	"github.com/afittestide/asimi/court/tools"
	internalconfig "github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/mocks"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/bytedance/sonic"
	"github.com/bytedance/sonic/encoder"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockTool is a simple tool for testing
type mockTool struct {
	name   string
	output string
	called atomic.Bool
}

func (t *mockTool) Name() string        { return t.name }
func (t *mockTool) Description() string { return "A mock tool for testing" }
func (t *mockTool) Call(ctx context.Context, input string) (string, error) {
	t.called.Store(true)
	return t.output, nil
}
func (t *mockTool) Format(input, result string, err error) string {
	if err != nil {
		return t.name + " error"
	}
	return t.name + " ok"
}
func (t *mockTool) ParameterSchema() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{},
	}
}

// msgContentStr extracts the string content from a schemas.ChatMessage.
// Returns empty string if no content is set.
func msgContentStr(msg schemas.ChatMessage) string {
	if msg.Content != nil && msg.Content.ContentStr != nil {
		return *msg.Content.ContentStr
	}
	return ""
}

func TestNewSession(t *testing.T) {
	t.Parallel()

	cfg := &SessionConfig{
		LLM: internalconfig.LLMConfig{
			Provider: "test",
			Model:    "test-model",
		},
	}

	sess, err := NewSession(nil, cfg, nil, nil, func(any) {}, "You are a test assistant", "")
	require.NoError(t, err)

	assert.NotEmpty(t, sess.ID)
	assert.NotNil(t, sess.toolCatalog)
	assert.NotNil(t, sess.scheduler)

	// Should have system message
	require.NotEmpty(t, sess.messages)
	assert.Equal(t, schemas.ChatMessageRoleSystem, sess.messages[0].Role)
}

func TestNewSession_DefaultMaxTurns(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, nil, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	assert.Equal(t, 999, sess.config.MaxTurns)
}

func TestNewSession_WithTools(t *testing.T) {
	t.Parallel()

	tools := []Tool{
		&mockTool{name: "test_tool", output: "tool output"},
	}

	sess, err := NewSession(nil, nil, tools, nil, func(any) {}, "", "")
	require.NoError(t, err)

	assert.Len(t, sess.toolDefs, 1)
	assert.Len(t, sess.toolCatalog, 1)
	assert.Contains(t, sess.toolCatalog, "test_tool")
}

func TestSession_AskWithStreaming_NoTools(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	var streamTexts []string
	var streamReasonings []string
	sess.SetNotify(func(msg any) {
		if m, ok := msg.(StreamChunkMsg); ok {
			if m.Text != "" {
				streamTexts = append(streamTexts, m.Text)
			}
			if m.Reasoning != "" {
				streamReasonings = append(streamReasonings, m.Reasoning)
			}
		}
	}, "test-channel")

	ctx := context.Background()
	resp, err := sess.AskWithStreaming(ctx, "Hello", nil)
	require.NoError(t, err)

	assert.NotEmpty(t, resp)
	assert.NotEmpty(t, streamTexts, "should have received streaming text chunks")
}

func TestSession_AskWithStreaming_WithResponse(t *testing.T) {
	mockLLM := mocks.NewLLMProviderWithChunks([]mocks.StreamingChunk{
		{Content: "Hello "},
		{Content: "world!", FinishReason: "stop"},
	})

	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	ctx := context.Background()
	resp, err := sess.AskWithStreaming(ctx, "Say hello", nil)
	require.NoError(t, err)

	assert.Equal(t, "Hello world!", resp)
}

func TestSession_AskWithStreaming_StreamsChunks(t *testing.T) {
	mockLLM := mocks.NewLLMProviderWithChunks([]mocks.StreamingChunk{
		{Content: "Part1 "},
		{Content: "Part2 "},
		{Content: "Part3", FinishReason: "stop"},
	})

	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	var streamTexts []string
	sess.SetNotify(func(msg any) {
		if m, ok := msg.(StreamChunkMsg); ok {
			if m.Text != "" {
				streamTexts = append(streamTexts, m.Text)
			}
		}
	}, "test-channel")

	ctx := context.Background()
	resp, err := sess.AskWithStreaming(ctx, "Give me a response", nil)
	require.NoError(t, err)

	assert.Equal(t, "Part1 Part2 Part3", resp)
	assert.Len(t, streamTexts, 3, "should have received exactly 3 streaming text chunks")
}

// TestSession_AskWithStreaming_StreamsReasoningChunks verifies that deltas
// carrying both reasoning and content emit a single StreamChunkMsg with
// Reasoning and Text populated independently (not concatenated).
func TestSession_AskWithStreaming_StreamsReasoningChunks(t *testing.T) {
	mockLLM := mocks.NewLLMProviderWithChunks([]mocks.StreamingChunk{
		{Reasoning: "I think... "},
		{Content: "Here is the answer."},
		{Reasoning: " More reasoning.", Content: " More content.", FinishReason: "stop"},
	})

	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	var streamTexts, streamReasonings []string
	sess.SetNotify(func(msg any) {
		if m, ok := msg.(StreamChunkMsg); ok {
			if m.Text != "" {
				streamTexts = append(streamTexts, m.Text)
			}
			if m.Reasoning != "" {
				streamReasonings = append(streamReasonings, m.Reasoning)
			}
		}
	}, "test-channel")

	ctx := context.Background()
	resp, err := sess.AskWithStreaming(ctx, "Give me a response", nil)
	require.NoError(t, err)

	assert.Equal(t, "Here is the answer. More content.", resp)
	assert.Len(t, streamTexts, 2, "should have received exactly 2 text chunks")
	assert.Len(t, streamReasonings, 2, "should have received exactly 2 reasoning chunks")
	assert.Equal(t, []string{"I think... ", " More reasoning."}, streamReasonings)
	assert.Equal(t, []string{"Here is the answer.", " More content."}, streamTexts)
}

// TestSession_UsageTotalsSumAcrossResponses verifies the session's cumulative
// usage counters: every response adds its provider-reported tokens, including
// streamed usage that arrives on a separate chunk without choices.
func TestSession_UsageTotalsSumAcrossResponses(t *testing.T) {
	mockLLM := mocks.NewLLMProviderWithChunks([]mocks.StreamingChunk{
		{Content: "Hello ", FinishReason: "stop"},
	})
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	ctx := context.Background()

	// First turn: usage rides the last chunk (mock sets 100/50 by default).
	_, err = sess.AskWithStreaming(ctx, "Hello", nil)
	require.NoError(t, err)
	assert.Equal(t, 100, sess.TotalInputTokens())
	assert.Equal(t, 50, sess.TotalOutputTokens())
	assert.Greater(t, sess.TotalModelTime(), time.Duration(0), "model time should be recorded")

	// Second turn: usage arrives on a separate chunk without any choices,
	// like some providers send it after the final content chunk.
	usageOnly := &choicelessUsageProvider{MockProvider: *mockLLM, usage: &schemas.BifrostLLMUsage{PromptTokens: 130, CompletionTokens: 45}}
	sess.model = usageOnly

	_, err = sess.AskWithStreaming(ctx, "More", nil)
	require.NoError(t, err)
	sess.model = mockLLM
	assert.Equal(t, 230, sess.TotalInputTokens(), "100+130 input tokens")
	assert.Equal(t, 95, sess.TotalOutputTokens(), "50+45 output tokens")
}

// choicelessUsageProvider delivers content chunks without usage, then a
// final chunk carrying only usage (no choices) — the way some providers
// report streamed usage after the last content chunk. It exercises the
// choice-less usage branch in doGenerateLLMResponse's stream loop.
type choicelessUsageProvider struct {
	mocks.MockProvider
	usage *schemas.BifrostLLMUsage
}

func (p *choicelessUsageProvider) ChatCompletionStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	ch, bifrostErr := p.MockProvider.ChatCompletionStreamRequest(ctx, req)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	out := make(chan *schemas.BifrostStreamChunk)
	go func() {
		defer close(out)
		for chunk := range ch {
			// Strip usage the inner mock attaches to its last content chunk
			// so usage arrives only on the choice-less chunk below.
			if chunk.BifrostChatResponse != nil {
				chunk.BifrostChatResponse.Usage = nil
			}
			out <- chunk
		}
		out <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{Usage: p.usage}}
	}()
	return out, nil
}

// TestSession_ModelTimeSumsFailedAndSuccessfulRequests verifies that every
// provider request adds wall time, even one that ends in error.
func TestSession_ModelTimeSumsFailedAndSuccessfulRequests(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	ctx := context.Background()
	first := sess.TotalModelTime()
	_, err = sess.AskWithStreaming(ctx, "Hello", nil)
	require.NoError(t, err)
	second := sess.TotalModelTime()
	assert.Greater(t, second, first, "a successful request adds model time")

	mockLLM.SetError(&schemas.BifrostError{})
	_, err = sess.AskWithStreaming(ctx, "Again", nil)
	require.Error(t, err)
	assert.Greater(t, sess.TotalModelTime(), second, "a failed request still spends wall time")
}

// TestRitualRunner_CollectStepUsage verifies that the runner folds the step
// session's model time and token totals into the execution's cumulative
// stats, and that a re-run (retry) adds only its delta.
func TestRitualRunner_CollectStepUsage(t *testing.T) {
	prov := mocks.NewLLMProvider()
	sess, err := NewSession(prov, &SessionConfig{}, nil, nil, func(any) {}, "You are a test assistant", "test-channel")
	require.NoError(t, err)

	runner := &RitualRunner{logger: slog.Default()}
	exec := &RitualExecution{
		EdictID:     1,
		CurrentStep: 0,
		stepStates: []RitualStepState{
			{Name: "work", Session: sess},
		},
	}

	// No session yet: no usage collected.
	emptyExec := &RitualExecution{EdictID: 1, CurrentStep: 0, stepStates: []RitualStepState{{Name: "work"}}}
	runner.collectStepUsage(emptyExec)
	assert.Equal(t, time.Duration(0), emptyExec.modelTime)
	assert.Equal(t, 0, emptyExec.inputTokens)
	assert.Equal(t, 0, emptyExec.outputTokens)

	// Run one turn against the mock (usage defaults 100/50 per response).
	_, err = sess.AskWithStreaming(context.Background(), "do the work", nil)
	require.NoError(t, err)

	runner.collectStepUsage(exec)
	assert.Equal(t, 100, exec.inputTokens)
	assert.Equal(t, 50, exec.outputTokens)
	assert.Greater(t, exec.modelTime, time.Duration(0), "step model time is collected")

	// Collecting again without new requests must not double-count.
	runner.collectStepUsage(exec)
	assert.Equal(t, 100, exec.inputTokens)
	assert.Equal(t, 50, exec.outputTokens)

	// A re-run (retry) adds only its delta: one more response of 100/50.
	_, err = sess.AskWithStreaming(context.Background(), "retry the work", nil)
	require.NoError(t, err)
	runner.collectStepUsage(exec)
	assert.Equal(t, 200, exec.inputTokens)
	assert.Equal(t, 100, exec.outputTokens)
}

// TestRitualRunner_WaitForZhengmingAccumulatesRulerWait verifies that the
// time spent blocked in waitForZhengming is recorded on the execution and
// summed across pauses.
func TestRitualRunner_WaitForZhengmingAccumulatesRulerWait(t *testing.T) {
	db := setupRitualTestDB(t)

	runner := &RitualRunner{logger: slog.Default(), db: db}
	exec := &RitualExecution{ID: "exec-rulerwait", RitualName: "wait", EdictID: 1, CurrentStep: 0}

	firstPause := 15 * time.Millisecond
	secondPause := 10 * time.Millisecond
	calls := 0
	runner.waitZhengming = func(ctx context.Context, requestID string) (string, error) {
		calls++
		switch calls {
		case 1:
			time.Sleep(firstPause)
		case 2:
			time.Sleep(secondPause)
		}
		return "answer", nil
	}

	_, err := runner.waitForZhengming(context.Background(), exec, "req-1")
	require.NoError(t, err)
	assert.GreaterOrEqual(t, exec.rulerWait, firstPause, "first pause is recorded")

	_, err = runner.waitForZhengming(context.Background(), exec, "req-2")
	require.NoError(t, err)
	assert.GreaterOrEqual(t, exec.rulerWait, firstPause+secondPause, "pauses are summed")
}

// TestRitualRunner_SummaryMessageIncludesUsageBreakdown verifies the
// ritual_completed message the renderers consume: total duration first,
// then ruler-wait, model time, and token totals from the execution.
func TestRitualRunner_SummaryMessageIncludesUsageBreakdown(t *testing.T) {
	db := setupRitualTestDB(t)

	runner := &RitualRunner{logger: slog.Default(), db: db}
	exec := &RitualExecution{ID: "exec-summary", RitualName: "wait", EdictID: 1, CurrentStep: 0}

	runner.waitZhengming = func(ctx context.Context, requestID string) (string, error) {
		time.Sleep(5 * time.Millisecond)
		return "answer", nil
	}
	_, err := runner.waitForZhengming(context.Background(), exec, "req-1")
	require.NoError(t, err)

	var got string
	exec.notify = func(msg any) {
		if m, ok := msg.(RitualStepMsg); ok && m.Status == "ritual_completed" {
			got = m.Message
		}
	}
	exec.def = &RitualDef{Steps: []RitualStep{{Name: "work"}}}

	duration := time.Since(exec.CreatedAt).Round(time.Millisecond)
	msg := summaryMessage(exec, duration)
	assert.Contains(t, msg, duration.String(), "total duration leads the summary")
	assert.Contains(t, msg, fmt.Sprintf("ruler-wait %s", exec.rulerWait.Round(time.Millisecond)))
	assert.Contains(t, msg, fmt.Sprintf("model time %s", exec.modelTime.Round(time.Millisecond)))
	assert.Contains(t, msg, fmt.Sprintf("tokens %d in/%d out", exec.inputTokens, exec.outputTokens))

	exec.Notify(RitualStepMsg{
		StepIndex: len(exec.def.Steps),
		Status:    "ritual_completed",
		Message:   msg,
	})
	assert.Equal(t, msg, got, "notification carries the breakdown to the renderers")
}

func TestSession_AskWithStreaming_WithToolExecution(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	tool := &mockTool{name: "get_weather", output: `{"temp": 72, "condition": "sunny"}`}

	sess, err := NewSession(mockLLM, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	// Verify tool is registered
	assert.Contains(t, sess.toolCatalog, "get_weather")

	ctx := context.Background()
	resp, err := sess.AskWithStreaming(ctx, "What's the weather?", nil)
	require.NoError(t, err)

	assert.NotEmpty(t, resp)
	// Tool was registered but mock LLM doesn't call tools - that's expected
	// The important thing is that the session handles tools correctly
}

func TestSession_AskWithStreaming_WithContextFiles(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	ctx := context.Background()
	contextFiles := map[string]string{
		"test.txt": "This is the file content",
	}
	resp, err := sess.AskWithStreaming(ctx, "Summarize this file", contextFiles)
	require.NoError(t, err)

	assert.NotEmpty(t, resp)
	// Context files are incorporated into the prompt for this request
	// The HasContextFiles would be true only after AddContextFile is called
}

func TestSession_EnsureToolCallIDsBeforeAppend(t *testing.T) {
	t.Skip("requires mock bifrost client for LLM responses")
}

func TestSession_CheckToolCallLoop(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	args := `{"path":"test.txt"}`

	// First call - not a loop
	assert.False(t, sess.checkToolCallLoop("read_file", args))
	assert.Equal(t, 1, sess.toolCallRepetitionCount)

	// Second identical call - still not a loop
	assert.False(t, sess.checkToolCallLoop("read_file", args))
	assert.Equal(t, 2, sess.toolCallRepetitionCount)

	// Third identical call - now it's a loop (threshold is 3)
	assert.True(t, sess.checkToolCallLoop("read_file", args))
	// After loop detection, counters are reset for fresh attempt
	assert.Equal(t, 0, sess.toolCallRepetitionCount)
	assert.Equal(t, "", sess.lastToolCallKey)
	assert.Equal(t, 1, sess.toolCallLoopHits)
}

func TestSession_CheckToolCallLoop_DifferentCalls(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// Different calls should reset the counter
	assert.False(t, sess.checkToolCallLoop("read_file", `{"path":"a.txt"}`))
	assert.False(t, sess.checkToolCallLoop("read_file", `{"path":"b.txt"}`))
	assert.False(t, sess.checkToolCallLoop("write_file", `{"path":"c.txt"}`))

	// Counter should be 1 after each different call
	assert.Equal(t, 1, sess.toolCallRepetitionCount)
}

func TestSession_RegisterCourtTools(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	initialToolCount := len(sess.toolDefs)

	tools := []Tool{
		&mockTool{name: "tool1"},
		&mockTool{name: "tool2"},
	}
	sess.RegisterCourtTools(tools)

	assert.Equal(t, initialToolCount+2, len(sess.toolDefs))
	assert.Contains(t, sess.toolCatalog, "tool1")
	assert.Contains(t, sess.toolCatalog, "tool2")
}

// Re-registering a tool must replace its catalog entry and def in place so a
// session handed a refreshed tool set never accumulates duplicate definitions.
func TestSession_RegisterCourtTools_ReplacesInPlace(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	sess.RegisterCourtTools([]Tool{&mockTool{name: "runtime_tool", output: "stale"}})
	before := len(sess.toolDefs)

	refreshed := &mockTool{name: "runtime_tool", output: "fresh"}
	sess.RegisterCourtTools([]Tool{refreshed})

	assert.Equal(t, before, len(sess.toolDefs), "re-registration must not append a duplicate def")
	tool, ok := sess.toolCatalog["runtime_tool"].(*mockTool)
	require.True(t, ok)
	assert.Same(t, refreshed, tool, "catalog entry must hold the refreshed instance")
}

// A runtime re-registration runs concurrently with the streaming goroutine
// reading toolDefs/toolCatalog. This exercises both sides under -race; it must
// not report a race.
func TestSession_RegisterCourtTools_ConcurrentWithReaders(t *testing.T) {
	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	sess.RegisterCourtTools([]Tool{&mockTool{name: "runtime_tool"}})

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Writer: stands in for any late-bound tool refresh.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			sess.RegisterCourtTools([]Tool{&mockTool{name: "runtime_tool", output: "fresh"}})
		}
		close(stop)
	}()

	// Reader: mirrors the streaming paths that snapshot defs, count their
	// tokens, and resolve a tool by name.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			sess.toolDefsSnapshot()
			sess.updateTokenCounts()
			_, _ = sess.lookupTool("runtime_tool")
		}
	}()

	wg.Wait()
}

func TestSession_Messages(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "system prompt", "")
	require.NoError(t, err)

	messages := sess.Messages()
	require.NotEmpty(t, messages)
	assert.Equal(t, schemas.ChatMessageRoleSystem, messages[0].Role)
}

func TestSession_AddMessage(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	initialLen := len(sess.messages)
	sess.AddMessage(schemas.ChatMessageRoleUser, "Hello")

	assert.Equal(t, initialLen+1, len(sess.messages))
	lastMsg := sess.messages[len(sess.messages)-1]
	assert.Equal(t, schemas.ChatMessageRoleUser, lastMsg.Role)
}

func TestBuildPromptWithContext_NoContext(t *testing.T) {
	t.Parallel()

	result := buildPromptWithContext("simple prompt", nil)
	assert.Equal(t, "simple prompt", result)
}

func TestBuildPromptWithContext_WithContext(t *testing.T) {
	t.Parallel()

	context := map[string]string{
		"file.txt": "file content",
	}
	result := buildPromptWithContext("analyze this", context)

	assert.Contains(t, result, "file.txt")
	assert.Contains(t, result, "file content")
	assert.Contains(t, result, "analyze this")
}

func TestCoreToolScheduler_Schedule(t *testing.T) {
	t.Parallel()

	var notified atomic.Bool
	notify := func(msg any) {
		notified.Store(true)
	}

	scheduler := runners.NewCoreToolScheduler(notify)
	tool := &mockTool{name: "test", output: "result"}

	ch := scheduler.Schedule(context.Background(), tool, "{}")
	result := <-ch

	assert.NoError(t, result.Error)
	assert.Equal(t, "result", result.Output)
	assert.True(t, tool.called.Load())
	assert.True(t, notified.Load())
}

func TestSession_StreamBufferMethods(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// Initially empty
	assert.Empty(t, sess.getStreamBuffer())

	// Write to buffer
	sess.accumulatedContent.WriteString("hello ")
	sess.accumulatedContent.WriteString("world")
	assert.Equal(t, "hello world", sess.getStreamBuffer())

	// Reset buffer
	sess.resetStreamBuffer()
	assert.Empty(t, sess.getStreamBuffer())
}

func TestSession_ProcessToolCalls_UnknownTool(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	toolCalls := []schemas.ChatAssistantMessageToolCall{{
		ID:   strPtr("tc1"),
		Type: strPtr("function"),
		Function: schemas.ChatAssistantMessageToolCallFunction{
			Name:      strPtr("unknown_tool"),
			Arguments: "{}",
		},
	}}

	messages, shouldReturn := sess.processToolCalls(context.Background(), toolCalls)

	assert.False(t, shouldReturn)
	require.Len(t, messages, 1)

	// Check error response
	content := msgContentStr(messages[0])
	assert.Contains(t, content, "unknown tool")
}

func TestSession_ProcessToolCalls_ContextCancellation(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// Create cancelled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	toolCalls := []schemas.ChatAssistantMessageToolCall{{
		ID:   strPtr("tc1"),
		Type: strPtr("function"),
		Function: schemas.ChatAssistantMessageToolCallFunction{
			Name:      strPtr("some_tool"),
			Arguments: "{}",
		},
	}}

	messages, shouldReturn := sess.processToolCalls(ctx, toolCalls)

	assert.True(t, shouldReturn)
	require.NotEmpty(t, messages)

	// Should have abort response
	content := msgContentStr(messages[0])
	assert.Contains(t, content, "aborted")
}

// --- Additional tests for full coverage ---

func TestSession_AddTools(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	tools := []Tool{&mockTool{name: "added_tool"}}
	sess.AddTools(tools)

	assert.Contains(t, sess.toolCatalog, "added_tool")
}

// TestSession_SetNotify_UpdatesScheduler verifies that SetNotify updates both
// the session's notify and the scheduler's notify (fixes tool call notifications)
func TestSession_SetNotify_UpdatesScheduler(t *testing.T) {
	t.Parallel()

	// Create session with nil notify
	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, nil, "", "")
	require.NoError(t, err)

	// Verify both start as nil
	assert.Nil(t, sess.notify)

	// Set notify via SetNotify method
	var called bool
	sess.SetNotify(func(msg any) {
		called = true
	}, "")

	// Verify session notify is set
	assert.NotNil(t, sess.notify)

	// Verify the notify function works when called
	sess.notify("test")
	assert.True(t, called, "notify function should be callable after SetNotify")
}

// TestSession_ToolCallNotifications verifies that tool execution sends proper
// notifications through the stream (ToolCallExecutingMsg, ToolCallSuccessMsg)
func TestSession_ToolCallNotifications(t *testing.T) {
	t.Skip("requires mock bifrost client for LLM responses")
}

func TestEnsureToolCallID_ExistingID(t *testing.T) {
	t.Parallel()

	tc := &schemas.ChatAssistantMessageToolCall{
		ID: strPtr("existing-id"),
		Function: schemas.ChatAssistantMessageToolCallFunction{
			Name: strPtr("test"),
		},
	}

	result := ensureToolCallID(tc, 0)
	assert.Equal(t, "existing-id", result)
	assert.Equal(t, "existing-id", *tc.ID)
}

func TestEnsureToolCallID_GeneratesSyntheticID(t *testing.T) {
	t.Parallel()

	tc := &schemas.ChatAssistantMessageToolCall{
		ID: strPtr(""), // Empty ID
		Function: schemas.ChatAssistantMessageToolCallFunction{
			Name: strPtr("test"),
		},
	}

	result := ensureToolCallID(tc, 0)
	assert.NotEmpty(t, result)
	assert.Contains(t, result, "synthetic_")
	assert.Equal(t, result, *tc.ID) // Should be set on the struct
}

func TestHasToolCallResponse_Found(t *testing.T) {
	t.Parallel()

	toolMessages := []schemas.ChatMessage{{
		Role:            schemas.ChatMessageRoleTool,
		Content:         textContent("result"),
		ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: strPtr("tc1")},
	}}

	assert.True(t, hasToolCallResponse(toolMessages, "tc1"))
}

func TestHasToolCallResponse_NotFound(t *testing.T) {
	t.Parallel()

	toolMessages := []schemas.ChatMessage{{
		Role:            schemas.ChatMessageRoleTool,
		Content:         textContent("result"),
		ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: strPtr("tc1")},
	}}

	assert.False(t, hasToolCallResponse(toolMessages, "tc2"))
}

func TestHasToolCallResponse_EmptyMessages(t *testing.T) {
	t.Parallel()

	assert.False(t, hasToolCallResponse(nil, "tc1"))
	assert.False(t, hasToolCallResponse([]schemas.ChatMessage{}, "tc1"))
}

func TestHasToolCallResponse_NonToolMessage(t *testing.T) {
	t.Parallel()

	messages := []schemas.ChatMessage{{
		Role:    schemas.ChatMessageRoleUser,
		Content: textContent("hello"),
	}}

	assert.False(t, hasToolCallResponse(messages, "tc1"))
}

func TestSession_AppendMessage_NilChoice(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	initialLen := len(sess.messages)
	sess.appendMessage(nil)

	// Should not add anything for nil choice
	assert.Equal(t, initialLen, len(sess.messages))
}

func TestSession_AppendMessage_EmptyContent(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	initialLen := len(sess.messages)
	sess.appendMessage(&responseChoice{Content: "   "}) // Only whitespace

	// Should not add message with only whitespace
	assert.Equal(t, initialLen, len(sess.messages))
}

func TestSession_SetLingAttributionPropagatesToScheduler(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var msgs []any
	notify := func(m any) {
		mu.Lock()
		msgs = append(msgs, m)
		mu.Unlock()
	}
	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, notify, "e1122", "")
	require.NoError(t, err)
	require.NotNil(t, sess.scheduler)

	sess.SetLingAttribution("ling-42", "forge")

	ch := sess.scheduler.Schedule(context.Background(), &noopTool{}, "{}")
	<-ch

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, msgs)
	var sawAttributed bool
	for _, m := range msgs {
		if v, ok := m.(runners.ToolCallScheduledMsg); ok {
			assert.Equal(t, "ling-42", v.LingID)
			assert.Equal(t, "forge", v.MinisterID)
			sawAttributed = true
		}
	}
	assert.True(t, sawAttributed)
}

type noopTool struct{}

func (n *noopTool) Name() string                                           { return "noop" }
func (n *noopTool) Description() string                                    { return "noop" }
func (n *noopTool) Call(ctx context.Context, input string) (string, error) { return "ok", nil }
func (n *noopTool) Format(input, result string, err error) string          { return "noop" }
func (n *noopTool) ParameterSchema() map[string]any                        { return nil }

func TestSession_AppendMessage_WithToolCalls(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	initialLen := len(sess.messages)
	sess.appendMessage(&responseChoice{
		Content: "",
		ToolCalls: []schemas.ChatAssistantMessageToolCall{{
			ID:   strPtr("tc1"),
			Type: strPtr("function"),
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      strPtr("test"),
				Arguments: "{}",
			},
		}},
	})

	// Should add message with tool calls even without content
	assert.Equal(t, initialLen+1, len(sess.messages))
}

func TestSession_AppendMessage_WithInvalidToolCalls(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	initialLen := len(sess.messages)
	sess.appendMessage(&responseChoice{
		Content: "text",
		ToolCalls: []schemas.ChatAssistantMessageToolCall{
			{ID: strPtr("tc1"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: nil}},        // nil Name
			{ID: strPtr("tc2"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("")}}, // empty name
		},
	})

	// Should add message with content and tool calls (appendMessage stores them as-is;
	// filtering happens in processToolCalls)
	assert.Equal(t, initialLen+1, len(sess.messages))
	lastMsg := sess.messages[len(sess.messages)-1]
	assert.NotNil(t, lastMsg.Content)
	assert.NotNil(t, lastMsg.ChatAssistantMessage)
	assert.Len(t, lastMsg.ChatAssistantMessage.ToolCalls, 2)
}

func TestNewSession_WithProvidedScheduler(t *testing.T) {
	t.Parallel()

	customScheduler := runners.NewCoreToolScheduler(func(any) {})
	sess, err := NewSession(nil, &SessionConfig{}, nil, customScheduler, func(any) {}, "", "")
	require.NoError(t, err)

	assert.Equal(t, customScheduler, sess.scheduler)
}

func TestSession_AskWithStreaming_LLMError(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	mockLLM.SetError(&schemas.BifrostError{
		Error: &schemas.ErrorField{Message: "API error: rate limited"},
	})

	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	sess.SetNotify(func(msg any) {
		if _, ok := msg.(StreamErrorMsg); ok {
			// Error notification received
		}
	}, "test-channel")

	ctx := context.Background()
	_, err = sess.AskWithStreaming(ctx, "Hello", nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "rate limited")
}

// e879: the non-streaming ChatCompletionRequest failure must carry request
// context (provider, effective base URL, path, status) — the regression the
// chancellor's B1 caught — and must not leak credentials.
func TestSession_GenerateLLMResponse_NonStreamingErrorHasContext(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	status404 := 404
	mockLLM.SetError(&schemas.BifrostError{
		StatusCode: &status404,
		Error: &schemas.ErrorField{
			Message: "Not Found (Authorization: Bearer sk-test-secret)",
		},
	})

	sess, err := NewSession(mockLLM,
		&SessionConfig{LLM: internalconfig.LLMConfig{BaseURL: "https://zro.moonmath.ai/v2"}},
		nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)
	sess.Provider = "openai"
	sess.Model = "test-model"

	_, err = sess.generateLLMResponse(context.Background(), false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openai @ https://zro.moonmath.ai")
	assert.Contains(t, err.Error(), "POST /v1/chat/completions")
	assert.Contains(t, err.Error(), "status 404")
	assert.Contains(t, err.Error(), "Not Found")
	assert.NotContains(t, err.Error(), "sk-test-secret")
}

func TestSession_AskWithStreaming_StopReasonError(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	mockLLM.SetStreamingChunks([]mocks.StreamingChunk{
		{Content: "Partial response before failure"},
		{Content: "", FinishReason: "error"},
	})

	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)
	sess.Provider = "openrouter"
	sess.Model = "test-model"

	var capturedMsg StreamErrorMsg
	sess.SetNotify(func(msg any) {
		if m, ok := msg.(StreamErrorMsg); ok {
			capturedMsg = m
		}
	}, "test-channel")

	ctx := context.Background()
	content, err := sess.AskWithStreaming(ctx, "Hello", nil)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "openrouter/test-model")
	assert.Contains(t, err.Error(), "stop_reason=error")
	// Partial content should be returned, not empty string
	assert.Contains(t, content, "Partial response before failure")
	// Notification should carry partial content
	assert.Contains(t, capturedMsg.PartialContent, "Partial response before failure")
}

func TestSession_AskWithStreaming_StopReasonContentFilter(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	mockLLM.SetStreamingChunks([]mocks.StreamingChunk{
		{Content: "Some content"},
		{Content: "", FinishReason: "content_filter"},
	})

	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)
	sess.Provider = "openai"
	sess.Model = "gpt-4"

	ctx := context.Background()
	content, err := sess.AskWithStreaming(ctx, "Hello", nil)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "openai/gpt-4")
	assert.Contains(t, err.Error(), "stop_reason=content_filter")
	assert.Contains(t, content, "Some content")
}

func TestSession_GenerateLLMResponse_EmptyChoices(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()

	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	ctx := context.Background()
	// Should handle gracefully with default mock behavior
	resp, err := sess.AskWithStreaming(ctx, "Test", nil)
	require.NoError(t, err)
	assert.NotEmpty(t, resp)
}

func TestSession_AskWithStreaming_Cancellation(t *testing.T) {
	t.Parallel()

	mockLLM := mocks.NewLLMProvider()
	// Add delay to allow cancellation
	mockLLM.DelayBetweenChunks = 50 * time.Millisecond
	mockLLM.SetStreamingChunks([]mocks.StreamingChunk{
		{Content: "Slow "},
		{Content: "response "},
		{Content: "here", FinishReason: "stop"},
	})

	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	var interrupted bool
	sess.SetNotify(func(msg any) {
		if _, ok := msg.(StreamInterruptedMsg); ok {
			interrupted = true
		}
	}, "test-channel")

	ctx, cancel := context.WithCancel(context.Background())

	// Cancel after a short delay (before any chunks arrive)
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	_, err = sess.AskWithStreaming(ctx, "Hello", nil)
	// Should return context error on cancellation
	require.Equal(t, context.Canceled, err)
	assert.True(t, interrupted, "expected StreamInterruptedMsg to be sent on cancellation")
}

func TestSession_AskWithStreaming_MaxTokens(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()

	sess, err := NewSession(mockLLM, &SessionConfig{LLM: internalconfig.LLMConfig{MaxTurns: 1}}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	ctx := context.Background()
	resp, err := sess.AskWithStreaming(ctx, "Hello", nil)
	require.NoError(t, err)
	assert.NotEmpty(t, resp)
}

func TestSession_AskWithStreaming_ErrorStopReason(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()

	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	ctx := context.Background()
	resp, err := sess.AskWithStreaming(ctx, "Hello", nil)
	require.NoError(t, err)
	// Default mock response is "This is a mock streaming response"
	assert.Equal(t, "This is a mock streaming response", resp)
}

func TestSession_AskWithStreaming_NilModel(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	ctx := context.Background()
	resp, err := sess.AskWithStreaming(ctx, "Hello", nil)
	assert.Empty(t, resp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "LLM model not configured")
}

func TestSession_ProcessToolCalls_InvalidArgumentsNormalized(t *testing.T) {
	t.Parallel()

	tool := &mockTool{name: "valid_tool", output: "result"}
	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "", "")
	require.NoError(t, err)

	toolCalls := []schemas.ChatAssistantMessageToolCall{{
		ID:   strPtr("tc1"),
		Type: strPtr("function"),
		Function: schemas.ChatAssistantMessageToolCallFunction{
			Name:      strPtr("valid_tool"),
			Arguments: "not json",
		},
	}}

	// Mirror the production sequence: appendMessage commits the assistant
	// message (copying the toolCalls slice header — the same backing array)
	// before processToolCalls normalizes it in place.
	sess.appendMessage(&responseChoice{ToolCalls: toolCalls})

	messages, shouldReturn := sess.processToolCalls(context.Background(), toolCalls)

	assert.False(t, shouldReturn)
	require.Len(t, messages, 1)

	// (a) a tool error result is returned, (b) including the original input
	content := msgContentStr(messages[0])
	assert.Contains(t, content, "invalid input")
	assert.Contains(t, content, "not json")

	// (c) the malformed call was not dispatched with the normalized "{}"
	assert.False(t, tool.called.Load())

	// (d) the slice now carries valid JSON so it can never poison history
	assert.Equal(t, "{}", toolCalls[0].Function.Arguments)
	assert.True(t, json.Valid([]byte(toolCalls[0].Function.Arguments)))

	// Structural pairing is preserved: the error result references the call ID.
	require.NotNil(t, messages[0].ChatToolMessage)
	require.NotNil(t, messages[0].ChatToolMessage.ToolCallID)
	assert.Equal(t, "tc1", *messages[0].ChatToolMessage.ToolCallID)

	// The retained assistant message in s.messages shares backing storage with
	// toolCalls and must now carry valid JSON — the core guarantee of edict 854.
	require.NotEmpty(t, sess.messages)
	last := sess.messages[len(sess.messages)-1]
	require.NotNil(t, last.ChatAssistantMessage)
	require.Len(t, last.ChatAssistantMessage.ToolCalls, 1)
	assert.Equal(t, "{}", last.ChatAssistantMessage.ToolCalls[0].Function.Arguments)
	assert.True(t, json.Valid([]byte(last.ChatAssistantMessage.ToolCalls[0].Function.Arguments)))
}

func TestSession_ProcessToolCalls_LoopDetected(t *testing.T) {
	t.Parallel()

	tool := &mockTool{name: "loop_tool", output: "result"}
	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "", "")
	require.NoError(t, err)

	toolCall := schemas.ChatAssistantMessageToolCall{
		ID:   strPtr("tc1"),
		Type: strPtr("function"),
		Function: schemas.ChatAssistantMessageToolCallFunction{
			Name:      strPtr("loop_tool"),
			Arguments: `{"same":"args"}`,
		},
	}

	// Call 3 times to trigger loop detection
	sess.processToolCalls(context.Background(), []schemas.ChatAssistantMessageToolCall{toolCall})
	sess.processToolCalls(context.Background(), []schemas.ChatAssistantMessageToolCall{toolCall})
	messages, shouldReturn := sess.processToolCalls(context.Background(), []schemas.ChatAssistantMessageToolCall{toolCall})

	// Loop detection now returns false (not true) to let the outer turn loop continue
	assert.False(t, shouldReturn)
	require.NotEmpty(t, messages)
	content := msgContentStr(messages[0])
	assert.Contains(t, content, "loop detected")

	// Counter resets after loop detection
	assert.Equal(t, 0, sess.toolCallRepetitionCount)
	assert.Equal(t, "", sess.lastToolCallKey)
	// Loop hits counter incremented
	assert.Equal(t, 1, sess.toolCallLoopHits)
}

func TestSession_ProcessToolCalls_SkipsEmptyName(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	toolCalls := []schemas.ChatAssistantMessageToolCall{
		{
			ID:       strPtr("tc1"),
			Type:     strPtr("function"),
			Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr(""), Arguments: "{}"},
		},
		{
			ID:       strPtr("tc2"),
			Type:     strPtr("function"),
			Function: schemas.ChatAssistantMessageToolCallFunction{Name: nil, Arguments: "{}"}, // nil Name
		},
	}

	messages, _ := sess.processToolCalls(context.Background(), toolCalls)

	// Should skip both invalid tool calls
	assert.Empty(t, messages)
}

func TestSession_ExecuteToolCall_WithScheduler(t *testing.T) {
	t.Parallel()

	tool := &mockTool{name: "scheduled_tool", output: "scheduled result"}
	scheduler := runners.NewCoreToolScheduler(func(any) {})

	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, scheduler, func(any) {}, "", "")
	require.NoError(t, err)

	resp := sess.executeToolCall(context.Background(), tool, "tc1", "scheduled_tool", "{}")

	content := msgContentStr(resp)
	assert.Equal(t, "scheduled result", content)
	assert.True(t, tool.called.Load())
}

func TestSession_ExecuteToolCall_WithoutScheduler(t *testing.T) {
	t.Parallel()

	tool := &mockTool{name: "direct_tool", output: "direct result"}

	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "", "")
	require.NoError(t, err)
	sess.scheduler = nil // Force no scheduler

	resp := sess.executeToolCall(context.Background(), tool, "tc1", "direct_tool", "{}")

	content := msgContentStr(resp)
	assert.Equal(t, "direct result", content)
	assert.True(t, tool.called.Load())
}

// mockToolError returns an error
type mockToolError struct {
	name string
}

func (t *mockToolError) Name() string        { return t.name }
func (t *mockToolError) Description() string { return "error tool" }
func (t *mockToolError) Call(ctx context.Context, input string) (string, error) {
	return "", assert.AnError
}
func (t *mockToolError) Format(input, result string, err error) string { return "error" }
func (t *mockToolError) ParameterSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

func TestSession_ExecuteToolCall_Error(t *testing.T) {
	t.Parallel()

	tool := &mockToolError{name: "error_tool"}

	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "", "")
	require.NoError(t, err)
	sess.scheduler = nil

	resp := sess.executeToolCall(context.Background(), tool, "tc1", "error_tool", "{}")

	content := msgContentStr(resp)
	assert.Contains(t, content, "Error:")
}

func TestCoreToolScheduler_Schedule_Error(t *testing.T) {
	t.Parallel()

	done := make(chan struct{})
	notify := func(msg any) {
		if _, ok := msg.(runners.ToolCallErrorMsg); ok {
			close(done)
		}
	}

	scheduler := runners.NewCoreToolScheduler(notify)
	tool := &mockToolError{name: "error_tool"}

	ch := scheduler.Schedule(context.Background(), tool, "{}")
	result := <-ch

	assert.Error(t, result.Error)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ToolCallErrorMsg was not dispatched")
	}
}

func TestCoreToolScheduler_Schedule_NoNotify(t *testing.T) {
	t.Parallel()

	scheduler := runners.NewCoreToolScheduler(nil) // No notify function
	tool := &mockTool{name: "test", output: "result"}

	ch := scheduler.Schedule(context.Background(), tool, "{}")
	result := <-ch

	assert.NoError(t, result.Error)
	assert.Equal(t, "result", result.Output)
}

func TestBuildLLMTools_Empty(t *testing.T) {
	t.Parallel()

	defs, catalog := buildLLMTools(nil)
	assert.Empty(t, defs)
	assert.Empty(t, catalog)
}

func TestBuildLLMTools_Multiple(t *testing.T) {
	t.Parallel()

	tools := []Tool{
		&mockTool{name: "tool1"},
		&mockTool{name: "tool2"},
	}

	defs, catalog := buildLLMTools(tools)

	assert.Len(t, defs, 2)
	assert.Len(t, catalog, 2)
	assert.Equal(t, "tool1", defs[0].Function.Name)
	assert.Equal(t, "tool2", defs[1].Function.Name)
}

func TestSession_AskWithStreaming_RepeatingResponse(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()

	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	ctx := context.Background()
	// Make multiple requests to the same session
	resp1, err := sess.AskWithStreaming(ctx, "First request", nil)
	require.NoError(t, err)
	assert.NotEmpty(t, resp1)

	resp2, err := sess.AskWithStreaming(ctx, "Second request", nil)
	require.NoError(t, err)
	assert.NotEmpty(t, resp2)

	// Session should maintain history
	assert.Greater(t, len(sess.messages), 2)
}

func TestSession_AskWithStreaming_MultiTurnToolExecution(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	tool := &mockTool{name: "test_tool", output: "tool result"}

	sess, err := NewSession(mockLLM, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	ctx := context.Background()
	resp, err := sess.AskWithStreaming(ctx, "Use test_tool", nil)
	require.NoError(t, err)
	assert.NotEmpty(t, resp)
}

func TestSession_AskWithStreaming_NoNotify(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	// Create session without notify function
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	ctx := context.Background()
	resp, err := sess.AskWithStreaming(ctx, "Hello", nil)
	require.NoError(t, err)
	assert.NotEmpty(t, resp)
}

func TestSession_AskWithStreaming_CancelDuringStreaming(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	// Add delay between chunks to allow cancellation
	mockLLM.DelayBetweenChunks = 50 * time.Millisecond
	mockLLM.SetStreamingChunks([]mocks.StreamingChunk{
		{Content: "First chunk "},
		{Content: "Second chunk "},
		{Content: "Third chunk", FinishReason: "stop"},
	})

	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())

	// Cancel immediately
	cancel()

	resp, err := sess.AskWithStreaming(ctx, "Hello", nil)
	// Should return with partial content
	_ = resp
	_ = err
}

func TestSession_AskWithStreaming_AfterToolCall_NoMoreToolMessages(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()

	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	ctx := context.Background()
	resp, err := sess.AskWithStreaming(ctx, "Hello", nil)
	require.NoError(t, err)
	assert.NotEmpty(t, resp)
}

func TestSession_ProcessToolCalls_MultipleToolsOneAborted(t *testing.T) {
	t.Parallel()

	tool := &mockTool{name: "test_tool", output: "result"}
	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// Create context that we'll cancel
	ctx, cancel := context.WithCancel(context.Background())

	// First tool call should complete, then we cancel
	toolCalls := []schemas.ChatAssistantMessageToolCall{
		{ID: strPtr("tc1"), Type: strPtr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("test_tool"), Arguments: "{}"}},
		{ID: strPtr("tc2"), Type: strPtr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("test_tool"), Arguments: "{}"}},
	}

	// Cancel after the processToolCalls starts (but this is synchronous, so cancel before)
	cancel()

	messages, shouldReturn := sess.processToolCalls(ctx, toolCalls)

	assert.True(t, shouldReturn)
	// Should have abort responses for remaining tool calls
	require.NotEmpty(t, messages)
}

func TestSession_GetContextInfo_Anthropic(t *testing.T) {
	t.Parallel()

	cfg := &SessionConfig{
		LLM: internalconfig.LLMConfig{
			Provider: "anthropic",
			Model:    "claude-3-5-sonnet-latest",
		},
	}

	sess, err := NewSession(nil, cfg, nil, nil, func(any) {}, "You are a helpful assistant", "")
	require.NoError(t, err)

	info := sess.GetContextInfo()

	assert.Equal(t, "claude-3-5-sonnet-latest", info.Model)
	assert.Equal(t, 200_000, info.TotalTokens)
	assert.Greater(t, info.SystemPromptTokens, 0)
	assert.Equal(t, 0, info.MessagesTokens)
	assert.Greater(t, info.FreeTokens, 0)
	assert.Greater(t, info.AutocompactBuffer, 0)
	assert.Equal(t, info.SystemPromptTokens+info.SystemToolsTokens+info.MemoryFilesTokens+info.MessagesTokens, info.UsedTokens)
	assert.Equal(t, info.TotalTokens, info.UsedTokens+info.FreeTokens+info.AutocompactBuffer)
}

func TestSession_GetContextInfo_OpenAI(t *testing.T) {
	t.Parallel()

	cfg := &SessionConfig{
		LLM: internalconfig.LLMConfig{
			Provider: "openai",
			Model:    "gpt-4o",
		},
	}

	sess, err := NewSession(nil, cfg, nil, nil, func(any) {}, "You are a helpful assistant", "")
	require.NoError(t, err)

	info := sess.GetContextInfo()

	assert.Equal(t, "gpt-4o", info.Model)
	assert.Greater(t, info.TotalTokens, 0)
	assert.Greater(t, info.SystemPromptTokens, 0)
	assert.Equal(t, info.TotalTokens, info.UsedTokens+info.FreeTokens+info.AutocompactBuffer)
}

// contextSizeFor builds a session with the given provider/model and returns its
// resolved context window size. Matching is done on "<provider>:<model>".
func contextSizeFor(t *testing.T, provider, model string) int {
	t.Helper()
	sess, err := NewSession(nil, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: provider,
		Model:    model,
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	return sess.getModelContextSize()
}

func TestModelContextSize_Anthropic(t *testing.T) {
	t.Parallel()

	// Direct Anthropic models must produce the same sizes as before.
	cases := map[string]int{
		"claude-3-5-sonnet-latest":   200_000,
		"claude-3-5-sonnet":          200_000,
		"claude-3-opus-20240229":     200_000,
		"claude-3-sonnet-20240229":   200_000,
		"claude-3-5-haiku-latest":    200_000,
		"claude-3-haiku-20240307":    200_000,
		"claude-sonnet-4-5-20250929": 200_000,
	}
	for model, want := range cases {
		assert.Equalf(t, want, contextSizeFor(t, "anthropic", model), "model %q", model)
	}
}

func TestModelContextSize_Gemini(t *testing.T) {
	t.Parallel()

	// Direct Google AI / Gemini models must produce the same sizes as before.
	cases := map[string]int{
		"gemini-1.5-flash":        1_000_000,
		"gemini-1.5-flash-latest": 1_000_000,
		"gemini-1.5-pro":          2_000_000,
		"gemini-1.5-pro-latest":   2_000_000,
		"gemini-pro":              1_000_000,
		"gemini-2.0-flash":        1_000_000,
	}
	for model, want := range cases {
		assert.Equalf(t, want, contextSizeFor(t, "googleai", model), "model %q", model)
	}
}

func TestModelContextSize_MiniMaxBedrock(t *testing.T) {
	t.Parallel()

	// Small MiniMax window via the AWS Bedrock bedrock-mantle endpoint.
	assert.Equal(t, 196_000, contextSizeFor(t, "bedrock", "minimax.minimax-m2.5"))
}

func TestModelContextSize_OpenRouter(t *testing.T) {
	t.Parallel()

	cases := map[string]int{
		"anthropic/claude-sonnet-4":    200_000,
		"anthropic/claude-opus-4":      200_000,
		"anthropic/claude-haiku-4":     200_000,
		"openai/gpt-4o":                128_000,
		"openai/gpt-4.1":               1_000_000,
		"openai/gpt-4.1-mini":          1_000_000,
		"google/gemini-2.5-flash":      1_000_000,
		"google/gemini-2.5-pro":        1_000_000,
		"deepseek/deepseek-v4-flash":   1_000_000,
		"deepseek/deepseek-v4-pro":     1_000_000,
		"deepseek/deepseek-v3.2":       128_000,
		"deepseek/deepseek-r1":         128_000,
		"minimax/minimax-m2.5":         1_000_000,
		"minimax/minimax-m2.7":         1_000_000,
		"z-ai/glm-5.2":                 1_000_000,
		"mistralai/mistral-large-2512": 128_000,
		"mistralai/devstral-2512":      128_000,
		"moonshotai/kimi-k2-thinking":  128_000,
		"moonshotai/kimi-k2.6":         262_000,
		"qwen/qwen3.5-397b-a17b":       128_000,
	}
	for model, want := range cases {
		assert.Equalf(t, want, contextSizeFor(t, "openrouter", model), "model %q", model)
	}
}

func TestModelContextSize_GLM(t *testing.T) {
	t.Parallel()

	// The glm rule is deliberately unanchored (glm-5\.[23]) so it covers
	// every delivery route of the model family, not just the OpenRouter
	// z-ai/ form: a direct z-ai provider session has no "z-ai/" prefix in
	// the model half, and glm-5.3 must ride the same 1M window as glm-5.2.
	assert.Equal(t, 1_000_000, contextSizeFor(t, "z-ai", "glm-5.2"))
	assert.Equal(t, 1_000_000, contextSizeFor(t, "z-ai", "glm-5.3"))
	assert.Equal(t, 1_000_000, contextSizeFor(t, "openrouter", "z-ai/glm-5.3"))

	// Near-miss variants stay on the provider fallback (128k for
	// openrouter), proving the rule did not over-broaden.
	assert.Equal(t, 128_000, contextSizeFor(t, "openrouter", "z-ai/glm-4.7"))
	assert.Equal(t, 128_000, contextSizeFor(t, "openrouter", "z-ai/glm-5-air"))
}

func TestModelContextSize_SupersetMatches(t *testing.T) {
	t.Parallel()

	// New model variants should be covered by the broadened rules.
	cases := []struct {
		provider string
		model    string
		want     int
	}{
		// Direct (bare) model variants via their own provider.
		{"anthropic", "claude-sonnet-4-5-20250325", 200_000},
		{"anthropic", "claude-3-5-sonnet-20250620", 200_000},
		{"googleai", "gemini-2.5-flash", 1_000_000},
		{"googleai", "gemini-2.5-pro", 1_000_000},
		{"googleai", "gemini-2.0-flash-lite", 1_000_000},
		// OpenRouter broadened variants.
		{"openrouter", "anthropic/claude-sonnet-4.5", 200_000},
		{"openrouter", "openai/gpt-4.1-nano", 1_000_000},
		{"openrouter", "openai/gpt-4.1-mini", 1_000_000},
		{"openrouter", "google/gemini-2.5-pro-preview", 1_000_000},
		{"openrouter", "deepseek/deepseek-v4-spec", 1_000_000},
		{"openrouter", "minimax/minimax-m2.7", 1_000_000},
		{"openrouter", "mistralai/mixtral-8x22b", 128_000},
		{"openrouter", "moonshotai/kimi-k2.5", 128_000},
		{"openrouter", "moonshotai/kimi-k2.6", 262_000},
	}
	for i, tc := range cases {
		assert.Equalf(t, tc.want, contextSizeFor(t, tc.provider, tc.model), "%d (%s:%s)", i, tc.provider, tc.model)
	}
}

func TestModelContextSize_FirstMatchWins(t *testing.T) {
	t.Parallel()

	// claude-sonnet-4-5-* must win over the broader claude rule.
	assert.Equal(t, 200_000, contextSizeFor(t, "anthropic", "claude-sonnet-4-5-20250929"))

	// moonshotai/kimi-k2.6 has a specific rule (262k) before the broad kimi rule.
	assert.Equal(t, 262_000, contextSizeFor(t, "openrouter", "moonshotai/kimi-k2.6"))

	// gemini-1.5-pro-specific 2M rule wins over the broad gemini 1M rule.
	assert.Equal(t, 2_000_000, contextSizeFor(t, "googleai", "gemini-1.5-pro"))
	assert.Equal(t, 1_000_000, contextSizeFor(t, "googleai", "gemini-1.5-flash"))
}

func TestModelContextSize_RoutingTagStripped(t *testing.T) {
	t.Parallel()

	// :nitro / :free routing tags are stripped before lookup.
	assert.Equal(t, 128_000, contextSizeFor(t, "openrouter", "openai/gpt-4o:nitro"))
	assert.Equal(t, 200_000, contextSizeFor(t, "anthropic", "claude-3-5-sonnet-latest:free"))
	assert.Equal(t, 1_000_000, contextSizeFor(t, "openrouter", "openai/gpt-4.1-mini:nitro"))
}

func TestModelContextSize_BifrostLazyFirstCall(t *testing.T) {
	t.Parallel()

	// A model not covered by the regex registry falls through to the lazy
	// bifrost resolution on the first key access.
	ctxLen := 70_000
	model := schemas.Model{
		ID:            "nova-custom-ctx",
		ContextLength: &ctxLen,
	}
	mock := &mocks.MockProvider{ModelsResponse: []schemas.Model{model}}

	sess, err := NewSession(mock, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "cohere",
		Model:    "nova-custom-ctx",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	assert.Equal(t, 70_000, sess.getModelContextSize())
}

func TestModelContextSize_BifrostSharedCache(t *testing.T) {
	t.Parallel()

	// The bifrost value is cached by "provider:model" at package level. A
	// second session for the same key reuses the cached value without a
	// fresh network lookup.
	ctxLen := 80_000
	model := schemas.Model{
		ID:            "shared-custom-model",
		ContextLength: &ctxLen,
	}
	mock := &mocks.MockProvider{ModelsResponse: []schemas.Model{model}}

	sess, err := NewSession(mock, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "cohere",
		Model:    "shared-custom-model",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	assert.Equal(t, 80_000, sess.getModelContextSize())

	// A second session with the same provider:model but no models advertised
	// must still resolve from the shared cache.
	sess2, err := NewSession(&mocks.MockProvider{}, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "cohere",
		Model:    "shared-custom-model",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	assert.Equal(t, 80_000, sess2.getModelContextSize())
}

func TestModelContextSize_BifrostMaxTokensSum(t *testing.T) {
	t.Parallel()

	// When ContextLength is absent but MaxInputTokens/MaxOutputTokens are
	// present (Anthropic-model derived context), bifrost resolution uses
	// their sum.
	in := 100_000
	out := 50_000
	model := schemas.Model{
		ID:              "sum-output-model",
		MaxInputTokens:  &in,
		MaxOutputTokens: &out,
	}
	mock := &mocks.MockProvider{ModelsResponse: []schemas.Model{model}}

	sess, err := NewSession(mock, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "cohere",
		Model:    "sum-output-model",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	assert.Equal(t, 150_000, sess.getModelContextSize())
}

func TestModelContextSize_ConfigOverrideWins(t *testing.T) {
	t.Parallel()

	// An explicit [llm] context_window override beats every other resolution
	// path — including the provider-reported window. A gateway may advertise
	// a stale or default window (e.g. 8192 for a 1M-token model); the
	// operator's word is final. The override is exact and must not seed the
	// shared modelContextByKey cache.
	const key = "cohere:override-model"
	modelContextByKey.Delete(key)
	defer modelContextByKey.Delete(key)

	ctxLen := 70_000
	model := schemas.Model{ID: "override-model", ContextLength: &ctxLen}
	mock := &mocks.MockProvider{ModelsResponse: []schemas.Model{model}}

	sess, err := NewSession(mock, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider:      "cohere",
		Model:         "override-model",
		ContextWindow: 1_000_000,
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	assert.Equal(t, 1_000_000, sess.getModelContextSize())
	assert.False(t, sess.contextSizeIsApprox(), "an operator override is exact, not an estimate")
	_, cached := modelContextByKey.Load(key)
	assert.False(t, cached, "the override must not seed the shared provider-reported cache")

	// The memo serves the override on every render-path call.
	assert.Equal(t, 1_000_000, sess.GetContextInfo().TotalTokens)
}

func TestModelContextSize_RegexFastPath(t *testing.T) {
	t.Parallel()

	// A model covered by the regex registry resolves without any bifrost
	// network call, even when the provider is nil (unknown provider path).
	sess, err := NewSession(nil, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "anthropic",
		Model:    "claude-3-5-sonnet-latest",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	assert.Equal(t, 200_000, sess.getModelContextSize())
}

func TestModelContextSize_NoNetworkOnInit(t *testing.T) {
	t.Parallel()

	// Session construction must never trigger a bifrost network lookup.
	prov := &networkTrackingProvider{}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "cohere",
		Model:    "unknown-model-xyz",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	assert.Equal(t, 0, prov.listCalls, "NewSession must not call ListModelsRequest")
	assert.Equal(t, defaultUnknownContextRef, sess.getModelContextSize())
}

func TestModelContextSize_UnknownNotCached(t *testing.T) {
	t.Parallel()

	// UnknownNotCached asserts on the shared providerModelInfoByKey failure
	// memo; reset it so the test passes regardless of run order and of
	// -count > 1.
	providerModelInfoByKey.Delete("cohere:truly-unknown-not-cached")
	defer providerModelInfoByKey.Delete("cohere:truly-unknown-not-cached")

	// A model resolvable by neither bifrost nor the regex registry must not
	// grow the shared modelContextByKey cache: the defaultUnknownContextRef
	// guess is never stored, so no session inherits a fabricated window.
	// e1075: the failed probe itself IS memoized per provider:model, so a
	// second session reuses the failure instead of re-probing — a bogus or
	// unreachable provider must never be probed twice.
	prov := &networkTrackingProvider{}
	cfg := &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "cohere",
		Model:    "truly-unknown-not-cached",
	}}

	sess, err := NewSession(prov, cfg, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	assert.Equal(t, defaultUnknownContextRef, sess.getModelContextSize())
	assert.Equal(t, 1, prov.listCalls, "first unresolved lookup probes bifrost")

	// The guessed default must never enter the shared size cache.
	_, ok := modelContextByKey.Load("cohere:truly-unknown-not-cached")
	require.False(t, ok, "unresolved guess must never enter the shared size cache")

	sess2, err := NewSession(prov, cfg, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	assert.Equal(t, defaultUnknownContextRef, sess2.getModelContextSize())
	assert.Equal(t, 1, prov.listCalls, "e1075: the failed probe is memoized per provider:model; second session does not re-probe")
}

func TestModelContextSize_RepeatedCallsNoReProbe(t *testing.T) {
	t.Parallel()

	// Regression: the TUI refreshes context info on every render (each
	// keystroke), so an unresolved getModelContextSize used to probe bifrost
	// on every call — an endless list_models network storm that stalled
	// typing. The provider probe now runs first (one lookup), and its result
	// (here: no advertised models → registry fallback) must be memoized per
	// session so repeated calls never touch the network again.
	prov := &networkTrackingProvider{}
	cfg := &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "gpt-4o",
	}}

	sess, err := NewSession(prov, cfg, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// First call probes the provider once; it advertises nothing, so the
	// registry supplies the approximate 128k fallback.
	assert.Equal(t, 128_000, sess.getModelContextSize())
	assert.Equal(t, 1, prov.listCalls, "first resolution probes the provider once")

	// Simulate the render loop calling over and over; must stay at one
	// network probe.
	for i := 0; i < 50; i++ {
		assert.Equal(t, 128_000, sess.getModelContextSize())
	}
	assert.Equal(t, 1, prov.listCalls, "repeated per-session calls must not re-probe bifrost")

	// GetContextInfo funnels through getModelContextSize and must share the
	// same memoized result.
	assert.Greater(t, sess.GetContextInfo().TotalTokens, 0)
	assert.Equal(t, 1, prov.listCalls, "GetContextInfo must not re-probe bifrost")
}

func TestModelContextSize_RegistryCachedNoReProbe(t *testing.T) {
	t.Parallel()

	// This test asserts on the shared providerModelInfoByKey failure memo;
	// reset it so it passes regardless of run order and of -count > 1.
	providerModelInfoByKey.Delete("anthropic:claude-3-5-sonnet-latest")
	defer providerModelInfoByKey.Delete("anthropic:claude-3-5-sonnet-latest")

	// Regression for the registry fallback path: when the provider reports no
	// window, the registry estimate is memoized per session (so a fresh
	// session re-probes once, not per call) but must never be stored in the
	// shared modelContextByKey cache — a later session must not inherit a
	// guess as fact.
	prov := &networkTrackingProvider{}
	cfg := &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "anthropic",
		Model:    "claude-3-5-sonnet-latest",
	}}

	sess, err := NewSession(prov, cfg, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// First call probes the provider once, gets nothing, falls back to the
	// approximate registry value.
	assert.Equal(t, 200_000, sess.getModelContextSize())
	assert.Equal(t, 1, prov.listCalls, "provider reports nothing; one probe then registry fallback")

	// The estimate must NOT be committed to the shared modelContextByKey
	// cache — only provider-reported or error-parsed values are exact enough
	// to share.
	key := "anthropic:claude-3-5-sonnet-latest"
	_, ok := modelContextByKey.Load(key)
	require.False(t, ok, "registry estimate must never enter the shared cache")

	// A fresh session does not re-probe: the failed probe is memoized per
	// provider:model (e1075), and the estimate is never committed to the
	// shared modelContextByKey cache — only provider-reported or
	// error-parsed values are exact enough to share.
	sess2, err := NewSession(prov, cfg, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	assert.Equal(t, 200_000, sess2.getModelContextSize())
	assert.Equal(t, 1, prov.listCalls, "e1075: failed probe is memoized; second session does not re-probe")

	// Repeated calls on the second session must stay memoized.
	for i := 0; i < 10; i++ {
		assert.Equal(t, 200_000, sess2.getModelContextSize())
	}
	assert.Equal(t, 1, prov.listCalls, "per-session memo prevents re-probing")
}

func TestSession_GetContextInfo_WithContextFiles(t *testing.T) {
	t.Parallel()

	cfg := &SessionConfig{
		LLM: internalconfig.LLMConfig{
			Provider: "anthropic",
			Model:    "claude-3-5-sonnet-latest",
		},
	}

	sess, err := NewSession(nil, cfg, nil, nil, func(any) {}, "system prompt", "")
	require.NoError(t, err)

	infoBefore := sess.GetContextInfo()

	// AddContextFile triggers updateTokenCounts
	sess.AddContextFile("test.go", "package main\n\nfunc main() {}\n")

	infoAfter := sess.GetContextInfo()

	assert.Greater(t, infoAfter.MemoryFilesTokens, infoBefore.MemoryFilesTokens)
	assert.Greater(t, infoAfter.UsedTokens, infoBefore.UsedTokens)
	assert.Equal(t, infoAfter.SystemPromptTokens+infoAfter.SystemToolsTokens+infoAfter.MemoryFilesTokens+infoAfter.MessagesTokens, infoAfter.UsedTokens)
}

func TestSession_GetContextInfo_UnknownModel(t *testing.T) {
	t.Parallel()

	cfg := &SessionConfig{
		LLM: internalconfig.LLMConfig{
			Provider: "custom",
			Model:    "unknown-model-xyz",
		},
	}

	sess, err := NewSession(nil, cfg, nil, nil, func(any) {}, "system", "")
	require.NoError(t, err)

	info := sess.GetContextInfo()

	assert.Equal(t, "unknown-model-xyz", info.Model)
	assert.Equal(t, defaultUnknownContextRef, info.TotalTokens)
}

// TestSession_GetAssistantLabel pins the ExportableSession contract for a bare
// *Session: it has no owning minister (ministerID is set only for ling
// sessions), so it yields the empty label and the exporter falls back to
// "Assistant" instead of inventing a name. e1161.
func TestSession_GetAssistantLabel(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "system", "")
	require.NoError(t, err)

	assert.Equal(t, "", sess.GetAssistantLabel(), "a bare session has no owning minister")

	// A ling attribution carries a minister id but that is stream attribution,
	// not export ownership — the label must stay empty either way.
	sess.SetLingAttribution("ling-1", "forge")
	assert.Equal(t, "", sess.GetAssistantLabel(), "ling attribution must not leak into the export label")
}

// e908: the provider-reported window is the source of truth and must win over
// a registry match; the registry fallback is flagged approximate.
func TestModelContextSize_PrefersProviderOverRegistry(t *testing.T) {
	// Not t.Parallel(): asserts on the shared modelContextByKey cache.
	ctxLen := 131_072
	mock := &mocks.MockProvider{ModelsResponse: []schemas.Model{
		{ID: "e908-selfhosted-proxy", ContextLength: &ctxLen},
	}}
	cfg := &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "e908-selfhosted-proxy",
	}}

	sess, err := NewSession(mock, cfg, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// Registry would say 128k for the openai provider fallback; the provider
	// says 131072 and must win.
	assert.Equal(t, 131_072, sess.getModelContextSize())
	assert.False(t, sess.contextSizeIsApprox(), "provider-reported window is not approximate")
	assert.False(t, sess.GetContextInfo().TotalTokensApprox)

	// The authoritative value is shared.
	cached, ok := modelContextByKey.Load("openai:e908-selfhosted-proxy")
	require.True(t, ok, "provider-reported value must be shared")
	assert.Equal(t, 131_072, cached)
}

// e908: when the provider reports nothing, the registry fallback is used but
// flagged approximate.
func TestModelContextSize_RegistryFallbackFlaggedApprox(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(&mocks.MockProvider{}, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "anthropic",
		Model:    "e908-approx-model",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// The anthropic registry fallback matches the provider rule (200k), but
	// the result must be flagged approximate.
	assert.Equal(t, 200_000, sess.getModelContextSize())
	assert.True(t, sess.contextSizeIsApprox(), "registry fallback must be approximate")
	assert.True(t, sess.GetContextInfo().TotalTokensApprox)

	// An approximate result must never enter the shared cache.
	_, ok := modelContextByKey.Load("anthropic:e908-approx-model")
	require.False(t, ok, "registry estimate must never be shared")
}

// e908: parsing the provider's reported limit from an overflow message.
func TestParseContextOverflowLimit(t *testing.T) {
	t.Parallel()

	// The exact phrasing from the Ruler's report.
	err := errors.New("provider API error (openai @ http://10.240.0.20:8080, POST /v1/chat/completions, status 400): request (144159 tokens) exceeds the available context size (131072 tokens), try increasing it")
	assert.Equal(t, 131_072, parseContextOverflowLimit(err))

	// Case-insensitive.
	upper := errors.New("EXCEEDS THE AVAILABLE CONTEXT SIZE (9000 TOKENS)")
	assert.Equal(t, 9_000, parseContextOverflowLimit(upper))

	// Malformed variants must yield no value (never fabricate a window).
	malformed := []string{
		"",
		"context window exceeded",
		"exceeds the available context size (many tokens)",
		"exceeds the available context size ( tokens)",
		"exceeds the available context size (0 tokens)",
		"exceeds the available context size (131072)",
	}
	for _, m := range malformed {
		assert.Equalf(t, 0, parseContextOverflowLimit(errors.New(m)), "malformed %q", m)
	}
	assert.Equal(t, 0, parseContextOverflowLimit(nil))
}

// e908: classification matches the provider phrasings and 400/413, and does
// not fire on unrelated errors.
func TestIsContextOverflowError(t *testing.T) {
	t.Parallel()

	err := errors.New("provider API error (openai @ x, POST /v1/chat/completions, status 400): request (144159 tokens) exceeds the available context size (131072 tokens)")
	assert.True(t, isContextOverflowError(err))

	// 413 also qualifies.
	err413 := errors.New("status 413: context_length_exceeded")
	assert.True(t, isContextOverflowError(err413))

	// Phrase without status still classifies (bare stream message).
	assert.True(t, isContextOverflowError(errors.New("maximum context length is 8192 tokens")))

	// Unrelated 400 must not classify.
	unrelated := errors.New("provider API error (openai @ x, POST /v1/chat/completions, status 400): invalid model name")
	assert.False(t, isContextOverflowError(unrelated))

	// A context phrase on an unrelated status must not classify.
	assert.False(t, isContextOverflowError(errors.New("status 500: exceeds the available context size (100 tokens)")))

	assert.False(t, isContextOverflowError(nil))
}

// transientProvider fails the first calls with a configurable provider error
// and then succeeds, so tests can exercise the session-level transient retry
// loop. When always is set it fails on every call.
type transientProvider struct {
	mu          sync.Mutex
	calls       int
	always      bool
	successAt   int // call index (1-based) from which it succeeds; default 3
	bifrostErr  *schemas.BifrostError
	partialDrop bool // call 1 streams partial content before failing
}

func (p *transientProvider) shouldFail() bool {
	p.calls++
	if p.always {
		return true
	}
	successAt := p.successAt
	if successAt == 0 {
		successAt = 3
	}
	return p.calls < successAt
}

func (p *transientProvider) chatErr() *schemas.BifrostError {
	if p.bifrostErr != nil {
		return p.bifrostErr
	}
	status := 503
	return &schemas.BifrostError{
		StatusCode: &status,
		Error:      &schemas.ErrorField{Message: "upstream overloaded"},
	}
}

func (p *transientProvider) ChatCompletionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	p.mu.Lock()
	fail := p.shouldFail()
	p.mu.Unlock()
	if fail {
		return nil, p.chatErr()
	}
	content := "third time lucky"
	return &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{{
			Index:                       0,
			ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &content}}},
			FinishReason:                strPtr("stop"),
		}},
	}, nil
}

// partialDrop makes the first streaming call stream one content chunk and
// then fail with the transient error, simulating a mid-stream network drop
// after partial content was already streamed.
func (p *transientProvider) ChatCompletionStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	p.mu.Lock()
	fail := p.shouldFail()
	call := p.calls
	partialDrop := p.partialDrop && call == 1
	p.mu.Unlock()
	ch := make(chan *schemas.BifrostStreamChunk)
	go func() {
		defer close(ch)
		if fail {
			if partialDrop {
				content := "partial "
				ch <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{
					Choices: []schemas.BifrostResponseChoice{{
						Index: 0,
						ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
							Delta: &schemas.ChatStreamResponseChoiceDelta{Content: &content},
						},
					}},
				}}
				ch <- &schemas.BifrostStreamChunk{BifrostError: p.chatErr()}
				return
			}
			ch <- &schemas.BifrostStreamChunk{BifrostError: p.chatErr()}
			return
		}
		content := "third time lucky"
		finish := "stop"
		ch <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{{
				Index: 0,
				ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
					Delta: &schemas.ChatStreamResponseChoiceDelta{Content: &content},
				},
				FinishReason: &finish,
			}},
		}}
	}()
	return ch, nil
}

func (p *transientProvider) ListAllModels(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

func (p *transientProvider) ListModelsRequest(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

func (p *transientProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// shortRetryTimings points a session's transient-error retry schedule at
// millisecond values. These tests pin *that* a retry happens and how the
// backoff grows and clamps, never how long the production schedule sleeps.
func shortRetryTimings(s *Session) *Session {
	s.retryFirstBackoff = time.Millisecond
	s.retryBackoffCap = 4 * time.Millisecond
	return s
}

// TestSession_RetryTimingSeamsDefaultToProduction pins the invariant the
// injected retry schedule depends on: a session whose seams are zero must
// retry on the production schedule — firstRetryBackoff for the first pause and
// the configured llm.max_retry_backoff_seconds for the cap. Every
// transient-error test shortens these fields, so without this the production
// schedule could be replaced by a test value and no test would notice.
func TestSession_RetryTimingSeamsDefaultToProduction(t *testing.T) {
	t.Parallel()
	sess, err := NewSession(&transientProvider{}, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider:               "openai",
		Model:                  "e1063-model",
		MaxRetries:             2,
		MaxRetryBackoffSeconds: 7,
	}}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	assert.Equal(t, firstRetryBackoff, sess.firstBackoff(),
		"a zero retryFirstBackoff must fall back to the production first pause")

	maxRetries, backoffCap := sess.retryBudget()
	assert.Equal(t, 2, maxRetries)
	assert.Equal(t, 7*time.Second, backoffCap,
		"a zero retryBackoffCap must fall back to the configured production cap")

	// Each seam is independent: injecting one must not drag the other off
	// production, or a test could pass on a schedule production never runs.
	sess.retryFirstBackoff = time.Millisecond
	assert.Equal(t, time.Millisecond, sess.firstBackoff(),
		"an injected first pause must be the one in force")
	_, backoffCap = sess.retryBudget()
	assert.Equal(t, 7*time.Second, backoffCap,
		"injecting the first pause must leave the configured cap in force")

	sess.retryFirstBackoff = 0
	sess.retryBackoffCap = 3 * time.Millisecond
	assert.Equal(t, firstRetryBackoff, sess.firstBackoff(),
		"injecting the cap must leave the production first pause in force")
	_, backoffCap = sess.retryBudget()
	assert.Equal(t, 3*time.Millisecond, backoffCap,
		"an injected cap must be the one in force")
}

// e1063: a provider that fails twice with 5xx and then succeeds must retry
// through with one StreamRetryWarnMsg per failed attempt and no StreamErrorMsg.
func TestSession_TransientError_RetriesAndSucceeds(t *testing.T) {
	t.Parallel()
	prov := &transientProvider{successAt: 3}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "e1063-model",
	}}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)
	shortRetryTimings(sess)

	var warns []StreamRetryWarnMsg
	var errorMsgs int
	sess.SetNotify(func(msg any) {
		switch m := msg.(type) {
		case StreamRetryWarnMsg:
			warns = append(warns, m)
		case StreamErrorMsg:
			errorMsgs++
		}
	}, "test-channel")

	resp, err := sess.AskWithStreaming(context.Background(), "Hello", nil)
	require.NoError(t, err, "transient 5xx must be retried, not halt the session")
	assert.Contains(t, resp, "third time lucky")

	// One warning per failed attempt (2 failures), no generic error.
	require.Len(t, warns, 2)
	assert.Equal(t, 1, warns[0].Attempt)
	assert.Equal(t, 2, warns[1].Attempt)
	assert.Equal(t, 3, warns[0].Max)
	assert.Zero(t, errorMsgs, "retry success must not surface StreamErrorMsg")
}

// e1063: a provider that always fails surfaces StreamErrorMsg only after
// the retry budget is exhausted (1 + maxRetries calls).
func TestSession_TransientError_AlwaysFailsAfterMaxRetries(t *testing.T) {
	t.Parallel()
	prov := &transientProvider{always: true}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider:               "openai",
		Model:                  "e1063-model",
		MaxRetries:             2,
		MaxRetryBackoffSeconds: 1,
	}}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)
	shortRetryTimings(sess)

	var warns int
	var errorMsgs int
	sess.SetNotify(func(msg any) {
		switch msg.(type) {
		case StreamRetryWarnMsg:
			warns++
		case StreamErrorMsg:
			errorMsgs++
		}
	}, "test-channel")

	_, err = sess.AskWithStreaming(context.Background(), "Hello", nil)
	require.Error(t, err)
	assert.Equal(t, 2, warns, "one warning per retry")
	assert.Equal(t, 1, errorMsgs, "StreamErrorMsg surfaces exactly once, after retries are exhausted")
	assert.Equal(t, 3, prov.callCount(), "1 initial call + 2 retries")
}

// e1063: a non-transient 400 must not retry — immediate StreamErrorMsg.
func TestSession_NonTransientError_NoRetry(t *testing.T) {
	t.Parallel()
	status := 400
	prov := &transientProvider{always: true, bifrostErr: &schemas.BifrostError{
		StatusCode: &status,
		Error:      &schemas.ErrorField{Message: "bad request"},
	}}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "e1063-model",
	}}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	var warns int
	var errorMsgs int
	sess.SetNotify(func(msg any) {
		switch msg.(type) {
		case StreamRetryWarnMsg:
			warns++
		case StreamErrorMsg:
			errorMsgs++
		}
	}, "test-channel")

	_, err = sess.AskWithStreaming(context.Background(), "Hello", nil)
	require.Error(t, err)
	assert.Zero(t, warns, "non-transient error must not warn")
	assert.Equal(t, 1, errorMsgs, "immediate StreamErrorMsg")
	assert.Equal(t, 1, prov.callCount(), "no retry for non-transient 400")
}

// e1063: cancelling the context during the backoff returns ctx.Err instead of
// burning the budget sleeping.
func TestSession_TransientError_CtxCancelledDuringBackoff(t *testing.T) {
	t.Parallel()
	prov := &transientProvider{always: true}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider:               "openai",
		Model:                  "e1063-model",
		MaxRetries:             3,
		MaxRetryBackoffSeconds: 60,
	}}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)
	shortRetryTimings(sess)

	ctx, cancel := context.WithCancel(context.Background())
	var warns int
	sess.SetNotify(func(msg any) {
		if _, ok := msg.(StreamRetryWarnMsg); ok {
			warns++
			cancel() // cancel as soon as the first backoff starts
		}
	}, "test-channel")

	_, err = sess.AskWithStreaming(ctx, "Hello", nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, warns)
}

// e1063: the retry backoff doubles from the first pause and clamps at the
// configured cap. The cap is injected at a millisecond scale: the assertion
// pins the doubling-and-clamp behaviour (each computed backoff equals the cap
// once the doubling reaches it), not the production seconds.
func TestSession_TransientError_BackoffCapped(t *testing.T) {
	t.Parallel()
	prov := &transientProvider{always: true}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider:               "openai",
		Model:                  "e1063-model",
		MaxRetries:             4,
		MaxRetryBackoffSeconds: 1,
	}}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)
	shortRetryTimings(sess)

	var backoffs []time.Duration
	sess.SetNotify(func(msg any) {
		if m, ok := msg.(StreamRetryWarnMsg); ok {
			backoffs = append(backoffs, m.Backoff)
		}
	}, "test-channel")

	_, err = sess.AskWithStreaming(context.Background(), "Hello", nil)
	require.Error(t, err)
	require.Len(t, backoffs, 4, "four retries, four warnings")

	// First pause at the injected floor, then doubling — clamped at the
	// injected cap once 2x would exceed it.
	cap := sess.retryBackoffCap
	first := sess.retryFirstBackoff
	assert.Equal(t, first, backoffs[0], "first backoff must start at the floor")
	for i := 1; i < len(backoffs); i++ {
		want := backoffs[i-1] * 2
		if want > cap {
			want = cap
		}
		assert.Equalf(t, want, backoffs[i], "backoff %d must double and clamp at the cap", i)
	}
	assert.Equal(t, cap, backoffs[len(backoffs)-1],
		"the doubling must reach the cap so the clamp is actually exercised")
}

// e1063: content streamed before a mid-stream transient drop must be dropped
// before the retry: AskWithStreaming returns the stream buffer, so a leaked
// partial would prepend itself to the retried answer.
func TestSession_TransientError_PartialStreamDroppedBeforeRetry(t *testing.T) {
	t.Parallel()
	prov := &transientProvider{successAt: 2, partialDrop: true}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider:               "openai",
		Model:                  "e1063-model",
		MaxRetries:             2,
		MaxRetryBackoffSeconds: 1,
	}}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)
	shortRetryTimings(sess)

	sess.SetNotify(func(any) {}, "test-channel")
	resp, err := sess.AskWithStreaming(context.Background(), "Hello", nil)
	require.NoError(t, err, "partial content then transient error must retry, not fail")
	// The retried answer alone — the pre-drop "partial " must not survive in
	// the returned response (AskWithStreaming returns the stream buffer).
	assert.Equal(t, "third time lucky", resp)
	assert.Equal(t, 2, prov.callCount(), "1 dropped call + 1 successful retry")
}

// overflowProvider 400s on the first calls with a context-overflow message
// and then succeeds, so tests can exercise the recovery + retry path. When
// alwaysFail is set it overflows on every call.
type overflowProvider struct {
	mu        sync.Mutex
	calls     int
	always    bool
	successAt int // call index (1-based) from which it succeeds; default 2
	lastReq   *schemas.BifrostChatRequest
	requests  []*schemas.BifrostChatRequest
}

func (p *overflowProvider) record(req *schemas.BifrostChatRequest) {
	p.lastReq = req
	p.requests = append(p.requests, req)
}

func (p *overflowProvider) chatErr() *schemas.BifrostError {
	status := 400
	return &schemas.BifrostError{
		StatusCode: &status,
		Error: &schemas.ErrorField{
			Message: "request (144159 tokens) exceeds the available context size (131072 tokens), try increasing it",
		},
	}
}

func (p *overflowProvider) shouldFail() bool {
	p.calls++
	if p.always {
		return true
	}
	successAt := p.successAt
	if successAt == 0 {
		successAt = 2
	}
	return p.calls < successAt
}

func (p *overflowProvider) ChatCompletionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	p.mu.Lock()
	fail := p.shouldFail()
	p.record(req)
	p.mu.Unlock()
	if fail {
		return nil, p.chatErr()
	}
	content := "recovered response"
	return &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{{
			Index:                       0,
			ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &content}}},
			FinishReason:                strPtr("stop"),
		}},
	}, nil
}

func (p *overflowProvider) ChatCompletionStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	p.mu.Lock()
	fail := p.shouldFail()
	p.record(req)
	p.mu.Unlock()

	ch := make(chan *schemas.BifrostStreamChunk)
	go func() {
		defer close(ch)
		if fail {
			ch <- &schemas.BifrostStreamChunk{BifrostError: p.chatErr()}
			return
		}
		content := "recovered response"
		finish := "stop"
		ch <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{{
				Index: 0,
				ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
					Delta: &schemas.ChatStreamResponseChoiceDelta{Content: &content},
				},
				FinishReason: &finish,
			}},
		}}
	}()
	return ch, nil
}

func (p *overflowProvider) ListAllModels(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

func (p *overflowProvider) ListModelsRequest(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

// e908 end-to-end: a provider that 400s once with the overflow message then
// succeeds — the session learns the window, compacts, retries, and completes.
func TestSession_ContextOverflow_RecoversAndRetries(t *testing.T) {
	prov := &overflowProvider{successAt: 2}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "e908-recover-model",
	}}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	// Give the session enough history to compact (CompactHistory needs > 2
	// messages) and enough bulk that an unbounded summary would overflow.
	sess.AddMessage(schemas.ChatMessageRoleUser, strings.Repeat("word ", 200))
	sess.AddMessage(schemas.ChatMessageRoleAssistant, strings.Repeat("reply ", 200))

	var overflowMsgs int
	sess.SetNotify(func(msg any) {
		if _, ok := msg.(StreamContextOverflowMsg); ok {
			overflowMsgs++
		}
	}, "test-channel")

	ctx := context.Background()
	resp, err := sess.AskWithStreaming(ctx, "continue", nil)
	require.NoError(t, err, "session must recover instead of halting")
	assert.Contains(t, resp, "recovered response")

	// The provider's window was learned from the error, exact (not approx).
	assert.Equal(t, 131_072, sess.getModelContextSize())
	assert.False(t, sess.contextSizeIsApprox())

	// Recovery succeeded, so no overflow message was surfaced.
	assert.Zero(t, overflowMsgs, "successful recovery must not surface an overflow message")

	// D.8: the retried request must again end with the outstanding user turn,
	// not the compaction ack. The last recorded request is the retry.
	require.NotNil(t, prov.lastReq, "the retry request must have been sent")
	require.NotEmpty(t, prov.lastReq.Input)
	last := prov.lastReq.Input[len(prov.lastReq.Input)-1]
	require.Equal(t, schemas.ChatMessageRoleUser, last.Role,
		"retried payload must end with the user turn, not the assistant ack")
	require.NotNil(t, last.Content)
	require.NotNil(t, last.Content.ContentStr)
	assert.Contains(t, *last.Content.ContentStr, "continue",
		"retried payload must carry the outstanding user request")
}

// e908 end-to-end: a provider that always overflows ends with a classified,
// non-halting error surfaced via StreamContextOverflowMsg (never a generic
// StreamErrorMsg).
func TestSession_ContextOverflow_AlwaysFailsNonHalting(t *testing.T) {
	prov := &overflowProvider{always: true}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "e908-overflow-model",
	}}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	// A simple two-message history; compaction (needs >2 messages) will fail,
	// so the retry cannot fit and the actionable error must surface.
	sess.AddMessage(schemas.ChatMessageRoleUser, "hello")
	sess.AddMessage(schemas.ChatMessageRoleAssistant, "hi")

	var overflowMsg *StreamContextOverflowMsg
	var genericErr bool
	sess.SetNotify(func(msg any) {
		switch m := msg.(type) {
		case StreamContextOverflowMsg:
			cp := m
			overflowMsg = &cp
		case StreamErrorMsg:
			genericErr = true
		}
	}, "test-channel")

	ctx := context.Background()
	_, err = sess.AskWithStreaming(ctx, "continue", nil)
	require.Error(t, err)

	// The error is classified and actionable, never a raw provider error.
	assert.Contains(t, err.Error(), "context window")
	assert.Contains(t, err.Error(), ":compact")
	window, ok := contextOverflowWindow(err)
	require.True(t, ok, "error must be a classified context-overflow error")
	assert.Equal(t, 131_072, window)

	require.NotNil(t, overflowMsg, "overflow must surface via StreamContextOverflowMsg")
	assert.Equal(t, 131_072, overflowMsg.Window)
	assert.False(t, genericErr, "must not surface as a generic StreamErrorMsg")

	// The learned window persists for later recovery attempts.
	assert.Equal(t, 131_072, sess.getModelContextSize())
	assert.False(t, sess.contextSizeIsApprox())
}

// midLoopOverflowProvider streams a tool call on the first request, then
// rejects the (now tool-result-terminated) follow-up with a context-overflow
// 400, then succeeds. This reproduces the edict's own motivating scenario: a
// single large read_file/shell result blows past the window inside one turn,
// so the last message at overflow time is a TOOL result, not a user turn.
type midLoopOverflowProvider struct {
	mu       sync.Mutex
	calls    int
	requests []*schemas.BifrostChatRequest
}

func (p *midLoopOverflowProvider) record(req *schemas.BifrostChatRequest) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.requests = append(p.requests, req)
	return p.calls
}

func (p *midLoopOverflowProvider) ChatCompletionRequest(_ *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	p.record(req)
	content := "summary of the conversation"
	return &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{
		Index:                       0,
		ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &content}}},
		FinishReason:                strPtr("stop"),
	}}}, nil
}

func (p *midLoopOverflowProvider) ChatCompletionStreamRequest(_ *schemas.BifrostContext, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	n := p.record(req)
	ch := make(chan *schemas.BifrostStreamChunk)
	go func() {
		defer close(ch)
		switch {
		case n == 1:
			finish := "tool_calls"
			id := "call_1"
			ch <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{
				Index: 0,
				ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{Delta: &schemas.ChatStreamResponseChoiceDelta{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{{Index: 0, ID: &id, Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("t"), Arguments: "{}"}}}}},
				FinishReason: &finish}}}}
		case n == 2:
			status := 400
			ch <- &schemas.BifrostStreamChunk{BifrostError: &schemas.BifrostError{
				StatusCode: &status,
				Error:      &schemas.ErrorField{Message: "request (144159 tokens) exceeds the available context size (131072 tokens), try increasing it"},
			}}
		default:
			finish := "stop"
			content := "final answer"
			ch <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{
				Index:                    0,
				ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{Delta: &schemas.ChatStreamResponseChoiceDelta{Content: &content}},
				FinishReason:             &finish}}}}
		}
	}()
	return ch, nil
}

func (p *midLoopOverflowProvider) ListAllModels(_ *schemas.BifrostContext, _ *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

func (p *midLoopOverflowProvider) ListModelsRequest(_ *schemas.BifrostContext, _ *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

// e908 end-to-end: overflow INSIDE a tool loop (last message is a tool
// result) must also recover and retry without halting. No test covered this
// path, even though it is the edict's stated motivating scenario.
func TestSession_ContextOverflow_DuringToolLoopRecovers(t *testing.T) {
	prov := &midLoopOverflowProvider{}
	tool := &mockTool{name: "t", output: "TOOL-RESULT-BODY"}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "e908-midloop",
	}}, []Tool{tool}, nil, func(any) {}, "system", "test-channel")
	require.NoError(t, err)

	var overflowMsgs, genericErrs int
	sess.SetNotify(func(msg any) {
		switch msg.(type) {
		case StreamContextOverflowMsg:
			overflowMsgs++
		case StreamErrorMsg:
			genericErrs++
		}
	}, "test-channel")

	resp, err := sess.AskWithStreaming(context.Background(), "GO", nil)
	require.NoError(t, err, "mid-tool-loop overflow must recover, not halt")
	assert.Contains(t, resp, "final answer")
	assert.Zero(t, overflowMsgs, "successful recovery must not surface an overflow message")
	assert.Zero(t, genericErrs, "recovery must not surface a generic StreamErrorMsg")

	// The provider's window was learned from the mid-loop error.
	assert.Equal(t, 131_072, sess.getModelContextSize())
	assert.False(t, sess.contextSizeIsApprox())

	// The compaction request (call 3, the non-streaming summary call) must
	// carry the tool result forward, so the retry can actually answer the
	// pending turn rather than losing it with the dropped history.
	require.GreaterOrEqual(t, len(prov.requests), 3, "compaction request must have been sent")
	var summaryReq string
	for _, m := range prov.requests[2].Input {
		if m.Content != nil && m.Content.ContentStr != nil {
			summaryReq += *m.Content.ContentStr + "\n"
		}
	}
	assert.Contains(t, summaryReq, "TOOL-RESULT-BODY",
		"compaction must summarize the oversized tool result, not silently drop it")

	// D.8: the retried payload must present an unanswered turn to the model,
	// not terminate on the compaction assistant-ack. When the overflow lands
	// mid-tool-loop the last message is a tool result, so a fix that only
	// inspects the final message (outstandingUserTurn) re-appends nothing and
	// the retry ends on the ack — omitting the pending request. Strict
	// providers reject such a payload; loose ones continue the ack.
	last := prov.requests[len(prov.requests)-1]
	require.NotEmpty(t, last.Input, "retry payload must not be empty")
	assert.NotEqual(t, schemas.ChatMessageRoleAssistant, last.Input[len(last.Input)-1].Role,
		"retried payload must not end with the compaction assistant-ack")
}

// e908: CompactHistory must bound the assembled summary prompt within the
// known window (minus reserve) by trimming, where today's unbounded version
// would exceed.
func TestSession_CompactHistory_BoundedByTrimming(t *testing.T) {
	t.Parallel()

	ctxLen := 2_000
	mock := &mocks.MockProvider{ModelsResponse: []schemas.Model{
		{ID: "small-ctx-model", ContextLength: &ctxLen},
	}}
	sess, err := NewSession(mock, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "cohere",
		Model:    "small-ctx-model",
	}}, nil, nil, func(any) {}, "system", "")
	require.NoError(t, err)

	// Bulk history: far larger than the 2000-token window.
	for i := 0; i < 50; i++ {
		sess.AddMessage(schemas.ChatMessageRoleUser, strings.Repeat("large ", 200))
		sess.AddMessage(schemas.ChatMessageRoleAssistant, strings.Repeat("reply ", 200))
	}

	compactPrompt := "Summarize this conversation."
	contentBudget := sess.compactBudget() - sess.countTokens(compactPrompt) - compactSectionOverhead
	if contentBudget < minCompactContentTokens {
		contentBudget = minCompactContentTokens
	}
	assembled := fmt.Sprintf("%s\n\n---\n\n%s", compactPrompt, sess.buildCompactContent(contentBudget))

	// The assembled prompt must fit the budget (window minus system + reserve),
	// i.e. never exceed the window that triggered the overflow.
	window := sess.getModelContextSize()
	reserve := sess.outputReserve()
	if quarter := window / 4; quarter > 0 && reserve > quarter {
		reserve = quarter
	}
	budget := window - sess.systemPromptTokens - reserve
	assert.LessOrEqual(t, sess.countTokens(assembled), budget,
		"assembled summary prompt must fit within window minus reserve")
	assert.LessOrEqual(t, sess.countTokens(assembled), window,
		"assembled summary prompt must fit the window")

	// Sanity: the unbounded content would have blown the window.
	var unbounded strings.Builder
	for i := 1; i < len(sess.messages); i++ {
		unbounded.WriteString(sess.summarizableMessageText(sess.messages[i]))
	}
	assert.Greater(t, sess.countTokens(unbounded.String()), window,
		"unbounded content must exceed the window, proving trimming occurred")
}

// e908: tool results are included in the summary content (they are the usual
// source of bulk) and are trimmed on a word boundary when they exceed the
// remaining budget, rather than left to overflow the window.
func TestSession_BuildCompactContent_TrimsToolResults(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "e908-tool-trim",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	bulk := strings.Repeat("col1 col2 col3 ", 500)
	sess.messages = []schemas.ChatMessage{
		{Role: schemas.ChatMessageRoleSystem, Content: textContent("system")},
		{Role: schemas.ChatMessageRoleTool, Content: textContent(bulk)},
	}

	// summarizableMessageText must render tool results so they participate in
	// the summarized conversation.
	rendered := sess.summarizableMessageText(sess.messages[1])
	require.Contains(t, rendered, "**Tool result:**")

	// A small budget must trim the tool result to fit, marking the cut.
	budget := 100
	content := sess.buildCompactContent(budget)
	assert.LessOrEqual(t, sess.countTokens(content), budget,
		"tool result must be trimmed to fit the budget")
	assert.Contains(t, content, "truncated", "trimmed content must be marked as truncated")
	assert.Contains(t, content, "**Tool result:**", "tool result marker must survive trimming")

	// A generous budget keeps the whole tool result.
	whole := sess.buildCompactContent(1_000_000)
	assert.Contains(t, whole, bulk[:200], "a fitting budget must keep the tool result")
	assert.NotContains(t, whole, "[truncated]", "a fitting budget must not truncate")
}

// e908: learnContextSizeFromError must ignore a non-positive parsed value so a
// malformed message can never fabricate a window.
func TestSession_LearnContextSizeFromError_IgnoresNonPositive(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "e908-nonpositive",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// A registry estimate first, then a bogus (non-positive) learned value.
	_ = sess.getModelContextSize()
	assert.True(t, sess.contextSizeIsApprox(), "precondition: registry estimate")

	sess.learnContextSizeFromError(0)
	sess.learnContextSizeFromError(-1)

	// The bogus value was ignored: nothing stored in the shared cache and the
	// session still reports the estimate.
	_, ok := modelContextByKey.Load("openai:e908-nonpositive")
	assert.False(t, ok, "non-positive learned value must not enter the shared cache")
	assert.True(t, sess.contextSizeIsApprox(), "non-positive learned value must not become exact")
}

// --- Test for asimisql large output truncation bug ---

// mockToolLargeOutput simulates a tool that returns very large output,
// similar to what asimisql would return for large query results.
type mockToolLargeOutput struct {
	mockTool
	outputSize int
}

func (t *mockToolLargeOutput) Call(ctx context.Context, input string) (string, error) {
	t.called.Store(true)
	// Return output larger than DefaultMaxOutputSize (50KB)
	return strings.Repeat("col1|col2|col3|col4\n", t.outputSize/20), nil
}

// TestSession_ExecuteToolCall_LargeOutputTruncated verifies that large tool output
// is truncated when executed through Session.executeToolCall(). This is the fix
// for the bug where asimisql tool output was causing context explosion.
func TestSession_ExecuteToolCall_LargeOutputTruncated(t *testing.T) {
	t.Parallel()

	// Create a tool that returns 100KB of output (exceeds DefaultMaxOutputSize of 50KB)
	largeOutputSize := 100 * 1024
	tool := &mockToolLargeOutput{
		mockTool:   mockTool{name: "asimisql", output: ""},
		outputSize: largeOutputSize,
	}

	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "", "")
	require.NoError(t, err)
	sess.scheduler = nil // Use direct execution

	resp := sess.executeToolCall(context.Background(), tool, "tc1", "asimisql", `{"query":"SELECT * FROM edicts"}`)

	// Should contain truncation marker
	content := msgContentStr(resp)
	assert.Contains(t, content, "result is too long",
		"Huge output should report to the caller")
}

// TestSession_ExecuteToolCall_LargeOutputTruncatedViaScheduler verifies truncation
// works when using the scheduler, which is the normal execution path for tools.
func TestSession_ExecuteToolCall_LargeOutputTruncatedViaScheduler(t *testing.T) {
	t.Parallel()

	// Create a tool that returns 100KB of output
	largeOutputSize := 100 * 1024
	tool := &mockToolLargeOutput{
		mockTool:   mockTool{name: "asimisql", output: ""},
		outputSize: largeOutputSize,
	}

	scheduler := runners.NewCoreToolScheduler(func(any) {})
	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, scheduler, func(any) {}, "", "")
	require.NoError(t, err)

	resp := sess.executeToolCall(context.Background(), tool, "tc1", "asimisql", `{"query":"SELECT * FROM edicts"}`)

	// Verify truncation occurred
	content := msgContentStr(resp)
	assert.Less(t, len(content), int(runners.DefaultMaxOutputSize)+200,
		"Tool output via scheduler should be truncated")
}

// TestSession_ExecuteToolCall_CustomMaxOutput verifies that the MaxToolOutput
// config option controls the truncation size.
func TestSession_ExecuteToolCall_CustomMaxOutput(t *testing.T) {
	t.Parallel()

	customMaxOutput := 10 * 1024 // 10KB
	cfg := &SessionConfig{
		LLM: internalconfig.LLMConfig{
			MaxToolOutput: customMaxOutput,
		},
	}

	// Create a tool that returns 100KB of output
	tool := &mockToolLargeOutput{
		mockTool:   mockTool{name: "asimisql", output: ""},
		outputSize: 100 * 1024,
	}

	sess, err := NewSession(nil, cfg, []Tool{tool}, nil, func(any) {}, "", "")
	require.NoError(t, err)
	sess.scheduler = nil

	resp := sess.executeToolCall(context.Background(), tool, "tc1", "asimisql", "{}")

	// Output should be truncated to customMaxOutput (10KB)
	content := msgContentStr(resp)
	assert.Less(t, len(content), customMaxOutput+200,
		"Tool output should respect custom MaxToolOutput config")
}

// TestSession_Rollback_LeavesOnlySystemPrompt verifies that Rollback()
// discards all messages except the system prompt.
func TestSession_Rollback_LeavesOnlySystemPrompt(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "system prompt", "")
	require.NoError(t, err)

	// Initially should have 1 message (system prompt)
	require.Equal(t, 1, len(sess.messages))
	assert.Equal(t, schemas.ChatMessageRoleSystem, sess.messages[0].Role)

	// Add multiple messages
	sess.AddMessage(schemas.ChatMessageRoleUser, "Hello")
	sess.AddMessage(schemas.ChatMessageRoleAssistant, "Hi there")
	sess.AddMessage(schemas.ChatMessageRoleUser, "How are you?")
	sess.AddMessage(schemas.ChatMessageRoleAssistant, "I'm doing well")

	// Should now have 5 messages
	require.Equal(t, 5, len(sess.messages))

	// Rollback should discard all but the system prompt
	sess.Rollback()

	// Should now have exactly 1 message
	assert.Equal(t, 1, len(sess.messages), "should have exactly 1 message after rollback")
	assert.Equal(t, schemas.ChatMessageRoleSystem, sess.messages[0].Role, "remaining message should be system prompt")
}

// TestSession_Rollback_UpdatesTokenCounts verifies that Rollback updates token counts.
func TestSession_Rollback_UpdatesTokenCounts(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "system", "")
	require.NoError(t, err)

	// Add conversation with content
	sess.AddMessage(schemas.ChatMessageRoleUser, "Hello world this is a test message for token counting")

	// Get message tokens before rollback
	infoBefore := sess.GetContextInfo()
	_ = infoBefore.MessagesTokens // captured for documentation

	sess.Rollback()

	infoAfter := sess.GetContextInfo()

	// After rollback, message tokens should be 0
	assert.Equal(t, 0, infoAfter.MessagesTokens)
	// System prompt tokens should remain
	assert.Equal(t, infoBefore.SystemPromptTokens, infoAfter.SystemPromptTokens)
}

// TestSession_Rollback_ResetsLoopDetection verifies that Rollback resets loop detection state.
func TestSession_Rollback_ResetsLoopDetection(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// Trigger loop detection
	args := `{"path":"test.txt"}`
	sess.checkToolCallLoop("read_file", args)
	sess.checkToolCallLoop("read_file", args)

	require.Equal(t, 2, sess.toolCallRepetitionCount)
	require.NotEmpty(t, sess.lastToolCallKey)

	sess.Rollback()

	assert.Equal(t, 0, sess.toolCallRepetitionCount, "loop repetition count should be reset")
	assert.Empty(t, sess.lastToolCallKey, "last tool call key should be reset")
	assert.Equal(t, 0, sess.toolCallLoopHits, "loop hits should be reset")
}

// TestSession_ClearHistory_ResetsLoopDetection verifies that ClearHistory resets loop detection state.
func TestSession_ClearHistory_ResetsLoopDetection(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// Trigger loop detection to set state
	args := `{"path":"test.txt"}`
	sess.checkToolCallLoop("read_file", args)
	sess.checkToolCallLoop("read_file", args)
	sess.checkToolCallLoop("read_file", args) // triggers loop detection → toolCallLoopHits = 1

	require.Equal(t, 1, sess.toolCallLoopHits)
	require.Equal(t, 0, sess.toolCallRepetitionCount) // reset by checkToolCallLoop after loop detected

	sess.ClearHistory()

	assert.Equal(t, 0, sess.toolCallRepetitionCount, "loop repetition count should be reset after ClearHistory")
	assert.Empty(t, sess.lastToolCallKey, "last tool call key should be reset after ClearHistory")
	assert.Equal(t, 0, sess.toolCallLoopHits, "loop hits should be reset after ClearHistory")
}

// TestSession_Rollback_Idempotent verifies that calling Rollback multiple times is safe.
func TestSession_Rollback_Idempotent(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "system", "")
	require.NoError(t, err)

	sess.AddMessage(schemas.ChatMessageRoleUser, "test")

	sess.Rollback()
	firstLen := len(sess.messages)

	sess.Rollback()
	secondLen := len(sess.messages)

	sess.Rollback()
	thirdLen := len(sess.messages)

	assert.Equal(t, 1, firstLen)
	assert.Equal(t, firstLen, secondLen)
	assert.Equal(t, secondLen, thirdLen)
}

// TestSession_ToolOutputAddedToMessageHistory verifies that truncated output
// is what gets added to the message history, preventing context explosion.
func TestSession_ToolOutputAddedToMessageHistory(t *testing.T) {
	t.Skip("requires mock bifrost client for LLM responses")
}

// hangingLLMProvider returns a stream channel that is never written to
// and never closed, simulating an LLM HTTP stream that does not honor
// context cancellation (the bug observed in asimi.2.log: sage's RunLoop
// wedged because the chunk loop sat in `for chunk := range ch` forever).
type hangingLLMProvider struct{}

func (hangingLLMProvider) ChatCompletionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	return nil, nil
}

func (hangingLLMProvider) ChatCompletionStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return make(chan *schemas.BifrostStreamChunk), nil
}

func (hangingLLMProvider) ListAllModels(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

func (hangingLLMProvider) ListModelsRequest(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

// networkTrackingProvider counts ListModelsRequest calls so tests can assert
// that session construction never triggers a network round-trip.
type networkTrackingProvider struct{ listCalls int }

func (p *networkTrackingProvider) ChatCompletionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	return nil, nil
}

func (p *networkTrackingProvider) ChatCompletionStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return make(chan *schemas.BifrostStreamChunk), nil
}

func (p *networkTrackingProvider) ListAllModels(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

func (p *networkTrackingProvider) ListModelsRequest(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	p.listCalls++
	return &schemas.BifrostListModelsResponse{}, nil
}

// capturingProvider records the outgoing BifrostChatRequest so tests can
// assert on the parameters the session forwards (e.g. reasoning.effort).
type capturingProvider struct {
	lastReq *schemas.BifrostChatRequest
}

func (p *capturingProvider) ChatCompletionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	p.lastReq = req
	return nil, nil
}

func (p *capturingProvider) ChatCompletionStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	p.lastReq = req
	ch := make(chan *schemas.BifrostStreamChunk)
	close(ch)
	return ch, nil
}

func (p *capturingProvider) ListAllModels(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

func (p *capturingProvider) ListModelsRequest(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

// toolResultProvider streams a tool call on the first request (triggering
// tool execution) and a final answer on subsequent requests, so tests can
// exercise the full tool-execution ATIF path.
type toolResultProvider struct {
	mu    sync.Mutex
	calls int
}

func (p *toolResultProvider) ChatCompletionStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	p.mu.Lock()
	p.calls++
	first := p.calls == 1
	p.mu.Unlock()

	ch := make(chan *schemas.BifrostStreamChunk)
	go func() {
		defer close(ch)
		if first {
			finish := "tool_calls"
			toolID := "call_confirmer"
			ch <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{
				Choices: []schemas.BifrostResponseChoice{{
					Index: 0,
					ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
						Delta: &schemas.ChatStreamResponseChoiceDelta{
							ToolCalls: []schemas.ChatAssistantMessageToolCall{{
								Index: 0,
								ID:    &toolID,
								Function: schemas.ChatAssistantMessageToolCallFunction{
									Name:      strPtr("confirmer"),
									Arguments: `{}`,
								},
							}},
						},
					},
					FinishReason: &finish,
				}},
			}}
			return
		}
		finish := "stop"
		content := "all done"
		ch <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{{
				Index: 0,
				ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
					Delta: &schemas.ChatStreamResponseChoiceDelta{Content: &content},
				},
				FinishReason: &finish,
			}},
		}}
	}()
	return ch, nil
}

func (p *toolResultProvider) ChatCompletionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	return nil, nil
}

func (p *toolResultProvider) ListAllModels(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

func (p *toolResultProvider) ListModelsRequest(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

// TestSession_ReasoningEffortRoutesToRequest verifies that a session's
// ReasoningEffort value is forwarded as the reasoning.effort parameter on
// the outgoing chat request.
func TestSession_ReasoningEffortRoutesToRequest(t *testing.T) {
	prov := &capturingProvider{}

	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "test",
		Model:    "test-model",
	}}, nil, nil, func(any) {}, "You are a test assistant", "test-channel")
	require.NoError(t, err)

	// Simulate the configured default / ritual override being applied.
	sess.ReasoningEffort = "high"

	ctx := context.Background()
	_, err = sess.AskWithStreaming(ctx, "Hello", nil)
	require.NoError(t, err)

	require.NotNil(t, prov.lastReq, "outgoing chat request should have been captured")
	require.NotNil(t, prov.lastReq.Params, "request params should be present")
	require.NotNil(t, prov.lastReq.Params.Reasoning, "reasoning params should be present when effort set")
	require.NotNil(t, prov.lastReq.Params.Reasoning.Effort, "reasoning.effort should be set")
	assert.Equal(t, "high", *prov.lastReq.Params.Reasoning.Effort)
}

// TestSession_NoReasoningEffortLeavesParamsUnset verifies that when the
// session's ReasoningEffort is empty, the reasoning.effort param is not set
// (provider default).
func TestSession_NoReasoningEffortLeavesParamsUnset(t *testing.T) {
	prov := &capturingProvider{}

	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "test",
		Model:    "test-model",
	}}, nil, nil, func(any) {}, "test", "test-channel")
	require.NoError(t, err)

	ctx := context.Background()
	_, err = sess.AskWithStreaming(ctx, "Hello", nil)
	require.NoError(t, err)

	require.NotNil(t, prov.lastReq)
	if prov.lastReq.Params != nil {
		assert.Nil(t, prov.lastReq.Params.Reasoning, "reasoning params should be nil when effort empty")
	}
}

// TestSession_AskWithStreaming_HonorsContextCancellation verifies that a
// hung provider stream does not wedge the caller. Cancelling ctx must
// return promptly with ctx.Err() instead of blocking on the chunk channel.
func TestSession_AskWithStreaming_HonorsContextCancellation(t *testing.T) {
	sess, err := NewSession(hangingLLMProvider{}, &SessionConfig{}, nil, nil, func(any) {}, "system", "test-channel")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		_, askErr := sess.AskWithStreaming(ctx, "hello", nil)
		done <- askErr
	}()

	// Give the call a moment to enter the streaming loop.
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled, "AskWithStreaming should return ctx.Err() on cancel")
	case <-time.After(2 * time.Second):
		t.Fatal("AskWithStreaming did not return after ctx cancel — streaming loop is wedged")
	}
}

// recordingPersister counts SaveSession calls and stashes the latest
// session snapshot length. Used to verify Session.persist() fires.
type recordingPersister struct {
	calls       int
	lastLen     int
	lastTabType string
}

func (p *recordingPersister) SaveSession(s *Session) {
	p.calls++
	p.lastLen = len(s.GetMessages())
	p.lastTabType = s.TabType
}

// sessionPersisterFunc adapts a function to the SessionPersister interface.
type sessionPersisterFunc func(*Session)

func (f sessionPersisterFunc) SaveSession(s *Session) { f(s) }

func TestSession_AddMessage_TriggersPersisterWhenTabTypeSet(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, nil, nil, nil, func(any) {}, "system prompt", "")
	require.NoError(t, err)
	sess.TabType = "secretary"

	rec := &recordingPersister{}
	sess.SetPersister(rec)

	sess.AddMessage(schemas.ChatMessageRoleUser, "hello")
	sess.AddMessage(schemas.ChatMessageRoleAssistant, "hi")

	assert.Equal(t, 2, rec.calls, "persister should fire once per AddMessage")
	assert.Equal(t, "secretary", rec.lastTabType)
	assert.GreaterOrEqual(t, rec.lastLen, 2)
}

func TestSession_AddMessage_NoPersisterMeansNoSave(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, nil, nil, nil, func(any) {}, "system prompt", "")
	require.NoError(t, err)
	sess.TabType = "secretary"
	// Deliberately no SetPersister — matches ephemeral ritual-task sessions.

	sess.AddMessage(schemas.ChatMessageRoleUser, "hello")
	// Nothing to assert beyond "doesn't panic" — the test exists to lock in
	// that persist() is a no-op when no persister is attached.
}

func TestSession_SetMessages_DoesNotPersist(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, nil, nil, nil, func(any) {}, "system prompt", "")
	require.NoError(t, err)
	sess.TabType = "secretary"

	rec := &recordingPersister{}
	sess.SetPersister(rec)

	sess.SetMessages([]schemas.ChatMessage{
		{Role: schemas.ChatMessageRoleUser, Content: textContent("restored")},
	})

	assert.Equal(t, 0, rec.calls, "restore (SetMessages) must not write back to storage")
}

// --- SanitizeMessages tests ---

func TestSanitizeMessages_RemovesTrailingAssistantWithToolCalls(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "system", "")
	require.NoError(t, err)

	// Simulate: system, user, assistant with tool calls (no tool response yet)
	sess.messages = append(sess.messages,
		schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: textContent("hello")},
		schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleAssistant,
			Content: textContent(""),
			ChatAssistantMessage: &schemas.ChatAssistantMessage{
				ToolCalls: []schemas.ChatAssistantMessageToolCall{
					{ID: strPtr("tc1"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("read_file")}},
				},
			},
		},
	)

	before := len(sess.messages)
	sess.sanitizeMessages()

	assert.Less(t, len(sess.messages), before, "should remove trailing assistant with tool calls")
	assert.Equal(t, schemas.ChatMessageRoleUser, sess.messages[len(sess.messages)-1].Role)
}

func TestSanitizeMessages_KeepsAssistantWithoutToolCalls(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "system", "")
	require.NoError(t, err)

	sess.messages = append(sess.messages,
		schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: textContent("hello")},
		schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: textContent("I can help with that.")},
	)

	before := len(sess.messages)
	sess.sanitizeMessages()

	assert.Equal(t, before, len(sess.messages), "should keep assistant message without tool calls")
}

func TestSanitizeMessages_RemovesTrailingToolResponseWithoutAICaller(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "system", "")
	require.NoError(t, err)

	// Tool response with no preceding AI tool-call message
	sess.messages = append(sess.messages,
		schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: textContent("hello")},
		schemas.ChatMessage{
			Role:            schemas.ChatMessageRoleTool,
			Content:         textContent("file content"),
			ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: strPtr("tc1")},
		},
	)

	before := len(sess.messages)
	sess.sanitizeMessages()

	assert.Less(t, len(sess.messages), before, "should remove orphaned tool response")
	assert.Equal(t, schemas.ChatMessageRoleUser, sess.messages[len(sess.messages)-1].Role)
}

func TestSanitizeMessages_KeepsToolResponseWithMatchingAICaller(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "system", "")
	require.NoError(t, err)

	sess.messages = append(sess.messages,
		schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: textContent("hello")},
		schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleAssistant,
			Content: textContent(""),
			ChatAssistantMessage: &schemas.ChatAssistantMessage{
				ToolCalls: []schemas.ChatAssistantMessageToolCall{
					{ID: strPtr("tc1"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("read_file")}},
				},
			},
		},
		schemas.ChatMessage{
			Role:            schemas.ChatMessageRoleTool,
			Content:         textContent("file content"),
			ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: strPtr("tc1")},
		},
	)

	before := len(sess.messages)
	sess.sanitizeMessages()

	assert.Equal(t, before, len(sess.messages), "should keep tool response with matching AI caller")
}

func TestSanitizeMessages_RemovesDanglingToolResponse(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "system", "")
	require.NoError(t, err)

	// Tool response whose ID doesn't match any AI tool call
	sess.messages = append(sess.messages,
		schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: textContent("hello")},
		schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleAssistant,
			Content: textContent(""),
			ChatAssistantMessage: &schemas.ChatAssistantMessage{
				ToolCalls: []schemas.ChatAssistantMessageToolCall{
					{ID: strPtr("tc1"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("read_file")}},
				},
			},
		},
		schemas.ChatMessage{
			Role:            schemas.ChatMessageRoleTool,
			Content:         textContent("orphan result"),
			ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: strPtr("tc999")},
		},
	)

	before := len(sess.messages)
	sess.sanitizeMessages()

	assert.Less(t, len(sess.messages), before, "should remove tool response with mismatched ID")
}

func TestSanitizeMessages_RemovesMultipleTrailingToolCalls(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "system", "")
	require.NoError(t, err)

	// Two orphaned tool responses followed by an assistant with tool calls
	sess.messages = append(sess.messages,
		schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: textContent("hello")},
		schemas.ChatMessage{
			Role:            schemas.ChatMessageRoleTool,
			Content:         textContent("orphan1"),
			ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: strPtr("tc_orphan1")},
		},
		schemas.ChatMessage{
			Role:            schemas.ChatMessageRoleTool,
			Content:         textContent("orphan2"),
			ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: strPtr("tc_orphan2")},
		},
		schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleAssistant,
			Content: textContent(""),
			ChatAssistantMessage: &schemas.ChatAssistantMessage{
				ToolCalls: []schemas.ChatAssistantMessageToolCall{
					{ID: strPtr("tc2"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("write_file")}},
				},
			},
		},
	)

	sess.sanitizeMessages()

	// Should end with user message: orphaned tools removed, then trailing AI with tool calls removed
	lastMsg := sess.messages[len(sess.messages)-1]
	assert.Equal(t, schemas.ChatMessageRoleUser, lastMsg.Role, "should remove all trailing orphaned/or unmatched messages")
}

func TestSanitizeMessages_SkipsWhenDisabled(t *testing.T) {
	t.Parallel()

	cfg := &SessionConfig{
		LLM: internalconfig.LLMConfig{
			DisableContextSanitization: true,
		},
	}

	sess, err := NewSession(nil, cfg, nil, nil, func(any) {}, "system", "")
	require.NoError(t, err)

	// Add trailing assistant with tool calls
	sess.messages = append(sess.messages,
		schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: textContent("hello")},
		schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleAssistant,
			Content: textContent(""),
			ChatAssistantMessage: &schemas.ChatAssistantMessage{
				ToolCalls: []schemas.ChatAssistantMessageToolCall{
					{ID: strPtr("tc1"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("read_file")}},
				},
			},
		},
	)

	before := len(sess.messages)
	sess.sanitizeMessages()

	assert.Equal(t, before, len(sess.messages), "should not sanitize when disabled")
}

func TestSanitizeMessages_EmptyMessages(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// No messages at all
	sess.messages = []schemas.ChatMessage{}

	sess.sanitizeMessages() // should not panic
	assert.Empty(t, sess.messages)
}

func TestSanitizeMessages_RemovesToolResponseAtStart(t *testing.T) {
	t.Parallel()

	sess, err := NewSession(nil, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// A tool response as the very first message (edge case)
	sess.messages = []schemas.ChatMessage{
		{
			Role:            schemas.ChatMessageRoleTool,
			Content:         textContent("orphan"),
			ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: strPtr("tc1")},
		},
	}

	sess.sanitizeMessages()

	assert.Empty(t, sess.messages, "should remove tool response when it's the only message")
}

func TestNewSession_WorkingDirFromConfig(t *testing.T) {
	// Not parallel because t.Chdir is used in subtests

	t.Run("uses WorkingDir from SessionConfig when provided", func(t *testing.T) {
		cfg := &SessionConfig{
			WorkingDir: "/explicit/project/root",
		}
		sess, err := NewSession(nil, cfg, nil, nil, func(any) {}, "", "")
		require.NoError(t, err)
		assert.Equal(t, "/explicit/project/root", sess.WorkingDir)
	})

	t.Run("empty WorkingDir when SessionConfig has empty WorkingDir", func(t *testing.T) {
		// When SessionConfig has empty WorkingDir, WorkingDir stays empty
		// because SetContext is the sole authority for project root in daemon mode.
		cfg := &SessionConfig{WorkingDir: ""}
		sess, err := NewSession(nil, cfg, nil, nil, func(any) {}, "", "")
		require.NoError(t, err)
		assert.Equal(t, "", sess.WorkingDir)
	})

	t.Run("empty WorkingDir when SessionConfig is nil", func(t *testing.T) {
		// When SessionConfig is nil, WorkingDir stays empty
		// because SetContext is the sole authority for project root in daemon mode.
		sess, err := NewSession(nil, nil, nil, nil, func(any) {}, "", "")
		require.NoError(t, err)
		assert.Equal(t, "", sess.WorkingDir)
	})

	t.Run("project root from config takes precedence", func(t *testing.T) {
		// Even if we're in a different directory, the config's WorkingDir wins
		processDir := t.TempDir()
		projectDir := t.TempDir()
		t.Chdir(processDir)

		cfg := &SessionConfig{WorkingDir: projectDir}
		sess, err := NewSession(nil, cfg, nil, nil, func(any) {}, "", "")
		require.NoError(t, err)
		assert.Equal(t, projectDir, sess.WorkingDir, "WorkingDir should use config, not os.Getwd()")
	})
}

func TestSession_ToolCallLoopHits_TripleIntervention(t *testing.T) {
	t.Parallel()

	tool := &mockTool{name: "loop_tool", output: "result"}
	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "", "")
	require.NoError(t, err)

	toolCall := schemas.ChatAssistantMessageToolCall{
		ID:   strPtr("tc1"),
		Type: strPtr("function"),
		Function: schemas.ChatAssistantMessageToolCallFunction{
			Name:      strPtr("loop_tool"),
			Arguments: `{"same":"args"}`,
		},
	}

	// Trigger loop detection 3 separate times
	for i := 0; i < 3; i++ {
		// Need 3 identical calls to trigger one loop detection
		for j := 0; j < 3; j++ {
			sess.processToolCalls(context.Background(), []schemas.ChatAssistantMessageToolCall{toolCall})
		}
	}

	assert.Equal(t, 3, sess.toolCallLoopHits, "should have 3 loop interventions")
}

func TestSession_ToolCallLoopHits_ResetsOnPrepareUserMessage(t *testing.T) {
	t.Parallel()

	tool := &mockTool{name: "loop_tool", output: "result"}
	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "", "")
	require.NoError(t, err)

	toolCall := schemas.ChatAssistantMessageToolCall{
		ID:   strPtr("tc1"),
		Type: strPtr("function"),
		Function: schemas.ChatAssistantMessageToolCallFunction{
			Name:      strPtr("loop_tool"),
			Arguments: `{"same":"args"}`,
		},
	}

	// Trigger loop detection
	for j := 0; j < 3; j++ {
		sess.processToolCalls(context.Background(), []schemas.ChatAssistantMessageToolCall{toolCall})
	}
	assert.Equal(t, 1, sess.toolCallLoopHits)

	// prepareUserMessage should reset toolCallLoopHits
	sess.prepareUserMessage("new prompt", nil)
	assert.Equal(t, 0, sess.toolCallLoopHits, "loop hits should be reset on new user message")
	assert.Equal(t, 0, sess.toolCallRepetitionCount, "repetition count should be reset on new user message")
	assert.Equal(t, "", sess.lastToolCallKey, "last tool call key should be reset on new user message")
}

// TestSession_ProcessToolCalls_ConcurrentDispatch verifies that multiple tool
// calls are dispatched concurrently rather than sequentially. If calls were
// serial, 3 tools each sleeping 100ms would take ~300ms. With concurrent
// dispatch, the total should be closer to ~100ms.
func TestSession_ProcessToolCalls_ConcurrentDispatch(t *testing.T) {
	t.Parallel()

	tool := &mockToolSlow{name: "slow_tool"}
	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// Use distinct args to avoid loop detection
	toolCalls := make([]schemas.ChatAssistantMessageToolCall, 3)
	for i := range toolCalls {
		toolCalls[i] = schemas.ChatAssistantMessageToolCall{
			ID:   strPtr(fmt.Sprintf("tc%d", i)),
			Type: strPtr("function"),
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      strPtr("slow_tool"),
				Arguments: fmt.Sprintf("{\"i\":%d}", i),
			},
		}
	}

	start := time.Now()
	messages, shouldReturn := sess.processToolCalls(context.Background(), toolCalls)
	elapsed := time.Since(start)

	assert.False(t, shouldReturn)
	require.Len(t, messages, 3)

	// Each tool sleeps 100ms. If serial, ~300ms. If concurrent, ~100ms.
	// Use 250ms as threshold (allows scheduling overhead but catches serial).
	assert.Less(t, elapsed, 250*time.Millisecond,
		"3 x 100ms tools should complete in ~100ms with concurrent dispatch, took %v", elapsed)
}

// TestSession_ProcessToolCalls_PreservesOrder verifies that even though tool
// calls execute concurrently, the response messages are returned in the same
// order as the input tool calls.
func TestSession_ProcessToolCalls_PreservesOrder(t *testing.T) {
	t.Parallel()

	tools := []Tool{
		&mockTool{name: "tool_a", output: "result_a"},
		&mockTool{name: "tool_b", output: "result_b"},
		&mockTool{name: "tool_c", output: "result_c"},
	}
	sess, err := NewSession(nil, &SessionConfig{}, tools, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// Register all tools in catalog
	sess.AddTools(tools)

	toolCalls := []schemas.ChatAssistantMessageToolCall{
		{ID: strPtr("tc0"), Type: strPtr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("tool_a"), Arguments: "{}"}},
		{ID: strPtr("tc1"), Type: strPtr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("tool_b"), Arguments: "{}"}},
		{ID: strPtr("tc2"), Type: strPtr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("tool_c"), Arguments: "{}"}},
	}

	messages, shouldReturn := sess.processToolCalls(context.Background(), toolCalls)

	assert.False(t, shouldReturn)
	require.Len(t, messages, 3)

	// Verify order is preserved
	assert.Equal(t, "result_a", msgContentStr(messages[0]))
	assert.Equal(t, "result_b", msgContentStr(messages[1]))
	assert.Equal(t, "result_c", msgContentStr(messages[2]))
}

// TestSession_ProcessToolCalls_MixedValidAndUnknown verifies that a mix of
// unknown and valid tool calls produces correct messages — unknown tools get
// error messages (added during pre-validation), valid tools get their results
// (added after concurrent dispatch), and order is preserved.
func TestSession_ProcessToolCalls_MixedValidAndUnknown(t *testing.T) {
	t.Parallel()

	tool := &mockTool{name: "known_tool", output: "ok"}
	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "", "")
	require.NoError(t, err)

	toolCalls := []schemas.ChatAssistantMessageToolCall{
		{ID: strPtr("tc0"), Type: strPtr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("known_tool"), Arguments: "{}"}},
		{ID: strPtr("tc1"), Type: strPtr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("unknown_tool"), Arguments: "{}"}},
		{ID: strPtr("tc2"), Type: strPtr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: strPtr("known_tool"), Arguments: "{}"}},
	}

	messages, shouldReturn := sess.processToolCalls(context.Background(), toolCalls)

	assert.False(t, shouldReturn)
	require.Len(t, messages, 3)

	// First message: known tool result
	assert.Equal(t, "ok", msgContentStr(messages[0]))
	// Second message: unknown tool error
	assert.Contains(t, msgContentStr(messages[1]), "unknown tool")
	// Third message: known tool result
	assert.Equal(t, "ok", msgContentStr(messages[2]))
}

// mockToolSlow is a tool that sleeps for a fixed duration to verify concurrent
// dispatch in processToolCalls.
type mockToolSlow struct {
	name string
}

func (t *mockToolSlow) Name() string        { return t.name }
func (t *mockToolSlow) Description() string { return "A slow mock tool" }
func (t *mockToolSlow) Call(ctx context.Context, input string) (string, error) {
	time.Sleep(100 * time.Millisecond)
	return "done", nil
}
func (t *mockToolSlow) Format(input, result string, err error) string {
	return t.name + ": " + result
}
func (t *mockToolSlow) ParameterSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

// sessionIDCaptureTool captures the session ID from the context.
type sessionIDCaptureTool struct {
	capturedSessionID string
}

func (t *sessionIDCaptureTool) Name() string        { return "capture_session_id" }
func (t *sessionIDCaptureTool) Description() string { return "Captures session ID from context" }
func (t *sessionIDCaptureTool) Call(ctx context.Context, input string) (string, error) {
	t.capturedSessionID = tools.SessionIDFromContext(ctx)
	return t.capturedSessionID, nil
}
func (t *sessionIDCaptureTool) Format(input, result string, err error) string {
	return result
}
func (t *sessionIDCaptureTool) ParameterSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

// repoInfoCaptureTool captures the per-call RepoInfo from the context.
type repoInfoCaptureTool struct {
	captured repo.RepoInfo
	found    bool
}

func (t *repoInfoCaptureTool) Name() string        { return "capture_repo_info" }
func (t *repoInfoCaptureTool) Description() string { return "Captures repo info from context" }
func (t *repoInfoCaptureTool) Call(ctx context.Context, input string) (string, error) {
	t.captured, t.found = tools.RepoInfoFromContext(ctx)
	return "ok", nil
}
func (t *repoInfoCaptureTool) Format(input, result string, err error) string {
	return result
}
func (t *repoInfoCaptureTool) ParameterSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

// TestExecuteToolCall_InjectsRepoInfoIntoContext verifies that executeToolCall
// carries the session's (worktree-aware) RepoInfo into the tool call context,
// and that the zero RepoInfo injects nothing. (edict 943)
func TestExecuteToolCall_InjectsRepoInfoIntoContext(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()

	t.Run("session repo info is propagated", func(t *testing.T) {
		captureTool := &repoInfoCaptureTool{}
		want := repo.RepoInfo{
			ProjectRoot:  "/main",
			WorktreePath: ".agents/worktrees/e42",
			IsWorktree:   true,
		}
		sess, err := NewSession(mockLLM, &SessionConfig{RepoInfo: want}, []Tool{captureTool}, nil, func(any) {}, "", "test-channel")
		require.NoError(t, err)

		sess.executeToolCall(context.Background(), captureTool, "call-1", "capture_repo_info", `{}`)
		assert.True(t, captureTool.found)
		assert.Equal(t, want, captureTool.captured)
	})

	t.Run("zero repo info injects nothing", func(t *testing.T) {
		captureTool := &repoInfoCaptureTool{}
		sess, err := NewSession(mockLLM, &SessionConfig{}, []Tool{captureTool}, nil, func(any) {}, "", "test-channel")
		require.NoError(t, err)

		sess.executeToolCall(context.Background(), captureTool, "call-1", "capture_repo_info", `{}`)
		assert.False(t, captureTool.found)
	})
}

// TestExecuteToolCall_InjectsSessionIDIntoContext verifies that
// executeToolCall injects the session's ID into the context, making it
// available to tools via tools.SessionIDFromContext. (edict 717)
func TestExecuteToolCall_InjectsSessionIDIntoContext(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	captureTool := &sessionIDCaptureTool{}
	sess, err := NewSession(mockLLM, &SessionConfig{}, []Tool{captureTool}, nil, func(any) {}, "", "test-channel")
	require.NoError(t, err)

	msg := sess.executeToolCall(context.Background(), captureTool, "call-1", "capture_session_id", `{}`)
	assert.Equal(t, schemas.ChatMessageRoleTool, msg.Role)
	assert.Equal(t, sess.ID, captureTool.capturedSessionID,
		"tool should receive the session's ID via context")
}

// TestExecuteToolCall_InjectsSessionIDViaScheduler verifies that the session
// ID propagates through the scheduler path as well. (edict 717)
// --- ATIF Integration Tests ---

// mockAtifRecorder is a test recorder that captures ATIF events for verification.
type mockAtifRecorder struct {
	events         []string
	lastTurnEnded  atifRecorderMessage
	lastToolResult []atifRecorderToolResult
}

func (m *mockAtifRecorder) Start() {
	m.events = append(m.events, "start")
}
func (m *mockAtifRecorder) Close() {
	m.events = append(m.events, "close")
}
func (m *mockAtifRecorder) TurnStarted() {
	m.events = append(m.events, "turn_start")
}
func (m *mockAtifRecorder) TurnEnded(msg atifRecorderMessage, toolResults []atifRecorderToolResult) {
	m.events = append(m.events, "turn_end")
	m.lastTurnEnded = msg
	m.lastToolResult = toolResults
}
func (m *mockAtifRecorder) MessageStarted(msg atifRecorderMessage) {
	m.events = append(m.events, "msg_start:"+msg.Role)
}
func (m *mockAtifRecorder) MessageEnded(msg atifRecorderMessage) {
	m.events = append(m.events, "msg_end:"+msg.Role)
}
func (m *mockAtifRecorder) ToolExecutionStarted(toolCallID, toolName string, args any) {
	m.events = append(m.events, "tool_start:"+toolName)
}
func (m *mockAtifRecorder) ToolExecutionEnded(toolCallID, toolName string, result string, isError bool) {
	m.events = append(m.events, "tool_end:"+toolName)
}
func (m *mockAtifRecorder) ToolExecutionUpdated(toolCallID, toolName string, partialResult string, args any) {
	m.events = append(m.events, "tool_update:"+toolName)
}
func (m *mockAtifRecorder) ModelChanged(provider, modelID string) {
	m.events = append(m.events, "model_change:"+modelID)
}
func (m *mockAtifRecorder) ThinkingLevelChanged(level string) {
	m.events = append(m.events, "thinking_level_change:"+level)
}

// compile-time check
var _ atifRecorder = (*mockAtifRecorder)(nil)

func TestSession_SetAtifRecorder_StartsRecorder(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	rec := &mockAtifRecorder{}
	sess.SetAtifRecorder(rec)
	require.Contains(t, rec.events, "start", "SetAtifRecorder should call Start()")
}

func TestSession_SetAtifRecorder_NilClearsRecorder(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	rec := &mockAtifRecorder{}
	sess.SetAtifRecorder(rec)
	assert.True(t, sess.atifRecorder != nil)

	sess.SetAtifRecorder(nil)
	assert.Nil(t, sess.atifRecorder, "setting nil should clear the recorder")
}

func TestSession_CloseAtif_ClosesRecorder(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	rec := &mockAtifRecorder{}
	sess.SetAtifRecorder(rec)
	sess.closeAtif()
	require.Contains(t, rec.events, "close", "closeAtif should call Close()")
	assert.Nil(t, sess.atifRecorder, "recorder should be nil after closeAtif")
}

func TestSession_CloseAtif_NoRecorder(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// Should not panic
	sess.closeAtif()
}

func TestSession_AtifHooks_NoRecorder(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// None of these should panic or crash when no recorder is set
	sess.atifTurnStarted()
	sess.atifTurnEnded(atifRecorderMessage{}, nil)
	sess.atifMessageStarted(atifRecorderMessage{})
	sess.atifMessageEnded(atifRecorderMessage{})
	sess.atifToolExecutionStarted("id", "tool", nil)
	sess.atifToolExecutionEnded("id", "tool", "result", false)
}

func TestSession_AtifHooks_WithRecorder(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	rec := &mockAtifRecorder{}
	sess.SetAtifRecorder(rec)

	// Test each hook
	sess.atifTurnStarted()
	sess.atifMessageStarted(atifRecorderMessage{Role: "user"})
	sess.atifMessageEnded(atifRecorderMessage{Role: "user"})
	sess.atifMessageStarted(atifRecorderMessage{Role: "assistant"})
	sess.atifMessageEnded(atifRecorderMessage{Role: "assistant"})
	sess.atifToolExecutionStarted("call_1", "read", map[string]any{"path": "/app/file.txt"})
	sess.atifToolExecutionEnded("call_1", "read", "file content", false)
	sess.atifTurnEnded(atifRecorderMessage{Role: "assistant", StopReason: "stop"}, nil)

	expected := []string{
		"start",
		"turn_start",
		"msg_start:user",
		"msg_end:user",
		"msg_start:assistant",
		"msg_end:assistant",
		"tool_start:read",
		"tool_end:read",
		"turn_end",
		"close",
	}

	sess.closeAtif()
	assert.Equal(t, expected, rec.events, "ATIF events should be recorded in order")
}

func TestSession_AtifBuildAssistantMsg(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	choice := &responseChoice{
		Content:          "Hello!",
		ReasoningContent: "I think...",
		StopReason:       "stop",
		PromptTokens:     10,
		CompletionTokens: 5,
		CacheRead:        7,
		CacheWrite:       2,
		Reasoning:        3,
		InputCost:        0.001,
		OutputCost:       0.002,
		TotalCost:        0.003,
		ToolCalls: []schemas.ChatAssistantMessageToolCall{
			{
				ID: strPtr("call_1"),
				Function: schemas.ChatAssistantMessageToolCallFunction{
					Name:      strPtr("read"),
					Arguments: `{"path": "/app/file.txt"}`,
				},
			},
		},
	}

	msg := sess.buildAssistantMsg(choice, "Hello!")
	assert.Equal(t, "assistant", msg.Role)
	assert.Equal(t, "stop", msg.StopReason)
	require.Len(t, msg.Content, 3) // text + thinking + toolCall
	assert.Equal(t, "text", msg.Content[0].Type)
	assert.Equal(t, "Hello!", *msg.Content[0].Text)
	assert.Equal(t, "thinking", msg.Content[1].Type)
	assert.Equal(t, "I think...", *msg.Content[1].Thinking)
	assert.Equal(t, "toolCall", msg.Content[2].Type)
	assert.Equal(t, "call_1", msg.Content[2].ToolCallID)
	assert.Equal(t, "read", msg.Content[2].ToolName)
	require.NotNil(t, msg.Usage)
	assert.Equal(t, 10, msg.Usage.Input)
	assert.Equal(t, 5, msg.Usage.Output)
	assert.Equal(t, 15, msg.Usage.TotalTokens)
	assert.Equal(t, 7, msg.Usage.CacheRead)
	assert.Equal(t, 2, msg.Usage.CacheWrite)
	assert.Equal(t, 3, msg.Usage.Reasoning)
	require.NotNil(t, msg.Usage.Cost)
	assert.InDelta(t, 0.001, msg.Usage.Cost.Input, 0.00001)
	assert.InDelta(t, 0.002, msg.Usage.Cost.Output, 0.00001)
	assert.InDelta(t, 0.003, msg.Usage.Cost.Total, 0.00001)
}

func TestSession_AtifBuildAssistantMsg_NoToolCalls(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	choice := &responseChoice{
		Content:          "Hello!",
		ReasoningContent: "",
		StopReason:       "stop",
		PromptTokens:     10,
		CompletionTokens: 5,
	}

	msg := sess.buildAssistantMsg(choice, "Hello!")
	assert.Equal(t, "assistant", msg.Role)
	require.Len(t, msg.Content, 1) // only text
	assert.Equal(t, "text", msg.Content[0].Type)
	assert.Equal(t, "Hello!", *msg.Content[0].Text)
}

// TestSession_AskWithStreaming_TurnEndFollowsAssistantEnd verifies the ATIF
// lifecycle: the final assistant message_end is immediately followed by a
// turn_end on the normal (no-tool) stop path.
func TestSession_AskWithStreaming_TurnEndFollowsAssistantMessage(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are helpful", "ch")
	require.NoError(t, err)

	rec := &mockAtifRecorder{}
	sess.SetAtifRecorder(rec)

	_, err = sess.AskWithStreaming(context.Background(), "Hello", nil)
	require.NoError(t, err)
	sess.closeAtif()

	// Assert the last two recorded events are assistant message_end then turn_end.
	assistantEndIdx := -1
	turnEndIdx := -1
	for i, e := range rec.events {
		switch {
		case e == "msg_end:assistant":
			assistantEndIdx = i
		case e == "turn_end":
			turnEndIdx = i
		}
	}
	assert.Greater(t, assistantEndIdx, -1, "should have an assistant message_end")
	assert.Greater(t, turnEndIdx, -1, "should have a turn_end")
	assert.Equal(t, assistantEndIdx+1, turnEndIdx,
		"final assistant message_end must be immediately followed by turn_end")

	// The turn_end should describe the final assistant answer.
	assert.Equal(t, "assistant", rec.lastTurnEnded.Role)
	assert.Equal(t, "stop", rec.lastTurnEnded.StopReason)
}

// TestSession_AskWithStreaming_ToolResultContent verifies that turn_end
// toolResults carry the non-empty tool content text through the recorder.
// We drive the full streaming path with a custom provider that returns a
// tool_call then a final answer, and assert the turn_end toolResults content.
func TestSession_AskWithStreaming_ToolResultContent(t *testing.T) {
	mockLLM := &toolResultProvider{}
	tool := &mockTool{name: "confirmer", output: `{"ok": true}`}
	sess, err := NewSession(mockLLM, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "You are helpful", "ch")
	require.NoError(t, err)
	sess.model = mockLLM
	sess.Provider = "test"
	sess.Model = "test-model"

	rec := &mockAtifRecorder{}
	sess.SetAtifRecorder(rec)

	_, err = sess.AskWithStreaming(context.Background(), "do the tool", nil)
	require.NoError(t, err)
	sess.closeAtif()

	require.NotEmpty(t, rec.lastToolResult, "should have captured tool results in turn_end")
	for i, tr := range rec.lastToolResult {
		require.NotEmptyf(t, tr.Content, "tool result %d should have content", i)
		assert.Equal(t, "text", tr.Content[0].Type)
		require.NotNil(t, tr.Content[0].Text)
	}
}

// TestSession_UpdateModel_EmitsModelChange verifies that changing the model
// emits a model_change recorder event.
func TestSession_UpdateModel_EmitsModelChange(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	rec := &mockAtifRecorder{}
	sess.SetAtifRecorder(rec)

	sess.UpdateModel("openai", "gpt-4o")
	sess.closeAtif()

	assert.Contains(t, rec.events, "model_change:gpt-4o", "UpdateModel should record a model_change")
}

// TestSession_UpdateModel_Idempotent verifies UpdateModel does not re-emit
// model_change when the provider/model are unchanged.
func TestSession_UpdateModel_Idempotent(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{LLM: internalconfig.LLMConfig{Provider: "openai", Model: "gpt-4o"}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	if sess.Provider == "" {
		sess.Provider = "openai"
		sess.Model = "gpt-4o"
	}

	rec := &mockAtifRecorder{}
	sess.SetAtifRecorder(rec)

	sess.UpdateModel("openai", "gpt-4o")
	sess.closeAtif()

	for _, e := range rec.events {
		assert.NotEqual(t, "model_change:gpt-4o", e, "unchanged model change should not be emitted")
	}
}

// TestSession_UpdateReasoningEffort_EmitsThinkingLevelChange verifies that
// changing the reasoning-effort level emits a thinking_level_change recorder
// event and that an unchanged level is idempotent (no re-emission).
func TestSession_UpdateReasoningEffort_EmitsThinkingLevelChange(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	rec := &mockAtifRecorder{}
	sess.SetAtifRecorder(rec)

	sess.UpdateReasoningEffort("high")
	sess.UpdateReasoningEffort("low")
	sess.UpdateReasoningEffort("low") // unchanged -> no new event
	sess.closeAtif()

	assert.Equal(t, 2, countPrefix(rec.events, "thinking_level_change:"),
		"should emit thinking_level_change when the level changes, but not when unchanged")
	assert.Contains(t, rec.events, "thinking_level_change:high")
	assert.Contains(t, rec.events, "thinking_level_change:low")
}

// countPrefix returns the number of events whose string starts with prefix.
func countPrefix(events []string, prefix string) int {
	n := 0
	for _, e := range events {
		if strings.HasPrefix(e, prefix) {
			n++
		}
	}
	return n
}

// TestSession_UsagePlumbing_SurfacesCacheCostReasoning feeds a provider whose
// usage carries cache tokens, cost, and reasoning tokens and asserts those
// surface in the ATIF recorder's RecorderUsage/RecorderCost via the last
// assistant message.
func TestSession_UsagePlumbing_SurfacesCacheCostReasoning(t *testing.T) {
	cacheRead := 30
	cacheWrite := 10
	reasoning := 5
	cost := &schemas.BifrostCost{
		InputCost:  0.00001,
		OutputCost: 0.00002,
		TotalCost:  0.00003,
	}
	mockLLM := mocks.NewLLMProviderWithChunks([]mocks.StreamingChunk{
		{Content: "hello", FinishReason: "stop", Usage: &schemas.BifrostLLMUsage{
			PromptTokens:     100,
			CompletionTokens: 50,
			TotalTokens:      150,
			PromptTokensDetails: &schemas.ChatPromptTokensDetails{
				CachedReadTokens:  cacheRead,
				CachedWriteTokens: cacheWrite,
			},
			CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{
				ReasoningTokens: reasoning,
			},
			Cost: cost,
		}},
	})

	sess, err := NewSession(mockLLM, &SessionConfig{LLM: internalconfig.LLMConfig{Provider: "test", Model: "test-model"}}, nil, nil, func(any) {}, "", "ch")
	require.NoError(t, err)
	sess.Provider = "test"
	sess.Model = "test-model"

	rec := &mockAtifRecorder{}
	sess.SetAtifRecorder(rec)

	_, err = sess.AskWithStreaming(context.Background(), "hi", nil)
	require.NoError(t, err)
	sess.closeAtif()

	require.NotNil(t, rec.lastTurnEnded.Usage, "turn_end assistant message should have usage")
	assert.Equal(t, 100, rec.lastTurnEnded.Usage.Input)
	assert.Equal(t, 50, rec.lastTurnEnded.Usage.Output)
	assert.Equal(t, cacheRead, rec.lastTurnEnded.Usage.CacheRead)
	assert.Equal(t, cacheWrite, rec.lastTurnEnded.Usage.CacheWrite)
	assert.Equal(t, reasoning, rec.lastTurnEnded.Usage.Reasoning)
	require.NotNil(t, rec.lastTurnEnded.Usage.Cost)
	assert.InDelta(t, 0.00001, rec.lastTurnEnded.Usage.Cost.Input, 0.0000001)
	assert.InDelta(t, 0.00002, rec.lastTurnEnded.Usage.Cost.Output, 0.0000001)
	assert.InDelta(t, 0.00003, rec.lastTurnEnded.Usage.Cost.Total, 0.0000001)
}

// TestSession_NonStreamingCostPlumbing verifies the non-streaming branch of
// doGenerateLLMResponse reads the right BifrostCost fields (bifrost v1.20.0
// renamed InputTokensCost->InputCost and OutputTokensCost->OutputCost, e1156).
//
// The streaming branch is covered by
// TestSession_UsagePlumbing_SurfacesCacheCostReasoning; the non-streaming
// branch is a separate copy of the same three usageCost(...) calls, reached
// only by the compaction summarizer. Without this test, swapping InputCost and
// OutputCost on that branch passes the whole suite while silently reporting
// input cost as output cost.
func TestSession_NonStreamingCostPlumbing(t *testing.T) {
	const (
		inCost  = 0.00011
		outCost = 0.00022
		totCost = 0.00033
	)
	mockLLM := mocks.NewLLMProvider()
	mockLLM.SetStaticResponse(&schemas.BifrostChatResponse{
		ID: "mock-chatcmpl-123",
		Choices: []schemas.BifrostResponseChoice{
			{
				Index: 0,
				ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
					Delta: &schemas.ChatStreamResponseChoiceDelta{
						Content: strPtr("done"),
					},
				},
				FinishReason: strPtr("stop"),
			},
		},
		Usage: &schemas.BifrostLLMUsage{
			PromptTokens:     11,
			CompletionTokens: 22,
			TotalTokens:      33,
			Cost: &schemas.BifrostCost{
				InputCost:  inCost,
				OutputCost: outCost,
				TotalCost:  totCost,
			},
		},
	})

	sess, err := NewSession(mockLLM,
		&SessionConfig{LLM: internalconfig.LLMConfig{Provider: "test", Model: "test-model"}},
		nil, nil, func(any) {}, "", "ch")
	require.NoError(t, err)
	sess.Provider = "test"
	sess.Model = "test-model"

	choice, err := sess.generateLLMResponse(context.Background(), false)
	require.NoError(t, err)
	require.NotNil(t, choice)

	assert.InDelta(t, inCost, choice.InputCost, 1e-9,
		"InputCost must come from BifrostCost.InputCost, not OutputCost")
	assert.InDelta(t, outCost, choice.OutputCost, 1e-9,
		"OutputCost must come from BifrostCost.OutputCost, not InputCost")
	assert.InDelta(t, totCost, choice.TotalCost, 1e-9,
		"TotalCost must come from BifrostCost.TotalCost")
}

// TestSession_AskWithStreaming_MaxTokensEndsTurn verifies that the max-tokens
// truncation exit path still emits exactly one turn_end and that the final
// assistant message_end is immediately followed by it.
func TestSession_AskWithStreaming_MaxTokensEndsTurn(t *testing.T) {
	mockLLM := mocks.NewLLMProviderWithChunks([]mocks.StreamingChunk{
		{Content: "truncated", FinishReason: "max_tokens"},
	})
	sess, err := NewSession(mockLLM, &SessionConfig{LLM: internalconfig.LLMConfig{MaxTurns: 1}}, nil, nil, func(any) {}, "You are helpful", "ch")
	require.NoError(t, err)

	rec := &mockAtifRecorder{}
	sess.SetAtifRecorder(rec)

	resp, err := sess.AskWithStreaming(context.Background(), "Hello", nil)
	require.NoError(t, err)
	assert.Contains(t, resp, "[Response truncated due to length limit]")
	sess.closeAtif()

	// Exactly one turn_end must exist and it must follow the assistant's
	// message_end immediately on the truncation path.
	endIdx := -1
	turnEndIdx := -1
	for i, e := range rec.events {
		switch {
		case e == "msg_end:assistant":
			endIdx = i
		case e == "turn_end":
			turnEndIdx = i
		}
	}
	assert.Greater(t, endIdx, -1, "should have an assistant message_end on max_tokens path")
	assert.Greater(t, turnEndIdx, -1, "should emit a turn_end on max_tokens path")
	assert.Equal(t, endIdx+1, turnEndIdx, "assistant message_end must be immediately followed by turn_end on max_tokens path")
	assert.Equal(t, "assistant", rec.lastTurnEnded.Role)
	assert.Equal(t, "max_tokens", rec.lastTurnEnded.StopReason)
}

// TestSession_AskWithStreaming_CtxCancelEndsTurn verifies that the context
// cancellation exit path still emits exactly one turn_end so no turn is left
// open when the stream is interrupted.
func TestSession_AskWithStreaming_CtxCancelEndsTurn(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	mockLLM.DelayBetweenChunks = 50 * time.Millisecond
	mockLLM.SetStreamingChunks([]mocks.StreamingChunk{
		{Content: "Slow "},
		{Content: "response here", FinishReason: "stop"},
	})

	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, func(any) {}, "You are a helpful assistant", "test-channel")
	require.NoError(t, err)

	rec := &mockAtifRecorder{}
	sess.SetAtifRecorder(rec)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	_, err = sess.AskWithStreaming(ctx, "Hello", nil)
	require.Equal(t, context.Canceled, err)
	sess.closeAtif()

	// Cancellation must still close the turn with exactly one turn_end.
	var turnEnds []string
	for _, e := range rec.events {
		if e == "turn_end" {
			turnEnds = append(turnEnds, e)
		}
	}
	assert.Len(t, turnEnds, 1, "cancellation should emit exactly one turn_end")
}

// TestSession_AskWithStreaming_ErrorStopReasonEndsTurn verifies that the
// error/content_filter stop-reason exit path still emits a turn_end after the
// assistant message_end so the trajectory stays well-formed on provider error.
func TestSession_AskWithStreaming_ErrorStopReasonEndsTurn(t *testing.T) {
	mockLLM := mocks.NewLLMProviderWithChunks([]mocks.StreamingChunk{
		{Content: "oops", FinishReason: "content_filter"},
	})
	sess, err := NewSession(mockLLM, &SessionConfig{LLM: internalconfig.LLMConfig{MaxTurns: 1}}, nil, nil, func(any) {}, "You are helpful", "ch")
	require.NoError(t, err)

	rec := &mockAtifRecorder{}
	sess.SetAtifRecorder(rec)

	_, err = sess.AskWithStreaming(context.Background(), "Hello", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stop_reason=content_filter")
	sess.closeAtif()

	// Exactly one turn_end must follow the assistant message_end on the error path.
	endIdx := -1
	turnEndIdx := -1
	for i, e := range rec.events {
		switch {
		case e == "msg_end:assistant":
			endIdx = i
		case e == "turn_end":
			turnEndIdx = i
		}
	}
	assert.Greater(t, endIdx, -1, "should emit an assistant message_end on error path")
	assert.Greater(t, turnEndIdx, -1, "should emit a turn_end on error path")
	assert.Equal(t, endIdx+1, turnEndIdx, "assistant message_end must be immediately followed by turn_end on error path")
}

func TestExecuteToolCall_InjectsSessionIDViaScheduler(t *testing.T) {
	mockLLM := mocks.NewLLMProvider()
	captureTool := &sessionIDCaptureTool{}
	sched := runners.NewCoreToolScheduler(func(any) {})
	sess, err := NewSession(mockLLM, &SessionConfig{}, []Tool{captureTool}, sched, func(any) {}, "", "e717")
	require.NoError(t, err)

	msg := sess.executeToolCall(context.Background(), captureTool, "call-1", "capture_session_id", `{}`)
	assert.Equal(t, schemas.ChatMessageRoleTool, msg.Role)
	assert.Equal(t, sess.ID, captureTool.capturedSessionID,
		"tool should receive the session's ID via context through the scheduler")
}

// TestApproximateContextSize verifies the exported registry helper mirrors
// getModelContextSize's key format and matchContextRule precedence, and returns
// 0 for unknown models.
func TestApproximateContextSize(t *testing.T) {
	assert.Equal(t, 200_000, ApproximateContextSize("anthropic", "claude-3-5-sonnet"))
	// OpenAI gpt-4o has a per-model override ahead of the provider fallback.
	assert.Equal(t, 128_000, ApproximateContextSize("openai", "gpt-4o"))
	// The provider-level fallback applies to otherwise-unknown openai models.
	assert.Equal(t, 128_000, ApproximateContextSize("openai", "some-unknown-openai-model"))
	// The optional openrouter "provider/model" prefix matches the same family rule.
	assert.Equal(t, 200_000, ApproximateContextSize("openrouter", "anthropic/claude-3.5-sonnet"))
	// Routing tags are stripped before matching, as getModelContextSize does.
	assert.Equal(t, 128_000, ApproximateContextSize("openai", "gpt-4o:nitro"))
	// Unknown providers/models yield 0 rather than a fabricated default.
	assert.Equal(t, 0, ApproximateContextSize("cohere", "totally-unknown-model"))
}

// TestSetLingAttribution_ClearsWithBlankLingID verifies the token can be reset:
// a blank ling id returns the session to unattributed output, so a reused
// session never keeps streaming an identity that no longer owns it.
func TestSetLingAttribution_ClearsWithBlankLingID(t *testing.T) {
	sess := &Session{}
	sess.SetLingAttribution("ling-1", "forge")
	assert.Equal(t, "ling-1", sess.lingID)
	assert.Equal(t, "forge", sess.ministerID)

	sess.SetLingAttribution("", "")
	assert.Empty(t, sess.lingID)
	assert.Empty(t, sess.ministerID)
}

// --- e1069/e1134: provider-reported MaxOutputTokens feeds the compaction reserve ---

// maxOutputProbeProvider advertises a model with the given output cap and
// records every request's MaxCompletionTokens, so tests can assert that the
// request carried none.
type maxOutputProbeProvider struct {
	listCalls int
	maxOut    int    // advertised MaxOutputTokens; 0 = advertise none
	sent      []*int // one entry per chat request; nil = request carried no cap
}

func (p *maxOutputProbeProvider) ListModelsRequest(_ *schemas.BifrostContext, _ *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	p.listCalls++
	m := schemas.Model{ID: "e1069-cap-model"}
	if p.maxOut > 0 {
		ctxLen := 1_000_000
		m.ContextLength = &ctxLen
		m.MaxOutputTokens = &p.maxOut
	}
	return &schemas.BifrostListModelsResponse{Data: []schemas.Model{m}}, nil
}

func (p *maxOutputProbeProvider) ListAllModels(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return p.ListModelsRequest(ctx, req)
}

func (p *maxOutputProbeProvider) ChatCompletionRequest(_ *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	// Record the request's cap unconditionally: a nil entry means the request
	// carried no MaxCompletionTokens, which is distinct from "no request".
	var sent *int
	if req.Params != nil && req.Params.MaxCompletionTokens != nil {
		v := *req.Params.MaxCompletionTokens
		sent = &v
	}
	p.sent = append(p.sent, sent)
	content := "ok"
	return &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{{
			ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
				Delta: &schemas.ChatStreamResponseChoiceDelta{Content: &content},
			},
			FinishReason: strPtr("stop"),
		}},
	}, nil
}

func (p *maxOutputProbeProvider) ChatCompletionStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	// Record the cap through the same path as the non-streaming request.
	_, _ = p.ChatCompletionRequest(ctx, req)
	ch := make(chan *schemas.BifrostStreamChunk)
	go func() {
		defer close(ch)
		content := "ok"
		ch <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{{
				ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
					Delta: &schemas.ChatStreamResponseChoiceDelta{Content: &content},
				},
				FinishReason: strPtr("stop"),
			}},
		}}
	}()
	return ch, nil
}

// e1069/e1134: a model whose provider metadata reports MaxOutputTokens below
// the 262144 default sizes the compaction reserve from that advertised value,
// while the request carries no MaxCompletionTokens at all — the field is nil on
// the wire so bifrost supplies the provider's model-aware default.
func TestOutputReserve_UsesProviderReportedCap(t *testing.T) {
	// Not t.Parallel(): asserts on the shared modelMaxOutputByKey cache.
	modelMaxOutputByKey.Delete("openai:e1069-cap-model")

	prov := &maxOutputProbeProvider{maxOut: 131_072}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "e1069-cap-model",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	sess.RegisterCourtTools([]Tool{&mockTool{name: "e1069-tool"}})

	assert.Equal(t, 131_072, sess.outputReserve())

	_, err = sess.AskWithStreaming(context.Background(), "ping", nil)
	require.NoError(t, err)
	require.Len(t, prov.sent, 1, "the request must have been recorded")
	assert.Nil(t, prov.sent[0], "a tool-enabled request must carry NO MaxCompletionTokens")

	// The provider-reported cap is shared and cached per provider:model: a
	// second session must not re-probe for the cap.
	listCallsBefore := prov.listCalls
	sess2, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "e1069-cap-model",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	assert.Equal(t, 131_072, sess2.outputReserve())
	assert.Equal(t, listCallsBefore, prov.listCalls, "provider-reported cap is shared; second session must not re-probe")
}

// e1069: with no provider-reported cap, the hardcoded map wins; with neither,
// the 262144 default applies to the reserve.
func TestOutputReserve_FallbackChain(t *testing.T) {
	// Not t.Parallel(): asserts on the shared modelMaxOutputByKey cache.
	modelMaxOutputByKey.Delete("openai:e1069-cap-model")

	prov := &maxOutputProbeProvider{maxOut: 0} // provider advertises no cap
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "e1069-cap-model",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// No provider cap, model unknown to the map: the blanket default.
	assert.Equal(t, 262_144, sess.outputReserve())

	// No provider cap, model in the hardcoded map: the map wins.
	mapped, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "minimax.minimax-m2.5",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	assert.Equal(t, 8_192, mapped.outputReserve())

	// The unanswered probe is memoized per session, not shared: a later call
	// must not re-probe, but a fresh session may probe again.
	_ = sess.outputReserve()
	callsAfterFirst := prov.listCalls
	_ = sess.outputReserve()
	assert.Equal(t, callsAfterFirst, prov.listCalls, "unanswered probe must not re-probe per keystroke")
}

// e1134: the no-tools path must also carry no MaxCompletionTokens.
func TestOutputReserve_NoToolsRequestCarriesNoCap(t *testing.T) {
	// Not t.Parallel(): asserts on the shared modelMaxOutputByKey cache.
	modelMaxOutputByKey.Delete("openai:e1134-no-tools-model")

	prov := &maxOutputProbeProvider{maxOut: 131_072}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "e1134-no-tools-model",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	_, err = sess.AskWithStreaming(context.Background(), "ping", nil)
	require.NoError(t, err)
	require.Len(t, prov.sent, 1, "the request must have been recorded")
	assert.Nil(t, prov.sent[0], "a request without tools must carry NO MaxCompletionTokens")
}

// e1075 regression: an unsupported provider must never be probed at session
// init or on a render-loop context-size lookup — the probe made bifrost
// lazily create a provider queue for a provider that failed to initialize,
// and the subsequent chat request wedged forever in that queue's send.
func TestProviderProbe_UnsupportedNeverProbed(t *testing.T) {
	t.Setenv("HARBOR_BOGUS_PROVIDER_BASE_URL", "")
	t.Setenv("GOOGLEAI_BASE_URL", "")
	t.Setenv("GEMINI_BASE_URL", "")

	prov := &networkTrackingProvider{}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "harbor-bogus-provider",
		Model:    "harbor-bogus-model",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// Context-size lookups (the TUI's per-render path) must never probe the
	// bogus provider: no network call, and the fallback resolution applies.
	assert.Equal(t, defaultUnknownContextRef, sess.getModelContextSize())
	assert.Equal(t, 0, prov.listCalls, "unsupported provider must never be probed for context size")

	// Repeated render-loop lookups stay at zero probes.
	for i := 0; i < 10; i++ {
		assert.Equal(t, defaultUnknownContextRef, sess.getModelContextSize())
	}
	assert.Equal(t, 0, prov.listCalls, "unsupported provider must never be re-probed")

	// The output-cap path shares the same guard.
	assert.Equal(t, 262_144, sess.outputReserve())
	assert.Equal(t, 0, prov.listCalls, "unsupported provider must never be probed for output cap")

	// A second session for the same unsupported provider also never probes.
	sess2, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "harbor-bogus-provider",
		Model:    "harbor-bogus-model",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	assert.Equal(t, defaultUnknownContextRef, sess2.getModelContextSize())
	assert.Equal(t, 0, prov.listCalls, "unsupported provider must never be probed, in any session")
}

// e1075 regression: a supported provider whose probe fails or returns
// nothing is memoized per provider:model — the failure is never re-probed,
// so a bogus model on a real provider can't storm the provider with probes.
func TestProviderProbe_FailureMemoizedPerKey(t *testing.T) {
	// cohere is a standard bifrost provider, so it is probed; the provider
	// returns an empty list (model unknown), which must be memoized as a
	// failure and never re-probed.
	key := "cohere:e1075-never-advertised"
	providerModelInfoByKey.Delete(key)
	defer providerModelInfoByKey.Delete(key)

	prov := &networkTrackingProvider{}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "cohere",
		Model:    "e1075-never-advertised",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	assert.Equal(t, defaultUnknownContextRef, sess.getModelContextSize())
	assert.Equal(t, 1, prov.listCalls, "first lookup probes once")

	for i := 0; i < 10; i++ {
		assert.Equal(t, defaultUnknownContextRef, sess.getModelContextSize())
	}
	assert.Equal(t, 1, prov.listCalls, "failed probe is memoized per provider:model")

	// A second session for the same key must not re-probe: the failed probe
	// is shared, not just per-session.
	sess2, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "cohere",
		Model:    "e1075-never-advertised",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)
	assert.Equal(t, defaultUnknownContextRef, sess2.getModelContextSize())
	assert.Equal(t, 1, prov.listCalls, "failed probe must not be re-probed across sessions")
}

// e1075 regression: a provider request must be bounded by a watchdog context
// so a wedged provider surfaces as a context error instead of blocking
// forever in a NoDeadline bifrost context.
//
// watchdogBoundProvider blocks until the request context is done, then fails
// the request — it honors the context, unlike hangingLLMProvider (which
// ignores it). This pins the watchdog itself: with the watchdog removed, the
// only cancellation left is the test's 5s parent budget, and the elapsed
// assertion below fails.
type watchdogBoundProvider struct{}

func (watchdogBoundProvider) ChatCompletionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	<-ctx.Done()
	return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "provider wedged (chat)"}}
}

func (watchdogBoundProvider) ChatCompletionStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	<-ctx.Done()
	return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "provider wedged (stream)"}}
}

func (watchdogBoundProvider) ListAllModels(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

func (watchdogBoundProvider) ListModelsRequest(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

func TestGenerateLLMResponse_WatchdogBoundsWedgedProvider(t *testing.T) {
	prov := &watchdogBoundProvider{}
	sess, err := NewSession(prov, &SessionConfig{LLM: internalconfig.LLMConfig{
		Provider: "openai",
		Model:    "e1075-watchdog-model",
	}}, nil, nil, func(any) {}, "", "")
	require.NoError(t, err)

	// 50ms watchdog vs the 5s parent budget: only the watchdog can fire in
	// time. The 2s elapsed bound sits far above scheduler noise but far
	// below the parent — a regression to the pre-e1075 unbounded context
	// fails it.
	sess.providerWatchdog = 50 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	_, err = sess.AskWithStreaming(ctx, "ping", nil)
	elapsed := time.Since(start)
	require.Error(t, err, "a wedged provider must surface as an error, not a hang")
	assert.Less(t, elapsed, 2*time.Second,
		"the provider watchdog (50ms) must bound the request, not the 5s parent budget")
}

// TestFinalizeToolOutputSanitizesBeforeTruncation pins the ordering of the
// tool-output boundary: invalid UTF-8 is repaired before any length decision,
// so the cap is computed from the bytes that are actually sent, never from a
// stale pre-sanitization length.
func TestFinalizeToolOutputSanitizesBeforeTruncation(t *testing.T) {
	raw := "HEAD" + "\xff\xfe\xfd" + "TAIL"
	got := finalizeToolOutput(raw, 1024)
	if !utf8.ValidString(got) {
		t.Fatalf("boundary output is not valid UTF-8: %q", got)
	}
	if !strings.Contains(got, "\uFFFD") {
		t.Fatalf("expected U+FFFD replacement in %q", got)
	}
	// Valid non-ASCII passes through byte-for-byte.
	valid := "─ → 中書令 🏛"
	if got := finalizeToolOutput(valid, 1024); got != valid {
		t.Fatalf("valid non-ASCII mutated: got %q, want %q", got, valid)
	}

	// Ordering: this raw string is 10 bytes (under the 10-byte cap) but its
	// run of two invalid bytes becomes one 3-byte U+FFFD, so the sanitized
	// string is 11 and over the cap. Only a sanitize-then-cap ordering can
	// observe that difference.
	narrow := "HEAD" + "\xff\xfe" + "TAIL"
	if len(narrow) > 10 {
		t.Fatalf("test setup: raw must fit the cap, len=%d", len(narrow))
	}
	if got := finalizeToolOutput(narrow, 10); got != "result is too long, please improve your call" {
		t.Fatalf("length decision saw unsanitized bytes: got %q", got)
	}
}

// TestProviderMarshalInvalidUTF8Probe exercises the load-bearing claim: on a
// JIT-encoder build, the provider's sonic config emits invalid bytes verbatim.
// Mirrors vendor/.../providers/utils/utils.go sortedAPI.
func TestProviderMarshalInvalidUTF8Probe(t *testing.T) {
	sortedAPI := sonic.Config{SortMapKeys: true}.Froze()
	body, err := sortedAPI.MarshalIndent(map[string]string{"c": "\xff\xfe\xfd"}, "", "  ")
	require.NoError(t, err)

	if encoder.EnableFallback {
		// compat build: sonic delegates to encoding/json, which repairs.
		assert.False(t, bytes.Contains(body, []byte("\xff")), "fallback build must not emit raw invalid bytes: %q", body)
		assert.True(t, utf8.Valid(body), "fallback body must be valid UTF-8: %q", body)
		t.Log("sonic fallback encoder in this build: the JIT raw-byte leak cannot be reproduced here")
		return
	}

	// JIT build: the wire really does carry invalid bytes.
	assert.True(t, bytes.Contains(body, []byte("\xff")), "JIT build must emit the invalid byte verbatim: %q", body)
	assert.False(t, utf8.Valid(body), "JIT body is expected to be invalid UTF-8: %q", body)
}

// mockToolRawBytes emits output and errors containing invalid UTF-8 without
// sanitizing them. It stands in for any tool the court did not write - an MCP
// tool, a future tool - proving the repair lives at the boundary, not in the
// individual tools.
type mockToolRawBytes struct {
	out string
	err error
}

func (t *mockToolRawBytes) Name() string        { return "raw_bytes_tool" }
func (t *mockToolRawBytes) Description() string { return "emits raw invalid UTF-8" }
func (t *mockToolRawBytes) Call(ctx context.Context, input string) (string, error) {
	return t.out, t.err
}
func (t *mockToolRawBytes) Format(input, result string, err error) string { return "raw" }
func (t *mockToolRawBytes) ParameterSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

// TestSession_ExecuteToolCall_SanitizesRawToolOutput is the load-bearing test
// for the edict: a tool result that no tool-level fix touched still leaves the
// session as valid UTF-8, because executeToolCall is the boundary. Reverting
// executeToolCall to TruncateOutput alone must fail this test.
func TestSession_ExecuteToolCall_SanitizesRawToolOutput(t *testing.T) {
	t.Parallel()

	tool := &mockToolRawBytes{out: "HEAD" + "\xff\xfe\xfd" + "TAIL"}
	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "", "")
	require.NoError(t, err)
	sess.scheduler = nil

	resp := sess.executeToolCall(context.Background(), tool, "tc1", "raw_bytes_tool", "{}")

	content := msgContentStr(resp)
	if !utf8.ValidString(content) {
		t.Fatalf("tool result reached the boundary invalid: %q", content)
	}
	if !strings.Contains(content, "\uFFFD") {
		t.Fatalf("expected U+FFFD replacement in %q", content)
	}
	if !strings.Contains(content, "HEAD") || !strings.Contains(content, "TAIL") {
		t.Fatalf("surrounding text lost: %q", content)
	}
	// The message that will be re-sent every turn must itself be clean.
	payload, err := sonic.ConfigStd.Marshal(resp)
	require.NoError(t, err)
	if !utf8.Valid(payload) {
		t.Fatalf("serialized tool message carries invalid bytes: %q", payload)
	}
}

// TestSession_ExecuteToolCall_SanitizesRawToolError covers the second call site
// in executeToolCall: a provider or tool error may quote raw bytes, and that
// string is also re-sent on every later turn.
func TestSession_ExecuteToolCall_SanitizesRawToolError(t *testing.T) {
	t.Parallel()

	tool := &mockToolRawBytes{err: errors.New("bad file: \xff\xfe\xfd")}
	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "", "")
	require.NoError(t, err)
	sess.scheduler = nil

	resp := sess.executeToolCall(context.Background(), tool, "tc1", "raw_bytes_tool", "{}")

	content := msgContentStr(resp)
	if !utf8.ValidString(content) {
		t.Fatalf("tool error reached the boundary invalid: %q", content)
	}
	if !strings.Contains(content, "Error:") {
		t.Fatalf("error prefix lost: %q", content)
	}
	if !strings.Contains(content, "bad file: ") {
		t.Fatalf("error message lost: %q", content)
	}
}

// TestSession_ExecuteToolCall_SanitizesThroughScheduler proves the repair
// survives the normal execution path, where results arrive over the scheduler
// channel rather than from a direct call.
func TestSession_ExecuteToolCall_SanitizesThroughScheduler(t *testing.T) {
	t.Parallel()

	tool := &mockToolRawBytes{out: "x\xffy"}
	scheduler := runners.NewCoreToolScheduler(func(any) {})
	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, scheduler, func(any) {}, "", "")
	require.NoError(t, err)

	resp := sess.executeToolCall(context.Background(), tool, "tc1", "raw_bytes_tool", "{}")

	content := msgContentStr(resp)
	if !utf8.ValidString(content) {
		t.Fatalf("scheduler path leaked invalid bytes: %q", content)
	}
	if !strings.Contains(content, "\uFFFD") {
		t.Fatalf("expected U+FFFD replacement in %q", content)
	}
}

// TestSession_ExecuteToolCall_TruncationStillAppliesWithInvalidBytes guards the
// interaction: sanitizing must not resurrect output the size cap is meant to
// reject, and the size cap must not resurrect invalid bytes.
func TestSession_ExecuteToolCall_TruncationStillAppliesWithInvalidBytes(t *testing.T) {
	t.Parallel()

	huge := strings.Repeat("ab\xffcd", 20*1024) // ~100KB of invalid-bearing output
	tool := &mockToolRawBytes{out: huge}
	sess, err := NewSession(nil, &SessionConfig{}, []Tool{tool}, nil, func(any) {}, "", "")
	require.NoError(t, err)
	sess.scheduler = nil

	resp := sess.executeToolCall(context.Background(), tool, "tc1", "raw_bytes_tool", "{}")

	content := msgContentStr(resp)
	assert.Contains(t, content, "result is too long")
	assert.True(t, utf8.ValidString(content), "truncation notice must be valid UTF-8: %q", content)
}
