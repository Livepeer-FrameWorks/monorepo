package control

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

const segmentSyncManifest = "#EXTM3U\n#EXT-X-PROGRAM-DATE-TIME:2026-09-26T13:56:31.491Z\n#EXTINF:6.000,\nsegments/56_33.ts\n#EXT-X-PROGRAM-DATE-TIME:2026-09-26T13:56:35.473Z\n#EXTINF:4.344,\nsegments/56_34.ts\n"

// segmentSyncJob is a recording whose manifest lists 56_33.ts (already synced) and 56_34.ts (not yet offered).
func segmentSyncJob(t *testing.T) (*DVRJob, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "segments"), 0o755); err != nil {
		t.Fatal(err)
	}
	segPath := filepath.Join(dir, "segments", "56_34.ts")
	if err := os.WriteFile(segPath, []byte("ts-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(dir, "dvrhash.m3u8")
	if err := os.WriteFile(manifestPath, []byte(segmentSyncManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	return &DVRJob{
		DVRHash: "dvrhash", OutputDir: dir, ManifestPath: manifestPath, Logger: logging.NewLogger(),
		SyncedSegments: map[string]bool{"56_33.ts": true}, UnmarkedSegments: map[string]uint64{},
	}, segPath
}

// segmentLedger answers RecordDVRSegment requests from the fake control stream with answer, except that it holds
// the first request while hold is set, until release is closed.
type segmentLedger struct {
	mu       sync.Mutex
	requests []string
	held     chan *ipcpb.RecordDVRSegmentRequest
}

func serveSegmentLedger(t *testing.T, stream *fakeControlStream, hold bool, release <-chan struct{}, answer func(*ipcpb.RecordDVRSegmentRequest) *ipcpb.RecordDVRSegmentResponse) *segmentLedger {
	t.Helper()
	ledger := &segmentLedger{held: make(chan *ipcpb.RecordDVRSegmentRequest, 1)}
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			select {
			case msg := <-stream.sendCh:
				req := msg.GetRecordDvrSegmentRequest()
				if req == nil {
					continue
				}
				ledger.mu.Lock()
				ledger.requests = append(ledger.requests, req.GetSegmentName())
				first := len(ledger.requests) == 1
				ledger.mu.Unlock()
				if first && hold {
					ledger.held <- req
					go func() {
						<-release
						handleRecordDVRSegmentResponse(answer(req))
					}()
					continue
				}
				handleRecordDVRSegmentResponse(answer(req))
			case <-done:
				return
			}
		}
	}()
	return ledger
}

func (l *segmentLedger) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.requests)
}

func rejectSegment(req *ipcpb.RecordDVRSegmentRequest) *ipcpb.RecordDVRSegmentResponse {
	return &ipcpb.RecordDVRSegmentResponse{RequestId: req.GetRequestId(), Reason: "insert_failed"}
}

// The periodic pass must not offer a segment whose RECORDING_SEGMENT record is still waiting for Foghorn: each copy
// costs Foghorn a ledger transaction and a node refresh, and the first answer settles the segment anyway.
func TestSyncNewSegmentsSkipsSegmentWithRecordInFlight(t *testing.T) {
	stream := connectFake(t)
	release := make(chan struct{})
	ledger := serveSegmentLedger(t, stream, true, release, rejectSegment)
	job, segPath := segmentSyncJob(t)
	dm := newDVRManagerWithMist(t, &fakeMistClient{})

	triggerDone := make(chan struct{})
	go func() {
		defer close(triggerDone)
		dm.syncSpecificSegment(job, segPath)
	}()
	select {
	case <-ledger.held:
	case <-time.After(5 * time.Second):
		t.Fatal("the trigger sync sent no record")
	}

	dm.syncNewSegmentsOnTick(job)
	if n := ledger.count(); n != 1 {
		t.Fatalf("%d records sent for 56_34.ts while the first was in flight, want 1", n)
	}
	close(release)
	select {
	case <-triggerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the trigger sync did not finish")
	}
}

