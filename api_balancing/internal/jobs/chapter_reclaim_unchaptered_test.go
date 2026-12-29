package jobs

import (
	"context"
	"database/sql"
	"slices"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/DATA-DOG/go-sqlmock"
)

type recordingDeleter struct {
	mu   sync.Mutex
	keys []string
}

func (d *recordingDeleter) DeleteKeys(_ context.Context, keys []string) map[string]error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.keys = append(d.keys, keys...)
	return nil
}

// unchapteredRows lists the segments of one frozen chapter whose artifact
// holds [0, 6000) through sequence 1: the chapter finalized while the later
// segments still waited for upload.
func unchapteredRows(segments ...[5]any) *sqlmock.Rows {
	rows := sqlmock.NewRows(reclaimCandidateColumns)
	for _, seg := range segments {
		rows.AddRow(seg[0], seg[1], seg[2], seg[3], seg[4], time.Unix(0, 0),
			"uploaded", "", true, "ch-1", "frozen", int64(0), int64(6000), int64(1), "{}", nil, false, "")
	}
	return rows
}

// A chapter finalized from a subset of the recording's segments: the reclaim
// sweep must neither order the edge to delete the segments its artifact lacks
// nor delete their recovery objects. Production lost recording media this way
// when a chapter finalized while the edge's uploads lagged.
func TestChapterReclaimKeepsSegmentsOutsideTheChapterArtifact(t *testing.T) {
	mock := withControlDB(t)
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	state.DefaultManager().TouchNode("node-1", true)

	store := &recordingDeleter{}
	var ordered []string
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: control.GetDB(), Logger: logging.NewLogger(), S3Delete: store})
	s.sendReclaim = func(_ string, req *ipcpb.ReclaimDVRSegment) error {
		ordered = append(ordered, req.GetSegmentNames()...)
		return nil
	}
	c := control.DVRChapterRow{ChapterID: "ch-1", ArtifactHash: "dvr-1", StartMs: 0, EndMs: 20000, State: "frozen",
		SourceMaxSequence: sql.NullInt64{Int64: 1 << 40, Valid: true}, FrozenAt: sql.NullTime{Time: time.Now(), Valid: true}}

	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(20000), int64(0), statusSetArg{want: chapterReclaimUnsettledStatuses}).
		WillReturnRows(unchapteredRows(
			[5]any{"in-0.ts", "dvr/in-0.ts", int64(0), int64(0), int64(3000)},
			[5]any{"in-1.ts", "dvr/in-1.ts", int64(1), int64(3000), int64(6000)}))
	mock.ExpectExec(`UPDATE foghorn.dvr_chapters SET reclaim_started_at = NOW\(\)`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("dvr-1").
		WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("node-1"))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(20000), int64(0), statusSetArg{want: []string{"uploaded", "pending", "failed_upload"}}).
		WillReturnRows(unchapteredRows(
			[5]any{"in-0.ts", "dvr/in-0.ts", int64(0), int64(0), int64(3000)},
			[5]any{"in-1.ts", "dvr/in-1.ts", int64(1), int64(3000), int64(6000)},
			[5]any{"after-0.ts", "dvr/after-0.ts", int64(2), int64(6000), int64(9000)},
			[5]any{"after-1.ts", "dvr/after-1.ts", int64(3), int64(9000), int64(12000)}))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(20000), int64(0), statusSetArg{want: []string{"deleted_local", "orphan_unreachable", "lost_local"}}).
		WillReturnRows(unchapteredRows([5]any{"lost-after.ts", "dvr/lost-after.ts", int64(4), int64(12000), int64(15000)}))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WillReturnRows(unchapteredRows(
			[5]any{"in-0.ts", "dvr/in-0.ts", int64(0), int64(0), int64(3000)},
			[5]any{"after-0.ts", "dvr/after-0.ts", int64(2), int64(6000), int64(9000)}))

	if err := s.reclaimChapter(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ordered, []string{"in-0.ts", "in-1.ts"}) {
		t.Errorf("edge ordered to delete %v; only the chapter artifact's segments in-0.ts, in-1.ts may go", ordered)
	}
	if slices.Contains(store.keys, "dvr/lost-after.ts") {
		t.Errorf("recovery object of a segment outside the chapter artifact deleted: %v", store.keys)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Segments no chapter artifact holds do not keep the chapter from settling as
// reclaimed: they stay in the ledger, on the edge and in S3.
func TestChapterReclaimSettlesWithOnlyUnchapteredSegmentsLeft(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer mockDB.Close()
	prev := control.GetDB()
	control.SetDB(mockDB)
	t.Cleanup(func() { control.SetDB(prev) })

	s := &ChapterReclaimSweep{db: mockDB, logger: logging.NewLogger()}
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(20000), int64(0), statusSetArg{want: chapterReclaimUnsettledStatuses}).
		WillReturnRows(unchapteredRows([5]any{"after-0.ts", "dvr/after-0.ts", int64(2), int64(6000), int64(9000)}))
	mock.ExpectExec(`UPDATE foghorn.dvr_chapters SET state = 'reclaimed'`).WithArgs("ch-1").
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := s.markReclaimedIfRangeComplete(context.Background(), control.DVRChapterRow{
		ChapterID: "ch-1", ArtifactHash: "dvr-1", StartMs: 0, EndMs: 20000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSegmentInChapterArtifact(t *testing.T) {
	heartbeat := time.Unix(1000, 0)
	held := foghorndb.ListReclaimableDVRSegmentsRow{
		Sequence: 5, MediaStartMs: 2000, MediaEndMs: 4000, CreatedAt: heartbeat.Add(-time.Minute),
		OverlappingChaptersDone: sql.NullBool{Bool: true, Valid: true},
		OwnerState:              control.ChapterStateFrozen,
		OwnerMediaStartMs:       sql.NullInt64{Int64: 0, Valid: true},
		OwnerMediaEndMs:         sql.NullInt64{Int64: 6000, Valid: true},
		OwnerSourceMaxSequence:  sql.NullInt64{Int64: 5, Valid: true},
		OwnerFinalizeStartedAt:  sql.NullTime{Time: heartbeat, Valid: true},
	}
	tests := []struct {
		name   string
		mutate func(*foghorndb.ListReclaimableDVRSegmentsRow)
		want   bool
	}{
		{"inside the media span, dispatched", func(*foghorndb.ListReclaimableDVRSegmentsRow) {}, true},
		{"owner already reclaimed", func(r *foghorndb.ListReclaimableDVRSegmentsRow) { r.OwnerState = control.ChapterStateReclaimed }, true},
		{"after the media span (trimmed tail)", func(r *foghorndb.ListReclaimableDVRSegmentsRow) { r.MediaStartMs, r.MediaEndMs = 6000, 8000 }, false},
		{"runs past the media span", func(r *foghorndb.ListReclaimableDVRSegmentsRow) { r.MediaEndMs = 6001 }, false},
		{"before the media span", func(r *foghorndb.ListReclaimableDVRSegmentsRow) { r.OwnerMediaStartMs.Int64 = 2001 }, false},
		{"recorded after the dispatch", func(r *foghorndb.ListReclaimableDVRSegmentsRow) { r.Sequence = 6 }, false},
		{"owner still finalized", func(r *foghorndb.ListReclaimableDVRSegmentsRow) { r.OwnerState = control.ChapterStateFinalized }, false},
		{"no owning chapter", func(r *foghorndb.ListReclaimableDVRSegmentsRow) { r.OwnerState = "" }, false},
		{"owner without a media span", func(r *foghorndb.ListReclaimableDVRSegmentsRow) { r.OwnerMediaEndMs = sql.NullInt64{} }, false},
		// A chapter dispatched before source_max_sequence existed records
		// neither that nor its left-out segments; a segment recorded before its
		// last finalize heartbeat may still be one the dispatch left out (prod
		// 2026-12), so nothing proves the artifact holds it.
		{"legacy owner, recorded before its heartbeat", func(r *foghorndb.ListReclaimableDVRSegmentsRow) { r.OwnerSourceMaxSequence = sql.NullInt64{} }, false},
		{"legacy owner, recorded after its heartbeat", func(r *foghorndb.ListReclaimableDVRSegmentsRow) {
			r.OwnerSourceMaxSequence = sql.NullInt64{}
			r.CreatedAt = heartbeat.Add(time.Second)
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			row := held
			tt.mutate(&row)
			if got := segmentInChapterArtifact(row); got != tt.want {
				t.Fatalf("segmentInChapterArtifact = %v, want %v", got, tt.want)
			}
		})
	}
	notDone := held
	notDone.OverlappingChaptersDone = sql.NullBool{Bool: false, Valid: true}
	if reclaimEligible(notDone) {
		t.Fatal("a segment another unfrozen chapter overlaps must not be reclaimed")
	}
}
