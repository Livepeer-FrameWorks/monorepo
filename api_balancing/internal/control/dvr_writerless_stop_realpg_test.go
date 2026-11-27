//go:build schema_verify

package control

import (
	"database/sql"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// When the owner node holds no writer for a recording (its writer died, or the node lost the
// recording's files), Helmsman answers each stop with DVRStopped{failed} naming no writer. That
// report settles the recording and clears its stop obligation, so the recovery drain stops
// re-sending the stop. A report naming a previous writer stays fenced.
func TestDVRStoppedWithoutWriterSettlesRecording_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prevDB := db
	SetDB(conn)
	prevRetry := FinalizeRetrySeconds
	FinalizeRetrySeconds = 0
	t.Cleanup(func() {
		SetDB(prevDB)
		FinalizeRetrySeconds = prevRetry
	})

	const (
		tenant   = "00000000-0000-4000-8000-0000000000d7"
		owner    = "edge-writer-died"
		runtime  = "live+stream_fw1p_84ed1d3113d2468db7b5ef132d4e3ee9"
		previous = "live+stream_fw1p_faed1d3113d2468db7b5ef132d4e3ee9"
	)
	seed := func(t *testing.T, hash, status string) {
		t.Helper()
		if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts
			(artifact_hash, artifact_type, tenant_id, status, stream_internal_name, dvr_start_dispatch, updated_at)
			VALUES ($1, 'dvr', $2, $3, 'live-stream',
			        jsonb_build_object('state', 'stop_pending', 'node_id', $4::text, 'source_runtime_name', $5::text),
			        NOW() - INTERVAL '10 minutes')`,
			hash, tenant, status, owner, runtime); err != nil {
			t.Fatal(err)
		}
	}
	report := func(t *testing.T, hash, sourceRuntime string) {
		t.Helper()
		err := processDVRStopped(&ipcpb.DVRStopped{
			DvrHash:           hash,
			RequestId:         hash,
			Status:            "failed",
			Error:             "DVR recording not found for hash " + hash,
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
	pendingStops := func(t *testing.T, hash string) int {
		t.Helper()
		var n int
		if err := conn.QueryRowContext(t.Context(), `SELECT count(*) FROM foghorn.artifacts
			WHERE artifact_hash = $1 AND dvr_start_dispatch->>'state' = 'stop_pending'`, hash).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	t.Run("deleted recording clears its stop obligation", func(t *testing.T) {
		const hash = "writerlessstopdeleted00000000001"
		seed(t, hash, "deleted")
		report(t, hash, "")
		status, obligation := read(t, hash)
		if status != "deleted" || obligation.Valid {
			t.Fatalf("after a writer-less stop report: status=%q stop obligation=%q, want deleted with no obligation", status, obligation.String)
		}
	})

	t.Run("starting recording without media finalizes failed", func(t *testing.T) {
		const hash = "writerlessstopstarting0000000001"
		seed(t, hash, "starting")
		report(t, hash, "")
		status, obligation := read(t, hash)
		if status != "failed" || obligation.Valid {
			t.Fatalf("after a writer-less stop report: status=%q stop obligation=%q, want failed with no obligation", status, obligation.String)
		}
	})

	t.Run("previous writer stays fenced", func(t *testing.T) {
		const hash = "writerlessstopfenced000000000001"
		seed(t, hash, "recording")
		report(t, hash, previous)
		if status, _ := read(t, hash); status != "recording" || pendingStops(t, hash) != 1 {
			t.Fatalf("a previous writer's report changed the recording: status=%q pending stops=%d", status, pendingStops(t, hash))
		}
	})
}