// The pass before a recording reports its end waits for a segment's running record instead of skipping it, and
// offers the segment only when that record did not settle it.
func TestFinalSegmentSyncWaitsForTheRecordInFlight(t *testing.T) {
	for _, settled := range []bool{true, false} {
		t.Run(map[bool]string{true: "settled", false: "refused"}[settled], func(t *testing.T) {
			stream := connectFake(t)
			release := make(chan struct{})
			ledger := serveSegmentLedger(t, stream, true, release, func(req *ipcpb.RecordDVRSegmentRequest) *ipcpb.RecordDVRSegmentResponse {
				return &ipcpb.RecordDVRSegmentResponse{RequestId: req.GetRequestId(), Accepted: settled, Reason: "insert_failed"}
			})
			job, segPath := segmentSyncJob(t)
			dm := newDVRManagerWithMist(t, &fakeMistClient{})

			go dm.syncSpecificSegment(job, segPath)
			select {
			case <-ledger.held:
			case <-time.After(5 * time.Second):
				t.Fatal("the trigger sync sent no record")
			}
			finalDone := make(chan struct{})
			go func() {
				defer close(finalDone)
				dm.syncNewSegments(job)
			}()
			select {
			case <-finalDone:
				t.Fatal("the final pass returned while the trigger's record was in flight")
			case <-time.After(200 * time.Millisecond):
			}
			close(release)
			select {
			case <-finalDone:
			case <-time.After(5 * time.Second):
				t.Fatal("the final pass did not finish after the record was answered")
			}
			want := 2
			if settled {
				want = 1
			}
			if n := ledger.count(); n != want {
				t.Fatalf("%d records sent for 56_34.ts, want %d", n, want)
			}
		})
	}
}

// A segment Foghorn refused is offered again by the periodic pass only after a growing delay, not on every tick.
func TestSyncNewSegmentsBacksOffARejectedSegment(t *testing.T) {
	stream := connectFake(t)
	ledger := serveSegmentLedger(t, stream, false, nil, rejectSegment)
	job, _ := segmentSyncJob(t)
	dm := newDVRManagerWithMist(t, &fakeMistClient{})
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	dm.nowFn = func() time.Time { return now }

	dm.syncNewSegmentsOnTick(job)
	if n := ledger.count(); n != 1 {
		t.Fatalf("first pass sent %d records, want 1", n)
	}
	now = now.Add(10 * time.Second)
	dm.syncNewSegmentsOnTick(job)
	if n := ledger.count(); n != 1 {
		t.Fatalf("the pass 10 s after a refusal sent %d records in total, want 1", n)
	}
	now = now.Add(10 * time.Minute)
	dm.syncNewSegmentsOnTick(job)
	if n := ledger.count(); n != 2 {
		t.Fatalf("the pass after the backoff sent %d records in total, want 2", n)
	}
}

// A mark the durable outbox saved is delivered on reconnect. Queuing it for retry as well sends it twice.
func TestPersistedUploadMarkIsNotRequeued(t *testing.T) {
	resetControlState(t)
	resetTestOutbox(t)
	outboxDir := t.TempDir()
	appconfigtest.Setenv(t, "FRAMEWORKS_CONTROL_OUTBOX_DIR", outboxDir)
	stream := connectFake(t)
	// The connection drops while the segment uploads, so the mark that follows is saved for reconnect.
	upload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		clearConn()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upload.Close)
	serveSegmentLedger(t, stream, false, nil, func(req *ipcpb.RecordDVRSegmentRequest) *ipcpb.RecordDVRSegmentResponse {
		return &ipcpb.RecordDVRSegmentResponse{RequestId: req.GetRequestId(), Accepted: true, PresignedPutUrl: upload.URL + "/put"}
	})
	job, segPath := segmentSyncJob(t)
	dm := newDVRManagerWithMist(t, &fakeMistClient{})

	dm.syncSpecificSegment(job, segPath)
	if !job.SyncedSegments["56_34.ts"] {
		t.Fatal("the uploaded segment is not synced")
	}
	if _, queued := job.UnmarkedSegments["56_34.ts"]; queued {
		t.Fatal("a mark the durable outbox saved was also queued for retry")
	}
	rows, err := filepath.Glob(filepath.Join(outboxDir, "*.pb"))
	if err != nil || len(rows) != 1 {
		t.Fatalf("durable outbox rows = %v (%v), want the one saved mark", rows, err)
	}

	// A retry whose mark the outbox saved is settled the same way.
	job.UnmarkedSegments["56_33.ts"] = 8
	dm.retryUnmarkedSegments(job)
	if _, queued := job.UnmarkedSegments["56_33.ts"]; queued {
		t.Fatal("a retried mark the durable outbox saved stayed queued for another retry")
	}
}

