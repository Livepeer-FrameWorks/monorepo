//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/lib/pq"
)

// markChapterFailedAs fails a chapter the way a node report (node set) or
// internal recovery (node empty) does.
func markChapterFailedAs(ctx context.Context, chapterID, state, reason, node string, attempt int32) (bool, error) {
	return MarkChapterFailed(ctx, logging.NewLogger(), ChapterFailure{
		ChapterID: chapterID, State: state, Reason: reason, ExpectedNode: node, ExpectedAttempt: attempt,
	})
}

// failNoPlayableRecording builds a window-chaptered recording as the live
// sweeper leaves it — a closed first chapter and an open second one — whose two
// segments never uploaded. The finalize queue fails the closed chapter for its
// lost source and finalization fails the recording with "no playable segments",
// leaving both segment rows lost_local. It returns the two chapter IDs.
func failNoPlayableRecording(t *testing.T, conn *sql.DB, hash string, start time.Time) []string {
	t.Helper()
	insertReplayRecording(t, conn, replayRecording{hash: hash, status: "recording", start: start, end: start.Add(150 * time.Second),
		mode: sql.NullString{String: ChapterModeWindowSized, Valid: true}})
	insertReplaySegment(t, conn, hash, "a.ts", 1, start, "pending")
	insertReplaySegment(t, conn, hash, "b.ts", 2, start.Add(70*time.Second), "pending")
	policy, ok, err := ReadDVRChapterPolicy(t.Context(), hash)
	if err != nil || !ok {
		t.Fatalf("chapter policy: %v, %v", ok, err)
	}
	interval := policy.EffectiveIntervalSeconds()
	intervalMs := int64(interval) * 1000
	var ids []string
	for i := range int64(2) {
		from := policy.StartedAtMs + i*intervalMs
		id, err := OpenChapterAtBoundary(t.Context(), hash, policy.Mode, interval, from, from+intervalMs)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	// The first chapter's finalize attempt ran on the node with its playback
	// artifact allocated, and the node reported its source missing.
	if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id, library_visible)
		VALUES ($1, 'vod', $2::uuid, 'finalizing', 'dvr_chapter', $3, false)`, chapterPlaybackHashForTest(hash), domainTenant, ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.dvr_chapters
		SET state = 'finalizing', finalize_node_id = 'owner', finalize_attempts = 1, playback_artifact_hash = $2 WHERE chapter_id = $1`,
		ids[0], chapterPlaybackHashForTest(hash)); err != nil {
		t.Fatal(err)
	}
	failed, err := markChapterFailedAs(t.Context(), ids[0], ChapterStateFailedSourceMissing, "chapter range has no usable source segments", "owner", 1)
	if err != nil || !failed {
		t.Fatalf("fail first chapter: %v, %v", failed, err)
	}
	res, err := FinalizeDVR(t.Context(), hash, FinalizeOptions{})
	if err != nil || res.ArtifactStatus != "failed" {
		t.Fatalf("finalize with no uploaded segment = %+v, %v; want failed", res, err)
	}
	return ids
}

func chapterPlaybackHashForTest(recordingHash string) string {
	return "pb" + recordingHash[2:]
}

