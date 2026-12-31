package court

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/ministers"
	"github.com/afittestide/asimi/internal/mocks"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/worktree"
	"github.com/afittestide/asimi/storage"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Ling 2: a minister runs on its own model; a step's model still wins ---

// runStepModelSession runs a one-step ritual and returns the step's session
// and the ritual's error, letting callers assert the model the step actually
// ran on (edict 34, ling 2). Mirrors runStepEffortSession.
func runStepModelSession(t *testing.T, stepModel, ministerModel, configured string) (*Session, error) {
	t.Helper()
	db := setupRitualTestDB(t)

	step := RitualStep{Name: "step1", Minister: "forge", Task: "do step 1"}
	if stepModel != "" {
		step.Model = stepModel
	}
	ritual := &RitualDef{Name: "model-test", Steps: []RitualStep{step}}

	registry := NewRitualRegistry()
	require.NoError(t, registry.Register(ritual))

	// The minister's GetConfig carries whatever ConfigureModel would set:
	// the minister's own `model:` above the configured model.
	mCfg := config.LLMConfig{Provider: "configured", Model: configured}
	if ministerModel != "" {
		def := ministers.MinisterDef{ID: "forge", Model: ministerModel}
		if m, err := ministers.SplitMinisterModel(def.Model); err == nil && m != nil {
			mCfg.Provider = m.Provider
			mCfg.Model = m.Model
		}
	}

	ministry := &ritualTestMinister{
		MinisterBase: MinisterBase{logger: slog.Default()},
		id:           "forge",
		tasksCh:      make(chan *Task, 1),
		config:       mCfg,
		result:       "done",
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go ministry.Run(ctx)

	court := &Court{
		ministers: map[string]Minister{"forge": ministry},
		logger:    slog.Default(),
	}
	r := NewRitualRunner(registry, court.GetMinister, court.PublishEvent, db, nil, nil, repo.RepoInfo{})

	exec, err := r.Start(ctx, "model-test", testEK(34), nil, nil)
	require.NoError(t, err)
	runDone := make(chan error, 1)
	go func() { runDone <- r.Run(ctx, exec) }()

	select {
	case err := <-runDone:
		return exec.stepStates[0].Session, err
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("ritual did not complete")
		return nil, nil
	}
}

// TestRitualStepModel_Precedence pins the model precedence chain (edict 34,
// ling 2): step model > minister model > configured model.
func TestRitualStepModel_Precedence(t *testing.T) {
	t.Run("step model wins over minister model", func(t *testing.T) {
		sess, err := runStepModelSession(t, "stepco/step-model", "minco/min-model", "cfg-model")
		require.NoError(t, err)
		assert.Equal(t, "stepco", sess.Provider)
		assert.Equal(t, "step-model", sess.Model)
	})

	t.Run("minister model wins over configured model", func(t *testing.T) {
		sess, err := runStepModelSession(t, "", "minco/min-model", "cfg-model")
		require.NoError(t, err)
		assert.Equal(t, "minco", sess.Provider)
		assert.Equal(t, "min-model", sess.Model)
	})

	t.Run("no minister model keeps configured model", func(t *testing.T) {
		sess, err := runStepModelSession(t, "", "", "cfg-model")
		require.NoError(t, err)
		assert.Equal(t, "configured", sess.Provider)
		assert.Equal(t, "cfg-model", sess.Model)
	})

	t.Run("step model wins over configured model with no minister model", func(t *testing.T) {
		sess, err := runStepModelSession(t, "stepco/step-model", "", "cfg-model")
		require.NoError(t, err)
		assert.Equal(t, "stepco", sess.Provider)
		assert.Equal(t, "step-model", sess.Model)
	})

	t.Run("invalid step model fails the ritual naming the step", func(t *testing.T) {
		// Pins the error path in executeMinisterStep (edict 34, ling 2):
		// a step `model:` with no slash is a ritual failure naming the step,
		// and the invalid model never partially applies — the session keeps
		// the model it was created with.
		sess, err := runStepModelSession(t, "not-a-model", "", "cfg-model")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `step "step1"`)
		assert.Contains(t, err.Error(), "expected <provider>/<model>")
		require.NotNil(t, sess)
		assert.Equal(t, "configured", sess.Provider)
		assert.Equal(t, "cfg-model", sess.Model)
	})
}

// TestRitualStepModel_ExtraSlashesSplitOnFirst pins that a step `model:` with
// extra slashes splits on the first slash.
func TestRitualStepModel_ExtraSlashesSplitOnFirst(t *testing.T) {
	sess, err := runStepModelSession(t, "openrouter/qwen/qwen3-max", "", "cfg-model")
	require.NoError(t, err)
	assert.Equal(t, "openrouter", sess.Provider)
	assert.Equal(t, "qwen/qwen3-max", sess.Model)
}

// --- Ling 3: clear error for an unconfigured provider at load ---

