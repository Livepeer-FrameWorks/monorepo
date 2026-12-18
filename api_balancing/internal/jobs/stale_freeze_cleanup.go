package jobs

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// StagingObjectDeleter deletes freeze garbage objects by key in multi-object requests and returns the keys it could
// not delete with their errors. *storage.S3Client satisfies it. (Used by StagingCleanupJob, the worker that drains the
// durable cleanup queue.)
type StagingObjectDeleter interface {
	DeleteKeys(ctx context.Context, keys []string) map[string]error
	// AbortMultipartUpload discards the parts of an unfinished upload.
	AbortMultipartUpload(ctx context.Context, key, uploadID string) error
}

// StaleFreezeCleanupJob resets artifacts stuck in freezing state.
type StaleFreezeCleanupJob struct {
	db         *sql.DB
	logger     logging.Logger
	interval   time.Duration
	staleAfter time.Duration
	// oldestUnsaved receives the age of the oldest ready artifact without a saved copy, 0 when there is none.
	oldestUnsaved func(seconds float64)
	stopCh        chan struct{}
	wg            sync.WaitGroup
}

// StaleFreezeCleanupConfig holds configuration for the cleanup job.
type StaleFreezeCleanupConfig struct {
	DB         *sql.DB
	Logger     logging.Logger
	Interval   time.Duration // How often to run (default: 1 minute)
	StaleAfter time.Duration // Reset freezing artifacts older than this (default: 30 minutes)
	// OldestUnsaved is called each pass with the age in seconds of the oldest ready artifact without a saved copy.
	OldestUnsaved func(seconds float64)
}

// NewStaleFreezeCleanupJob creates a new stale freeze cleanup job.
func NewStaleFreezeCleanupJob(cfg StaleFreezeCleanupConfig) *StaleFreezeCleanupJob {
	interval := cfg.Interval
	if interval == 0 {
		interval = 1 * time.Minute
	}
	staleAfter := cfg.StaleAfter
	if staleAfter == 0 {
		staleAfter = 30 * time.Minute
	}
	return &StaleFreezeCleanupJob{
		db:            cfg.DB,
		logger:        cfg.Logger,
		interval:      interval,
		staleAfter:    staleAfter,
		oldestUnsaved: cfg.OldestUnsaved,
		stopCh:        make(chan struct{}),
	}
}

// Start begins the background cleanup loop.
func (j *StaleFreezeCleanupJob) Start() {
	j.wg.Add(1)
	go j.run()
	j.logger.Info("Stale freeze cleanup job started")
}

// Stop gracefully stops the job.
func (j *StaleFreezeCleanupJob) Stop() {
	close(j.stopCh)
	j.wg.Wait()
	j.logger.Info("Stale freeze cleanup job stopped")
}

func (j *StaleFreezeCleanupJob) run() {
	defer j.wg.Done()
	ticker := NewJobTicker("stale-freeze-cleanup", j.interval, 0)
	defer ticker.Stop()

	j.pass()

	for {
		select {
		case <-ticker.C:
			j.pass()
		case <-j.stopCh:
			return
		}
	}
}

func (j *StaleFreezeCleanupJob) pass() {
	j.cleanup()
	j.reportOldestUnsaved()
}

// reportOldestUnsaved leaves the last reading in place when the query fails, so an outage never reads as healthy.
func (j *StaleFreezeCleanupJob) reportOldestUnsaved() {
	if j.oldestUnsaved == nil {
		return
	}
	ctx, cancel := stoppable(j.stopCh, 30*time.Second)
	defer cancel()
	age, err := foghorndb.New(j.db).OldestUnsavedArtifactAgeSeconds(ctx)
	if err != nil {
		j.logger.WithError(err).Warn("Failed to read the oldest unsaved artifact")
		return
	}
	j.oldestUnsaved(age)
}

