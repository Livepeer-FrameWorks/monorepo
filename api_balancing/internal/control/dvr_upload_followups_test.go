package control

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/lib/pq"
)

// Storing a segment starts the requeue of chapters that lack it off the
// report path. That work reads the process's database pool after the report
// was answered, so whoever releases the pool (shutdown, a test's cleanup)
// waits for it first.
func TestDVRUploadFollowupFinishesBeforeItsDependenciesAreReleased(t *testing.T) {
	mock, s3, _ := setupArtifactTestDeps(t)
	s3.headObjectInfoFn = storedDVRSegmentObjects(4096)
	mock.MatchExpectationsInOrder(false)

	mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-f").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
	expectSegmentHolders(mock, "dvr-f", []string{"seg-1.ts"}, "node-1")
	mock.ExpectQuery("UPDATE foghorn.dvr_segments").
		WillReturnRows(sqlmock.NewRows([]string{"marked_segments", "parent_status"}).AddRow(1, "recording"))
	mock.ExpectQuery("SELECT COUNT\\(\\*\\)::bigint AS segment_count").WithArgs("dvr-f", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"count", "sum"}).AddRow(1, 4096))
	expectReopenReclaimedChapters(mock, "dvr-f", "tenant-1", []string{"seg-1.ts"})
	mock.ExpectQuery(`name: HasDVRChapterLackingStoredSegment`).
		WithArgs("dvr-f", pq.Array([]string{"seg-1.ts"}), ChapterReclaimFreshness.Seconds()).
		WillDelayFor(50 * time.Millisecond).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectBegin()
	mock.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`name: RequeueDVRChaptersForStoredSegments`).WithArgs("dvr-f", "", ChapterReclaimFreshness.Seconds(), "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"chapter_id", "finalize_attempts"}))
	mock.ExpectQuery(`name: RequeueSourceMissingDVRChaptersForStoredSegments`).WithArgs("dvr-f", "", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"chapter_id", "finalize_attempts"}))
	mock.ExpectCommit()

	if err := processMarkDVRSegmentUploaded(&ipcpb.MarkDVRSegmentUploaded{
		DvrHash: "dvr-f", SegmentName: "seg-1.ts", SizeBytes: 4096,
	}, "node-1", logging.NewLogger()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := WaitDVRUploadFollowups(ctx); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("the wait returned before the chapter requeue finished: %v", err)
	}
}

// A wait bounded by a deadline, as shutdown's is, returns at the deadline
// while tracked work still runs, and returns at once when nothing runs.
func TestTrackedWorkWaitIsBoundedByItsContext(t *testing.T) {
	var w trackedWork
	if err := w.Wait(context.Background()); err != nil {
		t.Fatalf("idle wait: %v", err)
	}
	release := make(chan struct{})
	w.Go(func() { <-release })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := w.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait on running work returned %v, want the deadline", err)
	}
	close(release)
	if err := w.Wait(context.Background()); err != nil {
		t.Fatalf("wait after the work returned: %v", err)
	}
}
