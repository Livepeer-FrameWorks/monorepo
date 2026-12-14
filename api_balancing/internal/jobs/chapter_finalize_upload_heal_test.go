package jobs

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/DATA-DOG/go-sqlmock"
)

// A stopped recording whose last segments FinalizeDVR recorded lost because
// their uploads had not finished, while the recording node still holds them,
// must not finalize a chapter that silently ends before them.
func TestDispatchChapter_WaitsForUnuploadedSegmentsTheNodeStillHolds(t *testing.T) {
	controlMock := withControlDB(t)
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	sm := state.DefaultManager()
	sm.TouchNode("node-1", true)
	setNodeProcessing(sm, "node-1", true, 4, 0)
	prevPresign := presignArtifactGET
	t.Cleanup(func() { presignArtifactGET = prevPresign })
	presignArtifactGET = func(_ context.Context, key string) (string, error) { return "https://s3.example/" + key, nil }

	mockDB, qmock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer mockDB.Close()
	parentCols := []string{
		"tenant_id", "user_id", "stream_id", "stream_internal_name",
		"origin_cluster_id", "storage_cluster_id", "retention_until", "recording_node",
		"recording_active", "started_at_ms",
	}
	qmock.ExpectQuery(`FROM foghorn\.artifacts`).WithArgs("dvrhash").
		WillReturnRows(sqlmock.NewRows(parentCols).
			AddRow("tenant-1", "user-1", "stream-1", "stream-int", "cluster-1", "cluster-1", nil, "node-1", false, int64(0)))

	end := time.Now().Add(-time.Minute).UnixMilli()
	start := end - 4000
	segCols := []string{
		"artifact_hash", "segment_name", "sequence",
		"media_start_ms", "media_end_ms", "duration_ms",
		"size_bytes", "s3_key", "status", "drop_reason",
		"created_at", "uploaded_at", "deleted_local_at", "dropped_at",
	}
	now := time.Now()
	controlMock.ExpectQuery(`FROM foghorn\.dvr_segments`).WithArgs("dvrhash", start, end).
		WillReturnRows(sqlmock.NewRows(segCols).
			AddRow("dvrhash", "s0", int64(0), start, start+2000, int64(2000), nil, "k0", "uploaded", nil, now, now, nil, nil).
			AddRow("dvrhash", "s1", int64(1), start+2000, end, int64(2000), nil, "k1", "lost_local", control.DVRSegmentDropUploadUnfinished, now, nil, nil, now))

	q := &ChapterFinalizationQueue{db: mockDB, logger: logging.NewLogger()}
	c := control.DVRChapterRow{ChapterID: "chap-1", ArtifactHash: "dvrhash", StartMs: start, EndMs: end, CreatedAt: now}
	if err := q.dispatchChapter(context.Background(), c); err != nil {
		t.Fatalf("dispatchChapter went on to dispatch a chapter without s1: %v", err)
	}
	if err := qmock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if err := controlMock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestHasUnuploadedLostSegment(t *testing.T) {
	rows := func(status, reason string) []control.DVRSegmentRow {
		return []control.DVRSegmentRow{
			{SegmentName: "s0", Status: "uploaded"},
			{SegmentName: "s1", Status: status, DropReason: sql.NullString{String: reason, Valid: reason != ""}},
		}
	}
	if !hasUnuploadedLostSegment(rows("lost_local", control.DVRSegmentDropUploadUnfinished)) {
		t.Fatal("a segment FinalizeDVR recorded lost before upload must hold the chapter")
	}
	if hasUnuploadedLostSegment(rows("lost_local", "disk_pressure")) {
		t.Fatal("a segment the node reported gone must not hold the chapter")
	}
	if hasUnuploadedLostSegment(rows("pending", "")) {
		t.Fatal("a pending segment is a local source, not a reason to wait")
	}
}
