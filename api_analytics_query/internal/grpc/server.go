package grpc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"frameworks/api_analytics_query/internal/database/periscopequerydb"
	"frameworks/api_analytics_query/internal/metrics"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/capacity"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	dbqueries "github.com/Livepeer-FrameWorks/monorepo/pkg/database/queries"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingestsession"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pagination"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"

	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// PeriscopeServer implements all Periscope gRPC services
// Analytics queries use ClickHouse. PostgreSQL is used only for durable
// delegated API-token replay consumption at the authentication boundary.
type PeriscopeServer struct {
	periscopepb.UnimplementedStreamAnalyticsServiceServer
	periscopepb.UnimplementedViewerAnalyticsServiceServer
	periscopepb.UnimplementedTrackAnalyticsServiceServer
	periscopepb.UnimplementedConnectionAnalyticsServiceServer
	periscopepb.UnimplementedNodeAnalyticsServiceServer
	periscopepb.UnimplementedRoutingAnalyticsServiceServer
	periscopepb.UnimplementedFederationAnalyticsServiceServer
	periscopepb.UnimplementedPlatformAnalyticsServiceServer
	periscopepb.UnimplementedClipAnalyticsServiceServer
	periscopepb.UnimplementedAggregatedAnalyticsServiceServer
	periscopepb.UnimplementedOrchestratorAnalyticsServiceServer
	periscopepb.UnimplementedNetworkObservationServiceServer

	clickhouse       database.ClickHouseConn
	postgres         *sql.DB
	clusterOwnership ClusterOwnership
	confirmErasure   erasureserver.Confirm
	logger           logging.Logger
	metrics          *metrics.Metrics
}

// NewPeriscopeServer creates a new Periscope gRPC server
func NewPeriscopeServer(clickhouse database.ClickHouseConn, logger logging.Logger) *PeriscopeServer {
	return &PeriscopeServer{
		clickhouse: clickhouse,
		logger:     logger,
	}
}

// parseEventPayload parses event_data JSON string into a protobuf Struct
func parseEventPayload(eventData string) *structpb.Struct {
	if eventData == "" {
		return nil
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(eventData), &data); err != nil {
		return nil
	}
	s, err := structpb.NewStruct(data)
	if err != nil {
		return nil
	}
	return s
}

// requireTenantID extracts tenant_id from request or context.
// Only a platform-operator session may name a tenant other than its own; for
// every other authenticated tenant the request payload cannot override it.
// RequestTenantInterceptor has already refused a user token without a tenant
// that names one, so a request tenant is taken as is from service calls only.
func requireTenantID(ctx context.Context, reqTenantID string) (string, error) {
	if middleware.IsOperatorSession(ctx) && reqTenantID != "" {
		return reqTenantID, nil
	}
	ctxTenantID := middleware.GetTenantID(ctx)
	if ctxTenantID != "" {
		if reqTenantID != "" && reqTenantID != ctxTenantID {
			return "", status.Error(codes.PermissionDenied, "tenant_id mismatch")
		}
		return ctxTenantID, nil
	}
	if reqTenantID == "" {
		return "", status.Error(codes.InvalidArgument, "tenant_id required")
	}
	return reqTenantID, nil
}

// validateTimeRangeProto validates time range from proto message
func validateTimeRangeProto(tr *commonpb.TimeRange) (time.Time, time.Time, error) {
	if tr == nil {
		// Default to last 24 hours
		return time.Now().Add(-24 * time.Hour), time.Now(), nil
	}
	startTime := tr.Start.AsTime()
	endTime := tr.End.AsTime()
	if startTime.IsZero() {
		startTime = time.Now().Add(-24 * time.Hour)
	}
	if endTime.IsZero() {
		endTime = time.Now()
	}
	if endTime.Before(startTime) {
		return time.Time{}, time.Time{}, fmt.Errorf("end time must be after start time")
	}
	return startTime, endTime, nil
}

const clickhouseDefaultTimeout = 5 * time.Second

func withClickhouseTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, clickhouseDefaultTimeout)
}

// sanitizeFloat32 zeroes out NaN/Inf so the value can be marshaled via the
// non-null GraphQL contract. ClickHouse avg() over an empty window returns
// NaN; degenerate divisions can produce Inf.
func sanitizeFloat32(v float64) float32 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return float32(v)
}

// sanitizeFloat64 is the float64 variant of sanitizeFloat32.
func sanitizeFloat64(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// derefOrZero reads a scanned Nullable column into a non-optional proto field.
func derefOrZero[T any](v *T) T {
	if v == nil {
		var zero T
		return zero
	}
	return *v
}

func (s *PeriscopeServer) queryStreamRuntimeSummary(ctx context.Context, tenantID string, startTime, endTime time.Time) (float64, int32, int32, error) {
	var streamHours float64
	var peakConcurrent, totalStreams int32
	// stream_event_log is sorted by tenant and stream, so its reads name the live
	// streams they are joined to. A session is active when its start is
	// recorded, so its end is logged no earlier than that start. The margin
	// covers the spread between the replicas and edges that record both.
	err := periscopequerydb.QueryRow(ctx, s.clickhouse, `
		WITH live_sessions AS (
			SELECT stream_id, ifNull(started_at, updated_at) AS recorded_start
			FROM periscope.stream_state_current FINAL
			WHERE tenant_id = ? AND status = 'live'
		)
		SELECT
			COALESCE(sum(active_seconds) / 3600.0, 0) AS stream_hours,
			toInt32(COALESCE(max(peak_viewers), 0)) AS peak_concurrent,
			toInt32(COALESCE(uniqExact(stream_id), 0)) AS total_streams
		FROM (
			SELECT
				stream_id,
				toFloat64(active_seconds) AS active_seconds,
				toUInt32(peak_viewers) AS peak_viewers
			FROM periscope.stream_runtime_5m_v
			WHERE tenant_id = ?
			  AND window_start >= ?
			  AND window_start <  ?

			UNION ALL

			-- The ledger already holds a live session's runtime up to its last
			-- rebuild, so a live stream adds only the time after that coverage.
			SELECT
				stream_id,
				toFloat64(greatest(0, dateDiff('second', greatest(started_at, covered_until, ?), least(now(), ?)))) AS active_seconds,
				toUInt32(current_viewers) AS peak_viewers
			FROM (
				SELECT
					live.stream_id AS stream_id,
					live.current_viewers AS current_viewers,
					live.started_at AS started_at,
					maxIf(greatest(ledger.window_start, live.started_at) + toIntervalSecond(ledger.active_seconds),
						ledger.window_start >= toStartOfFiveMinute(live.started_at)) AS covered_until
				FROM (
				SELECT
					s.stream_id AS stream_id,
					s.current_viewers AS current_viewers,
					least(
						-- An unmatched join reads as the epoch, not NULL.
						ifNull(nullIf(min(e.timestamp), toDateTime(0)), if(ifNull(s.started_at, toDateTime(0)) > ifNull(last_end.ended_at, toDateTime(0)), ifNull(s.started_at, s.updated_at), s.updated_at)),
						if(ifNull(s.started_at, toDateTime(0)) > ifNull(last_end.ended_at, toDateTime(0)), ifNull(s.started_at, s.updated_at), s.updated_at)
					) AS started_at
				FROM periscope.stream_state_current AS s FINAL
				LEFT JOIN (
					SELECT stream_id, node_id, internal_name, max(timestamp) AS ended_at
					FROM periscope.stream_event_log
					WHERE tenant_id = ?
					  AND stream_id IN (SELECT stream_id FROM live_sessions)
					  AND event_type = 'stream_end'
					GROUP BY stream_id, node_id, internal_name
				) AS last_end
					ON last_end.stream_id = s.stream_id
				   AND last_end.node_id = s.node_id
				   AND last_end.internal_name = s.internal_name
				LEFT JOIN (
					SELECT tenant_id, stream_id, node_id, internal_name, timestamp, status, event_type
					FROM periscope.stream_event_log
					WHERE tenant_id = ?
					  AND stream_id IN (SELECT stream_id FROM live_sessions)
				) AS e
					ON e.tenant_id = s.tenant_id
				   AND e.stream_id = s.stream_id
				   AND e.node_id = s.node_id
				   AND e.internal_name = s.internal_name
				   AND e.timestamp > ifNull(last_end.ended_at, toDateTime(0))
				   AND e.status = 'live'
				   AND e.event_type IN ('stream_start', 'stream_lifecycle', 'stream_buffer', 'track_list_update')
				WHERE s.tenant_id = ?
				  AND s.status = 'live'
				  -- A report that arrived after its push session's end leaves the
				  -- state live without a live session.
				  AND (s.ingest_session_id = '' OR `+ingestsession.EndEventIDSQL("s.ingest_session_id")+` NOT IN (
					SELECT event_id FROM periscope.stream_event_log
					WHERE tenant_id = ?
					  AND stream_id IN (SELECT stream_id FROM live_sessions)
					  AND timestamp >= (SELECT min(recorded_start) FROM live_sessions) - INTERVAL 25 HOUR
					  AND event_type = 'stream_end'
				  ))
				GROUP BY s.stream_id, s.current_viewers, s.started_at, s.updated_at, last_end.ended_at
				) AS live
				LEFT JOIN (
					SELECT stream_id, window_start, active_seconds
					FROM periscope.stream_runtime_5m_v
					WHERE tenant_id = ?
					  AND window_start >= ? - INTERVAL 5 MINUTE
					  AND window_start <  ?
				) AS ledger
					ON ledger.stream_id = live.stream_id
				GROUP BY live.stream_id, live.current_viewers, live.started_at
			)
			WHERE started_at < ?
			  AND now() >= ?
		)
	`, tenantID, tenantID, startTime, endTime, startTime, endTime, tenantID, tenantID, tenantID, tenantID, tenantID, startTime, endTime, endTime, startTime).Scan(&streamHours, &peakConcurrent, &totalStreams)
	return streamHours, peakConcurrent, totalStreams, err
}

func wrapClickhouseError(err error, message string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return status.Error(codes.DeadlineExceeded, message)
	}
	if errors.Is(err, context.Canceled) {
		return status.Error(codes.Canceled, message)
	}
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) {
		return status.Error(codes.Unavailable, message)
	}
	var timeoutErr interface{ Timeout() bool }
	if errors.As(err, &timeoutErr) && timeoutErr.Timeout() {
		return status.Error(codes.DeadlineExceeded, message)
	}
	return status.Errorf(codes.Internal, "%s: %v", message, err)
}

// getCursorPagination extracts cursor pagination with defaults.
// Supports bidirectional pagination: forward (first/after) and backward (last/before).
func getCursorPagination(req *commonpb.CursorPaginationRequest) (*pagination.Params, error) {
	return pagination.Parse(req)
}

// buildCursorResponse creates a CursorPaginationResponse from results.
// resultsLen: length before trimming, limit: requested limit
// direction: pagination direction, totalCount: from COUNT query
func buildCursorResponse(resultsLen, limit int, direction pagination.Direction, totalCount int32, startCursor, endCursor string) *commonpb.CursorPaginationResponse {
	return pagination.BuildResponse(resultsLen, limit, direction, totalCount, startCursor, endCursor)
}

// buildKeysetConditionN returns a WHERE clause fragment for keyset pagination with N columns.
// Forward: (ts, cols...) < (cursor_ts, cursor_cols...) - fetches older items
// Backward: (ts, cols...) > (cursor_ts, cursor_cols...) - fetches newer items
func buildKeysetConditionN(params *pagination.Params, tsCol string, cols []string, cursorParts []string) (string, []any, error) {
	if params.Cursor == nil || len(cols) == 0 {
		return "", nil, nil
	}
	// If a cursor is provided, it must match the expected tuple length.
	// Otherwise pagination would silently restart from the beginning.
	if len(cols) != len(cursorParts) {
		return "", nil, status.Errorf(codes.InvalidArgument, "invalid cursor tuple: expected %d parts, got %d", len(cols), len(cursorParts))
	}

	allCols := append([]string{tsCol}, cols...)
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(allCols)), ", ")
	tuple := fmt.Sprintf("(%s)", strings.Join(allCols, ", "))

	args := make([]any, 0, len(allCols))
	args = append(args, params.Cursor.Timestamp)
	for _, part := range cursorParts {
		args = append(args, part)
	}

	if params.Direction == pagination.Backward {
		return fmt.Sprintf(" AND %s > (%s)", tuple, placeholders), args, nil
	}
	return fmt.Sprintf(" AND %s < (%s)", tuple, placeholders), args, nil
}

// buildOrderByN returns an ORDER BY clause for keyset pagination with N columns.
// Forward: DESC (newest first), Backward: ASC (oldest first, then reverse in Go)
func buildOrderByN(params *pagination.Params, tsCol string, cols []string) string {
	if len(cols) == 0 {
		return ""
	}

	allCols := append([]string{tsCol}, cols...)
	dir := "DESC"
	if params.Direction == pagination.Backward {
		dir = "ASC"
	}

	parts := make([]string, 0, len(allCols))
	for _, col := range allCols {
		parts = append(parts, fmt.Sprintf("%s %s", col, dir))
	}
	return " ORDER BY " + strings.Join(parts, ", ")
}

// buildKeysetCondition returns a WHERE clause fragment for keyset pagination.
// Forward: (ts, id) < (cursor_ts, cursor_id) - fetches older items
// Backward: (ts, id) > (cursor_ts, cursor_id) - fetches newer items
func buildKeysetCondition(params *pagination.Params, tsCol, idCol string) (string, []any) {
	if params.Cursor == nil {
		return "", nil
	}
	cond, args, err := buildKeysetConditionN(params, tsCol, []string{idCol}, []string{params.Cursor.ID})
	if err != nil {
		return "", nil
	}
	return cond, args
}

// buildOrderBy returns an ORDER BY clause for keyset pagination.
// Forward: DESC (newest first), Backward: ASC (oldest first, then reverse in Go)
func buildOrderBy(params *pagination.Params, tsCol, idCol string) string {
	return buildOrderByN(params, tsCol, []string{idCol})
}

// buildKeysetConditionSingle returns a WHERE clause fragment for single-column keyset pagination.
func buildKeysetConditionSingle(params *pagination.Params, col string) (string, []any) {
	if params.Cursor == nil {
		return "", nil
	}
	if params.Direction == pagination.Backward {
		return fmt.Sprintf(" AND %s > ?", col), []any{params.Cursor.Timestamp}
	}
	return fmt.Sprintf(" AND %s < ?", col), []any{params.Cursor.Timestamp}
}

// buildOrderBySingle returns an ORDER BY clause for single-column keyset pagination.
func buildOrderBySingle(params *pagination.Params, col string) string {
	if params.Direction == pagination.Backward {
		return fmt.Sprintf(" ORDER BY %s ASC", col)
	}
	return fmt.Sprintf(" ORDER BY %s DESC", col)
}

// clickhouseInterval maps a coarse interval token ("5m"/"15m"/"1h"/"1d") to a
// ClickHouse INTERVAL expression for toStartOfInterval bucketing. Unknown or empty
// tokens fall back to 5 minutes.
func clickhouseInterval(token string) string {
	switch token {
	case "15m":
		return "15 MINUTE"
	case "1h":
		return "1 HOUR"
	case "1d":
		return "1 DAY"
	default:
		return "5 MINUTE"
	}
}

type cursorCollisionKey struct {
	Timestamp time.Time
	ID        string
}

func (s *PeriscopeServer) logCursorCollisions(label string, keys []cursorCollisionKey) {
	if len(keys) < 2 {
		return
	}
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		if key.ID == "" || key.Timestamp.IsZero() {
			continue
		}
		cursorKey := fmt.Sprintf("%d:%s", key.Timestamp.UnixMilli(), key.ID)
		if _, ok := seen[cursorKey]; ok {
			s.logger.WithFields(logging.Fields{
				"cursor_key": cursorKey,
				"query":      label,
			}).Warn("Cursor collision detected")
			if s.metrics != nil && s.metrics.CursorCollisions != nil {
				s.metrics.CursorCollisions.WithLabelValues(label).Inc()
			}
			continue
		}
		seen[cursorKey] = struct{}{}
	}
}

// pendingCount is a COUNT query running beside its handler's main query.
type pendingCount struct {
	cancel context.CancelFunc
	done   chan struct{}
	total  int32
}

// countAsync starts a COUNT query beside the handler's main query, so a
// paginated answer costs the slower of the two instead of their sum. The
// handler defers Close right after the call: the query runs on the request
// context and never outlives the handler that started it.
func (s *PeriscopeServer) countAsync(ctx context.Context, query string, args ...any) *pendingCount {
	ctx, cancel := context.WithCancel(ctx)
	count := &pendingCount{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(count.done)
		if err := periscopequerydb.QueryRow(ctx, s.clickhouse, query, args...).Scan(&count.total); err != nil {
			count.total = 0
			if ctx.Err() == nil {
				s.logger.WithError(err).Info("Async count query failed")
			}
		}
	}()
	return count
}

// Total waits for the count and returns it, or 0 when the query failed.
func (c *pendingCount) Total() int32 {
	<-c.done
	return c.total
}

// Close cancels the count if it still runs and waits for it to end.
func (c *pendingCount) Close() {
	c.cancel()
	<-c.done
}

// ============================================================================
// StreamAnalyticsService Implementation
// ============================================================================

func (s *PeriscopeServer) GetStreamEvents(ctx context.Context, req *periscopepb.GetStreamEventsRequest) (*periscopepb.GetStreamEventsResponse, error) {
	return s.getStreamEvents(ctx, req, false)
}
func (s *PeriscopeServer) GetStreamRecordingEvents(ctx context.Context, req *periscopepb.GetStreamEventsRequest) (*periscopepb.GetStreamEventsResponse, error) {
	return s.getStreamEvents(ctx, req, true)
}
func (s *PeriscopeServer) getStreamEvents(ctx context.Context, req *periscopepb.GetStreamEventsRequest, recordingOnly bool) (*periscopepb.GetStreamEventsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	streamID := req.GetStreamId()
	if streamID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id required")
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}
	params.Limit = min(params.Limit, streamEventsMaxPageSize)

	query := `
		SELECT event_id, timestamp, event_type, status, node_id, event_data, stream_id,
		       buffer_state, has_issues, track_count, quality_tier,
		       primary_width, primary_height, primary_fps, primary_codec, primary_bitrate,
		       downloaded_bytes, uploaded_bytes, total_viewers, total_inputs, total_outputs, viewer_seconds,
		       request_url, protocol, latitude, longitude, location, country_code, city,
		       source_region, cluster_id, stream_origin_region, stream_origin_cluster_id, schema_version
		FROM periscope.stream_event_log
		WHERE tenant_id = ? AND stream_id = ? AND timestamp >= ? AND timestamp <= ?
		  AND event_type IN ('stream_lifecycle','stream_buffer','stream_end','stream_start','track_list_update','recording_refused','recording_active')
	`
	if recordingOnly {
		query += " AND event_type IN ('recording_refused','recording_active','stream_start','stream_end')"
	}
	args := []any{tenantID, streamID, startTime, endTime}

	// Add keyset pagination condition (direction-aware)
	keysetCond, keysetArgs := buildKeysetCondition(params, "timestamp", "event_id")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBy(params, "timestamp", "event_id")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var events []*periscopepb.StreamEvent
	for rows.Next() {
		var event periscopepb.StreamEvent
		var ts time.Time
		var eventData string
		var bufferState, qualityTier, primaryCodec, requestURL, protocol, location, countryCode, city *string
		var hasIssues *uint8
		var trackCount *uint16
		var primaryWidth, primaryHeight *uint16
		var primaryFps *float32
		var primaryBitrate *uint32
		var downloadedBytes, uploadedBytes, viewerSeconds *uint64
		var totalViewers *uint32
		var totalInputs, totalOutputs *uint16
		var latitude, longitude *float64
		var schemaVersion uint8
		// stream_end rows carry no status.
		var eventStatus *string

		err := rows.Scan(
			&event.EventId, &ts, &event.EventType, &eventStatus, &event.NodeId, &eventData, &event.StreamId,
			&bufferState, &hasIssues, &trackCount, &qualityTier,
			&primaryWidth, &primaryHeight, &primaryFps, &primaryCodec, &primaryBitrate,
			&downloadedBytes, &uploadedBytes, &totalViewers, &totalInputs, &totalOutputs, &viewerSeconds,
			&requestURL, &protocol, &latitude, &longitude, &location, &countryCode, &city,
			&event.SourceRegion, &event.SourceClusterId, &event.StreamOriginRegion, &event.StreamOriginClusterId, &schemaVersion,
		)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to scan stream event row")
			continue
		}
		event.Status = derefOrZero(eventStatus)

		event.Timestamp = timestamppb.New(ts)
		event.EventData = eventData
		// Parse event_data JSON into event_payload struct
		if eventData != "" {
			event.EventPayload = parseEventPayload(eventData)
		}

		event.BufferState = bufferState
		if hasIssues != nil {
			v := *hasIssues != 0
			event.HasIssues = &v
		}
		if trackCount != nil {
			v := int32(*trackCount)
			event.TrackCount = &v
		}
		event.QualityTier = qualityTier
		if primaryWidth != nil {
			v := int32(*primaryWidth)
			event.PrimaryWidth = &v
		}
		if primaryHeight != nil {
			v := int32(*primaryHeight)
			event.PrimaryHeight = &v
		}
		if primaryFps != nil {
			event.PrimaryFps = primaryFps
		}
		event.PrimaryCodec = primaryCodec
		if primaryBitrate != nil {
			v := int32(*primaryBitrate)
			event.PrimaryBitrate = &v
		}
		if downloadedBytes != nil {
			event.DownloadedBytes = downloadedBytes
		}
		if uploadedBytes != nil {
			event.UploadedBytes = uploadedBytes
		}
		if totalViewers != nil {
			v := *totalViewers
			event.TotalViewers = &v
		}
		if totalInputs != nil {
			v := int32(*totalInputs)
			event.TotalInputs = &v
		}
		if totalOutputs != nil {
			v := int32(*totalOutputs)
			event.TotalOutputs = &v
		}
		if viewerSeconds != nil {
			event.ViewerSeconds = viewerSeconds
		}
		event.RequestUrl = requestURL
		event.Protocol = protocol
		if latitude != nil {
			event.Latitude = latitude
		}
		if longitude != nil {
			event.Longitude = longitude
		}
		event.Location = location
		event.CountryCode = countryCode
		event.City = city
		event.SchemaVersion = int32(schemaVersion)

		events = append(events, &event)
	}

	resultsLen := len(events)
	pageLimit := params.Limit
	if resultsLen > pageLimit {
		events = events[:pageLimit]
	}
	// Rows are still in cursor order here, so a page cut by size keeps the
	// events nearest the cursor and the next page resumes after them.
	if kept := withinResponseBytes(events, streamEventsMaxResponseBytes); kept < len(events) {
		events = events[:kept]
		pageLimit = kept
		resultsLen = kept + 1
	}

	// Reverse for backward pagination
	if params.Direction == pagination.Backward {
		slices.Reverse(events)
	}

	collisionKeys := make([]cursorCollisionKey, 0, len(events))
	for _, event := range events {
		if event.Timestamp == nil {
			continue
		}
		collisionKeys = append(collisionKeys, cursorCollisionKey{
			Timestamp: event.Timestamp.AsTime(),
			ID:        event.EventId,
		})
	}
	s.logCursorCollisions("stream_events", collisionKeys)

	var total int32
	if err := periscopequerydb.QueryRow(ctx, s.clickhouse, `
		SELECT count(*) FROM periscope.stream_event_log
		WHERE tenant_id = ? AND stream_id = ? AND timestamp >= ? AND timestamp <= ?
		  AND event_type IN ('stream_lifecycle','stream_buffer','stream_end','stream_start','track_list_update','recording_refused','recording_active')
	`, tenantID, streamID, startTime, endTime).Scan(&total); err != nil {
		s.logger.WithError(err).Warn("Failed to get stream events total count")
	}

	var startCursor, endCursor string
	if len(events) > 0 {
		startCursor = pagination.EncodeCursor(events[0].Timestamp.AsTime(), events[0].EventId)
		endCursor = pagination.EncodeCursor(events[len(events)-1].Timestamp.AsTime(), events[len(events)-1].EventId)
	}

	return &periscopepb.GetStreamEventsResponse{
		Pagination: buildCursorResponse(resultsLen, pageLimit, params.Direction, total, startCursor, endCursor),
		Events:     events,
	}, nil
}

func (s *PeriscopeServer) GetBufferEvents(ctx context.Context, req *periscopepb.GetBufferEventsRequest) (*periscopepb.GetBufferEventsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	streamID := req.GetStreamId()
	if streamID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id required")
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	// stream_buffer events are stored in stream_event_log with event_type filter
	query := `
		SELECT event_id, timestamp, buffer_state, node_id, event_data
		FROM stream_event_log
		WHERE tenant_id = ? AND stream_id = ? AND event_type = 'stream_buffer'
			AND timestamp >= ? AND timestamp <= ?
	`
	args := []any{tenantID, streamID, startTime, endTime}

	keysetCond, keysetArgs := buildKeysetCondition(params, "timestamp", "event_id")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBy(params, "timestamp", "event_id")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var events []*periscopepb.BufferEvent
	for rows.Next() {
		var event periscopepb.BufferEvent
		var ts time.Time
		var eventData string
		var eventID uuid.UUID
		var bufferState *string

		err := rows.Scan(&eventID, &ts, &bufferState, &event.NodeId, &eventData)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to scan buffer event row")
			continue
		}

		event.EventId = eventID.String()
		event.Timestamp = timestamppb.New(ts)
		event.StreamId = streamID
		if bufferState != nil {
			event.Status = *bufferState
		}
		event.EventData = eventData
		if eventData != "" {
			event.EventPayload = parseEventPayload(eventData)
		}
		events = append(events, &event)
	}

	resultsLen := len(events)
	if resultsLen > params.Limit {
		events = events[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(events)
	}

	collisionKeys := make([]cursorCollisionKey, 0, len(events))
	for _, event := range events {
		if event.Timestamp == nil {
			continue
		}
		collisionKeys = append(collisionKeys, cursorCollisionKey{
			Timestamp: event.Timestamp.AsTime(),
			ID:        event.EventId,
		})
	}
	s.logCursorCollisions("buffer_events", collisionKeys)

	var total int32
	if err := periscopequerydb.QueryRow(ctx, s.clickhouse, `
		SELECT count(*) FROM stream_event_log
		WHERE tenant_id = ? AND stream_id = ? AND event_type = 'stream_buffer'
			AND timestamp >= ? AND timestamp <= ?
	`, tenantID, streamID, startTime, endTime).Scan(&total); err != nil {
		s.logger.WithError(err).Warn("Failed to get buffer events total count")
	}

	var startCursor, endCursor string
	if len(events) > 0 {
		startCursor = pagination.EncodeCursor(events[0].Timestamp.AsTime(), events[0].EventId)
		endCursor = pagination.EncodeCursor(events[len(events)-1].Timestamp.AsTime(), events[len(events)-1].EventId)
	}

	return &periscopepb.GetBufferEventsResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Events:     events,
	}, nil
}

func (s *PeriscopeServer) GetStreamHealthMetrics(ctx context.Context, req *periscopepb.GetStreamHealthMetricsRequest) (*periscopepb.GetStreamHealthMetricsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	query := `
		SELECT timestamp, tenant_id, stream_id, node_id,
			bitrate, fps, gop_size, frame_ms_max, frame_ms_min, frames_max, frames_min, keyframe_ms_max, keyframe_ms_min, frame_jitter_ms, width, height,
			buffer_size, buffer_health, buffer_state,
			codec, quality_tier, toString(track_metadata) as track_metadata,
			has_issues, issues_description, track_count,
			audio_channels, audio_sample_rate, audio_codec, audio_bitrate
		FROM stream_health_samples
		WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?
	`
	args := []any{tenantID, startTime, endTime}

	if streamID := req.GetStreamId(); streamID != "" {
		query += " AND stream_id = ?"
		args = append(args, streamID)
	}

	keysetCond, keysetArgs := buildKeysetCondition(params, "timestamp", "concat(stream_id, ':', node_id)")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBy(params, "timestamp", "concat(stream_id, ':', node_id)")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var metrics []*periscopepb.StreamHealthMetric
	for rows.Next() {
		var m periscopepb.StreamHealthMetric
		var ts time.Time
		var metricTenantID string
		var trackMetadata string
		var hasIssues *uint8
		var issuesDesc *string
		var trackCount *uint16
		var audioChannels *uint8
		var audioSampleRate, audioBitrate *uint32
		var audioCodec *string
		var frameMsMax, frameMsMin, keyframeMsMax, keyframeMsMin, frameJitterMs *float32
		var framesMax, framesMin *uint32
		// Samples omit whatever the edge could not measure (a GOP before the
		// second keyframe, a video field on an audio-only stream), so every
		// nullable column scans into a pointer; unmeasured values read as zero.
		var bitrate, gopSize, width, height, bufferSize *int32
		var fps, bufferHealth *float32
		var codec *string

		err := rows.Scan(
			&ts, &metricTenantID, &m.StreamId, &m.NodeId,
			&bitrate, &fps, &gopSize, &frameMsMax, &frameMsMin, &framesMax, &framesMin, &keyframeMsMax, &keyframeMsMin, &frameJitterMs, &width, &height,
			&bufferSize, &bufferHealth, &m.BufferState,
			&codec, &m.QualityTier, &trackMetadata,
			&hasIssues, &issuesDesc, &trackCount,
			&audioChannels, &audioSampleRate, &audioCodec, &audioBitrate,
		)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to scan stream health sample row")
			continue
		}
		m.Bitrate = derefOrZero(bitrate)
		m.Fps = derefOrZero(fps)
		m.GopSize = derefOrZero(gopSize)
		m.Width = derefOrZero(width)
		m.Height = derefOrZero(height)
		m.BufferSize = derefOrZero(bufferSize)
		m.BufferHealth = derefOrZero(bufferHealth)
		m.Codec = derefOrZero(codec)

		// Generate composite ID for pagination
		m.Id = fmt.Sprintf("%s_%s_%s", ts.Format(time.RFC3339), m.StreamId, m.NodeId)
		m.TenantId = metricTenantID
		m.Timestamp = timestamppb.New(ts)
		m.TrackMetadata = trackMetadata
		if frameMsMax != nil {
			m.FrameMsMax = frameMsMax
		}
		if frameMsMin != nil {
			m.FrameMsMin = frameMsMin
		}
		if framesMax != nil {
			v := int32(*framesMax)
			m.FramesMax = &v
		}
		if framesMin != nil {
			v := int32(*framesMin)
			m.FramesMin = &v
		}
		if keyframeMsMax != nil {
			m.KeyframeMsMax = keyframeMsMax
		}
		if keyframeMsMin != nil {
			m.KeyframeMsMin = keyframeMsMin
		}
		if frameJitterMs != nil {
			v := float64(*frameJitterMs)
			m.FrameJitterMs = &v
		}

		// Assign health issue fields.
		if hasIssues != nil {
			hi := *hasIssues != 0
			m.HasIssues = &hi
		}
		m.IssuesDescription = issuesDesc
		if trackCount != nil {
			tc := int32(*trackCount)
			m.TrackCount = &tc
		}

		if audioChannels != nil {
			ch := int32(*audioChannels)
			m.PrimaryAudioChannels = &ch
		}
		if audioSampleRate != nil {
			sr := int32(*audioSampleRate)
			m.PrimaryAudioSampleRate = &sr
		}
		m.PrimaryAudioCodec = audioCodec
		if audioBitrate != nil {
			br := int32(*audioBitrate)
			m.PrimaryAudioBitrate = &br
		}
		metrics = append(metrics, &m)
	}

	resultsLen := len(metrics)
	if resultsLen > params.Limit {
		metrics = metrics[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(metrics)
	}

	var total int32
	if streamID := req.GetStreamId(); streamID != "" {
		if err := periscopequerydb.QueryRow(ctx, s.clickhouse, `
			SELECT count(*) FROM stream_health_samples
			WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ? AND stream_id = ?
		`, tenantID, startTime, endTime, streamID).Scan(&total); err != nil {
			s.logger.WithError(err).Warn("Failed to get health samples total count")
		}
	} else {
		if err := periscopequerydb.QueryRow(ctx, s.clickhouse, `
			SELECT count(*) FROM stream_health_samples
			WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?
		`, tenantID, startTime, endTime).Scan(&total); err != nil {
			s.logger.WithError(err).Warn("Failed to get health samples total count")
		}
	}

	var startCursor, endCursor string
	if len(metrics) > 0 {
		startCursor = pagination.EncodeCursor(metrics[0].Timestamp.AsTime(), fmt.Sprintf("%s:%s", metrics[0].StreamId, metrics[0].NodeId))
		endCursor = pagination.EncodeCursor(metrics[len(metrics)-1].Timestamp.AsTime(), fmt.Sprintf("%s:%s", metrics[len(metrics)-1].StreamId, metrics[len(metrics)-1].NodeId))
	}

	return &periscopepb.GetStreamHealthMetricsResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Metrics:    metrics,
	}, nil
}

// GetStreamStatus returns operational state for a single stream (Control/Data plane separation)
// This is the source of truth for stream status - queries stream_state_current directly
func (s *PeriscopeServer) GetStreamStatus(ctx context.Context, req *periscopepb.GetStreamStatusRequest) (*periscopepb.StreamStatusResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	streamID := req.GetStreamId()
	if streamID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id required")
	}

	resp := &periscopepb.StreamStatusResponse{
		StreamId: streamID,
		Status:   "offline", // Default
	}

	// Simple query against stream_state_current - source of truth for stream state
	var streamStatus string
	var startedAt, updatedAt *time.Time
	var currentViewers uint32
	var bufferState, qualityTier, primaryCodec, issuesDescription, nodeID *string
	var primaryWidth, primaryHeight, primaryBitrate *int32
	var primaryFps *float32
	var hasIssues *bool
	var trackCount, totalInputs *int32
	var uploadedBytes, downloadedBytes, viewerSeconds *uint64
	var packetsSent, packetsLost, packetsRetransmitted *uint64

	err = periscopequerydb.QueryRow(ctx, s.clickhouse, `
		SELECT status, current_viewers, started_at, updated_at,
			buffer_state, quality_tier, primary_width, primary_height,
			primary_fps, primary_codec, primary_bitrate, has_issues, issues_description,
			node_id, track_count, total_inputs, uploaded_bytes, downloaded_bytes, viewer_seconds,
			packets_sent, packets_lost, packets_retransmitted
		FROM stream_state_current FINAL
		WHERE tenant_id = ? AND stream_id = ?
	`, tenantID, streamID).Scan(&streamStatus, &currentViewers, &startedAt, &updatedAt,
		&bufferState, &qualityTier, &primaryWidth, &primaryHeight,
		&primaryFps, &primaryCodec, &primaryBitrate, &hasIssues, &issuesDescription,
		&nodeID, &trackCount, &totalInputs, &uploadedBytes, &downloadedBytes, &viewerSeconds,
		&packetsSent, &packetsLost, &packetsRetransmitted)

	// A failed read still answers "offline", which callers render as a stream
	// that is not live; the log is what tells a ClickHouse failure apart from
	// a stream without state.
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.logger.WithError(err).WithFields(logging.Fields{
			"tenant_id": tenantID,
			"stream_id": streamID,
		}).Warn("Stream status read failed; answering offline")
	}

	if err == nil {
		resp.Status = streamStatus
		resp.CurrentViewers = int64(currentViewers)

		if streamStatus == "live" {
			if liveStartedAt, ok := s.lookupLiveIntervalStarts(ctx, tenantID, []string{streamID})[streamID]; ok && !liveStartedAt.IsZero() {
				startedAt = &liveStartedAt
			}
		}
		if startedAt != nil && !startedAt.IsZero() {
			resp.StartedAt = timestamppb.New(*startedAt)
			if streamStatus == "live" {
				resp.DurationSeconds = max(0, int64(time.Since(*startedAt).Seconds()))
			}
		}
		if updatedAt != nil && !updatedAt.IsZero() {
			resp.LastEventAt = timestamppb.New(*updatedAt)
			resp.UpdatedAt = timestamppb.New(*updatedAt)
		}

		// Quality metrics
		resp.BufferState = bufferState
		resp.QualityTier = qualityTier
		resp.PrimaryWidth = primaryWidth
		resp.PrimaryHeight = primaryHeight
		resp.PrimaryFps = primaryFps
		resp.PrimaryCodec = primaryCodec
		resp.PrimaryBitrate = primaryBitrate
		resp.HasIssues = hasIssues
		resp.IssuesDescription = issuesDescription
		resp.NodeId = nodeID
		resp.TrackCount = trackCount
		resp.TotalInputs = totalInputs
		resp.UploadedBytes = uploadedBytes
		resp.DownloadedBytes = downloadedBytes
		resp.ViewerSeconds = viewerSeconds
		resp.PacketsSent = packetsSent
		resp.PacketsLost = packetsLost
		resp.PacketsRetransmitted = packetsRetransmitted
	}

	return resp, nil
}

// GetStreamsStatus returns operational state for multiple streams (batch lookup)
// Queries stream_state_current directly - no JOINs needed
func (s *PeriscopeServer) GetStreamsStatus(ctx context.Context, req *periscopepb.GetStreamsStatusRequest) (*periscopepb.StreamsStatusResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	streamIDs := req.GetStreamIds()
	if len(streamIDs) == 0 {
		return &periscopepb.StreamsStatusResponse{Statuses: make(map[string]*periscopepb.StreamStatusResponse)}, nil
	}

	// Initialize response with defaults. UpdatedAt is set to the snapshot time
	// so the non-null GraphQL field has a value for streams that have never had
	// analytics events (Periscope reads ClickHouse stream_state_current and has
	// no access to commodore.streams.created_at).
	now := timestamppb.Now()
	statuses := make(map[string]*periscopepb.StreamStatusResponse, len(streamIDs))
	for _, id := range streamIDs {
		statuses[id] = &periscopepb.StreamStatusResponse{
			StreamId:  id,
			Status:    "offline",
			UpdatedAt: now,
		}
	}

	// Build IN clause for ClickHouse batch query
	placeholders := make([]string, len(streamIDs))
	args := make([]any, len(streamIDs)+1)
	args[0] = tenantID
	for i, id := range streamIDs {
		placeholders[i] = "?"
		args[i+1] = id
	}

	// Simple batch query against stream_state_current
	query := fmt.Sprintf(`
		SELECT stream_id, status, current_viewers, started_at, updated_at,
			buffer_state, quality_tier, primary_width, primary_height,
			primary_fps, primary_codec, primary_bitrate, has_issues, issues_description
		FROM stream_state_current FINAL
		WHERE tenant_id = ? AND stream_id IN (%s)
	`, joinStrings(placeholders, ", "))

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		s.logger.WithError(err).Error("Failed to batch query stream status from ClickHouse")
		return &periscopepb.StreamsStatusResponse{Statuses: statuses}, nil
	}
	defer func() { _ = rows.Close() }()

	liveStarts := s.lookupLiveIntervalStarts(ctx, tenantID, streamIDs)
	for rows.Next() {
		var streamID, streamStatus string
		var startedAt, updatedAt *time.Time
		var currentViewers uint32
		var bufferState, qualityTier, primaryCodec, issuesDescription *string
		var primaryWidth, primaryHeight, primaryBitrate *int32
		var primaryFps *float32
		var hasIssues *bool

		err := rows.Scan(&streamID, &streamStatus, &currentViewers, &startedAt, &updatedAt,
			&bufferState, &qualityTier, &primaryWidth, &primaryHeight,
			&primaryFps, &primaryCodec, &primaryBitrate, &hasIssues, &issuesDescription)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to scan stream status row")
			continue
		}

		resp := &periscopepb.StreamStatusResponse{
			StreamId:       streamID,
			Status:         streamStatus,
			CurrentViewers: int64(currentViewers),
		}

		if streamStatus == "live" {
			if liveStartedAt, ok := liveStarts[streamID]; ok && !liveStartedAt.IsZero() {
				startedAt = &liveStartedAt
			}
		}
		if startedAt != nil && !startedAt.IsZero() {
			resp.StartedAt = timestamppb.New(*startedAt)
			if streamStatus == "live" {
				resp.DurationSeconds = max(0, int64(time.Since(*startedAt).Seconds()))
			}
		}
		if updatedAt != nil && !updatedAt.IsZero() {
			resp.LastEventAt = timestamppb.New(*updatedAt)
			resp.UpdatedAt = timestamppb.New(*updatedAt)
		}

		// Quality metrics
		resp.BufferState = bufferState
		resp.QualityTier = qualityTier
		resp.PrimaryWidth = primaryWidth
		resp.PrimaryHeight = primaryHeight
		resp.PrimaryFps = primaryFps
		resp.PrimaryCodec = primaryCodec
		resp.PrimaryBitrate = primaryBitrate
		resp.HasIssues = hasIssues
		resp.IssuesDescription = issuesDescription

		statuses[streamID] = resp
	}

	return &periscopepb.StreamsStatusResponse{Statuses: statuses}, nil
}

