package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/DATA-DOG/go-sqlmock"
)

// One pass orders a bounded number of local deletes, always from the front of
// the list: until Helmsman's reports land, the next pass orders the same
// segments again instead of adding new ones to the reports outstanding.
func TestChapterReclaimOrdersABoundedNumberOfLocalDeletes(t *testing.T) {
	touchAliveNodes(t, "edge")
	pending := make([]evictableSegment, 1250)
	for i := range pending {
		pending[i] = evictableSegment{name: fmt.Sprintf("seg-%04d.ts", i), nodeID: "edge"}
	}
	var ordered []string
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{Logger: logging.NewLogger()})
	s.sendReclaim = func(_ string, req *ipcpb.ReclaimDVRSegment) error {
		ordered = append(ordered, req.GetSegmentNames()...)
		return nil
	}
	plan := s.planLocalDeletes(context.Background(), []string{"edge"}, pending)
	if !s.orderLocalDeletes(control.DVRChapterRow{ChapterID: "ch", ArtifactHash: "dvr"}, plan.orders) {
		t.Fatal("orders were not sent")
	}
	if len(ordered) != 500 || ordered[0] != "seg-0000.ts" || ordered[499] != "seg-0499.ts" {
		t.Fatalf("one pass ordered %d local deletes, want the first 500", len(ordered))
	}
}

type cancellingDeleter struct {
	cancel context.CancelFunc
	calls  int
}

func (d *cancellingDeleter) DeleteKeys(ctx context.Context, keys []string) map[string]error {
	d.calls++
	d.cancel()
	failed := make(map[string]error, len(keys))
	for _, key := range keys {
		failed[key] = ctx.Err()
	}
	return failed
}

func reclaimSegments(n int) []evictableSegment {
	segments := make([]evictableSegment, n)
	for i := range segments {
		segments[i] = evictableSegment{name: fmt.Sprintf("seg-%d.ts", i), s3Key: fmt.Sprintf("dvr/%d", i)}
	}
	return segments
}

// Once the sweep stops, no further S3 batch is attempted, so the pass ends and
// leaves the rest to the next one.
func TestChapterReclaimStopsDeletingWhenTheSweepStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deleter := &cancellingDeleter{cancel: cancel}
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{Logger: logging.NewLogger(), S3Delete: deleter})
	err := s.deleteRecoveryObjects(ctx, "dvr", reclaimSegments(2500), time.Now().Add(time.Hour))
	if deleter.calls != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("made %d S3 requests and returned %v, want 1 and %v", deleter.calls, err, context.Canceled)
	}
}

// Once a pass's budget is spent it starts no further batch; the segments not
// attempted stay listed for the next pass.
func TestChapterReclaimStartsNoBatchAfterThePassBudget(t *testing.T) {
	store := newSlowRecoveryStore(0)
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer mockDB.Close()
	mock.ExpectExec(`UPDATE foghorn.dvr_segments\s+SET status = 'reclaimed'`).WillReturnResult(sqlmock.NewResult(0, 1000))
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: mockDB, Logger: logging.NewLogger(), S3Delete: store})
	if err := s.deleteRecoveryObjects(context.Background(), "dvr", reclaimSegments(2500), time.Now()); err != nil {
		t.Fatal(err)
	}
	if store.calls != 1 || store.deletedCount() != 1000 {
		t.Fatalf("made %d S3 requests deleting %d objects, want one batch of 1000", store.calls, store.deletedCount())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
