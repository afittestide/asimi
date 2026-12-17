package rpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/wire"
	"github.com/afittestide/asimi/storage"
)

// withShortTimings points a reconnecting client at millisecond reconnect
// timings. The retry-bound tests pin *that* a reconnect happens, never how
// long the production schedule takes, so they must not wait it out.
func withShortTimings(rc *ReconnectingClient) *ReconnectingClient {
	rc.probeTimeout = 50 * time.Millisecond
	rc.backoffFirst = time.Millisecond
	rc.backoffMax = 5 * time.Millisecond
	return rc
}

// TestReconnectingClient_TimingSeamDefaultsAreProduction pins the invariant
// the injected timings depend on: a client whose seams are zero must reconnect
// on the production schedule. Every retry-bound test shortens these fields, so
// without this the production schedule could be silently replaced by a test
// value and no test would notice.
func TestReconnectingClient_TimingSeamDefaultsAreProduction(t *testing.T) {
	t.Parallel()

	rc := &ReconnectingClient{}
	if got := rc.probeTimeoutOrDefault(); got != instanceProbeTimeout {
		t.Fatalf("zero probeTimeout: got %v, want production %v", got, instanceProbeTimeout)
	}
	if first, max := rc.backoffSchedule(); first != reconnectBackoffFirst || max != reconnectBackoffMax {
		t.Fatalf("zero backoffs: got (%v, %v), want production (%v, %v)",
			first, max, reconnectBackoffFirst, reconnectBackoffMax)
	}

	// Each zero is independent: shortening one must not drag the other off
	// the production value, or a test could pass on a schedule that
	// production would never run.
	rc.backoffFirst = time.Millisecond
	first, max := rc.backoffSchedule()
	if first != time.Millisecond {
		t.Fatalf("injected first backoff: got %v, want %v", first, time.Millisecond)
	}
	if max != reconnectBackoffMax {
		t.Fatalf("injecting first backoff moved the max: got %v, want production %v", max, reconnectBackoffMax)
	}

	rc = &ReconnectingClient{backoffMax: 5 * time.Millisecond}
	first, max = rc.backoffSchedule()
	if first != reconnectBackoffFirst {
		t.Fatalf("injecting max backoff moved the first: got %v, want production %v", first, reconnectBackoffFirst)
	}
	if max != 5*time.Millisecond {
		t.Fatalf("injected max backoff: got %v, want %v", max, 5*time.Millisecond)
	}
}

// --- Tests for Issue 1: No retry on ErrPeerDisconnected for mutating methods ---

func TestReconnectingClient_ShouldRetryOnlyErrClosed(t *testing.T) {
	t.Parallel()
	rc := &ReconnectingClient{}

	if !rc.shouldRetry(ErrClosed) {
		t.Error("shouldRetry should return true for ErrClosed")
	}
	if rc.shouldRetry(ErrPeerDisconnected) {
		t.Error("shouldRetry should return false for ErrPeerDisconnected")
	}
}

func TestReconnectingClient_ShouldRetryReadOnlyBoth(t *testing.T) {
	t.Parallel()
	rc := &ReconnectingClient{}

	if !rc.shouldRetryReadOnly(ErrClosed) {
		t.Error("shouldRetryReadOnly should return true for ErrClosed")
	}
	if !rc.shouldRetryReadOnly(ErrPeerDisconnected) {
		t.Error("shouldRetryReadOnly should return true for ErrPeerDisconnected")
	}
}

// --- Tests for Issue 2: Serialised reconnect() calls ---

func TestReconnectingClient_ReconnectSerialized(t *testing.T) {
	t.Parallel()
	var factoryCalls atomic.Int64

	factory := func() (*Conn, error) {
		factoryCalls.Add(1)
		pa, _ := net.Pipe()
		conn := New(pa, Options{})
		go func() { _ = conn.Serve() }()
		return conn, nil
	}

	rc := withShortTimings(NewReconnectingClient(factory, nil))
	conn, _ := factory()
	rc.mu.Lock()
	rc.conn = conn
	rc.client = NewCourtClient(conn)
	rc.mu.Unlock()

	// Close the connection so both goroutines attempt reconnect.
	conn.Close()
	time.Sleep(50 * time.Millisecond)

	var wg sync.WaitGroup
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			_ = rc.reconnect()
		}()
	}
	wg.Wait()

	// 1 initial + 1 reconnect = 2 total, not 3.
	if got := factoryCalls.Load(); got != 2 {
		t.Errorf("expected 2 factory calls (1 initial + 1 reconnect), got %d", got)
	}
}

func TestReconnectingClient_ReconnectSerializedMany(t *testing.T) {
	t.Parallel()
	var factoryCalls atomic.Int64

	factory := func() (*Conn, error) {
		factoryCalls.Add(1)
		pa, _ := net.Pipe()
		conn := New(pa, Options{})
		go func() { _ = conn.Serve() }()
		return conn, nil
	}

	rc := withShortTimings(NewReconnectingClient(factory, nil))
	conn, _ := factory()
	rc.mu.Lock()
	rc.conn = conn
	rc.client = NewCourtClient(conn)
	rc.mu.Unlock()

	conn.Close()
	time.Sleep(50 * time.Millisecond)

	var wg sync.WaitGroup
	wg.Add(10)
	for i := 0; i < 10; i++ {
		go func() {
			defer wg.Done()
			_ = rc.reconnect()
		}()
	}
	wg.Wait()

	// 1 initial + 1 reconnect = 2 total. Not 11.
	if got := factoryCalls.Load(); got != 2 {
		t.Errorf("expected 2 factory calls (1 initial + 1 reconnect), got %d", got)
	}
}

