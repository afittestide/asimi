package archive

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	archivev1 "github.com/afittestide/asimi/archive/v1"
	"github.com/afittestide/asimi/storage"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// This file is the wire boundary. It marshals ./storage's loose types into the
// proto's explicit ones and back. Two contract rules are enforced here and must
// not drift:
//
//   - storage.JSON crosses as a string. The boundary marshals; the proto never
//     replicates the map shape.
//   - A malformed JSON value degrades to the bounded __malformed__ marker
//     (edict 857) instead of failing the call. storage.JSON.Scan already owns
//     that behaviour, so the read path re-uses it rather than re-implementing
//     the bound.

// jsonToWire renders a storage.JSON as the wire's JSON string.
func jsonToWire(j storage.JSON) string {
	if j == nil {
		return ""
	}
	raw, err := json.Marshal(j)
	if err != nil {
		slog.Warn("archive: failed to marshal JSON payload", "error", err)
		return `{"` + storage.MalformedMarkerKey + `":""}`
	}
	return string(raw)
}

// jsonFromWire parses the wire's JSON string into a storage.JSON. A malformed
// payload becomes the bounded marker via storage.JSON.Scan, exactly as a
// poisoned row does — one bad value never fails the call.
func jsonFromWire(s string) storage.JSON {
	if s == "" {
		return nil
	}
	var j storage.JSON
	_ = j.Scan(s)
	return j
}

// ts renders a time.Time as a proto timestamp. The zero time is omitted so a
// zero value is never mistaken for an observed instant.
func ts(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

// tsPtr renders a nullable *time.Time. Presence is the semantics: nil comes out
// as an absent field, never a zeroed timestamp (e.g. Seal.stale_at,
// Edict.cancelled_at).
func tsPtr(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return ts(*t)
}

// timeFromWire reads a proto timestamp. An absent field is the zero time.
func timeFromWire(t *timestamppb.Timestamp) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.AsTime()
}

// timePtrFromWire reads a nullable timestamp, preserving presence: an absent
// field is nil, not the zero time.
func timePtrFromWire(t *timestamppb.Timestamp) *time.Time {
	if t == nil {
		return nil
	}
	tm := t.AsTime()
	return &tm
}

// EdictKeyToWire and EdictKeyFromWire carry the composite key. The API uses
// uint32 on the wire because every edict id fits it, including the
// unattributable marker (storage.EdictIDUnattributable is math.MaxUint32).
func EdictKeyToWire(k storage.EdictKey) *archivev1.EdictKey {
	return &archivev1.EdictKey{Id: uint32(k.ID), Username: k.Username, Project: k.Project}
}

func EdictKeyFromWire(k *archivev1.EdictKey) storage.EdictKey {
	if k == nil {
		return storage.EdictKey{}
	}
	return storage.EdictKey{ID: uint(k.Id), Username: k.Username, Project: k.Project}
}

// EdictToWire transmutes storage.Edict.
func EdictToWire(e storage.Edict) *archivev1.Edict {
	return &archivev1.Edict{
		Id:          uint32(e.ID),
		Username:    e.Username,
		Project:     e.Project,
		SessionId:   e.SessionID,
		IssueRef:    e.IssueRef,
		Summary:     e.Summary,
		Intent:      e.Intent,
		CancelledAt: tsPtr(e.CancelledAt),
		CreatedAt:   ts(e.CreatedAt),
		UpdatedAt:   ts(e.UpdatedAt),
	}
}

// EdictFromWire transmutes a wire edict back into storage.Edict.
func EdictFromWire(e *archivev1.Edict) storage.Edict {
	if e == nil {
		return storage.Edict{}
	}
	return storage.Edict{
		ID:          uint(e.Id),
		Username:    e.Username,
		Project:     e.Project,
		SessionID:   e.SessionId,
		IssueRef:    e.IssueRef,
		Summary:     e.Summary,
		Intent:      e.Intent,
		CancelledAt: timePtrFromWire(e.CancelledAt),
		CreatedAt:   timeFromWire(e.CreatedAt),
		UpdatedAt:   timeFromWire(e.UpdatedAt),
	}
}

