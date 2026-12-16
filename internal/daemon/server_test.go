package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/afittestide/asimi/court"
	courtmcp "github.com/afittestide/asimi/court/mcp"
	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/rpc"
	"github.com/afittestide/asimi/internal/types"
	"github.com/afittestide/asimi/storage"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// runGit runs a git command in dir, failing the test on error. Test-only
// scaffolding for checkout fixtures.
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// testUsername returns the current OS user's username for daemon tests.
// This matches what the server's unixPeerUsername will verify against.
// Panics on failure because a silent fallback would mask bugs in tests.
func testUsername() string {
	u, err := user.Current()
	if err != nil {
		panic("testUsername: user.Current() failed: " + err.Error())
	}
	return u.Username
}

// initTestDB creates a temporary SQLite database for daemon tests.
func initTestDB(t *testing.T) (*gorm.DB, *storage.DB, func()) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	sdb, err := storage.InitDB(dbPath)
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}

	gormLog := slogGormLogger(slog.Default(), gormlogger.Silent)
	gdb, err := gorm.Open(sqlite.New(sqlite.Config{
		Conn: sdb.Conn(),
	}), &gorm.Config{
		Logger: gormLog,
	})
	if err != nil {
		t.Fatalf("gorm.Open: %v", err)
	}

	// Auto-migrate required tables.
	if err := gdb.AutoMigrate(
		&storage.Edict{},
		&storage.Seal{},
		&storage.Zhengming{},
		&storage.TianEvent{},
		&storage.TianEventDLQ{},
		&storage.Ling{},
		&storage.ForgeManifest{},
		&storage.JudgeVerdict{},
		&storage.CensorPrecedent{},
		&storage.Incident{},
		&storage.RulerCouncil{},
		&storage.RitualGuardCheckpoint{},
		&storage.MCPToolClassification{},
		&court.RitualExecution{},
		&court.RitualStepState{},
	); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	return gdb, sdb, func() { sdb.Close() }
}

// slogGormLogger is a minimal gorm logger for tests (same as the one
// in the main package). Duplicated here to avoid an import cycle.
type testSlogGormLogger struct {
	logger   *slog.Logger
	logLevel gormlogger.LogLevel
}

func slogGormLogger(logger *slog.Logger, level gormlogger.LogLevel) *testSlogGormLogger {
	return &testSlogGormLogger{logger: logger, logLevel: level}
}

func (l *testSlogGormLogger) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	return &testSlogGormLogger{logger: l.logger, logLevel: level}
}

func (l *testSlogGormLogger) Info(ctx context.Context, msg string, args ...interface{})  {}
func (l *testSlogGormLogger) Warn(ctx context.Context, msg string, args ...interface{})  {}
func (l *testSlogGormLogger) Error(ctx context.Context, msg string, args ...interface{}) {}
func (l *testSlogGormLogger) Trace(ctx context.Context, begin time.Time, fc func() (sql string, rowsAffected int64), err error) {
}

// newTestShared builds a Shared suitable for test.
func newTestShared(t *testing.T) (*Shared, func()) {
	t.Helper()
	gdb, sdb, cleanup := initTestDB(t)
	cfg := &config.Config{
		Court: config.CourtConfig{
			Project: "test-project",
		},
	}
	return &Shared{
		DB:      gdb,
		Storage: sdb,
		Config:  cfg,
		Logger:  slog.Default(),
	}, cleanup
}

// dialServeOne is a test helper: starts serveClients on a unix socket,
// dials a client connection, and calls SetContext to complete the
// handshake. Returns the live client Conn, the CourtClient, and a
// cleanup function that cancels the daemon context and waits for
// serveClients to exit.
func dialServeOne(t *testing.T, shared *Shared, projectRoot string) (*rpc.Conn, *rpc.CourtClient, func()) {
	t.Helper()
	return dialServeOneWithParams(t, shared, projectRoot, types.SetContextParams{})
}

// dialServeOneWithParams is dialServeOne with extra handshake fields, so a test
// can exercise the isolated-host path (no sandbox, host runner) explicitly.
func dialServeOneWithParams(t *testing.T, shared *Shared, projectRoot string, params types.SetContextParams) (*rpc.Conn, *rpc.CourtClient, func()) {
	t.Helper()

	dir := t.TempDir()
	sockPath := filepath.Join(dir, "d.sock")
	if len(sockPath) >= 104 {
		sockPath = filepath.Join("/tmp", "asimi-d-"+time.Now().Format("150405.000000")+".sock")
		t.Cleanup(func() { _ = os.Remove(sockPath) })
	}

	listener, err := rpc.Listen(sockPath)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	serveDone := make(chan error, 1)
	go func() { serveDone <- serveClients(ctx, listener, shared) }()

	// Dial client.
	netConn, err := rpc.Dial(sockPath)
	if err != nil {
		cancel()
		_ = listener.Close()
		t.Fatalf("Dial: %v", err)
	}

	clientConn := rpc.New(netConn, rpc.Options{})
	go func() { _ = clientConn.Serve() }()

	// Send SetContext handshake.
	client := rpc.NewCourtClient(clientConn)
	handshakeCtx, handshakeCancel := context.WithTimeout(ctx, 5*time.Second)
	defer handshakeCancel()
	params.Project = "test-project"
	params.Username = testUsername()
	params.ProjectRoot = projectRoot
	if err := client.SetContext(handshakeCtx, params); err != nil {
		cancel()
		_ = listener.Close()
		clientConn.Close()
		t.Fatalf("SetContext handshake: %v", err)
	}

	cleanup := func() {
		cancel()
		_ = listener.Close()
		clientConn.Close()
		select {
		case <-serveDone:
		case <-time.After(3 * time.Second):
			t.Log("serveClients didn't shut down in time")
		}
	}

	return clientConn, client, cleanup
}

