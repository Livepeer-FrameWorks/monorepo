package jobs

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/google/uuid"
)

// OrphanCleanupJob reconciles soft-deleted clips/DVRs that still have storage artifacts
type OrphanCleanupJob struct {
	db       *sql.DB
	logger   logging.Logger
	interval time.Duration
	maxAge   time.Duration // How old a deleted record must be before reconciliation
	stopCh   chan struct{}
	wg       sync.WaitGroup

	sendClipDelete func(nodeID string, req *ipcpb.ClipDeleteRequest) error
	sendDVRDelete  func(nodeID string, req *ipcpb.DVRDeleteRequest) error
	sendVodDelete  func(nodeID string, req *ipcpb.VodDeleteRequest) error
	fanOutDelete   func(ctx context.Context, holders *control.TenantMediaHolders, artifactType, hash, tenantID string, deletedAt time.Time, skip []string) map[string]error
	fanOutNodes    func() []string
	nodeMayHold    func(ctx context.Context, holders *control.TenantMediaHolders, nodeID, tenantID string) (bool, error)
}

// relayDeleteCommitSlack keeps a node's relay delete cursor this far behind the
// instant the listing that covered it ran, so a deletion that commits late
// with an earlier updated_at, or one stamped by a database clock ahead of this
// replica's, is still sent. Deletes are idempotent on the node.
const relayDeleteCommitSlack = 5 * time.Minute

// relayDeletePageSize bounds one page of a node's relay delete catch-up.
const relayDeletePageSize = 500

// recentRelayDeleteLimit is the LIMIT of ListRecentlyDeletedRelayCacheableArtifacts.
const recentRelayDeleteLimit = 1000

// OrphanCleanupConfig holds configuration for the cleanup job
type OrphanCleanupConfig struct {
	DB       *sql.DB
	Logger   logging.Logger
	Interval time.Duration // How often to run (default: 5 minutes)
	MaxAge   time.Duration // Min age of deleted records to process (default: 30 minutes)
}

// NewOrphanCleanupJob creates a new orphan cleanup job
func NewOrphanCleanupJob(cfg OrphanCleanupConfig) *OrphanCleanupJob {
	interval := cfg.Interval
	if interval == 0 {
		interval = 5 * time.Minute
	}
	maxAge := cfg.MaxAge
	if maxAge == 0 {
		maxAge = 30 * time.Minute
	}
	return &OrphanCleanupJob{
		db:             cfg.DB,
		logger:         cfg.Logger,
		interval:       interval,
		maxAge:         maxAge,
		stopCh:         make(chan struct{}),
		sendClipDelete: control.SendClipDelete,
		sendDVRDelete:  control.SendDVRDelete,
		sendVodDelete:  control.SendVodDelete,
		fanOutDelete:   control.SendArtifactDeleteToClusterNodes,
		fanOutNodes:    control.ArtifactDeleteFanOutNodeIDs,
		nodeMayHold: func(ctx context.Context, holders *control.TenantMediaHolders, nodeID, tenantID string) (bool, error) {
			return holders.NodeMayHold(ctx, nodeID, tenantID)
		},
	}
}

// Start begins the background reconciliation loop and re-drives a registering
// node's owed deletes.
func (j *OrphanCleanupJob) Start() {
	control.SetNodeDeletionRedriveHandler(func(nodeID string) {
		// A node far behind its relay delete cursor is sent many pages.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		j.RedriveNode(ctx, nodeID)
	})
	j.wg.Add(1)
	go j.run()
	j.logger.Info("Orphan cleanup job started")
}

// Stop gracefully stops the job
func (j *OrphanCleanupJob) Stop() {
	control.SetNodeDeletionRedriveHandler(nil)
	close(j.stopCh)
	j.wg.Wait()
	j.logger.Info("Orphan cleanup job stopped")
}

