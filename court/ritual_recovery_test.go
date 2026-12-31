package court

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/storage"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	_ "modernc.org/sqlite"
)

// testWriter is a simple io.Writer that captures log messages
type testWriter struct {
	messages *[]string
}

func (w *testWriter) Write(p []byte) (n int, err error) {
	*w.messages = append(*w.messages, string(p))
	return len(p), nil
}

// --- Test helpers for ritual reconciliation tests ---

// setupRecoveryTestDB creates a test database with all tables needed for recovery tests.
func setupRecoveryTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	tmpDir := t.TempDir()
	dbPath := tmpDir + "/recovery_test.db"

	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("Failed to open database: %v", err)
	}
	// Serialize access through one connection: concurrent writers on separate
	// pool connections race file locks, and PRAGMA busy_timeout is
	// per-connection (see storage/db.go and court/court_test.go).
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	db, err := gorm.Open(sqlite.Dialector{Conn: sqlDB}, &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("Failed to initialize gorm: %v", err)
	}

	err = db.AutoMigrate(
		&RitualExecution{},
		&RitualStepState{},
		&storage.Edict{},
		&storage.Seal{},
		&storage.Zhengming{},
	)
	if err != nil {
		t.Fatalf("Failed to migrate: %v", err)
	}

	return db
}

// newTestRitualGuard creates a RitualGuard for reconciliation tests.
func newTestRitualGuard(t *testing.T, db *gorm.DB) *RitualGuard {
	t.Helper()
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	return NewRitualGuard(RitualGuardOpts{
		Base:         base,
		StreamingCtx: func(string) context.Context { return context.Background() },
	})
}

// --- Recovery detection tests (RitualRunner.Start) ---

// TestRitualRecoveryDetection tests that aborted executions are detected
// but Start() starts fresh: the startup scan reports it instead of asking.
func TestRitualRecoveryDetection(t *testing.T) {
	db := setupRitualTestDB(t)

	// Migrate edict table (not done by setupRitualTestDB)
	if err := db.AutoMigrate(&storage.Edict{}); err != nil {
		t.Fatalf("failed to migrate edict table: %v", err)
	}

	// Create test edict
	edict := storage.Edict{
		Intent:   "Test recovery",
		Username: "testuser",
		Project:  "testproject",
	}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}
	edictID := edict.ID
	edictKey := edict.Key()

	// Create ritual definition
	ritual := &RitualDef{
		Name:        "test-recovery",
		Description: "Test recovery ritual",
		Steps: []RitualStep{
			{Name: "step1", Minister: "forge", Act: "Do step 1"},
			{Name: "step2", Minister: "judge", Act: "Do step 2"},
			{Name: "step3", Minister: "censor", Act: "Do step 3"},
		},
	}

	// Create aborted execution with one completed step
	abortedExecID := "ritual-aborted-123"
	err := db.Create(&RitualExecution{
		ID:          abortedExecID,
		RitualName:  "test-recovery",
		EdictID:     edictID,
		Username:    "testuser",
		Project:     "testproject",
		CurrentStep: 1,
		State:       RitualStateAborted,
		Data: storage.JSON{
			"inputs":       map[string]interface{}{"edict_id": edictID},
			"step1_result": "completed",
		},
	}).Error
	if err != nil {
		t.Fatalf("failed to create aborted execution: %v", err)
	}

	// Create step states - first step completed, second step incomplete
	err = db.Create(&RitualStepState{
		ExecutionID: abortedExecID,
		StepIndex:   0,
		Name:        "step1",
		Status:      "completed",
		Message:     "Step 1 completed successfully",
		RetryCount:  0,
	}).Error
	if err != nil {
		t.Fatalf("failed to create step state 1: %v", err)
	}

	err = db.Create(&RitualStepState{
		ExecutionID: abortedExecID,
		StepIndex:   1,
		Name:        "step2",
		Status:      "pending",
		Message:     "", // Incomplete
		RetryCount:  0,
	}).Error
	if err != nil {
		t.Fatalf("failed to create step state 2: %v", err)
	}

	// Setup ritual runner
	registry := NewRitualRegistry()
	if err := registry.Register(ritual); err != nil {
		t.Fatalf("failed to register ritual: %v", err)
	}

	runner := NewRitualRunner(
		registry,
		nil, // getMinister - nil means no zhengming will be requested
		nil, // publishEvent
		db,
		nil, // runner
		slog.Default(),
		repo.RepoInfo{},
	)

	// Start ritual - should start fresh for aborted state
	ctx := context.Background()
	exec, err := runner.Start(ctx, "test-recovery", edictKey, map[string]string{}, nil)
	if err != nil {
		t.Fatalf("failed to start ritual: %v", err)
	}

	// Verify NOT in recovery mode (aborted state no longer auto-recovers in Start)
	if exec.RecoveryMode {
		t.Error("expected RecoveryMode to be false for aborted state in Start()")
	}

	// Verify it starts from step 0 (fresh start)
	if exec.CurrentStep != 0 {
		t.Errorf("expected CurrentStep to be 0, got %d", exec.CurrentStep)
	}

	// Verify no previous execution ID
	if exec.PreviousExecutionID != "" {
		t.Errorf("expected PreviousExecutionID to be empty, got %q", exec.PreviousExecutionID)
	}
}

