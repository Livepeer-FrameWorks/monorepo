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
    -- A displaced attempt never copies to the served key again, so its clock is not read.
    SELECT a.attempt_id FROM foghorn.thumbnail_task_assignment a
    WHERE a.deterministic_reassert_at IS NOT NULL AND a.deterministic_reassert_at <= NOW() AND a.superseded_at IS NULL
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
-- The rows CollectFailedThumbnailAttempts takes first, for naming the attempt whose collection fails.
SELECT a.attempt_id FROM foghorn.thumbnail_task_assignment a
WHERE a.status = 'failed'
  AND a.expiry < NOW() - (sqlc.arg(settle_seconds)::bigint * INTERVAL '1 second')
  AND a.backend_id = sqlc.arg(backend_id)::text
  AND (a.recovery_next_attempt_at IS NULL OR a.recovery_next_attempt_at <= NOW())
  AND a.attempt_id IS DISTINCT FROM (SELECT p.active_version FROM foghorn.thumbnail_active_pointer p WHERE p.asset_key = a.asset_key)
ORDER BY a.expiry ASC
LIMIT sqlc.arg(row_limit)
FOR UPDATE OF a SKIP LOCKED;

-- name: FailExpiredThumbnailAttempts :one
-- Fails up to row_limit unfinished attempts past their expiry, oldest first, and enqueues their staged and candidate
-- objects. The row lock decides against a completion: one that locked the attempt first is skipped here, and one that
-- comes after finds it failed. SKIP LOCKED also gives concurrent replicas disjoint rows.
WITH due AS MATERIALIZED (
    SELECT a.attempt_id FROM foghorn.thumbnail_task_assignment a
    WHERE a.status IN ('assigned', 'uploading', 'verifying', 'publishing') AND a.expiry < NOW()
      AND (a.publish_leased_until IS NULL OR a.publish_leased_until <= NOW())
      AND (a.recovery_next_attempt_at IS NULL OR a.recovery_next_attempt_at <= NOW())
    ORDER BY a.expiry ASC
    LIMIT sqlc.arg(row_limit)
    FOR UPDATE OF a SKIP LOCKED
), settled AS (
    UPDATE foghorn.thumbnail_task_assignment a SET status = 'failed', updated_at = NOW()
    FROM due WHERE a.attempt_id = due.attempt_id
    RETURNING a.attempt_id, a.asset_key, COALESCE(NULLIF(a.publish_lease_token, ''), a.version) AS token
), queued AS (
    INSERT INTO foghorn.staging_cleanup_queue(object_key, backend_id)
    SELECT k.object_key, sqlc.arg(backend_id)::text FROM (
        SELECT o.staging_key AS object_key
        FROM settled s JOIN foghorn.thumbnail_task_object o ON o.attempt_id = s.attempt_id
        UNION
        SELECT 'thumbnails/' || s.asset_key || '/v/' || s.token || t.suffix || '/' || o.file_name
        FROM settled s JOIN foghorn.thumbnail_task_object o ON o.attempt_id = s.attempt_id
        CROSS JOIN unnest(sqlc.arg(candidate_suffixes)::text[]) AS t(suffix)
        WHERE s.token <> ''
    ) k
    ORDER BY 1
    ON CONFLICT(object_key) DO UPDATE
    SET next_attempt_at = NOW(), leased_until = NULL, lease_token = NULL, backend_id = COALESCE(foghorn.staging_cleanup_queue.backend_id, EXCLUDED.backend_id)
)
SELECT COUNT(*)::integer FROM settled;

-- name: CollectSupersededThumbnailAttempts :one
-- Deletes up to row_limit published attempts displaced before the horizon, oldest first, and enqueues their version
-- objects. Displacement is final, because only a 'publishing' attempt can take the pointer, so no asset fence is
-- needed; the attempt a pointer names is left out all the same, since deleting it would cascade to the pointer.
WITH due AS MATERIALIZED (
    SELECT a.attempt_id FROM foghorn.thumbnail_task_assignment a
    WHERE a.status = 'published' AND a.superseded_at IS NOT NULL AND a.superseded_at < sqlc.arg(superseded_before)::timestamptz
      AND (a.recovery_next_attempt_at IS NULL OR a.recovery_next_attempt_at <= NOW())
      AND a.attempt_id IS DISTINCT FROM (SELECT p.active_version FROM foghorn.thumbnail_active_pointer p WHERE p.asset_key = a.asset_key)
    ORDER BY a.superseded_at ASC
    LIMIT sqlc.arg(row_limit)
    FOR UPDATE OF a SKIP LOCKED
), removed AS (
    DELETE FROM foghorn.thumbnail_task_assignment a USING due WHERE a.attempt_id = due.attempt_id
    RETURNING a.attempt_id, COALESCE(NULLIF(a.backend_id, ''), sqlc.arg(backend_id)::text) AS backend_id
), queued AS (
    -- The statement's snapshot still holds the object rows the delete cascades to.
    INSERT INTO foghorn.staging_cleanup_queue(object_key, backend_id)
    SELECT o.version_key, MIN(r.backend_id)
    FROM removed r JOIN foghorn.thumbnail_task_object o ON o.attempt_id = r.attempt_id
    WHERE o.version_key <> ''
    GROUP BY o.version_key
    ORDER BY 1
    ON CONFLICT(object_key) DO UPDATE
    SET next_attempt_at = NOW(), leased_until = NULL, lease_token = NULL, backend_id = COALESCE(foghorn.staging_cleanup_queue.backend_id, EXCLUDED.backend_id)
)
SELECT COUNT(*)::integer FROM removed;

