package control

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"frameworks/api_balancing/internal/artifactoutbox"
	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

var chapterClosedNotifier func()

// Separate two-key advisory-lock namespace for DVR chapter mutation. It cannot
// collide with the one-key ingest admission locks even when hashtext collides.
const dvrChapterMutationLockNamespace int32 = 0x64767263 // "dvrc"

func SetChapterClosedNotifier(fn func()) {
	chapterClosedNotifier = fn
}

func notifyChapterClosed() {
	if chapterClosedNotifier != nil {
		chapterClosedNotifier()
	}
}

// NotifyChapterMutationCommitted wakes the finalization queue after a caller
// commits closed chapter rows through a transaction-scoped mutation helper.
// Polling remains the recovery path if the wake is lost.
func NotifyChapterMutationCommitted() {
	notifyChapterClosed()
}

// Chapter rows record range metadata + the state machine that drives
// finalization (chapter → VOD artifact remux) and reclaim (delete
// source segments once the chapter artifact is durably frozen).
// dvr_chapter_generator.go records boundary openings/closes;
// jobs/chapter_finalization_queue.go drives closed → finalizing →
// finalized → frozen; jobs/chapter_reclaim_sweep.go drives frozen →
// reclaimed.

// Chapter modes match the CHECK constraint on dvr_chapters.mode.
const (
	ChapterModeWindowSized   = "window_sized_chapters"
	ChapterModeFixedInterval = "fixed_interval"
)

// Chapter state values match the CHECK constraint on dvr_chapters.state.
const (
	ChapterStateOpen                = "open"
	ChapterStateClosed              = "closed"
	ChapterStateFinalizing          = "finalizing"
	ChapterStateFinalized           = "finalized"
	ChapterStateFrozen              = "frozen"
	ChapterStateReclaimed           = "reclaimed"
	ChapterStateFailedSourceMissing = "failed_source_missing"
	ChapterStateFailedPermanent     = "failed_permanent"
)

// PlayableChapterStates are the states whose playback_artifact_hash is
// usable for playback. Reclaimed chapters still have the artifact;
// source segments are gone but the canonical .mkv lives on S3/warm.
func PlayableChapterStates() []string {
	return []string{ChapterStateFinalized, ChapterStateFrozen, ChapterStateReclaimed}
}

// DVRChapterRow is one row from foghorn.dvr_chapters.
type DVRChapterRow struct {
	ChapterID            string
	ArtifactHash         string
	Mode                 string
	IntervalSeconds      sql.NullInt32
	StartMs              int64
	EndMs                int64
	IsCurrent            bool
	State                string
	PlaybackArtifactHash sql.NullString
	PlaybackID           sql.NullString
	FinalizeAttempts     int32
	FinalizeStartedAt    sql.NullTime
	FinalizeNodeID       sql.NullString
	FrozenAt             sql.NullTime
	LastFailureReason    sql.NullString
	ReclaimStartedAt     sql.NullTime
	SegmentCount         int32
	HasGaps              bool

	// FinalizeAttemptsAtReset is the number of attempts the finalize retry
	// budget does not count: those before the last operator reset and those a
	// node refused for lack of a processing slot. The budget counts only the
	// attempts above it.
	FinalizeAttemptsAtReset int32

	// Actual MKV span; null until MarkChapterFinalized. May differ from
	// StartMs/EndMs when chapter boundaries don't align with segments.
	ActualMediaStartMs sql.NullInt64
	ActualMediaEndMs   sql.NullInt64
	// SourceMaxSequence is the highest ledger sequence the last dispatched
	// attempt read; null on a chapter dispatched before it was recorded.
	SourceMaxSequence sql.NullInt64
	CreatedAt         time.Time
}

func mapDVRChapter(row foghorndb.FoghornDvrChapter) DVRChapterRow {
	return DVRChapterRow{
		ChapterID: row.ChapterID, ArtifactHash: row.ArtifactHash, Mode: row.Mode,
		IntervalSeconds: row.IntervalSeconds, StartMs: row.StartMs, EndMs: row.EndMs,
		IsCurrent: row.IsCurrent, State: row.State, PlaybackArtifactHash: row.PlaybackArtifactHash,
		PlaybackID: row.PlaybackID, FinalizeAttempts: row.FinalizeAttempts, FinalizeAttemptsAtReset: row.FinalizeAttemptsAtReset,
		FinalizeStartedAt: row.FinalizeStartedAt, FinalizeNodeID: row.FinalizeNodeID, FrozenAt: row.FrozenAt,
		LastFailureReason: row.LastFailureReason, ReclaimStartedAt: row.ReclaimStartedAt,
		SegmentCount: row.SegmentCount, HasGaps: row.HasGaps,
		ActualMediaStartMs: row.ActualMediaStartMs, ActualMediaEndMs: row.ActualMediaEndMs,
		SourceMaxSequence: row.SourceMaxSequence, CreatedAt: row.CreatedAt,
	}
}

// SetChapterPlaybackID caches the Commodore-minted public playback_id
// on the chapter row. Idempotent. The cache is non-authoritative — the
// chapter playback resolver always falls back to
// commodore.dvr_chapter_playback if the cache is empty or stale.
func SetChapterPlaybackID(ctx context.Context, chapterID, playbackID string) error {
	if db == nil {
		return sql.ErrConnDone
	}
	if chapterID == "" || playbackID == "" {
		return nil
	}
	return foghorndb.New(db).SetDVRChapterPlaybackID(ctx, foghorndb.SetDVRChapterPlaybackIDParams{
		ChapterID: chapterID, PlaybackID: sql.NullString{String: playbackID, Valid: true},
	})
}

// BuildChapterID is the identity of a newly written chapter. It is derived
// from the range start, not the end, so an open chapter keeps its id when a
// stop truncates its end. Lookups match stored rows by range start
// (GetDVRChaptersByStart) and never re-derive ids, so rows written with an
// older derivation are still found.
//
// stream_id is intentionally NOT in the hash — dvr_artifact_id already
// namespaces uniquely, and including stream_id would destabilize the ID
// across the artifact's stream_internal_name rename edge case.
func BuildChapterID(dvrArtifactID, mode string, intervalSeconds int32, startMs int64) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%d|%d", dvrArtifactID, mode, intervalSeconds, startMs)
	sum := h.Sum(nil)
	return hex.EncodeToString(sum)[:32]
}

// OpenChapter records a new open chapter row at boundary rotation.
// Idempotent on chapter_id: re-recording the same chapter is a no-op.
// Clears is_current on any previously-current chapter for the same
// artifact in the same transaction.
func OpenChapter(ctx context.Context, c DVRChapterRow) error {
	if db == nil {
		return sql.ErrConnDone
	}
	var notify bool
	err := WithDVRChapterMutationTx(ctx, c.ArtifactHash, func(tx *sql.Tx) error {
		var txErr error
		notify, txErr = openChapterTx(ctx, tx, c)
		return txErr
	})
	if err != nil {
		return err
	}
	if notify {
		notifyChapterClosed()
	}
	return nil
}