func readRecordingStatus(t *testing.T, conn *sql.DB, hash string) (string, sql.NullString) {
	t.Helper()
	var status string
	var errMsg sql.NullString
	if err := conn.QueryRowContext(t.Context(), `SELECT status, error_message FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&status, &errMsg); err != nil {
		t.Fatal(err)
	}
	return status, errMsg
}

// A recording that failed because none of its segments had uploaded is
// repaired when its node later reconnects and uploads them: the node heals the
// lost_local rows, its uploaded report marks them, and the recording completes
// with its chapters queued for finalization again.
func TestFailedRecordingCompletesWhenItsSegmentsUpload_RealPG(t *testing.T) {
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

	const hash = "dvrrepairupload00000000000000001"
	start := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	chapters := failNoPlayableRecording(t, conn, hash, start)

	for _, seg := range []struct {
		name  string
		start time.Time
	}{{"a.ts", start}, {"b.ts", start.Add(70 * time.Second)}} {
		ms := seg.start.UnixMilli()
		if _, _, _, err := InsertDVRSegment(t.Context(), domainTenant, hash, seg.name, "test/"+seg.name, ms, ms+6000, 6000, false); err != nil {
			t.Fatalf("heal %s: %v", seg.name, err)
		}
	}
	storeDVRSegmentObjects(t, map[string]int64{"test/a.ts": 1000, "test/b.ts": 2000})
	batch := &dvrUploadedBatch{dvrHash: hash, nodeID: "owner", reports: []dvrUploadedReport{
		{segmentName: "a.ts", sizeBytes: 1000}, {segmentName: "b.ts", sizeBytes: 2000},
	}}
	if err := applyDVRUploadedBatch(batch, logging.NewLogger()); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(15 * time.Second)
	status, errMsg := readRecordingStatus(t, conn, hash)
	for status != "completed" && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		status, errMsg = readRecordingStatus(t, conn, hash)
	}
	if status != "completed" || errMsg.Valid {
		t.Fatalf("recording after its segments uploaded = %s (error %q), want completed with no error", status, errMsg.String)
	}
	for _, id := range chapters {
		var state string
		var reason sql.NullString
		var attempts, atReset int32
		if err := conn.QueryRowContext(t.Context(), `SELECT state, last_failure_reason, finalize_attempts, finalize_attempts_at_reset
			FROM foghorn.dvr_chapters WHERE chapter_id = $1`, id).Scan(&state, &reason, &attempts, &atReset); err != nil {
			t.Fatal(err)
		}
		if state != ChapterStateClosed || reason.Valid {
			t.Fatalf("chapter %s after repair = %s (%q), want closed for finalization", id, state, reason.String)
		}
		// The repair requeues through the operator reset's path: a fresh
		// attempt budget above the kept attempt number.
		if atReset != attempts {
			t.Fatalf("chapter %s after repair attempts=%d at_reset=%d, want a fresh budget above the kept attempts", id, attempts, atReset)
		}
	}
	if status, errMsg := readRecordingStatus(t, conn, chapterPlaybackHashForTest(hash)); status != "finalizing" || errMsg.Valid {
		t.Fatalf("first chapter's playback artifact after repair = %s (%q), want finalizing again", status, errMsg.String)
	}
}

// Repair is one guarded transition. Concurrent repairs of one recording run
// the work once and the rest return NoOp; a recording that failed for another
// reason, or whose segments are all still lost, stays failed; another tenant
// cannot repair it; an outstanding stop obligation survives the repair; and
// the repaired recording keeps the one recording.failed it already emitted.
func TestRepairFailedDVRIsOneGuardedTransition_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	prevRetry := FinalizeRetrySeconds
	FinalizeRetrySeconds = 0
	t.Cleanup(func() {
		SetDB(prev)
		FinalizeRetrySeconds = prevRetry
	})
	start := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	const (
		repaired    = "dvrrepairguard000000000000000001"
		stillLost   = "dvrrepairguard000000000000000002"
		otherReason = "dvrrepairguard000000000000000003"
	)
	for _, hash := range []string{repaired, stillLost, otherReason} {
		failNoPlayableRecording(t, conn, hash, start)
	}
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.dvr_segments SET status = 'uploaded' WHERE artifact_hash = ANY($1)`,
		pq.Array([]string{repaired, otherReason})); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.artifacts SET error_message = 'classification failed: timeout' WHERE artifact_hash = $1`, otherReason); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.artifacts
		SET dvr_start_dispatch = '{"node_id":"owner","state":"stop_pending"}' WHERE artifact_hash = $1`, repaired); err != nil {
		t.Fatal(err)
	}
	if res, err := RepairFailedDVR(t.Context(), repaired, "7a1e0000-0000-4000-8000-0000000000ff", "owner"); err != nil || !res.NoOp || res.ArtifactStatus != "failed" {
		t.Fatalf("repair under another tenant = %+v, %v; want a failed NoOp", res, err)
	}

	const callers = 4
	type outcome struct {
		res FinalizeResult
		err error
	}
	outcomes := make(chan outcome, callers)
	for range callers {
		go func() {
			res, err := RepairFailedDVR(t.Context(), repaired, domainTenant, "owner")
			outcomes <- outcome{res, err}
		}()
	}
	worked := 0
	for range callers {
		o := <-outcomes
		if o.err != nil {
			t.Fatalf("concurrent repair: %v", o.err)
		}
		if !o.res.NoOp {
			worked++
			if o.res.ArtifactStatus != "completed" || o.res.UploadedCount != 2 {
				t.Fatalf("repair result = %+v, want completed with 2 uploaded segments", o.res)
			}
		}
	}
	if worked != 1 {
		t.Fatalf("%d of %d concurrent repairs did the work, want exactly 1", worked, callers)
	}
	if status, _ := readRecordingStatus(t, conn, repaired); status != "completed" {
		t.Fatalf("repaired recording = %s, want completed", status)
	}
	var obligation sql.NullString
	if err := conn.QueryRowContext(t.Context(), `SELECT dvr_start_dispatch->>'state' FROM foghorn.artifacts WHERE artifact_hash = $1`, repaired).Scan(&obligation); err != nil {
		t.Fatal(err)
	}
	if obligation.String != "stop_pending" {
		t.Fatalf("stop obligation after repair = %q, want stop_pending kept", obligation.String)
	}
	failedEvents := 0
	for _, row := range domainRows(t, conn, "recording.failed") {
		if row.aggregateID == repaired {
			failedEvents++
		}
	}
	if failedEvents != 1 {
		t.Fatalf("repaired recording has %d recording.failed events, want its original 1", failedEvents)
	}

	for hash, want := range map[string]string{stillLost: "no playable segments", otherReason: "classification failed: timeout"} {
		res, err := RepairFailedDVR(t.Context(), hash, domainTenant, "owner")
		if err != nil || !res.NoOp || res.ArtifactStatus != "failed" {
			t.Fatalf("repair of %s = %+v, %v; want a failed NoOp", hash, res, err)
		}
		if status, errMsg := readRecordingStatus(t, conn, hash); status != "failed" || errMsg.String != want {
			t.Fatalf("%s after refused repair = %s (%q), want failed (%q)", hash, status, errMsg.String, want)
		}
	}
}

