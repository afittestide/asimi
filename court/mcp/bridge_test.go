package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/storage"
	bifrostmcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// fakeMCPManager implements MCPClientManager for unit tests.
type fakeMCPManager struct {
	mu            sync.RWMutex
	clients       []schemas.MCPClientState
	toolsByClient map[string][]schemas.ChatTool
	execFn        func(ctx *schemas.BifrostContext, toolCall *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError)
	getToolCalls  atomic.Int32
	cleanupCalls  atomic.Int32
	cleanupErr    error
}

func (f *fakeMCPManager) GetClients() []schemas.MCPClientState {
	f.mu.RLock()
	defer f.mu.RUnlock()
	out := make([]schemas.MCPClientState, len(f.clients))
	copy(out, f.clients)
	return out
}

func (f *fakeMCPManager) GetToolPerClient(_ context.Context) map[string][]schemas.ChatTool {
	f.getToolCalls.Add(1)
	f.mu.RLock()
	defer f.mu.RUnlock()
	out := make(map[string][]schemas.ChatTool, len(f.toolsByClient))
	for k, v := range f.toolsByClient {
		cp := make([]schemas.ChatTool, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}

func (f *fakeMCPManager) setTools(toolsByClient map[string][]schemas.ChatTool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.toolsByClient = toolsByClient
}

func (f *fakeMCPManager) ExecuteChatTool(ctx *schemas.BifrostContext, toolCall *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
	if f.execFn != nil {
		return f.execFn(ctx, toolCall)
	}
	text := "ok"
	return &schemas.ChatMessage{
		Role:    schemas.ChatMessageRoleTool,
		Content: &schemas.ChatMessageContent{ContentStr: &text},
	}, nil
}

func (f *fakeMCPManager) Cleanup() error {
	f.cleanupCalls.Add(1)
	return f.cleanupErr
}

// dummyBuiltinTool is used to test collision protection and Stop cleanup.
type dummyBuiltinTool struct {
	name string
}

func (d dummyBuiltinTool) Name() string                                 { return d.name }
func (d dummyBuiltinTool) Description() string                          { return "built-in" }
func (d dummyBuiltinTool) Call(context.Context, string) (string, error) { return "builtin", nil }
func (d dummyBuiltinTool) Format(string, string, error) string          { return "" }
func (d dummyBuiltinTool) ParameterSchema() map[string]any              { return nil }

func ctxWithPerm(t *testing.T, permStr string) context.Context {
	t.Helper()
	perm, err := tools.ParsePermissions(permStr)
	require.NoError(t, err)
	return context.WithValue(context.Background(), tools.PermissionsKey{}, perm)
}

func makeChatTool(name, desc, paramsJSON string) schemas.ChatTool {
	var params *schemas.ToolFunctionParameters
	if paramsJSON != "" {
		params = &schemas.ToolFunctionParameters{}
		if err := json.Unmarshal([]byte(paramsJSON), params); err != nil {
			panic(err)
		}
	}
	d := desc
	return schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:        name,
			Description: &d,
			Parameters:  params,
		},
	}
}

func TestTranslateConfig_StdioAndDefaults(t *testing.T) {
	cfg := config.MCPConfig{
		ToolTimeout: 45000,
		Servers: []config.MCPServerConfig{
			{
				ID:      "fs",
				Command: []string{"npx", "-y", "@modelcontextprotocol/server-filesystem", "."},
				Env:     []string{"FOO=bar", "EXISTING_VAR"},
			},
			{
				ID:        "my-term",
				Transport: "stdio",
				Command:   []string{"/usr/local/bin/term-mcp"},
				Ping:      true,
			},
			{
				ID:      "my_term",
				Command: []string{"/usr/local/bin/term-mcp-2"},
			},
		},
	}

	got, err := TranslateConfig(cfg)
	require.NoError(t, err)
	require.NotNil(t, got.ToolManagerConfig)
	assert.True(t, got.ToolManagerConfig.DisableAutoToolInject)
	assert.Equal(t, schemas.Duration(45*time.Second), got.ToolManagerConfig.ToolExecutionTimeout)
	require.Len(t, got.ClientConfigs, 3)

	c0 := got.ClientConfigs[0]
	assert.Equal(t, "fs", c0.ID)
	assert.Equal(t, "fs", c0.Name)
	assert.Equal(t, schemas.MCPConnectionTypeSTDIO, c0.ConnectionType)
	assert.Equal(t, schemas.MCPAuthTypeNone, c0.AuthType)
	assert.Equal(t, schemas.WhiteList{"*"}, c0.ToolsToExecute)
	require.NotNil(t, c0.IsPingAvailable)
	assert.False(t, *c0.IsPingAvailable, "IsPingAvailable must default to *false for stdio servers")
	require.NotNil(t, c0.StdioConfig)
	assert.Equal(t, "npx", c0.StdioConfig.Command)
	assert.Equal(t, []string{"-y", "@modelcontextprotocol/server-filesystem", "."}, c0.StdioConfig.Args)
	assert.Equal(t, []string{"FOO=bar", "EXISTING_VAR"}, c0.StdioConfig.Envs)

	// Sanitized client names must satisfy Bifrost's client name validator and be unique.
	c1 := got.ClientConfigs[1]
	c2 := got.ClientConfigs[2]
	assert.Equal(t, "my-term", c1.ID)
	assert.Equal(t, "my_term", c1.Name)
	require.NotNil(t, c1.IsPingAvailable)
	assert.True(t, *c1.IsPingAvailable, "IsPingAvailable must be *true when Ping: true is configured")
	assert.NoError(t, bifrostmcp.ValidateMCPClientName(c1.Name))
	assert.Equal(t, "my_term", c2.ID)
	assert.NotEqual(t, c1.Name, c2.Name)
	assert.NoError(t, bifrostmcp.ValidateMCPClientName(c2.Name))

	// Zero ToolTimeout falls back to DefaultMCPToolTimeoutMS.
	defaultGot, err := TranslateConfig(config.MCPConfig{})
	require.NoError(t, err)
	assert.Equal(t, schemas.Duration(time.Duration(config.DefaultMCPToolTimeoutMS)*time.Millisecond),
		defaultGot.ToolManagerConfig.ToolExecutionTimeout)
	assert.True(t, defaultGot.ToolManagerConfig.DisableAutoToolInject)
}

