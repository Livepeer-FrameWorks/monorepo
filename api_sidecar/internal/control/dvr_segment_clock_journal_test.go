package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Mist's DVR playlist is a rolling window (targetAge/maxEntries with nounlink): a segment leaves the playlist while
// its file stays. A segment whose ledger record does not succeed while the playlist lists it (control stream down,
// Foghorn refusing or timing out its records) must still be recordable afterwards with the timing the playlist gave
// it.
const (
	rollingPlaylistBefore = "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:33\n" +
		"#EXT-X-PROGRAM-DATE-TIME:2026-12-02T05:30:18.000Z\n#EXTINF:6.000,\nsegments/rec_30_123.ts\n" +
		"#EXT-X-PROGRAM-DATE-TIME:2026-12-02T05:30:24.000Z\n#EXTINF:6.000,\nsegments/rec_30_124.ts\n"
	rollingPlaylistAfter = "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:34\n" +
		"#EXT-X-PROGRAM-DATE-TIME:2026-12-02T05:30:24.000Z\n#EXTINF:6.000,\nsegments/rec_30_124.ts\n" +
		"#EXT-X-PROGRAM-DATE-TIME:2026-12-02T05:30:30.000Z\n#EXTINF:6.000,\nsegments/rec_30_125.ts\n"
)

var rec123StartMs = time.Date(2026, 12, 2, 5, 30, 18, 0, time.UTC).UnixMilli()

