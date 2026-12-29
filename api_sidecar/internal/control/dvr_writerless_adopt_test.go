package control

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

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
	var stops []*ipcpb.DVRStopped
	dm := writerlessManager(t, mc, media, &stops)
	dir := localDVRDirectory{streamID: "stream-1", dvrHash: dvrHash, outputDir: outputDir, manifestPath: manifest}
	return dm, mc, dir, &stops
}

// writerlessManager is a manager on Mist mc whose source media is *media and whose adopted
// recordings report their stops into stops; a second one on the same directory is a restarted
// Helmsman.
func writerlessManager(t *testing.T, mc *erroredPushFakeMist, media *dvrSourceMedia, stops *[]*ipcpb.DVRStopped) *DVRManager {
	t.Helper()
	dm := stopMonitorsAtCleanup(t, &DVRManager{
		logger: logging.NewLogger(), jobs: map[string]*DVRJob{}, mistClient: mc, pushMonitorInterval: 1 << 40,
		sourceMedia: func(string) dvrSourceMedia { return *media },
		sourceState: func(string) ipcpb.DVRSourceState { return sourceStateOf(*media) },
	})
	dm.adoptedSendFunc = func(m *ipcpb.ControlMessage) {
		if s := m.GetDvrStopped(); s != nil {
			*stops = append(*stops, s)
		}
	}
	return dm
}

// recordingJob is the running recording of dir on dm whose writer, push 7, Mist no longer lists:
// its writer ended normally. Its stop reports go to stops and are never delivered to Foghorn.
func recordingJob(dm *DVRManager, dir localDVRDirectory, stops *[]*ipcpb.DVRStopped) *DVRJob {
	job := &DVRJob{
		DVRHash: dir.dvrHash, InternalName: "x", StreamName: "live+x", PushID: 7, OutputDir: dir.outputDir,
		TargetURI: dvrTargetURI(dir.outputDir, dir.dvrHash, nil, "live+x"), ManifestPath: dir.manifestPath,
		Config: &ipcpb.DVRConfig{}, Status: "recording", MaxRetries: MaxDVRRetries, SegmentCount: 1,
		Logger: logging.NewLogger(), SyncedSegments: map[string]bool{"seg0.ts": true},
		SendFunc: func(m *ipcpb.ControlMessage) {
			if s := m.GetDvrStopped(); s != nil {
				*stops = append(*stops, s)
			}
		},
	}
	dm.mutex.Lock()
	dm.jobs[dir.dvrHash] = job
	dm.mutex.Unlock()
	return job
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
	media = dvrSourceMediaEnded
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

// A writer that ended normally, while the source still has media, is reported stopped; until Foghorn
// processes that report the recording still reads 'recording' on this node, with no job and no writer.
// A reconciliation pass in that window takes nothing back: a new writer would record into a recording
// whose stop is on its way, Foghorn refuses its segments, and it may already record the session afresh.
func TestAdoptWriterlessRecording_NeverTakesBackARecordingThisNodeReportedEnded(t *testing.T) {
	media := dvrSourceMediaPresent
	dm, mc, dir, _ := writerlessDVR(t, &media)
	var reports []*ipcpb.DVRStopped
	job := recordingJob(dm, dir, &reports)

	dm.maintainPushStatus(job)
	if len(reports) != 1 || dm.jobs[dir.dvrHash] != nil {
		t.Fatalf("the writer's normal end sent %d reports, job kept %v; want one report and no job", len(reports), dm.jobs[dir.dvrHash] != nil)
	}
	if dm.adoptWriterlessRecording(dir, "recording", "edge-1", logging.NewLogger()) || dm.jobs[dir.dvrHash] != nil {
		t.Fatal("a recording this node reported ended was taken back")
	}
	if mc.startCalls != 0 || len(reports) != 1 {
		t.Fatalf("%d writers started, %d reports; want none and one", mc.startCalls, len(reports))
	}
}

// The knowledge outlives the process: a Helmsman that restarts with the report still in its durable
// outbox, and Foghorn still reading 'recording', takes nothing back either; nor does one asked to
// finish a 'stopping' recording whose stop it already reported.
func TestAdoptWriterlessRecording_ReportedEndSurvivesRestart(t *testing.T) {
	for _, status := range []string{"recording", "stopping"} {
		t.Run(status, func(t *testing.T) {
			media := dvrSourceMediaPresent
			dm, mc, dir, _ := writerlessDVR(t, &media)
			var reports []*ipcpb.DVRStopped
			dm.maintainPushStatus(recordingJob(dm, dir, &reports))
			if len(reports) != 1 {
				t.Fatalf("the writer's normal end sent %d reports, want 1", len(reports))
			}

			var afterRestart []*ipcpb.DVRStopped
			restarted := writerlessManager(t, mc, &media, &afterRestart)
			if restarted.adoptWriterlessRecording(dir, status, "edge-1", logging.NewLogger()) || restarted.jobs[dir.dvrHash] != nil {
				t.Fatal("the restarted Helmsman took back a recording it had reported ended")
			}
			if mc.startCalls != 0 || len(afterRestart) != 0 {
				t.Fatalf("%d writers started, %d more reports after the restart; want none", mc.startCalls, len(afterRestart))
			}
		})
	}
}

// The reconciliation reads Foghorn's 'recording' while the job still runs, the writer then ends
// normally and is reported, and the adoption that follows the read takes nothing back.
func TestReconcileSingleDVR_AdoptionAfterTheJobEndedTakesNothingBack(t *testing.T) {
	media := dvrSourceMediaPresent
	dm, mc, dir, _ := writerlessDVR(t, &media)
	var reports []*ipcpb.DVRStopped
	job := recordingJob(dm, dir, &reports)
	prevDM := dvrManager
	dvrManager = dm
	t.Cleanup(func() { dvrManager = prevDM })
	stream := connectFake(t)

	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		err = reconcileSingleDVR(context.Background(), dir.dvrHash, dir.outputDir, logging.NewLogger())
	}()
	restore := waitForControlMessage(t, stream.sendCh, "restore local segment index request").GetRestoreLocalSegmentIndexRequest()
	dm.maintainPushStatus(job)
	handleRestoreLocalSegmentIndexResponse(&ipcpb.RestoreLocalSegmentIndexResponse{
		RequestId: restore.GetRequestId(), DvrHash: dir.dvrHash, RecordingStatus: "recording", RecordingNodeId: getNodeID(),
		Segments: []*ipcpb.DVRSegmentRef{{SegmentName: "seg0.ts", Status: "uploaded"}},
	})
	waitForTestDone(t, done, "reconcile single dvr")
	if err != nil || dm.jobs[dir.dvrHash] != nil || mc.startCalls != 0 || len(reports) != 1 {
		t.Fatalf("reconcile err %v, job adopted %v, %d writers, %d reports; want no job, no writer, one report",
			err, dm.jobs[dir.dvrHash] != nil, mc.startCalls, len(reports))
	}
}

