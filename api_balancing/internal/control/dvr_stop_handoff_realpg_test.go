//go:build schema_verify

package control

import (
	"database/sql"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A recording rebound to a resumed publisher runtime whose edge never learned of the handoff
// keeps writing under the previous runtime. When the control plane stops it, the edge answers
// every stop with a report naming that previous runtime. The report settles the recording and
// releases the stop obligation; before, the writer fence refused it and the drain re-sent the
// stop forever. A report naming a previous runtime outside a stop stays fenced, and a terminal
// recording that kept its stop obligation releases it on any writer's report from its owner.
func TestDVRStopReportFromUnacknowledgedHandoffWriterSettles_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prevDB := db
	SetDB(conn)
	prevLocal := localClusterID
	SetLocalClusterID("cluster-eu")
	prevRetry := FinalizeRetrySeconds
	FinalizeRetrySeconds = 0
	t.Cleanup(func() {
		SetDB(prevDB)
		SetLocalClusterID(prevLocal)
		FinalizeRetrySeconds = prevRetry
	})

	const (
		tenant   = "00000000-0000-4000-8000-0000000000d8"
		owner    = "edge-handoff-missed"
		current  = "live+stream_fw1p_84ed1d3113d2468db7b5ef132d4e3ee9"
		previous = "live+stream_fw1p_faed1d3113d2468db7b5ef132d4e3ee9"
		other    = "live+stream_fw1p_0aed1d3113d2468db7b5ef132d4e3ee9"
	)
	seed := func(t *testing.T, hash, status, state string) {
		t.Helper()
		if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts
			(artifact_hash, artifact_type, tenant_id, status, stream_internal_name, origin_cluster_id, dvr_start_dispatch, updated_at)
			VALUES ($1, 'dvr', $2, $3, 'live-stream', 'cluster-eu',
			        jsonb_build_object('state', $4::text, 'node_id', $5::text,
			                           'source_runtime_name', $6::text, 'previous_source_runtime_name', $7::text),
			        NOW() - INTERVAL '10 minutes')`,
			hash, tenant, status, state, owner, current, previous); err != nil {
			t.Fatal(err)
		}
		start := time.Now().Add(-time.Hour).UnixMilli()
		if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status)
			VALUES ($1, 'a.ts', 1, $2::bigint, $2::bigint + 6000, 6000, 'dvr/a.ts', 'pending')`, hash, start); err != nil {
			t.Fatal(err)
		}
		if err := MarkDVRSegmentUploaded(t.Context(), tenant, hash, "a.ts", 2048); err != nil {
			t.Fatal(err)
		}
	}
	report := func(t *testing.T, hash, status, sourceRuntime string) {
		t.Helper()
		err := processDVRStopped(&ipcpb.DVRStopped{
			DvrHash:           hash,
			Status:            status,
			SourceRuntimeName: sourceRuntime,
		}, NodeSession{RawNodeID: owner, CanonicalNodeID: owner}, timestamppb.Now(), logging.NewLogger())
		if err != nil {
			t.Fatalf("DVRStopped was not settled and would be redelivered: %v", err)
		}
	}
	read := func(t *testing.T, hash string) (status string, obligation sql.NullString) {
		t.Helper()
		if err := conn.QueryRowContext(t.Context(),
			`SELECT status, dvr_start_dispatch->>'state' FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).
			Scan(&status, &obligation); err != nil {
			t.Fatal(err)
		}
		return status, obligation
	}

	t.Run("stopping recording settles on the previous writer's report", func(t *testing.T) {
		const hash = "handoffmissedstopping0000000001"
		seed(t, hash, "stopping", "stop_pending")
		report(t, hash, "completed", previous)
		status, obligation := read(t, hash)
		if status != "completed" || obligation.Valid {
			t.Fatalf("after the previous writer's stop report: status=%q stop obligation=%q, want completed with no obligation", status, obligation.String)
		}
	})

	t.Run("recording mid-handoff stays fenced against the previous writer", func(t *testing.T) {
		const hash = "handoffmissedrecording000000001"
		seed(t, hash, "recording", "source_handoff_pending")
		report(t, hash, "completed", previous)
		if status, obligation := read(t, hash); status != "recording" || obligation.String != "source_handoff_pending" {
			t.Fatalf("a previous writer's report changed a recording mid-handoff: status=%q state=%q", status, obligation.String)
		}
	})

	t.Run("stopping recording stays fenced against an unrelated writer", func(t *testing.T) {
		const hash = "handoffmissedunrelated000000001"
		seed(t, hash, "stopping", "stop_pending")
		report(t, hash, "completed", other)
		if status, obligation := read(t, hash); status != "stopping" || obligation.String != "stop_pending" {
			t.Fatalf("an unrelated writer's report changed a stopping recording: status=%q state=%q", status, obligation.String)
		}
	})

	t.Run("terminal recording releases its retained obligation", func(t *testing.T) {
		const hash = "handoffmissedterminal0000000001"
		seed(t, hash, "failed", "stop_pending")
		report(t, hash, "completed", other)
		status, obligation := read(t, hash)
		if status != "failed" || obligation.Valid {
			t.Fatalf("after the owner's stop report on a terminal recording: status=%q stop obligation=%q, want failed with no obligation", status, obligation.String)
		}
	})
}
