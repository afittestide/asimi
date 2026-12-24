package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	koanf "github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func skipIfNotCI(t *testing.T) {
	t.Helper()
	if os.Getenv("CI") == "" && os.Getenv("ASIMI_TEST_CI") == "" {
		t.Skip("Skipping test that modifies HOME (set CI=1 or ASIMI_TEST_CI=1 to run)")
	}
}

func TestEscapeTOMLString(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "no escaping needed",
			input:    "simple string",
			expected: "simple string",
		},
		{
			name:     "escape quotes",
			input:    `string with "quotes"`,
			expected: `string with \"quotes\"`,
		},
		{
			name:     "escape backslashes",
			input:    `path\to\file`,
			expected: `path\\to\\file`,
		},
		{
			name:     "escape both quotes and backslashes",
			input:    `path\to\"file"`,
			expected: `path\\to\\\"file\"`,
		},
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := EscapeTOMLString(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestGetEnv(t *testing.T) {
	tests := []struct {
		name     string
		key      string
		fallback string
		envValue string
		setEnv   bool
		expected string
	}{
		{
			name:     "environment variable exists",
			key:      "TEST_VAR_EXISTS",
			fallback: "fallback",
			envValue: "actual_value",
			setEnv:   true,
			expected: "actual_value",
		},
		{
			name:     "environment variable does not exist",
			key:      "TEST_VAR_NOT_EXISTS",
			fallback: "fallback_value",
			envValue: "",
			setEnv:   false,
			expected: "fallback_value",
		},
		{
			name:     "empty environment variable",
			key:      "TEST_VAR_EMPTY",
			fallback: "fallback",
			envValue: "",
			setEnv:   true,
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Clean up before and after
			os.Unsetenv(tt.key)
			defer os.Unsetenv(tt.key)

			if tt.setEnv {
				os.Setenv(tt.key, tt.envValue)
			}

			result := GetEnv(tt.key, tt.fallback)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestSaveConfig(t *testing.T) {
	skipIfNotCI(t)
	tempDir := t.TempDir()

	originalDir, err := os.Getwd()
	require.NoError(t, err)
	defer os.Chdir(originalDir)

	err = os.Chdir(tempDir)
	require.NoError(t, err)

	t.Run("save config falls back to user config", func(t *testing.T) {
		originalHome := os.Getenv("HOME")
		os.Setenv("HOME", tempDir)
		defer os.Setenv("HOME", originalHome)

		cfg := &Config{
			LLM: LLMConfig{
				Model: "gpt-4",
			},
		}

		err := SaveConfig(cfg)
		require.NoError(t, err)

		_, err = os.Stat(".config/asimi")
		assert.NoError(t, err)

		_, err = os.Stat(".config/asimi/asimi.conf")
		assert.NoError(t, err)

		_, err = os.Stat(".agents")
		assert.Error(t, err)
		assert.True(t, os.IsNotExist(err))
	})

	t.Run("save config updates existing file", func(t *testing.T) {
		originalHome := os.Getenv("HOME")
		os.Setenv("HOME", tempDir)
		defer os.Setenv("HOME", originalHome)

		configDir := filepath.Join(tempDir, ".config", "asimi")
		err := os.MkdirAll(configDir, 0755)
		require.NoError(t, err)

		initialContent := `[llm]
provider = "openai"
model = "gpt-3.5-turbo"
`
		err = os.WriteFile(filepath.Join(configDir, "asimi.conf"), []byte(initialContent), 0644)
		require.NoError(t, err)

		cfg := &Config{
			LLM: LLMConfig{
				Provider: "openai",
				Model:    "gpt-4",
			},
		}

		err = SaveConfig(cfg)
		require.NoError(t, err)

		loadedConfig, err := LoadProjectConfig("", true)
		require.NoError(t, err)
		assert.Equal(t, "gpt-4", loadedConfig.LLM.Model)
	})

	t.Run("save config preserves other settings", func(t *testing.T) {
		originalHome := os.Getenv("HOME")
		os.Setenv("HOME", tempDir)
		defer os.Setenv("HOME", originalHome)

		envVars := []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY"}
		originalEnvs := make(map[string]string)
		for _, env := range envVars {
			originalEnvs[env] = os.Getenv(env)
			os.Unsetenv(env)
		}
		defer func() {
			for env, val := range originalEnvs {
				if val != "" {
					os.Setenv(env, val)
				}
			}
		}()

		configDir := filepath.Join(tempDir, ".config", "asimi")
		err := os.MkdirAll(configDir, 0755)
		require.NoError(t, err)

		initialContent := `[llm]
provider = "openai"
model = "gpt-3.5-turbo"
api_key = "test-key"

[history]
enabled = true
max_sessions = 50
`
		err = os.WriteFile(filepath.Join(configDir, "asimi.conf"), []byte(initialContent), 0644)
		require.NoError(t, err)

		cfg := &Config{
			LLM: LLMConfig{
				Provider: "openai",
				Model:    "gpt-4",
			},
		}

		err = SaveConfig(cfg)
		require.NoError(t, err)

		loadedConfig, err := LoadProjectConfig("", true)
		require.NoError(t, err)
		assert.Equal(t, "gpt-4", loadedConfig.LLM.Model)
		assert.Equal(t, "openai", loadedConfig.LLM.Provider)
		assert.True(t, loadedConfig.History.Enabled)
		assert.Equal(t, 50, loadedConfig.History.MaxSessions)
	})
}

func TestSetProjectConfig(t *testing.T) {
	tempDir := t.TempDir()

	t.Run("creates directory and file if not exists", func(t *testing.T) {
		err := SetProjectConfig(tempDir, "session", "agents_file", "CLAUDE.md")
		require.NoError(t, err)

		agentsDir := filepath.Join(tempDir, ".agents")
		_, err = os.Stat(agentsDir)
		assert.NoError(t, err)

		content, err := os.ReadFile(filepath.Join(tempDir, ".agents", "asimi.conf"))
		require.NoError(t, err)
		assert.Contains(t, string(content), `agents_file = "CLAUDE.md"`)
	})

	t.Run("updates existing file preserving other settings", func(t *testing.T) {
		agentsDir := filepath.Join(tempDir, "preserve_test", ".agents")
		err := os.MkdirAll(agentsDir, 0o755)
		require.NoError(t, err)

		initialContent := `[llm]
provider = "openai"
model = "gpt-4"

[session]
enabled = true
`
		confPath := filepath.Join(agentsDir, "asimi.conf")
		err = os.WriteFile(confPath, []byte(initialContent), 0o644)
		require.NoError(t, err)

		projectRoot := filepath.Join(tempDir, "preserve_test")
		err = SetProjectConfig(projectRoot, "session", "agents_file", "CLAUDE.md")
		require.NoError(t, err)

		content, err := os.ReadFile(confPath)
		require.NoError(t, err)
		contentStr := string(content)

		assert.Contains(t, contentStr, `agents_file = "CLAUDE.md"`)
		assert.Contains(t, contentStr, `provider = "openai"`)
		assert.Contains(t, contentStr, `model = "gpt-4"`)
		assert.Contains(t, contentStr, `enabled = true`)
	})

	t.Run("errors on odd number of key-value args", func(t *testing.T) {
		err := SetProjectConfig(tempDir, "session", "agents_file")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "even number")
	})
}

func TestEnsureUserConfigExists(t *testing.T) {
	t.Run("creates config file on first run", func(t *testing.T) {
		tempHome := t.TempDir()
		originalHome := os.Getenv("HOME")
		os.Setenv("HOME", tempHome)
		defer os.Setenv("HOME", originalHome)

		configPath := filepath.Join(tempHome, ".config", "asimi", "asimi.conf")
		_, err := os.Stat(configPath)
		require.True(t, os.IsNotExist(err), "Config should not exist before test")

		created, err := EnsureUserConfigExists()
		require.NoError(t, err)
		assert.True(t, created, "Should return true when config is created")

		_, err = os.Stat(configPath)
		require.NoError(t, err, "Config file should exist after EnsureUserConfigExists")

		content, err := os.ReadFile(configPath)
		require.NoError(t, err)
		assert.Contains(t, string(content), "# Asimi Configuration File")
		assert.Contains(t, string(content), "[llm]")
	})

	t.Run("returns false when config already exists", func(t *testing.T) {
		tempHome := t.TempDir()
		originalHome := os.Getenv("HOME")
		os.Setenv("HOME", tempHome)
		defer os.Setenv("HOME", originalHome)

		configDir := filepath.Join(tempHome, ".config", "asimi")
		err := os.MkdirAll(configDir, 0755)
		require.NoError(t, err)

		configPath := filepath.Join(configDir, "asimi.conf")
		existingContent := "[llm]\nprovider = \"anthropic\"\n"
		err = os.WriteFile(configPath, []byte(existingContent), 0644)
		require.NoError(t, err)

		created, err := EnsureUserConfigExists()
		require.NoError(t, err)
		assert.False(t, created, "Should return false when config already exists")

		content, err := os.ReadFile(configPath)
		require.NoError(t, err)
		assert.Equal(t, existingContent, string(content), "Existing config should not be modified")
	})

	t.Run("creates directory if it doesn't exist", func(t *testing.T) {
		tempHome := t.TempDir()
		originalHome := os.Getenv("HOME")
		os.Setenv("HOME", tempHome)
		defer os.Setenv("HOME", originalHome)

		configDir := filepath.Join(tempHome, ".config", "asimi")
		_, err := os.Stat(configDir)
		require.True(t, os.IsNotExist(err), "Config directory should not exist before test")

		created, err := EnsureUserConfigExists()
		require.NoError(t, err)
		assert.True(t, created)

		_, err = os.Stat(configDir)
		require.NoError(t, err, "Config directory should exist after EnsureUserConfigExists")
	})
}

// =============================================================================
// LoadProjectConfig Tests
// =============================================================================

func TestLoadProjectConfig_DefaultsOnly(t *testing.T) {
	// When no user or project config exists, defaults should be returned.
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	// Should have the built-in defaults
	assert.True(t, cfg.Session.Enabled)
	assert.Equal(t, 300, cfg.LLM.RequestTimeoutSeconds)
	assert.Equal(t, 600, cfg.LLM.StreamIdleTimeoutSeconds)
	assert.Equal(t, 3, cfg.LLM.MaxRetries)
	assert.Equal(t, 100*time.Millisecond, cfg.UI.TickInterval)
	// The loader must read the shared constant, not a second literal: a
	// loader-only drift would leave the TUI fallback on a different tick with
	// every test still green (the drift edict 1159 exists to remove).
	assert.Equal(t, DefaultCommandTimerInterval, cfg.UI.CommandTimerInterval,
		"the loaded default must be the shared stopwatch constant")
}

// TestLoadProjectConfig_EnvOverridesModel verifies that ASIMI_MODEL and
// ASIMI_PROVIDER take precedence over config-file [llm] values.
func TestLoadProjectConfig_EnvOverridesModel(t *testing.T) {
	skipIfNotCI(t)
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	// User config sets provider/model; env overrides should win.
	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	userConfig := `[llm]
provider = "anthropic"
model = "claude-sonnet-4-20250514"
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userConfig), 0o644))

	origModel := os.Getenv("ASIMI_MODEL")
	origProvider := os.Getenv("ASIMI_PROVIDER")
	defer os.Setenv("ASIMI_MODEL", origModel)
	defer os.Setenv("ASIMI_PROVIDER", origProvider)
	os.Setenv("ASIMI_MODEL", "gpt-4o")
	os.Setenv("ASIMI_PROVIDER", "openai")

	projectDir := t.TempDir()
	cfg, err := LoadProjectConfig(projectDir, true)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, "gpt-4o", cfg.LLM.Model, "ASIMI_MODEL should override config file")
	assert.Equal(t, "openai", cfg.LLM.Provider, "ASIMI_PROVIDER should override config file")
	// The overridden provider drives API-key resolution.
	assert.Equal(t, os.Getenv("OPENAI_API_KEY"), cfg.LLM.APIKey)
}

// TestLoadProjectConfig_EnvEmptyLeavesConfig verifies that an unset/empty
// ASIMI_MODEL or ASIMI_PROVIDER does not clobber config-file values.
func TestLoadProjectConfig_EnvEmptyLeavesConfig(t *testing.T) {
	skipIfNotCI(t)
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	userConfig := `[llm]
provider = "anthropic"
model = "claude-sonnet-4-20250514"
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userConfig), 0o644))

	origModel := os.Getenv("ASIMI_MODEL")
	origProvider := os.Getenv("ASIMI_PROVIDER")
	defer os.Setenv("ASIMI_MODEL", origModel)
	defer os.Setenv("ASIMI_PROVIDER", origProvider)
	os.Unsetenv("ASIMI_MODEL")
	os.Unsetenv("ASIMI_PROVIDER")

	projectDir := t.TempDir()
	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, "anthropic", cfg.LLM.Provider)
	assert.Equal(t, "claude-sonnet-4-20250514", cfg.LLM.Model)
}