func TestTranslateConfig_RejectsNonStdioCitingGO20266911(t *testing.T) {
	cases := []struct {
		name string
		srv  config.MCPServerConfig
	}{
		{
			name: "url rejected",
			srv: config.MCPServerConfig{
				ID:  "remote",
				URL: "https://example.com/mcp",
			},
		},
		{
			name: "http transport rejected",
			srv: config.MCPServerConfig{
				ID:        "remote-http",
				Transport: "http",
				Command:   []string{"echo"},
			},
		},
		{
			name: "sse transport rejected",
			srv: config.MCPServerConfig{
				ID:        "remote-sse",
				Transport: "sse",
				Command:   []string{"echo"},
			},
		},
		{
			name: "streamable-http transport rejected",
			srv: config.MCPServerConfig{
				ID:        "remote-streamable",
				Transport: "streamable-http",
				Command:   []string{"echo"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.MCPConfig{Servers: []config.MCPServerConfig{tc.srv}}

			_, err := TranslateConfig(cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "GO-2026-6911")

			_, err = NewBridge(BridgeOpts{Config: cfg})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "GO-2026-6911")
		})
	}
}

func TestBridge_EmptyConfigNoOp(t *testing.T) {
	factoryCalled := false
	reg := tools.NewToolRegistry()
	bridge, err := NewBridge(BridgeOpts{
		Config:   config.DefaultMCPConfig(),
		Registry: reg,
		ManagerFactory: func(context.Context, schemas.MCPConfig) (MCPClientManager, error) {
			factoryCalled = true
			return &fakeMCPManager{}, nil
		},
	})
	require.NoError(t, err)

	require.NoError(t, bridge.Start(context.Background()))
	assert.False(t, factoryCalled, "empty config must not start an MCPClientManager")
	assert.Empty(t, bridge.Status())
	assert.Empty(t, reg.Tools())

	// Repeated Start and Stop remain safe no-ops.
	require.NoError(t, bridge.Start(context.Background()))
	require.NoError(t, bridge.Stop())
	require.NoError(t, bridge.Stop())
}

func TestSchemaHash_DeterministicCanonicalJSON(t *testing.T) {
	p1 := &schemas.ToolFunctionParameters{}
	require.NoError(t, json.Unmarshal([]byte(`{
		"type": "object",
		"properties": {
			"z": {"type": "string", "description": "last"},
			"a": {"description": "first", "type": "integer"}
		},
		"required": ["a"]
	}`), p1))

	p2 := &schemas.ToolFunctionParameters{}
	require.NoError(t, json.Unmarshal([]byte(`{
		"required": ["a"],
		"properties": {
			"a": {"type": "integer", "description": "first"},
			"z": {"description": "last", "type": "string"}
		},
		"type": "object"
	}`), p2))

	h1 := SchemaHash("read_file", "Reads a file", p1)
	h2 := SchemaHash("read_file", "Reads a file", p2)
	assert.Len(t, h1, 64, "SchemaHash should be hex-encoded SHA-256")
	assert.Equal(t, h1, h2, "semantically identical schemas in different key orders must hash identically")

	// Changing name, description, or parameters must change the hash.
	assert.NotEqual(t, h1, SchemaHash("write_file", "Reads a file", p1))
	assert.NotEqual(t, h1, SchemaHash("read_file", "Reads a file differently", p1))
	assert.NotEqual(t, h1, SchemaHash("read_file", "Reads a file", nil))
	assert.Equal(t, SchemaHash("noop", "desc", nil), SchemaHash("noop", "desc", nil))
}

func TestStatusStructs_WireRoundTrip(t *testing.T) {
	in := ServerStatus{
		ID:      "fs",
		Name:    "fs",
		State:   "connected",
		Command: []string{"npx", "server"},
		Tools: []ToolStatus{
			{
				Name:           "read_file",
				RegisteredName: "fs-read_file",
				Description:    "Reads a file",
				State:          ToolStateSealed,
				Permissions:    "r--------",
				SchemaHash:     "deadbeef",
				Registered:     true,
			},
		},
	}

	mpBytes, err := msgpack.Marshal(in)
	require.NoError(t, err)
	var mpOut ServerStatus
	require.NoError(t, msgpack.Unmarshal(mpBytes, &mpOut))
	assert.Equal(t, in, mpOut)

	jsonBytes, err := json.Marshal(in)
	require.NoError(t, err)
	var jsonOut ServerStatus
	require.NoError(t, json.Unmarshal(jsonBytes, &jsonOut))
	assert.Equal(t, in, jsonOut)
}

// TestWireState_PreservesAsimiVocabulary pins the translation added in e1156.
// bifrost v1.20.0 dropped schemas.MCPConnectionStateConnected/Disconnected and
// renamed its success state to "healthy", but ServerStatus.State is a plain
// string published over RPC (court/court.go aliases it), so the wire vocabulary
// must stay "connected"/"disconnected". Without this, a future upstream rename
// could leak a provider word into the client's status output unnoticed.
func TestWireState_PreservesAsimiVocabulary(t *testing.T) {
	cases := []struct {
		name string
		in   schemas.MCPConnectionState
		want string
		why  string
	}{
		{
			name: "healthy maps to the wire word connected",
			in:   schemas.MCPConnectionStateHealthy,
			want: "connected",
			why:  "bifrost reports success as 'healthy'; asimi's RPC contract promises 'connected'",
		},
		{
			name: "empty state is preserved as empty",
			in:   "",
			want: "",
			why:  "an unreported state must not be fabricated into a success state",
		},
		{
			name: "disconnected passes through unchanged",
			in:   MCPConnectionStateDisconnected,
			want: "disconnected",
			why:  "failure-side vocabulary is unchanged upstream",
		},
		{
			name: "unstable passes through unchanged",
			in:   schemas.MCPConnectionStateUnstable,
			want: "unstable",
			why:  "only the success state was renamed upstream; the rest must not be rewritten",
		},
		{
			name: "error passes through unchanged",
			in:   schemas.MCPConnectionStateError,
			want: "error",
			why:  "MCPConnectionStateError survived v1.20.0 with the same value",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, wireState(tc.in), tc.why)
		})
	}

	// The two constants asimi owns must keep the literals the wire format promises.
	assert.Equal(t, "connected", string(MCPConnectionStateConnected))
	assert.Equal(t, "disconnected", string(MCPConnectionStateDisconnected))
}

