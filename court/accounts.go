// Package court contains the core ministers and orchestration logic.
package court

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/afittestide/asimi/internal/keyring"
	"github.com/afittestide/asimi/internal/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// BifrostLogger wraps slog.Logger to implement schemas.Logger
type BifrostLogger struct {
	logger *slog.Logger
}

func (l *BifrostLogger) log(level slog.Level, msg string, args ...any) {
	if len(args) > 0 {
		l.logger.Log(context.Background(), level, fmt.Sprintf(msg, args...))
	} else {
		l.logger.Log(context.Background(), level, msg)
	}
}
func (l *BifrostLogger) Debug(msg string, args ...any)          { l.log(slog.LevelDebug, msg, args...) }
func (l *BifrostLogger) Info(msg string, args ...any)           { l.log(slog.LevelInfo, msg, args...) }
func (l *BifrostLogger) Warn(msg string, args ...any)           { l.log(slog.LevelWarn, msg, args...) }
func (l *BifrostLogger) Error(msg string, args ...any)          { l.log(slog.LevelError, msg, args...) }
func (l *BifrostLogger) Fatal(msg string, args ...any)          { l.log(slog.LevelError, msg, args...) }
func (l *BifrostLogger) SetLevel(schemas.LogLevel)              {}
func (l *BifrostLogger) SetOutputType(schemas.LoggerOutputType) {}
func (l *BifrostLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

// NewBifrostLogger creates a BifrostLogger wrapping the provided slog.Logger
func NewBifrostLogger(logger *slog.Logger) *BifrostLogger {
	return &BifrostLogger{logger: logger}
}

// Account implements schemas.Account using the OS keyring for credential storage.
// When apiKeys is populated (sandbox/daemon mode), keys are read from the map
// first; providers absent from the map fall through to keyring for backward
// compatibility with in-process mode.
type Account struct {
	requestTimeout      int
	streamIdleTimeout   int
	maxRetries          int
	baseURL             string
	apiKeys             map[string]string
	codexAccountID      string
	allowPrivateNetwork bool
}

// NewAccount creates a new Account implementation backed by the OS keyring.
func NewAccount(requestTimeout, streamIdleTimeout, maxRetries int, baseURL string, allowPrivateNetwork bool) schemas.Account {
	return &Account{requestTimeout: requestTimeout, streamIdleTimeout: streamIdleTimeout, maxRetries: maxRetries, baseURL: baseURL, allowPrivateNetwork: allowPrivateNetwork}
}

// NewAccountWithKeys creates a new Account that reads API keys from the given
// map first, falling through to keyring for providers not present in the map.
// Environment-variable reads are removed from the primary path; the caller
// (typically the daemon) is responsible for populating the map from env vars
// or any other source.
func NewAccountWithKeys(requestTimeout, streamIdleTimeout, maxRetries int, baseURL string, apiKeys map[string]string, codexAccountID string, allowPrivateNetwork bool) schemas.Account {
	return &Account{requestTimeout: requestTimeout, streamIdleTimeout: streamIdleTimeout, maxRetries: maxRetries, baseURL: baseURL, apiKeys: apiKeys, codexAccountID: codexAccountID, allowPrivateNetwork: allowPrivateNetwork}
}

// GetConfiguredProviders returns providers that have credentials configured.
// Iterates over schemas.StandardProviders, returning providers that have
// credentials in the apiKeys map or keyring. Bedrock is included when AWS
// credential pairs are present.
func (a *Account) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	var providers []schemas.ModelProvider

	for _, sp := range schemas.StandardProviders {
		providerStr := string(sp)

		// Bedrock uses the single AWS credential pair, not single API keys
		if providerStr == "bedrock" {
			if a.hasBedrockCredentials() {
				providers = append(providers, sp)
			}
			continue
		}
		// Vertex AI authenticates via gcloud ADC, not a single API key
		if providerStr == "vertex" {
			if a.hasVertexCredentials() {
				providers = append(providers, sp)
			}
			continue
		}
		if a.hasProviderCredentials(providerStr) {
			providers = append(providers, sp)
		}
	}
	// TODO: add local llama when port available

	return providers, nil
}

// hasBedrockCredentials checks for AWS credential pairs in the apiKeys map
// or environment variables.
func (a *Account) hasBedrockCredentials() bool {
	if a.apiKeys != nil {
		if a.apiKeys["AWS_ACCESS_KEY_ID"] != "" && a.apiKeys["AWS_SECRET_ACCESS_KEY"] != "" {
			return true
		}
		return a.apiKeys["AWS_USE_DEFAULT_CHAIN"] == "true"
	}
	return hasAWSEnvCredentials() || HasAWSChainCredentials()
}

