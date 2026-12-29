package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// CHAPTER RECLAIM SWEEP
// Walks chapters in state='frozen' (artifact + .dtsh both synced to S3)
// and reclaims their underlying source segments. A segment is reclaim-
// eligible iff every overlapping chapter is in {frozen, reclaimed} —
// i.e. no other chapter still needs the bytes for playback or
// finalization — and the finalized artifact of the chapter that owns it
// holds it (segmentInChapterArtifact). A segment no artifact holds is
// kept: deleting it would leave its media nowhere.
//
// Two side effects per eligible segment:
//   1. Helmsman deletes the local TS file (idempotent).
//   2. Foghorn deletes the recovery-bridge S3 object directly.
//
// Once every segment in a chapter's range that an artifact holds is
// reclaimed, the chapter transitions to state='reclaimed' — the row
// stays as range metadata; playback uses the chapter artifact.
//
// reclaim_started_at gates concurrent workers so a tick can't issue
// duplicate Helmsman orders.
//
// A chapter whose artifact lacks a segment that may still arrive is not
// reclaimed: finalizing it again with that segment needs every segment the
// artifact holds. One whose lacking segment has reached storage is returned
// to the finalization queue instead.

const (
	chapterReclaimDefaultTick  = 1 * time.Minute
	chapterReclaimBatchMax     = 20
	chapterReclaimFreshness    = control.ChapterReclaimFreshness
	chapterReclaimSegmentBatch = 100
	// chapterReclaimRequestTimeout bounds each database statement and each S3
	// request of a pass on its own. No deadline spans a whole chapter: a
	// chapter with many recovery objects takes many requests.
	chapterReclaimRequestTimeout = 30 * time.Second
	// chapterReclaimDeleteBatch is the S3 multi-object delete limit.
	chapterReclaimDeleteBatch = 1000
	// chapterReclaimPassBudget is how long one pass keeps starting new work,
	// for one chapter and for a tick's chapter list. It stays below
	// chapterReclaimFreshness so another replica does not claim a chapter
	// while this one still deletes its objects. Requests in flight finish;
	// the deleted objects are recorded, so the next pass resumes from there.
	chapterReclaimPassBudget = 3 * time.Minute
	// chapterReclaimOrderMax caps the local deletes one chapter pass orders.
	// Each ordered segment becomes a durable report on Helmsman.
	chapterReclaimOrderMax = 500
)

type ChapterReclaimSweepConfig struct {
	DB       *sql.DB
	Logger   logging.Logger
	S3Delete S3SegmentDeleter
	// S3Exists checks the recovery objects of reclaimed segments
	// (repairMisreclaimedSegments). Nil skips that repair.
	S3Exists S3ObjectChecker
	Interval time.Duration
	// IsLeader reports whether this replica holds cell leadership. Nil means
	// this replica runs alone.
	IsLeader func() bool
}

// S3SegmentDeleter abstracts the recovery-bridge S3 object deletion.
// DeleteKeys returns the keys that are not known to be deleted with their
// error; a missing key counts as deleted.
type S3SegmentDeleter interface {
	DeleteKeys(ctx context.Context, keys []string) map[string]error
}

// S3ObjectChecker reports whether a recovery object exists.
type S3ObjectChecker interface {
	Exists(ctx context.Context, key string) (bool, error)
}

type ChapterReclaimSweep struct {
	db       *sql.DB
	logger   logging.Logger
	s3       S3SegmentDeleter
	s3Exists S3ObjectChecker
	// repairAfter is the last recording the misreclaim repair finished.
	// repairRecording is the one it is in, checked up to repairFrom.
	repairAfter     string
	repairRecording string
	repairFrom      int64 // sequence
	interval        time.Duration
	isLeader        func() bool
	stopCh          chan struct{}
	wg              sync.WaitGroup

	restoreMisreclaimed  func(ctx context.Context, tenantID, dvrHash string, stored, lost []string) (int64, error)
	triggerDtshSync      func(nodeID, artifactHash, artifactType, filePath, mediaKey string)
	sendReclaim          func(nodeID string, req *ipcpb.ReclaimDVRSegment) error
	requeueUnprovenanced func(ctx context.Context, tenantID, dvrHash, chapterID string) ([]control.ResetChapter, error)
}

func NewChapterReclaimSweep(cfg ChapterReclaimSweepConfig) *ChapterReclaimSweep {
	interval := cfg.Interval
	if interval == 0 {
		interval = chapterReclaimDefaultTick
	}
	return &ChapterReclaimSweep{
		db:       cfg.DB,
		logger:   cfg.Logger,
		s3:       cfg.S3Delete,
		s3Exists: cfg.S3Exists,
		interval: interval,
		isLeader: cfg.IsLeader,
		stopCh:   make(chan struct{}),
		// The sweep only handles chapters without a stored index, so it names no version to replace one with.
		triggerDtshSync: func(nodeID, artifactHash, artifactType, filePath, mediaKey string) {
			control.TriggerDtshSync(nodeID, artifactHash, artifactType, filePath, nil, mediaKey)
		},
		sendReclaim:          control.SendReclaimDVRSegment,
		requeueUnprovenanced: control.RequeueUnprovenancedChapter,
		restoreMisreclaimed:  control.RestoreMisreclaimedDVRSegments,
	}
}

