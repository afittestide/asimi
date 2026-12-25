package court

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/worktree"
	"github.com/afittestide/asimi/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// continueCourt builds a Court on a fresh DB for ContinueEdict tests.
func continueCourt(t *testing.T) (*Court, storage.EdictKey) {
	t.Helper()
	db := setupCourtTestDB(t)
	require.NoError(t, db.AutoMigrate(&RitualExecution{}, &RitualStepState{}, &storage.Zhengming{}, &storage.Ling{}, &storage.Seal{}, &storage.TianEvent{}))
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	key := storage.EdictKey{ID: 647, Username: config.OSUsername(), Project: cfg.Project}
	return s, key
}

// saveExecForContinue creates an execution for the key in the given state.
func saveExecForContinue(t *testing.T, s *Court, key storage.EdictKey, id, ritual string, state RitualState) *RitualExecution {
	t.Helper()
	exec := &RitualExecution{
		ID:          id,
		RitualName:  ritual,
		EdictID:     key.ID,
		Username:    key.Username,
		Project:     key.Project,
		State:       state,
		CurrentStep: 1,
		Data:        storage.JSON{},
	}
	require.NoError(t, s.db.Save(exec).Error)
	// step 0 complete, step 1 incomplete
	require.NoError(t, s.db.Save(&RitualStepState{ExecutionID: id, StepIndex: 0, Name: "s0", Status: "completed"}).Error)
	require.NoError(t, s.db.Save(&RitualStepState{ExecutionID: id, StepIndex: 1, Name: "s1", Status: "pending"}).Error)
	return exec
}

func TestContinueEdict_PausedGoroutineResumesInPlace(t *testing.T) {
	s, key := continueCourt(t)
	saveExecForContinue(t, s, key, "exec-1", "swift-strike", RitualStateRunning)

	// Simulate a live ritual goroutine that has been paused in memory on the
	// edict's channel (a pause channel implies a live goroutine).
	channel := ritualChannelID(key.ID)
	s.GetRitualRunner().setLiveRitual(channel, "exec-1")
	defer s.GetRitualRunner().clearLiveRitual(channel, "exec-1")
	require.True(t, s.GetRitualRunner().PauseRitual(channel))

	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueResumedPaused, res.Status)
	assert.Contains(t, res.Message, "resuming")
}

func TestContinueEdict_LiveRitualLeftAlone(t *testing.T) {
	s, key := continueCourt(t)
	saveExecForContinue(t, s, key, "exec-live", "castle-siege", RitualStateRunning)

	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueLiveRitual, res.Status)
	assert.Equal(t, "castle-siege", res.RitualName)
	assert.Contains(t, res.Message, "castle-siege")
}

func TestContinueEdict_PendingGateNamesTheGate(t *testing.T) {
	s, key := continueCourt(t)
	req := &storage.Zhengming{
		RequestID:  "req-gate-1",
		EdictID:    key.ID,
		Username:   key.Username,
		Project:    key.Project,
		MinisterID: "forge",
		Questions:  storage.ZhengmingQuestions{{Text: "Which approach?", Summary: "Pick an approach"}},
		Status:     storage.ZhengmingPending,
	}
	require.NoError(t, s.db.Save(req).Error)

	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueAwaitingRuler, res.Status)
	assert.Contains(t, res.Message, "Pick an approach")

	// The gate is still pending and answerable.
	var after storage.Zhengming
	require.NoError(t, s.db.First(&after, "request_id = ?", "req-gate-1").Error)
	assert.Equal(t, storage.ZhengmingPending, after.Status)
}

func TestContinueEdict_AwaitsRulerSealSurfacesSeal(t *testing.T) {
	s, key := continueCourt(t)
	sealSvc := storage.NewSealService(s.db)
	require.NoError(t, sealSvc.GrantSeal(key, "judge", "earth", nil))
	require.NoError(t, sealSvc.GrantSeal(key, "chancellor", "earth", nil))

	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueAwaitingRuler, res.Status)
	assert.Contains(t, res.Message, "awaits the Ruler's seal")
}

func TestContinueEdict_ResumesOwnRitualAtIncompleteStep(t *testing.T) {
	s, key := continueCourt(t)
	require.NoError(t, s.GetRitualRegistry().Register(&RitualDef{
		Name:  "castle-siege",
		Steps: []RitualStep{{Name: "a"}, {Name: "b"}},
	}))
	saveExecForContinue(t, s, key, "exec-siege", "castle-siege", RitualStateParked)

	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueResumedExecution, res.Status)
	assert.Equal(t, "castle-siege", res.RitualName)
	assert.Equal(t, 1, res.Step)
}

func TestContinueEdict_ParkedExcludedFromBootScrub(t *testing.T) {
	s, key := continueCourt(t)
	require.NoError(t, s.db.Save(&storage.Edict{
		ID: key.ID, Username: key.Username, Project: key.Project, Intent: "Test intent",
	}).Error)
	saveExecForContinue(t, s, key, "exec-parked", "swift-strike", RitualStateParked)

	// Drive the PRODUCTION boot scrub, not a re-implemented query: a parked
	// execution must not raise a recovery prompt, and must not be passed over
	// to the Ruler as "Pass".
	prompted := false
	rg := newTestRitualGuard(t, s.db, func(string) Minister { return nil },
		newMockZhengmingMinister(
			func(ctx context.Context, k storage.EdictKey, q storage.ZhengmingQuestions, p storage.ZhengmingPriority, caller string) (string, error) {
				prompted = true
				return "req-boot", nil
			},
			func(ctx context.Context, req string) (string, error) { return "Pass", nil },
		))
	// The guard's Base must point at the same scope as the parked row.
	rg.username, rg.project = key.Username, key.Project

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rg.promptForAbortedRituals(ctx)

	assert.False(t, prompted, "a parked execution must not raise a boot recovery prompt")

	var exec RitualExecution
	require.NoError(t, s.db.First(&exec, "id = ?", "exec-parked").Error)
	assert.Equal(t, RitualStateParked, exec.State, "the park must survive the boot scrub untouched")
}

