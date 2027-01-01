package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"frameworks/api_sidecar/internal/appconfig"
	"frameworks/api_sidecar/internal/bufferpids"
	"frameworks/api_sidecar/internal/config"
	"frameworks/api_sidecar/internal/control"
	"frameworks/api_sidecar/internal/dvrprotect"
	"frameworks/api_sidecar/internal/leases"
	"frameworks/api_sidecar/internal/playbackgrant"
	"frameworks/api_sidecar/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

// HandlerMetrics holds the metrics for handler operations
type HandlerMetrics struct {
	NodeOperations             *prometheus.CounterVec
	InfrastructureEvents       *prometheus.CounterVec
	NodeHealthChecks           *prometheus.CounterVec
	ResourceAllocationDuration *prometheus.HistogramVec
	MistWebhookRequests        *prometheus.CounterVec
}

var (
	logger   logging.Logger
	metrics  *HandlerMetrics
	nodeName string
)

var (
	sendMistTrigger = control.SendMistTriggerContext
	admitPublisher  = control.AdmitPublisherContext
)

func mistTriggerForwardContext(requestContext context.Context, trigger *ipcpb.MistTrigger) context.Context {
	if trigger.GetBlocking() {
		return requestContext
	}
	// Non-blocking triggers describe events that have already happened. Their
	// transport write has its own bounded deadline and must not inherit a client
	// disconnect that could tear down the shared Helmsman↔Foghorn stream.
	return context.WithoutCancel(requestContext)
}

// sendDurableMistTrigger is the indirection tests stub to intercept the
// durable-path send. Production callers go through forwardDurable, which
// stamps source_event_id and dispatches via this variable.
var sendDurableMistTrigger = control.SendDurableMistTrigger

// recordProcessBillingSample is the durable sink for MistProcAV billing samples, which join their
// process's billing window rather than the WAL one by one; tests stub it with the durable send.
var recordProcessBillingSample = control.RecordProcessBillingSample

// VideoExtensions lists file extensions recognized as video container formats.
var VideoExtensions = []string{".mp4", ".webm", ".mkv", ".avi", ".ts", ".mov", ".m4v", ".flv"}

// IsVideoFile returns true if the extension is a recognized video container format.
func IsVideoFile(ext string) bool {
	switch ext {
	case ".mp4", ".webm", ".mkv", ".avi", ".ts", ".mov", ".m4v", ".flv":
		return true
	}
	return false
}

func incMistWebhook(triggerType, status string) {
	if metrics == nil || metrics.MistWebhookRequests == nil {
		return
	}
	metrics.MistWebhookRequests.WithLabelValues(triggerType, status).Inc()
}

func mistActionName(action ipcpb.MistTriggerAction) string {
	switch action {
	case ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_VALUE:
		return "value"
	case ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY:
		return "deny"
	case ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_KEEP:
		return "keep"
	case ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_OFFLINE:
		return "offline"
	case ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_CONFIGURED:
		return "use-configured"
	default:
		return ""
	}
}

func respondMistAction(c *gin.Context, status int, action ipcpb.MistTriggerAction, reason, body string) {
	if actionName := mistActionName(action); actionName != "" {
		c.Header("X-Mist-Trigger-Action", actionName)
	}
	if reason != "" {
		c.Header("X-Mist-Trigger-Reason", reason)
	}
	c.String(status, body)
}

// grantBasis names why the edge may decide a new viewer request on its saved
// playback grant, or is empty when it may not: "not_sent" when the request
// never reached Foghorn, "use_grant" when Foghorn answered that it cannot
// decide. A request Foghorn received but did not answer in time is not one:
// Foghorn may still refuse it, and a slow Foghorn's refusals must hold.
func grantBasis(result *control.MistTriggerResult, err error) string {
	switch {
	case result == nil:
		return ""
	case err != nil && !result.Forwarded:
		return "not_sent"
	case err == nil && result.Action == ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_GRANT:
		return "use_grant"
	}
	return ""
}

// foghornDecided reports an answer that is Foghorn's own decision on the
// request: an admission or a refusal, not use-grant and not a retry.
func foghornDecided(result *control.MistTriggerResult) bool {
	if result == nil || result.Action == ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_GRANT {
		return false
	}
	return !result.Abort || (result.ErrorCode != ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL &&
		result.ErrorCode != ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT)
}

func respondMistResult(c *gin.Context, result *control.MistTriggerResult, emptyAction ipcpb.MistTriggerAction) {
	// Use-grant is an answer to Helmsman; a request the grant did not admit
	// is unavailable to MistServer.
	if result.Abort && (result.ErrorCode == ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL ||
		result.ErrorCode == ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT) ||
		result.Action == ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_GRANT {
		c.String(http.StatusServiceUnavailable, "trigger handler unavailable")
		return
	}
	action := result.Action
	if action == ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_UNSPECIFIED {
		if result.Abort {
			action = ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY
		} else if strings.TrimSpace(result.Response) == "" {
			action = emptyAction
		}
	}
	reason := result.Reason
	if reason == "" && result.ErrorCode != ipcpb.IngestErrorCode_INGEST_ERROR_NONE {
		reason = strings.ToLower(strings.TrimPrefix(result.ErrorCode.String(), "INGEST_ERROR_"))
	}
	respondMistAction(c, http.StatusOK, action, reason, result.Response)
}

// forwardDurable persists a registered durable trigger to the local WAL
// after stamping the stable source_event_id on RequestId for Foghorn ack
// correlation and a deterministic UUID on EventId for downstream Periscope
// dedupe. Returns the stable id so callers can include it in structured logs.
func forwardDurable(triggerType string, body []byte, mistTrigger *ipcpb.MistTrigger) (string, error) {
	sourceEventID, err := stampDurableIdentity(triggerType, body, mistTrigger)
	if err != nil {
		return sourceEventID, err
	}
	return sourceEventID, sendDurableMistTrigger(mistTrigger)
}

func stampDurableIdentity(triggerType string, body []byte, mistTrigger *ipcpb.MistTrigger) (string, error) {
	nodeID := control.GetCurrentNodeID()
	sourceEventID := storage.ComputeSourceEventID(nodeID, triggerType, body, walNaturalKey(mistTrigger))
	if !mist.IsDurableTriggerType(triggerType) {
		return sourceEventID, fmt.Errorf("trigger type %s is not registered durable", triggerType)
	}
	mistTrigger.RequestId = sourceEventID
	mistTrigger.EventId = storage.ComputeTypedEventID(sourceEventID)
	return sourceEventID, nil
}

// walNaturalKey returns MistServer's per-logical-trigger identity to distinguish two
// otherwise-identical durable trigger bodies in the WAL dedup key. A PUSH_INPUT_CLOSE for
// a reused connector PID has an identical body to the prior session's close; the trigger
// UUID keeps the two real closes distinct while still colliding a single close's retries.
// Empty for triggers without a captured UUID (falls back to the body-only key).
func walNaturalKey(mistTrigger *ipcpb.MistTrigger) string {
	if mistTrigger.GetTriggerUuid() != "" {
		return mistTrigger.GetTriggerUuid() + ":" + strconv.FormatInt(mistTrigger.GetTriggerUnixMillis(), 10)
	}
	if pic := mistTrigger.GetPushInputClose(); pic != nil {
		return pic.GetTriggerUuid()
	}
	if se := mistTrigger.GetStreamEnd(); se != nil {
		// Fold the trigger UUID AND event time so two legitimately-distinct STREAM_ENDs with
		// identical metrics bodies do not collapse to one WAL record (which would let a replay of the
		// older event time miss the newer generation). Retries of ONE STREAM_END carry the same UUID
		// and time, so retry-dedup still holds.
		return se.GetTriggerUuid() + ":" + strconv.FormatInt(se.GetTriggerUnixMillis(), 10)
	}
	return ""
}

func forwardDurableParseFailure(triggerType string, body []byte, headers http.Header, parseErr error) (string, error) {
	rawTrigger := &ipcpb.MistTrigger{
		TriggerType: triggerType,
		NodeId:      control.GetCurrentNodeID(),
		Timestamp:   time.Now().UnixMilli(),
		Blocking:    false,
		TriggerPayload: &ipcpb.MistTrigger_RawMistWebhook{
			RawMistWebhook: &ipcpb.RawMistWebhookTrigger{
				PayloadRaw: body,
				ParseError: parseErr.Error(),
			},
		},
	}
	rawTrigger.TriggerUuid = strings.TrimSpace(headers.Get("X-Trigger-UUID"))
	if rawMillis := strings.TrimSpace(headers.Get("X-Trigger-UnixMillis")); rawMillis != "" {
		if millis, err := strconv.ParseInt(rawMillis, 10, 64); err == nil {
			rawTrigger.TriggerUnixMillis = millis
		}
	}
	return forwardDurable(triggerType, body, rawTrigger)
}

func respondDurableEnqueueError(c *gin.Context, log logging.Logger, triggerType, sourceEventID string, err error) {
	incMistWebhook(triggerType, "wal_error")
	log.WithFields(logging.Fields{
		"source_event_id": sourceEventID,
		"error":           err,
	}).Error("Failed to durably enqueue final trigger; refusing to acknowledge")
	c.String(http.StatusServiceUnavailable, "trigger not durably recorded")
}

func respondFinalTriggerReadError(c *gin.Context, log logging.Logger, triggerType string, err error) {
	incMistWebhook(triggerType, "read_error")
	log.WithError(err).Error("Failed to read final trigger body; refusing to acknowledge")
	c.String(http.StatusServiceUnavailable, "trigger body not read")
}

// Init initializes the handlers with logger, metrics, and node identity.
// nodeID should be passed from the config system to ensure consistency.
func Init(log logging.Logger, m *HandlerMetrics, nodeID string) {
	logger = log
	metrics = m
	nodeName = nodeID

	// Initialize Prometheus monitoring
	InitPrometheusMonitor(logger)

	// Perform initial artifact scan
	if storagePath := appconfig.Runtime().StorageLocalPath; storagePath != "" {
		totalBytes, artifactCount, complete := scanLocalArtifacts(storagePath)
		logger.WithFields(logging.Fields{
			"storage_path": storagePath,
			"artifacts":    artifactCount,
			"bytes":        totalBytes,
			"complete":     complete,
		}).Info("Initial artifact scan completed")
	}

	// Initialize Mist config manager
	config.InitManager(logger)

	// On gRPC seed request, trigger immediate JSON emission (no re-add)
	control.SetOnSeed(func() {
		TriggerImmediatePoll()
	})
	control.SetOnStorageWrite(TriggerStorageCheck)

	// Register delete handlers with control package (avoids import cycle)
	control.SetDeleteClipHandler(func(clipHash string) (uint64, error) {
		return Current().DeleteClip(clipHash)
	})
	control.SetDeleteDVRHandler(func(dvrHash string) (uint64, error) {
		return Current().DeleteDVR(dvrHash)
	})
	control.SetDeleteVodHandler(func(vodHash string) (uint64, error) {
		return Current().DeleteVOD(vodHash)
	})
	control.SetDropReplacedVodHandler(func(vodHash string, currentSize uint64, objectVersion string) (control.ReplacedVodDrop, error) {
		return Current().DropReplacedVODVersion(vodHash, currentSize, objectVersion)
	})
	control.SetActiveProcessingJobsProvider(ActiveProcessingJobIDs)
	initPlaybackGrants(logger)

	logger.WithField("node_name", nodeName).Info("Handlers initialized")
}

// Handlers provides access to handler operations for use by control package
type Handlers struct {
	storagePath string
}

var currentHandlers *Handlers

// Current returns the current handlers instance
func Current() *Handlers {
	if currentHandlers == nil {
		currentHandlers = &Handlers{storagePath: config.GetStoragePath()}
	}
	return currentHandlers
}

// DeleteClip is the public delete entry point. When destructive cleanup is
// paused (boot state) or any matched file is currently leased, the intent is
// enqueued into the deferred-delete store so it can drain when leases
// release. Successful synchronous deletes return the deleted byte count;
// queued intents return (0, nil) so Foghorn's control-plane state advances.
func (h *Handlers) DeleteClip(clipHash string) (uint64, error) {
	if clipHash == "" {
		return 0, fmt.Errorf("clip hash is required")
	}
	// The command ends the clip on this node whether its bytes go now or after a lease: a freeze upload of it stops.
	nodeArtifactDeletions.noteDeleted(clipHash)
	if !leases.IsDestructiveCleanupAllowed() {
		if err := enqueueDeferredDelete("clip", clipHash); err != nil {
			return 0, err
		}
		logger.WithField("clip_hash", clipHash).Info("DeleteClip queued: destructive cleanup paused")
		// Return ErrLeaseHeld so the control handler does NOT emit
		// ArtifactDeleted now; the deferred-store drain will emit when bytes
		// are actually gone (see leases_init.go onDeleted callback).
		return 0, leases.ErrLeaseHeld
	}
	bytes, err := h.deleteClipImmediate(clipHash)
	if errors.Is(err, leases.ErrLeaseHeld) {
		if qErr := enqueueDeferredDelete("clip", clipHash); qErr != nil {
			return bytes, qErr
		}
		logger.WithField("clip_hash", clipHash).Info("DeleteClip partially queued: lease held")
		return bytes, leases.ErrLeaseHeld
	}
	return bytes, err
}

// enqueueDeferredDelete records an operator delete intent in the
// durable queue. Returns a wrapped error when persistence fails so the
// caller can refuse the delete rather than pretending an in-memory-only
// entry is durably queued — the queue file backs operator intent
// across Helmsman restarts. Nil store (test wiring) is a silent no-op.
func enqueueDeferredDelete(assetType, assetHash string) error {
	store := leases.GlobalDeferredStore()
	if store == nil {
		return nil
	}
	if err := store.Enqueue(leases.PendingDelete{AssetType: assetType, AssetHash: assetHash}); err != nil {
		return fmt.Errorf("deferred delete queue persistence failed: %w", err)
	}
	return nil
}

// deleteClipImmediate performs the actual filesystem deletion. Returns
// leases.ErrLeaseHeld if at least one matched file could not be deleted due
// to an active lease; callers that hit ErrLeaseHeld should enqueue.
func (h *Handlers) deleteClipImmediate(clipHash string) (uint64, error) {
	clipsDir := filepath.Join(h.storagePath, "clips")

	matches, err := h.assetDeletionPaths(clipHash)
	if err != nil {
		return 0, err
	}

	if len(matches) == 0 {
		logger.WithField("clip_hash", clipHash).Debug("No clip files found to delete")
		return 0, nil // Not an error, just nothing to delete
	}

	totalSize, leaseHeld, err := deleteAssetPaths("clip", clipHash, matches)
	if err != nil {
		return totalSize, err
	}

	// Symlinks: never lease-protected, but only remove when the primary delete
	// for that hash succeeded (i.e. no lease held), to avoid stripping pointers
	// off a still-protected file.
	if !leaseHeld {
		for _, ext := range VideoExtensions {
			vodLinkPath := filepath.Join(clipsDir, clipHash+ext)
			if info, err := os.Lstat(vodLinkPath); err == nil {
				if info.Mode()&os.ModeSymlink != 0 {
					if err := os.Remove(vodLinkPath); err != nil {
						logger.WithError(err).WithField("vod_path", vodLinkPath).Warn("Failed to remove VOD symlink")
					} else {
						logger.WithField("vod_path", vodLinkPath).Debug("Removed VOD symlink")
					}
				}
			}
		}
	}

	// Remove from artifact index if prometheus monitor is available — only on
	// full success; partial deletes keep the entry so cleanup can still see it.
	if !leaseHeld {
		forgetArtifact(clipHash)
	}

	logger.WithFields(logging.Fields{
		"clip_hash":   clipHash,
		"total_size":  totalSize,
		"files_count": len(matches),
		"lease_held":  leaseHeld,
	}).Info("Clip files delete pass complete")

	if leaseHeld {
		return totalSize, leases.ErrLeaseHeld
	}
	return totalSize, nil
}

