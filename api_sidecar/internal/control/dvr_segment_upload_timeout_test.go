package control

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/storage"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func uploadAttemptCounter(kind storage.UploadKind, attempt, outcome string) prometheus.Counter {
	return storage.UploadAttempts.WithLabelValues(string(kind), attempt, outcome)
}

func sentMessages(stream *fakeControlStream) []*ipcpb.ControlMessage {
	stream.sendMu.Lock()
	defer stream.sendMu.Unlock()
	return append([]*ipcpb.ControlMessage(nil), stream.sent...)
}

// A segment PUT the object store does not answer in time stays pending while its file exists: the sidecar never
// reports it lost, a later pass uploads it, and both PUTs are counted as dvr_segment attempts 1 and 2.
func TestTimedOutSegmentPutIsRetriedAndNeverReportedLost(t *testing.T) {
	previousTimeout := segmentSyncAttemptTimeout
	segmentSyncAttemptTimeout = 300 * time.Millisecond
	t.Cleanup(func() { segmentSyncAttemptTimeout = previousTimeout })

	var puts atomic.Int32
	upload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if puts.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upload.Close)

	stream := connectFake(t)
	serveSegmentLedger(t, stream, false, nil, func(req *ipcpb.RecordDVRSegmentRequest) *ipcpb.RecordDVRSegmentResponse {
		return &ipcpb.RecordDVRSegmentResponse{RequestId: req.GetRequestId(), Accepted: true, PresignedPutUrl: upload.URL + "/put"}
	})
	job, segPath := segmentSyncJob(t)
	dm := newDVRManagerWithMist(t, &fakeMistClient{})
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	dm.nowFn = func() time.Time { return now }

	timeouts := testutil.ToFloat64(uploadAttemptCounter(storage.UploadKindDVRSegment, "1", storage.UploadOutcomeTimeout))
	successes := testutil.ToFloat64(uploadAttemptCounter(storage.UploadKindDVRSegment, "2", storage.UploadOutcomeSuccess))

	dm.syncSpecificSegment(job, segPath)
	if job.SyncedSegments["56_34.ts"] {
		t.Fatal("a segment whose PUT timed out is synced")
	}
	if _, err := os.Stat(segPath); err != nil {
		t.Fatalf("the segment file is gone after a timed-out PUT: %v", err)
	}
	if got := testutil.ToFloat64(uploadAttemptCounter(storage.UploadKindDVRSegment, "1", storage.UploadOutcomeTimeout)) - timeouts; got != 1 {
		t.Fatalf("dvr_segment attempt 1 timeouts counted = %v, want 1", got)
	}

	now = now.Add(segmentSyncRetryMax)
	dm.syncNewSegmentsOnTick(job)
	if !job.SyncedSegments["56_34.ts"] {
		t.Fatal("the retry after a timed-out PUT did not sync the segment")
	}
	if got := testutil.ToFloat64(uploadAttemptCounter(storage.UploadKindDVRSegment, "2", storage.UploadOutcomeSuccess)) - successes; got != 1 {
		t.Fatalf("dvr_segment attempt 2 successes counted = %v, want 1", got)
	}
	if got := puts.Load(); got != 2 {
		t.Fatalf("PUTs = %d, want the timed-out one and its retry", got)
	}

	marked := false
	for _, msg := range sentMessages(stream) {
		if dropped := msg.GetDvrSegmentDropped(); dropped != nil {
			t.Fatalf("segment %s reported dropped (was_uploaded=%v) while its file exists", dropped.GetSegmentName(), dropped.GetWasUploaded())
		}
		if msg.GetMarkDvrSegmentUploaded().GetSegmentName() == "56_34.ts" {
			marked = true
		}
	}
	if !marked {
		t.Fatal("the retried segment was not marked uploaded")
	}
}
