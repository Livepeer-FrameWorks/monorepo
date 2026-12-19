package grpc

import (
	"context"
	"time"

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
	grant, err := s.issueAssetDownload(ctx, tenant.String(), hash, req.GetName(), time.Duration(seconds)*time.Second, false)
	if err != nil {
		return nil, err
	}
	s.logger.WithFields(logging.Fields{"actor_user_id": ctxkeys.GetUserID(ctx), "tenant_id": tenant.String(),
		"artifact_hash": hash, "expires_at": grant.expiresAt.UTC()}).Info("Operator issued asset download grant")
	return &foghornpb.ShareAssetResponse{DownloadUrl: grant.url, ExpiresAt: timestamppb.New(grant.expiresAt), SizeBytes: grant.sizeBytes, Filename: grant.filename}, nil
}