func TestMCPToolAdapter_SchemaExecutionPermissionsTimeoutTruncation(t *testing.T) {
	earthRead, err := tools.ParsePermissions("r--------")
	require.NoError(t, err)

	chatTool := makeChatTool(
		"fs-read_file",
		"Read a file from the envoy",
		`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`,
	)

	t.Run("parameter schema and metadata", func(t *testing.T) {
		adapter := NewMCPToolAdapter(MCPToolAdapterOpts{
			ServerID:    "fs",
			Tool:        chatTool,
			Permissions: earthRead,
		})
		assert.Equal(t, "fs-read_file", adapter.Name())
		assert.Equal(t, "Read a file from the envoy", adapter.Description())

		schema := adapter.ParameterSchema()
		assert.Equal(t, "object", schema["type"])
		props, ok := schema["properties"].(map[string]any)
		require.True(t, ok)
		assert.Contains(t, props, "path")

		// Nil params fall back to an empty object schema.
		nilParamsAdapter := NewMCPToolAdapter(MCPToolAdapterOpts{
			Tool:        makeChatTool("fs-ping", "Ping", ""),
			Permissions: earthRead,
		})
		nilSchema := nilParamsAdapter.ParameterSchema()
		assert.Equal(t, "object", nilSchema["type"])
		assert.NotNil(t, nilSchema["properties"])

		// Format covers success, empty result, and error.
		assert.Contains(t, adapter.Format(`{"path":"a.go"}`, "hello", nil), "fs-read_file")
		assert.Contains(t, adapter.Format(`{}`, "", nil), "Completed")
		assert.Contains(t, adapter.Format(`{}`, "", errors.New("boom")), "boom")
	})

	t.Run("execution and argument forwarding", func(t *testing.T) {
		var capturedName, capturedArgs string
		mgr := &fakeMCPManager{
			execFn: func(_ *schemas.BifrostContext, tc *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
				require.NotNil(t, tc.Function.Name)
				capturedName = *tc.Function.Name
				capturedArgs = tc.Function.Arguments
				out := "file-contents"
				return &schemas.ChatMessage{
					Role:    schemas.ChatMessageRoleTool,
					Content: &schemas.ChatMessageContent{ContentStr: &out},
				}, nil
			},
		}

		adapter := NewMCPToolAdapter(MCPToolAdapterOpts{
			ServerID:    "fs",
			Name:        "fs-read_file",
			Tool:        chatTool,
			Permissions: earthRead,
			Manager:     mgr,
		})

		got, callErr := adapter.Call(ctxWithPerm(t, "rwx------"), `{"path":"README.md"}`)
		require.NoError(t, callErr)
		assert.Equal(t, "file-contents", got)
		assert.Equal(t, "fs-read_file", capturedName)
		assert.Equal(t, `{"path":"README.md"}`, capturedArgs)

		// Empty input defaults to "{}".
		_, callErr = adapter.Call(ctxWithPerm(t, "r--------"), "   ")
		require.NoError(t, callErr)
		assert.Equal(t, "{}", capturedArgs)

		// ContentBlocks fallback.
		p1, p2 := "line1", "line2"
		mgr.execFn = func(_ *schemas.BifrostContext, _ *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
			return &schemas.ChatMessage{
				Role: schemas.ChatMessageRoleTool,
				Content: &schemas.ChatMessageContent{
					ContentBlocks: []schemas.ChatContentBlock{
						{Type: schemas.ChatContentBlockTypeText, Text: &p1},
						{Type: schemas.ChatContentBlockTypeText, Text: &p2},
					},
				},
			}, nil
		}
		got, callErr = adapter.Call(ctxWithPerm(t, "r--------"), `{}`)
		require.NoError(t, callErr)
		assert.Equal(t, "line1\nline2", got)

		// BifrostError is surfaced cleanly.
		mgr.execFn = func(_ *schemas.BifrostContext, _ *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "upstream failure"}}
		}
		_, callErr = adapter.Call(ctxWithPerm(t, "r--------"), `{}`)
		require.Error(t, callErr)
		assert.Contains(t, callErr.Error(), "upstream failure")
	})

	t.Run("execution-time permission gating and live registry check", func(t *testing.T) {
		executed := false
		mgr := &fakeMCPManager{
			execFn: func(_ *schemas.BifrostContext, _ *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
				executed = true
				out := "ok"
				return &schemas.ChatMessage{
					Role:    schemas.ChatMessageRoleTool,
					Content: &schemas.ChatMessageContent{ContentStr: &out},
				}, nil
			},
		}

		reg := tools.NewToolRegistry()
		adapter := NewMCPToolAdapter(MCPToolAdapterOpts{
			ServerID:    "fs",
			Name:        "fs-read_file",
			Tool:        chatTool,
			Permissions: earthRead,
			Manager:     mgr,
			Registry:    reg,
		})
		reg.Set(adapter, earthRead)

		// Missing permissions in context fails closed.
		_, callErr := adapter.Call(context.Background(), `{}`)
		require.Error(t, callErr)
		assert.Contains(t, callErr.Error(), "permission denied")
		assert.False(t, executed)

		// Non-matching realm permissions fail closed.
		_, callErr = adapter.Call(ctxWithPerm(t, "---rwx---"), `{}`)
		require.Error(t, callErr)
		assert.Contains(t, callErr.Error(), "permission denied")
		assert.False(t, executed)

		// Matching permissions succeed.
		_, callErr = adapter.Call(ctxWithPerm(t, "r--------"), `{}`)
		require.NoError(t, callErr)
		assert.True(t, executed)

		// Narrowing permissions in registry takes effect immediately on live adapter.
		executed = false
		earthExec, parseErr := tools.ParsePermissions("--x------")
		require.NoError(t, parseErr)
		reg.Set(adapter, earthExec)
		_, callErr = adapter.Call(ctxWithPerm(t, "r--------"), `{}`)
		require.Error(t, callErr)
		assert.Contains(t, callErr.Error(), "permission denied")
		assert.False(t, executed)

		// Unregistering tool denies further calls immediately.
		reg.Unregister("fs-read_file")
		_, callErr = adapter.Call(ctxWithPerm(t, "rwxrwxrwx"), `{}`)
		require.Error(t, callErr)
		assert.Contains(t, callErr.Error(), "not registered")
		assert.False(t, executed)
	})

	t.Run("tool timeout enforcement", func(t *testing.T) {
		mgr := &fakeMCPManager{
			execFn: func(ctx *schemas.BifrostContext, _ *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
				<-ctx.Done()
				return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: ctx.Err().Error()}}
			},
		}

		adapter := NewMCPToolAdapter(MCPToolAdapterOpts{
			ServerID:    "fs",
			Name:        "fs-slow",
			Tool:        chatTool,
			Permissions: earthRead,
			Manager:     mgr,
			ToolTimeout: 30 * time.Millisecond,
		})

		start := time.Now()
		_, callErr := adapter.Call(ctxWithPerm(t, "r--------"), `{}`)
		require.Error(t, callErr)
		assert.ErrorIs(t, callErr, context.DeadlineExceeded)
		assert.Less(t, time.Since(start), time.Second)
	})

	t.Run("max output tokens truncation", func(t *testing.T) {
		largeOutput := strings.Repeat("abcdefghij", 50) // 500 runes
		mgr := &fakeMCPManager{
			execFn: func(_ *schemas.BifrostContext, _ *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
				return &schemas.ChatMessage{
					Role:    schemas.ChatMessageRoleTool,
					Content: &schemas.ChatMessageContent{ContentStr: &largeOutput},
				}, nil
			},
		}

		adapter := NewMCPToolAdapter(MCPToolAdapterOpts{
			ServerID:        "fs",
			Name:            "fs-big",
			Tool:            chatTool,
			Permissions:     earthRead,
			Manager:         mgr,
			MaxOutputTokens: 20, // 20 * 4 = 80 runes max
		})

		got, callErr := adapter.Call(ctxWithPerm(t, "r--------"), `{}`)
		require.NoError(t, callErr)
		assert.LessOrEqual(t, utf8.RuneCountInString(got), 20*charsPerToken)
		assert.True(t, strings.HasSuffix(got, truncationSuffix))
		assert.True(t, utf8.ValidString(got))

		// Multi-byte UTF-8 output stays valid UTF-8 after truncation.
		utf8Output := strings.Repeat("é", 200)
		mgr.execFn = func(_ *schemas.BifrostContext, _ *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
			return &schemas.ChatMessage{
				Role:    schemas.ChatMessageRoleTool,
				Content: &schemas.ChatMessageContent{ContentStr: &utf8Output},
			}, nil
		}
		got, callErr = adapter.Call(ctxWithPerm(t, "r--------"), `{}`)
		require.NoError(t, callErr)
		assert.LessOrEqual(t, utf8.RuneCountInString(got), 20*charsPerToken)
		assert.True(t, utf8.ValidString(got))

		// Short output is not modified.
		shortOutput := "short"
		mgr.execFn = func(_ *schemas.BifrostContext, _ *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
			return &schemas.ChatMessage{
				Role:    schemas.ChatMessageRoleTool,
				Content: &schemas.ChatMessageContent{ContentStr: &shortOutput},
			}, nil
		}
		got, callErr = adapter.Call(ctxWithPerm(t, "r--------"), `{}`)
		require.NoError(t, callErr)
		assert.Equal(t, "short", got)
	})
}

