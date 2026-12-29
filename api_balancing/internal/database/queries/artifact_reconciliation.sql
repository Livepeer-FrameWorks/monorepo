-- name: GetActiveObjectKeyBackfillCursor :one
SELECT last_hash FROM foghorn.active_object_key_backfill_cursor WHERE id = true;

-- name: ListActiveObjectKeyBackfillRows :many
SELECT artifact_hash, tenant_id::text, s3_url
FROM foghorn.artifacts
WHERE sync_status = 'synced'
  AND artifact_type IN ('clip', 'vod')
  AND COALESCE(active_object_key, '') = ''
  AND COALESCE(s3_url, '') <> ''
  AND durable_backend_local = true
  AND tenant_id IS NOT NULL
  AND artifact_hash > $1
ORDER BY artifact_hash
LIMIT $2;

-- name: SetLegacyActiveObjectKey :execrows
UPDATE foghorn.artifacts
SET active_object_key = $3
WHERE artifact_hash = $1
  AND tenant_id::text = $2
  AND COALESCE(active_object_key, '') = '';

-- name: SetActiveObjectKeyBackfillCursor :exec
UPDATE foghorn.active_object_key_backfill_cursor SET last_hash = $1 WHERE id = true;

-- name: GetFreezePublicationLedgerCursor :one
SELECT last_key FROM foghorn.freeze_publication_ledger_cursor WHERE id = true;

-- name: ListStaleFreezePublicationLedgerRows :many
SELECT object_key, artifact_hash, tenant_id, request_id, guarded,
       COALESCE(backend_id, ''), COALESCE(upload_id, '')::text AS upload_id
FROM foghorn.freeze_publication_ledger
WHERE created_at < NOW() - INTERVAL '15 minutes'
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.operator_asset_restores r
      WHERE r.attempt_id::text = request_id AND r.tenant_id::text = freeze_publication_ledger.tenant_id
        AND r.artifact_hash = freeze_publication_ledger.artifact_hash AND r.candidate_key = object_key
        AND r.committed_at IS NULL AND r.expires_at > NOW() - INTERVAL '15 minutes'
  )
  AND object_key > $1
ORDER BY object_key
LIMIT $2;

-- name: GetArtifactPublicationPointers :one
SELECT COALESCE(sync_request_id, '')::text AS sync_request_id,
       COALESCE(dtsh_sync_request_id, '')::text AS dtsh_sync_request_id,
       COALESCE(active_object_key, '')::text AS active_object_key,
       COALESCE(active_dtsh_key, '')::text AS active_dtsh_key
FROM foghorn.artifacts
WHERE artifact_hash = $1 AND tenant_id::text = $2;

-- name: DeleteFreezePublicationLedgerRow :exec
DELETE FROM foghorn.freeze_publication_ledger WHERE object_key = $1;

-- name: EnqueueStagingCleanup :exec
-- A terminal trigger may have queued the key already, without the upload id that only the ledger holds.
INSERT INTO foghorn.staging_cleanup_queue (object_key, backend_id, upload_id)
VALUES (sqlc.arg(object_key), NULLIF(sqlc.arg(backend_id)::text, ''), NULLIF(sqlc.arg(upload_id)::text, ''))
ON CONFLICT (object_key) DO UPDATE
SET upload_id = COALESCE(foghorn.staging_cleanup_queue.upload_id, EXCLUDED.upload_id);

-- name: SetFreezePublicationLedgerCursor :exec
UPDATE foghorn.freeze_publication_ledger_cursor SET last_key = $1 WHERE id = true;

-- name: BackfillOriginCluster :execrows
UPDATE foghorn.artifacts
SET origin_cluster_id = $2
WHERE artifact_hash IN (
    SELECT a.artifact_hash
    FROM foghorn.artifacts AS a
    WHERE COALESCE(a.origin_cluster_id, '') = ''
      AND (a.status = 'deleted' OR EXISTS (
          SELECT 1 FROM foghorn.artifact_nodes AS n
          WHERE n.artifact_hash = a.artifact_hash AND n.role = 'origin'
      ))
    ORDER BY a.artifact_hash
    LIMIT $1
);

-- name: BackfillCatalogRevisions :execrows
UPDATE foghorn.artifacts
SET catalog_revision = GREATEST(catalog_synced_rev + 1, 4503599627370496)
WHERE artifact_hash IN (
    SELECT candidate.artifact_hash
    FROM foghorn.artifacts AS candidate
    WHERE candidate.catalog_revision = 0
      AND candidate.origin_cluster_id = $2
    ORDER BY candidate.artifact_hash
    LIMIT $1
);

