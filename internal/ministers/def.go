package ministers

import (
	"fmt"
	"strings"
)

// MinisterDef defines a minister's identity and capabilities in YAML.
type MinisterDef struct {
	ID          string   `yaml:"id"`
	Role        string   `yaml:"role"`
	Permissions string   `yaml:"permissions"`
	Title       string   `yaml:"title,omitempty"`
	Kanji       string   `yaml:"kanji,omitempty"`
	Greeting    string   `yaml:"greeting,omitempty"`
	ExtraTools  []string `yaml:"extra_tools,omitempty"`
	// Model optionally pins this minister to its own provider/model,
	// written as <provider>/<model> (e.g. anthropic/claude-sonnet-5-5).
	// Empty keeps the configured provider/model (edict 34, issue #229).
	Model string `yaml:"model,omitempty"`
}

// Label returns the display label for a minister: just the English title.
// The kanji field is kept for minister identity (greetings, system prompts)
// but is not shown in tab labels.
func (d MinisterDef) Label() string {
	return d.Title
}

// MinisterModel holds a minister's provider/model split of the `model` field.
type MinisterModel struct {
	Provider string
	Model    string
}

// SplitMinisterModel splits a minister's `model` field into its provider and
// model parts. The value must be <provider>/<model>; it is split on the FIRST
// slash because some model IDs themselves contain slashes (e.g.
// openrouter/qwen/qwen3-max). Returns nil when the value is empty.
func SplitMinisterModel(value string) (*MinisterModel, error) {
	if value == "" {
		return nil, nil
	}
	provider, model, found := strings.Cut(value, "/")
	if !found {
		return nil, fmt.Errorf("invalid model %q: expected <provider>/<model>", value)
	}
	if provider == "" || model == "" {
		return nil, fmt.Errorf("invalid model %q: provider and model must both be non-empty", value)
	}
	return &MinisterModel{Provider: provider, Model: model}, nil
}