func TestBridge_SyncPollingDBCacheAndStopCleanup(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&storage.MCPToolClassification{}))

	// Pre-seed a sealed classification in DB for server "term" tool "screen".
	screenTool := makeChatTool("term-screen", "Read terminal screen", `{"type":"object","properties":{}}`)
	screenHash := SchemaHash("screen", "Read terminal screen", screenTool.Function.Parameters)
	require.NoError(t, storage.SaveMCPToolClassification(db, &storage.MCPToolClassification{
		Username:    "alice",
		Project:     "acme/app",
		ServerID:    "term",
		ToolName:    "screen",
		Permissions: "r--------",
		SchemaHash:  screenHash,
		CommandHash: CommandHash([]string{"/usr/bin/term-mcp"}),
		SealedBy:    "alice",
	}))

	reg := tools.NewToolRegistry()
	earthRead, err := tools.ParsePermissions("r--------")
	require.NoError(t, err)
	// Built-in tool that must survive Stop() untouched.
	reg.Register(dummyBuiltinTool{name: "read_file"}, earthRead)

	mgr := &fakeMCPManager{
		clients: []schemas.MCPClientState{
			{
				Name:            "term",
				ExecutionConfig: &schemas.MCPClientConfig{ID: "term", Name: "term"},
				State:           MCPConnectionStateConnected,
			},
		},
		toolsByClient: map[string][]schemas.ChatTool{
			"term": {
				screenTool,
				makeChatTool("term-send_keys", "Send keystrokes", `{"type":"object","properties":{"keys":{"type":"string"}}}`),
				makeChatTool("term-blocked", "Blocked tool", `{"type":"object","properties":{}}`),
				makeChatTool("term-unknown", "Unclassified tool", `{"type":"object","properties":{}}`),
			},
		},
	}

	cfg := config.MCPConfig{
		ToolTimeout:     5000,
		MaxOutputTokens: 1000,
		Servers: []config.MCPServerConfig{
			{
				ID:      "term",
				Command: []string{"/usr/bin/term-mcp"},
				Tools: []config.MCPToolOverride{
					{Name: "send_keys", Permissions: "--x------"},
					{Name: "blocked", Permissions: "---------"},
				},
			},
		},
	}

	bridge, err := NewBridge(BridgeOpts{
		Config:       cfg,
		Registry:     reg,
		DB:           db,
		Username:     "alice",
		Project:      "acme/app",
		SyncInterval: 20 * time.Millisecond,
		ManagerFactory: func(context.Context, schemas.MCPConfig) (MCPClientManager, error) {
			return mgr, nil
		},
	})
	require.NoError(t, err)
	require.NoError(t, bridge.Start(context.Background()))

	// Initial sync registered sealed ("term-screen") and preclassified ("term-send_keys"),
	// while withholding denied ("term-blocked") and unclassified ("term-unknown").
	_, hasScreen := reg.Get("term-screen")
	_, hasSendKeys := reg.Get("term-send_keys")
	_, hasBlocked := reg.Get("term-blocked")
	_, hasUnknown := reg.Get("term-unknown")
	assert.True(t, hasScreen, "sealed tool with matching hash must be registered")
	assert.True(t, hasSendKeys, "preclassified tool must be registered")
	assert.False(t, hasBlocked, "sealed-deny (---------) tool must not be registered")
	assert.False(t, hasUnknown, "unclassified tool must not be registered")

	statuses := bridge.Status()
	require.Len(t, statuses, 1)
	assert.Equal(t, "term", statuses[0].ID)
	assert.Equal(t, "connected", statuses[0].State)
	require.Len(t, statuses[0].Tools, 4)

	byName := make(map[string]ToolStatus, len(statuses[0].Tools))
	for _, ts := range statuses[0].Tools {
		byName[ts.Name] = ts
	}
	assert.Equal(t, ToolStateSealed, byName["screen"].State)
	assert.True(t, byName["screen"].Registered)
	assert.Equal(t, ToolStatePreclassified, byName["send_keys"].State)
	assert.True(t, byName["send_keys"].Registered)
	assert.Equal(t, ToolStatePreclassified, byName["blocked"].State)
	assert.False(t, byName["blocked"].Registered)
	assert.Equal(t, ToolStateUnclassified, byName["unknown"].State)
	assert.False(t, byName["unknown"].Registered)

	// Periodic sync polling detects removed tools and unregisters them.
	mgr.setTools(map[string][]schemas.ChatTool{
		"term": {screenTool},
	})
	require.Eventually(t, func() bool {
		_, stillThere := reg.Get("term-send_keys")
		return !stillThere && mgr.getToolCalls.Load() >= 2
	}, time.Second, 10*time.Millisecond, "periodic sync should poll GetToolPerClient and unregister removed tools")

	// Stop tears down polling, unregisters all remaining MCP tools, leaves built-in tools intact, and calls Cleanup().
	require.NoError(t, bridge.Stop())

	_, hasScreen = reg.Get("term-screen")
	_, hasBuiltin := reg.Get("read_file")
	assert.False(t, hasScreen, "Stop must unregister MCP tools")
	assert.True(t, hasBuiltin, "Stop must not unregister non-MCP built-in tools")
	assert.Equal(t, int32(1), mgr.cleanupCalls.Load(), "Stop must call manager.Cleanup() once")

	stoppedStatus := bridge.Status()
	require.Len(t, stoppedStatus, 1)
	assert.Equal(t, "disconnected", stoppedStatus[0].State)
	for _, ts := range stoppedStatus[0].Tools {
		assert.False(t, ts.Registered)
	}

	// Idempotent second Stop does not call Cleanup again.
	require.NoError(t, bridge.Stop())
	assert.Equal(t, int32(1), mgr.cleanupCalls.Load())
}

