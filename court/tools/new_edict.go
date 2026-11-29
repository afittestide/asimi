package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/afittestide/asimi/internal/utils"
	"github.com/afittestide/asimi/storage"
)

// NewEdictTool creates a new draft edict and routes it through the Drafting
// ritual (Chancellor intent review) before presenting it to the Ruler.
// It does not open $EDITOR or raise a Ruler Zhengming directly — the TUI
// prompts the Ruler once the Chancellor grants the (chancellor, intent) seal.
type NewEdictTool struct {
	Ctx    ToolContext
	Drafts DraftCreator
}

func (t NewEdictTool) Name() string { return "new_edict" }

func (t NewEdictTool) Description() string {
	return `Create a NEW draft edict and route it through the Chancellor (drafting ritual) ` +
		`before presenting it to the Ruler for intent approval. ` +
		`Returns {"status":"drafted","edict_id":N} immediately.`
}

func (t NewEdictTool) Call(ctx context.Context, input string) (string, error) {
	var params struct {
		Suggestion string `json:"suggestion"`
		Summary    string `json:"summary"`
		Priority   string `json:"priority"`
		Evidence   string `json:"evidence"`
		IssueRef   string `json:"issue_ref"`
	}
	if err := json.Unmarshal([]byte(input), &params); err != nil {
		return "", fmt.Errorf("invalid input: %w", err)
	}
	if params.Suggestion == "" {
		return "", fmt.Errorf("suggestion is required")
	}
	if params.Summary == "" {
		return "", fmt.Errorf("summary is required")
	}
	if t.Drafts == nil {
		return "", fmt.Errorf("draft creator not configured")
	}

	intent, err := suggestionWithMetadata(params.Suggestion, params.Evidence, params.IssueRef)
	if err != nil {
		return "", err
	}

	edict, err := t.Drafts.CreateDraftEdict(params.Summary, params.IssueRef, intent, SessionIDFromContext(ctx))
	if err != nil {
		return "", fmt.Errorf("failed to create draft edict: %w", err)
	}

	return fmt.Sprintf(`{"status":"drafted","edict_id":%d}`, edict.ID), nil
}

func (t NewEdictTool) Format(input, result string, err error) string {
	return formatSuggestion("NewEdict", input, result, err)
}

func (t NewEdictTool) ParameterSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"suggestion": map[string]any{
				"type":        "string",
				"description": "A session-independent, complete change suggestion",
			},
			"summary": map[string]any{
				"type":        "string",
				"description": "A short one-line summary",
			},
			"priority": map[string]any{
				"type":        "string",
				"enum":        []string{"normal", "urgent"},
				"description": "Priority level (default: normal)",
			},
			"evidence": map[string]any{
				"type":        "string",
				"description": "Supporting evidence: file:line references, patterns found, etc.",
			},
			"issue_ref": map[string]any{
				"type":        "string",
				"description": "Optional. Canonical reference of the issue motivating this edict, e.g. 'afittestide/asimi-cli#168' or its GitHub URL. Stored verbatim on the created edict.",
			},
		},
		"required": []string{"suggestion", "summary"},
	}
}

// parsePriority maps the tool's priority string to the storage value,
// defaulting to normal.
func parsePriority(priority string) storage.ZhengmingPriority {
	if priority == "urgent" {
		return storage.PriorityUrgent
	}
	return storage.PriorityNormal
}

// suggestionWithMetadata renders the suggestion text with evidence and issue_ref
// annotations, if any. The annotations are plain-text markers the approval
// handler knows how to strip back off.
func suggestionWithMetadata(suggestion, evidence, issueRef string) (string, error) {
	if issueRef != "" {
		suggestion = fmt.Sprintf("%s\n\nIssue-Ref: %s", suggestion, issueRef)
	}
	if evidence != "" {
		suggestion = fmt.Sprintf("%s\n\nEvidence: %s", suggestion, evidence)
	}
	return suggestion, nil
}

// reviewSuggestionInEditor runs the >500-char $EDITOR review pass shared by
// new_edict and replace_edict. It returns (result, done, err): when done is
// true the caller returns result unchanged (ruler_modified or a deliberate
// rejection); when done is false the request continues to Zhengming with the
// original text.
func reviewSuggestionInEditor(ctx context.Context, notifyFn func() func(any), questionText, filename string) (string, bool, error) {
	if len(questionText) <= 500 {
		return "", false, nil
	}
	var notify func(any)
	if notifyFn != nil {
		notify = notifyFn()
	}
	if notify == nil {
		return "", false, nil
	}
	review, err := reviewInEditor(ctx, notify, questionText, filename)
	if err != nil {
		return "", false, fmt.Errorf("editor review failed: %w", err)
	}

	if review.Status == reviewModified {
		originalJSON, _ := json.Marshal(questionText)
		modifiedJSON, _ := json.Marshal(review.Content)
		diffJSON, _ := json.Marshal(review.Diff)
		return fmt.Sprintf(`{"status":"ruler_modified","original":%s,"modified":%s,"diff":%s}`,
			originalJSON, modifiedJSON, diffJSON), true, nil
	}
	// approved, or a deliberate rejection → fall through to zhengming with
	// the original text. The Court records the Ruler's answer.
	return "", false, nil
}

// formatSuggestion renders the Format block shared by NewEdictTool and
// ReplaceEdictTool.
func formatSuggestion(title, input, result string, err error) string {
	msg := utils.NewMsgBlockBuilder(title)
	msg.WriteLn()
	if err != nil {
		msg.Writef("Error: %v", err)
	} else {
		var params struct {
			Suggestion string `json:"suggestion"`
		}
		json.Unmarshal([]byte(input), &params)
		preview := params.Suggestion
		if len(preview) > 60 {
			preview = preview[:57] + "..."
		}
		msg.Writef("Suggested: %s", preview)
	}
	return msg.String() + "\n"
}