func TestContinueEdict_MostRecentOnlyNoResurrection(t *testing.T) {
	s, key := continueCourt(t)
	// Older aborted swift-strike, then a newer completed castle-siege.
	older := saveExecForContinue(t, s, key, "exec-old", "swift-strike", RitualStateAborted)
	older.CreatedAt = time.Now().Add(-time.Hour)
	require.NoError(t, s.db.Save(older).Error)
	newer := saveExecForContinue(t, s, key, "exec-new", "castle-siege", RitualStateCompleted)
	newer.CreatedAt = time.Now()
	require.NoError(t, s.db.Save(newer).Error)

	// Touch the older row later (as applyAbortRecoveryAnswer does when an
	// answer is applied): "most recent" must mean the latest RUN, so the
	// older row's later touch must not outrank the newer execution.
	require.NoError(t, s.db.Model(&RitualExecution{}).Where("id = ?", "exec-old").
		Update("updated_at", time.Now().Add(time.Hour)).Error)

	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueEnactFresh, res.Status,
		"a completed newest execution must not resurrect an older interrupted one, "+
			"even after the older row is touched later")
}

// TestContinueEdict_ParkSurvivesPassOnOlderAbort pins the property: a park on
// the newer castle-siege execution must still resume after the Ruler answers
// "Pass" on an older swift-strike abort, whose answer stamps the older row's
// updated_at.
func TestContinueEdict_ParkSurvivesPassOnOlderAbort(t *testing.T) {
	s, key := continueCourt(t)
	require.NoError(t, s.GetRitualRegistry().Register(&RitualDef{
		Name:  "castle-siege",
		Steps: []RitualStep{{Name: "a"}, {Name: "b"}},
	}))
	older := saveExecForContinue(t, s, key, "exec-abort-old", "swift-strike", RitualStateAborted)
	older.CreatedAt = time.Now().Add(-time.Hour)
	require.NoError(t, s.db.Save(older).Error)
	newer := saveExecForContinue(t, s, key, "exec-park-new", "castle-siege", RitualStateParked)
	newer.CreatedAt = time.Now()
	require.NoError(t, s.db.Save(newer).Error)

	// The Ruler answers "Pass" at the older execution's recovery gate, which
	// saves the older row with a fresh updated_at.
	s.ritualGuard.applyAbortRecoveryAnswer(older, "Pass")

	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueResumedExecution, res.Status,
		"the parked castle-siege must be resumed, not overridden by the older dismissal")
	assert.Equal(t, "castle-siege", res.RitualName)
}

func TestContinueEdict_AbortedRaisesRecoveryGateNoEnactment(t *testing.T) {
	s, key := continueCourt(t)
	saveExecForContinue(t, s, key, "exec-aborted", "swift-strike", RitualStateAborted)

	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueRecoveryGate, res.Status)
	assert.Equal(t, "swift-strike", res.RitualName)
}

func TestContinueEdict_StoppedNoGateResumes(t *testing.T) {
	s, key := continueCourt(t)
	saveExecForContinue(t, s, key, "exec-stopped", "swift-strike", RitualStateStopped)

	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueResumedExecution, res.Status)
	assert.Equal(t, 1, res.Step)
}

func TestContinueEdict_NoExecutionEnactsFresh(t *testing.T) {
	s, key := continueCourt(t)
	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueEnactFresh, res.Status)
	assert.Equal(t, "swift-strike", res.RitualName)
}

func TestContinueEdict_DismissedHonoured(t *testing.T) {
	s, key := continueCourt(t)
	saveExecForContinue(t, s, key, "exec-dismissed", "swift-strike", RitualStateDismissed)

	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueEnactFresh, res.Status,
		"a dismissal must never be resumed or overturned")
}

func TestParkEdictWork_RepeatIsNoop(t *testing.T) {
	s, key := continueCourt(t)
	saveExecForContinue(t, s, key, "exec-park", "swift-strike", RitualStateRunning)
	require.NoError(t, s.db.Save(&storage.Ling{
		LingID: "ling-1", EdictID: key.ID, Username: key.Username, Project: key.Project,
		Description: "work", Status: storage.LingInProgress,
	}).Error)

	assert.True(t, s.parkEdictWork(key.ID), "first park parks the work")
	var exec RitualExecution
	require.NoError(t, s.db.First(&exec, "id = ?", "exec-park").Error)
	assert.Equal(t, RitualStateParked, exec.State)

	var ling storage.Ling
	require.NoError(t, s.db.First(&ling, "ling_id = ?", "ling-1").Error)
	assert.Equal(t, storage.LingParked, ling.Status)

	assert.False(t, s.parkEdictWork(key.ID), "repeated park is a no-op")
}

