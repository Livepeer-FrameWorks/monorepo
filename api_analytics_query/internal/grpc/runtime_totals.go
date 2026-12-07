package grpc

import (
	"context"
	"fmt"
	"sort"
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
	runtimeTotalsDefaultLimit = 500
	runtimeTotalsMaxLimit     = 5000
	// runtimeTotalsLookback is how far before a session's start its earlier
	// finals, ledger rows and start events are read: 24 hours for an edge
	// clock running ahead and one hour-long chunk by which a live row's
	// version can trail its window, the same bound the runtime rebuild uses.
	runtimeTotalsLookback = 25 * time.Hour
	// runtimeTotalsMaxStartEvents bounds the stream_start rows one diagnosis reads.
	runtimeTotalsMaxStartEvents = 100000
)

const (
	countedRuntimeExceedsSpan  = "runtime_exceeds_span"
	countedOverlapsSession     = "overlaps_session"
	countedSharesIngestSession = "shares_ingest_session"
)

// DiagnoseStreamRuntimeTotals shows, per stream session of one tenant with a
// final projected since the asked time, its starts and ends, the runtime
// stream_runtime_5m holds against the session's wall-clock span, and whether
// the session is counted more than once. It only reads.
func (s *PeriscopeServer) DiagnoseStreamRuntimeTotals(ctx context.Context, req *pb.DiagnoseStreamRuntimeTotalsRequest) (*pb.DiagnoseStreamRuntimeTotalsResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
			return nil, err
		}
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil || tenant == uuid.Nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a tenant UUID")
	}
	since := time.Now().Add(-24 * time.Hour)
	if req.GetSince() != nil {
		since = req.GetSince().AsTime()
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = runtimeTotalsDefaultLimit
	}
	if limit > runtimeTotalsMaxLimit {
		limit = runtimeTotalsMaxLimit
	}
	tenantID := tenant.String()
	resp := &pb.DiagnoseStreamRuntimeTotalsResponse{TenantId: tenantID, Since: timestamppb.New(since)}

	sessions, err := s.runtimeTotalsSessions(ctx, tenantID, since, limit+1)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read stream sessions: %v", err)
	}
	if len(sessions) > limit {
		sessions, resp.Truncated = sessions[:limit], true
	}
	if len(sessions) == 0 {
		return resp, nil
	}
	if detailErr := s.runtimeTotalsDetails(ctx, tenantID, sessions); detailErr != nil {
		return nil, status.Errorf(codes.Internal, "read stream session totals: %v", detailErr)
	}
	markCountedMoreThanOnce(sessions)
	for _, session := range sessions {
		resp.SpanSeconds += session.GetSpanSeconds()
		resp.RuntimeSeconds += session.GetRuntimeSeconds()
		if len(session.GetCountedMoreThanOnce()) > 0 {
			resp.SessionsCountedMoreThanOnce++
		}
	}
	resp.Sessions = sessions
	return resp, nil
}