// TestLoadProjectConfig_ReasoningEffort verifies that reasoning_effort is
// parsed from config and defaults to empty (provider default) when unset.
func TestLoadProjectConfig_ReasoningEffort(t *testing.T) {
	skipIfNotCI(t)
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	userConfig := `[llm]
reasoning_effort = "low"
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userConfig), 0o644))

	origEffort := os.Getenv("ASIMI_REASONING_EFFORT")
	defer os.Setenv("ASIMI_REASONING_EFFORT", origEffort)
	os.Unsetenv("ASIMI_REASONING_EFFORT")

	projectDir := t.TempDir()
	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, "low", cfg.LLM.ReasoningEffort, "config file reasoning_effort should be parsed")

	// Unset config should default to empty (provider default).
	os.Remove(filepath.Join(userConfigDir, "asimi.conf"))
	cfg, err = LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, "", cfg.LLM.ReasoningEffort, "unset reasoning_effort should default to empty")
}

// TestLoadProjectConfig_EnvOverridesReasoningEffort verifies that
// ASIMI_REASONING_EFFORT takes precedence over the config file value.
func TestLoadProjectConfig_EnvOverridesReasoningEffort(t *testing.T) {
	skipIfNotCI(t)
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	userConfig := `[llm]
reasoning_effort = "low"
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userConfig), 0o644))

	origEffort := os.Getenv("ASIMI_REASONING_EFFORT")
	defer os.Setenv("ASIMI_REASONING_EFFORT", origEffort)
	os.Setenv("ASIMI_REASONING_EFFORT", "high")

	projectDir := t.TempDir()
	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, "high", cfg.LLM.ReasoningEffort, "ASIMI_REASONING_EFFORT should override config file")
}

// TestLoadProjectConfig_InvalidReasoningEffort verifies that a
// reasoning_effort outside empty|low|medium|high is rejected.
func TestLoadProjectConfig_InvalidReasoningEffort(t *testing.T) {
	skipIfNotCI(t)
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	userConfig := `[llm]
reasoning_effort = "turbo"
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userConfig), 0o644))

	projectDir := t.TempDir()
	_, err := LoadProjectConfig(projectDir, false)
	require.Error(t, err, "invalid reasoning_effort should be rejected")
	assert.Contains(t, err.Error(), "reasoning_effort")
}

// TestValidateReasoningEffort verifies the shared validator accepts the valid
// values (including empty for provider default) and rejects everything else.
// It is used by the config loader and the CLI/handshake merge points.
func TestValidateReasoningEffort(t *testing.T) {
	// Valid values
	for _, v := range []string{"", "low", "medium", "high"} {
		require.NoError(t, ValidateReasoningEffort(v), "value %q should be valid", v)
	}
	// Invalid values
	for _, v := range []string{"turbo", "Low", "HIGH", "medium ", "auto", "  "} {
		require.Error(t, ValidateReasoningEffort(v), "value %q should be rejected", v)
	}
}

func TestLoadProjectConfig_ProjectOverridesDefaults(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))

	projectConfig := `[llm]
provider = "openai"
model = "gpt-4o"

[session]
agents_file = "CLAUDE.md"
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, "openai", cfg.LLM.Provider)
	assert.Equal(t, "gpt-4o", cfg.LLM.Model)
	assert.Equal(t, "CLAUDE.md", cfg.Session.AgentsFile)
	// Defaults should still be present for unoverridden fields
	assert.True(t, cfg.Session.Enabled)
}

// TestLoadProjectConfig_TickInterval verifies that [ui] tick_interval
// can be overridden from the project config and defaults otherwise.
func TestLoadProjectConfig_TickInterval(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))

	projectConfig := `[ui]
tick_interval = "250ms"
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, 250*time.Millisecond, cfg.UI.TickInterval)
}

// TestLoadProjectConfig_CommandTimerInterval verifies that [ui]
// command_timer_interval can be overridden from the project config.
func TestLoadProjectConfig_CommandTimerInterval(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))

	projectConfig := `[ui]
command_timer_interval = "500ms"
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, 500*time.Millisecond, cfg.UI.CommandTimerInterval)
}

// TestLoadProjectConfig_Fancy verifies that ui.fancy defaults to true when
// unset and unmarshals to false when explicitly disabled in config.
func TestLoadProjectConfig_Fancy(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	t.Run("default is true when unset", func(t *testing.T) {
		projectDir := t.TempDir()

		cfg, err := LoadProjectConfig(projectDir, false)
		require.NoError(t, err)
		require.NotNil(t, cfg)

		assert.True(t, cfg.UI.Fancy)
	})

	t.Run("fancy = false in config file", func(t *testing.T) {
		projectDir := t.TempDir()
		agentsDir := filepath.Join(projectDir, ".agents")
		require.NoError(t, os.MkdirAll(agentsDir, 0o755))

		projectConfig := `[ui]
fancy = false
`
		require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

		cfg, err := LoadProjectConfig(projectDir, false)
		require.NoError(t, err)
		require.NotNil(t, cfg)

		assert.False(t, cfg.UI.Fancy)
	})
}

func TestLoadProjectConfig_UserConfigPlusProjectOverride(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	// User-level config
	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	userConfig := `[llm]
provider = "anthropic"
model = "claude-sonnet-4-20250514"
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userConfig), 0o644))

	// Project-level config overrides model only
	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))
	projectConfig := `[llm]
model = "claude-opus-4"
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	// User config sets provider, project config overrides model
	assert.Equal(t, "anthropic", cfg.LLM.Provider)
	assert.Equal(t, "claude-opus-4", cfg.LLM.Model)
}

func TestLoadProjectConfig_NoEnvVarResolution(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	// Set env var that resolveAPIKeys would pick up
	os.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	defer os.Unsetenv("ANTHROPIC_API_KEY")

	projectDir := t.TempDir()

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	// LoadProjectConfig should NOT resolve API keys from env vars
	assert.Empty(t, cfg.LLM.APIKey)
	assert.Empty(t, cfg.LLM.Provider)
}

func TestDefaultConfContent_SurfacesCacheVolumes(t *testing.T) {
	content := DefaultConfContent()
	// A config field with no template entry is a bad-boy-scout violation
	// (the e966 prior-rejection finding): the cache_volumes block must be
	// present in the embedded template.
	if !strings.Contains(content, "cache_volumes") {
		t.Error("default.conf must surface cache_volumes")
	}
	if !strings.Contains(content, "#destination = \"/go/pkg/mod\"") {
		t.Error("default.conf must show the module-cache destination example")
	}
}

func TestLoadProjectConfig_CacheVolumesDefault(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	cfg, err := LoadProjectConfig(t.TempDir(), false)
	require.NoError(t, err)
	assert.Equal(t, DefaultCacheVolumes(), cfg.Sandbox.CacheVolumes)
}