func openChapterTx(ctx context.Context, tx foghorndb.DBTX, c DVRChapterRow) (bool, error) {
	// A row already stored for this range keeps its id, whatever derivation
	// wrote it; otherwise it would be closed below as a "previous" chapter
	// while it is still the one recording.
	existing, err := chaptersByStart(ctx, tx, c.ArtifactHash, c.Mode, c.IntervalSeconds.Int32, []int64{c.StartMs})
	if err != nil {
		return false, err
	}
	if row, ok := existing[c.StartMs]; ok {
		c.ChapterID = row.ChapterID
	}
	q := foghorndb.New(tx)
	closedPrevious, err := q.ClosePreviousCurrentDVRChapters(ctx, foghorndb.ClosePreviousCurrentDVRChaptersParams{
		ArtifactHash: c.ArtifactHash, ChapterID: c.ChapterID,
	})
	if err != nil {
		return false, fmt.Errorf("close previous current chapter: %w", err)
	}
	state := c.State
	if state == "" {
		state = ChapterStateOpen
	}
	if err := q.UpsertOpenDVRChapter(ctx, foghorndb.UpsertOpenDVRChapterParams{
		ChapterID: c.ChapterID, ArtifactHash: c.ArtifactHash, Mode: c.Mode,
		IntervalSeconds: c.IntervalSeconds, StartMs: c.StartMs, EndMs: c.EndMs, State: state,
	}); err != nil {
		return false, fmt.Errorf("open chapter: %w", err)
	}
	return state == ChapterStateClosed || closedPrevious > 0, nil
}

// CloseChapter flips a single chapter from is_current=true,state='open'
// to is_current=false,state='closed'. The finalization queue picks it
// up on its next sweep. No-op if the chapter is already closed or has
// progressed further.
func CloseChapter(ctx context.Context, chapterID string) error {
	if db == nil {
		return sql.ErrConnDone
	}
	rows, err := foghorndb.New(db).CloseDVRChapter(ctx, chapterID)
	if err != nil {
		return fmt.Errorf("close chapter: %w", err)
	}
	if rows > 0 {
		notifyChapterClosed()
	}
	return nil
}

// CloseCurrentChapterForArtifact flips any current chapter of the
// artifact to closed. Used at DVR finalize so the terminal chapter
// enters the finalization queue.
func CloseCurrentChapterForArtifact(ctx context.Context, artifactHash string) error {
	if db == nil {
		return sql.ErrConnDone
	}
	rows, err := foghorndb.New(db).CloseCurrentDVRChapterForArtifact(ctx, artifactHash)
	if err != nil {
		return fmt.Errorf("close current chapter for artifact: %w", err)
	}
	if rows > 0 {
		notifyChapterClosed()
	}
	return nil
}

// MarkChapterFinalizing transitions closed → finalizing OR refreshes
// a stale finalizing row (one whose dispatch deadline has lapsed without a
// current-attempt progress heartbeat or result). Increments finalize_attempts
// and stamps finalize_started_at so the next stale-finalizing scan re-targets
// the row only if Helmsman stops reporting that attempt. sourceMaxSequence is
// the highest ledger sequence among the segments this attempt sends; the
// reclaim sweep deletes no segment above it. omittedSequences are the ledger
// sequences of the chapter's segments this attempt leaves out; the reclaim
// sweep deletes none of them either.
//
// A successful claim returns the incremented attempt number. Returning ok=false
// means the row is already terminal or someone else just claimed it.
//
// The unique partial index on foghorn.artifacts(origin_id) WHERE
// origin_type='dvr_chapter' enforces that retries reuse the same
// playback artifact row.
func MarkChapterFinalizing(ctx context.Context, chapterID, playbackHash, tenantID, finalizeNodeID, processesJSON string, sourceMaxSequence int64, omittedSequences []int64, staleTimeout time.Duration) (attempt int32, ok bool, err error) {
	if db == nil {
		return 0, false, sql.ErrConnDone
	}
	if omittedSequences == nil {
		omittedSequences = []int64{}
	}
	err = database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		attempt, ok = 0, false
		// finalize_node_id is persisted here — before the job is sent to the node — so the result/progress handlers
		// can bind the reporting connection to the assignment (chapter-finalize jobs have no processing_jobs row).
		claimed, claimErr := foghorndb.New(tx).ClaimDVRChapterFinalization(ctx, foghorndb.ClaimDVRChapterFinalizationParams{
			ChapterID:            chapterID,
			PlaybackArtifactHash: sql.NullString{String: playbackHash, Valid: playbackHash != ""},
			StaleSeconds:         staleTimeout.Seconds(), FinalizeNodeID: finalizeNodeID,
			FinalizeProcessesJson:  processesJSON,
			SourceMaxSequence:      sql.NullInt64{Int64: sourceMaxSequence, Valid: true},
			SourceOmittedSequences: omittedSequences,
		})
		if errors.Is(claimErr, sql.ErrNoRows) {
			return errTxRollbackNoop // not claimable (already advanced / another worker)
		}
		if claimErr != nil {
			return fmt.Errorf("mark chapter finalizing: %w", claimErr)
		}
		// A chapter finalized again stays playable from its previous version, so it does not enter
		// PROCESSING; its lifecycle stays completed.
		if claimed.Refinalize {
			attempt, ok = claimed.FinalizeAttempts, true
			return nil
		}
		// Enqueue the PROCESSING lifecycle in the SAME transaction so the state transition and its
		// analytics event commit atomically (never lost between a separate commit and a fire-and-forget
		// enqueue).
		startedAt := time.Now().Unix()
		vodData := &ipcpb.VodLifecycleData{
			Status:    ipcpb.VodLifecycleData_STATUS_PROCESSING,
			VodHash:   playbackHash,
			StartedAt: &startedAt,
		}
		if tenantID != "" {
			vodData.TenantId = &tenantID
		}
		if enqErr := artifactoutbox.EnqueueVodLifecycleTx(ctx, tx, vodData); enqErr != nil {
			return fmt.Errorf("enqueue chapter processing lifecycle: %w", enqErr)
		}
		attempt, ok = claimed.FinalizeAttempts, true
		return nil
	})
	if errors.Is(err, errTxRollbackNoop) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return attempt, ok, nil
}

// MarkChapterFinalized transitions finalizing → finalized after the
// processing job's PUSH_END handler validates output. segment_count
// and has_gaps come from the actual artifact contents; mediaStartMs /
// mediaEndMs come from the first/last owned segments and pin the MKV
// timeline to wall-clock without drift even when chapter boundaries
// don't align to segment boundaries. Pass 0 for media bounds when
// unknown (column stays NULL).
// MarkChapterFinalizedTx runs the finalizing → finalized transition on the caller's
// transaction and returns the number of rows transitioned. The chapter-finalize handler
// requires this to be exactly 1 — a 0 means the row was NOT in 'finalizing' (a duplicate
// completion, a concurrent worker, or a rolled-back retry), so the whole atomic finalize
// must roll back rather than persist readiness/origin against an unowned transition.
func MarkChapterFinalizedTx(ctx context.Context, tx *sql.Tx, chapterID string, expectedAttempt, segmentCount int32, hasGaps bool, mediaStartMs, mediaEndMs int64) (int64, error) {
	mediaStartArg, mediaEndArg := chapterMediaBoundNulls(mediaStartMs, mediaEndMs)
	rows, err := foghorndb.New(tx).MarkDVRChapterFinalized(ctx, foghorndb.MarkDVRChapterFinalizedParams{
		ChapterID: chapterID, ExpectedAttempt: expectedAttempt, SegmentCount: segmentCount, HasGaps: hasGaps,
		MediaStartMs: mediaStartArg, MediaEndMs: mediaEndArg,
	})
	if err != nil {
		return 0, fmt.Errorf("mark chapter finalized: %w", err)
	}
	return rows, nil
}

