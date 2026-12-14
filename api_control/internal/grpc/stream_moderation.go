package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/assetview"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// resolveOperatorStream finds any tenant's live stream by UUID, Relay stream
// ID or playback ID. The GraphQL API and dashboard name a stream by its Relay
// ID, so an operator commonly receives that form.
func resolveOperatorStream(ctx context.Context, q *commodoredb.Queries, ref string) (commodoredb.GetOperatorStreamByIDRow, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return commodoredb.GetOperatorStreamByIDRow{}, status.Error(codes.InvalidArgument, "stream is required")
	}
	if typ, id, ok := globalid.Decode(ref); ok && globalid.IsKnownType(typ) {
		if typ != globalid.TypeStream {
			return commodoredb.GetOperatorStreamByIDRow{}, status.Errorf(codes.InvalidArgument, "%s ID is not a stream reference", typ)
		}
		if _, err := uuid.Parse(id); err != nil {
			return commodoredb.GetOperatorStreamByIDRow{}, status.Error(codes.InvalidArgument, "invalid stream ID")
		}
		ref = id
	}
	streamID := ref
	if _, err := uuid.Parse(ref); err != nil {
		id, lookupErr := q.GetOperatorStreamIDByPlaybackID(ctx, ref)
		if errors.Is(lookupErr, sql.ErrNoRows) {
			return commodoredb.GetOperatorStreamByIDRow{}, status.Error(codes.NotFound, "stream not found")
		}
		if lookupErr != nil {
			return commodoredb.GetOperatorStreamByIDRow{}, txStatus(status.Error(codes.Unavailable, "stream catalog unavailable"), lookupErr)
		}
		streamID = id
	}
	row, err := q.GetOperatorStreamByID(ctx, streamID)
	if errors.Is(err, sql.ErrNoRows) {
		return commodoredb.GetOperatorStreamByIDRow{}, status.Error(codes.NotFound, "stream not found")
	}
	if err != nil {
		return commodoredb.GetOperatorStreamByIDRow{}, txStatus(status.Error(codes.Unavailable, "stream catalog unavailable"), err)
	}
	return row, nil
}

// operatorStopIngestTx queues a stop for the stream's claimed push publisher.
// refreshAuthority publishes the stream's authority before the stop, so a
// blocked publisher cannot reconnect on the cell's previous authority. A
// block also stops a pull input; a plain stop does not, because Mist starts
// the input again for the next viewer.
func operatorStopIngestTx(ctx context.Context, q *commodoredb.Queries, stream commodoredb.GetOperatorStreamByIDRow, refreshAuthority bool) (bool, error) {
	if stream.IngestMode == "pull" && refreshAuthority {
		return enqueuePullInputStop(ctx, q, stream)
	}
	if stream.IngestMode != "push" {
		return false, nil
	}
	target, err := q.LockOperatorIngestStopTarget(ctx, commodoredb.LockOperatorIngestStopTargetParams{TenantID: stream.TenantID, StreamID: stream.ID})
	if errors.Is(err, sql.ErrNoRows) {
		return false, status.Error(codes.NotFound, "stream not found")
	}
	if err != nil {
		return false, txStatus(status.Error(codes.Internal, "failed to lock ingest owner"), err)
	}
	return enqueueIngestStopAs(ctx, q, stream.TenantID, commodoredb.LockIngestStopTargetRow(target), refreshAuthority, "requested")
}

func operatorModerationReason(req *commodorepb.AdminStreamModerationRequest) (string, error) {
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		return "", status.Error(codes.InvalidArgument, "reason is required")
	}
	return reason, nil
}

