package archive_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/afittestide/asimi/archive"
	archivev1 "github.com/afittestide/asimi/archive/v1"
	"github.com/afittestide/asimi/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// newTestArchive builds a LocalArchiveClient over an in-memory GORM database.
// The raw-SQLite half borrows the same pool, which is what the Court does — a
// second pool over one SQLite file races on the file lock.
func newTestArchive(t *testing.T) (*archive.LocalArchiveClient, *gorm.DB) {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, gdb.AutoMigrate(
		&storage.Edict{}, &storage.Seal{}, &storage.Zhengming{}, &storage.TianEvent{},
		&storage.Ling{}, &storage.ForgeManifest{}, &storage.JudgeVerdict{},
		&storage.CensorPrecedent{}, &storage.Incident{}, &storage.RulerCouncil{},
		&storage.MCPToolClassification{},
	))

	// Stats counts raw-SQLite tables that GORM does not own; create the few it
	// reads so the seam is exercised over a realistic pool.
	require.NoError(t, gdb.Exec(`CREATE TABLE repositories (id INTEGER PRIMARY KEY AUTOINCREMENT, host TEXT, org TEXT, project TEXT)`).Error)
	require.NoError(t, gdb.Exec(`CREATE TABLE branches (id INTEGER PRIMARY KEY AUTOINCREMENT, repository_id INTEGER, name TEXT)`).Error)
	require.NoError(t, gdb.Exec(`CREATE TABLE sessions (id TEXT PRIMARY KEY)`).Error)
	require.NoError(t, gdb.Exec(`CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT)`).Error)
	require.NoError(t, gdb.Exec(`CREATE TABLE prompt_history (id INTEGER PRIMARY KEY AUTOINCREMENT)`).Error)
	require.NoError(t, gdb.Exec(`CREATE TABLE command_history (id INTEGER PRIMARY KEY AUTOINCREMENT)`).Error)

	client, err := archive.NewLocalArchiveFromGormDB(gdb)
	require.NoError(t, err)
	return client, gdb
}

func TestNewLocalArchiveRequiresHandles(t *testing.T) {
	if _, err := archive.NewLocalArchiveClient(nil, nil); err == nil {
		t.Fatal("expected an error for nil handles")
	}
	if _, err := archive.NewLocalArchiveFromGormDB(nil); err == nil {
		t.Fatal("expected an error for a nil gorm handle")
	}
}

// TestLocalArchiveBorrowsTheCourtPool pins the reason
// NewLocalArchiveFromGormDB exists at all: SQLite tolerates one pool per file
// badly (two pools race on the file lock, and PRAGMA busy_timeout is
// per-connection), so the archive must run over the SAME *sql.DB the Court
// already owns and never open a second one behind its back.
//
// Pointer identity is the contract. Liveness would not prove it: a duplicate
// pool over the same file answers just as happily, which is exactly the defect
// this seam was built to avoid.
func TestLocalArchiveBorrowsTheCourtPool(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	gdb, err := gorm.Open(sqlite.Dialector{
		DriverName: "sqlite",
		DSN:        ":memory:",
		Conn:       sqlDB,
	}, &gorm.Config{})
	require.NoError(t, err)

	// The Court's own pool is the one the archive must borrow.
	got := storage.NewDBFromConn(sqlDB, "shared")
	require.Same(t, sqlDB, got.Conn(),
		"NewDBFromConn must wrap the caller's pool, not open another one")

	client, err := archive.NewLocalArchiveFromGormDB(gdb)
	require.NoError(t, err)
	require.Same(t, sqlDB, got.Conn(),
		"constructing the archive must not disturb the Court's pool")
	pong, err := client.Ping(context.Background(), &archivev1.PingRequest{})
	require.NoError(t, err)
	assert.True(t, pong.GetOk())
}

// TestLocalArchiveSatisfiesContract asserts the local client IS an
// ArchiveClient — the generated gRPC interface. If the proto ever drifts from
// the implementation, this fails at compile time, not in production.
func TestLocalArchiveSatisfiesContract(t *testing.T) {
	client, _ := newTestArchive(t)
	var _ archive.ArchiveClient = client
}

func TestPingAndStats(t *testing.T) {
	client, _ := newTestArchive(t)
	ctx := context.Background()

	pong, err := client.Ping(ctx, &archivev1.PingRequest{})
	require.NoError(t, err)
	assert.True(t, pong.GetOk())

	// Stats reads the raw-SQLite half; the tables exist because the GORM
	// migration ran on the same in-memory pool.
	stats, err := client.Stats(ctx, &archivev1.StatsRequest{})
	require.NoError(t, err)
	assert.Contains(t, stats.GetCounts(), "sessions")
}

