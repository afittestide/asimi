package court

import (
	"context"
	"fmt"
	"strings"

	"github.com/afittestide/asimi/storage"
)

// findFirstIncompleteStep returns the 0-based index of the first incomplete step,
// or -1 if all steps are complete. A step is considered incomplete if:
//   - its Status is not "completed" (never executed or failed)
//   - it has a retry count > 0 (failed and retried)
//   - its message contains error patterns: "context canceled", "timeout", "aborted"
func findFirstIncompleteStep(stepStates []RitualStepState) int {
	for i, ss := range stepStates {
		if ss.Status != "completed" || ss.RetryCount > 0 {
			return i
		}
		if strings.Contains(ss.Message, "context canceled") ||
			strings.Contains(ss.Message, "timeout") ||
			strings.Contains(ss.Message, "aborted") {
			return i
		}
	}
	return -1
}

// recoveryResult captures the outcome of recovery detection and confirmation.
type recoveryResult struct {
	previousExecutionID string
	fromStep            int
}

// recoverFromPreviousExec checks for an aborted/paused ritual execution for the
// given edict and applies recovery state to the provided exec. Returns a
// recoveryResult when recovery was applied. An aborted/stopped/failed execution
// starts fresh: the startup scan already reported it and the Ruler resumes by
// re-enacting the ritual.
func (r *RitualRunner) recoverFromPreviousExec(ctx context.Context, ritualName string, key storage.EdictKey, def *RitualDef, exec *RitualExecution) (recoveryResult, error) {
	// Look up previous aborted/paused execution for this ritual
	var previousExec *RitualExecution
	if err := r.db.Where("edict_id = ? AND username = ? AND project = ? AND ritual_name = ? AND state IN (?, ?, ?, ?, ?)", key.ID, key.Username, key.Project, ritualName, RitualStateAborted, RitualStateStopped, RitualStateFailed, RitualStateRecovering, RitualStateDismissed).
		Order("updated_at DESC").
		First(&previousExec).Error; err != nil {
		// No previous execution found — start fresh
		return recoveryResult{}, nil
	}

	// Found previous execution — handle based on state
	r.logger.Info("found previous ritual execution",
		"ritual", ritualName,
		"edict_id", key.ID,
		"previous_execution_id", previousExec.ID,
		"state", previousExec.State)

	// If dismissed, user explicitly chose to skip — abort this invocation
	if previousExec.State == RitualStateDismissed {
		r.logger.Info("ritual dismissed by user, starting fresh",
			"ritual", ritualName,
			"previous_execution_id", previousExec.ID)
		return recoveryResult{}, nil
	}

	// If state is "recovering", user already approved — apply recovery data directly
	if previousExec.State == RitualStateRecovering {
		var stepStates []RitualStepState
		if err := r.db.Where("execution_id = ?", previousExec.ID).Order("step_index").Find(&stepStates).Error; err == nil {
			firstIncompleteStep := findFirstIncompleteStep(stepStates)

			// Mark the previous "recovering" execution as completed to prevent
			// zombie state, regardless of which step we resume from.
			previousExec.State = RitualStateCompleted
			r.db.Save(previousExec)

			if firstIncompleteStep > 0 && firstIncompleteStep < len(def.Steps) {
				r.logger.Info("resuming ritual from incomplete step",
					"ritual", ritualName,
					"from_step", firstIncompleteStep,
					"previous_execution_id", previousExec.ID)

				exec.RecoveryMode = true
				exec.PreviousExecutionID = previousExec.ID
				exec.CurrentStep = firstIncompleteStep
				exec.Data = previousExec.Data

				r.logger.Info("marked previous recovering execution as completed",
					"previous_execution_id", previousExec.ID)

				return recoveryResult{
					previousExecutionID: previousExec.ID,
					fromStep:            firstIncompleteStep,
				}, nil
			}

			// firstIncompleteStep == 0 (or -1): start fresh from step 0, but
			// the previous recovering execution was already marked completed above.
			r.logger.Info("previous recovering execution has no steps to preserve, starting fresh",
				"ritual", ritualName,
				"previous_execution_id", previousExec.ID)
		}
	}

	// For aborted/stopped/failed states: start fresh.
	return recoveryResult{}, nil
}

