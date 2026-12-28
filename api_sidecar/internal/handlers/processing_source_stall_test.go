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

	mistReader := &http.Client{Timeout: 3 * time.Second}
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

// stallJobSource leaves hash's processing input with bytes storage did not
// deliver, as when storage goes silent while a job runs.
func stallJobSource(t *testing.T, hash string) {
	t.Helper()
	t.Cleanup(func() { relay.TakeProcessingInputFailure(hash) })
	readUploadThroughRelay(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, hash)
}

func requireSourceStall(t *testing.T, result *ipcpb.ProcessingJobResult) {
	t.Helper()
	if result.GetStatus() != processingResultRetryable || result.GetOutputs()[mist.ProcessingResultRetryCause] != mist.ProcessingRetryCauseSourceStall {
		t.Fatalf("status = %q, cause = %q (%s), want %q with cause %q", result.GetStatus(), result.GetOutputs()[mist.ProcessingResultRetryCause],
			result.GetError(), processingResultRetryable, mist.ProcessingRetryCauseSourceStall)
	}
	if !strings.Contains(result.GetError(), "source read failed") {
		t.Fatalf("error %q does not name the failed source read", result.GetError())
	}
}

// However a recording ends while storage does not deliver its source, the
// attempt is a source stall: Mist's buffer runs dry and ends it as lost, or its
// input takes the silence for the end of the file and ends it cleanly but
// short, or the push fails or vanishes. None of these spends the retry budget.
func TestRecordingEndedByStalledSourceIsASourceStall(t *testing.T) {
	for name, end := range map[string]func(*recordingGraceHarness){
		"buffer lost": func(hx *recordingGraceHarness) {
			evt := hx.cleanRecordingEnd()
			evt.ExitReason, evt.HumanExitReason = "SHM_LOST", "stream buffer exited before this output played out its tracks"
			SignalProcessingRecordingEnd(evt)
		},
		"clean but short": func(hx *recordingGraceHarness) {
			evt := hx.cleanRecordingEnd()
			evt.MediaDurationMs = 3000
			evt.Tracks = []processingMetaVideoTrack{{codec: "H264", width: 640, height: 360, firstms: 0, lastms: 3000}}
			SignalProcessingRecordingEnd(evt)
		},
		"push failed": func(hx *recordingGraceHarness) {
			hx.pushEnd("null")
			time.Sleep(200 * time.Millisecond)
			SignalProcessingRecordingEnd(hx.cleanRecordingEnd())
		},
		"output vanished": func(hx *recordingGraceHarness) { hx.pushEnd("null") },
		"process failed": func(hx *recordingGraceHarness) {
			RouteProcessExit(ProcessExitEvent{StreamName: hx.streamName, ProcessType: "AV", Config: `{"codec":"H264"}`, ExitCode: 2, BootCount: 1, Status: "unrecoverable", Reason: "no source data"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			setRecordingEndGraceForTest(t, 2*time.Second)
			hash := "srcstall" + strings.ReplaceAll(name, " ", "")
			hx := startRecordingGraceJob(t, "vod", hash)
			stallJobSource(t, hash)
			end(hx)
			requireSourceStall(t, hx.awaitResult(t, 45*time.Second))
			if !hx.nuked.Load() {
				t.Fatal("the source stall was reported before the processing stream was stopped")
			}
		})
	}
}

// A Livepeer transcode cut short by its source keeps Livepeer for the next
// attempt: a local transcode would read the same silent source.
func TestLivepeerRecordingEndedByStalledSourceKeepsLivepeer(t *testing.T) {
	const hash = "srcstalllivepeer"
	hx := startRecordingGraceJob(t, "vod", hash, recordingGeometry{
		width: 640, height: 360, sourceEnd: 10000,
		processes: `[{"process":"Livepeer","target_profiles":[{"name":"180p","profile":"H264ConstrainedHigh","height":180,"bitrate":300000}]}]`,
	})
	stallJobSource(t, hash)
	evt := hx.cleanRecordingEnd()
	evt.ExitReason, evt.HumanExitReason = "SHM_LOST", "stream buffer exited before this output played out its tracks"
	SignalProcessingRecordingEnd(evt)
	requireSourceStall(t, hx.awaitResult(t, 45*time.Second))
	if got := hx.pushCount.Load(); got != 1 {
		t.Fatalf("the job started %d recordings, want the one its source cut short", got)
	}
}

// A job that copies its source to disk first reports a storage hiccup during
// the copy as a source stall, and a refusal or a missing object as final.
func TestSourceStagingFailureIsASourceStallOnlyWhenTransient(t *testing.T) {
	cut := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "4096")
		_, _ = w.Write([]byte("partial"))
	}
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
	for name, tc := range map[string]struct {
		source http.HandlerFunc
		stall  bool
	}{
		"503": {status(503), true}, "504": {status(504), true}, "429": {status(429), true}, "cut short": {cut, true},
		"404": {status(404), false}, "403": {status(403), false},
	} {
		t.Run(name, func(t *testing.T) {
			src := httptest.NewServer(tc.source)
			t.Cleanup(src.Close)
			h := &ProcessingJobHandler{storagePath: t.TempDir(), logger: logrus.New()}
			req := &ipcpb.ProcessingJobRequest{ArtifactHash: "stagestall", JobType: "thumbnail", SourceUrl: src.URL + "/source.avi"}
			stages := map[string]func() error{
				"copy": func() error {
					_, err := h.stageSourceToProcessingDir(logrus.NewEntry(logrus.New()), req, req.GetSourceUrl(), ".avi", admission.IntentProcessingSourceStage, "test")
					return err
				},
				"manifest": func() error {
					_, err := h.rewriteHLSManifest(logrus.NewEntry(logrus.New()), req)
					return err
				},
			}
			for stage, run := range stages {
				err := run()
				want, cause := "failed", ""
				if tc.stall {
					want, cause = processingResultRetryable, mist.ProcessingRetryCauseSourceStall
				}
				if got, gotCause := processingReadinessFailureStatus(err), processingReadinessFailureOutputs(err)[mist.ProcessingResultRetryCause]; got != want || gotCause != cause {
					t.Fatalf("%s: status %q cause %q (%v), want %q and %q", stage, got, gotCause, err, want, cause)
				}
			}
		})
	}
}