// joinStrings joins strings with a separator (helper for SQL IN clause)
func joinStrings(strs []string, sep string) string {
	return strings.Join(strs, sep)
}

func (s *PeriscopeServer) lookupLiveIntervalStarts(ctx context.Context, tenantID string, streamIDs []string) map[string]time.Time {
	result := make(map[string]time.Time, len(streamIDs))
	if len(streamIDs) == 0 {
		return result
	}
	parsed := make([]uuid.UUID, 0, len(streamIDs))
	for _, id := range streamIDs {
		streamUUID, err := uuid.Parse(id)
		if err == nil && streamUUID != uuid.Nil {
			parsed = append(parsed, streamUUID)
		}
	}
	if len(parsed) == 0 {
		return result
	}

	placeholders := make([]string, len(parsed))
	args := make([]any, 0, 1+len(parsed)+1+len(parsed))
	args = append(args, tenantID)
	for i, id := range parsed {
		placeholders[i] = "?"
		args = append(args, id)
	}
	args = append(args, tenantID)
	for _, id := range parsed {
		args = append(args, id)
	}

	inClause := joinStrings(placeholders, ", ")
	query := fmt.Sprintf(`
		WITH last_end AS (
			SELECT stream_id, node_id, internal_name, max(timestamp) AS ended_at
			FROM periscope.stream_event_log
			WHERE tenant_id = ?
			  AND stream_id IN (%s)
			  AND event_type = 'stream_end'
			GROUP BY stream_id, node_id, internal_name
		)
		SELECT
			toString(s.stream_id) AS stream_id,
			if(
				ifNull(s.started_at, toDateTime(0)) > ifNull(last_end.ended_at, toDateTime(0)),
				ifNull(s.started_at, s.updated_at),
				ifNull(min(e.timestamp), s.updated_at)
			) AS started_at
		FROM periscope.stream_state_current AS s FINAL
		LEFT JOIN last_end
			ON last_end.stream_id = s.stream_id
		   AND last_end.node_id = s.node_id
		   AND last_end.internal_name = s.internal_name
		LEFT JOIN periscope.stream_event_log AS e
			ON e.tenant_id = s.tenant_id
		   AND e.stream_id = s.stream_id
		   AND e.node_id = s.node_id
		   AND e.internal_name = s.internal_name
		   AND e.timestamp > ifNull(last_end.ended_at, toDateTime(0))
		   AND e.status = 'live'
		   AND e.event_type IN ('stream_start', 'stream_lifecycle', 'stream_buffer', 'track_list_update')
		WHERE s.tenant_id = ?
		  AND s.stream_id IN (%s)
		  AND s.status = 'live'
		GROUP BY s.stream_id, s.started_at, s.updated_at, last_end.ended_at
	`, inClause, inClause)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		s.logger.WithError(err).Warn("Failed to resolve live interval starts from stream_event_log")
		return result
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var streamID string
		var startedAt time.Time
		if err := rows.Scan(&streamID, &startedAt); err != nil {
			s.logger.WithError(err).Warn("Failed to scan live interval start")
			continue
		}
		result[streamID] = startedAt
	}
	if err := rows.Err(); err != nil {
		s.logger.WithError(err).Warn("Failed while resolving live interval starts")
	}
	return result
}

func nullInt64Value(v sql.NullInt64) int64 {
	if v.Valid {
		return v.Int64
	}
	return 0
}

// ============================================================================
// ViewerAnalyticsService Implementation
// ============================================================================

func (s *PeriscopeServer) GetViewerMetrics(ctx context.Context, req *periscopepb.GetViewerMetricsRequest) (*periscopepb.GetViewerMetricsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	// A session lists its current lifecycle (dbqueries.ViewerLifecyclesCTE): a
	// resumed session that is live again lists from that lifecycle's connect
	// with no disconnect, not as ended at an earlier lifecycle's disconnect.
	streamID := req.GetStreamId()
	sessionFilter := "tenant_id = ?"
	filterArgs := []any{tenantID}
	if streamID != "" {
		sessionFilter += " AND stream_id = ?"
		filterArgs = append(filterArgs, streamID)
	}
	sessionStartExpr := "lifecycle_started_at"
	withLifecycles := "WITH " + dbqueries.ViewerLifecyclesCTE(sessionFilter) + " "
	overlapWhere := "lifecycle_started_at <= ? AND lifecycle_ended_at >= ?"
	countQuery := withLifecycles + `SELECT count(*) FROM viewer_lifecycles WHERE ` + overlapWhere
	countArgs := append(append([]any{}, filterArgs...), endTime, startTime)
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	query := withLifecycles + `
		SELECT session_id, lifecycle_started_at AS session_start,
			if(lifecycle_open, lifecycle_connected_at, connected_at) AS listed_connected_at,
			if(lifecycle_open, CAST(NULL AS Nullable(DateTime)), toNullable(lifecycle_ended_at)) AS listed_disconnected_at,
			stream_id, node_id, connector, country_code, city, latitude, longitude,
			if(lifecycle_open, toUInt32(greatest(0, dateDiff('second', lifecycle_connected_at, now()))), session_duration) AS listed_duration,
			bytes_transferred
		FROM viewer_lifecycles
		WHERE ` + overlapWhere + `
	`
	args := append(append([]any{}, filterArgs...), endTime, startTime)

	keysetCond, keysetArgs := buildKeysetCondition(params, sessionStartExpr, "session_id")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBy(params, sessionStartExpr, "session_id")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var sessions []*periscopepb.ViewerSession
	for rows.Next() {
		var session periscopepb.ViewerSession
		var sessionStart time.Time
		var connectedAt *time.Time
		var disconnectedAt *time.Time
		var sessionDuration uint32
		var bytesTransferred uint64

		err := rows.Scan(
			&session.SessionId, &sessionStart, &connectedAt, &disconnectedAt, &session.StreamId, &session.NodeId,
			&session.Connector, &session.CountryCode, &session.City,
			&session.Latitude, &session.Longitude, &sessionDuration, &bytesTransferred,
		)
		if err != nil {
			s.logger.WithError(err).Info("Failed to scan viewer session row")
			continue
		}

		session.TenantId = tenantID
		session.Timestamp = timestamppb.New(sessionStart)
		if connectedAt != nil && !connectedAt.IsZero() {
			session.ConnectedAt = timestamppb.New(*connectedAt)
		}
		if disconnectedAt != nil && !disconnectedAt.IsZero() {
			session.DisconnectedAt = timestamppb.New(*disconnectedAt)
		}
		session.DurationSeconds = int64(sessionDuration)
		session.BytesDown = int64(bytesTransferred)
		session.BytesUp = 0

		sessions = append(sessions, &session)
	}

	resultsLen := len(sessions)
	if resultsLen > params.Limit {
		sessions = sessions[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(sessions)
	}

	// Wait for parallel count query
	total := count.Total()

	var startCursor, endCursor string
	if len(sessions) > 0 {
		startCursor = pagination.EncodeCursor(sessions[0].Timestamp.AsTime(), sessions[0].SessionId)
		endCursor = pagination.EncodeCursor(sessions[len(sessions)-1].Timestamp.AsTime(), sessions[len(sessions)-1].SessionId)
	}

	return &periscopepb.GetViewerMetricsResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Sessions:   sessions,
	}, nil
}

func (s *PeriscopeServer) GetViewerCountTimeSeries(ctx context.Context, req *periscopepb.GetViewerCountTimeSeriesRequest) (*periscopepb.GetViewerCountTimeSeriesResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	// Query finalized stream runtime windows instead of legacy stream_event_log rollups.
	query := fmt.Sprintf(`
		SELECT
			toStartOfInterval(window_start, INTERVAL %s) as bucket,
			stream_id,
			max(peak_viewers) as viewer_count
		FROM periscope.stream_runtime_5m_v
		WHERE tenant_id = ? AND window_start >= ? AND window_start < ?
	`, clickhouseInterval(req.GetInterval()))
	args := []any{tenantID, startTime, endTime}

	if streamID := req.GetStreamId(); streamID != "" {
		query += " AND stream_id = ?"
		args = append(args, streamID)
	}

	query += " GROUP BY bucket, stream_id ORDER BY bucket ASC"

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var buckets []*periscopepb.ViewerCountBucket
	for rows.Next() {
		var bucket time.Time
		var streamID string
		var viewerCount int32

		if err := rows.Scan(&bucket, &streamID, &viewerCount); err != nil {
			s.logger.WithError(err).Info("Failed to scan viewer count bucket row")
			continue
		}

		buckets = append(buckets, &periscopepb.ViewerCountBucket{
			Timestamp:   timestamppb.New(bucket),
			StreamId:    streamID,
			ViewerCount: viewerCount,
		})
	}

	return &periscopepb.GetViewerCountTimeSeriesResponse{
		Buckets: buckets,
	}, nil
}

func (s *PeriscopeServer) GetGeographicDistribution(ctx context.Context, req *periscopepb.GetGeographicDistributionRequest) (*periscopepb.GetGeographicDistributionResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	topN := req.GetTopN()
	if topN <= 0 || topN > 100 {
		topN = 10
	}

	// Sessions count once each; each is placed by its current lifecycle
	// (dbqueries.ViewerLifecyclesCTE), so a resumed live session is current.
	sessionFilter := "tenant_id = ?"
	args := []any{tenantID}
	if streamID := req.GetStreamId(); streamID != "" {
		sessionFilter += " AND stream_id = ?"
		args = append(args, streamID)
	}
	args = append(args, endTime, startTime)
	withLifecycles := "WITH " + dbqueries.ViewerLifecyclesCTE(sessionFilter)
	whereClause := "WHERE lifecycle_started_at <= ? AND lifecycle_ended_at >= ?"

	countryQuery := fmt.Sprintf(`
		%s
		SELECT country_code, uniqExact(node_id, session_id) as cnt
		FROM viewer_lifecycles
		%s AND country_code != ''
		GROUP BY country_code
		ORDER BY cnt DESC
		LIMIT %d
	`, withLifecycles, whereClause, topN)

	countryRows, err := periscopequerydb.Query(ctx, s.clickhouse, countryQuery, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error (countries)")
	}
	defer func() { _ = countryRows.Close() }()

	var topCountries []*periscopepb.CountryMetric
	var totalViewersForPercent uint64
	for countryRows.Next() {
		var countryCode string
		var count uint64
		if scanErr := countryRows.Scan(&countryCode, &count); scanErr != nil {
			return nil, wrapClickhouseError(scanErr, "database error (countries)")
		}
		topCountries = append(topCountries, &periscopepb.CountryMetric{
			CountryCode: countryCode,
			ViewerCount: int32(min(count, uint64(1<<31-1))),
		})
	}
	if rowsErr := countryRows.Err(); rowsErr != nil {
		return nil, wrapClickhouseError(rowsErr, "database error (countries)")
	}

	totalQuery := fmt.Sprintf(`
		%s
		SELECT uniqExact(node_id, session_id)
		FROM viewer_lifecycles
		%s AND country_code != ''
	`, withLifecycles, whereClause)
	if queryErr := periscopequerydb.QueryRow(ctx, s.clickhouse, totalQuery, args...).Scan(&totalViewersForPercent); queryErr != nil {
		return nil, wrapClickhouseError(queryErr, "database error (countries)")
	}

	// Calculate percentages for countries
	for _, c := range topCountries {
		if totalViewersForPercent > 0 {
			c.Percentage = float32(c.ViewerCount) / float32(totalViewersForPercent) * 100
		}
	}

	cityQuery := fmt.Sprintf(`
		%s
		SELECT city, country_code, uniqExact(node_id, session_id) as cnt,
		       ifNull(any(latitude), 0) as lat, ifNull(any(longitude), 0) as lon
		FROM viewer_lifecycles
		%s AND city != ''
		GROUP BY city, country_code
		ORDER BY cnt DESC
		LIMIT %d
	`, withLifecycles, whereClause, topN)

	cityRows, err := periscopequerydb.Query(ctx, s.clickhouse, cityQuery, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error (cities)")
	}
	defer func() { _ = cityRows.Close() }()

	var topCities []*periscopepb.CityMetric
	for cityRows.Next() {
		var city, countryCode string
		var count uint64
		var lat, lon float64
		if err := cityRows.Scan(&city, &countryCode, &count, &lat, &lon); err != nil {
			return nil, wrapClickhouseError(err, "database error (cities)")
		}
		percentage := float32(0)
		if totalViewersForPercent > 0 {
			percentage = float32(count) / float32(totalViewersForPercent) * 100
		}
		topCities = append(topCities, &periscopepb.CityMetric{
			City:        city,
			CountryCode: countryCode,
			ViewerCount: int32(min(count, uint64(1<<31-1))),
			Percentage:  percentage,
			Latitude:    lat,
			Longitude:   lon,
		})
	}
	if err := cityRows.Err(); err != nil {
		return nil, wrapClickhouseError(err, "database error (cities)")
	}

	var uniqueCities uint64
	uniqueCityQuery := fmt.Sprintf(`
		%s
		SELECT uniqExact(city, country_code)
		FROM viewer_lifecycles
		%s AND city != ''
	`, withLifecycles, whereClause)
	if err := periscopequerydb.QueryRow(ctx, s.clickhouse, uniqueCityQuery, args...).Scan(&uniqueCities); err != nil {
		s.logger.WithError(err).Warn("Failed to get unique city counts")
	}

	uniqueQuery := fmt.Sprintf(`
		%s
		SELECT uniqExact(country_code), uniqExact(node_id, session_id)
		FROM viewer_lifecycles
		%s AND country_code != ''
	`, withLifecycles, whereClause)

	var uniqueCountries uint64
	var totalViewersAll uint64
	totalViewers := int32(0)
	if err := periscopequerydb.QueryRow(ctx, s.clickhouse, uniqueQuery, args...).Scan(&uniqueCountries, &totalViewersAll); err != nil {
		s.logger.WithError(err).Warn("Failed to get unique geographic counts")
	}
	totalViewers = int32(min(totalViewersAll, uint64(1<<31-1)))

	uniqueCountriesVal := int32(min(uniqueCountries, uint64(1<<31-1)))

	return &periscopepb.GetGeographicDistributionResponse{
		TopCountries:    topCountries,
		TopCities:       topCities,
		UniqueCountries: uniqueCountriesVal,
		UniqueCities:    int32(min(uniqueCities, uint64(1<<31-1))),
		TotalViewers:    totalViewers,
	}, nil
}

// ============================================================================
// TrackAnalyticsService Implementation
// ============================================================================

func (s *PeriscopeServer) GetTrackListEvents(ctx context.Context, req *periscopepb.GetTrackListEventsRequest) (*periscopepb.GetTrackListEventsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	streamID := req.GetStreamId()
	if streamID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id required")
	}
	// stream_id is a UUID column; any other value is a caller error, not a
	// database failure.
	if _, parseErr := uuid.Parse(streamID); parseErr != nil {
		return nil, status.Error(codes.InvalidArgument, "stream_id must be a UUID")
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	// Start count query in parallel
	count := s.countAsync(ctx, `
		SELECT count(*) FROM track_list_events
		WHERE tenant_id = ? AND stream_id = ? AND timestamp >= ? AND timestamp <= ?
	`, tenantID, streamID, startTime, endTime)
	defer count.Close()

	query := `
		SELECT event_id, timestamp, node_id, track_list, track_count, stream_id
		FROM track_list_events
		WHERE tenant_id = ? AND stream_id = ? AND timestamp >= ? AND timestamp <= ?
	`
	args := []any{tenantID, streamID, startTime, endTime}

	keysetCond, keysetArgs := buildKeysetCondition(params, "timestamp", "event_id")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBy(params, "timestamp", "event_id")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var events []*periscopepb.TrackListEvent
	for rows.Next() {
		var event periscopepb.TrackListEvent
		var ts time.Time
		var trackListJSON string
		var eventID uuid.UUID
		var streamID string

		err := rows.Scan(&eventID, &ts, &event.NodeId, &trackListJSON, &event.TrackCount, &streamID)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to scan track list event row")
			continue
		}

		event.Id = eventID.String()
		event.Timestamp = timestamppb.New(ts)
		event.TrackList = trackListJSON
		event.StreamId = streamID

		event.Tracks = decodeStoredStreamTracks(trackListJSON)

		events = append(events, &event)
	}

	resultsLen := len(events)
	if resultsLen > params.Limit {
		events = events[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(events)
	}

	collisionKeys := make([]cursorCollisionKey, 0, len(events))
	for _, event := range events {
		if event.Timestamp == nil {
			continue
		}
		collisionKeys = append(collisionKeys, cursorCollisionKey{
			Timestamp: event.Timestamp.AsTime(),
			ID:        event.Id,
		})
	}
	s.logCursorCollisions("track_list_events", collisionKeys)

	// Wait for parallel count query
	total := count.Total()

	var startCursor, endCursor string
	if len(events) > 0 {
		startCursor = pagination.EncodeCursor(events[0].Timestamp.AsTime(), events[0].Id)
		endCursor = pagination.EncodeCursor(events[len(events)-1].Timestamp.AsTime(), events[len(events)-1].Id)
	}

	return &periscopepb.GetTrackListEventsResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Events:     events,
	}, nil
}

// ============================================================================
// ConnectionAnalyticsService Implementation
// ============================================================================

func (s *PeriscopeServer) GetConnectionEvents(ctx context.Context, req *periscopepb.GetConnectionEventsRequest) (*periscopepb.GetConnectionEventsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	// Start count query in parallel
	streamID := req.GetStreamId()
	countQuery := `SELECT count(*) FROM periscope.viewer_connection_events WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?`
	countArgs := []any{tenantID, startTime, endTime}
	if streamID != "" {
		countQuery += " AND stream_id = ?"
		countArgs = append(countArgs, streamID)
	}
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	query := `
		SELECT event_id, timestamp, tenant_id, stream_id, session_id,
		       connection_addr, connector, node_id, country_code, city,
		       latitude, longitude,
		       client_bucket_h3, client_bucket_res, node_bucket_h3, node_bucket_res,
		       event_type, session_duration, bytes_transferred, request_url,
		       cluster_id, origin_cluster_id, control_cell_id
		FROM periscope.viewer_connection_events
		WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?
	`
	args := []any{tenantID, startTime, endTime}

	if streamID != "" {
		query += " AND stream_id = ?"
		args = append(args, streamID)
	}

	keysetCond, keysetArgs := buildKeysetCondition(params, "timestamp", "event_id")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBy(params, "timestamp", "event_id")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var events []*periscopepb.ConnectionEvent
	for rows.Next() {
		var event periscopepb.ConnectionEvent
		var ts time.Time

		var clientBucketH3, nodeBucketH3 *uint64
		var clientBucketRes, nodeBucketRes *uint8

		var requestURL *string
		err := rows.Scan(
			&event.EventId, &ts, &event.TenantId, &event.StreamId, &event.SessionId,
			&event.ConnectionAddr, &event.Connector, &event.NodeId, &event.CountryCode, &event.City,
			&event.Latitude, &event.Longitude,
			&clientBucketH3, &clientBucketRes, &nodeBucketH3, &nodeBucketRes,
			&event.EventType, &event.SessionDurationSeconds, &event.BytesTransferred, &requestURL,
			&event.ClusterId, &event.OriginClusterId, &event.ControlCellId,
		)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to scan viewer connection event row")
			continue
		}

		if clientBucketH3 != nil {
			event.ClientBucket = &ipcpb.GeoBucket{
				H3Index: *clientBucketH3,
				Resolution: func() uint32 {
					if clientBucketRes != nil {
						return uint32(*clientBucketRes)
					}
					return 0
				}(),
			}
		}
		if nodeBucketH3 != nil {
			event.NodeBucket = &ipcpb.GeoBucket{
				H3Index: *nodeBucketH3,
				Resolution: func() uint32 {
					if nodeBucketRes != nil {
						return uint32(*nodeBucketRes)
					}
					return 0
				}(),
			}
		}

		event.Timestamp = timestamppb.New(ts)
		event.RequestUrl = requestURL
		events = append(events, &event)
	}

	resultsLen := len(events)
	if resultsLen > params.Limit {
		events = events[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(events)
	}

	collisionKeys := make([]cursorCollisionKey, 0, len(events))
	for _, event := range events {
		if event.Timestamp == nil {
			continue
		}
		collisionKeys = append(collisionKeys, cursorCollisionKey{
			Timestamp: event.Timestamp.AsTime(),
			ID:        event.EventId,
		})
	}
	s.logCursorCollisions("connection_events", collisionKeys)

	// Wait for parallel count query
	total := count.Total()

	var startCursor, endCursor string
	if len(events) > 0 {
		startCursor = pagination.EncodeCursor(events[0].Timestamp.AsTime(), events[0].EventId)
		endCursor = pagination.EncodeCursor(events[len(events)-1].Timestamp.AsTime(), events[len(events)-1].EventId)
	}

	return &periscopepb.GetConnectionEventsResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Events:     events,
	}, nil
}

// ============================================================================
// NodeAnalyticsService Implementation
// ============================================================================

func (s *PeriscopeServer) GetNodeMetrics(ctx context.Context, req *periscopepb.GetNodeMetricsRequest) (*periscopepb.GetNodeMetricsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	// Start count query in parallel
	nodeID := req.GetNodeId()
	countQuery := `SELECT count(*) FROM node_metrics_samples WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?`
	countArgs := []any{tenantID, startTime, endTime}
	if nodeID != "" {
		countQuery += " AND node_id = ?"
		countArgs = append(countArgs, nodeID)
	}
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	query := `
		SELECT timestamp, cluster_id, node_id, cpu_usage,
               ram_max * memory_unit_bytes AS ram_max, ram_current * memory_unit_bytes AS ram_current,
               shm_total_bytes * memory_unit_bytes AS shm_total_bytes, shm_used_bytes * memory_unit_bytes AS shm_used_bytes, disk_total_bytes, disk_used_bytes,
		       bandwidth_in, bandwidth_out, up_speed, down_speed,
		       connections_current, stream_count, is_healthy,
		       latitude, longitude
		FROM node_metrics_samples
		WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?
	`
	args := []any{tenantID, startTime, endTime}

	if nodeID != "" {
		query += " AND node_id = ?"
		args = append(args, nodeID)
	}

	keysetCond, keysetArgs := buildKeysetCondition(params, "timestamp", "concat(cluster_id, ':', node_id)")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBy(params, "timestamp", "concat(cluster_id, ':', node_id)")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var metrics []*periscopepb.NodeMetric
	for rows.Next() {
		var m periscopepb.NodeMetric
		var ts time.Time
		var clusterID string

		err := rows.Scan(
			&ts, &clusterID, &m.NodeId, &m.CpuUsage, &m.RamMax, &m.RamCurrent,
			&m.ShmTotalBytes, &m.ShmUsedBytes, &m.DiskTotalBytes, &m.DiskUsedBytes,
			&m.BandwidthIn, &m.BandwidthOut, &m.UpSpeed, &m.DownSpeed,
			&m.ConnectionsCurrent, &m.StreamCount, &m.IsHealthy,
			&m.Latitude, &m.Longitude,
		)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to scan node metrics sample row")
			continue
		}

		// Generate composite ID for pagination
		m.Id = fmt.Sprintf("%s:%s", clusterID, m.NodeId)
		m.ClusterId = clusterID
		m.Timestamp = timestamppb.New(ts)
		metrics = append(metrics, &m)
	}

	resultsLen := len(metrics)
	if resultsLen > params.Limit {
		metrics = metrics[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(metrics)
	}

	// Wait for parallel count query
	total := count.Total()

	var startCursor, endCursor string
	if len(metrics) > 0 {
		startCursor = pagination.EncodeCursor(metrics[0].Timestamp.AsTime(), metrics[0].Id)
		endCursor = pagination.EncodeCursor(metrics[len(metrics)-1].Timestamp.AsTime(), metrics[len(metrics)-1].Id)
	}

	return &periscopepb.GetNodeMetricsResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Metrics:    metrics,
	}, nil
}

func (s *PeriscopeServer) GetNodeMetrics1H(ctx context.Context, req *periscopepb.GetNodeMetrics1HRequest) (*periscopepb.GetNodeMetrics1HResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	// Start count query in parallel — subquery deduplicates AGT groups
	nodeID := req.GetNodeId()
	countQuery := `SELECT count(*) FROM (SELECT 1 FROM periscope.node_metrics_1h WHERE tenant_id = ? AND timestamp_1h >= ? AND timestamp_1h <= ?`
	countArgs := []any{tenantID, startTime, endTime}
	if nodeID != "" {
		countQuery += " AND node_id = ?"
		countArgs = append(countArgs, nodeID)
	}
	countQuery += " GROUP BY timestamp_1h, cluster_id, node_id) sub"
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	query := `
		SELECT timestamp_1h, cluster_id, node_id,
		       sum(cpu_sum)/sum(cpu_count) as avg_cpu, max(peak_cpu) as peak_cpu,
		       sum(memory_sum)/sum(memory_count) as avg_memory, max(peak_memory) as peak_memory,
		       sum(disk_sum)/sum(disk_count) as avg_disk, max(peak_disk) as peak_disk,
		       sum(shm_sum)/sum(shm_count) as avg_shm, max(peak_shm) as peak_shm,
		       max(bw_in_max) - min(bw_in_min) as total_bandwidth_in,
		       max(bw_out_max) - min(bw_out_min) as total_bandwidth_out,
		       if(sum(healthy_sum)/sum(healthy_count) >= 0.5, 1, 0) as was_healthy
		FROM periscope.node_metrics_1h
		WHERE tenant_id = ? AND timestamp_1h >= ? AND timestamp_1h <= ?
	`
	args := []any{tenantID, startTime, endTime}

	if nodeID != "" {
		query += " AND node_id = ?"
		args = append(args, nodeID)
	}

	keysetCond, keysetArgs := buildKeysetCondition(params, "timestamp_1h", "concat(cluster_id, ':', node_id)")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += " GROUP BY timestamp_1h, cluster_id, node_id"
	query += buildOrderBy(params, "timestamp_1h", "concat(cluster_id, ':', node_id)")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var metrics []*periscopepb.NodeMetricHourly
	for rows.Next() {
		var m periscopepb.NodeMetricHourly
		var ts time.Time
		var clusterID string
		var wasHealthy uint8

		err := rows.Scan(
			&ts, &clusterID, &m.NodeId, &m.AvgCpu, &m.PeakCpu, &m.AvgMemory, &m.PeakMemory,
			&m.AvgDisk, &m.PeakDisk, &m.AvgShm, &m.PeakShm, &m.TotalBandwidthIn, &m.TotalBandwidthOut, &wasHealthy,
		)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to scan node_metrics_1h row")
			continue
		}

		m.Timestamp = timestamppb.New(ts)
		m.WasHealthy = wasHealthy == 1
		m.Id = fmt.Sprintf("%s:%s", clusterID, m.NodeId)
		m.ClusterId = clusterID
		metrics = append(metrics, &m)
	}

	resultsLen := len(metrics)
	if resultsLen > params.Limit {
		metrics = metrics[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(metrics)
	}

	// Wait for parallel count query
	total := count.Total()

	var startCursor, endCursor string
	if len(metrics) > 0 {
		startCursor = pagination.EncodeCursor(metrics[0].Timestamp.AsTime(), metrics[0].Id)
		endCursor = pagination.EncodeCursor(metrics[len(metrics)-1].Timestamp.AsTime(), metrics[len(metrics)-1].Id)
	}

	return &periscopepb.GetNodeMetrics1HResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Metrics:    metrics,
	}, nil
}

// GetNodeMetricsAggregated returns per-node aggregates for the requested time range.
func (s *PeriscopeServer) GetNodeMetricsAggregated(ctx context.Context, req *periscopepb.GetNodeMetricsAggregatedRequest) (*periscopepb.GetNodeMetricsAggregatedResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	query := `
		SELECT cluster_id, node_id,
		       avg(avg_cpu), avg(avg_memory), avg(avg_disk), avg(avg_shm),
		       sum(total_bandwidth_in), sum(total_bandwidth_out),
		       sum(sample_count)
		FROM (
		    SELECT timestamp_1h, cluster_id, node_id,
		           sum(cpu_sum)/sum(cpu_count) as avg_cpu,
		           sum(memory_sum)/sum(memory_count) as avg_memory,
		           sum(disk_sum)/sum(disk_count) as avg_disk,
		           sum(shm_sum)/sum(shm_count) as avg_shm,
		           max(bw_in_max) - min(bw_in_min) as total_bandwidth_in,
		           max(bw_out_max) - min(bw_out_min) as total_bandwidth_out,
		           sum(cpu_count) as sample_count
		    FROM periscope.node_metrics_1h
		    WHERE tenant_id = ? AND timestamp_1h >= ? AND timestamp_1h <= ?
	`
	args := []any{tenantID, startTime, endTime}
	if req.GetNodeId() != "" {
		query += " AND node_id = ?"
		args = append(args, req.GetNodeId())
	}
	query += `
		    GROUP BY timestamp_1h, cluster_id, node_id
		) sub
		GROUP BY cluster_id, node_id ORDER BY cluster_id, node_id`

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var metrics []*periscopepb.NodeMetricsAggregated
	for rows.Next() {
		var m periscopepb.NodeMetricsAggregated
		var sampleCount uint64
		if err := rows.Scan(
			&m.ClusterId,
			&m.NodeId,
			&m.AvgCpu,
			&m.AvgMemory,
			&m.AvgDisk,
			&m.AvgShm,
			&m.TotalBandwidthIn,
			&m.TotalBandwidthOut,
			&sampleCount,
		); err != nil {
			s.logger.WithError(err).Warn("Failed to scan node_metrics_1h aggregate row")
			continue
		}
		m.SampleCount = uint32(sampleCount)
		metrics = append(metrics, &m)
	}

	return &periscopepb.GetNodeMetricsAggregatedResponse{Metrics: metrics}, nil
}

// GetLiveNodes returns current state of nodes from node_state_current (ReplacingMergeTree)
// This is the source of truth for real-time node status - simple SELECT, no time-series
func (s *PeriscopeServer) GetLiveNodes(ctx context.Context, req *periscopepb.GetLiveNodesRequest) (*periscopepb.GetLiveNodesResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	// related_tenant_ids is a deprecated wire-compatibility field. Ignore it:
	// the authenticated tenant predicate below is the only node-state scope.

	// Simple query against node_state_current - no JOINs, no aggregations
	query := `
		SELECT tenant_id, node_id, cpu_percent, ram_used_bytes, ram_total_bytes,
		       disk_used_bytes, disk_total_bytes, up_speed, down_speed,
		       active_streams, is_healthy, latitude, longitude, location,
		       toString(metadata) as metadata, updated_at
		FROM periscope.node_state_current FINAL
		WHERE tenant_id = ?
	`
	args := []any{tenantID}

	if nodeID := req.GetNodeId(); nodeID != "" {
		query += " AND node_id = ?"
		args = append(args, nodeID)
	}

	query += " ORDER BY node_id"

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		s.logger.WithError(err).Error("Failed to query node_state_current")
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var nodes []*periscopepb.LiveNode
	for rows.Next() {
		var n periscopepb.LiveNode
		var updatedAt time.Time
		var isHealthy uint8
		var metadataJSON string

		err := rows.Scan(
			&n.TenantId, &n.NodeId, &n.CpuPercent, &n.RamUsedBytes, &n.RamTotalBytes,
			&n.DiskUsedBytes, &n.DiskTotalBytes, &n.UpSpeed, &n.DownSpeed,
			&n.ActiveStreams, &isHealthy, &n.Latitude, &n.Longitude, &n.Location,
			&metadataJSON, &updatedAt,
		)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to scan node_state_current row")
			continue
		}

		n.IsHealthy = isHealthy == 1
		n.UpdatedAt = timestamppb.New(updatedAt)

		// Parse metadata JSON into protobuf Struct
		if metadataJSON != "" && metadataJSON != "{}" {
			var metaStruct structpb.Struct
			if jsonErr := json.Unmarshal([]byte(metadataJSON), &metaStruct); jsonErr == nil {
				n.Metadata = &metaStruct
			}
		}

		nodes = append(nodes, &n)
	}

	return &periscopepb.GetLiveNodesResponse{
		Nodes: nodes,
		Count: int32(len(nodes)),
	}, nil
}

// ============================================================================
// RoutingAnalyticsService Implementation
// ============================================================================

