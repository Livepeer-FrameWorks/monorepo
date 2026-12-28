-- name: LockThumbnailParentTerminal :one
SELECT status IN ('deleted', 'failed', 'expired', 'aborted') FROM foghorn.artifacts WHERE artifact_hash = $1 FOR UPDATE;
-- name: InsertThumbnailAssignment :exec
-- The attempt and one object row per array position; the arrays have equal length.
WITH claim AS (
    INSERT INTO foghorn.thumbnail_claim_counter (asset_key, value)
    VALUES (sqlc.arg(asset_key), 4503599627370497)
    ON CONFLICT (asset_key) DO UPDATE
    SET value = foghorn.thumbnail_claim_counter.value + 1
    RETURNING value
), assignment AS (
    INSERT INTO foghorn.thumbnail_task_assignment(
        attempt_id, tenant_id, asset_key, node_id, destination_cluster,
        status, version, expiry, durable_backend_local, backend_id, claim_seq
    )
    SELECT sqlc.arg(attempt_id), sqlc.arg(tenant_id), sqlc.arg(asset_key), sqlc.arg(node_id),
           sqlc.arg(destination_cluster), 'assigned', sqlc.arg(attempt_id), sqlc.arg(expiry),
           true, sqlc.narg(backend_id), value
    FROM claim
    RETURNING attempt_id
)
INSERT INTO foghorn.thumbnail_task_object(attempt_id, file_name, staging_key)
SELECT a.attempt_id, u.file_name, u.staging_key
FROM assignment a
CROSS JOIN (SELECT unnest(sqlc.arg(file_names)::text[]) AS file_name,
                   unnest(sqlc.arg(staging_keys)::text[]) AS staging_key) AS u;
-- name: GetThumbnailAssignment :one
SELECT attempt_id, tenant_id, asset_key, node_id, destination_cluster, status, version, expiry FROM foghorn.thumbnail_task_assignment WHERE attempt_id = $1;
-- name: ListThumbnailObjects :many
SELECT file_name, staging_key, version_key, etag, size_bytes, verified FROM foghorn.thumbnail_task_object WHERE attempt_id = $1 ORDER BY file_name;
-- name: VerifyThumbnailObjects :execrows
-- One object per array position; the arrays have equal length.
UPDATE foghorn.thumbnail_task_object o SET version_key = u.version_key, etag = u.etag, size_bytes = u.size_bytes, verified = true
FROM (SELECT unnest(sqlc.arg(file_names)::text[]) AS file_name,
             unnest(sqlc.arg(version_keys)::text[]) AS version_key,
             unnest(sqlc.arg(etags)::text[]) AS etag,
             unnest(sqlc.arg(sizes)::bigint[]) AS size_bytes) AS u
