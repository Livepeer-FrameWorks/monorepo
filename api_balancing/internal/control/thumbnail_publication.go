package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// Thumbnail crash-safe publication repo. Server-minted, node-bound attempts publish to per-attempt STAGING keys,
// get verified (provider-observed), promote to per-token candidate keys, then flip an active pointer — keyed by the
// globally-unique asset_key — via a guarded, monotonic CAS. The per-token candidate key (minted per completion;
// REQUIRED for every settlement; recorded as active_token) is PRIVATE to that completion, so a stale holder can only
// ever write its own candidate and never overwrite the winner's object. The winning candidate is then PROJECTED to the
// DETERMINISTIC served key (thumbnails/{asset}/{file}) that Chandler serves — the projection is fenced under the
// per-asset lock (see projectAndMarkThumbnail). active_version keeps the attempt id as the monotonic-CAS + GC anchor.
// tenant_id is carried as ownership/authorization attribution on every mutation, never as resource identity.

// ThumbnailStagingKey is the per-attempt upload target: never served, always garbage once the attempt ends.
func ThumbnailStagingKey(assetKey, attemptID, file string) string {
	return "thumbnails/" + assetKey + "/.staging/" + attemptID + "/" + file
}

// ThumbnailVersionKey is the immutable PRIVATE candidate object for a version segment — the publication TOKEN (required
// on every settlement; the schema CHECK-constrains active_token present). Per-token keys are never overwritten across
// holders, so a stale attempt can never corrupt a live object; the active pointer alone decides which candidate is the
// winner, and that winner is PROJECTED to the deterministic served key `thumbnails/{asset}/{file}` that Chandler serves
// (the version key itself is internal, never served directly). The deterministic key doubles as the legacy fixed key
// for pre-state-machine rows.
func ThumbnailVersionKey(assetKey, version, file string) string {
	return "thumbnails/" + assetKey + "/v/" + version + "/" + file
}

// thumbnailCandidateTries is how many CopyObject requests a completion may spend promoting one file. Each try writes
// its own candidate key, so a retry never waits at the store behind the copy it abandoned.
const thumbnailCandidateTries = 3

// thumbnailCandidateKey is the candidate key of one promotion try (1-based): the token's version key for the first
// try and the version segment "{token}.{try}" after it. The recorded version_key names the try that landed.
func thumbnailCandidateKey(assetKey, token, file string, try int) string {
	if try <= 1 {
		return ThumbnailVersionKey(assetKey, token, file)
	}
	return ThumbnailVersionKey(assetKey, fmt.Sprintf("%s.%d", token, try), file)
}

// thumbnailCandidateKeys lists every candidate key a completion holding token may have written for file, so cleanup
// reclaims an abandoned try's object that the store completed after the client gave up on it.
func thumbnailCandidateKeys(assetKey, token, file string) []string {
	keys := make([]string, 0, thumbnailCandidateTries)
	for try := 1; try <= thumbnailCandidateTries; try++ {
		keys = append(keys, thumbnailCandidateKey(assetKey, token, file, try))
	}
	return keys
}

// ThumbnailDeterministicKey is the STABLE served key Chandler serves at /assets/{asset}/{file}: thumbnails/{asset}/{file},
// with no version segment. The activated winner is PROJECTED here (copy from its private v/{token}/… candidate) and the
// projection is durably recovered (published-but-unprojected attempts are re-driven, then reasserted past the max-copy
// window), so it is not merely best-effort. Chandler serves this key directly with no version resolve. See
// docs/architecture/thumbnails.md.
func ThumbnailDeterministicKey(assetKey, file string) string {
	return "thumbnails/" + assetKey + "/" + file
}

// ThumbnailObject is one allowlisted file an attempt owns.
type ThumbnailObject struct {
	FileName   string
	StagingKey string
	VersionKey string
	ETag       string
	SizeBytes  int64
	Verified   bool
}

// ThumbnailAssignment is a server-minted publication attempt.
type ThumbnailAssignment struct {
	AttemptID          string
	TenantID           string
	AssetKey           string
	NodeID             string
	DestinationCluster string
	Status             string
	Version            string
	Expiry             time.Time
}

// ClaimThumbnailAttempt persists a new attempt (status='assigned') and its per-file object rows (staging keys)
// in ONE transaction, BEFORE the node holds any PUT URL. Objects are promoted to a per-token candidate key at
// publish time. Fail-closed on any incomplete identity or empty file set. Returns claimed=false on a reject.
//
// durable_backend_local is recorded TRUE — the write-time backend evidence (I2). This is a KNOWN value under the
// current single-S3-backend-per-cell scope, not an assumption: the mint (processThumbnailUploadRequest) drops
// StorageUnavailable AND StorageMintViaFederation BEFORE it ever claims, so an attempt only reaches this function
// for a StorageMintLocal destination — the bytes are on THIS cell's local S3. Persisting it atomically in the
// INSERT lets cleanup route the sweep local even when the destination cluster id differs (a locally-backed
// alias), without reconstructing from current routing.
func ClaimThumbnailAttempt(ctx context.Context, dbh *sql.DB, attemptID, tenantID, assetKey, nodeID, destinationCluster string, files []string, expiry time.Time) (claimed bool, err error) {
	outcome, err := ClaimThumbnailAttemptOutcome(ctx, dbh, attemptID, tenantID, assetKey, nodeID, destinationCluster, files, expiry)
	return err == nil && outcome == ThumbnailClaimed, err
}

// ThumbnailClaimOutcome says whether ClaimThumbnailAttemptOutcome recorded the attempt and, when it did not, why.
type ThumbnailClaimOutcome int

const (
	// ThumbnailClaimNotRecorded accompanies an error: the claim transaction failed and nothing was written.
	ThumbnailClaimNotRecorded ThumbnailClaimOutcome = iota
	// ThumbnailClaimed means the assignment and its staging object rows are durable.
	ThumbnailClaimed
	// ThumbnailClaimIncompleteIdentity means a required identity field (attempt, tenant, asset, node,
	// destination cluster, files) or the database handle was missing.
	ThumbnailClaimIncompleteIdentity
	// ThumbnailClaimParentTerminal means the asset's artifact is deleted, failed, expired or aborted.
	ThumbnailClaimParentTerminal
	// ThumbnailClaimAssetTombstoned means the asset carries a deletion cleanup obligation (a deleted live stream).
	ThumbnailClaimAssetTombstoned
)

func (o ThumbnailClaimOutcome) String() string {
	switch o {
	case ThumbnailClaimed:
		return "claimed"
	case ThumbnailClaimIncompleteIdentity:
		return "incomplete_identity"
	case ThumbnailClaimParentTerminal:
		return "parent_terminal"
	case ThumbnailClaimAssetTombstoned:
		return "asset_tombstoned"
	default:
		return "not_recorded"
	}
}

// ClaimThumbnailAttemptOutcome is ClaimThumbnailAttempt reporting why a claim was refused. A refusal returns a nil
// error with the refusal outcome; ThumbnailClaimNotRecorded is returned only with an error.
func ClaimThumbnailAttemptOutcome(ctx context.Context, dbh *sql.DB, attemptID, tenantID, assetKey, nodeID, destinationCluster string, files []string, expiry time.Time) (ThumbnailClaimOutcome, error) {
	if dbh == nil || attemptID == "" || tenantID == "" || assetKey == "" || nodeID == "" || destinationCluster == "" || len(files) == 0 {
		return ThumbnailClaimIncompleteIdentity, nil
	}
	stagingKeys := make([]string, len(files))
	for i, f := range files {
		stagingKeys[i] = ThumbnailStagingKey(assetKey, attemptID, f)
	}
	outcome := ThumbnailClaimNotRecorded
	err := database.WithRetryablePostgresTx(ctx, dbh, nil, func(tx *sql.Tx) error {
		outcome = ThumbnailClaimNotRecorded
		// Per-asset fence FIRST: serialize with a concurrent stream-deletion (RecordStreamCleanupObligation) so the
		// tombstone check below cannot race an as-yet-uninserted tombstone row (a row lock can't fence a missing row).
		if lErr := lockThumbnailAsset(ctx, tx, assetKey); lErr != nil {
			return lErr
		}

		// TERMINAL-PARENT FENCE at claim: never hand out upload authority for an artifact that is already terminal
		// (deleted/failed/expired/aborted) — a later publish would be fenced anyway, but only after the node
		// uploaded garbage to staging. The parent row is locked FOR UPDATE; the
		// asset advisory lock above also fences deletion when no row exists yet. A
		// live stream_id has no artifact row (not found → proceed).
		var parentTerminal bool
		parentTerminal, tErr := foghorndb.New(tx).LockThumbnailParentTerminal(ctx, assetKey)
		if tErr != nil && !errors.Is(tErr, sql.ErrNoRows) {
			return tErr
		}
		if tErr == nil && parentTerminal {
			outcome = ThumbnailClaimParentTerminal
			return errTxRollbackNoop // fail-closed: parent is terminal, no upload authority
		}

		// TOMBSTONE FENCE at claim: a live stream (no artifacts row) that was deleted has a durable cleanup obligation
		// instead of a terminal artifact row. Never hand out upload authority for a tombstoned asset — otherwise the
		// node uploads staging garbage the cleanup sweep must chase. The asset lock
		// above serializes this plain tombstone read with deletion.
		if tombstoned, tsErr := assetTombstonedTx(ctx, tx, assetKey); tsErr != nil {
			return tsErr
		} else if tombstoned {
			outcome = ThumbnailClaimAssetTombstoned
			return errTxRollbackNoop
		}

		// Backend capture (RFC I2): record the fingerprint of THIS cell's local store ON the assignment. The bytes are
		// known-local here (see the durable_backend_local note above), so cleanup later compares this recorded id against
		// the cell's current store and fails closed on a mismatch (a forbidden repoint). FAIL CLOSED on an empty fingerprint:
		// a cell handing out thumbnail-upload authority must have a local store to attribute, and a fresh assignment must
		// never be written unattributed (which cleanup would later have to guess a store for).
		backendID := localBackendFingerprint()
		if backendID == "" {
			return fmt.Errorf("claim thumbnail attempt %s: no local backend fingerprint to attribute the assignment (no local S3 store) — refusing to mint upload authority", attemptID)
		}
		q := foghorndb.New(tx)
		if execErr := q.InsertThumbnailAssignment(ctx, foghorndb.InsertThumbnailAssignmentParams{
			AttemptID: attemptID, TenantID: tenantID, AssetKey: assetKey, NodeID: nodeID,
			DestinationCluster: destinationCluster, Expiry: expiry, BackendID: sql.NullString{String: backendID, Valid: true},
			FileNames: files, StagingKeys: stagingKeys,
		}); execErr != nil {
			return execErr
		}
		outcome = ThumbnailClaimed
		return nil
	})
	if errors.Is(err, errTxRollbackNoop) {
		return outcome, nil
	}
	if err != nil {
		return ThumbnailClaimNotRecorded, err
	}
	return outcome, nil
}

