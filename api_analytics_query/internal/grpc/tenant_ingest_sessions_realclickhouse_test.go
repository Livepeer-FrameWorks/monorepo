//go:build schema_verify

package grpc

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerch"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A start keeps the publisher host from the PUSH_REWRITE payload with its
// protocol and GeoIP; an end keeps its latest projection. Another tenant's
// rows and rows before since are not read.
func TestListTenantIngestSessions_RealClickHouse(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	db := dockerch.StartCurrent(t, root, "fw-tenant-ingest").SQL
	ctx := context.Background()
	const tenantID = "5eed0004-7a11-4e5e-8001-5eed00000001"
	const otherTenantID = "5eed0004-7a11-4e5e-8001-5eed00000009"
	const streamID = "5eed0004-7a11-4e5e-8001-5eed00000002"
	now := time.Now().UTC().Truncate(time.Second)

	start := func(tenant, eventID string, at time.Time, host string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO periscope.stream_event_log
			(event_id, timestamp, tenant_id, stream_id, internal_name, node_id, cluster_id, event_type, status, protocol, country_code, city, event_data)
			VALUES (?, ?, ?, ?, 'ing-stream', 'edge-ing', 'media-ing', 'stream_start', 'live', 'RTMP', 'NL', 'Amsterdam', ?)`,
			eventID, at, tenant, streamID, `{"push_url":"rtmp://edge/live/masked","hostname":"`+host+`","stream_name":"live+ing-stream"}`); err != nil {
			t.Fatalf("seed stream_start: %v", err)
		}
	}
	start(tenantID, "5eed0004-7a11-4e5e-8001-5eed0000000a", now.Add(-time.Hour), "203.0.113.7")
	start(tenantID, "5eed0004-7a11-4e5e-8001-5eed0000000b", now.Add(-30*time.Minute), "198.51.100.9")
	start(tenantID, "5eed0004-7a11-4e5e-8001-5eed0000000c", now.Add(-72*time.Hour), "192.0.2.1")
	start(otherTenantID, "5eed0004-7a11-4e5e-8001-5eed0000000d", now.Add(-time.Hour), "192.0.2.2")

	final := func(tenant, key string, ended time.Time, version int64, reason string, down int64) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO periscope.stream_sessions_final
			(tenant_id, node_id, stream_id, source_event_id, cluster_id, stream_name, downloaded_bytes, uploaded_bytes,
			 source_started_at_ms, source_ended_at_ms, edge_received_at_ms, projection_version_ms, closed_reason, payload_raw, ingest_id)
			VALUES (?, 'edge-ing', ?, ?, 'media-ing', 'ing-stream', ?, 7, ?, ?, ?, ?, ?, '{}', generateUUIDv4())`,
			tenant, streamID, key, down, ended.Add(-10*time.Minute).UnixMilli(), ended.UnixMilli(), ended.UnixMilli(), version, reason); err != nil {
			t.Fatalf("seed final %s: %v", key, err)
		}
	}
	ended := now.Add(-20 * time.Minute)
	final(tenantID, "end-a", ended, ended.UnixMilli(), "provisional", 100)
	final(tenantID, "end-a", ended, ended.Add(time.Minute).UnixMilli(), "final", 4096)
	final(tenantID, "end-old", now.Add(-72*time.Hour), now.Add(-72*time.Hour).UnixMilli(), "final", 1)
	final(otherTenantID, "end-other", ended, ended.UnixMilli(), "final", 1)

	server := NewPeriscopeServer(db, logging.NewLogger())
	serviceCtx := context.WithValue(ctx, ctxkeys.KeyAuthType, "service")
	resp, err := server.ListTenantIngestSessions(serviceCtx, &periscopepb.ListTenantIngestSessionsRequest{
		TenantId: tenantID, Since: timestamppb.New(now.Add(-24 * time.Hour)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetStarts()) != 2 || resp.GetStartsTruncated() {
		t.Fatalf("starts = %v", resp.GetStarts())
	}
	newest := resp.GetStarts()[0]
	if newest.GetSourceAddress() != "198.51.100.9" || newest.GetProtocol() != "RTMP" || newest.GetCountryCode() != "NL" ||
		newest.GetCity() != "Amsterdam" || newest.GetNodeId() != "edge-ing" || newest.GetStreamId() != streamID {
		t.Fatalf("newest start = %v", newest)
	}
	if len(resp.GetEnds()) != 1 || resp.GetEnds()[0].GetClosedReason() != "final" || resp.GetEnds()[0].GetDownloadedBytes() != 4096 {
		t.Fatalf("ends = %v", resp.GetEnds())
	}

	limited, err := server.ListTenantIngestSessions(serviceCtx, &periscopepb.ListTenantIngestSessionsRequest{
		TenantId: tenantID, Since: timestamppb.New(now.Add(-24 * time.Hour)), Limit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(limited.GetStarts()) != 1 || !limited.GetStartsTruncated() || limited.GetStarts()[0].GetSourceAddress() != "198.51.100.9" {
		t.Fatalf("limited starts = %v truncated=%v", limited.GetStarts(), limited.GetStartsTruncated())
	}
}
