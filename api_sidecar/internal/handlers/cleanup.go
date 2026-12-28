package handlers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	sidecarcfg "frameworks/api_sidecar/internal/config"
	"frameworks/api_sidecar/internal/control"
	"frameworks/api_sidecar/internal/leases"
	"frameworks/api_sidecar/internal/relay"
	"frameworks/api_sidecar/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// ClipCleanupInfo holds information about an artifact candidate for cleanup
type ClipCleanupInfo struct {
	ClipHash     string
	FilePath     string
	SizeBytes    uint64
	CreatedAt    time.Time
	AccessCount  int
	LastAccessed time.Time
	Priority     float64 // Lower = higher priority for deletion
	AssetType    string  // "clip", "dvr", or "vod"
}

// CleanupMonitor manages storage cleanup operations
type CleanupMonitor struct {
	logger   logging.Logger
	basePath string
	running  bool
	stopCh   chan bool

	// Thresholds (configurable)
	cleanupThreshold  float64       // Start cleanup when storage > this % (default: 90%)
	targetThreshold   float64       // Clean until storage < this % (default: 80%)
	minRetentionHours int           // Never delete clips younger than this (default: 1 hour)
	checkInterval     time.Duration // How often to check storage (default: 5 minutes)
}

var (
	cleanupMonitor *CleanupMonitor
	cleanupLogger  logging.Logger
	errCleanupSkip = errors.New("cleanup skipped (not safe to evict)")
)

// InitCleanupMonitor initializes the cleanup monitor
func InitCleanupMonitor(logger logging.Logger, basePath string) {
	if cleanupMonitor != nil {
		return // Already initialized
	}

	cleanupLogger = logger

	cleanupMonitor = &CleanupMonitor{
		logger:            cleanupLogger,
		basePath:          basePath,
		running:           false,
		stopCh:            make(chan bool, 1),
		cleanupThreshold:  0.90, // 90%
		targetThreshold:   0.80, // 80%
		minRetentionHours: 1,    // 1 hour minimum
		checkInterval:     5 * time.Minute,
	}

	// Start monitoring in background
	go cleanupMonitor.start()

	cleanupLogger.WithFields(logging.Fields{
		"base_path":         basePath,
		"cleanup_threshold": cleanupMonitor.cleanupThreshold,
		"target_threshold":  cleanupMonitor.targetThreshold,
		"min_retention":     cleanupMonitor.minRetentionHours,
		"check_interval":    cleanupMonitor.checkInterval,
	}).Info("Cleanup monitor initialized")
}

// StopCleanupMonitor stops the cleanup monitor
func StopCleanupMonitor() {
	if cleanupMonitor != nil && cleanupMonitor.running {
		cleanupMonitor.stopCh <- true
		cleanupLogger.Info("Cleanup monitor stopped")
	}
}

// start begins the cleanup monitoring loop
func (cm *CleanupMonitor) start() {
	cm.running = true
	ticker := time.NewTicker(cm.checkInterval)
	defer ticker.Stop()

	cm.logger.Info("Cleanup monitor started")
	cm.removeRetiredDVRs()

	for {
		select {
		case <-cm.stopCh:
			cm.running = false
			return
		case <-ticker.C:
			cm.removeRetiredDVRs()
			if err := cm.checkAndCleanup(); err != nil {
				cm.logger.WithError(err).Error("Cleanup check failed")
			}
		}
	}
}

// removeRetiredDVRs finishes evictions that a restart or a disk error interrupted.
func (cm *CleanupMonitor) removeRetiredDVRs() {
	if err := leases.RemoveRetiredDVRs(cm.basePath); err != nil {
		cm.logger.WithError(err).Warn("Failed to remove evicted recordings left on disk")
	}
}

