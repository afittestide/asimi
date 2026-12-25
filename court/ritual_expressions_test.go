package court

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/internal/worktree"
	"github.com/afittestide/asimi/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStepDefRegistry(t *testing.T) {
	reg := NewStepDefRegistry()

	// Test matching built-in patterns
	tests := []struct {
		text    string
		wantKey string
		wantNil bool
	}{
		{"the edict details", "edict", false},
		{"the court status", "court_status", false},
		{"the manifests", "manifests", false},
		{"the verdicts", "verdicts", false},
		{"the precedents", "precedents", false},
		{"the edict lings", "lings", false},
		{"something unknown", "", true},
	}

	for _, tt := range tests {
		def, err := reg.Match(tt.text)
		if err != nil {
			t.Fatalf("Match(%q) error: %v", tt.text, err)
		}
		if tt.wantNil {
			if def != nil {
				t.Errorf("Match(%q) expected nil, got key=%q", tt.text, def.OutputKey)
			}
		} else {
			if def == nil {
				t.Errorf("Match(%q) expected key=%q, got nil", tt.text, tt.wantKey)
			} else if def.OutputKey != tt.wantKey {
				t.Errorf("Match(%q) expected key=%q, got %q", tt.text, tt.wantKey, def.OutputKey)
			}
		}
	}
}

// TestGetEdict_ReturnsDisplayEnvelope pins the edict-975 fix at the source:
// getEdict returns a displayEnvelope whose Data map keeps the template-facing
// keys while Markdown carries the full untruncated Intent for the TUI.
func TestGetEdict_ReturnsDisplayEnvelope(t *testing.T) {
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Edict{}))

	intent := "# Goal\n\nLine one\nLine two"
	require.NoError(t, db.Create(&storage.Edict{
		ID: 975, Username: "testuser", Project: "testproject", Intent: intent,
	}).Error)

	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, db, nil, nil, repo.RepoInfo{})

	result, err := runner.getEdict(testEK(975))
	require.NoError(t, err)

	de, ok := result.(displayEnvelope)
	require.True(t, ok, "getEdict must return a displayEnvelope")
	assert.Equal(t, intent, de.Markdown, "Markdown must be the full Intent")

	data, ok := de.Data.(map[string]interface{})
	require.True(t, ok, "Data must be the template-facing map")
	assert.Equal(t, intent, data["intent"])
	assert.Equal(t, "draft", data["status"])
	assert.EqualValues(t, 975, data["edict_id"])
}

// TestGetEdict_SummaryFallbackWhenIntentEmpty pins the display text fallback:
// an edict with no Intent must still render its Summary as the markdown block
// rather than an empty reply.
func TestGetEdict_SummaryFallbackWhenIntentEmpty(t *testing.T) {
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Edict{}))

	require.NoError(t, db.Create(&storage.Edict{
		ID: 976, Username: "testuser", Project: "testproject",
		Summary: "A one-line summary",
	}).Error)

	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, db, nil, nil, repo.RepoInfo{})

	result, err := runner.getEdict(testEK(976))
	require.NoError(t, err)

	de, ok := result.(displayEnvelope)
	require.True(t, ok, "getEdict must return a displayEnvelope")
	assert.Equal(t, "A one-line summary", de.Markdown,
		"an empty Intent must fall back to the Summary")
}

// TestStepDefRegistry_WorktreeGivenRegistered guards against the swift-strike
// background regression where "an edict's worktree" was declared in the YAML
// but had no step definition to dispatch to its handler.
func TestStepDefRegistry_WorktreeGivenRegistered(t *testing.T) {
	def, err := NewStepDefRegistry().Match("an edict's worktree")
	require.NoError(t, err)
	require.NotNil(t, def, "background given %q must resolve to a step definition", "an edict's worktree")
	assert.Equal(t, "prepare_worktree", def.HandlerKey)
}

// TestBuiltinRituals_BackgroundGivensResolve ensures every non-bash background
// given in the embedded rituals is registered, so no future background given
// can ship unregistered and fail at execution time.
func TestBuiltinRituals_BackgroundGivensResolve(t *testing.T) {
	rituals, err := LoadEmbeddedRituals()
	require.NoError(t, err)

	registry := NewStepDefRegistry()
	for _, r := range rituals {
		for _, bg := range r.Background {
			if strings.HasPrefix(bg, "!") {
				continue // inline bash command, not registry-matched
			}
			def, err := registry.Match(bg)
			require.NoError(t, err, "ritual %s: matching background given %q", r.Name, bg)
			assert.NotNil(t, def, "ritual %s: background given %q is not registered", r.Name, bg)
		}
	}
}

func TestResolveStepDef(t *testing.T) {
	db := setupRitualTestDB(t)
	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, nil, repo.RepoInfo{HasVCS: true})

	// Test bash command resolution
	entry, err := runner.resolveStepDef("!just test")
	if err != nil {
		t.Fatalf("resolveStepDef('!just test') error: %v", err)
	}
	if entry.Kind != StepDefBash {
		t.Errorf("expected StepDefBash, got %d", entry.Kind)
	}
	if entry.Command != "just test" {
		t.Errorf("expected command 'just test', got %q", entry.Command)
	}

	// Test bash command with `# variable_name` suffix
	entry, err = runner.resolveStepDef("!git log -1 --format='%H %s'  # head_commit")
	if err != nil {
		t.Fatalf("resolveStepDef with comment error: %v", err)
	}
	if entry.Kind != StepDefBash {
		t.Errorf("expected StepDefBash, got %d", entry.Kind)
	}
	if entry.Key != "head_commit" {
		t.Errorf("expected key 'head_commit', got %q", entry.Key)
	}
	if entry.Command != "git log -1 --format='%H %s'" {
		t.Errorf("expected command without comment, got %q", entry.Command)
	}

	// Test that # inside arguments is not treated as a comment
	entry, err = runner.resolveStepDef("!echo 'a#b'")
	if err != nil {
		t.Fatalf("resolveStepDef('!echo a#b') error: %v", err)
	}
	if entry.Key != "echo" {
		t.Errorf("expected key 'echo', got %q", entry.Key)
	}
	if entry.Command != "echo 'a#b'" {
		t.Errorf("expected command unchanged, got %q", entry.Command)
	}

	// Test bash command without comment still works (key = first word)
	entry, err = runner.resolveStepDef("!just test")
	if err != nil {
		t.Fatalf("resolveStepDef('!just test') error: %v", err)
	}
	if entry.Key != "just" {
		t.Errorf("expected key 'just', got %q", entry.Key)
	}

	// Test builtin resolution
	entry, err = runner.resolveStepDef("the edict details")
	if err != nil {
		t.Fatalf("resolveStepDef('the edict details') error: %v", err)
	}
	if entry.Kind != StepDefBuiltin {
		t.Errorf("expected StepDefBuiltin, got %d", entry.Kind)
	}
	if entry.Command != "get_edict" {
		t.Errorf("expected handler 'get_edict', got %q", entry.Command)
	}
	if entry.Key != "edict" {
		t.Errorf("expected key 'edict', got %q", entry.Key)
	}

	// Test unknown pattern
	_, err = runner.resolveStepDef("something that does not match")
	if err == nil {
		t.Error("expected error for unknown pattern")
	}
}

func TestRunGivenStep_Bash(t *testing.T) {
	db := setupRitualTestDB(t)
	registry := NewRitualRegistry()
	mockRunner := &mockCmdRunner{output: "diff output\n", exitCode: "0"}
	runner := NewRitualRunner(registry, nil, nil, db, mockRunner, nil, repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		ID:         "test-exec",
		RitualName: "test",
		EdictID:    100,
	}

	entry := StepDefEntry{
		Kind:    StepDefBash,
		Key:     "git",
		Command: "git diff HEAD",
	}

	result, err := runner.runGivenStep(context.Background(), exec, entry)
	if err != nil {
		t.Fatalf("runGivenStep error: %v", err)
	}
	if result != "diff output\n" {
		t.Errorf("expected 'diff output\\n', got %q", result)
	}
}

func TestRunGivenStep_BashFailure(t *testing.T) {
	db := setupRitualTestDB(t)
	registry := NewRitualRegistry()
	failRunner := &mockCmdRunner{output: "FAIL\n", exitCode: "1"}
	runner := NewRitualRunner(registry, nil, nil, db, failRunner, nil, repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		ID:         "test-exec",
		RitualName: "test",
		EdictID:    100,
	}

	entry := StepDefEntry{
		Kind:    StepDefBash,
		Key:     "test",
		Command: "exit 1",
	}

	_, err := runner.runGivenStep(context.Background(), exec, entry)
	if err == nil {
		t.Fatal("expected error for failing bash given step")
	}
	if !strings.Contains(err.Error(), "exit 1") {
		t.Errorf("expected exit code in error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "FAIL") {
		t.Errorf("expected output in error, got: %v", err)
	}
	// Verify storeGivenResult + exec.Data["error"] are populated on failure
	if exec.Data == nil {
		t.Fatal("exec.Data should not be nil after failure")
	}
	if exec.Data["error"] != "FAIL\n" {
		t.Errorf("expected exec.Data[\"error\"] to contain full output, got %q", exec.Data["error"])
	}
	if exec.Data["test"] != "FAIL\n" {
		t.Errorf("expected exec.Data[\"test\"] to contain full output (via storeGivenResult), got %q", exec.Data["test"])
	}
}

// TestRunGivenStep_MissingToolSkipsWithNote verifies the missing-tool path:
// a bash given step failing with exit 127 and a "command not found" stderr
// does NOT fail the step — the minister receives a note as context instead,
// exec.Data records the situation, and the verdict gate stays the single
// retry mechanism (edict 888: the ceremony must not bleed out hunting a
// missing tool).
func TestRunGivenStep_MissingToolSkipsWithNote(t *testing.T) {
	db := setupRitualTestDB(t)
	registry := NewRitualRegistry()
	missingRunner := &mockCmdRunner{
		output:   "/bin/sh: line 1: sqlite3: command not found\n",
		exitCode: "127",
	}
	runner := NewRitualRunner(registry, nil, nil, db, missingRunner, nil, repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		ID:         "test-exec",
		RitualName: "test",
		EdictID:    100,
	}

	entry := StepDefEntry{
		Kind:    StepDefBash,
		Key:     "probe",
		Command: "sqlite3 court.db 'SELECT 1'",
	}

	result, err := runner.runGivenStep(context.Background(), exec, entry)
	if err != nil {
		t.Fatalf("missing tool must not fail the given step, got: %v", err)
	}
	note, ok := result.(string)
	if !ok || !strings.Contains(note, "tool missing") {
		t.Errorf("expected a note mentioning the missing tool, got %v", result)
	}
	if !strings.Contains(note, "sqlite3") {
		t.Errorf("note must name the missing binary, got %q", note)
	}
	if !strings.Contains(note, "not a test failure") {
		t.Errorf("note must state it is not a test failure, got %q", note)
	}
	if exec.Data["probe_missing_tool"] == nil {
		t.Error("exec.Data must record the missing-tool situation under <key>_missing_tool")
	}
}

// TestRunGivenStep_Exit127WithoutMissingBinaryStillFails guards against
// masking real failures: exit 127 whose stderr does NOT name a missing
// binary must still fail the step.
func TestRunGivenStep_Exit127WithoutMissingBinaryStillFails(t *testing.T) {
	db := setupRitualTestDB(t)
	registry := NewRitualRegistry()
	failRunner := &mockCmdRunner{output: "some other 127 failure\n", exitCode: "127"}
	runner := NewRitualRunner(registry, nil, nil, db, failRunner, nil, repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		ID:         "test-exec",
		RitualName: "test",
		EdictID:    100,
	}

	entry := StepDefEntry{
		Kind:    StepDefBash,
		Key:     "probe",
		Command: "exit 127",
	}

	_, err := runner.runGivenStep(context.Background(), exec, entry)
	if err == nil {
		t.Fatal("exit 127 without a command-not-found stderr must still fail the given step")
	}
	if !strings.Contains(err.Error(), "exit 127") {
		t.Errorf("expected exit code in error, got: %v", err)
	}
}

// TestMissingBinaryRegex pins the stderr patterns the missing-tool detection
// accepts: bash's "command not found" and sh's bare "not found" wording. The
// real zsh format ("zsh:1: command not found: just") is NOT matched — known
// gap, noted in the verdict; the ground runner hardcodes bash so bash/sh
// wording is the operative contract.
func TestMissingBinaryRegex(t *testing.T) {
	cases := []struct {
		name   string
		stderr string
		want   string
	}{
		{"bash wording via sh", "/bin/sh: line 1: sqlite3: command not found\n", "sqlite3"},
		{"bash wording direct", "bash: sqlite3: command not found\n", "sqlite3"},
		{"sh wording", "podman: not found\n", "podman"},
		{"zsh wording (prescribed fix: extract binary after 'command not found:')", "zsh:1: command not found: just\n", "just"},
		{"no match: plain failure", "panic: runtime error\n", ""},
		{"no match: empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := missingBinary(tc.stderr); got != tc.want {
				t.Errorf("missingBinary(%q) = %q, want %q", tc.stderr, got, tc.want)
			}
		})
	}
}

func TestRunThenStep_Bash(t *testing.T) {
	db := setupRitualTestDB(t)
	registry := NewRitualRegistry()

	// Success case
	mockRunner := &mockCmdRunner{output: "ok\n", exitCode: "0"}
	runner := NewRitualRunner(registry, nil, nil, db, mockRunner, nil, repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		ID:         "test-exec",
		RitualName: "test",
		EdictID:    100,
	}

	entry := StepDefEntry{
		Kind:    StepDefBash,
		Key:     "just",
		Command: "just test",
	}

	err := runner.runThenStep(context.Background(), exec, entry)
	if err != nil {
		t.Fatalf("runThenStep success case: %v", err)
	}

	// Failure case
	failRunner := &mockCmdRunner{output: "FAIL\n", exitCode: "1"}
	runner = NewRitualRunner(registry, nil, nil, db, failRunner, nil, repo.RepoInfo{HasVCS: true})

	err = runner.runThenStep(context.Background(), exec, entry)
	if err == nil {
		t.Error("expected error for failing then step")
	}
	if !strings.Contains(err.Error(), "exit 1") {
		t.Errorf("expected exit code in error, got: %v", err)
	}
}

// TestBashStepProgressCarriesExecChannel pins e1171: a bash given/then step
// whose runner is wired to a message channel must emit CommandProgressMsg
// carrying exec.ChannelID(), not "". Otherwise live progress paints whichever
// tab the Ruler happens to be looking at.
func TestBashStepProgressCarriesExecChannel(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(r *RitualRunner, exec *RitualExecution, entry StepDefEntry) error
	}{
		{"given", func(r *RitualRunner, exec *RitualExecution, entry StepDefEntry) error {
			_, err := r.runGivenStep(context.Background(), exec, entry)
			return err
		}},
		{"then", func(r *RitualRunner, exec *RitualExecution, entry StepDefEntry) error {
			return r.runThenStep(context.Background(), exec, entry)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupRitualTestDB(t)
			registry := NewRitualRegistry()

			hostRunner := runners.NewHostRunner(0, t.TempDir())
			msgChan := make(chan runners.Msg, 16)
			hostRunner.SetMessageChannel(msgChan)

			runner := NewRitualRunner(registry, nil, nil, db, hostRunner, slog.Default(), repo.RepoInfo{HasVCS: true})
			exec := &RitualExecution{ID: "test-exec", RitualName: "test", EdictID: 42}
			entry := StepDefEntry{Kind: StepDefBash, Key: "echo", Command: "echo progress-line"}

			done := make(chan error, 1)
			go func() { done <- tc.run(runner, exec, entry) }()

			// No fixed sleep: poll the message channel until a progress chunk
			// arrives or the step finishes and its buffered chunks are drained.
			deadline := time.After(10 * time.Second)
			sawProgress := false
			for !sawProgress {
				select {
				case msg := <-msgChan:
					progress, ok := msg.(runners.CommandProgressMsg)
					if !ok {
						continue
					}
					sawProgress = true
					require.Equal(t, exec.ChannelID(), progress.ChannelID,
						"bash %s progress must be addressed to the edict channel, got %q", tc.name, progress.ChannelID)
					require.NotEmpty(t, progress.ChannelID)
				case err := <-done:
					require.NoError(t, err)
					// Drain whatever landed before completion.
					for {
						select {
						case msg := <-msgChan:
							progress, ok := msg.(runners.CommandProgressMsg)
							if !ok {
								continue
							}
							require.Equal(t, exec.ChannelID(), progress.ChannelID)
							sawProgress = true
						default:
							if !sawProgress {
								t.Fatalf("%s bash step emitted no CommandProgressMsg", tc.name)
							}
							return
						}
					}
				case <-deadline:
					t.Fatalf("timed out waiting for %s bash step progress", tc.name)
				}
			}
			require.NoError(t, <-done)
		})
	}
}

func TestRunThenStep_Multiple(t *testing.T) {
	db := setupRitualTestDB(t)

	// Create ritual with multiple then steps, second one fails
	ritual := &RitualDef{
		Name: "multi-then",
		Steps: []RitualStep{
			{
				Name:     "build",
				Minister: "forge",
				Task:     "build something",
				Then:     []string{"!echo check1", "!exit 1"},
			},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	court := newRitualTestCourt(t, "build\n", nil)
	mockRunner := &mockCallCountRunner{
		results: []runners.Output{
			{Output: "ok\n", ExitCode: "0"},   // first then
			{Output: "FAIL\n", ExitCode: "1"}, // second then
		},
	}
	runner := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, mockRunner, nil, repo.RepoInfo{HasVCS: true})

	ctx := context.Background()
	exec, err := runner.Start(ctx, "multi-then", testEK(8), nil, nil)
	if err != nil {
		t.Fatalf("Start error: %v", err)
	}

	err = runner.Run(ctx, exec)
	if err == nil {
		t.Error("expected error from failing then step")
	}
	if !strings.Contains(err.Error(), "then") {
		t.Errorf("expected 'then' in error message, got: %v", err)
	}
}

func TestAwaitRulerSeal_StageManifestFiles(t *testing.T) {
	db := setupRitualTestDB(t)

	// Migrate edict and manifest tables
	if err := db.AutoMigrate(&storage.Edict{}, &storage.ForgeManifest{}); err != nil {
		t.Fatalf("failed to migrate edict/manifest tables: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, nil, repo.RepoInfo{HasVCS: true})

	// Create test edict
	edict := storage.Edict{
		ID:        1,
		SessionID: "test-session",
		Intent:    "Test manifest staging",
	}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}

	// Create test manifests for 3 files
	manifests := []storage.ForgeManifest{
		{ManifestID: "manifest-1", EdictID: edict.ID, FilePath: "court/ritual.go", Status: storage.ManifestForged},
		{ManifestID: "manifest-2", EdictID: edict.ID, FilePath: "court/builtin_rituals.yaml", Status: storage.ManifestForged},
		{ManifestID: "manifest-3", EdictID: edict.ID, FilePath: "court/ministers.go", Status: storage.ManifestForged},
	}
	for i := range manifests {
		if err := db.Create(&manifests[i]).Error; err != nil {
			t.Fatalf("failed to create manifest %d: %v", i, err)
		}
	}

	// Mock runner to capture git add command
	var stagedFiles string
	mockRunner := &mockCmdRunner{
		output:   "",
		exitCode: "0",
		onRun: func(cmd string) {
			// Extract files from git add command
			if strings.HasPrefix(cmd, "git add ") {
				stagedFiles = strings.TrimPrefix(cmd, "git add ")
			}
		},
	}
	runner = NewRitualRunner(registry, nil, nil, db, mockRunner, nil, repo.RepoInfo{HasVCS: true})

	// Create execution
	exec := &RitualExecution{
		ID:         "test-await-ruler-seal",
		RitualName: "swift-strike",
		EdictID:    edict.ID,
	}

	// Call await_ruler_seal handler
	err := runner.runThen(context.Background(), exec, "await_ruler_seal")
	if err != nil {
		t.Fatalf("runThen(await_ruler_seal) error: %v", err)
	}

	// Verify only manifest files were staged
	expectedFiles := "court/ritual.go court/builtin_rituals.yaml court/ministers.go"
	if stagedFiles != expectedFiles {
		t.Errorf("expected staged files %q, got %q", expectedFiles, stagedFiles)
	}
}

// TestAwaitRulerSeal_CommitsStagedWork is the seal-chain invariant: the staging
// step must commit the manifest files inside the worktree so the edict branch
// carries the work and the ruler's seal meets a clean worktree. Without the
// commit, the seal's rebase aborts and the work never lands on the default
// branch.
func TestAwaitRulerSeal_CommitsStagedWork(t *testing.T) {
	db := setupRitualTestDB(t)
	if err := db.AutoMigrate(&storage.Edict{}, &storage.ForgeManifest{}); err != nil {
		t.Fatalf("failed to migrate edict/manifest tables: %v", err)
	}

	registry := NewRitualRegistry()
	edict := storage.Edict{ID: 1, SessionID: "test-session", Intent: "Test commit", Summary: "feat: committed work"}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}
	if err := db.Create(&storage.ForgeManifest{
		ManifestID: "manifest-1", EdictID: edict.ID, Username: "testuser", Project: "testproject",
		FilePath: "court/ritual.go", Status: storage.ManifestForged,
	}).Error; err != nil {
		t.Fatalf("failed to create manifest: %v", err)
	}

	// `diff --cached --quiet` exits 1 when staged work is present, so the
	// runner must report a non-zero exit for that probe (and 0 for `git add`
	// and `git commit`) or the commit would be skipped.
	mockRunner := &worktreeTestRunner{outputs: map[string]runners.Output{
		"diff --cached": {ExitCode: "1"},
	}}
	runner := NewRitualRunner(registry, nil, nil, db, mockRunner, nil, repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		ID: "test-await-commit", RitualName: "swift-strike",
		EdictID: edict.ID, Username: "testuser", Project: "testproject",
	}
	if err := runner.runThen(context.Background(), exec, "await_ruler_seal"); err != nil {
		t.Fatalf("runThen(await_ruler_seal) error: %v", err)
	}

	joined := mockRunner.joined()
	if !strings.Contains(joined, "git add court/ritual.go") {
		t.Errorf("expected manifest files to be staged, got:\n%s", joined)
	}
	if !strings.Contains(joined, "diff --cached --quiet") {
		t.Errorf("expected an empty-index check before committing, got:\n%s", joined)
	}
	if !strings.Contains(joined, "git commit -m") {
		t.Errorf("expected staged work to be committed, got:\n%s", joined)
	}
	if !strings.Contains(joined, "e1") {
		t.Errorf("expected the commit message to carry the edict suffix, got:\n%s", joined)
	}
}

// TestAwaitRulerSeal_NoCommitWhenIndexEmpty guards the no-empty-commit case: a
// worktree the forge already committed (or one with no staged work) must not
// run `git commit`, which would fail with "nothing to commit".
func TestAwaitRulerSeal_NoCommitWhenIndexEmpty(t *testing.T) {
	db := setupRitualTestDB(t)
	if err := db.AutoMigrate(&storage.Edict{}, &storage.ForgeManifest{}); err != nil {
		t.Fatalf("failed to migrate edict/manifest tables: %v", err)
	}

	registry := NewRitualRegistry()
	edict := storage.Edict{ID: 7, SessionID: "test-session", Intent: "Already committed"}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}
	if err := db.Create(&storage.ForgeManifest{
		ManifestID: "manifest-1", EdictID: edict.ID, Username: "testuser", Project: "testproject",
		FilePath: "court/ritual.go", Status: storage.ManifestForged,
	}).Error; err != nil {
		t.Fatalf("failed to create manifest: %v", err)
	}

	var commands []string
	mockRunner := &mockCmdRunner{
		// diff --cached --quiet exits 0 when nothing is staged.
		exitCode: "0",
		onRun:    func(cmd string) { commands = append(commands, cmd) },
	}
	runner := NewRitualRunner(registry, nil, nil, db, mockRunner, nil, repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		ID: "test-await-nocommit", RitualName: "swift-strike",
		EdictID: edict.ID, Username: "testuser", Project: "testproject",
	}
	if err := runner.runThen(context.Background(), exec, "await_ruler_seal"); err != nil {
		t.Fatalf("runThen(await_ruler_seal) error: %v", err)
	}

	joined := strings.Join(commands, "\n")
	if strings.Contains(joined, "git commit") {
		t.Errorf("must not commit when the index is empty, got:\n%s", joined)
	}
}