// DeleteDVR is the public DVR delete entry. Queues to the deferred store
// when destructive cleanup is paused or any chapter of dvrHash is leased.
func (h *Handlers) DeleteDVR(dvrHash string) (uint64, error) {
	if dvrHash == "" {
		return 0, fmt.Errorf("DVR hash is required")
	}
	if !leases.IsDestructiveCleanupAllowed() {
		if err := enqueueDeferredDelete("dvr", dvrHash); err != nil {
			return 0, err
		}
		logger.WithField("dvr_hash", dvrHash).Info("DeleteDVR queued: destructive cleanup paused")
		return 0, leases.ErrLeaseHeld
	}
	bytes, err := h.deleteDVRImmediate(dvrHash)
	if errors.Is(err, leases.ErrLeaseHeld) {
		if qErr := enqueueDeferredDelete("dvr", dvrHash); qErr != nil {
			return bytes, qErr
		}
		logger.WithField("dvr_hash", dvrHash).Info("DeleteDVR queued: lease held")
		return bytes, leases.ErrLeaseHeld
	}
	return bytes, err
}

func (h *Handlers) deleteDVRImmediate(dvrHash string) (uint64, error) {
	// Every recording directory of the hash goes, whether or not it still holds its playlist: a directory left
	// with only segment files is still the recording's media.
	var recordingDirs []string
	matches, err := filepath.Glob(filepath.Join(h.storagePath, "dvr", "*", dvrHash))
	if err != nil {
		return 0, fmt.Errorf("find DVR directories: %w", err)
	}
	for _, m := range matches {
		if info, statErr := os.Lstat(m); statErr == nil && info.IsDir() {
			recordingDirs = append(recordingDirs, m)
		}
	}

	var totalSize uint64

	for _, recordingDir := range recordingDirs {
		// A DVRDeleteRequest is a decision to remove the recording's data: Foghorn sends it for a tenant's delete
		// and, through the orphan cleanup, for every recording it marked deleted (retention end, account erasure).
		// Held segment files (package dvrprotect) only stop this node's own space reclaim, so they, the hold file
		// and the segment clock journal go with the directory.
		if held, loadErr := dvrprotect.Load(recordingDir); loadErr != nil || len(held) > 0 {
			logger.WithFields(logging.Fields{
				"dvr_hash":      dvrHash,
				"recording_dir": recordingDir,
				"held_segments": len(held),
			}).Warn("Deleting a DVR recording with held segment files: the recording's data is to be removed")
		}

		size := pathSize(recordingDir)
		err := leases.RemoveDVRDirIfUnleased(recordingDir, dvrHash)
		if errors.Is(err, leases.ErrLeaseHeld) {
			logger.WithFields(logging.Fields{
				"dvr_hash":      dvrHash,
				"recording_dir": recordingDir,
			}).Info("DVR directory skipped: chapter lease held or degraded-DVR cleanup paused")
			return totalSize, leases.ErrLeaseHeld
		}
		if err != nil && !errors.Is(err, leases.ErrRetiredDVRRemains) {
			return totalSize, fmt.Errorf("failed to delete DVR directory: %w", err)
		}
		totalSize += size

		streamDir := filepath.Dir(recordingDir)
		h.removeEmptyDir(streamDir)
	}

	// The delete is confirmed only when nothing of the recording is left, including what a removal moved out of
	// the dvr tree and could not finish.
	if err := leases.RemoveRetiredRecording(h.storagePath, dvrHash); err != nil {
		logger.WithError(err).WithField("dvr_hash", dvrHash).Warn("Deleted recording is not fully removed from disk; the delete stays unconfirmed")
		return totalSize, fmt.Errorf("DVR recording %s not fully removed: %w", dvrHash, err)
	}

	if len(recordingDirs) == 0 {
		forgetArtifact(dvrHash)
		logger.WithField("dvr_hash", dvrHash).Debug("No DVR files found to delete")
		return 0, nil
	}

	logger.WithFields(logging.Fields{
		"dvr_hash":   dvrHash,
		"total_size": totalSize,
	}).Info("DVR recording deleted")
	forgetArtifact(dvrHash)

	return totalSize, nil
}

// DeleteVOD is the public VOD delete entry. Queues to the deferred store
// when destructive cleanup is paused, any matched file is leased, or any
// degraded VOD source lease is held (active stream whose internal_name
// did not resolve to an artifact_hash on this node — its backing file
// cannot be pinned by path, so we refuse global VOD deletes until the
// degraded lease clears).
func (h *Handlers) DeleteVOD(vodHash string) (uint64, error) {
	if vodHash == "" {
		return 0, fmt.Errorf("VOD hash is required")
	}
	// Stop work for this VOD even when a lease defers removing its bytes.
	nodeArtifactDeletions.noteDeleted(vodHash)
	if !leases.IsDestructiveCleanupAllowed() {
		if err := enqueueDeferredDelete("vod", vodHash); err != nil {
			return 0, err
		}
		logger.WithField("vod_hash", vodHash).Info("DeleteVOD queued: destructive cleanup paused")
		return 0, leases.ErrLeaseHeld
	}
	if tracker := leases.GlobalTracker(); tracker != nil && tracker.DegradedVodCleanupActive() {
		if err := enqueueDeferredDelete("vod", vodHash); err != nil {
			return 0, err
		}
		logger.WithField("vod_hash", vodHash).Info("DeleteVOD queued: degraded VOD source lease active (internal_name → hash unresolved)")
		return 0, leases.ErrLeaseHeld
	}
	bytes, err := h.deleteVODImmediate(vodHash)
	if errors.Is(err, leases.ErrLeaseHeld) {
		if qErr := enqueueDeferredDelete("vod", vodHash); qErr != nil {
			return bytes, qErr
		}
		logger.WithField("vod_hash", vodHash).Info("DeleteVOD partially queued: lease held")
		return bytes, leases.ErrLeaseHeld
	}
	return bytes, err
}

func (h *Handlers) deleteVODImmediate(vodHash string) (uint64, error) {
	matches, err := h.assetDeletionPaths(vodHash)
	if err != nil {
		return 0, err
	}

	if len(matches) == 0 {
		logger.WithField("vod_hash", vodHash).Debug("No VOD files found to delete")
		return 0, nil
	}

	totalSize, leaseHeld, err := deleteAssetPaths("vod", vodHash, matches)
	if err != nil {
		return totalSize, err
	}

	if !leaseHeld {
		forgetArtifact(vodHash)
	}

	logger.WithFields(logging.Fields{
		"vod_hash":    vodHash,
		"total_size":  totalSize,
		"files_count": len(matches),
		"lease_held":  leaseHeld,
	}).Info("VOD asset delete pass complete")

	if leaseHeld {
		return totalSize, leases.ErrLeaseHeld
	}
	return totalSize, nil
}

// A restart can leave an interrupted recording without a job to retry it.
// Only a delete owns these outputs. Replacing a served version must leave
// the next version's staging files alone.
func (h *Handlers) assetDeletionPaths(hash string) ([]string, error) {
	if HasPendingJob("processing+" + hash) {
		return nil, leases.ErrLeaseHeld
	}
	paths, err := h.assetLocalPaths(hash)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(h.storagePath, "processing")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return paths, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list processing outputs: %w", err)
	}
	for _, entry := range entries {
		name, ok := strings.CutPrefix(entry.Name(), hash+"."+processingStagingKindOutput+"-")
		if !ok {
			name, ok = strings.CutPrefix(entry.Name(), hash+"."+processingStagingKindFinalize+"-")
		}
		if !ok {
			continue
		}
		job, suffix, ok := strings.Cut(name, ".mkv")
		if !ok || job == "" {
			continue
		}
		switch suffix {
		case "", ".dtsh", ".gop", ".blocks":
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths, nil
}

// assetLocalPaths returns every path on this node that holds bytes of the
// artifact hash: the canonical file, its .partial fill, its .dtsh/.gop
// sidecars and its .blocks cache, flat or one stream directory deep under each
// relay cache root. The relay caches one artifact under more than one root (an
// upload read as a processing input lands in upload/, its processed output in
// vod/), so a delete that searched only its own kind's directory would leave
// the other copies behind.
func (h *Handlers) assetLocalPaths(hash string) ([]string, error) {
	var matches []string
	for _, root := range relayCacheRoots {
		dir := filepath.Join(h.storagePath, root)
		for _, pattern := range []string{
			filepath.Join(dir, hash+".*"),
			filepath.Join(dir, "*", hash+".*"),
		} {
			found, err := filepath.Glob(pattern)
			if err != nil {
				return nil, fmt.Errorf("failed to glob %s files: %w", root, err)
			}
			matches = append(matches, found...)
		}
	}
	return matches, nil
}

// deleteAssetPaths removes the given paths of one artifact and returns the
// bytes freed and whether a lease kept any of them. A leased path stays for
// the caller's deferred delete to retry. A path it could not remove is an
// error, because the node reports the artifact deleted when there is none; the
// other paths are still removed.
func deleteAssetPaths(kind, hash string, paths []string) (uint64, bool, error) {
	var totalSize uint64
	var leaseHeld bool
	var failed error
	for _, filePath := range paths {
		info, err := os.Stat(filePath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			logger.WithError(err).WithField("file", filePath).Warn("Failed to stat artifact file")
			failed = errors.Join(failed, err)
			continue
		}

		// A .blocks dir is the relay's block cache, gated by the lease that
		// covers the dir path.
		if info.IsDir() && strings.HasSuffix(filePath, ".blocks") {
			var dirBytes uint64
			_ = filepath.Walk(filePath, func(_ string, fi os.FileInfo, walkErr error) error { //nolint:errcheck // size defaults to 0 on walk failure
				if walkErr == nil && fi != nil && !fi.IsDir() {
					dirBytes += uint64(fi.Size())
				}
				return nil
			})
			if rmErr := leases.DeleteBlockCacheIfUnleased(filePath); rmErr != nil {
				if errors.Is(rmErr, leases.ErrLeaseHeld) {
					leaseHeld = true
					logger.WithField("file", filePath).Info("Artifact block dir skipped: lease held")
					continue
				}
				logger.WithError(rmErr).WithField("file", filePath).Warn("Failed to remove artifact block dir")
				failed = errors.Join(failed, rmErr)
				continue
			}
			totalSize += dirBytes
			logger.WithFields(logging.Fields{
				"kind": kind,
				"hash": hash,
				"file": filePath,
				"size": dirBytes,
			}).Debug("Deleted artifact block dir")
			continue
		}
		if info.IsDir() {
			continue
		}

		fileSize := uint64(info.Size())
		if err := leases.DeleteFileIfUnleased(filePath); err != nil {
			if errors.Is(err, leases.ErrLeaseHeld) {
				leaseHeld = true
				logger.WithField("file", filePath).Info("Artifact file skipped: lease held")
				continue
			}
			logger.WithError(err).WithField("file", filePath).Warn("Failed to remove artifact file")
			failed = errors.Join(failed, err)
			continue
		}

		totalSize += fileSize
		logger.WithFields(logging.Fields{
			"kind": kind,
			"hash": hash,
			"file": filePath,
			"size": fileSize,
		}).Debug("Deleted artifact file")
	}
	return totalSize, leaseHeld, failed
}

// removeEmptyDir removes a directory only if it's empty
func (h *Handlers) removeEmptyDir(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	if len(entries) == 0 {
		_ = os.Remove(dir)
	}
}

// HealthCheck handles health check requests
func HealthCheck(c *gin.Context) {
	// Track health check
	if metrics != nil {
		metrics.NodeHealthChecks.WithLabelValues("success").Inc()
	}

	c.JSON(http.StatusOK, gin.H{
		"status":  "healthy",
		"service": "helmsman",
		"node":    nodeName,
	})
}

// HandlePushRewrite handles the PUSH_REWRITE trigger from MistServer.
func HandlePushRewrite(c *gin.Context) {
	start := time.Now()
	incMistWebhook("PUSH_REWRITE", "received")

	// Track node operations
	if metrics != nil {
		metrics.NodeOperations.WithLabelValues("push_rewrite", "requested").Inc()
	}

	// Read the raw body - MistServer sends parameters as raw text, not JSON
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		incMistWebhook("PUSH_REWRITE", "read_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to read PUSH_REWRITE body")

		if metrics != nil {
			metrics.NodeOperations.WithLabelValues("push_rewrite", "error").Inc()
		}

		c.String(http.StatusInternalServerError, "trigger body unavailable")
		return
	}

	logger.WithFields(logging.Fields{
		"trigger_type": "PUSH_REWRITE",
		"payload_size": len(body),
	}).Debug("Forwarding PUSH_REWRITE trigger to Foghorn via gRPC")

	// Parse raw webhook data directly
	mistTrigger, err := mist.ParseTriggerToProtobufWithHeaders(mist.TriggerPushRewrite, body, c.Request.Header, control.GetCurrentNodeID(), logger)
	if err != nil {
		incMistWebhook("PUSH_REWRITE", "parse_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to parse PUSH_REWRITE trigger")

		if metrics != nil {
			metrics.NodeOperations.WithLabelValues("push_rewrite", "parse_error").Inc()
		}

		c.String(http.StatusBadRequest, "invalid trigger payload")
		return
	}

	// Forward trigger to Foghorn via gRPC and get response
	result, err := admitPublisher(mistTriggerForwardContext(c.Request.Context(), mistTrigger), mistTrigger, logger)
	if errors.Is(err, control.ErrPublisherHeld) {
		incMistWebhook("PUSH_REWRITE", "held")
		logger.WithField("trigger_uuid", mistTrigger.GetTriggerUuid()).Info("PUSH_REWRITE attempt ended undecided; MistServer's next attempt continues it")
		c.String(http.StatusServiceUnavailable, "trigger handler unavailable")
		settlePushRewriteAfterAnswer(c, mistTrigger, result, false)
		return
	}
	if err != nil {
		incMistWebhook("PUSH_REWRITE", "forward_error")
		logger.WithFields(logging.Fields{
			"error":      err,
			"error_code": result.ErrorCode.String(),
		}).Error("Failed to forward PUSH_REWRITE to Foghorn")

		if metrics != nil {
			metrics.NodeOperations.WithLabelValues("push_rewrite", "forwarding_error").Inc()
		}

		c.String(http.StatusServiceUnavailable, "trigger handler unavailable")
		settlePushRewriteAfterAnswer(c, mistTrigger, result, false)
		return
	}

	if result.Abort {
		incMistWebhook("PUSH_REWRITE", "aborted")
		// The publisher's address and protocol let repeated stream-key guesses
		// from one address be counted; the tried key itself is a credential.
		pushRewrite := mistTrigger.GetPushRewrite()
		logger.WithFields(logging.Fields{
			"response":       result.Response,
			"error_code":     result.ErrorCode.String(),
			"publisher_addr": pushRewrite.GetHostname(),
			"connector":      pushRewrite.GetObservedConnector(),
		}).Info("PUSH_REWRITE aborted by Foghorn")

		if metrics != nil {
			metrics.NodeOperations.WithLabelValues("push_rewrite", "aborted").Inc()
		}

		respondMistResult(c, result, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY)
		settlePushRewriteAfterAnswer(c, mistTrigger, result, false)
		return
	}
	logger.WithFields(logging.Fields{
		"response": result.Response,
	}).Info("PUSH_REWRITE approved by Foghorn")
	incMistWebhook("PUSH_REWRITE", "success")

	// Track successful operation
	if metrics != nil {
		metrics.NodeOperations.WithLabelValues("push_rewrite", "success").Inc()
		metrics.ResourceAllocationDuration.WithLabelValues("stream_allocation").Observe(time.Since(start).Seconds())
		metrics.InfrastructureEvents.WithLabelValues("stream_allocated").Inc()
	}

	// Return Foghorn's response to MistServer
	respondMistResult(c, result, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY)
	// The empty-response fallback above answers Mist with a deny.
	relayedAccept := strings.TrimSpace(result.Response) != "" && result.Action != ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY
	settlePushRewriteAfterAnswer(c, mistTrigger, result, relayedAccept)
}

