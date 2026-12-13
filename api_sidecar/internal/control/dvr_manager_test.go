package control

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

var errTestListFail = errors.New("push list unavailable")

func TestDVRReportsCarryRecordingClock(t *testing.T) {
	start := time.Now().Add(-time.Minute).Truncate(time.Second)
	var reports []*ipcpb.ControlMessage
	job := &DVRJob{
		DVRHash: "recording-clock", StartTime: start, Status: "recording", OutputDir: t.TempDir(),
		SendFunc: func(msg *ipcpb.ControlMessage) { reports = append(reports, msg) },
	}
	dm := &DVRManager{jobs: map[string]*DVRJob{job.DVRHash: job}, logger: logging.NewLogger()}
	dm.updateProgress(job)
	dm.sendCompletion(job, "completed", "")
	if len(reports) != 2 {
		t.Fatalf("reports: %d", len(reports))
	}
	if got := reports[0].GetDvrProgress().GetStartedAt(); got != start.Unix() {
		t.Fatalf("progress start: %d", got)
	}
	stopped := reports[1].GetDvrStopped()
	if stopped.GetStartedAt() != start.Unix() || stopped.GetEndedAt() < stopped.GetStartedAt() {
		t.Fatalf("terminal clock: %v", stopped)
	}
}

func TestGetActiveDVRHashes_Empty(t *testing.T) {
	prevDM := dvrManager
	dm := &DVRManager{
		logger:      logging.NewLogger(),
		jobs:        make(map[string]*DVRJob),
		storagePath: t.TempDir(),
	}
	dvrManager = dm
	t.Cleanup(func() { dvrManager = prevDM })

	hashes := GetActiveDVRHashes()
	if len(hashes) != 0 {
		t.Fatalf("expected empty map, got %d entries", len(hashes))
	}
}

func TestGetActiveDVRHashes_WithJobs(t *testing.T) {
	prevDM := dvrManager
	dm := &DVRManager{
		logger:      logging.NewLogger(),
		jobs:        make(map[string]*DVRJob),
		storagePath: t.TempDir(),
	}
	dm.jobs["hash-aaa"] = &DVRJob{DVRHash: "hash-aaa", Status: "recording"}
	dm.jobs["hash-bbb"] = &DVRJob{DVRHash: "hash-bbb", Status: "starting"}
	dvrManager = dm
	t.Cleanup(func() { dvrManager = prevDM })

	hashes := GetActiveDVRHashes()
	if len(hashes) != 2 {
		t.Fatalf("expected 2 hashes, got %d", len(hashes))
	}
	if !hashes["hash-aaa"] {
		t.Fatal("expected hash-aaa in result")
	}
	if !hashes["hash-bbb"] {
		t.Fatal("expected hash-bbb in result")
	}
}

func TestHandleNewSegment_PathTraversal(t *testing.T) {
	dm := &DVRManager{
		logger: logging.NewLogger(),
		jobs:   make(map[string]*DVRJob),
	}
	dm.jobs["hash-1"] = &DVRJob{
		DVRHash:        "hash-1",
		StreamName:     "live+test-stream",
		OutputDir:      "/data/dvr/stream-1/hash-1",
		SyncedSegments: make(map[string]bool),
		Logger:         logging.NewLogger(),
	}

	// filePath outside OutputDir should be rejected before any sync attempt
	dm.HandleNewSegment("live+test-stream", "/other/path/segment.ts")
	dm.HandleNewSegment("live+test-stream", "/data/dvr/stream-1/hash-1-other/segment.ts")
	dm.HandleNewSegment("live+test-stream", "/data/dvr/stream-1/hash-1/../segment.ts")

	if len(dm.jobs["hash-1"].SyncedSegments) != 0 {
		t.Fatal("expected no segments synced after path traversal attempt")
	}
}

func TestHandleNewSegment_UnknownStream(t *testing.T) {
	dm := &DVRManager{
		logger: logging.NewLogger(),
		jobs:   make(map[string]*DVRJob),
	}
	dm.jobs["hash-1"] = &DVRJob{
		DVRHash:        "hash-1",
		StreamName:     "live+test-stream",
		OutputDir:      "/data/dvr/stream-1/hash-1",
		SyncedSegments: make(map[string]bool),
		Logger:         logging.NewLogger(),
	}

	// Non-matching stream name should be a no-op without panicking
	dm.HandleNewSegment("live+unknown-stream", "/data/dvr/stream-1/hash-1/segments/chunk000.ts")

	if len(dm.jobs["hash-1"].SyncedSegments) != 0 {
		t.Fatal("expected no segments synced for unknown stream")
	}
}