-- name: ListArtifactsForCatalogProjection :many
WITH pending AS MATERIALIZED (
    SELECT a.artifact_hash, a.artifact_type, a.tenant_id, a.storage_cluster_id,
           a.has_thumbnails, a.size_bytes, a.duration_ms, a.duration_seconds,
           a.tracks, a.sync_status, a.dtsh_synced, a.storage_location,
           a.catalog_revision, a.catalog_synced_rev, a.status, a.retention_until,
           a.error_message, a.thumbnail_serving_cluster_id, a.started_at, a.ended_at
    FROM foghorn.artifacts a
    WHERE a.tenant_id IS NOT NULL
      AND a.origin_cluster_id = $2
      AND (a.catalog_revision > a.catalog_synced_rev OR (a.artifact_type = 'dvr' AND a.catalog_revision > a.catalog_capture_times_synced_rev))
      AND a.catalog_revision > a.catalog_quarantined_rev
      AND (a.catalog_next_attempt_at IS NULL OR a.catalog_next_attempt_at <= NOW())
    ORDER BY a.catalog_synced_rev ASC, a.catalog_revision ASC
    LIMIT $1
), waiting AS (
    SELECT DISTINCT ON (j.tenant_id, j.artifact_hash) j.tenant_id, j.artifact_hash, j.wait_reason
    FROM foghorn.processing_jobs j
    JOIN pending selected ON selected.artifact_hash = j.artifact_hash AND selected.tenant_id = j.tenant_id
    WHERE j.status = 'queued'
    ORDER BY j.tenant_id, j.artifact_hash, j.created_at, j.job_id
)
SELECT a.artifact_hash, a.artifact_type, a.tenant_id::text AS tenant_id,
       a.storage_cluster_id, a.has_thumbnails, a.size_bytes,
       COALESCE(a.duration_ms, a.duration_seconds * 1000) AS duration_ms,
       a.tracks, a.sync_status, a.dtsh_synced, a.storage_location,
       a.catalog_revision, a.status,
       a.retention_until,
       a.error_message, a.thumbnail_serving_cluster_id,
       v.original_size_bytes, a.started_at, a.ended_at,
       COALESCE(waiting.wait_reason, '')::text AS processing_wait_reason
FROM pending a
LEFT JOIN foghorn.vod_metadata v ON v.artifact_hash = a.artifact_hash
LEFT JOIN waiting ON waiting.artifact_hash = a.artifact_hash AND waiting.tenant_id = a.tenant_id
ORDER BY a.catalog_synced_rev ASC, a.catalog_revision ASC;

-- name: AdvanceCatalogWatermark :exec
UPDATE foghorn.artifacts
SET catalog_synced_rev = GREATEST(catalog_synced_rev,$1),
    catalog_capture_times_synced_rev = CASE WHEN artifact_type='dvr' THEN GREATEST(catalog_capture_times_synced_rev,$1) ELSE catalog_capture_times_synced_rev END,
    catalog_quarantine_error = NULL,
    catalog_next_attempt_at = NULL, catalog_projection_attempts = 0
WHERE artifact_hash = $2 AND (catalog_synced_rev < $1 OR (artifact_type='dvr' AND catalog_capture_times_synced_rev < $1));

-- name: BackoffCatalogProjection :exec
-- Only the revision whose projection failed waits: a change that committed
-- meanwhile is due at once.
UPDATE foghorn.artifacts
SET catalog_projection_attempts = catalog_projection_attempts + 1,
    catalog_next_attempt_at = NOW() + make_interval(secs =>
        LEAST(sqlc.arg(base_seconds)::float8 * power(2, LEAST(catalog_projection_attempts + 1, 10)), 3600))
WHERE artifact_hash = sqlc.arg(artifact_hash) AND catalog_revision = sqlc.arg(catalog_revision);

-- name: QuarantineCatalogProjection :exec
UPDATE foghorn.artifacts
SET catalog_quarantined_rev = $1, catalog_quarantine_error = $3
WHERE artifact_hash = $2 AND catalog_quarantined_rev < $1;

-- name: ListFailedArtifactsForFreezeRetry :many
-- Every complete copy of each artifact, ordered by node: the caller freezes
-- from a copy on a node of the artifact's origin cluster, the only nodes the
-- freeze authorizes. chapter_id names a finalized chapter the artifact plays.
SELECT a.artifact_hash, a.artifact_type,
       COALESCE(a.stream_internal_name, '')::text AS stream_internal_name,
       a.tenant_id::text AS tenant_id, a.format, an.node_ids, an.file_paths,
       COALESCE(a.origin_cluster_id, '')::text AS origin_cluster_id,
       COALESCE(c.chapter_id, '')::text AS chapter_id,
       COALESCE(c.artifact_hash, '')::text AS chapter_recording_hash
FROM foghorn.artifacts AS a
JOIN LATERAL (
    SELECT array_agg(node_id::text ORDER BY node_id)::text[] AS node_ids,
           array_agg(COALESCE(file_path, '')::text ORDER BY node_id)::text[] AS file_paths
    FROM foghorn.artifact_nodes
    WHERE artifact_hash = a.artifact_hash
      AND is_orphaned = false
      AND is_complete = true
    HAVING count(*) > 0
) AS an ON true
LEFT JOIN foghorn.dvr_chapters AS c
  ON a.origin_type = 'dvr_chapter'
 AND c.playback_artifact_hash = a.artifact_hash
 AND c.state = 'finalized'