func (j *StaleFreezeCleanupJob) cleanup() {
	ctx, cancel := stoppable(j.stopCh, 30*time.Second)
	defer cancel()

	staleAfterSeconds := int64(j.staleAfter.Seconds())
	if staleAfterSeconds <= 0 {
		staleAfterSeconds = 1
	}

	// The reset AND the durable enqueue of each abandoned attempt's staging object commit as ONE transaction,
	// so recovery is atomic: a crash can never reset the row without also scheduling its staging cleanup.
	type staleAttempt struct{ canonicalKey, attemptID string }
	var stale []staleAttempt
	stage := "begin"
	failedAttemptID := ""
	err := database.WithRetryablePostgresTxWithHook(ctx, j.db, nil, func(error, int) { stage = "begin" }, func(tx *sql.Tx) error {
		// Recover FREEZE attempts whose completion never arrived (node crashed mid-sync, dropped stream). A
		// freeze attempt is uniquely identified by storage_location='freezing' AND a complete attempt identity
		// (request + node) — the state ClaimFreezeAttempt sets. This is scoped narrowly ON PURPOSE: a
		// multipart VOD ingest (CreateVodUpload) is ALSO sync_status='in_progress' but with
		// storage_location='pending' and NO freeze identity, and has its own upload-expiry recovery — this job
		// must never rewrite a live multipart upload to failed/local. Timeout keyed on last_sync_attempt (when
		// the attempt was dispatched), not updated_at, so unrelated row touches don't reset the clock. Clearing
		// the identity ensures a late completion from the abandoned attempt is rejected by the completion guard.
		// Capture the attempt's canonical key + attempt id in a CTE BEFORE the UPDATE clears sync_request_id —
		// a plain RETURNING would observe the already-NULLed value (PostgreSQL RETURNING sees the NEW row), so
		// the staging enqueue below would enqueue nothing. The CTE's SELECT ... FOR UPDATE snapshots the old
		// identity; the UPDATE joins it and RETURNS the OLD attempt id so we can enqueue that attempt's staging
		// object for durable deletion.
		stage = "reset"
		stale = nil
		rowsRes, err := foghorndb.New(tx).ResetStaleFreezeAttempts(ctx, staleAfterSeconds)
		if err != nil {
			return err
		}

		for _, row := range rowsRes {
			stale = append(stale, staleAttempt{row.CanonicalKey, row.AttemptID})
		}

		// Durably enqueue each abandoned attempt's STAGING object AND its published CANDIDATE (+ the candidate's
		// co-located .dtsh) for deletion, on THIS transaction. The candidate is what a completion promotes to
		// OUTSIDE its transaction, so a promote that succeeded but whose completion then failed/rolled back leaves
		// that candidate orphaned; it is deterministic from the persisted (sync_object_key, attempt id), so it is
		// derived and collected here. Safe because recovery CLEARS the attempt identity, so no future attempt
		// reuses this attempt id / candidate key. The StagingCleanupJob drains with retries.
		for _, a := range stale {
			if a.canonicalKey == "" || a.attemptID == "" {
				continue
			}
			for _, key := range []string{
				control.FreezeStagingKey(a.canonicalKey, a.attemptID),         // main staging
				control.FreezeStagingKey(a.canonicalKey+".dtsh", a.attemptID), // .dtsh staging
				control.FreezePublishKey(a.canonicalKey, a.attemptID),         // published media candidate
				control.FreezePublishDtshKey(a.canonicalKey, a.attemptID),     // published .dtsh candidate
			} {
				if eErr := control.EnqueueStagingCleanupTx(ctx, tx, key); eErr != nil {
					stage, failedAttemptID = "enqueue", a.attemptID
					return eErr
				}
			}
		}

		stage = "commit"
		return nil
	})
	if err != nil {
		switch stage {
		case "begin":
			j.logger.WithError(err).Warn("Failed to begin stale freeze recovery tx")
		case "reset":
			j.logger.WithError(err).Warn("Failed to reset stale in-progress sync attempts")
		case "enqueue":
			j.logger.WithError(err).WithField("attempt_id", failedAttemptID).Warn("Failed to enqueue abandoned freeze cleanup")
		default:
			j.logger.WithError(err).Warn("Failed to commit stale freeze recovery")
		}
		return
	}
	if len(stale) > 0 {
		j.logger.WithField("count", len(stale)).Warn("Recovered stale in-progress sync attempts for retry")
	}
}