func (s *ChapterReclaimSweep) Start() {
	s.wg.Add(1)
	go s.run()
	s.logger.WithField("interval_seconds", int(s.interval.Seconds())).Info("Chapter reclaim sweep started")
}

func (s *ChapterReclaimSweep) Stop() {
	close(s.stopCh)
	s.wg.Wait()
	s.logger.Info("Chapter reclaim sweep stopped")
}

// chapterReclaimFirstTick is when the sweep first runs after Foghorn starts.
const chapterReclaimFirstTick = 45 * time.Second

func (s *ChapterReclaimSweep) run() {
	defer s.wg.Done()
	ticker := NewJobTicker("chapter-reclaim", s.interval, chapterReclaimFirstTick)
	defer ticker.Stop()

	firstTick := time.NewTimer(chapterReclaimFirstTick)
	defer firstTick.Stop()

	for {
		select {
		case <-firstTick.C:
			s.tick()
		case <-ticker.C:
			s.tick()
		case <-s.stopCh:
			return
		}
	}
}

func (s *ChapterReclaimSweep) tick() {
	ctx, cancel := untilStopped(s.stopCh)
	defer cancel()

	listCtx, listCancel := context.WithTimeout(ctx, chapterReclaimRequestTimeout)
	chapters, err := control.ListChaptersNeedingReclaim(listCtx, chapterReclaimBatchMax, chapterReclaimFreshness)
	listCancel()
	if err != nil {
		s.logger.WithError(err).Warn("Chapter reclaim sweep: list failed")
		return
	}
	tickStart := time.Now()
	for _, c := range chapters {
		if ctx.Err() != nil || time.Since(tickStart) >= chapterReclaimPassBudget {
			break
		}
		// MarkChapterReclaimStarted is the durable cross-replica claim. Keep
		// Helmsman sends and S3 deletes outside any advisory-lock transaction.
		if err := s.reclaimChapter(ctx, c); err != nil {
			s.logger.WithError(err).WithField("chapter_id", c.ChapterID).Warn("Chapter reclaim failed")
		}
	}

	repairCtx, repairCancel := context.WithTimeout(ctx, chapterReclaimPassBudget)
	s.repairMisreclaimedSegments(repairCtx)
	repairCancel()

	// Catch finalized chapters whose media is stored but whose index
	// never was. The Helmsman-side retry goroutine survives only that
	// process; if Helmsman restarted between the freeze and DTSH success,
	// the chapter stays in 'finalized' indefinitely. Foghorn re-triggers
	// the index sync here so it runs even across restarts. Helmsman's
	// vod SyncDtshOnly branch regenerates the sidecar on demand when
	// it isn't already on disk. A chapter whose media is not stored yet
	// gets its index with the media's freeze (artifact reconciler).
	dtshCtx, dtshCancel := context.WithTimeout(ctx, chapterReclaimRequestTimeout)
	defer dtshCancel()
	s.retryFinalizedChapterDTSH(dtshCtx)
}

// retryFinalizedChapterDTSH runs on the cell leader only: every replica
// would otherwise ask the same node to regenerate the same sidecars.
func (s *ChapterReclaimSweep) retryFinalizedChapterDTSH(ctx context.Context) {
	if s.isLeader != nil && !s.isLeader() {
		s.logger.Debug("Chapter DTSH retry: skipped on a non-leader replica")
		return
	}
	rows, err := foghorndb.New(s.db).ListFinalizedChaptersMissingDTSH(ctx)
	if err != nil {
		s.logger.WithError(err).Warn("Chapter DTSH retry: list failed")
		return
	}
	for _, row := range rows {
		artifactHash, nodeID := row.PlaybackArtifactHash.String, row.NodeID
		if nodeID == "" {
			continue
		}
		filePath := fmt.Sprintf("vod/%s.mkv", artifactHash)
		s.triggerDtshSync(nodeID, artifactHash, "vod", filePath, row.MediaKey)
	}
}