// hasProviderCredentials checks if a provider has credentials in the apiKeys
// map or keyring. For daemon mode (apiKeys != nil), only the map is checked.
// For in-process mode, keyring is checked as fallback.
func (a *Account) hasProviderCredentials(providerStr string) bool {
	if a.apiKeys != nil {
		// Daemon mode: check the apiKeys map
		if apiKey, ok := a.apiKeys[providerStr]; ok && apiKey != "" {
			return true
		}
		// Provider not in map — skip keyring fallback in daemon mode
		return false
	}

	// In-process mode: check keyring
	// Resolve the keyring key name (gemini → googleai for backward compat)
	krProvider := providerStr
	apiKey, err := keyring.GetAPIKey(krProvider)
	return err == nil && apiKey != ""
}

// hasAWSEnvCredentials checks if standard AWS environment variables are set.
// This enables Bedrock provider support without explicit key storage.
func hasAWSEnvCredentials() bool {
	return os.Getenv("AWS_ACCESS_KEY_ID") != "" && os.Getenv("AWS_SECRET_ACCESS_KEY") != ""
}

// hasVertexCredentials checks for gcloud Application Default Credentials in the
// apiKeys map (daemon mode) or environment variables (in-process mode). Project
// is the gating dimension; region may default to "global" per bifrost.
func (a *Account) hasVertexCredentials() bool {
	return a.vertexProject() != ""
}

// vertexProject resolves the GCP project. The apiKeys map is authoritative in
// daemon mode; in-process mode falls back to gcloud's active configuration so
// `gcloud config set project` is enough to authenticate Vertex AI.
func (a *Account) vertexProject() string {
	if a.apiKeys != nil {
		return a.apiKeys["GOOGLE_CLOUD_PROJECT"]
	}
	return utils.GCloudProject()
}

// vertexEnv reads a gcloud env value from the apiKeys map (daemon mode) or
// environment variables (in-process mode), with the same dual-path discipline
// as the AWS credential reads.
func (a *Account) vertexEnv(env string) string {
	if a.apiKeys != nil {
		return a.apiKeys[env]
	}
	return os.Getenv(env)
}

