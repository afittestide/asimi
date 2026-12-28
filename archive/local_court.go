package archive

import (
	"context"
	"fmt"
	"strconv"

	archivev1 "github.com/afittestide/asimi/archive/v1"
	"github.com/afittestide/asimi/storage"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"
	"gorm.io/gorm"
)

// The court aggregates. Each pair here is a plain transmutation of a
// storage.court_schema type — no derived status is stored, no field is
// re-interpreted. Reads that find nothing answer NOT_FOUND, the same status a
// remote archive returns.

// scoped is the scope a get/delete must match. It is deliberately explicit:
// an empty username or project is an error, never a wildcard (edict 1005/1006).
func (c *LocalArchiveClient) scoped(username, project string) error {
	return requireScope(username, project)
}

// upsert writes value under its primary-key predicate: an existing row is
// updated, a missing one inserted. GORM's Save cannot be used here because the
// tables' SQLite schemas carry a single-column PRIMARY KEY while the Go structs
// declare composite keys, so the ON CONFLICT target GORM synthesises does not
// match any real constraint. Update-then-create states the intent without
// relying on that fiction, and Select("*") keeps zero values (an empty answer,
// a cleared issue_ref) instead of silently skipping them.
//
// created_at is Omitted from the update set: an edit that does not re-send it
// hands the boundary the zero time, and writing that over the stored value
// would destroy the audit record of when the row was first archived — data
// loss this store, of all stores, must never cause. autoCreateTime does not
// apply on Update, so without the Omit every edit would zero it.
//
// The pair runs in one transaction so two concurrent saves of a new key cannot
// both observe RowsAffected == 0 and race into Create, turning an upsert into a
// UNIQUE violation reported as Internal.
func (c *LocalArchiveClient) upsert(model any, where string, args []any, value any) error {
	return c.gorm.Transaction(func(tx *gorm.DB) error {
		res := tx.Model(model).Where(where, args...).Select("*").Omit("created_at").Updates(value)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return tx.Create(value).Error
		}
		return nil
	})
}

// --- Edict ------------------------------------------------------------------