// settlePushRewriteAnswer reports a forwarded PUSH_REWRITE answered without an accept; tests observe it.
var settlePushRewriteAnswer = control.SettlePushRewriteAnswer

// settlePushRewriteAfterAnswer settles the answer off the request path. The answer reaches Mist
// only when the handler returns, and settling can wait on a durable WAL write. Held behind that
// write, the answer can outlast Mist's trigger timeout: Mist then delivers the same execution
// again while the settle, having seen Mist's request still open, reports it abandoned, and Foghorn
// refuses the re-delivery as an ended session.
func settlePushRewriteAfterAnswer(c *gin.Context, mistTrigger *ipcpb.MistTrigger, result *control.MistTriggerResult, relayedAccept bool) {
	delivered := c.Request.Context().Err() == nil
	go settlePushRewriteAnswer(mistTrigger, result, relayedAccept, delivered, logger)
}

// HandlePlayRewrite handles the PLAY_REWRITE trigger from MistServer
// This is a critical blocking trigger - maps playback IDs to internal stream names for viewing (live streams)
// or clip hashes to VOD streams for clip viewing
func HandlePlayRewrite(c *gin.Context) {
	start := time.Now()
	incMistWebhook("PLAY_REWRITE", "received")

	// Track node operations
	if metrics != nil {
		metrics.NodeOperations.WithLabelValues("play_rewrite", "requested").Inc()
	}

	// Read the raw body - MistServer sends parameters as raw text, not JSON
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		incMistWebhook("PLAY_REWRITE", "read_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to read PLAY_REWRITE body")

		if metrics != nil {
			metrics.NodeOperations.WithLabelValues("play_rewrite", "error").Inc()
		}

		c.String(http.StatusInternalServerError, "trigger body unavailable")
		return
	}

	logger.WithFields(logging.Fields{
		"trigger_type": "PLAY_REWRITE",
		"payload_size": len(body),
	}).Debug("Forwarding PLAY_REWRITE trigger to Foghorn via gRPC")

	// Parse raw webhook data directly
	mistTrigger, err := mist.ParseTriggerToProtobufWithHeaders(mist.TriggerPlayRewrite, body, c.Request.Header, control.GetCurrentNodeID(), logger)
	if err != nil {
		incMistWebhook("PLAY_REWRITE", "parse_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to parse PLAY_REWRITE trigger")

		if metrics != nil {
			metrics.NodeOperations.WithLabelValues("play_rewrite", "parse_error").Inc()
		}

		c.String(http.StatusBadRequest, "invalid trigger payload")
		return
	}

	play := mistTrigger.GetPlayRewrite()
	claimSidecarRead(play)
	viewerRequest := false
	if play != nil {
		requested := play.GetRequestedStream()
		if _, ok := getProcessingSourceOverride(requested); ok {
			logger.WithField("stream_name", requested).Info("PLAY_REWRITE resolved local source override")
			incMistWebhook("PLAY_REWRITE", "success")
			c.String(http.StatusOK, requested)
			return
		}
		if strings.HasPrefix(requested, "processing+") && HasPendingJob(requested) {
			logger.WithField("stream_name", requested).Info("PLAY_REWRITE resolved local processing stream")
			incMistWebhook("PLAY_REWRITE", "success")
			c.String(http.StatusOK, requested)
			return
		}
		// Only a session Foghorn admitted on this edge is answered here: the
		// request must carry that session's token from its address, for its
		// stream and protocol, under a valid grant. A stream name alone never
		// is; a new session is Foghorn's decision.
		viewerRequest = playbackGrants != nil && mist.IsPlaybackViewerRequest(play.GetOutputType(), play.GetRequestUrl())
		if viewerRequest {
			if internal, ok := playbackGrants.ServeAdmitted(requested, play.GetViewerHost(), play.GetOutputType(), play.GetRequestUrl()); ok {
				incMistWebhook("PLAY_REWRITE", "admitted_session")
				logger.WithFields(logging.Fields{"requested_stream": requested, "response": internal}).
					Debug("PLAY_REWRITE answered for an admitted session")
				respondMistAction(c, http.StatusOK, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_VALUE, "", internal)
				return
			}
		}
	}

	// Forward trigger to Foghorn via gRPC and get response
	result, err := sendMistTrigger(mistTriggerForwardContext(c.Request.Context(), mistTrigger), mistTrigger, logger)
	if basis := grantBasis(result, err); viewerRequest && basis != "" {
		// A new session of a stream whose grant this edge holds is mapped on
		// the grant; its credential and origin are checked when Mist runs
		// USER_NEW for it, or here when Mist runs none.
		decision := playbackGrants.DecideNewRequest(play.GetRequestedStream())
		if decision.Allow && mist.PlayRewriteDecidesPlayback(play.GetOutputType()) {
			decision = playbackGrants.DecideNewSession(&ipcpb.ViewerConnectTrigger{
				StreamName: decision.Internal, Host: play.GetViewerHost(), Connector: play.GetOutputType(),
				RequestUrl: play.GetRequestUrl(), ViewerToken: play.GetViewerToken(), Origin: play.Origin, Referer: play.Referer,
			})
		}
		if decision.Allow {
			playbackGrants.AdmitRequest(play.GetRequestedStream(), decision.Internal, play.GetViewerHost(), play.GetOutputType(), play.GetRequestUrl())
			incMistWebhook("PLAY_REWRITE", "admitted_on_grant")
			logger.WithError(err).WithFields(logging.Fields{"requested_stream": play.GetRequestedStream(), "response": decision.Internal, "grant_basis": basis, "foghorn_reason": result.GetReason()}).
				Info("PLAY_REWRITE admitted on the playback grant")
			respondMistAction(c, http.StatusOK, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_VALUE, "", decision.Internal)
			return
		}
		logger.WithFields(logging.Fields{
			"requested_stream": play.GetRequestedStream(), "reason": decision.Reason, "grant_basis": basis, "foghorn_reason": result.GetReason(),
			"kid": playbackgrant.TokenKid(mist.ViewerJWT(play.GetRequestUrl(), "")),
		}).Warn("PLAY_REWRITE refused: Foghorn did not decide and no playback grant admits a new session")
	}
	if err != nil {
		incMistWebhook("PLAY_REWRITE", "forward_error")
		logger.WithError(err).Error("Failed to forward PLAY_REWRITE to Foghorn")

		if metrics != nil {
			metrics.NodeOperations.WithLabelValues("play_rewrite", "forwarding_error").Inc()
		}

		c.String(http.StatusServiceUnavailable, "trigger handler unavailable")
		return
	}
	if result == nil {
		incMistWebhook("PLAY_REWRITE", "missing_result")
		c.String(http.StatusServiceUnavailable, "trigger handler unavailable")
		return
	}
	if playbackGrants != nil && foghornDecided(result) {
		playbackGrants.FoghornDecided(play.GetRequestedStream())
		playbackGrants.FoghornDecided(result.Response)
	}

	if result.Abort {
		incMistWebhook("PLAY_REWRITE", "aborted")
		logger.WithFields(logging.Fields{
			"response":   result.Response,
			"error_code": result.ErrorCode.String(),
			"reason":     result.Reason,
		}).Info("PLAY_REWRITE aborted by Foghorn")

		if metrics != nil {
			metrics.NodeOperations.WithLabelValues("play_rewrite", "aborted").Inc()
		}

		respondMistResult(c, result, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY)
		return
	}

	// A reachable Foghorn returning no mapping is an authoritative denial.
	if strings.TrimSpace(result.Response) == "" {
		incMistWebhook("PLAY_REWRITE", "unresolved")
		respondMistAction(c, http.StatusOK, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY, "unresolved", "")
		return
	}

	logger.WithFields(logging.Fields{
		"response": result.Response,
	}).Info("PLAY_REWRITE resolved by Foghorn")
	incMistWebhook("PLAY_REWRITE", "success")
	if viewerRequest {
		if playbackGrants.AdmitRequest(play.GetRequestedStream(), result.Response, play.GetViewerHost(), play.GetOutputType(), play.GetRequestUrl()) {
			playbackGrants.FetchIfMissing(result.Response)
		}
	}

	// Track successful operation
	if metrics != nil {
		metrics.NodeOperations.WithLabelValues("play_rewrite", "success").Inc()
		metrics.ResourceAllocationDuration.WithLabelValues("stream_resolution").Observe(time.Since(start).Seconds())
		metrics.InfrastructureEvents.WithLabelValues("stream_resolved").Inc()
	}

	// Return Foghorn's response to MistServer
	respondMistResult(c, result, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY)
}

// HandleStreamProcess handles the STREAM_PROCESS trigger from MistServer.
// Returns a JSON array of process objects to override the wildcard's default processes.
func HandleStreamProcess(c *gin.Context) {
	arrived := time.Now()
	incMistWebhook("STREAM_PROCESS", "received")
	prefetchLocalMistAVDialect()

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		incMistWebhook("STREAM_PROCESS", "read_error")
		logger.WithError(err).Error("Failed to read STREAM_PROCESS body")
		c.String(http.StatusInternalServerError, "trigger body unavailable")
		return
	}

	mistTrigger, err := mist.ParseTriggerToProtobufWithHeaders(mist.TriggerStreamProcess, body, c.Request.Header, control.GetCurrentNodeID(), logger)
	if err != nil {
		incMistWebhook("STREAM_PROCESS", "parse_error")
		logger.WithError(err).Error("Failed to parse STREAM_PROCESS trigger")
		c.String(http.StatusBadRequest, "invalid trigger payload")
		return
	}

	if streamProcess := mistTrigger.GetStreamProcess(); streamProcess != nil {
		if override, ok := getProcessingProcessOverride(streamProcess.GetStreamName()); ok {
			incMistWebhook("STREAM_PROCESS", "success")
			c.String(http.StatusOK, avOptionsForTrigger(override, arrived))
			return
		}
	}

	result, err := sendMistTrigger(mistTriggerForwardContext(c.Request.Context(), mistTrigger), mistTrigger, logger)
	if err != nil {
		incMistWebhook("STREAM_PROCESS", "forward_error")
		logger.WithError(err).Error("Failed to forward STREAM_PROCESS to Foghorn")
		c.String(http.StatusServiceUnavailable, "trigger handler unavailable")
		return
	}

	if result.Response != "" {
		incMistWebhook("STREAM_PROCESS", "success")
		if !result.Abort {
			result.Response = avOptionsForTrigger(result.Response, arrived)
		}
	} else {
		incMistWebhook("STREAM_PROCESS", "default")
	}

	respondMistResult(c, result, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_CONFIGURED)
}

