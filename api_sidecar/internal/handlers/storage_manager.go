package handlers

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"io"

	"frameworks/api_sidecar/internal/appconfig"
	"frameworks/api_sidecar/internal/config"
	"frameworks/api_sidecar/internal/control"
	"frameworks/api_sidecar/internal/leases"
	"frameworks/api_sidecar/internal/netstat"
	"frameworks/api_sidecar/internal/relay"
	"frameworks/api_sidecar/internal/storage"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dtsh"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvr"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// PresignedTransfer abstracts presigned-URL upload/download so tests can
// inject fakes without hitting the network.
type PresignedTransfer interface {
	UploadFileToPresignedURL(ctx context.Context, url, localPath string, onProgress storage.ProgressCallback) error
	UploadFileParts(ctx context.Context, partURLs []string, localPath string, size, partSize int64, onProgress storage.ProgressCallback) error
	UploadToPresignedURL(ctx context.Context, url string, reader io.Reader, size int64, onProgress storage.ProgressCallback) error
	DownloadToFileFromPresignedURL(ctx context.Context, url, localPath string, onProgress storage.ProgressCallback) error
	DownloadFromPresignedURL(ctx context.Context, url string, writer io.Writer, onProgress storage.ProgressCallback) (int64, error)
}

// NOTE: This storage manager uses presigned URLs for S3 operations.
// S3 credentials are held by Foghorn (trusted infrastructure) only.
// Helmsman (untrusted edge) receives time-limited presigned URLs.

// AssetType represents the type of storage asset
type AssetType string

const (
	AssetTypeClip AssetType = "clip"
	AssetTypeDVR  AssetType = "dvr"
	AssetTypeVOD  AssetType = "vod"
)

// FreezeCandidate holds information about an asset candidate for freezing
type FreezeCandidate struct {
	AssetType    AssetType
	AssetHash    string
	TenantID     string
	StreamID     string // Stream UUID (from directory structure)
	FilePath     string // For clips: file path; for DVR: directory path
	SizeBytes    uint64
	CreatedAt    time.Time
	AccessCount  int
	LastAccessed time.Time
	Priority     float64 // Lower = higher priority for freezing
}

// ParsedManifest holds data extracted from an HLS manifest
type ParsedManifest struct {
	TargetDuration int
	Segments       []ParsedSegment
}

// ParsedSegment holds a single segment's metadata from the manifest
type ParsedSegment struct {
	Name     string
	Duration float64
}

// StorageManager manages cold storage operations (freeze)
type StorageManager struct {
	logger   logging.Logger
	basePath string
	nodeID   string
	capacity uint64
	running  bool
	stopCh   chan struct{}

	// Presigned URL client (NO S3 credentials - uses presigned URLs from Foghorn)
	presignedClient PresignedTransfer

	// Control IPC — function fields so tests can inject fakes
	requestFreezePermission func(ctx context.Context, assetType, assetHash string, sizeBytes uint64) (*ipcpb.FreezePermissionResponse, error)
	sendSyncComplete        func(requestID, assetHash, status string, sizeBytes uint64, errMsg string, dtshIncluded bool, localMissing bool, indexVersion *int64) error
	sendFreezeProgress      func(requestID, assetHash string, percent uint32, bytesUploaded uint64) error
	sendStorageLifecycle    func(data *ipcpb.StorageLifecycleData) error
	requestCanDelete        func(ctx context.Context, assetHash string) (bool, string, int64, error)
	sendArtifactDeleted     func(assetHash, filePath, reason, assetType string, sizeBytes uint64) error
	// DVR reclaim seams — function fields so tests can drive the active-DVR eviction stage of
	// reclaimToTarget without a live control-plane DVR manager. Default to the real control globals.
	activeDVRHashes    func() map[string]bool
	evictDVRSegmentsFn func(ctx context.Context, dvrHash string, targetBytes uint64) (segments int, freedBytes uint64)
	// statDiskSpace reads the raw filesystem stats under the media root; nil
	// reads the real filesystem. Tests set it so verdicts do not depend on the
	// free space of the host running them.
	statDiskSpace storage.DiskStatFunc

	// Thresholds
	freezeThreshold      float64       // Start freezing at this % (default: 85%)
	targetThreshold      float64       // Target usage after freeze (default: 70%)
	deleteThreshold      float64       // Delete even frozen assets if above this % (default: 95%)
	softCleanupThreshold float64       // Projected-usage trigger for proactive background cleanup (default: freezeThreshold)
	minRetentionHours    int           // Never freeze assets younger than this
	checkInterval        time.Duration // Normal polling interval

	// Hybrid trigger mechanism
	urgentFreezeCh  chan struct{}
	lastUrgentCheck time.Time
	urgentDebounce  time.Duration

	pressureUploads pressureUploads

	// Freeze tracking
	freezeTracker struct {
		mu       sync.RWMutex
		inFlight map[string]bool // assetHash -> true if freezing
	}
}

var (
	storageManager *StorageManager
	storageLogger  logging.Logger
)

