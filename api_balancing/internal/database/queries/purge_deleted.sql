-- name: ClassifyDeletedArtifacts :execrows
-- A deletion by retention leaves a horizon that had passed. One a customer or
-- operator asked for also recorded an artifact_deleted event, for the asset or
-- for the recording that was deleted with it. A failed artifact that went without
-- such a request while its media is still held was deleted by its age alone.
UPDATE foghorn.artifacts a
SET deletion_cause = CASE
    WHEN (a.retention_until IS NULL OR a.retention_until > a.updated_at)
        AND NOT (COALESCE(a.error_message, '') <> '' AND foghorn.artifact_has_media(a.artifact_hash)) THEN 'other'
    WHEN EXISTS (SELECT 1 FROM foghorn.artifact_event_outbox e
                 WHERE e.event_kind = 'artifact_deleted' AND e.tenant_id = a.tenant_id AND e.artifact_id = a.artifact_hash) THEN 'other'
    WHEN a.origin_type = 'dvr_chapter' AND EXISTS (
        SELECT 1 FROM foghorn.artifacts p
        JOIN foghorn.artifact_event_outbox e ON e.event_kind = 'artifact_deleted' AND e.tenant_id = p.tenant_id AND e.artifact_id = p.artifact_hash
        WHERE p.tenant_id = a.tenant_id AND p.artifact_type = 'dvr' AND p.status = 'deleted'
          AND p.stream_internal_name = a.stream_internal_name AND p.updated_at = a.updated_at) THEN 'other'
    ELSE 'retention' END
WHERE a.status = 'deleted' AND a.federated_pointer = false AND a.deletion_cause IS NULL;

-- name: ListUnconfirmedRetentionPurges :many
-- A chapter is placed with its recording: by its chapter row, or, when that went
-- with the recording, by the recording deleted in the same transaction.
SELECT a.artifact_hash, a.tenant_id::text AS tenant_id, a.artifact_type, COALESCE(a.origin_type, '')::text AS origin_type,
       COALESCE(a.stream_internal_name, '')::text AS stream_internal_name, a.retention_until,
       COALESCE(parent.artifact_hash, '')::text AS recording_hash,
       parent.ended_at AS recording_ended_at, a.ended_at, a.created_at
FROM foghorn.artifacts a
LEFT JOIN LATERAL (
    SELECT p.artifact_hash, p.ended_at FROM foghorn.artifacts p
    WHERE a.origin_type = 'dvr_chapter' AND p.tenant_id = a.tenant_id AND p.artifact_type = 'dvr'
      AND (EXISTS (SELECT 1 FROM foghorn.dvr_chapters c WHERE c.playback_artifact_hash = a.artifact_hash AND c.artifact_hash = p.artifact_hash)
        OR (p.status = 'deleted' AND p.stream_internal_name = a.stream_internal_name AND p.updated_at = a.updated_at))
    ORDER BY (p.status <> 'deleted') DESC, p.ended_at DESC LIMIT 1
) parent ON TRUE
WHERE a.status = 'deleted' AND a.federated_pointer = false
  AND a.deletion_cause = 'retention' AND a.purge_verdict IS NULL
  AND a.updated_at < NOW() - CAST(sqlc.arg(retention_interval) AS text)::interval
  AND a.artifact_hash > sqlc.arg(after_hash)::text
ORDER BY a.artifact_hash
LIMIT sqlc.arg(page_limit);

-- name: SetPurgeVerdict :execrows
UPDATE foghorn.artifacts SET purge_verdict = sqlc.arg(verdict)::text
WHERE artifact_hash = sqlc.arg(artifact_hash) AND tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND status = 'deleted' AND deletion_cause = 'retention' AND purge_verdict IS NULL;

-- name: MarkFailedArtifactsDeleted :execrows
-- Only what failed without leaving media; the rest goes when its retention ends.
UPDATE foghorn.artifacts a
SET status = 'deleted', deletion_cause = 'other'
WHERE a.artifact_type IN ('clip', 'dvr', 'vod', 'chapter')
  AND a.federated_pointer = false
  AND a.status = 'failed'
  AND NOT foghorn.artifact_has_media(a.artifact_hash)
  AND a.updated_at < NOW() - CAST(sqlc.arg(retention_interval) AS text)::interval
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.artifact_nodes AS an
      WHERE an.artifact_hash = a.artifact_hash
        AND an.is_orphaned = false
  );