// runtimeTotalsSessions reads the current final of every session key with a
// final projected since since, newest first.
func (s *PeriscopeServer) runtimeTotalsSessions(ctx context.Context, tenantID string, since time.Time, limit int) ([]*pb.StreamRuntimeSessionTotals, error) {
	rows, err := periscopequerydb.Query(ctx, s.clickhouse, `
		SELECT node_id, toString(stream_id), source_event_id,
			argMax(stream_name, projection_version_ms),
			argMax(cluster_id, projection_version_ms),
			argMax(ingest_session_id, projection_version_ms),
			argMax(closed_reason, projection_version_ms),
			argMax(source_started_at_ms, projection_version_ms),
			argMax(source_ended_at_ms, projection_version_ms),
			max(projection_version_ms) AS latest_ms
		FROM periscope.stream_sessions_final
		WHERE tenant_id = ? AND projection_version_ms >= ?
		GROUP BY node_id, stream_id, source_event_id
		ORDER BY latest_ms DESC, node_id, stream_id, source_event_id
		LIMIT ?`, tenantID, since.UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var sessions []*pb.StreamRuntimeSessionTotals
	for rows.Next() {
		session := &pb.StreamRuntimeSessionTotals{}
		var startedMS, endedMS, latestMS int64
		if scanErr := rows.Scan(&session.NodeId, &session.StreamId, &session.SessionKey, &session.StreamName, &session.ClusterId,
			&session.IngestSessionId, &session.ClosedReason, &startedMS, &endedMS, &latestMS); scanErr != nil {
			return nil, scanErr
		}
		session.StartedAt = timestamppb.New(time.UnixMilli(startedMS))
		session.EndedAt = timestamppb.New(time.UnixMilli(endedMS))
		session.SpanSeconds = max(endedMS-startedMS, 0) / 1000
		sessions = append(sessions, session)
	}
	return sessions, rows.Err()
}

// runtimeTotalsDetails fills in each session's ends, ledger runtime and
// starts, reading every source from runtimeTotalsLookback before the
// earliest session start.
func (s *PeriscopeServer) runtimeTotalsDetails(ctx context.Context, tenantID string, sessions []*pb.StreamRuntimeSessionTotals) error {
	type key struct{ node, stream, session string }
	type ledgerKey struct{ stream, session string }
	byKey := make(map[key]*pb.StreamRuntimeSessionTotals, len(sessions))
	streamSet, keySet := map[string]bool{}, map[string]bool{}
	from, until := sessions[0].GetStartedAt().AsTime(), sessions[0].GetEndedAt().AsTime()
	for _, session := range sessions {
		byKey[key{session.GetNodeId(), session.GetStreamId(), session.GetSessionKey()}] = session
		streamSet[session.GetStreamId()], keySet[session.GetSessionKey()] = true, true
		if at := session.GetStartedAt().AsTime(); at.Before(from) {
			from = at
		}
		if at := session.GetEndedAt().AsTime(); at.After(until) {
			until = at
		}
	}
	from = from.Add(-runtimeTotalsLookback)
	streams, streamArgs := inPlaceholders(streamSet)
	keys, keyArgs := inPlaceholders(keySet)

	args := append(append([]any{tenantID, from.UnixMilli()}, streamArgs...), keyArgs...)
	rows, err := periscopequerydb.Query(ctx, s.clickhouse, fmt.Sprintf(`
		SELECT node_id, toString(stream_id), source_event_id, toInt64(count())
		FROM periscope.stream_sessions_final
		WHERE tenant_id = ? AND projection_version_ms >= ?
		  AND stream_id IN (%s) AND source_event_id IN (%s)
		GROUP BY node_id, stream_id, source_event_id`, streams, keys), args...)
	if err != nil {
		return fmt.Errorf("ends: %w", err)
	}
	for rows.Next() {
		var k key
		var ends int64
		if scanErr := rows.Scan(&k.node, &k.stream, &k.session, &ends); scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("ends: %w", scanErr)
		}
		if session := byKey[k]; session != nil {
			session.Ends = ends
		}
	}
	if err = closeRows(rows); err != nil {
		return fmt.Errorf("ends: %w", err)
	}

	rows, err = periscopequerydb.Query(ctx, s.clickhouse, fmt.Sprintf(`
		SELECT toString(stream_id), source_event_id, toInt64(sum(active_seconds)), toInt64(countIf(active_seconds > 0))
		FROM (
			SELECT window_start, cluster_id, stream_id, source_event_id,
				argMax(active_seconds, projection_version_ms) AS active_seconds
			FROM periscope.stream_runtime_5m
			WHERE tenant_id = ? AND projection_version_ms >= ?
			  AND stream_id IN (%s) AND source_event_id IN (%s)
			GROUP BY window_start, cluster_id, stream_id, source_event_id
		)
		GROUP BY stream_id, source_event_id`, streams, keys), args...)
	if err != nil {
		return fmt.Errorf("runtime: %w", err)
	}
	runtime := map[ledgerKey][2]int64{}
	for rows.Next() {
		var k ledgerKey
		var seconds, windows int64
		if scanErr := rows.Scan(&k.stream, &k.session, &seconds, &windows); scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("runtime: %w", scanErr)
		}
		runtime[k] = [2]int64{seconds, windows}
	}
	if err = closeRows(rows); err != nil {
		return fmt.Errorf("runtime: %w", err)
	}
	// stream_runtime_5m is keyed by stream and session key, not node.
	for _, session := range sessions {
		totals := runtime[ledgerKey{session.GetStreamId(), session.GetSessionKey()}]
		session.RuntimeSeconds, session.RuntimeWindows = totals[0], totals[1]
	}

	startArgs := append(append([]any{tenantID}, streamArgs...), from.UTC(), until.UTC())
	rows, err = periscopequerydb.Query(ctx, s.clickhouse, fmt.Sprintf(`
		SELECT node_id, toString(stream_id), toInt64(toUnixTimestamp(timestamp))
		FROM periscope.stream_event_log
		WHERE tenant_id = ? AND stream_id IN (%s) AND event_type = 'stream_start'
		  AND timestamp >= ? AND timestamp <= ?
		LIMIT %d`, streams, runtimeTotalsMaxStartEvents), startArgs...)
	if err != nil {
		return fmt.Errorf("starts: %w", err)
	}
	type nodeStream struct{ node, stream string }
	startsAt := map[nodeStream][]int64{}
	for rows.Next() {
		var k nodeStream
		var at int64
		if scanErr := rows.Scan(&k.node, &k.stream, &at); scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("starts: %w", scanErr)
		}
		startsAt[k] = append(startsAt[k], at)
	}
	if err = closeRows(rows); err != nil {
		return fmt.Errorf("starts: %w", err)
	}
	// stream_event_log keeps whole seconds, so a start counts from the second
	// the session started in.
	for _, session := range sessions {
		first, last := session.GetStartedAt().AsTime().Unix(), session.GetEndedAt().AsTime().Unix()
		for _, at := range startsAt[nodeStream{session.GetNodeId(), session.GetStreamId()}] {
			if at >= first && at <= last {
				session.Starts++
			}
		}
	}
	return nil
}