func TestReofferParkedLings_ReoffersOnlyParked(t *testing.T) {
	s, key := continueCourt(t)
	saveExecForContinue(t, s, key, "exec-l", "swift-strike", RitualStateParked)
	require.NoError(t, s.db.Save(&storage.Ling{
		LingID: "ling-parked", EdictID: key.ID, Username: key.Username, Project: key.Project,
		Status: storage.LingParked,
	}).Error)
	require.NoError(t, s.db.Save(&storage.Ling{
		LingID: "ling-failed", EdictID: key.ID, Username: key.Username, Project: key.Project,
		Status: storage.LingBlocked,
	}).Error)

	// Disable ignition so the re-offer only flips statuses (no worktree/git).
	s.config.MaxParallelLings = 0
	n := s.ReofferParkedLings(key)
	assert.Equal(t, 1, n)

	var parked, failed storage.Ling
	require.NoError(t, s.db.First(&parked, "ling_id = ?", "ling-parked").Error)
	assert.Equal(t, storage.LingPending, parked.Status, "a parked ling is re-offered")
	require.NoError(t, s.db.First(&failed, "ling_id = ?", "ling-failed").Error)
	assert.Equal(t, storage.LingBlocked, failed.Status, "a failed ling is never silently retried")
}

// TestParkEdictWork_FailedLingStaysFailed pins blocking defect 2: a ling that
// failed on its own merits (failLing left it in_progress) must NOT be flipped
// to LingParked by a later park and silently retried by :continue. Only the
// ling the park actually interrupted is re-offered.
func TestParkEdictWork_FailedLingStaysFailed(t *testing.T) {
	s, key := continueCourt(t)
	saveExecForContinue(t, s, key, "exec-pf", "swift-strike", RitualStateRunning)
	// ling-failed already ran and failed; ling-live is still running.
	require.NoError(t, s.db.Save(&storage.Ling{
		LingID: "ling-failed-park", EdictID: key.ID, Username: key.Username, Project: key.Project,
		Status: storage.LingInProgress,
	}).Error)
	s.failLing(key, "ling-failed-park", "forge", fmt.Errorf("step failed"))
	require.NoError(t, s.db.Save(&storage.Ling{
		LingID: "ling-live-park", EdictID: key.ID, Username: key.Username, Project: key.Project,
		Status: storage.LingInProgress,
	}).Error)

	// Park: only the live ling is parked; the failed one keeps a failed status.
	require.True(t, s.parkEdictWork(key.ID))

	var failed, live storage.Ling
	require.NoError(t, s.db.First(&failed, "ling_id = ?", "ling-failed-park").Error)
	require.NoError(t, s.db.First(&live, "ling_id = ?", "ling-live-park").Error)
	assert.Equal(t, storage.LingBlocked, failed.Status, "the failed ling is not parked")
	assert.Equal(t, storage.LingParked, live.Status, "the live ling is parked")

	// :continue re-offers only the parked ling; the failed ling is left alone.
	s.config.MaxParallelLings = 0
	n := s.ReofferParkedLings(key)
	assert.Equal(t, 1, n, "only the parked ling is re-offered")
	require.NoError(t, s.db.First(&failed, "ling_id = ?", "ling-failed-park").Error)
	assert.Equal(t, storage.LingBlocked, failed.Status, "the failed ling is never silently retried")
}

func TestContinueEdict_AbortedGateAnswerAppliesToExecution(t *testing.T) {
	s, key := continueCourt(t)
	saveExecForContinue(t, s, key, "exec-ab", "swift-strike", RitualStateAborted)

	res := s.ContinueEdict(key)
	require.Equal(t, ContinueRecoveryGate, res.Status)

	// The gate was raised, pending, and carries this execution's marker.
	var req storage.Zhengming
	require.NoError(t, s.db.First(&req, "edict_id = ? AND status = ?", key.ID, storage.ZhengmingPending).Error)
	assert.Contains(t, req.Questions[0].Text, "[exec:exec-ab]")

	// Answering the gate applies the decision to the execution. The real path
	// marks the request answered before delivering; mirror that here.
	require.NoError(t, s.db.Model(&storage.Zhengming{}).Where("request_id = ?", req.RequestID).
		Updates(map[string]interface{}{"status": storage.ZhengmingAnswered, "answer": "Pass"}).Error)
	require.True(t, s.DeliverZhengmingAnswer(ZhengmingAnswer{RequestID: req.RequestID, Answer: "Pass", EdictID: key.ID}))

	require.Eventually(t, func() bool {
		var exec RitualExecution
		if err := s.db.First(&exec, "id = ?", "exec-ab").Error; err != nil {
			return false
		}
		return exec.State == RitualStateDismissed
	}, 2*time.Second, 10*time.Millisecond, "Pass must mark the execution dismissed")

	// A second :continue after the decision does not resurrect it.
	next := s.ContinueEdict(key)
	assert.Equal(t, ContinueEnactFresh, next.Status)
}

func TestContinueEdict_AbortedGateDeduplicated(t *testing.T) {
	s, key := continueCourt(t)
	saveExecForContinue(t, s, key, "exec-ab2", "swift-strike", RitualStateAborted)

	require.Equal(t, ContinueRecoveryGate, s.ContinueEdict(key).Status)
	var count int64
	require.NoError(t, s.db.Model(&storage.Zhengming{}).Where("edict_id = ? AND status = ?", key.ID, storage.ZhengmingPending).Count(&count).Error)
	require.Equal(t, int64(1), count)

	// A second :continue surfaces the pending gate (rule 2) and raises no
	// duplicate.
	second := s.ContinueEdict(key)
	assert.Equal(t, ContinueAwaitingRuler, second.Status)
	require.NoError(t, s.db.Model(&storage.Zhengming{}).Where("edict_id = ? AND status = ?", key.ID, storage.ZhengmingPending).Count(&count).Error)
	assert.Equal(t, int64(1), count, "no duplicate recovery gate")
}

// --- Court.ParkRitual / ResumeRitual / UnpauseRitual ---

