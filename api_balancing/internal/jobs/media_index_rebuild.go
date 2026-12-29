package jobs

import (
	"context"
	"database/sql"
	"errors"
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
		if err := QueueIndexJob(ctx, db, row.TenantID, row.ArtifactHash, row.ArtifactType, row.Format, row.RequiredVersion, IndexJobMedia{Key: row.MediaKey, SizeBytes: row.SizeBytes}, false, ""); err != nil {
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

// IndexJobMedia is the stored media an index job must index: its object key and, when known, its size.
type IndexJobMedia struct {
	Key       string
	SizeBytes int64
}

// errIndexJobWithoutMedia refuses an index job that names no media: its index could not be stored.
var errIndexJobWithoutMedia = errors.New("an index job needs the media object it indexes")

// QueueIndexJob queues the rebuild of one asset's index to at least the given version; force rebuilds one
// that is current in version (see mist.IndexJobForceParam). media is the stored media the index must
// describe, as the caller found it (see mist.IndexJobMediaKeyParam and mist.IndexJobMediaSizeParam); the
// index is stored only while that media is the asset's. preferredNode, when set, is the only node that may
// run it.
func QueueIndexJob(ctx context.Context, db *sql.DB, tenantID, artifactHash, artifactType, format string, version int64, media IndexJobMedia, force bool, preferredNode string) error {
	if media.Key == "" {
		return fmt.Errorf("queue index job for %s: %w", artifactHash, errIndexJobWithoutMedia)
	}
	params := map[string]string{
		mist.IndexJobAssetTypeParam: artifactType,
		mist.IndexJobFormatParam:    format,
		mist.IndexJobVersionParam:   strconv.FormatInt(version, 10),
		mist.IndexJobMediaKeyParam:  media.Key,
	}
	if media.SizeBytes > 0 {
		params[mist.IndexJobMediaSizeParam] = strconv.FormatInt(media.SizeBytes, 10)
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
	return QueueIndexJob(ctx, db, report.TenantID, report.ArtifactHash, report.ArtifactType, report.Format, report.Version,
		IndexJobMedia{Key: report.MediaKey, SizeBytes: report.MediaSizeBytes}, reportedIndexJobForced(report, preferred), preferred)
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

// The verifier reads each stored index once per index, media and catalog
// duration it has, so after the first pass only new or changed ones are read;
// at storedIndexVerifyBatch per pass a cell's backlog is read within
// backlog/storedIndexVerifyBatch passes. A bad index is retired and rebuilt
// from the stored media like `asset reindex --force`, at most
// storedIndexRepairsPerPass at a time and within the cell's active index job
// limit, and at most StoredIndexMaxRepairs times per asset with a doubling
// backoff. An index still bad after that is left as it is and reported
// (foghorn_media_index_problems{state="unrepairable"}).
const (
	storedIndexVerifyBatch    = 100
	storedIndexRepairsPerPass = 2
	StoredIndexMaxRepairs     = 3
	storedIndexRepairBackoff  = time.Hour
	storedIndexRepairMaxDelay = 24 * time.Hour
)

// storedIndexRepairDelay is how long after its attempt-th rebuild a bad index
// may be rebuilt again.
func storedIndexRepairDelay(attempt int32) time.Duration {
	delay := storedIndexRepairBackoff
	for i := int32(1); i < attempt && delay < storedIndexRepairMaxDelay; i++ {
		delay *= 2
	}
	return min(delay, storedIndexRepairMaxDelay)
}

// verifyStoredIndexes reads the next batch of unverified stored indexes and
// records what it finds, so a bad index is found without anyone playing the
// asset. `frameworks storage audit --records` and `frameworks cluster
// diagnose media-indexes --verify-durations` list them.
func (j *MediaIndexRebuildJob) verifyStoredIndexes(ctx context.Context) {
	pass, err := control.VerifyStoredIndexes(ctx, j.db, j.verifyAfter, storedIndexVerifyBatch, true, true)
	if err != nil {
		j.logger.WithError(err).Warn("Stored media index verification failed")
		return
	}
	j.verifyAfter = pass.Next
	for range pass.Verified - len(pass.Mismatches) {
		control.ObserveMediaIndexVerification("ok")
	}
	for _, m := range pass.Mismatches {
		control.ObserveMediaIndexVerification(m.Kind)
		fields := logging.Fields{
			"artifact_hash": m.ArtifactHash, "tenant_id": m.TenantID, "artifact_type": m.ArtifactType, "kind": m.Kind,
			"index_end_ms": m.IndexEndMs, "catalog_duration_ms": m.CatalogDurationMs, "reason": m.Reason, "repair_attempts": m.RepairAttempts,
		}
		if m.RepairAttempts >= StoredIndexMaxRepairs {
			control.ObserveMediaIndexRepair("exhausted")
			j.logger.WithFields(fields).Error("Stored media index does not describe its media after every allowed rebuild; leaving it for an operator")
			continue
		}
		j.logger.WithFields(fields).Warn("Stored media index does not describe its media")
	}
}

// repairStoredIndexes retires bad stored indexes whose rebuild is due and
// queues a forced rebuild of each from the stored media it must describe.
func (j *MediaIndexRebuildJob) repairStoredIndexes(ctx context.Context, required MediaIndexRequirements) {
	q := foghorndb.New(j.db)
	active, err := q.CountActiveIndexJobs(ctx)
	if err != nil {
		j.logger.WithError(err).Warn("Stored media index repair could not count active index jobs")
		return
	}
	room := min(storedIndexRepairsPerPass, mediaIndexMaxActive-int(active))
	if room <= 0 {
		return
	}
	due, err := q.ListStoredIndexRepairsDue(ctx, foghorndb.ListStoredIndexRepairsDueParams{MaxAttempts: StoredIndexMaxRepairs, BatchLimit: int32(room)})
	if err != nil {
		j.logger.WithError(err).Warn("Stored media index repair could not list bad indexes")
		return
	}
	for _, row := range due {
		version := requiredIndexVersion(required, row.OriginClusterID, row.Format)
		fields := logging.Fields{"artifact_hash": row.ArtifactHash, "tenant_id": row.TenantID, "kind": row.ProblemKind, "reason": row.Problem,
			"repair_attempt": row.DtshRepairAttempts + 1}
		if version <= 0 {
			// Like an operator's forced reindex, a rebuild needs a processing node of
			// the asset's cluster that writes indexes of its format.
			j.logger.WithFields(fields).Debug("Stored media index repair waits for a processing node that writes its format")
			continue
		}
		claimed, err := q.ClaimStoredIndexRepair(ctx, foghorndb.ClaimStoredIndexRepairParams{
			ArtifactHash: row.ArtifactHash, TenantID: row.TenantID, IndexKey: row.IndexKey, MediaKey: row.MediaKey,
			MaxAttempts: StoredIndexMaxRepairs, BackoffSeconds: int64(storedIndexRepairDelay(row.DtshRepairAttempts + 1).Seconds()),
		})
		if err != nil {
			j.logger.WithError(err).WithFields(fields).Warn("Stored media index repair could not retire the index")
			continue
		}
		if claimed != 1 {
			continue // Replaced, repaired or retired meanwhile.
		}
		if err := QueueIndexJob(ctx, j.db, row.TenantID, row.ArtifactHash, row.ArtifactType, row.Format, version,
			IndexJobMedia{Key: row.MediaKey, SizeBytes: row.SizeBytes}, true, ""); err != nil {
			// The retired index counts as missing, so the outdated-index rebuild
			// queues it once its retry window passes.
			control.ObserveMediaIndexRepair("queue_failed")
			j.logger.WithError(err).WithFields(fields).Warn("Retired a bad stored media index but could not queue its rebuild")
			continue
		}
		control.ObserveMediaIndexRepair("queued")
		j.logger.WithFields(fields).Warn("Retired a stored media index that does not describe its media and queued its rebuild")
	}
}

// requiredIndexVersion is the index version the processing nodes of a cluster
// write for a format, or 0 when none reported one.
func requiredIndexVersion(required MediaIndexRequirements, clusterID, format string) int64 {
	for i := range required.Formats {
		if required.ClusterIDs[i] == clusterID && required.Formats[i] == format {
			return required.Versions[i]
		}
	}
	return 0
}

// reportStoredIndexProblems exports the cell's counts of bad stored indexes.
func (j *MediaIndexRebuildJob) reportStoredIndexProblems(ctx context.Context) {
	counts, err := foghorndb.New(j.db).CountStoredIndexProblems(ctx, StoredIndexMaxRepairs)
	if err != nil {
		j.logger.WithError(err).Warn("Could not count bad stored media indexes")
		return
	}
	control.SetMediaIndexProblems(counts.Repairable, counts.Unrepairable)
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
				required := CurrentMediaIndexRequirements()
				if _, err := QueueMediaIndexRebuilds(ctx, j.db, required, j.logger); err != nil {
					j.logger.WithError(err).Warn("Media index rebuild pass failed")
				}
				j.verifyStoredIndexes(ctx)
				j.repairStoredIndexes(ctx, required)
				j.reportStoredIndexProblems(ctx)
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