// RedriveNode re-sends every delete nodeID still owes as soon as it registers.
// A delete sent to its previous connection, or one its sidecar deferred in
// memory, did not survive the reconnect; without this it would wait for the
// reconciliation age of the periodic pass. Deletes are idempotent on the node.
func (j *OrphanCleanupJob) RedriveNode(ctx context.Context, nodeID string) {
	var rows []foghorndb.ListDeletedArtifactsOnNodeRow
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var err error
		rows, err = foghorndb.New(j.db).ListDeletedArtifactsOnNode(ctx, nodeID)
		return err
	})
	if err != nil {
		j.logger.WithError(err).WithField("node_id", nodeID).Warn("Failed to list the deletes a registering node owes")
		return
	}
	for _, row := range rows {
		switch row.ArtifactType {
		case "clip":
			j.retryClipDeletion(ctx, orphanedClip{ClipHash: row.ArtifactHash, NodeID: nodeID})
		case "dvr":
			j.retryDVRDeletion(ctx, orphanedDVR{DVRHash: row.ArtifactHash, NodeID: nodeID})
		case "vod":
			j.retryVODDeletion(ctx, orphanedVOD{VODHash: row.ArtifactHash, NodeID: nodeID})
		}
	}
	j.sendRelayDeletesSinceCursor(ctx, nodeID)
}

// sendRelayDeletesSinceCursor sends nodeID the delete of every clip and VOD
// (DVR chapters are VODs) deleted since its relay delete cursor, oldest first,
// and advances the cursor past them. Deletes of tenants whose media the node
// cannot hold (see control.TenantMediaHolders) are passed over. The node may
// hold relay caches of any other one without having cataloged them, and one
// that was offline past control.RelayCacheDeleteWindow is no longer reached by
// the periodic fan-out. A node without a cursor starts at the oldest delete. On
// a send failure, or when it is unknown whether the node can hold the
// artifact, the cursor stays at that delete for the next registration.
func (j *OrphanCleanupJob) sendRelayDeletesSinceCursor(ctx context.Context, nodeID string) {
	q := foghorndb.New(j.db)
	var after time.Time
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var err error
		after, err = q.GetNodeRelayDeleteCursor(ctx, nodeID)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		after, err = time.Time{}, nil
	}
	if err != nil {
		j.logger.WithError(err).WithField("node_id", nodeID).Warn("Failed to read a registering node's relay delete cursor")
		return
	}
	advance := func(coveredThrough time.Time) bool {
		err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
			return q.AdvanceNodeRelayDeleteCursor(ctx, foghorndb.AdvanceNodeRelayDeleteCursorParams{NodeID: nodeID, CoveredThrough: coveredThrough})
		})
		if err != nil {
			j.logger.WithError(err).WithField("node_id", nodeID).Warn("Failed to advance a node's relay delete cursor")
		}
		return err == nil
	}
	afterHash := ""
	for {
		listedAt := time.Now()
		var rows []foghorndb.ListDeletedRelayCacheableArtifactsAfterRow
		err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
			var err error
			rows, err = q.ListDeletedRelayCacheableArtifactsAfter(ctx, foghorndb.ListDeletedRelayCacheableArtifactsAfterParams{
				AfterTime: after, AfterHash: afterHash, PageSize: relayDeletePageSize,
			})
			return err
		})
		if err != nil {
			j.logger.WithError(err).WithField("node_id", nodeID).Warn("Failed to list the relay cache deletes a registering node owes")
			return
		}
		holders := control.NewTenantMediaHolders()
		for _, row := range rows {
			send, err := j.nodeMayHold(ctx, holders, nodeID, row.TenantID)
			if err == nil && send {
				var holdsOrigin bool
				holdsOrigin, err = j.holdsFederatedPointerOrigin(ctx, q, nodeID, row.ArtifactHash, row.FederatedPointer)
				send = !holdsOrigin
			}
			if err == nil && send {
				err = j.sendRelayCacheDelete(nodeID, row.ArtifactType, row.ArtifactHash)
			}
			if err != nil {
				j.logger.WithFields(logging.Fields{
					"artifact_hash": row.ArtifactHash,
					"node_id":       nodeID,
					"error":         err,
				}).Warn("Relay cache delete not delivered to a registering node; its next registration resends it")
				if row.UpdatedAt.Valid {
					advance(row.UpdatedAt.Time)
				}
				return
			}
			after, afterHash = row.UpdatedAt.Time, row.ArtifactHash
		}
		if len(rows) < relayDeletePageSize {
			if covered := listedAt.Add(-relayDeleteCommitSlack); covered.After(after) {
				after = covered
			}
			advance(after)
			return
		}
		if !advance(after) {
			return
		}
	}
}