// TestCourt_ParkRitual_ParksExecutionAndLings pins the park contract: one
// gesture parks the persisted execution row AND the edict's running lings, and
// repeating the gesture is a no-op that never aborts.
func TestCourt_ParkRitual_ParksExecutionAndLings(t *testing.T) {
	s, key := continueCourt(t)
	saveExecForContinue(t, s, key, "exec-park2", "castle-siege", RitualStateRunning)
	require.NoError(t, s.db.Save(&storage.Ling{
		LingID: "ling-park2", EdictID: key.ID, Username: key.Username, Project: key.Project,
		Description: "work", Status: storage.LingInProgress,
	}).Error)

	channel := ritualChannelID(key.ID)
	s.GetRitualRunner().setLiveRitual(channel, "exec-park2")
	defer s.GetRitualRunner().clearLiveRitual(channel, "exec-park2")
	require.True(t, s.ParkRitual(channel), "park must report parked work")

	var exec RitualExecution
	require.NoError(t, s.db.First(&exec, "id = ?", "exec-park2").Error)
	assert.Equal(t, RitualStateParked, exec.State, "the execution row must persist as parked")

	var ling storage.Ling
	require.NoError(t, s.db.First(&ling, "ling_id = ?", "ling-park2").Error)
	assert.Equal(t, storage.LingParked, ling.Status, "a running ling must be parked with its edict")

	// A repeated park gesture is a no-op, never an abort: nothing changes and
	// no ling is reported failed.
	require.True(t, s.ParkRitual(channel), "repeat park reports the work is still parked")
	require.NoError(t, s.db.First(&exec, "id = ?", "exec-park2").Error)
	assert.Equal(t, RitualStateParked, exec.State, "repeat park must not change state (never aborts)")
	require.NoError(t, s.db.First(&ling, "ling_id = ?", "ling-park2").Error)
	assert.Equal(t, storage.LingParked, ling.Status, "repeat park must leave the ling parked")

	var failed int64
	require.NoError(t, s.db.Model(&storage.TianEvent{}).
		Where("edict_id = ? AND event_type = ?", key.ID, storage.EventLingFailed).Count(&failed).Error)
	assert.Zero(t, failed, "a park is not a failure")
}

// TestCourt_ResumeRitual_LiftsParkAndReoffersLings pins that :continue's resume
// path (Court.ResumeRitual) both unparks the execution and re-offers its parked
// lings — the re-offer is the :continue itself.
func TestCourt_ResumeRitual_LiftsParkAndReoffersLings(t *testing.T) {
	s, key := continueCourt(t)
	s.config.MaxParallelLings = 0 // re-offer only; no worktree work in this test
	saveExecForContinue(t, s, key, "exec-resume", "castle-siege", RitualStateRunning)
	require.NoError(t, s.db.Save(&storage.Ling{
		LingID: "ling-resume", EdictID: key.ID, Username: key.Username, Project: key.Project,
		Description: "work", Status: storage.LingInProgress,
	}).Error)

	channel := ritualChannelID(key.ID)
	s.GetRitualRunner().setLiveRitual(channel, "exec-resume")
	defer s.GetRitualRunner().clearLiveRitual(channel, "exec-resume")
	require.True(t, s.ParkRitual(channel))

	require.True(t, s.ResumeRitual(channel), "resume must find the paused goroutine")

	var exec RitualExecution
	require.NoError(t, s.db.First(&exec, "id = ?", "exec-resume").Error)
	assert.Equal(t, RitualStateRunning, exec.State, "resume must lift the persisted park")

	var ling storage.Ling
	require.NoError(t, s.db.First(&ling, "ling_id = ?", "ling-resume").Error)
	assert.Equal(t, storage.LingPending, ling.Status, "resume must re-offer the parked ling")
}

// TestCourt_UnpauseRitual_KeepsParkAndLings pins the abort-path distinction:
// UnpauseRitual unblocks the goroutine but leaves the persisted park and the
// parked lings alone, so :abort / tab-close never re-offers work.
func TestCourt_UnpauseRitual_KeepsParkAndLings(t *testing.T) {
	s, key := continueCourt(t)
	s.config.MaxParallelLings = 0
	saveExecForContinue(t, s, key, "exec-unpause", "castle-siege", RitualStateRunning)
	require.NoError(t, s.db.Save(&storage.Ling{
		LingID: "ling-unpause", EdictID: key.ID, Username: key.Username, Project: key.Project,
		Description: "work", Status: storage.LingInProgress,
	}).Error)

	channel := ritualChannelID(key.ID)
	s.GetRitualRunner().setLiveRitual(channel, "exec-unpause")
	defer s.GetRitualRunner().clearLiveRitual(channel, "exec-unpause")
	require.True(t, s.ParkRitual(channel))

	require.True(t, s.UnpauseRitual(channel), "unpause must find the paused goroutine")

	var exec RitualExecution
	require.NoError(t, s.db.First(&exec, "id = ?", "exec-unpause").Error)
	assert.Equal(t, RitualStateParked, exec.State, "UnpauseRitual must not lift a persisted park")

	var ling storage.Ling
	require.NoError(t, s.db.First(&ling, "ling_id = ?", "ling-unpause").Error)
	assert.Equal(t, storage.LingParked, ling.Status, "UnpauseRitual must not re-offer lings")
}

