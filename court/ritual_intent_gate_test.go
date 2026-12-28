package court

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// intentGateFixture builds a runner whose intent gate can be driven end to end:
// a real edict row, a recorder for zhengming, and the real tools.ReviewInEditor
// (no test seam for the review — the fake notify answers the EditorRequest the
// production path also sends).
type intentGateFixture struct {
	runner      *RitualRunner
	exec        *RitualExecution
	entry       StepDefEntry
	key         storage.EdictKey
	gateOrder   *[]string
	reviewed    []tools.EditorRequest
	persisted   []string
	requestSeen bool
}

func newIntentGateFixture(t *testing.T, intent string) *intentGateFixture {
	t.Helper()
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Edict{}, &storage.Seal{},
		&storage.Zhengming{}, &storage.TianEvent{}))

	f := &intentGateFixture{gateOrder: &[]string{}}
	f.key = storage.EdictKey{ID: 510, Username: "testuser", Project: "testproject"}
	require.NoError(t, db.Create(&storage.Edict{
		ID: f.key.ID, Username: f.key.Username, Project: f.key.Project,
		Summary: "Gate summary", Intent: intent,
	}).Error)

	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, db, nil, slog.Default(), repo.RepoInfo{})
	runner.updateDraftIntent = func(key storage.EdictKey, edited string) error {
		f.persisted = append(f.persisted, edited)
		// Mirror Court.UpdateDraftEdict's contract: refuse a non-draft target.
		status, err := storage.NewSealService(db).GetEdictStatus(key)
		if err != nil {
			return err
		}
		if status != storage.EdictDraft {
			return errors.New("cannot update edict as draft: status is " + string(status))
		}
		if err := db.Model(&storage.Edict{}).
			Where("id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project).
			Update("intent", edited).Error; err != nil {
			return err
		}
		return storage.NewSealService(db).InvalidateSeals(key)
	}
	runner.requestZhengming = func(ctx context.Context, key storage.EdictKey, questions storage.ZhengmingQuestions, kind storage.ZhengmingKind, priority storage.ZhengmingPriority, caller string) (string, error) {
		f.requestSeen = true
		return "zm-510", nil
	}
	runner.waitZhengming = func(ctx context.Context, requestID string) (string, error) {
		return tools.AnswerChat, nil
	}
	f.runner = runner

	exec := &RitualExecution{
		ID: "exec-510", RitualName: "drafting",
		EdictID: f.key.ID, Username: f.key.Username, Project: f.key.Project,
		Data: storage.JSON{},
	}
	// The ritual's real notify seam. The gate forwards EditorRequest through
	// it, and the fake host answers — the same round-trip production uses.
	exec.notify = func(msg any) {
		req, ok := msg.(tools.EditorRequest)
		if !ok {
			return
		}
		f.reviewed = append(f.reviewed, req)
		*f.gateOrder = append(*f.gateOrder, "editor")
		req.ResultChan <- tools.EditorResult{Outcome: tools.EditorUnchanged}
	}
	f.exec = exec
	entry, err := runner.resolveStepDef("request ruler intent approval")
	require.NoError(t, err)
	f.entry = entry
	return f
}

// TestIntentGate_ReviewPrecedesZhengming asserts the editor is offered the FULL
// intent before the gate is raised, and that the gate is reached only after the
// editor returned. Order is asserted, not mere presence.
func TestIntentGate_ReviewPrecedesZhengming(t *testing.T) {
	// Well over 500 characters, so a size threshold cannot satisfy this test by
	// accident.
	intent := strings.Repeat("A requirement line that must be reviewed.\n", 60)
	require.Greater(t, len(intent), 500)

	f := newIntentGateFixture(t, intent)
	require.NoError(t, f.runner.runThenStep(context.Background(), f.exec, f.entry))

	require.Len(t, f.reviewed, 1, "the gate must open exactly one editor review")
	assert.Equal(t, intent, f.reviewed[0].Content,
		"the editor must receive the full stored intent, not a summary or a prefix")
	assert.True(t, f.requestSeen, "the gate must still be raised after an unchanged review")
}

// TestIntentGate_ReviewOrderIsEditorThenGate makes the ordering explicit: the
// editor is entered before requestZhengming is called.
func TestIntentGate_ReviewOrderIsEditorThenGate(t *testing.T) {
	f := newIntentGateFixture(t, "Some intent")
	f.runner.requestZhengming = func(ctx context.Context, key storage.EdictKey, questions storage.ZhengmingQuestions, kind storage.ZhengmingKind, priority storage.ZhengmingPriority, caller string) (string, error) {
		*f.gateOrder = append(*f.gateOrder, "gate")
		f.requestSeen = true
		return "zm-510", nil
	}
	require.NoError(t, f.runner.runThenStep(context.Background(), f.exec, f.entry))
	require.Equal(t, []string{"editor", "gate"}, *f.gateOrder,
		"the editor must be opened before the gate is raised, never after")
}

// TestIntentGate_ModifiedPersistsAndReturnsToReview asserts the Ruler's saved
// bytes become the intent, the seal earned against the old text goes stale, and
// the carrier back to Chancellor review is ErrRulerRevisionRequested.
func TestIntentGate_ModifiedPersistsAndReturnsToReview(t *testing.T) {
	edited := "The Ruler's own words, verbatim.\n"
	f := newIntentGateFixture(t, "The Chancellor's draft.")
	exec := f.exec
	exec.notify = func(msg any) {
		req, ok := msg.(tools.EditorRequest)
		if !ok {
			return
		}
		req.ResultChan <- tools.EditorResult{Outcome: tools.EditorModified, Content: edited}
	}

	// A stale (chancellor, intent) seal earned against the old text.
	require.NoError(t, storage.NewSealService(f.runner.db).GrantSeal(f.key, "chancellor", "intent", nil))

	err := f.runner.runThenStep(context.Background(), exec, f.entry)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRulerRevisionRequested,
		"a Ruler edit must return to Chancellor review through the loop's carrier")
	assert.Contains(t, err.Error(), "saved",
		"the carrier must say the edit was saved")
	assert.False(t, f.requestSeen, "no gate may be raised on the stale seal")

	require.Equal(t, []string{edited}, f.persisted, "the Ruler's bytes are the intent")

	stale, err := storage.NewSealService(f.runner.db).HasSeal(f.key, "chancellor", "intent")
	require.NoError(t, err)
	assert.False(t, stale, "the (chancellor, intent) seal earned against the old text must be invalidated")

	// The one-shot flag that selects the drafting act's preserve branch.
	assert.Equal(t, true, exec.Data["ruler_edited"])
	// This path raises no Zhengming, so no request ID may be left behind for
	// the then loop to wait on.
	assert.NotContains(t, exec.Data, "pending_zhengming",
		"the edit path raises no gate, so it must leave no pending request behind")
}