// reclaimChapter runs the two-phase reclaim contract for one chapter:
//
//	Phase A — Helmsman side. Send ReclaimDVRSegment for each eligible
//	          segment still 'uploaded'/'pending'. Helmsman deletes the local
//	          TS file and emits DVRSegmentDropped(was_uploaded=true),
//	          which transitions the ledger row to 'deleted_local'
//	          through the existing handler. No S3 or ledger writes
//	          from this sweep yet.
//
//	Phase B — Foghorn side. For segments now 'deleted_local' (i.e.
//	          Helmsman's local-delete acknowledgement landed), delete
//	          the recovery-bridge S3 object and transition the row to
//	          'reclaimed'. This step only proceeds AFTER Phase A acks,
//	          so the contract "delete both local and S3" is preserved
//	          even if Helmsman goes away mid-sweep.
//
// When every segment overlapping the chapter that an artifact holds is
// 'reclaimed', the chapter advances to state='reclaimed'.
//
// ctx carries no deadline of its own: every statement and S3 request gets
// chapterReclaimRequestTimeout, and the pass stops starting deletes after
// chapterReclaimPassBudget.
func (s *ChapterReclaimSweep) reclaimChapter(ctx context.Context, c control.DVRChapterRow) error {
	passStart := time.Now()
	step := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, chapterReclaimRequestTimeout)
	}
	stepCtx, cancel := step()
	ready, err := s.chapterSourceSettled(stepCtx, c)
	cancel()
	if err != nil || !ready {
		return err
	}
	stepCtx, cancel = step()
	started, err := control.MarkChapterReclaimStarted(stepCtx, c.ChapterID, chapterReclaimFreshness)
	cancel()
	if err != nil {
		return err
	}
	if !started {
		return nil
	}

	stepCtx, cancel = step()
	recordingNodes, err := s.readRecordingNodes(stepCtx, c.ArtifactHash)
	cancel()
	if err != nil {
		return err
	}
	stepCtx, cancel = step()
	pending, err := s.listSegmentsAwaitingLocalDelete(stepCtx, c.ArtifactHash, c.StartMs, c.EndMs)
	cancel()
	if err != nil {
		return err
	}

	// Phase A: Helmsman-side local delete, on the node that holds each
	// segment. A live holder gets the delete order and its DVRSegmentDropped
	// moves the row to deleted_local. A holder that is offline but still a
	// member of its cluster gets the order when it returns. A holder removed
	// from the cluster never returns: its segments are marked
	// orphan_unreachable Foghorn-side (distinct authority from deleted_local)
	// so Phase B can still clean up the S3 temp objects. The segments listed
	// here are ones the chapter artifact holds, so neither path removes media
	// no artifact has.
	plan := s.planLocalDeletes(ctx, recordingNodes, pending)
	if len(plan.awaiting) > 0 {
		s.logger.WithFields(logging.Fields{
			"dvr_hash":       c.ArtifactHash,
			"chapter_id":     c.ChapterID,
			"awaiting_nodes": plan.awaiting,
		}).Debug("Chapter reclaim: nodes holding segments are offline but still cluster members; awaiting them")
	}
	if len(plan.orphaned) > 0 {
		s.logger.WithFields(logging.Fields{
			"dvr_hash":   c.ArtifactHash,
			"chapter_id": c.ChapterID,
			"orphaned":   len(plan.orphaned),
		}).Warn("Chapter reclaim: node holding segments removed from its cluster; marking segments orphan_unreachable")
	}
	for _, name := range plan.orphaned {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		stepCtx, cancel = step()
		upErr := s.markSegmentOrphanUnreachable(stepCtx, c.ArtifactHash, name)
		cancel()
		if upErr != nil {
			s.logger.WithError(upErr).WithField("segment_name", name).Warn("Chapter reclaim: orphan-unreachable ledger update failed")
		}
	}
	if !s.orderLocalDeletes(c, plan.orders) {
		return nil
	}

	// Phase B: delete the S3 recovery objects for segments whose local
	// file is no longer authoritative — deleted_local (Helmsman acked
	// the delete via DVRSegmentDropped) or orphan_unreachable (the node
	// was removed from its cluster). Both states transition to
	// 'reclaimed' once the S3 object is gone.
	stepCtx, cancel = step()
	acked, err := s.listSegmentsAwaitingS3Delete(stepCtx, c.ArtifactHash, c.StartMs, c.EndMs)
	cancel()
	if err != nil {
		return err
	}
	if err := s.deleteRecoveryObjects(ctx, c.ArtifactHash, acked, passStart.Add(chapterReclaimPassBudget)); err != nil {
		return err
	}

	stepCtx, cancel = step()
	defer cancel()
	return s.markReclaimedIfRangeComplete(stepCtx, c)
}

// chapterSourceSettled reports whether the chapter's source segments may be
// reclaimed. Not while a segment the chapter owns and its artifact lacks may
// still arrive: finalizing the chapter again with it needs every segment the
// artifact holds. Proof that such a segment can no longer arrive is settled
// here first. Not while such a segment is in storage either: the chapter goes
// back to the finalization queue so its next version holds it, unless a
// segment the artifact holds is no longer available, or its reclaim started on
// an earlier pass and already took a held segment off its node. Then the
// lacking segment simply stays.
func (s *ChapterReclaimSweep) chapterSourceSettled(ctx context.Context, c control.DVRChapterRow) (bool, error) {
	if !c.SourceMaxSequence.Valid {
		requeued, err := s.requeueUnprovenancedChapter(ctx, c)
		if err != nil || requeued {
			return false, err
		}
	}
	rows, err := s.listReclaimCandidates(ctx, c.ArtifactHash, c.StartMs, c.EndMs, chapterReclaimUnsettledStatuses)
	if err != nil {
		return false, err
	}
	var lackingStored, lackingAwaited, heldAwaited bool
	for _, row := range rows {
		if row.OwnerChapterID != c.ChapterID {
			continue
		}
		awaited := control.IsAwaitedDVRSegment(row.Status, row.DropReason)
		held := segmentInChapterArtifact(row)
		switch {
		case held && awaited:
			heldAwaited = true
		case !held && awaited:
			lackingAwaited = true
		case !held && (row.Status == "uploaded" || row.Status == "deleted_local"):
			lackingStored = true
		}
	}
	if !lackingAwaited && !lackingStored {
		return true, nil
	}
	parent, err := foghorndb.New(s.db).GetChapterParentDVR(ctx, c.ArtifactHash)
	if err != nil {
		return false, fmt.Errorf("read chapter parent: %w", err)
	}
	if lackingAwaited || heldAwaited {
		settled, settleErr := settleAwaitedSegments(ctx, s.logger, c.ArtifactHash, parent.RetentionUntil)
		if settleErr != nil || settled {
			// The next pass reads the settled ledger.
			return false, settleErr
		}
		if lackingAwaited {
			s.logger.WithFields(logging.Fields{
				"dvr_hash":       c.ArtifactHash,
				"chapter_id":     c.ChapterID,
				"recording_node": parent.RecordingNode,
			}).Debug("Chapter reclaim: the chapter artifact lacks segments that can still arrive; keeping its source")
			return false, nil
		}
		// A lacking segment is stored but a segment the artifact holds is
		// only on the recording node; its upload lets the chapter finalize
		// again without losing it.
		return false, nil
	}
	requeued, err := control.RefinalizeChaptersForStoredSegments(ctx, parent.TenantID, c.ArtifactHash, c.ChapterID, nil)
	if err != nil {
		return false, err
	}
	if len(requeued) > 0 {
		s.logger.WithFields(logging.Fields{
			"dvr_hash":   c.ArtifactHash,
			"chapter_id": c.ChapterID,
		}).Info("Chapter reclaim: the chapter artifact lacks segments now in storage; finalizing it again")
		return false, nil
	}
	return true, nil
}