// fakeSandboxRunner is a Runner + SandboxStreamer used to prove WHERE an MCP
// stdio child is addressed. It never touches podman: the container name and the
// binary lookup are canned, so a test can assert the transport's command line
// without a sandbox (edict 1166).
type fakeSandboxRunner struct {
	container   string
	binaries    map[string]string
	env         map[string]string
	ensureErr   error
	ensureCalls atomic.Int32
	execCalls   atomic.Int32
	execArgv    []string
}

func (f *fakeSandboxRunner) Run(context.Context, runners.Input) (runners.Output, error) {
	return runners.Output{}, nil
}
func (f *fakeSandboxRunner) Restart(context.Context) error        { return nil }
func (f *fakeSandboxRunner) Close(context.Context) error          { return nil }
func (f *fakeSandboxRunner) AllowFallback(bool)                   {}
func (f *fakeSandboxRunner) RunnerType() string                   { return "podman" }
func (f *fakeSandboxRunner) GetOS() string                        { return "linux" }
func (f *fakeSandboxRunner) SetMessageChannel(chan<- runners.Msg) {}
func (f *fakeSandboxRunner) HealthCheck(context.Context) error    { return nil }

func (f *fakeSandboxRunner) SandboxTarget() runners.SandboxTarget {
	return runners.SandboxTarget{Container: f.container, Workdir: "/work"}
}

func (f *fakeSandboxRunner) EnsureContainer(context.Context) error {
	f.ensureCalls.Add(1)
	return f.ensureErr
}

func (f *fakeSandboxRunner) ContainerLookPath(_ context.Context, binary string) (string, error) {
	path, ok := f.binaries[binary]
	if !ok {
		return "", fmt.Errorf("binary not found in sandbox container %s", f.container)
	}
	return path, nil
}

func (f *fakeSandboxRunner) ContainerEnv(_ context.Context, names []string) (map[string]string, error) {
	out := make(map[string]string, len(names))
	for _, name := range names {
		if value, ok := f.env[name]; ok {
			out[name] = value
		}
	}
	return out, nil
}

func (f *fakeSandboxRunner) ExecStream(_ context.Context, spec runners.ExecStreamSpec) (int, error) {
	f.execCalls.Add(1)
	f.execArgv = append([]string(nil), spec.Argv...)
	return 0, nil
}

// dialedStdio returns the stdio config the bridge is about to hand Bifrost.
func dialedStdio(t *testing.T, bridge *Bridge, runner runners.Runner) schemas.MCPConfig {
	t.Helper()
	streamer, ok, err := sandboxStreamer(runner)
	require.NoError(t, err)
	if !ok {
		t.Fatalf("runner %T is not a sandbox streamer", runner)
	}
	cfg, failures := bridge.sandboxDialConfig(context.Background(), streamer)
	require.Empty(t, failures)
	return cfg
}

// TestBridge_SandboxRunnerAddressesContainer pins the spawn target: with a
// sandbox runner injected via BridgeOpts, the child command/args address the
// runner (an asimi relay carrying the container name) and are never the bare
// configured binary. The injection, not a global, is what makes this provable.
func TestBridge_SandboxRunnerAddressesContainer(t *testing.T) {
	cfg := config.MCPConfig{
		Servers: []config.MCPServerConfig{
			{ID: "gopls", Command: []string{"gopls", "mcp"}},
		},
	}
	runner := &fakeSandboxRunner{
		container: "asimi-shell-daonb-asimi-1234",
		binaries:  map[string]string{"gopls": "/go/bin/gopls"},
	}
	bridge, err := NewBridge(BridgeOpts{Config: cfg, Runner: runner})
	require.NoError(t, err)

	stdioCfg := dialedStdio(t, bridge, runner)
	require.Len(t, stdioCfg.ClientConfigs, 1)
	stdio := stdioCfg.ClientConfigs[0].StdioConfig

	assert.NotEqual(t, "gopls", stdio.Command, "a sandboxed child must never be a bare gopls")
	exe, err := os.Executable()
	require.NoError(t, err)
	assert.Equal(t, exe, stdio.Command, "the child must be this asimi binary, the relay")
	assert.Equal(t, []string{RelaySubcommand}, stdio.Args)

	require.Len(t, stdio.Envs, 1)
	relay, err := relayTargetFromEnv(stdio.Envs)
	require.NoError(t, err)
	assert.Equal(t, runner.container, relay.Container, "the relay must address the Court's container")
	assert.Equal(t, "/go/bin/gopls", relay.Command[0], "the relay must use the in-container binary path")
	assert.Equal(t, []string{"mcp"}, relay.Args)
	assert.Equal(t, int32(1), runner.ensureCalls.Load(), "the container must be ensured before the dial")
}

// TestBridge_HostRunnerSpawnsBareCommand pins the other half of the dispatch
// rule: under genuine isolated-host the runner is a HostRunner and the child is
// the bare configured command, exactly as before.
func TestBridge_HostRunnerSpawnsBareCommand(t *testing.T) {
	cfg := config.MCPConfig{
		Servers: []config.MCPServerConfig{
			{ID: "gopls", Command: []string{"gopls", "mcp"}},
		},
	}
	host := runners.NewHostRunner(0, t.TempDir())
	bridge, err := NewBridge(BridgeOpts{Config: cfg, Runner: host})
	require.NoError(t, err)

	_, ok, err := sandboxStreamer(host)
	require.NoError(t, err)
	assert.False(t, ok, "a HostRunner must not be treated as a sandbox")

	stdio := bridge.bifrostCfg.ClientConfigs[0].StdioConfig
	assert.Equal(t, "gopls", stdio.Command)
	assert.Equal(t, []string{"mcp"}, stdio.Args)
}

