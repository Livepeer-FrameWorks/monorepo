package jobs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Polls foghorn.dvr_chapters for rows in state='closed' (or stuck in
// 'finalizing' past the dispatch timeout) and dispatches a
// ProcessingJobRequest{job_type="dvr_chapter_finalize"} to the
// recording-origin Helmsman. Helmsman remuxes the chapter's TS range
// to a canonical .mkv VOD artifact via processing+<hash>; MistProc on
// that boot produces the spritesheet/poster/Chandler thumbnail tracks.
// A later vod+<hash> boot generates only the .dtsh sidecar. Freeze +
// dtsh_synced carry the chapter to state='frozen'; chapter_reclaim_sweep
// then deletes source segments and advances to 'reclaimed'. The durable
// chapter attempt CAS serializes ownership across Foghorn replicas; Helmsman's
// per-stream pending-job reservation serializes media work on a node.
//
// Each finalize takes one of the target node's processing slots
// (control.SendProcessingJob). A chapter whose recording origin has no free
// slot stays closed and is picked up by a later tick; it uses no attempt.
//
// Dispatch timeout: chapter intervals can be hours; we picked
// max(2*chapter_duration, 30 minutes) capped at 24h, which goes in the
// ProcessingJobRequest.deadline_unix_ms. The same value drives the
// stuck-finalizing recovery probe so a Helmsman that died mid-job
// doesn't park the chapter forever.

const (
	chapterFinalizationDefaultTick      = 30 * time.Second
	chapterFinalizationDispatchBatchMax = 20
	// A tick reads up to chapterFinalizationListMax chapters so chapters of
	// other nodes are reached past a backlog waiting for one node's slots.
	chapterFinalizationListMax     = 200
	chapterFinalizationMaxAttempts = 5
	chapterFinalizationMinTimeout  = 30 * time.Minute
	chapterFinalizationMaxTimeout  = 24 * time.Hour
	// A chapter whose attempt failed waits chapterFinalizationRetryBackoff
	// before its next dispatch, doubling per failure since its last reset up
	// to chapterFinalizationRetryBackoffMax: the attempt budget then spans
	// more than an hour of a node's trouble instead of minutes.
	chapterFinalizationRetryBackoff    = 5 * time.Minute
	chapterFinalizationRetryBackoffMax = time.Hour
	chapterRecoveryURLTTL              = 6 * time.Hour
)

type ChapterFinalizationQueueConfig struct {
	DB              *sql.DB
	Logger          logging.Logger
	Interval        time.Duration
	GatewayResolver GatewayResolver
	ConfigCacher    ProcessConfigCacher
}

type ChapterFinalizationQueue struct {
	db              *sql.DB
	logger          logging.Logger
	interval        time.Duration
	stopCh          chan struct{}
	wakeCh          chan struct{}
	wg              sync.WaitGroup
	gatewayResolver GatewayResolver
	configCacher    ProcessConfigCacher
}

var (
	chapterFinalizeWakeMu    sync.Mutex
	chapterFinalizeWakeChans = map[chan struct{}]struct{}{}
)

// presignArtifactGET is a seam over control.GeneratePresignedGETForArtifact so
// buildSegmentRefs' status routing (and the transient-failure-is-retryable
// invariant) can be tested without a live S3 signer.
var presignArtifactGET = control.GeneratePresignedGETForArtifact

func NewChapterFinalizationQueue(cfg ChapterFinalizationQueueConfig) *ChapterFinalizationQueue {
	interval := cfg.Interval
	if interval == 0 {
		interval = chapterFinalizationDefaultTick
	}
	return &ChapterFinalizationQueue{
		db:              cfg.DB,
		logger:          cfg.Logger,
		interval:        interval,
		stopCh:          make(chan struct{}),
		wakeCh:          make(chan struct{}, 1),
		gatewayResolver: cfg.GatewayResolver,
		configCacher:    cfg.ConfigCacher,
	}
}

func (q *ChapterFinalizationQueue) Start() {
	registerChapterFinalizationWake(q.wakeCh)
	q.wg.Add(1)
	go q.run()
	q.logger.WithField("interval_seconds", int(q.interval.Seconds())).Info("Chapter finalization queue started")
}

func (q *ChapterFinalizationQueue) Stop() {
	unregisterChapterFinalizationWake(q.wakeCh)
	close(q.stopCh)
	q.wg.Wait()
	q.logger.Info("Chapter finalization queue stopped")
}

func (q *ChapterFinalizationQueue) run() {
	defer q.wg.Done()
	ticker := NewJobTicker("chapter-finalization", q.interval, 0)
	defer ticker.Stop()

	q.tick()

	for {
		select {
		case <-ticker.C:
			q.tick()
		case <-q.wakeCh:
			q.tick()
		case <-q.stopCh:
			return
		}
	}
}

func registerChapterFinalizationWake(ch chan struct{}) {
	chapterFinalizeWakeMu.Lock()
	defer chapterFinalizeWakeMu.Unlock()
	chapterFinalizeWakeChans[ch] = struct{}{}
}

func unregisterChapterFinalizationWake(ch chan struct{}) {
	chapterFinalizeWakeMu.Lock()
	defer chapterFinalizeWakeMu.Unlock()
	delete(chapterFinalizeWakeChans, ch)
}

// NotifyChapterFinalizationQueued wakes local chapter finalizers after a
// chapter row enters the closed state. Polling remains recovery for HA peers.
func NotifyChapterFinalizationQueued() {
	chapterFinalizeWakeMu.Lock()
	defer chapterFinalizeWakeMu.Unlock()
	for ch := range chapterFinalizeWakeChans {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// listChaptersToFinalize lists the chapters the queue dispatches now.
func listChaptersToFinalize(ctx context.Context, limit int) ([]control.DVRChapterRow, error) {
	return control.ListChaptersNeedingFinalization(ctx, control.ChapterFinalizationListing{
		Limit: limit, MinTimeout: chapterFinalizationMinTimeout, MaxTimeout: chapterFinalizationMaxTimeout,
		RetryBackoff: chapterFinalizationRetryBackoff, RetryBackoffMax: chapterFinalizationRetryBackoffMax,
	})
}

func (q *ChapterFinalizationQueue) tick() {
	ctx, cancel := stoppable(q.stopCh, 5*time.Minute)
	defer cancel()

	var chapters []control.DVRChapterRow
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var listErr error
		chapters, listErr = listChaptersToFinalize(ctx, chapterFinalizationListMax)
		return listErr
	})
	if err != nil {
		q.logger.WithError(err).Warn("Chapter finalization queue: list failed")
		return
	}
	dispatched := 0
	for _, c := range chapters {
		if dispatched >= chapterFinalizationDispatchBatchMax || ctx.Err() != nil {
			break
		}
		dispatchCtx, dispatchCancel := context.WithTimeout(ctx, 2*time.Minute)
		// Remote policy lookup, playback-ID minting, and node dispatch must
		// never run inside a database lock transaction. ClaimDVRChapterFinalization
		// is the durable cross-replica ownership gate before the request is sent.
		sent, err := q.dispatchChapterAttempt(dispatchCtx, c)
		if err != nil {
			q.logger.WithError(err).WithField("chapter_id", c.ChapterID).Warn("Chapter finalization dispatch failed")
		}
		if sent {
			dispatched++
		}
		dispatchCancel()
	}
}

// finalizeProcessesJSON turns Commodore's dvr_finalize process policy into the
// config the edge runs. A chapter finalize is one pass over a drained source,
// like a processing job: a process that finished its pass (Thumbs ends with
// "VOD sprite sheet complete") must not be supervisor-restarted. A restarted
// producer re-adds its output tracks after the recording header is written,
// or raises the buffer's output expectation to tracks that never arrive, and
// either one fails the finalize. The Livepeer broadcaster list is filled here
// because Commodore returns the policy without broadcasters by design.
func (q *ChapterFinalizationQueue) finalizeProcessesJSON(processesJSON string) string {
	if processesJSON == "" {
		return ""
	}
	processesJSON = mist.DisableProcessRestarts(processesJSON)
	if q.gatewayResolver != nil {
		processesJSON = q.gatewayResolver.ApplyLivepeerBroadcasters(processesJSON)
		processesJSON = q.gatewayResolver.ApplyLivepeerWorkload(processesJSON, mist.WorkloadVOD)
	}
	return processesJSON
}

// dispatchChapter runs one finalize attempt for a single chapter row.
// Allocates the playback artifact (idempotent on retry via the
// origin_type/origin_id unique partial index), assembles the source
// segment list, picks the recording-origin node, and sends the
// ProcessingJobRequest. On terminal source-missing, marks the chapter
// failed; transient failures bounce the chapter back to 'closed' so
// the next tick retries.
func (q *ChapterFinalizationQueue) dispatchChapter(ctx context.Context, c control.DVRChapterRow) error {
	_, err := q.dispatchChapterAttempt(ctx, c)
	return err
}

// dispatchChapterAttempt is dispatchChapter; sent reports whether a finalize
// job was delivered to a node.
func (q *ChapterFinalizationQueue) dispatchChapterAttempt(ctx context.Context, c control.DVRChapterRow) (sent bool, err error) {
	// The budget counts the attempts since the last operator reset; the
	// attempt number itself never goes back, it fences every report.
	if c.FinalizeAttempts-c.FinalizeAttemptsAtReset >= chapterFinalizationMaxAttempts {
		return false, q.markChapterFailed(ctx, c, control.ChapterStateFailedPermanent,
			fmt.Sprintf("max attempts (%d) exceeded", chapterFinalizationMaxAttempts), c.FinalizeNodeID.String, c.FinalizeAttempts)
	}

	parent, err := q.readParentDVR(ctx, c.ArtifactHash)
	if err != nil {
		return false, fmt.Errorf("read parent DVR: %w", err)
	}

	// The sweeper closes a chapter at its boundary, before the segment
	// running across that boundary has finished; that segment starts inside
	// the range and belongs to no other chapter. A still-recording chapter
	// waits until the writer is provably past it (chapterLedgerSettled).
	if parent.recordingActive {
		settled, settleErr := chapterLedgerSettled(ctx, c, parent.startedAtMs)
		if settleErr != nil {
			return false, fmt.Errorf("check chapter ledger coverage: %w", settleErr)
		}
		if !settled {
			q.logger.WithFields(logging.Fields{
				"chapter_id": c.ChapterID,
				"dvr_hash":   c.ArtifactHash,
			}).Debug("Chapter finalize: the recording has not written past the chapter yet; awaiting its segments")
			return false, nil
		}
	}

	// The recording origin is the preferred target: its local TS files avoid
	// the S3 recovery fetch, and only it can read a segment not yet in
	// storage. A stale artifact_nodes row pointing at a dead node must not
	// let dispatch repeatedly hit a node that can't process the job, so the
	// origin counts only while alive, processing-capable and in the
	// recording's origin cluster, whose nodes alone may store the chapter. An
	// origin that can process but has no free slot is waited for: sending the
	// chapter to another node would leave out its segments that are only on
	// the origin.
	originUsable, originFull := false, false
	if parent.recordingNode != "" {
		originUsable, originFull = recordingOriginProcessing(parent.recordingNode, parent.originClusterID)
	}
	if originFull {
		q.logger.WithFields(logging.Fields{
			"chapter_id":     c.ChapterID,
			"dvr_hash":       c.ArtifactHash,
			"recording_node": parent.recordingNode,
		}).Debug("Chapter finalize: the recording origin's processing slots are full; awaiting a free slot")
		return false, nil
	}

	segments, err := control.ListDVRSegmentsOwnedByChapter(ctx, c.ArtifactHash, c.StartMs, c.EndMs)
	if err != nil {
		return false, fmt.Errorf("list source segments: %w", err)
	}
	// localNode is the node whose local files the job can read: the recording
	// origin when the job goes there.
	localNode := ""
	if originUsable {
		localNode = parent.recordingNode
	}
	// A segment no node can provide yet is awaited, not lost, until there is
	// proof it can no longer arrive. Settle that proof first so a segment
	// that is gone for good does not stay awaited.
	if hasAwaitedSegment(segments, localNode) {
		settled, settleErr := settleAwaitedSegments(ctx, q.logger, c.ArtifactHash, parent.retentionUntil)
		if settleErr != nil {
			return false, settleErr
		}
		if settled {
			if segments, err = control.ListDVRSegmentsOwnedByChapter(ctx, c.ArtifactHash, c.StartMs, c.EndMs); err != nil {
				return false, fmt.Errorf("list source segments: %w", err)
			}
		}
	}
	if len(segments) == 0 {
		// A stopped recording's chapter with no segment at or after its start
		// lies past the recorded media and is dropped; an empty chapter
		// before later media is a hole and fails as source-missing.
		dropped := false
		if !parent.recordingActive {
			var dropErr error
			if dropped, dropErr = control.DropChapterPastRecordedMedia(ctx, c.ArtifactHash, c.ChapterID); dropErr != nil {
				return false, dropErr
			}
		}
		if dropped {
			q.logger.WithFields(logging.Fields{
				"chapter_id": c.ChapterID,
				"dvr_hash":   c.ArtifactHash,
			}).Info("Chapter finalize: dropped chapter past the recording's last segment")
			return false, nil
		}
		return false, q.markChapterFailed(ctx, c,
			control.ChapterStateFailedSourceMissing,
			"chapter range has no segments", c.FinalizeNodeID.String, c.FinalizeAttempts)
	}
	refs, omitted, missing, refErr := q.buildSegmentRefs(segments, localNode)
	if refErr != nil {
		return false, fmt.Errorf("build segment refs: %w", refErr)
	}
	if missing > 0 {
		return false, q.markChapterFailed(ctx, c,
			control.ChapterStateFailedSourceMissing,
			fmt.Sprintf("%d source segments missing from both local and recovery freeze", missing), c.FinalizeNodeID.String, c.FinalizeAttempts)
	}
	if len(refs) == 0 {
		if hasAwaitedSegment(segments, localNode) {
			// Nothing of the chapter is playable yet and its segments can
			// still arrive; the arrival or proof of their loss decides.
			q.logger.WithFields(logging.Fields{
				"chapter_id":     c.ChapterID,
				"dvr_hash":       c.ArtifactHash,
				"recording_node": parent.recordingNode,
			}).Debug("Chapter finalize: no segment of the chapter is in storage yet; awaiting them")
			return false, nil
		}
		return false, q.markChapterFailed(ctx, c,
			control.ChapterStateFailedSourceMissing,
			"chapter range has no usable source segments", c.FinalizeNodeID.String, c.FinalizeAttempts)
	}
	if len(omitted) > 0 {
		// Replay must not wait on segments that may take arbitrarily long to
		// arrive. The chapter finalizes now with has_gaps; one of these that
		// reaches storage later finalizes it again (RefinalizeChaptersForStoredSegments),
		// and reclaim keeps them meanwhile.
		q.logger.WithFields(logging.Fields{
			"chapter_id":       c.ChapterID,
			"dvr_hash":         c.ArtifactHash,
			"omitted_segments": len(omitted),
		}).Info("Chapter finalize: finalizing without segments that are not in storage; the chapter records has_gaps")
	}

	targetNode := parent.recordingNode
	if !originUsable {
		if targetNode != "" {
			q.logger.WithFields(logging.Fields{
				"chapter_id":     c.ChapterID,
				"dvr_hash":       c.ArtifactHash,
				"recording_node": targetNode,
			}).Info("Chapter finalize: recording origin offline, non-processing or outside the origin cluster; falling back to alternate node via S3 recovery")
		}
		// Thread the DVR's tenant so the alternate node is entitled for it: chapter finalization for tenant
		// A's recording must not land on a cluster not entitled to A (nil tenant would drop the gate).
		altNode, reason, _ := routeProcessingJobWithInventory(ctx, &processingJob{TenantID: parent.tenantID, OriginCluster: parent.originClusterID}, newProcessingTickInventory(false))
		if altNode == "" {
			q.logger.WithFields(logging.Fields{
				"chapter_id": c.ChapterID,
				"dvr_hash":   c.ArtifactHash,
				"reason":     reason,
			}).Debug("Chapter finalize: recording origin gone and no alternate processing node available; awaiting next tick")
			return false, nil
		}
		targetNode = altNode
		q.logger.WithFields(logging.Fields{
			"chapter_id": c.ChapterID,
			"dvr_hash":   c.ArtifactHash,
			"alt_node":   altNode,
		}).Info("Chapter finalize: recording origin gone; dispatching to alternate processing node via S3 recovery")
	}

	playbackHash := chapterPlaybackArtifactHash(c.ChapterID)
	if allocErr := q.ensurePlaybackArtifactRow(ctx, playbackHash, c, parent); allocErr != nil {
		return false, fmt.Errorf("allocate playback artifact: %w", allocErr)
	}

	// Mint (or fetch existing) Commodore-owned public playback_id and
	// cache it on the chapter row. The mint is idempotent on chapter_id
	// so retries reuse the same playback_id. The public playback_id is
	// the contract for chapter playback — if minting fails we must
	// leave the chapter in 'closed' so the next tick retries; we do
	// NOT advance to 'finalizing' without a publicly addressable ID
	// since there is no artifact-hash fallback anymore.
	filename := fmt.Sprintf("dvr-chapter-%s-%d-%d.mkv", c.ArtifactHash, c.StartMs, c.EndMs)
	playbackID, mintErr := q.mintChapterPlaybackID(ctx, c.ChapterID, parent, playbackHash, filename, c.ArtifactHash)
	if mintErr != nil {
		q.logger.WithError(mintErr).WithFields(logging.Fields{
			"chapter_id":    c.ChapterID,
			"artifact_hash": playbackHash,
		}).Warn("Chapter finalization queue: mint playback_id failed; chapter stays closed for retry")
		return false, fmt.Errorf("mint chapter playback_id: %w", mintErr)
	}
	if cacheErr := control.SetChapterPlaybackID(ctx, c.ChapterID, playbackID); cacheErr != nil {
		// Cache-on-chapter-row failure is recoverable on the next read
		// (resolver falls back to Commodore.ResolveChapterPlaybackID
		// directly), but the chapter shouldn't dispatch finalize
		// against a known-stale cache state — log and retry.
		q.logger.WithError(cacheErr).WithField("chapter_id", c.ChapterID).Warn("Chapter finalization queue: cache playback_id on dvr_chapters failed; chapter stays closed for retry")
		return false, fmt.Errorf("cache playback_id on chapter row: %w", cacheErr)
	}

	// Resolve the DVR-finalization processing pipeline BEFORE marking the
	// chapter finalizing. Commodore is the processing-policy authority; this
	// queue stores/applies the resolved snapshot without deriving a local
	// subset. If Commodore is unreachable or returns an error we must leave
	// the chapter in 'closed' so the next queue tick retries.
	if control.CommodoreClient == nil {
		return false, fmt.Errorf("commodore client not configured; cannot resolve tenant processes_json")
	}
	processesJSON := ""
	{
		resp, perr := control.CommodoreClient.GetTenantProcessesJSONForLifecycle(ctx, parent.tenantID, "dvr_finalize", parent.originClusterID, parent.streamID)
		if perr != nil {
			q.logger.WithError(perr).WithFields(logging.Fields{
				"chapter_id":    c.ChapterID,
				"artifact_hash": playbackHash,
			}).Warn("Chapter finalization queue: tenant processes_json lookup failed; chapter stays closed for retry")
			return false, fmt.Errorf("resolve tenant processes_json: %w", perr)
		}
		processesJSON = q.finalizeProcessesJSON(resp.GetProcessesJson())
	}
	// Cache the resolved config for the STREAM_PROCESS trigger that
	// fires when Mist boots the processing+<hash> stream. Mirrors the
	// processing dispatcher.
	if q.configCacher != nil && processesJSON != "" {
		q.configCacher.CacheProcessConfig(playbackHash, processesJSON)
	}

	// MarkChapterFinalizing transitions the chapter AND enqueues the PROCESSING lifecycle in one
	// transaction (durable, atomic) — no separate fire-and-forget emit here.
	attempt, ok, err := control.MarkChapterFinalizing(ctx, c.ChapterID, playbackHash, parent.tenantID, targetNode, processesJSON, refsMaxSequence(refs), omitted, chapterFinalizationDeadline(c))
	if err != nil {
		return false, err
	}
	if !ok {
		// Either advanced past closed already, or another worker
		// re-claimed this stale finalizing row within the same tick.
		return false, nil
	}

	deadline := time.Now().Add(chapterFinalizationDeadline(c)).UnixMilli()
	chapterInt := chapterInternalName(playbackHash)
	req := &ipcpb.ProcessingJobRequest{
		JobId:                    foghorndb.ChapterFinalizeJobID(attempt, c.ChapterID),
		TenantId:                 parent.tenantID,
		ArtifactHash:             playbackHash,
		JobType:                  "dvr_chapter_finalize",
		InternalName:             chapterInt,
		OutputRuntimeName:        "vod+" + chapterInt,
		ProcessesJson:            processesJSON,
		DeadlineUnixMs:           deadline,
		SourceChapterId:          c.ChapterID,
		SourceDvrHash:            c.ArtifactHash,
		SourceStreamInternalName: parent.streamInternalName,
		ChapterStartMs:           c.StartMs,
		ChapterEndMs:             c.EndMs,
		SourceSegments:           refs,
	}
	if err := control.SendProcessingJob(targetNode, req); err != nil {
		if errors.Is(err, control.ErrProcessingSlotsFull) {
			// Another dispatcher took the node's last slot since this chapter
			// was routed. Nothing was sent, so the attempt is not counted.
			if _, refuseErr := control.RefuseChapterFinalizeForCapacity(ctx, c.ChapterID, targetNode, attempt); refuseErr != nil {
				q.logger.WithError(refuseErr).WithField("chapter_id", c.ChapterID).Warn("Chapter finalization queue: roll-back to closed failed")
			}
			return false, nil
		}
		changed, retryErr := control.RetryChapterFinalize(ctx, c.ChapterID, fmt.Sprintf("dispatch failed: %v", err), targetNode, attempt)
		if retryErr != nil {
			q.logger.WithError(retryErr).WithField("chapter_id", c.ChapterID).Warn("Chapter finalization queue: roll-back to closed failed")
		} else if !changed {
			q.logger.WithFields(logging.Fields{
				"chapter_id": c.ChapterID,
				"node_id":    targetNode,
				"attempt":    attempt,
			}).Info("Chapter finalization queue: dispatch rollback ignored after ownership changed")
		}
		return false, fmt.Errorf("dispatch processing job: %w", err)
	}
	q.logger.WithFields(logging.Fields{
		"chapter_id":    c.ChapterID,
		"dvr_hash":      c.ArtifactHash,
		"artifact_hash": playbackHash,
		"node_id":       targetNode,
		"segments":      len(refs),
		"deadline_unix": deadline,
	}).Info("Chapter finalization dispatched")
	return true, nil
}

func (q *ChapterFinalizationQueue) markChapterFailed(ctx context.Context, c control.DVRChapterRow, state, reason, expectedNode string, expectedAttempt int32) error {
	changed, err := control.MarkChapterFailed(ctx, q.logger, control.ChapterFailure{
		ChapterID: c.ChapterID, State: state, Reason: reason, LastError: c.LastFailureReason.String,
		ExpectedNode: expectedNode, ExpectedAttempt: expectedAttempt,
	})
	if err == nil && !changed {
		q.logger.WithFields(logging.Fields{
			"chapter_id": c.ChapterID,
			"node_id":    expectedNode,
			"attempt":    expectedAttempt,
			"state":      state,
		}).Info("Chapter finalization queue: terminal transition ignored after ownership changed")
	}
	return err
}

type parentDVR struct {
	tenantID           string
	userID             string
	streamID           string
	streamInternalName string
	originClusterID    string
	storageClusterID   string
	recordingNode      string
	// retentionUntil is the parent DVR's retention horizon; a chapter inherits it at
	// allocation so the chapter's lifetime always tracks the parent (keep-forever ⇒ NULL).
	retentionUntil sql.NullTime
	// recordingActive is true while the DVR still accepts segments into its
	// ledger; startedAtMs is its first recorded media (0 when none yet).
	recordingActive bool
	startedAtMs     int64
}

// chapterLedgerSettled reports whether a still-recording chapter may be
// built. Either the rows overlapping the chapter cover it without a hole from
// the later of its start and the recording's first media to its end, or the
// ledger holds media that starts at or after the chapter's end. The second is
// proof that no segment of the chapter is still being written: the writer has
// moved past it. A hole left then is a recording gap or a segment whose report
// is late. The chapter is built with the hole as a gap; a late segment gets the
// next ledger sequence, above the attempt's source_max_sequence, so once it is
// stored RefinalizeChaptersForStoredSegments builds the chapter again with it.
// Until either holds the writer may still be inside the chapter, and a writer
// that stops instead ends the recording, whose closed ledger dispatches at once.
func chapterLedgerSettled(ctx context.Context, c control.DVRChapterRow, startedAtMs int64) (bool, error) {
	rows, err := control.ListDVRSegmentsForRange(ctx, c.ArtifactHash, c.StartMs, c.EndMs)
	if err != nil {
		return false, err
	}
	if control.DVRSegmentsCoverRange(rows, max(c.StartMs, startedAtMs), c.EndMs) {
		return true, nil
	}
	return control.DVRSegmentRecordedFrom(ctx, c.ArtifactHash, c.EndMs)
}

func (q *ChapterFinalizationQueue) readParentDVR(ctx context.Context, dvrHash string) (parentDVR, error) {
	row, err := foghorndb.New(q.db).GetChapterParentDVR(ctx, dvrHash)
	p := parentDVR{}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return p, fmt.Errorf("parent DVR row missing")
		}
		return p, err
	}
	p = parentDVR{tenantID: row.TenantID, userID: row.UserID, streamID: row.StreamID,
		streamInternalName: row.StreamInternalName, originClusterID: row.OriginClusterID,
		storageClusterID: row.StorageClusterID, retentionUntil: row.RetentionUntil,
		recordingNode: row.RecordingNode, recordingActive: row.RecordingActive, startedAtMs: row.StartedAtMs}
	return p, nil
}

