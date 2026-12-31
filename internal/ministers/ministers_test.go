package ministers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestLoadMinisters_BuiltinHasAllExpected(t *testing.T) {
	defs, err := LoadMinisters()
	require.NoError(t, err)

	ids := make(map[string]bool)
	for _, d := range defs {
		ids[d.ID] = true
	}
	for _, expected := range []string{Secretary, Forge, Judge, Chancellor, War, Rites} {
		assert.True(t, ids[expected], "builtin ministers must include %s", expected)
	}
}

func TestSplitMinisterModel(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    *MinisterModel
		wantErr string
	}{
		{"valid", "anthropic/claude-sonnet-5-5", &MinisterModel{Provider: "anthropic", Model: "claude-sonnet-5-5"}, ""},
		{"extra slashes split on first", "openrouter/qwen/qwen3-max", &MinisterModel{Provider: "openrouter", Model: "qwen/qwen3-max"}, ""},
		{"empty keeps today's behaviour", "", nil, ""},
		{"missing slash", "claude-sonnet-5-5", nil, "expected <provider>/<model>"},
		{"empty provider", "/claude-sonnet-5-5", nil, "provider and model must both be non-empty"},
		{"empty model", "anthropic/", nil, "provider and model must both be non-empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SplitMinisterModel(tt.value)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseMinistersFile_ModelValidationNamesMinisterAndFile(t *testing.T) {
	tests := []struct {
		name    string
		model   string
		wantErr string
	}{
		{"valid model", "anthropic/claude-sonnet-5-5", ""},
		{"extra slashes", "openrouter/qwen/qwen3-max", ""},
		{"missing slash", "claude-sonnet-5-5", `test.yaml: minister "forge": invalid model "claude-sonnet-5-5": expected <provider>/<model>`},
		{"empty provider", "/model", `test.yaml: minister "forge": invalid model "/model": provider and model must both be non-empty`},
		{"empty model", "anthropic/", `test.yaml: minister "forge": invalid model "anthropic/": provider and model must both be non-empty`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			yaml := "version: 1\nministers:\n  - id: forge\n    title: Forge\n    model: " + tt.model + "\n"
			defs, err := parseMinistersFile([]byte(yaml), "test.yaml")
			if tt.wantErr == "" {
				require.NoError(t, err)
				require.NoError(t, validateMinisters(defs, "test.yaml"))
				require.Len(t, defs, 1)
				assert.Equal(t, tt.model, defs[0].Model)
				return
			}
			require.NoError(t, err)
			err = validateMinisters(defs, "test.yaml")
			require.Error(t, err)
			assert.Equal(t, tt.wantErr, err.Error())
		})
	}
}

func TestParseMinistersFile_Versions(t *testing.T) {
	t.Run("mapping with version 1 loads", func(t *testing.T) {
		defs, err := parseMinistersFile([]byte("version: 1\nministers:\n  - id: forge\n    title: Forge\n"), "test.yaml")
		require.NoError(t, err)
		require.Len(t, defs, 1)
		assert.Equal(t, Forge, defs[0].ID)
	})

	t.Run("mapping without version loads as 1", func(t *testing.T) {
		defs, err := parseMinistersFile([]byte("ministers:\n  - id: forge\n    title: Forge\n"), "test.yaml")
		require.NoError(t, err)
		require.Len(t, defs, 1)
		assert.Equal(t, Forge, defs[0].ID)
	})

	t.Run("bare list loads as 1 (legacy form)", func(t *testing.T) {
		defs, err := parseMinistersFile([]byte("- id: forge\n  title: Forge\n"), "test.yaml")
		require.NoError(t, err)
		require.Len(t, defs, 1)
		assert.Equal(t, Forge, defs[0].ID)
	})

	t.Run("version 2 fails at load naming the file", func(t *testing.T) {
		_, err := parseMinistersFile([]byte("version: 2\nministers:\n  - id: forge\n"), "test.yaml")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "test.yaml")
		assert.Contains(t, err.Error(), "version 2")
	})
}

func TestLoadMinisters_BuiltinShipsVersion1Shape(t *testing.T) {
	// The builtin file is the canonical 1.0 example: `version: 1` followed by
	// a `ministers:` sequence (edict 34, ling 4).
	defs, err := LoadMinisters()
	require.NoError(t, err)
	assert.NotEmpty(t, defs)

	var doc ministersFile
	require.NoError(t, yaml.Unmarshal(builtinMinistersYAML, &doc))
	assert.Equal(t, 1, doc.Version, "builtin ministers.yaml must ship with version: 1")
	assert.Equal(t, len(defs), len(doc.Ministers))
}

