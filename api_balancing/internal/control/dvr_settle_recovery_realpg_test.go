//go:build schema_verify

package control

import (
	"database/sql"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func setupSettleRecoveryTest(t *testing.T) *sql.DB {
	t.Helper()
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	prevRetry := FinalizeRetrySeconds
	FinalizeRetrySeconds = 0
	t.Cleanup(func() {
		waitDVRUploadFollowups(t)
		SetDB(prev)
		FinalizeRetrySeconds = prevRetry
	})
	return conn
}

// ageRecording moves a recording's last change into the past, as the clock
// does while it waits for a finalizer that is gone.
func ageRecording(t *testing.T, conn *sql.DB, hash string, age time.Duration) {
	t.Helper()
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.artifacts SET updated_at = NOW() - make_interval(secs => $2) WHERE artifact_hash = $1`,
		hash, age.Seconds()); err != nil {
		t.Fatal(err)
	}
}

// A finalizer that claimed a recording and stopped before settling it (a
// Foghorn restart during its upload wait, or a repair whose deadline passed)
// leaves the recording 'finalizing'. The settled-recording pass finalizes it
// once the claim is stale, keeping a stop the node has not acknowledged. A
// recording whose finalizer may still run is left to it.
func TestRecordingLeftFinalizingIsFinalizedOnceStale_RealPG(t *testing.T) {
	conn := setupSettleRecoveryTest(t)
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	window := sql.NullString{String: ChapterModeWindowSized, Valid: true}
	const (
		staleHash      = "dvrstalefinalizing00000000000001"
		obligationHash = "dvrstalefinalizing00000000000002"
		freshHash      = "dvrstalefinalizing00000000000003"
	)
	for _, hash := range []string{staleHash, obligationHash, freshHash} {
		insertReplayRecording(t, conn, replayRecording{hash: hash, status: "finalizing", segment: "uploaded", mode: window, start: start, end: start.Add(50 * time.Second)})
	}
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.artifacts
		SET dvr_start_dispatch = '{"node_id":"owner","state":"stop_pending"}' WHERE artifact_hash = $1`, obligationHash); err != nil {
		t.Fatal(err)
	}
	ageRecording(t, conn, staleHash, 20*time.Minute)
	ageRecording(t, conn, obligationHash, 20*time.Minute)

	repaired, err := RepairSettledDVRs(t.Context(), 10, logging.NewLogger())
	if err != nil {
		t.Fatal(err)
	}
	if repaired != 2 {
		t.Fatalf("recordings settled = %d, want the 2 stale finalizing ones", repaired)
	}
	for _, hash := range []string{staleHash, obligationHash} {
		if status, errMsg := readRecordingStatus(t, conn, hash); status != "completed" || errMsg.Valid {
			t.Fatalf("recording %s left finalizing = %s (error %q), want completed", hash, status, errMsg.String)
		}
	}
	var state sql.NullString
	if err := conn.QueryRowContext(t.Context(), `SELECT dvr_start_dispatch->>'state' FROM foghorn.artifacts WHERE artifact_hash = $1`,
		obligationHash).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state.String != "stop_pending" {
		t.Fatalf("stop obligation after the takeover = %q, want it kept until the node acknowledges", state.String)
	}
	if status, _ := readRecordingStatus(t, conn, freshHash); status != "finalizing" {
		t.Fatalf("recording whose finalizer may still run = %s, want it left finalizing", status)
	}
}