// TestBridge_SandboxedEnvNeverRejectedByHostCheck proves BiFrost's host-side
// os.Getenv rejection cannot fire for a sandboxed server: a variable that exists
// only inside the container is materialised as an inline KEY=value inside the
// relay target, so no Envs entry is a bare name.
func TestBridge_SandboxedEnvNeverRejectedByHostCheck(t *testing.T) {
	const name = "SANDBOX_ONLY_TOKEN"
	require.Empty(t, os.Getenv(name), "precondition: the variable must not exist on the host")

	cfg := config.MCPConfig{
		Servers: []config.MCPServerConfig{{
			ID:      "gopls",
			Command: []string{"gopls", "mcp"},
			Env:     []string{name, "INLINE=1"},
		}},
	}
	runner := &fakeSandboxRunner{
		container: "asimi-shell-daonb-asimi-1234",
		binaries:  map[string]string{"gopls": "/go/bin/gopls"},
		env:       map[string]string{name: "from-sandbox"},
	}
	bridge, err := NewBridge(BridgeOpts{Config: cfg, Runner: runner})
	require.NoError(t, err)

	stdio := dialedStdio(t, bridge, runner).ClientConfigs[0].StdioConfig

	// BiFrost's own pre-spawn check: a bare name whose os.Getenv is empty is a
	// hard error. Every env entry here must be inline.
	for _, entry := range stdio.Envs {
		envName, _, hasValue := strings.Cut(entry, "=")
		assert.True(t, hasValue, "env entry %q must be inline", entry)
		require.NotEmpty(t, envName)
	}

	relay, err := relayTargetFromEnv(stdio.Envs)
	require.NoError(t, err)
	assert.Contains(t, relay.Env, name+"=from-sandbox", "the value must come from the sandbox")
	assert.Contains(t, relay.Env, "INLINE=1", "inline entries pass through")
}

// TestBridge_SandboxRefusalDoesNotFallBack proves a sandboxed child never
// degrades to a host exec: when the container cannot be brought up (a void
// mandate is the sharpest case) no client is dialed at all, and the refusal is
// reported per server rather than replaced by a host spawn.
func TestBridge_SandboxRefusalDoesNotFallBack(t *testing.T) {
	cfg := config.MCPConfig{
		Servers: []config.MCPServerConfig{
			{ID: "gopls", Command: []string{"gopls", "mcp"}},
		},
	}
	runner := &fakeSandboxRunner{
		container: "asimi-shell-daonb-asimi-1234",
		binaries:  map[string]string{"gopls": "/go/bin/gopls"},
		ensureErr: runners.MandateVoidError{OwnerPID: 4242},
	}
	bridge, err := NewBridge(BridgeOpts{Config: cfg, Runner: runner})
	require.NoError(t, err)

	cfgOut, failures := bridge.sandboxDialConfig(context.Background(), runner)
	assert.Empty(t, cfgOut.ClientConfigs, "a refused sandbox must dial nothing — never a host spawn")
	require.Contains(t, failures, "gopls")
	assert.Contains(t, failures["gopls"].Error(), "mandate is void")
}

// TestBridge_MissingSandboxBinaryIsLoud proves a binary absent from the image
// is refused per server with the container named, instead of presenting as a
// silently empty server.
func TestBridge_MissingSandboxBinaryIsLoud(t *testing.T) {
	cfg := config.MCPConfig{
		Servers: []config.MCPServerConfig{
			{ID: "gopls", Command: []string{"gopls", "mcp"}},
			{ID: "ht-mcp", Command: []string{"ht-mcp", "--debug"}},
		},
	}
	runner := &fakeSandboxRunner{
		container: "asimi-shell-daonb-asimi-1234",
		binaries:  map[string]string{"ht-mcp": "/go/bin/ht-mcp"},
	}
	bridge, err := NewBridge(BridgeOpts{Config: cfg, Runner: runner})
	require.NoError(t, err)

	cfgOut, failures := bridge.sandboxDialConfig(context.Background(), runner)
	require.Contains(t, failures, "gopls")
	assert.Contains(t, failures["gopls"].Error(), "binary not found in sandbox")
	require.Len(t, cfgOut.ClientConfigs, 1, "only the resolvable server is dialed")
	assert.Equal(t, "ht-mcp", cfgOut.ClientConfigs[0].ID)
}

// TestBridge_SetRunnerRebindsDialTarget pins the mutable-runner case: a runner
// replaced after construction (InitShellRunner / build-sandbox re-init) is the
// one a later dial addresses, so a child never keeps pointing at a container
// that was closed under it.
func TestBridge_SetRunnerRebindsDialTarget(t *testing.T) {
	cfg := config.MCPConfig{
		Servers: []config.MCPServerConfig{
			{ID: "gopls", Command: []string{"gopls", "mcp"}},
		},
	}
	first := &fakeSandboxRunner{
		container: "asimi-shell-daonb-asimi-old",
		binaries:  map[string]string{"gopls": "/go/bin/gopls"},
	}
	bridge, err := NewBridge(BridgeOpts{Config: cfg, Runner: first})
	require.NoError(t, err)

	second := &fakeSandboxRunner{
		container: "asimi-shell-daonb-asimi-new",
		binaries:  map[string]string{"gopls": "/go/bin/gopls"},
	}
	bridge.SetRunner(second)

	stdio := dialedStdio(t, bridge, second).ClientConfigs[0].StdioConfig
	relay, err := relayTargetFromEnv(stdio.Envs)
	require.NoError(t, err)
	assert.Equal(t, "asimi-shell-daonb-asimi-new", relay.Container)
	assert.Equal(t, int32(0), first.ensureCalls.Load(), "the replaced runner must not be touched")
}

// TestBridge_NoSandboxRunnerIsPreFixBehaviour records what the tree did before
// edict 1166: with no runner bound (the pre-fix BridgeOpts carried none), every
// configured server was a bare host command. The sandbox test above asserts the
// complement — that an injected sandbox runner never produces this command — so
// it fails on pre-fix code by construction.
func TestBridge_NoSandboxRunnerIsPreFixBehaviour(t *testing.T) {
	cfg := config.MCPConfig{
		Servers: []config.MCPServerConfig{
			{ID: "gopls", Command: []string{"gopls", "mcp"}},
		},
	}
	bridge, err := NewBridge(BridgeOpts{Config: cfg})
	require.NoError(t, err)

	_, ok, err := sandboxStreamer(bridge.runner)
	require.NoError(t, err)
	assert.False(t, ok)
	stdio := bridge.bifrostCfg.ClientConfigs[0].StdioConfig
	assert.Equal(t, "gopls", stdio.Command, "pre-fix / isolated-host shape")
	assert.Empty(t, stdio.Envs, "pre-fix: the child's env was passed through verbatim")
}

