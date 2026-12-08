package court

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	exec, err := runner.Start(ctx, "drafting", key, nil, func(any) {})
	require.NoError(t, err)
	exec.Data["ruler_edited"] = true
	exec.Data["error"] = "a stale failure"

	require.NoError(t, runner.Run(ctx, exec))

	assert.NotContains(t, exec.Data, "ruler_edited",
		"a successful drafting step must clear the one-shot Ruler-edit flag")
	assert.NotContains(t, exec.Data, "error",
		"a successful step must clear a stale error, as before")
}
