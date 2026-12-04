package control

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A stop for a recording this node holds no job for, whose push Mist no longer lists, completes
// from the on-disk layout once the absence converges. No writer is left for the recording, so the
// report names none: the runtime in the layout's metadata may be one Foghorn has since rebound,
// and a report naming it would be refused as a previous writer's on every stop re-send.
func TestRecoveredStopWithoutPushNamesNoWriter(t *testing.T) {
	root := t.TempDir()
	appconfigtest.Setenv(t, "HELMSMAN_STORAGE_LOCAL_PATH", root)
	const (
		dvrHash = "dvr-recovered-no-push"
		runtime = "live+stream_fw1p_faed1d3113d2468db7b5ef132d4e3ee9"
	)
	outputDir := filepath.Join(root, "dvr", "stream-a", dvrHash)
	if err := os.MkdirAll(filepath.Join(outputDir, "segments"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outputDir, "segments", "seg1.ts"), []byte("ts"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeDVRJobMeta(outputDir, dvrJobMeta{InternalName: "stream-a", SourceRuntimeName: runtime}); err != nil {
		t.Fatal(err)
	}

	setupTestDVRManager(t) // empty PushList: no push writes this recording
	now := time.Unix(3_000_000, 0)
	dvrManager.nowFn = func() time.Time { return now }

	var reports []*ipcpb.DVRStopped
	send := func(m *ipcpb.ControlMessage) {
		if stopped := m.GetDvrStopped(); stopped != nil {
			reports = append(reports, stopped)
		}
	}
	for i := 0; i <= dvrAbsenceThreshold && len(reports) == 0; i++ {
		handleDVRStop(logging.NewLogger(), &ipcpb.DVRStopRequest{DvrHash: dvrHash, RequestId: dvrHash}, send)
		now = now.Add(dvrAbsenceGrace)
	}

	if len(reports) != 1 || reports[0].GetStatus() != "completed" {
		t.Fatalf("recovered stop reports = %v, want one completed report", reports)
	}
	if got := reports[0].GetSourceRuntimeName(); got != "" {
		t.Fatalf("recovered stop with no push named writer %q; the node holds no writer for the recording", got)
	}
}

// Foghorn answers a re-report of a segment its ledger already holds as uploaded with acceptance
// and no upload URL. The segment counts as synced, so the next reconciliation pass does not
// offer it again.
func TestReconciliationTreatsAlreadyUploadedSegmentAsSynced(t *testing.T) {
	stream := connectFake(t)
	done := make(chan struct{})
	defer close(done)

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "segments"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "segments", "56_33.ts"), []byte("ts"), 0o644); err != nil {
		t.Fatal(err)
	}
	const manifest = "#EXTM3U\n#EXT-X-PROGRAM-DATE-TIME:2026-09-26T13:56:31.491Z\n#EXTINF:6.000,\nsegments/56_33.ts\n"
	manifestPath := filepath.Join(dir, "dvrhash.m3u8")
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	offered := make(chan string, 4)
	go func() {
		for {
			select {
			case msg := <-stream.sendCh:
				if req := msg.GetRecordDvrSegmentRequest(); req != nil {
					offered <- req.GetSegmentName()
					handleRecordDVRSegmentResponse(&ipcpb.RecordDVRSegmentResponse{
						RequestId: req.GetRequestId(), DvrHash: req.GetDvrHash(), SegmentName: req.GetSegmentName(),
						Accepted: true, Sequence: 33,
					})
				}
			case <-done:
				return
			}
		}
	}()

	dm := newDVRManagerWithMist(t, &fakeMistClient{})
	job := &DVRJob{
		DVRHash: "dvrhash", OutputDir: dir, ManifestPath: manifestPath, Logger: logging.NewLogger(),
		SyncedSegments: map[string]bool{}, UnmarkedSegments: map[string]uint64{},
	}
	dm.syncNewSegments(job)
	dm.syncNewSegments(job)

	close(offered)
	var count int
	for range offered {
		count++
	}
	if count != 1 {
		t.Fatalf("segment the ledger holds as uploaded was offered %d times across two passes, want once", count)
	}
}