// SealToWire transmutes storage.Seal.
func SealToWire(s storage.Seal) *archivev1.Seal {
	return &archivev1.Seal{
		SealId:       s.SealID,
		EdictId:      uint32(s.EdictID),
		Username:     s.Username,
		Project:      s.Project,
		MinisterId:   s.MinisterID,
		Realm:        s.Realm,
		SealedAt:     ts(s.SealedAt),
		MetadataJson: jsonToWire(s.Metadata),
		StaleAt:      tsPtr(s.StaleAt),
	}
}

// ZhengmingToWire transmutes storage.Zhengming.
func ZhengmingToWire(z storage.Zhengming) *archivev1.Zhengming {
	questions := make([]*archivev1.ZhengmingQuestion, len(z.Questions))
	for i, q := range z.Questions {
		questions[i] = &archivev1.ZhengmingQuestion{Text: q.Text, Summary: q.Summary, Options: q.Options}
	}
	return &archivev1.Zhengming{
		RequestId:         z.RequestID,
		EdictId:           uint32(z.EdictID),
		Username:          z.Username,
		Project:           z.Project,
		MinisterId:        z.MinisterID,
		SessionId:         z.SessionID,
		Questions:         questions,
		Kind:              string(z.Kind),
		Answer:            z.Answer,
		PresentedAt:       tsPtr(z.PresentedAt),
		DispositionReason: z.DispositionReason,
		Priority:          string(z.Priority),
		Status:            string(z.Status),
		TimeoutAt:         ts(z.TimeoutAt),
		AnsweredAt:        tsPtr(z.AnsweredAt),
		CreatedAt:         ts(z.CreatedAt),
		UpdatedAt:         ts(z.UpdatedAt),
	}
}

// ZhengmingFromWire transmutes a wire zhengming. Questions survive with their
// order intact — order is presentation, never classification (Kind is).
func ZhengmingFromWire(z *archivev1.Zhengming) storage.Zhengming {
	if z == nil {
		return storage.Zhengming{}
	}
	questions := make(storage.ZhengmingQuestions, len(z.Questions))
	for i, q := range z.Questions {
		questions[i] = storage.ZhengmingQuestion{Text: q.Text, Summary: q.Summary, Options: q.Options}
	}
	return storage.Zhengming{
		RequestID:         z.RequestId,
		EdictID:           uint(z.EdictId),
		Username:          z.Username,
		Project:           z.Project,
		MinisterID:        z.MinisterId,
		SessionID:         z.SessionId,
		Questions:         questions,
		Kind:              storage.ZhengmingKind(z.Kind),
		Answer:            z.Answer,
		PresentedAt:       timePtrFromWire(z.PresentedAt),
		DispositionReason: z.DispositionReason,
		Priority:          storage.ZhengmingPriority(z.Priority),
		Status:            storage.ZhengmingStatus(z.Status),
		TimeoutAt:         timeFromWire(z.TimeoutAt),
		AnsweredAt:        timePtrFromWire(z.AnsweredAt),
		CreatedAt:         timeFromWire(z.CreatedAt),
		UpdatedAt:         timeFromWire(z.UpdatedAt),
	}
}

// TianEventToWire transmutes storage.TianEvent.
func TianEventToWire(e storage.TianEvent) *archivev1.TianEvent {
	return &archivev1.TianEvent{
		Id:          uint32(e.ID),
		EdictId:     uint32(e.EdictID),
		Username:    e.Username,
		Project:     e.Project,
		EventType:   string(e.EventType),
		PayloadJson: jsonToWire(e.Payload),
		CreatedAt:   ts(e.CreatedAt),
	}
}

// TianEventFromWire transmutes a wire event back into storage.TianEvent.
func TianEventFromWire(e *archivev1.TianEvent) storage.TianEvent {
	if e == nil {
		return storage.TianEvent{}
	}
	return storage.TianEvent{
		ID:        uint(e.Id),
		EdictID:   uint(e.EdictId),
		Username:  e.Username,
		Project:   e.Project,
		EventType: storage.CourtEvent(e.EventType),
		Payload:   jsonFromWire(e.PayloadJson),
		CreatedAt: timeFromWire(e.CreatedAt),
	}
}