func (s *CommodoreServer) moderateStream(ctx context.Context, req *commodorepb.AdminStreamModerationRequest, operation string, apply func(*commodoredb.Queries, commodoredb.GetOperatorStreamByIDRow, string, string, *commodorepb.AdminStreamModerationResponse) error) (*commodorepb.AdminStreamModerationResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	reason, err := operatorModerationReason(req)
	if err != nil {
		return nil, err
	}
	actor := middleware.GetUserID(ctx)
	var response *commodorepb.AdminStreamModerationResponse
	err = s.withStatusTx(ctx,
		func(error) error { return status.Error(codes.Internal, "failed to begin stream moderation") },
		func(error) error { return status.Error(codes.Internal, "failed to commit stream moderation") },
		func(tx *sql.Tx) error {
			q := commodoredb.New(tx)
			stream, resolveErr := resolveOperatorStream(ctx, q, req.GetStream())
			if resolveErr != nil {
				return resolveErr
			}
			response = &commodorepb.AdminStreamModerationResponse{
				StreamId: stream.ID, TenantId: stream.TenantID, PlaybackId: stream.PlaybackID, Blocked: stream.BlockedAt.Valid,
			}
			if applyErr := apply(q, stream, reason, actor, response); applyErr != nil {
				return applyErr
			}
			if !response.GetChanged() && !response.GetIngestStopRequested() {
				return nil
			}
			if auditErr := q.RecordOperatorAccountAudit(ctx, commodoredb.RecordOperatorAccountAuditParams{
				TenantID: stream.TenantID, ActorUserID: actor, TargetID: stream.ID, Action: operation, Reason: reason,
			}); auditErr != nil {
				return txStatus(status.Error(codes.Internal, "failed to record moderation audit"), auditErr)
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	s.logger.WithField("operation", operation).WithField("stream_id", response.GetStreamId()).
		WithField("tenant_id", response.GetTenantId()).WithField("actor", actor).
		WithField("changed", response.GetChanged()).WithField("ingest_stop_requested", response.GetIngestStopRequested()).
		Info("Operator moderated stream")
	return response, nil
}

// AdminStopStream disconnects the stream's current push publisher. It does
// not block the stream; the publisher may connect again.
func (s *CommodoreServer) AdminStopStream(ctx context.Context, req *commodorepb.AdminStreamModerationRequest) (*commodorepb.AdminStreamModerationResponse, error) {
	return s.moderateStream(ctx, req, "stream_stopped", func(q *commodoredb.Queries, stream commodoredb.GetOperatorStreamByIDRow, _, _ string, response *commodorepb.AdminStreamModerationResponse) error {
		requested, err := operatorStopIngestTx(ctx, q, stream, false)
		response.IngestStopRequested = requested
		return err
	})
}

// AdminBlockStream refuses every future publish and playback of the stream on
// every media cell and disconnects its current push publisher.
func (s *CommodoreServer) AdminBlockStream(ctx context.Context, req *commodorepb.AdminStreamModerationRequest) (*commodorepb.AdminStreamModerationResponse, error) {
	return s.moderateStream(ctx, req, "stream_blocked", func(q *commodoredb.Queries, stream commodoredb.GetOperatorStreamByIDRow, reason, actor string, response *commodorepb.AdminStreamModerationResponse) error {
		inserted, err := q.InsertStreamOperatorBlock(ctx, commodoredb.InsertStreamOperatorBlockParams{
			StreamID: stream.ID, TenantID: stream.TenantID, Reason: reason, BlockedBy: actor,
		})
		if err != nil {
			return txStatus(status.Error(codes.Internal, "failed to block stream"), err)
		}
		response.Blocked, response.Changed = true, inserted > 0
		if inserted > 0 {
			if err = q.EnqueueLiveStreamAuthorityRefresh(ctx, commodoredb.EnqueueLiveStreamAuthorityRefreshParams{
				StreamID: stream.ID, TenantID: stream.TenantID, Reason: operatorBlockedRevision,
			}); err != nil {
				return txStatus(status.Error(codes.Internal, "failed to queue stream authority"), err)
			}
		}
		requested, err := operatorStopIngestTx(ctx, q, stream, true)
		response.IngestStopRequested = requested
		return err
	})
}

// AdminUnblockStream lifts an operator block.
func (s *CommodoreServer) AdminUnblockStream(ctx context.Context, req *commodorepb.AdminStreamModerationRequest) (*commodorepb.AdminStreamModerationResponse, error) {
	return s.moderateStream(ctx, req, "stream_unblocked", func(q *commodoredb.Queries, stream commodoredb.GetOperatorStreamByIDRow, _, _ string, response *commodorepb.AdminStreamModerationResponse) error {
		deleted, err := q.DeleteStreamOperatorBlock(ctx, commodoredb.DeleteStreamOperatorBlockParams{StreamID: stream.ID, TenantID: stream.TenantID})
		if err != nil {
			return txStatus(status.Error(codes.Internal, "failed to unblock stream"), err)
		}
		response.Blocked, response.Changed = false, deleted > 0
		if deleted > 0 {
			if err = q.EnqueueLiveStreamAuthorityRefresh(ctx, commodoredb.EnqueueLiveStreamAuthorityRefreshParams{
				StreamID: stream.ID, TenantID: stream.TenantID, Reason: "operator_unblocked",
			}); err != nil {
				return txStatus(status.Error(codes.Internal, "failed to queue stream authority"), err)
			}
		}
		return nil
	})
}

// AdminInspectStream returns any tenant's stream with its moderation state and
// thumbnail links that Chandler serves to operators even while it withholds
// them from the public.
func (s *CommodoreServer) AdminInspectStream(ctx context.Context, req *commodorepb.AdminInspectStreamRequest) (*commodorepb.AdminInspectStreamResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	stream, err := resolveOperatorStream(ctx, commodoredb.New(s.db), req.GetStream())
	if err != nil {
		var wrapped *txStatusError
		if errors.As(err, &wrapped) {
			return nil, wrapped.status
		}
		return nil, err
	}
	response := &commodorepb.AdminInspectStreamResponse{
		StreamId: stream.ID, TenantId: stream.TenantID, UserId: stream.UserID, Title: stream.Title,
		InternalName: stream.InternalName, PlaybackId: stream.PlaybackID, IngestMode: stream.IngestMode,
		ActiveIngestClusterId: stream.ActiveIngestClusterID, LastIngestClusterId: stream.LastIngestClusterID,
		TenantSuspended: stream.TenantSuspended, Blocked: stream.BlockedAt.Valid,
		BlockReason: stream.BlockReason, BlockedBy: stream.BlockedBy,
	}
	if stream.ActiveIngestClusterUpdatedAt.Valid {
		response.ActiveIngestUpdatedAt = timestamppb.New(stream.ActiveIngestClusterUpdatedAt.Time)
	}
	if stream.CreatedAt.Valid {
		response.CreatedAt = timestamppb.New(stream.CreatedAt.Time)
	}
	if stream.BlockedAt.Valid {
		response.BlockedAt = timestamppb.New(stream.BlockedAt.Time)
	}
	cluster := stream.ActiveIngestClusterID
	if cluster == "" {
		cluster = stream.LastIngestClusterID
	}
	if s.clusterURLs != nil && cluster != "" {
		if assets := s.clusterURLs.BuildThumbnailAssets(cluster, stream.ID); assets != nil {
			expiresAt := time.Now().Add(assetview.TTL)
			grant := assetview.Sign(s.assetViewToken, stream.ID, expiresAt)
			response.PosterUrl = assetview.AppendTo(assets.GetPosterUrl(), grant)
			response.SpriteJpgUrl = assetview.AppendTo(assets.GetSpriteJpgUrl(), grant)
			response.SpriteVttUrl = assetview.AppendTo(assets.GetSpriteVttUrl(), grant)
			if grant != "" {
				response.ThumbnailUrlsExpireAt = timestamppb.New(time.Unix(expiresAt.Unix(), 0))
			}
		}
	}
	return response, nil
}

// ListWithheldAssetKeys returns the thumbnail asset keys Chandler must not
// serve publicly. Service credentials only.
func (s *CommodoreServer) ListWithheldAssetKeys(ctx context.Context, _ *commodorepb.ListWithheldAssetKeysRequest) (*commodorepb.ListWithheldAssetKeysResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "service authentication required")
	}
	keys, err := commodoredb.New(s.db).ListWithheldAssetKeys(ctx)
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "list_withheld_asset_keys"), err,
			"Failed to list withheld asset keys", status.Error(codes.Unavailable, "withheld asset keys unavailable"))
	}
	return &commodorepb.ListWithheldAssetKeysResponse{AssetKeys: keys}, nil
}
