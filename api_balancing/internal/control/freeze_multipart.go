package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"mime"
	"sync"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/identity"
	"frameworks/api_balancing/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

const (
	// multipartFreezeURLExpiry outlasts a slow upload. A part URL is useless once its upload is completed or aborted.
	multipartFreezeURLExpiry    = 24 * time.Hour
	multipartFreezeAbortTimeout = 15 * time.Second
	freezeRenewInterval         = time.Minute
)

// errMultipartFreezeInvalid means the store holds something other than the parts this freeze asked for.
var errMultipartFreezeInvalid = errors.New("multipart freeze does not match its plan")

// multipartFreezeUpload is the store upload of one freeze attempt. id is empty when none is recorded.
type multipartFreezeUpload struct {
	id   string
	size int64
}

// freezeSourceSizeFn reads the size of the node's complete copy, or 0 when it is unknown. Tests replace it.
var freezeSourceSizeFn = func(ctx context.Context, assetHash, nodeID, tenantID string) (int64, error) {
	if db == nil {
		return 0, nil
	}
	size := int64(0)
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var readErr error
		size, readErr = foghorndb.New(db).GetFreezeSourceSize(ctx, foghorndb.GetFreezeSourceSizeParams{
			ArtifactHash: assetHash, NodeID: nodeID, TenantID: tenantID,
		})
		return readErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil // the claim re-checks the copy and denies
	}
	return size, err
}

// beginMultipartFreeze starts the upload of a claimed attempt's candidate object and records it on the
// candidate's ledger row before any part URL leaves Foghorn. The node holds part URLs only, so the object
// cannot exist until Foghorn completes the upload, and no copy is needed to protect it from the node.
func beginMultipartFreeze(ctx context.Context, tenantID, attemptID, canonicalKey, format string, size int64) (*ipcpb.MultipartFreeze, error) {
	partSize, partCount, ok := storage.PlanServerMultipart(size)
	if !ok {
		return nil, fmt.Errorf("no multipart plan for %d bytes", size)
	}
	contentType := mime.TypeByExtension("." + format)
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	candidate := FreezePublishKey(canonicalKey, attemptID)
	uploadID, err := s3Client.CreateMultipartUpload(ctx, candidate, contentType)
	if err != nil {
		return nil, err
	}
	abort := func() {
		abortCtx, cancel := context.WithTimeout(context.Background(), multipartFreezeAbortTimeout)
		defer cancel()
		if abortErr := s3Client.AbortMultipartUpload(abortCtx, candidate, uploadID); abortErr != nil && !storage.IsNoSuchUpload(abortErr) {
			controlLogger().WithError(abortErr).WithField("candidate_key", candidate).Warn("Could not abort an undelivered multipart freeze")
		}
	}
	signed, err := s3Client.GeneratePresignedUploadParts(candidate, uploadID, partCount, multipartFreezeURLExpiry)
	if err != nil {
		abort()
		return nil, err
	}
	recorded := int64(0)
	err = database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var writeErr error
		recorded, writeErr = foghorndb.New(db).SetFreezeMultipartUpload(ctx, foghorndb.SetFreezeMultipartUploadParams{
			UploadID: uploadID, ExpectedSizeBytes: size, CandidateKey: candidate, RequestID: attemptID, TenantID: tenantID,
		})
		return writeErr
	})
	if err == nil && recorded != 1 {
		err = fmt.Errorf("%d ledger rows accepted the upload id, want 1", recorded)
	}
	if err != nil {
		abort()
		return nil, fmt.Errorf("record multipart upload: %w", err)
	}
	urls := make([]string, len(signed))
	for i, part := range signed {
		urls[i] = part.PresignedURL
	}
	return &ipcpb.MultipartFreeze{SizeBytes: size, PartSizeBytes: partSize, PartUrls: urls}, nil
}

func loadMultipartFreeze(ctx context.Context, dbh *sql.DB, candidate, requestID, tenantID string) (multipartFreezeUpload, error) {
	if dbh == nil {
		return multipartFreezeUpload{}, nil
	}
	var row foghorndb.GetFreezeMultipartUploadRow
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var readErr error
		row, readErr = foghorndb.New(dbh).GetFreezeMultipartUpload(ctx, foghorndb.GetFreezeMultipartUploadParams{
			CandidateKey: candidate, RequestID: requestID, TenantID: tenantID,
		})
		return readErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return multipartFreezeUpload{}, nil
	}
	return multipartFreezeUpload{id: row.UploadID, size: row.ExpectedSizeBytes}, err
}

// finishMultipartFreeze completes the upload from the parts the store lists, never from what the node
// reports, and checks the resulting object. It is idempotent: an object that already exists under the
// attempt's candidate key can only come from an earlier completion of this upload.
type multipartFreezeStore interface {
	HeadObjectInfo(context.Context, string) (bool, int64, string, error)
	ListUploadedParts(context.Context, string, string) ([]storage.UploadedPart, error)
	CompleteMultipartUpload(context.Context, string, string, []storage.CompletedPart) error
}

