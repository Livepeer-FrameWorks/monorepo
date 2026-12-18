package jobs

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/outbox"
)

// StreamCleanupJob drains foghorn.stream_cleanup_obligation: for each pending tombstone it sweeps the deleted
// stream's thumbnail objects from THIS cell's immutable local store, drops the control rows, and marks the row
// 'cleaned' — leaving the row in place as the durable tombstone. Commodore delivers live-stream obligations to the
// owning cell; clip deletion records its own obligation in the catalog transaction. This worker guarantees the
// thumbnail bytes go away, retried from the durable row rather than a one-shot RPC. A live stream
// (asset_key = stream_id) has no artifact row, so neither the purge job nor version GC can reclaim its thumbnails.
type StreamCleanupJob struct {
	db          *sql.DB
	cleaner     *artifacts.Cleaner
	logger      logging.Logger
	interval    time.Duration
	batchSize   int
	backoffBase time.Duration
	leaseTTL    time.Duration
	itemTimeout time.Duration
	renewer     outbox.LeaseRenewer
	stopCh      chan struct{}
	wg          sync.WaitGroup
}

const (
	streamCleanupDefaultBatch = 20
	// streamCleanupMaxBatch bounds the obligations one replica holds at once.
	// It sweeps them one after another, so a larger batch only keeps the tail
	// from peers that could sweep it meanwhile.
	streamCleanupMaxBatch = 100
	// streamCleanupItemTimeout bounds one local-store thumbnail-prefix sweep.
	streamCleanupItemTimeout = 30 * time.Second
)

// StreamCleanupConfig configures the stream cleanup worker.
type StreamCleanupConfig struct {
	DB          *sql.DB
	Cleaner     *artifacts.Cleaner // required to sweep bytes (nil => no-op drain)
	Logger      logging.Logger
	Interval    time.Duration // how often to drain (default: 1 minute)
	BatchSize   int           // obligations per claim (default: 20, at most streamCleanupMaxBatch)
	BackoffBase time.Duration // per-attempt backoff step, capped (default: 1 minute)
}

// NewStreamCleanupJob creates a new stream cleanup worker.
func NewStreamCleanupJob(cfg StreamCleanupConfig) *StreamCleanupJob {
	interval := cfg.Interval
	if interval == 0 {
		interval = 1 * time.Minute
	}
	backoffBase := cfg.BackoffBase
	if backoffBase <= 0 {
		backoffBase = 1 * time.Minute
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = streamCleanupDefaultBatch
	}
	batchSize = min(batchSize, streamCleanupMaxBatch)
	return &StreamCleanupJob{
		db:          cfg.DB,
		cleaner:     cfg.Cleaner,
		logger:      cfg.Logger,
		interval:    interval,
		batchSize:   batchSize,
		backoffBase: backoffBase,
		leaseTTL:    housekeepingLease,
		itemTimeout: streamCleanupItemTimeout,
		renewer:     streamCleanupLeaseRenewer(cfg.DB),
		stopCh:      make(chan struct{}),
	}
}

// Start begins the background drain loop.
func (j *StreamCleanupJob) Start() {
	j.wg.Add(1)
	go j.run()
	j.logger.Info("Stream cleanup job started")
}

// Stop gracefully stops the job.
func (j *StreamCleanupJob) Stop() {
	close(j.stopCh)
	j.wg.Wait()
	j.logger.Info("Stream cleanup job stopped")
}

func (j *StreamCleanupJob) run() {
	defer j.wg.Done()
	ticker := NewJobTicker("stream-cleanup", j.interval, 0)
	defer ticker.Stop()

	j.drain()

	for {
		select {
		case <-ticker.C:
			j.drain()
		case <-j.stopCh:
			return
		}
	}
}

func (j *StreamCleanupJob) drain() {
	if j.db == nil || j.cleaner == nil {
		return
	}
	// A pass keeps claiming batches until one comes back short, so throughput follows the enqueue rate instead of
	// being capped at one batch per interval. Each batch's claims are renewed until they are settled, and every
	// claimed obligation leaves the due set (finalized, re-armed for its second sweep, or backed off), so the loop
	// ends once fewer than a batch of obligations are due.
	progressed := 0
	for {
		claimedAt := time.Now()
		claimCtx, claimCancel := stoppable(j.stopCh, 15*time.Second)
		items, err := j.claimBatch(claimCtx)
		claimCancel()
		if err != nil {
			j.logger.WithError(err).Warn("Failed to claim stream cleanup batch")
			break
		}
		n, stopped := j.settleBatch(items, claimedAt)
		progressed += n
		if stopped {
			return
		}
		if len(items) < j.batchSize {
			break
		}
		select {
		case <-j.stopCh:
			return
		default:
		}
	}
	if progressed > 0 {
		j.logger.WithField("count", progressed).Debug("Drained stream cleanup obligations")
	}
}