func rollingPlaylistJob(t *testing.T) *DVRJob {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "segments"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"rec_30_123.ts", "rec_30_124.ts", "rec_30_125.ts"} {
		if err := os.WriteFile(filepath.Join(dir, "segments", name), []byte("ts-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	manifestPath := filepath.Join(dir, "dvrhash.m3u8")
	if err := os.WriteFile(manifestPath, []byte(rollingPlaylistBefore), 0o644); err != nil {
		t.Fatal(err)
	}
	return &DVRJob{
		DVRHash: "dvrhash", OutputDir: dir, ManifestPath: manifestPath, Logger: logging.NewLogger(),
		SyncedSegments: map[string]bool{}, UnmarkedSegments: map[string]uint64{},
	}
}

func rollPlaylist(t *testing.T, job *DVRJob) {
	t.Helper()
	if err := os.WriteFile(job.ManifestPath, []byte(rollingPlaylistAfter), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunningRecordingRecordsASegmentThatLeftThePlaylistWhileTheLedgerWasUnreachable(t *testing.T) {
	resetControlState(t)
	clearConn()
	job := rollingPlaylistJob(t)
	dm := newDVRManagerWithMist(t, &fakeMistClient{})

	// The control stream is down while the playlist still lists rec_30_123.ts.
	dm.syncNewSegmentsOnTick(job)
	rollPlaylist(t, job)

	stream := connectFake(t)
	recorded := make(chan *ipcpb.RecordDVRSegmentRequest, 8)
	serveSegmentLedger(t, stream, false, nil, func(req *ipcpb.RecordDVRSegmentRequest) *ipcpb.RecordDVRSegmentResponse {
		recorded <- req
		return &ipcpb.RecordDVRSegmentResponse{RequestId: req.GetRequestId(), Accepted: true}
	})
	dm.syncNewSegmentsOnTick(job)

	got := map[string]*ipcpb.RecordDVRSegmentRequest{}
	for len(recorded) > 0 {
		req := <-recorded
		got[req.GetSegmentName()] = req
	}
	req := got["rec_30_123.ts"]
	if req == nil {
		t.Fatalf("records = %v; rec_30_123.ts left the rolling playlist while the ledger was unreachable and was never recorded", keys(got))
	}
	if req.GetMediaStartMs() != rec123StartMs || req.GetDurationMs() != 6000 || req.GetMediaEndMs() != rec123StartMs+6000 {
		t.Fatalf("rec_30_123.ts timing %d-%d (%d ms), want the playlist's %d-%d (6000 ms)",
			req.GetMediaStartMs(), req.GetMediaEndMs(), req.GetDurationMs(), rec123StartMs, rec123StartMs+6000)
	}
}

// After the recording stopped, reconciliation offers the segment the playlist no longer lists with its journaled
// timing instead of skipping it as an untracked file without timing.
func TestReconcileRecordsAnUntrackedSegmentWithTheTimingThePlaylistOnceGaveIt(t *testing.T) {
	resetControlState(t)
	clearConn()
	job := rollingPlaylistJob(t)
	dm := newDVRManagerWithMist(t, &fakeMistClient{})
	dm.syncNewSegmentsOnTick(job)
	rollPlaylist(t, job)

	prevDM := dvrManager
	dvrManager = dm
	t.Cleanup(func() { dvrManager = prevDM })
	stream := connectFake(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = reconcileSingleDVR(context.Background(), "dvrhash", job.OutputDir, logging.NewLogger())
	}()
	restore := waitForControlMessage(t, stream.sendCh, "restore local segment index request").GetRestoreLocalSegmentIndexRequest()
	handleRestoreLocalSegmentIndexResponse(&ipcpb.RestoreLocalSegmentIndexResponse{
		RequestId: restore.GetRequestId(), DvrHash: "dvrhash",
		Segments: []*ipcpb.DVRSegmentRef{
			{SegmentName: "rec_30_124.ts", Status: "uploaded", MediaStartMs: rec123StartMs + 6000, MediaEndMs: rec123StartMs + 12000, DurationMs: 6000},
			{SegmentName: "rec_30_125.ts", Status: "uploaded", MediaStartMs: rec123StartMs + 12000, MediaEndMs: rec123StartMs + 18000, DurationMs: 6000},
		},
	})
	var record *ipcpb.RecordDVRSegmentRequest
	select {
	case msg := <-stream.sendCh:
		record = msg.GetRecordDvrSegmentRequest()
	case <-done:
		t.Fatal("reconcile skipped rec_30_123.ts as an untracked file without playlist timing; the playlist gave it timing before it rolled out")
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for the record of rec_30_123.ts")
	}
	if record == nil || record.GetSegmentName() != "rec_30_123.ts" || !record.GetRecoveryInsert() ||
		record.GetMediaStartMs() != rec123StartMs || record.GetDurationMs() != 6000 {
		t.Fatalf("record = %+v, want a recovery record of rec_30_123.ts at %d for 6000 ms", record, rec123StartMs)
	}
	handleRecordDVRSegmentResponse(&ipcpb.RecordDVRSegmentResponse{
		RequestId: record.GetRequestId(), DvrHash: "dvrhash", SegmentName: "rec_30_123.ts", Accepted: true,
	})
	waitForTestDone(t, done, "reconcile single dvr")
}

func TestSegmentClockJournalSkipsATornLineAndKeepsTheLastTiming(t *testing.T) {
	dir := t.TempDir()
	known := map[string]dvrSegmentClock{}
	first := dvrSegmentClock{name: "a_00_1.ts", startMs: 1000, durationMs: 6000}
	if err := journalSegmentClocks(dir, known, []dvrSegmentClock{first, {name: "a_00_2.ts"}}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, dvrSegmentClockJournalFile), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	// A crash cut "a_00_3.ts\t7000\t6000\n" short; its prefix parses as a valid but wrong line.
	if _, writeErr := f.WriteString("a_00_3.ts\t7000\t60"); writeErr != nil {
		t.Fatal(writeErr)
	}
	_ = f.Close()
	if torn, readErr := readSegmentClockJournal(dir); readErr != nil || len(torn) != 1 {
		t.Fatalf("journal with a torn tail = %+v, %v; want only a_00_1.ts", torn, readErr)
	}
	reused := dvrSegmentClock{name: "a_00_1.ts", startMs: 9000, durationMs: 5000}
	if appendErr := journalSegmentClocks(dir, map[string]dvrSegmentClock{}, []dvrSegmentClock{reused}); appendErr != nil {
		t.Fatal(appendErr)
	}
	got, err := readSegmentClockJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["a_00_1.ts"] != reused {
		t.Fatalf("journal = %+v, want only a_00_1.ts with its last timing %+v", got, reused)
	}
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A recording that runs for days keeps its journal bounded: entries of segments that are synced or whose file is gone
// are dropped once the playlist no longer lists them.
func TestSegmentClockJournalDropsEntriesWhoseFileIsGone(t *testing.T) {
	resetControlState(t)
	job := rollingPlaylistJob(t)
	var old []dvrSegmentClock
	for i := 0; i < segmentClockJournalCompactAfter+10; i++ {
		old = append(old, dvrSegmentClock{name: fmt.Sprintf("old_00_%d.ts", i), startMs: int64(1000 + i*6000), durationMs: 6000})
	}
	if err := journalSegmentClocks(job.OutputDir, map[string]dvrSegmentClock{}, old); err != nil {
		t.Fatal(err)
	}
	stream := connectFake(t)
	serveSegmentLedger(t, stream, false, nil, func(req *ipcpb.RecordDVRSegmentRequest) *ipcpb.RecordDVRSegmentResponse {
		return &ipcpb.RecordDVRSegmentResponse{RequestId: req.GetRequestId(), Accepted: true}
	})
	dm := newDVRManagerWithMist(t, &fakeMistClient{})
	dm.syncNewSegmentsOnTick(job)
	rollPlaylist(t, job)
	dm.syncNewSegmentsOnTick(job)

	got, err := readSegmentClockJournal(job.OutputDir)
	if err != nil {
		t.Fatal(err)
	}
	for name := range got {
		if strings.HasPrefix(name, "old_") {
			t.Fatalf("journal still holds %s, a segment outside the playlist whose file is gone (%d entries)", name, len(got))
		}
	}
	if got["rec_30_124.ts"].startMs == 0 || got["rec_30_125.ts"].startMs == 0 {
		t.Fatalf("journal = %v, want the playlist's segments", keys(got))
	}
}

// The journal file stays under its cap: an append that would pass it rewrites the journal from the entries still
// known, and one that still does not fit is refused.
func TestSegmentClockJournalStaysUnderItsCap(t *testing.T) {
	prev := maxSegmentClockJournalBytes
	maxSegmentClockJournalBytes = 200
	t.Cleanup(func() { maxSegmentClockJournalBytes = prev })
	dir := t.TempDir()
	known := map[string]dvrSegmentClock{}
	for i := 0; i < 8; i++ {
		c := dvrSegmentClock{name: fmt.Sprintf("s_00_%d.ts", i), startMs: int64(1000 + i), durationMs: 6000}
		if err := journalSegmentClocks(dir, known, []dvrSegmentClock{c}); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			delete(known, c.name) // the pass dropped a synced segment's entry
		}
	}
	info, err := os.Stat(filepath.Join(dir, dvrSegmentClockJournalFile))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > maxSegmentClockJournalBytes {
		t.Fatalf("journal is %d bytes, cap %d", info.Size(), maxSegmentClockJournalBytes)
	}
	big := make([]dvrSegmentClock, 0, 20)
	for i := 0; i < 20; i++ {
		big = append(big, dvrSegmentClock{name: fmt.Sprintf("b_00_%d.ts", i), startMs: int64(5000 + i), durationMs: 6000})
	}
	if err := journalSegmentClocks(dir, known, big); !errors.Is(err, errSegmentClockJournalFull) {
		t.Fatalf("append past the cap = %v, want errSegmentClockJournalFull", err)
	}
	if info, _ := os.Stat(filepath.Join(dir, dvrSegmentClockJournalFile)); info.Size() > maxSegmentClockJournalBytes {
		t.Fatalf("journal grew to %d bytes past its cap", info.Size())
	}
}
