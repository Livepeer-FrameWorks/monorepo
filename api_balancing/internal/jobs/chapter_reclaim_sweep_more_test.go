package jobs

import (
	"context"
	"database/sql"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestReadRecordingNodes lists every node that has held the recording, alive
// or not: a row recorded before segments carried their node may be on any of
// them. No row yields none, so such a row is orphaned rather than waited on.
func TestReadRecordingNodes(t *testing.T) {
	ctx := context.Background()

	t.Run("no row returns none", func(t *testing.T) {
		mockDB, mock, _ := sqlmock.New()
		defer mockDB.Close()
		mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("dvr-hash").WillReturnError(sql.ErrNoRows)
		s := &ChapterReclaimSweep{db: mockDB, logger: logging.NewLogger()}
		got, err := s.readRecordingNodes(ctx, "dvr-hash")
		if err != nil || len(got) != 0 {
			t.Fatalf("no row must return (none, nil), got (%v, %v)", got, err)
		}
	})

	t.Run("every node is returned, alive or not", func(t *testing.T) {
		mockDB, mock, _ := sqlmock.New()
		defer mockDB.Close()
		mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("dvr-hash").
			WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("dead-node").AddRow("live-node"))
		s := &ChapterReclaimSweep{db: mockDB, logger: logging.NewLogger()}
		got, err := s.readRecordingNodes(ctx, "dvr-hash")
		if err != nil || len(got) != 2 || got[0] != "dead-node" || got[1] != "live-node" {
			t.Fatalf("want both nodes, got (%v, %v)", got, err)
		}
	})
}

// TestListSegmentsAwaitingLocalDelete pins the Phase-A status filter: only
// source-side statuses (uploaded/pending/failed_upload) are listed, and a
// segment its chapter artifact holds is returned for Helmsman delete.
func TestListSegmentsAwaitingLocalDelete(t *testing.T) {
	mockDB, mock, _ := sqlmock.New()
	defer mockDB.Close()
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-hash", int64(2000), int64(1000), statusSetArg{want: []string{"uploaded", "pending", "failed_upload"}}).
		WillReturnRows(reclaimCandidates("seg-1.ts", "s3/key"))
	s := &ChapterReclaimSweep{db: mockDB, logger: logging.NewLogger()}
	got, err := s.listSegmentsAwaitingLocalDelete(context.Background(), "dvr-hash", 1000, 2000)
	if err != nil || len(got) != 1 || got[0].name != "seg-1.ts" {
		t.Fatalf("unexpected: %+v err %v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestMarkSegmentOrphanUnreachable pins the state-machine guard: the UPDATE only
// touches non-terminal source-side rows (pending/uploaded/failed_upload), so an
// already-resolved row is never re-stamped.
func TestMarkSegmentOrphanUnreachable(t *testing.T) {
	mockDB, mock, _ := sqlmock.New()
	defer mockDB.Close()
	mock.ExpectExec(`UPDATE foghorn.dvr_segments\s+SET status = 'orphan_unreachable'`).
		WithArgs("dvr-hash", "seg-1.ts").
		WillReturnResult(sqlmock.NewResult(0, 1))
	s := &ChapterReclaimSweep{db: mockDB, logger: logging.NewLogger()}
	if err := s.markSegmentOrphanUnreachable(context.Background(), "dvr-hash", "seg-1.ts"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestMarkSegmentReclaimed pins the idempotent terminal transition (COALESCE on
// deleted_local_at so a re-run doesn't clobber the original delete timestamp).
func TestMarkSegmentReclaimed(t *testing.T) {
	mockDB, mock, _ := sqlmock.New()
	defer mockDB.Close()
	mock.ExpectExec(`UPDATE foghorn.dvr_segments\s+SET status = 'reclaimed',\s+deleted_local_at = COALESCE\(deleted_local_at, NOW\(\)\)`).
		WithArgs("dvr-hash", `{"seg-1.ts"}`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	s := &ChapterReclaimSweep{db: mockDB, logger: logging.NewLogger()}
	if err := s.markSegmentsReclaimed(context.Background(), "dvr-hash", []string{"seg-1.ts"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestRetryFinalizedChapterDTSH pins the stuck-finalize recovery sweep: rows
// with no live node row (empty node_id) are skipped rather than dispatched, so a
// chapter whose node is gone isn't sent a no-op DTSH trigger.
func TestRetryFinalizedChapterDTSH(t *testing.T) {
	mockDB, mock, _ := sqlmock.New()
	defer mockDB.Close()
	mock.ExpectQuery(`FROM foghorn.dvr_chapters`).
		WillReturnRows(sqlmock.NewRows([]string{"playback_artifact_hash", "node_id"}).
			AddRow("art-1", "")) // empty node -> skipped, no control.TriggerDtshSync
	s := &ChapterReclaimSweep{db: mockDB, logger: logging.NewLogger()}
	s.retryFinalizedChapterDTSH(context.Background()) // must not panic / not dispatch
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
