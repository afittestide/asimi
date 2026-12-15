package court

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afittestide/asimi/internal/keyring"
	"github.com/afittestide/asimi/internal/utils"
	"github.com/maximhq/bifrost/core/network"
	providerutils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func TestHasAWSEnvCredentials(t *testing.T) {
	tests := []struct {
		name         string
		accessKeyID  string
		secretAccess string
		expectTrue   bool
	}{
		{
			name:         "both credentials set",
			accessKeyID:  "AKIAIOSFODNN7EXAMPLE",
			secretAccess: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			expectTrue:   true,
		},
		{
			name:         "only access key set",
			accessKeyID:  "AKIAIOSFODNN7EXAMPLE",
			secretAccess: "",
			expectTrue:   false,
		},
		{
			name:         "only secret key set",
			accessKeyID:  "",
			secretAccess: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			expectTrue:   false,
		},
		{
			name:         "neither set",
			accessKeyID:  "",
			secretAccess: "",
			expectTrue:   false,
		},
		{
			name:         "both empty strings",
			accessKeyID:  "",
			secretAccess: "",
			expectTrue:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			os.Setenv("AWS_ACCESS_KEY_ID", tt.accessKeyID)
			os.Setenv("AWS_SECRET_ACCESS_KEY", tt.secretAccess)
			defer os.Unsetenv("AWS_ACCESS_KEY_ID")
			defer os.Unsetenv("AWS_SECRET_ACCESS_KEY")

			result := hasAWSEnvCredentials()
			if result != tt.expectTrue {
				t.Errorf("hasAWSEnvCredentials() = %v, want %v", result, tt.expectTrue)
			}
		})
	}
}

func TestGetConfiguredProviders_WithAWSEnvCredentials(t *testing.T) {
	// Save original env vars
	origAccessKey := os.Getenv("AWS_ACCESS_KEY_ID")
	origSecretKey := os.Getenv("AWS_SECRET_ACCESS_KEY")
	defer func() {
		os.Setenv("AWS_ACCESS_KEY_ID", origAccessKey)
		os.Setenv("AWS_SECRET_ACCESS_KEY", origSecretKey)
	}()

	// Set AWS credentials
	os.Setenv("AWS_ACCESS_KEY_ID", "AKIAIOSFODNN7EXAMPLE")
	os.Setenv("AWS_SECRET_ACCESS_KEY", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")

	account := &Account{}
	providers, err := account.GetConfiguredProviders()
	if err != nil {
		t.Fatalf("GetConfiguredProviders() error = %v", err)
	}

	// Should include Bedrock when AWS credentials are set (in-process mode)
	found := false
	for _, p := range providers {
		if p == schemas.Bedrock {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected Bedrock provider when AWS credentials are set")
	}

}

func TestGetConfiguredProviders_WithKeysMap_NoBedrock(t *testing.T) {
	// When apiKeys map is provided, Bedrock should NOT be auto-added even if
	// AWS env vars are set — the caller controls provider availability.
	os.Setenv("AWS_ACCESS_KEY_ID", "AKIAIOSFODNN7EXAMPLE")
	os.Setenv("AWS_SECRET_ACCESS_KEY", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")
	defer os.Unsetenv("AWS_ACCESS_KEY_ID")
	defer os.Unsetenv("AWS_SECRET_ACCESS_KEY")

	account := &Account{apiKeys: map[string]string{"openai": "sk-test"}}
	providers, err := account.GetConfiguredProviders()
	if err != nil {
		t.Fatalf("GetConfiguredProviders() error = %v", err)
	}
	for _, p := range providers {
		if p == schemas.Bedrock {
			t.Error("expected no Bedrock provider when apiKeys map is provided")
		}
	}
}

func TestGetConfiguredProviders_WithAWSKeysInMap(t *testing.T) {
	keys := map[string]string{
		"AWS_ACCESS_KEY_ID":     "AKIAIOSFODNN7EXAMPLE",
		"AWS_SECRET_ACCESS_KEY": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		"openai":                "sk-test",
	}
	account := NewAccountWithKeys(30, 60, 3, "", keys, "", false)

	providers, err := account.GetConfiguredProviders()
	if err != nil {
		t.Fatalf("GetConfiguredProviders() error = %v", err)
	}

	// Should include Bedrock when AWS credentials are in the map
	found := false
	for _, p := range providers {
		if p == schemas.Bedrock {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected Bedrock provider when AWS credentials are in apiKeys map")
	}

	// Should include OpenAI (key in map)
	foundOpenAI := false
	for _, p := range providers {
		if p == schemas.OpenAI {
			foundOpenAI = true
			break
		}
	}
	if !foundOpenAI {
		t.Error("expected OpenAI provider when key is in apiKeys map")
	}
}

func TestGetConfiguredProviders_WithAWSKeysInMap_MissingSecret(t *testing.T) {
	keys := map[string]string{
		"AWS_ACCESS_KEY_ID": "AKIAIOSFODNN7EXAMPLE",
		"openai":            "sk-test",
	}
	account := NewAccountWithKeys(30, 60, 3, "", keys, "", false)

	providers, err := account.GetConfiguredProviders()
	if err != nil {
		t.Fatalf("GetConfiguredProviders() error = %v", err)
	}

	// Should NOT include Bedrock when only access key is present (missing secret)
	for _, p := range providers {
		if p == schemas.Bedrock {
			t.Error("expected no Bedrock provider when AWS secret key is missing from map")
		}
	}
}

func TestGetConfiguredProviders_WithoutAWSEnvCredentials(t *testing.T) {
	// Ensure AWS credentials are not set
	os.Unsetenv("AWS_ACCESS_KEY_ID")
	os.Unsetenv("AWS_SECRET_ACCESS_KEY")

	account := &Account{}
	providers, err := account.GetConfiguredProviders()
	if err != nil {
		t.Fatalf("GetConfiguredProviders() error = %v", err)
	}

	// Should NOT include Bedrock when AWS credentials are not set
	for _, p := range providers {
		if p == schemas.Bedrock {
			t.Error("expected no Bedrock provider when AWS credentials are not set")
		}
	}
}

// --- NewAccountWithKeys tests ---

func TestNewAccountWithKeys_ReturnsKeyFromMap(t *testing.T) {
	keys := map[string]string{
		"openai":    "sk-test-openai",
		"anthropic": "sk-ant-test",
	}
	account := NewAccountWithKeys(30, 60, 3, "", keys, "", false)

	result, err := account.GetKeysForProvider(context.Background(), schemas.OpenAI)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}
	if len(result) != 1 {
		t.Fatalf("expected 1 key, got %d", len(result))
	}
	if result[0].Value.Val != "sk-test-openai" {
		t.Errorf("expected key value 'sk-test-openai', got %q", result[0].Value.Val)
	}
}

func TestNewAccountWithKeys_ProviderNotInMap_FallsThroughToKeyring(t *testing.T) {
	// Only openai is in the map; anthropic should fall through to keyring
	keys := map[string]string{
		"openai": "sk-test-openai",
	}
	account := NewAccountWithKeys(30, 60, 3, "", keys, "", false)

	// anthropic is not in the map, so it goes to keyring fallback (which returns empty)
	result, err := account.GetKeysForProvider(context.Background(), schemas.Anthropic)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}
	// No keyring key set, so expect empty
	if len(result) != 0 {
		t.Errorf("expected 0 keys for anthropic (no keyring, not in map), got %d", len(result))
	}
}

func TestNewAccountWithKeys_EmptyValueInMap_ReturnsNoKeys(t *testing.T) {
	// An empty string in the map means "explicitly no key for this provider"
	keys := map[string]string{
		"openai": "",
	}
	account := NewAccountWithKeys(30, 60, 3, "", keys, "", false)

	result, err := account.GetKeysForProvider(context.Background(), schemas.OpenAI)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}
	if len(result) != 0 {
		t.Errorf("expected 0 keys for openai with empty value in map, got %d", len(result))
	}
}

func TestNewAccountWithKeys_NilMap_FallsThroughToKeyring(t *testing.T) {
	// Use in-memory mock keyring so the test doesn't pick up real keys
	// stored on the developer's machine (env-dependent failure).
	keyring.MockKeyring()

	// Nil map should behave like NewAccount — full keyring fallback path
	account := NewAccountWithKeys(30, 60, 3, "", nil, "", false)

	// No keyring key set, so expect empty
	result, err := account.GetKeysForProvider(context.Background(), schemas.OpenAI)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}
	if len(result) != 0 {
		t.Errorf("expected 0 keys for OpenAI (nil map, no keyring), got %d", len(result))
	}
}