// TestCommitStagedWork_RoutesIntoWorktreeAndSurfacesFailures pins the routing
// and error handling of the seal-chain commit: when the execution is routed into
// a worktree every git command must target that worktree (not the Court-wide
// cwd), a runner failure or an unexpected exit must return an error rather than
// silently reporting success, and a missing runner must be refused outright.
func TestCommitStagedWork_RoutesIntoWorktreeAndSurfacesFailures(t *testing.T) {
	t.Run("routes every command into the worktree", func(t *testing.T) {
		mock := &worktreeTestRunner{outputs: map[string]runners.Output{
			"diff --cached": {ExitCode: "1"},
		}}
		r := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, mock, nil, repo.RepoInfo{})
		exec := &RitualExecution{
			EdictID: 531, Username: "u", Project: "p",
			repoInfo: repo.RepoInfo{ProjectRoot: "/tmp/proj", WorktreePath: ".agents/worktrees/e531"},
		}
		exec.runner = mock

		require.NoError(t, r.commitStagedWork(context.Background(), exec))
		joined := mock.joined()
		assert.Contains(t, joined, "git -C /tmp/proj/.agents/worktrees/e531 diff --cached --quiet")
		assert.Contains(t, joined, "git -C /tmp/proj/.agents/worktrees/e531 commit -m")
	})

	t.Run("no runner is refused", func(t *testing.T) {
		r := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, nil, nil, repo.RepoInfo{})
		err := r.commitStagedWork(context.Background(), &RitualExecution{EdictID: 1})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no runner")
	})

	t.Run("index probe failure is surfaced", func(t *testing.T) {
		// Exit 128 is not the documented 0/1 of diff --cached; it must not be
		// mistaken for "nothing staged" nor for "work staged".
		mock := &worktreeTestRunner{outputs: map[string]runners.Output{
			"diff --cached": {ExitCode: "128", Output: "fatal: not a git repository"},
		}}
		exec := &RitualExecution{EdictID: 531}
		exec.runner = mock

		r := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, mock, nil, repo.RepoInfo{})
		err := r.commitStagedWork(context.Background(), exec)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "git diff --cached failed")
		assert.NotContains(t, mock.joined(), "commit -m", "must not commit after a failed index probe")
	})

	t.Run("commit failure is surfaced", func(t *testing.T) {
		mock := &worktreeTestRunner{outputs: map[string]runners.Output{
			"diff --cached": {ExitCode: "1"},
			"commit -m":     {ExitCode: "1", Output: "nothing to commit"},
		}}
		exec := &RitualExecution{EdictID: 531}
		exec.runner = mock

		r := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, mock, nil, repo.RepoInfo{})
		err := r.commitStagedWork(context.Background(), exec)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "git commit failed")
	})
}

// TestSealEdict_PublishesSealGranted pins change #3: the ritual `seal_edict`
// then-handler must publish EventSealGranted (not merely write the seal row),
// so a ritual seal triggers the same worktree merge-and-remove path as
// `:edict seal`. Without the event the edict is sealed while its work is
// silently never landed on the default branch.
func TestSealEdict_PublishesSealGranted(t *testing.T) {
	db := setupRitualTestDB(t)
	if err := db.AutoMigrate(&storage.Edict{}); err != nil {
		t.Fatalf("failed to migrate edicts: %v", err)
	}
	if err := db.Create(&storage.Edict{ID: 42, Username: "testuser", Project: "testproject"}).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}

	var gotEvent storage.CourtEvent
	var gotPayload storage.JSON
	publish := func(_ storage.EdictKey, eventType storage.CourtEvent, payload storage.JSON) uint {
		gotEvent = eventType
		gotPayload = payload
		return 0
	}
	runner := NewRitualRunner(NewRitualRegistry(), nil, publish, db, nil, nil, repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		ID: "test-seal-edict", RitualName: "swift-strike",
		EdictID: 42, Username: "testuser", Project: "testproject",
	}
	if err := runner.runThen(context.Background(), exec, "seal_edict"); err != nil {
		t.Fatalf("runThen(seal_edict) error: %v", err)
	}
	if gotEvent != storage.EventSealGranted {
		t.Fatalf("expected EventSealGranted, got %q", gotEvent)
	}
	if gotPayload["minister_id"] != "ruler" {
		t.Errorf("expected minister_id ruler, got %v", gotPayload["minister_id"])
	}
}

func TestAwaitRulerSeal_NoManifests(t *testing.T) {
	db := setupRitualTestDB(t)

	// Migrate edict and manifest tables
	if err := db.AutoMigrate(&storage.Edict{}, &storage.ForgeManifest{}); err != nil {
		t.Fatalf("failed to migrate edict/manifest tables: %v", err)
	}

	registry := NewRitualRegistry()

	// Create test edict with no manifests
	edict := storage.Edict{
		ID:        1,
		SessionID: "test-session",
		Intent:    "Test no manifests",
	}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}

	// Mock runner - should not be called
	mockRunner := &mockCmdRunner{
		output:   "",
		exitCode: "0",
		onRun: func(cmd string) {
			t.Errorf("git add should not be called when no manifests exist, but got: %s", cmd)
		},
	}
	runner := NewRitualRunner(registry, nil, nil, db, mockRunner, nil, repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		ID:         "test-await-ruler-seal-empty",
		RitualName: "swift-strike",
		EdictID:    edict.ID,
	}

	// Call await_ruler_seal handler - should not error
	err := runner.runThen(context.Background(), exec, "await_ruler_seal")
	if err != nil {
		t.Fatalf("runThen(await_ruler_seal) error with no manifests: %v", err)
	}
}

func TestAwaitRulerSeal_CommaSeparatedFilePaths(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.Edict{}, &storage.ForgeManifest{}); err != nil {
		t.Fatalf("failed to migrate edict/manifest tables: %v", err)
	}

	registry := NewRitualRegistry()

	edict := storage.Edict{
		ID:        1,
		SessionID: "test-session",
		Intent:    "Test comma-separated paths",
	}
	if err := db.Create(&edict).Error; err != nil {
		t.Fatalf("failed to create edict: %v", err)
	}

	// Manifests with comma-separated file paths
	manifests := []storage.ForgeManifest{
		{ManifestID: "manifest-1", EdictID: edict.ID, FilePath: "internal/ministers/def.go, internal/ministers/load.go", Status: storage.ManifestForged},
		{ManifestID: "manifest-2", EdictID: edict.ID, FilePath: "internal/ministers/util.go", Status: storage.ManifestForged},
	}
	for i := range manifests {
		if err := db.Create(&manifests[i]).Error; err != nil {
			t.Fatalf("failed to create manifest %d: %v", i, err)
		}
	}

	var stagedFiles string
	mockRunner := &mockCmdRunner{
		output:   "",
		exitCode: "0",
		onRun: func(cmd string) {
			if strings.HasPrefix(cmd, "git add ") {
				stagedFiles = strings.TrimPrefix(cmd, "git add ")
			}
		},
	}
	runner := NewRitualRunner(registry, nil, nil, db, mockRunner, nil, repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		ID:         "test-await-ruler-seal-comma",
		RitualName: "swift-strike",
		EdictID:    edict.ID,
	}

	err := runner.runThen(context.Background(), exec, "await_ruler_seal")
	if err != nil {
		t.Fatalf("runThen(await_ruler_seal) error: %v", err)
	}

	expectedFiles := "internal/ministers/def.go internal/ministers/load.go internal/ministers/util.go"
	if stagedFiles != expectedFiles {
		t.Errorf("expected staged files %q, got %q", expectedFiles, stagedFiles)
	}
}

func TestCheckVerdictsPassed_AllApproved(t *testing.T) {
	db := setupRitualTestDB(t)

	// Ensure JudgeVerdict table exists for the verdict check query
	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	// Create manifests with approved status
	manifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestLive,
	}
	if err := db.Create(&manifest).Error; err != nil {
		t.Fatalf("Failed to create manifest: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_verdicts_passed")
	if err != nil {
		t.Errorf("Expected no error when all manifests approved, got: %v", err)
	}
}

// TestCheckVerdictsPassed_SomeRejected verifies the handler fails when any manifest is rejected
func TestCheckVerdictsPassed_SomeRejected(t *testing.T) {
	db := setupRitualTestDB(t)

	// Ensure JudgeVerdict table exists for the verdict check query
	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	// Create one approved and one rejected manifest
	forged := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "good.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "good.go",
		Status:     storage.ManifestLive,
	}
	rejected := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "bad.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "bad.go",
		Status:     storage.ManifestRejected,
	}
	if err := db.Create(&forged).Error; err != nil {
		t.Fatalf("Failed to create forged manifest: %v", err)
	}
	if err := db.Create(&rejected).Error; err != nil {
		t.Fatalf("Failed to create rejected manifest: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_verdicts_passed")
	if err == nil {
		t.Error("Expected error when some manifests are rejected, got nil")
	}
	if !strings.Contains(err.Error(), "verdict check failed") {
		t.Errorf("Expected error to contain 'verdict check failed', got: %v", err)
	}
	if !strings.Contains(err.Error(), "bad.go") {
		t.Errorf("Expected error to mention rejected file 'bad.go', got: %v", err)
	}
}

// TestCheckVerdictsPassed_AllRejected verifies the handler fails when all manifests are rejected
func TestCheckVerdictsPassed_AllRejected(t *testing.T) {
	db := setupRitualTestDB(t)

	// Ensure JudgeVerdict table exists for the verdict check query
	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	// Create multiple rejected manifests
	manifests := []storage.ForgeManifest{
		{
			ManifestID: GenerateID("manifest", "1", "test", "file1.go"),
			EdictID:    1,
			Username:   "testuser",
			Project:    "testproject",
			FilePath:   "file1.go",
			Status:     storage.ManifestRejected,
		},
		{
			ManifestID: GenerateID("manifest", "1", "test", "file2.go"),
			EdictID:    1,
			Username:   "testuser",
			Project:    "testproject",
			FilePath:   "file2.go",
			Status:     storage.ManifestRejected,
		},
	}
	for _, m := range manifests {
		if err := db.Create(&m).Error; err != nil {
			t.Fatalf("Failed to create manifest: %v", err)
		}
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_verdicts_passed")
	if err == nil {
		t.Error("Expected error when all manifests are rejected, got nil")
	}
	if !strings.Contains(err.Error(), "2 manifest(s) rejected") {
		t.Errorf("Expected error to mention '2 manifest(s) rejected', got: %v", err)
	}
}

// TestCheckVerdictsPassed_NoManifests verifies the handler passes when no manifests exist
func TestCheckVerdictsPassed_NoManifests(t *testing.T) {
	db := setupRitualTestDB(t)

	// Ensure JudgeVerdict table exists for the verdict check query
	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_verdicts_passed")
	if err != nil {
		t.Errorf("Expected no error when no manifests exist, got: %v", err)
	}
}

// TestCheckVerdictsPassed_FailedVerdict verifies that check_verdicts_passed returns an error
// when a JudgeVerdict has outcome='failed', even if the ForgeManifest status is not ManifestRejected.
// These are separate concepts: manifest status vs verdict outcome.
func TestCheckVerdictsPassed_FailedVerdict(t *testing.T) {
	db := setupRitualTestDB(t)

	// Ensure JudgeVerdict table exists
	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	// Create a ForgeManifest with quenched status (passing manifest)
	manifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestQuenched, // Passing manifest status
	}
	if err := db.Create(&manifest).Error; err != nil {
		t.Fatalf("Failed to create manifest: %v", err)
	}

	// Create a JudgeVerdict with failed outcome for the same manifest
	verdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "1", "test", "file.go"),
		ManifestID: manifest.ManifestID,
		TestSuite:  "unit",
		Outcome:    storage.VerdictFailed, // Failed verdict outcome
	}
	if err := db.Create(&verdict).Error; err != nil {
		t.Fatalf("Failed to create verdict: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	// Call check_verdicts_passed - should return error for failed verdict
	err := runner.runThen(context.Background(), exec, "check_verdicts_passed")
	if err == nil {
		t.Error("Expected error when verdict outcome is failed, got nil")
	}
	if !strings.Contains(err.Error(), "verdict check failed") {
		t.Errorf("Expected error to contain 'verdict check failed', got: %v", err)
	}
}

// TestCheckPrecedentApproved_AllApproved verifies the handler passes when all precedents are approved
func TestCheckPrecedentApproved_AllApproved(t *testing.T) {
	db := setupRitualTestDB(t)

	// Ensure CensorPrecedent table exists
	if err := db.AutoMigrate(&storage.CensorPrecedent{}); err != nil {
		t.Fatalf("Failed to migrate CensorPrecedent: %v", err)
	}

	// Create a manifest and an approved precedent
	manifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestLive,
	}
	if err := db.Create(&manifest).Error; err != nil {
		t.Fatalf("Failed to create manifest: %v", err)
	}

	precedent := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "1", "test", "file.go"),
		ManifestID:  manifest.ManifestID,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "style",
		Ruling:      storage.PrecedentApproved,
	}
	if err := db.Create(&precedent).Error; err != nil {
		t.Fatalf("Failed to create precedent: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_precedent_approved")
	if err != nil {
		t.Errorf("Expected no error when all precedents approved, got: %v", err)
	}
}

// TestCheckPrecedentApproved_SomeRejected verifies the handler fails when any precedent is rejected
func TestCheckPrecedentApproved_SomeRejected(t *testing.T) {
	db := setupRitualTestDB(t)

	// Ensure CensorPrecedent table exists
	if err := db.AutoMigrate(&storage.CensorPrecedent{}); err != nil {
		t.Fatalf("Failed to migrate CensorPrecedent: %v", err)
	}

	// Create two manifests — one with approved precedent, one with rejected
	goodManifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "good.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "good.go",
		Status:     storage.ManifestLive,
	}
	badManifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "bad.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "bad.go",
		Status:     storage.ManifestLive,
	}
	if err := db.Create(&goodManifest).Error; err != nil {
		t.Fatalf("Failed to create good manifest: %v", err)
	}
	if err := db.Create(&badManifest).Error; err != nil {
		t.Fatalf("Failed to create bad manifest: %v", err)
	}

	approvedPrec := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "1", "test", "good.go"),
		ManifestID:  goodManifest.ManifestID,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "style",
		Ruling:      storage.PrecedentApproved,
	}
	rejectedPrec := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "1", "test", "bad.go"),
		ManifestID:  badManifest.ManifestID,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "security",
		Ruling:      storage.PrecedentRejected,
	}
	if err := db.Create(&approvedPrec).Error; err != nil {
		t.Fatalf("Failed to create approved precedent: %v", err)
	}
	if err := db.Create(&rejectedPrec).Error; err != nil {
		t.Fatalf("Failed to create rejected precedent: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_precedent_approved")
	if err == nil {
		t.Error("Expected error when some precedents are rejected, got nil")
	}
	if !strings.Contains(err.Error(), "precedent check failed") {
		t.Errorf("Expected error to contain 'precedent check failed', got: %v", err)
	}
	if !strings.Contains(err.Error(), "1 precedent(s) rejected") {
		t.Errorf("Expected error to mention '1 precedent(s) rejected', got: %v", err)
	}
}

// TestCheckPrecedentApproved_NoPrecedents verifies the handler passes when no precedents exist
func TestCheckPrecedentApproved_NoPrecedents(t *testing.T) {
	db := setupRitualTestDB(t)

	// Ensure CensorPrecedent table exists
	if err := db.AutoMigrate(&storage.CensorPrecedent{}); err != nil {
		t.Fatalf("Failed to migrate CensorPrecedent: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_precedent_approved")
	if err != nil {
		t.Errorf("Expected no error when no precedents exist, got: %v", err)
	}
}

// TestCheckPrecedentApproved_RejectedThenApproved verifies latest-wins: an approved
// precedent after a rejected one should pass.
func TestCheckPrecedentApproved_RejectedThenApproved(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.CensorPrecedent{}); err != nil {
		t.Fatalf("Failed to migrate CensorPrecedent: %v", err)
	}

	manifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestLive,
	}
	if err := db.Create(&manifest).Error; err != nil {
		t.Fatalf("Failed to create manifest: %v", err)
	}

	// Old rejected precedent
	rejectedPrec := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "1", "test", "file.go"),
		ManifestID:  manifest.ManifestID,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "style",
		Ruling:      storage.PrecedentRejected,
	}
	if err := db.Create(&rejectedPrec).Error; err != nil {
		t.Fatalf("Failed to create rejected precedent: %v", err)
	}

	// Newer approved precedent — manually set created_at to be later
	approvedPrec := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "2", "test", "file.go"),
		ManifestID:  manifest.ManifestID,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "style",
		Ruling:      storage.PrecedentApproved,
	}
	if err := db.Create(&approvedPrec).Error; err != nil {
		t.Fatalf("Failed to create approved precedent: %v", err)
	}
	// Ensure approvedPrec has a later created_at
	approvedPrec.CreatedAt = rejectedPrec.CreatedAt.Add(time.Minute)
	db.Model(&storage.CensorPrecedent{}).Where("precedent_id = ?", approvedPrec.PrecedentID).Update("created_at", approvedPrec.CreatedAt)

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_precedent_approved")
	if err != nil {
		t.Errorf("Expected no error when latest precedent is approved, got: %v", err)
	}
}

// TestCheckPrecedentApproved_RejectedIsLatest verifies that when the latest precedent
// is rejected, the check fails even if there's an older approved one.
func TestCheckPrecedentApproved_RejectedIsLatest(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.CensorPrecedent{}); err != nil {
		t.Fatalf("Failed to migrate CensorPrecedent: %v", err)
	}

	manifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestLive,
	}
	if err := db.Create(&manifest).Error; err != nil {
		t.Fatalf("Failed to create manifest: %v", err)
	}

	// Old approved precedent
	approvedPrec := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "1", "test", "file.go"),
		ManifestID:  manifest.ManifestID,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "style",
		Ruling:      storage.PrecedentApproved,
	}
	if err := db.Create(&approvedPrec).Error; err != nil {
		t.Fatalf("Failed to create approved precedent: %v", err)
	}

	// Newer rejected precedent
	rejectedPrec := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "2", "test", "file.go"),
		ManifestID:  manifest.ManifestID,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "style",
		Ruling:      storage.PrecedentRejected,
	}
	if err := db.Create(&rejectedPrec).Error; err != nil {
		t.Fatalf("Failed to create rejected precedent: %v", err)
	}
	rejectedPrec.CreatedAt = approvedPrec.CreatedAt.Add(time.Minute)
	db.Model(&storage.CensorPrecedent{}).Where("precedent_id = ?", rejectedPrec.PrecedentID).Update("created_at", rejectedPrec.CreatedAt)

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_precedent_approved")
	if err == nil {
		t.Error("Expected error when latest precedent is rejected, got nil")
	}
	if !strings.Contains(err.Error(), "precedent check failed") {
		t.Errorf("Expected error to contain 'precedent check failed', got: %v", err)
	}
}

