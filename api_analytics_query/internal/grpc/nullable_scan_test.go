package grpc

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pagination"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func nullableScanTimeRange() (time.Time, *commonpb.TimeRange) {
	start := time.Date(2026, 9, 29, 5, 0, 0, 0, time.UTC)
	return start, &commonpb.TimeRange{Start: timestamppb.New(start), End: timestamppb.New(start.Add(time.Hour))}
}

func TestStreamHealthMetricsReturnsSamplesWithUnmeasuredFields(t *testing.T) {
	db, server, mock := newLiveUsageSummaryServer(t)
	t.Cleanup(func() { _ = db.Close() })
	start, timeRange := nullableScanTimeRange()
	columns := []string{
		"timestamp", "tenant_id", "stream_id", "node_id",
		"bitrate", "fps", "gop_size", "frame_ms_max", "frame_ms_min", "frames_max", "frames_min", "keyframe_ms_max", "keyframe_ms_min", "frame_jitter_ms", "width", "height",
		"buffer_size", "buffer_health", "buffer_state",
		"codec", "quality_tier", "track_metadata",
		"has_issues", "issues_description", "track_count",
		"audio_channels", "audio_sample_rate", "audio_codec", "audio_bitrate",
	}
	// The first sample precedes the second keyframe (no GOP); the second is
	// an audio-only stream with no video measurements at all.
	mock.ExpectQuery(`(?s)FROM stream_health_samples`).
		WillReturnRows(sqlmock.NewRows(columns).
			AddRow(start, "tenant-1", "stream-1", "edge-1",
				uint32(3500000), float32(30), nil, nil, nil, nil, nil, nil, nil, float32(12), uint16(1920), uint16(1080),
				uint32(4000), float32(1), "FULL",
				"H264", "1080p", "{}",
				uint8(0), nil, uint16(2),
				uint8(2), uint32(48000), "AAC", uint32(128000)).
			AddRow(start.Add(10*time.Second), "tenant-1", "stream-1", "edge-1",
				nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
				nil, nil, "",
				nil, nil, "{}",
				uint8(0), nil, uint16(1),
				uint8(2), uint32(48000), "AAC", uint32(128000)))
	mock.ExpectQuery(`(?s)SELECT count\(\*\) FROM stream_health_samples`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int32(2)))

	streamID := "stream-1"
	resp, err := server.GetStreamHealthMetrics(context.Background(), &periscopepb.GetStreamHealthMetricsRequest{
		TenantId: "tenant-1", StreamId: &streamID, TimeRange: timeRange,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Metrics) != 2 {
		t.Fatalf("returned %d of 2 samples", len(resp.Metrics))
	}
	if got := resp.Metrics[0]; got.Bitrate != 3500000 || got.Width != 1920 || got.GopSize != 0 || got.Codec != "H264" {
		t.Fatalf("measured sample = %+v", got)
	}
	if got := resp.Metrics[1]; got.Bitrate != 0 || got.Width != 0 || got.Codec != "" || got.GetPrimaryAudioCodec() != "AAC" {
		t.Fatalf("audio-only sample = %+v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestStreamEventsReturnsStreamEndWithoutStatus(t *testing.T) {
	db, server, mock := newLiveUsageSummaryServer(t)
	t.Cleanup(func() { _ = db.Close() })
	start, timeRange := nullableScanTimeRange()
	columns := []string{
		"event_id", "timestamp", "event_type", "status", "node_id", "event_data", "stream_id",
		"buffer_state", "has_issues", "track_count", "quality_tier",
		"primary_width", "primary_height", "primary_fps", "primary_codec", "primary_bitrate",
		"downloaded_bytes", "uploaded_bytes", "total_viewers", "total_inputs", "total_outputs", "viewer_seconds",
		"request_url", "protocol", "latitude", "longitude", "location", "country_code", "city",
		"source_region", "cluster_id", "stream_origin_region", "stream_origin_cluster_id", "schema_version",
	}
	row := func(eventID, eventType string, status driver.Value, at time.Time) []driver.Value {
		return []driver.Value{
			eventID, at, eventType, status, "edge-1", "", "stream-1",
			nil, nil, nil, nil,
			nil, nil, nil, nil, nil,
			nil, nil, nil, nil, nil, nil,
			nil, nil, nil, nil, nil, nil, nil,
			"eu", "cluster-eu", "eu", "cluster-eu", uint8(1),
		}
	}
	mock.ExpectQuery(`(?s)FROM periscope\.stream_event_log.*recording_refused`).
		WillReturnRows(sqlmock.NewRows(columns).
			AddRow(row("event-1", "stream_start", "live", start)...).
			AddRow(row("event-2", "stream_end", nil, start.Add(time.Minute))...))
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(`(?s)SELECT count`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int32(2)))

	resp, err := server.GetStreamEvents(context.Background(), &periscopepb.GetStreamEventsRequest{
		TenantId: "tenant-1", StreamId: "stream-1", TimeRange: timeRange,
	})
	if err != nil {
		t.Fatal(err)
	}
	types := make([]string, 0, len(resp.Events))
	for _, event := range resp.Events {
		types = append(types, event.EventType)
	}
	if len(types) != 2 || types[1] != "stream_end" || resp.Events[1].Status != "" {
		t.Fatalf("events = %v", types)
	}
}

func TestRoutingEfficiencyReportsUnmeasuredAveragesAsZero(t *testing.T) {
	db, server, mock := newLiveUsageSummaryServer(t)
	t.Cleanup(func() { _ = db.Close() })
	_, timeRange := nullableScanTimeRange()
	// avg() over decisions that carry no distance or latency, or over an
	// empty window, is NULL in ClickHouse.
	mock.ExpectQuery(`(?s)avg\(routing_distance_km\).*FROM periscope\.routing_decisions`).
		WillReturnRows(sqlmock.NewRows([]string{"total", "successes", "avg_dist", "avg_lat"}).
			AddRow(int64(2), int64(1), nil, nil))
	mock.ExpectQuery(`(?s)SELECT client_country, count\(\) AS cnt`).
		WillReturnRows(sqlmock.NewRows([]string{"client_country", "cnt"}).AddRow("NL", int64(2)))

	resp, err := server.GetRoutingEfficiency(context.Background(), &periscopepb.GetRoutingEfficiencyRequest{
		TenantId: "tenant-1", TimeRange: timeRange,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := resp.GetSummary()
	if got.GetTotalDecisions() != 2 || got.GetSuccessRate() != 0.5 || got.GetAvgRoutingDistance() != 0 ||
		got.GetAvgLatencyMs() != 0 || len(got.GetTopCountries()) != 1 {
		t.Fatalf("summary = %+v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A stream events page is clamped to streamEventsMaxPageSize rows and cut
// before its encoded events pass the response byte bound, with a cursor that
// resumes after the last returned event.
func TestStreamEventsBoundsPageRowsAndBytes(t *testing.T) {
	db, server, mock := newLiveUsageSummaryServer(t)
	t.Cleanup(func() { _ = db.Close() })
	start, timeRange := nullableScanTimeRange()
	columns := []string{
		"event_id", "timestamp", "event_type", "status", "node_id", "event_data", "stream_id",
		"buffer_state", "has_issues", "track_count", "quality_tier",
		"primary_width", "primary_height", "primary_fps", "primary_codec", "primary_bitrate",
		"downloaded_bytes", "uploaded_bytes", "total_viewers", "total_inputs", "total_outputs", "viewer_seconds",
		"request_url", "protocol", "latitude", "longitude", "location", "country_code", "city",
		"source_region", "cluster_id", "stream_origin_region", "stream_origin_cluster_id", "schema_version",
	}
	// A track list update with many tracks carries about 128 KB of event data.
	eventData := `{"tracks":"` + strings.Repeat("t", 128<<10) + `"}`
	rows := sqlmock.NewRows(columns)
	const stored = 60
	for i := range stored {
		rows.AddRow(
			fmt.Sprintf("event-%02d", i), start.Add(-time.Duration(i)*time.Second), "track_list_update", "live", "edge-1", eventData, "stream-1",
			nil, nil, nil, nil,
			nil, nil, nil, nil, nil,
			nil, nil, nil, nil, nil, nil,
			nil, nil, nil, nil, nil, nil, nil,
			"eu", "cluster-eu", "eu", "cluster-eu", uint8(1),
		)
	}
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(fmt.Sprintf(`(?s)FROM periscope\.stream_event_log.*LIMIT %d$`, streamEventsMaxPageSize+1)).WillReturnRows(rows)
	mock.ExpectQuery(`(?s)SELECT count`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int32(stored)))

	resp, err := server.GetStreamEvents(context.Background(), &periscopepb.GetStreamEventsRequest{
		TenantId: "tenant-1", StreamId: "stream-1", TimeRange: timeRange,
		Pagination: &commonpb.CursorPaginationRequest{First: 500},
	})
	if err != nil {
		t.Fatal(err)
	}
	if size := proto.Size(resp); size >= 4<<20 {
		t.Fatalf("response is %d bytes with %d events, over gRPC's 4 MiB receive limit", size, len(resp.Events))
	}
	if len(resp.Events) == 0 || len(resp.Events) >= stored || !resp.GetPagination().GetHasNextPage() {
		t.Fatalf("page has %d of %d events, hasNextPage=%v; want a partial page with more to follow",
			len(resp.Events), stored, resp.GetPagination().GetHasNextPage())
	}
	last := resp.Events[len(resp.Events)-1]
	if want := pagination.EncodeCursor(last.Timestamp.AsTime(), last.EventId); resp.GetPagination().GetEndCursor() != want {
		t.Fatalf("end cursor = %q, want the last returned event %q", resp.GetPagination().GetEndCursor(), want)
	}

	next := sqlmock.NewRows(columns)
	mock.ExpectQuery(`(?s)FROM periscope\.stream_event_log.*\(timestamp, event_id\) < \(\?, \?\)`).
		WithArgs("tenant-1", "stream-1", sqlmock.AnyArg(), sqlmock.AnyArg(), last.Timestamp.AsTime(), last.EventId).
		WillReturnRows(next)
	mock.ExpectQuery(`(?s)SELECT count`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int32(stored)))
	endCursor := resp.GetPagination().GetEndCursor()
	if _, err := server.GetStreamEvents(context.Background(), &periscopepb.GetStreamEventsRequest{
		TenantId: "tenant-1", StreamId: "stream-1", TimeRange: timeRange,
		Pagination: &commonpb.CursorPaginationRequest{First: 500, After: &endCursor},
	}); err != nil {
		t.Fatalf("next page: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