-- One Foghorn database has one immutable store, cell_storage_identity, which
-- the cell's first boot proved against the existing backend. A locally-owned
-- row without a recorded backend was written before attribution existed or
-- never recorded an upload; either way its bytes can only be on that store.
-- "Locally owned" matches the artifact cleaner's routing: the durable local
-- flag, or a storage (else origin) cluster that is empty or this cluster.
-- backend_id is not a catalog-projected field, so the catalog ack stays valid.
-- name: AdoptCellStoreForUnattributedPurgeableArtifacts :execrows
UPDATE foghorn.artifacts AS a
SET backend_id = ident.backend_id
FROM foghorn.cell_storage_identity AS ident
WHERE COALESCE(a.backend_id, '') = ''
  AND a.artifact_type IN ('clip', 'dvr', 'vod', 'chapter')
  AND a.federated_pointer = false
  AND a.status = 'deleted'
  AND a.updated_at < NOW() - CAST(sqlc.arg(retention_interval) AS text)::interval
  AND (a.durable_backend_local
       OR COALESCE(NULLIF(TRIM(a.storage_cluster_id), ''), NULLIF(TRIM(a.origin_cluster_id), ''), sqlc.arg(local_cluster_id)::text)
          = sqlc.arg(local_cluster_id)::text);

-- Pages by artifact_hash after after_hash. Rows the purge cannot free stay in
-- the table, so the purge pages past them instead of rereading the same first
-- page.
-- name: ListPurgeableArtifacts :many
SELECT a.artifact_hash, a.artifact_type, a.tenant_id::text,
       COALESCE(a.stream_internal_name, '')::text AS stream_internal_name,
       COALESCE(a.format, '')::text AS format,
       COALESCE(a.storage_cluster_id, '')::text AS storage_cluster_id,
       COALESCE(a.origin_cluster_id, '')::text AS origin_cluster_id,
       COALESCE(v.s3_key, '')::text AS vod_s3_key,
       COALESCE(v.original_s3_key, '')::text AS original_s3_key,
       COALESCE(a.s3_url, '')::text AS s3_url,
       COALESCE(a.sync_object_key, '')::text AS sync_object_key,
       COALESCE(a.active_object_key, '')::text AS active_object_key,
       COALESCE(a.active_dtsh_key, '')::text AS active_dtsh_key,
       COALESCE(a.durable_backend_local, false) AS durable_backend_local,
       COALESCE(a.backend_id, '')::text AS backend_id,
       a.status
FROM foghorn.artifacts a
LEFT JOIN foghorn.vod_metadata v ON v.artifact_hash = a.artifact_hash
WHERE a.artifact_type IN ('clip', 'dvr', 'vod', 'chapter')
  AND a.federated_pointer = false
  AND a.status = 'deleted'
  AND a.updated_at < NOW() - CAST(sqlc.arg(retention_interval) AS text)::interval
  AND a.catalog_revision > 0
  AND a.catalog_synced_rev >= a.catalog_revision
  AND (a.deletion_cause = 'other' OR a.purge_verdict = 'purge')
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.artifact_nodes AS an
      WHERE an.artifact_hash = a.artifact_hash
        AND an.is_orphaned = false
  )
  AND a.artifact_hash > sqlc.arg(after_hash)::text
ORDER BY a.artifact_hash
LIMIT sqlc.arg(page_limit);

-- Pages by artifact_hash after after_hash, like ListPurgeableArtifacts.
-- name: ListPurgeableLocalArtifacts :many
SELECT a.artifact_hash, a.artifact_type, a.tenant_id::text,
       COALESCE(a.stream_internal_name, '')::text AS stream_internal_name,
       COALESCE(a.format, '')::text AS format,
       COALESCE(a.storage_cluster_id, '')::text AS storage_cluster_id,
       COALESCE(a.origin_cluster_id, '')::text AS origin_cluster_id,
       COALESCE(v.s3_key, '')::text AS vod_s3_key,
       COALESCE(v.original_s3_key, '')::text AS original_s3_key,
       COALESCE(a.s3_url, '')::text AS s3_url,
       COALESCE(a.sync_object_key, '')::text AS sync_object_key,
       COALESCE(a.active_object_key, '')::text AS active_object_key,
       COALESCE(a.active_dtsh_key, '')::text AS active_dtsh_key,
       COALESCE(a.durable_backend_local, false) AS durable_backend_local,
       COALESCE(a.backend_id, '')::text AS backend_id,
       a.status