func TestLoadProjectConfig_CacheVolumesOverride(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))
	projectConfig := "[[sandbox.cache_volumes]]\nsource = \"asimi-gomodcache-<slug>\"\ndestination = \"/go/pkg/mod\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.Len(t, cfg.Sandbox.CacheVolumes, 1)
	assert.Equal(t, "/go/pkg/mod", cfg.Sandbox.CacheVolumes[0].Destination)
}

func TestLoadProjectConfig_SandboxFromProjectConfig(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))
	projectConfig := `[sandbox]
run_on_host = ["^kubectl\\s"]
safe_run_on_host = ["^kubectl\\s+get"]
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, []string{`^kubectl\s`}, cfg.Sandbox.RunOnHost)
	assert.Equal(t, []string{`^kubectl\s+get`}, cfg.Sandbox.SafeRunOnHost)
}

func TestLoadProjectConfig_IgnoreCopyGlobs(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))
	projectConfig := `[sandbox]
ignore_copy_globs = [".env", "config/*.local"]
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, []string{".env", "config/*.local"}, cfg.Sandbox.IgnoreCopyGlobs)
}

// An absent ignore_copy_globs key must fall back to the safe built-in set.
func TestLoadProjectConfig_IgnoreCopyGlobsDefault(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	cfg, err := LoadProjectConfig(t.TempDir(), false)
	require.NoError(t, err)
	assert.Equal(t, DefaultIgnoreCopyGlobs(), cfg.Sandbox.IgnoreCopyGlobs)
}

func TestLoadProjectConfig_ResolveKeysTrue(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	// User config sets provider but no API key
	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	userConfig := `[llm]
provider = "anthropic"
model = "claude-sonnet-4-20250514"
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userConfig), 0o644))

	// Set the env var that resolveAPIKeys picks up
	os.Setenv("ANTHROPIC_API_KEY", "sk-ant-resolved")
	defer os.Unsetenv("ANTHROPIC_API_KEY")

	projectDir := t.TempDir()

	cfg, err := LoadProjectConfig(projectDir, true)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	// With resolveKeys=true, the env key should be populated
	assert.Equal(t, "anthropic", cfg.LLM.Provider)
	assert.Equal(t, "sk-ant-resolved", cfg.LLM.APIKey)
}

func TestLoadProjectConfig_ResolveKeysFalse(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	// User config sets provider but no API key
	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	userConfig := `[llm]
provider = "anthropic"
model = "claude-sonnet-4-20250514"
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userConfig), 0o644))

	// Set the env var that resolveAPIKeys would pick up
	os.Setenv("ANTHROPIC_API_KEY", "sk-ant-resolved")
	defer os.Unsetenv("ANTHROPIC_API_KEY")

	projectDir := t.TempDir()

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	// With resolveKeys=false, the env key should NOT be populated
	assert.Equal(t, "anthropic", cfg.LLM.Provider)
	assert.Empty(t, cfg.LLM.APIKey)
}

func TestLoadProjectConfig_SessionEnabledDefault(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	// User config has [session] section but no enabled key
	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	userConfig := `[session]
max_sessions = 20
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userConfig), 0o644))

	projectDir := t.TempDir()

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	// session.enabled should default to true even though [session] exists without it
	assert.True(t, cfg.Session.Enabled)
	assert.Equal(t, 20, cfg.Session.MaxSessions)
}

func TestLoadProjectConfig_SessionRetentionZeroDisables(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)

	// 1. Omitted keys keep defaults: max_sessions = 0, max_age_days = 30.
	cfg, err := LoadProjectConfig(t.TempDir(), false)
	require.NoError(t, err)
	assert.Equal(t, 0, cfg.Session.MaxSessions)
	assert.Equal(t, 30, cfg.Session.MaxAgeDays)

	// 2. Explicit 0 for both keys is preserved (disables both limits).
	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	userConfig := `[session]
max_sessions = 0
max_age_days = 0
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userConfig), 0o644))

	cfg, err = LoadProjectConfig(t.TempDir(), false)
	require.NoError(t, err)
	assert.Equal(t, 0, cfg.Session.MaxSessions)
	assert.Equal(t, 0, cfg.Session.MaxAgeDays)

	// 3. Project config explicit 0 overrides positive user config values.
	userPositive := `[session]
max_sessions = 10
max_age_days = 15
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userPositive), 0o644))

	projectDir := t.TempDir()
	projectAgentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(projectAgentsDir, 0o755))
	projectZero := `[session]
max_sessions = 0
max_age_days = 0
`
	require.NoError(t, os.WriteFile(filepath.Join(projectAgentsDir, "asimi.conf"), []byte(projectZero), 0o644))

	cfg, err = LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	assert.Equal(t, 0, cfg.Session.MaxSessions)
	assert.Equal(t, 0, cfg.Session.MaxAgeDays)
}

func TestLoadProjectConfig_EmptyProjectRoot(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	// User config sets some values
	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	userConfig := `[llm]
provider = "anthropic"
model = "claude-sonnet-4-20250514"
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userConfig), 0o644))

	// Empty projectRoot — should skip project layer without error
	cfg, err := LoadProjectConfig("", false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	// User-level config should still be loaded
	assert.Equal(t, "anthropic", cfg.LLM.Provider)
	assert.Equal(t, "claude-sonnet-4-20250514", cfg.LLM.Model)
}

// =============================================================================
// TOML Comment Preservation Tests
// =============================================================================

func TestFindTOMLSectionBounds(t *testing.T) {
	tests := []struct {
		name        string
		content     string
		section     string
		expectStart int
		expectEnd   int
		expectFound bool
	}{
		{
			name: "find section in middle",
			content: `[storage]
path = "/data"

[llm]
provider = "openai"
model = "gpt-4"

[history]
enabled = true`,
			section:     "llm",
			expectStart: 3,
			expectEnd:   7,
			expectFound: true,
		},
		{
			name: "find first section",
			content: `[llm]
provider = "openai"

[history]
enabled = true`,
			section:     "llm",
			expectStart: 0,
			expectEnd:   3,
			expectFound: true,
		},
		{
			name: "find last section",
			content: `[llm]
provider = "openai"

[history]
enabled = true`,
			section:     "history",
			expectStart: 3,
			expectEnd:   5,
			expectFound: true,
		},
		{
			name: "section not found",
			content: `[llm]
provider = "openai"`,
			section:     "history",
			expectStart: -1,
			expectEnd:   2,
			expectFound: false,
		},
		{
			name:        "empty content",
			content:     "",
			section:     "llm",
			expectStart: -1,
			expectEnd:   1,
			expectFound: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := strings.Split(tt.content, "\n")
			start, end, found := FindTOMLSectionBounds(lines, tt.section)
			assert.Equal(t, tt.expectFound, found, "found mismatch")
			if found {
				assert.Equal(t, tt.expectStart, start, "start mismatch")
				assert.Equal(t, tt.expectEnd, end, "end mismatch")
			}
		})
	}
}

func TestUpdateTOMLValue(t *testing.T) {
	tests := []struct {
		name              string
		content           string
		section           string
		key               string
		newValue          string
		expectFound       bool
		expectContains    []string
		expectNotContains []string
	}{
		{
			name: "update existing value",
			content: `[llm]
provider = "openai"
model = "gpt-3.5"`,
			section:           "llm",
			key:               "model",
			newValue:          "gpt-4",
			expectFound:       true,
			expectContains:    []string{`model = "gpt-4"`},
			expectNotContains: []string{`model = "gpt-3.5"`},
		},
		{
			name: "preserve inline comment",
			content: `[llm]
provider = "openai" # the provider
model = "gpt-3.5"`,
			section:        "llm",
			key:            "provider",
			newValue:       "anthropic",
			expectFound:    true,
			expectContains: []string{`provider = "anthropic" # the provider`},
		},
		{
			name: "preserve full-line comments",
			content: `[llm]
# This is the provider setting
provider = "openai"
# This is the model setting
model = "gpt-3.5"`,
			section:     "llm",
			key:         "provider",
			newValue:    "anthropic",
			expectFound: true,
			expectContains: []string{
				"# This is the provider setting",
				`provider = "anthropic"`,
				"# This is the model setting",
			},
		},
		{
			name: "key not found in section",
			content: `[llm]
provider = "openai"`,
			section:     "llm",
			key:         "model",
			newValue:    "gpt-4",
			expectFound: false,
		},
		{
			name: "section not found",
			content: `[storage]
path = "/data"`,
			section:     "llm",
			key:         "provider",
			newValue:    "openai",
			expectFound: false,
		},
		{
			name: "update value with special characters",
			content: `[llm]
api_key = "old-key"`,
			section:        "llm",
			key:            "api_key",
			newValue:       `new-key-with-"quotes"`,
			expectFound:    true,
			expectContains: []string{`api_key = "new-key-with-\"quotes\""`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, found := UpdateTOMLValue(tt.content, tt.section, tt.key, tt.newValue)
			assert.Equal(t, tt.expectFound, found)
			for _, s := range tt.expectContains {
				assert.Contains(t, result, s)
			}
			for _, s := range tt.expectNotContains {
				assert.NotContains(t, result, s)
			}
		})
	}
}

func TestInsertTOMLValue(t *testing.T) {
	tests := []struct {
		name           string
		content        string
		section        string
		key            string
		value          string
		expectContains []string
	}{
		{
			name: "insert into existing section",
			content: `[llm]
provider = "openai"`,
			section: "llm",
			key:     "model",
			value:   "gpt-4",
			expectContains: []string{
				`provider = "openai"`,
				`model = "gpt-4"`,
			},
		},
		{
			name: "insert preserves comments",
			content: `[llm]
# Provider setting
provider = "openai"

[history]
enabled = true`,
			section: "llm",
			key:     "model",
			value:   "gpt-4",
			expectContains: []string{
				"# Provider setting",
				`provider = "openai"`,
				`model = "gpt-4"`,
				"[history]",
			},
		},
		{
			name: "section not found returns unchanged",
			content: `[storage]
path = "/data"`,
			section: "llm",
			key:     "provider",
			value:   "openai",
			expectContains: []string{
				"[storage]",
				`path = "/data"`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := InsertTOMLValue(tt.content, tt.section, tt.key, tt.value)
			for _, s := range tt.expectContains {
				assert.Contains(t, result, s)
			}
		})
	}
}