// buildSegmentRefs turns the chapter's segments into the refs the finalize job
// reads, and returns the ledger sequences of the segments it leaves out and
// the count of reclaimed segments, which no source holds anymore.
// A segment in storage is read from it; one only on a node's disk is read
// there when the job runs on that node (localNode) and is left out otherwise;
// a lost one is left out. Helmsman writes a left-out segment inside the chapter
// as a recording gap.
func (q *ChapterFinalizationQueue) buildSegmentRefs(rows []control.DVRSegmentRow, localNode string) ([]*ipcpb.DVRChapterSegmentRef, []int64, int, error) {
	refs := make([]*ipcpb.DVRChapterSegmentRef, 0, len(rows))
	var omitted []int64
	missing := 0
	for _, r := range rows {
		// LocalPath is intentionally empty: Helmsman owns the on-disk
		// DVR layout (storage/dvr/<streamID>/<dvrHash>/segments/<name>)
		// and resolves the segment path from its DVRManager job state
		// for the matching dvr_hash + segment_name. Foghorn doesn't
		// know the streamID-rooted layout, so it never tries to
		// pre-compute a path the sidecar would just have to undo.
		ref := &ipcpb.DVRChapterSegmentRef{
			SegmentName:  r.SegmentName,
			Sequence:     r.Sequence,
			DurationMs:   r.DurationMs,
			MediaStartMs: r.MediaStartMs,
			MediaEndMs:   r.MediaEndMs,
		}
		if r.SizeBytes.Valid && r.SizeBytes.Int64 > 0 {
			ref.SizeBytes = r.SizeBytes.Int64
		}
		switch r.Status {
		case "uploaded", "deleted_local":
			// The object is on S3 and Helmsman MAY need the recovery URL
			// when the local TS file is gone. A presign failure here
			// (signer/config/network blip) is transient and must not
			// be reframed as "missing locally and no recovery URL" by
			// the downstream finalize handler — that would mark the
			// chapter failed_source_missing on a transient. Fail the
			// whole ref build so the dispatcher rolls the chapter back
			// to 'closed' for retry.
			url, err := presignArtifactGET(context.Background(), r.S3Key)
			if err != nil {
				return nil, nil, 0, fmt.Errorf("presign recovery URL for segment %s: %w", r.SegmentName, err)
			}
			ref.PresignedRecoveryUrl = url
		case "pending", "failed_upload":
			if !segmentOnNode(r, localNode) {
				omitted = append(omitted, r.Sequence)
				continue
			}
			// Local-only; Helmsman resolves from its DVR job state.
		case "lost_local":
			// Never uploaded: no node and no object holds it, or only a
			// node that has not offered it again yet.
			omitted = append(omitted, r.Sequence)
			continue
		case "reclaimed":
			missing++
		}
		refs = append(refs, ref)
	}
	return refs, omitted, missing, nil
}