// checkAndCleanup checks storage usage and performs cleanup if needed
func (cm *CleanupMonitor) checkAndCleanup() error {
	usagePercent, usedBytes, totalBytes, err := cm.mediaUsage()
	if err != nil {
		return fmt.Errorf("failed to get storage usage: %w", err)
	}

	cm.logger.WithFields(logging.Fields{
		"usage_percent": usagePercent,
		"used_gb":       float64(usedBytes) / (1024 * 1024 * 1024),
		"total_gb":      float64(totalBytes) / (1024 * 1024 * 1024),
	}).Debug("Storage usage check")

	// Check if cleanup is needed
	if usagePercent < cm.cleanupThreshold {
		return nil // No cleanup needed
	}

	cm.logger.WithFields(logging.Fields{
		"usage_percent":     usagePercent,
		"cleanup_threshold": cm.cleanupThreshold,
	}).Info("Storage usage above threshold, starting cleanup")

	// Calculate how much space we need to free
	targetBytes := uint64(float64(totalBytes) * cm.targetThreshold)
	bytesToFree := usedBytes - targetBytes

	// Get cleanup candidates from all artifact directories
	var candidates []ClipCleanupInfo

	clipsDir := filepath.Join(cm.basePath, "clips")
	if clipCandidates, clipErr := cm.getCleanupCandidates(clipsDir, "clip"); clipErr == nil {
		candidates = append(candidates, clipCandidates...)
	}

	dvrDir := filepath.Join(cm.basePath, "dvr")
	if dvrCandidates, dvrErr := cm.getCleanupCandidates(dvrDir, "dvr"); dvrErr == nil {
		candidates = append(candidates, dvrCandidates...)
	}

	// Skip VOD when any source lease is degraded: without an
	// internal_name → artifact_hash mapping for the active stream we
	// cannot pin the right backing file, and cleanup picks by
	// LRU/heat — which would happily evict the file Mist is actively
	// reading. Cleanup of clips/DVR continues; VOD resumes once
	// reconciliation drops the degraded lease.
	if tracker := leases.GlobalTracker(); tracker == nil || !tracker.DegradedVodCleanupActive() {
		vodDir := filepath.Join(cm.basePath, "vod")
		if vodCandidates, vodErr := cm.getCleanupCandidates(vodDir, "vod"); vodErr == nil {
			candidates = append(candidates, vodCandidates...)
		}
	}

	if len(candidates) == 0 {
		cm.logger.Warn("No cleanup candidates found despite high storage usage")
		return nil
	}

	// Sort candidates by priority (lowest priority = first to delete)
	sort.Slice(candidates, func(i, j int) bool {
		if retiredI, retiredJ := relay.IsRetiredBlockCache(candidates[i].FilePath), relay.IsRetiredBlockCache(candidates[j].FilePath); retiredI != retiredJ {
			return retiredI
		}
		return candidates[i].Priority < candidates[j].Priority
	})

	// Clean up clips until we reach target threshold
	var totalFreed uint64
	var cleanedCount int

	for _, candidate := range candidates {
		if totalFreed >= bytesToFree {
			break // Reached target
		}

		if cleanupErr := cm.cleanupClip(candidate); cleanupErr != nil {
			if errors.Is(cleanupErr, errCleanupSkip) {
				continue
			}
			cm.logger.WithError(cleanupErr).WithFields(logging.Fields{
				"artifact_hash": candidate.ClipHash,
				"asset_type":    candidate.AssetType,
			}).Error("Failed to cleanup artifact")
			continue
		}

		totalFreed += candidate.SizeBytes
		cleanedCount++

		cm.logger.WithFields(logging.Fields{
			"artifact_hash":  candidate.ClipHash,
			"asset_type":     candidate.AssetType,
			"size_mb":        float64(candidate.SizeBytes) / (1024 * 1024),
			"total_freed_mb": float64(totalFreed) / (1024 * 1024),
		}).Info("Cleaned up artifact")
	}

	finalUsagePercent, finalUsedBytes, _, err := cm.mediaUsage()
	if err != nil {
		cm.logger.WithError(err).Error("Failed to check final storage usage")
	} else {
		cm.logger.WithFields(logging.Fields{
			"cleaned_count": cleanedCount,
			"freed_gb":      float64(totalFreed) / (1024 * 1024 * 1024),
			"initial_usage": usagePercent,
			"final_usage":   finalUsagePercent,
			"final_used_gb": float64(finalUsedBytes) / (1024 * 1024 * 1024),
		}).Info("Cleanup completed")
	}

	return nil
}