// TestIntentGate_NextGateShowsTheRulersOwnWords asserts R2's invariant end to
// end: once a Ruler edit is saved, the gate that is raised next (after the
// Chancellor has read the new text) offers the Ruler's own words to the editor
// and to the question — never a revision pass's paraphrase of them.
func TestIntentGate_NextGateShowsTheRulersOwnWords(t *testing.T) {
	edited := "The Ruler's own words, verbatim.\nSecond line.\n"
	f := newIntentGateFixture(t, "The Chancellor's draft.")

	// Round 1: the Ruler edits and saves; the gate returns to review.
	var reviewed []string
	f.exec.notify = func(msg any) {
		req, ok := msg.(tools.EditorRequest)
		if !ok {
			return
		}
		reviewed = append(reviewed, req.Content)
		req.ResultChan <- tools.EditorResult{Outcome: tools.EditorModified, Content: edited}
	}
	require.ErrorIs(t, f.runner.runThenStep(context.Background(), f.exec, f.entry), ErrRulerRevisionRequested)

	// Round 2: the Secretary's next drafting step runs against the stored text,
	// and the Chancellor re-approves. Nothing in the loop may rewrite it.
	var stored storage.Edict
	require.NoError(t, f.runner.db.Where("id = ? AND username = ? AND project = ?",
		f.key.ID, f.key.Username, f.key.Project).First(&stored).Error)
	require.Equal(t, edited, stored.Intent, "the Ruler's text is the intent the next round sees")

	require.NoError(t, storage.NewSealService(f.runner.db).GrantSeal(f.key, "chancellor", "intent", nil))
	var gated storage.ZhengmingQuestions
	f.exec.notify = func(msg any) {
		req, ok := msg.(tools.EditorRequest)
		if !ok {
			return
		}
		reviewed = append(reviewed, req.Content)
		req.ResultChan <- tools.EditorResult{Outcome: tools.EditorUnchanged}
	}
	f.runner.requestZhengming = func(ctx context.Context, key storage.EdictKey, questions storage.ZhengmingQuestions, kind storage.ZhengmingKind, priority storage.ZhengmingPriority, caller string) (string, error) {
		f.requestSeen = true
		gated = questions
		return "zm-510", nil
	}
	require.NoError(t, f.runner.runThenStep(context.Background(), f.exec, f.entry))

	require.True(t, f.requestSeen, "the gate is raised once the Chancellor has re-approved")
	require.Len(t, reviewed, 2)
	assert.Equal(t, edited, reviewed[1], "the second review must show the Ruler's own words")
	require.Len(t, gated, 1)
	assert.Contains(t, gated[0].Text, edited,
		"the gate the Ruler answers must carry the Ruler's own words")
}

// TestIntentGate_DiscardedAndUnchangedRaiseGateWithoutSealing asserts both
// honest non-decisions reach the gate and neither grants the ruler's seal.
func TestIntentGate_DiscardedAndUnchangedRaiseGateWithoutSealing(t *testing.T) {
	for _, outcome := range []tools.EditorOutcome{tools.EditorDiscarded, tools.EditorUnchanged} {
		t.Run(string(outcome), func(t *testing.T) {
			f := newIntentGateFixture(t, "Some intent")
			exec := f.exec
			exec.notify = func(msg any) {
				req, ok := msg.(tools.EditorRequest)
				if !ok {
					return
				}
				req.ResultChan <- tools.EditorResult{Outcome: outcome}
			}
			require.NoError(t, f.runner.runThenStep(context.Background(), exec, f.entry))
			assert.True(t, f.requestSeen, "%s must reach the gate", outcome)

			hasSeal, err := storage.NewSealService(f.runner.db).HasSeal(f.key, "ruler", "intent")
			require.NoError(t, err)
			assert.False(t, hasSeal, "%s must not grant the ruler's intent seal", outcome)
		})
	}
}

// TestIntentGate_EditorFailureSurfacesAndRaisesNoGate asserts a failed review is
// an error, not a silent pass.
func TestIntentGate_EditorFailureSurfacesAndRaisesNoGate(t *testing.T) {
	f := newIntentGateFixture(t, "Some intent")
	exec := f.exec
	exec.notify = func(msg any) {
		req, ok := msg.(tools.EditorRequest)
		if !ok {
			return
		}
		req.ResultChan <- tools.EditorResult{Outcome: tools.EditorFailed, Err: errors.New("vi: not found")}
	}
	err := f.runner.runThenStep(context.Background(), exec, f.entry)
	require.Error(t, err, "an editor failure must surface as an error")
	assert.Contains(t, err.Error(), "not found")
	assert.False(t, f.requestSeen, "an editor failure must not raise the gate as though reviewed")

	// A failed review is a failed step: the ritual's own retry machinery owns
	// it, so the step's counter moves exactly as it would for any failure.
	def := &RitualDef{
		Name: "drafting", MaxRetries: 3,
		Steps: []RitualStep{
			{Name: "drafting", Minister: "secretary"},
			{Name: "reviewing", Minister: "chancellor", OnFailure: "goto", OnFailureTarget: "drafting"},
		},
	}
	exec.def = def
	exec.stepStates = []RitualStepState{{Name: "drafting"}, {Name: "reviewing"}}
	exec.CurrentStep = 1
	require.True(t, f.runner.handleFailure(context.Background(), exec, def.Steps[1], err),
		"a review failure spends a retry and returns to drafting")
	assert.Equal(t, 1, exec.stepStates[1].RetryCount)
	assert.Equal(t, 0, exec.CurrentStep, "the loop is back at drafting")
}