WHERE o.attempt_id = sqlc.arg(attempt_id) AND o.file_name = u.file_name AND EXISTS (SELECT 1 FROM foghorn.thumbnail_task_assignment a WHERE a.attempt_id = o.attempt_id
AND a.status IN ('assigned', 'uploading', 'verifying', 'publishing') AND a.expiry>NOW() AND a.publish_lease_token = sqlc.arg(publish_lease_token));
-- name: ThumbnailParentTombstoned :one
SELECT COALESCE((SELECT status IN ('deleted', 'failed', 'expired', 'aborted') FROM foghorn.artifacts WHERE artifact_hash = $1), false)
OR EXISTS (SELECT 1 FROM foghorn.stream_cleanup_obligation WHERE asset_key = $1);
-- name: FailThumbnailAttempt :exec
UPDATE foghorn.thumbnail_task_assignment SET status = 'failed', updated_at = NOW() WHERE attempt_id = $1 AND status NOT IN ('published', 'failed');
-- name: AcquireThumbnailPublishLease :one
UPDATE foghorn.thumbnail_task_assignment SET publish_leased_until = NOW()+(sqlc.arg(lease_seconds)::bigint*INTERVAL '1 second'), publish_lease_token = gen_random_uuid()::text
WHERE attempt_id = sqlc.arg(attempt_id) AND status IN ('assigned', 'uploading', 'verifying', 'publishing') AND expiry>NOW()
AND (publish_leased_until IS NULL OR publish_leased_until<=NOW()) RETURNING publish_lease_token;
-- name: EnterThumbnailPublishing :execrows
UPDATE foghorn.thumbnail_task_assignment SET status = 'publishing', updated_at = NOW()
WHERE attempt_id = $1 AND status IN ('assigned', 'uploading', 'verifying') AND expiry>NOW() AND publish_lease_token = $2;
-- name: SettlePublishingThumbnailFailed :exec
UPDATE foghorn.thumbnail_task_assignment SET status = 'failed', updated_at = NOW() WHERE attempt_id = $1 AND status = 'publishing';
-- name: LockThumbnailAttemptAsset :exec
SELECT pg_advisory_xact_lock(
    sqlc.arg(lock_namespace)::integer,
    hashtext((SELECT asset_key FROM foghorn.thumbnail_task_assignment WHERE attempt_id = sqlc.arg(attempt_id)))
);
-- name: TryLockThumbnailAttemptAsset :one
-- Background recovery takes the asset fence without waiting: a held fence means a live completion or another
-- replica's pass owns the asset, and the row is picked up on a later pass. A missing attempt locks nothing.
SELECT COALESCE(pg_try_advisory_xact_lock(
    sqlc.arg(lock_namespace)::integer,
    hashtext((SELECT asset_key FROM foghorn.thumbnail_task_assignment WHERE attempt_id = sqlc.arg(attempt_id)))
), true)::boolean AS locked;
-- name: LockPublishableThumbnailAttempt :one
SELECT a.asset_key, a.tenant_id FROM foghorn.thumbnail_task_assignment a
WHERE a.attempt_id = $1 AND a.status = 'publishing' AND a.expiry>NOW() AND a.publish_lease_token = $2
AND NOT EXISTS (SELECT 1 FROM foghorn.thumbnail_task_object o WHERE o.attempt_id = a.attempt_id AND o.verified = false)
FOR UPDATE OF a;
-- name: GetThumbnailActiveVersion :one
SELECT active_version FROM foghorn.thumbnail_active_pointer WHERE asset_key = $1;
-- name: ActivateThumbnailPointer :execrows
INSERT INTO foghorn.thumbnail_active_pointer(asset_key, tenant_id, active_version, active_token, updated_at) VALUES($2, $3, $1, $4, NOW())
ON CONFLICT(asset_key) DO UPDATE SET active_version = EXCLUDED.active_version, active_token = EXCLUDED.active_token, tenant_id = EXCLUDED.tenant_id, updated_at = NOW()
WHERE foghorn.thumbnail_active_pointer.tenant_id = EXCLUDED.tenant_id
AND (
    foghorn.thumbnail_active_pointer.active_version = EXCLUDED.active_version
    OR (SELECT claim_seq FROM foghorn.thumbnail_task_assignment WHERE attempt_id = EXCLUDED.active_version)
       > (SELECT claim_seq FROM foghorn.thumbnail_task_assignment WHERE attempt_id = foghorn.thumbnail_active_pointer.active_version)
);
-- name: MarkThumbnailSuperseded :exec
-- The served key's convergence belongs to the version that took over, so the displaced one's reassert clock goes.
UPDATE foghorn.thumbnail_task_assignment SET superseded_at = NOW(), deterministic_reassert_at = NULL WHERE attempt_id = $1;
-- name: MarkThumbnailPublished :execrows
UPDATE foghorn.thumbnail_task_assignment SET status = 'published', updated_at = NOW() WHERE attempt_id = $1 AND status = 'publishing';
-- name: ThumbnailProjectionEligible :one
SELECT EXISTS (SELECT 1 FROM foghorn.thumbnail_task_assignment a JOIN foghorn.thumbnail_active_pointer p ON p.asset_key = a.asset_key AND p.active_version = a.attempt_id
WHERE a.attempt_id = $1 AND a.status = 'published');
-- name: UnprojectedThumbnailEligible :one
SELECT EXISTS (SELECT 1 FROM foghorn.thumbnail_task_assignment a JOIN foghorn.thumbnail_active_pointer p ON p.asset_key = a.asset_key AND p.active_version = a.attempt_id
WHERE a.attempt_id = $1 AND a.status = 'published' AND a.deterministic_projected_at IS NULL);
-- name: MarkThumbnailProjected :execrows
UPDATE foghorn.thumbnail_task_assignment a SET deterministic_projected_at = NOW(), deterministic_reassert_at = NOW()+(sqlc.arg(reassert_seconds)::bigint*INTERVAL '1 second')
WHERE a.attempt_id = sqlc.arg(attempt_id) AND a.status = 'published' AND a.deterministic_projected_at IS NULL
AND EXISTS (SELECT 1 FROM foghorn.thumbnail_active_pointer p WHERE p.asset_key = sqlc.arg(asset_key) AND p.active_version = sqlc.arg(attempt_id));
-- name: MarkArtifactHasThumbnails :exec
UPDATE foghorn.artifacts SET has_thumbnails = true, thumbnail_serving_cluster_id = COALESCE(NULLIF(sqlc.arg(serving_cluster)::text, ''), thumbnail_serving_cluster_id), updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash) AND tenant_id::text = sqlc.arg(tenant_id) AND (has_thumbnails IS DISTINCT FROM true OR (sqlc.arg(serving_cluster)::text<>'' AND thumbnail_serving_cluster_id IS DISTINCT FROM sqlc.arg(serving_cluster)::text));
-- name: ClearThumbnailReassert :exec
UPDATE foghorn.thumbnail_task_assignment SET deterministic_reassert_at = NULL WHERE attempt_id = $1;
-- name: EnqueueThumbnailCleanup :exec
INSERT INTO foghorn.staging_cleanup_queue(object_key, backend_id)
SELECT DISTINCT k.object_key, sqlc.narg(backend_id)::text FROM (SELECT unnest(sqlc.arg(object_keys)::text[]) AS object_key) AS k
ORDER BY 1
ON CONFLICT(object_key) DO UPDATE
SET next_attempt_at = NOW(), leased_until = NULL, lease_token = NULL, backend_id = COALESCE(foghorn.staging_cleanup_queue.backend_id, EXCLUDED.backend_id);
-- name: EnqueueThumbnailCleanupDeferred :exec
INSERT INTO foghorn.staging_cleanup_queue(object_key, next_attempt_at, backend_id)
SELECT DISTINCT k.object_key, NOW()+(sqlc.arg(delay_seconds)::bigint*INTERVAL '1 second'), sqlc.narg(backend_id)::text
FROM (SELECT unnest(sqlc.arg(object_keys)::text[]) AS object_key) AS k
ORDER BY 1
ON CONFLICT(object_key) DO UPDATE SET next_attempt_at = GREATEST(foghorn.staging_cleanup_queue.next_attempt_at, EXCLUDED.next_attempt_at), leased_until = NULL, lease_token = NULL, backend_id = COALESCE(foghorn.staging_cleanup_queue.backend_id, EXCLUDED.backend_id);
-- name: DequeueThumbnailCleanup :exec
DELETE FROM foghorn.staging_cleanup_queue WHERE object_key = ANY(sqlc.arg(object_keys)::text[]);
-- name: ReconstructThumbnailAttemptObjectKeys :many
SELECT a.asset_key, COALESCE(NULLIF(a.publish_lease_token, ''), a.version) AS version, o.file_name FROM foghorn.thumbnail_task_object o
JOIN foghorn.thumbnail_task_assignment a ON a.attempt_id = o.attempt_id WHERE o.attempt_id = $1;
-- name: ListThumbnailDestinations :many
SELECT destination_cluster, COALESCE(backend_id, '') AS backend_id, bool_or(durable_backend_local) AS backend_local
FROM foghorn.thumbnail_task_assignment WHERE tenant_id = $1 AND asset_key = $2 GROUP BY destination_cluster, backend_id;
-- name: ListPublishingThumbnailAttempts :many
-- An attempt whose completion still holds its publish lease is in flight, not crashed.
SELECT attempt_id, COALESCE(publish_lease_token, '') AS token FROM foghorn.thumbnail_task_assignment
WHERE status = 'publishing' AND expiry>NOW() AND (publish_leased_until IS NULL OR publish_leased_until<=NOW())
AND (recovery_next_attempt_at IS NULL OR recovery_next_attempt_at<=NOW())
ORDER BY updated_at LIMIT $1;
-- name: ListExpiredThumbnailAttemptIDs :many
-- The rows FailExpiredThumbnailAttempts takes first, for naming the attempt whose settlement fails.
SELECT attempt_id FROM foghorn.thumbnail_task_assignment WHERE status IN ('assigned', 'uploading', 'verifying', 'publishing') AND expiry<NOW()
AND (publish_leased_until IS NULL OR publish_leased_until<=NOW())
AND (recovery_next_attempt_at IS NULL OR recovery_next_attempt_at<=NOW())
ORDER BY expiry LIMIT $1 FOR UPDATE SKIP LOCKED;
-- name: ListSupersededThumbnailAttemptIDs :many
-- The rows CollectSupersededThumbnailAttempts takes first, for naming the attempt whose collection fails.
SELECT a.attempt_id FROM foghorn.thumbnail_task_assignment a
WHERE a.status = 'published' AND a.superseded_at IS NOT NULL AND a.superseded_at<$1
AND (a.recovery_next_attempt_at IS NULL OR a.recovery_next_attempt_at<=NOW())
AND a.attempt_id IS DISTINCT FROM (SELECT p.active_version FROM foghorn.thumbnail_active_pointer p WHERE p.asset_key = a.asset_key)
ORDER BY a.superseded_at LIMIT $2 FOR UPDATE OF a SKIP LOCKED;
-- name: ListStuckIncompleteThumbnailAttemptIDs :many
SELECT attempt_id FROM foghorn.thumbnail_task_assignment WHERE status IN ('assigned', 'uploading', 'verifying') AND expiry>$1 AND updated_at<$2 LIMIT $3;
-- name: AssetHasThumbnailAttempts :one
SELECT EXISTS(SELECT 1 FROM foghorn.thumbnail_task_assignment WHERE tenant_id = $1 AND asset_key = $2);
-- name: DeleteAssetThumbnailAttempts :exec
-- Deletes every attempt of an asset and enqueues every staged, candidate and recorded version object it may own. The
-- attempts are locked first, then their queue rows, the order publication follows; the objects and the active pointer
-- cascade.
WITH owned AS MATERIALIZED (
    SELECT a.attempt_id FROM foghorn.thumbnail_task_assignment a
    WHERE a.tenant_id = sqlc.arg(tenant_id) AND a.asset_key = sqlc.arg(asset_key)
    FOR UPDATE OF a
), removed AS (
    DELETE FROM foghorn.thumbnail_task_assignment a USING owned WHERE a.attempt_id = owned.attempt_id
    RETURNING a.attempt_id, a.asset_key, COALESCE(NULLIF(a.publish_lease_token, ''), a.version) AS token
), objects AS MATERIALIZED (
    SELECT r.asset_key, r.token, o.file_name, o.staging_key, o.version_key
    FROM removed r JOIN foghorn.thumbnail_task_object o ON o.attempt_id = r.attempt_id
)
INSERT INTO foghorn.staging_cleanup_queue(object_key, backend_id)
SELECT k.object_key, sqlc.arg(backend_id)::text FROM (
    SELECT b.staging_key AS object_key FROM objects b
    UNION
    SELECT b.version_key FROM objects b WHERE b.version_key <> ''
    UNION
    SELECT 'thumbnails/' || b.asset_key || '/v/' || b.token || t.suffix || '/' || b.file_name
    FROM objects b CROSS JOIN unnest(sqlc.arg(candidate_suffixes)::text[]) AS t(suffix)
    WHERE b.token <> ''
) k
ORDER BY 1
ON CONFLICT(object_key) DO UPDATE
SET next_attempt_at = NOW(), leased_until = NULL, lease_token = NULL, backend_id = COALESCE(foghorn.staging_cleanup_queue.backend_id, EXCLUDED.backend_id);
