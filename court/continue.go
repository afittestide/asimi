package court

import (
	"context"
	"fmt"
	"strings"

	"github.com/afittestide/asimi/storage"
)

// ContinueStatus classifies what :continue found for an edict. The ordering of
// the rules lives in Court.ContinueEdict: first match wins.
type ContinueStatus string

const (
	// ContinueResumedPaused: a ritual goroutine was parked in memory on the
	// edict's channel and was resumed in place (rule 1, paused).
	ContinueResumedPaused ContinueStatus = "resumed_paused"
	// ContinueLiveRitual: the edict has a live ritual already in flight;
	// :continue left it alone and said so (rule 1, not paused).
	ContinueLiveRitual ContinueStatus = "live_ritual"
	// ContinueAwaitingRuler: a pending Ruler gate or an awaited seal;
	// :continue surfaced it and enacted nothing (rule 2).
	ContinueAwaitingRuler ContinueStatus = "awaiting_ruler"
	// ContinueResumedExecution: an interrupted execution was resumed at its
	// first incomplete step (rule 3).
	ContinueResumedExecution ContinueStatus = "resumed_execution"
	// ContinueRecoveryGate: an aborted execution's recovery decision was
	// raised (or was already pending) as a gate; :continue enacted nothing.
	ContinueRecoveryGate ContinueStatus = "recovery_gate"
	// ContinueEnactFresh: nothing matched — the caller enacts a fresh
	// swift-strike (rule 4).
	ContinueEnactFresh ContinueStatus = "enact_fresh"
)

// ContinueResult is what :continue found for an edict. Message is the chat line
// the TUI prints on the current tab; it names what the Ruler is being waited
// on for whenever the answer is "nothing was enacted".
type ContinueResult struct {
	Status     ContinueStatus `msgpack:"status"`
	RitualName string         `msgpack:"ritual_name,omitempty"`
	Step       int            `msgpack:"step,omitempty"`
	Message    string         `msgpack:"message,omitempty"`
}

// ContinueEdict answers `:continue` for an edict: resume the edict's own
// in-flight work, or surface what the Ruler is being waited on for. The rules,
// in order, first match wins:
//
//  1. A live ritual on this edict. A paused goroutine is resumed in place; a
//     pending/running execution is left alone and named. A live ritual waiting
//     on a Ruler gate is rule 2.
//  2. A pending Ruler gate or an edict awaiting the Ruler's seal — surfaced,
//     nothing enacted, the gate untouched and still answerable.
//  3. An interrupted execution of the edict's own ritual (parked, failed,
//     recovering, or stopped with no pending gate) — resumed from its first
//     incomplete step, at the ritual name the execution history records. An
//     aborted execution is not interrupted: it raises the Ruler's recovery
//     decision as a gate, deduplicated, and enacts nothing.
//  4. Nothing else — the caller enacts a fresh swift-strike.
//
// Only the edict's most recent execution is ever considered, so a completed or
// dismissed execution is final: no older interrupted execution is resurrected.
// This method never answers, cancels or dismisses a gate and never seals an
// edict.
func (s *Court) ContinueEdict(key storage.EdictKey) ContinueResult {
	if s == nil || s.db == nil || key.ID == 0 {
		return ContinueResult{Status: ContinueEnactFresh, RitualName: "swift-strike"}
	}
	channelID := ritualChannelID(key.ID)

	// Rule 1 (paused): a ritual goroutine still parked in memory on this
	// edict's channel. Resume it in place — starting a new execution would
	// only queue behind the parked goroutine's per-edict lock. This is the
	// fallback for a paused goroutine whose tab lost its ChatMode flag.
	if runner := s.GetRitualRunner(); runner != nil && runner.pauseChannel(channelID) != nil {
		name := s.pausedRitualName(key, channelID)
		execID := runner.liveRitualID(channelID)
		if runner.ResumeRitual(channelID) {
			s.unparkExecution(execID)
			s.ReofferParkedLings(key)
			return ContinueResult{
				Status:     ContinueResumedPaused,
				RitualName: name,
				Message:    fmt.Sprintf("▶ Ritual %s resuming...", name),
			}
		}
	}

	live := s.liveExecutions(key)
	gate := s.firstPendingGate(key)
	awaitsSeal := s.edictAwaitsRulerSeal(key)

	// Rule 2 (a pending Ruler gate) wins over rule 1's live-ritual case: a
	// live ritual that is itself waiting on a Ruler gate is waiting on the
	// Ruler, and that is what :continue must name.
	if gate != nil {
		return ContinueResult{
			Status:  ContinueAwaitingRuler,
			Message: fmt.Sprintf("⏳ The Ruler is being waited on: %s", gateSummary(gate)),
		}
	}

	// Rule 1 (live, not paused). Everything already in flight stays in flight.
	if len(live) > 0 {
		name := live[0].RitualName
		if awaitsSeal {
			return ContinueResult{
				Status:     ContinueLiveRitual,
				RitualName: name,
				Message: fmt.Sprintf("▶ Ritual %s is running for edict %d — and the work is done: the edict awaits the Ruler's seal",
					name, key.ID),
			}
		}
		return ContinueResult{
			Status:     ContinueLiveRitual,
			RitualName: name,
			Message:    fmt.Sprintf("▶ Ritual %s is already running for edict %d — nothing to resume", name, key.ID),
		}
	}

	// Rule 2 (awaits the Ruler's seal): the ritual ran to its end and
	// published nothing on purpose — the pending seal is the ledger fact.
	if awaitsSeal {
		return ContinueResult{
			Status:  ContinueAwaitingRuler,
			Message: fmt.Sprintf("✓ The work is done — edict %d awaits the Ruler's seal", key.ID),
		}
	}

	// Rule 3: the edict's most recent execution, and only that one.
	exec, ok := s.mostRecentExecution(key)
	if !ok {
		s.ReofferParkedLings(key)
		return ContinueResult{Status: ContinueEnactFresh, RitualName: "swift-strike"}
	}

	switch exec.State {
	case RitualStateParked, RitualStateFailed, RitualStateRecovering, RitualStateStopped:
		return s.resumeInterruptedExecution(key, exec)
	case RitualStateAborted:
		return s.raiseAbortRecoveryGate(key, exec)
	default:
		// completed, dismissed (or a live state the check above already
		// covered) — nothing to resume, a fresh swift-strike is enacted, and
		// the park's lings are re-offered with it.
		s.ReofferParkedLings(key)
		return ContinueResult{Status: ContinueEnactFresh, RitualName: "swift-strike"}
	}
}

