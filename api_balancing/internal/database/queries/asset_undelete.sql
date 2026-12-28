-- name: GetUndeleteCandidate :one
SELECT a.artifact_hash, a.artifact_type, COALESCE(a.origin_type, '')::text AS origin_type, COALESCE(a.origin_id, '')::text AS origin_id,
       COALESCE(a.status, '')::text AS status, COALESCE(a.error_message, '')::text AS error_message, COALESCE(a.deletion_cause, '')::text AS deletion_cause,
       COALESCE(a.stream_internal_name, '')::text AS stream_internal_name, COALESCE(a.stream_id::text, '')::text AS stream_id,
       COALESCE(a.internal_name, '')::text AS internal_name, COALESCE(a.user_id::text, '')::text AS user_id,
       COALESCE(a.origin_cluster_id, '')::text AS origin_cluster_id, COALESCE(a.storage_cluster_id, '')::text AS storage_cluster_id,
       COALESCE(a.backend_id, '')::text AS backend_id, a.size_bytes, a.retention_until, a.started_at, a.ended_at, a.created_at, a.updated_at,
       COALESCE(a.duration_ms, a.duration_seconds::bigint * 1000, 0)::bigint AS duration_ms,
       COALESCE(a.active_object_key, '')::text AS active_object_key, COALESCE(a.active_dtsh_key, '')::text AS active_dtsh_key,
       COALESCE(v.s3_key, '')::text AS vod_key, COALESCE(v.title, '')::text AS title, COALESCE(v.description, '')::text AS description,
       COALESCE(v.filename, '')::text AS filename, COALESCE(v.content_type, '')::text AS content_type
FROM foghorn.artifacts a
LEFT JOIN foghorn.vod_metadata v ON v.artifact_hash = a.artifact_hash
WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid AND a.artifact_hash = sqlc.arg(artifact_hash) AND a.federated_pointer = false;

-- name: ListDeletedChaptersOfStream :many
-- Every deleted chapter of the recording's stream; the caller proves which ones
-- belong to the recording.
SELECT a.artifact_hash, COALESCE(a.origin_id, '')::text AS chapter_id, COALESCE(a.deletion_cause, '')::text AS deletion_cause,
       COALESCE(a.internal_name, '')::text AS internal_name, COALESCE(a.user_id::text, '')::text AS user_id,
       COALESCE(a.storage_cluster_id, '')::text AS storage_cluster_id, COALESCE(a.backend_id, '')::text AS backend_id,
       a.size_bytes, a.created_at, a.updated_at, COALESCE(a.duration_ms, 0)::bigint AS duration_ms,
       COALESCE(a.active_object_key, '')::text AS active_object_key, COALESCE(a.active_dtsh_key, '')::text AS active_dtsh_key
FROM foghorn.artifacts a
WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid AND a.stream_internal_name = sqlc.arg(stream_internal_name)::text
  AND a.origin_type = 'dvr_chapter' AND a.status = 'deleted' AND a.federated_pointer = false
ORDER BY a.artifact_hash
LIMIT 20000;

-- name: ListRecordingsOfStream :many
SELECT artifact_hash, COALESCE(status, '')::text AS status, ended_at, retention_until, COALESCE(deletion_cause, '')::text AS deletion_cause FROM foghorn.artifacts
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND stream_internal_name = sqlc.arg(stream_internal_name)::text
  AND artifact_type = 'dvr' AND federated_pointer = false
ORDER BY artifact_hash
LIMIT 20000;

-- name: ListReplacedArtifactIDs :many
-- The catalog IDs deleted artifacts had, from the signed authority this cell holds.
SELECT artifact_hash::text AS artifact_hash, artifact_id::text AS artifact_id
FROM foghorn.media_object_authority_projection
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND object_kind = 'artifact' AND artifact_hash = ANY(sqlc.arg(artifact_hashes)::text[])
ORDER BY artifact_hash, updated_at;

