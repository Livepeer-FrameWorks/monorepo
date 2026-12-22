package control

import (
	"context"
	"slices"
	"testing"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
)

// `frameworks cluster diagnose dvr --reset-failed-chapters` calls the reset with an operator
// session, so the service-token interceptor must let a JWT reach the handler,
// which admits only platform operators.
func TestFailedChapterResetAcceptsAJWT(t *testing.T) {
	if !slices.Contains(jwtCapableMethods(), foghornpb.DVRControlService_ResetFailedDVRChapters_FullMethodName) {
		t.Fatalf("%s is service-token only; operator sessions cannot reach it", foghornpb.DVRControlService_ResetFailedDVRChapters_FullMethodName)
	}
}

// A stored segment that no finalized chapter lacks requeues nothing and takes
// no chapter mutation lock.
func TestRefinalizeChaptersForStoredSegments_NothingLackingTakesNoLock(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	expectReopenReclaimedChapters(mock, "dvr-1", "tenant-1", []string{"seg-1"})
	mock.ExpectQuery(`name: HasDVRChapterLackingStoredSegment`).
		WithArgs("dvr-1", pq.Array([]string{"seg-1"}), ChapterReclaimFreshness.Seconds()).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	got, err := RefinalizeChaptersForStoredSegments(context.Background(), "tenant-1", "dvr-1", "", []string{"seg-1"})
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v err %v, want nothing requeued", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A segment a finalized chapter lacks reaching storage sends that chapter back
// to closed under the recording's chapter mutation lock, so the queue builds a
// new version of its artifact that holds the segment.
func TestRefinalizeChaptersForStoredSegments_RequeuesLackingChapter(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	expectReopenReclaimedChapters(mock, "dvr-1", "tenant-1", []string{"seg-1"})
	mock.ExpectQuery(`name: HasDVRChapterLackingStoredSegment`).
		WithArgs("dvr-1", pq.Array([]string{"seg-1"}), ChapterReclaimFreshness.Seconds()).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectBegin()
	mock.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`name: RequeueDVRChaptersForStoredSegments`).WithArgs("dvr-1", "", ChapterReclaimFreshness.Seconds(), "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"chapter_id", "finalize_attempts"}).AddRow("ch-1", int32(1)))
	mock.ExpectQuery(`name: RequeueSourceMissingDVRChaptersForStoredSegments`).WithArgs("dvr-1", "", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"chapter_id", "finalize_attempts"}))
	mock.ExpectCommit()
	got, err := RefinalizeChaptersForStoredSegments(context.Background(), "tenant-1", "dvr-1", "", []string{"seg-1"})
	if err != nil || len(got) != 1 || got[0].ChapterID != "ch-1" {
		t.Fatalf("got %v err %v, want ch-1 requeued", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// expectReopenReclaimedChapters expects the reopen of reclaimed chapters that
// own one of the named segments, reopening none.
func expectReopenReclaimedChapters(mock sqlmock.Sqlmock, dvrHash, tenantID string, names []string, reopened ...string) {
	rows := sqlmock.NewRows([]string{"chapter_id"})
	for _, id := range reopened {
		rows.AddRow(id)
	}
	mock.ExpectQuery(`name: ReopenReclaimedDVRChaptersOwningSegments`).
		WithArgs(dvrHash, tenantID, pq.Array(names)).WillReturnRows(rows)
}

// A segment stored again after its chapter was reclaimed (a late upload of a
// row reclaim recorded without deleting its copies) returns that chapter to
// 'frozen' before anything else: reclaim then deletes the segment again if the
// artifact holds it, or the chapter is finalized again with it. A reclaimed
// chapter was never considered, so the segment stayed in storage with no pass
// to remove it or to build it into the chapter.
func TestRefinalizeChaptersForStoredSegments_ReopensAReclaimedChapter(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	expectReopenReclaimedChapters(mock, "dvr-1", "tenant-1", []string{"seg-9"}, "ch-1")
	mock.ExpectQuery(`name: HasDVRChapterLackingStoredSegment`).
		WithArgs("dvr-1", pq.Array([]string{"seg-9"}), ChapterReclaimFreshness.Seconds()).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	if _, err := RefinalizeChaptersForStoredSegments(context.Background(), "tenant-1", "dvr-1", "", []string{"seg-9"}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