func (s *PeriscopeServer) GetRoutingEvents(ctx context.Context, req *periscopepb.GetRoutingEventsRequest) (*periscopepb.GetRoutingEventsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	// related_tenant_ids is a deprecated wire-compatibility field. Ignore it:
	// stream_tenant_id = authenticated tenant remains the only content scope.
	if subjectTenantID := req.GetStreamTenantId(); subjectTenantID != "" && subjectTenantID != tenantID {
		return nil, status.Error(codes.PermissionDenied, "stream_tenant_id must match authenticated tenant")
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	// Count total for pagination
	// Content-owner reads fail closed. tenant_id identifies the infrastructure
	// owner on current rows and cannot safely stand in for missing subject
	// attribution. Unattributed rows remain unavailable and age out under the
	// routing_decisions retention policy; they are not relabeled speculatively.
	contentScope := "stream_tenant_id = ?"
	countQuery := fmt.Sprintf(`SELECT count(*) FROM periscope.routing_decisions WHERE %s AND timestamp >= ? AND timestamp <= ?`, contentScope)
	countArgs := []any{tenantID, startTime, endTime}

	if streamID := req.GetStreamId(); streamID != "" {
		countQuery += " AND stream_id = ?"
		countArgs = append(countArgs, streamID)
	}
	if clusterID := req.GetClusterId(); clusterID != "" {
		countQuery += " AND cluster_id = ?"
		countArgs = append(countArgs, clusterID)
	}

	var total int32
	if countErr := periscopequerydb.QueryRow(ctx, s.clickhouse, countQuery, countArgs...).Scan(&total); countErr != nil {
		s.logger.WithError(countErr).Warn("Failed to get routing events count")
	}

	// Main query with all geographic columns from ClickHouse schema
	query := fmt.Sprintf(`
		SELECT timestamp, stream_id, selected_node, status, details, score,
		       client_country, client_latitude, client_longitude, client_bucket_h3, client_bucket_res,
		       node_latitude, node_longitude, node_name, node_bucket_h3, node_bucket_res,
		       selected_node_id, routing_distance_km, tenant_id, stream_tenant_id, cluster_id,
		       latency_ms, candidates_count, event_type, source, remote_cluster_id,
		       selected_cluster_id, control_cell_id, origin_cluster_id
		FROM periscope.routing_decisions
		WHERE %s AND timestamp >= ? AND timestamp <= ?
	`, contentScope)

	args := []any{tenantID, startTime, endTime}

	if streamID := req.GetStreamId(); streamID != "" {
		query += " AND stream_id = ?"
		args = append(args, streamID)
	}

	if clusterID := req.GetClusterId(); clusterID != "" {
		query += " AND cluster_id = ?"
		args = append(args, clusterID)
	}

	if params.Cursor != nil {
		// Cursor ID contains "tenant_id|stream_id|selected_node"
		parts := strings.SplitN(params.Cursor.ID, "|", 3)
		if len(parts) == 3 {
			keysetCond, keysetArgs, keysetErr := buildKeysetConditionN(params, "timestamp", []string{"tenant_id", "stream_id", "selected_node"}, parts)
			if keysetErr != nil {
				return nil, keysetErr
			}
			if keysetCond != "" {
				query += keysetCond
				args = append(args, keysetArgs...)
			}
		} else {
			return nil, status.Errorf(codes.InvalidArgument, "invalid cursor")
		}
	}

	query += buildOrderByN(params, "timestamp", []string{"tenant_id", "stream_id", "selected_node"})
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var events []*periscopepb.RoutingEvent
	for rows.Next() {
		var ts time.Time
		var streamID, selectedNode, statusStr, rowTenantID string
		var details *string
		var score *int64
		var clientCountry *string
		var clientLat, clientLon, nodeLat, nodeLon *float64
		var clientBucketH3, nodeBucketH3 *uint64
		var clientBucketRes, nodeBucketRes *uint8
		var nodeName *string
		var selectedNodeID *string
		var routingDistance *float64
		var streamTenantID *string
		var clusterID string
		var latencyMs *float32
		var candidatesCount *int32
		var eventType *string
		var source *string
		var remoteClusterID string
		var selectedClusterID, controlCellID, originClusterID string

		err := rows.Scan(&ts, &streamID, &selectedNode, &statusStr, &details, &score,
			&clientCountry, &clientLat, &clientLon, &clientBucketH3, &clientBucketRes,
			&nodeLat, &nodeLon, &nodeName, &nodeBucketH3, &nodeBucketRes,
			&selectedNodeID, &routingDistance, &rowTenantID, &streamTenantID, &clusterID,
			&latencyMs, &candidatesCount, &eventType, &source, &remoteClusterID,
			&selectedClusterID, &controlCellID, &originClusterID)
		if err != nil {
			s.logger.WithError(err).Info("Failed to scan routing event row")
			continue
		}

		event := &periscopepb.RoutingEvent{
			Id:           fmt.Sprintf("%d-%s-%s", ts.UnixNano(), streamID, selectedNode),
			Timestamp:    timestamppb.New(ts),
			StreamId:     streamID,
			SelectedNode: selectedNode,
			Status:       statusStr,
			TenantId:     rowTenantID,
		}

		if details != nil {
			event.Details = details
		}
		if score != nil {
			scoreInt32 := int32(*score)
			event.Score = &scoreInt32
		}
		if latencyMs != nil {
			event.LatencyMs = *latencyMs
		}
		if candidatesCount != nil {
			event.CandidatesCount = *candidatesCount
		}
		if eventType != nil {
			event.EventType = eventType
		}
		if source != nil {
			event.Source = source
		}
		if clientCountry != nil {
			event.ClientCountry = clientCountry
		}
		if clientLat != nil {
			event.ClientLatitude = clientLat
		}
		if clientLon != nil {
			event.ClientLongitude = clientLon
		}
		if clientBucketH3 != nil {
			event.ClientBucket = &ipcpb.GeoBucket{
				H3Index: *clientBucketH3,
				Resolution: func() uint32 {
					if clientBucketRes != nil {
						return uint32(*clientBucketRes)
					}
					return 0
				}(),
			}
		}
		if nodeLat != nil {
			event.NodeLatitude = nodeLat
		}
		if nodeLon != nil {
			event.NodeLongitude = nodeLon
		}
		if nodeBucketH3 != nil {
			event.NodeBucket = &ipcpb.GeoBucket{
				H3Index: *nodeBucketH3,
				Resolution: func() uint32 {
					if nodeBucketRes != nil {
						return uint32(*nodeBucketRes)
					}
					return 0
				}(),
			}
		}
		if nodeName != nil {
			event.NodeName = nodeName
		}
		if selectedNodeID != nil && *selectedNodeID != "" {
			event.NodeId = selectedNodeID
		}
		if routingDistance != nil {
			event.RoutingDistance = routingDistance
		}
		// Dual-tenant attribution (RFC: routing-events-dual-tenant-attribution)
		if streamTenantID != nil {
			event.StreamTenantId = streamTenantID
		}
		if clusterID != "" {
			event.ClusterId = &clusterID
		}
		if remoteClusterID != "" {
			event.RemoteClusterId = &remoteClusterID
		}
		if selectedClusterID != "" {
			event.SelectedClusterId = &selectedClusterID
		}
		if controlCellID != "" {
			event.ControlCellId = &controlCellID
		}
		if originClusterID != "" {
			event.OriginClusterId = &originClusterID
		}

		events = append(events, event)
	}

	resultsLen := len(events)
	if resultsLen > params.Limit {
		events = events[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(events)
	}

	var startCursor, endCursor string
	if len(events) > 0 {
		first := events[0]
		last := events[len(events)-1]
		startCursor = pagination.EncodeCursor(first.Timestamp.AsTime(), first.TenantId+"|"+first.StreamId+"|"+first.SelectedNode)
		endCursor = pagination.EncodeCursor(last.Timestamp.AsTime(), last.TenantId+"|"+last.StreamId+"|"+last.SelectedNode)
	}

	return &periscopepb.GetRoutingEventsResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Events:     events,
	}, nil
}

// GetRoutingEfficiency returns pre-aggregated routing decision stats from routing_decisions.
func (s *PeriscopeServer) GetRoutingEfficiency(ctx context.Context, req *periscopepb.GetRoutingEfficiencyRequest) (*periscopepb.GetRoutingEfficiencyResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	query := `
		SELECT
			count() AS total,
			countIf(status = 'success') AS successes,
			avg(routing_distance_km) AS avg_dist,
			avg(latency_ms) AS avg_lat
		FROM periscope.routing_decisions
		WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?
	`
	args := []any{tenantID, startTime, endTime}

	if streamID := req.GetStreamId(); streamID != "" {
		query += " AND stream_id = ?"
		args = append(args, streamID)
	}

	// routing_distance_km and latency_ms are Nullable, so avg() is NULL when
	// no decision in the window carries a measurement or the window is empty.
	// The summary reports those averages as 0; total_decisions tells an empty
	// window apart.
	var total, successes int64
	var avgDist, avgLat sql.NullFloat64
	if scanErr := periscopequerydb.QueryRow(ctx, s.clickhouse, query, args...).Scan(&total, &successes, &avgDist, &avgLat); scanErr != nil {
		return nil, wrapClickhouseError(scanErr, "database error")
	}

	var successRate float64
	if total > 0 {
		successRate = float64(successes) / float64(total)
	}

	// Top countries by request count
	countryQuery := `
		SELECT client_country, count() AS cnt
		FROM periscope.routing_decisions
		WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?
	`
	countryArgs := []any{tenantID, startTime, endTime}
	if streamID := req.GetStreamId(); streamID != "" {
		countryQuery += " AND stream_id = ?"
		countryArgs = append(countryArgs, streamID)
	}
	countryQuery += " GROUP BY client_country ORDER BY cnt DESC LIMIT 10"

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, countryQuery, countryArgs...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var countries []*periscopepb.RoutingCountryStat
	for rows.Next() {
		var code string
		var cnt int64
		if err := rows.Scan(&code, &cnt); err != nil {
			s.logger.WithError(err).Warn("Failed to scan routing country row")
			continue
		}
		countries = append(countries, &periscopepb.RoutingCountryStat{
			CountryCode:  code,
			RequestCount: cnt,
		})
	}

	return &periscopepb.GetRoutingEfficiencyResponse{
		Summary: &periscopepb.RoutingEfficiencySummary{
			TotalDecisions:     total,
			SuccessCount:       successes,
			SuccessRate:        successRate,
			AvgRoutingDistance: avgDist.Float64,
			AvgLatencyMs:       avgLat.Float64,
			TopCountries:       countries,
		},
	}, nil
}

// ============================================================================
// Cluster Traffic Matrix (routing_cluster_hourly MV)
// ============================================================================

func (s *PeriscopeServer) GetClusterTrafficMatrix(ctx context.Context, req *periscopepb.GetClusterTrafficMatrixRequest) (*periscopepb.GetClusterTrafficMatrixResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	query := `
		SELECT
			cluster_id, remote_cluster_id,
			sum(event_count) AS total_events,
			sum(success_count) AS total_successes,
			sum(sum_latency_ms) / greatest(total_events, 1) AS avg_latency_ms,
			sum(sum_distance_km) / greatest(total_events, 1) AS avg_distance_km,
			max(max_latency_ms) AS max_latency_ms
		FROM periscope.routing_cluster_hourly
		WHERE tenant_id = ? AND hour >= ? AND hour <= ?
		GROUP BY cluster_id, remote_cluster_id
		ORDER BY total_events DESC
	`

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, tenantID, startTime, endTime)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var pairs []*periscopepb.ClusterPairTraffic
	for rows.Next() {
		var clusterID, remoteClusterID string
		var eventCount, successCount uint64
		var avgLatency, avgDistance, maxLatency float64
		if err := rows.Scan(&clusterID, &remoteClusterID, &eventCount, &successCount, &avgLatency, &avgDistance, &maxLatency); err != nil {
			s.logger.WithError(err).Warn("Failed to scan cluster traffic matrix row")
			continue
		}
		var successRate float64
		if eventCount > 0 {
			successRate = float64(successCount) / float64(eventCount)
		}
		pairs = append(pairs, &periscopepb.ClusterPairTraffic{
			ClusterId:       clusterID,
			RemoteClusterId: remoteClusterID,
			EventCount:      eventCount,
			SuccessCount:    successCount,
			AvgLatencyMs:    avgLatency,
			AvgDistanceKm:   avgDistance,
			SuccessRate:     successRate,
			MaxLatencyMs:    maxLatency,
		})
	}

	return &periscopepb.GetClusterTrafficMatrixResponse{Pairs: pairs}, nil
}

// ============================================================================
// FederationAnalyticsService Implementation
// ============================================================================

func (s *PeriscopeServer) GetFederationEvents(ctx context.Context, req *periscopepb.GetFederationEventsRequest) (*periscopepb.GetFederationEventsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	limit := int32(100)
	if req.GetLimit() > 0 && req.GetLimit() <= 1000 {
		limit = req.GetLimit()
	}

	// Keep infrastructure-owner and content-owner paths separate. tenant_id is
	// the partition key, while stream_tenant_id is served by a skip index; an OR
	// across the two prevents partition pruning for operator-owned history.
	eventType := req.GetEventType()
	eventFilter := ""
	if eventType != "" {
		eventFilter = " AND event_type = ?"
	}
	countQuery := fmt.Sprintf(`
		SELECT toInt32(sum(cnt)) FROM (
			SELECT count() AS cnt
			FROM periscope.federation_events
			WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?%[1]s
			UNION ALL
			SELECT count() AS cnt
			FROM periscope.federation_events
			WHERE stream_tenant_id = ? AND tenant_id != ? AND timestamp >= ? AND timestamp <= ?%[1]s
		)`, eventFilter)
	countArgs := []any{tenantID, startTime, endTime}
	if eventType != "" {
		countArgs = append(countArgs, eventType)
	}
	countArgs = append(countArgs, tenantID, tenantID, startTime, endTime)
	if eventType != "" {
		countArgs = append(countArgs, eventType)
	}
	var totalCount int32
	if countErr := periscopequerydb.QueryRow(ctx, s.clickhouse, countQuery, countArgs...).Scan(&totalCount); countErr != nil {
		s.logger.WithError(countErr).Warn("Failed to get federation events total count")
	}

	query := fmt.Sprintf(`
		SELECT * FROM (
		SELECT
			timestamp, event_type, local_cluster, remote_cluster,
			if(stream_tenant_id = ?, stream_name, NULL) AS stream_name,
			if(stream_tenant_id = ?, stream_id, NULL) AS stream_id,
			source_node, dest_node,
			CAST(NULL AS Nullable(String)) AS dtsc_url,
			latency_ms, time_to_live_ms, failure_reason,
			queried_clusters, responding_clusters, total_candidates,
			best_remote_score, peer_cluster, role, reason,
			local_lat, local_lon, remote_lat, remote_lon,
			if(stream_tenant_id = ?, stream_tenant_id, NULL) AS stream_tenant_id,
			control_cell_id, stream_origin_cluster_id
		FROM periscope.federation_events
		WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?%[1]s
		UNION ALL
		SELECT
			timestamp, event_type, local_cluster, remote_cluster,
			CAST(stream_name AS Nullable(String)) AS stream_name,
			stream_id, source_node, dest_node,
			CAST(NULL AS Nullable(String)) AS dtsc_url,
			latency_ms, time_to_live_ms, failure_reason,
			queried_clusters, responding_clusters, total_candidates,
			best_remote_score, peer_cluster, role, reason,
			local_lat, local_lon, remote_lat, remote_lon,
			stream_tenant_id, control_cell_id, stream_origin_cluster_id
		FROM periscope.federation_events
		WHERE stream_tenant_id = ? AND tenant_id != ? AND timestamp >= ? AND timestamp <= ?%[1]s
		)`, eventFilter)
	args := []any{tenantID, tenantID, tenantID, tenantID, startTime, endTime}
	if eventType != "" {
		args = append(args, eventType)
	}
	args = append(args, tenantID, tenantID, startTime, endTime)
	if eventType != "" {
		args = append(args, eventType)
	}

	query += " ORDER BY timestamp DESC LIMIT ?"
	args = append(args, limit)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var events []*periscopepb.FederationEvent
	for rows.Next() {
		var ts time.Time
		var eventType, localCluster, remoteCluster string
		var streamName, streamID, sourceNode, destNode, dtscURL sql.NullString
		var latencyMs, timeToLiveMs sql.NullFloat64
		var failureReason sql.NullString
		var queriedClusters, respondingClusters, totalCandidates sql.NullInt32
		var bestRemoteScore sql.NullInt64
		var peerCluster sql.NullString
		var role string
		var reason sql.NullString
		var localLat, localLon, remoteLat, remoteLon sql.NullFloat64
		var streamTenantID sql.NullString
		var controlCellID, originClusterID string

		if err := rows.Scan(&ts, &eventType, &localCluster, &remoteCluster,
			&streamName, &streamID, &sourceNode, &destNode, &dtscURL,
			&latencyMs, &timeToLiveMs, &failureReason,
			&queriedClusters, &respondingClusters, &totalCandidates,
			&bestRemoteScore, &peerCluster, &role, &reason,
			&localLat, &localLon, &remoteLat, &remoteLon,
			&streamTenantID, &controlCellID, &originClusterID); err != nil {
			s.logger.WithError(err).Warn("Failed to scan federation event row")
			continue
		}

		evt := &periscopepb.FederationEvent{
			Timestamp:     timestamppb.New(ts),
			EventType:     eventType,
			LocalCluster:  localCluster,
			RemoteCluster: remoteCluster,
			Role:          role,
		}
		if streamName.Valid && streamName.String != "" {
			evt.StreamName = &streamName.String
		}
		if streamID.Valid && streamID.String != "" {
			evt.StreamId = &streamID.String
		}
		if sourceNode.Valid {
			evt.SourceNode = &sourceNode.String
		}
		if destNode.Valid {
			evt.DestNode = &destNode.String
		}
		if dtscURL.Valid {
			evt.DtscUrl = &dtscURL.String
		}
		if latencyMs.Valid {
			v := sanitizeFloat32(latencyMs.Float64)
			evt.LatencyMs = &v
		}
		if timeToLiveMs.Valid {
			v := sanitizeFloat32(timeToLiveMs.Float64)
			evt.TimeToLiveMs = &v
		}
		if failureReason.Valid && failureReason.String != "" {
			evt.FailureReason = &failureReason.String
		}
		if queriedClusters.Valid {
			v := uint32(queriedClusters.Int32)
			evt.QueriedClusters = &v
		}
		if respondingClusters.Valid {
			v := uint32(respondingClusters.Int32)
			evt.RespondingClusters = &v
		}
		if totalCandidates.Valid {
			v := uint32(totalCandidates.Int32)
			evt.TotalCandidates = &v
		}
		if bestRemoteScore.Valid {
			v := uint64(bestRemoteScore.Int64)
			evt.BestRemoteScore = &v
		}
		if peerCluster.Valid {
			evt.PeerCluster = &peerCluster.String
		}
		if reason.Valid {
			evt.Reason = &reason.String
		}
		if localLat.Valid {
			evt.LocalLatitude = &localLat.Float64
		}
		if localLon.Valid {
			evt.LocalLongitude = &localLon.Float64
		}
		if remoteLat.Valid {
			evt.RemoteLatitude = &remoteLat.Float64
		}
		if remoteLon.Valid {
			evt.RemoteLongitude = &remoteLon.Float64
		}
		if streamTenantID.Valid {
			evt.StreamTenantId = &streamTenantID.String
		}
		if controlCellID != "" {
			evt.ControlCellId = &controlCellID
		}
		if originClusterID != "" {
			evt.OriginClusterId = &originClusterID
		}

		events = append(events, evt)
	}

	return &periscopepb.GetFederationEventsResponse{
		Events:     events,
		TotalCount: totalCount,
	}, nil
}

func (s *PeriscopeServer) GetFederationSummary(ctx context.Context, req *periscopepb.GetFederationSummaryRequest) (*periscopepb.GetFederationSummaryResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	query := `
		SELECT
			event_type,
			sum(row_count) AS total_events,
			sum(row_failures) AS total_failures,
			sum(row_latency_sum) / greatest(sum(row_count), 1) AS avg_latency_ms
		FROM (
			SELECT
				event_type,
				sum(event_count) AS row_count,
				sum(failure_count) AS row_failures,
				sum(sum_latency_ms) AS row_latency_sum
			FROM periscope.federation_hourly
			WHERE tenant_id = ? AND hour >= ? AND hour <= ?
			GROUP BY event_type

			UNION ALL

			SELECT
				event_type,
				sum(event_count) AS row_count,
				sum(failure_count) AS row_failures,
				sum(sum_latency_ms) AS row_latency_sum
			FROM periscope.federation_hourly_v2
			WHERE content_tenant_id = ? AND tenant_id != ? AND hour >= ? AND hour <= ?
			GROUP BY event_type
		)
		GROUP BY event_type
		ORDER BY total_events DESC
	`

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query,
		tenantID, startTime, endTime,
		tenantID, tenantID, startTime, endTime,
	)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var counts []*periscopepb.FederationEventCount
	var totalEvents, totalFailures uint64
	var totalLatencyWeighted float64
	for rows.Next() {
		var eventType string
		var total, failures uint64
		var avgLatency float64
		if err := rows.Scan(&eventType, &total, &failures, &avgLatency); err != nil {
			s.logger.WithError(err).Warn("Failed to scan federation summary row")
			continue
		}
		counts = append(counts, &periscopepb.FederationEventCount{
			EventType:    eventType,
			Count:        total,
			FailureCount: failures,
			AvgLatencyMs: avgLatency,
		})
		totalEvents += total
		totalFailures += failures
		totalLatencyWeighted += avgLatency * float64(total)
	}

	var overallAvgLatency, overallFailureRate float64
	if totalEvents > 0 {
		overallAvgLatency = totalLatencyWeighted / float64(totalEvents)
		overallFailureRate = float64(totalFailures) / float64(totalEvents)
	}

	return &periscopepb.GetFederationSummaryResponse{
		Summary: &periscopepb.FederationSummary{
			EventCounts:         counts,
			TotalEvents:         totalEvents,
			OverallAvgLatencyMs: overallAvgLatency,
			OverallFailureRate:  overallFailureRate,
		},
	}, nil
}

// ============================================================================
// PlatformAnalyticsService Implementation
// ============================================================================

func (s *PeriscopeServer) GetPlatformOverview(ctx context.Context, req *periscopepb.GetPlatformOverviewRequest) (*periscopepb.GetPlatformOverviewResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	// Parse time range from request (defaults to last 24h via validateTimeRangeProto)
	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	resp := &periscopepb.GetPlatformOverviewResponse{
		TenantId:    tenantID,
		GeneratedAt: timestamppb.Now(),
		TimeRange:   &commonpb.TimeRange{Start: timestamppb.New(startTime), End: timestamppb.New(endTime)},
	}

	// Get current stream stats from stream_state_current (real-time snapshot)
	liveQuery := `
		SELECT
			count() as total_streams,
			countIf(status = 'live') as active_streams,
			sum(current_viewers) as total_viewers,
			avg(current_viewers) as avg_viewers,
			sum(uploaded_bytes) as total_upload_bytes,
			sum(downloaded_bytes) as total_download_bytes
		FROM stream_state_current FINAL
		WHERE tenant_id = ?
	`

	err = periscopequerydb.QueryRow(ctx, s.clickhouse, liveQuery, tenantID).Scan(
		&resp.TotalStreams, &resp.ActiveStreams, &resp.TotalViewers, &resp.AverageViewers,
		&resp.TotalUploadBytes, &resp.TotalDownloadBytes,
	)
	if err != nil {
		s.logger.WithError(err).Error("Failed to get platform overview from stream_state_current")
	}

	// Get peak bandwidth from client_qoe_5m (actual bandwidth rate, not cumulative bytes)
	peakBwQuery := `
		SELECT COALESCE(max(bucket_avg_bw_out), 0) as peak_bandwidth
		FROM (` + clientQoeBuckets(`tenant_id = ? AND timestamp_5m >= ? AND timestamp_5m < ?`) + `)
	`
	err = periscopequerydb.QueryRow(ctx, s.clickhouse, peakBwQuery, tenantID, startTime, endTime).Scan(&resp.PeakBandwidth)
	if err != nil {
		s.logger.WithError(err).Info("Failed to get peak bandwidth from client_qoe_5m")
	}

	// Human audience metrics come only from finalized playback facts.
	historicalQuery := `
		SELECT
			COALESCE(sum(seconds_observed), 0) / 3600.0 as viewer_hours,
			COALESCE(uniqExact(viewer_key), 0) as unique_viewers,
			COALESCE(uniqExact(session_key), 0) as total_views,
			COALESCE(max(window_viewers), 0) AS peak_viewers
		FROM (
			SELECT
				u.window_start,
				u.down_bytes_observed,
				u.seconds_observed,
				concat(toString(u.node_id), '|', u.session_id) AS session_key,
				if(s.host != '', s.host, concat(toString(u.node_id), '|', u.session_id)) AS viewer_key,
				uniqExact(concat(toString(u.node_id), '|', u.session_id)) OVER (PARTITION BY u.window_start) AS window_viewers
			FROM periscope.viewer_usage_5m_v AS u
			LEFT JOIN periscope.viewer_sessions_final_v AS s USING (tenant_id, node_id, session_id, source_event_id)
			WHERE u.tenant_id = ?
			  AND u.window_start >= ?
			  AND u.window_start <  ?
		)
	`

	var viewerHours float64
	var uniqueViewers, totalViews, peakViewers int64
	err = periscopequerydb.QueryRow(ctx, s.clickhouse, historicalQuery, tenantID, startTime, endTime).Scan(
		&viewerHours, &uniqueViewers, &totalViews, &peakViewers,
	)
	if err == nil {
		resp.ViewerHours = viewerHours
		resp.UniqueViewers = int32(uniqueViewers)
		resp.TotalViews = totalViews
		resp.PeakViewers = int32(peakViewers)
	} else {
		s.logger.WithError(err).Info("Failed to get historical metrics from viewer_usage_5m_v")
	}

	// Delivery usage is the viewer-like capacity/billing plane. It includes
	// playback and restream while remaining separate from human viewer counts.
	var deliveryBytes, deliverySeconds uint64
	err = periscopequerydb.QueryRow(ctx, s.clickhouse, `
		SELECT toUInt64(COALESCE(sum(down_bytes_observed), 0)),
		       toUInt64(COALESCE(sum(seconds_observed), 0))
		FROM periscope.delivery_usage_5m_v
		WHERE tenant_id = ? AND window_start >= ? AND window_start < ?
	`, tenantID, startTime, endTime).Scan(&deliveryBytes, &deliverySeconds)
	if err == nil {
		resp.EgressGb = float64(deliveryBytes) / (1024.0 * 1024.0 * 1024.0)
		resp.DeliveredMinutes = float64(deliverySeconds) / 60.0
	} else {
		s.logger.WithError(err).Info("Failed to get historical delivery metrics from delivery_usage_5m_v")
	}

	streamHours, peakConcurrent, _, err := s.queryStreamRuntimeSummary(ctx, tenantID, startTime, endTime)
	if err == nil {
		resp.StreamHours = streamHours
		resp.IngestHours = streamHours // Alias for clarity
		resp.PeakConcurrentViewers = peakConcurrent
	} else {
		s.logger.WithError(err).Info("Failed to get stream runtime summary")
	}

	sanitizePlatformOverviewResponse(resp)
	return resp, nil
}

func sanitizePlatformOverviewResponse(resp *periscopepb.GetPlatformOverviewResponse) {
	if resp == nil {
		return
	}
	resp.AverageViewers = sanitizeFloat64(resp.AverageViewers)
	resp.PeakBandwidth = sanitizeFloat64(resp.PeakBandwidth)
	resp.StreamHours = sanitizeFloat64(resp.StreamHours)
	resp.EgressGb = sanitizeFloat64(resp.EgressGb)
	resp.ViewerHours = sanitizeFloat64(resp.ViewerHours)
	resp.DeliveredMinutes = sanitizeFloat64(resp.DeliveredMinutes)
	resp.IngestHours = sanitizeFloat64(resp.IngestHours)
}

// ListTenantActivity returns a cross-tenant activity rollup for the platform
// operator god view (`frameworks admin tenants activity`). There is
// deliberately no tenant scope: only service credentials (which carry no
// user/tenant identity) may call it — the auth interceptor has already
// rejected unauthenticated callers, so IsServiceCall is a positive gate here.
func (s *PeriscopeServer) ListTenantActivity(ctx context.Context, req *periscopepb.ListTenantActivityRequest) (*periscopepb.ListTenantActivityResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "service credentials required")
	}

	startTime := time.Now().Add(-7 * 24 * time.Hour)
	endTime := time.Now()
	if req.GetTimeRange() != nil {
		var err error
		startTime, endTime, err = validateTimeRangeProto(req.GetTimeRange())
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
		}
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = 100
	}
	// An explicit tenant filter overrides the ranked-truncation contract:
	// callers asking for specific tenants get all of them, not "the requested
	// tenants that also rank in the top `limit`".
	tenantIDs := req.GetTenantIds()
	if len(tenantIDs) > limit {
		limit = len(tenantIDs)
	}
	tenantFilter := ""
	tenantArgs := make([]any, 0, len(tenantIDs))
	if len(tenantIDs) > 0 {
		tenantFilter = " AND tenant_id IN (?" + strings.Repeat(", ?", len(tenantIDs)-1) + ")"
		for _, id := range tenantIDs {
			tenantArgs = append(tenantArgs, id)
		}
	}

	activity := map[string]*periscopepb.TenantActivity{}
	get := func(tenantID string) *periscopepb.TenantActivity {
		if a, ok := activity[tenantID]; ok {
			return a
		}
		a := &periscopepb.TenantActivity{TenantId: tenantID}
		activity[tenantID] = a
		return a
	}
	scanRows := func(query string, scan func(rows *periscopequerydb.Rows) error, args ...any) error {
		rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
		if err != nil {
			return wrapClickhouseError(err, "database error")
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if err := scan(rows); err != nil {
				s.logger.WithError(err).Warn("Failed to scan tenant activity row")
			}
		}
		return rows.Err()
	}
	rangeArgs := func() []any {
		return append([]any{startTime, endTime}, tenantArgs...)
	}

	// Daily rollups are Date-grain; the end day is inclusive so a range
	// ending "now" still counts today's partial day.
	runtimeQuery := `
		SELECT toString(tenant_id) AS tenant_id,
		       sum(runtime_seconds) / 3600.0 AS ingest_hours,
		       max(day) AS last_stream_day
		FROM stream_runtime_daily
		WHERE day >= toDate(?) AND day <= toDate(?)` + tenantFilter + `
		GROUP BY tenant_id
	`
	if err := scanRows(runtimeQuery, func(rows *periscopequerydb.Rows) error {
		var tenantID string
		var ingestHours float64
		var lastDay time.Time
		if err := rows.Scan(&tenantID, &ingestHours, &lastDay); err != nil {
			return err
		}
		a := get(tenantID)
		a.IngestHours = ingestHours
		a.LastStreamAt = timestamppb.New(lastDay)
		return nil
	}, rangeArgs()...); err != nil {
		return nil, err
	}

	viewerQuery := `
		SELECT toString(tenant_id) AS tenant_id,
		       sum(viewer_hours) AS viewer_hours,
		       toInt64(uniqCombinedMerge(unique_viewers_state)) AS unique_viewers,
		       toInt64(sum(total_sessions)) AS total_sessions
		FROM tenant_viewer_daily
		WHERE day >= toDate(?) AND day <= toDate(?)` + tenantFilter + `
		GROUP BY tenant_id
	`
	if err := scanRows(viewerQuery, func(rows *periscopequerydb.Rows) error {
		var tenantID string
		var viewerHours float64
		var uniqueViewers, totalSessions int64
		if err := rows.Scan(&tenantID, &viewerHours, &uniqueViewers, &totalSessions); err != nil {
			return err
		}
		a := get(tenantID)
		a.ViewerHours = viewerHours
		a.UniqueViewers = uniqueViewers
		a.TotalSessions = totalSessions
		return nil
	}, rangeArgs()...); err != nil {
		return nil, err
	}

	deliveryQuery := `
		SELECT toString(tenant_id) AS tenant_id,
		       sum(egress_bytes) / 1073741824.0 AS egress_gb
		FROM tenant_analytics_daily
		WHERE day >= toDate(?) AND day <= toDate(?)` + tenantFilter + `
		GROUP BY tenant_id
	`
	if err := scanRows(deliveryQuery, func(rows *periscopequerydb.Rows) error {
		var tenantID string
		var egressGB float64
		if err := rows.Scan(&tenantID, &egressGB); err != nil {
			return err
		}
		get(tenantID).EgressGb = egressGB
		return nil
	}, rangeArgs()...); err != nil {
		return nil, err
	}

	apiQuery := `
		SELECT toString(tenant_id) AS tenant_id,
		       toInt64(sum(requests)) AS requests,
		       toInt64(sum(errors)) AS errors
		FROM api_usage_daily
		WHERE day >= toDate(?) AND day <= toDate(?)` + tenantFilter + `
		GROUP BY tenant_id
	`
	if err := scanRows(apiQuery, func(rows *periscopequerydb.Rows) error {
		var tenantID string
		var requests, errCount int64
		if err := rows.Scan(&tenantID, &requests, &errCount); err != nil {
			return err
		}
		a := get(tenantID)
		a.ApiRequests = requests
		a.ApiErrors = errCount
		return nil
	}, rangeArgs()...); err != nil {
		return nil, err
	}

	liveQuery := `
		SELECT toString(tenant_id) AS tenant_id,
		       toInt32(countIf(status = 'live')) AS live_streams,
		       toInt32(sumIf(current_viewers, status = 'live')) AS current_viewers
		FROM stream_state_current FINAL
		WHERE 1 = 1` + tenantFilter + `
		GROUP BY tenant_id
		HAVING live_streams > 0
	`
	if err := scanRows(liveQuery, func(rows *periscopequerydb.Rows) error {
		var tenantID string
		var liveStreams, currentViewers int32
		if err := rows.Scan(&tenantID, &liveStreams, &currentViewers); err != nil {
			return err
		}
		a := get(tenantID)
		a.LiveStreams = liveStreams
		a.CurrentViewers = currentViewers
		return nil
	}, tenantArgs...); err != nil {
		return nil, err
	}

	tenants := make([]*periscopepb.TenantActivity, 0, len(activity))
	for _, a := range activity {
		a.IngestHours = sanitizeFloat64(a.IngestHours)
		a.ViewerHours = sanitizeFloat64(a.ViewerHours)
		a.EgressGb = sanitizeFloat64(a.EgressGb)
		tenants = append(tenants, a)
	}
	slices.SortFunc(tenants, func(x, y *periscopepb.TenantActivity) int {
		if x.ViewerHours != y.ViewerHours {
			if x.ViewerHours > y.ViewerHours {
				return -1
			}
			return 1
		}
		if x.IngestHours != y.IngestHours {
			if x.IngestHours > y.IngestHours {
				return -1
			}
			return 1
		}
		return strings.Compare(x.TenantId, y.TenantId)
	})
	if len(tenants) > limit {
		tenants = tenants[:limit]
	}

	return &periscopepb.ListTenantActivityResponse{
		Tenants:     tenants,
		GeneratedAt: timestamppb.Now(),
		TimeRange:   &commonpb.TimeRange{Start: timestamppb.New(startTime), End: timestamppb.New(endTime)},
	}, nil
}

// GetNetworkLiveStats returns platform-wide live stats per cluster (no tenant filter).
func (s *PeriscopeServer) GetNetworkLiveStats(ctx context.Context, _ *periscopepb.GetNetworkLiveStatsRequest) (*periscopepb.GetNetworkLiveStatsResponse, error) {
	if err := requirePlatformReader(ctx); err != nil {
		return nil, err
	}
	type clusterStats struct {
		activeStreams      int32
		viewers            int32
		uploadBPS          uint64
		downloadBPS        uint64
		egressCapacityBPS  uint64
		activeNodes        int32
		defaultBudgetNodes uint32
	}
	statsMap := make(map[string]*clusterStats)

	// Budget and load use the same fresh, healthy serving nodes. Older ingest
	// versions write only bw_limit, which Foghorn also stamps with the budget.
	nodeQuery := `
		SELECT
			cluster_id,
			COALESCE(sum(up_speed), 0),
			COALESCE(sum(down_speed), 0),
			COALESCE(sum(if(egress_budget > 0, egress_budget, if(bw_limit > 0, bw_limit, 125000000))), 0),
			count(),
			countIf(budget_source = 'DEFAULT'),
 COALESCE(sum(viewers),0)
		FROM periscope.node_state_current FINAL
		WHERE is_healthy = 1 AND operational_mode = 'normal'
			AND updated_at >= now() - INTERVAL 60 SECOND
		GROUP BY cluster_id
	`
	rows, err := periscopequerydb.Query(ctx, s.clickhouse, nodeQuery)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "failed to query node stats: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var cs clusterStats
		if scanErr := rows.Scan(&id, &cs.uploadBPS, &cs.downloadBPS, &cs.egressCapacityBPS, &cs.activeNodes, &cs.defaultBudgetNodes, &cs.viewers); scanErr != nil {
			return nil, status.Errorf(codes.Unavailable, "failed to scan node stats: %v", scanErr)
		}
		statsMap[id] = &cs
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, status.Errorf(codes.Unavailable, "failed to read node stats: %v", rowsErr)
	}

	// A stream counts in the serving cluster its own row carries from the
	// authenticated Mist envelope. Node names are tenant-qualified, so joining
	// the stream to node_state_current by node name can match nodes of other
	// clusters.
	streamQuery := `
		SELECT
			cluster_id,
			toInt32(count())
		FROM periscope.stream_state_current FINAL
		WHERE status = 'live' AND cluster_id != ''
			AND updated_at >= now() - INTERVAL 60 SECOND
		GROUP BY cluster_id
	`
	sRows, err := periscopequerydb.Query(ctx, s.clickhouse, streamQuery)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "failed to query stream stats: %v", err)
	}
	defer sRows.Close()
	for sRows.Next() {
		var id string
		var streams int32
		if scanErr := sRows.Scan(&id, &streams); scanErr != nil {
			return nil, status.Errorf(codes.Unavailable, "failed to scan stream stats: %v", scanErr)
		}
		cs, ok := statsMap[id]
		if !ok {
			cs = &clusterStats{}
			statsMap[id] = cs
		}
		cs.activeStreams = streams
	}
	if rowsErr := sRows.Err(); rowsErr != nil {
		return nil, status.Errorf(codes.Unavailable, "failed to read stream stats: %v", rowsErr)
	}

	resp := &periscopepb.GetNetworkLiveStatsResponse{}
	for id, cs := range statsMap {
		resp.Clusters = append(resp.Clusters, &periscopepb.NetworkClusterLiveStats{
			ClusterId:                 id,
			ActiveStreams:             cs.activeStreams,
			CurrentViewers:            cs.viewers,
			UploadBytesPerSec:         cs.uploadBPS,
			DownloadBytesPerSec:       cs.downloadBPS,
			ActiveNodes:               cs.activeNodes,
			EgressBudgetBytesPerSec:   cs.egressCapacityBPS,
			EgressUsableBytesPerSec:   (capacity.Link{Budget: cs.egressCapacityBPS}).Usable(),
			EgressObservedBytesPerSec: cs.uploadBPS,
			DefaultBudgetNodes:        cs.defaultBudgetNodes,
		})
	}
	return resp, nil
}

func (s *PeriscopeServer) GetClipEvents(ctx context.Context, req *periscopepb.GetClipEventsRequest) (*periscopepb.GetClipEventsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	// Start count query in parallel
	streamID := req.GetStreamId()
	stage := req.GetStage()
	contentType := req.GetContentType()
	// Count over the canonical deduped artifact-event surface so totalCount and
	// listed rows use the same identity for a given filter.
	countQuery := `SELECT count() FROM periscope.artifact_events_deduped
		WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?`
	countArgs := []any{tenantID, startTime, endTime}
	if contentType != "" {
		countQuery += " AND content_type = ?"
		countArgs = append(countArgs, contentType)
	}
	if streamID != "" {
		countQuery += " AND stream_id = ?"
		countArgs = append(countArgs, streamID)
	}
	if stage != "" {
		countQuery += " AND stage = ?"
		countArgs = append(countArgs, stage)
	}
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	// List from the same deduped surface as the count; keyset pagination,
	// ordering, and LIMIT all run after the artifact-event identity is stable.
	innerWhere := "WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?"
	args := []any{tenantID, startTime, endTime}

	if contentType != "" {
		innerWhere += " AND content_type = ?"
		args = append(args, contentType)
	}

	if streamID != "" {
		innerWhere += " AND stream_id = ?"
		args = append(args, streamID)
	}

	if stage != "" {
		innerWhere += " AND stage = ?"
		args = append(args, stage)
	}

	keysetCond, keysetArgs := buildKeysetCondition(params, "timestamp", "request_id")
	if keysetCond != "" {
		innerWhere += keysetCond
		args = append(args, keysetArgs...)
	}

	query := `
		SELECT request_id, timestamp, stream_id, stage, content_type,
		       start_unix, stop_unix, ingest_node_id, percent, message, file_path, s3_url, size_bytes, expires_at
		FROM periscope.artifact_events_deduped
		` + innerWhere

	query += buildOrderBy(params, "timestamp", "request_id")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var events []*periscopepb.ClipEvent
	for rows.Next() {
		var event periscopepb.ClipEvent
		var ts time.Time
		var contentType, ingestNodeID, message, filePath, s3URL *string
		var startUnix, stopUnix *int64
		var percent *uint32
		var sizeBytes *uint64
		var expiresAt *int64

		err := rows.Scan(
			&event.RequestId, &ts, &event.StreamId, &event.Stage, &contentType,
			&startUnix, &stopUnix, &ingestNodeID, &percent, &message, &filePath, &s3URL, &sizeBytes, &expiresAt,
		)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to scan clip event row")
			continue
		}

		event.Timestamp = timestamppb.New(ts)
		event.ContentType = contentType
		event.StartUnix = startUnix
		event.StopUnix = stopUnix
		event.IngestNodeId = ingestNodeID
		event.Percent = percent
		event.Message = message
		event.FilePath = filePath
		event.S3Url = s3URL
		event.SizeBytes = sizeBytes
		event.ExpiresAt = expiresAt

		events = append(events, &event)
	}

	resultsLen := len(events)
	if resultsLen > params.Limit {
		events = events[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(events)
	}

	// Wait for parallel count query
	total := count.Total()

	var startCursor, endCursor string
	if len(events) > 0 {
		startCursor = pagination.EncodeCursor(events[0].Timestamp.AsTime(), events[0].RequestId)
		endCursor = pagination.EncodeCursor(events[len(events)-1].Timestamp.AsTime(), events[len(events)-1].RequestId)
	}

	return &periscopepb.GetClipEventsResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Events:     events,
	}, nil
}

// GetArtifactState returns the current state of a single artifact (clip/DVR)
// ListTopAssets ranks stored assets by audience sessions in the requested
// window. content_type identifies the artifact kind; watch_hours is summed
// played time; total_sessions counts distinct content/session pairs.
func (s *PeriscopeServer) ListTopAssets(ctx context.Context, req *periscopepb.ListTopAssetsRequest) (*periscopepb.ListTopAssetsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}
	limit := req.GetLimit()
	if limit <= 0 || limit > 100 {
		limit = 10
	}

	query := `
		SELECT
			artifact_hash,
			argMax(content_type, timestamp) AS content_type,
			toInt64(count(DISTINCT content_id, session_id)) AS total_sessions,
			toFloat64(sum(played_ms)) / 3600000.0 AS watch_hours,
			toInt32(max(asset_duration_s)) AS duration_s
		FROM client_qoe_session_deltas FINAL
		WHERE tenant_id = ? AND artifact_hash != '' AND timestamp >= ? AND timestamp < ?
		GROUP BY artifact_hash
		ORDER BY total_sessions DESC, watch_hours DESC, artifact_hash
		LIMIT ?
	`
	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, tenantID, startTime, endTime, limit)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	resp := &periscopepb.ListTopAssetsResponse{}
	for rows.Next() {
		var a periscopepb.TopAsset
		if scanErr := rows.Scan(&a.ArtifactHash, &a.ContentType, &a.TotalSessions, &a.WatchHours, &a.DurationS); scanErr != nil {
			s.logger.WithError(scanErr).Error("Failed to scan top asset row")
			return nil, status.Error(codes.Internal, "failed to read top asset rows")
		}
		resp.Assets = append(resp.Assets, &a)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	return resp, nil
}

// GetArtifactNodeCopies returns the nodes currently holding a local copy of one
// artifact (present copies only) from artifact_node_copy_current.
func (s *PeriscopeServer) GetArtifactNodeCopies(ctx context.Context, req *periscopepb.GetArtifactNodeCopiesRequest) (*periscopepb.GetArtifactNodeCopiesResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	artifactHash := req.GetArtifactHash()
	if artifactHash == "" {
		return nil, status.Error(codes.InvalidArgument, "artifact_hash required")
	}

	// Bound the result so a pathological copy fan-out cannot drive an unbounded
	// gateway attribution loop. Fetch cap+1 to report truncation honestly.
	const maxNodeCopies = 500
	query := `
		SELECT node_id, role, is_complete, size_bytes, updated_at
		FROM artifact_node_copy_current FINAL
		WHERE tenant_id = ? AND artifact_hash = ? AND present
		ORDER BY role, node_id
		LIMIT ?
	`
	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, tenantID, artifactHash, maxNodeCopies+1)
	if err != nil {
		s.logger.WithError(err).WithField("artifact_hash", artifactHash).Error("Failed to query artifact node copies")
		return nil, status.Error(codes.Internal, "failed to query artifact node copies")
	}
	defer rows.Close()

	resp := &periscopepb.GetArtifactNodeCopiesResponse{}
	for rows.Next() {
		// The overflow row proves more copies exist; do not include it.
		if len(resp.Copies) >= maxNodeCopies {
			resp.Truncated = true
			break
		}
		var c periscopepb.ArtifactNodeCopy
		var sizeBytes *uint64
		var updatedAt time.Time
		if scanErr := rows.Scan(&c.NodeId, &c.Role, &c.IsComplete, &sizeBytes, &updatedAt); scanErr != nil {
			// Fail closed: a decode failure is unavailable data, not "node absent".
			s.logger.WithError(scanErr).WithField("artifact_hash", artifactHash).Error("Failed to scan artifact node copy row")
			return nil, status.Error(codes.Internal, "failed to read artifact node copy rows")
		}
		if sizeBytes != nil {
			c.SizeBytes = int64(*sizeBytes)
		}
		c.UpdatedAtMs = updatedAt.UnixMilli()
		resp.Copies = append(resp.Copies, &c)
	}
	if err := rows.Err(); err != nil {
		return nil, status.Error(codes.Internal, "failed to read artifact node copy rows")
	}
	return resp, nil
}