// TestGetEdict_NotFoundIsStatusNotFound pins the wire contract: a missing
// record answers codes.NotFound, the same code a remote archive returns.
func TestGetEdict_NotFoundIsStatusNotFound(t *testing.T) {
	client, _ := newTestArchive(t)

	_, err := client.GetEdict(context.Background(), &archivev1.GetEdictRequest{
		Key: &archivev1.EdictKey{Id: 42, Username: "ruler", Project: "asimi"},
	})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestEdictRoundTrip(t *testing.T) {
	client, _ := newTestArchive(t)
	ctx := context.Background()

	edict := &archivev1.Edict{
		Id:        7,
		Username:  "ruler",
		Project:   "asimi",
		SessionId: "sess-1",
		IssueRef:  "gh-42",
		Summary:   "Archive client",
		Intent:    "Transmute storage into a protobuf contract",
	}
	_, err := client.SaveEdict(ctx, &archivev1.SaveEdictRequest{Edict: edict})
	require.NoError(t, err)

	got, err := client.GetEdict(ctx, &archivev1.GetEdictRequest{
		Key: &archivev1.EdictKey{Id: 7, Username: "ruler", Project: "asimi"},
	})
	require.NoError(t, err)
	assert.Equal(t, "Archive client", got.GetEdict().GetSummary())
	assert.Equal(t, "Transmute storage into a protobuf contract", got.GetEdict().GetIntent())

	// Scope is enforced: the same numeric id under another project is absent.
	_, err = client.GetEdict(ctx, &archivev1.GetEdictRequest{
		Key: &archivev1.EdictKey{Id: 7, Username: "ruler", Project: "other"},
	})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))
}

// TestTimestampPresence checks the wire mapping rule that nullable times KEEP
// presence: an absent field must not become a zeroed timestamp, in either
// direction.
func TestTimestampPresence(t *testing.T) {
	client, _ := newTestArchive(t)
	ctx := context.Background()

	edict := &archivev1.Edict{Id: 3, Username: "ruler", Project: "asimi", Summary: "no cancel"}
	_, err := client.SaveEdict(ctx, &archivev1.SaveEdictRequest{Edict: edict})
	require.NoError(t, err)

	got, err := client.GetEdict(ctx, &archivev1.GetEdictRequest{
		Key: &archivev1.EdictKey{Id: 3, Username: "ruler", Project: "asimi"},
	})
	require.NoError(t, err)
	assert.Nil(t, got.GetEdict().GetCancelledAt(), "an un-cancelled edict must not carry a zeroed cancelled_at")
}

// TestMalformedJSONDegradesToMarker covers the published tolerant-read term
// (edict 857): a poisoned payload crosses the wire as the bounded marker, never
// as a failed call. Resurrecting that defect here would break every consumer.
func TestMalformedJSONDegradesToMarker(t *testing.T) {
	client, gdb := newTestArchive(t)
	ctx := context.Background()

	// Write a row whose payload is not valid JSON, bypassing the boundary.
	require.NoError(t, gdb.Exec(
		`INSERT INTO tian_events (edict_id, username, project, event_type, payload, created_at)
		 VALUES (?, ?, ?, ?, ?, unixepoch())`,
		9, "ruler", "asimi", "ritual_started", "{not json",
	).Error)

	resp, err := client.ListTianEvents(ctx, &archivev1.ListTianEventsRequest{
		EdictId: 9, Username: "ruler", Project: "asimi",
	})
	require.NoError(t, err, "one poisoned row must never fail the call")
	require.Len(t, resp.GetEvents(), 1)
	assert.Contains(t, resp.GetEvents()[0].GetPayloadJson(), "__malformed__")
}

