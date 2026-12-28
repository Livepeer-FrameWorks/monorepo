package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"frameworks/api_sidecar/internal/relay"
	"frameworks/api_sidecar/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/noderelay"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"github.com/sirupsen/logrus"
)

// processingSourceProbeTimeout bounds the source check started at
// STREAM_SOURCE. A probe that cannot complete in time is not a verdict: Mist
// opens the source itself, and a relay source reports a refusal that arrives
// later through the relay's shared size probe.
const processingSourceProbeTimeout = 8 * time.Second

var processingSourceProbeClient = &http.Client{Timeout: processingSourceProbeTimeout}

var (
	processingSourceFailures   = map[string]chan string{}
	processingSourceFailuresMu sync.Mutex
)

// registerProcessingSourceFailureListener lets the processing job on a stream
// learn that its resolved source answered with an HTTP error.
func registerProcessingSourceFailureListener(streamName string) {
	processingSourceFailuresMu.Lock()
	defer processingSourceFailuresMu.Unlock()
	processingSourceFailures[streamName] = make(chan string, 1)
}

func unregisterProcessingSourceFailureListener(streamName string) {
	processingSourceFailuresMu.Lock()
	defer processingSourceFailuresMu.Unlock()
	delete(processingSourceFailures, streamName)
}

func signalProcessingSourceFailure(streamName, failure string) bool {
	processingSourceFailuresMu.Lock()
	ch, ok := processingSourceFailures[streamName]
	processingSourceFailuresMu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- failure:
	default:
	}
	return true
}

func takeProcessingSourceFailure(streamName string) (string, bool) {
	processingSourceFailuresMu.Lock()
	ch, ok := processingSourceFailures[streamName]
	processingSourceFailuresMu.Unlock()
	if !ok {
		return "", false
	}
	select {
	case failure := <-ch:
		return failure, true
	default:
		return "", false
	}
}

// probeProcessingSourceStatus fetches the first byte of an http(s) source and
// returns its HTTP status. A ranged GET (not HEAD) keeps presigned GET URLs
// valid. ok is false when the source is not http(s) or the probe could not
// complete; neither is evidence the source is gone.
func probeProcessingSourceStatus(ctx context.Context, sourceURL string) (status int, statusText string, ok bool) {
	lower := strings.ToLower(strings.TrimSpace(sourceURL))
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return 0, "", false
	}
	ctx, cancel := context.WithTimeout(ctx, processingSourceProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(sourceURL), nil)
	if err != nil {
		return 0, "", false
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err := processingSourceProbeClient.Do(req)
	if err != nil {
		return 0, "", false
	}
	defer resp.Body.Close()
	return resp.StatusCode, resp.Status, true
}

// transientSourceStatus reports whether a source status says the source is
// unavailable for now rather than wrong: a timeout, rate limit, or server-side
// failure. The relay answers 502 only for an upstream that refused the read.
func transientSourceStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// checkProcessingSourceInBackground probes the source Foghorn resolved for a
// processing+ stream with an active job without holding up the STREAM_SOURCE
// answer. Mist gives a blocking trigger 5 s and treats a later answer as a
// failed trigger, while an import source may take longer than that to answer
// at all; the job's readiness wait receives a refusal through its source
// failure listener.
func checkProcessingSourceInBackground(streamName, sourceURL string) {
	if !strings.HasPrefix(streamName, "processing+") || !HasPendingJob(streamName) {
		return
	}
	go failProcessingSourceIfUnavailable(context.Background(), streamName, sourceURL)
}

// failProcessingSourceIfUnavailable probes the source Foghorn resolved for a
// processing+ stream with an active job. An HTTP error status fails the job at
// once with the status, instead of letting Mist open an error body and leave
// the job waiting; a transient status is left to the job's readiness, which
// retries the attempt when the relay saw storage fail. It reports whether the
// source was refused.
func failProcessingSourceIfUnavailable(ctx context.Context, streamName, sourceURL string) bool {
	if !strings.HasPrefix(streamName, "processing+") || !HasPendingJob(streamName) {
		return false
	}
	status, statusText, ok := probeProcessingSourceStatus(ctx, sourceURL)
	if !ok || status < http.StatusBadRequest || transientSourceStatus(status) {
		return false
	}
	if statusText == "" {
		statusText = fmt.Sprintf("%d %s", status, http.StatusText(status))
	}
	failure := "source unavailable: " + statusText
	logger.WithFields(logging.Fields{
		"stream_name": streamName,
		"status":      status,
	}).Warn("Processing source probe failed; failing the job")
	signalProcessingSourceFailure(streamName, failure)
	return true
}

type processingSourceUnavailableError struct{ message string }

func (e *processingSourceUnavailableError) Error() string { return e.message }

// processingSourceStallError is a processing attempt that did not boot, stopped
// advancing or ended early while its source could not be read from upstream
// storage. Another attempt can succeed once storage answers again.
type processingSourceStallError struct {
	boot       error
	sourceRead string
}

