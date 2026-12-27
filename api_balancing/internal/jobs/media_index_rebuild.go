package jobs

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// A MistServer release can change what an index must contain. It then rejects every older stored index and
// builds a new one when the asset is first played, which reads all of its media while the viewer waits. The
// rebuild job does that beforehand, for media on a node and media only in storage alike, and stores the
// result, so no viewer and no second node has to.
const (
	mediaIndexRebuildInterval = 2 * time.Minute
	// An asset younger than this may still be storing the index of its own run.
	mediaIndexMinAge = time.Hour
	// A rebuild can read the whole asset, so only a couple run cell-wide at a time.
	mediaIndexMaxActive   = 2
	mediaIndexRetryAfter  = 6 * time.Hour
	mediaIndexMaxFailures = 3
)

// MediaIndexRequirements are the index versions that assets of each cluster and format must have: what that
// cluster's own processing nodes write. The slices are parallel.
type MediaIndexRequirements struct {
	ClusterIDs []string
	Formats    []string
	Versions   []int64
}

// CurrentMediaIndexRequirements reads the requirements that the connected nodes report. They are empty
// until one does, and then nothing is outdated.
func CurrentMediaIndexRequirements() MediaIndexRequirements {
	var out MediaIndexRequirements
	byCluster := state.DefaultManager().MediaIndexVersions()
	clusters := make([]string, 0, len(byCluster))
	for cluster := range byCluster {
		clusters = append(clusters, cluster)
	}
	sort.Strings(clusters)
	for _, cluster := range clusters {
		formats := make([]string, 0, len(byCluster[cluster]))
		for format := range byCluster[cluster] {
			formats = append(formats, format)
		}
		sort.Strings(formats)
		for _, format := range formats {
			out.ClusterIDs = append(out.ClusterIDs, cluster)
			out.Formats = append(out.Formats, format)
			out.Versions = append(out.Versions, byCluster[cluster][format])
		}
	}
	return out
}

// QueueMediaIndexRebuilds queues index jobs for outdated assets, up to the cell's limit of active ones, and
// returns how many it queued. The background job and the operator command both use it.
func QueueMediaIndexRebuilds(ctx context.Context, db *sql.DB, required MediaIndexRequirements, logger logging.Logger) (int, error) {
	if db == nil || len(required.Formats) == 0 {
		return 0, nil
	}
	q := foghorndb.New(db)
	active, err := q.CountActiveIndexJobs(ctx)
	if err != nil {
		return 0, fmt.Errorf("count active index jobs: %w", err)
	}
	room := mediaIndexMaxActive - int(active)
	if room <= 0 {
		return 0, nil
	}
	rows, err := q.ListOutdatedMediaIndexes(ctx, foghorndb.ListOutdatedMediaIndexesParams{
		ForRebuild: true, MinAgeSeconds: int64(mediaIndexMinAge.Seconds()), RetryAfterSeconds: int64(mediaIndexRetryAfter.Seconds()),
		MaxFailures: mediaIndexMaxFailures, BatchLimit: int32(room),
		ClusterIds: required.ClusterIDs, Formats: required.Formats, Versions: required.Versions,
	})
	if err != nil {
		return 0, fmt.Errorf("list outdated media indexes: %w", err)
	}
	queued := 0
	for _, row := range rows {
		if err := QueueIndexJob(ctx, db, row.TenantID, row.ArtifactHash, row.ArtifactType, row.Format, row.RequiredVersion, row.SizeBytes, false, ""); err != nil {
			return queued, err
		}
		queued++
		fields := logging.Fields{"artifact_hash": row.ArtifactHash, "tenant_id": row.TenantID, "format": row.Format, "required_version": row.RequiredVersion}
		if row.DtshVersion.Valid {
			fields["stored_version"] = row.DtshVersion.Int64
		}
		logger.WithFields(fields).Info("Queued a rebuild of an outdated media index")
	}
	return queued, nil
}