// TestIntentGate_NoOutcomeSurfacesAndRaisesNoGate asserts an unestablishable
// outcome is an error, never an approval.
func TestIntentGate_NoOutcomeSurfacesAndRaisesNoGate(t *testing.T) {
	f := newIntentGateFixture(t, "Some intent")
	exec := f.exec
	exec.notify = func(msg any) {
		req, ok := msg.(tools.EditorRequest)
		if !ok {
			return
		}
		req.ResultChan <- tools.EditorResult{} // no outcome at all
	}
	err := f.runner.runThenStep(context.Background(), exec, f.entry)
	require.Error(t, err)
	assert.False(t, f.requestSeen, "an unestablishable review must not raise the gate")
}

// TestIntentGate_NoNotifyWritesDocumentToReviewOut asserts a nil seam is not a
// review: the full intent is written to the named carrier and the gate is then
// raised.
func TestIntentGate_NoNotifyWritesDocumentToReviewOut(t *testing.T) {
	f := newIntentGateFixture(t, "Intent body for the carrier")
	var out bytes.Buffer
	f.runner.reviewOut = &out
	f.exec.notify = nil

	require.NoError(t, f.runner.runThenStep(context.Background(), f.exec, f.entry))
	assert.Contains(t, out.String(), "Intent body for the carrier",
		"the full intent must be written to reviewOut")
	assert.True(t, f.requestSeen, "the gate is still raised after showing the document")
}

// TestIntentGate_ReviewedTextReachesTheGate asserts the gate's review is given
// the stored intent verbatim and still raises the gate afterwards. It is the
// behavioural half; the static claim (one call site, no outcome vocabulary of
// the gate's own) belongs to TestIntentGate_ReviewIsTheOnlyEditorCallSite and
// TestIntentGate_NoOutcomeTranslation, and this name no longer claims it.
func TestIntentGate_ReviewedTextReachesTheGate(t *testing.T) {
	// An unchanged review raises the gate with the full text and no translated
	// status appears anywhere in the result.
	f := newIntentGateFixture(t, "Full intent")
	require.NoError(t, f.runner.runThenStep(context.Background(), f.exec, f.entry))
	require.Len(t, f.reviewed, 1)
	assert.Equal(t, "Full intent", f.reviewed[0].Content)
}

// TestIntentGate_ReviewIsTheOnlyEditorCallSite asserts, statically, that
// package court contains exactly one editor path: tools.ReviewInEditor is called
// in one non-test file (the gate in ritual_expressions.go), and no file
// constructs an EditorRequest of its own. A second interpreter or a hand-rolled
// round trip would be a second review behaviour.
func TestIntentGate_ReviewIsTheOnlyEditorCallSite(t *testing.T) {
	entries, err := os.ReadDir(".")
	require.NoError(t, err)

	references := map[string]int{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		require.NoError(t, err)
		assert.NotContains(t, string(src), "EditorRequest{",
			"%s must not build an EditorRequest: the request belongs to tools.ReviewInEditor alone", name)
		// Count calls, not prose: comments may name the interpreter freely.
		for _, line := range strings.Split(string(src), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") {
				continue
			}
			references[name] += strings.Count(line, "tools.ReviewInEditor(")
		}
	}

	total := 0
	for _, n := range references {
		total += n
	}
	assert.Equal(t, 1, total, "tools.ReviewInEditor must be called from exactly one place in package court")
	assert.Equal(t, 1, references["ritual_expressions.go"],
		"the gate is the one place package court opens an editor")
}

// TestIntentGate_NoOutcomeTranslation asserts the gate branches directly on
// tools' exported EditorOutcome values: it names no status of its own, and
// tools.ReviewInEditor (through the one injected seam) is the only editor entry.
func TestIntentGate_NoOutcomeTranslation(t *testing.T) {
	src, err := os.ReadFile("ritual_expressions.go")
	require.NoError(t, err)
	text := string(src)

	// tools' exported outcome vocabulary is what the gate switches on.
	assert.Contains(t, text, "tools.EditorModified")
	assert.Contains(t, text, "tools.EditorUnchanged")
	assert.Contains(t, text, "tools.EditorDiscarded")

	// tools' internal review statuses are package-private; the gate must never
	// name them, and must not invent a status of its own.
	for _, forbidden := range []string{"reviewApproved", "reviewModified", "reviewRejected",
		"editorReview{"} {
		assert.NotContains(t, text, forbidden,
			"the gate must not translate outcomes into tools' internal statuses: %s", forbidden)
	}
}

// TestIntentGate_EditSpendsOneRetryAndExhaustionKeepsTheEdit asserts a Ruler
// edit spends a retry, that exhaustion past max_retries invokes report_failure,
// and that the persisted intent still holds the Ruler's text.
func TestIntentGate_EditSpendsOneRetryAndExhaustionKeepsTheEdit(t *testing.T) {
	edited := "The Ruler's saved words.\n"
	f := newIntentGateFixture(t, "Chancellor draft.")
	f.exec.notify = func(msg any) {
		req, ok := msg.(tools.EditorRequest)
		if !ok {
			return
		}
		req.ResultChan <- tools.EditorResult{Outcome: tools.EditorModified, Content: edited}
	}

	// Drive handleFailure's goto branch past max_retries: the reviewing step's
	// on_failure target is drafting, and a Ruler edit is a decision that spends
	// one of the three.
	def := &RitualDef{
		Name: "drafting", MaxRetries: 3,
		Steps: []RitualStep{
			{Name: "drafting", Minister: "secretary"},
			{Name: "reviewing", Minister: "chancellor", OnFailure: "goto", OnFailureTarget: "drafting"},
		},
	}
	f.runner.registry = NewRitualRegistry()
	require.NoError(t, f.runner.registry.Register(def))
	f.exec.def = def
	f.exec.stepStates = []RitualStepState{{Name: "drafting"}, {Name: "reviewing"}}
	f.exec.CurrentStep = 1

	// Three edits spend the budget; a fourth exhausts it. Each round is
	// drafting (step 0) then reviewing (step 1), so the reviewing counter is
	// what accumulates across the goto.
	reportFailureRitual := &RitualDef{
		Name: "report_failure", MaxRetries: 1,
		Steps: []RitualStep{{Name: "reporting", Minister: "secretary"}},
	}
	require.NoError(t, f.runner.registry.Register(reportFailureRitual))
	for i := 0; i < 3; i++ {
		f.exec.CurrentStep = 1
		require.True(t, f.runner.handleFailure(context.Background(), f.exec, def.Steps[1], ErrRulerRevisionRequested),
			"a decision inside the budget returns to drafting")
		assert.Equal(t, i+1, f.exec.stepStates[1].RetryCount, "each decision spends one retry")
	}
	// Ensure the edited text is persisted before exhaustion, as the gate does.
	require.NoError(t, f.runner.updateDraftIntent(f.key, edited))

	// The goto moved CurrentStep to drafting; reviewing owns the counter.
	f.exec.CurrentStep = 1
	assert.False(t, f.runner.handleFailure(context.Background(), f.exec, def.Steps[1], ErrRulerRevisionRequested),
		"an exhausted budget ends the loop")

	// Exhaustion invokes report_failure.
	require.Eventually(t, func() bool {
		var n int64
		f.runner.db.Model(&RitualExecution{}).Where("ritual_name = ?", "report_failure").Count(&n)
		return n > 0
	}, 2*time.Second, 10*time.Millisecond, "an exhausted budget must invoke report_failure")

	// The failure line must say the edit was saved, because it was: the edit is
	// persisted before the error is returned.
	assert.Contains(t, ErrRulerRevisionRequested.Error(), "ruler requested revisions")
	errLine := fmt.Errorf("%w: the Ruler's edited intent was saved (%d bytes) and the edict is back with the Chancellor",
		ErrRulerRevisionRequested, len(edited))
	assert.Contains(t, describeFailure(errLine, context.Background()), "saved",
		"the failure line must tell the Ruler their edit was saved")

	// The Ruler's bytes survive the exhausted budget.
	var stored storage.Edict
	require.NoError(t, f.runner.db.Where("id = ? AND username = ? AND project = ?",
		f.key.ID, f.key.Username, f.key.Project).First(&stored).Error)
	assert.Equal(t, edited, stored.Intent, "exhaustion must never discard the Ruler's edit")
}