func (s *PeriscopeServer) GetArtifactState(ctx context.Context, req *periscopepb.GetArtifactStateRequest) (*periscopepb.GetArtifactStateResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	requestID := req.GetRequestId()
	if requestID == "" {
		return nil, status.Error(codes.InvalidArgument, "request_id required")
	}

	// has_local_copy is derived from current node-copy presence. A present but
	// incomplete copy does not count; no node-copy telemetry yields NULL/unknown.
	query := `
		SELECT tenant_id, request_id, stream_id, content_type, stage,
		       progress_percent, error_message, requested_at, started_at, completed_at,
		       clip_start_unix, clip_stop_unix, segment_count, manifest_path,
		       file_path, s3_url, size_bytes, processing_node_id, updated_at, expires_at,
		       storage_location, sync_status,
		       if(nc.n = 0, NULL, nc.has_present > 0) AS has_local_copy,
		       is_synced,
		       is_finalized
		FROM artifact_state_current FINAL
		LEFT JOIN (
			SELECT artifact_hash, max(present AND is_complete) AS has_present, count() AS n
			FROM artifact_node_copy_current FINAL
			WHERE tenant_id = ?
			GROUP BY artifact_hash
		) nc ON nc.artifact_hash = request_id
		WHERE tenant_id = ? AND request_id = ?
	`

	var artifact periscopepb.ArtifactState
	var errorMessage, manifestPath, filePath, s3URL, processingNodeID, storageLocation, syncStatus *string
	var startedAt, completedAt *time.Time
	var clipStartUnix, clipStopUnix *int64
	var segmentCount *uint32
	var sizeBytes *uint64
	var requestedAt, updatedAt time.Time
	var expiresAt *time.Time
	var progressPercent uint8
	var hasLocalCopy, isSynced, isFinalized *bool

	err = periscopequerydb.QueryRow(ctx, s.clickhouse, query, tenantID, tenantID, requestID).Scan(
		&artifact.TenantId, &artifact.RequestId, &artifact.StreamId, &artifact.ContentType, &artifact.Stage,
		&progressPercent, &errorMessage, &requestedAt, &startedAt, &completedAt,
		&clipStartUnix, &clipStopUnix, &segmentCount, &manifestPath,
		&filePath, &s3URL, &sizeBytes, &processingNodeID, &updatedAt, &expiresAt,
		&storageLocation, &syncStatus, &hasLocalCopy, &isSynced, &isFinalized,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "artifact not found")
	}
	if err != nil {
		// Backend and decode failures are infrastructure errors, not absence.
		s.logger.WithError(err).WithField("request_id", requestID).Error("GetArtifactState query failed")
		return nil, wrapClickhouseError(err, "get artifact state")
	}

	artifact.ProgressPercent = uint32(progressPercent)
	artifact.ErrorMessage = errorMessage
	artifact.RequestedAt = timestamppb.New(requestedAt)
	if startedAt != nil {
		artifact.StartedAt = timestamppb.New(*startedAt)
	}
	if completedAt != nil {
		artifact.CompletedAt = timestamppb.New(*completedAt)
	}
	artifact.ClipStartUnix = clipStartUnix
	artifact.ClipStopUnix = clipStopUnix
	artifact.SegmentCount = segmentCount
	artifact.ManifestPath = manifestPath
	artifact.FilePath = filePath
	artifact.S3Url = s3URL
	artifact.SizeBytes = sizeBytes
	artifact.ProcessingNodeId = processingNodeID
	artifact.UpdatedAt = timestamppb.New(updatedAt)
	if expiresAt != nil {
		artifact.ExpiresAt = timestamppb.New(*expiresAt)
	}
	artifact.StorageLocation = storageLocation
	artifact.SyncStatus = syncStatus
	artifact.HasLocalCopy = hasLocalCopy
	artifact.IsSynced = isSynced
	artifact.IsFinalized = isFinalized

	return &periscopepb.GetArtifactStateResponse{
		Artifact: &artifact,
	}, nil
}

// GetArtifactStates returns a list of artifact states with optional filtering
func (s *PeriscopeServer) GetArtifactStates(ctx context.Context, req *periscopepb.GetArtifactStatesRequest) (*periscopepb.GetArtifactStatesResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	// Start count query in parallel
	streamID := req.GetStreamId()
	contentType := req.GetContentType()
	stage := req.GetStage()
	requestIDs := req.GetRequestIds()

	countQuery := `SELECT count(*) FROM artifact_state_current FINAL WHERE tenant_id = ?`
	countArgs := []any{tenantID}
	if streamID != "" {
		countQuery += " AND stream_id = ?"
		countArgs = append(countArgs, streamID)
	}
	if contentType != "" {
		countQuery += " AND content_type = ?"
		countArgs = append(countArgs, contentType)
	}
	if stage != "" {
		countQuery += " AND stage = ?"
		countArgs = append(countArgs, stage)
	}
	if len(requestIDs) > 0 {
		countQuery += " AND request_id IN (?)"
		countArgs = append(countArgs, requestIDs)
	}
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	// has_local_copy derives from current node-copy presence. The subquery's
	// tenant filter is the first bind parameter, so args lead with tenantID twice.
	query := `
		SELECT tenant_id, request_id, stream_id, content_type, stage,
		       progress_percent, error_message, requested_at, started_at, completed_at,
		       clip_start_unix, clip_stop_unix, segment_count, manifest_path,
		       file_path, s3_url, size_bytes, processing_node_id, updated_at, expires_at,
		       storage_location, sync_status,
		       if(nc.n = 0, NULL, nc.has_present > 0) AS has_local_copy,
		       is_synced,
		       is_finalized
		FROM artifact_state_current FINAL
		LEFT JOIN (
			SELECT artifact_hash, max(present AND is_complete) AS has_present, count() AS n
			FROM artifact_node_copy_current FINAL
			WHERE tenant_id = ?
			GROUP BY artifact_hash
		) nc ON nc.artifact_hash = request_id
		WHERE tenant_id = ?
	`
	args := []any{tenantID, tenantID}

	if streamID != "" {
		query += " AND stream_id = ?"
		args = append(args, streamID)
	}

	if contentType != "" {
		query += " AND content_type = ?"
		args = append(args, contentType)
	}

	if stage != "" {
		query += " AND stage = ?"
		args = append(args, stage)
	}

	if len(requestIDs) > 0 {
		query += " AND request_id IN (?)"
		args = append(args, requestIDs)
	}

	keysetCond, keysetArgs := buildKeysetCondition(params, "updated_at", "request_id")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBy(params, "updated_at", "request_id")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var artifacts []*periscopepb.ArtifactState
	artifactIndex := make(map[string]int)
	for rows.Next() {
		artifact := &periscopepb.ArtifactState{}
		var errorMessage, manifestPath, filePath, s3URL, processingNodeID, storageLocation, syncStatus *string
		var startedAt, completedAt *time.Time
		var clipStartUnix, clipStopUnix *int64
		var segmentCount *uint32
		var sizeBytes *uint64
		var requestedAt, updatedAt time.Time
		var expiresAt *time.Time
		var progressPercent uint8
		var hasLocalCopy, isSynced, isFinalized *bool

		err := rows.Scan(
			&artifact.TenantId, &artifact.RequestId, &artifact.StreamId, &artifact.ContentType, &artifact.Stage,
			&progressPercent, &errorMessage, &requestedAt, &startedAt, &completedAt,
			&clipStartUnix, &clipStopUnix, &segmentCount, &manifestPath,
			&filePath, &s3URL, &sizeBytes, &processingNodeID, &updatedAt, &expiresAt,
			&storageLocation, &syncStatus, &hasLocalCopy, &isSynced, &isFinalized,
		)
		if err != nil {
			// A scan failure means the result set is not fully decodable.
			return nil, status.Errorf(codes.Internal, "scan artifact state row: %v", err)
		}

		artifact.ProgressPercent = uint32(progressPercent)
		artifact.ErrorMessage = errorMessage
		artifact.RequestedAt = timestamppb.New(requestedAt)
		if startedAt != nil {
			artifact.StartedAt = timestamppb.New(*startedAt)
		}
		if completedAt != nil {
			artifact.CompletedAt = timestamppb.New(*completedAt)
		}
		artifact.ClipStartUnix = clipStartUnix
		artifact.ClipStopUnix = clipStopUnix
		artifact.SegmentCount = segmentCount
		artifact.ManifestPath = manifestPath
		artifact.FilePath = filePath
		artifact.S3Url = s3URL
		artifact.SizeBytes = sizeBytes
		artifact.ProcessingNodeId = processingNodeID
		artifact.UpdatedAt = timestamppb.New(updatedAt)
		if expiresAt != nil {
			artifact.ExpiresAt = timestamppb.New(*expiresAt)
		}
		artifact.StorageLocation = storageLocation
		artifact.SyncStatus = syncStatus
		artifact.HasLocalCopy = hasLocalCopy
		artifact.IsSynced = isSynced
		artifact.IsFinalized = isFinalized

		if idx, ok := artifactIndex[artifact.GetRequestId()]; ok {
			if preferArtifactState(artifact, artifacts[idx]) {
				artifacts[idx] = artifact
			}
			continue
		}
		artifactIndex[artifact.GetRequestId()] = len(artifacts)
		artifacts = append(artifacts, artifact)
	}
	// Iteration failures surface via rows.Err(); returning partial rows would
	// make pagination and counts look authoritative when they are not.
	if err := rows.Err(); err != nil {
		return nil, status.Errorf(codes.Internal, "iterate artifact state rows: %v", err)
	}

	resultsLen := len(artifacts)
	if resultsLen > params.Limit {
		artifacts = artifacts[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(artifacts)
	}

	// Wait for parallel count query
	total := count.Total()

	var startCursor, endCursor string
	if len(artifacts) > 0 {
		startCursor = pagination.EncodeCursor(artifacts[0].UpdatedAt.AsTime(), artifacts[0].RequestId)
		endCursor = pagination.EncodeCursor(artifacts[len(artifacts)-1].UpdatedAt.AsTime(), artifacts[len(artifacts)-1].RequestId)
	}

	return &periscopepb.GetArtifactStatesResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Artifacts:  artifacts,
	}, nil
}

func preferArtifactState(candidate, current *periscopepb.ArtifactState) bool {
	if candidate == nil {
		return false
	}
	if current == nil {
		return true
	}
	candidateTime := artifactUpdatedAt(candidate)
	currentTime := artifactUpdatedAt(current)
	if !candidateTime.Equal(currentTime) {
		return candidateTime.After(currentTime)
	}
	return artifactStageRank(candidate.GetStage()) > artifactStageRank(current.GetStage())
}

func artifactUpdatedAt(artifact *periscopepb.ArtifactState) time.Time {
	if artifact == nil || artifact.GetUpdatedAt() == nil {
		return time.Time{}
	}
	return artifact.GetUpdatedAt().AsTime()
}

func artifactStageRank(stage string) int {
	switch strings.ToLower(stage) {
	case "failed", "failed_terminal", "error", "deleted", "evicted", "lost_local":
		return 100
	case "completed", "complete", "done", "ready", "synced":
		return 90
	case "processing":
		return 60
	case "queued", "progress":
		return 40
	case "requested", "uploading", "started", "recording":
		return 20
	default:
		return 0
	}
}

// ============================================================================
// AggregatedAnalyticsService Implementation (Materialized Views)
// ============================================================================

// GetStreamConnectionHourly returns hourly connection aggregates from stream_connection_hourly MV
func (s *PeriscopeServer) GetStreamConnectionHourly(ctx context.Context, req *periscopepb.GetStreamConnectionHourlyRequest) (*periscopepb.GetStreamConnectionHourlyResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	streamID := req.GetStreamId()

	// Build count query
	countQuery := `SELECT count(*) FROM stream_connection_hourly WHERE tenant_id = ? AND hour >= ? AND hour <= ?`
	countArgs := []any{tenantID, startTime, endTime}
	if streamID != "" {
		countQuery += " AND stream_id = ?"
		countArgs = append(countArgs, streamID)
	}
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	// AggregatingMergeTree requires Merge functions to read aggregated values
	query := `
		SELECT hour, tenant_id, stream_id,
		       sum(total_bytes) as total_bytes,
		       uniqCombinedMerge(unique_viewers_state) as unique_viewers,
		       sum(total_sessions) as total_sessions
		FROM stream_connection_hourly
		WHERE tenant_id = ? AND hour >= ? AND hour <= ?
	`
	args := []any{tenantID, startTime, endTime}

	if streamID != "" {
		query += " AND stream_id = ?"
		args = append(args, streamID)
	}

	query += " GROUP BY hour, tenant_id, stream_id"

	if params.Cursor != nil {
		if params.Direction == pagination.Backward {
			query = `SELECT * FROM (` + query + `) WHERE (hour, stream_id) > (?, ?)`
		} else {
			query = `SELECT * FROM (` + query + `) WHERE (hour, stream_id) < (?, ?)`
		}
		args = append(args, params.Cursor.Timestamp, params.Cursor.ID)
	}

	if params.Direction == pagination.Backward {
		query += " ORDER BY hour ASC, stream_id"
	} else {
		query += " ORDER BY hour DESC, stream_id"
	}
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var records []*periscopepb.StreamConnectionHourly
	for rows.Next() {
		var hour time.Time
		var tenantIDStr, streamID string
		var totalBytes, uniqueViewers, totalSessions uint64

		err := rows.Scan(&hour, &tenantIDStr, &streamID, &totalBytes, &uniqueViewers, &totalSessions)
		if err != nil {
			s.logger.WithError(err).Error("Failed to scan stream_connection_hourly row")
			continue
		}

		records = append(records, &periscopepb.StreamConnectionHourly{
			Id:            fmt.Sprintf("%s_%s", hour.Format(time.RFC3339), streamID),
			Hour:          timestamppb.New(hour),
			TenantId:      tenantIDStr,
			StreamId:      streamID,
			TotalBytes:    totalBytes,
			UniqueViewers: uniqueViewers,
			TotalSessions: totalSessions,
		})
	}

	resultsLen := len(records)
	if resultsLen > params.Limit {
		records = records[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(records)
	}

	total := count.Total()

	var startCursor, endCursor string
	if len(records) > 0 {
		startCursor = pagination.EncodeCursor(records[0].Hour.AsTime(), records[0].StreamId)
		endCursor = pagination.EncodeCursor(records[len(records)-1].Hour.AsTime(), records[len(records)-1].StreamId)
	}

	return &periscopepb.GetStreamConnectionHourlyResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Records:    records,
	}, nil
}

// GetClientMetrics5M returns 5-minute client metrics aggregates from client_qoe_5m MV
func (s *PeriscopeServer) GetClientMetrics5M(ctx context.Context, req *periscopepb.GetClientMetrics5MRequest) (*periscopepb.GetClientMetrics5MResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	streamID := req.GetStreamId()
	nodeID := req.GetNodeId()

	// Build count query
	where := `tenant_id = ? AND timestamp_5m >= ? AND timestamp_5m <= ?`
	args := []any{tenantID, startTime, endTime}
	if streamID != "" {
		where += " AND stream_id = ?"
		args = append(args, streamID)
	}
	if nodeID != "" {
		where += " AND node_id = ?"
		args = append(args, nodeID)
	}
	buckets := clientQoeBuckets(where)
	count := s.countAsync(ctx, `SELECT count(*) FROM (`+buckets+`)`, append([]any{}, args...)...)
	defer count.Close()

	query := `
		SELECT timestamp_5m, tenant_id, stream_id, node_id, bucket_active_sessions,
		       bucket_avg_bw_in, bucket_avg_bw_out, bucket_avg_connection_time, bucket_pkt_loss_rate
		FROM (` + buckets + `)
		WHERE 1 = 1
	`

	if params.Cursor != nil {
		if params.Direction == pagination.Backward {
			query += " AND (timestamp_5m, stream_id, node_id) > (?, ?, ?)"
		} else {
			query += " AND (timestamp_5m, stream_id, node_id) < (?, ?, ?)"
		}
		// Cursor ID is compound: "stream_id|node_id"
		cursorStreamID := params.Cursor.ID
		cursorNodeID := ""
		if parts := strings.SplitN(params.Cursor.ID, "|", 2); len(parts) == 2 {
			cursorStreamID = parts[0]
			cursorNodeID = parts[1]
		}
		args = append(args, params.Cursor.Timestamp, cursorStreamID, cursorNodeID)
	}

	if params.Direction == pagination.Backward {
		query += " ORDER BY timestamp_5m ASC, stream_id, node_id"
	} else {
		query += " ORDER BY timestamp_5m DESC, stream_id, node_id"
	}
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var records []*periscopepb.ClientMetrics5M
	for rows.Next() {
		var timestamp time.Time
		var tenantIDStr, streamIDStr, nodeIDStr string
		var activeSessions uint32
		var avgBwIn, avgBwOut float64
		var avgConnTime float32
		var pktLossRate sql.NullFloat64

		err := rows.Scan(&timestamp, &tenantIDStr, &streamIDStr, &nodeIDStr, &activeSessions,
			&avgBwIn, &avgBwOut, &avgConnTime, &pktLossRate)
		if err != nil {
			s.logger.WithError(err).Error("Failed to scan client_qoe_5m row")
			continue
		}

		record := &periscopepb.ClientMetrics5M{
			Id:                fmt.Sprintf("%s_%s_%s", timestamp.Format(time.RFC3339), streamIDStr, nodeIDStr),
			Timestamp:         timestamppb.New(timestamp),
			TenantId:          tenantIDStr,
			StreamId:          streamIDStr,
			NodeId:            nodeIDStr,
			ActiveSessions:    activeSessions,
			AvgBandwidthIn:    sanitizeFloat64(avgBwIn),
			AvgBandwidthOut:   sanitizeFloat64(avgBwOut),
			AvgConnectionTime: sanitizeFloat32(float64(avgConnTime)),
		}
		if pktLossRate.Valid {
			v := sanitizeFloat32(pktLossRate.Float64)
			record.PacketLossRate = &v
		}
		records = append(records, record)
	}

	resultsLen := len(records)
	if resultsLen > params.Limit {
		records = records[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(records)
	}

	total := count.Total()

	var startCursor, endCursor string
	if len(records) > 0 {
		// Encode compound ID: "stream_id|node_id" for proper 3-tuple pagination
		startCursor = pagination.EncodeCursor(records[0].Timestamp.AsTime(), records[0].StreamId+"|"+records[0].NodeId)
		endCursor = pagination.EncodeCursor(records[len(records)-1].Timestamp.AsTime(), records[len(records)-1].StreamId+"|"+records[len(records)-1].NodeId)
	}

	return &periscopepb.GetClientMetrics5MResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Records:    records,
	}, nil
}

// GetQualityTierDaily returns daily quality tier distribution from quality_tier_daily MV
func (s *PeriscopeServer) GetQualityTierDaily(ctx context.Context, req *periscopepb.GetQualityTierDailyRequest) (*periscopepb.GetQualityTierDailyResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	streamID := req.GetStreamId()

	// Build count query
	countQuery := `SELECT count(*) FROM quality_tier_daily WHERE tenant_id = ? AND day >= toDate(?) AND day <= toDate(?)`
	countArgs := []any{tenantID, startTime, endTime}
	if streamID != "" {
		countQuery += " AND stream_id = ?"
		countArgs = append(countArgs, streamID)
	}
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	// SummingMergeTree sums numeric columns - need to SUM in query
	query := `
			SELECT day, tenant_id, stream_id,
			       sum(tier_2160p_minutes), sum(tier_1440p_minutes), sum(tier_1080p_minutes),
			       sum(tier_720p_minutes), sum(tier_480p_minutes), sum(tier_sd_minutes),
			       any(primary_tier), sum(codec_h264_minutes), sum(codec_h265_minutes),
			       sum(codec_vp9_minutes), sum(codec_av1_minutes),
			       avg(avg_bitrate), avg(avg_fps)
			FROM quality_tier_daily
			WHERE tenant_id = ? AND day >= toDate(?) AND day <= toDate(?)
		`
	args := []any{tenantID, startTime, endTime}

	if streamID != "" {
		query += " AND stream_id = ?"
		args = append(args, streamID)
	}

	query += " GROUP BY day, tenant_id, stream_id"

	if params.Cursor != nil {
		if params.Direction == pagination.Backward {
			query = `SELECT * FROM (` + query + `) WHERE (day, stream_id) > (?, ?)`
		} else {
			query = `SELECT * FROM (` + query + `) WHERE (day, stream_id) < (?, ?)`
		}
		args = append(args, params.Cursor.Timestamp, params.Cursor.ID)
	}

	if params.Direction == pagination.Backward {
		query += " ORDER BY day ASC, stream_id"
	} else {
		query += " ORDER BY day DESC, stream_id"
	}
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var records []*periscopepb.QualityTierDaily
	for rows.Next() {
		var day time.Time
		var tenantIDStr, streamIDStr, primaryTier string
		var tier2160p, tier1440p, tier1080p, tier720p, tier480p, tierSD, codecH264, codecH265, codecVp9, codecAv1, avgBitrate uint32
		var avgFps float32

		err := rows.Scan(&day, &tenantIDStr, &streamIDStr, &tier2160p, &tier1440p, &tier1080p, &tier720p, &tier480p, &tierSD,
			&primaryTier, &codecH264, &codecH265, &codecVp9, &codecAv1, &avgBitrate, &avgFps)
		if err != nil {
			s.logger.WithError(err).Error("Failed to scan quality_tier_daily row")
			continue
		}

		records = append(records, &periscopepb.QualityTierDaily{
			Id:                fmt.Sprintf("%s_%s", day.Format("2006-01-02"), streamIDStr),
			Day:               timestamppb.New(day),
			TenantId:          tenantIDStr,
			StreamId:          streamIDStr,
			Tier_2160PMinutes: tier2160p,
			Tier_1440PMinutes: tier1440p,
			Tier_1080PMinutes: tier1080p,
			Tier_720PMinutes:  tier720p,
			Tier_480PMinutes:  tier480p,
			TierSdMinutes:     tierSD,
			PrimaryTier:       primaryTier,
			CodecH264Minutes:  codecH264,
			CodecH265Minutes:  codecH265,
			CodecVp9Minutes:   codecVp9,
			CodecAv1Minutes:   codecAv1,
			AvgBitrate:        avgBitrate,
			AvgFps:            avgFps,
		})
	}

	resultsLen := len(records)
	if resultsLen > params.Limit {
		records = records[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(records)
	}

	total := count.Total()

	var startCursor, endCursor string
	if len(records) > 0 {
		startCursor = pagination.EncodeCursor(records[0].Day.AsTime(), records[0].StreamId)
		endCursor = pagination.EncodeCursor(records[len(records)-1].Day.AsTime(), records[len(records)-1].StreamId)
	}

	return &periscopepb.GetQualityTierDailyResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Records:    records,
	}, nil
}

// GetStreamAnalyticsSummary returns range aggregates derived from materialized views only.
func (s *PeriscopeServer) GetStreamAnalyticsSummary(ctx context.Context, req *periscopepb.GetStreamAnalyticsSummaryRequest) (*periscopepb.GetStreamAnalyticsSummaryResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	streamID := req.GetStreamId()
	if streamID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id required")
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	summary := &periscopepb.StreamAnalyticsSummary{
		TenantId:  tenantID,
		StreamId:  streamID,
		TimeRange: req.GetTimeRange(),
	}
	// Ensure non-null GraphQL contract for rangeQuality even if the query returns no rows.
	summary.RangeQuality = &periscopepb.QualityTierSummary{}
	// Rollups represent whole five-minute windows. Include the window that
	// overlaps the requested start; exact session predicates retain startTime.
	bucketStart := startTime.Truncate(5 * time.Minute)
	var totalSessionsVal int64
	var totalSessionSecondsVal int64
	var totalBytesVal int64

	// Viewer concurrency summary from finalized viewer usage windows.
	{
		var avgViewers sql.NullFloat64
		var peakViewers sql.NullInt64
		err := periscopequerydb.QueryRow(ctx, s.clickhouse, `
			SELECT avg(viewer_count), max(viewer_count)
			FROM (
				SELECT window_start, toInt64(uniqExact(node_id, session_id)) AS viewer_count
				FROM periscope.viewer_usage_5m_v
				WHERE tenant_id = ? AND stream_id = ? AND window_start >= ? AND window_start < ?
				GROUP BY window_start
			)
		`, tenantID, streamID, bucketStart, endTime).Scan(&avgViewers, &peakViewers)
		if err == nil {
			if avgViewers.Valid {
				summary.RangeAvgViewers = sanitizeFloat32(avgViewers.Float64)
			}
			if peakViewers.Valid {
				summary.RangePeakConcurrentViewers = uint32(peakViewers.Int64)
			}
		}
	}

	// Stream health aggregates from stream_health_5m
	{
		var avgBufferHealth, avgFps sql.NullFloat64
		var avgBitrate sql.NullFloat64
		var rebufferCount, issueCount, bufferDryCount sql.NullInt64
		err := periscopequerydb.QueryRow(ctx, s.clickhouse, `
			SELECT `+streamHealthMean("buffer_health")+`, `+streamHealthMean("bitrate")+`, `+streamHealthMean("fps")+`,
			       sum(rebuffer_count), sum(issue_count), sum(buffer_dry_count)
			FROM periscope.stream_health_5m
			WHERE tenant_id = ? AND stream_id = ? AND timestamp_5m >= ? AND timestamp_5m < ?
		`, tenantID, streamID, bucketStart, endTime).Scan(&avgBufferHealth, &avgBitrate, &avgFps, &rebufferCount, &issueCount, &bufferDryCount)
		if err == nil {
			if avgBufferHealth.Valid {
				summary.RangeAvgBufferHealth = sanitizeFloat32(avgBufferHealth.Float64)
			}
			if avgBitrate.Valid {
				safe := sanitizeFloat64(avgBitrate.Float64)
				if safe < 0 {
					safe = 0
				}
				summary.RangeAvgBitrate = uint32(safe)
			}
			if avgFps.Valid {
				summary.RangeAvgFps = sanitizeFloat32(avgFps.Float64)
			}
			if rebufferCount.Valid {
				summary.RangeRebufferCount = rebufferCount.Int64
			}
			if issueCount.Valid {
				summary.RangeIssueCount = issueCount.Int64
			}
			if bufferDryCount.Valid {
				summary.RangeBufferDryCount = bufferDryCount.Int64
			}
		}
	}

	// Client QoE aggregates from client_qoe_5m
	{
		var pktLossRate, avgConnTime sql.NullFloat64
		err := periscopequerydb.QueryRow(ctx, s.clickhouse, `
			SELECT `+clientQoeLossRate+`, sum(connection_time_sum) / nullIf(sum(qoe_samples), 0)
			FROM periscope.client_qoe_5m
			WHERE tenant_id = ? AND stream_id = ? AND timestamp_5m >= ? AND timestamp_5m < ?
		`, tenantID, streamID, bucketStart, endTime).Scan(&pktLossRate, &avgConnTime)
		if err == nil {
			if pktLossRate.Valid {
				summary.RangePacketLossRate = sanitizeFloat32(pktLossRate.Float64)
			}
			if avgConnTime.Valid {
				summary.RangeAvgConnectionTime = sanitizeFloat32(avgConnTime.Float64)
			}
		}
	}

	// Viewer duration and session counts combine finalized 5-minute usage with
	// current session facts that have not appeared in the usage ledger yet.
	{
		var totalSessionSeconds, totalBytes, egressBytes, uniqueViewers, totalSessions sql.NullInt64
		err := periscopequerydb.QueryRow(ctx, s.clickhouse, `
			WITH `+dbqueries.ViewerLifecyclesCTE("tenant_id = ? AND stream_id = ?")+`
			SELECT
				toInt64(COALESCE(sum(seconds_observed), 0)),
				toInt64(COALESCE(sum(total_bytes_observed), 0)),
				toInt64(COALESCE(sum(down_bytes_observed), 0)),
				toInt64(uniqExact(session_key)),
				toInt64(uniqExact(session_key))
			FROM (
				SELECT
					toUInt64(seconds_observed) AS seconds_observed,
					toUInt64(up_bytes_observed + down_bytes_observed) AS total_bytes_observed,
					toUInt64(down_bytes_observed) AS down_bytes_observed,
					concat(toString(node_id), '|', session_id) AS session_key
				FROM periscope.viewer_usage_5m_v
				WHERE tenant_id = ? AND stream_id = ? AND window_start >= ? AND window_start < ?
				UNION ALL
				SELECT
					toUInt64(greatest(0, dateDiff('second', greatest(lifecycle_started_at, ?), least(lifecycle_ended_at, ?)))) AS seconds_observed,
					toUInt64(0) AS total_bytes_observed,
					toUInt64(0) AS down_bytes_observed,
					concat(toString(node_id), '|', session_id) AS session_key
				FROM viewer_lifecycles
				WHERE lifecycle_started_at < ?
				  AND lifecycle_ended_at >= ?
				  AND (lifecycle_open OR (tenant_id, node_id, session_id) NOT IN (
				      SELECT tenant_id, node_id, session_id
				      FROM periscope.viewer_usage_5m_v
				      WHERE tenant_id = ? AND stream_id = ? AND window_start >= ? AND window_start < ?
				  ))
			)
		`, tenantID, streamID, tenantID, streamID, bucketStart, endTime, startTime, endTime, endTime, startTime, tenantID, streamID, bucketStart, endTime).Scan(&totalSessionSeconds, &totalBytes, &egressBytes, &uniqueViewers, &totalSessions)
		if err == nil {
			if totalSessionSeconds.Valid {
				summary.RangeViewerHours = float32(totalSessionSeconds.Int64) / 3600.0
				totalSessionSecondsVal = totalSessionSeconds.Int64
			}
			if totalBytes.Valid {
				totalBytesVal = totalBytes.Int64
			}
			if uniqueViewers.Valid {
				summary.RangeUniqueViewers = uniqueViewers.Int64
			}
			if totalSessions.Valid {
				summary.RangeTotalSessions = totalSessions.Int64
				totalSessionsVal = totalSessions.Int64
			}
		}
	}
	// Egress is delivery-plane usage (playback + restream); audience/session
	// fields above intentionally remain playback-only.
	{
		var egressBytes sql.NullInt64
		err := periscopequerydb.QueryRow(ctx, s.clickhouse, `
			SELECT toInt64(COALESCE(sum(down_bytes_observed), 0))
			FROM periscope.delivery_usage_5m_v
			WHERE tenant_id = ? AND stream_id = ? AND window_start >= ? AND window_start < ?
		`, tenantID, streamID, bucketStart, endTime).Scan(&egressBytes)
		if err == nil && egressBytes.Valid {
			summary.RangeEgressBytes = egressBytes.Int64
			summary.RangeEgressGb = float32(float64(egressBytes.Int64) / (1024.0 * 1024.0 * 1024.0))
		}
	}

	// Current session geography is available before finalized usage ledgers.
	{
		var uniqueCountries sql.NullInt64
		err := periscopequerydb.QueryRow(ctx, s.clickhouse, `
			WITH `+dbqueries.ViewerLifecyclesCTE("tenant_id = ? AND stream_id = ?")+`
			SELECT uniqExact(country_code)
			FROM viewer_lifecycles
			WHERE lifecycle_started_at <= ?
			  AND lifecycle_ended_at >= ?
			  AND country_code != ''
		`, tenantID, streamID, endTime, startTime).Scan(&uniqueCountries)
		if err == nil && uniqueCountries.Valid {
			summary.RangeUniqueCountries = int32(uniqueCountries.Int64)
		}
	}

	if totalSessionsVal > 0 {
		summary.RangeAvgSessionSeconds = float32(totalSessionSecondsVal) / float32(totalSessionsVal)
		summary.RangeAvgBytesPerSession = float32(totalBytesVal) / float32(totalSessionsVal)
		summary.RangeTotalViews = totalSessionsVal
	}

	// Quality tier summary from quality_tier_daily
	{
		var tier2160p, tier1440p, tier1080p, tier720p, tier480p, tierSD sql.NullInt64
		var codecH264, codecH265, codecVp9, codecAv1 sql.NullInt64
		err := periscopequerydb.QueryRow(ctx, s.clickhouse, `
			SELECT sum(tier_2160p_minutes), sum(tier_1440p_minutes), sum(tier_1080p_minutes),
			       sum(tier_720p_minutes), sum(tier_480p_minutes), sum(tier_sd_minutes),
			       sum(codec_h264_minutes), sum(codec_h265_minutes),
			       sum(codec_vp9_minutes), sum(codec_av1_minutes)
			FROM periscope.quality_tier_daily
			WHERE tenant_id = ? AND stream_id = ? AND day >= toDate(?) AND day <= toDate(?)
		`, tenantID, streamID, startTime, endTime).Scan(&tier2160p, &tier1440p, &tier1080p, &tier720p, &tier480p, &tierSD, &codecH264, &codecH265, &codecVp9, &codecAv1)
		if err == nil {
			summary.RangeQuality = &periscopepb.QualityTierSummary{
				Tier_2160PMinutes: uint32(nullInt64Value(tier2160p)),
				Tier_1440PMinutes: uint32(nullInt64Value(tier1440p)),
				Tier_1080PMinutes: uint32(nullInt64Value(tier1080p)),
				Tier_720PMinutes:  uint32(nullInt64Value(tier720p)),
				Tier_480PMinutes:  uint32(nullInt64Value(tier480p)),
				TierSdMinutes:     uint32(nullInt64Value(tierSD)),
				CodecH264Minutes:  uint32(nullInt64Value(codecH264)),
				CodecH265Minutes:  uint32(nullInt64Value(codecH265)),
				CodecVp9Minutes:   uint32(nullInt64Value(codecVp9)),
				CodecAv1Minutes:   uint32(nullInt64Value(codecAv1)),
			}
		}
	}

	return &periscopepb.GetStreamAnalyticsSummaryResponse{Summary: summary}, nil
}

