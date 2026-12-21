package jobs

import (
	"context"
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"frameworks/api_balancing/internal/control"
)

// An operator reset keeps finalize_attempts and records it as the budget base:
// a reset chapter at the old ceiling must dispatch again, not fail at once.
func TestDispatchChapter_ResetChapterGetsAFreshAttemptBudget(t *testing.T) {
	mock := withControlDB(t)

	mockDB, qmock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer mockDB.Close()
	qmock.ExpectQuery(`FROM foghorn\.artifacts`).
		WithArgs("dvrhash").
		WillReturnError(sql.ErrNoRows)

	q := &ChapterFinalizationQueue{db: mockDB, logger: logging.NewLogger()}
	c := control.DVRChapterRow{
		ChapterID:               "chap-reset",
		ArtifactHash:            "dvrhash",
		FinalizeAttempts:        chapterFinalizationMaxAttempts,
		FinalizeAttemptsAtReset: chapterFinalizationMaxAttempts,
	}
	if err := q.dispatchChapter(context.Background(), c); err == nil {
		t.Fatal("expected the parent DVR read error after the attempt guard, got nil")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("reset chapter was failed on its pre-reset attempts: %v", err)
	}
	if err := qmock.ExpectationsWereMet(); err != nil {
		t.Fatalf("parent DVR query unmet: %v", err)
	}
}

// The budget after a reset is the same size as the first one, and the
// terminal transition is fenced on the real attempt number.
func TestDispatchChapter_ResetChapterExhaustsItsNewBudget(t *testing.T) {
	mock := withControlDB(t)
	attempts := int32(2 * chapterFinalizationMaxAttempts)

	mock.ExpectBegin()
	mock.ExpectQuery(`UPDATE foghorn\.dvr_chapters.*RETURNING playback_artifact_hash`).
		WithArgs(control.ChapterStateFailedPermanent, sqlmock.AnyArg(), "chap-reset", attempts, "").
		WillReturnRows(sqlmock.NewRows([]string{"playback_artifact_hash", "playback_ready"}).AddRow(nil, false))
	expectChapterFailedEvent(mock, "chap-reset", "dvrhash")
	mock.ExpectCommit()

	q := &ChapterFinalizationQueue{logger: logging.NewLogger()}
	c := control.DVRChapterRow{
		ChapterID:               "chap-reset",
		ArtifactHash:            "dvrhash",
		FinalizeAttempts:        attempts,
		FinalizeAttemptsAtReset: chapterFinalizationMaxAttempts,
	}
	if err := q.dispatchChapter(context.Background(), c); err != nil {
		t.Fatalf("dispatchChapter returned error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
