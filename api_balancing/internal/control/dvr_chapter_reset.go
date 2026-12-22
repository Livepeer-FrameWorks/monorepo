package control

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
)

// ResetChapter is one chapter returned to the finalization queue, with the
// finalize_attempts value its new retry budget starts above.
type ResetChapter struct {
	ChapterID        string
	FinalizeAttempts int32
}

// requeueFailedDVRChaptersTx returns a recording's failed chapters in the given
// states to 'closed' and their failed playback artifacts to 'finalizing' on the
// caller's transaction, which must hold the recording's chapter mutation lock.
// It is the one requeue path for failed chapters: the operator reset and the
// repair of a recording whose segments reached storage late both use it.
func requeueFailedDVRChaptersTx(ctx context.Context, q *foghorndb.Queries, tenantID, dvrHash, chapterID string, states []string, requireStoredSegment bool) ([]ResetChapter, error) {
	rows, err := q.RequeueFailedDVRChapters(ctx, foghorndb.RequeueFailedDVRChaptersParams{
		ArtifactHash: dvrHash, TenantID: tenantID, ChapterID: chapterID,
		States: states, RequireStoredSegment: requireStoredSegment,
	})
	if err != nil {
		return nil, fmt.Errorf("requeue failed chapters: %w", err)
	}
	requeued := make([]ResetChapter, 0, len(rows))
	for _, row := range rows {
		requeued = append(requeued, ResetChapter{ChapterID: row.ChapterID, FinalizeAttempts: row.FinalizeAttempts})
	}
	return requeued, nil
}

// ResetFailedDVRChapters returns the tenant's failed_permanent and
// failed_source_missing chapters of one recording to the finalization queue in
// one transaction under the recording's chapter mutation lock. An empty
// chapterID resets every failed chapter of the recording. The queue then
// dispatches them under a fresh attempt budget; finalize_attempts keeps
// counting, so the next job ID is newer than any job of an earlier attempt.
func ResetFailedDVRChapters(ctx context.Context, tenantID, dvrHash, chapterID string) ([]ResetChapter, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	var reset []ResetChapter
	err := WithDVRChapterMutationTx(ctx, dvrHash, func(tx *sql.Tx) error {
		var requeueErr error
		reset, requeueErr = requeueFailedDVRChaptersTx(ctx, foghorndb.New(tx), tenantID, dvrHash, chapterID,
			[]string{ChapterStateFailedPermanent, ChapterStateFailedSourceMissing}, false)
		return requeueErr
	})
	if err != nil {
		return nil, err
	}
	if len(reset) > 0 {
		NotifyChapterMutationCommitted()
	}
	return reset, nil
}

// ChapterReclaimFreshness is how long a chapter's reclaim fence holds. A
// reclaim pass stops starting work well within it, so a fence older than this
// means no pass runs on the chapter.
const ChapterReclaimFreshness = 5 * time.Minute

