//go:build schema_verify

package jobs

import (
	"database/sql"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// dvrSettleS3Stub answers the storage-prefix lookups a DVR finalize makes.
type dvrSettleS3Stub struct{ controlS3Stub }

func (dvrSettleS3Stub) BuildDVRS3Key(tenantID, stream, hash string) string {
	return "dvr/" + tenantID + "/" + stream + "/" + hash
}
func (dvrSettleS3Stub) BuildS3URL(key string) string { return "s3://cell-bucket/" + key }

// A recording stopped by the control plane whose node never acknowledges the stop stayed
// 'stopping' with an open chapter and no retention forever: every segment was uploaded, yet only
// the node's DVRStopped could finalize it, and the drain re-sent the stop every minute. The drain
// now records when it first saw the obligation and, past the acknowledgement grace, settles the
// recording from the segment ledger: terminal status, retention, closed chapter, and the stop
// obligation kept for the node's acknowledgement.
func TestDVRStopObligationWithoutNodeAckSettlesFromLedger_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	prevDB := control.GetDB()
	control.SetDB(conn)
	prevRetry := control.FinalizeRetrySeconds
	control.FinalizeRetrySeconds = 0
	t.Cleanup(func() {
		control.SetDB(prevDB)
		control.FinalizeRetrySeconds = prevRetry
	})
	useControlS3Client(t, dvrSettleS3Stub{})
	ctx := t.Context()

	const (
		tenant = "00000000-0000-4000-8000-0000000000e1"
		hash   = "202612011507152143e281d0b22515"
		node   = "edge-us-1"
	)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	startMs := time.Now().Add(-240 * time.Hour).Truncate(time.Hour).UnixMilli()
	exec(`INSERT INTO foghorn.artifacts
		(artifact_hash, artifact_type, tenant_id, status, stream_internal_name, dvr_retention_days,
		 dvr_chapter_mode, dvr_chapter_interval, started_at, dvr_start_dispatch, updated_at)
		VALUES ($1, 'dvr', $2, 'stopping', 'live-stream', 7, 'fixed_interval', 3600,
		        to_timestamp($4::bigint / 1000.0) AT TIME ZONE 'UTC',
		        jsonb_build_object('state', 'stop_pending', 'node_id', $3::text,
		                           'source_runtime_name', 'live+stream_current', 'dispatched_at', $4::bigint / 1000),
		        NOW() - INTERVAL '10 minutes')`, hash, tenant, node, startMs)
	for i, name := range []string{"1.ts", "2.ts"} {
		segStart := startMs + int64(i)*6000
		exec(`INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status)
			VALUES ($1, $2, $3, $4::bigint, $4::bigint + 6000, 6000, 'dvr/' || $2, 'uploaded')`,
			hash, name, i+1, segStart)
	}
	exec(`INSERT INTO foghorn.dvr_chapters
		(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, is_current, state)
		VALUES ('settle-open', $1, 'fixed_interval', 3600, $2::bigint, $2::bigint + 3600000, true, 'open')`,
		hash, startMs)

	stops := 0
	clock := time.Now()
	j := NewDVRStartingRecoveryJob(DVRStartingRecoveryConfig{DB: conn, Logger: logging.NewLogger()})
	j.now = func() time.Time { return clock }
	j.sendStop = func(string, *ipcpb.DVRStopRequest) error {
		stops++
		return control.ErrNotConnected
	}

	read := func() (status string, retention sql.NullTime, state, since sql.NullString) {
		t.Helper()
		if err := conn.QueryRowContext(ctx, `SELECT status, retention_until, dvr_start_dispatch->>'state',
			dvr_start_dispatch->>'stop_pending_since' FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).
			Scan(&status, &retention, &state, &since); err != nil {
			t.Fatal(err)
		}
		return status, retention, state, since
	}

	j.reconcile()
	status, _, _, since := read()
	if status != "stopping" {
		t.Fatalf("first drain pass: status=%q, want stopping", status)
	}

	// A second pass inside the grace keeps the first sighting and settles nothing.
	exec(`UPDATE foghorn.artifacts SET updated_at = NOW() - INTERVAL '10 minutes' WHERE artifact_hash = $1`, hash)
	clock = clock.Add(time.Minute)
	j.reconcile()
	if status, _, _, again := read(); status != "stopping" || again.String != since.String {
		t.Fatalf("second drain pass inside the grace: status=%q stop_pending_since=%q (was %q)", status, again.String, since.String)
	}

	exec(`UPDATE foghorn.artifacts
		SET dvr_start_dispatch = jsonb_set(dvr_start_dispatch, '{stop_pending_since}',
		        to_jsonb(FLOOR(EXTRACT(EPOCH FROM NOW() - INTERVAL '31 minutes'))::bigint)),
		    updated_at = NOW() - INTERVAL '10 minutes'
		WHERE artifact_hash = $1`, hash)
	clock = clock.Add(time.Minute)
	j.reconcile()

	status, retention, state, _ := read()
	if status != "completed" || !retention.Valid || state.String != "stop_pending" {
		t.Fatalf("after the acknowledgement grace: status=%q retention_until valid=%v stop state=%q, want completed with retention and the stop obligation kept",
			status, retention.Valid, state.String)
	}
	// The stop boundary is the end of the stored media, ten days before the settle ran, so the
	// recording keeps its one chapter instead of gaining a chapter per interval up to the settle.
	mediaEndMs := startMs + 12000
	var endedAtMs int64
	if err := conn.QueryRowContext(ctx, `SELECT FLOOR(EXTRACT(EPOCH FROM ended_at) * 1000)::bigint
		FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&endedAtMs); err != nil {
		t.Fatal(err)
	}
	if endedAtMs != mediaEndMs {
		t.Fatalf("ended_at=%d, want the end of the last stored segment %d", endedAtMs, mediaEndMs)
	}
	var chapters, open int
	var chapterEndMs int64
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE state = 'open'), MAX(end_ms)
		FROM foghorn.dvr_chapters WHERE artifact_hash = $1`, hash).Scan(&chapters, &open, &chapterEndMs); err != nil {
		t.Fatal(err)
	}
	if chapters != 1 || open != 0 || chapterEndMs != mediaEndMs {
		t.Fatalf("chapters=%d open=%d last end=%d, want the one chapter closed at the media end %d", chapters, open, chapterEndMs, mediaEndMs)
	}
	if !since.Valid {
		t.Fatalf("the first drain pass did not record when it first saw the stop obligation")
	}
	if stops != 3 {
		t.Fatalf("expected the stop to be re-sent on every pass, got %d sends", stops)
	}

	// Later passes drain the kept obligation and never finalize the terminal recording again.
	exec(`UPDATE foghorn.artifacts SET updated_at = NOW() - INTERVAL '10 minutes' WHERE artifact_hash = $1`, hash)
	clock = clock.Add(time.Minute)
	j.reconcile()
	if status, _, state, _ := read(); status != "completed" || state.String != "stop_pending" || stops != 4 {
		t.Fatalf("pass after settling: status=%q state=%q sends=%d", status, state.String, stops)
	}
}