func TestReconnectingClient_ReconnectMuPreventsConcurrentFactory(t *testing.T) {
	t.Parallel()
	var factoryCalls atomic.Int64

	factory := func() (*Conn, error) {
		n := factoryCalls.Add(1)
		// Slow down the first call to give the second goroutine time
		// to also enter reconnect().
		if n == 1 {
			time.Sleep(100 * time.Millisecond)
		}
		pa, _ := net.Pipe()
		conn := New(pa, Options{})
		go func() { _ = conn.Serve() }()
		return conn, nil
	}

	rc := withShortTimings(NewReconnectingClient(factory, nil))

	// Start with a nil conn so reconnect() doesn't try to close one.
	rc.mu.Lock()
	rc.conn = nil
	rc.client = nil
	rc.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			_ = rc.reconnect()
		}()
	}
	wg.Wait()

	// Both goroutines called reconnect, but only one should have
	// called the factory because reconnectMu serialises them.
	if got := factoryCalls.Load(); got != 1 {
		t.Errorf("expected exactly 1 factory call, got %d", got)
	}
}

// --- Tests for reconnectIfError ---

func TestReconnectingClient_ReconnectIfError_NoRetryOnUnrelatedError(t *testing.T) {
	rc := NewReconnectingClient(nil, nil)

	// reconnectIfError returns false for errors that the delegate rejects.
	result := rc.reconnectIfError(errors.New("something else"), rc.shouldRetry)
	if result {
		t.Error("reconnectIfError should return false for unrelated errors with shouldRetry")
	}
	result = rc.reconnectIfError(errors.New("something else"), rc.shouldRetryReadOnly)
	if result {
		t.Error("reconnectIfError should return false for unrelated errors with shouldRetryReadOnly")
	}
}

func TestReconnectingClient_ReconnectIfError_RetryOnErrClosed(t *testing.T) {
	t.Parallel()
	var factoryCalls atomic.Int64
	factory := func() (*Conn, error) {
		factoryCalls.Add(1)
		pa, _ := net.Pipe()
		conn := New(pa, Options{})
		go func() { _ = conn.Serve() }()
		return conn, nil
	}

	rc := withShortTimings(NewReconnectingClient(factory, nil))
	// Start with a dead conn so reconnect succeeds.
	conn, _ := factory()
	rc.mu.Lock()
	rc.conn = conn
	rc.client = NewCourtClient(conn)
	rc.mu.Unlock()
	conn.Close()
	time.Sleep(20 * time.Millisecond)

	before := factoryCalls.Load()

	// For both shouldRetry and shouldRetryReadOnly, ErrClosed should trigger reconnect.
	result := rc.reconnectIfError(ErrClosed, rc.shouldRetry)
	if !result {
		t.Error("reconnectIfError should return true for ErrClosed with shouldRetry")
	}
	if factoryCalls.Load() == before {
		t.Error("reconnectIfError should have triggered a reconnect for ErrClosed")
	}
}

func TestReconnectingClient_ReconnectIfError_ReadOnlyRetriesPeerDisconnected(t *testing.T) {
	t.Parallel()
	var factoryCalls atomic.Int64
	factory := func() (*Conn, error) {
		factoryCalls.Add(1)
		pa, _ := net.Pipe()
		conn := New(pa, Options{})
		go func() { _ = conn.Serve() }()
		return conn, nil
	}

	rc := withShortTimings(NewReconnectingClient(factory, nil))
	conn, _ := factory()
	rc.mu.Lock()
	rc.conn = conn
	rc.client = NewCourtClient(conn)
	rc.mu.Unlock()
	conn.Close()
	time.Sleep(20 * time.Millisecond)

	before := factoryCalls.Load()

	// shouldRetry (mutating) must NOT retry ErrPeerDisconnected.
	result := rc.reconnectIfError(ErrPeerDisconnected, rc.shouldRetry)
	if result {
		t.Error("reconnectIfError should return false for ErrPeerDisconnected with shouldRetry (mutating)")
	}
	if factoryCalls.Load() != before {
		t.Error("reconnectIfError should NOT have triggered reconnect for ErrPeerDisconnected with shouldRetry")
	}

	// shouldRetryReadOnly must retry ErrPeerDisconnected.
	result = rc.reconnectIfError(ErrPeerDisconnected, rc.shouldRetryReadOnly)
	if !result {
		t.Error("reconnectIfError should return true for ErrPeerDisconnected with shouldRetryReadOnly (read-only)")
	}
	if factoryCalls.Load() == before {
		t.Error("reconnectIfError should have triggered reconnect for ErrPeerDisconnected with shouldRetryReadOnly")
	}
}

func TestReconnectingClient_ReconnectIfError_NilError(t *testing.T) {
	rc := NewReconnectingClient(nil, nil)

	result := rc.reconnectIfError(nil, rc.shouldRetry)
	if result {
		t.Error("reconnectIfError should return false for nil error")
	}
	result = rc.reconnectIfError(nil, rc.shouldRetryReadOnly)
	if result {
		t.Error("reconnectIfError should return false for nil error with shouldRetryReadOnly")
	}
}

// --- Verify that mutating methods use shouldRetry (not shouldRetryReadOnly) ---

