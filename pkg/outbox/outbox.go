package outbox

import (
	"context"
	"errors"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/periodic"
)

type Config struct {
	BaseBackoff time.Duration
	MaxBackoff  time.Duration
	BatchSize   int
	PollPeriod  time.Duration
	// Lease is how long a claim stays with its worker. A store that implements
	// LeaseRenewer has its claims renewed while the worker works on them, so the
	// lease only bounds how long a dead or cut-off worker's rows stay claimed.
	Lease time.Duration
	// SettleTimeout, when > 0, bounds the ENTIRE settlement retry (MarkCompleted/RecordFailure incl. all
	// RetryPostgres attempts + backoff), not one attempt — so a lease-budgeted worker can guarantee settlement
	// finishes within the claim lease. Zero leaves settlement unbounded (the worker's context).
	SettleTimeout      time.Duration
	AlertAfterAttempts int
}

// ErrSettlementDeferred marks a completion a store cannot settle yet because it waits on other work that is expected
// to finish (for example a revocation still being delivered). The worker logs it at debug and leaves the row to be
// claimed again; a store wraps it so the cause stays readable.
var ErrSettlementDeferred = errors.New("outbox settlement deferred")

// logCompletionFailure logs a failed completion: at debug when the store deferred it, at warn otherwise.
func (w *Worker[P]) logCompletionFailure(err error, id string) {
	if w.Logger == nil {
		return
	}
	entry := w.Logger.WithError(err).WithField("outbox_id", id)
	if errors.Is(err, ErrSettlementDeferred) {
		entry.Debug("outbox completion deferred; the row is retried")
		return
	}
	entry.Warn("mark outbox completed failed")
}

type Claim[P any] struct {
	ID       string
	Attempts int
	Payload  P
	// LeaseToken, when a store sets it and implements TokenFencedStore, fences settlement: the worker passes it back
	// to MarkCompletedToken/RecordFailureToken so a stale worker (its lease expired and a peer re-claimed the row
	// with a fresh token) cannot settle a row it no longer owns. Empty ⇒ the store is not token-fenced (unchanged).
	LeaseToken string
}

// Store is one outbox table. Each retryable PostgreSQL failure is replayed by exactly one layer, so contended
// attempts do not multiply:
//   - ClaimBatch replays itself. A claim is a transaction (select, then lease), and only the store knows its
//     boundary, so implementations wrap it in database.WithRetryablePostgresTx or, for one statement,
//     database.RetryPostgres. The worker calls it once per pass; a claim that still fails waits for the next pass.
//   - Settlement (MarkCompleted, RecordFailure and their token variants) is replayed by the worker with
//     database.RetryPostgres, bounded by Config.SettleTimeout. Implementations run one attempt, using
//     database.WithPostgresTx when they need a transaction.
type Store[P any] interface {
	ClaimBatch(ctx context.Context, batchSize int, lease time.Duration) ([]Claim[P], error)
	MarkCompleted(ctx context.Context, id string) error
	RecordFailure(ctx context.Context, id string, currentAttempts int, failedTargets []string, cause error, backoff time.Duration) error
}

// TokenFencedStore is an OPTIONAL interface a Store may also implement to fence settlement on the per-claim lease
// token (see Claim.LeaseToken). When a Store implements it, the worker calls these token-taking variants instead of
// the plain ones; stores that don't implement it are completely unaffected. Non-generic so the worker can type-assert
// the Store value regardless of its payload type.
type TokenFencedStore interface {
	MarkCompletedToken(ctx context.Context, id, leaseToken string) error
	RecordFailureToken(ctx context.Context, id string, currentAttempts int, failedTargets []string, cause error, backoff time.Duration, leaseToken string) error
}

// BackoffStore removes failed claims from the due set before returning success.
// Such stores can keep draining unrelated work after a recorded failure.
type BackoffStore interface{ DefersFailedClaims() bool }

// CompletedPruner is an OPTIONAL interface a Store may also implement to delete its delivered rows once they are past
// the store's retention. The worker calls it from its run loop at most once per pruneEvery; an implementation deletes
// in bounded batches and reports how many rows it removed.
type CompletedPruner interface {
	PruneCompleted(ctx context.Context) (int64, error)
}

