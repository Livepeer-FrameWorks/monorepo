package control

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// writerlessDVR is a recording directory left by a Helmsman that restarted while the recording had no
// writer, with a manager whose Mist runs no push and whose node is edge-1.
func writerlessDVR(t *testing.T, media *dvrSourceMedia) (*DVRManager, *erroredPushFakeMist, localDVRDirectory, *[]*ipcpb.DVRStopped) {
	t.Helper()
	const dvrHash = "hash-writerless"
	outputDir := filepath.Join(t.TempDir(), "dvr", "stream-1", dvrHash)
	if err := os.MkdirAll(filepath.Join(outputDir, "segments"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeDVRJobMeta(outputDir, dvrJobMeta{InternalName: "x", SourceRuntimeName: "live+x", SegmentDuration: 6}); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(outputDir, dvrHash+".m3u8")
	if err := os.WriteFile(manifest, []byte("#EXTM3U\n#EXTINF:6.000,\nsegments/seg0.ts\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outputDir, "segments", "seg0.ts"), []byte("seg"), 0o644); err != nil {
		t.Fatal(err)
	}
	prev := activeConn.Load()
	activeConn.Store(&streamConn{nodeID: "edge-1", epoch: "writerless-test"})
	t.Cleanup(func() { activeConn.Store(prev) })

	mc := &erroredPushFakeMist{}
	dm := stopMonitorsAtCleanup(t, &DVRManager{
		logger: logging.NewLogger(), jobs: map[string]*DVRJob{}, mistClient: mc, pushMonitorInterval: 1 << 40,
		sourceMedia: func(string) dvrSourceMedia { return *media },
		sourceState: func(string) ipcpb.DVRSourceState {
			if *media == dvrSourceMediaUnknown {
				return ipcpb.DVRSourceState_DVR_SOURCE_STATE_ENDED
			}
			return ipcpb.DVRSourceState_DVR_SOURCE_STATE_LIVE
		},
	})
	var stops []*ipcpb.DVRStopped
	dm.adoptedSendFunc = func(m *ipcpb.ControlMessage) {
		if s := m.GetDvrStopped(); s != nil {
			stops = append(stops, s)
		}
	}
	dir := localDVRDirectory{streamID: "stream-1", dvrHash: dvrHash, outputDir: outputDir, manifestPath: manifest}
	return dm, mc, dir, &stops
}

// A Helmsman that restarts while its recording waits for a paused publisher takes the recording back
// into the hold, and the publisher's returning media continues the same recording on a new writer
// with the recording's own target; the source ending afterwards completes it once.
func TestAdoptWriterlessRecording_HeldRecordingResumesAfterRestart(t *testing.T) {
	media := dvrSourceMediaPaused
	dm, mc, dir, stops := writerlessDVR(t, &media)

	if !dm.adoptWriterlessRecording(dir, "recording", "edge-1", logging.NewLogger()) {
		t.Fatal("a recording Foghorn has open on this node was not adopted")
	}
	job := dm.jobs[dir.dvrHash]
	if job == nil || !job.awaitingPublisher || len(*stops) != 0 {
		t.Fatalf("adopted job %+v, stop reports %d; want a held job and no report", job, len(*stops))
	}
	dm.maintainPushStatus(job)
	if mc.startCalls != 0 || len(*stops) != 0 {
		t.Fatalf("a paused source started %d writers and %d reports", mc.startCalls, len(*stops))
	}

	media = dvrSourceMediaPresent
	dm.maintainPushStatus(job)
	if mc.startCalls != 1 || len(mc.pushes) != 1 || mc.pushes[0].TargetURI != job.TargetURI ||
		job.TargetURI != dvrTargetURI(dir.outputDir, dir.dvrHash, job.Config, "live+x") || len(*stops) != 0 {
		t.Fatalf("returning media: %d starts, pushes %+v, %d reports; want one writer on the recording's target", mc.startCalls, mc.pushes, len(*stops))
	}

	mc.pushes = nil
	media = dvrSourceMediaUnknown
	dm.maintainPushStatus(job)
	if len(*stops) != 1 || (*stops)[0].GetStatus() != "success" || (*stops)[0].GetDvrHash() != dir.dvrHash {
		t.Fatalf("source end: reports %v, want one success report", *stops)
	}
}

// A recording Foghorn asked to stop is finished, not resumed: the restarted Helmsman reports its stop
// at once and starts no writer.
func TestAdoptWriterlessRecording_StoppingRecordingFinishes(t *testing.T) {
	media := dvrSourceMediaPresent
	dm, mc, dir, stops := writerlessDVR(t, &media)

	if !dm.adoptWriterlessRecording(dir, "stopping", "edge-1", logging.NewLogger()) {
		t.Fatal("a stopping recording on this node was not finished")
	}
	if len(*stops) != 1 || (*stops)[0].GetStatus() != "success" || mc.startCalls != 0 || dm.jobs[dir.dvrHash] != nil {
		t.Fatalf("reports %v, %d starts, job kept %v; want one report, no writer, no job", *stops, mc.startCalls, dm.jobs[dir.dvrHash] != nil)
	}
}

// Nothing is adopted when Foghorn finalized the recording while Helmsman was down, when the recording
// is dispatched to another node, when Mist still runs its writer (recovered from the push list
// instead, never a second writer) or when Foghorn's answer carries no recording state.
func TestAdoptWriterlessRecording_RefusesUnlessOpenOnThisNodeWithoutWriter(t *testing.T) {
	for _, tc := range []struct {
		name, status, node string
		writer             bool
	}{
		{"finalized while down", "completed", "edge-1", false},
		{"finalizing while down", "finalizing", "edge-1", false},
		{"dispatched to another node", "recording", "edge-2", false},
		{"writer still running", "recording", "edge-1", true},
		{"answer without state", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			media := dvrSourceMediaPresent
			dm, mc, dir, stops := writerlessDVR(t, &media)
			if tc.writer {
				mc.pushes = []mist.PushInfo{{ID: 3, StreamName: "live+x", TargetURI: dvrTargetURI(dir.outputDir, dir.dvrHash, nil, "live+x")}}
			}
			if dm.adoptWriterlessRecording(dir, tc.status, tc.node, logging.NewLogger()) || dm.jobs[dir.dvrHash] != nil {
				t.Fatal("the recording was adopted")
			}
			if len(*stops) != 0 || mc.startCalls != 0 {
				t.Fatalf("%d reports and %d writers", len(*stops), mc.startCalls)
			}
		})
	}
}

// The startup reconciliation hands Foghorn's recording state to the adoption once the ledger holds what
// the directory gives it.
func TestReconcileSingleDVRHandsRecordingStateToAdoption(t *testing.T) {
	dvrDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dvrDir, "segments"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dvrDir, "dvr-1.m3u8"), []byte("#EXTM3U\n#EXT-X-PROGRAM-DATE-TIME:2026-10-12T20:49:20.000Z\n#EXTINF:6.000,\nsegments/seg-1.ts\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dvrDir, "segments", "seg-1.ts"), []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}
	prevDM := dvrManager
	dvrManager = &DVRManager{logger: logging.NewLogger(), jobs: make(map[string]*DVRJob), storagePath: t.TempDir()}
	t.Cleanup(func() { dvrManager = prevDM })
	var got [3]string
	prevAdopt := adoptWriterlessDVR
	adoptWriterlessDVR = func(dvrHash, dir, status, nodeID string, _ logging.Logger) { got = [3]string{dvrHash, status, nodeID} }
	t.Cleanup(func() { adoptWriterlessDVR = prevAdopt })
	stream := connectFake(t)

	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		err = reconcileSingleDVR(context.Background(), "dvr-1", dvrDir, logging.NewLogger())
	}()
	restore := waitForControlMessage(t, stream.sendCh, "restore local segment index request").GetRestoreLocalSegmentIndexRequest()
	handleRestoreLocalSegmentIndexResponse(&ipcpb.RestoreLocalSegmentIndexResponse{
		RequestId: restore.GetRequestId(), DvrHash: "dvr-1", RecordingStatus: "recording", RecordingNodeId: "edge-1",
		Segments: []*ipcpb.DVRSegmentRef{{SegmentName: "seg-1.ts", Status: "uploaded"}},
	})
	waitForTestDone(t, done, "reconcile single dvr")
	if err != nil || got != [3]string{"dvr-1", "recording", "edge-1"} {
		t.Fatalf("reconcile err %v, adoption got %v", err, got)
	}
}

// A stop of an adopted recording that never got a writer back has no writer to stop, so it is
// confirmed and reported instead of waiting for a push that cannot appear.
func TestAdoptWriterlessRecording_StopWhileHeldReports(t *testing.T) {
	media := dvrSourceMediaPaused
	dm, mc, dir, _ := writerlessDVR(t, &media)
	if !dm.adoptWriterlessRecording(dir, "recording", "edge-1", logging.NewLogger()) {
		t.Fatal("not adopted")
	}
	var sent []*ipcpb.ControlMessage
	if err := dm.StopRecordingWithSender(dir.dvrHash, func(m *ipcpb.ControlMessage) { sent = append(sent, m) }); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if len(sent) != 1 || sent[0].GetDvrStopped() == nil || dm.jobs[dir.dvrHash] != nil || len(mc.stopCalls) != 0 {
		t.Fatalf("stop sent %d reports, job kept %v, PushStop calls %v; want one report and no job", len(sent), dm.jobs[dir.dvrHash] != nil, mc.stopCalls)
	}
}