// TestCheckPrecedentApproved_SupersededRejectedManifestDoesNotBlock is the e876
// regression test for the cross-reforge gate bug: an OLDER manifest for the same
// file_path carrying a rejected precedent must not block once a NEWER manifest
// for that file_path exists and is approved. Latest-wins keyed by manifest_id
// alone leaves the round-1 rejection "latest for its manifest" forever, so the
// edict could never ascend (observed on e874).
func TestCheckPrecedentApproved_SupersededRejectedManifestDoesNotBlock(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.CensorPrecedent{}); err != nil {
		t.Fatalf("Failed to migrate CensorPrecedent: %v", err)
	}

	oldManifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestRejected,
	}
	newManifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "2", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestQuenched,
	}
	for _, m := range []*storage.ForgeManifest{&oldManifest, &newManifest} {
		if err := db.Create(m).Error; err != nil {
			t.Fatalf("Failed to create manifest: %v", err)
		}
	}
	db.Model(&storage.ForgeManifest{}).Where("manifest_id = ?", newManifest.ManifestID).
		Update("created_at", oldManifest.CreatedAt.Add(time.Minute))

	rejectedPrec := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "1", "test", "file.go"),
		ManifestID:  oldManifest.ManifestID,
		EdictID:     1,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "edict_comment_requirements",
		Ruling:      storage.PrecedentRejected,
	}
	approvedPrec := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "2", "test", "file.go"),
		ManifestID:  newManifest.ManifestID,
		EdictID:     1,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "chancellor_code_review",
		Ruling:      storage.PrecedentApproved,
	}
	for _, p := range []*storage.CensorPrecedent{&rejectedPrec, &approvedPrec} {
		if err := db.Create(p).Error; err != nil {
			t.Fatalf("Failed to create precedent: %v", err)
		}
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}
	if err := runner.runThen(context.Background(), exec, "check_precedent_approved"); err != nil {
		t.Errorf("Expected superseded manifest's rejected precedent not to block, got: %v", err)
	}
}

// TestCheckPrecedentApproved_CurrentManifestRejectedPrecedentBlocks pins the
// no-weakening half of e876: a rejected precedent on the CURRENT (latest)
// manifest for a file_path must still fail the gate.
func TestCheckPrecedentApproved_CurrentManifestRejectedPrecedentBlocks(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.CensorPrecedent{}); err != nil {
		t.Fatalf("Failed to migrate CensorPrecedent: %v", err)
	}

	oldManifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestQuenched,
	}
	newManifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "2", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestQuenched,
	}
	for _, m := range []*storage.ForgeManifest{&oldManifest, &newManifest} {
		if err := db.Create(m).Error; err != nil {
			t.Fatalf("Failed to create manifest: %v", err)
		}
	}
	db.Model(&storage.ForgeManifest{}).Where("manifest_id = ?", newManifest.ManifestID).
		Update("created_at", oldManifest.CreatedAt.Add(time.Minute))

	approvedPrec := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "1", "test", "file.go"),
		ManifestID:  oldManifest.ManifestID,
		EdictID:     1,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "style",
		Ruling:      storage.PrecedentApproved,
	}
	rejectedPrec := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "2", "test", "file.go"),
		ManifestID:  newManifest.ManifestID,
		EdictID:     1,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "security",
		Ruling:      storage.PrecedentRejected,
	}
	for _, p := range []*storage.CensorPrecedent{&approvedPrec, &rejectedPrec} {
		if err := db.Create(p).Error; err != nil {
			t.Fatalf("Failed to create precedent: %v", err)
		}
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}
	err := runner.runThen(context.Background(), exec, "check_precedent_approved")
	if err == nil {
		t.Error("Expected error when the current manifest's latest precedent is rejected, got nil")
	}
	if !strings.Contains(err.Error(), "precedent check failed") {
		t.Errorf("Expected error to contain 'precedent check failed', got: %v", err)
	}
}

// TestCheckVerdictsPassed_FailedThenPassed verifies latest-wins: a passed
// verdict after a failed one should pass.
func TestCheckVerdictsPassed_FailedThenPassed(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	manifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestQuenched,
	}
	if err := db.Create(&manifest).Error; err != nil {
		t.Fatalf("Failed to create manifest: %v", err)
	}

	// Old failed verdict
	failedVerdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "1", "test", "file.go"),
		ManifestID: manifest.ManifestID,
		TestSuite:  "unit",
		Outcome:    storage.VerdictFailed,
	}
	if err := db.Create(&failedVerdict).Error; err != nil {
		t.Fatalf("Failed to create failed verdict: %v", err)
	}

	// Newer passed verdict
	passedVerdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "2", "test", "file.go"),
		ManifestID: manifest.ManifestID,
		TestSuite:  "unit",
		Outcome:    storage.VerdictPassed,
	}
	if err := db.Create(&passedVerdict).Error; err != nil {
		t.Fatalf("Failed to create passed verdict: %v", err)
	}
	passedVerdict.CreatedAt = failedVerdict.CreatedAt.Add(time.Minute)
	db.Model(&storage.JudgeVerdict{}).Where("verdict_id = ?", passedVerdict.VerdictID).Update("created_at", passedVerdict.CreatedAt)

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_verdicts_passed")
	if err != nil {
		t.Errorf("Expected no error when latest verdict is passed, got: %v", err)
	}
}

func TestRitualRunner_RepoInfoStoredAndUsed(t *testing.T) {
	// Verify that the repoInfo passed to NewRitualRunner is stored in r.repoInfo
	// and used by expressions, not re-fetched via GetRepoInfo().
	t.Run("repoInfo is stored from constructor argument", func(t *testing.T) {
		info := repo.RepoInfo{
			ProjectRoot:  "/explicit/daemon/root",
			Branch:       "custom-branch",
			IsWorktree:   true,
			WorktreePath: "worktrees/custom",
			Slug:         "owner/repo",
		}
		registry := NewRitualRegistry()
		runner := NewRitualRunner(registry, nil, nil, nil, nil, nil, info)

		// The runner's repoInfo field should match what was passed in
		assert.Equal(t, info, runner.repoInfo, "RitualRunner should store the repoInfo passed to constructor")
	})

	t.Run("repoInfo with empty ProjectRoot", func(t *testing.T) {
		info := repo.RepoInfo{} // all zero values
		registry := NewRitualRegistry()
		runner := NewRitualRunner(registry, nil, nil, nil, nil, nil, info)

		assert.Equal(t, "", runner.repoInfo.ProjectRoot, "empty ProjectRoot should be stored as-is")
		assert.Equal(t, "", runner.repoInfo.Branch, "empty Branch should be stored as-is")
	})

	t.Run("repoInfo differs from os.Getwd", func(t *testing.T) {
		// In daemon mode, repoInfo.ProjectRoot may differ from the process cwd.
		// The RitualRunner should use the provided repoInfo, not call GetRepoInfo().
		daemonRoot := "/daemon/project/root"
		info := repo.RepoInfo{
			ProjectRoot: daemonRoot,
			Branch:      "main",
		}
		registry := NewRitualRegistry()
		runner := NewRitualRunner(registry, nil, nil, nil, nil, nil, info)

		// Verify the runner stores the daemon root, not os.Getwd()
		assert.Equal(t, daemonRoot, runner.repoInfo.ProjectRoot)
	})

	t.Run("SetConfig updates repoInfo when ProjectRoot is non-empty", func(t *testing.T) {
		// This is the core daemon-mode bug: the RitualRunner is created at
		// daemon startup with empty repoInfo. SetContext/ConfigureModel later
		// supplies the real root, but the runner never sees it unless
		// SetConfig propagates repoInfo.
		registry := NewRitualRegistry()
		runner := NewRitualRunner(registry, nil, nil, nil, nil, nil, repo.RepoInfo{})

		// Before SetConfig: empty ProjectRoot
		assert.Equal(t, "", runner.repoInfo.ProjectRoot)

		// Simulate what ConfigureModel does after the first handshake
		updatedInfo := repo.RepoInfo{ProjectRoot: "/client/project", Branch: "main", Slug: "org/repo"}
		runner.SetConfig(nil, "org/repo", updatedInfo, nil)

		assert.Equal(t, "/client/project", runner.repoInfo.ProjectRoot)
		assert.Equal(t, "main", runner.repoInfo.Branch)
	})

	t.Run("SetConfig does not overwrite repoInfo with empty ProjectRoot", func(t *testing.T) {
		registry := NewRitualRegistry()
		runner := NewRitualRunner(registry, nil, nil, nil, nil, nil, repo.RepoInfo{
			ProjectRoot: "/existing/root",
		})

		// SetConfig with empty repoInfo should preserve the existing root
		runner.SetConfig(nil, "", repo.RepoInfo{}, nil)
		assert.Equal(t, "/existing/root", runner.repoInfo.ProjectRoot, "empty repoInfo should not overwrite existing ProjectRoot")
	})
}

func TestGetInfrastructureTemplates_ResolvesAgainstProjectRoot(t *testing.T) {
	// Create a temp dir to serve as the "project root" — distinct from CWD.
	projectRoot := t.TempDir()

	// Verify CWD is NOT the project root (the split-brain scenario).
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NotEqual(t, projectRoot, cwd, "project root must differ from CWD for a meaningful test")

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, nil, nil, nil, repo.RepoInfo{
		ProjectRoot: projectRoot,
		Slug:        "test/project",
	})

	result, err := runner.getInfrastructureTemplates(context.Background(), nil)
	require.NoError(t, err)

	resultMap, ok := result.(map[string]interface{})
	require.True(t, ok, "result should be a map")

	// Verify template_files contains absolute paths under projectRoot
	templateFiles, ok := resultMap["template_files"].([]string)
	require.True(t, ok, "template_files should be []string")
	require.NotEmpty(t, templateFiles, "all files are new, so template_files should not be empty")

	for _, f := range templateFiles {
		assert.True(t, filepath.IsAbs(f), "template_file path should be absolute: %s", f)
		assert.Contains(t, f, projectRoot, "template_file path should be under project root: %s", f)
	}

	// Verify directories are absolute and under projectRoot
	dirs, ok := resultMap["directories"].([]string)
	require.True(t, ok, "directories should be []string")
	for _, d := range dirs {
		assert.True(t, filepath.IsAbs(d), "directory path should be absolute: %s", d)
		assert.Contains(t, d, projectRoot, "directory path should be under project root: %s", d)
	}

	// Verify files were actually written to disk under projectRoot
	expectedFiles := []string{
		filepath.Join(projectRoot, "Justfile"),
		filepath.Join(projectRoot, ".agents/asimi.conf"),
		filepath.Join(projectRoot, ".agents/sandbox/Dockerfile"),
		filepath.Join(projectRoot, ".agents/sandbox/bashrc"),
		filepath.Join(projectRoot, ".agents/sandbox/asimi_runtime.sh"),
	}
	for _, f := range expectedFiles {
		info, err := os.Stat(f)
		require.NoError(t, err, "file should exist at %s", f)
		assert.NotZero(t, info.Size(), "file should not be empty: %s", f)
	}

	// Verify directory was created with os.MkdirAll (not HostRun)
	dirInfo, err := os.Stat(filepath.Join(projectRoot, ".agents", "sandbox"))
	require.NoError(t, err, ".agents/sandbox directory should exist")
	assert.True(t, dirInfo.IsDir(), ".agents/sandbox should be a directory")
}

func TestGetInfrastructureTemplates_MergesSandboxRecipesIntoExistingJustfile(t *testing.T) {
	projectRoot := t.TempDir()
	existing := "test:\n    go test ./...\n"
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "Justfile"), []byte(existing), 0o644))

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, nil, nil, nil, repo.RepoInfo{
		ProjectRoot: projectRoot,
		Slug:        "test/project",
	})

	_, err := runner.getInfrastructureTemplates(context.Background(), nil)
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(projectRoot, "Justfile"))
	require.NoError(t, err)
	assert.Contains(t, string(content), "test:\n    go test ./...", "existing recipes should be kept")
	assert.Regexp(t, `(?m)^build-sandbox:`, string(content), "existing Justfile should gain build-sandbox recipe")
	assert.Regexp(t, `(?m)^clean-sandbox:`, string(content), "existing Justfile should gain clean-sandbox recipe")
}

func TestGetInfrastructureTemplates_KeepsParameterizedSandboxRecipe(t *testing.T) {
	projectRoot := t.TempDir()
	existing := "@build-sandbox env:\n    echo building {{env}}\n\nclean-sandbox:\n    echo clean\n"
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "Justfile"), []byte(existing), 0o644))

	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, nil, nil, repo.RepoInfo{
		ProjectRoot: projectRoot,
		Slug:        "test/project",
	})

	_, err := runner.getInfrastructureTemplates(context.Background(), nil)
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(projectRoot, "Justfile"))
	require.NoError(t, err)
	assert.Equal(t, existing, string(content), "parameterized and quiet sandbox recipes should not be duplicated")
}

func TestGetInfrastructureTemplates_PreservesExistingFiles(t *testing.T) {
	projectRoot := t.TempDir()

	// Pre-create a Dockerfile with custom content
	sandboxDir := filepath.Join(projectRoot, ".agents", "sandbox")
	require.NoError(t, os.MkdirAll(sandboxDir, 0o755))

	customDockerfile := "FROM custom-base:latest\n"
	require.NoError(t, os.WriteFile(filepath.Join(sandboxDir, "Dockerfile"), []byte(customDockerfile), 0o644))

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, nil, nil, nil, repo.RepoInfo{
		ProjectRoot: projectRoot,
		Slug:        "test/project",
	})

	result, err := runner.getInfrastructureTemplates(context.Background(), nil)
	require.NoError(t, err)

	resultMap := result.(map[string]interface{})
	templateFiles := resultMap["template_files"].([]string)

	// Dockerfile should NOT appear in createdFiles since it already existed
	for _, f := range templateFiles {
		assert.NotContains(t, f, "Dockerfile", "existing Dockerfile should not be overwritten")
	}

	// The pre-existing Dockerfile should be unchanged
	content, err := os.ReadFile(filepath.Join(sandboxDir, "Dockerfile"))
	require.NoError(t, err)
	assert.Equal(t, customDockerfile, string(content), "existing Dockerfile should be preserved")
}

func TestGetInfrastructureTemplates_SlugSubstitution(t *testing.T) {
	projectRoot := t.TempDir()

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, nil, nil, nil, repo.RepoInfo{
		ProjectRoot: projectRoot,
		Slug:        "myorg/myrepo",
	})

	_, err := runner.getInfrastructureTemplates(context.Background(), nil)
	require.NoError(t, err)

	// The marker must be replaced with the resolved slug: the generated
	// Justfile's PROJECT_NAME and asimi.conf's image_name must name the same
	// project, so build-sandbox tags the image the runner looks up.
	justfileContent, err := os.ReadFile(filepath.Join(projectRoot, "Justfile"))
	require.NoError(t, err)
	assert.Contains(t, string(justfileContent), `PROJECT_NAME := "myorg/myrepo"`,
		"the configured slug must reach the generated Justfile")
	assert.NotContains(t, string(justfileContent), "CHANGE_ME",
		"the PROJECT_NAME marker must be substituted, not left in place")
	assert.NotContains(t, string(justfileContent), "git config",
		"PROJECT_NAME must come from the resolved slug, not a shell expression derived from the git remote")

	// Check asimi.conf has slug-based image name
	confContent, err := os.ReadFile(filepath.Join(projectRoot, ".agents", "asimi.conf"))
	require.NoError(t, err)
	assert.Contains(t, string(confContent), `image_name = "localhost/asimi/sandbox/myorg/myrepo:latest"`)
	assert.Contains(t, string(confContent), `project = "myorg/myrepo"`)
}

func TestGetInfrastructureTemplates_SlugSubstitutionLowercasesImage(t *testing.T) {
	projectRoot := t.TempDir()

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, nil, nil, nil, repo.RepoInfo{
		ProjectRoot: projectRoot,
		Slug:        "myorg/myproject",
	})

	_, err := runner.getInfrastructureTemplates(context.Background(), nil)
	require.NoError(t, err)

	// The slug is canonical lowercase at its source, so the runner uses it
	// verbatim for both the image_name and project without any ToLower.
	confContent, err := os.ReadFile(filepath.Join(projectRoot, ".agents", "asimi.conf"))
	require.NoError(t, err)
	assert.Contains(t, string(confContent), `image_name = "localhost/asimi/sandbox/myorg/myproject:latest"`)
	assert.Contains(t, string(confContent), `project = "myorg/myproject"`)
}

func TestGetInfrastructureTemplates_TemplateFilesListSorted(t *testing.T) {
	// Ensure createdFiles list is deterministic (map iteration order is random in Go).
	// This matters because the LLM receives template_files in the prompt.
	projectRoot := t.TempDir()

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, nil, nil, nil, repo.RepoInfo{
		ProjectRoot: projectRoot,
	})

	result, err := runner.getInfrastructureTemplates(context.Background(), nil)
	require.NoError(t, err)

	resultMap := result.(map[string]interface{})
	templateFiles := resultMap["template_files"].([]string)

	// Verify sorted for determinism
	sorted := make([]string, len(templateFiles))
	copy(sorted, templateFiles)
	sort.Strings(sorted)
	assert.Equal(t, sorted, templateFiles, "template_files should be sorted for determinism")
}

func TestGetLings(t *testing.T) {
	db := setupRitualTestDB(t)

	// Migrate Ling table
	require.NoError(t, db.AutoMigrate(&storage.Ling{}, &storage.Edict{}))

	// Create edict
	edict := &storage.Edict{SessionID: "test-session", Intent: "Test lings", Username: "testuser", Project: "testproject"}
	require.NoError(t, db.Create(edict).Error)
	require.NoError(t, storage.NewSealService(db).GrantSeal(edict.Key(), "ruler", "intent", nil))

	// Create lings for the edict
	lings := []storage.Ling{
		{LingID: "ling-1", EdictID: edict.ID, Username: "testuser", Project: "testproject", Description: "Phase 1", Status: storage.LingPending},
		{LingID: "ling-2", EdictID: edict.ID, Username: "testuser", Project: "testproject", Description: "Phase 2", Dependencies: storage.StringArray{"ling-1"}, Status: storage.LingPending},
	}
	for i := range lings {
		require.NoError(t, db.Create(&lings[i]).Error)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	// Call getLings
	key := storage.EdictKey{ID: edict.ID, Username: "testuser", Project: "testproject"}
	result, err := runner.getLings(key)
	require.NoError(t, err)

	resultList, ok := result.([]map[string]interface{})
	require.True(t, ok, "result should be []map[string]interface{}")
	require.Len(t, resultList, 2)

	// Verify first ling
	assert.Equal(t, "ling-1", resultList[0]["ling_id"])
	assert.Equal(t, "Phase 1", resultList[0]["description"])
	assert.Equal(t, "pending", resultList[0]["status"])

	// Verify second ling has dependencies
	assert.Equal(t, "ling-2", resultList[1]["ling_id"])
	assert.Equal(t, "Phase 2", resultList[1]["description"])
	deps, ok := resultList[1]["dependencies"].(storage.StringArray)
	assert.True(t, ok)
	assert.Contains(t, deps, "ling-1")
}

func TestGetLings_NoLings(t *testing.T) {
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Ling{}, &storage.Edict{}))

	edict := &storage.Edict{SessionID: "test-session", Intent: "No lings", Username: "testuser", Project: "testproject"}
	require.NoError(t, db.Create(edict).Error)

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	key := storage.EdictKey{ID: edict.ID, Username: "testuser", Project: "testproject"}
	_, err := runner.getLings(key)
	assert.Error(t, err, "should error when no lings found")
	assert.Contains(t, err.Error(), "no lings found")
}

func TestRecordLingCompleted(t *testing.T) {
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Ling{}, &storage.Edict{}))

	// Create edict
	edict := &storage.Edict{SessionID: "test-session", Intent: "Test ling completion", Username: "testuser", Project: "testproject"}
	require.NoError(t, db.Create(edict).Error)

	// Create pending ling
	ling := &storage.Ling{
		LingID:   "ling-complete-1",
		EdictID:  edict.ID,
		Username: "testuser",
		Project:  "testproject",
		Status:   storage.LingPending,
	}
	require.NoError(t, db.Create(ling).Error)

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	// Create execution with item containing ling_id
	exec := &RitualExecution{
		EdictID:  edict.ID,
		Username: "testuser",
		Project:  "testproject",
		Data: storage.JSON{
			"item": map[string]interface{}{
				"ling_id":     "ling-complete-1",
				"description": "Phase 1 work",
			},
		},
	}

	// Call record_ling_completed handler
	err := runner.runThen(context.Background(), exec, "record_ling_completed")
	require.NoError(t, err)

	// Verify ling status was updated
	var updated storage.Ling
	require.NoError(t, db.First(&updated, "ling_id = ?", "ling-complete-1").Error)
	assert.Equal(t, storage.LingDone, updated.Status)
}

func TestRecordLingCompleted_NoLingID(t *testing.T) {
	db := setupRitualTestDB(t)

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	// Create execution without item
	exec := &RitualExecution{
		EdictID: 1,
		Data:    storage.JSON{},
	}

	// Should not error when no item in context
	err := runner.runThen(context.Background(), exec, "record_ling_completed")
	assert.NoError(t, err)
}

func TestRecordLingCompleted_LingNotFound(t *testing.T) {
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Ling{}, &storage.Edict{}))

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	// Create execution with item containing a ling_id that doesn't exist in DB
	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
		Data: storage.JSON{
			"item": map[string]interface{}{
				"ling_id":     "nonexistent-ling",
				"description": "Phase 1 work",
			},
		},
	}

	// Should error when ling not found in database
	err := runner.runThen(context.Background(), exec, "record_ling_completed")
	assert.Error(t, err, "should error when ling_id not found in DB")
	assert.Contains(t, err.Error(), "ling not found")
}

func TestRecordLingCompleted_EmptyLingID(t *testing.T) {
	db := setupRitualTestDB(t)

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	// Create execution with item containing empty ling_id
	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
		Data: storage.JSON{
			"item": map[string]interface{}{
				"ling_id":     "",
				"description": "Phase 1 work",
			},
		},
	}

	// Should not error when ling_id is empty — skip silently
	err := runner.runThen(context.Background(), exec, "record_ling_completed")
	assert.NoError(t, err, "empty ling_id should be skipped silently")
}

