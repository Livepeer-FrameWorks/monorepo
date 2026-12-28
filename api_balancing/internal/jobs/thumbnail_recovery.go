package jobs

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/outbox"
)

// ThumbnailRecoveryJob is the crash-recovery reconciler for the thumbnail publication state machine. It runs two loops.
// The re-drive loop completes attempts whose confirmation or projection was lost; each costs many round trips and store
// copies. The cleanup loop settles attempts in bulk: it fails abandoned ones and deletes displaced and failed ones,
// enqueueing their objects for StagingCleanupJob, which does the S3 deletes. The loops are separate because cleanup has
// to outrun the versions live streams keep adding, however long the re-drives take.
type ThumbnailRecoveryJob struct {
	db          *sql.DB
	logger      logging.Logger
	interval    time.Duration
	batch       int
	staleness   time.Duration
	leaseTTL    time.Duration // how long a claimed re-drive stays leased past its last renewal
	itemTimeout time.Duration // per-attempt re-drive deadline (so one slow completion can't eat the pass budget)
	backoffBase time.Duration // per-attempt backoff step for a non-progressing (poison) re-drive, capped
	renewer     outbox.LeaseRenewer
	complete    func(ctx context.Context, attemptID string) (bool, error)
	reproject   func(ctx context.Context, attemptID string) (bool, error)
	reassert    func(ctx context.Context, attemptID string) (bool, error)
	recoverPass func(ctx context.Context, db *sql.DB, now time.Time, limit int) (control.ThumbnailRecoveryPass, error)
	stopCh      chan struct{}
	wg          sync.WaitGroup
}

const (
	thumbnailRecoveryDefaultBatch = 20
	// thumbnailRecoveryMaxBatch bounds the attempts one replica claims per
	// phase. It re-drives them one after another, so a larger batch only keeps
	// the tail from peers that could re-drive it meanwhile.
	thumbnailRecoveryMaxBatch    = 100
	thumbnailRecoveryItemTimeout = 20 * time.Second
	// thumbnailCleanupBatch is how many attempts each bulk cleanup statement settles, and thumbnailCleanupMaxPasses how
	// many passes one run makes. Together they let a replica settle 1,000 attempts per phase each minute, against the
	// 12 a minute a live stream adds, in a few seconds of short statements. The run stays bounded so that the objects
	// it enqueues reach the storage cleanup worker about as fast as that worker deletes them.
	thumbnailCleanupBatch      = 100
	thumbnailCleanupMaxPasses  = 10
	thumbnailCleanupPassBudget = 30 * time.Second
)

// ThumbnailRecoveryConfig configures the reconciler.
type ThumbnailRecoveryConfig struct {
	DB       *sql.DB
	Logger   logging.Logger
	Interval time.Duration // How often to run (default: 1 minute)
	Batch    int           // Max attempts claimed per re-drive phase (default: 20, at most 100)
	// Staleness is how long an incomplete (pre-publishing) attempt must be idle before recovery re-drives its
	// completion — long enough that the node's completion is presumed lost, not in-flight (default: 2 minutes).
	Staleness time.Duration
	// Complete re-drives a stuck non-expired attempt's completion (verify -> promote -> publish) against its
	// staged objects, returning progressed=true only when the attempt reached a terminal state this pass. Wired
	// to control.CompleteThumbnailAttemptForRecovery; when nil, that recovery phase is skipped (the DB-only
	// cleanup still runs).
	Complete func(ctx context.Context, attemptID string) (bool, error)
	// Reproject re-drives a published-but-unprojected attempt's deterministic projection (copy the winning version
	// objects to the served key + expose has_thumbnails), returning progressed=true only when the projection
	// actually landed this pass. Wired to control.ReprojectPublishedThumbnailAttempt; when nil, the projection
	// recovery phase is skipped.
	Reproject func(ctx context.Context, attemptID string) (bool, error)
	// Reassert re-copies a projected winner's objects to the deterministic key once past the max-copy window
	// (correcting a straggler overwrite) and clears its reassert clock. Wired to control.ReassertThumbnailProjection;
	// when nil, the reassert phase is skipped.
	Reassert func(ctx context.Context, attemptID string) (bool, error)
}

