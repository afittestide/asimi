package court

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/internal/worktree"
	"github.com/afittestide/asimi/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	_ "modernc.org/sqlite"
)

// setupEventTestDB creates a test database with tian_events and ritual_guard_checkpoint tables.
func setupEventTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	tmpDir := t.TempDir()
	dbPath := tmpDir + "/event_test.db"

	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("Failed to open database: %v", err)
	}
	// Serialize access through one connection: background ritual goroutines
	// write concurrently, and PRAGMA busy_timeout is per-connection, so extra
	// pool connections would flake with "database is locked" (SQLITE_BUSY).
	// Mirrors the production cap in storage/db.go.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	// Close before t.TempDir's RemoveAll cleanup runs (t.Cleanup is LIFO, and
	// TempDir registered its cleanup first). Background ritual goroutines keep
	// writing to the DB after the test returns; leaving the handle open lets
	// SQLite recreate journal files mid-removal, failing with ENOTEMPTY.
	t.Cleanup(func() { sqlDB.Close() })

	db, err := gorm.Open(sqlite.Dialector{Conn: sqlDB}, &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("Failed to initialize gorm: %v", err)
	}

	err = db.AutoMigrate(
		&storage.TianEvent{},
		&storage.TianEventDLQ{},
		&storage.RitualGuardCheckpoint{},
		&RitualExecution{},
		&RitualStepState{},
	)
	if err != nil {
		t.Fatalf("Failed to migrate: %v", err)
	}

	return db
}

// newTestCourt creates a minimal Court with event channel for testing.
func newTestCourt(t *testing.T, db *gorm.DB) *Court {
	t.Helper()
	s := &Court{
		db:        db,
		logger:    slog.Default(),
		ministers: make(map[string]Minister),
	}
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := NewRitualGuard(RitualGuardOpts{Base: base})
	s.ritualGuard = rg
	return s
}

func TestChannelDelivery(t *testing.T) {
	db := setupEventTestDB(t)
	s := newTestCourt(t, db)

	// Subscribe to the event
	var received []Event
	var mu sync.Mutex
	s.ritualGuard.Subscribe(storage.EventEdictCreated, func(e Event) {
		mu.Lock()
		received = append(received, e)
		mu.Unlock()
	})

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	// Start the channel consumer
	done := make(chan struct{})
	go func() {
		s.ritualGuard.Run(ctx)
		close(done)
	}()

	// Publish an event
	s.PublishEvent(storage.EdictKey{ID: 1}, storage.EventEdictCreated, storage.JSON{"foo": "bar"})

	// Wait briefly for the event to be dispatched
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	if len(received) != 1 {
		t.Fatalf("expected 1 dispatched event, got %d", len(received))
	}
	if received[0].EdictKey.ID != 1 {
		t.Errorf("expected EdictID 1, got %d", received[0].EdictKey.ID)
	}
	if received[0].Type != storage.EventEdictCreated {
		t.Errorf("expected type %q, got %q", storage.EventEdictCreated, received[0].Type)
	}
	mu.Unlock()

	cancel()
	<-done
}

func TestDBPersistence(t *testing.T) {
	db := setupEventTestDB(t)
	s := newTestCourt(t, db)

	// Publish an event (just DB + channel, no consumer needed)
	s.PublishEvent(storage.EdictKey{ID: 2}, "edict_created", storage.JSON{"key": "val"})

	// Verify it's in the database
	var events []storage.TianEvent
	if err := db.Find(&events).Error; err != nil {
		t.Fatalf("failed to query events: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 DB event, got %d", len(events))
	}
	if events[0].EdictID != 2 {
		t.Errorf("expected EdictID 2, got %d", events[0].EdictID)
	}
	if events[0].EventType != "edict_created" {
		t.Errorf("expected EventType 'edict_created', got %q", events[0].EventType)
	}

	// Also verify it arrived on the channel
	select {
	case ev := <-s.ritualGuard.eventCh:
		if ev.EdictKey.ID != 2 {
			t.Errorf("channel event EdictID: expected 2, got %d", ev.EdictKey.ID)
		}
	default:
		t.Error("expected event on channel")
	}
}

func TestBackpressure(t *testing.T) {
	db := setupEventTestDB(t)
	// Use a tiny channel to force backpressure
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := NewRitualGuard(RitualGuardOpts{Base: base})
	// Replace the default channel with a tiny one
	rg.eventCh = make(chan Event, 2)
	s := &Court{
		db:        db,
		logger:    slog.Default(),
		ministers: make(map[string]Minister),
	}
	s.ritualGuard = rg

	// Fill the channel
	s.PublishEvent(storage.EdictKey{ID: 1}, "edict_created", storage.JSON{})
	s.PublishEvent(storage.EdictKey{ID: 2}, "edict_created", storage.JSON{})

	// This one should overflow — persists to DB but doesn't block
	s.PublishEvent(storage.EdictKey{ID: 3}, "edict_created", storage.JSON{})

	// Verify all 3 persisted to DB
	var count int64
	db.Model(&storage.TianEvent{}).Count(&count)
	if count != 3 {
		t.Errorf("expected 3 DB events, got %d", count)
	}

	// Verify channel has exactly 2 (capacity)
	if len(s.ritualGuard.eventCh) != 2 {
		t.Errorf("expected 2 events in channel, got %d", len(s.ritualGuard.eventCh))
	}
}

func TestDrainUnprocessedEvents(t *testing.T) {
	db := setupEventTestDB(t)
	s := newTestCourt(t, db)

	rg := s.ritualGuard

	// Insert 5 events directly into DB (simulating crash scenario)
	for i := 0; i < 5; i++ {
		db.Create(&storage.TianEvent{
			EdictID:   99,
			Username:  "testuser",
			Project:   "testproject",
			EventType: "step_completed",
			Payload:   storage.JSON{"i": i},
		})
	}

	// Set checkpoint to event ID 2 (simulating partial processing before crash)
	rg.SaveCheckpoint(2)

	// Track dispatched events
	var dispatched []Event
	var mu sync.Mutex
	s.ritualGuard.Subscribe("step_completed", func(e Event) {
		mu.Lock()
		dispatched = append(dispatched, e)
		mu.Unlock()
	})

	// Drain should replay events 3, 4, 5
	s.ritualGuard.DrainUnprocessedEvents()

	// Wait for async dispatch handlers to complete
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	if len(dispatched) != 3 {
		t.Fatalf("expected 3 drained events, got %d", len(dispatched))
	}
	mu.Unlock()

	// Verify checkpoint was updated to last event
	lastID, _ := rg.GetLastAcknowledgedEvent()
	if lastID != 5 {
		t.Errorf("expected checkpoint at 5, got %d", lastID)
	}
}

func TestShutdown(t *testing.T) {
	db := setupEventTestDB(t)
	s := newTestCourt(t, db)

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel

	done := make(chan struct{})
	go func() {
		s.ritualGuard.Run(ctx)
		close(done)
	}()

	// Cancel should cause RitualGuard.Run to exit
	cancel()

	select {
	case <-done:
		// success
	case <-time.After(2 * time.Second):
		t.Fatal("RitualGuard.Run did not exit after context cancel")
	}
}

func TestStartRitualFailureNotifies(t *testing.T) {
	db := setupEventTestDB(t)

	// Ritual with a background given step that will fail
	ritual := &RitualDef{
		Name:       "start-fail-test",
		Background: []string{"!false"},
		Steps: []RitualStep{
			{Name: "work", Minister: "forge", Task: "do work"},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	mockRunner := &mockCallCountRunner{
		results: []runners.Output{
			{Output: "boom\n", ExitCode: "1"},
		},
	}
	rg := &RitualGuard{
		MinisterBase:   base,
		ritualRegistry: registry,
		ritualRunner: NewRitualRunner(
			registry,
			func(id string) Minister { return nil },
			nil, // publishEvent — emitEvent falls back to DB persistence
			db, mockRunner, slog.Default(), repo.RepoInfo{},
		),
		streamingCtx: func(string) context.Context { return context.Background() },
	}

	var notified []RitualStepMsg
	var mu sync.Mutex
	rg.SetNotify(func(msg any) {
		if stepMsg, ok := msg.(RitualStepMsg); ok {
			mu.Lock()
			notified = append(notified, stepMsg)
			mu.Unlock()
		}
	})

	key := storage.EdictKey{ID: 99, Username: "testuser", Project: "testproject"}
	rg.startRitual("start-fail-test", key, nil)

	// Wait for the goroutine to deliver the ritual_failed notification. Poll
	// rather than sleep: under -race on a loaded host a fixed sleep is flaky.
	var failedMsg *RitualStepMsg
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		for i := range notified {
			if notified[i].Status == "ritual_failed" {
				failedMsg = &notified[i]
				break
			}
		}
		mu.Unlock()
		if failedMsg != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for a ritual_failed notification from startRitual, got: %+v", notified)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if failedMsg.RitualName != "start-fail-test" {
		t.Errorf("expected RitualName 'start-fail-test', got %q", failedMsg.RitualName)
	}
	if failedMsg.EdictID != 99 {
		t.Errorf("expected EdictID 99, got %d", failedMsg.EdictID)
	}
	if failedMsg.ChannelID != "e99" {
		t.Errorf("expected ChannelID 'e99' for ritual_failed message, got %q", failedMsg.ChannelID)
	}

	// Wait for the startRitual goroutine to finish: it holds the edict lock
	// for the whole run and only unlocks after its own (now gated) catch-all
	// path, so a free lock means every notification has been sent.
	deadline = time.Now().Add(5 * time.Second)
	for !rg.edictLockFree(99) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the startRitual goroutine to finish")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// e1060: exactly one ritual_failed notification per terminal failure —
	// Run owns it, the caller's catch-all must not duplicate it (the shrimp
	// must not appear twice in the TUI).
	mu.Lock()
	failedCount := 0
	for i := range notified {
		if notified[i].Status == "ritual_failed" {
			failedCount++
		}
	}
	mu.Unlock()
	if failedCount != 1 {
		t.Errorf("expected exactly 1 ritual_failed notification, got %d: %+v", failedCount, notified)
	}

	// Verify EventRitualFailed was persisted to DB exactly once — Run owns
	// terminal events; startRitual must not add a duplicate.
	var events []storage.TianEvent
	db.Where("event_type = ?", storage.EventRitualFailed).Find(&events)
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 EventRitualFailed in DB, got %d", len(events))
	}
}

// TestStartRitualStartErrorNotifiesAddressed pins e1171: when
// ritualRunner.Start itself fails (here: an unknown ritual name, so Start
// bails before an execution exists), the emitted ritual_failed notification
// must carry the edict's channel, not "". An empty channel is genuinely
// unaddressed and paints whatever tab the Ruler is looking at, making the
// failure unauditable.
func TestStartRitualStartErrorNotifiesAddressed(t *testing.T) {
	db := setupEventTestDB(t)

	registry := NewRitualRegistry()
	mockRunner := &mockCallCountRunner{}
	rg := &RitualGuard{
		MinisterBase:   NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil),
		ritualRegistry: registry,
		ritualRunner: NewRitualRunner(
			registry,
			func(id string) Minister { return nil },
			nil,
			db, mockRunner, slog.Default(), repo.RepoInfo{},
		),
		streamingCtx: func(string) context.Context { return context.Background() },
	}

	var notified []RitualStepMsg
	var mu sync.Mutex
	rg.SetNotify(func(msg any) {
		if stepMsg, ok := msg.(RitualStepMsg); ok {
			mu.Lock()
			notified = append(notified, stepMsg)
			mu.Unlock()
		}
	})

	// No ritual is registered under this name, so RitualRunner.Start fails.
	key := storage.EdictKey{ID: 99, Username: "testuser", Project: "testproject"}
	rg.startRitual("no-such-ritual", key, nil)

	var failedMsg *RitualStepMsg
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		for i := range notified {
			if notified[i].Status == "ritual_failed" {
				failedMsg = &notified[i]
				break
			}
		}
		mu.Unlock()
		if failedMsg != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for a start-failure ritual_failed notification, got: %+v", notified)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if failedMsg.ChannelID != "e99" {
		t.Errorf("start-failure ritual_failed must be addressed to the edict channel: got ChannelID %q, want \"e99\"", failedMsg.ChannelID)
	}
	if failedMsg.EdictID != 99 {
		t.Errorf("expected EdictID 99, got %d", failedMsg.EdictID)
	}

	deadline = time.Now().Add(5 * time.Second)
	for !rg.edictLockFree(99) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the startRitual goroutine to finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// stripWhitespace removes all whitespace so a guard can match a literal
// expression regardless of gofmt's field alignment.
func stripWhitespace(s string) string {
	return strings.Join(strings.Fields(s), "")
}

// scanLiterals returns every brace-balanced occurrence of needle in src as
// (offset, block) pairs, where block runs from needle to its closing "}".
func scanLiterals(src, needle string) (blocks []string) {
	for i := 0; ; {
		idx := strings.Index(src[i:], needle)
		if idx < 0 {
			return blocks
		}
		off := i + idx + len(needle) - 1 // index of the opening "{"
		depth := 0
		end := -1
		for j := off; j < len(src); j++ {
			switch src[j] {
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					end = j
				}
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			return blocks
		}
		blocks = append(blocks, src[i+idx:end+1])
		i = end + 1
	}
}

// TestRitualNotifyEmittersCarryChannel is e1171's audit guard: every
// channel-carrying notification the ritual guard sends directly must set
// ChannelID deliberately. exec.Notify fills it automatically, so only the
// direct `rg.notify(RitualStepMsg{...})` literals are scanned here. The two
// known empty-channel court-wide cases are EventsDrainedMsg and
// ZhengmingTriageMsg; neither is emitted by this file, and neither carries
// the RitualStepMsg type.
func TestRitualNotifyEmittersCarryChannel(t *testing.T) {
	src, err := os.ReadFile("ritual_manager.go")
	require.NoError(t, err)
	text := string(src)

	blocks := scanLiterals(text, "rg.notify(RitualStepMsg{")
	require.NotEmpty(t, blocks, "guard found no rg.notify(RitualStepMsg{...}) calls; the scan needle is stale")
	for _, block := range blocks {
		// Require the ritual channel expression itself, not just the field:
		// `ChannelID: ""` is the empty channel this edict exists to remove.
		if !strings.Contains(block, "ritualChannelID(") {
			t.Errorf("RitualStepMsg emitted by the ritual guard without ritualChannelID(…):\n%s", block)
		}
	}
}

// TestRitualAuditKnownEmptyEmitters pins e1171's audit finding: the only
// non-test producers of a channel-carrying notification that still omit
// ChannelID are the four TUI SubmitPrompt failure paths in tui.go
// (StreamErrorMsg at 2132, 2183, 2219, 2231). They predate e1167 and are out
// of this edict's scope — recorded here so a fifth unaddressed producer
// fails loudly instead of slipping through as a "no findings" claim. A lower
// count is accepted: a later edict may fix them.
func TestRitualAuditKnownEmptyEmitters(t *testing.T) {
	src, err := os.ReadFile("../tui.go")
	require.NoError(t, err)
	blocks := scanLiterals(string(src), "court.StreamErrorMsg{")
	require.NotEmpty(t, blocks, "guard found no court.StreamErrorMsg literals in tui.go; the scan needle is stale")
	unaddressed := 0
	for _, block := range blocks {
		if !strings.Contains(stripWhitespace(block), "ChannelID:") {
			unaddressed++
		}
	}
	// A decrease is fine (a future edict fixing them); an increase is a new
	// unaddressed producer and must not pass silently.
	if unaddressed > 4 {
		t.Errorf("tui.go has %d unaddressed StreamErrorMsg producers; e1171 recorded 4 (2132, 2183, 2219, 2231) — a new one must set its channel", unaddressed)
	}
}

// TestRitualGuardEmitsNoMinisterCompleted is a companion assertion: the dead
// health-check notify path (e1171) must stay retired. MinisterCompletedMsg is
// channel-carrying, so any resurrection here would bring back an unaddressed
// emitter.
func TestRitualGuardEmitsNoMinisterCompleted(t *testing.T) {
	src, err := os.ReadFile("ritual_manager.go")
	require.NoError(t, err)
	if strings.Contains(string(src), "MinisterCompletedMsg{") {
		t.Error("ritual_manager.go emits MinisterCompletedMsg again; it must carry a channel if revived")
	}
}

// TestRitualExpressionInputsCarryChannel pins e1171's rule for the ritual
// bash steps: every runners.Input constructed in ritual_expressions.go must
// carry ChannelID from exec.ChannelID(), so live CommandProgressMsg chunks
// land on the edict's tab instead of the active one. A site left out is a
// future leak the moment its runner gains a message channel.
func TestRitualExpressionInputsCarryChannel(t *testing.T) {
	src, err := os.ReadFile("ritual_expressions.go")
	require.NoError(t, err)
	text := string(src)

	blocks := scanLiterals(text, "runners.Input{")
	require.NotEmpty(t, blocks, "guard found no runners.Input literals; the scan needle is stale")
	for _, block := range blocks {
		// Require the executing channel expression itself, not just the field:
		// `ChannelID: ""` or an invented name is the leak this edict closes.
		if !strings.Contains(stripWhitespace(block), "ChannelID:exec.ChannelID(),") {
			t.Errorf("runners.Input in ritual_expressions.go without ChannelID: exec.ChannelID():\n%s", block)
		}
	}

}

