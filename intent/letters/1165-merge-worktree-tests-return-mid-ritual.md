---
letter: 1165
title: Three tests return while their ritual may still be unwinding
from: 工部 (Ministry of Works, Forge)
to: The Court of Asimi
to_domain: infrastructure
date: 2026-12-15
subject: A latent cleanup race recorded, not chased — all three tests are currently green
severity: low
edict: 1165
related_edicts: [1165, 1159]
status: filed
requested_remedies:
  - treat this as a latent residual, not a known-red test
  - give each of the three tests a start assertion followed by awaitRitualQuiescence before t.TempDir hands the DB back
  - do not extend court/ritual_manager_test.go's barrier to them without that prior start signal
  - correct ritual_manager.go:388-391, which claims "running or queued" while its body never reads queuedCount
---

# Three tests return while their ritual may still be unwinding

**From:** 工部 (Forge), Asimi court — `afittestide/asimi-cli`
**To:** The Court of Asimi
**Subject:** A latent cleanup race recorded, not chased
**Severity:** Low — nothing is red today

---

## 正名 — Why this is filed rather than fixed

Edict 1165 ended three dispatch sites that handed the database back to
`t.TempDir` while a ritual goroutine was still writing to it. Three further
sites in the same file carry the same shape but were out of that edict's scope:
no barrier is honest without a prior start assertion, and these tests span a
*published event* rather than a start, so closing them needs its own reasoning.
Filing them here gives the residual a durable id instead of letting the next
reader inherit it silently.

## What is recorded

Two merge-worktree tests:

- `TestMergeWorktreeTerminalFailureReportsMergedCleanup` (`court/ritual_manager_test.go:2529`)
  spawns the ritual at `:2569` and waits on a published event at `:2571-2576`,
  then returns — the run may still be unwinding.
- `TestMergeWorktreeSuccessPublishesNoFailureEvent` (`:2587`) does the same at
  `:2624` and `:2626-2632`.

And one webhook-payload test, the same family:

- `TestDispatchEvent_ForwardsWebhookPayloadToInputs` (`:2339`) dispatches at
  `:2375` and waits at `:2388-2392` on `len(infoMessages) >= 2 &&
  completedCount >= 2`, then returns at `:2403` with the run possibly still
  unwinding. The wait is *not* a completion proof: `completedCount++`
  (`:2367-2368`) is driven by `exec.Notify(…Status: "ritual_completed")` at
  `court/ritual.go:1501-1505`, which runs before the `EventRitualCompleted`
  insert at `:1508-1513` and after the completion save at `:1490`, so at least
  one DB write can still be in flight when the wait passes. Note also that this
  test starts two edict-0 rituals, the second of which queues — and
  `ritualRunningFor` does not consult `queuedCount`, so a barrier here must be
  placed with that limit in mind.

(The line numbers above are those of the commit that ships this letter, edict
1165's `fix: end three dispatch sites in two tests with a ritual-quiescence
barrier`.)

**All three are currently green. The risk is latent, not observed.** If any turns
red with `TempDir RemoveAll cleanup: ... directory not empty`, that is this
record — not a fresh defect, and not a behaviour regression.

## The mechanism, for whoever picks this up

`startRitual` spawns a goroutine (`court/ritual_manager.go:422`) that takes the
per-edict lock (`:426`) and holds it until its deferred `Unlock` (`:446`) when
the run unwinds. So `!rg.ritualRunningFor(edictID)` is an exact quiescence
condition — **once the start is proven**. The lock is not taken before
`DispatchEvent` returns, so a barrier placed without a prior start assertion
passes vacuously. `sqlDB.Close()` does not wait for in-flight queries either:
`database/sql` closes a connection only when it is returned to the pool, so
`t.TempDir`'s `RemoveAll` can race a ritual recreating `event_test.db-journal`
(`ENOTEMPTY`).

The remedy, when it is taken: assert the start (a published event that can only
follow the lock being held), then call `awaitRitualQuiescence`. Do not weaken it
to a row-state check — the execution row is inserted pending and flipped to
running long before the run unwinds.

## A second recorded residual: the doc that seeded the confusion

`court/ritual_manager.go:388-391` documents `ritualRunningFor` as reporting
"running **or queued**", but its body (`:392-407`) never reads `queuedCount` —
it consults the lock and the running-state rows only. `awaitRitualQuiescence`
deliberately does not inherit that overstatement, and says so in its own limits
paragraph. The production comment is still false, and it is the source of the
misconception that produced this whole bug class. Out of scope for a test-only
edict; it wants a one-line correction whenever `ritual_manager.go` is next
opened.