// A source node whose address the job may not read stays refused on every
// attempt, so the job ends at once.
func TestRefusedSourceNodeIsNotAStall(t *testing.T) {
	for _, base := range []string{"https://127.0.0.1:9", "http://127.0.0.1:9"} {
		req := &ipcpb.ProcessingJobRequest{ArtifactHash: "refusednode", JobType: "clip", Params: map[string]string{"source_base_url": base}}
		h := &ProcessingJobHandler{storagePath: t.TempDir(), logger: logrus.New()}
		_, err := h.stageProcessingSource(logrus.NewEntry(logrus.New()), req, base+"/view/live.mkv")
		if err == nil {
			t.Fatalf("%s: a refused source was read", base)
		}
		if got := processingReadinessFailureStatus(err); got != "failed" {
			t.Fatalf("%s: status %q (%v), want failed", base, got, err)
		}
	}
}

// A store that accepts the manifest request and never answers ends the read as
// a retryable source stall, so the job gives its processing slot back.
func TestSilentStoreEndsManifestRead(t *testing.T) {
	previous := hlsManifestTimeout
	hlsManifestTimeout = 100 * time.Millisecond
	t.Cleanup(func() { hlsManifestTimeout = previous })
	stop := make(chan struct{})
	src := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
	t.Cleanup(src.Close)
	t.Cleanup(func() { close(stop) })
	h := &ProcessingJobHandler{storagePath: t.TempDir(), logger: logrus.New()}
	done := make(chan error, 1)
	go func() {
		_, err := h.rewriteHLSManifest(logrus.NewEntry(logrus.New()), &ipcpb.ProcessingJobRequest{ArtifactHash: "silent", SourceUrl: src.URL + "/index.m3u8"})
		done <- err
	}()
	select {
	case err := <-done:
		if got := processingReadinessFailureStatus(err); got != processingResultRetryable {
			t.Fatalf("status = %q (%v), want %q", got, err, processingResultRetryable)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the manifest read did not end")
	}
}
