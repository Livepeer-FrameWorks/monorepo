package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
// finalization.
//
// Two side effects per eligible segment:
//   1. Helmsman deletes the local TS file (idempotent).
//   2. Foghorn deletes the recovery-bridge S3 object directly.
//
// Once all segments in a chapter's range are reclaimed (or were
// already lost), the chapter transitions to state='reclaimed' — the
// row stays as range metadata; playback uses the chapter artifact.
//
// reclaim_started_at gates concurrent workers so a tick can't issue
// duplicate Helmsman orders.

const (
	chapterReclaimDefaultTick  = 1 * time.Minute
	chapterReclaimBatchMax     = 20
	chapterReclaimFreshness    = 5 * time.Minute
	chapterReclaimPerArtifact  = 30 * time.Second
	chapterReclaimSegmentBatch = 100
	// chapterReclaimOrderMax caps the local deletes one chapter pass orders.
	// Each ordered segment becomes a durable report on Helmsman.
	chapterReclaimOrderMax = 500
	// How long a chapter must have existed without a live recording
	// node before the reclaim sweep gives up on getting a Helmsman ack
	// for Phase A and marks segments orphan_unreachable so Phase B
	// (S3 delete) can run. Bounded above by how long a brief node
	// restart could plausibly take so we don't presume a node gone
	// while it's just rebooting.
	chapterReclaimAbandonNodeGrace = 4 * time.Hour
)

type ChapterReclaimSweepConfig struct {
	DB       *sql.DB
	Logger   logging.Logger
	S3Delete S3SegmentDeleter
	Interval time.Duration
	// IsLeader reports whether this replica holds cell leadership. Nil means
	// this replica runs alone.
	IsLeader func() bool
}

// S3SegmentDeleter abstracts the recovery-bridge S3 object deletion.
// Implementations are expected to be idempotent (NotFound == success).
type S3SegmentDeleter interface {
	Delete(ctx context.Context, key string) error
}

type ChapterReclaimSweep struct {
	db       *sql.DB
	logger   logging.Logger
	s3       S3SegmentDeleter
	interval time.Duration
	isLeader func() bool
	stopCh   chan struct{}
	wg       sync.WaitGroup

	triggerDtshSync func(nodeID, artifactHash, artifactType, filePath string)
	sendReclaim     func(nodeID string, req *ipcpb.ReclaimDVRSegment) error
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
		interval: interval,
		isLeader: cfg.IsLeader,
		stopCh:   make(chan struct{}),
		// The sweep only handles chapters without a stored index, so it names no version to replace one with.
		triggerDtshSync: func(nodeID, artifactHash, artifactType, filePath string) {
			control.TriggerDtshSync(nodeID, artifactHash, artifactType, filePath, nil)
		},
		sendReclaim: control.SendReclaimDVRSegment,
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

func (s *ChapterReclaimSweep) run() {
	defer s.wg.Done()
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	firstTick := time.NewTimer(45 * time.Second)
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
	ctx, cancel := stoppable(s.stopCh, 5*time.Minute)
	defer cancel()

	chapters, err := control.ListChaptersNeedingReclaim(ctx, chapterReclaimBatchMax, chapterReclaimFreshness)
	if err != nil {
		s.logger.WithError(err).Warn("Chapter reclaim sweep: list failed")
		return
	}
	for _, c := range chapters {
		chCtx, chCancel := context.WithTimeout(ctx, chapterReclaimPerArtifact)
		// MarkChapterReclaimStarted is the durable cross-replica claim. Keep
		// Helmsman sends and S3 deletes outside any advisory-lock transaction.
		if err := s.reclaimChapter(chCtx, c); err != nil {
			s.logger.WithError(err).WithField("chapter_id", c.ChapterID).Warn("Chapter reclaim failed")
		}
		chCancel()
	}

	// Catch finalized chapters that never flipped dtsh_synced. The
	// Helmsman-side retry goroutine survives only that process; if
	// Helmsman restarted between finalize and DTSH success, the
	// chapter stays in 'finalized' indefinitely. Foghorn re-triggers
	// here so the freeze pipeline runs even across restarts. Helmsman's
	// vod SyncDtshOnly branch regenerates the sidecar on demand when
	// it isn't already on disk.
	s.retryFinalizedChapterDTSH(ctx)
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
		s.triggerDtshSync(nodeID, artifactHash, "vod", filePath)
	}
}

