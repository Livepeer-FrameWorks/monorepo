package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"

	"frameworks/api_sidecar/internal/admission"
	"frameworks/api_sidecar/internal/relay"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

type stallTestAdmitter struct{}

func (stallTestAdmitter) Decide(context.Context, string, admission.StorageIntent, uint64) (admission.CacheDecision, error) {
	return admission.CacheToDisk, nil
}

// stallTestResolver resolves every input to upstream. An unsized input carries
// no catalog size, so the relay probes the upstream for it, as for an import.
type stallTestResolver struct {
	upstream string
	unsized  bool
}

func (r stallTestResolver) Resolve(relay.ResolveContext) (*relay.ResolveResult, error) {
	res := &relay.ResolveResult{
		State:             ipcpb.AssetState_ASSET_STATE_PLAYABLE,
		MediaPresignedURL: r.upstream,
		ExpectedSizeBytes: 4096,
		URLTTLSeconds:     60,
	}
	if r.unsized {
		res.ExpectedSizeBytes = 0
	}
	return res, nil
}

// readUploadThroughRelay serves hash's processing input through a real relay
// backed by upstream, and reads it the way Mist does: give up after a short
// data timeout.
func readUploadThroughRelay(t *testing.T, upstream http.HandlerFunc, hash string) {
	t.Helper()
	readInputThroughRelay(t, upstream, hash, false)
}

func readInputThroughRelay(t *testing.T, upstream http.HandlerFunc, hash string, unsized bool) {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	relay.New(relay.Options{
		BasePath: t.TempDir(),
		Admitter: stallTestAdmitter{},
		Resolver: stallTestResolver{upstream: up.URL + "/" + hash, unsized: unsized},
		Logger:   logging.NewLogger(),
	}).MountRoutes(engine)
	rs := httptest.NewServer(engine)
	t.Cleanup(rs.Close)

	mistReader := &http.Client{Timeout: 300 * time.Millisecond}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rs.URL+"/internal/artifact/upload/"+hash+".mp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "MistServer/test")
	if resp, err := mistReader.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	// The relay notices the reader left on its next upstream event.
	time.Sleep(100 * time.Millisecond)
}

// waitForUnbootedProcessingStream runs readiness against a Mist that never
// lists the processing stream, as when its input could not read the source.
func waitForUnbootedProcessingStream(t *testing.T, hash string) error {
	t.Helper()
	prevWindow := processingReadinessWindow
	processingReadinessWindow = time.Second
	t.Cleanup(func() { processingReadinessWindow = prevWindow })
	mistSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"authorize":      map[string]any{"status": "OK"},
			"active_streams": map[string]any{},
		})
	}))
	t.Cleanup(mistSrv.Close)
	h := &ProcessingJobHandler{mistServerURL: mistSrv.URL}
	client := mist.NewClient(logging.NewLogger(), mist.ClientConfig{BaseURL: mistSrv.URL})
	req := &ipcpb.ProcessingJobRequest{ArtifactHash: hash, ProcessesJson: `[]`}
	_, _, err := h.waitForProcessingStreamReady(t.Context(), logrus.NewEntry(logrus.New()), client, req, "processing+"+hash, req.GetProcessesJson(), nil, nil, nil, map[string]int{})
	if err == nil {
		t.Fatal("readiness succeeded for a stream Mist never listed")
	}
	return err
}

// An upload whose storage stalls while Mist opens it does not boot. That
// attempt is retryable with a source stall as its cause, which Foghorn retries
// outside the job's retry budget, and its error names the stalled source read,
// instead of failing the upload for good.
func TestProcessingBootFailureOnStalledSourceIsRetryable(t *testing.T) {
	const hash = "stalledupload01"
	relay.TakeProcessingInputFailure(hash)
	t.Cleanup(func() { relay.TakeProcessingInputFailure(hash) })
	readUploadThroughRelay(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}, hash)

	err := waitForUnbootedProcessingStream(t, hash)
	if got := processingReadinessFailureStatus(err); got != processingResultRetryable {
		t.Fatalf("status = %q (%v), want %q", got, err, processingResultRetryable)
	}
	if got := processingReadinessFailureOutputs(err)[mist.ProcessingResultRetryCause]; got != mist.ProcessingRetryCauseSourceStall {
		t.Fatalf("retry cause = %q, want %q", got, mist.ProcessingRetryCauseSourceStall)
	}
	if !strings.Contains(err.Error(), "did not boot") || !strings.Contains(err.Error(), "upstream did not answer") {
		t.Fatalf("error %q must name the boot failure and the stalled source read", err)
	}
}