// InitStorageManager initializes the storage manager for cold storage operations.
// NOTE: S3 credentials are held by Foghorn, not here. We use presigned URLs.
func InitStorageManager(logger logging.Logger, basePath, nodeID string, thresholds StorageThresholds) error {
	if storageManager != nil {
		return nil // Already initialized
	}

	storageLogger = logger

	// Create presigned URL client (no S3 credentials needed!)
	presignedClient := storage.NewPresignedClient(logger).WithPacer(storage.RecordingUploads)

	storageManager = &StorageManager{
		logger:               logger,
		basePath:             basePath,
		nodeID:               nodeID,
		capacity:             thresholds.CapacityBytes,
		running:              false,
		stopCh:               make(chan struct{}),
		presignedClient:      presignedClient,
		freezeThreshold:      thresholds.FreezeThreshold,
		targetThreshold:      thresholds.TargetThreshold,
		deleteThreshold:      0.95, // 95%
		softCleanupThreshold: thresholds.SoftCleanupThreshold,
		minRetentionHours:    1,
		checkInterval:        5 * time.Minute,
		urgentFreezeCh:       make(chan struct{}, 1),
		urgentDebounce:       2 * time.Second,

		requestFreezePermission: control.RequestFreezePermission,
		sendSyncComplete:        control.SendSyncComplete,
		sendFreezeProgress:      control.SendFreezeProgress,
		sendStorageLifecycle:    control.SendStorageLifecycle,
		requestCanDelete:        control.RequestCanDelete,
		sendArtifactDeleted:     control.SendArtifactDeleted,
		activeDVRHashes:         control.GetActiveDVRHashes,
	}
	storageManager.evictDVRSegmentsFn = storageManager.dropPressuredDVRSegments

	storageManager.freezeTracker.inFlight = make(map[string]bool)

	// SoftCleanupThreshold defaults to freezeThreshold when caller didn't set
	// it. Both gate "85% is getting full"; operators can tune the soft tier
	// independently if they want to start proactive cleanup earlier.
	if storageManager.softCleanupThreshold <= 0 {
		storageManager.softCleanupThreshold = storageManager.freezeThreshold
	}

	// Start monitoring in background
	go storageManager.start()
	go newUploadBudget(storage.RecordingUploads, netstat.NewReader("/"), storageManager.diskNeedsUploads).run(storageManager.stopCh)

	// Register handlers for cold storage operations from Foghorn.
	control.SetFreezeRequestHandler(storageManager.HandleFreezeRequest)

	control.SetDtshSyncRequestHandler(func(req *ipcpb.DtshSyncRequest) {
		ctx := context.Background()
		if err := storageManager.SyncDtshOnly(ctx, req); err != nil {
			logger.WithError(err).WithFields(logging.Fields{
				"request_id": req.GetRequestId(),
				"asset_type": req.GetAssetType(),
				"asset_hash": req.GetAssetHash(),
			}).Warn("Incremental .dtsh sync failed")
		}
	})

	// Register processing job handler
	procHandler := NewProcessingJobHandler(logger, appconfig.MistServerURL(), basePath, appconfig.StateDir())
	control.SetProcessingJobHandler(func(req *ipcpb.ProcessingJobRequest, send func(*ipcpb.ControlMessage)) {
		procHandler.Handle(req, send)
	})
	go func() {
		<-storageManager.stopCh
		procHandler.stopWork()
	}()
	go runClipCutSweep(storageManager.stopCh, basePath, logger, control.RequestEndedClipCuts)

	// DVR finalize-time retry: Foghorn pushes RetryDVRSegmentUpload listing
	// segments still pending/failed. For each, look up the local file under
	// the active DVR's segments directory, the local segment index, or the
	// on-disk DVR tree; if present, request a fresh presigned URL via
	// RecordDVRSegment and re-upload. If absent, emit
	// DVRSegmentDropped(was_uploaded=false) so Foghorn classifies it as
	// lost_local — any chapter overlapping the row will then move to
	// failed_source_missing at finalization. Transient presign/upload
	// failures are not classified here; FinalizeDVR owns the retry
	// deadline and marks remaining pending rows lost after the budget.
	control.SetRetryDVRSegmentHandler(func(req *ipcpb.RetryDVRSegmentUpload) {
		dvrHash := req.GetDvrHash()
		dm := control.GetDVRManager()
		if dm == nil {
			return
		}
		job, ok := control.LookupActiveDVR(dvrHash)
		var outputDir string
		var jobLogger logging.Logger
		if ok && job != nil {
			outputDir = job.OutputDir
			jobLogger = job.Logger
		} else {
			jobLogger = logger
		}
		refs := req.GetSegments()
		if len(refs) == 0 && len(req.GetSegmentNames()) > 0 {
			restoreCtx, restoreCancel := context.WithTimeout(context.Background(), 30*time.Second)
			resp, restoreErr := control.SendRestoreLocalSegmentIndex(restoreCtx, dvrHash, req.GetSegmentNames())
			restoreCancel()
			if restoreErr != nil {
				jobLogger.WithError(restoreErr).WithField("dvr_hash", dvrHash).Debug("Retry ledger lookup unavailable; leaving segments pending")
				return
			}
			refs = resp.GetSegments()
		}
		for _, ref := range refs {
			name := ref.GetSegmentName()
			// The upload sends the named file, so a name must not address
			// one outside the recording.
			if !dvrpolicy.ValidSegmentName(name) {
				continue
			}
			segPath := resolveRetryDVRSegmentPath(basePath, dvrHash, name, outputDir, logger)
			info, statErr := os.Stat(segPath)
			if statErr != nil {
				if dropErr := control.SendDVRSegmentDropped(dvrHash, name, "upload_failed", segPath,
					ref.GetMediaStartMs(), ref.GetMediaEndMs(), ref.GetDurationMs(), 0, false); dropErr != nil {
					jobLogger.WithError(dropErr).WithField("segment", name).Debug("Failed to report missing-local-file as lost")
				}
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), dvr.SegmentRetryUploadTimeout)
			// Request a fresh presigned URL. RecordDVRSegment is idempotent
			// on (artifact_hash, segment_name) but still requires exact
			// ledger timing so a wrong file with the same name cannot heal a
			// gap or claim another segment's sequence.
			resp, recErr := control.RecordDVRSegment(ctx, dvrHash, name, segPath,
				ref.GetMediaStartMs(), ref.GetMediaEndMs(), ref.GetDurationMs())
			if recErr != nil || resp == nil || !resp.GetAccepted() || resp.GetPresignedPutUrl() == "" {
				cancel()
				jobLogger.WithFields(logging.Fields{
					"dvr_hash": dvrHash,
					"segment":  name,
				}).Debug("Retry presign unavailable; leaving segment pending for next finalize retry tick")
				continue
			}
			if upErr := dm.UploadSegmentForRetry(ctx, segPath, resp.GetPresignedPutUrl()); upErr != nil {
				cancel()
				if errors.Is(upErr, control.ErrSegmentUploadInFlight) {
					jobLogger.WithField("segment", name).Debug("Retry skipped; an upload of this segment is already in flight")
					continue
				}
				jobLogger.WithError(upErr).WithField("segment", name).Warn("Retry upload failed; leaving segment pending for next finalize retry tick")
				continue
			}
			cancel()
			if markErr := control.SendMarkDVRSegmentUploaded(dvrHash, name, uint64(info.Size())); markErr != nil {
				jobLogger.WithError(markErr).WithField("segment", name).Warn("Failed to mark segment uploaded after retry")
			}
			if idx := control.LocalSegmentIndexInstance(logger); idx != nil {
				idx.MarkUploaded(dvrHash, name, segPath, info.Size())
			}
		}
	})

	// Chapter reclaim: Foghorn issues ReclaimDVRSegment once every
	// overlapping chapter has reached state='frozen' (canonical .mkv +
	// .dtsh durably on S3). The local TS files are now redundant and
	// can be deleted. Foghorn deletes the recovery-bridge S3 objects
	// directly; this handler only touches the local filesystem.
	control.SetReclaimDVRSegmentHandler(func(req *ipcpb.ReclaimDVRSegment) {
		dm := control.GetDVRManager()
		if dm == nil {
			return
		}
		names := req.GetSegmentNames()
		if len(names) == 0 {
			return
		}
		deleted, _ := dm.EvictUploadedSegments(req.GetDvrHash(), names, "chapter_reclaim")
		logger.WithFields(logging.Fields{
			"dvr_hash": req.GetDvrHash(),
			"deleted":  deleted,
			"asked":    len(names),
		}).Info("Chapter reclaim: removed local DVR segments")
	})

	logger.WithFields(logging.Fields{
		"base_path":        basePath,
		"node_id":          nodeID,
		"freeze_threshold": storageManager.freezeThreshold,
		"target_threshold": storageManager.targetThreshold,
		"check_interval":   storageManager.checkInterval,
	}).Info("Storage manager initialized (presigned URL mode)")

	return nil
}

// StorageThresholds holds configurable thresholds for storage management
type StorageThresholds struct {
	FreezeThreshold float64
	TargetThreshold float64
	CapacityBytes   uint64
	// SoftCleanupThreshold is the projected post-write usage at which the
	// admission path kicks off proactive background cleanup. 0 means default
	// to FreezeThreshold.
	SoftCleanupThreshold float64
}

// StopStorageManager stops the storage manager
func StopStorageManager() {
	if storageManager != nil && storageManager.running {
		close(storageManager.stopCh)
		storageLogger.Info("Storage manager stopped")
	}
}

func resolveRetryDVRSegmentPath(basePath, dvrHash, segmentName, outputDir string, logger logging.Logger) string {
	if outputDir != "" {
		if p := filepath.Join(outputDir, "segments", segmentName); fileExists(p) {
			return p
		}
	}
	if idx := control.LocalSegmentIndexInstance(logger); idx != nil {
		if p, ok := idx.LocalPath(dvrHash, segmentName); ok && fileExists(p) {
			return p
		}
	}
	dvrRoot := filepath.Join(basePath, "dvr")
	streamDirs, err := os.ReadDir(dvrRoot)
	if err != nil {
		return ""
	}
	for _, streamDir := range streamDirs {
		if !streamDir.IsDir() {
			continue
		}
		p := filepath.Join(dvrRoot, streamDir.Name(), dvrHash, "segments", segmentName)
		if fileExists(p) {
			return p
		}
	}
	return ""
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info != nil && !info.IsDir()
}

// TriggerStorageCheck triggers an urgent storage check (debounced)
// Call this after writing new clips or DVR segments
func TriggerStorageCheck() {
	if storageManager == nil || !storageManager.running {
		return
	}
	select {
	case storageManager.urgentFreezeCh <- struct{}{}:
	default:
		// Already pending
	}
}

// start begins the storage management loop with hybrid triggering
func (sm *StorageManager) start() {
	sm.running = true
	ticker := time.NewTicker(sm.checkInterval)
	defer ticker.Stop()

	sm.logger.Info("Storage manager started")

	for {
		select {
		case <-sm.stopCh:
			sm.running = false
			return
		case <-ticker.C:
			if err := sm.checkAndManageStorage(); err != nil {
				sm.logger.WithError(err).Error("Storage management check failed")
			}
		case <-sm.urgentFreezeCh:
			// Debounce urgent checks
			if time.Since(sm.lastUrgentCheck) < sm.urgentDebounce {
				continue
			}
			sm.lastUrgentCheck = time.Now()
			sm.logger.Info("Urgent storage check triggered")
			if err := sm.checkAndManageStorage(); err != nil {
				sm.logger.WithError(err).Error("Urgent storage management check failed")
			}
		}
	}
}