FROM foghorn.artifacts a
LEFT JOIN foghorn.vod_metadata v ON v.artifact_hash = a.artifact_hash
WHERE a.artifact_type IN ('clip', 'dvr', 'vod', 'chapter')
  AND a.federated_pointer = false
  AND a.status = 'deleted'
  AND a.updated_at < NOW() - CAST(sqlc.arg(retention_interval) AS text)::interval
  AND a.catalog_revision > 0
  AND a.catalog_synced_rev >= a.catalog_revision
  AND (a.deletion_cause = 'other' OR a.purge_verdict = 'purge')
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.artifact_nodes AS an
      WHERE an.artifact_hash = a.artifact_hash
        AND an.is_orphaned = false
  )
  AND a.backend_id = sqlc.arg(backend_id)::text
  AND a.artifact_hash > sqlc.arg(after_hash)::text
ORDER BY a.artifact_hash
LIMIT sqlc.arg(page_limit);

-- name: DeletePurgedArtifact :exec
DELETE FROM foghorn.artifacts
WHERE artifact_hash = $1 AND tenant_id::text = $2;

-- A signed tombstone is the resurrection/version fence, but the pointer row is
-- retained until its cell-local derivatives have been fenced and swept.
-- name: ListTombstonedFederatedArtifactPointersForPurge :many
SELECT artifact.artifact_hash, artifact.tenant_id::text,
       COALESCE(artifact.backend_id, '')::text AS backend_id
FROM foghorn.artifacts AS artifact
JOIN foghorn.media_object_authority_projection AS authority
  ON authority.tenant_id = artifact.tenant_id
 AND authority.artifact_hash = artifact.artifact_hash
 AND authority.lifecycle = 'tombstone'
WHERE artifact.federated_pointer = true
  AND artifact.status = 'deleted'
  AND (
      artifact.federated_purge_token IS NULL
      OR artifact.federated_purge_lease_until <= NOW()
  )
  AND artifact.federated_purge_eligible_at < NOW() - CAST(sqlc.arg(retention_interval) AS text)::interval
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.dvr_chapters chapter
      WHERE chapter.artifact_hash = artifact.artifact_hash
  )
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.dvr_chapters chapter
      WHERE chapter.playback_artifact_hash = artifact.artifact_hash
  )
  AND NOT EXISTS (SELECT 1 FROM foghorn.artifact_nodes node WHERE node.artifact_hash = artifact.artifact_hash AND node.is_orphaned = false)
ORDER BY artifact.federated_purge_eligible_at, artifact.artifact_hash
LIMIT 1000;

-- A pointer whose cache-age threshold has passed may be evicted whenever no
-- unexpired signed authority remains. Its dedicated eligibility clock is not
-- refreshed by metadata, inventory, access, or re-adoption writers; the live
-- predicate remains signed validity.
-- name: ListStaleFederatedArtifactPointersForPurge :many
SELECT artifact.artifact_hash, artifact.tenant_id::text,
       COALESCE(artifact.backend_id, '')::text AS backend_id
FROM foghorn.artifacts AS artifact
WHERE artifact.federated_pointer = true
  AND artifact.status IN ('ready', 'deleted')
  AND (
      artifact.federated_purge_token IS NULL
      OR artifact.federated_purge_lease_until <= NOW()
  )
  AND artifact.federated_purge_eligible_at < NOW() - CAST(sqlc.arg(retention_interval) AS text)::interval
  AND NOT EXISTS (
      SELECT 1
      FROM foghorn.media_object_authority_projection AS authority
      WHERE authority.tenant_id = artifact.tenant_id
        AND authority.artifact_hash = artifact.artifact_hash
        AND authority.lifecycle = 'active'
        AND authority.valid_until > NOW()
  )
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.dvr_chapters chapter
      WHERE chapter.artifact_hash = artifact.artifact_hash
  )
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.dvr_chapters chapter
      WHERE chapter.playback_artifact_hash = artifact.artifact_hash
  )
  AND NOT EXISTS (SELECT 1 FROM foghorn.artifact_nodes node WHERE node.artifact_hash = artifact.artifact_hash AND node.is_orphaned = false)