-- name: UndeleteArtifact :one
-- Undoes a deletion by retention, only while it is still the one that was
-- checked. An operator hold is left as it is. A clip or upload whose processing
-- failed is failed again, with its original.
UPDATE foghorn.artifacts a
SET status = CASE
        WHEN a.artifact_type <> 'dvr' AND COALESCE(a.error_message, '') <> '' THEN 'failed'
        WHEN a.artifact_type <> 'dvr' THEN 'ready'
        WHEN COALESCE(a.error_message, '') = 'recording_source_handoff_interrupted'
          OR EXISTS (SELECT 1 FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash
                     AND s.status IN ('lost_local', 'pending', 'failed_upload')) THEN 'completed_partial'
        ELSE 'completed' END,
    retention_until = sqlc.narg(retention_until), deletion_cause = NULL, purge_verdict = NULL,
    dtsh_synced = CASE WHEN sqlc.arg(index_missing)::boolean THEN FALSE ELSE a.dtsh_synced END,
    updated_at = NOW()
WHERE a.artifact_hash = sqlc.arg(artifact_hash) AND a.tenant_id = sqlc.arg(tenant_id)::uuid AND a.federated_pointer = false
  AND a.status = 'deleted' AND a.deletion_cause = 'retention' AND a.updated_at = sqlc.arg(deleted_at)::timestamp
  AND NOT EXISTS (SELECT 1 FROM foghorn.tenant_erasures erasure WHERE erasure.tenant_id = a.tenant_id)
RETURNING a.status::text AS status;

-- name: RebuildDVRChapter :exec
-- A chapter owns the segments that start in its range. The reclaimed ones are in
-- its finalized media; the others are recorded as left out of it, so the reclaim
-- sweep keeps them.
INSERT INTO foghorn.dvr_chapters (
    chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, is_current, state,
    playback_artifact_hash, playback_id, frozen_at, segment_count, has_gaps,
    actual_media_start_ms, actual_media_end_ms, source_max_sequence, source_omitted_sequences
)
SELECT sqlc.arg(chapter_id)::text, sqlc.arg(artifact_hash)::text, sqlc.arg(mode)::text, sqlc.arg(interval_seconds)::integer,
       sqlc.arg(start_ms)::bigint, sqlc.arg(end_ms)::bigint, FALSE, 'reclaimed',
       sqlc.arg(playback_artifact_hash)::text, sqlc.arg(playback_id)::text, NOW(),
       COUNT(*) FILTER (WHERE s.status = 'reclaimed')::integer,
       COUNT(*) FILTER (WHERE s.status <> 'reclaimed') > 0,
       MIN(s.media_start_ms) FILTER (WHERE s.status = 'reclaimed'), MAX(s.media_end_ms) FILTER (WHERE s.status = 'reclaimed'),
       MAX(s.sequence) FILTER (WHERE s.status = 'reclaimed'),
       COALESCE(ARRAY_AGG(s.sequence ORDER BY s.sequence) FILTER (WHERE s.status <> 'reclaimed'), '{}')
FROM foghorn.artifacts parent
LEFT JOIN foghorn.dvr_segments s ON s.artifact_hash = parent.artifact_hash
     AND s.media_start_ms >= sqlc.arg(start_ms)::bigint AND s.media_start_ms < sqlc.arg(end_ms)::bigint
WHERE parent.artifact_hash = sqlc.arg(artifact_hash)::text AND parent.tenant_id = sqlc.arg(tenant_id)::uuid AND parent.artifact_type = 'dvr'
GROUP BY parent.artifact_hash
ON CONFLICT (chapter_id) DO NOTHING;

-- name: GetDVRRecordedMediaEnd :one
SELECT COALESCE(MAX(media_end_ms), 0)::bigint AS media_end_ms, COALESCE(MAX(media_start_ms), 0)::bigint AS last_start_ms
FROM foghorn.dvr_segments WHERE artifact_hash = $1;
