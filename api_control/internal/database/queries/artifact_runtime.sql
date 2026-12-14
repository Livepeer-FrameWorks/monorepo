-- name: ArtifactIdentifierExists :one
SELECT EXISTS (
    SELECT 1 FROM commodore.streams s
    WHERE s.internal_name = $1 OR lower(s.playback_id::text) = lower($1::text)
    UNION ALL
    SELECT 1 FROM commodore.clips c
    WHERE c.internal_name = $1 OR lower(c.playback_id::text) = lower($1::text) OR c.clip_hash = $1
    UNION ALL
    SELECT 1 FROM commodore.dvr_recordings d
    WHERE d.internal_name = $1 OR lower(d.playback_id::text) = lower($1::text) OR d.dvr_hash = $1
    UNION ALL
    SELECT 1 FROM commodore.vod_assets v
    WHERE v.internal_name = $1 OR lower(v.playback_id::text) = lower($1::text) OR v.vod_hash = $1
);

-- name: GetClipSourceStream :one
SELECT internal_name, active_ingest_cluster_id, active_ingest_cluster_updated_at,
       requires_auth, COALESCE(playback_policy::text, '')::text AS playback_policy,
       playback_webhook_secret_enc
FROM commodore.streams
WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL;

-- name: ListClipChapterOriginClusters :many
-- The origin cells of the stream's recordings whose capture window can hold
-- the range. A recording without projected capture times stays a candidate.
SELECT DISTINCT origin_cluster_id::text AS origin_cluster_id
FROM commodore.dvr_recordings
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
  AND stream_id = sqlc.arg(stream_id)::uuid
  AND COALESCE(origin_cluster_id, '') <> ''
  AND (started_at IS NULL OR started_at <= sqlc.arg(range_end)::timestamptz)
  AND (ended_at IS NULL OR ended_at >= sqlc.arg(range_start)::timestamptz)
ORDER BY origin_cluster_id
LIMIT sqlc.arg(max_origins)::int;

-- name: ClipChapterRegisteredAtOrigin :one
-- A chapter qualifies as a clip source only when it is registered under a
-- recording of this tenant's stream that originates on the queried cell.
SELECT EXISTS (
    SELECT 1
    FROM commodore.dvr_recordings d
    JOIN commodore.dvr_chapter_playback cp
      ON cp.tenant_id = d.tenant_id AND cp.dvr_hash = d.dvr_hash
    WHERE d.tenant_id = sqlc.arg(tenant_id)::uuid
      AND d.stream_id = sqlc.arg(stream_id)::uuid
      AND d.dvr_hash = sqlc.arg(dvr_hash)::text
      AND d.origin_cluster_id = sqlc.arg(origin_cluster_id)::text
      AND cp.artifact_hash = sqlc.arg(chapter_artifact_hash)::text
)::boolean AS registered;

-- name: GetClipRegistry :one
SELECT c.id, c.clip_hash, c.playback_id, c.stream_id::text, c.title, c.description,
       c.start_time, c.duration, c.clip_mode,
       COALESCE(c.requested_params::text, '')::text AS requested_params,
       c.size_bytes, c.retention_until, COALESCE(c.retention_source, '')::text AS retention_source,
       c.created_at, c.updated_at,
       COALESCE(c.thumbnail_serving_cluster_id, c.storage_cluster_id, c.origin_cluster_id, '')::text AS thumbnail_cluster,
       c.has_thumbnails,
       CASE WHEN c.retention_until IS NOT NULL AND c.retention_until <= NOW() THEN 'expired'
            WHEN c.lifecycle_status IN ('failed', 'aborted') OR c.sync_status IN ('failed', 'lost_local') THEN 'failed'
            WHEN c.lifecycle_status IN ('requested', 'queued', 'starting', 'recording', 'stopping', 'finalizing', 'uploading', 'processing') THEN 'processing'
            WHEN c.lifecycle_status IN ('ready', 'completed', 'completed_partial') OR COALESCE(c.is_synced, false) THEN 'ready'
            ELSE 'processing' END::text AS status,
       c.error_message, c.storage_location, c.sync_status, c.is_synced, c.is_finalized,
       COALESCE(c.storage_cluster_id, c.origin_cluster_id, '')::text AS storage_cluster_id,c.processing_wait_reason
FROM commodore.clips c
WHERE c.tenant_id = $1 AND c.clip_hash = $2;

-- name: GetClipDeletionRoute :one
SELECT stream_id::text, origin_cluster_id
FROM commodore.clips
WHERE clip_hash = $1 AND tenant_id = $2;

-- name: GetDVRDeletionRoute :one
SELECT stream_id::text, origin_cluster_id
FROM commodore.dvr_recordings
WHERE dvr_hash = $1 AND tenant_id = $2;

-- name: GetStreamDisplayMetadata :one
SELECT title, description
FROM commodore.streams
WHERE id = $1 AND tenant_id = $2;

-- name: NormalizeArtifactPlaybackID :one
SELECT playback_id::text
FROM (
    SELECT playback_id FROM commodore.clips WHERE clip_hash = $1
    UNION ALL
    SELECT playback_id FROM commodore.vod_assets WHERE vod_hash = $1
    UNION ALL
    SELECT playback_id FROM commodore.dvr_recordings WHERE dvr_hash = $1
) resolved
WHERE playback_id IS NOT NULL AND playback_id != ''
LIMIT 1;
