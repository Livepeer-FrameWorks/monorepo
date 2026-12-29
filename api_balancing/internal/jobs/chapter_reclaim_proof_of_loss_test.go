package jobs

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/DATA-DOG/go-sqlmock"
)

// reclaimSegment is one ListReclaimableDVRSegments row of a frozen chapter
// ch-1 whose artifact spans [0, 9000) through sequence 2 and left out
// sequence 1.
type reclaimSegment struct {
	name, status, dropReason string
	sequence                 int64
}

func omittedChapterRows(segments ...reclaimSegment) *sqlmock.Rows {
	rows := sqlmock.NewRows(reclaimCandidateColumns)
	for _, seg := range segments {
		start := seg.sequence * 3000
		rows.AddRow(seg.name, "dvr/"+seg.name, seg.sequence, start, start+3000, time.Unix(0, 0),
			seg.status, seg.dropReason, true, "ch-1", "frozen", int64(0), int64(9000), int64(2), "{1}", nil, false, "")
	}
	return rows
}

var reclaimParentCols = []string{
	"tenant_id", "user_id", "stream_id", "stream_internal_name",
	"origin_cluster_id", "storage_cluster_id", "retention_until", "recording_node",
	"recording_active", "started_at_ms",
}

func reclaimParentRow(recordingNode string) *sqlmock.Rows {
	return sqlmock.NewRows(reclaimParentCols).
		AddRow("tenant-1", "user-1", "stream-1", "stream-int", "cluster-1", "cluster-1", nil, recordingNode, false, int64(0))
}

func newProofOfLossReclaim(t *testing.T) (*ChapterReclaimSweep, sqlmock.Sqlmock, *recordingDeleter, *[]string, control.DVRChapterRow) {
	t.Helper()
	mock := withControlDB(t)
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	store := &recordingDeleter{}
	var ordered []string
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: control.GetDB(), Logger: logging.NewLogger(), S3Delete: store})
	s.sendReclaim = func(_ string, req *ipcpb.ReclaimDVRSegment) error {
		ordered = append(ordered, req.GetSegmentNames()...)
		return nil
	}
	c := control.DVRChapterRow{ChapterID: "ch-1", ArtifactHash: "dvr-1", StartMs: 0, EndMs: 9000, State: "frozen",
		SourceMaxSequence: sql.NullInt64{Int64: 1 << 40, Valid: true}, FrozenAt: sql.NullTime{Time: time.Now().Add(-5 * time.Hour), Valid: true}}
	return s, mock, store, &ordered, c
}