func chapterMediaBoundNulls(mediaStartMs, mediaEndMs int64) (start, end sql.NullInt64) {
	if mediaStartMs > 0 {
		start = sql.NullInt64{Int64: mediaStartMs, Valid: true}
	}
	if mediaEndMs > mediaStartMs {
		end = sql.NullInt64{Int64: mediaEndMs, Valid: true}
	}
	return start, end
}

// MarkChapterFrozen transitions finalized → frozen once the playback
// artifact is sync_status='synced' AND dtsh_synced=true. The reclaim
// sweep can now delete source segments + temporary S3 segment objects.
func MarkChapterFrozen(ctx context.Context, chapterID string) error {
	if db == nil {
		return sql.ErrConnDone
	}
	return database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		return MarkChapterFrozenTx(ctx, tx, chapterID)
	})
}

// MarkChapterFrozenTx is the transactional form so a chapter can be frozen atomically with the
// sync-completion that promoted its playback artifact to synced+dtsh.
func MarkChapterFrozenTx(ctx context.Context, tx *sql.Tx, chapterID string) error {
	err := foghorndb.New(tx).MarkDVRChapterFrozen(ctx, chapterID)
	if err != nil {
		return fmt.Errorf("mark chapter frozen: %w", err)
	}
	return nil
}

// MarkChapterReclaimStarted gates the reclaim sweep so concurrent
// workers don't issue duplicate Helmsman ReclaimDVRSegment orders.
// Returns false if reclaim_started_at is recent (within freshness
// window) — caller should skip this chapter.
func MarkChapterReclaimStarted(ctx context.Context, chapterID string, freshness time.Duration) (ok bool, err error) {
	if db == nil {
		return false, sql.ErrConnDone
	}
	n, err := foghorndb.New(db).MarkDVRChapterReclaimStarted(ctx, foghorndb.MarkDVRChapterReclaimStartedParams{
		ChapterID: chapterID, Secs: freshness.Seconds(),
	})
	if err != nil {
		return false, fmt.Errorf("mark chapter reclaim started: %w", err)
	}
	return n > 0, nil
}

// MarkChapterReclaimed transitions frozen → reclaimed after all source
// segments have been deleted locally and from the temporary S3 freeze.
// The row remains as range metadata; playback uses
// playback_artifact_hash.
func MarkChapterReclaimed(ctx context.Context, chapterID string) error {
	if db == nil {
		return sql.ErrConnDone
	}
	err := foghorndb.New(db).MarkDVRChapterReclaimed(ctx, chapterID)
	if err != nil {
		return fmt.Errorf("mark chapter reclaimed: %w", err)
	}
	return nil
}

// ChapterFailure is one terminal chapter transition. ExpectedAttempt always
// binds the write to one durable claim; ExpectedNode additionally binds
// node-originated reports to their connection. Internal recovery may omit the
// node because the attempt fence still prevents it from mutating a replacement
// claim.
type ChapterFailure struct {
	ChapterID string
	State     string
	Reason    string
	// LastError is the error the chapter's last finalize attempt ended with,
	// when it says more than Reason (such as after the attempt budget ran out).
	LastError       string
	ExpectedNode    string
	ExpectedAttempt int32
}

// storedReason is the failure reason the chapter and its playback artifact
// keep: Reason, followed by the last attempt's error when that adds to it, so
// a chapter whose attempt budget ran out still names what failed.
func (f ChapterFailure) storedReason() string {
	if f.LastError == "" || f.LastError == f.Reason || strings.Contains(f.Reason, f.LastError) {
		return f.Reason
	}
	return f.Reason + "; last failure: " + f.LastError
}

// MarkChapterFailed drives a chapter to a terminal failed state and fails its
// allocated playback artifact in one transaction. A chapter it fails is logged
// at Warn and counted in dvr_chapters_failed_total. Its span is reported lost
// with recording.chapter_failed, unless its playback artifact is 'ready': a
// chapter finalized again keeps serving its previous version.
func MarkChapterFailed(ctx context.Context, logger logging.Logger, f ChapterFailure) (bool, error) {
	if db == nil {
		return false, sql.ErrConnDone
	}
	chapterID, terminalState, reason := f.ChapterID, f.State, f.storedReason()
	expectedNode, expectedAttempt := f.ExpectedNode, f.ExpectedAttempt
	switch terminalState {
	case ChapterStateFailedSourceMissing, ChapterStateFailedPermanent:
	default:
		return false, fmt.Errorf("invalid terminal state %q", terminalState)
	}
	var failed, stillPlayable bool
	var dvrHash string
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		failed, stillPlayable = false, false
		// Transition the chapter and recover its allocated playback artifact hash in one shot.
		q := foghorndb.New(tx)
		// A NODE-reported terminal failure (expectedNode != '') may ONLY act on the attempt currently dispatched to
		// that node — state MUST still be 'finalizing' with a matching finalize_node_id. A retry that already
		// bounced the chapter to 'closed' cleared finalize_node_id, so a delayed report from the retired node
		// matches nothing. Only INTERNAL recovery (expectedNode == '') may terminalize a 'closed' row (e.g. max
		// attempts exceeded before redispatch).
		failedRow, scanErr := q.FailDVRChapter(ctx, foghorndb.FailDVRChapterParams{
			ChapterID: chapterID, State: terminalState,
			LastFailureReason: sql.NullString{String: reason, Valid: true}, ExpectedNode: expectedNode,
			ExpectedAttempt: expectedAttempt,
		})
		if errors.Is(scanErr, sql.ErrNoRows) {
			return errTxRollbackNoop
		}
		if scanErr != nil {
			return fmt.Errorf("mark chapter failed: %w", scanErr)
		}
		playbackHash := failedRow.PlaybackArtifactHash
		// A terminally-failed chapter must not leave its allocated playback artifact stuck
		// 'finalizing' (it would show "processing" forever and never be reclaimed). Fail it in the
		// same transaction; the guard leaves an already-terminal/deleted/ready artifact untouched.
		if playbackHash.Valid && playbackHash.String != "" {
			artTenant, artErr := q.FailDVRChapterArtifact(ctx, foghorndb.FailDVRChapterArtifactParams{
				ArtifactHash: playbackHash.String, ErrorMessage: sql.NullString{String: reason, Valid: true},
			})
			if artErr != nil && !errors.Is(artErr, sql.ErrNoRows) {
				return fmt.Errorf("mark chapter artifact failed: %w", artErr)
			}
			// The artifact was newly failed → enqueue its failed lifecycle in the SAME transaction, so
			// the state change and its analytics event commit atomically (never lost to a crash between
			// a separate commit and a fire-and-forget enqueue).
			if artErr == nil {
				errMsg := reason
				vodData := &ipcpb.VodLifecycleData{
					Status:  ipcpb.VodLifecycleData_STATUS_FAILED,
					VodHash: playbackHash.String,
					Error:   &errMsg,
				}
				if artTenant != "" {
					t := artTenant
					vodData.TenantId = &t
				}
				if enqErr := artifactoutbox.EnqueueVodLifecycleTx(ctx, tx, vodData); enqErr != nil {
					return fmt.Errorf("enqueue chapter failure lifecycle: %w", enqErr)
				}
			}
		}
		recording, ctxErr := q.GetChapterRecordingContext(ctx, chapterID)
		if ctxErr != nil {
			return fmt.Errorf("read chapter recording context: %w", ctxErr)
		}
		dvrHash = recording.RecordingHash
		failed = true
		// A chapter finalized again whose new attempt failed keeps serving its
		// previous version: its span is still replayable, so it is not
		// reported lost.
		if failedRow.PlaybackReady {
			stillPlayable = true
			return nil
		}
		// The chapter's span of the recording is now lost for good; the tenant learns
		// it from recording.chapter_failed on the parent recording, committed with the
		// transition so a crash cannot lose it.
		chapterFailed := &publicv1.RecordingChapterFailed{
			Artifact:  artifactoutbox.RecordingArtifact(recording.RecordingHash, recording.StreamID),
			ChapterId: chapterID,
			StartMs:   recording.StartMs,
			EndMs:     recording.EndMs,
			Reason:    chapterFailureReason(terminalState),
		}
		if enqErr := artifactoutbox.EnqueueArtifactFactTx(ctx, tx, recording.TenantID, chapterFailed); enqErr != nil {
			return fmt.Errorf("enqueue recording.chapter_failed: %w", enqErr)
		}
		return nil
	})
	if errors.Is(err, errTxRollbackNoop) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if failed {
		if controlMetrics != nil && controlMetrics.ChaptersFailed != nil {
			controlMetrics.ChaptersFailed.WithLabelValues(terminalState).Inc()
		}
		entry := logger.WithFields(logging.Fields{
			"chapter_id": chapterID,
			"dvr_hash":   dvrHash,
			"state":      terminalState,
			"reason":     f.Reason,
			"last_error": f.LastError,
			"node_id":    expectedNode,
			"attempt":    expectedAttempt,
		})
		if stillPlayable {
			entry.Warn("DVR chapter failed to finalize again; its previous version stays playable")
		} else {
			entry.Warn("DVR chapter failed; its media stays unplayable until an operator resets it")
		}
	}
	return failed, nil
}

