package court

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/maximhq/bifrost/core/providers/bedrock"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBedrockClaude5RequestsAdaptiveThinking pins the behaviour Issue #194
// reported: a Bedrock Claude 5-series model with a non-empty reasoning effort
// must be sent thinking.type "adaptive" plus output_config.effort, never the
// budget_tokens form ("enabled") that the Anthropic 5-series rejects with a 400.
//
// asimi sends only reasoning.effort (court/session.go, doGenerateLLMResponse);
// bifrost picks the thinking mode from its model capability table. That table
// was stale in the vendored v1.5.17, so this asserts against the converter
// asimi's request actually reaches — the closest point asimi can observe the
// wire shape. The provider layer above it only serializes this struct.
func TestBedrockClaude5RequestsAdaptiveThinking(t *testing.T) {
	// The gate is case-insensitive and separator-tolerant ("5.5", "5-5", and
	// provider/date suffixes all match), so pin the real Bedrock form rather
	// than a spelling the matcher merely tolerates.
	const reportedModel = "anthropic.claude-sonnet-5-5-v1:0"

	thinking := bedrockThinkingFields(t, reportedModel)

	assert.Equal(t, "adaptive", thinking["type"],
		"Bedrock Claude 5-series must request adaptive thinking; 'enabled' carries budget_tokens and is rejected with a 400")
	assert.NotEqual(t, "enabled", thinking["type"],
		"thinking.type 'enabled' (budget_tokens form) is exactly what Issue #194 reported rejecting")
	assert.NotContains(t, thinking, "budget_tokens",
		"the Anthropic 5-series removed budget_tokens thinking; sending it is the bug")
}

// TestBedrockClaude5RequestCarriesEffort asserts the other half of the fix: the
// effort asimi supplies survives as the provider-native knob, so adaptive
// thinking is not silently depth-less.
func TestBedrockClaude5RequestCarriesEffort(t *testing.T) {
	req := bedrockConvert(t, "anthropic.claude-sonnet-5-5-v1:0", "high")

	raw, ok := req.AdditionalModelRequestFields.Get("output_config")
	require.True(t, ok, "adaptive thinking must carry output_config")
	outCfg, ok := raw.(*schemas.OrderedMap)
	require.True(t, ok, "output_config must be an object")
	effort, ok := outCfg.Get("effort")
	require.True(t, ok, "output_config must carry effort")
	assert.Equal(t, "high", effort,
		"the effort asimi sends must reach the provider as output_config.effort")
}

// TestBedrockOpus45StillUsesBudgetTokens is the negative control: it blocks a
// later "always adaptive" over-correction that would break the models which
// still take the budget_tokens form. Re-confirmed against v1.20.0 after the
// bump — if a future bump moves this arm, pick another old model rather than
// deleting the assertion.
func TestBedrockOpus45StillUsesBudgetTokens(t *testing.T) {
	thinking := bedrockThinkingFields(t, "anthropic.claude-opus-4-5-20251101-v1:0")

	assert.Equal(t, "enabled", thinking["type"],
		"Claude Opus 4.5 still takes budget_tokens thinking; it must not be forced onto the adaptive path")
	assert.Contains(t, thinking, "budget_tokens",
		"Opus 4.5's thinking must still carry budget_tokens")
}

// bedrockThinkingFields converts a Bedrock chat request for model and returns
// the thinking block bifrost placed on it.
func bedrockThinkingFields(t *testing.T, model string) map[string]any {
	t.Helper()
	req := bedrockConvert(t, model, "high")

	raw, ok := req.AdditionalModelRequestFields.Get("thinking")
	require.True(t, ok, "%s: request carried no thinking block", model)
	thinking, ok := raw.(map[string]any)
	require.True(t, ok, "%s: thinking block is not an object", model)
	return thinking
}

// bedrockConvert builds the request asimi's session builds — effort only, no
// thinking type — and converts it the way Bedrock's provider does.
func bedrockConvert(t *testing.T, model, effort string) *bedrock.BedrockConverseRequest {
	t.Helper()

	req := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    model,
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("ping")},
		}},
		Params: &schemas.ChatParameters{
			Reasoning: &schemas.ChatReasoning{Effort: &effort},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	converted, err := bedrock.ToBedrockChatCompletionRequest(ctx, req)
	require.NoError(t, err, "%s: converting the chat request", model)

	// The converter must have produced a real body, not a silent empty one.
	require.NotNil(t, converted.AdditionalModelRequestFields, "%s: no additionalModelRequestFields", model)

	if testing.Verbose() {
		out, _ := json.Marshal(converted.AdditionalModelRequestFields)
		t.Logf("%s → %s", model, out)
	}
	return converted
}