// TestParkEdictWork_ParkedLingIsNotFailed pins that the unwinding ling of a
// park is not reported as a failure: park writes LingParked before cancelling
// the ling context, so failLing must stay quiet for it.
func TestParkEdictWork_ParkedLingIsNotFailed(t *testing.T) {
	s, key := continueCourt(t)
	require.NoError(t, s.db.Save(&storage.Ling{
		LingID: "ling-quiet", EdictID: key.ID, Username: key.Username, Project: key.Project,
		Description: "work", Status: storage.LingParked,
	}).Error)

	s.failLing(key, "ling-quiet", "forge", fmt.Errorf("context canceled"))

	var failed int64
	require.NoError(t, s.db.Model(&storage.TianEvent{}).
		Where("edict_id = ? AND event_type = ?", key.ID, storage.EventLingFailed).Count(&failed).Error)
	assert.Zero(t, failed, "a deliberately parked ling must not publish ling_failed")

	var ling storage.Ling
	require.NoError(t, s.db.First(&ling, "ling_id = ?", "ling-quiet").Error)
	assert.Equal(t, storage.LingParked, ling.Status, "the parked ling keeps its parked status")
}

// TestZhengmingAnswered_AbortRecoveryPostRestartAppliesToExecution pins the
// post-restart fallback: an answer to an abort-recovery gate whose waiter is
// gone must still apply the decision to the execution, and must never be
// forwarded to the Secretary as a resume work order.
func TestZhengmingAnswered_AbortRecoveryPostRestartAppliesToExecution(t *testing.T) {
	s, key := continueCourt(t)
	require.NoError(t, s.db.Save(&storage.Edict{
		ID: key.ID, Username: key.Username, Project: key.Project, Intent: "Test intent",
	}).Error)
	saveExecForContinue(t, s, key, "exec-postrestart", "castle-siege", RitualStateAborted)

	req := &storage.Zhengming{
		RequestID:  "req-postrestart",
		EdictID:    key.ID,
		Username:   key.Username,
		Project:    key.Project,
		MinisterID: "secretary",
		Questions: storage.ZhengmingQuestions{{
			Text: "Ritual \"castle-siege\" (e647) was aborted at step 1. What should we do? " +
				abortPromptMarker("exec-postrestart"),
			Options: []string{"Recover from step 1", "Mark as completed", "Pass"},
		}},
		Status: storage.ZhengmingPending,
	}
	require.NoError(t, s.db.Save(req).Error)

	// No live waiter: the answering goroutine is gone after a restart.
	s.DispatchEvent(Event{
		Type:     storage.EventZhengmingAnswered,
		EdictKey: key,
		Payload:  map[string]interface{}{"request_id": req.RequestID, "answer": "Pass"},
	})

	require.Eventually(t, func() bool {
		var exec RitualExecution
		if err := s.db.First(&exec, "id = ?", "exec-postrestart").Error; err != nil {
			return false
		}
		return exec.State == RitualStateDismissed
	}, 2*time.Second, 10*time.Millisecond, "a waiterless recovery answer must still apply to the execution")

	// The answer goes to the execution and nowhere else: no Secretary resume
	// work order is created.
	var forwarded int64
	require.NoError(t, s.db.Model(&storage.Edict{}).
		Where("intent LIKE ?", "Resume edict%").Count(&forwarded).Error)
	assert.Zero(t, forwarded, "a recovery answer must never become a Secretary resume work order")
}

// TestParkEdictWork_CancelsLiveLingIgnition pins that parking an edict whose
// lings are running cancels the ling ignition run, attributing it to the park
// (never to a failure), so the ling's unwinding goroutine leaves it parked.
func TestParkEdictWork_CancelsLiveLingIgnition(t *testing.T) {
	s, key := continueCourt(t)
	require.NoError(t, s.db.Save(&storage.Ling{
		LingID: "ling-live", EdictID: key.ID, Username: key.Username, Project: key.Project,
		Description: "work", Status: storage.LingInProgress,
	}).Error)

	// A live ignition run registered its cancel handle before the park.
	runCtx, cancel := context.WithCancelCause(context.Background())
	entry := s.setLingCancel(key.ID, cancel)
	defer s.clearLingCancel(key.ID, entry)

	require.True(t, s.parkEdictWork(key.ID))

	select {
	case <-runCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("park must cancel the edict's live ling ignition run")
	}
	assert.ErrorIs(t, context.Cause(runCtx), errLingParked,
		"the ling cancellation must be attributed to the park, not a failure")
}

// TestParkEdictWork_CancelsIgnitionWithOnlyPendingLings pins B1: the ignition
// run must be cancelled even when no ling is `in_progress` at the instant of
// the park (lings queued behind the batch or waiting on a dependency are
// pending, and the DAG engine would otherwise start the next one after the
// edict reads `parked`).
func TestParkEdictWork_CancelsIgnitionWithOnlyPendingLings(t *testing.T) {
	s, key := continueCourt(t)
	require.NoError(t, s.db.Save(&storage.Ling{
		LingID: "ling-pending", EdictID: key.ID, Username: key.Username, Project: key.Project,
		Description: "queued work", Status: storage.LingPending,
	}).Error)

	runCtx, cancel := context.WithCancelCause(context.Background())
	entry := s.setLingCancel(key.ID, cancel)
	defer s.clearLingCancel(key.ID, entry)

	s.parkEdictWork(key.ID)

	select {
	case <-runCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("park must cancel the ignition run even when every ling is still pending")
	}
	assert.ErrorIs(t, context.Cause(runCtx), errLingParked,
		"the cancellation must be attributed to the park, not a failure")

	// The pending ling was not running, so it is left pending (nothing running).
	var ling storage.Ling
	require.NoError(t, s.db.First(&ling, "ling_id = ?", "ling-pending").Error)
	assert.Equal(t, storage.LingPending, ling.Status,
		"a pending ling is not running: it stays pending, ready for a later :continue")
}