func (e *processingSourceStallError) Error() string {
	return fmt.Sprintf("%v (source read failed: %s)", e.boot, e.sourceRead)
}

func (e *processingSourceStallError) Unwrap() error { return e.boot }

// processingReadinessFailureStatus is the ProcessingJobResult status for a
// readiness failure: retryable when storage stalled under the source read,
// failed otherwise.
func processingReadinessFailureStatus(err error) string {
	var resource *processingResourceError
	if errors.As(err, &resource) {
		return processingResultRetryable
	}
	var stall *processingSourceStallError
	if errors.As(err, &stall) {
		return processingResultRetryable
	}
	return "failed"
}

// processingReadinessFailureOutputs preserves terminal and retry causes
// independently of the diagnostic message and any admission error wrapping.
func processingReadinessFailureOutputs(err error) map[string]string {
	var unavailable *processingSourceUnavailableError
	if errors.As(err, &unavailable) {
		return map[string]string{mist.ProcessingResultFailureCause: mist.ProcessingFailureCauseSourceUnavailable}
	}
	if outputs := processingOOMOutputs(err); outputs != nil {
		return outputs
	}
	var stall *processingSourceStallError
	if errors.As(err, &stall) {
		return map[string]string{mist.ProcessingResultRetryCause: mist.ProcessingRetryCauseSourceStall}
	}
	return nil
}

// processingStallFailure is the error for a processing attempt whose recording
// went the stall window without advancing. A source defect the relay noted
// names the stall's cause and keeps it terminal; a transient source read
// failure noted since the recording last advanced makes it a source stall,
// which another attempt can get past once storage answers again. detail, when
// set, says how far the local renditions got.
func processingStallFailure(artifactHash string, progressPct int32, detail string) error {
	stall := fmt.Errorf("processing stalled at %d%%", progressPct)
	if detail != "" {
		stall = fmt.Errorf("processing stalled at %d%%: %s", progressPct, detail)
	}
	if defect, ok := relay.TakeProcessingInputDefect(artifactHash); ok {
		return fmt.Errorf("%w (source unreadable: %s)", stall, defect)
	}
	return withSourceStall(artifactHash, stall)
}

// withSourceStall returns err as a source stall when the relay noted source
// bytes of artifactHash that storage did not deliver, and err itself otherwise.
func withSourceStall(artifactHash string, err error) error {
	if reason, ok := relay.TakeProcessingInputFailure(artifactHash); ok {
		return &processingSourceStallError{boot: err, sourceRead: reason}
	}
	return err
}

// reportSourceStall reports a torn-down attempt that failed with cause as a
// source stall when storage did not deliver its source, and says whether it
// did. How the attempt ended (a lost buffer, a clean but short recording, a
// failed process) is then a consequence of the silent source. The result waits
// for the processing stream to stop, since a retry on this node reuses its name.
func (h *ProcessingJobHandler) reportSourceStall(log *logrus.Entry, mistClient *mist.Client, send func(*ipcpb.ControlMessage), jobID, streamName string, cause error) bool {
	err := withSourceStall(strings.TrimPrefix(streamName, "processing+"), cause)
	var stall *processingSourceStallError
	if !errors.As(err, &stall) {
		return false
	}
	h.sendSourceStall(log, mistClient, send, jobID, streamName, stall)
	return true
}

// sendSourceStall reports a torn-down attempt as the source stall stall,
// once its processing stream has stopped.
func (h *ProcessingJobHandler) sendSourceStall(log *logrus.Entry, mistClient *mist.Client, send func(*ipcpb.ControlMessage), jobID, streamName string, stall *processingSourceStallError) {
	var err error = stall
	log.WithError(err).Warn("Processing attempt ended while storage did not deliver its source; requeueing")
	if !waitProcessingStreamStopped(mistClient, streamName, processingStreamStopTimeout) {
		log.Warn("Processing stream still active after cleanup; the retry may attach to it")
	}
	h.sendResult(send, jobID, processingResultRetryable, err.Error(), processingReadinessFailureOutputs(err), "", 0)
}

// sourceDownloadError is a failed direct download of a job's source: a source
// stall when a later download can succeed (a server-side error, a broken or
// timed-out transfer), final when the source answered that it cannot be had or
// its address is refused.
func sourceDownloadError(what string, status int, err error) error {
	if err == nil {
		failure := fmt.Errorf("%s: HTTP status %d", what, status)
		if status == http.StatusTooManyRequests || status >= http.StatusInternalServerError {
			return &processingSourceStallError{boot: errors.New(what), sourceRead: fmt.Sprintf("HTTP status %d", status)}
		}
		return failure
	}
	clean := storage.SanitizeRequestError(err)
	var local *os.PathError
	refused := errors.Is(err, noderelay.ErrRefused) || errors.Is(err, noderelay.ErrRedirect) || errors.Is(err, restream.ErrDialBlocked)
	if errors.As(err, &local) || refused {
		return fmt.Errorf("%s: %w", what, clean)
	}
	return &processingSourceStallError{boot: errors.New(what), sourceRead: clean.Error()}
}