// TestRitualRecoveryNoAbortedExecution tests that fresh start occurs when no aborted execution exists
func TestRitualRecoveryNoAbortedExecution(t *testing.T) {
	db := setupRitualTestDB(t)

	// Migrate edict table
	if err := db.AutoMigrate(&storage.Edict{}); err != nil {
		t.Fatalf("failed to migrate edict table: %v", err)
	}

	// Create test edict
	edict := storage.Edict{
		Intent:   "Test fresh start",
		Username: "testuser",
		Project:  "testproject",
	}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}
	edictKey := edict.Key()

	// Create ritual definition
	ritual := &RitualDef{
		Name:        "test-fresh",
		Description: "Test fresh start ritual",
		Steps: []RitualStep{
			{Name: "step1", Minister: "forge", Act: "Do step 1"},
			{Name: "step2", Minister: "judge", Act: "Do step 2"},
		},
	}

	// Setup ritual runner
	registry := NewRitualRegistry()
	if err := registry.Register(ritual); err != nil {
		t.Fatalf("failed to register ritual: %v", err)
	}

	runner := NewRitualRunner(
		registry,
		nil,
		nil,
		db,
		nil,
		slog.Default(),
		repo.RepoInfo{},
	)

	// Start ritual - should start fresh (no aborted execution)
	ctx := context.Background()
	exec, err := runner.Start(ctx, "test-fresh", edictKey, map[string]string{}, nil)
	if err != nil {
		t.Fatalf("failed to start ritual: %v", err)
	}

	// Verify NOT in recovery mode
	if exec.RecoveryMode {
		t.Error("expected RecoveryMode to be false for fresh start")
	}

	// Verify it starts from step 0
	if exec.CurrentStep != 0 {
		t.Errorf("expected CurrentStep to be 0, got %d", exec.CurrentStep)
	}

	// Verify no previous execution ID
	if exec.PreviousExecutionID != "" {
		t.Errorf("expected PreviousExecutionID to be empty, got %q", exec.PreviousExecutionID)
	}
}

// TestRitualRecoveryAllStepsComplete tests that recovery is skipped if all steps completed
func TestRitualRecoveryAllStepsComplete(t *testing.T) {
	db := setupRitualTestDB(t)

	// Migrate edict table
	if err := db.AutoMigrate(&storage.Edict{}); err != nil {
		t.Fatalf("failed to migrate edict table: %v", err)
	}

	// Create test edict
	edict := storage.Edict{
		Intent:   "Test all complete",
		Username: "testuser",
		Project:  "testproject",
	}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}
	edictID := edict.ID
	edictKey := edict.Key()

	// Create ritual definition
	ritual := &RitualDef{
		Name:        "test-all-complete",
		Description: "Test all complete ritual",
		Steps: []RitualStep{
			{Name: "step1", Minister: "forge", Act: "Do step 1"},
			{Name: "step2", Minister: "judge", Act: "Do step 2"},
		},
	}

	// Create aborted execution with ALL steps completed
	abortedExecID := "ritual-aborted-complete-123"
	err := db.Create(&RitualExecution{
		ID:          abortedExecID,
		RitualName:  "test-all-complete",
		EdictID:     edictID,
		Username:    "testuser",
		Project:     "testproject",
		CurrentStep: 2,
		State:       RitualStateAborted,
		Data:        storage.JSON{"inputs": map[string]interface{}{"edict_id": edictID}},
	}).Error
	if err != nil {
		t.Fatalf("failed to create aborted execution: %v", err)
	}

	// Create step states - ALL steps completed
	err = db.Create(&RitualStepState{
		ExecutionID: abortedExecID,
		StepIndex:   0,
		Name:        "step1",
		Status:      "completed",
		Message:     "Step 1 completed",
		RetryCount:  0,
	}).Error
	if err != nil {
		t.Fatalf("failed to create step state 1: %v", err)
	}

	err = db.Create(&RitualStepState{
		ExecutionID: abortedExecID,
		StepIndex:   1,
		Name:        "step2",
		Status:      "completed",
		Message:     "Step 2 completed",
		RetryCount:  0,
	}).Error
	if err != nil {
		t.Fatalf("failed to create step state 2: %v", err)
	}

	// Setup ritual runner
	registry := NewRitualRegistry()
	if err := registry.Register(ritual); err != nil {
		t.Fatalf("failed to register ritual: %v", err)
	}

	runner := NewRitualRunner(
		registry,
		nil,
		nil,
		db,
		nil,
		slog.Default(),
		repo.RepoInfo{},
	)

	// Start ritual - should start fresh since all steps completed
	ctx := context.Background()
	exec, err := runner.Start(ctx, "test-all-complete", edictKey, map[string]string{}, nil)
	if err != nil {
		t.Fatalf("failed to start ritual: %v", err)
	}

	// Verify NOT in recovery mode (all steps were complete)
	if exec.RecoveryMode {
		t.Error("expected RecoveryMode to be false when all steps completed")
	}

	// Verify it starts from step 0
	if exec.CurrentStep != 0 {
		t.Errorf("expected CurrentStep to be 0, got %d", exec.CurrentStep)
	}
}

// TestRitualRecoveryWithRetry tests that Start() starts fresh for aborted state
// even when steps have retries.
func TestRitualRecoveryWithRetry(t *testing.T) {
	db := setupRitualTestDB(t)

	// Migrate edict table
	if err := db.AutoMigrate(&storage.Edict{}); err != nil {
		t.Fatalf("failed to migrate edict table: %v", err)
	}

	// Create test edict
	edict := storage.Edict{
		Intent:   "Test retry",
		Username: "testuser",
		Project:  "testproject",
	}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}
	edictID := edict.ID
	edictKey := edict.Key()

	// Create ritual definition
	ritual := &RitualDef{
		Name:        "test-retry",
		Description: "Test retry ritual",
		Steps: []RitualStep{
			{Name: "step1", Minister: "forge", Act: "Do step 1"},
			{Name: "step2", Minister: "judge", Act: "Do step 2"},
			{Name: "step3", Minister: "censor", Act: "Do step 3"},
		},
	}

	// Create aborted execution
	abortedExecID := "ritual-aborted-retry-123"
	err := db.Create(&RitualExecution{
		ID:          abortedExecID,
		RitualName:  "test-retry",
		EdictID:     edictID,
		Username:    "testuser",
		Project:     "testproject",
		CurrentStep: 2,
		State:       RitualStateAborted,
		Data:        storage.JSON{"inputs": map[string]interface{}{"edict_id": edictID}},
	}).Error
	if err != nil {
		t.Fatalf("failed to create aborted execution: %v", err)
	}

	// Create step states - step1 completed, step2 has retries (incomplete), step3 not reached
	err = db.Create(&RitualStepState{
		ExecutionID: abortedExecID,
		StepIndex:   0,
		Name:        "step1",
		Status:      "completed",
		Message:     "Step 1 completed",
		RetryCount:  0,
	}).Error
	if err != nil {
		t.Fatalf("failed to create step state 1: %v", err)
	}

	err = db.Create(&RitualStepState{
		ExecutionID: abortedExecID,
		StepIndex:   1,
		Name:        "step2",
		Status:      "failed",
		Message:     "Step 2 failed",
		RetryCount:  2, // Has retries - considered incomplete
	}).Error
	if err != nil {
		t.Fatalf("failed to create step state 2: %v", err)
	}

	// Setup ritual runner
	registry := NewRitualRegistry()
	if err := registry.Register(ritual); err != nil {
		t.Fatalf("failed to register ritual: %v", err)
	}

	runner := NewRitualRunner(
		registry,
		nil,
		nil,
		db,
		nil,
		slog.Default(),
		repo.RepoInfo{},
	)

	// Start ritual - should start fresh (aborted state no longer auto-recovers in Start)
	ctx := context.Background()
	exec, err := runner.Start(ctx, "test-retry", edictKey, map[string]string{}, nil)
	if err != nil {
		t.Fatalf("failed to start ritual: %v", err)
	}

	// Verify NOT in recovery mode
	if exec.RecoveryMode {
		t.Error("expected RecoveryMode to be false for aborted state in Start()")
	}

	// Verify it starts from step 0
	if exec.CurrentStep != 0 {
		t.Errorf("expected CurrentStep to be 0 (fresh start), got %d", exec.CurrentStep)
	}
}