// requeueUnprovenancedChapter finalizes again a chapter dispatched before
// attempts recorded source_max_sequence, while every segment it owns is in
// storage. segmentInChapterArtifact proves no segment of such a chapter held,
// so reclaim keeps all of them; the new version records its provenance.
func (s *ChapterReclaimSweep) requeueUnprovenancedChapter(ctx context.Context, c control.DVRChapterRow) (bool, error) {
	parent, err := foghorndb.New(s.db).GetChapterParentDVR(ctx, c.ArtifactHash)
	if err != nil {
		return false, fmt.Errorf("read chapter parent: %w", err)
	}
	requeued, err := s.requeueUnprovenanced(ctx, parent.TenantID, c.ArtifactHash, c.ChapterID)
	if err != nil || len(requeued) == 0 {
		return false, err
	}
	s.logger.WithFields(logging.Fields{
		"dvr_hash":   c.ArtifactHash,
		"chapter_id": c.ChapterID,
	}).Info("Chapter reclaim: the chapter artifact records no source provenance; finalizing it again")
	return true, nil
}

// localDeletePlan is what one reclaim pass does with the segments still on a
// node: the delete orders per holding node, the segments whose holder left the
// cluster, and the offline member nodes whose segments wait for them.
type localDeletePlan struct {
	orders   map[string][]string
	orphaned []string
	awaiting []string
}

type holderState int

const (
	holderLive holderState = iota
	holderAway
	holderRemoved
)

// planLocalDeletes assigns each pending segment to the node that holds it. A
// segment recorded before segments carried their node may be on any node that
// held the recording: it is ordered deleted on each live one, waits while one
// of them is offline but still a member, and is orphaned only when every one
// was removed or none is known. At most chapterReclaimOrderMax segments are
// ordered, the oldest first among those whose holders are live, so a pass that
// runs before the reports of the previous one land orders the same segments
// again instead of adding more, and a segment waiting on an offline node does
// not hold back the segments of live ones.
func (s *ChapterReclaimSweep) planLocalDeletes(ctx context.Context, recordingNodes []string, pending []evictableSegment) localDeletePlan {
	plan := localDeletePlan{orders: map[string][]string{}}
	states := map[string]holderState{}
	stateOf := func(nodeID string) holderState {
		st, ok := states[nodeID]
		if !ok {
			switch {
			case nodeAlive(nodeID):
				st = holderLive
			case recordingNodeMembership(ctx, nodeID) == control.NodeMembershipRemoved:
				st = holderRemoved
			default:
				st = holderAway
				plan.awaiting = append(plan.awaiting, nodeID)
			}
			states[nodeID] = st
		}
		return st
	}
	ordered := 0
	for _, seg := range pending {
		candidates := []string{seg.nodeID}
		if seg.nodeID == "" {
			candidates = recordingNodes
		}
		var live []string
		away := false
		for _, nodeID := range candidates {
			switch stateOf(nodeID) {
			case holderLive:
				live = append(live, nodeID)
			case holderAway:
				away = true
			}
		}
		switch {
		case away:
			continue
		case len(live) == 0:
			plan.orphaned = append(plan.orphaned, seg.name)
		case ordered < chapterReclaimOrderMax:
			for _, nodeID := range live {
				plan.orders[nodeID] = append(plan.orders[nodeID], seg.name)
			}
			ordered++
		}
	}
	return plan
}

// orderLocalDeletes sends each node its delete orders in batches and reports
// whether every order was sent.
func (s *ChapterReclaimSweep) orderLocalDeletes(c control.DVRChapterRow, orders map[string][]string) bool {
	nodes := make([]string, 0, len(orders))
	for nodeID := range orders {
		nodes = append(nodes, nodeID)
	}
	slices.Sort(nodes)
	sent := true
	for _, nodeID := range nodes {
		names := orders[nodeID]
		for i := 0; i < len(names); i += chapterReclaimSegmentBatch {
			batch := names[i:min(i+chapterReclaimSegmentBatch, len(names))]
			req := &ipcpb.ReclaimDVRSegment{
				RequestId:    fmt.Sprintf("chapter-reclaim-%s-%d", c.ChapterID, i),
				DvrHash:      c.ArtifactHash,
				SegmentNames: batch,
			}
			if err := s.sendReclaim(nodeID, req); err != nil {
				s.logger.WithError(err).WithFields(logging.Fields{
					"dvr_hash":  c.ArtifactHash,
					"node_id":   nodeID,
					"batch_len": len(batch),
				}).Warn("Chapter reclaim: Helmsman send failed; will retry on next tick")
				sent = false
				break
			}
		}
	}
	return sent
}

