package ministers

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

//go:embed userconf/ministers.yaml
var builtinMinistersYAML []byte

// ministersFileVersion is the ministers.yaml version this binary understands
// (edict 34, issue #229). A file declaring a newer version fails at load.
const ministersFileVersion = 1

// ministersFile is the 1.0 document shape: `version: 1` followed by a
// `ministers:` sequence of minister mappings. A bare list of minister
// mappings is accepted as a legacy form and read as version 1.
type ministersFile struct {
	Version   int           `yaml:"version"`
	Ministers []MinisterDef `yaml:"ministers"`
}

// parseMinistersFile decodes a ministers.yaml document. The 1.0 shape is
// `version: 1` followed by a `ministers:` sequence of minister mappings; a
// missing `version` is read as 1. A bare top-level list is the legacy form,
// also read as version 1 — removing that support after 1.0 is a deliberate
// breaking change. A version newer than ministersFileVersion fails naming
// the file.
func parseMinistersFile(data []byte, path string) ([]MinisterDef, error) {
	// Legacy form first: a bare top-level list of minister mappings. All
	// user/project override files written before 1.0 are bare lists.
	var legacy []MinisterDef
	if err := yaml.Unmarshal(data, &legacy); err == nil && legacy != nil {
		return legacy, nil
	}

	var doc ministersFile
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if doc.Version > ministersFileVersion {
		return nil, fmt.Errorf("%s: unsupported ministers.yaml version %d (this binary understands version %d)", path, doc.Version, ministersFileVersion)
	}
	if doc.Version == 0 {
		// A mapping without `version` — read as version 1.
		doc.Version = ministersFileVersion
	}
	return doc.Ministers, nil
}

// validateMinisters checks every def's `model` field, naming the minister
// and the file in any error.
func validateMinisters(defs []MinisterDef, path string) error {
	for _, d := range defs {
		if d.Model == "" {
			continue
		}
		if _, err := SplitMinisterModel(d.Model); err != nil {
			return fmt.Errorf("%s: minister %q: %w", path, d.ID, err)
		}
	}
	return nil
}

// LoadMinisters parses the embedded builtin ministers YAML.
func LoadMinisters() ([]MinisterDef, error) {
	defs, err := parseMinistersFile(builtinMinistersYAML, "userconf/ministers.yaml")
	if err != nil {
		return nil, err
	}
	if err := validateMinisters(defs, "userconf/ministers.yaml"); err != nil {
		return nil, err
	}
	return defs, nil
}

// LoadAllMinisters loads and merges minister definitions from all sources:
// 1. Embedded builtin ministers (userconf/ministers.yaml)
// 2. User home config: ~/.config/asimi/ministers.yaml
// 3. Project config: .agents/ministers.yaml
// Later sources override earlier ones by id.
func LoadAllMinisters(projectDir string) ([]MinisterDef, error) {
	byID := make(map[string]MinisterDef)

	// 1. Embedded builtins
	builtins, err := LoadMinisters()
	if err != nil {
		return nil, err
	}
	for _, d := range builtins {
		byID[d.ID] = d
	}

	// 2. User home config
	home, err := os.UserHomeDir()
	if err == nil {
		userPath := filepath.Join(home, ".config", "asimi", "ministers.yaml")
		if err := mergeMinistersFromFile(userPath, byID); err != nil {
			return nil, fmt.Errorf("loading user ministers: %w", err)
		}
	}

	// 3. Project config
	if projectDir != "" {
		projectPath := filepath.Join(projectDir, ".agents", "ministers.yaml")
		if err := mergeMinistersFromFile(projectPath, byID); err != nil {
			return nil, fmt.Errorf("loading project ministers: %w", err)
		}
	}

	defs := make([]MinisterDef, 0, len(byID))
	for _, d := range byID {
		defs = append(defs, d)
	}
	return defs, nil
}

// mergeMinistersFromFile loads minister defs from a YAML file and merges
// them into the map by id. An override is a full replacement of the builtin
// MinisterDef: every field (title, kanji, role, greeting, extra_tools,
// permissions, model) is taken from the override, and unset fields become
// empty — they do not inherit the builtin's values.
func mergeMinistersFromFile(path string, byID map[string]MinisterDef) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}

	defs, err := parseMinistersFile(data, path)
	if err != nil {
		return err
	}
	if err := validateMinisters(defs, path); err != nil {
		return err
	}
	for _, d := range defs {
		byID[d.ID] = d
	}
	return nil
}

// LookupByID returns the MinisterDef with the given id from the slice,
// or a zero-value MinisterDef with just the ID set if not found.
func LookupByID(defs []MinisterDef, id string) MinisterDef {
	for _, d := range defs {
		if d.ID == id {
			return d
		}
	}
	return MinisterDef{ID: id}
}

// LookupMap converts a slice of MinisterDefs into a map keyed by ID.
func LookupMap(defs []MinisterDef) map[string]MinisterDef {
	m := make(map[string]MinisterDef, len(defs))
	for _, d := range defs {
		m[d.ID] = d
	}
	return m
}