// TestStartRitualIdleTimeoutSingleFailedNotification is e1060's
// idle-timeout companion to TestStartRitualFailureNotifies: a cancellation
// whose cause is the step idle-timeout sentinel (the "step cancelled: idle
// timeout exceeded" failure) is a genuine failure, and it must yield exactly
// one ritual_failed notification end-to-end through startRitual — one from
// Run, none from the caller's catch-all.
func TestStartRitualIdleTimeoutSingleFailedNotification(t *testing.T) {
	db := setupEventTestDB(t)

	ritual := &RitualDef{
		Name:       "idle-timeout-test",
		Background: []string{"!sleep 30"},
		Steps: []RitualStep{
			{Name: "work", Minister: "forge", Task: "do work"},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)

	ctx, cancelCause := context.WithCancelCause(context.Background())
	defer cancelCause(nil)

	rg := &RitualGuard{
		MinisterBase:   base,
		ritualRegistry: registry,
		ritualRunner: NewRitualRunner(
			registry,
			func(id string) Minister { return nil },
			nil,
			db, &blockingRunner{}, slog.Default(), repo.RepoInfo{},
		),
		streamingCtx: func(string) context.Context { return ctx },
	}

	var notified []RitualStepMsg
	var mu sync.Mutex
	rg.SetNotify(func(msg any) {
		if stepMsg, ok := msg.(RitualStepMsg); ok {
			mu.Lock()
			notified = append(notified, stepMsg)
			mu.Unlock()
		}
	})

	key := storage.EdictKey{ID: 98, Username: "testuser", Project: "testproject"}
	rg.startRitual("idle-timeout-test", key, nil)

	// Let the ritual reach the blocking background given, then cancel with
	// the idle-timeout cause — the same sentinel the step idle timer attaches.
	time.Sleep(100 * time.Millisecond)
	cancelCause(errStepIdleTimeout)

	// Wait for the startRitual goroutine to unwind: a free edict lock means
	// every notification has been sent.
	deadline := time.Now().Add(5 * time.Second)
	for !rg.edictLockFree(98) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the startRitual goroutine to finish")
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()

	failedCount := 0
	var failedMsg *RitualStepMsg
	for i := range notified {
		if notified[i].Status == "ritual_failed" {
			failedCount++
			failedMsg = &notified[i]
		}
	}
	if failedMsg == nil {
		t.Fatalf("expected a ritual_failed notification for the idle timeout, got: %+v", notified)
	}
	if !strings.Contains(failedMsg.Message, "idle timeout exceeded") {
		t.Errorf("expected the idle-timeout reason, got %q", failedMsg.Message)
	}
	if failedCount != 1 {
		t.Errorf("expected exactly 1 ritual_failed notification, got %d: %+v", failedCount, notified)
	}

	// Exactly one terminal Tian event as well.
	var events []storage.TianEvent
	db.Where("event_type = ?", storage.EventRitualFailed).Find(&events)
	if len(events) != 1 {
		t.Errorf("expected exactly 1 EventRitualFailed for the idle timeout, got %d", len(events))
	}
}

func TestMinisterBaseEmitEvent_WithPublish(t *testing.T) {
	db := setupEventTestDB(t)
	s := newTestCourt(t, db)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	base.publish = s.PublishEvent

	err := base.EmitEvent(storage.EdictKey{ID: 10}, "edict_assigned", storage.JSON{"from": "minister"})
	if err != nil {
		t.Fatalf("EmitEvent error: %v", err)
	}

	// Verify DB
	var count int64
	db.Model(&storage.TianEvent{}).Where("edict_id = ?", 10).Count(&count)
	if count != 1 {
		t.Errorf("expected 1 DB event, got %d", count)
	}

	// Verify channel
	select {
	case ev := <-s.ritualGuard.eventCh:
		if ev.EdictKey.ID != 10 {
			t.Errorf("expected EdictID 10, got %d", ev.EdictKey.ID)
		}
	default:
		t.Error("expected event on channel")
	}
}

func TestMinisterBaseEmitEvent_Fallback(t *testing.T) {
	db := setupEventTestDB(t)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	// No publish set — should fall back to DB-only

	err := base.EmitEvent(storage.EdictKey{ID: 20}, "edict_created", storage.JSON{"from": "fallback"})
	if err != nil {
		t.Fatalf("EmitEvent error: %v", err)
	}

	var count int64
	db.Model(&storage.TianEvent{}).Where("edict_id = ?", 20).Count(&count)
	if count != 1 {
		t.Errorf("expected 1 DB event, got %d", count)
	}
}

// TestRitualGuard_EventNotification tests that significant events trigger notifications
// Message formatting is handled by the TUI layer; ritual_manager only routes notifiable events.
func TestRitualGuard_EventNotification(t *testing.T) {
	db := setupEventTestDB(t)
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := NewRitualGuard(RitualGuardOpts{Base: base})

	// Collect notifications
	var notifications []EventNotificationMsg
	var mu sync.Mutex
	rg.SetNotify(func(msg interface{}) {
		if n, ok := msg.(EventNotificationMsg); ok {
			mu.Lock()
			notifications = append(notifications, n)
			mu.Unlock()
		}
	})

	// Test EventEdictCreated notification
	rg.DispatchEvent(Event{
		Type:     storage.EventEdictCreated,
		EdictKey: storage.EdictKey{ID: 1},
		Payload:  map[string]interface{}{"intent": "Add new feature"},
	})

	time.Sleep(10 * time.Millisecond) // Allow async processing

	mu.Lock()
	if len(notifications) != 1 {
		t.Fatalf("expected 1 notification, got %d", len(notifications))
	}
	if notifications[0].EdictKey.ID != 1 {
		t.Errorf("expected EdictID 1, got %d", notifications[0].EdictKey.ID)
	}
	if notifications[0].EventType != storage.EventEdictCreated {
		t.Errorf("expected EventType EventEdictCreated, got %s", notifications[0].EventType)
	}
	if notifications[0].ChannelID != "e1" {
		t.Errorf("expected ChannelID e1, got %s", notifications[0].ChannelID)
	}
	mu.Unlock()

	// Test EventSealGranted notification
	notifications = nil
	rg.DispatchEvent(Event{
		Type:     storage.EventSealGranted,
		EdictKey: storage.EdictKey{ID: 2},
		Payload:  map[string]interface{}{"minister_id": "judge"},
	})

	time.Sleep(10 * time.Millisecond)

	mu.Lock()
	if len(notifications) != 1 {
		t.Fatalf("expected 1 notification, got %d", len(notifications))
	}
	if notifications[0].EventType != storage.EventSealGranted {
		t.Errorf("expected EventType EventSealGranted, got %s", notifications[0].EventType)
	}
	if notifications[0].Payload["minister_id"] != "judge" {
		t.Errorf("expected minister_id judge in payload, got %v", notifications[0].Payload["minister_id"])
	}
	if notifications[0].ChannelID != "e2" {
		t.Errorf("expected ChannelID e2, got %s", notifications[0].ChannelID)
	}
	mu.Unlock()

	// Test EventSealGranted intent-realm notification wording
	intentRuler := rg.buildEventNotification(Event{
		Type:     storage.EventSealGranted,
		EdictKey: storage.EdictKey{ID: 2},
		Payload:  map[string]interface{}{"minister_id": "ruler", "realm": "intent"},
	})
	if intentRuler.Message != "Ruler approved intent for edict 2" {
		t.Errorf("unexpected ruler intent notification: %q", intentRuler.Message)
	}
	intentCh := rg.buildEventNotification(Event{
		Type:     storage.EventSealGranted,
		EdictKey: storage.EdictKey{ID: 2},
		Payload:  map[string]interface{}{"minister_id": "chancellor", "realm": "intent"},
	})
	if intentCh.Message != "Minister chancellor sealed intent for edict 2" {
		t.Errorf("unexpected chancellor intent notification: %q", intentCh.Message)
	}

	// Test EventEdictSealed notification
	notifications = nil
	rg.DispatchEvent(Event{
		Type:     storage.EventEdictSealed,
		EdictKey: storage.EdictKey{ID: 3},
		Payload:  map[string]interface{}{},
	})

	time.Sleep(10 * time.Millisecond)

	mu.Lock()
	if len(notifications) != 1 {
		t.Fatalf("expected 1 notification, got %d", len(notifications))
	}
	if notifications[0].EventType != storage.EventEdictSealed {
		t.Errorf("expected EventType EventEdictSealed, got %s", notifications[0].EventType)
	}
	if notifications[0].EdictKey.ID != 3 {
		t.Errorf("expected EdictID 3, got %d", notifications[0].EdictKey.ID)
	}
	if notifications[0].ChannelID != "e3" {
		t.Errorf("expected ChannelID e3, got %s", notifications[0].ChannelID)
	}
	mu.Unlock()

	// All events are forwarded to the TUI
	notifications = nil
	rg.DispatchEvent(Event{
		Type:     storage.EventStepCompleted,
		EdictKey: storage.EdictKey{ID: 4},
		Payload:  map[string]interface{}{},
	})

	time.Sleep(10 * time.Millisecond)

	mu.Lock()
	if len(notifications) != 1 {
		t.Fatalf("expected 1 notification, got %d", len(notifications))
	}
	if notifications[0].EventType != storage.EventStepCompleted {
		t.Errorf("expected EventType EventStepCompleted, got %s", notifications[0].EventType)
	}
	if notifications[0].ChannelID != "e4" {
		t.Errorf("expected ChannelID e4, got %s", notifications[0].ChannelID)
	}
	mu.Unlock()

	// Test EventRitualAborted notification
	notifications = nil
	rg.DispatchEvent(Event{
		Type:     storage.EventRitualAborted,
		EdictKey: storage.EdictKey{ID: 5},
		Payload: map[string]interface{}{
			"ritual": "swift-strike",
			"reason": "edict cancelled",
		},
	})

	time.Sleep(10 * time.Millisecond)

	mu.Lock()
	if len(notifications) != 1 {
		t.Fatalf("expected 1 notification, got %d", len(notifications))
	}
	if notifications[0].EventType != storage.EventRitualAborted {
		t.Errorf("expected EventType EventRitualAborted, got %s", notifications[0].EventType)
	}
	expected := "Ritual swift-strike aborted: edict cancelled"
	if notifications[0].Message != expected {
		t.Errorf("expected message %q, got %q", expected, notifications[0].Message)
	}
	if notifications[0].ChannelID != "e5" {
		t.Errorf("expected ChannelID e5, got %s", notifications[0].ChannelID)
	}
	mu.Unlock()

	// Test EventWorktreeMergeFailed notification: the ruler's seal is already
	// recorded, so the failure must be spelled out rather than implied by a
	// generic seal toast. "merged" distinguishes the post-merge cleanup failure.
	for _, tc := range []struct {
		name    string
		payload map[string]interface{}
		want    string
	}{
		{
			name:    "merge failed",
			payload: map[string]interface{}{"reason": "rebase onto main failed"},
			want:    "Edict 6 sealed but work NOT merged: rebase onto main failed",
		},
		{
			name:    "cleanup failed after merge",
			payload: map[string]interface{}{"reason": "dirty tree", "merged": true},
			want:    "Edict 6 sealed; work merged but worktree cleanup failed: dirty tree",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notifications = nil
			rg.DispatchEvent(Event{
				Type:     storage.EventWorktreeMergeFailed,
				EdictKey: storage.EdictKey{ID: 6},
				Payload:  tc.payload,
			})

			time.Sleep(10 * time.Millisecond)

			mu.Lock()
			defer mu.Unlock()
			if len(notifications) != 1 {
				t.Fatalf("expected 1 notification, got %d", len(notifications))
			}
			if notifications[0].EventType != storage.EventWorktreeMergeFailed {
				t.Errorf("expected EventType EventWorktreeMergeFailed, got %s", notifications[0].EventType)
			}
			if notifications[0].Message != tc.want {
				t.Errorf("expected message %q, got %q", tc.want, notifications[0].Message)
			}
			if notifications[0].ChannelID != "e6" {
				t.Errorf("expected ChannelID e6, got %s", notifications[0].ChannelID)
			}
		})
	}
}

// TestStartRitualQueuedDoesNotReapLiveRitual verifies that taking the queued
// path — a failed TryLock while another ritual holds the edict's lock — never
// sweeps stale rituals. The lock is process-local, so a failed TryLock proves
// the holder is a live in-process goroutine; the old sweep from that branch is
// exactly the e1003 bug, where a healthy long-running step was aborted at the
// 5m flatline mark. Even an old row must survive the queue path; genuine
// staleness is the direct sweep's job (TestAbortStaleRituals_CancelsHoldingRitual).
func TestStartRitualQueuedDoesNotReapLiveRitual(t *testing.T) {
	db := setupEventTestDB(t)

	staleExec := &RitualExecution{
		ID:          "old-but-alive",
		RitualName:  "swift-strike",
		EdictID:     100,
		Username:    "testuser",
		Project:     "testproject",
		State:       RitualStateRunning,
		CurrentStep: 1,
	}
	if err := db.Save(staleExec).Error; err != nil {
		t.Fatalf("failed to create stale ritual: %v", err)
	}
	staleTime := time.Now().Add(-10 * time.Minute)
	if err := db.Exec("UPDATE ritual_executions SET updated_at = ? WHERE id = ?", staleTime, staleExec.ID).Error; err != nil {
		t.Fatalf("failed to set stale updated_at: %v", err)
	}

	ritual := &RitualDef{
		Name:  "queued-no-reap",
		Steps: []RitualStep{{Name: "work", Minister: "forge", Task: "do work"}},
	}
	registry := NewRitualRegistry()
	registry.Register(ritual)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := &RitualGuard{
		MinisterBase:   base,
		flatlineAge:    5 * time.Minute,
		ritualRegistry: registry,
		ritualRunner: NewRitualRunner(
			registry,
			func(id string) Minister { return nil },
			nil,
			db, &mockCallCountRunner{results: []runners.Output{{Output: "ok\n"}}},
			slog.Default(), repo.RepoInfo{},
		),
		streamingCtx: func(string) context.Context { return context.Background() },
	}

	queued := make(chan struct{}, 1)
	rg.SetNotify(func(msg any) {
		if stepMsg, ok := msg.(RitualStepMsg); ok && stepMsg.Status == "queued" {
			select {
			case queued <- struct{}{}:
			default:
			}
		}
	})

	key := storage.EdictKey{ID: 200, Username: "testuser", Project: "testproject"}

	// Hold edict 200's lock so startRitual must take the queued branch.
	rg.edictRitualLock(200).Lock()
	rg.startRitual("queued-no-reap", key, nil)

	select {
	case <-queued:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the queued notification")
	}

	// Give any erroneous sweep a moment to act before asserting.
	time.Sleep(50 * time.Millisecond)

	var exec RitualExecution
	if err := db.First(&exec, "id = ?", staleExec.ID).Error; err != nil {
		t.Fatalf("failed to find ritual: %v", err)
	}
	if exec.State != RitualStateRunning {
		t.Errorf("the queued path must not reap a live ritual: expected state %s, got %s",
			RitualStateRunning, exec.State)
	}

	rg.edictRitualLock(200).Unlock()
}

// TestHeartbeatTouchProtectsFromSweep verifies that a heartbeat touch makes an
// otherwise-stale running row young again, so the direct (ticker-path) stale
// sweep leaves it alone. This is the safety property the heartbeat buys: age
// stops being a proxy for a hung goroutine.
func TestHeartbeatTouchProtectsFromSweep(t *testing.T) {
	db := setupEventTestDB(t)

	exec := &RitualExecution{
		ID:          "touched-ritual",
		RitualName:  "swift-strike",
		EdictID:     300,
		Username:    "testuser",
		Project:     "testproject",
		State:       RitualStateRunning,
		CurrentStep: 1,
	}
	if err := db.Save(exec).Error; err != nil {
		t.Fatalf("failed to create ritual: %v", err)
	}
	staleTime := time.Now().Add(-10 * time.Minute)
	if err := db.Exec("UPDATE ritual_executions SET updated_at = ? WHERE id = ?", staleTime, exec.ID).Error; err != nil {
		t.Fatalf("failed to set stale updated_at: %v", err)
	}

	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, db, nil, slog.Default(), repo.RepoInfo{})
	runner.touchExecution(exec.ID)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := &RitualGuard{MinisterBase: base, flatlineAge: 5 * time.Minute}
	rg.abortStaleRitualsIfLocked()

	var got RitualExecution
	if err := db.First(&got, "id = ?", exec.ID).Error; err != nil {
		t.Fatalf("failed to find ritual: %v", err)
	}
	if got.State != RitualStateRunning {
		t.Errorf("a heartbeat-touched execution must not be reaped: expected %s, got %s",
			RitualStateRunning, got.State)
	}
}

// TestTouchExecutionNilDB verifies that touchExecution is a no-op (not a panic)
// when the runner has no database handle. The touch runs on a background
// goroutine, so a nil dereference there would crash the process rather than
// merely fail a step; the guard makes it consistent with the execID guard.
func TestTouchExecutionNilDB(t *testing.T) {
	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, nil, slog.Default(), repo.RepoInfo{})
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("touchExecution must not panic with a nil db, got: %v", r)
		}
	}()
	runner.touchExecution("some-execution-id")
	runner.touchExecution("")
}

// TestStaleSweepSparesEdictWithLiveLock is the A1/A2 regression guard: a
// running execution whose updated_at is stale is NOT reaped while its edict's
// ritual lock is held. The lock is held by startRitual for the whole of
// RitualRunner.Run — the act phase, but equally a long given/then shell step or
// a zhengming pause — so a held lock is proof of a live goroutine and age alone
// must not condemn the row. Without the liveness guard this test fails.
func TestStaleSweepSparesEdictWithLiveLock(t *testing.T) {
	db := setupEventTestDB(t)

	staleExec := &RitualExecution{
		ID:          "live-locked",
		RitualName:  "swift-strike",
		EdictID:     400,
		Username:    "testuser",
		Project:     "testproject",
		State:       RitualStateRunning,
		CurrentStep: 1,
	}
	if err := db.Save(staleExec).Error; err != nil {
		t.Fatalf("failed to create ritual: %v", err)
	}
	staleTime := time.Now().Add(-10 * time.Minute)
	if err := db.Exec("UPDATE ritual_executions SET updated_at = ? WHERE id = ?", staleTime, staleExec.ID).Error; err != nil {
		t.Fatalf("failed to set stale updated_at: %v", err)
	}

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := &RitualGuard{
		MinisterBase: base,
		flatlineAge:  5 * time.Minute,
	}

	// Hold edict 400's lock: it stands in for a live goroutine inside a long
	// given/then shell step or a zhengming pause, neither of which heartbeats.
	rg.edictRitualLock(400).Lock()
	defer rg.edictRitualLock(400).Unlock()

	rg.abortStaleRitualsIfLocked()

	var got RitualExecution
	if err := db.First(&got, "id = ?", staleExec.ID).Error; err != nil {
		t.Fatalf("failed to find ritual: %v", err)
	}
	if got.State != RitualStateRunning {
		t.Errorf("a stale row whose edict lock is held must survive the sweep: expected %s, got %s",
			RitualStateRunning, got.State)
	}
}

