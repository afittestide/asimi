package court

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/afittestide/asimi/internal"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/internal/worktree"
	"github.com/afittestide/asimi/storage"
)

// RitualGuardPrompt defines the Ritual Guard's identity
const RitualGuardPrompt = `禁军，Jìnjūn. You are commanding ritual execution and event handling

You subscribe to events and trigger subscribers: rituals and ministers.

If you fail, the court enters flatline—detectable by overdue rituals. Your authority is time; your weapon is punctuality.

CRITICAL RULES:
- Process events in order, never skip
- Save checkpoints for crash recovery
- Detect flatlines (no events processed for 5 minutes)
- Escalate urgent Zhengming that times out
- Move failed events to DLQ after retries`

// defaultFlatlineAge is how stale a running execution's updated_at may be
// before the sweep considers reaping it. It is the *timeout* half of the
// liveness margin: the heartbeat interval (defaultStepHeartbeat, ritual.go) is
// the other half.
//
// The ratio between the two is the point of this constant. It used to be 10x
// (30s beating, 5m window), which a starved scheduler can close: the burst
// behind edict 1025 ran four concurrent Go forgings on a 4-core host (load
// 7.54, every TUI frame 3.6-3.9s), and a live goroutine missed ~10 consecutive
// beats in ~5m18s, so the reaper declared a working ritual dead. 30m against
// 30s is a 60x margin — it absorbs the ~100x scheduling slowdown that was
// observed for far longer than the starvation bursts last. See also the
// sweep's re-read rule, which catches a starved beat even inside the window.
//
// A genuinely hung goroutine is still reaped (60x is bounded, not infinite),
// and the idle-step timer plus the held-lock liveness guard handle the
// hung-but-young and hung-but-locked cases respectively.
const defaultFlatlineAge = 30 * time.Minute

// staleScanInterval is the period of the stale-ritual sweep in Run. It is a
// named constant because the reap decision depends on it: a row stale by more
// than one full interval beyond flatlineAge was necessarily already stale at
// the previous sweep, so it is unambiguous and needs no second observation.
const staleScanInterval = 2 * time.Minute

// staleSweepSeen tracks a running execution's staleness across consecutive
// sweeps. flatlineAge alone cannot be re-read atomically with the reap, so a
// single snapshot can be an unlucky tick; a row that is only *just* past the
// window (stale by less than flatlineAge+staleScanInterval) must read stale
// again on the next sweep before it is reaped, and a heartbeat landing in the
// gap clears the count. Rows stale beyond that band were stale at the previous
// sweep too and are reaped on one observation.
//
// It is deliberately in-memory: losing it on restart only ever *delays* a reap
// (the row re-earns its confirmation), never causes one.
type staleSweepSeen struct {
	mu sync.Mutex
	// seen[executionID] is the ordinal of the most recent sweep in which the
	// row read stale. An entry is deleted when the row is reaped or spared.
	seen map[string]uint64
	// sweep is the monotonic ordinal of the current sweep pass.
	sweep uint64
}

// EventNotificationMsg notifies the UI of significant Court events
type EventNotificationMsg struct {
	ChannelID string                 `msgpack:"channel_id,omitempty"`
	EventType storage.CourtEvent     `msgpack:"event_type"`
	EdictKey  storage.EdictKey       `msgpack:"edict_key"`
	Message   string                 `msgpack:"message,omitempty"`
	Payload   map[string]interface{} `msgpack:"payload,omitempty"`
}

// RitualGuard processes events and owns ritual/event infrastructure
type RitualGuard struct {
	*MinisterBase  // embedded base for database access and session creation
	ritualRegistry *RitualRegistry
	ritualRunner   *RitualRunner
	eventRegistry  *EventRegistry
	eventCh        chan Event
	// ritualMu guards ritualLocks/queuedCount, the per-edict mutexes that
	// serialize rituals of the same edict without blocking different edicts.
	ritualMu    sync.Mutex
	ritualLocks map[uint]*sync.Mutex
	queuedCount atomic.Int32 // number of rituals waiting for any per-edict lock
	// liveMu guards liveRituals/liveDone: the number of ritual goroutines
	// startRitual spawned that have not yet returned, and a channel closed
	// when that count reaches zero — the join WaitRitualQuiescence waits on
	// (edict 1177).
	liveMu      sync.Mutex
	liveRituals int
	liveDone    chan struct{}
	// blessedMu guards blessedLocks, the repo-scoped leases that serialize
	// rituals mutating the repository root (see blessedBranchLock).
	blessedMu      sync.Mutex
	blessedLocks   map[string]*sync.Mutex
	blessedWaiters atomic.Int32 // number of rituals waiting for a blessed-branch lease
	maxRetries     int
	batchSize      int
	flatlineAge    time.Duration
	// staleSweep tracks consecutive stale observations so a single unlucky
	// snapshot cannot reap a live ritual (see staleSweepSeen).
	staleSweep staleSweepSeen
	// Dependency injection (replaces *Court back-reference)
	getMinister  func(id string) Minister
	streamingCtx func(string) context.Context
	// cancelRitual cancels a ritual's streaming context, attaching cause so the
	// unwinding goroutine can report why it was cancelled.
	cancelRitual func(channelID string, cause error)
	version      string // Application version for health checks

	// flatlineRunners, injected by the Court, stops and removes idle per-edict
	// containers next to the stale-ritual scan.
	flatlineRunners func(context.Context)

	// Zhengming functions injected by Court
	deliverZhengming func(answer ZhengmingAnswer) bool

	// notices is the raise-time abnormal-state sink. Producers post here when
	// they learn of an abnormality; the secretary's per-turn hook reads it.
	notices *noticeSink
}

// RitualGuardOpts configures a new RitualGuard.
type RitualGuardOpts struct {
	Base             *MinisterBase
	Runner           runners.Runner
	GetMinister      func(id string) Minister
	OnRunnerUpgrade  func(runners.Runner) // propagates runner changes back to court
	StreamingCtx     func(string) context.Context
	CancelRitual     func(channelID string, cause error) // cancels a ritual's streaming context
	Version          string                              // Application version for health checks
	WaitForZhengming func(ctx context.Context, requestID string) (string, error)
	RequestZhengming func(ctx context.Context, key storage.EdictKey, questions storage.ZhengmingQuestions, kind storage.ZhengmingKind, priority storage.ZhengmingPriority, callerMinisterID string) (string, error)
	DeliverZhengming func(answer ZhengmingAnswer) bool
	// UpdateDraftIntent persists an intent the Ruler edited in $EDITOR during
	// the intent-consent gate. Backed by Court.UpdateDraftEdict, which refuses
	// a non-draft target and invalidates the seals earned against the old text
	// (R2, e1146).
	UpdateDraftIntent func(key storage.EdictKey, intent string) error
	// FlatlineRunners stops and removes idle per-edict containers. Injected by
	// the Court; piggybacks the existing stale-ritual ticker.
	FlatlineRunners func(context.Context)
}