// pruneEvery spaces retention passes: delivered rows only need to stop accumulating, not vanish promptly.
const pruneEvery = time.Hour

type Dispatcher[P any] interface {
	Dispatch(ctx context.Context, payload P) (failedTargets []string, err error)
}

type Worker[P any] struct {
	Config     Config
	Store      Store[P]
	Dispatcher Dispatcher[P]
	Logger     logging.Logger
	// AlertLabel is the prefix used in the Error log line that fires past
	// Config.AlertAfterAttempts so on-call alerting can route by domain.
	AlertLabel string
}

// settleCtx bounds the WHOLE settlement (all retry attempts) when Config.SettleTimeout > 0, so the timeout cannot
// reset per RetryPostgres attempt. Zero timeout returns the context unchanged with a no-op cancel.
func (w *Worker[P]) settleCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if w.Config.SettleTimeout > 0 {
		return context.WithTimeout(ctx, w.Config.SettleTimeout)
	}
	return ctx, func() {}
}

// markCompleted settles a completion, preferring the token-fenced variant when the Store implements TokenFencedStore
// and the claim carried a lease token — so a stale worker cannot complete a row a peer re-claimed.
func (w *Worker[P]) markCompleted(ctx context.Context, id, leaseToken string) error {
	if ts, ok := w.Store.(TokenFencedStore); ok && leaseToken != "" {
		return ts.MarkCompletedToken(ctx, id, leaseToken)
	}
	return w.Store.MarkCompleted(ctx, id)
}