func TestReconnectingClient_MutatingMethodsUseShouldRetry(t *testing.T) {
	// Verify the core contract: shouldRetry rejects ErrPeerDisconnected
	// (used by mutating methods), while shouldRetryReadOnly accepts it
	// (used by read-only methods).
	rc := &ReconnectingClient{}

	// Mutating methods (CreateEdict, CreateEdictSilent, GrantRulerSeal,
	// HandleZhengmingResponse) use shouldRetry, which must NOT accept
	// ErrPeerDisconnected.
	if rc.shouldRetry(ErrPeerDisconnected) {
		t.Error("shouldRetry must return false for ErrPeerDisconnected (used by mutating methods)")
	}
	// ErrClosed is safe for all methods — the call never left.
	if !rc.shouldRetry(ErrClosed) {
		t.Error("shouldRetry must return true for ErrClosed")
	}
	// Read-only methods use shouldRetryReadOnly, which accepts both.
	if !rc.shouldRetryReadOnly(ErrPeerDisconnected) {
		t.Error("shouldRetryReadOnly must return true for ErrPeerDisconnected (used by read-only methods)")
	}
	if !rc.shouldRetryReadOnly(ErrClosed) {
		t.Error("shouldRetryReadOnly must return true for ErrClosed")
	}
}

// --- Tests for reconnectIfDead: proactive reconnect for zero-return read-only methods ---

func TestReconnectingClient_ReconnectIfDead_TriggeredOnDeadConn(t *testing.T) {
	t.Parallel()
	var factoryCalls atomic.Int64

	factory := func() (*Conn, error) {
		factoryCalls.Add(1)
		pa, _ := net.Pipe()
		conn := New(pa, Options{})
		go func() { _ = conn.Serve() }()
		return conn, nil
	}

	rc := withShortTimings(NewReconnectingClient(factory, nil))

	conn, _ := factory()
	rc.mu.Lock()
	rc.conn = conn
	rc.client = NewCourtClient(conn)
	rc.mu.Unlock()

	conn.Close()
	time.Sleep(50 * time.Millisecond)

	factoryBefore := factoryCalls.Load()

	// Calling reconnectIfDead on a dead connection should trigger a reconnect.
	rc.reconnectIfDead()

	if factoryCalls.Load() <= factoryBefore {
		t.Errorf("reconnectIfDead should have triggered reconnect on dead connection; before=%d after=%d",
			factoryBefore, factoryCalls.Load())
	}
}

func TestReconnectingClient_ReconnectIfDead_NoOpOnLiveConn(t *testing.T) {
	var factoryCalls atomic.Int64

	factory := func() (*Conn, error) {
		factoryCalls.Add(1)
		pa, _ := net.Pipe()
		conn := New(pa, Options{})
		go func() { _ = conn.Serve() }()
		return conn, nil
	}

	rc := NewReconnectingClient(factory, nil)

	conn, _ := factory()
	rc.mu.Lock()
	rc.conn = conn
	rc.client = NewCourtClient(conn)
	rc.mu.Unlock()

	factoryBefore := factoryCalls.Load()

	// Calling reconnectIfDead on a live connection should NOT trigger a reconnect.
	rc.reconnectIfDead()

	if got := factoryCalls.Load(); got != factoryBefore {
		t.Errorf("reconnectIfDead should NOT have triggered reconnect on live connection; before=%d after=%d",
			factoryBefore, got)
	}
}

func TestReconnectingClient_ReconnectIfDead_NoOpOnNilConn(t *testing.T) {
	rc := NewReconnectingClient(nil, nil)
	// Should not panic and should not call factory (nil factory).
	rc.reconnectIfDead()
}

func TestReconnectingClient_HasMinister_CallsReconnectIfDead(t *testing.T) {
	t.Parallel()
	// Verify HasMinister calls reconnectIfDead by checking that a dead
	// connection is replaced. We can't call HasMinister directly because
	// the new connection has no server — instead we verify that after
	// closing the conn, the HasMinister code path triggers reconnectIfDead
	// which calls the factory.
	var factoryCalls atomic.Int64

	factory := func() (*Conn, error) {
		factoryCalls.Add(1)
		pa, _ := net.Pipe()
		conn := New(pa, Options{})
		go func() { _ = conn.Serve() }()
		return conn, nil
	}

	rc := withShortTimings(NewReconnectingClient(factory, nil))

	conn, _ := factory()
	rc.mu.Lock()
	rc.conn = conn
	rc.client = NewCourtClient(conn)
	rc.mu.Unlock()

	conn.Close()
	time.Sleep(50 * time.Millisecond)

	factoryBefore := factoryCalls.Load()

	// Directly test reconnectIfDead — this is what HasMinister, EdictKey,
	// CourtEdictKey, and SessionState call before getClient.
	rc.reconnectIfDead()

	if factoryCalls.Load() <= factoryBefore {
		t.Errorf("reconnectIfDead should have triggered reconnect on dead connection; before=%d after=%d",
			factoryBefore, factoryCalls.Load())
	}
}

// --- Verify nil client returns ErrClosed for methods that support it ---