// GetStreamAnalyticsSummaries returns bulk stream analytics summaries with share percentages.
// This aggregates finalized viewer usage facts for all streams in a tenant, sorted by the requested field.
// Uses keyset pagination with raw integer sort keys (egress_bytes, viewer_seconds) for precision.
func (s *PeriscopeServer) GetStreamAnalyticsSummaries(ctx context.Context, req *periscopepb.GetStreamAnalyticsSummariesRequest) (*periscopepb.GetStreamAnalyticsSummariesResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	// Map sort field to raw integer column for keyset precision
	// Display values (egress_gb, viewer_hours) are derived but we sort/cursor by raw integers
	var sortField string
	switch req.GetSortBy() {
	case periscopepb.StreamSummarySortField_STREAM_SUMMARY_SORT_FIELD_UNIQUE_VIEWERS:
		sortField = "unique_viewers"
	case periscopepb.StreamSummarySortField_STREAM_SUMMARY_SORT_FIELD_TOTAL_VIEWS:
		sortField = "total_views"
	case periscopepb.StreamSummarySortField_STREAM_SUMMARY_SORT_FIELD_VIEWER_HOURS:
		sortField = "viewer_seconds"
	default:
		sortField = "egress_bytes"
	}

	sortDesc := req.GetSortOrder() != commonpb.SortOrder_SORT_ORDER_ASC
	sortOrder := "DESC"
	if !sortDesc {
		sortOrder = "ASC"
	}

	// Build keyset WHERE clause if cursor provided
	// Cursor stores raw int64 sort_key + stream_id
	keysetWhere := ""
	var keysetArgs []any
	if params.Cursor != nil {
		cursorSortKey := params.Cursor.GetSortKey() // raw int64 from sk: cursor
		cursorStreamID := params.Cursor.ID

		if params.Direction == pagination.Backward {
			if sortDesc {
				keysetWhere = fmt.Sprintf("AND (%s, stream_id) > (?, ?)", sortField)
			} else {
				keysetWhere = fmt.Sprintf("AND (%s, stream_id) < (?, ?)", sortField)
			}
		} else {
			if sortDesc {
				keysetWhere = fmt.Sprintf("AND (%s, stream_id) < (?, ?)", sortField)
			} else {
				keysetWhere = fmt.Sprintf("AND (%s, stream_id) > (?, ?)", sortField)
			}
		}
		keysetArgs = []any{cursorSortKey, cursorStreamID}
	}

	// For backward pagination, reverse the sort order in query, then reverse results
	querySortOrder := sortOrder
	if params.Direction == pagination.Backward {
		if sortDesc {
			querySortOrder = "ASC"
		} else {
			querySortOrder = "DESC"
		}
	}

	// Query human audience metrics from viewer usage and egress from the shared
	// delivery ledger. Raw integer
	// columns (egress_bytes, viewer_seconds) are used for sort/keyset precision;
	// derived columns (egress_gb, viewer_hours) are for display only.
	query := fmt.Sprintf(`
		WITH usage_rows AS (
			SELECT
				stream_id,
				concat(toString(node_id), '|', session_id) AS session_key,
				toInt64(0) AS egress_bytes,
				toInt64(seconds_observed) AS viewer_seconds
			FROM periscope.viewer_usage_5m_v
			WHERE tenant_id = ? AND window_start >= ? AND window_start < ?
			UNION ALL
			SELECT stream_id, '' AS session_key,
				toInt64(down_bytes_observed) AS egress_bytes,
				toInt64(0) AS viewer_seconds
			FROM periscope.delivery_usage_5m_v
			WHERE tenant_id = ? AND window_start >= ? AND window_start < ?
		),
		stream_totals AS (
			SELECT stream_id,
				toInt64(uniqExactIf(session_key, session_key != '')) AS total_views,
				toInt64(uniqExactIf(session_key, session_key != '')) AS unique_viewers,
				toInt64(sum(egress_bytes)) AS egress_bytes,
				toInt64(sum(viewer_seconds)) AS viewer_seconds
			FROM usage_rows
			GROUP BY stream_id
		),
		combined AS (
			SELECT
				stream_id,
				total_views,
				unique_viewers,
				egress_bytes,
				viewer_seconds
			FROM stream_totals
		),
		with_shares AS (
			SELECT
				stream_id,
				total_views,
				unique_viewers,
				egress_bytes,
				viewer_seconds,
				egress_bytes / (1024.0 * 1024.0 * 1024.0) as egress_gb,
				viewer_seconds / 3600.0 as viewer_hours,
				total_views * 100.0 / nullIf(sum(total_views) OVER (), 0) as views_share_pct,
				unique_viewers * 100.0 / nullIf(sum(unique_viewers) OVER (), 0) as viewers_share_pct,
				egress_bytes * 100.0 / nullIf(sum(egress_bytes) OVER (), 0) as egress_share_pct,
				viewer_seconds * 100.0 / nullIf(sum(viewer_seconds) OVER (), 0) as viewer_hours_share_pct
			FROM combined
		)
		SELECT stream_id, total_views, unique_viewers, egress_bytes, viewer_seconds,
		       egress_gb, viewer_hours,
		       views_share_pct, viewers_share_pct, egress_share_pct, viewer_hours_share_pct
		FROM with_shares
		WHERE 1=1 %s
		ORDER BY %s %s, stream_id %s
		LIMIT ?
	`, keysetWhere, sortField, querySortOrder, querySortOrder)

	// Build query args
	args := []any{
		tenantID, startTime, endTime,
		tenantID, startTime, endTime,
	}
	args = append(args, keysetArgs...)
	args = append(args, params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var summaries []*periscopepb.StreamAnalyticsSummary

	for rows.Next() {
		var streamID string
		var totalViews, uniqueViewers, egressBytes, viewerSeconds int64
		var egressGb, viewerHours, viewsSharePct, viewersSharePct, egressSharePct, viewerHoursSharePct sql.NullFloat64

		if err := rows.Scan(&streamID, &totalViews, &uniqueViewers, &egressBytes, &viewerSeconds,
			&egressGb, &viewerHours,
			&viewsSharePct, &viewersSharePct, &egressSharePct, &viewerHoursSharePct); err != nil {
			s.logger.WithError(err).Error("Failed to scan stream summary row")
			continue
		}

		summary := &periscopepb.StreamAnalyticsSummary{
			TenantId:           tenantID,
			StreamId:           streamID,
			TimeRange:          req.GetTimeRange(),
			RangeTotalViews:    totalViews,
			RangeUniqueViewers: uniqueViewers,
			RangeEgressBytes:   egressBytes,
			RangeViewerSeconds: viewerSeconds,
			RangeQuality:       &periscopepb.QualityTierSummary{},
		}

		if egressGb.Valid {
			summary.RangeEgressGb = sanitizeFloat32(egressGb.Float64)
		}
		if viewerHours.Valid {
			summary.RangeViewerHours = sanitizeFloat32(viewerHours.Float64)
		}
		if egressSharePct.Valid {
			val := sanitizeFloat32(egressSharePct.Float64)
			summary.RangeEgressSharePercent = &val
		}
		if viewersSharePct.Valid {
			val := sanitizeFloat32(viewersSharePct.Float64)
			summary.RangeViewerSharePercent = &val
		}
		if viewerHoursSharePct.Valid {
			val := sanitizeFloat32(viewerHoursSharePct.Float64)
			summary.RangeViewerHoursSharePercent = &val
		}

		summaries = append(summaries, summary)
	}

	// Check if there are more results
	hasMore := len(summaries) > params.Limit
	if hasMore {
		summaries = summaries[:params.Limit]
	}

	// Reverse results for backward pagination
	if params.Direction == pagination.Backward {
		slices.Reverse(summaries)
	}

	// Get total count
	var totalCount int64
	countRow := periscopequerydb.QueryRow(ctx, s.clickhouse, `
		SELECT count(DISTINCT stream_id) FROM (
			SELECT stream_id FROM periscope.viewer_usage_5m_v
			WHERE tenant_id = ? AND window_start >= ? AND window_start < ?
			UNION ALL
			SELECT stream_id FROM periscope.delivery_usage_5m_v
			WHERE tenant_id = ? AND window_start >= ? AND window_start < ?
		)
	`, tenantID, startTime, endTime, tenantID, startTime, endTime)
	if err := countRow.Scan(&totalCount); err != nil {
		s.logger.WithError(err).Warn("Failed to get stream analytics summaries total count")
	}

	// Build keyset cursors using raw integer sort keys from proto fields
	var startCursor, endCursor string
	if len(summaries) > 0 {
		first := summaries[0]
		last := summaries[len(summaries)-1]

		startCursor = buildStreamSummaryCursor(first, sortField)
		endCursor = buildStreamSummaryCursor(last, sortField)
	}

	hasPrevious := params.Cursor != nil
	if params.Direction == pagination.Backward {
		hasPrevious, hasMore = hasMore, hasPrevious
	}

	resp := &periscopepb.GetStreamAnalyticsSummariesResponse{
		Pagination: &commonpb.CursorPaginationResponse{
			TotalCount:      int32(totalCount),
			HasNextPage:     hasMore,
			HasPreviousPage: hasPrevious,
		},
		Summaries:  summaries,
		TotalCount: totalCount,
	}
	if startCursor != "" {
		resp.Pagination.StartCursor = &startCursor
	}
	if endCursor != "" {
		resp.Pagination.EndCursor = &endCursor
	}

	return resp, nil
}

// buildStreamSummaryCursor creates a keyset cursor using raw integer sort keys from proto fields.
func buildStreamSummaryCursor(summary *periscopepb.StreamAnalyticsSummary, sortField string) string {
	var sortKey int64
	switch sortField {
	case "egress_bytes":
		sortKey = summary.RangeEgressBytes
	case "viewer_seconds":
		sortKey = summary.RangeViewerSeconds
	case "unique_viewers":
		sortKey = summary.RangeUniqueViewers
	case "total_views":
		sortKey = summary.RangeTotalViews
	}
	return pagination.EncodeCursorWithSortKey(sortKey, summary.StreamId)
}

// GetStorageUsage returns storage usage records from storage_snapshots table
func (s *PeriscopeServer) GetStorageUsage(ctx context.Context, req *periscopepb.GetStorageUsageRequest) (*periscopepb.GetStorageUsageResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	nodeID := req.GetNodeId()
	storageScope := req.GetStorageScope()

	// Build count query
	countQuery := `SELECT count(*) FROM storage_snapshots WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?`
	countArgs := []any{tenantID, startTime, endTime}
	if nodeID != "" {
		countQuery += " AND node_id = ?"
		countArgs = append(countArgs, nodeID)
	}
	if storageScope != "" {
		countQuery += " AND storage_scope = ?"
		countArgs = append(countArgs, storageScope)
	}
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	query := `
		SELECT timestamp, tenant_id, node_id, storage_scope, total_bytes, file_count,
		       dvr_bytes, clip_bytes, vod_bytes,
		       frozen_dvr_bytes, frozen_clip_bytes, frozen_vod_bytes
		FROM storage_snapshots
		WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?
	`
	args := []any{tenantID, startTime, endTime}

	if nodeID != "" {
		query += " AND node_id = ?"
		args = append(args, nodeID)
	}
	if storageScope != "" {
		query += " AND storage_scope = ?"
		args = append(args, storageScope)
	}

	keysetCond, keysetArgs := buildKeysetCondition(params, "timestamp", "concat(storage_scope, ':', node_id)")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBy(params, "timestamp", "concat(storage_scope, ':', node_id)")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var records []*periscopepb.StorageUsageRecord
	for rows.Next() {
		var timestamp time.Time
		var tenantIDStr, nodeIDStr, storageScopeStr string
		var totalBytes, dvrBytes, clipBytes, vodBytes uint64
		var frozenDvrBytes, frozenClipBytes, frozenVodBytes uint64
		var fileCount uint32

		err := rows.Scan(&timestamp, &tenantIDStr, &nodeIDStr, &storageScopeStr, &totalBytes, &fileCount,
			&dvrBytes, &clipBytes, &vodBytes,
			&frozenDvrBytes, &frozenClipBytes, &frozenVodBytes)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "scan storage usage: %v", err)
		}

		idKey := fmt.Sprintf("%s:%s", storageScopeStr, nodeIDStr)
		records = append(records, &periscopepb.StorageUsageRecord{
			Id:              idKey,
			Timestamp:       timestamppb.New(timestamp),
			TenantId:        tenantIDStr,
			NodeId:          nodeIDStr,
			TotalBytes:      totalBytes,
			FileCount:       fileCount,
			DvrBytes:        dvrBytes,
			ClipBytes:       clipBytes,
			VodBytes:        vodBytes,
			FrozenDvrBytes:  frozenDvrBytes,
			FrozenClipBytes: frozenClipBytes,
			FrozenVodBytes:  frozenVodBytes,
			StorageScope:    storageScopeStr,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, status.Errorf(codes.Internal, "iterate storage usage: %v", err)
	}

	resultsLen := len(records)
	if resultsLen > params.Limit {
		records = records[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(records)
	}

	total := count.Total()

	var startCursor, endCursor string
	if len(records) > 0 {
		startID := records[0].Id
		endID := records[len(records)-1].Id
		startCursor = pagination.EncodeCursor(records[0].Timestamp.AsTime(), startID)
		endCursor = pagination.EncodeCursor(records[len(records)-1].Timestamp.AsTime(), endID)
	}

	return &periscopepb.GetStorageUsageResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Records:    records,
	}, nil
}

// GetStorageEvents returns storage lifecycle events (freeze + read-through cache fill operations) from storage_events table
func (s *PeriscopeServer) GetStorageEvents(ctx context.Context, req *periscopepb.GetStorageEventsRequest) (*periscopepb.GetStorageEventsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	streamID := req.GetStreamId()
	assetType := req.GetAssetType()

	// Build count query
	countQuery := `SELECT count(*) FROM storage_events WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?`
	countArgs := []any{tenantID, startTime, endTime}
	if streamID != "" {
		countQuery += " AND stream_id = ?"
		countArgs = append(countArgs, streamID)
	}
	if assetType != "" {
		countQuery += " AND asset_type = ?"
		countArgs = append(countArgs, assetType)
	}
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	query := `
		SELECT timestamp, tenant_id, stream_id, asset_hash, action, asset_type,
		       size_bytes, s3_url, local_path, node_id, duration_ms, warm_duration_ms, error,
		       cluster_id, origin_cluster_id, control_cell_id
		FROM storage_events
		WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?
	`
	args := []any{tenantID, startTime, endTime}

	if streamID != "" {
		query += " AND stream_id = ?"
		args = append(args, streamID)
	}
	if assetType != "" {
		query += " AND asset_type = ?"
		args = append(args, assetType)
	}

	keysetCond, keysetArgs := buildKeysetCondition(params, "timestamp", "asset_hash")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBy(params, "timestamp", "asset_hash")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var events []*periscopepb.StorageEvent
	for rows.Next() {
		var timestamp time.Time
		var tenantIDStr, streamIDStr, assetHash, action, assetTypeStr, nodeID string
		var sizeBytes uint64
		var s3URL, localPath, errorMsg sql.NullString
		var durationMs, warmDurationMs sql.NullInt64
		var clusterID, originClusterID, controlCellID string

		err := rows.Scan(&timestamp, &tenantIDStr, &streamIDStr, &assetHash, &action, &assetTypeStr,
			&sizeBytes, &s3URL, &localPath, &nodeID, &durationMs, &warmDurationMs, &errorMsg,
			&clusterID, &originClusterID, &controlCellID)
		if err != nil {
			s.logger.WithError(err).Error("Failed to scan storage_events row")
			continue
		}

		event := &periscopepb.StorageEvent{
			Id:        fmt.Sprintf("%s_%s", timestamp.Format(time.RFC3339), assetHash),
			Timestamp: timestamppb.New(timestamp),
			TenantId:  tenantIDStr,
			StreamId:  streamIDStr,
			AssetHash: assetHash,
			Action:    action,
			AssetType: assetTypeStr,
			SizeBytes: sizeBytes,
			NodeId:    nodeID,
		}
		if clusterID != "" {
			event.ClusterId = &clusterID
		}
		if originClusterID != "" {
			event.OriginClusterId = &originClusterID
		}
		if controlCellID != "" {
			event.ControlCellId = &controlCellID
		}
		if s3URL.Valid {
			event.S3Url = &s3URL.String
		}
		if localPath.Valid {
			event.LocalPath = &localPath.String
		}
		if durationMs.Valid {
			event.DurationMs = &durationMs.Int64
		}
		if warmDurationMs.Valid {
			event.WarmDurationMs = &warmDurationMs.Int64
		}
		if errorMsg.Valid {
			event.Error = &errorMsg.String
		}

		events = append(events, event)
	}

	resultsLen := len(events)
	if resultsLen > params.Limit {
		events = events[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(events)
	}

	total := count.Total()

	var startCursor, endCursor string
	if len(events) > 0 {
		startCursor = pagination.EncodeCursor(events[0].Timestamp.AsTime(), events[0].AssetHash)
		endCursor = pagination.EncodeCursor(events[len(events)-1].Timestamp.AsTime(), events[len(events)-1].AssetHash)
	}

	return &periscopepb.GetStorageEventsResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Events:     events,
	}, nil
}

// ============================================================================
// Stream Health 5-Minute Aggregates
// ============================================================================

// GetStreamHealth5M returns 5-minute aggregated health metrics from stream_health_5m MV
func (s *PeriscopeServer) GetStreamHealth5M(ctx context.Context, req *periscopepb.GetStreamHealth5MRequest) (*periscopepb.GetStreamHealth5MResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	streamID := req.GetStreamId()
	if streamID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id required")
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	// Count query
	buckets := streamHealthBuckets(`tenant_id = ? AND stream_id = ? AND timestamp_5m >= ? AND timestamp_5m <= ?`)
	countQuery := `SELECT count(*) FROM (` + buckets + `)`
	count := s.countAsync(ctx, countQuery, tenantID, streamID, startTime, endTime)
	defer count.Close()

	query := `
		SELECT timestamp_5m, tenant_id, stream_id, node_id, bucket_rebuffer_count, bucket_issue_count,
		       bucket_sample_issues, bucket_avg_bitrate, bucket_avg_fps, bucket_avg_buffer_health,
		       bucket_avg_frame_jitter_ms, bucket_max_frame_jitter_ms, bucket_buffer_dry_count, bucket_quality_tier
		FROM (` + buckets + `)
		WHERE 1 = 1
	`
	args := []any{tenantID, streamID, startTime, endTime}

	keysetCond, keysetArgs := buildKeysetCondition(params, "timestamp_5m", "node_id")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBy(params, "timestamp_5m", "node_id")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var records []*periscopepb.StreamHealth5M
	for rows.Next() {
		var timestamp time.Time
		var tenantIDStr, streamIDStr, nodeID, qualityTier string
		var rebufferCount, issueCount, bufferDryCount int32
		var sampleIssues sql.NullString
		var avgBitrate, avgFps, avgBufferHealth float32
		var avgFrameJitterMs, maxFrameJitterMs sql.NullFloat64

		err := rows.Scan(&timestamp, &tenantIDStr, &streamIDStr, &nodeID, &rebufferCount, &issueCount,
			&sampleIssues, &avgBitrate, &avgFps, &avgBufferHealth, &avgFrameJitterMs, &maxFrameJitterMs, &bufferDryCount, &qualityTier)
		if err != nil {
			s.logger.WithError(err).Error("Failed to scan stream_health_5m row")
			continue
		}

		record := &periscopepb.StreamHealth5M{
			Id:              fmt.Sprintf("%s_%s_%s", timestamp.Format(time.RFC3339), streamIDStr, nodeID),
			Timestamp:       timestamppb.New(timestamp),
			TenantId:        tenantIDStr,
			StreamId:        streamIDStr,
			NodeId:          nodeID,
			RebufferCount:   rebufferCount,
			IssueCount:      issueCount,
			AvgBitrate:      int32(avgBitrate),
			AvgFps:          avgFps,
			AvgBufferHealth: avgBufferHealth,
			BufferDryCount:  bufferDryCount,
			QualityTier:     qualityTier,
		}
		if sampleIssues.Valid {
			record.SampleIssues = sampleIssues.String
		}
		if avgFrameJitterMs.Valid {
			v := sanitizeFloat32(avgFrameJitterMs.Float64)
			record.AvgFrameJitterMs = &v
		}
		if maxFrameJitterMs.Valid {
			v := sanitizeFloat32(maxFrameJitterMs.Float64)
			record.MaxFrameJitterMs = &v
		}

		records = append(records, record)
	}

	resultsLen := len(records)
	if resultsLen > params.Limit {
		records = records[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(records)
	}

	total := count.Total()

	var startCursor, endCursor string
	if len(records) > 0 {
		startCursor = pagination.EncodeCursor(records[0].Timestamp.AsTime(), records[0].Id)
		endCursor = pagination.EncodeCursor(records[len(records)-1].Timestamp.AsTime(), records[len(records)-1].Id)
	}

	return &periscopepb.GetStreamHealth5MResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Records:    records,
	}, nil
}

// GetStreamHealthSummary returns pre-aggregated health stats from stream_health_5m.
func (s *PeriscopeServer) GetStreamHealthSummary(ctx context.Context, req *periscopepb.GetStreamHealthSummaryRequest) (*periscopepb.GetStreamHealthSummaryResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	query := `
		SELECT
			ifNull(` + streamHealthMean("bitrate") + `, 0) AS avg_bitrate,
			ifNull(` + streamHealthMean("fps") + `, 0) AS avg_fps,
			ifNull(` + streamHealthMean("buffer_health") + `, 0) AS avg_buffer_health,
			sum(rebuffer_count) AS total_rebuffers,
			sum(issue_count) AS total_issues,
			uniqExact(timestamp_5m, stream_id, node_id) AS samples,
			uniqExactIf(timestamp_5m, stream_id, node_id, issue_count > 0) AS issue_samples,
			argMaxIf(quality_tier, quality_tier_at, quality_tier NOT IN ('', 'Unknown')) AS latest_tier
		FROM stream_health_5m
		WHERE tenant_id = ? AND timestamp_5m >= ? AND timestamp_5m <= ?
	`
	args := []any{tenantID, startTime, endTime}

	if streamID := req.GetStreamId(); streamID != "" {
		query += " AND stream_id = ?"
		args = append(args, streamID)
	}

	var avgBitrate, avgFps, avgBufferHealth float64
	var totalRebuffers, totalIssues, samples, issueSamples int64
	var latestTier string
	if err := periscopequerydb.QueryRow(ctx, s.clickhouse, query, args...).Scan(
		&avgBitrate, &avgFps, &avgBufferHealth,
		&totalRebuffers, &totalIssues, &samples, &issueSamples, &latestTier,
	); err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}

	return &periscopepb.GetStreamHealthSummaryResponse{
		Summary: &periscopepb.StreamHealthSummary{
			AvgBitrate:         avgBitrate,
			AvgFps:             avgFps,
			AvgBufferHealth:    avgBufferHealth,
			TotalRebufferCount: totalRebuffers,
			TotalIssueCount:    totalIssues,
			SampleCount:        samples,
			HasActiveIssues:    issueSamples > 0,
			CurrentQualityTier: latestTier,
		},
	}, nil
}

// GetClientQoeSummary returns pre-aggregated client QoE stats from client_qoe_5m.
func (s *PeriscopeServer) GetClientQoeSummary(ctx context.Context, req *periscopepb.GetClientQoeSummaryRequest) (*periscopepb.GetClientQoeSummaryResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	query := `
		SELECT
			if(sum(bucket_packets_sent) > 0, sum(bucket_packets_lost) / sum(bucket_packets_sent), avg(bucket_pkt_loss_rate)) AS avg_pkt_loss,
			max(bucket_pkt_loss_rate) AS peak_pkt_loss,
			ifNull(sum(bucket_bw_in_sum) / nullIf(sum(bucket_samples), 0), 0) AS avg_bw_in,
			ifNull(sum(bucket_bw_out_sum) / nullIf(sum(bucket_samples), 0), 0) AS avg_bw_out,
			ifNull(sum(bucket_connection_time_sum) / nullIf(sum(bucket_samples), 0), 0) AS avg_conn_time,
			sum(bucket_active_sessions) AS total_sessions
		FROM (`
	where := `tenant_id = ? AND timestamp_5m >= ? AND timestamp_5m <= ?`
	args := []any{tenantID, startTime, endTime}

	if streamID := req.GetStreamId(); streamID != "" {
		where += " AND stream_id = ?"
		args = append(args, streamID)
	}
	query += clientQoeBuckets(where) + `)`

	var avgPktLoss, peakPktLoss sql.NullFloat64
	var avgBwIn, avgBwOut, avgConnTime float64
	var totalSessions int64
	if err := periscopequerydb.QueryRow(ctx, s.clickhouse, query, args...).Scan(
		&avgPktLoss, &peakPktLoss, &avgBwIn, &avgBwOut, &avgConnTime, &totalSessions,
	); err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}

	summary := &periscopepb.ClientQoeSummary{
		AvgBandwidthIn:      sanitizeFloat64(avgBwIn),
		AvgBandwidthOut:     sanitizeFloat64(avgBwOut),
		AvgConnectionTime:   sanitizeFloat64(avgConnTime),
		TotalActiveSessions: totalSessions,
	}
	if avgPktLoss.Valid {
		v := sanitizeFloat64(avgPktLoss.Float64)
		summary.AvgPacketLossRate = &v
	}
	if peakPktLoss.Valid {
		v := sanitizeFloat64(peakPktLoss.Float64)
		summary.PeakPacketLossRate = &v
	}

	return &periscopepb.GetClientQoeSummaryResponse{
		Summary: summary,
	}, nil
}

// GetPlayerBootSummary returns the tenant-scoped player startup summary. TTF
// percentiles are computed at read time over the raw player_boot_samples table
// (no rollup MV — quantile() is not mergeable in a plain MergeTree). Percentiles
// consider only boots that reached first frame (total_ttf_ms > 0); error/abandon
// counts cover all rows. Diagnostic only.
func (s *PeriscopeServer) GetPlayerBootSummary(ctx context.Context, req *periscopepb.GetPlayerBootSummaryRequest) (*periscopepb.GetPlayerBootSummaryResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	query := `
		SELECT
			count() AS boot_count,
			countIf(outcome = 'error') AS error_count,
			quantileIf(0.5)(total_ttf_ms, total_ttf_ms > 0) AS p50,
			quantileIf(0.95)(total_ttf_ms, total_ttf_ms > 0) AS p95,
			quantileIf(0.99)(total_ttf_ms, total_ttf_ms > 0) AS p99,
			avgIf(gateway_resolve_ms, gateway_resolve_ms > 0) AS avg_gw,
			avgIf(mist_hydrate_ms, mist_hydrate_ms > 0) AS avg_mist,
			avgIf(player_select_ms, player_select_ms > 0) AS avg_sel,
			avgIf(connect_ms, connect_ms > 0) AS avg_conn,
			avgIf(prebuffer_ms, prebuffer_ms > 0) AS avg_pre,
			countIf(positionCaseInsensitive(cdn_cache_status, 'hit') > 0) / nullIf(countIf(cdn_cache_status != ''), 0) AS cache_hit_ratio
		FROM player_boot_samples
		WHERE tenant_id = ? AND timestamp >= ? AND timestamp <= ?
	`
	args := []any{tenantID, startTime, endTime}

	if streamID := req.GetStreamId(); streamID != "" {
		query += " AND stream_id = ?"
		args = append(args, streamID)
	}
	if artifactHash := req.GetArtifactHash(); artifactHash != "" {
		query += " AND artifact_hash = ?"
		args = append(args, artifactHash)
	}

	var bootCount, errorCount int64
	var p50, p95, p99 sql.NullFloat64
	var avgGw, avgMist, avgSel, avgConn, avgPre float64
	var cacheHitRatio sql.NullFloat64
	if err := periscopequerydb.QueryRow(ctx, s.clickhouse, query, args...).Scan(
		&bootCount, &errorCount, &p50, &p95, &p99,
		&avgGw, &avgMist, &avgSel, &avgConn, &avgPre, &cacheHitRatio,
	); err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}

	return &periscopepb.GetPlayerBootSummaryResponse{
		Summary: &periscopepb.PlayerBootSummary{
			BootCount:           bootCount,
			ErrorCount:          errorCount,
			P50TtfMs:            sanitizeFloat64(p50.Float64),
			P95TtfMs:            sanitizeFloat64(p95.Float64),
			P99TtfMs:            sanitizeFloat64(p99.Float64),
			AvgGatewayResolveMs: sanitizeFloat64(avgGw),
			AvgMistHydrateMs:    sanitizeFloat64(avgMist),
			AvgPlayerSelectMs:   sanitizeFloat64(avgSel),
			AvgConnectMs:        sanitizeFloat64(avgConn),
			AvgPrebufferMs:      sanitizeFloat64(avgPre),
			CacheHitRatio:       sanitizeFloat64(cacheHitRatio.Float64),
		},
	}, nil
}

// GetPlayerBootTimeSeries returns the tenant-scoped boot-startup summary bucketed
// by toStartOfInterval. TTF percentiles are computed at read time per bucket (a
// single read-time quantile per window — same raw player_boot_samples source as
// the scalar summary, just grouped). Half-open window [start, end) so a boundary
// sample lands in exactly one bucket. boot_count is the per-bucket denominator.
func (s *PeriscopeServer) GetPlayerBootTimeSeries(ctx context.Context, req *periscopepb.GetPlayerBootTimeSeriesRequest) (*periscopepb.GetPlayerBootTimeSeriesResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	query := fmt.Sprintf(`
		SELECT
			toStartOfInterval(timestamp, INTERVAL %s) AS bucket,
			count() AS boot_count,
			quantileIf(0.5)(total_ttf_ms, total_ttf_ms > 0) AS p50,
			quantileIf(0.95)(total_ttf_ms, total_ttf_ms > 0) AS p95,
			quantileIf(0.99)(total_ttf_ms, total_ttf_ms > 0) AS p99
		FROM player_boot_samples
		WHERE tenant_id = ? AND timestamp >= ? AND timestamp < ?
	`, clickhouseInterval(req.GetInterval()))
	args := []any{tenantID, startTime, endTime}
	if streamID := req.GetStreamId(); streamID != "" {
		query += " AND stream_id = ?"
		args = append(args, streamID)
	}
	if artifactHash := req.GetArtifactHash(); artifactHash != "" {
		query += " AND artifact_hash = ?"
		args = append(args, artifactHash)
	}
	query += " GROUP BY bucket ORDER BY bucket ASC"

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var buckets []*periscopepb.PlayerBootTimeSeriesBucket
	for rows.Next() {
		var bucket time.Time
		var bootCount int64
		var p50, p95, p99 sql.NullFloat64
		if err := rows.Scan(&bucket, &bootCount, &p50, &p95, &p99); err != nil {
			s.logger.WithError(err).Error("Failed to scan player boot time-series row")
			continue
		}
		buckets = append(buckets, &periscopepb.PlayerBootTimeSeriesBucket{
			Timestamp: timestamppb.New(bucket),
			BootCount: bootCount,
			P50TtfMs:  sanitizeFloat64(p50.Float64),
			P95TtfMs:  sanitizeFloat64(p95.Float64),
			P99TtfMs:  sanitizeFloat64(p99.Float64),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	return &periscopepb.GetPlayerBootTimeSeriesResponse{Buckets: buckets}, nil
}

// GetClusterBootOps returns the operator-facing boot aggregate for clusters the
// caller owns. It reads ONLY token-attributed rows (cluster_attributed = 1) and
// projects no content/stream/session/url/tenant identifiers — it is intentionally
// redacted. A customer must own every requested cluster.
func (s *PeriscopeServer) GetClusterBootOps(ctx context.Context, req *periscopepb.GetClusterBootOpsRequest) (*periscopepb.GetClusterBootOpsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	clusterIDs := req.GetClusterIds()
	if len(clusterIDs) == 0 {
		// No owned clusters → nothing to aggregate.
		return &periscopepb.GetClusterBootOpsResponse{}, nil
	}
	if err = s.authorizeClusterStatistics(ctx, tenantID, clusterIDs); err != nil {
		return nil, err
	}

	placeholders := make([]string, len(clusterIDs))
	args := []any{startTime, endTime}
	for i, id := range clusterIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}

	query := fmt.Sprintf(`
		SELECT
			serving_cluster_id,
			node_id,
			protocol,
			count() AS boot_count,
			countIf(outcome = 'error') AS error_count,
			quantileIf(0.95)(total_ttf_ms, total_ttf_ms > 0) AS p95,
			countIf(positionCaseInsensitive(cdn_cache_status, 'hit') > 0) / nullIf(countIf(cdn_cache_status != ''), 0) AS cache_hit_ratio
		FROM player_boot_samples
		WHERE cluster_attributed = 1
		  AND timestamp >= ? AND timestamp <= ?
		  AND serving_cluster_id IN (%s)
		GROUP BY serving_cluster_id, node_id, protocol
		ORDER BY serving_cluster_id, node_id, protocol
		LIMIT 1000
	`, strings.Join(placeholders, ","))

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var out []*periscopepb.ClusterBootOps
	for rows.Next() {
		var servingClusterID, nodeID, protocol string
		var bootCount, errorCount int64
		var p95, cacheHitRatio sql.NullFloat64
		if err := rows.Scan(&servingClusterID, &nodeID, &protocol, &bootCount, &errorCount, &p95, &cacheHitRatio); err != nil {
			s.logger.WithError(err).Error("Failed to scan player_boot_samples cluster-ops row")
			continue
		}
		out = append(out, &periscopepb.ClusterBootOps{
			ServingClusterId: servingClusterID,
			NodeId:           nodeID,
			Protocol:         protocol,
			BootCount:        bootCount,
			ErrorCount:       errorCount,
			P95TtfMs:         sanitizeFloat64(p95.Float64),
			CacheHitRatio:    sanitizeFloat64(cacheHitRatio.Float64),
		})
	}

	return &periscopepb.GetClusterBootOpsResponse{Rows: out}, nil
}

// GetSessionQoeSummary returns the tenant-scoped viewer-experienced QoE summary.
// client_qoe_session_deltas is a ReplacingMergeTree of additive beacon deltas, so
// it is read with FINAL (collapses double-fired beacons) and ratios are
// sum(numerator)/sum(denominator). Per-session flags (EBVS, mid-stream failure)
// are rolled up per session in an inner query first — otherwise a pre-first-frame
// beacon would mark every session as EBVS. Diagnostic only.
func (s *PeriscopeServer) GetSessionQoeSummary(ctx context.Context, req *periscopepb.GetSessionQoeSummaryRequest) (*periscopepb.GetSessionQoeSummaryResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	filter := "tenant_id = ? AND timestamp >= ? AND timestamp <= ?"
	args := []any{tenantID, startTime, endTime}
	if streamID := req.GetStreamId(); streamID != "" {
		filter += " AND stream_id = ?"
		args = append(args, streamID)
	}
	if artifactHash := req.GetArtifactHash(); artifactHash != "" {
		filter += " AND artifact_hash = ?"
		args = append(args, artifactHash)
	}

	query := fmt.Sprintf(`
		SELECT
			count() AS session_count,
			toFloat64(sum(s_played_ms)) / 3600000.0 AS played_hours,
			sum(s_rebuffer_ms) / nullIf(sum(s_played_ms), 0) AS rebuffering_ratio,
			sum(s_rebuffer_count) / nullIf(toFloat64(sum(s_played_ms)) / 3600000.0, 0) AS rebuffers_per_hour,
			sum(s_rebuffer_ms) / nullIf(sum(s_rebuffer_count), 0) AS avg_rebuffer_ms,
			sum(s_frames_dropped) / nullIf(sum(s_frames_decoded), 0) AS frame_drop_ratio,
			countIf(s_fatal = 1 AND s_first = 1) / nullIf(countIf(s_first = 1), 0) AS playback_failure_rate,
			countIf(s_intent = 1 AND s_first = 0) / nullIf(countIf(s_intent = 1), 0) AS ebvs_rate,
			sum(s_bitrate_bps_seconds) / nullIf(toFloat64(sum(s_played_ms)) / 1000.0, 0) AS avg_bitrate_bps,
			sum(s_abr_switches) / nullIf(toFloat64(sum(s_played_ms)) / 3600000.0, 0) AS abr_switches_per_hour,
			avgIf(s_live_edge, s_live_edge > 0) AS avg_live_edge
		FROM (
			SELECT
				session_id,
				sum(played_ms) AS s_played_ms,
				sum(rebuffer_ms) AS s_rebuffer_ms,
				sum(rebuffer_count) AS s_rebuffer_count,
				sumIf(frames_decoded, frame_stats_supported = 1) AS s_frames_decoded,
				sumIf(frames_dropped, frame_stats_supported = 1) AS s_frames_dropped,
				sum(bitrate_bps_seconds) AS s_bitrate_bps_seconds,
				sum(abr_upswitch_count + abr_downswitch_count) AS s_abr_switches,
				max(fatal_error) AS s_fatal,
				max(first_frame) AS s_first,
				max(play_intent) AS s_intent,
				avgIf(live_edge_latency_ms, live_edge_latency_ms > 0) AS s_live_edge
			FROM client_qoe_session_deltas FINAL
			WHERE %s
			GROUP BY content_id, session_id
		)
	`, filter)

	var sessionCount int64
	var playedHours, rebufRatio, rebufPerHour, avgRebufMs, frameDropRatio sql.NullFloat64
	var failRate, ebvsRate, avgBitrate, abrPerHour, avgLiveEdge sql.NullFloat64
	if err := periscopequerydb.QueryRow(ctx, s.clickhouse, query, args...).Scan(
		&sessionCount, &playedHours, &rebufRatio, &rebufPerHour, &avgRebufMs, &frameDropRatio,
		&failRate, &ebvsRate, &avgBitrate, &abrPerHour, &avgLiveEdge,
	); err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}

	return &periscopepb.GetSessionQoeSummaryResponse{
		Summary: &periscopepb.SessionQoeSummary{
			SessionCount:         sessionCount,
			PlayedHours:          sanitizeFloat64(playedHours.Float64),
			RebufferingRatio:     sanitizeFloat64(rebufRatio.Float64),
			RebuffersPerHour:     sanitizeFloat64(rebufPerHour.Float64),
			AvgRebufferMs:        sanitizeFloat64(avgRebufMs.Float64),
			FrameDropRatio:       sanitizeFloat64(frameDropRatio.Float64),
			PlaybackFailureRate:  sanitizeFloat64(failRate.Float64),
			EbvsRate:             sanitizeFloat64(ebvsRate.Float64),
			AvgBitrateBps:        sanitizeFloat64(avgBitrate.Float64),
			AbrSwitchesPerHour:   sanitizeFloat64(abrPerHour.Float64),
			AvgLiveEdgeLatencyMs: sanitizeFloat64(avgLiveEdge.Float64),
		},
	}, nil
}

// GetSessionQoeDetail pages attach-scoped browser QoE before looking up one
// canonical Mist connection per returned client id. The bounded second query
// prefers the latest media-bearing connector over HTTP/JSON info sockets and
// collapses all dimensions from the same row.
func (s *PeriscopeServer) GetSessionQoeDetail(ctx context.Context, req *periscopepb.GetSessionQoeDetailRequest) (*periscopepb.GetSessionQoeDetailResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	contentID := strings.TrimSpace(req.GetContentId())
	if contentID == "" {
		return nil, status.Error(codes.InvalidArgument, "content_id required")
	}
	if req.GetTimeRange() == nil || req.GetTimeRange().GetStart() == nil || req.GetTimeRange().GetEnd() == nil {
		return nil, status.Error(codes.InvalidArgument, "bounded time_range required")
	}
	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}
	if endTime.Sub(startTime) > 90*24*time.Hour {
		return nil, status.Error(codes.InvalidArgument, "time_range cannot exceed 90 days")
	}
	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}
	keysetCondition, keysetArgs := buildKeysetCondition(params, "last_seen", "client_session_id")
	pageOrder := buildOrderBy(params, "last_seen", "client_session_id")
	direction := "DESC"
	if params.Direction == pagination.Backward {
		direction = "ASC"
	}

	query := fmt.Sprintf(`
		WITH all_qoe_sessions AS (
			SELECT
				session_id AS client_session_id,
				min(timestamp) AS first_seen,
				max(timestamp) AS last_seen,
				any(content_id) AS qoe_content_id,
				ifNull(toString(any(stream_id)), '') AS stream_id,
				any(artifact_hash) AS artifact_hash,
				any(internal_name) AS internal_name,
				sum(played_ms) AS played_ms,
				sum(rebuffer_ms) AS rebuffer_ms,
				sum(rebuffer_count) AS rebuffer_count,
				sum(seek_wait_ms) AS seek_wait_ms,
				sumIf(frames_decoded, frame_stats_supported = 1) AS frames_decoded,
				sumIf(frames_dropped, frame_stats_supported = 1) AS frames_dropped,
				sum(bitrate_bps_seconds) AS bitrate_bps_seconds,
				sum(abr_upswitch_count) AS abr_upswitch_count,
				sum(abr_downswitch_count) AS abr_downswitch_count,
				max(first_frame) AS first_frame,
				max(fatal_error) AS fatal_error,
				argMax(error_code, timestamp) AS error_code,
				argMax(player_type, timestamp) AS player_type,
				argMax(protocol, timestamp) AS protocol,
				avgIf(live_edge_latency_ms, live_edge_latency_ms > 0) AS avg_live_edge
			FROM client_qoe_session_deltas FINAL
			WHERE tenant_id = ? AND content_id = ? AND timestamp >= ? AND timestamp <= ?
			GROUP BY session_id
		), qoe_sessions AS (
			SELECT *
			FROM all_qoe_sessions
			WHERE 1 = 1%s%s
			LIMIT %d
		)
		SELECT
			q.client_session_id, q.first_seen, q.last_seen, q.qoe_content_id, q.stream_id,
			q.artifact_hash, q.internal_name, q.played_ms, q.rebuffer_ms, q.rebuffer_count,
			q.seek_wait_ms, q.frames_decoded, q.frames_dropped, q.bitrate_bps_seconds,
			q.abr_upswitch_count, q.abr_downswitch_count, q.first_frame, q.fatal_error,
			q.error_code, q.player_type, q.protocol, q.avg_live_edge
		FROM qoe_sessions q
		ORDER BY q.last_seen %s, q.client_session_id %s`, keysetCondition, pageOrder, params.Limit+1, direction, direction)

	args := []any{tenantID, contentID, startTime, endTime}
	args = append(args, keysetArgs...)
	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer rows.Close()

	response := &periscopepb.GetSessionQoeDetailResponse{}
	for rows.Next() {
		var clientSessionID, rowContentID, streamID, artifactHash, internalName string
		var firstSeen, lastSeen time.Time
		var playedMS, rebufferMS, seekWaitMS, framesDecoded, framesDropped, bitrateBPSSeconds uint64
		var rebufferCount, abrUp, abrDown uint32
		var firstFrame, fatalError uint8
		var errorCode, playerType, protocol string
		var avgLiveEdge sql.NullFloat64
		if err := rows.Scan(
			&clientSessionID, &firstSeen, &lastSeen, &rowContentID, &streamID,
			&artifactHash, &internalName, &playedMS, &rebufferMS, &rebufferCount,
			&seekWaitMS, &framesDecoded, &framesDropped, &bitrateBPSSeconds,
			&abrUp, &abrDown, &firstFrame, &fatalError, &errorCode, &playerType, &protocol,
			&avgLiveEdge,
		); err != nil {
			return nil, wrapClickhouseError(err, "failed to scan session qoe detail")
		}
		detail := &periscopepb.SessionQoeDetail{
			ClientSessionId: clientSessionID, FirstSeen: timestamppb.New(firstSeen), LastSeen: timestamppb.New(lastSeen),
			ContentId: rowContentID, StreamId: streamID, ArtifactHash: artifactHash, InternalName: internalName,
			PlayedMs: playedMS, RebufferMs: rebufferMS, RebufferCount: rebufferCount, SeekWaitMs: seekWaitMS,
			FramesDecoded: framesDecoded, FramesDropped: framesDropped,
			AbrUpswitchCount: abrUp, AbrDownswitchCount: abrDown, FirstFrame: firstFrame == 1,
			FatalError: fatalError == 1, ErrorCode: errorCode, PlayerType: playerType, Protocol: protocol,
			AvgLiveEdgeLatencyMs: sanitizeFloat64(avgLiveEdge.Float64),
		}
		if playedMS > 0 {
			detail.RebufferingRatio = float64(rebufferMS) / float64(playedMS)
			detail.AvgBitrateBps = float64(bitrateBPSSeconds) / (float64(playedMS) / 1000)
		}
		if framesDecoded > 0 {
			detail.FrameDropRatio = float64(framesDropped) / float64(framesDecoded)
		}
		response.Sessions = append(response.Sessions, detail)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}

	resultsLen := len(response.Sessions)
	if resultsLen > params.Limit {
		response.Sessions = response.Sessions[:params.Limit]
	}
	if params.Direction == pagination.Backward {
		slices.Reverse(response.Sessions)
	}

	if err := s.populateSessionQoeConnections(ctx, tenantID, startTime, endTime, response.Sessions); err != nil {
		// Connection correlation is diagnostic enrichment. Preserve the already
		// fetched QoE page when the secondary lookup is unavailable.
		s.logger.WithError(err).Warn("Failed to enrich session QoE detail with viewer connections")
	}

	var total int32
	if err := periscopequerydb.QueryRow(ctx, s.clickhouse, `
		SELECT count()
		FROM (
			SELECT session_id
			FROM client_qoe_session_deltas FINAL
			WHERE tenant_id = ? AND content_id = ? AND timestamp >= ? AND timestamp <= ?
			GROUP BY session_id
		)
	`, tenantID, contentID, startTime, endTime).Scan(&total); err != nil {
		s.logger.WithError(err).Warn("Failed to get session QoE detail total count")
	}

	var startCursor, endCursor string
	if len(response.Sessions) > 0 {
		first := response.Sessions[0]
		last := response.Sessions[len(response.Sessions)-1]
		startCursor = pagination.EncodeCursor(first.LastSeen.AsTime(), first.ClientSessionId)
		endCursor = pagination.EncodeCursor(last.LastSeen.AsTime(), last.ClientSessionId)
	}
	response.Pagination = buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor)
	return response, nil
}

