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

// The recorded failure: sessions of 120 and 180 seconds summed to 900. The
// diagnosis shows per session its starts and ends, the ledger's runtime
// against the session's span, and which sessions count more than once; it
// reads only the asked tenant and sessions projected since the asked time.
func TestDiagnoseStreamRuntimeTotals_RealClickHouse(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	db := dockerch.StartCurrent(t, root, "fw-runtime-totals").SQL
	ctx := context.Background()
	const tenantID = "5eed0003-7a11-4e5e-8001-5eed00000001"
	const otherTenantID = "5eed0003-7a11-4e5e-8001-5eed00000009"
	const streamID = "5eed0003-7a11-4e5e-8001-5eed00000002"
	const node, cluster, internal = "edge-rt", "media-rt", "rt-stream"
	const ingestA, ingestB = "5eed0003-7a11-4e5e-8001-5eed0000000a", "5eed0003-7a11-4e5e-8001-5eed0000000b"

	now := time.Now().UTC().Truncate(time.Second)
	base := now.Add(-2 * time.Hour)
	start := func(at time.Time, eventID string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO periscope.stream_event_log
			(event_id, timestamp, tenant_id, stream_id, internal_name, node_id, cluster_id, event_type, status, event_data)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'stream_start', 'live', '{}')`,
			eventID, at, tenantID, streamID, internal, node, cluster); err != nil {
			t.Fatalf("seed stream_start: %v", err)
		}
	}
	final := func(tenant, key, ingest string, startedAt, endedAt time.Time, version int64) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO periscope.stream_sessions_final
			(tenant_id, node_id, stream_id, source_event_id, cluster_id, stream_name, source_started_at_ms, source_ended_at_ms,
			 edge_received_at_ms, projection_version_ms, closed_reason, payload_raw, ingest_id, ingest_session_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'final', '{}', generateUUIDv4(), ?)`,
			tenant, node, streamID, key, cluster, internal, startedAt.UnixMilli(), endedAt.UnixMilli(),
			endedAt.UnixMilli(), version, ingest); err != nil {
			t.Fatalf("seed final %s: %v", key, err)
		}
	}
	ledger := func(key string, window time.Time, seconds uint32) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO periscope.stream_runtime_5m
			(window_start, tenant_id, cluster_id, stream_id, source_event_id, active_seconds, peak_viewers, projection_version_ms)
			VALUES (?, ?, ?, ?, ?, ?, 1, ?)`,
			window, tenantID, cluster, streamID, key, seconds, now.UnixMilli()); err != nil {
			t.Fatalf("seed ledger %s: %v", key, err)
		}
	}

	// Session one: 120 s, one start, ended twice; the ledger holds 120 s.
	s1Start := base.Truncate(5 * time.Minute)
	start(s1Start, ingestA)
	final(tenantID, "end-a", ingestA, s1Start, s1Start.Add(120*time.Second), s1Start.Add(121*time.Second).UnixMilli())
	final(tenantID, "end-a", ingestA, s1Start, s1Start.Add(120*time.Second), s1Start.Add(10*time.Minute).UnixMilli())
	ledger("end-a", s1Start, 120)

	// Session two: 180 s whose start resolved inside session one, and a
	// ledger holding 780 s across three windows: together 900 s.
	s2Start := s1Start.Add(60 * time.Second)
	start(s1Start.Add(200*time.Second), ingestB)
	final(tenantID, "end-b", ingestB, s2Start, s2Start.Add(180*time.Second), s2Start.Add(181*time.Second).UnixMilli())
	ledger("end-b", s1Start, 300)
	ledger("end-b", s1Start.Add(5*time.Minute), 300)
	ledger("end-b", s1Start.Add(10*time.Minute), 180)

	// A session projected before since, and another tenant's session, are not read.
	final(tenantID, "end-old", "", base.Add(-48*time.Hour), base.Add(-47*time.Hour), base.Add(-47*time.Hour).UnixMilli())
	final(otherTenantID, "end-other", "", s1Start, s1Start.Add(time.Minute), s1Start.Add(time.Minute).UnixMilli())

	server := NewPeriscopeServer(db, logging.NewLogger())
	serviceCtx := context.WithValue(ctx, ctxkeys.KeyAuthType, "service")
	resp, err := server.DiagnoseStreamRuntimeTotals(serviceCtx, &periscopepb.DiagnoseStreamRuntimeTotalsRequest{
		TenantId: tenantID, Since: timestamppb.New(base.Add(-time.Hour)),
	})
	if err != nil {
		t.Fatalf("DiagnoseStreamRuntimeTotals: %v", err)
	}
	if len(resp.GetSessions()) != 2 || resp.GetTruncated() {
		t.Fatalf("sessions = %+v (truncated %v), want end-a and end-b only", resp.GetSessions(), resp.GetTruncated())
	}
	byKey := map[string]*periscopepb.StreamRuntimeSessionTotals{}
	for _, s := range resp.GetSessions() {
		byKey[s.GetSessionKey()] = s
	}
	a, b := byKey["end-a"], byKey["end-b"]
	if a == nil || b == nil {
		t.Fatalf("sessions = %+v, want end-a and end-b", resp.GetSessions())
	}
	if a.GetStarts() != 1 || a.GetEnds() != 2 || a.GetSpanSeconds() != 120 || a.GetRuntimeSeconds() != 120 || a.GetIngestSessionId() != ingestA {
		t.Errorf("end-a = starts %d ends %d span %d runtime %d ingest %q, want 1, 2, 120, 120, %s",
			a.GetStarts(), a.GetEnds(), a.GetSpanSeconds(), a.GetRuntimeSeconds(), a.GetIngestSessionId(), ingestA)
	}
	if b.GetStarts() != 1 || b.GetEnds() != 1 || b.GetSpanSeconds() != 180 || b.GetRuntimeSeconds() != 780 || b.GetRuntimeWindows() != 3 {
		t.Errorf("end-b = starts %d ends %d span %d runtime %d windows %d, want 1, 1, 180, 780, 3",
			b.GetStarts(), b.GetEnds(), b.GetSpanSeconds(), b.GetRuntimeSeconds(), b.GetRuntimeWindows())
	}
	if got := a.GetCountedMoreThanOnce(); len(got) != 1 || got[0] != "overlaps_session" {
		t.Errorf("end-a counted more than once = %v, want [overlaps_session]", got)
	}
	if got := b.GetCountedMoreThanOnce(); len(got) != 2 || got[0] != "runtime_exceeds_span" || got[1] != "overlaps_session" {
		t.Errorf("end-b counted more than once = %v, want [runtime_exceeds_span overlaps_session]", got)
	}
	if resp.GetSessionsCountedMoreThanOnce() != 2 || resp.GetSpanSeconds() != 300 || resp.GetRuntimeSeconds() != 900 {
		t.Errorf("totals = %d sessions counted more than once, span %d, runtime %d; want 2, 300, 900",
			resp.GetSessionsCountedMoreThanOnce(), resp.GetSpanSeconds(), resp.GetRuntimeSeconds())
	}

	limited, err := server.DiagnoseStreamRuntimeTotals(serviceCtx, &periscopepb.DiagnoseStreamRuntimeTotalsRequest{
		TenantId: tenantID, Since: timestamppb.New(base.Add(-time.Hour)), Limit: 1,
	})
	if err != nil || len(limited.GetSessions()) != 1 || !limited.GetTruncated() {
		t.Fatalf("limit 1 = %+v, %v; want one session and truncated", limited, err)
	}
}