// supersedingCause reports whether a dead execution's abort no longer stands,
// returning a reason string that names the superseding cause. It is the single
// owner of that rule: a producer asks it before posting a notice line, so a
// line is never posted for an already-dead question. The abort is superseded
// when the work it described no longer stands as unfinished — either a later
// execution of the same edict and ritual completed, or the edict holds a live
// Ruler seal, or the edict was cancelled. A genuinely unresolved execution
// (none of the above) is not superseded.
//
// exec may be nil: the edict-level causes (seal, cancellation) are decidable
// from the edict alone, so an execution whose row has been pruned is still
// superseded when its edict has ascended.
func (rg *RitualGuard) supersedingCause(key storage.EdictKey, exec *RitualExecution) (string, bool) {
	var edict storage.Edict
	if err := rg.db.First(&edict, "id = ? AND username = ? AND project = ?",
		key.ID, key.Username, key.Project).Error; err != nil {
		return "", false
	}
	if edict.CancelledAt != nil {
		return "court: edict cancelled", true
	}

	var sealCount int64
	if err := rg.db.Model(&storage.Seal{}).
		Where("edict_id = ? AND username = ? AND project = ? AND minister_id = ? AND realm = ? AND stale_at IS NULL",
			key.ID, key.Username, key.Project, "ruler", "earth").
		Count(&sealCount).Error; err == nil && sealCount > 0 {
		return "court: edict sealed", true
	}

	if exec == nil {
		return "", false
	}

	// A later execution of the same edict and ritual that reached completed
	// supersedes the abort. Restricting to the same ritual name keeps a
	// different ritual's completion from silencing a notice that is still the
	// edict's freshest word on this ritual.
	var later RitualExecution
	err := rg.db.Where("edict_id = ? AND username = ? AND project = ? AND ritual_name = ? AND state = ? AND id != ? AND created_at > ?",
		exec.EdictID, exec.Username, exec.Project, exec.RitualName, RitualStateCompleted, exec.ID, exec.CreatedAt).
		Order("created_at DESC").
		First(&later).Error
	if err == nil {
		return fmt.Sprintf("court: superseded by execution %s", later.ID), true
	}

	return "", false
}

// reconcileAbortedRituals is the startup scan over dead ritual executions. It
// writes the two deterministic facts the startup code holds and reports the
// rest:
//
//  1. Auto-complete: an aborted/stopped/failed/recovering/dismissed execution
//     whose edict is sealed or cancelled moves to completed. Its chain is
//     over, so it is neither a task nor news.
//  2. Report: every remaining execution (not sealed/cancelled, not superseded
//     per supersedingCause, not a recorded dismissed/recovering decision) is
//     posted to the notice sink as one line. A notice blocks nothing; it names
//     the abnormal state for the secretary's next turn.
//
// It runs synchronously before the event loop: nothing in this scan can block
// on a human answer.
func (rg *RitualGuard) reconcileAbortedRituals(ctx context.Context) {
	if rg.db == nil {
		rg.logger.Debug("no db available, skipping aborted ritual reconciliation")
		return
	}

	// Query aborted/stopped/failed rituals, excluding edict_id=0
	var abortedExecs []RitualExecution
	err := rg.db.Where("edict_id != 0 AND username = ? AND project = ? AND state IN (?, ?, ?, ?, ?)",
		rg.Username(), rg.Project(), RitualStateAborted, RitualStateStopped, RitualStateFailed, RitualStateRecovering, RitualStateDismissed).
		Order("updated_at DESC").
		Find(&abortedExecs).Error
	if err != nil {
		rg.logger.Warn("failed to query aborted rituals", "error", err)
		return
	}

	if len(abortedExecs) == 0 {
		rg.logger.Debug("no aborted rituals found")
		return
	}

	for i := range abortedExecs {
		select {
		case <-ctx.Done():
			return
		default:
		}

		exec := &abortedExecs[i]
		var edict storage.Edict
		if err := rg.db.First(&edict, "id = ? AND username = ? AND project = ?", exec.EdictID, exec.Username, exec.Project).Error; err != nil {
			rg.logger.Warn("failed to find edict for aborted ritual", "edict_id", exec.EdictID, "error", err)
			continue
		}

		// Auto-complete pass: an aborted ritual for a sealed/cancelled edict
		// needs no report — the chain it belonged to is over.
		var sealCount int64
		rg.db.Model(&storage.Seal{}).Where("edict_id = ? AND username = ? AND project = ? AND minister_id = 'ruler' AND realm = 'earth' AND stale_at IS NULL", exec.EdictID, exec.Username, exec.Project).Count(&sealCount)
		if sealCount > 0 || edict.CancelledAt != nil {
			exec.State = RitualStateCompleted
			rg.db.Save(exec)
			rg.logger.Info("auto-completed aborted ritual for sealed/cancelled edict",
				"execution_id", exec.ID,
				"edict_id", exec.EdictID)
			continue
		}

		// dismissed and recovering rows are Court decisions already recorded
		// (the read branches in recoverFromPreviousExec honour them); they are
		// not abnormal state to report.
		if exec.State == RitualStateDismissed || exec.State == RitualStateRecovering {
			continue
		}

		// A superseded abort no longer stands: posting a line for it would
		// report a question the Court has already answered.
		if reason, superseded := rg.supersedingCause(exec.EdictKey(), exec); superseded {
			rg.logger.Info("skipping notice for superseded execution",
				"execution_id", exec.ID,
				"edict_id", exec.EdictID,
				"reason", reason)
			continue
		}

		var stepStates []RitualStepState
		rg.db.Where("execution_id = ?", exec.ID).Order("step_index").Find(&stepStates)
		incompleteStep := findFirstIncompleteStep(stepStates)

		line := fmt.Sprintf("- e%d %s aborted at step %d (exec %s)",
			exec.EdictID, exec.RitualName, incompleteStep, exec.ID)
		if incompleteStep < 0 {
			line = fmt.Sprintf("- e%d %s aborted (exec %s)",
				exec.EdictID, exec.RitualName, exec.ID)
		}
		rg.notices.addScopedNotice("exec:"+exec.ID, ritualNoticeScope(exec.EdictID, exec.RitualName), line)
	}
}