// mediaUsage returns the usage fraction, used bytes and total bytes of the
// whole media root. A logical capacity counts every byte under basePath, so
// both the pressure check and the completed pass measure the root, never one
// artifact subdirectory.
func (cm *CleanupMonitor) mediaUsage() (float64, uint64, uint64, error) {
	space, err := storage.EffectiveDiskSpace(cm.basePath, sidecarcfg.GetStorageCapacityBytes())
	if err != nil {
		return 0, 0, 0, err
	}
	totalBytes := space.TotalBytes
	usedBytes := totalBytes - min(space.AvailableBytes, totalBytes)
	return space.UsageFraction(), usedBytes, totalBytes, nil
}

// getCleanupCandidates returns artifacts that are candidates for cleanup
func (cm *CleanupMonitor) getCleanupCandidates(dir string, assetType string) ([]ClipCleanupInfo, error) {
	// Check if directory exists
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil, nil // Directory doesn't exist, no candidates
	}

	var candidates []ClipCleanupInfo
	minAge := time.Now().Add(-time.Duration(cm.minRetentionHours) * time.Hour)

	// Snapshot the artifact index under the lock, deep-copying each value: the candidate reads below run
	// after the lock is released while DTSH/deletion handlers mutate these entries under it, so the read
	// view must own its ClipInfo copies rather than alias the live ones.
	var artifactIndex map[string]*ClipInfo
	if prometheusMonitor != nil {
		prometheusMonitor.mutex.RLock()
		artifactIndex = make(map[string]*ClipInfo, len(prometheusMonitor.artifactIndex))
		for k, v := range prometheusMonitor.artifactIndex {
			cp := *v
			artifactIndex[k] = &cp
		}
		prometheusMonitor.mutex.RUnlock()
	}

	// Walk through directory and build candidate list
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			//nolint:nilerr // skip errors, continue walking
			return nil
		}

		// Block cache dir: <asset>.<ext>.blocks/. Eligible for eviction
		// like a warm file is — its parent canonical file may or may not
		// exist (cold-only cache or warm + cache coexisting). Size is
		// the sum of block files inside.
		if info.IsDir() && strings.HasSuffix(path, ".blocks") && (assetType == "vod" || assetType == "clip") {
			retired := relay.IsRetiredBlockCache(path)
			var artifactHash string
			if !retired {
				parentExt := filepath.Ext(strings.TrimSuffix(path, ".blocks"))
				artifactHash = cm.extractArtifactHashFromPath(strings.TrimSuffix(path, ".blocks"), assetType)
				if parentExt == "" || artifactHash == "" || info.ModTime().After(minAge) {
					return filepath.SkipDir
				}
				if tracker := leases.GlobalTracker(); tracker != nil && tracker.IsPathLeased(path) {
					return filepath.SkipDir
				}
			}
			var dirBytes uint64
			_ = filepath.Walk(path, func(_ string, fi os.FileInfo, walkErr error) error { //nolint:errcheck // size defaults to 0 on walk failure
				if walkErr == nil && fi != nil && !fi.IsDir() {
					dirBytes += uint64(fi.Size())
				}
				return nil
			})
			// Block-cache heat: the relay's warm-block reads call
			// HeatTracker.Touch with the .blocks dir as key, so repeated
			// playback shows up here as AccessCount/LastAccessed and the
			// LRU sort actually retains "requested every now and then"
			// caches. Fall back to dir mtime when no heat record exists
			// (cold cache that filled but was never read warm).
			lastAccessed := info.ModTime()
			accessCount := 0
			if heat := leases.GlobalHeat(); heat != nil {
				if h, ok := heat.Lookup(path); ok {
					lastAccessed = h.LastAccessed
					accessCount = int(h.AccessCount)
				}
			}
			blockCandidate := ClipCleanupInfo{
				ClipHash:     artifactHash,
				FilePath:     path,
				SizeBytes:    dirBytes,
				CreatedAt:    info.ModTime(),
				AccessCount:  accessCount,
				LastAccessed: lastAccessed,
				AssetType:    assetType,
			}
			blockCandidate.Priority = cm.calculateCleanupPriority(blockCandidate)
			candidates = append(candidates, blockCandidate)
			return filepath.SkipDir
		}

		if info.IsDir() {
			return nil // Skip non-block directories
		}

		// Check if this is a valid artifact file for the asset type
		if !cm.isArtifactFile(path, assetType) {
			return nil
		}

		// Extract artifact hash from path
		artifactHash := cm.extractArtifactHashFromPath(path, assetType)
		if artifactHash == "" {
			return nil // Couldn't extract hash, skip
		}

		// Check minimum age
		if info.ModTime().After(minAge) {
			return nil // Too young to delete
		}

		// Build candidate info
		// A DVR candidate is its whole recording directory, so its size is the
		// directory's bytes, not the manifest's; otherwise the freed-bytes
		// target is never met and every durable DVR is evicted.
		candidatePath := path
		sizeBytes := uint64(info.Size())
		if assetType == "dvr" {
			candidatePath = filepath.Dir(path)
			sizeBytes = 0
			_ = filepath.Walk(candidatePath, func(_ string, fi os.FileInfo, walkErr error) error { //nolint:errcheck // size defaults to 0 on walk failure
				if walkErr == nil && fi != nil && !fi.IsDir() {
					sizeBytes += uint64(fi.Size())
				}
				return nil
			})
		}
		candidate := ClipCleanupInfo{
			ClipHash:     artifactHash,
			FilePath:     candidatePath,
			SizeBytes:    sizeBytes,
			CreatedAt:    info.ModTime(),
			AccessCount:  0,
			LastAccessed: info.ModTime(), // Default to creation time
			AssetType:    assetType,
		}

		// Get additional info from artifact index if available
		if artifactIndex != nil {
			if clipInfo, exists := artifactIndex[artifactHash]; exists {
				candidate.CreatedAt = clipInfo.CreatedAt
				candidate.AccessCount = clipInfo.AccessCount
				if !clipInfo.LastAccessed.IsZero() {
					candidate.LastAccessed = clipInfo.LastAccessed
				}
			}
		}

		// Calculate cleanup priority (lower = higher priority for deletion)
		candidate.Priority = cm.calculateCleanupPriority(candidate)

		candidates = append(candidates, candidate)
		return nil
	})

	if err != nil {
		return nil, fmt.Errorf("failed to walk %s directory: %w", assetType, err)
	}

	cm.logger.WithFields(logging.Fields{
		"asset_type":      assetType,
		"candidate_count": len(candidates),
	}).Debug("Found cleanup candidates")
	return candidates, nil
}