// TestDraftingActPreservesRulerText asserts the drafting act, with the Ruler-edit
// flag set, renders the Ruler's text as the draft to preserve and not as a
// finding to address — and that the flag is one-shot.
func TestDraftingActPreservesRulerText(t *testing.T) {
	builtins, err := LoadEmbeddedRituals()
	require.NoError(t, err)
	var drafting *RitualDef
	for _, r := range builtins {
		if r.Name == "drafting" {
			drafting = r
		}
	}
	require.NotNil(t, drafting, "the drafting ritual must exist")

	db := setupRitualTestDB(t)
	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, db, nil, slog.Default(), repo.RepoInfo{})
	exec := &RitualExecution{
		ID: "exec-flag", RitualName: "drafting", EdictID: 42,
		Data: storage.JSON{
			"edict":        map[string]interface{}{"intent": "The Ruler's own words."},
			"ruler_edited": true,
			// A stale error from a previous attempt must not win the branch.
			"error":        "a chancellor finding",
			"step_results": map[string]interface{}{"reviewing": "found something"},
		},
	}
	act := runner.expandTemplate(drafting.Steps[0].Act, exec)
	assert.Contains(t, act, "The Ruler's own words.",
		"the act must show the Ruler's text as the draft to preserve")
	assert.Contains(t, act, "VERBATIM")
	assert.NotContains(t, act, "Revisions were requested",
		"the Ruler-edit branch must be evaluated before the findings branch")
	assert.NotContains(t, act, "a chancellor finding",
		"the Ruler's text is not a finding to address")

	// --- kind: the edict's altitude; anything but castle renders strike -----
	strikeInstruction := "Write the complete draft intent for edict"
	castleWording := "Describe the castle"
	draftsAt := func(kind string, includeKind bool, data storage.JSON, stepStates []RitualStepState) string {
		d := storage.JSON{
			"edict": map[string]interface{}{"intent": ""},
		}
		for k, v := range data {
			d[k] = v
		}
		inputs := map[string]string{"edict_id": "42"}
		if includeKind {
			inputs["kind"] = kind
		}
		d["inputs"] = inputs
		e := &RitualExecution{ID: "exec-kind", RitualName: "drafting", EdictID: 42, Data: d, stepStates: stepStates}
		return runner.expandTemplate(drafting.Steps[0].Act, e)
	}
	// expandTemplate rebuilds step_results from the execution's completed steps,
	// so a previous reviewing result is modelled as a step state, not as Data.
	reviewed := []RitualStepState{
		{Name: "drafting", Status: "completed"},
		{Name: "reviewing", Status: "completed", Message: "found something"},
	}

	// strike renders today's strike wording.
	rendered := draftsAt("strike", true, nil, nil)
	assert.Contains(t, rendered, strikeInstruction, "kind=strike must render the strike instruction")
	assert.Contains(t, rendered, "using replace_edict", "kind=strike must render the strike instruction")
	assert.NotContains(t, rendered, castleWording, "kind=strike must not render castle wording")
	assert.NotContains(t, rendered, "{{", "kind=strike render must not be a raw template on error")

	// An unknown kind (a typo or the old "siege") is rejected with a clear
	// message instead of drafting at strike level.
	for _, tc := range []struct {
		name        string
		kind        string
		includeKind bool
	}{
		{"absent kind", "", false},
		{"kind=bogus", "bogus", true},
		{"kind=siege", "siege", true},
	} {
		rendered := draftsAt(tc.kind, tc.includeKind, nil, nil)
		assert.Contains(t, rendered, "not strike or castle", tc.name+" must be rejected with a clear message")
		assert.NotContains(t, rendered, strikeInstruction, tc.name+" must not draft at strike level")
		assert.NotContains(t, rendered, castleWording, tc.name+" must not render castle wording")
		assert.NotContains(t, rendered, "{{", tc.name+" render must not be a raw template on error")
	}

	// kind=castle renders the high-level wording only.
	castle := draftsAt("castle", true, nil, nil)
	assert.Contains(t, castle, castleWording, "kind=castle must render the high-level wording")
	assert.NotContains(t, castle, strikeInstruction, "kind=castle must not render the strike instruction")
	assert.NotContains(t, castle, "{{", "kind=castle render must not be a raw template on error")

	// Revision pass: both kinds replace the revision instruction text, keep findings and draft.
	for _, kind := range []string{"strike", "castle"} {
		rendered := draftsAt(kind, true, storage.JSON{
			"edict": map[string]interface{}{"intent": "The current draft."},
			"error": "a chancellor finding",
		}, reviewed)
		assert.Contains(t, rendered, "Revisions were requested", "kind="+kind+" revision pass must render")
		assert.Contains(t, rendered, "a chancellor finding", "kind="+kind+" must hand over the findings")
		assert.Contains(t, rendered, "The current draft.", "kind="+kind+" must hand over the current draft")
		assert.NotContains(t, rendered, "{{", "kind="+kind+" render must not be a raw template on error")
	}

	// Populated, unrevised draft renders empty for both kinds.
	for _, kind := range []string{"strike", "castle"} {
		rendered := draftsAt(kind, true, storage.JSON{
			"edict": map[string]interface{}{"intent": "A populated, unrevised draft."},
		}, nil)
		assert.Empty(t, strings.TrimSpace(rendered), "kind="+kind+" populated draft must render empty")
	}

	// Ruler-edit branch renders the Ruler's text verbatim for both kinds.
	for _, kind := range []string{"strike", "castle"} {
		rendered := draftsAt(kind, true, storage.JSON{
			"edict":        map[string]interface{}{"intent": "The Ruler's own words."},
			"ruler_edited": true,
		}, nil)
		assert.Contains(t, rendered, "The Ruler's own words.", "kind="+kind+" must show the Ruler's text")
		assert.NotContains(t, rendered, "{{", "kind="+kind+" render must not be a raw template on error")
	}

	// One-shot: a successful drafting step clears the flag. This source check is
	// a SUPPLEMENT, not the proof — the behaviour is asserted by
	// TestRulerEditedFlagIsClearedBySuccessfulStep below, which runs a real step
	// and reads the data back. Keeping both would be redundant; the source
	// reading is retained only to pin the clear to the SAME site as the stale
	// error, which the behavioural test cannot distinguish.
	src, err := os.ReadFile("ritual.go")
	require.NoError(t, err)
	text := string(src)
	require.Contains(t, text, `delete(exec.Data, "ruler_edited")`,
		"the Ruler-edit flag must be cleared exactly where a stale .error is cleared (supplement to the behavioural test)")
	assert.Contains(t, text, `delete(exec.Data, "error")`)
}