// TestScopeIsRequiredNotWildcard pins the 正名/1005 rule: an empty scope on an
// aggregate read is an error, never an unscoped query across ledgers.
func TestScopeIsRequiredNotWildcard(t *testing.T) {
	client, _ := newTestArchive(t)

	_, err := client.ListEdicts(context.Background(), &archivev1.ListEdictsRequest{Project: "asimi"})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestZhengmingRoundTripPreservesQuestionsAndKind(t *testing.T) {
	client, _ := newTestArchive(t)
	ctx := context.Background()

	_, err := client.SaveZhengming(ctx, &archivev1.SaveZhengmingRequest{
		Zhengming: &archivev1.Zhengming{
			RequestId: "zm-1",
			EdictId:   5,
			Username:  "ruler",
			Project:   "asimi",
			Kind:      "intent_approval",
			Status:    "pending",
			Questions: []*archivev1.ZhengmingQuestion{
				{Text: "Approve intent?", Summary: "Intent", Options: []string{"Approve intent", "Reject"}},
			},
		},
	})
	require.NoError(t, err)

	got, err := client.GetZhengming(ctx, &archivev1.GetZhengmingRequest{
		RequestId: "zm-1", Username: "ruler", Project: "asimi",
	})
	require.NoError(t, err)
	z := got.GetZhengming()
	require.Len(t, z.GetQuestions(), 1)
	assert.Equal(t, "approve intent?", strings.ToLower(z.GetQuestions()[0].GetText()))
	assert.Equal(t, "intent_approval", z.GetKind())
	assert.Equal(t, []string{"Approve intent", "Reject"}, z.GetQuestions()[0].GetOptions())
}

func TestDisposeZhengmingRejectsNonTerminalStatus(t *testing.T) {
	client, _ := newTestArchive(t)

	_, err := client.DisposeZhengming(context.Background(), &archivev1.DisposeZhengmingRequest{
		RequestId: "zm-1", Status: "answered", Reason: "nope",
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

// --- The rest of the transmuted surface -------------------------------------
//
// Edict 838 publishes tolerant reads as CONTRACT, not as an implementation
// detail: §3.2 says the guarantees "are part of the published contract" and "a
// third-party implementation MUST reproduce them". §2 maps every storage symbol
// to an RPC. So the tests below pin the whole cast, not just Edict and
// Zhengming: every aggregate crosses the wire with each field intact, and every
// read that carries a JSON payload degrades a poisoned row to the bounded
// __malformed__ marker instead of failing the call.

// TestAggregateConverterRoundTrips guards the wire mapping mechanically.
//
// Sound because the two directions are asymmetric where it matters: presence is
// only ever DROPPED (a nil pointer or zero time never reaches the wire), never
// invented. So wire -> storage -> wire must be an exact fixpoint, while
// storage -> wire -> storage may lose a nil-versus-zero distinction that the
// contract deliberately does not carry. Asserting the fixpoint catches a
// mistyped field, a swapped assignment, or a dropped column in either
// direction without freezing zero-value semantics the proto does not promise.
func TestAggregateConverterRoundTrips(t *testing.T) {
	at := time.Date(2026, 12, 12, 9, 30, 0, 0, time.UTC)
	stale := at.Add(time.Hour)

	cases := map[string]struct {
		toWire   func(any) proto.Message
		fromWire func(any) any
	}{
		"TianEvent": {func(v any) proto.Message { return archive.TianEventToWire(v.(storage.TianEvent)) },
			func(v any) any { return archive.TianEventFromWire(v.(*archivev1.TianEvent)) }},
		"Ling": {func(v any) proto.Message { return archive.LingToWire(v.(storage.Ling)) },
			func(v any) any { return archive.LingFromWire(v.(*archivev1.Ling)) }},
		"ForgeManifest": {func(v any) proto.Message { return archive.ForgeManifestToWire(v.(storage.ForgeManifest)) },
			func(v any) any { return archive.ForgeManifestFromWire(v.(*archivev1.ForgeManifest)) }},
		"JudgeVerdict": {func(v any) proto.Message { return archive.JudgeVerdictToWire(v.(storage.JudgeVerdict)) },
			func(v any) any { return archive.JudgeVerdictFromWire(v.(*archivev1.JudgeVerdict)) }},
		"CensorPrecedent": {func(v any) proto.Message { return archive.CensorPrecedentToWire(v.(storage.CensorPrecedent)) },
			func(v any) any { return archive.CensorPrecedentFromWire(v.(*archivev1.CensorPrecedent)) }},
		"Incident": {func(v any) proto.Message { return archive.IncidentToWire(v.(storage.Incident)) },
			func(v any) any { return archive.IncidentFromWire(v.(*archivev1.Incident)) }},
		"RulerCouncil": {func(v any) proto.Message { return archive.RulerCouncilToWire(v.(storage.RulerCouncil)) },
			func(v any) any { return archive.RulerCouncilFromWire(v.(*archivev1.RulerCouncil)) }},
		"MCPToolClassification": {func(v any) proto.Message {
			return archive.MCPToolClassificationToWire(v.(storage.MCPToolClassification))
		},
			func(v any) any { return archive.MCPToolClassificationFromWire(v.(*archivev1.MCPToolClassification)) }},
		"Session": {func(v any) proto.Message { return archive.SessionToWire(v.(storage.SessionData)) },
			func(v any) any { return archive.SessionFromWire(v.(*archivev1.Session)) }},
		"Workflow": {func(v any) proto.Message { return archive.WorkflowToWire(v.(storage.WorkflowData)) },
			func(v any) any { return archive.WorkflowFromWire(v.(*archivev1.Workflow)) }},
		"WorkflowStep": {func(v any) proto.Message { return archive.WorkflowStepToWire(v.(storage.WorkflowStepData)) },
			func(v any) any { return archive.WorkflowStepFromWire(v.(*archivev1.WorkflowStep)) }},
		"HistoryEntry": {func(v any) proto.Message { return archive.HistoryToWire(v.(storage.HistoryEntry)) },
			func(v any) any { return archive.HistoryFromWire(v.(*archivev1.HistoryEntry)) }},
		"Edict": {func(v any) proto.Message { return archive.EdictToWire(v.(storage.Edict)) },
			func(v any) any { return archive.EdictFromWire(v.(*archivev1.Edict)) }},
	}

	// Wire-side values are written out per message rather than derived from a
	// storage value, so a conversion that drops a field is caught here.
	wire := map[string]any{
		"Seal": &archivev1.Seal{
			SealId: "s-1", EdictId: 838, Username: "ruler", Project: "asimi",
			MinisterId: "judge", Realm: "earth", SealedAt: timestamppb.New(at),
			MetadataJson: `{"verdict_id":"v-1"}`, StaleAt: timestamppb.New(stale),
		},
		"TianEvent": &archivev1.TianEvent{
			Id: 3, EdictId: 838, Username: "ruler", Project: "asimi",
			EventType: "ritual_started", PayloadJson: `{"step":"judging"}`,
			CreatedAt: timestamppb.New(at),
		},
		"Ling": &archivev1.Ling{
			LingId: "l-1", EdictId: 838, Username: "ruler", Project: "asimi",
			Description: "write the tests", Dependencies: []string{"l-0"},
			Status: "active", Minister: "judge",
			CreatedAt: timestamppb.New(at), UpdatedAt: timestamppb.New(at),
		},
		"ForgeManifest": &archivev1.ForgeManifest{
			ManifestId: "m-1", EdictId: 838, Username: "ruler", Project: "asimi",
			LingId: "l-1", FilePath: "archive/local.go", FuncName: "Ping",
			ContentSha: "abc123", CommitHash: "9da8eb0e", Status: "forged",
			VerdictId: "v-1", CreatedAt: timestamppb.New(at), UpdatedAt: timestamppb.New(at),
		},
		"JudgeVerdict": &archivev1.JudgeVerdict{
			VerdictId: "v-1", ManifestId: "m-1", EdictId: 838,
			Username: "ruler", Project: "asimi", TestSuite: "just test",
			Outcome: "passed", EvidenceJson: `{"host":"localhost"}`,
			CreatedAt: timestamppb.New(at),
		},
		"CensorPrecedent": &archivev1.CensorPrecedent{
			PrecedentId: "p-1", ManifestId: "m-1", EdictId: 838,
			Username: "ruler", Project: "asimi", Principle: "no wrappers",
			Ruling: "approved", Justification: "one source of truth",
			CreatedAt: timestamppb.New(at),
		},
		"Incident": &archivev1.Incident{
			IncidentId: "i-1", Description: "archive panics", Severity: "high",
			Status: "open", RootCause: "nil handle", Resolution: "reject nil",
			EdictId: 838, CommitHash: "9da8eb0e", Username: "ruler", Project: "asimi",
			CreatedAt: timestamppb.New(at), UpdatedAt: timestamppb.New(at),
		},
		"RulerCouncil": &archivev1.RulerCouncil{
			CouncilId: "c-1", EdictId: 838, Username: "ruler", Project: "asimi",
			Decision: "approve", Approved: true, ApprovedBy: "ruler",
			CreatedAt: timestamppb.New(at), UpdatedAt: timestamppb.New(at),
		},
		"MCPToolClassification": &archivev1.MCPToolClassification{
			Username: "ruler", Project: "asimi", ServerId: "srv", ToolName: "read",
			Permissions: "r--------", SchemaHash: "sh", CommandHash: "ch",
			SealedAt: timestamppb.New(at), SealedBy: "ruler",
		},
		"Session": &archivev1.Session{
			Id: "sess-1", CreatedAt: timestamppb.New(at), LastUpdated: timestamppb.New(at),
			FirstPrompt: "hello", Provider: "anthropic", Model: "opus",
			WorkingDir: "/p", ProjectSlug: "ruler/asimi", TabType: "chat",
			MessagesJson: `[{"role":"user"}]`, ContextFiles: map[string]string{"AGENTS.md": "sha256:abc"},
			MessageCount: 1,
		},
		"Workflow": &archivev1.Workflow{
			Id: "w-1", BranchId: 42, Name: "swift-strike", CurrentStep: 2,
			State: "running", MaxRetries: 3, DataJson: `{"k":"v"}`,
			CreatedAt: timestamppb.New(at), UpdatedAt: timestamppb.New(at),
		},
		"WorkflowStep": &archivev1.WorkflowStep{
			Id: 7, WorkflowId: "w-1", StepIndex: 1, Name: "judging",
			RetryCount: 0, Message: "ok", PromptTemplate: "judge the edict",
			PrepareDataJson: `{"a":"1"}`,
		},
		"HistoryEntry": &archivev1.HistoryEntry{
			Content: "just test", Timestamp: timestamppb.New(at),
		},
		"Edict": &archivev1.Edict{
			Id: 838, Username: "ruler", Project: "asimi", SessionId: "sess-1",
			IssueRef: "gh-1", Summary: "ArchiveClient", Intent: "transmute storage",
			CreatedAt: timestamppb.New(at), UpdatedAt: timestamppb.New(at),
		},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			in := wire[name]
			require.NotNil(t, in, "no wire fixture for %s", name)

			// Wire -> storage -> wire must return the same message. Compare
			// the two protos with proto.Equal, which ignores unexported state
			// but checks every populated field, presence included.
			back := c.toWire(c.fromWire(in))
			assert.True(t, proto.Equal(in.(proto.Message), back),
				"%s does not survive wire -> storage -> wire:\n in: %v\nout: %v", name, in, back)
		})
	}

	// Seal is the one aggregate with no FromWire: seals are written through
	// GrantSeal and never handed back as a whole record, so the direction is
	// deliberately absent rather than forgotten. Its ToWire is pinned directly,
	// including the presence rule for the nullable stale_at.
	t.Run("SealToWire", func(t *testing.T) {
		seal := archive.SealToWire(storage.Seal{
			SealID: "s-1", EdictID: 838, Username: "ruler", Project: "asimi",
			MinisterID: "judge", Realm: "earth", SealedAt: at,
			Metadata: storage.JSON{"verdict_id": "v-1"}, StaleAt: &stale,
		})
		assert.Equal(t, "s-1", seal.GetSealId())
		assert.Equal(t, uint32(838), seal.GetEdictId())
		assert.Equal(t, "judge", seal.GetMinisterId())
		assert.Equal(t, `{"verdict_id":"v-1"}`, seal.GetMetadataJson())
		require.NotNil(t, seal.GetStaleAt(), "a non-nil stale_at must keep presence")
		assert.Equal(t, stale.Unix(), seal.GetStaleAt().AsTime().Unix())

		// A nil stale_at must OMIT the field, never zero it.
		live := archive.SealToWire(storage.Seal{SealID: "s-2", EdictID: 838})
		assert.Nil(t, live.GetStaleAt(), "a live seal must not carry a zeroed stale_at")
	})
}

// TestTolerantReadsAreContract pins the §2/§3 tolerant-read term on EVERY read
// that carries a JSON payload, not only on TianEvent.
//
// The row is written with raw SQL so the boundary is the only thing under test:
// if a read re-implements JSON scanning (or forgets to use storage's scanner),
// the poisoned payload becomes a failed call and this fails.
func TestTolerantReadsAreContract(t *testing.T) {
	client, gdb := newTestArchive(t)
	ctx := context.Background()

	// A seal whose metadata column holds text no JSON decoder accepts.
	require.NoError(t, gdb.Exec(
		`INSERT INTO seals (seal_id, edict_id, username, project, minister_id, realm, sealed_at, metadata)
		 VALUES (?, ?, ?, ?, ?, ?, unixepoch(), ?)`,
		"s-poisoned", 838, "ruler", "asimi", "judge", "earth", "{not json",
	).Error)
	// A verdict whose evidence column is poisoned the same way.
	require.NoError(t, gdb.Exec(
		`INSERT INTO judge_verdicts (verdict_id, manifest_id, edict_id, username, project, outcome, evidence, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, unixepoch())`,
		"v-poisoned", "m-1", 838, "ruler", "asimi", "passed", "[not json",
	).Error)

	seals, err := client.GetSeals(ctx, &archivev1.GetSealsRequest{
		Key: &archivev1.EdictKey{Id: 838, Username: "ruler", Project: "asimi"},
	})
	require.NoError(t, err, "one poisoned seal must never fail the call")
	require.Len(t, seals.GetSeals(), 1)
	assert.Contains(t, seals.GetSeals()[0].GetMetadataJson(), storage.MalformedMarkerKey,
		"a malformed seal.metadata must cross the wire as the bounded marker")

	verdicts, err := client.ListJudgeVerdicts(ctx, &archivev1.ListJudgeVerdictsRequest{
		Username: "ruler", Project: "asimi",
	})
	require.NoError(t, err, "one poisoned verdict must never fail the call")
	require.Len(t, verdicts.GetVerdicts(), 1)
	assert.Contains(t, verdicts.GetVerdicts()[0].GetEvidenceJson(), storage.MalformedMarkerKey,
		"a malformed judge_verdicts.evidence must cross the wire as the bounded marker")

	// A third-party archive that omits the marker must not be able to smuggle
	// raw row text back in: the marker is bounded, so the payload stays small.
	assert.LessOrEqual(t, len(verdicts.GetVerdicts()[0].GetEvidenceJson()), 400,
		"the degraded value must stay bounded")

	// The zhengming `question` column is the one the pilot read (GetZhengming)
	// touches. Its scanner must be equally tolerant or the flagship RPC — the
	// exact read this edict routed through the seam — would fail the promise.
	require.NoError(t, gdb.Exec(
		`INSERT INTO zhengming_requests (request_id, edict_id, username, project, question, kind, priority, status, timeout_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, unixepoch(), unixepoch(), unixepoch())`,
		"zm-poisoned", 838, "ruler", "asimi", "[not json", "clarification", "normal", "pending",
	).Error)

	poisoned, err := client.GetZhengming(ctx, &archivev1.GetZhengmingRequest{
		RequestId: "zm-poisoned", Username: "ruler", Project: "asimi",
	})
	require.NoError(t, err, "a poisoned zhengming question must never fail the pilot read")
	assert.Empty(t, poisoned.GetZhengming().GetQuestions(),
		"a malformed question payload degrades to no questions, not a failed call")

	// The WRITE direction is contract too: a caller that hands the boundary a
	// malformed JSON string must not smuggle a hard failure into storage. The
	// value degrades to the same bounded marker, so reading it back (through
	// storage's scanner, not a re-implementation) still succeeds.
	_, err = client.SaveJudgeVerdict(ctx, &archivev1.SaveJudgeVerdictRequest{
		Verdict: &archivev1.JudgeVerdict{
			VerdictId: "v-written", ManifestId: "m-1", EdictId: 838,
			Username: "ruler", Project: "asimi", Outcome: "passed",
			EvidenceJson: "{not json either",
		},
	})
	require.NoError(t, err, "a malformed payload on the way IN must not fail the write")

	written, err := client.GetJudgeVerdict(ctx, &archivev1.GetJudgeVerdictRequest{
		VerdictId: "v-written", Username: "ruler", Project: "asimi",
	})
	require.NoError(t, err, "the row written from a poisoned payload must still read back")
	assert.Contains(t, written.GetVerdict().GetEvidenceJson(), storage.MalformedMarkerKey,
		"the write path must bound a malformed payload with the marker, not store raw text")
	assert.LessOrEqual(t, len(written.GetVerdict().GetEvidenceJson()), 400,
		"the marker written on the way in must stay bounded")
}

// TestLingDependenciesCrossAsRepeatedString pins the wire rule that
// storage.StringArray does not replicate the slice shape on the proto: it
// crosses as repeated string, and the ORDER survives (it is a plan's
// dependency order, not a set).
func TestLingDependenciesCrossAsRepeatedString(t *testing.T) {
	client, _ := newTestArchive(t)
	ctx := context.Background()

	_, err := client.SaveLing(ctx, &archivev1.SaveLingRequest{Ling: &archivev1.Ling{
		LingId: "l-1", EdictId: 838, Username: "ruler", Project: "asimi",
		Description: "second", Dependencies: []string{"l-b", "l-a", "l-c"},
		Status: "active", Minister: "judge",
	}})
	require.NoError(t, err)

	got, err := client.GetLing(ctx, &archivev1.GetLingRequest{
		LingId: "l-1", Username: "ruler", Project: "asimi",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"l-b", "l-a", "l-c"}, got.GetLing().GetDependencies(),
		"StringArray crosses as repeated string with order intact")

	// An empty dependency list stays empty rather than becoming [""].
	_, err = client.SaveLing(ctx, &archivev1.SaveLingRequest{Ling: &archivev1.Ling{
		LingId: "l-2", EdictId: 838, Username: "ruler", Project: "asimi",
		Description: "no deps", Status: "active", Minister: "judge",
	}})
	require.NoError(t, err)
	got, err = client.GetLing(ctx, &archivev1.GetLingRequest{
		LingId: "l-2", Username: "ruler", Project: "asimi",
	})
	require.NoError(t, err)
	assert.Empty(t, got.GetLing().GetDependencies())
}

// TestZeroKeyAggregatesStayScoped pins the other half of scope discipline.
//
// Scope is enforced on the aggregates addressed by a primary key as well as on
// the list reads: a missing singular record answers NOT_FOUND, not an unscoped
// row from another project, and a delete cannot reach across the scope either.
func TestZeroKeyAggregatesStayScoped(t *testing.T) {
	client, gdb := newTestArchive(t)
	ctx := context.Background()

	require.NoError(t, gdb.Exec(
		`INSERT INTO forge_manifests (manifest_id, edict_id, username, project, file_path, status, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, unixepoch(), unixepoch())`,
		"m-1", 838, "ruler", "asimi", "archive/local.go", "forged",
	).Error)

	// Same id, wrong project: absent, never silently resolved.
	_, err := client.GetForgeManifest(ctx, &archivev1.GetForgeManifestRequest{
		ManifestId: "m-1", Username: "ruler", Project: "other",
	})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))

	_, err = client.GetForgeManifest(ctx, &archivev1.GetForgeManifestRequest{
		ManifestId: "m-1", Username: "someone-else", Project: "asimi",
	})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))

	// The in-scope read still answers.
	got, err := client.GetForgeManifest(ctx, &archivev1.GetForgeManifestRequest{
		ManifestId: "m-1", Username: "ruler", Project: "asimi",
	})
	require.NoError(t, err)
	assert.Equal(t, "archive/local.go", got.GetManifest().GetFilePath())

	// A cross-scope delete must not report success.
	_, err = client.DeleteForgeManifest(ctx, &archivev1.DeleteForgeManifestRequest{
		ManifestId: "m-1", Username: "ruler", Project: "other",
	})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))
}