// TestContinueEdict_FailedStepReadDoesNotComplete pins B2: a failed step-state
// read must not be read as "nothing left to do" — the execution keeps its
// state and its step rather than being promoted to completed.
func TestContinueEdict_FailedStepReadDoesNotComplete(t *testing.T) {
	s, key := continueCourt(t)
	saveExecForContinue(t, s, key, "exec-readfail", "castle-siege", RitualStateParked)

	// Simulate a read failure by dropping the step-state table.
	require.NoError(t, s.db.Migrator().DropTable(&RitualStepState{}))

	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueResumedExecution, res.Status)
	assert.Contains(t, res.Message, "Could not read the steps")

	var exec RitualExecution
	require.NoError(t, s.db.First(&exec, "id = ?", "exec-readfail").Error)
	assert.Equal(t, RitualStateParked, exec.State,
		"a failed read must leave the execution parked, never mark it completed")
}

// TestFailLing_ParkCancellationLeavesLingParked pins that a ling cancelled by
// a park is marked parked (not blocked/failed), so a later :continue re-offers
// it rather than leaving it stranded.
func TestFailLing_ParkCancellationLeavesLingParked(t *testing.T) {
	s, key := continueCourt(t)
	require.NoError(t, s.db.Save(&storage.Ling{
		LingID: "ling-parkcancel", EdictID: key.ID, Username: key.Username, Project: key.Project,
		Description: "work", Status: storage.LingInProgress,
	}).Error)

	s.failLing(key, "ling-parkcancel", "forge", errLingParked)

	var ling storage.Ling
	require.NoError(t, s.db.First(&ling, "ling_id = ?", "ling-parkcancel").Error)
	assert.Equal(t, storage.LingParked, ling.Status,
		"a ling interrupted by a park must stay re-offerable, not failed")

	var failed int64
	require.NoError(t, s.db.Model(&storage.TianEvent{}).
		Where("edict_id = ? AND event_type = ?", key.ID, storage.EventLingFailed).Count(&failed).Error)
	assert.Zero(t, failed, "a park cancellation is not a ling failure")
}

// TestBootScrub_AbortedStillPrompts is the control for the park exclusion: the
// same harness that stays silent for a parked row must prompt for an aborted
// one, proving the exclusion is about the parked state and not a dead harness.
func TestBootScrub_AbortedStillPrompts(t *testing.T) {
	s, key := continueCourt(t)
	require.NoError(t, s.db.Save(&storage.Edict{
		ID: key.ID, Username: key.Username, Project: key.Project, Intent: "Test intent",
	}).Error)
	saveExecForContinue(t, s, key, "exec-ab-scrub", "swift-strike", RitualStateAborted)

	prompted := false
	rg := newTestRitualGuard(t, s.db, func(string) Minister { return nil },
		newMockZhengmingMinister(
			func(ctx context.Context, k storage.EdictKey, q storage.ZhengmingQuestions, p storage.ZhengmingPriority, caller string) (string, error) {
				prompted = true
				return "req-ab", nil
			},
			func(ctx context.Context, req string) (string, error) { return "Pass", nil },
		))
	rg.username, rg.project = key.Username, key.Project

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rg.promptForAbortedRituals(ctx)

	assert.True(t, prompted, "an aborted execution must still raise a boot recovery prompt")
}

// TestContinueEdict_AfterRestart_ParkResumesAtStepNotPaused pins blocking
// defect 1: after a restart the execution row is parked and no goroutine is
// live (ChatMode is an in-memory flag that is lost). A CTRL-C gesture must not
// install a phantom pause channel, and :continue must resume the execution at
// its first incomplete step through rule 3 — never report a paused resume,
// never flip the row to `running` with nothing running.
func TestContinueEdict_AfterRestart_ParkResumesAtStepNotPaused(t *testing.T) {
	s, key := continueCourt(t)
	require.NoError(t, s.GetRitualRegistry().Register(&RitualDef{
		Name:  "castle-siege",
		Steps: []RitualStep{{Name: "a"}, {Name: "b"}},
	}))
	saveExecForContinue(t, s, key, "exec-restart", "castle-siege", RitualStateParked)

	// No goroutine is live after a restart: the park gesture must not install a
	// phantom pause channel that would fool :continue.
	channel := ritualChannelID(key.ID)
	assert.False(t, s.ParkRitual(channel), "no live work after restart: nothing to pause")
	assert.Nil(t, s.GetRitualRunner().pauseChannel(channel), "a park must not install a phantom pause channel")
	assert.False(t, s.GetRitualRunner().hasLiveRitual(channel))

	// :continue resumes the parked execution at its first incomplete step.
	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueResumedExecution, res.Status, "after restart :continue must resume, not report a paused resume")
	assert.Equal(t, "castle-siege", res.RitualName)
	assert.Equal(t, 1, res.Step)
}

// TestRitualRunner_PauseRitualRefusesWithoutLiveRitual pins the invariant a
// pause channel implies a live goroutine: PauseRitual refuses a channel with no
// live goroutine and creates no pause channel.
func TestRitualRunner_PauseRitualRefusesWithoutLiveRitual(t *testing.T) {
	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, nil, nil, repo.RepoInfo{})
	assert.False(t, runner.PauseRitual("e42"), "PauseRitual must refuse when no live ritual goroutine exists")
	assert.Nil(t, runner.pauseChannel("e42"), "no phantom pause channel may be created")
}