// NewThumbnailRecoveryJob creates a new thumbnail recovery reconciler.
func NewThumbnailRecoveryJob(cfg ThumbnailRecoveryConfig) *ThumbnailRecoveryJob {
	interval := cfg.Interval
	if interval == 0 {
		interval = 1 * time.Minute
	}
	staleness := cfg.Staleness
	if staleness <= 0 {
		staleness = 2 * time.Minute
	}
	batch := cfg.Batch
	if batch <= 0 {
		batch = thumbnailRecoveryDefaultBatch
	}
	batch = min(batch, thumbnailRecoveryMaxBatch)
	return &ThumbnailRecoveryJob{
		db:          cfg.DB,
		logger:      cfg.Logger,
		interval:    interval,
		batch:       batch,
		staleness:   staleness,
		leaseTTL:    housekeepingLease,
		itemTimeout: thumbnailRecoveryItemTimeout,
		renewer:     thumbnailRecoveryLeaseRenewer(cfg.DB),
		backoffBase: 30 * time.Second,
		complete:    cfg.Complete,
		reproject:   cfg.Reproject,
		reassert:    cfg.Reassert,
		stopCh:      make(chan struct{}),
	}
}

// Start begins the background reconciler loop.
func (j *ThumbnailRecoveryJob) Start() {
	j.wg.Add(2)
	go j.run("thumbnail-recovery", j.reconcile)
	go j.run("thumbnail-cleanup", j.cleanup)
	j.logger.Info("Thumbnail recovery job started")
}

// Stop gracefully stops the job.
func (j *ThumbnailRecoveryJob) Stop() {
	close(j.stopCh)
	j.wg.Wait()
	j.logger.Info("Thumbnail recovery job stopped")
}

func (j *ThumbnailRecoveryJob) run(name string, work func()) {
	defer j.wg.Done()
	ticker := NewJobTicker(name, j.interval, 0)
	defer ticker.Stop()

	work()

	for {
		select {
		case <-ticker.C:
			work()
		case <-j.stopCh:
			return
		}
	}
}

func (j *ThumbnailRecoveryJob) reconcile() {
	if j.db == nil {
		return
	}
	// The claim + backlog queries run under a bounded ctx. Each re-drive item and its settlement/backoff write get
	// their OWN FRESH context (NOT derived from a pass deadline), so a slow early item can neither cancel the tail
	// nor cancel the settlement write that releases/backs-off its lease. The batch's claims are renewed until each is
	// settled, so the tail stays claimed however long the items before it take.
	staleBefore := time.Now().Add(-j.staleness)

	// Phase 0: re-drive completions whose ThumbnailUploaded was lost — LEASED so replicas never double-drive one, each
	// under its own deadline, non-progress backed off (poison isolation).
	var completed, backedOff int
	if j.complete != nil {
		c, b := j.drainLeasedRecoveryPhase(staleBefore, control.ClaimStuckIncompleteThumbnailAttempts, j.complete, "complete")
		completed += c
		backedOff += b
	}

	// Phase 0b: re-drive published-but-unprojected attempts — the deterministic served object never landed after the
	// publish CAS. LEASED for the same reason (source may still be absent / the S3 copy may keep failing, so a plain
	// oldest-N drain would re-select the same poison rows every tick and starve newer projections). Progress = the
	// projection actually landed; non-progress backs off.
	if j.reproject != nil {
		c, b := j.drainLeasedRecoveryPhase(staleBefore, control.ClaimUnprojectedPublishedThumbnailAttempts, j.reproject, "reproject")
		completed += c
		backedOff += b
	}

	// Phase 0c: bounded REASSERT of projected winners past the max-copy window — the eventual-convergence step that
	// corrects a straggler overwrite of the deterministic key (a loser's accepted copy that completed late). LEASED with
	// per-row backoff like the other phases: a re-copy that keeps failing (e.g. its source went missing) must space out
	// its retries and NOT re-select at the head every tick, or it would starve newer winners' reasserts.
	if j.reassert != nil {
		c, b := j.drainLeasedRecoveryPhase(staleBefore, control.ClaimDueReassertThumbnailAttempts, j.reassert, "reassert")
		completed += c
		backedOff += b
	}

	// Observable backlog: due leased-phase attempts (stuck-incomplete + unprojected) still awaiting a re-drive
	// (excludes backed-off + leased), so it reflects actionable work and shrinks toward zero as the reconciler drains.
	blCtx, blCancel := stoppable(j.stopCh, 15*time.Second)
	backlog, blErr := control.ThumbnailRecoveryBacklog(blCtx, j.db, staleBefore)
	if blErr != nil {
		j.logger.WithError(blErr).Debug("Thumbnail recovery: backlog query failed")
	}
	unprojBacklog, ubErr := control.UnprojectedThumbnailRecoveryBacklog(blCtx, j.db, staleBefore)
	blCancel()
	if ubErr != nil {
		j.logger.WithError(ubErr).Debug("Thumbnail recovery: unprojected backlog query failed")
	}
	backlog += unprojBacklog

	if completed > 0 || backedOff > 0 || backlog > 0 {
		j.logger.WithFields(logging.Fields{
			"completed": completed, "backed_off": backedOff, "backlog": backlog,
		}).Info("Thumbnail recovery pass complete")
	}
}