func TestForkWithGiven_LoadsLingsBeforeFork(t *testing.T) {
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Ling{}, &storage.Edict{}))

	// Create edict
	edict := &storage.Edict{SessionID: "test-session", Intent: "Fork with lings test", Username: "testuser", Project: "testproject"}
	require.NoError(t, db.Create(edict).Error)
	require.NoError(t, storage.NewSealService(db).GrantSeal(edict.Key(), "ruler", "intent", nil))

	// Create lings
	require.NoError(t, db.Create(&storage.Ling{
		LingID: "ling-f1", EdictID: edict.ID, Username: "testuser", Project: "testproject",
		Description: "Fix file A", Status: storage.LingPending,
	}).Error)
	require.NoError(t, db.Create(&storage.Ling{
		LingID: "ling-f2", EdictID: edict.ID, Username: "testuser", Project: "testproject",
		Description: "Fix file B", Status: storage.LingPending,
	}).Error)

	ritual := &RitualDef{
		Name: "fork-lings-test",
		Steps: []RitualStep{
			{
				Name:  "implementing",
				Given: []string{"the edict lings"},
				Fork: &ForkDef{
					Over:      "lings",
					BatchSize: 1,
				},
				Work: []RitualStep{
					{Name: "forge-phase", Minister: "forge", Act: "Implement: {{ .item.description }}"},
				},
			},
		},
	}

	registry := NewRitualRegistry()
	registry.Register(ritual)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	forgeM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "forge",
		tasksCh:      make(chan *Task, 10),
		result:       "done",
	}
	go forgeM.Run(ctx)

	court := &Court{
		ministers: map[string]Minister{"forge": forgeM},
		logger:    slog.Default(),
	}

	runner := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, nil, nil, repo.RepoInfo{})

	exec, err := runner.Start(ctx, "fork-lings-test", ek(edict.ID), nil, nil)
	require.NoError(t, err)

	err = runner.Run(ctx, exec)
	require.NoError(t, err)

	// Verify fork results contain both lings
	forkData, ok := exec.Data["fork"].(map[string]interface{})
	require.True(t, ok, "expected fork data in exec.Data")

	out, ok := forkData["out"].([]ForkResult)
	require.True(t, ok, "expected fork out results")
	assert.Len(t, out, 2, "both lings should be processed")
}

// closeTrackingRunner wraps a mockCmdRunner and records whether Close was called.
type closeTrackingRunner struct {
	mockCmdRunner
	closeCalled bool
	closeErr    error
}

func (r *closeTrackingRunner) Close(ctx context.Context) error {
	r.closeCalled = true
	return r.closeErr
}

func TestBuildSandbox_ClosesOldRunner(t *testing.T) {
	projectRoot := t.TempDir()

	// Create a Justfile with a no-op build-sandbox so `just build-sandbox` succeeds.
	justfile := `build-sandbox:
	@echo "ok"`
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "Justfile"), []byte(justfile), 0o644))

	registry := NewRitualRegistry()
	mockRunner := &closeTrackingRunner{}
	runner := NewRitualRunner(registry, nil, nil, nil, mockRunner, slog.Default(), repo.RepoInfo{
		ProjectRoot: projectRoot,
	})

	result, err := runner.buildSandbox(context.Background(), nil)
	require.NoError(t, err)

	resultMap := result.(map[string]string)
	assert.Equal(t, "built", resultMap["status"])

	// The old runner must be closed after a successful build so that
	// verifySandboxReady creates a fresh container from the new image.
	assert.True(t, mockRunner.closeCalled, "buildSandbox should call Close on the old runner after successful build")
}

func TestBuildSandbox_ClosesOldRunnerEvenOnCloseError(t *testing.T) {
	projectRoot := t.TempDir()

	justfile := `build-sandbox:
	@echo "ok"`
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "Justfile"), []byte(justfile), 0o644))

	registry := NewRitualRegistry()
	mockRunner := &closeTrackingRunner{
		closeErr: fmt.Errorf("container stop failed"),
	}
	runner := NewRitualRunner(registry, nil, nil, nil, mockRunner, slog.Default(), repo.RepoInfo{
		ProjectRoot: projectRoot,
	})

	result, err := runner.buildSandbox(context.Background(), nil)
	require.NoError(t, err, "buildSandbox should not fail when Close returns an error")

	resultMap := result.(map[string]string)
	assert.Equal(t, "built", resultMap["status"])
	assert.True(t, mockRunner.closeCalled, "Close should still be called even if it errors")
}

func TestBuildSandbox_NilRunner(t *testing.T) {
	projectRoot := t.TempDir()

	justfile := `build-sandbox:
	@echo "ok"`
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "Justfile"), []byte(justfile), 0o644))

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, nil, nil, slog.Default(), repo.RepoInfo{
		ProjectRoot: projectRoot,
	})

	// Should not panic when r.runner is nil
	result, err := runner.buildSandbox(context.Background(), nil)
	require.NoError(t, err)

	resultMap := result.(map[string]string)
	assert.Equal(t, "built", resultMap["status"])
}

// TestBuildSandbox_IsolatedHost verifies that buildSandbox is a no-op
// when isolatedHost is set.
func TestBuildSandbox_IsolatedHost(t *testing.T) {
	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, nil, nil, slog.Default(), repo.RepoInfo{})
	runner.isolatedHost = true

	result, err := runner.buildSandbox(context.Background(), nil)
	require.NoError(t, err)

	resultMap := result.(map[string]string)
	assert.Equal(t, "skipped", resultMap["status"])
}

// TestBuildSandbox_SkipsInsideWorktree verifies that inside an edict worktree the
// Court-wide sandbox rebuild is skipped: the image is shared, and closing the
// Court runner would clobber the per-edict runner and race concurrent edicts.
func TestBuildSandbox_SkipsInsideWorktree(t *testing.T) {
	registry := NewRitualRegistry()
	mockRunner := &closeTrackingRunner{}
	runner := NewRitualRunner(registry, nil, nil, nil, mockRunner, slog.Default(), repo.RepoInfo{ProjectRoot: t.TempDir()})

	exec := &RitualExecution{
		EdictID:  42,
		repoInfo: repo.RepoInfo{ProjectRoot: runner.repoInfo.ProjectRoot, WorktreePath: ".agents/worktrees/e42", IsWorktree: true},
	}

	result, err := runner.buildSandbox(context.Background(), exec)
	require.NoError(t, err)

	resultMap := result.(map[string]string)
	assert.Equal(t, "skipped", resultMap["status"])
	assert.False(t, mockRunner.closeCalled, "the Court runner must not be closed inside a worktree")
}

// TestVerifySandboxReady_UsesEdictRunnerInWorktree verifies that inside a worktree
// verifySandboxReady uses the execution's own runner and does NOT rebuild or
// clobber the Court runner (which would race concurrent edicts).
func TestVerifySandboxReady_UsesEdictRunnerInWorktree(t *testing.T) {
	registry := NewRitualRegistry()
	courtRunner := &worktreeTestRunner{}
	edictRunner := &worktreeTestRunner{outputs: map[string]runners.Output{
		"uname": {Output: "Linux\n", ExitCode: "0"},
	}}
	runner := NewRitualRunner(registry, nil, nil, nil, courtRunner, slog.Default(), repo.RepoInfo{ProjectRoot: t.TempDir()})
	runner.sandboxConfig = &config.SandboxConfig{}

	exec := &RitualExecution{
		EdictID:  42,
		runner:   edictRunner,
		repoInfo: repo.RepoInfo{ProjectRoot: runner.repoInfo.ProjectRoot, WorktreePath: ".agents/worktrees/e42", IsWorktree: true},
	}

	result, err := runner.verifySandboxReady(context.Background(), exec)
	require.NoError(t, err)

	resultMap := result.(map[string]string)
	assert.Equal(t, "ready", resultMap["status"])
	assert.NotEmpty(t, edictRunner.commands, "the edict's own runner must run the smoke tests")
	assert.Empty(t, courtRunner.commands, "the Court runner must not be rebuilt/clobbered inside a worktree")
}

// TestVerifySandboxUp_IsolatedHost verifies that verifySandboxUp
// succeeds immediately in isolated-host mode.
func TestVerifySandboxUp_IsolatedHost(t *testing.T) {
	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, nil, nil, slog.Default(), repo.RepoInfo{})
	runner.isolatedHost = true

	result, err := runner.verifySandboxUp(context.Background(), nil)
	require.NoError(t, err)

	resultMap := result.(map[string]string)
	assert.Equal(t, "ready", resultMap["status"])
}

// TestVerifySandboxReady_IsolatedHost verifies that verifySandboxReady
// succeeds immediately in isolated-host mode.
func TestVerifySandboxReady_IsolatedHost(t *testing.T) {
	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, nil, nil, slog.Default(), repo.RepoInfo{})
	runner.isolatedHost = true

	result, err := runner.verifySandboxReady(context.Background(), nil)
	require.NoError(t, err)

	resultMap := result.(map[string]string)
	assert.Equal(t, "ready", resultMap["status"])
}

// TestCheckVerdictsPassed_PassedThenFailed verifies latest-wins: a failed
// verdict after a passed one should fail.
func TestCheckVerdictsPassed_EdictLevelFailed(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	// Create a failed edict-level verdict (manifest_id = '') owned by edict 1.
	// Under the scoped gate, only a verdict with edict_id matching the current
	// edict may block it; edict_id = 0 is legacy and gate-irrelevant (see
	// TestCheckVerdictsPassed_LegacyVerdictDoesNotBlock).
	verdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "1", "edict", "fail"),
		ManifestID: "",
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		TestSuite:  "edict",
		Outcome:    storage.VerdictFailed,
	}
	if err := db.Create(&verdict).Error; err != nil {
		t.Fatalf("Failed to create edict-level verdict: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_verdicts_passed")
	if err == nil {
		t.Error("Expected error when edict-level verdict is failed, got nil")
	}
	if !strings.Contains(err.Error(), "edict-level verdict") {
		t.Errorf("Expected error to mention 'edict-level verdict', got: %v", err)
	}
}

// TestCheckVerdictsPassed_EdictLevelPassed verifies that a passed edict-level
// verdict does not trigger a failure.
func TestCheckVerdictsPassed_EdictLevelPassed(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	verdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "1", "edict", "pass"),
		ManifestID: "",
		Username:   "testuser",
		Project:    "testproject",
		TestSuite:  "edict",
		Outcome:    storage.VerdictPassed,
	}
	if err := db.Create(&verdict).Error; err != nil {
		t.Fatalf("Failed to create edict-level verdict: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_verdicts_passed")
	if err != nil {
		t.Errorf("Expected no error when edict-level verdict is passed, got: %v", err)
	}
}

// TestCheckVerdictsPassed_CrossEdictFailureDoesNotBlock is the regression
// test for cross-edict poisoning: a failed edict-level verdict recorded by
// edict 1 must not block edict 2 for the same user/project.
func TestCheckVerdictsPassed_CrossEdictFailureDoesNotBlock(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	// Edict 1's failed edict-level verdict.
	verdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "1", "edict", "fail"),
		ManifestID: "",
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		TestSuite:  "edict",
		Outcome:    storage.VerdictFailed,
	}
	if err := db.Create(&verdict).Error; err != nil {
		t.Fatalf("Failed to create edict-level verdict: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	// The gate for edict 2 must not see edict 1's failure.
	exec := &RitualExecution{
		EdictID:  2,
		Username: "testuser",
		Project:  "testproject",
	}
	if err := runner.runThen(context.Background(), exec, "check_verdicts_passed"); err != nil {
		t.Errorf("Expected edict 2 unaffected by edict 1's failed verdict, got: %v", err)
	}

	// Sanity: the same gate still blocks edict 1.
	exec.EdictID = 1
	if err := runner.runThen(context.Background(), exec, "check_verdicts_passed"); err == nil {
		t.Error("Expected edict 1 to be blocked by its own failed edict-level verdict, got nil")
	}
}

// TestCheckVerdictsPassed_LegacyVerdictDoesNotBlock pins the Ruler-decided
// semantics: a failed edict-level verdict with edict_id = 0 (legacy rows,
// never backfilled) is account history and must not block any edict.
func TestCheckVerdictsPassed_LegacyVerdictDoesNotBlock(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	verdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "legacy", "edict", "fail"),
		ManifestID: "",
		// EdictID deliberately unset: zero value = legacy row.
		Username:  "testuser",
		Project:   "testproject",
		TestSuite: "edict",
		Outcome:   storage.VerdictFailed,
	}
	if err := db.Create(&verdict).Error; err != nil {
		t.Fatalf("Failed to create legacy edict-level verdict: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  7,
		Username: "testuser",
		Project:  "testproject",
	}
	if err := runner.runThen(context.Background(), exec, "check_verdicts_passed"); err != nil {
		t.Errorf("Expected legacy (edict_id=0) verdict not to block edict 7, got: %v", err)
	}
}

// TestCheckVerdictsPassed_EdictLevelLatestWins verifies that an edict whose
// latest edict-level verdict passes is unblocked, even though an older
// failed row exists. Recovery = record a passing verdict, never delete rows.
func TestCheckVerdictsPassed_EdictLevelLatestWins(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	failedVerdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "1", "edict", "fail"),
		ManifestID: "",
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		TestSuite:  "edict",
		Outcome:    storage.VerdictFailed,
	}
	if err := db.Create(&failedVerdict).Error; err != nil {
		t.Fatalf("Failed to create failed verdict: %v", err)
	}

	passedVerdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "1", "edict", "pass"),
		ManifestID: "",
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		TestSuite:  "edict",
		Outcome:    storage.VerdictPassed,
	}
	if err := db.Create(&passedVerdict).Error; err != nil {
		t.Fatalf("Failed to create passed verdict: %v", err)
	}
	passedVerdict.CreatedAt = failedVerdict.CreatedAt.Add(time.Minute)
	db.Model(&storage.JudgeVerdict{}).Where("verdict_id = ?", passedVerdict.VerdictID).Update("created_at", passedVerdict.CreatedAt)

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}
	if err := runner.runThen(context.Background(), exec, "check_verdicts_passed"); err != nil {
		t.Errorf("Expected latest passed edict-level verdict to unblock edict 1, got: %v", err)
	}
}

// TestCheckVerdictsPassed_SupersededFailedManifestDoesNotBlock is the e885
// regression test for the reforge gate bug: an OLDER manifest for the same
// file_path with a failed verdict must not block once a NEWER manifest for
// that file_path exists and passes. Latest-wins is keyed by manifest_id
// alone, so without the current-manifest scoping (the same latest-per-
// (edict, username, project, file_path) filter the manifest query uses),
// mf-old's failed verdict would remain "latest for its manifest" forever
// and the edict could never ascend (observed on e883).
func TestCheckVerdictsPassed_SupersededFailedManifestDoesNotBlock(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	oldManifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestRejected,
	}
	newManifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "2", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestQuenched,
	}
	for _, m := range []*storage.ForgeManifest{&oldManifest, &newManifest} {
		if err := db.Create(m).Error; err != nil {
			t.Fatalf("Failed to create manifest: %v", err)
		}
	}
	db.Model(&storage.ForgeManifest{}).Where("manifest_id = ?", newManifest.ManifestID).
		Update("created_at", oldManifest.CreatedAt.Add(time.Minute))

	failedVerdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "1", "test", "file.go"),
		ManifestID: oldManifest.ManifestID,
		TestSuite:  "unit",
		Outcome:    storage.VerdictFailed,
	}
	passedVerdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "2", "test", "file.go"),
		ManifestID: newManifest.ManifestID,
		TestSuite:  "unit",
		Outcome:    storage.VerdictPassed,
	}
	for _, v := range []*storage.JudgeVerdict{&failedVerdict, &passedVerdict} {
		if err := db.Create(v).Error; err != nil {
			t.Fatalf("Failed to create verdict: %v", err)
		}
	}
	db.Model(&storage.JudgeVerdict{}).Where("verdict_id = ?", passedVerdict.VerdictID).
		Update("created_at", failedVerdict.CreatedAt.Add(time.Minute))

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}
	if err := runner.runThen(context.Background(), exec, "check_verdicts_passed"); err != nil {
		t.Errorf("Expected superseded manifest's failed verdict not to block, got: %v", err)
	}
}

// TestCheckVerdictsPassed_CurrentManifestFailedVerdictBlocks pins the
// no-weakening half of e885: a failed verdict on the CURRENT (latest)
// manifest for a file_path must still fail the gate.
func TestCheckVerdictsPassed_CurrentManifestFailedVerdictBlocks(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	oldManifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestQuenched,
	}
	newManifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "2", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestQuenched,
	}
	for _, m := range []*storage.ForgeManifest{&oldManifest, &newManifest} {
		if err := db.Create(m).Error; err != nil {
			t.Fatalf("Failed to create manifest: %v", err)
		}
	}
	db.Model(&storage.ForgeManifest{}).Where("manifest_id = ?", newManifest.ManifestID).
		Update("created_at", oldManifest.CreatedAt.Add(time.Minute))

	passedVerdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "1", "test", "file.go"),
		ManifestID: oldManifest.ManifestID,
		TestSuite:  "unit",
		Outcome:    storage.VerdictPassed,
	}
	failedVerdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "2", "test", "file.go"),
		ManifestID: newManifest.ManifestID,
		TestSuite:  "unit",
		Outcome:    storage.VerdictFailed,
	}
	for _, v := range []*storage.JudgeVerdict{&passedVerdict, &failedVerdict} {
		if err := db.Create(v).Error; err != nil {
			t.Fatalf("Failed to create verdict: %v", err)
		}
	}
	db.Model(&storage.JudgeVerdict{}).Where("verdict_id = ?", failedVerdict.VerdictID).
		Update("created_at", passedVerdict.CreatedAt.Add(time.Minute))

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}
	err := runner.runThen(context.Background(), exec, "check_verdicts_passed")
	if err == nil {
		t.Error("Expected error when the CURRENT manifest's latest verdict is failed, got nil")
	} else if !strings.Contains(err.Error(), "failed outcome") {
		t.Errorf("Expected error to mention 'failed outcome', got: %v", err)
	}
}

// TestCheckVerdictsPassed_NullCreatedAtVerdictInvisible pins the e885
// contract for verdict rows with NULL created_at (e.g. hand-inserted ledger
// rows like the manual surgery on e883): SQL NULL never satisfies
// jv.created_at = MAX(...), so such a row is structurally invisible to the
// gate — it cannot block a passing edict and cannot rescue a failing one.
func TestCheckVerdictsPassed_NullCreatedAtVerdictInvisible(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	manifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestQuenched,
	}
	if err := db.Create(&manifest).Error; err != nil {
		t.Fatalf("Failed to create manifest: %v", err)
	}

	// A failed verdict that CANNOT be seen by the gate: NULL created_at.
	// This mirrors the hand-inserted row from e883's manual ledger surgery.
	surgical := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "surgery", "test", "file.go"),
		ManifestID: manifest.ManifestID,
		TestSuite:  "edict",
		Outcome:    storage.VerdictFailed,
	}
	if err := db.Create(&surgical).Error; err != nil {
		t.Fatalf("Failed to create surgical verdict: %v", err)
	}
	if err := db.Exec("UPDATE judge_verdicts SET created_at = NULL WHERE verdict_id = ?", surgical.VerdictID).Error; err != nil {
		t.Fatalf("Failed to null verdict created_at: %v", err)
	}

	// A properly recorded passing verdict, newer than everything.
	passedVerdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "1", "test", "file.go"),
		ManifestID: manifest.ManifestID,
		TestSuite:  "unit",
		Outcome:    storage.VerdictPassed,
	}
	if err := db.Create(&passedVerdict).Error; err != nil {
		t.Fatalf("Failed to create passed verdict: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}
	if err := runner.runThen(context.Background(), exec, "check_verdicts_passed"); err != nil {
		t.Errorf("Expected NULL-timestamped failed verdict to be invisible to the gate, got: %v", err)
	}
}

// TestCheckPrecedentApproved_EdictLevelRejected verifies that a rejected
// edict-level precedent triggers a failure.
func TestCheckPrecedentApproved_EdictLevelRejected(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.CensorPrecedent{}); err != nil {
		t.Fatalf("Failed to migrate CensorPrecedent: %v", err)
	}

	precedent := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "1", "edict", "reject"),
		ManifestID:  "",
		EdictID:     1,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "ethics_review",
		Ruling:      storage.PrecedentRejected,
	}
	if err := db.Create(&precedent).Error; err != nil {
		t.Fatalf("Failed to create edict-level precedent: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_precedent_approved")
	if err == nil {
		t.Error("Expected error when edict-level precedent is rejected, got nil")
	}
	if !strings.Contains(err.Error(), "edict-level precedent") {
		t.Errorf("Expected error to mention 'edict-level precedent', got: %v", err)
	}
}

// TestCheckPrecedentApproved_EdictLevelApproved verifies that an approved
// edict-level precedent does not trigger a failure.
func TestCheckPrecedentApproved_EdictLevelApproved(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.CensorPrecedent{}); err != nil {
		t.Fatalf("Failed to migrate CensorPrecedent: %v", err)
	}

	precedent := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "1", "edict", "approve"),
		ManifestID:  "",
		EdictID:     1,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "ethics_review",
		Ruling:      storage.PrecedentApproved,
	}
	if err := db.Create(&precedent).Error; err != nil {
		t.Fatalf("Failed to create edict-level precedent: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_precedent_approved")
	if err != nil {
		t.Errorf("Expected no error when edict-level precedent is approved, got: %v", err)
	}
}

