package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"frameworks/api_balancing/internal/artifactoutbox"
	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// VodCompletionDescriptor is the durable S3 CompleteMultipartUpload input persisted on
// foghorn.vod_metadata.vod_completion_descriptor ATOMICALLY with the 'uploading'->'completing' claim.
// It carries the object key, the multipart upload id, and the ordered part list so the recovery job
// can RETRY CompleteMultipartUpload after a crash that landed before the client's completion call.
type VodCompletionDescriptor struct {
	S3Key    string              `json:"s3_key"`
	UploadID string              `json:"upload_id"`
	Parts    []VodCompletionPart `json:"parts"`
}

// VodCompletionPart is one entry in the ordered multipart part list.
type VodCompletionPart struct {
	PartNumber int32  `json:"part_number"`
	ETag       string `json:"etag"`
}

// CompletingVodRecoveryS3 is the minimal S3 surface the recovery scan needs: retry the multipart
// completion, probe object existence, read the completed object's size, and build the object URL for
// the lifecycle event. *storage.S3Client satisfies it.
type CompletingVodRecoveryS3 interface {
	VodObjectHeader
	CompleteMultipartUpload(ctx context.Context, key, uploadID string, parts []storage.CompletedPart) error
	Exists(ctx context.Context, key string) (bool, error)
	BuildS3URL(key string) string
}

// CompletingVodRecoveryJob is a SERVICE-OWNED reconciliation for VOD uploads stranded in the
// transient 'completing' state. CompleteVodUpload persists 'completing' — together with the full
// multipart completion descriptor — BEFORE calling S3 CompleteMultipartUpload, so a crash anywhere
// from the claim through the durable transition leaves a row this job can converge without the client
// retrying. Using the persisted descriptor it RETRIES CompleteMultipartUpload (idempotent) and:
//
//   - completion succeeds, or the object is already present -> advance to 'processing' (+ PROCESSING
//     lifecycle event) and dispatch the processing job keyed to the persisted processes_json
//     (idempotent), unless the stored object's size differs from the declared size, which marks the
//     upload 'failed' with the mismatch;
//   - the multipart upload is gone AND no object landed, past the grace period -> mark 'failed'
//     (+ FAILED lifecycle event);
//   - object absent within the grace period, or the completion/Exists probe is inconclusive -> leave
//     'completing' for a later pass.
//
// It never default-processes and never marks a row failed while a valid multipart upload or a
// completed object still exists. Every write is guarded on status='completing' and tenant-scoped, so
// it is idempotent and safe on every replica and against a concurrent client completion.
type CompletingVodRecoveryJob struct {
	db         *sql.DB
	s3         CompletingVodRecoveryS3
	logger     logging.Logger
	interval   time.Duration
	staleAfter time.Duration // probe rows whose last attempt is older than this
	failAfter  time.Duration // only mark 'failed' (object absent) once older than this grace
	batchSize  int
	// localBackendID is this cell's local S3 backend fingerprint (control.BackendFingerprint). Recovery does NOT write
	// backend_id (it is set at upload creation); this is the value reconcileOne fences on — a row is reconciled only
	// when its recorded backend_id EXACTLY equals this, so a foreign/unattributed row is left untouched.
	localBackendID string
	stopCh         chan struct{}
	wg             sync.WaitGroup
}

// CompletingVodRecoveryConfig configures the recovery scan.
type CompletingVodRecoveryConfig struct {
	DB         *sql.DB
	S3         CompletingVodRecoveryS3
	Logger     logging.Logger
	Interval   time.Duration // How often to run (default: 2 minutes)
	StaleAfter time.Duration // Probe 'completing' rows older than this (default: 5 minutes)
	FailAfter  time.Duration // Mark absent objects failed only past this grace (default: 1 hour)
	BatchSize  int           // Max rows per pass (default: 50)
	// LocalBackendID is this cell's local S3 backend fingerprint, used to FENCE reconciliation on recorded ownership
	// (recorded backend_id == local). Pass main.go's localBackendFingerprint(localS3). Empty fails every row closed.
	LocalBackendID string
}

