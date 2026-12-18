-- name: LockChapterParentRecording :exec
-- Locks the chapter's parent recording before the chapter and its playback
-- artifact. The chapter's domain event advances the parent's revision, and the
-- recording-delete cascade also locks the parent before its chapter artifacts.
SELECT p.artifact_hash
FROM foghorn.artifacts p
JOIN foghorn.dvr_chapters c ON c.artifact_hash = p.artifact_hash
WHERE c.chapter_id = $1
FOR UPDATE OF p;

-- name: LockChapterFinalizeArtifact :one
SELECT c.state, COALESCE(c.playback_artifact_hash, '')::text AS playback_artifact_hash,
       a.tenant_id::text AS tenant_id, a.status AS artifact_status,
       COALESCE(p.status, '')::text AS parent_status,
       COALESCE(c.finalize_node_id, '')::text AS finalize_node_id,
       c.finalize_attempts
FROM foghorn.dvr_chapters c
JOIN foghorn.artifacts a ON a.artifact_hash = c.playback_artifact_hash
LEFT JOIN foghorn.artifacts p ON p.artifact_hash = c.artifact_hash AND p.artifact_type = 'dvr'
WHERE c.chapter_id = $1
FOR UPDATE OF c, a;

-- name: FinalizeChapterPlaybackArtifact :execrows
UPDATE foghorn.artifacts
SET status = 'ready', format = 'mkv',
    federated_pointer = false,
    size_bytes = NULLIF(sqlc.arg(size_bytes)::bigint, 0),
    tracks = CASE WHEN sqlc.arg(tracks_present)::boolean THEN sqlc.arg(tracks_json)::text::jsonb ELSE tracks END,
    duration_ms = CASE WHEN sqlc.arg(duration_ms)::bigint > 0 THEN sqlc.arg(duration_ms)::bigint ELSE duration_ms END,
    duration_seconds = CASE WHEN sqlc.arg(duration_ms)::bigint > 0 THEN (sqlc.arg(duration_ms)::bigint / 1000)::int ELSE duration_seconds END,
    sync_status = 'pending', storage_location = 'local', updated_at = NOW(),
    -- A chapter finalized again replaces its .mkv while the previous
    -- version's freeze or .dtsh sync may still run. The new version
    -- supersedes those attempts: their completions no longer match an
    -- outstanding attempt and change nothing, and the new version freezes
    -- next.
    sync_request_id = NULL, sync_node_id = NULL,
    dtsh_sync_request_id = NULL, dtsh_sync_node_id = NULL,
    -- The stored .dtsh indexes the previous version and is synced again
    -- from the new one.
    dtsh_synced = CASE WHEN status = 'ready' THEN false ELSE dtsh_synced END,
    dtsh_version = CASE WHEN status = 'ready' THEN NULL ELSE dtsh_version END,
    dtsh_status = CASE WHEN status = 'ready' THEN NULL ELSE dtsh_status END,
    dtsh_failure_count = CASE WHEN status = 'ready' THEN 0 ELSE dtsh_failure_count END,
    active_dtsh_key = CASE WHEN status = 'ready' THEN NULL ELSE active_dtsh_key END
WHERE artifact_hash = sqlc.arg(artifact_hash) AND status IN ('finalizing', 'ready');

-- name: SetChapterParentRecordingTracks :exec
-- A recording has no media file of its own; its catalog tracks are those of
-- its most recently finalized chapter.
UPDATE foghorn.artifacts p
SET tracks = sqlc.arg(tracks_json)::text::jsonb, updated_at = NOW()
FROM foghorn.dvr_chapters c
WHERE c.chapter_id = sqlc.arg(chapter_id)
  AND p.artifact_hash = c.artifact_hash
  AND p.artifact_type = 'dvr'
  AND p.tenant_id::text = sqlc.arg(tenant_id)::text
  AND p.tracks IS DISTINCT FROM sqlc.arg(tracks_json)::text::jsonb;