func TestStopRecording_NotFound(t *testing.T) {
	dm := &DVRManager{
		logger: logging.NewLogger(),
		jobs:   make(map[string]*DVRJob),
	}

	err := dm.StopRecording("nonexistent-hash")
	if err == nil {
		t.Fatal("expected error for unknown DVR hash")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected error to contain 'not found', got: %s", err.Error())
	}
}

func TestStopRecordingWithSender_RecoversOnDiskRecording(t *testing.T) {
	clearConn()

	storagePath := t.TempDir()
	appconfigtest.Setenv(t, "HELMSMAN_STORAGE_LOCAL_PATH", storagePath)

	dvrHash := "hash-recovered"
	streamID := "stream-1"
	outputDir := filepath.Join(storagePath, "dvr", streamID, dvrHash)
	segmentsDir := filepath.Join(outputDir, "segments")
	if err := os.MkdirAll(segmentsDir, 0755); err != nil {
		t.Fatalf("mkdir segments: %v", err)
	}
	manifest := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:6
#EXTINF:6.000,
segments/seg0.ts
#EXTINF:5.500,
segments/seg1.ts
#EXT-X-ENDLIST`
	manifestPath := filepath.Join(outputDir, dvrHash+".m3u8")
	if err := os.WriteFile(manifestPath, []byte(manifest), 0644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(segmentsDir, "seg0.ts"), []byte("segment-zero"), 0644); err != nil {
		t.Fatalf("write seg0: %v", err)
	}
	if err := os.WriteFile(filepath.Join(segmentsDir, "seg1.ts"), []byte("segment-one"), 0644); err != nil {
		t.Fatalf("write seg1: %v", err)
	}

	dm := &DVRManager{
		logger:      logging.NewLogger(),
		jobs:        make(map[string]*DVRJob),
		storagePath: storagePath,
	}
	var sent []*ipcpb.ControlMessage
	err := dm.StopRecordingWithSender(dvrHash, func(msg *ipcpb.ControlMessage) {
		sent = append(sent, msg)
	})
	if err != nil {
		t.Fatalf("StopRecordingWithSender: %v", err)
	}
	if len(sent) != 1 {
		t.Fatalf("sent messages = %d, want 1", len(sent))
	}
	stopped := sent[0].GetDvrStopped()
	if stopped == nil {
		t.Fatal("expected DVRStopped payload")
	}
	if stopped.GetDvrHash() != dvrHash {
		t.Fatalf("DvrHash = %q, want %q", stopped.GetDvrHash(), dvrHash)
	}
	if stopped.GetStatus() != "completed" {
		t.Fatalf("Status = %q, want completed", stopped.GetStatus())
	}
	if stopped.GetManifestPath() != manifestPath {
		t.Fatalf("ManifestPath = %q, want %q", stopped.GetManifestPath(), manifestPath)
	}
	if stopped.GetDurationSeconds() < 11 {
		t.Fatalf("DurationSeconds = %d, want at least 11", stopped.GetDurationSeconds())
	}
	if stopped.GetSizeBytes() == 0 {
		t.Fatal("SizeBytes should be populated from the recovered output directory")
	}
}