// ReofferParkedLings returns the edict's parked lings to pending and triggers
// ling ignition. :continue itself is the re-offer: a ling interrupted by a park
// is run to completion or explicitly left pending for a later :continue. A ling
// that failed on its own merits (still in_progress) is never touched.
func (s *Court) ReofferParkedLings(key storage.EdictKey) int {
	if s == nil || s.db == nil || key.ID == 0 {
		return 0
	}
	res := s.db.Model(&storage.Ling{}).
		Where("edict_id = ? AND username = ? AND project = ? AND status = ?",
			key.ID, key.Username, key.Project, storage.LingParked).
		Update("status", storage.LingPending)
	if res.Error != nil {
		s.logger.Warn("failed to re-offer parked lings", "edict_id", key.ID, "error", res.Error)
		return 0
	}
	if res.RowsAffected > 0 {
		s.TriggerLingIgnition(key)
	}
	return int(res.RowsAffected)
}

// resumeInterruptedExecution resumes an interrupted execution of the edict's
// own ritual from its first incomplete step. The ritual name comes from the
// execution history, never from a constant.
func (s *Court) resumeInterruptedExecution(key storage.EdictKey, exec *RitualExecution) ContinueResult {
	step, err := s.firstIncompleteStepFor(exec.ID)
	if err != nil {
		// A failed read must not be read as "nothing left to do": write no
		// state and leave the row exactly as it is for a later :continue.
		s.logger.Warn("failed to read step states for interrupted execution",
			"execution_id", exec.ID, "edict_id", key.ID, "error", err)
		return ContinueResult{
			Status:     ContinueResumedExecution,
			RitualName: exec.RitualName,
			Message:    fmt.Sprintf("⟳ Could not read the steps of ritual %s — the execution is left as it is; try :continue again", exec.RitualName),
		}
	}
	if step < 0 {
		// The execution already completed every step — finish it rather than
		// replaying it.
		s.db.Model(&RitualExecution{}).Where("id = ?", exec.ID).
			Update("state", RitualStateCompleted)
		s.ReofferParkedLings(key)
		return ContinueResult{
			Status:     ContinueResumedExecution,
			RitualName: exec.RitualName,
			Message:    fmt.Sprintf("✓ Ritual %s has no incomplete step — marked completed", exec.RitualName),
		}
	}

	// Stage the execution as "recovering" so Start's existing step-level
	// recovery (recoverFromPreviousExec) picks it up at this step. A failed
	// write would make Start see no recovering row and restart at step 0, so
	// do not start the ritual off it.
	if err := s.db.Model(&RitualExecution{}).Where("id = ?", exec.ID).
		Updates(map[string]interface{}{
			"state":        RitualStateRecovering,
			"current_step": step,
		}).Error; err != nil {
		s.logger.Warn("failed to stage interrupted execution as recovering",
			"execution_id", exec.ID, "edict_id", key.ID, "error", err)
		return ContinueResult{
			Status:     ContinueResumedExecution,
			RitualName: exec.RitualName,
			Message:    fmt.Sprintf("⟳ Could not stage ritual %s for resume — the execution is left as it is; try :continue again", exec.RitualName),
		}
	}
	s.startRitualForContinue(key, exec.RitualName, exec)
	s.ReofferParkedLings(key)

	return ContinueResult{
		Status:     ContinueResumedExecution,
		RitualName: exec.RitualName,
		Step:       step,
		Message:    fmt.Sprintf("▶ Resuming ritual %s from step %d", exec.RitualName, step),
	}
}