// NewRitualGuard creates a new Ritual Guard that owns all ritual/event infrastructure.
func NewRitualGuard(opts RitualGuardOpts) *RitualGuard {
	opts.Base.ministerID = "ritual_guard"
	registry := NewRitualRegistry()
	eventRegistry := NewEventRegistry()
	eventCh := make(chan Event, 256)

	rg := &RitualGuard{
		MinisterBase:     opts.Base,
		ritualRegistry:   registry,
		eventRegistry:    eventRegistry,
		eventCh:          eventCh,
		ritualLocks:      make(map[uint]*sync.Mutex),
		blessedLocks:     make(map[string]*sync.Mutex),
		maxRetries:       3,
		batchSize:        100,
		flatlineAge:      defaultFlatlineAge,
		getMinister:      opts.GetMinister,
		streamingCtx:     opts.StreamingCtx,
		cancelRitual:     opts.CancelRitual,
		version:          opts.Version,
		deliverZhengming: opts.DeliverZhengming,
		notices:          newNoticeSink(),
		flatlineRunners:  opts.FlatlineRunners,
	}

	// Create ritual runner with injected functions
	rg.ritualRunner = NewRitualRunner(
		registry,
		opts.GetMinister,
		rg.PublishEvent,
		opts.Base.db,
		opts.Runner,
		opts.Base.logger,
		opts.Base.repoInfo,
	)
	rg.ritualRunner.onRunnerUpgrade = opts.OnRunnerUpgrade
	rg.ritualRunner.waitZhengming = opts.WaitForZhengming
	rg.ritualRunner.requestZhengming = opts.RequestZhengming
	rg.ritualRunner.updateDraftIntent = opts.UpdateDraftIntent

	return rg
}

// ID returns the minister identifier (not technically a minister)
func (rg *RitualGuard) ID() string {
	return "ritual_guard"
}

// SystemPrompt returns the RitualGuard's system prompt template.
func (rg *RitualGuard) SystemPrompt() string {
	return RitualGuardPrompt
}

// Tools returns the RitualGuard's LLM tools for interactive sessions
// RitualGuard doesn't have LLM tools - it's an event processor, not an agent
func (rg *RitualGuard) Tools() []Tool {
	return []Tool{}
}

// Tasks returns a no-op channel (RitualGuard doesn't receive tasks)
func (rg *RitualGuard) Tasks() chan<- *Task {
	return make(chan *Task)
}

// --- Event lifecycle ---

// MatchingRituals returns the names of rituals whose triggers match eventType and payload.
func (rg *RitualGuard) MatchingRituals(eventType storage.CourtEvent, payload storage.JSON) []string {
	if rg == nil || rg.ritualRegistry == nil {
		return nil
	}
	rituals := rg.ritualRegistry.GetByEventAndPayload(string(eventType), payload)
	names := make([]string, 0, len(rituals))
	for _, r := range rituals {
		names = append(names, r.Name)
	}
	return names
}

// PublishEvent persists an event to the DB and sends it to the event channel.
//
// Publishing never fails: a nil dependency degrades to a logged no-op rather
// than a panic. Bare guards (nil db, nil eventCh, nil logger) occur in tests
// and during partial construction, and a failure event such as
// EventWorktreeMergeFailed must not take the process down on its way out.
func (rg *RitualGuard) PublishEvent(key storage.EdictKey, eventType storage.CourtEvent, payload storage.JSON) uint {
	if rg == nil {
		return key.ID
	}
	if rg.db != nil {
		dbEvent := storage.TianEvent{
			EdictID:   key.ID,
			Username:  key.Username,
			Project:   key.Project,
			EventType: eventType,
			Payload:   payload,
		}
		if err := rg.db.Create(&dbEvent).Error; err != nil && rg.logger != nil {
			rg.logger.Error("failed to persist event", "type", eventType, "error", err)
		}
	}
	select {
	case rg.eventCh <- Event{Type: eventType, EdictKey: key, Payload: map[string]interface{}(payload)}:
	default:
		// A nil eventCh is never sendable, so this branch also covers the
		// not-yet-wired guard; only log when a logger was supplied.
		if rg.logger != nil {
			rg.logger.Warn("event channel full, persisted to DB only", "type", eventType)
		}
	}
	return key.ID
}

// ritualChannelID returns the streaming channel ID for a ritual's edict.
// All edicts use the "e<N>" convention matching commit message suffixes,
// including edict 1 (court infrastructure), which uses "e1". An unattributable
// edict names nothing, so its channel is named rather than numbered — a bare
// e4294967295 would masquerade as a real edict.
func ritualChannelID(edictID uint) string {
	if edictID == storage.EdictIDUnattributable {
		return storage.EdictIDLabel(edictID)
	}
	return fmt.Sprintf("e%d", edictID)
}

// isRitualChannelID reports whether channelID is a per-edict ritual channel
// ("e<digits>"). Mirrors the TUI's isRitualChannel so the Court can refuse to
// mint interactive sessions for ritual channels.
func isRitualChannelID(channelID string) bool {
	if len(channelID) < 2 || channelID[0] != 'e' {
		return false
	}
	_, err := strconv.ParseUint(channelID[1:], 10, 64)
	return err == nil
}

// edictRitualLock returns the mutex that serializes rituals of edictID.
// Different edicts get different locks, so their rituals run concurrently while
// rituals of the same edict stay ordered. System rituals (edict 1) keep their
// own key, like every other edict.
//
// Lock ordering (durable rule): a ritual takes its edict lock FIRST and the
// blessed-branch lock (blessedBranchLock) SECOND — never the reverse. Today
// only merge-worktree takes the blessed-branch lock, so no cycle exists;
// recording the order keeps a future opt-in ritual from creating one.
// sync.Mutex is not reentrant, so a ritual acquires each exactly once per run.
func (rg *RitualGuard) edictRitualLock(edictID uint) *sync.Mutex {
	rg.ritualMu.Lock()
	defer rg.ritualMu.Unlock()
	if rg.ritualLocks == nil {
		rg.ritualLocks = make(map[uint]*sync.Mutex)
	}
	l, ok := rg.ritualLocks[edictID]
	if !ok {
		l = &sync.Mutex{}
		rg.ritualLocks[edictID] = l
	}
	return l
}