// partialRecording builds a window-chaptered recording whose first segment was
// lost and whose second one uploaded: the finalize queue fails the first
// chapter for its lost source and finalization settles the recording as
// completed_partial. It returns the two chapter IDs.
func partialRecording(t *testing.T, conn *sql.DB, hash string, start time.Time) []string {
	t.Helper()
	insertReplayRecording(t, conn, replayRecording{hash: hash, status: "recording", start: start, end: start.Add(150 * time.Second),
		mode: sql.NullString{String: ChapterModeWindowSized, Valid: true}})
	insertReplaySegment(t, conn, hash, "a.ts", 1, start, "pending")
	insertReplaySegment(t, conn, hash, "b.ts", 2, start.Add(70*time.Second), "uploaded")
	policy, ok, err := ReadDVRChapterPolicy(t.Context(), hash)
	if err != nil || !ok {
		t.Fatalf("chapter policy: %v, %v", ok, err)
	}
	interval := policy.EffectiveIntervalSeconds()
	intervalMs := int64(interval) * 1000
	var ids []string
	for i := range int64(2) {
		from := policy.StartedAtMs + i*intervalMs
		id, err := OpenChapterAtBoundary(t.Context(), hash, policy.Mode, interval, from, from+intervalMs)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id, library_visible)
		VALUES ($1, 'vod', $2::uuid, 'finalizing', 'dvr_chapter', $3, false)`, chapterPlaybackHashForTest(hash), domainTenant, ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.dvr_chapters
		SET state = 'finalizing', finalize_node_id = 'owner', finalize_attempts = 1, playback_artifact_hash = $2 WHERE chapter_id = $1`,
		ids[0], chapterPlaybackHashForTest(hash)); err != nil {
		t.Fatal(err)
	}
	failed, err := markChapterFailedAs(t.Context(), ids[0], ChapterStateFailedSourceMissing, "chapter range has no usable source segments", "owner", 1)
	if err != nil || !failed {
		t.Fatalf("fail first chapter: %v, %v", failed, err)
	}
	res, err := FinalizeDVR(t.Context(), hash, FinalizeOptions{})
	if err != nil || res.ArtifactStatus != "completed_partial" {
		t.Fatalf("finalize with one lost segment = %+v, %v; want completed_partial", res, err)
	}
	return ids
}