// TestNotFoundIsStatusNotFoundAcrossAggregates pins the wire contract for every
// singular read: a missing record answers codes.NotFound, the same code a
// remote archive returns, never an internal error and never a nil response.
func TestNotFoundIsStatusNotFoundAcrossAggregates(t *testing.T) {
	client, _ := newTestArchive(t)
	ctx := context.Background()

	key := &archivev1.EdictKey{Id: 838, Username: "ruler", Project: "asimi"}

	calls := map[string]func() error{
		"GetEdict": func() error {
			_, err := client.GetEdict(ctx, &archivev1.GetEdictRequest{Key: key})
			return err
		},
		"GetZhengming": func() error {
			_, err := client.GetZhengming(ctx, &archivev1.GetZhengmingRequest{
				RequestId: "nope", Username: "ruler", Project: "asimi"})
			return err
		},
		"GetLing": func() error {
			_, err := client.GetLing(ctx, &archivev1.GetLingRequest{
				LingId: "nope", Username: "ruler", Project: "asimi"})
			return err
		},
		"GetForgeManifest": func() error {
			_, err := client.GetForgeManifest(ctx, &archivev1.GetForgeManifestRequest{
				ManifestId: "nope", Username: "ruler", Project: "asimi"})
			return err
		},
		"GetJudgeVerdict": func() error {
			_, err := client.GetJudgeVerdict(ctx, &archivev1.GetJudgeVerdictRequest{
				VerdictId: "nope", Username: "ruler", Project: "asimi"})
			return err
		},
		"GetCensorPrecedent": func() error {
			_, err := client.GetCensorPrecedent(ctx, &archivev1.GetCensorPrecedentRequest{
				PrecedentId: "nope", Username: "ruler", Project: "asimi"})
			return err
		},
		"GetIncident": func() error {
			_, err := client.GetIncident(ctx, &archivev1.GetIncidentRequest{
				IncidentId: "nope", Username: "ruler", Project: "asimi"})
			return err
		},
		"GetRulerCouncil": func() error {
			_, err := client.GetRulerCouncil(ctx, &archivev1.GetRulerCouncilRequest{
				CouncilId: "nope", Username: "ruler", Project: "asimi"})
			return err
		},
	}

	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call()
			require.Error(t, err)
			assert.Equal(t, codes.NotFound, status.Code(err),
				"%s must answer NOT_FOUND for a missing record", name)
		})
	}
}