WHERE a.sync_status = 'failed'
  AND a.artifact_type != 'dvr'
  AND COALESCE(a.last_sync_attempt, a.created_at) < NOW() - LEAST(
      INTERVAL '5 minutes' * (1 << LEAST(a.failure_count, 4)),
      INTERVAL '1 hour'
  ) * (0.8 + 0.4 * random())
  AND a.status = 'ready'
ORDER BY COALESCE(a.last_sync_attempt, a.created_at) ASC, a.artifact_hash ASC
LIMIT $1;

-- name: ListPendingArtifactsForFreeze :many
-- The copies and chapter as in ListFailedArtifactsForFreezeRetry.
SELECT a.artifact_hash, a.artifact_type,
       COALESCE(a.stream_internal_name, '')::text AS stream_internal_name,
       a.tenant_id::text AS tenant_id, a.format, an.node_ids, an.file_paths,
       COALESCE(a.origin_cluster_id, '')::text AS origin_cluster_id,
       COALESCE(c.chapter_id, '')::text AS chapter_id,
       COALESCE(c.artifact_hash, '')::text AS chapter_recording_hash
FROM foghorn.artifacts AS a
JOIN LATERAL (
    SELECT array_agg(node_id::text ORDER BY node_id)::text[] AS node_ids,
           array_agg(COALESCE(file_path, '')::text ORDER BY node_id)::text[] AS file_paths
    FROM foghorn.artifact_nodes
    WHERE artifact_hash = a.artifact_hash
      AND is_orphaned = false
      AND is_complete = true
    HAVING count(*) > 0
) AS an ON true
LEFT JOIN foghorn.dvr_chapters AS c
  ON a.origin_type = 'dvr_chapter'
 AND c.playback_artifact_hash = a.artifact_hash
 AND c.state = 'finalized'
WHERE a.sync_status = 'pending'
  AND a.artifact_type != 'dvr'
  AND a.storage_location = 'local'
  AND a.status = 'ready'
ORDER BY a.created_at ASC
LIMIT $1;

-- name: DeferArtifactFreeze :execrows
-- Records a freeze the reconciler could not assign as a failed attempt carrying
-- the reason. The failed-retry list then waits its backoff and orders the
-- artifact behind those not yet tried, so artifacts that cannot be frozen never
-- fill the age-ordered batches. An attempt in progress is left as it is.
UPDATE foghorn.artifacts
SET sync_status = 'failed', sync_error = sqlc.arg(sync_error)::text,
    last_sync_attempt = NOW(), failure_count = failure_count + 1, updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND tenant_id::text = sqlc.arg(tenant_id)::text
  AND status = 'ready'
  AND artifact_type != 'dvr'
  AND sync_status IN ('pending', 'failed');

-- name: ExistingArtifactHashes :many
SELECT artifact_hash FROM foghorn.artifacts WHERE artifact_hash = ANY($1::text[]);

-- name: InsertDiscoveredArtifact :exec
INSERT INTO foghorn.artifacts
    (artifact_hash, artifact_type, stream_internal_name, tenant_id,
     format, storage_location, sync_status, created_at, updated_at)
VALUES (sqlc.arg(artifact_hash), sqlc.arg(artifact_type), sqlc.narg(stream_internal_name), sqlc.arg(tenant_id), NULLIF(sqlc.arg(format)::text, ''), 'local', 'pending', NOW(), NOW())
ON CONFLICT (artifact_hash) DO NOTHING;

-- name: UpsertDiscoveredArtifactNode :exec
INSERT INTO foghorn.artifact_nodes
    (artifact_hash, node_id, file_path, size_bytes, last_seen_at, is_orphaned, cached_at)
VALUES ($1, $2, $3, $4, NOW(), false, NOW())
ON CONFLICT (artifact_hash, node_id) DO UPDATE SET
    file_path = EXCLUDED.file_path,
    size_bytes = EXCLUDED.size_bytes,
    last_seen_at = NOW(),
    is_orphaned = false;

-- name: RevertFailedFreezeDispatch :execrows
UPDATE foghorn.artifacts
SET sync_status = 'failed', storage_location = 'local',
    sync_request_id = NULL, sync_node_id = NULL, updated_at = NOW()
WHERE artifact_hash = $1
  AND sync_status = 'in_progress'
  AND status = 'ready'
  AND sync_request_id = $2
  AND sync_node_id = $3
  AND tenant_id::text = $4;

-- name: OldestUnsavedArtifactAgeSeconds :one
-- A cell-wide health reading, not tenant data. An artifact with an active object key already has a saved copy.
SELECT COALESCE(EXTRACT(EPOCH FROM NOW() - MIN(created_at)), 0)::float8 AS age_seconds
FROM foghorn.artifacts
WHERE sync_status IN ('pending', 'in_progress', 'failed')
  AND status = 'ready'
  AND artifact_type IN ('clip', 'vod')
  AND federated_pointer = false
  AND active_object_key IS NULL;
