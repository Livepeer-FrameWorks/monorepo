package control

import (
	"os"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A stopped recording whose unsynced segment file vanishes from disk reports
// it missing, so Foghorn records the loss as proven instead of awaiting the
// segment, and the stopped recording's sync ends.
func TestStoppedRecordingReportsAVanishedSegmentMissing(t *testing.T) {
	oldEvery := stoppedRecordingSyncEvery
	stoppedRecordingSyncEvery = 10 * time.Millisecond
	t.Cleanup(func() { stoppedRecordingSyncEvery = oldEvery })
	resetControlState(t)
	resetTestOutbox(t)
	appconfigtest.Setenv(t, "FRAMEWORKS_CONTROL_OUTBOX_DIR", t.TempDir())
	stream := connectFake(t)
	drops := make(chan *ipcpb.DVRSegmentDropped, 4)
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			select {
			case msg := <-stream.sendCh:
				if req := msg.GetRecordDvrSegmentRequest(); req != nil {
					handleRecordDVRSegmentResponse(rejectSegment(req))
				}
				if drop := msg.GetDvrSegmentDropped(); drop != nil {
					drops <- drop
				}
			case <-done:
				return
			}
		}
	}()
	job, segPath := segmentSyncJob(t)
	dm := newDVRManagerWithMist(t, &fakeMistClient{})
	var now atomic.Int64
	now.Store(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).UnixNano())
	dm.nowFn = func() time.Time { return time.Unix(0, now.Load()) }

	dm.syncNewSegments(job)
	if err := os.Remove(segPath); err != nil {
		t.Fatal(err)
	}
	now.Add(int64(time.Minute))

	select {
	case drop := <-drops:
		if drop.GetSegmentName() != "56_34.ts" || drop.GetWasUploaded() || drop.GetMediaStartMs() <= 0 {
			t.Fatalf("drop report = %+v, want 56_34.ts missing before upload with its timing", drop)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stopped recording never reported its vanished segment missing")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		dm.mutex.Lock()
		_, running := dm.stoppedSyncs[job.DVRHash]
		dm.mutex.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stopped recording's sync kept running after its missing segment was reported")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// While Mist still writes the recording, the newest playlist entry is not
// reported missing: only entries the writer has moved past are.
func TestRunningRecordingReportsOnlyEntriesTheWriterMovedPast(t *testing.T) {
	resetControlState(t)
	resetTestOutbox(t)
	appconfigtest.Setenv(t, "FRAMEWORKS_CONTROL_OUTBOX_DIR", t.TempDir())
	stream := connectFake(t)
	drops := make(chan *ipcpb.DVRSegmentDropped, 4)
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			select {
			case msg := <-stream.sendCh:
				if req := msg.GetRecordDvrSegmentRequest(); req != nil {
					handleRecordDVRSegmentResponse(rejectSegment(req))
				}
				if drop := msg.GetDvrSegmentDropped(); drop != nil {
					drops <- drop
				}
			case <-done:
				return
			}
		}
	}()
	job, segPath := segmentSyncJob(t)
	job.SyncedSegments = map[string]bool{}
	if err := os.Remove(segPath); err != nil {
		t.Fatal(err)
	}
	dm := newDVRManagerWithMist(t, &fakeMistClient{})

	dm.syncNewSegmentsOnTick(job)
	var reported []string
	timeout := time.After(2 * time.Second)
collect:
	for {
		select {
		case drop := <-drops:
			reported = append(reported, drop.GetSegmentName())
			timeout = time.After(200 * time.Millisecond)
		case <-timeout:
			break collect
		}
	}
	if len(reported) != 1 || reported[0] != "56_33.ts" {
		t.Fatalf("reported missing = %v, want only 56_33.ts: 56_34.ts is the entry the writer may still be on", reported)
	}
}