// checkAndManageStorage checks storage usage and performs freeze/cleanup if needed
func (sm *StorageManager) checkAndManageStorage() error {
	usagePercent, usedBytes, totalBytes, err := sm.getStorageUsage()
	if err != nil {
		return fmt.Errorf("failed to get storage usage: %w", err)
	}

	sm.logger.WithFields(logging.Fields{
		"usage_percent": usagePercent,
		"used_gb":       float64(usedBytes) / (1024 * 1024 * 1024),
		"total_gb":      float64(totalBytes) / (1024 * 1024 * 1024),
	}).Info("Storage usage check")

	if usagePercent >= sm.deleteThreshold {
		sm.logger.WithFields(logging.Fields{
			"usage_percent":    usagePercent,
			"delete_threshold": sm.deleteThreshold,
		}).Warn("Storage above delete threshold, starting emergency cleanup")
		return sm.fallbackCleanup(usedBytes, totalBytes)
	}

	// Check if freeze is needed
	if usagePercent < sm.freezeThreshold {
		return nil // No action needed
	}

	// Check if cold storage is available (requires Foghorn connection)
	if !control.IsConnected() {
		sm.logger.Warn("Storage above threshold but Foghorn not connected, falling back to cleanup")
		return sm.fallbackCleanup(usedBytes, totalBytes)
	}

	sm.logger.WithFields(logging.Fields{
		"usage_percent":    usagePercent,
		"freeze_threshold": sm.freezeThreshold,
	}).Info("Storage usage above threshold, starting freeze operation")

	// Calculate how much space we need to free
	targetBytes := uint64(float64(totalBytes) * sm.targetThreshold)
	bytesToFree := usedBytes - targetBytes

	// Run the single ordered reclaim engine: block caches → safe DVR segments →
	// CanDelete-approved full clip/VOD copies. Normal pressure must use the SAME
	// cheapest-transient-first order as the emergency path so a valuable full
	// copy is never evicted while cheaper .blocks caches or safe DVR segments
	// remain. Freezing only UPLOADS an asset to S3 and RETAINS the local file, so
	// it frees zero disk and never counts toward the target; unsynced candidates
	// are uploaded (frozen) so a later pass can evict them once Foghorn reports
	// them durable.
	res := sm.reclaimToTarget(context.Background(), bytesToFree)

	if res.uncatalogedCount > 0 {
		sm.logger.WithFields(logging.Fields{
			"candidate_count": res.uncatalogedCount,
			"sample_hashes":   res.uncatalogedSamples,
		}).Warn("Skipped freeze candidates that are not cataloged")
	}

	sm.logger.WithFields(logging.Fields{
		"deleted_count":  res.deletedCount,
		"sync_triggered": res.syncTriggered,
		"freed_gb":       float64(res.freedBytes) / (1024 * 1024 * 1024),
		"initial_usage":  usagePercent,
	}).Info("Storage pressure pass completed")

	return nil
}

// pressureEvictionResult summarizes one normal-pressure eviction pass.
type pressureEvictionResult struct {
	freedBytes         uint64 // bytes ACTUALLY deleted from local disk
	deletedCount       int    // assets whose local copy was evicted
	syncTriggered      int    // unsynced assets queued for upload for a later eviction pass
	uncatalogedCount   int
	uncatalogedSamples []string
}

// reclaimToTarget is the single ordered local-disk reclaim engine shared by
// every storage-pressure path: normal pressure (checkAndManageStorage between
// the freeze and delete thresholds), emergency cleanup (fallbackCleanup above
// the delete threshold), and disk-write admission (ensureRoomForDiskWrite /
// kickoffBackgroundCleanup via fallbackCleanupWithTarget). Reclaim runs
// cheapest-transient-first so a valuable full clip/VOD copy is the LAST class
// evicted, never the first:
//
//  1. .blocks relay block caches — rebuildable transient partial-cache data,
//     not authoritative storage, so no CanDelete check is needed.
//  2. safe-to-evict active-DVR segments — transient already-uploaded segments
//     outside the effective live window, chosen by Foghorn.
//  3. CanDelete-approved full clip/VOD copies — authoritative, evicted only
//     when Foghorn confirms a durable S3 copy exists.
//
// Only bytes ACTUALLY deleted from local disk count toward bytesToFree; an
// unsynced full-copy candidate is queued for UPLOAD (frozen, on a goroutine of
// its own: a pass never waits for an upload) so a LATER pass can evict it, which frees no disk now and never counts — the freeze is ADDITIONAL to
// the reclaim, making future eviction possible. Destructive classes
// (block/DVR/clip/VOD deletion) are gated on IsDestructiveCleanupAllowed so the
// boot pause cannot evict a file whose lease isn't established yet; the
// non-destructive freeze-upload still proceeds under the pause. The pass ends
// with ctx, after the step in progress.
func (sm *StorageManager) reclaimToTarget(ctx context.Context, bytesToFree uint64) pressureEvictionResult {
	res := pressureEvictionResult{uncatalogedSamples: make([]string, 0, 5)}
	if bytesToFree == 0 {
		return res
	}
	destructiveAllowed := leases.IsDestructiveCleanupAllowed()

	// 1. Block caches — cheapest, rebuildable, non-authoritative. They must lose
	// before any full copy. RemoveAll is destructive, so gate on the boot pause.
	// The orphan-sidecar sweep runs after block eviction so a sidecar whose
	// .blocks dir this pass removed goes in the same pass.
	if destructiveAllowed {
		res.freedBytes += sm.evictBlockCaches(bytesToFree)
		res.freedBytes += sm.evictOrphanSidecars()
		if res.freedBytes >= bytesToFree {
			return res
		}
	}

	// 2. Active-DVR safe segments. getFreezeCandidates skips active DVR hashes (so cleanup never
	// RemoveAlls an active recording's directory), so segment-level eviction of already-uploaded
	// segments outside the rolling window happens here, before the full-copy loop. Foghorn picks the
	// safe set. Destructive, so boot-gated. The DELETED BYTES count toward the target, so once DVR
	// reclaim alone satisfies the deficit the engine STOPS before deleting any valuable full copy.
	if destructiveAllowed {
		for activeHash := range sm.activeDVRHashes() {
			if res.freedBytes >= bytesToFree || ctx.Err() != nil {
				return res
			}
			// Pass the REMAINING deficit so this DVR stops evicting once the target is met, rather than
			// deleting up to 10*500 segments per active DVR regardless of how little is still needed.
			segs, freedBytes := sm.evictDVRSegmentsFn(ctx, activeHash, bytesToFree-res.freedBytes)
			if segs > 0 {
				res.freedBytes += freedBytes
				sm.logger.WithFields(logging.Fields{
					"dvr_hash":         activeHash,
					"segments_evicted": segs,
					"bytes_evicted":    freedBytes,
				}).Info("Evicted segments from active DVR under storage pressure")
			}
		}
	}

	// The DVR loop above may, on its final (or only) active DVR, free MORE than the remaining deficit;
	// the top-of-loop check cannot catch an overshoot on the last iteration. Return here before the
	// full-copy stage so the uint64 (bytesToFree - res.freedBytes) passed below can never underflow into
	// an enormous target that would evict every eligible full copy.
	if res.freedBytes >= bytesToFree {
		return res
	}

	// 3. Full clip/VOD copies last — authoritative, CanDelete-gated. DVR is not
	// a candidate here; whole-directory DVR freeze would recreate an edge-authored
	// archive manifest, and DVR is reclaimed segment-wise in stage 2.
	candidates, err := sm.getFreezeCandidates(filepath.Join(sm.basePath, "clips"), AssetTypeClip)
	if err != nil {
		sm.logger.WithError(err).Warn("Failed to get clip freeze candidates")
	}

	// Skip VOD candidates while any degraded VOD source lease is held: a degraded
	// lease has no path mapping (boot rebuild couldn't resolve internal_name →
	// artifact_hash on this node), so the candidate-level exact-path-lease check
	// cannot protect the file Mist is actively reading. Clips/DVR can still be
	// reclaimed.
	if tracker := leases.GlobalTracker(); tracker == nil || !tracker.DegradedVodCleanupActive() {
		vodDir := filepath.Join(sm.basePath, "vod")
		vodCandidates, verr := sm.getFreezeCandidates(vodDir, AssetTypeVOD)
		if verr != nil {
			sm.logger.WithError(verr).Warn("Failed to get VOD freeze candidates")
		} else {
			candidates = append(candidates, vodCandidates...)
		}
	}

	// Sort candidates by priority (lowest = first to reclaim).
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].Priority < candidates[j].Priority
	})

	loopRes := sm.evictClipVodCandidates(ctx, candidates, bytesToFree-res.freedBytes)
	res.freedBytes += loopRes.freedBytes
	res.deletedCount += loopRes.deletedCount
	res.syncTriggered += loopRes.syncTriggered
	res.uncatalogedCount += loopRes.uncatalogedCount
	res.uncatalogedSamples = append(res.uncatalogedSamples, loopRes.uncatalogedSamples...)
	return res
}

// canDeleteBatch is how many copies one reclaim pass asks Foghorn about at a time.
const canDeleteBatch = 8

type canDeleteVerdict struct {
	candidate      FreezeCandidate
	safe           bool
	reason         string
	warmDurationMs int64
	err            error
}