// HandleStreamSource handles the STREAM_SOURCE trigger from MistServer.
// Blocking trigger — Mist holds the boot until Foghorn resolves the
// stream name to a playable source URL. Helmsman shortcuts the
// processing+<hash> case to a locally-staged file (set up by the
// processing/chapter-finalize handler); everything else forwards to
// Foghorn over the control stream.
func HandleStreamSource(c *gin.Context) {
	start := time.Now()
	incMistWebhook("STREAM_SOURCE", "received")

	// Track node operations
	if metrics != nil {
		metrics.NodeOperations.WithLabelValues("stream_source", "requested").Inc()
	}

	// Read the raw body - MistServer sends parameters as raw text, not JSON
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		incMistWebhook("STREAM_SOURCE", "read_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to read STREAM_SOURCE body")

		if metrics != nil {
			metrics.NodeOperations.WithLabelValues("stream_source", "error").Inc()
		}

		c.String(http.StatusInternalServerError, "trigger body unavailable")
		return
	}

	logger.WithFields(logging.Fields{
		"trigger_type": "STREAM_SOURCE",
		"payload_size": len(body),
	}).Debug("Forwarding STREAM_SOURCE trigger to Foghorn via gRPC")

	// Parse raw webhook data directly
	mistTrigger, err := mist.ParseTriggerToProtobufWithHeaders(mist.TriggerStreamSource, body, c.Request.Header, control.GetCurrentNodeID(), logger)
	if err != nil {
		incMistWebhook("STREAM_SOURCE", "parse_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to parse STREAM_SOURCE trigger")

		if metrics != nil {
			metrics.NodeOperations.WithLabelValues("stream_source", "parse_error").Inc()
		}

		c.String(http.StatusBadRequest, "invalid trigger payload")
		return
	}

	if ss := mistTrigger.GetStreamSource(); ss != nil {
		if processingSourceRetiring(ss.GetStreamName()) {
			incMistWebhook("STREAM_SOURCE", "processing_retiring")
			c.String(http.StatusOK, "offline:Processing generation is shutting down")
			return
		}
		if sourceURL, ok, sourceErr := control.ResolveDVRSource(c.Request.Context(), ss.GetStreamName()); ok {
			if sourceErr != nil {
				logger.WithError(sourceErr).WithField("stream_name", ss.GetStreamName()).
					Warn("STREAM_SOURCE has no usable address for a DVR source")
				incMistWebhook("STREAM_SOURCE", "local_dvr_source_refused")
				c.String(http.StatusOK, "offline:unavailable")
				return
			}
			logger.WithFields(logging.Fields{
				"stream_name": ss.GetStreamName(),
			}).Info("STREAM_SOURCE resolved to DVR source override")
			incMistWebhook("STREAM_SOURCE", "local_dvr_source")
			c.String(http.StatusOK, sourceURL)
			return
		}
		if sourceURL, ok := getProcessingSourceOverride(ss.GetStreamName()); ok {
			logger.WithFields(logging.Fields{
				"stream_name": ss.GetStreamName(),
			}).Info("STREAM_SOURCE resolved to local source override")
			incMistWebhook("STREAM_SOURCE", "local_source_override")
			// Mist keeps this input open past the override's lifetime, so it
			// holds a source lease until STREAM_END or reconciliation drops it,
			// like a Foghorn-resolved source.
			if !leaseLocalVODSource(ss.GetStreamName(), sourceURL) {
				acquireSourceLeaseForStream(ss.GetStreamName(), sourceURL)
			}
			c.String(http.StatusOK, sourceURL)
			return
		}
	}

	// Resolve processing+ sources locally when an active job has staged
	// the input on disk:
	//
	//   - Clip jobs materialize the requested Mist clipping output before
	//     the canonical processing pass starts.
	//   - HLS rewrites land at {storage}/processing/<hash>.m3u8.
	//   - Unsafe-wrapper staging lands at {storage}/processing/<hash>.<ext>
	//     for .avi/.flv/.m4v inputs that Mist cannot open over HTTP.
	//   - Regular safe-wrapper uploads still use the read-through relay.
	//
	// Without an active pending job the shortcut is skipped so we never
	// serve a stale staged file from a previous failed job.
	if ss := mistTrigger.GetStreamSource(); ss != nil && strings.HasPrefix(ss.GetStreamName(), "processing+") {
		hash := strings.TrimPrefix(ss.GetStreamName(), "processing+")
		if HasPendingJob(ss.GetStreamName()) {
			procDir := filepath.Join(config.GetStoragePath(), "processing")
			if local := findStagedProcessingSource(procDir, hash); local != "" {
				logger.WithFields(logging.Fields{
					"stream_name": ss.GetStreamName(),
					"local_path":  local,
				}).Info("STREAM_SOURCE resolved to local staged processing source")
				incMistWebhook("STREAM_SOURCE", "local_processing_stage")
				c.String(http.StatusOK, local)
				return
			}
		}
	}

	// Forward trigger to Foghorn via gRPC and get response
	result, err := sendMistTrigger(mistTriggerForwardContext(c.Request.Context(), mistTrigger), mistTrigger, logger)
	if err != nil {
		incMistWebhook("STREAM_SOURCE", "forward_error")
		logger.WithFields(logging.Fields{
			"error":      err,
			"error_code": result.ErrorCode.String(),
		}).Error("Failed to forward STREAM_SOURCE to Foghorn")

		if metrics != nil {
			metrics.NodeOperations.WithLabelValues("stream_source", "forwarding_error").Inc()
		}

		c.String(http.StatusServiceUnavailable, "trigger handler unavailable")
		return
	}

	if result.Abort {
		incMistWebhook("STREAM_SOURCE", "aborted")
		logger.WithFields(logging.Fields{
			"response":   result.Response,
			"error_code": result.ErrorCode.String(),
		}).Info("STREAM_SOURCE aborted by Foghorn")

		if metrics != nil {
			metrics.NodeOperations.WithLabelValues("stream_source", "aborted").Inc()
		}

		respondMistAction(c, http.StatusOK, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_OFFLINE, "denied", config.StreamSourceUnavailable)
		return
	}

	logger.WithFields(logging.Fields{
		"response": result.Response,
	}).Info("STREAM_SOURCE resolved by Foghorn")
	incMistWebhook("STREAM_SOURCE", "success")

	// Track successful operation
	if metrics != nil {
		metrics.NodeOperations.WithLabelValues("stream_source", "success").Inc()
		metrics.ResourceAllocationDuration.WithLabelValues("vod_resolution").Observe(time.Since(start).Seconds())
		metrics.InfrastructureEvents.WithLabelValues("source_resolved").Inc()
	}

	if ss := mistTrigger.GetStreamSource(); ss != nil && result.Response != "" {
		checkProcessingSourceInBackground(ss.GetStreamName(), result.Response)
	}

	// Acquire a primary disk lease for the local file Mist is about to open.
	// The source lease lives until STREAM_END (or Mist API reconciliation
	// proves the stream is gone).
	if ss := mistTrigger.GetStreamSource(); ss != nil && result.Response != "" {
		acquireSourceLeaseForStream(ss.GetStreamName(), result.Response)
	}

	// Return Foghorn's response to MistServer
	respondMistResult(c, result, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_CONFIGURED)
}

// getNodeID returns the current node ID for building triggers
func getNodeID() string {
	return control.GetCurrentNodeID()
}

func extractVODHash(streamName string) string {
	if streamName == "" {
		return ""
	}
	if strings.HasPrefix(streamName, "vod+") {
		return strings.TrimPrefix(streamName, "vod+")
	}
	if len(streamName) == 32 {
		return streamName
	}
	return ""
}

// preferredHeatPath picks the canonical local path the relay is most
// likely to read from for an asset, so HeatTracker.Touch records LRU
// against the file that actually gets warm. Clips with a known stream
// name resolve to the nested clip writer layout; everything else falls
// back to the deterministic path list's first entry (the flat path).
func preferredHeatPath(basePath string, key leases.AssetKey, mediaExt, streamInternal string, paths []string) string {
	if key.Type == "clip" && streamInternal != "" && mediaExt != "" {
		return filepath.Join(basePath, "clips", streamInternal, key.Hash+mediaExt)
	}
	if len(paths) > 0 {
		return paths[0]
	}
	return ""
}

// findStagedProcessingSource returns the on-disk path of a staged
// processing+<hash> input, or "" if none is present. Walks the canonical
// extension set (HLS manifest + unsafe-wrapper formats) in priority order
// so .m3u8 takes precedence when both exist (matches legacy behavior).
func findStagedProcessingSource(procDir, hash string) string {
	// Priority list: HLS manifest first (legacy), then unsafe-wrapper formats
	// that need staging because Mist's FLV/AV inputs are local-only.
	for _, ext := range []string{".m3u8", ".flv", ".avi", ".m4v"} {
		p := filepath.Join(procDir, hash+ext)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return p
		}
	}
	return ""
}

// acquireSourceLeaseForStream installs a primary disk lease for the asset
// Mist was just handed. Two response shapes produce a lease:
//
//   - Local filesystem path: the warm-artifact form. AssetKey is derived
//     from the StreamName prefix; lease paths are the response and its
//     existing sidecars.
//   - Helmsman relay URL (http://host/internal/artifact/...): the
//     read-through form. AssetKey is derived from the URL; lease paths
//     come from DeterministicPathsForAsset so the canonical media file,
//     `.partial` fill tmpfile, and `.dtsh`/`.gop` sidecars stay
//     protected from cleanup while in flight.
//
// External indirections (balance:, presigned S3, foreign HTTP) still produce
// no lease — they live elsewhere.
func acquireSourceLeaseForStream(streamName, response string) {
	tracker := leases.GlobalTracker()
	if tracker == nil || streamName == "" {
		return
	}
	if leases.IsRelayArtifactResponse(response) {
		acquireSourceLeaseFromRelayURL(streamName, response, tracker)
		return
	}
	if !leases.IsLocalFilesystemResponse(response) {
		return
	}

	if internal, ok := leases.ParseVODInternalName(streamName); ok {
		paths := []string{response}
		for _, sidecar := range []string{response + ".dtsh", response + ".gop"} {
			if _, err := os.Stat(sidecar); err == nil {
				paths = append(paths, sidecar)
			}
		}
		key := leases.AssetKey{Type: "vod", Hash: internal}
		tracker.AcquireResolvedSource(streamName, paths, key, nil, leases.SourceEntry{
			StreamName:   streamName,
			LocalPath:    response,
			AssetType:    "vod",
			InternalName: internal,
		})
		return
	}

	if _, ok := leases.ParseDVRRollingPlaybackID(streamName); ok {
		// Active rolling DVR surface: dvr+<dvr_internal_name> with
		// <dvr_hash>.m3u8 served from the recording origin's local
		// disk. Artifact-level pin; the DVR Manager owns rotation and
		// per-segment cleanup, not the lease layer.
		if dvrHash := leases.DeriveDvrHashFromRollingManifestPath(response); dvrHash != "" {
			key := leases.AssetKey{Type: "dvr", Hash: dvrHash}
			tracker.AcquireResolvedSource(streamName, []string{response}, key, nil, leases.SourceEntry{
				StreamName: streamName,
				LocalPath:  response,
				AssetType:  "dvr",
				DvrHash:    dvrHash,
			})
		}
	}
}

// acquireSourceLeaseFromRelayURL handles STREAM_SOURCE responses that
// point at Helmsman's own read-through artifact relay. AssetKey comes
// from the URL; lease paths come from DeterministicPathsForAsset so the
// canonical media file, the `.partial` background-fill tmpfile, and the
// `.dtsh`/`.gop` sidecars are protected from cleanup even before they
// exist on disk.
func acquireSourceLeaseFromRelayURL(streamName, response string, tracker *leases.Tracker) {
	key, ok := leases.ParseArtifactRelayURL(response)
	if !ok {
		return
	}
	basePath := config.GetStoragePath()
	mediaExt := leases.ExtFromRelayURL(response)
	streamInternal := leases.StreamInternalFromRelayURL(response)

	switch key.Type {
	case "vod", "clip", "upload":
		paths := leases.DeterministicPathsForAsset(basePath, key, mediaExt, streamInternal, nil)
		internal := ""
		if v, ok := leases.ParseVODInternalName(streamName); ok {
			internal = v
		}
		// LocalPath is the canonical media file the viewer is most likely to
		// actually read. For clips, that's the nested clips/<stream>/<hash>.<ext>
		// the writer produces — record against THAT so HeatTracker.Touch bumps
		// the right file's LRU position, not the flat fallback path that almost
		// never exists for stream-tied clips. VOD/upload always use the flat
		// layout (paths[0]).
		canonicalLocal := preferredHeatPath(basePath, key, mediaExt, streamInternal, paths)
		tracker.AcquireResolvedSource(streamName, paths, key, nil, leases.SourceEntry{
			StreamName:   streamName,
			LocalPath:    canonicalLocal,
			AssetType:    key.Type,
			InternalName: internal,
		})
	}
	// DVR relay URLs (dvr/<dvr_hash>/chapter/...) are no longer
	// parsed — chapter playback flows through vod/<chapter_hash>
	// which the case "vod" branch above already covers.
}

// acquireViewerLeaseForSession installs a heat/accounting lease for a Mist
// viewer session. The local path comes from the source registry (populated
// by STREAM_SOURCE); when missing we still install the lease so reconciliation
// can still release it, but cannot bump heat against a known path.
func acquireViewerLeaseForSession(sessionID, streamName string) {
	tracker := leases.GlobalTracker()
	if tracker == nil || sessionID == "" {
		return
	}
	localPath := ""
	// Read the registry through the tracker so lease and registry state are
	// observed under the same lock that mutates them together.
	if entry, ok := tracker.LookupSource(streamName); ok {
		localPath = entry.LocalPath
	}
	if localPath == "" {
		// Fall back to the artifact index: STREAM_SOURCE may have been
		// resolved in a way that did not register (non-local response, or
		// happened before lease wiring went live).
		if hash := extractVODHash(streamName); hash != "" {
			if prometheusMonitor != nil {
				prometheusMonitor.mutex.RLock()
				if info, ok := prometheusMonitor.artifactIndex[hash]; ok {
					localPath = info.FilePath
				}
				prometheusMonitor.mutex.RUnlock()
			}
		}
	}
	if localPath == "" {
		logger.WithFields(logging.Fields{
			"session_id":  sessionID,
			"stream_name": streamName,
		}).Debug("USER_NEW: no source lease or artifact index entry; viewer lease has no path")
	}
	tracker.AcquireViewer(sessionID, streamName, localPath)
}

// releaseSourceLeaseForStream is the STREAM_END counterpart. ReleaseSource
// atomically drops both the lease and its attached registry entry under one
// lock, so they cannot be torn against a concurrent reconcile.
func releaseSourceLeaseForStream(streamName string) {
	if streamName == "" {
		return
	}
	if tracker := leases.GlobalTracker(); tracker != nil {
		tracker.ReleaseSource(streamName)
	}
}

// HandlePushEnd handles PUSH_END webhook
// This is a non-blocking trigger that logs push completion status
func HandlePushEnd(c *gin.Context) {
	incMistWebhook("PUSH_END", "received")
	// Track infrastructure event
	if metrics != nil {
		metrics.InfrastructureEvents.WithLabelValues("push_end").Inc()
	}

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		respondFinalTriggerReadError(c, logger, "PUSH_END", err)
		return
	}

	logger.WithFields(logging.Fields{
		"trigger_type": "PUSH_END",
		"payload_size": len(body),
	}).Debug("Forwarding PUSH_END trigger to Foghorn via gRPC")

	// Parse raw webhook data directly
	mistTrigger, err := mist.ParseTriggerToProtobufWithHeaders(mist.TriggerPushEnd, body, c.Request.Header, getNodeID(), logger)
	if err != nil {
		incMistWebhook("PUSH_END", "parse_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to parse PUSH_END trigger")
		// PUSH_END can carry a credential-bearing destination URI. If parsing fails we
		// cannot prove that it is a non-restream processing event, so never copy the raw
		// body into the generic parse-failure WAL.
		c.String(http.StatusBadRequest, "invalid push end")
		return
	}

	// Signal local processing handler if this is a processing+ push
	if pushEnd := mistTrigger.GetPushEnd(); pushEnd != nil {
		if !strings.HasPrefix(pushEnd.GetStreamName(), "processing+") {
			control.NoteDVRWriterEndedAt(pushEnd.GetStreamName(), time.UnixMilli(mistTrigger.GetTriggerUnixMillis()), pushEnd.GetTargetUriBefore(), pushEnd.GetTargetUriAfter())
		}
		if strings.HasPrefix(pushEnd.GetStreamName(), "processing+") {
			SignalProcessingPushEnd(ProcessingPushEndEvent{
				StreamName:   pushEnd.GetStreamName(),
				PushID:       pushEnd.GetPushId(),
				TargetBefore: pushEnd.GetTargetUriBefore(),
				TargetAfter:  pushEnd.GetTargetUriAfter(),
				LogMessages:  pushEnd.GetLogMessages(),
				PushStatus:   pushEnd.GetPushStatus(),
			})
		}
		if report, managed := control.ResolveRestreamTarget(pushEnd.GetStreamName(), pushEnd.GetPushId(), pushEnd.GetTargetUriBefore(), pushEnd.GetTargetUriAfter()); managed {
			parsed := mist.ParsePushEndStatus(pushEnd.GetPushStatus())
			report.MistPushId = pushEnd.GetPushId()
			report.EndedAtMs = time.Now().UnixMilli()
			report.DurationMs = parsed.DurationMS
			report.BytesSent = parsed.BytesSent
			report.BytesObserved = parsed.BytesObserved
			if parsed.DurationMS > 0 {
				report.StartedAtMs = report.EndedAtMs - parsed.DurationMS
			}
			report.State, report.Reason, report.SanitizedMessage = restreamPushEndOutcome(parsed)
			tenantID := report.GetTenantId()
			sanitized := &ipcpb.MistTrigger{
				TriggerType: string(mist.TriggerRestreamStatusFinal), NodeId: getNodeID(), Timestamp: report.EndedAtMs,
				TenantId: &tenantID, StreamId: &report.StreamId,
				TriggerPayload: &ipcpb.MistTrigger_RestreamStatus{RestreamStatus: report},
			}
			sourceEventID, identityErr := stampDurableIdentity(string(mist.TriggerRestreamStatusFinal), body, sanitized)
			if identityErr != nil {
				respondDurableEnqueueError(c, logger, string(mist.TriggerRestreamStatusFinal), sourceEventID, identityErr)
				return
			}
			report.SourceEventId = sourceEventID
			if durableErr := sendDurableMistTrigger(sanitized); durableErr != nil {
				respondDurableEnqueueError(c, logger, string(mist.TriggerRestreamStatusFinal), sourceEventID, durableErr)
				return
			}
			incMistWebhook("PUSH_END", "durably_enqueued_sanitized")
			c.String(http.StatusOK, "OK")
			return
		}
		if control.IsExternalRestreamURI(pushEnd.GetTargetUriBefore()) || control.IsExternalRestreamURI(pushEnd.GetTargetUriAfter()) {
			incMistWebhook("PUSH_END", "unmapped_restream")
			logger.WithFields(logging.Fields{"stream_name": pushEnd.GetStreamName(), "push_id": pushEnd.GetPushId()}).
				Error("Refusing to persist an unmapped restream PUSH_END")
			c.String(http.StatusServiceUnavailable, "restream identity unavailable")
			return
		}
	}

	// Durably persist before responding to Mist; forwarder drains the WAL
	// and waits for Foghorn's MistTriggerAck (ack-after-Kafka).
	sourceEventID, err := forwardDurable(string(mist.TriggerPushEnd), body, mistTrigger)
	if err != nil {
		respondDurableEnqueueError(c, logger, "PUSH_END", sourceEventID, err)
		return
	} else {
		incMistWebhook("PUSH_END", "durably_enqueued")
	}

	c.String(http.StatusOK, "OK")
}