func (w *Worker[P]) Run(ctx context.Context) {
	if w.Dispatcher == nil || w.Store == nil {
		if w.Logger != nil {
			w.Logger.Info("outbox worker disabled: missing store or dispatcher")
		}
		return
	}
	ticker := periodic.NewTicker(w.Config.PollPeriod)
	defer ticker.Stop()
	var nextPrune time.Time
	for {
		w.Drain(ctx)
		if pruner, ok := w.Store.(CompletedPruner); ok && !time.Now().Before(nextPrune) && ctx.Err() == nil {
			if _, err := pruner.PruneCompleted(ctx); err != nil && w.Logger != nil {
				w.Logger.WithError(err).WithField("outbox", w.AlertLabel).Warn("prune delivered outbox rows failed")
			}
			nextPrune = time.Now().Add(pruneEvery)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Drain processes due work until a short batch or a settlement failure. Stores
// with durable backoff continue after a recorded dispatch failure. Other stores
// stop the pass so an immediately due failed row cannot create a busy loop.
func (w *Worker[P]) Drain(ctx context.Context) {
	for {
		claimed, completed := w.processBatch(ctx)
		if claimed < w.Config.BatchSize || completed < claimed || ctx.Err() != nil {
			return
		}
	}
}

// ProcessBatch claims and settles a single batch.
func (w *Worker[P]) ProcessBatch(ctx context.Context) {
	w.processBatch(ctx)
}

// processBatch reports claims and settled progress; a backoff store counts deferred failures as progress.
func (w *Worker[P]) processBatch(ctx context.Context) (claimed, completed int) {
	claimedAt := time.Now()
	claims, err := w.Store.ClaimBatch(ctx, w.Config.BatchSize, w.Config.Lease)
	if err != nil {
		if w.Logger != nil {
			w.Logger.WithError(err).Warn("claim outbox batch failed")
		}
		return 0, 0
	}
	keeper := keepLeases(w.Store, w.Config.Lease, claims, claimedAt)
	defer keeper.stop()
	for _, c := range claims {
		// Settlement below runs under ctx, not the dispatch context: a send
		// that finished is settled even as its lease runs out, and the lease
		// token refuses the settlement if another worker took the row.
		dctx, dcancel, held := keeper.dispatchContext(ctx, c.ID)
		if !held {
			if w.Logger != nil {
				w.Logger.WithField("outbox_id", c.ID).Warn("outbox lease no longer held; leaving the row to the next claim")
			}
			continue
		}
		failed, dispatchErr := w.Dispatcher.Dispatch(dctx, c.Payload)
		dcancel()
		if w.settle(ctx, c, failed, dispatchErr) {
			completed++
		}
		keeper.settled(c.ID)
	}
	return len(claims), completed
}

// settle completes a dispatched claim or records its failure, and reports
// whether the claim counts as progress for Drain.
func (w *Worker[P]) settle(ctx context.Context, c Claim[P], failed []string, dispatchErr error) bool {
	if dispatchErr == nil && len(failed) == 0 {
		sctx, scancel := w.settleCtx(ctx)
		defer scancel()
		mErr := database.RetryPostgres(sctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
			return w.markCompleted(sctx, c.ID, c.LeaseToken)
		})
		if mErr != nil {
			w.logCompletionFailure(mErr, c.ID)
			return false
		}
		return true
	}
	if w.recordFailure(ctx, c.ID, c.Attempts, failed, dispatchErr, c.LeaseToken) {
		if store, ok := w.Store.(BackoffStore); ok && store.DefersFailedClaims() {
			return true
		}
	}
	return false
}

// TryDispatch runs a single dispatch attempt synchronously, intended for the
// caller to invoke right after enqueue. On full success the row is marked
// completed so the poll worker has nothing to retry. Any failure (transport,
// partial fanout) records the failure with current attempts so the worker
// picks it up on its next tick.
func (w *Worker[P]) TryDispatch(ctx context.Context, id string, currentAttempts int, payload P) {
	if id == "" || w.Dispatcher == nil || w.Store == nil {
		return
	}
	failed, err := w.Dispatcher.Dispatch(ctx, payload)
	if err == nil && len(failed) == 0 {
		sctx, scancel := w.settleCtx(ctx)
		mErr := database.RetryPostgres(sctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
			return w.Store.MarkCompleted(sctx, id)
		})
		scancel()
		if mErr != nil {
			w.logCompletionFailure(mErr, id)
		}
		return
	}
	// The inline path is un-leased (freshly enqueued, not claimed) so there is no lease token to fence.
	w.recordFailure(ctx, id, currentAttempts, failed, err, "")
}

func (w *Worker[P]) recordFailure(ctx context.Context, id string, currentAttempts int, failedTargets []string, cause error, leaseToken string) bool {
	backoff := ComputeBackoff(w.Config, currentAttempts)
	sctx, scancel := w.settleCtx(ctx)
	defer scancel()
	err := database.RetryPostgres(sctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		if ts, ok := w.Store.(TokenFencedStore); ok && leaseToken != "" {
			return ts.RecordFailureToken(sctx, id, currentAttempts, failedTargets, cause, backoff, leaseToken)
		}
		return w.Store.RecordFailure(sctx, id, currentAttempts, failedTargets, cause, backoff)
	})
	if err != nil {
		if w.Logger != nil {
			w.Logger.WithError(err).WithField("outbox_id", id).Warn("record outbox failure failed")
		}
		return false
	}
	nextAttempts := currentAttempts + 1
	if w.Config.AlertAfterAttempts > 0 && nextAttempts >= w.Config.AlertAfterAttempts && w.Logger != nil {
		causeStr := ""
		if cause != nil {
			causeStr = cause.Error()
		}
		label := w.AlertLabel
		if label == "" {
			label = "outbox"
		}
		w.Logger.WithFields(logging.Fields{
			"outbox_id":      id,
			"attempts":       nextAttempts,
			"failed_targets": failedTargets,
			"backoff_ms":     backoff.Milliseconds(),
			"cause":          causeStr,
		}).Errorf("%s has been failing for many attempts; backend likely partitioned. Worker will keep retrying — investigate.", label)
	}
	return true
}

// ComputeBackoff doubles the base backoff per attempt, capping at MaxBackoff.
// A non-positive result (overflow when attempts is large enough that the shift
// wraps) also clamps to MaxBackoff. There is no terminal abandon path:
// callers keep retrying so a partitioned target catches up when it returns.
func ComputeBackoff(cfg Config, attempts int) time.Duration {
	if cfg.BaseBackoff <= 0 {
		return cfg.MaxBackoff
	}
	if attempts < 0 {
		attempts = 0
	}
	backoff := cfg.BaseBackoff << uint(attempts)
	if backoff > cfg.MaxBackoff || backoff <= 0 {
		backoff = cfg.MaxBackoff
	}
	return backoff
}