func repairedEvents(t *testing.T, conn *sql.DB, hash string) int {
	t.Helper()
	n := 0
	for _, row := range domainRows(t, conn, "recording.repaired") {
		if row.aggregateID == hash {
			if row.tenantID != domainTenant {
				t.Fatalf("recording.repaired for %s carries tenant %q, want %q", hash, row.tenantID, domainTenant)
			}
			n++
		}
	}
	return n
}

// A completed_partial recording whose lost segment its node later stores is
// upgraded: the node's re-offer heals the lost_local row, its uploaded report
// stores it, and with nothing missing any more the recording becomes
// completed, its source-missing chapter returns to the finalize queue and one
// recording.repaired is emitted. A duplicate re-offer and upload of the same
// segment changes nothing and emits nothing.
func TestPartialRecordingCompletesWhenItsLostSegmentIsStored_RealPG(t *testing.T) {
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

	const hash = "dvrpartialrepair0000000000000001"
	start := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	chapters := partialRecording(t, conn, hash, start)
	stopped := len(domainRows(t, conn, "recording.stopped"))

	// A re-offer after the repair finds the segment stored under a completed
	// recording and is refused as terminal, so the node drops its copy.
	storeA := func(wantOffer error) {
		t.Helper()
		ms := start.UnixMilli()
		if _, _, _, err := InsertDVRSegment(t.Context(), domainTenant, hash, "a.ts", "test/a.ts", ms, ms+6000, 6000, false); !errors.Is(err, wantOffer) {
			t.Fatalf("re-offer a.ts: %v, want %v", err, wantOffer)
		}
		storeDVRSegmentObjects(t, map[string]int64{"test/a.ts": 1000})
		batch := &dvrUploadedBatch{dvrHash: hash, nodeID: "owner", reports: []dvrUploadedReport{{segmentName: "a.ts", sizeBytes: 1000}}}
		if err := applyDVRUploadedBatch(batch, logging.NewLogger()); err != nil {
			t.Fatal(err)
		}
	}
	storeA(nil)

	deadline := time.Now().Add(15 * time.Second)
	status, errMsg := readRecordingStatus(t, conn, hash)
	for (status != "completed" || repairedEvents(t, conn, hash) == 0) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		status, errMsg = readRecordingStatus(t, conn, hash)
	}
	if status != "completed" || errMsg.Valid {
		t.Fatalf("partial recording after its lost segment was stored = %s (error %q), want completed", status, errMsg.String)
	}
	if n := repairedEvents(t, conn, hash); n != 1 {
		t.Fatalf("recording.repaired events after the repair = %d, want 1", n)
	}
	var state string
	var reason sql.NullString
	if err := conn.QueryRowContext(t.Context(), `SELECT state, last_failure_reason FROM foghorn.dvr_chapters WHERE chapter_id = $1`, chapters[0]).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != ChapterStateClosed || reason.Valid {
		t.Fatalf("source-missing chapter after repair = %s (%q), want closed for finalization", state, reason.String)
	}
	if status, errMsg := readRecordingStatus(t, conn, chapterPlaybackHashForTest(hash)); status != "finalizing" || errMsg.Valid {
		t.Fatalf("chapter playback artifact after repair = %s (%q), want finalizing again", status, errMsg.String)
	}

	storeA(ErrDVRSegmentTerminal)
	time.Sleep(500 * time.Millisecond)
	if n := repairedEvents(t, conn, hash); n != 1 {
		t.Fatalf("recording.repaired events after a duplicate store = %d, want 1", n)
	}
	if n := len(domainRows(t, conn, "recording.stopped")); n != stopped {
		t.Fatalf("recording.stopped events = %d after repair, want the %d emitted before it", n, stopped)
	}
}