// NewCompletingVodRecoveryJob builds the recovery scan with defaulted thresholds. A nil S3 client
// yields a job whose passes are no-ops (existence can't be probed), so callers without S3 configured
// can still register it uniformly.
func NewCompletingVodRecoveryJob(cfg CompletingVodRecoveryConfig) *CompletingVodRecoveryJob {
	interval := cfg.Interval
	if interval == 0 {
		interval = 2 * time.Minute
	}
	staleAfter := cfg.StaleAfter
	if staleAfter == 0 {
		staleAfter = 5 * time.Minute
	}
	failAfter := cfg.FailAfter
	if failAfter == 0 {
		failAfter = 1 * time.Hour
	}
	if failAfter < staleAfter {
		failAfter = staleAfter
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = 50
	}
	return &CompletingVodRecoveryJob{
		db:             cfg.DB,
		s3:             cfg.S3,
		logger:         cfg.Logger,
		interval:       interval,
		staleAfter:     staleAfter,
		failAfter:      failAfter,
		batchSize:      batchSize,
		localBackendID: cfg.LocalBackendID,
		stopCh:         make(chan struct{}),
	}
}

// Start begins the background reconciliation loop.
func (j *CompletingVodRecoveryJob) Start() {
	j.wg.Add(1)
	go j.run()
	j.logger.Info("Completing-VOD recovery job started")
}

// Stop gracefully stops the job.
func (j *CompletingVodRecoveryJob) Stop() {
	close(j.stopCh)
	j.wg.Wait()
	j.logger.Info("Completing-VOD recovery job stopped")
}