// isArtifactFile checks if a file path represents a valid artifact file for the given type
func (cm *CleanupMonitor) isArtifactFile(path string, assetType string) bool {
	ext := filepath.Ext(path)
	switch assetType {
	case "clip", "vod":
		return IsVideoFile(ext)
	case "dvr":
		return ext == ".m3u8"
	}
	return false
}

// extractArtifactHashFromPath extracts artifact hash from file path based on asset type
func (cm *CleanupMonitor) extractArtifactHashFromPath(path string, _assetType string) string {
	filename := filepath.Base(path)
	ext := filepath.Ext(filename)

	// Remove extension
	name := filename[:len(filename)-len(ext)]

	// All artifact hashes are timestamp(14) + hex(8-16) = 22-30 chars
	// Use minimum of 18 to handle any format variations
	if len(name) >= 18 {
		return name
	}

	return ""
}

// calculateCleanupPriority ranks candidates for ascending eviction order.
func (cm *CleanupMonitor) calculateCleanupPriority(clip ClipCleanupInfo) float64 {
	return storageEvictionPriority(time.Now(), clip.CreatedAt, clip.LastAccessed, clip.SizeBytes, clip.AccessCount)
}

// storageEvictionPriority protects frequent and recent accesses. Age and size
// lower the score, so cold content is reclaimed first by both storage paths.
func storageEvictionPriority(now, createdAt, lastAccessed time.Time, sizeBytes uint64, accessCount int) float64 {
	ageDays := max(now.Sub(createdAt).Hours()/24, 0)
	sizeWeight := float64(sizeBytes) / (1024 * 1024 * 1000)
	recentFactor := 1.0
	if now.Sub(lastAccessed) < 24*time.Hour {
		recentFactor = 10
	} else if now.Sub(lastAccessed) < 7*24*time.Hour {
		recentFactor = 2
	}
	return (max(float64(accessCount), 0) + 1) * recentFactor / (1 + ageDays + sizeWeight)
}

