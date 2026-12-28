package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// processingInputFailures holds, per asset hash, the last upstream failure
// that kept bytes of a processing input from Mist (inputFailure), until those
// bytes are served. Mist only reports that its input did not boot or that the
// stream ended early; this is what tells the processing job whether storage
// stalled under it.
var processingInputFailures sync.Map

// processingInputDefects holds, per asset hash, a processing input whose
// stored source cannot be read whole on any attempt, so the processing job can
// name it when the input does not boot.
var processingInputDefects sync.Map

// processingInputUnavailable holds, per asset hash, why a processing input's
// source is out of reach for every attempt: the status it answered (missing,
// gone) or that an import source is not allowed, so the
// processing job fails with it instead of booting the input again.
var processingInputUnavailable sync.Map

// noteProcessingInputUnavailable records the upstream status for assetHash
// when err is a definitive upstream answer (definitiveUpstreamStatus), or the
// refusal's text when err is a refused import source.
func noteProcessingInputUnavailable(assetHash string, err error) {
	if reason, refused := refusedTenantSource(err); refused && assetHash != "" {
		processingInputUnavailable.Store(assetHash, reason)
		return
	}
	var statusErr upstreamStatusError
	if assetHash == "" || !definitiveUpstreamStatus(err) || !errors.As(err, &statusErr) {
		return
	}
	processingInputUnavailable.Store(assetHash, fmt.Sprintf("%d %s", statusErr.StatusCode, http.StatusText(statusErr.StatusCode)))
}

// noteProcessingSourceRefused records that Foghorn refused the import source of
// assetHash.
func noteProcessingSourceRefused(assetHash string) {
	processingInputUnavailable.Store(assetHash, sourceNotAllowed)
}

// TakeProcessingInputUnavailable returns and forgets the definitive upstream
// status or refusal recorded for assetHash's processing input source.
func TakeProcessingInputUnavailable(assetHash string) (string, bool) {
	return takeNote(&processingInputUnavailable, assetHash)
}

// noteProcessingInputFailure records err for assetHash when it is a transient
// upstream failure: the upstream did not answer before the reader gave up, the
// connection failed, or the upstream answered a server-side error. A source
// shorter than its catalog size is recorded as a defect instead. A definitive
// upstream refusal is recorded separately as terminal source unavailability.
//
// offset is the first source byte the reader did not get, or
// sourceOffsetUnknown before the read had a position.
func noteProcessingInputFailure(assetHash string, offset int64, err error) {
	if assetHash == "" || err == nil {
		return
	}
	noteProcessingInputUnavailable(assetHash, err)
	var short upstreamShortSourceError
	if errors.As(err, &short) {
		processingInputDefects.Store(assetHash, err.Error())
		return
	}
	if transientUpstreamFailure(err) {
		processingInputFailures.Store(assetHash, inputFailure{offset: offset, reason: err.Error()})
	}
}

// TakeProcessingInputFailure returns and forgets the transient upstream
// failure recorded for assetHash's processing input.
func TakeProcessingInputFailure(assetHash string) (string, bool) {
	v, ok := processingInputFailures.LoadAndDelete(assetHash)
	if !ok {
		return "", false
	}
	failure, ok := v.(inputFailure)
	return failure.reason, ok
}

// ProcessingInputFailing reports whether assetHash's processing input has bytes
// its upstream failed to deliver that no later read has got.
func ProcessingInputFailing(assetHash string) bool {
	_, failing := processingInputFailures.Load(assetHash)
	return failing
}

// inputFailure is a transient upstream failure and the source byte it kept
// from the reader.
type inputFailure struct {
	offset int64
	reason string
}

// sourceOffsetUnknown is the offset of a failure before the read had a
// position, such as the size probe. Any served byte ends it.
const sourceOffsetUnknown = -1

// processingInputReaderPatience separates a reader that gave a silent upstream
// up from one that closed its request to read elsewhere: Mist waits
// mistSourceReadTimeout for data, and a request it closes on its own ends
// while bytes are flowing.
const processingInputReaderPatience = mistSourceReadTimeout / 2

// noteProcessingInputServed ends a noted failure whose missing byte is among
// the source bytes [from, to) a reader has now received.
func noteProcessingInputServed(assetHash string, from, to int64) {
	v, ok := processingInputFailures.Load(assetHash)
	if !ok || from >= to {
		return
	}
	if failure, ok := v.(inputFailure); ok && (failure.offset == sourceOffsetUnknown || (failure.offset >= from && failure.offset < to)) {
		processingInputFailures.CompareAndDelete(assetHash, v)
	}
}

