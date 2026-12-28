package handlers

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// One account asks for many live clips at once. Only its share of the cuts
// runs, and the clip of another account is cut beside them.
func TestCutsOfOneAccountLeavePlacesForOthers(t *testing.T) {
	isolatePendingJobs(t)
	isolateProcessingOverrideState(t)
	isolateProcessingSlots(t, 1)
	release := make(chan struct{})
	var mu sync.Mutex
	reading := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reading[r.URL.Query().Get("account")]++
		mu.Unlock()
		<-release
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	h := &ProcessingJobHandler{logger: discardLog().Logger, storagePath: t.TempDir()}
	var jobs sync.WaitGroup
	clip := func(account, hash string) {
		jobs.Add(1)
		go func() {
			defer jobs.Done()
			h.Handle(&ipcpb.ProcessingJobRequest{
				JobId: hash, TenantId: account, JobType: "process", ArtifactHash: hash, SourceUrl: srv.URL + "/source.mkv?account=" + account,
				Params: map[string]string{"source_kind": "live", "source_stream_name": "live+a"},
			}, func(*ipcpb.ControlMessage) {})
		}()
	}
	count := func(account string) int {
		mu.Lock()
		defer mu.Unlock()
		return reading[account]
	}
	for _, hash := range []string{"many1", "many2", "many3", "many4", "many5", "many6"} {
		clip("many", hash)
	}
	time.Sleep(300 * time.Millisecond)
	clip("one", "one1")
	deadline := time.Now().Add(5 * time.Second)
	for count("one") == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if many, one := count("many"), count("one"); many != 2 || one != 1 {
		t.Errorf("cuts running: %d of the account with many clips and %d of the other, want 2 and 1", many, one)
	}
	close(release)
	jobs.Wait()
}

// The publish of a live clip fails and Helmsman restarts. The job's next
// attempt publishes the cut the first one kept: by then the source may no
// longer hold the range.
func TestFailedPublishIsRetriedFromTheKeptCut(t *testing.T) {
	isolatePendingJobs(t)
	storage := t.TempDir()
	const hash = "keptcut"
	var reads atomic.Int32
	shape := recordingGeometry{width: 640, height: 360, sourceEnd: 10000, storage: storage, sourceRead: func() { reads.Add(1) }}
	hx := startRecordingGraceJob(t, "live clip", hash, shape)
	truncated := hx.cleanRecordingEnd()
	truncated.BytesWritten = 0
	SignalProcessingRecordingEnd(truncated)
	if result := hx.awaitResult(t, 20*time.Second); result.GetStatus() != processingResultRetryable {
		t.Fatalf("failed publish = %q (%s), want %q", result.GetStatus(), result.GetError(), processingResultRetryable)
	}
	deadline := time.Now().Add(20 * time.Second)
	for HasPendingJob(hx.streamName) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(storage, "processing", hash+".mkv")); err != nil {
		t.Fatalf("the cut did not stay: %v", err)
	}
	reads.Store(0)
	hx = startRecordingGraceJob(t, "live clip", hash, shape)
	if err := os.WriteFile(hx.outputPath, []byte("mkv bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	SignalProcessingRecordingEnd(hx.cleanRecordingEnd())
	if result := hx.awaitResult(t, 20*time.Second); result.GetStatus() != "completed" {
		t.Fatalf("second attempt = %q (%s), want completed", result.GetStatus(), result.GetError())
	}
	if n := reads.Load(); n != 0 {
		t.Errorf("the second attempt read the source %d times, want none", n)
	}
}
