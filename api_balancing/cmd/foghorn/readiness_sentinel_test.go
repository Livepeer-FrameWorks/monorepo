package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mediakeys"
)

// fakeSentinelWriter answers each write with the next of errs, and accepts every write after them.
type fakeSentinelWriter struct {
	mu      sync.Mutex
	errs    []error
	calls   int
	lastKey string
	stored  chan struct{}
}

func newFakeSentinelWriter(errs ...error) *fakeSentinelWriter {
	return &fakeSentinelWriter{errs: errs, stored: make(chan struct{})}
}

func (w *fakeSentinelWriter) PutObject(_ context.Context, key string, _ []byte, _ string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls++
	w.lastKey = key
	if w.calls <= len(w.errs) {
		return w.errs[w.calls-1]
	}
	if w.calls == len(w.errs)+1 {
		close(w.stored)
	}
	return nil
}

func (w *fakeSentinelWriter) callCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.calls
}

func storeAnswer(status int, code string) error {
	return fmt.Errorf("put object: %w", &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
		Err:      &smithy.GenericAPIError{Code: code},
	}})
}

func repeatErr(err error, n int) []error {
	errs := make([]error, n)
	for i := range errs {
		errs[i] = err
	}
	return errs
}

var fastSentinelRetry = sentinelRetry{refusals: 5, attemptTimeout: time.Second, backoff: time.Millisecond, backoffMax: time.Millisecond}

func waitStored(t *testing.T, w *fakeSentinelWriter) {
	t.Helper()
	select {
	case <-w.stored:
	case <-time.After(10 * time.Second):
		t.Fatalf("the sentinel was not written after %d attempts", w.callCount())
	}
}

func TestEstablishReadinessSentinelWritesTheSharedKey(t *testing.T) {
	w := newFakeSentinelWriter()
	if err := establishReadinessSentinel(t.Context(), w, fastSentinelRetry, logging.NewLoggerWithService("test")); err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if w.callCount() != 1 || w.lastKey != mediakeys.ReadinessSentinelKey {
		t.Fatalf("wrote key %q in %d calls, want %q in 1", w.lastKey, w.callCount(), mediakeys.ReadinessSentinelKey)
	}
}

// Routing viewers and admitting publishers need no object store, so a store that is slow, unreachable or failing
// never keeps Foghorn from starting, however long that lasts. The sentinel is written once the store answers.
func TestEstablishReadinessSentinelStartsThroughAStoreOutage(t *testing.T) {
	for name, outage := range map[string]error{
		"stalled":     fmt.Errorf("put object: %w", context.DeadlineExceeded),
		"unreachable": errors.New("dial tcp: connection refused"),
		"failing":     storeAnswer(http.StatusServiceUnavailable, "ServiceUnavailable"),
		"throttling":  storeAnswer(http.StatusTooManyRequests, "SlowDown"),
	} {
		t.Run(name, func(t *testing.T) {
			w := newFakeSentinelWriter(repeatErr(outage, 4*fastSentinelRetry.refusals)...)
			if err := establishReadinessSentinel(t.Context(), w, fastSentinelRetry, logging.NewLoggerWithService("test")); err != nil {
				t.Fatalf("a store outage stopped the start: %v", err)
			}
			waitStored(t, w)
		})
	}
}

// A store that refuses the write means wrong credentials or a wrong bucket. The start fails, so a rollout stops at
// the first instance with that configuration.
func TestEstablishReadinessSentinelFailsWhenTheStoreRefuses(t *testing.T) {
	for _, code := range []string{"AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch"} {
		t.Run(code, func(t *testing.T) {
			w := newFakeSentinelWriter(repeatErr(storeAnswer(http.StatusForbidden, code), 4*fastSentinelRetry.refusals)...)
			if err := establishReadinessSentinel(t.Context(), w, fastSentinelRetry, logging.NewLoggerWithService("test")); err == nil {
				t.Fatal("a refused write must fail the start")
			}
			if w.callCount() != fastSentinelRetry.refusals {
				t.Fatalf("calls = %d, want %d", w.callCount(), fastSentinelRetry.refusals)
			}
		})
	}
	t.Run("once", func(t *testing.T) {
		w := newFakeSentinelWriter(storeAnswer(http.StatusForbidden, "AccessDenied"))
		if err := establishReadinessSentinel(t.Context(), w, fastSentinelRetry, logging.NewLoggerWithService("test")); err != nil {
			t.Fatalf("a refusal that cleared stopped the start: %v", err)
		}
	})
}

func TestEstablishReadinessSentinelStopsRetryingOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	w := newFakeSentinelWriter(repeatErr(context.DeadlineExceeded, 1_000_000)...)
	if err := establishReadinessSentinel(ctx, w, fastSentinelRetry, logging.NewLoggerWithService("test")); err != nil {
		t.Fatalf("a store outage stopped the start: %v", err)
	}
	cancel()
	deadline := time.Now().Add(10 * time.Second)
	for {
		before := w.callCount()
		time.Sleep(50 * time.Millisecond)
		if w.callCount() == before {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the retry kept running after shutdown")
		}
	}
}