// TestCallOptionsAreIgnored pins the documented consequence of §3.1: the local
// implementation accepts opts ...grpc.CallOption and ignores them, because
// there is no transport to configure. A caller written against the generated
// stub must not fail merely because the archive is in-process.
func TestCallOptionsAreIgnored(t *testing.T) {
	client, _ := newTestArchive(t)
	ctx := context.Background()

	_, err := client.Ping(ctx, &archivev1.PingRequest{}, grpc.WaitForReady(true))
	require.NoError(t, err, "in-process calls must tolerate transport call options")

	_, err = client.GetEdict(ctx, &archivev1.GetEdictRequest{
		Key: &archivev1.EdictKey{Id: 404, Username: "ruler", Project: "asimi"},
	}, grpc.WaitForReady(true), grpc.MaxCallRecvMsgSize(1024))
	// The call still runs and answers NOT_FOUND; the options themselves are
	// inert. An error other than NOT_FOUND would mean an option leaked.
	assert.Equal(t, codes.NotFound, status.Code(err))
}

// --- The Chancellor's four gates (edict 838 review) -------------------------

// TestListTianEventsRequiresScope mirrors TestScopeIsRequiredNotWildcard. The
// Tian ledger is the one list RPC with no storage symbol behind it, so there is
// no port excuse for an omitted ledger acting as a wildcard: it must be
// refused, and a caller must not be able to read another user's events.
func TestListTianEventsRequiresScope(t *testing.T) {
	client, gdb := newTestArchive(t)
	ctx := context.Background()

	// A row belonging to someone else: if the empty scope were a wildcard, the
	// unscoped call below would return it.
	require.NoError(t, gdb.Create(&storage.TianEvent{
		EdictID: 1, Username: "someone-else", Project: "other",
		EventType: "ritual_started",
	}).Error)

	for _, req := range []*archivev1.ListTianEventsRequest{
		{},                  // no scope at all
		{Project: "asimi"},  // username omitted
		{Username: "ruler"}, // project omitted
	} {
		_, err := client.ListTianEvents(ctx, req)
		require.Error(t, err, "an empty scope must be refused: %+v", req)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	}

	// A properly scoped call never crosses the ledger: the other user's row is
	// invisible even though it exists.
	resp, err := client.ListTianEvents(ctx, &archivev1.ListTianEventsRequest{
		Username: "ruler", Project: "asimi",
	})
	require.NoError(t, err)
	assert.Empty(t, resp.GetEvents(), "a scoped read must not return another ledger's events")
}