// Completing a partial recording is one guarded transition. Concurrent
// repairs complete it once and emit one recording.repaired; a repeated repair
// is a NoOp. A recording still missing a segment, one left partial because its
// writer's outcome is unknown, and a repair under another tenant change
// nothing and emit nothing.
func TestRepairPartialDVRIsOneGuardedTransition_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	prevRetry := FinalizeRetrySeconds
	FinalizeRetrySeconds = 0
	t.Cleanup(func() {
		SetDB(prev)
		FinalizeRetrySeconds = prevRetry
	})
	start := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	const (
		repaired  = "dvrpartialguard00000000000000001"
		stillLost = "dvrpartialguard00000000000000002"
		handoff   = "dvrpartialguard00000000000000003"
	)
	for _, hash := range []string{repaired, stillLost, handoff} {
		partialRecording(t, conn, hash, start)
	}
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.dvr_segments SET status = 'uploaded' WHERE artifact_hash = ANY($1)`,
		pq.Array([]string{repaired, handoff})); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.artifacts SET error_message = 'recording_source_handoff_interrupted' WHERE artifact_hash = $1`, handoff); err != nil {
		t.Fatal(err)
	}
	if res, err := RepairPartialDVR(t.Context(), repaired, "7a1e0000-0000-4000-8000-0000000000ff", "owner"); err != nil || !res.NoOp || res.ArtifactStatus != "completed_partial" {
		t.Fatalf("repair under another tenant = %+v, %v; want a completed_partial NoOp", res, err)
	}

	const callers = 4
	type outcome struct {
		res FinalizeResult
		err error
	}
	outcomes := make(chan outcome, callers)
	for range callers {
		go func() {
			res, err := RepairPartialDVR(t.Context(), repaired, domainTenant, "owner")
			outcomes <- outcome{res, err}
		}()
	}
	worked := 0
	for range callers {
		o := <-outcomes
		if o.err != nil {
			t.Fatalf("concurrent repair: %v", o.err)
		}
		if !o.res.NoOp {
			worked++
		}
		if o.res.ArtifactStatus != "completed" {
			t.Fatalf("repair result = %+v, want completed", o.res)
		}
	}
	if worked != 1 {
		t.Fatalf("%d of %d concurrent repairs did the work, want exactly 1", worked, callers)
	}
	if res, err := RepairPartialDVR(t.Context(), repaired, domainTenant, "owner"); err != nil || !res.NoOp || res.ArtifactStatus != "completed" {
		t.Fatalf("repeated repair = %+v, %v; want a completed NoOp", res, err)
	}
	if n := repairedEvents(t, conn, repaired); n != 1 {
		t.Fatalf("recording.repaired events = %d, want 1", n)
	}

	for _, hash := range []string{stillLost, handoff} {
		res, err := RepairPartialDVR(t.Context(), hash, domainTenant, "owner")
		if err != nil || !res.NoOp || res.ArtifactStatus != "completed_partial" {
			t.Fatalf("repair of %s = %+v, %v; want a completed_partial NoOp", hash, res, err)
		}
		if n := repairedEvents(t, conn, hash); n != 0 {
			t.Fatalf("%s has %d recording.repaired events, want none", hash, n)
		}
	}
}