// cleanup runs the bulk phases and the re-drive of 'publishing' attempts. These transitions take row locks that skip
// what another replica or a completion holds and leave their rows terminal or deleted, so they need no lease.
func (j *ThumbnailRecoveryJob) cleanup() {
	if j.db == nil {
		return
	}
	drained := j.drainGuardedRecovery()
	if drained != (guardedRecoveryTotals{}) {
		j.logger.WithFields(logging.Fields{
			"redriven": drained.redriven, "failed": drained.failed, "gced": drained.gced,
			"discarded": drained.discarded, "errors": drained.rowErrors,
		}).Info("Thumbnail cleanup pass complete")
	}
}

// guardedRecoveryTotals sums the guarded passes of one cleanup run.
type guardedRecoveryTotals struct {
	redriven, failed, gced, discarded, rowErrors int
}

// drainGuardedRecovery runs guarded recovery passes while they leave rows due
// and settle some, at most thumbnailCleanupMaxPasses times.
func (j *ThumbnailRecoveryJob) drainGuardedRecovery() guardedRecoveryTotals {
	recoverPass := j.recoverPass
	if recoverPass == nil {
		recoverPass = control.RecoverStuckThumbnailAttemptsPass
	}
	var totals guardedRecoveryTotals
	for pass := 0; pass < thumbnailCleanupMaxPasses; pass++ {
		drainCtx, drainCancel := stoppable(j.stopCh, thumbnailCleanupPassBudget)
		outcome, err := recoverPass(drainCtx, j.db, time.Now(), thumbnailCleanupBatch)
		drainCancel()
		totals.redriven += outcome.Redriven
		totals.failed += outcome.Failed
		totals.gced += outcome.Collected
		totals.discarded += outcome.Discarded
		totals.rowErrors += j.logThumbnailRecoveryErrors(err)
		select {
		case <-j.stopCh:
			return totals
		default:
		}
		if !outcome.Backlog || outcome.Redriven+outcome.Failed+outcome.Collected+outcome.Discarded == 0 {
			return totals
		}
	}
	return totals
}

// logThumbnailRecoveryErrors logs each error of a recovery pass with its phase and attempt, and returns how many
// there were.
func (j *ThumbnailRecoveryJob) logThumbnailRecoveryErrors(err error) int {
	if err == nil {
		return 0
	}
	errs := []error{err}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs = joined.Unwrap()
	}
	for _, one := range errs {
		fields := logging.Fields{}
		var phaseError *control.ThumbnailRecoveryError
		if errors.As(one, &phaseError) {
			fields["phase"] = phaseError.Phase
			fields["operation"] = phaseError.Operation
			fields["duration_ms"] = phaseError.Elapsed.Milliseconds()
			if phaseError.AttemptID != "" {
				fields["attempt_id"] = phaseError.AttemptID
			}
		}
		j.logger.WithError(one).WithFields(fields).Warn("Thumbnail recovery pass failed")
	}
	return len(errs)
}