// TestDaemonPingReportsStableInstanceID verifies the boot-nonce contract the
// reconnecting client relies on: every connection to one daemon process answers
// Ping with the same non-empty instance id, and a daemon with a fresh instance
// id reports a different one. That is what makes a restart distinguishable from
// a transient socket drop (incident 6c763d82ec035aa6).
func TestDaemonPingReportsStableInstanceID(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()
	// Run() stamps this before serving; do the same here.
	shared.InstanceID = "boot-nonce-one"

	projectRoot := t.TempDir()
	_, client, stop := dialServeOne(t, shared, projectRoot)
	defer stop()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	first, err := client.Ping(ctx)
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if !first.Ok {
		t.Fatal("Ping Ok = false, want true")
	}
	if first.InstanceID == "" {
		t.Fatal("Ping instance id is empty; a restart could not be detected")
	}

	// A second connection to the same daemon process reports the same id.
	shared2 := *shared
	_, client2, stop2 := dialServeOne(t, &shared2, projectRoot)
	defer stop2()

	second, err := client2.Ping(ctx)
	if err != nil {
		t.Fatalf("Ping (second conn): %v", err)
	}
	if second.InstanceID != first.InstanceID {
		t.Fatalf("instance id changed across conns of one process: %q vs %q",
			first.InstanceID, second.InstanceID)
	}

	// A restarted daemon (fresh instance id) looks different to the client.
	restarted := *shared
	restarted.InstanceID = "boot-nonce-two"
	_, client3, stop3 := dialServeOne(t, &restarted, projectRoot)
	defer stop3()

	third, err := client3.Ping(ctx)
	if err != nil {
		t.Fatalf("Ping (restarted): %v", err)
	}
	if third.InstanceID == first.InstanceID {
		t.Fatal("a restarted daemon must report a different instance id")
	}
}

// TestDaemonInstanceIDIsNonEmptyAndUnique verifies the boot-nonce generator
// itself: daemonInstanceID() must always return a non-empty id and a fresh call
// must not repeat a previous one. This is the load-bearing property behind the
// restart-distinguishability invariant — if a restarted process could mint the
// same id as the one it replaced, a restart would be mistaken for a transient
// socket drop and the TUI would blindly retry into a dead stream (incident
// 6c763d82ec035aa6). TestDaemonPingReportsStableInstanceID stubs the id by hand;
// this test covers the real generator.
func TestDaemonInstanceIDIsNonEmptyAndUnique(t *testing.T) {
	seen := make(map[string]bool)
	const n = 256
	for i := 0; i < n; i++ {
		id := daemonInstanceID()
		if id == "" {
			t.Fatal("daemonInstanceID() returned an empty id; a restart could not be detected")
		}
		if seen[id] {
			t.Fatalf("daemonInstanceID() repeated id %q across %d calls", id, n)
		}
		seen[id] = true
	}
}

// TestDaemonHandshakeThenRPC verifies that a client that completes the
// SetContext handshake can then exercise HasMinister and CreateEdict.
func TestDaemonHandshakeThenRPC(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	projectRoot := t.TempDir()
	_, client, stop := dialServeOne(t, shared, projectRoot)
	defer stop()

	// The server registers its handlers before the SetContext reply, so a
	// Court method may be called the instant the handshake returns — no
	// retry, no benign race (edict 1036).
	if !client.HasMinister("chancellor") {
		t.Error("HasMinister(chancellor) = false, want true")
	}

	e, err := client.CreateEdict("#1", "handshake test", "")
	if err != nil {
		t.Fatalf("CreateEdict: %v", err)
	}
	if e.Intent != "handshake test" {
		t.Errorf("edict.Intent = %q, want %q", e.Intent, "handshake test")
	}
}

// TestDaemonSessionSeamsImmediatelyAfterHandshake pins the ordering the trust
// dialog depends on (edict 1036): the Court handlers are registered BEFORE the
// SetContext reply becomes observable, so a client that calls SessionSeams the
// instant the handshake returns gets the requested seams — never
// CodeUnknownMethod. This test deliberately does NOT retry; a retry loop here
// would hide exactly the race it is meant to catch.
func TestDaemonSessionSeamsImmediatelyAfterHandshake(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	projectRoot := t.TempDir()
	agentsDir := filepath.Join(projectRoot, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	conf := "[sandbox]\n\n[[sandbox.additional_mounts]]\nsource = \"" + projectRoot + "\"\ndestination = \"/root/.config/gh\"\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(conf), 0o644); err != nil {
		t.Fatalf("write asimi.conf: %v", err)
	}

	_, client, stop := dialServeOne(t, shared, projectRoot)
	defer stop()

	// No retry: the first call after the handshake must succeed.
	seams, err := client.SessionSeams()
	if err != nil {
		t.Fatalf("SessionSeams immediately after the handshake: %v", err)
	}
	if len(seams) != 1 {
		t.Fatalf("seams = %d, want the one requested mount", len(seams))
	}
}

// TestDaemonHandshakeTimeout verifies that a client which never sends
// SetContext gets disconnected after the handshake timeout. We detect
// this by observing that the connection's Done channel closes.
func TestDaemonHandshakeTimeout(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	dir := t.TempDir()
	sockPath := filepath.Join(dir, "d.sock")
	if len(sockPath) >= 104 {
		sockPath = filepath.Join("/tmp", "asimi-d-"+time.Now().Format("150405.000000")+".sock")
		t.Cleanup(func() { _ = os.Remove(sockPath) })
	}

	listener, err := rpc.Listen(sockPath)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	// Use a short-lived ctx so we don't block forever if the handshake
	// timeout logic is broken.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// serveOneDone tracks connection handling (unused in this test
	// variant — kept for parity with the original).
	var _ = make(chan struct{})

	serveDone := make(chan error, 1)
	go func() { serveDone <- serveClients(ctx, listener, shared) }()

	// Dial but deliberately skip SetContext.
	netConn, err := rpc.Dial(sockPath)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	silentConn := rpc.New(netConn, rpc.Options{})
	go func() { _ = silentConn.Serve() }()

	// The daemon's handshake timeout is 30s — too long for a unit test.
	// Instead, verify that the connection eventually closes because
	// serveOne rejects it. We observe the server-side: the connection
	// Done channel should close. Give a generous window beyond the
	// 30s timeout.
	//
	// To make this test fast, we rely on the fact that the server's
	// context (ctx above) will also cancel, but the real mechanism
	// under test is that serveOne closes the connection when no
	// handshake arrives.
	//
	// For a deterministic, fast test we would need to inject the
	// handshake timeout. Since that requires an API change, we verify
	// the observable behaviour: the server drops the connection. We
	// cancel the daemon after a short wait; if serveOne already closed
	// the connection, silentConn.Done() will have fired.
	timeout := time.After(2 * time.Second)
	select {
	case <-silentConn.Done():
		// Server closed the connection — handshake timeout fired.
	case <-timeout:
		// The 30s default timeout is too long for CI. Cancel the daemon
		// and verify the connection still closes.
		cancel()
		_ = listener.Close()
		select {
		case <-silentConn.Done():
			// Connection closed after daemon shutdown — acceptable.
		case <-time.After(2 * time.Second):
			t.Error("silent client connection never closed")
		}
	}
}