func (c *LocalArchiveClient) GetEdict(ctx context.Context, in *archivev1.GetEdictRequest, opts ...grpc.CallOption) (*archivev1.GetEdictResponse, error) {
	key := EdictKeyFromWire(in.GetKey())
	var edict storage.Edict
	err := c.gorm.First(&edict, "id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project).Error
	if isNotFound(err) {
		return nil, notFoundRecord("edict", strconv.FormatUint(uint64(key.ID), 10))
	}
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.GetEdictResponse{Edict: EdictToWire(edict)}, nil
}

func (c *LocalArchiveClient) SaveEdict(ctx context.Context, in *archivev1.SaveEdictRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	edict := EdictFromWire(in.GetEdict())
	if err := c.upsert(&storage.Edict{}, "id = ? AND username = ? AND project = ?",
		[]any{edict.ID, edict.Username, edict.Project}, &edict); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) ListEdicts(ctx context.Context, in *archivev1.ListEdictsRequest, opts ...grpc.CallOption) (*archivev1.ListEdictsResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	q := c.gorm.Where("username = ? AND project = ?", in.GetUsername(), in.GetProject()).Order("id DESC")
	if in.GetLimit() > 0 {
		q = q.Limit(int(in.GetLimit()))
	}
	var edicts []storage.Edict
	if err := q.Find(&edicts).Error; err != nil {
		return nil, internal(err)
	}
	out := make([]*archivev1.Edict, len(edicts))
	for i, e := range edicts {
		out[i] = EdictToWire(e)
	}
	return &archivev1.ListEdictsResponse{Edicts: out}, nil
}

func (c *LocalArchiveClient) DeleteEdict(ctx context.Context, in *archivev1.DeleteEdictRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	key := EdictKeyFromWire(in.GetKey())
	res := c.gorm.Where("id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project).Delete(&storage.Edict{})
	if res.Error != nil {
		return nil, internal(res.Error)
	}
	if res.RowsAffected == 0 {
		return nil, notFoundRecord("edict", "")
	}
	return &emptypb.Empty{}, nil
}

// --- Zhengming --------------------------------------------------------------

func (c *LocalArchiveClient) GetZhengming(ctx context.Context, in *archivev1.GetZhengmingRequest, opts ...grpc.CallOption) (*archivev1.GetZhengmingResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	var req storage.Zhengming
	err := c.gorm.First(&req, "request_id = ? AND username = ? AND project = ?",
		in.GetRequestId(), in.GetUsername(), in.GetProject()).Error
	if isNotFound(err) {
		return nil, notFoundRecord("zhengming", in.GetRequestId())
	}
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.GetZhengmingResponse{Zhengming: ZhengmingToWire(req)}, nil
}

func (c *LocalArchiveClient) SaveZhengming(ctx context.Context, in *archivev1.SaveZhengmingRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	req := ZhengmingFromWire(in.GetZhengming())
	if err := c.upsert(&storage.Zhengming{}, "request_id = ? AND username = ? AND project = ?",
		[]any{req.RequestID, req.Username, req.Project}, &req); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) ListZhengmings(ctx context.Context, in *archivev1.ListZhengmingsRequest, opts ...grpc.CallOption) (*archivev1.ListZhengmingsResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	q := c.gorm.Where("username = ? AND project = ?", in.GetUsername(), in.GetProject()).Order("created_at DESC")
	if in.GetStatus() != "" {
		q = q.Where("status = ?", in.GetStatus())
	}
	if in.GetLimit() > 0 {
		q = q.Limit(int(in.GetLimit()))
	}
	var reqs []storage.Zhengming
	if err := q.Find(&reqs).Error; err != nil {
		return nil, internal(err)
	}
	out := make([]*archivev1.Zhengming, len(reqs))
	for i, z := range reqs {
		out[i] = ZhengmingToWire(z)
	}
	return &archivev1.ListZhengmingsResponse{Zhengmings: out}, nil
}

func (c *LocalArchiveClient) DisposeZhengming(ctx context.Context, in *archivev1.DisposeZhengmingRequest, opts ...grpc.CallOption) (*archivev1.DisposeZhengmingResponse, error) {
	// Bad input is the caller's to fix; a write failure is not. Validate the
	// request here so the two cannot be conflated into one status code.
	if in.GetRequestId() == "" {
		return nil, invalidArgument(fmt.Errorf("request_id is required"))
	}
	disposition := storage.ZhengmingStatus(in.GetStatus())
	if !storage.TerminalZhengmingStatus(disposition) {
		return nil, invalidArgument(fmt.Errorf("status %q is not a terminal disposition", in.GetStatus()))
	}
	wrote, err := c.seals().DisposeZhengming(in.GetRequestId(), disposition, in.GetReason())
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.DisposeZhengmingResponse{Disposed: wrote}, nil
}

func (c *LocalArchiveClient) DeleteZhengming(ctx context.Context, in *archivev1.DeleteZhengmingRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	res := c.gorm.Where("request_id = ? AND username = ? AND project = ?",
		in.GetRequestId(), in.GetUsername(), in.GetProject()).Delete(&storage.Zhengming{})
	if res.Error != nil {
		return nil, internal(res.Error)
	}
	if res.RowsAffected == 0 {
		return nil, notFoundRecord("zhengming", "")
	}
	return &emptypb.Empty{}, nil
}

// --- Tian ledger ------------------------------------------------------------

func (c *LocalArchiveClient) AppendTianEvent(ctx context.Context, in *archivev1.AppendTianEventRequest, opts ...grpc.CallOption) (*archivev1.AppendTianEventResponse, error) {
	event := TianEventFromWire(in.GetEvent())
	if err := c.gorm.Create(&event).Error; err != nil {
		return nil, internal(err)
	}
	return &archivev1.AppendTianEventResponse{Id: uint32(event.ID)}, nil
}

func (c *LocalArchiveClient) ListTianEvents(ctx context.Context, in *archivev1.ListTianEventsRequest, opts ...grpc.CallOption) (*archivev1.ListTianEventsResponse, error) {
	// Scope is required, not a wildcard: an omitted ledger means the caller
	// forgot, not that they may read every user's ledger (edict 1005/1006).
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	q := c.gorm.Model(&storage.TianEvent{}).
		Where("username = ? AND project = ?", in.GetUsername(), in.GetProject())
	// edict_id 0 means "no filter". It is NOT a wildcard for the
	// unattributable marker, which is never a filterable edict id.
	if in.GetEdictId() != 0 {
		q = q.Where("edict_id = ?", in.GetEdictId())
	}
	q = q.Order("id ASC")
	if in.GetLimit() > 0 {
		q = q.Limit(int(in.GetLimit()))
	}
	var events []storage.TianEvent
	if err := q.Find(&events).Error; err != nil {
		return nil, internal(err)
	}
	out := make([]*archivev1.TianEvent, len(events))
	for i, e := range events {
		out[i] = TianEventToWire(e)
	}
	return &archivev1.ListTianEventsResponse{Events: out}, nil
}

// --- Ling -------------------------------------------------------------------

func (c *LocalArchiveClient) GetLing(ctx context.Context, in *archivev1.GetLingRequest, opts ...grpc.CallOption) (*archivev1.GetLingResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	var ling storage.Ling
	err := c.gorm.First(&ling, "ling_id = ? AND username = ? AND project = ?",
		in.GetLingId(), in.GetUsername(), in.GetProject()).Error
	if isNotFound(err) {
		return nil, notFoundRecord("ling", in.GetLingId())
	}
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.GetLingResponse{Ling: LingToWire(ling)}, nil
}

func (c *LocalArchiveClient) SaveLing(ctx context.Context, in *archivev1.SaveLingRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	ling := LingFromWire(in.GetLing())
	if err := c.upsert(&storage.Ling{}, "ling_id = ? AND username = ? AND project = ?",
		[]any{ling.LingID, ling.Username, ling.Project}, &ling); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) ListLings(ctx context.Context, in *archivev1.ListLingsRequest, opts ...grpc.CallOption) (*archivev1.ListLingsResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	q := c.gorm.Where("username = ? AND project = ?", in.GetUsername(), in.GetProject())
	if in.GetEdictId() != 0 {
		q = q.Where("edict_id = ?", in.GetEdictId())
	}
	var lings []storage.Ling
	if err := q.Order("created_at ASC").Find(&lings).Error; err != nil {
		return nil, internal(err)
	}
	out := make([]*archivev1.Ling, len(lings))
	for i, l := range lings {
		out[i] = LingToWire(l)
	}
	return &archivev1.ListLingsResponse{Lings: out}, nil
}

func (c *LocalArchiveClient) DeleteLing(ctx context.Context, in *archivev1.DeleteLingRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	res := c.gorm.Where("ling_id = ? AND username = ? AND project = ?",
		in.GetLingId(), in.GetUsername(), in.GetProject()).Delete(&storage.Ling{})
	if res.Error != nil {
		return nil, internal(res.Error)
	}
	if res.RowsAffected == 0 {
		return nil, notFoundRecord("ling", "")
	}
	return &emptypb.Empty{}, nil
}

// --- ForgeManifest ----------------------------------------------------------

func (c *LocalArchiveClient) GetForgeManifest(ctx context.Context, in *archivev1.GetForgeManifestRequest, opts ...grpc.CallOption) (*archivev1.GetForgeManifestResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	var manifest storage.ForgeManifest
	err := c.gorm.First(&manifest, "manifest_id = ? AND username = ? AND project = ?",
		in.GetManifestId(), in.GetUsername(), in.GetProject()).Error
	if isNotFound(err) {
		return nil, notFoundRecord("forge manifest", in.GetManifestId())
	}
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.GetForgeManifestResponse{Manifest: ForgeManifestToWire(manifest)}, nil
}

func (c *LocalArchiveClient) SaveForgeManifest(ctx context.Context, in *archivev1.SaveForgeManifestRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	manifest := ForgeManifestFromWire(in.GetManifest())
	if err := c.upsert(&storage.ForgeManifest{}, "manifest_id = ? AND username = ? AND project = ?",
		[]any{manifest.ManifestID, manifest.Username, manifest.Project}, &manifest); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) ListForgeManifests(ctx context.Context, in *archivev1.ListForgeManifestsRequest, opts ...grpc.CallOption) (*archivev1.ListForgeManifestsResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	q := c.gorm.Where("username = ? AND project = ?", in.GetUsername(), in.GetProject())
	if in.GetEdictId() != 0 {
		q = q.Where("edict_id = ?", in.GetEdictId())
	}
	if in.GetStatus() != "" {
		q = q.Where("status = ?", in.GetStatus())
	}
	var manifests []storage.ForgeManifest
	if err := q.Order("created_at ASC").Find(&manifests).Error; err != nil {
		return nil, internal(err)
	}
	out := make([]*archivev1.ForgeManifest, len(manifests))
	for i, m := range manifests {
		out[i] = ForgeManifestToWire(m)
	}
	return &archivev1.ListForgeManifestsResponse{Manifests: out}, nil
}

func (c *LocalArchiveClient) DeleteForgeManifest(ctx context.Context, in *archivev1.DeleteForgeManifestRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	res := c.gorm.Where("manifest_id = ? AND username = ? AND project = ?",
		in.GetManifestId(), in.GetUsername(), in.GetProject()).Delete(&storage.ForgeManifest{})
	if res.Error != nil {
		return nil, internal(res.Error)
	}
	if res.RowsAffected == 0 {
		return nil, notFoundRecord("manifest", "")
	}
	return &emptypb.Empty{}, nil
}

// --- JudgeVerdict -----------------------------------------------------------

func (c *LocalArchiveClient) GetJudgeVerdict(ctx context.Context, in *archivev1.GetJudgeVerdictRequest, opts ...grpc.CallOption) (*archivev1.GetJudgeVerdictResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	var verdict storage.JudgeVerdict
	err := c.gorm.First(&verdict, "verdict_id = ? AND username = ? AND project = ?",
		in.GetVerdictId(), in.GetUsername(), in.GetProject()).Error
	if isNotFound(err) {
		return nil, notFoundRecord("judge verdict", in.GetVerdictId())
	}
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.GetJudgeVerdictResponse{Verdict: JudgeVerdictToWire(verdict)}, nil
}

func (c *LocalArchiveClient) SaveJudgeVerdict(ctx context.Context, in *archivev1.SaveJudgeVerdictRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	verdict := JudgeVerdictFromWire(in.GetVerdict())
	if err := c.upsert(&storage.JudgeVerdict{}, "verdict_id = ? AND username = ? AND project = ?",
		[]any{verdict.VerdictID, verdict.Username, verdict.Project}, &verdict); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) ListJudgeVerdicts(ctx context.Context, in *archivev1.ListJudgeVerdictsRequest, opts ...grpc.CallOption) (*archivev1.ListJudgeVerdictsResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	q := c.gorm.Where("username = ? AND project = ?", in.GetUsername(), in.GetProject())
	if in.GetEdictId() != 0 {
		q = q.Where("edict_id = ?", in.GetEdictId())
	}
	if in.GetManifestId() != "" {
		q = q.Where("manifest_id = ?", in.GetManifestId())
	}
	var verdicts []storage.JudgeVerdict
	if err := q.Order("created_at ASC").Find(&verdicts).Error; err != nil {
		return nil, internal(err)
	}
	out := make([]*archivev1.JudgeVerdict, len(verdicts))
	for i, v := range verdicts {
		out[i] = JudgeVerdictToWire(v)
	}
	return &archivev1.ListJudgeVerdictsResponse{Verdicts: out}, nil
}

func (c *LocalArchiveClient) DeleteJudgeVerdict(ctx context.Context, in *archivev1.DeleteJudgeVerdictRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	res := c.gorm.Where("verdict_id = ? AND username = ? AND project = ?",
		in.GetVerdictId(), in.GetUsername(), in.GetProject()).Delete(&storage.JudgeVerdict{})
	if res.Error != nil {
		return nil, internal(res.Error)
	}
	if res.RowsAffected == 0 {
		return nil, notFoundRecord("verdict", "")
	}
	return &emptypb.Empty{}, nil
}

// --- CensorPrecedent --------------------------------------------------------

func (c *LocalArchiveClient) GetCensorPrecedent(ctx context.Context, in *archivev1.GetCensorPrecedentRequest, opts ...grpc.CallOption) (*archivev1.GetCensorPrecedentResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	var precedent storage.CensorPrecedent
	err := c.gorm.First(&precedent, "precedent_id = ? AND username = ? AND project = ?",
		in.GetPrecedentId(), in.GetUsername(), in.GetProject()).Error
	if isNotFound(err) {
		return nil, notFoundRecord("censor precedent", in.GetPrecedentId())
	}
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.GetCensorPrecedentResponse{Precedent: CensorPrecedentToWire(precedent)}, nil
}

func (c *LocalArchiveClient) SaveCensorPrecedent(ctx context.Context, in *archivev1.SaveCensorPrecedentRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	precedent := CensorPrecedentFromWire(in.GetPrecedent())
	if err := c.upsert(&storage.CensorPrecedent{}, "precedent_id = ? AND username = ? AND project = ?",
		[]any{precedent.PrecedentID, precedent.Username, precedent.Project}, &precedent); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) ListCensorPrecedents(ctx context.Context, in *archivev1.ListCensorPrecedentsRequest, opts ...grpc.CallOption) (*archivev1.ListCensorPrecedentsResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	q := c.gorm.Where("username = ? AND project = ?", in.GetUsername(), in.GetProject())
	if in.GetEdictId() != 0 {
		q = q.Where("edict_id = ?", in.GetEdictId())
	}
	if in.GetManifestId() != "" {
		q = q.Where("manifest_id = ?", in.GetManifestId())
	}
	var precedents []storage.CensorPrecedent
	if err := q.Order("created_at ASC").Find(&precedents).Error; err != nil {
		return nil, internal(err)
	}
	out := make([]*archivev1.CensorPrecedent, len(precedents))
	for i, p := range precedents {
		out[i] = CensorPrecedentToWire(p)
	}
	return &archivev1.ListCensorPrecedentsResponse{Precedents: out}, nil
}

func (c *LocalArchiveClient) DeleteCensorPrecedent(ctx context.Context, in *archivev1.DeleteCensorPrecedentRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	res := c.gorm.Where("precedent_id = ? AND username = ? AND project = ?",
		in.GetPrecedentId(), in.GetUsername(), in.GetProject()).Delete(&storage.CensorPrecedent{})
	if res.Error != nil {
		return nil, internal(res.Error)
	}
	if res.RowsAffected == 0 {
		return nil, notFoundRecord("precedent", "")
	}
	return &emptypb.Empty{}, nil
}

// --- Incident ---------------------------------------------------------------

func (c *LocalArchiveClient) GetIncident(ctx context.Context, in *archivev1.GetIncidentRequest, opts ...grpc.CallOption) (*archivev1.GetIncidentResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	var incident storage.Incident
	err := c.gorm.First(&incident, "incident_id = ? AND username = ? AND project = ?",
		in.GetIncidentId(), in.GetUsername(), in.GetProject()).Error
	if isNotFound(err) {
		return nil, notFoundRecord("incident", in.GetIncidentId())
	}
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.GetIncidentResponse{Incident: IncidentToWire(incident)}, nil
}

func (c *LocalArchiveClient) SaveIncident(ctx context.Context, in *archivev1.SaveIncidentRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	incident := IncidentFromWire(in.GetIncident())
	if err := c.upsert(&storage.Incident{}, "incident_id = ? AND username = ? AND project = ?",
		[]any{incident.IncidentID, incident.Username, incident.Project}, &incident); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) ListIncidents(ctx context.Context, in *archivev1.ListIncidentsRequest, opts ...grpc.CallOption) (*archivev1.ListIncidentsResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	q := c.gorm.Where("username = ? AND project = ?", in.GetUsername(), in.GetProject())
	if in.GetStatus() != "" {
		q = q.Where("status = ?", in.GetStatus())
	}
	var incidents []storage.Incident
	if err := q.Order("created_at DESC").Find(&incidents).Error; err != nil {
		return nil, internal(err)
	}
	out := make([]*archivev1.Incident, len(incidents))
	for i, v := range incidents {
		out[i] = IncidentToWire(v)
	}
	return &archivev1.ListIncidentsResponse{Incidents: out}, nil
}

func (c *LocalArchiveClient) DeleteIncident(ctx context.Context, in *archivev1.DeleteIncidentRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	res := c.gorm.Where("incident_id = ? AND username = ? AND project = ?",
		in.GetIncidentId(), in.GetUsername(), in.GetProject()).Delete(&storage.Incident{})
	if res.Error != nil {
		return nil, internal(res.Error)
	}
	if res.RowsAffected == 0 {
		return nil, notFoundRecord("incident", "")
	}
	return &emptypb.Empty{}, nil
}

// --- RulerCouncil -----------------------------------------------------------

func (c *LocalArchiveClient) GetRulerCouncil(ctx context.Context, in *archivev1.GetRulerCouncilRequest, opts ...grpc.CallOption) (*archivev1.GetRulerCouncilResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	var council storage.RulerCouncil
	err := c.gorm.First(&council, "council_id = ? AND username = ? AND project = ?",
		in.GetCouncilId(), in.GetUsername(), in.GetProject()).Error
	if isNotFound(err) {
		return nil, notFoundRecord("ruler council", in.GetCouncilId())
	}
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.GetRulerCouncilResponse{Council: RulerCouncilToWire(council)}, nil
}

func (c *LocalArchiveClient) SaveRulerCouncil(ctx context.Context, in *archivev1.SaveRulerCouncilRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	council := RulerCouncilFromWire(in.GetCouncil())
	if err := c.upsert(&storage.RulerCouncil{}, "council_id = ? AND username = ? AND project = ?",
		[]any{council.CouncilID, council.Username, council.Project}, &council); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) ListRulerCouncils(ctx context.Context, in *archivev1.ListRulerCouncilsRequest, opts ...grpc.CallOption) (*archivev1.ListRulerCouncilsResponse, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	var councils []storage.RulerCouncil
	if err := c.gorm.Where("username = ? AND project = ?", in.GetUsername(), in.GetProject()).
		Order("created_at DESC").Find(&councils).Error; err != nil {
		return nil, internal(err)
	}
	out := make([]*archivev1.RulerCouncil, len(councils))
	for i, v := range councils {
		out[i] = RulerCouncilToWire(v)
	}
	return &archivev1.ListRulerCouncilsResponse{Councils: out}, nil
}

func (c *LocalArchiveClient) DeleteRulerCouncil(ctx context.Context, in *archivev1.DeleteRulerCouncilRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.scoped(in.GetUsername(), in.GetProject()); err != nil {
		return nil, invalidArgument(err)
	}
	res := c.gorm.Where("council_id = ? AND username = ? AND project = ?",
		in.GetCouncilId(), in.GetUsername(), in.GetProject()).Delete(&storage.RulerCouncil{})
	if res.Error != nil {
		return nil, internal(res.Error)
	}
	if res.RowsAffected == 0 {
		return nil, notFoundRecord("council", "")
	}
	return &emptypb.Empty{}, nil
}

// --- MCPToolClassification --------------------------------------------------

func (c *LocalArchiveClient) LookupMCPToolClassification(ctx context.Context, in *archivev1.LookupMCPToolClassificationRequest, opts ...grpc.CallOption) (*archivev1.LookupMCPToolClassificationResponse, error) {
	if in.GetUsername() == "" || in.GetServerId() == "" || in.GetToolName() == "" {
		return nil, invalidArgument(fmt.Errorf("username, server_id and tool_name are required"))
	}
	classification, err := storage.LookupMCPToolClassification(c.gorm,
		in.GetUsername(), in.GetProject(), in.GetServerId(), in.GetToolName(),
		in.GetSchemaHash(), in.GetCommandHash())
	if err != nil {
		return nil, internal(err)
	}
	resp := &archivev1.LookupMCPToolClassificationResponse{}
	if classification != nil {
		resp.Classification = MCPToolClassificationToWire(*classification)
	}
	return resp, nil
}

func (c *LocalArchiveClient) SaveMCPToolClassification(ctx context.Context, in *archivev1.SaveMCPToolClassificationRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if in.GetClassification().GetUsername() == "" ||
		in.GetClassification().GetServerId() == "" ||
		in.GetClassification().GetToolName() == "" {
		return nil, invalidArgument(fmt.Errorf("username, server_id and tool_name are required"))
	}
	classification := MCPToolClassificationFromWire(in.GetClassification())
	if err := storage.SaveMCPToolClassification(c.gorm, &classification); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) ListMCPToolClassifications(ctx context.Context, in *archivev1.ListMCPToolClassificationsRequest, opts ...grpc.CallOption) (*archivev1.ListMCPToolClassificationsResponse, error) {
	if in.GetUsername() == "" {
		return nil, invalidArgument(fmt.Errorf("username is required"))
	}
	classifications, err := storage.ListMCPToolClassifications(c.gorm, in.GetUsername(), in.GetProject())
	if err != nil {
		return nil, internal(err)
	}
	out := make([]*archivev1.MCPToolClassification, len(classifications))
	for i, v := range classifications {
		out[i] = MCPToolClassificationToWire(v)
	}
	return &archivev1.ListMCPToolClassificationsResponse{Classifications: out}, nil
}