// LingToWire transmutes storage.Ling; StringArray crosses as repeated string.
func LingToWire(l storage.Ling) *archivev1.Ling {
	return &archivev1.Ling{
		LingId:       l.LingID,
		EdictId:      uint32(l.EdictID),
		Username:     l.Username,
		Project:      l.Project,
		Description:  l.Description,
		Dependencies: l.Dependencies,
		Status:       string(l.Status),
		Minister:     l.Minister,
		CreatedAt:    ts(l.CreatedAt),
		UpdatedAt:    ts(l.UpdatedAt),
	}
}

func LingFromWire(l *archivev1.Ling) storage.Ling {
	if l == nil {
		return storage.Ling{}
	}
	return storage.Ling{
		LingID:       l.LingId,
		EdictID:      uint(l.EdictId),
		Username:     l.Username,
		Project:      l.Project,
		Description:  l.Description,
		Dependencies: storage.StringArray(l.Dependencies),
		Status:       storage.LingStatus(l.Status),
		Minister:     l.Minister,
		CreatedAt:    timeFromWire(l.CreatedAt),
		UpdatedAt:    timeFromWire(l.UpdatedAt),
	}
}

func ForgeManifestToWire(m storage.ForgeManifest) *archivev1.ForgeManifest {
	return &archivev1.ForgeManifest{
		ManifestId: m.ManifestID,
		EdictId:    uint32(m.EdictID),
		Username:   m.Username,
		Project:    m.Project,
		LingId:     m.LingID,
		FilePath:   m.FilePath,
		FuncName:   m.FuncName,
		ContentSha: m.ContentSHA,
		CommitHash: m.CommitHash,
		Status:     string(m.Status),
		VerdictId:  m.VerdictID,
		CreatedAt:  ts(m.CreatedAt),
		UpdatedAt:  ts(m.UpdatedAt),
	}
}

func ForgeManifestFromWire(m *archivev1.ForgeManifest) storage.ForgeManifest {
	if m == nil {
		return storage.ForgeManifest{}
	}
	return storage.ForgeManifest{
		ManifestID: m.ManifestId,
		EdictID:    uint(m.EdictId),
		Username:   m.Username,
		Project:    m.Project,
		LingID:     m.LingId,
		FilePath:   m.FilePath,
		FuncName:   m.FuncName,
		ContentSHA: m.ContentSha,
		CommitHash: m.CommitHash,
		Status:     storage.ManifestStatus(m.Status),
		VerdictID:  m.VerdictId,
		CreatedAt:  timeFromWire(m.CreatedAt),
		UpdatedAt:  timeFromWire(m.UpdatedAt),
	}
}

func JudgeVerdictToWire(v storage.JudgeVerdict) *archivev1.JudgeVerdict {
	return &archivev1.JudgeVerdict{
		VerdictId:    v.VerdictID,
		ManifestId:   v.ManifestID,
		EdictId:      uint32(v.EdictID),
		Username:     v.Username,
		Project:      v.Project,
		TestSuite:    v.TestSuite,
		Outcome:      string(v.Outcome),
		EvidenceJson: jsonToWire(v.Evidence),
		CreatedAt:    ts(v.CreatedAt),
	}
}

func JudgeVerdictFromWire(v *archivev1.JudgeVerdict) storage.JudgeVerdict {
	if v == nil {
		return storage.JudgeVerdict{}
	}
	return storage.JudgeVerdict{
		VerdictID:  v.VerdictId,
		ManifestID: v.ManifestId,
		EdictID:    uint(v.EdictId),
		Username:   v.Username,
		Project:    v.Project,
		TestSuite:  v.TestSuite,
		Outcome:    storage.VerdictOutcome(v.Outcome),
		Evidence:   jsonFromWire(v.EvidenceJson),
		CreatedAt:  timeFromWire(v.CreatedAt),
	}
}

func CensorPrecedentToWire(p storage.CensorPrecedent) *archivev1.CensorPrecedent {
	return &archivev1.CensorPrecedent{
		PrecedentId:   p.PrecedentID,
		ManifestId:    p.ManifestID,
		EdictId:       uint32(p.EdictID),
		Username:      p.Username,
		Project:       p.Project,
		Principle:     p.Principle,
		Ruling:        string(p.Ruling),
		Justification: p.Justification,
		CreatedAt:     ts(p.CreatedAt),
	}
}