// TestRitualRecoveryLogMessage tests that recovery logs appropriate messages
func TestRitualRecoveryLogMessage(t *testing.T) {
	db := setupRitualTestDB(t)

	// Migrate edict table
	if err := db.AutoMigrate(&storage.Edict{}); err != nil {
		t.Fatalf("failed to migrate edict table: %v", err)
	}

	// Create test edict
	edict := storage.Edict{
		Intent:   "Test log",
		Username: "testuser",
		Project:  "testproject",
	}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}
	edictID := edict.ID
	edictKey := edict.Key()

	// Create ritual definition
	ritual := &RitualDef{
		Name:        "test-log",
		Description: "Test log ritual",
		Steps: []RitualStep{
			{Name: "step1", Minister: "forge", Act: "Do step 1"},
			{Name: "step2", Minister: "judge", Act: "Do step 2"},
		},
	}

	// Create aborted execution
	abortedExecID := "ritual-aborted-log-123"
	err := db.Create(&RitualExecution{
		ID:          abortedExecID,
		RitualName:  "test-log",
		EdictID:     edictID,
		Username:    "testuser",
		Project:     "testproject",
		CurrentStep: 1,
		State:       RitualStateAborted,
		Data:        storage.JSON{"inputs": map[string]interface{}{"edict_id": edictID}},
	}).Error
	if err != nil {
		t.Fatalf("failed to create aborted execution: %v", err)
	}

	// Create step state - first step completed
	err = db.Create(&RitualStepState{
		ExecutionID: abortedExecID,
		StepIndex:   0,
		Name:        "step1",
		Status:      "completed",
		Message:     "Step 1 completed",
		RetryCount:  0,
	}).Error
	if err != nil {
		t.Fatalf("failed to create step state: %v", err)
	}

	// Setup ritual runner
	registry := NewRitualRegistry()
	if err := registry.Register(ritual); err != nil {
		t.Fatalf("failed to register ritual: %v", err)
	}

	// Use a test logger to capture log messages
	var logMessages []string
	testLogger := slog.New(slog.NewTextHandler(&testWriter{messages: &logMessages}, nil))

	runner := NewRitualRunner(
		registry,
		nil,
		nil,
		db,
		nil,
		testLogger,
		repo.RepoInfo{},
	)

	// Start ritual
	ctx := context.Background()
	_, err = runner.Start(ctx, "test-log", edictKey, map[string]string{}, nil)
	if err != nil {
		t.Fatalf("failed to start ritual: %v", err)
	}

	// Verify log message about finding previous execution
	foundPreviousLog := false
	for _, msg := range logMessages {
		if strings.Contains(msg, "found previous ritual execution") {
			foundPreviousLog = true
			break
		}
	}
	if !foundPreviousLog {
		t.Error("expected log message about finding previous ritual execution")
	}
}

