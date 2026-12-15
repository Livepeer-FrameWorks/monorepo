package control

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
)

func segmentRowCols() []string {
	return []string{
		"artifact_hash", "segment_name", "sequence",
		"media_start_ms", "media_end_ms", "duration_ms",
		"size_bytes", "s3_key", "status", "drop_reason",
		"created_at", "uploaded_at", "deleted_local_at", "dropped_at", "node_id",
	}
}

func sampleSegmentRow() *sqlmock.Rows {
	return sqlmock.NewRows(segmentRowCols()).AddRow(
		"art-1", "seg-1", int64(1),
		int64(0), int64(6000), int64(6000),
		int64(2048), "s3://bucket/seg-1", "uploaded", nil,
		time.Unix(1700000000, 0), nil, nil, nil, nil,
	)
}

// MarkDVRSegmentUploaded flips a pending/failed_upload row to uploaded with its
// size, gated on the source states so a duplicate ack can't regress a later state,
// and moves a still-pending parent to this cell's S3 (local cluster + backend).
func TestMarkDVRSegmentUploaded(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	prevLocal := localClusterID
	SetLocalClusterID("cluster-eu")
	t.Cleanup(func() { SetLocalClusterID(prevLocal) })
	mock.ExpectExec(`UPDATE foghorn.dvr_segments\s+SET status = 'uploaded', size_bytes = \$3, uploaded_at = NOW\(\),\s+drop_reason = NULL, dropped_at = NULL\s+WHERE foghorn.dvr_segments.artifact_hash = \$4 AND segment_name = \$5\s+AND \(status IN \('pending', 'failed_upload'\) OR \(status = 'lost_local' AND drop_reason = 'upload_unfinished'\)\).*UPDATE foghorn.artifacts AS parent\s+SET storage_location = 's3', sync_status = 'in_progress'`).
		WithArgs("cluster-eu", localBackendFingerprint(), int64(2048), "art-1", "seg-1", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := MarkDVRSegmentUploaded(context.Background(), "tenant-1", "art-1", "seg-1", 2048); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// DVRSegmentProgress aggregates live (non-lost/reclaimed) segments into a count
// and total bytes for the finalization queue's progress view.
func TestDVRSegmentProgress(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	mock.ExpectQuery(`SELECT COUNT\(\*\)::bigint AS segment_count, COALESCE\(SUM\(size_bytes\), 0\)::bigint AS size_bytes\s+FROM foghorn.dvr_segments\s+WHERE foghorn.dvr_segments.artifact_hash = \$1\s+AND status NOT IN \('lost_local', 'reclaimed'\)\s+AND EXISTS`).
		WithArgs("art-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"count", "sum"}).AddRow(int64(3), int64(9000)))
	count, size, err := DVRSegmentProgress(context.Background(), "tenant-1", "art-1")
	if err != nil || count != 3 || size != 9000 {
		t.Fatalf("got (%d,%d,%v), want (3,9000,nil)", count, size, err)
	}
}

// markDVRSegmentsDropped transitions every named row that was uploaded to
// deleted_local in one tenant-scoped statement.
func TestMarkDVRSegmentsDropped_ExistingUploadedRows(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	mock.ExpectExec(`UPDATE foghorn.dvr_segments\s+SET status = \$1::text,\s+drop_reason = \$2::text.*WHERE foghorn.dvr_segments.artifact_hash = \$4\s+AND segment_name = ANY\(\$5::text\[\]\)\s+AND \(status NOT IN \('deleted_local', 'lost_local', 'reclaimed'\)`).
		WithArgs("deleted_local", "evicted", true, "art-1", pq.Array([]string{"seg-1", "seg-2"}), "node-1", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 2))
	if changed, err := markDVRSegmentsDropped(context.Background(), db, "tenant-1", "art-1", []string{"seg-1", "seg-2"}, "evicted", "node-1", true); err != nil || changed != 2 {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A node's report that a segment never uploaded is gone proves a loss that
// FinalizeDVR only presumed (lost_local, upload_unfinished): the statement must
// still change such a row, while leaving every other terminal row alone.
func TestMarkDVRSegmentsDropped_ProvesPresumedLoss(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	mock.ExpectExec(`AND \(status NOT IN \('deleted_local', 'lost_local', 'reclaimed'\)\s+OR \(NOT \$3::boolean AND status = 'lost_local' AND drop_reason = 'upload_unfinished'\)\)`).
		WithArgs("lost_local", "missing_pre_upload", false, "art-1", pq.Array([]string{"seg-1"}), "node-1", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	if changed, err := markDVRSegmentsDropped(context.Background(), db, "tenant-1", "art-1", []string{"seg-1"}, "missing_pre_upload", "node-1", false); err != nil || changed != 1 {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// ListEvictableDVRSegments returns uploaded segment names past the window with no
// live chapter still covering them. A non-positive window short-circuits to no
// candidates (eviction disabled).
func TestListEvictableDVRSegments(t *testing.T) {
	t.Run("window disabled returns nothing", func(t *testing.T) {
		setupArtifactTestDeps(t)
		out, err := ListEvictableDVRSegments(context.Background(), "tenant-1", "art-1", 0, 10)
		if err != nil || out != nil {
			t.Fatalf("got (%v,%v), want (nil,nil)", out, err)
		}
	})
	t.Run("returns evictable names", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		mock.ExpectQuery(`SELECT s.segment_name\s+FROM foghorn.dvr_segments s\s+WHERE s.artifact_hash = \$1\s+AND s.status = 'uploaded'`).
			WithArgs("art-1", sqlmock.AnyArg(), 100, "tenant-1").
			WillReturnRows(sqlmock.NewRows([]string{"segment_name"}).AddRow("seg-1").AddRow("seg-2"))
		out, err := ListEvictableDVRSegments(context.Background(), "tenant-1", "art-1", 60, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != 2 || out[0] != "seg-1" {
			t.Fatalf("got %v", out)
		}
	})
}

// ListPendingDVRSegments returns pending/failed_upload rows older than the cutoff,
// scanned through scanDVRSegmentRows.
func TestListPendingDVRSegments(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	mock.ExpectQuery(`FROM foghorn.dvr_segments\s+WHERE artifact_hash = \$1\s+AND status IN \('pending', 'failed_upload'\)\s+AND created_at <= \$2`).
		WithArgs("art-1", sqlmock.AnyArg(), 500).
		WillReturnRows(sampleSegmentRow())
	out, err := ListPendingDVRSegments(context.Background(), "art-1", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].SegmentName != "seg-1" || out[0].SizeBytes.Int64 != 2048 {
		t.Fatalf("got %+v", out)
	}
}

// ListDVRSegmentsOwnedByChapter returns rows whose media_start_ms falls in
// [startMs, endMs) — the start-of-segment ownership rule.
func TestListDVRSegmentsOwnedByChapter(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	mock.ExpectQuery(`FROM foghorn.dvr_segments\s+WHERE artifact_hash = \$1\s+AND media_start_ms >= \$2\s+AND media_start_ms <  \$3`).
		WithArgs("art-1", int64(0), int64(6000)).
		WillReturnRows(sampleSegmentRow())
	out, err := ListDVRSegmentsOwnedByChapter(context.Background(), "art-1", 0, 6000)
	if err != nil || len(out) != 1 {
		t.Fatalf("got (%+v,%v)", out, err)
	}
}

// ListDVRSegmentsForRange overlaps [startMs,endMs); the (0,0) form returns all
// segments for the artifact (admin path).
func TestListDVRSegmentsForRange(t *testing.T) {
	t.Run("bounded range", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		mock.ExpectQuery(`FROM foghorn.dvr_segments\s+WHERE artifact_hash = \$1\s+AND media_start_ms < \$3\s+AND media_end_ms > \$2`).
			WithArgs("art-1", int64(1000), int64(5000)).
			WillReturnRows(sampleSegmentRow())
		out, err := ListDVRSegmentsForRange(context.Background(), "art-1", 1000, 5000)
		if err != nil || len(out) != 1 {
			t.Fatalf("got (%+v,%v)", out, err)
		}
	})
	t.Run("unbounded all-rows form", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		mock.ExpectQuery(`FROM foghorn.dvr_segments\s+WHERE artifact_hash = \$1\s+ORDER BY media_start_ms ASC`).
			WithArgs("art-1").
			WillReturnRows(sampleSegmentRow())
		out, err := ListDVRSegmentsForRange(context.Background(), "art-1", 0, 0)
		if err != nil || len(out) != 1 {
			t.Fatalf("got (%+v,%v)", out, err)
		}
	})
}

// LookupDVRSegmentsByName fetches rows for a bounded name list via unnest; an
// empty list short-circuits without a query.
func TestLookupDVRSegmentsByName(t *testing.T) {
	t.Run("empty list short-circuits", func(t *testing.T) {
		setupArtifactTestDeps(t)
		out, err := LookupDVRSegmentsByName(context.Background(), "tenant-1", "art-1", nil)
		if err != nil || out != nil {
			t.Fatalf("got (%v,%v), want (nil,nil)", out, err)
		}
	})
	t.Run("returns matching rows", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		mock.ExpectQuery(`FROM foghorn.dvr_segments\s+WHERE foghorn.dvr_segments.artifact_hash = \$1\s+AND segment_name = ANY\(\$2::text\[\]\)\s+AND EXISTS`).
			WithArgs("art-1", pq.StringArray([]string{"seg-1"}), "tenant-1").
			WillReturnRows(sampleSegmentRow())
		out, err := LookupDVRSegmentsByName(context.Background(), "tenant-1", "art-1", []string{"seg-1"})
		if err != nil || len(out) != 1 {
			t.Fatalf("got (%+v,%v)", out, err)
		}
	})
}

// MarkRemainingDVRSegmentsLost reclassifies the still-pending tail to lost_local
// at finalization and returns how many rows it drew the line under.
func TestMarkRemainingDVRSegmentsLost(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	mock.ExpectExec(`UPDATE foghorn.dvr_segments\s+SET status = 'lost_local',\s+drop_reason = \$2.*WHERE artifact_hash = \$1\s+AND status IN \('pending', 'failed_upload'\)`).
		WithArgs("art-1", "finalization window closed").
		WillReturnResult(sqlmock.NewResult(0, 4))
	n, err := MarkRemainingDVRSegmentsLost(context.Background(), "art-1", "finalization window closed")
	if err != nil || n != 4 {
		t.Fatalf("got (%d,%v), want (4,nil)", n, err)
	}
}

// Segment repo entry points fail closed with ErrConnDone on a nil DB handle.
func TestSegmentRepo_NilDBGuards(t *testing.T) {
	prev := db
	db = nil
	t.Cleanup(func() { db = prev })
	ctx := context.Background()

	if err := MarkDVRSegmentUploaded(ctx, "t", "a", "s", 1); !errors.Is(err, sql.ErrConnDone) {
		t.Errorf("MarkDVRSegmentUploaded nil db = %v", err)
	}
	if _, _, err := DVRSegmentProgress(ctx, "t", "a"); !errors.Is(err, sql.ErrConnDone) {
		t.Errorf("DVRSegmentProgress nil db = %v", err)
	}
	if _, err := recordLostDVRSegment(ctx, nil, "t", "a", "s", "r", "n", 0, 0, 0, 0); !errors.Is(err, sql.ErrConnDone) {
		t.Errorf("recordLostDVRSegment nil db = %v", err)
	}
	if _, err := ListPendingDVRSegments(ctx, "a", time.Hour, 10); !errors.Is(err, sql.ErrConnDone) {
		t.Errorf("ListPendingDVRSegments nil db = %v", err)
	}
	if _, err := MarkRemainingDVRSegmentsLost(ctx, "a", "r"); !errors.Is(err, sql.ErrConnDone) {
		t.Errorf("MarkRemainingDVRSegmentsLost nil db = %v", err)
	}
}