// raiseAbortRecoveryGate raises the Ruler's Recover / Mark as completed / Pass
// decision for an aborted execution as an in-session gate, deduplicated by the
// same [exec:<id>] marker the boot prompt uses. Nothing is enacted: the
// execution is neither resumed nor started over. Answering the gate applies the
// decision to the execution and goes nowhere else — the in-session goroutine
// holds the zhengming waiter, so the answer is never forwarded to the Secretary.
func (s *Court) raiseAbortRecoveryGate(key storage.EdictKey, exec *RitualExecution) ContinueResult {
	rg := s.ritualGuard
	if rg == nil || rg.requestZhengming == nil || rg.waitForZhengming == nil {
		return ContinueResult{
			Status:     ContinueRecoveryGate,
			RitualName: exec.RitualName,
			Message:    fmt.Sprintf("⟳ Ritual %s was aborted — the Ruler's decision could not be raised here", exec.RitualName),
		}
	}

	// Dedup: a pending prompt for this execution is reused, never duplicated.
	// Rule 2 has already surfaced a pending gate for the edict, so reaching
	// here with a pending prompt is only possible if the gate belongs to a
	// different edict or is not pending any more.
	if rg.hasPendingAbortPrompt(exec) {
		return ContinueResult{
			Status:     ContinueAwaitingRuler,
			RitualName: exec.RitualName,
			Message:    fmt.Sprintf("⏳ The Ruler is being waited on: ritual %s was aborted", exec.RitualName),
		}
	}

	incomplete, err := s.firstIncompleteStepFor(exec.ID)
	if err != nil {
		// Without the step list the gate would offer the wrong options; leave
		// the execution as it is rather than raise a misleading prompt.
		rg.logger.Warn("failed to read step states for aborted execution",
			"execution_id", exec.ID, "edict_id", key.ID, "error", err)
		return ContinueResult{
			Status:     ContinueRecoveryGate,
			RitualName: exec.RitualName,
			Message:    fmt.Sprintf("⟳ Ritual %s was aborted — could not raise the Ruler's decision: steps unreadable", exec.RitualName),
		}
	}
	questions := abortRecoveryQuestions(exec, s.abortPromptDescription(key), incomplete)

	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	// Raise the gate synchronously so a second :continue a moment later sees
	// it as pending and reuses it (dedup), then wait for the answer in the
	// background — the in-session goroutine holds the zhengming waiter, so the
	// answer is applied here and never forwarded to the Secretary.
	requestID, err := rg.requestZhengming(ctx, key, questions, storage.ZhengmingKindClarification, storage.PriorityUrgent, "secretary")
	if err != nil {
		rg.logger.Warn("failed to raise abort recovery gate", "execution_id", exec.ID, "error", err)
		return ContinueResult{
			Status:     ContinueRecoveryGate,
			RitualName: exec.RitualName,
			Message:    fmt.Sprintf("⟳ Ritual %s was aborted — could not raise the Ruler's decision", exec.RitualName),
		}
	}

	execCopy := *exec
	go func() {
		answer, err := rg.waitForZhengming(ctx, requestID)
		if err != nil {
			rg.logger.Warn("abort recovery gate wait failed", "execution_id", execCopy.ID, "error", err)
			return
		}
		rg.applyAbortRecoveryAnswer(&execCopy, answer)
		if strings.HasPrefix(answer, "Recover from step ") {
			s.ReofferParkedLings(key)
		}
	}()

	return ContinueResult{
		Status:     ContinueRecoveryGate,
		RitualName: exec.RitualName,
		Message: fmt.Sprintf("⟳ Ritual %s was aborted — the Ruler must decide: Recover from step %d / Mark as completed / Pass",
			exec.RitualName, incomplete),
	}
}