type sessionQoeConnection struct {
	mistSessionID, connector, nodeID, servingClusterID string
	originClusterID, controlCellID                     string
	requestURL                                         sql.NullString
	countryCode, city                                  string
	latitude, longitude                                float64
}

const sessionQoeConnectionLookback = 90 * 24 * time.Hour

func (s *PeriscopeServer) populateSessionQoeConnections(
	ctx context.Context,
	tenantID string,
	startTime, endTime time.Time,
	sessions []*periscopepb.SessionQoeDetail,
) error {
	if len(sessions) == 0 {
		return nil
	}
	queryIDs := make([]string, 0, len(sessions))
	for _, session := range sessions {
		queryIDs = append(queryIDs, session.GetClientSessionId())
	}
	placeholders := make([]string, len(queryIDs))
	args := make([]any, 0, 3+len(queryIDs))
	// A viewer connection can predate the requested QoE slice for a long-lived
	// playback session. Search at most one source-table retention window ending
	// at the requested slice and constrain the second ORDER BY key before time.
	connectionStart := endTime.Add(-sessionQoeConnectionLookback)
	args = append(args, tenantID, connectionStart, endTime)
	for index, clientSessionID := range queryIDs {
		placeholders[index] = "?"
		args = append(args, clientSessionID)
	}

	query := fmt.Sprintf(`
		SELECT
			client_session_id,
			tupleElement(connection, 1), tupleElement(connection, 2),
			tupleElement(connection, 3), tupleElement(connection, 4),
			tupleElement(connection, 5), tupleElement(connection, 6),
			tupleElement(connection, 7), toString(tupleElement(connection, 8)),
			tupleElement(connection, 9), tupleElement(connection, 10),
			tupleElement(connection, 11)
		FROM (
			SELECT
				client_session_id,
				argMax(
					tuple(session_id, connector, node_id, cluster_id, origin_cluster_id,
						control_cell_id, request_url, country_code, city, latitude, longitude),
					tuple(if(upper(connector) IN ('HTTP', 'JSON'), 0, 1), timestamp, toString(event_id))
				) AS connection
			FROM viewer_connection_events
			WHERE tenant_id = ?
				AND event_type = 'connect' AND client_session_id != ''
				AND timestamp >= ? AND timestamp <= ?
				AND client_session_id IN (%s)
			GROUP BY tenant_id, client_session_id
		)
	`, strings.Join(placeholders, ", "))

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return wrapClickhouseError(err, "failed to query session QoE connection correlation")
	}
	defer rows.Close()

	connections := make(map[string]sessionQoeConnection, len(sessions))
	for rows.Next() {
		var clientSessionID string
		var connection sessionQoeConnection
		if err := rows.Scan(
			&clientSessionID,
			&connection.mistSessionID, &connection.connector,
			&connection.nodeID, &connection.servingClusterID,
			&connection.originClusterID, &connection.controlCellID,
			&connection.requestURL, &connection.countryCode, &connection.city,
			&connection.latitude, &connection.longitude,
		); err != nil {
			return wrapClickhouseError(err, "failed to scan session QoE connection correlation")
		}
		connections[clientSessionID] = connection
	}
	if err := rows.Err(); err != nil {
		return wrapClickhouseError(err, "failed to query session QoE connection correlation")
	}

	for _, session := range sessions {
		connection, ok := connections[session.GetClientSessionId()]
		if !ok {
			continue
		}
		session.MistSessionId = connection.mistSessionID
		session.Connector = connection.connector
		session.NodeId = connection.nodeID
		session.ServingClusterId = connection.servingClusterID
		session.OriginClusterId = connection.originClusterID
		session.ControlCellId = connection.controlCellID
		session.CountryCode = connection.countryCode
		session.City = connection.city
		session.Latitude = connection.latitude
		session.Longitude = connection.longitude
		if connection.requestURL.Valid {
			requestURL := connection.requestURL.String
			session.RequestUrl = &requestURL
		}
	}
	return nil
}

// GetSessionQoeTimeSeries returns the tenant-scoped viewer-experienced QoE summary
// bucketed by toStartOfInterval. The inner query rolls additive beacon deltas up
// per (bucket, session) over client_qoe_session_deltas FINAL — same sum-of-deltas
// semantics as the scalar summary — then the outer query computes per-bucket
// ratios. count() over the inner rows is the per-bucket distinct-session count.
// Half-open window [start, end); a session spanning two windows counts in both.
func (s *PeriscopeServer) GetSessionQoeTimeSeries(ctx context.Context, req *periscopepb.GetSessionQoeTimeSeriesRequest) (*periscopepb.GetSessionQoeTimeSeriesResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	filter := "tenant_id = ? AND timestamp >= ? AND timestamp < ?"
	args := []any{tenantID, startTime, endTime}
	if streamID := req.GetStreamId(); streamID != "" {
		filter += " AND stream_id = ?"
		args = append(args, streamID)
	}
	if artifactHash := req.GetArtifactHash(); artifactHash != "" {
		filter += " AND artifact_hash = ?"
		args = append(args, artifactHash)
	}

	query := fmt.Sprintf(`
		SELECT
			bucket,
			count() AS session_count,
			toFloat64(sum(s_played_ms)) / 3600000.0 AS played_hours,
			sum(s_rebuffer_ms) / nullIf(sum(s_played_ms), 0) AS rebuffering_ratio,
			sum(s_frames_dropped) / nullIf(sum(s_frames_decoded), 0) AS frame_drop_ratio,
			sum(s_bitrate_bps_seconds) / nullIf(toFloat64(sum(s_played_ms)) / 1000.0, 0) AS avg_bitrate_bps
		FROM (
			SELECT
				toStartOfInterval(timestamp, INTERVAL %s) AS bucket,
				session_id,
				sum(played_ms) AS s_played_ms,
				sum(rebuffer_ms) AS s_rebuffer_ms,
				sumIf(frames_decoded, frame_stats_supported = 1) AS s_frames_decoded,
				sumIf(frames_dropped, frame_stats_supported = 1) AS s_frames_dropped,
				sum(bitrate_bps_seconds) AS s_bitrate_bps_seconds
			FROM client_qoe_session_deltas FINAL
			WHERE %s
			GROUP BY bucket, content_id, session_id
		)
		GROUP BY bucket ORDER BY bucket ASC
	`, clickhouseInterval(req.GetInterval()), filter)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var buckets []*periscopepb.SessionQoeTimeSeriesBucket
	for rows.Next() {
		var bucket time.Time
		var sessionCount int64
		var playedHours, rebufRatio, frameDropRatio, avgBitrate sql.NullFloat64
		if err := rows.Scan(&bucket, &sessionCount, &playedHours, &rebufRatio, &frameDropRatio, &avgBitrate); err != nil {
			s.logger.WithError(err).Error("Failed to scan session QoE time-series row")
			continue
		}
		buckets = append(buckets, &periscopepb.SessionQoeTimeSeriesBucket{
			Timestamp:        timestamppb.New(bucket),
			SessionCount:     sessionCount,
			PlayedHours:      sanitizeFloat64(playedHours.Float64),
			RebufferingRatio: sanitizeFloat64(rebufRatio.Float64),
			FrameDropRatio:   sanitizeFloat64(frameDropRatio.Float64),
			AvgBitrateBps:    sanitizeFloat64(avgBitrate.Float64),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	return &periscopepb.GetSessionQoeTimeSeriesResponse{Buckets: buckets}, nil
}

// GetClusterQoeOps returns the operator-facing QoE aggregate for clusters the
// caller owns — token-attributed rows only (cluster_attributed = 1), redacted to
// serving cluster/node/protocol. Ratios are over the deduped (FINAL) beacon sums.
func (s *PeriscopeServer) GetClusterQoeOps(ctx context.Context, req *periscopepb.GetClusterQoeOpsRequest) (*periscopepb.GetClusterQoeOpsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}
	clusterIDs := req.GetClusterIds()
	if len(clusterIDs) == 0 {
		return &periscopepb.GetClusterQoeOpsResponse{}, nil
	}
	if err = s.authorizeClusterStatistics(ctx, tenantID, clusterIDs); err != nil {
		return nil, err
	}

	placeholders := make([]string, len(clusterIDs))
	args := []any{startTime, endTime}
	for i, id := range clusterIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}

	query := fmt.Sprintf(`
		SELECT
			serving_cluster_id,
			node_id,
			protocol,
			uniqExact(content_id, session_id) AS session_count,
			sum(rebuffer_ms) / nullIf(sum(played_ms), 0) AS rebuffering_ratio,
			sumIf(frames_dropped, frame_stats_supported = 1) / nullIf(sumIf(frames_decoded, frame_stats_supported = 1), 0) AS frame_drop_ratio,
			sum(bitrate_bps_seconds) / nullIf(toFloat64(sum(played_ms)) / 1000.0, 0) AS avg_bitrate_bps
		FROM client_qoe_session_deltas FINAL
		WHERE cluster_attributed = 1
		  AND timestamp >= ? AND timestamp <= ?
		  AND serving_cluster_id IN (%s)
		GROUP BY serving_cluster_id, node_id, protocol
		ORDER BY serving_cluster_id, node_id, protocol
		LIMIT 1000
	`, strings.Join(placeholders, ","))

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var out []*periscopepb.ClusterQoeOps
	for rows.Next() {
		var servingClusterID, nodeID, protocol string
		var sessionCount int64
		var rebufRatio, frameDropRatio, avgBitrate sql.NullFloat64
		if err := rows.Scan(&servingClusterID, &nodeID, &protocol, &sessionCount, &rebufRatio, &frameDropRatio, &avgBitrate); err != nil {
			s.logger.WithError(err).Error("Failed to scan client_qoe_session_deltas cluster-ops row")
			continue
		}
		out = append(out, &periscopepb.ClusterQoeOps{
			ServingClusterId: servingClusterID,
			NodeId:           nodeID,
			Protocol:         protocol,
			SessionCount:     sessionCount,
			RebufferingRatio: sanitizeFloat64(rebufRatio.Float64),
			FrameDropRatio:   sanitizeFloat64(frameDropRatio.Float64),
			AvgBitrateBps:    sanitizeFloat64(avgBitrate.Float64),
		})
	}
	return &periscopepb.GetClusterQoeOpsResponse{Rows: out}, nil
}

// GetClusterWorkload returns redacted work placement for clusters ownership-
// authorized by Bridge. It intentionally aggregates away tenant, content,
// stream, session, URL, and client identity before returning any row.
func (s *PeriscopeServer) GetClusterWorkload(ctx context.Context, req *periscopepb.GetClusterWorkloadRequest) (*periscopepb.GetClusterWorkloadResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "service credentials required")
	}
	if _, err := requireTenantID(ctx, req.GetTenantId()); err != nil {
		return nil, err
	}
	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}
	clusterIDs := req.GetClusterIds()
	if len(clusterIDs) == 0 {
		return &periscopepb.GetClusterWorkloadResponse{}, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(clusterIDs)), ",")
	args := make([]any, 0, 14+len(clusterIDs)*7)
	appendRangeAndClusters := func(start, end any) {
		args = append(args, start, end)
		for _, id := range clusterIDs {
			args = append(args, id)
		}
	}
	appendClusters := func() {
		for _, id := range clusterIDs {
			args = append(args, id)
		}
	}
	appendClusters()                                                   // active viewer lifecycles
	appendRangeAndClusters(startTime.UnixMilli(), endTime.UnixMilli()) // viewer
	appendRangeAndClusters(startTime.UnixMilli(), endTime.UnixMilli()) // ingest
	appendRangeAndClusters(startTime.UnixMilli(), endTime.UnixMilli()) // processing
	appendRangeAndClusters(startTime, endTime)                         // storage
	appendRangeAndClusters(startTime, endTime)                         // federation
	appendClusters()                                                   // active ingests
	appendClusters()                                                   // current storage

	query := fmt.Sprintf(`
		WITH `+dbqueries.ViewerLifecyclesCTE("cluster_id IN (%[1]s) AND last_updated >= now() - INTERVAL 5 MINUTE")+`
		SELECT cluster_id, node_id, work_kind, measurement_kind, storage_scope,
		       toInt64(sum(event_count)), toInt64(sum(active_count)),
		       toUInt64(sum(byte_count)), sum(media_seconds), toInt64(sum(error_count)),
		       toInt64(max(observed_at_ms))
		FROM (
			SELECT cluster_id, node_id, 'viewer' AS work_kind, 'window' AS measurement_kind,
			       '' AS storage_scope,
			       toInt64(count()) AS event_count, toInt64(0) AS active_count,
			       toUInt64(sum(downloaded_bytes)) AS byte_count,
			       toFloat64(sum(duration_seconds)) AS media_seconds, toInt64(0) AS error_count,
			       toInt64(0) AS observed_at_ms
			FROM viewer_sessions_final_v
			WHERE source_ended_at_ms >= ? AND source_ended_at_ms < ? AND cluster_id IN (%[1]s)
			GROUP BY cluster_id, node_id
			UNION ALL
			SELECT cluster_id, node_id, 'ingest', 'window', '', toInt64(count()), toInt64(0),
			       toUInt64(greatest(sum(downloaded_bytes) + sum(uploaded_bytes), 0)),
			       toFloat64(sum((source_ended_at_ms - source_started_at_ms) / 1000.0)), toInt64(0), toInt64(0)
			FROM stream_sessions_final_v
			WHERE source_ended_at_ms >= ? AND source_ended_at_ms < ? AND cluster_id IN (%[1]s)
			GROUP BY cluster_id, node_id
			UNION ALL
			SELECT cluster_id, node_id, 'processing', 'window', '', toInt64(count()), toInt64(0),
			       toUInt64(greatest(sum(output_bytes_total), 0)), toFloat64(sum(media_seconds)), toInt64(0), toInt64(0)
			FROM processing_segments_final_v
			WHERE source_ended_at_ms >= ? AND source_ended_at_ms < ? AND cluster_id IN (%[1]s)
			GROUP BY cluster_id, node_id
			UNION ALL
			SELECT cluster_id, node_id, 'storage', 'window', '', toInt64(count()), toInt64(0),
			       toUInt64(sum(size_bytes)), toFloat64(0), toInt64(countIf(action LIKE '%%failed')), toInt64(0)
			FROM storage_events
			WHERE timestamp >= ? AND timestamp <= ? AND cluster_id IN (%[1]s)
			GROUP BY cluster_id, node_id
			UNION ALL
			SELECT local_cluster, ifNull(dest_node, ifNull(source_node, '')), 'federation', 'window', '', toInt64(count()), toInt64(0),
			       toUInt64(0), toFloat64(0), toInt64(countIf(event_type LIKE '%%failed')), toInt64(0)
			FROM federation_events
			WHERE timestamp >= ? AND timestamp <= ? AND local_cluster IN (%[1]s)
			GROUP BY local_cluster, ifNull(dest_node, ifNull(source_node, ''))
			UNION ALL
			SELECT v.cluster_id, v.node_id, 'viewer', 'current', '', toInt64(0), toInt64(countIf(v.lifecycle_open)),
			       toUInt64(0), toFloat64(0), toInt64(0), toInt64(toUnixTimestamp(max(v.last_updated))) * 1000
			FROM viewer_lifecycles AS v
			GROUP BY v.cluster_id, v.node_id
			UNION ALL
			SELECT s.cluster_id, s.node_id, 'ingest', 'current', '', toInt64(0), toInt64(countIf(s.status = 'live')),
			       toUInt64(0), toFloat64(0), toInt64(0), toInt64(toUnixTimestamp(max(s.updated_at))) * 1000
			FROM stream_state_current AS s FINAL
			WHERE s.cluster_id IN (%[1]s)
			  AND s.updated_at >= now() - INTERVAL 5 MINUTE
			GROUP BY s.cluster_id, s.node_id
			UNION ALL
			SELECT cluster_id, node_id, 'storage', 'current', storage_scope, toInt64(0), toInt64(sum(file_count)),
			       toUInt64(sum(total_bytes)), toFloat64(0), toInt64(0), toInt64(max(observed_at_ms))
			FROM (
				SELECT
					coalesce(nullIf(storage_provider_cluster_id, ''), nullIf(cluster_id, ''), '') AS cluster_id,
					node_id, tenant_id, storage_scope,
					argMax(total_bytes, (timestamp, ingested_at_ms)) AS total_bytes,
					argMax(file_count, (timestamp, ingested_at_ms)) AS file_count,
					toInt64(toUnixTimestamp(argMax(timestamp, (timestamp, ingested_at_ms)))) * 1000 AS observed_at_ms
				FROM storage_snapshots
				WHERE coalesce(nullIf(storage_provider_cluster_id, ''), nullIf(cluster_id, ''), '') IN (%[1]s)
				  AND timestamp >= now() - INTERVAL 2 HOUR
				GROUP BY cluster_id, node_id, tenant_id, storage_scope
			)
			GROUP BY cluster_id, node_id, storage_scope
		)
		GROUP BY cluster_id, node_id, work_kind, measurement_kind, storage_scope
		ORDER BY cluster_id, node_id, work_kind, measurement_kind, storage_scope
		LIMIT 5000
	`, placeholders)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer rows.Close()
	response := &periscopepb.GetClusterWorkloadResponse{}
	for rows.Next() {
		row := &periscopepb.ClusterWorkload{}
		var storageScope string
		var observedAtMS int64
		if err := rows.Scan(&row.ClusterId, &row.NodeId, &row.WorkKind, &row.MeasurementKind, &storageScope, &row.EventCount, &row.ActiveCount, &row.Bytes, &row.MediaSeconds, &row.ErrorCount, &observedAtMS); err != nil {
			s.logger.WithError(err).Warn("failed to scan cluster workload")
			continue
		}
		if storageScope != "" {
			row.StorageScope = &storageScope
		}
		if observedAtMS > 0 {
			row.ObservedAt = timestamppb.New(time.UnixMilli(observedAtMS))
		}
		row.MediaSeconds = sanitizeFloat64(row.MediaSeconds)
		response.Rows = append(response.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	return response, nil
}

// GetVodRetention returns the per-bucket retention curve for one artifact. Watch
// density (Σ seconds watched) comes from vod_retention_buckets; the audience-retention
// curve (sessions reaching ≥ bucket ÷ total) is the suffix sum of per-session
// max_bucket_reached from client_qoe_session_deltas. Both read with FINAL.
func (s *PeriscopeServer) GetVodRetention(ctx context.Context, req *periscopepb.GetVodRetentionRequest) (*periscopepb.GetVodRetentionResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	artifactHash := req.GetArtifactHash()
	if artifactHash == "" {
		return nil, status.Error(codes.InvalidArgument, "artifact_hash is required")
	}
	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}
	args := []any{tenantID, artifactHash, startTime, endTime}

	// Audience-retention input + timeline geometry, both from the session beacons
	// (authoritative per-session). The inner per-session HAVING bw > 0 is the presence
	// gate: live / no-duration / malformed beacons leave bucket_width_s = 0 and are
	// excluded, so they can't contaminate the denominator as "reached bucket 0".
	// Geometry comes from here too, so a seek-only session (no density rows) still
	// carries the timeline. total_sessions is the retention denominator.
	// Bound the curve length against pathological inputs (the duration tiers keep real
	// assets well under this — a 3h asset at 15s buckets is ~720). reach and density
	// are both folded into this cap so the numerator and denominator stay consistent.
	const maxRetentionBucket = 5000
	reachHist := map[int64]int64{}
	var totalSessions, maxBucket, bucketWidth, assetDuration int64
	rrows, err := periscopequerydb.Query(ctx, s.clickhouse, `
		SELECT reach, bw, dur, toInt64(count()) AS sessions FROM (
			SELECT session_id,
				toInt64(max(max_bucket_reached)) AS reach,
				toInt64(max(bucket_width_s)) AS bw,
				toInt64(max(asset_duration_s)) AS dur
			FROM client_qoe_session_deltas FINAL
			WHERE tenant_id = ? AND artifact_hash = ? AND timestamp >= ? AND timestamp <= ?
			GROUP BY content_id, session_id
			HAVING bw > 0
		) GROUP BY reach, bw, dur ORDER BY reach
	`, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rrows.Close() }()
	for rrows.Next() {
		var reach, bw, dur, sessions int64
		if scanErr := rrows.Scan(&reach, &bw, &dur, &sessions); scanErr != nil {
			s.logger.WithError(scanErr).Error("Failed to scan vod reach row")
			continue
		}
		// Fold an over-cap reach into the cap bucket so the session still counts at
		// every bucket ≤ cap (dropping it would inflate the denominator vs the curve).
		if reach > maxRetentionBucket {
			reach = maxRetentionBucket
		}
		reachHist[reach] += sessions
		totalSessions += sessions
		if reach > maxBucket {
			maxBucket = reach
		}
		if bw > bucketWidth {
			bucketWidth = bw
		}
		if dur > assetDuration {
			assetDuration = dur
		}
	}
	if rowsErr := rrows.Err(); rowsErr != nil {
		return nil, wrapClickhouseError(rowsErr, "database error")
	}
	if totalSessions == 0 {
		return &periscopepb.GetVodRetentionResponse{Retention: &periscopepb.VodRetention{}}, nil
	}

	// Watch density: seconds watched per bucket.
	densityMap := map[int64]float64{}
	drows, err := periscopequerydb.Query(ctx, s.clickhouse, `
		SELECT toInt64(bucket_index) AS bucket_index, toFloat64(sum(seconds_watched)) AS secs
		FROM vod_retention_buckets FINAL
		WHERE tenant_id = ? AND artifact_hash = ? AND timestamp >= ? AND timestamp <= ?
		GROUP BY bucket_index
		ORDER BY bucket_index
		LIMIT 10000
	`, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = drows.Close() }()
	for drows.Next() {
		var bucketIndex int64
		var secs float64
		if scanErr := drows.Scan(&bucketIndex, &secs); scanErr != nil {
			s.logger.WithError(scanErr).Error("Failed to scan vod_retention_buckets row")
			continue
		}
		if bucketIndex > maxRetentionBucket {
			bucketIndex = maxRetentionBucket
		}
		densityMap[bucketIndex] += secs
		if bucketIndex > maxBucket {
			maxBucket = bucketIndex
		}
	}
	if rowsErr := drows.Err(); rowsErr != nil {
		return nil, wrapClickhouseError(rowsErr, "database error")
	}

	// reached[b] = sessions whose furthest position is at or beyond bucket b — the
	// suffix sum of the reach histogram, so the curve is monotonic non-increasing.
	reachedAtOrAfter := make([]int64, maxBucket+2)
	for b := maxBucket; b >= 0; b-- {
		reachedAtOrAfter[b] = reachedAtOrAfter[b+1] + reachHist[b]
	}

	points := make([]*periscopepb.VodRetentionPoint, 0, maxBucket+1)
	for b := int64(0); b <= maxBucket; b++ {
		points = append(points, &periscopepb.VodRetentionPoint{
			BucketIndex:    b,
			SecondsWatched: sanitizeFloat64(densityMap[b]),
			Reached:        reachedAtOrAfter[b],
		})
	}

	return &periscopepb.GetVodRetentionResponse{
		Retention: &periscopepb.VodRetention{
			BucketWidthS:   bucketWidth,
			AssetDurationS: assetDuration,
			TotalSessions:  totalSessions,
			Points:         points,
		},
	}, nil
}

// ListVodRetentionAssets lists retained playback artifacts with retention data in
// the window. Eligibility is owned here: VOD or clip content with at least one
// real reach sample (bucket_width_s > 0), matching GetVodRetention's presence
// gate. Human title/playback_id are composed at the gateway from the catalog.
// The per-artifact aggregate is wrapped in a subquery so the keyset columns
// (last_seen, artifact_hash) are concrete in the outer filter.
func (s *PeriscopeServer) ListVodRetentionAssets(ctx context.Context, req *periscopepb.ListVodRetentionAssetsRequest) (*periscopepb.ListVodRetentionAssetsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}
	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	const eligible = `tenant_id = ? AND content_type IN ('vod', 'clip') AND bucket_width_s > 0 AND timestamp >= ? AND timestamp < ?`
	count := s.countAsync(ctx, fmt.Sprintf(`
		SELECT toInt32(uniqExact(artifact_hash))
		FROM client_qoe_session_deltas FINAL
		WHERE %s
	`, eligible), tenantID, startTime, endTime)
	defer count.Close()

	query := fmt.Sprintf(`
		SELECT artifact_hash, total_sessions, duration_s, last_seen FROM (
			SELECT
				artifact_hash,
				toInt64(count(DISTINCT content_id, session_id)) AS total_sessions,
				toInt32(max(asset_duration_s)) AS duration_s,
				max(timestamp) AS last_seen
			FROM client_qoe_session_deltas FINAL
			WHERE %s
			GROUP BY artifact_hash
		)
		WHERE 1 = 1
	`, eligible)
	args := []any{tenantID, startTime, endTime}

	keysetCond, keysetArgs := buildKeysetCondition(params, "last_seen", "artifact_hash")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}
	query += buildOrderBy(params, "last_seen", "artifact_hash")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var assets []*periscopepb.VodRetentionAsset
	for rows.Next() {
		var artifactHash string
		var totalSessions int64
		var durationS int32
		var lastSeen time.Time
		if err := rows.Scan(&artifactHash, &totalSessions, &durationS, &lastSeen); err != nil {
			s.logger.WithError(err).Error("Failed to scan vod retention asset row")
			continue
		}
		assets = append(assets, &periscopepb.VodRetentionAsset{
			ArtifactHash:  artifactHash,
			TotalSessions: totalSessions,
			DurationS:     durationS,
			LastSeen:      timestamppb.New(lastSeen),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}

	resultsLen := len(assets)
	if resultsLen > params.Limit {
		assets = assets[:params.Limit]
	}
	if params.Direction == pagination.Backward {
		slices.Reverse(assets)
	}

	total := count.Total()
	var startCursor, endCursor string
	if len(assets) > 0 {
		startCursor = pagination.EncodeCursor(assets[0].LastSeen.AsTime(), assets[0].ArtifactHash)
		endCursor = pagination.EncodeCursor(assets[len(assets)-1].LastSeen.AsTime(), assets[len(assets)-1].ArtifactHash)
	}
	page := buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor)
	if params.Cursor == nil {
		if params.Direction == pagination.Forward {
			page.HasPreviousPage = false
		} else {
			page.HasNextPage = false
		}
	}

	return &periscopepb.ListVodRetentionAssetsResponse{
		Pagination: page,
		Assets:     assets,
	}, nil
}

// ============================================================================
// Node Performance 5-Minute Aggregates
// ============================================================================

// GetNodePerformance5M returns 5-minute aggregated node performance from node_performance_5m MV
func (s *PeriscopeServer) GetNodePerformance5M(ctx context.Context, req *periscopepb.GetNodePerformance5MRequest) (*periscopepb.GetNodePerformance5MResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	nodeID := req.GetNodeId()

	// Count query — subquery deduplicates AGT groups
	countQuery := `SELECT count(*) FROM (SELECT 1 FROM node_performance_5m WHERE tenant_id = ? AND timestamp_5m >= ? AND timestamp_5m <= ?`
	countArgs := []any{tenantID, startTime, endTime}
	if nodeID != "" {
		countQuery += " AND node_id = ?"
		countArgs = append(countArgs, nodeID)
	}
	countQuery += " GROUP BY timestamp_5m, cluster_id, node_id) sub"
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	query := `
		SELECT timestamp_5m, cluster_id, node_id,
		       sum(cpu_sum) / sum(cpu_count) as avg_cpu,
		       max(max_cpu) as max_cpu,
		       sum(memory_sum) / sum(memory_count) as avg_memory,
		       max(max_memory) as max_memory,
		       (max(bw_in_max) - min(bw_in_min)) + (max(bw_out_max) - min(bw_out_min)) as total_bandwidth,
		       sum(streams_sum) / sum(streams_count) as avg_streams,
		       max(max_streams) as max_streams
		FROM node_performance_5m
		WHERE tenant_id = ? AND timestamp_5m >= ? AND timestamp_5m <= ?
	`
	args := []any{tenantID, startTime, endTime}

	if nodeID != "" {
		query += " AND node_id = ?"
		args = append(args, nodeID)
	}

	keysetCond, keysetArgs := buildKeysetCondition(params, "timestamp_5m", "concat(cluster_id, ':', node_id)")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += " GROUP BY timestamp_5m, cluster_id, node_id"
	query += buildOrderBy(params, "timestamp_5m", "concat(cluster_id, ':', node_id)")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var records []*periscopepb.NodePerformance5M
	for rows.Next() {
		var timestamp time.Time
		var clusterID string
		var nodeIDStr string
		var avgCPU, maxCPU, avgMemory, maxMemory float32
		var totalBandwidth int64
		var avgStreams float64
		var maxStreams uint32

		err := rows.Scan(&timestamp, &clusterID, &nodeIDStr, &avgCPU, &maxCPU, &avgMemory, &maxMemory,
			&totalBandwidth, &avgStreams, &maxStreams)
		if err != nil {
			s.logger.WithError(err).Error("Failed to scan node_performance_5m row")
			continue
		}

		records = append(records, &periscopepb.NodePerformance5M{
			Id:             fmt.Sprintf("%s:%s", clusterID, nodeIDStr),
			Timestamp:      timestamppb.New(timestamp),
			NodeId:         nodeIDStr,
			AvgCpu:         avgCPU,
			MaxCpu:         maxCPU,
			AvgMemory:      avgMemory,
			MaxMemory:      maxMemory,
			TotalBandwidth: totalBandwidth,
			AvgStreams:     int32(avgStreams),
			MaxStreams:     int32(maxStreams),
		})
	}

	resultsLen := len(records)
	if resultsLen > params.Limit {
		records = records[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(records)
	}

	total := count.Total()

	var startCursor, endCursor string
	if len(records) > 0 {
		startCursor = pagination.EncodeCursor(records[0].Timestamp.AsTime(), records[0].Id)
		endCursor = pagination.EncodeCursor(records[len(records)-1].Timestamp.AsTime(), records[len(records)-1].Id)
	}

	return &periscopepb.GetNodePerformance5MResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Records:    records,
	}, nil
}

// ============================================================================
// Viewer Hours Hourly Aggregates
// ============================================================================

// GetViewerHoursHourly returns hourly viewer hours aggregates from canonical viewer usage windows.
func (s *PeriscopeServer) GetViewerHoursHourly(ctx context.Context, req *periscopepb.GetViewerHoursHourlyRequest) (*periscopepb.GetViewerHoursHourlyResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	streamID := req.GetStreamId()

	// Count query
	countQuery := `SELECT count(*) FROM viewer_hours_hourly WHERE tenant_id = ? AND hour >= ? AND hour <= ?`
	countArgs := []any{tenantID, startTime, endTime}
	if streamID != "" {
		countQuery += " AND stream_id = ?"
		countArgs = append(countArgs, streamID)
	}
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	// total_session_seconds and total_bytes are scalar in the rollup;
	// unique_viewers_state is the aggregate state column.
	query := `
		SELECT hour, tenant_id, stream_id, country_code,
		       toUInt32(finalizeAggregation(unique_viewers_state)) as unique_viewers,
		       total_session_seconds,
		       total_bytes,
		       egress_bytes
		FROM viewer_hours_hourly
		WHERE tenant_id = ? AND hour >= ? AND hour <= ?
	`
	args := []any{tenantID, startTime, endTime}

	if streamID != "" {
		query += " AND stream_id = ?"
		args = append(args, streamID)
	}

	keysetCond, keysetArgs := buildKeysetCondition(params, "hour", "concat(stream_id, ':', country_code)")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBy(params, "hour", "concat(stream_id, ':', country_code)")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var records []*periscopepb.ViewerHoursHourly
	for rows.Next() {
		var hour time.Time
		var tenantIDStr, streamIDStr, countryCode string
		var uniqueViewers int32
		var totalSessionSeconds, totalBytes, egressBytes int64

		err := rows.Scan(&hour, &tenantIDStr, &streamIDStr, &countryCode,
			&uniqueViewers, &totalSessionSeconds, &totalBytes, &egressBytes)
		if err != nil {
			s.logger.WithError(err).Error("Failed to scan viewer_hours_hourly row")
			continue
		}

		records = append(records, &periscopepb.ViewerHoursHourly{
			Id:                  fmt.Sprintf("%s_%s_%s", hour.Format(time.RFC3339), streamIDStr, countryCode),
			Hour:                timestamppb.New(hour),
			TenantId:            tenantIDStr,
			StreamId:            streamIDStr,
			CountryCode:         countryCode,
			UniqueViewers:       uniqueViewers,
			TotalSessionSeconds: totalSessionSeconds,
			TotalBytes:          totalBytes,
			EgressBytes:         egressBytes,
		})
	}

	resultsLen := len(records)
	if resultsLen > params.Limit {
		records = records[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(records)
	}

	total := count.Total()

	var startCursor, endCursor string
	if len(records) > 0 {
		startCursor = pagination.EncodeCursor(records[0].Hour.AsTime(), fmt.Sprintf("%s:%s", records[0].StreamId, records[0].CountryCode))
		endCursor = pagination.EncodeCursor(records[len(records)-1].Hour.AsTime(), fmt.Sprintf("%s:%s", records[len(records)-1].StreamId, records[len(records)-1].CountryCode))
	}

	return &periscopepb.GetViewerHoursHourlyResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Records:    records,
	}, nil
}

// ============================================================================
// Viewer Geographic Hourly Aggregates
// ============================================================================

// GetViewerGeoHourly returns hourly geographic breakdown from viewer_geo_hourly MV
func (s *PeriscopeServer) GetViewerGeoHourly(ctx context.Context, req *periscopepb.GetViewerGeoHourlyRequest) (*periscopepb.GetViewerGeoHourlyResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	// Note: viewer_geo_hourly doesn't have stream filter - it's tenant-wide geographic breakdown

	// Count query
	countQuery := `SELECT count(*) FROM viewer_geo_hourly WHERE tenant_id = ? AND hour >= ? AND hour <= ?`
	count := s.countAsync(ctx, countQuery, tenantID, startTime, endTime)
	defer count.Close()

	query := `
		SELECT hour, tenant_id, country_code, viewer_count, viewer_hours, egress_gb
		FROM viewer_geo_hourly
		WHERE tenant_id = ? AND hour >= ? AND hour <= ?
	`
	args := []any{tenantID, startTime, endTime}

	keysetCond, keysetArgs := buildKeysetCondition(params, "hour", "country_code")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBy(params, "hour", "country_code")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var records []*periscopepb.ViewerGeoHourly
	for rows.Next() {
		var hour time.Time
		var tenantIDStr, countryCode string
		var viewerCount int32
		var viewerHours, egressGB float64

		err := rows.Scan(&hour, &tenantIDStr, &countryCode, &viewerCount, &viewerHours, &egressGB)
		if err != nil {
			s.logger.WithError(err).Error("Failed to scan viewer_geo_hourly row")
			continue
		}

		records = append(records, &periscopepb.ViewerGeoHourly{
			Id:          fmt.Sprintf("%s_%s", hour.Format(time.RFC3339), countryCode),
			Hour:        timestamppb.New(hour),
			TenantId:    tenantIDStr,
			CountryCode: countryCode,
			ViewerCount: viewerCount,
			ViewerHours: viewerHours,
			EgressGb:    egressGB,
		})
	}

	resultsLen := len(records)
	if resultsLen > params.Limit {
		records = records[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(records)
	}

	total := count.Total()

	var startCursor, endCursor string
	if len(records) > 0 {
		startCursor = pagination.EncodeCursor(records[0].Hour.AsTime(), records[0].CountryCode)
		endCursor = pagination.EncodeCursor(records[len(records)-1].Hour.AsTime(), records[len(records)-1].CountryCode)
	}

	return &periscopepb.GetViewerGeoHourlyResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Records:    records,
	}, nil
}

// ============================================================================
// Tenant Daily Stats
// ============================================================================

// GetTenantDailyStats returns daily tenant statistics from finalized viewer facts for PlatformOverview.dailyStats
func (s *PeriscopeServer) GetTenantDailyStats(ctx context.Context, req *periscopepb.GetTenantDailyStatsRequest) (*periscopepb.GetTenantDailyStatsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	days := req.GetDays()
	if days <= 0 {
		days = 7 // default to 7 days
	}
	if days > 90 {
		days = 90 // max 90 days
	}
	// The inclusive range is today plus the preceding days-1 calendar days.
	// Passing days itself selected eight buckets for a seven-day request and
	// then silently discarded one with LIMIT.
	lookbackDays := days - 1

	query := `
		WITH viewer AS (
			SELECT toDate(window_start) AS day, tenant_id,
			       sum(seconds_observed) / 3600.0 AS viewer_hours,
			       toInt32(uniqExact(node_id, session_id)) AS unique_viewers,
			       toInt32(uniqExact(node_id, session_id)) AS total_sessions,
			       toInt64(uniqExact(node_id, session_id)) AS total_views
			FROM viewer_usage_5m_v
			WHERE tenant_id = ? AND window_start >= toStartOfDay(today() - ?)
			  AND window_start < toStartOfDay(today() + 1)
			GROUP BY day, tenant_id
		), delivery AS (
			SELECT day, tenant_id, sum(bytes) / 1073741824.0 AS egress_gb
			FROM (
				SELECT toDate(toDateTime(intDiv(source_ended_at_ms, 1000))) AS day,
				       tenant_id, downloaded_bytes AS bytes
				FROM viewer_sessions_final_v
				WHERE tenant_id = ?
				  AND source_ended_at_ms >= toInt64(toUnixTimestamp(toStartOfDay(today() - ?))) * 1000
				  AND source_ended_at_ms < toInt64(toUnixTimestamp(toStartOfDay(today() + 1))) * 1000
				  AND closed_reason = 'final'
				UNION ALL
				SELECT toDate(toDateTime(intDiv(source_ended_at_ms, 1000))) AS day,
				       tenant_id, bytes_sent AS bytes
				FROM restream_sessions_final_v
				WHERE tenant_id = ?
				  AND source_ended_at_ms >= toInt64(toUnixTimestamp(toStartOfDay(today() - ?))) * 1000
				  AND source_ended_at_ms < toInt64(toUnixTimestamp(toStartOfDay(today() + 1))) * 1000
				  AND state IN ('idle', 'failed')
				  AND source_started_at_ms > 0 AND source_ended_at_ms > source_started_at_ms
			)
			GROUP BY day, tenant_id
		)
		SELECT if(d.tenant_id = toUUIDOrZero(''), v.day, d.day) AS result_day,
		       if(d.tenant_id = toUUIDOrZero(''), v.tenant_id, d.tenant_id) AS tenant_id,
		       ifNull(v.viewer_hours, 0),
		       ifNull(v.unique_viewers, 0), ifNull(v.total_sessions, 0),
		       ifNull(d.egress_gb, 0), ifNull(v.total_views, 0)
		FROM delivery d
		FULL OUTER JOIN viewer v USING (day, tenant_id)
		ORDER BY result_day DESC
		LIMIT ?
	`

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, tenantID, lookbackDays, tenantID, lookbackDays, tenantID, lookbackDays, days)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var stats []*periscopepb.TenantDailyStat
	for rows.Next() {
		var day time.Time
		var tenantIDStr string
		var viewerHours, egressGB float64
		var uniqueViewers, totalSessions int32
		var totalViews int64

		err := rows.Scan(&day, &tenantIDStr, &viewerHours, &uniqueViewers, &totalSessions, &egressGB, &totalViews)
		if err != nil {
			s.logger.WithError(err).Error("Failed to scan viewer_usage_5m_v daily row")
			continue
		}

		stats = append(stats, &periscopepb.TenantDailyStat{
			Id:            fmt.Sprintf("%s_%s", day.Format("2006-01-02"), tenantIDStr),
			Date:          timestamppb.New(day),
			TenantId:      tenantIDStr,
			EgressGb:      egressGB,
			ViewerHours:   viewerHours,
			UniqueViewers: uniqueViewers,
			TotalSessions: totalSessions,
			TotalViews:    totalViews,
		})
	}

	return &periscopepb.GetTenantDailyStatsResponse{
		Stats: stats,
	}, nil
}