// readVertexCredentials reads the service-account JSON contents for Vertex
// from GOOGLE_APPLICATION_CREDENTIALS. The env var may hold the JSON directly
// or a path to a service-account file. Returns "" so default ADC is used when
// unset or unreadable — mirroring the all-gcloud-env design.
func (a *Account) readVertexCredentials() string {
	raw := a.vertexEnv("GOOGLE_APPLICATION_CREDENTIALS")
	if raw == "" {
		return ""
	}
	// If it's already JSON (starts with '{'), pass it through directly.
	if strings.HasPrefix(strings.TrimSpace(raw), "{") {
		return raw
	}
	// Otherwise treat it as a path to a credentials file (standard gcloud usage).
	data, err := os.ReadFile(raw)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// GetKeysForProvider returns API keys or OAuth tokens for a given provider
func (a *Account) GetKeysForProvider(ctx context.Context, provider schemas.ModelProvider) ([]schemas.Key, error) {
	providerStr := string(provider)

	// Primary path: read from the injected apiKeys map (sandbox/daemon mode).
	if a.apiKeys != nil {
		// Special handling for Vertex: gcloud ADC, not a single API key.
		if providerStr == "vertex" {
			return a.vertexKeys(), nil
		}

		// Special handling for Bedrock: check for AWS credentials in the map
		if providerStr == "bedrock" {
			accessKey := a.apiKeys["AWS_ACCESS_KEY_ID"]
			secretKey := a.apiKeys["AWS_SECRET_ACCESS_KEY"]
			region := awsRegion(func(k string) string { return a.apiKeys[k] })
			if accessKey != "" && secretKey != "" {
				return []schemas.Key{bedrockKey(accessKey, secretKey, a.apiKeys["AWS_SESSION_TOKEN"], region)}, nil
			}
			// Keyless: Bifrost resolves and refreshes credentials itself.
			if a.apiKeys["AWS_USE_DEFAULT_CHAIN"] == "true" {
				return []schemas.Key{bedrockKey("", "", "", region)}, nil
			}
			// No AWS credentials in map — return empty, don't fall through to keyring
			return []schemas.Key{}, nil
		}

		if apiKey, ok := a.apiKeys[providerStr]; ok && apiKey != "" {
			enabled := true
			return []schemas.Key{
				{ID: providerStr + "_apikey", Name: providerStr + " API Key", Value: schemas.SecretVar{Val: apiKey}, Models: []string{"*"}, Weight: 1.0, Enabled: &enabled},
			}, nil
		}
		// Provider is in the map but empty — skip keyring fallback; the
		// caller explicitly provided no key for this provider.
		if _, exists := a.apiKeys[providerStr]; exists {
			return []schemas.Key{}, nil
		}
	}

	// Fallback: keyring-backed path for in-process mode (providers not in the map).

	// Vertex via gcloud ADC survives the fallback path too; it never falls
	// through to the single-API-key keyring path.
	if providerStr == "vertex" {
		return a.vertexKeys(), nil
	}

	// Bedrock via keyring: only if AWS keys were injected into the map or
	// discovered through keyring. Env-var-only Bedrock is the client's
	// responsibility when using NewAccountWithKeys.
	if providerStr == "bedrock" {
		if a.apiKeys == nil {
			region := awsRegion(os.Getenv)
			if hasAWSEnvCredentials() {
				return []schemas.Key{bedrockKey(os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY"), os.Getenv("AWS_SESSION_TOKEN"), region)}, nil
			}
			if HasAWSChainCredentials() {
				return []schemas.Key{bedrockKey("", "", "", region)}, nil
			}
		}
		// When apiKeys map is in use and "bedrock" wasn't provided, check
		// keyring as a last resort.
		apiKey, err := keyring.GetAPIKey(providerStr)
		if err == nil && apiKey != "" {
			enabled := true
			return []schemas.Key{
				{ID: providerStr + "_apikey", Name: providerStr + " API Key", Value: schemas.SecretVar{Val: apiKey}, Models: []string{"*"}, Weight: 1.0, Enabled: &enabled},
			}, nil
		}
		return []schemas.Key{}, nil
	}

	// Resolve the Bifrost provider string to the keyring key name.
	// The keyring stores Google AI keys under "googleai", but Bifrost uses "gemini".
	krProvider := providerStr
	if providerStr == "gemini" {
		krProvider = "googleai"
	}

	apiKey, err := keyring.GetAPIKey(krProvider)
	if err == nil && apiKey != "" {
		enabled := true
		return []schemas.Key{
			{ID: providerStr + "_apikey", Name: providerStr + " API Key", Value: schemas.SecretVar{Val: apiKey}, Models: []string{"*"}, Weight: 1.0, Enabled: &enabled},
		}, nil
	}

	return []schemas.Key{}, nil
}

// vertexKeys builds the single Vertex key when the gcloud project is
// configured using gcloud Application Default Credentials. Returns an empty
// slice when no project is configured so vertex is not presented.
func (a *Account) vertexKeys() []schemas.Key {
	project := a.vertexProject()
	if project == "" {
		return []schemas.Key{}
	}
	region := a.vertexEnv("GOOGLE_CLOUD_REGION")
	// Bifrost's primary chat paths (ChatCompletion*) hard-require a non-empty
	// region, so default an unset one to "global" — mirroring bifrost's own
	// Passthrough convention and the docs' "optional, defaults to global".
	if region == "" {
		region = "global"
	}
	enabled := true
	key := schemas.Key{
		ID:      "vertex_gcloud",
		Name:    "Vertex AI (gcloud ADC)",
		Models:  []string{"*"},
		Weight:  1.0,
		Enabled: &enabled,
		VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID: schemas.SecretVar{Val: project},
			Region:    schemas.SecretVar{Val: region},
			// Empty AuthCredentials relies on google.FindDefaultCredentials
			// (gcloud ADC). Only populated when GOOGLE_APPLICATION_CREDENTIALS
			// carries service-account JSON or a readable file path.
			AuthCredentials: schemas.SecretVar{Val: a.readVertexCredentials()},
		},
	}
	return []schemas.Key{key}
}

// normalizeBaseURL reduces a configured base URL to the host root the
// bifrost SDK expects: no trailing slash and no trailing "/v1", and an
// https:// scheme prepended when one is missing. Bifrost appends the API
// path itself (e.g. "/v1/chat/completions"), so a base_url carrying /v1
// would double the segment and 404 with a misleading "Not Found".
func normalizeBaseURL(raw string) string {
	u := strings.TrimSpace(raw)
	if u == "" {
		return ""
	}
	u = strings.TrimRight(u, "/")
	// Trim a trailing "/v1" (case-insensitive), tolerating the slash we
	// just removed above as well as one still attached.
	if len(u) >= 3 && strings.EqualFold(u[len(u)-3:], "/v1") {
		u = strings.TrimRight(u[:len(u)-3], "/")
	}
	if !strings.Contains(u, "://") {
		u = "https://" + u
	}
	return u
}

// getBaseURLFromEnv returns the normalized base URL from the provider's
// convention-based environment variable: strings.ToUpper(provider) + "_BASE_URL".
// Note: this plain convention misses the special cases — azure really uses
// AZURE_OPENAI_BASE_URL and googleai uses GEMINI_BASE_URL (see
// provider_meta.go's providerBaseURLEnvVar, which this package can't import).
// Hoisting that table to one shared location is tracked as a follow-up ling.
func getBaseURLFromEnv(provider string) string {
	envVar := strings.ToUpper(provider) + "_BASE_URL"
	return normalizeBaseURL(os.Getenv(envVar))
}

// effectiveBaseURL resolves the base URL a provider will actually be
// requested at: a configured value wins, then the provider's env-var
// convention, then "" (the provider default baked into the SDK).
func effectiveBaseURL(provider schemas.ModelProvider, configured string) string {
	if configured != "" {
		return normalizeBaseURL(configured)
	}
	return getBaseURLFromEnv(string(provider))
}

// GetConfigForProvider returns network configuration for a provider
func (a *Account) GetConfigForProvider(provider schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	networkConfig := schemas.DefaultNetworkConfig
	networkConfig.AllowPrivateNetwork = a.allowPrivateNetwork
	if a.requestTimeout > 0 {
		networkConfig.DefaultRequestTimeoutInSeconds = a.requestTimeout
	}
	if a.streamIdleTimeout > 0 {
		networkConfig.StreamIdleTimeoutInSeconds = a.streamIdleTimeout
	}
	if a.maxRetries > 0 {
		networkConfig.MaxRetries = a.maxRetries
	}
	if baseURL := effectiveBaseURL(provider, a.baseURL); baseURL != "" {
		networkConfig.BaseURL = baseURL
		slog.Debug("base URL resolved", "provider", provider, "base_url", networkConfig.BaseURL)
	} else {
		slog.Debug("base URL using provider default", "provider", provider)
	}
	// Surface the relaxed SSRF posture. This is operator opt-in
	// (llm.allow_private_network); when on, base_url must remain
	// operator-controlled, never model- or tool-settable.
	if networkConfig.AllowPrivateNetwork {
		slog.Warn("private-network provider egress enabled", "provider", provider, "base_url", networkConfig.BaseURL)
	}
	if networkConfig.BaseURL != "" {
		// Log the effective URL bifrost will actually request so a future
		// 404 self-diagnoses: bifrost appends ChatPathFragment.
		slog.Debug("effective base URL", "provider", provider, "base_url", networkConfig.BaseURL, "chat_endpoint", networkConfig.BaseURL+ChatPathFragment)
	}

	// Identify asimi to every provider. Bifrost's SetExtraHeaders only sets
	// a header when it's absent, so these can't clobber Authorization etc.
	// bifrost v1.20.0 types header values as SecretVar; these are literal
	// values, so the Val field is set directly rather than via NewSecretVar,
	// which would resolve an "env."/"vault." prefix.
	headers := map[string]schemas.SecretVar{
		"User-Agent": {Val: "asimi/" + utils.AsimiVersion},
		"originator": {Val: "asimi"},
	}
	// Codex OAuth: set the chatgpt-account-id header so the backend routes
	// requests to the correct organization.
	if provider == schemas.OpenAI && a.codexAccountID != "" {
		headers["chatgpt-account-id"] = schemas.SecretVar{Val: a.codexAccountID}
	}
	// OpenRouter app attribution: HTTP-Referer + X-Title surface asimi on
	// openrouter.ai/rankings and in users' dashboards.
	if provider == schemas.OpenRouter {
		headers["HTTP-Referer"] = schemas.SecretVar{Val: "https://github.com/afittestide/asimi"}
		headers["X-Title"] = schemas.SecretVar{Val: "Asimi"}
	}
	networkConfig.ExtraHeaders = headers

	config := &schemas.ProviderConfig{
		NetworkConfig: networkConfig,
		Logger:        NewBifrostLogger(slog.Default()),
	}

	// Custom provider support: if the provider is not a standard bifrost
	// provider, configure it as a custom provider with an OpenAI-compatible
	// base provider type. This allows providers like z-ai to be added via
	// configuration without code changes.
	if !isStandardProvider(provider) {
		baseURL := getBaseURLFromEnv(string(provider))
		if baseURL != "" {
			config.CustomProviderConfig = &schemas.CustomProviderConfig{
				CustomProviderKey: string(provider),
				BaseProviderType:  schemas.OpenAI,
			}
			slog.Debug("configured custom provider", "provider", provider, "base_url", baseURL)
		}
	}

	return config, nil
}

// isStandardProvider returns true if the provider is in schemas.StandardProviders.
func isStandardProvider(provider schemas.ModelProvider) bool {
	for _, sp := range schemas.StandardProviders {
		if sp == provider {
			return true
		}
	}
	return false
}