// Finalization settles a recording from its ledger. The claim reads the ledger
// for the recording's end, so a ledger that cannot be read leaves the recording
// unclaimed for the stop's retry. A ledger statement that fails after the claim
// leaves the recording 'finalizing' instead of failing it for good with stored
// media, and the settled-recording pass finalizes it once the ledger is
// readable and the claim is stale.
func TestLedgerErrorLeavesRecordingFinalizingForRetry_RealPG(t *testing.T) {
	conn := setupSettleRecoveryTest(t)
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	const hash = "dvrledgererrorfinalize0000000001"
	insertReplayRecording(t, conn, replayRecording{hash: hash, status: "recording", segment: "uploaded",
		mode: sql.NullString{String: ChapterModeWindowSized, Valid: true}, start: start, end: start.Add(50 * time.Second)})

	ledgerOffline := func(offline bool) {
		t.Helper()
		from, to := "dvr_segments", "dvr_segments_offline"
		if !offline {
			from, to = to, from
		}
		if _, err := conn.ExecContext(t.Context(), `ALTER TABLE foghorn.`+from+` RENAME TO `+to); err != nil {
			t.Fatal(err)
		}
	}
	ledgerOffline(true)
	_, claimErr := FinalizeDVR(t.Context(), hash, FinalizeOptions{})
	ledgerOffline(false)
	if claimErr == nil {
		t.Fatal("claim with an unreadable ledger reported success")
	}
	if status, errMsg := readRecordingStatus(t, conn, hash); status != "recording" || errMsg.Valid {
		t.Fatalf("recording after a claim on an unreadable ledger = %s (error %q), want it unclaimed", status, errMsg.String)
	}

	claimed, err := claimDVRFinalization(t.Context(), hash)
	if err != nil {
		t.Fatal(err)
	}
	ledgerOffline(true)
	_, finalizeErr := finalizeClaimedDVR(t.Context(), hash, claimed, FinalizeOptions{}, false, logging.NewLogger())
	ledgerOffline(false)
	if finalizeErr == nil {
		t.Fatal("finalization with an unreadable ledger reported success")
	}
	if status, errMsg := readRecordingStatus(t, conn, hash); status != "finalizing" {
		t.Fatalf("recording after a ledger error = %s (error %q), want finalizing for a retry", status, errMsg.String)
	}

	ageRecording(t, conn, hash, 20*time.Minute)
	if _, err := RepairSettledDVRs(t.Context(), 10, logging.NewLogger()); err != nil {
		t.Fatal(err)
	}
	if status, errMsg := readRecordingStatus(t, conn, hash); status != "completed" || errMsg.Valid {
		t.Fatalf("recording finalized again = %s (error %q), want completed", status, errMsg.String)
	}
}

type sourceMissingChapter struct {
	id, playback, playbackStatus string
	start, end                   time.Time
	attempts                     int32
	startedAt                    sql.NullTime
	omitted                      string
}

func insertSourceMissingChapter(t *testing.T, conn *sql.DB, hash string, c sourceMissingChapter) {
	t.Helper()
	if c.playback != "" {
		if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id, library_visible)
			VALUES ($1, 'vod', $2::uuid, $3, 'dvr_chapter', $4, false)`, c.playback, domainTenant, c.playbackStatus, c.id); err != nil {
			t.Fatal(err)
		}
	}
	omitted := c.omitted
	if omitted == "" {
		omitted = "{}"
	}
	if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, start_ms, end_ms, state,
			playback_artifact_hash, finalize_attempts, finalize_started_at, last_finalize_ended_at, source_omitted_sequences, last_failure_reason)
		VALUES ($1, $2, 'fixed_interval', $3, $4, 'failed_source_missing', NULLIF($5, ''), $6, $7, $7, $8::bigint[], 'source segments unavailable')`,
		c.id, hash, c.start.UnixMilli(), c.end.UnixMilli(), c.playback, c.attempts, c.startedAt, omitted); err != nil {
		t.Fatal(err)
	}
}