// reclaimChapter runs the two-phase reclaim contract for one chapter:
//
//	Phase A — Helmsman side. Send ReclaimDVRSegment for each segment
//	          still 'uploaded'/'pending'. Helmsman deletes the local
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
// When all segments overlapping the chapter are 'reclaimed' or
// terminally lost after recovery, the chapter advances to
// state='reclaimed'.
func (s *ChapterReclaimSweep) reclaimChapter(ctx context.Context, c control.DVRChapterRow) error {
	started, err := control.MarkChapterReclaimStarted(ctx, c.ChapterID, chapterReclaimFreshness)
	if err != nil {
		return err
	}
	if !started {
		return nil
	}

	parentNode, err := s.readRecordingNode(ctx, c.ArtifactHash)
	if err != nil {
		return err
	}

	// Phase A: Helmsman-side local delete. With a live recording node
	// we send the Helmsman a delete order and let DVRSegmentDropped
	// transition the ledger row to deleted_local. Without one we mark
	// the segment orphan_unreachable Foghorn-side (distinct authority
	// from deleted_local) so Phase B can still clean up the S3 temp
	// objects; startup reconcile reconciles the disk on node rejoin.
	// Orphan-unreachable only kicks in once the chapter has been frozen
	// long enough that a brief node restart would have come back.
	if parentNode != "" {
		pending, listErr := s.listSegmentsAwaitingLocalDelete(ctx, c.ArtifactHash, c.StartMs, c.EndMs)
		if listErr != nil {
			return listErr
		}
		if !s.orderLocalDeletes(parentNode, c, pending) {
			return nil
		}
	} else {
		// Recording node is gone. Wait until the chapter has been
		// FROZEN long enough that the node is presumed lost (not just
		// briefly restarting). frozen_at is the right anchor: a
		// long-running chapter that froze 30 seconds ago shouldn't
		// skip Phase A, and a short chapter that froze hours ago
		// shouldn't keep waiting. Once past the grace period, mark
		// the non-terminal overlapping segments deleted_local
		// directly so Phase B can clean up their S3 recovery objects.
		anchor := c.FrozenAt.Time
		if !c.FrozenAt.Valid {
			anchor = c.CreatedAt
		}
		if time.Since(anchor) < chapterReclaimAbandonNodeGrace {
			s.logger.WithFields(logging.Fields{
				"dvr_hash":      c.ArtifactHash,
				"chapter_id":    c.ChapterID,
				"grace_minutes": int(chapterReclaimAbandonNodeGrace.Minutes()),
			}).Debug("Chapter reclaim: no recording node, still within grace; awaiting next tick")
			return nil
		}
		pending, listErr := s.listSegmentsAwaitingLocalDelete(ctx, c.ArtifactHash, c.StartMs, c.EndMs)
		if listErr != nil {
			return listErr
		}
		if len(pending) > 0 {
			s.logger.WithFields(logging.Fields{
				"dvr_hash":   c.ArtifactHash,
				"chapter_id": c.ChapterID,
				"orphaned":   len(pending),
			}).Warn("Chapter reclaim: recording node gone past grace; marking segments orphan_unreachable")
		}
		for _, seg := range pending {
			if upErr := s.markSegmentOrphanUnreachable(ctx, c.ArtifactHash, seg.name); upErr != nil {
				s.logger.WithError(upErr).WithField("segment_name", seg.name).Warn("Chapter reclaim: orphan-unreachable ledger update failed")
			}
		}
	}

	// Phase B: delete the S3 recovery objects for segments whose local
	// file is no longer authoritative — deleted_local (Helmsman acked
	// the delete via DVRSegmentDropped) or orphan_unreachable (Foghorn
	// presumed the node gone past grace). Both states transition to
	// 'reclaimed' once the S3 object is gone.
	acked, err := s.listSegmentsAwaitingS3Delete(ctx, c.ArtifactHash, c.StartMs, c.EndMs)
	if err != nil {
		return err
	}
	if err := s.deleteRecoveryObjects(ctx, c.ArtifactHash, acked); err != nil {
		return err
	}

	return s.markReclaimedIfRangeComplete(ctx, c)
}

// orderLocalDeletes sends nodeID the local delete orders for the first
// chapterReclaimOrderMax pending segments and reports whether every order was
// sent. pending is ordered oldest media first, so segments a live recording's
// rolling manifest still lists come last, and a pass that runs before the
// reports of the previous one land orders the same segments again instead of
// adding more.
func (s *ChapterReclaimSweep) orderLocalDeletes(nodeID string, c control.DVRChapterRow, pending []evictableSegment) bool {
	pending = pending[:min(len(pending), chapterReclaimOrderMax)]
	for i := 0; i < len(pending); i += chapterReclaimSegmentBatch {
		batch := pending[i:min(i+chapterReclaimSegmentBatch, len(pending))]
		names := make([]string, 0, len(batch))
		for _, seg := range batch {
			names = append(names, seg.name)
		}
		req := &ipcpb.ReclaimDVRSegment{
			RequestId:    fmt.Sprintf("chapter-reclaim-%s-%d", c.ChapterID, i),
			DvrHash:      c.ArtifactHash,
			SegmentNames: names,
		}
		if err := s.sendReclaim(nodeID, req); err != nil {
			s.logger.WithError(err).WithFields(logging.Fields{
				"dvr_hash":  c.ArtifactHash,
				"node_id":   nodeID,
				"batch_len": len(names),
			}).Warn("Chapter reclaim: Helmsman send failed; will retry on next tick")
			return false
		}
	}
	return true
}

