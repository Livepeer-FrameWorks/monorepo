package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// One pass orders a bounded number of local deletes, always from the front of
// the list: until Helmsman's reports land, the next pass orders the same
// segments again instead of adding new ones to the reports outstanding.
func TestChapterReclaimOrdersABoundedNumberOfLocalDeletes(t *testing.T) {
	pending := make([]evictableSegment, 1250)
	for i := range pending {
		pending[i].name = fmt.Sprintf("seg-%04d.ts", i)
	}
	var ordered []string
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{Logger: logging.NewLogger()})
	s.sendReclaim = func(_ string, req *ipcpb.ReclaimDVRSegment) error {
		ordered = append(ordered, req.GetSegmentNames()...)
		return nil
	}
	if !s.orderLocalDeletes("edge", control.DVRChapterRow{ChapterID: "ch", ArtifactHash: "dvr"}, pending) {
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

func (d *cancellingDeleter) Delete(ctx context.Context, _ string) error {
	d.calls++
	d.cancel()
	return ctx.Err()
}

// Once a chapter's time is spent, every further S3 delete fails without being
// attempted, so the pass ends and leaves the rest to the next one.
func TestChapterReclaimStopsDeletingWhenItsTimeIsSpent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deleter := &cancellingDeleter{cancel: cancel}
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{Logger: logging.NewLogger(), S3Delete: deleter})
	segments := make([]evictableSegment, 100)
	for i := range segments {
		segments[i] = evictableSegment{name: fmt.Sprintf("seg-%d.ts", i), s3Key: fmt.Sprintf("dvr/%d", i)}
	}
	err := s.deleteRecoveryObjects(ctx, "dvr", segments)
	if deleter.calls != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("made %d S3 deletes and returned %v, want 1 and %v", deleter.calls, err, context.Canceled)
	}
}