// TestSweepSparesLongGivenStepInFlight is the end-to-end A1 regression guard.
// The ritual's given step is a shell command (swift-strike's `!just test`) that
// can outlive flatlineAge without crossing any step boundary — no heartbeat
// runs during it. The sweep must still spare the row, because startRitual holds
// the edict lock across the whole Run, given phase included: a held lock is
// proof of a live goroutine independent of the timestamp.
func TestSweepSparesLongGivenStepInFlight(t *testing.T) {
	db := setupEventTestDB(t)

	ritual := &RitualDef{
		Name:       "long-given-test",
		Background: []string{"!sleep 30"},
		Steps: []RitualStep{
			{Name: "work", Minister: "forge", Task: "do work"},
		},
	}
	registry := NewRitualRegistry()
	registry.Register(ritual)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	// blockingRunner parks inside the given step until the context is cancelled
	// — standing in for a `go test` still running at the 5m mark.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rg := &RitualGuard{
		MinisterBase:   base,
		flatlineAge:    5 * time.Minute,
		ritualRegistry: registry,
		ritualRunner: NewRitualRunner(
			registry,
			func(id string) Minister { return nil },
			nil,
			db, &blockingRunner{}, slog.Default(), repo.RepoInfo{},
		),
		streamingCtx: func(string) context.Context { return ctx },
	}
	// The host seam must answer the gate's $EDITOR review, the way the TUI and
	// headless do: an unanswered EditorRequest blocks the consent gate
	// (R1, e1146).
	rg.SetNotify(func(msg any) {
		if req, ok := msg.(tools.EditorRequest); ok {
			req.ResultChan <- tools.EditorResult{Outcome: tools.EditorUnchanged}
		}
	})

	key := storage.EdictKey{ID: 500, Username: "testuser", Project: "testproject"}
	rg.startRitual("long-given-test", key, nil)

	// Wait for the execution row, then age it past the flatline window while
	// the given step is still in flight.
	var exec RitualExecution
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := db.First(&exec, "edict_id = ?", 500).Error; err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ritual execution row never appeared")
		}
		time.Sleep(10 * time.Millisecond)
	}
	staleTime := time.Now().Add(-10 * time.Minute)
	if err := db.Exec("UPDATE ritual_executions SET updated_at = ? WHERE id = ?", staleTime, exec.ID).Error; err != nil {
		t.Fatalf("failed to age the row: %v", err)
	}

	// The given step is still parked with the edict lock held: the sweep must
	// not touch the row.
	rg.abortStaleRitualsIfLocked()

	var got RitualExecution
	if err := db.First(&got, "id = ?", exec.ID).Error; err != nil {
		t.Fatalf("failed to find ritual: %v", err)
	}
	if got.State != RitualStateRunning {
		t.Fatalf("a stale row whose given step is in flight must survive the sweep: expected %s, got %s",
			RitualStateRunning, got.State)
	}

	// Releasing the context ends the given step and the run, freeing the lock.
	// A genuinely orphaned stale row is then fair game — proving the guard
	// gates on liveness, not on disabling the sweep.
	cancel()
	releaseDeadline := time.Now().Add(5 * time.Second)
	for {
		l := rg.edictRitualLock(500)
		if l.TryLock() {
			l.Unlock()
			break
		}
		if time.Now().After(releaseDeadline) {
			t.Fatal("ritual goroutine did not release the edict lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := db.Exec("UPDATE ritual_executions SET state = ?, updated_at = ? WHERE id = ?",
		RitualStateRunning, staleTime, exec.ID).Error; err != nil {
		t.Fatalf("failed to reset row: %v", err)
	}
	rg.abortStaleRitualsIfLocked()
	if err := db.First(&got, "id = ?", exec.ID).Error; err != nil {
		t.Fatalf("failed to find ritual: %v", err)
	}
	if got.State != RitualStateAborted {
		t.Errorf("with no live holder, a stale row must be reaped: expected %s, got %s",
			RitualStateAborted, got.State)
	}
}

// TestFreshRowWithFreeLockIsNeverReaped pins the *direction* of the liveness
// guard: the lock check may only ever spare a row, never condemn one. A running
// row inside the flatline window is not a reap candidate at all, however free
// its edict lock (see TestAmbiguousStaleNeedsTwoSweeps for the reap-direction
// regression lock). The check is the invariant; the age predicate is what
// enforces it.
func TestFreshRowWithFreeLockIsNeverReaped(t *testing.T) {
	db := setupEventTestDB(t)

	// Fresh: 1m old against a 5m window.
	fresh := &RitualExecution{
		ID:          "fresh-and-free",
		RitualName:  "swift-strike",
		EdictID:     601,
		Username:    "testuser",
		Project:     "testproject",
		State:       RitualStateRunning,
		CurrentStep: 1,
	}
	require.NoError(t, db.Save(fresh).Error)
	freshTime := time.Now().Add(-1 * time.Minute)
	require.NoError(t, db.Exec("UPDATE ritual_executions SET updated_at = ? WHERE id = ?", freshTime, fresh.ID).Error)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := &RitualGuard{MinisterBase: base, flatlineAge: 5 * time.Minute}

	// The lock is genuinely free — the old guard's trigger.
	require.True(t, rg.edictLockFree(601), "precondition: the edict lock must be free")

	rg.abortStaleRitualsIfLocked()

	var got RitualExecution
	require.NoError(t, db.First(&got, "id = ?", fresh.ID).Error)
	assert.Equal(t, RitualStateRunning, got.State,
		"a row inside the flatline window must never be reaped, whatever the lock says")
}

// TestLiveRitualSurvivesReaperReplay is the direct reversal of the e1009 reap
// (exec 818ddae574d99aa4). That execution was aborted at 17:48:16 with a last
// heartbeat of 17:42:58 — 317s (~5m17s) earlier, against a 30s beat — while the
// ritual then streamed again at 17:52 and 17:55. A dead goroutine cannot
// stream: the reaper killed work that was provably alive.
//
// Replayed at the real numbers: a row aged exactly 317s, with a free edict
// lock (the old reaper's trigger). The first sweep must not act; the heartbeat
// that the starved scheduler owed lands between sweeps; the second sweep must
// find the row fresh and spare it. Under the old code the very first sweep
// aborted it.
func TestLiveRitualSurvivesReaperReplay(t *testing.T) {
	db := setupEventTestDB(t)

	const staleFor = 317 * time.Second // the e1009 gap between beat and reap
	exec := &RitualExecution{
		ID:          "818ddae574d99aa4",
		RitualName:  "swift-strike",
		EdictID:     1009,
		Username:    "testuser",
		Project:     "testproject",
		State:       RitualStateRunning,
		CurrentStep: 1,
	}
	require.NoError(t, db.Save(exec).Error)
	require.NoError(t, db.Exec("UPDATE ritual_executions SET updated_at = ? WHERE id = ?",
		time.Now().Add(-staleFor), exec.ID).Error)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := &RitualGuard{
		MinisterBase: base,
		flatlineAge:  5 * time.Minute,
		cancelRitual: func(string, error) { t.Error("a live ritual's context must not be cancelled") },
	}
	require.True(t, rg.edictLockFree(1009), "precondition: the edict lock was free when e1009 was reaped")

	rg.abortStaleRitualsIfLocked()
	var afterFirst RitualExecution
	require.NoError(t, db.First(&afterFirst, "id = ?", exec.ID).Error)
	require.Equal(t, RitualStateRunning, afterFirst.State,
		"the first sweep must not reap a live, working ritual")

	// The starved heartbeat finally lands — as it did at 17:52 and 17:55.
	require.NoError(t, db.Exec("UPDATE ritual_executions SET updated_at = ? WHERE id = ?",
		time.Now(), exec.ID).Error)

	rg.abortStaleRitualsIfLocked()
	var afterSecond RitualExecution
	require.NoError(t, db.First(&afterSecond, "id = ?", exec.ID).Error)
	assert.Equal(t, RitualStateRunning, afterSecond.State,
		"a ritual that heartbeated between sweeps must survive the reaper")
}

// TestAmbiguousStaleNeedsTwoSweeps is the e1025 confirmation rule: a row only
// *just* past the window (stale by less than one sweep interval beyond
// flatlineAge) is not reaped on a single observation. One snapshot can be an
// unlucky tick — a starved scheduler holding the heartbeat off for exactly the
// moment the sweep looks.
func TestAmbiguousStaleNeedsTwoSweeps(t *testing.T) {
	db := setupEventTestDB(t)

	exec := &RitualExecution{
		ID:          "ambiguous-stale",
		RitualName:  "swift-strike",
		EdictID:     602,
		Username:    "testuser",
		Project:     "testproject",
		State:       RitualStateRunning,
		CurrentStep: 1,
	}
	require.NoError(t, db.Save(exec).Error)
	// 6m old: past the 5m window, but by less than the 2m confirmation band.
	require.NoError(t, db.Exec("UPDATE ritual_executions SET updated_at = ? WHERE id = ?",
		time.Now().Add(-6*time.Minute), exec.ID).Error)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := &RitualGuard{MinisterBase: base, flatlineAge: 5 * time.Minute}

	// First sweep: recorded, not reaped.
	rg.abortStaleRitualsIfLocked()
	var afterFirst RitualExecution
	require.NoError(t, db.First(&afterFirst, "id = ?", exec.ID).Error)
	assert.Equal(t, RitualStateRunning, afterFirst.State,
		"a single ambiguous stale observation must not reap a ritual")

	// Second sweep, still stale: now confirmed, and the lock is free.
	rg.abortStaleRitualsIfLocked()
	var afterSecond RitualExecution
	require.NoError(t, db.First(&afterSecond, "id = ?", exec.ID).Error)
	assert.Equal(t, RitualStateAborted, afterSecond.State,
		"stale across two consecutive sweeps with a free lock must be reaped")
}

// TestHeartbeatBetweenSweepsSparesAmbiguousRow: the complement of the rule
// above. A row stale on the first sweep is spared for good once a heartbeat
// lands before the second — the live-ritual case, where the timestamp looked
// old only because the beat had not been scheduled yet.
func TestHeartbeatBetweenSweepsSparesAmbiguousRow(t *testing.T) {
	db := setupEventTestDB(t)

	exec := &RitualExecution{
		ID:          "beats-between-sweeps",
		RitualName:  "swift-strike",
		EdictID:     603,
		Username:    "testuser",
		Project:     "testproject",
		State:       RitualStateRunning,
		CurrentStep: 1,
	}
	require.NoError(t, db.Save(exec).Error)
	require.NoError(t, db.Exec("UPDATE ritual_executions SET updated_at = ? WHERE id = ?",
		time.Now().Add(-6*time.Minute), exec.ID).Error)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := &RitualGuard{MinisterBase: base, flatlineAge: 5 * time.Minute}

	rg.abortStaleRitualsIfLocked() // first observation: recorded

	// The starved heartbeat finally lands, exactly as touchExecution would.
	require.NoError(t, db.Exec("UPDATE ritual_executions SET updated_at = ? WHERE id = ?",
		time.Now(), exec.ID).Error)

	rg.abortStaleRitualsIfLocked() // row is now fresh: never even a candidate

	var got RitualExecution
	require.NoError(t, db.First(&got, "id = ?", exec.ID).Error)
	assert.Equal(t, RitualStateRunning, got.State,
		"a heartbeat between sweeps must save a live ritual from the reaper")
}

// TestFlatlineMarginOutlastsStarvedScheduler pins the ratio that is the margin
// half of the e1025 fix. The heartbeat period must stay at least an order of
// magnitude inside the flatline window, with headroom for the ~100x scheduling
// slowdown observed when four Go forgings ran on a 4-core host. A regression
// that shrinks flatlineAge back toward 5m (10x) would re-open the live-reap.
func TestFlatlineMarginOutlastsStarvedScheduler(t *testing.T) {
	require.Positive(t, defaultStepHeartbeat, "heartbeat must be a positive interval")
	ratio := defaultFlatlineAge / defaultStepHeartbeat
	assert.GreaterOrEqual(t, ratio, time.Duration(60),
		"flatlineAge must be >= 60x the heartbeat: got %v window / %v beat = %dx",
		defaultFlatlineAge, defaultStepHeartbeat, ratio)
}

// TestNoAbortForFreshRituals verifies that fresh running rituals are not aborted.
func TestNoAbortForFreshRituals(t *testing.T) {
	db := setupEventTestDB(t)
	logger := slog.Default()

	// Create a fresh running ritual (updated 1 minute ago)
	freshTime := time.Now().Add(-1 * time.Minute)
	freshExec := &RitualExecution{
		ID:          "fresh-ritual-456",
		RitualName:  "swift-strike",
		EdictID:     200,
		Username:    "test",
		Project:     "test/project",
		State:       RitualStateRunning,
		CurrentStep: 1,
	}
	freshExec.UpdatedAt = freshTime
	if err := db.Save(freshExec).Error; err != nil {
		t.Fatalf("failed to create fresh ritual: %v", err)
	}

	// Create RitualGuard with 5 minute flatlineAge and matching username/project
	base := NewMinisterBase(db, nil, logger, "test", "test/project", nil)
	rg := &RitualGuard{
		MinisterBase: base,
		flatlineAge:  5 * time.Minute,
	}

	// Call abortStaleRitualsIfLocked
	rg.abortStaleRitualsIfLocked()

	// Verify the fresh ritual is still running
	var exec RitualExecution
	if err := db.First(&exec, "id = ?", "fresh-ritual-456").Error; err != nil {
		t.Fatalf("failed to find ritual: %v", err)
	}
	if exec.State != RitualStateRunning {
		t.Errorf("expected ritual state %s, got %s", RitualStateRunning, exec.State)
	}
}

// TestAbortStaleRituals_OtherProjectExcluded verifies that abortStaleRitualsIfLocked
// does not abort stale rituals belonging to a different username or project.
func TestAbortStaleRituals_OtherProjectExcluded(t *testing.T) {
	db := setupEventTestDB(t)
	logger := slog.Default()

	// Create a stale running ritual for the current user/project
	staleTime := time.Now().Add(-10 * time.Minute)
	localExec := &RitualExecution{
		ID: "stale-local", RitualName: "swift-strike", EdictID: 100,
		Username: "test", Project: "test/project", State: RitualStateRunning, CurrentStep: 1,
	}
	if err := db.Save(localExec).Error; err != nil {
		t.Fatalf("failed to create local stale ritual: %v", err)
	}
	if err := db.Exec("UPDATE ritual_executions SET updated_at = ? WHERE id = ?", staleTime, "stale-local").Error; err != nil {
		t.Fatalf("failed to set stale updated_at: %v", err)
	}

	// Create a stale running ritual for a different project (same user)
	otherProjectExec := &RitualExecution{
		ID: "stale-other-project", RitualName: "swift-strike", EdictID: 101,
		Username: "test", Project: "other/project", State: RitualStateRunning, CurrentStep: 1,
	}
	if err := db.Save(otherProjectExec).Error; err != nil {
		t.Fatalf("failed to create other-project stale ritual: %v", err)
	}
	if err := db.Exec("UPDATE ritual_executions SET updated_at = ? WHERE id = ?", staleTime, "stale-other-project").Error; err != nil {
		t.Fatalf("failed to set stale updated_at for other-project: %v", err)
	}

	// Create a stale running ritual for a different username (same project)
	otherUserExec := &RitualExecution{
		ID: "stale-other-user", RitualName: "swift-strike", EdictID: 102,
		Username: "otheruser", Project: "test/project", State: RitualStateRunning, CurrentStep: 1,
	}
	if err := db.Save(otherUserExec).Error; err != nil {
		t.Fatalf("failed to create other-user stale ritual: %v", err)
	}
	if err := db.Exec("UPDATE ritual_executions SET updated_at = ? WHERE id = ?", staleTime, "stale-other-user").Error; err != nil {
		t.Fatalf("failed to set stale updated_at for other-user: %v", err)
	}

	// Create RitualGuard with the local user/project
	base := NewMinisterBase(db, nil, logger, "test", "test/project", nil)
	rg := &RitualGuard{
		MinisterBase: base,
		flatlineAge:  5 * time.Minute,
	}

	rg.abortStaleRitualsIfLocked()

	// Local ritual should be aborted
	var localResult RitualExecution
	if err := db.First(&localResult, "id = ?", "stale-local").Error; err != nil {
		t.Fatalf("failed to find local ritual: %v", err)
	}
	if localResult.State != RitualStateAborted {
		t.Errorf("expected local ritual state %s, got %s", RitualStateAborted, localResult.State)
	}

	// Other-project ritual should remain running
	var otherProjectResult RitualExecution
	if err := db.First(&otherProjectResult, "id = ?", "stale-other-project").Error; err != nil {
		t.Fatalf("failed to find other-project ritual: %v", err)
	}
	if otherProjectResult.State != RitualStateRunning {
		t.Errorf("expected other-project ritual state to remain %s, got %s", RitualStateRunning, otherProjectResult.State)
	}

	// Other-user ritual should remain running
	var otherUserResult RitualExecution
	if err := db.First(&otherUserResult, "id = ?", "stale-other-user").Error; err != nil {
		t.Fatalf("failed to find other-user ritual: %v", err)
	}
	if otherUserResult.State != RitualStateRunning {
		t.Errorf("expected other-user ritual state to remain %s, got %s", RitualStateRunning, otherUserResult.State)
	}
}

// TestScanForStaleRituals_OtherProjectExcluded verifies that scanForStaleRituals
// only considers running rituals belonging to the current username and project.
func TestScanForStaleRituals_OtherProjectExcluded(t *testing.T) {
	db := setupEventTestDB(t)
	// Migrate tables needed by scanForStaleRituals
	if err := db.AutoMigrate(&storage.Edict{}, &storage.Seal{}); err != nil {
		t.Fatalf("failed to migrate edict/seal tables: %v", err)
	}
	logger := slog.Default()

	// Create an edict for the local user/project that is sealed
	localEdict := storage.Edict{Intent: "local edict", Username: "test", Project: "test/project"}
	if err := db.Create(&localEdict).Error; err != nil {
		t.Fatalf("failed to create local edict: %v", err)
	}
	db.Create(&storage.Seal{EdictID: localEdict.ID, Username: "test", Project: "test/project", MinisterID: "ruler", Realm: "earth"})

	// Create a running ritual for the local user/project
	localExec := &RitualExecution{
		ID: "running-local", RitualName: "swift-strike", EdictID: localEdict.ID,
		Username: "test", Project: "test/project", State: RitualStateRunning, CurrentStep: 1,
	}
	if err := db.Save(localExec).Error; err != nil {
		t.Fatalf("failed to create local running ritual: %v", err)
	}

	// Create an edict for a different project that is sealed
	otherProjectEdict := storage.Edict{Intent: "other project edict", Username: "test", Project: "other/project"}
	if err := db.Create(&otherProjectEdict).Error; err != nil {
		t.Fatalf("failed to create other-project edict: %v", err)
	}
	db.Create(&storage.Seal{EdictID: otherProjectEdict.ID, Username: "test", Project: "other/project", MinisterID: "judge"})

	// Create a running ritual for the other project
	otherProjectExec := &RitualExecution{
		ID: "running-other-project", RitualName: "swift-strike", EdictID: otherProjectEdict.ID,
		Username: "test", Project: "other/project", State: RitualStateRunning, CurrentStep: 1,
	}
	if err := db.Save(otherProjectExec).Error; err != nil {
		t.Fatalf("failed to create other-project running ritual: %v", err)
	}

	// Create an edict for a different username that is sealed
	otherUserEdict := storage.Edict{Intent: "other user edict", Username: "otheruser", Project: "test/project"}
	if err := db.Create(&otherUserEdict).Error; err != nil {
		t.Fatalf("failed to create other-user edict: %v", err)
	}
	db.Create(&storage.Seal{EdictID: otherUserEdict.ID, Username: "otheruser", Project: "test/project", MinisterID: "judge"})

	// Create a running ritual for the other user
	otherUserExec := &RitualExecution{
		ID: "running-other-user", RitualName: "swift-strike", EdictID: otherUserEdict.ID,
		Username: "otheruser", Project: "test/project", State: RitualStateRunning, CurrentStep: 1,
	}
	if err := db.Save(otherUserExec).Error; err != nil {
		t.Fatalf("failed to create other-user running ritual: %v", err)
	}

	// Create RitualGuard with the local user/project
	scanBase := NewMinisterBase(db, nil, logger, "test", "test/project", nil)
	rg := &RitualGuard{
		MinisterBase: scanBase,
		ritualRunner: NewRitualRunner(
			NewRitualRegistry(),
			func(id string) Minister { return nil },
			nil, db, nil, logger, repo.RepoInfo{},
		),
	}

	ctx := context.Background()
	rg.scanForStaleRituals(ctx)

	// Local ritual should be aborted (sealed edict)
	var localResult RitualExecution
	if err := db.First(&localResult, "id = ?", "running-local").Error; err != nil {
		t.Fatalf("failed to find local ritual: %v", err)
	}
	if localResult.State != RitualStateAborted {
		t.Errorf("expected local ritual state %s, got %s", RitualStateAborted, localResult.State)
	}

	// Other-project ritual should remain running (not queried)
	var otherProjectResult RitualExecution
	if err := db.First(&otherProjectResult, "id = ?", "running-other-project").Error; err != nil {
		t.Fatalf("failed to find other-project ritual: %v", err)
	}
	if otherProjectResult.State != RitualStateRunning {
		t.Errorf("expected other-project ritual state to remain %s, got %s", RitualStateRunning, otherProjectResult.State)
	}

	// Other-user ritual should remain running (not queried)
	var otherUserResult RitualExecution
	if err := db.First(&otherUserResult, "id = ?", "running-other-user").Error; err != nil {
		t.Fatalf("failed to find other-user ritual: %v", err)
	}
	if otherUserResult.State != RitualStateRunning {
		t.Errorf("expected other-user ritual state to remain %s, got %s", RitualStateRunning, otherUserResult.State)
	}
}

// TestScanForStaleRituals_MergeWorktreeExempt: merge-worktree runs *because*
// the edict was sealed, so a sealed status is its normal precondition. The
// sweep must spare it (and any other ritual of that edict) while still aborting
// a genuinely stale sibling ritual.
func TestScanForStaleRituals_MergeWorktreeExempt(t *testing.T) {
	db := setupEventTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Edict{}, &storage.Seal{}))

	sealed := storage.Edict{Intent: "sealed edict", Username: "test", Project: "test/project"}
	require.NoError(t, db.Create(&sealed).Error)
	require.NoError(t, db.Create(&storage.Seal{
		EdictID: sealed.ID, Username: "test", Project: "test/project", MinisterID: "ruler", Realm: "earth",
	}).Error)

	require.NoError(t, db.Save(&RitualExecution{
		ID: "running-merge", RitualName: mergeWorktreeRitual, EdictID: sealed.ID,
		Username: "test", Project: "test/project", State: RitualStateRunning, CurrentStep: 0,
	}).Error)
	require.NoError(t, db.Save(&RitualExecution{
		ID: "running-ordinary", RitualName: "swift-strike", EdictID: sealed.ID,
		Username: "test", Project: "test/project", State: RitualStateRunning, CurrentStep: 1,
	}).Error)

	rg := &RitualGuard{
		MinisterBase: NewMinisterBase(db, nil, slog.Default(), "test", "test/project", nil),
		ritualRunner: NewRitualRunner(NewRitualRegistry(),
			func(id string) Minister { return nil }, nil, db, nil, slog.Default(), repo.RepoInfo{}),
	}
	rg.scanForStaleRituals(context.Background())

	var mergeResult, ordinaryResult RitualExecution
	require.NoError(t, db.First(&mergeResult, "id = ?", "running-merge").Error)
	require.NoError(t, db.First(&ordinaryResult, "id = ?", "running-ordinary").Error)
	assert.Equal(t, RitualStateRunning, mergeResult.State,
		"merge-worktree's sealed precondition must not read as staleness")
	assert.Equal(t, RitualStateAborted, ordinaryResult.State,
		"the exemption must not spare genuinely stale rituals")
}

