package jobs

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/DATA-DOG/go-sqlmock"
)

type statusSetArg struct {
	want []string
}

func (a statusSetArg) Match(v driver.Value) bool {
	got := fmt.Sprint(v)
	for _, status := range a.want {
		if !strings.Contains(got, status) {
			return false
		}
	}
	return true
}

// reclaimCandidateColumns is the projection of ListReclaimableDVRSegments.
var reclaimCandidateColumns = []string{
	"segment_name", "s3_key", "sequence", "media_start_ms", "media_end_ms", "created_at",
	"status", "drop_reason",
	"overlapping_chapters_done", "owner_chapter_id", "owner_state", "owner_media_start_ms", "owner_media_end_ms",
	"owner_source_max_sequence", "owner_source_omitted_sequences", "owner_finalize_started_at", "owner_media_unrecorded", "node_id",
}

// reclaimCandidates returns ListReclaimableDVRSegments rows for the named
// segments, each uploaded and owned by a frozen chapter whose artifact holds it.
func reclaimCandidates(nameKeyPairs ...string) *sqlmock.Rows {
	return reclaimCandidatesIn("uploaded", "", nameKeyPairs...)
}

// reclaimCandidatesIn is reclaimCandidates for rows in the given status and
// drop reason.
func reclaimCandidatesIn(status, dropReason string, nameKeyPairs ...string) *sqlmock.Rows {
	rows := sqlmock.NewRows(reclaimCandidateColumns)
	for i := 0; i+1 < len(nameKeyPairs); i += 2 {
		start := int64(i/2) * 2000
		rows.AddRow(nameKeyPairs[i], nameKeyPairs[i+1], int64(i/2), start, start+2000, time.Unix(0, 0),
			status, dropReason, true, "chap-1", "frozen", int64(0), int64(1)<<50, int64(1)<<40, "{}", nil, false, "")
	}
	return rows
}

func TestChapterReclaimSweep_S3DeleteIncludesLostLocal(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer mockDB.Close()

	s := &ChapterReclaimSweep{db: mockDB, logger: logging.NewLogger()}
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-hash", int64(2000), int64(1000), statusSetArg{want: []string{"deleted_local", "orphan_unreachable", "lost_local"}}).
		WillReturnRows(reclaimCandidatesIn("lost_local", "disk_pressure", "seg-1.ts", "s3/key"))

	rows, err := s.listSegmentsAwaitingS3Delete(context.Background(), "dvr-hash", 1000, 2000)
	if err != nil {
		t.Fatalf("listSegmentsAwaitingS3Delete() error = %v", err)
	}
	if len(rows) != 1 || rows[0].name != "seg-1.ts" || rows[0].s3Key != "s3/key" {
		t.Fatalf("unexpected rows: %+v", rows)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Phase B records a segment reclaimed, the claim that both its copies are
// gone. A segment FinalizeDVR only presumed lost (upload_unfinished) may still
// be on its node, which may still upload it, and one the recording's retention
// settled says nothing about the node's disk: neither is listed for Phase B.
// The presumed loss is listed for Phase A, which deletes the node's copy first.
// Prod 2026-12: DVR 20261210153911076e9fc4489e7ff9 had every row reclaimed
// while edge-us-1 still held the files and 73 of their objects were in S3.
func TestChapterReclaimDeletesAPresumedLossOnItsNodeBeforeStorage(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer mockDB.Close()
	s := &ChapterReclaimSweep{db: mockDB, logger: logging.NewLogger()}

	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-hash", int64(2000), int64(1000), statusSetArg{want: []string{"deleted_local", "orphan_unreachable", "lost_local"}}).
		WillReturnRows(reclaimCandidatesIn("lost_local", "upload_unfinished", "presumed.ts", "s3/presumed"))
	phaseB, err := s.listSegmentsAwaitingS3Delete(context.Background(), "dvr-hash", 1000, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if len(phaseB) != 0 {
		t.Fatalf("Phase B lists a segment presumed lost before its node deleted it: %+v", phaseB)
	}

	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-hash", int64(2000), int64(1000), statusSetArg{want: []string{"deleted_local", "orphan_unreachable", "lost_local"}}).
		WillReturnRows(reclaimCandidatesIn("lost_local", "retention_expired", "expired.ts", "s3/expired"))
	phaseB, err = s.listSegmentsAwaitingS3Delete(context.Background(), "dvr-hash", 1000, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if len(phaseB) != 0 {
		t.Fatalf("Phase B lists a segment the recording's retention settled: %+v", phaseB)
	}

	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-hash", int64(2000), int64(1000), statusSetArg{want: []string{"uploaded", "pending", "failed_upload", "lost_local"}}).
		WillReturnRows(reclaimCandidatesIn("lost_local", "upload_unfinished", "presumed.ts", "s3/presumed"))
	phaseA, err := s.listSegmentsAwaitingLocalDelete(context.Background(), "dvr-hash", 1000, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if len(phaseA) != 1 || phaseA[0].name != "presumed.ts" {
		t.Fatalf("Phase A must order the presumed loss deleted on its node, got %+v", phaseA)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestChapterReclaimSweep_RangeCompleteWaitsForLostLocalS3Delete(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer mockDB.Close()

	s := &ChapterReclaimSweep{db: mockDB, logger: logging.NewLogger()}
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-hash", int64(2000), int64(1000), statusSetArg{want: []string{"lost_local", "deleted_local", "pending"}}).
		WillReturnRows(reclaimCandidates("seg-1.ts", "s3/key"))

	err = s.markReclaimedIfRangeComplete(context.Background(), control.DVRChapterRow{
		ChapterID:    "chap-1",
		ArtifactHash: "dvr-hash",
		StartMs:      1000,
		EndMs:        2000,
	})
	if err != nil {
		t.Fatalf("markReclaimedIfRangeComplete() error = %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