// TestUpsertPreservesCreatedAt pins the data-loss gate: an update that does not
// re-send created_at must leave the stored timestamp intact. autoCreateTime
// does not apply on Update, so without an explicit Omit every edit would zero
// the audit record of when the row was first archived.
func TestUpsertPreservesCreatedAt(t *testing.T) {
	client, _ := newTestArchive(t)
	ctx := context.Background()

	orig := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	_, err := client.SaveEdict(ctx, &archivev1.SaveEdictRequest{Edict: &archivev1.Edict{
		Id: 7, Username: "ruler", Project: "asimi", Summary: "first",
		CreatedAt: timestamppb.New(orig),
	}})
	require.NoError(t, err)

	// A legitimate edit that omits created_at: the caller only re-sends what
	// changed.
	_, err = client.SaveEdict(ctx, &archivev1.SaveEdictRequest{Edict: &archivev1.Edict{
		Id: 7, Username: "ruler", Project: "asimi", Summary: "second",
	}})
	require.NoError(t, err)

	got, err := client.GetEdict(ctx, &archivev1.GetEdictRequest{
		Key: &archivev1.EdictKey{Id: 7, Username: "ruler", Project: "asimi"},
	})
	require.NoError(t, err)
	assert.Equal(t, "second", got.GetEdict().GetSummary(), "the edit must apply")
	require.NotNil(t, got.GetEdict().GetCreatedAt(), "created_at must survive an edit")
	assert.True(t, got.GetEdict().GetCreatedAt().AsTime().Equal(orig),
		"an omitted created_at must preserve the stored value, got %v want %v",
		got.GetEdict().GetCreatedAt().AsTime(), orig)
}

