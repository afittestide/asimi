package court

import (
	"context"
	"log/slog"
	"testing"

	"github.com/afittestide/asimi/archive"
	archivev1 "github.com/afittestide/asimi/archive/v1"
	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// recordingArchive embeds the generated client interface so a test need only
// implement the read it is watching. Any un-implemented call panics on a nil
// embedded value, which is the loud failure we want.
type recordingArchive struct {
	archive.ArchiveClient
	getZhengming func(ctx context.Context, in *archivev1.GetZhengmingRequest, opts ...grpc.CallOption) (*archivev1.GetZhengmingResponse, error)
}

func (r *recordingArchive) GetZhengming(ctx context.Context, in *archivev1.GetZhengmingRequest, opts ...grpc.CallOption) (*archivev1.GetZhengmingResponse, error) {
	return r.getZhengming(ctx, in, opts...)
}

// TestGetZhengming_RoutesThroughArchiveClient is the pilot-seam test for edict
// 838: the one migrated read must actually go through the Court's
// ArchiveClient, with the Court's scope, and must not fall back to a private
// query.
func TestGetZhengming_RoutesThroughArchiveClient(t *testing.T) {
	db := setupRitualTestDB(t)

	// A row that the fallback path WOULD find. If the archive is consulted, we
	// get the stub's record instead — proving which path answered.
	require.NoError(t, db.AutoMigrate(&storage.Zhengming{}))
	require.NoError(t, db.Create(&storage.Zhengming{
		RequestID: "zm-1", Username: "ruler", Project: "proj",
		Questions: storage.ZhengmingQuestions{{Text: "from the database"}},
	}).Error)

	s := NewCourt(db, &config.CourtConfig{Project: "proj"}, nil, slog.Default())
	s.username = "ruler"
	s.ctx = context.Background()

	var seen *archivev1.GetZhengmingRequest
	s.SetArchiveClient(&recordingArchive{
		getZhengming: func(_ context.Context, in *archivev1.GetZhengmingRequest, _ ...grpc.CallOption) (*archivev1.GetZhengmingResponse, error) {
			seen = in
			return &archivev1.GetZhengmingResponse{
				Zhengming: &archivev1.Zhengming{
					RequestId: in.GetRequestId(),
					Username:  in.GetUsername(),
					Project:   in.GetProject(),
					Questions: []*archivev1.ZhengmingQuestion{{Text: "from the archive"}},
				},
			}, nil
		},
	})

	got, err := s.GetZhengming("zm-1")
	require.NoError(t, err)

	require.NotNil(t, seen, "GetZhengming must consult the archive client")
	assert.Equal(t, "zm-1", seen.GetRequestId())
	assert.Equal(t, "ruler", seen.GetUsername(), "the Court's username scopes the read")
	assert.Equal(t, "proj", seen.GetProject(), "the Court's project scopes the read")

	require.Len(t, got.Questions, 1)
	assert.Equal(t, "from the archive", got.Questions[0].Text, "the answer came from the client, not a private query")
}

// TestGetZhengming_FallsBackWithoutArchiveClient keeps the Court usable before
// Start() constructs the client (and in the many tests that never start it).
func TestGetZhengming_FallsBackWithoutArchiveClient(t *testing.T) {
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Zhengming{}))
	require.NoError(t, db.Create(&storage.Zhengming{
		RequestID: "zm-2", Username: "ruler", Project: "proj",
		Questions: storage.ZhengmingQuestions{{Text: "from the database"}},
	}).Error)

	s := NewCourt(db, &config.CourtConfig{Project: "proj"}, nil, slog.Default())
	s.username = "ruler"

	got, err := s.GetZhengming("zm-2")
	require.NoError(t, err)
	require.Len(t, got.Questions, 1)
	assert.Equal(t, "from the database", got.Questions[0].Text)
}

// TestInitArchive_IsIdempotent pins the restart path: a second init must not
// swap in a fresh client over one already installed.
func TestInitArchive_IsIdempotent(t *testing.T) {
	db := setupRitualTestDB(t)
	require.NoError(t, db.AutoMigrate(&storage.Zhengming{}))

	s := NewCourt(db, &config.CourtConfig{Project: "proj"}, nil, slog.Default())
	s.initArchive()
	require.NotNil(t, s.ArchiveClient(), "Start's init must construct a client over the Court's own handles")
	first := s.ArchiveClient()

	s.initArchive()
	assert.Same(t, first, s.ArchiveClient(), "initArchive must be idempotent")
}