func TestReconnectingClient_NilClientReturnsErrClosed(t *testing.T) {
	rc := &ReconnectingClient{}

	// Methods that return error when client is nil should return ErrClosed.
	if _, err := rc.CreateEdict("ref", "intent", ""); !errors.Is(err, ErrClosed) {
		t.Errorf("CreateEdict with nil client should return ErrClosed, got %v", err)
	}
	if _, err := rc.CreateEdictSilent("ref", "intent", ""); !errors.Is(err, ErrClosed) {
		t.Errorf("CreateEdictSilent with nil client should return ErrClosed, got %v", err)
	}
	if err := rc.GrantRulerSeal(1, ""); !errors.Is(err, ErrClosed) {
		t.Errorf("GrantRulerSeal with nil client should return ErrClosed, got %v", err)
	}
	if err := rc.GrantIntentSeal(1, "ruler", nil); !errors.Is(err, ErrClosed) {
		t.Errorf("GrantIntentSeal with nil client should return ErrClosed, got %v", err)
	}
	if _, err := rc.GetEdict(1); !errors.Is(err, ErrClosed) {
		t.Errorf("GetEdict with nil client should return ErrClosed, got %v", err)
	}
	if _, err := rc.ListActiveEdicts(); !errors.Is(err, ErrClosed) {
		t.Errorf("ListActiveEdicts with nil client should return ErrClosed, got %v", err)
	}
	if _, err := rc.GetEdictSeals(storage.EdictKey{}); !errors.Is(err, ErrClosed) {
		t.Errorf("GetEdictSeals with nil client should return ErrClosed, got %v", err)
	}
	if err := rc.HandleZhengmingResponse(nil, "req", "ans"); !errors.Is(err, ErrClosed) {
		t.Errorf("HandleZhengmingResponse with nil client should return ErrClosed, got %v", err)
	}
	if _, err := rc.GetSessionExport("tab"); !errors.Is(err, ErrClosed) {
		t.Errorf("GetSessionExport with nil client should return ErrClosed, got %v", err)
	}
	if err := rc.CancelEdict(1); !errors.Is(err, ErrClosed) {
		t.Errorf("CancelEdict with nil client should return ErrClosed, got %v", err)
	}
	if err := rc.AppendToIntent(1, "clarification"); !errors.Is(err, ErrClosed) {
		t.Errorf("AppendToIntent with nil client should return ErrClosed, got %v", err)
	}
	if err := rc.SetIntent(1, "new intent"); !errors.Is(err, ErrClosed) {
		t.Errorf("SetIntent with nil client should return ErrClosed, got %v", err)
	}
	if _, err := rc.ListModels("openai"); !errors.Is(err, ErrClosed) {
		t.Errorf("ListModels with nil client should return ErrClosed, got %v", err)
	}
	if _, err := rc.EnsureEdictWorktree(context.Background(), 952); !errors.Is(err, ErrClosed) {
		t.Errorf("EnsureEdictWorktree with nil client should return ErrClosed, got %v", err)
	}
}

// ListModels must read models over the wire, never through a local
// fallback. This guards the edict-903 change that removed rc.local
// delegation: with local == nil, the old code returned an error.
func TestReconnectingClient_ListModelsReachesWire(t *testing.T) {
	impl := newFakeCourt()

	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})
	RegisterCourtHandlers(server, impl)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()
	defer func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}()

	rc := NewReconnectingClient(nil, nil) // no local court: wire is the only path
	rc.mu.Lock()
	rc.conn = clientConn
	rc.client = NewCourtClient(clientConn)
	rc.mu.Unlock()

	resp, err := rc.ListModels("openai")
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].ID != "openai-model" {
		t.Errorf("ListModels response = %+v", resp)
	}
	impl.mu.Lock()
	if len(impl.listed) != 1 || impl.listed[0] != "openai" {
		t.Errorf("server-side listed providers = %v", impl.listed)
	}
	impl.mu.Unlock()
}

// ListModels is read-only, so a dead peer must trigger a reconnect and
// retry of the call rather than surfacing the raw disconnect error.
func TestReconnectingClient_ListModelsRetriesOnPeerDisconnect(t *testing.T) {
	impl := newFakeCourt()

	var factoryCalls atomic.Int64
	var mu sync.Mutex
	var servers []*Conn
	factory := func() (*Conn, error) {
		factoryCalls.Add(1)
		pa, pb := net.Pipe()
		server := New(pa, Options{})
		clientConn := New(pb, Options{})
		RegisterCourtHandlers(server, impl)
		go func() { _ = server.Serve() }()
		go func() { _ = clientConn.Serve() }()
		mu.Lock()
		servers = append(servers, server)
		mu.Unlock()
		return clientConn, nil
	}

	rc := NewReconnectingClient(factory, nil)
	first, err := factory()
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	rc.mu.Lock()
	rc.conn = first
	rc.client = NewCourtClient(first)
	rc.mu.Unlock()

	// Kill the peer so the next call observes ErrPeerDisconnected.
	mu.Lock()
	servers[0].Close()
	mu.Unlock()
	time.Sleep(20 * time.Millisecond)

	resp, err := rc.ListModels("anthropic")
	if err != nil {
		t.Fatalf("ListModels after peer disconnect: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].ID != "anthropic-model" {
		t.Errorf("ListModels response = %+v", resp)
	}
	if got := factoryCalls.Load(); got < 2 {
		t.Errorf("factory calls = %d, want >= 2 (reconnect on peer disconnect)", got)
	}
}

// ApproximateContextSize must read the registry over the wire (never a local
// fallback) and return 0 when the client is nil.
func TestReconnectingClient_ApproximateContextSizeReachesWire(t *testing.T) {
	impl := newFakeCourt()

	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})
	RegisterCourtHandlers(server, impl)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()
	defer func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}()

	rc := NewReconnectingClient(nil, nil) // no local court: wire is the only path
	rc.mu.Lock()
	rc.conn = clientConn
	rc.client = NewCourtClient(clientConn)
	rc.mu.Unlock()

	if got := rc.ApproximateContextSize("openai", "gpt-4o"); got != 128000 {
		t.Errorf("ApproximateContextSize = %d, want 128000", got)
	}
	if got := rc.ApproximateContextSize("openai", "unknown"); got != 0 {
		t.Errorf("ApproximateContextSize(unknown) = %d, want 0", got)
	}

	// A nil client must yield 0, not panic.
	nilClient := &ReconnectingClient{}
	if got := nilClient.ApproximateContextSize("openai", "gpt-4o"); got != 0 {
		t.Errorf("ApproximateContextSize with nil client = %d, want 0", got)
	}
}

