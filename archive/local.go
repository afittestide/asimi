package archive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	archivev1 "github.com/afittestide/asimi/archive/v1"
	"github.com/afittestide/asimi/storage"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"gorm.io/gorm"
)

// LocalArchiveClient serves ArchiveClient in-process over today's ./storage
// code. It is not a wrapper around a second interface: it implements the SAME
// generated contract the remote client implements, so a caller cannot tell an
// in-process archive from a wired one.
//
// The generated client methods take opts ...grpc.CallOption; the local
// implementation accepts and IGNORES them. Call options describe a transport
// (deadlines, credentials, callbacks) and there is no transport here.
//
// The dependency is one-way: archive -> storage. storage never learns about
// archive, so ./storage stays importable on its own during migration.
//
// Two halves live behind one client because ./storage developed two: raw
// database/sql for sessions, workflows, history and repositories, and GORM for
// the seal chain and the court schema.
type LocalArchiveClient struct {
	db   *storage.DB // raw-SQLite half: sessions, workflows, history, repos
	gorm *gorm.DB    // GORM half: seal chain, court schema
}

var _ ArchiveClient = (*LocalArchiveClient)(nil)

// NewLocalArchiveClient builds the in-process archive over storage's two
// handles. Both are required: a nil handle is a programming error, reported at
// construction rather than as a later nil dereference.
func NewLocalArchiveClient(db *storage.DB, gormDB *gorm.DB) (*LocalArchiveClient, error) {
	if db == nil {
		return nil, fmt.Errorf("archive: storage database is required")
	}
	if gormDB == nil {
		return nil, fmt.Errorf("archive: gorm database is required")
	}
	return &LocalArchiveClient{db: db, gorm: gormDB}, nil
}

// NewLocalArchiveFromGormDB builds the in-process archive from the handles the
// Court already owns: its gorm.DB and that connection's underlying *sql.DB.
//
// It exists so SQLite is never opened twice for one file — two pools race on
// the file lock, and PRAGMA busy_timeout is per-connection. The raw-SQL half
// borrows the Court's pool; the pool stays the Court's to close.
func NewLocalArchiveFromGormDB(gormDB *gorm.DB) (*LocalArchiveClient, error) {
	if gormDB == nil {
		return nil, fmt.Errorf("archive: gorm database is required")
	}
	sqlDB, err := gormDB.DB()
	if err != nil {
		return nil, fmt.Errorf("archive: get raw connection: %w", err)
	}
	return NewLocalArchiveClient(storage.NewDBFromConn(sqlDB, storage.DBPath(gormDB)), gormDB)
}

// mapStorageError translates a ./storage error into the status code the wire
// contract promises, so an in-process consumer never sees a different shape
// than a remote one.
//
// Only a genuinely missing row becomes NOT_FOUND: storage.ErrNotFound,
// sql.ErrNoRows, or gorm.ErrRecordNotFound. Everything else — a driver failure,
// a missing table, a closed connection — is INTERNAL. Mapping those to
// NOT_FOUND would tell a consumer "the record is gone" and stop it retrying
// over a fault that a retry or a fix would clear.
func mapStorageError(err error, notFoundRecord string) error {
	if err == nil {
		return nil
	}
	if notFoundRecord == "" {
		notFoundRecord = "record"
	}
	if errors.Is(err, storage.ErrNotFound) || errors.Is(err, sql.ErrNoRows) || errors.Is(err, gorm.ErrRecordNotFound) {
		return status.Errorf(codes.NotFound, "%s not found: %v", notFoundRecord, err)
	}
	return status.Error(codes.Internal, err.Error())
}

func invalidArgument(err error) error {
	return status.Error(codes.InvalidArgument, err.Error())
}

func internal(err error) error {
	return status.Error(codes.Internal, err.Error())
}

// notFoundRecord reports a missing record by class and, when known, its id, so
// a caller's message (a TUI toast, a log line) names the record instead of
// echoing driver text.
func notFoundRecord(record, id string) error {
	if id == "" {
		return status.Errorf(codes.NotFound, "%s not found", record)
	}
	return status.Errorf(codes.NotFound, "%s not found: %s", record, id)
}

// isNotFound reports whether a GORM error means "no such row".
func isNotFound(err error) bool {
	return errors.Is(err, gorm.ErrRecordNotFound)
}