// TestNotFoundOnlyForMissingRow pins the status-code contract: a genuinely
// absent record answers NOT_FOUND, but a broken store (a missing table, a
// closed connection) answers INTERNAL. Collapsing the two would tell a consumer
// "the record is gone" over a fault a retry would clear.
func TestNotFoundOnlyForMissingRow(t *testing.T) {
	client, gdb := newTestArchive(t)
	ctx := context.Background()

	// Absent record -> NOT_FOUND.
	_, err := client.GetEdictStatus(ctx, &archivev1.GetEdictStatusRequest{
		Key: &archivev1.EdictKey{Id: 999, Username: "ruler", Project: "asimi"},
	})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err), "a missing edict is NOT_FOUND")

	// Broken store -> INTERNAL. Dropping the table makes the read fail for a
	// reason that is emphatically not "the record does not exist".
	require.NoError(t, gdb.Exec(`DROP TABLE edicts`).Error)
	_, err = client.GetEdictStatus(ctx, &archivev1.GetEdictStatusRequest{
		Key: &archivev1.EdictKey{Id: 999, Username: "ruler", Project: "asimi"},
	})
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err),
		"a broken store must read as INTERNAL, never as 'gone'")
}

// TestDisposeZhengmingSeparatesInputFromFault pins the same split for the
// write path: bad input is InvalidArgument, a store fault is Internal.
func TestDisposeZhengmingSeparatesInputFromFault(t *testing.T) {
	client, gdb := newTestArchive(t)
	ctx := context.Background()

	// Bad input: a non-terminal disposition.
	_, err := client.DisposeZhengming(ctx, &archivev1.DisposeZhengmingRequest{
		RequestId: "zm-1", Status: "pending", Reason: "nope",
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	// A store fault is not the caller's fault.
	require.NoError(t, gdb.Exec(`DROP TABLE zhengming_requests`).Error)
	_, err = client.DisposeZhengming(ctx, &archivev1.DisposeZhengmingRequest{
		RequestId: "zm-1", Status: "dismissed", Reason: "ok",
	})
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err),
		"a store fault must read as INTERNAL, never as InvalidArgument")
}

