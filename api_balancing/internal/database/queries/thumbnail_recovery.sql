-- name: ClaimStuckIncompleteThumbnailAttempts :many
UPDATE foghorn.thumbnail_task_assignment q
SET recovery_leased_until = NOW() + (sqlc.arg(lease_seconds)::bigint * INTERVAL '1 second'),
    recovery_lease_token = gen_random_uuid()::text
WHERE q.attempt_id IN (
    SELECT a.attempt_id FROM foghorn.thumbnail_task_assignment a
    WHERE a.status IN ('assigned', 'uploading', 'verifying')
      AND a.expiry > NOW() AND a.updated_at < sqlc.arg(stale_before)
      AND (a.recovery_leased_until IS NULL OR a.recovery_leased_until <= NOW())
      AND (a.recovery_next_attempt_at IS NULL OR a.recovery_next_attempt_at <= NOW())
    ORDER BY COALESCE(a.recovery_next_attempt_at, a.updated_at) ASC
    LIMIT sqlc.arg(row_limit)
    FOR UPDATE SKIP LOCKED
)
RETURNING q.attempt_id, q.recovery_attempts, q.recovery_lease_token;

-- name: ClaimUnprojectedPublishedThumbnailAttempts :many
UPDATE foghorn.thumbnail_task_assignment q
SET recovery_leased_until = NOW() + (sqlc.arg(lease_seconds)::bigint * INTERVAL '1 second'),
    recovery_lease_token = gen_random_uuid()::text
WHERE q.attempt_id IN (
    -- The due batch is cut first, from attempts that nothing has displaced, and
    -- its pointers are read in one index lookup. Joining before the cut reads
    -- the pointer of every asset on each pass.
    SELECT p.active_version FROM foghorn.thumbnail_active_pointer p
    WHERE p.active_version = ANY (ARRAY(
        SELECT a.attempt_id FROM foghorn.thumbnail_task_assignment a
        WHERE a.status = 'published' AND a.deterministic_projected_at IS NULL AND a.superseded_at IS NULL
          AND a.updated_at < sqlc.arg(stale_before)
          AND (a.recovery_leased_until IS NULL OR a.recovery_leased_until <= NOW())
          AND (a.recovery_next_attempt_at IS NULL OR a.recovery_next_attempt_at <= NOW())
        ORDER BY COALESCE(a.recovery_next_attempt_at, a.updated_at) ASC
        LIMIT sqlc.arg(row_limit)
        FOR UPDATE SKIP LOCKED
    ))
)
RETURNING q.attempt_id, q.recovery_attempts, q.recovery_lease_token;

-- name: ClaimDueReassertThumbnailAttempts :many
UPDATE foghorn.thumbnail_task_assignment q
SET recovery_leased_until = NOW() + (sqlc.arg(lease_seconds)::bigint * INTERVAL '1 second'),
    recovery_lease_token = gen_random_uuid()::text
WHERE q.attempt_id IN (
    SELECT a.attempt_id FROM foghorn.thumbnail_task_assignment a
    WHERE a.deterministic_reassert_at IS NOT NULL AND a.deterministic_reassert_at <= NOW()
      AND (a.recovery_leased_until IS NULL OR a.recovery_leased_until <= NOW())
      AND (a.recovery_next_attempt_at IS NULL OR a.recovery_next_attempt_at <= NOW())
    ORDER BY COALESCE(a.recovery_next_attempt_at, a.deterministic_reassert_at) ASC
    LIMIT sqlc.arg(row_limit)
    FOR UPDATE SKIP LOCKED
)
RETURNING q.attempt_id, q.recovery_attempts, q.recovery_lease_token;

-- name: UnprojectedThumbnailRecoveryBacklog :one
SELECT COUNT(*)::integer FROM foghorn.thumbnail_task_assignment a
WHERE a.status = 'published' AND a.deterministic_projected_at IS NULL
  AND a.updated_at < $1
  AND (a.recovery_leased_until IS NULL OR a.recovery_leased_until <= NOW())
  AND (a.recovery_next_attempt_at IS NULL OR a.recovery_next_attempt_at <= NOW())
  -- An attempt that nothing has displaced is the one its asset points at, so
  -- the count needs no pointer read.
  AND a.superseded_at IS NULL;

-- name: SettleThumbnailRecoveryDone :exec
UPDATE foghorn.thumbnail_task_assignment
SET recovery_leased_until = NULL, recovery_lease_token = NULL,
    recovery_attempts = 0, recovery_next_attempt_at = NULL, recovery_last_error = NULL
WHERE attempt_id = $1 AND recovery_lease_token = $2;