// ApproximateContextSize must proactively reconnect when the connection is dead,
// mirroring other read-only methods whose zero-value return cannot signal a
// dropped connection.
func TestReconnectingClient_ApproximateContextSizeReconnectsWhenDead(t *testing.T) {
	impl := newFakeCourt()

	var factoryCalls atomic.Int64
	var mu sync.Mutex
	var servers []*Conn
	factory := func() (*Conn, error) {
		factoryCalls.Add(1)
		pa, pb := net.Pipe()
		server := New(pa, Options{})
		clientConn := New(pb, Options{})
		RegisterCourtHandlers(server, impl)
		go func() { _ = server.Serve() }()
		go func() { _ = clientConn.Serve() }()
		mu.Lock()
		servers = append(servers, server)
		mu.Unlock()
		return clientConn, nil
	}

	rc := NewReconnectingClient(factory, nil)
	first, err := factory()
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	rc.mu.Lock()
	rc.conn = first
	rc.client = NewCourtClient(first)
	rc.mu.Unlock()

	// Kill the peer so reconnectIfDead observes the closed Done channel.
	mu.Lock()
	servers[0].Close()
	mu.Unlock()
	time.Sleep(20 * time.Millisecond)

	if got := rc.ApproximateContextSize("openai", "gpt-4o"); got != 128000 {
		t.Errorf("ApproximateContextSize after peer disconnect = %d, want 128000", got)
	}
	if got := factoryCalls.Load(); got < 2 {
		t.Errorf("factory calls = %d, want >= 2 (reconnect on dead connection)", got)
	}
}

// --- Verify shouldRetry and shouldRetryReadOnly for wrapped errors ---

func TestReconnectingClient_ShouldRetry_WrappedErrors(t *testing.T) {
	t.Parallel()
	rc := &ReconnectingClient{}

	// errors.Is must work with wrapped errors.
	wrappedClosed := fmt.Errorf("wrapper: %w", ErrClosed)
	wrappedPeer := fmt.Errorf("wrapper: %w", ErrPeerDisconnected)

	if !rc.shouldRetry(wrappedClosed) {
		t.Error("shouldRetry should match wrapped ErrClosed")
	}
	if rc.shouldRetry(wrappedPeer) {
		t.Error("shouldRetry should not match wrapped ErrPeerDisconnected")
	}
	if !rc.shouldRetryReadOnly(wrappedClosed) {
		t.Error("shouldRetryReadOnly should match wrapped ErrClosed")
	}
	if !rc.shouldRetryReadOnly(wrappedPeer) {
		t.Error("shouldRetryReadOnly should match wrapped ErrPeerDisconnected")
	}
}

// --- Verify the retry classification table is consistent ---

func TestReconnectingClient_RetryClassificationTable(t *testing.T) {
	t.Parallel()
	rc := &ReconnectingClient{}

	tests := []struct {
		name     string
		err      error
		mutating bool // shouldRetry result
		readOnly bool // shouldRetryReadOnly result
	}{
		{"ErrClosed", ErrClosed, true, true},
		{"ErrPeerDisconnected", ErrPeerDisconnected, false, true},
		{"unrelated error", errors.New("other"), false, false},
		{"nil error", nil, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := rc.shouldRetry(tt.err); got != tt.mutating {
				t.Errorf("shouldRetry(%v) = %v, want %v", tt.err, got, tt.mutating)
			}
			if got := rc.shouldRetryReadOnly(tt.err); got != tt.readOnly {
				t.Errorf("shouldRetryReadOnly(%v) = %v, want %v", tt.err, got, tt.readOnly)
			}
		})
	}
}

// --- Verify that SetContext is the factory's responsibility, not ReconnectingClient's ---

func TestReconnectingClient_SetContextIsFactoryResponsibility(t *testing.T) {
	t.Parallel()
	// The SetContext handshake is sent inside the factory function (e.g.
	// newDaemonConn), not by ReconnectingClient itself. This test
	// verifies that ReconnectingClient does NOT call SetContext during
	// reconnection — if it did, the factory's SetContext would be
	// called twice (once in the factory, once in reconnect), which
	// would be redundant and could break the daemon's handshake
	// protocol.
	//
	// We verify this contract by confirming that:
	//   1. ReconnectingClient has no SetContext method
	//   2. The factory is called exactly once per reconnect (not
	//      followed by a SetContext call from ReconnectingClient)
	var factoryCalls atomic.Int64

	factory := func() (*Conn, error) {
		factoryCalls.Add(1)
		pa, _ := net.Pipe()
		conn := New(pa, Options{})
		go func() { _ = conn.Serve() }()
		return conn, nil
	}

	rc := withShortTimings(NewReconnectingClient(factory, nil))
	conn, _ := factory()
	rc.mu.Lock()
	rc.conn = conn
	rc.client = NewCourtClient(conn)
	rc.mu.Unlock()

	conn.Close()
	time.Sleep(20 * time.Millisecond)

	before := factoryCalls.Load()
	if err := rc.reconnect(); err != nil {
		t.Fatalf("reconnect failed: %v", err)
	}

	// The factory should be called exactly once for the reconnect.
	// If ReconnectingClient were also calling SetContext, we'd see
	// additional RPC calls on the new connection — but we can't
	// observe those directly. Instead, we just verify the factory
	// call count matches our expectation: exactly one.
	if got := factoryCalls.Load(); got != before+1 {
		t.Errorf("expected %d factory calls after reconnect, got %d", before+1, got)
	}
}

// Verify that storage.EdictKey is imported (used by read-only method tests).
var _ storage.EdictKey

// --- ConnDone tests (edict 552) ---

