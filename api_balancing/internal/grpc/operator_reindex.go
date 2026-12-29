package grpc

import (
	"context"
	"database/sql"
	"errors"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/jobs"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *FoghornGRPCServer) ReindexAsset(ctx context.Context, req *foghornpb.ReindexAssetRequest) (*foghornpb.ReindexAssetResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(req.GetTenantId())
	hash := req.GetArtifactHash()
	if err != nil || len(hash) > 32 || !assetKeyComponent(hash) {
		return nil, status.Error(codes.InvalidArgument, "invalid tenant or asset hash")
	}
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "database not configured")
	}
	asset, err := foghorndb.New(s.db).GetInspectedAsset(ctx, foghorndb.GetInspectedAssetParams{TenantID: tenant.String(), ArtifactHash: hash})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "asset was not found on this cell")
	}
	if err != nil {
		return nil, s.mediaIndexDiagnosisError(err, "read asset")
	}
	localBackend := s.localBackendID()
	if asset.Status != "ready" || asset.SyncStatus != "synced" || asset.SyncObjectKey == "" || asset.FederatedPointer ||
		localBackend == "" || asset.BackendID != localBackend || (asset.ArtifactType != "vod" && asset.ArtifactType != "clip") {
		return nil, status.Error(codes.FailedPrecondition, "reindex requires a ready clip, VOD, or chapter on this storage backend")
	}
	version := state.DefaultManager().MediaIndexVersions()[asset.OriginClusterID][asset.Format]
	if version <= 0 {
		return nil, status.Error(codes.FailedPrecondition, "no healthy processing node reported an index version for this format")
	}
	result := &foghornpb.ReindexAssetResponse{ArtifactHash: hash, RequiredIndexVersion: version}
	var invalidate bool
	result.Status, invalidate = reindexPlan(asset, version, req.GetForce())
	if result.Status == "current" {
		return result, nil
	}
	if invalidate {
		rows, invErr := foghorndb.New(s.db).InvalidateStoredMediaIndex(ctx, foghorndb.InvalidateStoredMediaIndexParams{ArtifactHash: hash, TenantID: tenant.String()})
		if invErr != nil {
			return nil, s.mediaIndexDiagnosisError(invErr, "invalidate stored index")
		}
		if rows != 1 {
			return nil, status.Error(codes.FailedPrecondition, "the asset changed while its index rebuild was requested; retry")
		}
	}
	if err = jobs.QueueIndexJob(ctx, s.db, tenant.String(), hash, asset.ArtifactType, asset.Format, version, inspectedIndexJobMedia(asset), req.GetForce(), ""); err != nil {
		return nil, s.mediaIndexDiagnosisError(err, "queue index job")
	}
	s.logger.WithFields(logging.Fields{"actor_user_id": ctxkeys.GetUserID(ctx), "tenant_id": tenant.String(),
		"artifact_hash": hash, "index_version": version, "force": req.GetForce(), "stored_index_invalidated": invalidate}).Info("Operator requested an asset index rebuild")
	return result, nil
}

// inspectedIndexJobMedia is the stored media an index job of the inspected asset indexes.
func inspectedIndexJobMedia(asset foghorndb.GetInspectedAssetRow) jobs.IndexJobMedia {
	key := asset.ActiveObjectKey
	if key == "" {
		key = asset.SyncObjectKey
	}
	return jobs.IndexJobMedia{Key: key, SizeBytes: asset.SizeBytes.Int64}
}

// reindexPlan decides an operator's index rebuild request: "current" leaves the stored index alone,
// "queued" queues an index job. A forced rebuild replaces any stored index, whatever its version, so
// that index is invalidated first.
func reindexPlan(asset foghorndb.GetInspectedAssetRow, version int64, force bool) (status string, invalidate bool) {
	stored := asset.DtshSynced && asset.DtshVersion.Valid
	if !force && stored && asset.DtshVersion.Int64 >= version {
		return "current", false
	}
	return "queued", force && asset.DtshSynced
}