-- name: GetChapterArtifactLifecycleIdentity :one
SELECT c.playback_artifact_hash, a.tenant_id::text AS tenant_id
FROM foghorn.dvr_chapters c
JOIN foghorn.artifacts a ON a.artifact_hash = c.playback_artifact_hash
WHERE c.chapter_id = $1;

-- replayable_chapters counts the recording's chapters that have been
-- finalized, including this one once it is marked.
-- name: GetChapterRecordingContext :one
SELECT c.artifact_hash AS recording_hash, COALESCE(p.stream_id::text, '')::text AS stream_id,
       COALESCE(p.tenant_id::text, '')::text AS tenant_id,
       c.start_ms, c.end_ms, COALESCE(c.playback_id, '')::text AS playback_id,
       (SELECT count(*) FROM foghorn.dvr_chapters o
         WHERE o.artifact_hash = c.artifact_hash
           AND o.state IN ('finalized', 'frozen', 'reclaimed'))::bigint AS replayable_chapters
FROM foghorn.dvr_chapters c
JOIN foghorn.artifacts p ON p.artifact_hash = c.artifact_hash
WHERE c.chapter_id = $1;

-- name: UpsertChapterVodMetadata :exec
INSERT INTO foghorn.vod_metadata (
    artifact_hash, duration_ms, resolution, video_codec, audio_codec,
    bitrate_kbps, width, height, fps, audio_channels, audio_sample_rate, updated_at
) VALUES (
    sqlc.arg(artifact_hash),
    sqlc.narg(duration_ms)::text::integer, sqlc.narg(resolution)::text,
    sqlc.narg(video_codec)::text, sqlc.narg(audio_codec)::text,
    sqlc.narg(bitrate_kbps)::text::integer, sqlc.narg(width)::text::integer,
    sqlc.narg(height)::text::integer, sqlc.narg(fps)::text::real,
    sqlc.narg(audio_channels)::text::integer, sqlc.narg(audio_sample_rate)::text::integer, NOW()
)
ON CONFLICT (artifact_hash) DO UPDATE SET
    duration_ms = COALESCE(EXCLUDED.duration_ms, foghorn.vod_metadata.duration_ms),
    resolution = COALESCE(EXCLUDED.resolution, foghorn.vod_metadata.resolution),
    video_codec = COALESCE(EXCLUDED.video_codec, foghorn.vod_metadata.video_codec),
    audio_codec = COALESCE(EXCLUDED.audio_codec, foghorn.vod_metadata.audio_codec),
    bitrate_kbps = COALESCE(EXCLUDED.bitrate_kbps, foghorn.vod_metadata.bitrate_kbps),
    width = COALESCE(EXCLUDED.width, foghorn.vod_metadata.width),
    height = COALESCE(EXCLUDED.height, foghorn.vod_metadata.height),
    fps = COALESCE(EXCLUDED.fps, foghorn.vod_metadata.fps),
    audio_channels = COALESCE(EXCLUDED.audio_channels, foghorn.vod_metadata.audio_channels),
    audio_sample_rate = COALESCE(EXCLUDED.audio_sample_rate, foghorn.vod_metadata.audio_sample_rate),
    updated_at = NOW();

-- name: GetChapterArtifactResolution :one
SELECT origin_type, origin_id, tenant_id::text AS tenant_id,
       COALESCE(internal_name, '')::text AS internal_name,
       (status NOT IN ('deleted', 'failed'))::boolean AS playable,
       (status = 'ready')::boolean AS ready
FROM foghorn.artifacts
WHERE artifact_hash = $1;

-- name: GetPlayableChapterArtifactResolution :one
SELECT origin_type, origin_id, tenant_id::text AS tenant_id,
       COALESCE(internal_name, '')::text AS internal_name,
       (status = 'ready')::boolean AS ready
FROM foghorn.artifacts
WHERE artifact_hash = $1 AND status NOT IN ('deleted', 'failed');

-- name: GetChapterArtifactRouting :one
SELECT origin_type, origin_id, tenant_id::text AS tenant_id,
       COALESCE(origin_cluster_id, '')::text AS origin_cluster_id
FROM foghorn.artifacts
WHERE artifact_hash = $1 AND status NOT IN ('deleted', 'failed');