// chapterFailureReason maps a terminal chapter state to the public failure
// reason: lost source segments are SOURCE_UNAVAILABLE, exhausted finalize
// attempts PROCESSING_FAILED.
func chapterFailureReason(terminalState string) publicv1.MediaFailureReason {
	if terminalState == ChapterStateFailedSourceMissing {
		return publicv1.MediaFailureReason_MEDIA_FAILURE_REASON_SOURCE_UNAVAILABLE
	}
	return publicv1.MediaFailureReason_MEDIA_FAILURE_REASON_PROCESSING_FAILED
}

// RetryChapterFinalize bounces a 'finalizing' chapter back to 'closed' so the queue re-dispatches it.
// expectedAttempt binds every bounce to one durable claim. expectedNode also
// binds node-originated reports to the assigned connection; internal recovery
// may omit it without gaining authority over a newer attempt.
func RetryChapterFinalize(ctx context.Context, chapterID, reason, expectedNode string, expectedAttempt int32) (bool, error) {
	if db == nil {
		return false, sql.ErrConnDone
	}
	// Clear finalize_node_id when leaving 'finalizing': the attempt is retired, so the old node's assignment
	// must not authorize any later transition (a delayed report from it must not terminalize the re-queued
	// chapter before redispatch reassigns the node).
	rows, err := foghorndb.New(db).RetryDVRChapterFinalize(ctx, foghorndb.RetryDVRChapterFinalizeParams{
		ChapterID: chapterID, LastFailureReason: sql.NullString{String: reason, Valid: true}, ExpectedNode: expectedNode,
		ExpectedAttempt: expectedAttempt,
	})
	if err != nil {
		return false, fmt.Errorf("retry chapter finalize: %w", err)
	}
	return rows == 1, nil
}

// RefuseChapterFinalizeForCapacity returns a 'finalizing' chapter to 'closed'
// when its job was not run because the node had no free processing slot: no
// node sent or ran it, so the attempt does not count against the chapter's
// finalize budget. expectedAttempt and expectedNode fence it like
// RetryChapterFinalize.
func RefuseChapterFinalizeForCapacity(ctx context.Context, chapterID, expectedNode string, expectedAttempt int32) (bool, error) {
	if db == nil {
		return false, sql.ErrConnDone
	}
	rows, err := foghorndb.New(db).RefuseDVRChapterFinalizeForCapacity(ctx, foghorndb.RefuseDVRChapterFinalizeForCapacityParams{
		ChapterID: chapterID, ExpectedNode: expectedNode, ExpectedAttempt: expectedAttempt,
	})
	if err != nil {
		return false, fmt.Errorf("refuse chapter finalize for capacity: %w", err)
	}
	return rows == 1, nil
}

// ChapterFinalizeSlotDemand is the processing slots a node's chapter finalizes need now: one per
// chapter waiting there for its finalize.
type ChapterFinalizeSlotDemand struct {
	NodeID         string
	ClosedChapters int
}

// ListChapterFinalizeSlotDemand returns the recording origins of the chapters that wait for
// their finalize, with the number of those chapters. Backed by idx_foghorn_dvr_chapters_pending.
func ListChapterFinalizeSlotDemand(ctx context.Context) ([]ChapterFinalizeSlotDemand, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := foghorndb.New(db).ListChapterFinalizeSlotDemand(ctx)
	if err != nil {
		return nil, fmt.Errorf("list chapter finalize slot demand: %w", err)
	}
	demand := make([]ChapterFinalizeSlotDemand, 0, len(rows))
	for _, row := range rows {
		demand = append(demand, ChapterFinalizeSlotDemand{NodeID: row.NodeID, ClosedChapters: int(row.ClosedChapters)})
	}
	return demand, nil
}

// ChapterFinalizationListing bounds ListChaptersNeedingFinalization.
// MinTimeout and MaxTimeout clamp the per-chapter dispatch deadline after
// which a 'finalizing' chapter is recovered. RetryBackoff is how long a closed
// chapter whose last attempt failed waits before its next dispatch; it doubles
// per failure since the chapter's last reset, up to RetryBackoffMax.
type ChapterFinalizationListing struct {
	Limit           int
	MinTimeout      time.Duration
	MaxTimeout      time.Duration
	RetryBackoff    time.Duration
	RetryBackoffMax time.Duration
}