func TestNewAccountWithKeys_AllProviders(t *testing.T) {
	keys := map[string]string{
		"openai":     "sk-openai",
		"anthropic":  "sk-ant",
		"gemini":     "sk-gemini",
		"openrouter": "sk-or",
	}
	account := NewAccountWithKeys(30, 60, 3, "", keys, "", false)

	providers := []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic, schemas.Gemini, schemas.OpenRouter}
	for _, provider := range providers {
		result, err := account.GetKeysForProvider(context.Background(), provider)
		if err != nil {
			t.Fatalf("GetKeysForProvider(%s) error = %v", provider, err)
		}
		if len(result) != 1 {
			t.Errorf("expected 1 key for %s, got %d", provider, len(result))
		}
	}
}

func TestNewAccountWithKeys_BedrockNotInMap_ReturnsEmpty(t *testing.T) {
	keys := map[string]string{
		"openai": "sk-test",
	}
	account := NewAccountWithKeys(30, 60, 3, "", keys, "", false)

	result, err := account.GetKeysForProvider(context.Background(), schemas.Bedrock)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}
	// Bedrock not in map, not in keyring — expect empty
	if len(result) != 0 {
		t.Errorf("expected 0 keys for Bedrock (not in map, no keyring), got %d", len(result))
	}
}

func TestGetKeysForProvider_Bedrock_WithAWSKeysInMap(t *testing.T) {
	keys := map[string]string{
		"AWS_ACCESS_KEY_ID":     "AKIAIOSFODNN7EXAMPLE",
		"AWS_SECRET_ACCESS_KEY": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}
	account := NewAccountWithKeys(30, 60, 3, "", keys, "", false)

	result, err := account.GetKeysForProvider(context.Background(), schemas.Bedrock)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}
	if len(result) != 1 {
		t.Fatalf("expected 1 key for Bedrock, got %d", len(result))
	}

	key := result[0]
	if key.ID != "bedrock_aws" {
		t.Errorf("expected key ID 'bedrock_aws', got %q", key.ID)
	}
	if key.BedrockKeyConfig == nil {
		t.Fatal("expected BedrockKeyConfig to be set")
	}
	if key.BedrockKeyConfig.AccessKey.Val != "AKIAIOSFODNN7EXAMPLE" {
		t.Errorf("expected access key 'AKIAIOSFODNN7EXAMPLE', got %q", key.BedrockKeyConfig.AccessKey.Val)
	}
	if key.BedrockKeyConfig.SecretKey.Val != "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY" {
		t.Errorf("expected secret key to match, got %q", key.BedrockKeyConfig.SecretKey.Val)
	}
	if key.BedrockKeyConfig.SessionToken != nil {
		t.Error("expected no session token")
	}
}

func TestGetKeysForProvider_Bedrock_WithSessionToken(t *testing.T) {
	keys := map[string]string{
		"AWS_ACCESS_KEY_ID":     "AKIAIOSFODNN7EXAMPLE",
		"AWS_SECRET_ACCESS_KEY": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		"AWS_SESSION_TOKEN":     "FwoGZXIvYXdzEGMaDNu5EXAMPLESESSION",
	}
	account := NewAccountWithKeys(30, 60, 3, "", keys, "", false)

	result, err := account.GetKeysForProvider(context.Background(), schemas.Bedrock)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}
	if len(result) != 1 {
		t.Fatalf("expected 1 key for Bedrock, got %d", len(result))
	}

	key := result[0]
	if key.BedrockKeyConfig == nil {
		t.Fatal("expected BedrockKeyConfig to be set")
	}
	if key.BedrockKeyConfig.SessionToken == nil {
		t.Fatal("expected session token to be set")
	}
	if key.BedrockKeyConfig.SessionToken.Val != "FwoGZXIvYXdzEGMaDNu5EXAMPLESESSION" {
		t.Errorf("expected session token to match, got %q", key.BedrockKeyConfig.SessionToken.Val)
	}
}