// systemRootSentinel keys the blessed-branch lock for an empty ProjectRoot. It
// is not a valid absolute path, so a system/no-git ritual can never contend
// with a real repository's lease.
const systemRootSentinel = "<system>"

// blessedBranchLock returns the lease that serializes rituals mutating the
// repository root (the blessed branch: its index, HEAD and worktree registry).
// Keyed by ProjectRoot, because that is the resource that actually races — two
// edicts merging into one repo share an index and a HEAD. Process-local, like
// edictRitualLock: a process-local lock cannot go stale, and the
// cross-restart ownership gap is e1012's, not this lease's.
//
// An empty root does not create a shared entry: it gets a sentinel key so a
// system/no-git ritual never contends with a real repo.
//
// Lock ordering (durable rule): see edictRitualLock — edict lock first,
// blessed-branch lock second, never the reverse.
func (rg *RitualGuard) blessedBranchLock(root string) *sync.Mutex {
	key := root
	if key == "" {
		key = systemRootSentinel
	}
	rg.blessedMu.Lock()
	defer rg.blessedMu.Unlock()
	if rg.blessedLocks == nil {
		rg.blessedLocks = make(map[string]*sync.Mutex)
	}
	l, ok := rg.blessedLocks[key]
	if !ok {
		l = &sync.Mutex{}
		rg.blessedLocks[key] = l
	}
	return l
}

// ritualRunningFor reports whether edictID has a ritual running: one holding
// the per-edict in-memory lock, or a ritual row in the running state (so a
// just-starting ritual loaded from recovery is also seen). It does NOT report
// a queued ritual — queuedCount is not consulted here, so a ritual waiting for
// the per-edict lock is invisible to this predicate. Used by the flatline
// sweep to never kill a busy edict's container.
func (rg *RitualGuard) ritualRunningFor(edictID uint) bool {
	if l := rg.edictRitualLock(edictID); !l.TryLock() {
		return true
	} else {
		l.Unlock()
	}
	if rg.db == nil {
		return false
	}
	var count int64
	if err := rg.db.Model(&RitualExecution{}).
		Where("edict_id = ? AND state = ? AND username = ? AND project = ?",
			edictID, RitualStateRunning, rg.Username(), rg.Project()).
		Count(&count).Error; err != nil {
		return false
	}
	return count > 0
}

// liveRitualGoroutines counts ritual goroutines spawned by startRitual that
// have not yet fully returned, across the whole process. Zero after a headless
// run is the quiescence observable edict 1177 asserts on.
var liveRitualGoroutines atomic.Int64

// Test seams (edict 1177) let a test force a ritual goroutine to stay live
// after it delivered its terminal notification, and observe the run starting
// to join it. Both are unset (nil) in production.
var (
	ritualUnwindHookForTest   atomic.Pointer[func()]
	ritualJoinWaitHookForTest atomic.Pointer[func()]
)

// SetRitualQuiescenceTestHooks installs the two test seams edict 1177 uses to
// prove a headless run joins the ritual goroutines it started. onUnwind runs
// inside a ritual goroutine while it still holds its per-edict lock, after its
// terminal notification is delivered and before the goroutine returns; it is
// where a test parks the goroutine on a gate. onJoinWait runs when a caller is
// about to block in WaitRitualQuiescence, so a test can open the gate once the
// run has actually started joining. Passing nil clears a hook.
func SetRitualQuiescenceTestHooks(onUnwind, onJoinWait func()) {
	if onUnwind == nil {
		ritualUnwindHookForTest.Store(nil)
	} else {
		ritualUnwindHookForTest.Store(&onUnwind)
	}
	if onJoinWait == nil {
		ritualJoinWaitHookForTest.Store(nil)
	} else {
		ritualJoinWaitHookForTest.Store(&onJoinWait)
	}
}

// LiveRitualGoroutines reports how many ritual goroutines spawned in this
// process have not yet returned.
func LiveRitualGoroutines() int { return int(liveRitualGoroutines.Load()) }

// ritualGoroutineDone retires one spawned ritual goroutine and wakes anyone
// waiting for quiescence when the last one exits.
func (rg *RitualGuard) ritualGoroutineDone() {
	liveRitualGoroutines.Add(-1)
	rg.liveMu.Lock()
	rg.liveRituals--
	if rg.liveRituals == 0 && rg.liveDone != nil {
		close(rg.liveDone)
		rg.liveDone = nil
	}
	rg.liveMu.Unlock()
}