// TestContinueEdict_FailedAndRecoveringResume pins rule 3's two remaining
// interrupted states: an execution that failed by retry exhaustion and one left
// `recovering` (recovery approved at boot but stranded by a restart) both resume
// at their first incomplete step, at the ritual name the execution records.
func TestContinueEdict_FailedAndRecoveringResume(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state RitualState
	}{
		{"failed", RitualStateFailed},
		{"recovering", RitualStateRecovering},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, key := continueCourt(t)
			// Register the ritual so the resume path is genuinely engaged, not
			// merely reported: startRitualForContinue would otherwise fail to
			// find it and the test would pass on a no-op.
			require.NoError(t, s.GetRitualRegistry().Register(&RitualDef{
				Name:  "castle-siege",
				Steps: []RitualStep{{Name: "a"}, {Name: "b"}},
			}))
			saveExecForContinue(t, s, key, "exec-"+tc.name, "castle-siege", tc.state)

			res := s.ContinueEdict(key)
			assert.Equal(t, ContinueResumedExecution, res.Status,
				"a %s execution is interrupted and must resume", tc.name)
			assert.Equal(t, "castle-siege", res.RitualName,
				"the ritual name must come from the execution history, never a constant")
			assert.Equal(t, 1, res.Step)
		})
	}
}

// TestContinueEdict_LiveRitualAndAwaitedSealNamesBoth pins the both-facts line:
// when the edict both has a live ritual and awaits the Ruler's seal, :continue
// names both in one line, leaves the live ritual untouched and enacts nothing.
func TestContinueEdict_LiveRitualAndAwaitedSealNamesBoth(t *testing.T) {
	s, key := continueCourt(t)
	sealSvc := storage.NewSealService(s.db)
	require.NoError(t, sealSvc.GrantSeal(key, "judge", "earth", nil))
	require.NoError(t, sealSvc.GrantSeal(key, "chancellor", "earth", nil))
	saveExecForContinue(t, s, key, "exec-live-seal", "castle-siege", RitualStateRunning)

	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueLiveRitual, res.Status)
	assert.Contains(t, res.Message, "castle-siege", "the running ritual must be named")
	assert.Contains(t, res.Message, "awaits the Ruler's seal", "the awaited seal must be named")
}

// TestContinueEdict_RulerAwaitedPathsLeaveLingsParked pins that the paths which
// enact nothing because the Ruler must answer — a pending gate, an awaited
// seal, and an aborted execution raising the recovery decision — leave the
// edict's parked lings exactly as they are: :continue does not start work while
// the Ruler is being awaited.
func TestContinueEdict_RulerAwaitedPathsLeaveLingsParked(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, s *Court, key storage.EdictKey)
	}{
		{
			name: "pending gate",
			setup: func(t *testing.T, s *Court, key storage.EdictKey) {
				require.NoError(t, s.db.Save(&storage.Zhengming{
					RequestID: "req-await-ling", EdictID: key.ID,
					Username: key.Username, Project: key.Project,
					MinisterID: "forge",
					Questions:  storage.ZhengmingQuestions{{Text: "Which approach?", Summary: "Pick an approach"}},
					Status:     storage.ZhengmingPending,
				}).Error)
				saveExecForContinue(t, s, key, "exec-await-ling", "castle-siege", RitualStateRunning)
			},
		},
		{
			name: "awaited seal",
			setup: func(t *testing.T, s *Court, key storage.EdictKey) {
				sealSvc := storage.NewSealService(s.db)
				require.NoError(t, sealSvc.GrantSeal(key, "judge", "earth", nil))
				require.NoError(t, sealSvc.GrantSeal(key, "chancellor", "earth", nil))
			},
		},
		{
			name: "aborted execution raises recovery gate",
			setup: func(t *testing.T, s *Court, key storage.EdictKey) {
				saveExecForContinue(t, s, key, "exec-await-ling", "swift-strike", RitualStateAborted)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, key := continueCourt(t)
			s.config.MaxParallelLings = 0 // re-offer only; no worktree work
			require.NoError(t, s.db.Save(&storage.Ling{
				LingID: "ling-await", EdictID: key.ID, Username: key.Username, Project: key.Project,
				Description: "work", Status: storage.LingParked,
			}).Error)

			tc.setup(t, s, key)
			res := s.ContinueEdict(key)
			assert.NotEqual(t, ContinueEnactFresh, res.Status, "nothing may be enacted while the Ruler is awaited")
			assert.NotEqual(t, ContinueResumedExecution, res.Status)

			var ling storage.Ling
			require.NoError(t, s.db.First(&ling, "ling_id = ?", "ling-await").Error)
			assert.Equal(t, storage.LingParked, ling.Status,
				"the parked ling must stay as it is while the Ruler is awaited")
		})
	}
}

// TestRunLing_ParkedBeforeStartRunsNothing pins the first park-aware guard in
// runLing: a ling dispatched by the DAG engine after the edict was already
// parked must run nothing — no session, no status change — so nothing is
// running while the edict reads `parked`, and a later :continue re-offers it
// from `pending`.
func TestRunLing_ParkedBeforeStartRunsNothing(t *testing.T) {
	db := setupCourtTestDB(t)
	s, provider, _ := newLingWorktreeCourt(t, db, 61)

	require.NoError(t, db.Create(&storage.Ling{
		LingID: "ling-park-before", EdictID: 61, Username: "testuser", Project: "testproject",
		Description: "already parked", Status: storage.LingPending,
	}).Error)

	key := storage.EdictKey{ID: 61, Username: "testuser", Project: "testproject"}
	wtRoot := filepath.Join(s.projectRoot(), worktree.RelPath(61))

	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errLingParked)

	err := s.runLing(ctx, key, dagUnit{ID: "ling-park-before", Index: 0, Item: "ling-park-before"}, wtRoot)
	assert.ErrorIs(t, err, errLingParked, "a parked edict's ling must not run")

	assert.Empty(t, provider.promptsSnapshot(), "no model call may happen after the park")

	var ling storage.Ling
	require.NoError(t, db.First(&ling, "ling_id = ?", "ling-park-before").Error)
	assert.Equal(t, storage.LingPending, ling.Status,
		"the ling stays pending (re-offerable by :continue), never in_progress")

	var failed int64
	require.NoError(t, db.Model(&storage.TianEvent{}).
		Where("edict_id = ? AND event_type = ?", 61, storage.EventLingFailed).Count(&failed).Error)
	assert.Zero(t, failed, "a parked edict's ling is not a failure")
}