-- name: BackoffThumbnailRecovery :exec
UPDATE foghorn.thumbnail_task_assignment
SET recovery_attempts = recovery_attempts + 1,
    recovery_next_attempt_at = NOW() + (sqlc.arg(backoff_seconds)::bigint * INTERVAL '1 second'),
    recovery_leased_until = NULL, recovery_lease_token = NULL,
    recovery_last_error = sqlc.arg(error_message)::text
WHERE attempt_id = sqlc.arg(attempt_id) AND recovery_lease_token = sqlc.arg(lease_token);

-- name: BackoffUnleasedThumbnailRecovery :exec
-- The guarded recovery phases take no lease; a row that failed there waits
-- base * min(attempts, 30) before those phases select it again.
UPDATE foghorn.thumbnail_task_assignment
SET recovery_attempts = recovery_attempts + 1,
    recovery_next_attempt_at = NOW() + (LEAST(recovery_attempts + 1, 30) * sqlc.arg(base_seconds)::bigint * INTERVAL '1 second'),
    recovery_last_error = sqlc.arg(error_message)::text
WHERE attempt_id = sqlc.arg(attempt_id);

-- name: ThumbnailRecoveryBacklog :one
SELECT COUNT(*)::integer FROM foghorn.thumbnail_task_assignment
WHERE status IN ('assigned', 'uploading', 'verifying')
  AND expiry > NOW() AND updated_at < $1
  AND (recovery_leased_until IS NULL OR recovery_leased_until <= NOW())
  AND (recovery_next_attempt_at IS NULL OR recovery_next_attempt_at <= NOW());

-- name: RenewThumbnailRecoveryLease :execrows
-- Extends the recovery lease of an attempt the token still owns while its re-drive runs.
UPDATE foghorn.thumbnail_task_assignment
SET recovery_leased_until = NOW() + (sqlc.arg(lease_seconds)::bigint * INTERVAL '1 second')
WHERE attempt_id = sqlc.arg(attempt_id) AND recovery_lease_token = sqlc.arg(lease_token);

-- name: ListCollectableFailedThumbnailAttempts :many
-- Failed attempts recorded on this cell's store whose uploads and promotion copies can no longer land, oldest expiry
-- first, from the (status, expiry) index.
SELECT a.attempt_id, a.asset_key FROM foghorn.thumbnail_task_assignment a
WHERE a.status = 'failed'
  AND a.expiry < NOW() - (sqlc.arg(settle_seconds)::bigint * INTERVAL '1 second')
  AND a.backend_id = sqlc.arg(backend_id)::text
  AND (a.recovery_next_attempt_at IS NULL OR a.recovery_next_attempt_at <= NOW())
ORDER BY a.expiry ASC
LIMIT sqlc.arg(row_limit);

-- name: TryLockThumbnailAsset :one
-- The asset fence of LockThumbnailAsset, taken without waiting.
SELECT pg_try_advisory_xact_lock(sqlc.arg(lock_namespace)::integer, hashtext(sqlc.arg(asset_key)::text))::boolean AS locked;

-- name: ListHeldThumbnailObjectKeys :many
-- The object keys an asset's attempts that are not failed still own: every file's recorded version key and the
-- candidate segment its keys derive from, beside the active pointer's token.
SELECT a.attempt_id, COALESCE(NULLIF(a.publish_lease_token, ''), a.version)::text AS version,
       COALESCE(o.version_key, '')::text AS version_key, o.file_name
FROM foghorn.thumbnail_task_assignment a JOIN foghorn.thumbnail_task_object o ON o.attempt_id = a.attempt_id
WHERE a.asset_key = sqlc.arg(asset_key) AND a.status <> 'failed';

-- name: GetThumbnailActivePointer :one
SELECT active_version, COALESCE(active_token, '')::text AS active_token
FROM foghorn.thumbnail_active_pointer WHERE asset_key = sqlc.arg(asset_key);

-- name: DeleteCollectableFailedThumbnailAttempt :execrows
-- Its objects and nothing else cascade; an attempt the active pointer names is never deleted.
DELETE FROM foghorn.thumbnail_task_assignment a
WHERE a.attempt_id = sqlc.arg(attempt_id) AND a.asset_key = sqlc.arg(asset_key) AND a.status = 'failed'
  AND a.expiry < NOW() - (sqlc.arg(settle_seconds)::bigint * INTERVAL '1 second')
  AND a.backend_id = sqlc.arg(backend_id)::text
  AND NOT EXISTS (SELECT 1 FROM foghorn.thumbnail_active_pointer p WHERE p.active_version = a.attempt_id);