func restreamPushEndOutcome(parsed mist.PushEndStatus) (ipcpb.RestreamState, ipcpb.RestreamReason, string) {
	if parsed.ReasonCode == "media_selection_failed" {
		return ipcpb.RestreamState_RESTREAM_STATE_FAILED, ipcpb.RestreamReason_RESTREAM_REASON_MEDIA_SELECTION_FAILED,
			"no compatible video and audio tracks for this destination"
	}
	if parsed.Succeeded {
		return ipcpb.RestreamState_RESTREAM_STATE_IDLE, ipcpb.RestreamReason_RESTREAM_REASON_COMPLETED, ""
	}
	return ipcpb.RestreamState_RESTREAM_STATE_FAILED, ipcpb.RestreamReason_RESTREAM_REASON_PROCESS_ERROR,
		"restream push failed"
}

// HandlePushInputClose handles PUSH_INPUT_CLOSE webhook.
// Non-blocking: this is the publisher-source-disconnected edge Foghorn's
// admission state machine uses to flip source_active=false on the owner
// entry. Forward durable like PUSH_END so the signal survives transient
// Foghorn outages.
func HandlePushInputClose(c *gin.Context) {
	incMistWebhook("PUSH_INPUT_CLOSE", "received")
	if metrics != nil {
		metrics.InfrastructureEvents.WithLabelValues("push_input_close").Inc()
	}

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		respondFinalTriggerReadError(c, logger, "PUSH_INPUT_CLOSE", err)
		return
	}

	mistTrigger, err := mist.ParseTriggerToProtobufWithHeaders(mist.TriggerPushInputClose, body, c.Request.Header, getNodeID(), logger)
	if err != nil {
		incMistWebhook("PUSH_INPUT_CLOSE", "parse_error")
		logger.WithFields(logging.Fields{"error": err}).Error("Failed to parse PUSH_INPUT_CLOSE trigger")
		sourceEventID, walErr := forwardDurableParseFailure(string(mist.TriggerPushInputClose), body, c.Request.Header, err)
		if walErr != nil {
			respondDurableEnqueueError(c, logger, "PUSH_INPUT_CLOSE", sourceEventID, walErr)
			return
		}
		incMistWebhook("PUSH_INPUT_CLOSE", "durably_enqueued_parse_error")
		c.String(http.StatusOK, "OK")
		return
	}

	// Capture Mist's event identity (trigger UUID + event time) so Foghorn can fence a
	// delayed close against ingest-session PID reuse; the connector PID is already in the
	// payload. The trigger UUID is REQUIRED — it is the WAL dedup key that keeps two
	// identical-body closes under a reused PID distinct, so a close without it is malformed
	// and fails closed (Mist supplies it on every trigger, so this cannot wedge a real close).
	pic := mistTrigger.GetPushInputClose()
	if pic != nil && !strings.HasPrefix(pic.GetStreamName(), "processing+") && pic.GetTriggerUuid() == "" {
		incMistWebhook("PUSH_INPUT_CLOSE", "missing_trigger_uuid")
		logger.WithField("stream_name", pic.GetStreamName()).
			Error("PUSH_INPUT_CLOSE missing X-Trigger-UUID; failing closed (malformed/non-Mist)")
		c.String(http.StatusBadRequest, "missing trigger identity")
		return
	}

	sourceEventID, err := forwardDurable(string(mist.TriggerPushInputClose), body, mistTrigger)
	if err != nil {
		respondDurableEnqueueError(c, logger, "PUSH_INPUT_CLOSE", sourceEventID, err)
		return
	}
	if pic != nil {
		if err := control.MarkAdmittedIngestGenerationEnded(pic.GetStreamName(), pic.GetPid()); err != nil {
			logger.WithError(err).WithField("stream_name", pic.GetStreamName()).Error("Failed to persist ended ingest-generation tombstone")
			c.String(http.StatusServiceUnavailable, "failed to persist generation fence")
			return
		}
	}
	incMistWebhook("PUSH_INPUT_CLOSE", "durably_enqueued")
	c.String(http.StatusOK, "OK")
}

// HandlePushOutStart handles PUSH_OUT_START webhook
// This is a blocking trigger - validates and routes outbound pushes
func HandlePushOutStart(c *gin.Context) {
	incMistWebhook("PUSH_OUT_START", "received")
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		incMistWebhook("PUSH_OUT_START", "read_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to read PUSH_OUT_START body")
		c.String(http.StatusInternalServerError, "trigger body unavailable")
		return
	}

	logger.WithFields(logging.Fields{
		"trigger_type": "PUSH_OUT_START",
		"payload_size": len(body),
	}).Debug("Forwarding PUSH_OUT_START trigger to Foghorn via gRPC")

	// Parse raw webhook data directly
	mistTrigger, err := mist.ParseTriggerToProtobufWithHeaders(mist.TriggerPushOutStart, body, c.Request.Header, getNodeID(), logger)
	if err != nil {
		incMistWebhook("PUSH_OUT_START", "parse_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to parse PUSH_OUT_START trigger")
		c.String(http.StatusBadRequest, "invalid trigger payload")
		return
	}

	// Forward trigger to Foghorn via gRPC and get response
	if pushStart := mistTrigger.GetPushOutStart(); pushStart != nil {
		// The desired-set reconciliation already authorized this exact output.
		// The trigger precedes its connection, so the target reports pushing only
		// once the output sends media.
		if control.HandleRestreamPushOutStart(c.Request.Context(), pushStart.GetStreamName(), pushStart.GetPushTarget(), logger) {
			incMistWebhook("PUSH_OUT_START", "success")
			respondMistAction(c, http.StatusOK, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_KEEP, "", "")
			return
		}
		if control.IsExternalRestreamURI(pushStart.GetPushTarget()) {
			incMistWebhook("PUSH_OUT_START", "unmapped_restream")
			logger.WithField("stream_name", pushStart.GetStreamName()).Error("Refusing an unmapped external PUSH_OUT_START")
			respondMistAction(c, http.StatusOK, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY, "", "")
			return
		}
	}
	result, err := sendMistTrigger(mistTriggerForwardContext(c.Request.Context(), mistTrigger), mistTrigger, logger)
	if err != nil {
		incMistWebhook("PUSH_OUT_START", "forward_error")
		logger.WithFields(logging.Fields{
			"error":      err,
			"error_code": result.ErrorCode.String(),
		}).Error("Failed to forward PUSH_OUT_START to Foghorn")
		c.String(http.StatusServiceUnavailable, "trigger handler unavailable")
		return
	}

	if result.Abort {
		incMistWebhook("PUSH_OUT_START", "aborted")
		logger.WithFields(logging.Fields{
			"error_code": result.ErrorCode.String(),
		}).Info("PUSH_OUT_START aborted by Foghorn")
		respondMistResult(c, result, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY)
		return
	}

	logger.Info("PUSH_OUT_START approved by Foghorn")
	incMistWebhook("PUSH_OUT_START", "success")

	// Return Foghorn's response to MistServer
	respondMistResult(c, result, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_KEEP)
}

// HandleStreamBuffer handles STREAM_BUFFER webhook
// This is a non-blocking trigger that monitors stream buffer state and health
func HandleStreamBuffer(c *gin.Context) {
	incMistWebhook("STREAM_BUFFER", "received")
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		incMistWebhook("STREAM_BUFFER", "read_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to read STREAM_BUFFER body")
		c.String(http.StatusOK, "OK")
		return
	}

	logger.WithFields(logging.Fields{
		"trigger_type": "STREAM_BUFFER",
		"payload_size": len(body),
	}).Debug("Forwarding STREAM_BUFFER trigger to Foghorn via gRPC")

	// Parse raw webhook data to protobuf
	mistTrigger, err := mist.ParseTriggerToProtobufWithHeaders(mist.TriggerStreamBuffer, body, c.Request.Header, getNodeID(), logger)
	if err != nil {
		incMistWebhook("STREAM_BUFFER", "parse_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to parse STREAM_BUFFER trigger")
		c.String(http.StatusOK, "OK")
		return
	}

	// Enrich with Helmsman-specific metrics
	if sb := mistTrigger.GetStreamBuffer(); sb != nil {
		enrichStreamBufferTrigger(sb)
		// Recorded before forwarding so a periodic report can repair the
		// session even when this edge never reaches Foghorn.
		bufferpids.Remember(sb.GetStreamName(), sb.GetBufferPid(), time.Now())
	}

	// Forward enriched trigger to Foghorn via gRPC (non-blocking)
	_, err = sendMistTrigger(mistTriggerForwardContext(c.Request.Context(), mistTrigger), mistTrigger, logger)
	if err != nil {
		incMistWebhook("STREAM_BUFFER", "forward_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to forward STREAM_BUFFER to Foghorn")
	} else {
		incMistWebhook("STREAM_BUFFER", "success")
	}

	c.String(http.StatusOK, "OK")
}

// HandleStreamEnd handles STREAM_END webhook
// This is a non-blocking trigger that reports stream end metrics
func HandleStreamEnd(c *gin.Context) {
	incMistWebhook("STREAM_END", "received")
	// Track infrastructure event
	if metrics != nil {
		metrics.InfrastructureEvents.WithLabelValues("stream_end").Inc()
	}

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		respondFinalTriggerReadError(c, logger, "STREAM_END", err)
		return
	}

	logger.WithFields(logging.Fields{
		"trigger_type": "STREAM_END",
		"payload_size": len(body),
	}).Debug("Forwarding STREAM_END trigger to Foghorn via gRPC")

	// Parse raw webhook data directly
	mistTrigger, err := mist.ParseTriggerToProtobufWithHeaders(mist.TriggerStreamEnd, body, c.Request.Header, getNodeID(), logger)
	if err != nil {
		incMistWebhook("STREAM_END", "parse_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to parse STREAM_END trigger")
		sourceEventID, walErr := forwardDurableParseFailure(string(mist.TriggerStreamEnd), body, c.Request.Header, err)
		if walErr != nil {
			respondDurableEnqueueError(c, logger, "STREAM_END", sourceEventID, walErr)
			return
		}
		incMistWebhook("STREAM_END", "durably_enqueued_parse_error")
		c.String(http.StatusOK, "OK")
		return
	}

	// Release the primary disk lease established at STREAM_SOURCE. Mist will
	// no longer read this file; cleanup may proceed (subject to any viewer
	// lease still pinning the path for ongoing playback).
	if se := mistTrigger.GetStreamEnd(); se != nil {
		releaseSourceLeaseForStream(se.GetStreamName())
	}

	// Durably persist before responding to Mist; forwarder drains the WAL
	// and waits for Foghorn's MistTriggerAck (ack-after-Kafka).
	sourceEventID, err := forwardDurable(string(mist.TriggerStreamEnd), body, mistTrigger)
	if err != nil {
		respondDurableEnqueueError(c, logger, "STREAM_END", sourceEventID, err)
		return
	} else {
		incMistWebhook("STREAM_END", "durably_enqueued")
	}

	c.String(http.StatusOK, "OK")
}

