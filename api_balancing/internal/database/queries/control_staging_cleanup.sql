-- name: EnqueueOwnedStagingCleanup :exec
INSERT INTO foghorn.staging_cleanup_queue (object_key, backend_id)
VALUES (sqlc.arg(object_key), sqlc.arg(backend_id))
ON CONFLICT (object_key) DO UPDATE
SET backend_id = COALESCE(foghorn.staging_cleanup_queue.backend_id, EXCLUDED.backend_id);

-- name: EnqueueOwnedStagingCleanups :exec
INSERT INTO foghorn.staging_cleanup_queue (object_key, backend_id)
SELECT DISTINCT k.object_key, sqlc.arg(backend_id)::text
FROM (SELECT unnest(sqlc.arg(object_keys)::text[]) AS object_key) AS k
ORDER BY 1
ON CONFLICT (object_key) DO UPDATE
SET backend_id = COALESCE(foghorn.staging_cleanup_queue.backend_id, EXCLUDED.backend_id);

-- name: RecordPublicationPair :exec
INSERT INTO foghorn.freeze_publication_ledger
    (object_key, artifact_hash, tenant_id, request_id, guarded, backend_id)
VALUES (sqlc.arg(staging_key), sqlc.arg(artifact_hash), sqlc.arg(tenant_id), sqlc.arg(request_id), false, sqlc.arg(backend_id)),
       (sqlc.arg(candidate_key), sqlc.arg(artifact_hash), sqlc.arg(tenant_id), sqlc.arg(request_id), true, sqlc.arg(backend_id))
ON CONFLICT (object_key) DO UPDATE
SET backend_id = COALESCE(foghorn.freeze_publication_ledger.backend_id, EXCLUDED.backend_id);

-- name: RecordFreezePublicationLedger :exec
INSERT INTO foghorn.freeze_publication_ledger
    (object_key, artifact_hash, tenant_id, request_id, guarded, backend_id)
VALUES (sqlc.arg(staging_key), sqlc.arg(artifact_hash), sqlc.arg(tenant_id), sqlc.arg(request_id), false, sqlc.arg(backend_id)),
       (sqlc.arg(candidate_key), sqlc.arg(artifact_hash), sqlc.arg(tenant_id), sqlc.arg(request_id), true, sqlc.arg(backend_id)),
       (sqlc.arg(dtsh_staging_key), sqlc.arg(artifact_hash), sqlc.arg(tenant_id), sqlc.arg(request_id), false, sqlc.arg(backend_id)),
       (sqlc.arg(dtsh_candidate_key), sqlc.arg(artifact_hash), sqlc.arg(tenant_id), sqlc.arg(request_id), true, sqlc.arg(backend_id))
ON CONFLICT (object_key) DO UPDATE
SET backend_id = COALESCE(foghorn.freeze_publication_ledger.backend_id, EXCLUDED.backend_id);

-- name: DeleteFreezePublicationLedgerKeys :exec
DELETE FROM foghorn.freeze_publication_ledger
WHERE object_key = ANY(sqlc.arg(object_keys)::text[]);

-- name: SetFreezeMultipartUpload :execrows
UPDATE foghorn.freeze_publication_ledger
SET upload_id = sqlc.arg(upload_id)::text, expected_size_bytes = sqlc.arg(expected_size_bytes)::bigint
WHERE object_key = sqlc.arg(candidate_key)
  AND request_id = sqlc.arg(request_id)
  AND tenant_id = sqlc.arg(tenant_id)
  AND upload_id IS NULL;

-- name: GetFreezeMultipartUpload :one
SELECT COALESCE(upload_id, '')::text AS upload_id, COALESCE(expected_size_bytes, 0)::bigint AS expected_size_bytes
FROM foghorn.freeze_publication_ledger
WHERE object_key = sqlc.arg(candidate_key)
  AND request_id = sqlc.arg(request_id)
  AND tenant_id = sqlc.arg(tenant_id);

-- name: GetFreezeSourceSize :one
SELECT COALESCE(an.size_bytes, 0)::bigint AS size_bytes
FROM foghorn.artifact_nodes an
JOIN foghorn.artifacts a ON a.artifact_hash = an.artifact_hash
WHERE an.artifact_hash = sqlc.arg(artifact_hash)
  AND an.node_id = sqlc.arg(node_id)
  AND an.is_complete = true
  AND an.is_orphaned = false
  AND a.tenant_id::text = sqlc.arg(tenant_id)::text;

-- name: RenewFreezeAttempt :execrows
-- Stale recovery counts from last_sync_attempt, so an upload that still makes progress keeps its attempt.
UPDATE foghorn.artifacts
SET last_sync_attempt = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND tenant_id::text = sqlc.arg(tenant_id)::text
  AND sync_status = 'in_progress'
  AND storage_location = 'freezing'
  AND sync_request_id = sqlc.arg(request_id)::text
  AND sync_node_id = sqlc.arg(node_id)::text
  AND last_sync_attempt < NOW() - INTERVAL '1 minute';
