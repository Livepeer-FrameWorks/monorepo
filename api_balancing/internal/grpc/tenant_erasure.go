package grpc

import (
	"context"
	"errors"

	"frameworks/api_balancing/internal/tenanterasure"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SetTenantEraser enables EraseTenantMedia. The eraser deletes media through
// this server's own delete calls.
func (s *FoghornGRPCServer) SetTenantEraser(eraser *tenanterasure.Eraser) {
	eraser.Deleter = erasureDeleter{s}
	s.tenantEraser = eraser
}

// tenantErasure counts the account's rows. They are erased only by
// EraseTenantMedia, because they name the media and the edges that hold it.
func (s *FoghornGRPCServer) tenantErasure() *erasureserver.Server {
	var confirm erasureserver.Confirm
	if s.tenantEraser != nil {
		confirm = s.tenantEraser.Confirm
	}
	return &erasureserver.Server{
		Stores:    []erasureserver.Store{{Database: "foghorn", Conn: s.db}},
		Confirm:   confirm,
		NotErased: &erasurepb.ErasureBlocker{Code: erasureserver.WaitingMedia, Detail: "a cell erases its rows together with the media, by EraseTenantMedia"},
	}
}

// EraseTenantMedia does one pass that erases a closed account from this cell.
func (s *FoghornGRPCServer) EraseTenantMedia(ctx context.Context, req *foghornpb.EraseTenantMediaRequest) (*foghornpb.EraseTenantMediaResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "only a platform service may erase an account")
	}
	tenantID, err := uuid.Parse(req.GetTenantId())
	if err != nil || tenantID == uuid.Nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	requestID, err := uuid.Parse(req.GetRequestId())
	if err != nil || requestID == uuid.Nil {
		return nil, status.Error(codes.InvalidArgument, "request_id must be a UUID")
	}
	if s.tenantEraser == nil {
		return nil, status.Error(codes.Unavailable, "this cell cannot erase tenants yet")
	}
	blockers, err := s.tenantErasure().Refused(ctx, erasure.Request{ID: requestID.String(), TenantID: tenantID.String()})
	if err != nil {
		return nil, err
	}
	if len(blockers) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "the account must not be erased now: %s", blockers[0].GetDetail())
	}
	result, err := s.tenantEraser.Run(ctx, tenantID.String(), req.GetRequestedByUserId(), req.GetStreamsPending())
	if errors.Is(err, tenanterasure.ErrTenantOpen) {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "erase tenant media: %v", err)
	}
	response := &foghornpb.EraseTenantMediaResponse{}
	response.Remaining, response.Unconfirmed = remainingMedia(result.Remaining), remainingMedia(result.Unconfirmed)
	return response, nil
}

func remainingMedia(items []tenanterasure.Remaining) []*foghornpb.TenantMediaRemaining {
	var out []*foghornpb.TenantMediaRemaining
	for _, item := range items {
		out = append(out, &foghornpb.TenantMediaRemaining{Kind: item.Kind, Name: item.Name, Count: item.Count, Detail: item.Detail})
	}
	return out
}

type erasureDeleter struct{ server *FoghornGRPCServer }

func (d erasureDeleter) DeleteArtifact(ctx context.Context, tenantID, requestedBy, artifactType, hash string) error {
	var err error
	switch artifactType {
	case "clip":
		_, err = d.server.DeleteClip(ctx, &sharedpb.DeleteClipRequest{ClipHash: hash, TenantId: tenantID, RequestedByUserId: requestedBy})
	case "dvr":
		_, err = d.server.DeleteDVR(ctx, &sharedpb.DeleteDVRRequest{DvrHash: hash, TenantId: tenantID, RequestedByUserId: requestedBy})
	default:
		_, err = d.server.DeleteVodAsset(ctx, &sharedpb.DeleteVodAssetRequest{ArtifactHash: hash, TenantId: tenantID, RequestedByUserId: requestedBy})
	}
	// Another delete was faster.
	if status.Code(err) == codes.NotFound {
		return nil
	}
	return err
}

func (d erasureDeleter) StopStreams(ctx context.Context, tenantID string) error {
	_, err := d.server.TerminateTenantStreams(ctx, &foghorncontrolpb.TerminateTenantStreamsRequest{TenantId: tenantID, Reason: "account_closed"})
	return err
}