// answeringSandboxRunner answers the pre-warm handshake, so a test can assert
// the pre-warm OBSERVES warmth instead of treating "exec returned nil" as
// success (edict 1166, judge finding C).
type answeringSandboxRunner struct {
	fakeSandboxRunner
	answer bool
	sawIn  atomic.Int32
	mu     sync.Mutex
	stdout []byte
}

func (r *answeringSandboxRunner) ExecStream(_ context.Context, spec runners.ExecStreamSpec) (int, error) {
	if spec.Stdin != nil {
		buf := make([]byte, 256)
		n, _ := spec.Stdin.Read(buf)
		if n > 0 {
			r.sawIn.Add(1)
		}
	}
	if r.answer && spec.Stdout != nil {
		// A minimal JSON-RPC initialize reply.
		line := []byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18"}}` + "\n")
		_, _ = spec.Stdout.Write(line)
		r.mu.Lock()
		r.stdout = append(r.stdout, line...)
		r.mu.Unlock()
	}
	return 0, nil
}

// TestBridge_PrewarmObservesInitializeReply pins finding C: the pre-warm must
// speak the handshake and report the measured latency, so the number the
// cold-start decision rests on is verifiable from the tree. A pre-warm that
// merely survives an exec is reported as "no initialize reply".
func TestBridge_PrewarmObservesInitializeReply(t *testing.T) {
	cfg := config.MCPConfig{Servers: []config.MCPServerConfig{
		{ID: "gopls", Command: []string{"gopls", "mcp"}},
	}}
	runner := &answeringSandboxRunner{
		fakeSandboxRunner: fakeSandboxRunner{
			container: "asimi-shell-daonb-asimi-1234",
			binaries:  map[string]string{"gopls": "/go/bin/gopls"},
		},
		answer: true,
	}
	bridge, err := NewBridge(BridgeOpts{Config: cfg, Runner: runner})
	require.NoError(t, err)
	bridge.prewarmTimeout = 2 * time.Second

	stdio := dialedStdio(t, bridge, runner).ClientConfigs[0].StdioConfig
	relay, err := relayTargetFromEnv(stdio.Envs)
	require.NoError(t, err)

	res := bridge.prewarmOne(context.Background(), runner, relay)
	require.NoError(t, res.Err)
	assert.True(t, res.Answered, "the pre-warm must observe the initialize reply, not just a clean exit")
	assert.Greater(t, res.Latency, time.Duration(0), "the measured latency is the number the decision rests on")
	assert.Greater(t, runner.sawIn.Load(), int32(0), "the pre-warm must actually send initialize")
	assert.Equal(t, "gopls", res.ServerID)
	assert.Equal(t, runner.container, res.Container)
}

// TestBridge_PrewarmSilentChildIsNotSuccess pins the other half: a child that
// exits without answering must NOT be reported as warmed.
func TestBridge_PrewarmSilentChildIsNotSuccess(t *testing.T) {
	cfg := config.MCPConfig{Servers: []config.MCPServerConfig{
		{ID: "gopls", Command: []string{"gopls", "mcp"}},
	}}
	runner := &answeringSandboxRunner{
		fakeSandboxRunner: fakeSandboxRunner{
			container: "asimi-shell-daonb-asimi-1234",
			binaries:  map[string]string{"gopls": "/go/bin/gopls"},
		},
		answer: false,
	}
	bridge, err := NewBridge(BridgeOpts{Config: cfg, Runner: runner})
	require.NoError(t, err)
	bridge.prewarmTimeout = 2 * time.Second

	stdio := dialedStdio(t, bridge, runner).ClientConfigs[0].StdioConfig
	relay, err := relayTargetFromEnv(stdio.Envs)
	require.NoError(t, err)

	res := bridge.prewarmOne(context.Background(), runner, relay)
	assert.False(t, res.Answered, "a silent child is not a warm cache")
}

// notAStreamerRunner reports RunnerType()=="podman" but does NOT implement
// SandboxStreamer. It must fail CLOSED: dialing nothing beats spawning the child
// on the host (edict 1166, chancellor's finding 3).
type notAStreamerRunner struct{ runners.Runner }

func (r *notAStreamerRunner) RunnerType() string { return "podman" }

// TestBridge_SandboxTypedRunnerFailsClosed pins finding 3: a runner that claims
// podman but cannot be driven as a sandbox is a refusal, not a licence to spawn
// on the host. Before the fix `sandboxStreamer` returned (nil,false) and the
// bridge dialed `b.bifrostCfg` — a bare host command.
func TestBridge_SandboxTypedRunnerFailsClosed(t *testing.T) {
	cfg := config.MCPConfig{Servers: []config.MCPServerConfig{
		{ID: "gopls", Command: []string{"gopls", "mcp"}},
	}}
	// A HostRunner behind the podman type name: the type assertion fails.
	inner := runners.NewHostRunner(0, t.TempDir())
	bogus := &notAStreamerRunner{Runner: inner}

	_, sandboxed, err := sandboxStreamer(bogus)
	require.Error(t, err, "a podman-typed runner that cannot stream is an error, not a host spawn")
	assert.False(t, sandboxed)
	assert.Contains(t, err.Error(), "podman")

	var dialed atomic.Value
	bridge, err := NewBridge(BridgeOpts{Config: cfg, Runner: bogus})
	require.NoError(t, err)
	bridge.managerFactory = func(_ context.Context, got schemas.MCPConfig) (MCPClientManager, error) {
		dialed.Store(got)
		return &fakeMCPManager{}, nil
	}
	require.NoError(t, bridge.Start(context.Background()))
	defer func() { require.NoError(t, bridge.Stop()) }()

	require.Eventually(t, func() bool { return dialed.Load() != nil }, 2*time.Second, 10*time.Millisecond)
	got := dialed.Load().(schemas.MCPConfig)
	assert.Empty(t, got.ClientConfigs,
		"a podman-typed runner that cannot stream must dial nothing — never a bare host command")
}