// RefinalizeChaptersForStoredSegments returns to the finalization queue the
// chapters of one recording that lack a segment that is now in storage, so
// their next version holds it: finalized or frozen chapters whose artifact
// lacks it, and chapters that failed for missing source before it was stored.
// A playback artifact that is 'ready' keeps serving the previous version until
// the new one is published. A non-empty segmentNames first checks, without the
// recording's chapter mutation lock, that one of those segments is such a
// segment; an empty chapterID considers every chapter of the recording. A
// chapter requeues once per arrival: it leaves the finalized, frozen and
// failed states until its next attempt reads the ledger. A reclaimed chapter
// that owns one of the named segments while that segment is no longer
// reclaimed returns to 'frozen' first, so the reclaim sweep deletes the
// segment again when the artifact holds it.
func RefinalizeChaptersForStoredSegments(ctx context.Context, tenantID, dvrHash, chapterID string, segmentNames []string) ([]ResetChapter, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	if len(segmentNames) > 0 {
		if _, err := foghorndb.New(db).ReopenReclaimedDVRChaptersOwningSegments(ctx, foghorndb.ReopenReclaimedDVRChaptersOwningSegmentsParams{
			ArtifactHash: dvrHash, TenantID: tenantID, SegmentNames: segmentNames,
		}); err != nil {
			return nil, fmt.Errorf("reopen reclaimed chapters owning stored segments: %w", err)
		}
		lacking, err := foghorndb.New(db).HasDVRChapterLackingStoredSegment(ctx, foghorndb.HasDVRChapterLackingStoredSegmentParams{
			ArtifactHash: dvrHash, SegmentNames: segmentNames, ReclaimStaleSeconds: ChapterReclaimFreshness.Seconds(),
		})
		if err != nil {
			return nil, fmt.Errorf("check chapters lacking stored segments: %w", err)
		}
		if !lacking {
			return nil, nil
		}
	}
	var requeued []ResetChapter
	err := WithDVRChapterMutationTx(ctx, dvrHash, func(tx *sql.Tx) error {
		q := foghorndb.New(tx)
		rows, queryErr := q.RequeueDVRChaptersForStoredSegments(ctx, foghorndb.RequeueDVRChaptersForStoredSegmentsParams{
			ArtifactHash: dvrHash, TenantID: tenantID, ChapterID: chapterID, ReclaimStaleSeconds: ChapterReclaimFreshness.Seconds(),
		})
		if queryErr != nil {
			return fmt.Errorf("requeue chapters lacking stored segments: %w", queryErr)
		}
		failedRows, queryErr := q.RequeueSourceMissingDVRChaptersForStoredSegments(ctx, foghorndb.RequeueSourceMissingDVRChaptersForStoredSegmentsParams{
			ArtifactHash: dvrHash, TenantID: tenantID, ChapterID: chapterID,
		})
		if queryErr != nil {
			return fmt.Errorf("requeue source-missing chapters with stored segments: %w", queryErr)
		}
		requeued = make([]ResetChapter, 0, len(rows)+len(failedRows))
		for _, row := range rows {
			requeued = append(requeued, ResetChapter{ChapterID: row.ChapterID, FinalizeAttempts: row.FinalizeAttempts})
		}
		for _, row := range failedRows {
			requeued = append(requeued, ResetChapter{ChapterID: row.ChapterID, FinalizeAttempts: row.FinalizeAttempts})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(requeued) > 0 {
		NotifyChapterMutationCommitted()
	}
	return requeued, nil
}

func RequeueDVRChapterFromStoredSource(ctx context.Context, tenantID, dvrHash, chapterID string) ([]ResetChapter, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	var reset []ResetChapter
	err := WithDVRChapterMutationTx(ctx, dvrHash, func(tx *sql.Tx) error {
		rows, queryErr := foghorndb.New(tx).RequeueDVRChapterFromStoredSource(ctx, foghorndb.RequeueDVRChapterFromStoredSourceParams{
			TenantID: tenantID, ArtifactHash: dvrHash, ChapterID: chapterID,
		})
		if queryErr != nil {
			return queryErr
		}
		reset = make([]ResetChapter, 0, len(rows))
		for _, row := range rows {
			reset = append(reset, ResetChapter{ChapterID: row.ChapterID, FinalizeAttempts: row.FinalizeAttempts})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(reset) > 0 {
		NotifyChapterMutationCommitted()
	}
	return reset, nil
}

// RequeueUnprovenancedChapter returns to the finalization queue a frozen
// chapter finalized before its attempt recorded source_max_sequence, while
// every segment it owns is in storage, so its next version records which
// segments it holds. Without that record reclaim cannot prove the artifact
// holds a segment and keeps every one.
func RequeueUnprovenancedChapter(ctx context.Context, tenantID, dvrHash, chapterID string) ([]ResetChapter, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	var reset []ResetChapter
	err := WithDVRChapterMutationTx(ctx, dvrHash, func(tx *sql.Tx) error {
		rows, queryErr := foghorndb.New(tx).RequeueUnprovenancedDVRChapter(ctx, foghorndb.RequeueUnprovenancedDVRChapterParams{
			ArtifactHash: dvrHash, ChapterID: chapterID, TenantID: tenantID,
			ReclaimStaleSeconds: ChapterReclaimFreshness.Seconds(),
		})
		if queryErr != nil {
			return fmt.Errorf("requeue chapter without source provenance: %w", queryErr)
		}
		for _, row := range rows {
			reset = append(reset, ResetChapter{ChapterID: row.ChapterID, FinalizeAttempts: row.FinalizeAttempts})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(reset) > 0 {
		NotifyChapterMutationCommitted()
	}
	return reset, nil
}

// RestoreMisreclaimedDVRSegments corrects reclaimed ledger rows of one
// recording that do not describe deleted copies: stored names have an object
// in storage and become 'uploaded'; lost names have none and return to
// lost_local with the reason they were lost for. The chapters that own them
// then return to 'frozen' or to the finalization queue
// (RefinalizeChaptersForStoredSegments). It returns how many rows changed.
func RestoreMisreclaimedDVRSegments(ctx context.Context, tenantID, dvrHash string, stored, lost []string) (int64, error) {
	if db == nil {
		return 0, sql.ErrConnDone
	}
	var changed int64
	err := WithDVRChapterMutationTx(ctx, dvrHash, func(tx *sql.Tx) error {
		q := foghorndb.New(tx)
		if len(stored) > 0 {
			n, queryErr := q.RestoreReclaimedDVRSegmentsStored(ctx, foghorndb.RestoreReclaimedDVRSegmentsStoredParams{
				ArtifactHash: dvrHash, SegmentNames: stored,
			})
			if queryErr != nil {
				return fmt.Errorf("restore stored reclaimed segments: %w", queryErr)
			}
			changed += n
		}
		if len(lost) > 0 {
			n, queryErr := q.RestoreReclaimedDVRSegmentsLost(ctx, foghorndb.RestoreReclaimedDVRSegmentsLostParams{
				ArtifactHash: dvrHash, SegmentNames: lost,
			})
			if queryErr != nil {
				return fmt.Errorf("restore lost reclaimed segments: %w", queryErr)
			}
			changed += n
		}
		return nil
	})
	if err != nil || changed == 0 {
		return changed, err
	}
	if _, err := RefinalizeChaptersForStoredSegments(ctx, tenantID, dvrHash, "", append(slices.Clone(stored), lost...)); err != nil {
		return changed, err
	}
	return changed, nil
}
