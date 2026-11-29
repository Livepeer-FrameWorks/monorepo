//go:build schema_verify

package grpc

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingestsession"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerch"
)

// A live session's runtime sits both in stream_runtime_5m (up to the ledger's
// last rebuild) and in stream_state_current. The summary counts the ledger's
// part once and adds only the live time after it.
func TestStreamRuntimeSummaryCountsLiveSessionOnce_RealClickHouse(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	db := dockerch.StartCurrent(t, root, "fw-stream-runtime-summary").SQL
	ctx := context.Background()
	const tenantID = "5eed0001-7a11-4e5e-8001-5eed00000001"
	const streamID = "5eed0001-7a11-4e5e-8001-5eed00000002"
	const node, cluster, internal = "edge-live", "media-live", "summary-live"

	now := time.Now().UTC().Truncate(time.Second)
	startedAt := now.Add(-20 * time.Minute)
	coveredUntil := now.Add(-5 * time.Minute)

	if _, err := db.ExecContext(ctx, `INSERT INTO periscope.stream_event_log
		(event_id, timestamp, tenant_id, stream_id, internal_name, node_id, cluster_id, event_type, status, event_data)
		VALUES (generateUUIDv4(), ?, ?, ?, ?, ?, ?, 'stream_start', 'live', '{}')`,
		startedAt, tenantID, streamID, internal, node, cluster); err != nil {
		t.Fatalf("seed stream_start: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO periscope.stream_state_current
		(tenant_id, stream_id, internal_name, node_id, cluster_id, status, buffer_state,
		 current_viewers, total_inputs, uploaded_bytes, downloaded_bytes, viewer_seconds, started_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 'live', 'FULL', 3, 1, 0, 0, 0, ?, ?)`,
		tenantID, streamID, internal, node, cluster, startedAt.Add(time.Second), now.Add(-30*time.Second)); err != nil {
		t.Fatalf("seed live stream_state_current: %v", err)
	}
	for window := startedAt.Truncate(5 * time.Minute); window.Before(coveredUntil); window = window.Add(5 * time.Minute) {
		from, to := window, window.Add(5*time.Minute)
		if from.Before(startedAt) {
			from = startedAt
		}
		if to.After(coveredUntil) {
			to = coveredUntil
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO periscope.stream_runtime_5m
			(window_start, tenant_id, cluster_id, stream_id, source_event_id, active_seconds, peak_viewers, projection_version_ms)
			VALUES (?, ?, ?, ?, 'live-session', ?, 3, ?)`,
			window, tenantID, cluster, streamID, uint32(to.Sub(from)/time.Second), now.UnixMilli()); err != nil {
			t.Fatalf("seed live ledger window %s: %v", window, err)
		}
	}

	server := NewPeriscopeServer(db, logging.NewLogger())
	hours, _, streams, err := server.queryStreamRuntimeSummary(ctx, tenantID, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatalf("queryStreamRuntimeSummary: %v", err)
	}
	elapsed := time.Since(startedAt).Seconds()
	if got := hours * 3600; math.Abs(got-elapsed) > 5 || streams != 1 {
		t.Fatalf("stream runtime summary = %.0fs over %d streams, want one stream of %.0fs", got, streams, elapsed)
	}
}

// A lifecycle report of a push session can reach Periscope after the session's
// end and turn its stream state live again. The session has ended, so the
// state adds no runtime. A later session's state does.
func TestStreamRuntimeSummaryIgnoresEndedSessionState_RealClickHouse(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	db := dockerch.StartCurrent(t, root, "fw-stream-runtime-summary-ended").SQL
	ctx := context.Background()
	const tenantID = "5eed0001-7a11-4e5e-8001-5eed00000011"
	const streamID = "5eed0001-7a11-4e5e-8001-5eed00000012"
	const ended, next = "88be0ca6-5bcf-44b0-a877-a7ffd9c9156c", "5eed0001-7a11-4e5e-8001-5eed00000013"
	const node, cluster, internal = "edge-live", "media-live", "summary-ended"

	now := time.Now().UTC().Truncate(time.Second)
	if _, err := db.ExecContext(ctx, `INSERT INTO periscope.stream_event_log
		(event_id, timestamp, tenant_id, stream_id, internal_name, node_id, cluster_id, event_type, event_data)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'stream_end', '{}')`,
		ingestsession.EndEventID(ended), now.Add(-100*time.Second), tenantID, streamID, internal, node, cluster); err != nil {
		t.Fatalf("seed stream_end: %v", err)
	}
	server := NewPeriscopeServer(db, logging.NewLogger())
	for _, step := range []struct {
		session              string
		startedAt, updatedAt time.Time
		wantSeconds          float64
	}{
		{ended, now.Add(-10 * time.Minute), now.Add(-90 * time.Second), 0},
		{next, now.Add(-60 * time.Second), now.Add(-5 * time.Second), 60},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO periscope.stream_state_current
			(tenant_id, stream_id, internal_name, node_id, cluster_id, status, buffer_state,
			 current_viewers, total_inputs, uploaded_bytes, downloaded_bytes, viewer_seconds, started_at, updated_at, ingest_session_id)
			VALUES (?, ?, ?, ?, ?, 'live', 'FULL', 3, 1, 0, 0, 0, ?, ?, ?)`,
			tenantID, streamID, internal, node, cluster, step.startedAt, step.updatedAt, step.session); err != nil {
			t.Fatalf("seed live stream_state_current: %v", err)
		}
		hours, _, _, err := server.queryStreamRuntimeSummary(ctx, tenantID, now.Add(-time.Hour), now.Add(time.Hour))
		if err != nil {
			t.Fatalf("queryStreamRuntimeSummary: %v", err)
		}
		if got := hours * 3600; math.Abs(got-step.wantSeconds) > 5 {
			t.Errorf("runtime with the state of session %s = %.0fs, want %.0fs", step.session, got, step.wantSeconds)
		}
	}
}