// TestCheckPrecedentApproved_CrossEdictRejectionDoesNotBlock verifies the
// cross-edict scope fix: an edict-level REJECTED precedent belonging to
// edict A must NOT block edict B's ascension gate.
func TestCheckPrecedentApproved_CrossEdictRejectionDoesNotBlock(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.CensorPrecedent{}); err != nil {
		t.Fatalf("Failed to migrate CensorPrecedent: %v", err)
	}

	// Edict A owns a rejected edict-level precedent.
	precedentA := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "A", "edict", "reject"),
		ManifestID:  "",
		EdictID:     1,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "ethics_review",
		Ruling:      storage.PrecedentRejected,
	}
	if err := db.Create(&precedentA).Error; err != nil {
		t.Fatalf("Failed to create edict-level precedent for A: %v", err)
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	// Edict B (different edict) must NOT be blocked by A's rejection.
	execB := &RitualExecution{
		EdictID:  2,
		Username: "testuser",
		Project:  "testproject",
	}
	err := runner.runThen(context.Background(), execB, "check_precedent_approved")
	if err != nil {
		t.Errorf("Expected edict B to pass despite edict A's rejection, got: %v", err)
	}

	// Edict A itself IS blocked.
	execA := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}
	err = runner.runThen(context.Background(), execA, "check_precedent_approved")
	if err == nil {
		t.Error("Expected edict A to be blocked by its own rejection, got nil")
	}
}

// TestCheckPrecedentApproved_EdictLevelLatestWinsPerEdict verifies that the
// edict-level check uses latest-wins scoped to the CURRENT edict: an older
// rejection for this edict followed by a newer approval for this edict passes,
// but the same-shaped data scoped to another edict does not interfere.
func TestCheckPrecedentApproved_EdictLevelLatestWinsPerEdict(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.CensorPrecedent{}); err != nil {
		t.Fatalf("Failed to migrate CensorPrecedent: %v", err)
	}

	// Edict 1: old rejection then newer approval → check passes.
	rejected := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "1", "edict", "reject"),
		ManifestID:  "",
		EdictID:     1,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "ethics_review",
		Ruling:      storage.PrecedentRejected,
	}
	if err := db.Create(&rejected).Error; err != nil {
		t.Fatalf("Failed to create rejection: %v", err)
	}
	approved := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "1", "edict", "approve"),
		ManifestID:  "",
		EdictID:     1,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "ethics_review",
		Ruling:      storage.PrecedentApproved,
	}
	if err := db.Create(&approved).Error; err != nil {
		t.Fatalf("Failed to create approval: %v", err)
	}
	approved.CreatedAt = rejected.CreatedAt.Add(time.Minute)
	db.Model(&storage.CensorPrecedent{}).Where("precedent_id = ?", approved.PrecedentID).Update("created_at", approved.CreatedAt)

	// Edict 2: latest edict-level precedent is rejected (newer than edict 1's).
	rejected2 := storage.CensorPrecedent{
		PrecedentID: GenerateID("precedent", "2", "edict", "reject"),
		ManifestID:  "",
		EdictID:     2,
		Username:    "testuser",
		Project:     "testproject",
		Principle:   "ethics_review",
		Ruling:      storage.PrecedentRejected,
	}
	if err := db.Create(&rejected2).Error; err != nil {
		t.Fatalf("Failed to create edict 2 rejection: %v", err)
	}
	// Make edict 1's approval later than edict 2's rejection to prove scoping.
	approved.CreatedAt = rejected2.CreatedAt.Add(time.Minute)
	db.Model(&storage.CensorPrecedent{}).Where("precedent_id = ?", approved.PrecedentID).Update("created_at", approved.CreatedAt)

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	// Edict 1's latest edict-level record is its own approval → passes.
	exec1 := &RitualExecution{EdictID: 1, Username: "testuser", Project: "testproject"}
	if err := runner.runThen(context.Background(), exec1, "check_precedent_approved"); err != nil {
		t.Errorf("Expected edict 1 to pass with its own latest approval, got: %v", err)
	}

	// Edict 2's latest edict-level record is its own rejection → fails.
	exec2 := &RitualExecution{EdictID: 2, Username: "testuser", Project: "testproject"}
	if err := runner.runThen(context.Background(), exec2, "check_precedent_approved"); err == nil {
		t.Error("Expected edict 2 to fail due to its own latest rejection, got nil")
	}
}

// TestCheckVerdictsPassed_PassedThenFailed verifies latest-wins: a failed
// verdict after a passed one should fail.
func TestCheckVerdictsPassed_PassedThenFailed(t *testing.T) {
	db := setupRitualTestDB(t)

	if err := db.AutoMigrate(&storage.JudgeVerdict{}); err != nil {
		t.Fatalf("Failed to migrate JudgeVerdict: %v", err)
	}

	manifest := storage.ForgeManifest{
		ManifestID: GenerateID("manifest", "1", "test", "file.go"),
		EdictID:    1,
		Username:   "testuser",
		Project:    "testproject",
		FilePath:   "file.go",
		Status:     storage.ManifestQuenched,
	}
	if err := db.Create(&manifest).Error; err != nil {
		t.Fatalf("Failed to create manifest: %v", err)
	}

	// Old passed verdict
	passedVerdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "1", "test", "file.go"),
		ManifestID: manifest.ManifestID,
		TestSuite:  "unit",
		Outcome:    storage.VerdictPassed,
	}
	if err := db.Create(&passedVerdict).Error; err != nil {
		t.Fatalf("Failed to create passed verdict: %v", err)
	}

	// Newer failed verdict
	failedVerdict := storage.JudgeVerdict{
		VerdictID:  GenerateID("verdict", "2", "test", "file.go"),
		ManifestID: manifest.ManifestID,
		TestSuite:  "unit",
		Outcome:    storage.VerdictFailed,
	}
	if err := db.Create(&failedVerdict).Error; err != nil {
		t.Fatalf("Failed to create failed verdict: %v", err)
	}
	failedVerdict.CreatedAt = passedVerdict.CreatedAt.Add(time.Minute)
	db.Model(&storage.JudgeVerdict{}).Where("verdict_id = ?", failedVerdict.VerdictID).Update("created_at", failedVerdict.CreatedAt)

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_verdicts_passed")
	if err == nil {
		t.Error("Expected error when latest verdict is failed, got nil")
	}
	if !strings.Contains(err.Error(), "verdict check failed") {
		t.Errorf("Expected error to contain 'verdict check failed', got: %v", err)
	}
}

// TestCheckLingDAG_NoLings verifies that check_ling_dag passes when no lings exist.
func TestCheckLingDAG_NoLings(t *testing.T) {
	db := setupRitualTestDB(t)

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_ling_dag")
	assert.NoError(t, err, "Expected no error when no lings exist")
}

// TestCheckLingDAG_ValidDAG verifies that check_ling_dag passes for a valid DAG.
func TestCheckLingDAG_ValidDAG(t *testing.T) {
	db := setupRitualTestDB(t)

	lings := []storage.Ling{
		{LingID: "a", EdictID: 1, Username: "testuser", Project: "testproject", Dependencies: storage.StringArray{}},
		{LingID: "b", EdictID: 1, Username: "testuser", Project: "testproject", Dependencies: storage.StringArray{"a"}},
		{LingID: "c", EdictID: 1, Username: "testuser", Project: "testproject", Dependencies: storage.StringArray{"a", "b"}},
	}
	for _, l := range lings {
		if err := db.Create(&l).Error; err != nil {
			t.Fatalf("Failed to create ling: %v", err)
		}
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_ling_dag")
	assert.NoError(t, err, "Expected no error for valid DAG")
}

// TestCheckLingDAG_CircularDependency verifies that check_ling_dag fails when
// lings form a circular dependency.
func TestCheckLingDAG_CircularDependency(t *testing.T) {
	db := setupRitualTestDB(t)

	lings := []storage.Ling{
		{LingID: "a", EdictID: 1, Username: "testuser", Project: "testproject", Dependencies: storage.StringArray{"b"}},
		{LingID: "b", EdictID: 1, Username: "testuser", Project: "testproject", Dependencies: storage.StringArray{"a"}},
	}
	for _, l := range lings {
		if err := db.Create(&l).Error; err != nil {
			t.Fatalf("Failed to create ling: %v", err)
		}
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_ling_dag")
	assert.Error(t, err, "Expected error for circular dependency")
	assert.Contains(t, err.Error(), "circular dependency")
}

// TestCheckLingDAG_IsolatesByEdictKey verifies that check_ling_dag only considers
// lings for the specific edict (not other edicts' lings).
func TestCheckLingDAG_IsolatesByEdictKey(t *testing.T) {
	db := setupRitualTestDB(t)

	// Edict 1: valid DAG
	lings1 := []storage.Ling{
		{LingID: "x", EdictID: 1, Username: "testuser", Project: "testproject", Dependencies: storage.StringArray{}},
		{LingID: "y", EdictID: 1, Username: "testuser", Project: "testproject", Dependencies: storage.StringArray{"x"}},
	}
	// Edict 2: circular dependency (should not affect edict 1)
	lings2 := []storage.Ling{
		{LingID: "a", EdictID: 2, Username: "testuser", Project: "testproject", Dependencies: storage.StringArray{"b"}},
		{LingID: "b", EdictID: 2, Username: "testuser", Project: "testproject", Dependencies: storage.StringArray{"a"}},
	}
	for _, l := range append(lings1, lings2...) {
		if err := db.Create(&l).Error; err != nil {
			t.Fatalf("Failed to create ling: %v", err)
		}
	}

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	err := runner.runThen(context.Background(), exec, "check_ling_dag")
	assert.NoError(t, err, "Expected no error for edict 1 (valid DAG), despite edict 2 having a cycle")
}

// TestHasPendingLings verifies that has_pending_lings (matched by "there are pending lings")
// passes when at least one pending ling exists, fails when none exist or all are done/blocked,
// and isolates strictly by EdictKey (edict_id, username, project).
func TestHasPendingLings(t *testing.T) {
	// Verify cucumber expression registration.
	stepReg := NewStepDefRegistry()
	def, err := stepReg.Match("there are pending lings")
	require.NoError(t, err)
	require.NotNil(t, def)
	assert.Equal(t, "has_pending_lings", def.HandlerKey)

	db := setupRitualTestDB(t)
	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		EdictID:  1,
		Username: "testuser",
		Project:  "testproject",
	}

	// 0 lings -> fails.
	err = runner.runThen(context.Background(), exec, "has_pending_lings")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no pending lings for edict 1")

	// Only done and blocked lings -> fails.
	require.NoError(t, db.Create(&storage.Ling{
		LingID: "done-1", EdictID: 1, Username: "testuser", Project: "testproject", Status: storage.LingDone,
	}).Error)
	require.NoError(t, db.Create(&storage.Ling{
		LingID: "blocked-1", EdictID: 1, Username: "testuser", Project: "testproject", Status: storage.LingBlocked,
	}).Error)
	err = runner.runThen(context.Background(), exec, "has_pending_lings")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no pending lings for edict 1")

	// Pending lings in other edict/user/project -> still fails for (1, testuser, testproject).
	require.NoError(t, db.Create(&storage.Ling{
		LingID: "other-edict", EdictID: 2, Username: "testuser", Project: "testproject", Status: storage.LingPending,
	}).Error)
	require.NoError(t, db.Create(&storage.Ling{
		LingID: "other-user", EdictID: 1, Username: "otheruser", Project: "testproject", Status: storage.LingPending,
	}).Error)
	require.NoError(t, db.Create(&storage.Ling{
		LingID: "other-project", EdictID: 1, Username: "testuser", Project: "otherproject", Status: storage.LingPending,
	}).Error)
	err = runner.runThen(context.Background(), exec, "has_pending_lings")
	require.Error(t, err, "pending lings from other EdictKeys must not satisfy edict 1")

	// Add a pending ling for (1, testuser, testproject) alongside done/blocked -> passes.
	require.NoError(t, db.Create(&storage.Ling{
		LingID: "pending-1", EdictID: 1, Username: "testuser", Project: "testproject", Status: storage.LingPending,
	}).Error)
	err = runner.runThen(context.Background(), exec, "has_pending_lings")
	assert.NoError(t, err)
}

// TestGetCourtStatus_ChancellorSealChecksChancellorMinisterID verifies that getCourtStatus
// checks for minister_id = 'chancellor' (not the old 'sage'). An edict with a
// chancellor seal should show status 'active' via the SQL CASE expression.
func TestGetCourtStatus_ChancellorSealChecksChancellorMinisterID(t *testing.T) {
	db := setupRitualTestDB(t)

	// setupRitualTestDB doesn't migrate Edict/Seal tables — create them here.
	require.NoError(t, db.AutoMigrate(&storage.Edict{}, &storage.Seal{}, &storage.Zhengming{}))

	// Create an edict.
	edict := storage.Edict{
		ID: 1, Username: "testuser", Project: "testproject", Intent: "test",
	}
	require.NoError(t, db.Create(&edict).Error)

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	key := storage.EdictKey{ID: 1, Username: "testuser", Project: "testproject"}
	sealSvc := storage.NewSealService(db)
	require.NoError(t, sealSvc.GrantSeal(key, "ruler", "intent", storage.JSON{}))

	// Before any earth seal: status should be 'intent-approved'.
	result, err := runner.getCourtStatus(key)
	require.NoError(t, err)
	rows, ok := result.([]map[string]interface{})
	require.True(t, ok)
	require.Len(t, rows, 1)
	assert.Equal(t, "intent-approved", rows[0]["status"])

	// Grant a chancellor earth seal — the SQL must match minister_id = 'chancellor'.
	require.NoError(t, sealSvc.GrantSeal(key, "chancellor", "earth", storage.JSON{}))

	result, err = runner.getCourtStatus(key)
	require.NoError(t, err)
	rows, ok = result.([]map[string]interface{})
	require.True(t, ok)
	require.Len(t, rows, 1)
	// With a chancellor seal (but no ruler earth seal), the edict is still 'intent-approved'.
	assert.Equal(t, "intent-approved", rows[0]["status"])

	// Grant a ruler seal — the edict should disappear from the active list.
	require.NoError(t, sealSvc.GrantSeal(key, "ruler", "earth", storage.JSON{}))
	result, err = runner.getCourtStatus(key)
	require.NoError(t, err)
	rows, ok = result.([]map[string]interface{})
	require.True(t, ok)
	assert.Empty(t, rows, "edict with ruler seal should not appear in court status")
}

func TestRunGivenStep_BashFailure_TruncatesOutput(t *testing.T) {
	db := setupRitualTestDB(t)
	registry := NewRitualRegistry()
	longOutput := strings.Repeat("x", 2000)
	failRunner := &mockCmdRunner{output: longOutput, exitCode: "1"}
	runner := NewRitualRunner(registry, nil, nil, db, failRunner, nil, repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		ID:         "test-exec",
		RitualName: "test",
		EdictID:    100,
	}

	entry := StepDefEntry{
		Kind:    StepDefBash,
		Key:     "test",
		Command: "exit 1",
	}

	_, err := runner.runGivenStep(context.Background(), exec, entry)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit 1")
	assert.Contains(t, err.Error(), "…")
	assert.Less(t, len(err.Error()), 600,
		"error message should be truncated, not contain the full 2000-char output")
	// Verify exec.Data["error"] contains the FULL untruncated output
	require.NotNil(t, exec.Data, "exec.Data should be set on failure")
	assert.Equal(t, longOutput, exec.Data["error"],
		"exec.Data[\"error\"] should contain the full output, not truncated")
	assert.Equal(t, longOutput, exec.Data["test"],
		"exec.Data[\"test\"] (via storeGivenResult) should contain the full output, not truncated")
}

// TestRunThenStepFailurePopulatesAndClearsError verifies Change 3b: a failing
// then-step populates exec.Data["error"] so a later conditional act can render
// {{ .error }}, and a subsequent successful attempt clears it so a stale error
// can never leak.
func TestRunThenStepFailurePopulatesAndClearsError(t *testing.T) {
	db := setupRitualTestDB(t)

	ritual := &RitualDef{
		Name: "then-error-test",
		Steps: []RitualStep{
			{Name: "landing", Then: []string{"!exit 1"}, OnFailure: "retry", MaxRetries: 1},
		},
	}
	registry := NewRitualRegistry()
	require.NoError(t, registry.Register(ritual))

	// First command fails, second succeeds: the retry lands, and .error must be
	// cleared once the step completes.
	runner := NewRitualRunner(registry, nil, nil, db, &mockCallCountRunner{results: []runners.Output{
		{Output: "CONFLICT\n", ExitCode: "1"},
		{Output: "ok\n", ExitCode: "0"},
	}}, nil, repo.RepoInfo{})

	exec, err := runner.Start(context.Background(), "then-error-test", testEK(9), nil, nil)
	require.NoError(t, err)
	require.NoError(t, runner.Run(context.Background(), exec))

	_, stale := exec.Data["error"]
	assert.False(t, stale, "a successful attempt must clear a stale .error")
	assert.Equal(t, "completed", exec.stepStates[0].Status)
}

// TestRunThenStepTerminalFailureKeepsError verifies .error is present at the
// point the ritual fails terminally, so the failure message carries the cause.
func TestRunThenStepTerminalFailureKeepsError(t *testing.T) {
	db := setupRitualTestDB(t)

	ritual := &RitualDef{
		Name: "then-error-terminal",
		Steps: []RitualStep{
			{Name: "landing", Then: []string{"!exit 1"}, OnFailure: "abort"},
		},
	}
	registry := NewRitualRegistry()
	require.NoError(t, registry.Register(ritual))

	runner := NewRitualRunner(registry, nil, nil, db, &mockCmdRunner{output: "CONFLICT\n", exitCode: "1"}, nil, repo.RepoInfo{})

	exec, err := runner.Start(context.Background(), "then-error-terminal", testEK(9), nil, nil)
	require.NoError(t, err)
	require.Error(t, runner.Run(context.Background(), exec))

	got, ok := exec.Data["error"].(string)
	require.True(t, ok, "a failing then-step must populate .error")
	assert.Contains(t, got, "CONFLICT", ".error carries the step's captured output")
}

func TestRunThenStep_BashFailure_TruncatesOutput(t *testing.T) {
	db := setupRitualTestDB(t)
	registry := NewRitualRegistry()
	longOutput := strings.Repeat("y", 2000)
	failRunner := &mockCmdRunner{output: longOutput, exitCode: "1"}
	runner := NewRitualRunner(registry, nil, nil, db, failRunner, nil, repo.RepoInfo{HasVCS: true})

	exec := &RitualExecution{
		ID:         "test-exec",
		RitualName: "test",
		EdictID:    100,
	}

	entry := StepDefEntry{
		Kind:    StepDefBash,
		Key:     "just",
		Command: "just test",
	}

	err := runner.runThenStep(context.Background(), exec, entry)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit 1")
	assert.Contains(t, err.Error(), "…")
	assert.Less(t, len(err.Error()), 600,
		"error message should be truncated, not contain the full 2000-char output")
}

// TestGetCourtStatus_StaleRulerSealShowsActive verifies that getCourtStatus
// filters stale seals — an edict whose ruler seal was invalidated by
// appendToIntent must reappear as 'active' (edict 714).
func TestGetCourtStatus_StaleRulerSealShowsActive(t *testing.T) {
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Edict{}, &storage.Seal{}, &storage.Zhengming{}))

	edict := storage.Edict{
		ID: 1, Username: "testuser", Project: "testproject", Intent: "test",
	}
	require.NoError(t, db.Create(&edict).Error)

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})

	key := storage.EdictKey{ID: 1, Username: "testuser", Project: "testproject"}
	sealSvc := storage.NewSealService(db)

	// Seal with all three — edict is sealed
	for _, m := range []string{"judge", "chancellor", "ruler"} {
		require.NoError(t, sealSvc.GrantSeal(key, m, "earth", storage.JSON{}))
	}
	result, err := runner.getCourtStatus(key)
	require.NoError(t, err)
	rows, _ := result.([]map[string]interface{})
	assert.Empty(t, rows, "sealed edict should not appear in court status")

	// Invalidate seals (intent changed) — edict should reappear as 'draft'
	require.NoError(t, sealSvc.InvalidateSeals(key))
	result, err = runner.getCourtStatus(key)
	require.NoError(t, err)
	rows, ok := result.([]map[string]interface{})
	require.True(t, ok)
	require.Len(t, rows, 1, "edict with stale ruler seal should reappear")
	assert.Equal(t, "draft", rows[0]["status"])
}

// ---------------------------------------------------------------------------
// "an edict's worktree" — prepareWorktree + seal-time merge/remove (e531)
// ---------------------------------------------------------------------------

// worktreeTestRunner records every command and returns canned output, so the
// worktree shell-outs can be asserted without touching a real repository.
// inputs keeps the whole runners.Input issued, so the channel the ritual tagged
// on a worktree command is assertable (e1175).
type worktreeTestRunner struct {
	commands []string
	inputs   []runners.Input
	outputs  map[string]runners.Output
}

func (m *worktreeTestRunner) Run(_ context.Context, input runners.Input) (runners.Output, error) {
	m.commands = append(m.commands, input.Command)
	m.inputs = append(m.inputs, input)
	for sub, out := range m.outputs {
		if strings.Contains(input.Command, sub) {
			return out, nil
		}
	}
	return runners.Output{ExitCode: "0"}, nil
}

// channels returns the ChannelID of every input issued, in order.
func (m *worktreeTestRunner) channels() []string {
	out := make([]string, 0, len(m.inputs))
	for _, in := range m.inputs {
		out = append(out, in.ChannelID)
	}
	return out
}

// assertAllChannel fails the test if any issued input lacks want as its
// ChannelID. A worktree command issued with "" is the active-tab leak e1175
// closes.
func (m *worktreeTestRunner) assertAllChannel(t *testing.T, want string) {
	t.Helper()
	if len(m.inputs) == 0 {
		t.Fatal("no command was issued; the assertion would be vacuous")
	}
	for i, got := range m.channels() {
		assert.Equal(t, want, got,
			"input %d (%q) must be tagged with the edict channel", i, m.commands[i])
	}
}

func (m *worktreeTestRunner) Restart(context.Context) error        { return nil }
func (m *worktreeTestRunner) Close(context.Context) error          { return nil }
func (m *worktreeTestRunner) AllowFallback(bool)                   {}
func (m *worktreeTestRunner) RunnerType() string                   { return "worktree-test" }
func (m *worktreeTestRunner) GetOS() string                        { return runtime.GOOS }
func (m *worktreeTestRunner) SetMessageChannel(chan<- runners.Msg) {}
func (m *worktreeTestRunner) HealthCheck(context.Context) error    { return nil }