// TestReviewingActCastleCompletenessBar asserts the one-line review bar added
// for a castle draft — completeness means the castle is stated, not the plan —
// and that the rest of the reviewing act (bar, seals, loop back to drafting)
// is untouched for strike, absent, and unknown kinds.
func TestReviewingActCastleCompletenessBar(t *testing.T) {
	builtins, err := LoadEmbeddedRituals()
	require.NoError(t, err)
	var drafting *RitualDef
	var reviewing RitualStep
	var found bool
	for _, r := range builtins {
		if r.Name != "drafting" {
			continue
		}
		drafting = r
		for _, s := range r.Steps {
			if s.Name == "reviewing" {
				reviewing, found = s, true
			}
		}
	}
	require.NotNil(t, drafting, "the drafting ritual must exist")
	require.True(t, found, "the drafting ritual must have a reviewing step")

	db := setupRitualTestDB(t)
	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, db, nil, slog.Default(), repo.RepoInfo{})
	reviewAt := func(kind string, includeKind bool) string {
		inputs := map[string]string{"edict_id": "42"}
		if includeKind {
			inputs["kind"] = kind
		}
		e := &RitualExecution{ID: "exec-review-kind", RitualName: "drafting", EdictID: 42, Data: storage.JSON{
			"inputs": inputs,
			"edict":  map[string]interface{}{"intent": "The draft."},
		}}
		return runner.expandTemplate(reviewing.Act, e)
	}

	castleBar := "completeness means the castle is stated"
	rendered := reviewAt("strike", true)
	assert.Contains(t, rendered, "Check for clarity, completeness, scope and alignment",
		"kind=strike must keep the existing review bar")
	assert.Contains(t, rendered, "Call record_precedent ONCE",
		"kind=strike must keep the reviewing instructions")
	assert.NotContains(t, rendered, castleBar, "kind=strike must not render the castle review bar")
	assert.NotContains(t, rendered, "{{", "kind=strike render must not be a raw template on error")

	// An unknown kind is rejected before review.
	for _, tc := range []struct {
		name        string
		kind        string
		includeKind bool
	}{
		{"absent kind", "", false},
		{"kind=bogus", "bogus", true},
		{"kind=siege", "siege", true},
	} {
		rendered := reviewAt(tc.kind, tc.includeKind)
		assert.Contains(t, rendered, "not strike or castle", tc.name+" must be rejected with a clear message")
		assert.NotContains(t, rendered, castleBar, tc.name+" must not render the castle review bar")
		assert.NotContains(t, rendered, "{{", tc.name+" render must not be a raw template on error")
	}

	castle := reviewAt("castle", true)
	assert.Contains(t, castle, castleBar, "kind=castle must state that completeness means the castle, not the plan")
	assert.Contains(t, castle, "Check for clarity, completeness, scope and alignment",
		"kind=castle must keep the existing review bar alongside the castle line")
	assert.Contains(t, castle, "Do NOT call replace_edict or new_edict",
		"kind=castle must keep the rest of the reviewing instructions")
	assert.Contains(t, castle, "The draft.", "kind=castle must still hand over the draft")
	assert.NotContains(t, castle, "{{", "kind=castle render must not be a raw template on error")

	// The seals and the loop back to drafting are the same for both kinds.
	assert.Equal(t, "drafting", drafting.Steps[0].Name)
	assert.Equal(t, "goto", reviewing.OnFailure)
	assert.Equal(t, "drafting", reviewing.OnFailureTarget)
	assert.Contains(t, reviewing.Then, "the precedent is approved")
	assert.Contains(t, reviewing.Then, "record the chancellor's intent seal")
	assert.Contains(t, reviewing.Then, "request ruler intent approval")
}