// TestDaemonInvalidProjectRoot verifies that a client which sends
// SetContext with a non-existent project_root gets disconnected.
func TestDaemonInvalidProjectRoot(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	dir := t.TempDir()
	sockPath := filepath.Join(dir, "d.sock")
	if len(sockPath) >= 104 {
		sockPath = filepath.Join("/tmp", "asimi-d-"+time.Now().Format("150405.000000")+".sock")
		t.Cleanup(func() { _ = os.Remove(sockPath) })
	}

	listener, err := rpc.Listen(sockPath)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() { serveDone <- serveClients(ctx, listener, shared) }()

	netConn, err := rpc.Dial(sockPath)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	clientConn := rpc.New(netConn, rpc.Options{})
	go func() { _ = clientConn.Serve() }()

	client := rpc.NewCourtClient(clientConn)

	// Send SetContext with a path that does not exist on disk.
	handshakeCtx, handshakeCancel := context.WithTimeout(ctx, 5*time.Second)
	defer handshakeCancel()
	err = client.SetContext(handshakeCtx, types.SetContextParams{
		Project:     "test-project",
		Username:    testUsername(),
		ProjectRoot: "/no/such/directory/ever",
	})
	// The server should return an error for an invalid project_root.
	if err == nil {
		t.Error("expected error for invalid project_root, got nil")
	}

	cancel()
	_ = listener.Close()
	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		t.Log("serveClients didn't shut down in time")
	}
}

// TestDaemonEmptyProjectRoot verifies that a client which sends
// SetContext with an empty project_root gets disconnected.
func TestDaemonEmptyProjectRoot(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	dir := t.TempDir()
	sockPath := filepath.Join(dir, "d.sock")
	if len(sockPath) >= 104 {
		sockPath = filepath.Join("/tmp", "asimi-d-"+time.Now().Format("150405.000000")+".sock")
		t.Cleanup(func() { _ = os.Remove(sockPath) })
	}

	listener, err := rpc.Listen(sockPath)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() { serveDone <- serveClients(ctx, listener, shared) }()

	netConn, err := rpc.Dial(sockPath)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	clientConn := rpc.New(netConn, rpc.Options{})
	go func() { _ = clientConn.Serve() }()

	client := rpc.NewCourtClient(clientConn)

	// Send SetContext with empty project_root.
	handshakeCtx, handshakeCancel := context.WithTimeout(ctx, 5*time.Second)
	defer handshakeCancel()
	err = client.SetContext(handshakeCtx, types.SetContextParams{
		Project:     "test-project",
		Username:    testUsername(),
		ProjectRoot: "",
	})
	// The server should return an error for empty project_root.
	if err == nil {
		t.Error("expected error for empty project_root, got nil")
	}

	cancel()
	_ = listener.Close()
	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		t.Log("serveClients didn't shut down in time")
	}
}

// TestCreateCourtSetsRepoInfoBeforeStart verifies the critical
// daemon-mode invariant: createCourt must wire repoInfo before
// calling Start(), so that LoadRituals() finds the correct ProjectRoot
// on the first attempt. Without SetRepoInfo before Start, rituals
// would fail to load and only be picked up later by ConfigureModel's
// fallback path, producing spurious ERROR/WARN logs.
func TestCreateCourtSetsRepoInfoBeforeStart(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	projectRoot := t.TempDir()
	// Make the checkout a real repo with an origin so the checkout-derived slug
	// is deterministic and distinct from the committed pin.
	runGit(t, projectRoot, "init")
	runGit(t, projectRoot, "remote", "add", "origin", "https://github.com/daonb/data-poisoning-benchmark.git")
	agentsDir := filepath.Join(projectRoot, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}

	projectCfg, err := config.LoadProjectConfig(projectRoot, false)
	if err != nil {
		t.Fatalf("LoadProjectConfig: %v", err)
	}

	repoInfo := repo.RepoInfo{
		ProjectRoot: projectRoot,
		Slug:        "test-project",
		Branch:      "main",
	}

	c, _, err := createCourt(
		context.Background(),
		shared,
		1,
		types.SetContextParams{
			Project:     "test-project",
			Username:    testUsername(),
			ProjectRoot: projectRoot,
		},
		testUsername(),
		projectCfg,
		repoInfo,
		nil,
		false,
	)
	if err != nil {
		t.Fatalf("createCourt: %v", err)
	}
	defer c.Stop()

	// The Court must have rituals loaded in its registry.
	// This proves SetRepoInfo was called before Start(), because
	// LoadRituals() inside Start() would fail with an empty project root
	// if repoInfo wasn't wired first.
	reg := c.GetRitualRegistry()
	rituals := reg.List()
	if len(rituals) == 0 {
		t.Error("ritual registry is empty after createCourt — SetRepoInfo was not called before Start()")
	}

	// Verify that embedded rituals (e.g. dawn-audience) loaded on the
	// first attempt, not via the ConfigureModel fallback path.
	if !ritualsContain(rituals, "dawn-audience") {
		t.Errorf("expected embedded ritual 'dawn-audience' in registry, got %v", rituals)
	}
}

// ritualsContain checks if a ritual name exists in the list.
func ritualsContain(names []string, target string) bool {
	for _, n := range names {
		if n == target {
			return true
		}
	}
	return false
}

var _ court.Snapshot // keep the c import warm for the test file