// fakeConfiguredProvider is an LLMProvider stand-in that reports a fixed
// set of configured providers, mirroring *bifrost.Bifrost's
// GetConfiguredProviders ([]schemas.ModelProvider, error).
type fakeConfiguredProvider struct {
	*mocks.MockProvider
	providers []string
	err       error
}

func (f *fakeConfiguredProvider) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	if f.err != nil {
		return nil, f.err
	}
	providers := make([]schemas.ModelProvider, len(f.providers))
	for i, p := range f.providers {
		providers[i] = schemas.ModelProvider(p)
	}
	return providers, nil
}

func TestValidateMinisterProviders(t *testing.T) {
	defs := []ministers.MinisterDef{
		{ID: ministers.Forge, Model: "anthropic/claude-sonnet-5-5"},
		{ID: ministers.Judge}, // no model — uses the configured provider
	}

	t.Run("configured provider passes", func(t *testing.T) {
		client := &fakeConfiguredProvider{providers: []string{"anthropic", "openai"}}
		assert.NoError(t, ValidateMinisterProviders(client, defs))
	})

	t.Run("unconfigured provider fails naming minister and provider", func(t *testing.T) {
		client := &fakeConfiguredProvider{MockProvider: mocks.NewLLMProvider(), providers: []string{"openai"}}
		err := ValidateMinisterProviders(client, defs)
		require.Error(t, err)
		assert.Contains(t, err.Error(), ministers.Forge)
		assert.Contains(t, err.Error(), "anthropic")
		assert.Contains(t, err.Error(), "not configured")
	})

	t.Run("malformed minister model fails validation naming the minister", func(t *testing.T) {
		// Pins the defensive branch in ValidateMinisterProviders (edict 34):
		// a `model:` that does not parse must never pass validation, even
		// though load-time validateMinisters normally catches it first.
		badDefs := []ministers.MinisterDef{
			{ID: ministers.Forge, Model: "no-slash"},
		}
		client := &fakeConfiguredProvider{MockProvider: mocks.NewLLMProvider(), providers: []string{"anthropic"}}
		err := ValidateMinisterProviders(client, badDefs)
		require.Error(t, err)
		assert.Contains(t, err.Error(), ministers.Forge)
		assert.Contains(t, err.Error(), "expected <provider>/<model>")
	})

	t.Run("nil client is not validated", func(t *testing.T) {
		assert.NoError(t, ValidateMinisterProviders(nil, defs))
	})

	t.Run("client without GetConfiguredProviders is not validated", func(t *testing.T) {
		assert.NoError(t, ValidateMinisterProviders(struct{}{}, defs))
	})
}

// TestConfigureModel_RejectsUnconfiguredMinisterProvider proves the
// end-to-end load-time failure (edict 34, ling 3).
func TestConfigureModel_RejectsUnconfiguredMinisterProvider(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, nil, nil, nil)

	// Forge pinned to a provider the client does not have.
	s.ministerDefs[ministers.Forge] = ministers.MinisterDef{ID: ministers.Forge, Model: "anthropic/claude-sonnet-5-5"}

	client := &fakeConfiguredProvider{MockProvider: mocks.NewLLMProvider(), providers: []string{"openai"}}
	err := s.ConfigureModel(client, &SessionConfig{LLM: config.LLMConfig{Provider: "openai", Model: "gpt"}}, repo.RepoInfo{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), ministers.Forge, "error must name the minister")
	assert.Contains(t, err.Error(), "anthropic", "error must name the provider")
}

// TestConfigureModel_AppliesMinisterModel proves the per-minister model
// cloning (edict 34, ling 2): a minister whose def pins a `model:` gets a
// config with that provider/model; a minister without one gets the
// configured model unchanged.
func TestConfigureModel_AppliesMinisterModel(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, nil, nil, nil)

	s.ministerDefs[ministers.Forge] = ministers.MinisterDef{ID: ministers.Forge, Model: "anthropic/claude-sonnet-5-5"}

	err := s.ConfigureModel(nil, &SessionConfig{LLM: config.LLMConfig{Provider: "openai", Model: "gpt"}}, repo.RepoInfo{})
	require.NoError(t, err)

	forge := s.GetMinister(ministers.Forge)
	require.NotNil(t, forge)
	cfg := forge.GetConfig()
	assert.Equal(t, "anthropic", cfg.Provider, "minister with model runs on it")
	assert.Equal(t, "claude-sonnet-5-5", cfg.Model)

	judge := s.GetMinister(ministers.Judge)
	require.NotNil(t, judge)
	cfg = judge.GetConfig()
	assert.Equal(t, "openai", cfg.Provider, "minister without model uses the configured model")
	assert.Equal(t, "gpt", cfg.Model)
}