// QueueIndexJob queues the rebuild of one asset's index to at least the given version; force rebuilds one
// that is current in version (see mist.IndexJobForceParam). mediaSize, when known, is the size of the
// stored media the index must describe (see mist.IndexJobMediaSizeParam). preferredNode, when set, is the
// only node that may run it.
func QueueIndexJob(ctx context.Context, db *sql.DB, tenantID, artifactHash, artifactType, format string, version, mediaSize int64, force bool, preferredNode string) error {
	params := map[string]string{
		mist.IndexJobAssetTypeParam: artifactType,
		mist.IndexJobFormatParam:    format,
		mist.IndexJobVersionParam:   strconv.FormatInt(version, 10),
	}
	if mediaSize > 0 {
		params[mist.IndexJobMediaSizeParam] = strconv.FormatInt(mediaSize, 10)
	}
	if force {
		params[mist.IndexJobForceParam] = "true"
	}
	_, err := InsertProcessingJobWithSourceParams(ctx, db, tenantID, artifactHash, mist.ProcessingJobTypeIndex, nil, "", "", params, preferredNode)
	if err != nil {
		return fmt.Errorf("queue index job for %s: %w", artifactHash, err)
	}
	return nil
}

// queueReportedIndexJob queues the job that lets a node without the media store the index it just built.
// The job prefers that node, which already has the index, unless it could not run the job. Another node
// may hold a copy of an index the reporting node's MistServer rejected, so it rebuilds the index forced.
func queueReportedIndexJob(ctx context.Context, db *sql.DB, report control.ReportedMediaIndex) error {
	preferred := ""
	if n := state.DefaultManager().GetNodeState(report.NodeID); n != nil && n.IsHealthy && n.CapProcessing && n.ClusterID == report.OriginClusterID {
		preferred = report.NodeID
	}
	return QueueIndexJob(ctx, db, report.TenantID, report.ArtifactHash, report.ArtifactType, report.Format, report.Version, 0, reportedIndexJobForced(report, preferred), preferred)
}

// reportedIndexJobForced reports whether the index job of a node's report must rebuild a current index.
func reportedIndexJobForced(report control.ReportedMediaIndex, preferredNode string) bool {
	return report.ReplacesIndex && preferredNode == ""
}

// MediaIndexRebuildJob keeps stored media indexes at the version the cell's MistServers write.
type MediaIndexRebuildJob struct {
	db     *sql.DB
	logger logging.Logger
	stopCh chan struct{}
	wg     sync.WaitGroup
	// verifyAfter is the hash the stored-index verification continues after.
	verifyAfter string
}

// storedIndexVerifyBatch is how many stored indexes each pass reads.
const storedIndexVerifyBatch = 20

// verifyStoredIndexes reads the next batch of stored indexes and warns about
// each one that does not describe its media, so a bad index is found without
// anyone playing the asset. `frameworks cluster diagnose media-indexes
// --verify-durations` lists them.
func (j *MediaIndexRebuildJob) verifyStoredIndexes(ctx context.Context) {
	mismatches, next, _, err := control.VerifyStoredIndexes(ctx, j.db, j.verifyAfter, storedIndexVerifyBatch)
	if err != nil {
		j.logger.WithError(err).Warn("Stored media index verification failed")
		return
	}
	j.verifyAfter = next
	for _, m := range mismatches {
		j.logger.WithFields(logging.Fields{
			"artifact_hash": m.ArtifactHash, "tenant_id": m.TenantID, "artifact_type": m.ArtifactType,
			"index_end_ms": m.IndexEndMs, "catalog_duration_ms": m.CatalogDurationMs, "reason": m.Reason,
		}).Warn("Stored media index does not describe its media")
	}
}

// NewMediaIndexRebuildJob creates the job and makes node reports queue index jobs through it.
func NewMediaIndexRebuildJob(db *sql.DB, logger logging.Logger) *MediaIndexRebuildJob {
	control.SetReportedMediaIndexHandler(func(ctx context.Context, report control.ReportedMediaIndex) error {
		return queueReportedIndexJob(ctx, db, report)
	})
	return &MediaIndexRebuildJob{db: db, logger: logger, stopCh: make(chan struct{})}
}

// Start begins the background loop.
func (j *MediaIndexRebuildJob) Start() {
	j.wg.Add(1)
	go func() {
		defer j.wg.Done()
		ticker := NewJobTicker("media-index-rebuild", mediaIndexRebuildInterval, 0)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := stoppable(j.stopCh, time.Minute)
				if _, err := QueueMediaIndexRebuilds(ctx, j.db, CurrentMediaIndexRequirements(), j.logger); err != nil {
					j.logger.WithError(err).Warn("Media index rebuild pass failed")
				}
				j.verifyStoredIndexes(ctx)
				cancel()
			case <-j.stopCh:
				return
			}
		}
	}()
}

// Stop gracefully stops the job.
func (j *MediaIndexRebuildJob) Stop() {
	close(j.stopCh)
	j.wg.Wait()
}
