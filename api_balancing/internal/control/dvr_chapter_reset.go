package control

import (
	"context"
	"database/sql"
	"fmt"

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