// HandleUserNew handles USER_NEW webhook
// This is a blocking trigger that validates new viewer connections
func HandleUserNew(c *gin.Context) {
	incMistWebhook("USER_NEW", "received")

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		incMistWebhook("USER_NEW", "read_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to read USER_NEW body")
		c.String(http.StatusInternalServerError, "trigger body unavailable")
		return
	}

	logger.WithFields(logging.Fields{
		"trigger_type": "USER_NEW",
		"payload_size": len(body),
	}).Debug("Forwarding USER_NEW trigger to Foghorn via gRPC")

	// Parse raw webhook data directly
	mistTrigger, err := mist.ParseTriggerToProtobufWithHeaders(mist.TriggerUserNew, body, c.Request.Header, getNodeID(), logger)
	if err != nil {
		incMistWebhook("USER_NEW", "parse_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to parse USER_NEW trigger")
		c.String(http.StatusBadRequest, "invalid trigger payload")
		return
	}

	rememberProcessingRead(mistTrigger.GetViewerConnect())

	if viewerConnect := mistTrigger.GetViewerConnect(); viewerConnect != nil && !mist.IsPlaybackViewerRequest(viewerConnect.GetConnector(), viewerConnect.GetRequestUrl()) {
		incMistWebhook("USER_NEW", "ignored_non_viewer")
		logger.WithFields(logging.Fields{
			"connector":     viewerConnect.GetConnector(),
			"stream_name":   viewerConnect.GetStreamName(),
			"session_id":    viewerConnect.GetSessionId(),
			"trigger_type":  "USER_NEW",
			"connection_ip": viewerConnect.GetHost(),
		}).Debug("Ignoring non-viewer USER_NEW connector")
		c.String(http.StatusOK, "true")
		return
	}

	// Track infrastructure event
	if metrics != nil {
		metrics.InfrastructureEvents.WithLabelValues("user_connected").Inc()
	}

	viewer := mistTrigger.GetViewerConnect()
	if viewer != nil && playbackGrants != nil {
		// A session this edge invalidated because it failed a newer grant:
		// the grant is Foghorn's latest word on it, so the re-run is refused
		// here.
		if refusal, refused := playbackGrants.Refused(viewer.GetSessionId()); refused {
			incMistWebhook("USER_NEW", "refused_on_grant")
			logger.WithFields(logging.Fields{
				"session_id": viewer.GetSessionId(), "stream_name": viewer.GetStreamName(), "reason": refusal.Reason, "kid": refusal.Kid,
			}).Info("USER_NEW refused: session failed its stream's updated playback grant")
			respondMistAction(c, http.StatusOK, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY, "refused", "false")
			return
		}
	}

	// Forward trigger to Foghorn via gRPC and get response
	result, err := sendMistTrigger(mistTriggerForwardContext(c.Request.Context(), mistTrigger), mistTrigger, logger)
	if basis := grantBasis(result, err); basis != "" && viewer != nil && playbackGrants != nil {
		// A public or JWT stream's new session is checked against the held
		// grant. Foghorn re-decides and accounts it once it can.
		decision := playbackGrants.DecideNewSession(viewer)
		if decision.Allow {
			playbackGrants.AdmitSession(viewer, true)
			acquireViewerLeaseForSession(viewer.GetSessionId(), viewer.GetStreamName())
			incMistWebhook("USER_NEW", "admitted_on_grant")
			logger.WithError(err).WithFields(logging.Fields{
				"session_id": viewer.GetSessionId(), "stream_name": viewer.GetStreamName(), "kid": decision.Kid, "grant_basis": basis, "foghorn_reason": result.GetReason(),
			}).Info("USER_NEW admitted on the playback grant")
			respondMistAction(c, http.StatusOK, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_VALUE, "", "true")
			return
		}
		logger.WithFields(logging.Fields{
			"session_id": viewer.GetSessionId(), "stream_name": viewer.GetStreamName(), "reason": decision.Reason, "kid": decision.Kid, "grant_basis": basis, "foghorn_reason": result.GetReason(),
		}).Warn("USER_NEW refused: Foghorn did not decide and the playback grant does not admit the session")
	}
	// A session Foghorn did not decide and the grant did not admit is denied
	// here, so the answer never depends on the trigger's on-fail setting in
	// Mist; the viewer's player retries.
	if err != nil {
		incMistWebhook("USER_NEW", "forward_error")
		logger.WithError(err).Error("USER_NEW denied: Foghorn did not answer it")
		respondMistAction(c, http.StatusOK, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY, "foghorn_unanswered", "false")
		return
	}
	if result == nil {
		incMistWebhook("USER_NEW", "missing_result")
		logger.Error("USER_NEW denied: Foghorn returned no result")
		respondMistAction(c, http.StatusOK, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY, "foghorn_unanswered", "false")
		return
	}
	// Foghorn could not decide (an internal fault, a timeout, or use-grant the
	// grant did not admit): the session is denied here as well.
	if result.Action == ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_GRANT || (result.Abort &&
		(result.ErrorCode == ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL || result.ErrorCode == ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT)) {
		incMistWebhook("USER_NEW", "undecided")
		reason := "use_grant_refused"
		if result.Action != ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_GRANT {
			reason = strings.ToLower(strings.TrimPrefix(result.ErrorCode.String(), "INGEST_ERROR_"))
		}
		logger.WithField("reason", reason).Warn("USER_NEW denied: Foghorn could not decide it")
		if viewer != nil && playbackGrants != nil {
			playbackGrants.ForgetSession(viewer)
		}
		respondMistAction(c, http.StatusOK, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY, reason, "false")
		return
	}

	if result.Abort {
		incMistWebhook("USER_NEW", "aborted")
		logger.WithFields(logging.Fields{
			"response":   result.Response,
			"error_code": result.ErrorCode.String(),
		}).Info("USER_NEW denied by Foghorn")
		if viewer != nil && playbackGrants != nil {
			playbackGrants.ForgetSession(viewer)
			if foghornDecided(result) {
				playbackGrants.FoghornDecided(viewer.GetStreamName())
			}
		}
		respondMistResult(c, result, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY)
		return
	}
	if viewer != nil && playbackGrants != nil {
		if strings.TrimSpace(result.Response) == "true" {
			playbackGrants.AdmitSession(viewer, false)
		} else {
			playbackGrants.ForgetSession(viewer)
		}
		// After this session's own answer is recorded, so its re-run is not
		// handed back a second time.
		if foghornDecided(result) {
			playbackGrants.FoghornDecided(viewer.GetStreamName())
		}
	}

	logger.WithFields(logging.Fields{
		"response": result.Response,
	}).Info("USER_NEW approved by Foghorn")
	incMistWebhook("USER_NEW", "success")

	// Acquire a viewer (heat) lease. Source protection is owned by the
	// SourceLease installed at STREAM_SOURCE; viewer leases only bump heat
	// and accounting and do NOT touch segment ActiveViews. Idempotent for
	// session_id refires (auth invalidation, reconnect).
	if mt := mistTrigger.GetViewerConnect(); mt != nil {
		acquireViewerLeaseForSession(mt.GetSessionId(), mt.GetStreamName())
	}

	// Return Foghorn's response to MistServer
	respondMistResult(c, result, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY)
}

// HandleUserEnd handles USER_END webhook
// This is a non-blocking trigger that reports viewer disconnection metrics
func HandleUserEnd(c *gin.Context) {
	incMistWebhook("USER_END", "received")
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		respondFinalTriggerReadError(c, logger, "USER_END", err)
		return
	}

	logger.WithFields(logging.Fields{
		"trigger_type": "USER_END",
		"payload_size": len(body),
	}).Debug("Forwarding USER_END trigger to Foghorn via gRPC")

	// Parse raw webhook data directly
	mistTrigger, err := mist.ParseTriggerToProtobufWithHeaders(mist.TriggerUserEnd, body, c.Request.Header, getNodeID(), logger)
	if err != nil {
		incMistWebhook("USER_END", "parse_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to parse USER_END trigger")
		sourceEventID, walErr := forwardDurableParseFailure(string(mist.TriggerUserEnd), body, c.Request.Header, err)
		if walErr != nil {
			respondDurableEnqueueError(c, logger, "USER_END", sourceEventID, walErr)
			return
		}
		incMistWebhook("USER_END", "durably_enqueued_parse_error")
		c.String(http.StatusOK, "OK")
		return
	}

	forgetProcessingRead(mistTrigger.GetViewerDisconnect())

	if viewerDisconnect := mistTrigger.GetViewerDisconnect(); viewerDisconnect != nil && !mist.IsPlaybackViewerDisconnect(viewerDisconnect.GetConnector()) {
		incMistWebhook("USER_END", "ignored_non_viewer")
		logger.WithFields(logging.Fields{
			"connector":     viewerDisconnect.GetConnector(),
			"stream_name":   viewerDisconnect.GetStreamName(),
			"session_id":    viewerDisconnect.GetSessionId(),
			"trigger_type":  "USER_END",
			"connection_ip": viewerDisconnect.GetHost(),
		}).Debug("Ignoring non-viewer USER_END connector")
		c.String(http.StatusOK, "OK")
		return
	}

	// Release the viewer lease. Source protection (and Mist's actual file
	// handle) survives until STREAM_END.
	if vd := mistTrigger.GetViewerDisconnect(); vd != nil {
		if tracker := leases.GlobalTracker(); tracker != nil {
			tracker.ReleaseViewer(vd.GetSessionId())
		}
		if playbackGrants != nil {
			playbackGrants.EndSession(vd.GetSessionId())
		}
	}

	// Durably persist before responding to Mist; forwarder drains the WAL
	// and waits for Foghorn's MistTriggerAck (ack-after-Kafka).
	sourceEventID, err := forwardDurable(string(mist.TriggerUserEnd), body, mistTrigger)
	if err != nil {
		respondDurableEnqueueError(c, logger, "USER_END", sourceEventID, err)
		return
	} else {
		incMistWebhook("USER_END", "durably_enqueued")
	}

	c.String(http.StatusOK, "OK")
}

// HandleLiveTrackList handles LIVE_TRACK_LIST webhook
// Payload: stream name, track list (JSON)
func HandleLiveTrackList(c *gin.Context) {
	incMistWebhook("LIVE_TRACK_LIST", "received")
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		incMistWebhook("LIVE_TRACK_LIST", "read_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to read LIVE_TRACK_LIST body")
		c.String(http.StatusOK, "OK")
		return
	}

	logger.WithFields(logging.Fields{
		"trigger_type": "LIVE_TRACK_LIST",
		"payload_size": len(body),
	}).Debug("Forwarding LIVE_TRACK_LIST trigger to Foghorn via gRPC")

	// Parse raw webhook data directly
	mistTrigger, err := mist.ParseTriggerToProtobufWithHeaders(mist.TriggerLiveTrackList, body, c.Request.Header, getNodeID(), logger)
	if err != nil {
		incMistWebhook("LIVE_TRACK_LIST", "parse_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to parse LIVE_TRACK_LIST trigger")
		c.String(http.StatusOK, "OK")
		return
	}

	// Enrich with track list specific metrics
	if tp := mistTrigger.GetTrackList(); tp != nil {
		enrichLiveTrackListTrigger(tp)
	}

	// Forward trigger to Foghorn via gRPC (non-blocking)
	_, err = control.SendMistTrigger(mistTrigger, logger)
	if err != nil {
		incMistWebhook("LIVE_TRACK_LIST", "forward_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to forward LIVE_TRACK_LIST to Foghorn")
	} else {
		incMistWebhook("LIVE_TRACK_LIST", "success")
	}

	c.String(http.StatusOK, "OK")
}

// HandleRecordingEnd handles the RECORDING_END webhook. MistServer payload
// fields: stream name, path to file, output protocol name, bytes written,
// seconds writing took, unix start time, unix end time, media duration (ms).
func HandleRecordingEnd(c *gin.Context) {
	incMistWebhook("RECORDING_END", "received")
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		respondFinalTriggerReadError(c, logger, "RECORDING_END", err)
		return
	}

	logger.WithFields(logging.Fields{
		"trigger_type": "RECORDING_END",
		"payload_size": len(body),
	}).Debug("Forwarding RECORDING_END trigger to Foghorn via gRPC")

	// Parse raw webhook data directly
	mistTrigger, err := mist.ParseTriggerToProtobufWithHeaders(mist.TriggerRecordingEnd, body, c.Request.Header, getNodeID(), logger)
	if err != nil {
		incMistWebhook("RECORDING_END", "parse_error")
		logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to parse RECORDING_END trigger")
		sourceEventID, walErr := forwardDurableParseFailure(string(mist.TriggerRecordingEnd), body, c.Request.Header, err)
		if walErr != nil {
			respondDurableEnqueueError(c, logger, "RECORDING_END", sourceEventID, walErr)
			return
		}
		incMistWebhook("RECORDING_END", "durably_enqueued_parse_error")
		c.String(http.StatusOK, "OK")
		return
	}

	if rec := mistTrigger.GetRecordingComplete(); rec != nil {
		if strings.HasPrefix(rec.GetStreamName(), "processing+") {
			SignalProcessingRecordingEnd(processingRecordingEndEvent(rec))
		} else {
			control.NoteDVRWriterEndedAt(rec.GetStreamName(), time.UnixMilli(mistTrigger.GetTriggerUnixMillis()), rec.GetFilePath())
		}
	}

	// Durably persist before responding to Mist; forwarder drains the WAL
	// and waits for Foghorn's MistTriggerAck (ack-after-Kafka).
	sourceEventID, err := forwardDurable(string(mist.TriggerRecordingEnd), body, mistTrigger)
	if err != nil {
		respondDurableEnqueueError(c, logger, "RECORDING_END", sourceEventID, err)
		return
	} else {
		incMistWebhook("RECORDING_END", "durably_enqueued")
	}

	// A recording end never starts a freeze. Every clip is a processing output,
	// and its RECORDING_END arrives before Foghorn has committed the completed
	// result that records this node's copy, so a freeze asked here would be
	// refused. Foghorn dispatches the first freeze after that commit.
	TriggerStorageCheck()

	c.String(http.StatusOK, "OK")
}

func processingRecordingEndEvent(rec *ipcpb.RecordingCompleteTrigger) ProcessingRecordingEndEvent {
	return ProcessingRecordingEndEvent{
		StreamName:      rec.GetStreamName(),
		FilePath:        rec.GetFilePath(),
		OutputProtocol:  rec.GetOutputProtocol(),
		BytesWritten:    rec.GetBytesWritten(),
		SecondsWriting:  rec.GetSecondsWriting(),
		TimeStarted:     rec.GetTimeStarted(),
		TimeEnded:       rec.GetTimeEnded(),
		MediaDurationMs: rec.GetMediaDurationMs(),
		ExitReason:      rec.GetExitReason(),
		HumanExitReason: rec.GetHumanExitReason(),
		Tracks:          processingTracksFromProto(writtenRecordingTracks(rec.GetTracks())),
		FullTracks:      writtenRecordingTracks(rec.GetTracks()),
		ProcessingSpeed: rec.GetProcessingSpeed(),
	}
}

// HandleRecordingSegment handles RECORDING_SEGMENT webhook
// Used for immediate DVR segment syncing
func HandleRecordingSegment(c *gin.Context) {
	incMistWebhook("RECORDING_SEGMENT", "received")
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		respondFinalTriggerReadError(c, logger, "RECORDING_SEGMENT", err)
		return
	}

	// Parse trigger
	mistTrigger, err := mist.ParseTriggerToProtobufWithHeaders(mist.TriggerRecordingSegment, body, c.Request.Header, getNodeID(), logger)
	if err != nil {
		incMistWebhook("RECORDING_SEGMENT", "parse_error")
		logger.WithError(err).Error("Failed to parse RECORDING_SEGMENT trigger")
		sourceEventID, walErr := forwardDurableParseFailure(string(mist.TriggerRecordingSegment), body, c.Request.Header, err)
		if walErr != nil {
			respondDurableEnqueueError(c, logger, "RECORDING_SEGMENT", sourceEventID, walErr)
			return
		}
		incMistWebhook("RECORDING_SEGMENT", "durably_enqueued_parse_error")
		c.String(http.StatusOK, "OK")
		return
	}

	// Durably persist before responding to Mist; forwarder drains the WAL
	// and waits for Foghorn's MistTriggerAck (ack-after-Kafka). No goroutine
	// needed — the WAL append is sub-millisecond and the actual send runs
	// off the forwarder goroutine.
	sourceEventID, err := forwardDurable(string(mist.TriggerRecordingSegment), body, mistTrigger)
	if err != nil {
		respondDurableEnqueueError(c, logger, "RECORDING_SEGMENT", sourceEventID, err)
		return
	} else {
		incMistWebhook("RECORDING_SEGMENT", "durably_enqueued")
	}

	// Trigger immediate sync in DVR Manager
	// Note: DVR billing is storage-based (via storage_snapshot), not process-based
	if seg := mistTrigger.GetRecordingSegment(); seg != nil {
		if dvrMgr := control.GetDVRManager(); dvrMgr != nil {
			dvrMgr.HandleNewSegment(
				seg.GetStreamName(),
				seg.GetFilePath(),
			)
		}
	}
	TriggerStorageCheck()

	c.String(http.StatusOK, "OK")
}

// isMediaHealthTrack reports whether a track's buffer and jitter describe
// playback health. Only audio and video carry playable media; thumbnail
// (JPEG/PNG), metadata (JSON, thumbvtt) and subtitle tracks are sparse by
// design, so their low buffer and high jitter are normal.
func isMediaHealthTrack(trackType, codec string) bool {
	switch strings.ToLower(strings.TrimSpace(trackType)) {
	case "video", "audio":
	default:
		return false
	}
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "jpeg", "mjpeg", "png", "json", "thumbvtt", "webvtt", "vtt", "subtitle", "srt", "ttxt", "tx3g":
		return false
	}
	return true
}

// countsTowardStreamHealth mirrors Mist's getHealthJSON, which judges stream
// stability on original continuous-media tracks only. A process output (a
// transcoded rendition) arrives in its producer's delivery rhythm, whole
// segments at a time, so its jitter and buffer describe that process rather
// than the ingest.
func countsTowardStreamHealth(trackType, codec, sourceTrack string) bool {
	return sourceTrack == "" && isMediaHealthTrack(trackType, codec)
}

