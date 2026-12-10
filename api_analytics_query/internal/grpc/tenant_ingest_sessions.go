package grpc

import (
	"context"
	"strings"
	"time"

	"frameworks/api_analytics_query/internal/database/periscopequerydb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	tenantIngestSessionsDefaultLimit = 500
	tenantIngestSessionsMaxLimit     = 5000
)

// ListTenantIngestSessions reads one tenant's ingest starts and projected
// session ends since the asked time. A start's source address is the
// publisher host the edge put in its PUSH_REWRITE trigger, kept in the event
// payload; stream keys never reach stream_event_log. It only reads.
func (s *PeriscopeServer) ListTenantIngestSessions(ctx context.Context, req *pb.ListTenantIngestSessionsRequest) (*pb.ListTenantIngestSessionsResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
			return nil, err
		}
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil || tenant == uuid.Nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a tenant UUID")
	}
	since := time.Now().Add(-7 * 24 * time.Hour)
	if req.GetSince() != nil {
		since = req.GetSince().AsTime()
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = tenantIngestSessionsDefaultLimit
	}
	limit = min(limit, tenantIngestSessionsMaxLimit)
	tenantID := tenant.String()
	resp := &pb.ListTenantIngestSessionsResponse{TenantId: tenantID, Since: timestamppb.New(since)}

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, `
		SELECT timestamp, toString(stream_id), internal_name, node_id, cluster_id,
			ifNull(protocol, ''), JSONExtractString(event_data, 'hostname'),
			ifNull(toString(country_code), ''), ifNull(city, '')
		FROM periscope.stream_event_log
		WHERE tenant_id = ? AND event_type = 'stream_start' AND timestamp >= ?
		ORDER BY timestamp DESC, event_id
		LIMIT ?`, tenantID, since.UTC(), limit+1)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read ingest starts: %v", err)
	}
	for rows.Next() {
		start := &pb.TenantIngestStart{}
		var at time.Time
		if scanErr := rows.Scan(&at, &start.StreamId, &start.StreamName, &start.NodeId, &start.ClusterId,
			&start.Protocol, &start.SourceAddress, &start.CountryCode, &start.City); scanErr != nil {
			_ = rows.Close()
			return nil, status.Errorf(codes.Internal, "read ingest starts: %v", scanErr)
		}
		start.StartedAt = timestamppb.New(at)
		resp.Starts = append(resp.Starts, start)
	}
	if err = closeRows(rows); err != nil {
		return nil, status.Errorf(codes.Internal, "read ingest starts: %v", err)
	}
	if len(resp.Starts) > limit {
		resp.Starts, resp.StartsTruncated = resp.Starts[:limit], true
	}

	rows, err = periscopequerydb.Query(ctx, s.clickhouse, `
		SELECT toString(stream_id), argMax(stream_name, projection_version_ms), node_id,
			argMax(cluster_id, projection_version_ms),
			argMax(source_started_at_ms, projection_version_ms),
			argMax(source_ended_at_ms, projection_version_ms) AS ended_ms,
			argMax(closed_reason, projection_version_ms),
			argMax(downloaded_bytes, projection_version_ms),
			argMax(uploaded_bytes, projection_version_ms)
		FROM periscope.stream_sessions_final
		WHERE tenant_id = ? AND projection_version_ms >= ?
		GROUP BY node_id, stream_id, source_event_id
		ORDER BY ended_ms DESC, node_id, stream_id, source_event_id
		LIMIT ?`, tenantID, since.UnixMilli(), limit+1)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read ingest ends: %v", err)
	}
	for rows.Next() {
		end := &pb.TenantIngestEnd{}
		var startedMS, endedMS int64
		if scanErr := rows.Scan(&end.StreamId, &end.StreamName, &end.NodeId, &end.ClusterId, &startedMS, &endedMS,
			&end.ClosedReason, &end.DownloadedBytes, &end.UploadedBytes); scanErr != nil {
			_ = rows.Close()
			return nil, status.Errorf(codes.Internal, "read ingest ends: %v", scanErr)
		}
		end.StartedAt = timestamppb.New(time.UnixMilli(startedMS))
		end.EndedAt = timestamppb.New(time.UnixMilli(endedMS))
		resp.Ends = append(resp.Ends, end)
	}
	if err = closeRows(rows); err != nil {
		return nil, status.Errorf(codes.Internal, "read ingest ends: %v", err)
	}
	if len(resp.Ends) > limit {
		resp.Ends, resp.EndsTruncated = resp.Ends[:limit], true
	}
	return resp, nil
}