// canDeleteNext asks Foghorn, all at once, about the copies from candidates[next] on that would free bytesToFree, at
// most canDeleteBatch of them, and returns the answers in order with the index to go on from. Copies whose upload is
// running or queued have no durable copy yet and are passed over.
func (sm *StorageManager) canDeleteNext(ctx context.Context, candidates []FreezeCandidate, next int, bytesToFree uint64) ([]canDeleteVerdict, int) {
	var verdicts []canDeleteVerdict
	var bytes uint64
	for ; next < len(candidates) && len(verdicts) < canDeleteBatch && bytes < bytesToFree; next++ {
		if sm.uploadUnderWay(candidates[next].AssetHash) {
			continue
		}
		verdicts = append(verdicts, canDeleteVerdict{candidate: candidates[next]})
		bytes += candidates[next].SizeBytes
	}
	var asked sync.WaitGroup
	for i := range verdicts {
		asked.Go(func() {
			v := &verdicts[i]
			askCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			v.safe, v.reason, v.warmDurationMs, v.err = sm.requestCanDelete(askCtx, v.candidate.AssetHash)
		})
	}
	asked.Wait()
	return verdicts, next
}

// evictClipVodCandidates is stage 3 of reclaimToTarget: the CanDelete-guarded
// eviction loop over full clip/VOD copies. A candidate's bytes count toward
// bytesToFree only when Foghorn confirms the asset is durably synced to S3
// (CanDelete) and the local copy is then deleted. A candidate that is not yet
// synced is queued for upload (frozen) so a LATER pass can evict it — freezing
// retains the local file and frees no disk, so it never counts toward the target.
// Candidates are clip/VOD only; DVR eviction is ledger-driven in stage 2.
func (sm *StorageManager) evictClipVodCandidates(ctx context.Context, candidates []FreezeCandidate, bytesToFree uint64) pressureEvictionResult {
	res := pressureEvictionResult{uncatalogedSamples: make([]string, 0, 5)}
	destructiveAllowed := leases.IsDestructiveCleanupAllowed()

	var verdicts []canDeleteVerdict
	for next := 0; res.freedBytes < bytesToFree && ctx.Err() == nil; {
		if len(verdicts) == 0 {
			verdicts, next = sm.canDeleteNext(ctx, candidates, next, bytesToFree-res.freedBytes)
			if len(verdicts) == 0 {
				break
			}
		}
		candidate, safeToDelete, reason, warmDurationMs, err := verdicts[0].candidate, verdicts[0].safe, verdicts[0].reason, verdicts[0].warmDurationMs, verdicts[0].err
		verdicts = verdicts[1:]
		if err != nil {
			// Foghorn unreachable — never delete blind (data safety first).
			sm.logger.WithError(err).WithField("asset_hash", candidate.AssetHash).Warn("Failed to check if asset can be deleted")
			continue
		}

		if !safeToDelete {
			if reason == "not_found" {
				res.uncatalogedCount++
				if len(res.uncatalogedSamples) < cap(res.uncatalogedSamples) {
					res.uncatalogedSamples = append(res.uncatalogedSamples, candidate.AssetHash)
				}
				continue
			}
			// Not durable on S3 yet: have it uploaded (frozen) so a later pass
			// can evict it. This retains the local file and frees no disk, so
			// it must NOT count toward bytesToFree.
			if sm.queuePressureUpload(candidate) {
				sm.logger.WithFields(logging.Fields{
					"asset_hash": candidate.AssetHash,
					"reason":     reason,
				}).Debug("Asset not safe to delete; queued its upload for a later eviction pass")
				res.syncTriggered++
			}
			continue
		}

		// CanDelete approved. Deleting local files is destructive, so respect
		// the boot pause exactly like fallbackCleanupWithTarget: before Mist
		// reconcile completes, leases may not yet be established and a file that
		// should be pinned isn't. A later post-reconcile pass evicts it.
		if !destructiveAllowed {
			continue
		}

		// Synced to S3: delete the local copy and count the reclaimed bytes.
		deleteErr := leases.DeleteFileIfUnleased(candidate.FilePath)
		if errors.Is(deleteErr, leases.ErrLeaseHeld) {
			sm.logger.WithField("file", candidate.FilePath).Info("Normal-pressure eviction skipped: lease held")
			continue
		}
		// The cleanup monitor reclaims the same files on the same tick; whichever
		// loop deletes first reports the eviction.
		if errors.Is(deleteErr, os.ErrNotExist) {
			sm.logger.WithField("file", candidate.FilePath).Debug("Normal-pressure eviction skipped: already evicted")
			continue
		}
		if deleteErr != nil {
			sm.logger.WithError(deleteErr).WithField("asset_hash", candidate.AssetHash).Warn("Failed to delete local copy")
			errStr := deleteErr.Error()
			_ = sm.sendStorageLifecycle(&ipcpb.StorageLifecycleData{ //nolint:errcheck // best-effort report
				Action:    ipcpb.StorageLifecycleData_ACTION_EVICT_FAILED,
				AssetType: string(candidate.AssetType),
				AssetHash: candidate.AssetHash,
				SizeBytes: candidate.SizeBytes,
				Error:     &errStr,
			})
			continue
		}
		// Clean up auxiliary sidecars after the main file deletion succeeds.
		_ = os.Remove(candidate.FilePath + ".dtsh")
		_ = os.Remove(candidate.FilePath + ".gop")
		forgetArtifact(candidate.AssetHash)

		_ = sm.sendStorageLifecycle(&ipcpb.StorageLifecycleData{ //nolint:errcheck // best-effort report
			Action:         ipcpb.StorageLifecycleData_ACTION_EVICTED,
			AssetType:      string(candidate.AssetType),
			AssetHash:      candidate.AssetHash,
			SizeBytes:      candidate.SizeBytes,
			WarmDurationMs: &warmDurationMs,
		})
		_ = sm.sendArtifactDeleted(candidate.AssetHash, candidate.FilePath, "eviction", string(candidate.AssetType), candidate.SizeBytes) //nolint:errcheck // best-effort report

		res.freedBytes += candidate.SizeBytes
		res.deletedCount++
		sm.logger.WithFields(logging.Fields{
			"asset_hash":       candidate.AssetHash,
			"asset_type":       candidate.AssetType,
			"size_mb":          float64(candidate.SizeBytes) / (1024 * 1024),
			"warm_duration_ms": warmDurationMs,
		}).Info("Evicted synced asset from local storage")
	}

	return res
}

// dropPressuredDVRSegments asks Foghorn for the authoritative list of
// safe-to-evict segments for an active DVR and deletes the matching local
// files. Used during storage-pressure passes so the choice respects the
// effective live window even if the local uploaded cache has drifted. It stops once evicted bytes reach
// targetBytes (0 = no budget). Returns the number of segments deleted and their total bytes.
func (sm *StorageManager) dropPressuredDVRSegments(ctx context.Context, dvrHash string, targetBytes uint64) (segments int, freedBytes uint64) {
	dm := control.GetDVRManager()
	if dm == nil {
		return 0, 0
	}
	const batchSize int32 = 500
	const maxBatches = 10
	for batch := 0; batch < maxBatches; batch++ {
		// Stop the moment this DVR's evicted bytes satisfy the remaining pressure target — do not keep
		// deleting further batches (up to 500 segments each) the target no longer needs. targetBytes==0
		// means "no byte budget" (non-pressure callers), so run to completion.
		if targetBytes > 0 && freedBytes >= targetBytes {
			break
		}
		askCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		resp, err := control.RequestEvictableSegments(askCtx, dvrHash, batchSize)
		cancel()
		if err != nil || resp == nil {
			if err != nil {
				sm.logger.WithError(err).WithField("dvr_hash", dvrHash).Warn("Failed to query evictable segments")
			}
			break
		}
		if len(resp.GetSegmentNames()) == 0 {
			break
		}
		evicted, evictedBytes := dm.EvictUploadedSegments(dvrHash, resp.GetSegmentNames(), "disk_pressure")
		segments += evicted
		freedBytes += evictedBytes
		if evicted == 0 || len(resp.GetSegmentNames()) < int(batchSize) {
			break
		}
	}
	return segments, freedBytes
}

