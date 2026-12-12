package grpc

import (
	"context"
	"strings"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const tenantExportCatalogPage = 500

func (s *CommodoreServer) AdminListTenantMediaCatalog(ctx context.Context, req *commodorepb.AdminListTenantMediaCatalogRequest) (*commodorepb.AdminListTenantMediaCatalogResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(req.GetTenantId())
	after := req.GetAfterHash()
	if err != nil || len(after) > 32 || strings.ContainsRune(after, 0) {
		return nil, status.Error(codes.InvalidArgument, "invalid tenant or media cursor")
	}
	var rows []commodoredb.ListOperatorTenantMediaCatalogRow
	err = s.retryPostgres(ctx, func() error {
		var queryErr error
		rows, queryErr = commodoredb.New(s.db).ListOperatorTenantMediaCatalog(ctx, commodoredb.ListOperatorTenantMediaCatalogParams{TenantID: tenant.String(), AfterHash: after})
		return queryErr
	})
	if err != nil {
		return nil, status.Error(codes.Internal, "could not list tenant media catalog")
	}
	response := &commodorepb.AdminListTenantMediaCatalogResponse{}
	if len(rows) > tenantExportCatalogPage {
		rows = rows[:tenantExportCatalogPage]
		response.NextHash = rows[len(rows)-1].ArtifactHash
	}
	for _, row := range rows {
		response.Entries = append(response.Entries, &commodorepb.TenantMediaCatalogEntry{
			ArtifactHash: row.ArtifactHash, ArtifactType: row.ArtifactType, PlaybackId: row.PlaybackID,
			DvrHash: row.DvrHash, ChapterId: row.ChapterID,
		})
	}
	return response, nil
}