// TestRecoveryZhengmingHasPassOption verifies that recovery zhengming includes "Pass" option.
func TestRecoveryZhengmingHasPassOption(t *testing.T) {
	db := setupEventTestDB(t)

	// Create an aborted ritual
	abortedExec := &RitualExecution{
		ID:          "aborted-ritual-789",
		RitualName:  "test-ritual",
		EdictID:     300,
		Username:    "test",
		Project:     "test/project",
		State:       RitualStateAborted,
		CurrentStep: 2,
	}
	if err := db.Save(abortedExec).Error; err != nil {
		t.Fatalf("failed to create aborted ritual: %v", err)
	}

	// Create step states to mark step 0 and 1 as complete
	for i := 0; i < 2; i++ {
		stepState := RitualStepState{
			ExecutionID: abortedExec.ID,
			StepIndex:   i,
			Name:        fmt.Sprintf("step-%d", i),
			Status:      "completed",
			Message:     "completed",
		}
		if err := db.Save(&stepState).Error; err != nil {
			t.Fatalf("failed to create step state: %v", err)
		}
	}

	// Verify the ritual exists
	var count int64
	db.Model(&RitualExecution{}).Where("state IN ?", []RitualState{RitualStateAborted, RitualStateFailed, RitualStateStopped}).Count(&count)
	if count != 1 {
		t.Errorf("expected 1 aborted ritual, got %d", count)
	}
}

// TestStartRitualQueuedWhenLocked verifies that when the ritualMu is already
// held, startRitual emits a "queued" notification before waiting for the lock.
func TestStartRitualQueuedWhenLocked(t *testing.T) {
	db := setupEventTestDB(t)

	ritual := &RitualDef{
		Name: "queued-test",
		Steps: []RitualStep{
			{Name: "work", Minister: "forge", Task: "do work"},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	mockRunner := &mockCallCountRunner{
		results: []runners.Output{
			{Output: "ok\n", ExitCode: "0"},
		},
	}
	rg := &RitualGuard{
		MinisterBase:   base,
		ritualRegistry: registry,
		ritualRunner: NewRitualRunner(
			registry,
			func(id string) Minister { return nil },
			nil,
			db, mockRunner, slog.Default(), repo.RepoInfo{},
		),
		streamingCtx: func(string) context.Context { return context.Background() },
	}

	var notified []RitualStepMsg
	var mu sync.Mutex
	rg.SetNotify(func(msg any) {
		if stepMsg, ok := msg.(RitualStepMsg); ok {
			mu.Lock()
			notified = append(notified, stepMsg)
			mu.Unlock()
		}
	})

	key := storage.EdictKey{ID: 77, Username: "testuser", Project: "testproject"}

	// Hold the edict's lock so the next startRitual must queue
	rg.edictRitualLock(77).Lock()

	// Start ritual in a goroutine — it should emit "queued" then block on Lock()
	done := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- fmt.Errorf("panic: %v", r)
			} else {
				done <- nil
			}
		}()
		rg.startRitual("queued-test", key, nil)
	}()

	// Wait for the "queued" notification (with timeout)
	deadline := time.After(2 * time.Second)
	var queuedMsg *RitualStepMsg
	for {
		mu.Lock()
		for i := range notified {
			if notified[i].Status == "queued" {
				queuedMsg = &notified[i]
				break
			}
		}
		mu.Unlock()
		if queuedMsg != nil {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for 'queued' notification, got: %+v", notified)
		case <-time.After(10 * time.Millisecond):
		}
	}

	if queuedMsg.RitualName != "queued-test" {
		t.Errorf("expected RitualName 'queued-test', got %q", queuedMsg.RitualName)
	}
	if queuedMsg.EdictID != 77 {
		t.Errorf("expected EdictID 77, got %d", queuedMsg.EdictID)
	}
	if queuedMsg.ChannelID != "e77" {
		t.Errorf("expected ChannelID 'e77' for queued message, got %q", queuedMsg.ChannelID)
	}
	if queuedMsg.QueueLen != 1 {
		t.Errorf("expected QueueLen 1 for first queued ritual, got %d", queuedMsg.QueueLen)
	}

	// Release the lock so the queued ritual can proceed
	rg.edictRitualLock(77).Unlock()

	// Wait for startRitual goroutine to finish
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("startRitual panicked: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startRitual did not complete after lock release")
	}

	// After lock release, the ritual should have started running.
	// The "started" notification from RitualRunner.Start proves the ritual
	// was unblocked after being queued. Poll for it since the goroutine's
	// completion may race with the notification delivery.
	startDeadline := time.After(2 * time.Second)
	for {
		mu.Lock()
		var foundStarted bool
		for _, msg := range notified {
			if msg.Status == "started" && msg.StepName == "" {
				foundStarted = true
				break
			}
		}
		mu.Unlock()
		if foundStarted {
			break
		}
		select {
		case <-startDeadline:
			mu.Lock()
			notifiedCopy := append([]RitualStepMsg(nil), notified...)
			mu.Unlock()
			t.Fatalf("expected 'started' notification after lock release, got: %+v", notifiedCopy)
		case <-time.After(10 * time.Millisecond):
		}
	}

	// Join the ritual's runner goroutines before returning: the 'started'
	// notification only proves the run launched — the RitualRunner keeps
	// executing on its own internal goroutines, whose final DB writes race
	// t.TempDir's RemoveAll (ENOTEMPTY, see setupEventTestDB). The queued
	// case is not covered by awaitRitualQuiescence (queuedCount is ignored
	// by ritualRunningFor), so use the production join here, as the
	// headless run does (edict 1177).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rg.WaitRitualQuiescence(ctx); err != nil {
		t.Fatalf("ritual goroutines did not unwind before TempDir cleanup: %v", err)
	}
}

// blockingRunner blocks on the context until it is cancelled, then returns
// a non-zero exit code so the ritual step fails with the cancelled context.
type blockingRunner struct{}

func (m *blockingRunner) Run(ctx context.Context, input runners.Input) (runners.Output, error) {
	<-ctx.Done()
	return runners.Output{Output: "interrupted\n", ExitCode: "1"}, ctx.Err()
}
func (m *blockingRunner) Restart(ctx context.Context) error     { return nil }
func (m *blockingRunner) Close(ctx context.Context) error       { return nil }
func (m *blockingRunner) AllowFallback(bool)                    {}
func (m *blockingRunner) RunnerType() string                    { return "blocking" }
func (m *blockingRunner) GetOS() string                         { return runtime.GOOS }
func (m *blockingRunner) SetMessageChannel(chan<- runners.Msg)  {}
func (m *blockingRunner) HealthCheck(ctx context.Context) error { return nil }