-- name: CollectFailedThumbnailAttempts :one
-- Deletes up to row_limit failed attempts recorded on this cell's store whose uploads and promotion copies can no
-- longer land, oldest expiry first, and enqueues their staged and candidate objects. A version segment is the token of
-- the completion that wrote it, so a segment that the pointer or an attempt that is not failed carries is left out: one
-- lookup per deleted attempt and recorded key, whatever else the asset holds.
WITH due AS MATERIALIZED (
    SELECT a.attempt_id FROM foghorn.thumbnail_task_assignment a
    WHERE a.status = 'failed'
      AND a.expiry < NOW() - (sqlc.arg(settle_seconds)::bigint * INTERVAL '1 second')
      AND a.backend_id = sqlc.arg(backend_id)::text
      AND (a.recovery_next_attempt_at IS NULL OR a.recovery_next_attempt_at <= NOW())
      AND a.attempt_id IS DISTINCT FROM (SELECT p.active_version FROM foghorn.thumbnail_active_pointer p WHERE p.asset_key = a.asset_key)
    ORDER BY a.expiry ASC
    LIMIT sqlc.arg(row_limit)
    FOR UPDATE OF a SKIP LOCKED
), removed AS (
    DELETE FROM foghorn.thumbnail_task_assignment a USING due WHERE a.attempt_id = due.attempt_id
    RETURNING a.attempt_id, a.asset_key, COALESCE(NULLIF(a.publish_lease_token, ''), a.version) AS token
), objects AS MATERIALIZED (
    SELECT r.asset_key, r.token, o.file_name, o.staging_key, o.version_key
    FROM removed r JOIN foghorn.thumbnail_task_object o ON o.attempt_id = r.attempt_id
), candidates AS MATERIALIZED (
    SELECT b.asset_key, b.token, 'thumbnails/' || b.asset_key || '/v/' || b.token || t.suffix || '/' || b.file_name AS object_key
    FROM objects b CROSS JOIN unnest(sqlc.arg(candidate_suffixes)::text[]) AS t(suffix)
    WHERE b.token <> ''
    UNION
    SELECT b.asset_key, regexp_replace(split_part(b.version_key, '/', 4), '\.[0-9]+$', ''), b.version_key
    FROM objects b
    WHERE starts_with(b.version_key, 'thumbnails/' || b.asset_key || '/v/')
), segments AS MATERIALIZED (
    SELECT c.asset_key, c.token FROM candidates c GROUP BY c.asset_key, c.token
), unheld AS MATERIALIZED (
    -- Scalar lookups keep this one index probe per segment.
    SELECT s.asset_key, s.token FROM segments s
    WHERE (SELECT p.active_token FROM foghorn.thumbnail_active_pointer p WHERE p.asset_key = s.asset_key) IS DISTINCT FROM s.token
      AND (SELECT h.attempt_id FROM foghorn.thumbnail_task_assignment h
           WHERE h.publish_lease_token = s.token AND h.status <> 'failed' LIMIT 1) IS NULL
), queued AS (
    INSERT INTO foghorn.staging_cleanup_queue(object_key, backend_id)
    SELECT k.object_key, sqlc.arg(backend_id)::text FROM (
        SELECT b.staging_key AS object_key FROM objects b
        UNION
        SELECT c.object_key FROM candidates c JOIN unheld u ON u.asset_key = c.asset_key AND u.token = c.token
    ) k
    ORDER BY 1
    ON CONFLICT(object_key) DO UPDATE
    SET next_attempt_at = NOW(), leased_until = NULL, lease_token = NULL, backend_id = COALESCE(foghorn.staging_cleanup_queue.backend_id, EXCLUDED.backend_id)
)
SELECT COUNT(*)::integer FROM removed;