// enrichStreamBufferTrigger computes Helmsman-specific metrics from parsed tracks
func enrichStreamBufferTrigger(trigger *ipcpb.StreamBufferTrigger) {
	if trigger == nil {
		return
	}

	tracks := trigger.Tracks
	if tracks != nil {
		trackCount := int32(len(tracks))
		trigger.TrackCount = &trackCount
	}

	// Start with MistServer's native issues (primary source of truth)
	// e.g., "HLSnoaudio!", "VeryLowBuffer", etc.
	hasIssues := false
	var issuesDesc []string

	if mistIssues := trigger.GetMistIssues(); mistIssues != "" {
		hasIssues = true
		issuesDesc = append(issuesDesc, mistIssues)
	}

	// Optionally append Helmsman's derived analysis (supplementary diagnostics)
	for _, track := range tracks {
		if !countsTowardStreamHealth(track.GetTrackType(), track.GetCodec(), track.GetSourceTrack()) {
			continue
		}
		// Check for high jitter (>100ms is concerning)
		if track.Jitter != nil && *track.Jitter > 100 {
			hasIssues = true
			issuesDesc = append(issuesDesc, "High jitter on track "+track.TrackName)
		}
		// Check for low buffer (<50 is concerning)
		if track.Buffer != nil && *track.Buffer < 50 {
			hasIssues = true
			issuesDesc = append(issuesDesc, "Low buffer on track "+track.TrackName)
		}
	}

	// Set issue indicators
	trigger.HasIssues = &hasIssues
	if len(issuesDesc) > 0 {
		issues := strings.Join(issuesDesc, "; ")
		trigger.IssuesDescription = &issues
	}

	// Determine quality tier from tracks
	if tracks != nil {
		qualityTier := determineQualityTier(tracks)
		if qualityTier != "" {
			trigger.QualityTier = &qualityTier
		}
	}
}

// enrichLiveTrackListTrigger computes quality metrics and primary track info from tracks
func enrichLiveTrackListTrigger(trigger *ipcpb.StreamTrackListTrigger) {
	if trigger == nil || trigger.Tracks == nil {
		return
	}

	tracks := trigger.Tracks
	totalTracks := int32(len(tracks))
	trigger.TotalTracks = &totalTracks

	var videoTracks, audioTracks []*ipcpb.StreamTrack
	for _, track := range tracks {
		switch track.TrackType {
		case "video":
			videoTracks = append(videoTracks, track)
		case "audio":
			audioTracks = append(audioTracks, track)
		}
	}

	videoTrackCount := int32(len(videoTracks))
	audioTrackCount := int32(len(audioTracks))
	trigger.VideoTrackCount = &videoTrackCount
	trigger.AudioTrackCount = &audioTrackCount

	// Primary video is the same track the quality tier describes. Unknown
	// (zero) dimensions stay unset so they never read as a low resolution.
	if primary := mist.PrimaryVideoTrack(tracks); primary != nil {
		if primary.GetWidth() > 0 {
			trigger.PrimaryWidth = primary.Width
		}
		if primary.GetHeight() > 0 {
			trigger.PrimaryHeight = primary.Height
		}
		if primary.Fps != nil {
			trigger.PrimaryFps = primary.Fps
		}
		if primary.BitrateKbps != nil {
			primaryVideoBitrate := *primary.BitrateKbps
			trigger.PrimaryVideoBitrate = &primaryVideoBitrate
		}
		if primary.Codec != "" {
			trigger.PrimaryVideoCodec = &primary.Codec
		}
	}

	// Primary audio is the original track, never a transcode of it.
	if primary := mist.PrimaryAudioTrack(tracks); primary != nil {
		if primary.BitrateKbps != nil {
			primaryAudioBitrate := *primary.BitrateKbps
			trigger.PrimaryAudioBitrate = &primaryAudioBitrate
		}
		if primary.Codec != "" {
			trigger.PrimaryAudioCodec = &primary.Codec
		}
		if primary.Channels != nil {
			trigger.PrimaryAudioChannels = primary.Channels
		}
		if primary.SampleRate != nil {
			trigger.PrimaryAudioSampleRate = primary.SampleRate
		}
	}

	// Determine quality tier
	qualityTier := determineQualityTier(tracks)
	if qualityTier != "" {
		trigger.QualityTier = &qualityTier
	}
}

// determineQualityTier determines quality tier with rich format: "1080p60 H264 @ 6Mbps".
// It returns "" while the primary video's height is unknown.
func determineQualityTier(tracks []*ipcpb.StreamTrack) string {
	primaryVideo := mist.PrimaryVideoTrack(tracks)
	if primaryVideo == nil || primaryVideo.GetHeight() <= 0 {
		return ""
	}
	maxHeight := primaryVideo.GetHeight()

	// Resolution tier
	var resolution string
	if maxHeight >= 2160 {
		resolution = "2160p"
	} else if maxHeight >= 1440 {
		resolution = "1440p"
	} else if maxHeight >= 1080 {
		resolution = "1080p"
	} else if maxHeight >= 720 {
		resolution = "720p"
	} else if maxHeight >= 480 {
		resolution = "480p"
	} else {
		resolution = "SD"
	}

	// Append FPS if available (rounded to nearest integer)
	if primaryVideo.Fps != nil && *primaryVideo.Fps > 0 {
		fps := int(*primaryVideo.Fps + 0.5) // Round to nearest int
		resolution = fmt.Sprintf("%s%d", resolution, fps)
	}

	// Build rich label with available data
	parts := []string{resolution}

	// Add codec if available
	if primaryVideo.Codec != "" {
		parts = append(parts, primaryVideo.Codec)
	}

	// Add bitrate if available (prefer kbps, format nicely)
	if primaryVideo.BitrateKbps != nil && *primaryVideo.BitrateKbps > 0 {
		bitrate := *primaryVideo.BitrateKbps
		var bitrateStr string
		if bitrate >= 1000 {
			bitrateStr = fmt.Sprintf("%.1fMbps", float64(bitrate)/1000)
		} else {
			bitrateStr = fmt.Sprintf("%dkbps", bitrate)
		}
		parts = append(parts, "@", bitrateStr)
	} else if primaryVideo.BitrateBps != nil && *primaryVideo.BitrateBps > 0 {
		// Fallback to bps
		bitrate := float64(*primaryVideo.BitrateBps) / 1000 // Convert to kbps
		var bitrateStr string
		if bitrate >= 1000 {
			bitrateStr = fmt.Sprintf("%.1fMbps", bitrate/1000)
		} else {
			bitrateStr = fmt.Sprintf("%.0fkbps", bitrate)
		}
		parts = append(parts, "@", bitrateStr)
	}

	// Join parts: "1080p60 H264 @ 6.0Mbps"
	// Handle the "@" as a separator properly
	result := parts[0]
	for i := 1; i < len(parts); i++ {
		if parts[i] == "@" {
			result += " @"
		} else if i > 0 && parts[i-1] == "@" {
			result += " " + parts[i]
		} else {
			result += " " + parts[i]
		}
	}

	return result
}

// HandleProcessExit handles the PROCESS_EXIT webhook from MistServer.
// Fired every time a MistProc process exits. Routes to the active processing
// handler for the stream (if any) via the listener registry.
func HandleProcessExit(c *gin.Context) {
	incMistWebhook("PROCESS_EXIT", "received")

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		incMistWebhook("PROCESS_EXIT", "read_error")
		logger.WithError(err).Error("Failed to read PROCESS_EXIT body")
		c.String(http.StatusOK, "")
		return
	}

	evt, err := ParseProcessExitTrigger(body)
	if err != nil {
		incMistWebhook("PROCESS_EXIT", "parse_error")
		logger.WithError(err).Error("Failed to parse PROCESS_EXIT trigger")
		c.String(http.StatusOK, "")
		return
	}

	logger.WithFields(logging.Fields{
		"stream":       evt.StreamName,
		"process_type": evt.ProcessType,
		"exit_code":    evt.ExitCode,
		"status":       evt.Status,
		"reason":       evt.Reason,
	}).Info("PROCESS_EXIT received")

	RouteProcessExit(evt)
	incMistWebhook("PROCESS_EXIT", "routed")
	c.String(http.StatusOK, "")
}

// HandleLivepeerSegmentComplete handles LIVEPEER_SEGMENT_COMPLETE webhook
// This is a non-blocking trigger that reports Livepeer transcoding segment completion for billing
// Payload (15 fields):
//  0. stream name, 1. livepeer session ID, 2. segment number, 3. segment start ms,
//  4. segment duration ms, 5. source width, 6. source height, 7. input bytes,
//  8. output bytes total, 9. rendition count, 10. attempt count, 11. broadcaster URL,
//  12. turnaround ms, 13. speed factor, 14. renditions JSON
func HandleLivepeerSegmentComplete(c *gin.Context) {
	incMistWebhook("LIVEPEER_SEGMENT_COMPLETE", "received")
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		respondFinalTriggerReadError(c, logger, "LIVEPEER_SEGMENT_COMPLETE", err)
		return
	}

	payloadStr := string(body)
	params := mist.TriggerFields(body)
	if len(params) < 15 {
		parseErr := fmt.Errorf("LIVEPEER_SEGMENT_COMPLETE incomplete payload: got %d fields, want at least 15", len(params))
		incMistWebhook("LIVEPEER_SEGMENT_COMPLETE", "parse_error")
		logger.WithFields(logging.Fields{
			"payload":     payloadStr,
			"param_count": len(params),
		}).Warn("LIVEPEER_SEGMENT_COMPLETE incomplete payload")
		sourceEventID, walErr := forwardDurableParseFailure(string(mist.TriggerLivepeerSegmentComplete), body, c.Request.Header, parseErr)
		if walErr != nil {
			respondDurableEnqueueError(c, logger, "LIVEPEER_SEGMENT_COMPLETE", sourceEventID, walErr)
			return
		}
		incMistWebhook("LIVEPEER_SEGMENT_COMPLETE", "durably_enqueued_parse_error")
		c.String(http.StatusOK, "OK")
		return
	}

	streamName := mist.ProcessSourceStream(params[0])
	livepeerSessionId := params[1]
	segmentNum := params[2]
	segmentStartMs := params[3]
	durationMs := params[4]
	width := params[5]
	height := params[6]
	inputBytes := params[7]
	outputBytesTotal := params[8]
	renditionCount := params[9]
	attemptCount := params[10]
	broadcasterURL := params[11]
	turnaroundMs := params[12]
	speedFactor := params[13]
	renditionsJson := params[14]
	// Mist's Livepeer process only produces H.264 renditions and its payload
	// carries no codec; the billing dimension must not be empty or Periscope
	// quarantines the segment.
	outputCodec := "h264"

	logger.WithFields(logging.Fields{
		"trigger_type":        "LIVEPEER_SEGMENT_COMPLETE",
		"stream_name":         streamName,
		"livepeer_session_id": livepeerSessionId,
		"segment_num":         segmentNum,
		"duration_ms":         durationMs,
		"resolution":          width + "x" + height,
		"rendition_count":     renditionCount,
		"turnaround_ms":       turnaroundMs,
		"speed_factor":        speedFactor,
	}).Info("Livepeer segment transcoded")

	if metrics != nil {
		metrics.InfrastructureEvents.WithLabelValues("livepeer_segment_complete").Inc()
	}

	durationMsInt, _ := strconv.ParseInt(durationMs, 10, 64)
	segmentNumInt, _ := strconv.Atoi(segmentNum)
	segmentStartMsInt, _ := strconv.ParseInt(segmentStartMs, 10, 64)
	widthInt, _ := strconv.Atoi(width)
	heightInt, _ := strconv.Atoi(height)
	inputBytesInt, _ := strconv.ParseInt(inputBytes, 10, 64)
	outputBytesTotalInt, _ := strconv.ParseInt(outputBytesTotal, 10, 64)
	renditionCountInt, _ := strconv.Atoi(renditionCount)
	attemptCountInt, _ := strconv.Atoi(attemptCount)
	turnaroundMsInt, _ := strconv.ParseInt(turnaroundMs, 10, 64)
	speedFactorFloat, _ := strconv.ParseFloat(speedFactor, 64)
	RouteLivepeerSegmentComplete(LivepeerSegmentCompleteEvent{
		StreamName:        streamName,
		LivepeerSessionID: livepeerSessionId,
		SegmentNumber:     segmentNumInt,
		RenditionCount:    renditionCountInt,
		TurnaroundMs:      turnaroundMsInt,
		SpeedFactor:       speedFactorFloat,
	})

	// The event names no tenant: the node's own tenant is not the stream owner, and Foghorn bills
	// the owner it resolves from the stream.
	billingEvent := &ipcpb.ProcessBillingEvent{
		NodeId:            nodeName,
		StreamName:        streamName,
		ProcessType:       "Livepeer",
		DurationMs:        durationMsInt,
		Timestamp:         time.Now().Unix(),
		OutputCodec:       stringPtr(outputCodec),
		TrackType:         stringPtr("video"),
		LivepeerSessionId: stringPtr(livepeerSessionId),
		SegmentNumber:     int32Ptr(safeInt32(segmentNumInt)),
		SegmentStartMs:    int64Ptr(segmentStartMsInt),
		Width:             int32Ptr(safeInt32(widthInt)),
		Height:            int32Ptr(safeInt32(heightInt)),
		InputBytes:        int64Ptr(inputBytesInt),
		OutputBytesTotal:  int64Ptr(outputBytesTotalInt),
		RenditionCount:    int32Ptr(safeInt32(renditionCountInt)),
		AttemptCount:      int32Ptr(safeInt32(attemptCountInt)),
		BroadcasterUrl:    stringPtr(broadcasterURL),
		TurnaroundMs:      int64Ptr(turnaroundMsInt),
		SpeedFactor:       float64Ptr(speedFactorFloat),
		RenditionsJson:    stringPtr(renditionsJson),
	}

	// Build canonical MistTrigger so Foghorn's durable-ack dispatch matches
	// on trigger_type = LIVEPEER_SEGMENT_COMPLETE. The forwardDurable
	// helper stamps the stable source_event_id on RequestId and the
	// deterministic typed UUID on EventId.
	billingTrigger := &ipcpb.MistTrigger{
		TriggerType: string(mist.TriggerLivepeerSegmentComplete),
		NodeId:      control.GetCurrentNodeID(),
		Timestamp:   time.Now().UnixMilli(),
		Blocking:    false,
		TriggerPayload: &ipcpb.MistTrigger_ProcessBilling{
			ProcessBilling: billingEvent,
		},
	}
	sourceEventID, err := forwardDurable(string(mist.TriggerLivepeerSegmentComplete), body, billingTrigger)
	if err != nil {
		respondDurableEnqueueError(c, logger, "LIVEPEER_SEGMENT_COMPLETE", sourceEventID, err)
		return
	} else {
		incMistWebhook("LIVEPEER_SEGMENT_COMPLETE", "durably_enqueued")
	}

	c.String(http.StatusOK, "OK")
}