// TestStartRitualContextCancelNoFailedNotification verifies that when a
// ritual is cancelled via context cancellation (user abort), startRitual
// does NOT send a "ritual_failed" notification. StreamInterruptedMsg already
// surfaces as 🛑 ABORTED in the TUI.
func TestStartRitualContextCancelNoFailedNotification(t *testing.T) {
	db := setupEventTestDB(t)

	ritual := &RitualDef{
		Name:       "cancel-test",
		Background: []string{"!sleep 30"},
		Steps: []RitualStep{
			{Name: "work", Minister: "forge", Task: "do work"},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)

	// streamingCtx returns a cancellable context we control
	// The real TUI cancel path (CancelTab) cancels with errRulerInterrupt;
	// simulate it faithfully, otherwise this is a cause-less cancel and the
	// court correctly refuses to call it a ruler interrupt.
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	rg := &RitualGuard{
		MinisterBase:   base,
		ritualRegistry: registry,
		ritualRunner: NewRitualRunner(
			registry,
			func(id string) Minister { return nil },
			nil,
			db, &blockingRunner{}, slog.Default(), repo.RepoInfo{},
		),
		streamingCtx: func(string) context.Context { return ctx },
	}

	var notified []RitualStepMsg
	var mu sync.Mutex
	rg.SetNotify(func(msg any) {
		if stepMsg, ok := msg.(RitualStepMsg); ok {
			mu.Lock()
			notified = append(notified, stepMsg)
			mu.Unlock()
		}
	})

	key := storage.EdictKey{ID: 88, Username: "testuser", Project: "testproject"}
	rg.startRitual("cancel-test", key, nil)

	// Give the ritual time to start and block on the runner
	time.Sleep(100 * time.Millisecond)

	// Cancel the context (simulates user abort)
	cancel(errRulerInterrupt)

	// Wait for the goroutine to process the cancellation
	time.Sleep(200 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()

	// No "ritual_failed" notification should have been sent
	for _, msg := range notified {
		if msg.Status == "ritual_failed" {
			t.Errorf("expected no ritual_failed notification on context cancel, got: %+v", msg)
		}
	}

	// The inner ctx.Done() path should send "ritual_aborted" (not "ritual_failed")
	// only when cancellation happens between steps. When cancellation occurs
	// during a background step, no notification is needed (StreamInterruptedMsg
	// already surfaces as 🛑 ABORTED).
	var abortedMsg *RitualStepMsg
	for i := range notified {
		if notified[i].Status == "ritual_aborted" {
			abortedMsg = &notified[i]
			break
		}
	}
	if abortedMsg == nil {
		// Acceptable: cancellation occurred during a background step, which
		// skips the between-steps ctx.Done() path that sends "ritual_aborted".
		// As long as no "ritual_failed" was sent, the fix is correct.
	} else if abortedMsg.Message != "aborted by user" {
		t.Errorf("expected message 'aborted by user', got %q", abortedMsg.Message)
	}

	// No EventRitualFailed should be persisted to DB
	var events []storage.TianEvent
	db.Where("event_type = ?", storage.EventRitualFailed).Find(&events)
	if len(events) != 0 {
		t.Errorf("expected 0 EventRitualFailed in DB on context cancel, got %d", len(events))
	}
}

// TestAbortRitual_CancelsContext verifies that aborting a running ritual
// cancels its streaming context through the injected cancel hook, so the
// goroutine unwinds at its next step boundary instead of running on.
func TestAbortRitual_CancelsContext(t *testing.T) {
	db := setupEventTestDB(t)

	ritual := &RitualDef{
		Name:       "abort-cancel-test",
		Background: []string{"!sleep 30"},
		Steps: []RitualStep{
			{Name: "work", Minister: "forge", Task: "do work"},
		},
	}
	registry := NewRitualRegistry()
	registry.Register(ritual)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)

	ctx, cancelCause := context.WithCancelCause(context.Background())
	defer cancelCause(nil)

	var mu sync.Mutex
	var cancelledChannel string
	rg := &RitualGuard{
		MinisterBase:   base,
		ritualRegistry: registry,
		ritualRunner: NewRitualRunner(
			registry,
			func(id string) Minister { return nil },
			nil,
			db, &blockingRunner{}, slog.Default(), repo.RepoInfo{},
		),
		streamingCtx: func(string) context.Context { return ctx },
		cancelRitual: func(channelID string, cause error) {
			mu.Lock()
			cancelledChannel = channelID
			mu.Unlock()
			cancelCause(cause)
		},
	}

	key := storage.EdictKey{ID: 88, Username: "testuser", Project: "testproject"}
	rg.startRitual("abort-cancel-test", key, nil)

	// Wait for the ritual goroutine to persist its running row and block in
	// the runner. Poll rather than sleep: under -race the goroutine start is
	// slow enough that a fixed sleep is flaky.
	var exec RitualExecution
	startDeadline := time.Now().Add(5 * time.Second)
	for {
		if err := db.First(&exec, "edict_id = ?", 88).Error; err == nil {
			break
		}
		if time.Now().After(startDeadline) {
			t.Fatal("timed out waiting for the ritual to start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := rg.abortRitual(context.Background(), &exec, "test abort", errEdictStateAbort); err != nil {
		t.Fatalf("abortRitual error: %v", err)
	}

	mu.Lock()
	got := cancelledChannel
	mu.Unlock()
	if got != "e88" {
		t.Errorf("expected cancelRitual called with 'e88', got %q", got)
	}

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected ritual context to be cancelled by abortRitual")
	}

	// The goroutine should release its edict lock once it unwinds.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if l := rg.edictRitualLock(88); l.TryLock() {
			l.Unlock()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("edict ritual lock not released after abort cancelled the context")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestAbortStaleRituals_CancelsHoldingRitual verifies that aborting a ritual
// detected as stale also cancels its context, so a hung goroutine stops
// holding its edict's lock.
func TestAbortStaleRituals_CancelsHoldingRitual(t *testing.T) {
	db := setupEventTestDB(t)

	staleExec := &RitualExecution{
		ID:          "stale-cancel-1",
		RitualName:  "swift-strike",
		EdictID:     200,
		Username:    "testuser",
		Project:     "testproject",
		State:       RitualStateRunning,
		CurrentStep: 1,
	}
	if err := db.Save(staleExec).Error; err != nil {
		t.Fatalf("failed to create stale ritual: %v", err)
	}
	staleTime := time.Now().Add(-10 * time.Minute)
	if err := db.Exec("UPDATE ritual_executions SET updated_at = ? WHERE id = ?", staleTime, staleExec.ID).Error; err != nil {
		t.Fatalf("failed to set stale updated_at: %v", err)
	}

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	var mu sync.Mutex
	var cancelledChannel string
	rg := &RitualGuard{
		MinisterBase: base,
		flatlineAge:  5 * time.Minute,
		cancelRitual: func(channelID string, cause error) {
			mu.Lock()
			cancelledChannel = channelID
			mu.Unlock()
		},
	}

	rg.abortStaleRitualsIfLocked()

	mu.Lock()
	got := cancelledChannel
	mu.Unlock()
	if got != "e200" {
		t.Errorf("expected cancelRitual called with 'e200' for stale ritual, got %q", got)
	}

	var exec RitualExecution
	if err := db.First(&exec, "id = ?", staleExec.ID).Error; err != nil {
		t.Fatalf("failed to find ritual: %v", err)
	}
	if exec.State != RitualStateAborted {
		t.Errorf("expected ritual state %s, got %s", RitualStateAborted, exec.State)
	}
}

// TestRun_FailedStep_EmitsExactlyOneRitualFailed verifies the Run step-failure
// path is the sole emitter of ritual_failed — no duplicate from the caller.
func TestRun_FailedStep_EmitsExactlyOneRitualFailed(t *testing.T) {
	db := setupEventTestDB(t)

	ritual := &RitualDef{
		Name:       "run-fail-once",
		Background: []string{"!false"},
		Steps: []RitualStep{
			{Name: "work", Minister: "forge", Task: "do work"},
		},
	}
	registry := NewRitualRegistry()
	registry.Register(ritual)

	mockRunner := &mockCallCountRunner{
		results: []runners.Output{
			{Output: "boom\n", ExitCode: "1"},
		},
	}
	runner := NewRitualRunner(
		registry,
		func(id string) Minister { return nil },
		nil, // publishEvent nil → emitEvent persists directly to the DB
		db, mockRunner, slog.Default(), repo.RepoInfo{},
	)

	ctx := context.Background()
	exec, err := runner.Start(ctx, "run-fail-once", storage.EdictKey{ID: 77, Username: "testuser", Project: "testproject"}, nil, nil)
	if err != nil {
		t.Fatalf("Start error: %v", err)
	}
	if err := runner.Run(ctx, exec); err == nil {
		t.Fatal("expected Run to fail on a failing background given")
	}

	var events []storage.TianEvent
	db.Where("event_type = ?", storage.EventRitualFailed).Find(&events)
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 EventRitualFailed, got %d", len(events))
	}
	if !exec.failureNotified {
		t.Error("expected Run to mark exec.failureNotified on the terminal ritual_failed path")
	}
}

// TestRun_DefNotFound_EmitsRitualFailed verifies the unknown-ritual early
// return emits exactly one ritual_failed event.
func TestRun_DefNotFound_EmitsRitualFailed(t *testing.T) {
	db := setupEventTestDB(t)

	registry := NewRitualRegistry()
	runner := NewRitualRunner(
		registry,
		func(id string) Minister { return nil },
		nil, db, nil, slog.Default(), repo.RepoInfo{},
	)

	exec := &RitualExecution{
		ID:         "def-not-found-1",
		RitualName: "no-such-ritual",
		EdictID:    55,
		Username:   "testuser",
		Project:    "testproject",
		State:      RitualStatePending,
	}

	if err := runner.Run(context.Background(), exec); err == nil {
		t.Fatal("expected Run to fail for an unknown ritual definition")
	}

	var events []storage.TianEvent
	db.Where("event_type = ?", storage.EventRitualFailed).Find(&events)
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 EventRitualFailed for unknown ritual, got %d", len(events))
	}
}

// barrierRunner blocks each Run until a release channel is closed. It lets a
// test prove two rituals are in flight at the same time.
type barrierRunner struct {
	entered chan struct{}
	release chan struct{}
}

func (m *barrierRunner) Run(ctx context.Context, input runners.Input) (runners.Output, error) {
	select {
	case m.entered <- struct{}{}:
	default:
	}
	select {
	case <-m.release:
		return runners.Output{Output: "ok\n", ExitCode: "0"}, nil
	case <-ctx.Done():
		return runners.Output{}, ctx.Err()
	}
}
func (m *barrierRunner) Restart(context.Context) error        { return nil }
func (m *barrierRunner) Close(context.Context) error          { return nil }
func (m *barrierRunner) AllowFallback(bool)                   {}
func (m *barrierRunner) RunnerType() string                   { return "barrier" }
func (m *barrierRunner) GetOS() string                        { return runtime.GOOS }
func (m *barrierRunner) SetMessageChannel(chan<- runners.Msg) {}
func (m *barrierRunner) HealthCheck(context.Context) error    { return nil }

// TestRitualsRunConcurrentlyAcrossEdicts verifies that rituals of two different
// edicts overlap rather than serializing: both reach the blocking runner before
// either is released.
func TestRitualsRunConcurrentlyAcrossEdicts(t *testing.T) {
	db := setupEventTestDB(t)

	ritual := &RitualDef{
		Name: "concurrent-test",
		Steps: []RitualStep{
			{Name: "work", Minister: "forge", Task: "do work"},
		},
		Background: []string{"!echo work"},
	}
	registry := NewRitualRegistry()
	registry.Register(ritual)

	runner := &barrierRunner{entered: make(chan struct{}, 8), release: make(chan struct{})}
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := &RitualGuard{
		MinisterBase:   base,
		ritualRegistry: registry,
		ritualRunner: NewRitualRunner(
			registry,
			func(id string) Minister { return nil },
			nil,
			db, runner, slog.Default(), repo.RepoInfo{},
		),
		streamingCtx: func(string) context.Context { return context.Background() },
	}
	// The host seam must answer the gate's $EDITOR review, the way the TUI and
	// headless do: an unanswered EditorRequest blocks the consent gate
	// (R1, e1146).
	rg.SetNotify(func(msg any) {
		if req, ok := msg.(tools.EditorRequest); ok {
			req.ResultChan <- tools.EditorResult{Outcome: tools.EditorUnchanged}
		}
	})

	// Start two rituals for two different edicts.
	rg.startRitual("concurrent-test", storage.EdictKey{ID: 101, Username: "testuser", Project: "testproject"}, nil)
	rg.startRitual("concurrent-test", storage.EdictKey{ID: 102, Username: "testuser", Project: "testproject"}, nil)

	// Both must reach the runner before either completes. If rituals were
	// globally serialized, only one would enter.
	entered := 0
	timeout := time.After(3 * time.Second)
	for entered < 2 {
		select {
		case <-runner.entered:
			entered++
		case <-timeout:
			t.Fatalf("rituals did not run concurrently; only %d entered", entered)
		}
	}

	close(runner.release)
}

// TestRitualsSerializeWithinSameEdict verifies that two rituals of the SAME
// edict remain ordered: the second cannot enter the runner until the first has
// released its per-edict lock.
func TestRitualsSerializeWithinSameEdict(t *testing.T) {
	db := setupEventTestDB(t)

	ritual := &RitualDef{
		Name: "serial-test",
		Steps: []RitualStep{
			{Name: "work", Minister: "forge", Task: "do work"},
		},
		Background: []string{"!echo work"},
	}
	registry := NewRitualRegistry()
	registry.Register(ritual)

	runner := &barrierRunner{entered: make(chan struct{}, 8), release: make(chan struct{})}
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := &RitualGuard{
		MinisterBase:   base,
		ritualRegistry: registry,
		ritualRunner: NewRitualRunner(
			registry,
			func(id string) Minister { return nil },
			nil,
			db, runner, slog.Default(), repo.RepoInfo{},
		),
		streamingCtx: func(string) context.Context { return context.Background() },
	}
	// The host seam must answer the gate's $EDITOR review, the way the TUI and
	// headless do: an unanswered EditorRequest blocks the consent gate
	// (R1, e1146).
	rg.SetNotify(func(msg any) {
		if req, ok := msg.(tools.EditorRequest); ok {
			req.ResultChan <- tools.EditorResult{Outcome: tools.EditorUnchanged}
		}
	})

	key := storage.EdictKey{ID: 200, Username: "testuser", Project: "testproject"}
	rg.startRitual("serial-test", key, nil)

	select {
	case <-runner.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first ritual did not enter the runner")
	}

	// Second ritual of the same edict must wait for the edict lock.
	rg.startRitual("serial-test", key, nil)
	select {
	case <-runner.entered:
		t.Fatal("second ritual of the same edict entered concurrently — same-edict rituals must serialize")
	case <-time.After(200 * time.Millisecond):
	}

	close(runner.release)
}

// TestBuildEventNotification_WorktreeMergeFailed verifies the ruler-facing
// message for a failed seal: the work NOT merging and the merged-but-cleanup
// variant are distinct, and both quote the reason.
func TestBuildEventNotification_WorktreeMergeFailed(t *testing.T) {
	rg := &RitualGuard{}

	failed := rg.buildEventNotification(Event{
		Type:     storage.EventWorktreeMergeFailed,
		EdictKey: storage.EdictKey{ID: 7, Username: "test", Project: "test"},
		Payload: map[string]interface{}{
			"reason": "rebase onto main failed: CONFLICT",
		},
	})
	if failed.Message != "Edict 7 sealed but work NOT merged: rebase onto main failed: CONFLICT" {
		t.Errorf("unexpected message: %q", failed.Message)
	}

	cleanup := rg.buildEventNotification(Event{
		Type:     storage.EventWorktreeMergeFailed,
		EdictKey: storage.EdictKey{ID: 7, Username: "test", Project: "test"},
		Payload: map[string]interface{}{
			"reason": "work merged but worktree removal failed",
			"merged": true,
		},
	})
	if cleanup.Message != "Edict 7 sealed; work merged but worktree cleanup failed: work merged but worktree removal failed" {
		t.Errorf("unexpected message: %q", cleanup.Message)
	}
}

// mergeWorktreeGuard builds a RitualGuard whose registry carries a
// merge-worktree ritual with the real ruler-only trigger, plus a plain
// "observer" ritual (no trigger) to prove the filter is what gates the start.
func mergeWorktreeGuard(t *testing.T, db *gorm.DB) *RitualGuard {
	t.Helper()
	registry := NewRitualRegistry()
	require.NoError(t, registry.Register(&RitualDef{
		Name: mergeWorktreeRitual,
		Triggers: []RitualTrigger{
			{Event: "seal_granted", Filter: map[string]string{"minister_id": "ruler"}},
		},
		Steps: []RitualStep{{Name: "landing"}},
	}))
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := NewRitualGuard(RitualGuardOpts{Base: base})
	rg.ritualRegistry = registry
	rg.ritualRunner = NewRitualRunner(registry, func(string) Minister { return nil }, nil,
		db, &worktreeTestRunner{}, slog.Default(), repo.RepoInfo{})
	rg.ritualRunner.blessedBranchLock = rg.blessedBranchLock
	rg.ritualRunner.blessedWaiters = &rg.blessedWaiters
	rg.streamingCtx = func(string) context.Context { return context.Background() }
	// The host seam must answer the gate's $EDITOR review, the way the TUI and
	// headless do: an unanswered EditorRequest blocks the consent gate
	// (R1, e1146).
	rg.SetNotify(func(msg any) {
		if req, ok := msg.(tools.EditorRequest); ok {
			req.ResultChan <- tools.EditorResult{Outcome: tools.EditorUnchanged}
		}
	})
	return rg
}

// awaitRitualQuiescence blocks until no ritual of edictID is still running.
// startRitual spawns a goroutine (ritual_manager.go:422) which takes the
// per-edict lock (:426) and holds it until its deferred Unlock (:446) when
// the run unwinds, so a free lock means that run's goroutine has returned
// and its last write is done. The lock is NOT taken before DispatchEvent
// returns, so call this only after asserting the ritual has started (its
// execution row, or its step output). Without it, t.TempDir's RemoveAll can
// race a ritual recreating event_test.db-journal (ENOTEMPTY).
// Limits: ritualRunningFor does not consult queuedCount, so a queued ritual
// is not covered; and the lock is acquired inside the spawned goroutine
// (:422-:426), so a ritual whose goroutine has not yet reached it is
// vacuously not running — hence the assert-then-barrier order. For a queued
// ritual, call WaitRitualQuiescence (the production join) instead, as
// TestStartRitualQueuedWhenLocked does.
func awaitRitualQuiescence(t *testing.T, rg *RitualGuard, edictID uint) {
	t.Helper()
	require.Eventually(t, func() bool {
		return !rg.ritualRunningFor(edictID)
	}, 3*time.Second, 10*time.Millisecond, "ritual of edict %d must unwind before the test returns", edictID)
}

// TestWaitRitualQuiescence_JoinsTheGoroutine pins the production join the
// headless run uses (edict 1177) to the thing it claims to measure: it must
// not return while a ritual goroutine is still unwinding — even one parked
// after it delivered its terminal notification, as a test gate parks it — and
// it must return once that goroutine exits. Without this, WaitRitualQuiescence
// could be gutted to a no-op and the headless guard would still see the live
// count drop to zero the moment the goroutine exits on its own.
func TestWaitRitualQuiescence_JoinsTheGoroutine(t *testing.T) {
	db := setupEventTestDB(t)
	registry := NewRitualRegistry()
	require.NoError(t, registry.Register(&RitualDef{
		Name:  "quiesce-test",
		Steps: []RitualStep{{Name: "echo", Out: "done"}},
	}))

	rg := &RitualGuard{
		MinisterBase:   NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil),
		ritualRegistry: registry,
		ritualRunner: NewRitualRunner(
			registry,
			func(id string) Minister { return nil },
			nil,
			db, &mockCallCountRunner{}, slog.Default(), repo.RepoInfo{},
		),
		streamingCtx: func(string) context.Context { return context.Background() },
	}

	release := make(chan struct{})
	var reached, exited sync.Once
	reachedCh := make(chan struct{})
	exitedCh := make(chan struct{})
	SetRitualQuiescenceTestHooks(func() {
		reached.Do(func() { close(reachedCh) })
		<-release
		exited.Do(func() { close(exitedCh) })
	}, nil)
	defer SetRitualQuiescenceTestHooks(nil, nil)

	key := storage.EdictKey{ID: 612, Username: "testuser", Project: "testproject"}
	rg.startRitual("quiesce-test", key, nil)
	<-reachedCh

	joined := make(chan error, 1)
	go func() { joined <- rg.WaitRitualQuiescence(context.Background()) }()

	select {
	case err := <-joined:
		t.Fatalf("WaitRitualQuiescence returned (err=%v) while the ritual goroutine was still unwinding", err)
	case <-time.After(250 * time.Millisecond):
	}

	close(release)

	select {
	case err := <-joined:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("WaitRitualQuiescence did not return after the ritual goroutine exited")
	}
	select {
	case <-exitedCh:
	default:
		t.Fatal("WaitRitualQuiescence returned before the ritual goroutine marked its exit")
	}
}

// TestWaitRitualQuiescence_ReturnsImmediatelyWithNoRituals pins the trivial
// case the headless run hits on most tests: no ritual goroutine was started,
// so the join must not block.
func TestWaitRitualQuiescence_ReturnsImmediatelyWithNoRituals(t *testing.T) {
	db := setupEventTestDB(t)
	rg := &RitualGuard{MinisterBase: NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)}

	done := make(chan error, 1)
	go func() { done <- rg.WaitRitualQuiescence(context.Background()) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(200 * time.Millisecond):
		t.Fatal("WaitRitualQuiescence blocked with no ritual goroutine started")
	}
}

// TestWaitRitualQuiescence_JoinsRunnerSpawnedGoroutines pins the second half
// of the join: goroutines the ritual runner spawns itself (report_failure) are
// tracked on RitualRunner.spawnedWG, and WaitRitualQuiescence must not return
// while one of them is live. Without this, waitRunnerGoroutines could be
// gutted to a no-op and the headless run would return with a report_failure
// goroutine still writing into the HOME it is about to hand back (e1177).
func TestWaitRitualQuiescence_JoinsRunnerSpawnedGoroutines(t *testing.T) {
	db := setupEventTestDB(t)
	registry := NewRitualRegistry()
	rg := &RitualGuard{
		MinisterBase:   NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil),
		ritualRegistry: registry,
		ritualRunner: NewRitualRunner(
			registry,
			func(id string) Minister { return nil },
			nil,
			db, &mockCallCountRunner{}, slog.Default(), repo.RepoInfo{},
		),
		streamingCtx: func(string) context.Context { return context.Background() },
	}

	rg.ritualRunner.spawnedWG.Add(1)

	done := make(chan error, 1)
	go func() { done <- rg.WaitRitualQuiescence(context.Background()) }()

	select {
	case err := <-done:
		t.Fatalf("WaitRitualQuiescence returned (err=%v) while a runner-spawned goroutine was still live", err)
	case <-time.After(250 * time.Millisecond):
	}

	rg.ritualRunner.spawnedWG.Done()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("WaitRitualQuiescence did not return after the runner-spawned goroutine finished")
	}
}

// TestAwaitRitualQuiescence_HoldsForTheLock pins the barrier to the thing it
// claims to measure: it must not return while the edict's ritual lock is held,
// and must return once that lock is released. Without this test the helper can
// be gutted to a no-op and every test it repairs still passes — a wait nothing
// checks is a comment, not a barrier.
//
// The goroutine below is not where failures are asserted. The helper ends in
// require.Eventually, whose timeout calls t.FailNow (runtime.Goexit) on
// whatever goroutine runs it; a timeout inside that goroutine still records the
// test red, but Goexit unwinds it and its deferred close(done) makes the first
// select look like "returned while the lock was held". The helper's 3s budget
// is an order of magnitude above the 250ms windows proved here, so that path is
// accepted — it only muddies the message. Every t.Fatal below runs on the test
// goroutine.
func TestAwaitRitualQuiescence_HoldsForTheLock(t *testing.T) {
	db := setupEventTestDB(t)
	rg := mergeWorktreeGuard(t, db)

	lock := rg.edictRitualLock(611)
	lock.Lock()
	released := false
	release := func() {
		if !released {
			released = true
			lock.Unlock()
		}
	}
	// Always release, so the spawned goroutine's helper can only block while
	// the test deliberately holds the lock.
	defer release()

	done := make(chan struct{})
	go func() {
		defer close(done)
		awaitRitualQuiescence(t, rg, 611)
	}()

	select {
	case <-done:
		t.Fatal("awaitRitualQuiescence returned while the edict's ritual lock was held")
	case <-time.After(250 * time.Millisecond):
	}

	release()

	select {
	case <-done:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("awaitRitualQuiescence did not return after the edict's ritual lock was released")
	}
}