// A recording node removed from its cluster takes its local files with it, so
// reclaim marks the segments orphan_unreachable and deletes their recovery
// objects. That may only happen to segments the chapter artifact holds: the
// stored segment the dispatch left out stays in S3, its only copy.
func TestChapterReclaim_RemovedNodeOrphansOnlySegmentsTheArtifactHolds(t *testing.T) {
	withNodeMembership(t, control.NodeMembershipRemoved)
	s, mock, store, ordered, c := newProofOfLossReclaim(t)
	held0 := reclaimSegment{"in-0.ts", "uploaded", "", 0}
	omitted := reclaimSegment{"omitted-1.ts", "uploaded", "", 1}
	held2 := reclaimSegment{"in-2.ts", "uploaded", "", 2}

	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(9000), int64(0), statusSetArg{want: chapterReclaimUnsettledStatuses}).
		WillReturnRows(omittedChapterRows(held0, omitted, held2))
	mock.ExpectQuery(`FROM foghorn\.artifacts a`).WithArgs("dvr-1").WillReturnRows(reclaimParentRow("node-1"))
	// The playback artifact is not ready, so the chapter cannot finalize
	// again; reclaim goes on with what the artifact holds.
	mock.ExpectBegin()
	mock.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`UPDATE foghorn\.dvr_chapters`).WithArgs("dvr-1", "ch-1", control.ChapterReclaimFreshness.Seconds(), "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"chapter_id", "finalize_attempts"}))
	mock.ExpectQuery(`name: RequeueSourceMissingDVRChaptersForStoredSegments`).WithArgs("dvr-1", "ch-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"chapter_id", "finalize_attempts"}))
	mock.ExpectCommit()
	mock.ExpectExec(`UPDATE foghorn.dvr_chapters SET reclaim_started_at = NOW\(\)`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("dvr-1").
		WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("node-1"))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(9000), int64(0), statusSetArg{want: []string{"uploaded", "pending", "failed_upload"}}).
		WillReturnRows(omittedChapterRows(held0, omitted, held2))
	mock.ExpectExec(`SET status = 'orphan_unreachable'`).WithArgs("dvr-1", "in-0.ts").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`SET status = 'orphan_unreachable'`).WithArgs("dvr-1", "in-2.ts").WillReturnResult(sqlmock.NewResult(0, 1))
	// Even a ledger that shows the left-out segment orphaned must not get its
	// recovery object deleted.
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(9000), int64(0), statusSetArg{want: []string{"deleted_local", "orphan_unreachable", "lost_local"}}).
		WillReturnRows(omittedChapterRows(
			reclaimSegment{"in-0.ts", "orphan_unreachable", "", 0},
			reclaimSegment{"omitted-1.ts", "orphan_unreachable", "", 1},
			reclaimSegment{"in-2.ts", "orphan_unreachable", "", 2}))
	mock.ExpectExec(`UPDATE foghorn\.dvr_segments\s+SET status = 'reclaimed'`).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).WillReturnRows(omittedChapterRows(omitted))
	mock.ExpectExec(`UPDATE foghorn.dvr_chapters SET state = 'reclaimed'`).WithArgs("ch-1").WillReturnResult(sqlmock.NewResult(0, 1))

	if err := s.reclaimChapter(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if len(*ordered) != 0 {
		t.Errorf("a removed node was sent delete orders: %v", *ordered)
	}
	if slices.Contains(store.keys, "dvr/omitted-1.ts") {
		t.Errorf("the only copy of a segment no artifact holds was deleted: %v", store.keys)
	}
	if !slices.Equal(store.keys, []string{"dvr/in-0.ts", "dvr/in-2.ts"}) {
		t.Errorf("deleted recovery objects %v, want the held segments dvr/in-0.ts and dvr/in-2.ts", store.keys)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A recording node that is offline but still a member of its cluster gets its
// delete orders when it returns, however long it is away: reclaim neither
// orphans its segments nor deletes their recovery objects.
func TestChapterReclaim_OfflineMemberNodeWaits(t *testing.T) {
	calls := withNodeMembership(t, control.NodeMembershipMember)
	s, mock, store, ordered, c := newProofOfLossReclaim(t)

	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(9000), int64(0), statusSetArg{want: chapterReclaimUnsettledStatuses}).
		WillReturnRows(omittedChapterRows(reclaimSegment{"in-0.ts", "uploaded", "", 0}))
	mock.ExpectExec(`UPDATE foghorn.dvr_chapters SET reclaim_started_at = NOW\(\)`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("dvr-1").
		WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("node-1"))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(9000), int64(0), statusSetArg{want: []string{"uploaded", "pending", "failed_upload"}}).
		WillReturnRows(omittedChapterRows(reclaimSegment{"in-0.ts", "uploaded", "", 0}))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(9000), int64(0), statusSetArg{want: []string{"deleted_local", "orphan_unreachable", "lost_local"}}).
		WillReturnRows(omittedChapterRows())
	mock.ExpectQuery(`LEFT JOIN LATERAL`).WillReturnRows(omittedChapterRows(reclaimSegment{"in-0.ts", "uploaded", "", 0}))

	if err := s.reclaimChapter(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || len(*ordered) != 0 || len(store.keys) != 0 {
		t.Fatalf("membership lookups=%d orders=%v deletes=%v, want 1 lookup and nothing deleted", *calls, *ordered, store.keys)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A segment the chapter artifact left out because it had not reached storage
// keeps the chapter's source while its node can still offer it.
func TestChapterReclaim_KeepsSourceWhileALeftOutSegmentCanArrive(t *testing.T) {
	calls := withNodeMembership(t, control.NodeMembershipMember)
	s, mock, store, ordered, c := newProofOfLossReclaim(t)

	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(9000), int64(0), statusSetArg{want: chapterReclaimUnsettledStatuses}).
		WillReturnRows(omittedChapterRows(
			reclaimSegment{"in-0.ts", "uploaded", "", 0},
			reclaimSegment{"omitted-1.ts", "lost_local", control.DVRSegmentDropUploadUnfinished, 1}))
	mock.ExpectQuery(`FROM foghorn\.artifacts a`).WithArgs("dvr-1").WillReturnRows(reclaimParentRow("node-1"))
	mock.ExpectQuery(`SELECT DISTINCT COALESCE\(node_id, ''\)`).WithArgs("dvr-1").
		WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("node-1"))

	if err := s.reclaimChapter(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || len(*ordered) != 0 || len(store.keys) != 0 {
		t.Fatalf("membership lookups=%d orders=%v deletes=%v, want 1 lookup and nothing deleted", *calls, *ordered, store.keys)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Once a left-out segment reaches storage, the chapter finalizes again so its
// artifact holds it, instead of being reclaimed without it.
func TestChapterReclaim_LeftOutSegmentInStorageFinalizesTheChapterAgain(t *testing.T) {
	withNodeMembership(t, control.NodeMembershipMember)
	s, mock, store, ordered, c := newProofOfLossReclaim(t)

	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(9000), int64(0), statusSetArg{want: chapterReclaimUnsettledStatuses}).
		WillReturnRows(omittedChapterRows(
			reclaimSegment{"in-0.ts", "uploaded", "", 0},
			reclaimSegment{"omitted-1.ts", "uploaded", "", 1}))
	mock.ExpectQuery(`FROM foghorn\.artifacts a`).WithArgs("dvr-1").WillReturnRows(reclaimParentRow("node-1"))
	mock.ExpectBegin()
	mock.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`UPDATE foghorn\.dvr_chapters c\s+SET state = 'closed'`).WithArgs("dvr-1", "ch-1", control.ChapterReclaimFreshness.Seconds(), "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"chapter_id", "finalize_attempts"}).AddRow("ch-1", int32(1)))
	mock.ExpectQuery(`name: RequeueSourceMissingDVRChaptersForStoredSegments`).WithArgs("dvr-1", "ch-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"chapter_id", "finalize_attempts"}))
	mock.ExpectCommit()

	if err := s.reclaimChapter(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if len(*ordered) != 0 || len(store.keys) != 0 {
		t.Fatalf("orders=%v deletes=%v, want nothing deleted", *ordered, store.keys)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSegmentInChapterArtifact_LeftOutSequence(t *testing.T) {
	row := foghorndb.ListReclaimableDVRSegmentsRow{
		Sequence: 1, MediaStartMs: 3000, MediaEndMs: 6000,
		OwnerChapterID:              "ch-1",
		OwnerState:                  control.ChapterStateFrozen,
		OwnerMediaStartMs:           sql.NullInt64{Int64: 0, Valid: true},
		OwnerMediaEndMs:             sql.NullInt64{Int64: 9000, Valid: true},
		OwnerSourceMaxSequence:      sql.NullInt64{Int64: 2, Valid: true},
		OwnerSourceOmittedSequences: []int64{1},
	}
	if segmentInChapterArtifact(row) {
		t.Fatal("a segment inside the chapter span that the dispatch left out is not in the artifact")
	}
	row.Sequence, row.MediaStartMs, row.MediaEndMs = 2, 6000, 9000
	if !segmentInChapterArtifact(row) {
		t.Fatal("a dispatched segment inside the span is in the artifact")
	}
}
