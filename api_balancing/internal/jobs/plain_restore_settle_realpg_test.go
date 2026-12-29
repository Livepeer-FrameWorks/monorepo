//go:build schema_verify

package jobs

import (
	"slices"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A settle against a plain restore records which rows its file holds, by the
// CLI's probe, and deletes nothing: the rows it names count as held, every
// other row as lacking. The restored file here holds 0.ts and 1.ts; it has a
// hole exactly where 2.ts (reclaimed, its copies gone) and 3.ts (its stored
// copy the only one left) were. The misreclaim repair then returns 2.ts to
// lost and keeps the named reclaimed rows; reclaim takes nothing of 3.ts.
func TestPlainRestoreSettleRecordsWhatItsMediaHolds_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	prevDB := control.GetDB()
	control.SetDB(conn)
	control.SetS3Client(settleS3Stub{})
	t.Cleanup(func() { control.SetDB(prevDB); control.SetS3Client(nil) })
	ctx := t.Context()
	const dvr = "plain-000000000002"
	attempt := plainRestoreFixture(t, conn, dvr, 12000, map[string]string{
		"0.ts": "reclaimed", "1.ts": "reclaimed", "2.ts": "reclaimed", "3.ts": "deleted_local",
	})
	settle := func(names, covered []string) error {
		_, err := control.SettleDVRSegmentRepairChapter(ctx, &foghornpb.SettleDVRSegmentRepairChapterRequest{
			TenantId: ledgerTenant, DvrHash: dvr, ChapterId: dvr + "-ch", RestoreAttemptId: attempt,
			SegmentNames: names, CoveredSegmentNames: covered,
		})
		return err
	}

	// A settle that would delete stored copies needs media a segment repair
	// built with them.
	if err := settle([]string{"3.ts"}, nil); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("settle deleting 3.ts against a plain restore: %v, want FailedPrecondition", err)
	}
	if err := settle(nil, []string{"0.ts", "1.ts"}); err != nil {
		t.Fatalf("record what the plain restore holds: %v", err)
	}
	var queued int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM foghorn.staging_cleanup_queue`).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 0 {
		t.Errorf("recording what a plain restore holds queued %d objects for deletion, want none", queued)
	}
	if st := segmentStatus(t, conn, dvr, "3.ts"); st != "deleted_local" {
		t.Errorf("3.ts is %s after the settle, want its stored copy untouched", st)
	}
	listed, err := control.ListChaptersNeedingReclaim(ctx, 50, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(listed, func(c control.DVRChapterRow) bool { return c.ChapterID == dvr+"-ch" }) {
		t.Errorf("the reclaim sweep does not list the chapter after its restore's provenance was recorded")
	}

	repair := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: conn, Logger: logging.NewLogger(), S3Exists: &fakeObjectChecker{}})
	repair.repairMisreclaimedSegments(ctx)
	for name, want := range map[string]string{"0.ts": "reclaimed", "1.ts": "reclaimed", "2.ts": "lost_local"} {
		if st := segmentStatus(t, conn, dvr, name); st != want {
			t.Errorf("after the misreclaim repair %s is %s, want %s", name, st, want)
		}
	}

	deleted, ordered := reclaimOnce(t, conn, dvr, int64(5))
	if slices.Contains(deleted, "dvr/"+dvr+"/3.ts") || slices.Contains(ordered, "3.ts") {
		t.Errorf("the reclaim sweep deleted 3.ts (objects %v, local deletes %v), which the restored file lacks", deleted, ordered)
	}
	if st := segmentStatus(t, conn, dvr, "3.ts"); st != "deleted_local" {
		t.Errorf("3.ts is %s after the reclaim sweep, want its stored copy kept", st)
	}
}