// A Helmsman that restarted before its recording's first segment, with Mist running no writer, finds
// a directory with no segment and no playlist entry. Foghorn still has the recording open on this node,
// and nothing else ends it before its source does, so the recording would record nothing while the
// publisher sends. The reconciliation asks Foghorn for the recording's state and adopts it like one
// with segments: with source media it starts the recording's writer.
func TestReconcileSingleDVR_AdoptsARecordingWithoutSegments(t *testing.T) {
	media := dvrSourceMediaPresent
	dm, mc, dir, stops := writerlessDVR(t, &media)
	if err := os.Remove(dir.manifestPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir.outputDir, "segments", "seg0.ts")); err != nil {
		t.Fatal(err)
	}
	prevDM := dvrManager
	dvrManager = dm
	t.Cleanup(func() { dvrManager = prevDM })
	stream := connectFake(t)

	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		err = reconcileSingleDVR(context.Background(), dir.dvrHash, dir.outputDir, logging.NewLogger())
	}()
	restore := waitForControlMessage(t, stream.sendCh, "recording state request").GetRestoreLocalSegmentIndexRequest()
	if restore.GetDvrHash() != dir.dvrHash || len(restore.GetSegmentNames()) != 0 {
		t.Fatalf("request %+v, want the recording's state without segment names", restore)
	}
	handleRestoreLocalSegmentIndexResponse(&ipcpb.RestoreLocalSegmentIndexResponse{
		RequestId: restore.GetRequestId(), DvrHash: dir.dvrHash, RecordingStatus: "recording", RecordingNodeId: getNodeID(),
	})
	waitForTestDone(t, done, "reconcile single dvr")
	job := dm.jobs[dir.dvrHash]
	if err != nil || job == nil {
		t.Fatalf("reconcile err %v, job %v; want the recording adopted", err, job)
	}
	dm.maintainPushStatus(job)
	if mc.startCalls != 1 || len(mc.pushes) != 1 || mc.pushes[0].TargetURI != job.TargetURI || len(*stops) != 0 {
		t.Fatalf("%d writers, pushes %+v, %d reports; want one writer on the recording's target and no report", mc.startCalls, mc.pushes, len(*stops))
	}
}