// deleteRecoveryObjects deletes each segment's S3 recovery object and moves
// its ledger row to 'reclaimed'. It stops when ctx ends: the remaining
// segments stay listed for the next pass.
func (s *ChapterReclaimSweep) deleteRecoveryObjects(ctx context.Context, dvrHash string, segments []evictableSegment) error {
	for _, seg := range segments {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("delete recovery objects: %w", err)
		}
		if seg.s3Key != "" && s.s3 != nil {
			if err := s.s3.Delete(ctx, seg.s3Key); err != nil {
				s.logger.WithError(err).WithField("s3_key", seg.s3Key).Warn("Chapter reclaim: S3 delete failed; will retry")
				continue
			}
		}
		if err := s.markSegmentReclaimed(ctx, dvrHash, seg.name); err != nil {
			s.logger.WithError(err).WithField("segment_name", seg.name).Warn("Chapter reclaim: ledger update failed")
		}
	}
	return nil
}

type evictableSegment struct {
	name  string
	s3Key string
}

// listSegmentsAwaitingLocalDelete returns segments overlapping
// [startMs, endMs) that:
//   - are still uploaded/pending (Helmsman hasn't ack'd a local delete), AND
//   - every overlapping chapter is in {frozen, reclaimed}.
//
// Phase A targets these — Foghorn sends ReclaimDVRSegment and waits
// for Helmsman's DVRSegmentDropped ack before touching S3 or ledger.
func (s *ChapterReclaimSweep) listSegmentsAwaitingLocalDelete(ctx context.Context, dvrHash string, startMs, endMs int64) ([]evictableSegment, error) {
	return s.querySegmentsByStatus(ctx, dvrHash, startMs, endMs, []string{"uploaded", "pending", "failed_upload"})
}

// listSegmentsAwaitingS3Delete returns segments overlapping
// [startMs, endMs) where the local file is no longer authoritative:
// either Helmsman acknowledged the delete (deleted_local), Foghorn
// presumed the node gone past grace (orphan_unreachable), or the local
// file was already lost before finalization (lost_local). Phase B deletes
// the recovery-bridge S3 object for each and transitions the row to
// 'reclaimed'. lost_local rows have no Phase A work because there is no
// local file left for Helmsman to delete.
func (s *ChapterReclaimSweep) listSegmentsAwaitingS3Delete(ctx context.Context, dvrHash string, startMs, endMs int64) ([]evictableSegment, error) {
	return s.querySegmentsByStatus(ctx, dvrHash, startMs, endMs, []string{"deleted_local", "orphan_unreachable", "lost_local"})
}

func (s *ChapterReclaimSweep) querySegmentsByStatus(ctx context.Context, dvrHash string, startMs, endMs int64, statuses []string) ([]evictableSegment, error) {
	rows, err := foghorndb.New(s.db).ListReclaimableDVRSegments(ctx, foghorndb.ListReclaimableDVRSegmentsParams{
		ArtifactHash: dvrHash,
		RangeStartMs: startMs,
		RangeEndMs:   endMs,
		Statuses:     statuses,
	})
	if err != nil {
		return nil, fmt.Errorf("list segments by status %v: %w", statuses, err)
	}
	var out []evictableSegment
	for _, row := range rows {
		out = append(out, evictableSegment{name: row.SegmentName, s3Key: row.S3Key})
	}
	return out, nil
}

func (s *ChapterReclaimSweep) markSegmentReclaimed(ctx context.Context, dvrHash, segmentName string) error {
	return foghorndb.New(s.db).MarkDVRSegmentReclaimed(ctx, foghorndb.MarkDVRSegmentReclaimedParams{ArtifactHash: dvrHash, SegmentName: segmentName})
}

// markSegmentOrphanUnreachable is the recording-node-abandoned escape
// hatch: Foghorn marks segments orphan_unreachable when the node hosting
// the local TS file is gone past the chapter reclaim grace. The state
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

func (s *ChapterReclaimSweep) markReclaimedIfRangeComplete(ctx context.Context, c control.DVRChapterRow) error {
	pending, err := foghorndb.New(s.db).CountUnreclaimedDVRSegments(ctx, foghorndb.CountUnreclaimedDVRSegmentsParams{ArtifactHash: c.ArtifactHash, RangeEndMs: c.EndMs, RangeStartMs: c.StartMs})
	if err != nil {
		return err
	}
	if pending > 0 {
		// Helmsman ack-by-action: the next tick reads the updated rows.
		return nil
	}
	return control.MarkChapterReclaimed(ctx, c.ChapterID)
}

// readRecordingNode returns the node currently hosting the recording's
// local TS segments. Returns "" when the latest non-orphaned row is for
// a node that is no longer alive — the caller's abandon-grace branch
// then takes over so a stale artifact_nodes row can never wedge reclaim.
func (s *ChapterReclaimSweep) readRecordingNode(ctx context.Context, dvrHash string) (string, error) {
	nodeID, err := foghorndb.New(s.db).LatestRecordingNode(ctx, dvrHash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if nodeID == "" {
		return "", nil
	}
	if !nodeAlive(nodeID) {
		return "", nil
	}
	return nodeID, nil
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