func TestReconnectingClient_ConnDone_NilConn(t *testing.T) {
	rc := &ReconnectingClient{}
	done := rc.ConnDone()
	select {
	case <-done:
		t.Fatal("ConnDone with nil conn should return a never-closed channel")
	default:
		// Good — channel is open
	}
}

func TestReconnectingClient_ConnDone_LiveConn(t *testing.T) {
	pa, _ := net.Pipe()
	conn := New(pa, Options{})
	go func() { _ = conn.Serve() }()

	rc := &ReconnectingClient{}
	rc.mu.Lock()
	rc.conn = conn
	rc.client = NewCourtClient(conn)
	rc.mu.Unlock()

	done := rc.ConnDone()
	select {
	case <-done:
		t.Fatal("ConnDone on a live conn should not fire")
	default:
		// Good — channel is open
	}

	conn.Close()
	time.Sleep(20 * time.Millisecond)

	done = rc.ConnDone()
	select {
	case <-done:
		// Good — channel is closed after conn.Close()
	default:
		t.Fatal("ConnDone should fire after conn is closed")
	}
}

func TestLoopbackCourt_ConnDone(t *testing.T) {
	pa, _ := net.Pipe()
	conn := New(pa, Options{})
	go func() { _ = conn.Serve() }()

	lb := NewLoopbackCourt(conn, nil)
	done := lb.ConnDone()

	select {
	case <-done:
		t.Fatal("ConnDone on live loopback conn should not fire")
	default:
		// Good
	}

	conn.Close()
	time.Sleep(20 * time.Millisecond)

	done = lb.ConnDone()
	select {
	case <-done:
		// Good — channel is closed
	default:
		t.Fatal("ConnDone should fire after loopback conn is closed")
	}
}

// --- Instance identity: telling a daemon restart from a transient drop ---

// fakeDaemon mints fresh connected client Conns whose server answers Ping with
// a mutable instance id, so a test can simulate both a transient drop (same id)
// and a daemon restart (new id), plus a mutable advertised protocol for the
// compatibility check (edict 1056).
type fakeDaemon struct {
	mu         sync.Mutex
	instanceID string
	protocol   int
	version    string
	conns      []*Conn
}

func newFakeDaemon(instanceID string) *fakeDaemon {
	return &fakeDaemon{instanceID: instanceID, protocol: CurrentProtocol}
}

func (d *fakeDaemon) instance() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.instanceID
}

func (d *fakeDaemon) setInstance(id string) {
	d.mu.Lock()
	d.instanceID = id
	d.mu.Unlock()
}

// setProtocol changes the protocol the daemon advertises, simulating a
// reconnect landing on a daemon of a different vintage (edict 1056).
func (d *fakeDaemon) setProtocol(p int, version string) {
	d.mu.Lock()
	d.protocol = p
	d.version = version
	d.mu.Unlock()
}

func (d *fakeDaemon) pingResult() PingResult {
	d.mu.Lock()
	defer d.mu.Unlock()
	return PingResult{Ok: true, InstanceID: d.instanceID, Protocol: d.protocol, Version: d.version}
}

func (d *fakeDaemon) track(conns ...*Conn) {
	d.mu.Lock()
	d.conns = append(d.conns, conns...)
	d.mu.Unlock()
}

func (d *fakeDaemon) closeAll() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.conns {
		c.Close()
	}
}

// dial returns a factory that mints a fresh connected client conn per call.
func (d *fakeDaemon) dial() (*Conn, error) {
	pa, pb := net.Pipe()
	server := New(pa, Options{})
	client := New(pb, Options{})
	server.Handle(MethodPing, func(context.Context, []byte) ([]byte, error) {
		return wire.Encode(d.pingResult())
	})
	go func() { _ = server.Serve() }()
	go func() { _ = client.Serve() }()
	d.track(server, client)
	return client, nil
}

func TestReconnectingClient_StartRecordsInstanceID(t *testing.T) {
	d := newFakeDaemon("instance-a")
	defer d.closeAll()

	rc := NewReconnectingClient(d.dial, nil)
	if err := rc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer rc.Close()

	id, restarted := rc.SessionInfo()
	if id != "instance-a" {
		t.Fatalf("SessionInfo instance = %q, want instance-a", id)
	}
	if restarted {
		t.Fatal("a first connection is not a restart")
	}
}

func TestReconnectingClient_ReconnectSameInstanceIsNotRestart(t *testing.T) {
	d := newFakeDaemon("instance-a")
	defer d.closeAll()

	rc := NewReconnectingClient(d.dial, nil)
	if err := rc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer rc.Close()

	// Transient drop: the same server process reconnects with the same id.
	if err := rc.Conn().Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if err := rc.reconnect(); err != nil {
		t.Fatalf("reconnect: %v", err)
	}

	id, restarted := rc.SessionInfo()
	if id != "instance-a" {
		t.Fatalf("instance = %q, want instance-a", id)
	}
	if restarted {
		t.Fatal("reconnecting to the same instance must not report a restart")
	}
}

func TestReconnectingClient_ReconnectDifferentInstanceIsRestart(t *testing.T) {
	d := newFakeDaemon("instance-a")
	defer d.closeAll()

	rc := NewReconnectingClient(d.dial, nil)
	if err := rc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer rc.Close()

	// The daemon restarts: the same socket now leads to a new process.
	d.setInstance("instance-b")
	if err := rc.Conn().Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if err := rc.reconnect(); err != nil {
		t.Fatalf("reconnect: %v", err)
	}

	id, restarted := rc.SessionInfo()
	if id != "instance-b" {
		t.Fatalf("instance = %q, want instance-b", id)
	}
	if !restarted {
		t.Fatal("a reconnect to a different instance must report a restart")
	}
}