ORDER BY artifact.federated_purge_eligible_at, artifact.artifact_hash
LIMIT 1000;

-- Recover every expired federated-pointer saga on the short cadence. The
-- current signed-authority state selects the same guarded fence that ordinary
-- discovery would use: tombstone wins, active authority restores only after
-- cleanup settlement, and an authority-free old pointer remains a stale purge.
-- name: ListRecoverableFederatedArtifactPointerPurges :many
SELECT artifact.artifact_hash, artifact.tenant_id::text,
       COALESCE(artifact.backend_id, '')::text AS backend_id,
       CASE
         WHEN EXISTS (
           SELECT 1
           FROM foghorn.media_object_authority_projection AS authority
           WHERE authority.tenant_id = artifact.tenant_id
             AND authority.artifact_hash = artifact.artifact_hash
             AND authority.lifecycle = 'tombstone'
         ) THEN 'tombstone'
         WHEN EXISTS (
           SELECT 1
           FROM foghorn.media_object_authority_projection AS authority
           WHERE authority.tenant_id = artifact.tenant_id
             AND authority.artifact_hash = artifact.artifact_hash
             AND authority.lifecycle = 'active'
             AND authority.valid_until > NOW()
         ) THEN 'interrupted_active'
         ELSE 'stale'
       END::text AS purge_kind
FROM foghorn.artifacts AS artifact
WHERE artifact.federated_pointer = true
  AND artifact.status = 'deleted'
  AND artifact.federated_purge_token IS NOT NULL
  AND artifact.federated_purge_lease_until <= NOW()
  AND (
      EXISTS (
        SELECT 1
        FROM foghorn.media_object_authority_projection AS authority
        WHERE authority.tenant_id = artifact.tenant_id
          AND authority.artifact_hash = artifact.artifact_hash
          AND authority.lifecycle = 'active'
          AND authority.valid_until > NOW()
      )
      OR artifact.federated_purge_eligible_at < NOW() - CAST(sqlc.arg(retention_interval) AS text)::interval
  )
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.dvr_chapters chapter
      WHERE chapter.artifact_hash = artifact.artifact_hash
  )
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.dvr_chapters chapter
      WHERE chapter.playback_artifact_hash = artifact.artifact_hash
  )
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.artifact_nodes node
      WHERE node.artifact_hash = artifact.artifact_hash
        AND node.is_orphaned = false
  )
ORDER BY artifact.federated_purge_lease_until NULLS FIRST, artifact.federated_purge_eligible_at, artifact.artifact_hash
LIMIT 1000;

-- name: FenceTombstonedFederatedArtifactPointerForPurge :execrows
UPDATE foghorn.artifacts AS artifact
SET status = 'deleted',
    federated_purge_token = sqlc.arg(purge_token)::uuid,
    federated_purge_lease_until = NOW() + CAST(sqlc.arg(lease_interval) AS text)::interval
WHERE artifact.artifact_hash = sqlc.arg(artifact_hash)
  AND artifact.tenant_id::text = sqlc.arg(tenant_id)
  AND artifact.federated_pointer = true
  AND artifact.status = 'deleted'
  AND (
      artifact.federated_purge_token IS NULL
      OR artifact.federated_purge_lease_until <= NOW()
  )
  AND artifact.federated_purge_eligible_at < NOW() - CAST(sqlc.arg(retention_interval) AS text)::interval
  AND EXISTS (
      SELECT 1 FROM foghorn.media_object_authority_projection authority
      WHERE authority.tenant_id = artifact.tenant_id
        AND authority.artifact_hash = artifact.artifact_hash
        AND authority.lifecycle = 'tombstone'
  )
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.dvr_chapters chapter
      WHERE chapter.artifact_hash = artifact.artifact_hash
  )
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.dvr_chapters chapter
      WHERE chapter.playback_artifact_hash = artifact.artifact_hash
  )
  AND NOT EXISTS (SELECT 1 FROM foghorn.artifact_nodes node WHERE node.artifact_hash = artifact.artifact_hash AND node.is_orphaned = false);