// ============================================================================
// Processing Usage Queries (from canonical processing ledgers and rollups)
// ============================================================================

// GetProcessingUsage returns processing usage records and/or daily summaries for billing
func (s *PeriscopeServer) GetProcessingUsage(ctx context.Context, req *periscopepb.GetProcessingUsageRequest) (*periscopepb.GetProcessingUsageResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	streamID := req.GetStreamId()
	processType := req.GetProcessType()
	summaryOnly := req.GetSummaryOnly()

	response := &periscopepb.GetProcessingUsageResponse{}

	// processing_5m_v stores finalized per-window processing facts. Pivot to
	// the per-day per-codec summary shape the proto response exposes.
	summaryQuery := `
		SELECT toDate(window_start) AS day, tenant_id,
		       sumIf(media_seconds, process_type = 'Livepeer')                            AS livepeer_seconds,
		       toUInt64(uniqExactIf(source_event_id, process_type = 'Livepeer'))          AS livepeer_segment_count,
		       toUInt32(uniqExactIf(stream_id, process_type = 'Livepeer'))                AS livepeer_unique_streams,
		       sumIf(media_seconds, process_type = 'Livepeer' AND output_codec = 'h264')  AS livepeer_h264,
		       sumIf(media_seconds, process_type = 'Livepeer' AND output_codec = 'vp9')   AS livepeer_vp9,
		       sumIf(media_seconds, process_type = 'Livepeer' AND output_codec = 'av1')   AS livepeer_av1,
		       sumIf(media_seconds, process_type = 'Livepeer' AND output_codec IN ('hevc','h265')) AS livepeer_hevc,
		       sumIf(media_seconds, process_type = 'AV')                                  AS native_av_seconds,
		       toUInt64(uniqExactIf(source_event_id, process_type = 'AV'))                AS native_av_segment_count,
		       toUInt32(uniqExactIf(stream_id, process_type = 'AV'))                      AS native_av_unique_streams,
		       sumIf(media_seconds, process_type = 'AV' AND output_codec = 'h264')        AS native_av_h264,
		       sumIf(media_seconds, process_type = 'AV' AND output_codec = 'vp9')         AS native_av_vp9,
		       sumIf(media_seconds, process_type = 'AV' AND output_codec = 'av1')         AS native_av_av1,
		       sumIf(media_seconds, process_type = 'AV' AND output_codec IN ('hevc','h265')) AS native_av_hevc,
		       sumIf(media_seconds, process_type = 'AV' AND output_codec = 'aac')         AS native_av_aac,
		       sumIf(media_seconds, process_type = 'AV' AND output_codec = 'opus')        AS native_av_opus,
		       sumIf(media_seconds, track_type = 'audio')                                 AS audio_seconds,
		       sumIf(media_seconds, track_type = 'video')                                 AS video_seconds
		FROM processing_5m_v
		WHERE tenant_id = ? AND window_start >= ? AND window_start < ?
	`
	summaryArgs := []any{tenantID, startTime, endTime}
	if streamID != "" {
		summaryQuery += " AND stream_id = ?"
		summaryArgs = append(summaryArgs, streamID)
	}
	if processType != "" {
		summaryQuery += " AND process_type = ?"
		summaryArgs = append(summaryArgs, processType)
	}
	summaryQuery += `
		GROUP BY day, tenant_id
		ORDER BY day DESC
	`
	summaryRows, err := periscopequerydb.Query(ctx, s.clickhouse, summaryQuery, summaryArgs...)
	if err != nil {
		s.logger.WithError(err).Error("Failed to query processing_5m_v")
	} else {
		defer func() { _ = summaryRows.Close() }()
		for summaryRows.Next() {
			var day time.Time
			var tenantIDStr string
			var livepeerSeconds, nativeAvSeconds float64
			var livepeerSegmentCount, nativeAvSegmentCount uint64
			var livepeerUniqueStreams, nativeAvUniqueStreams uint32
			// Per-codec fields
			var livepeerH264, livepeerVp9, livepeerAv1, livepeerHevc float64
			var nativeAvH264, nativeAvVp9, nativeAvAv1, nativeAvHevc float64
			var nativeAvAac, nativeAvOpus float64
			var audioSeconds, videoSeconds float64

			scanErr := summaryRows.Scan(&day, &tenantIDStr,
				&livepeerSeconds, &livepeerSegmentCount, &livepeerUniqueStreams,
				&livepeerH264, &livepeerVp9, &livepeerAv1, &livepeerHevc,
				&nativeAvSeconds, &nativeAvSegmentCount, &nativeAvUniqueStreams,
				&nativeAvH264, &nativeAvVp9, &nativeAvAv1, &nativeAvHevc,
				&nativeAvAac, &nativeAvOpus,
				&audioSeconds, &videoSeconds)
			if scanErr != nil {
				s.logger.WithError(scanErr).Error("Failed to scan processing_5m_v row")
				continue
			}

			response.Summaries = append(response.Summaries, &periscopepb.ProcessingUsageSummary{
				Date:                  timestamppb.New(day),
				TenantId:              tenantIDStr,
				LivepeerSeconds:       livepeerSeconds,
				LivepeerSegmentCount:  livepeerSegmentCount,
				LivepeerUniqueStreams: livepeerUniqueStreams,
				LivepeerH264Seconds:   livepeerH264,
				LivepeerVp9Seconds:    livepeerVp9,
				LivepeerAv1Seconds:    livepeerAv1,
				LivepeerHevcSeconds:   livepeerHevc,
				NativeAvSeconds:       nativeAvSeconds,
				NativeAvSegmentCount:  nativeAvSegmentCount,
				NativeAvUniqueStreams: nativeAvUniqueStreams,
				NativeAvH264Seconds:   nativeAvH264,
				NativeAvVp9Seconds:    nativeAvVp9,
				NativeAvAv1Seconds:    nativeAvAv1,
				NativeAvHevcSeconds:   nativeAvHevc,
				NativeAvAacSeconds:    nativeAvAac,
				NativeAvOpusSeconds:   nativeAvOpus,
				AudioSeconds:          audioSeconds,
				VideoSeconds:          videoSeconds,
			})
		}
	}

	// Return early if only summaries are requested
	if summaryOnly {
		return response, nil
	}

	// Build count query for canonical finalized processing segment records.
	countQuery := `SELECT count(*) FROM processing_segments_final_v WHERE tenant_id = ? AND source_ended_at_ms >= ? AND source_ended_at_ms < ?`
	countArgs := []any{tenantID, startTime.UnixMilli(), endTime.UnixMilli()}
	if streamID != "" {
		countQuery += " AND stream_id = ?"
		countArgs = append(countArgs, streamID)
	}
	if processType != "" {
		countQuery += " AND process_type = ?"
		countArgs = append(countArgs, processType)
	}
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	// Query detailed records from the additive topology projection over
	// finalized processing facts. Raw
	// process_billing telemetry stays in processing_events for diagnostics;
	// this public usage surface follows the same canonical facts as billing.
	query := `
		SELECT toDateTime(intDiv(source_ended_at_ms, 1000)) AS timestamp,
		       tenant_id, node_id, stream_id, process_type, toInt64(round(media_seconds * 1000)) AS duration_ms,
		       nullIf(input_codec, ''), nullIf(output_codec, ''), nullIf(track_type, ''),
		       -- Livepeer fields
		       nullIf(segment_number, 0), nullIf(width, 0), nullIf(height, 0), nullIf(rendition_count, 0), NULL, NULL,
		       nullIf(livepeer_session_id, ''), nullIf(source_started_at_ms, 0), nullIf(input_bytes, 0), nullIf(output_bytes_total, 0),
		       NULL, nullIf(turnaround_ms, 0), nullIf(speed_factor, 0), NULL,
		       -- MistProcAV cumulative
		       nullIf(input_frames, 0), nullIf(output_frames, 0), NULL, NULL, NULL, is_final,
		       -- MistProcAV delta
		       nullIf(input_frames_delta, 0), nullIf(output_frames_delta, 0), nullIf(input_bytes_delta, 0), nullIf(output_bytes_delta, 0),
		       -- MistProcAV dimensions
		       NULL, NULL, nullIf(width, 0), nullIf(height, 0),
		       -- MistProcAV frame/audio
		       NULL, NULL, NULL, NULL,
		       -- MistProcAV timing
		       source_started_at_ms, source_ended_at_ms, NULL, NULL,
		       -- MistProcAV performance
		       nullIf(rtf_in, 0), nullIf(rtf_out, 0), NULL, NULL,
		       nullIf(cluster_id, ''), nullIf(origin_cluster_id, ''), nullIf(control_cell_id, '')
		FROM processing_segments_topology_v
		WHERE tenant_id = ? AND source_ended_at_ms >= ? AND source_ended_at_ms < ?
	`
	args := []any{tenantID, startTime.UnixMilli(), endTime.UnixMilli()}

	if streamID != "" {
		query += " AND stream_id = ?"
		args = append(args, streamID)
	}
	if processType != "" {
		query += " AND process_type = ?"
		args = append(args, processType)
	}

	var cursorParts []string
	if params.Cursor != nil {
		cursorParts = strings.SplitN(params.Cursor.ID, "|", 3)
	}
	timestampExpr := "toDateTime(intDiv(source_ended_at_ms, 1000))"
	keysetCond, keysetArgs, err := buildKeysetConditionN(params, timestampExpr, []string{"stream_id", "node_id", "process_type"}, cursorParts)
	if err != nil {
		return nil, err
	}
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderByN(params, timestampExpr, []string{"stream_id", "node_id", "process_type"})
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var records []*periscopepb.ProcessingUsageRecord
	for rows.Next() {
		var timestamp time.Time
		var tenantIDStr, nodeID, streamIDStr, processTypeStr string
		var durationMs int64
		// Common fields
		var inputCodec, outputCodec, trackType *string
		// Livepeer fields
		var segmentNumber, width, height, renditionCount, attemptCount *int32
		var uploadTimeUs, segmentStartMs, inputBytes, outputBytesTotal, turnaroundMs *int64
		var speedFactor *float64
		var livepeerSessionID, broadcasterURL, renditionsJSON *string
		// MistProcAV cumulative
		var inputFrames, outputFrames, decodeUs, transformUs, encodeUs *int64
		var isFinal *uint8
		// MistProcAV delta
		var inputFramesDelta, outputFramesDelta, inputBytesDelta, outputBytesDelta *int64
		// MistProcAV dimensions
		var inputWidth, inputHeight, outputWidth, outputHeight *int32
		// MistProcAV frame/audio
		var inputFpks, sampleRate, channels *int32
		var outputFpsMeasured *float64
		// MistProcAV timing
		var sourceTimestampMs, sinkTimestampMs, sourceAdvancedMs, sinkAdvancedMs *int64
		// MistProcAV performance
		var rtfIn, rtfOut *float64
		var pipelineLagMs, outputBitrateBps *int64
		var clusterID, originClusterID, controlCellID *string

		err := rows.Scan(&timestamp, &tenantIDStr, &nodeID, &streamIDStr, &processTypeStr, &durationMs,
			&inputCodec, &outputCodec, &trackType,
			// Livepeer fields
			&segmentNumber, &width, &height, &renditionCount, &broadcasterURL, &uploadTimeUs,
			&livepeerSessionID, &segmentStartMs, &inputBytes, &outputBytesTotal,
			&attemptCount, &turnaroundMs, &speedFactor, &renditionsJSON,
			// MistProcAV cumulative
			&inputFrames, &outputFrames, &decodeUs, &transformUs, &encodeUs, &isFinal,
			// MistProcAV delta
			&inputFramesDelta, &outputFramesDelta, &inputBytesDelta, &outputBytesDelta,
			// MistProcAV dimensions
			&inputWidth, &inputHeight, &outputWidth, &outputHeight,
			// MistProcAV frame/audio
			&inputFpks, &outputFpsMeasured, &sampleRate, &channels,
			// MistProcAV timing
			&sourceTimestampMs, &sinkTimestampMs, &sourceAdvancedMs, &sinkAdvancedMs,
			// MistProcAV performance
			&rtfIn, &rtfOut, &pipelineLagMs, &outputBitrateBps,
			&clusterID, &originClusterID, &controlCellID)
		if err != nil {
			s.logger.WithError(err).Error("Failed to scan processing_segments_final_v row")
			continue
		}

		record := &periscopepb.ProcessingUsageRecord{
			Id:              fmt.Sprintf("%s_%s", timestamp.Format(time.RFC3339Nano), streamIDStr),
			Timestamp:       timestamppb.New(timestamp),
			TenantId:        tenantIDStr,
			NodeId:          nodeID,
			StreamId:        streamIDStr,
			ProcessType:     processTypeStr,
			DurationMs:      durationMs,
			ClusterId:       clusterID,
			OriginClusterId: originClusterID,
			ControlCellId:   controlCellID,
			// Common fields
			InputCodec:  inputCodec,
			OutputCodec: outputCodec,
			TrackType:   trackType,
			// Livepeer fields
			SegmentNumber:     segmentNumber,
			Width:             width,
			Height:            height,
			RenditionCount:    renditionCount,
			BroadcasterUrl:    broadcasterURL,
			UploadTimeUs:      uploadTimeUs,
			LivepeerSessionId: livepeerSessionID,
			SegmentStartMs:    segmentStartMs,
			InputBytes:        inputBytes,
			OutputBytesTotal:  outputBytesTotal,
			AttemptCount:      attemptCount,
			TurnaroundMs:      turnaroundMs,
			SpeedFactor:       speedFactor,
			RenditionsJson:    renditionsJSON,
			// MistProcAV cumulative
			InputFrames:         inputFrames,
			OutputFrames:        outputFrames,
			DecodeUsPerFrame:    decodeUs,
			TransformUsPerFrame: transformUs,
			EncodeUsPerFrame:    encodeUs,
			// MistProcAV delta
			InputFramesDelta:  inputFramesDelta,
			OutputFramesDelta: outputFramesDelta,
			InputBytesDelta:   inputBytesDelta,
			OutputBytesDelta:  outputBytesDelta,
			// MistProcAV dimensions
			InputWidth:   inputWidth,
			InputHeight:  inputHeight,
			OutputWidth:  outputWidth,
			OutputHeight: outputHeight,
			// MistProcAV frame/audio
			InputFpks:         inputFpks,
			OutputFpsMeasured: outputFpsMeasured,
			SampleRate:        sampleRate,
			Channels:          channels,
			// MistProcAV timing
			SourceTimestampMs: sourceTimestampMs,
			SinkTimestampMs:   sinkTimestampMs,
			SourceAdvancedMs:  sourceAdvancedMs,
			SinkAdvancedMs:    sinkAdvancedMs,
			// MistProcAV performance
			RtfIn:            rtfIn,
			RtfOut:           rtfOut,
			PipelineLagMs:    pipelineLagMs,
			OutputBitrateBps: outputBitrateBps,
		}

		// Handle is_final separately (UInt8 → bool conversion)
		if isFinal != nil {
			isFinalBool := *isFinal == 1
			record.IsFinal = &isFinalBool
		}

		records = append(records, record)
	}

	resultsLen := len(records)
	if resultsLen > params.Limit {
		records = records[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(records)
	}

	total := count.Total()

	var startCursor, endCursor string
	if len(records) > 0 {
		startCursor = pagination.EncodeCursor(records[0].Timestamp.AsTime(), records[0].StreamId+"|"+records[0].NodeId+"|"+records[0].ProcessType)
		endCursor = pagination.EncodeCursor(records[len(records)-1].Timestamp.AsTime(), records[len(records)-1].StreamId+"|"+records[len(records)-1].NodeId+"|"+records[len(records)-1].ProcessType)
	}

	response.Pagination = buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor)
	response.Records = records

	return response, nil
}

// GetLiveUsageSummary returns a near-real-time usage summary for billing dashboards.
// Structure matches UsageSummary for consistency between live and finalized invoices.
func (s *PeriscopeServer) GetLiveUsageSummary(ctx context.Context, req *periscopepb.GetLiveUsageSummaryRequest) (*periscopepb.GetLiveUsageSummaryResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	summary := &periscopepb.LiveUsageSummary{
		TenantId:    tenantID,
		PeriodStart: timestamppb.New(startTime),
		PeriodEnd:   timestamppb.New(endTime),
	}

	queryFailures := 0
	queryCount := 0
	var lastErr error
	recordQueryError := func(err error, message string) {
		if err == nil || errors.Is(err, database.ErrNoRows) {
			return
		}
		queryFailures++
		lastErr = err
		s.logger.WithError(err).Warn(message)
	}

	// Stream runtime reads the 5-minute ledger plus live time it has not covered yet.
	var maxViewers, totalStreams int32
	var streamHours float64
	queryCount++
	queryCtx, cancel := withClickhouseTimeout(ctx)
	streamHours, maxViewers, totalStreams, err = s.queryStreamRuntimeSummary(queryCtx, tenantID, startTime, endTime)
	cancel()
	recordQueryError(err, "Failed to query stream runtime summary")
	summary.MaxViewers = maxViewers
	summary.TotalStreams = totalStreams
	summary.StreamHours = streamHours

	// Viewer duration and session counts combine finalized 5-minute usage with
	// current session facts that have not appeared in the usage ledger yet.
	var totalSessionSeconds uint64
	var totalViewers uint32
	var uniqueViewers uint32
	queryCount++
	queryCtx, cancel = withClickhouseTimeout(ctx)
	err = periscopequerydb.QueryRow(queryCtx, s.clickhouse, `
		WITH `+dbqueries.ViewerLifecyclesCTE("tenant_id = ?")+`
		SELECT
			toUInt64(COALESCE(sum(seconds_observed), 0)) AS total_session_seconds,
			toUInt32(uniqExact(session_key)) AS total_viewers,
			toUInt32(uniqExact(viewer_key)) AS unique_viewers
		FROM (
			SELECT
				toUInt64(seconds_observed) AS seconds_observed,
				toUInt64(down_bytes_observed) AS down_bytes_observed,
				concat(toString(u.node_id), '|', u.session_id) AS session_key,
				if(s.host != '', s.host, concat(toString(u.node_id), '|', u.session_id)) AS viewer_key
			FROM viewer_usage_5m_v u
			LEFT JOIN viewer_sessions_final_v s USING (tenant_id, node_id, session_id, source_event_id)
			WHERE u.tenant_id = ?
			  AND u.window_start >= ?
			  AND u.window_start <  ?
			UNION ALL
			SELECT
				toUInt64(greatest(0, dateDiff('second', greatest(lifecycle_started_at, ?), least(lifecycle_ended_at, ?)))) AS seconds_observed,
				toUInt64(0) AS down_bytes_observed,
				concat(toString(node_id), '|', session_id) AS session_key,
				concat(toString(node_id), '|', session_id) AS viewer_key
			FROM viewer_lifecycles
			WHERE lifecycle_started_at < ?
			  AND lifecycle_ended_at >= ?
			  AND (lifecycle_open OR (tenant_id, node_id, session_id) NOT IN (
			      SELECT tenant_id, node_id, session_id
			      FROM viewer_usage_5m_v
			      WHERE tenant_id = ?
			        AND window_start >= ?
			        AND window_start <  ?
			  ))
		)
	`, tenantID, tenantID, startTime, endTime, startTime, endTime, endTime, startTime, tenantID, startTime, endTime).Scan(&totalSessionSeconds, &totalViewers, &uniqueViewers)
	cancel()
	recordQueryError(err, "Failed to query viewer usage facts for live usage")
	var egressBytes uint64
	queryCount++
	queryCtx, cancel = withClickhouseTimeout(ctx)
	err = periscopequerydb.QueryRow(queryCtx, s.clickhouse, `
		SELECT toUInt64(COALESCE(sum(down_bytes_observed), 0))
		FROM delivery_usage_5m_v
		WHERE tenant_id = ? AND window_start >= ? AND window_start < ?
	`, tenantID, startTime, endTime).Scan(&egressBytes)
	cancel()
	recordQueryError(err, "Failed to query delivery egress facts for live usage")
	summary.ViewerHours = float64(totalSessionSeconds) / 3600.0
	summary.EgressGb = float64(egressBytes) / (1024 * 1024 * 1024)
	summary.UniqueUsers = int32(uniqueViewers)
	summary.TotalViewers = int32(totalViewers)

	// Peak bandwidth from client_qoe_5m (avg_bw_out is bytes/sec, convert to Mbps)
	var peakBandwidthBytes float64
	queryCount++
	queryCtx, cancel = withClickhouseTimeout(ctx)
	err = periscopequerydb.QueryRow(queryCtx, s.clickhouse, `
		SELECT COALESCE(max(bucket_avg_bw_out), 0) AS peak_bandwidth
		FROM (`+clientQoeBuckets(`tenant_id = ? AND timestamp_5m >= ? AND timestamp_5m < ?`)+`)
	`, tenantID, startTime, endTime).Scan(&peakBandwidthBytes)
	cancel()
	recordQueryError(err, "Failed to query client_qoe_5m for peak bandwidth")
	summary.PeakBandwidthMbps = peakBandwidthBytes * 8 / (1024 * 1024) // bytes/sec to Mbps

	// Time-weighted average storage GB over the queried range. The rollup
	// stores per-window gb_seconds; dividing the sum by the elapsed seconds
	// gives a true range-average.
	// Read cold (S3) as the customer-facing storage product.
	rangeSeconds := endTime.Sub(startTime).Seconds()
	var avgGb float64
	if rangeSeconds > 0 {
		queryCount++
		queryCtx, cancel = withClickhouseTimeout(ctx)
		err = periscopequerydb.QueryRow(queryCtx, s.clickhouse, `
			SELECT COALESCE(sum(gb_seconds), 0) AS gb_seconds
			FROM storage_gb_seconds_5m_v
			WHERE tenant_id = ?
			  AND storage_scope = 'cold'
			  AND window_start >= ?
			  AND window_start <  ?
		`, tenantID, startTime, endTime).Scan(&avgGb)
		cancel()
		recordQueryError(err, "Failed to query storage_gb_seconds_5m_v")
		avgGb = avgGb / rangeSeconds
	}
	summary.DisplayStorageGb = avgGb

	// Per-codec processing breakdown + segment counts from finalized 5-minute processing facts.
	var livepeerH264, livepeerVp9, livepeerAv1, livepeerHevc float64
	var nativeAvH264, nativeAvVp9, nativeAvAv1, nativeAvHevc float64
	var nativeAvAac, nativeAvOpus float64
	var livepeerSegmentCount, nativeAvSegmentCount uint64
	var livepeerUniqueStreams, nativeAvUniqueStreams uint32
	queryCount++
	queryCtx, cancel = withClickhouseTimeout(ctx)
	err = periscopequerydb.QueryRow(queryCtx, s.clickhouse, `
		SELECT
			sumIf(media_seconds, process_type = 'Livepeer' AND output_codec = 'h264')                AS livepeer_h264,
			sumIf(media_seconds, process_type = 'Livepeer' AND output_codec = 'vp9')                 AS livepeer_vp9,
			sumIf(media_seconds, process_type = 'Livepeer' AND output_codec = 'av1')                 AS livepeer_av1,
			sumIf(media_seconds, process_type = 'Livepeer' AND output_codec IN ('hevc','h265'))      AS livepeer_hevc,
			sumIf(media_seconds, process_type = 'AV'       AND output_codec = 'h264')                AS native_av_h264,
			sumIf(media_seconds, process_type = 'AV'       AND output_codec = 'vp9')                 AS native_av_vp9,
			sumIf(media_seconds, process_type = 'AV'       AND output_codec = 'av1')                 AS native_av_av1,
			sumIf(media_seconds, process_type = 'AV'       AND output_codec IN ('hevc','h265'))      AS native_av_hevc,
			sumIf(media_seconds, process_type = 'AV'       AND output_codec = 'aac')                 AS native_av_aac,
			sumIf(media_seconds, process_type = 'AV'       AND output_codec = 'opus')                AS native_av_opus,
			toUInt64(uniqExactIf(source_event_id, process_type = 'Livepeer'))                        AS livepeer_segment_count,
			toUInt64(uniqExactIf(source_event_id, process_type = 'AV'))                              AS native_av_segment_count,
			toUInt32(uniqExactIf(stream_id, process_type = 'Livepeer'))                              AS livepeer_unique_streams,
			toUInt32(uniqExactIf(stream_id, process_type = 'AV'))                                    AS native_av_unique_streams
		FROM processing_5m_v
		WHERE tenant_id = ?
		  AND window_start >= ?
		  AND window_start <  ?
	`, tenantID, startTime, endTime).Scan(
		&livepeerH264, &livepeerVp9, &livepeerAv1, &livepeerHevc,
		&nativeAvH264, &nativeAvVp9, &nativeAvAv1, &nativeAvHevc,
		&nativeAvAac, &nativeAvOpus,
		&livepeerSegmentCount, &nativeAvSegmentCount,
		&livepeerUniqueStreams, &nativeAvUniqueStreams,
	)
	cancel()
	recordQueryError(err, "Failed to query processing_5m_v for per-codec breakdown")
	summary.LivepeerH264Seconds = livepeerH264
	summary.LivepeerVp9Seconds = livepeerVp9
	summary.LivepeerAv1Seconds = livepeerAv1
	summary.LivepeerHevcSeconds = livepeerHevc
	summary.NativeAvH264Seconds = nativeAvH264
	summary.NativeAvVp9Seconds = nativeAvVp9
	summary.NativeAvAv1Seconds = nativeAvAv1
	summary.NativeAvHevcSeconds = nativeAvHevc
	summary.NativeAvAacSeconds = nativeAvAac
	summary.NativeAvOpusSeconds = nativeAvOpus
	summary.LivepeerSegmentCount = livepeerSegmentCount
	summary.NativeAvSegmentCount = nativeAvSegmentCount
	summary.LivepeerUniqueStreams = livepeerUniqueStreams
	summary.NativeAvUniqueStreams = nativeAvUniqueStreams

	// Geographic summary from current session facts.
	var uniqueCountries, uniqueCities int32
	queryCount++
	queryCtx, cancel = withClickhouseTimeout(ctx)
	err = periscopequerydb.QueryRow(queryCtx, s.clickhouse, `
		WITH `+dbqueries.ViewerLifecyclesCTE("tenant_id = ?")+`
		SELECT
			toInt32(uniqExactIf(country_code, country_code != '')) AS unique_countries,
			toInt32(uniqExactIf(city, city != '')) AS unique_cities
		FROM (
			SELECT country_code, '' AS city
			FROM viewer_geo_hourly
			WHERE tenant_id = ?
			  AND hour >= ?
			  AND hour <= ?
			UNION ALL
			SELECT country_code, city
			FROM viewer_lifecycles
			WHERE lifecycle_started_at <= ?
			  AND lifecycle_ended_at >= ?
			  AND (lifecycle_open OR (tenant_id, node_id, session_id) NOT IN (
			      SELECT tenant_id, node_id, session_id
			      FROM viewer_usage_5m_v
			      WHERE tenant_id = ?
			        AND window_start >= ?
			        AND window_start <  ?
			  ))
		)
	`, tenantID, tenantID, startTime, endTime, endTime, startTime, tenantID, startTime, endTime).Scan(&uniqueCountries, &uniqueCities)
	cancel()
	recordQueryError(err, "Failed to query current viewer geography")
	summary.UniqueCountries = uniqueCountries
	summary.UniqueCities = uniqueCities

	// Geo breakdown by country (top 20)
	queryCount++
	queryCtx, cancel = withClickhouseTimeout(ctx)
	rows, err := periscopequerydb.Query(queryCtx, s.clickhouse, `
		WITH `+dbqueries.ViewerLifecyclesCTE("tenant_id = ?")+`
		SELECT
			country_code,
			toInt32(sum(viewer_count)) AS viewer_count,
			sum(viewer_hours) AS viewer_hours,
			sum(egress_gb) AS egress_gb
		FROM (
			SELECT
				country_code,
				viewer_count,
				viewer_hours,
				egress_gb
			FROM viewer_geo_hourly
			WHERE tenant_id = ?
			  AND hour >= ?
			  AND hour <= ?
			UNION ALL
			SELECT
				country_code,
				toUInt64(uniqExact(node_id, session_id)) AS viewer_count,
				sum(greatest(0, dateDiff('second', greatest(lifecycle_started_at, ?), least(lifecycle_ended_at, ?)))) / 3600.0 AS viewer_hours,
				toFloat64(0) AS egress_gb
			FROM viewer_lifecycles
			WHERE lifecycle_started_at <= ?
			  AND lifecycle_ended_at >= ?
			  AND country_code != ''
			  AND (lifecycle_open OR (tenant_id, node_id, session_id) NOT IN (
			      SELECT tenant_id, node_id, session_id
			      FROM viewer_usage_5m_v
			      WHERE tenant_id = ?
			        AND window_start >= ?
			        AND window_start <  ?
			  ))
			GROUP BY country_code
		)
		GROUP BY country_code
		ORDER BY viewer_hours DESC
		LIMIT 20
	`, tenantID, tenantID, startTime, endTime, startTime, endTime, endTime, startTime, tenantID, startTime, endTime)
	if err != nil {
		cancel()
		recordQueryError(err, "Failed to query current geo breakdown")
	} else if rows != nil {
		defer func() {
			_ = rows.Close()
			cancel()
		}()
		for rows.Next() {
			var countryCode string
			var viewerCount int32
			var viewerHours, egressGb float64
			if scanErr := rows.Scan(&countryCode, &viewerCount, &viewerHours, &egressGb); scanErr != nil {
				recordQueryError(scanErr, "Failed to scan geo breakdown row")
				continue
			}
			summary.GeoBreakdown = append(summary.GeoBreakdown, &periscopepb.CountryMetric{
				CountryCode: countryCode,
				ViewerCount: viewerCount,
				ViewerHours: viewerHours,
				EgressGb:    egressGb,
			})
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			recordQueryError(rowsErr, "Failed to read geo breakdown rows")
		}
	}

	// Storage lifecycle - artifact counts (from artifact_events)
	var clipsCreated, clipsDeleted, dvrCreated, dvrDeleted, vodCreated, vodDeleted uint32
	queryCount++
	queryCtx, cancel = withClickhouseTimeout(ctx)
	// Count over the same deduped artifact-event surface used by history reads.
	err = periscopequerydb.QueryRow(queryCtx, s.clickhouse, `
		SELECT
			countIf(content_type = 'clip' AND stage = 'completed') AS clips_created,
			countIf(content_type = 'clip' AND stage = 'deleted') AS clips_deleted,
			countIf(content_type = 'dvr' AND stage = 'completed') AS dvr_created,
			countIf(content_type = 'dvr' AND stage = 'deleted') AS dvr_deleted,
			countIf(content_type = 'vod' AND stage = 'completed') AS vod_created,
			countIf(content_type = 'vod' AND stage = 'deleted') AS vod_deleted
		FROM artifact_events_deduped
		WHERE tenant_id = ? AND timestamp BETWEEN ? AND ?
	`, tenantID, startTime, endTime).Scan(
		&clipsCreated, &clipsDeleted, &dvrCreated, &dvrDeleted, &vodCreated, &vodDeleted,
	)
	cancel()
	recordQueryError(err, "Failed to query artifact_events for storage lifecycle")
	summary.ClipsCreated = clipsCreated
	summary.ClipsDeleted = clipsDeleted
	summary.DvrCreated = dvrCreated
	summary.DvrDeleted = dvrDeleted
	summary.VodCreated = vodCreated
	summary.VodDeleted = vodDeleted

	// Storage breakdown from latest snapshot (hot + cold)
	var hotClipBytes, hotDvrBytes, hotVodBytes uint64
	queryCount++
	queryCtx, cancel = withClickhouseTimeout(ctx)
	err = periscopequerydb.QueryRow(queryCtx, s.clickhouse, `
		SELECT
			COALESCE(argMax(clip_bytes, timestamp), 0),
			COALESCE(argMax(dvr_bytes, timestamp), 0),
			COALESCE(argMax(vod_bytes, timestamp), 0)
		FROM storage_snapshots
		WHERE tenant_id = ? AND storage_scope = 'hot' AND timestamp <= ?
	`, tenantID, endTime).Scan(
		&hotClipBytes, &hotDvrBytes, &hotVodBytes,
	)
	cancel()
	recordQueryError(err, "Failed to query hot storage_snapshots for storage breakdown")

	var coldFrozenClipBytes, coldFrozenDvrBytes, coldFrozenVodBytes uint64
	queryCount++
	queryCtx, cancel = withClickhouseTimeout(ctx)
	err = periscopequerydb.QueryRow(queryCtx, s.clickhouse, `
		SELECT
			COALESCE(argMax(frozen_clip_bytes, timestamp), 0),
			COALESCE(argMax(frozen_dvr_bytes, timestamp), 0),
			COALESCE(argMax(frozen_vod_bytes, timestamp), 0)
		FROM storage_snapshots
		WHERE tenant_id = ? AND storage_scope = 'cold' AND timestamp <= ?
	`, tenantID, endTime).Scan(
		&coldFrozenClipBytes, &coldFrozenDvrBytes, &coldFrozenVodBytes,
	)
	cancel()
	recordQueryError(err, "Failed to query cold storage_snapshots for storage breakdown")

	summary.ClipBytes = hotClipBytes
	summary.DvrBytes = hotDvrBytes
	summary.VodBytes = hotVodBytes
	summary.FrozenClipBytes = coldFrozenClipBytes
	summary.FrozenDvrBytes = coldFrozenDvrBytes
	summary.FrozenVodBytes = coldFrozenVodBytes

	// Point-in-time analytics count and bytes for artifacts currently synced to
	// S3. This uses the lifecycle projection instead of node diagnostic events.
	var syncedArtifactCount uint32
	var syncedArtifactBytes uint64
	queryCount++
	queryCtx, cancel = withClickhouseTimeout(ctx)
	err = periscopequerydb.QueryRow(queryCtx, s.clickhouse, `
			SELECT
				countIf(is_synced = true) AS synced_artifact_count,
				ifNull(sumIf(size_bytes, is_synced = true), toUInt64(0)) AS synced_artifact_bytes
			FROM artifact_state_current FINAL
			WHERE tenant_id = ?
		`, tenantID).Scan(
		&syncedArtifactCount, &syncedArtifactBytes,
	)
	cancel()
	recordQueryError(err, "Failed to query artifact_state_current for synced artifacts")
	summary.SyncedArtifactCount = syncedArtifactCount
	summary.SyncedArtifactBytes = syncedArtifactBytes

	if queryFailures > 0 {
		return nil, wrapClickhouseError(lastErr, "database error")
	}

	return &periscopepb.GetLiveUsageSummaryResponse{Summary: summary}, nil
}

// ============================================================================
// Rebuffering Events (buffer-state transitions of stream_health_samples)
// ============================================================================

// rebufferLookback is how far before the requested range the previous buffer
// state of a stream is looked for. Live streams report health every ten
// seconds, so a stream without a sample for an hour has ended and an older
// sample belongs to an earlier session.
const rebufferLookback = time.Hour

// rebufferingTransitionsQuery returns every FULL, DRY, RECOVER or EMPTY buffer
// edge Mist reported for the tenant's live streams from rebufferLookback before
// start through end, with the previous edge of the stream on the same node and
// whether the edge starts or ends a rebuffer. A stream whose input goes away
// while its buffer is DRY reports EMPTY next and never RECOVER, so EMPTY after
// DRY ends that rebuffer; the edge's buffer state tells a recovery from a stream
// end. The first edge of a stream on a node has an empty previous state. Each
// node holds its own buffer of a stream an origin and its edges both serve, so
// transitions never cross nodes. A periodic sample has no buffer_edge_at: its
// state is derived by Periscope Ingest, not reported by Mist, so it is left
// out. Edges are ordered by Mist's millisecond event time, then ingest_id, at
// read time, so the transitions do not depend on how or when the samples were
// inserted. The caller restricts the result to edges at start and later.
func rebufferingTransitionsQuery(tenantID, streamID string, start, end time.Time) (string, []any) {
	query := `
		SELECT assumeNotNull(buffer_edge_at) AS edge_at, tenant_id, stream_id, node_id, ingest_id, buffer_state,
		       lagInFrame(buffer_state, 1, '') OVER (
		           PARTITION BY tenant_id, stream_id, node_id ORDER BY edge_at, ingest_id
		           ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS prev_state,
		       if(buffer_state = 'DRY' AND prev_state IN ('FULL', 'RECOVER'), 1, 0) AS rebuffer_start,
		       if(buffer_state IN ('RECOVER', 'EMPTY') AND prev_state = 'DRY', 1, 0) AS rebuffer_end
		FROM stream_health_samples
		WHERE tenant_id = ? AND artifact_hash = '' AND buffer_state IN ('FULL', 'DRY', 'RECOVER', 'EMPTY')
		  AND buffer_edge_at IS NOT NULL AND timestamp >= ? AND timestamp <= ?`
	args := []any{tenantID, start.Add(-rebufferLookback), end}
	if streamID != "" {
		query += ` AND stream_id = ?`
		args = append(args, streamID)
	}
	return query, args
}