// A repair that completes a failed recording emits recording.repaired once.
func TestRepairFailedDVRToCompletedEmitsRepairedOnce_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	prevRetry := FinalizeRetrySeconds
	FinalizeRetrySeconds = 0
	t.Cleanup(func() {
		SetDB(prev)
		FinalizeRetrySeconds = prevRetry
	})
	const hash = "dvrfailedrepaired000000000000001"
	start := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	failNoPlayableRecording(t, conn, hash, start)
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.dvr_segments SET status = 'uploaded' WHERE artifact_hash = $1`, hash); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := RepairFailedDVR(t.Context(), hash, domainTenant, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	if status, _ := readRecordingStatus(t, conn, hash); status != "completed" {
		t.Fatalf("repaired recording = %s, want completed", status)
	}
	if n := repairedEvents(t, conn, hash); n != 1 {
		t.Fatalf("recording.repaired events = %d, want 1", n)
	}
}

// A settled recording whose segments reached storage without the upload
// report that repairs it stays repairable: the report arrived while the
// recording was still finalizing, before Foghorn repaired on upload, or its
// repair was lost with a restart. The settled-recording repair finds it from
// the ledger alone: the failed recording completes and requeues its chapters,
// the partial recording completes, and a failed recording with no stored
// segment stays failed.
func TestSettledRecordingWithStoredMediaIsRepairedWithoutAnUploadReport_RealPG(t *testing.T) {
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

	start := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	const failedHash = "dvrsettledrepair0000000000000001"
	const partialHash = "dvrsettledrepair0000000000000002"
	const lostHash = "dvrsettledrepair0000000000000003"
	failedChapters := failNoPlayableRecording(t, conn, failedHash, start)
	partialChapters := partialRecording(t, conn, partialHash, start)
	failNoPlayableRecording(t, conn, lostHash, start)

	// The node stored every segment, but no upload report repaired the recordings.
	for _, hash := range []string{failedHash, partialHash} {
		if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.dvr_segments
			SET status = 'uploaded', size_bytes = 1000, drop_reason = NULL WHERE artifact_hash = $1`, hash); err != nil {
			t.Fatal(err)
		}
	}

	repaired, err := RepairSettledDVRs(t.Context(), 10, logging.NewLogger())
	if err != nil {
		t.Fatal(err)
	}
	if repaired != 2 {
		t.Fatalf("settled recordings repaired = %d, want 2", repaired)
	}
	for _, hash := range []string{failedHash, partialHash} {
		if status, errMsg := readRecordingStatus(t, conn, hash); status != "completed" || errMsg.Valid {
			t.Fatalf("recording %s with all its media stored = %s (error %q), want completed", hash, status, errMsg.String)
		}
	}
	if status, errMsg := readRecordingStatus(t, conn, lostHash); status != "failed" || errMsg.String != dvrNoPlayableSegmentsReason {
		t.Fatalf("recording with no stored segment = %s (error %q), want failed with no playable segments", status, errMsg.String)
	}
	for _, id := range []string{failedChapters[0], partialChapters[0]} {
		var state string
		var reason sql.NullString
		if err := conn.QueryRowContext(t.Context(), `SELECT state, last_failure_reason FROM foghorn.dvr_chapters WHERE chapter_id = $1`, id).Scan(&state, &reason); err != nil {
			t.Fatal(err)
		}
		if state != ChapterStateClosed || reason.Valid {
			t.Fatalf("source-missing chapter %s after the repair = %s (%q), want closed for finalization", id, state, reason.String)
		}
	}

	again, err := RepairSettledDVRs(t.Context(), 10, logging.NewLogger())
	if err != nil || again != 0 {
		t.Fatalf("second repair pass = %d, %v; want nothing left to repair", again, err)
	}
}