// getFreezeCandidates returns assets that are candidates for freezing
func (sm *StorageManager) getFreezeCandidates(dir string, assetType AssetType) ([]FreezeCandidate, error) {
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil, nil
	}

	var candidates []FreezeCandidate
	minAge := time.Now().Add(-time.Duration(sm.minRetentionHours) * time.Hour)

	if assetType == AssetTypeClip {
		// Walk clips directory
		err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil //nolint:nilerr // skip errors, continue walking
			}
			if !sm.isClipFile(path) {
				return nil
			}

			clipHash := sm.extractHashFromPath(path)
			if clipHash == "" || info.ModTime().After(minAge) {
				return nil
			}

			// Skip files currently leased by an active Mist source or viewer.
			if tracker := leases.GlobalTracker(); tracker != nil && tracker.IsPathLeased(path) {
				return nil
			}

			lastAccessed := info.ModTime()
			accessCount := 0
			if heat := leases.GlobalHeat(); heat != nil {
				if h, ok := heat.Lookup(path); ok {
					lastAccessed = h.LastAccessed
					accessCount = int(h.AccessCount)
				}
			}

			candidate := FreezeCandidate{
				AssetType:    AssetTypeClip,
				AssetHash:    clipHash,
				FilePath:     path,
				SizeBytes:    uint64(info.Size()),
				CreatedAt:    info.ModTime(),
				LastAccessed: lastAccessed,
				AccessCount:  accessCount,
			}
			candidate.Priority = sm.calculateFreezePriority(candidate)
			candidates = append(candidates, candidate)
			return nil
		})
		if err != nil {
			return nil, err
		}
	} else if assetType == AssetTypeVOD {
		// VOD files are stored as vod/{assetHash}.{format}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, nil //nolint:nilerr // directory missing = no candidates
		}

		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}

			filename := entry.Name()
			ext := filepath.Ext(filename)
			if ext == "" {
				continue
			}

			// Same identity rule as scanVODDirectory: only <hex hash>.<ext> is an
			// artifact. A sidecar <hash>.<ext>.dtsh/.gop/.partial would otherwise
			// become a candidate named "<hash>.<ext>" that Foghorn never catalogs.
			vodHash := strings.TrimSuffix(filename, ext)
			if len(vodHash) < 18 || !isHex(vodHash) {
				continue
			}

			info, err := entry.Info()
			if err != nil || info.ModTime().After(minAge) {
				continue
			}

			fullPath := filepath.Join(dir, filename)
			if tracker := leases.GlobalTracker(); tracker != nil && tracker.IsPathLeased(fullPath) {
				continue
			}

			lastAccessed := info.ModTime()
			accessCount := 0
			if heat := leases.GlobalHeat(); heat != nil {
				if h, ok := heat.Lookup(fullPath); ok {
					lastAccessed = h.LastAccessed
					accessCount = int(h.AccessCount)
				}
			}

			candidate := FreezeCandidate{
				AssetType:    AssetTypeVOD,
				AssetHash:    vodHash,
				FilePath:     fullPath,
				SizeBytes:    uint64(info.Size()),
				CreatedAt:    info.ModTime(),
				LastAccessed: lastAccessed,
				AccessCount:  accessCount,
			}
			candidate.Priority = sm.calculateFreezePriority(candidate)
			candidates = append(candidates, candidate)
		}
	}

	return candidates, nil
}

// HandleFreezeRequest processes a proactive freeze command from Foghorn.
// For clip/vod, Foghorn already generated presigned URLs so we upload directly.
func (sm *StorageManager) HandleFreezeRequest(req *ipcpb.FreezeRequest) {
	ctx := context.Background()

	if req.AssetType == "dvr" {
		errMsg := "whole-DVR freeze is unsupported; use ledger segment eviction"
		sm.logger.WithField("asset_hash", req.AssetHash).Warn(errMsg)
		if err := sm.sendSyncComplete(req.RequestId, req.AssetHash, "failed", 0, errMsg, false, false, nil); err != nil {
			sm.logger.WithError(err).WithField("asset_hash", req.AssetHash).Warn("Failed to report rejected DVR freeze")
		}
		return
	}

	info, err := os.Stat(req.LocalPath)
	if err != nil && errors.Is(err, fs.ErrNotExist) && nodeArtifactDeletions.deletedRecently(req.AssetHash) {
		sm.endFreezeOfDeletedArtifact(req.RequestId, FreezeCandidate{AssetType: AssetType(req.AssetType), AssetHash: req.AssetHash, FilePath: req.LocalPath}, false)
		return
	}
	if err != nil {
		sm.logger.WithError(err).WithField("path", req.LocalPath).Error("Freeze request: local path not found")
		// ENOENT here is the same terminal lost_local condition as inside the
		// upload path: caller asked us to freeze a file that's gone.
		_ = sm.sendSyncComplete(req.RequestId, req.AssetHash, "failed", 0, "local file not found: "+err.Error(), false, errors.Is(err, fs.ErrNotExist), nil) //nolint:errcheck // best-effort report; reconnect retries on stream loss
		return
	}

	var sizeBytes uint64
	if info.IsDir() {
		sizeBytes = sm.calculateDirSize(req.LocalPath)
	} else {
		sizeBytes = uint64(info.Size())
	}

	asset := FreezeCandidate{
		AssetType: AssetType(req.AssetType),
		AssetHash: req.AssetHash,
		FilePath:  req.LocalPath,
		StreamID:  req.InternalName,
		SizeBytes: sizeBytes,
	}

	permResp := &ipcpb.FreezePermissionResponse{
		RequestId:           req.RequestId,
		AssetHash:           req.AssetHash,
		Approved:            true,
		PresignedDtshPutUrl: req.GetPresignedDtshPutUrl(),
		UrlExpirySeconds:    req.UrlExpirySeconds,
		Multipart:           req.GetMultipart(),
	}

	if err := sm.uploadAsset(ctx, asset, permResp); err != nil {
		sm.logger.WithError(err).WithField("asset_hash", req.AssetHash).Error("Proactive freeze failed")
	}
}

// freezeAsset handles Helmsman-initiated freezes: collects filenames, requests
// permission from Foghorn, handles remote-artifact eviction, then delegates
// the actual upload to uploadAsset.
func (sm *StorageManager) freezeAsset(ctx context.Context, asset FreezeCandidate) error {
	if asset.AssetType == AssetTypeDVR {
		return fmt.Errorf("whole-DVR freeze is unsupported; DVR cleanup is ledger segment eviction only")
	}

	// Mark as freezing
	sm.freezeTracker.mu.Lock()
	sm.freezeTracker.inFlight[asset.AssetHash] = true
	sm.freezeTracker.mu.Unlock()

	defer func() {
		sm.freezeTracker.mu.Lock()
		delete(sm.freezeTracker.inFlight, asset.AssetHash)
		sm.freezeTracker.mu.Unlock()
	}()

	// Request permission and presigned URL from Foghorn. The server derives the canonical object key from
	// its own catalog (not a node-supplied path or filename list), so only the asset identity + size are sent.
	permResp, err := sm.requestFreezePermission(ctx, string(asset.AssetType), asset.AssetHash, asset.SizeBytes)
	if err != nil {
		return fmt.Errorf("failed to get freeze permission: %w", err)
	}

	if !permResp.Approved {
		reason := permResp.Reason
		if reason == "" {
			reason = "unknown"
		}
		return fmt.Errorf("freeze not approved: %s", reason)
	}

	// Remote artifact: the origin/storage cluster's S3 holds the authoritative
	// copy, so there is nothing to upload. FreezePermission only mints upload
	// permission — it is not an eviction authority. The local warm copy is a
	// cache; dropping it is owned solely by the pressure-cleanup pass, which is
	// gated on CanDelete (it returns remote_synced for exactly this case). Doing
	// nothing here keeps eviction in one authority and avoids the freeze path
	// racing cleanup on the same file.
	if permResp.GetSkipUpload() {
		sm.logger.WithFields(logging.Fields{
			"asset_hash": asset.AssetHash,
			"asset_type": asset.AssetType,
		}).Debug("Remote artifact skip_upload — nothing to freeze; eviction deferred to CanDelete-gated cleanup")
		return nil
	}

	return sm.uploadAsset(ctx, asset, permResp)
}