func CensorPrecedentFromWire(p *archivev1.CensorPrecedent) storage.CensorPrecedent {
	if p == nil {
		return storage.CensorPrecedent{}
	}
	return storage.CensorPrecedent{
		PrecedentID:   p.PrecedentId,
		ManifestID:    p.ManifestId,
		EdictID:       uint(p.EdictId),
		Username:      p.Username,
		Project:       p.Project,
		Principle:     p.Principle,
		Ruling:        storage.PrecedentRuling(p.Ruling),
		Justification: p.Justification,
		CreatedAt:     timeFromWire(p.CreatedAt),
	}
}

func IncidentToWire(i storage.Incident) *archivev1.Incident {
	return &archivev1.Incident{
		IncidentId:  i.IncidentID,
		Description: i.Description,
		Severity:    i.Severity,
		Status:      i.Status,
		RootCause:   i.RootCause,
		Resolution:  i.Resolution,
		EdictId:     uint32(i.EdictID),
		CommitHash:  i.CommitHash,
		Username:    i.Username,
		Project:     i.Project,
		CreatedAt:   ts(i.CreatedAt),
		UpdatedAt:   ts(i.UpdatedAt),
	}
}

func IncidentFromWire(i *archivev1.Incident) storage.Incident {
	if i == nil {
		return storage.Incident{}
	}
	return storage.Incident{
		IncidentID:  i.IncidentId,
		Description: i.Description,
		Severity:    i.Severity,
		Status:      i.Status,
		RootCause:   i.RootCause,
		Resolution:  i.Resolution,
		EdictID:     uint(i.EdictId),
		CommitHash:  i.CommitHash,
		Username:    i.Username,
		Project:     i.Project,
		CreatedAt:   timeFromWire(i.CreatedAt),
		UpdatedAt:   timeFromWire(i.UpdatedAt),
	}
}

func RulerCouncilToWire(c storage.RulerCouncil) *archivev1.RulerCouncil {
	return &archivev1.RulerCouncil{
		CouncilId:  c.CouncilID,
		EdictId:    uint32(c.EdictID),
		Username:   c.Username,
		Project:    c.Project,
		Decision:   c.Decision,
		Approved:   c.Approved,
		ApprovedBy: c.ApprovedBy,
		CreatedAt:  ts(c.CreatedAt),
		UpdatedAt:  ts(c.UpdatedAt),
	}
}

func RulerCouncilFromWire(c *archivev1.RulerCouncil) storage.RulerCouncil {
	if c == nil {
		return storage.RulerCouncil{}
	}
	return storage.RulerCouncil{
		CouncilID:  c.CouncilId,
		EdictID:    uint(c.EdictId),
		Username:   c.Username,
		Project:    c.Project,
		Decision:   c.Decision,
		Approved:   c.Approved,
		ApprovedBy: c.ApprovedBy,
		CreatedAt:  timeFromWire(c.CreatedAt),
		UpdatedAt:  timeFromWire(c.UpdatedAt),
	}
}

func MCPToolClassificationToWire(c storage.MCPToolClassification) *archivev1.MCPToolClassification {
	return &archivev1.MCPToolClassification{
		Username:    c.Username,
		Project:     c.Project,
		ServerId:    c.ServerID,
		ToolName:    c.ToolName,
		Permissions: c.Permissions,
		SchemaHash:  c.SchemaHash,
		CommandHash: c.CommandHash,
		SealedAt:    ts(c.SealedAt),
		SealedBy:    c.SealedBy,
	}
}

func MCPToolClassificationFromWire(c *archivev1.MCPToolClassification) storage.MCPToolClassification {
	if c == nil {
		return storage.MCPToolClassification{}
	}
	return storage.MCPToolClassification{
		Username:    c.Username,
		Project:     c.Project,
		ServerID:    c.ServerId,
		ToolName:    c.ToolName,
		Permissions: c.Permissions,
		SchemaHash:  c.SchemaHash,
		CommandHash: c.CommandHash,
		SealedAt:    timeFromWire(c.SealedAt),
		SealedBy:    c.SealedBy,
	}
}

func SessionToWire(s storage.SessionData) *archivev1.Session {
	return &archivev1.Session{
		Id:           s.ID,
		CreatedAt:    ts(s.CreatedAt),
		LastUpdated:  ts(s.LastUpdated),
		FirstPrompt:  s.FirstPrompt,
		Provider:     s.Provider,
		Model:        s.Model,
		WorkingDir:   s.WorkingDir,
		ProjectSlug:  s.ProjectSlug,
		TabType:      s.TabType,
		MessagesJson: string(s.Messages),
		ContextFiles: s.ContextFiles,
		MessageCount: int32(s.MessageCount),
	}
}