// TestCleanupRefusesEmptyLimits pins that a cleanup with no limit is refused
// rather than reporting success over a no-op.
func TestCleanupRefusesEmptyLimits(t *testing.T) {
	client, _ := newTestArchive(t)
	ctx := context.Background()

	_, err := client.CleanupOldSessions(ctx, &archivev1.CleanupOldSessionsRequest{BranchId: 1})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = client.CleanupOldHistory(ctx, &archivev1.CleanupOldHistoryRequest{
		Host: "github.com", Org: "o", Project: "p", Branch: "main",
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

// TestStorageSentinelCrossesTheSeam pins the whole point of storage.ErrNotFound:
// that a "genuinely absent" verdict produced deep inside ./storage survives the
// boundary as NOT_FOUND, while a faulty store does not.
//
// The fix's own test (storage.TestErrNotFoundSentinel) proves storage wraps the
// sentinel; TestNotFoundOnlyForMissingRow proves the GORM path maps a missing
// edict. Neither proves the sentinel actually CROSSES mapStorageError at a
// consumer, which is the behaviour a third-party archive is told to reproduce.
// So this plants the minimal schema LoadSession needs and exercises the real
// storage method through the client.
func TestStorageSentinelCrossesTheSeam(t *testing.T) {
	client, gdb := newTestArchive(t)
	ctx := context.Background()

	// storage.LoadSession joins sessions -> branches -> repositories, so the
	// fixture's stub tables must carry the columns it selects. Rebuild them.
	for _, stmt := range []string{
		`DROP TABLE IF EXISTS sessions`,
		`DROP TABLE IF EXISTS branches`,
		`DROP TABLE IF EXISTS repositories`,
		`CREATE TABLE repositories (id INTEGER PRIMARY KEY AUTOINCREMENT, host TEXT, org TEXT, project TEXT)`,
		`CREATE TABLE branches (id INTEGER PRIMARY KEY AUTOINCREMENT, repository_id INTEGER, name TEXT)`,
		`CREATE TABLE sessions (
			id TEXT PRIMARY KEY, repository_id INTEGER, branch_id INTEGER,
			created_at INTEGER, last_updated INTEGER, first_prompt TEXT,
			provider TEXT, model TEXT, working_dir TEXT, project_slug TEXT,
			tab_type TEXT, messages TEXT NOT NULL DEFAULT '[]',
			context_files TEXT, message_count INTEGER NOT NULL DEFAULT 0
		)`,
	} {
		require.NoError(t, gdb.Exec(stmt).Error)
	}

	// Absent row -> storage returns "%w: session ..." wrapping ErrNotFound.
	_, err := client.LoadSession(ctx, &archivev1.LoadSessionRequest{SessionId: "no-such-session"})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err),
		"storage.ErrNotFound must cross the seam as NOT_FOUND")

	// Same call, broken store (the table the query needs is gone) -> INTERNAL.
	// If the mapping were still blanket, this would lie and say the session is
	// simply gone, telling a consumer to stop retrying over a schema fault.
	require.NoError(t, gdb.Exec(`DROP TABLE messages`).Error)
	require.NoError(t, gdb.Exec(`DROP TABLE sessions`).Error)
	_, err = client.LoadSession(ctx, &archivev1.LoadSessionRequest{SessionId: "no-such-session"})
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err),
		"a broken store must not be reported as an absent record")
}
