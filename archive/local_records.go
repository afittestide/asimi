package archive

import (
	"context"
	"fmt"

	archivev1 "github.com/afittestide/asimi/archive/v1"
	"github.com/afittestide/asimi/storage"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Sessions, workflows and history live on storage's raw-SQLite half. The
// retention knobs (max sessions, max age, max entries) travel with each
// request: a remote archive cannot read the caller's config, so the limits are
// part of the call rather than hidden state behind it.

func (c *LocalArchiveClient) sessions() *storage.SessionStore {
	return storage.NewSessionStore(c.db, nil)
}

func (c *LocalArchiveClient) SaveSession(ctx context.Context, in *archivev1.SaveSessionRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	session := SessionFromWire(in.GetSession())
	if err := c.sessions().SaveSession(&session, in.GetHost(), in.GetOrg(), in.GetProject(), in.GetBranch()); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) LoadSession(ctx context.Context, in *archivev1.LoadSessionRequest, opts ...grpc.CallOption) (*archivev1.LoadSessionResponse, error) {
	session, host, org, project, branch, err := c.sessions().LoadSession(in.GetSessionId())
	if err != nil {
		return nil, mapStorageError(err, "session")
	}
	return &archivev1.LoadSessionResponse{
		Session: SessionToWire(*session),
		Host:    host,
		Org:     org,
		Project: project,
		Branch:  branch,
	}, nil
}

func (c *LocalArchiveClient) ListSessions(ctx context.Context, in *archivev1.ListSessionsRequest, opts ...grpc.CallOption) (*archivev1.ListSessionsResponse, error) {
	sessions, err := c.sessions().ListSessions(in.GetHost(), in.GetOrg(), in.GetProject(), in.GetBranch(), in.GetTabType(), int(in.GetLimit()))
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.ListSessionsResponse{Sessions: SessionsToWire(sessions)}, nil
}

func (c *LocalArchiveClient) ListAllSessions(ctx context.Context, in *archivev1.ListAllSessionsRequest, opts ...grpc.CallOption) (*archivev1.ListAllSessionsResponse, error) {
	sessions, err := c.sessions().ListAllSessions(int(in.GetLimit()), in.GetHost(), in.GetOrg(), in.GetProject())
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.ListAllSessionsResponse{Sessions: SessionsToWire(sessions)}, nil
}

func (c *LocalArchiveClient) DeleteSession(ctx context.Context, in *archivev1.DeleteSessionRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.sessions().DeleteSession(in.GetSessionId()); err != nil {
		return nil, mapStorageError(err, "session")
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) CleanupOldSessions(ctx context.Context, in *archivev1.CleanupOldSessionsRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	// A cleanup with no limit would delete nothing and report success. Refuse
	// it so a caller cannot mistake a no-op for a completed sweep.
	if in.GetMaxSessions() <= 0 && in.GetMaxAgeDays() <= 0 {
		return nil, invalidArgument(fmt.Errorf("cleanup requires max_sessions or max_age_days"))
	}
	store := storage.NewSessionStore(c.db, &storage.SessionConfig{
		MaxSessions: int(in.GetMaxSessions()),
		MaxAgeDays:  int(in.GetMaxAgeDays()),
	})
	if err := store.CleanupOldSessions(in.GetBranchId()); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) CleanupProjectSessions(ctx context.Context, in *archivev1.CleanupProjectSessionsRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if in.GetMaxSessions() <= 0 && in.GetMaxAgeDays() <= 0 {
		return nil, invalidArgument(fmt.Errorf("cleanup requires max_sessions or max_age_days"))
	}
	store := storage.NewSessionStore(c.db, &storage.SessionConfig{
		MaxSessions: int(in.GetMaxSessions()),
		MaxAgeDays:  int(in.GetMaxAgeDays()),
	})
	if err := store.CleanupProjectSessions(in.GetHost(), in.GetOrg(), in.GetProject()); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) SearchMessages(ctx context.Context, in *archivev1.SearchMessagesRequest, opts ...grpc.CallOption) (*archivev1.SearchMessagesResponse, error) {
	results, err := c.sessions().SearchMessages(in.GetPattern(), int(in.GetLimit()), in.GetHost(), in.GetOrg(), in.GetProject())
	if err != nil {
		return nil, invalidArgument(err)
	}
	out := make([]*archivev1.SearchResult, len(results))
	for i, r := range results {
		out[i] = &archivev1.SearchResult{
			SessionId:   r.SessionID,
			Sequence:    int32(r.Sequence),
			Role:        r.Role,
			Snippet:     r.Snippet,
			FirstPrompt: r.FirstPrompt,
			WorkingDir:  r.WorkingDir,
			Host:        r.Host,
			Org:         r.Org,
			Project:     r.Project,
			Branch:      r.Branch,
		}
	}
	return &archivev1.SearchMessagesResponse{Results: out}, nil
}

func SessionsToWire(sessions []storage.SessionData) []*archivev1.Session {
	out := make([]*archivev1.Session, len(sessions))
	for i, s := range sessions {
		out[i] = SessionToWire(s)
	}
	return out
}

// --- workflows --------------------------------------------------------------

func (c *LocalArchiveClient) workflows() *storage.WorkflowStore {
	return storage.NewWorkflowStore(c.db)
}

func (c *LocalArchiveClient) SaveWorkflow(ctx context.Context, in *archivev1.SaveWorkflowRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	workflow := WorkflowFromWire(in.GetWorkflow())
	if err := c.workflows().SaveWorkflow(&workflow, in.GetHost(), in.GetOrg(), in.GetProject(), in.GetBranch()); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) SaveWorkflowStep(ctx context.Context, in *archivev1.SaveWorkflowStepRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	step := WorkflowStepFromWire(in.GetStep())
	if err := c.workflows().SaveWorkflowStep(&step); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) LoadWorkflow(ctx context.Context, in *archivev1.LoadWorkflowRequest, opts ...grpc.CallOption) (*archivev1.LoadWorkflowResponse, error) {
	workflow, err := c.workflows().LoadWorkflow(in.GetWorkflowId())
	if err != nil {
		return nil, internal(err)
	}
	resp := &archivev1.LoadWorkflowResponse{}
	if workflow != nil {
		resp.Workflow = WorkflowToWire(*workflow)
	}
	return resp, nil
}

func (c *LocalArchiveClient) LoadWorkflowSteps(ctx context.Context, in *archivev1.LoadWorkflowStepsRequest, opts ...grpc.CallOption) (*archivev1.LoadWorkflowStepsResponse, error) {
	steps, err := c.workflows().LoadWorkflowSteps(in.GetWorkflowId())
	if err != nil {
		return nil, internal(err)
	}
	out := make([]*archivev1.WorkflowStep, len(steps))
	for i, s := range steps {
		out[i] = WorkflowStepToWire(s)
	}
	return &archivev1.LoadWorkflowStepsResponse{Steps: out}, nil
}

func (c *LocalArchiveClient) ListWorkflows(ctx context.Context, in *archivev1.ListWorkflowsRequest, opts ...grpc.CallOption) (*archivev1.ListWorkflowsResponse, error) {
	workflows, err := c.workflows().ListWorkflows(in.GetHost(), in.GetOrg(), in.GetProject(), in.GetBranch(), int(in.GetLimit()))
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.ListWorkflowsResponse{Workflows: WorkflowsToWire(workflows)}, nil
}

func (c *LocalArchiveClient) ListActiveWorkflows(ctx context.Context, in *archivev1.ListActiveWorkflowsRequest, opts ...grpc.CallOption) (*archivev1.ListActiveWorkflowsResponse, error) {
	workflows, err := c.workflows().ListActiveWorkflows(in.GetHost(), in.GetOrg(), in.GetProject(), in.GetBranch())
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.ListActiveWorkflowsResponse{Workflows: WorkflowsToWire(workflows)}, nil
}

func (c *LocalArchiveClient) DeleteWorkflow(ctx context.Context, in *archivev1.DeleteWorkflowRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.workflows().DeleteWorkflow(in.GetWorkflowId()); err != nil {
		return nil, mapStorageError(err, "workflow")
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) UpdateWorkflowState(ctx context.Context, in *archivev1.UpdateWorkflowStateRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.workflows().UpdateWorkflowState(in.GetWorkflowId(), storage.WorkflowState(in.GetState())); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) UpdateWorkflowCurrentStep(ctx context.Context, in *archivev1.UpdateWorkflowCurrentStepRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.workflows().UpdateWorkflowCurrentStep(in.GetWorkflowId(), int(in.GetCurrentStep())); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) UpdateWorkflowData(ctx context.Context, in *archivev1.UpdateWorkflowDataRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.workflows().UpdateWorkflowData(in.GetWorkflowId(), in.GetData()); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) IncrementStepRetryCount(ctx context.Context, in *archivev1.IncrementStepRetryCountRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.workflows().IncrementStepRetryCount(in.GetWorkflowId(), int(in.GetStepIndex())); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func WorkflowsToWire(workflows []storage.WorkflowData) []*archivev1.Workflow {
	out := make([]*archivev1.Workflow, len(workflows))
	for i, w := range workflows {
		out[i] = WorkflowToWire(w)
	}
	return out
}

// --- history ----------------------------------------------------------------

func (c *LocalArchiveClient) AppendPrompt(ctx context.Context, in *archivev1.AppendPromptRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	store := storage.NewHistoryStore(c.db, &storage.HistoryConfig{MaxSessions: int(in.GetMaxEntries())})
	if err := store.AppendPrompt(in.GetHost(), in.GetOrg(), in.GetProject(), in.GetBranch(), in.GetPrompt()); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) AppendCommand(ctx context.Context, in *archivev1.AppendCommandRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	store := storage.NewHistoryStore(c.db, &storage.HistoryConfig{MaxSessions: int(in.GetMaxEntries())})
	if err := store.AppendCommand(in.GetHost(), in.GetOrg(), in.GetProject(), in.GetBranch(), in.GetCommand()); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) LoadPromptHistory(ctx context.Context, in *archivev1.LoadPromptHistoryRequest, opts ...grpc.CallOption) (*archivev1.LoadPromptHistoryResponse, error) {
	entries, err := storage.NewHistoryStore(c.db, nil).LoadPromptHistory(in.GetHost(), in.GetOrg(), in.GetProject(), in.GetBranch(), int(in.GetLimit()))
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.LoadPromptHistoryResponse{Entries: HistoryEntriesToWire(entries)}, nil
}

func (c *LocalArchiveClient) LoadCommandHistory(ctx context.Context, in *archivev1.LoadCommandHistoryRequest, opts ...grpc.CallOption) (*archivev1.LoadCommandHistoryResponse, error) {
	entries, err := storage.NewHistoryStore(c.db, nil).LoadCommandHistory(in.GetHost(), in.GetOrg(), in.GetProject(), in.GetBranch(), int(in.GetLimit()))
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.LoadCommandHistoryResponse{Entries: HistoryEntriesToWire(entries)}, nil
}

func (c *LocalArchiveClient) ClearPromptHistory(ctx context.Context, in *archivev1.ClearPromptHistoryRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := storage.NewHistoryStore(c.db, nil).ClearPromptHistory(in.GetHost(), in.GetOrg(), in.GetProject(), in.GetBranch()); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) ClearCommandHistory(ctx context.Context, in *archivev1.ClearCommandHistoryRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := storage.NewHistoryStore(c.db, nil).ClearCommandHistory(in.GetHost(), in.GetOrg(), in.GetProject(), in.GetBranch()); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) CleanupOldHistory(ctx context.Context, in *archivev1.CleanupOldHistoryRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if in.GetMaxAgeDays() <= 0 {
		return nil, invalidArgument(fmt.Errorf("cleanup requires max_age_days"))
	}
	store := storage.NewHistoryStore(c.db, &storage.HistoryConfig{MaxAgeDays: int(in.GetMaxAgeDays())})
	if err := store.CleanupOldHistory(in.GetHost(), in.GetOrg(), in.GetProject(), in.GetBranch()); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func HistoryEntriesToWire(entries []storage.HistoryEntry) []*archivev1.HistoryEntry {
	out := make([]*archivev1.HistoryEntry, len(entries))
	for i, e := range entries {
		out[i] = HistoryToWire(e)
	}
	return out
}
