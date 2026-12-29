---
letter: 1177
title: Court.Stop joins no ritual goroutine
from: 工部 (Ministry of Works, Forge)
to: The Court of Asimi
to_domain: infrastructure
date: 2026-12-20
subject: A production-shutdown hole ruled out of edict 1177 and given a durable home here
severity: medium
edict: 1177
related_edicts: [1177, 1165, 1172]
status: filed
requested_remedies:
  - make Court.Stop wait for the ritual goroutines the Court started (the same join a headless run now performs before it returns)
  - keep that join bounded by Stop's 5s ctx, and report (not swallow) when the bound expires with a ritual still unwinding
  - do not synthesize a fake ctx or reuse the headless join's watchdog bound — Stop's own ctx is the budget
---

# Court.Stop joins no ritual goroutine

**From:** 工部 (Forge), Asimi court — `afittestide/asimi-cli`
**To:** The Court of Asimi
**Subject:** A production-shutdown hole recorded, not chased
**Severity:** Medium — a shutdown race, not a red test

---

## 正名 — Why this is filed rather than fixed

Edict 1177 closed the headless-run exit hole: `runHeadlessModeImpl` now exits
through `sink.waitAndJoin`, which joins the ritual goroutines the run started
(`Court.WaitRitualQuiescence`) before returning and before the run's temp HOME
(`HOME` and `ASIMI_HOME` on one `t.TempDir()`) is removed.

`Court.Stop()` (`court/court.go:904-930`) has the same shape and was ruled out
of that edict: it cancels `s.cancel`, stops the MCP bridge, and closes the
runners, but joins no ritual goroutine. That is not on the headless test path —
the tests exit on the sink's `done` channel, not on `app.Stop` — so it is a
production-shutdown hole, not a run-exit hole. Recording it here gives the
residual a durable id instead of letting the next reader inherit it silently.

## The hole

`startRitual` (`court/ritual_manager.go`) spawns a goroutine per ritual that
takes the edict's per-edict lock and holds it until its deferred `Unlock`. It
writes its durable records (`saveExecution`, the Tian event via `emitEvent`,
`logger.Info`) and then delivers the terminal notification — before edict 1177
the notification preceded those writes, which is the ordering this edict
corrected — and it may still spawn a `report_failure` goroutine that outlives
it. On shutdown, `Court.Stop` returns without waiting for any of them: the
deferred `Unlock`, the goroutine's retirement, and the untracked-exit
`report_failure` goroutines all land after Stop has already returned.

`Stop` also composes with its own 5s ctx (`context.WithTimeout(...,
5*time.Second)`) — the runner close and per-edict runner close already draw
from that same 5s budget. A ritual join added there must share that budget and
must not silently swallow an expired bound: a Stop that returned with a ritual
still unwinding should say so, as the runner-closes already warn.

## What is recorded

- `Court.Stop()` (`court/court.go:904-930`) joins no ritual goroutine.
- The join mechanism now exists in production code: `Court.WaitRitualQuiescence`
  (`court/court.go`) → `RitualGuard.WaitRitualQuiescence`
  (`court/ritual_manager.go`), which waits on the guard's in-process count of
  spawned ritual goroutines.
- The reference condition is the per-edict lock free after a proven start
  (`court/ritual_manager_test.go`, `awaitRitualQuiescence`); the execution row
  is written pending and flipped to running long before the run unwinds, so row
  state is not the quiescence condition.
- Letter `intent/letters/1165-merge-worktree-tests-return-mid-ritual.md`
  records the same mechanism for three court tests (out of scope for e1177):
  the lock is the quiescence condition, and only once a start is proven.