// ListChaptersNeedingFinalization returns chapters in 'closed' state (or stuck in
// 'finalizing' past THEIR OWN dispatch deadline). The stuck-finalizing cutoff is the same
// per-chapter deadline Helmsman was given — max(2*chapter_duration, minTimeout) capped at
// maxTimeout — computed in SQL per row, so a chapter whose job deadline was 30m is recovered
// after ~30m instead of being parked for the flat 24h cap. A closed chapter whose last
// attempt failed is listed once its retry backoff has passed. Backed by
// idx_foghorn_dvr_chapters_pending.
func ListChaptersNeedingFinalization(ctx context.Context, l ChapterFinalizationListing) ([]DVRChapterRow, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	limit := l.Limit
	if limit <= 0 || limit > 1000 {
		limit = 50
	}
	rows, err := foghorndb.New(db).ListDVRChaptersNeedingFinalization(ctx, foghorndb.ListDVRChaptersNeedingFinalizationParams{
		RetryBaseSecs: l.RetryBackoff.Seconds(), RetryMaxSecs: l.RetryBackoffMax.Seconds(),
		MinTimeoutSecs: l.MinTimeout.Seconds(), MaxTimeoutSecs: l.MaxTimeout.Seconds(), BatchLimit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list chapters needing finalization: %w", err)
	}
	out := make([]DVRChapterRow, len(rows))
	for i := range rows {
		out[i] = mapDVRChapter(rows[i].FoghornDvrChapter)
	}
	return out, nil
}

// ListChaptersNeedingReclaim returns frozen chapters whose source
// segments haven't been reclaimed yet. Backed by
// idx_foghorn_dvr_chapters_reclaim. Caller MUST call
// MarkChapterReclaimStarted before issuing reclaim orders to prevent
// duplicate work.
func ListChaptersNeedingReclaim(ctx context.Context, limit int, freshness time.Duration) ([]DVRChapterRow, error) {
	var out []DVRChapterRow
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		rows, err := listChaptersNeedingReclaimOnce(ctx, limit, freshness)
		if err != nil {
			return err
		}
		out = rows
		return nil
	})
	return out, err
}