// deleteArtifactFile removes a clip or VOD file through the lease gate.
func (cm *CleanupMonitor) deleteArtifactFile(artifact ClipCleanupInfo, assetType string) error {
	err := leases.DeleteFileIfUnleased(artifact.FilePath)
	if err == nil {
		return nil
	}
	if errors.Is(err, leases.ErrLeaseHeld) {
		cm.logger.WithField("file", artifact.FilePath).Info("Cleanup skipped: lease held")
		return errCleanupSkip
	}
	// The storage manager reclaims the same files on the same tick; whichever
	// loop deletes first reports the eviction.
	if errors.Is(err, os.ErrNotExist) {
		cm.logger.WithField("file", artifact.FilePath).Debug("Cleanup skipped: already evicted")
		return errCleanupSkip
	}
	errStr := err.Error()
	_ = control.SendStorageLifecycle(&ipcpb.StorageLifecycleData{ //nolint:errcheck // best-effort report
		Action:    ipcpb.StorageLifecycleData_ACTION_EVICT_FAILED,
		AssetType: assetType,
		AssetHash: artifact.ClipHash,
		SizeBytes: artifact.SizeBytes,
		Error:     &errStr,
	})
	return fmt.Errorf("failed to remove artifact file: %w", err)
}

// cleanupClip removes an artifact from storage (clip, dvr, or vod)
func (cm *CleanupMonitor) cleanupClip(artifact ClipCleanupInfo) error {
	// A retired generation is detached garbage, not an artifact placement.
	// Its deletion needs neither Foghorn authorization nor lifecycle events.
	if relay.IsRetiredBlockCache(artifact.FilePath) {
		if err := os.RemoveAll(artifact.FilePath); err != nil {
			return fmt.Errorf("remove retired block cache: %w", err)
		}
		return nil
	}
	// Boot pause: destructive cleanup is disabled until lease state has been
	// rebuilt (chapter registry rehydration + first Mist reconciliation).
	if !leases.IsDestructiveCleanupAllowed() {
		cm.logger.WithFields(logging.Fields{
			"artifact_hash": artifact.ClipHash,
			"asset_type":    artifact.AssetType,
		}).Debug("Cleanup skipped: destructive cleanup paused")
		return errCleanupSkip
	}

	// In dual-storage mode, artifacts are expected to have an authoritative S3 copy.
	// Before evicting from local disk, ask Foghorn if it's safe (synced).
	if !control.IsConnected() {
		cm.logger.WithFields(logging.Fields{
			"artifact_hash": artifact.ClipHash,
			"asset_type":    artifact.AssetType,
		}).Warn("Cleanup skipped: Foghorn disconnected, cannot verify sync status")
		return errCleanupSkip
	}
	isEviction := false
	var warmDurationMs int64
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	safeToDelete, reason, wd, err := control.RequestCanDelete(ctx, artifact.ClipHash)
	cancel()

	if err != nil {
		cm.logger.WithError(err).WithField("artifact_hash", artifact.ClipHash).Warn("Failed to check if artifact is safe to evict")
		return errCleanupSkip
	}
	if !safeToDelete {
		cm.logger.WithFields(logging.Fields{
			"artifact_hash": artifact.ClipHash,
			"asset_type":    artifact.AssetType,
			"reason":        reason,
		}).Info("Artifact not safe to evict yet; triggering sync")
		TriggerStorageCheck()
		return errCleanupSkip
	}

	isEviction = true
	warmDurationMs = wd
	assetType := artifact.AssetType
	if assetType == "" {
		assetType = "clip"
	}

	// Remove based on asset type
	switch artifact.AssetType {
	case "dvr":
		// DVR is a directory - remove the entire recording directory
		err := leases.DeleteDVRDirIfUnleased(artifact.FilePath, artifact.ClipHash)
		if errors.Is(err, leases.ErrRetiredDVRRemains) {
			cm.logger.WithError(err).WithField("dvr_hash", artifact.ClipHash).Warn("Evicted recording is not fully removed from disk; the next cleanup check retries")
			err = nil
		}
		if err != nil {
			if errors.Is(err, leases.ErrSegmentsHeld) {
				cm.logger.WithField("dvr_hash", artifact.ClipHash).Warn("Cleanup skipped: DVR directory holds segment files the segment ledger does not hold")
				return errCleanupSkip
			}
			if errors.Is(err, leases.ErrLeaseHeld) {
				cm.logger.WithField("dvr_hash", artifact.ClipHash).Info("Cleanup skipped: DVR chapter lease held")
				return errCleanupSkip
			}
			errStr := err.Error()
			_ = control.SendStorageLifecycle(&ipcpb.StorageLifecycleData{ //nolint:errcheck // best-effort report
				Action:    ipcpb.StorageLifecycleData_ACTION_EVICT_FAILED,
				AssetType: assetType,
				AssetHash: artifact.ClipHash,
				SizeBytes: artifact.SizeBytes,
				Error:     &errStr,
			})
			return fmt.Errorf("failed to remove dvr directory: %w", err)
		}
	default:
		// Block-cache dir candidates share the lease gate of files.
		if strings.HasSuffix(artifact.FilePath, ".blocks") {
			if err := leases.DeleteBlockCacheIfUnleased(artifact.FilePath); err != nil {
				if errors.Is(err, leases.ErrLeaseHeld) {
					cm.logger.WithField("file", artifact.FilePath).Info("Cleanup skipped: block dir lease held")
					return errCleanupSkip
				}
				errStr := err.Error()
				_ = control.SendStorageLifecycle(&ipcpb.StorageLifecycleData{ //nolint:errcheck // best-effort report
					Action:    ipcpb.StorageLifecycleData_ACTION_EVICT_FAILED,
					AssetType: assetType,
					AssetHash: artifact.ClipHash,
					SizeBytes: artifact.SizeBytes,
					Error:     &errStr,
				})
				return fmt.Errorf("failed to remove block dir: %w", err)
			}
			// Block-cache eviction is a derived relay-cache action; the
			// canonical artifact file (if any) is untouched. Skip the
			// shared artifact-index purge and SendArtifactDeleted path so
			// Foghorn doesn't observe a placement change for an asset
			// that still has a warm copy on disk.
			if isEviction {
				_ = control.SendStorageLifecycle(&ipcpb.StorageLifecycleData{ //nolint:errcheck // best-effort report
					Action:         ipcpb.StorageLifecycleData_ACTION_EVICTED,
					AssetType:      assetType,
					AssetHash:      artifact.ClipHash,
					SizeBytes:      artifact.SizeBytes,
					WarmDurationMs: &warmDurationMs,
				})
			}
			return nil
		}
		// Clip and VOD are single files
		if err := cm.deleteArtifactFile(artifact, assetType); err != nil {
			return err
		}
		// Sidecars are not lease-protected; remove only when primary
		// succeeded. .blocks/ is the relay's per-asset block cache —
		// when the canonical file is gone, the cache is meaningless.
		_ = os.Remove(artifact.FilePath + ".dtsh")
		_ = os.Remove(artifact.FilePath + ".gop")
		if err := leases.DeleteBlockCacheIfUnleased(artifact.FilePath + ".blocks"); err != nil {
			cm.logger.WithError(err).WithField("file", artifact.FilePath).Debug("Block cache of an evicted artifact stays for cache eviction")
		}
	}

	forgetArtifact(artifact.ClipHash)

	// Notify Foghorn about the deletion
	if isEviction {
		_ = control.SendStorageLifecycle(&ipcpb.StorageLifecycleData{ //nolint:errcheck // best-effort report
			Action:         ipcpb.StorageLifecycleData_ACTION_EVICTED,
			AssetType:      assetType,
			AssetHash:      artifact.ClipHash,
			SizeBytes:      artifact.SizeBytes,
			WarmDurationMs: &warmDurationMs,
		})
		if err := control.SendArtifactDeleted(artifact.ClipHash, artifact.FilePath, "eviction", artifact.AssetType, artifact.SizeBytes); err != nil {
			cm.logger.WithError(err).WithField("artifact_hash", artifact.ClipHash).Warn("Failed to notify Foghorn of eviction")
		}
	} else {
		if err := control.SendArtifactDeleted(artifact.ClipHash, artifact.FilePath, "cleanup", artifact.AssetType, artifact.SizeBytes); err != nil {
			cm.logger.WithError(err).WithField("artifact_hash", artifact.ClipHash).Warn("Failed to notify Foghorn of deletion")
		}
	}

	return nil
}