// hasAwaitedSegment reports whether one of the chapter's segments has not
// reached storage and may still arrive. A pending segment on the node the job
// runs on (localNode) is a source, not awaited.
func hasAwaitedSegment(rows []control.DVRSegmentRow, localNode string) bool {
	for _, r := range rows {
		if !control.IsAwaitedDVRSegment(r.Status, r.DropReason.String) {
			continue
		}
		if (r.Status == "pending" || r.Status == "failed_upload") && segmentOnNode(r, localNode) {
			continue
		}
		return true
	}
	return false
}

// segmentOnNode reports whether the job running on localNode can read the
// segment from its disk. Helmsman fails a chapter for good when a local ref
// names a file it lacks, so a row recorded before segments carried their node,
// which may sit on any node that held the recording, is not read locally: it
// is left out and finalized in again once it reaches storage.
func segmentOnNode(r control.DVRSegmentRow, localNode string) bool {
	return localNode != "" && r.NodeID == localNode
}

// refsMaxSequence is the highest ledger sequence among the dispatched
// segments; the reclaim sweep reads it back as the chapter's
// source_max_sequence.
func refsMaxSequence(refs []*ipcpb.DVRChapterSegmentRef) int64 {
	var highest int64
	for _, r := range refs {
		highest = max(highest, r.GetSequence())
	}
	return highest
}