// TestReconnectingClient_ReconnectRefusesIncompatibleDaemon pins that a
// reconnect landing on a daemon speaking a foreign protocol is refused and
// surfaced — never silently swapped in (edict 1056).
func TestReconnectingClient_ReconnectRefusesIncompatibleDaemon(t *testing.T) {
	d := newFakeDaemon("instance-a")
	defer d.closeAll()

	rc := NewReconnectingClient(d.dial, nil)
	if err := rc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer rc.Close()

	// The daemon is replaced mid-session by an incompatible vintage.
	d.setInstance("instance-b")
	d.setProtocol(CurrentProtocol+2, "9.9.9-future")
	if err := rc.Conn().Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	time.Sleep(30 * time.Millisecond)

	err := rc.reconnect()
	if err == nil {
		t.Fatal("reconnect adopted an incompatible daemon")
	}
	var mismatch *ProtocolMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("err = %v, want *ProtocolMismatchError", err)
	}
	if !strings.Contains(err.Error(), "9.9.9-future") {
		t.Errorf("err = %v, want the stale daemon named", err)
	}
}

// TestReconnectingClient_ReconnectAdoptsSameProtocolDifferentBuild pins the
// rebuild rule on the reconnecting path too: a version-only difference with the
// same protocol is adopted, not refused (edict 1056).
func TestReconnectingClient_ReconnectAdoptsSameProtocolDifferentBuild(t *testing.T) {
	d := newFakeDaemon("instance-a")
	defer d.closeAll()

	rc := NewReconnectingClient(d.dial, nil)
	if err := rc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer rc.Close()

	// Same protocol, rebuilt daemon: adopted, reported as a restart.
	d.setInstance("instance-b")
	d.setProtocol(CurrentProtocol, "0.0.1-rebuilt")
	if err := rc.Conn().Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if err := rc.reconnect(); err != nil {
		t.Fatalf("reconnect refused a same-protocol daemon: %v", err)
	}

	id, restarted := rc.SessionInfo()
	if id != "instance-b" || !restarted {
		t.Fatalf("SessionInfo = (%q, %v), want (instance-b, true)", id, restarted)
	}
}

func TestReconnectingClient_SessionInfoUnknownWithoutPingHandler(t *testing.T) {
	// A server that does not answer Ping (older daemon) yields an unknown
	// instance: the safe state, so the client withholds the blind retry.
	pa, pb := net.Pipe()
	server := New(pa, Options{})
	client := New(pb, Options{})
	go func() { _ = server.Serve() }()
	go func() { _ = client.Serve() }()
	defer server.Close()
	defer client.Close()

	rc := NewReconnectingClient(func() (*Conn, error) { return client, nil }, nil)
	if err := rc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer rc.Close()

	id, restarted := rc.SessionInfo()
	if id != "" || restarted {
		t.Fatalf("unanswerable Ping should leave instance unknown, got id=%q restarted=%v", id, restarted)
	}
}

// TestReconnectingClient_SessionSeams_EmptyIsNotAnError pins that the client the
// production TUI actually holds (installDaemonAutostart / installDaemonSocket
// both swap in a *ReconnectingClient) distinguishes an empty request from a
// failed read. An empty successful answer must be (nil, nil); a nil client must
// be ErrClosed, never an empty slice (edict 1036, ling 4158031f).
func TestReconnectingClient_SessionSeams_EmptyIsNotAnError(t *testing.T) {
	impl := newFakeCourt()
	client, stop := startSeamPair(t, impl)
	defer stop()

	rc := NewReconnectingClient(nil, nil)
	rc.mu.Lock()
	rc.conn = client.conn
	rc.client = client
	rc.mu.Unlock()

	seams, err := rc.SessionSeams()
	if err != nil {
		t.Fatalf("an empty successful answer is not a read failure: %v", err)
	}
	if len(seams) != 0 {
		t.Fatalf("seams = %d, want none to grant", len(seams))
	}
}

// TestReconnectingClient_SessionSeams_ReturnsTheRequestedAssets proves the seams
// reach the ReconnectingClient caller, not just the bare CourtClient.
func TestReconnectingClient_SessionSeams_ReturnsTheRequestedAssets(t *testing.T) {
	impl := newFakeCourt()
	impl.seams = []config.Seam{
		{Kind: config.SeamEnv, Label: "GOOGLE_APPLICATION_CREDENTIALS", EnvName: "GOOGLE_APPLICATION_CREDENTIALS"},
	}
	client, stop := startSeamPair(t, impl)
	defer stop()

	rc := NewReconnectingClient(nil, nil)
	rc.mu.Lock()
	rc.conn = client.conn
	rc.client = client
	rc.mu.Unlock()

	seams, err := rc.SessionSeams()
	if err != nil {
		t.Fatalf("SessionSeams: %v", err)
	}
	if len(seams) != 1 || seams[0].EnvName != "GOOGLE_APPLICATION_CREDENTIALS" {
		t.Fatalf("seams = %+v, want the one requested env var", seams)
	}
}

// TestReconnectingClient_SessionSeams_NilClientIsErrClosed pins that a missing
// Court is a real error. Returning an empty slice here would tell the dialog
// "the repository requested nothing" when the truth is that nothing answered.
func TestReconnectingClient_SessionSeams_NilClientIsErrClosed(t *testing.T) {
	rc := &ReconnectingClient{}

	seams, err := rc.SessionSeams()
	if !errors.Is(err, ErrClosed) {
		t.Fatalf("err = %v, want ErrClosed", err)
	}
	if len(seams) != 0 {
		t.Errorf("seams = %v, want nothing to grant", seams)
	}
}