// GetRebufferingEvents returns buffer state transition events
func (s *PeriscopeServer) GetRebufferingEvents(ctx context.Context, req *periscopepb.GetRebufferingEventsRequest) (*periscopepb.GetRebufferingEventsResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	transitions, transitionArgs := rebufferingTransitionsQuery(tenantID, req.GetStreamId(), startTime, endTime)
	outerFilter := ` WHERE edge_at >= ?`
	outerArgs := []any{startTime}
	if req.NodeId != nil && *req.NodeId != "" {
		outerFilter += ` AND node_id = ?`
		outerArgs = append(outerArgs, *req.NodeId)
	}

	countQuery := `SELECT count(*) FROM (` + transitions + `)` + outerFilter
	countArgs := append(append([]any{}, transitionArgs...), outerArgs...)
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	query := `
		SELECT edge_at, tenant_id, stream_id, node_id, ingest_id, buffer_state, prev_state, rebuffer_start, rebuffer_end
		FROM (` + transitions + `)` + outerFilter
	args := append(append([]any{}, transitionArgs...), outerArgs...)

	// Two edges of one node can share an event time, so the keyset also
	// carries ingest_id; without it a page boundary between them would skip
	// the second edge. A positional bind formats a time.Time to whole seconds,
	// so the cursor's edge time is compared in milliseconds.
	const edgeMillis = "toUnixTimestamp64Milli(edge_at)"
	keysetCols := []string{"stream_id", "node_id", "ingest_id"}
	var cursorParts []string
	if params.Cursor != nil {
		cursorParts = strings.SplitN(params.Cursor.ID, "|", len(keysetCols))
	}
	keysetCond, keysetArgs, err := buildKeysetConditionN(params, edgeMillis, keysetCols, cursorParts)
	if err != nil {
		return nil, err
	}
	if keysetCond != "" {
		keysetArgs[0] = params.Cursor.Timestamp.UnixMilli()
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderByN(params, edgeMillis, keysetCols)
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var events []*periscopepb.RebufferingEvent
	for rows.Next() {
		var timestamp time.Time
		var rebufferStart, rebufferEnd uint8
		var tenantIDStr, streamIDStr, nodeID, ingestID, bufferState, prevState string

		err := rows.Scan(&timestamp, &tenantIDStr, &streamIDStr, &nodeID, &ingestID, &bufferState, &prevState, &rebufferStart, &rebufferEnd)
		if err != nil {
			return nil, wrapClickhouseError(err, "scan rebuffering event")
		}

		// The ID is the keyset tuple after the edge time, so a cursor built
		// from any event's timestamp and ID, as the Gateway does for each
		// connection edge, resumes paging right after that event.
		event := &periscopepb.RebufferingEvent{
			Id:          streamIDStr + "|" + nodeID + "|" + ingestID,
			Timestamp:   timestamppb.New(timestamp),
			TenantId:    tenantIDStr,
			StreamId:    streamIDStr,
			NodeId:      nodeID,
			BufferState: bufferState,
			PrevState:   prevState,
		}
		if rebufferStart != 0 {
			event.RebufferStart = timestamppb.New(timestamp)
		}
		if rebufferEnd != 0 {
			event.RebufferEnd = timestamppb.New(timestamp)
		}
		events = append(events, event)
	}

	resultsLen := len(events)
	if resultsLen > params.Limit {
		events = events[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(events)
	}

	total := count.Total()

	var startCursor, endCursor string
	if len(events) > 0 {
		startCursor = pagination.EncodeCursor(events[0].Timestamp.AsTime(), events[0].Id)
		endCursor = pagination.EncodeCursor(events[len(events)-1].Timestamp.AsTime(), events[len(events)-1].Id)
	}

	return &periscopepb.GetRebufferingEventsResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Events:     events,
	}, nil
}

// ============================================================================
// Tenant Analytics Daily (from canonical finalized session facts)
// ============================================================================

// GetTenantAnalyticsDaily returns daily tenant-level analytics rollups
func (s *PeriscopeServer) GetTenantAnalyticsDaily(ctx context.Context, req *periscopepb.GetTenantAnalyticsDailyRequest) (*periscopepb.GetTenantAnalyticsDailyResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	// Count query
	startMillis, endMillis := startTime.UnixMilli(), endTime.UnixMilli()
	countQuery := `
		SELECT count()
		FROM (
			SELECT day FROM (
				SELECT DISTINCT toDate(toDateTime(intDiv(source_ended_at_ms, 1000))) AS day
				FROM viewer_sessions_final_v
				WHERE tenant_id = ? AND source_ended_at_ms >= ? AND source_ended_at_ms < ?
				  AND closed_reason = 'final'
				UNION DISTINCT
				SELECT DISTINCT toDate(toDateTime(intDiv(source_ended_at_ms, 1000))) AS day
				FROM restream_sessions_final_v
				WHERE tenant_id = ? AND source_ended_at_ms >= ? AND source_ended_at_ms < ?
				  AND state IN ('idle', 'failed')
				  AND source_started_at_ms > 0 AND source_ended_at_ms > source_started_at_ms
			)
		)`
	count := s.countAsync(ctx, countQuery, tenantID, startMillis, endMillis, tenantID, startMillis, endMillis)
	defer count.Close()

	query := `
		WITH viewer AS (
			SELECT toDate(toDateTime(intDiv(source_ended_at_ms, 1000))) AS day, tenant_id,
			       toInt64(uniqExact(node_id, session_id)) AS total_views,
			       toInt32(uniqExact(if(host != '', host, concat(toString(node_id), '|', session_id)))) AS unique_viewers
			FROM viewer_sessions_final_v
			WHERE tenant_id = ? AND source_ended_at_ms >= ? AND source_ended_at_ms < ?
			  AND closed_reason = 'final'
			GROUP BY day, tenant_id
		), delivery AS (
			SELECT day, tenant_id, toInt32(uniqExact(stream_id)) AS total_streams,
			       toInt64(sum(bytes)) AS egress_bytes
			FROM (
				SELECT toDate(toDateTime(intDiv(source_ended_at_ms, 1000))) AS day,
				       tenant_id, stream_id, downloaded_bytes AS bytes
				FROM viewer_sessions_final_v
				WHERE tenant_id = ? AND source_ended_at_ms >= ? AND source_ended_at_ms < ?
				  AND closed_reason = 'final'
				UNION ALL
				SELECT toDate(toDateTime(intDiv(source_ended_at_ms, 1000))) AS day,
				       tenant_id, stream_id, bytes_sent AS bytes
				FROM restream_sessions_final_v
				WHERE tenant_id = ? AND source_ended_at_ms >= ? AND source_ended_at_ms < ?
				  AND state IN ('idle', 'failed')
				  AND source_started_at_ms > 0 AND source_ended_at_ms > source_started_at_ms
			)
			GROUP BY day, tenant_id
		)
		SELECT if(d.tenant_id = toUUIDOrZero(''), v.day, d.day) AS result_day,
		       if(d.tenant_id = toUUIDOrZero(''), v.tenant_id, d.tenant_id) AS tenant_id,
		       ifNull(d.total_streams, 0), ifNull(v.total_views, 0),
		       ifNull(v.unique_viewers, 0), ifNull(d.egress_bytes, 0)
		FROM delivery d FULL OUTER JOIN viewer v USING (day, tenant_id)
		WHERE 1 = 1
	`
	args := []any{
		tenantID, startMillis, endMillis,
		tenantID, startMillis, endMillis,
		tenantID, startMillis, endMillis,
	}

	keysetCond, keysetArgs := buildKeysetConditionSingle(params, "result_day")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBySingle(params, "result_day")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var records []*periscopepb.TenantAnalyticsDaily
	for rows.Next() {
		var day time.Time
		var tenantIDStr string
		var totalStreams int32
		var totalViews int64
		var uniqueViewers int32
		var egressBytes int64

		err := rows.Scan(&day, &tenantIDStr, &totalStreams, &totalViews, &uniqueViewers, &egressBytes)
		if err != nil {
			s.logger.WithError(err).Error("Failed to scan tenant daily session-fact row")
			continue
		}

		records = append(records, &periscopepb.TenantAnalyticsDaily{
			Id:            fmt.Sprintf("%s_%s", day.Format("2006-01-02"), tenantIDStr),
			Day:           timestamppb.New(day),
			TenantId:      tenantIDStr,
			TotalStreams:  totalStreams,
			TotalViews:    totalViews,
			UniqueViewers: uniqueViewers,
			EgressBytes:   egressBytes,
		})
	}

	resultsLen := len(records)
	if resultsLen > params.Limit {
		records = records[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(records)
	}

	total := count.Total()

	var startCursor, endCursor string
	if len(records) > 0 {
		startCursor = pagination.EncodeCursor(records[0].Day.AsTime(), "")
		endCursor = pagination.EncodeCursor(records[len(records)-1].Day.AsTime(), "")
	}

	return &periscopepb.GetTenantAnalyticsDailyResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Records:    records,
	}, nil
}

// ============================================================================
// Stream Analytics Daily (from canonical viewer session facts)
// ============================================================================

// GetStreamAnalyticsDaily returns daily stream-level analytics rollups
func (s *PeriscopeServer) GetStreamAnalyticsDaily(ctx context.Context, req *periscopepb.GetStreamAnalyticsDailyRequest) (*periscopepb.GetStreamAnalyticsDailyResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}
	startDayInclusive := startTime.UTC().Truncate(24 * time.Hour)
	endDayExclusive := endTime.UTC().Truncate(24 * time.Hour)
	if endTime.After(endDayExclusive) {
		endDayExclusive = endDayExclusive.Add(24 * time.Hour)
	}

	// The postdeploy backfill and refresh worker maintain one end-day contract
	// for both playback and restream egress. Reads stay on the daily projection;
	// they never rescan the 730-day projection-partitioned fact tables. A
	// stored row under the zero stream id holds artifact views, not a stream.
	dailySource := `
		WITH daily AS (
			SELECT day, tenant_id, stream_id,
				toUInt64(total_views) AS total_views,
				toUInt64(unique_viewers) AS unique_viewers,
				toUInt32(unique_countries) AS unique_countries,
				toUInt32(unique_cities) AS unique_cities,
				toUInt64(egress_bytes) AS egress_bytes
			FROM stream_analytics_daily
			WHERE tenant_id = ? AND day >= toDate(?) AND day < toDate(?)
			  AND stream_id != toUUIDOrZero('')
		)`
	dailyArgs := []any{tenantID, startDayInclusive, endDayExclusive}
	countQuery := dailySource + ` SELECT count() FROM daily WHERE 1 = 1`
	countArgs := append([]any(nil), dailyArgs...)
	if streamID := req.GetStreamId(); streamID != "" {
		countQuery += ` AND stream_id = ?`
		countArgs = append(countArgs, streamID)
	}
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	query := dailySource + `
		SELECT
			day,
			tenant_id,
			stream_id,
			toInt64(total_views) AS total_views,
			toInt32(unique_viewers) AS unique_viewers,
			toInt32(unique_countries) AS unique_countries,
			toInt32(unique_cities) AS unique_cities,
			toInt64(egress_bytes) AS egress_bytes
		FROM daily
		WHERE 1 = 1
	`
	args := append([]any(nil), dailyArgs...)

	if streamID := req.GetStreamId(); streamID != "" {
		query += ` AND stream_id = ?`
		args = append(args, streamID)
	}

	keysetCond, keysetArgs := buildKeysetCondition(params, "day", "stream_id")
	if keysetCond != "" {
		query += keysetCond
		args = append(args, keysetArgs...)
	}

	query += buildOrderBy(params, "day", "stream_id")
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var records []*periscopepb.StreamAnalyticsDaily
	for rows.Next() {
		var day time.Time
		var tenantIDStr, streamIDStr string
		var totalViews int64
		var uniqueViewers, uniqueCountries, uniqueCities int32
		var egressBytes int64

		err := rows.Scan(&day, &tenantIDStr, &streamIDStr, &totalViews, &uniqueViewers, &uniqueCountries, &uniqueCities, &egressBytes)
		if err != nil {
			s.logger.WithError(err).Error("Failed to scan stream_analytics_daily row")
			continue
		}

		records = append(records, &periscopepb.StreamAnalyticsDaily{
			Id:              fmt.Sprintf("%s_%s", day.Format("2006-01-02"), streamIDStr),
			Day:             timestamppb.New(day),
			TenantId:        tenantIDStr,
			StreamId:        streamIDStr,
			TotalViews:      totalViews,
			UniqueViewers:   uniqueViewers,
			UniqueCountries: uniqueCountries,
			UniqueCities:    uniqueCities,
			EgressBytes:     egressBytes,
		})
	}

	resultsLen := len(records)
	if resultsLen > params.Limit {
		records = records[:params.Limit]
	}

	if params.Direction == pagination.Backward {
		slices.Reverse(records)
	}

	total := count.Total()

	var startCursor, endCursor string
	if len(records) > 0 {
		startCursor = pagination.EncodeCursor(records[0].Day.AsTime(), records[0].StreamId)
		endCursor = pagination.EncodeCursor(records[len(records)-1].Day.AsTime(), records[len(records)-1].StreamId)
	}

	return &periscopepb.GetStreamAnalyticsDailyResponse{
		Pagination: buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
		Records:    records,
	}, nil
}

// GetAPIUsage returns API usage records and/or daily summaries
func (s *PeriscopeServer) GetAPIUsage(ctx context.Context, req *periscopepb.GetAPIUsageRequest) (*periscopepb.GetAPIUsageResponse, error) {
	tenantID, err := requireTenantID(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params, err := getCursorPagination(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	authType := req.GetAuthType()
	operationType := req.GetOperationType()
	operationName := req.GetOperationName()
	summaryOnly := req.GetSummaryOnly()

	response := &periscopepb.GetAPIUsageResponse{}

	// Get daily summaries (aggregated by auth_type)
	if operationName == "" {
		summaryQuery := `
			SELECT toDate(window_start) AS day, tenant_id, auth_type,
			       sum(requests) AS total_requests,
			       sum(errors) AS total_errors,
			       sum(duration_ms) AS total_duration_ms,
			       sum(complexity) AS total_complexity,
			       uniqCombinedMerge(unique_users_state)  AS unique_users,
			       uniqCombinedMerge(unique_tokens_state) AS unique_tokens
			FROM api_usage_5m_v
			WHERE tenant_id = ? AND window_start >= ? AND window_start < ?
		`
		summaryArgs := []any{tenantID, startTime, endTime}
		if authType != "" {
			summaryQuery += " AND auth_type = ?"
			summaryArgs = append(summaryArgs, authType)
		}
		if operationType != "" {
			summaryQuery += " AND operation_type = ?"
			summaryArgs = append(summaryArgs, operationType)
		}
		summaryQuery += " GROUP BY day, tenant_id, auth_type ORDER BY day DESC"

		summaryRows, summaryErr := periscopequerydb.Query(ctx, s.clickhouse, summaryQuery, summaryArgs...)
		if summaryErr != nil {
			s.logger.WithError(summaryErr).Error("Failed to query api_usage_5m_v daily summary")
		} else {
			defer func() { _ = summaryRows.Close() }()
			for summaryRows.Next() {
				var day time.Time
				var tenantIDStr, authTypeStr string
				var totalRequests, totalErrors, totalDurationMs, totalComplexity, uniqueUsers, uniqueTokens uint64

				scanErr := summaryRows.Scan(&day, &tenantIDStr, &authTypeStr,
					&totalRequests, &totalErrors, &totalDurationMs, &totalComplexity,
					&uniqueUsers, &uniqueTokens)
				if scanErr != nil {
					s.logger.WithError(scanErr).Error("Failed to scan api_usage_5m_v daily summary row")
					continue
				}

				avgDuration := float64(0)
				if totalRequests > 0 {
					avgDuration = float64(totalDurationMs) / float64(totalRequests)
				}

				response.Summaries = append(response.Summaries, &periscopepb.APIUsageSummary{
					Date:            timestamppb.New(day),
					TenantId:        tenantIDStr,
					AuthType:        authTypeStr,
					TotalRequests:   totalRequests,
					TotalErrors:     totalErrors,
					AvgDurationMs:   avgDuration,
					TotalComplexity: totalComplexity,
					UniqueUsers:     uniqueUsers,
					UniqueTokens:    uniqueTokens,
				})
			}
		}
	}

	operationSummaryQuery := `
		SELECT operation_type,
		       sum(requests) AS total_requests,
		       sum(errors) AS total_errors,
		       sum(duration_ms) AS total_duration_ms,
		       sum(complexity) AS total_complexity,
	       uniqCombined(ifNull(operation_name, '')) AS unique_operations
		FROM api_usage_5m_v
		WHERE tenant_id = ? AND window_start >= ? AND window_start < ?
	`
	operationSummaryArgs := []any{tenantID, startTime, endTime}
	if authType != "" {
		operationSummaryQuery += " AND auth_type = ?"
		operationSummaryArgs = append(operationSummaryArgs, authType)
	}
	if operationType != "" {
		operationSummaryQuery += " AND operation_type = ?"
		operationSummaryArgs = append(operationSummaryArgs, operationType)
	}
	if operationName != "" {
		operationSummaryQuery += " AND ifNull(operation_name, '') = ?"
		operationSummaryArgs = append(operationSummaryArgs, operationName)
	}
	operationSummaryQuery += " GROUP BY operation_type ORDER BY total_requests DESC"

	operationRows, err := periscopequerydb.Query(ctx, s.clickhouse, operationSummaryQuery, operationSummaryArgs...)
	if err != nil {
		s.logger.WithError(err).Error("Failed to query api_usage_5m_v operation summaries")
	} else {
		defer func() { _ = operationRows.Close() }()
		for operationRows.Next() {
			var opTypeStr string
			var totalRequests, totalErrors, totalDurationMs, totalComplexity, uniqueOperations uint64

			if scanErr := operationRows.Scan(&opTypeStr, &totalRequests, &totalErrors, &totalDurationMs, &totalComplexity, &uniqueOperations); scanErr != nil {
				s.logger.WithError(scanErr).Error("Failed to scan api_usage_5m_v operation summary row")
				continue
			}

			avgDuration := float64(0)
			if totalRequests > 0 {
				avgDuration = float64(totalDurationMs) / float64(totalRequests)
			}

			response.OperationSummaries = append(response.OperationSummaries, &periscopepb.APIUsageOperationSummary{
				OperationType:    opTypeStr,
				TotalRequests:    totalRequests,
				TotalErrors:      totalErrors,
				UniqueOperations: uniqueOperations,
				AvgDurationMs:    avgDuration,
				TotalComplexity:  totalComplexity,
			})
		}
	}

	if summaryOnly {
		return response, nil
	}

	// Build count query for 5-minute records.
	countQuery := `SELECT count() FROM (
		SELECT window_start, auth_type, operation_type, operation_name
		FROM api_usage_5m_v
		WHERE tenant_id = ? AND window_start >= ? AND window_start < ?`
	countArgs := []any{tenantID, startTime, endTime}
	if authType != "" {
		countQuery += " AND auth_type = ?"
		countArgs = append(countArgs, authType)
	}
	if operationType != "" {
		countQuery += " AND operation_type = ?"
		countArgs = append(countArgs, operationType)
	}
	if operationName != "" {
		countQuery += " AND ifNull(operation_name, '') = ?"
		countArgs = append(countArgs, operationName)
	}
	countQuery += " GROUP BY window_start, auth_type, operation_type, operation_name)"
	count := s.countAsync(ctx, countQuery, countArgs...)
	defer count.Close()

	// Query 5-minute records — requests/errors/duration_ms/complexity are
	// scalar; uniques are AggregateFunction(uniqCombined, …) states.
	query := `
		SELECT window_start AS hour, tenant_id, auth_type, operation_type, operation_name,
		       sum(requests) AS total_requests,
		       sum(errors) AS total_errors,
		       sum(duration_ms) AS total_duration_ms,
		       sum(complexity) AS total_complexity,
		       uniqCombinedMerge(unique_users_state)  AS unique_users,
		       uniqCombinedMerge(unique_tokens_state) AS unique_tokens
		FROM api_usage_5m_v
		WHERE tenant_id = ? AND window_start >= ? AND window_start < ?
	`
	args := []any{tenantID, startTime, endTime}

	if authType != "" {
		query += " AND auth_type = ?"
		args = append(args, authType)
	}
	if operationType != "" {
		query += " AND operation_type = ?"
		args = append(args, operationType)
	}
	if operationName != "" {
		query += " AND ifNull(operation_name, '') = ?"
		args = append(args, operationName)
	}

	if params.Cursor != nil {
		parts := strings.SplitN(params.Cursor.ID, "|", 3)
		if len(parts) != 3 {
			return nil, status.Errorf(codes.InvalidArgument, "invalid cursor tuple: expected 3 parts, got %d", len(parts))
		}
		if params.Direction == pagination.Backward {
			query += " AND (window_start, auth_type, operation_type, ifNull(operation_name, '')) > (?, ?, ?, ?)"
		} else {
			query += " AND (window_start, auth_type, operation_type, ifNull(operation_name, '')) < (?, ?, ?, ?)"
		}
		args = append(args, params.Cursor.Timestamp, parts[0], parts[1], parts[2])
	}

	query += " GROUP BY hour, tenant_id, auth_type, operation_type, operation_name"

	if params.Direction == pagination.Backward {
		query += " ORDER BY hour ASC, auth_type ASC, operation_type ASC, ifNull(operation_name, '') ASC"
	} else {
		query += " ORDER BY hour DESC, auth_type DESC, operation_type DESC, ifNull(operation_name, '') DESC"
	}
	query += fmt.Sprintf(" LIMIT %d", params.Limit+1)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, args...)
	if err != nil {
		return nil, wrapClickhouseError(err, "database error")
	}
	defer func() { _ = rows.Close() }()

	var records []*periscopepb.APIUsageRecord
	for rows.Next() {
		var hour time.Time
		var tenantIDStr, authTypeStr, operationTypeStr string
		var operationName *string
		var totalRequests, totalErrors, totalDurationMs, totalComplexity, uniqueUsers, uniqueTokens uint64

		err := rows.Scan(&hour, &tenantIDStr, &authTypeStr, &operationTypeStr, &operationName,
			&totalRequests, &totalErrors, &totalDurationMs, &totalComplexity,
			&uniqueUsers, &uniqueTokens)
		if err != nil {
			s.logger.WithError(err).Error("Failed to scan api_usage_5m_v row")
			continue
		}

		opName := ""
		if operationName != nil {
			opName = *operationName
		}

		// Composite ID for cursor pagination (timestamp handled separately).
		id := fmt.Sprintf("%s|%s|%s", authTypeStr, operationTypeStr, opName)

		records = append(records, &periscopepb.APIUsageRecord{
			Id:              id,
			Timestamp:       timestamppb.New(hour),
			TenantId:        tenantIDStr,
			AuthType:        authTypeStr,
			OperationType:   operationTypeStr,
			OperationName:   opName,
			RequestCount:    totalRequests,
			ErrorCount:      totalErrors,
			TotalDurationMs: totalDurationMs,
			TotalComplexity: totalComplexity,
			UniqueUsers:     uniqueUsers,
			UniqueTokens:    uniqueTokens,
		})
	}

	// Handle pagination
	total := count.Total()
	resultsLen := len(records)
	if resultsLen > params.Limit {
		records = records[:params.Limit]
	}
	if params.Direction == pagination.Backward {
		slices.Reverse(records)
	}

	var startCursor, endCursor string
	if len(records) > 0 {
		startCursor = pagination.EncodeCursor(records[0].Timestamp.AsTime(), records[0].Id)
		endCursor = pagination.EncodeCursor(records[len(records)-1].Timestamp.AsTime(), records[len(records)-1].Id)
	}

	response.Pagination = buildCursorResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor)
	response.Records = records

	return response, nil
}

// GRPCServerConfig contains configuration for creating a Periscope gRPC server.
// Analytics queries use ClickHouse; ReplayDB durably consumes delegated API-token
// assertions before they reach a query handler.
type GRPCServerConfig struct {
	ClickHouse           database.ClickHouseConn
	ReplayDB             *sql.DB
	ClusterOwnership     ClusterOwnership
	ConfirmErasure       erasureserver.Confirm
	Logger               logging.Logger
	ServiceToken         string
	ServiceTokenAccepted string
	JWTSecret            []byte
	ValidateSession      func(context.Context, string) error
	Metrics              *metrics.Metrics
	CertFile             string
	KeyFile              string
	AllowInsecure        bool
}

func periscopeAuthConfig(cfg GRPCServerConfig) middleware.GRPCAuthConfig {
	return middleware.GRPCAuthConfig{
		ServiceToken:             cfg.ServiceToken,
		ServiceTokenAccepted:     cfg.ServiceTokenAccepted,
		JWTSecret:                cfg.JWTSecret,
		ValidateSession:          cfg.ValidateSession,
		RequireSessionValidation: true,
		DelegatedJWTAudience:     "periscope",
		MetadataPolicy:           middleware.MetadataPolicyDeny,
		Logger:                   cfg.Logger,
		SkipMethods: []string{
			"/grpc.health.v1.Health/Check",
			"/grpc.health.v1.Health/Watch",
		},
	}
}

func periscopeUnaryInterceptors(cfg GRPCServerConfig) []grpc.UnaryServerInterceptor {
	// GRPCMetricsInterceptor sits outermost so Unauthenticated /
	// PermissionDenied rejections from the auth interceptor still show up in
	// periscope_query_grpc_requests_total.
	return []grpc.UnaryServerInterceptor{
		middleware.GRPCMetricsInterceptor(cfg.Metrics.GRPCRequests, cfg.Metrics.GRPCDuration),
		unaryInterceptor(cfg.Logger),
		middleware.GRPCAuthInterceptor(periscopeAuthConfig(cfg)),
		middleware.RequestTenantInterceptor(),
		apiTokenAuthorizationInterceptor(),
		middleware.DelegatedJWTReplayInterceptor(cfg.ReplayDB, "periscope"),
	}
}

// NewGRPCServer creates the Periscope gRPC server. It waits up to two minutes
// for the TLS files, returning early when ctx is cancelled, and returns TLS
// errors instead of exiting, so server.Run owns the shutdown.
func NewGRPCServer(ctx context.Context, cfg GRPCServerConfig) (*grpc.Server, error) {
	opts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(periscopeUnaryInterceptors(cfg)...),
		grpc.ChainStreamInterceptor(
			middleware.GRPCStreamAuthInterceptor(periscopeAuthConfig(cfg)),
			middleware.DelegatedJWTStreamReplayInterceptor(cfg.ReplayDB, "periscope"),
		),
	}
	tlsCfg := grpcutil.ServerTLSConfig{
		CertFile:      cfg.CertFile,
		KeyFile:       cfg.KeyFile,
		AllowInsecure: cfg.AllowInsecure,
	}
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := grpcutil.WaitForServerTLSFiles(waitCtx, tlsCfg, cfg.Logger); err != nil {
		return nil, fmt.Errorf("wait for Periscope gRPC TLS files: %w", err)
	}
	tlsOpt, err := grpcutil.ServerTLS(tlsCfg, cfg.Logger)
	if err != nil {
		return nil, fmt.Errorf("configure Periscope gRPC TLS: %w", err)
	}
	if tlsOpt != nil {
		opts = append(opts, tlsOpt)
	}

	server := grpcutil.NewServer(opts...)
	periscopeServer := &PeriscopeServer{
		clickhouse:       cfg.ClickHouse,
		postgres:         cfg.ReplayDB,
		clusterOwnership: cfg.ClusterOwnership,
		confirmErasure:   cfg.ConfirmErasure,
		logger:           cfg.Logger,
		metrics:          cfg.Metrics,
	}

	registerPeriscopeServices(server, periscopeServer)

	// Register gRPC health checking service
	hs := health.NewServer()
	fwserver.RegisterHealthServer(server, hs)
	reflection.Register(server)

	return server, nil
}

func registerPeriscopeServices(server grpc.ServiceRegistrar, periscopeServer *PeriscopeServer) {
	periscopepb.RegisterStreamAnalyticsServiceServer(server, periscopeServer)
	periscopepb.RegisterViewerAnalyticsServiceServer(server, periscopeServer)
	periscopepb.RegisterTrackAnalyticsServiceServer(server, periscopeServer)
	periscopepb.RegisterConnectionAnalyticsServiceServer(server, periscopeServer)
	periscopepb.RegisterNodeAnalyticsServiceServer(server, periscopeServer)
	periscopepb.RegisterRoutingAnalyticsServiceServer(server, periscopeServer)
	periscopepb.RegisterFederationAnalyticsServiceServer(server, periscopeServer)
	periscopepb.RegisterPlatformAnalyticsServiceServer(server, periscopeServer)
	periscopepb.RegisterClipAnalyticsServiceServer(server, periscopeServer)
	periscopepb.RegisterAggregatedAnalyticsServiceServer(server, periscopeServer)
	periscopepb.RegisterOrchestratorAnalyticsServiceServer(server, periscopeServer)
	periscopepb.RegisterNetworkObservationServiceServer(server, periscopeServer)
	erasurepb.RegisterTenantErasureServiceServer(server, periscopeServer.tenantErasure())
}

func (s *PeriscopeServer) tenantErasure() *erasureserver.Server {
	return &erasureserver.Server{Confirm: s.confirmErasure, Stores: []erasureserver.Store{
		{Database: "periscope", Conn: s.postgres},
		{Database: erasure.ClickHouseDatabase, Conn: s.clickhouse},
	}}
}

// unaryInterceptor logs gRPC requests
func unaryInterceptor(logger logging.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		grpcutil.LogCall(ctx, logger, info.FullMethod, start, err)
		return resp, grpcutil.SanitizeError(err)
	}
}

// GetNetworkUsage returns network-wide usage totals grouped by period.
func (s *PeriscopeServer) GetNetworkUsage(ctx context.Context, req *periscopepb.GetNetworkUsageRequest) (*periscopepb.GetNetworkUsageResponse, error) {
	if err := requirePlatformReader(ctx); err != nil {
		return nil, err
	}
	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	periodExpr := "toStartOfDay(window_start)"
	switch req.GetGroupBy() {
	case periscopepb.NetworkUsageGroupBy_NETWORK_USAGE_GROUP_BY_WEEK:
		periodExpr = "toStartOfWeek(window_start)"
	case periscopepb.NetworkUsageGroupBy_NETWORK_USAGE_GROUP_BY_MONTH:
		periodExpr = "toStartOfMonth(window_start)"
	case periscopepb.NetworkUsageGroupBy_NETWORK_USAGE_GROUP_BY_DAY, periscopepb.NetworkUsageGroupBy_NETWORK_USAGE_GROUP_BY_UNSPECIFIED:
		periodExpr = "toStartOfDay(window_start)"
	}

	query := fmt.Sprintf(`
		WITH viewer AS (
			SELECT
				%s AS period_start,
				sum(seconds_observed) / 3600.0 AS viewer_hours,
				uniqExact(node_id, session_id) AS total_sessions,
				uniqExact(node_id, session_id) AS unique_viewers
			FROM viewer_usage_5m_v
			WHERE window_start >= ? AND window_start < ?
			GROUP BY period_start
		),
		delivery AS (
			SELECT
				%s AS period_start,
				sum(down_bytes_observed) / 1073741824.0 AS egress_gb
			FROM delivery_usage_5m_v
			WHERE window_start >= ? AND window_start < ?
			GROUP BY period_start
		),
		processing AS (
			SELECT
				%s AS period_start,
				sumIf(media_seconds, process_type = 'Livepeer') AS livepeer_seconds,
				sumIf(media_seconds, process_type = 'AV')       AS native_av_seconds
			FROM processing_5m_v
			WHERE window_start >= ? AND window_start < ?
			GROUP BY period_start
		),
		api_usage AS (
			SELECT
				%s AS period_start,
				sum(requests) AS total_requests,
				sum(errors) AS total_errors
			FROM api_usage_5m_v
			WHERE window_start >= ? AND window_start < ?
			GROUP BY period_start
		),
		periods AS (
			SELECT period_start FROM viewer
			UNION DISTINCT SELECT period_start FROM delivery
			UNION DISTINCT SELECT period_start FROM processing
			UNION DISTINCT SELECT period_start FROM api_usage
		)
		SELECT
			periods.period_start,
			ifNull(viewer.viewer_hours, 0),
			ifNull(delivery.egress_gb, 0),
			ifNull(viewer.total_sessions, 0),
			ifNull(viewer.unique_viewers, 0),
			coalesce(processing.livepeer_seconds, 0) AS livepeer_seconds,
			coalesce(processing.native_av_seconds, 0) AS native_av_seconds,
			coalesce(api_usage.total_requests, 0) AS total_requests,
			coalesce(api_usage.total_errors, 0) AS total_errors
		FROM periods
		LEFT JOIN delivery USING period_start
		LEFT JOIN viewer USING period_start
		LEFT JOIN processing USING period_start
		LEFT JOIN api_usage USING period_start
		ORDER BY periods.period_start
	`, periodExpr, periodExpr, periodExpr, periodExpr)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, startTime, endTime, startTime, endTime, startTime, endTime, startTime, endTime)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to query network usage: %v", err)
	}
	defer func() { _ = rows.Close() }()

	resp := &periscopepb.GetNetworkUsageResponse{}
	for rows.Next() {
		var period time.Time
		var viewerHours, egressGb, livepeerSeconds, nativeAvSeconds float64
		var totalSessions, uniqueViewers, totalRequests, totalErrors uint64
		if err := rows.Scan(&period, &viewerHours, &egressGb, &totalSessions, &uniqueViewers, &livepeerSeconds, &nativeAvSeconds, &totalRequests, &totalErrors); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to scan network usage row: %v", err)
		}
		resp.Records = append(resp.Records, &periscopepb.NetworkUsageRecord{
			PeriodStart:      timestamppb.New(period),
			ViewerHours:      viewerHours,
			EgressGb:         egressGb,
			TotalSessions:    totalSessions,
			UniqueViewers:    uniqueViewers,
			LivepeerSeconds:  livepeerSeconds,
			NativeAvSeconds:  nativeAvSeconds,
			TotalApiRequests: totalRequests,
			TotalApiErrors:   totalErrors,
		})
	}

	if err := rows.Err(); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to iterate network usage rows: %v", err)
	}

	return resp, nil
}

// GetAcquisitionFunnel returns signup counts grouped by channel/method/UTM/referral.
func (s *PeriscopeServer) GetAcquisitionFunnel(ctx context.Context, req *periscopepb.GetAcquisitionFunnelRequest) (*periscopepb.GetAcquisitionFunnelResponse, error) {
	if err := requirePlatformReader(ctx); err != nil {
		return nil, err
	}
	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	query := `
		SELECT
			signup_channel,
			signup_method,
			utm_source,
			utm_medium,
			utm_campaign,
			referral_code,
			is_agent,
			countDistinct(tenant_id) AS tenant_count
		FROM tenant_acquisition_events
		WHERE timestamp BETWEEN ? AND ?
		GROUP BY signup_channel, signup_method, utm_source, utm_medium, utm_campaign, referral_code, is_agent
		ORDER BY tenant_count DESC
	`

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, startTime, endTime)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to query acquisition funnel: %v", err)
	}
	defer func() { _ = rows.Close() }()

	resp := &periscopepb.GetAcquisitionFunnelResponse{}
	for rows.Next() {
		var signupChannel, signupMethod string
		var utmSource, utmMedium, utmCampaign, referralCode sql.NullString
		var isAgent uint8
		var tenantCount uint64
		if err := rows.Scan(&signupChannel, &signupMethod, &utmSource, &utmMedium, &utmCampaign, &referralCode, &isAgent, &tenantCount); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to scan acquisition funnel row: %v", err)
		}
		entry := &periscopepb.AcquisitionFunnelEntry{
			SignupChannel: signupChannel,
			SignupMethod:  signupMethod,
			UtmSource:     utmSource.String,
			UtmMedium:     utmMedium.String,
			UtmCampaign:   utmCampaign.String,
			ReferralCode:  referralCode.String,
			IsAgent:       isAgent == 1,
			TenantCount:   tenantCount,
		}
		resp.Entries = append(resp.Entries, entry)
	}

	if err := rows.Err(); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to iterate acquisition funnel rows: %v", err)
	}

	return resp, nil
}

// GetAcquisitionCohortUsage returns usage totals grouped by acquisition cohorts.
func (s *PeriscopeServer) GetAcquisitionCohortUsage(ctx context.Context, req *periscopepb.GetAcquisitionCohortUsageRequest) (*periscopepb.GetAcquisitionCohortUsageResponse, error) {
	if err := requirePlatformReader(ctx); err != nil {
		return nil, err
	}
	startTime, endTime, err := validateTimeRangeProto(req.GetTimeRange())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid time range: %v", err)
	}

	params := []any{startTime, endTime, startTime, endTime, startTime, endTime}
	filters := ""
	if req.SignupChannel != nil && *req.SignupChannel != "" {
		filters += " AND cohort.signup_channel = ?"
		params = append(params, *req.SignupChannel)
	}
	if req.CohortMonth != nil {
		cohortMonth := req.CohortMonth.AsTime()
		filters += " AND cohort.cohort_month = ?"
		params = append(params, cohortMonth)
	}

	query := fmt.Sprintf(`
		WITH cohort AS (
			SELECT
				tenant_id,
				toStartOfMonth(min(timestamp)) AS cohort_month,
				any(signup_channel) AS signup_channel
			FROM tenant_acquisition_events
			GROUP BY tenant_id
		),
		viewer AS (
			SELECT
				tenant_id,
				toDate(window_start) AS day,
				sum(seconds_observed) / 3600.0 AS viewer_hours
			FROM viewer_usage_5m_v
			WHERE window_start >= ? AND window_start < ?
			GROUP BY tenant_id, day
		),
		delivery AS (
			SELECT
				tenant_id,
				toDate(window_start) AS day,
				sum(down_bytes_observed) / 1073741824.0 AS egress_gb
			FROM delivery_usage_5m_v
			WHERE window_start >= ? AND window_start < ?
			GROUP BY tenant_id, day
		),
		processing AS (
			SELECT
				tenant_id,
				toDate(window_start) AS day,
				sum(media_seconds) AS media_seconds
			FROM processing_5m_v
			WHERE window_start >= ? AND window_start < ?
			GROUP BY tenant_id, day
		),
		usage_keys AS (
			SELECT tenant_id, day FROM viewer
			UNION DISTINCT SELECT tenant_id, day FROM delivery
			UNION DISTINCT SELECT tenant_id, day FROM processing
		)
		SELECT
			usage_keys.day AS day,
			cohort.signup_channel,
			cohort.cohort_month,
			sum(ifNull(viewer.viewer_hours, 0)) AS viewer_hours,
			sum(ifNull(delivery.egress_gb, 0)) AS egress_gb,
			sum(ifNull(processing.media_seconds, 0)) AS media_seconds
		FROM usage_keys
		INNER JOIN cohort ON cohort.tenant_id = usage_keys.tenant_id
		LEFT JOIN delivery ON delivery.tenant_id = usage_keys.tenant_id AND delivery.day = usage_keys.day
		LEFT JOIN viewer ON viewer.tenant_id = usage_keys.tenant_id AND viewer.day = usage_keys.day
		LEFT JOIN processing ON processing.tenant_id = usage_keys.tenant_id AND processing.day = usage_keys.day
		WHERE 1 = 1%s
		GROUP BY day, cohort.signup_channel, cohort.cohort_month
		ORDER BY day, cohort.signup_channel, cohort.cohort_month
	`, filters)

	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, params...)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to query acquisition cohort usage: %v", err)
	}
	defer func() { _ = rows.Close() }()

	resp := &periscopepb.GetAcquisitionCohortUsageResponse{}
	for rows.Next() {
		var day time.Time
		var signupChannel string
		var cohortMonth time.Time
		var viewerHours, egressGb, mediaSeconds float64
		if err := rows.Scan(&day, &signupChannel, &cohortMonth, &viewerHours, &egressGb, &mediaSeconds); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to scan acquisition cohort usage row: %v", err)
		}
		resp.Records = append(resp.Records, &periscopepb.AcquisitionCohortUsageRecord{
			Day:           timestamppb.New(day),
			SignupChannel: signupChannel,
			CohortMonth:   timestamppb.New(cohortMonth),
			ViewerHours:   viewerHours,
			EgressGb:      egressGb,
			MediaSeconds:  mediaSeconds,
		})
	}

	if err := rows.Err(); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to iterate acquisition cohort usage rows: %v", err)
	}

	return resp, nil
}
