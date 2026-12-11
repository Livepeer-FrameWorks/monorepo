package server

import (
	"context"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// WorkerStopTimeout bounds how long a stopping service waits for its background workers before it closes the
// resources they use anyway. A worker returns when its context is cancelled, after the statement or call in flight.
const WorkerStopTimeout = 15 * time.Second

// Workers is a service's set of background goroutines, run on one context. Stop cancels that context and waits for
// every goroutine to return, so a service stops its workers before it closes what they use, such as its database
// pool.
type Workers struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	stopping bool
	wg       sync.WaitGroup
}

// NewWorkers returns an empty set whose context is live until Stop.
func NewWorkers() *Workers {
	ctx, cancel := context.WithCancel(context.Background())
	return &Workers{ctx: ctx, cancel: cancel}
}

// Context is cancelled when Stop starts.
func (w *Workers) Context() context.Context {
	return w.ctx
}

// Go runs fn on its own goroutine with the set's context; Stop waits for it to return. Once Stop has started, Go
// runs nothing: work handed to a stopping set would outlive what it uses.
func (w *Workers) Go(fn func(ctx context.Context)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping {
		return
	}
	w.wg.Go(func() { fn(w.ctx) })
}

// Stop cancels the workers' context and waits until every goroutine started with Go has returned, or until ctx ends.
// It reports whether every worker returned. Stop may be called more than once.
func (w *Workers) Stop(ctx context.Context) bool {
	w.mu.Lock()
	w.stopping = true
	w.cancel()
	w.mu.Unlock()
	done := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// StopWorkersThenClose stops workers, waiting at most WorkerStopTimeout, and only then runs closeFn, which closes a
// resource the workers use. A service defers it right after opening the resource, in place of closing it directly, so
// the resource outlives every worker however the other deferred cleanups are ordered.
func StopWorkersThenClose(workers *Workers, logger logging.Logger, closeFn func() error) {
	stopCtx, cancel := context.WithTimeout(context.Background(), WorkerStopTimeout)
	defer cancel()
	if !workers.Stop(stopCtx) {
		logger.WithField("timeout", WorkerStopTimeout.String()).Warn("Background workers did not stop in time; closing their resources anyway")
	}
	if err := closeFn(); err != nil {
		logger.WithError(err).Warn("Failed to close a resource after stopping background workers")
	}
}