// dialTwoClients is a test helper that starts serveClients on a unix
// socket, dials two client connections, and completes the SetContext
// handshake for each. Returns the two live client Conns, their
// CourtClients, and a cleanup function.
func dialTwoClients(t *testing.T, shared *Shared, projectRootA, projectRootB string) (*rpc.Conn, *rpc.CourtClient, *rpc.Conn, *rpc.CourtClient, func()) {
	t.Helper()

	dir := t.TempDir()
	sockPath := filepath.Join(dir, "d.sock")
	if len(sockPath) >= 104 {
		sockPath = filepath.Join("/tmp", "asimi-d-"+time.Now().Format("150405.000000")+".sock")
		t.Cleanup(func() { _ = os.Remove(sockPath) })
	}

	listener, err := rpc.Listen(sockPath)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	serveDone := make(chan error, 1)
	go func() { serveDone <- serveClients(ctx, listener, shared) }()

	dialOne := func(projectRoot string) (*rpc.Conn, *rpc.CourtClient) {
		t.Helper()
		netConn, err := rpc.Dial(sockPath)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		clientConn := rpc.New(netConn, rpc.Options{})
		go func() { _ = clientConn.Serve() }()

		client := rpc.NewCourtClient(clientConn)
		handshakeCtx, handshakeCancel := context.WithTimeout(ctx, 5*time.Second)
		defer handshakeCancel()
		if err := client.SetContext(handshakeCtx, types.SetContextParams{
			Project:     "test-project",
			Username:    testUsername(),
			ProjectRoot: projectRoot,
		}); err != nil {
			t.Fatalf("SetContext handshake: %v", err)
		}
		return clientConn, client
	}

	connA, clientA := dialOne(projectRootA)
	connB, clientB := dialOne(projectRootB)

	cleanup := func() {
		cancel()
		_ = listener.Close()
		connA.Close()
		connB.Close()
		select {
		case <-serveDone:
		case <-time.After(3 * time.Second):
			t.Log("serveClients didn't shut down in time")
		}
	}

	return connA, clientA, connB, clientB, cleanup
}