func SessionFromWire(s *archivev1.Session) storage.SessionData {
	if s == nil {
		return storage.SessionData{}
	}
	return storage.SessionData{
		ID:           s.Id,
		CreatedAt:    timeFromWire(s.CreatedAt),
		LastUpdated:  timeFromWire(s.LastUpdated),
		FirstPrompt:  s.FirstPrompt,
		Provider:     s.Provider,
		Model:        s.Model,
		WorkingDir:   s.WorkingDir,
		ProjectSlug:  s.ProjectSlug,
		TabType:      s.TabType,
		Messages:     json.RawMessage(s.MessagesJson),
		ContextFiles: s.ContextFiles,
		MessageCount: int(s.MessageCount),
	}
}

func WorkflowToWire(w storage.WorkflowData) *archivev1.Workflow {
	return &archivev1.Workflow{
		Id:          w.ID,
		BranchId:    w.BranchID,
		Name:        w.Name,
		CurrentStep: int32(w.CurrentStep),
		State:       string(w.State),
		MaxRetries:  int32(w.MaxRetries),
		DataJson:    w.Data,
		CreatedAt:   ts(w.CreatedAt),
		UpdatedAt:   ts(w.UpdatedAt),
	}
}

func WorkflowFromWire(w *archivev1.Workflow) storage.WorkflowData {
	if w == nil {
		return storage.WorkflowData{}
	}
	return storage.WorkflowData{
		ID:          w.Id,
		BranchID:    w.BranchId,
		Name:        w.Name,
		CurrentStep: int(w.CurrentStep),
		State:       storage.WorkflowState(w.State),
		MaxRetries:  int(w.MaxRetries),
		Data:        w.DataJson,
		CreatedAt:   timeFromWire(w.CreatedAt),
		UpdatedAt:   timeFromWire(w.UpdatedAt),
	}
}

func WorkflowStepToWire(s storage.WorkflowStepData) *archivev1.WorkflowStep {
	return &archivev1.WorkflowStep{
		Id:              s.ID,
		WorkflowId:      s.WorkflowID,
		StepIndex:       int32(s.StepIndex),
		Name:            s.Name,
		RetryCount:      int32(s.RetryCount),
		Message:         s.Message,
		PromptTemplate:  s.PromptTemplate,
		PrepareDataJson: s.PrepareData,
	}
}

func WorkflowStepFromWire(s *archivev1.WorkflowStep) storage.WorkflowStepData {
	if s == nil {
		return storage.WorkflowStepData{}
	}
	return storage.WorkflowStepData{
		ID:             s.Id,
		WorkflowID:     s.WorkflowId,
		StepIndex:      int(s.StepIndex),
		Name:           s.Name,
		RetryCount:     int(s.RetryCount),
		Message:        s.Message,
		PromptTemplate: s.PromptTemplate,
		PrepareData:    s.PrepareDataJson,
	}
}

func HistoryToWire(e storage.HistoryEntry) *archivev1.HistoryEntry {
	return &archivev1.HistoryEntry{Content: e.Content, Timestamp: ts(e.Timestamp)}
}

func HistoryFromWire(e *archivev1.HistoryEntry) storage.HistoryEntry {
	if e == nil {
		return storage.HistoryEntry{}
	}
	return storage.HistoryEntry{Content: e.Content, Timestamp: timeFromWire(e.Timestamp)}
}

// requireScope rejects an empty username or project. Scope is never a
// wildcard by omission: an unscoped aggregate read is an error, not a
// cross-ledger query (edict 1005/1006).
func requireScope(username, project string) error {
	if username == "" {
		return fmt.Errorf("archive: username is required")
	}
	if project == "" {
		return fmt.Errorf("archive: project is required")
	}
	return nil
}

// errRecordNotFound builds the NOT_FOUND error for a scoped aggregate delete.
// It names the record class and scope, never a raw SQL error.
func errRecordNotFound(record, username, project string) error {
	return fmt.Errorf("archive: no %s for %q in project %q", record, username, project)
}