-- name: FenceStaleFederatedArtifactPointerForPurge :execrows
UPDATE foghorn.artifacts AS artifact
SET status = 'deleted',
    federated_purge_token = sqlc.arg(purge_token)::uuid,
    federated_purge_lease_until = NOW() + CAST(sqlc.arg(lease_interval) AS text)::interval
WHERE artifact.artifact_hash = sqlc.arg(artifact_hash)
  AND artifact.tenant_id::text = sqlc.arg(tenant_id)
  AND artifact.federated_pointer = true
  AND artifact.status IN ('ready', 'deleted')
  AND (
      artifact.federated_purge_token IS NULL
      OR artifact.federated_purge_lease_until <= NOW()
  )
  AND artifact.federated_purge_eligible_at < NOW() - CAST(sqlc.arg(retention_interval) AS text)::interval
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.media_object_authority_projection authority
      WHERE authority.tenant_id = artifact.tenant_id
        AND authority.artifact_hash = artifact.artifact_hash
        AND authority.lifecycle = 'active'
        AND authority.valid_until > NOW()
  )
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.dvr_chapters chapter
      WHERE chapter.artifact_hash = artifact.artifact_hash
  )
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.dvr_chapters chapter
      WHERE chapter.playback_artifact_hash = artifact.artifact_hash
  )
  AND NOT EXISTS (SELECT 1 FROM foghorn.artifact_nodes node WHERE node.artifact_hash = artifact.artifact_hash AND node.is_orphaned = false);

-- name: FenceInterruptedActiveFederatedArtifactPointerPurge :execrows
UPDATE foghorn.artifacts AS artifact
SET federated_purge_token = sqlc.arg(purge_token)::uuid,
    federated_purge_lease_until = NOW() + CAST(sqlc.arg(lease_interval) AS text)::interval
WHERE artifact.artifact_hash = sqlc.arg(artifact_hash)
  AND artifact.tenant_id::text = sqlc.arg(tenant_id)
  AND artifact.federated_pointer = true
  AND artifact.status = 'deleted'
  AND (
      artifact.federated_purge_token IS NULL
      OR artifact.federated_purge_lease_until <= NOW()
  )
  AND EXISTS (
      SELECT 1
      FROM foghorn.media_object_authority_projection authority
      WHERE authority.tenant_id = artifact.tenant_id
        AND authority.artifact_hash = artifact.artifact_hash
        AND authority.lifecycle = 'active'
        AND authority.valid_until > NOW()
  )
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.media_object_authority_projection authority
      WHERE authority.tenant_id = artifact.tenant_id
        AND authority.artifact_hash = artifact.artifact_hash
        AND authority.lifecycle = 'tombstone'
  );

-- Keep the token as evidence that the pointer is inside the ordered cleanup
-- saga, but make the lease immediately reclaimable. Active authority must not
-- restore the pointer around a cleanup whose byte effects are unknown.
-- name: ReleaseFederatedArtifactPointerPurgeClaim :execrows
UPDATE foghorn.artifacts
SET federated_purge_lease_until = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND tenant_id::text = sqlc.arg(tenant_id)
  AND federated_pointer = true
  AND status = 'deleted'
  AND federated_purge_token = sqlc.arg(purge_token)::uuid;

-- Deterministic evidence gaps need operator/data repair rather than immediate
-- retry churn. Retain token ownership and move only its retry timestamp.
-- name: DeferFederatedArtifactPointerPurgeClaim :execrows
UPDATE foghorn.artifacts
SET federated_purge_lease_until = NOW() + CAST(sqlc.arg(retry_interval) AS text)::interval
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND tenant_id::text = sqlc.arg(tenant_id)
  AND federated_pointer = true
  AND status = 'deleted'
  AND federated_purge_token = sqlc.arg(purge_token)::uuid;