// TestRulerEditedFlagIsClearedBySuccessfulStep asserts the one-shot nature of
// exec.Data["ruler_edited"] the way it is read: a drafting step that succeeds
// must clear it, so a later Chancellor-triggered revision cannot render the
// "preserve the Ruler's words" branch. The forge's own test asserted the delete
// exists in the source; this asserts the behaviour that depends on it.
func TestRulerEditedFlagIsClearedBySuccessfulStep(t *testing.T) {
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Edict{}, &storage.Seal{},
		&storage.Zhengming{}, &storage.TianEvent{}))

	// The drafting ritual is the one allowed to run while the edict is still a
	// draft, so this uses that name rather than an invented one.
	ritual := &RitualDef{
		Name: "drafting", MaxRetries: 3,
		Steps: []RitualStep{{Name: "drafting", Minister: "secretary", Task: "work"}},
	}
	registry := NewRitualRegistry()
	require.NoError(t, registry.Register(ritual))

	court := newRitualTestCourtWithDB(t, db, "done", nil)
	runner := NewRitualRunner(registry, court.GetMinister, nil, db, &mockCallCountRunner{}, slog.Default(), repo.RepoInfo{})

	key := testEK(700)
	require.NoError(t, db.Create(&storage.Edict{ID: key.ID, Username: key.Username, Project: key.Project, Intent: "x"}).Error)

	ctx := context.Background()
	exec, err := runner.Start(ctx, "drafting", key, map[string]string{"edict_id": fmt.Sprintf("%d", key.ID), "kind": "strike"}, func(any) {})
	require.NoError(t, err)
	exec.Data["ruler_edited"] = true
	exec.Data["error"] = "a stale failure"

	require.NoError(t, runner.Run(ctx, exec))

	assert.NotContains(t, exec.Data, "ruler_edited",
		"a successful drafting step must clear the one-shot Ruler-edit flag")
	assert.NotContains(t, exec.Data, "error",
		"a successful step must clear a stale error, as before")
}

// revisedDraftingRun drives a full `drafting -> reviewing` pass in which the
// Ruler edits and saves at the gate. It returns the execution and everything
// the frame and the ledger were told, so the revision's record can be asserted
// as a whole rather than one field at a time.
func revisedDraftingRun(t *testing.T, edited string) (*RitualExecution, []RitualStepMsg, []any, *gorm.DB) {
	t.Helper()
	exec, msgs, other, db, _ := revisedDraftingRunWithState(t, edited)
	return exec, msgs, other, db
}

// revisedDraftingRunWithState is revisedDraftingRun plus the reviewing step's
// recorded state captured at the instant the revision was announced — before
// the second pass's own success overwrites the message.
func revisedDraftingRunWithState(t *testing.T, edited string) (*RitualExecution, []RitualStepMsg, []any, *gorm.DB, RitualStepState) {
	t.Helper()
	return revisionRun(t, edited)
}

// revisionRun drives the whole loop for a revision, so the frame and the ledger
// asserted below are the real ones a Run produces. edited is the text the Ruler
// saves in $EDITOR on the first review; "" leaves the editor untouched, which is
// how the second carrier — a freeform answer at the gate — is reached.
// gateAnswers are consumed one per gate raised, falling back to a bare Chat
// dismissal (which answers nothing and ends the loop).
func revisionRun(t *testing.T, edited string, gateAnswers ...string) (*RitualExecution, []RitualStepMsg, []any, *gorm.DB, RitualStepState) {
	t.Helper()
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Edict{}))

	ritual := &RitualDef{
		Name: "drafting", MaxRetries: 3,
		Steps: []RitualStep{
			{Name: "drafting", Minister: "secretary"},
			{Name: "reviewing", Minister: "chancellor", OnFailure: "goto", OnFailureTarget: "drafting",
				Then: []string{"request ruler intent approval"}},
		},
	}
	registry := NewRitualRegistry()
	require.NoError(t, registry.Register(ritual))

	mockCourt := newRitualTestCourtWithDB(t, db, "certified: no change", nil)
	runner := NewRitualRunner(registry, mockCourt.GetMinister, mockCourt.PublishEvent,
		db, &mockCallCountRunner{}, slog.Default(), repo.RepoInfo{})

	key := storage.EdictKey{ID: 610, Username: "testuser", Project: "testproject"}
	require.NoError(t, db.Create(&storage.Edict{
		ID: key.ID, Username: key.Username, Project: key.Project,
		Summary: "Revision record", Intent: "The Chancellor's draft.",
	}).Error)

	var stepMsgs []RitualStepMsg
	var other []any
	var revisedState RitualStepState
	var stepState *RitualStepState
	reviews := 0
	notify := func(msg any) {
		switch m := msg.(type) {
		case RitualStepMsg:
			stepMsgs = append(stepMsgs, m)
			if m.Status == "revised" && stepState != nil {
				revisedState = *stepState
			}
		case tools.EditorRequest:
			// The Ruler edits once; every later review leaves the text alone,
			// so the loop reaches its second gate instead of revising forever.
			result := tools.EditorResult{Outcome: tools.EditorUnchanged}
			if reviews == 0 && edited != "" {
				result = tools.EditorResult{Outcome: tools.EditorModified, Content: edited}
			}
			reviews++
			m.ResultChan <- result
		default:
			other = append(other, msg)
		}
	}

	ctx := context.Background()
	exec, err := runner.Start(ctx, "drafting", key, map[string]string{"edict_id": fmt.Sprintf("%d", key.ID), "kind": "strike"}, notify)
	require.NoError(t, err)
	runner.updateDraftIntent = func(k storage.EdictKey, text string) error {
		return db.Model(&storage.Edict{}).
			Where("id = ? AND username = ? AND project = ?", k.ID, k.Username, k.Project).
			Update("intent", text).Error
	}
	// Every gate raises the same request ID; gateAnswers decides what the
	// Ruler says at each, and a bare Chat dismissal (the fallback) answers
	// nothing, so a loop with no more answers simply ends.
	runner.requestZhengming = func(ctx context.Context, k storage.EdictKey, questions storage.ZhengmingQuestions, kind storage.ZhengmingKind, priority storage.ZhengmingPriority, caller string) (string, error) {
		return "zm-610", nil
	}
	runner.waitZhengming = func(ctx context.Context, requestID string) (string, error) {
		if len(gateAnswers) > 0 {
			answer := gateAnswers[0]
			gateAnswers = gateAnswers[1:]
			return answer, nil
		}
		return tools.AnswerChat, nil
	}
	stepState = &exec.stepStates[1]
	require.NoError(t, runner.Run(ctx, exec))
	return exec, stepMsgs, other, db, revisedState
}