func (m *worktreeTestRunner) joined() string { return strings.Join(m.commands, "\n") }

// TestPrepareWorktree_SetsWorktreePathRelative is the regression guard: the
// worktree is expressed via WorktreePath on the execution's own repoInfo and
// ProjectRoot is left untouched, because the sandbox bind-mounts only
// ProjectRoot.
func TestPrepareWorktree_SetsWorktreePathRelative(t *testing.T) {
	root := t.TempDir()
	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, nil, &worktreeTestRunner{}, slog.Default(), repo.RepoInfo{ProjectRoot: root})

	exec := &RitualExecution{EdictID: 42, Username: "u", Project: "p", runner: runner.runner, repoInfo: repo.RepoInfo{ProjectRoot: root}}
	result, err := runner.runGiven(context.Background(), exec, "prepare_worktree")
	require.NoError(t, err)

	m, ok := result.(map[string]string)
	require.True(t, ok)
	wantRel := filepath.Join(".agents", "worktrees", "e42")
	assert.Equal(t, wantRel, exec.repoInfo.WorktreePath, "worktree is routed via WorktreePath on the execution")
	assert.True(t, exec.repoInfo.IsWorktree)
	assert.Equal(t, root, exec.repoInfo.ProjectRoot, "ProjectRoot must NOT be mutated")
	assert.Equal(t, filepath.Join(root, wantRel), m["path"])
	assert.Equal(t, "asimi/e42", m["branch"])
}

// TestPrepareWorktree_UsesEdictRunnerAndRepoInfo is the regression guard against
// e531's global mutation: after a worktree run, the runner's shared repoInfo
// (and toolCtxRepoInfo) are UNCHANGED, while the execution's runner is
// re-targeted with the worktree.
func TestPrepareWorktree_UsesEdictRunnerAndRepoInfo(t *testing.T) {
	root := t.TempDir()
	registry := NewRitualRegistry()
	mock := &recordingRepoInfoRunner{}
	runner := NewRitualRunner(registry, nil, nil, nil, mock, slog.Default(), repo.RepoInfo{ProjectRoot: root})

	shared := repo.RepoInfo{ProjectRoot: root}
	exec := &RitualExecution{EdictID: 42, Username: "u", Project: "p", runner: mock, repoInfo: shared}
	_, err := runner.runGiven(context.Background(), exec, "prepare_worktree")
	require.NoError(t, err)

	wantRel := filepath.Join(".agents", "worktrees", "e42")
	assert.Equal(t, wantRel, exec.repoInfo.WorktreePath, "execution repoInfo carries the worktree")
	assert.True(t, exec.repoInfo.IsWorktree)
	assert.Equal(t, root, exec.repoInfo.ProjectRoot, "ProjectRoot must NOT be mutated")

	// The shared repoInfo passed in must be untouched (it is a value copy).
	assert.Equal(t, "", shared.WorktreePath, "shared repoInfo must be UNCHANGED after a worktree run")
	assert.False(t, shared.IsWorktree, "shared repoInfo must not be marked as a worktree")

	// The runner's own Court-wide repoInfo must also be UNCHANGED — this is the
	// regression guard against e531's global mutation.
	assert.Equal(t, "", runner.repoInfo.WorktreePath, "runner repoInfo must be UNCHANGED after a worktree run")
	assert.False(t, runner.repoInfo.IsWorktree, "runner repoInfo must not be marked as a worktree")

	// The execution's runner was re-targeted with the worktree.
	require.True(t, mock.set, "execution runner must be re-targeted on worktree entry")
	assert.Equal(t, filepath.Join(root, wantRel), mock.last.EffectiveRoot())
	assert.Equal(t, root, mock.last.ProjectRoot, "runner ProjectRoot must stay the main tree")
}

// recordingRepoInfoRunner records SetRepoInfo calls and accepts commands.
type recordingRepoInfoRunner struct {
	worktreeTestRunner
	last repo.RepoInfo
	set  bool
}

func (r *recordingRepoInfoRunner) SetRepoInfo(ri repo.RepoInfo) { r.last = ri; r.set = true }

// TestPrepareWorktree_EmptyProjectRoot fails loudly rather than creating a
// worktree at a relative path.
func TestPrepareWorktree_EmptyProjectRoot(t *testing.T) {
	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, nil, &worktreeTestRunner{}, slog.Default(), repo.RepoInfo{})
	exec := &RitualExecution{EdictID: 1, Username: "u", Project: "p"}
	_, err := runner.runGiven(context.Background(), exec, "prepare_worktree")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty project root")
}

// TestPrepareWorktree_IdempotentReuse verifies a second call reuses the existing
// worktree without issuing create commands.
func TestPrepareWorktree_IdempotentReuse(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e9")
	require.NoError(t, os.MkdirAll(abs, 0o755))

	mock := &worktreeTestRunner{}
	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, nil, mock, slog.Default(), repo.RepoInfo{ProjectRoot: root})

	exec := &RitualExecution{EdictID: 9, Username: "u", Project: "p", runner: mock, repoInfo: repo.RepoInfo{ProjectRoot: root}}
	_, err := runner.runGiven(context.Background(), exec, "prepare_worktree")
	require.NoError(t, err)
	assert.Empty(t, mock.commands, "existing worktree is reused without commands")
}

// TestPrepareWorktree_TagsEdictChannel pins e1175: the worktree prepare commands
// are a ritual's own shell commands, so every input they issue must carry
// exec.ChannelID() ("e<ID>") and never "". An empty channel reaches
// addressedChat's active-tab fallback and paints the output onto whatever tab
// the Ruler is looking at (observed live on edict 1174).
func TestPrepareWorktree_TagsEdictChannel(t *testing.T) {
	root := t.TempDir()
	mock := &worktreeTestRunner{}
	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, mock, slog.Default(), repo.RepoInfo{ProjectRoot: root})

	exec := &RitualExecution{EdictID: 42, Username: "u", Project: "p", runner: mock, repoInfo: repo.RepoInfo{ProjectRoot: root}}
	_, err := runner.runGiven(context.Background(), exec, "prepare_worktree")
	require.NoError(t, err)

	require.NotEmpty(t, mock.inputs, "prepare_worktree must have issued commands")
	mock.assertAllChannel(t, exec.ChannelID())
	assert.Equal(t, "e42", exec.ChannelID())
}

// TestCheckEdictBranch_TagsEdictChannel pins e1175 on the merge guard: the
// RefExists probe runs on the mutation runner, where output stays silent, but
// its input must still be tagged with the edict's channel so no path can leak
// onto another tab.
func TestCheckEdictBranch_TagsEdictChannel(t *testing.T) {
	root := t.TempDir()
	mock := &worktreeTestRunner{outputs: map[string]runners.Output{
		"rev-parse --verify --quiet refs/heads/asimi/e42": {Output: "abc123\n", ExitCode: "0"},
	}}
	r := mergeStepTestRunner(mock)
	exec := mergeExec(root, 42)

	_, err := r.checkEdictBranch(context.Background(), exec)
	require.NoError(t, err)
	mock.assertAllChannel(t, "e42")
}

// TestMergeEdictWorktree_TagsEdictChannel pins e1175 on the whole land
// sequence: the rebase, the squash-merge, the staged-changes probe, the commit
// and the worktree removal all issue input tagged with the edict's channel.
func TestMergeEdictWorktree_TagsEdictChannel(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e531"), 0o755))

	mock := &worktreeTestRunner{outputs: mergeTestRunnerOutputs()}
	r := mergeStepTestRunner(mock)

	require.NoError(t, r.mergeEdictWorktree(context.Background(), mergeExec(root, 531),
		storage.EdictKey{ID: 531, Username: "u", Project: "p"}))

	mock.assertAllChannel(t, "e531")
}

// TestMergeEdictWorktree_RetryTagsEdictChannel pins e1175 on the torn-loose-object
// retry path: the abort that clears rebase state and the second rebase are the
// same ritual's commands and must stay tagged, or the retry alone would leak
// onto the active tab.
func TestMergeEdictWorktree_RetryTagsEdictChannel(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e531"), 0o755))

	flaky := &flakyMergeRunner{
		worktreeTestRunner: worktreeTestRunner{outputs: mergeTestRunnerOutputs()},
		failOn:             "rebase",
		fails:              1,
		output:             "fatal: loose object 585ccf60 is corrupt",
	}
	r := mergeStepTestRunner(flaky)

	require.NoError(t, r.mergeEdictWorktree(context.Background(), mergeExec(root, 531),
		storage.EdictKey{ID: 531, Username: "u", Project: "p"}))

	require.GreaterOrEqual(t, len(flaky.inputs), 2, "the retry must have issued abort + rebase")
	flaky.assertAllChannel(t, "e531")
}

// mergeStepTestRunner wires a RitualRunner the way the Court does for the
// merge-worktree ritual: mutations run through the injected host mutation
// runner (never the Court-wide/podman runner), and no worktree routing is
// declared, so the merge runs on root by construction.
func mergeStepTestRunner(mutation runners.Runner) *RitualRunner {
	r := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, &worktreeTestRunner{}, slog.Default(), repo.RepoInfo{})
	r.mutationRunner = func(string) runners.Runner { return mutation }
	return r
}

// TestMergeEdictWorktree_StepDefLandsAndRemoves asserts the step-def performs
// the rebase → squash-commit → remove sequence for the edict's worktree.
func TestMergeEdictWorktree_StepDefLandsAndRemoves(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e531"), 0o755))

	mock := &worktreeTestRunner{outputs: map[string]runners.Output{
		"symbolic-ref": {Output: "origin/main\n", ExitCode: "0"},
	}}
	r := mergeStepTestRunner(mock)

	err := r.mergeEdictWorktree(context.Background(), mergeExec(root, 531),
		storage.EdictKey{ID: 531, Username: "u", Project: "p"})
	require.NoError(t, err)

	joined := mock.joined()
	assert.Contains(t, joined, "rebase main", "worktree branch is rebased onto default")
	assert.Contains(t, joined, "merge --squash asimi/e531", "edict is squash-merged as one commit")
	assert.Contains(t, joined, "e531", "commit message carries the edict suffix")
	assert.Contains(t, joined, "worktree remove", "worktree is removed after a clean merge")
	assert.NotContains(t, joined, "--force", "removal must not use the forbidden flag")
}

// TestMergeEdictWorktree_NoWorktreeNoOp verifies an edict that never opted in
// is a no-op (and does not, e.g., remove an unrelated directory) so the ritual
// still ascends.
func TestMergeEdictWorktree_NoWorktreeNoOp(t *testing.T) {
	root := t.TempDir()
	mock := &worktreeTestRunner{}
	r := mergeStepTestRunner(mock)

	require.NoError(t, r.mergeEdictWorktree(context.Background(), mergeExec(root, 999),
		storage.EdictKey{ID: 999, Username: "u", Project: "p"}))

	assert.Empty(t, mock.commands, "no worktree means nothing to merge")
}

// TestMergeEdictWorktree_GitlessNoOp: on gitless ground there is nothing to
// land, so the step must be a no-op rather than shelling out to git.
func TestMergeEdictWorktree_GitlessNoOp(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e531"), 0o755))

	mock := &worktreeTestRunner{}
	r := mergeStepTestRunner(mock)

	exec := mergeExec(root, 531)
	exec.repoInfo.HasVCS = false // Gitless()

	require.NoError(t, r.mergeEdictWorktree(context.Background(), exec,
		storage.EdictKey{ID: 531, Username: "u", Project: "p"}))
	assert.Empty(t, mock.commands, "gitless ground has no worktree to land")
}

// TestMergeEdictWorktree_ConflictReturnsError verifies that a rebase conflict
// fails the step — so on_failure: retry re-invokes it (routing the forge in) —
// and leaves the worktree intact for resolution.
func TestMergeEdictWorktree_ConflictReturnsError(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e531"), 0o755))

	mock := &worktreeTestRunner{outputs: map[string]runners.Output{
		"symbolic-ref": {Output: "origin/main\n", ExitCode: "0"},
		"rebase":       {Output: "CONFLICT", ExitCode: "1"},
	}}
	r := mergeStepTestRunner(mock)

	err := r.mergeEdictWorktree(context.Background(), mergeExec(root, 531),
		storage.EdictKey{ID: 531, Username: "u", Project: "p"})
	require.Error(t, err, "a conflict must fail the step so the ritual retries")

	joined := mock.joined()
	assert.NotContains(t, joined, "merge --squash", "no squash-merge after a failed rebase")
	assert.NotContains(t, joined, "worktree remove", "worktree must survive a conflict")
	_, statErr := os.Stat(filepath.Join(root, ".agents", "worktrees", "e531"))
	assert.NoError(t, statErr, "worktree is left intact for the forge")
}

// TestMergeEdictWorktree_SubsumedSquashIsSuccess pins e974: a fully-subsumed
// branch (git reports the squash as a no-op) is a landed merge, not a failure.
// The step returns nil and proceeds to removal.
func TestMergeEdictWorktree_SubsumedSquashIsSuccess(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e531"), 0o755))

	// An empty staged index models the "Already up to date" no-op.
	mock := &worktreeTestRunner{outputs: map[string]runners.Output{
		"symbolic-ref":              {Output: "origin/main\n", ExitCode: "0"},
		"diff --cached --name-only": {Output: "", ExitCode: "0"},
	}}
	r := mergeStepTestRunner(mock)

	require.NoError(t, r.mergeEdictWorktree(context.Background(), mergeExec(root, 531),
		storage.EdictKey{ID: 531, Username: "u", Project: "p"}),
		"a fully-subsumed squash is a successful landing")

	assert.NotContains(t, mock.joined(), "commit -m", "no commit is made when nothing is staged")
	assert.Contains(t, mock.joined(), "worktree remove", "the worktree is still retired")
}

// TestMergeEdictWorktree_RemovalFailureReturnsError covers the other half: when
// the squash-merge lands but the worktree cannot be removed (dirty tree, no
// --force allowed), the work IS merged, so the step returns an error but marks
// the execution so the terminal event reports the landed state.
func TestMergeEdictWorktree_RemovalFailureReturnsError(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e531"), 0o755))

	mock := &worktreeTestRunner{outputs: map[string]runners.Output{
		"symbolic-ref":    {Output: "origin/main\n", ExitCode: "0"},
		"worktree remove": {Output: "contains modified or untracked files", ExitCode: "1"},
	}}
	r := mergeStepTestRunner(mock)
	exec := mergeExec(root, 531)

	err := r.mergeEdictWorktree(context.Background(), exec,
		storage.EdictKey{ID: 531, Username: "u", Project: "p"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "removal failed")
	assert.Contains(t, mock.joined(), "merge --squash asimi/e531", "the work still lands on the default branch")
	assert.NotContains(t, mock.joined(), "--force", "cleanup must not force-remove")
	assert.Equal(t, true, exec.Data["merge_landed"], "the execution records that the merge itself succeeded")
	_, statErr := os.Stat(filepath.Join(root, ".agents", "worktrees", "e531"))
	assert.NoError(t, statErr, "worktree stays intact when cleanup fails")
}

// TestAscendEdict_PublishesEdictSealed verifies the ritual-level then-step
// revives the dead EventEdictSealed so the ruler gets a durable line.
func TestAscendEdict_PublishesEdictSealed(t *testing.T) {
	db := setupCourtTestDB(t)
	registry := NewRitualRegistry()
	var published []storage.CourtEvent
	r := NewRitualRunner(registry, nil, func(key storage.EdictKey, et storage.CourtEvent, payload storage.JSON) uint {
		published = append(published, et)
		return key.ID
	}, db, &worktreeTestRunner{}, slog.Default(), repo.RepoInfo{})

	exec := &RitualExecution{ID: "x", RitualName: mergeWorktreeRitual, EdictID: 531, Username: "u", Project: "p"}
	require.NoError(t, r.runThen(context.Background(), exec, "ascend_edict"))

	require.Len(t, published, 1)
	assert.Equal(t, storage.EventEdictSealed, published[0])
}

// TestMergeEdictWorktree_EndToEndSealsStagedWork is the real acceptance gate for
// the bug: an edict whose worktree holds unreviewed-but-staged work (never
// committed by the forge) must, on the ruler's seal, land on the default branch
// as exactly one commit, and the worktree and edict branch must be gone. This
// exercises the step-def against a real repository, not a mock, so the
// rebase → squash-merge → remove chain is proven end to end.
func TestMergeEdictWorktree_EndToEndSealsStagedWork(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "test@example.com")
	runGit(t, root, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".agents/worktrees/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "init")
	baseline := strings.TrimSpace(gitOutput(t, root, "rev-parse", "HEAD"))

	// The forge staged work in the edict's worktree but never committed it.
	rel := worktree.RelPath(531)
	abs := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "worktree", "add", "-B", worktree.Branch(531), abs)
	if err := os.WriteFile(filepath.Join(abs, "feature.txt"), []byte("the fix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, abs, "add", "feature.txt")

	db := setupCourtTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Edict{}, &storage.ForgeManifest{}))
	require.NoError(t, db.Create(&storage.Edict{
		ID: 531, Username: "u", Project: "p", Intent: "bug: fix the thing",
	}).Error)
	// The forge recorded the manifest; the seal-chain staging step commits it.
	require.NoError(t, db.Create(&storage.ForgeManifest{
		ManifestID: "m-e2e", EdictID: 531, Username: "u", Project: "p",
		FilePath: "feature.txt", Status: storage.ManifestForged,
	}).Error)

	// The seal-chain runner executes inside the worktree, where the staged work
	// lives (`git add` with no -C); the merge step-def performs the
	// merge/removal on the project root through a host mutation runner.
	worktreeRunner := runners.NewHostRunner(0, abs)
	hostMutation := runners.NewHostRunner(0, root)

	ritualRunner := NewRitualRunner(NewRitualRegistry(), nil, nil, db, worktreeRunner, slog.Default(),
		repo.RepoInfo{ProjectRoot: root, WorktreePath: rel, HasVCS: true})
	ritualRunner.mutationRunner = func(string) runners.Runner { return hostMutation }
	require.NoError(t, ritualRunner.runThen(context.Background(), &RitualExecution{
		ID: "e2e", RitualName: "swift-strike", EdictID: 531, Username: "u", Project: "p",
	}, "await_ruler_seal"))

	// The merge-worktree step-def runs on root (no worktree routing), exactly as
	// the ritual declares.
	require.NoError(t, ritualRunner.mergeEdictWorktree(context.Background(),
		&RitualExecution{
			ID: "e2e-merge", RitualName: mergeWorktreeRitual, EdictID: 531, Username: "u", Project: "p",
			repoInfo: repo.RepoInfo{ProjectRoot: root, HasVCS: true},
		},
		storage.EdictKey{ID: 531, Username: "u", Project: "p"}))

	// The work landed on main as exactly one commit carrying the edict suffix.
	subject := strings.TrimSpace(gitOutput(t, root, "log", "-1", "--format=%s"))
	assert.Contains(t, subject, "e531", "squash commit carries the edict suffix")
	assert.Equal(t, 1, commitCount(t, root, baseline+"..HEAD"), "the edict lands as a single squash commit")

	landed, err := os.ReadFile(filepath.Join(root, "feature.txt"))
	require.NoError(t, err, "the worktree's work must be on the default branch")
	assert.Equal(t, "the fix\n", string(landed))

	// The worktree and the edict branch are both gone.
	_, err = os.Stat(abs)
	assert.True(t, os.IsNotExist(err), "worktree must be removed after a clean merge, stat err = %v", err)
	branches := gitOutput(t, root, "branch", "--list", worktree.Branch(531))
	assert.Empty(t, strings.TrimSpace(branches), "edict branch must be deleted, got %q", branches)
}

// gitOutput runs a git command and returns its stdout, failing the test on error.
func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return string(out)
}

// commitCount returns the number of commits in revRange (e.g. "a..b").
func commitCount(t *testing.T, dir, revRange string) int {
	t.Helper()
	out := strings.TrimSpace(gitOutput(t, dir, "rev-list", "--count", revRange))
	n, err := strconv.Atoi(out)
	if err != nil {
		t.Fatalf("parse commit count %q: %v", out, err)
	}
	return n
}

// TestSwiftStrike_HasWorktreeBackground asserts the opt-in and that system-level
// rituals stay on the main tree.
func TestSwiftStrike_HasWorktreeBackground(t *testing.T) {
	rituals, err := LoadEmbeddedRituals()
	require.NoError(t, err)

	byName := map[string]*RitualDef{}
	for _, r := range rituals {
		byName[r.Name] = r
	}

	swift, ok := byName["swift-strike"]
	require.True(t, ok, "swift-strike must load")
	require.GreaterOrEqual(t, len(swift.Background), 2)
	assert.Equal(t, "an edict's worktree", swift.Background[0])
	assert.Equal(t, "the edict details", swift.Background[1])

	for _, name := range []string{"castle-siege", "dawn-audience", "fix-lint", "project-init"} {
		r, ok := byName[name]
		if !ok {
			continue
		}
		assert.NotContains(t, r.Background, "an edict's worktree",
			"%s must stay on the main tree", name)
	}
}

// TestEdictCommitSummary_UsesRecordedSummary covers the production path of the
// squash-merge commit message: it is derived from the edict's recorded summary
// and always ends in the AGENTS.md-mandated "e<ID>" suffix.
func TestEdictCommitSummary_UsesRecordedSummary(t *testing.T) {
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Edict{}))
	require.NoError(t, db.Create(&storage.Edict{
		ID: 531, Username: "testuser", Project: "testproject",
		Intent: "worktree isolation", Summary: "feat: per-edict worktrees",
	}).Error)

	s := &Court{
		db:     db,
		logger: slog.Default(),
		config: &config.CourtConfig{Project: "testproject"}, username: "testuser",
	}
	assert.Equal(t, "feat: per-edict worktrees e531", s.edictCommitSummary(531))

	// An edict with only an intent falls back to its first line rather than a
	// generic label.
	require.NoError(t, db.Create(&storage.Edict{
		ID: 532, Username: "testuser", Project: "testproject",
		Intent: "bug: fix the thing\n\nmore detail",
	}).Error)
	assert.Equal(t, "bug: fix the thing e532", s.edictCommitSummary(532))

	// An unknown edict falls back to a conventional message rather than an
	// empty subject; the edict suffix is always present.
	assert.Equal(t, "chore: merge edict worktree e999", s.edictCommitSummary(999))

	// A nil db degrades to the same safe default.
	assert.Equal(t, "chore: merge edict worktree e531", (&Court{}).edictCommitSummary(531))
}