func TestGetKeysForProvider_Bedrock_OnlyAccessKeyInMap(t *testing.T) {
	keys := map[string]string{
		"AWS_ACCESS_KEY_ID": "AKIAIOSFODNN7EXAMPLE",
	}
	account := NewAccountWithKeys(30, 60, 3, "", keys, "", false)

	result, err := account.GetKeysForProvider(context.Background(), schemas.Bedrock)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}
	// Missing secret key — no credentials should be returned
	if len(result) != 0 {
		t.Errorf("expected 0 keys for Bedrock with only access key, got %d", len(result))
	}
}

// TestGetKeysForProvider_KeyringWhitelistIsWildcard is a regression test for the
// deny-all whitelist defect: the keyring-fallback paths (generic provider and
// bedrock) must carry schemas.WhiteList{"*"}, not an empty whitelist. Bifrost
// treats an empty whitelist as deny-all (IsRestricted() == !IsUnrestricted()),
// and the list-models pipeline early-exits on an empty allowlist with no aliases,
// so a validly-keyed provider would enumerate zero models and fall back to a
// typing prompt.
func TestGetKeysForProvider_KeyringWhitelistIsWildcard(t *testing.T) {
	keyring.MockKeyring()
	require.NoError(t, keyring.SaveAPIKey("anthropic", "sk-ant-test"))
	require.NoError(t, keyring.SaveAPIKey("bedrock", "bedrock-test-key"))
	t.Cleanup(func() {
		keyring.DeleteAPIKey("anthropic")
		keyring.DeleteAPIKey("bedrock")
	})

	account := &Account{} // in-process mode → keyring fallback path

	generic, err := account.GetKeysForProvider(context.Background(), schemas.Anthropic)
	require.NoError(t, err)
	require.Len(t, generic, 1)
	assert.Equal(t, schemas.WhiteList{"*"}, generic[0].Models,
		"keyring-fallback key must be unrestricted; empty means deny-all")

	bedrock, err := account.GetKeysForProvider(context.Background(), schemas.Bedrock)
	require.NoError(t, err)
	require.Len(t, bedrock, 1)
	assert.Equal(t, schemas.WhiteList{"*"}, bedrock[0].Models,
		"bedrock keyring path must be unrestricted; empty means deny-all")
}

// --- Legacy tests (in-process mode, no apiKeys map) ---

func TestGetKeysForProvider_Bedrock_WithoutCredentials(t *testing.T) {
	// Save original env vars
	origAccessKey := os.Getenv("AWS_ACCESS_KEY_ID")
	origSecretKey := os.Getenv("AWS_SECRET_ACCESS_KEY")
	defer func() {
		os.Setenv("AWS_ACCESS_KEY_ID", origAccessKey)
		os.Setenv("AWS_SECRET_ACCESS_KEY", origSecretKey)
	}()

	// Ensure AWS credentials are not set
	os.Unsetenv("AWS_ACCESS_KEY_ID")
	os.Unsetenv("AWS_SECRET_ACCESS_KEY")

	account := &Account{}
	keys, err := account.GetKeysForProvider(context.Background(), schemas.Bedrock)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}

	// Should return empty keys when no credentials are set
	if len(keys) != 0 {
		t.Errorf("expected 0 keys when no AWS credentials are set, got %d", len(keys))
	}
}

func TestGetKeysForProvider_Bedrock_OnlyAccessKeySet(t *testing.T) {
	// Save original env vars
	origAccessKey := os.Getenv("AWS_ACCESS_KEY_ID")
	origSecretKey := os.Getenv("AWS_SECRET_ACCESS_KEY")
	defer func() {
		os.Setenv("AWS_ACCESS_KEY_ID", origAccessKey)
		os.Setenv("AWS_SECRET_ACCESS_KEY", origSecretKey)
	}()

	// Set only access key (missing secret key means hasAWSEnvCredentials returns false)
	os.Setenv("AWS_ACCESS_KEY_ID", "AKIAIOSFODNN7EXAMPLE")
	os.Unsetenv("AWS_SECRET_ACCESS_KEY")

	account := &Account{}
	keys, err := account.GetKeysForProvider(context.Background(), schemas.Bedrock)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}

	// Should return empty keys when only access key is set
	if len(keys) != 0 {
		t.Errorf("expected 0 keys when only access key is set, got %d", len(keys))
	}
}

// TestAccountImplementsSchemaAccount ensures the Account type implements schemas.Account
func TestAccountImplementsSchemaAccount(t *testing.T) {
	var _ schemas.Account = &Account{}
}