func (j *CompletingVodRecoveryJob) run() {
	defer j.wg.Done()
	ticker := NewJobTicker("completing-vod-recovery", j.interval, 0)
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

type completingVodRow struct {
	artifactHash  string
	tenantID      string
	userID        string
	sizeBytes     int64
	s3Key         string
	uploadID      string
	processesJSON string
	backendID     string // backend identity recorded when the upload was CREATED (invariant I2); verified, never reconstructed
	descriptor    VodCompletionDescriptor
	hasDescriptor bool
	pastFailGrace bool
}

func (j *CompletingVodRecoveryJob) reconcile() {
	if j.db == nil || j.s3 == nil {
		return
	}
	ctx, cancel := stoppable(j.stopCh, 60*time.Second)
	defer cancel()

	staleSeconds := int64(j.staleAfter.Seconds())
	if staleSeconds <= 0 {
		staleSeconds = 1
	}
	failSeconds := int64(j.failAfter.Seconds())
	if failSeconds < staleSeconds {
		failSeconds = staleSeconds
	}

	rows, err := foghorndb.New(j.db).ListStaleCompletingVODs(ctx, foghorndb.ListStaleCompletingVODsParams{
		FailSeconds: failSeconds, StaleSeconds: staleSeconds, BatchLimit: int32(j.batchSize),
	})
	if err != nil {
		j.logger.WithError(err).Warn("Completing-VOD recovery: failed to scan stranded uploads")
		return
	}
	var batch []completingVodRow
	for _, row := range rows {
		r := completingVodRow{artifactHash: row.ArtifactHash, tenantID: row.TenantID,
			userID: row.UserID, sizeBytes: row.SizeBytes, s3Key: row.S3Key, uploadID: row.UploadID,
			processesJSON: row.ProcessesJson, backendID: row.BackendID, pastFailGrace: row.PastFailGrace}
		descriptorJSON := row.CompletionDescriptor
		if descriptorJSON != "" {
			if unmErr := json.Unmarshal([]byte(descriptorJSON), &r.descriptor); unmErr != nil {
				j.logger.WithError(unmErr).WithField("artifact_hash", r.artifactHash).Warn("Completing-VOD recovery: undecodable completion descriptor; falling back to existence probe")
			} else if r.descriptor.UploadID != "" && len(r.descriptor.Parts) > 0 {
				r.hasDescriptor = true
			}
		}
		batch = append(batch, r)
	}

	for _, r := range batch {
		select {
		case <-j.stopCh:
			return
		default:
		}
		j.reconcileOne(ctx, r)
	}
}

func (j *CompletingVodRecoveryJob) reconcileOne(ctx context.Context, r completingVodRow) {
	// FENCE FIRST, before ANY S3 call: only reconcile a multipart this cell owns (recorded backend == local). A
	// foreign or unattributed row is left untouched — no CompleteMultipartUpload, no Exists probe, no state change —
	// so recovery never completes an upload on a store this cell must not write (which cleanup would then refuse to
	// delete, leaking it). Pre-cut rows are adopted from the proven cell identity at boot, so a persistent mismatch
	// here is genuinely foreign.
	if ownErr := artifacts.VerifyLocalMultipartOwnership(r.backendID, j.localBackendID); ownErr != nil {
		j.logger.WithError(ownErr).WithField("artifact_hash", r.artifactHash).Warn("Completing-VOD recovery: ownership fence — leaving row untouched (zero S3 calls)")
		return
	}

	// With a persisted completion descriptor, RETRY CompleteMultipartUpload first: a crash BEFORE the
	// client's original completion call leaves a valid multipart upload that only this retry can converge
	// (existence-probing alone would eventually FAIL it even though it was completable). S3 completion is
	// idempotent — a NoSuchUpload/already-completed error just means a prior attempt already finished it,
	// which we resolve by probing the object below.
	if r.hasDescriptor {
		parts := make([]storage.CompletedPart, len(r.descriptor.Parts))
		for i, p := range r.descriptor.Parts {
			parts[i] = storage.CompletedPart{PartNumber: int(p.PartNumber), ETag: p.ETag}
		}
		completeErr := j.s3.CompleteMultipartUpload(ctx, r.s3Key, r.descriptor.UploadID, parts)
		if completeErr == nil {
			// Completion succeeded (or was already done); the object is now present.
			j.convergeCompleted(ctx, r)
			return
		}
		j.logger.WithError(completeErr).WithFields(logging.Fields{
			"artifact_hash": r.artifactHash,
			"upload_id":     r.descriptor.UploadID,
			"s3_key":        r.s3Key,
		}).Info("Completing-VOD recovery: retried CompleteMultipartUpload errored; probing object to decide")
	}

	// Completion errored or no descriptor exists: probe the object to decide. Present -> a prior attempt
	// already completed it, converge. Absent -> only fail past the grace period (S3 may still be
	// finalizing, or the multipart upload may still be valid for a later retry).
	exists, existsErr := j.s3.Exists(ctx, r.s3Key)
	if existsErr != nil {
		// Can't decide — leave 'completing' for the next pass.
		j.logger.WithError(existsErr).WithFields(logging.Fields{
			"artifact_hash": r.artifactHash,
			"s3_key":        r.s3Key,
		}).Warn("Completing-VOD recovery: object-existence probe failed; leaving 'completing'")
		return
	}

	if exists {
		j.convergeCompleted(ctx, r)
		return
	}

	// Object absent. Only mark failed once past the grace period; otherwise S3 may still be finalizing.
	if !r.pastFailGrace {
		return
	}
	j.convergeToFailed(ctx, r)
}

// convergeCompleted runs CompleteVodUpload's stored-object check on a completed upload before
// converging it: an object of the declared size advances to 'processing', a different size fails the
// upload with the mismatch, and a HEAD that cannot answer leaves the row 'completing' for a later pass.
func (j *CompletingVodRecoveryJob) convergeCompleted(ctx context.Context, r completingVodRow) {
	stored, err := CheckCompletedVodObject(ctx, j.s3, r.s3Key, r.sizeBytes)
	if err != nil || !stored.Present {
		j.logger.WithError(err).WithFields(logging.Fields{
			"artifact_hash": r.artifactHash,
			"s3_key":        r.s3Key,
		}).Warn("Completing-VOD recovery: completed object could not be verified; leaving 'completing'")
		return
	}
	if !stored.SizeMismatch {
		j.convergeToProcessing(ctx, r)
		return
	}
	failure := VodSizeMismatchFailure{
		ArtifactHash: r.artifactHash, TenantID: r.tenantID, UploadID: r.uploadID, UserID: r.userID,
		StoredBytes: stored.StoredBytes, DeclaredBytes: r.sizeBytes,
	}
	if txErr := database.WithRetryablePostgresTx(ctx, j.db, nil, func(tx *sql.Tx) error {
		_, failErr := FailVodSizeMismatchTx(ctx, tx, failure)
		return failErr
	}); txErr != nil {
		j.logger.WithError(txErr).WithField("artifact_hash", r.artifactHash).Warn("Completing-VOD recovery: recording the size-mismatch failure failed; row stays 'completing'")
		return
	}
	j.logger.WithFields(logging.Fields{
		"artifact_hash":  r.artifactHash,
		"stored_bytes":   stored.StoredBytes,
		"declared_bytes": r.sizeBytes,
	}).Warn("Completing-VOD recovery: stored object size differs from declared size, marked upload failed")
}

// convergeToProcessing advances a stranded 'completing' row to 'processing', inserts its processing
// job, and emits the PROCESSING lifecycle event in ONE transaction — the same atomic shape as
// CompleteVodUpload. If any step fails the whole tx rolls back and the row stays 'completing' (still
// re-scanned next pass), so the row is never left 'processing' with no job. The processing job is
// keyed to the SAME requested outputs the client asked for via the persisted vod_metadata.processes_json
// (falling back to default processing only when no spec was persisted). InsertProcessingJobWithSourceParamsTx
// dedups to any job already inserted by a concurrent client completion, so a re-run converges without
// creating a duplicate.
func (j *CompletingVodRecoveryJob) convergeToProcessing(ctx context.Context, r completingVodRow) {
	// Ownership is already fenced at reconcileOne entry (recorded backend == local), so by here the row is provably
	// owned; backend_id is recorded at creation (invariant I2) and never reconstructed here.
	s3URL := j.s3.BuildS3URL(r.s3Key)
	moved := false
	err := database.WithRetryablePostgresTx(ctx, j.db, nil, func(tx *sql.Tx) error {
		affected, execErr := foghorndb.New(tx).MarkCompletingVODProcessing(ctx, foghorndb.MarkCompletingVODProcessingParams{
			ArtifactHash: r.artifactHash, S3Url: sql.NullString{String: s3URL, Valid: s3URL != ""}, TenantID: r.tenantID,
		})
		if execErr != nil {
			return execErr
		}
		if affected == 0 {
			return nil // row left 'completing' under us (concurrent completion/abort) — emit no event, no job
		}
		if _, jobErr := InsertProcessingJobWithSourceParamsTx(ctx, tx, r.tenantID, r.artifactHash, "process", nil, r.processesJSON, "", nil, ""); jobErr != nil {
			return jobErr
		}
		data := &ipcpb.VodLifecycleData{
			Status:   ipcpb.VodLifecycleData_STATUS_PROCESSING,
			VodHash:  r.artifactHash,
			S3Url:    &s3URL,
			TenantId: &r.tenantID,
		}
		if r.uploadID != "" {
			data.UploadId = &r.uploadID
		}
		if r.userID != "" {
			data.UserId = &r.userID
		}
		if r.sizeBytes > 0 {
			sz := uint64(r.sizeBytes)
			data.SizeBytes = &sz
		}
		moved = true
		return artifactoutbox.EnqueueVodTransitionTx(ctx, tx, data, &publicv1.UploadCompleted{
			Artifact:  artifactoutbox.UploadArtifact(r.artifactHash),
			SizeBytes: r.sizeBytes,
		})
	})
	if err != nil {
		j.logger.WithError(err).WithField("artifact_hash", r.artifactHash).Warn("Completing-VOD recovery: convergence to processing failed; row stays 'completing' for a later pass")
		return
	}
	if moved {
		// The tx variant does not notify (the row is not durable until commit); wake dispatchers here.
		NotifyProcessingJobQueued()
		j.logger.WithFields(logging.Fields{
			"artifact_hash": r.artifactHash,
			"s3_key":        r.s3Key,
		}).Info("Completing-VOD recovery: object present, converged stranded upload to processing")
	}
}

// convergeToFailed marks a stranded 'completing' row whose object is confirmed absent past the grace
// period as 'failed', emitting the FAILED lifecycle event in ONE transaction.
func (j *CompletingVodRecoveryJob) convergeToFailed(ctx context.Context, r completingVodRow) {
	errMsg := fmt.Sprintf("VOD upload stranded in 'completing'; object absent past grace (%s)", j.failAfter)
	err := database.WithRetryablePostgresTx(ctx, j.db, nil, func(tx *sql.Tx) error {
		affected, execErr := foghorndb.New(tx).MarkCompletingVODFailed(ctx, foghorndb.MarkCompletingVODFailedParams{
			ErrorMessage: sql.NullString{String: errMsg, Valid: true}, ArtifactHash: r.artifactHash, TenantID: r.tenantID,
		})
		if execErr != nil {
			return execErr
		}
		if affected == 0 {
			return nil // row left 'completing' under us — emit no FAILED event
		}
		data := &ipcpb.VodLifecycleData{
			Status:   ipcpb.VodLifecycleData_STATUS_FAILED,
			VodHash:  r.artifactHash,
			TenantId: &r.tenantID,
			Error:    &errMsg,
		}
		if r.uploadID != "" {
			data.UploadId = &r.uploadID
		}
		if r.userID != "" {
			data.UserId = &r.userID
		}
		return artifactoutbox.EnqueueVodTransitionTx(ctx, tx, data, &publicv1.UploadFailed{
			Artifact: artifactoutbox.UploadArtifact(r.artifactHash),
			Reason:   publicv1.MediaFailureReason_MEDIA_FAILURE_REASON_STORAGE_FAILED,
		})
	})
	if err != nil {
		j.logger.WithError(err).WithField("artifact_hash", r.artifactHash).Warn("Completing-VOD recovery: convergence to failed failed")
		return
	}
	j.logger.WithFields(logging.Fields{
		"artifact_hash": r.artifactHash,
		"s3_key":        r.s3Key,
	}).Warn("Completing-VOD recovery: object confirmed absent past grace, marked stranded upload failed")
}