// TestSealEdict_HandsLandingToRitual covers the transition_edict path: sealing
// records the ruler's seal and publishes EventSealGranted{minister_id: ruler}
// (which triggers the merge-worktree ritual) rather than merging inline. The
// ruler still gets a durable failure signal from the ritual's terminal path.
func TestSealEdict_HandsLandingToRitual(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e531"), 0o755))

	db := setupCourtTestDB(t)
	edict531 := storage.Edict{ID: 531, Username: "u", Project: "p", Intent: "x"}
	require.NoError(t, db.Create(&edict531).Error)
	require.NoError(t, storage.NewSealService(db).GrantSeal(edict531.Key(), "ruler", "intent", nil))

	mock := &worktreeTestRunner{outputs: map[string]runners.Output{
		"symbolic-ref": {Output: "origin/main\n", ExitCode: "0"},
		"rebase":       {Output: "CONFLICT", ExitCode: "1"},
	}}
	s := &Court{db: db, logger: slog.Default(), runner: mock, mutationRunner: mock, config: &config.CourtConfig{Project: "p"}, username: "u"}
	base := NewMinisterBase(db, mock, slog.Default(), "u", "p", nil)
	rg := NewRitualGuard(RitualGuardOpts{Base: base})
	rg.repoInfo = repo.RepoInfo{ProjectRoot: root}
	s.ritualGuard = rg

	require.NoError(t, s.SealEdict(531, "notes"), "sealing must not fail on a landing it does not perform")

	// Sealing performs no inline merge: nothing lands or is removed here.
	assert.Empty(t, mock.commands, "sealing must not merge inline — the ritual lands the worktree")

	// The seal is recorded and the trigger event is published (no merge_handled
	// flag — the ritual is the single path).
	seals, err := s.GetEdictSeals(s.EdictKey(531))
	require.NoError(t, err)
	require.Len(t, seals, 2)
	hasEarth, err := s.GetSealService().HasSeal(s.EdictKey(531), "ruler", "earth")
	require.NoError(t, err)
	assert.True(t, hasEarth)

	var granted *Event
	for {
		select {
		case ev := <-rg.eventCh:
			if ev.Type == storage.EventSealGranted {
				e := ev
				granted = &e
			}
			continue
		default:
		}
		break
	}
	require.NotNil(t, granted, "expected EventSealGranted to be published")
	assert.Equal(t, "ruler", granted.Payload["minister_id"])
	_, hasFlag := granted.Payload["merge_handled"]
	assert.False(t, hasFlag, "the merge_handled flag is gone; the ritual is the single path")
}

// TestBuildToolRegistry_TransitionEdictCannotSeal covers the production wiring
// site after e1087: the registered transition_edict tool carries no Sealer and
// refuses "sealed" — sealing is the Ruler's act, and a minister calling the
// tool must never stamp the ruler's seal or trigger merge-worktree.
func TestBuildToolRegistry_TransitionEdictCannotSeal(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e531"), 0o755))

	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	cfg.Project = "p"

	mock := &worktreeTestRunner{outputs: map[string]runners.Output{
		"rebase": {Output: "CONFLICT", ExitCode: "1"},
	}}
	s := NewCourt(db, cfg, mock, slog.Default())
	s.mutationRunner = mock // the injected host-mutation runner seam
	s.SetRepoInfo(repo.RepoInfo{ProjectRoot: root})
	require.NoError(t, db.Create(&storage.Edict{ID: 531, Username: config.OSUsername(), Project: "p", Intent: "x"}).Error)

	// The forge holds intent Write (人:--w-), so transition_edict is reachable
	// through exactly this permission class.
	intentWrite := tools.Permissions{Intent: tools.Access{Write: true}}

	var transition tools.TransitionEdictTool
	for _, tool := range s.GetToolRegistry().ForPermissions(intentWrite) {
		if tt, ok := tool.(tools.TransitionEdictTool); ok {
			transition = tt
		}
	}
	require.NotNil(t, transition)

	_, err := transition.Call(context.Background(), `{"edict_id":531,"status":"sealed"}`)
	require.Error(t, err, "transition_edict must refuse to seal")
	assert.Contains(t, err.Error(), "Ruler", "the refusal must name the Ruler's act: %v", err)

	// No seal was stamped and no merge ran — the worktree stays untouched.
	seals, err := s.GetEdictSeals(s.EdictKey(531))
	require.NoError(t, err)
	assert.Empty(t, seals, "a refused sealing call must stamp no ruler seal")
	assert.Empty(t, mock.commands, "a refused sealing call must trigger no merge-worktree")
}

// RitualRunner.ignoreCopyGlobs must fall back to the built-in safe allowlist
// before sandbox config is injected, and prefer the configured globs after.
// Threading this value into worktree.Ensure is what bounds the ignored-file
// copy to declared local config.
func TestRitualRunner_ignoreCopyGlobs_FallbackAndConfigured(t *testing.T) {
	r := &RitualRunner{}
	assert.Equal(t, config.DefaultIgnoreCopyGlobs(), r.ignoreCopyGlobs(),
		"no sandbox config → built-in safe allowlist")

	want := []string{"local.env"}
	r.sandboxConfig = &config.SandboxConfig{IgnoreCopyGlobs: want}
	assert.Equal(t, want, r.ignoreCopyGlobs(), "configured globs win")

	r.sandboxConfig = &config.SandboxConfig{IgnoreCopyGlobs: []string{}}
	assert.Empty(t, r.ignoreCopyGlobs(), "explicit empty allowlist means copy nothing")
}

// --- blessed-branch lease (e1013) ---

// leaseTestRunner wires a runner with a real guard-backed lease, the way the
// Court does for merge-worktree: the lease resolves through the guard, keyed
// by ProjectRoot.
func leaseTestRunner(mutation runners.Runner, rg *RitualGuard) *RitualRunner {
	r := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, &worktreeTestRunner{}, slog.Default(), repo.RepoInfo{})
	r.mutationRunner = func(string) runners.Runner { return mutation }
	if rg != nil {
		r.blessedBranchLock = rg.blessedBranchLock
		r.blessedWaiters = &rg.blessedWaiters
	}
	return r
}

// TestAcquireBlessedBranchLock_StampsLease: the given takes the repo lease and
// stamps it as a POINTER on the execution (never a by-value mutex, which
// saveExecution's `snapshot := *exec` would copy).
func TestAcquireBlessedBranchLock_StampsLease(t *testing.T) {
	rg := &RitualGuard{}
	r := leaseTestRunner(&worktreeTestRunner{}, rg)
	exec := mergeExec(t.TempDir(), 42)

	_, err := r.acquireBlessedBranchLock(exec)
	require.NoError(t, err)
	require.NotNil(t, exec.repoLease, "the lease must be stamped on the execution")
	require.NotNil(t, exec.repoLease.lock)
	assert.Equal(t, exec.repoInfo.ProjectRoot, exec.repoLease.root)

	// The lease is a pointer field: the execution can be copied (as
	// saveExecution does) without copying a sync.Mutex.
	_ = *exec

	exec.repoLease.Release()
}

// TestAcquireBlessedBranchLock_UncontendedEmitsNoQueuedMessage: a merge that
// never waits must not flash a queue toast.
func TestAcquireBlessedBranchLock_UncontendedEmitsNoQueuedMessage(t *testing.T) {
	rg := &RitualGuard{}
	r := leaseTestRunner(&worktreeTestRunner{}, rg)

	var msgs []RitualStepMsg
	exec := mergeExec(t.TempDir(), 42)
	exec.notify = func(m any) {
		if step, ok := m.(RitualStepMsg); ok {
			msgs = append(msgs, step)
		}
	}

	_, err := r.acquireBlessedBranchLock(exec)
	require.NoError(t, err)
	assert.Empty(t, msgs, "the uncontended path must emit no queued message")
	exec.repoLease.Release()
}

// TestAcquireBlessedBranchLock_ContendedEmitsWaitOn: when another ritual holds
// the repo lease, the waiter emits one queued message naming the blessed
// branch, and only after the holder releases does it acquire.
func TestAcquireBlessedBranchLock_ContendedEmitsWaitOn(t *testing.T) {
	rg := &RitualGuard{}
	root := t.TempDir()

	holder := leaseTestRunner(&worktreeTestRunner{}, rg)
	held := mergeExec(root, 1)
	_, err := holder.acquireBlessedBranchLock(held)
	require.NoError(t, err)

	waiter := leaseTestRunner(&worktreeTestRunner{}, rg)
	exec := mergeExec(root, 2)
	var mu sync.Mutex
	var msgs []RitualStepMsg
	exec.notify = func(m any) {
		if step, ok := m.(RitualStepMsg); ok {
			mu.Lock()
			msgs = append(msgs, step)
			mu.Unlock()
		}
	}

	acquired := make(chan struct{})
	go func() {
		_, _ = waiter.acquireBlessedBranchLock(exec)
		close(acquired)
	}()

	// The waiter must block while the holder keeps the lease.
	select {
	case <-acquired:
		t.Fatal("waiter acquired the lease while it was held")
	case <-time.After(100 * time.Millisecond):
	}

	mu.Lock()
	got := append([]RitualStepMsg(nil), msgs...)
	mu.Unlock()
	require.Len(t, got, 1, "the contended path emits exactly one queued message")
	assert.Equal(t, "queued", got[0].Status)
	assert.Equal(t, BlessedBranchWaitOn, got[0].WaitOn, "the wait must name the blessed branch")
	assert.Equal(t, 1, got[0].QueueLen)

	held.repoLease.Release()
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not acquire after the holder released")
	}
	exec.repoLease.Release()
}

// TestAcquireBlessedBranchLock_EmptyRootNoOp: a system/no-git ritual has
// nothing to protect and must not take a lease.
func TestAcquireBlessedBranchLock_EmptyRootNoOp(t *testing.T) {
	rg := &RitualGuard{}
	r := leaseTestRunner(&worktreeTestRunner{}, rg)
	exec := &RitualExecution{ID: "sys", RitualName: mergeWorktreeRitual, EdictID: 1}

	_, err := r.acquireBlessedBranchLock(exec)
	require.NoError(t, err)
	assert.Nil(t, exec.repoLease, "empty ProjectRoot takes no lease")
}

// TestCheckEdictBranch_MissingBranchFailsFast is the e1111 guard: an edict
// whose branch does not resolve must fail the check immediately, with an
// error that names the missing branch — so the merge-worktree ritual dies at
// the background step, with no retry loop and no model turn.
func TestCheckEdictBranch_MissingBranchFailsFast(t *testing.T) {
	root := t.TempDir()
	mock := &worktreeTestRunner{} // rev-parse --verify fails: no branch
	r := mergeStepTestRunner(mock)

	_, err := r.checkEdictBranch(context.Background(), mergeExec(root, 42))
	require.Error(t, err, "a missing branch must fail the guard")
	assert.Contains(t, err.Error(), "edict has no branch to merge")
	assert.Contains(t, err.Error(), "asimi/e42", "the error names the missing branch")
}

// TestCheckEdictBranch_ExistingBranchPasses: a branch that resolves lets the
// guard pass, running exactly one rev-parse against the repo root.
func TestCheckEdictBranch_ExistingBranchPasses(t *testing.T) {
	root := t.TempDir()
	mock := &worktreeTestRunner{outputs: map[string]runners.Output{
		"rev-parse --verify --quiet refs/heads/asimi/e42": {Output: "abc123\n", ExitCode: "0"},
	}}
	r := mergeStepTestRunner(mock)

	res, err := r.checkEdictBranch(context.Background(), mergeExec(root, 42))
	require.NoError(t, err)
	m, ok := res.(map[string]string)
	require.True(t, ok)
	assert.Equal(t, "ok", m["status"])
	assert.Len(t, mock.commands, 1, "the guard is exactly one rev-parse")
	assert.Contains(t, mock.commands[0], "rev-parse --verify --quiet refs/heads/asimi/e42")
}

// TestCheckEdictBranch_GitlessNoOp: on system/gitless ground there is no
// branch to check — the guard must let those rituals ascend, matching
// mergeEdictWorktree's no-op.
func TestCheckEdictBranch_GitlessNoOp(t *testing.T) {
	mock := &worktreeTestRunner{}
	r := mergeStepTestRunner(mock)

	exec := mergeExec(t.TempDir(), 42)
	exec.repoInfo.HasVCS = false // Gitless()
	_, err := r.checkEdictBranch(context.Background(), exec)
	require.NoError(t, err)

	sysExec := &RitualExecution{ID: "sys", RitualName: mergeWorktreeRitual, EdictID: 0}
	_, err = r.checkEdictBranch(context.Background(), sysExec)
	require.NoError(t, err)
	assert.Empty(t, mock.commands, "no git is run on system/gitless ground")
}

// TestAcquireBlessedBranchLock_GitlessNoOp: with no VCS there is nothing to
// protect — mergeEdictWorktree is itself a no-op on gitless ground.
func TestAcquireBlessedBranchLock_GitlessNoOp(t *testing.T) {
	rg := &RitualGuard{}
	r := leaseTestRunner(&worktreeTestRunner{}, rg)
	exec := mergeExec(t.TempDir(), 42)
	exec.repoInfo.HasVCS = false // Gitless()

	_, err := r.acquireBlessedBranchLock(exec)
	require.NoError(t, err)
	assert.Nil(t, exec.repoLease, "gitless ground takes no lease")
}

// TestRepoLease_ReleaseIdempotent: a double release must not Unlock an
// unlocked mutex.
func TestRepoLease_ReleaseIdempotent(t *testing.T) {
	var mu sync.Mutex
	lease := &repoLease{lock: &mu, root: "/repo"}

	mu.Lock()
	lease.Release()
	lease.Release() // must not panic

	assert.True(t, mu.TryLock(), "the mutex is free after release")
	mu.Unlock()
}

// TestMergeEdictWorktree_ConcurrentRunsDoNotInterleave is the load-bearing
// concurrency regression: two merge runs against ONE root must not interleave
// their root git commands. Interleaving is the silent mis-attribution bug — A
// stages and B stages on top of A's staged content, A commits BOTH edicts'
// work under A's message, then B's diff finds an empty index, returns nil, and
// B ascends having landed nothing of its own.
func TestMergeEdictWorktree_ConcurrentRunsDoNotInterleave(t *testing.T) {
	rg := &RitualGuard{}
	root := t.TempDir()
	for _, id := range []uint{11, 12} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", fmt.Sprintf("e%d", id)), 0o755))
	}

	// One shared recorder: each run's runner tags its commands with its own
	// edict, so the global sequence shows whether the two runs interleaved.
	rec := &mergeSequenceRecorder{
		entered: make(chan string, 2),
		release: make(chan struct{}),
	}

	run := func(id uint) {
		mutation := &taggedMergeRunner{edict: fmt.Sprintf("e%d", id), rec: rec}
		r := leaseTestRunner(mutation, rg)
		exec := mergeExec(root, id)
		exec.notify = func(any) {}
		_, _ = r.acquireBlessedBranchLock(exec)
		if exec.repoLease == nil {
			return
		}
		defer func() {
			exec.repoLease.Release()
			exec.repoLease = nil
		}()
		_ = r.mergeEdictWorktree(context.Background(), exec,
			storage.EdictKey{ID: id, Username: "u", Project: "p"})
	}

	var wg sync.WaitGroup
	for _, id := range []uint{11, 12} {
		wg.Add(1)
		go func(id uint) {
			defer wg.Done()
			run(id)
		}(id)
	}

	// The first run to reach root blocks there. If the lease failed to
	// serialize, the second run enters root too and we see two entries.
	first := <-rec.entered
	select {
	case second := <-rec.entered:
		t.Fatalf("both runs (%s, %s) entered root concurrently — the lease did not serialize them", first, second)
	case <-time.After(200 * time.Millisecond):
	}
	close(rec.release)
	wg.Wait()

	// Contiguity: the recorded sequence, collapsed to runs of equal labels,
	// must have exactly two blocks — one per run.
	rec.mu.Lock()
	sequence := append([]string(nil), rec.sequence...)
	rec.mu.Unlock()

	var blocks []string
	for _, label := range sequence {
		if len(blocks) == 0 || blocks[len(blocks)-1] != label {
			blocks = append(blocks, label)
		}
	}
	assert.Len(t, blocks, 2,
		"each run's root commands must be contiguous (no interleave); got sequence %v", sequence)
}

// mergeSequenceRecorder records the global root-command sequence and gates the
// first run that reaches root, so an unserialized second run is observable.
type mergeSequenceRecorder struct {
	mu       sync.Mutex
	sequence []string
	entered  chan string
	release  chan struct{}
	once     sync.Once
}

func (r *mergeSequenceRecorder) record(label string) {
	r.mu.Lock()
	r.sequence = append(r.sequence, label)
	r.mu.Unlock()
}

// gate blocks the first rebase of the first run until release is closed.
func (r *mergeSequenceRecorder) gate(label string) {
	r.once.Do(func() {
		r.entered <- label
		<-r.release
	})
}

// taggedMergeRunner tags every command with its run's edict label and gates the
// first rebase, so two runs racing on one root are distinguishable.
type taggedMergeRunner struct {
	edict string
	rec   *mergeSequenceRecorder
}

func (m *taggedMergeRunner) Run(_ context.Context, input runners.Input) (runners.Output, error) {
	m.rec.record(m.edict)
	if strings.Contains(input.Command, "rebase") {
		m.rec.gate(m.edict)
	}
	if strings.Contains(input.Command, "symbolic-ref") {
		return runners.Output{Output: "origin/main\n", ExitCode: "0"}, nil
	}
	return runners.Output{ExitCode: "0"}, nil
}

func (m *taggedMergeRunner) Restart(context.Context) error        { return nil }
func (m *taggedMergeRunner) Close(context.Context) error          { return nil }
func (m *taggedMergeRunner) AllowFallback(bool)                   {}
func (m *taggedMergeRunner) RunnerType() string                   { return "tagged-merge" }
func (m *taggedMergeRunner) GetOS() string                        { return runtime.GOOS }
func (m *taggedMergeRunner) SetMessageChannel(chan<- runners.Msg) {}
func (m *taggedMergeRunner) HealthCheck(context.Context) error    { return nil }

// TestGetCourtStatus_PerRealmAndDerivedStatuses verifies e713's SQL parity
// between getCourtStatus and SealService.GetEdictStatus:
//   - an edict without (ruler, intent) derives 'draft' even with a pending zhengming
//   - an edict with (ruler, intent) is NOT excluded as 'sealed' and derives 'intent-approved'
//   - a running ritual_executions row promotes it to 'active'
//   - a pending zhengming on an intent-approved edict derives 'blocked'
//   - only (ruler, earth) marks an edict 'sealed' and excludes it from open status
func TestGetCourtStatus_PerRealmAndDerivedStatuses(t *testing.T) {
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Edict{}, &storage.Seal{}, &storage.Zhengming{}))

	const username, project = "testuser", "testproject"
	sealSvc := storage.NewSealService(db)

	// Edict 10: NO (ruler, intent), pending zhengming -> MUST derive 'draft'.
	eDraft := storage.Edict{ID: 10, Username: username, Project: project, Intent: "draft without intent seal"}
	require.NoError(t, db.Create(&eDraft).Error)
	require.NoError(t, db.Create(&storage.Zhengming{
		RequestID: "zm-draft-10", EdictID: 10, Username: username, Project: project,
		Status: storage.ZhengmingPending,
	}).Error)

	// Edict 11: (ruler, intent), no running ritual -> MUST appear as 'intent-approved'.
	eBacklog := storage.Edict{ID: 11, Username: username, Project: project, Intent: "backlog intent-approved"}
	require.NoError(t, db.Create(&eBacklog).Error)
	require.NoError(t, sealSvc.GrantSeal(eBacklog.Key(), "ruler", "intent", storage.JSON{}))

	// Edict 12: (ruler, intent) + running ritual -> MUST derive 'active'.
	eActive := storage.Edict{ID: 12, Username: username, Project: project, Intent: "running ritual"}
	require.NoError(t, db.Create(&eActive).Error)
	require.NoError(t, sealSvc.GrantSeal(eActive.Key(), "ruler", "intent", storage.JSON{}))
	require.NoError(t, db.Create(&RitualExecution{
		ID: "exec-12", RitualName: "swift-strike", EdictID: 12,
		Username: username, Project: project, State: RitualStateRunning,
	}).Error)

	// Edict 13: (ruler, intent) + pending zhengming -> MUST derive 'blocked'.
	eBlocked := storage.Edict{ID: 13, Username: username, Project: project, Intent: "blocked edict"}
	require.NoError(t, db.Create(&eBlocked).Error)
	require.NoError(t, sealSvc.GrantSeal(eBlocked.Key(), "ruler", "intent", storage.JSON{}))
	require.NoError(t, db.Create(&storage.Zhengming{
		RequestID: "zm-blocked-13", EdictID: 13, Username: username, Project: project,
		Status: storage.ZhengmingPending,
	}).Error)

	// Edict 14: (ruler, intent) + (ruler, earth) -> MUST be excluded (sealed).
	eSealed := storage.Edict{ID: 14, Username: username, Project: project, Intent: "sealed on earth"}
	require.NoError(t, db.Create(&eSealed).Error)
	require.NoError(t, sealSvc.GrantSeal(eSealed.Key(), "ruler", "intent", storage.JSON{}))
	require.NoError(t, sealSvc.GrantSeal(eSealed.Key(), "ruler", "earth", storage.JSON{}))

	runner := NewRitualRunner(NewRitualRegistry(), nil, nil, db, nil, slog.Default(), repo.RepoInfo{HasVCS: true})
	result, err := runner.getCourtStatus(storage.EdictKey{ID: 11, Username: username, Project: project})
	require.NoError(t, err)
	rows, ok := result.([]map[string]interface{})
	require.True(t, ok)

	got := map[uint]string{}
	for _, row := range rows {
		id := uint(row["id"].(int64))
		got[id] = row["status"].(string)
	}

	assert.Equal(t, "draft", got[10], "edict without (ruler, intent) + pending zhengming must derive draft")
	assert.Equal(t, "intent-approved", got[11], "edict with (ruler, intent) and no running ritual must appear as intent-approved")
	assert.Equal(t, "active", got[12], "edict with (ruler, intent) and running ritual must derive active")
	assert.Equal(t, "blocked", got[13], "edict with (ruler, intent) and pending zhengming must derive blocked")
	_, hasSealed := got[14]
	assert.False(t, hasSealed, "edict with (ruler, earth) must be excluded from open court status")
}