// mintChapterPlaybackID asks Commodore for the chapter's public
// playback_id. The Commodore-side INSERT is idempotent on chapter_id
// so retries return the same playback_id. Returns "" + error when the
// client is unavailable or the RPC fails; callers treat that as a soft
// miss and retry on the next finalization tick.
func (q *ChapterFinalizationQueue) mintChapterPlaybackID(ctx context.Context, chapterID string, parent parentDVR, artifactHash, filename, dvrHash string) (string, error) {
	if control.CommodoreClient == nil {
		return "", fmt.Errorf("commodore client not configured")
	}
	resp, err := control.CommodoreClient.MintChapterPlaybackID(ctx, chapterID, parent.tenantID, artifactHash, parent.userID, filename, parent.originClusterID, parent.storageClusterID, parent.streamID, dvrHash)
	if err != nil {
		return "", err
	}
	if resp.GetPlaybackId() == "" {
		return "", fmt.Errorf("commodore returned empty playback_id")
	}
	return resp.GetPlaybackId(), nil
}

func (q *ChapterFinalizationQueue) ensurePlaybackArtifactRow(ctx context.Context, hash string, c control.DVRChapterRow, parent parentDVR) error {
	internalName := chapterInternalName(hash)
	// A chapter inherits the parent DVR's retention horizon at allocation (keep-forever ⇒ NULL),
	// so its lifetime tracks the parent. Later parent-retention changes are propagated by
	// control.PropagateChapterRetention.
	retentionUntil := sql.NullTime{}
	if parent.retentionUntil.Valid {
		retentionUntil = parent.retentionUntil
	}
	return foghorndb.New(q.db).EnsureChapterPlaybackArtifact(ctx, foghorndb.EnsureChapterPlaybackArtifactParams{
		ArtifactHash: hash, TenantID: parent.tenantID, UserID: parent.userID,
		InternalName:       sql.NullString{String: internalName, Valid: true},
		StreamInternalName: sql.NullString{String: parent.streamInternalName, Valid: true},
		ChapterID:          sql.NullString{String: c.ChapterID, Valid: true}, OriginClusterID: parent.originClusterID,
		RetentionUntil: retentionUntil,
	})
}