func TestRemoveTOMLKey(t *testing.T) {
	tests := []struct {
		name              string
		content           string
		section           string
		key               string
		expectContains    []string
		expectNotContains []string
	}{
		{
			name: "remove existing key",
			content: `[llm]
provider = "openai"
api_key = "secret"
model = "gpt-4"`,
			section: "llm",
			key:     "api_key",
			expectContains: []string{
				`provider = "openai"`,
				`model = "gpt-4"`,
			},
			expectNotContains: []string{
				"api_key",
				"secret",
			},
		},
		{
			name: "remove preserves surrounding comments",
			content: `[llm]
# Provider setting
provider = "openai"
# API key (to be removed)
api_key = "secret"
# Model setting
model = "gpt-4"`,
			section: "llm",
			key:     "api_key",
			expectContains: []string{
				"# Provider setting",
				`provider = "openai"`,
				"# API key (to be removed)",
				"# Model setting",
				`model = "gpt-4"`,
			},
			expectNotContains: []string{
				`api_key = "secret"`,
			},
		},
		{
			name: "key not found returns unchanged",
			content: `[llm]
provider = "openai"`,
			section: "llm",
			key:     "api_key",
			expectContains: []string{
				`provider = "openai"`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := RemoveTOMLKey(tt.content, tt.section, tt.key)
			for _, s := range tt.expectContains {
				assert.Contains(t, result, s)
			}
			for _, s := range tt.expectNotContains {
				assert.NotContains(t, result, s)
			}
		})
	}
}

func TestEnsureTOMLSection(t *testing.T) {
	tests := []struct {
		name           string
		content        string
		section        string
		expectContains []string
	}{
		{
			name: "section already exists",
			content: `[llm]
provider = "openai"`,
			section: "llm",
			expectContains: []string{
				"[llm]",
				`provider = "openai"`,
			},
		},
		{
			name:    "add new section to empty content",
			content: "",
			section: "llm",
			expectContains: []string{
				"[llm]",
			},
		},
		{
			name: "add new section to existing content",
			content: `[storage]
path = "/data"`,
			section: "llm",
			expectContains: []string{
				"[storage]",
				`path = "/data"`,
				"[llm]",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := EnsureTOMLSection(tt.content, tt.section)
			for _, s := range tt.expectContains {
				assert.Contains(t, result, s)
			}
		})
	}
}

func TestUpdateOrInsertTOMLValue(t *testing.T) {
	tests := []struct {
		name           string
		content        string
		section        string
		key            string
		value          string
		expectContains []string
	}{
		{
			name: "update existing key",
			content: `[llm]
provider = "openai"`,
			section: "llm",
			key:     "provider",
			value:   "anthropic",
			expectContains: []string{
				`provider = "anthropic"`,
			},
		},
		{
			name: "insert new key in existing section",
			content: `[llm]
provider = "openai"`,
			section: "llm",
			key:     "model",
			value:   "gpt-4",
			expectContains: []string{
				`provider = "openai"`,
				`model = "gpt-4"`,
			},
		},
		{
			name:    "create section and insert key",
			content: "",
			section: "llm",
			key:     "provider",
			value:   "openai",
			expectContains: []string{
				"[llm]",
				`provider = "openai"`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := UpdateOrInsertTOMLValue(tt.content, tt.section, tt.key, tt.value)
			for _, s := range tt.expectContains {
				assert.Contains(t, result, s)
			}
		})
	}
}

func TestSaveConfigPreservesComments(t *testing.T) {
	skipIfNotCI(t)
	tempDir := t.TempDir()

	originalDir, err := os.Getwd()
	require.NoError(t, err)
	defer os.Chdir(originalDir)

	err = os.Chdir(tempDir)
	require.NoError(t, err)

	t.Run("preserves comments when updating", func(t *testing.T) {
		originalHome := os.Getenv("HOME")
		os.Setenv("HOME", tempDir)
		defer os.Setenv("HOME", originalHome)

		configDir := filepath.Join(tempDir, ".config", "asimi")
		err := os.MkdirAll(configDir, 0755)
		require.NoError(t, err)

		initialContent := `# Project configuration
# This file configures the LLM settings

[llm]
# The LLM provider to use
provider = "openai"
# The model name
model = "gpt-3.5-turbo" # default model

[history]
# Enable history tracking
enabled = true
`
		err = os.WriteFile(filepath.Join(configDir, "asimi.conf"), []byte(initialContent), 0644)
		require.NoError(t, err)

		cfg := &Config{
			LLM: LLMConfig{
				Provider: "anthropic",
				Model:    "claude-3-opus",
			},
		}

		err = SaveConfig(cfg)
		require.NoError(t, err)

		content, err := os.ReadFile(filepath.Join(configDir, "asimi.conf"))
		require.NoError(t, err)
		contentStr := string(content)

		assert.Contains(t, contentStr, "# Project configuration")
		assert.Contains(t, contentStr, "# This file configures the LLM settings")
		assert.Contains(t, contentStr, "# The LLM provider to use")
		assert.Contains(t, contentStr, "# The model name")
		assert.Contains(t, contentStr, "# Enable history tracking")

		assert.Contains(t, contentStr, `provider = "anthropic"`)
		assert.Contains(t, contentStr, `model = "claude-3-opus"`)

		assert.Contains(t, contentStr, "[history]")
		assert.Contains(t, contentStr, "enabled = true")
	})

	t.Run("preserves inline comments", func(t *testing.T) {
		originalHome := os.Getenv("HOME")
		os.Setenv("HOME", tempDir)
		defer os.Setenv("HOME", originalHome)

		configDir := filepath.Join(tempDir, ".config", "asimi")
		err := os.MkdirAll(configDir, 0755)
		require.NoError(t, err)

		initialContent := `[llm]
provider = "openai" # cloud provider
model = "gpt-3.5" # fast model
`
		err = os.WriteFile(filepath.Join(configDir, "asimi.conf"), []byte(initialContent), 0644)
		require.NoError(t, err)

		cfg := &Config{
			LLM: LLMConfig{
				Provider: "anthropic",
				Model:    "claude-3",
			},
		}

		err = SaveConfig(cfg)
		require.NoError(t, err)

		content, err := os.ReadFile(filepath.Join(configDir, "asimi.conf"))
		require.NoError(t, err)
		contentStr := string(content)

		assert.Contains(t, contentStr, `provider = "anthropic" # cloud provider`)
		assert.Contains(t, contentStr, `model = "claude-3" # fast model`)
	})
}

func TestEnsureProjectConfig(t *testing.T) {
	t.Run("creates .agents/asimi.conf when not present", func(t *testing.T) {
		projectRoot := t.TempDir()

		err := EnsureProjectConfig(projectRoot)
		require.NoError(t, err)

		confPath := filepath.Join(projectRoot, ".agents", "asimi.conf")
		data, err := os.ReadFile(confPath)
		require.NoError(t, err)
		assert.NotEmpty(t, data, "config file should have content from embedded template")
	})

	t.Run("does not overwrite existing file", func(t *testing.T) {
		projectRoot := t.TempDir()
		agentsDir := filepath.Join(projectRoot, ".agents")
		require.NoError(t, os.MkdirAll(agentsDir, 0o755))

		existing := []byte("existing = true\n")
		confPath := filepath.Join(agentsDir, "asimi.conf")
		require.NoError(t, os.WriteFile(confPath, existing, 0o644))

		err := EnsureProjectConfig(projectRoot)
		require.NoError(t, err)

		data, err := os.ReadFile(confPath)
		require.NoError(t, err)
		assert.Equal(t, existing, data, "should not overwrite existing config")
	})

	t.Run("creates .agents directory if missing", func(t *testing.T) {
		projectRoot := t.TempDir()

		err := EnsureProjectConfig(projectRoot)
		require.NoError(t, err)

		info, err := os.Stat(filepath.Join(projectRoot, ".agents"))
		require.NoError(t, err)
		assert.True(t, info.IsDir())
	})
}

func TestDefaultConfContent_ReferencesCorrectPaths(t *testing.T) {
	content := DefaultConfContent()

	// The embedded default.conf must reference the actual config file paths
	// used by LoadProjectConfig — not stale names.
	assert.Contains(t, content, "~/.config/asimi/asimi.conf",
		"comment must reference user config path used by LoadProjectConfig")
	assert.Contains(t, content, ".agents/asimi.conf",
		"comment must reference project config path used by LoadProjectConfig")

	// The ASIMI_* env var loading layer was removed; the comment must not claim it exists.
	assert.NotContains(t, content, "ASIMI_*",
		"comment must not reference removed ASIMI_* env var layer")

	// Stale file extensions must not appear.
	assert.NotContains(t, content, "conf.toml",
		"comment must not reference stale conf.toml filename")
	assert.NotContains(t, content, "asimi.toml",
		"comment must not reference stale asimi.toml filename")
}

// =============================================================================
// LoadProjectConfig: missing vs malformed config
// =============================================================================

func TestLoadProjectConfig_MissingUserConfig_UsesDefaults(t *testing.T) {
	// No user config file exists — should return defaults without error.
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	cfg, err := LoadProjectConfig("", false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	// Defaults should be present
	assert.True(t, cfg.Session.Enabled)
	assert.Equal(t, 300, cfg.LLM.RequestTimeoutSeconds)
}

func TestLoadProjectConfig_MalformedUserConfig_ReturnsError(t *testing.T) {
	// A broken user config (duplicate TOML key) must return an error,
	// not silently fall back to defaults.
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	malformed := `[llm]
provider = "openai"
provider = "anthropic"
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(malformed), 0o644))

	_, err := LoadProjectConfig("", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "asimi.conf")
}

func TestLoadProjectConfig_MalformedProjectConfig_ReturnsError(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))
	malformed := `[llm]
provider = "openai"
provider = "anthropic"
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(malformed), 0o644))

	_, err := LoadProjectConfig(projectDir, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "asimi.conf")
}