// reclaimChapterOf marks the recording's segments reclaimed and the chapter
// that starts at the recording's start reclaimed with a ready playback
// artifact: the chapter finalized from the segments, froze, and the reclaim
// sweep then freed their S3 objects and local files.
func reclaimChapterOf(t *testing.T, conn *sql.DB, hash, tenant string, segments []string) string {
	t.Helper()
	policy, ok, err := ReadDVRChapterPolicy(t.Context(), hash)
	if err != nil || !ok {
		t.Fatalf("chapter policy: %v, %v", ok, err)
	}
	interval := policy.EffectiveIntervalSeconds()
	from := policy.StartedAtMs
	id, err := OpenChapterAtBoundary(t.Context(), hash, policy.Mode, interval, from, from+int64(interval)*1000)
	if err != nil {
		t.Fatal(err)
	}
	pb := chapterPlaybackHashForTest(hash)
	if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id, library_visible)
		VALUES ($1, 'vod', $2::uuid, 'ready', 'dvr_chapter', $3, false)`, pb, tenant, id); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.dvr_chapters
		SET state = 'reclaimed', finalize_attempts = 2, playback_artifact_hash = $2,
		    last_failure_reason = 'dispatch failed: node not connected' WHERE chapter_id = $1`, id, pb); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.dvr_segments
		SET status = 'reclaimed', drop_reason = NULL, deleted_local_at = NOW()
		WHERE artifact_hash = $1 AND segment_name = ANY($2)`, hash, pq.Array(segments)); err != nil {
		t.Fatal(err)
	}
	return id
}

func readRecordingStorage(t *testing.T, conn *sql.DB, hash string) (syncStatus, storage string) {
	t.Helper()
	if err := conn.QueryRowContext(t.Context(), `SELECT COALESCE(sync_status, ''), COALESCE(storage_location, '')
		FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&syncStatus, &storage); err != nil {
		t.Fatal(err)
	}
	return syncStatus, storage
}

// A recording whose segments were finalized into a chapter and then reclaimed
// holds its media in that chapter's playback artifact, so it is a stored
// recording. A recording that failed with no playable segments and whose
// segments reached a chapter and were reclaimed before any repair ran (the
// chapter sweeper materializes the terminal chapters of a failed recording) is
// completed by the settled-recording repair, like one whose segments are still
// uploaded. A failed recording with no segment stays failed, and another
// tenant cannot repair the recording.
func TestFailedRecordingWhoseSegmentsWereReclaimedIsRepaired_RealPG(t *testing.T) {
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

	start := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	window := sql.NullString{String: ChapterModeWindowSized, Valid: true}
	const (
		reclaimedHash = "dvrreclaimedrepair00000000000001"
		emptyHash     = "dvrreclaimedrepair00000000000002"
		otherTenant   = "7a1e0000-0000-4000-8000-0000000000fe"
	)
	insertReplayRecording(t, conn, replayRecording{hash: reclaimedHash, status: "recording", mode: window, start: start, end: start.Add(50 * time.Second)})
	segments := []string{"a.ts", "b.ts", "c.ts"}
	for i, name := range segments {
		insertReplaySegment(t, conn, reclaimedHash, name, int64(i+1), start.Add(time.Duration(i)*6*time.Second), "pending")
	}
	insertReplayRecording(t, conn, replayRecording{hash: emptyHash, status: "recording", mode: window, start: start, end: start.Add(50 * time.Second)})
	for _, hash := range []string{reclaimedHash, emptyHash} {
		if res, err := FinalizeDVR(t.Context(), hash, FinalizeOptions{}); err != nil || res.ArtifactStatus != "failed" {
			t.Fatalf("finalize %s with no uploaded segment = %+v, %v; want failed", hash, res, err)
		}
	}
	chapter := reclaimChapterOf(t, conn, reclaimedHash, domainTenant, segments)

	if res, err := RepairFailedDVR(t.Context(), reclaimedHash, otherTenant, "owner"); err != nil || !res.NoOp || res.ArtifactStatus != "failed" {
		t.Fatalf("repair under another tenant = %+v, %v; want a failed NoOp", res, err)
	}

	repaired, err := RepairSettledDVRs(t.Context(), 10, logging.NewLogger())
	if err != nil {
		t.Fatal(err)
	}
	if repaired != 1 {
		t.Fatalf("settled recordings repaired = %d, want 1", repaired)
	}
	if status, errMsg := readRecordingStatus(t, conn, reclaimedHash); status != "completed" || errMsg.Valid {
		t.Fatalf("failed recording whose segments were reclaimed into a chapter = %s (error %q), want completed", status, errMsg.String)
	}
	if syncStatus, storage := readRecordingStorage(t, conn, reclaimedHash); syncStatus != "synced" || storage != "s3" {
		t.Fatalf("repaired recording storage = sync %q location %q, want synced in s3", syncStatus, storage)
	}
	if n := repairedEvents(t, conn, reclaimedHash); n != 1 {
		t.Fatalf("recording.repaired events = %d, want 1", n)
	}
	var state string
	if err = conn.QueryRowContext(t.Context(), `SELECT state FROM foghorn.dvr_chapters WHERE chapter_id = $1`, chapter).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != ChapterStateReclaimed {
		t.Fatalf("reclaimed chapter after the repair = %s, want it left reclaimed", state)
	}
	if status, _ := readRecordingStatus(t, conn, chapterPlaybackHashForTest(reclaimedHash)); status != "ready" {
		t.Fatalf("chapter playback artifact after the repair = %s, want ready", status)
	}
	if status, errMsg := readRecordingStatus(t, conn, emptyHash); status != "failed" || errMsg.String != dvrNoPlayableSegmentsReason {
		t.Fatalf("recording with no segment = %s (error %q), want failed with no playable segments", status, errMsg.String)
	}

	again, err := RepairSettledDVRs(t.Context(), 10, logging.NewLogger())
	if err != nil || again != 0 {
		t.Fatalf("second repair pass = %d, %v; want nothing left to repair", again, err)
	}
}

