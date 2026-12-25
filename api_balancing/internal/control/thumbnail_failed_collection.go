package control

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"frameworks/api_balancing/internal/artifacts"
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

type failedThumbnailAttempt struct{ attemptID, assetKey string }

// selectCollectableFailedThumbnailAttempts returns at most limit failed attempts on this cell's store that are past
// failedThumbnailAttemptSettle, oldest expiry first. A cell without a local store has nothing to select.
func selectCollectableFailedThumbnailAttempts(ctx context.Context, q *foghorndb.Queries, limit int) ([]failedThumbnailAttempt, error) {
	backendID := localBackendFingerprint()
	if backendID == "" {
		return nil, nil
	}
	rows, err := q.ListCollectableFailedThumbnailAttempts(ctx, foghorndb.ListCollectableFailedThumbnailAttemptsParams{
		SettleSeconds: int64(failedThumbnailAttemptSettle.Seconds()), BackendID: backendID, RowLimit: int32(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]failedThumbnailAttempt, len(rows))
	for i, row := range rows {
		out[i] = failedThumbnailAttempt{attemptID: row.AttemptID, assetKey: row.AssetKey}
	}
	return out, nil
}

// groupFailedThumbnailAttemptsByAsset keeps the selection order of the assets and of the attempts within one.
func groupFailedThumbnailAttemptsByAsset(attempts []failedThumbnailAttempt) (assets []string, byAsset map[string][]string) {
	byAsset = make(map[string][]string)
	for _, a := range attempts {
		if _, seen := byAsset[a.assetKey]; !seen {
			assets = append(assets, a.assetKey)
		}
		byAsset[a.assetKey] = append(byAsset[a.assetKey], a.attemptID)
	}
	return assets, byAsset
}

// collectFailedThumbnailAttempts deletes the given failed attempts of one asset and enqueues their staging and
// candidate objects for the storage cleanup worker, in one transaction under the asset fence. An attempt is deleted
// only while it is still failed, past the settle window, on this cell's store and not named by the active pointer;
// the objects of a row the delete did not take are left alone. A key that an attempt of the asset that is not
// failed, or the active pointer's token, still owns is never enqueued. A fence another transaction holds skips the
// asset for a later pass. Returns how many attempts it deleted.
func collectFailedThumbnailAttempts(ctx context.Context, dbh *sql.DB, assetKey string, attemptIDs []string) (int, error) {
	backendID := localBackendFingerprint()
	if dbh == nil || backendID == "" || strings.TrimSpace(assetKey) == "" || len(attemptIDs) == 0 {
		return 0, nil
	}
	collected := 0
	err := database.WithRetryablePostgresTx(ctx, dbh, nil, func(tx *sql.Tx) error {
		collected = 0
		q := foghorndb.New(tx)
		locked, lErr := q.TryLockThumbnailAsset(ctx, foghorndb.TryLockThumbnailAssetParams{
			LockNamespace: artifacts.ThumbnailAssetLockNamespace, AssetKey: assetKey,
		})
		if lErr != nil {
			return lErr
		}
		if !locked {
			return errTxRollbackNoop
		}
		held, hErr := heldThumbnailObjectKeys(ctx, q, assetKey)
		if hErr != nil {
			return hErr
		}
		var keys []string
		for _, attemptID := range attemptIDs {
			// The keys are read before the delete: its cascade removes the object rows they derive from.
			staging, version, kErr := reconstructAttemptObjectKeys(ctx, tx, attemptID)
			if kErr != nil {
				return kErr
			}
			recorded, rErr := q.ListThumbnailVersionKeys(ctx, attemptID)
			if rErr != nil {
				return rErr
			}
			n, dErr := q.DeleteCollectableFailedThumbnailAttempt(ctx, foghorndb.DeleteCollectableFailedThumbnailAttemptParams{
				AttemptID: attemptID, AssetKey: assetKey,
				SettleSeconds: int64(failedThumbnailAttemptSettle.Seconds()), BackendID: backendID,
			})
			if dErr != nil {
				return dErr
			}
			if n != 1 {
				continue
			}
			collected++
			keys = append(keys, staging...)
			keys = append(keys, version...)
			keys = append(keys, recorded...)
		}
		if collected == 0 {
			return errTxRollbackNoop
		}
		return EnqueueThumbnailCleanup(ctx, tx, unheldThumbnailObjectKeys(assetKey, keys, held))
	})
	if errors.Is(err, errTxRollbackNoop) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return collected, nil
}

// heldThumbnailObjectKeys returns every key an asset's attempts that are not failed may own (staging, each
// promotion try's candidate and the recorded version key) plus the deterministic served keys and the active
// pointer token's candidates for those files.
func heldThumbnailObjectKeys(ctx context.Context, q *foghorndb.Queries, assetKey string) (map[string]bool, error) {
	rows, err := q.ListHeldThumbnailObjectKeys(ctx, assetKey)
	if err != nil {
		return nil, err
	}
	pointer, pErr := q.GetThumbnailActivePointer(ctx, assetKey)
	if pErr != nil && !errors.Is(pErr, sql.ErrNoRows) {
		return nil, pErr
	}
	held := make(map[string]bool)
	files := map[string]bool{}
	for _, row := range rows {
		files[row.FileName] = true
		held[ThumbnailStagingKey(assetKey, row.AttemptID, row.FileName)] = true
		if strings.TrimSpace(row.Version) != "" {
			for _, k := range thumbnailCandidateKeys(assetKey, row.Version, row.FileName) {
				held[k] = true
			}
		}
		if k := strings.TrimSpace(row.VersionKey); k != "" {
			held[k] = true
		}
	}
	for _, file := range thumbnailAllowedFiles(files) {
		held[ThumbnailDeterministicKey(assetKey, file)] = true
		if token := strings.TrimSpace(pointer.ActiveToken); token != "" {
			for _, k := range thumbnailCandidateKeys(assetKey, token, file) {
				held[k] = true
			}
		}
	}
	return held, nil
}

// thumbnailAllowedFiles is the canonical file set an attempt can own, joined with any other file name an attempt
// of the asset recorded.
func thumbnailAllowedFiles(recorded map[string]bool) []string {
	files := append([]string(nil), canonicalThumbnailFiles...)
	seen := make(map[string]bool, len(files))
	for _, file := range files {
		seen[file] = true
	}
	for file := range recorded {
		if !seen[file] {
			seen[file] = true
			files = append(files, file)
		}
	}
	return files
}

// unheldThumbnailObjectKeys keeps the distinct keys under the asset's thumbnail prefix that no held key names, in
// their given order.
func unheldThumbnailObjectKeys(assetKey string, keys []string, held map[string]bool) []string {
	prefix := artifacts.BuildThumbnailPrefix(assetKey)
	seen := make(map[string]bool, len(keys))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] || held[k] || !strings.HasPrefix(k, prefix) {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	return out
}

// collectFailedThumbnailAttemptsPhase runs the collection over one selection and reports how many attempts it
// deleted and whether the selection was a full batch. A row error is reported against each attempt of its asset.
func collectFailedThumbnailAttemptsPhase(ctx context.Context, dbh *sql.DB, q *foghorndb.Queries, limit int, rowFailed func(phase, attemptID string, cause error) bool, phaseError func(phase, operation string, cause error)) (collected int, full, stop bool) {
	attempts, err := selectCollectableFailedThumbnailAttempts(ctx, q, limit)
	if err != nil {
		phaseError("failed", "select", err)
		return 0, false, false
	}
	assets, byAsset := groupFailedThumbnailAttemptsByAsset(attempts)
	for _, asset := range assets {
		n, cErr := collectFailedThumbnailAttempts(ctx, dbh, asset, byAsset[asset])
		if cErr != nil {
			for _, id := range byAsset[asset] {
				if rowFailed("failed", id, cErr) {
					return collected, len(attempts) == limit, true
				}
			}
			continue
		}
		collected += n
	}
	return collected, len(attempts) == limit, false
}