// TestDefaultConf_ProviderIsEmpty verifies that the embedded default.conf
// template has provider commented out as empty string, matching DefaultConfig()
// which leaves Provider as "". This prevents user confusion: the old template
// had #provider = "anthropic" which didn't match the runtime default.
func TestDefaultConf_ProviderIsEmpty(t *testing.T) {
	content := DefaultConfContent()

	// The provider line should be commented out with an empty value
	assert.Contains(t, content, `# provider = `,
		"default.conf must have provider = \"\" (matching DefaultConfig), not a hardcoded provider name")

	// Must NOT contain the old contradictory default
	assert.NotContains(t, content, `#provider = "anthropic"`,
		"default.conf must not default provider to anthropic — DefaultConfig leaves it empty")
}

// =============================================================================
// ValidateConfigFile Tests
// =============================================================================

func TestValidateConfigFile_ValidFile(t *testing.T) {
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "valid.conf")
	require.NoError(t, os.WriteFile(path, []byte(`[llm]
provider = "openai"
model = "gpt-4"
`), 0o644))

	err := ValidateConfigFile(path)
	assert.NoError(t, err)
}

func TestValidateConfigFile_FileDoesNotExist(t *testing.T) {
	err := ValidateConfigFile("/nonexistent/path/to/config.conf")
	assert.NoError(t, err, "missing config file should not be an error")
}

func TestValidateConfigFile_SyntaxError_RichDiagnostic(t *testing.T) {
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "bad.conf")

	// Unclosed quoted string — a classic TOML syntax error
	malformed := `[llm]
provider = "anthropic
model = "claude-sonnet-4"
`
	require.NoError(t, os.WriteFile(path, []byte(malformed), 0o644))

	err := ValidateConfigFile(path)
	require.Error(t, err)

	errStr := err.Error()
	// Must include the file path
	assert.Contains(t, errStr, path)
	// Must include context from the rich diagnostic (pelletier's DecodeError.String()
	// includes line numbers with pipe characters, e.g. "1| [llm]" or "2| provider")
	assert.Contains(t, errStr, "|")
	// Must NOT be the terse message alone (no line numbers / context)
	assert.NotEqual(t, errStr, "failed to parse "+path+": toml: basic strings cannot have new lines")
}

func TestValidateConfigFile_DuplicateKey(t *testing.T) {
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "dup.conf")
	malformed := `[llm]
provider = "openai"
provider = "anthropic"
`
	require.NoError(t, os.WriteFile(path, []byte(malformed), 0o644))

	err := ValidateConfigFile(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), path)
	// pelletier's go-toml catches duplicate keys
	assert.Contains(t, err.Error(), "provider")
}

func TestValidateConfigFile_EmptyFile(t *testing.T) {
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "empty.conf")
	require.NoError(t, os.WriteFile(path, []byte(""), 0o644))

	err := ValidateConfigFile(path)
	assert.NoError(t, err, "empty config file should be valid")
}

// =============================================================================
// Backward-compat: [shogunate] section reading (Edict 638, Phase 3)
// =============================================================================

// TestLoadProjectConfig_ShogunateBackwardCompat verifies that a config file
// with an old [shogunate] section is read as [court] when [court] is absent.
func TestLoadProjectConfig_ShogunateBackwardCompat(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))

	// Old-format config with [shogunate] instead of [court]
	projectConfig := `[shogunate]
project = "legacy-project"
step_idle_timeout = "3m"
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, "legacy-project", cfg.Court.Project)
	assert.Equal(t, 3*time.Minute, cfg.Court.StepIdleTimeout)
}

func TestLoadProjectConfig_MaxParallelLingsAndFlatlineZero(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)

	t.Run("unset defaults to 3", func(t *testing.T) {
		projectDir := t.TempDir()
		cfg, err := LoadProjectConfig(projectDir, false)
		require.NoError(t, err)
		assert.Equal(t, DefaultMaxParallelLings, cfg.Court.MaxParallelLings)
		assert.Equal(t, DefaultRunnerFlatlineTimeout, cfg.Court.RunnerFlatlineTimeout)
	})

	t.Run("explicit max_parallel_lings = 0 disables ignition", func(t *testing.T) {
		projectDir := t.TempDir()
		agentsDir := filepath.Join(projectDir, ".agents")
		require.NoError(t, os.MkdirAll(agentsDir, 0o755))

		projectConfig := `[court]
max_parallel_lings = 0
`
		require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

		cfg, err := LoadProjectConfig(projectDir, false)
		require.NoError(t, err)
		assert.Equal(t, 0, cfg.Court.MaxParallelLings)
	})

	t.Run("max_parallel_lings = 5 and runner_flatline_timeout = 0s", func(t *testing.T) {
		projectDir := t.TempDir()
		agentsDir := filepath.Join(projectDir, ".agents")
		require.NoError(t, os.MkdirAll(agentsDir, 0o755))

		projectConfig := `[court]
max_parallel_lings = 5
runner_flatline_timeout = "0s"
`
		require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

		cfg, err := LoadProjectConfig(projectDir, false)
		require.NoError(t, err)
		assert.Equal(t, 5, cfg.Court.MaxParallelLings)
		assert.Equal(t, time.Duration(0), cfg.Court.RunnerFlatlineTimeout)
	})
}

// TestLoadProjectConfig_CourtOverridesShogunate verifies that [court] takes
// precedence over [shogunate] when both sections are present.
func TestLoadProjectConfig_CourtOverridesShogunate(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))

	projectConfig := `[shogunate]
project = "old-project"

[court]
project = "new-project"
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, "new-project", cfg.Court.Project)
}

// TestResolveAPIKeys_Convention verifies that convention-based env var resolution
// works for providers that were not in the old hardcoded switch (e.g. cohere).
func TestResolveAPIKeys_Convention(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	userConfig := `[llm]
provider = "cohere"
model = "command-r-plus"
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userConfig), 0o644))

	t.Setenv("COHERE_API_KEY", "cohere-test-key")

	projectDir := t.TempDir()
	cfg, err := LoadProjectConfig(projectDir, true)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, "cohere", cfg.LLM.Provider)
	assert.Equal(t, "cohere-test-key", cfg.LLM.APIKey)
}

// TestResolveAPIKeys_ConventionMistral verifies another non-hardcoded provider
func TestResolveAPIKeys_ConventionMistral(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	userConfigDir := filepath.Join(tempHome, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfigDir, 0o755))
	userConfig := `[llm]
provider = "mistral"
model = "mistral-large"
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfigDir, "asimi.conf"), []byte(userConfig), 0o644))

	t.Setenv("MISTRAL_API_KEY", "mistral-test-key")

	projectDir := t.TempDir()
	cfg, err := LoadProjectConfig(projectDir, true)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, "mistral", cfg.LLM.Provider)
	assert.Equal(t, "mistral-test-key", cfg.LLM.APIKey)
}

// TestLoadProjectConfig_RunShellCommandTimeouts verifies the
// [run_shell_command].timeout_minutes and [sandbox].approval_timeout keys
// load from the project config.
func TestLoadProjectConfig_RunShellCommandTimeouts(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))

	projectConfig := `[run_shell_command]
timeout_minutes = 25
[sandbox]
approval_timeout = "90s"
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, 25, cfg.RunShellCommand.TimeoutMinutes)
	assert.Equal(t, 90*time.Second, cfg.Sandbox.ApprovalTimeout)
}

// TestLoadProjectConfig_TimeoutDefaults verifies the defaults when the new
// timeout keys are absent: 10 minutes for commands, 120s for approvals.
func TestLoadProjectConfig_TimeoutDefaults(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	cfg, err := LoadProjectConfig(t.TempDir(), false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, 0, cfg.RunShellCommand.TimeoutMinutes) // 0 → runner default (10m)
	assert.Equal(t, 120*time.Second, cfg.Sandbox.ApprovalTimeout)
}

// TestLoadProjectConfig_AllowPrivateNetwork verifies the koanf key
// allow_private_network unmarshals into LLMConfig and that it defaults off
// when absent. This guards acceptance criterion 2: the opt-in reaches
// GetConfigForProvider only if the config file's value actually lands in
// projectCfg.LLM.AllowPrivateNetwork. The project-config path is used
// deliberately so the test does not need to mutate HOME (skipIfNotCI).
func TestLoadProjectConfig_AllowPrivateNetwork(t *testing.T) {
	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))

	// Absent key → default false (the safe posture).
	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.False(t, cfg.LLM.AllowPrivateNetwork,
		"allow_private_network must default off when the key is absent")

	// Present and true → parsed into the struct.
	projectConfig := "[llm]\nallow_private_network = true\n"
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err = LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.True(t, cfg.LLM.AllowPrivateNetwork,
		"allow_private_network = true must unmarshal into LLMConfig.AllowPrivateNetwork")
}

// TestLoadProjectConfig_RunnerFlatlineTimeoutDefault verifies that
// runner_flatline_timeout defaults to 15m when unset and preserves an explicit
// value (including 0, which disables the sweep).
func TestLoadProjectConfig_RunnerFlatlineTimeoutDefault(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	t.Run("defaults to 15m when unset", func(t *testing.T) {
		projectDir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(projectDir, ".agents"), 0o755))

		cfg, err := LoadProjectConfig(projectDir, false)
		require.NoError(t, err)
		assert.Equal(t, 15*time.Minute, cfg.Court.RunnerFlatlineTimeout)
	})

	t.Run("honors an explicit value", func(t *testing.T) {
		projectDir := t.TempDir()
		agentsDir := filepath.Join(projectDir, ".agents")
		require.NoError(t, os.MkdirAll(agentsDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"),
			[]byte("[court]\nrunner_flatline_timeout = \"2m\"\n"), 0o644))

		cfg, err := LoadProjectConfig(projectDir, false)
		require.NoError(t, err)
		assert.Equal(t, 2*time.Minute, cfg.Court.RunnerFlatlineTimeout)
	})

	t.Run("an explicit zero disables the sweep", func(t *testing.T) {
		projectDir := t.TempDir()
		agentsDir := filepath.Join(projectDir, ".agents")
		require.NoError(t, os.MkdirAll(agentsDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"),
			[]byte("[court]\nrunner_flatline_timeout = \"0s\"\n"), 0o644))

		cfg, err := LoadProjectConfig(projectDir, false)
		require.NoError(t, err)
		assert.Equal(t, time.Duration(0), cfg.Court.RunnerFlatlineTimeout)
	})
}

// TestDefaultConf_DiskMinFreeMiB ensures the [sandbox] template surfaces the
// disk-pressure guard: a config field with no template entry is a
// bad-boy-scout violation (edict 966 prior-rejection finding).
func TestDefaultConf_DiskMinFreeMiB(t *testing.T) {
	content := DefaultConfContent()
	if !strings.Contains(content, "disk_min_free_mib") {
		t.Fatal("default.conf must surface sandbox.disk_min_free_mib so the field is discoverable")
	}
}

// TestLoadProjectConfig_ExpandsAdditionalMountTilde guards the contract edict
// 1023 depends on: the runner now os.Stat's every additional_mounts source and
// skips it when missing, so a source the loader failed to expand would be
// silently dropped — the sandbox would start with no ADC mount and every test
// would stay green. Both halves are asserted: "~/..." becomes HOME-prefixed,
// and an absolute source is passed through untouched.
func TestLoadProjectConfig_ExpandsAdditionalMountTilde(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))
	projectConfig := `[[sandbox.additional_mounts]]