func chapterFinalizationDeadline(c control.DVRChapterRow) time.Duration {
	duration := time.Duration(c.EndMs-c.StartMs) * time.Millisecond
	d := 2 * duration
	if d < chapterFinalizationMinTimeout {
		d = chapterFinalizationMinTimeout
	}
	if d > chapterFinalizationMaxTimeout {
		d = chapterFinalizationMaxTimeout
	}
	return d
}

// chapterPlaybackArtifactHash is the deterministic playback artifact
// hash for a chapter. The unique partial index on
// foghorn.artifacts(origin_id) WHERE origin_type='dvr_chapter' enforces
// idempotency at the DB layer; this helper just keeps retries pointing
// at the same row by construction.
func chapterPlaybackArtifactHash(chapterID string) string {
	h := sha256.Sum256([]byte("dvr_chapter:" + chapterID))
	return hex.EncodeToString(h[:])[:32]
}

// chapterInternalName is the bare routing identifier stored on
// foghorn.artifacts.internal_name. Repo convention: DB rows hold the
// bare name; the vod+ Mist prefix is appended only where stream names
// are constructed (Helmsman push, STREAM_SOURCE resolution).
func chapterInternalName(playbackHash string) string {
	return playbackHash
}

// recordingOriginProcessing reports whether the node can take the chapter's
// finalize now (usable: alive, healthy, processing-capable, in the recording's
// origin cluster and with a free video_transcode slot) or could but has no free
// slot (full). A node that is neither is gone for the chapter, which then goes
// to another node. Only nodes of the origin cluster may store the chapter
// (authorizeStorageReplication): a chapter finalized elsewhere could never be
// frozen. Mirrors routeProcessingJob's filtering.
func recordingOriginProcessing(nodeID, originCluster string) (usable, full bool) {
	if nodeID == "" || strings.TrimSpace(originCluster) == "" {
		return false, false
	}
	sm := state.DefaultManager()
	for _, id := range sm.AliveNodeIDs(60 * time.Second) {
		if id != nodeID {
			continue
		}
		n := sm.GetNodeState(id)
		if n == nil || !n.IsHealthy || !n.CapProcessing || n.ClusterID != strings.TrimSpace(originCluster) {
			return false, false
		}
		if _, advertised := n.ProcessingClasses[mist.ProcessingClassVideoTranscode]; !advertised {
			return false, false
		}
		if !n.CanRunClass(mist.ProcessingClassVideoTranscode) {
			return false, true
		}
		return true, false
	}
	return false, false
}
