package jobs

import (
	"context"
	"database/sql"
	"fmt"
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

// staleFreezeBatch is how many abandoned attempts one transaction recovers.
const staleFreezeBatch = 50

// cleanup recovers abandoned attempts in batches that each commit on their own, so a pass that runs out of time keeps
// what it recovered. A completion or another replica working on an artifact is never waited for: its row is skipped
// and looked at again in the next pass.
func (j *StaleFreezeCleanupJob) cleanup() {
	ctx, cancel := stoppable(j.stopCh, 30*time.Second)
	defer cancel()

	recovered := 0
	defer func() {
		if recovered > 0 {
			j.logger.WithField("count", recovered).Warn("Recovered stale in-progress sync attempts for retry")
		}
	}()
	for {
		count, err := j.recoverBatch(ctx)
		if err != nil {
			j.logger.WithError(err).Warn("Failed to recover stale in-progress sync attempts")
			return
		}
		recovered += count
		if count < staleFreezeBatch {
			return
		}
	}
}

// recoverBatch resets up to staleFreezeBatch abandoned attempts and queues their objects for deletion in ONE
// transaction, so a crash can never reset a row without also scheduling its staging cleanup.
//
// A freeze attempt is uniquely identified by storage_location='freezing' AND a complete attempt identity (request +
// node), the state ClaimFreezeAttempt sets. A multipart VOD ingest (CreateVodUpload) is ALSO sync_status='in_progress'
// but with storage_location='pending' and NO freeze identity, has its own upload-expiry recovery, and is never
// touched here. The timeout is keyed on last_sync_attempt (when the attempt was dispatched), not updated_at, so
// unrelated row touches don't reset the clock. Clearing the identity ensures a late completion from the abandoned
// attempt is rejected by the completion guard; the query returns the identity the row held before that.
func (j *StaleFreezeCleanupJob) recoverBatch(ctx context.Context) (int, error) {
	params := foghorndb.ResetStaleFreezeAttemptsParams{StaleSeconds: max(int64(j.staleAfter.Seconds()), 1), RowLimit: staleFreezeBatch}
	count := 0
	err := database.WithRetryablePostgresTx(ctx, j.db, nil, func(tx *sql.Tx) error {
		stale, err := foghorndb.New(tx).ResetStaleFreezeAttempts(ctx, params)
		if err != nil {
			return fmt.Errorf("reset stale freeze attempts: %w", err)
		}
		count = len(stale)
		// Each attempt can leave its STAGING objects AND its published CANDIDATES. A completion promotes the
		// candidate OUTSIDE its transaction, so a promote whose completion then failed or rolled back leaves it
		// orphaned; its key is deterministic from the persisted (sync_object_key, attempt id). Recovery clears the
		// attempt identity, so no future attempt reuses these keys. The StagingCleanupJob drains with retries.
		keys := make([]string, 0, 4*len(stale))
		for _, a := range stale {
			if a.CanonicalKey == "" || a.AttemptID == "" {
				continue
			}
			keys = append(keys,
				control.FreezeStagingKey(a.CanonicalKey, a.AttemptID),
				control.FreezeStagingKey(a.CanonicalKey+".dtsh", a.AttemptID),
				control.FreezePublishKey(a.CanonicalKey, a.AttemptID),
				control.FreezePublishDtshKey(a.CanonicalKey, a.AttemptID),
			)
		}
		if err := control.EnqueueStagingCleanupsTx(ctx, tx, keys); err != nil {
			return fmt.Errorf("enqueue abandoned freeze cleanup: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}