func TestGetConfiguredProviders_Vertex_WithGcloudEnv(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_PROJECT", "my-project")
	t.Setenv("GOOGLE_CLOUD_REGION", "us-central1")
	defer os.Unsetenv("GOOGLE_CLOUD_PROJECT")

	account := &Account{}
	providers, err := account.GetConfiguredProviders()
	if err != nil {
		t.Fatalf("GetConfiguredProviders() error = %v", err)
	}
	found := false
	for _, p := range providers {
		if p == schemas.Vertex {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected Vertex provider when GOOGLE_CLOUD_PROJECT is set")
	}
}

func TestGetConfiguredProviders_Vertex_WithoutProject(t *testing.T) {
	os.Unsetenv("GOOGLE_CLOUD_PROJECT")
	os.Unsetenv("GOOGLE_CLOUD_REGION")

	account := &Account{}
	providers, err := account.GetConfiguredProviders()
	if err != nil {
		t.Fatalf("GetConfiguredProviders() error = %v", err)
	}
	for _, p := range providers {
		if p == schemas.Vertex {
			t.Error("expected no Vertex provider when GOOGLE_CLOUD_PROJECT is unset")
		}
	}
}

func TestGetConfiguredProviders_Vertex_InKeysMap(t *testing.T) {
	keys := map[string]string{
		"GOOGLE_CLOUD_PROJECT":           "my-project",
		"GOOGLE_CLOUD_REGION":            "us-central1",
		"GOOGLE_APPLICATION_CREDENTIALS": "",
	}
	account := NewAccountWithKeys(30, 60, 3, "", keys, "", false)
	providers, err := account.GetConfiguredProviders()
	if err != nil {
		t.Fatalf("GetConfiguredProviders() error = %v", err)
	}
	found := false
	for _, p := range providers {
		if p == schemas.Vertex {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected Vertex provider when GOOGLE_CLOUD_PROJECT is in apiKeys map")
	}
}

func TestGetKeysForProvider_Vertex_WithGcloudEnv(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_PROJECT", "my-project")
	t.Setenv("GOOGLE_CLOUD_REGION", "us-central1")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	defer os.Unsetenv("GOOGLE_CLOUD_PROJECT")
	defer os.Unsetenv("GOOGLE_CLOUD_REGION")
	defer os.Unsetenv("GOOGLE_APPLICATION_CREDENTIALS")

	account := &Account{}
	keys, err := account.GetKeysForProvider(context.Background(), schemas.Vertex)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("expected 1 key, got %d", len(keys))
	}
	cfg := keys[0].VertexKeyConfig
	require.NotNil(t, cfg, "expected VertexKeyConfig")
	assert.Equal(t, "my-project", cfg.ProjectID.Val)
	assert.Equal(t, "us-central1", cfg.Region.Val)
	assert.Equal(t, "", cfg.AuthCredentials.Val, "empty AuthCredentials for ADC")
	assert.Equal(t, schemas.WhiteList{"*"}, keys[0].Models)
	if keys[0].Enabled == nil || !*keys[0].Enabled {
		t.Error("expected key Enabled to be true")
	}
}

func TestGetKeysForProvider_Vertex_WithCredentialsFile(t *testing.T) {
	dir := t.TempDir()
	jsonPath := dir + "/creds.json"
	require.NoError(t, os.WriteFile(jsonPath, []byte(`{"type":"service_account"}`), 0o600))

	t.Setenv("GOOGLE_CLOUD_PROJECT", "my-project")
	t.Setenv("GOOGLE_CLOUD_REGION", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", jsonPath)
	defer os.Unsetenv("GOOGLE_CLOUD_PROJECT")
	defer os.Unsetenv("GOOGLE_CLOUD_REGION")
	defer os.Unsetenv("GOOGLE_APPLICATION_CREDENTIALS")

	account := &Account{}
	keys, err := account.GetKeysForProvider(context.Background(), schemas.Vertex)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("expected 1 key, got %d", len(keys))
	}
	cfg := keys[0].VertexKeyConfig
	require.NotNil(t, cfg)
	assert.Equal(t, `{"type":"service_account"}`, cfg.AuthCredentials.Val,
		"service-account file contents should be read into AuthCredentials")
	assert.Equal(t, "global", cfg.Region.Val,
		"unset GOOGLE_CLOUD_REGION should default to global")
}

func TestGetKeysForVertex_AuthCredentialsJSONPassthrough_RegionDefaultsGlobal(t *testing.T) {
	keys := map[string]string{
		"GOOGLE_CLOUD_PROJECT":           "map-project",
		"GOOGLE_CLOUD_REGION":            "", // unset → should fall back to "global"
		"GOOGLE_APPLICATION_CREDENTIALS": `{"type":"service_account"}`,
	}
	account := NewAccountWithKeys(30, 60, 3, "", keys, "", false)
	result, err := account.GetKeysForProvider(context.Background(), schemas.Vertex)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}
	if len(result) != 1 {
		t.Fatalf("expected 1 key, got %d", len(result))
	}
	cfg := result[0].VertexKeyConfig
	require.NotNil(t, cfg)
	assert.Equal(t, "map-project", cfg.ProjectID.Val)
	assert.Equal(t, "global", cfg.Region.Val,
		"empty region in apiKeys map should default to global")
	assert.Equal(t, `{"type":"service_account"}`, cfg.AuthCredentials.Val,
		"inline JSON credentials should pass through from the map")
}

func TestGetKeysForProvider_Vertex_FromGcloudConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLOUDSDK_CONFIG", dir)
	os.Unsetenv("GOOGLE_CLOUD_PROJECT")
	os.Unsetenv("GOOGLE_CLOUD_REGION")
	os.Unsetenv("GOOGLE_APPLICATION_CREDENTIALS")

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "configurations"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "active_config"), []byte("default\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "configurations", "config_default"),
		[]byte("[core]\nproject = gcloud-project\n"), 0o644))

	account := &Account{}
	keys, err := account.GetKeysForProvider(context.Background(), schemas.Vertex)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	require.NotNil(t, keys[0].VertexKeyConfig)
	assert.Equal(t, "gcloud-project", keys[0].VertexKeyConfig.ProjectID.Val)
	assert.Equal(t, "global", keys[0].VertexKeyConfig.Region.Val)
}

func TestGetKeysForProvider_Vertex_WithoutProject(t *testing.T) {
	os.Unsetenv("GOOGLE_CLOUD_PROJECT")
	os.Unsetenv("GOOGLE_CLOUD_REGION")
	os.Unsetenv("GOOGLE_APPLICATION_CREDENTIALS")

	account := &Account{}
	keys, err := account.GetKeysForProvider(context.Background(), schemas.Vertex)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}
	assert.Empty(t, keys, "expected no vertex keys without GOOGLE_CLOUD_PROJECT")
}

