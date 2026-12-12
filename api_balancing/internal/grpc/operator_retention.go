package grpc

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *FoghornGRPCServer) RetainAsset(ctx context.Context, req *foghornpb.RetainAssetRequest) (*foghornpb.RetainAssetResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	actor := ctxkeys.GetUserID(ctx)
	tenant, err := uuid.Parse(req.GetTenantId())
	hash := req.GetArtifactHash()
	if err != nil || len(hash) > 32 || !assetKeyComponent(hash) {
		return nil, status.Error(codes.InvalidArgument, "invalid tenant or artifact hash")
	}
	if req.GetUntil().CheckValid() != nil {
		return nil, status.Error(codes.InvalidArgument, "a valid retention deadline is required")
	}
	until := req.GetUntil().AsTime().Truncate(time.Microsecond)
	if !until.After(time.Now()) {
		return nil, status.Error(codes.InvalidArgument, "retention deadline must be in the future")
	}
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "database not configured")
	}
	var response *foghornpb.RetainAssetResponse
	err = database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		var applyErr error
		response, applyErr = retainAssetTx(ctx, foghorndb.New(tx), tenant.String(), actor, hash, until)
		return applyErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.FailedPrecondition, "asset or its DVR parent is unavailable for retention on this cell")
	}
	if err != nil {
		s.logger.WithError(err).Error("Could not apply operator retention")
		return nil, status.Error(codes.Internal, "could not apply support retention")
	}
	return response, nil
}

func retainAssetTx(ctx context.Context, q *foghorndb.Queries, tenant, actor, hash string, until time.Time) (*foghornpb.RetainAssetResponse, error) {
	root, err := q.GetOperatorRetentionRoot(ctx, foghorndb.GetOperatorRetentionRootParams{TenantID: tenant, ArtifactHash: hash})
	if err != nil {
		return nil, err
	}
	// DVR cascade also locks the parent first. If automated expiry won, the
	// finalized-state check fails and the transaction leaves both rows alone.
	current, err := q.LockOperatorRetentionArtifact(ctx, foghorndb.LockOperatorRetentionArtifactParams{TenantID: tenant, ArtifactHash: root.RootHash})
	if err != nil {
		return nil, err
	}
	if root.RootHash != hash {
		current, err = q.LockOperatorRetentionArtifact(ctx, foghorndb.LockOperatorRetentionArtifactParams{TenantID: tenant, ArtifactHash: hash})
		if err != nil {
			return nil, err
		}
	}
	updated, err := q.ExtendOperatorRetainedArtifact(ctx, foghorndb.ExtendOperatorRetainedArtifactParams{TenantID: tenant, ArtifactHash: root.RootHash, RetainUntil: until})
	if err != nil {
		return nil, err
	}
	response := &foghornpb.RetainAssetResponse{ArtifactHash: hash, Changed: updated > 0}
	switch {
	case root.RootHash != hash:
		response.ParentDvrHash = root.RootHash
		updated, err = q.ExtendOperatorRetainedArtifact(ctx, foghorndb.ExtendOperatorRetainedArtifactParams{TenantID: tenant, ArtifactHash: hash, RetainUntil: until})
	case root.ArtifactType == "dvr":
		updated, err = q.ExtendOperatorRetainedDVRChapters(ctx, foghorndb.ExtendOperatorRetainedDVRChaptersParams{TenantID: tenant, DvrHash: hash, RetainUntil: until})
		response.ChaptersExtended = updated
	}
	if err != nil {
		return nil, err
	}
	response.Changed = response.Changed || updated > 0
	if response.Changed {
		if err = q.RecordOperatorRetentionAudit(ctx, foghorndb.RecordOperatorRetentionAuditParams{
			TenantID: tenant, ActorUserID: actor, ArtifactHash: hash, RootArtifactHash: root.RootHash, RequestedUntil: until,
		}); err != nil {
			return nil, err
		}
	}
	if current.Valid && current.Time.After(until) {
		until = current.Time
	}
	response.OperatorRetainUntil = timestamppb.New(until)
	return response, nil
}