// TestRulerRevision_IsRecordedAsADecision pins the record: the revision emits
// ruler_revised_intent and never step_failed, the step's status is not "failed",
// its Message keeps the "saved" sentence, and the retry accounting is unchanged.
func TestRulerRevision_IsRecordedAsADecision(t *testing.T) {
	edited := strings.Repeat("The Ruler's own words.\n", 4)
	exec, stepMsgs, other, db, revisedState := revisedDraftingRunWithState(t, edited)

	var revised, failed *storage.TianEvent
	var all []storage.TianEvent
	require.NoError(t, db.Where("edict_id = ?", 610).Find(&all).Error)
	for i := range all {
		switch all[i].EventType {
		case storage.EventRulerRevisedIntent:
			revised = &all[i]
		case storage.EventStepFailed:
			failed = &all[i]
		}
	}
	require.NotNil(t, revised, "a Ruler revision must be recorded as ruler_revised_intent")
	assert.Nil(t, failed, "a Ruler revision must not be recorded as a step failure")

	// A failures query over the edict — what a minister asking "what went
	// wrong?" runs — must not match the Ruler's own edit.
	var failures int64
	require.NoError(t, db.Model(&storage.TianEvent{}).
		Where("edict_id = ? AND event_type = ?", 610, storage.EventStepFailed).
		Count(&failures).Error)
	assert.Zero(t, failures, "a failures query must return nothing for the Ruler's revision")

	assert.Equal(t, "drafting", revised.Payload["ritual"])
	assert.Equal(t, exec.ID, revised.Payload["execution_id"])
	assert.Equal(t, "reviewing", revised.Payload["step"])
	assert.EqualValues(t, 1, revised.Payload["step_index"])
	assert.EqualValues(t, len(edited), revised.Payload["bytes"],
		"the byte count must come from what was persisted")

	assert.NotEqual(t, "failed", revisedState.Status, "the revised step must not read failed")
	assert.Contains(t, revisedState.Message, "saved", "the step message keeps the saved sentence")
	assert.Equal(t, 1, exec.stepStates[1].RetryCount,
		"retry accounting is unchanged: one revision, one retry on the reviewing step")

	// The frame was told "revised", never "failed", for this act.
	var sawRevised, sawFailed bool
	for _, m := range stepMsgs {
		if m.StepName != "reviewing" {
			continue
		}
		switch m.Status {
		case "revised":
			sawRevised = true
			assert.Contains(t, m.Message, "saved")
			assert.Contains(t, m.Message, "Ruler revised the intent")
		case "failed":
			sawFailed = true
		}
	}
	assert.True(t, sawRevised, "the frame must be told the step was revised")
	assert.False(t, sawFailed, "no failure line may be rendered for the Ruler's revision")

	// The scheduled then call was settled by the revision notice, not left
	// dangling and not reported as a tool error.
	var settled bool
	for _, msg := range other {
		switch m := msg.(type) {
		case RulerRevisionMsg:
			settled = true
			assert.Contains(t, m.Message, "saved")
		case runners.ToolCallErrorMsg:
			assert.NotEqual(t, "request_ruler_intent_approval", m.ToolName,
				"a ToolCallErrorMsg must not be emitted for the revision carrier")
		}
	}
	assert.True(t, settled, "the 📋 scheduled call must be settled by the revision notice")
}

// TestRulerRevision_KeepsTheRulersBytesAndRecovery asserts the stored intent is
// still the Ruler's exact bytes and that recovery still sees the revised step as
// incomplete: a non-"completed" status keeps findFirstIncompleteStep identical.
func TestRulerRevision_KeepsTheRulersBytesAndRecovery(t *testing.T) {
	edited := "The Ruler's own words, verbatim.\nSecond line.\n"
	exec, _, _, db := revisedDraftingRun(t, edited)

	var stored storage.Edict
	require.NoError(t, db.Where("id = ?", 610).First(&stored).Error)
	assert.Equal(t, edited, stored.Intent, "the Ruler's bytes are the intent")

	assert.Equal(t, 1, findFirstIncompleteStep(exec.stepStates),
		"the revised step must still be reported incomplete, exactly as a failed one was")
}

// TestRulerRevision_CoversTheFreeformCarrierToo asserts the second source of
// the same carrier is treated as a revision by the same full loop: a freeform
// answer at the gate records ruler_revised_intent (without a byte count, since
// the gate saved no text of its own), never step_failed, and the scheduled call
// is settled with the ✎ notice. A bare Chat dismissal is not a revision and
// records neither.
func TestRulerRevision_CoversTheFreeformCarrierToo(t *testing.T) {
	for _, tc := range []struct {
		name         string
		answer       string
		wantRevision bool
	}{
		{"freeform answer", "please shorten the scope", true},
		{"bare Chat dismissal", tools.AnswerChat, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No $EDITOR save: the gate is what answers, so the revision can
			// only come from the freeform carrier.
			exec, stepMsgs, other, db, _ := revisionRun(t, "", tc.answer)

			var revised, failed []storage.TianEvent
			var all []storage.TianEvent
			require.NoError(t, db.Where("edict_id = ?", 610).Find(&all).Error)
			for _, ev := range all {
				switch ev.EventType {
				case storage.EventRulerRevisedIntent:
					revised = append(revised, ev)
				case storage.EventStepFailed:
					failed = append(failed, ev)
				}
			}

			var settled []RulerRevisionMsg
			for _, msg := range other {
				if m, ok := msg.(RulerRevisionMsg); ok {
					settled = append(settled, m)
				}
			}

			if !tc.wantRevision {
				assert.Empty(t, revised, "a Chat dismissal answers nothing and records no revision")
				assert.Empty(t, settled, "a Chat dismissal settles no scheduled call with a ✎ notice")
				return
			}

			require.Len(t, revised, 1, "a freeform answer must record ruler_revised_intent once")
			assert.Empty(t, failed, "a freeform answer must not be recorded as a step failure")

			ev := revised[0]
			assert.Equal(t, "drafting", ev.Payload["ritual"])
			assert.Equal(t, exec.ID, ev.Payload["execution_id"])
			assert.Equal(t, "reviewing", ev.Payload["step"])
			assert.EqualValues(t, 1, ev.Payload["step_index"])
			assert.EqualValues(t, 0, ev.Payload["bytes"],
				"the gate saved no text of its own, so there is no byte count")

			notice, _ := ev.Payload["message"].(string)
			assert.Contains(t, notice, "revised the intent")
			assert.Contains(t, notice, tc.answer, "the Ruler's own words must survive to the notice")
			assert.NotContains(t, notice, "Failed")

			require.Len(t, settled, 1, "the scheduled call must be settled by the ✎ notice")
			assert.Contains(t, settled[0].Message, tc.answer)

			// The step's retry accounting is unchanged: one answer, one retry.
			// (Its status and message at the instant of the revision are pinned
			// by TestRulerRevision_IsRecordedAsADecision, which snapshots the
			// state then — the loop's second pass overwrites both on success.)
			assert.Equal(t, 1, exec.stepStates[1].RetryCount, "one answer, one retry")

			// The frame was told "revised", never "failed", for this act.
			var sawRevised, sawFailed bool
			for _, m := range stepMsgs {
				if m.StepName != "reviewing" {
					continue
				}
				switch m.Status {
				case "revised":
					sawRevised = true
				case "failed":
					sawFailed = true
				}
			}
			assert.True(t, sawRevised, "the frame must be told the step was revised")
			assert.False(t, sawFailed, "no failure line may be rendered for the Ruler's revision")
		})
	}
}

