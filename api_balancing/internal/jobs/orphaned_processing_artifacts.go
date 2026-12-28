package jobs

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"frameworks/api_balancing/internal/artifactoutbox"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// orphanedProcessingError is the failure customers see on a clip or upload whose processing job
// no longer exists. ProcessingFailureReason maps it to PROCESSING_FAILED.
const orphanedProcessingError = "processing job is missing; the artifact can no longer finish"

// OrphanedProcessingArtifactJob fails clips and VODs left in queued, requested or processing with
// no live processing job. Only a job moves an artifact out of those states, so without one it
// would never finish and retention (which only expires terminal artifacts) would never remove it.
// The failure takes the same shape as a failed job: artifact failed, lifecycle and public
// clip.failed/upload.failed events in one transaction.
type OrphanedProcessingArtifactJob struct {
	db        *sql.DB
	logger    logging.Logger
	interval  time.Duration
	grace     time.Duration
	batchSize int
	stopCh    chan struct{}
	wg        sync.WaitGroup
}

// OrphanedProcessingArtifactConfig configures the reconcile.
type OrphanedProcessingArtifactConfig struct {
	DB        *sql.DB
	Logger    logging.Logger
	Interval  time.Duration // How often to run (default: 5 minutes)
	Grace     time.Duration // Untouched this long without a live job before failing (default: 1 hour)
	BatchSize int           // Max artifacts per pass (default: 100)
}

func NewOrphanedProcessingArtifactJob(cfg OrphanedProcessingArtifactConfig) *OrphanedProcessingArtifactJob {
	j := &OrphanedProcessingArtifactJob{db: cfg.DB, logger: cfg.Logger, interval: cfg.Interval, grace: cfg.Grace, batchSize: cfg.BatchSize, stopCh: make(chan struct{})}
	if j.interval <= 0 {
		j.interval = 5 * time.Minute
	}
	if j.grace <= 0 {
		j.grace = time.Hour
	}
	if j.batchSize <= 0 {
		j.batchSize = 100
	}
	return j
}

func (j *OrphanedProcessingArtifactJob) Start() {
	j.wg.Add(1)
	go j.run()
	j.logger.Info("Orphaned processing artifact reconcile started")
}

func (j *OrphanedProcessingArtifactJob) Stop() {
	close(j.stopCh)
	j.wg.Wait()
}

func (j *OrphanedProcessingArtifactJob) run() {
	defer j.wg.Done()
	ticker := NewJobTicker("orphaned-processing-artifacts", j.interval, 0)
	defer ticker.Stop()
	j.reconcile()
	for {
		select {
		case <-ticker.C:
			j.reconcile()
		case <-j.stopCh:
			return
		}
	}
}

// reconcile runs one pass and returns how many artifacts it failed.
func (j *OrphanedProcessingArtifactJob) reconcile() int {
	if j.db == nil {
		return 0
	}
	ctx, cancel := stoppable(j.stopCh, 60*time.Second)
	defer cancel()
	graceSeconds := max(int64(j.grace.Seconds()), 1)
	rows, err := foghorndb.New(j.db).ListOrphanedProcessingArtifacts(ctx, foghorndb.ListOrphanedProcessingArtifactsParams{GraceSeconds: graceSeconds, BatchLimit: int32(j.batchSize)})
	if err != nil {
		j.logger.WithError(err).Warn("Orphaned processing artifacts: scan failed")
		return 0
	}
	failed := 0
	for _, row := range rows {
		if ctx.Err() != nil {
			break
		}
		if j.failOne(ctx, row.ArtifactHash, row.TenantID, graceSeconds) {
			failed++
		}
	}
	if failed > 0 {
		control.NotifyCatalogDirty()
	}
	return failed
}

func (j *OrphanedProcessingArtifactJob) failOne(ctx context.Context, artifactHash, tenantID string, graceSeconds int64) bool {
	errNotOrphaned := errors.New("artifact is no longer orphaned")
	err := database.WithRetryablePostgresTx(ctx, j.db, nil, func(tx *sql.Tx) error {
		q := foghorndb.New(tx)
		// The enqueue path takes this lock before it looks for and inserts the job, so a job
		// committed by a concurrent enqueue is visible to the guarded update below.
		if err := q.LockProcessingJobIdentity(ctx, foghorndb.LockProcessingJobIdentityParams{Hashtext: artifactHash, Hashtext_2: "process"}); err != nil {
			return err
		}
		art, err := q.FailOrphanedProcessingArtifact(ctx, foghorndb.FailOrphanedProcessingArtifactParams{
			ErrorMessage: orphanedProcessingError, ArtifactHash: artifactHash, TenantID: tenantID, GraceSeconds: graceSeconds,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return errNotOrphaned
		}
		if err != nil {
			return err
		}
		errMsg := orphanedProcessingError
		reason := control.ProcessingFailureReason(errMsg)
		if art.ArtifactType == "clip" {
			data := &ipcpb.ClipLifecycleData{Stage: ipcpb.ClipLifecycleData_STAGE_FAILED, ClipHash: artifactHash, Error: &errMsg, TenantId: &tenantID}
			if art.StreamID != "" {
				data.StreamId = &art.StreamID
			}
			if art.StreamInternalName != "" {
				data.StreamInternalName = &art.StreamInternalName
			}
			return artifactoutbox.EnqueueClipTransitionTx(ctx, tx, data, &publicv1.ClipFailed{Artifact: artifactoutbox.ClipArtifact(artifactHash, art.StreamID), Reason: reason})
		}
		data := &ipcpb.VodLifecycleData{Status: ipcpb.VodLifecycleData_STATUS_FAILED, VodHash: artifactHash, Error: &errMsg, TenantId: &tenantID}
		return artifactoutbox.EnqueueVodTransitionTx(ctx, tx, data, &publicv1.UploadFailed{Artifact: artifactoutbox.UploadArtifact(artifactHash), Reason: reason})
	})
	switch {
	case errors.Is(err, errNotOrphaned):
		return false
	case err != nil:
		j.logger.WithError(err).WithField("artifact_hash", artifactHash).Warn("Orphaned processing artifacts: failing the artifact did not commit")
		return false
	}
	j.logger.WithFields(logging.Fields{"artifact_hash": artifactHash, "tenant_id": tenantID}).Warn("Failed a processing artifact that has no live processing job")
	return true
}