// deleteRecoveryObjects deletes the segments' S3 recovery objects in
// multi-object batches and, after each batch, moves the ledger rows of the
// confirmed deletes to 'reclaimed'. Each S3 request and each ledger update has
// its own timeout. A segment whose object S3 did not confirm stays listed for
// the next pass, as do the segments of batches not started: none starts after
// startBy or once ctx ends.
func (s *ChapterReclaimSweep) deleteRecoveryObjects(ctx context.Context, dvrHash string, segments []evictableSegment, startBy time.Time) error {
	for start := 0; start < len(segments); start += chapterReclaimDeleteBatch {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("delete recovery objects: %w", err)
		}
		if start > 0 && !time.Now().Before(startBy) {
			s.logger.WithFields(logging.Fields{
				"dvr_hash":  dvrHash,
				"remaining": len(segments) - start,
			}).Info("Chapter reclaim: pass budget spent; the next pass deletes the remaining recovery objects")
			return nil
		}
		batch := segments[start:min(start+chapterReclaimDeleteBatch, len(segments))]
		keys := make([]string, 0, len(batch))
		for _, seg := range batch {
			if seg.s3Key != "" {
				keys = append(keys, seg.s3Key)
			}
		}
		var failed map[string]error
		if len(keys) > 0 && s.s3 != nil {
			reqCtx, cancel := context.WithTimeout(ctx, chapterReclaimRequestTimeout)
			failed = s.s3.DeleteKeys(reqCtx, keys)
			cancel()
		}
		names := make([]string, 0, len(batch))
		for _, seg := range batch {
			if delErr, ok := failed[seg.s3Key]; ok && seg.s3Key != "" {
				s.logger.WithError(delErr).WithField("s3_key", seg.s3Key).Warn("Chapter reclaim: S3 delete failed; will retry")
				continue
			}
			names = append(names, seg.name)
		}
		if len(names) == 0 {
			continue
		}
		upCtx, cancel := context.WithTimeout(ctx, chapterReclaimRequestTimeout)
		err := s.markSegmentsReclaimed(upCtx, dvrHash, names)
		cancel()
		if err != nil {
			s.logger.WithError(err).WithFields(logging.Fields{
				"dvr_hash": dvrHash,
				"segments": len(names),
			}).Warn("Chapter reclaim: ledger update failed")
		}
	}
	return nil
}

type evictableSegment struct {
	name   string
	s3Key  string
	nodeID string
}

// listSegmentsAwaitingLocalDelete returns the segments overlapping
// [startMs, endMs) that may still be on their node (Helmsman has not
// acknowledged a local delete) and that reclaimEligible admits: uploaded,
// pending, failed_upload, or lost_local only because FinalizeDVR's upload
// window closed first (upload_unfinished).
//
// Phase A targets these — Foghorn sends ReclaimDVRSegment and waits
// for Helmsman's DVRSegmentDropped ack before touching S3 or ledger.
func (s *ChapterReclaimSweep) listSegmentsAwaitingLocalDelete(ctx context.Context, dvrHash string, startMs, endMs int64) ([]evictableSegment, error) {
	return s.querySegmentsByStatus(ctx, dvrHash, startMs, endMs, []string{"uploaded", "pending", "failed_upload", "lost_local"}, localCopyMayRemain)
}

// listSegmentsAwaitingS3Delete returns the segments overlapping
// [startMs, endMs) whose local copy is known gone and that reclaimEligible
// admits: Helmsman acknowledged the delete (deleted_local), the recording node
// was removed from its cluster (orphan_unreachable), or the node reported the
// file lost or was removed (lost_local with a proof reason). Phase B deletes
// the recovery-bridge S3 object for each and transitions the row to
// 'reclaimed'.
func (s *ChapterReclaimSweep) listSegmentsAwaitingS3Delete(ctx context.Context, dvrHash string, startMs, endMs int64) ([]evictableSegment, error) {
	return s.querySegmentsByStatus(ctx, dvrHash, startMs, endMs, []string{"deleted_local", "orphan_unreachable", "lost_local"}, localCopyGone)
}

// localCopyMayRemain reports whether a ledger row's segment may still be on
// its node. A lost_local row is only when Foghorn presumed the loss because the
// upload window closed (upload_unfinished); the node may still upload it.
func localCopyMayRemain(status, dropReason string) bool {
	switch status {
	case "uploaded", "pending", "failed_upload":
		return true
	case "lost_local":
		return dropReason == control.DVRSegmentDropUploadUnfinished
	default:
		return false
	}
}

// localCopyGone reports whether a ledger row's local copy is known deleted:
// acknowledged by its node, gone with a removed node, or reported lost by the
// node or by its removal. A lost_local row settled by the recording's
// retention proves nothing about the node's disk; the retention purge removes
// it with the recording.
func localCopyGone(status, dropReason string) bool {
	switch status {
	case "deleted_local", "orphan_unreachable":
		return true
	case "lost_local":
		return dropReason != control.DVRSegmentDropUploadUnfinished && dropReason != control.DVRSegmentDropRetentionExpired
	default:
		return false
	}
}