// TestPropagateModelToSessions_KeepsMinisterModel is the regression test for
// the Chancellor's blocking veto (e34 review): a live session of a minister
// whose def pins a `model:` must keep that model across a ConfigureModel
// re-run (every daemon handshake / :switch), not be retargeted to the
// configured model.
func TestPropagateModelToSessions_KeepsMinisterModel(t *testing.T) {
	db := setupCourtTestDB(t)
	s := NewCourt(db, nil, nil, nil)

	// Forge pinned to its own model; judge unpinned.
	s.ministerDefs[ministers.Forge] = ministers.MinisterDef{ID: ministers.Forge, Model: "anthropic/claude-sonnet-5-5"}

	require.NoError(t, s.ConfigureModel(nil, &SessionConfig{LLM: config.LLMConfig{Provider: "openai", Model: "gpt"}}, repo.RepoInfo{}))

	// Live sessions on both ministers.
	newSess := func(t *testing.T, m Minister, prov, model string) *Session {
		t.Helper()
		sess, err := NewSession(nil, &SessionConfig{LLM: config.LLMConfig{Provider: prov, Model: model}}, nil, nil, nil, "", m.ID())
		require.NoError(t, err)
		if base, ok := m.(interface{ SetSession(*Session, ...string) }); ok {
			base.SetSession(sess)
		}
		return sess
	}
	forgeSess := newSess(t, s.GetMinister(ministers.Forge), "anthropic", "claude-sonnet-5-5")
	judgeSess := newSess(t, s.GetMinister(ministers.Judge), "openai", "gpt")

	// The re-configure that used to clobber the pinned session.
	require.NoError(t, s.ConfigureModel(nil, &SessionConfig{LLM: config.LLMConfig{Provider: "openai", Model: "gpt-4o"}}, repo.RepoInfo{}))

	assert.Equal(t, "anthropic", forgeSess.Provider, "pinned minister's live session keeps its model")
	assert.Equal(t, "claude-sonnet-5-5", forgeSess.Model)
	assert.Equal(t, "openai", judgeSess.Provider, "unpinned minister's session follows the configured model")
	assert.Equal(t, "gpt-4o", judgeSess.Model)
}

// TestMinisterModelConfig pins the config resolution helper directly.
func TestMinisterModelConfig(t *testing.T) {
	cfg := &SessionConfig{LLM: config.LLMConfig{Provider: "openai", Model: "gpt"}}

	t.Run("def with model overrides provider and model", func(t *testing.T) {
		def := ministers.MinisterDef{ID: ministers.Forge, Model: "anthropic/claude-sonnet-5-5"}
		got := MinisterModelConfig(&def, cfg)
		assert.Equal(t, "anthropic", got.LLM.Provider)
		assert.Equal(t, "claude-sonnet-5-5", got.LLM.Model)
		// The original config is untouched.
		assert.Equal(t, "openai", cfg.LLM.Provider)
	})

	t.Run("def without model keeps configured", func(t *testing.T) {
		def := ministers.MinisterDef{ID: ministers.Forge}
		assert.Same(t, cfg, MinisterModelConfig(&def, cfg))
	})
}

// TestRunLing_MinisterModelConfigApplied pins the ling-ignition wiring
// (edict 34, ling 2, court/ling_ignition.go): a ling session is built from the
// court-level sessionCfg, so a minister whose def pins a `model:` must still
// run on it — and a ling of an unpinned minister must keep the configured
// model. Proven at the provider boundary: the chat request the ling actually
// issues carries the session's provider/model.
func TestRunLing_MinisterModelConfigApplied(t *testing.T) {
	db := setupCourtTestDB(t)
	s, provider, _ := newLingWorktreeCourt(t, db, 56)

	// Forge pinned to its own model; judge unpinned.
	s.ministerDefs = map[string]ministers.MinisterDef{
		ministers.Forge: {ID: ministers.Forge, Model: "anthropic/claude-sonnet-5-5"},
	}

	key := storage.EdictKey{ID: 56, Username: "testuser", Project: "testproject"}
	wtRoot := filepath.Join(s.projectRoot(), worktree.RelPath(56))

	runOne := func(id, ministerID, description string) {
		t.Helper()
		ling := storage.Ling{
			LingID: id, EdictID: 56, Username: "testuser", Project: "testproject",
			Description: description, Status: storage.LingPending, Minister: ministerID,
		}
		require.NoError(t, db.Create(&ling).Error)
		require.NoError(t, s.runLing(context.Background(), key,
			dagUnit{ID: id, Index: 0, Item: id}, wtRoot))
	}

	runOne("ling-model-pinned", ministers.Forge, "pinned task")
	pms := provider.providerModelsSnapshot()
	require.Len(t, pms, 1, "the ling must issue exactly one request")
	assert.Equal(t, "anthropic", pms[0].provider,
		"a ling session of a pinned minister runs on the minister's model")
	assert.Equal(t, "claude-sonnet-5-5", pms[0].model)

	runOne("ling-model-unpinned", ministers.Judge, "unpinned task")
	pms = provider.providerModelsSnapshot()
	require.Len(t, pms, 2)
	assert.Equal(t, "test", pms[1].provider,
		"a ling session of an unpinned minister keeps the configured model")
	assert.Equal(t, "test", pms[1].model)
}