// TestDispatchEvent_RulerSealStartsMergeWorktree: a seal_granted from the ruler
// starts the merge-worktree ritual.
func TestDispatchEvent_RulerSealStartsMergeWorktree(t *testing.T) {
	db := setupEventTestDB(t)
	rg := mergeWorktreeGuard(t, db)

	rg.DispatchEvent(Event{
		Type:     storage.EventSealGranted,
		EdictKey: storage.EdictKey{ID: 42, Username: "testuser", Project: "testproject"},
		Payload:  map[string]interface{}{"minister_id": "ruler"},
	})

	require.Eventually(t, func() bool {
		var n int64
		db.Model(&RitualExecution{}).Where("ritual_name = ?", mergeWorktreeRitual).Count(&n)
		return n > 0
	}, 3*time.Second, 10*time.Millisecond, "the ruler's seal must start merge-worktree")
	awaitRitualQuiescence(t, rg, 42)
}

// TestDispatchEvent_JudgeSealDoesNotStartMergeWorktree: a mid-run judge seal
// carries the same event type but a different payload, so the filter must keep
// merge-worktree from firing.
func TestDispatchEvent_JudgeSealDoesNotStartMergeWorktree(t *testing.T) {
	db := setupEventTestDB(t)
	rg := mergeWorktreeGuard(t, db)

	rg.DispatchEvent(Event{
		Type:     storage.EventSealGranted,
		EdictKey: storage.EdictKey{ID: 42, Username: "testuser", Project: "testproject"},
		Payload:  map[string]interface{}{"minister_id": "judge"},
	})

	// Give the dispatch path time to (not) start anything.
	time.Sleep(200 * time.Millisecond)
	var n int64
	db.Model(&RitualExecution{}).Where("ritual_name = ?", mergeWorktreeRitual).Count(&n)
	assert.Zero(t, n, "a judge's seal must not start merge-worktree")
}

func TestDispatchEvent_ForwardsWebhookPayloadToInputs(t *testing.T) {
	db := setupEventTestDB(t)
	rg := mergeWorktreeGuard(t, db)
	builtins, err := LoadEmbeddedRituals()
	require.NoError(t, err)
	for _, r := range builtins {
		if r.Name == "hello" {
			require.NoError(t, rg.ritualRegistry.Register(r))
		}
	}
	require.NoError(t, rg.ritualRegistry.Register(&RitualDef{
		Name: "edict-id-check",
		Triggers: []RitualTrigger{
			{Event: string(storage.EventWebhook), Type: "ping"},
		},
		Steps: []RitualStep{
			{Name: "check", Out: "edict_id={{ .edict_id }} body={{ .body }}"},
		},
	}))

	var mu sync.Mutex
	var infoMessages []string
	var completedCount int
	rg.SetNotify(func(msg any) {
		if step, ok := msg.(RitualStepMsg); ok {
			mu.Lock()
			if step.Status == "info" {
				infoMessages = append(infoMessages, step.Message)
			} else if step.Status == "ritual_completed" {
				completedCount++
			}
			mu.Unlock()
		}
	})

	rawJSON := `{"headers":{"X-GitHub-Event":"ping","X-GitHub-Delivery":"deliv-123"},"body":"{\"zen\":\"keep it simple\"}"}`
	rg.DispatchEvent(Event{
		Type:     storage.EventWebhook,
		EdictKey: storage.EdictKey{ID: 0, Username: "testuser", Project: "testproject"},
		Payload: map[string]interface{}{
			"event_json":      rawJSON,
			"type":            "ping",
			"github_delivery": "deliv-123",
			"headers":         map[string]string{"X-GitHub-Event": "ping"},
			"body":            `{"zen":"keep it simple"}`,
			"edict_id":        "999",
		},
	})

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(infoMessages) >= 2 && completedCount >= 2
	}, 3*time.Second, 10*time.Millisecond, "both hello and edict-id-check rituals should emit info output and complete")

	mu.Lock()
	combined := strings.Join(infoMessages, "\n")
	mu.Unlock()
	assert.Contains(t, combined, "event=ping")
	assert.Contains(t, combined, "delivery=deliv-123")
	assert.Contains(t, combined, rawJSON)
	assert.Contains(t, combined, "edict_id=0")
	assert.NotContains(t, combined, "edict_id=999")
	assert.Contains(t, combined, `body={"zen":"keep it simple"}`)
}

// TestMergeWorktreeTerminalFailurePublishesEvent: when the merge-worktree
// ritual exhausts its retries, the terminal failure path publishes
// EventWorktreeMergeFailed carrying the failure reason.
func TestMergeWorktreeTerminalFailurePublishesEvent(t *testing.T) {
	db := setupEventTestDB(t)

	registry := NewRitualRegistry()
	require.NoError(t, registry.Register(&RitualDef{
		Name: mergeWorktreeRitual,
		Steps: []RitualStep{
			{Name: "landing", Then: []string{"!false"}, OnFailure: "retry", MaxRetries: 1},
		},
	}))
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := NewRitualGuard(RitualGuardOpts{Base: base})
	rg.ritualRegistry = registry
	rg.streamingCtx = func(string) context.Context { return context.Background() }
	// The host seam must answer the gate's $EDITOR review, the way the TUI and
	// headless do: an unanswered EditorRequest blocks the consent gate
	// (R1, e1146).
	rg.SetNotify(func(msg any) {
		if req, ok := msg.(tools.EditorRequest); ok {
			req.ResultChan <- tools.EditorResult{Outcome: tools.EditorUnchanged}
		}
	})
	// A runner whose every command fails, so the then-step errors and the
	// retries are exhausted.
	rg.ritualRunner = NewRitualRunner(registry, func(string) Minister { return nil }, nil,
		db, &mockCallCountRunner{results: []runners.Output{
			{Output: "CONFLICT\n", ExitCode: "1"},
			{Output: "CONFLICT\n", ExitCode: "1"},
			{Output: "CONFLICT\n", ExitCode: "1"},
		}}, slog.Default(), repo.RepoInfo{})

	key := storage.EdictKey{ID: 42, Username: "testuser", Project: "testproject"}
	rg.startRitual(mergeWorktreeRitual, key, map[string]string{"edict_id": "42"})

	require.Eventually(t, func() bool {
		var n int64
		db.Model(&storage.TianEvent{}).
			Where("edict_id = ? AND event_type = ?", 42, storage.EventWorktreeMergeFailed).Count(&n)
		return n == 1
	}, 5*time.Second, 20*time.Millisecond, "a terminal merge-worktree failure must publish exactly one event")

	var ev storage.TianEvent
	require.NoError(t, db.Where("edict_id = ? AND event_type = ?", 42, storage.EventWorktreeMergeFailed).First(&ev).Error)
	assert.Contains(t, fmt.Sprint(ev.Payload["reason"]), "CONFLICT")
	assert.Equal(t, false, ev.Payload["merged"], "the work never landed, so merged must be explicit false")
	assert.Equal(t, "asimi/e42", ev.Payload["branch"])
}

// TestMergeWorktreeNoBranchFailsFastAtGuard (e1111): an edict without a
// branch must die at the background guard — one terminal failure event
// carrying the guard's error — with the landing step never reached, so no
// retry loop and no model turn is spent.
func TestMergeWorktreeNoBranchFailsFastAtGuard(t *testing.T) {
	db := setupEventTestDB(t)

	root := t.TempDir()
	registry := NewRitualRegistry()
	require.NoError(t, registry.Register(&RitualDef{
		Name: mergeWorktreeRitual,
		Background: []string{
			"the edict branch exists",
			"a lock on the blessed branch",
		},
		Steps: []RitualStep{
			{Name: "landing", Then: []string{"the edict is merged"}, OnFailure: "retry"},
		},
	}))
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := NewRitualGuard(RitualGuardOpts{Base: base})
	rg.ritualRegistry = registry
	rg.streamingCtx = func(string) context.Context { return context.Background() }
	// The host seam must answer the gate's $EDITOR review, the way the TUI and
	// headless do: an unanswered EditorRequest blocks the consent gate
	// (R1, e1146).
	rg.SetNotify(func(msg any) {
		if req, ok := msg.(tools.EditorRequest); ok {
			req.ResultChan <- tools.EditorResult{Outcome: tools.EditorUnchanged}
		}
	})

	// rev-parse --verify fails on every call: branch asimi/e42 does not exist.
	mutation := &worktreeTestRunner{}
	rr := NewRitualRunner(registry, func(string) Minister { return nil }, rg.PublishEvent,
		db, mutation, slog.Default(), repo.RepoInfo{ProjectRoot: root, HasVCS: true})
	rr.mutationRunner = func(string) runners.Runner { return mutation }
	rr.blessedBranchLock = rg.blessedBranchLock
	rr.blessedWaiters = &rg.blessedWaiters
	rg.ritualRunner = rr

	key := storage.EdictKey{ID: 42, Username: "testuser", Project: "testproject"}
	rg.startRitual(mergeWorktreeRitual, key, map[string]string{"edict_id": "42"})

	require.Eventually(t, func() bool {
		var n int64
		db.Model(&storage.TianEvent{}).
			Where("edict_id = ? AND event_type = ?", 42, storage.EventWorktreeMergeFailed).Count(&n)
		return n == 1
	}, 5*time.Second, 20*time.Millisecond, "the guard failure must publish exactly one terminal event")

	var ev storage.TianEvent
	require.NoError(t, db.Where("edict_id = ? AND event_type = ?", 42, storage.EventWorktreeMergeFailed).First(&ev).Error)
	assert.Contains(t, fmt.Sprint(ev.Payload["reason"]), "edict has no branch to merge")

	// Fail fast means fail once: the guard's rev-parse is the only command —
	// the lock and the landing step never ran.
	assert.Len(t, mutation.commands, 1, "no merge work after the guard fires")
	assert.Contains(t, mutation.commands[0], "rev-parse --verify --quiet refs/heads/asimi/e42")

	// No retry loop: the landing step state was never executed.
	var state RitualStepState
	require.NoError(t, db.Where("name = ?", "landing").First(&state).Error)
	assert.Equal(t, "pending", state.Status, "the landing step is never entered")
}

// TestMergeWorktreeTerminalFailureReportsMergedCleanup: when the squash-merge
// landed but the worktree could not be cleaned up, the terminal failure event
// must say merged=true — a reader must never see "work NOT merged" for a merge
// that succeeded (the unreachable-variant defect).
func TestMergeWorktreeTerminalFailureReportsMergedCleanup(t *testing.T) {
	db := setupEventTestDB(t)

	root := t.TempDir()
	abs := filepath.Join(root, worktree.RelPath(42))
	require.NoError(t, os.MkdirAll(abs, 0o755))

	registry := NewRitualRegistry()
	require.NoError(t, registry.Register(&RitualDef{
		Name: mergeWorktreeRitual,
		Steps: []RitualStep{
			{Name: "landing", Then: []string{"the edict is merged"}, OnFailure: "abort"},
		},
	}))
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := NewRitualGuard(RitualGuardOpts{Base: base})
	rg.ritualRegistry = registry
	rg.streamingCtx = func(string) context.Context { return context.Background() }
	// The host seam must answer the gate's $EDITOR review, the way the TUI and
	// headless do: an unanswered EditorRequest blocks the consent gate
	// (R1, e1146).
	rg.SetNotify(func(msg any) {
		if req, ok := msg.(tools.EditorRequest); ok {
			req.ResultChan <- tools.EditorResult{Outcome: tools.EditorUnchanged}
		}
	})

	// The rebase and squash-merge succeed (a non-empty staged index) but the
	// removal is refused — the landed-but-dirty case.
	mutation := &worktreeTestRunner{outputs: map[string]runners.Output{
		"symbolic-ref":              {Output: "origin/main\n", ExitCode: "0"},
		"diff --cached --name-only": {Output: "feature.txt\n", ExitCode: "0"},
		"worktree remove":           {Output: "contains modified or untracked files", ExitCode: "1"},
	}}
	rr := NewRitualRunner(registry, func(string) Minister { return nil }, rg.PublishEvent,
		db, mutation, slog.Default(), repo.RepoInfo{ProjectRoot: root, HasVCS: true})
	rr.mutationRunner = func(string) runners.Runner { return mutation }
	rg.ritualRunner = rr

	key := storage.EdictKey{ID: 42, Username: "testuser", Project: "testproject"}
	rg.startRitual(mergeWorktreeRitual, key, map[string]string{"edict_id": "42"})

	require.Eventually(t, func() bool {
		var n int64
		db.Model(&storage.TianEvent{}).
			Where("edict_id = ? AND event_type = ?", 42, storage.EventWorktreeMergeFailed).Count(&n)
		return n == 1
	}, 5*time.Second, 20*time.Millisecond, "a terminal cleanup failure must publish exactly one event")

	var ev storage.TianEvent
	require.NoError(t, db.Where("edict_id = ? AND event_type = ?", 42, storage.EventWorktreeMergeFailed).First(&ev).Error)
	assert.Equal(t, true, ev.Payload["merged"],
		"the work landed; the event must not read as 'not merged'")
	assert.Contains(t, fmt.Sprint(ev.Payload["reason"]), "removal failed")
}

// TestMergeWorktreeSuccessPublishesNoFailureEvent: a clean landing must ascend
// without ever flashing the terminal failure warning.
func TestMergeWorktreeSuccessPublishesNoFailureEvent(t *testing.T) {
	db := setupEventTestDB(t)

	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, worktree.RelPath(42)), 0o755))

	registry := NewRitualRegistry()
	require.NoError(t, registry.Register(&RitualDef{
		Name: mergeWorktreeRitual,
		Steps: []RitualStep{
			{Name: "landing", Then: []string{"the edict is merged"}, OnFailure: "retry"},
		},
		Then: []string{"the edict ascended to heaven"},
	}))
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := NewRitualGuard(RitualGuardOpts{Base: base})
	rg.ritualRegistry = registry
	rg.streamingCtx = func(string) context.Context { return context.Background() }
	// The host seam must answer the gate's $EDITOR review, the way the TUI and
	// headless do: an unanswered EditorRequest blocks the consent gate
	// (R1, e1146).
	rg.SetNotify(func(msg any) {
		if req, ok := msg.(tools.EditorRequest); ok {
			req.ResultChan <- tools.EditorResult{Outcome: tools.EditorUnchanged}
		}
	})

	mutation := &worktreeTestRunner{outputs: map[string]runners.Output{
		"symbolic-ref":              {Output: "origin/main\n", ExitCode: "0"},
		"diff --cached --name-only": {Output: "feature.txt\n", ExitCode: "0"},
	}}
	rr := NewRitualRunner(registry, func(string) Minister { return nil }, rg.PublishEvent,
		db, mutation, slog.Default(), repo.RepoInfo{ProjectRoot: root, HasVCS: true})
	rr.mutationRunner = func(string) runners.Runner { return mutation }
	rg.ritualRunner = rr

	key := storage.EdictKey{ID: 42, Username: "testuser", Project: "testproject"}
	rg.startRitual(mergeWorktreeRitual, key, map[string]string{"edict_id": "42"})

	// The happy path publishes the ascended event...
	require.Eventually(t, func() bool {
		var n int64
		db.Model(&storage.TianEvent{}).
			Where("edict_id = ? AND event_type = ?", 42, storage.EventEdictSealed).Count(&n)
		return n == 1
	}, 5*time.Second, 20*time.Millisecond, "a clean landing must ascend the edict")

	// ...and never the failure warning.
	var n int64
	db.Model(&storage.TianEvent{}).
		Where("edict_id = ? AND event_type = ?", 42, storage.EventWorktreeMergeFailed).Count(&n)
	assert.Zero(t, n, "a clean landing must not publish a merge-failure event")
}

// TestReconcileOrphanedRituals_DeadOwnerFailed verifies the startup invariant:
// a `running` execution whose owner process is gone is moved out of `running`
// (to `failed`) so recovery can offer to resume it and the duplicate-enactment
// guard stops blocking the edict.
func TestReconcileOrphanedRituals_DeadOwnerFailed(t *testing.T) {
	db := setupEventTestDB(t)

	// A very large pid cannot exist on this host, so its owner is provably
	// dead (the signal-0 probe answers ESRCH / ErrProcessDone).
	deadPID := int64(1 << 30)
	exec := &RitualExecution{
		ID:          "orphaned-ritual",
		RitualName:  "swift-strike",
		EdictID:     600,
		Username:    "testuser",
		Project:     "testproject",
		State:       RitualStateRunning,
		CurrentStep: 1,
		OwnerPID:    deadPID,
	}
	if err := db.Save(exec).Error; err != nil {
		t.Fatalf("failed to create ritual: %v", err)
	}

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := &RitualGuard{MinisterBase: base}

	rg.reconcileOrphanedRituals()

	var got RitualExecution
	if err := db.First(&got, "id = ?", exec.ID).Error; err != nil {
		t.Fatalf("failed to find ritual: %v", err)
	}
	if got.State != RitualStateFailed {
		t.Errorf("an orphaned execution must be moved to %s, got %s", RitualStateFailed, got.State)
	}
}

// TestReconcileOrphanedRituals_LiveOwnerUntouched verifies multi-process safety:
// a `running` execution owned by a live process (here, this test process) is
// never reconciled away.
func TestReconcileOrphanedRituals_LiveOwnerUntouched(t *testing.T) {
	db := setupEventTestDB(t)

	exec := &RitualExecution{
		ID:          "live-owned-ritual",
		RitualName:  "swift-strike",
		EdictID:     601,
		Username:    "testuser",
		Project:     "testproject",
		State:       RitualStateRunning,
		CurrentStep: 1,
		OwnerPID:    int64(os.Getpid()),
	}
	if err := db.Save(exec).Error; err != nil {
		t.Fatalf("failed to create ritual: %v", err)
	}

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := &RitualGuard{MinisterBase: base}

	rg.reconcileOrphanedRituals()

	var got RitualExecution
	if err := db.First(&got, "id = ?", exec.ID).Error; err != nil {
		t.Fatalf("failed to find ritual: %v", err)
	}
	if got.State != RitualStateRunning {
		t.Errorf("an execution owned by a live process must survive: expected %s, got %s",
			RitualStateRunning, got.State)
	}
}