// uploadAsset performs the actual S3 upload using presigned URLs from the
// permission response and reports completion/failure back to Foghorn.
// Shared by both Helmsman-initiated (freezeAsset) and Foghorn-initiated (HandleFreezeRequest) paths.
func (sm *StorageManager) uploadAsset(ctx context.Context, asset FreezeCandidate, permResp *ipcpb.FreezePermissionResponse) error {
	if asset.AssetType == AssetTypeDVR {
		return fmt.Errorf("whole-DVR upload is unsupported; DVR archive playlists are generated by Foghorn chapters")
	}

	// Track in-flight (idempotent if already tracked by freezeAsset)
	sm.freezeTracker.mu.Lock()
	sm.freezeTracker.inFlight[asset.AssetHash] = true
	sm.freezeTracker.mu.Unlock()

	defer func() {
		sm.freezeTracker.mu.Lock()
		delete(sm.freezeTracker.inFlight, asset.AssetHash)
		sm.freezeTracker.mu.Unlock()
	}()

	// The completion must carry the SERVER-MINTED attempt id (interactive freeze-permission path); Foghorn
	// matches it against the persisted attempt. Foghorn-initiated FreezeRequest pushes carry no attempt id,
	// so fall back to the request id Foghorn assigned on that path.
	requestID := permResp.GetAttemptId()
	if requestID == "" {
		requestID = permResp.RequestId
	}

	ctx, releaseUpload := nodeArtifactDeletions.trackWork(ctx, asset.AssetHash)
	defer releaseUpload()
	if errors.Is(context.Cause(ctx), errArtifactDeletedOnNode) {
		sm.endFreezeOfDeletedArtifact(requestID, asset, false)
		return nil
	}

	_ = sm.sendStorageLifecycle(&ipcpb.StorageLifecycleData{ //nolint:errcheck // best-effort report
		Action:    ipcpb.StorageLifecycleData_ACTION_SYNC_STARTED,
		AssetType: string(asset.AssetType),
		AssetHash: asset.AssetHash,
		SizeBytes: asset.SizeBytes,
	})

	startTime := time.Now()
	var uploadErr error
	dtshIncluded := false
	var indexVersion *int64

	if asset.AssetType == AssetTypeClip || asset.AssetType == AssetTypeVOD {
		// clip/VOD is one media object to the server-minted part URLs, plus its .dtsh index to the index
		// staging PUT of the same attempt. Foghorn publishes both in one completion, so the artifact is never
		// synced, and advertised to other edges and cells, before its index is. The index goes first: it is
		// small, and a failed index upload fails the attempt before the media is sent. Without a local index
		// (generation failed) the media syncs alone and the incremental index sync follows.
		multipart := permResp.GetMultipart()
		if multipart == nil {
			const reason = "freeze carries no multipart upload"
			_ = sm.sendSyncComplete(requestID, asset.AssetHash, "failed", 0, reason, false, false, nil) //nolint:errcheck // best-effort report
			return fmt.Errorf("%s for %s", reason, asset.AssetType)
		}
		if dtshURL := permResp.GetPresignedDtshPutUrl(); dtshURL != "" {
			if dtshPath, prepErr := sm.ensureLocalDtsh(string(asset.AssetType), asset.AssetHash, asset.FilePath); prepErr != nil {
				sm.logger.WithError(prepErr).WithField("asset_hash", asset.AssetHash).Warn("No .dtsh index to sync with the media; the incremental index sync will follow")
			} else {
				// Read before the upload: an index replaced meanwhile is then reported as older, and replaced again.
				indexVersion = localIndexVersion(dtshPath)
				if err := sm.presignedClient.UploadFileToPresignedURL(storage.WithUploadKind(ctx, storage.UploadKindIndex), dtshURL, dtshPath, nil); err == nil {
					dtshIncluded = true
				} else {
					// Not wrapped: a vanished index is not a lost media source, which fs.ErrNotExist would report.
					uploadErr = errors.New("upload .dtsh index: " + err.Error())
				}
			}
		}
		if uploadErr == nil {
			reportProgress := func(uploaded int64) {
				percent := uint32((uploaded * 100) / int64(asset.SizeBytes))
				_ = sm.sendFreezeProgress(requestID, asset.AssetHash, percent, uint64(uploaded)) //nolint:errcheck // best-effort progress report
			}
			uploadErr = sm.presignedClient.UploadFileParts(storage.WithUploadKind(ctx, storage.UploadKind(asset.AssetType)), multipart.GetPartUrls(), asset.FilePath, multipart.GetSizeBytes(), multipart.GetPartSizeBytes(), reportProgress)
		}
	} else {
		return fmt.Errorf("unsupported asset type for freeze: %s", asset.AssetType)
	}

	duration := time.Since(startTime)
	freezeUploadSeconds.WithLabelValues(string(asset.AssetType)).Observe(duration.Seconds())

	if uploadErr != nil && (errors.Is(context.Cause(ctx), errArtifactDeletedOnNode) ||
		(errors.Is(uploadErr, fs.ErrNotExist) && nodeArtifactDeletions.deletedRecently(asset.AssetHash))) {
		sm.endFreezeOfDeletedArtifact(requestID, asset, dtshIncluded)
		return nil
	}
	if uploadErr != nil {
		freezeUploads.WithLabelValues(string(asset.AssetType), "failed").Inc()
		durationMs := duration.Milliseconds()
		errStr := uploadErr.Error()
		// Distinguish "local source file is gone" (terminal: no S3 copy, no
		// local copy, retries cannot recover) from a transient sync failure.
		// SyncComplete carries the authoritative lost-local transition. This
		// lifecycle sample is best-effort operational telemetry for Decklog.
		action := ipcpb.StorageLifecycleData_ACTION_SYNC_FAILED
		localMissing := errors.Is(uploadErr, fs.ErrNotExist)
		if localMissing {
			action = ipcpb.StorageLifecycleData_ACTION_LOCAL_MISSING
		}
		localPath := asset.FilePath
		_ = sm.sendStorageLifecycle(&ipcpb.StorageLifecycleData{ //nolint:errcheck // best-effort report
			Action:     action,
			AssetType:  string(asset.AssetType),
			AssetHash:  asset.AssetHash,
			LocalPath:  &localPath,
			Error:      &errStr,
			DurationMs: &durationMs,
		})
		_ = sm.sendSyncComplete(requestID, asset.AssetHash, "failed", 0, uploadErr.Error(), false, localMissing, nil) //nolint:errcheck // best-effort report
		return fmt.Errorf("failed to upload to S3: %w", uploadErr)
	}

	actualSizeBytes := asset.SizeBytes
	switch asset.AssetType {
	case AssetTypeClip, AssetTypeVOD:
		if info, err := os.Stat(asset.FilePath); err == nil {
			actualSizeBytes = uint64(info.Size())
		}
	}

	durationMs := duration.Milliseconds()
	_ = sm.sendStorageLifecycle(&ipcpb.StorageLifecycleData{ //nolint:errcheck // best-effort report
		Action:       ipcpb.StorageLifecycleData_ACTION_SYNCED,
		AssetType:    string(asset.AssetType),
		AssetHash:    asset.AssetHash,
		SizeBytes:    actualSizeBytes,
		DurationMs:   &durationMs,
		DtshIncluded: &dtshIncluded,
	})

	_ = sm.sendSyncComplete(requestID, asset.AssetHash, "success", actualSizeBytes, "", dtshIncluded, false, indexVersion) //nolint:errcheck // best-effort report

	freezeUploads.WithLabelValues(string(asset.AssetType), "success").Inc()
	freezeUploadBytes.WithLabelValues(string(asset.AssetType)).Add(float64(actualSizeBytes))

	sm.logger.WithFields(logging.Fields{
		"asset_hash": asset.AssetHash,
		"asset_type": asset.AssetType,
		"size_mb":    float64(asset.SizeBytes) / (1024 * 1024),
		"duration":   duration,
	}).Info("Asset synced to S3 (local copy retained)")

	return nil
}

// endFreezeOfDeletedArtifact ends a freeze whose artifact a delete command removed from this node: nothing more is
// uploaded, and Foghorn gets a plain failure naming the deletion. It is not a lost copy (Foghorn ordered the
// removal), so no local-missing transition or lifecycle sample is sent.
func (sm *StorageManager) endFreezeOfDeletedArtifact(requestID string, asset FreezeCandidate, dtshIncluded bool) {
	const reason = "artifact deleted on this node; freeze upload stopped"
	freezeUploads.WithLabelValues(string(asset.AssetType), "artifact_deleted").Inc()
	sm.logger.WithFields(logging.Fields{
		"asset_hash": asset.AssetHash,
		"asset_type": asset.AssetType,
		"request_id": requestID,
		"path":       asset.FilePath,
	}).Info("Freeze ended: the artifact was deleted on this node")
	_ = sm.sendSyncComplete(requestID, asset.AssetHash, "failed", 0, reason, dtshIncluded, false, nil) //nolint:errcheck // best-effort report; reconnect retries on stream loss
}

// relayCacheRoots are the storage subdirectories the read-through relay
// writes per-asset caches into (canonical file, .blocks/ dir, .dtsh/.gop
// sidecars). Every one of them must be covered by pressure reclaim, or its
// caches grow without bound.
var relayCacheRoots = []string{"vod", "clips", "upload"}