// holdsFederatedPointerOrigin reports whether a federated pointer's delete must
// skip nodeID because the node holds an origin copy: remote authority never
// turns into a hard delete of locally-originated bytes.
func (j *OrphanCleanupJob) holdsFederatedPointerOrigin(ctx context.Context, q *foghorndb.Queries, nodeID, hash string, pointer bool) (bool, error) {
	if !pointer {
		return false, nil
	}
	var holds bool
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var err error
		holds, err = q.NodeHoldsArtifactOrigin(ctx, foghorndb.NodeHoldsArtifactOriginParams{ArtifactHash: hash, NodeID: nodeID})
		return err
	})
	return holds, err
}

func (j *OrphanCleanupJob) sendRelayCacheDelete(nodeID, artifactType, hash string) error {
	requestID := uuid.NewString()
	if artifactType == "clip" {
		return j.sendClipDelete(nodeID, &ipcpb.ClipDeleteRequest{ClipHash: hash, RequestId: requestID})
	}
	return j.sendVodDelete(nodeID, &ipcpb.VodDeleteRequest{VodHash: hash, RequestId: requestID})
}

func (j *OrphanCleanupJob) run() {
	defer j.wg.Done()
	ticker := NewJobTicker("orphan-cleanup", j.interval, 0)
	defer ticker.Stop()

	// Run once at startup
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

func (j *OrphanCleanupJob) reconcile() {
	ctx, cancel := stoppable(j.stopCh, 2*time.Minute)
	defer cancel()

	// Reconcile orphaned clips
	clipOrphans, err := j.findOrphanedClips(ctx)
	if err != nil {
		j.logger.WithError(err).Error("Failed to find orphaned clips")
	} else {
		for _, orphan := range clipOrphans {
			j.retryClipDeletion(ctx, orphan)
		}
	}

	// Reconcile orphaned DVRs
	dvrOrphans, err := j.findOrphanedDVRs(ctx)
	if err != nil {
		j.logger.WithError(err).Error("Failed to find orphaned DVRs")
	} else {
		for _, orphan := range dvrOrphans {
			j.retryDVRDeletion(ctx, orphan)
		}
	}

	// Reconcile orphaned VODs (uploads)
	vodOrphans, err := j.findOrphanedVODs(ctx)
	if err != nil {
		j.logger.WithError(err).Error("Failed to find orphaned VODs")
	} else {
		for _, orphan := range vodOrphans {
			j.retryVODDeletion(ctx, orphan)
		}
	}

	j.fanOutRecentDeletes(ctx)

	// Clean up stale orphaned registry entries (storage confirmed gone)
	j.cleanupStaleRegistryEntries(ctx)
}

// fanOutRecentDeletes sends the delete of every clip and VOD deleted within
// control.RelayCacheDeleteWindow to each node that may hold the tenant's media
// and has not received it yet.
// Relay caches are on nodes the holder-driven passes above never address, and
// this covers every way an artifact becomes deleted (API delete, retention,
// DVR chapter cascade, failed-artifact expiry) plus nodes that were offline
// when the deletion happened.
//
// A pass that listed every delete in the window and reached a node moves that
// node's relay delete cursor up to the pass, so its next registration starts
// from there.
func (j *OrphanCleanupJob) fanOutRecentDeletes(ctx context.Context) {
	nodes := j.fanOutNodes()
	listedAt := time.Now()
	windowStart := listedAt.Add(-control.RelayCacheDeleteWindow)
	var rows []foghorndb.ListRecentlyDeletedRelayCacheableArtifactsRow
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var err error
		rows, err = foghorndb.New(j.db).ListRecentlyDeletedRelayCacheableArtifacts(ctx, windowStart)
		return err
	})
	if err != nil {
		j.logger.WithError(err).Error("Failed to list recently deleted artifacts for the relay cache delete fan-out")
		return
	}
	failed := map[string]struct{}{}
	holders := control.NewTenantMediaHolders()
	for _, row := range rows {
		for nodeID, sendErr := range j.fanOutDelete(ctx, holders, row.ArtifactType, row.ArtifactHash, row.TenantID, row.UpdatedAt.Time, nil) {
			failed[nodeID] = struct{}{}
			j.logger.WithFields(logging.Fields{
				"artifact_hash": row.ArtifactHash,
				"node_id":       nodeID,
				"error":         sendErr,
			}).Debug("Orphan cleanup: relay cache delete not delivered; next pass retries")
		}
	}
	if len(rows) >= recentRelayDeleteLimit {
		return
	}
	reached := make([]string, 0, len(nodes))
	for _, nodeID := range nodes {
		if _, ok := failed[nodeID]; !ok {
			reached = append(reached, nodeID)
		}
	}
	if len(reached) == 0 {
		return
	}
	if err := foghorndb.New(j.db).AdvanceCaughtUpNodeRelayDeleteCursors(ctx, foghorndb.AdvanceCaughtUpNodeRelayDeleteCursorsParams{
		CoveredThrough: listedAt.Add(-relayDeleteCommitSlack),
		NodeIds:        reached,
		WindowStart:    windowStart,
	}); err != nil {
		j.logger.WithError(err).Warn("Failed to advance the relay delete cursors of the nodes the fan-out reached")
	}
}

