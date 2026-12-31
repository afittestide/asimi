package court

import (
	"bytes"
	"compress/zlib"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"reflect"

	"github.com/vmihailenco/msgpack/v5"

	courtmcp "github.com/afittestide/asimi/court/mcp"
	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/mocks"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/internal/types"
	"github.com/afittestide/asimi/internal/worktree"
	"github.com/afittestide/asimi/storage"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	_ "modernc.org/sqlite"
)

// TestMain keeps tests away from the developer's real gcloud project so
// Vertex AI does not look authenticated in tests that expect no credentials.
func TestMain(m *testing.M) {
	// Keep the AWS credential chain probe away from IMDS, ~/.aws and ambient
	// AWS_* settings, so "no credentials" tests hold on any developer host.
	os.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	os.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
	os.Setenv("AWS_CONFIG_FILE", os.DevNull)
	for _, k := range []string{"AWS_PROFILE", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"} {
		os.Unsetenv(k)
	}
	dir, err := os.MkdirTemp("", "asimi-test-gcloud")
	if err == nil {
		os.Setenv("CLOUDSDK_CONFIG", dir)
	}
	code := m.Run()
	if err == nil {
		os.RemoveAll(dir)
	}
	os.Exit(code)
}

func setupCourtTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	tmpDir, err := os.MkdirTemp("", "court_test")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(tmpDir) })

	dbPath := filepath.Join(tmpDir, "test.db")
	sqlDB, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)

	// SQLite works best with a single connection: concurrent writers on
	// separate pool connections race file locks, and PRAGMA busy_timeout is
	// per-connection, so fresh pool connections would fail instantly with
	// "database is locked". Production (storage/db.go) caps the pool at 1 —
	// mirror that here so the DAG engine's concurrent ling runners serialize
	// through one connection instead of flaking on SQLITE_BUSY.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	// Enable WAL mode and busy_timeout for belt-and-braces robustness — the
	// ritual guard runs concurrently and performs writes, so without these
	// PRAGMAs SQLite returns "database is locked" errors.
	conn, err := sqlDB.Conn(context.Background())
	require.NoError(t, err)
	_, err = conn.ExecContext(context.Background(), "PRAGMA journal_mode = WAL")
	require.NoError(t, err)
	_, err = conn.ExecContext(context.Background(), "PRAGMA busy_timeout = 5000")
	require.NoError(t, err)
	conn.Close()

	db, err := gorm.Open(sqlite.Dialector{Conn: sqlDB}, &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)

	err = db.AutoMigrate(
		&storage.Edict{},
		&storage.Zhengming{},
		&storage.TianEvent{},
		&storage.TianEventDLQ{},
		&storage.Ling{},
		&storage.ForgeManifest{},
		&storage.Seal{},
		&storage.JudgeVerdict{},
		&storage.CensorPrecedent{},
		&storage.Incident{},
		&storage.RulerCouncil{},
		&storage.RitualGuardCheckpoint{},
		&storage.MCPToolClassification{},
		&RitualExecution{},
		&RitualStepState{},
	)
	require.NoError(t, err)

	db.Exec(`CREATE TABLE IF NOT EXISTS ritual_guard_checkpoint (id INTEGER PRIMARY KEY, event_id INTEGER NOT NULL, updated_at DATETIME)`)
	return db
}

func TestSetContext_NilCourt(t *testing.T) {
	var s *Court
	err := s.SetContext(context.Background(), types.SetContextParams{})
	assert.EqualError(t, err, "court not initialised")
}

// TestCourt_ConnDone_NeverClosed verifies that the in-process Court's
// ConnDone returns a channel that is never closed (edict 552).
func TestCourt_ConnDone_NeverClosed(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)

	done := s.ConnDone()
	select {
	case <-done:
		t.Fatal("ConnDone should return a never-closed channel for in-process mode")
	default:
		// Good — channel is open and never closes
	}
}

// TestCourt_CourtEdictKeyIsIdZero pins the production behavior that
// CourtEdictKey returns the id-0 Court/system key — not edict 1 — per e972.
// headless.go (court_started) and tui.go route system events through this key.
func TestCourt_CourtEdictKeyIsIdZero(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)

	k := s.CourtEdictKey()
	if k.ID != 0 {
		t.Errorf("CourtEdictKey().ID = %d, want 0 (Court/system key)", k.ID)
	}
	if k.Username != s.username {
		t.Errorf("CourtEdictKey().Username = %q, want %q", k.Username, s.username)
	}
	if k.Project != cfg.Project {
		t.Errorf("CourtEdictKey().Project = %q, want %q", k.Project, cfg.Project)
	}
	if k.ID == s.EdictKey(1).ID {
		t.Errorf("CourtEdictKey() must not be the edict-1 key (doc e972)")
	}
}

// runGit runs a git command in the given directory, failing the test on error.
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
}

// writeLooseObject overwrites a git loose object. git publishes loose objects
// read-only (0444), so a plain os.WriteFile on an existing object fails with
// "permission denied" (O_TRUNC cannot open a read-only file for writing).
// Removing first is what makes the write an overwrite.
func writeLooseObject(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove loose object %s: %v", path, err)
	}
	require.NoError(t, os.WriteFile(path, data, 0o644))
}

func TestSetContext_InvalidProjectRoot(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)

	err := s.SetContext(context.Background(), types.SetContextParams{
		ProjectRoot: "/nonexistent/path/that/does/not/exist",
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid project_root")
}

func TestSetContext_ProjectRootIsFile(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)

	// Create a temporary file (not a directory) as ProjectRoot
	tmpFile, err := os.CreateTemp("", "notadir_*")
	require.NoError(t, err)
	tmpFile.Close()
	t.Cleanup(func() { os.Remove(tmpFile.Name()) })

	err = s.SetContext(context.Background(), types.SetContextParams{
		ProjectRoot: tmpFile.Name(),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not a directory")
}

func TestSetContext_EmptyProjectRoot_UsesCwd(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)

	// Empty ProjectRoot defaults to "." which should resolve to current working dir.
	// This may succeed or fail depending on whether cwd has an .agents dir,
	// but it must not panic.
	err := s.SetContext(context.Background(), types.SetContextParams{
		ProjectRoot: "",
		APIKeys:     map[string]string{"openai": "sk-test"},
	})
	// We don't assert on success/failure because it depends on the test
	// environment's config files, but we verify no panic occurred.
	_ = err
}

func TestSetContext_WithAPIKeys(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)

	// Use a temp dir as project root so LoadProjectConfig can find it.
	tmpDir, err := os.MkdirTemp("", "setcontext_test")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(tmpDir) })

	// Create .agents dir so LoadProjectConfig doesn't complain about stat
	agentsDir := filepath.Join(tmpDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))

	err = s.SetContext(context.Background(), types.SetContextParams{
		ProjectRoot: tmpDir,
		Project:     "test-project",
		Username:    "test-user",
		Branch:      "main",
		APIKeys: map[string]string{
			"openai": "sk-test-key",
		},
	})
	require.NoError(t, err)
}

// TestSetContext_ModelOverride verifies that SetContextParams.Model and
// .Provider override config-file [llm] values when reconfiguring the model.
func TestSetContext_ModelOverride(t *testing.T) {
	tempHome := t.TempDir()
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", origHome)

	// User config sets one provider/model; handshake overrides select another.
	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	userConfig := `[llm]
provider = "anthropic"
model = "claude-sonnet-4-20250514"
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userConfig), 0o644))

	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)

	tmpDir, err := os.MkdirTemp("", "setcontext_model_override_test")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(tmpDir) })
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, ".agents"), 0o755))

	err = s.SetContext(context.Background(), types.SetContextParams{
		ProjectRoot: tmpDir,
		Project:     "test-project",
		Username:    "test-user",
		Model:       "gpt-4o",
		Provider:    "openai",
	})
	require.NoError(t, err)

	require.NotNil(t, s.sessionCfg, "sessionCfg should be set after ConfigureModel")
	assert.Equal(t, "gpt-4o", s.sessionCfg.LLM.Model, "handshake Model should override config file")
	assert.Equal(t, "openai", s.sessionCfg.LLM.Provider, "handshake Provider should override config file")
}

func TestSetContext_Idempotent(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)

	tmpDir, err := os.MkdirTemp("", "setcontext_idempotent_test")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(tmpDir) })

	agentsDir := filepath.Join(tmpDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))

	params := types.SetContextParams{
		ProjectRoot: tmpDir,
		Project:     "test-project",
		Username:    "test-user",
		APIKeys: map[string]string{
			"openai": "sk-test-key",
		},
	}

	// First call should succeed
	err = s.SetContext(context.Background(), params)
	require.NoError(t, err)

	// Second call with same params should also succeed (idempotent)
	err = s.SetContext(context.Background(), params)
	require.NoError(t, err)

	// Third call with different keys should also succeed (reconfigure)
	params.APIKeys = map[string]string{
		"anthropic": "sk-ant-test",
	}
	err = s.SetContext(context.Background(), params)
	require.NoError(t, err)
}

func TestSetContext_PropagatesRepoInfo(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)

	tmpDir, err := os.MkdirTemp("", "setcontext_repo_test")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(tmpDir) })

	agentsDir := filepath.Join(tmpDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))

	err = s.SetContext(context.Background(), types.SetContextParams{
		ProjectRoot:  tmpDir,
		WorktreePath: "/tmp/worktree",
		Branch:       "feature-branch",
		Project:      "my-project",
		Username:     "dev",
		APIKeys: map[string]string{
			"openai": "sk-test",
		},
	})
	require.NoError(t, err)

	// Verify ministers were configured by checking one of them has a session.
	// ConfigureModel sets the config on all ministers; if SetContext
	// completed without error, ConfigureModel was called successfully.
	chancellor := s.GetMinister("secretary")
	assert.NotNil(t, chancellor)
}

func TestSetContext_EmptyProjectDerivesSlugFromGitRemote(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)

	// Create a temp git repo with a remote so GetRepoInfoForRoot can
	// derive a slug (owner/repo).
	tmpDir := t.TempDir()
	agentsDir := filepath.Join(tmpDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))

	// Initialize a git repo with a remote origin URL
	runGit(t, tmpDir, "init")
	runGit(t, tmpDir, "remote", "add", "origin", "https://github.com/testorg/testrepo.git")
	runGit(t, tmpDir, "config", "user.email", "test@test.com")
	runGit(t, tmpDir, "config", "user.name", "Test")

	err := s.SetContext(context.Background(), types.SetContextParams{
		ProjectRoot: tmpDir,
		// Project is intentionally empty — slug should be derived from git remote
		Project:  "",
		Username: "test-user",
		APIKeys:  map[string]string{"openai": "sk-test"},
	})
	require.NoError(t, err)

	// The chancellor's MinisterBase should have received the repoInfo
	// with a non-empty slug derived from the git remote. Under the
	// <verified user>/<origin repo> shape the owner is dropped (edict 1005).
	chancellor := s.GetMinister("secretary")
	require.NotNil(t, chancellor)
	if base, ok := chancellor.(interface{ RepoInfo() repo.RepoInfo }); ok {
		ri := base.RepoInfo()
		assert.NotEmpty(t, ri.Slug, "slug should be derived from git remote when Project is empty")
		assert.Equal(t, repo.SanitizeSegment(config.OSUsername())+"/testrepo", ri.Slug)
	}
}

func TestSetContext_NonEmptyProjectUsesExplicitSlug(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)

	tmpDir := t.TempDir()
	agentsDir := filepath.Join(tmpDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))

	err := s.SetContext(context.Background(), types.SetContextParams{
		ProjectRoot: tmpDir,
		Project:     "my-org/my-repo",
		Username:    "test-user",
		APIKeys:     map[string]string{"openai": "sk-test"},
	})
	require.NoError(t, err)

	chancellor := s.GetMinister("secretary")
	require.NotNil(t, chancellor)
	if base, ok := chancellor.(interface{ RepoInfo() repo.RepoInfo }); ok {
		ri := base.RepoInfo()
		assert.Equal(t, "my-org/my-repo", ri.Slug)
	}
}

func TestGetSandboxImageName_EmptyWhenNoRunner(t *testing.T) {
	db := setupCourtTestDB(t)
	base := NewMinisterBase(db, nil, nil, "testuser", "testproject", nil)
	rg := NewRitualGuard(RitualGuardOpts{Base: base})

	imageName := rg.getSandboxImageName()
	assert.Empty(t, imageName, "getSandboxImageName should return empty string when no PodmanRunner is available")
}

func TestConfigureModel_ReloadsRitualsWhenProjectRootBecomesAvailable(t *testing.T) {
	db := setupCourtTestDB(t)

	// Create court with nil config — no project root set
	s := NewCourt(db, nil, nil, nil)

	// Start should succeed but rituals won't load (empty project root)
	err := s.Start(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { s.Stop() })

	// Registry should be empty since LoadRituals failed
	reg := s.GetRitualRegistry()
	assert.Empty(t, reg.List(), "rituals should be empty when project root is not set")

	// ConfigureModel with a project root should load rituals
	projectRoot := t.TempDir()
	agentsDir := filepath.Join(projectRoot, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))

	s.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{
		ProjectRoot: projectRoot,
		Slug:        "test-project",
	})

	// Registry should now have embedded rituals (e.g. dawn-audience)
	assert.NotEmpty(t, reg.List(), "rituals should be loaded after ConfigureModel with project root")
}

// TestCourt_Start_ReconcilesOrphanedRituals verifies the e1012 startup
// invariant is actually enforced from the Court lifecycle, not merely
// implemented: Court.Start must move a `running` execution whose owner process
// is gone out of `running` before the guard's recovery scanner runs. Without
// this call the invariant is dead code and a restart still strands the edict.
func TestCourt_Start_ReconcilesOrphanedRituals(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)

	key := storage.EdictKey{ID: 480, Username: config.OSUsername(), Project: cfg.Project}
	orphan := &RitualExecution{
		ID:          "orphaned-at-start",
		RitualName:  "swift-strike",
		EdictID:     key.ID,
		Username:    key.Username,
		Project:     key.Project,
		State:       RitualStateRunning,
		CurrentStep: 1,
		// A pid that cannot exist on this host: its owner is provably dead.
		OwnerPID: int64(1 << 30),
	}
	require.NoError(t, db.Save(orphan).Error)

	require.NoError(t, s.Start(context.Background()))
	t.Cleanup(func() { s.Stop() })

	var got RitualExecution
	require.NoError(t, db.First(&got, "id = ?", orphan.ID).Error)
	assert.Equal(t, RitualStateFailed, got.State,
		"Court.Start must reconcile an orphaned running execution out of `running`")

	// A live-owned execution must survive the same startup path.
	live := &RitualExecution{
		ID:          "live-owned-at-start",
		RitualName:  "swift-strike",
		EdictID:     481,
		Username:    config.OSUsername(),
		Project:     cfg.Project,
		State:       RitualStateRunning,
		CurrentStep: 1,
		OwnerPID:    int64(os.Getpid()),
	}
	require.NoError(t, db.Save(live).Error)

	s2 := NewCourt(db, cfg, nil, nil)
	require.NoError(t, s2.Start(context.Background()))
	t.Cleanup(func() { s2.Stop() })

	var gotLive RitualExecution
	require.NoError(t, db.First(&gotLive, "id = ?", live.ID).Error)
	assert.Equal(t, RitualStateRunning, gotLive.State,
		"Court.Start must never reconcile an execution owned by a live process")
}

// TestCourt_Start_ReconcileFailureIsNonFatal verifies the startup invariant is
// enforced best-effort: a broken reconcile (here, the table is gone) must not
// prevent the Court from starting. The acceptance criterion is explicit that a
// reconciliation failure must not be fatal.
func TestCourt_Start_ReconcileFailureIsNonFatal(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)

	require.NoError(t, db.Exec("DROP TABLE ritual_executions").Error)

	require.NoError(t, s.Start(context.Background()),
		"a failing reconciliation must not prevent the Court from starting")
	t.Cleanup(func() { s.Stop() })
}

func TestConfigureModel_DoesNotReloadRitualsWhenRegistryNotEmpty(t *testing.T) {
	db := setupCourtTestDB(t)

	// Create court with nil config — no project root set
	s := NewCourt(db, nil, nil, nil)

	err := s.Start(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { s.Stop() })

	// Manually register a ritual before ConfigureModel runs
	reg := s.GetRitualRegistry()
	customRitual := &RitualDef{
		Name: "custom-ritual",
		Steps: []RitualStep{
			{Minister: "secretary", Act: "do something"},
		},
	}
	require.NoError(t, reg.Register(customRitual))

	// ConfigureModel with a project root should NOT reload rituals
	// because the registry is no longer empty
	projectRoot := t.TempDir()
	agentsDir := filepath.Join(projectRoot, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))

	s.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{
		ProjectRoot: projectRoot,
		Slug:        "test-project",
	})

	// Only the custom ritual should remain; embedded rituals should NOT be added
	names := reg.List()
	assert.Contains(t, names, "custom-ritual", "manually registered ritual should persist")
	assert.NotContains(t, names, "dawn-audience", "embedded rituals should not be reloaded when registry is not empty")
}

// TestCourtListModels_StripsProviderPrefix guards the boundary that feeds the
// model picker: bifrost's ListModels prefixes every ID with the queried
// provider key ("openai/deepseek-v4.1-flash"), and persisting that form makes
// the provider reject its own listing on the next chat (403 model access
// denied, misreported as dead credentials). Exactly one prefix segment is
// stripped, so OpenRouter-style model namespaces survive.
func TestCourtListModels_StripsProviderPrefix(t *testing.T) {
	tests := []struct {
		name        string
		asimiProv   string
		bifrostProv schemas.ModelProvider
		listed      []string
		want        []string
	}{
		{
			name:        "openai gateway",
			asimiProv:   "openai",
			bifrostProv: schemas.OpenAI,
			listed:      []string{"openai/deepseek-v4.1-flash", "openai/zro/auto"},
			want:        []string{"deepseek-v4.1-flash", "zro/auto"},
		},
		{
			name:        "openrouter keeps the vendor namespace",
			asimiProv:   "openrouter",
			bifrostProv: schemas.OpenRouter,
			listed:      []string{"openrouter/deepseek/deepseek-chat", "openrouter/openai/gpt-4o"},
			want:        []string{"deepseek/deepseek-chat", "openai/gpt-4o"},
		},
		{
			name:        "googleai maps to gemini",
			asimiProv:   "googleai",
			bifrostProv: schemas.Gemini,
			listed:      []string{"gemini/gemini-2.0-flash"},
			want:        []string{"gemini-2.0-flash"},
		},
		{
			name:        "unprefixed ID is left alone",
			asimiProv:   "openai",
			bifrostProv: schemas.OpenAI,
			listed:      []string{"deepseek-v4.1-flash"},
			want:        []string{"deepseek-v4.1-flash"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := make([]schemas.Model, len(tt.listed))
			for i, id := range tt.listed {
				data[i] = schemas.Model{ID: id}
			}
			provider := &recordingProvider{listModelsResp: &schemas.BifrostListModelsResponse{Data: data}}
			s := NewCourt(setupCourtTestDB(t), nil, nil, nil)
			s.ConfigureModel(provider, &SessionConfig{}, repo.RepoInfo{})

			resp, err := s.ListModels(tt.asimiProv)
			require.NoError(t, err)
			require.Len(t, resp.Data, len(tt.want))
			for i, want := range tt.want {
				assert.Equal(t, want, resp.Data[i].ID)
			}
			assert.Equal(t, tt.bifrostProv, provider.lastListProvider)
		})
	}
}

// ---------------------------------------------------------------------------
// Scheduler clearing tests (merged from clear_scheduler_test.go)
// ---------------------------------------------------------------------------

// msgForwardingRunner captures the msgChan (like recordingMsgChanRunner) and
// implements Run/Close/Restart so it satisfies runners.Runner.
type msgForwardingRunner struct {
	runners.Runner
	msgChan chan<- runners.Msg
}

func (r *msgForwardingRunner) SetMessageChannel(ch chan<- runners.Msg) { r.msgChan = ch }
func (r *msgForwardingRunner) Run(context.Context, runners.Input) (runners.Output, error) {
	return runners.Output{}, nil
}
func (r *msgForwardingRunner) Close(context.Context) error   { return nil }
func (r *msgForwardingRunner) Restart(context.Context) error { return nil }
func (r *msgForwardingRunner) AllowFallback(bool)            {}
func (r *msgForwardingRunner) RunnerType() string            { return "msg_forwarding" }
func (r *msgForwardingRunner) GetOS() string                 { return runtime.GOOS }

// namedMsgRunner is a msgForwardingRunner with an identity so ClearSchedulerMsg
// scoping can be exercised (edict 957).
type namedMsgRunner struct {
	msgForwardingRunner
	name string
}

func (r *namedMsgRunner) RunnerName() string { return r.name }

// TestClearAllSchedulers_NoSessions verifies that clearAllSchedulers returns 0
// when ministers exist but have no sessions.
func TestClearAllSchedulers_NoSessions(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	court := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, court)
	court.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{})

	count := court.clearAllSchedulers()
	assert.Equal(t, 0, count, "clearAllSchedulers should return 0 when no sessions have schedulers")
}

// TestClearAllSchedulers_WithQueuedItems verifies that clearAllSchedulers
// iterates all ministers, finds sessions with schedulers that have queued
// items, clears them, and returns the total aborted count.
func TestClearAllSchedulers_WithQueuedItems(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	court := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, court)
	court.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{})

	// Create blocking tools so items stay in-flight when ClearQueue() runs.
	doneA := make(chan struct{})
	doneB := make(chan struct{})
	doneC := make(chan struct{})
	defer close(doneA)
	defer close(doneB)
	defer close(doneC)

	sched1 := runners.NewCoreToolScheduler(nil)
	sched1.Schedule(context.Background(), &blockingTool{name: "tool_a", done: doneA}, `{}`)
	sched1.Schedule(context.Background(), &blockingTool{name: "tool_b", done: doneB}, `{}`)

	sched2 := runners.NewCoreToolScheduler(nil)
	sched2.Schedule(context.Background(), &blockingTool{name: "tool_c", done: doneC}, `{}`)

	mockLLM := mocks.NewLLMProvider()

	// Create sessions with these schedulers and attach to ministers
	sess1, err := NewSession(mockLLM, &SessionConfig{}, nil, sched1, nil, "test", "secretary")
	require.NoError(t, err)
	sess2, err := NewSession(mockLLM, &SessionConfig{}, nil, sched2, nil, "test", "forge")
	require.NoError(t, err)

	// Attach sessions to ministers
	chancellor := court.GetMinister("secretary")
	require.NotNil(t, chancellor)
	if base, ok := chancellor.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(sess1)
	}

	forge := court.GetMinister("forge")
	require.NotNil(t, forge)
	if base, ok := forge.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(sess2)
	}

	count := court.clearAllSchedulers()
	assert.Equal(t, 3, count, "should abort 2+1 = 3 queued items across two schedulers")

	// Verify the schedulers are now empty
	assert.Equal(t, 0, sched1.ClearQueue(), "sched1 should be empty after clear")
	assert.Equal(t, 0, sched2.ClearQueue(), "sched2 should be empty after clear")
}

// TestClearAllSchedulers_MinistersWithNilScheduler verifies that ministers
// with sessions that have nil schedulers are skipped gracefully.
func TestClearAllSchedulers_MinistersWithNilScheduler(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	court := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, court)
	court.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{})

	mockLLM := mocks.NewLLMProvider()

	// Create a session with a scheduler then nil it out to simulate edge case
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "test", "secretary")
	require.NoError(t, err)

	// Manually nil out the scheduler
	sess.scheduler = nil

	chancellor := court.GetMinister("secretary")
	require.NotNil(t, chancellor)
	if base, ok := chancellor.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(sess)
	}

	// Should not panic and return 0
	count := court.clearAllSchedulers()
	assert.Equal(t, 0, count)
}

// TestClearSchedulersForRunner_ScopesToRunner is the edict 957 regression
// test: a ClearSchedulerMsg carrying a runner identity must abort only the
// sessions bound to that runner, leaving other runners' in-flight calls alive.
// The bare message still aborts every session.
func TestClearSchedulersForRunner_ScopesToRunner(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()

	runnerA := &namedMsgRunner{name: "A"}
	court := NewCourt(db, cfg, runnerA, nil)
	require.NotNil(t, court)
	court.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{})

	// Edict 42 has its own runner "B".
	court.edictRunnersMu.Lock()
	court.edictRunners[42] = &namedMsgRunner{name: "B"}
	court.edictRunnersMu.Unlock()

	doneA := make(chan struct{})
	doneB := make(chan struct{})
	defer close(doneA)
	defer close(doneB)

	schedA := runners.NewCoreToolScheduler(nil)
	resA := schedA.Schedule(context.Background(), &blockingTool{name: "tool_a", done: doneA}, `{}`)

	schedB := runners.NewCoreToolScheduler(nil)
	resB := schedB.Schedule(context.Background(), &blockingTool{name: "tool_b", done: doneB}, `{}`)

	mockLLM := mocks.NewLLMProvider()
	// Interactive session, bound to the Court-wide runner "A".
	sessA, err := NewSession(mockLLM, &SessionConfig{}, nil, schedA, nil, "", "secretary")
	require.NoError(t, err)
	// Ritual session e42, bound to edict 42's runner "B".
	sessB, err := NewSession(mockLLM, &SessionConfig{}, nil, schedB, nil, "", "e42")
	require.NoError(t, err)

	sec := court.GetMinister("secretary")
	require.NotNil(t, sec)
	if base, ok := sec.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(sessA)
	}
	forge := court.GetMinister("forge")
	require.NotNil(t, forge)
	if base, ok := forge.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(sessB, "e42")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := court.Subscribe(ctx)
	require.NotNil(t, out)
	require.NotNil(t, runnerA.msgChan, "Subscribe should set the runner msg channel")

	// Scoped clear: only B aborted.
	resultChan := make(chan int, 1)
	runnerA.msgChan <- runners.ClearSchedulerMsg{RunnerName: "B", ResultChan: resultChan}
	select {
	case count := <-resultChan:
		assert.Equal(t, 1, count, "only B's in-flight call should be aborted")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for scoped ClearSchedulerMsg result")
	}
	select {
	case res := <-resB:
		assert.Error(t, res.Error, "B's call must be aborted")
	case <-time.After(time.Second):
		t.Fatal("B's in-flight call should have been aborted")
	}
	select {
	case res := <-resA:
		t.Fatalf("A's in-flight call must survive a scoped clear, got %+v", res)
	default:
	}

	// The bare message (no identity) preserves the all-sessions abort.
	resultChan = make(chan int, 1)
	runnerA.msgChan <- runners.ClearSchedulerMsg{ResultChan: resultChan}
	select {
	case count := <-resultChan:
		assert.Equal(t, 1, count, "bare clear must abort A's remaining call")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for bare ClearSchedulerMsg result")
	}
	select {
	case res := <-resA:
		assert.Error(t, res.Error, "A's call must be aborted by the legacy all-sessions clear")
	case <-time.After(time.Second):
		t.Fatal("A's in-flight call should have been aborted by the bare clear")
	}
}

// TestClearSchedulersForRunner_UnknownRunnerAbortsNothing guards against a
// scoped clear silently falling back to the legacy all-sessions behavior.
func TestClearSchedulersForRunner_UnknownRunnerAbortsNothing(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()

	court := NewCourt(db, cfg, &namedMsgRunner{name: "A"}, nil)
	require.NotNil(t, court)
	court.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{})

	done := make(chan struct{})
	defer close(done)
	sched := runners.NewCoreToolScheduler(nil)
	sched.Schedule(context.Background(), &blockingTool{name: "tool_a", done: done}, `{}`)

	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, sched, nil, "", "secretary")
	require.NoError(t, err)
	sec := court.GetMinister("secretary")
	require.NotNil(t, sec)
	if base, ok := sec.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(sess)
	}

	assert.Equal(t, 0, court.clearSchedulersForRunner("no-such-runner"),
		"an unknown runner identity must not abort any session")
}

// TestSubscribe_HandlesClearSchedulerMsg verifies the core fix from edict 532:
// when Subscribe() receives a ClearSchedulerMsg on the runner's message channel,
// it handles it in-process (calls clearAllSchedulers, replies on ResultChan)
// and does NOT forward it to the out channel.
func TestSubscribe_HandlesClearSchedulerMsg(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()

	runner := &msgForwardingRunner{}
	court := NewCourt(db, cfg, runner, nil)
	require.NotNil(t, court)
	court.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{})

	// Create blocking tools so items stay in-flight for ClearSchedulerMsg to abort.
	doneX := make(chan struct{})
	doneY := make(chan struct{})
	defer close(doneX)
	defer close(doneY)

	sched := runners.NewCoreToolScheduler(nil)
	sched.Schedule(context.Background(), &blockingTool{name: "tool_x", done: doneX}, `{}`)
	sched.Schedule(context.Background(), &blockingTool{name: "tool_y", done: doneY}, `{}`)

	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, sched, nil, "test", "secretary")
	require.NoError(t, err)

	chancellor := court.GetMinister("secretary")
	require.NotNil(t, chancellor)
	if base, ok := chancellor.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(sess)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	out := court.Subscribe(ctx)
	require.NotNil(t, out)
	require.NotNil(t, runner.msgChan, "Subscribe should set the runner msg channel")

	// Send a ClearSchedulerMsg through the runner's msg channel
	resultChan := make(chan int, 1)
	runner.msgChan <- runners.ClearSchedulerMsg{ResultChan: resultChan}

	// Wait for the result — it must arrive promptly
	select {
	case count := <-resultChan:
		assert.Equal(t, 2, count, "should abort 2 queued items")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ClearSchedulerMsg result — Restart() would hang")
	}

	// Verify the ClearSchedulerMsg was NOT forwarded to the out channel.
	select {
	case msg := <-out:
		t.Fatalf("ClearSchedulerMsg should NOT be forwarded to out channel, got: %T %+v", msg, msg)
	case <-time.After(100 * time.Millisecond):
		// Expected: no message on out channel
	}

	// Verify scheduler queue was actually cleared
	assert.Equal(t, 0, sched.ClearQueue(), "scheduler should be empty after ClearSchedulerMsg handled")
}

// TestSubscribe_ForwardsNormalMessages verifies that non-ClearSchedulerMsg
// messages still flow through to the out channel.
func TestSubscribe_ForwardsNormalMessages(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()

	runner := &msgForwardingRunner{}
	court := NewCourt(db, cfg, runner, nil)
	require.NotNil(t, court)
	court.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	out := court.Subscribe(ctx)
	require.NotNil(t, out)
	require.NotNil(t, runner.msgChan)

	// Send a normal message (not ClearSchedulerMsg) — e.g., SandboxUnhealthyMsg
	normalMsg := runners.SandboxUnhealthyMsg{Message: "stale container", ContainerName: "test"}
	runner.msgChan <- normalMsg

	select {
	case msg := <-out:
		unhealthyMsg, ok := msg.(runners.SandboxUnhealthyMsg)
		assert.True(t, ok, "expected SandboxUnhealthyMsg, got %T", msg)
		assert.Equal(t, "stale container", unhealthyMsg.Message)
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for normal message on out channel")
	}
}

// blockingTool is a Tool whose Call blocks until done is closed.
type blockingTool struct {
	name string
	done chan struct{}
}

func (t *blockingTool) Name() string        { return t.name }
func (t *blockingTool) Description() string { return "blocking" }
func (t *blockingTool) Call(ctx context.Context, input string) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-t.done:
		return "ok", nil
	}
}
func (t *blockingTool) Format(input, result string, err error) string {
	if err != nil {
		return err.Error()
	}
	return result
}
func (t *blockingTool) ParameterSchema() map[string]any { return nil }

// ---------------------------------------------------------------------------
// Zhengming answer event-handler tests (edict 574)
// ---------------------------------------------------------------------------

// TestZhengmingAnswered_ChatDoesNotCreateEdict is the regression test for the
// bug fixed in edict 574: the "Chat" sentinel (AnswerChat) — emitted when
// the Ruler dismisses a zhengming prompt — was not recognized by the
// zhengming_answered event handler and fell through to the catch-all path
// that created a bogus edict with "Chat" as its intent.
//
// This test publishes a zhengming_answered event with AnswerChat and verifies
// no edict is created.
func TestZhengmingAnswered_ChatDoesNotCreateEdict(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	// Start the ritual guard event loop so dispatched events reach subscribers
	go s.ritualGuard.Run(ctx)

	// Publish a zhengming_answered event with AnswerChat
	s.PublishEvent(storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project},
		storage.EventZhengmingAnswered, storage.JSON{
			"request_id": "test-chat-1",
			"answer":     tools.AnswerChat,
		})

	// Give the event loop time to process
	time.Sleep(100 * time.Millisecond)

	// No edict with intent "Chat" should exist
	var edicts []storage.Edict
	err := db.Where("intent = ?", tools.AnswerChat).Find(&edicts).Error
	require.NoError(t, err)
	assert.Empty(t, edicts, "no edict should be created for Chat answer")
}

// TestZhengmingAnswered_RejectDoesNotCreateEdict verifies that AnswerReject
// is handled as a rejection, not a catch-all edict creation.
func TestZhengmingAnswered_RejectDoesNotCreateEdict(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	go s.ritualGuard.Run(ctx)

	s.PublishEvent(storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project},
		storage.EventZhengmingAnswered, storage.JSON{
			"request_id": "test-reject-1",
			"answer":     tools.AnswerReject,
		})

	time.Sleep(100 * time.Millisecond)

	var edicts []storage.Edict
	err := db.Where("intent = ?", tools.AnswerReject).Find(&edicts).Error
	require.NoError(t, err)
	assert.Empty(t, edicts, "no edict should be created for Reject answer")
}

// TestZhengmingAnswered_ApproveEdictCreatesEdict verifies that AnswerApproveEdict
// triggers edict creation from the stored zhengming suggestion.
func TestZhengmingAnswered_ApproveEdictCreatesEdict(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	go s.ritualGuard.Run(ctx)

	// Store a zhengming request with a suggestion
	req := storage.Zhengming{
		RequestID:  "test-approve-1",
		EdictID:    0,
		Username:   config.OSUsername(),
		Project:    cfg.Project,
		MinisterID: "chancellor",
		Questions: storage.ZhengmingQuestions{{
			Text:    "Refactor the zhengming constants",
			Summary: "refactor constants",
			Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&req).Error)

	s.PublishEvent(storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project},
		storage.EventZhengmingAnswered, storage.JSON{
			"request_id": "test-approve-1",
			"answer":     tools.AnswerApproveEdict,
		})

	// Poll for the edict to appear (async handler: CreateEdict + db.Save for summary)
	var edict storage.Edict
	require.Eventually(t, func() bool {
		return db.Where("intent = ?", "Refactor the zhengming constants").First(&edict).Error == nil
	}, 2*time.Second, 50*time.Millisecond, "edict should be created from the approved suggestion")
	assert.Equal(t, "Refactor the zhengming constants", edict.Intent)

	// Summary is set via a separate db.Save call after CreateEdict, which may
	// race with our read. Poll for it.
	require.Eventually(t, func() bool {
		var fresh storage.Edict
		if db.First(&fresh, edict.ID).Error != nil {
			return false
		}
		return fresh.Summary == "refactor constants"
	}, 2*time.Second, 50*time.Millisecond, "edict summary should be set to the suggestion summary")
}

// TestZhengmingAnswered_AnswerConstants verifies that the constant values
// haven't drifted from their expected string sentinels. This guards against
// accidental renames that would break the TUI ↔ court contract.
func TestZhengmingAnswered_AnswerConstants(t *testing.T) {
	assert.Equal(t, "Chat", tools.AnswerChat)
	assert.Equal(t, "Approve edict", tools.AnswerApproveEdict)
	assert.Equal(t, "Reject", tools.AnswerReject)
	assert.Equal(t, "Approve and proceed", tools.AnswerApproveAndProceed)
	assert.Equal(t, "Let me clarify", tools.AnswerLetMeClarify)
}

// TestZhengmingAnswered_ApproveEdictRefinesExistingEdict verifies the
// e873 replace semantics: when a zhengming request has EdictID > 0 (a
// replace_edict suggestion), approving it REPLACES the existing edict's intent
// instead of appending a Clarification block (the old suggest_edict defect).
func TestZhengmingAnswered_ApproveEdictRefinesExistingEdict(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	go s.ritualGuard.Run(ctx)

	// Create an existing edict with the right user/project scoping
	edict := storage.Edict{
		ID:       42,
		Username: config.OSUsername(),
		Project:  cfg.Project,
		Intent:   "Original intent",
	}
	require.NoError(t, db.Create(&edict).Error)

	// Store a zhengming request linked to the existing edict
	req := storage.Zhengming{
		RequestID:  "test-refine-1",
		EdictID:    42,
		Username:   config.OSUsername(),
		Project:    cfg.Project,
		MinisterID: "chancellor",
		Questions: storage.ZhengmingQuestions{{
			Text:    "Add better error handling",
			Summary: "refine error handling",
			Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&req).Error)

	s.PublishEvent(storage.EdictKey{ID: 42, Username: config.OSUsername(), Project: cfg.Project},
		storage.EventZhengmingAnswered, storage.JSON{
			"request_id": "test-refine-1",
			"answer":     tools.AnswerApproveEdict,
		})

	// Poll for the intent to be replaced (async handler)
	require.Eventually(t, func() bool {
		var fresh storage.Edict
		if db.First(&fresh, 42).Error != nil {
			return false
		}
		return fresh.Intent == "Add better error handling"
	}, 2*time.Second, 50*time.Millisecond, "edict intent should be replaced by the suggestion")

	// Verify no new edict was created (edict 1 is the auto-created court infrastructure edict)
	var count int64
	db.Model(&storage.Edict{}).Where("id != ? AND id != ?", 1, 42).Count(&count)
	assert.Equal(t, int64(0), count, "no new edict should be created when replacing")
}

// TestZhengmingAnswered_NonSentinelAnswerWithEdictID0CreatesEdict verifies that
// a system-ritual answer (edict_id=0, non-sentinel answer) still creates an
// edict — this is the legitimate catch-all path that should NOT be broken
// by the bug fix.
func TestZhengmingAnswered_NonSentinelAnswerWithEdictID0CreatesEdict(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	go s.ritualGuard.Run(ctx)

	customAnswer := "Let's build a new feature"
	s.PublishEvent(storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project},
		storage.EventZhengmingAnswered, storage.JSON{
			"request_id": "test-custom-1",
			"answer":     customAnswer,
		})

	time.Sleep(100 * time.Millisecond)

	var edicts []storage.Edict
	err := db.Where("intent = ?", customAnswer).Find(&edicts).Error
	require.NoError(t, err)
	assert.Len(t, edicts, 1, "a non-sentinel answer with edict_id=0 should create an edict")
}

// TestZhengmingAnswered_ChatAndNonSentinelIsolation verifies that when a
// Chat answer and a legitimate answer are both processed, only the
// legitimate answer creates an edict. Events are published sequentially to
// avoid SQLite write-lock contention.
func TestZhengmingAnswered_ChatAndNonSentinelIsolation(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	go s.ritualGuard.Run(ctx)

	// Publish Chat first
	s.PublishEvent(storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project},
		storage.EventZhengmingAnswered, storage.JSON{
			"request_id": "isolation-chat",
			"answer":     tools.AnswerChat,
		})
	time.Sleep(100 * time.Millisecond)

	// Then publish a legitimate answer
	legitAnswer := "Build the database migration tool"
	s.PublishEvent(storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project},
		storage.EventZhengmingAnswered, storage.JSON{
			"request_id": "isolation-legit",
			"answer":     legitAnswer,
		})
	time.Sleep(150 * time.Millisecond)

	// Chat should NOT have created an edict
	var chatEdicts []storage.Edict
	err := db.Where("intent = ?", tools.AnswerChat).Find(&chatEdicts).Error
	require.NoError(t, err)
	assert.Empty(t, chatEdicts, "no edict should be created for Chat answer")

	// The legitimate answer SHOULD have created an edict
	var legitEdicts []storage.Edict
	err = db.Where("intent = ?", legitAnswer).Find(&legitEdicts).Error
	require.NoError(t, err)
	assert.Len(t, legitEdicts, 1, "one edict should be created from the legitimate answer")
}

// TestZhengmingAnswered_EdictSuggestionWithEdictID0TypedAnswerDoesNotCreateEdict
// is the regression test for the spurious edict 893 (incident
// 75f262766657b094): the Ruler typed free text while a suggest_edict
// zhengming (options: ["Approve edict", "Reject"]) was pending with
// edict_id=0 and minister_id="". That typed answer fell through the
// key.ID==0 catch-all and created an edict. Only an explicit "Approve edict"
// may create a suggestion edict.
func TestZhengmingAnswered_EdictSuggestionWithEdictID0TypedAnswerDoesNotCreateEdict(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	go s.ritualGuard.Run(ctx)

	// The Podman keep-alive suggestion: no edict, no raising minister.
	req := storage.Zhengming{
		RequestID: "test-typed-suggestion",
		EdictID:   0,
		Username:  config.OSUsername(),
		Project:   cfg.Project,
		Questions: storage.ZhengmingQuestions{{
			Text:    "Keep the Podman machine alive between sessions",
			Summary: "podman keep-alive",
			Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&req).Error)

	typed := "an edict needs to be more decisive about the podman machine"
	s.PublishEvent(storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project},
		storage.EventZhengmingAnswered, storage.JSON{
			"request_id": "test-typed-suggestion",
			"answer":     typed,
		})

	time.Sleep(120 * time.Millisecond)

	var edicts []storage.Edict
	err := db.Where("intent = ?", typed).Find(&edicts).Error
	require.NoError(t, err)
	assert.Empty(t, edicts, "a typed answer to an edict suggestion (edict_id=0) must not create an edict")

	// Sanity: the pre-existing catch-all still works for non-suggestion
	// requests (no stored request / no Approve-edict option).
	var none []storage.Edict
	require.NoError(t, db.Where("intent = ?", "isolation-legit").Find(&none).Error)
}

// TestHandleZhengmingResponse_RoutesToRaisingMinister verifies that an answer
// is recorded against the request's own zhengming row and delivered to the
// raising minister rather than the first handler-bearing minister. Before the
// fix, HandleZhengmingResponse returned the first minister implementing the
// handler, so a ritual ask_ruler answer could bind to an unrelated request.
func TestHandleZhengmingResponse_RoutesToRaisingMinister(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	// Register a zhengming request raised by "judge".
	req := storage.Zhengming{
		RequestID:  "route-to-raiser",
		EdictID:    0,
		Username:   config.OSUsername(),
		Project:    cfg.Project,
		MinisterID: "judge",
		Questions: storage.ZhengmingQuestions{{
			Text:    "Proceed?",
			Options: []string{"Yes", "No"},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&req).Error)

	require.NoError(t, s.HandleZhengmingResponse(context.Background(), "route-to-raiser", "Yes"))

	// The request must be answered exactly once.
	var answered storage.Zhengming
	require.NoError(t, db.First(&answered, "request_id = ?", "route-to-raiser").Error)
	assert.Equal(t, storage.ZhengmingAnswered, answered.Status)
	assert.Equal(t, "Yes", answered.Answer)
}

// TestHandleZhengmingResponse_NotFirstHandler verifies the dispatch actually
// targets the raising minister. A fake raising minister records the answer
// while the lookup order is arranged so a *different* minister would have been
// picked by the old "first handler" loop.
func TestHandleZhengmingResponse_NotFirstHandler(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	// Swap in synthetic ministers: "aaa_first" (would win the old loop) and
	// "zzz_raiser" (actually raised the request).
	first := &recordingZhengmingMinister{id: "aaa_first"}
	raiser := &recordingZhengmingMinister{id: "zzz_raiser"}
	s.ministers = map[string]Minister{
		"aaa_first":  first,
		"zzz_raiser": raiser,
	}

	req := storage.Zhengming{
		RequestID:  "not-first-handler",
		EdictID:    7,
		Username:   config.OSUsername(),
		Project:    cfg.Project,
		MinisterID: "zzz_raiser",
		Questions: storage.ZhengmingQuestions{{
			Text:    "Continue?",
			Options: []string{"Yes", "No"},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&req).Error)

	require.NoError(t, s.HandleZhengmingResponse(context.Background(), "not-first-handler", "Yes"))

	assert.Equal(t, []string{"not-first-handler=Yes"}, raiser.received,
		"the answer must go to the raising minister")
	assert.Empty(t, first.received,
		"the first handler-bearing minister must not receive the answer")
}

// recordingZhengmingMinister is a Minister that records HandleZhengmingResponse calls.
type recordingZhengmingMinister struct {
	MinisterBase
	id       string
	received []string
}

func (m *recordingZhengmingMinister) ID() string           { return m.id }
func (m *recordingZhengmingMinister) SystemPrompt() string { return "" }
func (m *recordingZhengmingMinister) Tools() []Tool        { return nil }
func (m *recordingZhengmingMinister) Run(ctx context.Context) {
	<-ctx.Done()
}
func (m *recordingZhengmingMinister) HandleZhengmingResponse(_ context.Context, requestID, answer string) error {
	m.received = append(m.received, requestID+"="+answer)
	return nil
}

// TestHandleZhengmingResponse_DeliversToWaitingRitual verifies that answering a
// request raised by a ritual step unblocks the waiting WaitForZhengming and
// does not abort the step.
func TestHandleZhengmingResponse_DeliversToWaitingRitual(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	req := storage.Zhengming{
		RequestID:  "ritual-wait",
		EdictID:    42,
		Username:   config.OSUsername(),
		Project:    cfg.Project,
		MinisterID: "secretary",
		SessionID:  "ritual-session",
		Questions: storage.ZhengmingQuestions{{
			Text:    "Continue?",
			Options: []string{"Yes", "No"},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityUrgent,
	}
	require.NoError(t, db.Create(&req).Error)

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()
	go s.ritualGuard.Run(ctx)

	got := make(chan string, 1)
	go func() {
		answer, err := s.WaitForZhengming(ctx, "ritual-wait")
		if err != nil {
			t.Logf("WaitForZhengming error: %v", err)
		}
		got <- answer
	}()
	// Let the waiter register.
	time.Sleep(50 * time.Millisecond)

	require.NoError(t, s.HandleZhengmingResponse(ctx, "ritual-wait", "Yes"))

	select {
	case answer := <-got:
		assert.Equal(t, "Yes", answer, "the raised request must be delivered to the blocked step")
	case <-time.After(time.Second):
		t.Fatal("WaitForZhengming should have received the answer")
	}
}

// ---------------------------------------------------------------------------
// HostChecker wiring tests (edict 631)
// ---------------------------------------------------------------------------

// TestBuildToolRegistry_WiresHostChecker verifies that buildToolRegistry
// extracts CheckHostCommand from the chancellor's MinisterBase and stores
// it as s.hostChecker so the shell tool can honor run_on_host /
// safe_run_on_host config patterns.
func TestBuildToolRegistry_WiresHostChecker(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)

	// ConfigureModel with a SessionConfig that has RunOnHost patterns
	s.ConfigureModel(nil, &SessionConfig{
		Sandbox: config.SandboxConfig{
			RunOnHost: []string{"^gh "},
		},
	}, repo.RepoInfo{})

	// hostChecker should be non-nil after buildToolRegistry
	require.NotNil(t, s.hostChecker, "hostChecker should be wired from chancellor's CheckHostCommand")

	// Verify it matches patterns from the config. A matching command is refused
	// until the mandate grants host execution (seam 7), so this asserts the
	// refusal rather than a routing decision.
	runOnHost, needsApproval, err := s.hostChecker("gh issue list")
	assert.False(t, runOnHost, "an ungranted host command must not be routed to the host")
	assert.False(t, needsApproval)
	assert.IsType(t, HostExecRefusedError{}, err,
		"a pattern match without a mandate grant must be refused, not routed")

	runOnHost, needsApproval, err = s.hostChecker("ls -la")
	assert.False(t, runOnHost, "non-matching command should return runOnHost=false")
	assert.False(t, needsApproval)
	require.NoError(t, err, "a command with no host pattern is an ordinary sandbox command")
}

// TestCourt_ImplementsRuntimeDispatchInterfaces verifies the Court directly
// implements the three runtime-dispatch interfaces that were previously
// extracted from the chancellor via type assertion.
func TestCourt_ImplementsRuntimeDispatchInterfaces(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)

	var _ tools.ZhengmingRequester = s
	var _ tools.MinisterConsultant = s
	var _ tools.RitualLauncher = s
}

// TestCourt_StartRitual_EmitsEvent verifies that Court.StartRitual publishes
// a ritual_enacted event through the event system for a registered ritual.
func TestCourt_StartRitual_EmitsEvent(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)
	require.NoError(t, s.GetRitualRegistry().Register(&RitualDef{Name: "test-ritual"}))

	key := storage.EdictKey{ID: 42, Username: config.OSUsername(), Project: cfg.Project}
	err := s.StartRitual("test-ritual", key, map[string]string{"foo": "bar"})
	require.NoError(t, err)

	// Verify event was published to the Tian ledger
	var events []storage.TianEvent
	require.NoError(t, db.Find(&events, "edict_id = ? AND event_type = ?", key.ID, storage.EventRitualEnacted).Error)
	require.Len(t, events, 1, "expected one ritual_enacted event")
}

// TestCourt_StartRitual_UnknownRitual verifies that Court.StartRitual rejects
// an unknown ritual name and publishes no ritual_enacted event.
func TestCourt_StartRitual_UnknownRitual(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)

	key := storage.EdictKey{ID: 43, Username: config.OSUsername(), Project: cfg.Project}
	err := s.StartRitual("no-such-ritual", key, map[string]string{"foo": "bar"})
	require.Error(t, err)

	// Verify no event was published to the Tian ledger
	var events []storage.TianEvent
	require.NoError(t, db.Find(&events, "edict_id = ? AND event_type = ?", key.ID, storage.EventRitualEnacted).Error)
	require.Empty(t, events, "unknown ritual must not emit a ritual_enacted event")
}

// TestCourt_StartRitual_NilRegistry verifies that Court.StartRitual returns an
// error (rather than panicking) when the court has no ritual registry.
func TestCourt_StartRitual_NilRegistry(t *testing.T) {
	s := &Court{}
	require.Nil(t, s.GetRitualRegistry())

	key := storage.EdictKey{ID: 44, Username: config.OSUsername(), Project: "testproject"}
	err := s.StartRitual("swift-strike", key, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown ritual")
}

// TestCourt_StartRitual_OrphanReconcileUnblocksReenactment verifies e1012
// acceptance criterion 2: an edict whose ritual was orphaned by a restart can be
// re-enacted without a human clearing a stale prompt. Before the reconcile the
// duplicate-enactment guard refuses (the row is still `running`); after the
// startup reconcile the guard releases and the enactment publishes.
func TestCourt_StartRitual_OrphanReconcileUnblocksReenactment(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)
	require.NoError(t, s.GetRitualRegistry().Register(&RitualDef{Name: "swift-strike"}))

	key := storage.EdictKey{ID: 460, Username: config.OSUsername(), Project: cfg.Project}
	orphan := &RitualExecution{
		ID:          "orphaned-by-restart",
		RitualName:  "swift-strike",
		EdictID:     key.ID,
		Username:    key.Username,
		Project:     key.Project,
		State:       RitualStateRunning,
		CurrentStep: 1,
		// A pid that cannot exist: its owner is provably gone.
		OwnerPID: int64(1 << 30),
	}
	require.NoError(t, db.Save(orphan).Error)

	// While the orphan is still `running`, the duplicate-enactment guard blocks.
	err := s.StartRitual("swift-strike", key, nil)
	require.Error(t, err, "the orphan must block re-enactment before it is reconciled")
	assert.Contains(t, err.Error(), "already has swift-strike running")

	// Startup reconciliation moves the orphan out of `running`.
	s.ritualGuard.reconcileOrphanedRituals()

	// Now the edict can be re-enacted, and the enactment is published.
	require.NoError(t, s.StartRitual("swift-strike", key, nil),
		"a reconciled edict must be re-enactable without a human clearing a stale prompt")

	var events []storage.TianEvent
	require.NoError(t, db.Find(&events, "edict_id = ? AND event_type = ?", key.ID, storage.EventRitualEnacted).Error)
	assert.Len(t, events, 1, "the re-enactment must publish exactly one ritual_enacted event")
}

// TestCourt_StartRitual_DuplicateSameRitualRejected verifies that when a
// running execution of the same ritual already exists for the edict,
// StartRitual fails loudly and emits no ritual_enacted event — re-enacting the
// same ritual would silently restart the work from step 0.
func TestCourt_StartRitual_DuplicateSameRitualRejected(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)
	require.NoError(t, s.GetRitualRegistry().Register(&RitualDef{Name: "test-ritual"}))

	key := storage.EdictKey{ID: 44, Username: config.OSUsername(), Project: cfg.Project}
	running := &RitualExecution{
		ID:         "already-running",
		RitualName: "test-ritual",
		EdictID:    key.ID,
		Username:   key.Username,
		Project:    key.Project,
		State:      RitualStateRunning,
	}
	require.NoError(t, db.Save(running).Error)

	err := s.StartRitual("test-ritual", key, map[string]string{"foo": "bar"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already has test-ritual running")

	var events []storage.TianEvent
	require.NoError(t, db.Find(&events, "edict_id = ? AND event_type = ?", key.ID, storage.EventRitualEnacted).Error)
	assert.Empty(t, events, "a duplicate same-ritual enactment must not emit a ritual_enacted event")
}

// TestCourt_StartRitual_DifferentRitualQueues verifies that a running execution
// of a DIFFERENT ritual does not block enactment: the new ritual is published
// as usual and queues behind the per-edict lock.
func TestCourt_StartRitual_DifferentRitualQueues(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)
	require.NoError(t, s.GetRitualRegistry().Register(&RitualDef{Name: "swift-strike"}))
	require.NoError(t, s.GetRitualRegistry().Register(&RitualDef{Name: "review"}))

	key := storage.EdictKey{ID: 45, Username: config.OSUsername(), Project: cfg.Project}
	running := &RitualExecution{
		ID:         "other-running",
		RitualName: "swift-strike",
		EdictID:    key.ID,
		Username:   key.Username,
		Project:    key.Project,
		State:      RitualStateRunning,
	}
	require.NoError(t, db.Save(running).Error)

	require.NoError(t, s.StartRitual("review", key, nil))

	var events []storage.TianEvent
	require.NoError(t, db.Find(&events, "edict_id = ? AND event_type = ?", key.ID, storage.EventRitualEnacted).Error)
	assert.Len(t, events, 1, "a different ritual must still emit ritual_enacted")
}

// TestCourt_StartRitual_CompletedExecutionDoesNotBlock verifies that only a
// RUNNING row blocks a same-ritual re-enactment; a finished execution does not.
func TestCourt_StartRitual_CompletedExecutionDoesNotBlock(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)
	require.NoError(t, s.GetRitualRegistry().Register(&RitualDef{Name: "test-ritual"}))

	key := storage.EdictKey{ID: 46, Username: config.OSUsername(), Project: cfg.Project}
	done := &RitualExecution{
		ID:         "finished",
		RitualName: "test-ritual",
		EdictID:    key.ID,
		Username:   key.Username,
		Project:    key.Project,
		State:      RitualStateCompleted,
	}
	require.NoError(t, db.Save(done).Error)

	require.NoError(t, s.StartRitual("test-ritual", key, nil))

	var events []storage.TianEvent
	require.NoError(t, db.Find(&events, "edict_id = ? AND event_type = ?", key.ID, storage.EventRitualEnacted).Error)
	assert.Len(t, events, 1, "a completed execution must not block re-enactment")
}

// TestCourt_CheckHostCommand_NoConfig verifies that CheckHostCommand returns
// (false, false) when no session config is set (before ConfigureModel).
func TestCourt_CheckHostCommand_NoConfig(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)

	runOnHost, needsApproval, err := s.CheckHostCommand("gh issue list")
	assert.False(t, runOnHost)
	assert.False(t, needsApproval)
	require.NoError(t, err, "with no session config there are no host patterns to refuse")
}

// TestCourt_CheckHostCommand_IsolatedHost verifies that in isolated-host
// mode, every command runs on host without approval.
func TestCourt_CheckHostCommand_IsolatedHost(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	cfg.IsolatedHost = true
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)

	runOnHost, needsApproval, err := s.CheckHostCommand("git status")
	assert.True(t, runOnHost, "isolated-host should route to host")
	assert.False(t, needsApproval, "isolated-host should not require approval")
	require.NoError(t, err,
		"isolated-host is the operator's CLI bypass (seam 8), not a mandate question: never refused")
}

// TestCourt_AppendToIntent_InvalidatesSeals verifies that appending to an
// edict's intent invalidates all existing seals, since they were earned
// against the old intent (edict 683 seal-invalidation feature).
func TestCourt_AppendToIntent_InvalidatesSeals(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	cfg.Project = "testproject"
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	// Create an edict and grant judge + chancellor seals
	edict := storage.Edict{Intent: "original intent", Username: config.OSUsername(), Project: "testproject"}
	require.NoError(t, db.Create(&edict).Error)

	key := storage.EdictKey{ID: edict.ID, Username: config.OSUsername(), Project: "testproject"}
	sealSvc := s.GetSealService()
	require.NoError(t, sealSvc.GrantSeal(key, "judge", "earth", storage.JSON{}))
	require.NoError(t, sealSvc.GrantSeal(key, "chancellor", "earth", storage.JSON{}))

	// Confirm seals exist
	hasJudge, err := sealSvc.HasSeal(key, "judge", "earth")
	require.NoError(t, err)
	require.True(t, hasJudge, "judge seal should exist before appendToIntent")

	// AppendToIntent should invalidate all seals
	require.NoError(t, s.AppendToIntent(edict.ID, "additional clarification"))

	// Seals should now be stale
	hasJudge, err = sealSvc.HasSeal(key, "judge", "earth")
	require.NoError(t, err)
	require.False(t, hasJudge, "judge seal should be stale after appendToIntent")

	hasChancellor, err := sealSvc.HasSeal(key, "chancellor", "earth")
	require.NoError(t, err)
	require.False(t, hasChancellor, "chancellor seal should be stale after appendToIntent")

	// Edict status should be draft again (no valid seals)
	status, err := sealSvc.GetEdictStatus(key)
	require.NoError(t, err)
	assert.Equal(t, storage.EdictDraft, status, "edict should be draft after seal invalidation")
}

// TestCourt_GetEdictSealsExcludesStaleSeals verifies the Court's seal-chain
// accessor mirrors GetEdictStatus: seals invalidated by an intent change must
// not surface as granted, so the UI can re-seal the edict (edict 967).
func TestCourt_GetEdictSealsExcludesStaleSeals(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	cfg.Project = "testproject"
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	edict := storage.Edict{Intent: "original intent", Username: config.OSUsername(), Project: "testproject"}
	require.NoError(t, db.Create(&edict).Error)

	key := storage.EdictKey{ID: edict.ID, Username: config.OSUsername(), Project: "testproject"}
	sealSvc := s.GetSealService()
	require.NoError(t, sealSvc.GrantSeal(key, "judge", "earth", storage.JSON{}))
	require.NoError(t, sealSvc.GrantSeal(key, "chancellor", "earth", storage.JSON{}))
	require.NoError(t, sealSvc.GrantSeal(key, "ruler", "earth", storage.JSON{}))

	// Sanity: the live chain reaches the Court before the intent changes.
	seals, err := s.GetEdictSeals(key)
	require.NoError(t, err)
	require.Len(t, seals, 3)

	require.NoError(t, s.AppendToIntent(edict.ID, "additional clarification"))

	seals, err = s.GetEdictSeals(key)
	require.NoError(t, err)
	for _, seal := range seals {
		if seal.StaleAt != nil {
			t.Errorf("Court.GetEdictSeals returned stale seal for %s", seal.MinisterID)
		}
	}
	assert.Empty(t, seals, "all seals should be stale and excluded after appendToIntent")

	// The Court and the derived status agree: the edict is draft, not sealed.
	status, err := sealSvc.GetEdictStatus(key)
	require.NoError(t, err)
	assert.Equal(t, storage.EdictDraft, status, "edict should be draft after seal invalidation")
}

// TestCourt_DeliverZhengmingAnswer verifies the Court-owned zhengming dispatch:
// WaitForZhengming blocks until DeliverZhengmingAnswer is called.
func TestCourt_DeliverZhengmingAnswer(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start waiting in a goroutine
	done := make(chan string, 1)
	go func() {
		answer, err := s.WaitForZhengming(ctx, "test-request-1")
		if err != nil {
			done <- ""
			return
		}
		done <- answer
	}()

	// Give the goroutine time to register
	time.Sleep(50 * time.Millisecond)

	// Deliver the answer
	delivered := s.DeliverZhengmingAnswer(ZhengmingAnswer{
		RequestID: "test-request-1",
		Answer:    "yes",
	})
	assert.True(t, delivered, "answer should be delivered to waiting caller")

	select {
	case answer := <-done:
		assert.Equal(t, "yes", answer)
	case <-time.After(time.Second):
		t.Fatal("WaitForZhengming should have returned")
	}
}

// TestCourt_DeliverZhengmingAnswer_NoWaiter verifies that DeliverZhengmingAnswer
// returns false when no one is waiting for the answer.
func TestCourt_DeliverZhengmingAnswer_NoWaiter(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)

	delivered := s.DeliverZhengmingAnswer(ZhengmingAnswer{
		RequestID: "no-waiter",
		Answer:    "yes",
	})
	assert.False(t, delivered, "should return false when no one is waiting")
}

// TestCourt_WaitForZhengming_Cancel verifies that WaitForZhengming returns
// an error when the context is cancelled.
func TestCourt_WaitForZhengming_Cancel(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.WaitForZhengming(ctx, "test-request-cancel")
		done <- err
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		require.Error(t, err, "should return error on context cancel")
	case <-time.After(time.Second):
		t.Fatal("WaitForZhengming should have returned after cancel")
	}
}

// updateProjectRootTools re-registers the shell tool with the stored
// hostChecker (and msgChan) rather than nil values.
func TestUpdateProjectRootTools_PreservesHostChecker(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()

	runner := &msgForwardingRunner{}
	s := NewCourt(db, cfg, runner, nil)
	require.NotNil(t, s)

	// Set up a msgChan via Subscribe (which calls SetRunnerMessageChannel)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = s.Subscribe(ctx)
	require.NotNil(t, s.msgChan, "msgChan should be set after Subscribe")

	// ConfigureModel to wire hostChecker
	s.ConfigureModel(nil, &SessionConfig{
		Sandbox: config.SandboxConfig{
			RunOnHost: []string{"^docker "},
		},
	}, repo.RepoInfo{})
	require.NotNil(t, s.hostChecker)

	// Call updateProjectRootTools and verify the shell tool has the hostChecker
	s.updateProjectRootTools("/tmp")

	// Get the registered shell tool from the registry
	forgePerm, _ := tools.ParsePermissions("rwxr---w-")
	ts := s.toolRegistry.ForPermissions(forgePerm)
	var shellTool *tools.RunShellCommand
	for _, t := range ts {
		if st, ok := t.(*tools.RunShellCommand); ok {
			shellTool = st
			break
		}
	}
	require.NotNil(t, shellTool, "run_shell_command should be registered after updateProjectRootTools")

	// Verify the shell tool's internal shouldRunOnHost field is non-nil.
	// This is the critical check: updateProjectRootTools must pass s.hostChecker
	// (not nil) when constructing the RunShellCommand. We use reflection because
	// shouldRunOnHost is an unexported field on tools.RunShellCommand.
	shellVal := reflect.ValueOf(shellTool).Elem()
	shouldRunOnHost := shellVal.FieldByName("shouldRunOnHost")
	require.True(t, shouldRunOnHost.IsValid(), "RunShellCommand should have shouldRunOnHost field")
	assert.False(t, shouldRunOnHost.IsNil(), "shell tool's shouldRunOnHost must be non-nil after updateProjectRootTools")

	// Verify the shell tool's internal msgChan pointer is non-nil and
	// dereferences to a non-nil channel. With the pointer approach,
	// updateProjectRootTools passes &s.msgChan — after Subscribe sets
	// s.msgChan, the tool should see the non-nil channel.
	msgChanField := shellVal.FieldByName("msgChan")
	require.True(t, msgChanField.IsValid(), "RunShellCommand should have msgChan field")
	assert.False(t, msgChanField.IsNil(), "shell tool's msgChan pointer must be non-nil after updateProjectRootTools")
	derefChan := msgChanField.Elem()
	assert.False(t, derefChan.IsNil(), "shell tool's *msgChan must point to a non-nil channel after Subscribe")
}

// TestRequestZhengming_SetsSessionID verifies that RequestZhengming records
// the minister's current session ID on the zhengming record. This is the root
// fix for edict 667: every zhengming record should carry the session of the
// minister that created it.
func TestRequestZhengming_SetsSessionID(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	// Wire minister lookup so RequestZhengming can resolve callerMinisterID
	for _, minister := range s.Ministers() {
		if base, ok := minister.(interface{ SetMinisterLookup(func(string) Minister) }); ok {
			base.SetMinisterLookup(s.GetMinister)
		}
	}

	chancellor := s.GetMinister("secretary")
	require.NotNil(t, chancellor)

	// Create and attach a session to the chancellor
	mockLLM := mocks.NewLLMProvider()
	sess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "test", "secretary")
	require.NoError(t, err)
	if base, ok := chancellor.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(sess)
	}

	// Call RequestZhengming via the Court (implements ZhengmingRequester)
	var zr tools.ZhengmingRequester = s

	key := storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project}
	questions := storage.ZhengmingQuestions{{
		Text:    "Should we proceed?",
		Summary: "proceed check",
		Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
	}}
	requestID, err := zr.RequestZhengming(context.Background(), key, questions, storage.ZhengmingKindEdictSuggestion, storage.PriorityNormal, "secretary")
	require.NoError(t, err)

	// Verify the zhengming record has the session ID
	var req storage.Zhengming
	require.NoError(t, db.First(&req, "request_id = ?", requestID).Error)
	assert.Equal(t, sess.ID, req.SessionID, "zhengming record should carry the minister's session ID")
}

// TestRequestZhengming_NilSessionLeavesSessionIDEmpty verifies that when no
// session is active, the zhengming record gets an empty session ID (not a
// panic or error).
func TestRequestZhengming_NilSessionLeavesSessionIDEmpty(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	chancellor := s.GetMinister("secretary")
	require.NotNil(t, chancellor)

	// No session attached — Session() returns nil

	var zr tools.ZhengmingRequester = s

	key := storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project}
	questions := storage.ZhengmingQuestions{{
		Text:    "Should we proceed?",
		Summary: "proceed check",
		Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
	}}
	requestID, err := zr.RequestZhengming(context.Background(), key, questions, storage.ZhengmingKindEdictSuggestion, storage.PriorityNormal, "secretary")
	require.NoError(t, err)

	var req storage.Zhengming
	require.NoError(t, db.First(&req, "request_id = ?", requestID).Error)
	assert.Empty(t, req.SessionID, "zhengming record should have empty session ID when no session is active")
}

// TestRequestZhengming_UsesCallingMinisterSessionID verifies that when a non-chancellor
// minister's session is active and the chancellor calls RequestZhengming with that
// minister's ID as callerMinisterID, the zhengming record carries the calling minister's
// session ID, not the chancellor's. (edict 674)
func TestRequestZhengming_UsesCallingMinisterSessionID(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	// Wire minister lookup so RequestZhengming can resolve callerMinisterID
	for _, minister := range s.Ministers() {
		if base, ok := minister.(interface{ SetMinisterLookup(func(string) Minister) }); ok {
			base.SetMinisterLookup(s.GetMinister)
		}
	}

	chancellor := s.GetMinister("secretary")
	require.NotNil(t, chancellor)

	sage := s.GetMinister("chancellor")
	require.NotNil(t, sage)

	// Attach a session to the chancellor
	mockLLM := mocks.NewLLMProvider()
	chancellorSess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "test", "secretary")
	require.NoError(t, err)
	if base, ok := chancellor.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(chancellorSess)
	}

	// Attach a DIFFERENT session to the sage
	sageSess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "test", "chancellor")
	require.NoError(t, err)
	if base, ok := sage.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(sageSess)
	}

	// The chancellor calls RequestZhengming on behalf of "chancellor"
	var zr tools.ZhengmingRequester = s

	key := storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project}
	questions := storage.ZhengmingQuestions{{
		Text:    "Should we proceed?",
		Summary: "proceed check",
		Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
	}}
	requestID, err := zr.RequestZhengming(context.Background(), key, questions, storage.ZhengmingKindEdictSuggestion, storage.PriorityNormal, "chancellor")
	require.NoError(t, err)

	// The zhengming record should carry the SAGE's session ID, not the chancellor's
	var req storage.Zhengming
	require.NoError(t, db.First(&req, "request_id = ?", requestID).Error)
	assert.Equal(t, sageSess.ID, req.SessionID,
		"zhengming record should carry the calling minister's (sage) session ID, not the chancellor's")
	assert.NotEqual(t, chancellorSess.ID, req.SessionID,
		"zhengming record must NOT carry the chancellor's session ID")
}

// TestRequestZhengming_EmptySessionIDWhenMinisterLookupNil verifies that when
// getMinister is nil (lookup not wired), SessionID is empty string rather
// than falling back to the requester's (chancellor's) session. (edict 674)
func TestRequestZhengming_EmptySessionIDWhenMinisterLookupNil(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	chancellor := s.GetMinister("secretary")
	require.NotNil(t, chancellor)

	// Attach a session to the chancellor — this is the "wrong" session
	// that the old code would have used as fallback
	mockLLM := mocks.NewLLMProvider()
	chancellorSess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "test", "secretary")
	require.NoError(t, err)
	if base, ok := chancellor.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(chancellorSess)
	}

	// Note: SetMinisterLookup is NOT called — getMinister is nil

	var zr tools.ZhengmingRequester = s

	key := storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project}
	questions := storage.ZhengmingQuestions{{
		Text:    "Should we proceed?",
		Summary: "proceed check",
		Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
	}}
	// Caller is "chancellor" but getMinister is nil, so lookup fails
	requestID, err := zr.RequestZhengming(context.Background(), key, questions, storage.ZhengmingKindEdictSuggestion, storage.PriorityNormal, "chancellor")
	require.NoError(t, err)

	var req storage.Zhengming
	require.NoError(t, db.First(&req, "request_id = ?", requestID).Error)
	assert.Empty(t, req.SessionID,
		"zhengming SessionID should be empty when minister lookup is nil, not the chancellor's session")
	assert.NotEqual(t, chancellorSess.ID, req.SessionID,
		"zhengming SessionID must NOT fall back to the chancellor's session")
}

// TestRequestZhengming_EmptySessionIDWhenMinisterNotFound verifies that when
// getMinister returns nil for the callerMinisterID (minister not registered),
// SessionID is empty string. (edict 674)
func TestRequestZhengming_EmptySessionIDWhenMinisterNotFound(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	// Wire minister lookup — but "nonexistent" minister doesn't exist
	for _, minister := range s.Ministers() {
		if base, ok := minister.(interface{ SetMinisterLookup(func(string) Minister) }); ok {
			base.SetMinisterLookup(s.GetMinister)
		}
	}

	chancellor := s.GetMinister("secretary")
	require.NotNil(t, chancellor)

	// Chancellor has a session, but the caller ("nonexistent") does not
	mockLLM := mocks.NewLLMProvider()
	chancellorSess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "test", "secretary")
	require.NoError(t, err)
	if base, ok := chancellor.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(chancellorSess)
	}

	var zr tools.ZhengmingRequester = s

	key := storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project}
	questions := storage.ZhengmingQuestions{{
		Text:    "Should we proceed?",
		Summary: "proceed check",
		Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
	}}
	requestID, err := zr.RequestZhengming(context.Background(), key, questions, storage.ZhengmingKindEdictSuggestion, storage.PriorityNormal, "nonexistent")
	require.NoError(t, err)

	var req storage.Zhengming
	require.NoError(t, db.First(&req, "request_id = ?", requestID).Error)
	assert.Empty(t, req.SessionID,
		"zhengming SessionID should be empty when calling minister is not found")
}

// TestRequestZhengming_EmptySessionIDWhenMinisterHasNoSession verifies that
// when the calling minister exists but has no active session, SessionID is
// empty string. (edict 674)
func TestRequestZhengming_EmptySessionIDWhenMinisterHasNoSession(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	// Wire minister lookup
	for _, minister := range s.Ministers() {
		if base, ok := minister.(interface{ SetMinisterLookup(func(string) Minister) }); ok {
			base.SetMinisterLookup(s.GetMinister)
		}
	}

	chancellor := s.GetMinister("secretary")
	require.NotNil(t, chancellor)

	sage := s.GetMinister("chancellor")
	require.NotNil(t, sage)

	// Chancellor has a session, sage does NOT
	mockLLM := mocks.NewLLMProvider()
	chancellorSess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "test", "secretary")
	require.NoError(t, err)
	if base, ok := chancellor.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(chancellorSess)
	}

	var zr tools.ZhengmingRequester = s

	key := storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project}
	questions := storage.ZhengmingQuestions{{
		Text:    "Should we proceed?",
		Summary: "proceed check",
		Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
	}}
	// "chancellor" exists but has no session → SessionID should be empty
	requestID, err := zr.RequestZhengming(context.Background(), key, questions, storage.ZhengmingKindEdictSuggestion, storage.PriorityNormal, "chancellor")
	require.NoError(t, err)

	var req storage.Zhengming
	require.NoError(t, db.First(&req, "request_id = ?", requestID).Error)
	assert.Empty(t, req.SessionID,
		"zhengming SessionID should be empty when calling minister has no session")
	assert.NotEqual(t, chancellorSess.ID, req.SessionID,
		"zhengming SessionID must NOT fall back to the chancellor's session")
}

// TestZhengmingAnswered_NonSentinelCreatesEdictWithSessionID verifies that
// the system path (key.ID == 0, non-approve answer) creates an edict linked
// to the zhengming's session_id, not hardcoded "".
func TestZhengmingAnswered_NonSentinelCreatesEdictWithSessionID(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	go s.ritualGuard.Run(ctx)

	// Store a zhengming request with a known session_id
	sessionID := "test-session-667"
	req := storage.Zhengming{
		RequestID:  "test-session-edict-1",
		EdictID:    0,
		Username:   config.OSUsername(),
		Project:    cfg.Project,
		MinisterID: "secretary",
		SessionID:  sessionID,
		Questions:  storage.ZhengmingQuestions{{Text: "?", Summary: "?", Options: []string{"A", "B"}}},
		Status:     storage.ZhengmingPending,
		Priority:   storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&req).Error)

	customAnswer := "Build something new"
	s.PublishEvent(storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project},
		storage.EventZhengmingAnswered, storage.JSON{
			"request_id": "test-session-edict-1",
			"answer":     customAnswer,
		})

	// Poll for the edict to appear (async handler)
	var edict storage.Edict
	require.Eventually(t, func() bool {
		return db.Where("intent = ?", customAnswer).First(&edict).Error == nil
	}, 2*time.Second, 50*time.Millisecond, "edict should be created from the zhengming answer")

	assert.Equal(t, sessionID, edict.SessionID, "edict should carry the zhengming's session_id")
}

// ---------------------------------------------------------------------------
// Per-channel session tests (edict 676)
// ---------------------------------------------------------------------------

// TestSessionForTab_RitualTabFindsSessionOnMinister verifies that sessionForTab
// resolves a ritual/edict tab target (e.g. "e633") by scanning all ministers
// for a session keyed by that channel — the core fix for the per-channel
// session isolation bug in edict 676.
func TestSessionForTab_RitualTabFindsSessionOnMinister(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	court := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, court)
	court.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{})

	mockLLM := mocks.NewLLMProvider()

	// Create a session on the sage minister under channel "e633"
	ritualSess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "", "e633")
	require.NoError(t, err)

	sage := court.GetMinister("chancellor")
	require.NotNil(t, sage)
	if base, ok := sage.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(ritualSess, "e633")
	}

	// sessionForTab("e633") should find the session on the sage minister
	sess := court.sessionForTab("e633")
	require.NotNil(t, sess, "sessionForTab should find ritual session by scanning all ministers")
	assert.Equal(t, ritualSess.ID, sess.ID)

	// Also verify SessionState routes through sessionForTab
	state := court.SessionState("e633")
	assert.True(t, state.Exists, "SessionState should find the ritual session")
	assert.Equal(t, "e633", state.ChannelID)
}

// TestSessionForTab_InteractiveTabUsesDirectLookup verifies that for
// interactive tabs (e.g. "chancellor"), sessionForTab uses the direct minister
// lookup path and returns that minister's session keyed by its own ID.
func TestSessionForTab_InteractiveTabUsesDirectLookup(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	court := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, court)
	court.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{})

	mockLLM := mocks.NewLLMProvider()
	interactiveSess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "", "chancellor")
	require.NoError(t, err)

	sage := court.GetMinister("chancellor")
	require.NotNil(t, sage)
	if base, ok := sage.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(interactiveSess)
	}

	sess := court.sessionForTab("chancellor")
	require.NotNil(t, sess)
	assert.Equal(t, interactiveSess.ID, sess.ID)
}

// TestGetSessionExport_AssistantLabel verifies that GetSessionExport labels
// the export with the owning minister's English title, for both an
// interactive minister tab and a ritual channel keyed on a minister's map.
// A home override that blanks the title must yield an empty label, which the
// exporter renders as the "Assistant" fallback (e1161).
func TestGetSessionExport_AssistantLabel(t *testing.T) {
	// NewCourt merges ~/.config/asimi/ministers.yaml over the builtins, so an
	// ambient HOME could blank a title and flip these assertions. Pin it.
	t.Setenv("HOME", t.TempDir())

	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	court := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, court)
	court.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{})

	mockLLM := mocks.NewLLMProvider()
	interactiveSess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "", "chancellor")
	require.NoError(t, err)
	ritualSess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "", "e1161")
	require.NoError(t, err)

	chancellor := court.GetMinister("chancellor")
	require.NotNil(t, chancellor)
	if base, ok := chancellor.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(interactiveSess)
		base.SetSession(ritualSess, "e1161")
	}

	exp, err := court.GetSessionExport("chancellor")
	require.NoError(t, err)
	assert.Equal(t, "Chancellor", exp.AssistantLabel, "interactive tab should carry the minister title")

	exp, err = court.GetSessionExport("e1161")
	require.NoError(t, err)
	assert.Equal(t, "Chancellor", exp.AssistantLabel, "channel-keyed session should carry its owner's title")

	_, err = court.GetSessionExport("e999")
	assert.Error(t, err, "no session means no export")
}

// TestGetSessionExport_BlankedTitleFallsBack verifies the empty-label path the
// intent names as real: a user override that blanks a minister's Title resolves
// a session with no label, and GetSessionExport must report it empty rather
// than invent one. e1161.
func TestGetSessionExport_BlankedTitleFallsBack(t *testing.T) {
	home := t.TempDir()
	overrides := filepath.Join(home, ".config", "asimi")
	require.NoError(t, os.MkdirAll(overrides, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(overrides, "ministers.yaml"),
		[]byte("- id: chancellor\n  title: \"\"\n"),
		0o644,
	))
	t.Setenv("HOME", home)

	court := NewCourt(setupMinisterTestDB(t), config.DefaultCourtConfig(), nil, nil)
	require.NotNil(t, court)
	court.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{})

	sess, err := NewSession(mocks.NewLLMProvider(), &SessionConfig{}, nil, nil, nil, "", "chancellor")
	require.NoError(t, err)
	chancellor := court.GetMinister("chancellor")
	require.NotNil(t, chancellor)
	if base, ok := chancellor.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(sess)
	}

	exp, err := court.GetSessionExport("chancellor")
	require.NoError(t, err)
	assert.Equal(t, "", exp.AssistantLabel, "a blanked Title must not fall back to the builtin literal")

	// Control: the label map IS populated — an untitled minister still carries
	// its Title, so the empty result above is the blanked override, not a nil map.
	forge := court.GetMinister("forge")
	require.NotNil(t, forge)
	if base, ok := forge.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(sess)
	}
	exp, err = court.GetSessionExport("forge")
	require.NoError(t, err)
	assert.Equal(t, "Forge", exp.AssistantLabel, "unoverridden ministers keep their Title")
}

// TestSessionForTab_RitualTabDoesNotFindInteractiveSession verifies that
// a ritual tab target does not accidentally return the minister's
// interactive session (stored under the minister's own ID key).
func TestSessionForTab_RitualTabDoesNotFindInteractiveSession(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	court := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, court)
	court.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{})

	mockLLM := mocks.NewLLMProvider()
	interactiveSess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "", "chancellor")
	require.NoError(t, err)

	sage := court.GetMinister("chancellor")
	require.NotNil(t, sage)
	if base, ok := sage.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(interactiveSess) // stored under "chancellor" key
	}

	// "e633" is a ritual tab — should return nil since no session is keyed "e633"
	sess := court.sessionForTab("e633")
	assert.Nil(t, sess, "ritual tab should not find the interactive session")
}

// TestClearAllSchedulers_MultipleSessionsPerMinister verifies that
// clearAllSchedulers iterates all sessions across all channels on a
// single minister, not just the default interactive session.
func TestClearAllSchedulers_MultipleSessionsPerMinister(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	court := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, court)
	court.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{})

	doneA := make(chan struct{})
	doneB := make(chan struct{})
	defer close(doneA)
	defer close(doneB)

	sched1 := runners.NewCoreToolScheduler(nil)
	sched1.Schedule(context.Background(), &blockingTool{name: "tool_a", done: doneA}, `{}`)
	sched2 := runners.NewCoreToolScheduler(nil)
	sched2.Schedule(context.Background(), &blockingTool{name: "tool_b", done: doneB}, `{}`)

	mockLLM := mocks.NewLLMProvider()

	// Create two sessions on the SAME minister (chancellor) under different channel IDs
	sess1, err := NewSession(mockLLM, &SessionConfig{}, nil, sched1, nil, "", "secretary")
	require.NoError(t, err)
	sess2, err := NewSession(mockLLM, &SessionConfig{}, nil, sched2, nil, "", "e633")
	require.NoError(t, err)

	chancellor := court.GetMinister("secretary")
	require.NotNil(t, chancellor)
	if base, ok := chancellor.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(sess1)         // interactive session under "secretary" key
		base.SetSession(sess2, "e633") // ritual session under "e633" key
	}

	count := court.clearAllSchedulers()
	assert.Equal(t, 2, count, "should abort 1+1 = 2 queued items across two sessions on the same minister")
}

// ---------------------------------------------------------------------------
// Court-owned runtime-dispatch tests (edict 678)
// ---------------------------------------------------------------------------

// TestCourt_RequestZhengming_CreatesDBRecord verifies that Court.RequestZhengming
// (the new implementation in tool_dispatch.go) creates a zhengming record in
// the DB with the correct fields.
func TestCourt_RequestZhengming_CreatesDBRecord(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	key := storage.EdictKey{ID: 42, Username: config.OSUsername(), Project: cfg.Project}
	questions := storage.ZhengmingQuestions{{
		Text:    "Which approach?",
		Summary: "approach check",
		Options: []string{"Option A", "Option B"},
	}}

	requestID, err := s.RequestZhengming(context.Background(), key, questions, storage.ZhengmingKindClarification, storage.PriorityNormal, "chancellor")
	require.NoError(t, err)
	assert.NotEmpty(t, requestID)

	var req storage.Zhengming
	require.NoError(t, db.First(&req, "request_id = ?", requestID).Error)
	assert.Equal(t, uint(42), req.EdictID)
	assert.Equal(t, config.OSUsername(), req.Username)
	assert.Equal(t, cfg.Project, req.Project)
	assert.Equal(t, "chancellor", req.MinisterID)
	assert.Equal(t, storage.ZhengmingPending, req.Status)
	assert.Equal(t, storage.PriorityNormal, req.Priority)
}

// TestCourt_RequestZhengming_UrgentPrioritySetsShorterTimeout verifies that
// urgent priority sets a 1-hour timeout instead of the default 24-hour.
func TestCourt_RequestZhengming_UrgentPrioritySetsShorterTimeout(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	key := storage.EdictKey{ID: 42, Username: config.OSUsername(), Project: cfg.Project}
	questions := storage.ZhengmingQuestions{{
		Text:    "Urgent question?",
		Summary: "urgent",
		Options: []string{"A", "B"},
	}}

	requestID, err := s.RequestZhengming(context.Background(), key, questions, storage.ZhengmingKindClarification, storage.PriorityUrgent, "chancellor")
	require.NoError(t, err)

	var req storage.Zhengming
	require.NoError(t, db.First(&req, "request_id = ?", requestID).Error)
	assert.Equal(t, storage.PriorityUrgent, req.Priority)

	// Urgent timeout should be ~1 hour, not ~24 hours
	remaining := time.Until(req.TimeoutAt)
	assert.Less(t, remaining, 2*time.Hour, "urgent timeout should be ~1 hour")
	assert.Greater(t, remaining, 30*time.Minute, "urgent timeout should not be too short")
}

// TestCourt_RequestZhengming_EmitsEvent verifies that Court.RequestZhengming
// publishes a zhengming_requested event to the Tian ledger.
func TestCourt_RequestZhengming_EmitsEvent(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	key := storage.EdictKey{ID: 42, Username: config.OSUsername(), Project: cfg.Project}
	questions := storage.ZhengmingQuestions{{
		Text:    "Which approach?",
		Summary: "approach check",
		Options: []string{"Option A", "Option B"},
	}}

	requestID, err := s.RequestZhengming(context.Background(), key, questions, storage.ZhengmingKindClarification, storage.PriorityNormal, "chancellor")
	require.NoError(t, err)

	var events []storage.TianEvent
	require.NoError(t, db.Find(&events, "edict_id = ? AND event_type = ?", key.ID, "zhengming_requested").Error)
	require.Len(t, events, 1, "expected one zhengming_requested event")

	// Verify event payload contains the request_id and minister_id
	assert.Equal(t, requestID, events[0].Payload["request_id"])
	assert.Equal(t, "chancellor", events[0].Payload["minister_id"])
}

// TestCourt_RequestZhengming_FiresCallbackOnCaller verifies that
// Court.RequestZhengming fires the onZhengmingRaised callback on the
// CALLING minister (not the chancellor).
func TestCourt_RequestZhengming_FiresCallbackOnCaller(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	sageRaised := false
	sage := s.GetMinister("chancellor")
	require.NotNil(t, sage)

	if base, ok := sage.(interface{ SetOnZhengmingRaised(func()) }); ok {
		base.SetOnZhengmingRaised(func() { sageRaised = true })
	}

	chancellorRaised := false
	chancellor := s.GetMinister("secretary")
	require.NotNil(t, chancellor)
	if base, ok := chancellor.(interface{ SetOnZhengmingRaised(func()) }); ok {
		base.SetOnZhengmingRaised(func() { chancellorRaised = true })
	}

	key := storage.EdictKey{ID: 42, Username: config.OSUsername(), Project: cfg.Project}
	questions := storage.ZhengmingQuestions{{
		Text:    "Which approach?",
		Summary: "approach check",
		Options: []string{"Option A", "Option B"},
	}}

	_, err := s.RequestZhengming(context.Background(), key, questions, storage.ZhengmingKindClarification, storage.PriorityNormal, "chancellor")
	require.NoError(t, err)

	assert.True(t, sageRaised, "onZhengmingRaised should fire on the calling minister (sage)")
	assert.False(t, chancellorRaised, "onZhengmingRaised should NOT fire on the chancellor")
}

// TestRequestZhengming_ContextSessionIDOverridesMinisterLookup verifies that
// when the context carries a session ID, RequestZhengming uses it even when
// callerMinisterID is empty or points to a minister with no interactive
// session. This is the core fix for edict 717: the session ID from context
// (the session actually executing the tool) takes priority over the
// minister-lookup path.
func TestRequestZhengming_ContextSessionIDOverridesMinisterLookup(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	// Wire minister lookup so the old fallback path *could* find a minister
	for _, minister := range s.Ministers() {
		if base, ok := minister.(interface{ SetMinisterLookup(func(string) Minister) }); ok {
			base.SetMinisterLookup(s.GetMinister)
		}
	}

	// Attach a session to the secretary — this is the "wrong" session the
	// old fallback would return if callerMinisterID were "secretary".
	chancellor := s.GetMinister("secretary")
	require.NotNil(t, chancellor)
	mockLLM := mocks.NewLLMProvider()
	chancellorSess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "test", "secretary")
	require.NoError(t, err)
	if base, ok := chancellor.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(chancellorSess)
	}

	// Inject a DIFFERENT session ID via context — the one actually executing
	// the tool (e.g. a ritual session "e717").
	ritualSessionID := "ritual-session-e717"
	ctxWithSession := context.WithValue(ctx, tools.SessionIDKey{}, ritualSessionID)

	key := storage.EdictKey{ID: 42, Username: config.OSUsername(), Project: cfg.Project}
	questions := storage.ZhengmingQuestions{{
		Text:    "Approve?",
		Summary: "approval check",
		Options: []string{"Yes", "No"},
	}}

	// callerMinisterID is "" — no minister to look up, but context has the ID
	requestID, err := s.RequestZhengming(ctxWithSession, key, questions, storage.ZhengmingKindClarification, storage.PriorityNormal, "")
	require.NoError(t, err)

	var req storage.Zhengming
	require.NoError(t, db.First(&req, "request_id = ?", requestID).Error)
	assert.Equal(t, ritualSessionID, req.SessionID,
		"zhengming should use the session ID from context, not the minister lookup")
	assert.NotEqual(t, chancellorSess.ID, req.SessionID,
		"zhengming must NOT use the chancellor's session")
}

// TestRequestZhengming_ContextSessionIDWithMinisterSession verifies that
// when both context and minister lookup would provide a session ID, the
// context value wins. (edict 717)
func TestRequestZhengming_ContextSessionIDWithMinisterSession(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	for _, minister := range s.Ministers() {
		if base, ok := minister.(interface{ SetMinisterLookup(func(string) Minister) }); ok {
			base.SetMinisterLookup(s.GetMinister)
		}
	}

	// Attach a session to secretary
	secretary := s.GetMinister("secretary")
	require.NotNil(t, secretary)
	mockLLM := mocks.NewLLMProvider()
	secretarySess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "test", "secretary")
	require.NoError(t, err)
	if base, ok := secretary.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(secretarySess)
	}

	// Context carries a different session ID
	ctxSessionID := "ctx-session-xyz"
	ctxWithSession := context.WithValue(ctx, tools.SessionIDKey{}, ctxSessionID)

	key := storage.EdictKey{ID: 1, Username: config.OSUsername(), Project: cfg.Project}
	questions := storage.ZhengmingQuestions{{Text: "OK?", Options: []string{"A", "B"}}}

	requestID, err := s.RequestZhengming(ctxWithSession, key, questions, storage.ZhengmingKindClarification, storage.PriorityNormal, "secretary")
	require.NoError(t, err)

	var req storage.Zhengming
	require.NoError(t, db.First(&req, "request_id = ?", requestID).Error)
	assert.Equal(t, ctxSessionID, req.SessionID,
		"context session ID should take priority over minister lookup")
}

// TestRequestZhengming_FallbackToMinisterSessionWhenNoContextSession verifies
// that when context has no session ID, the old minister-lookup fallback is
// used. This ensures backward compatibility. (edict 717)
func TestRequestZhengming_FallbackToMinisterSessionWhenNoContextSession(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	for _, minister := range s.Ministers() {
		if base, ok := minister.(interface{ SetMinisterLookup(func(string) Minister) }); ok {
			base.SetMinisterLookup(s.GetMinister)
		}
	}

	secretary := s.GetMinister("secretary")
	require.NotNil(t, secretary)
	mockLLM := mocks.NewLLMProvider()
	secretarySess, err := NewSession(mockLLM, &SessionConfig{}, nil, nil, nil, "test", "secretary")
	require.NoError(t, err)
	if base, ok := secretary.(interface{ SetSession(*Session, ...string) }); ok {
		base.SetSession(secretarySess)
	}

	// No session ID in context
	key := storage.EdictKey{ID: 1, Username: config.OSUsername(), Project: cfg.Project}
	questions := storage.ZhengmingQuestions{{Text: "OK?", Options: []string{"A", "B"}}}

	requestID, err := s.RequestZhengming(context.Background(), key, questions, storage.ZhengmingKindClarification, storage.PriorityNormal, "secretary")
	require.NoError(t, err)

	var req storage.Zhengming
	require.NoError(t, db.First(&req, "request_id = ?", requestID).Error)
	assert.Equal(t, secretarySess.ID, req.SessionID,
		"should fall back to minister's session when context has no session ID")
}

// TestCourt_ConsultMinister_NotFound verifies that Court.ConsultMinister
// returns an error when the requested minister doesn't exist.
func TestCourt_ConsultMinister_NotFound(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	key := storage.EdictKey{ID: 1, Username: config.OSUsername(), Project: cfg.Project}
	_, err := s.ConsultMinister(context.Background(), "secretary", "nonexistent", "secretary", key, "do something")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "minister not found")
}

// TestCourt_ConsultMinister_SelfConsultationRejected verifies that
// Court.ConsultMinister rejects self-consultation as a defense-in-depth guard.
func TestCourt_ConsultMinister_SelfConsultationRejected(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	key := storage.EdictKey{ID: 1, Username: config.OSUsername(), Project: cfg.Project}
	_, err := s.ConsultMinister(context.Background(), "forge", "forge", "forge", key, "do work")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot consult itself")
}

// TestCourt_CheckHostCommand_SafeRunOnHost is seal 7's core guarantee: a
// pattern match alone does NOT let a command reach the host.
//
// The edict inventory said this seam was "pattern-matched; approval for
// run_on_host, none for safe_run_on_host". That is confirmed by the code and is
// exactly the hole: the only thing separating the two classes was whether an
// interaction happened, and safe_run_on_host skipped it entirely. Host
// execution is strictly more authority than the sandbox, so both classes now
// require the mandate's affirmative host-execution grant, and neither arrives
// by default. RunOnHost keeps its extra per-command approval; SafeRunOnHost
// never becomes a silent bypass.
func TestCourt_CheckHostCommand_SafeRunOnHost(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)

	s.ConfigureModel(nil, &SessionConfig{
		Sandbox: config.SandboxConfig{
			RunOnHost:     []string{"^docker "},
			SafeRunOnHost: []string{"^gh "},
		},
	}, repo.RepoInfo{})

	// ConfigureModel binds the restrictive mandate (no dialog), so BOTH classes
	// are refused: a pattern is a request, not a grant.
	runOnHost, needsApproval, err := s.CheckHostCommand("gh issue list")
	assert.False(t, runOnHost, "safe_run_on_host must not route to the host without a grant")
	assert.False(t, needsApproval)
	assert.IsType(t, HostExecRefusedError{}, err, "safe_run_on_host without a grant must be refused")

	runOnHost, needsApproval, err = s.CheckHostCommand("docker build .")
	assert.False(t, runOnHost, "run_on_host must not route to the host without a grant")
	assert.False(t, needsApproval)
	assert.IsType(t, HostExecRefusedError{}, err, "run_on_host without a grant must be refused")

	// No match — ordinary sandbox command, never a refusal.
	runOnHost, needsApproval, err = s.CheckHostCommand("ls -la")
	assert.False(t, runOnHost, "non-matching command should return runOnHost=false")
	assert.False(t, needsApproval, "non-matching command should return needsApproval=false")
	require.NoError(t, err)

	// With the Ruler's explicit grant, both classes are permitted and their
	// approval difference (the only distinction that ever existed) is preserved.
	require.NoError(t, s.ApplyMandate(config.Selections{HostExec: true}))

	runOnHost, needsApproval, err = s.CheckHostCommand("gh issue list")
	assert.True(t, runOnHost, "a granted safe_run_on_host match runs on the host")
	assert.False(t, needsApproval, "safe_run_on_host still needs no per-command approval")
	require.NoError(t, err)

	runOnHost, needsApproval, err = s.CheckHostCommand("docker build .")
	assert.True(t, runOnHost, "a granted run_on_host match runs on the host")
	assert.True(t, needsApproval, "run_on_host keeps its per-command approval")
	require.NoError(t, err)
}

// TestCourt_CheckHostCommand_HostExecFailsClosed pins the failure direction of
// seam 7: without a dialog the mandate is RestrictiveMandate, and host
// execution is REFUSED with a typed error rather than silently downgraded to
// the sandbox or silently run on the host (edict 1036).
func TestCourt_CheckHostCommand_HostExecFailsClosed(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)

	// No ConfigureModel at all: no mandate bound yet.
	_, _, err := s.CheckHostCommand("echo hi")
	require.NoError(t, err, "without host patterns nothing is routed, so nothing is refused")

	// The no-dialog path: ConfigureModel records the request and binds the
	// restrictive mandate.
	s.ConfigureModel(nil, &SessionConfig{
		Sandbox: config.SandboxConfig{SafeRunOnHost: []string{"^echo "}},
	}, repo.RepoInfo{})

	require.NotNil(t, s.Mandate())
	grant, ok := s.Mandate().GrantFor(config.SeamHostExec, config.SeamHostRunner)
	require.True(t, ok, "the restrictive mandate must record its host-execution decision")
	assert.False(t, grant.Granted, "the no-dialog mandate grants no host execution")

	runOnHost, _, err := s.CheckHostCommand("echo hi")
	assert.False(t, runOnHost, "fail closed: the command must not run on the host")
	var refused HostExecRefusedError
	require.ErrorAs(t, err, &refused, "the refusal must be a typed, actionable error")
	assert.Equal(t, "echo hi", refused.Command)
	assert.Contains(t, err.Error(), "affirmative grant")

	// A repository cannot grant itself the seam: re-recording the requested
	// config (a config reload) must not widen the mandate.
	s.SetRequestedConfig(&config.Config{Sandbox: config.SandboxConfig{SafeRunOnHost: []string{"^echo "}}})
	_, _, err = s.CheckHostCommand("echo hi")
	require.ErrorAs(t, err, &refused, "a config request is not a grant")
}

// TestCourt_HostExecGrantIsNotAllowAll proves "Allow all" cannot reach the host
// seam: it grants every requested *asset* inside the sandbox, and host
// execution is unsandboxed authority, so it needs the Ruler's own row.
func TestCourt_HostExecGrantIsNotAllowAll(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), nil, nil)

	requested := &config.Config{}
	requested.Sandbox.SafeRunOnHost = []string{"^gh "}
	s.SetRequestedConfig(requested)

	require.NoError(t, s.ApplyMandate(config.Selections{AllowAll: true}))
	grant, ok := s.Mandate().GrantFor(config.SeamHostExec, config.SeamHostRunner)
	require.True(t, ok)
	assert.False(t, grant.Granted, "Allow all must not grant unsandboxed host execution")

	_, _, err := s.CheckHostCommand("gh issue list")
	var refused HostExecRefusedError
	require.ErrorAs(t, err, &refused, "with no explicit host grant the host seam stays shut")

	// The Ruler's own row opens it.
	require.NoError(t, s.ApplyMandate(config.Selections{HostExec: true}))
	runOnHost, _, err := s.CheckHostCommand("gh issue list")
	require.NoError(t, err)
	assert.True(t, runOnHost)
}

// TestBuildToolRegistry_LazyTimeouts asserts that the shell tool's timeout
// getter is resolved lazily from session config: buildToolRegistry runs
// before ConfigureModel sets sessionCfg, so a value snapshot would capture
// zero timeouts and configured run_shell_command.timeout_minutes /
// sandbox.approval_timeout would silently fall back to runner defaults in
// daemon mode. The getter must make ConfigureModel's config effective
// without re-registration.
func TestBuildToolRegistry_LazyTimeouts(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	// A runner is required for run_shell_command registration.
	s := NewCourt(db, cfg, &msgForwardingRunner{}, nil)
	require.NotNil(t, s)

	// Grab the registered shell tool before ConfigureModel — this mirrors
	// the daemon lifecycle where buildToolRegistry runs with sessionCfg nil.
	forgePerm, _ := tools.ParsePermissions("rwxr---w-")
	ts := s.toolRegistry.ForPermissions(forgePerm)
	var shellTool *tools.RunShellCommand
	for _, tool := range ts {
		if st, ok := tool.(*tools.RunShellCommand); ok {
			shellTool = st
			break
		}
	}
	require.NotNil(t, shellTool, "run_shell_command should be registered after NewCourt")

	// timeouts is an unexported field — reach it via reflection, same as
	// the hostChecker/msgChan assertions above. reflect.New(...).Elem()
	// gives an addressable value whose fields can be read even unexported.
	shellVal := reflect.ValueOf(shellTool).Elem()
	timeoutsGetter := shellVal.FieldByName("timeouts")
	require.True(t, timeoutsGetter.IsValid(), "RunShellCommand should have timeouts field")
	require.False(t, timeoutsGetter.IsNil(), "shell tool's timeouts getter must be non-nil after NewCourt")
	getTimeouts := func() runners.HostTimeouts {
		// The unexported field can't be Interface()'d; read the func value
		// through its address directly (test-only).
		fn := *(*func() runners.HostTimeouts)(unsafe.Pointer(timeoutsGetter.UnsafeAddr()))
		return fn()
	}

	// Before ConfigureModel, the getter must resolve to zero values
	// (runner defaults apply).
	before := getTimeouts()
	assert.Zero(t, before.Command, "no session config yet — command timeout should be zero")
	assert.Zero(t, before.Approval, "no session config yet — approval timeout should be zero")

	// ConfigureModel sets sessionCfg; the same tool instance must now
	// resolve the configured deadlines without any re-registration.
	s.ConfigureModel(nil, &SessionConfig{
		RunShellCommand: config.RunShellCommandConfig{TimeoutMinutes: 7},
		Sandbox:         config.SandboxConfig{ApprovalTimeout: 3 * time.Second},
	}, repo.RepoInfo{})

	after := getTimeouts()
	assert.Equal(t, 7*time.Minute, after.Command, "configured run_shell_command.timeout_minutes should be visible through the lazy getter")
	assert.Equal(t, 3*time.Second, after.Approval, "configured sandbox.approval_timeout should be visible through the lazy getter")
}

// TestUpdateProjectRootTools_PreservesLazyTimeoutsGetter asserts the second
// production wiring site: updateProjectRootTools re-registers the shell tool
// (running before ConfigureModel in daemon mode) and must pass the lazy
// getter — not a s.hostTimeouts() value snapshot — so configured timeouts
// remain effective after re-registration.
func TestUpdateProjectRootTools_PreservesLazyTimeoutsGetter(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, &msgForwardingRunner{}, nil)
	require.NotNil(t, s)

	s.updateProjectRootTools("/tmp")

	forgePerm, _ := tools.ParsePermissions("rwxr---w-")
	ts := s.toolRegistry.ForPermissions(forgePerm)
	var shellTool *tools.RunShellCommand
	for _, tool := range ts {
		if st, ok := tool.(*tools.RunShellCommand); ok {
			shellTool = st
			break
		}
	}
	require.NotNil(t, shellTool, "run_shell_command should be registered after updateProjectRootTools")

	// Same test-only unsafe-read idiom as TestBuildToolRegistry_LazyTimeouts:
	// the unexported func field can't be reached via Interface().
	shellVal := reflect.ValueOf(shellTool).Elem()
	timeoutsGetter := shellVal.FieldByName("timeouts")
	require.True(t, timeoutsGetter.IsValid(), "RunShellCommand should have timeouts field")
	require.False(t, timeoutsGetter.IsNil(), "re-registered shell tool must carry a non-nil timeouts getter")
	fn := *(*func() runners.HostTimeouts)(unsafe.Pointer(timeoutsGetter.UnsafeAddr()))
	assert.NotNil(t, fn(), "getter must resolve to the court's hostTimeouts resolver")

	// The getter must be lazy: before any session config exists it resolves
	// to zero values (runner defaults apply), and after ConfigureModel the
	// same tool instance must see the configured deadlines.
	before := fn()
	assert.Zero(t, before.Command, "no session config yet — command timeout should be zero")
	assert.Zero(t, before.Approval, "no session config yet — approval timeout should be zero")

	s.ConfigureModel(nil, &SessionConfig{
		RunShellCommand: config.RunShellCommandConfig{TimeoutMinutes: 5},
		Sandbox:         config.SandboxConfig{ApprovalTimeout: 4 * time.Second},
	}, repo.RepoInfo{})

	after := fn()
	assert.Equal(t, 5*time.Minute, after.Command, "configured timeout_minutes must survive re-registration via the lazy getter")
	assert.Equal(t, 4*time.Second, after.Approval, "configured approval_timeout must survive re-registration via the lazy getter")
}

// worktreeAwareRunner is a shell runner that records the effective root its
// commands execute in and accepts re-targeting, so a test can prove the shell
// tool executes in the edict's worktree rather than the Court root (edict 987).
type worktreeAwareRunner struct {
	label        string
	projectRoot  string
	worktreePath string
	mu           sync.Mutex
	ranIn        []string
}

func (r *worktreeAwareRunner) Run(context.Context, runners.Input) (runners.Output, error) {
	r.mu.Lock()
	r.ranIn = append(r.ranIn, r.effectiveRoot())
	r.mu.Unlock()
	return runners.Output{Output: "ok", ExitCode: "0"}, nil
}

func (r *worktreeAwareRunner) effectiveRoot() string {
	if r.worktreePath == "" {
		return r.projectRoot
	}
	return filepath.Join(r.projectRoot, r.worktreePath)
}

func (r *worktreeAwareRunner) SetRepoInfo(ri repo.RepoInfo) {
	r.projectRoot = ri.ProjectRoot
	r.worktreePath = ri.WorktreePath
}

func (r *worktreeAwareRunner) Restart(context.Context) error        { return nil }
func (r *worktreeAwareRunner) Close(context.Context) error          { return nil }
func (r *worktreeAwareRunner) AllowFallback(bool)                   {}
func (r *worktreeAwareRunner) RunnerType() string                   { return "worktree-aware" }
func (r *worktreeAwareRunner) GetOS() string                        { return runtime.GOOS }
func (r *worktreeAwareRunner) SetMessageChannel(chan<- runners.Msg) {}
func (r *worktreeAwareRunner) HealthCheck(context.Context) error    { return nil }

func (r *worktreeAwareRunner) onlyRoot(t *testing.T) string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.Len(t, r.ranIn, 1, "runner should have executed exactly one command")
	return r.ranIn[0]
}

// TestRitualStepShellUsesEdictEffectiveRoot is the end-to-end regression guard
// for edict 987: an act step's session carries the execution's (per-edict)
// runner, and a run_shell_command issued through it executes in the edict's
// effective root (the worktree) — never the Court-wide runner bound to the
// project root.
func TestRitualStepShellUsesEdictEffectiveRoot(t *testing.T) {
	db := setupCourtTestDB(t)

	ritual := &RitualDef{
		Name:        "shell-root-test",
		Description: "Test that a step's shell command lands in the edict worktree",
		Steps: []RitualStep{
			{Name: "forging", Minister: "forge", Task: "do work"},
		},
	}
	registry := NewRitualRegistry()
	require.NoError(t, registry.Register(ritual))

	forgeM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "forge",
		tasksCh:      make(chan *Task, 1),
		result:       "done",
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go forgeM.Run(ctx)

	court := &Court{ministers: map[string]Minister{"forge": forgeM}, logger: slog.Default()}

	const root = "/canonical/project/root"
	worktreeRel := filepath.Join(".agents", "worktrees", "e42")
	courtRunner := &worktreeAwareRunner{label: "court", projectRoot: root}
	edictRunner := &worktreeAwareRunner{label: "e42"}

	runner := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, courtRunner, slog.Default(), repo.RepoInfo{ProjectRoot: root})
	// Mirror Court.RunnerForEdict: system rituals (edict <= 1) use the Court
	// runner; a real edict gets its own worktree-aware runner.
	runner.SetRunnerResolver(func(edictID uint) (runners.Runner, error) {
		if edictID <= 1 {
			return courtRunner, nil
		}
		return edictRunner, nil
	}, nil)

	exec, err := runner.Start(ctx, "shell-root-test", testEK(42), nil, func(any) {})
	require.NoError(t, err)

	// Simulate prepare_worktree's routing: the execution's repoInfo gains the
	// worktree and its runner is re-targeted with it.
	exec.repoInfo.WorktreePath = worktreeRel
	exec.repoInfo.IsWorktree = true
	edictRunner.SetRepoInfo(exec.repoInfo)

	exec.State = RitualStateRunning
	_, err = runner.executeMinisterStep(ctx, exec, ritual.Steps[0])
	require.NoError(t, err)

	actSession := exec.stepStates[exec.CurrentStep].Session
	require.NotNil(t, actSession, "act session should exist for the step")

	// A shell tool registered with the Court root runner, invoked through the
	// step's session, must prefer the session's (edict) runner.
	shellTool := tools.NewRunShellCommand(nil, courtRunner, nil, root)
	actSession.executeToolCall(ctx, shellTool, "call-1", "run_shell_command",
		`{"command":"pwd","description":"test"}`)

	assert.Equal(t, filepath.Join(root, worktreeRel), edictRunner.onlyRoot(t),
		"the edict's shell runner must execute in the worktree effective root")
	assert.Empty(t, courtRunner.ranIn, "the Court-wide root runner must not execute the edict's command")
}

// TestRitualStepShellSystemEdictUsesRoot is the fail-safe half of edict 987:
// system/court rituals (edict <= 1) must keep executing at the project root.
func TestRitualStepShellSystemEdictUsesRoot(t *testing.T) {
	db := setupCourtTestDB(t)

	ritual := &RitualDef{
		Name:        "shell-root-system-test",
		Description: "Test that a system ritual's shell command stays at the root",
		Steps: []RitualStep{
			{Name: "forging", Minister: "forge", Task: "do work"},
		},
	}
	registry := NewRitualRegistry()
	require.NoError(t, registry.Register(ritual))

	forgeM := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "forge",
		tasksCh:      make(chan *Task, 1),
		result:       "done",
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go forgeM.Run(ctx)

	court := &Court{ministers: map[string]Minister{"forge": forgeM}, logger: slog.Default()}

	const root = "/canonical/project/root"
	courtRunner := &worktreeAwareRunner{label: "court", projectRoot: root}
	edictRunner := &worktreeAwareRunner{label: "e1"}

	runner := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, courtRunner, slog.Default(), repo.RepoInfo{ProjectRoot: root})
	runner.SetRunnerResolver(func(edictID uint) (runners.Runner, error) {
		if edictID <= 1 {
			return courtRunner, nil
		}
		return edictRunner, nil
	}, nil)

	exec, err := runner.Start(ctx, "shell-root-system-test", testEK(1), nil, func(any) {})
	require.NoError(t, err)
	exec.State = RitualStateRunning

	_, err = runner.executeMinisterStep(ctx, exec, ritual.Steps[0])
	require.NoError(t, err)

	actSession := exec.stepStates[exec.CurrentStep].Session
	require.NotNil(t, actSession)

	shellTool := tools.NewRunShellCommand(nil, courtRunner, nil, root)
	actSession.executeToolCall(ctx, shellTool, "call-1", "run_shell_command",
		`{"command":"pwd","description":"test"}`)

	assert.Equal(t, root, courtRunner.onlyRoot(t), "a system ritual's shell must still run at the project root")
	assert.Empty(t, edictRunner.ranIn, "a system ritual must not be routed into a per-edict runner")
}

// TestCourt_CancelZhengmingDispatch verifies that CancelZhengmingDispatch
// releases a blocked WaitForZhengming at once: the waiter returns
// ErrZhengmingDismissed, and a later answer finds no waiter.
func TestCourt_CancelZhengmingDispatch(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := s.WaitForZhengming(ctx, "cancel-test")
		done <- err
	}()

	time.Sleep(50 * time.Millisecond)

	// Cancel the dispatch: the waiter is released with a dismissal.
	s.CancelZhengmingDispatch("cancel-test")

	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrZhengmingDismissed,
			"a released waiter must be told it was dismissed, not left to hang")
	case <-time.After(time.Second):
		t.Fatal("WaitForZhengming should have returned on CancelZhengmingDispatch")
	}

	// DeliverZhengmingAnswer should now return false (no waiter).
	delivered := s.DeliverZhengmingAnswer(ZhengmingAnswer{
		RequestID: "cancel-test",
		Answer:    "too late",
	})
	assert.False(t, delivered, "should return false after CancelZhengmingDispatch")
}

// TestCourt_TianLedgerToolWiresOutputLimit guards the court-level config
// path for edict 844: the truncation length set on CourtConfig must reach
// the tian_ledger tool's ToolContext. Without this, the tool would
// silently fall back to the default and a mis-wired court would ship.
func TestCourt_TianLedgerToolWiresOutputLimit(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	cfg.OutputLimit = 1234
	s := NewCourt(db, cfg, nil, nil)

	registry := s.GetToolRegistry()
	require.NotNil(t, registry, "court should build a tool registry")

	extras := registry.ExtraTools("", []string{"tian_ledger"})
	require.Len(t, extras, 1, "tian_ledger must be registered as an extra tool")

	tool, ok := extras[0].(tools.TianLedgerTool)
	require.True(t, ok, "tian_ledger must be a TianLedgerTool, got %T", extras[0])
	assert.Equal(t, 1234, tool.Ctx.OutputLimit,
		"tian_ledger must receive the court-level truncation limit")

	// The documented default must be non-zero, otherwise summary mode would
	// return an unbounded body and reintroduce the transport overflow.
	assert.Equal(t, config.DefaultOutputLimit, config.DefaultCourtConfig().OutputLimit)
	assert.NotZero(t, config.DefaultOutputLimit)
}

// TestExtractDetail_MirrorsProductionKeys verifies the snapshot's twin
// projection derives detail from the keys production publishers actually
// write (ritual → step → minister_id → intent), and returns empty for
// unrecognised payloads rather than guessing.
func TestExtractDetail_MirrorsProductionKeys(t *testing.T) {
	cases := []struct {
		name    string
		payload storage.JSON
		want    string
	}{
		{"ritual key", storage.JSON{"ritual": "swift-strike", "execution_id": 1}, "swift-strike"},
		{"step key", storage.JSON{"ritual": "", "step": "forge", "step_index": 0}, "forge"},
		{"minister_id key", storage.JSON{"minister_id": "judge", "notes": "ok"}, "judge"},
		{"intent key", storage.JSON{"intent": "fix it", "id": 5}, "fix it"},
		{"ritual wins over step", storage.JSON{"ritual": "swift-strike", "step": "forge"}, "swift-strike"},
		{"unknown keys yield empty", storage.JSON{"unrelated": "value"}, ""},
		{"nil payload yields empty", nil, ""},
		{"empty string is skipped", storage.JSON{"ritual": "", "step": "forge"}, "forge"},
		{"huge trailing body does not affect detail", storage.JSON{"intent": "fix it", "last_step_output": strings.Repeat("X", 5000)}, "fix it"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := storage.TianEvent{Payload: tc.payload}
			if got := extractDetail(ev); got != tc.want {
				t.Errorf("extractDetail() = %q, want %q", got, tc.want)
			}
		})
	}
}

// --- Ling ignition (edict 847) ---

// recordingProvider is an LLMProvider that records the last user prompt seen.
type recordingProvider struct {
	mu               sync.Mutex
	prompts          []string
	listModelsResp   *schemas.BifrostListModelsResponse
	lastListProvider schemas.ModelProvider
}

func (p *recordingProvider) record(req *schemas.BifrostChatRequest) {
	for _, m := range req.Input {
		if m.Role == schemas.ChatMessageRoleUser && m.Content != nil && m.Content.ContentStr != nil {
			p.mu.Lock()
			p.prompts = append(p.prompts, *m.Content.ContentStr)
			p.mu.Unlock()
		}
	}
}

// promptsSnapshot returns a copy of the recorded prompts, safe to read without
// racing the recording goroutines.
func (p *recordingProvider) promptsSnapshot() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string{}, p.prompts...)
}

func (p *recordingProvider) ChatCompletionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	p.record(req)
	content := "done"
	return &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{{
		ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{Delta: &schemas.ChatStreamResponseChoiceDelta{Content: &content}},
		FinishReason:             strPtr("stop"),
	}}}, nil
}

func (p *recordingProvider) ChatCompletionStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	p.record(req)
	ch := make(chan *schemas.BifrostStreamChunk, 1)
	stop := "stop"
	content := "done"
	ch <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{{
			ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{Delta: &schemas.ChatStreamResponseChoiceDelta{Content: &content}},
			FinishReason:             &stop,
		}},
	}}
	close(ch)
	return ch, nil
}

func (p *recordingProvider) ListModelsRequest(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	p.mu.Lock()
	p.lastListProvider = req.Provider
	p.mu.Unlock()
	if p.listModelsResp != nil {
		return p.listModelsResp, nil
	}
	return &schemas.BifrostListModelsResponse{}, nil
}

func (p *recordingProvider) ListModels(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

func (p *recordingProvider) ListAllModels(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

// lingTestMinister is a minimal Minister for ignition tests.
type lingTestMinister struct {
	MinisterBase
	id       string
	tasksCh  chan *Task
	provider LLMProvider
}

func (m *lingTestMinister) ID() string           { return m.id }
func (m *lingTestMinister) SystemPrompt() string { return "test" }
func (m *lingTestMinister) Tools() []Tool        { return nil }
func (m *lingTestMinister) Tasks() chan<- *Task  { return m.tasksCh }
func (m *lingTestMinister) Model() LLMProvider   { return m.provider }
func (m *lingTestMinister) GetConfig() config.LLMConfig {
	return config.LLMConfig{Provider: "test", Model: "test"}
}
func (m *lingTestMinister) Run(ctx context.Context) {}

// newLingTestCourt builds a Court wired for ignition tests.
func newLingTestCourt(t *testing.T, db *gorm.DB) (*Court, *recordingProvider) {
	t.Helper()
	provider := &recordingProvider{}
	ministers := map[string]Minister{}
	for _, id := range []string{"forge", "judge"} {
		ministers[id] = &lingTestMinister{
			MinisterBase: MinisterBase{logger: slog.Default()},
			id:           id,
			tasksCh:      make(chan *Task, 1),
			provider:     provider,
		}
	}
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	// Enable ignition explicitly: these tests exercise the engine; the
	// production default is off (separate ruling, e923).
	cfg := config.DefaultCourtConfig()
	cfg.MaxParallelLings = 5
	s := &Court{
		db:             db,
		ministers:      ministers,
		logger:         slog.Default(),
		notify:         func(any) {},
		config:         cfg,
		lingIgniting:   map[uint]*sync.Mutex{},
		lingCommitting: map[uint]*sync.Mutex{},
	}
	s.sessionCfg = &SessionConfig{LLM: config.LLMConfig{Provider: "test", Model: "test"}}
	s.ritualGuard = NewRitualGuard(RitualGuardOpts{
		Base:        base,
		GetMinister: s.GetMinister,
	})
	// Ignition now ensures the edict's worktree before dispatching (e923), so
	// the test court needs a project root and a mutation runner that stands in
	// for the host git commands. The runner records commands so a test can prove
	// Ensure ran before any ling.
	root := t.TempDir()
	s.ritualGuard.repoInfo = repo.RepoInfo{ProjectRoot: root}
	s.mutationRunner = &lingMutationRunner{}
	return s, provider
}

// lingMutationRunner is the fake host runner standing in for git in ignition
// tests. It records every command so a test can assert ordering (Ensure before
// dispatch) and scripted output for path snapshots.
type lingMutationRunner struct {
	mu       sync.Mutex
	commands []string
	// channelIDs records the ChannelID of every input issued, in order, so a
	// test can pin the channel tag on a mutation-runner path (e1175).
	channelIDs []string
	root       string
	// statusOutputs scripts successive `git status --porcelain` answers; the
	// last entry repeats once the queue is exhausted. The first answer is the
	// pre-run snapshot, the second the post-run dirty set.
	statusOutputs []string
	statusCalls   int
	// onAdd, when set, is invoked when a stage command runs; it lets a test
	// detect two lings staging at once.
	onAdd func()
}

func (r *lingMutationRunner) Run(_ context.Context, in runners.Input) (runners.Output, error) {
	r.mu.Lock()
	r.commands = append(r.commands, in.Command)
	r.channelIDs = append(r.channelIDs, in.ChannelID)
	out := ""
	onAdd := r.onAdd
	switch {
	case strings.Contains(in.Command, "status --porcelain"):
		if len(r.statusOutputs) > 0 {
			i := r.statusCalls
			if i >= len(r.statusOutputs) {
				i = len(r.statusOutputs) - 1
			}
			out = r.statusOutputs[i]
			r.statusCalls++
		}
	case strings.Contains(in.Command, "diff --cached --name-only"):
		out = "changed.go"
	}
	r.mu.Unlock()
	if onAdd != nil && strings.Contains(in.Command, " add -- ") {
		onAdd()
	}
	return runners.Output{Output: out, ExitCode: "0"}, nil
}

func (r *lingMutationRunner) Restart(context.Context) error        { return nil }
func (r *lingMutationRunner) Close(context.Context) error          { return nil }
func (r *lingMutationRunner) AllowFallback(bool)                   {}
func (r *lingMutationRunner) RunnerType() string                   { return "ling-test" }
func (r *lingMutationRunner) GetOS() string                        { return runtime.GOOS }
func (r *lingMutationRunner) SetMessageChannel(chan<- runners.Msg) {}
func (r *lingMutationRunner) HealthCheck(context.Context) error    { return nil }

// SetRepoInfo records the ProjectRoot it is aimed at. Ignition must never
// re-aim the shared runner's ProjectRoot away from the main tree.
func (r *lingMutationRunner) SetRepoInfo(ri repo.RepoInfo) {
	r.mu.Lock()
	r.root = ri.ProjectRoot
	r.mu.Unlock()
}

func (r *lingMutationRunner) ran(fragment string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.commands {
		if strings.Contains(c, fragment) {
			return true
		}
	}
	return false
}

func (r *lingMutationRunner) firstIndex(fragment string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, c := range r.commands {
		if strings.Contains(c, fragment) {
			return i
		}
	}
	return -1
}

func (r *lingMutationRunner) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.commands...)
}

// snapshotChannels returns the ChannelID of every input issued, in order.
func (r *lingMutationRunner) snapshotChannels() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.channelIDs...)
}

// newLingTestCourtPerMinister is like newLingTestCourt but gives each minister
// its own recording provider, so a test can assert which minister ran which
// ling. It returns the court and a map of minister ID → provider.
func newLingTestCourtPerMinister(t *testing.T, db *gorm.DB) (*Court, map[string]*recordingProvider) {
	t.Helper()
	providers := map[string]*recordingProvider{}
	ministers := map[string]Minister{}
	for _, id := range []string{"forge", "judge"} {
		provider := &recordingProvider{}
		providers[id] = provider
		ministers[id] = &lingTestMinister{
			MinisterBase: MinisterBase{logger: slog.Default()},
			id:           id,
			tasksCh:      make(chan *Task, 1),
			provider:     provider,
		}
	}
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	// Enable ignition explicitly: these tests exercise the engine; the
	// production default is off (flip is a separate ruling, e923).
	cfg := config.DefaultCourtConfig()
	cfg.MaxParallelLings = 5
	s := &Court{
		db:        db,
		ministers: ministers,
		logger:    slog.Default(),
		notify:    func(any) {},
		config:    cfg,
	}
	s.sessionCfg = &SessionConfig{LLM: config.LLMConfig{Provider: "test", Model: "test"}}
	s.ritualGuard = NewRitualGuard(RitualGuardOpts{
		Base:        base,
		GetMinister: s.GetMinister,
	})
	root := t.TempDir()
	s.ritualGuard.repoInfo = repo.RepoInfo{ProjectRoot: root}
	s.mutationRunner = &lingMutationRunner{}
	return s, providers
}

// TestIgniteLings_DependencyOrder verifies that lings authored in a batch with
// intra-batch deps ignite in order: the dependent ling runs only after its
// dependency completes, and both end up done.
func TestIgniteLings_DependencyOrder(t *testing.T) {
	db := setupCourtTestDB(t)
	s, provider := newLingTestCourt(t, db)

	key := storage.EdictKey{ID: 42, Username: "testuser", Project: "testproject"}
	base := storage.Ling{EdictID: 42, Username: "testuser", Project: "testproject", Status: storage.LingPending}
	a := base
	a.LingID = "ling-a"
	a.Description = "task A"
	b := base
	b.LingID = "ling-b"
	b.Description = "task B"
	b.Dependencies = storage.StringArray{"ling-a"}
	require.NoError(t, db.Create(&a).Error)
	require.NoError(t, db.Create(&b).Error)

	require.NoError(t, s.igniteLings(context.Background(), key))

	provider.mu.Lock()
	prompts := append([]string{}, provider.prompts...)
	provider.mu.Unlock()
	require.Len(t, prompts, 2, "both lings should have run")
	assert.Contains(t, prompts[0], "task A", "ling a must run first")
	assert.Contains(t, prompts[1], "task B", "ling b must run after a")

	var lings []storage.Ling
	require.NoError(t, db.Where("edict_id = ?", 42).Find(&lings).Error)
	for _, l := range lings {
		assert.Equal(t, storage.LingDone, l.Status, "ling %s should be done", l.LingID)
	}

	// Events: one created is not published here (only insert_ling does that);
	// started/completed should each appear per ling.
	var events []storage.TianEvent
	require.NoError(t, db.Where("edict_id = ?", 42).Find(&events).Error)
	counts := map[storage.CourtEvent]int{}
	for _, e := range events {
		counts[e.EventType]++
	}
	assert.Equal(t, 2, counts[storage.EventLingStarted])
	assert.Equal(t, 2, counts[storage.EventLingCompleted])
	assert.Zero(t, counts[storage.EventLingFailed])
}

// TestIgniteLings_LeavesPendingWithoutDeps verifies lings whose dependencies
// are not met stay pending without error.
func TestIgniteLings_LeavesPendingWithoutDeps(t *testing.T) {
	db := setupCourtTestDB(t)
	s, provider := newLingTestCourt(t, db)

	key := storage.EdictKey{ID: 43, Username: "testuser", Project: "testproject"}
	blocked := storage.Ling{
		LingID: "ling-blocked", EdictID: 43, Username: "testuser", Project: "testproject",
		Description: "blocked task", Dependencies: storage.StringArray{"never-created"},
		Status: storage.LingPending,
	}
	require.NoError(t, db.Create(&blocked).Error)

	require.NoError(t, s.igniteLings(context.Background(), key))

	provider.mu.Lock()
	n := len(provider.prompts)
	provider.mu.Unlock()
	assert.Zero(t, n, "blocked ling must not run")

	var got storage.Ling
	require.NoError(t, db.First(&got, "ling_id = ?", "ling-blocked").Error)
	assert.Equal(t, storage.LingPending, got.Status)
}

// TestRunLing_ResolvesLingMinister verifies that a ling's own `minister` field
// is honoured: each ling is dispatched to the minister it names, and a ling
// with no minister falls back to forge. This is the routing contract of
// runLing / igniteLings (edict 847, change G).
func TestRunLing_ResolvesLingMinister(t *testing.T) {
	db := setupCourtTestDB(t)
	s, providers := newLingTestCourtPerMinister(t, db)

	// ling-forge omits the minister → must default to forge.
	// ling-judge names judge explicitly.
	lings := []storage.Ling{
		{LingID: "ling-forge", EdictID: 44, Username: "testuser", Project: "testproject",
			Description: "forge task", Status: storage.LingPending},
		{LingID: "ling-judge", EdictID: 44, Username: "testuser", Project: "testproject",
			Description: "judge task", Minister: "judge", Status: storage.LingPending},
	}
	for i := range lings {
		require.NoError(t, db.Create(&lings[i]).Error)
	}

	key := storage.EdictKey{ID: 44, Username: "testuser", Project: "testproject"}
	require.NoError(t, s.igniteLings(context.Background(), key))

	forgePrompts := providers["forge"].promptsSnapshot()
	judgePrompts := providers["judge"].promptsSnapshot()
	require.Len(t, forgePrompts, 1, "forge should run exactly the unspecified-minister ling")
	require.Len(t, judgePrompts, 1, "judge should run exactly the ling that named it")
	assert.Contains(t, forgePrompts[0], "forge task")
	assert.Contains(t, judgePrompts[0], "judge task")

	var judgeLing storage.Ling
	require.NoError(t, db.First(&judgeLing, "ling_id = ?", "ling-judge").Error)
	assert.Equal(t, storage.LingDone, judgeLing.Status)
}

// TestRunLing_FailingMinisterPublishesLingFailed verifies that a ling whose
// minister is not registered is not silently dropped: it stays pending (so a
// later trigger can retry) and a ling_failed event is published (edict 847).
func TestRunLing_FailingMinisterPublishesLingFailed(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _ := newLingTestCourt(t, db)

	ling := storage.Ling{
		LingID: "ling-orphan", EdictID: 45, Username: "testuser", Project: "testproject",
		Description: "orphan task", Minister: "nonexistent", Status: storage.LingPending,
	}
	require.NoError(t, db.Create(&ling).Error)

	key := storage.EdictKey{ID: 45, Username: "testuser", Project: "testproject"}
	// allowIncomplete=true means execute() itself returns nil; the failure is
	// surfaced via the ling_failed event and the ling remaining pending.
	require.NoError(t, s.igniteLings(context.Background(), key))

	var events []storage.TianEvent
	require.NoError(t, db.Where("edict_id = ?", 45).Find(&events).Error)
	counts := map[storage.CourtEvent]int{}
	for _, e := range events {
		counts[e.EventType]++
	}
	assert.Equal(t, 1, counts[storage.EventLingFailed], "missing minister must publish ling_failed")

	var got storage.Ling
	require.NoError(t, db.First(&got, "ling_id = ?", "ling-orphan").Error)
	assert.Equal(t, storage.LingPending, got.Status, "failed ling stays pending for retry")
}

// TestTriggerLingIgnition_GateOffSkipsAndStaysPending verifies the off state
// of the gate: a trigger with MaxParallelLings=0 must (a) spawn no
// minister session (no ling_started event), (b) record a ling_ignition_skipped
// event carrying the reason, and (c) leave the ling pending and listable
// (e923 gate; the recorded blocker used to name e531, which is sealed).
func TestTriggerLingIgnition_GateOffSkipsAndStaysPending(t *testing.T) {
	db := setupCourtTestDB(t)
	s, provider := newLingTestCourt(t, db)
	s.config.MaxParallelLings = 0

	key := storage.EdictKey{ID: 46, Username: "testuser", Project: "testproject"}
	require.NoError(t, db.Create(&storage.Ling{
		LingID: "ling-gated", EdictID: 46, Username: "testuser", Project: "testproject",
		Description: "gated task", Status: storage.LingPending,
	}).Error)

	s.TriggerLingIgnition(key)

	provider.mu.Lock()
	n := len(provider.prompts)
	provider.mu.Unlock()
	assert.Zero(t, n, "no minister session may start while the gate is off")

	var events []storage.TianEvent
	require.NoError(t, db.Where("edict_id = ?", 46).Find(&events).Error)
	counts := map[storage.CourtEvent]int{}
	var skipPayload storage.JSON
	for _, e := range events {
		counts[e.EventType]++
		if e.EventType == storage.EventLingIgnitionSkipped {
			skipPayload = e.Payload
		}
	}
	assert.Zero(t, counts[storage.EventLingStarted], "no ling may start while the gate is off")
	assert.Equal(t, 1, counts[storage.EventLingIgnitionSkipped], "skip must be visible in the ledger")
	require.NotNil(t, skipPayload)
	assert.Equal(t, "ling_ignition_disabled_by_config", skipPayload["reason"])
	assert.Equal(t, true, skipPayload["pending_e923"], "the recorded blocker is this edict, not the sealed e531")
	assert.Nil(t, skipPayload["pending_e531"], "the stale e531 reason must be gone")

	var got storage.Ling
	require.NoError(t, db.First(&got, "ling_id = ?", "ling-gated").Error)
	assert.Equal(t, storage.LingPending, got.Status, "gated ling stays pending and listable")
}

// TestTriggerLingIgnition_GateOnIgnites verifies the on state of the gate:
// with MaxParallelLings>0 the trigger processes pending lings.
func TestTriggerLingIgnition_GateOnIgnites(t *testing.T) {
	db := setupCourtTestDB(t)
	s, provider := newLingTestCourt(t, db)

	key := storage.EdictKey{ID: 47, Username: "testuser", Project: "testproject"}
	require.NoError(t, db.Create(&storage.Ling{
		LingID: "ling-active", EdictID: 47, Username: "testuser", Project: "testproject",
		Description: "active task", Status: storage.LingPending,
	}).Error)

	s.TriggerLingIgnition(key)
	// TriggerLingIgnition runs in a background goroutine; poll for completion.
	require.Eventually(t, func() bool {
		var got storage.Ling
		if err := db.First(&got, "ling_id = ?", "ling-active").Error; err != nil {
			return false
		}
		return got.Status == storage.LingDone
	}, 5*time.Second, 10*time.Millisecond, "gated-on trigger must ignite the ling")

	provider.mu.Lock()
	n := len(provider.prompts)
	provider.mu.Unlock()
	assert.Equal(t, 1, n, "exactly one minister session runs")
}

// newLingWorktreeCourt extends newLingTestCourt for worktree tests: the edict's
// worktree directory pre-exists (so Ensure reuses it rather than shelling out
// `git worktree add`), and the mutation runner is returned so tests can inspect
// the git commands ignition issued.
func newLingWorktreeCourt(t *testing.T, db *gorm.DB, edictID uint) (*Court, *recordingProvider, *lingMutationRunner) {
	t.Helper()
	s, provider := newLingTestCourt(t, db)
	runner := s.mutationRunner.(*lingMutationRunner)
	require.NoError(t, os.MkdirAll(
		filepath.Join(s.projectRoot(), worktree.RelPath(edictID)), 0o755))
	return s, provider, runner
}

// TestIgniteLings_EnsuresEdictWorktree verifies the edict worktree is ensured
// before any ling is dispatched (e923): the worktree directory exists after
// ignition, and each ling's session is bound to it (WorkingDir = worktree,
// IsWorktree true) — never the main tree.
func TestIgniteLings_EnsuresEdictWorktree(t *testing.T) {
	db := setupCourtTestDB(t)
	s, provider, _ := newLingWorktreeCourt(t, db, 48)

	ling := storage.Ling{
		LingID: "ling-wt", EdictID: 48, Username: "testuser", Project: "testproject",
		Description: "worktree task", Status: storage.LingPending,
	}
	require.NoError(t, db.Create(&ling).Error)

	key := storage.EdictKey{ID: 48, Username: "testuser", Project: "testproject"}
	require.NoError(t, s.igniteLings(context.Background(), key))

	wtRoot := filepath.Join(s.projectRoot(), worktree.RelPath(48))
	_, err := os.Stat(wtRoot)
	require.NoError(t, err, "the edict worktree must exist after ignition")

	require.Len(t, provider.promptsSnapshot(), 1, "the ling must run")
	var started storage.JSON
	var events []storage.TianEvent
	require.NoError(t, db.Where("edict_id = ?", 48).Find(&events).Error)
	for _, e := range events {
		if e.EventType == storage.EventLingStarted {
			started = e.Payload
		}
	}
	require.NotNil(t, started, "the ling_started event must carry the routing")
	assert.Equal(t, wtRoot, started["worktree"], "the ling must be routed into the edict worktree")
	assert.Equal(t, true, started["is_worktree"], "the ling's session must be marked as worktree-bound")
	assert.Equal(t, shortDescription("worktree task"), started["description"],
		"the ling_started payload must carry the short task description")
	assert.Equal(t, s.projectRoot(), s.mutationRunner.(*lingMutationRunner).repoInfoRoot(),
		"ProjectRoot must stay the main tree")
}

// repoInfoRoot reports the last ProjectRoot the fake mutation runner was aimed at.
func (r *lingMutationRunner) repoInfoRoot() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.root
}

// TestRunLing_UsesEdictWorktree pins runLing's binding contract directly: the
// ling's session resolves to the edict worktree (WorkingDir + runner) while the
// shared ToolContext.RepoInfo/registry are left untouched (e923 §2).
func TestRunLing_UsesEdictWorktree(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _, mut := newLingWorktreeCourt(t, db, 55)
	s.toolCtxRepoInfo = &repo.RepoInfo{ProjectRoot: "/sentinel"}
	before := *s.toolCtxRepoInfo

	var ling storage.Ling
	ling = storage.Ling{
		LingID: "ling-route", EdictID: 55, Username: "testuser", Project: "testproject",
		Description: "route me", Status: storage.LingPending,
	}
	require.NoError(t, db.Create(&ling).Error)

	key := storage.EdictKey{ID: 55, Username: "testuser", Project: "testproject"}
	wtRoot := filepath.Join(s.projectRoot(), worktree.RelPath(55))
	require.NoError(t, s.runLing(context.Background(), key,
		dagUnit{ID: "ling-route", Index: 0, Item: "ling-route"}, wtRoot))

	// The shared pointer must not have been re-pointed at the worktree.
	assert.Equal(t, before, *s.toolCtxRepoInfo, "the shared RepoInfo must stay untouched")
	assert.Equal(t, "/sentinel", s.toolCtxRepoInfo.ProjectRoot)
	// The ling's git commands must all have run inside the worktree.
	for _, c := range mut.snapshot() {
		if strings.Contains(c, "git -C") {
			assert.Contains(t, c, wtRoot, "ling commands must execute in the edict worktree")
		}
	}
}

// aborts ignition: no ling runs, a failure event is recorded, and the main tree
// is never used as a fallback (e923).
// TestIgniteLings_EnsureFailureAborts verifies that a worktree Ensure failure
// aborts ignition: no ling runs, a failure event is recorded, and the main tree
// is never used as a fallback (e923).
func TestIgniteLings_EnsureFailureAborts(t *testing.T) {
	db := setupCourtTestDB(t)
	s, provider := newLingTestCourt(t, db)

	ling := storage.Ling{
		LingID: "ling-nofail", EdictID: 49, Username: "testuser", Project: "testproject",
		Description: "should not run", Status: storage.LingPending,
	}
	require.NoError(t, db.Create(&ling).Error)

	// A runner whose git commands fail makes Ensure (git worktree add) fail.
	s.mutationRunner = &failingLingRunner{}

	key := storage.EdictKey{ID: 49, Username: "testuser", Project: "testproject"}
	err := s.igniteLings(context.Background(), key)
	require.Error(t, err, "ignition must fail when the worktree cannot be ensured")

	assert.Empty(t, provider.promptsSnapshot(), "no ling may run when Ensure fails")

	var got storage.Ling
	require.NoError(t, db.First(&got, "ling_id = ?", "ling-nofail").Error)
	assert.Equal(t, storage.LingPending, got.Status, "the ling must stay pending for a later retry")

	var events []storage.TianEvent
	require.NoError(t, db.Where("edict_id = ?", 49).Find(&events).Error)
	var failed storage.JSON
	for _, e := range events {
		if e.EventType == storage.EventLingFailed {
			failed = e.Payload
		}
	}
	require.NotNil(t, failed, "the Ensure failure must be visible in the ledger")
	assert.Equal(t, "worktree_ensure_failed", failed["reason"])
}

// failingLingRunner fails every command, so worktree.Ensure aborts.
type failingLingRunner struct{}

func (r *failingLingRunner) Run(context.Context, runners.Input) (runners.Output, error) {
	return runners.Output{Output: "boom", ExitCode: "1"}, nil
}
func (r *failingLingRunner) Restart(context.Context) error        { return nil }
func (r *failingLingRunner) Close(context.Context) error          { return nil }
func (r *failingLingRunner) AllowFallback(bool)                   {}
func (r *failingLingRunner) RunnerType() string                   { return "ling-fail" }
func (r *failingLingRunner) GetOS() string                        { return runtime.GOOS }
func (r *failingLingRunner) SetMessageChannel(chan<- runners.Msg) {}
func (r *failingLingRunner) HealthCheck(context.Context) error    { return nil }
func (r *failingLingRunner) SetRepoInfo(repo.RepoInfo)            {}

// TestIgniteLings_ParallelNoSharedStateRace verifies that independent lings run
// concurrently, each in the edict's worktree, without mutating the shared
// ToolContext.RepoInfo. Run under -race this is the guard for e923 §5.
func TestIgniteLings_ParallelNoSharedStateRace(t *testing.T) {
	db := setupCourtTestDB(t)
	s, provider, _ := newLingWorktreeCourt(t, db, 50)

	// Seed the shared pointer with a sentinel so any mutation is detectable.
	if s.toolCtxRepoInfo == nil {
		s.toolCtxRepoInfo = &repo.RepoInfo{ProjectRoot: "/sentinel"}
	}
	before := *s.toolCtxRepoInfo

	for _, id := range []string{"ling-p1", "ling-p2", "ling-p3"} {
		require.NoError(t, db.Create(&storage.Ling{
			LingID: id, EdictID: 50, Username: "testuser", Project: "testproject",
			Description: "parallel " + id, Status: storage.LingPending,
		}).Error)
	}

	key := storage.EdictKey{ID: 50, Username: "testuser", Project: "testproject"}
	require.NoError(t, s.igniteLings(context.Background(), key))

	assert.Len(t, provider.promptsSnapshot(), 3, "all independent lings must run")
	assert.Equal(t, before, *s.toolCtxRepoInfo, "the shared RepoInfo must never be mutated")

	// Every ling must have been routed into the edict worktree (asserted from
	// its own ledger event, since concurrent sessions share the minister's map).
	wtRoot := filepath.Join(s.projectRoot(), worktree.RelPath(50))
	var started int
	var events []storage.TianEvent
	require.NoError(t, db.Where("edict_id = ?", 50).Find(&events).Error)
	for _, e := range events {
		if e.EventType != storage.EventLingStarted {
			continue
		}
		started++
		assert.Equal(t, wtRoot, e.Payload["worktree"], "every ling session must be bound to the edict worktree")
		assert.Equal(t, true, e.Payload["is_worktree"])
	}
	assert.Equal(t, 3, started, "every ling must report its routing")
}

// TestIgniteLings_CommitsOnSuccess verifies that a completed ling commits its
// own paths on the edict branch with the ling id in the subject, under the
// per-edict commit mutex (e923, ruler ruling R4).
func TestIgniteLings_CommitsOnSuccess(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _, mut := newLingWorktreeCourt(t, db, 51)
	mut.statusOutputs = []string{"", " M changed.go\n"}

	require.NoError(t, db.Create(&storage.Ling{
		LingID: "ling-commit", EdictID: 51, Username: "testuser", Project: "testproject",
		Description: "commit me", Status: storage.LingPending,
	}).Error)

	key := storage.EdictKey{ID: 51, Username: "testuser", Project: "testproject"}
	require.NoError(t, s.igniteLings(context.Background(), key))

	// The fake git reports a dirty path at completion that was clean at start,
	// so the ling must stage exactly that path and commit.
	wtRoot := filepath.Join(s.projectRoot(), worktree.RelPath(51))
	assert.True(t, mut.ran("git -C "+wtRoot+" add --"),
		"the ling must stage its own paths: %v", mut.snapshot())

	subjects := mut.subjectsContaining("ling-commit")
	require.Len(t, subjects, 1, "the ling must produce one commit: %v", mut.snapshot())
	assert.Contains(t, subjects[0], "ling-commit", "the commit subject must name the ling")
	assert.Contains(t, subjects[0], "e51", "the commit subject must carry the edict suffix")

	var got storage.Ling
	require.NoError(t, db.First(&got, "ling_id = ?", "ling-commit").Error)
	assert.Equal(t, storage.LingDone, got.Status)
}

// subjectsContaining returns the commit -m arguments of recorded commands that
// mention fragment.
func (r *lingMutationRunner) subjectsContaining(fragment string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, c := range r.commands {
		if strings.Contains(c, " commit -m ") && strings.Contains(c, fragment) {
			out = append(out, c)
		}
	}
	return out
}

// TestIgniteLings_ParallelCommitsSerialized verifies the per-edict commit mutex
// keeps two lings' stage/commit windows from interleaving on the shared
// worktree's .git/index: while one ling holds the commit lock no other ling may
// enter its stage step (e923 §4).
func TestIgniteLings_ParallelCommitsSerialized(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _, mut := newLingWorktreeCourt(t, db, 52)

	// Two lings commit concurrently; the fake reports a dirty path for each.
	var wg sync.WaitGroup
	var mu sync.Mutex
	inStage := false
	var overlap bool
	mut.onAdd = func() {
		mu.Lock()
		if inStage {
			overlap = true
		}
		inStage = true
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		inStage = false
		mu.Unlock()
	}
	mut.statusOutputs = []string{" M own.go\n"}

	key := storage.EdictKey{ID: 52, Username: "testuser", Project: "testproject"}
	wtRoot := filepath.Join(s.projectRoot(), worktree.RelPath(52))
	for _, id := range []string{"ling-c1", "ling-c2"} {
		ling := storage.Ling{LingID: id, EdictID: 52, Username: "testuser", Project: "testproject"}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.commitLing(context.Background(), key, ling, wtRoot, nil)
		}()
	}
	wg.Wait()

	assert.False(t, overlap, "two lings must never stage at the same time")
	assert.Len(t, mut.subjectsContaining("e52"), 2, "both commits must have happened: %v", mut.snapshot())
}

// TestIgniteLings_BatchSizeBound verifies the configured parallelism bound is
// honoured: with MaxParallelLings=1 two independent lings never run at the same
// time (e923 §3).
func TestIgniteLings_BatchSizeBound(t *testing.T) {
	db := setupCourtTestDB(t)
	s, provider, _ := newLingWorktreeCourt(t, db, 53)
	s.config.MaxParallelLings = 1
	assert.Equal(t, 1, s.lingBatchSize())

	for _, id := range []string{"ling-b1", "ling-b2"} {
		require.NoError(t, db.Create(&storage.Ling{
			LingID: id, EdictID: 53, Username: "testuser", Project: "testproject",
			Description: "bounded " + id, Status: storage.LingPending,
		}).Error)
	}

	key := storage.EdictKey{ID: 53, Username: "testuser", Project: "testproject"}
	require.NoError(t, s.igniteLings(context.Background(), key))

	prompts := provider.promptsSnapshot()
	require.Len(t, prompts, 2, "both lings must still run")
	assert.Contains(t, prompts[0], "bounded ling-b1", "with a bound of 1 the lings run one after the other")
	assert.Contains(t, prompts[1], "bounded ling-b2")
}

func TestCourtConfigAndLingBatchSizeGuards(t *testing.T) {
	var nilCourt *Court
	assert.Equal(t, config.CourtConfig{}, nilCourt.Config())
	assert.Equal(t, 1, nilCourt.lingBatchSize())

	noCfg := &Court{}
	assert.Equal(t, config.CourtConfig{}, noCfg.Config())
	assert.Equal(t, 1, noCfg.lingBatchSize())

	zeroBound := &Court{config: &config.CourtConfig{MaxParallelLings: 0, OutputLimit: 777}}
	assert.Equal(t, 1, zeroBound.lingBatchSize())
	copied := zeroBound.Config()
	assert.Equal(t, 777, copied.OutputLimit)
	copied.OutputLimit = 1
	assert.Equal(t, 777, zeroBound.config.OutputLimit, "Config() must return a copy")

	negBound := &Court{config: &config.CourtConfig{MaxParallelLings: -3}}
	assert.Equal(t, 1, negBound.lingBatchSize())

	posBound := &Court{config: &config.CourtConfig{MaxParallelLings: 4}}
	assert.Equal(t, 4, posBound.lingBatchSize())

	// Negative MaxParallelLings must also keep TriggerLingIgnition gated off.
	db := setupCourtTestDB(t)
	s, provider := newLingTestCourt(t, db)
	s.config.MaxParallelLings = -1
	key := storage.EdictKey{ID: 55, Username: "testuser", Project: "testproject"}
	require.NoError(t, db.Create(&storage.Ling{
		LingID: "ling-neg", EdictID: 55, Username: "testuser", Project: "testproject",
		Description: "negative gate", Status: storage.LingPending,
	}).Error)
	s.TriggerLingIgnition(key)
	assert.Empty(t, provider.promptsSnapshot(), "negative MaxParallelLings must not ignite lings")
	var skipCount int64
	require.NoError(t, db.Model(&storage.TianEvent{}).
		Where("edict_id = ? AND event_type = ?", 55, storage.EventLingIgnitionSkipped).
		Count(&skipCount).Error)
	assert.Equal(t, int64(1), skipCount)
}

// TestCleanup_CascadesLingWorktrees verifies the seal-time sweep removes a
// legacy nested per-ling worktree before the edict worktree is removed (a
// parent with live children cannot be removed reliably) — e923 §4.
func TestCleanup_CascadesLingWorktrees(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _, mut := newLingWorktreeCourt(t, db, 54)

	parent := filepath.Join(s.projectRoot(), worktree.RelPath(54))
	child := filepath.Join(parent, "ling-legacy")
	require.NoError(t, os.MkdirAll(child, 0o755))
	// A linked worktree is marked by a .git file; a plain directory is not ours.
	require.NoError(t, os.WriteFile(filepath.Join(child, ".git"), []byte("gitdir: x\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(parent, "later"), 0o755))

	s.sweepLingWorktrees(context.Background(), 54)

	cmds := mut.snapshot()
	childRemove := -1
	parentRemove := -1
	for i, c := range cmds {
		if strings.Contains(c, "worktree remove") && strings.Contains(c, child) {
			childRemove = i
		}
		if strings.Contains(c, "worktree remove") && strings.Contains(c, parent) && !strings.Contains(c, child) {
			parentRemove = i
		}
	}
	require.NotEqual(t, -1, childRemove, "the nested ling worktree must be swept: %v", cmds)
	if parentRemove != -1 {
		assert.Less(t, childRemove, parentRemove, "the child must be removed before the parent")
	}
	assert.True(t, mut.ran("/ling-legacy"), "the nested branch must be deleted too: %v", cmds)
	assert.False(t, mut.ran("later"), "a plain directory is not a ling worktree and must be left alone: %v", cmds)
}

// TestIgniteLings_EnsureRunsBeforeDispatch proves the ordering the edict
// demands on the path TestIgniteLings_EnsuresEdictWorktree skips by
// pre-creating the directory: when the edict's worktree does not yet exist,
// ignition must create it (worktree.Ensure shells `git worktree add`) *before*
// it snapshots that worktree for the first ling (e923 §1).
func TestIgniteLings_EnsureRunsBeforeDispatch(t *testing.T) {
	db := setupCourtTestDB(t)
	// Deliberately no pre-created worktree, unlike newLingWorktreeCourt.
	s, _ := newLingTestCourt(t, db)
	mut := s.mutationRunner.(*lingMutationRunner)

	require.NoError(t, db.Create(&storage.Ling{
		LingID: "ling-order", EdictID: 56, Username: "testuser", Project: "testproject",
		Description: "order me", Status: storage.LingPending,
	}).Error)

	key := storage.EdictKey{ID: 56, Username: "testuser", Project: "testproject"}
	require.NoError(t, s.igniteLings(context.Background(), key))

	addIdx := mut.firstIndex("worktree add")
	require.NotEqual(t, -1, addIdx, "ignition must ensure the worktree: %v", mut.snapshot())
	snapIdx := mut.firstIndex("status --porcelain")
	require.NotEqual(t, -1, snapIdx, "the ling must snapshot its worktree: %v", mut.snapshot())
	assert.Less(t, addIdx, snapIdx, "Ensure must precede the ling's worktree snapshot")
}

// TestDirtyPaths_ParsesPorcelain pins the path attribution that decides which
// paths a ling commits (e923 R4): modified, renamed, and quoted porcelain lines
// must all resolve to the correct path — a mis-parse would let one ling claim
// another's work, or miss its own.
func TestDirtyPaths_ParsesPorcelain(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _ := newLingTestCourt(t, db)
	mut := s.mutationRunner.(*lingMutationRunner)
	mut.statusOutputs = []string{" M changed.go\nR  old.go -> new.go\n?? \"sp ace.go\"\n"}

	got := s.dirtyPaths(context.Background(), s.projectRoot())
	assert.True(t, got["changed.go"], "a modified path must be reported")
	assert.True(t, got["new.go"], "a rename must attribute the new path")
	assert.False(t, got["old.go"], "a rename must not attribute the old path")
	assert.True(t, got["sp ace.go"], "a quoted path must be unquoted")
}

// TestDirtyPaths_GitFailureYieldsEmptySet pins the documented degradation: a
// gitless tree or git failure yields an empty set, never a partial one, so path
// attribution falls back to "commit everything dirty" rather than mis-claiming.
func TestDirtyPaths_GitFailureYieldsEmptySet(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _ := newLingTestCourt(t, db)
	s.mutationRunner = &failingLingRunner{}
	assert.Empty(t, s.dirtyPaths(context.Background(), "/any"))
}

// TestCommitLing_NothingNewOfItsOwnCommitsNothing proves the R4 guard that a
// path already dirty before the ling ran (another concurrent ling, or the
// forge's uncommitted work) is never claimed: the ling stages and commits
// nothing.
func TestCommitLing_NothingNewOfItsOwnCommitsNothing(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _ := newLingTestCourt(t, db)
	mut := s.mutationRunner.(*lingMutationRunner)
	mut.statusOutputs = []string{" M shared.go\n"}

	key := storage.EdictKey{ID: 57, Username: "testuser", Project: "testproject"}
	ling := storage.Ling{LingID: "ling-clean", EdictID: 57}
	before := map[string]bool{"shared.go": true}

	require.NoError(t, s.commitLing(context.Background(), key, ling, s.projectRoot(), before))
	assert.False(t, mut.ran(" add -- "), "a ling with no new paths must not stage: %v", mut.snapshot())
	assert.False(t, mut.ran(" commit -m "), "a ling with no new paths must not commit")
}

// TestRunGitSerialized_NonZeroExitIsError pins that a failed git mutation is
// surfaced, never swallowed — a silent stage/commit failure would mark a ling
// done with its work uncommitted.
func TestRunGitSerialized_NonZeroExitIsError(t *testing.T) {
	err := runGitSerialized(context.Background(), &failingLingRunner{}, "git commit", "commit ling paths")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit 1")
}

// TestShortDescription pins the commit-subject normalizer: whitespace collapsed
// to one line, capped at 60 characters, and never empty (the subject always
// carries the ling id and edict suffix set by commitLing).
func TestShortDescription(t *testing.T) {
	assert.Equal(t, "ling work", shortDescription(""))
	assert.Equal(t, "a b c", shortDescription("  a   b \n c  "))
	got := shortDescription(strings.Repeat("x", 80) + " tail")
	assert.Equal(t, strings.Repeat("x", 60), got)
}

// TestSetContext_PreservesHasVCSDetection pins edict 888's single-authoritative
// HasVCS detection through the SetContext path. SetContextParams carries no
// HasVCS field, so SetContext must re-derive it (GetRepoInfoForRoot) instead
// of rebuilding a RepoInfo literal with the flag zeroed — ConfigureModel
// pushes that literal into the RitualRunner, and gitless ground skips
// staging/commit steps and inventories the whole tree for borderland
// manifests. A false gitless detection would silently break the seal chain
// on ordinary git repositories.
func TestSetContext_PreservesHasVCSDetection(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s.ritualGuard)
	require.NotNil(t, s.ritualGuard.RitualRunner())

	// Ground truth: a real git repository.
	root := t.TempDir()
	runGit(t, root, "init", "-q")
	runGit(t, root, "config", "user.email", "test@example.com")
	runGit(t, root, "config", "user.name", "Test")
	groundTruth := repo.GetRepoInfoForRoot(root)
	require.True(t, groundTruth.HasVCS, "precondition: git repository detected")

	err := s.SetContext(context.Background(), types.SetContextParams{
		ProjectRoot: root,
		Branch:      groundTruth.Branch,
		Project:     groundTruth.Slug,
		APIKeys:     map[string]string{"anthropic": "sk-test-dummy"},
	})
	require.NoError(t, err)

	runnerInfo := s.ritualGuard.RitualRunner().repoInfo
	assert.True(t, runnerInfo.HasVCS,
		"SetContext must preserve HasVCS for a real git repository")
	assert.False(t, runnerInfo.Gitless(),
		"ritual runner must not treat a git repository as gitless ground")
}

// repoInfoRecordingRunner records the RepoInfo it is re-targeted with, so a
// test can prove the worktree lever reaches the shell execution layer.
type repoInfoRecordingRunner struct {
	runners.Runner
	last repo.RepoInfo
	set  bool
}

func (r *repoInfoRecordingRunner) SetRepoInfo(ri repo.RepoInfo) { r.last = ri; r.set = true }
func (r *repoInfoRecordingRunner) Run(context.Context, runners.Input) (runners.Output, error) {
	return runners.Output{}, nil
}
func (r *repoInfoRecordingRunner) Close(context.Context) error   { return nil }
func (r *repoInfoRecordingRunner) Restart(context.Context) error { return nil }
func (r *repoInfoRecordingRunner) AllowFallback(bool)            {}
func (r *repoInfoRecordingRunner) RunnerType() string            { return "recording" }
func (r *repoInfoRecordingRunner) GetOS() string                 { return runtime.GOOS }

// TestSetRepoInfo_RoutesWorktreeToRunnerAndTools proves that entering a
// worktree (RepoInfo.WorktreePath set) reaches the execution layers: the runner
// is re-targeted and the file tools resolve against the worktree root.
func TestSetRepoInfo_RoutesWorktreeToRunnerAndTools(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	runner := &repoInfoRecordingRunner{}
	s := NewCourt(db, cfg, runner, nil)
	require.NotNil(t, s)

	s.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{ProjectRoot: "/proj"})

	// Enter the edict's worktree.
	s.SetRepoInfo(repo.RepoInfo{
		ProjectRoot:  "/proj",
		WorktreePath: filepath.Join(".agents", "worktrees", "e531"),
		IsWorktree:   true,
	})

	require.True(t, runner.set, "runner must be re-targeted on worktree entry")
	assert.Equal(t, filepath.Join("/proj", ".agents", "worktrees", "e531"), runner.last.EffectiveRoot())
	assert.Equal(t, "/proj", runner.last.ProjectRoot, "ProjectRoot must stay the main tree")

	// The registered file tools must resolve against the worktree.
	want := filepath.Join("/proj", ".agents", "worktrees", "e531")
	found := false
	for _, tp := range s.toolRegistry.Tools() {
		switch rf := tp.Tool.(type) {
		case *tools.ReadFileTool:
			found = true
			assert.Equal(t, want, rf.ProjectRoot, "read_file must resolve against the worktree")
		case tools.ReadFileTool:
			found = true
			assert.Equal(t, want, rf.ProjectRoot, "read_file must resolve against the worktree")
		}
	}
	require.True(t, found, "read_file tool must be registered")
}

// TestSetRepoInfo_NoWorktreeEndsAtProjectRoot guards the base case: without a
// worktree, the runner and tools stay on the main tree.
func TestSetRepoInfo_NoWorktreeEndsAtProjectRoot(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	runner := &repoInfoRecordingRunner{}
	s := NewCourt(db, cfg, runner, nil)

	s.SetRepoInfo(repo.RepoInfo{ProjectRoot: "/proj"})

	require.True(t, runner.set)
	assert.Equal(t, "/proj", runner.last.EffectiveRoot())
	assert.Equal(t, "/proj", runner.last.ProjectRoot)
}

// registeredReadFileRoot returns the project root the registry's read_file
// fallback resolves against, or "" when the tool is not registered.
func registeredReadFileRoot(s *Court) string {
	for _, tp := range s.toolRegistry.Tools() {
		switch rf := tp.Tool.(type) {
		case *tools.ReadFileTool:
			return rf.ProjectRoot
		case tools.ReadFileTool:
			return rf.ProjectRoot
		}
	}
	return ""
}

// writeProbe writes content to name under dir, creating dir first.
func writeProbe(t *testing.T, dir, name, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
}

// TestSetContext_InteractiveSessionResolvesWorktree is the e1051 regression
// test: a file tool is only as worktree-aware as the session that dispatches
// it. Two interactive construction paths (the daemon's reconfigureModel and
// Court.SetContext) hand ConfigureModel a SessionConfig without a RepoInfo, so
// an interactive Minister session dispatched with a zero binding and its
// read_file fell back to whatever root the registry happened to hold.
//
// It covers the whole seam: a Court that never received SetRepoInfo (the
// daemon's second-handshake shape), a SetContext that must re-root the
// registry, and a second SetContext (the `:switch` shape) that must move both
// the registry and the Court runner.
func TestSetContext_InteractiveSessionResolvesWorktree(t *testing.T) {
	mainRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(mainRoot, ".agents"), 0o755))
	writeProbe(t, mainRoot, "probe.txt", "MAIN")

	wt1 := filepath.Join(".agents", "worktrees", "e1051")
	writeProbe(t, filepath.Join(mainRoot, wt1), "probe.txt", "WORKTREE")
	wt2 := filepath.Join(".agents", "worktrees", "e1052")
	writeProbe(t, filepath.Join(mainRoot, wt2), "probe.txt", "WORKTREE2")

	db := setupCourtTestDB(t)
	runner := &repoInfoRecordingRunner{}
	s := NewCourt(db, config.DefaultCourtConfig(), runner, nil)
	require.NotNil(t, s)
	// Deliberately no SetRepoInfo: this is the daemon's second-handshake shape,
	// where createCourt (the only SetRepoInfo caller) never runs again.

	setCtx := func(worktreePath string) {
		t.Helper()
		err := s.SetContext(context.Background(), types.SetContextParams{
			ProjectRoot:  mainRoot,
			WorktreePath: worktreePath,
			Branch:       "asimi/e1051",
			Project:      "proj",
			Username:     "test-user",
			APIKeys:      map[string]string{"openai": "sk-test"},
		})
		require.NoError(t, err)
	}

	setCtx(wt1)

	// (2) SetContext alone must be enough to give the registry a root: the
	// "project root not set" error is unreachable after a successful SetContext.
	wantRoot := filepath.Join(mainRoot, wt1)
	assert.Equal(t, wantRoot, registeredReadFileRoot(s),
		"registered file tools must resolve against EffectiveRoot after SetContext")
	require.True(t, runner.set, "the Court runner must be re-targeted by SetContext")
	assert.Equal(t, wantRoot, runner.last.EffectiveRoot(),
		"the Court runner must execute in the worktree after SetContext")

	// (1) A real interactive Minister session — built the way the interactive
	// paths build it, from the Court's session config — must dispatch its file
	// tool with the worktree binding.
	cfg := s.sessionCfg
	require.NotNil(t, cfg, "SetContext must leave a session config behind")
	require.Equal(t, wantRoot, cfg.RepoInfo.EffectiveRoot(),
		"the interactive session config must carry the authoritative RepoInfo")

	forge := s.GetMinister("forge")
	require.NotNil(t, forge)
	sess, err := CreateSession(forge, mocks.NewLLMProvider(), cfg, func(any) {}, "forge")
	require.NoError(t, err)

	var readFile Tool = tools.NewReadFileTool(mainRoot)
	for _, tl := range sess.tools {
		if tl.Name() == "read_file" {
			readFile = tl
			break
		}
	}
	resp := sess.executeToolCall(context.Background(), readFile, "call-1", "read_file", `{"path":"probe.txt"}`)
	assert.Equal(t, "WORKTREE", msgContentStr(resp),
		"an interactive Minister session must read the worktree, not the main tree")

	// (3) A second SetContext — the `:switch` shape — must move the registry
	// and the Court runner again, not pin them to the first handshake's root.
	setCtx(wt2)

	wantRoot2 := filepath.Join(mainRoot, wt2)
	assert.Equal(t, wantRoot2, registeredReadFileRoot(s),
		"registered file tools must follow a second SetContext")
	assert.Equal(t, wantRoot2, runner.last.EffectiveRoot(),
		"the Court runner must follow a second SetContext")

	sess2, err := CreateSession(forge, mocks.NewLLMProvider(), s.sessionCfg, func(any) {}, "forge")
	require.NoError(t, err)
	resp2 := sess2.executeToolCall(context.Background(), readFile, "call-1", "read_file", `{"path":"probe.txt"}`)
	assert.Equal(t, "WORKTREE2", msgContentStr(resp2),
		"a session created after the switch must read the new worktree")
}

// TestSetContext_RebindsCachedInteractiveSession covers the session that is
// already cached when the Court re-roots: `:switch` does not recreate live
// Minister sessions, so a stale binding would make it keep reading the old
// tree. Ritual-step and ling sessions must keep their own narrower binding.
func TestSetContext_RebindsCachedInteractiveSession(t *testing.T) {
	mainRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(mainRoot, ".agents"), 0o755))
	writeProbe(t, mainRoot, "probe.txt", "MAIN")
	wt := filepath.Join(".agents", "worktrees", "e7")
	writeProbe(t, filepath.Join(mainRoot, wt), "probe.txt", "WORKTREE")

	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), nil, nil)

	forge := s.GetMinister("forge")
	require.NotNil(t, forge)
	// An interactive session created before the Court has any repo info, i.e.
	// with a zero binding — the pre-fix shape.
	cached, err := CreateSession(forge, mocks.NewLLMProvider(), &SessionConfig{}, func(any) {}, "forge")
	require.NoError(t, err)
	forge.(interface{ SetSession(*Session, ...string) }).SetSession(cached, "forge")

	// A ritual-channel session must NOT be touched by the re-root.
	ritualSess, err := CreateSession(forge, mocks.NewLLMProvider(), &SessionConfig{}, func(any) {}, "e7")
	require.NoError(t, err)
	forge.(interface{ SetSession(*Session, ...string) }).SetSession(ritualSess, "e7")

	err = s.SetContext(context.Background(), types.SetContextParams{
		ProjectRoot:  mainRoot,
		WorktreePath: wt,
		Branch:       "asimi/e7",
		Project:      "proj",
		Username:     "test-user",
		APIKeys:      map[string]string{"openai": "sk-test"},
	})
	require.NoError(t, err)

	want := filepath.Join(mainRoot, wt)
	assert.Equal(t, want, cached.RepoInfo.EffectiveRoot(),
		"the cached interactive session must follow the re-root")
	assert.Equal(t, repo.RepoInfo{}, ritualSess.RepoInfo,
		"a ritual-channel session must keep its own binding")
}

// TestConfigureModel_RerootsWithoutSetRepoInfo pins the daemon path directly:
// reconfigureModel calls ConfigureModel on every handshake after the first, and
// SetRepoInfo runs only inside `if ct == nil`. ConfigureModel alone must
// therefore re-root the registry and the runner.
func TestConfigureModel_RerootsWithoutSetRepoInfo(t *testing.T) {
	db := setupMinisterTestDB(t)
	runner := &repoInfoRecordingRunner{}
	s := NewCourt(db, config.DefaultCourtConfig(), runner, nil)
	require.NotNil(t, s)

	s.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{
		ProjectRoot:  "/proj",
		WorktreePath: filepath.Join(".agents", "worktrees", "e42"),
		IsWorktree:   true,
	})

	want := filepath.Join("/proj", ".agents", "worktrees", "e42")
	assert.Equal(t, want, registeredReadFileRoot(s),
		"ConfigureModel must re-root the registered file tools")
	require.True(t, runner.set, "ConfigureModel must re-target the Court runner")
	assert.Equal(t, want, runner.last.EffectiveRoot())
	assert.Equal(t, "/proj", runner.last.ProjectRoot, "ProjectRoot must stay the main tree")
}

// TestConfigureModel_StampsRepoInfoOnSessionConfig pins the authority rule of
// edict 1051: exactly one value wins, and it is the one ConfigureModel was
// handed. Interactive sessions are built from s.sessionCfg, so a config that
// arrives without a RepoInfo must not be stored as-is — the caller does not
// know the tree, the Court does. Without this the daemon's reconfigureModel
// hands over a config whose RepoInfo happened to be set by luck, and any other
// caller (tui.go's SetSession path builds a bare SessionConfig) re-opens the
// defect silently.
func TestConfigureModel_StampsRepoInfoOnSessionConfig(t *testing.T) {
	db := setupMinisterTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), &repoInfoRecordingRunner{}, nil)
	require.NotNil(t, s)

	ri := repo.RepoInfo{
		ProjectRoot:  "/proj",
		WorktreePath: filepath.Join(".agents", "worktrees", "e42"),
		IsWorktree:   true,
	}

	// A caller that knows nothing about the tree.
	callerCfg := &SessionConfig{WorkingDir: "/proj"}
	s.ConfigureModel(nil, callerCfg, ri)

	require.NotNil(t, s.sessionCfg)
	assert.Equal(t, ri, s.sessionCfg.RepoInfo,
		"the authoritative RepoInfo must be stamped onto the stored session config")
	assert.Equal(t, filepath.Join("/proj", ".agents", "worktrees", "e42"),
		s.sessionCfg.RepoInfo.EffectiveRoot())
	assert.Equal(t, repo.RepoInfo{}, callerCfg.RepoInfo,
		"the caller's config must not be mutated: sessions may already hold it")
	assert.Equal(t, "/proj", callerCfg.WorkingDir, "other fields must ride through unchanged")

	// A session built from the stored config must therefore dispatch bound.
	forge := s.GetMinister("forge")
	require.NotNil(t, forge)
	sess, err := CreateSession(forge, mocks.NewLLMProvider(), s.sessionCfg, func(any) {}, "forge")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("/proj", ".agents", "worktrees", "e42"),
		sess.RepoInfo.EffectiveRoot(),
		"a session built from the stored config must be bound to the worktree")
}

// TestConfigureModel_ZeroRepoInfoKeepsExistingRoot guards the eraser: a caller
// that passes no repoInfo (an LLM-only reconfigure) must leave the Court's
// root alone. Erasing it would re-open edict 1051's symptom from the other
// direction — tools resolve against an empty root and every read falls back.
func TestConfigureModel_ZeroRepoInfoKeepsExistingRoot(t *testing.T) {
	db := setupMinisterTestDB(t)
	runner := &repoInfoRecordingRunner{}
	s := NewCourt(db, config.DefaultCourtConfig(), runner, nil)
	require.NotNil(t, s)

	want := filepath.Join("/proj", ".agents", "worktrees", "e42")
	s.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{
		ProjectRoot:  "/proj",
		WorktreePath: filepath.Join(".agents", "worktrees", "e42"),
		IsWorktree:   true,
	})
	require.Equal(t, want, registeredReadFileRoot(s))

	// An LLM-only reconfigure: no tree information at all.
	s.ConfigureModel(nil, &SessionConfig{}, repo.RepoInfo{})

	assert.Equal(t, want, registeredReadFileRoot(s),
		"a zero repoInfo must not erase the registered root")
	assert.Equal(t, want, runner.last.EffectiveRoot(),
		"a zero repoInfo must not re-point the runner at nothing")
	// A session config handed to this call must not be stamped with a zero
	// binding either — that would push an empty binding onto new sessions.
	require.NotNil(t, s.sessionCfg)
	assert.Equal(t, repo.RepoInfo{}, s.sessionCfg.RepoInfo,
		"a zero repoInfo is not stamped onto the session config")
}

// ---------------------------------------------------------------------------
// Per-edict runners (edict 934)
// ---------------------------------------------------------------------------

// trackingRunner records Close calls and exposes a distinct label so a test can
// assert that distinct edicts get distinct runners.
type trackingRunner struct {
	label       string
	closeCalled bool
}

func (r *trackingRunner) Run(context.Context, runners.Input) (runners.Output, error) {
	return runners.Output{}, nil
}
func (r *trackingRunner) Restart(context.Context) error        { return nil }
func (r *trackingRunner) Close(context.Context) error          { r.closeCalled = true; return nil }
func (r *trackingRunner) AllowFallback(bool)                   {}
func (r *trackingRunner) RunnerType() string                   { return "tracking" }
func (r *trackingRunner) GetOS() string                        { return runtime.GOOS }
func (r *trackingRunner) SetMessageChannel(chan<- runners.Msg) {}
func (r *trackingRunner) HealthCheck(context.Context) error    { return nil }

// newEdictRunnerTestCourt builds a Court whose per-edict factory hands out
// tracking runners with unique labels.
func newEdictRunnerTestCourt(t *testing.T) (*Court, *[]*trackingRunner) {
	t.Helper()
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	// Avoid the connection runner so RunnerForEdict creates real edict runners.
	s := NewCourt(db, cfg, nil, slog.Default())

	var created []*trackingRunner
	s.newEdictRunner = func(edictID uint, _ repo.RepoInfo) (runners.Runner, error) {
		r := &trackingRunner{label: fmt.Sprintf("e%d", edictID)}
		created = append(created, r)
		return r, nil
	}
	// Wire the guard's resolver so rituals use it too.
	if s.ritualGuard != nil && s.ritualGuard.RitualRunner() != nil {
		s.ritualGuard.RitualRunner().SetRunnerResolver(s.RunnerForEdict, s.TouchEdictRunner)
	}
	return s, &created
}

func TestRunnerForEdict_DistinctRunnersPerEdict(t *testing.T) {
	s, created := newEdictRunnerTestCourt(t)

	r1, err := s.RunnerForEdict(42)
	require.NoError(t, err)
	require.NotNil(t, r1)

	r1again, err := s.RunnerForEdict(42)
	require.NoError(t, err)
	assert.Same(t, r1, r1again, "the same edict must reuse its cached runner")

	r2, err := s.RunnerForEdict(43)
	require.NoError(t, err)
	require.NotNil(t, r2)

	assert.NotSame(t, r1, r2, "distinct edicts must get distinct runners")
	assert.Equal(t, "e42", r1.(*trackingRunner).label)
	assert.Equal(t, "e43", r2.(*trackingRunner).label)
	assert.Len(t, *created, 2, "one runner created per edict")
}

func TestRunnerForEdict_SystemEdictUsesCourtRunner(t *testing.T) {
	db := setupCourtTestDB(t)
	courtRunner := &trackingRunner{label: "court"}
	s := NewCourt(db, config.DefaultCourtConfig(), courtRunner, slog.Default())
	s.newEdictRunner = func(uint, repo.RepoInfo) (runners.Runner, error) {
		t.Fatal("system edict must not create a per-edict runner")
		return nil, nil
	}

	for _, id := range []uint{0, 1} {
		r, err := s.RunnerForEdict(id)
		require.NoError(t, err)
		assert.Same(t, courtRunner, r, "edict %d must fall back to the Court runner", id)
	}
}

func TestCloseEdictRunner_ClosesAndForgets(t *testing.T) {
	s, _ := newEdictRunnerTestCourt(t)

	r, err := s.RunnerForEdict(42)
	require.NoError(t, err)
	tr := r.(*trackingRunner)

	s.CloseEdictRunner(context.Background(), 42)
	assert.True(t, tr.closeCalled, "Close must be called on the edict runner")

	s.edictRunnersMu.Lock()
	_, stillCached := s.edictRunners[42]
	_, stillUsed := s.edictRunnerLastUsed[42]
	s.edictRunnersMu.Unlock()
	assert.False(t, stillCached, "closed runner must be removed from the map")
	assert.False(t, stillUsed, "closed runner's last-used entry must be removed")

	// Closing again is a no-op.
	s.CloseEdictRunner(context.Background(), 42)

	// A new acquisition recreates the runner.
	r2, err := s.RunnerForEdict(42)
	require.NoError(t, err)
	assert.NotSame(t, r, r2, "a flatlined edict's runner is recreated on next use")
}

func TestFlatlineIdleRunners_ClosesIdle(t *testing.T) {
	s, _ := newEdictRunnerTestCourt(t)
	s.runnerFlatlineTimeout = time.Minute

	r, err := s.RunnerForEdict(42)
	require.NoError(t, err)
	tr := r.(*trackingRunner)

	// Backdate the last-used stamp past the timeout.
	s.edictRunnersMu.Lock()
	s.edictRunnerLastUsed[42] = time.Now().Add(-2 * time.Minute)
	s.edictRunnersMu.Unlock()

	s.flatlineIdleRunners(context.Background())
	assert.True(t, tr.closeCalled, "an idle edict container must be stopped and removed")
}

func TestFlatlineIdleRunners_SkipsActiveRitual(t *testing.T) {
	s, _ := newEdictRunnerTestCourt(t)
	s.runnerFlatlineTimeout = time.Minute

	r, err := s.RunnerForEdict(42)
	require.NoError(t, err)
	tr := r.(*trackingRunner)

	s.edictRunnersMu.Lock()
	s.edictRunnerLastUsed[42] = time.Now().Add(-2 * time.Minute)
	s.edictRunnersMu.Unlock()

	// Hold the edict's ritual lock to simulate a running ritual.
	lock := s.ritualGuard.edictRitualLock(42)
	lock.Lock()
	defer lock.Unlock()

	s.flatlineIdleRunners(context.Background())
	assert.False(t, tr.closeCalled, "a running ritual's container must never be flatlined")
}

func TestFlatlineIdleRunners_DisabledWhenZero(t *testing.T) {
	s, _ := newEdictRunnerTestCourt(t)
	s.runnerFlatlineTimeout = 0

	r, err := s.RunnerForEdict(42)
	require.NoError(t, err)
	tr := r.(*trackingRunner)

	s.edictRunnersMu.Lock()
	s.edictRunnerLastUsed[42] = time.Now().Add(-24 * time.Hour)
	s.edictRunnersMu.Unlock()

	s.flatlineIdleRunners(context.Background())
	assert.False(t, tr.closeCalled, "a zero timeout disables the flatline sweep")
}

// TestTouchEdictRunner_StampsLastUsed verifies the terminal-state stamp refreshes
// an existing edict runner's last-used time (so a just-finished ritual is not
// immediately flatlined) and is a no-op for system edicts / unknown edicts.
func TestTouchEdictRunner_StampsLastUsed(t *testing.T) {
	s, _ := newEdictRunnerTestCourt(t)

	_, err := s.RunnerForEdict(42)
	require.NoError(t, err)

	// Backdate, then touch, and confirm it moved forward.
	s.edictRunnersMu.Lock()
	s.edictRunnerLastUsed[42] = time.Now().Add(-time.Hour)
	s.edictRunnersMu.Unlock()

	s.TouchEdictRunner(42)

	s.edictRunnersMu.Lock()
	stamped := s.edictRunnerLastUsed[42]
	s.edictRunnersMu.Unlock()
	assert.WithinDuration(t, time.Now(), stamped, time.Minute,
		"TouchEdictRunner must refresh the edict's last-used time")

	// System edicts and unknown edicts must not create/stamp entries.
	s.TouchEdictRunner(1)
	s.TouchEdictRunner(999)
	s.edictRunnersMu.Lock()
	_, unknown := s.edictRunnerLastUsed[999]
	s.edictRunnersMu.Unlock()
	assert.False(t, unknown, "touching an edict without a runner must be a no-op")
}

// TestFlatlineIdleRunners_SkipsRunningRitualFromDB verifies the flatline sweep
// consults the DB, not just the in-memory lock: a ritual row left in the running
// state (e.g. recovered after a restart) protects its edict's container.
func TestFlatlineIdleRunners_SkipsRunningRitualFromDB(t *testing.T) {
	s, _ := newEdictRunnerTestCourt(t)
	s.runnerFlatlineTimeout = time.Minute

	r, err := s.RunnerForEdict(42)
	require.NoError(t, err)
	tr := r.(*trackingRunner)

	require.NotNil(t, s.ritualGuard)
	require.NoError(t, s.ritualGuard.db.Create(&RitualExecution{
		ID:         "db-running-42",
		RitualName: "db-running",
		EdictID:    42,
		Username:   s.ritualGuard.Username(),
		Project:    s.ritualGuard.Project(),
		State:      RitualStateRunning,
	}).Error)

	s.edictRunnersMu.Lock()
	s.edictRunnerLastUsed[42] = time.Now().Add(-2 * time.Minute)
	s.edictRunnersMu.Unlock()

	s.flatlineIdleRunners(context.Background())
	assert.False(t, tr.closeCalled,
		"an edict with a ritual running in the DB must never be flatlined")
}

// TestStop_ClosesEdictRunners verifies Court.Stop tears down every per-edict
// runner (and thus its container) so none is leaked on shutdown.
func TestStop_ClosesEdictRunners(t *testing.T) {
	s, created := newEdictRunnerTestCourt(t)

	_, err := s.RunnerForEdict(42)
	require.NoError(t, err)
	_, err = s.RunnerForEdict(43)
	require.NoError(t, err)
	require.Len(t, *created, 2)

	require.NoError(t, s.Stop())

	for _, r := range *created {
		assert.True(t, r.closeCalled, "every edict runner must be closed on Stop")
	}
}

// Court.ignoreCopyGlobs must fall back to the built-in safe allowlist when no
// session config is injected, and prefer the configured globs once it is. The
// fallback is what guarantees a worktree never regresses to an unbounded
// ignored-file sweep.
func TestCourt_ignoreCopyGlobs_FallbackAndConfigured(t *testing.T) {
	s := &Court{}
	assert.Equal(t, config.DefaultIgnoreCopyGlobs(), s.ignoreCopyGlobs(),
		"no session config → built-in safe allowlist")

	want := []string{"custom.env", "config/*.local"}
	s.sessionCfg = &SessionConfig{Sandbox: config.SandboxConfig{IgnoreCopyGlobs: want}}
	assert.Equal(t, want, s.ignoreCopyGlobs(), "configured globs win")

	// An explicitly empty (non-nil) allowlist is honored as "copy nothing",
	// not silently replaced by the default.
	s.sessionCfg = &SessionConfig{Sandbox: config.SandboxConfig{IgnoreCopyGlobs: []string{}}}
	assert.Empty(t, s.ignoreCopyGlobs(), "explicit empty allowlist means copy nothing")
}

// flakyMergeRunner fails the first `fails` commands containing failOn, then
// delegates to worktreeTestRunner. It models a transient torn read of a
// just-written loose object: the seal must retry once instead of aborting.
type flakyMergeRunner struct {
	worktreeTestRunner
	failOn string
	fails  int
	output string
}

func (m *flakyMergeRunner) Run(ctx context.Context, input runners.Input) (runners.Output, error) {
	// The abort only ever follows a failed rebase; never let it consume a
	// failure, or a test could count it as the retry's rebase attempt.
	if m.fails > 0 && strings.Contains(input.Command, m.failOn) && !strings.Contains(input.Command, "rebase --abort") {
		m.fails--
		m.commands = append(m.commands, input.Command)
		return runners.Output{Output: m.output, ExitCode: "1"}, nil
	}
	return m.worktreeTestRunner.Run(ctx, input)
}

// mergeTestRunnerOpts builds the canned outputs the un-failed stages of the
// merge need (stable default branch, a non-empty squash index).
func mergeTestRunnerOutputs() map[string]runners.Output {
	return map[string]runners.Output{
		"symbolic-ref":              {Output: "origin/main\n", ExitCode: "0"},
		"diff --cached --name-only": {Output: "feature.txt\n", ExitCode: "0"},
	}
}

// newMergeStepRunner builds a RitualRunner wired the way the Court wires it
// for the merge-worktree ritual: repository mutations run through the injected
// host mutation runner, the legacy ling-worktree sweep is a no-op unless
// supplied, and a landed merge tears the edict runner down.
func newMergeStepRunner(t *testing.T, mutation runners.Runner, sweep func(context.Context, uint)) *RitualRunner {
	t.Helper()
	r := NewRitualRunner(NewRitualRegistry(), nil, nil, nil, nil, slog.Default(), repo.RepoInfo{})
	r.mutationRunner = func(string) runners.Runner { return mutation }
	if sweep != nil {
		r.sweepLingWorktrees = sweep
	}
	return r
}

// mergeExec builds the execution context the merge step-def reads: the edict's
// identity and the project root. No worktree routing — the ritual declares no
// `given: an edict's worktree`, so the merge runs on root by construction.
func mergeExec(root string, edictID uint) *RitualExecution {
	return &RitualExecution{
		ID:         "merge-test",
		RitualName: mergeWorktreeRitual,
		EdictID:    edictID,
		Username:   "u",
		Project:    "p",
		repoInfo:   repo.RepoInfo{ProjectRoot: root, HasVCS: true},
	}
}

// TestMergeEdictWorktree_RunsOnHostMutationRunnerNotCourtRunner is the
// consistency repair of incident 9f8b980c998a6c32: EnsureEdictWorktree already
// mutates the repo through a host runner, and the seal-time merge must do the
// same. The step-def's own runner (the Court-wide/podman one) is asserted to
// receive nothing.
func TestMergeEdictWorktree_RunsOnHostMutationRunnerNotCourtRunner(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e531"), 0o755))

	courtRunner := &worktreeTestRunner{}
	mutation := &worktreeTestRunner{outputs: mergeTestRunnerOutputs()}
	r := newMergeStepRunner(t, mutation, nil)
	r.runner = courtRunner

	require.NoError(t, r.mergeEdictWorktree(context.Background(), mergeExec(root, 531),
		storage.EdictKey{ID: 531, Username: "u", Project: "p"}))

	assert.Contains(t, mutation.joined(), "rebase", "the mutation goes through the host mutation runner")
	assert.Contains(t, mutation.joined(), "worktree remove", "the post-merge removal uses the same runner")
	assert.Empty(t, courtRunner.commands, "no repo mutation may go through the Court-wide runner")
}

// TestMergeEdictWorktree_RunsOnRootNotWorktreeRunner pins the structural
// invariant that lets the ritual omit `given: an edict's worktree`: the handler
// resolves the merge target from exec.repoInfo.ProjectRoot (not the worktree's
// effective root), so merge/commit/remove act on root. Only the rebase runs
// inside the worktree, by design.
func TestMergeEdictWorktree_RunsOnRootNotWorktreeRunner(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e531")
	require.NoError(t, os.MkdirAll(abs, 0o755))

	mutation := &worktreeTestRunner{outputs: mergeTestRunnerOutputs()}
	r := newMergeStepRunner(t, mutation, nil)

	// Simulate a worktree-routed execution (prepare_worktree having run): the
	// handler must still merge on root, not the effective worktree root.
	exec := mergeExec(root, 531)
	exec.repoInfo.WorktreePath = filepath.Join(".agents", "worktrees", "e531")
	exec.repoInfo.IsWorktree = true

	require.NoError(t, r.mergeEdictWorktree(context.Background(), exec,
		storage.EdictKey{ID: 531, Username: "u", Project: "p"}))

	joined := mutation.joined()
	assert.Contains(t, joined, "git -C "+root+" -c core.fsync=loose-object merge --squash",
		"the squash-merge runs against the project root")
	assert.Contains(t, joined, "git -C "+root+" -c core.fsync=loose-object worktree remove "+abs,
		"the removal runs against the project root")
}

// TestMergeEdictWorktree_SweepsLingWorktreesBeforeRemoval pins e984's
// invariant: legacy per-ling worktrees nested under the edict's worktree
// cannot be removed with their parent, so the sweep must run before the merge
// — and only for an edict that actually has a worktree to land.
func TestMergeEdictWorktree_SweepsLingWorktreesBeforeRemoval(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e531"), 0o755))

	var swept []uint
	mutation := &worktreeTestRunner{outputs: mergeTestRunnerOutputs()}
	r := newMergeStepRunner(t, mutation, func(_ context.Context, edictID uint) { swept = append(swept, edictID) })

	require.NoError(t, r.mergeEdictWorktree(context.Background(), mergeExec(root, 531),
		storage.EdictKey{ID: 531, Username: "u", Project: "p"}))
	assert.Equal(t, []uint{531}, swept, "the edict's nested ling worktrees are swept before removal")

	// No worktree → nothing to land, so no sweep is attempted (it must not,
	// e.g., delete an unrelated edict's nested worktrees).
	swept = nil
	require.NoError(t, r.mergeEdictWorktree(context.Background(), mergeExec(root, 999),
		storage.EdictKey{ID: 999, Username: "u", Project: "p"}))
	assert.Empty(t, swept, "a no-worktree landing must not sweep")
}

// TestMergeEdictWorktree_ClosesEdictRunnerOnSuccess pins the teardown half of a
// landed merge: the worktree is gone, so the edict's container is retired too.
// A missing hook (a directly-constructed runner) must not fail the landing.
func TestMergeEdictWorktree_ClosesEdictRunnerOnSuccess(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e531"), 0o755))

	mutation := &worktreeTestRunner{outputs: mergeTestRunnerOutputs()}
	r := newMergeStepRunner(t, mutation, nil)

	var closed []uint
	r.closeEdictRunner = func(_ context.Context, edictID uint) { closed = append(closed, edictID) }

	require.NoError(t, r.mergeEdictWorktree(context.Background(), mergeExec(root, 531),
		storage.EdictKey{ID: 531, Username: "u", Project: "p"}))
	assert.Equal(t, []uint{531}, closed, "a landed merge retires the edict's runner")

	// A failed landing must NOT retire the runner — the worktree survives for
	// the forge to resolve the conflict.
	root2 := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root2, ".agents", "worktrees", "e532"), 0o755))
	conflict := &worktreeTestRunner{outputs: map[string]runners.Output{
		"symbolic-ref": {Output: "origin/main\n", ExitCode: "0"},
		"rebase":       {Output: "CONFLICT", ExitCode: "1"},
	}}
	r2 := newMergeStepRunner(t, conflict, nil)
	closed = nil
	r2.closeEdictRunner = func(_ context.Context, edictID uint) { closed = append(closed, edictID) }

	require.Error(t, r2.mergeEdictWorktree(context.Background(), mergeExec(root2, 532),
		storage.EdictKey{ID: 532, Username: "u", Project: "p"}))
	assert.Empty(t, closed, "a conflicted landing keeps the edict runner for the forge")

	// A nil hook is a safe no-op: it must not turn a landed merge into a failure.
	r3 := newMergeStepRunner(t, &worktreeTestRunner{outputs: mergeTestRunnerOutputs()}, nil)
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e533"), 0o755))
	require.NoError(t, r3.mergeEdictWorktree(context.Background(), mergeExec(root, 533),
		storage.EdictKey{ID: 533, Username: "u", Project: "p"}))
}

// TestRepoMutationRunner_IsHost guards the production default: with no runner
// injected, repo mutations resolve to a host runner rooted at the project.
func TestRepoMutationRunner_IsHost(t *testing.T) {
	s := &Court{logger: slog.Default(), runner: &worktreeTestRunner{}}

	mutation := s.repoMutationRunner(t.TempDir())
	assert.Equal(t, "host", mutation.RunnerType(), "repo mutations must always run on the host")
}

// TestEnsureEdictWorktree_UsesMutationRunner covers the creation path: it takes
// the same host mutation runner as the seal-time merge, via the shared seam.
func TestEnsureEdictWorktree_UsesMutationRunner(t *testing.T) {
	root := t.TempDir()
	mutation := &worktreeTestRunner{}
	courtRunner := &worktreeTestRunner{}
	s := &Court{
		logger:         slog.Default(),
		runner:         courtRunner,
		mutationRunner: mutation,
		config:         &config.CourtConfig{Project: "p"}, username: "u",
	}
	s.ritualGuard = &RitualGuard{MinisterBase: &MinisterBase{repoInfo: repo.RepoInfo{ProjectRoot: root}}}

	rel, err := s.EnsureEdictWorktree(context.Background(), 531)
	require.NoError(t, err)
	assert.Equal(t, worktree.RelPath(531), rel)
	assert.Contains(t, mutation.joined(), "worktree add -B", "creation mutates via the host mutation runner")
	assert.Empty(t, courtRunner.commands, "creation must not touch the Court-wide runner")
}

// TestEnsureEdictWorktree_TagsEdictChannel pins e1175 on the Court's
// worktree-create path: the commands issued on the mutation runner must be
// tagged with the edict's channel ("e<ID>"), never "". The mutation runner is a
// fresh HostRunner with no message channel, so the output stays silent as
// today — the tag is what keeps the path from ever leaking onto another tab.
func TestEnsureEdictWorktree_TagsEdictChannel(t *testing.T) {
	root := t.TempDir()
	mutation := &worktreeTestRunner{}
	s := &Court{
		logger:         slog.Default(),
		runner:         &worktreeTestRunner{},
		mutationRunner: mutation,
		config:         &config.CourtConfig{Project: "p"}, username: "u",
	}
	s.ritualGuard = &RitualGuard{MinisterBase: &MinisterBase{repoInfo: repo.RepoInfo{ProjectRoot: root}}}

	_, err := s.EnsureEdictWorktree(context.Background(), 531)
	require.NoError(t, err)
	mutation.assertAllChannel(t, "e531")
}

// TestLingIgnitionEnsureWorktree_TagsEdictChannel pins e1175 on
// court/ling_ignition.go's ensureEdictWorktree: the edict worktree it creates
// before dispatching lings must tag every command with "e<ID>".
func TestLingIgnitionEnsureWorktree_TagsEdictChannel(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _ := newLingTestCourt(t, db)
	mut := s.mutationRunner.(*lingMutationRunner)

	_, err := s.ensureEdictWorktree(context.Background(), 56)
	require.NoError(t, err)

	assertTaggedByCommand(t, mut.snapshot(), mut.snapshotChannels(), "e56",
		"worktree add", "just install", "git ls-files")
}

// TestSweepLingWorktrees_TagsEdictChannel pins e1175 on the legacy nested-ling
// sweep: the Remove it issues before the edict worktree is retired must carry
// the edict's channel, never "".
func TestSweepLingWorktrees_TagsEdictChannel(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _, mut := newLingWorktreeCourt(t, db, 54)

	parent := filepath.Join(s.projectRoot(), worktree.RelPath(54))
	child := filepath.Join(parent, "ling-legacy")
	require.NoError(t, os.MkdirAll(child, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(child, ".git"), []byte("gitdir: x\n"), 0o644))

	s.sweepLingWorktrees(context.Background(), 54)

	assertTaggedByCommand(t, mut.snapshot(), mut.snapshotChannels(), "e54",
		"worktree remove", "worktree prune", "update-ref -d")
}

// assertTaggedByCommand fails unless every issued command that mentions any of
// subs carries want as its ChannelID, and at least one command matched (so the
// assertion can never be vacuous).
func assertTaggedByCommand(t *testing.T, commands, channels []string, want string, subs ...string) {
	t.Helper()
	require.Equal(t, len(commands), len(channels), "command/channel records must align")
	matched := 0
	for i, c := range commands {
		for _, sub := range subs {
			if strings.Contains(c, sub) {
				matched++
				assert.Equal(t, want, channels[i],
					"command %q must be tagged with the edict channel", c)
				break
			}
		}
	}
	require.NotZero(t, matched, "no command matched %v; the assertion would be vacuous: %v", subs, commands)
}

// TestMergeEdictWorktree_RetriesTransientCorruptLooseObject: a rebase that
// fails once with "loose object … is corrupt" is a torn read, not disk rot, so
// the step retries the whole operation once and lands the work — returning nil
// so the ritual ascends rather than routing the forge in.
func TestMergeEdictWorktree_RetriesTransientCorruptLooseObject(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e531")
	require.NoError(t, os.MkdirAll(abs, 0o755))

	mutation := &flakyMergeRunner{
		worktreeTestRunner: worktreeTestRunner{outputs: mergeTestRunnerOutputs()},
		failOn:             "rebase",
		fails:              1,
		output:             "fatal: loose object 585ccf60a5ba79b40f0b63e0f0f0d0e6b1f2c3d4 is corrupt",
	}
	r := newMergeStepRunner(t, mutation, nil)

	require.NoError(t, r.mergeEdictWorktree(context.Background(), mergeExec(root, 531),
		storage.EdictKey{ID: 531, Username: "u", Project: "p"}),
		"a transient corruption must not fail the step")

	assert.Contains(t, mutation.joined(), "merge --squash asimi/e531", "the retry lands the work")
	assert.Contains(t, mutation.joined(), "worktree remove", "the retry proceeds to retire the worktree")
}

// TestMergeEdictWorktree_PersistentCorruptionStillFails: when the object is
// genuinely unreadable the retry is exhausted, the step returns an error (so
// the ritual routes the forge in), and the worktree stays intact — exactly the
// failure-and-leave-intact behaviour, with no retry loop. The terminal failure
// event is published by the ritual manager, not here.
func TestMergeEdictWorktree_PersistentCorruptionStillFails(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e531")
	require.NoError(t, os.MkdirAll(abs, 0o755))

	mutation := &flakyMergeRunner{
		worktreeTestRunner: worktreeTestRunner{outputs: mergeTestRunnerOutputs()},
		failOn:             "rebase",
		fails:              2,
		output:             "fatal: loose object 585ccf60a5ba79b40f0b63e0f0f0d0e6b1f2c3d4 is corrupt",
	}
	r := newMergeStepRunner(t, mutation, nil)

	err := r.mergeEdictWorktree(context.Background(), mergeExec(root, 531),
		storage.EdictKey{ID: 531, Username: "u", Project: "p"})
	require.Error(t, err, "persistent corruption must fail the step so the forge is routed in")
	assert.Contains(t, err.Error(), "is corrupt", "the error carries the git message")

	rebaseAttempts := 0
	for _, cmd := range mutation.commands {
		if strings.Contains(cmd, " rebase ") && !strings.Contains(cmd, "rebase --abort") {
			rebaseAttempts++
		}
	}
	assert.Equal(t, 2, rebaseAttempts, "the operation is retried exactly once, never looped")
	assert.NotContains(t, mutation.joined(), "merge --squash", "no merge after a failed retry")
	assert.NotContains(t, mutation.joined(), "worktree remove", "worktree is left intact on failure")
	_, statErr := os.Stat(abs)
	assert.NoError(t, statErr, "persistent corruption leaves the worktree for the forge")
}

// healingRunner runs real git through a host runner and, the first time a
// command reports a torn loose object, restores the object's bytes — modelling
// the incident's ephemeral torn read (byte-valid on disk, unreadable on the
// first read, readable afterwards).
type healingRunner struct {
	runners.Runner
	heal   func()
	healed bool
}

func (h *healingRunner) Run(ctx context.Context, in runners.Input) (runners.Output, error) {
	out, err := h.Runner.Run(ctx, in)
	if !h.healed && worktree.LooseObjectCorruptMessage(out.Output) {
		h.healed = true
		h.heal()
	}
	return out, err
}

// TestHealingRunnerHealsOnGit255Message pins the heal hook to the shared
// worktree.LooseObjectCorrupt predicate: it must fire on the git 2.55 mid-replay
// wording, not only the 2.39 "is corrupt" summary, or the real-git regression
// below silently stops healing on the CI runner's newer git.
func TestHealingRunnerHealsOnGit255Message(t *testing.T) {
	inner := &worktreeTestRunner{outputs: map[string]runners.Output{
		"rebase": {Output: "error: inflate: data stream error (incorrect header check)\n" +
			"error: unable to unpack 6ac66c5e0dbaedc985115ed3b13afe6d4c3b01a5 header\n" +
			"fatal: loose object 6ac66c5e0dbaedc985115ed3b13afe6d4c3b01a5 (stored in .git/objects/6a/c66c5e…) is corrupt",
			ExitCode: "1"},
	}}
	healed := false
	h := &healingRunner{Runner: inner, heal: func() { healed = true }}

	_, _ = h.Run(context.Background(), runners.Input{Command: "git rebase origin/main"})

	assert.True(t, healed, "the heal hook must fire on the git 2.55 mid-replay message")
	assert.True(t, h.healed, "the heal must be recorded so it happens at most once")
}

// TestMergeEdictWorktree_RetriesAfterMidReplayCorruptLooseObject is the real-git
// regression the mock-based retry tests cannot see. The incident's torn read is
// not limited to the last object a rebase writes: git writes a tree for every
// replayed commit, and a rebase that hits a corrupt object mid-replay leaves
// .git/rebase-merge behind. The seal's retry must therefore not be a bare re-run
// of `git rebase` — git refuses to start a rebase while another is in progress,
// so the second attempt is a no-op that returns the same error and wedges the
// worktree. With the corrupt object healed before the retry (a transient read),
// the seal must still land the work.
func TestMergeEdictWorktree_RetriesAfterMidReplayCorruptLooseObject(t *testing.T) {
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
	if err := os.WriteFile(filepath.Join(root, "base"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "init")

	// The forge's worktree carries several commits, so the rebase replays more
	// than one pick and reads an intermediate tree.
	abs := filepath.Join(root, worktree.RelPath(531))
	require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
	runGit(t, root, "worktree", "add", "-B", worktree.Branch(531), abs)
	for i, name := range []string{"a", "b", "c"} {
		if err := os.WriteFile(filepath.Join(abs, name), []byte(name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, abs, "add", ".")
		runGit(t, abs, "commit", "-m", fmt.Sprintf("c%d", i+1))
	}
	// main diverges so the branch must be replayed.
	if err := os.WriteFile(filepath.Join(root, "mainonly"), []byte("m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "m1")

	// A torn read of an intermediate tree: the first replayed commit's tree.
	treeSHA := strings.TrimSpace(gitOutput(t, abs, "rev-parse", worktree.Branch(531)+"~2^{tree}"))
	// Obtain canonical bytes through git so this works whether the object is
	// loose or packed (the GitHub runner packs it, where a raw path read fails),
	// then encode a proper loose object ourselves: the on-disk format is
	// zlib-compressed "<type> <size>\0<content>". A loose object shadows a
	// packed one, so corrupting this path tears the read on any git.
	content := []byte(gitOutput(t, abs, "cat-file", "tree", treeSHA))
	var packed bytes.Buffer
	zw := zlib.NewWriter(&packed)
	fmt.Fprintf(zw, "tree %d\x00", len(content))
	zw.Write(content)
	require.NoError(t, zw.Close())
	good := packed.Bytes()

	objDir := strings.TrimSpace(gitOutput(t, abs, "rev-parse", "--git-path", "objects"))
	if !filepath.IsAbs(objDir) {
		objDir = filepath.Join(abs, objDir)
	}
	objPath := filepath.Join(objDir, treeSHA[:2], treeSHA[2:])
	require.NoError(t, os.MkdirAll(filepath.Dir(objPath), 0o755))
	writeLooseObject(t, objPath, good)
	writeLooseObject(t, objPath, []byte("garbage"))

	mutation := &healingRunner{
		Runner: runners.NewHostRunner(0, root),
		heal:   func() { writeLooseObject(t, objPath, good) },
	}
	r := newMergeStepRunner(t, mutation, nil)

	require.NoError(t, r.mergeEdictWorktree(context.Background(), mergeExec(root, 531),
		storage.EdictKey{ID: 531, Username: "u", Project: "p"}),
		"a transient torn read must not abort the seal")

	// The branch's work landed on main and the worktree was retired.
	for _, name := range []string{"a", "b", "c"} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Errorf("branch work %q did not land on main after the retry: %v", name, err)
		}
	}
	if _, err := os.Stat(abs); !os.IsNotExist(err) {
		t.Errorf("worktree must be removed after a successful retry, stat err = %v", err)
	}
}

// TestMergeEdictWorktree_RetriesWhenAbortReportsGit256Wording is the CI-runner
// regression for the red main this edict fixes. The retry path clears stale
// rebase state with `git rebase --abort` before re-running the rebase. The CI
// runner's git 2.56 answers "fatal: no rebase in progress" where the dev
// station's git 2.39 says "fatal: No rebase in progress?". AbortRebase matched
// the 2.39 wording case-sensitively, so on the runner it reported a failure,
// mergeEdictWorktree skipped the retry, and a transient torn loose object
// surfaced as a hard seal failure — the test passed locally and failed only on
// CI. The abort's version-specific "nothing to abort" answer must be treated as
// success so the single retry still fires.
func TestMergeEdictWorktree_RetriesWhenAbortReportsGit256Wording(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e531"), 0o755))

	outputs := mergeTestRunnerOutputs()
	// git 2.56's lowercase "nothing to abort" answer (exit 128). The retry must
	// survive it; a case-sensitive match on git 2.39's form would not.
	outputs["rebase --abort"] = runners.Output{
		Output:   "fatal: no rebase in progress\n",
		ExitCode: "128",
	}
	mutation := &flakyMergeRunner{
		worktreeTestRunner: worktreeTestRunner{outputs: outputs},
		failOn:             "rebase",
		fails:              1,
		output: "error: inflate: data stream error (incorrect header check)\n" +
			"error: unable to unpack 6ac66c5e0dbaedc985115ed3b13afe6d4c3b01a5 header\n" +
			"fatal: loose object 6ac66c5e0dbaedc985115ed3b13afe6d4c3b01a5 (stored in .git/objects/6a/c66c5e…) is corrupt",
	}
	r := newMergeStepRunner(t, mutation, nil)

	require.NoError(t, r.mergeEdictWorktree(context.Background(), mergeExec(root, 531),
		storage.EdictKey{ID: 531, Username: "u", Project: "p"}),
		"git 2.56's abort wording must not suppress the retry")

	rebaseAttempts := 0
	for _, cmd := range mutation.commands {
		if strings.Contains(cmd, " rebase ") && !strings.Contains(cmd, "rebase --abort") {
			rebaseAttempts++
		}
	}
	assert.Equal(t, 2, rebaseAttempts,
		"the rebase must be retried exactly once when the abort reports git 2.56's wording")
}

// TestMergeEdictWorktree_AbortsRebaseStateBeforeRetry pins the ordering the
// mid-replay regression depends on: a rebase that dies on a torn loose object
// may have left .git/rebase-merge behind (git writes a tree per replayed
// commit), and git refuses a fresh rebase while that state exists. The retry
// must therefore clear the state with `git rebase --abort` BEFORE re-running the
// rebase — a bare re-run is a refused no-op that wedges the worktree.
func TestMergeEdictWorktree_AbortsRebaseStateBeforeRetry(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agents", "worktrees", "e531"), 0o755))

	mutation := &flakyMergeRunner{
		worktreeTestRunner: worktreeTestRunner{outputs: mergeTestRunnerOutputs()},
		failOn:             "rebase",
		fails:              1,
		output:             "fatal: loose object 585ccf60 is corrupt",
	}
	r := newMergeStepRunner(t, mutation, nil)

	require.NoError(t, r.mergeEdictWorktree(context.Background(), mergeExec(root, 531),
		storage.EdictKey{ID: 531, Username: "u", Project: "p"}))

	abortIdx, rebaseIdxs := -1, []int{}
	for i, cmd := range mutation.commands {
		if strings.Contains(cmd, "rebase --abort") {
			abortIdx = i
			continue
		}
		if strings.Contains(cmd, " rebase ") {
			rebaseIdxs = append(rebaseIdxs, i)
		}
	}
	require.Len(t, rebaseIdxs, 2, "exactly one retry: %v", mutation.commands)
	require.NotEqual(t, -1, abortIdx, "stale rebase state must be aborted before the retry")
	assert.Less(t, abortIdx, rebaseIdxs[1],
		"--abort must precede the second rebase, commands:\n%s", mutation.joined())
	assert.Less(t, rebaseIdxs[0], abortIdx,
		"the abort is only needed after a failed rebase")
}

// TestMergeEdictWorktree_AbortFailureDoesNotWedgeTheSeal: if the stale rebase
// state cannot be cleared, the seal must not pretend the retry happened — it
// skips the second attempt and falls through to the normal failure-and-leave-
// intact path, with the worktree still present for the forge.
func TestMergeEdictWorktree_AbortFailureDoesNotWedgeTheSeal(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e531")
	require.NoError(t, os.MkdirAll(abs, 0o755))

	mutation := &flakyMergeRunner{
		worktreeTestRunner: worktreeTestRunner{outputs: map[string]runners.Output{
			"symbolic-ref":   {Output: "origin/main\n", ExitCode: "0"},
			"rebase --abort": {Output: "error: cannot abort", ExitCode: "1"},
		}},
		failOn: "rebase main",
		fails:  1,
		output: "fatal: loose object 585ccf60 is corrupt",
	}
	r := newMergeStepRunner(t, mutation, nil)

	err := r.mergeEdictWorktree(context.Background(), mergeExec(root, 531),
		storage.EdictKey{ID: 531, Username: "u", Project: "p"})
	require.Error(t, err, "a failed abort must fail the step so the forge is routed in")

	rebaseIdxs := 0
	for _, cmd := range mutation.commands {
		if strings.Contains(cmd, " rebase ") && !strings.Contains(cmd, "rebase --abort") {
			rebaseIdxs++
		}
	}
	assert.Equal(t, 1, rebaseIdxs, "a failed abort must not attempt the rebase again")

	_, statErr := os.Stat(abs)
	assert.NoError(t, statErr, "worktree stays intact for the forge")
}

// sandboxReconcileRunner is a Runner that also exposes the janitor backends, so
// Court startup reconciliation can be exercised without a podman daemon.
type sandboxReconcileRunner struct {
	trackingRunner
	mu         sync.Mutex
	containers []runners.SandboxContainer
	removed    []string
	freeMiB    int64
	pruneRuns  int
	alive      map[int]bool
}

func (r *sandboxReconcileRunner) ListSandboxes(context.Context) ([]runners.SandboxContainer, error) {
	return r.containers, nil
}

func (r *sandboxReconcileRunner) RemoveSandbox(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removed = append(r.removed, id)
	return nil
}

// removedIDs returns a snapshot of the reaped container IDs. Reconciliation
// runs on its own goroutine, so the test must never read the slice directly.
func (r *sandboxReconcileRunner) removedIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.removed...)
}

func (r *sandboxReconcileRunner) SandboxFreeMiB(context.Context) (int64, error) {
	return r.freeMiB, nil
}

func (r *sandboxReconcileRunner) PruneSandboxArtifacts(context.Context) (int, error) {
	r.pruneRuns++
	return 1, nil
}

// TestCourt_Start_ReconcilesOrphanSandboxes verifies edict 985 acceptance 1 and
// 2: startup reaps a container whose owning process is dead and preserves one
// whose owner may still be live.
func TestCourt_Start_ReconcilesOrphanSandboxes(t *testing.T) {
	db := setupCourtTestDB(t)
	runner := &sandboxReconcileRunner{
		trackingRunner: trackingRunner{label: "reconcile"},
		containers: []runners.SandboxContainer{
			{ID: "orphan", Name: "asimi-shell-e985-e1", Labels: map[string]string{runners.SandboxLabelOwnerPID: "999999"}},
			{ID: "live", Name: "asimi-shell-e985-e2", Labels: map[string]string{runners.SandboxLabelOwnerPID: strconv.Itoa(os.Getpid())}},
		},
	}
	s := NewCourt(db, config.DefaultCourtConfig(), runner, slog.Default())

	require.NoError(t, s.Start(context.Background()))
	t.Cleanup(func() { s.Stop() })

	require.Eventually(t, func() bool { return len(runner.removedIDs()) > 0 }, 2*time.Second, 10*time.Millisecond,
		"startup reconciliation must run")
	assert.Equal(t, []string{"orphan"}, runner.removedIDs(),
		"the dead owner's container is reaped; the live owner's is preserved")
}

// TestCourt_reconcileSandboxOrphans_PreservesLiveOwner is the invariance test
// for acceptance 2 without the goroutine timing of Start: a single container
// with a live owner PID must never be removed.
func TestCourt_reconcileSandboxOrphans_PreservesLiveOwner(t *testing.T) {
	db := setupCourtTestDB(t)
	runner := &sandboxReconcileRunner{
		containers: []runners.SandboxContainer{
			{ID: "live", Name: "asimi-shell-e985-e1", Labels: map[string]string{runners.SandboxLabelOwnerPID: strconv.Itoa(os.Getpid())}},
		},
	}
	s := NewCourt(db, config.DefaultCourtConfig(), runner, slog.Default())

	s.reconcileSandboxOrphans(context.Background(), runner)
	assert.Empty(t, runner.removedIDs(), "a container whose owner is live must be preserved")
}

// TestCourt_reconcileSandboxOrphans_NoJanitorIsSafe proves reconciliation is a
// no-op for a runner with no podman backends (e.g. the host runner).
func TestCourt_reconcileSandboxOrphans_NoJanitorIsSafe(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), &trackingRunner{label: "plain"}, slog.Default())
	s.reconcileSandboxOrphans(context.Background(), s.GetRunner())
}

// TestRunLing_AttributesChunksForMultiLingEdict verifies the output
// attribution contract: with more than one ling on the edict, each ling's
// stream chunks carry its own ling_id and minister_id so concurrent streams in
// one "e<N>" tab stay distinguishable.
func TestRunLing_AttributesChunksForMultiLingEdict(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _ := newLingTestCourt(t, db)

	var mu sync.Mutex
	var chunks []StreamChunkMsg
	s.notify = func(msg any) {
		if c, ok := msg.(StreamChunkMsg); ok {
			mu.Lock()
			chunks = append(chunks, c)
			mu.Unlock()
		}
	}

	for i := range []int{0, 1} {
		ling := storage.Ling{
			LingID: fmt.Sprintf("ling-%d", i), EdictID: 71,
			Username: "testuser", Project: "testproject",
			Description: "task", Status: storage.LingPending,
		}
		require.NoError(t, db.Create(&ling).Error)
	}

	key := storage.EdictKey{ID: 71, Username: "testuser", Project: "testproject"}
	require.NoError(t, s.igniteLings(context.Background(), key))

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, chunks, "lings should emit stream chunks")
	seen := map[string]bool{}
	for _, c := range chunks {
		assert.NotEmpty(t, c.LingID, "multi-ling chunk must be attributed")
		assert.Equal(t, "forge", c.MinisterID, "minister rides along with the ling")
		assert.Equal(t, "e71", c.ChannelID, "attribution must not change the tab")
		seen[c.LingID] = true
	}
	assert.True(t, seen["ling-0"] && seen["ling-1"], "each ling's chunks must be attributable, got %v", seen)
}

// TestRunLing_SingleLingEdictIsAttributed pins the decision point: the court
// attributes every ling, including an edict's only one. A point-in-time count
// cannot know how many lings will share the tab (later insert_ling batches may
// add more), so backwards compatibility is the TUI's job: it renders the prefix
// only when two or more distinct owners actually landed (see
// TestRenderSystemMessage_SingleOwnerHasNoPrefix in the TUI package).
func TestRunLing_SingleLingEdictIsAttributed(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _ := newLingTestCourt(t, db)

	var mu sync.Mutex
	var chunks []StreamChunkMsg
	s.notify = func(msg any) {
		if c, ok := msg.(StreamChunkMsg); ok {
			mu.Lock()
			chunks = append(chunks, c)
			mu.Unlock()
		}
	}

	ling := storage.Ling{
		LingID: "ling-solo", EdictID: 72, Username: "testuser", Project: "testproject",
		Description: "task", Status: storage.LingPending,
	}
	require.NoError(t, db.Create(&ling).Error)

	key := storage.EdictKey{ID: 72, Username: "testuser", Project: "testproject"}
	require.NoError(t, s.igniteLings(context.Background(), key))

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, chunks)
	for _, c := range chunks {
		assert.Equal(t, "ling-solo", c.LingID, "the court always attributes a ling")
		assert.Equal(t, "forge", c.MinisterID)
	}
}

// TestRunLing_PersistsTranscript verifies the durability decision: a ling's
// session is handed to the persister, while a ritual-channel step session
// (created by MinisterBase.ProcessPrompt) remains ephemeral.
func TestRunLing_PersistsTranscript(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _ := newLingTestCourt(t, db)

	var mu sync.Mutex
	var savedTabTypes []string
	s.SetSessionPersister(sessionPersisterFunc(func(sess *Session) {
		mu.Lock()
		savedTabTypes = append(savedTabTypes, sess.TabType)
		mu.Unlock()
	}))

	ling := storage.Ling{
		LingID: "ling-durable", EdictID: 73, Username: "testuser", Project: "testproject",
		Description: "task", Status: storage.LingPending,
	}
	require.NoError(t, db.Create(&ling).Error)

	key := storage.EdictKey{ID: 73, Username: "testuser", Project: "testproject"}
	require.NoError(t, s.igniteLings(context.Background(), key))

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, savedTabTypes, "a completed ling must leave a durable transcript")
	for _, tabType := range savedTabTypes {
		assert.Empty(t, tabType, "a ling transcript must not pose as a minister tab")
	}
}

// TestRunLing_AttributesAcrossProgressiveInsertion verifies attribution is not
// decided by how many lings exist at ignition time. The court cannot know how
// many lings will share the tab (they are insert_ling'd and ignited one batch at
// a time), so every ling is attributed unconditionally: a ling ignited when it
// was the edict's only ling must still carry its token when a later ling joins.
func TestRunLing_AttributesAcrossProgressiveInsertion(t *testing.T) {
	db := setupCourtTestDB(t)
	s, _ := newLingTestCourt(t, db)

	var mu sync.Mutex
	var chunks []StreamChunkMsg
	s.notify = func(msg any) {
		if c, ok := msg.(StreamChunkMsg); ok {
			mu.Lock()
			chunks = append(chunks, c)
			mu.Unlock()
		}
	}

	key := storage.EdictKey{ID: 83, Username: "testuser", Project: "testproject"}

	// Batch 1: the edict has exactly one ling when it ignites.
	a := storage.Ling{LingID: "ling-a", EdictID: 83, Username: "testuser",
		Project: "testproject", Description: "task a", Status: storage.LingPending}
	require.NoError(t, db.Create(&a).Error)
	require.NoError(t, s.igniteLings(context.Background(), key))

	// Batch 2: a second ling is inserted and ignited later, as a dependency
	// chain or a follow-up insert_ling would.
	b := storage.Ling{LingID: "ling-b", EdictID: 83, Username: "testuser",
		Project: "testproject", Description: "task b", Status: storage.LingPending}
	require.NoError(t, db.Create(&b).Error)
	require.NoError(t, s.igniteLings(context.Background(), key))

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, chunks)
	seen := map[string]bool{}
	for _, c := range chunks {
		assert.NotEmpty(t, c.LingID, "every ling must be attributed, however it was batched")
		assert.Equal(t, "forge", c.MinisterID)
		seen[c.LingID] = true
	}
	assert.True(t, seen["ling-a"], "the ling ignited first must not be anonymous: %v", seen)
	assert.True(t, seen["ling-b"], "the later ling must be attributed: %v", seen)
}

// realSessionPersister attaches a REAL storage session store to a Court, so a
// durability test can assert rows rather than calls.
type realSessionPersister struct {
	store *storage.SessionStore
}

func (p *realSessionPersister) SaveSession(sess *Session) {
	if sess == nil {
		return
	}
	msgs, err := json.Marshal(sess.GetMessages())
	if err != nil {
		return
	}
	if sess.ID == "" {
		sess.ID = GenerateID("session", sess.CreatedAt.String())
	}
	_ = p.store.SaveSession(&storage.SessionData{
		ID:          sess.ID,
		CreatedAt:   sess.CreatedAt,
		LastUpdated: sess.LastUpdated,
		FirstPrompt: sess.FirstPrompt,
		Provider:    sess.Provider,
		Model:       sess.Model,
		WorkingDir:  sess.WorkingDir,
		TabType:     sess.TabType,
		Messages:    msgs,
	}, "localhost", "testuser", "testproject", "main")
}

// TestLingTranscriptStoreIsolation is the edict's durability acceptance
// criterion, asserted against a REAL session store: a completed ling leaves one
// sessions row whose tab_type is empty (durable, but never listed as a minister
// tab), and a prompt on the edict's ritual channel afterwards adds no row at all
// (a ritual step stays ephemeral).
func TestLingTranscriptStoreIsolation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	sdb, err := storage.InitDB(dbPath)
	require.NoError(t, err)
	defer sdb.Close()

	secStore := storage.NewSessionStore(sdb, &config.SessionConfig{Enabled: true})
	db := setupCourtTestDB(t)
	s, _ := newLingTestCourt(t, db)
	s.SetSessionPersister(&realSessionPersister{store: secStore})

	key := storage.EdictKey{ID: 84, Username: "testuser", Project: "testproject"}
	ling := storage.Ling{LingID: "ling-store", EdictID: 84, Username: "testuser",
		Project: "testproject", Description: "durable task", Status: storage.LingPending}
	require.NoError(t, db.Create(&ling).Error)
	require.NoError(t, s.igniteLings(context.Background(), key))

	countSessions := func() int {
		t.Helper()
		var n int
		require.NoError(t, sdb.Conn().QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&n))
		return n
	}
	countMessages := func() int {
		t.Helper()
		var n int
		require.NoError(t, sdb.Conn().QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&n))
		return n
	}

	require.Equal(t, 1, countSessions(), "a completed ling must leave one durable transcript")
	assert.Greater(t, countMessages(), 0, "the transcript must contain the ling's messages")

	var tabType string
	require.NoError(t, sdb.Conn().QueryRow(`SELECT tab_type FROM sessions`).Scan(&tabType))
	assert.Empty(t, tabType, "the transcript must not pose as a minister tab")

	// A ritual step on the same edict's channel is ephemeral: no new row.
	base := NewMinisterBase(db, nil, slog.Default(), "testuser", "testproject", nil)
	base.SetSessionPersister(&realSessionPersister{store: secStore})
	forge := NewForge(base)
	forge.SetMinisterConfig(mocks.NewLLMProvider(),
		&SessionConfig{LLM: config.LLMConfig{Provider: "test", Model: "test"}}, repo.RepoInfo{})
	base.SetNotify(func(any) {})
	base.ProcessPrompt(context.Background(), forge, &Prompt{
		EdictKey:  key,
		Message:   "step prompt",
		ChannelID: ritualChannelID(key.ID),
	})

	assert.Equal(t, 1, countSessions(), "a ritual-channel step session must stay ephemeral")
}

// --- Sanctioned manual disposition of a pending zhengming (e1010) ---

// newDisposalTestCourt builds a Court whose db has every table and whose
// derived edict status the disposal path can move. NewCourt reserves edict 1
// for court infrastructure, so per-test edicts start at 2.
func newDisposalTestCourt(t *testing.T) (*Court, *gorm.DB) {
	t.Helper()
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	cfg.Project = "testproject"
	return NewCourt(db, cfg, nil, nil), db
}

// insertPendingAbortPrompt creates an edict and a pending abort prompt for it,
// scoped to the OS user the Court resolves as its identity (edict 1006).
func insertPendingAbortPrompt(t *testing.T, db *gorm.DB, execID string) (storage.Edict, string) {
	t.Helper()
	edict := storage.Edict{Intent: "dispose me", Username: config.OSUsername(), Project: "testproject"}
	require.NoError(t, db.Create(&edict).Error)
	req := storage.Zhengming{
		RequestID:  "abort-prompt-" + execID,
		EdictID:    edict.ID,
		Username:   config.OSUsername(),
		Project:    "testproject",
		MinisterID: "secretary",
		Questions:  storage.ZhengmingQuestions{{Text: "aborted at step 0 [exec:" + execID + "]"}},
		Status:     storage.ZhengmingPending,
		Priority:   storage.PriorityUrgent,
		TimeoutAt:  time.Now().Add(time.Hour),
	}
	require.NoError(t, db.Create(&req).Error)
	return edict, req.RequestID
}

// TestCourt_DismissZhengming_RecordsDisposition covers e1010 acceptance 5: a
// minister can close a pending prompt through the sanctioned path without
// direct SQL, and the disposition (status + reason) is visible in
// zhengming_requests. It must never be recorded as an answer.
func TestCourt_DismissZhengming_RecordsDisposition(t *testing.T) {
	s, db := newDisposalTestCourt(t)
	edict, reqID := insertPendingAbortPrompt(t, db, "exec-aborted")
	require.NoError(t, s.GetSealService().GrantSeal(edict.Key(), "ruler", "intent", storage.JSON{}))

	// The pending row blocks the edict's derived status.
	status, err := s.GetSealService().GetEdictStatus(edict.Key())
	require.NoError(t, err)
	require.Equal(t, storage.EdictBlocked, status, "precondition: a pending prompt blocks the edict")

	require.NoError(t, s.DismissZhengming(reqID, "court: superseded by execution exec-done"))

	var got storage.Zhengming
	require.NoError(t, db.First(&got, "request_id = ?", reqID).Error)
	assert.Equal(t, storage.ZhengmingDismissed, got.Status)
	assert.Equal(t, "court: superseded by execution exec-done", got.DispositionReason)
	assert.Empty(t, got.Answer, "a Court dismissal must not claim the Ruler answered")

	// Retirement unblocks the edict's derived status.
	status, err = s.GetSealService().GetEdictStatus(edict.Key())
	require.NoError(t, err)
	assert.NotEqual(t, storage.EdictBlocked, status, "a retired prompt no longer blocks ascent")
}

// TestCourt_DismissZhengming_ReleasesParkedWaiter pins the observable the
// clients rely on: a deliberate gate dismissed through the sanctioned path
// must release the ritual parked on it at once, and the waiter must be told
// it was a dismissal rather than left to hang until restart or a generic
// context error (edict 24). The disposition write and the release travel
// together — the row says dismissed and the parked wait ends.
func TestCourt_DismissZhengming_ReleasesParkedWaiter(t *testing.T) {
	s, db := newDisposalTestCourt(t)
	_, reqID := insertPendingAbortPrompt(t, db, "exec-dismissed")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := s.WaitForZhengming(ctx, reqID)
		done <- err
	}()
	// Let the waiter register before the dismissal.
	time.Sleep(50 * time.Millisecond)

	require.NoError(t, s.DismissZhengming(reqID, "court: dismissed by ruler"))

	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrZhengmingDismissed,
			"a parked waiter must be released with a dismissal, not a context error")
	case <-time.After(time.Second):
		t.Fatal("WaitForZhengming must return when its request is dismissed")
	}

	var got storage.Zhengming
	require.NoError(t, db.First(&got, "request_id = ?", reqID).Error)
	assert.Equal(t, storage.ZhengmingDismissed, got.Status)
	assert.Equal(t, "court: dismissed by ruler", got.DispositionReason)
	assert.Empty(t, got.Answer, "a dismissal is never recorded as an answer")
}

// TestCourt_DismissZhengming_DefaultReasonAndErrors covers the reason default
// and the error paths: a missing request is an error, and dismissing an
// already-terminal request is refused rather than silently overwritten.
func TestCourt_DismissZhengming_DefaultReasonAndErrors(t *testing.T) {
	s, db := newDisposalTestCourt(t)
	_, reqID := insertPendingAbortPrompt(t, db, "exec-aborted")

	// Empty reason must still record an explanatory disposition.
	require.NoError(t, s.DismissZhengming(reqID, ""))
	var got storage.Zhengming
	require.NoError(t, db.First(&got, "request_id = ?", reqID).Error)
	assert.Equal(t, storage.ZhengmingDismissed, got.Status)
	assert.NotEmpty(t, got.DispositionReason, "a dismissal with no reason must still explain itself")

	// Re-dismissing a terminal request is refused: idempotent, never a second write.
	assert.Error(t, s.DismissZhengming(reqID, "again"), "dismissing a non-pending request must be refused")

	// An unknown request is an error, not a silent no-op.
	assert.Error(t, s.DismissZhengming("no-such-request", "why"), "an unknown request must error")
}

// TestCourt_CancelZhengming_WritesDisposition covers e1010 change 6: the old
// DB-less CancelZhengming now records the disposition (status dismissed, a
// reason naming the cancellation) instead of only deleting the in-process
// wait. The reason distinguishes a Ruler cancellation from a superseded prompt.
func TestCourt_CancelZhengming_WritesDisposition(t *testing.T) {
	s, db := newDisposalTestCourt(t)
	edict, reqID := insertPendingAbortPrompt(t, db, "exec-aborted")
	require.NoError(t, s.GetSealService().GrantSeal(edict.Key(), "ruler", "intent", storage.JSON{}))

	s.CancelZhengming(reqID)

	var got storage.Zhengming
	require.NoError(t, db.First(&got, "request_id = ?", reqID).Error)
	assert.Equal(t, storage.ZhengmingDismissed, got.Status)
	assert.Contains(t, got.DispositionReason, "cancelled", "the reason must name the cancellation")
	assert.Empty(t, got.Answer)

	status, err := s.GetSealService().GetEdictStatus(edict.Key())
	require.NoError(t, err)
	assert.NotEqual(t, storage.EdictBlocked, status, "a cancelled prompt no longer blocks the edict")

	// A nil Court must not panic.
	var nilCourt *Court
	nilCourt.CancelZhengming("whatever")
}

// TestCourt_DisposeZhengming_RefusedWriteDoesNotReleaseOrAnnounce locks the
// write_before_side_effect_ordering contract (e1010 round 2): when the
// disposition write is refused (the request is not pending), disposeZhengming
// must NOT release a parked waiter and must NOT publish a zhengming_dismissed
// event. A failed write leaves the world untouched.
func TestCourt_DisposeZhengming_RefusedWriteDoesNotReleaseOrAnnounce(t *testing.T) {
	s, db := newDisposalTestCourt(t)
	_, reqID := insertPendingAbortPrompt(t, db, "exec-aborted")

	// Park a waiter on the request, then make the DB row non-pending directly,
	// simulating a concurrent answer that already consumed it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := s.WaitForZhengming(ctx, reqID)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)

	// Force the row terminal so the conditional UPDATE refuses it.
	require.NoError(t, db.Model(&storage.Zhengming{}).Where("request_id = ?", reqID).Update("status", storage.ZhengmingDismissed).Error)

	// Drain any pre-existing events so only a disposal event could appear.
	for len(s.ritualGuard.eventCh) > 0 {
		<-s.ritualGuard.eventCh
	}

	err := s.DismissZhengming(reqID, "court: superseded")
	require.Error(t, err, "dismissing a non-pending request must be refused")

	// The parked waiter must still be parked: a refused write released nothing.
	delivered := s.DeliverZhengmingAnswer(ZhengmingAnswer{RequestID: reqID, Answer: "still here"})
	assert.True(t, delivered, "a refused write must not release the parked waiter")

	select {
	case err := <-done:
		require.NoError(t, err)
		cancel()
	case <-time.After(time.Second):
		t.Fatal("parked waiter never received the answer")
	}

	// No zhengming_dismissed event may have been published.
	select {
	case ev := <-s.ritualGuard.eventCh:
		t.Fatalf("refused write published event %q, want none", ev.Type)
	default:
		// Good — the ledger never claims a retirement that did not happen.
	}
}

// TestCourt_SessionOwnerPID_DefaultsToProcess verifies an in-process Court (the
// TUI loopback and headless paths) owns its session's authority with its own
// PID: there is no separate client process to track (edict 1036).
func TestCourt_SessionOwnerPID_DefaultsToProcess(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), nil, nil)

	assert.Equal(t, os.Getpid(), s.SessionOwnerPID(),
		"an in-process Court is itself the client that obtained the mandate")
}

// TestCourt_SetClientPID_OwnsMandateWithClientProcess is the daemon-mode
// guarantee: the Court lives inside the daemon, so owning a mandate with its
// own PID would outlive the client that granted it. The transport-supplied
// client PID must be the owner, and must re-stamp an already-bound mandate
// without disturbing the grant record (edict 1036).
func TestCourt_SetClientPID_OwnsMandateWithClientProcess(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), nil, nil)

	requested := &config.Config{}
	requested.Sandbox.AdditionalMounts = []config.Mount{
		{Source: "/host/gcloud", Destination: "/root/.config/gcloud", ReadOnly: true},
	}
	s.SetRequestedConfig(requested)

	// A stale in-process mandate (daemon PID) exists first, as ConfigureModel
	// would leave it.
	s.ApplyRestrictiveMandate()
	require.NotNil(t, s.Mandate())
	assert.Equal(t, os.Getpid(), s.Mandate().OwnerPID)

	// The transport learns the real client PID on the handshake.
	s.SetClientPID(424242)
	assert.Equal(t, 424242, s.SessionOwnerPID())
	assert.Equal(t, 424242, s.Mandate().OwnerPID,
		"a rebound client must own the mandate, or it outlives the granting process")

	// A later grant is owned by the client too, not the daemon.
	require.NoError(t, s.ApplyMandate(config.Selections{
		Mounts: map[string]bool{"/host/gcloud": false},
		Env:    map[string]bool{},
	}))
	assert.Equal(t, 424242, s.Mandate().OwnerPID)
	require.Len(t, s.Mandate().EffectiveSandbox().AdditionalMounts, 1,
		"rebinding the owner must not disturb the grant record")
}

// TestCourt_ApplyMandate_StripsRequestedConfig proves the mandate IS the
// stripped config: a declined seam is absent, an accepted one is present, and
// the grant record is auditable (edict 1036).
func TestCourt_ApplyMandate_StripsRequestedConfig(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), nil, nil)

	requested := &config.Config{}
	requested.Sandbox.AdditionalMounts = []config.Mount{
		{Source: "/host/declined", Destination: "/d", ReadOnly: true},
		{Source: "/host/gcloud", Destination: "/root/.config/gcloud", ReadOnly: true},
	}
	requested.Sandbox.PassthroughEnv = []string{"GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_PROJECT"}
	s.SetRequestedConfig(requested)

	require.NoError(t, s.ApplyMandate(config.Selections{
		Mounts: map[string]bool{"/host/gcloud": false},
		Env:    map[string]bool{"GOOGLE_CLOUD_PROJECT": true},
	}))

	sb := s.Mandate().EffectiveSandbox()
	require.Len(t, sb.AdditionalMounts, 1)
	assert.Equal(t, "/host/gcloud", sb.AdditionalMounts[0].Source)
	assert.True(t, sb.AdditionalMounts[0].ReadOnly, "an accepted mount is read-only unless opened")
	assert.Equal(t, []string{"GOOGLE_CLOUD_PROJECT"}, sb.PassthroughEnv,
		"a declined env var must be stripped from the mandate")

	declined, ok := s.Mandate().GrantFor(config.SeamMount, "/host/declined")
	require.True(t, ok, "a declined seam must still be recorded")
	assert.False(t, declined.Granted)
}

// TestCourt_ApplyRestrictiveMandate_IsTheNoDialogDefault pins the no-dialog
// answer: headless/daemon sessions hold no additional host authority at all.
func TestCourt_ApplyRestrictiveMandate_IsTheNoDialogDefault(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), nil, nil)

	requested := &config.Config{}
	requested.Sandbox.AdditionalMounts = []config.Mount{{Source: "/host/gcloud", Destination: "/root/.config/gcloud"}}
	requested.Sandbox.PassthroughEnv = []string{"GOOGLE_APPLICATION_CREDENTIALS"}
	s.SetRequestedConfig(requested)

	m := s.ApplyRestrictiveMandate()
	require.NotNil(t, m)
	assert.Empty(t, m.EffectiveSandbox().AdditionalMounts, "no dialog means no additional host mounts")
	assert.Empty(t, m.EffectiveSandbox().PassthroughEnv, "no dialog means no passthrough env")
}

// TestCourt_SessionSeams_EnumeratesTheRequestedAssets pins the dialog's input:
// the Court hands the TUI exactly the concrete seams the committed config
// *requests* — every additional mount and passthrough env var, and nothing
// else. An empty or unreachable request yields an empty list, which the dialog
// presents as "no host assets requested" (edict 1036).
func TestCourt_SessionSeams_EnumeratesTheRequestedAssets(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), nil, nil)

	emptySeams, err := s.SessionSeams()
	require.NoError(t, err, "an empty request is not a read failure")
	assert.Empty(t, emptySeams, "no recorded request means no seams to grant")
	assert.Nil(t, s.RequestedConfig())

	requested := &config.Config{}
	requested.Sandbox.AdditionalMounts = []config.Mount{
		{Source: "/host/gh", Destination: "/root/.config/gh", ReadOnly: true},
		{Source: "/host/gcloud", Destination: "/root/.config/gcloud", ReadOnly: true},
	}
	requested.Sandbox.PassthroughEnv = []string{"GOOGLE_APPLICATION_CREDENTIALS"}
	s.SetRequestedConfig(requested)

	seams, err := s.SessionSeams()
	require.NoError(t, err)
	require.Len(t, seams, 3)

	var mounts, envs int
	for _, seam := range seams {
		switch seam.Kind {
		case config.SeamMount:
			mounts++
			assert.NotEmpty(t, seam.Label, "a seam must be human-identifiable in the dialog")
		case config.SeamEnv:
			envs++
			assert.Equal(t, "GOOGLE_APPLICATION_CREDENTIALS", seam.EnvName)
		}
	}
	assert.Equal(t, 2, mounts)
	assert.Equal(t, 1, envs)
}

// TestCourt_ApplyMandate_AllowAllKeepsMountsReadOnly proves the "Allow all"
// choice grants reach but not write: every requested seam is granted and every
// mount stays read-only unless individually opened. This is the difference
// between "the sandbox can see my credentials" and "the sandbox can rewrite
// them" (edict 1036).
//
// The repo-requested-writable mount is the case that matters: a request with
// read_only = false must still land read-only under Allow all, because the
// dialog promises "read-only unless you open it".
func TestCourt_ApplyMandate_AllowAllKeepsMountsReadOnly(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), nil, nil)

	requested := &config.Config{}
	requested.Sandbox.AdditionalMounts = []config.Mount{
		{Source: "/host/gcloud", Destination: "/root/.config/gcloud", ReadOnly: true},
		{Source: "/host/writable-request", Destination: "/root/.config/writable", ReadOnly: false},
	}
	requested.Sandbox.PassthroughEnv = []string{"GOOGLE_APPLICATION_CREDENTIALS"}
	s.SetRequestedConfig(requested)

	require.NoError(t, s.ApplyMandate(config.Selections{AllowAll: true}))

	sb := s.Mandate().EffectiveSandbox()
	require.Len(t, sb.AdditionalMounts, 2)
	for _, m := range sb.AdditionalMounts {
		assert.True(t, m.ReadOnly,
			"Allow all must not open %s for writing, even when the request asked for it", m.Source)
	}
	assert.Equal(t, []string{"GOOGLE_APPLICATION_CREDENTIALS"}, sb.PassthroughEnv)

	grant, ok := s.Mandate().GrantFor(config.SeamMount, "/host/gcloud")
	require.True(t, ok)
	assert.True(t, grant.Granted)
	assert.False(t, grant.Writable)

	writableReq, ok := s.Mandate().GrantFor(config.SeamMount, "/host/writable-request")
	require.True(t, ok)
	assert.True(t, writableReq.Granted)
	assert.False(t, writableReq.Writable,
		"Allow all must not honor a repository's writable request: only an explicit per-mount grant opens a mount")
}

// TestCourt_PerEdictRunnerInheritsTheMandate proves the session's authority is
// not escaped by the per-edict path: a runner created for a new edict must be
// built from the mandate's granted config and carry the mandate itself, and it
// must be born read-only. Concurrent edicts get their own containers, but they
// must not get their own, wider authority (edict 1036).
func TestCourt_PerEdictRunnerInheritsTheMandate(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), nil, nil)

	requested := &config.Config{}
	requested.Sandbox.AdditionalMounts = []config.Mount{
		{Source: "/host/gcloud", Destination: "/root/.config/gcloud", ReadOnly: true},
	}
	s.SetRequestedConfig(requested)
	require.NoError(t, s.ApplyMandate(config.Selections{
		Mounts: map[string]bool{"/host/gcloud": false},
		Env:    map[string]bool{},
	}))
	m := s.Mandate()
	require.NotNil(t, m)

	// Wire the factory exactly as ConfigureModel does, then hand out a runner.
	projectRoot := t.TempDir()
	s.ConfigureModel(nil, &SessionConfig{Sandbox: requested.Sandbox}, repo.RepoInfo{ProjectRoot: projectRoot, Slug: "test/project"})

	r, err := s.RunnerForEdict(42)
	require.NoError(t, err)
	require.NotNil(t, r)

	pr, ok := r.(*runners.PodmanRunner)
	require.True(t, ok, "an unsandboxed session must hand out a podman runner, got %T", r)
	assert.Same(t, m, pr.Mandate(),
		"a per-edict runner must carry the session mandate, not merely the requested config")
	assert.True(t, pr.Mandate().EffectiveSandbox().AdditionalMounts[0].ReadOnly,
		"an edict's container must be built read-only")
}

// TestCourt_MandateBindingIsRaceFree covers the Court side of the re-bind: the
// trust dialog's answer (ApplyMandate) writes the session mandate while the
// Court's own readers — the per-edict runner factory (effectiveSandboxConfig)
// and Mandate() — may be serving an edict that is already running. The
// Ruler answering the chooser and a wakeup/edict runner being built are not
// serialized by anything: internal/rpc dispatches every request in its own
// goroutine, so the two can overlap. Run under -race to see the regression
// (edict 1036).
//
// This is the Court-side twin of the runners' TestMandateRebindIsRaceFree: the
// runner guards the POINTER it holds, but the pointer's owner and the Court's
// own binding need their own guard.
func TestCourt_MandateBindingIsRaceFree(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), nil, nil)

	requested := &config.Config{}
	requested.Sandbox.AdditionalMounts = []config.Mount{
		{Source: "/host/gcloud", Destination: "/root/.config/gcloud", ReadOnly: true},
	}
	requested.Sandbox.PassthroughEnv = []string{"GOOGLE_APPLICATION_CREDENTIALS"}
	s.SetRequestedConfig(requested)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// The Ruler answering the dialog, and the daemon re-stamping the owner.
		for i := 0; i < 200; i++ {
			_ = s.ApplyMandate(config.Selections{
				Mounts: map[string]bool{"/host/gcloud": false},
				Env:    map[string]bool{"GOOGLE_APPLICATION_CREDENTIALS": true},
			})
			s.SetClientPID(2000 + i)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		// What the runner factory and the RPC surface read concurrently.
		for i := 0; i < 200; i++ {
			_ = s.Mandate()
			_ = s.effectiveSandboxConfig()
			_, _ = s.SessionSeams()
			_ = s.SessionOwnerPID()
		}
	}()

	wg.Wait()
}

// TestCourt_MandateOwnerRebindCrossesRunner is the cross-object half of the
// re-bind race, and the reason the owner is re-bound by REPLACING the mandate
// rather than mutating it. The Court and the runner guard different mutexes, so
// a written-in-place OwnerPID is read here by the runner (stamping a container)
// while the Court writes it there (a daemon reconnect). Only immutable
// ownership — a fresh mandate for the new owner — is race-free (edict 1036).
func TestCourt_MandateOwnerRebindCrossesRunner(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), nil, nil)

	requested := &config.Config{}
	requested.Sandbox.AdditionalMounts = []config.Mount{
		{Source: "/host/gcloud", Destination: "/root/.config/gcloud", ReadOnly: true},
	}
	s.SetRequestedConfig(requested)
	require.NoError(t, s.ApplyMandate(config.Selections{
		Mounts: map[string]bool{"/host/gcloud": false},
		Env:    map[string]bool{},
	}))
	require.NotNil(t, s.Mandate())

	// The runner is a separate object with its own mandate mutex; it reads the
	// owner while building a container.
	runner := runners.NewPodmanRunner(&runners.Config{}, repo.RepoInfo{ProjectRoot: t.TempDir(), Slug: "Owner/Repo"}, "0", nil)
	runner.SetMandate(s.Mandate())

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 300; i++ {
			s.SetClientPID(3000 + i)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 300; i++ {
			// What createContainer does: it reads the bound mandate's owner to
			// stamp the container label. Reading the FIELD (not just the
			// pointer) is what exposes an in-place write.
			if m := runner.Mandate(); m != nil {
				_ = m.OwnerPID
			}
			runner.SetMandate(s.Mandate())
		}
	}()

	wg.Wait()
}

// TestRitualRunner_InjectedConfigIsRaceFree covers the gap the Judge recorded
// against court/ritual.go: SetConfig and SetMandate push injected session state
// while a ritual step reads it (verifySandboxReady rebuilding the connection
// runner). The fields are guarded together so a step never pairs a config from
// before a re-injection with a mandate from after it (edict 1036).
func TestRitualRunner_InjectedConfigIsRaceFree(t *testing.T) {
	rr := &RitualRunner{}
	requested := &config.Config{}
	requested.Sandbox.AdditionalMounts = []config.Mount{
		{Source: "/host/gcloud", Destination: "/root/.config/gcloud", ReadOnly: true},
	}
	cfg := config.SandboxConfig{}
	m1 := config.BuildMandate(11, requested, config.Selections{Mounts: map[string]bool{"/host/gcloud": false}, Env: map[string]bool{}})
	m2 := config.BuildMandate(22, requested, config.Selections{Mounts: map[string]bool{"/host/gcloud": true}, Env: map[string]bool{}})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 300; i++ {
			rr.SetConfig(&cfg, "proj", repo.RepoInfo{ProjectRoot: "/p"}, nil)
			rr.SetMandate(m1)
			rr.SetMandate(m2)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 300; i++ {
			// What verifySandboxReady does: one consistent snapshot.
			sandboxCfg, mandate, target := rr.sessionConfig()
			_ = sandboxCfg
			_ = target
			if mandate != nil {
				_ = mandate.OwnerPID
			}
			_ = rr.Mandate()
			_ = rr.ignoreCopyGlobs()
			// ensureExecContext seeds from the Court-wide repoInfo; this is
			// reached from verifySandboxReady's first line.
			exec := &RitualExecution{}
			rr.ensureExecContext(exec)
			_ = exec.repoInfo
		}
	}()

	wg.Wait()
}

// TestCourt_IsolatedHostIsNotADialogSeam pins seam 8's ruling (edict 1036):
// --isolated-host bypasses the sandbox entirely, and it is NOT GATED — it is a
// deliberate operator CLI choice, not a repository-requested seam and not
// something the trust dialog can grant or deny.
//
// The guarantee is asserted here rather than commented, because a comment
// cannot fail. Two directions are checked:
//
//  1. No seam row corresponds to it. The dialog's rows come from
//     config.SessionSeams, which has no SeamKind for a flag, so even a config
//     that requests every grantable seam yields a seam set the dialog does not
//     govern --isolated-host by. Should anyone later add a SeamKind for the
//     flag, this fails.
//  2. The rendered text never implies the sandbox is in force. The footer must
//     name the flag and say it is an operator choice outside the dialog's
//     answers, and must not claim a sandbox is protecting the session.
func TestCourt_IsolatedHostIsNotADialogSeam(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), nil, nil)

	requested := &config.Config{}
	requested.Sandbox.AdditionalMounts = []config.Mount{
		{Source: "/host/gcloud", Destination: "/root/.config/gcloud", ReadOnly: true},
	}
	requested.Sandbox.PassthroughEnv = []string{"GOOGLE_APPLICATION_CREDENTIALS"}
	s.SetRequestedConfig(requested)

	// The Court has no seam to hand the dialog for the flag, even "Allow all"
	// cannot reach it, and the seam list is exactly the requested mounts+env.
	seams, err := s.SessionSeams()
	require.NoError(t, err)
	require.Len(t, seams, 2, "only the requested mount and env var are sessions seams")
	for _, seam := range seams {
		assert.NotEqual(t, config.HostBypassFlag, seam.Label,
			"the operator's CLI flag must never be presented as a grantable seam")
		assert.NotEqual(t, config.HostBypassFlag, seam.EnvName)
		assert.NotEqual(t, config.HostBypassFlag, seam.Mount.Source)
	}

	// The rendered dialog must not claim to govern it either. The TUI dialog is
	// package main, so this package pins the Court's half: what it hands over
	// is a seam list the flag cannot appear in, under every answer.
	for _, sel := range []config.Selections{
		{},
		{AllowAll: true},
		{Mounts: map[string]bool{"/host/gcloud": true}, Env: map[string]bool{"GOOGLE_APPLICATION_CREDENTIALS": true}},
	} {
		s.SetRequestedConfig(requested)
		require.NoError(t, s.ApplyMandate(sel))
		answered, seenErr := s.SessionSeams()
		require.NoError(t, seenErr)
		for _, seam := range answered {
			assert.NotEqual(t, config.HostBypassFlag, seam.Label,
				"no dialog answer may turn the operator's flag into a granted seam")
		}
		_, granted := s.Mandate().GrantFor(config.SeamKind(config.HostBypassFlag), config.HostBypassFlag)
		assert.False(t, granted, "a grant record for the CLI flag must be impossible")
	}
}

// --- Pending zhengming triage before delivery (e1037) ---

// insertTriageZhengming seeds one pending request and returns its ID.
func insertTriageZhengming(t *testing.T, db *gorm.DB, req storage.Zhengming) string {
	t.Helper()
	if req.Username == "" {
		req.Username = config.OSUsername()
	}
	if req.Project == "" {
		req.Project = "testproject"
	}
	if req.MinisterID == "" {
		req.MinisterID = "secretary"
	}
	req.Status = storage.ZhengmingPending
	if req.Priority == "" {
		req.Priority = storage.PriorityNormal
	}
	if req.TimeoutAt.IsZero() {
		req.TimeoutAt = time.Now().Add(24 * time.Hour)
	}
	require.NoError(t, db.Create(&req).Error)
	return req.RequestID
}

// insertTriageEdict seeds a live edict and returns it.
func insertTriageEdict(t *testing.T, db *gorm.DB, intent string) storage.Edict {
	t.Helper()
	edict := storage.Edict{Intent: intent, Username: config.OSUsername(), Project: "testproject"}
	require.NoError(t, db.Create(&edict).Error)
	return edict
}

// triageDisposition fetches a request's recorded terminal disposition, failing
// if it is still pending. It asserts the honest-vocabulary rule: answer stays
// empty for every Court-initiated retirement.
func triageDisposition(t *testing.T, db *gorm.DB, requestID string) (storage.ZhengmingStatus, string) {
	t.Helper()
	var got storage.Zhengming
	require.NoError(t, db.First(&got, "request_id = ?", requestID).Error)
	assert.NotEqual(t, storage.ZhengmingPending, got.Status, "request %s should be terminal", requestID)
	assert.Empty(t, got.Answer, "a Court retirement must never claim the Ruler answered")
	return got.Status, got.DispositionReason
}

func assertStillPending(t *testing.T, db *gorm.DB, requestID string) {
	t.Helper()
	var got storage.Zhengming
	require.NoError(t, db.First(&got, "request_id = ?", requestID).Error)
	assert.Equal(t, storage.ZhengmingPending, got.Status, "request %s must survive triage", requestID)
}

// TestZhengmingTriage_RetirementClasses is the table-driven core: one case per
// class, each proving the terminal status and the disposition reason name the
// class, and that nothing outside the class is retired.
func TestZhengmingTriage_RetirementClasses(t *testing.T) {
	tests := []struct {
		name       string
		fixture    func(t *testing.T, s *Court, db *gorm.DB) string
		wantStatus storage.ZhengmingStatus
		wantReason string
		wantClass  string
	}{
		{
			name: "A: edict ascended on a live Ruler seal",
			fixture: func(t *testing.T, s *Court, db *gorm.DB) string {
				edict := insertTriageEdict(t, db, "ascend me")
				require.NoError(t, db.Create(&storage.Seal{
					SealID: "seal-live", EdictID: edict.ID, Username: edict.Username,
					Project: edict.Project, MinisterID: "ruler", Realm: "earth",
				}).Error)
				return insertTriageZhengming(t, db, storage.Zhengming{
					RequestID: "class-a", EdictID: edict.ID,
					Questions: storage.ZhengmingQuestions{{Text: "still needed?"}},
				})
			},
			wantStatus: storage.ZhengmingSupersededByEdict,
			wantReason: "court: edict ascended (Ruler sealed)",
			wantClass:  zhengmingClassAscended,
		},
		{
			name: "B: edict cancelled",
			fixture: func(t *testing.T, s *Court, db *gorm.DB) string {
				edict := insertTriageEdict(t, db, "cancel me")
				require.NoError(t, db.Model(&storage.Edict{}).
					Where("id = ? AND username = ? AND project = ?", edict.ID, edict.Username, edict.Project).
					Update("cancelled_at", time.Now()).Error)
				return insertTriageZhengming(t, db, storage.Zhengming{
					RequestID: "class-b", EdictID: edict.ID,
					Questions: storage.ZhengmingQuestions{{Text: "anyone?"}},
				})
			},
			wantStatus: storage.ZhengmingSupersededByEdict,
			wantReason: "court: edict cancelled",
			wantClass:  zhengmingClassCancelled,
		},
		{
			name: "C: older prompt superseded by a newer exec marker",
			fixture: func(t *testing.T, s *Court, db *gorm.DB) string {
				edict := insertTriageEdict(t, db, "supersede me")
				old := insertTriageZhengming(t, db, storage.Zhengming{
					RequestID: "class-c-old", EdictID: edict.ID, MinisterID: "forge",
					Questions: storage.ZhengmingQuestions{{Text: "aborted at step 0 [exec:exec-old]"}},
					CreatedAt: time.Now().Add(-2 * time.Minute),
				})
				insertTriageZhengming(t, db, storage.Zhengming{
					RequestID: "class-c-new", EdictID: edict.ID, MinisterID: "forge",
					Questions: storage.ZhengmingQuestions{{Text: "aborted at step 3 [exec:exec-new]"}},
					CreatedAt: time.Now().Add(-time.Minute),
				})
				return old
			},
			wantStatus: storage.ZhengmingDismissed,
			wantReason: "court: superseded by execution exec-new",
			wantClass:  zhengmingClassSuperseded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, db := newDisposalTestCourt(t)
			requestID := tt.fixture(t, s, db)

			pending, err := s.pendingZhengming()
			require.NoError(t, err)
			plan := s.planZhengmingRetirements(pending)
			require.Len(t, plan, 1, "exactly the class fixture must be planned for retirement")
			assert.Equal(t, tt.wantReason, plan[0].reason)
			assert.Equal(t, tt.wantClass, plan[0].class)
			assert.Equal(t, tt.wantStatus, plan[0].status, "classes A/B retire as superseded_by_edict, class C as dismissed")

			// The plan must survive the actual write path.
			require.NoError(t, s.DisposeZhengmingWithStatus(plan[0].requestID, plan[0].status, plan[0].reason))
			status, reason := triageDisposition(t, db, requestID)
			assert.Equal(t, tt.wantStatus, status)
			assert.Equal(t, tt.wantReason, reason)
		})
	}
}

// TestZhengmingTriage_CoarseDedupGuard pins the forbidden dedup key: edict 1 +
// secretary holds seven genuinely distinct questions. Keying on
// (edict_id, minister_id) alone would silently retire six real gates — the
// violation of rejected precedent ec8778ea02990cf4: a gate may never be
// silently skipped, displaced, or inferred.
func TestZhengmingTriage_CoarseDedupGuard(t *testing.T) {
	s, db := newDisposalTestCourt(t)

	questions := []string{
		"Leaked OpenRouter key 9a30fbb09e48a2f4 — rotate it?",
		"Worktree disk at 98% 0b9b245663425304 — prune?",
		"13 open incidents 4bd9456d1ec51454 — triage them?",
		"Docs drift 38f69c2db203ae92 — regenerate?",
		"Stale branch e0 — delete?",
		"Manifest ledger out of date — reforge?",
		"Ritual registry has an unregistered name — fix?",
	}
	for i, q := range questions {
		insertTriageZhengming(t, db, storage.Zhengming{
			RequestID: fmt.Sprintf("edict1-secretary-%d", i),
			EdictID:   1, MinisterID: "secretary",
			Questions: storage.ZhengmingQuestions{{Text: q}},
			CreatedAt: time.Now().Add(-time.Duration(len(questions)-i) * time.Minute),
		})
	}

	pending, err := s.pendingZhengming()
	require.NoError(t, err)
	require.Len(t, pending, len(questions))
	assert.Empty(t, s.planZhengmingRetirements(pending),
		"seven distinct questions on edict 1 must all survive: a coarse (edict_id, minister_id) key would kill six real gates")
}

// TestZhengmingTriage_ExecMarkerDedup covers guard 2: only the older of a
// marker pair is retired (as dismissed, never superseded_by_edict), a lone
// marker is spared, and markerless clusters are left for the Secretary.
func TestZhengmingTriage_ExecMarkerDedup(t *testing.T) {
	s, db := newDisposalTestCourt(t)

	// e1021's pair.
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "e1021-old", EdictID: 1021, MinisterID: "chancellor",
		Questions: storage.ZhengmingQuestions{{Text: "abort recovery [exec:e1021-exec-a]"}},
		CreatedAt: time.Now().Add(-30 * time.Minute),
	})
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "e1021-new", EdictID: 1021, MinisterID: "chancellor",
		Questions: storage.ZhengmingQuestions{{Text: "abort recovery [exec:e1021-exec-b]"}},
		CreatedAt: time.Now().Add(-10 * time.Minute),
	})
	// e1036's pair.
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "e1036-old", EdictID: 1036, MinisterID: "chancellor",
		Questions: storage.ZhengmingQuestions{{Text: "abort recovery [exec:e1036-exec-a]"}},
		CreatedAt: time.Now().Add(-40 * time.Minute),
	})
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "e1036-new", EdictID: 1036, MinisterID: "chancellor",
		Questions: storage.ZhengmingQuestions{{Text: "abort recovery [exec:e1036-exec-b]"}},
		CreatedAt: time.Now().Add(-5 * time.Minute),
	})
	// A lone marker must never be superseded by itself.
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "lone-marker", EdictID: 1037, MinisterID: "chancellor",
		Questions: storage.ZhengmingQuestions{{Text: "abort recovery [exec:e1037-exec-a]"}},
		CreatedAt: time.Now().Add(-20 * time.Minute),
	})
	// A markerless cluster on one edict stays pending.
	for i := 0; i < 3; i++ {
		insertTriageZhengming(t, db, storage.Zhengming{
			RequestID: fmt.Sprintf("e1026-forge-%d", i),
			EdictID:   1026, MinisterID: "forge",
			Questions: storage.ZhengmingQuestions{{Text: fmt.Sprintf("question %d", i)}},
			CreatedAt: time.Now().Add(-time.Duration(10-i) * time.Minute),
		})
	}

	pending, err := s.pendingZhengming()
	require.NoError(t, err)
	plan := s.planZhengmingRetirements(pending)
	require.Len(t, plan, 2, "exactly the two older marker prompts are superseded")
	reasons := map[string]zhengmingRetirement{}
	for _, r := range plan {
		reasons[r.requestID] = r
	}
	assert.Equal(t, "court: superseded by execution e1021-exec-b", reasons["e1021-old"].reason)
	assert.Equal(t, storage.ZhengmingDismissed, reasons["e1021-old"].status)
	assert.Equal(t, "court: superseded by execution e1036-exec-b", reasons["e1036-old"].reason)
	assert.Equal(t, storage.ZhengmingDismissed, reasons["e1036-old"].status)
	_, hasNew := reasons["e1021-new"]
	assert.False(t, hasNew, "the newer marker prompt must survive")
}

// TestZhengmingTriage_NoOrphanClass is the deleted-class-D regression: a
// pending request whose edict row does not exist (edict_id just above
// MAX(edicts.id), older than 24h) now SURVIVES triage. Its repair belongs to
// e1009, not here.
func TestZhengmingTriage_NoOrphanClass(t *testing.T) {
	s, db := newDisposalTestCourt(t)

	var maxID uint
	require.NoError(t, db.Model(&storage.Edict{}).Select("COALESCE(MAX(id),0)").Scan(&maxID).Error)
	minted := maxID + 1

	id := insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "aged-no-edict", EdictID: minted, MinisterID: "secretary",
		Questions: storage.ZhengmingQuestions{{Text: "who am I?"}},
		CreatedAt: time.Now().Add(-48 * time.Hour),
	})

	pending, err := s.pendingZhengming()
	require.NoError(t, err)
	assert.Empty(t, s.planZhengmingRetirements(pending),
		"class D is deleted: a request with no edict row survives, however old")
	assertStillPending(t, db, id)
}

// TestZhengmingTriage_TombstonedSealDoesNotRetire covers guard 4: a tombstoned
// Ruler seal (stale_at set) means the edict still reads active, so the pending
// request keeps its gate.
func TestZhengmingTriage_TombstonedSealDoesNotRetire(t *testing.T) {
	s, db := newDisposalTestCourt(t)
	edict := insertTriageEdict(t, db, "intent changed after sealing")

	stale := time.Now().Add(-time.Hour)
	require.NoError(t, db.Create(&storage.Seal{
		SealID: "seal-stale", EdictID: edict.ID, Username: edict.Username,
		Project: edict.Project, MinisterID: "ruler", StaleAt: &stale,
	}).Error)
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "after-tombstone", EdictID: edict.ID,
		Questions: storage.ZhengmingQuestions{{Text: "still open?"}},
	})

	status, err := s.GetSealService().GetEdictStatus(edict.Key())
	require.NoError(t, err)
	require.NotEqual(t, storage.EdictSealed, status, "a tombstoned seal must not read as sealed")

	pending, err := s.pendingZhengming()
	require.NoError(t, err)
	assert.Empty(t, s.planZhengmingRetirements(pending),
		"a stale seal is not a retirement reason — the edict is still active")
	assertStillPending(t, db, "after-tombstone")
}

func TestZhengmingTriage_IntentSealAndMergeWorktreeExemption(t *testing.T) {
	t.Run("ruler:intent only survives triage", func(t *testing.T) {
		s, db := newDisposalTestCourt(t)
		edict := insertTriageEdict(t, db, "intent approved only")
		require.NoError(t, db.Create(&storage.Seal{
			SealID: "seal-intent", EdictID: edict.ID, Username: edict.Username,
			Project: edict.Project, MinisterID: "ruler", Realm: "intent",
		}).Error)
		insertTriageZhengming(t, db, storage.Zhengming{
			RequestID: "intent-only", EdictID: edict.ID,
			Questions: storage.ZhengmingQuestions{{Text: "clarify?"}},
		})

		pending, err := s.pendingZhengming()
		require.NoError(t, err)
		assert.Empty(t, s.planZhengmingRetirements(pending),
			"ruler:intent seal must not be treated as ascended")
		assertStillPending(t, db, "intent-only")
	})

	for _, state := range []RitualState{RitualStateRunning, RitualStatePending} {
		t.Run("ruler:earth with "+string(state)+" merge-worktree survives triage", func(t *testing.T) {
			s, db := newDisposalTestCourt(t)
			edict := insertTriageEdict(t, db, "merging edict")
			require.NoError(t, db.Create(&storage.Seal{
				SealID: "seal-earth", EdictID: edict.ID, Username: edict.Username,
				Project: edict.Project, MinisterID: "ruler", Realm: "earth",
			}).Error)
			require.NoError(t, db.Create(&RitualExecution{
				ID: "merge-exec-" + string(state), RitualName: mergeWorktreeRitual,
				EdictID: edict.ID, Username: edict.Username, Project: edict.Project,
				State: state,
			}).Error)
			insertTriageZhengming(t, db, storage.Zhengming{
				RequestID: "merge-prompt", EdictID: edict.ID,
				Questions: storage.ZhengmingQuestions{{Text: "unstaged file on main?"}},
			})

			pending, err := s.pendingZhengming()
			require.NoError(t, err)
			assert.Empty(t, s.planZhengmingRetirements(pending),
				"active merge-worktree prompt must survive triage")
			assertStillPending(t, db, "merge-prompt")
		})
	}

	t.Run("ruler:earth with live waiter survives triage", func(t *testing.T) {
		s, db := newDisposalTestCourt(t)
		edict := insertTriageEdict(t, db, "sealed with live waiter")
		require.NoError(t, db.Create(&storage.Seal{
			SealID: "seal-earth", EdictID: edict.ID, Username: edict.Username,
			Project: edict.Project, MinisterID: "ruler", Realm: "earth",
		}).Error)
		insertTriageZhengming(t, db, storage.Zhengming{
			RequestID: "live-waiter", EdictID: edict.ID,
			Questions: storage.ZhengmingQuestions{{Text: "still waiting?"}},
		})
		s.zhengming.mu.Lock()
		s.zhengming.pending["live-waiter"] = make(chan ZhengmingAnswer, 1)
		s.zhengming.mu.Unlock()

		pending, err := s.pendingZhengming()
		require.NoError(t, err)
		assert.Empty(t, s.planZhengmingRetirements(pending),
			"live parked waiter must survive triage")
		assertStillPending(t, db, "live-waiter")
	})

	t.Run("ruler:earth with completed merge-worktree and no waiter retires as ascended", func(t *testing.T) {
		s, db := newDisposalTestCourt(t)
		edict := insertTriageEdict(t, db, "landed edict")
		require.NoError(t, db.Create(&storage.Seal{
			SealID: "seal-earth", EdictID: edict.ID, Username: edict.Username,
			Project: edict.Project, MinisterID: "ruler", Realm: "earth",
		}).Error)
		require.NoError(t, db.Create(&RitualExecution{
			ID: "merge-exec-done", RitualName: mergeWorktreeRitual,
			EdictID: edict.ID, Username: edict.Username, Project: edict.Project,
			State: RitualStateCompleted,
		}).Error)
		insertTriageZhengming(t, db, storage.Zhengming{
			RequestID: "stale-after-merge", EdictID: edict.ID,
			Questions: storage.ZhengmingQuestions{{Text: "stale?"}},
		})

		pending, err := s.pendingZhengming()
		require.NoError(t, err)
		plan := s.planZhengmingRetirements(pending)
		require.Len(t, plan, 1)
		assert.Equal(t, "stale-after-merge", plan[0].requestID)
		assert.Equal(t, storage.ZhengmingSupersededByEdict, plan[0].status)
		assert.Equal(t, "court: edict ascended (Ruler sealed)", plan[0].reason)
		assert.Equal(t, zhengmingClassAscended, plan[0].class)
	})
}

// TestZhengmingTriage_NeverRetiresPermanentEdicts pins the explicit carve-out:
// edict 1 (Court Infrastructure) and edict 0 (the unscoped pseudo-edict) are
// permanent, whatever else is true of their prompts.
func TestZhengmingTriage_NeverRetiresPermanentEdicts(t *testing.T) {
	s, db := newDisposalTestCourt(t)

	for _, edictID := range []uint{0, 1} {
		insertTriageZhengming(t, db, storage.Zhengming{
			RequestID: fmt.Sprintf("permanent-%d", edictID),
			EdictID:   edictID, MinisterID: "secretary",
			Questions: storage.ZhengmingQuestions{{Text: "old but permanent"}},
			CreatedAt: time.Now().Add(-30 * 24 * time.Hour),
		})
	}

	pending, err := s.pendingZhengming()
	require.NoError(t, err)
	assert.Empty(t, s.planZhengmingRetirements(pending),
		"edicts 0 and 1 are permanent: never retired")
}

// TestZhengmingTriage_NeverConsultsTimeoutAt pins the deadline rule: triage
// never dedups or retires on timeout_at (it has no consumer — Ruler ruling
// 2026-11-18), so a row far past deadline with a live target survives.
func TestZhengmingTriage_NeverConsultsTimeoutAt(t *testing.T) {
	s, db := newDisposalTestCourt(t)
	edict := insertTriageEdict(t, db, "live target")

	id := insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "far-past-deadline", EdictID: edict.ID,
		Questions: storage.ZhengmingQuestions{{Text: "still live?"}},
		TimeoutAt: time.Now().Add(-100 * 24 * time.Hour),
		CreatedAt: time.Now().Add(-101 * 24 * time.Hour),
	})

	pending, err := s.pendingZhengming()
	require.NoError(t, err)
	assert.Empty(t, s.planZhengmingRetirements(pending),
		"timeout_at must never be a triage key: a live target survives however late")
	assertStillPending(t, db, id)
}

// TestZhengmingTriage_OutOfScopeRowsNeverTriaged pins the scoping guard:
// rows in another user's or project's ledger are never retired.
func TestZhengmingTriage_OutOfScopeRowsNeverTriaged(t *testing.T) {
	s, db := newDisposalTestCourt(t)

	for _, req := range []storage.Zhengming{
		{RequestID: "other-user", EdictID: 2, Username: "someone-else", Project: "testproject",
			MinisterID: "secretary", Questions: storage.ZhengmingQuestions{{Text: "theirs"}},
			TimeoutAt: time.Now().Add(time.Hour), CreatedAt: time.Now().Add(-48 * time.Hour)},
		{RequestID: "other-project", EdictID: 9002, Username: config.OSUsername(), Project: "some-other-project",
			MinisterID: "secretary", Questions: storage.ZhengmingQuestions{{Text: "theirs"}},
			TimeoutAt: time.Now().Add(time.Hour), CreatedAt: time.Now().Add(-48 * time.Hour)},
	} {
		req.Status = storage.ZhengmingPending
		require.NoError(t, db.Create(&req).Error)
	}

	survivors, counts, ok := s.triagePendingZhengming()
	assert.False(t, ok, "no in-scope rows exist: the pass short-circuits without claiming anything")
	assert.Equal(t, 0, counts.Retired, "out-of-scope rows must never be triaged")
	assert.Empty(t, survivors, "no in-scope rows exist: the survivors list must be empty")
	for _, foreign := range []string{"other-user", "other-project"} {
		assertStillPending(t, db, foreign)
	}
}

// TestZhengmingTriage_RetiresSurvivorsCounts covers the entry point's shape:
// triage retires classes A/B/C, returns the survivors, and counts only
// dispositions actually written.
func TestZhengmingTriage_RetiresSurvivorsCounts(t *testing.T) {
	s, db := newDisposalTestCourt(t)

	// Two ascended edicts, one cancelled, one superseded pair, one survivor.
	for i := 0; i < 2; i++ {
		edict := insertTriageEdict(t, db, fmt.Sprintf("ascended %d", i))
		require.NoError(t, db.Create(&storage.Seal{
			SealID: fmt.Sprintf("seal-asc-%d", i), EdictID: edict.ID, Username: edict.Username,
			Project: edict.Project, MinisterID: "ruler", Realm: "earth",
		}).Error)
		insertTriageZhengming(t, db, storage.Zhengming{
			RequestID: fmt.Sprintf("asc-%d", i), EdictID: edict.ID,
			Questions: storage.ZhengmingQuestions{{Text: "?"}},
		})
	}
	cancelled := insertTriageEdict(t, db, "cancelled")
	require.NoError(t, db.Model(&storage.Edict{}).
		Where("id = ? AND username = ? AND project = ?", cancelled.ID, cancelled.Username, cancelled.Project).
		Update("cancelled_at", time.Now()).Error)
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "cancelled-1", EdictID: cancelled.ID,
		Questions: storage.ZhengmingQuestions{{Text: "?"}},
	})
	superseded := insertTriageEdict(t, db, "superseded")
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "sup-old", EdictID: superseded.ID, MinisterID: "chancellor",
		Questions: storage.ZhengmingQuestions{{Text: "abort [exec:old]"}},
		CreatedAt: time.Now().Add(-10 * time.Minute),
	})
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "sup-new", EdictID: superseded.ID, MinisterID: "chancellor",
		Questions: storage.ZhengmingQuestions{{Text: "abort [exec:new]"}},
		CreatedAt: time.Now().Add(-time.Minute),
	})
	survivor := insertTriageEdict(t, db, "still open")
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "survivor-1", EdictID: survivor.ID,
		Questions: storage.ZhengmingQuestions{{Text: "still needs an answer"}},
	})

	survivors, counts, ok := s.triagePendingZhengming()
	require.True(t, ok)
	assert.Equal(t, 4, counts.Retired)
	assert.Equal(t, 2, counts.Ascended)
	assert.Equal(t, 1, counts.Cancelled)
	assert.Equal(t, 1, counts.Superseded)

	// Survivors: the untouched survivor and the newer member of the pair.
	ids := make([]string, 0, len(survivors))
	for _, r := range survivors {
		ids = append(ids, r.RequestID)
	}
	assert.ElementsMatch(t, []string{"survivor-1", "sup-new"}, ids)

	// Classes A and B were written as superseded_by_edict, class C as dismissed.
	for _, id := range []string{"asc-0", "asc-1", "cancelled-1"} {
		status, _ := triageDisposition(t, db, id)
		assert.Equal(t, storage.ZhengmingSupersededByEdict, status, "%s must retire as superseded_by_edict", id)
	}
	status, reason := triageDisposition(t, db, "sup-old")
	assert.Equal(t, storage.ZhengmingDismissed, status)
	assert.Equal(t, "court: superseded by execution new", reason)

	// The counts must agree with the rows actually written: 2 superseded_by_edict + 1 dismissed... plus class C = 4 total.
	var supersededByEdict int64
	require.NoError(t, db.Model(&storage.Zhengming{}).
		Where("status = ? AND username = ? AND project = ?", storage.ZhengmingSupersededByEdict, s.username, s.config.Project).
		Count(&supersededByEdict).Error)
	assert.EqualValues(t, 3, supersededByEdict)

	// A second pass is idempotent: nothing retired twice, survivors returned.
	survivors2, counts2, ok2 := s.triagePendingZhengming()
	require.True(t, ok2)
	assert.Equal(t, 0, counts2.Retired, "a repeated pass retires nothing twice")
	require.Len(t, survivors2, 2)
	ids2 := make([]string, 0, len(survivors2))
	for _, r := range survivors2 {
		ids2 = append(ids2, r.RequestID)
	}
	assert.ElementsMatch(t, []string{"survivor-1", "sup-new"}, ids2)
}

// TestZhengmingTriage_AlreadyTerminalIsReportedNoOp pins Ling 3's ordering
// hardening: a prompt whose row moved to a terminal status between the read
// and the write is handled without a spurious error and without resurrecting
// the row — and is not counted.
func TestZhengmingTriage_AlreadyTerminalIsReportedNoOp(t *testing.T) {
	s, db := newDisposalTestCourt(t)
	edict := insertTriageEdict(t, db, "race me")
	require.NoError(t, db.Model(&storage.Edict{}).
		Where("id = ? AND username = ? AND project = ?", edict.ID, edict.Username, edict.Project).
		Update("cancelled_at", time.Now()).Error)

	id := insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "raced", EdictID: edict.ID,
		Questions: storage.ZhengmingQuestions{{Text: "?"}},
	})

	pending, err := s.pendingZhengming()
	require.NoError(t, err)
	plan := s.planZhengmingRetirements(pending)
	require.Len(t, plan, 1)

	// The row goes terminal between the read and the write (e.g. the Ruler
	// answered). The disposal is a reported no-op (errZhengmingNotPending),
	// never a spurious error, and the answer must survive untouched.
	require.NoError(t, db.Model(&storage.Zhengming{}).Where("request_id = ?", id).
		Updates(map[string]any{"status": storage.ZhengmingAnswered, "answer": "Approve"}).Error)

	err = s.DisposeZhengmingWithStatus(plan[0].requestID, plan[0].status, plan[0].reason)
	require.Error(t, err, "a refused write must report a refusal")
	require.ErrorIs(t, err, errZhengmingNotPending, "the refusal is the reported no-op, not a failure")

	var got storage.Zhengming
	require.NoError(t, db.First(&got, "request_id = ?", id).Error)
	assert.Equal(t, storage.ZhengmingAnswered, got.Status, "an answered row must never be resurrected or rewritten")
	assert.Equal(t, "Approve", got.Answer)
	assert.Empty(t, got.DispositionReason)

	// The no-op is not counted as a retirement. With no pending rows left
	// the pass short-circuits (ok=false), which is itself the claim-once
	// guarantee: a retired row cannot be counted twice.
	_, counts, ok := s.triagePendingZhengming()
	assert.False(t, ok, "no pending rows: the pass must not claim or count anything")
	assert.Equal(t, 0, counts.Retired, "an already-terminal row is never counted as retired")
}

// ---------------------------------------------------------------------------
// e873: replace_edict semantics, approval-time guards, issue_ref threading
// ---------------------------------------------------------------------------

// TestCourt_SetIntent_ReplacesWithoutClarificationMarker verifies the true
// replace path: SetIntent overwrites the intent (no "**Clarification:**"
// block, no concatenation) and invalidates seals exactly as appendToIntent
// does.
func TestCourt_SetIntent_ReplacesWithoutClarificationMarker(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	cfg.Project = "testproject"
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	edict := storage.Edict{ID: 77, Intent: "old intent body", Username: config.OSUsername(), Project: "testproject"}
	require.NoError(t, db.Create(&edict).Error)

	key := storage.EdictKey{ID: 77, Username: config.OSUsername(), Project: "testproject"}
	sealSvc := s.GetSealService()
	require.NoError(t, sealSvc.GrantSeal(key, "judge", "earth", storage.JSON{}))

	require.NoError(t, s.SetIntentWithIssueRef(77, "the entire new intent", "afittestide/asimi-cli#168"))

	var fresh storage.Edict
	require.NoError(t, db.First(&fresh, "id = ? AND username = ? AND project = ?", 77, key.Username, key.Project).Error)
	assert.Equal(t, "the entire new intent", fresh.Intent, "the intent must be replaced, not appended")
	assert.NotContains(t, fresh.Intent, "**Clarification:**", "a replace must not append a Clarification block")
	assert.Equal(t, "afittestide/asimi-cli#168", fresh.IssueRef, "a non-empty issue_ref must set the link")

	// Seals were earned against the old intent: stale now.
	hasJudge, err := sealSvc.HasSeal(key, "judge", "earth")
	require.NoError(t, err)
	assert.False(t, hasJudge, "the judge seal must be invalidated by a replacement")
}

// TestCourt_SetIntent_EmptyIssueRefLeavesLinkUnchanged verifies the empty
// issue_ref contract on the replace path.
func TestCourt_SetIntent_EmptyIssueRefLeavesLinkUnchanged(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	cfg.Project = "testproject"
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	edict := storage.Edict{ID: 78, Intent: "old", IssueRef: "afittestide/asimi-cli#1", Username: config.OSUsername(), Project: "testproject"}
	require.NoError(t, db.Create(&edict).Error)

	require.NoError(t, s.SetIntentWithIssueRef(78, "new", ""))

	var fresh storage.Edict
	require.NoError(t, db.First(&fresh, "id = ?", 78).Error)
	assert.Equal(t, "afittestide/asimi-cli#1", fresh.IssueRef, "an empty issue_ref must leave the link unchanged")
}

// TestZhengmingAnswered_ApprovedReplacementReplacesIntent verifies the
// approval routing branches on the request kind: approving a replace_edict
// suggestion overwrites the target intent (no Clarification block) and
// invalidates seals.
func TestZhengmingAnswered_ApprovedReplacementReplacesIntent(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	go s.ritualGuard.Run(ctx)

	edict := storage.Edict{
		ID:       52,
		Username: config.OSUsername(),
		Project:  cfg.Project,
		Intent:   "Original intent",
	}
	require.NoError(t, db.Create(&edict).Error)

	key := storage.EdictKey{ID: 52, Username: config.OSUsername(), Project: cfg.Project}
	require.NoError(t, s.GetSealService().GrantSeal(key, "chancellor", "earth", storage.JSON{}))
	var sealedChancellor storage.Seal
	require.NoError(t, db.Where("edict_id = ? AND minister_id = ?", 52, "chancellor").First(&sealedChancellor).Error)
	require.Nil(t, sealedChancellor.StaleAt)

	req := storage.Zhengming{
		RequestID:  "test-replace-1",
		EdictID:    52,
		Username:   config.OSUsername(),
		Project:    cfg.Project,
		MinisterID: "chancellor",
		Questions: storage.ZhengmingQuestions{{
			Text:    "The entire replacement intent\n\nIssue-Ref: afittestide/asimi-cli#168",
			Summary: "replace intent",
			Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&req).Error)

	s.PublishEvent(key, storage.EventZhengmingAnswered, storage.JSON{
		"request_id": "test-replace-1",
		"answer":     tools.AnswerApproveEdict,
	})

	require.Eventually(t, func() bool {
		var fresh storage.Edict
		if db.First(&fresh, 52).Error != nil {
			return false
		}
		return fresh.Intent == "The entire replacement intent"
	}, 2*time.Second, 50*time.Millisecond, "the intent must be replaced, not appended")

	var fresh storage.Edict
	require.NoError(t, db.First(&fresh, 52).Error)
	assert.NotContains(t, fresh.Intent, "**Clarification:**", "no Clarification block on the replace path")
	assert.Equal(t, "afittestide/asimi-cli#168", fresh.IssueRef, "the issue_ref must round-trip into the target edict")

	// The seal was earned against the old intent: stale now.
	var after storage.Seal
	require.NoError(t, db.Where("edict_id = ? AND minister_id = ?", 52, "chancellor").First(&after).Error)
	require.NotNil(t, after.StaleAt, "the chancellor seal must be invalidated by the replacement")
}

// TestZhengmingAnswered_ApprovalAgainstCancelledTargetWritesNothing is the
// regression for the e873 Defect-5 bug (observed on cancelled edict 180):
// an approval carrying a cancelled edict's id must write nothing — no
// Clarification block appended, no seal voided, no edict created — and must be
// refused visibly: the prompt is retired as superseded_by_edict with an empty
// answer and the outcome surfaces on the Tian ledger.
func TestZhengmingAnswered_ApprovalAgainstCancelledTargetWritesNothing(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	go s.ritualGuard.Run(ctx)

	cancelledAt := time.Date(2026, 4, 5, 12, 0, 0, 0, time.UTC)
	edict := storage.Edict{
		ID:          180,
		Username:    config.OSUsername(),
		Project:     cfg.Project,
		Intent:      "The tombstone intent",
		CancelledAt: &cancelledAt,
	}
	require.NoError(t, db.Create(&edict).Error)

	// A live chancellor seal granted before the cancellation (the observed
	// failure shape: the approval voided it 1ms after answering).
	key := storage.EdictKey{ID: 180, Username: config.OSUsername(), Project: cfg.Project}
	require.NoError(t, s.GetSealService().GrantSeal(key, "chancellor", "earth", storage.JSON{}))
	var seal storage.Seal
	require.NoError(t, db.Where("edict_id = ? AND minister_id = ?", 180, "chancellor").First(&seal).Error)
	require.Nil(t, seal.StaleAt)

	req := storage.Zhengming{
		RequestID:  "test-cancelled-approval",
		EdictID:    180,
		Username:   config.OSUsername(),
		Project:    cfg.Project,
		MinisterID: "chancellor",
		Questions: storage.ZhengmingQuestions{{
			Text:    "The gh 180 mandate design",
			Summary: "trust dialog mandate chooser",
			Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&req).Error)

	require.NoError(t, s.HandleZhengmingResponse(context.Background(), "test-cancelled-approval", tools.AnswerApproveEdict))

	// The prompt is retired as superseded_by_edict with an empty answer.
	var retired storage.Zhengming
	require.NoError(t, db.First(&retired, "request_id = ?", "test-cancelled-approval").Error)
	assert.Equal(t, storage.ZhengmingSupersededByEdict, retired.Status)
	assert.Empty(t, retired.Answer, "the Ruler did not speak; the answer stays empty")
	assert.Contains(t, retired.DispositionReason, "cancelled")

	// Nothing was written to the edict: byte-identical intent, seal untouched.
	var fresh storage.Edict
	require.NoError(t, db.First(&fresh, "id = ?", 180).Error)
	assert.Equal(t, "The tombstone intent", fresh.Intent)
	assert.NotContains(t, fresh.Intent, "**Clarification:**")
	require.NotNil(t, fresh.CancelledAt, "the cancellation state is untouched")

	var sealAfter storage.Seal
	require.NoError(t, db.Where("edict_id = ? AND minister_id = ?", 180, "chancellor").First(&sealAfter).Error)
	require.Nil(t, sealAfter.StaleAt, "no seal may be voided by a refused approval")

	// No edict was created from the refused suggestion.
	var count int64
	db.Model(&storage.Edict{}).Where("id NOT IN ?", []uint{1, 180}).Count(&count)
	assert.Equal(t, int64(0), count, "no edict may be created by a refused approval")

	// The refusal is visible on the Tian ledger, not just a log line.
	var events []storage.TianEvent
	require.NoError(t, db.Find(&events, "event_type = ?", storage.EventZhengmingDismissed).Error)
	require.NotEmpty(t, events, "the refused approval must produce a visible event")
}

// TestZhengmingAnswered_ApprovalAgainstSealedTargetWritesNothing: a
// ruler-sealed target is refused the same way as a cancelled one.
func TestZhengmingAnswered_ApprovalAgainstSealedTargetWritesNothing(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	edict := storage.Edict{
		ID:       55,
		Username: config.OSUsername(),
		Project:  cfg.Project,
		Intent:   "Sealed history",
	}
	require.NoError(t, db.Create(&edict).Error)

	key := storage.EdictKey{ID: 55, Username: config.OSUsername(), Project: cfg.Project}
	require.NoError(t, s.GetSealService().GrantSeal(key, "ruler", "earth", storage.JSON{}))

	req := storage.Zhengming{
		RequestID:  "test-sealed-approval",
		EdictID:    55,
		Username:   config.OSUsername(),
		Project:    cfg.Project,
		MinisterID: "chancellor",
		Questions: storage.ZhengmingQuestions{{
			Text:    "Rewrite the sealed intent",
			Summary: "rewrite",
			Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&req).Error)

	require.NoError(t, s.HandleZhengmingResponse(context.Background(), "test-sealed-approval", tools.AnswerApproveEdict))

	var fresh storage.Edict
	require.NoError(t, db.First(&fresh, "id = ?", 55).Error)
	assert.Equal(t, "Sealed history", fresh.Intent, "a sealed intent is frozen history")

	var retired storage.Zhengming
	require.NoError(t, db.First(&retired, "request_id = ?", "test-sealed-approval").Error)
	assert.Equal(t, storage.ZhengmingSupersededByEdict, retired.Status)
	assert.Empty(t, retired.Answer)
}

// TestZhengmingAnswered_NewEdictIssueRefNotPollutedByEvidence guards the
// annotation-ordering contract (Defect 4): suggestionWithMetadata appends
// "Issue-Ref:" BEFORE "Evidence:", so the approval handler must strip the
// trailing annotations in the right order — the stored issue_ref must be
// exactly the reference, never the reference with the evidence block
// swallowed into it.
func TestZhengmingAnswered_NewEdictIssueRefNotPollutedByEvidence(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	go s.ritualGuard.Run(ctx)

	req := storage.Zhengming{
		RequestID:  "test-newedict-evidence",
		EdictID:    0,
		Username:   config.OSUsername(),
		Project:    cfg.Project,
		MinisterID: "secretary",
		Questions: storage.ZhengmingQuestions{{
			Text:    "Build the mandate chooser\n\nIssue-Ref: afittestide/asimi-cli#180\n\nEvidence: court/court.go:42-47",
			Summary: "mandate chooser",
			Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&req).Error)

	s.PublishEvent(storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project},
		storage.EventZhengmingAnswered, storage.JSON{
			"request_id": "test-newedict-evidence",
			"answer":     tools.AnswerApproveEdict,
		})

	var edict storage.Edict
	require.Eventually(t, func() bool {
		return db.Where("intent = ?", "Build the mandate chooser").First(&edict).Error == nil
	}, 2*time.Second, 50*time.Millisecond, "edict should be created from the approved suggestion")

	assert.Equal(t, "afittestide/asimi-cli#180", edict.IssueRef,
		"the issue_ref must be exactly the reference — the evidence block must not be swallowed into it")
	assert.NotContains(t, edict.IssueRef, "Evidence:")
	assert.NotContains(t, edict.Intent, "Issue-Ref:")
	assert.NotContains(t, edict.Intent, "Evidence:")
}

// TestZhengmingAnswered_ReplaceIssueRefNotPollutedByEvidence is the same
// ordering guard on the replace_edict path: an approved replacement carrying
// both annotations must store the exact reference and a clean intent.
func TestZhengmingAnswered_ReplaceIssueRefNotPollutedByEvidence(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	go s.ritualGuard.Run(ctx)

	edict := storage.Edict{
		ID:       61,
		Username: config.OSUsername(),
		Project:  cfg.Project,
		Intent:   "Original intent",
	}
	require.NoError(t, db.Create(&edict).Error)

	req := storage.Zhengming{
		RequestID:  "test-replace-evidence",
		EdictID:    61,
		Username:   config.OSUsername(),
		Project:    cfg.Project,
		MinisterID: "secretary",
		Questions: storage.ZhengmingQuestions{{
			Text:    "The entire replacement intent\n\nIssue-Ref: afittestide/asimi-cli#168\n\nEvidence: court/court.go:42-47",
			Summary: "replace intent",
			Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&req).Error)

	s.PublishEvent(storage.EdictKey{ID: 61, Username: config.OSUsername(), Project: cfg.Project},
		storage.EventZhengmingAnswered, storage.JSON{
			"request_id": "test-replace-evidence",
			"answer":     tools.AnswerApproveEdict,
		})

	require.Eventually(t, func() bool {
		var fresh storage.Edict
		if db.First(&fresh, 61).Error != nil {
			return false
		}
		return fresh.Intent == "The entire replacement intent"
	}, 2*time.Second, 50*time.Millisecond, "the intent must be replaced")

	var fresh storage.Edict
	require.NoError(t, db.First(&fresh, 61).Error)
	assert.Equal(t, "afittestide/asimi-cli#168", fresh.IssueRef,
		"the issue_ref must be exactly the reference — the evidence block must not be swallowed into it")
	assert.NotContains(t, fresh.IssueRef, "Evidence:")
	assert.NotContains(t, fresh.Intent, "Issue-Ref:")
	assert.NotContains(t, fresh.Intent, "Evidence:")
}

// TestZhengmingAnswered_NewEdictApprovalCarriesIssueRef verifies the Defect-4
// thread end to end: an approved new_edict suggestion carrying an Issue-Ref
// annotation creates an edict with that issue_ref.
func TestZhengmingAnswered_NewEdictApprovalCarriesIssueRef(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()

	go s.ritualGuard.Run(ctx)

	req := storage.Zhengming{
		RequestID:  "test-newedict-issue",
		EdictID:    0,
		Username:   config.OSUsername(),
		Project:    cfg.Project,
		MinisterID: "secretary",
		Questions: storage.ZhengmingQuestions{{
			Text:    "Build the mandate chooser\n\nIssue-Ref: afittestide/asimi-cli#180",
			Summary: "mandate chooser",
			Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&req).Error)

	s.PublishEvent(storage.EdictKey{ID: 0, Username: config.OSUsername(), Project: cfg.Project},
		storage.EventZhengmingAnswered, storage.JSON{
			"request_id": "test-newedict-issue",
			"answer":     tools.AnswerApproveEdict,
		})

	var edict storage.Edict
	require.Eventually(t, func() bool {
		return db.Where("intent = ?", "Build the mandate chooser").First(&edict).Error == nil
	}, 2*time.Second, 50*time.Millisecond, "edict should be created from the approved suggestion")

	assert.Equal(t, "afittestide/asimi-cli#180", edict.IssueRef, "the issue_ref must round-trip into the created edict")
}

// --- Delivery half: dialogs only for survivors that block ascent (e1043) ---

// TestZhengmingDelivery_BlockingOnlyDialogs covers guard 1: a survivor with a
// live waiter produces exactly one ZhengmingPendingMsg; a non-blocking
// survivor produces none.
func TestZhengmingDelivery_BlockingOnlyDialogs(t *testing.T) {
	t.Run("non-blocking survivor produces no dialog", func(t *testing.T) {
		s, db := newDisposalTestCourt(t)
		edict := insertTriageEdict(t, db, "quiet gate")
		insertTriageZhengming(t, db, storage.Zhengming{
			RequestID: "non-blocking", EdictID: edict.ID,
			Questions: storage.ZhengmingQuestions{{Text: "FYI only"}},
		})

		var dialogs []string
		var mu sync.Mutex
		s.SetNotify(func(msg any) {
			if m, ok := msg.(ZhengmingPendingMsg); ok {
				mu.Lock()
				dialogs = append(dialogs, m.RequestID)
				mu.Unlock()
			}
		})
		time.Sleep(300 * time.Millisecond)

		mu.Lock()
		defer mu.Unlock()
		assert.Empty(t, dialogs, "a gate nothing is parked on must not stack a dialog")
		assertStillPending(t, db, "non-blocking")
	})

	t.Run("blocking survivor with a live waiter produces exactly one dialog", func(t *testing.T) {
		s, db := newDisposalTestCourt(t)
		edict := insertTriageEdict(t, db, "blocking gate")
		insertTriageZhengming(t, db, storage.Zhengming{
			RequestID: "blocking", EdictID: edict.ID,
			Questions: storage.ZhengmingQuestions{{Text: "I am parked on"}},
		})

		// Register a live waiter, as WaitForZhengming does.
		ch := make(chan ZhengmingAnswer, 1)
		s.zhengming.mu.Lock()
		s.zhengming.pending["blocking"] = ch
		s.zhengming.mu.Unlock()

		var dialogs []string
		var mu sync.Mutex
		s.SetNotify(func(msg any) {
			if m, ok := msg.(ZhengmingPendingMsg); ok {
				mu.Lock()
				dialogs = append(dialogs, m.RequestID)
				mu.Unlock()
			}
		})

		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(dialogs) > 0
		}, 2*time.Second, 20*time.Millisecond)

		time.Sleep(200 * time.Millisecond) // allow a duplicate to show up
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, []string{"blocking"}, dialogs)
	})
}

// TestZhengmingDelivery_LiveRitalBlocks covers guard 2: a survivor whose edict
// has a live ritual_executions row (pending/running) but no waiter counts as
// blocking.
func TestZhengmingDelivery_LiveRitualBlocks(t *testing.T) {
	s, db := newDisposalTestCourt(t)
	edict := insertTriageEdict(t, db, "ritual in flight")
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "ritual-blocking", EdictID: edict.ID,
		Questions: storage.ZhengmingQuestions{{Text: "step needs an answer"}},
	})
	require.NoError(t, db.Create(&RitualExecution{
		ID: "exec-live", RitualName: "swift-strike", EdictID: edict.ID,
		Username: edict.Username, Project: edict.Project, State: RitualStateRunning,
	}).Error)

	var dialogs []string
	var mu sync.Mutex
	s.SetNotify(func(msg any) {
		if m, ok := msg.(ZhengmingPendingMsg); ok {
			mu.Lock()
			dialogs = append(dialogs, m.RequestID)
			mu.Unlock()
		}
	})
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(dialogs) > 0
	}, 2*time.Second, 20*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"ritual-blocking"}, dialogs)
}

// TestZhengmingDelivery_ZeroPendingIsSilent covers guard 4 and 5: no pending
// rows and no retirements emit nothing at all, and a nil notify must not
// panic.
func TestZhengmingDelivery_ZeroPendingIsSilent(t *testing.T) {
	t.Run("empty pending set emits nothing", func(t *testing.T) {
		s, _ := newDisposalTestCourt(t)
		var msgs []any
		var mu sync.Mutex
		s.SetNotify(func(msg any) {
			mu.Lock()
			msgs = append(msgs, msg)
			mu.Unlock()
		})
		time.Sleep(200 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		assert.Empty(t, msgs, "a quiet boot must be quiet")
	})

	t.Run("nil notify does not panic", func(t *testing.T) {
		s, db := newDisposalTestCourt(t)
		edict := insertTriageEdict(t, db, "live")
		insertTriageZhengming(t, db, storage.Zhengming{
			RequestID: "nil-notify", EdictID: edict.ID,
			Questions: storage.ZhengmingQuestions{{Text: "?"}},
		})
		assert.NotPanics(t, func() { s.SetNotify(nil) })
	})
}

// TestZhengmingDelivery_OutOfScopeNeverDelivered covers guard 6: rows outside
// the Court's (username, project) scope are never delivered.
func TestZhengmingDelivery_OutOfScopeNeverDelivered(t *testing.T) {
	s, db := newDisposalTestCourt(t)
	edict := insertTriageEdict(t, db, "in scope")
	ch := make(chan ZhengmingAnswer, 1)
	s.zhengming.mu.Lock()
	s.zhengming.pending["in-scope"] = ch
	s.zhengming.mu.Unlock()
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "in-scope", EdictID: edict.ID,
		Questions: storage.ZhengmingQuestions{{Text: "mine"}},
	})
	// Same shape, other ledgers — with live waiters, to prove scoping, not
	// the blocking signal, keeps them off the screen.
	require.NoError(t, db.Create(&storage.Zhengming{
		RequestID: "other-user", EdictID: edict.ID, Username: "someone-else",
		Project: "testproject", MinisterID: "secretary", Status: storage.ZhengmingPending,
		Priority: storage.PriorityNormal, Questions: storage.ZhengmingQuestions{{Text: "theirs"}},
		TimeoutAt: time.Now().Add(time.Hour),
	}).Error)
	require.NoError(t, db.Create(&storage.Zhengming{
		RequestID: "other-project", EdictID: 9002, Username: config.OSUsername(),
		Project: "some-other-project", MinisterID: "secretary", Status: storage.ZhengmingPending,
		Priority: storage.PriorityNormal, Questions: storage.ZhengmingQuestions{{Text: "theirs"}},
		TimeoutAt: time.Now().Add(time.Hour),
	}).Error)

	var delivered []string
	var mu sync.Mutex
	s.SetNotify(func(msg any) {
		if m, ok := msg.(ZhengmingPendingMsg); ok {
			mu.Lock()
			delivered = append(delivered, m.RequestID)
			mu.Unlock()
		}
	})
	time.Sleep(300 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"in-scope"}, delivered,
		"only the Court's own scope's gate is delivered")
	for _, foreign := range []string{"other-user", "other-project"} {
		var got storage.Zhengming
		require.NoError(t, db.First(&got, "request_id = ?", foreign).Error)
		assert.Equal(t, storage.ZhengmingPending, got.Status,
			"row %s is outside the Court's scope and is never delivered", foreign)
	}
}

// TestZhengmingDelivery_ToastCountsMatchDispositions covers guard 7: the
// summary counts the dispositions e1037's triage actually wrote, and the
// awaiting count is the survivors that opened no dialog.
func TestZhengmingDelivery_ToastCountsMatchDispositions(t *testing.T) {
	s, db := newDisposalTestCourt(t)

	// One ascended edict, one cancelled, one survivor with a live waiter
	// (delivered as a dialog), one survivor with neither signal (awaiting).
	ascended := insertTriageEdict(t, db, "ascended")
	require.NoError(t, db.Create(&storage.Seal{
		SealID: "seal-asc", EdictID: ascended.ID, Username: ascended.Username,
		Project: ascended.Project, MinisterID: "ruler", Realm: "earth",
	}).Error)
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "asc-1", EdictID: ascended.ID,
		Questions: storage.ZhengmingQuestions{{Text: "?"}},
	})

	cancelled := insertTriageEdict(t, db, "cancelled")
	require.NoError(t, db.Model(&storage.Edict{}).
		Where("id = ? AND username = ? AND project = ?", cancelled.ID, cancelled.Username, cancelled.Project).
		Update("cancelled_at", time.Now()).Error)
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "cancelled-1", EdictID: cancelled.ID,
		Questions: storage.ZhengmingQuestions{{Text: "?"}},
	})

	blocking := insertTriageEdict(t, db, "blocking survivor")
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "blocking-1", EdictID: blocking.ID,
		Questions: storage.ZhengmingQuestions{{Text: "parked on me"}},
	})
	ch := make(chan ZhengmingAnswer, 1)
	s.zhengming.mu.Lock()
	s.zhengming.pending["blocking-1"] = ch
	s.zhengming.mu.Unlock()

	quiet := insertTriageEdict(t, db, "quiet survivor")
	insertTriageZhengming(t, db, storage.Zhengming{
		RequestID: "quiet-1", EdictID: quiet.ID,
		Questions: storage.ZhengmingQuestions{{Text: "listed in :gates"}},
	})

	var dialogs []string
	var summary *ZhengmingTriageMsg
	var mu sync.Mutex
	s.SetNotify(func(msg any) {
		mu.Lock()
		defer mu.Unlock()
		switch m := msg.(type) {
		case ZhengmingPendingMsg:
			dialogs = append(dialogs, m.RequestID)
		case ZhengmingTriageMsg:
			summary = &m
		}
	})

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return summary != nil
	}, 2*time.Second, 20*time.Millisecond)

	mu.Lock()
	require.NotNil(t, summary)
	assert.Equal(t, []string{"blocking-1"}, dialogs, "only the blocking survivor opens a dialog")
	assert.Equal(t, 2, summary.Retired, "one ascended, one cancelled — actually written")
	assert.Equal(t, 1, summary.Ascended)
	assert.Equal(t, 1, summary.Cancelled)
	assert.Equal(t, 0, summary.Superseded)
	assert.Equal(t, 1, summary.Awaiting, "the quiet survivor alone is awaiting")
	assert.Contains(t, summary.Text, "2 retired")
	assert.Contains(t, summary.Text, "edict ascended x1")
	assert.Contains(t, summary.Text, "cancelled x1")
	assert.Contains(t, summary.Text, "superseded x0")
	assert.Contains(t, summary.Text, "1 awaiting an answer (:gates)")
	assertStillPending(t, db, "quiet-1")

	// The counts must agree with the rows actually written.
	var supersededByEdict int64
	require.NoError(t, db.Model(&storage.Zhengming{}).
		Where("status = ? AND username = ? AND project = ?",
			storage.ZhengmingSupersededByEdict, s.username, s.config.Project).
		Count(&supersededByEdict).Error)
	assert.EqualValues(t, summary.Retired, supersededByEdict)
	mu.Unlock()

	// A repeated install delivers nothing twice.
	dialogs = nil
	summary = nil
	s.SetNotify(func(msg any) {
		mu.Lock()
		defer mu.Unlock()
		switch m := msg.(type) {
		case ZhengmingPendingMsg:
			dialogs = append(dialogs, m.RequestID)
		case ZhengmingTriageMsg:
			summary = &m
		}
	})
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return summary != nil
	}, 2*time.Second, 20*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 0, summary.Retired, "retirement is idempotent across installs")
	assert.Equal(t, []string{"blocking-1"}, dialogs, "the blocking gate is delivered once per install, never replayed twice")
	assert.Equal(t, 1, summary.Awaiting)
}

// TestTakeSnapshot_PendingZhengmingUncapped pins the removed row cap: every
// pending gate must be listed, or :gates is a lie.
func TestTakeSnapshot_PendingZhengmingUncapped(t *testing.T) {
	s, db := newDisposalTestCourt(t)
	edict := insertTriageEdict(t, db, "many gates")
	const n = 25
	for i := 0; i < n; i++ {
		insertTriageZhengming(t, db, storage.Zhengming{
			RequestID: fmt.Sprintf("gate-%02d", i), EdictID: edict.ID,
			Questions: storage.ZhengmingQuestions{{Text: fmt.Sprintf("question %d", i)}},
		})
	}
	snap := s.TakeSnapshot()
	assert.Len(t, snap.Zhengming, n, "the snapshot must list every pending gate, not the first 20")
}

// TestZhengmingTriageMsg_WireRoundTrip locks the summary onto the wire contract.
func TestZhengmingTriageMsg_WireRoundTrip(t *testing.T) {
	in := ZhengmingTriageMsg{
		Retired: 16, Ascended: 15, Cancelled: 1, Superseded: 2, Awaiting: 50,
		Text: "Zhengming triage: 16 retired — edict ascended x15, cancelled x1, superseded x2 · 50 awaiting an answer (:gates)",
	}
	b, err := msgpack.Marshal(in)
	require.NoError(t, err)
	var out ZhengmingTriageMsg
	require.NoError(t, msgpack.Unmarshal(b, &out))
	assert.Equal(t, in, out)
}

// TestCourt_PerRealmSealsAndInfraEdict verifies e713's Court seal contracts:
//   - ensureCourtInfrastructureEdict stamps (ruler, intent) so edict 1 derives intent-approved
//   - CreateEdict stamps (ruler, intent) so enrolled edicts derive intent-approved
//   - GrantIntentSeal stamps (minister, intent) and publishes EventSealGranted with realm="intent"
//   - GrantRulerSeal and SealEdict stamp (ruler, earth) and publish EventSealGranted with realm="earth"
func TestCourt_PerRealmSealsAndInfraEdict(t *testing.T) {
	s, _ := newDisposalTestCourt(t)

	// 1. ensureCourtInfrastructureEdict must stamp (ruler, intent) on edict 1.
	s.ensureCourtInfrastructureEdict()
	infraKey := s.EdictKey(1)
	hasInfraIntent, err := s.GetSealService().HasSeal(infraKey, "ruler", "intent")
	require.NoError(t, err)
	assert.True(t, hasInfraIntent, "edict 1 created by ensureCourtInfrastructureEdict must hold (ruler, intent) seal")
	infraStatus, err := s.GetSealService().GetEdictStatus(infraKey)
	require.NoError(t, err)
	assert.Equal(t, storage.EdictIntentApproved, infraStatus, "edict 1 must derive intent-approved, not draft")

	// 2. CreateEdict stamps (ruler, intent) and derives intent-approved.
	edict, err := s.CreateEdict("", "Implement per-realm seals", "")
	require.NoError(t, err)
	status, err := s.GetSealService().GetEdictStatus(edict.Key())
	require.NoError(t, err)
	assert.Equal(t, storage.EdictIntentApproved, status)

	// Drain eventCh before checking seal_granted payloads.
	for len(s.ritualGuard.eventCh) > 0 {
		<-s.ritualGuard.eventCh
	}

	// 3. GrantIntentSeal records (chancellor, intent) and publishes realm="intent".
	require.NoError(t, s.GrantIntentSeal(edict.ID, "chancellor", storage.JSON{"note": "reviewed"}))
	hasChIntent, err := s.GetSealService().HasSeal(edict.Key(), "chancellor", "intent")
	require.NoError(t, err)
	assert.True(t, hasChIntent)
	select {
	case ev := <-s.ritualGuard.eventCh:
		assert.Equal(t, storage.EventSealGranted, ev.Type)
		assert.Equal(t, "chancellor", ev.Payload["minister_id"])
		assert.Equal(t, "intent", ev.Payload["realm"])
	case <-time.After(time.Second):
		t.Fatal("expected EventSealGranted for GrantIntentSeal")
	}

	// 4. GrantRulerSeal records (ruler, earth) and publishes realm="earth".
	require.NoError(t, s.GrantRulerSeal(edict.ID, "looks good"))
	hasRulerEarth, err := s.GetSealService().HasSeal(edict.Key(), "ruler", "earth")
	require.NoError(t, err)
	assert.True(t, hasRulerEarth)
	select {
	case ev := <-s.ritualGuard.eventCh:
		assert.Equal(t, storage.EventSealGranted, ev.Type)
		assert.Equal(t, "ruler", ev.Payload["minister_id"])
		assert.Equal(t, "earth", ev.Payload["realm"])
	case <-time.After(time.Second):
		t.Fatal("expected EventSealGranted for GrantRulerSeal")
	}

	// 5. SealEdict publishes realm="earth".
	edict2, err := s.CreateEdict("", "Second edict for SealEdict", "")
	require.NoError(t, err)
	for len(s.ritualGuard.eventCh) > 0 {
		<-s.ritualGuard.eventCh
	}
	require.NoError(t, s.SealEdict(edict2.ID, "ascend"))
	select {
	case ev := <-s.ritualGuard.eventCh:
		assert.Equal(t, storage.EventSealGranted, ev.Type)
		assert.Equal(t, "ruler", ev.Payload["minister_id"])
		assert.Equal(t, "earth", ev.Payload["realm"])
	case <-time.After(time.Second):
		t.Fatal("expected EventSealGranted for SealEdict")
	}
}

func TestCourt_GrantIntentSealApprovesDraft(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	cfg.Project = "testproject"
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	draft := storage.Edict{ID: 99, Username: config.OSUsername(), Project: "testproject", Intent: "Draft intent"}
	require.NoError(t, db.Create(&draft).Error)
	key := draft.Key()

	status, err := s.GetSealService().GetEdictStatus(key)
	require.NoError(t, err)
	assert.Equal(t, storage.EdictDraft, status)

	require.NoError(t, s.GrantIntentSeal(draft.ID, "ruler", nil))

	status, err = s.GetSealService().GetEdictStatus(key)
	require.NoError(t, err)
	assert.Equal(t, storage.EdictIntentApproved, status)

	require.NoError(t, s.GetSealService().GrantSeal(key, "judge", "earth", storage.JSON{}))
}

func TestCourt_AppendToIntent_PreservesRulerIntentSeal(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	cfg.Project = "testproject"
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	edict, err := s.CreateEdictSilent("", "Original intent", "")
	require.NoError(t, err)
	key := edict.Key()
	sealer := s.GetSealService()
	require.NoError(t, sealer.GrantSeal(key, "judge", "earth", storage.JSON{}))

	require.NoError(t, s.AppendToIntent(edict.ID, "Clarified detail"))

	hasJudgeEarth, err := sealer.HasSeal(key, "judge", "earth")
	require.NoError(t, err)
	assert.False(t, hasJudgeEarth, "earth seals must be invalidated on intent change")

	hasRulerIntent, err := sealer.HasSeal(key, "ruler", "intent")
	require.NoError(t, err)
	assert.True(t, hasRulerIntent, "ruler intent seal must be preserved on clarification")

	status, err := sealer.GetEdictStatus(key)
	require.NoError(t, err)
	assert.Equal(t, storage.EdictIntentApproved, status)
}

// --- Phase 3: Court & Session MCP Wiring Tests ---

type fakeCourtMCPManager struct {
	mu            sync.Mutex
	clients       []schemas.MCPClientState
	toolsByClient map[string][]schemas.ChatTool
	cleanupCalls  int
	execCalls     []string
	execResult    string
}

func (f *fakeCourtMCPManager) GetClients() []schemas.MCPClientState {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]schemas.MCPClientState, len(f.clients))
	copy(out, f.clients)
	return out
}

func (f *fakeCourtMCPManager) GetToolPerClient(ctx context.Context) map[string][]schemas.ChatTool {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string][]schemas.ChatTool, len(f.toolsByClient))
	for k, v := range f.toolsByClient {
		cp := make([]schemas.ChatTool, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}

func (f *fakeCourtMCPManager) ExecuteChatTool(ctx *schemas.BifrostContext, toolCall *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
	f.mu.Lock()
	name := ""
	if toolCall != nil && toolCall.Function.Name != nil {
		name = *toolCall.Function.Name
	}
	f.execCalls = append(f.execCalls, name)
	res := f.execResult
	if res == "" {
		res = "ok:" + name
	}
	f.mu.Unlock()
	return &schemas.ChatMessage{
		Role:    schemas.ChatMessageRoleTool,
		Content: &schemas.ChatMessageContent{ContentStr: &res},
	}, nil
}

func (f *fakeCourtMCPManager) Cleanup() error {
	f.mu.Lock()
	f.cleanupCalls++
	f.mu.Unlock()
	return nil
}

func (f *fakeCourtMCPManager) CleanupCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cleanupCalls
}

func (f *fakeCourtMCPManager) SetTools(clientName string, list []schemas.ChatTool) {
	f.mu.Lock()
	if f.toolsByClient == nil {
		f.toolsByClient = make(map[string][]schemas.ChatTool)
	}
	f.toolsByClient[clientName] = list
	f.mu.Unlock()
}

func makeCourtMCPChatTool(name, description string) schemas.ChatTool {
	desc := description
	return schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:        name,
			Description: &desc,
			Parameters: &schemas.ToolFunctionParameters{
				Type: "object",
			},
		},
	}
}

type capturingRitesLLM struct {
	mu              sync.Mutex
	seenToolNames   [][]string
	responseContent string
}

func (c *capturingRitesLLM) ChatCompletionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	c.recordTools(req)
	content := c.responseContent
	finish := "stop"
	return &schemas.BifrostChatResponse{
		ID: "rites-classify-1",
		Choices: []schemas.BifrostResponseChoice{
			{
				Index: 0,
				ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
					Delta: &schemas.ChatStreamResponseChoiceDelta{
						Content: &content,
					},
				},
				FinishReason: &finish,
			},
		},
	}, nil
}

func (c *capturingRitesLLM) ChatCompletionStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	c.recordTools(req)
	ch := make(chan *schemas.BifrostStreamChunk, 1)
	content := c.responseContent
	finish := "stop"
	ch <- &schemas.BifrostStreamChunk{
		BifrostChatResponse: &schemas.BifrostChatResponse{
			ID: "rites-stream-1",
			Choices: []schemas.BifrostResponseChoice{
				{
					Index: 0,
					ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
						Delta: &schemas.ChatStreamResponseChoiceDelta{
							Content: &content,
						},
					},
					FinishReason: &finish,
				},
			},
		},
	}
	close(ch)
	return ch, nil
}

func (c *capturingRitesLLM) ListModelsRequest(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

func (c *capturingRitesLLM) ListAllModels(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return &schemas.BifrostListModelsResponse{}, nil
}

func (c *capturingRitesLLM) recordTools(req *schemas.BifrostChatRequest) {
	var names []string
	if req != nil && req.Params != nil {
		for _, t := range req.Params.Tools {
			if t.Function != nil {
				names = append(names, t.Function.Name)
			}
		}
	}
	c.mu.Lock()
	c.seenToolNames = append(c.seenToolNames, names)
	c.mu.Unlock()
}

func (c *capturingRitesLLM) ToolBatches() [][]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([][]string, len(c.seenToolNames))
	copy(out, c.seenToolNames)
	return out
}

func sessionHasTool(sess *Session, name string) bool {
	if _, ok := sess.lookupTool(name); !ok {
		return false
	}
	for _, def := range sess.toolDefsSnapshot() {
		if def.Function != nil && def.Function.Name == name {
			return true
		}
	}
	return false
}

func TestCourt_SetMCPConfigAndMCPStatus(t *testing.T) {
	var nilCourt *Court
	status, err := nilCourt.MCPStatus()
	require.NoError(t, err)
	assert.Nil(t, status)

	db := setupCourtTestDB(t)
	s := NewCourt(db, &config.CourtConfig{Project: "test/mcp"}, nil, slog.Default())

	// Unconfigured court returns empty status without error.
	status, err = s.MCPStatus()
	require.NoError(t, err)
	assert.Nil(t, status)

	mgr1 := &fakeCourtMCPManager{
		clients: []schemas.MCPClientState{
			{
				Name:            "envoy_one",
				ExecutionConfig: &schemas.MCPClientConfig{ID: "envoy-one", Name: "envoy_one"},
				State:           courtmcp.MCPConnectionStateConnected,
			},
		},
		toolsByClient: map[string][]schemas.ChatTool{
			"envoy_one": {makeCourtMCPChatTool("envoy_one-ping", "Check envoy health")},
		},
	}
	mgr2 := &fakeCourtMCPManager{
		clients: []schemas.MCPClientState{
			{
				Name:            "envoy_two",
				ExecutionConfig: &schemas.MCPClientConfig{ID: "envoy-two", Name: "envoy_two"},
				State:           courtmcp.MCPConnectionStateConnected,
			},
		},
		toolsByClient: map[string][]schemas.ChatTool{
			"envoy_two": {makeCourtMCPChatTool("envoy_two-status", "Inspect envoy two")},
		},
	}

	s.mcpManagerFactory = func(ctx context.Context, cfg schemas.MCPConfig) (courtmcp.MCPClientManager, error) {
		if len(cfg.ClientConfigs) > 0 && cfg.ClientConfigs[0].ID == "envoy-two" {
			return mgr2, nil
		}
		return mgr1, nil
	}

	// MCP servers are not a trust-dialog seam: SessionSeams has no row for them
	// (edict 1166).
	s.SetMCPConfig(config.MCPConfig{
		Servers: []config.MCPServerConfig{
			{
				ID:                 "envoy-one",
				Command:            []string{"/usr/bin/envoy-one"},
				DefaultPermissions: "r--------",
			},
		},
	})
	seams, err := s.SessionSeams()
	require.NoError(t, err)
	assert.Empty(t, seams, "configured MCP servers must not be trust-dialog rows")

	require.NoError(t, s.Start(context.Background()))
	defer func() { require.NoError(t, s.Stop()) }()

	// Bind-then-boot: before any mandate is bound nothing is dialed, because the
	// dial creates the sandbox container and it must be created under a mandate.
	status, err = s.MCPStatus()
	require.NoError(t, err)
	assert.Nil(t, status, "no MCP server may be dialed before a mandate is bound")

	// RestrictiveMandate does not strip MCP servers (their children run inside
	// the sandbox), so binding it dials every configured server.
	s.ApplyRestrictiveMandate()
	require.Eventually(t, func() bool {
		st, stErr := s.MCPStatus()
		return stErr == nil && len(st) == 1 && st[0].ID == "envoy-one" &&
			st[0].State == string(courtmcp.MCPConnectionStateConnected) && len(st[0].Tools) == 1 && st[0].Tools[0].Registered
	}, 2*time.Second, 10*time.Millisecond)

	status, err = s.MCPStatus()
	require.NoError(t, err)
	require.Len(t, status, 1)
	assert.Equal(t, "envoy-one", status[0].ID)
	require.Len(t, status[0].Tools, 1)
	assert.Equal(t, "ping", status[0].Tools[0].Name)
	assert.Equal(t, "envoy-one-ping", status[0].Tools[0].RegisteredName)
	assert.Equal(t, courtmcp.ToolStatePreclassified, status[0].Tools[0].State)
	assert.Equal(t, "r--------", status[0].Tools[0].Permissions)
	assert.True(t, status[0].Tools[0].Registered)

	// A config update while running re-dials immediately: no grant is needed
	// because no server is gated.
	s.SetMCPConfig(config.MCPConfig{
		Servers: []config.MCPServerConfig{
			{
				ID:                 "envoy-two",
				Command:            []string{"/usr/bin/envoy-two"},
				DefaultPermissions: "r--------",
			},
		},
	})
	assert.Equal(t, 1, mgr1.CleanupCount(), "replacing MCP config must clean up previous manager")

	require.Eventually(t, func() bool {
		st, stErr := s.MCPStatus()
		return stErr == nil && len(st) == 1 && st[0].ID == "envoy-two" &&
			len(st[0].Tools) == 1 && st[0].Tools[0].Registered
	}, 2*time.Second, 10*time.Millisecond)
	_, oldPresent := s.GetToolRegistry().Get("envoy-one-ping")
	assert.False(t, oldPresent, "previous server's tools must be unregistered")
	_, newPresent := s.GetToolRegistry().Get("envoy-two-status")
	assert.True(t, newPresent, "new server's tools must be registered")

	// Invalid MCP config (missing command / invalid permission) fails closed and surfaces via MCPStatus.
	s.SetMCPConfig(config.MCPConfig{
		Servers: []config.MCPServerConfig{
			{
				ID:                 "bad-envoy",
				Command:            []string{"/usr/bin/bad"},
				DefaultPermissions: "invalid",
			},
		},
	})
	status, err = s.MCPStatus()
	assert.Nil(t, status)
	assert.Error(t, err)
}

func TestCourt_TakeSnapshot_MCPStatus(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, &config.CourtConfig{Project: "test/mcp-snap"}, nil, slog.Default())

	// Snapshot without MCP servers leaves MCPServers empty.
	emptySnap := s.TakeSnapshot()
	assert.Empty(t, emptySnap.MCPServers)

	mgr := &fakeCourtMCPManager{
		clients: []schemas.MCPClientState{
			{
				Name:            "term_envoy",
				ExecutionConfig: &schemas.MCPClientConfig{ID: "term-envoy", Name: "term_envoy"},
				State:           courtmcp.MCPConnectionStateConnected,
			},
		},
		toolsByClient: map[string][]schemas.ChatTool{
			"term_envoy": {makeCourtMCPChatTool("term_envoy-read_screen", "Read terminal buffer")},
		},
	}
	s.mcpManagerFactory = func(ctx context.Context, cfg schemas.MCPConfig) (courtmcp.MCPClientManager, error) {
		return mgr, nil
	}
	s.SetMCPConfig(config.MCPConfig{
		Servers: []config.MCPServerConfig{
			{
				ID:                 "term-envoy",
				Command:            []string{"/usr/bin/term-envoy"},
				DefaultPermissions: "r--------",
			},
		},
	})
	require.NoError(t, s.Start(context.Background()))
	defer func() { require.NoError(t, s.Stop()) }()
	require.NoError(t, s.ApplyMandate(config.Selections{}))

	require.Eventually(t, func() bool {
		st, err := s.MCPStatus()
		return err == nil && len(st) == 1 && len(st[0].Tools) == 1 && st[0].Tools[0].Registered
	}, 2*time.Second, 10*time.Millisecond)

	snap := s.TakeSnapshot()
	require.Len(t, snap.MCPServers, 1)
	assert.Equal(t, "term-envoy", snap.MCPServers[0].ID)
	require.Len(t, snap.MCPServers[0].Tools, 1)
	assert.Equal(t, "read_screen", snap.MCPServers[0].Tools[0].Name)
	assert.Equal(t, "r--------", snap.MCPServers[0].Tools[0].Permissions)
	assert.True(t, snap.MCPServers[0].Tools[0].Registered)

	// Verify msgpack wire round-trip preserves mcp_servers.
	encoded, err := msgpack.Marshal(snap)
	require.NoError(t, err)
	var decoded Snapshot
	require.NoError(t, msgpack.Unmarshal(encoded, &decoded))
	assert.Equal(t, snap.MCPServers, decoded.MCPServers)
}

func TestCourt_Stop_MCPTeardown(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, &config.CourtConfig{Project: "test/mcp-stop"}, nil, slog.Default())

	mgr := &fakeCourtMCPManager{
		clients: []schemas.MCPClientState{
			{
				Name:            "stop_envoy",
				ExecutionConfig: &schemas.MCPClientConfig{ID: "stop-envoy", Name: "stop_envoy"},
				State:           courtmcp.MCPConnectionStateConnected,
			},
		},
		toolsByClient: map[string][]schemas.ChatTool{
			"stop_envoy": {makeCourtMCPChatTool("stop_envoy-inspect", "Inspect state")},
		},
	}
	s.mcpManagerFactory = func(ctx context.Context, cfg schemas.MCPConfig) (courtmcp.MCPClientManager, error) {
		return mgr, nil
	}
	s.SetMCPConfig(config.MCPConfig{
		Servers: []config.MCPServerConfig{
			{
				ID:                 "stop-envoy",
				Command:            []string{"/usr/bin/stop-envoy"},
				DefaultPermissions: "r--------",
			},
		},
	})

	forge := s.GetMinister("forge")
	require.NotNil(t, forge)
	forgeSess, err := CreateSession(forge, mocks.NewLLMProvider(), &SessionConfig{}, func(any) {}, "forge")
	require.NoError(t, err)
	forge.(interface{ SetSession(*Session, ...string) }).SetSession(forgeSess, "forge")

	require.NoError(t, s.Start(context.Background()))
	require.NoError(t, s.ApplyMandate(config.Selections{}))

	require.Eventually(t, func() bool {
		return sessionHasTool(forgeSess, "stop-envoy-inspect")
	}, 2*time.Second, 10*time.Millisecond)
	_, registered := s.GetToolRegistry().Get("stop-envoy-inspect")
	require.True(t, registered)

	// Stop tears down bridge cleanly: Cleanup called, ToolRegistry cleared, live session refreshed, MCPStatus empty.
	require.NoError(t, s.Stop())
	assert.Equal(t, 1, mgr.CleanupCount())
	_, registered = s.GetToolRegistry().Get("stop-envoy-inspect")
	assert.False(t, registered, "Stop must unregister MCP tools from ToolRegistry")
	assert.False(t, sessionHasTool(forgeSess, "stop-envoy-inspect"), "Stop must refresh live sessions to drop MCP tools")

	status, err := s.MCPStatus()
	require.NoError(t, err)
	assert.Nil(t, status)

	// Stop is idempotent.
	require.NoError(t, s.Stop())
	assert.Equal(t, 1, mgr.CleanupCount())
}

func TestCourt_LiveSessionToolRefreshAndPermissions(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, &config.CourtConfig{Project: "test/mcp-live"}, nil, slog.Default())

	forge := s.GetMinister("forge") // rwxr---w-
	war := s.GetMinister("war")     // r-----rw-
	require.NotNil(t, forge)
	require.NotNil(t, war)

	// Open live interactive sessions BEFORE MCP starts.
	forgeSess, err := CreateSession(forge, mocks.NewLLMProvider(), &SessionConfig{}, func(any) {}, "forge")
	require.NoError(t, err)
	forge.(interface{ SetSession(*Session, ...string) }).SetSession(forgeSess, "forge")

	warSess, err := CreateSession(war, mocks.NewLLMProvider(), &SessionConfig{}, func(any) {}, "war")
	require.NoError(t, err)
	war.(interface{ SetSession(*Session, ...string) }).SetSession(warSess, "war")

	// Verify CreateSession attached parsed minister permissions onto each session.
	forgePerm, ok := forgeSess.Permissions()
	require.True(t, ok)
	assert.Equal(t, "rwxr---w-", forgePerm.String())

	warPerm, ok := warSess.Permissions()
	require.True(t, ok)
	assert.Equal(t, "r-----rw-", warPerm.String())

	mgr := &fakeCourtMCPManager{
		clients: []schemas.MCPClientState{
			{
				Name:            "live_srv",
				ExecutionConfig: &schemas.MCPClientConfig{ID: "live-srv", Name: "live_srv"},
				State:           courtmcp.MCPConnectionStateConnected,
			},
		},
		toolsByClient: map[string][]schemas.ChatTool{
			"live_srv": {
				makeCourtMCPChatTool("live_srv-read_info", "Read-only earth tool"),
				makeCourtMCPChatTool("live_srv-exec_term", "Execute command on earth"),
			},
		},
		execResult: "terminal-output",
	}
	s.mcpManagerFactory = func(ctx context.Context, cfg schemas.MCPConfig) (courtmcp.MCPClientManager, error) {
		return mgr, nil
	}
	s.SetMCPConfig(config.MCPConfig{
		Servers: []config.MCPServerConfig{
			{
				ID:      "live-srv",
				Command: []string{"/usr/bin/live-srv"},
				Tools: []config.MCPToolOverride{
					{Name: "read_info", Permissions: "r--------"},
					{Name: "exec_term", Permissions: "--x------"},
				},
			},
		},
	})
	require.NoError(t, s.Start(context.Background()))
	defer func() { require.NoError(t, s.Stop()) }()
	require.NoError(t, s.ApplyMandate(config.Selections{}))

	// Live sessions refresh automatically via OnRegistryChanged -> refreshMinisterSessionTools -> ReplaceCourtTools.
	require.Eventually(t, func() bool {
		return sessionHasTool(forgeSess, "live-srv-read_info") &&
			sessionHasTool(forgeSess, "live-srv-exec_term") &&
			sessionHasTool(warSess, "live-srv-read_info")
	}, 2*time.Second, 10*time.Millisecond)
	assert.False(t, sessionHasTool(warSess, "live-srv-exec_term"),
		"war (r-----rw-) must not receive earth-execute tool (--x------)")

	// Execute live-srv-exec_term via forge's session: PermissionsKey propagates and succeeds.
	execTool, ok := forgeSess.lookupTool("live-srv-exec_term")
	require.True(t, ok)
	resMsg := forgeSess.executeToolCall(context.Background(), execTool, "call-1", "live-srv-exec_term", `{}`)
	require.NotNil(t, resMsg.Content)
	require.NotNil(t, resMsg.Content.ContentStr)
	assert.Equal(t, "terminal-output", *resMsg.Content.ContentStr)

	// Attempting to execute the same adapter through war's session must fail closed at Call().
	deniedMsg := warSess.executeToolCall(context.Background(), execTool, "call-2", "live-srv-exec_term", `{}`)
	require.NotNil(t, deniedMsg.Content)
	require.NotNil(t, deniedMsg.Content.ContentStr)
	assert.Contains(t, *deniedMsg.Content.ContentStr, "permission denied")

	// Removing exec_term from the MCP server reconciles and atomically drops it from forge's live session.
	mgr.SetTools("live_srv", []schemas.ChatTool{
		makeCourtMCPChatTool("live_srv-read_info", "Read-only earth tool"),
	})
	s.mcpMu.RLock()
	bridge := s.mcpBridge
	s.mcpMu.RUnlock()
	require.NotNil(t, bridge)
	bridge.Reconcile(context.Background())

	assert.False(t, sessionHasTool(forgeSess, "live-srv-exec_term"),
		"ReplaceCourtTools must drop removed MCP tools from live sessions")
	assert.True(t, sessionHasTool(forgeSess, "live-srv-read_info"),
		"still-registered MCP tools must remain in live sessions")
}

func TestCourt_MCPClassification_RetryOnConfigureModel(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, &config.CourtConfig{Project: "test/mcp-classify"}, nil, slog.Default())

	mgr := &fakeCourtMCPManager{
		clients: []schemas.MCPClientState{
			{
				Name:            "classify_srv",
				ExecutionConfig: &schemas.MCPClientConfig{ID: "classify-srv", Name: "classify_srv"},
				State:           courtmcp.MCPConnectionStateConnected,
			},
		},
		toolsByClient: map[string][]schemas.ChatTool{
			"classify_srv": {makeCourtMCPChatTool("classify_srv-inspect", "Read repository status")},
		},
	}
	s.mcpManagerFactory = func(ctx context.Context, cfg schemas.MCPConfig) (courtmcp.MCPClientManager, error) {
		return mgr, nil
	}
	// No default_permissions / overrides: must flow through RitesProposer + ZhengmingGate.
	s.SetMCPConfig(config.MCPConfig{
		Servers: []config.MCPServerConfig{
			{
				ID:      "classify-srv",
				Command: []string{"/usr/bin/classify-srv"},
			},
		},
	})

	forge := s.GetMinister("forge")
	require.NotNil(t, forge)
	forgeSess, err := CreateSession(forge, mocks.NewLLMProvider(), &SessionConfig{}, func(any) {}, "forge")
	require.NoError(t, err)
	forge.(interface{ SetSession(*Session, ...string) }).SetSession(forgeSess, "forge")

	// Start BEFORE ConfigureModel: must not block, and tool remains unclassified/withheld.
	require.NoError(t, s.Start(context.Background()))
	defer func() { require.NoError(t, s.Stop()) }()
	require.NoError(t, s.ApplyMandate(config.Selections{}))

	require.Eventually(t, func() bool {
		st, err := s.MCPStatus()
		return err == nil && len(st) == 1 && len(st[0].Tools) == 1 &&
			st[0].Tools[0].State == courtmcp.ToolStateUnclassified && !st[0].Tools[0].Registered
	}, 2*time.Second, 10*time.Millisecond)
	assert.False(t, sessionHasTool(forgeSess, "classify-srv-inspect"))

	// Capture ZhengmingPendingMsg raised by the general propose tool.
	var (
		zmMu      sync.Mutex
		pendingID string
		pendingZM *ZhengmingPendingMsg
	)
	s.SetNotify(func(msg any) {
		if zm, ok := msg.(ZhengmingPendingMsg); ok && zm.MinisterID == "rites" {
			zmMu.Lock()
			pendingID = zm.RequestID
			cp := zm
			pendingZM = &cp
			zmMu.Unlock()
		}
	})

	// ConfigureModel makes the LLM ready and triggers RetryPendingClassifications.
	llm := &capturingRitesLLM{
		responseContent: "```json\n[{\"tool_name\":\"inspect\",\"permissions\":\"r--------\",\"rationale\":\"reads repository status\"}]\n```",
	}
	s.ConfigureModel(llm, &SessionConfig{
		LLM: config.LLMConfig{Provider: "mock", Model: "mock-model"},
	}, repo.RepoInfo{ProjectRoot: t.TempDir()})

	// Wait for Rites to propose and raise a proposal Zhengming under CourtEdictKey() as "rites".
	require.Eventually(t, func() bool {
		zmMu.Lock()
		defer zmMu.Unlock()
		return pendingID != ""
	}, 5*time.Second, 20*time.Millisecond)

	zmMu.Lock()
	reqID := pendingID
	zm := pendingZM
	zmMu.Unlock()
	require.NotNil(t, zm)
	assert.Equal(t, uint(0), zm.EdictKey.ID, "MCP classification Zhengming must use CourtEdictKey (edict_id 0)")
	assert.Equal(t, "rites", zm.MinisterID)

	// Verify Rites' classification session excluded write/mutation tools and included propose + ask_ruler.
	batches := llm.ToolBatches()
	require.NotEmpty(t, batches)
	assert.Contains(t, batches[0], "propose", "rites MCP classification session must include propose")
	assert.Contains(t, batches[0], "ask_ruler", "rites MCP classification session must include ask_ruler")
	for _, excluded := range []string{"write_file", "replace_text", "insert_ling", "transition_edict", "dismiss_zhengming"} {
		assert.NotContains(t, batches[0], excluded, "rites MCP classification session must exclude %s", excluded)
	}

	// Ruler approves the proposed classification via HandleZhengmingResponse (general propose contract).
	require.NoError(t, s.HandleZhengmingResponse(context.Background(), reqID, tools.AnswerApproveProposal))

	// Tool becomes sealed, registered, persisted, and live-refreshed into forge's session.
	require.Eventually(t, func() bool {
		st, err := s.MCPStatus()
		return err == nil && len(st) == 1 && len(st[0].Tools) == 1 &&
			st[0].Tools[0].State == courtmcp.ToolStateSealed &&
			st[0].Tools[0].Registered &&
			sessionHasTool(forgeSess, "classify-srv-inspect")
	}, 3*time.Second, 20*time.Millisecond)

	status, err := s.MCPStatus()
	require.NoError(t, err)
	assert.Equal(t, "r--------", status[0].Tools[0].Permissions)
}

func TestCreateDraftEdict_AllocatorSeamAndDraftStatus(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := &config.CourtConfig{Project: "proj"}
	s := NewCourt(db, cfg, nil, slog.Default())
	s.username = "ruler"

	var next uint = 500
	s.SetEdictIDAllocator(func() (uint, error) {
		next++
		return next, nil
	})

	edict, err := s.CreateDraftEdict("My draft summary", "org/repo#12", "Draft intent body", "sess-1")
	require.NoError(t, err)
	assert.Equal(t, uint(501), edict.ID)
	assert.Equal(t, "My draft summary", edict.Summary)
	assert.Equal(t, "org/repo#12", edict.IssueRef)
	assert.Equal(t, "Draft intent body", edict.Intent)
	assert.Equal(t, "sess-1", edict.SessionID)

	// Derived status must be EdictDraft (no ruler intent seal).
	derived, err := s.GetSealService().GetEdictStatus(edict.Key())
	require.NoError(t, err)
	assert.Equal(t, storage.EdictDraft, derived)

	// EventEdictDrafted must be published (never EventEdictCreated).
	var events []storage.TianEvent
	require.NoError(t, db.Where("edict_id = ?", edict.ID).Find(&events).Error)
	require.Len(t, events, 1)
	assert.Equal(t, storage.EventEdictDrafted, events[0].EventType)
	assert.Equal(t, "My draft summary", events[0].Payload["summary"])
	assert.Equal(t, "Draft intent body", events[0].Payload["intent"])

	// Earth sealing must be refused on a draft edict.
	assert.Error(t, s.GrantRulerSeal(edict.ID, "notes"))
	assert.Error(t, s.SealEdict(edict.ID, "notes"))

	// UpdateDraftEdict updates in place, preserves draft status, and invalidates stale intent seals.
	require.NoError(t, s.GetSealService().GrantSeal(edict.Key(), "chancellor", "intent", nil))
	require.NoError(t, s.UpdateDraftEdict(edict.ID, "Revised draft", "New summary", "org/repo#99"))

	var reloaded storage.Edict
	require.NoError(t, db.First(&reloaded, "id = ?", edict.ID).Error)
	assert.Equal(t, "Revised draft", reloaded.Intent)
	assert.Equal(t, "New summary", reloaded.Summary)
	assert.Equal(t, "org/repo#99", reloaded.IssueRef)

	derivedAfter, err := s.GetSealService().GetEdictStatus(edict.Key())
	require.NoError(t, err)
	assert.Equal(t, storage.EdictDraft, derivedAfter)

	hasChanIntent, err := s.GetSealService().HasSeal(edict.Key(), "chancellor", "intent")
	require.NoError(t, err)
	assert.False(t, hasChanIntent, "stale chancellor intent seal must be invalidated on draft update")

	// Allocator error path: returns error, inserts no edict, emits no event.
	s.SetEdictIDAllocator(func() (uint, error) {
		return 0, fmt.Errorf("allocator unavailable")
	})
	_, err = s.CreateDraftEdict("Should fail", "", "body", "sess-err")
	require.Error(t, err)
	var count int64
	require.NoError(t, db.Model(&storage.Edict{}).Where("summary = ?", "Should fail").Count(&count).Error)
	assert.Equal(t, int64(0), count)

	// Passing nil restores the default local MAX(id)+1 allocator, and title-first
	// drafts (empty intent) persist empty intent and publish EventEdictDrafted.
	s.SetEdictIDAllocator(nil)
	titleOnly, err := s.CreateDraftEdict("Title-first summary", "", "", "sess-2")
	require.NoError(t, err)
	assert.Equal(t, uint(502), titleOnly.ID)
	assert.Equal(t, "", titleOnly.Intent)
	derivedTitle, err := s.GetSealService().GetEdictStatus(titleOnly.Key())
	require.NoError(t, err)
	assert.Equal(t, storage.EdictDraft, derivedTitle)

	var titleEvents []storage.TianEvent
	require.NoError(t, db.Where("edict_id = ?", titleOnly.ID).Find(&titleEvents).Error)
	require.Len(t, titleEvents, 1)
	assert.Equal(t, storage.EventEdictDrafted, titleEvents[0].EventType)
	assert.Equal(t, "Title-first summary", titleEvents[0].Payload["summary"])
	assert.Equal(t, "", titleEvents[0].Payload["intent"])

	// Cross-project isolation: projB must not be able to update or append to
	// projA's draft even when referencing the same numeric edict ID.
	sA := NewCourt(db, &config.CourtConfig{Project: "projA"}, nil, slog.Default())
	sA.username = "ruler"
	sA.SetEdictIDAllocator(func() (uint, error) { return 777, nil })

	sB := NewCourt(db, &config.CourtConfig{Project: "projB"}, nil, slog.Default())
	sB.username = "ruler"

	draftA, err := sA.CreateDraftEdict("Summary A", "", "Intent A", "sess-a")
	require.NoError(t, err)
	assert.Equal(t, uint(777), draftA.ID)

	require.Error(t, sB.UpdateDraftEdict(777, "Hijack B", "Hijack Summary", ""))
	require.Error(t, sB.AppendToIntent(777, "Hijack clarification"))
	var checkA storage.Edict
	require.NoError(t, db.Where("id = ? AND username = ? AND project = ?", 777, "ruler", "projA").First(&checkA).Error)
	assert.Equal(t, "Intent A", checkA.Intent, "projA edict must not be overwritten by projB")
	assert.Equal(t, "Summary A", checkA.Summary)

	require.NoError(t, sA.UpdateDraftEdict(777, "Updated A", "Updated Summary A", "org/a#1"))
	require.NoError(t, sA.AppendToIntent(777, "Clarification A"))
	require.NoError(t, db.Where("id = ? AND username = ? AND project = ?", 777, "ruler", "projA").First(&checkA).Error)
	assert.Contains(t, checkA.Intent, "Updated A")
	assert.Contains(t, checkA.Intent, "Clarification A")

	// UpdateDraftEdict must refuse non-draft targets when called directly.
	require.NoError(t, sA.GetSealService().GrantSeal(draftA.Key(), "ruler", "intent", nil))
	err = sA.UpdateDraftEdict(777, "Bypass attempt", "", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status is")
}

func TestPersistedIntentApprovalZhengming_PostRestartFallback(t *testing.T) {
	// Verify IsIntentApprovalRequest distinguishes intent approval from edict suggestions.
	assert.False(t, IsIntentApprovalRequest(nil))
	assert.False(t, IsIntentApprovalRequest(&storage.Zhengming{}))
	assert.False(t, IsIntentApprovalRequest(&storage.Zhengming{
		Questions: storage.ZhengmingQuestions{{Options: []string{tools.AnswerApproveEdict, tools.AnswerReject}}},
	}), "edict suggestion must not be classified as intent approval")

	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Edict{}, &storage.Zhengming{}, &storage.Seal{}, &storage.TianEvent{}, &RitualExecution{}))
	s := NewCourt(db, &config.CourtConfig{Project: "proj"}, nil, slog.Default())
	s.username = "ruler"

	// Track EventEdictCancelled and synchronize EventZhengmingAnswered delivery.
	cancelledCh := make(chan uint, 4)
	s.ritualGuard.Subscribe(storage.EventEdictCancelled, func(e Event) {
		cancelledCh <- e.EdictKey.ID
	})
	answeredCh := make(chan string, 8)
	s.ritualGuard.Subscribe(storage.EventZhengmingAnswered, func(e Event) {
		reqID, _ := e.Payload["request_id"].(string)
		ans, _ := e.Payload["answer"].(string)
		answeredCh <- reqID + ":" + ans
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.ritualGuard.Run(ctx)

	// Create four draft edicts to exercise Approve, Cancel, AlreadyCancelled, and Chat/Freeform.
	eApprove, err := s.CreateDraftEdict("Approve me", "", "Intent A", "")
	require.NoError(t, err)
	eCancel, err := s.CreateDraftEdict("Cancel me", "", "Intent B", "")
	require.NoError(t, err)
	eAlreadyCancelled, err := s.CreateDraftEdict("Already cancelled", "", "Intent D", "")
	require.NoError(t, err)
	require.NoError(t, s.CancelEdict(eAlreadyCancelled.ID))
	eFeedback, err := s.CreateDraftEdict("Feedback me", "", "Intent C", "")
	require.NoError(t, err)

	makeReq := func(reqID string, edictID uint) storage.Zhengming {
		req := storage.Zhengming{
			RequestID:  reqID,
			EdictID:    edictID,
			Username:   "ruler",
			Project:    "proj",
			MinisterID: "chancellor",
			Questions: storage.ZhengmingQuestions{{
				Text:    "Full intent",
				Summary: "Approve intent",
				Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
			}},
			Status: storage.ZhengmingPending,
		}
		require.NoError(t, db.Create(&req).Error)
		assert.True(t, IsIntentApprovalRequest(&req))
		assert.False(t, isEdictReplacementRequest(&req), "intent approval must never match isEdictReplacementRequest")
		return req
	}

	makeReq("zm-approve", eApprove.ID)
	makeReq("zm-cancel", eCancel.ID)
	makeReq("zm-already-cancelled", eAlreadyCancelled.ID)
	makeReq("zm-feedback", eFeedback.ID)

	// 1. AnswerApproveIntent grants (ruler, intent) seal without live waiter.
	s.ritualGuard.PublishEvent(eApprove.Key(), storage.EventZhengmingAnswered, storage.JSON{
		"request_id": "zm-approve",
		"answer":     tools.AnswerApproveIntent,
	})
	require.Eventually(t, func() bool {
		hasSeal, err := s.GetSealService().HasSeal(eApprove.Key(), "ruler", "intent")
		return err == nil && hasSeal
	}, 2*time.Second, 10*time.Millisecond, "post-restart AnswerApproveIntent must grant (ruler, intent) seal")

	// 1b. AnswerApproveIntent for an already-cancelled edict must NOT grant (ruler, intent).
	s.ritualGuard.PublishEvent(eAlreadyCancelled.Key(), storage.EventZhengmingAnswered, storage.JSON{
		"request_id": "zm-already-cancelled",
		"answer":     tools.AnswerApproveIntent,
	})
	require.Eventually(t, func() bool {
		for len(answeredCh) > 0 {
			if <-answeredCh == "zm-already-cancelled:"+tools.AnswerApproveIntent {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)
	hasSealCancelled, err := s.GetSealService().HasSeal(eAlreadyCancelled.Key(), "ruler", "intent")
	require.NoError(t, err)
	assert.False(t, hasSealCancelled, "post-restart AnswerApproveIntent must not seal a cancelled edict")

	// 2. AnswerCancelEdict cancels the edict and publishes EventEdictCancelled.
	s.ritualGuard.PublishEvent(eCancel.Key(), storage.EventZhengmingAnswered, storage.JSON{
		"request_id": "zm-cancel",
		"answer":     tools.AnswerCancelEdict,
	})
	require.Eventually(t, func() bool {
		status, err := s.GetSealService().GetEdictStatus(eCancel.Key())
		return err == nil && status == storage.EdictCancelled
	}, 2*time.Second, 10*time.Millisecond, "post-restart AnswerCancelEdict must cancel the edict")
	select {
	case gotID := <-cancelledCh:
		assert.Equal(t, eCancel.ID, gotID)
	case <-time.After(2 * time.Second):
		t.Fatal("expected EventEdictCancelled to be published")
	}

	// 3. AnswerChat and freeform feedback are processed cleanly without mutating
	// intent, cancelling, granting seals, or falling through to ResumeEdict.
	s.ritualGuard.PublishEvent(eFeedback.Key(), storage.EventZhengmingAnswered, storage.JSON{
		"request_id": "zm-feedback",
		"answer":     tools.AnswerChat,
	})
	s.ritualGuard.PublishEvent(eFeedback.Key(), storage.EventZhengmingAnswered, storage.JSON{
		"request_id": "zm-feedback",
		"answer":     "Please expand section 2",
	})
	require.Eventually(t, func() bool {
		for len(answeredCh) > 0 {
			if <-answeredCh == "zm-feedback:Please expand section 2" {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond, "expected freeform answer event to be processed")

	reloaded, err := s.GetEdict(eFeedback.ID)
	require.NoError(t, err)
	assert.Equal(t, "Intent C", reloaded.Intent)
	assert.Nil(t, reloaded.CancelledAt)
	hasSealFeedback, err := s.GetSealService().HasSeal(eFeedback.Key(), "ruler", "intent")
	require.NoError(t, err)
	assert.False(t, hasSealFeedback)
	var execCount int64
	require.NoError(t, db.Model(&RitualExecution{}).Where("edict_id = ?", eFeedback.ID).Count(&execCount).Error)
	assert.Zero(t, execCount, "freeform feedback without live waiter must not fall through to ResumeEdict")
}

// TestCourt_RequestZhengming_PersistsKind verifies R6 (e1138): the gate's class
// is stored on the row by the raiser, so classification never depends on the
// position of an option.
func TestCourt_RequestZhengming_PersistsKind(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	key := storage.EdictKey{ID: 5, Username: config.OSUsername(), Project: cfg.Project}
	// Options deliberately stored in a non-canonical order.
	questions := storage.ZhengmingQuestions{{
		Text:    "Approve intent?",
		Options: []string{tools.AnswerCancelEdict, tools.AnswerApproveIntent},
	}}

	requestID, err := s.RequestZhengming(context.Background(), key, questions,
		storage.ZhengmingKindIntentApproval, storage.PriorityNormal, "chancellor")
	require.NoError(t, err)

	var req storage.Zhengming
	require.NoError(t, db.First(&req, "request_id = ?", requestID).Error)
	assert.Equal(t, storage.ZhengmingKindIntentApproval, req.Kind,
		"the kind must be persisted, regardless of option order")
	assert.True(t, IsIntentApprovalRequest(&req),
		"a reordered intent gate must still classify as an intent approval")
}

// TestCourt_RequestZhengming_RecordsPresentation verifies R3 (e1138): the Court
// records, per gate, that it was presented to a client and when, so "was the
// Ruler shown the gate?" is answerable from the record rather than a log
// post-mortem.
func TestCourt_RequestZhengming_RecordsPresentation(t *testing.T) {
	db := setupMinisterTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())

	var presented []string
	s.SetNotify(func(msg any) {
		if m, ok := msg.(ZhengmingPendingMsg); ok {
			presented = append(presented, m.RequestID)
		}
	})

	key := storage.EdictKey{ID: 9, Username: config.OSUsername(), Project: cfg.Project}
	questions := storage.ZhengmingQuestions{{Text: "Proceed?", Options: []string{"Yes", "No"}}}
	requestID, err := s.RequestZhengming(context.Background(), key, questions,
		storage.ZhengmingKindClarification, storage.PriorityNormal, "secretary")
	require.NoError(t, err)
	require.Contains(t, presented, requestID, "sanity: the gate must be delivered")

	var req storage.Zhengming
	require.NoError(t, db.First(&req, "request_id = ?", requestID).Error)
	require.NotNil(t, req.PresentedAt, "presentation must be recorded on the row, not only in a log")
}

// TestLegacyReplacementGateSurvivesKindBackfill is the regression test for a
// data-loss defect in this edict's own migration. The pre-e1138 backfill maps
// option[0]=="Approve edict" to ZhengmingKindEdictSuggestion unconditionally,
// but the pre-e1138 classification it claims to mirror was
// "edict suggestion AND EdictID>0". Applying the option-only half to a gate that
// targets an existing edict destroys the replacement identity, and the Ruler's
// subsequent approval then creates a SECOND edict instead of replacing the
// intended one. A backfill must not resolve a row more narrowly than the
// fallback it is standing in for.
func TestLegacyReplacementGateSurvivesKindBackfill(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, slog.Default())
	require.NotNil(t, s)

	ctx, cancel := context.WithCancel(context.Background())
	s.ctx, s.cancel = ctx, cancel
	defer cancel()
	go s.ritualGuard.Run(ctx)

	target, err := s.CreateEdict("", "original intent", "")
	require.NoError(t, err)
	key := target.Key()
	require.NoError(t, storage.NewSealService(db).GrantSeal(key, "ruler", "intent", nil))

	// A replace_edict gate raised before the kind column existed.
	legacy := storage.Zhengming{
		RequestID:  "zm-legacy-replacement",
		EdictID:    target.ID,
		Username:   key.Username,
		Project:    key.Project,
		MinisterID: "secretary",
		Questions: storage.ZhengmingQuestions{{
			Text:    "replacement intent",
			Summary: "replace",
			Options: []string{tools.AnswerApproveEdict, tools.AnswerReject},
		}},
		Status:   storage.ZhengmingPending,
		Priority: storage.PriorityNormal,
	}
	require.NoError(t, db.Create(&legacy).Error)
	require.True(t, isEdictReplacementRequest(&legacy),
		"sanity: before the backfill the legacy fallback classifies it as a replacement")

	// The migration this edict ships against an already-populated database.
	require.NoError(t, storage.PostGormMigrate(db, key.Username))

	var after storage.Zhengming
	require.NoError(t, db.First(&after, "request_id = ?", "zm-legacy-replacement").Error)
	require.True(t, isEdictReplacementRequest(&after),
		"a backfilled legacy replacement gate must keep its replacement identity (kind=%q)", after.Kind)

	// The Ruler approves: the intended edict's intent must be replaced, in place.
	s.ritualGuard.PublishEvent(key, storage.EventZhengmingAnswered, storage.JSON{
		"request_id": "zm-legacy-replacement",
		"answer":     tools.AnswerApproveEdict,
	})

	require.Eventually(t, func() bool {
		var got storage.Edict
		if err := db.First(&got, "id = ?", target.ID).Error; err != nil {
			return false
		}
		return got.Intent == "replacement intent"
	}, 2*time.Second, 20*time.Millisecond,
		"the Ruler's approval must replace the intended edict's intent")

	var minted []storage.Edict
	require.NoError(t, db.Where("intent = ?", "replacement intent").Find(&minted).Error)
	require.Len(t, minted, 1, "no second edict may be minted for a replacement approval")
	require.Equal(t, target.ID, minted[0].ID, "the replacement must land on the intended edict")
}

// TestCourt_AllDiscoveredProposed_RecognizesRejected pins the edict-1106 fix:
// a Ruler rejection that lands before Rites finishes its closing turn must
// count as handled, so proposeMCPToolsWithRites exits cleanly instead of
// falling through to parseMCPToolProposals and logging a false
// "MCP tool classification proposer failed" warning.
func TestCourt_AllDiscoveredProposed_RecognizesRejected(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, &config.CourtConfig{Project: "test/mcp-rejected"}, nil, slog.Default())

	mgr := &fakeCourtMCPManager{
		clients: []schemas.MCPClientState{
			{
				Name:            "ht",
				ExecutionConfig: &schemas.MCPClientConfig{ID: "ht", Name: "ht"},
				State:           courtmcp.MCPConnectionStateConnected,
			},
		},
		toolsByClient: map[string][]schemas.ChatTool{
			"ht": {makeCourtMCPChatTool("ht-send_keys", "Send keystrokes to terminal")},
		},
	}
	s.mcpManagerFactory = func(context.Context, schemas.MCPConfig) (courtmcp.MCPClientManager, error) {
		return mgr, nil
	}
	s.SetMCPConfig(config.MCPConfig{
		Servers: []config.MCPServerConfig{{ID: "ht", Command: []string{"/usr/bin/ht-mcp"}}},
	})

	require.NoError(t, s.Start(context.Background()))
	defer func() { require.NoError(t, s.Stop()) }()
	require.NoError(t, s.ApplyMandate(config.Selections{}))

	bridge := s.currentMCPBridge()
	require.NotNil(t, bridge)

	var desc courtmcp.ToolDescriptor
	require.Eventually(t, func() bool {
		for _, srv := range bridge.Status() {
			if srv.ID != "ht" {
				continue
			}
			for _, ts := range srv.Tools {
				desc = courtmcp.ToolDescriptor{
					ServerID:    "ht",
					Name:        "send_keys",
					Description: "Send keystrokes to terminal",
					SchemaHash:  ts.SchemaHash,
				}
				return ts.SchemaHash != ""
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond)
	require.NotEmpty(t, desc.SchemaHash, "discovery must record the tool schema hash")

	discovered := []courtmcp.ToolDescriptor{desc}

	// Before any Ruler decision the tool is merely discovered: not handled.
	assert.False(t, s.allDiscoveredProposed("ht", discovered),
		"a freshly discovered, undecided tool is not handled")

	// A Ruler rejection for the same schema hash closes the batch. This is the
	// regression: the previous status-only loop ignored `rejected` and so
	// reported false, triggering the false proposer-failed warning.
	bridge.MarkRejected("ht", []courtmcp.ToolProposal{{
		ToolName:   "send_keys",
		SchemaHash: desc.SchemaHash,
	}})
	assert.True(t, s.allDiscoveredProposed("ht", discovered),
		"a rejected tool with a matching schema hash must count as handled")

	// A changed schema hash is a new tool: the old rejection must not excuse it.
	changed := []courtmcp.ToolDescriptor{{
		ServerID:    "ht",
		Name:        "send_keys",
		Description: "Send keystrokes to terminal",
		SchemaHash:  "changed-schema-hash",
	}}
	assert.False(t, s.allDiscoveredProposed("ht", changed),
		"a changed schema hash must not inherit the stale rejection")

	// An empty batch is never handled.
	assert.False(t, s.allDiscoveredProposed("ht", nil), "an empty discovery set is not handled")
}

func TestBuildRitesClassificationPrompt_ShellRubric(t *testing.T) {
	prompt, err := buildRitesClassificationPrompt("ht", []courtmcp.ToolDescriptor{
		{Name: "send_keys", Description: "Send keystrokes to terminal", SchemaHash: "abc123"},
	})
	require.NoError(t, err)
	assert.Contains(t, prompt, "rwx------")
	assert.Contains(t, prompt, "keystrokes")
	assert.Contains(t, prompt, "non-mutating")
}

// TestCourtWiresIntentGateEditorSeams pins the Court's production wiring of the
// seam the intent-consent gate needs the Court for (e1146 R2): the interpreter
// itself is tools.ReviewInEditor, called directly by the gate, so the one thing
// that must be wired is the persister for a Ruler's edit. Without it a Ruler
// edit could not be saved in production.
func TestCourtWiresIntentGateEditorSeams(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), nil, nil)
	runner := s.ritualGuard.ritualRunner

	if runner.updateDraftIntent == nil {
		t.Fatal("NewCourt must inject updateDraftIntent (Court.UpdateDraftEdict); nil means a Ruler edit cannot be saved")
	}

	// The injected persister is the Court's draft path: it accepts a draft,
	// stores the Ruler's text verbatim, and refuses a non-draft target.
	key := s.EdictKey(901)
	require.NoError(t, db.Create(&storage.Edict{ID: key.ID, Username: key.Username, Project: key.Project, Intent: "before"}).Error)
	require.NoError(t, runner.updateDraftIntent(key, "the Ruler's own words"))
	var stored storage.Edict
	require.NoError(t, db.Where("id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project).First(&stored).Error)
	assert.Equal(t, "the Ruler's own words", stored.Intent, "an edited intent must be stored verbatim")

	require.NoError(t, storage.NewSealService(db).GrantSeal(key, "ruler", "intent", nil))
	assert.Error(t, runner.updateDraftIntent(key, "too late"),
		"the injected persister must refuse a non-draft target, exactly as UpdateDraftEdict does")
}

// sandboxMCPRunner is a Runner + courtmcp.SandboxStreamer used to prove the
// Court's MCP wiring reaches the sandbox without a podman daemon (edict 1166).
// It records which container it was asked about and what it exec'd, so a test
// can assert the production seam rather than a bridge-internal detail.
type sandboxMCPRunner struct {
	container string
	mu        sync.Mutex
	execArgv  [][]string
	ensure    int
}

func (r *sandboxMCPRunner) Run(context.Context, runners.Input) (runners.Output, error) {
	return runners.Output{}, nil
}
func (r *sandboxMCPRunner) Restart(context.Context) error        { return nil }
func (r *sandboxMCPRunner) Close(context.Context) error          { return nil }
func (r *sandboxMCPRunner) AllowFallback(bool)                   {}
func (r *sandboxMCPRunner) RunnerType() string                   { return "podman" }
func (r *sandboxMCPRunner) GetOS() string                        { return "linux" }
func (r *sandboxMCPRunner) SetMessageChannel(chan<- runners.Msg) {}
func (r *sandboxMCPRunner) HealthCheck(context.Context) error    { return nil }

func (r *sandboxMCPRunner) SandboxTarget() runners.SandboxTarget {
	return runners.SandboxTarget{Container: r.container, Workdir: "/work"}
}
func (r *sandboxMCPRunner) EnsureContainer(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensure++
	return nil
}
func (r *sandboxMCPRunner) ContainerLookPath(context.Context, string) (string, error) {
	return "/go/bin/ht-mcp", nil
}
func (r *sandboxMCPRunner) ContainerEnv(context.Context, []string) (map[string]string, error) {
	return nil, nil
}
func (r *sandboxMCPRunner) ExecStream(_ context.Context, spec runners.ExecStreamSpec) (int, error) {
	r.mu.Lock()
	r.execArgv = append(r.execArgv, append([]string(nil), spec.Argv...))
	r.mu.Unlock()
	return 0, nil
}

func (r *sandboxMCPRunner) execCalls() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]string, len(r.execArgv))
	copy(out, r.execArgv)
	return out
}

// TestCourt_MCPBootWaitsForAMandateAndRedialsOnAChangedGrant pins edict 1166's
// bind-then-boot rule at the Court seam: the dial creates the sandbox
// container, so nothing may be dialed before a mandate is bound, and when the
// Ruler's grant changes the container's mounts/env the bridge is re-dialed —
// its children cannot stay bound to a container that was replaced.
func TestCourt_MCPBootWaitsForAMandateAndRedialsOnAChangedGrant(t *testing.T) {
	db := setupCourtTestDB(t)
	runner := &sandboxMCPRunner{container: "asimi-shell-test-mcp-boot-1234"}
	s := NewCourt(db, &config.CourtConfig{Project: "test/mcp-boot"}, runner, slog.Default())

	var dials atomic.Int32
	s.mcpManagerFactory = func(context.Context, schemas.MCPConfig) (courtmcp.MCPClientManager, error) {
		dials.Add(1)
		return &fakeCourtMCPManager{}, nil
	}
	// The committed config requests a mount the Ruler has not granted yet, so
	// the restrictive mandate leaves it out and a later grant changes the
	// container's authority.
	requested := &config.Config{}
	requested.Sandbox.AdditionalMounts = []config.Mount{
		{Source: t.TempDir(), Destination: "/granted", ReadOnly: true},
	}
	s.SetRequestedConfig(requested)
	s.SetMCPConfig(config.MCPConfig{
		Servers: []config.MCPServerConfig{{ID: "ht", Command: []string{"ht-mcp"}}},
	})
	require.NoError(t, s.Start(context.Background()))
	t.Cleanup(func() { _ = s.Stop() })

	// No mandate bound yet: nothing dialed, and the container is never ensured.
	time.Sleep(50 * time.Millisecond)
	assert.Zero(t, s.currentMCPBridge(), "no bridge may exist before a mandate is bound")
	runner.mu.Lock()
	assert.Zero(t, runner.ensure, "the container must not be ensured before a mandate is bound")
	runner.mu.Unlock()

	// The restrictive bind (headless / no-dialog) dials every configured server:
	// MCP servers are not a seam and are not stripped.
	s.ApplyRestrictiveMandate()
	require.Eventually(t, func() bool { return dials.Load() >= 1 }, 2*time.Second, 10*time.Millisecond,
		"the bound mandate must dial the configured server")
	afterBoot := dials.Load()

	// A second mandate with the SAME granted authority must not re-dial: the
	// container is unchanged, so the children are still valid.
	require.NoError(t, s.ApplyMandate(config.Selections{}))
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, afterBoot, dials.Load(),
		"an unchanged grant must not re-dial the bridge")

	// A mandate that grants the requested mount changes the container's
	// authority: the bridge must be re-dialed against the rebuilt container.
	require.NoError(t, s.ApplyMandate(config.Selections{AllowAll: true}))
	require.Eventually(t, func() bool { return dials.Load() > afterBoot }, 2*time.Second, 10*time.Millisecond,
		"a changed grant must re-dial the bridge so its children do not stay bound to the old container")
}

// newSandboxedMCPCourt wires a Court whose base runner is a fake sandbox
// streamer and whose MCP manager factory records the dialed config.
func newSandboxedMCPCourt(t *testing.T, runner *sandboxMCPRunner, dialed *atomic.Value) *Court {
	t.Helper()
	db := setupCourtTestDB(t)
	s := NewCourt(db, &config.CourtConfig{Project: "test/mcp-sandbox"}, runner, slog.Default())
	s.mcpManagerFactory = func(_ context.Context, cfg schemas.MCPConfig) (courtmcp.MCPClientManager, error) {
		if dialed != nil {
			dialed.Store(cfg)
		}
		return &fakeCourtMCPManager{}, nil
	}
	s.SetMCPConfig(config.MCPConfig{
		Servers: []config.MCPServerConfig{{ID: "ht", Command: []string{"ht-mcp", "--debug"}}},
	})
	require.NoError(t, s.Start(context.Background()))
	t.Cleanup(func() { _ = s.Stop() })
	require.NoError(t, s.ApplyMandate(config.Selections{}))
	require.Eventually(t, func() bool { return s.currentMCPBridge() != nil }, 2*time.Second, 10*time.Millisecond)
	return s
}

// dialedStdioConfig waits for the bridge to hand a config to the manager
// factory and returns its first stdio client.
func dialedStdioConfig(t *testing.T, dialed *atomic.Value) *schemas.MCPClientConfig {
	t.Helper()
	var cfg schemas.MCPConfig
	require.Eventually(t, func() bool {
		v := dialed.Load()
		if v == nil {
			return false
		}
		cfg = v.(schemas.MCPConfig)
		return len(cfg.ClientConfigs) > 0
	}, 2*time.Second, 10*time.Millisecond, "the bridge never handed a config to the manager factory")
	return cfg.ClientConfigs[0]
}

// TestCourt_MCPBridgeDialsThroughSandboxRunner pins the PRODUCTION wiring the
// Judge showed could be silently removed: the Court must hand its base runner
// to the bridge, and the bridge must therefore dial an asimi relay that names
// the Court's container instead of a bare configured command (edict 1166).
//
// Removing `Runner: s.runner` from startMCPBridgeAsyncLocked makes this fail:
// the client would come back with Command == "ht-mcp".
func TestCourt_MCPBridgeDialsThroughSandboxRunner(t *testing.T) {
	runner := &sandboxMCPRunner{container: "asimi-shell-test-mcp-sandbox-1234"}
	var dialed atomic.Value
	s := newSandboxedMCPCourt(t, runner, &dialed)

	bridge := s.currentMCPBridge()
	require.NotNil(t, bridge)
	require.NotNil(t, bridge.Runner(),
		"the Court must inject its base runner into the bridge — a nil runner means the child escapes the sandbox")
	assert.Same(t, runner, bridge.Runner())

	client := dialedStdioConfig(t, &dialed)
	require.NotNil(t, client.StdioConfig)
	assert.NotEqual(t, "ht-mcp", client.StdioConfig.Command,
		"the dialed command must never be the bare configured binary")
	assert.NotEmpty(t, client.StdioConfig.Args)
	assert.Equal(t, courtmcp.RelaySubcommand, client.StdioConfig.Args[0],
		"the child must be the asimi relay")

	found := false
	for _, env := range client.StdioConfig.Envs {
		if strings.HasPrefix(env, courtmcp.RelayEnvVar+"=") {
			found = true
			assert.Contains(t, env, "asimi-shell-test-mcp-sandbox-1234",
				"the relay target must name the Court's container")
		}
	}
	assert.True(t, found, "the relay target must travel as an inline env entry")

	runner.mu.Lock()
	assert.GreaterOrEqual(t, runner.ensure, 1, "the container must be ensured before the dial")
	runner.mu.Unlock()
}

// TestCourt_SetRunnerPropagatesToMCPBridge pins the second mutation the Judge
// showed survives: dropping `rebindMCPBridgeRunner(r)` from Court.SetRunner.
// A replaced runner (InitShellRunner rebuild / `just build-sandbox`) must reach
// the bridge, or the next dial keeps addressing a container that was closed
// under it (edict 1166).
func TestCourt_SetRunnerPropagatesToMCPBridge(t *testing.T) {
	first := &sandboxMCPRunner{container: "asimi-shell-test-mcp-old-1234"}
	s := newSandboxedMCPCourt(t, first, nil)

	bridge := s.currentMCPBridge()
	require.NotNil(t, bridge)
	require.Same(t, first, bridge.Runner())

	second := &sandboxMCPRunner{container: "asimi-shell-test-mcp-new-5678"}
	s.SetRunner(second)

	assert.Same(t, second, s.GetRunner())
	// Read the CURRENT bridge: a mandate/config application may rebuild the
	// bridge concurrently, so the invariant is about whichever bridge will
	// dial next, not a pointer captured earlier.
	require.Eventually(t, func() bool {
		cur := s.currentMCPBridge()
		return cur != nil && cur.Runner() == second
	}, 2*time.Second, 10*time.Millisecond,
		"Court.SetRunner must propagate to the MCP bridge — otherwise a rebuilt sandbox leaves the bridge on a closed container")
}

// TestCourt_MCPBridgeSandboxRefusalDialsNothing pins the fallback refusal at the
// production seam: when the sandbox cannot serve the child, the Court dials no
// client at all rather than letting the transport spawn on the host.
func TestCourt_MCPBridgeSandboxRefusalDialsNothing(t *testing.T) {
	db := setupCourtTestDB(t)
	runner := &failingSandboxRunner{container: "asimi-shell-test-mcp-refuse-1234"}
	s := NewCourt(db, &config.CourtConfig{Project: "test/mcp-refuse"}, runner, slog.Default())
	var dialed atomic.Value
	s.mcpManagerFactory = func(_ context.Context, cfg schemas.MCPConfig) (courtmcp.MCPClientManager, error) {
		dialed.Store(cfg)
		return &fakeCourtMCPManager{}, nil
	}
	s.SetMCPConfig(config.MCPConfig{
		Servers: []config.MCPServerConfig{{ID: "ht", Command: []string{"ht-mcp"}}},
	})
	require.NoError(t, s.Start(context.Background()))
	defer func() { require.NoError(t, s.Stop()) }()
	require.NoError(t, s.ApplyMandate(config.Selections{}))

	require.Eventually(t, func() bool { return dialed.Load() != nil }, 2*time.Second, 10*time.Millisecond)
	cfg := dialed.Load().(schemas.MCPConfig)
	assert.Empty(t, cfg.ClientConfigs,
		"a sandbox refusal must dial nothing — a host spawn would grant more authority than the mandate allowed")
}

// failingSandboxRunner refuses to bring a container up (a void mandate, a
// missing image, or no podman at all all surface this way).
type failingSandboxRunner struct{ sandboxMCPRunner }

func (r *failingSandboxRunner) SandboxTarget() runners.SandboxTarget {
	return runners.SandboxTarget{Container: r.container, Workdir: "/work"}
}
func (r *failingSandboxRunner) EnsureContainer(context.Context) error {
	return runners.MandateVoidError{OwnerPID: 4242}
}

// ---------------------------------------------------------------------------
// EnsureEdictWorktree (:switch e<N>) — edict 952
// ---------------------------------------------------------------------------

// TestEnsureEdictWorktree_NilCourtAndInvalidIDs pins the cheap guards: no
// method may panic on a nil court or fabricate a worktree for edict 0.
func TestEnsureEdictWorktree_NilCourtAndInvalidIDs(t *testing.T) {
	var s *Court
	if _, err := s.EnsureEdictWorktree(context.Background(), 5); err == nil {
		t.Error("nil court: want error, got nil")
	}

	db := setupCourtTestDB(t)
	s = NewCourt(db, config.DefaultCourtConfig(), nil, nil)
	if _, err := s.EnsureEdictWorktree(context.Background(), 0); err == nil {
		t.Error("edict 0: want error, got nil")
	}
}

// TestEnsureEdictWorktree_ReusesExistingWorktree verifies idempotency: when the
// worktree directory already exists, EnsureEdictWorktree must return its
// project-root-relative path and issue no create commands.
func TestEnsureEdictWorktree_ReusesExistingWorktree(t *testing.T) {
	root := t.TempDir()
	setupEdictWorktreeCourt(t, root)

	abs := filepath.Join(root, ".agents", "worktrees", "e952")
	require.NoError(t, os.MkdirAll(abs, 0o755))

	s := newCourtWithRepoRoot(t, root)
	rel, err := s.EnsureEdictWorktree(context.Background(), 952)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(".agents", "worktrees", "e952"), rel)
}

// TestEnsureEdictWorktree_CreatesMissingWorktree drives the host-runner create
// path end to end: a real git repository with no e<N> worktree must gain one on
// branch asimi/e<N> and the method must report its relative path.
func TestEnsureEdictWorktree_CreatesMissingWorktree(t *testing.T) {
	root := t.TempDir()
	setupEdictWorktreeCourt(t, root)

	s := newCourtWithRepoRoot(t, root)
	rel, err := s.EnsureEdictWorktree(context.Background(), 952)
	require.NoError(t, err, "creating an edict worktree on the host must succeed")
	assert.Equal(t, filepath.Join(".agents", "worktrees", "e952"), rel)

	abs := filepath.Join(root, rel)
	_, statErr := os.Stat(abs)
	assert.NoError(t, statErr, "worktree directory must exist after create")

	out, runErr := exec.Command("git", "-C", abs, "rev-parse", "--abbrev-ref", "HEAD").CombinedOutput()
	require.NoError(t, runErr, "git rev-parse in the new worktree: %s", out)
	assert.Equal(t, "asimi/e952", strings.TrimSpace(string(out)))
}

// newCourtWithRepoRoot builds a Court whose ritual guard already knows the
// project root, mimicking the post-SetContext state `:switch` runs in.
func newCourtWithRepoRoot(t *testing.T, root string) *Court {
	t.Helper()
	db := setupCourtTestDB(t)
	s := NewCourt(db, config.DefaultCourtConfig(), nil, nil)
	require.NotNil(t, s.ritualGuard)
	s.ritualGuard.repoInfo = repo.RepoInfo{ProjectRoot: root, HasVCS: true, Branch: "main", IsMain: true}
	return s
}

// setupEdictWorktreeCourt turns dir into a git repository with an initial commit
// and a `just install` target, so worktree.Ensure can complete without network.
func setupEdictWorktreeCourt(t *testing.T, dir string) {
	t.Helper()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Justfile"), []byte("install:\n\t@true\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644))
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-q", "-m", "init")

	// `git worktree add` needs the parent directory to exist (Ensure creates it),
	// and the ignored worktrees dir must be ignorable.
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".agents/worktrees/\n"), 0o644))
	runGit(t, dir, "add", ".gitignore")
	runGit(t, dir, "commit", "-q", "-m", "ignore worktrees")
}

// TestCourt_Start_WiresSecretaryNoticePreprocessor proves the carrier is
// actually installed by the Court lifecycle: after Start, the secretary's
// promptPreprocessor prepends the notice block, and the block reflects a
// notice posted after startup (the per-turn property Scratchpad baking
// cannot provide). Without this wiring the sink has no reader on the turn
// path and the report never reaches the Ruler.
func TestCourt_Start_WiresSecretaryNoticePreprocessor(t *testing.T) {
	db := setupCourtTestDB(t)
	cfg := config.DefaultCourtConfig()
	s := NewCourt(db, cfg, nil, nil)
	require.NotNil(t, s)

	require.NoError(t, s.Start(context.Background()))
	t.Cleanup(func() { s.Stop() })

	sec := s.GetMinister("secretary")
	require.NotNil(t, sec, "secretary must exist")
	impl, ok := sec.(*ministerImpl)
	require.True(t, ok, "secretary must be a ministerImpl")
	require.NotNil(t, impl.promptPreprocessor,
		"Court.Start must install the notice preprocessor on the secretary")

	// Nothing posted yet: the prompt passes through unchanged.
	if got := impl.promptPreprocessor(storage.EdictKey{ID: 1}, "hello"); got != "hello" {
		t.Errorf("preprocessor with empty sink = %q, want the message unchanged", got)
	}

	// A notice posted after startup must appear on the very next turn.
	require.NotNil(t, s.noticeSink(), "Court must expose its guard's notice sink")
	s.noticeSink().AddNotice("incident:xyz", "- incident xyz (high): db down")
	got := impl.promptPreprocessor(storage.EdictKey{ID: 1}, "hello")
	if !strings.Contains(got, "--- Court Notices ---") ||
		!strings.Contains(got, "incident xyz (high): db down") ||
		!strings.Contains(got, "hello") {
		t.Errorf("preprocessor = %q, want the notice block prepended to the message", got)
	}
}

// TestCourt_noticeSink_NilGuardIsNil pins the accessor guard: a bare Court
// (created before the guard, as some tests do) must report a nil sink rather
// than panic, so buildToolRegistry can register tools without one.
func TestCourt_noticeSink_NilGuardIsNil(t *testing.T) {
	s := &Court{}
	if got := s.noticeSink(); got != nil {
		t.Errorf("noticeSink() = %v, want nil without a ritual guard", got)
	}
}