// evictOrphanSidecars removes .dtsh/.gop sidecars whose media is no longer on
// this node: no canonical file, no .partial fill and no .blocks cache. The
// relay caches a sidecar next to cold media, and evicting that media's .blocks
// dir leaves the sidecar behind; it indexes bytes this node no longer holds, so
// the relay refetches or Mist regenerates it on the next read. Sidecars younger
// than the retention floor are kept because the relay fetches the .dtsh before
// the first media block lands. Returns the bytes freed.
func (sm *StorageManager) evictOrphanSidecars() uint64 {
	minAge := time.Now().Add(-time.Duration(sm.minRetentionHours) * time.Hour)
	tracker := leases.GlobalTracker()
	var freed uint64
	for _, sub := range relayCacheRoots {
		root := filepath.Join(sm.basePath, sub)
		_ = filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error { //nolint:errcheck // missing/unreadable dirs just mean no candidates
			if walkErr != nil || info == nil {
				return nil //nolint:nilerr // skip unreadable nodes, continue walking siblings
			}
			if info.IsDir() {
				if strings.HasSuffix(path, ".blocks") {
					return filepath.SkipDir
				}
				return nil
			}
			mediaPath, ok := sidecarMediaPath(path)
			if !ok || info.ModTime().After(minAge) {
				return nil
			}
			for _, p := range []string{mediaPath, mediaPath + ".partial", mediaPath + ".blocks"} {
				if _, err := os.Stat(p); err == nil {
					return nil
				}
			}
			if tracker != nil && (tracker.IsPathLeased(path) || tracker.IsPathLeased(mediaPath)) {
				return nil
			}
			if err := leases.DeleteFileIfUnleased(path); err != nil {
				if errors.Is(err, leases.ErrLeaseHeld) {
					return nil
				}
				sm.logger.WithError(err).WithField("path", path).Warn("Failed to remove orphan media sidecar")
				return nil
			}
			freed += uint64(info.Size())
			sm.logger.WithFields(logging.Fields{
				"path":  path,
				"bytes": info.Size(),
			}).Info("Removed orphan media sidecar under pressure")
			return nil
		})
	}
	if freed > 0 {
		localEvictionBytes.Add(float64(freed))
	}
	return freed
}

// sidecarMediaPath returns the media file a .dtsh/.gop sidecar indexes.
func sidecarMediaPath(path string) (string, bool) {
	for _, suffix := range []string{".dtsh", ".gop"} {
		if strings.HasSuffix(path, suffix) {
			return strings.TrimSuffix(path, suffix), true
		}
	}
	return "", false
}

// evictBlockCaches walks the relay cache roots for *.blocks/ directories and
// RemoveAll's them in oldest-mtime-first order until bytesTarget is met
// or the supply is exhausted. Returns the actual byte count freed.
// Leased paths are skipped. Used by fallbackCleanupWithTarget as the
// priority-zero eviction set before walking warm files through the
// freeze candidate flow.
func (sm *StorageManager) evictBlockCaches(bytesTarget uint64) uint64 {
	type blockDirCandidate struct {
		path    string
		bytes   uint64
		modTime time.Time
	}
	var candidates []blockDirCandidate
	for _, sub := range relayCacheRoots {
		root := filepath.Join(sm.basePath, sub)
		_ = filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error { //nolint:errcheck // missing/unreadable dirs just mean no candidates
			if walkErr != nil || info == nil {
				return nil //nolint:nilerr // skip unreadable nodes, continue walking siblings
			}
			if !info.IsDir() || !strings.HasSuffix(path, ".blocks") {
				if info.IsDir() && path != root {
					return nil
				}
				return nil
			}
			if tracker := leases.GlobalTracker(); tracker != nil && tracker.IsPathLeased(path) {
				return filepath.SkipDir
			}
			var dirBytes uint64
			_ = filepath.Walk(path, func(_ string, fi os.FileInfo, innerErr error) error { //nolint:errcheck // size defaults to 0 on walk failure
				if innerErr == nil && fi != nil && !fi.IsDir() {
					dirBytes += uint64(fi.Size())
				}
				return nil
			})
			// Use HeatTracker.LastAccessed when the .blocks dir has been
			// read warm — repeated playback should keep block caches
			// off the eviction list ahead of cold caches with newer
			// mtime but no actual viewer interest.
			lastAccessed := info.ModTime()
			if heat := leases.GlobalHeat(); heat != nil {
				if h, ok := heat.Lookup(path); ok && h.LastAccessed.After(lastAccessed) {
					lastAccessed = h.LastAccessed
				}
			}
			candidates = append(candidates, blockDirCandidate{path: path, bytes: dirBytes, modTime: lastAccessed})
			return filepath.SkipDir
		})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if retiredI, retiredJ := relay.IsRetiredBlockCache(candidates[i].path), relay.IsRetiredBlockCache(candidates[j].path); retiredI != retiredJ {
			return retiredI
		}
		return candidates[i].modTime.Before(candidates[j].modTime)
	})

	localEvictionPasses.Inc()
	var freed uint64
	for _, c := range candidates {
		if freed >= bytesTarget {
			break
		}
		// A retired cache has no readers; any other one can have been leased since the walk above.
		remove := leases.DeleteBlockCacheIfUnleased
		if relay.IsRetiredBlockCache(c.path) {
			remove = os.RemoveAll
		}
		if err := remove(c.path); err != nil {
			if errors.Is(err, leases.ErrLeaseHeld) {
				continue
			}
			sm.logger.WithError(err).WithField("path", c.path).Warn("Failed to evict relay block cache dir")
			continue
		}
		freed += c.bytes
		localEvictionBytes.Add(float64(c.bytes))
		sm.logger.WithFields(logging.Fields{
			"path":  c.path,
			"bytes": c.bytes,
		}).Info("Evicted relay block cache under pressure")
	}
	return freed
}

// parseHLSManifest parses an HLS manifest to extract segment names and durations.
// This is used during freeze to preserve the original manifest metadata
// instead of regenerating with hardcoded values.
func parseHLSManifest(content string) (*ParsedManifest, error) {
	result := &ParsedManifest{
		TargetDuration: 6, // default fallback
	}

	lines := strings.Split(content, "\n")
	var pendingDuration float64

	for _, line := range lines {
		line = strings.TrimSpace(line)

		if val, ok := strings.CutPrefix(line, "#EXT-X-TARGETDURATION:"); ok {
			if d, err := strconv.Atoi(strings.TrimSpace(val)); err == nil {
				result.TargetDuration = d
			}
		} else if val, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			// Parse duration from "#EXTINF:6.000," or "#EXTINF:6,"
			val = strings.Split(val, ",")[0] // Remove trailing comma and title
			if d, err := strconv.ParseFloat(strings.TrimSpace(val), 64); err == nil {
				pendingDuration = d
			}
		} else if !strings.HasPrefix(line, "#") && line != "" && pendingDuration > 0 {
			// This is a segment filename
			segName := filepath.Base(line) // Handle "segments/foo.ts" paths
			// Strip query params if present (e.g., "foo.ts?someParam=value" -> "foo.ts")
			if idx := strings.Index(segName, "?"); idx > 0 {
				segName = segName[:idx]
			}
			result.Segments = append(result.Segments, ParsedSegment{
				Name:     segName,
				Duration: pendingDuration,
			})
			pendingDuration = 0
		}
	}

	return result, nil
}

// mediaSpace measures the whole media root. A logical capacity counts every
// byte under basePath, so pressure checks and write admission measure the
// root, never the subdirectory a write lands in.
func (sm *StorageManager) mediaSpace() (*storage.DiskSpace, error) {
	if sm.statDiskSpace != nil {
		return storage.EffectiveDiskSpaceWith(sm.statDiskSpace, sm.basePath, sm.capacity)
	}
	return storage.EffectiveDiskSpace(sm.basePath, sm.capacity)
}

func (sm *StorageManager) getStorageUsage() (float64, uint64, uint64, error) {
	space, err := sm.mediaSpace()
	if err != nil {
		return 0, 0, 0, err
	}
	totalBytes := space.TotalBytes
	usedBytes := totalBytes - min(space.AvailableBytes, totalBytes)
	return space.UsageFraction(), usedBytes, totalBytes, nil
}

// diskNeedsUploads reports whether the disk is full enough that local copies must reach object storage soon.
func (sm *StorageManager) diskNeedsUploads() bool {
	usage, _, _, err := sm.getStorageUsage()
	return err == nil && usage >= sm.freezeThreshold
}

func (sm *StorageManager) calculateDirSize(path string) uint64 {
	var size uint64
	_ = filepath.Walk(path, func(_ string, info os.FileInfo, _ error) error { //nolint:errcheck // size defaults to 0 on walk failure
		if info != nil && !info.IsDir() {
			size += uint64(info.Size())
		}
		return nil
	})
	return size
}

func (sm *StorageManager) isClipFile(path string) bool {
	return IsVideoFile(filepath.Ext(path))
}

func (sm *StorageManager) extractHashFromPath(path string) string {
	filename := filepath.Base(path)
	ext := filepath.Ext(filename)
	name := filename[:len(filename)-len(ext)]
	if len(name) >= 18 {
		return name
	}
	return ""
}

func (sm *StorageManager) calculateFreezePriority(asset FreezeCandidate) float64 {
	return storageEvictionPriority(time.Now(), asset.CreatedAt, asset.LastAccessed, asset.SizeBytes, asset.AccessCount)
}