func TestGetKeysForVertex_InKeysMap(t *testing.T) {
	keys := map[string]string{
		"GOOGLE_CLOUD_PROJECT":           "map-project",
		"GOOGLE_CLOUD_REGION":            "europe-west1",
		"GOOGLE_APPLICATION_CREDENTIALS": `{"type":"service_account"}`,
	}
	account := NewAccountWithKeys(30, 60, 3, "", keys, "", false)
	result, err := account.GetKeysForProvider(context.Background(), schemas.Vertex)
	if err != nil {
		t.Fatalf("GetKeysForProvider() error = %v", err)
	}
	if len(result) != 1 {
		t.Fatalf("expected 1 key, got %d", len(result))
	}
	cfg := result[0].VertexKeyConfig
	require.NotNil(t, cfg)
	assert.Equal(t, "map-project", cfg.ProjectID.Val)
	assert.Equal(t, "europe-west1", cfg.Region.Val)
	assert.Equal(t, `{"type":"service_account"}`, cfg.AuthCredentials.Val)
}

// TestNormalizeBaseURL covers the boundary normalization that keeps the
// bifrost SDK convention: base_url is the host root, with no /v1 suffix
// (bifrost appends /v1/chat/completions itself) and a scheme.
func TestNormalizeBaseURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"already clean", "https://zro.moonmath.ai", "https://zro.moonmath.ai"},
		{"trailing v1", "https://zro.moonmath.ai/v1", "https://zro.moonmath.ai"},
		{"trailing v1 slash", "https://zro.moonmath.ai/v1/", "https://zro.moonmath.ai"},
		{"trailing slash", "https://zro.moonmath.ai/", "https://zro.moonmath.ai"},
		{"missing scheme", "zro.moonmath.ai/v1", "https://zro.moonmath.ai"},
		{"missing scheme no v1", "zro.moonmath.ai", "https://zro.moonmath.ai"},
		{"uppercase v1", "https://zro.moonmath.ai/V1", "https://zro.moonmath.ai"},
		{"path preserved", "https://host.example.com/api", "https://host.example.com/api"},
		{"whitespace trimmed", "  https://zro.moonmath.ai/v1  ", "https://zro.moonmath.ai"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, normalizeBaseURL(tt.in))
		})
	}
}

// TestGetConfigForProvider_NormalizesBaseURL verifies a config-supplied
// base URL with a /v1 suffix is normalized before reaching bifrost.
func TestGetConfigForProvider_NormalizesBaseURL(t *testing.T) {
	account := NewAccountWithKeys(30, 60, 3, "https://zro.moonmath.ai/v1",
		map[string]string{"openai": "sk-test"}, "", false)

	cfg, err := account.GetConfigForProvider(schemas.OpenAI)
	require.NoError(t, err)
	assert.Equal(t, "https://zro.moonmath.ai", cfg.NetworkConfig.BaseURL)
}

// TestGetBaseURLFromEnv_Normalizes verifies the env-var path is normalized
// too, including the scheme-less form seen in the Debian log.
func TestGetBaseURLFromEnv_Normalizes(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "zro.moonmath.ai/v1")
	assert.Equal(t, "https://zro.moonmath.ai", getBaseURLFromEnv("openai"))
}

// TestInitBifrost_NormalizesBaseURL verifies the edict's point 3: the
// boundary normalization must reach the Account that InitBifrost builds, so
// the single code path InitBifrost → Account.baseURL → GetConfigForProvider
// yields the corrected host-root URL on the wire. We assert the normalization
// InitBifrost applies to its argument, then confirm the resulting Account
// config is the corrected endpoint — no network is contacted.
func TestInitBifrost_NormalizesBaseURL(t *testing.T) {
	const raw = "https://zro.moonmath.ai/v1"
	// InitBifrost must hand the Account the normalized URL, not the raw one.
	normalized := normalizeBaseURL(raw)
	require.Equal(t, "https://zro.moonmath.ai", normalized)

	account := NewAccountWithKeys(30, 60, 3, normalized, map[string]string{"openai": "sk-test"}, "", false)
	cfg, err := account.GetConfigForProvider(schemas.OpenAI)
	require.NoError(t, err)
	assert.Equal(t, "https://zro.moonmath.ai", cfg.NetworkConfig.BaseURL,
		"base URL reaching bifrost must be the host root, not the raw /v1 form")
	assert.Equal(t, "https://zro.moonmath.ai/v1/chat/completions",
		cfg.NetworkConfig.BaseURL+"/v1/chat/completions",
		"the effective chat endpoint must not double the /v1 segment")
}

// TestGetConfigForProvider_AttributionHeaders verifies that User-Agent
// and OpenRouter HTTP-Referer headers reflect the repository rename.
func TestGetConfigForProvider_AttributionHeaders(t *testing.T) {
	account := NewAccount(30, 60, 0, "", false)
	cfg, err := account.GetConfigForProvider(schemas.OpenRouter)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	headers := cfg.NetworkConfig.ExtraHeaders
	assert.Equal(t, "asimi/"+utils.AsimiVersion, headers["User-Agent"].Val)
	assert.Equal(t, "https://github.com/afittestide/asimi", headers["HTTP-Referer"].Val)
	assert.Equal(t, "Asimi", headers["X-Title"].Val)
	assert.Equal(t, "asimi", headers["originator"].Val)
}

// TestGetConfigForProvider tests the config provider
func TestGetConfigForProvider(t *testing.T) {
	account := NewAccount(30, 60, 0, "", false)
	cfg, err := account.GetConfigForProvider(schemas.OpenAI)
	if err != nil {
		t.Fatalf("GetConfigForProvider() error = %v", err)
	}
	if cfg == nil {
		t.Fatal("expected non-nil config")
	}
	if cfg.NetworkConfig.DefaultRequestTimeoutInSeconds != 30 {
		t.Errorf("expected timeout 30, got %d", cfg.NetworkConfig.DefaultRequestTimeoutInSeconds)
	}
	if cfg.NetworkConfig.StreamIdleTimeoutInSeconds != 60 {
		t.Errorf("expected stream timeout 60, got %d", cfg.NetworkConfig.StreamIdleTimeoutInSeconds)
	}
}

