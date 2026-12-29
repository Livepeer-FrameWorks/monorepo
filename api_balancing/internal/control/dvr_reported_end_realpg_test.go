//go:build schema_verify

package control

import (
	"database/sql"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// A recording's range ends where its node reports the writer ended, or at the
// claim when no node reports. A boundary further past the last ledgered
// segment than that segment's duration plus 30 s is time without media (a
// held recording, a node restarted during the hold, a control-plane stop), so
// the recording ends with its last segment; a stop whose last segments are
// still on their way is not cut short. The boundary never lies before the
// recording's start or its last segment's end, nor after Foghorn's clock, and
// a recording that already has one keeps it.
func TestDVRStopReportBoundsRecordingEnd_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	prevRetry := FinalizeRetrySeconds
	FinalizeRetrySeconds = 0
	t.Cleanup(func() { FinalizeRetrySeconds = prevRetry })

	start := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	// insert adds a recording whose two 6 s segments end at mediaEnd (none when zero).
	insert := func(hash, status string, endedAt sql.NullTime, mediaEnd time.Time) {
		t.Helper()
		if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts
			(artifact_hash, artifact_type, tenant_id, stream_id, status, dvr_start_dispatch, dvr_window_seconds,
			 dvr_retention_days, started_at, ended_at, updated_at)
			VALUES ($1, 'dvr', $2::uuid, $3::uuid, $4, '{"node_id":"owner"}', 60, 7, $5, $6, NOW() - INTERVAL '1 hour')`,
			hash, domainTenant, domainStream, status, start, endedAt); err != nil {
			t.Fatalf("insert recording %s: %v", hash, err)
		}
		if !mediaEnd.IsZero() {
			insertReplaySegment(t, conn, hash, "first.ts", 1, start, "uploaded")
			insertReplaySegment(t, conn, hash, "last.ts", 2, mediaEnd.Add(-6*time.Second), "uploaded")
		}
	}
	read := func(hash string) (time.Time, sql.NullTime) {
		t.Helper()
		var ended time.Time
		var retention sql.NullTime
		if err := conn.QueryRowContext(t.Context(), `SELECT ended_at, retention_until FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&ended, &retention); err != nil {
			t.Fatal(err)
		}
		return ended.UTC(), retention
	}
	report := func(hash string, endedAt int64) FinalizeResult {
		t.Helper()
		result, err := FinalizeDVR(t.Context(), hash, FinalizeOptions{ReportingNodeID: "owner", StartedAtUnix: start.Unix(), ReportedEndedAtUnix: endedAt})
		if err != nil {
			t.Fatalf("finalize %s: %v", hash, err)
		}
		return result
	}
	withinClaim := func(hash string, claim func()) time.Time {
		t.Helper()
		before := time.Now().UTC().Add(-time.Second)
		claim()
		after := time.Now().UTC()
		got, _ := read(hash)
		if got.Before(before) || got.After(after) {
			t.Fatalf("%s ends at %v, want within the claim [%v, %v]", hash, got, before, after)
		}
		return got
	}
	oldMedia := start.Add(60 * time.Second)

	// A writer end reported within the last segment's reach is kept: the held
	// recording's writer ended 5 s after its last segment.
	const held = "dvrreportedend000000000000000001"
	insert(held, "recording", sql.NullTime{}, oldMedia)
	writerEnd := oldMedia.Add(5 * time.Second)
	if got := report(held, writerEnd.Unix()); got.ArtifactStatus != "completed" {
		t.Fatalf("held recording finalized as %+v", got)
	}
	ended, retention := read(held)
	if !ended.Equal(writerEnd) {
		t.Fatalf("held recording ends at %v, want the reported writer end %v", ended, writerEnd)
	}
	if !retention.Valid || !retention.Time.UTC().Equal(writerEnd.Add(7*24*time.Hour)) {
		t.Fatalf("held recording retention %v, want 7 days from its end %v", retention, writerEnd)
	}
	// A second report (a retry, a reconnect, another replica) keeps the first end.
	if got := report(held, writerEnd.Add(3*time.Minute).Unix()); !got.NoOp {
		t.Fatalf("second report re-finalized the recording: %+v", got)
	}
	if again, _ := read(held); !again.Equal(writerEnd) {
		t.Fatalf("second report moved the end from %v to %v", writerEnd, again)
	}

	// Ends with the last segment: Mist ended the held writer 51 s after the last
	// packet; a Helmsman restarted during the hold reports when the source ended;
	// a node without the job reports no end; a control-plane stop has no report.
	for hash, finalize := range map[string]func(string){
		"dvrreportedend000000000000000002": func(h string) { report(h, oldMedia.Add(56*time.Second).Unix()) },
		"dvrreportedend000000000000000003": func(h string) { report(h, time.Now().Unix()) },
		"dvrreportedend000000000000000004": func(h string) { report(h, 0) },
		"dvrreportedend000000000000000005": func(h string) {
			if _, err := FinalizeDVR(t.Context(), h, FinalizeOptions{}); err != nil {
				t.Fatalf("control-plane stop %s: %v", h, err)
			}
		},
	} {
		insert(hash, "recording", sql.NullTime{}, oldMedia)
		finalize(hash)
		if got, _ := read(hash); !got.Equal(oldMedia) {
			t.Fatalf("%s ends at %v, want its last segment's end %v", hash, got, oldMedia)
		}
	}

	// An edge clock behind: the report lies before the last segment's end.
	const early = "dvrreportedend000000000000000006"
	insert(early, "recording", sql.NullTime{}, oldMedia)
	report(early, start.Add(30*time.Second).Unix())
	if got, _ := read(early); !got.Equal(oldMedia) {
		t.Fatalf("report before the last segment ends the recording at %v, want the segment end %v", got, oldMedia)
	}

	// A recording without segments ends at its start when the report lies before
	// it, and at the claim without a report.
	const empty = "dvrreportedend000000000000000007"
	insert(empty, "recording", sql.NullTime{}, time.Time{})
	report(empty, start.Add(-time.Hour).Unix())
	if got, _ := read(empty); !got.Equal(start) {
		t.Fatalf("report before the start ends the recording at %v, want its start %v", got, start)
	}
	withinClaim("dvrreportedend000000000000000008", func() {
		insert("dvrreportedend000000000000000008", "recording", sql.NullTime{}, time.Time{})
		report("dvrreportedend000000000000000008", 0)
	})

	// Not cut short: a normal stop whose last ledgered segment ended 20 s ago
	// (its successors still on their way) ends when reported, an edge clock
	// ahead at Foghorn's clock, and a control-plane stop at the claim.
	recent := time.Now().UTC().Add(-20 * time.Second).Truncate(time.Millisecond)
	for hash, endedAt := range map[string]int64{
		"dvrreportedend000000000000000009": time.Now().Unix(),
		"dvrreportedend000000000000000010": time.Now().Add(time.Hour).Unix(),
		"dvrreportedend000000000000000011": 0,
	} {
		insert(hash, "recording", sql.NullTime{}, recent)
		got := withinClaim(hash, func() { report(hash, endedAt) })
		if endedAt > 0 && endedAt <= time.Now().Unix() && !got.Equal(time.Unix(endedAt, 0).UTC()) {
			t.Fatalf("normal stop reported at %d ends at %v", endedAt, got)
		}
	}

	// A duplicate stop report while the first finalization is in flight finds the
	// row 'finalizing' and records the completion through the stream state, which
	// keeps the boundary the claim set; the finalization then settles retention from it.
	const inflight = "dvrreportedend000000000000000012"
	insert(inflight, "recording", sql.NullTime{}, oldMedia)
	claimed, err := claimDVRFinalization(t.Context(), inflight, FinalizeOptions{ReportingNodeID: "owner", reportingTenantID: domainTenant, ReportedEndedAtUnix: writerEnd.Unix()})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := (&dvrRepositoryDB{}).UpdateDVRCompletionByHash(t.Context(), inflight, "finalizing", 70, 1000, "", ""); err != nil {
		t.Fatalf("record completion: %v", err)
	}
	if got, _ := read(inflight); !got.Equal(writerEnd) {
		t.Fatalf("completion during finalization moved the end from %v to %v", writerEnd, got)
	}
	if _, err := finalizeClaimedDVR(t.Context(), inflight, claimed, FinalizeOptions{}, false, logging.NewLogger()); err != nil {
		t.Fatalf("finalize claimed: %v", err)
	}
	if got, retention := read(inflight); !got.Equal(writerEnd) || !retention.Valid || !retention.Time.UTC().Equal(writerEnd.Add(7*24*time.Hour)) {
		t.Fatalf("finalized recording ends at %v with retention %v, want %v and 7 days later", got, retention, writerEnd)
	}

	// A stale finalization taken over keeps the boundary its first claim set,
	// and a settled recording is not rewritten.
	set := start.Add(90 * time.Second)
	for hash, status := range map[string]string{
		"dvrreportedend000000000000000013": "finalizing",
		"dvrreportedend000000000000000014": "completed",
	} {
		insert(hash, status, sql.NullTime{Time: set, Valid: true}, oldMedia)
		report(hash, writerEnd.Unix())
		if got, _ := read(hash); !got.Equal(set) {
			t.Fatalf("%s recording's end moved from %v to %v", status, set, got)
		}
	}
}
