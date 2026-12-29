package control

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"sync"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// nullIndexVersion converts a reported index version; a nil or negative one is unknown.
func nullIndexVersion(version *int64) sql.NullInt64 {
	if version == nil || *version < 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *version, Valid: true}
}

// ReportedMediaIndex is an index a node without the media built, newer than the stored one.
type ReportedMediaIndex struct {
	NodeID, TenantID, ArtifactHash, ArtifactType, Format, OriginClusterID string
	Version                                                               int64
	// MediaKey and MediaSizeBytes are the stored media the index must describe.
	MediaKey       string
	MediaSizeBytes int64
	// ReplacesIndex: the node rebuilt an index MistServer rejected, so a copy of the rejected index on
	// another node does not count as rebuilt.
	ReplacesIndex bool
}

var (
	reportedMediaIndexMu      sync.RWMutex
	reportedMediaIndexHandler func(context.Context, ReportedMediaIndex) error
	// triggerIndexSync asks a node to upload its index.
	triggerIndexSync = TriggerDtshSync
)

// SetReportedMediaIndexHandler registers what queues an index job for a reported index.
func SetReportedMediaIndexHandler(handler func(context.Context, ReportedMediaIndex) error) {
	reportedMediaIndexMu.Lock()
	defer reportedMediaIndexMu.Unlock()
	reportedMediaIndexHandler = handler
}

// processMediaIndexBuilt handles a node's report that MistServer wrote an index there. A node that holds
// the media uploads a newer index through the normal sync. Any other node was only allowed to read the
// media, which does not let it write to storage: its report only queues an index job, whose placement
// checks decide which node may build and upload the index.
func processMediaIndexBuilt(report *ipcpb.MediaIndexBuilt, nodeID string, logger logging.Logger) {
	log := logger.WithFields(logging.Fields{"node_id": nodeID, "asset_hash": report.GetAssetHash(), "index_version": report.GetIndexVersion()})
	if db == nil || report.GetAssetHash() == "" || report.GetIndexVersion() < 1 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stored, err := foghorndb.New(db).GetReportedMediaIndex(ctx, foghorndb.GetReportedMediaIndexParams{ArtifactHash: report.GetAssetHash(), NodeID: nodeID})
	if errors.Is(err, sql.ErrNoRows) {
		return // Unpublished, or stored by another cell.
	}
	if err != nil {
		log.WithError(err).Warn("Could not read the stored index a node reported a new version of")
		return
	}
	if !nodeMayServeTenant(nodeID, stored.TenantID) {
		log.Warn("Ignoring a media index report: the node is not entitled to the asset's tenant")
		return
	}
	if stored.NodeHasPreviousVersion {
		// The node holds media of another size than the stored media; its index
		// describes those bytes and never replaces or retires the stored index.
		return
	}
	if stored.DtshSynced && stored.DtshVersion.Valid && report.GetIndexVersion() <= stored.DtshVersion.Int64 {
		// MistServer only replaces an index of its own version when that index did not describe the
		// media it indexed again. The stored index of that version is the rejected one or a copy of it:
		// it stops being served, and the rebuilt index is stored like a missing one.
		if !report.GetReplacesIndex() || report.GetIndexVersion() < stored.DtshVersion.Int64 {
			return
		}
		rows, invErr := foghorndb.New(db).InvalidateStoredMediaIndex(ctx, foghorndb.InvalidateStoredMediaIndexParams{ArtifactHash: report.GetAssetHash(), TenantID: stored.TenantID})
		if invErr != nil || rows != 1 {
			log.WithError(invErr).Warn("Could not retire a stored index that MistServer rejected")
			return
		}
		log.Warn("MistServer rejected the stored media index of its own version; storing the rebuilt index")
	}
	if stored.NodeHasMedia {
		triggerIndexSync(nodeID, report.GetAssetHash(), stored.ArtifactType, report.GetLocalPath(), &report.IndexVersion, stored.MediaKey)
		return
	}
	reportedMediaIndexMu.RLock()
	handler := reportedMediaIndexHandler
	reportedMediaIndexMu.RUnlock()
	if handler == nil || stored.Format == "" {
		return
	}
	if err := handler(ctx, ReportedMediaIndex{
		NodeID: nodeID, TenantID: stored.TenantID, ArtifactHash: report.GetAssetHash(), ArtifactType: stored.ArtifactType,
		Format: stored.Format, OriginClusterID: stored.OriginClusterID, Version: report.GetIndexVersion(),
		ReplacesIndex: report.GetReplacesIndex(), MediaKey: stored.MediaKey, MediaSizeBytes: stored.SizeBytes,
	}); err != nil {
		log.WithError(err).Warn("Could not queue an index job for a reported media index")
		return
	}
	log.Info("Queued an index job to store a rebuilt media index")
}