// LoadThumbnailAttempt returns the assignment + its object rows for a completion to bind against. found=false
// when no assignment exists for the attempt (the node echoed an unknown/expired-swept id).
func LoadThumbnailAttempt(ctx context.Context, dbh *sql.DB, attemptID string) (ThumbnailAssignment, []ThumbnailObject, bool, error) {
	var a ThumbnailAssignment
	if dbh == nil || attemptID == "" {
		return a, nil, false, nil
	}
	q := foghorndb.New(dbh)
	row, err := q.GetThumbnailAssignment(ctx, attemptID)
	if errors.Is(err, sql.ErrNoRows) {
		return a, nil, false, nil
	}
	if err != nil {
		return a, nil, false, err
	}
	a = ThumbnailAssignment{AttemptID: row.AttemptID, TenantID: row.TenantID, AssetKey: row.AssetKey, NodeID: row.NodeID,
		DestinationCluster: row.DestinationCluster, Status: row.Status, Version: row.Version, Expiry: row.Expiry}
	rows, qErr := q.ListThumbnailObjects(ctx, attemptID)
	if qErr != nil {
		return a, nil, false, qErr
	}
	objs := make([]ThumbnailObject, len(rows))
	for i, o := range rows {
		objs[i] = ThumbnailObject{FileName: o.FileName, StagingKey: o.StagingKey, VersionKey: o.VersionKey,
			ETag: o.Etag, SizeBytes: o.SizeBytes, Verified: o.Verified}
	}
	return a, objs, true, nil
}

// MarkThumbnailObjectVerified records the provider-observed identity of a promoted object (version_key + etag +
// size) and marks it verified. FENCED on the owning assignment still being in a non-terminal, non-expired state
// (moved=false otherwise): a concurrent recovery that failed the attempt, or an expired attempt, must not have
// its objects recorded — so a promoted candidate can never be attached to a dead assignment. Provider values
// are authoritative; the completion HEAD-verifies staging and promotes to the version key before calling this.
// MarkThumbnailObjectVerifiedToken records a verified object, CAS'ing the completion's publication lease token: a
// STALE holder (its lease expired and a peer re-acquired, minting a new token) matches zero rows — it can record
// verified objects only while it still owns the lease. The version_key it wrote is its OWN private candidate
// (`v/{token}/…`), so it can never overwrite the winner's object either way. The token is REQUIRED (a settlement
// without a held lease is fail-closed); production always holds one (the completion acquires it, recovery threads
// the persisted one).
func MarkThumbnailObjectVerifiedToken(ctx context.Context, dbh *sql.DB, attemptID, file, versionKey, etag string, size int64, token string) (bool, error) {
	return markThumbnailObjectsVerified(ctx, dbh, attemptID, []ThumbnailObject{{FileName: file, VersionKey: versionKey, ETag: etag, SizeBytes: size}}, token)
}

// markThumbnailObjectsVerified is MarkThumbnailObjectVerifiedToken for all of an attempt's promoted objects in one
// statement. It returns true only when every object was recorded.
func markThumbnailObjectsVerified(ctx context.Context, dbh *sql.DB, attemptID string, objs []ThumbnailObject, token string) (bool, error) {
	if dbh == nil || token == "" || len(objs) == 0 {
		return false, nil
	}
	params := foghorndb.VerifyThumbnailObjectsParams{AttemptID: attemptID, PublishLeaseToken: sql.NullString{String: token, Valid: true}}
	for _, o := range objs {
		params.FileNames = append(params.FileNames, o.FileName)
		params.VersionKeys = append(params.VersionKeys, o.VersionKey)
		params.Etags = append(params.Etags, o.ETag)
		params.Sizes = append(params.Sizes, o.SizeBytes)
	}
	n, err := foghorndb.New(dbh).VerifyThumbnailObjects(ctx, params)
	if err != nil {
		return false, err
	}
	return n == int64(len(objs)), nil
}

// NOTE: the pre-publication status transitions (assigned → uploading → verifying, or → failed) are driven ONLY by
// tests, via a test-only helper (see thumbnail_transition_testonly_test.go). Production reaches 'publishing'/
// 'published' exclusively through the token-fenced EnterThumbnailPublishingToken / PublishThumbnailAttemptToken, so
// there is no exported generic-transition seam that could create publication state outside the token contract.

// parentArtifactTombstoned reports whether the asset an asset_key names must STOP thumbnail publication: either
// its parent artifact is in a terminal state, OR — for a live stream_id with no
// artifact row — a durable cleanup tombstone (stream_cleanup_obligation) exists. Used to fence promotion so a
// completion never publishes for a gone/dead parent (and never writes version objects into a prefix a purge or a
// stream-cleanup sweep is about to reclaim).
func parentArtifactTombstoned(ctx context.Context, dbh *sql.DB, assetKey string) (bool, error) {
	if dbh == nil || strings.TrimSpace(assetKey) == "" {
		return false, nil
	}
	tombstoned, err := foghorndb.New(dbh).ThumbnailParentTombstoned(ctx, assetKey)
	if err != nil {
		return false, err
	}
	return tombstoned.Bool, nil
}