// Ping reports that the archive is reachable.
func (c *LocalArchiveClient) Ping(ctx context.Context, in *archivev1.PingRequest, opts ...grpc.CallOption) (*archivev1.PingResponse, error) {
	// The constructor rejects a nil raw handle, so c.db is always set here.
	return &archivev1.PingResponse{Ok: true, Path: c.db.Path()}, nil
}

// Stats counts the raw-SQLite rows.
func (c *LocalArchiveClient) Stats(ctx context.Context, in *archivev1.StatsRequest, opts ...grpc.CallOption) (*archivev1.StatsResponse, error) {
	counts, err := c.db.Stats()
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.StatsResponse{Counts: counts}, nil
}

// --- repositories & branches ------------------------------------------------

func (c *LocalArchiveClient) GetOrCreateRepository(ctx context.Context, in *archivev1.GetOrCreateRepositoryRequest, opts ...grpc.CallOption) (*archivev1.GetOrCreateRepositoryResponse, error) {
	id, err := c.db.GetOrCreateRepository(in.GetHost(), in.GetOrg(), in.GetProject())
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.GetOrCreateRepositoryResponse{Id: id}, nil
}

func (c *LocalArchiveClient) GetOrCreateBranch(ctx context.Context, in *archivev1.GetOrCreateBranchRequest, opts ...grpc.CallOption) (*archivev1.GetOrCreateBranchResponse, error) {
	id, err := c.db.GetOrCreateBranch(in.GetRepositoryId(), in.GetName())
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.GetOrCreateBranchResponse{Id: id}, nil
}

func (c *LocalArchiveClient) GetRepository(ctx context.Context, in *archivev1.GetRepositoryRequest, opts ...grpc.CallOption) (*archivev1.GetRepositoryResponse, error) {
	repo, err := c.db.GetRepository(in.GetHost(), in.GetOrg(), in.GetProject())
	if err != nil {
		return nil, internal(err)
	}
	resp := &archivev1.GetRepositoryResponse{}
	if repo != nil {
		resp.Repository = &archivev1.Repository{Id: repo.ID, Host: repo.Host, Org: repo.Org, Project: repo.Project}
	}
	return resp, nil
}

func (c *LocalArchiveClient) GetBranch(ctx context.Context, in *archivev1.GetBranchRequest, opts ...grpc.CallOption) (*archivev1.GetBranchResponse, error) {
	branch, err := c.db.GetBranch(in.GetRepositoryId(), in.GetName())
	if err != nil {
		return nil, internal(err)
	}
	resp := &archivev1.GetBranchResponse{}
	if branch != nil {
		resp.Branch = &archivev1.Branch{Id: branch.ID, RepositoryId: branch.RepositoryID, Name: branch.Name}
	}
	return resp, nil
}

func (c *LocalArchiveClient) ListRepositories(ctx context.Context, in *archivev1.ListRepositoriesRequest, opts ...grpc.CallOption) (*archivev1.ListRepositoriesResponse, error) {
	repos, err := c.db.ListRepositories()
	if err != nil {
		return nil, internal(err)
	}
	out := make([]*archivev1.Repository, len(repos))
	for i, r := range repos {
		out[i] = &archivev1.Repository{Id: r.ID, Host: r.Host, Org: r.Org, Project: r.Project}
	}
	return &archivev1.ListRepositoriesResponse{Repositories: out}, nil
}

func (c *LocalArchiveClient) ListBranches(ctx context.Context, in *archivev1.ListBranchesRequest, opts ...grpc.CallOption) (*archivev1.ListBranchesResponse, error) {
	branches, err := c.db.ListBranches(in.GetRepositoryId())
	if err != nil {
		return nil, internal(err)
	}
	out := make([]*archivev1.Branch, len(branches))
	for i, b := range branches {
		out[i] = &archivev1.Branch{Id: b.ID, RepositoryId: b.RepositoryID, Name: b.Name}
	}
	return &archivev1.ListBranchesResponse{Branches: out}, nil
}

func (c *LocalArchiveClient) DeleteRepository(ctx context.Context, in *archivev1.DeleteRepositoryRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.db.DeleteRepository(in.GetId()); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) DeleteBranch(ctx context.Context, in *archivev1.DeleteBranchRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.db.DeleteBranch(in.GetId()); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}