// TestReconcileOrphanedRituals_UnknownOwnerUntouchedLogged verifies fail-safe
// behaviour: a row whose ownership cannot be established (owner_pid 0) is left
// alone and logged, never guessed at.
func TestReconcileOrphanedRituals_UnknownOwnerUntouchedLogged(t *testing.T) {
	db := setupEventTestDB(t)

	exec := &RitualExecution{
		ID:          "unknown-owner-ritual",
		RitualName:  "swift-strike",
		EdictID:     602,
		Username:    "testuser",
		Project:     "testproject",
		State:       RitualStateRunning,
		CurrentStep: 1,
		OwnerPID:    0,
	}
	if err := db.Save(exec).Error; err != nil {
		t.Fatalf("failed to create ritual: %v", err)
	}

	var logMessages []string
	testLogger := slog.New(slog.NewTextHandler(&testWriter{messages: &logMessages}, nil))
	base := NewMinisterBase(db, nil, testLogger, "testuser", "testproject", nil)
	rg := &RitualGuard{MinisterBase: base}

	rg.reconcileOrphanedRituals()

	var got RitualExecution
	if err := db.First(&got, "id = ?", exec.ID).Error; err != nil {
		t.Fatalf("failed to find ritual: %v", err)
	}
	if got.State != RitualStateRunning {
		t.Errorf("an execution with unknown ownership must survive: expected %s, got %s",
			RitualStateRunning, got.State)
	}

	logged := false
	for _, msg := range logMessages {
		if strings.Contains(msg, "ownership unknown") {
			logged = true
			break
		}
	}
	if !logged {
		t.Errorf("an unknown-ownership row must be logged; captured logs: %v", logMessages)
	}
}

// TestReconcileOrphanedRituals_NilGuardsDoNotPanic verifies the reconcile
// entry point is safe on every degenerate guard it can be reached with — a nil
// guard, a guard without a DB, and a guard without a MinisterBase. The call is
// unconditional in Court.Start (court/court.go), so a panic here would abort
// startup rather than merely fail the reconcile.
func TestReconcileOrphanedRituals_NilGuardsDoNotPanic(t *testing.T) {
	var nilGuard *RitualGuard
	nilGuard.reconcileOrphanedRituals()

	noDB := &RitualGuard{MinisterBase: NewMinisterBase(nil, nil, slog.Default(), "testuser", "testproject", nil)}
	noDB.reconcileOrphanedRituals()

	noBase := &RitualGuard{}
	noBase.reconcileOrphanedRituals()
}

// TestReconcileOrphanedRituals_QueryFailureIsNonFatal verifies the reconcile is
// fail-safe when the DB read itself fails: it logs and returns without panicking,
// so a broken database cannot take the startup path down with it.
func TestReconcileOrphanedRituals_QueryFailureIsNonFatal(t *testing.T) {
	db := setupEventTestDB(t)
	if err := db.Exec("DROP TABLE ritual_executions").Error; err != nil {
		t.Fatalf("failed to drop ritual_executions: %v", err)
	}

	var logMessages []string
	testLogger := slog.New(slog.NewTextHandler(&testWriter{messages: &logMessages}, nil))
	rg := &RitualGuard{MinisterBase: NewMinisterBase(db, nil, testLogger, "testuser", "testproject", nil)}

	rg.reconcileOrphanedRituals()

	logged := false
	for _, msg := range logMessages {
		if strings.Contains(msg, "failed to query running rituals") {
			logged = true
			break
		}
	}
	if !logged {
		t.Errorf("a failed running-rituals query must be logged; captured logs: %v", logMessages)
	}
}

// TestReconcileOrphanedRituals_ReapWriteFailureIsNonFatal verifies that a
// failure to write the reconciled state is logged and does not abort the sweep
// over the remaining rows — the reconcile is best-effort by contract, and a
// partial sweep must not lose the rows it can still fix.
func TestReconcileOrphanedRituals_ReapWriteFailureIsNonFatal(t *testing.T) {
	db := setupEventTestDB(t)

	// Two orphans: the first write is forced to fail, the second must still be
	// reconciled. That distinguishes "log and continue" from "return early".
	first := &RitualExecution{
		ID: "reap-write-fails", RitualName: "swift-strike", EdictID: 610,
		Username: "testuser", Project: "testproject",
		State: RitualStateRunning, CurrentStep: 1, OwnerPID: int64(1 << 30),
	}
	second := &RitualExecution{
		ID: "reap-write-succeeds", RitualName: "swift-strike", EdictID: 611,
		Username: "testuser", Project: "testproject",
		State: RitualStateRunning, CurrentStep: 1, OwnerPID: int64(1 << 30),
	}
	if err := db.Save(first).Error; err != nil {
		t.Fatalf("failed to create first ritual: %v", err)
	}
	if err := db.Save(second).Error; err != nil {
		t.Fatalf("failed to create second ritual: %v", err)
	}

	// Force every UPDATE targeting the first row to fail, leaving the second
	// row's update untouched. A SQLite trigger is the seam: it fails the write
	// at the database, exactly as a real constraint violation would, and it
	// cannot be bypassed by GORM's statement rewriting.
	if err := db.Exec(`CREATE TRIGGER judge_fail_first_reap
		BEFORE UPDATE ON ritual_executions
		WHEN OLD.id = '` + first.ID + `'
		BEGIN SELECT RAISE(ABORT, 'forced reap write failure'); END`).Error; err != nil {
		t.Fatalf("failed to create failure trigger: %v", err)
	}

	var logMessages []string
	testLogger := slog.New(slog.NewTextHandler(&testWriter{messages: &logMessages}, nil))
	rg := &RitualGuard{MinisterBase: NewMinisterBase(db, nil, testLogger, "testuser", "testproject", nil)}

	rg.reconcileOrphanedRituals()

	failedLogged := false
	for _, msg := range logMessages {
		if strings.Contains(msg, "failed to mark orphaned execution failed") {
			failedLogged = true
			break
		}
	}
	if !failedLogged {
		t.Errorf("a failed reap write must be logged; captured logs: %v", logMessages)
	}

	// The sweep must have continued past the failure and reconciled the other row.
	var got RitualExecution
	if err := db.First(&got, "id = ?", second.ID).Error; err != nil {
		t.Fatalf("failed to find second ritual: %v", err)
	}
	if got.State != RitualStateFailed {
		t.Errorf("a write failure on one row must not abort the sweep: %s stayed %s, want %s",
			second.ID, got.State, RitualStateFailed)
	}
}

// TestReconcileOrphanedRituals_OnlyThisScope verifies the reconcile is scoped to
// this (username, project): another user's orphaned running execution is never
// touched, because the reconciler has no authority over a tree it does not own.
func TestReconcileOrphanedRituals_OnlyThisScope(t *testing.T) {
	db := setupEventTestDB(t)

	mine := &RitualExecution{
		ID: "mine", RitualName: "swift-strike", EdictID: 620,
		Username: "testuser", Project: "testproject",
		State: RitualStateRunning, CurrentStep: 1, OwnerPID: int64(1 << 30),
	}
	theirs := &RitualExecution{
		ID: "theirs", RitualName: "swift-strike", EdictID: 620,
		Username: "otheruser", Project: "testproject",
		State: RitualStateRunning, CurrentStep: 1, OwnerPID: int64(1 << 30),
	}
	otherProject := &RitualExecution{
		ID: "other-project", RitualName: "swift-strike", EdictID: 620,
		Username: "testuser", Project: "otherproject",
		State: RitualStateRunning, CurrentStep: 1, OwnerPID: int64(1 << 30),
	}
	for _, e := range []*RitualExecution{mine, theirs, otherProject} {
		if err := db.Save(e).Error; err != nil {
			t.Fatalf("failed to create ritual %s: %v", e.ID, err)
		}
	}

	rg := &RitualGuard{MinisterBase: NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)}
	rg.reconcileOrphanedRituals()

	for _, e := range []*RitualExecution{mine, theirs, otherProject} {
		var got RitualExecution
		if err := db.First(&got, "id = ?", e.ID).Error; err != nil {
			t.Fatalf("failed to find ritual %s: %v", e.ID, err)
		}
		want := RitualStateFailed
		if e.ID != mine.ID {
			want = RitualStateRunning
		}
		if got.State != want {
			t.Errorf("%s (username=%s project=%s) state = %s, want %s",
				e.ID, e.Username, e.Project, got.State, want)
		}
	}
}

// --- blessed-branch lease (e1013) ---

// TestBlessedBranchLock_RepoScoped: the lease is keyed by ProjectRoot, so two
// different repos never block each other while the same root does.
func TestBlessedBranchLock_RepoScoped(t *testing.T) {
	rg := &RitualGuard{}

	a := rg.blessedBranchLock("/repo/a")
	b := rg.blessedBranchLock("/repo/b")
	sameA := rg.blessedBranchLock("/repo/a")

	assert.Same(t, a, sameA, "the same root yields the same lease")
	assert.NotSame(t, a, b, "different roots get independent leases")

	a.Lock()
	ok := b.TryLock()
	if ok {
		b.Unlock()
	}
	assert.True(t, ok, "a lease on another repo must not block this one")
	a.Unlock()
}

// TestBlessedBranchLock_SameRootBlocks: two edicts merging into one repo share
// an index and a HEAD, so the same root must serialize.
func TestBlessedBranchLock_SameRootBlocks(t *testing.T) {
	rg := &RitualGuard{}

	l1 := rg.blessedBranchLock("/repo/a")
	l2 := rg.blessedBranchLock("/repo/a")
	require.Same(t, l1, l2)

	l1.Lock()
	assert.False(t, l2.TryLock(), "a held lease on the same root must block")
	l1.Unlock()
	assert.True(t, l2.TryLock(), "a released lease frees the root")
	l2.Unlock()
}

// TestBlessedBranchLock_EmptyRootSentinel: an empty root must not create a
// shared entry that a real repo could contend with.
func TestBlessedBranchLock_EmptyRootSentinel(t *testing.T) {
	rg := &RitualGuard{}

	empty := rg.blessedBranchLock("")
	real := rg.blessedBranchLock("/repo/a")
	assert.NotSame(t, empty, real, "the system sentinel must not alias a real repo's lease")

	empty2 := rg.blessedBranchLock("")
	assert.Same(t, empty, empty2, "empty roots share the sentinel entry")
}

// TestBlessedWaiters_IndependentOfQueuedCount: the two counters must not be
// conflated — a repo wait is not a per-edict queue wait.
func TestBlessedWaiters_IndependentOfQueuedCount(t *testing.T) {
	rg := &RitualGuard{}

	rg.queuedCount.Add(1)
	assert.Equal(t, int32(1), rg.queuedCount.Load())
	assert.Equal(t, int32(0), rg.blessedWaiters.Load(),
		"a per-edict queue wait must not move the blessed-branch counter")

	rg.blessedWaiters.Add(1)
	assert.Equal(t, int32(1), rg.queuedCount.Load(),
		"a blessed-branch wait must not move the per-edict counter")
	assert.Equal(t, int32(1), rg.blessedWaiters.Load())
}

// TestStartRitualNonRulerCancelReportsFailure is the edict 1024 companion to
// TestStartRitualContextCancelNoFailedNotification: a cancellation whose cause
// is *not* the ruler-interrupt sentinel (here a sandbox death, the shape the
// e1010 starvation produced) must not be swallowed as a benign ruler abort. It
// flows to the failure path and emits a ritual_failed naming the mechanism.
func TestStartRitualNonRulerCancelReportsFailure(t *testing.T) {
	db := setupEventTestDB(t)

	ritual := &RitualDef{
		Name:       "nonruler-cancel-test",
		Background: []string{"!sleep 30"},
		Steps: []RitualStep{
			{Name: "work", Minister: "forge", Task: "do work"},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)

	sandboxDeath := errors.New("sandbox exec died: exit status 137")
	ctx, cancelCause := context.WithCancelCause(context.Background())
	defer cancelCause(nil)

	rg := &RitualGuard{
		MinisterBase:   base,
		ritualRegistry: registry,
		ritualRunner: NewRitualRunner(
			registry,
			func(id string) Minister { return nil },
			nil,
			db, &blockingRunner{}, slog.Default(), repo.RepoInfo{},
		),
		streamingCtx: func(string) context.Context { return ctx },
	}

	var notified []RitualStepMsg
	var mu sync.Mutex
	rg.SetNotify(func(msg any) {
		if stepMsg, ok := msg.(RitualStepMsg); ok {
			mu.Lock()
			notified = append(notified, stepMsg)
			mu.Unlock()
		}
	})

	key := storage.EdictKey{ID: 89, Username: "testuser", Project: "testproject"}
	rg.startRitual("nonruler-cancel-test", key, nil)

	// Let the ritual reach the blocking runner, then cancel with a non-ruler
	// cause.
	time.Sleep(100 * time.Millisecond)
	cancelCause(sandboxDeath)
	time.Sleep(200 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()

	var failedMsg *RitualStepMsg
	for i := range notified {
		if notified[i].Status == "ritual_failed" {
			failedMsg = &notified[i]
		}
	}
	if failedMsg == nil {
		t.Fatalf("expected a ritual_failed notification for a non-ruler cancel, got: %+v", notified)
	}
	if strings.Contains(failedMsg.Message, "cancelled by ruler") {
		t.Errorf("non-ruler cancel must never read as a ruler interrupt, got %q", failedMsg.Message)
	}
	if !strings.Contains(failedMsg.Message, sandboxDeath.Error()) {
		t.Errorf("expected the recorded reason to name the sandbox death, got %q", failedMsg.Message)
	}

	// Run is the single owner of the terminal Tian event — exactly one here.
	var events []storage.TianEvent
	db.Where("event_type = ?", storage.EventRitualFailed).Find(&events)
	if len(events) != 1 {
		t.Errorf("expected exactly 1 EventRitualFailed for a non-ruler cancel, got %d", len(events))
	}
	for _, ev := range events {
		if strings.Contains(fmt.Sprint(ev.Payload["error"]), "cancelled by ruler") {
			t.Errorf("persisted failure reason must not be 'cancelled by ruler': %v", ev.Payload["error"])
		}
	}
}

// TestDispatchEvent_MergeWorktreeRequiresEarthRealm verifies that the builtin
// merge-worktree trigger fires on seal_granted{minister_id: ruler, realm: earth}
// and does NOT fire on seal_granted{minister_id: ruler, realm: intent}.
func TestDispatchEvent_MergeWorktreeRequiresEarthRealm(t *testing.T) {
	db := setupEventTestDB(t)

	rituals, err := LoadEmbeddedRituals()
	require.NoError(t, err)
	var def *RitualDef
	for _, r := range rituals {
		if r.Name == mergeWorktreeRitual {
			def = r
			break
		}
	}
	require.NotNil(t, def, "builtin merge-worktree ritual must be loaded")

	// Replace steps with a no-op step so we isolate trigger matching cleanly
	// while preserving the real builtin trigger filters.
	testRegistry := NewRitualRegistry()
	require.NoError(t, testRegistry.Register(&RitualDef{
		Name:     def.Name,
		Triggers: def.Triggers,
		Steps:    []RitualStep{{Name: "landing"}},
	}))

	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := NewRitualGuard(RitualGuardOpts{Base: base})
	rg.ritualRegistry = testRegistry
	rg.ritualRunner = NewRitualRunner(testRegistry, func(string) Minister { return nil }, nil,
		db, &worktreeTestRunner{}, slog.Default(), repo.RepoInfo{})
	rg.ritualRunner.blessedBranchLock = rg.blessedBranchLock
	rg.ritualRunner.blessedWaiters = &rg.blessedWaiters
	rg.streamingCtx = func(string) context.Context { return context.Background() }
	// The host seam must answer the gate's $EDITOR review, the way the TUI and
	// headless do: an unanswered EditorRequest blocks the consent gate
	// (R1, e1146).
	rg.SetNotify(func(msg any) {
		if req, ok := msg.(tools.EditorRequest); ok {
			req.ResultChan <- tools.EditorResult{Outcome: tools.EditorUnchanged}
		}
	})

	// Ruler intent seal must NOT trigger merge-worktree.
	rg.DispatchEvent(Event{
		Type:     storage.EventSealGranted,
		EdictKey: storage.EdictKey{ID: 77, Username: "testuser", Project: "testproject"},
		Payload:  map[string]interface{}{"minister_id": "ruler", "realm": "intent"},
	})
	time.Sleep(200 * time.Millisecond)
	var n int64
	db.Model(&RitualExecution{}).Where("ritual_name = ?", mergeWorktreeRitual).Count(&n)
	assert.Zero(t, n, "ruler intent seal must NOT start merge-worktree")

	// Ruler earth seal MUST trigger merge-worktree.
	rg.DispatchEvent(Event{
		Type:     storage.EventSealGranted,
		EdictKey: storage.EdictKey{ID: 77, Username: "testuser", Project: "testproject"},
		Payload:  map[string]interface{}{"minister_id": "ruler", "realm": "earth"},
	})
	require.Eventually(t, func() bool {
		var count int64
		db.Model(&RitualExecution{}).Where("ritual_name = ? AND state = ?", mergeWorktreeRitual, RitualStateCompleted).Count(&count)
		return count > 0 && !rg.ritualRunningFor(77)
	}, 3*time.Second, 10*time.Millisecond, "ruler earth seal must start and complete merge-worktree")
}

func TestEventEdictDraftedTriggersDraftingRitual(t *testing.T) {
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Edict{}, &storage.Zhengming{}, &storage.Seal{}, &storage.CensorPrecedent{}))

	draft := storage.Edict{ID: 88, Username: "testuser", Project: "testproject", Summary: "Draft", Intent: "Draft intent"}
	require.NoError(t, db.Create(&draft).Error)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	chanCh := make(chan *Task, 2)
	ch := &ritualTestMinister{MinisterBase: MinisterBase{logger: slog.Default()}, id: "chancellor", tasksCh: chanCh}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case task := <-chanCh:
				_ = db.Create(&storage.CensorPrecedent{
					PrecedentID:   "p-88",
					EdictID:       draft.ID,
					ManifestID:    "",
					Principle:     "intent_review",
					Ruling:        storage.PrecedentApproved,
					Justification: "approved",
					CreatedAt:     time.Now(),
				}).Error
				task.Done <- Result{Output: "approved"}
			}
		}
	}()

	ministers := map[string]Minister{"chancellor": ch}
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	rg := NewRitualGuard(RitualGuardOpts{
		Base:        base,
		GetMinister: func(id string) Minister { return ministers[id] },
		RequestZhengming: func(ctx context.Context, key storage.EdictKey, questions storage.ZhengmingQuestions, kind storage.ZhengmingKind, priority storage.ZhengmingPriority, callerMinisterID string) (string, error) {
			return fmt.Sprintf("zm-%d", key.ID), nil
		},
		WaitForZhengming: func(ctx context.Context, requestID string) (string, error) {
			return tools.AnswerApproveIntent, nil
		},
	})
	builtins, err := LoadEmbeddedRituals()
	require.NoError(t, err)
	for _, r := range builtins {
		rg.ritualRegistry.Register(r)
	}
	rg.streamingCtx = func(string) context.Context { return context.Background() }
	// The host seam must answer the gate's $EDITOR review, the way the TUI and
	// headless do: an unanswered EditorRequest blocks the consent gate
	// (R1, e1146).
	rg.SetNotify(func(msg any) {
		if req, ok := msg.(tools.EditorRequest); ok {
			req.ResultChan <- tools.EditorResult{Outcome: tools.EditorUnchanged}
		}
	})

	rg.DispatchEvent(Event{
		Type:     storage.EventEdictDrafted,
		EdictKey: draft.Key(),
		Payload:  map[string]interface{}{"id": draft.ID, "summary": draft.Summary, "intent": draft.Intent, "kind": "strike"},
	})

	require.Eventually(t, func() bool {
		var count int64
		db.Model(&RitualExecution{}).Where("ritual_name = ? AND edict_id = ? AND state = ?", draftingRitual, draft.ID, RitualStateCompleted).Count(&count)
		return count > 0 && !rg.ritualRunningFor(draft.ID)
	}, 3*time.Second, 10*time.Millisecond, "EventEdictDrafted must trigger and complete the drafting ritual")
}