func TestFindFirstIncompleteStep(t *testing.T) {
	tests := []struct {
		name   string
		states []RitualStepState
		want   int
	}{
		{
			name:   "all steps complete returns -1",
			states: []RitualStepState{{Status: "completed", Message: "ok"}, {Status: "completed", Message: "done"}},
			want:   -1,
		},
		{
			name:   "completed step 0 with empty message, pending step 1",
			states: []RitualStepState{{Status: "completed", Message: ""}, {Status: "pending"}},
			want:   1,
		},
		{
			name:   "pending status on step 0",
			states: []RitualStepState{{Status: "pending"}, {Status: "completed", Message: "done"}},
			want:   0,
		},
		{
			name:   "failed status on step 0",
			states: []RitualStepState{{Status: "failed", Message: "error"}, {Status: "completed", Message: "ok"}},
			want:   0,
		},
		{
			name:   "retry count > 0 on step 0 despite completed status",
			states: []RitualStepState{{Status: "completed", Message: "failed", RetryCount: 1}, {Status: "completed", Message: "ok"}},
			want:   0,
		},
		{
			name:   "retry count > 0 on step 2",
			states: []RitualStepState{{Status: "completed", Message: "ok"}, {Status: "completed", Message: "ok"}, {Status: "completed", Message: "failed", RetryCount: 3}},
			want:   2,
		},
		{
			name:   "context canceled message",
			states: []RitualStepState{{Status: "completed", Message: "ok"}, {Status: "completed", Message: "context canceled"}},
			want:   1,
		},
		{
			name:   "context canceled embedded in longer message",
			states: []RitualStepState{{Status: "completed", Message: "step failed: context canceled by upstream"}},
			want:   0,
		},
		{
			name:   "timeout message",
			states: []RitualStepState{{Status: "completed", Message: "ok"}, {Status: "completed", Message: "timeout waiting for response"}},
			want:   1,
		},
		{
			name:   "timeout as standalone message",
			states: []RitualStepState{{Status: "completed", Message: "timeout"}},
			want:   0,
		},
		{
			name:   "aborted message",
			states: []RitualStepState{{Status: "completed", Message: "ok"}, {Status: "completed", Message: "step was aborted mid-execution"}},
			want:   1,
		},
		{
			name:   "aborted as standalone message",
			states: []RitualStepState{{Status: "completed", Message: "aborted"}},
			want:   0,
		},
		{
			name:   "empty states returns -1",
			states: []RitualStepState{},
			want:   -1,
		},
		{
			name:   "mixed: step0 completed, step1 pending (incomplete)",
			states: []RitualStepState{{Status: "completed", Message: "ok"}, {Status: "pending", Message: ""}},
			want:   1,
		},
		{
			name:   "retry count takes priority over completed status",
			states: []RitualStepState{{Status: "completed", Message: "completed", RetryCount: 1}},
			want:   0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := findFirstIncompleteStep(tt.states)
			if got != tt.want {
				t.Errorf("findFirstIncompleteStep() = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestRitualRecoveryRecoveringMarksCompleted verifies that when a previous execution
// has state "recovering", Start() marks it as completed in the database.
// This is the zombie "recovering" fix: the recovering execution should not linger.
func TestRitualRecoveryRecoveringMarksCompleted(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.Edict{}); err != nil {
		t.Fatalf("failed to migrate edict table: %v", err)
	}

	edict := storage.Edict{
		Intent:   "Test recovering completion",
		Username: "testuser",
		Project:  "testproject",
	}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}
	edictID := edict.ID
	edictKey := edict.Key()

	ritual := &RitualDef{
		Name:        "test-recovering-complete",
		Description: "Test recovering marks completed",
		Steps: []RitualStep{
			{Name: "step1", Minister: "forge", Act: "Do step 1"},
			{Name: "step2", Minister: "judge", Act: "Do step 2"},
		},
	}

	// Create a previous execution in "recovering" state with step1 completed and step2 incomplete
	recoveringExecID := "ritual-recovering-xyz"
	err := db.Create(&RitualExecution{
		ID:          recoveringExecID,
		RitualName:  "test-recovering-complete",
		EdictID:     edictID,
		Username:    "testuser",
		Project:     "testproject",
		CurrentStep: 1,
		State:       RitualStateRecovering,
		Data:        storage.JSON{"inputs": map[string]interface{}{"edict_id": edictID}, "step1_result": "done"},
	}).Error
	if err != nil {
		t.Fatalf("failed to create recovering execution: %v", err)
	}

	db.Create(&RitualStepState{
		ExecutionID: recoveringExecID,
		StepIndex:   0,
		Name:        "step1",
		Status:      "completed",
		Message:     "Step 1 completed",
		RetryCount:  0,
	})
	db.Create(&RitualStepState{
		ExecutionID: recoveringExecID,
		StepIndex:   1,
		Name:        "step2",
		Status:      "pending",
		Message:     "",
		RetryCount:  0,
	})

	registry := NewRitualRegistry()
	if err := registry.Register(ritual); err != nil {
		t.Fatalf("failed to register ritual: %v", err)
	}

	runner := NewRitualRunner(
		registry,
		nil, // getMinister - nil, no zhengming needed for recovering state
		nil, // publishEvent
		db,
		nil, // runner
		slog.Default(),
		repo.RepoInfo{},
	)

	ctx := context.Background()
	exec, err := runner.Start(ctx, "test-recovering-complete", edictKey, map[string]string{}, nil)
	if err != nil {
		t.Fatalf("failed to start ritual: %v", err)
	}

	// Verify recovery mode is active
	if !exec.RecoveryMode {
		t.Error("expected RecoveryMode to be true")
	}

	// The key assertion: the previous "recovering" execution must now be "completed" in the database
	var previousExec RitualExecution
	if err := db.First(&previousExec, "id = ?", recoveringExecID).Error; err != nil {
		t.Fatalf("failed to query previous execution: %v", err)
	}
	if previousExec.State != RitualStateCompleted {
		t.Errorf("expected previous execution state to be %q, got %q", RitualStateCompleted, previousExec.State)
	}
}

// --- legacy RitualStateRecovering / RitualStateDismissed read-only tests ---

// TestSkipZhengmingPrompt_RecoveringState verifies that when a previous execution
// has state "recovering", the ritual runner skips the zhengming prompt and
// enters recovery mode directly.
func TestSkipZhengmingPrompt_RecoveringState(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.Edict{}); err != nil {
		t.Fatalf("failed to migrate edict table: %v", err)
	}

	edict := storage.Edict{Intent: "Test skip zhengming", Username: "testuser", Project: "testproject"}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}
	edictKey := edict.Key()

	ritual := &RitualDef{
		Name:        "test-skip-zhengming",
		Description: "Test skip zhengming ritual",
		Steps: []RitualStep{
			{Name: "step1", Minister: "forge", Act: "Do step 1"},
			{Name: "step2", Minister: "judge", Act: "Do step 2"},
			{Name: "step3", Minister: "censor", Act: "Do step 3"},
		},
	}

	recoveringExecID := "ritual-recovering-123"
	err := db.Create(&RitualExecution{
		ID: recoveringExecID, RitualName: "test-skip-zhengming", EdictID: edict.ID,
		Username: "testuser", Project: "testproject", CurrentStep: 1,
		State: RitualStateRecovering,
		Data:  storage.JSON{"inputs": map[string]interface{}{"edict_id": edict.ID}, "step1_result": "completed"},
	}).Error
	if err != nil {
		t.Fatalf("failed to create recovering execution: %v", err)
	}

	db.Create(&RitualStepState{ExecutionID: recoveringExecID, StepIndex: 0, Name: "step1", Status: "completed", Message: "Step 1 completed successfully", RetryCount: 0})
	db.Create(&RitualStepState{ExecutionID: recoveringExecID, StepIndex: 1, Name: "step2", Status: "pending", Message: "", RetryCount: 0})

	registry := NewRitualRegistry()
	if err := registry.Register(ritual); err != nil {
		t.Fatalf("failed to register ritual: %v", err)
	}

	runner := NewRitualRunner(
		registry,
		nil,
		nil,
		db,
		nil,
		slog.Default(),
		repo.RepoInfo{},
	)

	ctx := context.Background()
	exec, err := runner.Start(ctx, "test-skip-zhengming", edictKey, map[string]string{}, nil)
	if err != nil {
		t.Fatalf("failed to start ritual: %v", err)
	}

	if !exec.RecoveryMode {
		t.Error("expected RecoveryMode to be true for recovering state")
	}
	if exec.CurrentStep != 1 {
		t.Errorf("expected CurrentStep to be 1, got %d", exec.CurrentStep)
	}
}

// TestRitualStateDismissed_ConstantValue verifies that RitualStateDismissed
// has the expected string value.
func TestRitualStateDismissed_ConstantValue(t *testing.T) {
	if RitualStateDismissed != "dismissed" {
		t.Errorf("expected RitualStateDismissed to be %q, got %q", "dismissed", RitualStateDismissed)
	}
}

// TestRitualStart_DismissedStateReturnsError verifies that Start() starts
// a fresh execution when the previous execution has state "dismissed".
func TestRitualStart_DismissedStateStartsFresh(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.Edict{}); err != nil {
		t.Fatalf("failed to migrate edict table: %v", err)
	}

	edict := storage.Edict{Intent: "Test dismissed", Username: "testuser", Project: "testproject"}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}
	edictKey := edict.Key()

	ritual := &RitualDef{
		Name:        "test-dismissed-start",
		Description: "Test dismissed in Start",
		Steps: []RitualStep{
			{Name: "step1", Minister: "forge", Act: "Do step 1"},
			{Name: "step2", Minister: "judge", Act: "Do step 2"},
		},
	}

	dismissedExecID := "ritual-dismissed-123"
	err := db.Create(&RitualExecution{
		ID: dismissedExecID, RitualName: "test-dismissed-start", EdictID: edict.ID,
		Username: "testuser", Project: "testproject", CurrentStep: 1,
		State: RitualStateDismissed,
		Data:  storage.JSON{"inputs": map[string]interface{}{"edict_id": edict.ID}},
	}).Error
	if err != nil {
		t.Fatalf("failed to create dismissed execution: %v", err)
	}

	registry := NewRitualRegistry()
	if err := registry.Register(ritual); err != nil {
		t.Fatalf("failed to register ritual: %v", err)
	}

	runner := NewRitualRunner(
		registry,
		nil,
		nil,
		db,
		nil,
		slog.Default(),
		repo.RepoInfo{},
	)

	ctx := context.Background()
	exec, err := runner.Start(ctx, "test-dismissed-start", edictKey, map[string]string{}, nil)
	if err != nil {
		t.Fatalf("expected dismissed ritual to start fresh, got error: %v", err)
	}
	if exec == nil {
		t.Fatal("expected a new execution, got nil")
	}
	if exec.State != RitualStatePending {
		t.Errorf("expected fresh execution with state pending, got %q", exec.State)
	}
	if exec.PreviousExecutionID != "" {
		t.Errorf("expected fresh execution with no previous ID, got %q", exec.PreviousExecutionID)
	}
}

