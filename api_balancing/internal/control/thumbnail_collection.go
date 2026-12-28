package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
)

// failedThumbnailAttemptSettle is how long past its expiry a failed attempt waits before its row is collected. The
// expiry is the claim time plus thumbnailUploadTTL and the staging PUTs are presigned for thumbnailUploadTTL just
// after the claim; a completion takes its publish lease only before the expiry, runs at most
// thumbnailCompletionDeadline, and the store may finish a copy it accepted up to projectionProviderAmbiguityWindow
// later. Past expiry plus this window nothing writes the attempt's staging or candidate objects any more, so the
// keys enqueued with the row's deletion name every object the attempt can leave behind.
const failedThumbnailAttemptSettle = thumbnailCompletionDeadline + projectionProviderAmbiguityWindow

// thumbnailCleanupStepTimeout bounds one cleanup statement, and the re-drive of one publishing attempt. It is well
// under a pass's budget, so a step that stalls is reported as an error of its own while a pass that merely runs out of
// time is not.
const thumbnailCleanupStepTimeout = 10 * time.Second

// thumbnailCleanupPhase settles due attempts in bulk. One statement selects, settles and enqueues a batch, so its cost
// is one round trip whatever the batch size, and it holds the settled rows' locks and never an asset fence: the rows
// it takes are past the point where an upload or completion can still use them.
type thumbnailCleanupPhase struct {
	name string
	// settle settles at most limit due attempts, oldest first, and returns how many.
	settle func(ctx context.Context, limit int32) (int32, error)
	// oldest returns the attempts settle takes first.
	oldest func(ctx context.Context, limit int32) ([]string, error)
}

func thumbnailCleanupPhases(q *foghorndb.Queries, backendID string, supersededBefore time.Time) []thumbnailCleanupPhase {
	suffixes := thumbnailCandidateSuffixes()
	settleSeconds := int64(failedThumbnailAttemptSettle.Seconds())
	return []thumbnailCleanupPhase{
		{
			// Every unfinished attempt past its lease, including a completion that crashed in 'publishing'.
			name: "expired",
			settle: func(ctx context.Context, limit int32) (int32, error) {
				return q.FailExpiredThumbnailAttempts(ctx, foghorndb.FailExpiredThumbnailAttemptsParams{
					RowLimit: limit, BackendID: backendID, CandidateSuffixes: suffixes,
				})
			},
			oldest: q.ListExpiredThumbnailAttemptIDs,
		},
		{
			// Published versions another version displaced longer than thumbnailReaderSafetyHorizon ago. The served key
			// is a copy of the active version, so this only reclaims storage nothing serves.
			name: "superseded",
			settle: func(ctx context.Context, limit int32) (int32, error) {
				return q.CollectSupersededThumbnailAttempts(ctx, foghorndb.CollectSupersededThumbnailAttemptsParams{
					SupersededBefore: supersededBefore, RowLimit: limit, BackendID: backendID,
				})
			},
			oldest: func(ctx context.Context, limit int32) ([]string, error) {
				return q.ListSupersededThumbnailAttemptIDs(ctx, foghorndb.ListSupersededThumbnailAttemptIDsParams{
					SupersededAt: sql.NullTime{Time: supersededBefore, Valid: true}, Limit: limit,
				})
			},
		},
		{
			// Failed attempts whose uploads and promotion copies can no longer land.
			name: "failed",
			settle: func(ctx context.Context, limit int32) (int32, error) {
				return q.CollectFailedThumbnailAttempts(ctx, foghorndb.CollectFailedThumbnailAttemptsParams{
					SettleSeconds: settleSeconds, BackendID: backendID, RowLimit: limit, CandidateSuffixes: suffixes,
				})
			},
			oldest: func(ctx context.Context, limit int32) ([]string, error) {
				return q.ListCollectableFailedThumbnailAttempts(ctx, foghorndb.ListCollectableFailedThumbnailAttemptsParams{
					SettleSeconds: settleSeconds, BackendID: backendID, RowLimit: limit,
				})
			},
		},
	}
}

// run settles up to limit attempts. A batch that fails is halved until the one attempt that cannot be settled is
// alone; that attempt is backed off through rowFailed and the rest go on. It returns how many attempts it settled and
// whether more may be due. The end of ctx leaves the rest to a later pass and is no error; what failed before it is
// still reported.
func (p thumbnailCleanupPhase) run(ctx context.Context, limit int, rowFailed func(attemptID string, cause error), phaseFailed func(operation string, cause error)) (settled int, more bool) {
	var unexplained error
	defer func() {
		if unexplained != nil {
			phaseFailed("settle", unexplained)
		}
	}()
	batch := limit
	for left := limit; left > 0; {
		batch = min(batch, left)
		n, err := p.settleBatch(ctx, batch)
		if err == nil {
			settled += n
			left -= n
			if n < batch {
				return settled, false
			}
			continue
		}
		if ctx.Err() != nil {
			return settled, true
		}
		unexplained = err
		if batch > 1 {
			batch /= 2
			continue
		}
		stepCtx, cancel := context.WithTimeout(ctx, thumbnailCleanupStepTimeout)
		ids, listErr := p.oldest(stepCtx, 1)
		cancel()
		if listErr != nil {
			unexplained = errors.Join(err, fmt.Errorf("name the failing attempt: %w", listErr))
			return settled, false
		}
		if len(ids) == 0 {
			return settled, false
		}
		rowFailed(ids[0], err)
		unexplained = nil
		left--
		batch = limit
	}
	return settled, true
}

func (p thumbnailCleanupPhase) settleBatch(ctx context.Context, limit int) (int, error) {
	stepCtx, cancel := context.WithTimeout(ctx, thumbnailCleanupStepTimeout)
	defer cancel()
	var n int32
	err := database.RetryPostgres(stepCtx, 0, 0, func() (err error) {
		n, err = p.settle(stepCtx, int32(limit))
		return err
	})
	return int(n), err
}