// TestRunLing_ParkCancellationMarksLingParked pins the second park-aware guard:
// a ling that was cancelled by a park mid-session leaves the ling re-offerable
// (LingParked) and publishes no ling_failed event — it is not a failure on its
// own merits.
func TestRunLing_ParkCancellationMarksLingParked(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _, _ := newLingWorktreeCourt(t, db, 62)
	// Swap in a provider whose stream never ends, so the ling is mid-session
	// when the park cancels its context.
	s.ministers["forge"].(*lingTestMinister).provider = hangingLLMProvider{}

	require.NoError(t, db.Create(&storage.Ling{
		LingID: "ling-park-mid", EdictID: 62, Username: "testuser", Project: "testproject",
		Description: "runs until parked", Status: storage.LingPending,
	}).Error)

	key := storage.EdictKey{ID: 62, Username: "testuser", Project: "testproject"}
	wtRoot := filepath.Join(s.projectRoot(), worktree.RelPath(62))

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	done := make(chan error, 1)
	go func() {
		done <- s.runLing(ctx, key, dagUnit{ID: "ling-park-mid", Index: 0, Item: "ling-park-mid"}, wtRoot)
	}()

	// Wait for the ling to reach in_progress (the session is then streaming).
	require.Eventually(t, func() bool {
		var ling storage.Ling
		if err := db.First(&ling, "ling_id = ?", "ling-park-mid").Error; err != nil {
			return false
		}
		return ling.Status == storage.LingInProgress
	}, 2*time.Second, 10*time.Millisecond, "the ling must enter in_progress")

	cancel(errLingParked)

	select {
	case err := <-done:
		// runLing surfaces the session's own error (context canceled); what
		// matters is what it records on the ling, asserted below.
		assert.Error(t, err, "the interrupted ling's run must report an error")
	case <-time.After(2 * time.Second):
		t.Fatal("runLing did not unwind after the park cancellation")
	}

	var ling storage.Ling
	require.NoError(t, db.First(&ling, "ling_id = ?", "ling-park-mid").Error)
	assert.Equal(t, storage.LingParked, ling.Status,
		"a ling interrupted by a park must stay re-offerable, not blocked/failed")

	var failed int64
	require.NoError(t, db.Model(&storage.TianEvent{}).
		Where("edict_id = ? AND event_type = ?", 62, storage.EventLingFailed).Count(&failed).Error)
	assert.Zero(t, failed, "a park cancellation is not a ling failure")
}

// TestContinueEdict_AbortedUnreadableStepsRaisesNoGate pins the B2 error path
// on the abort-recovery branch: when the step states cannot be read, :continue
// must not raise a gate whose options would be wrong — the execution is left
// as it is and the Ruler's decision is not promised.
func TestContinueEdict_AbortedUnreadableStepsRaisesNoGate(t *testing.T) {
	s, key := continueCourt(t)
	saveExecForContinue(t, s, key, "exec-ab-readfail", "swift-strike", RitualStateAborted)

	require.NoError(t, s.db.Migrator().DropTable(&RitualStepState{}))

	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueRecoveryGate, res.Status)
	assert.Contains(t, res.Message, "steps unreadable")

	var gates int64
	require.NoError(t, s.db.Model(&storage.Zhengming{}).
		Where("edict_id = ? AND status = ?", key.ID, storage.ZhengmingPending).Count(&gates).Error)
	assert.Zero(t, gates, "no gate may be raised off an unreadable step list")

	var exec RitualExecution
	require.NoError(t, s.db.First(&exec, "id = ?", "exec-ab-readfail").Error)
	assert.Equal(t, RitualStateAborted, exec.State, "the execution is left as it is")
}

// TestContinueEdict_StagingWriteFailureDoesNotStartRitual pins the guarded
// staging write: if the execution cannot be marked `recovering`, :continue must
// not start the ritual (Start's recoverFromPreviousExec would see no recovering
// row and restart from step 0). The execution keeps its state and no ritual is
// started.
func TestContinueEdict_StagingWriteFailureDoesNotStartRitual(t *testing.T) {
	s, key := continueCourt(t)
	require.NoError(t, s.GetRitualRegistry().Register(&RitualDef{
		Name:  "castle-siege",
		Steps: []RitualStep{{Name: "a"}, {Name: "b"}},
	}))
	saveExecForContinue(t, s, key, "exec-stagefail", "castle-siege", RitualStateParked)

	// Make every UPDATE of ritual_executions fail, as a write error would.
	require.NoError(t, s.db.Exec(`
		CREATE TRIGGER block_exec_update BEFORE UPDATE ON ritual_executions
		BEGIN SELECT RAISE(ABORT, 'simulated write failure'); END;`).Error)

	res := s.ContinueEdict(key)
	assert.Equal(t, ContinueResumedExecution, res.Status)
	assert.Contains(t, res.Message, "Could not stage")

	var exec RitualExecution
	require.NoError(t, s.db.First(&exec, "id = ?", "exec-stagefail").Error)
	assert.Equal(t, RitualStateParked, exec.State,
		"a failed staging write must leave the execution parked, not running")

	var started int64
	require.NoError(t, s.db.Model(&storage.TianEvent{}).
		Where("edict_id = ? AND event_type = ?", key.ID, storage.EventRitualStarted).Count(&started).Error)
	assert.Zero(t, started, "no ritual may be started off a failed staging write")
}
