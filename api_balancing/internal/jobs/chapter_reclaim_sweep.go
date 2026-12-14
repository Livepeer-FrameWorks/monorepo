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

const (
	chapterReclaimDefaultTick  = 1 * time.Minute
	chapterReclaimBatchMax     = 20
	chapterReclaimFreshness    = 5 * time.Minute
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
// DeleteKeys returns the keys that are not known to be deleted with their
// error; a missing key counts as deleted.
type S3SegmentDeleter interface {
	DeleteKeys(ctx context.Context, keys []string) map[string]error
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

	// Catch finalized chapters that never flipped dtsh_synced. The
	// Helmsman-side retry goroutine survives only that process; if
	// Helmsman restarted between finalize and DTSH success, the
	// chapter stays in 'finalized' indefinitely. Foghorn re-triggers
	// here so the freeze pipeline runs even across restarts. Helmsman's
	// vod SyncDtshOnly branch regenerates the sidecar on demand when
	// it isn't already on disk.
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
		s.triggerDtshSync(nodeID, artifactHash, "vod", filePath)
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
	started, err := control.MarkChapterReclaimStarted(stepCtx, c.ChapterID, chapterReclaimFreshness)
	cancel()
	if err != nil {
		return err
	}
	if !started {
		return nil
	}

	stepCtx, cancel = step()
	parentNode, err := s.readRecordingNode(stepCtx, c.ArtifactHash)
	cancel()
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
		stepCtx, cancel = step()
		pending, listErr := s.listSegmentsAwaitingLocalDelete(stepCtx, c.ArtifactHash, c.StartMs, c.EndMs)
		cancel()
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
		stepCtx, cancel = step()
		pending, listErr := s.listSegmentsAwaitingLocalDelete(stepCtx, c.ArtifactHash, c.StartMs, c.EndMs)
		cancel()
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
			if ctx.Err() != nil {
				return ctx.Err()
			}
			stepCtx, cancel = step()
			upErr := s.markSegmentOrphanUnreachable(stepCtx, c.ArtifactHash, seg.name)
			cancel()
			if upErr != nil {
				s.logger.WithError(upErr).WithField("segment_name", seg.name).Warn("Chapter reclaim: orphan-unreachable ledger update failed")
			}
		}
	}

	// Phase B: delete the S3 recovery objects for segments whose local
	// file is no longer authoritative — deleted_local (Helmsman acked
	// the delete via DVRSegmentDropped) or orphan_unreachable (Foghorn
	// presumed the node gone past grace). Both states transition to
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
	name  string
	s3Key string
}

// listSegmentsAwaitingLocalDelete returns the segments overlapping
// [startMs, endMs) that are still uploaded/pending/failed_upload (Helmsman
// has not acknowledged a local delete) and that reclaimEligible admits.
//
// Phase A targets these — Foghorn sends ReclaimDVRSegment and waits
// for Helmsman's DVRSegmentDropped ack before touching S3 or ledger.
func (s *ChapterReclaimSweep) listSegmentsAwaitingLocalDelete(ctx context.Context, dvrHash string, startMs, endMs int64) ([]evictableSegment, error) {
	return s.querySegmentsByStatus(ctx, dvrHash, startMs, endMs, []string{"uploaded", "pending", "failed_upload"})
}

// listSegmentsAwaitingS3Delete returns the segments overlapping
// [startMs, endMs) whose local file is no longer authoritative and that
// reclaimEligible admits: Helmsman acknowledged the delete (deleted_local),
// Foghorn presumed the node gone past grace (orphan_unreachable), or the
// local file was lost before finalization (lost_local). Phase B deletes the
// recovery-bridge S3 object for each and transitions the row to 'reclaimed'.
// lost_local rows have no Phase A work because there is no local file left
// for Helmsman to delete.
func (s *ChapterReclaimSweep) listSegmentsAwaitingS3Delete(ctx context.Context, dvrHash string, startMs, endMs int64) ([]evictableSegment, error) {
	return s.querySegmentsByStatus(ctx, dvrHash, startMs, endMs, []string{"deleted_local", "orphan_unreachable", "lost_local"})
}

func (s *ChapterReclaimSweep) querySegmentsByStatus(ctx context.Context, dvrHash string, startMs, endMs int64, statuses []string) ([]evictableSegment, error) {
	rows, err := s.listReclaimCandidates(ctx, dvrHash, startMs, endMs, statuses)
	if err != nil {
		return nil, err
	}
	var out []evictableSegment
	for _, row := range rows {
		if reclaimEligible(row) {
			out = append(out, evictableSegment{name: row.SegmentName, s3Key: row.S3Key})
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
// exist nowhere afterwards. The artifact lacks a segment that lies outside
// its media span (a lost tail the dispatch trimmed, which the node may still
// upload) or that was recorded after the finalize attempt read the ledger
// (sequence above source_max_sequence). A chapter dispatched before
// source_max_sequence existed falls back to the segment's creation time
// against its last finalize heartbeat.
func segmentInChapterArtifact(row foghorndb.ListReclaimableDVRSegmentsRow) bool {
	if row.OwnerState != control.ChapterStateFrozen && row.OwnerState != control.ChapterStateReclaimed {
		return false
	}
	if !row.OwnerMediaStartMs.Valid || !row.OwnerMediaEndMs.Valid {
		return false
	}
	if row.MediaStartMs < row.OwnerMediaStartMs.Int64 || row.MediaEndMs > row.OwnerMediaEndMs.Int64 {
		return false
	}
	if row.OwnerSourceMaxSequence.Valid {
		return row.Sequence <= row.OwnerSourceMaxSequence.Int64
	}
	return row.OwnerFinalizeStartedAt.Valid && !row.CreatedAt.After(row.OwnerFinalizeStartedAt.Time)
}

func (s *ChapterReclaimSweep) markSegmentsReclaimed(ctx context.Context, dvrHash string, segmentNames []string) error {
	return foghorndb.New(s.db).MarkDVRSegmentsReclaimed(ctx, foghorndb.MarkDVRSegmentsReclaimedParams{ArtifactHash: dvrHash, SegmentNames: segmentNames})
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

// markReclaimedIfRangeComplete advances the chapter to 'reclaimed' once no
// segment overlapping it that a chapter artifact holds is left unreclaimed.
// Segments no artifact holds stay in the ledger, on the node and in S3; they
// do not hold the chapter back.
func (s *ChapterReclaimSweep) markReclaimedIfRangeComplete(ctx context.Context, c control.DVRChapterRow) error {
	rows, err := s.listReclaimCandidates(ctx, c.ArtifactHash, c.StartMs, c.EndMs, chapterReclaimUnsettledStatuses)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if segmentInChapterArtifact(row) {
			// Helmsman ack-by-action: the next tick reads the updated rows.
			return nil
		}
	}
	return control.MarkChapterReclaimed(ctx, c.ChapterID)
}

// chapterReclaimUnsettledStatuses are the ledger states other than 'reclaimed'.
var chapterReclaimUnsettledStatuses = []string{"pending", "uploaded", "failed_upload", "deleted_local", "orphan_unreachable", "lost_local"}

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