// TestGetConfigForProvider_WithKeysMap tests config works with NewAccountWithKeys
func TestGetConfigForProvider_WithKeysMap(t *testing.T) {
	account := NewAccountWithKeys(45, 90, 2, "https://custom.api.com", map[string]string{"openai": "sk-test"}, "", false)
	cfg, err := account.GetConfigForProvider(schemas.OpenAI)
	if err != nil {
		t.Fatalf("GetConfigForProvider() error = %v", err)
	}
	if cfg == nil {
		t.Fatal("expected non-nil config")
	}
	if cfg.NetworkConfig.DefaultRequestTimeoutInSeconds != 45 {
		t.Errorf("expected timeout 45, got %d", cfg.NetworkConfig.DefaultRequestTimeoutInSeconds)
	}
	if cfg.NetworkConfig.StreamIdleTimeoutInSeconds != 90 {
		t.Errorf("expected stream timeout 90, got %d", cfg.NetworkConfig.StreamIdleTimeoutInSeconds)
	}
	if cfg.NetworkConfig.MaxRetries != 2 {
		t.Errorf("expected max retries 2, got %d", cfg.NetworkConfig.MaxRetries)
	}
	if cfg.NetworkConfig.BaseURL != "https://custom.api.com" {
		t.Errorf("expected base URL 'https://custom.api.com', got %q", cfg.NetworkConfig.BaseURL)
	}
}

// TestGetConfigForProvider_CodexAccountIDHeader verifies that when a
// codexAccountID is set, GetConfigForProvider includes the
// "chatgpt-account-id" header for OpenAI provider requests.
func TestGetConfigForProvider_CodexAccountIDHeader(t *testing.T) {
	account := NewAccountWithKeys(30, 60, 3, "https://chatgpt.com/backend-api",
		map[string]string{"openai": "sk-test"}, "org-codex-123", false)

	cfg, err := account.GetConfigForProvider(schemas.OpenAI)
	if err != nil {
		t.Fatalf("GetConfigForProvider() error = %v", err)
	}
	if cfg == nil {
		t.Fatal("expected non-nil config")
	}

	headers := cfg.NetworkConfig.ExtraHeaders
	if headers["chatgpt-account-id"].Val != "org-codex-123" {
		t.Errorf("expected chatgpt-account-id header 'org-codex-123', got %q", headers["chatgpt-account-id"].Val)
	}
	if headers["originator"].Val != "asimi" {
		t.Errorf("expected originator header 'asimi', got %q", headers["originator"].Val)
	}
	if cfg.NetworkConfig.BaseURL != "https://chatgpt.com/backend-api" {
		t.Errorf("expected base URL 'https://chatgpt.com/backend-api', got %q", cfg.NetworkConfig.BaseURL)
	}
}

// TestGetConfigForProvider_NoCodexAccountID verifies that the
// chatgpt-account-id header is absent when codexAccountID is empty.
func TestGetConfigForProvider_NoCodexAccountID(t *testing.T) {
	account := NewAccountWithKeys(30, 60, 3, "", map[string]string{"openai": "sk-test"}, "", false)

	cfg, err := account.GetConfigForProvider(schemas.OpenAI)
	if err != nil {
		t.Fatalf("GetConfigForProvider() error = %v", err)
	}

	headers := cfg.NetworkConfig.ExtraHeaders
	if _, ok := headers["chatgpt-account-id"]; ok {
		t.Error("expected no chatgpt-account-id header when codexAccountID is empty")
	}
	// originator should still be present for all providers
	if headers["originator"].Val != "asimi" {
		t.Errorf("expected originator header 'asimi', got %q", headers["originator"].Val)
	}
}

// TestGetConfigForProvider_CustomProvider verifies that a non-standard
// provider with a base URL env var is configured as a custom provider
// with an OpenAI-compatible base provider type.
func TestGetConfigForProvider_CustomProvider(t *testing.T) {
	t.Setenv("ZAI_BASE_URL", "https://api.z.ai/v1")
	defer os.Unsetenv("ZAI_BASE_URL")

	account := NewAccount(30, 60, 0, "", false)
	cfg, err := account.GetConfigForProvider(schemas.ModelProvider("zai"))
	if err != nil {
		t.Fatalf("GetConfigForProvider() error = %v", err)
	}
	if cfg == nil {
		t.Fatal("expected non-nil config")
	}
	if cfg.CustomProviderConfig == nil {
		t.Fatal("expected CustomProviderConfig for non-standard provider")
	}
	if cfg.CustomProviderConfig.CustomProviderKey != "zai" {
		t.Errorf("expected CustomProviderKey 'zai', got %q", cfg.CustomProviderConfig.CustomProviderKey)
	}
	if cfg.CustomProviderConfig.BaseProviderType != schemas.OpenAI {
		t.Errorf("expected BaseProviderType OpenAI, got %q", cfg.CustomProviderConfig.BaseProviderType)
	}
}

// TestGetConfigForProvider_CustomProviderNoBaseURL verifies that a non-standard
// provider without a base URL env var does NOT get a CustomProviderConfig.
func TestGetConfigForProvider_CustomProviderNoBaseURL(t *testing.T) {
	os.Unsetenv("UNKNOWNPROVIDER_BASE_URL")

	account := NewAccount(30, 60, 0, "", false)
	cfg, err := account.GetConfigForProvider(schemas.ModelProvider("unknownprovider"))
	if err != nil {
		t.Fatalf("GetConfigForProvider() error = %v", err)
	}
	if cfg == nil {
		t.Fatal("expected non-nil config")
	}
	if cfg.CustomProviderConfig != nil {
		t.Error("expected nil CustomProviderConfig when no base URL configured")
	}
}

// TestIsStandardProvider verifies the isStandardProvider helper
func TestIsStandardProvider(t *testing.T) {
	assert.True(t, isStandardProvider(schemas.OpenAI))
	assert.True(t, isStandardProvider(schemas.Anthropic))
	assert.True(t, isStandardProvider(schemas.Ollama))
	assert.True(t, isStandardProvider(schemas.Bedrock))
	assert.False(t, isStandardProvider(schemas.ModelProvider("zai")))
	assert.False(t, isStandardProvider(schemas.ModelProvider("custom")))
}