// TestBridge_RelayDiagnosticsReachTheLog pins finding 1: the relay's failures
// must reach a channel the Court reads. BiFrost discards a stdio child's stderr,
// so the relay writes a status file and the bridge drains it per server.
func TestBridge_RelayDiagnosticsReachTheLog(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	statusPath := filepath.Join(t.TempDir(), "gopls.log")
	line := fmt.Sprintf(`{"server_id":"gopls","container":"asimi-shell-x-1","phase":"exec","error":"container removed mid-flight","occurred_at":"2026-12-15T00:00:00Z"}`)
	require.NoError(t, os.WriteFile(statusPath, []byte(line+"\n"), 0o600))

	bridge, err := NewBridge(BridgeOpts{
		Config: config.MCPConfig{Servers: []config.MCPServerConfig{{ID: "gopls", Command: []string{"gopls"}}}},
		Logger: logger,
	})
	require.NoError(t, err)
	bridge.relayStatusPaths["gopls"] = statusPath

	bridge.drainRelayDiagnostics()

	out := buf.String()
	assert.Contains(t, out, "mcp relay reported a failure")
	assert.Contains(t, out, "gopls", "the log line must name the server")
	assert.Contains(t, out, "asimi-shell-x-1", "the log line must name the container")
	assert.Contains(t, out, "container removed mid-flight", "the reason must survive")
	assert.Contains(t, out, "exec")

	// Drained: a second pass must not replay it.
	buf.Reset()
	bridge.drainRelayDiagnostics()
	assert.NotContains(t, buf.String(), "container removed mid-flight")
}

// TestBridge_ReconcileDrainsRelayDiagnostics pins the CALL SITE, not just the
// mechanism: TestBridge_RelayDiagnosticsReachTheLog invokes the drain directly,
// so it stays green even if Reconcile forgets to call it — and then an in-relay
// failure (the container replaced mid-flight is the edict's named case) never
// reaches the Court's log in production, which is the whole remedy for the
// chancellor's finding 1. A nil manager keeps Reconcile side-effect free past
// the drain.
func TestBridge_ReconcileDrainsRelayDiagnostics(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	statusPath := filepath.Join(t.TempDir(), "gopls.log")
	line := `{"server_id":"gopls","container":"asimi-shell-x-1","phase":"exec","error":"container removed mid-flight","occurred_at":"2026-12-15T00:00:00Z"}`
	require.NoError(t, os.WriteFile(statusPath, []byte(line+"\n"), 0o600))

	bridge, err := NewBridge(BridgeOpts{
		Config: config.MCPConfig{Servers: []config.MCPServerConfig{{ID: "gopls", Command: []string{"gopls"}}}},
		Logger: logger,
	})
	require.NoError(t, err)
	bridge.relayStatusPaths["gopls"] = statusPath

	// The production entry point — no manager, so nothing else runs.
	bridge.Reconcile(context.Background())

	out := buf.String()
	assert.Contains(t, out, "mcp relay reported a failure",
		"Reconcile must drain the relay status files; otherwise in-relay failures never reach the Court's log")
	assert.Contains(t, out, "asimi-shell-x-1")
	assert.Contains(t, out, "container removed mid-flight")
}

// TestRelayTargetCarriesStatusPath proves the diagnostics path travels with the
// target as an inline env entry, so the relay child receives it the same way it
// receives the target (and BiFrost's host-side env check sees only inline
// values).
func TestRelayTargetCarriesStatusPath(t *testing.T) {
	target := RelayTarget{ServerID: "gopls", Container: "c", StatusPath: "/tmp/x/gopls.log", Command: []string{"/go/bin/gopls"}}
	envs, err := target.RelayEnvironment()
	require.NoError(t, err)

	var sawTarget, sawStatus bool
	for _, kv := range envs {
		name, _, hasValue := strings.Cut(kv, "=")
		assert.True(t, hasValue, "env entry %q must be inline", kv)
		switch name {
		case RelayEnvVar:
			sawTarget = true
		case RelayStatusVar:
			sawStatus = true
			assert.Contains(t, kv, "/tmp/x/gopls.log")
		}
	}
	assert.True(t, sawTarget)
	assert.True(t, sawStatus, "the relay must be told where to record its diagnostics")
}

// TestInitializeRequestIsWellFormed pins finding 2: the pre-warm request must be
// a well-formed MCP `initialize`, not one that only works by server leniency.
// It is a legacy handshake — not "the message Bifrost sends" — and it carries
// the required clientInfo.
func TestInitializeRequestIsWellFormed(t *testing.T) {
	raw := strings.TrimSpace(string(initializeRequest(7)))
	var req struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  struct {
			ProtocolVersion string         `json:"protocolVersion"`
			Capabilities    map[string]any `json:"capabilities"`
			ClientInfo      *struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"clientInfo"`
		} `json:"params"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &req))
	assert.Equal(t, "2.0", req.JSONRPC)
	assert.Equal(t, 7, req.ID)
	assert.Equal(t, "initialize", req.Method)
	assert.Equal(t, legacyProtocolVersion, req.Params.ProtocolVersion)
	require.NotNil(t, req.Params.ClientInfo, "MCP declares clientInfo required; omit it and the probe only works by leniency")
	assert.NotEmpty(t, req.Params.ClientInfo.Name)
	assert.NotEmpty(t, req.Params.ClientInfo.Version)
}

// TestPrewarmSilentChildReportsTail pins the trivial finding: the probe's tail
// is reported when a child says nothing, so the warning carries the reason.
func TestPrewarmSilentChildReportsTail(t *testing.T) {
	cfg := config.MCPConfig{Servers: []config.MCPServerConfig{
		{ID: "gopls", Command: []string{"gopls", "mcp"}},
	}}
	runner := &tailSandboxRunner{
		fakeSandboxRunner: fakeSandboxRunner{
			container: "asimi-shell-daonb-asimi-1234",
			binaries:  map[string]string{"gopls": "/go/bin/gopls"},
		},
	}
	bridge, err := NewBridge(BridgeOpts{Config: cfg, Runner: runner})
	require.NoError(t, err)
	bridge.prewarmTimeout = 2 * time.Second

	stdio := dialedStdio(t, bridge, runner).ClientConfigs[0].StdioConfig
	relay, err := relayTargetFromEnv(stdio.Envs)
	require.NoError(t, err)

	res := bridge.prewarmOne(context.Background(), runner, relay)
	assert.False(t, res.Answered)
	assert.Contains(t, res.Tail, "loading module graph", "a silent child's last output must reach the warning")
}

// tailSandboxRunner writes a diagnostic line to stdout and never answers.
type tailSandboxRunner struct{ fakeSandboxRunner }

func (r *tailSandboxRunner) ExecStream(_ context.Context, spec runners.ExecStreamSpec) (int, error) {
	if spec.Stdout != nil {
		_, _ = spec.Stdout.Write([]byte("loading module graph: 3/3\n"))
	}
	return 0, nil
}