func (s *ChapterReclaimSweep) querySegmentsByStatus(ctx context.Context, dvrHash string, startMs, endMs int64, statuses []string, admit func(status, dropReason string) bool) ([]evictableSegment, error) {
	rows, err := s.listReclaimCandidates(ctx, dvrHash, startMs, endMs, statuses)
	if err != nil {
		return nil, err
	}
	var out []evictableSegment
	for _, row := range rows {
		if admit(row.Status, row.DropReason) && reclaimEligible(row) {
			out = append(out, evictableSegment{name: row.SegmentName, s3Key: row.S3Key, nodeID: row.NodeID})
		}
	}
	return out, nil
}

func (s *ChapterReclaimSweep) listReclaimCandidates(ctx context.Context, dvrHash string, startMs, endMs int64, statuses []string) ([]foghorndb.ListReclaimableDVRSegmentsRow, error) {
	rows, err := foghorndb.New(s.db).ListReclaimableDVRSegments(ctx, foghorndb.ListReclaimableDVRSegmentsParams{
		ArtifactHash: dvrHash,
		RangeStartMs: startMs,
		RangeEndMs:   endMs,
		Statuses:     statuses,
	})
	if err != nil {
		return nil, fmt.Errorf("list segments by status %v: %w", statuses, err)
	}
	return rows, nil
}

// reclaimEligible admits a segment for deletion when no chapter it overlaps
// still needs its bytes and the artifact of the chapter that owns it holds it.
func reclaimEligible(row foghorndb.ListReclaimableDVRSegmentsRow) bool {
	return row.OverlappingChaptersDone.Valid && row.OverlappingChaptersDone.Bool && segmentInChapterArtifact(row)
}

// segmentInChapterArtifact reports whether the finalized artifact of the
// segment's owning chapter holds the segment. Reclaim deletes the local file
// and the S3 recovery object together, so a segment the artifact lacks would
// exist nowhere afterwards. The artifact lacks a segment the dispatch left out
// (source_omitted_sequences: not in storage yet, or lost), one that lies
// outside its media span, or one recorded after the finalize attempt read the
// ledger (sequence above source_max_sequence). A chapter dispatched before
// source_max_sequence existed records no list of left-out segments either,
// so nothing proves that its artifact holds any segment: none is held. Nor
// is any while an operator restore replaced the chapter's media without a
// recorded provenance: the columns describe the version before it.
func segmentInChapterArtifact(row foghorndb.ListReclaimableDVRSegmentsRow) bool {
	if row.OwnerState != control.ChapterStateFrozen && row.OwnerState != control.ChapterStateReclaimed {
		return false
	}
	if row.OwnerMediaUnrecorded {
		return false
	}
	if !row.OwnerMediaStartMs.Valid || !row.OwnerMediaEndMs.Valid {
		return false
	}
	if row.MediaStartMs < row.OwnerMediaStartMs.Int64 || row.MediaEndMs > row.OwnerMediaEndMs.Int64 {
		return false
	}
	if slices.Contains(row.OwnerSourceOmittedSequences, row.Sequence) {
		return false
	}
	return row.OwnerSourceMaxSequence.Valid && row.Sequence <= row.OwnerSourceMaxSequence.Int64
}

func (s *ChapterReclaimSweep) markSegmentsReclaimed(ctx context.Context, dvrHash string, segmentNames []string) error {
	return foghorndb.New(s.db).MarkDVRSegmentsReclaimed(ctx, foghorndb.MarkDVRSegmentsReclaimedParams{ArtifactHash: dvrHash, SegmentNames: segmentNames})
}

// markSegmentOrphanUnreachable is the recording-node-removed path: Foghorn
// marks segments orphan_unreachable when the node hosting the local TS file
// was removed from its cluster, or no node holds it. The state
// is distinct from deleted_local — deleted_local means Helmsman
// acknowledged the local delete via DVRSegmentDropped — so the two
// authorities don't conflate. Phase B accepts both for S3 delete and
// the ledger row eventually flips to 'reclaimed' once S3 is gone.
// Startup reconcile sees orphan_unreachable + present file when the
// node rejoins and reconciles the disk to the ledger declaration.
//
// Restricted to non-terminal source-side statuses so we never re-touch
// already-resolved rows.
func (s *ChapterReclaimSweep) markSegmentOrphanUnreachable(ctx context.Context, dvrHash, segmentName string) error {
	return foghorndb.New(s.db).MarkDVRSegmentOrphanUnreachable(ctx, foghorndb.MarkDVRSegmentOrphanUnreachableParams{ArtifactHash: dvrHash, SegmentName: segmentName})
}

// markReclaimedIfRangeComplete advances the chapter to 'reclaimed' once no
// segment overlapping it that a chapter artifact holds is left for Phase A or
// Phase B. Segments no artifact holds stay in the ledger, on the node and in
// S3; they do not hold the chapter back, and neither does a held segment the
// recording's retention settled as lost, which the retention purge removes.
func (s *ChapterReclaimSweep) markReclaimedIfRangeComplete(ctx context.Context, c control.DVRChapterRow) error {
	rows, err := s.listReclaimCandidates(ctx, c.ArtifactHash, c.StartMs, c.EndMs, chapterReclaimUnsettledStatuses)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.OwnerChapterID == c.ChapterID && row.OwnerMediaUnrecorded {
			// The chapter's columns describe the media before an operator
			// restore: they prove nothing about what is left to reclaim.
			return nil
		}
		if segmentInChapterArtifact(row) && (localCopyMayRemain(row.Status, row.DropReason) || localCopyGone(row.Status, row.DropReason)) {
			// Helmsman ack-by-action: the next tick reads the updated rows.
			return nil
		}
	}
	return control.MarkChapterReclaimed(ctx, c.ChapterID)
}