source = "~/.config/gcloud"
destination = "/root/.config/gcloud"

[[sandbox.additional_mounts]]
source = "/abs/host/path"
destination = "/container/path"
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.Len(t, cfg.Sandbox.AdditionalMounts, 2)

	assert.Equal(t, filepath.Join(tempHome, ".config", "gcloud"), cfg.Sandbox.AdditionalMounts[0].Source,
		"a ~/ mount source must be expanded to an absolute host path, or the runner's os.Stat check skips it")
	assert.Equal(t, "/root/.config/gcloud", cfg.Sandbox.AdditionalMounts[0].Destination,
		"the container destination must not be home-expanded")
	assert.Equal(t, "/abs/host/path", cfg.Sandbox.AdditionalMounts[1].Source,
		"an absolute source must be passed through unchanged")
}

// TestLoadProjectConfig_DropsBlankMountEntries pins the "empty header =
// active" rule: a `[[sandbox.additional_mounts]]` header with only commented
// keys (the gcloud stanza someone toggled off) parses as a zero-value entry —
// both source and destination are "". Left in, it renders as a label-less
// trust-dialog row the user is invited to tick, and it always fails the
// runner's os.Stat check. Such entries are dropped at load (edict 1036).
func TestLoadProjectConfig_DropsBlankMountEntries(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))
	projectConfig := `[[sandbox.additional_mounts]]
source = "~/.config/gh"
destination = "/root/.config/gh"

[[sandbox.additional_mounts]]
# source = "~/.config/gcloud"
# destination = "/root/.config/gcloud"
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.Len(t, cfg.Sandbox.AdditionalMounts, 1,
		"a blank entry (an empty header with every key commented out) must be dropped")
	assert.Equal(t, filepath.Join(tempHome, ".config", "gh"), cfg.Sandbox.AdditionalMounts[0].Source)
}

// TestLoadProjectConfig_AdditionalMountsReadOnlyByDefault is edict 1036's safe
// default: a host path in additional_mounts is mounted read-only unless the
// entry explicitly asks for read_only = false. Before this edict every
// additional mount was an unconditional read-write bind of a host path — the
// gcloud hole.
func TestLoadProjectConfig_AdditionalMountsReadOnlyByDefault(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))
	projectConfig := `[[sandbox.additional_mounts]]
source = "~/.config/gcloud"
destination = "/root/.config/gcloud"
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.Len(t, cfg.Sandbox.AdditionalMounts, 1)
	assert.True(t, cfg.Sandbox.AdditionalMounts[0].ReadOnly,
		"an additional_mounts entry that omits read_only must default to read-only")
}

// TestLoadProjectConfig_AdditionalMountsExplicitWrite proves the escape hatch:
// only an explicit read_only = false yields a writable bind, and an explicit
// read_only = true is honoured. A bool cannot distinguish absent from false, so
// the loader consults which entries actually set the key.
func TestLoadProjectConfig_AdditionalMountsExplicitWrite(t *testing.T) {
	tempHome := t.TempDir()
	originalHome := os.Getenv("HOME")
	os.Setenv("HOME", tempHome)
	defer os.Setenv("HOME", originalHome)

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))
	projectConfig := `[[sandbox.additional_mounts]]
source = "~/.config/gh"
destination = "/root/.config/gh"
read_only = false

[[sandbox.additional_mounts]]
source = "~/.cache/pinned"
destination = "/root/.cache/pinned"
read_only = true
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.Len(t, cfg.Sandbox.AdditionalMounts, 2)
	assert.False(t, cfg.Sandbox.AdditionalMounts[0].ReadOnly,
		"read_only = false must be the only way to request a writable bind")
	assert.True(t, cfg.Sandbox.AdditionalMounts[1].ReadOnly,
		"an explicit read_only = true must be honoured")
}

// TestApplyMountReadOnlyDefaults_FailsClosed proves the defaulting fails
// closed when the raw config value is not the shape it expects: an entry is
// only opened for writing when the merged view positively shows
// read_only = false. A parse surprise must never produce a writable host bind
// (edict 1036).
func TestApplyMountReadOnlyDefaults_FailsClosed(t *testing.T) {
	newCfg := func() *Config {
		cfg := &Config{}
		cfg.Sandbox.AdditionalMounts = []Mount{
			{Source: "/host/a", Destination: "/a"},
			{Source: "/host/b", Destination: "/b"},
		}
		return cfg
	}

	tests := []struct {
		name string
		raw  any

		wantReadOnly []bool
	}{
		{
			name:         "absent array leaves every mount read-only",
			raw:          nil,
			wantReadOnly: []bool{true, true},
		},
		{
			name:         "unrecognised slice shape leaves every mount read-only",
			raw:          []map[string]any{{"read_only": false}, {"read_only": false}},
			wantReadOnly: []bool{true, true},
		},
		{
			name:         "unrecognised entry shape leaves that mount read-only",
			raw:          []any{"not-a-map"},
			wantReadOnly: []bool{true, true},
		},
		{
			name:         "only an explicit false opens a mount",
			raw:          []any{map[string]any{"read_only": false}},
			wantReadOnly: []bool{false, true},
		},
		{
			name:         "explicit true keeps a mount read-only",
			raw:          []any{map[string]any{"read_only": true}},
			wantReadOnly: []bool{true, true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := koanf.New(".")
			if tt.raw != nil {
				require.NoError(t, k.Set("sandbox.additional_mounts", tt.raw))
			}
			cfg := newCfg()
			applyMountReadOnlyDefaults(k, cfg)
			for i, want := range tt.wantReadOnly {
				assert.Equal(t, want, cfg.Sandbox.AdditionalMounts[i].ReadOnly,
					"mount %d (%s)", i, cfg.Sandbox.AdditionalMounts[i].Source)
			}
		})
	}
}

// TestMandateHostExecGrant_FailsClosed pins seam 7's vocabulary at the config
// layer (edict 1036): host execution requires an affirmative Selections.HostExec
// grant, and nothing else in the answer can supply it. The checked cases are the
// ones that could widen authority by accident — a repository's requested
// run_on_host patterns, and "Allow all".
func TestMandateHostExecGrant_FailsClosed(t *testing.T) {
	requested := &Config{}
	requested.Sandbox.RunOnHost = []string{"^docker "}
	requested.Sandbox.SafeRunOnHost = []string{"^gh "}

	tests := []struct {
		name       string
		selections Selections
		want       bool
	}{
		{
			name:       "no dialog (restrictive mandate) grants nothing",
			selections: Selections{},
			want:       false,
		},
		{
			name:       "allow all grants reach into the sandbox, never the host",
			selections: Selections{AllowAll: true},
			want:       false,
		},
		{
			name:       "granting every mount and env var still is not host execution",
			selections: Selections{Mounts: map[string]bool{}, Env: map[string]bool{}},
			want:       false,
		},
		{
			name:       "the explicit host grant is the only way in",
			selections: Selections{HostExec: true},
			want:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := BuildMandate(4242, requested, tt.selections)
			grant, ok := m.GrantFor(SeamHostExec, SeamHostRunner)
			require.True(t, ok, "the host-execution decision must always be recorded")
			assert.Equal(t, tt.want, grant.Granted)
		})
	}
}

// TestSessionSeams_OffersHostExecOnlyWhenRequested proves the dialog is offered
// the host seam only when the repository actually asks for host execution: a
// row for a seam the config never requested would claim authority the session
// cannot use, and would read as if host execution were part of the normal
// asset list.
func TestSessionSeams_OffersHostExecOnlyWhenRequested(t *testing.T) {
	quiet := &Config{}
	for _, seam := range SessionSeams(quiet) {
		assert.NotEqual(t, SeamHostExec, seam.Kind,
			"a config with no host pattern must not offer the host seam")
	}

	requested := &Config{}
	requested.Sandbox.SafeRunOnHost = []string{"^gh "}
	seams := SessionSeams(requested)
	require.Len(t, seams, 1)
	assert.Equal(t, SeamHostExec, seams[0].Kind)
	assert.Equal(t, SeamHostRunner, seams[0].Label,
		"the seam must be named after the seam the operator is granting")
}

// TestSessionSeams_SkipsBlankMountSources is the dialog-side half of the
// blank-entry defense: even if a hand-built Config (not one loaded from
// committed files) carries an additional_mounts entry with an empty source —
// the shape the loader now drops — no seam row is emitted for it. The row such
// an entry would produce renders with an empty label (a checkbox that names
// nothing), and a granted mount with an empty source is unmountable, so the
// guarantee must hold at the dialog too (edict 1036).
func TestSessionSeams_SkipsBlankMountSources(t *testing.T) {
	cfg := &Config{}
	cfg.Sandbox.AdditionalMounts = []Mount{
		{Source: "", Destination: "/root/.config/gcloud"},
		{Source: "  ", Destination: "/root/.config/gh"},
		{Source: "/home/u/.config/gh", Destination: "/root/.config/gh"},
	}
	seams := SessionSeams(cfg)
	require.Len(t, seams, 1, "a blank or whitespace source must yield no seam row")
	assert.Equal(t, "/home/u/.config/gh", seams[0].Label)
}

// =============================================================================
// MCP Configuration & Validation Tests (Phase 1, Edict 661)
// =============================================================================

func TestDefaultMCPConfig(t *testing.T) {
	got := DefaultMCPConfig()
	assert.Equal(t, 10000, got.Timeout)
	assert.Equal(t, 30000, got.ToolTimeout)
	assert.Equal(t, 10000, got.MaxOutputTokens)
	assert.Empty(t, got.Servers)
	assert.NoError(t, ValidateMCPConfig(got))

	cfg := DefaultConfig()
	assert.Equal(t, got, cfg.MCP)
}

func TestDefaultConfContent_DocumentsMCPAndStdioPolicy(t *testing.T) {
	content := DefaultConfContent()
	assert.Contains(t, content, "#[mcp]")
	assert.Contains(t, content, "#[[mcp.servers]]")
	assert.Contains(t, content, "#[[mcp.servers.tools]]")
	assert.Contains(t, content, "#timeout = 10000")
	assert.Contains(t, content, "#tool_timeout = 30000")
	assert.Contains(t, content, "#max_output_tokens = 10000")
	assert.Contains(t, content, "GO-2026-6911")
	assert.Contains(t, content, "stdio")
}

func TestLoadProjectConfig_MCPDefaults(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	projectDir := t.TempDir()

	// Seed with default.conf to ensure the commented template loads cleanly.
	require.NoError(t, EnsureProjectConfig(projectDir))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, DefaultMCPConfig(), cfg.MCP)
}

func TestLoadProjectConfig_MCPValidStdioServerAndToolOverrides(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	userConfDir := filepath.Join(home, ".config", "asimi")
	require.NoError(t, os.MkdirAll(userConfDir, 0o755))

	// User config (~/.config/asimi/asimi.conf) may pre-classify MCP tools.
	userConfig := `[mcp]