// A source the store reports missing is not a stall: the boot failure stays
// terminal.
func TestProcessingBootFailureOnMissingSourceIsTerminal(t *testing.T) {
	const hash = "missingupload01"
	relay.TakeProcessingInputFailure(hash)
	t.Cleanup(func() { relay.TakeProcessingInputFailure(hash) })
	readUploadThroughRelay(t, func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}, hash)

	err := waitForUnbootedProcessingStream(t, hash)
	if got := processingReadinessFailureStatus(err); got != "failed" {
		t.Fatalf("status = %q (%v), want failed", got, err)
	}
	outputs := processingReadinessFailureOutputs(err)
	if outputs[mist.ProcessingResultRetryCause] != "" || outputs[mist.ProcessingResultFailureCause] != mist.ProcessingFailureCauseSourceUnavailable {
		t.Fatalf("a missing source carries its terminal cause without a retry cause, got %v", outputs)
	}
}

// An input without a catalog size whose source the relay's size probe hears
// answer 404 fails readiness as an unavailable source at once, rather than
// waiting out the readiness window for a stream whose input cannot open.
func TestProcessingReadinessFailsOnSourceTheRelayProbeHeardMissing(t *testing.T) {
	const hash = "probemissing01"
	readInputThroughRelay(t, func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}, hash, true)

	started := time.Now()
	err := waitForUnbootedProcessingStream(t, hash)
	if !strings.HasPrefix(err.Error(), "source unavailable: 404") || time.Since(started) >= processingReadinessWindow {
		t.Fatalf("readiness ended with %q after %s; want the source's 404 before the readiness window", err, time.Since(started))
	}
	if got := processingReadinessFailureStatus(err); got != "failed" {
		t.Fatalf("status = %q, want failed", got)
	}
	for _, failure := range []error{err, fmt.Errorf("processing memory admission: %w", err)} {
		if cause := processingMemoryFailureOutputs(failure)["failure_cause"]; cause != "source_unavailable" {
			t.Fatalf("source failure lost its transport classification through wrapping: got %q", cause)
		}
	}
}

// A stored source shorter than its catalog size (2 bytes against a declared
// 4096) fails the attempt for good and names the size defect, so the upload is
// not retried as a storage stall for the whole stall window.
func TestProcessingBootFailureOnShortSourceIsTerminal(t *testing.T) {
	const hash = "shortupload01"
	relay.TakeProcessingInputFailure(hash)
	relay.TakeProcessingInputDefect(hash)
	t.Cleanup(func() {
		relay.TakeProcessingInputFailure(hash)
		relay.TakeProcessingInputDefect(hash)
	})
	readUploadThroughRelay(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-1/2")
		w.Header().Set("Content-Length", "2")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("ab"))
	}, hash)

	err := waitForUnbootedProcessingStream(t, hash)
	if got := processingReadinessFailureStatus(err); got != "failed" {
		t.Fatalf("status = %q (%v), want failed", got, err)
	}
	if !strings.Contains(err.Error(), "shorter than its catalog size") {
		t.Fatalf("error %q must name the short source", err)
	}
}

// An upload whose storage stops answering after its push started leaves the
// recording without new media. The stall that ends the attempt is retryable
// with a source stall as its cause and names the stalled source read.
func TestProcessingStallOnStalledSourceIsRetryable(t *testing.T) {
	const hash = "stalledmidpush01"
	relay.TakeProcessingInputFailure(hash)
	t.Cleanup(func() { relay.TakeProcessingInputFailure(hash) })
	readUploadThroughRelay(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}, hash)

	err := processingStallFailure(hash, 37, "")
	if got := processingReadinessFailureStatus(err); got != processingResultRetryable {
		t.Fatalf("status = %q (%v), want %q", got, err, processingResultRetryable)
	}
	if got := processingReadinessFailureOutputs(err)[mist.ProcessingResultRetryCause]; got != mist.ProcessingRetryCauseSourceStall {
		t.Fatalf("retry cause = %q, want %q", got, mist.ProcessingRetryCauseSourceStall)
	}
	if !strings.Contains(err.Error(), "processing stalled at 37%") || !strings.Contains(err.Error(), "upstream did not answer") {
		t.Fatalf("error %q must name the stall and the stalled source read", err)
	}
}

// A stall without a source read failure stays terminal and carries no retry
// cause.
func TestProcessingStallWithoutSourceFailureIsTerminal(t *testing.T) {
	const hash = "stalledreadsok01"
	relay.TakeProcessingInputFailure(hash)
	err := processingStallFailure(hash, 0, "")
	if got := processingReadinessFailureStatus(err); got != "failed" {
		t.Fatalf("status = %q (%v), want failed", got, err)
	}
	if outputs := processingReadinessFailureOutputs(err); outputs[mist.ProcessingResultRetryCause] != "" {
		t.Fatalf("a stall without a source failure carries retry cause %v", outputs)
	}
}