func TestRecoverActiveDVRJobsFromMist_RebuildsJobMap(t *testing.T) {
	clearConn()

	storagePath := t.TempDir()
	dvrHash := "hash-active"
	streamID := "stream-1"
	outputDir := filepath.Join(storagePath, "dvr", streamID, dvrHash)
	segmentsDir := filepath.Join(outputDir, "segments")
	if err := os.MkdirAll(segmentsDir, 0755); err != nil {
		t.Fatalf("mkdir segments: %v", err)
	}
	manifestPath := filepath.Join(outputDir, dvrHash+".m3u8")
	if err := os.WriteFile(manifestPath, []byte(`#EXTM3U
#EXTINF:6.000,
segments/seg0.ts
`), 0644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(segmentsDir, "seg0.ts"), []byte("segment-zero"), 0644); err != nil {
		t.Fatalf("write segment: %v", err)
	}
	// Recovery requires a valid descriptor naming the runtime the live push runs under.
	if err := writeDVRJobMeta(outputDir, dvrJobMeta{InternalName: "internal", SourceRuntimeName: "live+internal"}); err != nil {
		t.Fatalf("write descriptor: %v", err)
	}

	fakeMist := &fakeMistClient{
		pushListItems: []mist.PushInfo{{
			ID:         42,
			StreamName: "live+internal",
			TargetURI:  filepath.Join(outputDir, "segments", "$segmentCounter.ts") + "?m3u8=../" + dvrHash + ".m3u8",
		}},
	}
	// Recovery starts the job's monitor goroutine. Its push and startup checks
	// are pushed past the test, and the monitor stops at cleanup instead of
	// writing into the removed TempDir.
	dm := stopMonitorsAtCleanup(t, &DVRManager{
		logger:              logging.NewLogger(),
		jobs:                make(map[string]*DVRJob),
		storagePath:         storagePath,
		mistClient:          fakeMist,
		pushMonitorInterval: time.Hour,
		startupTimeout:      time.Hour,
	})

	if err := dm.recoverActiveDVRJobsFromMist(storagePath, logging.NewLogger()); err != nil {
		t.Fatalf("recoverActiveDVRJobsFromMist: %v", err)
	}

	job, ok := dm.jobs[dvrHash]
	if !ok {
		t.Fatal("expected recovered DVR job in manager map")
	}
	if job.PushID != 42 {
		t.Fatalf("PushID = %d, want 42", job.PushID)
	}
	if job.StreamName != "live+internal" {
		t.Fatalf("StreamName = %q, want live+internal", job.StreamName)
	}
	if job.TargetURI != fakeMist.pushListItems[0].TargetURI {
		t.Fatalf("TargetURI = %q, want %q", job.TargetURI, fakeMist.pushListItems[0].TargetURI)
	}
	if job.Status != "recording" {
		t.Fatalf("Status = %q, want recording", job.Status)
	}
	if job.ManifestPath != manifestPath {
		t.Fatalf("ManifestPath = %q, want %q", job.ManifestPath, manifestPath)
	}
}