// fallbackCleanup performs deletion-based cleanup when S3 is not configured
// In dual-storage mode, it asks Foghorn before deleting to ensure asset is synced
func (sm *StorageManager) fallbackCleanup(usedBytes, totalBytes uint64) error {
	if !leases.IsDestructiveCleanupAllowed() {
		sm.logger.Debug("fallbackCleanup skipped: destructive cleanup paused")
		return nil
	}
	targetBytes := uint64(float64(totalBytes) * sm.targetThreshold)
	if usedBytes <= targetBytes {
		return nil
	}
	bytesToFree := usedBytes - targetBytes
	return sm.fallbackCleanupWithTarget(context.Background(), bytesToFree)
}

// fallbackCleanupWithTarget is the emergency/admission entry into the shared
// ordered reclaim engine (reclaimToTarget) with an explicit byte target. Used
// by the disk-write admission path (ensureRoomForDiskWrite /
// kickoffBackgroundCleanup) which knows exactly how much room it needs and does
// not want to aggressively trim back to targetThreshold, and by fallbackCleanup
// above the delete threshold. Unlike the normal-pressure path, this entry
// hard-gates the WHOLE pass on the boot pause: admission callers fail fast and
// pick a different node rather than partially reclaim during boot.
func (sm *StorageManager) fallbackCleanupWithTarget(ctx context.Context, bytesToFree uint64) error {
	if !leases.IsDestructiveCleanupAllowed() {
		sm.logger.Debug("fallbackCleanupWithTarget skipped: destructive cleanup paused")
		return nil
	}
	if bytesToFree == 0 {
		return nil
	}

	res := sm.reclaimToTarget(ctx, bytesToFree)

	if res.uncatalogedCount > 0 {
		sm.logger.WithFields(logging.Fields{
			"candidate_count": res.uncatalogedCount,
			"sample_hashes":   res.uncatalogedSamples,
		}).Warn("Skipped cleanup candidates that are not cataloged")
	}
	if res.syncTriggered > 0 {
		sm.logger.WithField("sync_triggered", res.syncTriggered).Info("Triggered sync for unsynced assets during cleanup")
	}

	return nil
}

// GetStorageManager returns the global storage manager instance
func GetStorageManager() *StorageManager {
	return storageManager
}

// ColdStorageAvailable returns true if cold storage operations are possible
// This checks if Foghorn connection is available (which provides presigned URLs)
func (sm *StorageManager) ColdStorageAvailable() bool {
	return control.IsConnected()
}

// ensureLocalDtsh returns the path of a valid .dtsh index next to a clip or
// VOD's media file. A clip's index is written before the clip is published, so
// it is only validated. A VOD's index may not exist yet (a DVR chapter's
// generation runs after the chapter is registered) or may be corrupt; the
// asset is then booted in Mist, which writes it. A storage-relative VOD path
// (vod/<hash>.<ext>, from a catch-up request without a warm artifact report)
// resolves against the storage root Mist writes to.
func (sm *StorageManager) ensureLocalDtsh(assetType, assetHash, mediaPath string) (string, error) {
	if assetType == "clip" {
		dtshPath := mediaPath + ".dtsh"
		if err := dtsh.ValidateFile(dtshPath); err != nil {
			return "", fmt.Errorf(".dtsh file not valid at %s: %w", dtshPath, err)
		}
		if dtsh.OlderThanMedia(dtshPath, mediaPath) {
			return "", fmt.Errorf(".dtsh file at %s is older than its clip", dtshPath)
		}
		return dtshPath, nil
	}
	if !filepath.IsAbs(mediaPath) {
		mediaPath = filepath.Join(config.GetStoragePath(), mediaPath)
	}
	dtshPath := mediaPath + ".dtsh"
	err := dtsh.ValidateFile(dtshPath)
	if err == nil && dtsh.OlderThanMedia(dtshPath, mediaPath) {
		err = errors.New("older than its media")
	}
	if err != nil {
		reason := "missing"
		if !os.IsNotExist(err) {
			reason = "invalid"
			sm.logger.WithError(err).WithField("dtsh_path", dtshPath).Warn("Removing a VOD .dtsh that does not index its media before on-demand regeneration")
			if removeErr := os.Remove(dtshPath); removeErr != nil && !os.IsNotExist(removeErr) {
				return "", fmt.Errorf("remove invalid .dtsh at %s: %w", dtshPath, removeErr)
			}
		}
		vodStreamName := "vod+" + assetHash
		if genErr := GenerateDTSHForPath(appconfig.MistServerURL(), vodStreamName, dtshPath, sm.logger.WithField("asset_hash", assetHash)); genErr != nil {
			return "", fmt.Errorf("dtsh %s and on-demand generation failed: %w", reason, genErr)
		}
	}
	if err := dtsh.ValidateFile(dtshPath); err != nil {
		return "", fmt.Errorf(".dtsh file not valid at %s: %w", dtshPath, err)
	}
	return dtshPath, nil
}

// SyncDtshOnly handles incremental .dtsh file sync requests from Foghorn.
// This is called when .dtsh appeared after the main asset was already synced to S3.
func (sm *StorageManager) SyncDtshOnly(ctx context.Context, req *ipcpb.DtshSyncRequest) error {
	if sm.presignedClient == nil {
		return fmt.Errorf("presigned client not configured")
	}

	assetType := req.GetAssetType()
	assetHash := req.GetAssetHash()
	localPath := req.GetLocalPath()
	requestID := req.GetRequestId()

	sm.logger.WithFields(logging.Fields{
		"request_id": requestID,
		"asset_type": assetType,
		"asset_hash": assetHash,
		"local_path": localPath,
	}).Info("Processing incremental .dtsh sync request")

	var uploadErr error
	dtshUploaded := false

	if assetType != "clip" && assetType != "vod" {
		// Only clip and vod have a single canonical .dtsh index that Foghorn stages and promotes. Whole-DVR
		// .dtsh sync was retired (a DVR is reclaimed segment-wise; its chapters are frozen as their own VOD
		// artifacts) and Foghorn's TriggerDtshSync rejects asset_type="dvr" before any request is sent, so
		// this is unreachable in practice — reject rather than silently report a no-op success.
		return fmt.Errorf("unsupported asset_type %q for incremental .dtsh sync", assetType)
	}
	presignedURL := req.GetPresignedPutUrl()
	if presignedURL == "" {
		return fmt.Errorf("no presigned URL provided for %s .dtsh", assetType)
	}
	mediaPath := localPath
	if assetType == "vod" && !filepath.IsAbs(mediaPath) {
		mediaPath = filepath.Join(config.GetStoragePath(), mediaPath)
	}
	if reason := indexedMediaMismatch(mediaPath, req.GetMediaObjectKey(), req.GetMediaSizeBytes()); reason != "" {
		// Its index would describe other bytes than the stored media Foghorn
		// asked for; Foghorn records the failed attempt and asks again later.
		mismatch := fmt.Errorf("not uploading the %s index: %s", assetType, reason)
		_ = sm.sendSyncComplete(requestID, assetHash, "failed", 0, mismatch.Error(), false, false, nil) //nolint:errcheck // best-effort report
		return mismatch
	}
	dtshPath, err := sm.ensureLocalDtsh(assetType, assetHash, localPath)
	if err != nil {
		return err
	}
	// Read before the upload: an index replaced meanwhile is then reported as older, and replaced again.
	indexVersion := localIndexVersion(dtshPath)
	if err := sm.presignedClient.UploadFileToPresignedURL(storage.WithUploadKind(ctx, storage.UploadKindIndex), presignedURL, dtshPath, nil); err != nil {
		uploadErr = fmt.Errorf("failed to upload %s .dtsh: %w", assetType, err)
	} else {
		dtshUploaded = true
		sm.logger.WithFields(logging.Fields{
			"asset_hash": assetHash,
			"dtsh_path":  dtshPath,
		}).Infof("Uploaded %s .dtsh file", assetType)
	}

	if uploadErr != nil {
		// .dtsh sync — if the source file is gone, surface as local_missing.
		_ = sm.sendSyncComplete(requestID, assetHash, "failed", 0, uploadErr.Error(), false, errors.Is(uploadErr, fs.ErrNotExist), nil) //nolint:errcheck // best-effort report
		return uploadErr
	}

	// Send success notification with dtsh_included=true
	_ = sm.sendSyncComplete(requestID, assetHash, "success", 0, "", dtshUploaded, false, indexVersion) //nolint:errcheck // best-effort report

	sm.logger.WithFields(logging.Fields{
		"request_id": requestID,
		"asset_hash": assetHash,
		"asset_type": assetType,
	}).Info("Incremental .dtsh sync completed")

	return nil
}
