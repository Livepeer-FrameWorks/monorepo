package grpc

import (
	"context"
	"strings"
	"unicode"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *CommodoreServer) AdminResolveAsset(ctx context.Context, req *commodorepb.AdminResolveAssetRequest) (*commodorepb.AdminResolveAssetResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(req.GetIdentifier())
	if id == "" || len(id) > 32 || strings.ContainsFunc(id, unicode.IsControl) {
		return nil, status.Error(codes.InvalidArgument, "invalid asset identifier")
	}
	var rows []commodoredb.ResolveOperatorAssetIdentityRow
	if err := s.retryPostgres(ctx, func() error {
		var err error
		rows, err = commodoredb.New(s.db).ResolveOperatorAssetIdentity(ctx, id)
		return err
	}); err != nil {
		s.logger.WithError(err).Error("Resolve operator asset identity failed")
		return nil, status.Error(codes.Internal, "could not resolve asset identity")
	}
	switch len(rows) {
	case 0:
		return nil, status.Error(codes.NotFound, "asset identifier is absent from the media catalog")
	case 1:
		a := rows[0]
		return &commodorepb.AdminResolveAssetResponse{
			TenantId: a.TenantID, ArtifactHash: a.ArtifactHash, ArtifactType: a.ArtifactType,
			OriginClusterId: a.OriginClusterID, PlaybackId: a.PlaybackID, DvrHash: a.DvrHash, ChapterId: a.ChapterID,
		}, nil
	default:
		return nil, status.Error(codes.FailedPrecondition, "asset identifier matches multiple catalog entries")
	}
}
