package jobs

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/DATA-DOG/go-sqlmock"
)

// slowRecoveryStore answers every S3 request after latency, the way a slow
// object store does, and records which keys it deleted.
type slowRecoveryStore struct {
	latency time.Duration
	mu      sync.Mutex
	deleted map[string]bool
	failing map[string]bool
	calls   int
}

func newSlowRecoveryStore(latency time.Duration) *slowRecoveryStore {
	return &slowRecoveryStore{latency: latency, deleted: map[string]bool{}, failing: map[string]bool{}}
}

func (s *slowRecoveryStore) wait(ctx context.Context) error {
	select {
	case <-time.After(s.latency):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *slowRecoveryStore) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	if err := s.wait(ctx); err != nil {
		return fmt.Errorf("failed to delete from S3: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failing[key] {
		return fmt.Errorf("failed to delete from S3: InternalError")
	}
	s.deleted[key] = true
	return nil
}

func (s *slowRecoveryStore) DeleteKeys(ctx context.Context, keys []string) map[string]error {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	failed := map[string]error{}
	if err := s.wait(ctx); err != nil {
		for _, key := range keys {
			failed[key] = err
		}
		return failed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range keys {
		if s.failing[key] {
			failed[key] = fmt.Errorf("failed to delete from S3: InternalError")
			continue
		}
		s.deleted[key] = true
	}
	return failed
}

func (s *slowRecoveryStore) deletedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.deleted)
}

var reclaimChapterColumns = []string{
	"chapter_id", "artifact_hash", "mode", "interval_seconds", "start_ms", "end_ms", "is_current", "state",
	"playback_artifact_hash", "playback_id", "finalize_attempts", "frozen_at", "finalize_started_at",
	"finalize_node_id", "finalize_processes_json", "last_failure_reason", "reclaim_started_at", "segment_count",
	"has_gaps", "actual_media_start_ms", "actual_media_end_ms", "created_at", "finalize_attempts_at_reset",
	"last_finalize_node_id", "last_finalize_ended_at", "source_max_sequence", "source_omitted_sequences",
}

// expectReclaimPassUpToS3Delete scripts one sweep pass over a frozen chapter
// no node holds anymore, up to the listing of the segments
// whose recovery objects must be deleted.
func expectReclaimPassUpToS3Delete(mock sqlmock.Sqlmock, segments int) {
	frozen := time.Now().Add(-5 * time.Hour)
	mock.ExpectQuery(`FROM foghorn.dvr_chapters c\s+WHERE c.state = 'frozen'`).
		WillReturnRows(sqlmock.NewRows(reclaimChapterColumns).AddRow(
			"ch-1", "dvr-1", "fixed_interval", 60, int64(0), int64(9_000_000), false, "frozen",
			nil, nil, 0, frozen, nil,
			nil, nil, nil, nil, 0,
			false, nil, nil, frozen, 0,
			nil, nil, int64(1)<<40, "{}"))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(9_000_000), int64(0), statusSetArg{want: chapterReclaimUnsettledStatuses}).
		WillReturnRows(reclaimCandidates())
	mock.ExpectExec(`UPDATE foghorn.dvr_chapters SET reclaim_started_at = NOW\(\)`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("dvr-1").WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(9_000_000), int64(0), statusSetArg{want: []string{"uploaded", "pending", "failed_upload"}}).
		WillReturnRows(reclaimCandidates())
	var pairs []string
	for i := range segments {
		pairs = append(pairs, fmt.Sprintf("seg-%05d.ts", i), fmt.Sprintf("dvr/dvr-1/seg-%05d.ts", i))
	}
	rows := reclaimCandidatesIn("deleted_local", "chapter_reclaim", pairs...)
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(9_000_000), int64(0), statusSetArg{want: []string{"deleted_local", "orphan_unreachable", "lost_local"}}).
		WillReturnRows(rows)
}

// A chapter with more recovery objects than one request-latency budget covers
// is still reclaimed in one pass: the deletes go out in multi-object batches,
// each with its own timeout, and no single deadline spans the whole chapter.
// Before the fix every object cost one request against a 30 s budget for the
// whole chapter, so a slow store never let a large chapter finish.
func TestChapterReclaimFinishesAChapterWithManyRecoveryObjectsOnASlowStore(t *testing.T) {
	mock := withControlDB(t)
	const segments = 1500
	store := newSlowRecoveryStore(25 * time.Millisecond)
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: control.GetDB(), Logger: logging.NewLogger(), S3Delete: store})

	expectReclaimPassUpToS3Delete(mock, segments)
	mock.ExpectExec(`UPDATE foghorn.dvr_segments\s+SET status = 'reclaimed'`).WillReturnResult(sqlmock.NewResult(0, 1000))
	mock.ExpectExec(`UPDATE foghorn.dvr_segments\s+SET status = 'reclaimed'`).WillReturnResult(sqlmock.NewResult(0, 500))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).WillReturnRows(reclaimCandidates())
	mock.ExpectExec(`UPDATE foghorn.dvr_chapters SET state = 'reclaimed'`).WithArgs("ch-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`WHERE c.state = 'finalized'`).
		WillReturnRows(sqlmock.NewRows([]string{"playback_artifact_hash", "node_id"}))

	s.tick()

	if got := store.deletedCount(); got != segments {
		t.Fatalf("one pass deleted %d of %d recovery objects (%d S3 requests)", got, segments, store.calls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("chapter was not reclaimed: %v", err)
	}
}

// Objects the store does not confirm keep their segment unreclaimed and so
// keep the chapter frozen; the deleted ones are recorded, so the next pass
// only retries the rest.
func TestChapterReclaimKeepsUnconfirmedObjectsForTheNextPass(t *testing.T) {
	mock := withControlDB(t)
	store := newSlowRecoveryStore(0)
	store.failing["dvr/dvr-1/seg-00001.ts"] = true
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: control.GetDB(), Logger: logging.NewLogger(), S3Delete: store})

	expectReclaimPassUpToS3Delete(mock, 3)
	mock.ExpectExec(`UPDATE foghorn.dvr_segments\s+SET status = 'reclaimed'`).
		WithArgs("dvr-1", `{"seg-00000.ts","seg-00002.ts"}`).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).WillReturnRows(reclaimCandidates("seg-00001.ts", "dvr/dvr-1/seg-00001.ts"))
	mock.ExpectQuery(`WHERE c.state = 'finalized'`).
		WillReturnRows(sqlmock.NewRows([]string{"playback_artifact_hash", "node_id"}))

	s.tick()

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