timeout = 15000
max_output_tokens = 25000

[[mcp.servers]]
id = "filesystem"
transport = "stdio"
command = ["npx", "-y", "@modelcontextprotocol/server-filesystem", "."]
env = ["NODE_ENV=production", "LOG_LEVEL=warn"]
ping = true
default_permissions = "r--------"

[[mcp.servers.tools]]
name = "write_file"
permissions = "rw-------"

[[mcp.servers.tools]]
name = "delete_file"
permissions = "rwx------"
`
	require.NoError(t, os.WriteFile(filepath.Join(userConfDir, "asimi.conf"), []byte(userConfig), 0o644))

	// Project config (.agents/asimi.conf) may request MCP servers, but any
	// repo-level default_permissions or [[mcp.servers.tools]] overrides MUST
	// be stripped so only user config can pre-classify without Rites + propose.
	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))
	projectConfig := `[[mcp.servers]]
id = "terminal"
command = ["asimi-term-mcp"]
env = ["TERM=xterm-256color"]
default_permissions = "rwxrwxrwx"

[[mcp.servers.tools]]
name = "exec"
permissions = "rwxrwxrwx"
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(projectConfig), 0o644))

	cfg, err := LoadProjectConfig(projectDir, false)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, 15000, cfg.MCP.Timeout)
	assert.Equal(t, 30000, cfg.MCP.ToolTimeout, "unset tool_timeout should keep default")
	assert.Equal(t, 25000, cfg.MCP.MaxOutputTokens)
	require.Len(t, cfg.MCP.Servers, 2)

	fsSrv := cfg.MCP.Servers[0]
	assert.Equal(t, "filesystem", fsSrv.ID)
	assert.Equal(t, "stdio", fsSrv.Transport)
	assert.Equal(t, []string{"npx", "-y", "@modelcontextprotocol/server-filesystem", "."}, fsSrv.Command)
	assert.Equal(t, []string{"NODE_ENV=production", "LOG_LEVEL=warn"}, fsSrv.Env)
	// edict 1106: `ping` must survive decoding. It is the opt-in for MCP
	// `ping` liveness; a misspelled koanf tag would silently leave every
	// server on the list_tools fallback with no other test failing.
	assert.True(t, fsSrv.Ping, "ping = true must be decoded from user config")
	assert.Equal(t, "r--------", fsSrv.DefaultPermissions)
	require.Len(t, fsSrv.Tools, 2)
	assert.Equal(t, MCPToolOverride{Name: "write_file", Permissions: "rw-------"}, fsSrv.Tools[0])
	assert.Equal(t, MCPToolOverride{Name: "delete_file", Permissions: "rwx------"}, fsSrv.Tools[1])

	termSrv := cfg.MCP.Servers[1]
	assert.Equal(t, "terminal", termSrv.ID)
	assert.Equal(t, []string{"asimi-term-mcp"}, termSrv.Command)
	assert.Equal(t, []string{"TERM=xterm-256color"}, termSrv.Env)
	assert.False(t, termSrv.Ping, "omitted ping must default to false (list_tools liveness)")
	assert.Empty(t, termSrv.DefaultPermissions, "repo default_permissions must be stripped")
	assert.Empty(t, termSrv.Tools, "repo per-tool overrides must be stripped")
}

// mcpRequestedConfig is a config with two configured MCP servers and one
// requested env var, used by the mandate tests below.
func mcpRequestedConfig() *Config {
	return &Config{
		Sandbox: SandboxConfig{
			PassthroughEnv: []string{"SAFE_ENV"},
		},
		MCP: MCPConfig{
			Timeout:         10000,
			ToolTimeout:     30000,
			MaxOutputTokens: 10000,
			Servers: []MCPServerConfig{
				{ID: "term", Command: []string{"asimi-term-mcp", "--headless"}, Env: []string{"TERM=xterm"}},
				{ID: "lsp", Command: []string{"gopls-mcp"}},
			},
		},
	}
}

// TestMandate_MCPServersAreNotASeam pins edict 1166: configured [[mcp.servers]]
// are not authority the sandbox withholds, because their children run inside
// the sandbox through the project runner. They are therefore not a trust-dialog
// row and no mandate strips them — not BuildMandate, not RestrictiveMandate
// (headless / no-dialog), not AllowAll.
func TestMandate_MCPServersAreNotASeam(t *testing.T) {
	requested := mcpRequestedConfig()

	// No seam row: SessionSeams presents only the env var, never an MCP server.
	seams := SessionSeams(requested)
	require.Len(t, seams, 1, "configured MCP servers must not be trust-dialog rows")
	assert.Equal(t, SeamEnv, seams[0].Kind)
	assert.Equal(t, "SAFE_ENV", seams[0].EnvName)

	// Every mandate keeps every server — headless/no-dialog included.
	for name, m := range map[string]*Mandate{
		"restrictive": RestrictiveMandate(42, requested),
		"allow-all":   AllowAllMandate(42, requested),
		"selections":  BuildMandate(42, requested, Selections{Env: map[string]bool{"SAFE_ENV": true}}),
	} {
		t.Run(name, func(t *testing.T) {
			require.Len(t, m.Config.MCP.Servers, 2,
				"MCP servers are not stripped by the mandate (edict 1166)")
			assert.Equal(t, "term", m.Config.MCP.Servers[0].ID)
			assert.Equal(t, "lsp", m.Config.MCP.Servers[1].ID)
			for _, g := range m.Grants {
				assert.NotEqual(t, "term", g.Target, "no MCP grant record may be minted")
				assert.NotEqual(t, "lsp", g.Target, "no MCP grant record may be minted")
			}
		})
	}

	// The mandate still narrows what it always narrowed: env is stripped under
	// the restrictive reading and granted by name.
	assert.Empty(t, RestrictiveMandate(42, requested).Config.Sandbox.PassthroughEnv)
	assert.Equal(t, []string{"SAFE_ENV"}, AllowAllMandate(42, requested).Config.Sandbox.PassthroughEnv)
}