// TestRulerRevision_ExhaustionKeepsTheSavedSentence pins the last pre-existing
// guarantee the edict left unchanged: when the retry budget is spent, the
// failure line the Ruler reads still says the edit was saved, and describes it
// through the carrier type rather than a re-worded string.
func TestRulerRevision_ExhaustionKeepsTheSavedSentence(t *testing.T) {
	edited := "The Ruler's own words.\n"
	rev := &RulerRevisionError{Bytes: len(edited)}
	assert.Contains(t, describeFailure(rev, context.Background()), "saved",
		"a spent budget must still tell the Ruler the edit was saved")
	assert.Contains(t, describeFailure(rev, context.Background()), strconv.Itoa(len(edited)))
}

// TestRulerRevision_GotoKeepsTheSavedMessageNotAFailureSentence pins the OTHER
// half of the recorded state: the goto branch must not rewrite a revised step's
// message into "failed with error". Status and message must both read as the
// Ruler's decision, while retry accounting and the jump stay identical.
func TestRulerRevision_GotoKeepsTheSavedMessageNotAFailureSentence(t *testing.T) {
	db := setupRitualTestDB(t)
	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, db, nil, slog.Default(), repo.RepoInfo{})

	def := &RitualDef{
		Name: "drafting", MaxRetries: 3,
		Steps: []RitualStep{
			{Name: "drafting", Minister: "secretary"},
			{Name: "reviewing", Minister: "chancellor", OnFailure: "goto", OnFailureTarget: "drafting"},
		},
	}
	exec := &RitualExecution{
		ID: "exec-goto-revised", RitualName: "drafting", EdictID: 620,
		Data: storage.JSON{},
		def:  def,
		stepStates: []RitualStepState{
			{Name: "drafting", Status: "completed"},
			{Name: "reviewing", Status: "revised",
				Message: "ruler requested revisions: the Ruler's edited intent was saved (42 bytes) and the edict is back with the Chancellor"},
		},
		CurrentStep: 1,
	}

	require.True(t, runner.handleFailure(context.Background(), exec, def.Steps[1],
		&RulerRevisionError{Bytes: 42}), "a revision inside the budget returns to drafting")

	state := exec.stepStates[1]
	assert.Equal(t, "revised", state.Status, "the status stays the Ruler's decision")
	assert.Contains(t, state.Message, "saved (42 bytes)",
		"the message keeps the saved sentence the revision recorded")
	assert.NotContains(t, state.Message, "failed with error",
		"the goto must not rewrite a revised step's message into a failure sentence")

	// Behaviour the edict froze is unchanged: the counter moves, the loop jumps.
	assert.Equal(t, 1, state.RetryCount, "retry accounting is unchanged")
	assert.Equal(t, 0, exec.CurrentStep, "the goto still returns to drafting")
}

// A genuine failure still gets the failure sentence, unchanged.
func TestGotoStillRewritesAGenuinelyFailedStep(t *testing.T) {
	db := setupRitualTestDB(t)
	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, db, nil, slog.Default(), repo.RepoInfo{})

	def := &RitualDef{
		Name: "swift-strike", MaxRetries: 3,
		Steps: []RitualStep{
			{Name: "forging", Minister: "forge"},
			{Name: "judging", Minister: "judge", OnFailure: "goto", OnFailureTarget: "forging"},
		},
	}
	exec := &RitualExecution{
		ID: "exec-goto-failed", RitualName: "swift-strike", EdictID: 621,
		Data: storage.JSON{}, def: def,
		stepStates: []RitualStepState{
			{Name: "forging", Status: "completed"},
			{Name: "judging", Status: "failed"},
		},
		CurrentStep: 1,
	}

	require.True(t, runner.handleFailure(context.Background(), exec, def.Steps[1],
		errors.New("go test: exit status 1")))

	state := exec.stepStates[1]
	assert.Contains(t, state.Message, "failed with error",
		"a genuine failure keeps its failure sentence")
	assert.Contains(t, state.Message, "exit status 1")
	assert.Equal(t, 1, state.RetryCount)
	assert.Equal(t, 0, exec.CurrentStep)
}

// TestRulerRevision_RevisionPassCoversTheWholeLoop asserts the marker that
// labels the next pass is its own: it is set by the revision, it covers the
// Secretary's drafting step AND the Chancellor's reviewing step of the same
// pass, and it is cleared when that loop ends rather than by drafting's success.
func TestRulerRevision_RevisionPassCoversTheWholeLoop(t *testing.T) {
	edited := "The Ruler's own words.\n"
	exec, stepMsgs, _, _ := revisedDraftingRun(t, edited)

	// The revision marker is not the one-shot drafting flag, which the
	// Secretary's success clears.
	assert.NotContains(t, exec.Data, "ruler_edited",
		"drafting's success clears ruler_edited; the pass label must not depend on it")

	var drafted, reviewed bool
	for _, m := range stepMsgs {
		if m.Status != "started" || !m.RevisionPass {
			continue
		}
		switch m.StepName {
		case "drafting":
			drafted = true
		case "reviewing":
			reviewed = true
		}
	}
	assert.True(t, drafted, "the Secretary's drafting step belongs to the revision pass")
	assert.True(t, reviewed, "the Chancellor's reviewing step belongs to the same pass")

	assert.False(t, exec.RevisionPass, "the label ends when the loop ends")
}