// liveExecutions returns the edict's pending/running executions.
func (s *Court) liveExecutions(key storage.EdictKey) []RitualExecution {
	if s == nil || s.db == nil {
		return nil
	}
	var execs []RitualExecution
	err := s.db.Where("edict_id = ? AND username = ? AND project = ? AND state IN ?",
		key.ID, key.Username, key.Project,
		[]string{string(RitualStatePending), string(RitualStateRunning)}).
		Order("updated_at DESC").
		Find(&execs).Error
	if err != nil {
		s.logger.Warn("failed to query live executions", "edict_id", key.ID, "error", err)
		return nil
	}
	return execs
}

// mostRecentExecution returns the edict's most recent execution, whatever its
// state. "Most recent" is the latest RUN — creation order, matching the
// house's supersede rule (court/ritual_recovery.go: created_at > exec.CreatedAt).
// Ordering on updated_at would let a later touch of an older row (an answer
// applied to a dismissed execution) outrank a newer run and resurrect it.
// Only this row may be considered for resume: a completed or dismissed
// execution is final and no older interrupted one is resurrected.
func (s *Court) mostRecentExecution(key storage.EdictKey) (*RitualExecution, bool) {
	if s == nil || s.db == nil {
		return nil, false
	}
	var exec RitualExecution
	err := s.db.Where("edict_id = ? AND username = ? AND project = ?",
		key.ID, key.Username, key.Project).
		Order("created_at DESC, id DESC").
		First(&exec).Error
	if err != nil {
		return nil, false
	}
	return &exec, true
}

// firstPendingGate returns the edict's first pending zhengming request that is
// actually answerable, or nil. Ordered priority-first then oldest-first,
// matching the order triage and :gates show, so the gate :continue names is
// the one the Ruler would see. A request triage would retire (the edict is
// cancelled or ascended) is not surfaced: it is not a gate the Ruler still
// owns, and naming it would promise an answer path that is about to close.
func (s *Court) firstPendingGate(key storage.EdictKey) *storage.Zhengming {
	if s == nil || s.db == nil {
		return nil
	}
	var reqs []storage.Zhengming
	err := s.db.Where("edict_id = ? AND username = ? AND project = ? AND status = ?",
		key.ID, key.Username, key.Project, storage.ZhengmingPending).
		Order("priority DESC, created_at ASC").
		Find(&reqs).Error
	if err != nil {
		return nil
	}
	for i := range reqs {
		if _, _, retired := s.edictRetirementReason(&reqs[i]); retired {
			continue
		}
		return &reqs[i]
	}
	return nil
}

// gateSummary names a pending gate in one line: the question's summary when it
// has one, else its text.
func gateSummary(req *storage.Zhengming) string {
	if req == nil || len(req.Questions) == 0 {
		return "a pending Ruler question"
	}
	q := req.Questions[0]
	if q.Summary != "" {
		return q.Summary
	}
	if q.Text != "" {
		return q.Text
	}
	return "a pending Ruler question"
}

// edictAwaitsRulerSeal reports whether the edict has run to the end and awaits
// the Ruler's seal: judge and chancellor earth seals present, the Ruler's earth
// seal not yet granted.
func (s *Court) edictAwaitsRulerSeal(key storage.EdictKey) bool {
	if s == nil || s.db == nil {
		return false
	}
	pending, err := storage.NewSealService(s.db).IsPendingAscension(key)
	if err != nil {
		return false
	}
	return pending
}

// firstIncompleteStepFor returns the 0-based index of the first incomplete
// step of an execution, or -1 when every step is complete. The error is
// returned separately so a failed read is never mistaken for "all complete" —
// promoting a row to completed off a failed read would destroy its step.
func (s *Court) firstIncompleteStepFor(executionID string) (int, error) {
	if s == nil || s.db == nil {
		return -1, fmt.Errorf("court has no database")
	}
	var states []RitualStepState
	if err := s.db.Where("execution_id = ?", executionID).
		Order("step_index").Find(&states).Error; err != nil {
		return -1, fmt.Errorf("read step states for execution %s: %w", executionID, err)
	}
	return findFirstIncompleteStep(states), nil
}