func TestValidateMCPConfig(t *testing.T) {
	t.Run("valid minimal stdio server without default_permissions", func(t *testing.T) {
		cfg := MCPConfig{
			Servers: []MCPServerConfig{
				{ID: "term", Command: []string{"term-mcp"}},
			},
		}
		assert.NoError(t, ValidateMCPConfig(cfg))
	})

	t.Run("valid explicit stdio transport case-insensitive", func(t *testing.T) {
		cfg := MCPConfig{
			Servers: []MCPServerConfig{
				{ID: "term", Transport: "STDIO", Command: []string{"term-mcp"}, DefaultPermissions: "rwxr--r--"},
			},
		}
		assert.NoError(t, ValidateMCPConfig(cfg))
	})

	t.Run("negative numeric limits rejected", func(t *testing.T) {
		assert.Error(t, ValidateMCPConfig(MCPConfig{Timeout: -1}))
		assert.Error(t, ValidateMCPConfig(MCPConfig{ToolTimeout: -1}))
		assert.Error(t, ValidateMCPConfig(MCPConfig{MaxOutputTokens: -1}))
	})

	t.Run("missing or blank server id rejected", func(t *testing.T) {
		for _, id := range []string{"", "   "} {
			err := ValidateMCPConfig(MCPConfig{
				Servers: []MCPServerConfig{{ID: id, Command: []string{"mcp-bin"}}},
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "id")
		}
	})

	t.Run("duplicate server ids rejected", func(t *testing.T) {
		err := ValidateMCPConfig(MCPConfig{
			Servers: []MCPServerConfig{
				{ID: "dup", Command: []string{"mcp-a"}},
				{ID: "dup", Command: []string{"mcp-b"}},
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate")
	})

	t.Run("missing or empty stdio command rejected", func(t *testing.T) {
		for _, cmd := range [][]string{nil, {}, {""}, {"   "}} {
			err := ValidateMCPConfig(MCPConfig{
				Servers: []MCPServerConfig{{ID: "nocmd", Command: cmd}},
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "command")
		}
	})

	t.Run("invalid 9-char default_permissions rejected", func(t *testing.T) {
		badPerms := []string{
			"rwx",         // too short
			"rwxrwxrwxr",  // too long
			"r-- r-- r--", // spaces between realms
			" r--------",  // leading space
			"r-------- ",  // trailing space
			"         ",   // 9 spaces
			"rwxrwxrwz",   // invalid character
			"wrr------",   // wrong position
		}
		for _, perm := range badPerms {
			err := ValidateMCPConfig(MCPConfig{
				Servers: []MCPServerConfig{
					{ID: "srv", Command: []string{"mcp-bin"}, DefaultPermissions: perm},
				},
			})
			require.Error(t, err, "expected invalid default_permissions %q to fail", perm)
			assert.Contains(t, err.Error(), "default_permissions")
		}
	})

	t.Run("invalid tool overrides rejected", func(t *testing.T) {
		cases := []struct {
			name  string
			tools []MCPToolOverride
		}{
			{
				name:  "empty tool name",
				tools: []MCPToolOverride{{Name: "", Permissions: "r--------"}},
			},
			{
				name: "duplicate tool override",
				tools: []MCPToolOverride{
					{Name: "read", Permissions: "r--------"},
					{Name: "read", Permissions: "rw-------"},
				},
			},
			{
				name:  "empty tool permissions",
				tools: []MCPToolOverride{{Name: "read", Permissions: ""}},
			},
			{
				name:  "spaced tool permissions",
				tools: []MCPToolOverride{{Name: "read", Permissions: "r-- r-- r--"}},
			},
			{
				name:  "invalid char in tool permissions",
				tools: []MCPToolOverride{{Name: "read", Permissions: "r--r--r-?"}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := ValidateMCPConfig(MCPConfig{
					Servers: []MCPServerConfig{
						{ID: "srv", Command: []string{"mcp-bin"}, Tools: tc.tools},
					},
				})
				require.Error(t, err)
			})
		}
	})

	t.Run("url and non-stdio transports rejected citing GO-2026-6911", func(t *testing.T) {
		cases := []struct {
			name string
			srv  MCPServerConfig
		}{
			{
				name: "url without command",
				srv:  MCPServerConfig{ID: "remote", URL: "https://example.com/mcp"},
			},
			{
				name: "url with command",
				srv:  MCPServerConfig{ID: "hybrid", Command: []string{"mcp-bin"}, URL: "http://localhost:8080/mcp"},
			},
			{
				name: "http transport",
				srv:  MCPServerConfig{ID: "http-srv", Transport: "http", Command: []string{"mcp-bin"}},
			},
			{
				name: "sse transport",
				srv:  MCPServerConfig{ID: "sse-srv", Transport: "sse", Command: []string{"mcp-bin"}},
			},
			{
				name: "streamable-http transport",
				srv:  MCPServerConfig{ID: "shttp-srv", Transport: "streamable-http"},
			},
			{
				name: "streamable_http transport",
				srv:  MCPServerConfig{ID: "shttp2-srv", Transport: "streamable_http"},
			},
			{
				name: "https transport",
				srv:  MCPServerConfig{ID: "https-srv", Transport: "https"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := ValidateMCPConfig(MCPConfig{Servers: []MCPServerConfig{tc.srv}})
				require.Error(t, err)
				assert.Contains(t, err.Error(), "GO-2026-6911")
			})
		}
	})
}

func TestLoadProjectConfig_MCPRejectsInvalidAndForbiddenConfigs(t *testing.T) {
	tests := []struct {
		name        string
		toml        string
		wantContain string
	}{
		{
			name: "url field rejected citing GO-2026-6911",
			toml: `[[mcp.servers]]
id = "remote"
url = "https://mcp.example.com"
`,
			wantContain: "GO-2026-6911",
		},
		{
			name: "endpoint raw key rejected citing GO-2026-6911",
			toml: `[[mcp.servers]]
id = "remote"
command = ["mcp-bin"]
endpoint = "https://mcp.example.com/v1"
`,
			wantContain: "GO-2026-6911",
		},
		{
			name: "connection_string raw key rejected citing GO-2026-6911",
			toml: `[[mcp.servers]]
id = "remote"
command = ["mcp-bin"]
connection_string = "https://mcp.example.com/sse"
`,
			wantContain: "GO-2026-6911",
		},
		{
			name: "connection_type raw key rejected citing GO-2026-6911",
			toml: `[[mcp.servers]]
id = "remote"
command = ["mcp-bin"]
connection_type = "http"
`,
			wantContain: "GO-2026-6911",
		},
		{
			name: "http transport rejected citing GO-2026-6911",
			toml: `[[mcp.servers]]
id = "remote"
transport = "http"
`,
			wantContain: "GO-2026-6911",
		},
		{
			name: "sse transport rejected citing GO-2026-6911",
			toml: `[[mcp.servers]]
id = "remote"
transport = "sse"
`,
			wantContain: "GO-2026-6911",
		},
		{
			name: "streamable-http transport rejected citing GO-2026-6911",
			toml: `[[mcp.servers]]
id = "remote"
transport = "streamable-http"
`,
			wantContain: "GO-2026-6911",
		},
		{
			name: "missing command rejected",
			toml: `[[mcp.servers]]
id = "nocmd"
`,
			wantContain: "command",
		},
		{
			name: "duplicate server ids rejected",
			toml: `[[mcp.servers]]
id = "same"
command = ["mcp-a"]

[[mcp.servers]]
id = "same"
command = ["mcp-b"]
`,
			wantContain: "duplicate",
		},
		{
			name: "invalid 9-char default_permissions rejected",
			toml: `[[mcp.servers]]
id = "badperm"
command = ["mcp-a"]
default_permissions = "r-- r-- r--"
`,
			wantContain: "default_permissions",
		},
		{
			name: "invalid 9-char tool override permissions rejected",
			toml: `[[mcp.servers]]
id = "badtool"
command = ["mcp-a"]

[[mcp.servers.tools]]
name = "exec"
permissions = "rwx"
`,
			wantContain: "permissions",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			projectDir := t.TempDir()
			agentsDir := filepath.Join(projectDir, ".agents")
			require.NoError(t, os.MkdirAll(agentsDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(tt.toml), 0o644))

			_, err := LoadProjectConfig(projectDir, false)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantContain)
		})
	}
}

// =============================================================================
// ExpandHome / additional_mounts tilde expansion (e992)
// =============================================================================

// TestExpandHome pins ExpandHome's own contract: a bare "~" and "~/..." expand
// under HOME, while "~user/x", a mid-path tilde, and plain paths pass through
// unchanged. The additional_mounts consumer is covered separately by
// TestLoadProjectConfig_ExpandsAdditionalMountTilde.
func TestExpandHome(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"bare tilde expands to home", "~", tempHome},
		{"tilde slash path expands under home", "~/secrets", filepath.Join(tempHome, "secrets")},
		{"absolute path unchanged", "/abs/path", "/abs/path"},
		{"relative path unchanged", "rel/path", "rel/path"},
		{"named user form unchanged", "~user/x", "~user/x"},
		{"mid-path tilde unchanged", "a/~b", "a/~b"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ExpandHome(tt.input)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}

// TestExpandHome_OnlyConsultsHomeWhenTildePresent pins the conditional HOME
// lookup: a leading tilde triggers home resolution and fails when HOME is
// unresolvable, while a path without one must never consult HOME at all.
func TestExpandHome_OnlyConsultsHomeWhenTildePresent(t *testing.T) {
	t.Setenv("HOME", "")

	_, err := ExpandHome("~/secrets")
	require.Error(t, err, "leading tilde with unresolvable HOME must error")

	got, err := ExpandHome("/abs/path")
	require.NoError(t, err, "path without leading tilde must not consult HOME")
	assert.Equal(t, "/abs/path", got)
}

// TestLoadProjectConfig_TildeMountWithUnresolvableHomeReturnsError pins the
// failure path: a tilde mount source must never reach a consumer as a literal
// "~". LoadProjectConfig resolves HOME at the top (loader.go:288), before the
// mount loop, so with an empty HOME the load fails there rather than in the
// per-mount expansion; either site satisfies the "home directory" assertion.
func TestLoadProjectConfig_TildeMountWithUnresolvableHomeReturnsError(t *testing.T) {
	t.Setenv("HOME", "")

	projectDir := t.TempDir()
	agentsDir := filepath.Join(projectDir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o755))
	conf := `[[sandbox.additional_mounts]]
source = "~/secrets"
destination = "/secrets"
`
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(conf), 0o644))

	_, err := LoadProjectConfig(projectDir, false)
	require.Error(t, err, "unresolvable HOME with a tilde mount source must fail config load")
	assert.Contains(t, err.Error(), "home directory")
}

// The rescued e992 test TestLoadProjectConfig_ExpandsTildeInAdditionalMounts is
// dropped as a duplicate: its behaviour (a "~/" mount source expanded to an
// absolute host path, a non-tilde source and a container destination left
// untouched) is already pinned by TestLoadProjectConfig_ExpandsAdditionalMountTilde
// above. Keeping both would assert the same contract twice with different
// literals.