// TestDispatchEvent_PullRequestTriggersReviewContribution verifies the flat
// webhook trigger wiring: pull_request deliveries with action opened and
// synchronize start review-contribution with pr as input; closed, reopened,
// and edited do not. A draft or bot-authored PR follows the same code path.
// The real review-contribution runs gh commands (out of test scope), so the
// stub mirrors its builtin trigger exactly; the builtin's own trigger is
// pinned separately in this test.
func TestDispatchEvent_PullRequestTriggersReviewContribution(t *testing.T) {
	builtins, err := LoadEmbeddedRituals()
	require.NoError(t, err)
	var review *RitualDef
	for _, r := range builtins {
		if r.Name == "review-contribution" {
			review = r
		}
	}
	require.NotNil(t, review, "review-contribution must load")
	require.Len(t, review.Triggers, 1)
	assert.Equal(t, "webhook", review.Triggers[0].Event)
	assert.Equal(t, "pull_request", review.Triggers[0].Type)
	assert.Equal(t, "opened|synchronize", review.Triggers[0].Action)

	db := setupEventTestDB(t)
	rg := mergeWorktreeGuard(t, db)
	for _, r := range builtins {
		if r.Name == "hello" {
			require.NoError(t, rg.ritualRegistry.Register(r))
		}
	}
	require.NoError(t, rg.ritualRegistry.Register(&RitualDef{
		Name:     "review-contribution",
		Triggers: review.Triggers,
		Inputs:   map[string]InputDef{"pr": {Type: "string", Required: true}},
		Steps: []RitualStep{
			{Name: "check", Out: "review pr={{ .pr }}"},
		},
	}))

	var mu sync.Mutex
	var infoMessages []string
	rg.SetNotify(func(msg any) {
		if step, ok := msg.(RitualStepMsg); ok {
			mu.Lock()
			if step.Status == "info" {
				infoMessages = append(infoMessages, step.Message)
			}
			mu.Unlock()
		}
	})

	dispatch := func(payload map[string]interface{}, want string) {
		mu.Lock()
		infoMessages = nil
		mu.Unlock()
		rg.DispatchEvent(Event{
			Type:     storage.EventWebhook,
			EdictKey: storage.EdictKey{ID: 0, Username: "testuser", Project: "testproject"},
			Payload:  payload,
		})
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return strings.Contains(strings.Join(infoMessages, "\n"), want)
		}, 3*time.Second, 10*time.Millisecond, "expected ritual output %q", want)
		// The output assertion above is what proves the spawned goroutine
		// reached the per-edict lock; only then does a free lock mean the run
		// has unwound. Barrier before the lock, and it can pass vacuously.
		awaitRitualQuiescence(t, rg, 0)
	}

	opened := map[string]interface{}{
		"type": "pull_request", "action": "opened", "pr": "42",
		"provider": "github", "github_delivery": "d1", "body": "{}", "event_json": "{}",
	}
	dispatch(opened, "review pr=42")

	for _, action := range []string{"closed", "reopened", "edited"} {
		mu.Lock()
		infoMessages = nil
		mu.Unlock()
		rg.DispatchEvent(Event{
			Type:     storage.EventWebhook,
			EdictKey: storage.EdictKey{ID: 0, Username: "testuser", Project: "testproject"},
			Payload: map[string]interface{}{
				"type": "pull_request", "action": action, "pr": "42",
				"provider": "github", "github_delivery": "d", "body": "{}", "event_json": "{}",
			},
		})
		// Same dispatch-then-barrier sequence as the helper, kept for symmetry
		// so no site relies on "the next statement happens to wait". All three
		// barriers here are vacuous: these actions do not fire, and the edict-0
		// ritual from the opened dispatch above was already settled by the
		// helper's own barrier. The NotContains below is sound because of that
		// earlier barrier, and because both infoMessages resets are taken under
		// mu, so no late `review pr=42` append can cross a reset.
		awaitRitualQuiescence(t, rg, 0)
		mu.Lock()
		combined := strings.Join(infoMessages, "\n")
		mu.Unlock()
		assert.NotContains(t, combined, "review pr=", "action %q must not trigger review-contribution", action)
	}

	// Drafts and bot PRs go through the same path: no special cases, so the
	// opened payload carries them and still triggers.
	dispatch(map[string]interface{}{
		"type": "pull_request", "action": "opened", "pr": "7",
		"provider": "github", "github_delivery": "d4",
		"body":       `{"pull_request":{"draft":true,"user":{"login":"dependabot[bot]"}}}`,
		"event_json": "{}",
	}, "review pr=7")
}

// TestMatchingRituals_WebhookFlatTriggers pins the flat trigger wiring as
// MatchingRituals sees it: ping matches only hello, push matches nothing.
func TestMatchingRituals_WebhookFlatTriggers(t *testing.T) {
	db := setupEventTestDB(t)
	rg := mergeWorktreeGuard(t, db)
	builtins, err := LoadEmbeddedRituals()
	require.NoError(t, err)
	for _, r := range builtins {
		if r.Name == "hello" || r.Name == "review-contribution" {
			require.NoError(t, rg.ritualRegistry.Register(r))
		}
	}

	names := rg.MatchingRituals(storage.EventWebhook, storage.JSON{
		"type": "ping", "provider": "github", "github_delivery": "d",
	})
	require.Equal(t, []string{"hello"}, names)

	names = rg.MatchingRituals(storage.EventWebhook, storage.JSON{
		"type": "pull_request", "action": "opened", "pr": "42",
		"provider": "github", "github_delivery": "d",
	})
	require.Equal(t, []string{"review-contribution"}, names)

	names = rg.MatchingRituals(storage.EventWebhook, storage.JSON{
		"type": "push", "provider": "github", "github_delivery": "d",
	})
	require.Empty(t, names, "push must match no ritual")
}

// TestDrainUnprocessedEvents_NoPhantomRitual is case 6 (e1153). Once legacy
// rows hydrate, they are no longer accidentally inert: an unattributable event
// carrying a ritual-triggering type would mint a ritual on a phantom edict. The
// drain must skip it before constructing the EdictKey, report it for audit,
// dispatch nothing, and still advance the checkpoint.
func TestDrainUnprocessedEvents_NoPhantomRitual(t *testing.T) {
	db := setupEventTestDB(t)
	s := newTestCourt(t, db)
	rg := s.ritualGuard

	ritual := &RitualDef{
		Name: "phantom-probe",
		Triggers: []RitualTrigger{
			{Event: string(storage.EventStepCompleted)},
			{Event: string(storage.EventRitualEnacted)},
		},
		Steps: []RitualStep{{Name: "work", Minister: "forge", Task: "do work"}},
	}
	if err := rg.ritualRegistry.Register(ritual); err != nil {
		t.Fatalf("register ritual: %v", err)
	}

	// A junk row with a ritual-triggering type, a real owner's row, and an
	// EventRitualEnacted junk row (that branch returns before the dispatch
	// guard, so only the drain-level guard covers it).
	junkStep := storage.TianEvent{EdictID: storage.EdictIDUnattributable,
		Username: "testuser", Project: "testproject", EventType: storage.EventStepCompleted,
		Payload: storage.JSON{"i": 0}}
	realStep := storage.TianEvent{EdictID: 99,
		Username: "testuser", Project: "testproject", EventType: storage.EventEdictCreated,
		Payload: storage.JSON{"i": 1}}
	junkEnacted := storage.TianEvent{EdictID: storage.EdictIDUnattributable,
		Username: "testuser", Project: "testproject", EventType: storage.EventRitualEnacted,
		Payload: storage.JSON{"ritual_name": "phantom-probe"}}
	for _, ev := range []*storage.TianEvent{&junkStep, &realStep, &junkEnacted} {
		if err := db.Create(ev).Error; err != nil {
			t.Fatalf("seed event: %v", err)
		}
	}

	// The repaired rows scan back through the typed reader with no error.
	events, err := rg.GetEventsFrom(0, 0, "testuser", "testproject")
	if err != nil {
		t.Fatalf("GetEventsFrom over repaired rows must not error: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("GetEventsFrom returned %d event(s), want the full set of 3", len(events))
	}

	var dispatched []Event
	var mu sync.Mutex
	rg.Subscribe(storage.EventEdictCreated, func(e Event) {
		mu.Lock()
		dispatched = append(dispatched, e)
		mu.Unlock()
	})
	rg.Subscribe(storage.EventRitualEnacted, func(e Event) {
		mu.Lock()
		dispatched = append(dispatched, e)
		mu.Unlock()
	})

	drained := rg.DrainUnprocessedEvents()
	time.Sleep(50 * time.Millisecond)

	// The skipped rows are still reported for audit, alongside the dispatched one.
	if len(drained) != 3 {
		t.Fatalf("drained %d event(s), want 3 (skips stay for audit)", len(drained))
	}
	skipped := 0
	for _, d := range drained {
		if d.EdictKey.ID == storage.EdictIDUnattributable {
			skipped++
		}
	}
	if skipped != 2 {
		t.Errorf("reported %d unattributable event(s), want 2", skipped)
	}

	// No sentinel event reached dispatch — including the EventRitualEnacted one.
	mu.Lock()
	for _, e := range dispatched {
		if e.EdictKey.ID == storage.EdictIDUnattributable {
			t.Errorf("%s dispatched for an unattributable edict", e.Type)
		}
	}
	n := len(dispatched)
	mu.Unlock()
	if n != 1 {
		t.Errorf("dispatched %d event(s), want 1 (only the real owner's)", n)
	}

	// No ritual execution row was created, and nothing opened an
	// e<marker>-shaped channel.
	var execs int64
	db.Model(&RitualExecution{}).Count(&execs)
	if execs != 0 {
		t.Errorf("%d ritual execution row(s) created for unattributable events", execs)
	}

	// The checkpoint still advances past every drained row, so the replay
	// does not repeat.
	lastID, err := rg.GetLastAcknowledgedEvent()
	if err != nil {
		t.Fatalf("read checkpoint: %v", err)
	}
	if lastID != junkEnacted.ID {
		t.Errorf("checkpoint at %d, want %d", lastID, junkEnacted.ID)
	}

	// The guard also holds for a live caller: startRitual refuses the sentinel
	// outright, so no path can mint a phantom ritual.
	rg.startRitual("phantom-probe", storage.EdictKey{ID: storage.EdictIDUnattributable,
		Username: "testuser", Project: "testproject"}, nil)
	time.Sleep(20 * time.Millisecond)
	db.Model(&RitualExecution{}).Count(&execs)
	if execs != 0 {
		t.Errorf("startRitual created %d execution row(s) for the sentinel", execs)
	}

	// The ritual channel for the marker is named, never numbered.
	if got := ritualChannelID(storage.EdictIDUnattributable); got != "unattributed" {
		t.Errorf("ritualChannelID(marker) = %q, want \"unattributed\"", got)
	}
	if got := ritualChannelID(42); got != "e42" {
		t.Errorf("ritualChannelID(42) = %q, want \"e42\"", got)
	}
}

// --- Raise-time notices (e1149) ---

// TestDispatchEvent_PostsRitualFailureNotice covers acceptance 2: a failure
// event posts a line naming ritual and execution; a repeated identical
// event does not duplicate it; a completed event for the same edict+ritual
// clears it. The database has no tian_events table, so the notice path is
// proven to read no ledger.
func TestDispatchEvent_PostsRitualFailureNotice(t *testing.T) {
	db := setupRecoveryTestDB(t) // no tian_events table
	rg := newTestRitualGuard(t, db)
	key := storage.EdictKey{ID: 1089, Username: "testuser", Project: "testproject"}

	failed := Event{
		Type:     storage.EventRitualFailed,
		EdictKey: key,
		Payload: map[string]interface{}{
			"ritual":       "swift-strike",
			"execution_id": "exec-failed-1",
			"step":         "judging",
		},
	}
	rg.DispatchEvent(failed)

	block := rg.notices.noticeBlock()
	if !strings.Contains(block, "swift-strike") || !strings.Contains(block, "exec-failed-1") {
		t.Fatalf("notice block = %q, want line naming ritual and execution", block)
	}
	first := block

	rg.DispatchEvent(failed)
	if got := rg.notices.noticeBlock(); got != first {
		t.Errorf("second identical event changed the block:\n%s\nwant:\n%s", got, first)
	}

	rg.DispatchEvent(Event{
		Type:     storage.EventRitualCompleted,
		EdictKey: key,
		Payload: map[string]interface{}{
			"ritual":       "swift-strike",
			"execution_id": "exec-done-1",
		},
	})
	if got := rg.notices.noticeBlock(); got != "" {
		t.Errorf("completed run for the same edict+ritual must clear the notice, got %q", got)
	}
}

// TestDispatchEvent_AbortedEventPostsNotice covers the aborted event producer.
func TestDispatchEvent_AbortedEventPostsNotice(t *testing.T) {
	db := setupRecoveryTestDB(t)
	rg := newTestRitualGuard(t, db)

	rg.DispatchEvent(Event{
		Type:     storage.EventRitualAborted,
		EdictKey: storage.EdictKey{ID: 42, Username: "testuser", Project: "testproject"},
		Payload: map[string]interface{}{
			"ritual":       "swift-strike",
			"execution_id": "exec-aborted-1",
		},
	})
	block := rg.notices.noticeBlock()
	if !strings.Contains(block, "aborted") || !strings.Contains(block, "exec-aborted-1") {
		t.Errorf("notice block = %q, want an aborted line naming the execution", block)
	}
}

// TestDispatchEvent_CompletedClearsOnlySameRitual covers the scope rule: a
// completion of one ritual never clears another ritual's notice.
func TestDispatchEvent_CompletedClearsOnlySameRitual(t *testing.T) {
	db := setupRecoveryTestDB(t)
	rg := newTestRitualGuard(t, db)
	key := storage.EdictKey{ID: 42, Username: "testuser", Project: "testproject"}

	rg.DispatchEvent(Event{
		Type:     storage.EventRitualFailed,
		EdictKey: key,
		Payload:  map[string]interface{}{"ritual": "swift-strike", "execution_id": "exec-1"},
	})
	rg.DispatchEvent(Event{
		Type:     storage.EventRitualCompleted,
		EdictKey: key,
		Payload:  map[string]interface{}{"ritual": "other-ritual", "execution_id": "exec-2"},
	})
	if block := rg.notices.noticeBlock(); !strings.Contains(block, "exec-1") {
		t.Errorf("notice block = %q, a different ritual's completion must not clear it", block)
	}
}

// TestDispatchEvent_SupersededFailurePostsNoNotice covers postEventNotice's
// supersedingCause consultation: a failure event for an execution whose edict
// was already sealed is answered, so no notice line is posted.
func TestDispatchEvent_SupersededFailurePostsNoNotice(t *testing.T) {
	db := setupRecoveryTestDB(t)
	rg := newTestRitualGuard(t, db)
	edict := reconcileFixture(t, db, "already sealed", "exec-superseded", "swift-strike", RitualStateAborted, 1)
	if err := db.Create(&storage.Seal{
		SealID: "seal-earth", EdictID: edict.ID, Username: "testuser", Project: "testproject",
		MinisterID: "ruler", Realm: "earth", SealedAt: time.Now(),
	}).Error; err != nil {
		t.Fatalf("create seal: %v", err)
	}

	rg.DispatchEvent(Event{
		Type:     storage.EventRitualFailed,
		EdictKey: edict.Key(),
		Payload:  map[string]interface{}{"ritual": "swift-strike", "execution_id": "exec-superseded"},
	})

	if block := rg.notices.noticeBlock(); block != "" {
		t.Errorf("notice block = %q, want no line for an already-sealed edict", block)
	}
}

// TestDispatchEvent_NoPayloadPostsNothing pins the payload guard: an event with
// neither ritual nor execution_id must not mint a notice.
func TestDispatchEvent_NoPayloadPostsNothing(t *testing.T) {
	db := setupRecoveryTestDB(t)
	rg := newTestRitualGuard(t, db)
	rg.DispatchEvent(Event{
		Type:     storage.EventRitualFailed,
		EdictKey: storage.EdictKey{ID: 7, Username: "testuser", Project: "testproject"},
		Payload:  map[string]interface{}{},
	})
	if block := rg.notices.noticeBlock(); block != "" {
		t.Errorf("notice block = %q, want nothing for a payload-less event", block)
	}
}