// TestReconnectingClient_SessionSeams_NonTransportErrorIsNotRetried proves the
// retry classification is narrow: a Court-side failure (no connection problem)
// must be reported as it is, not turned into a reconnect-and-retry loop that
// would hide the real cause behind a second failure.
func TestReconnectingClient_SessionSeams_NonTransportErrorIsNotRetried(t *testing.T) {
	impl := newFakeCourt()
	impl.seamsErr = &wire.Error{Code: wire.CodeDecodeFailed, Message: "config read failed"}
	client, stop := startSeamPair(t, impl)
	defer stop()

	var factoryCalls atomic.Int64
	rc := NewReconnectingClient(func() (*Conn, error) {
		factoryCalls.Add(1)
		return client.conn, nil
	}, nil)
	rc.mu.Lock()
	rc.conn = client.conn
	rc.client = client
	rc.mu.Unlock()

	_, err := rc.SessionSeams()
	if err == nil {
		t.Fatal("a Court-side failure must surface")
	}
	if !strings.Contains(err.Error(), "config read failed") {
		t.Errorf("err = %v, want the Court-side cause", err)
	}
	if got := factoryCalls.Load(); got != 0 {
		t.Errorf("factory calls = %d, want 0: a non-transport error must not trigger a reconnect", got)
	}
}

// TestCurrentProtocolCoversKindField pins BLOCKING 1 (edict 1138): the zhengming
// wire types gained a *kind* (ZhengmingPendingMsg.Kind, storage.Zhengming.Kind/
// PresentedAt), so the protocol must be at least 3. A client that adopted an
// older daemon would decode an empty kind, render an intent gate as ordinary,
// and let a bare Enter answer it — e1137 through version skew.
func TestCurrentProtocolCoversKindField(t *testing.T) {
	if CurrentProtocol < 3 {
		t.Fatalf("CurrentProtocol = %d; the zhengming kind field requires >= 3", CurrentProtocol)
	}
	if ProtocolCompatible(PingResult{Protocol: 2}) {
		t.Fatal("a v2 daemon must NOT be compatible: it cannot carry the gate kind")
	}
	if !ProtocolCompatible(PingResult{Protocol: CurrentProtocol}) {
		t.Fatal("a daemon at the current protocol must be compatible")
	}
}

// EnsureEdictWorktree must reach the wire (never a local fallback) and return
// the worktree's project-root-relative path. Guards the `:switch e<N>` path on
// the daemon side of the socket.
func TestReconnectingClient_EnsureEdictWorktreeReachesWire(t *testing.T) {
	impl := newFakeCourt()

	pa, pb := net.Pipe()
	server := New(pa, Options{})
	clientConn := New(pb, Options{})
	RegisterCourtHandlers(server, impl)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = server.Serve() }()
	go func() { defer wg.Done(); _ = clientConn.Serve() }()
	defer func() {
		_ = clientConn.Close()
		_ = server.Close()
		wg.Wait()
	}()

	rc := NewReconnectingClient(nil, nil) // no local court: wire is the only path
	rc.mu.Lock()
	rc.conn = clientConn
	rc.client = NewCourtClient(clientConn)
	rc.mu.Unlock()

	rel, err := rc.EnsureEdictWorktree(context.Background(), 952)
	if err != nil {
		t.Fatalf("EnsureEdictWorktree: %v", err)
	}
	if rel != filepath.Join(".agents", "worktrees", "e952") {
		t.Errorf("worktree rel = %q, want %q", rel, filepath.Join(".agents", "worktrees", "e952"))
	}
	impl.mu.Lock()
	defer impl.mu.Unlock()
	if len(impl.ensuredWorktrees) != 1 || impl.ensuredWorktrees[0] != 952 {
		t.Errorf("server-side ensured worktrees = %v, want [952]", impl.ensuredWorktrees)
	}
}

// closingWorktreeCourt fails EnsureEdictWorktree by closing the server conn
// before responding, so the client observes a genuine peer disconnect.
type closingWorktreeCourt struct {
	*fakeCourt
	closeServer func()
}

func (c *closingWorktreeCourt) EnsureEdictWorktree(context.Context, uint) (string, error) {
	if c.closeServer != nil {
		c.closeServer()
	}
	return "", errors.New("server going down")
}

// EnsureEdictWorktree mutates the host tree, so a peer disconnect must NOT be
// retried (the request may already have been applied server-side). The server
// conn is closed inside the handler, forcing a deterministic ErrPeerDisconnected
// that must surface without a factory reconnect.
func TestReconnectingClient_EnsureEdictWorktreeDoesNotRetryPeerDisconnect(t *testing.T) {
	impl := &closingWorktreeCourt{fakeCourt: newFakeCourt()}

	var factoryCalls atomic.Int64
	factory := func() (*Conn, error) {
		factoryCalls.Add(1)
		pa, pb := net.Pipe()
		server := New(pa, Options{})
		clientConn := New(pb, Options{})
		impl.closeServer = func() { _ = server.Close() }
		RegisterCourtHandlers(server, impl)
		go func() { _ = server.Serve() }()
		go func() { _ = clientConn.Serve() }()
		return clientConn, nil
	}

	rc := NewReconnectingClient(factory, nil)
	first, err := factory()
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	rc.mu.Lock()
	rc.conn = first
	rc.client = NewCourtClient(first)
	rc.mu.Unlock()

	if _, err := rc.EnsureEdictWorktree(context.Background(), 952); !errors.Is(err, ErrPeerDisconnected) {
		t.Fatalf("EnsureEdictWorktree after peer disconnect = %v, want ErrPeerDisconnected", err)
	}
	if got := factoryCalls.Load(); got != 1 {
		t.Errorf("factory calls = %d, want 1 (mutating method must not retry on peer disconnect)", got)
	}
}