// drainLeasedRecoveryPhase runs one leased recovery phase: it claims a due batch via `claim` (SKIP LOCKED + fencing
// token, poison rows backed off so they sink), drives each attempt with `drive` under its OWN item deadline, and on a
// FRESH short context settles a progressed attempt (lease/backoff cleared) or backs off a non-progressing one with
// capped-linear growth (so it is not re-selected at the head every tick). Shared by the lost-completion and the
// unprojected-projection phases — both count only REAL progress. Returns (progressed, backedOff).
func (j *ThumbnailRecoveryJob) drainLeasedRecoveryPhase(
	staleBefore time.Time,
	claim func(ctx context.Context, dbh *sql.DB, staleBefore time.Time, leaseTTL time.Duration, limit int) ([]control.ClaimedRecoveryAttempt, error),
	drive func(ctx context.Context, attemptID string) (bool, error),
	phase string,
) (progressed, backedOff int) {
	claimedAt := time.Now()
	claimCtx, claimCancel := stoppable(j.stopCh, 30*time.Second)
	claimed, err := claim(claimCtx, j.db, staleBefore, j.leaseTTL, j.batch)
	claimCancel()
	if err != nil {
		j.logger.WithError(err).WithField("phase", phase).Warn("Thumbnail recovery: claim failed")
	}
	claims := make([]outbox.LeaseClaim, 0, len(claimed))
	for _, c := range claimed {
		claims = append(claims, outbox.LeaseClaim{ID: c.AttemptID, Token: c.Token})
	}
	keeper := outbox.KeepLeases(j.renewer, j.leaseTTL, claims, claimedAt)
	defer keeper.Stop()
	base, baseCancel := untilStopped(j.stopCh)
	defer baseCancel()
	for _, c := range claimed {
		select {
		case <-j.stopCh:
			// The rest of the batch stays leased and is claimed again once the lease runs out.
			return progressed, backedOff
		default:
		}
		// The re-drive ends once its claim is no longer known to be held; the
		// settlement below does not, since its token fences it.
		held, heldCancel, ok := keeper.Context(base, c.AttemptID)
		if !ok {
			j.logger.WithField("attempt_id", c.AttemptID).WithField("phase", phase).Warn("Thumbnail recovery lease no longer held; leaving the attempt to the next claim")
			continue
		}
		itemCtx, itemCancel := context.WithTimeout(held, j.itemTimeout)
		ok, dErr := drive(itemCtx, c.AttemptID)
		itemCancel()
		heldCancel()
		keeper.Settled(c.AttemptID)
		// Settlement/backoff writes use their OWN fresh short context so they complete (releasing or backing-off
		// the lease) even if the re-drive above spent its deadline. Stop cancels them too; the lease then runs out.
		settleCtx, settleCancel := stoppable(j.stopCh, 10*time.Second)
		if dErr == nil && ok {
			if sErr := control.SettleThumbnailRecoveryDone(settleCtx, j.db, c.AttemptID, c.Token); sErr != nil {
				j.logger.WithError(sErr).WithField("attempt_id", c.AttemptID).Debug("Thumbnail recovery: settle progressed attempt failed")
			}
			settleCancel()
			progressed++
			continue
		}
		backoff := j.backoffBase * time.Duration(min(c.Attempts+1, 30))
		msg := ""
		if dErr != nil {
			msg = dErr.Error()
		}
		if bErr := control.BackoffThumbnailRecovery(settleCtx, j.db, c.AttemptID, c.Token, backoff, msg); bErr != nil {
			j.logger.WithError(bErr).WithField("attempt_id", c.AttemptID).Debug("Thumbnail recovery: backoff failed")
		}
		settleCancel()
		backedOff++
	}
	return progressed, backedOff
}