func listChaptersNeedingReclaimOnce(ctx context.Context, limit int, freshness time.Duration) ([]DVRChapterRow, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	if limit <= 0 || limit > 1000 {
		limit = 50
	}
	rows, err := foghorndb.New(db).ListDVRChaptersNeedingReclaim(ctx, foghorndb.ListDVRChaptersNeedingReclaimParams{
		Secs: freshness.Seconds(), Limit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list chapters needing reclaim: %w", err)
	}
	out := make([]DVRChapterRow, len(rows))
	for i := range rows {
		out[i] = mapDVRChapter(rows[i].FoghornDvrChapter)
	}
	return out, nil
}

// GetChapter returns the chapter row by ID, or sql.ErrNoRows.
func GetChapter(ctx context.Context, chapterID string) (*DVRChapterRow, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	row, err := foghorndb.New(db).GetDVRChapter(ctx, chapterID)
	if err != nil {
		return nil, err
	}
	mapped := mapDVRChapter(row.FoghornDvrChapter)
	return &mapped, nil
}

// chaptersByStart returns one recording's stored chapters keyed by range
// start. Stored ids are opaque, so every lookup of a chapter by its range
// matches on start instead of re-deriving an id.
func chaptersByStart(ctx context.Context, tx foghorndb.DBTX, artifactHash, mode string, intervalSeconds int32, starts []int64) (map[int64]DVRChapterRow, error) {
	out := make(map[int64]DVRChapterRow, len(starts))
	if len(starts) == 0 {
		return out, nil
	}
	rows, err := foghorndb.New(tx).GetDVRChaptersByStart(ctx, foghorndb.GetDVRChaptersByStartParams{
		ArtifactHash: artifactHash, Mode: mode, IntervalSeconds: intervalSeconds, StartMs: starts,
	})
	if err != nil {
		return nil, fmt.Errorf("get chapters by start: %w", err)
	}
	for _, row := range rows {
		c := mapDVRChapter(row.FoghornDvrChapter)
		out[c.StartMs] = c
	}
	return out, nil
}

// ErrChapterRangeMismatch is returned for a range that starts where a stored
// chapter starts but ends elsewhere.
var ErrChapterRangeMismatch = errors.New("chapter range does not match the stored chapter")

// ListedChapterRange returns the range that a chapter list reports for a
// chapter: the media it holds once it is finalized, and its scheduled range
// before that. The gateway applies the same rule to the list it serves.
func ListedChapterRange(c DVRChapterRow) (startMs, endMs int64) {
	startMs, endMs = c.StartMs, c.EndMs
	if c.ActualMediaStartMs.Valid && c.ActualMediaStartMs.Int64 > 0 {
		startMs = c.ActualMediaStartMs.Int64
	}
	if c.ActualMediaEndMs.Valid && c.ActualMediaEndMs.Int64 > startMs {
		endMs = c.ActualMediaEndMs.Int64
	}
	return startMs, endMs
}

// GetChapterForRange returns the stored chapter that a caller names by its
// scheduled range or by the range a chapter list reported for it. It returns
// sql.ErrNoRows when no stored chapter starts there, and
// ErrChapterRangeMismatch when one does but neither range matches.
func GetChapterForRange(ctx context.Context, artifactHash, mode string, intervalSeconds int32, startMs, endMs int64) (*DVRChapterRow, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := foghorndb.New(db).GetDVRChaptersStartingAt(ctx, foghorndb.GetDVRChaptersStartingAtParams{
		ArtifactHash: artifactHash, Mode: mode, IntervalSeconds: intervalSeconds, StartMs: startMs,
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, sql.ErrNoRows
	}
	var listed *DVRChapterRow
	for _, row := range rows {
		c := mapDVRChapter(row.FoghornDvrChapter)
		if c.StartMs == startMs && c.EndMs == endMs {
			return &c, nil
		}
		if listedStart, listedEnd := ListedChapterRange(c); listed == nil && listedStart == startMs && listedEnd == endMs {
			listed = &c
		}
	}
	if listed == nil {
		return nil, ErrChapterRangeMismatch
	}
	return listed, nil
}

// CurrentChapter returns the in-flight chapter for an artifact, if any.
func CurrentChapter(ctx context.Context, artifactHash string) (*DVRChapterRow, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	return CurrentChapterTx(ctx, db, artifactHash)
}

// CurrentChapterTx reads the current chapter through the caller's
// lock-owning transaction.
func CurrentChapterTx(ctx context.Context, conn foghorndb.DBTX, artifactHash string) (*DVRChapterRow, error) {
	row, err := foghorndb.New(conn).GetCurrentDVRChapter(ctx, artifactHash)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	c := mapDVRChapter(row.FoghornDvrChapter)
	return &c, nil
}

func LatestChapterBefore(ctx context.Context, artifactHash, mode string, intervalSeconds int32, beforeStartMs int64) (*DVRChapterRow, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	row, err := foghorndb.New(db).GetLatestDVRChapterBefore(ctx, foghorndb.GetLatestDVRChapterBeforeParams{
		ArtifactHash: artifactHash, Mode: mode,
		IntervalSeconds: sql.NullInt32{Int32: intervalSeconds, Valid: true}, StartMs: beforeStartMs,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	c := mapDVRChapter(row.FoghornDvrChapter)
	return &c, nil
}

func DeleteChapter(ctx context.Context, chapterID string) error {
	if db == nil {
		return sql.ErrConnDone
	}
	err := foghorndb.New(db).DeleteDVRChapter(ctx, chapterID)
	if err != nil {
		return fmt.Errorf("delete chapter: %w", err)
	}
	return nil
}

// PropagateChapterRetention copies a parent DVR's retention horizon onto every child chapter
// playback artifact, so a chapter's lifetime always tracks the parent. `until` is a time.Time
// for a concrete horizon or nil for keep-forever (NULL). Child chapters are the vod artifacts
// whose origin_id is one of the recording's chapter ids, so a playback artifact allocated before its chapter row
// names it is included. Returns the number of chapter
// artifacts updated. Deleted rows are left alone (their retention is moot).
func PropagateChapterRetention(ctx context.Context, tenantID, dvrHash string, until interface{}) (int64, error) {
	if db == nil {
		return 0, sql.ErrConnDone
	}
	return propagateChapterRetention(ctx, db, tenantID, dvrHash, until)
}

// PropagateChapterRetentionTx runs the same propagation on the caller's transaction so a
// parent-retention change and its child fan-out commit atomically.
func PropagateChapterRetentionTx(ctx context.Context, tx *sql.Tx, tenantID, dvrHash string, until interface{}) (int64, error) {
	return propagateChapterRetention(ctx, tx, tenantID, dvrHash, until)
}

func propagateChapterRetention(ctx context.Context, dbtx foghorndb.DBTX, tenantID, dvrHash string, until interface{}) (int64, error) {
	rows, err := foghorndb.New(dbtx).PropagateDVRChapterRetention(ctx, foghorndb.PropagateDVRChapterRetentionParams{
		ArtifactHash: dvrHash, TenantID: tenantID, RetentionUntil: retentionNullTime(until),
	})
	if err != nil {
		return 0, fmt.Errorf("propagate chapter retention: %w", err)
	}
	return rows, nil
}

// SoftDeleteDVRAndChapters commits the DURABLE deletion of a DVR and its chapters as ONE
// transaction, BEFORE any physical byte cleanup: it soft-deletes the child chapter playback
// artifacts (returning their hashes so the caller can drive cleanup), removes the chapter rows
// so the finalization queue can never re-dispatch a chapter of a deleted parent, and soft-deletes
// the parent DVR artifact. Because parent+children are marked deleted here, the standard
// orphan/purge flow can discover and reclaim ALL their bytes — a byte-first delete could strand
// an active catalog row whose bytes are already gone, or leave active children the purge job
// would never find. Every write is tenant-scoped (partition/authorization scoping so a write never
// touches another tenant's row; artifact_hash is a randomly-minted, globally-unique id). Returns the
// child hashes transitioned and whether THIS call performed
// the parent soft-delete (parentTransitioned) so the caller can suppress a duplicate deletion
// event on a concurrent/repeat delete. A performed parent soft-delete also records the
// artifact_deleted service event, attributed to requestedBy, in the same transaction.
func SoftDeleteDVRAndChapters(ctx context.Context, dvrHash, tenantID, requestedBy string) ([]string, bool, error) {
	if db == nil {
		return nil, false, sql.ErrConnDone
	}
	if tenantID == "" {
		return nil, false, fmt.Errorf("delete dvr: tenant_id required")
	}
	var (
		childHashes        []string
		parentTransitioned bool
	)
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		childHashes, parentTransitioned = nil, false
		// Soft-delete the parent DVR — GUARDED on status <> 'deleted' AND tenant_id so it is
		// transition-idempotent and tenant-scoped: a concurrent/retry delete of an already-deleted DVR
		// (or a same-hash artifact owned by another tenant) affects 0 rows and does NOT re-enqueue the
		// DVR-deleted lifecycle event. RowsAffected confirms whether this call performed the transition.
		q := foghorndb.New(tx)
		affected, execErr := q.SoftDeleteDVRParent(ctx, foghorndb.SoftDeleteDVRParentParams{
			ArtifactHash: dvrHash, TenantID: tenantID,
		})
		if execErr != nil {
			return fmt.Errorf("delete dvr: soft-delete parent: %w", execErr)
		}
		parentTransitioned = affected > 0

		// Cascade children + chapter rows + per-child VOD-deleted events ALWAYS (idempotent —
		// already-deleted children match nothing), so a re-delete of an already-deleted parent whose
		// children were never cascaded still repairs them. Emit the DVR-deleted event ONLY on a real transition.
		cascaded, cascadeErr := CascadeDVRChildrenTx(ctx, tx, dvrHash, tenantID)
		if cascadeErr != nil {
			return cascadeErr
		}
		if parentTransitioned {
			recording, ctxErr := q.GetDVRLifecycleContext(ctx, dvrHash)
			if ctxErr != nil {
				return fmt.Errorf("delete dvr: read recording context: %w", ctxErr)
			}
			dvrData := &ipcpb.DVRLifecycleData{Status: ipcpb.DVRLifecycleData_STATUS_DELETED, DvrHash: dvrHash, TenantId: &tenantID}
			if recording.StreamID != "" {
				dvrData.StreamId = &recording.StreamID
			}
			if recording.StreamInternalName.String != "" {
				dvrData.StreamInternalName = &recording.StreamInternalName.String
			}
			if recording.UserID != "" {
				dvrData.UserId = &recording.UserID
			}
			if enqErr := artifactoutbox.EnqueueDVRLifecycleTx(ctx, tx, dvrData); enqErr != nil {
				return fmt.Errorf("delete dvr: enqueue dvr lifecycle: %w", enqErr)
			}
			if enqErr := artifactoutbox.EnqueueArtifactDeletedTx(ctx, tx, tenantID, requestedBy,
				ipcpb.ArtifactEvent_ARTIFACT_TYPE_DVR, dvrHash, recording.StreamID); enqErr != nil {
				return fmt.Errorf("delete dvr: enqueue artifact_deleted: %w", enqErr)
			}
		}
		childHashes = cascaded
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return childHashes, parentTransitioned, nil
}

// RepairDeletedDVRChildrenBatch enforces the invariant: a deleted DVR parent has no residual
// chapter ledger rows. It selects up to `limit` deleted DVR parents that still have ANY
// foghorn.dvr_chapters row and cascades each in its OWN tenant-scoped transaction (soft-delete any
// live children + remove the chapter rows + enqueue per-child VOD-deleted events). The catalog
// reconciler then projects each child deletion, so Commodore removes the stale chapter vod_assets +
// dvr_chapter_playback rows keyed by the child's own hash. Selecting on the presence of chapter
// rows (not a live joined child) means the pass also converges over rows with a NULL playback hash
// or an already-deleted child — the idempotent cascade removes the ledger row regardless. Bounded;
// a parent drops out of the candidate set once its chapter rows are removed. Returns parents repaired.
func RepairDeletedDVRChildrenBatch(ctx context.Context, foghornDB *sql.DB, limit int) (int, error) {
	rows, err := foghorndb.New(foghornDB).ListDeletedDVRParentsWithChapters(ctx, int32(limit))
	if err != nil {
		return 0, fmt.Errorf("repair deleted dvr children: scan candidates: %w", err)
	}
	type candidate struct{ hash, tenant string }
	var candidates []candidate
	for _, row := range rows {
		candidates = append(candidates, candidate{hash: row.ArtifactHash, tenant: row.TenantID})
	}

	repaired := 0
	for _, cnd := range candidates {
		if cnd.tenant == "" {
			continue // can't tenant-scope the cascade; skip rather than run an unscoped delete
		}
		if txErr := database.WithRetryablePostgresTx(ctx, foghornDB, nil, func(tx *sql.Tx) error {
			_, cascadeErr := CascadeDVRChildrenTx(ctx, tx, cnd.hash, cnd.tenant)
			return cascadeErr
		}); txErr != nil {
			return repaired, txErr
		}
		repaired++
	}
	return repaired, nil
}

// CascadeDVRChildrenTx soft-deletes a DVR's child chapter playback artifacts, removes the chapter
// rows (so the finalization/reclaim queues never touch a chapter of a deleted parent), and
// enqueues a VOD-deleted lifecycle per child — ALL on the caller's transaction. It does NOT touch
// the parent DVR row or emit the DVR-deleted event; the caller owns those. Returns the child
// hashes transitioned. Shared by explicit delete and retention expiry so both cascade identically
// and atomically.
func CascadeDVRChildrenTx(ctx context.Context, tx *sql.Tx, dvrHash, tenant string) ([]string, error) {
	if tenant == "" {
		return nil, fmt.Errorf("delete dvr: cascade child chapters: tenant required")
	}
	// Child chapter artifacts → deleted (RETURNING their hashes) BEFORE removing the chapter rows
	// the join relies on. Tenant-scoped so the delete never reaches another tenant's chapter (partition/
	// authorization scoping; artifact_hash is a randomly-minted, globally-unique id).
	q := foghorndb.New(tx)
	childHashes, err := q.SoftDeleteDVRChapterArtifacts(ctx, foghorndb.SoftDeleteDVRChapterArtifactsParams{
		ArtifactHash: dvrHash, TenantID: tenant,
	})
	if err != nil {
		return nil, fmt.Errorf("delete dvr: cascade child chapters: %w", err)
	}
	if err := q.ReleaseExpiredChaptersOfDeletedDVR(ctx, foghorndb.ReleaseExpiredChaptersOfDeletedDVRParams{
		ArtifactHash: dvrHash, TenantID: tenant,
	}); err != nil {
		return nil, fmt.Errorf("delete dvr: release expired chapters: %w", err)
	}
	// Tenant-scoped via the parent artifact (dvr_chapters has no tenant column): join foghorn.artifacts
	// so the ledger delete can't reach a same-hash parent owned by another tenant.
	if err := q.DeleteDVRChapterRowsForTenant(ctx, foghorndb.DeleteDVRChapterRowsForTenantParams{
		ArtifactHash: dvrHash, TenantID: tenant,
	}); err != nil {
		return nil, fmt.Errorf("delete dvr: remove chapter rows: %w", err)
	}

	for _, childHash := range childHashes {
		vodData := &ipcpb.VodLifecycleData{Status: ipcpb.VodLifecycleData_STATUS_DELETED, VodHash: childHash}
		if tenant != "" {
			vodData.TenantId = &tenant
		}
		if enqErr := artifactoutbox.EnqueueVodLifecycleTx(ctx, tx, vodData); enqErr != nil {
			return nil, fmt.Errorf("delete dvr: enqueue chapter lifecycle: %w", enqErr)
		}
	}
	return childHashes, nil
}

func DVRArtifactStillRecording(ctx context.Context, artifactHash string) bool {
	if db == nil {
		return false
	}
	st, err := foghorndb.New(db).GetDVRParentArtifactStatus(ctx, artifactHash)
	if err != nil || !st.Valid {
		return false
	}
	return st.String == "starting" || st.String == "recording"
}

// ClearCurrentChaptersForInactiveDVRs closes any chapter still marked
// is_current=true for a DVR artifact that is no longer recording. Used
// by the chapter sweeper to catch missed close transitions (e.g. DVR
// finalize crashed before CloseCurrentChapterForArtifact ran).
func ClearCurrentChaptersForInactiveDVRs(ctx context.Context) (int64, error) {
	if db == nil {
		return 0, sql.ErrConnDone
	}
	rows, err := foghorndb.New(db).ClearCurrentChaptersForInactiveDVRs(ctx)
	if err != nil {
		return 0, err
	}
	return rows, nil
}

// WithDVRChapterMutationTx serializes a DVR artifact's chapter mutations and
// commits them on the same transaction that owns the advisory lock. The
// callback must contain database work only; callers perform RPC, node, and
// object-store side effects after this function returns.
func WithDVRChapterMutationTx(ctx context.Context, artifactHash string, fn func(*sql.Tx) error) error {
	if db == nil {
		return sql.ErrConnDone
	}
	return database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		if err := LockDVRChapterMutationTx(ctx, tx, artifactHash); err != nil {
			return err
		}
		return fn(tx)
	})
}

// LockDVRChapterMutationTx takes the lock every change to a recording's
// chapters holds, until the transaction ends.
func LockDVRChapterMutationTx(ctx context.Context, tx *sql.Tx, artifactHash string) error {
	return foghorndb.New(tx).LockDVRChapterMutation(ctx, foghorndb.LockDVRChapterMutationParams{
		LockNamespace: dvrChapterMutationLockNamespace,
		ArtifactHash:  artifactHash,
	})
}

// ListChaptersForArtifact returns chapters for a player UI page.
// Caller MUST pass a non-zero limit; the bounded-operations invariant
// requires every API page to be capped (default 200 in the public
// surface).
func ListChaptersForArtifact(
	ctx context.Context,
	artifactHash string,
	mode string,
	intervalSeconds int32,
	startMs, endMs int64,
	limit int,
	pageToken string,
) ([]DVRChapterRow, string, error) {
	if db == nil {
		return nil, "", sql.ErrConnDone
	}
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	var cursor int64
	var cursorID string
	if pageToken != "" {
		if startPart, idPart, ok := strings.Cut(pageToken, "|"); ok {
			if _, err := fmt.Sscanf(startPart, "%d", &cursor); err == nil {
				cursorID = idPart
			}
		} else {
			var parsed int64
			if _, err := fmt.Sscanf(pageToken, "%d", &parsed); err == nil {
				cursor = parsed
			}
		}
	}
	rows, err := foghorndb.New(db).ListDVRChaptersForArtifact(ctx, foghorndb.ListDVRChaptersForArtifactParams{
		ArtifactHash: artifactHash, StartMs: startMs, EndMs: endMs, Mode: mode,
		CursorStartMs: cursor, CursorChapterID: cursorID, PageLimit: int32(limit + 1),
		IntervalSeconds: sql.NullInt32{Int32: intervalSeconds, Valid: intervalSeconds > 0},
	})
	if err != nil {
		return nil, "", fmt.Errorf("list chapters: %w", err)
	}
	out := make([]DVRChapterRow, len(rows))
	for i := range rows {
		out[i] = mapDVRChapter(rows[i].FoghornDvrChapter)
	}
	var nextToken string
	if len(out) > limit {
		nextToken = fmt.Sprintf("%d|%s", out[limit-1].StartMs, out[limit-1].ChapterID)
		out = out[:limit]
	}
	return out, nextToken, nil
}

func ListVirtualChaptersForArtifact(
	ctx context.Context,
	artifactHash string,
	mode string,
	intervalSeconds int32,
	rangeStartMs, rangeEndMs int64,
	limit int,
	pageToken string,
) ([]DVRChapterRow, string, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	policy, ok, err := ReadDVRChapterPolicy(ctx, artifactHash)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "", nil
	}
	if mode == "" {
		mode = policy.Mode
	}
	// The generator materializes only the recording's own mode and interval,
	// so any other grid would list ranges that never get a row.
	policyInterval := policy.EffectiveIntervalSeconds()
	if mode != policy.Mode {
		return nil, "", nil
	}
	if mode == ChapterModeFixedInterval && intervalSeconds > 0 && intervalSeconds != policyInterval {
		return nil, "", nil
	}
	intervalSeconds = policyInterval
	if intervalSeconds <= 0 {
		return nil, "", nil
	}
	startBound := rangeStartMs
	if startBound <= 0 || startBound < policy.StartedAtMs {
		startBound = policy.StartedAtMs
	}
	// A chapter exists once its start has passed; later ranges are not
	// listed even when the requested range extends past now.
	endBound := time.Now().UnixMilli()
	if rangeEndMs > 0 && rangeEndMs < endBound {
		endBound = rangeEndMs
	}
	if policy.EndedAtMs > 0 && endBound > policy.EndedAtMs {
		endBound = policy.EndedAtMs
	}
	if policy.EndedAtMs > 0 {
		// A stopped recording's chapters end with its media: a range that
		// starts after the last recorded segment holds none, and the stop
		// drops its row (CloseTerminalChapterTx).
		lastStartMs, lastErr := foghorndb.New(db).GetDVRLastSegmentStartMs(ctx, artifactHash)
		if lastErr != nil {
			return nil, "", lastErr
		}
		if endBound > lastStartMs+1 {
			endBound = lastStartMs + 1
		}
	}
	if endBound <= startBound {
		return nil, "", nil
	}
	tailPage := rangeStartMs <= 0 && rangeEndMs <= 0
	if tailPage && (pageToken == "" || strings.HasPrefix(pageToken, "vprev|")) {
		endCursor := endBound
		if strings.HasPrefix(pageToken, "vprev|") {
			if _, scanErr := fmt.Sscanf(strings.TrimPrefix(pageToken, "vprev|"), "%d", &endCursor); scanErr != nil {
				endCursor = endBound
			}
			if endCursor > endBound {
				endCursor = endBound
			}
		}
		if endCursor <= startBound {
			return nil, "", nil
		}
		nowMs := time.Now().UnixMilli()
		recording := DVRArtifactStillRecording(ctx, artifactHash)
		rows := make([]DVRChapterRow, 0, limit+1)
		cursorEnd := endCursor
		for len(rows) <= limit && cursorEnd > startBound {
			atMs := cursorEnd - 1
			if atMs < startBound {
				atMs = startBound
			}
			startMs, scheduledEndMs, ok := CurrentChapterBounds(mode, intervalSeconds, policy.StartedAtMs, atMs)
			if !ok || scheduledEndMs <= startMs {
				break
			}
			chapterEndMs := scheduledEndMs
			if policy.EndedAtMs > 0 && chapterEndMs > policy.EndedAtMs {
				chapterEndMs = policy.EndedAtMs
			}
			chapterID := BuildChapterID(artifactHash, mode, intervalSeconds, startMs)
			row := DVRChapterRow{
				ChapterID:       chapterID,
				ArtifactHash:    artifactHash,
				Mode:            mode,
				IntervalSeconds: sql.NullInt32{Int32: intervalSeconds, Valid: intervalSeconds > 0},
				StartMs:         startMs,
				EndMs:           chapterEndMs,
				IsCurrent:       recording && startMs <= nowMs && nowMs < chapterEndMs,
				State:           ChapterStateOpen,
			}
			rows = append([]DVRChapterRow{row}, rows...)
			cursorEnd = startMs
		}
		var overlayErr error
		rows, overlayErr = overlayMaterializedChapters(ctx, rows)
		if overlayErr != nil {
			return nil, "", overlayErr
		}
		var nextToken string
		if len(rows) > limit {
			nextToken = fmt.Sprintf("vprev|%d", rows[1].StartMs)
			rows = rows[1:]
		} else if len(rows) > 0 && rows[0].StartMs > startBound {
			nextToken = fmt.Sprintf("vprev|%d", rows[0].StartMs)
		}
		return rows, nextToken, nil
	}
	cursor := startBound
	if strings.HasPrefix(pageToken, "v|") {
		if _, scanErr := fmt.Sscanf(strings.TrimPrefix(pageToken, "v|"), "%d", &cursor); scanErr != nil {
			cursor = startBound
		}
	}

	rows := make([]DVRChapterRow, 0, limit+1)
	nowMs := time.Now().UnixMilli()
	recording := DVRArtifactStillRecording(ctx, artifactHash)
	for len(rows) <= limit && cursor < endBound {
		startMs, scheduledEndMs, ok := CurrentChapterBounds(mode, intervalSeconds, policy.StartedAtMs, cursor)
		if !ok || scheduledEndMs <= cursor {
			break
		}
		chapterEndMs := scheduledEndMs
		if policy.EndedAtMs > 0 && chapterEndMs > policy.EndedAtMs {
			chapterEndMs = policy.EndedAtMs
		}
		if scheduledEndMs > startBound && startMs < endBound {
			chapterID := BuildChapterID(artifactHash, mode, intervalSeconds, startMs)
			row := DVRChapterRow{
				ChapterID:       chapterID,
				ArtifactHash:    artifactHash,
				Mode:            mode,
				IntervalSeconds: sql.NullInt32{Int32: intervalSeconds, Valid: intervalSeconds > 0},
				StartMs:         startMs,
				EndMs:           chapterEndMs,
				IsCurrent:       recording && startMs <= nowMs && nowMs < chapterEndMs,
				State:           ChapterStateOpen,
			}
			rows = append(rows, row)
		}
		cursor = scheduledEndMs
	}
	var overlayErr error
	rows, overlayErr = overlayMaterializedChapters(ctx, rows)
	if overlayErr != nil {
		return nil, "", overlayErr
	}
	var nextToken string
	if len(rows) > limit {
		nextToken = fmt.Sprintf("v|%d", rows[limit].StartMs)
		rows = rows[:limit]
	}
	return rows, nextToken, nil
}

func overlayMaterializedChapters(ctx context.Context, rows []DVRChapterRow) ([]DVRChapterRow, error) {
	if len(rows) == 0 {
		return rows, nil
	}
	if db == nil {
		return nil, sql.ErrConnDone
	}
	// Every virtual row of one listing shares the recording's policy.
	first := rows[0]
	starts := make([]int64, 0, len(rows))
	for _, row := range rows {
		starts = append(starts, row.StartMs)
	}
	existing, err := chaptersByStart(ctx, db, first.ArtifactHash, first.Mode, first.IntervalSeconds.Int32, starts)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if row, ok := existing[rows[i].StartMs]; ok {
			rows[i] = row
		}
	}
	return rows, nil
}

