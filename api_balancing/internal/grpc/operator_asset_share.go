package grpc

import (
	"context"
	"database/sql"
	"errors"
	"path"
	"strings"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *FoghornGRPCServer) ShareAsset(ctx context.Context, req *foghornpb.ShareAssetRequest) (*foghornpb.ShareAssetResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(req.GetTenantId())
	hash := req.GetArtifactHash()
	seconds := req.GetExpiresSeconds()
	if err != nil || len(hash) > 32 || !assetKeyComponent(hash) || seconds < 1 || seconds > 7*24*60*60 {
		return nil, status.Error(codes.InvalidArgument, "invalid tenant, asset hash, or grant lifetime (maximum 7 days)")
	}
	lister, listOK := s.s3Client.(assetObjectLister)
	signer, signOK := s.s3Client.(originalPresigner)
	if s.db == nil || !listOK || !signOK {
		return nil, status.Error(codes.Unavailable, "media storage unavailable")
	}
	asset, err := foghorndb.New(s.db).GetInspectedAsset(ctx, foghorndb.GetInspectedAssetParams{TenantID: tenant.String(), ArtifactHash: hash})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "asset was not found on this cell")
	}
	if err != nil {
		return nil, s.assetInspectionError(err)
	}
	if asset.Status != "ready" || asset.SyncStatus != "synced" || asset.FederatedPointer ||
		(asset.ArtifactType != "vod" && asset.ArtifactType != "clip" && asset.ArtifactType != "chapter") {
		return nil, status.Error(codes.FailedPrecondition, "download requires a ready, stored VOD, clip, or chapter")
	}
	if err = requireOriginalBackend(asset.BackendID, s.localBackendID()); err != nil {
		return nil, status.Error(codes.FailedPrecondition, "asset storage backend mismatch")
	}
	info := &foghornpb.InspectAssetResponse{ActiveObjectKey: asset.ActiveObjectKey}
	populateInspectedStoragePointers(info, asset, lister)
	key := info.GetActiveObjectKey()
	prefix := inspectedAssetPrefix(tenant.String(), asset)
	if relative, within := strings.CutPrefix(key, prefix); prefix == "" || !within || !assetKeyComponent(relative) {
		return nil, status.Error(codes.FailedPrecondition, "no verified media object for this asset")
	}
	exists, size, _, err := s.s3Client.HeadObjectInfo(ctx, key)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "could not verify media object")
	}
	if !exists || size <= 0 {
		return nil, status.Error(codes.FailedPrecondition, "active media object is missing or empty")
	}
	filename := path.Base(artifacts.CanonicalObjectKey(key))
	validFor := time.Duration(seconds) * time.Second
	expires := time.Now().Add(validFor)
	raw, err := signer.GeneratePresignedGETAttachment(ctx, key, filename, validFor)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "could not issue media download")
	}
	s.logger.WithFields(logging.Fields{"actor_user_id": ctxkeys.GetUserID(ctx), "tenant_id": tenant.String(),
		"artifact_hash": hash, "expires_at": expires.UTC()}).Info("Operator issued asset download grant")
	return &foghornpb.ShareAssetResponse{DownloadUrl: raw, ExpiresAt: timestamppb.New(expires), SizeBytes: size, Filename: filename}, nil
}