-- name: RestoreClaimedFederatedArtifactPointerAfterActiveAuthority :execrows
UPDATE foghorn.artifacts AS artifact
SET status = 'ready',
    has_thumbnails = false,
    thumbnail_serving_cluster_id = NULL,
    federated_purge_token = NULL,
    federated_purge_lease_until = NULL,
    federated_purge_eligible_at = NOW(),
    updated_at = NOW()
WHERE artifact.artifact_hash = sqlc.arg(artifact_hash)
  AND artifact.tenant_id::text = sqlc.arg(tenant_id)
  AND artifact.federated_pointer = true
  AND artifact.status = 'deleted'
  AND artifact.federated_purge_token = sqlc.arg(purge_token)::uuid
  AND EXISTS (
      SELECT 1
      FROM foghorn.media_object_authority_projection authority
      WHERE authority.tenant_id = artifact.tenant_id
        AND authority.artifact_hash = artifact.artifact_hash
        AND authority.lifecycle = 'active'
        AND authority.valid_until > NOW()
  )
  AND NOT EXISTS (
      SELECT 1
      FROM foghorn.media_object_authority_projection authority
      WHERE authority.tenant_id = artifact.tenant_id
        AND authority.artifact_hash = artifact.artifact_hash
        AND authority.lifecycle = 'tombstone'
  );

-- name: DeleteFencedFederatedArtifactPointer :execrows
DELETE FROM foghorn.artifacts AS artifact
WHERE artifact.artifact_hash = sqlc.arg(artifact_hash)
  AND artifact.tenant_id::text = sqlc.arg(tenant_id)
  AND artifact.federated_pointer = true
  AND artifact.status = 'deleted'
  AND artifact.federated_purge_token = sqlc.arg(purge_token)::uuid
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.dvr_chapters chapter
      WHERE chapter.artifact_hash = artifact.artifact_hash
  )
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.dvr_chapters chapter
      WHERE chapter.playback_artifact_hash = artifact.artifact_hash
  )
  AND NOT EXISTS (SELECT 1 FROM foghorn.artifact_nodes node WHERE node.artifact_hash = artifact.artifact_hash AND node.is_orphaned = false)
  AND (
      EXISTS (
          SELECT 1 FROM foghorn.media_object_authority_projection authority
          WHERE authority.tenant_id = artifact.tenant_id
            AND authority.artifact_hash = artifact.artifact_hash
            AND authority.lifecycle = 'tombstone'
      ) OR NOT EXISTS (
          SELECT 1 FROM foghorn.media_object_authority_projection authority
          WHERE authority.tenant_id = artifact.tenant_id
            AND authority.artifact_hash = artifact.artifact_hash
            AND authority.lifecycle = 'active'
            AND authority.valid_until > NOW()
      )
  );

-- name: GetFencedFederatedArtifactPointerPurgeState :one
SELECT COALESCE(backend_id, '')::text AS backend_id, has_thumbnails
FROM foghorn.artifacts
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND tenant_id::text = sqlc.arg(tenant_id)
  AND federated_pointer = true
  AND status = 'deleted'
  AND federated_purge_token = sqlc.arg(purge_token)::uuid;

-- name: ListStaleUploadingVODs :many
SELECT a.artifact_hash, a.tenant_id::text,
       COALESCE(a.storage_cluster_id, '')::text AS storage_cluster_id,
       COALESCE(a.origin_cluster_id, '')::text AS origin_cluster_id,
       COALESCE(a.backend_id, '')::text AS backend_id
FROM foghorn.artifacts a
JOIN foghorn.vod_metadata v ON v.artifact_hash = a.artifact_hash
WHERE a.status = 'uploading'
  AND v.upload_expires_at IS NOT NULL
  AND v.upload_expires_at < NOW() - INTERVAL '1 hour'
LIMIT 1000;

-- name: ClaimStaleUploadingVOD :execrows
UPDATE foghorn.artifacts
SET status = 'aborting', updated_at = NOW()
WHERE artifact_hash = $1 AND tenant_id = $2 AND status = 'uploading';

-- name: PurgeStaleArtifactNodes :execrows
DELETE FROM foghorn.artifact_nodes
WHERE is_orphaned = true
  AND last_seen_at < NOW() - INTERVAL '7 days';