func chapterState(t *testing.T, conn *sql.DB, id string) string {
	t.Helper()
	var state string
	if err := conn.QueryRowContext(t.Context(), `SELECT state FROM foghorn.dvr_chapters WHERE chapter_id = $1`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func storeSegment(t *testing.T, conn *sql.DB, hash, name string, uploadedAt time.Time) {
	t.Helper()
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.dvr_segments SET status = 'uploaded', uploaded_at = $3, drop_reason = NULL
		WHERE artifact_hash = $1 AND segment_name = $2`, hash, name, uploadedAt); err != nil {
		t.Fatal(err)
	}
}

// A chapter fails for missing source when no segment of it is stored at its
// dispatch: its segments' reports are late, or its node lost them before a
// re-offer healed them. When such a segment reaches storage later the chapter
// can be built, whatever the recording's own status: the upload report returns
// it to the finalize queue, and the settled-recording pass does so for a
// chapter whose attempt failed after the segment was stored. A chapter whose
// stored segments its failed attempt already had, or that owns a reclaimed
// segment, stays failed.
func TestSourceMissingChapterFinalizesOnceItsSegmentsAreStored_RealPG(t *testing.T) {
	conn := setupSettleRecoveryTest(t)
	start := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Minute)
	fixed := sql.NullString{String: ChapterModeFixedInterval, Valid: true}
	const (
		lateHash    = "dvrsourcemissingrequeue000000001"
		raceHash    = "dvrsourcemissingrequeue000000002"
		staleHash   = "dvrsourcemissingrequeue000000003"
		reclaimHash = "dvrsourcemissingrequeue000000004"
	)
	minute := func(m int) time.Time { return start.Add(time.Duration(m) * time.Minute) }

	// The chapter's records arrived after the writer had moved past it: the
	// dispatch found no segment and no attempt was claimed. The recording
	// still runs; the late segment's record and upload report follow.
	insertReplayRecording(t, conn, replayRecording{hash: lateHash, status: "recording", mode: fixed, start: start})
	insertSourceMissingChapter(t, conn, lateHash, sourceMissingChapter{id: "latechapter", start: minute(0), end: minute(1)})
	ms := minute(0).UnixMilli()
	if _, _, _, err := InsertDVRSegment(t.Context(), domainTenant, lateHash, "late.ts", "test/late.ts", ms, ms+6000, 6000, false); err != nil {
		t.Fatal(err)
	}
	storeDVRSegmentObjects(t, map[string]int64{"test/late.ts": 1000})
	if err := applyDVRUploadedBatch(&dvrUploadedBatch{dvrHash: lateHash, nodeID: "owner",
		reports: []dvrUploadedReport{{segmentName: "late.ts", sizeBytes: 1000}}}, logging.NewLogger()); err != nil {
		t.Fatal(err)
	}
	waitDVRUploadFollowups(t)
	if state := chapterState(t, conn, "latechapter"); state != ChapterStateClosed {
		t.Fatalf("source-missing chapter after its late segment was stored = %s, want closed for finalization", state)
	}

	// The chapter's attempt left out a segment that was stored while the
	// attempt ran; the attempt then failed on its node. No report requeues it.
	insertReplayRecording(t, conn, replayRecording{hash: raceHash, status: "completed", mode: fixed, start: start, end: minute(3)})
	insertReplaySegment(t, conn, raceHash, "kept.ts", 1, minute(0), "uploaded")
	insertReplaySegment(t, conn, raceHash, "omitted.ts", 2, minute(0).Add(6*time.Second), "pending")
	attemptAt := time.Now().Add(-10 * time.Minute)
	insertSourceMissingChapter(t, conn, raceHash, sourceMissingChapter{id: "racechapter", playback: "racechapterplayback0000000000001", playbackStatus: "failed",
		start: minute(0), end: minute(1), attempts: 1, startedAt: sql.NullTime{Time: attemptAt, Valid: true}, omitted: "{2}"})
	storeSegment(t, conn, raceHash, "kept.ts", attemptAt.Add(-time.Hour))
	storeSegment(t, conn, raceHash, "omitted.ts", attemptAt.Add(time.Minute))

	// A chapter whose attempt had every stored segment failed for a reason a
	// rebuild does not change, and one owning a reclaimed segment cannot be
	// rebuilt; neither is requeued, however often the pass runs.
	insertReplayRecording(t, conn, replayRecording{hash: staleHash, status: "completed", mode: fixed, start: start, end: minute(3)})
	insertReplaySegment(t, conn, staleHash, "had.ts", 1, minute(0), "uploaded")
	insertSourceMissingChapter(t, conn, staleHash, sourceMissingChapter{id: "stalechapter", start: minute(0), end: minute(1), attempts: 1,
		startedAt: sql.NullTime{Time: attemptAt, Valid: true}})
	storeSegment(t, conn, staleHash, "had.ts", attemptAt.Add(-time.Hour))
	insertReplayRecording(t, conn, replayRecording{hash: reclaimHash, status: "completed", mode: fixed, start: start, end: minute(3)})
	insertReplaySegment(t, conn, reclaimHash, "gone.ts", 1, minute(0), "reclaimed")
	insertReplaySegment(t, conn, reclaimHash, "new.ts", 2, minute(0).Add(6*time.Second), "pending")
	insertSourceMissingChapter(t, conn, reclaimHash, sourceMissingChapter{id: "reclaimchapter", start: minute(0), end: minute(1)})
	storeSegment(t, conn, reclaimHash, "new.ts", time.Now().Add(-time.Minute))

	for range 2 {
		if _, err := RepairSettledDVRs(t.Context(), 10, logging.NewLogger()); err != nil {
			t.Fatal(err)
		}
	}
	if state := chapterState(t, conn, "racechapter"); state != ChapterStateClosed {
		t.Fatalf("chapter whose left-out segment was stored during its failed attempt = %s, want closed", state)
	}
	if status, _ := readRecordingStatus(t, conn, "racechapterplayback0000000000001"); status != "finalizing" {
		t.Fatalf("requeued chapter's playback artifact = %s, want finalizing again", status)
	}
	if state := chapterState(t, conn, "stalechapter"); state != ChapterStateFailedSourceMissing {
		t.Fatalf("chapter whose attempt had its stored segments = %s, want it left failed", state)
	}
	if state := chapterState(t, conn, "reclaimchapter"); state != ChapterStateFailedSourceMissing {
		t.Fatalf("chapter owning a reclaimed segment = %s, want it left failed", state)
	}
}