// markCountedMoreThanOnce records why a session is counted more than once:
// its ledger holds more than its span (one second of rounding per window),
// another session of the stream on the same node overlaps its span, or
// another session key resolved to the same ingest session.
func markCountedMoreThanOnce(sessions []*pb.StreamRuntimeSessionTotals) {
	type nodeStream struct{ node, stream string }
	byNodeStream := map[nodeStream][]*pb.StreamRuntimeSessionTotals{}
	byIngest := map[string]map[string]bool{}
	for _, session := range sessions {
		k := nodeStream{session.GetNodeId(), session.GetStreamId()}
		byNodeStream[k] = append(byNodeStream[k], session)
		if id := session.GetIngestSessionId(); id != "" {
			if byIngest[id] == nil {
				byIngest[id] = map[string]bool{}
			}
			byIngest[id][session.GetNodeId()+"\x00"+session.GetStreamId()+"\x00"+session.GetSessionKey()] = true
		}
	}
	overlaps := map[*pb.StreamRuntimeSessionTotals]bool{}
	for _, group := range byNodeStream {
		sort.Slice(group, func(i, j int) bool {
			return group[i].GetStartedAt().AsTime().Before(group[j].GetStartedAt().AsTime())
		})
		for i := range group {
			for j := i + 1; j < len(group); j++ {
				if !group[j].GetStartedAt().AsTime().Before(group[i].GetEndedAt().AsTime()) {
					break
				}
				overlaps[group[i]], overlaps[group[j]] = true, true
			}
		}
	}
	for _, session := range sessions {
		var reasons []string
		if session.GetRuntimeSeconds() > session.GetSpanSeconds()+session.GetRuntimeWindows() {
			reasons = append(reasons, countedRuntimeExceedsSpan)
		}
		if overlaps[session] {
			reasons = append(reasons, countedOverlapsSession)
		}
		if id := session.GetIngestSessionId(); id != "" && len(byIngest[id]) > 1 {
			reasons = append(reasons, countedSharesIngestSession)
		}
		session.CountedMoreThanOnce = reasons
	}
}

// inPlaceholders returns "?, ?, ..." for the set's values, sorted, and the
// values as query arguments.
func inPlaceholders(set map[string]bool) (string, []any) {
	values := make([]string, 0, len(set))
	for value := range set {
		values = append(values, value)
	}
	sort.Strings(values)
	args := make([]any, len(values))
	for i, value := range values {
		args[i] = value
	}
	return strings.TrimSuffix(strings.Repeat("?, ", len(values)), ", "), args
}

func closeRows(rows *periscopequerydb.Rows) error {
	err := rows.Err()
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	return err
}