type orphanedClip struct {
	ClipHash string
	NodeID   string
}

type orphanedDVR struct {
	DVRHash string
	NodeID  string
}

type orphanedVOD struct {
	VODHash string
	NodeID  string
}

// findOrphanedClips finds soft-deleted clips that still have storage artifacts
func (j *OrphanCleanupJob) findOrphanedClips(ctx context.Context) ([]orphanedClip, error) {
	var rows []foghorndb.ListDeletedClipNodesRow
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var err error
		rows, err = foghorndb.New(j.db).ListDeletedClipNodes(ctx, j.maxAge.String())
		return err
	})
	if err != nil {
		return nil, err
	}
	orphans := make([]orphanedClip, 0, len(rows))
	for _, row := range rows {
		orphans = append(orphans, orphanedClip{ClipHash: row.ArtifactHash, NodeID: row.NodeID})
	}
	return orphans, nil
}

// findOrphanedDVRs finds soft-deleted DVRs that still have storage artifacts
func (j *OrphanCleanupJob) findOrphanedDVRs(ctx context.Context) ([]orphanedDVR, error) {
	var rows []foghorndb.ListDeletedDVRNodesRow
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var err error
		rows, err = foghorndb.New(j.db).ListDeletedDVRNodes(ctx, j.maxAge.String())
		return err
	})
	if err != nil {
		return nil, err
	}
	orphans := make([]orphanedDVR, 0, len(rows))
	for _, row := range rows {
		orphans = append(orphans, orphanedDVR{DVRHash: row.ArtifactHash, NodeID: row.NodeID})
	}
	return orphans, nil
}