func TestRecordChancellorIntentSeal_AndGetEdictSummary(t *testing.T) {
	db := setupCourtTestDB(t)
	edict := storage.Edict{
		ID:       88,
		Username: "testuser",
		Project:  "testproject",
		Summary:  "Title-first draft",
		Intent:   "",
	}
	require.NoError(t, db.Create(&edict).Error)

	var emitted []struct {
		ev      storage.CourtEvent
		payload storage.JSON
	}
	runner := NewRitualRunner(NewRitualRegistry(), nil, func(key storage.EdictKey, ev storage.CourtEvent, payload storage.JSON) uint {
		emitted = append(emitted, struct {
			ev      storage.CourtEvent
			payload storage.JSON
		}{ev: ev, payload: payload})
		return 0
	}, db, nil, nil, repo.RepoInfo{})

	// getEdict exposes summary in Data.
	res, err := runner.getEdict(edict.Key())
	require.NoError(t, err)
	env, ok := res.(displayEnvelope)
	require.True(t, ok)
	dataMap, ok := env.Data.(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "Title-first draft", dataMap["summary"])

	exec := &RitualExecution{RitualName: draftingRitual, EdictID: edict.ID, Username: edict.Username, Project: edict.Project}

	// Without an approved edict-level precedent, record_chancellor_intent_seal fails.
	err = runner.runThen(context.Background(), exec, "record_chancellor_intent_seal")
	require.Error(t, err)

	// A rejected edict-level precedent or a manifest-level approved precedent is NOT enough.
	require.NoError(t, db.Create(&storage.CensorPrecedent{
		PrecedentID:   "prec-88-rej",
		EdictID:       edict.ID,
		ManifestID:    "",
		Principle:     "intent_review",
		Ruling:        storage.PrecedentRejected,
		Justification: "needs more detail",
		CreatedAt:     time.Now().Add(-2 * time.Second),
	}).Error)
	require.NoError(t, db.Create(&storage.CensorPrecedent{
		PrecedentID:   "prec-88-manifest",
		EdictID:       edict.ID,
		ManifestID:    "mf-1",
		Principle:     "ethics_review",
		Ruling:        storage.PrecedentApproved,
		Justification: "manifest ok",
		CreatedAt:     time.Now().Add(-1 * time.Second),
	}).Error)
	require.Error(t, runner.runThen(context.Background(), exec, "record_chancellor_intent_seal"))

	// Earth seals are refused on a draft edict.
	require.Error(t, runner.runThen(context.Background(), exec, "record_judge_seal"))
	require.Error(t, runner.runThen(context.Background(), exec, "record_chancellor_seal"))

	// Record an approved edict-level precedent, then record_chancellor_intent_seal succeeds.
	// An approved edict-level precedent belonging to a DIFFERENT (username, project)
	// with the same edict_id must NOT satisfy record_chancellor_intent_seal.
	require.NoError(t, db.Create(&storage.CensorPrecedent{
		PrecedentID:   "prec-88-other-proj",
		EdictID:       edict.ID,
		Username:      "otheruser",
		Project:       "otherproject",
		ManifestID:    "",
		Principle:     "intent_review",
		Ruling:        storage.PrecedentApproved,
		Justification: "approved in another project",
		CreatedAt:     time.Now().Add(time.Second),
	}).Error)
	require.Error(t, runner.runThen(context.Background(), exec, "record_chancellor_intent_seal"))

	// Record an approved edict-level precedent for THIS (username, project),
	// then record_chancellor_intent_seal succeeds.
	tApproved := time.Now().Add(2 * time.Second)
	require.NoError(t, db.Create(&storage.CensorPrecedent{
		PrecedentID:   "prec-88",
		EdictID:       edict.ID,
		Username:      edict.Username,
		Project:       edict.Project,
		ManifestID:    "",
		Principle:     "intent_review",
		Ruling:        storage.PrecedentApproved,
		Justification: "clear and complete",
		CreatedAt:     tApproved,
	}).Error)

	require.NoError(t, runner.runThen(context.Background(), exec, "record_chancellor_intent_seal"))

	hasIntent, err := storage.NewSealService(db).HasSeal(edict.Key(), "chancellor", "intent")
	require.NoError(t, err)
	assert.True(t, hasIntent)

	require.Len(t, emitted, 1)
	assert.Equal(t, storage.EventSealGranted, emitted[0].ev)
	assert.Equal(t, "chancellor", emitted[0].payload["minister_id"])
	assert.Equal(t, "intent", emitted[0].payload["realm"])

	// A newer rejection in a DIFFERENT (username, project) must NOT block this project.
	require.NoError(t, db.Create(&storage.CensorPrecedent{
		PrecedentID:   "prec-88-other-proj-reject",
		EdictID:       edict.ID,
		Username:      "otheruser",
		Project:       "otherproject",
		ManifestID:    "",
		Principle:     "intent_review",
		Ruling:        storage.PrecedentRejected,
		Justification: "rejected in another project",
		CreatedAt:     tApproved.Add(time.Second),
	}).Error)
	require.NoError(t, runner.runThen(context.Background(), exec, "record_chancellor_intent_seal"))

	// Latest-wins: a newer rejected edict-level precedent after an earlier
	// approval must cause record_chancellor_intent_seal to fail.
	require.NoError(t, db.Create(&storage.CensorPrecedent{
		PrecedentID:   "prec-88-later-reject",
		EdictID:       edict.ID,
		Username:      edict.Username,
		Project:       edict.Project,
		ManifestID:    "",
		Principle:     "intent_review",
		Ruling:        storage.PrecedentRejected,
		Justification: "found blocking issue on re-review",
		CreatedAt:     tApproved.Add(2 * time.Second),
	}).Error)
	require.Error(t, runner.runThen(context.Background(), exec, "record_chancellor_intent_seal"))
}

type recordingRunner struct {
	runners.Runner
	mu       sync.Mutex
	commands []string
}

func (r *recordingRunner) Run(ctx context.Context, input runners.Input) (runners.Output, error) {
	r.mu.Lock()
	r.commands = append(r.commands, input.Command)
	r.mu.Unlock()
	return r.Runner.Run(ctx, input)
}

func (r *recordingRunner) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.commands))
	copy(out, r.commands)
	return out
}

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".agents/worktrees/\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644))
	runGit(t, dir, "add", ".gitignore", "README.md")
	runGit(t, dir, "commit", "-m", "init")
	return dir
}

func TestCheckCleanWorkingDirectory_FreshRootStatus(t *testing.T) {
	t.Run("clean then dirty root bypasses stale cache", func(t *testing.T) {
		dir := initTestGitRepo(t)
		repoInfo := repo.GetRepoInfoForRoot(dir)
		// Prime the cache while clean.
		require.True(t, repoInfo.IsClean())

		runner := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, nil, slog.Default(), repoInfo)

		// Clean root tree succeeds.
		res, err := runner.checkCleanWorkingDirectory(context.Background(), nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"status": "clean"}, res)

		// Create a real linked worktree that stays clean while the root tree becomes dirty.
		rel := worktree.RelPath(1120)
		abs := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
		runGit(t, dir, "worktree", "add", "-B", worktree.Branch(1120), abs)

		// Dirty a tracked file in the root tree after RepoInfo was cached as clean.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("dirty\n"), 0o644))

		// Even with a worktree-routed exec whose worktree is clean, checkCleanWorkingDirectory
		// inspects ProjectRoot fresh and catches the dirty root.
		execWithWT := &RitualExecution{
			repoInfo: repoInfo,
		}
		execWithWT.repoInfo.WorktreePath = rel

		_, err = runner.checkCleanWorkingDirectory(context.Background(), execWithWT)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "working directory is not clean")
	})

	t.Run("inspects root not linked worktree", func(t *testing.T) {
		dir := initTestGitRepo(t)
		rel := worktree.RelPath(1120)
		abs := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
		runGit(t, dir, "worktree", "add", "-B", worktree.Branch(1120), abs)

		// Dirty the linked worktree while leaving the root working tree clean.
		require.NoError(t, os.WriteFile(filepath.Join(abs, "README.md"), []byte("dirty in worktree\n"), 0o644))

		repoInfo := repo.GetRepoInfoForRoot(dir)
		runner := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, nil, slog.Default(), repoInfo)
		execWithWT := &RitualExecution{
			repoInfo: repoInfo,
		}
		execWithWT.repoInfo.WorktreePath = rel

		res, err := runner.checkCleanWorkingDirectory(context.Background(), execWithWT)
		require.NoError(t, err, "dirty worktree must not fail clean-root check when root is clean")
		assert.Equal(t, map[string]string{"status": "clean"}, res)
	})

	t.Run("staged change in root is detected fresh", func(t *testing.T) {
		dir := initTestGitRepo(t)
		repoInfo := repo.GetRepoInfoForRoot(dir)
		require.True(t, repoInfo.IsClean())

		require.NoError(t, os.WriteFile(filepath.Join(dir, "staged.txt"), []byte("staged change\n"), 0o644))
		runGit(t, dir, "add", "staged.txt")

		runner := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, nil, slog.Default(), repoInfo)
		_, err := runner.checkCleanWorkingDirectory(context.Background(), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "working directory is not clean")
	})

	t.Run("gitless preserves explicit response", func(t *testing.T) {
		runner := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, nil, slog.Default(), repo.RepoInfo{
			ProjectRoot: t.TempDir(),
			HasVCS:      false,
		})
		res, err := runner.checkCleanWorkingDirectory(context.Background(), nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"status": "no git repository — the borderlands are all",
		}, res)
	})
}

func TestMergeWorktree_DirtyRootFailsBeforeMerge(t *testing.T) {
	dir := initTestGitRepo(t)

	// Create a real edict worktree and branch with committed work so landing
	// would rebase and squash-merge if the clean-root guard did not stop it.
	rel := worktree.RelPath(1120)
	abs := filepath.Join(dir, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
	runGit(t, dir, "worktree", "add", "-B", worktree.Branch(1120), abs)
	require.NoError(t, os.WriteFile(filepath.Join(abs, "feature.txt"), []byte("edict work\n"), 0o644))
	runGit(t, abs, "add", "feature.txt")
	runGit(t, abs, "commit", "-m", "edict work")

	// Initialize RepoInfo while clean, then dirty the root working tree.
	repoInfo := repo.GetRepoInfoForRoot(dir)
	require.True(t, repoInfo.IsClean())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("uncommitted borderlands\n"), 0o644))

	db := setupRitualTestDB(t)
	registry := NewRitualRegistry()
	rituals, err := LoadEmbeddedRituals()
	require.NoError(t, err)
	for _, r := range rituals {
		require.NoError(t, registry.Register(r))
	}

	rec := &recordingRunner{Runner: runners.NewHostRunner(0, dir)}
	runner := NewRitualRunner(registry, nil, nil, db, rec, slog.Default(), repoInfo)
	runner.mutationRunner = func(string) runners.Runner { return rec }
	mu := &sync.Mutex{}
	runner.blessedBranchLock = func(string) *sync.Mutex { return mu }
	ek := testEK(1120)
	exec, err := runner.Start(context.Background(), mergeWorktreeRitual, ek, map[string]string{"edict_id": "1120"}, func(any) {})
	require.NoError(t, err)

	err = runner.Run(context.Background(), exec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "working directory is not clean")

	// No rebase or squash-merge command may have reached the runner.
	for _, cmd := range rec.snapshot() {
		assert.NotContains(t, cmd, "rebase", "guard must fail before git rebase reaches the runner: %q", cmd)
		assert.NotContains(t, cmd, "merge --squash", "guard must fail before git merge --squash reaches the runner: %q", cmd)
	}

	// Blessed-branch lease must be released cleanly on background failure.
	require.True(t, mu.TryLock(), "blessed-branch lease must be released after guard failure")
	mu.Unlock()

	// Root working tree and edict worktree must remain untouched (no stash, reset, or merge).
	content, err := os.ReadFile(filepath.Join(dir, "README.md"))
	require.NoError(t, err)
	assert.Equal(t, "uncommitted borderlands\n", string(content))
	_, err = os.Stat(filepath.Join(dir, "feature.txt"))
	assert.True(t, os.IsNotExist(err), "edict branch must not have been merged into dirty root")
	_, err = os.Stat(abs)
	assert.NoError(t, err, "edict worktree must stay intact when root guard rejects landing")
}

func TestMergeWorktree_CleanRootLandsNormally(t *testing.T) {
	dir := initTestGitRepo(t)
	baseline := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))

	rel := worktree.RelPath(1120)
	abs := filepath.Join(dir, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
	runGit(t, dir, "worktree", "add", "-B", worktree.Branch(1120), abs)
	require.NoError(t, os.WriteFile(filepath.Join(abs, "feature.txt"), []byte("clean landing\n"), 0o644))
	runGit(t, abs, "add", "feature.txt")
	runGit(t, abs, "commit", "-m", "edict work")

	repoInfo := repo.GetRepoInfoForRoot(dir)
	require.True(t, repoInfo.IsClean())

	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Edict{}))
	ek := testEK(1120)
	require.NoError(t, db.Create(&storage.Edict{
		ID: ek.ID, Username: ek.Username, Project: ek.Project, Intent: "fix: guard merge-worktree on clean root",
	}).Error)
	require.NoError(t, storage.NewSealService(db).GrantSeal(ek, "ruler", "intent", nil))

	registry := NewRitualRegistry()
	rituals, err := LoadEmbeddedRituals()
	require.NoError(t, err)
	for _, r := range rituals {
		require.NoError(t, registry.Register(r))
	}

	hostRunner := runners.NewHostRunner(0, dir)
	runner := NewRitualRunner(registry, nil, nil, db, hostRunner, slog.Default(), repoInfo)
	runner.mutationRunner = func(string) runners.Runner { return hostRunner }
	mu := &sync.Mutex{}
	runner.blessedBranchLock = func(string) *sync.Mutex { return mu }

	exec, err := runner.Start(context.Background(), mergeWorktreeRitual, ek, map[string]string{"edict_id": "1120"}, func(any) {})
	require.NoError(t, err)

	require.NoError(t, runner.Run(context.Background(), exec))
	assert.Equal(t, RitualStateCompleted, exec.State)
	assert.Equal(t, "clean", exec.Data["status"])

	// Blessed-branch lease must be released after completion.
	require.True(t, mu.TryLock(), "blessed-branch lease must be released after landing")
	mu.Unlock()

	// Work landed on main as a single squash commit and worktree + branch were retired.
	subject := strings.TrimSpace(gitOutput(t, dir, "log", "-1", "--format=%s"))
	assert.Contains(t, subject, "e1120")
	assert.Equal(t, 1, commitCount(t, dir, baseline+"..HEAD"))

	landed, err := os.ReadFile(filepath.Join(dir, "feature.txt"))
	require.NoError(t, err)
	assert.Equal(t, "clean landing\n", string(landed))

	_, err = os.Stat(abs)
	assert.True(t, os.IsNotExist(err), "worktree must be removed after clean landing")
	branches := strings.TrimSpace(gitOutput(t, dir, "branch", "--list", worktree.Branch(1120)))
	assert.Empty(t, branches, "edict branch must be deleted after clean landing")
}

func TestRequestRulerIntentApproval_Outcomes(t *testing.T) {
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Edict{}, &storage.Seal{}, &storage.Zhengming{}, &storage.TianEvent{}))

	registry := NewRitualRegistry()
	runner := NewRitualRunner(registry, nil, nil, db, nil, slog.Default(), repo.RepoInfo{})
	key := storage.EdictKey{ID: 410, Username: "testuser", Project: "testproject"}
	exec := &RitualExecution{
		ID:         "exec-410",
		RitualName: "drafting",
		EdictID:    key.ID,
		Username:   key.Username,
		Project:    key.Project,
		Data:       storage.JSON{},
	}

	entry, err := runner.resolveStepDef("request ruler intent approval")
	require.NoError(t, err)

	// Nil requestZhengming returns an error.
	err = runner.runThenStep(context.Background(), exec, entry)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "requestZhengming not configured")

	// Empty intent returns an error.
	emptyEdict := storage.Edict{ID: 410, Username: "testuser", Project: "testproject", Summary: "Empty", Intent: ""}
	require.NoError(t, db.Create(&emptyEdict).Error)
	var capturedChannel string
	var capturedQuestions storage.ZhengmingQuestions
	var capturedPriority storage.ZhengmingPriority
	var capturedCaller string
	type emittedEvent struct {
		key     storage.EdictKey
		evType  storage.CourtEvent
		payload storage.JSON
	}
	var events []emittedEvent
	runner.publishEvent = func(k storage.EdictKey, eventType storage.CourtEvent, payload storage.JSON) uint {
		events = append(events, emittedEvent{key: k, evType: eventType, payload: payload})
		return uint(len(events))
	}
	runner.requestZhengming = func(ctx context.Context, k storage.EdictKey, questions storage.ZhengmingQuestions, kind storage.ZhengmingKind, priority storage.ZhengmingPriority, callerMinisterID string) (string, error) {
		capturedChannel, _ = ctx.Value(tools.ChannelIDKey{}).(string)
		capturedQuestions = questions
		capturedPriority = priority
		capturedCaller = callerMinisterID
		return "zm-410", nil
	}
	err = runner.runThenStep(context.Background(), exec, entry)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty intent")

	// Populate intent.
	require.NoError(t, db.Model(&storage.Edict{}).Where("id = ?", 410).Update("intent", "Full intent body").Error)

	// 1. Freeform revision feedback returns ErrRulerRevisionRequested.
	runner.waitZhengming = func(ctx context.Context, requestID string) (string, error) {
		return "Please add rollback steps", nil
	}
	err = runner.runThenStep(context.Background(), exec, entry)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRulerRevisionRequested)
	assert.Contains(t, err.Error(), "Please add rollback steps")
	assert.Equal(t, "e410", capturedChannel, "ChannelIDKey must be set to exec.ChannelID()")
	assert.Equal(t, storage.PriorityNormal, capturedPriority)
	assert.Equal(t, "chancellor", capturedCaller)
	assert.Equal(t, "zm-410", exec.Data["pending_zhengming"])
	require.Len(t, capturedQuestions, 1)
	assert.Contains(t, capturedQuestions[0].Text, "Full intent body")
	assert.Equal(t, "Approve intent for edict 410: Empty", capturedQuestions[0].Summary)
	assert.Equal(t, []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict}, capturedQuestions[0].Options)

	// 2. Esc dismissal (AnswerChat) leaves edict in draft untouched.
	runner.waitZhengming = func(ctx context.Context, requestID string) (string, error) {
		return tools.AnswerChat, nil
	}
	require.NoError(t, runner.runThenStep(context.Background(), exec, entry))
	hasSeal, err := storage.NewSealService(db).HasSeal(key, "ruler", "intent")
	require.NoError(t, err)
	assert.False(t, hasSeal)

	// 3. Approve intent grants (ruler, intent) seal and emits EventSealGranted.
	// Also test empty Summary formatting ("Approve intent for edict 410" without ": ").
	require.NoError(t, db.Model(&storage.Edict{}).Where("id = ?", 410).Update("summary", "").Error)
	events = nil
	runner.waitZhengming = func(ctx context.Context, requestID string) (string, error) {
		return tools.AnswerApproveIntent, nil
	}
	require.NoError(t, runner.runThenStep(context.Background(), exec, entry))
	assert.Equal(t, "Approve intent for edict 410", capturedQuestions[0].Summary)
	hasSeal, err = storage.NewSealService(db).HasSeal(key, "ruler", "intent")
	require.NoError(t, err)
	assert.True(t, hasSeal)
	require.Len(t, events, 1)
	assert.Equal(t, storage.EventSealGranted, events[0].evType)
	assert.Equal(t, "ruler", events[0].payload["minister_id"])
	assert.Equal(t, "intent", events[0].payload["realm"])

	// 4. Cancel edict sets cancelled_at and emits EventEdictCancelled without error.
	cancelEdict := storage.Edict{ID: 411, Username: "testuser", Project: "testproject", Summary: "Cancel me", Intent: "Draft to cancel"}
	require.NoError(t, db.Create(&cancelEdict).Error)
	execCancel := &RitualExecution{
		ID: "exec-411", RitualName: "drafting", EdictID: 411, Username: "testuser", Project: "testproject", Data: storage.JSON{},
	}
	events = nil
	runner.waitZhengming = func(ctx context.Context, requestID string) (string, error) {
		return tools.AnswerCancelEdict, nil
	}
	require.NoError(t, runner.runThenStep(context.Background(), execCancel, entry))
	var reloaded storage.Edict
	require.NoError(t, db.Where("id = ?", 411).First(&reloaded).Error)
	assert.NotNil(t, reloaded.CancelledAt)
	require.Len(t, events, 1)
	assert.Equal(t, storage.EventEdictCancelled, events[0].evType)
}