// --- Startup reconciliation: report, don't ask (e1149) ---

// reconcileFixture creates an edict plus a dead execution on it.
func reconcileFixture(t *testing.T, db *gorm.DB, intent, execID, ritual string, state RitualState, step int) storage.Edict {
	t.Helper()
	edict := storage.Edict{Intent: intent, Username: "testuser", Project: "testproject"}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("create edict: %v", err)
	}
	exec := &RitualExecution{
		ID: execID, RitualName: ritual, EdictID: edict.ID,
		Username: "testuser", Project: "testproject", State: state, CurrentStep: step,
	}
	if err := db.Create(exec).Error; err != nil {
		t.Fatalf("create execution: %v", err)
	}
	return edict
}

// TestReconcileAbortedRituals_ReportsUnresolvedExecution covers acceptance 3:
// a dead execution on an open edict is posted as a notice line naming the
// edict, ritual, incomplete step and execution.
func TestReconcileAbortedRituals_ReportsUnresolvedExecution(t *testing.T) {
	db := setupRecoveryTestDB(t)
	edict := reconcileFixture(t, db, "report me", "exec-unresolved", "swift-strike", RitualStateAborted, 3)
	for i, status := range []string{"completed", "completed", "completed", "pending"} {
		if err := db.Create(&RitualStepState{
			ExecutionID: "exec-unresolved", StepIndex: i, Name: fmt.Sprintf("step%d", i), Status: status,
		}).Error; err != nil {
			t.Fatalf("create step state: %v", err)
		}
	}

	rg := newTestRitualGuard(t, db)
	rg.reconcileAbortedRituals(context.Background())

	block := rg.notices.noticeBlock()
	if !strings.Contains(block, "e"+fmt.Sprint(edict.ID)) ||
		!strings.Contains(block, "swift-strike") ||
		!strings.Contains(block, "step 3") ||
		!strings.Contains(block, "exec-unresolved") {
		t.Errorf("notice block = %q, want it to name edict, ritual, step and execution", block)
	}

	// The notice cannot gate: no zhengming row exists, and the edict's derived
	// status is not blocked (seal_service counts pending zhengming).
	var pending int64
	if err := db.Model(&storage.Zhengming{}).Where("edict_id = ?", edict.ID).Count(&pending).Error; err != nil {
		t.Fatalf("count zhengming: %v", err)
	}
	if pending != 0 {
		t.Errorf("zhengming rows = %d, want 0: a notice writes no prompt", pending)
	}
	sealSvc := storage.NewSealService(db)
	if err := sealSvc.GrantSeal(edict.Key(), "ruler", "intent", storage.JSON{}); err != nil {
		t.Fatalf("grant ruler intent seal: %v", err)
	}
	status, err := sealSvc.GetEdictStatus(edict.Key())
	if err != nil {
		t.Fatalf("get edict status: %v", err)
	}
	if status == storage.EdictBlocked {
		t.Errorf("status = %q, want not blocked: a notice must never block an edict", status)
	}
}