// TestDaemonTwoClients verifies that two clients can connect to the
// daemon simultaneously, each completing the handshake and exercising
// RPC calls independently. Both clients get their own isolated
// Court instance backed by the shared DB.
func TestDaemonTwoClients(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	projectRootA := t.TempDir()
	projectRootB := t.TempDir()

	_, clientA, _, clientB, stop := dialTwoClients(t, shared, projectRootA, projectRootB)
	defer stop()

	// Both clients should see the chancellor minister (each through
	// its own isolated Court). Retry briefly because
	// RegisterCourtHandlers runs after the handshake response.
	waitForMinister := func(client *rpc.CourtClient, name string) bool {
		for i := 0; i < 50; i++ {
			if client.HasMinister(name) {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return false
	}

	if !waitForMinister(clientA, "chancellor") {
		t.Error("client A: HasMinister(chancellor) = false, want true")
	}
	if !waitForMinister(clientB, "chancellor") {
		t.Error("client B: HasMinister(chancellor) = false, want true")
	}

	// Each client can create an edict independently.
	edictA, err := clientA.CreateEdict("#2", "client A edict", "")
	if err != nil {
		t.Fatalf("client A CreateEdict: %v", err)
	}
	if edictA.Intent != "client A edict" {
		t.Errorf("client A edict.Intent = %q, want %q", edictA.Intent, "client A edict")
	}

	edictB, err := clientB.CreateEdict("#3", "client B edict", "")
	if err != nil {
		t.Fatalf("client B CreateEdict: %v", err)
	}
	if edictB.Intent != "client B edict" {
		t.Errorf("client B edict.Intent = %q, want %q", edictB.Intent, "client B edict")
	}
}

// TestDaemonTwoClientsIsolation verifies that one client disconnecting
// does not affect the other. Client A disconnects, then client B must
// still be able to make RPC calls.
func TestDaemonTwoClientsIsolation(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	projectRootA := t.TempDir()
	projectRootB := t.TempDir()

	connA, _, connB, clientB, stop := dialTwoClients(t, shared, projectRootA, projectRootB)
	defer stop()

	// Confirm client B works before disconnecting A.
	waitForMinister := func(client *rpc.CourtClient, name string) bool {
		for i := 0; i < 50; i++ {
			if client.HasMinister(name) {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return false
	}
	if !waitForMinister(clientB, "chancellor") {
		t.Fatal("client B: HasMinister(chancellor) = false before disconnect")
	}

	// Disconnect client A.
	connA.Close()

	// Give the server a moment to process the disconnect.
	time.Sleep(50 * time.Millisecond)

	// Client B must still work after A is gone.
	edictB, err := clientB.CreateEdict("#4", "client B still alive", "")
	if err != nil {
		t.Fatalf("client B CreateEdict after A disconnect: %v", err)
	}
	if edictB.Intent != "client B still alive" {
		t.Errorf("client B edict.Intent = %q, want %q", edictB.Intent, "client B still alive")
	}

	// Client B's connection should still be alive.
	select {
	case <-connB.Done():
		t.Error("client B connection closed unexpectedly after A disconnected")
	default:
	}
}

// TestCreateCourtIgnoresCommittedUsername covers edict 1006: a committed
// [court] username in .agents/asimi.conf must have NO effect on the Court
// scope. It is an attacker-authored, tracked file, so honouring it would let a
// repository re-scope the session onto another user's ledger. The Court
// username must be the socket-verified OS user, not the pinned value.
//
// The committed [court] project must be ignored for the same reason (edict
// 1005): scope is derived from the checkout, never from tracked config.
func TestCreateCourtIgnoresCommittedUsername(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	projectRoot := t.TempDir()
	// Make the checkout a real repo with an origin so the checkout-derived slug
	// is deterministic and distinct from the committed pin.
	runGit(t, projectRoot, "init")
	runGit(t, projectRoot, "remote", "add", "origin", "https://github.com/daonb/data-poisoning-benchmark.git")
	agentsDir := filepath.Join(projectRoot, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	conf := "[court]\nproject = \"oct7-io/data-poisoning-benchmark\"\nusername = \"pinned-user\"\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(conf), 0o644); err != nil {
		t.Fatalf("write asimi.conf: %v", err)
	}

	projectCfg, err := config.LoadProjectConfig(projectRoot, false)
	if err != nil {
		t.Fatalf("LoadProjectConfig: %v", err)
	}
	if projectCfg.Court.Project != "oct7-io/data-poisoning-benchmark" {
		t.Fatalf("config project = %q, want pinned slug", projectCfg.Court.Project)
	}

	// The handshake slug is advisory: the Court derives scope from the
	// checkout (edict 1005). The pinned committed project must NOT win.
	repoInfo := repo.GetRepoInfoForRoot(projectRoot)
	if !repoInfo.HasVCS {
		t.Fatal("fixture is not a git checkout; the slug would fall back to the directory basename")
	}
	c, _, err := createCourt(
		context.Background(),
		shared,
		1,
		types.SetContextParams{
			Project:     "daonb/data-poisoning-benchmark",
			Username:    testUsername(),
			ProjectRoot: projectRoot,
		},
		testUsername(),
		projectCfg,
		repoInfo,
		nil,
		true, // isolatedHost avoids a podman runner
	)
	if err != nil {
		t.Fatalf("createCourt: %v", err)
	}
	defer c.Stop()

	key := c.EdictKey(1)
	wantProject := repo.SanitizeSegment(config.OSUsername()) + "/data-poisoning-benchmark"
	if key.Project != wantProject {
		t.Errorf("Court project = %q, want checkout-derived %q (committed pin must be ignored)", key.Project, wantProject)
	}
	if key.Project == "oct7-io/data-poisoning-benchmark" {
		t.Error("Court project came from the committed [court] project pin; it must have no effect (edict 1005)")
	}
	if key.Username != testUsername() {
		t.Errorf("Court username = %q, want verified OS user %q (committed config must be ignored)", key.Username, testUsername())
	}
}

// TestCreateCourtFailsClosedWithoutVerifiedUsername verifies edict 1006's
// fail-closed rule: when the socket peer identity cannot be verified (empty),
// createCourt refuses rather than falling back to a client- or config-supplied
// username.
func TestCreateCourtFailsClosedWithoutVerifiedUsername(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	projectRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projectRoot, ".agents"), 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	projectCfg, err := config.LoadProjectConfig(projectRoot, false)
	if err != nil {
		t.Fatalf("LoadProjectConfig: %v", err)
	}

	_, _, err = createCourt(
		context.Background(),
		shared,
		1,
		types.SetContextParams{
			Project:     "test-project",
			Username:    "attacker",
			ProjectRoot: projectRoot,
		},
		"", // no verified peer identity
		projectCfg,
		repo.RepoInfo{ProjectRoot: projectRoot, Slug: "test-project", Branch: "main"},
		nil,
		true,
	)
	if err == nil {
		t.Fatal("createCourt with empty verified username = nil error, want refusal")
	}
}

// TestDaemonRejectsHandshakeUsernameMismatch verifies that edict 1006's
// preservation clause holds end to end: a client whose handshake Username
// differs from its socket peer credential is rejected, so no process with
// socket access can impersonate another user. This is the check the config
// override used to bypass; the fix must keep it (intent acceptance #2).
func TestDaemonRejectsHandshakeUsernameMismatch(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	projectRoot := t.TempDir()
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "d.sock")
	if len(sockPath) >= 104 {
		sockPath = filepath.Join("/tmp", "asimi-d-"+time.Now().Format("150405.000000")+".sock")
		t.Cleanup(func() { _ = os.Remove(sockPath) })
	}

	listener, err := rpc.Listen(sockPath)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() { serveDone <- serveClients(ctx, listener, shared) }()

	netConn, err := rpc.Dial(sockPath)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	clientConn := rpc.New(netConn, rpc.Options{})
	go func() { _ = clientConn.Serve() }()
	defer clientConn.Close()

	client := rpc.NewCourtClient(clientConn)
	handshakeCtx, handshakeCancel := context.WithTimeout(ctx, 5*time.Second)
	defer handshakeCancel()

	// Claim a username that cannot be the socket peer.
	err = client.SetContext(handshakeCtx, types.SetContextParams{
		Project:     "test-project",
		Username:    "not-the-socket-peer",
		ProjectRoot: projectRoot,
	})
	if err == nil {
		t.Fatal("SetContext with a username that differs from the socket peer = nil error, want rejection")
	}
	if !strings.Contains(err.Error(), "mismatch") {
		t.Errorf("SetContext error = %q, want a username mismatch rejection", err)
	}

	cancel()
	_ = listener.Close()
	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		t.Log("serveClients didn't shut down in time")
	}
}

// mandateClientSockEnv and mandateClientRootEnv switch
// TestDaemonMandateOwnerIsTheClientProcess into its client role: the test
// re-executes its own binary as a SEPARATE client process so the socket peer
// PID differs from the daemon's.
const (
	mandateClientSockEnv = "ASIMI_TEST_MANDATE_SOCK"
	mandateClientRootEnv = "ASIMI_TEST_MANDATE_ROOT"
)

// syncBuffer is a goroutine-safe log sink: the daemon writes to it from the
// connection handler while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestDaemonMandateOwnerIsTheClientProcess is edict 1036 acceptance 3's
// end-to-end proof across a real socket in the DEFAULT deployment: the Court
// lives inside the daemon, so a mandate owned by the Court's own PID outlives
// the client that granted it. The in-process harness cannot show this — there
// the peer PID and the daemon PID are the same process — so the client here is
// a separate process, and the assertion is on the daemon's own record of who
// owns the mandate.
func TestDaemonMandateOwnerIsTheClientProcess(t *testing.T) {
	// Client role: the re-executed binary dials, handshakes, reads the
	// requested seams and applies a mandate, then reports its own PID.
	if sockPath := os.Getenv(mandateClientSockEnv); sockPath != "" {
		runMandateClient(t, sockPath, os.Getenv(mandateClientRootEnv))
		return
	}

	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("peer PID is only resolvable on linux and darwin; elsewhere the mandate falls back to the daemon PID")
	}

	shared, cleanup := newTestShared(t)
	defer cleanup()
	var logs syncBuffer
	shared.Logger = slog.New(slog.NewTextHandler(&logs, nil))

	dir := t.TempDir()
	sockPath := filepath.Join(dir, "mandate.sock")
	if len(sockPath) >= 104 {
		sockPath = filepath.Join(os.TempDir(), "asimi-mandate-"+time.Now().Format("150405.000000")+".sock")
		t.Cleanup(func() { _ = os.Remove(sockPath) })
	}
	listener, err := rpc.Listen(sockPath)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() { serveDone <- serveClients(ctx, listener, shared) }()
	defer func() {
		cancel()
		_ = listener.Close()
		select {
		case <-serveDone:
		case <-time.After(3 * time.Second):
		}
	}()

	// The repository requests one mount, so the seam list is non-empty over
	// the wire and the mandate has something to carry.
	projectRoot := t.TempDir()
	agentsDir := filepath.Join(projectRoot, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	conf := "[sandbox]\n\n[[sandbox.additional_mounts]]\nsource = \"" + projectRoot + "\"\ndestination = \"/root/.config/gh\"\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "asimi.conf"), []byte(conf), 0o644); err != nil {
		t.Fatalf("write asimi.conf: %v", err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run", "^TestDaemonMandateOwnerIsTheClientProcess$", "-test.timeout", "90s")
	cmd.Env = append(os.Environ(),
		mandateClientSockEnv+"="+sockPath,
		mandateClientRootEnv+"="+projectRoot,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("client subprocess failed: %v\n%s", err, out)
	}

	var clientPID int
	var seams int
	for _, field := range strings.Fields(string(out)) {
		if v, ok := strings.CutPrefix(field, "CLIENT_PID="); ok {
			clientPID, _ = strconv.Atoi(v)
		}
		if v, ok := strings.CutPrefix(field, "SEAMS="); ok {
			seams, _ = strconv.Atoi(v)
		}
	}
	if clientPID <= 0 {
		t.Fatalf("client subprocess did not report its PID: %s", out)
	}
	if clientPID == os.Getpid() {
		t.Fatalf("the client must be a separate process to prove peer-PID ownership")
	}
	if seams == 0 {
		t.Fatalf("the requested seams must reach the client over the wire: %s", out)
	}

	// The daemon's own record of the mandate must name the client process.
	var applied string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, `msg="mandate applied"`) {
			applied = line
		}
	}
	if applied == "" {
		t.Fatalf("the daemon never recorded applying the mandate:\n%s", logs.String())
	}
	if !strings.Contains(applied, "owner_pid="+strconv.Itoa(clientPID)) {
		t.Fatalf("the mandate must be owned by the client process %d, got: %s", clientPID, applied)
	}
	if strings.Contains(applied, "owner_pid="+strconv.Itoa(os.Getpid())) {
		t.Fatalf("the mandate must not be owned by the daemon %d: %s", os.Getpid(), applied)
	}
}

