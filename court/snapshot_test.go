package court

import (
	"testing"

	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTakeSnapshot_StaleZhengming pins e1087's A1 at the computation site:
// TakeSnapshot itself must mark a pending request Stale when it has neither a
// live waiter (dispatch map) nor a live pending/running ritual for its edict,
// and not-Stale when either signal is live. The :gates view prunes on Stale,
// so a regression here would re-surface orphans (or hide live gates) at the
// Ruler's screen.
func TestTakeSnapshot_StaleZhengming(t *testing.T) {
	s, db := newDisposalTestCourt(t)

	// 1. Orphan: no waiter, no live ritual for its edict.
	orphanEdict := insertTriageEdict(t, db, "orphan edict")
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "snap-orphan", EdictID: orphanEdict.ID,
		Questions: storage.ZhengmingQuestions{{Text: "nobody waits"}},
	})

	// 2. Live waiter: parked in the dispatch map, as WaitForZhengming does.
	waiterEdict := insertTriageEdict(t, db, "waiter edict")
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "snap-waiter", EdictID: waiterEdict.ID,
		Questions: storage.ZhengmingQuestions{{Text: "parked on"}},
	})
	s.zhengming.mu.Lock()
	s.zhengming.pending["snap-waiter"] = make(chan ZhengmingAnswer, 1)
	s.zhengming.mu.Unlock()
	t.Cleanup(func() {
		s.zhengming.mu.Lock()
		delete(s.zhengming.pending, "snap-waiter")
		s.zhengming.mu.Unlock()
	})

	// 3. Live ritual: no waiter, but the edict has a running ritual row.
	ritualEdict := insertTriageEdict(t, db, "ritual edict")
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "snap-ritual", EdictID: ritualEdict.ID,
		Questions: storage.ZhengmingQuestions{{Text: "ritual live"}},
	})
	require.NoError(t, db.Create(&RitualExecution{
		ID: "snap-live-rune", RitualName: "merge-worktree", EdictID: ritualEdict.ID,
		Username: ritualEdict.Username, Project: ritualEdict.Project,
		State: RitualStateRunning,
	}).Error)

	// 4. Stopped ritual: a stopped row is not a live signal — the request
	// is stale despite the row existing.
	stoppedEdict := insertTriageEdict(t, db, "stopped edict")
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "snap-stopped", EdictID: stoppedEdict.ID,
		Questions: storage.ZhengmingQuestions{{Text: "stopped ritual"}},
	})
	require.NoError(t, db.Create(&RitualExecution{
		ID: "snap-stopped-rune", RitualName: "merge-worktree", EdictID: stoppedEdict.ID,
		Username: stoppedEdict.Username, Project: stoppedEdict.Project,
		State: RitualStateStopped,
	}).Error)

	snap := s.TakeSnapshot()
	byID := make(map[string]ZhengmingEntry, len(snap.Zhengming))
	for _, z := range snap.Zhengming {
		byID[z.RequestID] = z
	}

	assert.True(t, byID["snap-orphan"].Stale,
		"a request with no waiter and no live ritual is an orphan and must be marked Stale")
	assert.False(t, byID["snap-waiter"].Stale,
		"a request with a live waiter in the dispatch map must not be marked Stale")
	assert.False(t, byID["snap-ritual"].Stale,
		"a request whose edict has a pending/running ritual must not be marked Stale")
	assert.True(t, byID["snap-stopped"].Stale,
		"a stopped ritual is not a live signal — the request must be marked Stale")

	// 5. Persisted intent-approval gate for a draft edict: even with no live
	// waiter and no running ritual execution, it must remain non-Stale.
	draftEdict := insertTriageEdict(t, db, "draft intent approval")
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "snap-intent-approval", EdictID: draftEdict.ID,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Full intent",
			Summary: "Approve intent",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	})
	snap2 := s.TakeSnapshot()
	byID2 := make(map[string]ZhengmingEntry, len(snap2.Zhengming))
	for _, z := range snap2.Zhengming {
		byID2[z.RequestID] = z
	}
	assert.False(t, byID2["snap-intent-approval"].Stale,
		"persisted intent-approval gate for a draft edict must not be marked Stale")

	// 6. Persisted intent-approval gate whose edict was cancelled must be Stale.
	cancelledEdict := insertTriageEdict(t, db, "cancelled intent approval")
	require.NoError(t, s.CancelEdict(cancelledEdict.ID))
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "snap-intent-cancelled", EdictID: cancelledEdict.ID,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Full intent",
			Summary: "Approve intent",
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}},
	})
	snap3 := s.TakeSnapshot()
	byID3 := make(map[string]ZhengmingEntry, len(snap3.Zhengming))
	for _, z := range snap3.Zhengming {
		byID3[z.RequestID] = z
	}
	assert.True(t, byID3["snap-intent-cancelled"].Stale,
		"persisted intent-approval gate for a cancelled edict must be marked Stale")
}