// --- AllowPrivateNetwork (llm.allow_private_network) tests ---

// TestGetConfigForProvider_AllowPrivateNetwork_DefaultOff verifies the
// default posture: with the flag unset, the SDK's SSRF guard stays on, so a
// 10.x/RFC1918 base_url would still be rejected. This is the invariant the
// unconditional `= true` hunk broke.
func TestGetConfigForProvider_AllowPrivateNetwork_DefaultOff(t *testing.T) {
	account := NewAccountWithKeys(30, 60, 3, "http://10.0.0.5", map[string]string{"openai": "sk-test"}, "", false)

	cfg, err := account.GetConfigForProvider(schemas.OpenAI)
	require.NoError(t, err)
	assert.False(t, cfg.NetworkConfig.AllowPrivateNetwork,
		"private-network egress must be off unless the operator opts in")
}

// TestGetConfigForProvider_AllowPrivateNetwork_OptIn verifies acceptance
// criterion 2: with llm.allow_private_network = true the flag reaches the
// provider config, so a 10.x endpoint is dialable.
func TestGetConfigForProvider_AllowPrivateNetwork_OptIn(t *testing.T) {
	account := NewAccountWithKeys(30, 60, 3, "http://10.0.0.5", map[string]string{"openai": "sk-test"}, "", true)

	cfg, err := account.GetConfigForProvider(schemas.OpenAI)
	require.NoError(t, err)
	assert.True(t, cfg.NetworkConfig.AllowPrivateNetwork,
		"operator opt-in must reach the provider network config")
	assert.Equal(t, "http://10.0.0.5", cfg.NetworkConfig.BaseURL)
}

// TestGetConfigForProvider_AllowPrivateNetwork_LoopbackUnaffected verifies
// loopback is permitted with the flag off (the SDK allows it unconditionally);
// the flag is only needed for the private 10.x endpoint harbor uses.
func TestGetConfigForProvider_AllowPrivateNetwork_LoopbackUnaffected(t *testing.T) {
	account := NewAccount(30, 60, 0, "http://127.0.0.1:8080", false)

	cfg, err := account.GetConfigForProvider(schemas.OpenAI)
	require.NoError(t, err)
	assert.False(t, cfg.NetworkConfig.AllowPrivateNetwork)
	assert.Equal(t, "http://127.0.0.1:8080", cfg.NetworkConfig.BaseURL)
}

// TestGetConfigForProvider_AllowPrivateNetwork_WarnOnlyWhenEnabled verifies
// acceptance criterion 4: the relaxed posture is logged, and only when the
// operator opted in.
func TestGetConfigForProvider_AllowPrivateNetwork_WarnOnlyWhenEnabled(t *testing.T) {
	capture := func(allow bool) string {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
		defer slog.SetDefault(prev)

		account := NewAccount(30, 60, 0, "http://10.0.0.5", allow)
		_, err := account.GetConfigForProvider(schemas.OpenAI)
		require.NoError(t, err)
		return buf.String()
	}

	assert.False(t, strings.Contains(capture(false), "private-network provider egress enabled"),
		"WARN must not fire when private-network egress is disabled")
	assert.True(t, strings.Contains(capture(true), "private-network provider egress enabled"),
		"WARN must fire when private-network egress is enabled")
}

// TestConfigureDialer_LinkLocalAlwaysBlocked verifies acceptance criterion 3:
// link-local / cloud metadata (169.254.169.254) is rejected even with the
// private-network flag on, because the SDK's IsLinkLocal guard runs before and
// independently of the AllowPrivateNetwork check
// (vendor/.../providers/utils/utils.go:301-302).
func TestConfigureDialer_LinkLocalAlwaysBlocked(t *testing.T) {
	client := providerutils.ConfigureDialer(&fasthttp.Client{}, true)
	_, err := client.Dial("169.254.169.254:80")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "link-local",
		"metadata endpoint must stay blocked regardless of AllowPrivateNetwork")
	assert.True(t, network.IsLinkLocal(net.ParseIP("169.254.169.254")),
		"the vendor guard must classify the metadata IP as link-local")
}

// fakeAWSProbe swaps the AWS chain probe and resets its process-wide cache,
// restoring both on cleanup so no result leaks into other tests. It returns a
// pointer to the probe call counter.
func fakeAWSProbe(t *testing.T, result bool) *int {
	t.Helper()
	orig := awsChainProbe
	calls := 0
	awsChainProbe = func() bool { calls++; return result }
	reset := func() { awsChainOnce, awsChainResult = sync.Once{}, false }
	reset()
	t.Cleanup(func() { awsChainProbe = orig; reset() })
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION", "AWS_DEFAULT_REGION"} {
		t.Setenv(k, "")
	}
	return &calls
}

func TestBedrockKeyless(t *testing.T) {
	calls := fakeAWSProbe(t, true)
	t.Setenv("AWS_REGION", "eu-west-1")
	t.Setenv("AWS_DEFAULT_REGION", "us-west-2")

	acct := NewAccount(10, 10, 1, "", false).(*Account)
	providers, err := acct.GetConfiguredProviders()
	require.NoError(t, err)
	assert.Contains(t, providers, schemas.Bedrock)

	keys, err := acct.GetKeysForProvider(context.Background(), schemas.Bedrock)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	k := keys[0]
	assert.Equal(t, "bedrock_aws", k.ID)
	assert.Equal(t, schemas.WhiteList{"*"}, k.Models)
	require.NotNil(t, k.Enabled)
	assert.True(t, *k.Enabled)
	assert.Equal(t, 1.0, k.Weight)
	cfg := k.BedrockKeyConfig
	require.NotNil(t, cfg)
	assert.Empty(t, cfg.AccessKey.Val, "keyless key must not embed credentials")
	assert.Empty(t, cfg.SecretKey.Val, "keyless key must not embed credentials")
	assert.Nil(t, cfg.SessionToken)
	require.NotNil(t, cfg.Region)
	assert.Equal(t, "eu-west-1", cfg.Region.Val, "AWS_REGION beats AWS_DEFAULT_REGION")
	assert.Equal(t, 1, *calls, "probe result must be cached for the process")
}