// WaitRitualQuiescence blocks until no ritual goroutine started by this guard
// is still running, or ctx is done. A ritual goroutine is counted from before
// it is spawned until it has fully returned — its per-edict lock released and
// its last durable write done — so nil means the guard's ritual work has
// completely unwound (edict 1177). The lock, not the execution row, is the
// quiescence condition: the row is written pending and flipped to running long
// before the run unwinds.
func (rg *RitualGuard) WaitRitualQuiescence(ctx context.Context) error {
	if rg == nil {
		return nil
	}
	for {
		rg.liveMu.Lock()
		if rg.liveRituals == 0 {
			rg.liveMu.Unlock()
			return rg.waitRunnerGoroutines(ctx)
		}
		if rg.liveDone == nil {
			rg.liveDone = make(chan struct{})
		}
		done := rg.liveDone
		rg.liveMu.Unlock()
		if h := ritualJoinWaitHookForTest.Load(); h != nil {
			(*h)()
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// waitRunnerGoroutines joins the goroutines the ritual runner spawns outside
// startRitual (report_failure), bounded by ctx: a failed ritual's report
// writes into the same HOME the run is about to hand back (edict 1177).
//
// The waiter goroutine is not joined on the ctx-expiry branch: it is bounded
// by the goroutines it waits on (it returns as soon as spawnedWG drops to
// zero), so it lingers only when those runner goroutines are themselves
// wedged. That is a bounded leak on the timeout path, not an unbounded one.
func (rg *RitualGuard) waitRunnerGoroutines(ctx context.Context) error {
	if rg.ritualRunner == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		rg.ritualRunner.spawnedWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// startRitual starts and runs a ritual using the edict's own streaming context.
// It runs in a goroutine so ritual execution (including blocking waits for
// zhengming during recovery) cannot stall the event loop. Rituals of the same
// edict are serialized via that edict's lock; different edicts run concurrently.
//
// The goroutine is counted before it is spawned and decremented when it
// returns (liveRituals), so a caller can join on it with WaitRitualQuiescence
// even if the goroutine has not yet reached the per-edict lock (edict 1177).
func (rg *RitualGuard) startRitual(ritualName string, key storage.EdictKey, inputs map[string]string) {
	if key.ID == storage.EdictIDUnattributable {
		// One early return so no future caller — live dispatch included — can
		// mint a phantom ritual on an unattributable event.
		rg.logger.Warn("refusing ritual for unattributable edict", "ritual", ritualName)
		return
	}
	rg.liveMu.Lock()
	rg.liveRituals++
	rg.liveMu.Unlock()
	liveRitualGoroutines.Add(1)
	go func() {
		// LIFO defers: the unwind hook (if any) runs while the per-edict lock
		// is still held, then the lock is released, then the goroutine is
		// retired — so a zero count implies the lock is free and the run has
		// fully unwound.
		defer rg.ritualGoroutineDone()
		lock := rg.edictRitualLock(key.ID)
		// Acquire the lock. If held, another ritual of this edict is live, so
		// this one queues behind it — no stale sweep here (see below).
		if !lock.TryLock() {
			queueLen := int(rg.queuedCount.Add(1))
			rg.notify(RitualStepMsg{
				ChannelID:  ritualChannelID(key.ID),
				RitualName: ritualName,
				EdictID:    key.ID,
				Status:     "queued",
				Message:    fmt.Sprintf("Ritual %s queued — waiting for another ritual to finish", ritualName),
				QueueLen:   queueLen,
			})
			// Deliberately no stale sweep here. The per-edict lock is
			// process-local, so a failed TryLock proves the holder is a live
			// in-process goroutine — a sweep from the queue path could only
			// ever abort a live ritual (this is the e1003 bug: a healthy,
			// long-running `go test` was reaped at the 5m mark). Genuine
			// staleness is covered by the ticker-path sweep in Run, which is
			// gated on the same lock being free.
			lock.Lock()
			rg.queuedCount.Add(-1)
		}
		defer lock.Unlock()
		defer func() {
			if h := ritualUnwindHookForTest.Load(); h != nil {
				(*h)()
			}
		}()
		channelID := ritualChannelID(key.ID)
		ctx := rg.streamingCtx(channelID)
		exec, err := rg.ritualRunner.Start(ctx, ritualName, key, inputs, rg.notify)
		if err != nil {
			rg.logger.Warn("failed to start ritual", "ritual", ritualName, "error", err)
			if rg.notify != nil {
				rg.notify(RitualStepMsg{
					ChannelID:  ritualChannelID(key.ID),
					EdictID:    key.ID,
					RitualName: ritualName,
					Status:     "ritual_failed",
					Message:    err.Error(),
				})
			}
			return
		}
		if err := rg.ritualRunner.Run(ctx, exec); err != nil {
			if isRulerInterrupt(err, ctx) {
				// The ruler aborted: StreamInterruptedMsg already surfaces as
				// 🛑 ABORTED in the TUI. No duplicate ritual_failed notification.
				rg.logger.Info("ritual cancelled by ruler", "ritual", ritualName)
				return
			}
			if cause := contextCause(err, ctx); isCourtAbortCause(cause) {
				// A flatline reap or edict-state abort already recorded its own
				// ritual_aborted event; logging the honest reason is enough here.
				rg.logger.Info("ritual aborted", "ritual", ritualName, "reason", cause.Error())
				return
			}
			rg.logger.Warn("ritual failed", "ritual", ritualName, "error", err)
			// A merge-worktree ritual that exhausts the forge's retries leaves
			// the edict sealed while its work never landed (or landed but its
			// worktree could not be cleaned up). Publish the failure only here
			// — on terminal failure — so an eventually-resolved conflict inside
			// the ritual does not flash a scary warning. `merged` distinguishes
			// the two cases so a reader never sees "not merged" for a merge
			// that succeeded.
			if ritualName == mergeWorktreeRitual {
				merged, _ := exec.Data["merge_landed"].(bool)
				rg.PublishEvent(key, storage.EventWorktreeMergeFailed, storage.JSON{
					"minister_id": "ruler",
					"reason":      describeFailure(err, ctx),
					"worktree":    worktree.RelPath(key.ID),
					"branch":      worktree.Branch(key.ID),
					"merged":      merged,
				})
			}
			// Run is the single owner of terminal Tian events AND of the
			// terminal ritual_failed notification — it notifies on every
			// path that emits EventRitualFailed (step failure, background
			// given failure, def-not-found), marking exec so a second line
			// is never sent. Only notify here when Run errored before its
			// own notification could go out (e1060's duplicate shrimp).
			if !exec.failureNotified {
				rg.notify(RitualStepMsg{
					ChannelID:   ritualChannelID(key.ID),
					RitualName:  ritualName,
					ExecutionID: exec.ID,
					EdictID:     key.ID,
					Status:      "ritual_failed",
					Message:     describeFailure(err, ctx),
				})
			}
		}
	}()
}

// abortStaleRitualsIfLocked — "IfLocked" reads as the guard, not the trigger:
// it aborts a stale row only if its edict's lock is free (no live holder). The
// per-edict lock is held by startRitual for the whole of RitualRunner.Run —
// given, act, then, fork items and any zhengming pause included — so a lock
// that cannot be taken proves a live goroutine is working, regardless of how
// stale its timestamp looks. Only edicts whose lock is free are candidates:
// there the row is genuinely orphaned (the goroutine died mid-run) or hung.
// That is the liveness guard which keeps the sweep from ever killing live work;
// the heartbeat (touchExecution) covers the complementary case, a live holder
// whose timestamp would otherwise age past the window.
//
// Two guards make a *pair* the unit of evidence, not a single snapshot:
//
//  1. The age query is the primary signal. A row younger than flatlineAge is
//     never touched, whatever the lock says — the lock check only ever narrows
//     what is reaped, never widens it. (The old direction, where a free lock
//     let a fresh row be reaped, is the e1025 live-reap bug.)
//  2. A row that is only *just* stale — past flatlineAge by less than one
//     sweep interval — must read stale again on the *next* sweep before it is
//     reaped (staleSweepSeen). The gap between two sweeps is a full ticker
//     period, so a live heartbeat has ample time to land in it and reset the
//     row; a single unlucky snapshot — the host starving the goroutine for
//     exactly the moment we look — cannot condemn it. A row stale by more
//     than flatlineAge+staleScanInterval was already stale at the previous
//     sweep, so it is unambiguous and is reaped on one observation (this is
//     what keeps genuinely hung rows reapable, and the existing sweep tests
//     passing).
//
// Before reaping we also re-read updated_at inside the decision, so the reap
// is based on the row as it is now, not as it was when the candidate list was
// fetched. A beat that landed while this sweep was iterating rescues the row
// even on a second stale observation.
//
// Lock and re-read are evaluated together for the row, and that is the race
// the old code ate: "lock free" was true only at the instant of the call, so
// a ritual that had just released (or not yet taken) the lock and was still
// heartbeating got reaped. Age is now the authority; the lock only spares.
//
// It is NOT called from the queue path in startRitual, where a failed TryLock
// already proves the holder is alive and a sweep would be pure risk. The ticker
// path (Run) is the right caller: it holds no lock, so the check is meaningful.
//
// Residual case: a goroutine wedged while still holding its lock is not
// reapable from here, by design — DB surgery cannot tell it from a working
// ritual, and aborting it would reprise the e1003 bug. Such a goroutine is
// left to its streaming context's cancellation; the heartbeat, not this sweep,
// is what keeps an actively-working ritual safe.
func (rg *RitualGuard) abortStaleRitualsIfLocked() {
	if rg.db == nil {
		return
	}

	now := time.Now()
	cutoff := now.Add(-rg.flatlineAge)

	staleSweep := rg.staleSweep.begin()

	var staleRituals []RitualExecution
	if err := rg.db.Where("state = ? AND username = ? AND project = ? AND updated_at < ?", RitualStateRunning, rg.Username(), rg.Project(), cutoff).
		Find(&staleRituals).Error; err != nil {
		rg.logger.Warn("failed to query stale rituals", "error", err)
		return
	}

	for i := range staleRituals {
		ritual := &staleRituals[i]

		// Age is the primary signal and the lock only ever narrows the reap.
		// A row that read fresh on this re-read has just heartbeated: spare it.
		fresh, age := rg.executionIsFresh(ritual.ID, cutoff)
		if fresh {
			rg.staleSweep.clear(ritual.ID)
			continue
		}

		// Ambiguous band: the row is stale, but not by more than one sweep
		// interval. Require a second consecutive stale observation, so a
		// heartbeat landing between the two sweeps saves the row and a single
		// starved snapshot cannot condemn it.
		if age < rg.flatlineAge+staleScanInterval && !rg.staleSweep.observeStale(staleSweep, ritual.ID) {
			rg.logger.Debug("stale-ritual sweep: awaiting second stale observation",
				"execution_id", ritual.ID,
				"ritual", ritual.RitualName,
				"edict_id", ritual.EdictID,
				"age", age)
			continue
		}

		// Liveness guard: a held edict lock means a live goroutine owns this
		// edict. Never reap it, however old its timestamp.
		if !rg.edictLockFree(ritual.EdictID) {
			rg.staleSweep.clear(ritual.ID)
			rg.logger.Debug("skipping stale-ritual sweep: edict lock is held by a live ritual",
				"execution_id", ritual.ID,
				"ritual", ritual.RitualName,
				"edict_id", ritual.EdictID)
			continue
		}

		// Final re-read immediately before the reap: the lock probe takes a
		// moment, and we would rather skip a reap than kill a row that just
		// heartbeated.
		if fresh, age := rg.executionIsFresh(ritual.ID, cutoff); fresh {
			rg.staleSweep.clear(ritual.ID)
			rg.logger.Debug("stale-ritual sweep: heartbeat landed before reap, sparing ritual",
				"execution_id", ritual.ID,
				"ritual", ritual.RitualName,
				"edict_id", ritual.EdictID,
				"age", age)
			continue
		}

		rg.logger.Info("aborting stale ritual",
			"execution_id", ritual.ID,
			"ritual", ritual.RitualName,
			"edict_id", ritual.EdictID,
			"updated_at", ritual.UpdatedAt)
		if err := rg.abortRitual(context.Background(), ritual, errFlatlineReaped.Error(), errFlatlineReaped); err != nil {
			rg.logger.Warn("failed to abort stale ritual",
				"execution_id", ritual.ID,
				"error", err)
			continue
		}
		rg.staleSweep.clear(ritual.ID)
	}
}

// executionIsFresh reports whether the execution row id is younger than cutoff
// as of right now, along with its current age. A read error is treated as NOT
// fresh — the age predicate already selected the row, so an unreadable row
// ages out exactly like a genuinely stale one; the second-sweep confirmation
// still has to agree, so a transient read error cannot cause a reap on its own.
func (rg *RitualGuard) executionIsFresh(execID string, cutoff time.Time) (bool, time.Duration) {
	var row RitualExecution
	if err := rg.db.Select("updated_at").First(&row, "id = ?", execID).Error; err != nil {
		return false, 0
	}
	return row.UpdatedAt.After(cutoff), time.Since(row.UpdatedAt)
}

// begin opens a sweep pass and returns its ordinal. Entries not touched in the
// previous pass are pruned: keep only value >= sweep-1, so the map holds at
// most the rows stale in the last two sweeps. An entry for a row that went
// fresh (and therefore dropped out of the candidate query) never lingers.
func (s *staleSweepSeen) begin() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep++
	if s.seen == nil {
		s.seen = make(map[string]uint64)
		return s.sweep
	}
	for id, lastStale := range s.seen {
		if lastStale < s.sweep-1 {
			delete(s.seen, id)
		}
	}
	return s.sweep
}

// observeStale records that execID read stale during sweep pass and reports
// whether this is the second-or-later consecutive stale observation. The map
// holds the previous pass ordinal only: any fresh observation clears the entry,
// so a stored value from an earlier pass is exactly "stale on the previous
// sweep".
func (s *staleSweepSeen) observeStale(sweep uint64, execID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.seen[execID]
	s.seen[execID] = sweep
	return ok && prev == sweep-1
}

// clear forgets execID's stale history — the row read fresh, was spared by a
// guard, or was reaped.
func (s *staleSweepSeen) clear(execID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.seen, execID)
}

// edictLockFree reports whether no in-process goroutine currently holds
// edictID's ritual lock. It takes and immediately releases a free lock, so a
// true result is valid at the instant of the call only — which is why it may
// only ever be used to *spare* a row. It must never widen a reap: a fresh row
// is safe even when this returns true (see abortStaleRitualsIfLocked).
func (rg *RitualGuard) edictLockFree(edictID uint) bool {
	l := rg.edictRitualLock(edictID)
	if !l.TryLock() {
		return false
	}
	l.Unlock()
	return true
}

// DispatchEvent dispatches an event to all subscribers and triggers event-driven rituals.
// All rituals run sequentially on the Chancellor tab's streaming context.
func (rg *RitualGuard) DispatchEvent(event Event) {
	if rg.eventRegistry == nil {
		return
	}
	rg.eventRegistry.Dispatch(event)

	// Send notification for significant events
	rg.notifyEvent(event)

	// Raise-time notice: the Court learns here that a ritual died or completed.
	// This is also the drain-replay path, so a persisted failure replayed after
	// a restart is posted here — that is the carrier for --event runs.
	rg.postEventNotice(event)

	// Handle ritual enactment (from chancellor's enact_ritual tool)
	if event.Type == storage.EventRitualEnacted {
		ritualName, _ := event.Payload["ritual_name"].(string)
		inputs := make(map[string]string)
		if rawInputs, ok := event.Payload["inputs"].(map[string]interface{}); ok {
			for k, v := range rawInputs {
				inputs[k] = fmt.Sprintf("%v", v)
			}
		}
		rg.startRitual(ritualName, event.EdictKey, inputs)
		return
	}
	// Trigger event-driven rituals
	eventPayload := storage.JSON(event.Payload)
	if rg.ritualRegistry != nil && rg.ritualRunner != nil {
		rituals := rg.ritualRegistry.GetByEventAndPayload(string(event.Type), eventPayload)
		sourceRitual, _ := event.Payload["ritual"].(string)
		for _, ritual := range rituals {
			if ritual.Name == sourceRitual {
				rg.logger.Debug("skipping self-triggered ritual",
					"ritual", ritual.Name, "event", event.Type)
				continue
			}
			inputs := make(map[string]string, len(event.Payload)+1)
			for k, v := range event.Payload {
				if s, ok := v.(string); ok {
					inputs[k] = s
				}
			}
			inputs["edict_id"] = fmt.Sprint(event.EdictKey.ID)
			rg.startRitual(ritual.Name, event.EdictKey, inputs)
		}
	}
}

// postEventNotice raises or clears a notice line from a dispatched event.
// It reads only the event payload — no ledger query.
func (rg *RitualGuard) postEventNotice(event Event) {
	ritual, _ := event.Payload["ritual"].(string)
	execID, _ := event.Payload["execution_id"].(string)
	if ritual == "" && execID == "" {
		return
	}
	scope := ""
	if ritual != "" {
		scope = ritualNoticeScope(event.EdictKey.ID, ritual)
	}

	switch event.Type {
	case storage.EventRitualFailed, storage.EventRitualAborted:
		if execID == "" {
			return
		}
		// The single owner of "this abort no longer stands": a line is never
		// posted for a failure the Court has already answered.
		var exec *RitualExecution
		var found RitualExecution
		if rg.db != nil {
			if err := rg.db.First(&found, "id = ? AND username = ? AND project = ?",
				execID, event.EdictKey.Username, event.EdictKey.Project).Error; err == nil {
				exec = &found
			}
		}
		if reason, superseded := rg.supersedingCause(event.EdictKey, exec); superseded {
			rg.logger.Info("skipping notice for superseded execution",
				"execution_id", execID, "reason", reason)
			return
		}
		what := "failed"
		if event.Type == storage.EventRitualAborted {
			what = "aborted"
		}
		line := fmt.Sprintf("- e%d %s %s (exec %s)", event.EdictKey.ID, ritual, what, execID)
		if step, _ := event.Payload["step"].(string); step != "" {
			line = fmt.Sprintf("- e%d %s %s at step %s (exec %s)", event.EdictKey.ID, ritual, what, step, execID)
		}
		rg.notices.addScopedNotice("exec:"+execID, scope, line)
	case storage.EventRitualCompleted:
		// The edict's ritual now stands: clear the notices its dead
		// predecessors left behind.
		rg.notices.clearScope(scope)
	}
}

// notifyEvent sends a notification to the UI for significant events
func (rg *RitualGuard) notifyEvent(event Event) {
	if rg.notify == nil {
		return
	}
	msg := rg.buildEventNotification(event)
	rg.notify(msg)
}

// buildEventNotification maps event types to user-friendly notification messages
func (rg *RitualGuard) buildEventNotification(event Event) EventNotificationMsg {
	msg := EventNotificationMsg{
		ChannelID: ritualChannelID(event.EdictKey.ID),
		EventType: event.Type,
		EdictKey:  event.EdictKey,
		Payload:   event.Payload,
	}

	edictID := event.EdictKey.ID

	// Build message based on event type
	switch event.Type {
	case storage.EventEdictCreated:
		intent, _ := event.Payload["intent"].(string)
		if intent == "" {
			intent = "New edict"
		}
		// Truncate long intents for display
		if len(intent) > 60 {
			intent = intent[:57] + "..."
		}
		msg.Message = fmt.Sprintf("Edict %d created: %s", edictID, intent)

	case storage.EventEdictSealed:
		msg.Message = fmt.Sprintf("Edict %d sealed and ascended to Heaven", edictID)

	case storage.EventSealGranted:
		minister, _ := event.Payload["minister_id"].(string)
		if minister == "" {
			minister = "Unknown"
		}
		realm, _ := event.Payload["realm"].(string)
		if realm == "intent" {
			if minister == "ruler" {
				msg.Message = fmt.Sprintf("Ruler approved intent for edict %d", edictID)
			} else {
				msg.Message = fmt.Sprintf("Minister %s sealed intent for edict %d", minister, edictID)
			}
		} else if minister == "ruler" {
			msg.Message = fmt.Sprintf("Ruler sealed edict %d", edictID)
		} else {
			msg.Message = fmt.Sprintf("Minister %s sealed edict %d", minister, edictID)
		}

	case storage.EventManifestCommitted:
		msg.Message = fmt.Sprintf("Forge committed manifest for edict %d", edictID)

	case storage.EventZhengmingNeeded:
		summary, _ := event.Payload["summary"].(string)
		if summary == "" {
			summary = "clarification needed"
		}
		msg.Message = fmt.Sprintf("Zhengming requested for edict %d: %s", edictID, summary)

	case storage.EventZhengmingAnswered:
		if edictID == 0 {
			msg.Message = fmt.Sprintf("Zhengming answered for the court")
		} else {
			msg.Message = fmt.Sprintf("Zhengming answered for edict %d", edictID)
		}

	case storage.EventRitualAborted:
		ritual, _ := event.Payload["ritual"].(string)
		reason, _ := event.Payload["reason"].(string)
		msg.Message = fmt.Sprintf("Ritual %s aborted: %s", ritual, reason)

	case storage.EventWorktreeMergeFailed:
		reason, _ := event.Payload["reason"].(string)
		if merged, _ := event.Payload["merged"].(bool); merged {
			msg.Message = fmt.Sprintf("Edict %d sealed; work merged but worktree cleanup failed: %s", edictID, reason)
		} else {
			msg.Message = fmt.Sprintf("Edict %d sealed but work NOT merged: %s", edictID, reason)
		}

	case storage.EventEdictCancelled:
		msg.Message = fmt.Sprintf("Edict %d cancelled", edictID)
	}

	return msg
}

// Subscribe registers a handler for an event type.
func (rg *RitualGuard) Subscribe(eventType storage.CourtEvent, handler EventHandler) {
	rg.eventRegistry.Subscribe(eventType, handler)
}

// getSandboxImageName returns the sandbox image name from the runner
func (rg *RitualGuard) getSandboxImageName() string {
	if rg.getMinister != nil {
		secretary := rg.getMinister("secretary")
		if secretary != nil {
			if runnerProvider, ok := secretary.(interface{ Runner() runners.Runner }); ok {
				runner := runnerProvider.Runner()
				if runner != nil {
					if podmanRunner, ok := runner.(*runners.PodmanRunner); ok {
						return podmanRunner.GetImageName()
					}
				}
			}
		}
	}
	return ""
}

// --- Ritual management ---

// LoadRituals loads rituals from all sources using LoadAllRituals.
// It loads embedded rituals, user config (~/.config/asimi/rituals.yaml),
// and project config (.agents/rituals.yaml).
func (rg *RitualGuard) LoadRituals() error {
	// Get project directory from repo info; SetContext is the sole authority
	projectDir := rg.repoInfo.ProjectRoot
	if projectDir == "" {
		rg.logger.Error("LoadRituals called with empty project root")
		return fmt.Errorf("project root not set: SetContext is the sole authority for project root")
	}

	rituals, err := LoadAllRituals(projectDir)
	if err != nil {
		return fmt.Errorf("failed to load rituals: %w", err)
	}

	for _, ritual := range rituals {
		if err := rg.ritualRegistry.Register(ritual); err != nil {
			rg.logger.Warn("failed to register ritual",
				"ritual", ritual.Name,
				"error", err)
			continue
		}
		rg.logger.Debug("loaded ritual", "name", ritual.Name)
	}

	return nil
}

// RitualRegistry returns the ritual registry.
func (rg *RitualGuard) RitualRegistry() *RitualRegistry {
	return rg.ritualRegistry
}

// RitualRunner returns the ritual runner.
func (rg *RitualGuard) RitualRunner() *RitualRunner {
	return rg.ritualRunner
}

// EventRegistry returns the event registry.
func (rg *RitualGuard) EventRegistry() *EventRegistry {
	return rg.eventRegistry
}

// SetNotify sets the notification callback.
func (rg *RitualGuard) SetNotify(notify internal.NotifyFunc) {
	rg.notify = notify
}

// DeliverZhengmingAnswer delivers a zhengming answer to a waiting ritual.
// Returns true if the answer was delivered to a waiting caller.
func (rg *RitualGuard) DeliverZhengmingAnswer(answer ZhengmingAnswer) bool {
	if rg.deliverZhengming != nil {
		return rg.deliverZhengming(answer)
	}
	return false
}

// DrainUnprocessedEvents replays events persisted to DB but never dispatched (crash recovery).
func (rg *RitualGuard) DrainUnprocessedEvents() []DrainedEvent {
	lastEventID, err := rg.GetLastAcknowledgedEvent()
	if err != nil {
		rg.logger.Warn("drain: failed to get last checkpoint", "error", err)
		return nil
	}

	events, err := rg.GetEventsFrom(lastEventID, 0, rg.Username(), rg.Project())
	if err != nil {
		rg.logger.Warn("drain: failed to get unprocessed events", "error", err)
		return nil
	}

	if len(events) == 0 {
		return nil
	}

	rg.logger.Info("draining unprocessed events", "count", len(events), "from_id", lastEventID)
	var drained []DrainedEvent
	skipped := 0
	for _, event := range events {
		t := event.EventType
		// An unattributable legacy row names no edict. Dispatching it would
		// mint rituals on a phantom edict and open channel e<marker> — the
		// accidental protection (the read failed, so nothing dispatched) is
		// gone now that such rows hydrate. Skip before constructing the key,
		// but still report the row and advance the checkpoint.
		if event.EdictID == storage.EdictIDUnattributable {
			skipped++
			drained = append(drained, DrainedEvent{
				EventType: t,
				EdictKey:  storage.EdictKey{ID: event.EdictID, Username: event.Username, Project: event.Project},
				Payload:   map[string]interface{}(event.Payload),
			})
			if err := rg.SaveCheckpoint(event.ID); err != nil {
				rg.logger.Warn("drain: failed to save checkpoint", "error", err)
			}
			continue
		}
		key := storage.EdictKey{ID: event.EdictID, Username: event.Username, Project: event.Project}
		rg.DispatchEvent(Event{
			Type:     t,
			EdictKey: key,
			Payload:  map[string]interface{}(event.Payload),
		})
		drained = append(drained, DrainedEvent{
			EventType: t,
			EdictKey:  key,
			Payload:   map[string]interface{}(event.Payload),
		})
		if err := rg.SaveCheckpoint(event.ID); err != nil {
			rg.logger.Warn("drain: failed to save checkpoint", "error", err)
		}
	}
	if skipped > 0 {
		rg.logger.Warn("drain: skipped unattributable events", "count", skipped)
	}
	return drained
}

// --- Database Methods ---

// GetEventsFrom retrieves events starting from a given event ID, filtered by username and project
func (rg *RitualGuard) GetEventsFrom(fromEventID uint, limit int, username string, project string) ([]storage.TianEvent, error) {
	var events []storage.TianEvent
	query := rg.db.Where("id > ? AND username = ? AND project = ?", fromEventID, username, project).
		Order("id ASC")
	if limit > 0 {
		query = query.Limit(limit)
	}
	err := query.Find(&events).Error
	if err != nil {
		return nil, fmt.Errorf("failed to get events: %w", err)
	}
	return events, nil
}

// AcknowledgeEvent marks an event as processed (no-op for SQLite, used for checkpointing)
func (rg *RitualGuard) AcknowledgeEvent(eventID uint) error {
	return nil
}

// GetLastAcknowledgedEvent returns the last processed event ID
func (rg *RitualGuard) GetLastAcknowledgedEvent() (uint, error) {
	return rg.LoadCheckpoint()
}

// SaveCheckpoint persists the last processed event ID for crash recovery
func (rg *RitualGuard) SaveCheckpoint(eventID uint) error {
	result := rg.db.Exec(`
		INSERT OR REPLACE INTO ritual_guard_checkpoint (id, event_id, updated_at)
		VALUES (1, ?, datetime('now'))
	`, eventID)
	if result.Error != nil {
		return fmt.Errorf("failed to save checkpoint: %w", result.Error)
	}
	return nil
}

// LoadCheckpoint retrieves the last processed event ID
func (rg *RitualGuard) LoadCheckpoint() (uint, error) {
	var eventID uint
	err := rg.db.Raw(`SELECT COALESCE(event_id, 0) FROM ritual_guard_checkpoint WHERE id = 1`).
		Scan(&eventID).Error
	if err != nil {
		return 0, nil
	}
	return eventID, nil
}

// MoveToDLQ moves a failed event to the dead letter queue
func (rg *RitualGuard) MoveToDLQ(event storage.TianEvent, errMsg string, retryCount int) error {
	dlqEntry := storage.TianEventDLQ{
		OriginalID:   event.ID,
		EdictID:      event.EdictID,
		Username:     event.Username,
		Project:      event.Project,
		EventType:    event.EventType,
		Payload:      event.Payload,
		ErrorMessage: errMsg,
		RetryCount:   retryCount,
	}

	if err := rg.db.Create(&dlqEntry).Error; err != nil {
		return fmt.Errorf("failed to move to DLQ: %w", err)
	}
	return nil
}

// scanForStaleRituals finds running rituals on sealed/cancelled edicts and aborts them,
// as well as rituals older than 1 hour (except edict 145)
func (rg *RitualGuard) scanForStaleRituals(ctx context.Context) {
	if rg.db == nil || rg.ritualRunner == nil {
		return
	}

	// Find all running rituals
	var runningRituals []RitualExecution
	if err := rg.db.Where("state = ? AND username = ? AND project = ?", RitualStateRunning, rg.Username(), rg.Project()).Find(&runningRituals).Error; err != nil {
		rg.logger.Warn("failed to query running rituals", "error", err)
		return
	}

	if len(runningRituals) == 0 {
		return
	}

	// Collect edict IDs to check
	edictIDs := make([]uint, 0, len(runningRituals))
	for _, ritual := range runningRituals {
		if ritual.EdictID != 0 {
			edictIDs = append(edictIDs, ritual.EdictID)
		}
	}

	if len(edictIDs) == 0 {
		return
	}

	// Find edicts that are sealed or cancelled
	var edicts []storage.Edict
	if err := rg.db.Where("id IN ? AND username = ? AND project = ?", edictIDs, rg.Username(), rg.Project()).Find(&edicts).Error; err != nil {
		rg.logger.Warn("failed to query edicts", "error", err)
		return
	}

	if len(edicts) == 0 {
		return
	}

	// Build set of stale edict IDs (sealed or cancelled)
	sealService := storage.NewSealService(rg.db)
	staleEdictSet := make(map[uint]bool)
	staleStatuses := make(map[uint]storage.EdictStatus)

	for _, edict := range edicts {
		edictKey := storage.EdictKey{ID: edict.ID, Username: edict.Username, Project: edict.Project}
		status, err := sealService.GetEdictStatus(edictKey)
		if err != nil {
			continue
		}
		if status == storage.EdictSealed || status == storage.EdictCancelled {
			staleEdictSet[edict.ID] = true
			staleStatuses[edict.ID] = status
			rg.logger.Info("detected stale ritual on edict state change",
				"edict_id", edict.ID,
				"edict_status", status)
		}
	}

	if len(staleEdictSet) == 0 {
		return
	}

	// Abort rituals on stale edicts. merge-worktree is exempt: it is triggered
	// *by* the ruler's seal and therefore runs on an already-sealed edict, so
	// the sealed status is its normal precondition, not staleness.
	for _, ritual := range runningRituals {
		if ritual.RitualName == mergeWorktreeRitual {
			continue
		}
		if staleEdictSet[ritual.EdictID] {
			status := staleStatuses[ritual.EdictID]
			cause := fmt.Errorf("%w: edict %d is %s", errEdictStateAbort, ritual.EdictID, status)
			if err := rg.abortRitual(ctx, &ritual, cause.Error(), cause); err != nil {
				rg.logger.Warn("failed to abort stale ritual",
					"execution_id", ritual.ID,
					"edict_id", ritual.EdictID,
					"error", err)
			}
		}
	}
}

// abortRitual marks a ritual as aborted and emits an event. cause names the
// mechanism of the abort (errFlatlineReaped, errEdictStateAbort) and rides
// along on the cancellation so the unwinding ritual reports a reaped or
// state-changed abort rather than a ruler interrupt.
func (rg *RitualGuard) abortRitual(ctx context.Context, exec *RitualExecution, reason string, cause error) error {
	// Update ritual state to aborted
	if err := rg.db.Model(&RitualExecution{}).
		Where("id = ?", exec.ID).
		Updates(map[string]interface{}{
			"state":      RitualStateAborted,
			"updated_at": time.Now(),
		}).Error; err != nil {
		return fmt.Errorf("failed to update ritual state: %w", err)
	}

	// Emit ritual_aborted event
	if rg.ritualRunner != nil {
		abortKey := exec.EdictKey()
		rg.ritualRunner.emitEvent(abortKey, storage.EventRitualAborted, storage.JSON{
			"ritual":       exec.RitualName,
			"execution_id": exec.ID,
			"reason":       reason,
		})
	}

	// Cancel the ritual's streaming context so the goroutine unwinds at its
	// next step boundary and releases its edict lock. Without this the DB
	// state and event lie: the ritual keeps running after being declared
	// aborted. The cause is attached so the unwind does not read as a ruler
	// interrupt.
	if rg.cancelRitual != nil {
		rg.cancelRitual(ritualChannelID(exec.EdictID), cause)
	}

	rg.logger.Info("ritual aborted",
		"ritual", exec.RitualName,
		"execution_id", exec.ID,
		"edict_id", exec.EdictID,
		"reason", reason)

	return nil
}

// Run consumes events from the event channel and dispatches them.
func (rg *RitualGuard) Run(ctx context.Context) {
	rg.logger.Info("ritual guard started (channel mode)")

	// Reconcile dead executions synchronously before the event loop: the scan
	// writes the deterministic facts (auto-complete) and posts notices for the
	// rest. It never blocks on a human answer.
	rg.reconcileAbortedRituals(ctx)

	// Create ticker for stale ritual scan every 2 minutes. The same tick also
	// sweeps idle per-edict containers (flatline), so no new goroutine is
	// introduced.
	staleScanTicker := time.NewTicker(staleScanInterval)
	defer staleScanTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			rg.logger.Info("ritual guard stopped")
			return
		case event := <-rg.eventCh:
			rg.DispatchEvent(event)
		case <-staleScanTicker.C:
			rg.scanForStaleRituals(ctx)
			// Orphan/hung-goroutine sweep: no lock is held here, so the
			// per-edict liveness check inside is meaningful — a held lock
			// spares the row, a free lock lets age decide. startRitual's queue
			// path deliberately no longer sweeps.
			rg.abortStaleRitualsIfLocked()
			if rg.flatlineRunners != nil {
				rg.flatlineRunners(ctx)
			}
		}
	}
}