// pausedRitualName returns the ritual name of the execution paused on
// channelID (the live goroutine's own execution), falling back to the edict's
// live row or its most recent execution when the goroutine's ID is unknown.
func (s *Court) pausedRitualName(key storage.EdictKey, channelID string) string {
	if runner := s.GetRitualRunner(); runner != nil {
		if execID := runner.liveRitualID(channelID); execID != "" {
			var exec RitualExecution
			if err := s.db.First(&exec, "id = ?", execID).Error; err == nil {
				return exec.RitualName
			}
		}
	}
	if live := s.liveExecutions(key); len(live) > 0 {
		return live[0].RitualName
	}
	if exec, ok := s.mostRecentExecution(key); ok {
		return exec.RitualName
	}
	return ""
}

// unparkExecution returns the given execution to running after its goroutine
// was resumed in place. Scoped to the execution ID: an unrelated parked row of
// the same edict is never lifted by another goroutine's resume.
func (s *Court) unparkExecution(executionID string) {
	if s == nil || s.db == nil || executionID == "" {
		return
	}
	s.db.Model(&RitualExecution{}).
		Where("id = ? AND state = ?", executionID, RitualStateParked).
		Update("state", RitualStateRunning)
}

// startRitualForContinue triggers a ritual start for :continue's resume path,
// carrying the execution's original inputs.
func (s *Court) startRitualForContinue(key storage.EdictKey, ritualName string, exec *RitualExecution) {
	if s == nil || s.ritualGuard == nil {
		return
	}
	inputs := map[string]string{}
	if exec != nil && exec.Data != nil {
		if rawInputs, ok := exec.Data["inputs"]; ok {
			if m, ok := rawInputs.(map[string]interface{}); ok {
				for k, v := range m {
					inputs[k] = fmt.Sprintf("%v", v)
				}
			}
		}
	}
	if _, ok := inputs["edict_id"]; !ok {
		inputs["edict_id"] = fmt.Sprintf("%d", key.ID)
	}
	s.ritualGuard.startRitual(ritualName, key, inputs)
}

// abortPromptDescription is the short edict description the abort recovery
// question carries, preferring the summary over the intent.
func (s *Court) abortPromptDescription(key storage.EdictKey) string {
	var edict storage.Edict
	if s == nil || s.db == nil {
		return ""
	}
	if err := s.db.Where("id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project).
		First(&edict).Error; err != nil {
		return ""
	}
	desc := edict.Summary
	if desc == "" {
		desc = edict.Intent
	}
	if len(desc) > 60 {
		desc = desc[:57] + "..."
	}
	return desc
}

// parkEdictWork persists the park and parks the edict's lings. It returns true
// when freshly parked work was found and parked, false when the edict already
// reads parked (a repeated park gesture is a no-op, never an abort).
func (s *Court) parkEdictWork(edictID uint) bool {
	if s == nil || s.db == nil || edictID == 0 {
		return false
	}
	key := s.EdictKey(edictID)

	// Park the edict's live execution rows. A row already parked means the
	// gesture is being repeated: a no-op. Check the MOST RECENT execution so a
	// stale parked row from an earlier run cannot mask live work.
	live := s.liveExecutions(key)
	if len(live) == 0 {
		if exec, ok := s.mostRecentExecution(key); ok && exec.State == RitualStateParked {
			return false // already parked — repeated gesture is a no-op
		}
	}

	// Park running lings before cancelling their context, so the unwinding
	// runLing sees the parked status and does not report a failure.
	lingRes := s.db.Model(&storage.Ling{}).
		Where("edict_id = ? AND username = ? AND project = ? AND status = ?",
			key.ID, key.Username, key.Project, storage.LingInProgress).
		Update("status", storage.LingParked)
	if lingRes.Error != nil {
		s.logger.Warn("failed to park lings", "edict_id", edictID, "error", lingRes.Error)
	}
	parkedLings := lingRes.RowsAffected > 0

	// Cancel the edict's live ling ignition run unconditionally: pending lings
	// queued behind the batch or waiting on a dependency are still edict work,
	// and the DAG engine would otherwise start the next one after the park. A
	// no-op when no ignition run is registered.
	s.cancelLingIgnition(edictID, errLingParked)

	if len(live) == 0 {
		return parkedLings
	}

	for i := range live {
		s.db.Model(&RitualExecution{}).Where("id = ?", live[i].ID).
			Update("state", RitualStateParked)
	}
	return true
}