// An explicit start of the same recording on this node is never refused by the mark of a stop this
// node reported, and clears it with the in-memory note, so the restart adoption of the recording it
// continues is not refused either. The starts that reach a recording directory again: Foghorn's
// re-dispatched start adopting a live writer, a re-dispatched start reusing an empty interrupted
// directory, and a source handoff that rebinds the recording to the publisher's new runtime.
func TestExplicitStartClearsTheStopReportedMark(t *testing.T) {
	marked := func(t *testing.T, dm *DVRManager, hash, dir string) {
		t.Helper()
		if err := writeDVRMetadataFile(dir, dvrStopReportedFile, nil); err != nil {
			t.Fatal(err)
		}
		dm.mutex.Lock()
		dm.noteEndReportingLocked(hash)
		dm.mutex.Unlock()
	}
	cleared := func(t *testing.T, dm *DVRManager, hash, dir string) {
		t.Helper()
		dm.mutex.Lock()
		reported := dm.recordingEndReportedLocked(hash, dir)
		dm.mutex.Unlock()
		if reported {
			t.Fatal("the explicit start left the recording marked as reported ended")
		}
	}

	t.Run("re-dispatched start adopts a live writer", func(t *testing.T) {
		clearConn()
		const dvrHash, streamID, internalName = "hash-mark-adopt", "stream-mark-adopt", "internal-mark-adopt"
		storagePath := t.TempDir()
		outputDir, _ := seedExistingDVRDir(t, storagePath, streamID, dvrHash, internalName, false)
		fake := &fakeMistClient{pushListItems: []mist.PushInfo{{
			ID: 11, StreamName: "live+" + internalName,
			TargetURI: filepath.Join(outputDir, "segments", "$segmentCounter.ts") + "?m3u8=../" + dvrHash + ".m3u8",
		}}}
		dm := stopMonitorsAtCleanup(t, &DVRManager{logger: logging.NewLogger(), jobs: make(map[string]*DVRJob), storagePath: storagePath, mistClient: fake,
			diskCheck: func(string, uint64) error { return nil }})
		marked(t, dm, dvrHash, outputDir)
		if err := dm.StartRecording(dvrHash, streamID, internalName, "live+"+internalName, "", &ipcpb.DVRConfig{}, nil); err != nil || dm.jobs[dvrHash] == nil {
			t.Fatalf("start err %v, job %v; want the live writer adopted", err, dm.jobs[dvrHash])
		}
		cleared(t, dm, dvrHash, outputDir)
	})

	t.Run("re-dispatched start reuses an empty interrupted directory", func(t *testing.T) {
		clearConn()
		const dvrHash, streamID, internalName = "hash-mark-reuse", "stream-mark-reuse", "internal-mark-reuse"
		storagePath := t.TempDir()
		outputDir := filepath.Join(storagePath, "dvr", streamID, dvrHash)
		if err := os.MkdirAll(outputDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := writeDVRJobMeta(outputDir, dvrJobMeta{InternalName: internalName, SourceRuntimeName: "live+" + internalName}); err != nil {
			t.Fatal(err)
		}
		fake := &startAwareFakeMist{pushIDToReturn: 42}
		dm := stopMonitorsAtCleanup(t, &DVRManager{logger: logging.NewLogger(), jobs: make(map[string]*DVRJob), storagePath: storagePath, mistClient: fake,
			diskCheck: func(string, uint64) error { return nil }})
		clock := time.Unix(1_000_000, 0)
		dm.nowFn = func() time.Time { return clock }
		dm.sleepFn = func(d time.Duration) { clock = clock.Add(d) }
		marked(t, dm, dvrHash, outputDir)
		if err := dm.StartRecording(dvrHash, streamID, internalName, "live+"+internalName, "", &ipcpb.DVRConfig{}, nil); err != nil || dm.jobs[dvrHash] == nil || fake.startCalls != 1 {
			t.Fatalf("start err %v, job %v, %d writers; want one writer started", err, dm.jobs[dvrHash], fake.startCalls)
		}
		cleared(t, dm, dvrHash, outputDir)
	})

	t.Run("source handoff rebinds the recording", func(t *testing.T) {
		const old = "live+stream_fw1p_84ed1d3113d2468db7b5ef132d4e3ee9"
		const next = "live+stream_fw1p_faed1d3113d2468db7b5ef132d4e3ee9"
		client := &handoffMist{}
		dm := newDVRManagerWithMist(t, client)
		dir := t.TempDir()
		job := &DVRJob{DVRHash: "recording", InternalName: "stream", SourceRuntimeName: old, StreamName: old, PushID: 42, OutputDir: dir,
			ManifestPath: filepath.Join(dir, "recording.m3u8"), Config: &ipcpb.DVRConfig{SegmentDuration: 2}, StartTime: time.Now(), Status: "recording", Logger: logging.NewLogger()}
		job.TargetURI = dvrTargetURI(dir, job.DVRHash, job.Config, old)
		client.pushes = []mist.PushInfo{{ID: 42, StreamName: old, TargetURI: job.TargetURI}}
		job.writerControllerID = "controller"
		if err := writeDVRJobMeta(dir, dvrMetaForJob(job)); err != nil {
			t.Fatal(err)
		}
		dm.jobs[job.DVRHash] = job
		marked(t, dm, job.DVRHash, dir)
		req := &ipcpb.DVRStartRequest{DvrHash: job.DVRHash, InternalName: job.InternalName, SourceRuntimeName: next, PreviousSourceRuntimeName: old, Config: job.Config}
		if err := dm.RebindRecording(req, nil); err != nil || client.starts != 1 || job.SourceRuntimeName != next {
			t.Fatalf("rebind err %v, %d writers, runtime %q; want one writer on the new runtime", err, client.starts, job.SourceRuntimeName)
		}
		cleared(t, dm, job.DVRHash, dir)
	})
}