// TestReconcileAbortedRituals_SkipsSealedCancelledSupersededAndRecorded covers
// acceptance 3: only unresolved, non-superseded executions are posted.
func TestReconcileAbortedRituals_SkipsSealedCancelledSupersededAndRecorded(t *testing.T) {
	db := setupRecoveryTestDB(t)
	rg := newTestRitualGuard(t, db)

	// Sealed edict → auto-completed, no notice.
	sealed := reconcileFixture(t, db, "sealed", "exec-sealed", "swift-strike", RitualStateAborted, 1)
	if err := db.Create(&storage.Seal{
		SealID: "seal-ruler", EdictID: sealed.ID, Username: "testuser", Project: "testproject",
		MinisterID: "ruler", Realm: "earth", SealedAt: time.Now(),
	}).Error; err != nil {
		t.Fatalf("create seal: %v", err)
	}

	// Cancelled edict → auto-completed, no notice.
	cancelled := reconcileFixture(t, db, "cancelled", "exec-cancelled", "swift-strike", RitualStateFailed, 1)
	if err := db.Model(&storage.Edict{}).Where("id = ?", cancelled.ID).Update("cancelled_at", time.Now()).Error; err != nil {
		t.Fatalf("cancel edict: %v", err)
	}

	// Superseded by a later completed execution of the same ritual → no notice.
	superseded := reconcileFixture(t, db, "superseded", "exec-old", "swift-strike", RitualStateAborted, 1)
	base := time.Now().Add(-time.Minute)
	db.Model(&RitualExecution{}).Where("id = ?", "exec-old").Update("created_at", base)
	if err := db.Create(&RitualExecution{
		ID: "exec-new", RitualName: "swift-strike", EdictID: superseded.ID,
		Username: "testuser", Project: "testproject", State: RitualStateCompleted,
		CreatedAt: base.Add(time.Minute),
	}).Error; err != nil {
		t.Fatalf("create later execution: %v", err)
	}

	// A dismissed or recovering row is a recorded Court decision → no notice.
	reconcileFixture(t, db, "dismissed", "exec-dismissed", "swift-strike", RitualStateDismissed, 1)
	reconcileFixture(t, db, "recovering", "exec-recovering", "swift-strike", RitualStateRecovering, 1)

	// A different ritual's completion does not silence this ritual's notice.
	other := reconcileFixture(t, db, "other ritual", "exec-other", "swift-strike", RitualStateAborted, 2)
	base2 := time.Now().Add(-time.Minute)
	db.Model(&RitualExecution{}).Where("id = ?", "exec-other").Update("created_at", base2)
	if err := db.Create(&RitualExecution{
		ID: "exec-other-done", RitualName: "other-ritual", EdictID: other.ID,
		Username: "testuser", Project: "testproject", State: RitualStateCompleted,
		CreatedAt: base2.Add(time.Minute),
	}).Error; err != nil {
		t.Fatalf("create other execution: %v", err)
	}

	// edict_id = 0 is excluded.
	if err := db.Create(&RitualExecution{
		ID: "exec-zero", RitualName: "swift-strike", EdictID: 0,
		Username: "testuser", Project: "testproject", State: RitualStateAborted, CurrentStep: 1,
	}).Error; err != nil {
		t.Fatalf("create zero-edict execution: %v", err)
	}

	// Another (username, project) is excluded.
	foreign := storage.Edict{Intent: "foreign", Username: "other", Project: "testproject"}
	if err := db.Create(&foreign).Error; err != nil {
		t.Fatalf("create foreign edict: %v", err)
	}
	if err := db.Create(&RitualExecution{
		ID: "exec-foreign", RitualName: "swift-strike", EdictID: foreign.ID,
		Username: "other", Project: "testproject", State: RitualStateAborted, CurrentStep: 1,
	}).Error; err != nil {
		t.Fatalf("create foreign execution: %v", err)
	}

	rg.reconcileAbortedRituals(context.Background())

	block := rg.notices.noticeBlock()
	for _, want := range []string{"exec-other"} {
		if !strings.Contains(block, want) {
			t.Errorf("notice block = %q, want it to contain %q", block, want)
		}
	}
	for _, unwanted := range []string{"exec-sealed", "exec-cancelled", "exec-old", "exec-dismissed", "exec-recovering", "exec-zero", "exec-foreign", "exec-other-done"} {
		if strings.Contains(block, unwanted) {
			t.Errorf("notice block = %q, must not contain %q", block, unwanted)
		}
	}

	// A live (ruler, intent) seal is not ascension: the aborted execution is
	// still posted, not auto-completed.
	intentEdict := reconcileFixture(t, db, "intent seal only", "exec-intent-only", "swift-strike", RitualStateAborted, 1)
	if err := db.Create(&storage.Seal{
		SealID: "seal-intent", EdictID: intentEdict.ID, Username: "testuser", Project: "testproject",
		MinisterID: "ruler", Realm: "intent", SealedAt: time.Now(),
	}).Error; err != nil {
		t.Fatalf("create intent seal: %v", err)
	}

	rg.reconcileAbortedRituals(context.Background())

	if !strings.Contains(rg.notices.noticeBlock(), "exec-intent-only") {
		t.Errorf("notice block = %q, want the intent-seal-only execution reported", rg.notices.noticeBlock())
	}
	var intentExec RitualExecution
	if err := db.First(&intentExec, "id = ?", "exec-intent-only").Error; err != nil {
		t.Fatalf("reload intent execution: %v", err)
	}
	if intentExec.State == RitualStateCompleted {
		t.Error("a (ruler, intent) seal must not auto-complete an aborted ritual")
	}

	// Sealed/cancelled rows moved to completed.
	for _, id := range []string{"exec-sealed", "exec-cancelled"} {
		var exec RitualExecution
		if err := db.First(&exec, "id = ?", id).Error; err != nil {
			t.Fatalf("reload %s: %v", id, err)
		}
		if exec.State != RitualStateCompleted {
			t.Errorf("%s state = %q, want completed", id, exec.State)
		}
	}
}