// A segment the final pass could not settle keeps being offered after the recording stops: Foghorn's finalization
// records it lost_local after about a minute, and the node's next offer with the same timing heals and stores it.
func TestStoppedRecordingKeepsOfferingItsUnsyncedSegment(t *testing.T) {
	oldEvery := stoppedRecordingSyncEvery
	stoppedRecordingSyncEvery = 10 * time.Millisecond
	t.Cleanup(func() { stoppedRecordingSyncEvery = oldEvery })
	stream := connectFake(t)
	var puts atomic.Int32
	upload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		puts.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upload.Close)
	var refuse atomic.Bool
	refuse.Store(true)
	ledger := serveSegmentLedger(t, stream, false, nil, func(req *ipcpb.RecordDVRSegmentRequest) *ipcpb.RecordDVRSegmentResponse {
		if refuse.Load() {
			return rejectSegment(req)
		}
		return &ipcpb.RecordDVRSegmentResponse{RequestId: req.GetRequestId(), Accepted: true, PresignedPutUrl: upload.URL + "/put"}
	})
	job, _ := segmentSyncJob(t)
	dm := newDVRManagerWithMist(t, &fakeMistClient{})
	var now atomic.Int64
	now.Store(time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC).UnixNano())
	dm.nowFn = func() time.Time { return time.Unix(0, now.Load()) }

	dm.syncNewSegments(job)
	if n := ledger.count(); n != 1 {
		t.Fatalf("the final pass sent %d records, want 1", n)
	}
	refuse.Store(false)
	now.Add(int64(time.Minute))

	deadline := time.Now().Add(5 * time.Second)
	for {
		job.syncMutex.Lock()
		synced := job.SyncedSegments["56_34.ts"]
		job.syncMutex.Unlock()
		if synced && puts.Load() == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the recording stopped: %d records, %d uploads, segment synced %v; want the refused segment offered again and uploaded", ledger.count(), puts.Load(), synced)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for {
		dm.mutex.Lock()
		_, running := dm.stoppedSyncs[job.DVRHash]
		dm.mutex.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stopped recording's sync kept running after its last segment was stored")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := ledger.count(); n != 2 {
		t.Fatalf("%d records sent in total, want 2", n)
	}
}

// A segment the recording no longer takes is not offered again after the recording stops.
func TestStoppedRecordingDoesNotOfferASegmentItsRecordingRefuses(t *testing.T) {
	oldEvery := stoppedRecordingSyncEvery
	stoppedRecordingSyncEvery = 10 * time.Millisecond
	t.Cleanup(func() { stoppedRecordingSyncEvery = oldEvery })
	stream := connectFake(t)
	ledger := serveSegmentLedger(t, stream, false, nil, func(req *ipcpb.RecordDVRSegmentRequest) *ipcpb.RecordDVRSegmentResponse {
		return &ipcpb.RecordDVRSegmentResponse{RequestId: req.GetRequestId(), Reason: "dvr_terminal"}
	})
	job, _ := segmentSyncJob(t)
	dm := newDVRManagerWithMist(t, &fakeMistClient{})

	dm.syncNewSegments(job)
	time.Sleep(100 * time.Millisecond)
	if n := ledger.count(); n != 1 {
		t.Fatalf("%d records sent for a segment the stopped recording refuses, want 1", n)
	}
}

// Mist does not repeat a RECORDING_SEGMENT that found no Helmsman. The periodic
// pass offers and uploads that segment from the recording's playlist.
func TestPeriodicSyncStoresASegmentWhoseTriggerWasLost(t *testing.T) {
	stream := connectFake(t)
	var uploaded atomic.Int32
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); string(body) == "ts-bytes" {
			uploaded.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer storage.Close()
	ledger := serveSegmentLedger(t, stream, false, nil, func(req *ipcpb.RecordDVRSegmentRequest) *ipcpb.RecordDVRSegmentResponse {
		return &ipcpb.RecordDVRSegmentResponse{RequestId: req.GetRequestId(), Accepted: true, PresignedPutUrl: storage.URL}
	})
	job, _ := segmentSyncJob(t)
	dm := newDVRManagerWithMist(t, &fakeMistClient{})

	dm.syncNewSegmentsOnTick(job)
	if ledger.count() != 1 || uploaded.Load() != 1 || !job.SyncedSegments["56_34.ts"] {
		t.Fatalf("%d records, %d uploads, synced %v; want the segment stored once", ledger.count(), uploaded.Load(), job.SyncedSegments)
	}
}