// processingInputRead follows one response to a processing input's reader, to
// tell a source that stopped delivering from a reader that stopped reading.
type processingInputRead struct {
	gin.ResponseWriter
	hash string
	mu   sync.Mutex
	// next is the source offset of the next byte to write, or
	// sourceOffsetUnknown until the response's range is known.
	next      int64
	waitSince time.Time
	// writing is set while a Write to the reader is in progress: bytes the
	// source delivered are then waiting on the reader, not on storage.
	writing  bool
	writeErr error
}

func newProcessingInputRead(w gin.ResponseWriter, hash string) *processingInputRead {
	return &processingInputRead{ResponseWriter: w, hash: hash, next: sourceOffsetUnknown, waitSince: time.Now()}
}

func (r *processingInputRead) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.writing = true
	r.mu.Unlock()
	n, err := r.ResponseWriter.Write(p)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writing = false
	if n > 0 {
		noteProcessingInputServed(r.hash, r.next, r.next+int64(n))
		r.next += int64(n)
	}
	r.waitSince = time.Now()
	if err != nil {
		r.writeErr = err
	}
	return n, err
}

// failed notes err as the source's failure unless the reader caused it: a
// write it did not take, or a request it closed before the source kept it
// waiting for processingInputReaderPatience.
func (r *processingInputRead) failed(ctx context.Context, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.writeErr != nil {
		return
	}
	if ctx.Err() != nil && errors.Is(err, context.Canceled) && time.Since(r.waitSince) < processingInputReaderPatience {
		return
	}
	noteProcessingInputFailure(r.hash, r.next, upstreamFailureCause(ctx, err))
}

// processingInputSilenceCheck is how often watch looks at a read's silence.
var processingInputSilenceCheck = 250 * time.Millisecond

// watch notes the source as failing once the upstream has kept the reader
// waiting mistSourceReadTimeout for its next byte, while the read is still
// open and no write to the reader is in progress (a reader that reads slowly
// holds the source's bytes up itself): Mist gives a silent source up and may end its stream as finished
// long before the relay's own upstream attempt runs out. A byte served later
// ends the note (noteProcessingInputServed). The returned func ends the watch.
func (r *processingInputRead) watch() func() {
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(processingInputSilenceCheck)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				r.mu.Lock()
				silent := time.Since(r.waitSince)
				if r.writeErr == nil && !r.writing && silent >= mistSourceReadTimeout {
					noteProcessingInputFailure(r.hash, r.next, upstreamSilenceError{silent: silent.Round(time.Second)})
				}
				r.mu.Unlock()
			}
		}
	}()
	return func() { close(done) }
}

// upstreamSilenceError is an upstream that delivered no byte of an open read
// for silent.
type upstreamSilenceError struct{ silent time.Duration }

func (e upstreamSilenceError) Error() string {
	return fmt.Sprintf("upstream delivered no byte for %s", e.silent)
}

// TakeProcessingInputDefect returns and forgets the source defect recorded for
// assetHash's processing input. Another attempt reads the same source, so it is
// not a reason to retry.
func TakeProcessingInputDefect(assetHash string) (string, bool) {
	return takeNote(&processingInputDefects, assetHash)
}

func takeNote(notes *sync.Map, assetHash string) (string, bool) {
	v, ok := notes.LoadAndDelete(assetHash)
	if !ok {
		return "", false
	}
	reason, ok := v.(string)
	return reason, ok
}

func transientUpstreamFailure(err error) bool {
	if _, refused := refusedTenantSource(err); refused {
		return false
	}
	var statusErr upstreamStatusError
	if errors.As(err, &statusErr) {
		return transientUpstreamStatus(statusErr.StatusCode)
	}
	return true
}

// transientUpstreamStatus reports whether an upstream status names a
// condition a later request can get past.
func transientUpstreamStatus(code int) bool {
	return code == http.StatusTooManyRequests || code >= http.StatusInternalServerError
}

// errUpstreamNoAnswer names a request whose reader hung up before the upstream
// answered it.
var errUpstreamNoAnswer = errors.New("upstream did not answer before the reader gave up")

// upstreamFailureCause replaces a cancellation caused by the reader leaving
// with what it means for the upstream: it did not answer in time.
func upstreamFailureCause(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return errUpstreamNoAnswer
	}
	return err
}