// TestReconcileAbortedRituals_EmptySinkRendersNothing covers acceptance 6.
func TestReconcileAbortedRituals_EmptySinkRendersNothing(t *testing.T) {
	db := setupRecoveryTestDB(t)
	rg := newTestRitualGuard(t, db)
	rg.reconcileAbortedRituals(context.Background())
	if block := rg.notices.noticeBlock(); block != "" {
		t.Errorf("noticeBlock() = %q, want empty", block)
	}
}

// TestNoticeSink_RenderingAndCap covers acceptance 6: nine notices render as
// eight lines plus "+1 more".
func TestNoticeSink_RenderingAndCap(t *testing.T) {
	s := newNoticeSink()
	if got := s.noticeBlock(); got != "" {
		t.Errorf("empty sink block = %q, want empty", got)
	}
	for i := 0; i < noticeCap+1; i++ {
		s.addNotice(fmt.Sprintf("k%d", i), fmt.Sprintf("- line %d", i))
	}
	block := s.noticeBlock()
	if !strings.HasPrefix(block, "--- Court Notices ---") ||
		!strings.HasSuffix(block, "--- End of Court Notices ---") {
		t.Errorf("block = %q, want header and footer", block)
	}
	lines := strings.Split(block, "\n")
	count := 0
	for _, l := range lines {
		if strings.HasPrefix(l, "- line ") {
			count++
		}
	}
	if count != noticeCap {
		t.Errorf("line count = %d, want %d", count, noticeCap)
	}
	if !strings.Contains(block, "+1 more") {
		t.Errorf("block = %q, want \u002b1 more", block)
	}
	// The oldest line was dropped.
	if strings.Contains(block, "- line 0") {
		t.Errorf("block = %q, oldest line should be dropped", block)
	}
	if !strings.Contains(block, fmt.Sprintf("- line %d", noticeCap)) {
		t.Errorf("block = %q, newest line should be held", block)
	}
}

// TestNoticeSink_AddClearAndGuards covers the tools.NoticeSink surface
// (AddNotice/ClearNotice), the keyed replace, and the empty/nil guards so a
// producer can post, replace, and resolve without a panic or a stray line.
func TestNoticeSink_AddClearAndGuards(t *testing.T) {
	s := newNoticeSink()

	// AddNotice implements the tools.NoticeSink producer entry point.
	s.AddNotice("incident:abc", "- incident abc (high): db down")
	if got := s.noticeBlock(); !strings.Contains(got, "incident abc (high): db down") {
		t.Fatalf("AddNotice did not post its line, block = %q", got)
	}

	// Same key replaces, never duplicates.
	s.AddNotice("incident:abc", "- incident abc (high): db down again")
	block := s.noticeBlock()
	if strings.Count(block, "- incident abc") != 1 {
		t.Errorf("keyed replace duplicated the line: %q", block)
	}
	if !strings.Contains(block, "db down again") {
		t.Errorf("keyed replace did not update the line: %q", block)
	}

	// ClearNotice removes only the named line.
	s.AddNotice("exec:e1", "- e1 swift-strike aborted (exec e1)")
	s.ClearNotice("incident:abc")
	block = s.noticeBlock()
	if strings.Contains(block, "incident abc") {
		t.Errorf("ClearNotice left the line behind: %q", block)
	}
	if !strings.Contains(block, "exec e1") {
		t.Errorf("ClearNotice removed an unrelated line: %q", block)
	}
	// Clearing an absent key is a no-op, not a panic or a mutation.
	s.ClearNotice("no-such-key")
	if got := s.noticeBlock(); got != block {
		t.Errorf("clearing an absent key changed the block: %q", got)
	}

	// Empty key/line are ignored and clearScope("") is a no-op.
	s.addScopedNotice("", "scope", "- ignored")
	s.addNotice("k", "")
	s.clearScope("")
	if strings.Contains(s.noticeBlock(), "- ignored") {
		t.Errorf("empty key/line must be ignored, block = %q", s.noticeBlock())
	}

	// Nil-receiver guards: no panic, no output.
	var nilSink *noticeSink
	nilSink.addScopedNotice("k", "scope", "- line")
	nilSink.clearNotice("k")
	nilSink.clearScope("scope")
	if got := nilSink.noticeBlock(); got != "" {
		t.Errorf("nil sink noticeBlock() = %q, want empty", got)
	}
}