// chapterReclaimUnsettledStatuses are the ledger states other than 'reclaimed'.
var chapterReclaimUnsettledStatuses = []string{"pending", "uploaded", "failed_upload", "deleted_local", "orphan_unreachable", "lost_local"}

// readRecordingNodes returns every node that has held the recording's files,
// alive or not. A segment recorded before segments carried their node may be
// on any of them.
func (s *ChapterReclaimSweep) readRecordingNodes(ctx context.Context, dvrHash string) ([]string, error) {
	nodes, err := foghorndb.New(s.db).ListDVRRecordingNodeIDs(ctx, dvrHash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return slices.DeleteFunc(nodes, func(id string) bool { return id == "" }), nil
}

func nodeAlive(nodeID string) bool {
	sm := state.DefaultManager()
	if sm == nil {
		return false
	}
	for _, id := range sm.AliveNodeIDs(60 * time.Second) {
		if id == nodeID {
			return true
		}
	}
	return false
}

const (
	// misreclaimRepairPage is how many recordings one repair pass checks.
	misreclaimRepairPage = 20
	// misreclaimRepairSegments is how many segments one statement lists.
	misreclaimRepairSegments = 1000
	// misreclaimRepairPagesMax caps the segment pages of one repair pass.
	misreclaimRepairPagesMax = 20
	// misreclaimRepairChecksMax caps the storage lookups of one repair pass.
	misreclaimRepairChecksMax = 500
)

// repairMisreclaimedSegments corrects reclaimed ledger rows that do not
// describe deleted copies. 'reclaimed' means both copies of the segment are
// gone and the finalized artifact of its chapter holds it. Rows that may break
// that are checked against storage: a row whose local delete was never
// acknowledged (it was only presumed lost, upload_unfinished), and a row the
// artifact provably lacks. A row whose object exists is stored again; one
// without returns to lost_local with its reason, so a presumed loss stays
// awaited and a node that still holds the file can upload it. Their chapters
// then reclaim them again or are finalized again with them. Each pass checks a
// bounded number of segments and the next one walks on from there, within a
// long recording too, so every recording is checked again in turn; a corrected
// row is no longer reclaimed, so it is checked once. A failure ends the pass,
// and the next one starts behind what failed: neither an unreadable recording
// nor a failing object holds back the rest. Runs on the cell leader only.
func (s *ChapterReclaimSweep) repairMisreclaimedSegments(ctx context.Context) {
	if s.s3Exists == nil || (s.isLeader != nil && !s.isLeader()) {
		return
	}
	listCtx, cancel := context.WithTimeout(ctx, chapterReclaimRequestTimeout)
	page, err := foghorndb.New(s.db).ListDVRsWithReclaimedSegmentsAfter(listCtx, foghorndb.ListDVRsWithReclaimedSegmentsAfterParams{
		AfterHash: s.repairAfter, PageSize: misreclaimRepairPage,
	})
	cancel()
	if err != nil {
		s.logger.WithError(err).Warn("Reclaimed segment repair: list recordings failed")
		return
	}
	checksLeft := misreclaimRepairChecksMax
	pagesLeft := misreclaimRepairPagesMax
	for _, rec := range page {
		if s.repairRecording != rec.ArtifactHash {
			s.repairRecording, s.repairFrom = rec.ArtifactHash, 0
		}
		for finished := false; !finished; {
			if ctx.Err() != nil || checksLeft <= 0 || pagesLeft <= 0 {
				return
			}
			pagesLeft--
			var checked int
			checked, finished, err = s.repairReclaimedPage(ctx, rec.TenantID, rec.ArtifactHash, checksLeft)
			checksLeft -= checked
			if errors.Is(err, errRepairLookup) {
				return
			}
			if err != nil {
				s.logger.WithError(err).WithField("dvr_hash", rec.ArtifactHash).
					Warn("Reclaimed segment repair: recording skipped until its next turn")
				s.repairAfter = rec.ArtifactHash
				return
			}
		}
		s.repairAfter = rec.ArtifactHash
	}
	if len(page) < misreclaimRepairPage {
		s.repairAfter = ""
	}
}

var errRepairLookup = errors.New("storage lookup failed")

// repairReclaimedPage checks the next page of one recording's reclaimed
// segments, looking up at most budget objects, and corrects the ones storage
// contradicts. It moves repairFrom behind the last segment it checked and
// returns how many objects it looked up and whether the recording is finished.
func (s *ChapterReclaimSweep) repairReclaimedPage(ctx context.Context, tenantID, dvrHash string, budget int) (int, bool, error) {
	rows, err := s.listReclaimedPage(ctx, dvrHash, s.repairFrom)
	if err != nil {
		return 0, false, err
	}
	var stored, lost []string
	var lookupErr error
	next, checked := s.repairFrom, 0
	finished := len(rows) < misreclaimRepairSegments
	for _, row := range rows {
		if !reclaimedRowSuspect(row) {
			next = row.Sequence + 1
			continue
		}
		if row.S3Key == "" {
			lost = append(lost, row.SegmentName)
			next = row.Sequence + 1
			continue
		}
		if checked >= budget || ctx.Err() != nil {
			finished = false
			break
		}
		checked++
		next = row.Sequence + 1
		headCtx, headCancel := context.WithTimeout(ctx, chapterReclaimRequestTimeout)
		exists, headErr := s.s3Exists.Exists(headCtx, row.S3Key)
		headCancel()
		if headErr != nil {
			s.logger.WithError(headErr).WithField("s3_key", row.S3Key).Warn("Reclaimed segment repair: storage lookup failed; checked again on the recording's next turn")
			finished, lookupErr = false, errRepairLookup
			break
		}
		if exists {
			stored = append(stored, row.SegmentName)
		} else {
			lost = append(lost, row.SegmentName)
		}
	}
	if len(stored) > 0 || len(lost) > 0 {
		restoreCtx, restoreCancel := context.WithTimeout(ctx, chapterReclaimRequestTimeout)
		changed, restoreErr := s.restoreMisreclaimed(restoreCtx, tenantID, dvrHash, stored, lost)
		restoreCancel()
		if restoreErr != nil {
			return checked, false, fmt.Errorf("correct %d stored and %d lost segments: %w", len(stored), len(lost), restoreErr)
		}
		s.logger.WithFields(logging.Fields{"dvr_hash": dvrHash, "stored": len(stored), "lost": len(lost), "changed": changed}).
			Warn("Reclaimed segment repair: corrected reclaimed segments whose copies were not deleted")
	}
	s.repairFrom = next
	return checked, finished, lookupErr
}

// listReclaimedPage returns one page of a recording's reclaimed segments, each
// with what the artifact of its owning chapter holds.
func (s *ChapterReclaimSweep) listReclaimedPage(ctx context.Context, dvrHash string, from int64) ([]foghorndb.ListReclaimableDVRSegmentsRow, error) {
	q := foghorndb.New(s.db)
	listCtx, cancel := context.WithTimeout(ctx, chapterReclaimRequestTimeout)
	defer cancel()
	segments, err := q.ListReclaimedDVRSegmentsFrom(listCtx, foghorndb.ListReclaimedDVRSegmentsFromParams{
		ArtifactHash: dvrHash, FromSequence: from, PageSize: misreclaimRepairSegments,
	})
	if err != nil {
		return nil, fmt.Errorf("list reclaimed segments: %w", err)
	}
	if len(segments) == 0 {
		return nil, nil
	}
	first, last := segments[0].MediaStartMs, segments[0].MediaStartMs
	for _, seg := range segments {
		first, last = min(first, seg.MediaStartMs), max(last, seg.MediaStartMs)
	}
	chapters, err := q.ListDVRChapterArtifactsBetween(listCtx, foghorndb.ListDVRChapterArtifactsBetweenParams{
		ArtifactHash: dvrHash, FirstMediaStartMs: first, LastMediaStartMs: last,
	})
	if err != nil {
		return nil, fmt.Errorf("list chapters of reclaimed segments: %w", err)
	}
	rows := make([]foghorndb.ListReclaimableDVRSegmentsRow, 0, len(segments))
	for _, seg := range segments {
		row := foghorndb.ListReclaimableDVRSegmentsRow{
			SegmentName: seg.SegmentName, S3Key: seg.S3Key, Sequence: seg.Sequence,
			MediaStartMs: seg.MediaStartMs, MediaEndMs: seg.MediaEndMs, DropReason: seg.DropReason,
		}
		for _, c := range slices.Backward(chapters) {
			if c.StartMs <= seg.MediaStartMs && c.EndMs > seg.MediaStartMs {
				row.OwnerState = c.State
				row.OwnerMediaStartMs, row.OwnerMediaEndMs = c.ActualMediaStartMs, c.ActualMediaEndMs
				row.OwnerSourceMaxSequence, row.OwnerSourceOmittedSequences = c.SourceMaxSequence, c.SourceOmittedSequences
				row.OwnerMediaUnrecorded = c.MediaUnrecorded
				break
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// reclaimedRowSuspect reports whether a reclaimed row may not describe
// deleted copies held by the chapter artifact: its node never acknowledged a
// local delete (it was only presumed lost because its upload had not
// finished), or the finalized artifact of its owning chapter provably lacks
// it. A row of a chapter that records no provenance is not provably lacking:
// it stays as it is. Nor is a row of a chapter whose media an operator restore
// replaced before a settle recorded what that media holds: the settle names the
// rows the restored file holds, and judges the rest then.
func reclaimedRowSuspect(row foghorndb.ListReclaimableDVRSegmentsRow) bool {
	if row.DropReason == control.DVRSegmentDropUploadUnfinished {
		return true
	}
	if row.OwnerMediaUnrecorded {
		return false
	}
	switch row.OwnerState {
	case "":
		return true
	case control.ChapterStateFrozen, control.ChapterStateReclaimed:
	default:
		return false
	}
	if !row.OwnerMediaStartMs.Valid || !row.OwnerMediaEndMs.Valid {
		return true
	}
	return row.MediaStartMs < row.OwnerMediaStartMs.Int64 || row.MediaEndMs > row.OwnerMediaEndMs.Int64 ||
		slices.Contains(row.OwnerSourceOmittedSequences, row.Sequence) ||
		(row.OwnerSourceMaxSequence.Valid && row.Sequence > row.OwnerSourceMaxSequence.Int64)
}