func TestLoadAllMinisters_OverrideIsFullReplacement(t *testing.T) {
	// Pins the override semantics (edict 34, ling 6): a user/project file
	// overriding a builtin id replaces the ENTIRE MinisterDef. Unset fields
	// become empty — they do not inherit the builtin's values.
	dir := t.TempDir()

	// Project override for forge that sets only id and title.
	override := "- id: forge\n  title: Forge Override\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ministers.yaml"), []byte(override), 0o644))

	byID := make(map[string]MinisterDef)
	for _, d := range []MinisterDef{{
		ID:          Forge,
		Title:       "Forge",
		Kanji:       "工部",
		Role:        "the builtin role",
		Greeting:    "the builtin greeting",
		ExtraTools:  []string{"some_tool"},
		Permissions: "rwxrwxrwx",
		Model:       "anthropic/claude-sonnet-5-5",
	}} {
		byID[d.ID] = d
	}
	require.NoError(t, mergeMinistersFromFile(filepath.Join(dir, "ministers.yaml"), byID))

	got := byID[Forge]
	assert.Equal(t, "Forge Override", got.Title, "set fields come from the override")
	assert.Empty(t, got.Kanji, "unset fields become empty — no inheritance from the builtin")
	assert.Empty(t, got.Role)
	assert.Empty(t, got.Greeting)
	assert.Empty(t, got.Permissions)
	assert.Empty(t, got.Model)
	assert.Empty(t, got.ExtraTools)
}

func TestMinisterDef_Label(t *testing.T) {
	tests := []struct {
		name string
		def  MinisterDef
		want string
	}{
		{"both kanji and title", MinisterDef{Kanji: "中書令", Title: "Secretary"}, "Secretary"},
		{"only title", MinisterDef{Title: "Secretary"}, "Secretary"},
		{"only kanji", MinisterDef{Kanji: "中書令"}, ""},
		{"neither", MinisterDef{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.def.Label())
		})
	}
}

func TestLookupByID(t *testing.T) {
	defs := []MinisterDef{
		{ID: "secretary", Title: "Secretary"},
		{ID: "chancellor", Title: "Chancellor"},
	}

	d := LookupByID(defs, "chancellor")
	assert.Equal(t, "Chancellor", d.Title)

	// Not found — returns zero-value with just ID set
	d = LookupByID(defs, "ruler")
	assert.Equal(t, "ruler", d.ID)
	assert.Empty(t, d.Title)
}

func TestLookupMap(t *testing.T) {
	defs := []MinisterDef{
		{ID: "secretary", Title: "Secretary"},
		{ID: "chancellor", Title: "Chancellor"},
	}

	m := LookupMap(defs)
	assert.Equal(t, "Secretary", m["secretary"].Title)
	assert.Equal(t, "Chancellor", m["chancellor"].Title)
	assert.Len(t, m, 2)
}

func TestDefaultTabIDs(t *testing.T) {
	assert.Equal(t, []string{Forge, Secretary, Judge, Chancellor}, DefaultTabIDs)
}

func TestSealChainIDs(t *testing.T) {
	assert.Equal(t, []string{Judge, Chancellor, Ruler}, SealChainIDs)
}

func TestLoadMinisters_Rites(t *testing.T) {
	defs, err := LoadMinisters()
	require.NoError(t, err)

	byID := LookupMap(defs)
	rites, ok := byID[Rites]
	require.True(t, ok, "rites must be present in builtin ministers")

	assert.Equal(t, "Ministry of Rites", rites.Title)
	assert.Equal(t, "rw-r--rw-", rites.Permissions)
	assert.Empty(t, rites.ExtraTools, "rites relies on commonTools for ask_ruler")

	// Documentation mandate
	assert.Contains(t, rites.Role, "documentation")

	// Foreign-envoy / MCP classification mandate and rules
	assert.Contains(t, rites.Role, "MCP")
	assert.Contains(t, rites.Role, "foreign envoy")
	assert.Contains(t, rites.Role, "effect")
	assert.Contains(t, rites.Role, "propose")
	assert.Contains(t, rites.Role, "mcp_classification")
	assert.Contains(t, rites.Role, "---------")
	assert.Contains(t, rites.Role, "ask_ruler")
	assert.Contains(t, rites.Role, "ToolRegistry")
	assert.Contains(t, rites.Role, "unsealed")

	// Tabless and outside the seal chain
	assert.NotContains(t, DefaultTabIDs, Rites)
	assert.NotContains(t, SealChainIDs, Rites)
}