// HandleProcessAVSegmentComplete handles PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE webhook
// This is a non-blocking trigger that reports MistProcAV transcoding progress for billing
// Fires every 5 seconds during operation AND once on exit (is_final=1)
// Payload (31 fields):
//  0. stream name, 1. track type, 2. seconds since last, 3. input frames cumulative,
//  4. output frames cumulative, 5. input frames delta, 6. output frames delta,
//  7. input bytes delta, 8. output bytes delta, 9. decode us/frame, 10. transform us/frame,
//  11. encode us/frame, 12. input codec, 13. output codec, 14. input width, 15. input height,
//  16. output width, 17. output height, 18. input fpks, 19. output fps, 20. sample rate,
//  21. channels, 22. source timestamp ms, 23. sink timestamp ms, 24. source advanced ms,
//  25. sink advanced ms, 26. rtf in, 27. rtf out, 28. pipeline lag ms, 29. output bitrate bps,
//  30. is_final
func HandleProcessAVSegmentComplete(c *gin.Context) {
	incMistWebhook("PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE", "received")
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		respondFinalTriggerReadError(c, logger, "PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE", err)
		return
	}

	payloadStr := string(body)
	params := mist.TriggerFields(body)
	if len(params) < 31 {
		parseErr := fmt.Errorf("PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE incomplete payload: got %d fields, want at least 31", len(params))
		incMistWebhook("PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE", "parse_error")
		logger.WithFields(logging.Fields{
			"payload":     payloadStr,
			"param_count": len(params),
		}).Warn("PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE incomplete payload")
		sourceEventID, walErr := forwardDurableParseFailure(string(mist.TriggerProcessAVSegmentComplete), body, c.Request.Header, parseErr)
		if walErr != nil {
			respondDurableEnqueueError(c, logger, "PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE", sourceEventID, walErr)
			return
		}
		incMistWebhook("PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE", "durably_enqueued_parse_error")
		c.String(http.StatusOK, "OK")
		return
	}

	streamName := params[0]
	secondsSinceLast := params[2]
	inputFrames := params[3]
	outputFrames := params[4]
	inputFramesDelta := params[5]
	outputFramesDelta := params[6]
	inputBytesDelta := params[7]
	outputBytesDelta := params[8]
	decodeUs := params[9]
	transformUs := params[10]
	encodeUs := params[11]
	// MistProcAV reports FFmpeg encoder names (libx264, h264_nvenc); billing
	// selectors and analytics key on the codec.
	inputCodec := mist.CanonicalCodecName(params[12])
	outputCodec := mist.CanonicalCodecName(params[13])
	trackType := processAVTrackType(params[1], outputCodec)
	inputWidth := params[14]
	inputHeight := params[15]
	outputWidth := params[16]
	outputHeight := params[17]
	inputFpks := params[18]
	outputFps := params[19]
	sampleRate := params[20]
	channels := params[21]
	sourceTimestampMs := params[22]
	sinkTimestampMs := params[23]
	sourceAdvancedMs := params[24]
	sinkAdvancedMs := params[25]
	rtfIn := params[26]
	rtfOut := params[27]
	pipelineLagMs := params[28]
	outputBitrateBps := params[29]
	isFinal := params[30]

	segmentFields := logging.Fields{
		"trigger_type":       "PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE",
		"stream_name":        streamName,
		"track_type":         trackType,
		"seconds_since_last": secondsSinceLast,
		"input_codec":        inputCodec,
		"output_codec":       outputCodec,
		"resolution_in":      inputWidth + "x" + inputHeight,
		"resolution_out":     outputWidth + "x" + outputHeight,
		"rtf_out":            rtfOut,
		"is_final":           isFinal,
	}

	if metrics != nil {
		if isFinal == "1" {
			metrics.InfrastructureEvents.WithLabelValues("process_av_complete").Inc()
		} else {
			metrics.InfrastructureEvents.WithLabelValues("process_av_segment").Inc()
		}
	}

	secondsSinceLastInt, _ := strconv.ParseInt(secondsSinceLast, 10, 64)
	inputFramesInt, _ := strconv.ParseInt(inputFrames, 10, 64)
	outputFramesInt, _ := strconv.ParseInt(outputFrames, 10, 64)
	inputFramesDeltaInt, _ := strconv.ParseInt(inputFramesDelta, 10, 64)
	outputFramesDeltaInt, _ := strconv.ParseInt(outputFramesDelta, 10, 64)
	inputBytesDeltaInt, _ := strconv.ParseInt(inputBytesDelta, 10, 64)
	outputBytesDeltaInt, _ := strconv.ParseInt(outputBytesDelta, 10, 64)
	decodeUsInt, _ := strconv.ParseInt(decodeUs, 10, 64)
	transformUsInt, _ := strconv.ParseInt(transformUs, 10, 64)
	encodeUsInt, _ := strconv.ParseInt(encodeUs, 10, 64)
	inputWidthInt, _ := strconv.Atoi(inputWidth)
	inputHeightInt, _ := strconv.Atoi(inputHeight)
	outputWidthInt, _ := strconv.Atoi(outputWidth)
	outputHeightInt, _ := strconv.Atoi(outputHeight)
	inputFpksInt, _ := strconv.Atoi(inputFpks)
	outputFpsFloat, _ := strconv.ParseFloat(outputFps, 64)
	sampleRateInt, _ := strconv.Atoi(sampleRate)
	channelsInt, _ := strconv.Atoi(channels)
	sourceTimestampMsInt, _ := strconv.ParseInt(sourceTimestampMs, 10, 64)
	sinkTimestampMsInt, _ := strconv.ParseInt(sinkTimestampMs, 10, 64)
	sourceAdvancedMsInt, _ := strconv.ParseInt(sourceAdvancedMs, 10, 64)
	sinkAdvancedMsInt, _ := strconv.ParseInt(sinkAdvancedMs, 10, 64)
	rtfInFloat, _ := strconv.ParseFloat(rtfIn, 64)
	rtfOutFloat, _ := strconv.ParseFloat(rtfOut, 64)
	pipelineLagMsInt, _ := strconv.ParseInt(pipelineLagMs, 10, 64)
	outputBitrateBpsInt, _ := strconv.ParseInt(outputBitrateBps, 10, 64)
	isFinalBool := isFinal == "1"
	RouteProcessAVSegmentComplete(ProcessAVSegmentCompleteEvent{
		StreamName:   streamName,
		TrackType:    trackType,
		OutputCodec:  outputCodec,
		OutputWidth:  outputWidthInt,
		OutputHeight: outputHeightInt,
		OutputFrames: outputFramesInt,
		SinkMs:       sinkTimestampMsInt,
		IsFinal:      isFinalBool,
	})

	durationMs := secondsSinceLastInt * 1000

	// MistProcAV reports on a timer from the moment it starts, before its
	// decoder has opened: such a window names no input codec and carries no
	// media. It is not a processed segment and records nothing.
	if inputCodec == "none" || (durationMs == 0 && inputFramesDeltaInt == 0 && outputFramesDeltaInt == 0) {
		incMistWebhook("PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE", "skipped_no_media")
		logger.WithFields(segmentFields).Debug("MistProcAV window before any decoded media; not recorded")
		c.String(http.StatusOK, "OK")
		return
	}
	logger.WithFields(segmentFields).Info("MistProcAV segment processed")

	// Like the Livepeer event, this names no tenant; Foghorn bills the stream owner it resolves.
	billingEvent := &ipcpb.ProcessBillingEvent{
		NodeId:              nodeName,
		StreamName:          streamName,
		ProcessType:         "AV",
		DurationMs:          durationMs,
		Timestamp:           time.Now().Unix(),
		TrackType:           stringPtr(trackType),
		InputFrames:         int64Ptr(inputFramesInt),
		OutputFrames:        int64Ptr(outputFramesInt),
		InputFramesDelta:    int64Ptr(inputFramesDeltaInt),
		OutputFramesDelta:   int64Ptr(outputFramesDeltaInt),
		InputBytesDelta:     int64Ptr(inputBytesDeltaInt),
		OutputBytesDelta:    int64Ptr(outputBytesDeltaInt),
		DecodeUsPerFrame:    int64Ptr(decodeUsInt),
		TransformUsPerFrame: int64Ptr(transformUsInt),
		EncodeUsPerFrame:    int64Ptr(encodeUsInt),
		InputCodec:          stringPtr(inputCodec),
		OutputCodec:         stringPtr(outputCodec),
		InputWidth:          int32Ptr(safeInt32(inputWidthInt)),
		InputHeight:         int32Ptr(safeInt32(inputHeightInt)),
		OutputWidth:         int32Ptr(safeInt32(outputWidthInt)),
		OutputHeight:        int32Ptr(safeInt32(outputHeightInt)),
		InputFpks:           int32Ptr(safeInt32(inputFpksInt)),
		OutputFpsMeasured:   float64Ptr(outputFpsFloat),
		SampleRate:          int32Ptr(safeInt32(sampleRateInt)),
		Channels:            int32Ptr(safeInt32(channelsInt)),
		SourceTimestampMs:   int64Ptr(sourceTimestampMsInt),
		SinkTimestampMs:     int64Ptr(sinkTimestampMsInt),
		SourceAdvancedMs:    int64Ptr(sourceAdvancedMsInt),
		SinkAdvancedMs:      int64Ptr(sinkAdvancedMsInt),
		RtfIn:               float64Ptr(rtfInFloat),
		RtfOut:              float64Ptr(rtfOutFloat),
		PipelineLagMs:       int64Ptr(pipelineLagMsInt),
		OutputBitrateBps:    int64Ptr(outputBitrateBpsInt),
		IsFinal:             boolPtr(isFinalBool),
	}

	// The sample joins its process output's current billing window; the window, not the sample,
	// is the durable event Foghorn acknowledges. X-PID is the MistProcAV process that fired the
	// trigger, so two processes never share a window even when their payloads are identical.
	billingTrigger := &ipcpb.MistTrigger{
		TriggerType: string(mist.TriggerProcessAVSegmentComplete),
		NodeId:      control.GetCurrentNodeID(),
		Timestamp:   time.Now().UnixMilli(),
		Blocking:    false,
		TriggerPayload: &ipcpb.MistTrigger_ProcessBilling{
			ProcessBilling: billingEvent,
		},
	}
	processKey := strings.Join([]string{
		strings.TrimSpace(c.GetHeader("X-PID")), streamName, trackType, inputCodec, outputCodec,
		outputWidth + "x" + outputHeight,
	}, "\x00")
	sourceEventID, err := recordProcessBillingSample(processKey, billingTrigger)
	if err != nil {
		respondDurableEnqueueError(c, logger, "PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE", sourceEventID, err)
		return
	} else {
		incMistWebhook("PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE", "durably_enqueued")
	}

	c.String(http.StatusOK, "OK")
}

// processAVTrackType labels a MistProcAV window by the codec it encodes to.
// MistProcAV calls every process "video" until its encoder has an audio
// sample rate, so an audio process's first windows arrive as video.
func processAVTrackType(reported, outputCodec string) string {
	switch outputCodec {
	case "aac", "opus", "mp3", "flac", "vorbis", "ac3", "eac3", "alac", "pcm_s16le", "pcm_s16be", "pcm_s24le", "pcm_s32le", "pcm_f32le":
		return "audio"
	case "h264", "hevc", "av1", "vp8", "vp9", "jpeg":
		return "video"
	}
	return reported
}

// Helper functions for optional proto fields
func stringPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func safeInt32(v int) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	if v < math.MinInt32 {
		return math.MinInt32
	}
	return int32(v)
}

func int32Ptr(i int32) *int32 {
	return &i
}

func int64Ptr(i int64) *int64 {
	return &i
}

func boolPtr(b bool) *bool {
	return &b
}

func float64Ptr(f float64) *float64 {
	return &f
}

// HandleGetNodeMode returns the current operational mode from the last ConfigSeed.
func HandleGetNodeMode(c *gin.Context) {
	mode := config.GetOperationalMode()
	c.JSON(http.StatusOK, gin.H{
		"mode":    modeToString(mode),
		"node_id": control.GetNodeID(),
	})
}

// HandleSetNodeMode requests an operational mode change via the Foghorn control stream.
// Foghorn validates and applies the change, then pushes an updated ConfigSeed back.
func HandleSetNodeMode(c *gin.Context) {
	var req struct {
		Mode   string `json:"mode" binding:"required"`
		Reason string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "mode is required (normal, draining, maintenance)"})
		return
	}

	mode, ok := parseMode(req.Mode)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("invalid mode %q: must be normal, draining, or maintenance", req.Mode)})
		return
	}

	reason := req.Reason
	if reason == "" {
		reason = "local_request"
	}

	if err := control.SendModeChangeRequest(mode, reason); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": fmt.Sprintf("failed to send mode change request: %v", err)})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":         "requested",
		"requested_mode": req.Mode,
		"message":        "Mode change requested. Foghorn will validate and push the updated mode via ConfigSeed.",
	})
}

func parseMode(s string) (ipcpb.NodeOperationalMode, bool) {
	switch strings.ToLower(s) {
	case "normal":
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL, true
	case "draining":
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_DRAINING, true
	case "maintenance":
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_MAINTENANCE, true
	default:
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_UNSPECIFIED, false
	}
}

func modeToString(m ipcpb.NodeOperationalMode) string {
	switch m {
	case ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL:
		return "normal"
	case ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_DRAINING:
		return "draining"
	case ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_MAINTENANCE:
		return "maintenance"
	default:
		return "normal"
	}
}

// HandleThumbnailUpdated handles THUMBNAIL_UPDATED trigger from MistServer.
// Payload format: streamName\npath1\npath2\npath3
func HandleThumbnailUpdated(c *gin.Context) {
	incMistWebhook("THUMBNAIL_UPDATED", "received")
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		incMistWebhook("THUMBNAIL_UPDATED", "read_error")
		logger.WithError(err).Error("Failed to read THUMBNAIL_UPDATED body")
		c.String(http.StatusOK, "OK")
		return
	}

	payloadStr := string(body)
	lines := mist.TriggerFields(body)
	if len(lines) < 2 {
		incMistWebhook("THUMBNAIL_UPDATED", "parse_error")
		logger.WithField("payload", payloadStr).Warn("THUMBNAIL_UPDATED incomplete payload")
		c.String(http.StatusOK, "OK")
		return
	}

	streamName := strings.TrimSpace(lines[0])
	if hash, processing := strings.CutPrefix(streamName, "processing+"); processing && nodeArtifactDeletions.deletedRecently(hash) {
		c.String(http.StatusOK, "OK")
		return
	}
	var filePaths []string
	for _, line := range lines[1:] {
		if p := strings.TrimSpace(line); p != "" {
			filePaths = append(filePaths, p)
		}
	}
	if len(filePaths) == 0 {
		incMistWebhook("THUMBNAIL_UPDATED", "parse_error")
		logger.WithField("payload", payloadStr).Warn("THUMBNAIL_UPDATED names no thumbnail file")
		c.String(http.StatusOK, "OK")
		return
	}

	logger.WithFields(logging.Fields{
		"stream_name": streamName,
		"file_count":  len(filePaths),
	}).Debug("Thumbnail updated, requesting upload URLs from Foghorn")

	noteThumbnailUpdated(streamName, time.Now())
	if err := control.SendThumbnailUploadRequest(streamName, filePaths); err != nil {
		incMistWebhook("THUMBNAIL_UPDATED", "send_error")
		logger.WithError(err).Error("Failed to send thumbnail upload request to Foghorn")
	}

	c.String(http.StatusOK, "OK")
}