// FinishArtifactMultipart verifies and completes a server-owned immutable
// candidate upload. The caller still owns the artifact publication fence.
func FinishArtifactMultipart(ctx context.Context, store multipartFreezeStore, candidate, uploadID string, size int64) error {
	return finishMultipartFreeze(ctx, store, candidate, multipartFreezeUpload{id: uploadID, size: size})
}

func finishMultipartFreeze(ctx context.Context, store multipartFreezeStore, candidate string, upload multipartFreezeUpload) error {
	if done, err := multipartFreezeDone(ctx, store, candidate, upload.size); done || err != nil {
		return err
	}
	listed, err := store.ListUploadedParts(ctx, candidate, upload.id)
	if err != nil {
		return afterLostMultipartReply(ctx, store, candidate, upload.size, err)
	}
	partSize, partCount, ok := storage.PlanServerMultipart(upload.size)
	if !ok || len(listed) != partCount {
		return fmt.Errorf("%w: %d parts, want %d", errMultipartFreezeInvalid, len(listed), partCount)
	}
	parts := make([]storage.CompletedPart, partCount)
	for i, part := range listed {
		want := min(partSize, upload.size-int64(i)*partSize)
		if part.PartNumber != i+1 || part.SizeBytes != want || part.ETag == "" {
			return fmt.Errorf("%w: part %d is number %d with %d bytes, want %d bytes", errMultipartFreezeInvalid, i+1, part.PartNumber, part.SizeBytes, want)
		}
		parts[i] = storage.CompletedPart{PartNumber: part.PartNumber, ETag: part.ETag}
	}
	if err = store.CompleteMultipartUpload(ctx, candidate, upload.id, parts); err != nil {
		return afterLostMultipartReply(ctx, store, candidate, upload.size, err)
	}
	done, err := multipartFreezeDone(ctx, store, candidate, upload.size)
	if err == nil && !done {
		err = errors.New("the completed object is not visible yet")
	}
	return err
}

// afterLostMultipartReply accepts a failed call when the object shows that a completion landed.
func afterLostMultipartReply(ctx context.Context, store multipartFreezeStore, candidate string, size int64, callErr error) error {
	done, err := multipartFreezeDone(ctx, store, candidate, size)
	switch {
	case done:
		return nil
	case err != nil:
		return errors.Join(callErr, err)
	case storage.IsNoSuchUpload(callErr):
		return fmt.Errorf("%w: the upload is gone and left no object", errMultipartFreezeInvalid)
	}
	return callErr
}

func multipartFreezeDone(ctx context.Context, store multipartFreezeStore, candidate string, size int64) (bool, error) {
	exists, got, _, err := store.HeadObjectInfo(ctx, candidate)
	if err != nil || !exists {
		return false, err
	}
	if got != size {
		return false, fmt.Errorf("%w: the object holds %d bytes, want %d", errMultipartFreezeInvalid, got, size)
	}
	return true, nil
}

// freezeRenewals remembers when each attempt was last renewed. Nodes report progress for every block they
// read, and one database write a minute is enough to keep an attempt alive.
var freezeRenewals = struct {
	sync.Mutex
	at map[string]time.Time
}{at: map[string]time.Time{}}

func freezeRenewalDue(attemptID string, now time.Time) bool {
	freezeRenewals.Lock()
	defer freezeRenewals.Unlock()
	if last, ok := freezeRenewals.at[attemptID]; ok && now.Sub(last) < freezeRenewInterval {
		return false
	}
	for id, last := range freezeRenewals.at {
		if now.Sub(last) >= freezeRenewInterval {
			delete(freezeRenewals.at, id)
		}
	}
	freezeRenewals.at[attemptID] = now
	return true
}

// renewFreezeAttempt keeps a freeze that still uploads out of stale recovery. The update matches the exact
// attempt, node and owner, so a late report cannot extend another attempt.
func renewFreezeAttempt(progress *ipcpb.FreezeProgress, nodeID string, logger logging.Logger) {
	attemptID, assetHash := progress.GetRequestId(), progress.GetAssetHash()
	resolver := identity.Default()
	if db == nil || resolver == nil || attemptID == "" || assetHash == "" || nodeID == "" || progress.GetBytesUploaded() == 0 {
		return
	}
	if !freezeRenewalDue(attemptID, time.Now()) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	owner, err := resolver.ResolveArtifact(ctx, assetHash, "")
	if err == nil && owner.TenantID != "" {
		err = database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
			_, writeErr := foghorndb.New(db).RenewFreezeAttempt(ctx, foghorndb.RenewFreezeAttemptParams{
				ArtifactHash: assetHash, TenantID: owner.TenantID, RequestID: attemptID, NodeID: nodeID,
			})
			return writeErr
		})
	}
	if err != nil {
		logger.WithError(err).WithFields(logging.Fields{"asset_hash": assetHash, "attempt_id": attemptID}).Warn("Could not renew a freeze attempt")
	}
}
