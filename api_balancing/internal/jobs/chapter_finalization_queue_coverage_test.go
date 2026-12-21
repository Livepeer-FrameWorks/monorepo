package jobs

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"frameworks/api_balancing/internal/control"
)

// withControlDB swaps the control package's global *sql.DB (the one
// MarkChapterFailed / ListDVRSegmentsOwnedByChapter read) for a sqlmock and
// restores the previous value on cleanup. dispatchChapter routes its terminal
// state transitions through that global, so the test must own it.
func withControlDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	prev := control.GetDB()
	control.SetDB(mockDB)
	t.Cleanup(func() {
		control.SetDB(prev)
		_ = mockDB.Close()
	})
	return mock
}

// dispatchChapter must terminal-fail a chapter as failed_permanent once it has
// burned through chapterFinalizationMaxAttempts, WITHOUT reading the parent DVR
// or segment list (those would otherwise re-attempt a doomed dispatch). The DB
// UPDATE is the only side effect, and it must target the failed_permanent state.
func TestDispatchChapter_MaxAttemptsExceeded(t *testing.T) {
	mock := withControlDB(t)

	// MarkChapterFailed is now one tx: transition the chapter (RETURNING its playback hash, NULL
	// here — no artifact allocated) then commit. Terminal state arg must be failed_permanent.
	mock.ExpectBegin()
	mock.ExpectQuery(`UPDATE foghorn\.dvr_chapters.*RETURNING playback_artifact_hash`).
		WithArgs(control.ChapterStateFailedPermanent, sqlmock.AnyArg(), "chap-maxed", int32(chapterFinalizationMaxAttempts), "").
		WillReturnRows(sqlmock.NewRows([]string{"playback_artifact_hash", "playback_ready"}).AddRow(nil, false))
	expectChapterFailedEvent(mock, "chap-maxed", "dvrhash")
	mock.ExpectCommit()

	q := &ChapterFinalizationQueue{logger: logging.NewLogger()}
	c := control.DVRChapterRow{
		ChapterID:        "chap-maxed",
		ArtifactHash:     "dvrhash",
		FinalizeAttempts: chapterFinalizationMaxAttempts,
	}

	if err := q.dispatchChapter(context.Background(), c); err != nil {
		t.Fatalf("dispatchChapter returned error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// containsArg matches a string argument that contains want.
type containsArg string

func (c containsArg) Match(v driver.Value) bool {
	s, ok := v.(string)
	return ok && strings.Contains(s, string(c))
}

// The failure that ran out a chapter's attempts stays its stored failure
// reason: an operator deciding whether a reset can help reads it from
// last_failure_reason, and the budget message alone says nothing about what
// failed (prod 2026-12-17: 28 chapters stored only "max attempts (5)
// exceeded").
func TestDispatchChapter_MaxAttemptsKeepsTheLastFailure(t *testing.T) {
	mock := withControlDB(t)
	const lastFailure = "chapter finalize readiness failed: processing stream did not boot"

	mock.ExpectBegin()
	mock.ExpectQuery(`UPDATE foghorn\.dvr_chapters.*RETURNING playback_artifact_hash`).
		WithArgs(control.ChapterStateFailedPermanent, containsArg(lastFailure), "chap-maxed", int32(chapterFinalizationMaxAttempts), "").
		WillReturnRows(sqlmock.NewRows([]string{"playback_artifact_hash", "playback_ready"}).AddRow(nil, false))
	expectChapterFailedEvent(mock, "chap-maxed", "dvrhash")
	mock.ExpectCommit()

	q := &ChapterFinalizationQueue{logger: logging.NewLogger()}
	c := control.DVRChapterRow{
		ChapterID:         "chap-maxed",
		ArtifactHash:      "dvrhash",
		FinalizeAttempts:  chapterFinalizationMaxAttempts,
		LastFailureReason: sql.NullString{String: lastFailure, Valid: true},
	}
	if err := q.dispatchChapter(context.Background(), c); err != nil {
		t.Fatalf("dispatchChapter returned error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("stored failure reason of an exhausted chapter does not keep its last failure %q: %v", lastFailure, err)
	}
}

// One attempt under the ceiling must NOT short-circuit to failed_permanent: the
// guard is >= maxAttempts. Here the chapter has attempts-1 so dispatch proceeds
// past the guard and reads the parent DVR. We make readParentDVR fail (parent
// row missing) so the test stops deterministically right after the guard,
// proving the max-attempts branch was skipped (no failed_permanent UPDATE).
func TestDispatchChapter_UnderMaxAttemptsProceedsPastGuard(t *testing.T) {
	mock := withControlDB(t)

	mockDB, qmock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer mockDB.Close()
	// readParentDVR queries foghorn.artifacts; return no rows so dispatch aborts
	// with "read parent DVR" before touching segments or marking anything failed.
	qmock.ExpectQuery(`FROM foghorn\.artifacts`).
		WithArgs("dvrhash").
		WillReturnError(sql.ErrNoRows)

	q := &ChapterFinalizationQueue{db: mockDB, logger: logging.NewLogger()}
	c := control.DVRChapterRow{
		ChapterID:        "chap-near",
		ArtifactHash:     "dvrhash",
		FinalizeAttempts: chapterFinalizationMaxAttempts - 1,
	}

	if err := q.dispatchChapter(context.Background(), c); err == nil {
		t.Fatal("expected error from readParentDVR, got nil")
	}
	// The control DB must have received NO UPDATE: the max-attempts guard did not fire.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("control DB should be untouched, but: %v", err)
	}
	if err := qmock.ExpectationsWereMet(); err != nil {
		t.Fatalf("parent DVR query unmet: %v", err)
	}
}

// A chapter whose media range owns zero segments is terminal-failed as
// failed_source_missing (there is nothing to finalize). This exercises the
// readParentDVR -> ListDVRSegmentsOwnedByChapter -> empty -> MarkChapterFailed
// chain across both the queue's own db and the control global db.
func TestDispatchChapter_NoSegmentsFailsSourceMissing(t *testing.T) {
	controlMock := withControlDB(t)

	mockDB, qmock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer mockDB.Close()

	// q.db owns the parent-DVR read; control.db owns the segment list + the
	// terminal-fail UPDATE. Point ListDVRSegmentsOwnedByChapter at controlMock.
	parentCols := []string{
		"tenant_id", "user_id", "stream_id", "stream_internal_name",
		"origin_cluster_id", "storage_cluster_id", "retention_until", "recording_node",
		"recording_active", "started_at_ms",
	}
	qmock.ExpectQuery(`FROM foghorn\.artifacts`).
		WithArgs("dvrhash").
		WillReturnRows(sqlmock.NewRows(parentCols).
			AddRow("tenant-1", "user-1", "stream-1", "stream-int", "cluster-1", "cluster-1", nil, "", false, int64(0)))

	// Segment list returns zero rows for this chapter's media range.
	segCols := []string{
		"artifact_hash", "segment_name", "sequence",
		"media_start_ms", "media_end_ms", "duration_ms",
		"size_bytes", "s3_key", "status", "drop_reason",
		"created_at", "uploaded_at", "deleted_local_at", "dropped_at", "node_id",
	}
	controlMock.ExpectQuery(`FROM foghorn\.dvr_segments`).
		WithArgs("dvrhash", int64(0), int64(10000)).
		WillReturnRows(sqlmock.NewRows(segCols))
	// Later media exists, so the chapter is a hole and is not dropped.
	controlMock.ExpectExec(`DELETE FROM foghorn\.dvr_chapters`).
		WithArgs("dvrhash", "chap-empty").
		WillReturnResult(sqlmock.NewResult(0, 0))

	// Terminal fail: failed_source_missing (tx: transition RETURNING NULL hash → commit).
	controlMock.ExpectBegin()
	controlMock.ExpectQuery(`UPDATE foghorn\.dvr_chapters.*RETURNING playback_artifact_hash`).
		WithArgs(control.ChapterStateFailedSourceMissing, sqlmock.AnyArg(), "chap-empty", int32(0), "").
		WillReturnRows(sqlmock.NewRows([]string{"playback_artifact_hash", "playback_ready"}).AddRow(nil, false))
	expectChapterFailedEvent(controlMock, "chap-empty", "dvrhash")
	controlMock.ExpectCommit()

	q := &ChapterFinalizationQueue{db: mockDB, logger: logging.NewLogger()}
	c := control.DVRChapterRow{
		ChapterID:        "chap-empty",
		ArtifactHash:     "dvrhash",
		StartMs:          0,
		EndMs:            10000,
		FinalizeAttempts: 0,
		CreatedAt:        time.Now(),
	}

	if err := q.dispatchChapter(context.Background(), c); err != nil {
		t.Fatalf("dispatchChapter returned error: %v", err)
	}
	if err := qmock.ExpectationsWereMet(); err != nil {
		t.Fatalf("parent DVR query unmet: %v", err)
	}
	if err := controlMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("control DB expectations unmet: %v", err)
	}
}

// A stopped recording's chapter that starts after its last recorded segment
// is a tail the sweeper closed while the writer outlived the publisher. It is
// dropped, not surfaced as a failed VOD.
func TestDispatchChapter_ChapterPastRecordedMediaIsDropped(t *testing.T) {
	controlMock := withControlDB(t)

	mockDB, qmock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer mockDB.Close()

	parentCols := []string{
		"tenant_id", "user_id", "stream_id", "stream_internal_name",
		"origin_cluster_id", "storage_cluster_id", "retention_until", "recording_node",
		"recording_active", "started_at_ms",
	}
	qmock.ExpectQuery(`FROM foghorn\.artifacts`).
		WithArgs("dvrhash").
		WillReturnRows(sqlmock.NewRows(parentCols).
			AddRow("tenant-1", "user-1", "stream-1", "stream-int", "cluster-1", "cluster-1", nil, "", false, int64(0)))
	segCols := []string{
		"artifact_hash", "segment_name", "sequence",
		"media_start_ms", "media_end_ms", "duration_ms",
		"size_bytes", "s3_key", "status", "drop_reason",
		"created_at", "uploaded_at", "deleted_local_at", "dropped_at", "node_id",
	}
	controlMock.ExpectQuery(`FROM foghorn\.dvr_segments`).
		WithArgs("dvrhash", int64(60000), int64(75000)).
		WillReturnRows(sqlmock.NewRows(segCols))
	controlMock.ExpectExec(`DELETE FROM foghorn\.dvr_chapters`).
		WithArgs("dvrhash", "chap-tail").
		WillReturnResult(sqlmock.NewResult(0, 1))

	q := &ChapterFinalizationQueue{db: mockDB, logger: logging.NewLogger()}
	c := control.DVRChapterRow{
		ChapterID:    "chap-tail",
		ArtifactHash: "dvrhash",
		StartMs:      60000,
		EndMs:        75000,
		CreatedAt:    time.Now(),
	}
	if err := q.dispatchChapter(context.Background(), c); err != nil {
		t.Fatalf("dispatchChapter returned error: %v", err)
	}
	if err := controlMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("control DB expectations unmet (chapter must be dropped, not failed): %v", err)
	}
}

// When buildSegmentRefs reports missing>0 (a segment that is neither local nor
// recoverable from S3 — here a reclaimed row), dispatchChapter must terminal-fail
// the chapter as failed_source_missing rather than dispatch a job with a hole in
// it. This wires the buildSegmentRefs "missing" count to the state transition.
func TestDispatchChapter_MissingSegmentsFailsSourceMissing(t *testing.T) {
	controlMock := withControlDB(t)

	mockDB, qmock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer mockDB.Close()

	parentCols := []string{
		"tenant_id", "user_id", "stream_id", "stream_internal_name",
		"origin_cluster_id", "storage_cluster_id", "retention_until", "recording_node",
		"recording_active", "started_at_ms",
	}
	qmock.ExpectQuery(`FROM foghorn\.artifacts`).
		WithArgs("dvrhash").
		WillReturnRows(sqlmock.NewRows(parentCols).
			AddRow("tenant-1", "user-1", "stream-1", "stream-int", "cluster-1", "cluster-1", nil, "", false, int64(0)))

	segCols := []string{
		"artifact_hash", "segment_name", "sequence",
		"media_start_ms", "media_end_ms", "duration_ms",
		"size_bytes", "s3_key", "status", "drop_reason",
		"created_at", "uploaded_at", "deleted_local_at", "dropped_at", "node_id",
	}
	now := time.Now()
	// A single 'reclaimed' segment: buildSegmentRefs counts it as missing and
	// attaches no recovery URL, so dispatch must fail the chapter source-missing.
	controlMock.ExpectQuery(`FROM foghorn\.dvr_segments`).
		WithArgs("dvrhash", int64(0), int64(10000)).
		WillReturnRows(sqlmock.NewRows(segCols).
			AddRow("dvrhash", "s0", int64(0), int64(0), int64(2000), int64(2000),
				nil, "", "reclaimed", nil, now, nil, nil, nil, nil))

	controlMock.ExpectBegin()
	controlMock.ExpectQuery(`UPDATE foghorn\.dvr_chapters.*RETURNING playback_artifact_hash`).
		WithArgs(control.ChapterStateFailedSourceMissing, sqlmock.AnyArg(), "chap-missing", int32(0), "").
		WillReturnRows(sqlmock.NewRows([]string{"playback_artifact_hash", "playback_ready"}).AddRow(nil, false))
	expectChapterFailedEvent(controlMock, "chap-missing", "dvrhash")
	controlMock.ExpectCommit()

	q := &ChapterFinalizationQueue{db: mockDB, logger: logging.NewLogger()}
	c := control.DVRChapterRow{
		ChapterID:        "chap-missing",
		ArtifactHash:     "dvrhash",
		StartMs:          0,
		EndMs:            10000,
		FinalizeAttempts: 0,
		CreatedAt:        now,
	}

	if err := q.dispatchChapter(context.Background(), c); err != nil {
		t.Fatalf("dispatchChapter returned error: %v", err)
	}
	if err := qmock.ExpectationsWereMet(); err != nil {
		t.Fatalf("parent DVR query unmet: %v", err)
	}
	if err := controlMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("control DB expectations unmet: %v", err)
	}
}