// Finalization counts a reclaimed segment as stored: its media is in the
// finalized chapter that owns it. A recording whose every segment was
// reclaimed before it stopped completes, and one that also lost a segment is
// partial, instead of failing with no playable segments.
func TestRecordingWhoseSegmentsWereReclaimedBeforeStopIsStored_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	prevRetry := FinalizeRetrySeconds
	FinalizeRetrySeconds = 0
	t.Cleanup(func() {
		SetDB(prev)
		FinalizeRetrySeconds = prevRetry
	})

	start := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	window := sql.NullString{String: ChapterModeWindowSized, Valid: true}
	const (
		reclaimedHash = "dvrreclaimedstop0000000000000001"
		partialHash   = "dvrreclaimedstop0000000000000002"
	)
	for _, hash := range []string{reclaimedHash, partialHash} {
		insertReplayRecording(t, conn, replayRecording{hash: hash, status: "recording", mode: window, start: start, end: start.Add(50 * time.Second)})
		insertReplaySegment(t, conn, hash, "a.ts", 1, start, "uploaded")
		insertReplaySegment(t, conn, hash, "b.ts", 2, start.Add(6*time.Second), "uploaded")
		reclaimChapterOf(t, conn, hash, domainTenant, []string{"a.ts", "b.ts"})
	}
	insertReplaySegment(t, conn, partialHash, "c.ts", 3, start.Add(12*time.Second), "lost_local")

	for hash, want := range map[string]string{reclaimedHash: "completed", partialHash: "completed_partial"} {
		res, err := FinalizeDVR(t.Context(), hash, FinalizeOptions{})
		if err != nil || res.ArtifactStatus != want {
			t.Fatalf("finalize %s with reclaimed segments = %+v, %v; want %s", hash, res, err, want)
		}
		if status, errMsg := readRecordingStatus(t, conn, hash); status != want || errMsg.Valid {
			t.Fatalf("recording %s = %s (error %q), want %s", hash, status, errMsg.String, want)
		}
		if syncStatus, storage := readRecordingStorage(t, conn, hash); syncStatus != "synced" || storage != "s3" {
			t.Fatalf("recording %s storage = sync %q location %q, want synced in s3", hash, syncStatus, storage)
		}
	}
}
