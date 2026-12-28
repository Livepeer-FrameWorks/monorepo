package control

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	"frameworks/api_sidecar/internal/dvrprotect"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// heldSegmentRecording is a stopped recording on disk as edge-us-1 holds 2026120206175357c0bb07fafc447d: the rolling
// playlist lists only its newest segments, rec_30_123.ts has neither a ledger row nor any timing, and rec_30_200.ts
// is lost_local with a row that carries no timing. The ledger holds rec_45_877.ts.
func heldSegmentRecording(t *testing.T) (root, dvrDir string) {
	t.Helper()
	root = t.TempDir()
	appconfigtest.Setenv(t, "HELMSMAN_STORAGE_LOCAL_PATH", root)
	dvrDir = filepath.Join(root, "dvr", "stream-1", "dvr-held")
	if err := os.MkdirAll(filepath.Join(dvrDir, "segments"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:877\n" +
		"#EXT-X-PROGRAM-DATE-TIME:2026-12-02T06:45:30.814Z\n#EXTINF:6.000,\nsegments/rec_45_877.ts\n"
	if err := os.WriteFile(filepath.Join(dvrDir, "dvr-held.m3u8"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"rec_30_123.ts", "rec_30_200.ts", "rec_45_877.ts"} {
		if err := os.WriteFile(filepath.Join(dvrDir, "segments", name), []byte("ts-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root, dvrDir
}

// reconcileHeldSegmentRecording runs the reconciliation pass over the recording against a ledger that does not hold
// rec_30_123.ts and records rec_30_200.ts lost_local without timing.
func reconcileHeldSegmentRecording(t *testing.T, dvrDir string) {
	t.Helper()
	prevDM := dvrManager
	dvrManager = &DVRManager{logger: logging.NewLogger(), jobs: make(map[string]*DVRJob), storagePath: t.TempDir()}
	t.Cleanup(func() { dvrManager = prevDM })
	stream := connectFake(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = reconcileSingleDVR(context.Background(), "dvr-held", dvrDir, logging.NewLogger())
	}()
	restore := waitForControlMessage(t, stream.sendCh, "restore local segment index request").GetRestoreLocalSegmentIndexRequest()
	start := time.Date(2026, 12, 2, 6, 45, 30, 814_000_000, time.UTC).UnixMilli()
	handleRestoreLocalSegmentIndexResponse(&ipcpb.RestoreLocalSegmentIndexResponse{
		RequestId: restore.GetRequestId(), DvrHash: "dvr-held",
		Segments: []*ipcpb.DVRSegmentRef{
			{SegmentName: "rec_30_200.ts", Status: "lost_local"},
			{SegmentName: "rec_45_877.ts", Status: "uploaded", MediaStartMs: start, MediaEndMs: start + 6000, DurationMs: 6000},
		},
	})
	waitForTestDone(t, done, "reconcile held-segment recording")
}

func assertSegmentFilesKept(t *testing.T, dvrDir, path string) {
	t.Helper()
	for _, name := range []string{"rec_30_123.ts", "rec_30_200.ts"} {
		if _, err := os.Stat(filepath.Join(dvrDir, "segments", name)); err != nil {
			t.Errorf("%s deleted %s, a file the segment ledger does not hold: %v", path, name, err)
		}
	}
}

func TestReconcileHoldsSegmentFilesTheLedgerDoesNotHold(t *testing.T) {
	_, dvrDir := heldSegmentRecording(t)
	reconcileHeldSegmentRecording(t, dvrDir)

	held, err := dvrprotect.Load(dvrDir)
	if err != nil {
		t.Fatal(err)
	}
	if held["rec_30_123.ts"].Reason != dvrprotect.ReasonUntracked || held["rec_30_200.ts"].Reason != dvrprotect.ReasonLostLocal {
		t.Fatalf("held = %+v, want rec_30_123.ts untracked and rec_30_200.ts lost_local_on_disk", held)
	}
	if _, ok := held["rec_45_877.ts"]; ok {
		t.Fatalf("held = %+v, rec_45_877.ts is in the ledger and must not be held", held)
	}
}

// A repair records the held segments in the ledger; the next pass releases their holds.
// The segment repair inserts the repaired segment 'uploaded' and, once the spliced chapter is published,
// 'reclaimed'; either row ends the hold.
func TestReconcileReleasesAHoldOnceTheLedgerHoldsTheSegment(t *testing.T) {
	for _, status := range []string{"uploaded", "reclaimed"} {
		t.Run(status, func(t *testing.T) { reconcileReleasesAHold(t, status) })
	}
}

func reconcileReleasesAHold(t *testing.T, repairedStatus string) {
	_, dvrDir := heldSegmentRecording(t)
	if err := dvrprotect.Protect(dvrDir, map[string]string{
		"rec_30_123.ts": dvrprotect.ReasonUntracked, "rec_30_200.ts": dvrprotect.ReasonLostLocal, "rec_30_124.ts": dvrprotect.ReasonUntracked,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	prevDM := dvrManager
	dvrManager = &DVRManager{logger: logging.NewLogger(), jobs: make(map[string]*DVRJob), storagePath: t.TempDir()}
	t.Cleanup(func() { dvrManager = prevDM })
	stream := connectFake(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = reconcileSingleDVR(context.Background(), "dvr-held", dvrDir, logging.NewLogger())
	}()
	restore := waitForControlMessage(t, stream.sendCh, "restore local segment index request").GetRestoreLocalSegmentIndexRequest()
	handleRestoreLocalSegmentIndexResponse(&ipcpb.RestoreLocalSegmentIndexResponse{
		RequestId: restore.GetRequestId(), DvrHash: "dvr-held",
		Segments: []*ipcpb.DVRSegmentRef{
			{SegmentName: "rec_30_123.ts", Status: repairedStatus, MediaStartMs: 1, MediaEndMs: 6001, DurationMs: 6000},
			{SegmentName: "rec_30_200.ts", Status: "lost_local"},
			{SegmentName: "rec_45_877.ts", Status: "uploaded", MediaStartMs: 7000, MediaEndMs: 13000, DurationMs: 6000},
		},
	})
	waitForTestDone(t, done, "reconcile repaired recording")
	held, err := dvrprotect.Load(dvrDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 1 || held["rec_30_200.ts"].Reason != dvrprotect.ReasonLostLocal {
		t.Fatalf("held = %+v, want only rec_30_200.ts: the ledger holds rec_30_123.ts and rec_30_124.ts left the disk", held)
	}
}

// Chapter reclaim and storage-pressure eviction delete the files Foghorn names. Foghorn names segments by ledger
// row, so an untracked file is named only when a ledger row carries its name (a writer that reused the name).
func TestSegmentEvictionKeepsHeldSegmentFiles(t *testing.T) {
	for _, reason := range []string{"chapter_reclaim", "disk_pressure"} {
		t.Run(reason, func(t *testing.T) {
			_, dvrDir := heldSegmentRecording(t)
			reconcileHeldSegmentRecording(t, dvrDir)
			dm := &DVRManager{logger: logging.NewLogger()}
			n, _ := dm.EvictUploadedSegments("dvr-held", []string{"rec_30_123.ts", "rec_30_200.ts", "rec_45_877.ts"}, reason)
			assertSegmentFilesKept(t, dvrDir, "EvictUploadedSegments("+reason+")")
			if _, err := os.Stat(filepath.Join(dvrDir, "segments", "rec_45_877.ts")); !os.IsNotExist(err) || n != 1 {
				t.Errorf("evicted %d, rec_45_877.ts stat err %v; want the ledger-held segment evicted", n, err)
			}
		})
	}
}

func TestDropUnsyncedSegmentRefusesAHeldSegmentFile(t *testing.T) {
	_, dvrDir := heldSegmentRecording(t)
	reconcileHeldSegmentRecording(t, dvrDir)
	dm := &DVRManager{logger: logging.NewLogger(), jobs: map[string]*DVRJob{
		"dvr-held": {DVRHash: "dvr-held", OutputDir: dvrDir, Logger: logging.NewLogger(), SyncedSegments: map[string]bool{}, UnmarkedSegments: map[string]uint64{}},
	}}
	prevDM := dvrManager
	dvrManager = dm
	t.Cleanup(func() { dvrManager = prevDM })
	for _, name := range []string{"rec_30_123.ts", "rec_30_200.ts"} {
		if err := dm.DropUnsyncedSegment("dvr-held", name, "operator_cleanup"); !errors.Is(err, ErrSegmentHeld) {
			t.Errorf("DropUnsyncedSegment(%s) = %v, want ErrSegmentHeld", name, err)
		}
	}
	assertSegmentFilesKept(t, dvrDir, "DropUnsyncedSegment")
}

// An operator release ends the holds it names; the files then go the normal way.
func TestOperatorReleaseEndsTheNamedHolds(t *testing.T) {
	_, dvrDir := heldSegmentRecording(t)
	reconcileHeldSegmentRecording(t, dvrDir)

	handleReleaseDVRSegmentHolds(&ipcpb.ReleaseDVRSegmentHolds{
		RequestId: "r-1", DvrHash: "dvr-held", SegmentNames: []string{"rec_30_123.ts"}, Reason: "operator discarded",
	}, logging.NewLogger())
	held, err := dvrprotect.Load(dvrDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := held["rec_30_123.ts"]; ok || len(held) != 1 {
		t.Fatalf("held = %+v after releasing rec_30_123.ts, want only rec_30_200.ts", held)
	}
	dm := &DVRManager{logger: logging.NewLogger()}
	if n, _ := dm.EvictUploadedSegments("dvr-held", []string{"rec_30_123.ts", "rec_30_200.ts"}, "chapter_reclaim"); n != 1 {
		t.Fatalf("evicted %d, want only the released rec_30_123.ts", n)
	}
	if _, err := os.Stat(filepath.Join(dvrDir, "segments", "rec_30_200.ts")); err != nil {
		t.Fatalf("still-held rec_30_200.ts was evicted: %v", err)
	}

	if _, err := ReleaseDVRSegmentHolds("dvr-held", []string{"../x"}); err == nil {
		t.Fatal("a release naming a path outside the segments directory must be refused")
	}
	if _, err := ReleaseDVRSegmentHolds("dvr-held", nil); err != nil {
		t.Fatal(err)
	}
	if held, _ := dvrprotect.Load(dvrDir); len(held) != 0 {
		t.Fatalf("held = %+v after releasing every hold", held)
	}
}

// Reading a held file is not deleting it: the segment repair uploads a held file through UploadSegmentForRetry.
func TestUploadSegmentForRetryUploadsAHeldSegmentFile(t *testing.T) {
	_, dvrDir := heldSegmentRecording(t)
	segmentsDir := filepath.Join(dvrDir, "segments")
	if err := dvrprotect.Protect(dvrDir, map[string]string{"rec_30_123.ts": dvrprotect.ReasonUntracked}, time.Now()); err != nil {
		t.Fatal(err)
	}
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	dm := &DVRManager{logger: logging.NewLogger(), jobs: make(map[string]*DVRJob), storagePath: t.TempDir()}
	path := filepath.Join(segmentsDir, "rec_30_123.ts")
	if err := dm.UploadSegmentForRetry(context.Background(), path, srv.URL+"/put"); err != nil {
		t.Fatalf("UploadSegmentForRetry(held file) = %v, want the upload", err)
	}
	want, _ := os.ReadFile(path)
	if len(got) == 0 || string(got) != string(want) {
		t.Fatalf("uploaded %d bytes, want the held file's %d", len(got), len(want))
	}
	if !dvrprotect.Holds(dvrDir, "rec_30_123.ts") {
		t.Fatal("an upload must leave the hold in place until the ledger holds the segment")
	}
}
