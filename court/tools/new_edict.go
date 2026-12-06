package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/afittestide/asimi/internal/utils"
	"github.com/afittestide/asimi/storage"
)

// NewEdictTool creates a new draft edict and routes it through the Drafting
// ritual (Chancellor intent review) before presenting it to the Ruler.
//
// It can open $EDITOR for a Ruler review pass before creating the draft: the
// caller sets review_in_editor, or the suggestion exceeds 500 characters. On a
// Ruler modification the tool creates NOTHING and returns the modified text
// with the diff — the tree's "review applies nothing" convention (R7, e1138).
// The TUI still prompts the Ruler once the Chancellor grants the
// (chancellor, intent) seal.
type NewEdictTool struct {
	Ctx    ToolContext
	Drafts DraftCreator
	// NotifyFn is the host seam used to reach the Ruler's $EDITOR. Wiring it is
	// part of the fix: an unwired seam relocates the silence, it does not end it
	// (R7, e1138).
	NotifyFn func() func(any)
	// ReviewOut receives the document when no editor seam is available, so a
	// review that could not open is still shown instead of silently skipped.
	// Defaults to os.Stderr.
	ReviewOut io.Writer
}

// reviewOut returns the writer used to show a document that could not be
// opened in an editor.
func (t NewEdictTool) reviewOut() io.Writer {
	if t.ReviewOut != nil {
		return t.ReviewOut
	}
	return os.Stderr
}

func (t NewEdictTool) Name() string { return "new_edict" }

func (t NewEdictTool) Description() string {
	return `Create a NEW draft edict and route it through the Chancellor (drafting ritual) ` +
		`before presenting it to the Ruler for intent approval. ` +
		`Set review_in_editor to have the Ruler review the suggestion in $EDITOR first. ` +
		`Returns {"status":"drafted","edict_id":N} on creation, or {"status":"ruler_modified",...} ` +
		`when the Ruler edited the text — in that case NOTHING was created: re-call with the ` +
		`modified text and without review_in_editor, and do not create a second edict for the same intent.`
}

func (t NewEdictTool) Call(ctx context.Context, input string) (string, error) {
	var params struct {
		Suggestion     string `json:"suggestion"`
		Summary        string `json:"summary"`
		Priority       string `json:"priority"`
		Evidence       string `json:"evidence"`
		IssueRef       string `json:"issue_ref"`
		ReviewInEditor bool   `json:"review_in_editor"`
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

	// $EDITOR review before anything is created. On modification the tool
	// returns ruler_modified and applies nothing (R7, e1138).
	if reviewed, done, err := reviewSuggestionInEditor(ctx, t.NotifyFn, intent, "new_edict_suggestion.md", params.ReviewInEditor, t.reviewOut(), t.Name()); err != nil {
		return "", err
	} else if done {
		return reviewed, nil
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
			"review_in_editor": map[string]any{
				"type":        "boolean",
				"description": "Optional. Open the suggestion in $EDITOR for Ruler review before creating the draft. On modification nothing is created (status ruler_modified) — re-call with the modified text and without review_in_editor.",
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

// reviewSuggestionInEditor runs the $EDITOR review pass shared by new_edict
// and replace_edict. It returns (result, done, err): when done is true the
// caller returns result unchanged (ruler_modified); when done is false the
// request continues with the original text. toolName names the tool in the
// re-call contract carried back on a modification.
//
// forceEditor bypasses the 500-character threshold, so a short document that
// was explicitly sent for review is still reviewed (R7, e1138). When no notify
// seam is available the document is NOT silently skipped: it is printed in full
// on stderr so the Ruler can see what is about to be created — a nil notify is
// not consent and not a review.
func reviewSuggestionInEditor(ctx context.Context, notifyFn func() func(any), questionText, filename string, forceEditor bool, out io.Writer, toolName string) (string, bool, error) {
	if !forceEditor && len(questionText) <= 500 {
		return "", false, nil
	}
	var notify func(any)
	if notifyFn != nil {
		notify = notifyFn()
	}
	if notify == nil {
		// No host seam: there is no editor to open. Print the document rather
		// than pretend a review happened.
		if out == nil {
			out = os.Stderr
		}
		fmt.Fprintf(out, "\n--- Suggestion for review (no editor available; shown in full) ---\n%s\n--- End ---\n", questionText)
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
		// Nothing was applied. State the re-call contract explicitly so a caller
		// cannot mistake this for an applied change (R7, e1138).
		recall := fmt.Sprintf("Nothing was applied. Re-call %s with the modified text and without review_in_editor.", toolName)
		if toolName == "new_edict" {
			recall += " Do not create a second edict for the same intent."
		}
		recallJSON, _ := json.Marshal(recall)
		return fmt.Sprintf(`{"status":"ruler_modified","original":%s,"modified":%s,"diff":%s,"next":%s}`,
			originalJSON, modifiedJSON, diffJSON, recallJSON), true, nil
	}
	if review.Status == reviewRejected {
		// new_edict: a deliberate discard is not consent. The Ruler discarded
		// the document, so nothing is created — mirrors propose.go, where
		// reviewRejected returns {"status":"rejected"} and applies nothing (R7,
		// e1138). replace_edict keeps its own established contract (discard falls
		// through to zhengming, where the Court records the Ruler's answer); this
		// branch is new_edict-only.
		if toolName == "new_edict" {
			return `{"status":"rejected"}`, true, nil
		}
	}
	// approved, or replace_edict's discard → fall through with the original text.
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