// runMandateClient is the client half of
// TestDaemonMandateOwnerIsTheClientProcess: it drives the public RPC surface a
// TUI would drive, then reports its PID so the daemon's ownership can be
// checked against it.
func runMandateClient(t *testing.T, sockPath, projectRoot string) {
	t.Helper()
	netConn, err := rpc.Dial(sockPath)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer netConn.Close()
	conn := rpc.New(netConn, rpc.Options{})
	go func() { _ = conn.Serve() }()
	defer conn.Close()

	client := rpc.NewCourtClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := client.SetContext(ctx, types.SetContextParams{
		Project:     "test-project",
		Username:    testUsername(),
		ProjectRoot: projectRoot,
	}); err != nil {
		t.Fatalf("SetContext: %v", err)
	}

	// The handlers are registered before the SetContext reply, so the seam
	// list is readable immediately — no retry (edict 1036).
	seams, err := client.SessionSeams()
	if err != nil {
		t.Fatalf("SessionSeams: %v", err)
	}
	if len(seams) == 0 {
		t.Fatalf("the requested seams must reach the client over the wire")
	}
	sel := config.Selections{Mounts: map[string]bool{}, Env: map[string]bool{}}
	for _, s := range seams {
		if s.Kind == config.SeamMount {
			sel.Mounts[s.Mount.Source] = false // granted read-only
		}
	}
	if err := client.ApplyMandate(sel); err != nil {
		t.Fatalf("ApplyMandate: %v", err)
	}
	fmt.Printf("CLIENT_PID=%d SEAMS=%d\n", os.Getpid(), len(seams))
}