// FailThumbnailAttempt terminally fails a non-terminal attempt (a mint that could not prepare every presigned URL,
// or a completion whose parent artifact is tombstoned) and enqueues its staging objects, which nothing reads once
// the attempt is failed and nothing else enqueues. Staging objects are garbage in every state, so they are enqueued
// even when the attempt was already terminal; version objects are never touched here. Idempotent.
func FailThumbnailAttempt(ctx context.Context, dbh *sql.DB, attemptID string) error {
	if dbh == nil {
		return nil
	}
	return database.WithRetryablePostgresTx(ctx, dbh, nil, func(tx *sql.Tx) error {
		if err := foghorndb.New(tx).FailThumbnailAttempt(ctx, attemptID); err != nil {
			return err
		}
		staging, _, err := reconstructAttemptObjectKeys(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		return EnqueueThumbnailCleanup(ctx, tx, staging)
	})
}

// AcquireThumbnailPublishLease claims a token-fenced publication lease for an attempt and returns the holder
// TOKEN. It succeeds only when the attempt is non-terminal, UNEXPIRED (DB time), and NOT currently leased. The
// returned token is threaded through every subsequent settlement (MarkThumbnailObjectVerified,
// EnterThumbnailPublishing, PublishThumbnailAttempt), each of which CASes it — so a STALE holder whose lease
// expired and was re-acquired by a peer matches zero rows and cannot publish. The holder writes its promoted object
// to a per-token CANDIDATE key (v/{token}/…), so a stale holder can only ever overwrite its OWN candidate, never
// the winner's. The recovery fail-sweep honors the live lease. Returns token=="" (no error) when already leased.
func AcquireThumbnailPublishLease(ctx context.Context, dbh *sql.DB, attemptID string, leaseTTL time.Duration) (token string, err error) {
	if dbh == nil || attemptID == "" {
		return "", nil
	}
	t, scanErr := foghorndb.New(dbh).AcquireThumbnailPublishLease(ctx, foghorndb.AcquireThumbnailPublishLeaseParams{
		AttemptID: attemptID, LeaseSeconds: int64(leaseTTL.Seconds()),
	})
	if errors.Is(scanErr, sql.ErrNoRows) {
		return "", nil // already leased by a live holder, or terminal/expired
	}
	if scanErr != nil {
		return "", scanErr
	}
	return t.String, nil
}

// ThumbnailCandidateVersion is the version segment served for a token-fenced publication: it IS the holder token,
// so each completion promotes to a private candidate key v/{token}/{file} that a stale holder can never share.
func ThumbnailCandidateVersion(token string) string { return token }

// EnterThumbnailPublishingToken moves an in-flight attempt (assigned/uploading/verifying) into 'publishing' — the
// durable state that gates the pointer CAS and blocks re-entry through the earlier states — CAS'ing the completion's
// lease token so a stale holder whose lease was re-acquired cannot advance it. Idempotent for an attempt already
// 'publishing' (matches zero rows); terminal attempts are not moved. The token is REQUIRED (fail-closed on empty).
func EnterThumbnailPublishingToken(ctx context.Context, dbh *sql.DB, attemptID, token string) (moved bool, err error) {
	if dbh == nil || token == "" {
		return false, nil
	}
	n, execErr := foghorndb.New(dbh).EnterThumbnailPublishing(ctx, foghorndb.EnterThumbnailPublishingParams{
		AttemptID: attemptID, PublishLeaseToken: sql.NullString{String: token, Valid: true},
	})
	if execErr != nil {
		return false, execErr
	}
	return n == 1, nil
}

// settleFailedWithVersionCleanup marks a still-'publishing' attempt 'failed' and enqueues its staging and promoted
// version objects for durable cleanup, IN the given transaction — so a non-activating attempt (a stale loser or one
// whose parent was tombstoned) never leaves its objects orphaned: no later phase enqueues a failed attempt's
// objects. Must run under the attempt row lock.
func settleFailedWithVersionCleanup(ctx context.Context, tx *sql.Tx, attemptID string) error {
	// Reconstruct the keys deterministically so a promoted-but-unrecorded object is still reclaimed.
	stagingKeys, versionKeys, kErr := reconstructAttemptObjectKeys(ctx, tx, attemptID)
	if kErr != nil {
		return kErr
	}
	if eErr := EnqueueThumbnailCleanup(ctx, tx, append(stagingKeys, versionKeys...)); eErr != nil {
		return eErr
	}
	return foghorndb.New(tx).SettlePublishingThumbnailFailed(ctx, attemptID)
}

// PublishThumbnailAttempt is the atomic pointer switch. In ONE transaction it: (1) LOCKS the attempt row and
// guards it is in 'publishing', unexpired, fully verified, and its parent artifact is not tombstoned; (2) flips
// the active pointer (keyed by the globally-unique asset_key) to this attempt's version via a MONOTONIC CAS — a
// stale attempt (created before the pointer's current attempt) does NOT regress it; (3) marks the attempt
// 'published' and commits the durable side effects atomically. Returns activated=true iff the pointer now serves
// this attempt's version. A non-'publishing', expired, unverified, or tombstoned attempt returns (false, nil)
// with no pointer change; a non-activating attempt is settled 'failed' with its version objects enqueued for
// cleanup so it never leaks. asset_key is the globally-unique identity; tenant_id is ownership attribution.
// PublishThumbnailAttemptToken is the token-fenced pointer switch. It (1) CASes the completion's lease token in the
// eligibility SELECT (REQUIRED, non-empty), so a stale holder whose lease was re-acquired cannot flip the pointer;
// (2) records the WINNING version's token as active_token (the winner is then projected to the DETERMINISTIC served
// key thumbnails/{asset}/{file}, which is what Chandler serves — active_token is the internal winner, not the served
// path); and (3) on a win DE-REGISTERS this winner's candidate objects from
// the cleanup queue (they were enqueued BEFORE promotion), so the now-live version is never deleted while a
// losing/stale completion's distinct per-token candidate stays queued and is reclaimed. In ONE transaction it also
// LOCKS + re-guards the attempt is 'publishing'/unexpired/verified/parent-not-tombstoned, flips the active pointer
// via a monotonic claim_seq CAS, marks 'published', and commits the durable side effects. A non-activating attempt
// is settled 'failed' with its objects enqueued so it never leaks. asset_key is the identity; tenant_id attribution.
func PublishThumbnailAttemptToken(ctx context.Context, dbh *sql.DB, attemptID, token string) (activated bool, err error) {
	return publishThumbnailAttemptToken(ctx, dbh, attemptID, token, false)
}

// publishThumbnailAttemptToken is PublishThumbnailAttemptToken; with tryLock it skips the attempt (false, nil)
// instead of waiting when another transaction holds the asset fence, as recovery does.
func publishThumbnailAttemptToken(ctx context.Context, dbh *sql.DB, attemptID, token string, tryLock bool) (activated bool, err error) {
	if dbh == nil || attemptID == "" || token == "" {
		return false, nil
	}
	err = database.WithRetryablePostgresTx(ctx, dbh, nil, func(tx *sql.Tx) error {
		activated = false
		q := foghorndb.New(tx)
		// Take the per-asset lock before any assignment row lock. The lookup inside
		// LockThumbnailAttemptAsset is non-locking and asset_key is immutable; the
		// guarded row lock below then re-establishes eligibility. This common order
		// prevents pointer finalization (asset -> assignments) from deadlocking with
		// publication (assignments -> asset).
		if tryLock {
			if locked, lErr := tryLockThumbnailAttemptAsset(ctx, q, attemptID); lErr != nil {
				return lErr
			} else if !locked {
				return errTxRollbackNoop
			}
		} else if lErr := q.LockThumbnailAttemptAsset(ctx, foghorndb.LockThumbnailAttemptAssetParams{
			LockNamespace: artifacts.ThumbnailAssetLockNamespace,
			AttemptID:     attemptID,
		}); lErr != nil {
			return lErr
		}

		// Lock the attempt row for the whole transaction and re-check its guards: a
		// concurrent expiry-recovery sweep can then neither fail+enqueue this attempt
		// between the read and pointer flip nor be raced by it.
		assignment, selErr := q.LockPublishableThumbnailAttempt(ctx, foghorndb.LockPublishableThumbnailAttemptParams{
			AttemptID: attemptID, PublishLeaseToken: sql.NullString{String: token, Valid: true},
		})
		if errors.Is(selErr, sql.ErrNoRows) {
			return errTxRollbackNoop // not eligible: not publishing, expired, already terminal, or an object is unverified
		}
		if selErr != nil {
			return selErr
		}
		assetKey, tenantID := assignment.AssetKey, assignment.TenantID

		// PARENT-TOMBSTONE FENCE: never activate a thumbnail whose parent artifact is being purged, or a completion
		// racing a purge could flip the pointer to a version the purge is deleting. The row is locked FOR UPDATE so
		// this serializes against the soft-delete UPDATE and the hard-delete — a publisher that observed 'ready'
		// commits its pointer BEFORE the artifact can be marked deleted, and one that races the deletion sees
		// 'deleted' and settles failed. Read by artifact_hash alone (globally unique + single-owner) so the fence
		// catches the tombstone regardless of tenant; a live stream_id has no artifact row (not found → proceed).
		artifactTerminal, tErr := q.LockThumbnailParentTerminal(ctx, assetKey)
		if tErr != nil && !errors.Is(tErr, sql.ErrNoRows) {
			return tErr
		}
		if tErr == nil && artifactTerminal {
			if sErr := settleFailedWithVersionCleanup(ctx, tx, attemptID); sErr != nil {
				return sErr
			}
			return nil
		}

		// TOMBSTONE FENCE (live streams): an asset with no artifacts row cannot be caught by the terminal-status fence
		// above, so a deleted LIVE stream is fenced here by its durable cleanup obligation. The asset advisory lock
		// serializes this plain read with RecordStreamCleanupObligation. If tombstoned, settle this attempt failed (enqueue its
		// version objects for cleanup) rather than flip the pointer to a version the cleanup sweep is about to delete.
		if tombstoned, tsErr := assetTombstonedTx(ctx, tx, assetKey); tsErr != nil {
			return tsErr
		} else if tombstoned {
			if sErr := settleFailedWithVersionCleanup(ctx, tx, attemptID); sErr != nil {
				return sErr
			}
			return nil
		}

		// Capture the currently-active version (if any) BEFORE the CAS so we can stamp its supersession time when
		// this attempt displaces it — the reader-safety horizon the GC honors is measured from that stamp. asset_key
		// is globally unique, so this is a single-row read.
		prior, sErr := q.GetThumbnailActiveVersion(ctx, assetKey)
		if sErr != nil && !errors.Is(sErr, sql.ErrNoRows) {
			return sErr
		}
		priorVersion := sql.NullString{String: prior, Valid: sErr == nil}

		// Monotonic pointer CAS keyed by the globally-unique asset_key: advance only when this attempt is
		// new as the pointer's current attempt by the server-owned STRICTLY-MONOTONIC claim_seq (never created_at,
		// which is not a total order across equal timestamps / HA clock skew). Re-publishing the same attempt remains
		// idempotent by identity; a distinct attempt must have a strictly greater claim. The strict comparison also
		// fences a legacy/new allocator tie during a rolling upgrade. The tenant_id guard is defence-in-depth
		// ownership attribution: asset_key is single-owner so it
		// always matches, but a mismatched write can never hijack another owner's pointer.
		n, upErr := q.ActivateThumbnailPointer(ctx, foghorndb.ActivateThumbnailPointerParams{
			ActiveVersion: attemptID, AssetKey: assetKey, TenantID: tenantID,
			ActiveToken: sql.NullString{String: token, Valid: true},
		})
		if upErr != nil {
			return upErr
		}
		activated = n == 1

		if activated {
			// Winner: stamp the displaced version's supersession time (the GC horizon anchor) and mark published.
			if priorVersion.Valid && priorVersion.String != "" && priorVersion.String != attemptID {
				if sErr := q.MarkThumbnailSuperseded(ctx, priorVersion.String); sErr != nil {
					return sErr
				}
			}
			// Under the row lock this must affect exactly one row; a 0-row result means the guarded state changed
			// despite the lock — roll back rather than commit a pointer flip whose attempt is not 'published'.
			published, mErr := q.MarkThumbnailPublished(ctx, attemptID)
			if mErr != nil {
				return mErr
			}
			if published != 1 {
				return fmt.Errorf("thumbnail publish: attempt %s left 'publishing' under lock; rolling back", attemptID)
			}
			// Enqueue the now-superseded staging objects (garbage once promoted) atomically with the pointer flip.
			// has_thumbnails is NOT flipped here: it is deferred to projectAndMarkThumbnail, which runs only AFTER the
			// winner's objects are projected to their deterministic served keys — so the API never advertises a thumbnail
			// Chandler cannot yet serve. A crash after the CAS but before projection leaves the attempt 'published' +
			// UNPROJECTED (deterministic_projected_at IS NULL); the recovery reconciler re-drives the projection and then
			// flips has_thumbnails, so the durable side effect is never permanently skipped.
			objects, oErr := q.ListThumbnailObjects(ctx, attemptID)
			if oErr != nil {
				return oErr
			}
			stagingKeys, winnerKeys := make([]string, len(objects)), make([]string, len(objects))
			for i, o := range objects {
				stagingKeys[i], winnerKeys[i] = o.StagingKey, o.VersionKey
			}
			if eErr := EnqueueThumbnailCleanup(ctx, tx, stagingKeys); eErr != nil {
				return eErr
			}
			// De-register THIS winner's candidate objects (the completion enqueued them BEFORE promotion). Their keys
			// are the recorded version_key column (per-token `v/{token}/…`), now the LIVE served version — leaving them
			// queued would let the cleanup worker delete the live object. A losing/stale completion's candidate is a
			// DISTINCT per-token key that stays queued and is reclaimed; the prior winner's set is re-armed by the GC
			// after the reader-safety horizon via its recorded version_key, so nothing leaks.
			if dErr := DequeueThumbnailCleanup(ctx, tx, winnerKeys); dErr != nil {
				return dErr
			}
		} else {
			// Non-activating attempt (a newer version owns the pointer, or the ownership guard rejected it): settle
			// it 'failed' with its promoted version objects enqueued for cleanup, so it never leaks.
			if sErr := settleFailedWithVersionCleanup(ctx, tx, attemptID); sErr != nil {
				return sErr
			}
		}
		return nil
	})
	if errors.Is(err, errTxRollbackNoop) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return activated, nil
}

// projectionProviderAmbiguityWindow is the assumed maximum time an object store may still COMPLETE a copy it accepted
// AFTER the client context that issued it was cancelled — the irreducible ambiguity of a non-atomic remote copy. This
// 5-minute value is an EXPLICITLY ACCEPTED BETA ASSUMPTION, NOT a provider guarantee: Hetzner/R2 do not publish such a
// bound, so it is a deliberately conservative estimate (small-object copies complete in ms). It is the single knob to
// widen if late convergence is observed.
//
// Because the value is an assumption rather than a guarantee, the convergence it underwrites (the one-shot reassert and
// the delayed second sweep) is NOT strictly bounded: a straggler copy that completes LATER than this window is not
// corrected — it can overwrite the winner (a cosmetic thumbnail regression) or resurrect a deleted object (a
// revocation gap: Chandler serves the deterministic key regardless of control rows). This is the ACCEPTED, rare
// residual risk for the beta — it degrades a cosmetic thumbnail, never the durability of primary media.
const projectionProviderAmbiguityWindow = 5 * time.Minute

// thumbnailUploadTTL is how long a presigned staging-upload PUT stays valid after Foghorn issues it (see the mint
// site in ProcessThumbnailUpload). It is the OPERATION LIFETIME that bounds the deletion-straggler window below: an
// attempt that passed CLAIM just before the deletion tombstone can hold a valid PUT this long, so its object can still
// land (and then be promoted) up to this long AFTER the tombstone.
const thumbnailUploadTTL = 15 * time.Minute

// DeterministicCopyWindow bounds the two eventual-convergence mechanisms — the winner's one-shot reassert
// (deterministic_reassert_at) and the deletion's delayed second sweep + finalize (StreamCleanupJob). Both are anchored
// at an EVENT (the winner's settle, or the deletion tombstone), but a straggler object can be produced by an attempt
// that passed CLAIM BEFORE that event and then stays in flight. The bounding OPERATION LIFETIME is the presigned upload
// PUT (thumbnailUploadTTL, 15m) — the longest an object issued just before the anchor can still land — NOT the copy
// deadline (2m): a staging PUT presigned before the tombstone can land at +15m, and finalizing (deleting the control
// rows) before then would strand it. The store may then complete the abandoned promote up to
// projectionProviderAmbiguityWindow later, so the window is the SUM. A copy completing later than that assumption is
// the accepted residual risk documented on projectionProviderAmbiguityWindow.
const DeterministicCopyWindow = thumbnailUploadTTL + projectionProviderAmbiguityWindow

// projectAndMarkThumbnail projects a published winner's version objects to the DETERMINISTIC served key under an
// EVENTUAL-consistency contract. A PostgreSQL lock CANNOT make the copy strictly serial: the copy's DESTINATION write is
// unconditional (PromoteObject conditions only on the SOURCE ETag) and a copy the store has accepted can complete AFTER
// the client context is cancelled and any transaction released — so a loser's straggler can overwrite the winner. It
// therefore does NOT hold a lock across S3 I/O; it converges in three bounded steps:
//
//  1. CLAIM (short tx + per-asset lock): gate on not-tombstoned/terminal and this attempt still being the ACTIVE,
//     published, unprojected pointer. No S3 runs under the lock.
//  2. COPY (no tx, no lock): copy each version object to its deterministic served key.
//  3. SETTLE (short tx + per-asset lock): re-verify still-active + not-tombstoned/terminal, then stamp
//     deterministic_projected_at + expose has_thumbnails AND arm deterministic_reassert_at = NOW()+window. A superseded
//     loser that copied never settles (the CAS rejects it); its straggler overwrite is corrected by the current
//     winner's reassert (ReassertThumbnailProjection), which re-copies once past the window — for a straggler that
//     lands WITHIN the window. A copy completing later than the assumed provider tail is the accepted residual risk
//     (see projectionProviderAmbiguityWindow), not corrected by the one-shot reassert.
//
// Returns marked=true only when the settle committed. Idempotent; a failed/incomplete copy or a lost race commits
// nothing and leaves the attempt for recovery / the newer winner.
func projectAndMarkThumbnail(ctx context.Context, dbh *sql.DB, client S3ClientInterface, attemptID, assetKey, tenantID, servingCluster string, objs []ThumbnailObject, logger logging.Logger) (bool, error) {
	if dbh == nil || client == nil || attemptID == "" {
		return false, nil
	}
	// 1. CLAIM: gate this projection (no S3 under the lock).
	claimed, cErr := gateThumbnailProjection(ctx, dbh, attemptID, assetKey, false)
	if cErr != nil || !claimed {
		return false, cErr
	}
	if !copyPublishedThumbnail(ctx, client, assetKey, objs, logger) {
		return false, nil
	}
	// 3. SETTLE: CAS-stamp projected + has_thumbnails + the serving cluster + arm the reassert clock.
	marked, _, err := settleThumbnailProjection(ctx, dbh, attemptID, assetKey, tenantID, servingCluster)
	return marked, err
}

// copyPublishedThumbnail is step 2 of projection.
func copyPublishedThumbnail(ctx context.Context, client S3ClientInterface, assetKey string, objs []ThumbnailObject, logger logging.Logger) bool {
	// COPY: outside any transaction / lock, under a context CAPPED at thumbnailCompletionDeadline. This cap bounds
	// only THIS copy operation, not DeterministicCopyWindow: the window is anchored on the presigned UPLOAD TTL
	// (thumbnailUploadTTL, the longest an object issued just before the anchor can still land) plus the provider tail,
	// NOT this 2m copy deadline — see DeterministicCopyWindow. A store that finishes an abandoned copy later than the
	// provider-tail assumption is the documented residual risk (see projectionProviderAmbiguityWindow).
	copyCtx, cancelCopy := context.WithTimeout(ctx, thumbnailCompletionDeadline)
	defer cancelCopy()
	return copyThumbnailObjectsToDeterministic(copyCtx, client, assetKey, objs, logger)
}

// gateThumbnailProjection is the CLAIM/SETTLE fence shared by projection and reassert. In a short transaction under the
// per-asset advisory lock it verifies the asset is not tombstoned (live-stream cleanup obligation) and not terminal
// (artifact, read FOR UPDATE so it serializes with a concurrent soft-delete/purge), then checks THIS attempt is still
// the ACTIVE pointer, 'published', and — unless allowProjected — not yet projected. It performs NO S3 I/O and holds no
// lock across a network call. Used as the pre-copy CLAIM (allowProjected=false → must be unprojected) and, by the
// reassert path, to decide whether the still-live winner should re-copy (allowProjected=true). Returns ok=false (no
// error) when the fence rejects it.
func gateThumbnailProjection(ctx context.Context, dbh *sql.DB, attemptID, assetKey string, allowProjected bool) (bool, error) {
	var eligible bool
	err := database.WithRetryablePostgresTx(ctx, dbh, nil, func(tx *sql.Tx) error {
		eligible = false
		if lErr := lockThumbnailAsset(ctx, tx, assetKey); lErr != nil {
			return lErr
		}
		if tombstoned, tErr := assetTombstonedTx(ctx, tx, assetKey); tErr != nil {
			return tErr
		} else if tombstoned {
			return errTxRollbackNoop
		}
		q := foghorndb.New(tx)
		artifactTerminal, tErr := q.LockThumbnailParentTerminal(ctx, assetKey)
		if tErr != nil && !errors.Is(tErr, sql.ErrNoRows) {
			return tErr
		}
		if tErr == nil && artifactTerminal {
			return errTxRollbackNoop
		}
		// Active-pointer check: only the CURRENT winner may write the shared deterministic key. When claiming for the
		// initial projection we additionally require it to be unprojected; the reassert re-copies an already-projected winner.
		var ok bool
		var aErr error
		if allowProjected {
			ok, aErr = q.ThumbnailProjectionEligible(ctx, attemptID)
		} else {
			ok, aErr = q.UnprojectedThumbnailEligible(ctx, attemptID)
		}
		if aErr != nil {
			return aErr
		}
		eligible = ok
		return nil
	})
	if errors.Is(err, errTxRollbackNoop) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return eligible, nil
}

// settleThumbnailProjection is step 3 of projection: after the copy landed, re-verify (under the per-asset lock) that
// this attempt is STILL the active, published, unprojected winner and not tombstoned/terminal, then stamp
// deterministic_projected_at, arm the one-shot reassert clock (deterministic_reassert_at = NOW()+window), and expose
// has_thumbnails + the AUTHORITATIVE thumbnail_serving_cluster_id (the winning assignment's destination cluster,
// so the catalog links the Chandler that holds the thumbnail). A superseded loser fails the
// CAS here (marked=false) so it never advertises stale bytes; its straggler overwrite is corrected by the current
// winner's reassert when it lands within the copy window (a later straggler is the accepted residual risk on
// projectionProviderAmbiguityWindow). Idempotent. servingCluster is write-once and rides the has_thumbnails catalog-revision bump so it
// projects to Commodore on the same snapshot (no trigger change needed). hasArtifact is false for an asset without an
// artifact row (a live stream), which has no has_thumbnails to expose.
func settleThumbnailProjection(ctx context.Context, dbh *sql.DB, attemptID, assetKey, tenantID, servingCluster string) (projected, hasArtifact bool, err error) {
	err = database.WithRetryablePostgresTx(ctx, dbh, nil, func(tx *sql.Tx) error {
		projected, hasArtifact = false, false
		if lErr := lockThumbnailAsset(ctx, tx, assetKey); lErr != nil {
			return lErr
		}
		if tombstoned, tErr := assetTombstonedTx(ctx, tx, assetKey); tErr != nil {
			return tErr
		} else if tombstoned {
			return errTxRollbackNoop
		}
		q := foghorndb.New(tx)
		artifactTerminal, tErr := q.LockThumbnailParentTerminal(ctx, assetKey)
		if tErr != nil && !errors.Is(tErr, sql.ErrNoRows) {
			return tErr
		}
		if tErr == nil && artifactTerminal {
			return errTxRollbackNoop
		}
		n, uErr := q.MarkThumbnailProjected(ctx, foghorndb.MarkThumbnailProjectedParams{
			AttemptID: attemptID, AssetKey: assetKey, ReassertSeconds: int64(DeterministicCopyWindow.Seconds()),
		})
		if uErr != nil {
			return uErr
		}
		marked := n == 1
		hasArtifact = tErr == nil
		if marked && hasArtifact {
			// Flip has_thumbnails AND stamp the authoritative serving cluster in ONE write. NULLIF('' ) keeps an empty destination from clobbering a set value; the WHERE fires on
			// the has_thumbnails flip (which bumps catalog_revision → re-projects, carrying the serving cluster) or when a
			// non-empty serving cluster first differs.
			if hErr := q.MarkArtifactHasThumbnails(ctx, foghorndb.MarkArtifactHasThumbnailsParams{
				ArtifactHash: assetKey, TenantID: tenantID, ServingCluster: servingCluster,
			}); hErr != nil {
				return hErr
			}
			// A federated pointer may own this cell's derivative bytes but never the
			// origin catalog row. Its local thumbnail mutation is therefore settled
			// as cache metadata instead of leaving an unprojectable revision gap.
			if _, settleErr := q.SettleFederatedArtifactCatalogRevision(ctx, foghorndb.SettleFederatedArtifactCatalogRevisionParams{
				ArtifactHash: assetKey, TenantID: tenantID,
			}); settleErr != nil {
				return settleErr
			}
		}
		projected = marked
		return nil
	})
	if errors.Is(err, errTxRollbackNoop) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return projected, hasArtifact, nil
}

// clearThumbnailReassert clears the one-shot reassert clock (deterministic_reassert_at = NULL) for an attempt whose
// reassert pass completed (re-copied, or skipped because superseded/gone). Idempotent.
func clearThumbnailReassert(ctx context.Context, dbh *sql.DB, attemptID string) error {
	if dbh == nil {
		return nil
	}
	return foghorndb.New(dbh).ClearThumbnailReassert(ctx, attemptID)
}

// sqlExecer is satisfied by both *sql.DB and *sql.Tx, so cleanup enqueue can run inside a transaction that
// ALSO performs the guarded terminal transition — the two must be atomic (see RecoverStuckThumbnailAttempts).
type sqlExecer = foghorndb.DBTX

// EnqueueThumbnailCleanup durably enqueues object keys for S3 deletion by the shared staging-cleanup worker.
// Idempotent, and RE-ARMS on conflict (ON CONFLICT DO UPDATE, see below); empty keys are skipped. Used for staged
// objects (garbage once promoted) and for the version objects of an abandoned/superseded attempt. MUST run in the
// SAME transaction as the guarded status change that authorizes the deletion — never before it — or a concurrent
// completion that activates the version leaves a live object queued for deletion.
func EnqueueThumbnailCleanup(ctx context.Context, ex sqlExecer, objectKeys []string) error {
	if ex == nil {
		return nil
	}
	// Attribute the staging garbage to THIS cell's store so the cleanup worker resolves a recorded owner, never a
	// guessed current store. FAIL CLOSED on an empty fingerprint: a cell minting these objects has a local store.
	backendID := localBackendFingerprint()
	if backendID == "" && len(objectKeys) > 0 {
		return fmt.Errorf("enqueue thumbnail cleanup: no local backend fingerprint to attribute staging garbage")
	}
	keys := namedObjectKeys(objectKeys)
	if len(keys) == 0 {
		return nil
	}
	// RE-ARM on conflict, do NOT no-op: a re-enqueue must invalidate any IN-FLIGHT cleanup of this key.
	// Otherwise this race leaks: a worker claims the row, deletes the (still-absent) object, a completion then
	// promotes the object AND re-enqueues it (which would collapse via DO NOTHING), and the worker's
	// token-fenced settlement removes the row — orphaning the just-promoted object. Clearing leased_until +
	// lease_token makes the in-flight worker's settlement (WHERE lease_token = its token) a no-op, and
	// next_attempt_at = NOW() re-schedules the row so a fresh claim re-deletes the now-present object.
	return foghorndb.New(ex).EnqueueThumbnailCleanup(ctx, foghorndb.EnqueueThumbnailCleanupParams{
		ObjectKeys: keys, BackendID: sql.NullString{String: backendID, Valid: backendID != ""},
	})
}

// namedObjectKeys drops the empty keys of objects that were never recorded.
func namedObjectKeys(objectKeys []string) []string {
	keys := make([]string, 0, len(objectKeys))
	for _, k := range objectKeys {
		if strings.TrimSpace(k) != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

// thumbnailCandidateCleanupGrace delays a PRE-promotion candidate's cleanup so the shared worker does not, in the
// common case, claim the queue row BEFORE the object exists (a Delete of the still-absent key is a NotFound no-op
// that would drop the row and orphan the object once promotion creates it). The grace exceeds a completion's bounded
// deadline, so a WINNER dequeues its live candidate well before the grace elapses; a losing/crashed holder leaves
// the row to fire after the grace, by which time the object exists and is reclaimed. NOTE: this is time-based, not a
// hard fence — an object-store copy that lands after a cancelled context could (rarely) materialize outside this
// window. Because the candidate key is per-token (private to one completion), that can only ever leak an orphan of
// an abandoned attempt, never corrupt the live winner's object; the asset-deletion prefix sweep is the final backstop.
const thumbnailCandidateCleanupGrace = 15 * time.Minute

// thumbnailCompletionDeadline bounds a completion's S3 verify/promote/settle work so a stuck op (callers pass
// context.Background()) is aborted and left for recovery rather than running unbounded. It MUST stay strictly less
// than thumbnailCandidateCleanupGrace so the winner's dequeue normally precedes the grace firing.
const thumbnailCompletionDeadline = 2 * time.Minute

// EnqueueThumbnailCleanupDeferred records a cleanup obligation that is NOT immediately due (next_attempt_at = NOW()
// + delay). Used for the pre-promotion candidate enqueue so the object is guaranteed to exist before the worker can
// act on the key. On conflict it pushes the due time no EARLIER (GREATEST) and clears any lease so an in-flight
// worker's settlement no-ops. Empty keys are skipped.
func EnqueueThumbnailCleanupDeferred(ctx context.Context, ex sqlExecer, objectKeys []string, delay time.Duration) error {
	if ex == nil {
		return nil
	}
	secs := int64(delay.Seconds())
	backendID := localBackendFingerprint()
	if backendID == "" && len(objectKeys) > 0 {
		return fmt.Errorf("enqueue deferred thumbnail cleanup: no local backend fingerprint to attribute staging garbage")
	}
	keys := namedObjectKeys(objectKeys)
	if len(keys) == 0 {
		return nil
	}
	return foghorndb.New(ex).EnqueueThumbnailCleanupDeferred(ctx, foghorndb.EnqueueThumbnailCleanupDeferredParams{
		ObjectKeys: keys, DelaySeconds: secs, BackendID: sql.NullString{String: backendID, Valid: backendID != ""},
	})
}

// DequeueThumbnailCleanup removes object keys from the staging-cleanup queue — used by the publish CAS to
// de-register the winner's candidate objects (enqueued before promotion) once they become the live version, so the
// cleanup worker never deletes a live object. MUST run in the SAME transaction as the guarded pointer flip that
// makes those objects live. A stale/losing completion's per-token candidate is a distinct key and is NOT removed.
func DequeueThumbnailCleanup(ctx context.Context, ex sqlExecer, objectKeys []string) error {
	if ex == nil {
		return nil
	}
	keys := namedObjectKeys(objectKeys)
	if len(keys) == 0 {
		return nil
	}
	return foghorndb.New(ex).DequeueThumbnailCleanup(ctx, keys)
}

// reconstructAttemptObjectKeys returns an attempt's staging and version object keys, DERIVED deterministically
// from (asset_key, version-segment, file_name) rather than the recorded version_key column — so an object promoted
// to S3 whose version_key was never recorded (a completion that died between promote and MarkVerified) is STILL
// reclaimable. The version segment is the completion's per-token candidate segment (publish_lease_token), falling
// back to a.version (attempt_id) for a never-leased row, and every promotion try's key under it
// (thumbnailCandidateKeys) — matching exactly what the completion promotes to. Read
// within the given tx so it shares the guarded transition's snapshot. Enqueueing a key for an object that was never
// actually promoted is harmless: the S3 delete is a NotFound no-op.
func reconstructAttemptObjectKeys(ctx context.Context, tx *sql.Tx, attemptID string) (staging, version []string, err error) {
	rows, qErr := foghorndb.New(tx).ReconstructThumbnailAttemptObjectKeys(ctx, attemptID)
	if qErr != nil {
		return nil, nil, qErr
	}
	for _, row := range rows {
		staging = append(staging, ThumbnailStagingKey(row.AssetKey, attemptID, row.FileName))
		if strings.TrimSpace(row.Version) != "" {
			version = append(version, thumbnailCandidateKeys(row.AssetKey, row.Version, row.FileName)...)
		}
	}
	return staging, version, nil
}

// ThumbnailDestination is one distinct (destination cluster, backend_id) an asset's thumbnails were published to,
// plus the write-time backend evidence for it: BackendLocal true means those bytes are on THIS cell's local S3 (a
// locally-backed alias), so cleanup deletes locally regardless of the cluster id. BackendID is the recorded
// physical store the bytes were written to; under the immutable-backend model cleanup deletes from that store when it
// is the cell's current one and fails closed on a mismatch, rather than resolving an arbitrary backend's adapter.
type ThumbnailDestination struct {
	Cluster      string
	BackendLocal bool
	BackendID    string
}

// ThumbnailDestinationClusters returns the DISTINCT (destination cluster, recorded backend_id) an asset's thumbnail
// attempts were published to, each with its recorded backend-local fact (bool_or over the group). Thumbnails live on
// their recorded destination_cluster; rows written before thumbnails followed the artifact's origin may name a
// different cluster than the parent artifact's own bytes — so cleanup must route S3 deletion by this + the recorded backend fact,
// never by the parent artifact's storage attribution or a bare cluster-id compare. Grouping by backend_id too means
// thumbnails that span a repoint (attempts on two physical stores) each get swept from the store they live on. Read
// BEFORE control rows go.
func ThumbnailDestinationClusters(ctx context.Context, dbh *sql.DB, tenantID, assetKey string) ([]ThumbnailDestination, error) {
	if dbh == nil || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(assetKey) == "" {
		return nil, nil
	}
	rows, err := foghorndb.New(dbh).ListThumbnailDestinations(ctx, foghorndb.ListThumbnailDestinationsParams{
		TenantID: tenantID, AssetKey: assetKey,
	})
	if err != nil {
		return nil, err
	}
	out := make([]ThumbnailDestination, len(rows))
	for i, row := range rows {
		out[i] = ThumbnailDestination{Cluster: row.DestinationCluster, BackendID: row.BackendID, BackendLocal: row.BackendLocal}
	}
	return out, nil
}

// DeleteThumbnailControlRows removes an asset's thumbnail control rows for one tenant — every publication attempt,
// with objects and the active pointer following their FK ON DELETE CASCADE relationships. Called when the
// parent artifact is hard-purged so a deleted asset never strands its thumbnail pointer/assignment rows (nothing
// else keys on the now-gone artifact_hash). The assignment delete and its cascades run in one transaction, so a
// racing publisher can never observe a half-deleted control state, and there is no window where the pointer is
// gone but the assignment remains (or vice versa). Idempotent (a re-run deletes zero rows). The S3 objects are
// freed separately by the caller via the artifact cleaner's thumbnail-prefix sweep.
func DeleteThumbnailControlRows(ctx context.Context, dbh *sql.DB, tenantID, assetKey string) error {
	if dbh == nil || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(assetKey) == "" {
		return nil
	}
	return database.WithRetryablePostgresTx(ctx, dbh, nil, func(tx *sql.Tx) error {
		return DeleteThumbnailControlRowsTx(ctx, tx, tenantID, assetKey)
	})
}

// DeleteThumbnailControlRowsTx does the control-row deletion in the CALLER's transaction, so it can be composed
// ATOMICALLY with other work (e.g. stream-cleanup's final-target reclaim + parent settlement, which must not leave a
// pending parent with zero targets if control-row cleanup or settlement fails). Same body as DeleteThumbnailControlRows
// minus begin/commit.
func DeleteThumbnailControlRowsTx(ctx context.Context, tx *sql.Tx, tenantID, assetKey string) error {
	if tx == nil || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(assetKey) == "" {
		return nil
	}
	// The asset fence is re-entrant within a transaction. Callers that compose
	// this helper with another service row must take the same fence before that
	// row (see stream cleanup); taking it here as well makes standalone and
	// future callers share the invariant by construction.
	if err := LockThumbnailAssetTx(ctx, tx, assetKey); err != nil {
		return err
	}
	// Lock the assignments while reconstructing every cleanup key. Publication
	// takes the same assignment lock before touching staging_cleanup_queue, so
	// deletion must preserve assignment -> queue order. Capturing the keys under
	// that lock also prevents a publisher from changing its token/version key
	// between reconstruction and deletion.
	keys, kErr := assetThumbnailObjectKeys(ctx, tx, tenantID, assetKey)
	if kErr != nil {
		return kErr
	}
	// Delete assignments first. Objects and the active pointer cascade from
	// those rows, preserving publication's assignment -> pointer lock order.
	// Explicitly deleting the pointer first would invert that order and can
	// deadlock with a publisher that already holds the assignment row.
	q := foghorndb.New(tx)
	// Cascades to foghorn.thumbnail_task_object and
	// foghorn.thumbnail_active_pointer.
	if err := q.DeleteThumbnailAssignments(ctx, foghorndb.DeleteThumbnailAssignmentsParams{TenantID: tenantID, AssetKey: assetKey}); err != nil {
		return err
	}
	// Enqueue only after the assignment/pointer/object cascade. Both deletion
	// and publication now acquire shared rows in assignment -> cleanup-queue
	// order, eliminating the queue/assignment deadlock cycle.
	return EnqueueThumbnailCleanup(ctx, tx, keys)
}

// assetThumbnailObjectKeys reconstructs the staging + candidate object keys for EVERY attempt of an asset while
// locking the assignment rows. Used immediately before the asset's control rows are deleted so a late-promoted
// object (whose row is about to vanish) is still swept. The candidate
// segment is the attempt's publish token (`COALESCE(publish_lease_token, version)`) — matching exactly what a
// completion promotes to (`v/{token}/…` and its later tries' `v/{token}.{n}/…`) — plus the recorded version_key column for a completion whose token was
// re-minted by a peer since (so a prior holder's candidate is still reclaimed). A key whose object was never
// promoted is a NotFound no-op. This is a backstop; the authoritative removal is the caller's `thumbnails/{hash}/`
// prefix delete.
func assetThumbnailObjectKeys(ctx context.Context, tx *sql.Tx, tenantID, assetKey string) ([]string, error) {
	rows, err := foghorndb.New(tx).ListAssetThumbnailObjectKeys(ctx, foghorndb.ListAssetThumbnailObjectKeysParams{
		TenantID: tenantID, AssetKey: assetKey,
	})
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, row := range rows {
		keys = append(keys, ThumbnailStagingKey(assetKey, row.AttemptID, row.FileName))
		if strings.TrimSpace(row.Version) != "" {
			keys = append(keys, thumbnailCandidateKeys(assetKey, row.Version, row.FileName)...)
		}
		if k := strings.TrimSpace(row.VersionKey); k != "" {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

// ThumbnailRecoveryError identifies the SQL recovery phase, and for a row error the attempt, without losing its
// cause.
type ThumbnailRecoveryError struct {
	Phase     string
	Operation string
	AttemptID string
	Elapsed   time.Duration
	Cause     error
}

func (e *ThumbnailRecoveryError) Error() string {
	if e.AttemptID != "" {
		return fmt.Sprintf("thumbnail recovery %s %s of attempt %s after %s: %v", e.Phase, e.Operation, e.AttemptID, e.Elapsed, e.Cause)
	}
	return fmt.Sprintf("thumbnail recovery %s %s after %s: %v", e.Phase, e.Operation, e.Elapsed, e.Cause)
}

// thumbnailRecoveryRowBackoff is the backoff step for a row the guarded recovery phases could not settle; the
// wait grows with each failure up to 30 steps.
const thumbnailRecoveryRowBackoff = 30 * time.Second

func (e *ThumbnailRecoveryError) Unwrap() error { return e.Cause }

// RecoverStuckThumbnailAttempts is the crash-recovery reconciler pass (DB-only). It (1) RE-DRIVES every attempt
// left in 'publishing' — the idempotent pointer CAS completes a crash between promote and commit — and (2)
// FAILS + SWEEPS every attempt still in an earlier non-terminal state (assigned/uploading/verifying) past its
// lease expiry: its staging + any promoted version objects are enqueued for deletion and the attempt is marked
// 'failed'. A failed attempt never activated, so enqueueing its version objects can never delete a live one. It
// then GCs superseded published versions and (4) deletes failed attempts past their settle window with their objects
// enqueued (RecoverStuckThumbnailAttemptsPass reports those as Discarded). Returns counts for observability (gced
// counts superseded versions reclaimed this pass). `limit` bounds each phase per pass;
// RecoverStuckThumbnailAttemptsPass also reports whether a phase selected a full batch.
//
// A row that fails is backed off (recovery_next_attempt_at), which every phase's selection skips, and the pass
// goes on with the next row and phase, so one row that always fails cannot stop the others. The returned error
// joins every row and selection error of the pass, each a *ThumbnailRecoveryError. A cancelled context ends the
// pass at once and backs nothing off.
func RecoverStuckThumbnailAttempts(ctx context.Context, dbh *sql.DB, now time.Time, limit int) (redriven, failed, gced int, err error) {
	pass, err := RecoverStuckThumbnailAttemptsPass(ctx, dbh, now, limit)
	return pass.Redriven, pass.Failed, pass.Collected, err
}

// ThumbnailRecoveryPass is the outcome of one guarded recovery pass. Backlog
// reports that a phase selected a full batch, so more rows were due than the
// pass could take. The counts are what this caller settled; rows another
// replica settled from the same selection are not counted here.
type ThumbnailRecoveryPass struct {
	Redriven, Failed, Collected int
	// Discarded counts failed attempts whose rows were deleted with their objects enqueued for cleanup.
	Discarded int
	Backlog   bool
}

// RecoverStuckThumbnailAttemptsPass is RecoverStuckThumbnailAttempts with the
// pass outcome, including whether rows were left due.
func RecoverStuckThumbnailAttemptsPass(ctx context.Context, dbh *sql.DB, now time.Time, limit int) (ThumbnailRecoveryPass, error) {
	var pass ThumbnailRecoveryPass
	if dbh == nil {
		return pass, nil
	}
	if limit <= 0 {
		limit = 100
	}
	redriven, failed, gced := 0, 0, 0
	result := func() ThumbnailRecoveryPass {
		pass.Redriven, pass.Failed, pass.Collected = redriven, failed, gced
		return pass
	}

	// EXPIRY is compared against DATABASE NOW() (not the caller's wall clock): the lease boundary must be owned by
	// the DB so a replica with a fast clock cannot fail an attempt the DB still considers live, and so a
	// selection-vs-settlement race cannot straddle the boundary. (The GC horizon in phase 3 stays caller-derived —
	// it is a coarse reader-safety delay, not a lease.)
	//
	// Phase 1: re-drive NON-EXPIRED 'publishing' attempts (idempotent CAS completes a crash between promote and
	// commit). Expired 'publishing' attempts are left for phase 2 to fail + sweep, so an expired attempt can
	// never be published by the reconciler.
	// Read the attempt id AND its PERSISTED publication token: a production 'publishing' row was fenced under a
	// token, so the re-drive MUST carry that same token (the no-token wrapper would match zero rows and silently
	// leave the attempt to expire+fail — a lost thumbnail). The objects were promoted to v/{token}/…, so re-driving
	// under the persisted token also serves the objects that actually exist.
	started := time.Now()
	var errs []error
	phaseError := func(phase, operation string, cause error) {
		errs = append(errs, &ThumbnailRecoveryError{Phase: phase, Operation: operation, Elapsed: time.Since(started), Cause: cause})
	}
	q := foghorndb.New(dbh)
	// rowFailed records a row error and backs the row off. It reports whether the pass must stop because its
	// context ended; such an error says nothing about the row.
	rowFailed := func(phase, attemptID string, cause error) bool {
		rowErr := &ThumbnailRecoveryError{Phase: phase, Operation: "settle", AttemptID: attemptID, Elapsed: time.Since(started), Cause: cause}
		if ctx.Err() != nil {
			errs = append(errs, rowErr)
			return true
		}
		if bErr := q.BackoffUnleasedThumbnailRecovery(ctx, foghorndb.BackoffUnleasedThumbnailRecoveryParams{
			BaseSeconds: int64(thumbnailRecoveryRowBackoff.Seconds()), ErrorMessage: cause.Error(), AttemptID: attemptID,
		}); bErr != nil {
			rowErr.Cause = errors.Join(cause, fmt.Errorf("back off: %w", bErr))
		}
		errs = append(errs, rowErr)
		return false
	}
	pubRows, qErr := q.ListPublishingThumbnailAttempts(ctx, int32(limit))
	if qErr != nil {
		phaseError("publishing", "select", qErr)
	}
	pass.Backlog = pass.Backlog || len(pubRows) == limit
	type publishingAttempt struct{ id, token string }
	var publishing []publishingAttempt
	for _, row := range pubRows {
		publishing = append(publishing, publishingAttempt{id: row.AttemptID, token: row.Token})
	}
	// The selection leaves out attempts whose completion still holds its publish lease, and the re-drive skips an
	// asset another transaction has fenced, so recovery never waits behind live publication. Only an attempt this
	// pass published counts, so the caller's drain stops when nothing it can settle is left.
	for _, pa := range publishing {
		activated, pErr := publishThumbnailAttemptToken(ctx, dbh, pa.id, pa.token, true)
		if pErr != nil {
			if rowFailed("publishing", pa.id, pErr) {
				return result(), errors.Join(errs...)
			}
			continue
		}
		if activated {
			redriven++
		}
	}

	// Phase 2: fail + sweep every non-terminal attempt past its lease — including 'publishing' (a completion
	// that crashed after entering publishing but before committing the CAS). expiry < NOW() (DB-owned boundary).
	// Oldest expiry first.
	stuck, qErr2 := q.ListExpiredThumbnailAttemptIDs(ctx, int32(limit))
	if qErr2 != nil {
		phaseError("expired", "select", qErr2)
	}
	pass.Backlog = pass.Backlog || len(stuck) == limit
	for _, id := range stuck {
		didFail, fErr := failAndSweepThumbnailAttempt(ctx, dbh, id)
		if fErr != nil {
			if rowFailed("expired", id, fErr) {
				return result(), errors.Join(errs...)
			}
			continue
		}
		if didFail {
			failed++
		}
	}

	// Phase 3: GC superseded published versions. A published attempt whose version is no longer the asset's active
	// pointer is a stale internal backing set (per-token version-key objects still occupy storage). Version keys are
	// no longer served directly — Chandler serves the DETERMINISTIC key (a copy of the active version) at /assets —
	// so this is pure internal storage reclamation. It is still deferred by a reader-safety horizon past supersession
	// (superseded_at) as conservative retention. The CURRENTLY active attempt is excluded (superseded_at IS NULL /
	// version = active); its version key is the source of the live deterministic copy.
	supersededHorizon := now.Add(-thumbnailReaderSafetyHorizon)
	// Oldest-superseded-first so a backlog drains fairly rather than re-scanning the same arbitrary head. A full
	// selection sets Backlog, and the caller re-runs the pass while it does: every replica selects the same oldest
	// rows, so each one settles only a share of a full batch.
	superseded, qErr3 := q.ListSupersededThumbnailAttemptIDs(ctx, foghorndb.ListSupersededThumbnailAttemptIDsParams{
		SupersededAt: sql.NullTime{Time: supersededHorizon, Valid: true}, Limit: int32(limit),
	})
	if qErr3 != nil {
		phaseError("superseded", "select", qErr3)
	}
	pass.Backlog = pass.Backlog || len(superseded) == limit
	for _, id := range superseded {
		collected, gcErr := gcSupersededThumbnailAttempt(ctx, dbh, id, supersededHorizon)
		if gcErr != nil {
			if rowFailed("superseded", id, gcErr) {
				return result(), errors.Join(errs...)
			}
			continue
		}
		if collected {
			gced++
		}
	}

	// Phase 4: discard failed attempts. Nothing reads a failed attempt again, so once its uploads and promotion copies
	// can no longer land (failedThumbnailAttemptSettle past its expiry) its row is deleted and its staging and
	// candidate objects are enqueued in the same transaction. Bounded by limit like the other phases, so a large
	// backlog drains over the drain passes of successive ticks.
	discarded, discardFull, stop := collectFailedThumbnailAttemptsPhase(ctx, dbh, q, limit, rowFailed, phaseError)
	pass.Discarded = discarded
	pass.Backlog = pass.Backlog || discardFull
	if stop {
		return result(), errors.Join(errs...)
	}

	// Re-driving published-but-UNPROJECTED attempts (a crash between the publish CAS and the deterministic copy, or an
	// S3 failure that outlasted the inline retry) is NOT done here: it does S3 work whose success is data-dependent
	// (the source object may still be absent, the copy may keep failing), so a plain oldest-N drain would re-select the
	// same poison rows every pass, count non-progress as progress, and starve newer projections. It runs in the LEASED
	// recovery phase instead (ClaimUnprojectedPublishedThumbnailAttempts + ReprojectPublishedThumbnailAttempt), which
	// backs off non-progressing rows and counts only real progress.
	return result(), errors.Join(errs...)
}

// thumbnailReaderSafetyHorizon is how long a superseded version key must remain before GC. The served object is the
// DETERMINISTIC key (a copy of the current winner), so a reader never depends on a superseded version key directly; the
// horizon is conservative retention covering an in-flight projection re-drive that still reads the recorded version key.
const thumbnailReaderSafetyHorizon = 5 * time.Minute

// StuckIncompleteThumbnailAttemptIDs returns non-expired attempts stuck in a PRE-publishing state whose last
// update is older than staleBefore — old enough that the node's completion is presumed LOST (a dropped
// ThumbnailUploaded, or a crash after the node uploaded but before the attempt reached 'publishing') rather than
// in-flight. The recovery reconciler re-drives each one through the idempotent completion so a one-shot VOD
// thumbnail is not orphaned. Excludes 'publishing' (recovery phase 1 re-drives those) and expired attempts
// (phase 2 fails + sweeps those).
func StuckIncompleteThumbnailAttemptIDs(ctx context.Context, dbh *sql.DB, now, staleBefore time.Time, limit int) ([]string, error) {
	if dbh == nil {
		return nil, nil
	}
	return foghorndb.New(dbh).ListStuckIncompleteThumbnailAttemptIDs(ctx, foghorndb.ListStuckIncompleteThumbnailAttemptIDsParams{
		Expiry: now, UpdatedAt: staleBefore, Limit: int32(limit),
	})
}

// failAndSweepThumbnailAttempt atomically fails an EXPIRED abandoned attempt and enqueues its objects for cleanup.
// The guarded terminal transition runs FIRST; the enqueue happens in the SAME transaction ONLY if we won it. A
// concurrent completion that published the attempt makes the guarded UPDATE match zero rows, so a now-live
// attempt's objects are never queued for deletion. The UPDATE re-checks `expiry <= NOW()` (DB-owned lease
// boundary) so a still-live attempt selected under a fast replica clock is NOT failed out from under a completion
// that is legitimately promoting it.
//
// The sweep is background recovery, so it does not wait for the asset fence: when a live completion or another
// replica holds it, the attempt is skipped (false, nil) and a later pass settles it.
func failAndSweepThumbnailAttempt(ctx context.Context, dbh *sql.DB, attemptID string) (bool, error) {
	var swept bool
	err := database.WithRetryablePostgresTx(ctx, dbh, nil, func(tx *sql.Tx) error {
		swept = false
		q := foghorndb.New(tx)
		if locked, lErr := tryLockThumbnailAttemptAsset(ctx, q, attemptID); lErr != nil {
			return lErr
		} else if !locked {
			return errTxRollbackNoop
		}
		n, uErr := q.FailExpiredThumbnailAttempt(ctx, attemptID)
		if uErr != nil {
			return uErr
		}
		if n != 1 {
			return errTxRollbackNoop // a concurrent completion moved it on; leave its objects untouched
		}
		// Reconstruct staging + candidate keys from the attempt's own segments (staging = attempt_id, candidate =
		// COALESCE(publish_lease_token, version)), so a promoted-but-unrecorded object — a completion that died between
		// S3 promote and MarkVerified — is swept even though version_key was never written to its row.
		staging, version, kErr := reconstructAttemptObjectKeys(ctx, tx, attemptID)
		if kErr != nil {
			return kErr
		}
		keys := append(staging, version...)
		if eErr := EnqueueThumbnailCleanup(ctx, tx, keys); eErr != nil {
			return eErr
		}
		swept = true
		return nil
	})
	if errors.Is(err, errTxRollbackNoop) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return swept, nil
}

// gcSupersededThumbnailAttempt atomically deletes a superseded published attempt and enqueues its version
// objects. The guarded DELETE (still superseded past the horizon) runs FIRST; the enqueue happens in the SAME
// transaction ONLY if the DELETE won — so a version that (impossibly) became active again is never queued.
// It reports whether it settled the attempt: a held asset fence skips it for a later pass, like a row that is no
// longer eligible.
func gcSupersededThumbnailAttempt(ctx context.Context, dbh *sql.DB, attemptID string, supersededHorizon time.Time) (bool, error) {
	var collected bool
	err := database.WithRetryablePostgresTx(ctx, dbh, nil, func(tx *sql.Tx) error {
		collected = false
		q := foghorndb.New(tx)
		if locked, lErr := tryLockThumbnailAttemptAsset(ctx, q, attemptID); lErr != nil {
			return lErr
		} else if !locked {
			return errTxRollbackNoop
		}
		keys, kErr := foghorndb.New(tx).ListThumbnailVersionKeys(ctx, attemptID)
		if kErr != nil {
			return kErr
		}
		n, dErr := q.DeleteSupersededThumbnailAttempt(ctx, foghorndb.DeleteSupersededThumbnailAttemptParams{
			AttemptID: attemptID, SupersededAt: sql.NullTime{Time: supersededHorizon, Valid: true},
		})
		if dErr != nil {
			return dErr
		}
		if n != 1 {
			return errTxRollbackNoop // no longer eligible (re-activated / already gone); enqueue nothing
		}
		if eErr := EnqueueThumbnailCleanup(ctx, tx, keys); eErr != nil {
			return eErr
		}
		collected = true
		return nil
	})
	if errors.Is(err, errTxRollbackNoop) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return collected, nil
}

func tryLockThumbnailAttemptAsset(ctx context.Context, q *foghorndb.Queries, attemptID string) (bool, error) {
	return q.TryLockThumbnailAttemptAsset(ctx, foghorndb.TryLockThumbnailAttemptAssetParams{
		LockNamespace: artifacts.ThumbnailAssetLockNamespace,
		AttemptID:     attemptID,
	})
}
