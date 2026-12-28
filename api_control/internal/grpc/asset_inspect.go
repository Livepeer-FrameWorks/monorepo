package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvr"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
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
		return s.resolveDeletedAsset(ctx, id)
	case 1:
		a := rows[0]
		return &commodorepb.AdminResolveAssetResponse{
			TenantId: a.TenantID, ArtifactHash: a.ArtifactHash, ArtifactType: a.ArtifactType,
			OriginClusterId: a.OriginClusterID, PlaybackId: a.PlaybackID, DvrHash: a.DvrHash, ChapterId: a.ChapterID,
			DownloadName: s.operatorDownloadName(ctx, a.TenantID, a.ArtifactHash, a.ArtifactType),
		}, nil
	default:
		return nil, status.Error(codes.FailedPrecondition, "asset identifier matches multiple catalog entries")
	}
}

// operatorDownloadName names an operator download the way the owner's own
// download is named. Naming never blocks the identity lookup: a failed read
// leaves Foghorn to name the file by media kind.
func (s *CommodoreServer) operatorDownloadName(ctx context.Context, tenantID, hash, kind string) *sharedpb.MediaDownloadName {
	if kind != "clip" && kind != "chapter" && kind != "vod" {
		return nil
	}
	row, err := commodoredb.New(s.db).ResolveMediaDownloadTarget(ctx, commodoredb.ResolveMediaDownloadTargetParams{Identifier: hash, TenantID: tenantID})
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.logger.WithError(err).Warn("Resolve operator download name failed")
		}
		return nil
	}
	return mediaDownloadName(row)
}

// resolveDeletedAsset finds an asset whose catalog entry went with its deletion.
func (s *CommodoreServer) resolveDeletedAsset(ctx context.Context, id string) (*commodorepb.AdminResolveAssetResponse, error) {
	chapterHash := dvr.ChapterArtifactHash(id)
	var rows []commodoredb.ResolveDeletedAssetIdentityRow
	if err := s.retryPostgres(ctx, func() error {
		var err error
		rows, err = commodoredb.New(s.db).ResolveDeletedAssetIdentity(ctx, commodoredb.ResolveDeletedAssetIdentityParams{Identifier: id, ChapterArtifactHash: chapterHash})
		return err
	}); err != nil {
		s.logger.WithError(err).Error("Resolve deleted asset identity failed")
		return nil, status.Error(codes.Internal, "could not resolve asset identity")
	}
	switch len(rows) {
	case 0:
		return nil, status.Error(codes.NotFound, "asset identifier is absent from the media catalog; a deleted asset is found by its artifact hash or chapter ID, not by its playback ID")
	case 1:
		a := rows[0]
		resp := &commodorepb.AdminResolveAssetResponse{
			TenantId: a.TenantID, ArtifactHash: a.ArtifactHash, ArtifactType: a.Kind,
			OriginClusterId: a.OriginClusterID, DeletedAt: timestamppb.New(a.DeletedAt),
		}
		if a.ArtifactHash == chapterHash {
			resp.ArtifactType, resp.ChapterId = "chapter", id
		}
		return resp, nil
	default:
		return nil, status.Error(codes.FailedPrecondition, "asset identifier matches multiple deleted assets")
	}
}