// TestSupersedingCause_EdictCausesAndNilExec pins the single owner of "this
// abort no longer stands" on every cause: cancelled, sealed, and the nil-exec
// (pruned row) case that decides on the edict alone.
func TestSupersedingCause_EdictCausesAndNilExec(t *testing.T) {
	t.Run("cancelled edict supersedes", func(t *testing.T) {
		db := setupRecoveryTestDB(t)
		rg := newTestRitualGuard(t, db)
		edict := reconcileFixture(t, db, "cancel me", "exec-cancel", "swift-strike", RitualStateAborted, 1)
		if err := db.Model(&storage.Edict{}).Where("id = ?", edict.ID).Update("cancelled_at", time.Now()).Error; err != nil {
			t.Fatalf("cancel edict: %v", err)
		}
		var exec RitualExecution
		if err := db.First(&exec, "id = ?", "exec-cancel").Error; err != nil {
			t.Fatalf("reload exec: %v", err)
		}
		reason, superseded := rg.supersedingCause(edict.Key(), &exec)
		if !superseded || !strings.Contains(reason, "cancelled") {
			t.Errorf("supersedingCause = (%q, %v), want cancelled", reason, superseded)
		}
	})

	t.Run("live ruler earth seal supersedes", func(t *testing.T) {
		db := setupRecoveryTestDB(t)
		rg := newTestRitualGuard(t, db)
		edict := reconcileFixture(t, db, "seal me", "exec-seal", "swift-strike", RitualStateAborted, 1)
		if err := db.Create(&storage.Seal{
			SealID: "seal-earth", EdictID: edict.ID, Username: "testuser", Project: "testproject",
			MinisterID: "ruler", Realm: "earth", SealedAt: time.Now(),
		}).Error; err != nil {
			t.Fatalf("create seal: %v", err)
		}
		reason, superseded := rg.supersedingCause(edict.Key(), nil)
		if !superseded || !strings.Contains(reason, "sealed") {
			t.Errorf("supersedingCause(nil exec) = (%q, %v), want sealed from the edict alone", reason, superseded)
		}
	})

	t.Run("open edict with pruned exec row is not superseded", func(t *testing.T) {
		db := setupRecoveryTestDB(t)
		rg := newTestRitualGuard(t, db)
		edict := reconcileFixture(t, db, "still open", "exec-open", "swift-strike", RitualStateAborted, 1)
		if reason, superseded := rg.supersedingCause(edict.Key(), nil); superseded {
			t.Errorf("supersedingCause(nil exec) = (%q, true), want not superseded", reason)
		}
	})
}

// TestReconcileAbortedRituals_NilDBIsNoop pins the nil-db guard: a bare guard
// with no database must not panic or post.
func TestReconcileAbortedRituals_NilDBIsNoop(t *testing.T) {
	base := NewMinisterBase(nil, nil, slog.Default(), "testuser", "testproject", nil)
	rg := NewRitualGuard(RitualGuardOpts{
		Base:         base,
		StreamingCtx: func(string) context.Context { return context.Background() },
	})
	rg.reconcileAbortedRituals(context.Background())
	if got := rg.notices.noticeBlock(); got != "" {
		t.Errorf("nil-db reconcile posted %q, want nothing", got)
	}
}

// TestReconcileAbortedRituals_StaleRulerSealIsNotAscension: a ruler earth seal
// invalidated by an intent change (stale_at set) is not ascension, so the dead
// execution is reported, not auto-completed — the stale_at IS NULL predicate
// must hold on the notice path too.
func TestReconcileAbortedRituals_StaleRulerSealIsNotAscension(t *testing.T) {
	db := setupRecoveryTestDB(t)
	rg := newTestRitualGuard(t, db)
	edict := reconcileFixture(t, db, "stale seal", "exec-stale", "swift-strike", RitualStateAborted, 1)
	sealSvc := storage.NewSealService(db)
	if err := sealSvc.GrantSeal(edict.Key(), "ruler", "earth", storage.JSON{}); err != nil {
		t.Fatalf("grant ruler earth seal: %v", err)
	}
	if err := sealSvc.InvalidateSeals(edict.Key()); err != nil {
		t.Fatalf("invalidate seals: %v", err)
	}

	rg.reconcileAbortedRituals(context.Background())

	if block := rg.notices.noticeBlock(); !strings.Contains(block, "exec-stale") {
		t.Errorf("notice block = %q, want the stale-sealed execution reported", block)
	}
	var exec RitualExecution
	if err := db.First(&exec, "id = ?", "exec-stale").Error; err != nil {
		t.Fatalf("reload exec: %v", err)
	}
	if exec.State == RitualStateCompleted {
		t.Error("a stale ruler seal must not auto-complete a dead execution")
	}
}

// TestRitualRecoveryRecoveringStep0StartsFresh: a legacy "recovering" row whose
// first incomplete step is 0 must still be marked completed and the new run
// starts fresh — the read branch kept when the recovering writer was deleted.
func TestRitualRecoveryRecoveringStep0StartsFresh(t *testing.T) {
	db := setupRitualTestDB(t)
	if err := db.AutoMigrate(&storage.Edict{}); err != nil {
		t.Fatalf("failed to migrate edict table: %v", err)
	}
	edict := storage.Edict{Intent: "step0 zombie", Username: "testuser", Project: "testproject"}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("create edict: %v", err)
	}
	ritual := &RitualDef{
		Name: "test-step0-zombie",
		Steps: []RitualStep{
			{Name: "step1", Minister: "forge", Act: "Do step 1"},
			{Name: "step2", Minister: "judge", Act: "Do step 2"},
		},
	}
	const recoveringExecID = "ritual-recovering-step0"
	if err := db.Create(&RitualExecution{
		ID: recoveringExecID, RitualName: "test-step0-zombie", EdictID: edict.ID,
		Username: "testuser", Project: "testproject", CurrentStep: 0,
		State: RitualStateRecovering,
		Data:  storage.JSON{"inputs": map[string]interface{}{"edict_id": edict.ID}},
	}).Error; err != nil {
		t.Fatalf("create recovering execution: %v", err)
	}
	if err := db.Create(&RitualStepState{
		ExecutionID: recoveringExecID, StepIndex: 0, Name: "step1", Status: "pending",
	}).Error; err != nil {
		t.Fatalf("create step state: %v", err)
	}
	registry := NewRitualRegistry()
	if err := registry.Register(ritual); err != nil {
		t.Fatalf("register ritual: %v", err)
	}
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{})
	exec, err := runner.Start(context.Background(), "test-step0-zombie", edict.Key(), map[string]string{}, nil)
	if err != nil {
		t.Fatalf("start ritual: %v", err)
	}
	if exec.RecoveryMode {
		t.Error("firstIncompleteStep == 0 must start fresh, not in recovery mode")
	}
	if exec.CurrentStep != 0 {
		t.Errorf("CurrentStep = %d, want 0", exec.CurrentStep)
	}
	var prev RitualExecution
	if err := db.First(&prev, "id = ?", recoveringExecID).Error; err != nil {
		t.Fatalf("reload previous execution: %v", err)
	}
	if prev.State != RitualStateCompleted {
		t.Errorf("previous recovering execution state = %q, want completed", prev.State)
	}
}
