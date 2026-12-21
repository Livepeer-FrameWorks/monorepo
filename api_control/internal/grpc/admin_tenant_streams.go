package grpc

import (
	"context"
	"fmt"
	"strings"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// AdminListTenantStreams pages one tenant's streams with their recorded ingest
// claims for operator support tooling. The query selects no stream key or
// source credential, so none can reach the response. Only platform-operator
// JWTs may call it; the CLI records the access through
// AdminRecordDiagnosticRead before it reads.
func (s *CommodoreServer) AdminListTenantStreams(ctx context.Context, req *commodorepb.AdminListTenantStreamsRequest) (*commodorepb.AdminListTenantStreamsResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	limit := req.GetLimit()
	if limit == 0 {
		limit = tenantUserPageDefault
	}
	if limit < 1 || limit > tenantUserPageMax {
		return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("limit must be 1..%d", tenantUserPageMax))
	}
	after := strings.TrimSpace(req.GetAfterStreamId())
	if after != "" {
		afterID, parseErr := uuid.Parse(after)
		if parseErr != nil {
			return nil, status.Error(codes.InvalidArgument, "after_stream_id must be a UUID")
		}
		after = afterID.String()
	}
	tenantID := tenant.String()
	rows, err := commodoredb.New(s.db).ListTenantStreamSupportPage(ctx, commodoredb.ListTenantStreamSupportPageParams{TenantID: tenantID, AfterID: after, RowLimit: limit + 1})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list tenant streams: %v", err)
	}
	out := &commodorepb.AdminListTenantStreamsResponse{TenantId: tenantID, HasMore: len(rows) > int(limit)}
	if out.HasMore {
		rows = rows[:limit]
	}
	for _, row := range rows {
		entry := &commodorepb.TenantStreamEntry{
			StreamId: row.ID, InternalName: row.InternalName, Title: row.Title, PlaybackId: row.PlaybackID,
			IngestMode: row.IngestMode, ActiveClusterId: row.ActiveClusterID, LastClusterId: row.LastClusterID,
			NodeId: row.NodeID, ClaimUpdatedAt: row.ClaimUpdatedAt,
			RecordingEnabled: row.RecordingEnabled, DvrChapterMode: row.DvrChapterMode, AlwaysOn: row.AlwaysOn,
			OperatorBlocked: row.OperatorBlocked,
		}
		if row.CreatedAt.Valid {
			entry.CreatedAt = timestamppb.New(row.CreatedAt.Time)
		}
		out.Streams = append(out.Streams, entry)
	}
	return out, nil
}