func TestParseManifestSegments(t *testing.T) {
	content := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:6
#EXTINF:6.000,
segments/chunk000.ts
#EXTINF:5.500,
segments/chunk001.ts
#EXTINF:4.200,
segments/chunk002.ts?token=abc
#EXT-X-ENDLIST`

	tmpDir := t.TempDir()
	manifestPath := filepath.Join(tmpDir, "test.m3u8")
	if err := os.WriteFile(manifestPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write manifest: %v", err)
	}

	dm := &DVRManager{logger: logging.NewLogger()}
	segments, err := dm.parseManifestSegments(manifestPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := []string{"chunk000.ts", "chunk001.ts", "chunk002.ts"}
	if len(segments) != len(expected) {
		t.Fatalf("expected %d segments, got %d: %v", len(expected), len(segments), segments)
	}
	for i, seg := range segments {
		if seg != expected[i] {
			t.Fatalf("segment %d: expected %q, got %q", i, expected[i], seg)
		}
	}
}

func TestCalculateRetryDelay(t *testing.T) {
	dm := &DVRManager{logger: logging.NewLogger()}

	cases := []struct {
		retryCount int
		want       time.Duration
	}{
		{0, 5 * time.Second},
		{1, 10 * time.Second},
		{2, 20 * time.Second},
		{3, 40 * time.Second},
		{4, 60 * time.Second},  // capped at MaxRetryDelay
		{5, 60 * time.Second},  // still capped
		{10, 60 * time.Second}, // still capped
	}

	for _, tc := range cases {
		got := dm.calculateRetryDelay(tc.retryCount)
		if got != tc.want {
			t.Errorf("calculateRetryDelay(%d) = %v, want %v", tc.retryCount, got, tc.want)
		}
	}
}

func TestGetActiveJobs(t *testing.T) {
	dm := &DVRManager{
		logger: logging.NewLogger(),
		jobs:   make(map[string]*DVRJob),
	}
	dm.jobs["hash-1"] = &DVRJob{DVRHash: "hash-1", Status: "recording"}
	dm.jobs["hash-2"] = &DVRJob{DVRHash: "hash-2", Status: "starting"}
	dm.jobs["hash-3"] = &DVRJob{DVRHash: "hash-3", Status: "stopped"}

	result := dm.GetActiveJobs()
	if len(result) != 3 {
		t.Fatalf("expected 3 jobs, got %d", len(result))
	}

	expectations := map[string]string{
		"hash-1": "recording",
		"hash-2": "starting",
		"hash-3": "stopped",
	}
	for hash, wantStatus := range expectations {
		gotStatus, ok := result[hash]
		if !ok {
			t.Fatalf("missing hash %s in result", hash)
		}
		if gotStatus != wantStatus {
			t.Fatalf("hash %s: expected status %q, got %q", hash, wantStatus, gotStatus)
		}
	}
}

func TestSyncSpecificSegment_AlreadySynced(t *testing.T) {
	storeConn(&fakeControlStream{}, "dvr-node")
	t.Cleanup(func() { clearConn() })

	job := &DVRJob{
		DVRHash:        "hash-sync",
		StreamName:     "live+test",
		OutputDir:      t.TempDir(),
		SyncedSegments: map[string]bool{"chunk000.ts": true},
		Logger:         logging.NewLogger(),
	}

	dm := &DVRManager{logger: logging.NewLogger()}

	// syncSpecificSegment should return early for already-synced segment
	// without calling RecordDVRSegment (which would fail with no stream)
	dm.syncSpecificSegment(job, filepath.Join(job.OutputDir, "segments", "chunk000.ts"))

	if len(job.SyncedSegments) != 1 {
		t.Fatalf("expected SyncedSegments to be unchanged, got %v", job.SyncedSegments)
	}
}

func TestStartRecording_AlreadyActive(t *testing.T) {
	dm := &DVRManager{
		logger:      logging.NewLogger(),
		jobs:        make(map[string]*DVRJob),
		storagePath: t.TempDir(),
	}
	dm.jobs["hash-dup"] = &DVRJob{DVRHash: "hash-dup", Status: "recording"}

	err := dm.StartRecording("hash-dup", "stream-1", "internal-1", "live+internal-1", "http://source", nil, nil)
	if err == nil {
		t.Fatal("expected error for duplicate hash")
	}
	if !strings.Contains(err.Error(), "already active") {
		t.Fatalf("expected 'already active' error, got: %s", err.Error())
	}
}

// seedOnDiskDVR writes a minimal on-disk DVR layout and returns its output dir.
func seedOnDiskDVR(t *testing.T, storagePath, streamID, dvrHash string) string {
	t.Helper()
	outputDir := filepath.Join(storagePath, "dvr", streamID, dvrHash)
	segmentsDir := filepath.Join(outputDir, "segments")
	if err := os.MkdirAll(segmentsDir, 0755); err != nil {
		t.Fatalf("mkdir segments: %v", err)
	}
	manifest := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.000,\nsegments/seg0.ts\n#EXT-X-ENDLIST"
	if err := os.WriteFile(filepath.Join(outputDir, dvrHash+".m3u8"), []byte(manifest), 0644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(segmentsDir, "seg0.ts"), []byte("seg-zero"), 0644); err != nil {
		t.Fatalf("write seg0: %v", err)
	}
	return outputDir
}

// The on-disk recovery stop (in-memory job lost after a restart) must confirm the
// writer is stopped: a live Mist push for this DVR (matched by the hash in its
// target, since the stream name is unknown here) is stopped BEFORE completion.
func TestStopRecoveredRecording_StopsLivePushBeforeCompletion(t *testing.T) {
	clearConn()
	storagePath := t.TempDir()
	appconfigtest.Setenv(t, "HELMSMAN_STORAGE_LOCAL_PATH", storagePath)
	dvrHash := "hash-recovered-live"
	seedOnDiskDVR(t, storagePath, "stream-1", dvrHash)

	mc := &fakeMistClient{pushListItems: []mist.PushInfo{
		{ID: 99, StreamName: "live+x", TargetURI: "/data/dvr/s/" + dvrHash + "/segments/$c.ts"},
	}}
	dm := &DVRManager{logger: logging.NewLogger(), jobs: make(map[string]*DVRJob), storagePath: storagePath, mistClient: mc}

	var sent []*ipcpb.ControlMessage
	if err := dm.StopRecordingWithSender(dvrHash, func(m *ipcpb.ControlMessage) { sent = append(sent, m) }); err != nil {
		t.Fatalf("StopRecordingWithSender: %v", err)
	}
	if mc.pushStopCalls != 1 || mc.lastStopID != 99 {
		t.Fatalf("recovery must stop the live push (id 99) before completing; stopCalls=%d lastStopID=%d", mc.pushStopCalls, mc.lastStopID)
	}
	if len(sent) != 1 || sent[0].GetDvrStopped() == nil {
		t.Fatalf("expected a single DVRStopped completion, got %d messages", len(sent))
	}
}

// A recovered stop deferred because the recording's push is absent but its
// absence has not converged completes on Helmsman as soon as the evidence
// converges: each deferral schedules the next observation at the moment it can
// count. Foghorn's re-sends of an unacknowledged stop back off up to an hour,
// so waiting for them to supply the observations held the obligation for
// minutes to hours after the node returned.
func TestStopRecoveredRecording_CompletesWhenAbsenceConverges(t *testing.T) {
	clearConn()
	storagePath := t.TempDir()
	appconfigtest.Setenv(t, "HELMSMAN_STORAGE_LOCAL_PATH", storagePath)
	dvrHash := "hash-recovered-absent"
	seedOnDiskDVR(t, storagePath, "stream-1", dvrHash)

	now := time.Unix(3_000_000, 0)
	start := now
	type scheduled struct {
		delay time.Duration
		fn    func()
	}
	var queue []scheduled
	dm := &DVRManager{
		logger: logging.NewLogger(), jobs: make(map[string]*DVRJob), storagePath: storagePath,
		mistClient: &fakeMistClient{}, // empty PushList: the recording's push is absent
		nowFn:      func() time.Time { return now },
		afterFn:    func(d time.Duration, f func()) { queue = append(queue, scheduled{d, f}) },
	}
	var sent []*ipcpb.ControlMessage
	if err := dm.StopRecordingWithSender(dvrHash, func(m *ipcpb.ControlMessage) { sent = append(sent, m) }); err != nil {
		t.Fatalf("StopRecordingWithSender: %v", err)
	}
	if len(sent) != 0 {
		t.Fatalf("first absent observation must defer, got %d messages", len(sent))
	}
	for steps := 0; len(sent) == 0; steps++ {
		if len(queue) != 1 {
			t.Fatalf("after %s the deferred stop has %d scheduled re-observations, want 1 (it would wait for Foghorn to re-send it)", now.Sub(start), len(queue))
		}
		if steps > dvrAbsenceThreshold+2 {
			t.Fatalf("deferred stop did not converge after %d re-observations", steps)
		}
		next := queue[0]
		queue = queue[1:]
		now = now.Add(next.delay)
		next.fn()
	}
	if elapsed := now.Sub(start); elapsed != dvrAbsenceGrace {
		t.Fatalf("deferred stop completed after %s, want exactly the %s absence grace", elapsed, dvrAbsenceGrace)
	}
	if len(queue) != 0 {
		t.Fatalf("a completed stop left %d re-observations scheduled", len(queue))
	}
	if len(sent) != 1 || sent[0].GetDvrStopped().GetStatus() != "completed" || sent[0].GetDvrStopped().GetDvrHash() != dvrHash {
		t.Fatalf("want one DVRStopped{completed} for %s, got %v", dvrHash, sent)
	}
}

// If the recovery stop cannot list pushes, it must NOT report completion (a live
// writer may remain); the durable stop obligation re-drives it.
func TestStopRecoveredRecording_ListFailureEmitsNoCompletion(t *testing.T) {
	clearConn()
	storagePath := t.TempDir()
	appconfigtest.Setenv(t, "HELMSMAN_STORAGE_LOCAL_PATH", storagePath)
	dvrHash := "hash-recovered-listfail"
	seedOnDiskDVR(t, storagePath, "stream-1", dvrHash)

	mc := &fakeMistClient{pushListErr: errTestListFail}
	dm := &DVRManager{logger: logging.NewLogger(), jobs: make(map[string]*DVRJob), storagePath: storagePath, mistClient: mc}

	var sent []*ipcpb.ControlMessage
	if err := dm.StopRecordingWithSender(dvrHash, func(m *ipcpb.ControlMessage) { sent = append(sent, m) }); err != nil {
		t.Fatalf("StopRecordingWithSender: %v", err)
	}
	if len(sent) != 0 {
		t.Fatalf("no completion may be emitted when the push list cannot be confirmed, got %d messages", len(sent))
	}
}

// The stop tombstone closes the stop-overtakes-start race: a stop at a generation
// supersedes any start at a lower-or-equal generation for the same hash, but never a
// strictly-newer start or an unrelated hash.
func TestDVRStopTombstoneSupersedesStart(t *testing.T) {
	dm := &DVRManager{logger: logging.NewLogger(), jobs: make(map[string]*DVRJob)}
	dm.recordDVRStopTombstone("hash-race", 2)

	if !dm.dvrStartSupersededByStop("hash-race", 1) {
		t.Fatal("a start below the stop generation must be superseded")
	}
	if !dm.dvrStartSupersededByStop("hash-race", 2) {
		t.Fatal("a start at the stop generation must be superseded (stop is terminal)")
	}
	if dm.dvrStartSupersededByStop("hash-race", 3) {
		t.Fatal("a strictly-newer start must NOT be superseded by an older stop")
	}
	if dm.dvrStartSupersededByStop("other-hash", 1) {
		t.Fatal("an unrelated hash must not be superseded")
	}
}
