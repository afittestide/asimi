package archive

import (
	"context"
	"fmt"

	archivev1 "github.com/afittestide/asimi/archive/v1"
	"github.com/afittestide/asimi/storage"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"
)

// The seal chain and the court schema live on storage's GORM half. Their reads
// are tolerant by contract: a malformed JSON payload degrades to the bounded
// __malformed__ marker (edict 857) and a legacy junk edict_id reads as the
// unattributable marker (edict 1153). Neither is re-implemented here — the
// storage scanners own them, so the wire cannot resurrect the defects those
// rulings fixed.

func (c *LocalArchiveClient) seals() *storage.SealService {
	return storage.NewSealService(c.gorm)
}

func (c *LocalArchiveClient) GrantSeal(ctx context.Context, in *archivev1.GrantSealRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.seals().GrantSeal(EdictKeyFromWire(in.GetKey()), in.GetMinisterId(), in.GetRealm(), jsonFromWire(in.GetMetadataJson())); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) InvalidateSeals(ctx context.Context, in *archivev1.InvalidateSealsRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := c.seals().InvalidateSeals(EdictKeyFromWire(in.GetKey())); err != nil {
		return nil, internal(err)
	}
	return &emptypb.Empty{}, nil
}

func (c *LocalArchiveClient) GetSeals(ctx context.Context, in *archivev1.GetSealsRequest, opts ...grpc.CallOption) (*archivev1.GetSealsResponse, error) {
	seals, err := c.seals().GetSeals(EdictKeyFromWire(in.GetKey()))
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.GetSealsResponse{Seals: SealsToWire(seals)}, nil
}

func (c *LocalArchiveClient) GetActiveSeals(ctx context.Context, in *archivev1.GetActiveSealsRequest, opts ...grpc.CallOption) (*archivev1.GetActiveSealsResponse, error) {
	seals, err := c.seals().GetActiveSeals(EdictKeyFromWire(in.GetKey()))
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.GetActiveSealsResponse{Seals: SealsToWire(seals)}, nil
}

func (c *LocalArchiveClient) HasSeal(ctx context.Context, in *archivev1.HasSealRequest, opts ...grpc.CallOption) (*archivev1.HasSealResponse, error) {
	has, err := c.seals().HasSeal(EdictKeyFromWire(in.GetKey()), in.GetMinisterId(), in.GetRealm())
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.HasSealResponse{HasSeal: has}, nil
}

func (c *LocalArchiveClient) GetMissingSeals(ctx context.Context, in *archivev1.GetMissingSealsRequest, opts ...grpc.CallOption) (*archivev1.GetMissingSealsResponse, error) {
	missing, err := c.seals().GetMissingSeals(EdictKeyFromWire(in.GetKey()))
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.GetMissingSealsResponse{MinisterIds: missing}, nil
}

func (c *LocalArchiveClient) IsPendingAscension(ctx context.Context, in *archivev1.IsPendingAscensionRequest, opts ...grpc.CallOption) (*archivev1.IsPendingAscensionResponse, error) {
	pending, err := c.seals().IsPendingAscension(EdictKeyFromWire(in.GetKey()))
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.IsPendingAscensionResponse{Pending: pending}, nil
}

func (c *LocalArchiveClient) IsPendingIntentApproval(ctx context.Context, in *archivev1.IsPendingIntentApprovalRequest, opts ...grpc.CallOption) (*archivev1.IsPendingIntentApprovalResponse, error) {
	pending, err := c.seals().IsPendingIntentApproval(EdictKeyFromWire(in.GetKey()))
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.IsPendingIntentApprovalResponse{Pending: pending}, nil
}

func (c *LocalArchiveClient) GetSealStatus(ctx context.Context, in *archivev1.GetSealStatusRequest, opts ...grpc.CallOption) (*archivev1.GetSealStatusResponse, error) {
	status, err := c.seals().GetSealStatus(EdictKeyFromWire(in.GetKey()))
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.GetSealStatusResponse{Status: status}, nil
}

func (c *LocalArchiveClient) GetEdictStatus(ctx context.Context, in *archivev1.GetEdictStatusRequest, opts ...grpc.CallOption) (*archivev1.GetEdictStatusResponse, error) {
	st, err := c.seals().GetEdictStatus(EdictKeyFromWire(in.GetKey()))
	if err != nil {
		return nil, mapStorageError(err, "edict")
	}
	return &archivev1.GetEdictStatusResponse{Status: string(st)}, nil
}

func (c *LocalArchiveClient) IsEdictSealed(ctx context.Context, in *archivev1.IsEdictSealedRequest, opts ...grpc.CallOption) (*archivev1.IsEdictSealedResponse, error) {
	sealed, err := c.seals().IsEdictSealed(EdictKeyFromWire(in.GetKey()))
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.IsEdictSealedResponse{Sealed: sealed}, nil
}

func (c *LocalArchiveClient) IsEdictBlocked(ctx context.Context, in *archivev1.IsEdictBlockedRequest, opts ...grpc.CallOption) (*archivev1.IsEdictBlockedResponse, error) {
	blocked, err := c.seals().IsEdictBlocked(EdictKeyFromWire(in.GetKey()))
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.IsEdictBlockedResponse{Blocked: blocked}, nil
}

func (c *LocalArchiveClient) IsEdictCancelled(ctx context.Context, in *archivev1.IsEdictCancelledRequest, opts ...grpc.CallOption) (*archivev1.IsEdictCancelledResponse, error) {
	cancelled, err := c.seals().IsEdictCancelled(EdictKeyFromWire(in.GetKey()))
	if err != nil {
		return nil, internal(err)
	}
	return &archivev1.IsEdictCancelledResponse{Cancelled: cancelled}, nil
}

func (c *LocalArchiveClient) ListActiveEdicts(ctx context.Context, in *archivev1.ListActiveEdictsRequest, opts ...grpc.CallOption) (*archivev1.ListActiveEdictsResponse, error) {
	if in.GetUsername() == "" || in.GetProject() == "" {
		return nil, invalidArgument(fmt.Errorf("username and project are required"))
	}
	active, err := c.seals().ListActiveEdicts(in.GetUsername(), in.GetProject())
	if err != nil {
		return nil, internal(err)
	}
	out := make([]*archivev1.ActiveEdict, len(active))
	for i, a := range active {
		out[i] = &archivev1.ActiveEdict{
			Edict:             EdictToWire(a.Edict),
			HasJudgeSeal:      a.HasJudgeSeal,
			HasChancellorSeal: a.HasChancellorSeal,
		}
	}
	return &archivev1.ListActiveEdictsResponse{Edicts: out}, nil
}

func SealsToWire(seals []storage.Seal) []*archivev1.Seal {
	out := make([]*archivev1.Seal, len(seals))
	for i, s := range seals {
		out[i] = SealToWire(s)
	}
	return out
}