// settleBatch settles a claimed batch one obligation after another, renewing
// the claims it has not settled yet. An obligation whose claim is no longer
// known to be held is left to the worker that holds it. It reports how many
// obligations progressed and whether the job was stopped.
func (j *StreamCleanupJob) settleBatch(items []streamCleanupItem, claimedAt time.Time) (progressed int, stopped bool) {
	claims := make([]outbox.LeaseClaim, 0, len(items))
	for _, it := range items {
		claims = append(claims, outbox.LeaseClaim{ID: it.assetKey, Token: it.token})
	}
	keeper := outbox.KeepLeases(j.renewer, j.leaseTTL, claims, claimedAt)
	defer keeper.Stop()
	base, cancel := untilStopped(j.stopCh)
	defer cancel()
	for _, it := range items {
		select {
		case <-j.stopCh:
			// The rest of the batch stays leased and is claimed again once the lease runs out.
			return progressed, true
		default:
		}
		work, done, held := keeper.Context(base, it.assetKey)
		if !held {
			j.logger.WithField("asset_key", it.assetKey).Warn("Stream cleanup lease no longer held; leaving the obligation to the next claim")
			continue
		}
		if j.settleObligation(work, it) {
			progressed++
		}
		done()
		keeper.Settled(it.assetKey)
	}
	return progressed, false
}

// streamCleanupItem is one claimed obligation: the deleted asset, its tenant, the recorded backend fingerprint of the
// cell's immutable store its thumbnails live on, and the claim's fencing token.
type streamCleanupItem struct {
	assetKey  string
	tenantID  string
	backendID string
	token     string
}

// claimBatch atomically leases a batch of due, unleased PENDING obligations with a FRESH per-claim token. One Foghorn
// database belongs to ONE cell, so every obligation here is this cell's to sweep — no cross-cell ownership predicate.
// SKIP LOCKED + the lease keep HA replicas from double-sweeping ONE obligation; the token fences its settlement.
func (j *StreamCleanupJob) claimBatch(ctx context.Context) ([]streamCleanupItem, error) {
	rows, err := foghorndb.New(j.db).ClaimStreamCleanupObligations(ctx, foghorndb.ClaimStreamCleanupObligationsParams{
		LeaseSeconds: leaseSeconds(j.leaseTTL), BatchLimit: int32(j.batchSize),
	})
	if err != nil {
		return nil, err
	}
	var items []streamCleanupItem
	for _, row := range rows {
		items = append(items, streamCleanupItem{assetKey: row.AssetKey, tenantID: row.TenantID,
			backendID: row.BackendID, token: row.LeaseToken.String})
	}
	return items, nil
}