// chapterPlaybackAllocationCollided runs when an allocation lost the insert to
// another replica's allocation of the same chapter.
var chapterPlaybackAllocationCollided = func() {}

// EnsureChapterPlaybackArtifact allocates a chapter's playback artifact row,
// or keeps the existing one. The row's hash derives from the chapter, so the
// chapter-origin unique index and the artifact_hash arbiter name the same row.
// Two Foghorn replicas released together (FinalizeDVR holds the recording's
// row their FOR SHARE waits on) can both pass the arbiter's pre-check, and the
// later insert then fails on the chapter-origin index once the earlier
// commits; that row is this allocation, so it runs once more and takes the ON
// CONFLICT path against it. It runs on the pool, never in a caller's
// transaction, which the failed insert would leave aborted. Any other unique
// violation, or this one again (a row of another hash holding the chapter),
// is returned.
func EnsureChapterPlaybackArtifact(ctx context.Context, pool *sql.DB, params foghorndb.EnsureChapterPlaybackArtifactParams) error {
	err := foghorndb.New(pool).EnsureChapterPlaybackArtifact(ctx, params)
	if database.UniqueViolationOn(err, "uq_foghorn_artifacts_chapter_origin") {
		chapterPlaybackAllocationCollided()
		err = foghorndb.New(pool).EnsureChapterPlaybackArtifact(ctx, params)
	}
	return err
}
