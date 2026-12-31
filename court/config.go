package court

import (
	"fmt"
	"log/slog"

	"github.com/afittestide/asimi/internal/ministers"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
)

// ConfiguredProvider is satisfied by a client that can report which LLM
// providers are configured (i.e. have credentials).
type ConfiguredProvider interface {
	// GetConfiguredProviders reports the configured providers.
	GetConfiguredProviders() ([]schemas.ModelProvider, error)
}

// The compile-time pin guarantees *bifrost.Bifrost satisfies ConfiguredProvider,
// so the type assertion in ValidateMinisterProviders can never silently skip
// the production client (the interface-drift failure mode the Chancellor vetoed).
var _ ConfiguredProvider = (*bifrost.Bifrost)(nil)

// defsFromMap flattens a minister-def map into a slice, in no particular
// order — order is irrelevant to validation.
func defsFromMap(byID map[string]ministers.MinisterDef) []ministers.MinisterDef {
	defs := make([]ministers.MinisterDef, 0, len(byID))
	for _, d := range byID {
		defs = append(defs, d)
	}
	return defs
}

// ValidateMinisterProviders checks that every minister whose def pins a
// `model:` names a provider the client actually has configured, so an
// unconfigured provider fails at load instead of at the first request.
// Ministers without a `model:` are not checked — they use the configured
// provider, whose failure today is discovered at first request.
func ValidateMinisterProviders(client interface{}, defs []ministers.MinisterDef) error {
	if client == nil {
		return nil
	}
	cp, ok := client.(ConfiguredProvider)
	if !ok {
		return nil
	}
	providers, err := cp.GetConfiguredProviders()
	if err != nil {
		// Fail-open: a provider-listing hiccup must not brick the court at
		// load — but the tolerance is logged so it is observable.
		slog.Debug("skipping minister provider validation: listing configured providers failed", "error", err)
		return nil
	}
	have := make(map[string]bool, len(providers))
	for _, p := range providers {
		have[string(p)] = true
	}
	for _, d := range defs {
		if d.Model == "" {
			continue
		}
		m, err := ministers.SplitMinisterModel(d.Model)
		if err != nil {
			return fmt.Errorf("minister %q: %w", d.ID, err)
		}
		if !have[m.Provider] {
			return fmt.Errorf("minister %q: provider %q is not configured — add credentials with :login %s", d.ID, m.Provider, m.Provider)
		}
	}
	return nil
}

// MinisterModelConfig resolves the SessionConfig a minister with the given
// def runs on: the global config, with the minister's own `model` applied
// above it (edict 34). A nil def or a def without `model` yields the
// configured config unchanged. The returned value is a shallow copy with a
// replaced LLM section — safe because LLMConfig is a flat value struct.
func MinisterModelConfig(def *ministers.MinisterDef, cfg *SessionConfig) *SessionConfig {
	if def == nil || def.Model == "" || cfg == nil {
		return cfg
	}
	m, err := ministers.SplitMinisterModel(def.Model)
	if err != nil || m == nil {
		return cfg
	}
	clone := *cfg
	clone.LLM.Provider = m.Provider
	clone.LLM.Model = m.Model
	return &clone
}