// syncRebuiltIndex asks the node of a completed index job to upload the index. Which asset that is comes
// from the job, never from its result; only the path, which is sent back to the same node, does. If this
// is lost, the index stays outdated and the rebuild job queues it again.
func syncRebuiltIndex(jobID, tenantID, nodeID string, outputs map[string]string, logger logging.Logger) {
	log := logger.WithFields(logging.Fields{"job_id": jobID, "node_id": nodeID})
	version, err := strconv.ParseInt(outputs[mist.IndexJobVersionParam], 10, 64)
	if err != nil || version < 1 || outputs[mist.IndexJobPathResult] == "" {
		log.Warn("Completed index job reported no index version or path")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	asset, err := foghorndb.New(db).GetIndexJobArtifact(ctx, foghorndb.GetIndexJobArtifactParams{
		JobID: jobID, TenantID: tenantID, NodeID: sql.NullString{String: nodeID, Valid: true},
	})
	if err != nil {
		log.WithError(err).Warn("Could not read the asset of a completed index job")
		return
	}
	// The index is stored only for the media the job was queued for, and only
	// while that is still the asset's media: an index job queued before the
	// media was replaced read the previous version, wherever it ran.
	fields := logging.Fields{"artifact_hash": asset.ArtifactHash, "job_media_key": asset.JobMediaKey, "media_key": asset.MediaKey}
	switch {
	case asset.JobMediaKey == "":
		log.WithFields(fields).Warn("Refusing the index of a completed index job: the job names no media it indexes")
		return
	case asset.JobMediaKey != asset.MediaKey:
		log.WithFields(fields).Warn("Refusing the index of a completed index job: the media was replaced after the job was queued")
		return
	}
	if echoed, ok := outputs[mist.IndexJobMediaKeyParam]; ok && echoed != asset.JobMediaKey {
		fields["indexed_media_key"] = echoed
		log.WithFields(fields).Warn("Refusing the index of a completed index job: the node indexed another media object")
		return
	}
	// A node that read a copy of another size than the stored media indexed a
	// previous version of it.
	if reported, ok := outputs[mist.IndexJobMediaSizeParam]; ok {
		if size, parseErr := strconv.ParseInt(reported, 10, 64); parseErr != nil || size != asset.SizeBytes {
			log.WithFields(logging.Fields{"artifact_hash": asset.ArtifactHash, "indexed_media_size": reported, "stored_size_bytes": asset.SizeBytes}).
				Warn("Refusing the index of a completed index job: it was built from media of another size")
			return
		}
	}
	if reported, ok := outputs[mist.IndexJobIndexDurationResult]; ok && asset.DurationMs > 0 {
		if indexed, parseErr := strconv.ParseInt(reported, 10, 64); parseErr != nil || !IndexDurationMatches(indexed, asset.DurationMs) {
			log.WithFields(logging.Fields{"artifact_hash": asset.ArtifactHash, "index_duration_ms": reported, "catalog_duration_ms": asset.DurationMs}).
				Warn("Refusing the index of a completed index job: its tracks do not end at the media's duration")
			return
		}
	}
	triggerIndexSync(nodeID, asset.ArtifactHash, asset.ArtifactType, outputs[mist.IndexJobPathResult], &version, asset.JobMediaKey)
}

// IndexDurationMatches reports whether an index whose longest track ends at
// indexedMs describes media of the catalog duration: within two seconds, or
// one percent of a longer recording. The last packet starts before the
// media's end, and the catalog duration is the container's.
func IndexDurationMatches(indexedMs, catalogMs int64) bool {
	tolerance := max(int64(2000), catalogMs/100)
	diff := indexedMs - catalogMs
	return diff <= tolerance && -diff <= tolerance
}