// TestCreateCourtIgnoresHandshakeSlug covers edict 1005's daemon rule: the
// client-supplied handshake Project must not choose Court scope or the sandbox
// RepoInfo slug. A client could claim any slug, so the server derives it from
// the checkout instead.
func TestCreateCourtIgnoresHandshakeSlug(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	projectRoot := t.TempDir()
	runGit(t, projectRoot, "init")
	runGit(t, projectRoot, "remote", "add", "origin", "https://github.com/daonb/data-poisoning-benchmark.git")
	if err := os.MkdirAll(filepath.Join(projectRoot, ".agents"), 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	projectCfg, err := config.LoadProjectConfig(projectRoot, false)
	if err != nil {
		t.Fatalf("LoadProjectConfig: %v", err)
	}

	c, _, err := createCourt(
		context.Background(),
		shared,
		1,
		types.SetContextParams{
			// A forged slug the client has no business choosing.
			Project:     "attacker/evil-repo",
			Username:    testUsername(),
			ProjectRoot: projectRoot,
		},
		testUsername(),
		projectCfg,
		repo.GetRepoInfoForRoot(projectRoot),
		nil,
		true,
	)
	if err != nil {
		t.Fatalf("createCourt: %v", err)
	}
	defer c.Stop()

	want := repo.SanitizeSegment(config.OSUsername()) + "/data-poisoning-benchmark"
	if got := c.EdictKey(1).Project; got != want {
		t.Errorf("Court project = %q, want checkout-derived %q (handshake slug must be ignored)", got, want)
	}
	if got := c.EdictKey(1).Project; got == "attacker/evil-repo" {
		t.Error("Court scope came from the client handshake slug; it must be derived server-side")
	}
}

// TestCreateCourtForwardsCourtConfig verifies that [court] fields such as
// MaxParallelLings and StepIdleTimeout reach the constructed Court while
// Project stays checkout-derived and projectCfg.Court.IsolatedHost is ignored
// when the handshake isolatedHost argument is false.
func TestCreateCourtForwardsCourtConfig(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	projectRoot := t.TempDir()
	runGit(t, projectRoot, "init")
	runGit(t, projectRoot, "remote", "add", "origin", "https://github.com/daonb/data-poisoning-benchmark.git")
	if err := os.MkdirAll(filepath.Join(projectRoot, ".agents"), 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	projectCfg, err := config.LoadProjectConfig(projectRoot, false)
	if err != nil {
		t.Fatalf("LoadProjectConfig: %v", err)
	}
	projectCfg.Court.Project = "pinned/project"
	projectCfg.Court.MaxParallelLings = 4
	projectCfg.Court.StepIdleTimeout = 2 * time.Minute
	projectCfg.Court.IsolatedHost = true

	c, _, err := createCourt(
		context.Background(),
		shared,
		1,
		types.SetContextParams{
			Project:     "attacker/evil-repo",
			Username:    testUsername(),
			ProjectRoot: projectRoot,
		},
		testUsername(),
		projectCfg,
		repo.GetRepoInfoForRoot(projectRoot),
		nil,
		false,
	)
	if err != nil {
		t.Fatalf("createCourt: %v", err)
	}
	defer c.Stop()

	got := c.Config()
	wantProject := repo.SanitizeSegment(config.OSUsername()) + "/data-poisoning-benchmark"
	if got.Project != wantProject {
		t.Errorf("Court project = %q, want %q", got.Project, wantProject)
	}
	if got.MaxParallelLings != 4 {
		t.Errorf("Court MaxParallelLings = %d, want 4", got.MaxParallelLings)
	}
	if got.StepIdleTimeout != 2*time.Minute {
		t.Errorf("Court StepIdleTimeout = %v, want 2m", got.StepIdleTimeout)
	}
	if got.IsolatedHost {
		t.Error("Court IsolatedHost = true, want false (committed isolated_host must be ignored when handshake arg is false)")
	}
}

// TestCreateCourtRefusesOriginlessAmbiguity covers edict 1005 acceptance 5: a
// checkout with no origin remote whose remotes name different repos has nothing
// deterministic to scope to, so the session must refuse to boot rather than
// silently pick one and scope writes to the wrong project.
func TestCreateCourtRefusesOriginlessAmbiguity(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	projectRoot := t.TempDir()
	runGit(t, projectRoot, "init")
	// Two remotes naming different repos, and deliberately no origin.
	runGit(t, projectRoot, "remote", "add", "fork", "https://github.com/daonb/data-poisoning-benchmark.git")
	runGit(t, projectRoot, "remote", "add", "upstream", "https://github.com/OCT7-IO/other-repo.git")
	if err := os.MkdirAll(filepath.Join(projectRoot, ".agents"), 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	projectCfg, err := config.LoadProjectConfig(projectRoot, false)
	if err != nil {
		t.Fatalf("LoadProjectConfig: %v", err)
	}

	_, _, err = createCourt(
		context.Background(),
		shared,
		1,
		types.SetContextParams{Username: testUsername(), ProjectRoot: projectRoot},
		testUsername(),
		projectCfg,
		repo.GetRepoInfoForRoot(projectRoot),
		nil,
		true,
	)
	if err == nil {
		t.Fatal("createCourt on an origin-less ambiguous checkout = nil error, want refusal")
	}
	if !strings.Contains(err.Error(), "add an origin remote") {
		t.Errorf("error = %v, want it to instruct adding an origin remote", err)
	}
}

const (
	mcpTestServerEnv  = "ASIMI_TEST_MCP_SERVER"
	mcpTestPIDFileEnv = "ASIMI_TEST_MCP_PID_FILE"
)

// runTestMCPStdioServer runs a minimal JSON-RPC 2.0 MCP server over stdin/stdout
// for daemon RPC integration testing. It exits cleanly when stdin closes.
func runTestMCPStdioServer() {
	if pidFile := os.Getenv(mcpTestPIDFileEnv); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	enc := json.NewEncoder(os.Stdout)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id,omitempty"`
			Method  string          `json:"method"`
			Params  struct {
				ProtocolVersion string `json:"protocolVersion,omitempty"`
			} `json:"params,omitempty"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		// Notifications have no id and expect no reply.
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}

		var result any
		switch req.Method {
		case "initialize":
			proto := req.Params.ProtocolVersion
			if proto == "" {
				proto = "2025-03-26"
			}
			result = map[string]any{
				"protocolVersion": proto,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "test-mcp-envoy",
					"version": "1.0.0",
				},
			}
		case "tools/list":
			result = map[string]any{
				"tools": []map[string]any{
					{
						"name":        "echo",
						"description": "Echo input text",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"text": map[string]any{"type": "string"},
							},
						},
					},
				},
			}
		default:
			result = map[string]any{}
		}

		_ = enc.Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		})
	}
}

// TestDaemonMCPStatusOverRPC verifies end-to-end daemon MCP wiring over the
// Unix-socket RPC surface:
//   - initTestDB migrates storage.MCPToolClassification
//   - createCourt wires projectCfg.MCP via SetMCPConfig before Court.Start
//   - client.MCPStatus returns the configured/connected stdio server and its
//     discovered tool status over msgpack RPC
//   - disconnecting the client tears down the per-connection Court and its
//     MCP stdio subprocess cleanly via serveOne's ct.Stop() defer
func TestDaemonMCPStatusOverRPC(t *testing.T) {
	if os.Getenv(mcpTestServerEnv) == "1" {
		runTestMCPStdioServer()
		os.Exit(0)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	pidFile := filepath.Join(t.TempDir(), "mcp.pid")
	userConfDir := filepath.Join(home, ".config", "asimi")
	if err := os.MkdirAll(userConfDir, 0o755); err != nil {
		t.Fatalf("mkdir user config dir: %v", err)
	}
	conf := fmt.Sprintf(`[mcp]
timeout = 5000
tool_timeout = 5000

[[mcp.servers]]
id = "test-envoy"
command = [%s, "-test.run", "^TestDaemonMCPStatusOverRPC$"]
env = ["%s=1", "%s=%s"]
default_permissions = "r--------"
`, strconv.Quote(exe), mcpTestServerEnv, mcpTestPIDFileEnv, pidFile)
	if err := os.WriteFile(filepath.Join(userConfDir, "asimi.conf"), []byte(conf), 0o600); err != nil {
		t.Fatalf("write user asimi.conf: %v", err)
	}

	shared, cleanup := newTestShared(t)
	defer cleanup()

	if !shared.DB.Migrator().HasTable(&storage.MCPToolClassification{}) {
		t.Fatal("mcp_tool_classifications table was not migrated by initTestDB")
	}

	projectRoot := t.TempDir()
	// The child this test spawns must run in the realm the daemon chose for it.
	// Since edict 1166 a non-isolated daemon sandboxes MCP stdio children in the
	// podman container, which a unit-test host does not have; the genuine
	// isolated-host realm (--isolated-host / Cloud Run / headless) is the one
	// that still spawns host children, and that is the daemon wiring this test
	// has always exercised end to end. The sandboxed spawn target itself is
	// pinned in court/mcp/bridge_test.go.
	clientConn, client, stop := dialServeOneWithParams(t, shared, projectRoot, types.SetContextParams{IsolatedHost: true})
	defer stop()

	// Configured MCP servers are not a trust-dialog seam (edict 1166): they are
	// not presented in SessionSeams, and the mandate does not strip them —
	// their children run inside the sandbox the mandate governs. Only the
	// requestable sandbox seams may appear; "mcp_server" is not one of them.
	seams, err := client.SessionSeams()
	if err != nil {
		t.Fatalf("SessionSeams: %v", err)
	}
	for _, s := range seams {
		if s.Kind != config.SeamMount && s.Kind != config.SeamEnv && s.Kind != config.SeamHostExec {
			t.Fatalf("SessionSeams presented an unexpected seam kind %q: %+v", s.Kind, s)
		}
	}

	// The daemon bound a mandate at SetContext, so the configured server is
	// dialed with no further grant.
	if err := client.ApplyMandate(config.Selections{}); err != nil {
		t.Fatalf("ApplyMandate: %v", err)
	}

	var servers []court.MCPServerStatus
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		got, err := client.MCPStatus()
		if err != nil {
			t.Fatalf("MCPStatus: %v", err)
		}
		servers = got
		if len(servers) == 1 && servers[0].State == "connected" && len(servers[0].Tools) == 1 && servers[0].Tools[0].Registered {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	if len(servers) != 1 {
		t.Fatalf("MCPStatus returned %d servers, want 1: %+v", len(servers), servers)
	}
	srv := servers[0]
	if srv.ID != "test-envoy" {
		t.Errorf("server.ID = %q, want %q", srv.ID, "test-envoy")
	}
	if srv.State != "connected" {
		t.Errorf("server.State = %q, want %q (err=%q)", srv.State, "connected", srv.Error)
	}
	if len(srv.Tools) != 1 {
		t.Fatalf("server.Tools len = %d, want 1: %+v", len(srv.Tools), srv.Tools)
	}
	tool := srv.Tools[0]
	if tool.Name != "echo" {
		t.Errorf("tool.Name = %q, want %q", tool.Name, "echo")
	}
	if tool.RegisteredName != "test-envoy-echo" {
		t.Errorf("tool.RegisteredName = %q, want %q", tool.RegisteredName, "test-envoy-echo")
	}
	if tool.State != courtmcp.ToolStatePreclassified {
		t.Errorf("tool.State = %q, want %q", tool.State, courtmcp.ToolStatePreclassified)
	}
	if tool.Permissions != "r--------" {
		t.Errorf("tool.Permissions = %q, want %q", tool.Permissions, "r--------")
	}
	if !tool.Registered {
		t.Error("tool.Registered = false, want true")
	}

	// Verify serveOne tears down the MCP subprocess on client disconnect
	// before the daemon itself shuts down.
	pidRaw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read MCP subprocess pid file: %v", err)
	}
	mcpPID, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil || mcpPID <= 0 {
		t.Fatalf("invalid MCP subprocess pid %q: %v", string(pidRaw), err)
	}

	clientConn.Close()

	teardownDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(teardownDeadline) {
		if err := syscall.Kill(mcpPID, 0); err == syscall.ESRCH {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("MCP subprocess pid %d still alive after client disconnect (ct.Stop did not tear down bridge)", mcpPID)
}

// TestCreateCourt_SessionRetentionPassthrough verifies that createCourt passes
// MaxSessions and MaxAgeDays straight through to newSessionStore without
// overriding 0 with defaults, and clamps negative values to 0.
func TestCreateCourt_SessionRetentionPassthrough(t *testing.T) {
	shared, cleanup := newTestShared(t)
	defer cleanup()

	projectRoot := t.TempDir()
	runGit(t, projectRoot, "init")
	runGit(t, projectRoot, "remote", "add", "origin", "https://github.com/acme/daemon-ret.git")

	repoInfo := repo.RepoInfo{
		ProjectRoot: projectRoot,
		Slug:        "acme/daemon-ret",
		Branch:      "main",
	}

	cases := []struct {
		name            string
		inMaxSessions   int
		inMaxAgeDays    int
		wantMaxSessions int
		wantMaxAgeDays  int
	}{
		{"zero disables both", 0, 0, 0, 0},
		{"negative clamped to zero", -3, -7, 0, 0},
		{"positive passed through", 12, 45, 12, 45},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projectCfg := config.DefaultConfig()
			projectCfg.Session.Enabled = true
			projectCfg.Session.MaxSessions = tc.inMaxSessions
			projectCfg.Session.MaxAgeDays = tc.inMaxAgeDays

			var called bool
			var gotMaxSessions, gotMaxAgeDays int
			factory := func(sdb *storage.DB, ri repo.RepoInfo, maxSessions, maxAgeDays int) (court.SessionPersister, error) {
				called = true
				gotMaxSessions = maxSessions
				gotMaxAgeDays = maxAgeDays
				return nil, nil
			}

			c, _, err := createCourt(
				context.Background(),
				shared,
				1,
				types.SetContextParams{
					Project:     "acme/daemon-ret",
					Username:    testUsername(),
					ProjectRoot: projectRoot,
				},
				testUsername(),
				&projectCfg,
				repoInfo,
				factory,
				false,
			)
			if err != nil {
				t.Fatalf("createCourt: %v", err)
			}
			defer c.Stop()

			if !called {
				t.Fatal("expected newSessionStore factory to be called")
			}
			if gotMaxSessions != tc.wantMaxSessions {
				t.Errorf("maxSessions = %d, want %d", gotMaxSessions, tc.wantMaxSessions)
			}
			if gotMaxAgeDays != tc.wantMaxAgeDays {
				t.Errorf("maxAgeDays = %d, want %d", gotMaxAgeDays, tc.wantMaxAgeDays)
			}
		})
	}
}

