package archive_test

import (
	"context"
	"testing"

	"github.com/afittestide/asimi/archive"
	archivev1 "github.com/afittestide/asimi/archive/v1"
	"github.com/afittestide/asimi/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
	assert.Equal(t, "approve intent?", lower(z.GetQuestions()[0].GetText()))
	assert.Equal(t, "intent_approval", z.GetKind())
	assert.Equal(t, []string{"Approve intent", "Reject"}, z.GetQuestions()[0].GetOptions())
}

func lower(s string) string {
	out := []rune(s)
	for i, r := range out {
		if r >= 'A' && r <= 'Z' {
			out[i] = r + ('a' - 'A')
		}
	}
	return string(out)
}

func TestDisposeZhengmingRejectsNonTerminalStatus(t *testing.T) {
	client, _ := newTestArchive(t)

	_, err := client.DisposeZhengming(context.Background(), &archivev1.DisposeZhengmingRequest{
		RequestId: "zm-1", Status: "answered", Reason: "nope",
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}