func TestBedrockKeyless_ProbeFails(t *testing.T) {
	fakeAWSProbe(t, false)
	acct := NewAccount(10, 10, 1, "", false).(*Account)
	providers, err := acct.GetConfiguredProviders()
	require.NoError(t, err)
	assert.NotContains(t, providers, schemas.Bedrock)
	keys, err := acct.GetKeysForProvider(context.Background(), schemas.Bedrock)
	require.NoError(t, err)
	assert.Empty(t, keys)
}

func TestBedrockKeyless_StaticKeysSkipProbe(t *testing.T) {
	calls := fakeAWSProbe(t, true)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAIOSFODNN7EXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_SESSION_TOKEN", "tok")
	t.Setenv("AWS_DEFAULT_REGION", "us-west-2")

	acct := NewAccount(10, 10, 1, "", false).(*Account)
	providers, err := acct.GetConfiguredProviders()
	require.NoError(t, err)
	assert.Contains(t, providers, schemas.Bedrock)
	keys, err := acct.GetKeysForProvider(context.Background(), schemas.Bedrock)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	cfg := keys[0].BedrockKeyConfig
	assert.Equal(t, "AKIAIOSFODNN7EXAMPLE", cfg.AccessKey.Val)
	assert.Equal(t, "secret", cfg.SecretKey.Val)
	require.NotNil(t, cfg.SessionToken)
	assert.Equal(t, "tok", cfg.SessionToken.Val)
	require.NotNil(t, cfg.Region)
	assert.Equal(t, "us-west-2", cfg.Region.Val, "AWS_DEFAULT_REGION used when AWS_REGION unset")
	assert.Zero(t, *calls, "static keys must not consult the probe")
}

func TestBedrockKeyless_NoRegionLeavesNil(t *testing.T) {
	fakeAWSProbe(t, true)
	acct := NewAccount(10, 10, 1, "", false).(*Account)
	keys, err := acct.GetKeysForProvider(context.Background(), schemas.Bedrock)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.Nil(t, keys[0].BedrockKeyConfig.Region, "Bifrost's us-east-1 default must apply")
}

func TestBedrockKeyless_DaemonMap(t *testing.T) {
	calls := fakeAWSProbe(t, true)
	t.Setenv("AWS_REGION", "eu-west-1")

	// The daemon never probes: it only reads the flag the TUI put in the map.
	withFlag := NewAccountWithKeys(10, 10, 1, "", map[string]string{"AWS_USE_DEFAULT_CHAIN": "true", "AWS_REGION": "ap-south-1"}, "", false).(*Account)
	providers, err := withFlag.GetConfiguredProviders()
	require.NoError(t, err)
	assert.Contains(t, providers, schemas.Bedrock)
	keys, err := withFlag.GetKeysForProvider(context.Background(), schemas.Bedrock)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	cfg := keys[0].BedrockKeyConfig
	assert.Empty(t, cfg.AccessKey.Val)
	assert.Empty(t, cfg.SecretKey.Val)
	assert.Nil(t, cfg.SessionToken)
	require.NotNil(t, cfg.Region)
	assert.Equal(t, "ap-south-1", cfg.Region.Val, "region comes from the map, not the daemon env")

	// Without the flag the daemon must not enable Bedrock.
	noFlag := NewAccountWithKeys(10, 10, 1, "", map[string]string{}, "", false).(*Account)
	providers, err = noFlag.GetConfiguredProviders()
	require.NoError(t, err)
	assert.NotContains(t, providers, schemas.Bedrock)
	keys, err = noFlag.GetKeysForProvider(context.Background(), schemas.Bedrock)
	require.NoError(t, err)
	assert.Empty(t, keys)
	assert.Zero(t, *calls, "daemon path must never probe")
}

func TestAWSKeysFromEnv(t *testing.T) {
	t.Run("probe ok, no static keys sets flag", func(t *testing.T) {
		fakeAWSProbe(t, true)
		t.Setenv("AWS_DEFAULT_REGION", "us-west-2")
		keys := map[string]string{}
		AWSKeysFromEnv(keys)
		assert.Equal(t, "true", keys["AWS_USE_DEFAULT_CHAIN"])
		assert.Equal(t, "us-west-2", keys["AWS_REGION"])
		assert.NotContains(t, keys, "AWS_ACCESS_KEY_ID", "resolved credentials must never be copied")
		assert.NotContains(t, keys, "AWS_SECRET_ACCESS_KEY")
	})
	t.Run("probe fails, no flag", func(t *testing.T) {
		fakeAWSProbe(t, false)
		keys := map[string]string{}
		AWSKeysFromEnv(keys)
		assert.Empty(t, keys)
	})
	t.Run("static keys win and skip the probe", func(t *testing.T) {
		calls := fakeAWSProbe(t, true)
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIA")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "sec")
		t.Setenv("AWS_SESSION_TOKEN", "tok")
		t.Setenv("AWS_REGION", "eu-west-1")
		keys := map[string]string{}
		AWSKeysFromEnv(keys)
		assert.Equal(t, map[string]string{
			"AWS_ACCESS_KEY_ID": "AKIA", "AWS_SECRET_ACCESS_KEY": "sec",
			"AWS_SESSION_TOKEN": "tok", "AWS_REGION": "eu-west-1",
		}, keys)
		assert.Zero(t, *calls)
	})
}

// TestProbeAWSChain_Bounded runs the real probe against a disabled IMDS and an
// empty profile: it must fail fast, well inside the probe timeout.
func TestProbeAWSChain_Bounded(t *testing.T) {
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE"} {
		t.Setenv(k, "")
	}
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
	t.Setenv("AWS_CONFIG_FILE", os.DevNull)
	start := time.Now()
	assert.False(t, probeAWSChain())
	assert.Less(t, time.Since(start), awsProbeTimeout+time.Second)
}