// settleObligation sweeps the deleted asset's thumbnails from THIS cell's local store, then either FINALIZES the
// obligation (its second, post-window sweep: drops the control rows and marks it cleaned in ONE tx) or arms the delayed
// second sweep — all token-fenced on the claim's lease. A failed sweep applies a capped backoff. Idempotent: DeletePrefix
// on an absent prefix is a NotFound no-op; a stolen lease makes the settlement a no-op. The sweep runs under work,
// which ends once the claim is no longer known to be held; the settlement does not, since its token fences it.
func (j *StreamCleanupJob) settleObligation(work context.Context, it streamCleanupItem) (progressed bool) {
	sweepCtx, cancel := context.WithTimeout(work, j.itemTimeout)
	defer cancel()

	// Always sweep LOCAL (backendLocal=true): a Foghorn DB owns one immutable store, and its live-stream thumbnails were
	// minted there. REPOINT SAFETY: the Cleaner resolves the recorded backend fingerprint and fails closed
	// (ErrRecordedBackendMismatch) if it is not this cell's current store — we back off rather than sweep the wrong one.
	if sErr := j.cleaner.DeleteThumbnailsOnCluster(sweepCtx, it.tenantID, it.assetKey, "", true, it.backendID); sErr != nil {
		j.recordFailure(it, "s3 sweep: "+sErr.Error())
		return false
	}

	// ATOMIC finalize. The window-gated mark-cleaned and the control-row cleanup run in ONE transaction, so a crash
	// between them can never drop the control rows without marking cleaned (or vice versa) — the FinalizeAtomic guard.
	// The S3 sweep above is idempotent, so a rolled-back tx just re-sweeps next pass.
	windowSecs := int64(control.DeterministicCopyWindow.Seconds())
	txCtx, txCancel := stoppable(j.stopCh, 15*time.Second)
	defer txCancel()
	// The helper rolls back (releasing the row lock) before returning, so recordFailure's backoff write on a separate
	// connection never blocks on that lock.
	stage := "begin"
	txErr := database.WithRetryablePostgresTxWithHook(txCtx, j.db, nil, func(error, int) { stage = "begin" }, func(tx *sql.Tx) error {
		stage = "body"
		// Asset is the root lock for every thumbnail mutation. Take it before the
		// obligation row below; RecordStreamCleanupObligation takes asset then
		// inserts that row, so reversing the pair here would create a new ABBA.
		if lErr := control.LockThumbnailAssetTx(txCtx, tx, it.assetKey); lErr != nil {
			return fmt.Errorf("lock thumbnail asset: %w", lErr)
		}

		// Finalize ONLY at/after the max-copy window (the resurrection-reclaiming SECOND sweep), token-fenced + DB-clock
		// gated. A lost lease or a pre-window row matches 0 rows here.
		n, fErr := foghorndb.New(tx).FinalizeStreamCleanupObligation(txCtx, foghorndb.FinalizeStreamCleanupObligationParams{
			AssetKey: it.assetKey, LeaseToken: sql.NullString{String: it.token, Valid: true}, WindowSeconds: windowSecs,
		})
		if fErr != nil {
			return fmt.Errorf("finalize obligation: %w", fErr)
		}

		if n > 0 {
			// Finalized (second sweep done): drop the control rows IN THIS TX so bytes-gone + rows-gone + marked-cleaned
			// commit together.
			if dcErr := control.DeleteThumbnailControlRowsTx(txCtx, tx, it.tenantID, it.assetKey); dcErr != nil {
				return fmt.Errorf("drop control rows: %w", dcErr)
			}
		} else {
			// Pre-window (or lease lost): the first sweep is done. Arm the delayed second sweep at enqueued_at + window and
			// release the lease. Token-fenced: a lost lease matches 0 rows here — harmless.
			if rErr := foghorndb.New(tx).ArmStreamCleanupSecondSweep(txCtx, foghorndb.ArmStreamCleanupSecondSweepParams{
				WindowSeconds: windowSecs, AssetKey: it.assetKey,
				LeaseToken: sql.NullString{String: it.token, Valid: true},
			}); rErr != nil {
				return fmt.Errorf("arm second sweep: %w", rErr)
			}
		}
		stage = "commit"
		return nil
	})
	if txErr != nil {
		switch stage {
		case "begin":
			j.recordFailure(it, "settle tx begin: "+txErr.Error())
		case "commit":
			j.recordFailure(it, "commit settlement: "+txErr.Error())
		default:
			j.recordFailure(it, txErr.Error())
		}
		return false
	}
	return true
}

// recordFailure applies a capped-linear backoff and releases the obligation's lease so it is eligible again after it.
// Token-fenced: a stolen lease makes this a no-op. Backoff uses the OLD attempts (Postgres SET reads pre-update
// values), matching backoffBase * min(attempts+1, 30).
func (j *StreamCleanupJob) recordFailure(it streamCleanupItem, msg string) {
	ctx, cancel := stoppable(j.stopCh, 10*time.Second)
	defer cancel()
	if upErr := foghorndb.New(j.db).FailStreamCleanupObligation(ctx, foghorndb.FailStreamCleanupObligationParams{
		BackoffSeconds: int64(j.backoffBase.Seconds()), LastError: sql.NullString{String: msg, Valid: true},
		AssetKey: it.assetKey, LeaseToken: sql.NullString{String: it.token, Valid: true},
	}); upErr != nil {
		j.logger.WithError(upErr).WithField("asset_key", it.assetKey).Debug("Failed to record stream cleanup retry")
	}
}