// findOrphanedVODs finds soft-deleted VODs (uploads) that still have storage artifacts
func (j *OrphanCleanupJob) findOrphanedVODs(ctx context.Context) ([]orphanedVOD, error) {
	var rows []foghorndb.ListDeletedVODNodesRow
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var err error
		rows, err = foghorndb.New(j.db).ListDeletedVODNodes(ctx, j.maxAge.String())
		return err
	})
	if err != nil {
		return nil, err
	}
	orphans := make([]orphanedVOD, 0, len(rows))
	for _, row := range rows {
		orphans = append(orphans, orphanedVOD{VODHash: row.ArtifactHash, NodeID: row.NodeID})
	}
	return orphans, nil
}

func (j *OrphanCleanupJob) retryClipDeletion(_ctx context.Context, orphan orphanedClip) {
	requestID := uuid.NewString()
	deleteReq := &ipcpb.ClipDeleteRequest{
		ClipHash:  orphan.ClipHash,
		RequestId: requestID,
	}

	if err := j.sendClipDelete(orphan.NodeID, deleteReq); err != nil {
		j.logger.WithFields(logging.Fields{
			"clip_hash":  orphan.ClipHash,
			"node_id":    orphan.NodeID,
			"request_id": requestID,
			"error":      err,
		}).Warn("Orphan cleanup: failed to retry clip deletion")
		return
	}

	j.logger.WithFields(logging.Fields{
		"clip_hash":  orphan.ClipHash,
		"node_id":    orphan.NodeID,
		"request_id": requestID,
	}).Info("Orphan cleanup: retried clip deletion")
}

func (j *OrphanCleanupJob) retryDVRDeletion(_ctx context.Context, orphan orphanedDVR) {
	requestID := uuid.NewString()
	deleteReq := &ipcpb.DVRDeleteRequest{
		DvrHash:   orphan.DVRHash,
		RequestId: requestID,
	}

	if err := j.sendDVRDelete(orphan.NodeID, deleteReq); err != nil {
		j.logger.WithFields(logging.Fields{
			"dvr_hash":   orphan.DVRHash,
			"node_id":    orphan.NodeID,
			"request_id": requestID,
			"error":      err,
		}).Warn("Orphan cleanup: failed to retry DVR deletion")
		return
	}

	j.logger.WithFields(logging.Fields{
		"dvr_hash":   orphan.DVRHash,
		"node_id":    orphan.NodeID,
		"request_id": requestID,
	}).Info("Orphan cleanup: retried DVR deletion")
}

func (j *OrphanCleanupJob) retryVODDeletion(_ctx context.Context, orphan orphanedVOD) {
	requestID := uuid.NewString()
	deleteReq := &ipcpb.VodDeleteRequest{
		VodHash:   orphan.VODHash,
		RequestId: requestID,
	}

	if err := j.sendVodDelete(orphan.NodeID, deleteReq); err != nil {
		j.logger.WithFields(logging.Fields{
			"vod_hash":   orphan.VODHash,
			"node_id":    orphan.NodeID,
			"request_id": requestID,
			"error":      err,
		}).Warn("Orphan cleanup: failed to retry VOD deletion")
		return
	}

	j.logger.WithFields(logging.Fields{
		"vod_hash":   orphan.VODHash,
		"node_id":    orphan.NodeID,
		"request_id": requestID,
	}).Info("Orphan cleanup: retried VOD deletion")
}

// cleanupStaleRegistryEntries removes orphaned artifact_nodes entries that haven't been seen for a long time
// This handles cases where storage was manually deleted or node went away
func (j *OrphanCleanupJob) cleanupStaleRegistryEntries(ctx context.Context) {
	// Remove artifact_nodes entries marked orphaned for more than 24 hours
	affected, err := foghorndb.New(j.db).DeleteStaleOrphanedArtifactNodes(ctx)
	if err != nil {
		j.logger.WithError(err).Error("Failed to clean up stale artifact_nodes entries")
		return
	}

	if affected > 0 {
		j.logger.WithField("count", affected).Info("Cleaned up stale artifact_nodes entries")
	}
}
