-- name: RefreshDVRArtifactNodeProgress :exec
UPDATE foghorn.artifact_nodes SET last_seen_at = NOW(), is_orphaned = false, segment_count = GREATEST(COALESCE(segment_count, 0), $3), size_bytes = GREATEST(COALESCE(size_bytes, 0), $4)
WHERE artifact_hash = $1 AND node_id = $2;
-- name: GetPersistedNodeOutputs :one
SELECT COALESCE(base_url, '') AS base_url, COALESCE(outputs, '{}'::jsonb)::text AS outputs_json,
       COALESCE(playback_formats::text, '')::text AS playback_formats_json
FROM foghorn.node_outputs WHERE node_id = $1;
-- name: GetNodeComponentVersion :one
SELECT COALESCE(current_version, '') FROM foghorn.node_components WHERE node_id = $1 AND component = $2;
-- name: GetFreezeArtifactMetadata :one
SELECT stream_internal_name, origin_cluster_id, storage_cluster_id, sync_status, COALESCE(format, '') AS format FROM foghorn.artifacts
WHERE artifact_hash = $1 AND artifact_type = $2 AND tenant_id::text = $3;
-- name: NodeHoldsLiveArtifactCopy :one
SELECT EXISTS (SELECT 1 FROM foghorn.artifact_nodes an JOIN foghorn.artifacts a ON a.artifact_hash = an.artifact_hash
WHERE an.artifact_hash = $1 AND an.node_id = $2 AND a.tenant_id::text = $3 AND an.is_complete = true AND an.is_orphaned = false AND a.status<>'deleted');
-- name: ClaimFreezeAttempt :execrows
UPDATE foghorn.artifacts SET storage_location = 'freezing', sync_status = 'in_progress', sync_request_id = sqlc.narg(sync_request_id), sync_node_id = sqlc.narg(sync_node_id),
storage_cluster_id = NULLIF(sqlc.arg(storage_cluster_id)::text, ''), sync_object_key = sqlc.narg(sync_object_key), durable_backend_local = true, backend_id = sqlc.narg(backend_id), last_sync_attempt = NOW(), updated_at = NOW()
WHERE foghorn.artifacts.artifact_hash = sqlc.arg(artifact_hash) AND foghorn.artifacts.tenant_id::text = sqlc.arg(tenant_id) AND foghorn.artifacts.status = 'ready' AND EXISTS (SELECT 1 FROM foghorn.artifact_nodes an WHERE an.artifact_hash = sqlc.arg(artifact_hash) AND an.node_id = sqlc.narg(sync_node_id) AND an.is_complete = true AND an.is_orphaned = false)
AND (foghorn.artifacts.sync_status IN ('pending', 'failed', 'synced') OR (foghorn.artifacts.sync_status = 'in_progress' AND foghorn.artifacts.sync_request_id = sqlc.narg(sync_request_id) AND foghorn.artifacts.sync_node_id = sqlc.narg(sync_node_id) AND foghorn.artifacts.sync_object_key = sqlc.narg(sync_object_key) AND foghorn.artifacts.storage_cluster_id IS NOT DISTINCT FROM NULLIF(sqlc.arg(storage_cluster_id)::text, '')));
-- name: ClaimDtshAttempt :one
-- An index is claimed only for the media it was built from: media_key must be
-- the current media object key, and the attempt records it so its completion
-- publishes only while the media is unchanged. The node holds a complete copy
-- of the stored media's size (both known), or completed an index job bound to
-- the same media key and holds no copy of another size, which MistServer would
-- have read in its place.
WITH prev AS (SELECT COALESCE(sync_object_key, '') AS object_key, COALESCE(dtsh_sync_request_id, '') AS old_request FROM foghorn.artifacts WHERE artifact_hash = $1 AND tenant_id::text = $4 FOR UPDATE)
UPDATE foghorn.artifacts a SET dtsh_status = 'in_progress', dtsh_sync_request_id = $2, dtsh_sync_node_id = $3, dtsh_sync_media_key = sqlc.arg(media_key)::text, dtsh_last_attempt = NOW(), updated_at = NOW() FROM prev
WHERE a.artifact_hash = $1 AND a.tenant_id::text = $4 AND a.artifact_type IN ('clip', 'vod') AND a.status = 'ready' AND a.sync_status = 'synced' AND (COALESCE(a.dtsh_synced, false) = false OR sqlc.narg(index_version)::bigint > COALESCE(a.dtsh_version, -1))
AND sqlc.arg(media_key)::text <> '' AND COALESCE(NULLIF(a.active_object_key, ''), a.sync_object_key, '') = sqlc.arg(media_key)::text
AND (EXISTS (SELECT 1 FROM foghorn.artifact_nodes an WHERE an.artifact_hash = $1 AND an.node_id = $3 AND an.is_complete = true AND an.is_orphaned = false AND an.size_bytes = a.size_bytes)
    OR EXISTS (SELECT 1 FROM foghorn.processing_jobs pj WHERE pj.artifact_hash = $1 AND pj.tenant_id::text = $4 AND pj.processing_node_id = $3 AND pj.job_type = 'index' AND pj.status = 'completed' AND pj.completed_at > NOW() - INTERVAL '1 hour'
        AND pj.source_params->>'index_media_key' = sqlc.arg(media_key)::text
        AND NOT EXISTS (SELECT 1 FROM foghorn.artifact_nodes an WHERE an.artifact_hash = $1 AND an.node_id = $3 AND an.is_orphaned = false AND an.size_bytes IS DISTINCT FROM a.size_bytes)))
AND (a.dtsh_status IS NULL OR (a.dtsh_sync_request_id = $2 AND a.dtsh_sync_node_id = $3) OR (a.dtsh_status = 'failed' AND a.dtsh_last_attempt<NOW()-(LEAST(a.dtsh_failure_count, 20)*INTERVAL '30 seconds')) OR (a.dtsh_status = 'in_progress' AND a.dtsh_last_attempt<NOW()-INTERVAL '10 minutes'))
RETURNING prev.object_key, prev.old_request;
-- name: ClearDtshAttempt :one
UPDATE foghorn.artifacts SET dtsh_status = 'failed', dtsh_failure_count = dtsh_failure_count+1, dtsh_sync_request_id = NULL, dtsh_sync_node_id = NULL, updated_at = NOW()
WHERE artifact_hash = $1 AND dtsh_sync_request_id = $2 AND dtsh_sync_node_id = $3 AND tenant_id::text = $4 RETURNING COALESCE(sync_object_key, '');
-- name: FailDtshAttempt :one
UPDATE foghorn.artifacts SET dtsh_status = 'failed', dtsh_failure_count = dtsh_failure_count+1, sync_error = NULLIF(sqlc.arg(error_message)::text, ''), dtsh_sync_request_id = NULL, dtsh_sync_node_id = NULL, dtsh_last_attempt = NOW(), updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash) AND dtsh_sync_request_id = sqlc.narg(dtsh_sync_request_id) AND dtsh_sync_node_id = sqlc.narg(dtsh_sync_node_id) AND status NOT IN ('deleted', 'expired', 'aborted') AND tenant_id::text = sqlc.arg(tenant_id) RETURNING COALESCE(sync_object_key, '');
-- name: UpdateProcessingJobCache :execrows
WITH admitted AS (
UPDATE foghorn.processing_jobs AS job SET processes_json = $3, required_memory_bytes=GREATEST(job.memory_floor_bytes,sqlc.arg(required_memory_bytes)::bigint), memory_reserved_bytes=sqlc.arg(memory_reserved_bytes)::bigint, memory_admitted_at=NOW() AT TIME ZONE 'UTC', wait_reason=NULL, wait_started_at=NULL, memory_wait_started_at=NULL, memory_wait_ms=0, updated_at = NOW() WHERE job.job_id = $1 AND job.artifact_hash = $2 AND job.processing_node_id = $4 AND job.status IN ('dispatched', 'processing')
AND job.tenant_id::text = NULLIF(sqlc.arg(tenant_id)::text,'')
 RETURNING job.artifact_hash,job.tenant_id
)
UPDATE foghorn.artifacts AS asset
SET catalog_revision=GREATEST(asset.catalog_revision+1,4503599627370496),updated_at=NOW(),
 status=CASE WHEN asset.status='queued' THEN 'processing' ELSE asset.status END
FROM admitted
WHERE asset.artifact_hash=admitted.artifact_hash AND asset.tenant_id=admitted.tenant_id
 AND asset.status NOT IN ('failed','deleted','expired','aborted');
-- name: LockProcessingJobForCompletion :one
SELECT status, COALESCE(processing_node_id, '') AS processing_node_id, job_type FROM foghorn.processing_jobs WHERE job_id = $1
AND tenant_id::text = NULLIF(sqlc.arg(tenant_id)::text,'') FOR UPDATE;
-- name: LockProcessingArtifactForCompletion :one
SELECT a.artifact_hash, COALESCE(a.artifact_type, '')::text AS artifact_type, COALESCE(a.tenant_id::text, pj.tenant_id::text, '')::text AS tenant_id, COALESCE(a.stream_id::text, '')::text AS stream_id, COALESCE(a.stream_internal_name, '')::text AS stream_internal_name, COALESCE(a.s3_url, '')::text AS s3_url, COALESCE(a.format, '')::text AS format,
COALESCE((pj.source_params->>'source_start_unix')::bigint, 0)::bigint AS requested_start_unix, COALESCE((pj.source_params->>'source_stop_unix')::bigint, 0)::bigint AS requested_stop_unix
FROM foghorn.processing_jobs pj JOIN foghorn.artifacts a ON pj.artifact_hash = a.artifact_hash AND pj.tenant_id = a.tenant_id WHERE pj.job_id = $1 AND pj.tenant_id::text=NULLIF(sqlc.arg(tenant_id)::text,'') FOR UPDATE OF a;
-- name: MarkProcessingArtifactReady :execrows
UPDATE foghorn.artifacts SET format = sqlc.narg(format), size_bytes = sqlc.narg(size_bytes), duration_seconds = CASE WHEN sqlc.arg(duration_ms)::bigint>0 THEN (sqlc.arg(duration_ms)::bigint/1000)::int ELSE duration_seconds END,
duration_ms = CASE WHEN sqlc.arg(duration_ms)::bigint>0 THEN sqlc.arg(duration_ms)::bigint ELSE duration_ms END, tracks = CASE WHEN sqlc.arg(tracks_present)::boolean THEN sqlc.arg(tracks)::jsonb ELSE tracks END,
status = CASE WHEN artifact_type IN ('clip', 'vod') THEN 'ready' ELSE status END, sync_status = 'pending', storage_location = 'local', updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash) AND status NOT IN ('ready', 'failed', 'deleted', 'expired', 'aborted');
-- name: UpdateCompletedVODMetadata :exec
UPDATE foghorn.vod_metadata SET duration_ms = NULLIF(sqlc.narg(duration_ms)::text, '')::integer, resolution = sqlc.narg(resolution), video_codec = sqlc.narg(video_codec), audio_codec = sqlc.narg(audio_codec),
bitrate_kbps = NULLIF(sqlc.narg(bitrate_kbps)::text, '')::integer, width = NULLIF(sqlc.narg(width)::text, '')::integer, height = NULLIF(sqlc.narg(height)::text, '')::integer,
fps = NULLIF(sqlc.narg(fps)::text, '')::real, audio_channels = NULLIF(sqlc.narg(audio_channels)::text, '')::integer, audio_sample_rate = NULLIF(sqlc.narg(audio_sample_rate)::text, '')::integer,
updated_at = NOW() WHERE artifact_hash = sqlc.arg(artifact_hash);
-- name: CompleteProcessingJob :exec
-- A requeue records why the previous attempt failed; the attempt that completes supersedes it.
UPDATE foghorn.processing_jobs SET status = 'completed', progress = 100, output_metadata = sqlc.narg(output_metadata), error_message = NULL, completed_at = NOW(), updated_at = NOW() WHERE job_id = $1;
-- name: LockProcessingJobForFailure :one
SELECT pj.status, COALESCE(pj.processing_node_id, '')::text AS processing_node_id, COALESCE(a.artifact_hash, '')::text AS artifact_hash, COALESCE(a.artifact_type, '')::text AS artifact_type, COALESCE(a.tenant_id::text, pj.tenant_id::text, '')::text AS tenant_id, COALESCE(a.stream_id::text, '')::text AS stream_id, COALESCE(a.stream_internal_name, '')::text AS stream_internal_name
FROM foghorn.processing_jobs pj LEFT JOIN foghorn.artifacts a ON pj.artifact_hash = a.artifact_hash AND pj.tenant_id = a.tenant_id WHERE pj.job_id = $1
AND pj.tenant_id::text = NULLIF(sqlc.arg(tenant_id)::text,'') FOR UPDATE OF pj;
-- name: MarkProcessingJobFailed :exec
UPDATE foghorn.processing_jobs SET status = 'failed', error_message = $2, completed_at = NOW(), updated_at = NOW() WHERE job_id = $1 AND tenant_id::text=sqlc.arg(tenant_id);
-- name: MarkProcessingArtifactFailed :execrows
UPDATE foghorn.artifacts SET status = 'failed', error_message = $2, updated_at = NOW() WHERE artifact_hash = $1 AND tenant_id::text = $3 AND status NOT IN ('ready', 'failed', 'deleted', 'expired', 'aborted');
-- name: UpdateProcessingJobProgress :one
-- updated_at is the lease; progress_advanced_at moves only when the reported percentage or
-- media position increases or the node reports that the job waits for its turn, which is
-- what the stale-recovery watchdog reads. A run of
-- source stalls ends when the job gets further than any earlier attempt: progress survives
-- a requeue, so an attempt that only repeats earlier work leaves the run standing. Without
-- a source duration there is no percentage, and any media advance ends the run.
UPDATE foghorn.processing_jobs SET progress = GREATEST(progress, sqlc.arg(progress)::int), progress_last_ms = GREATEST(progress_last_ms, sqlc.arg(last_ms)::bigint),
  progress_advanced_at = CASE WHEN sqlc.arg(progress)::int > COALESCE(progress, 0) OR sqlc.arg(last_ms)::bigint > progress_last_ms OR sqlc.arg(waiting)::boolean THEN NOW() ELSE progress_advanced_at END,
  source_stalled_since = CASE WHEN sqlc.arg(progress)::int > COALESCE(progress, 0) OR (sqlc.arg(source_duration_ms)::bigint <= 0 AND sqlc.arg(last_ms)::bigint > progress_last_ms) THEN NULL ELSE source_stalled_since END,
  updated_at = NOW()
WHERE job_id = sqlc.arg(job_id) AND status IN ('dispatched', 'processing') AND processing_node_id = sqlc.arg(processing_node_id) RETURNING artifact_hash, tenant_id::text, progress, job_type;
-- name: RecordImportSourceStaged :execrows
-- A URL import has no size until its processing node stages the source. The
-- first staged report sizes the artifact; a later one (lease resend, retried
-- job) matches no row.
UPDATE foghorn.artifacts a
SET size_bytes = sqlc.arg(size_bytes)::bigint, updated_at = NOW()
FROM foghorn.vod_metadata m
WHERE a.artifact_hash = sqlc.arg(artifact_hash)
  AND a.tenant_id::text = sqlc.arg(tenant_id)::text
  AND a.artifact_type = 'vod'
  AND a.status = 'processing'
  AND a.size_bytes IS NULL
  AND m.artifact_hash = a.artifact_hash
  AND COALESCE(m.source_url, '') <> '';
-- name: GetProcessingArtifactLifecycle :one
SELECT COALESCE(artifact_type, '')::text AS artifact_type, COALESCE(stream_id::text, '')::text AS stream_id, COALESCE(stream_internal_name, '')::text AS stream_internal_name FROM foghorn.artifacts WHERE artifact_hash = $1;
-- name: UpdateChapterFinalizeProgress :one
UPDATE foghorn.dvr_chapters c SET finalize_started_at = NOW() FROM foghorn.artifacts a
WHERE c.chapter_id = sqlc.arg(chapter_id)
  AND c.playback_artifact_hash = a.artifact_hash
  AND c.state = 'finalizing'
  AND c.finalize_node_id = sqlc.arg(finalize_node_id)
  AND c.finalize_attempts = sqlc.arg(expected_attempt)
RETURNING c.playback_artifact_hash, a.tenant_id::text;
-- name: GetArtifactDtshSyncTarget :one
SELECT sync_object_key, COALESCE(size_bytes, 0)::bigint AS size_bytes FROM foghorn.artifacts WHERE artifact_hash = $1 AND tenant_id::text = $2;
-- name: DtshSyncedForArtifact :one
SELECT COALESCE(dtsh_synced, false) FROM foghorn.artifacts WHERE artifact_hash = $1;
-- name: ThumbnailResourceProducedByNode :one
SELECT EXISTS (SELECT 1 FROM foghorn.artifact_nodes an JOIN foghorn.artifacts a ON a.artifact_hash = an.artifact_hash WHERE an.artifact_hash = $1 AND an.node_id = $2 AND an.is_complete = true AND an.is_orphaned = false AND a.tenant_id::text = $3)
OR EXISTS (SELECT 1 FROM foghorn.processing_jobs WHERE artifact_hash = $1 AND processing_node_id = $2 AND tenant_id::text = $3 AND status IN ('dispatched', 'processing'))
OR EXISTS (SELECT 1 FROM foghorn.dvr_chapters c JOIN foghorn.artifacts a ON a.artifact_hash = c.playback_artifact_hash WHERE c.playback_artifact_hash = $1 AND c.finalize_node_id = $2 AND c.state = 'finalizing' AND a.tenant_id::text = $3);
-- name: ResolveThumbnailVODArtifact :one
SELECT artifact_hash, tenant_id::text, origin_cluster_id AS cluster_id FROM foghorn.artifacts WHERE internal_name = $1;
-- name: ResolveThumbnailProcessingArtifact :one
SELECT tenant_id::text, COALESCE(origin_cluster_id, '')::text AS cluster_id, artifact_type FROM foghorn.artifacts WHERE artifact_hash = $1 AND artifact_type IN ('clip', 'vod', 'dvr');
-- name: GetArtifactThumbnailMarkContext :one
SELECT tenant_id::text, artifact_type, storage_cluster_id, origin_cluster_id, COALESCE(has_thumbnails, false) FROM foghorn.artifacts WHERE artifact_hash = $1;
-- name: MarkArtifactThumbnailPresent :exec
UPDATE foghorn.artifacts SET has_thumbnails = true, updated_at = NOW() WHERE artifact_hash = $1 AND has_thumbnails IS DISTINCT FROM true;
-- name: BackfillArtifactOriginCluster :exec
UPDATE foghorn.artifacts SET origin_cluster_id = $2, updated_at = NOW() WHERE artifact_hash = $1 AND origin_cluster_id IS NULL;
-- name: GetSyncCompletionAttempt :one
SELECT COALESCE(artifact_type, '')::text AS artifact_type, COALESCE(stream_internal_name, '')::text AS stream_internal_name, COALESCE(format, '')::text AS format,
COALESCE(tenant_id::text, '')::text AS tenant_id, COALESCE(stream_id::text, '')::text AS stream_id, COALESCE(sync_object_key, '')::text AS sync_object_key,
COALESCE(sync_status, '')::text AS sync_status, COALESCE(active_object_key, '')::text AS active_object_key, COALESCE(active_dtsh_key, '')::text AS active_dtsh_key,
COALESCE(s3_url, '')::text AS s3_url, COALESCE(dtsh_sync_request_id, '')::text AS dtsh_sync_request_id,
COALESCE(dtsh_sync_media_key, '')::text AS dtsh_sync_media_key, COALESCE(NULLIF(active_object_key, ''), sync_object_key, '')::text AS media_key,
COALESCE((SELECT v.s3_key FROM foghorn.vod_metadata v WHERE v.artifact_hash = artifacts.artifact_hash AND artifacts.artifact_type = 'vod'), '')::text AS vod_key
FROM foghorn.artifacts WHERE artifacts.artifact_hash = $1 AND artifacts.tenant_id::text = $2 AND ((sync_request_id = $3 AND sync_node_id = $4) OR (dtsh_sync_request_id = $3 AND dtsh_sync_node_id = $4));
-- name: CompleteMainArtifactSync :execrows
UPDATE foghorn.artifacts SET storage_location = 'local', sync_status = 'synced', s3_url = COALESCE(NULLIF(sqlc.arg(s3_url)::text, ''), s3_url), active_object_key = COALESCE(NULLIF(sqlc.arg(active_object_key)::text, ''), active_object_key), dtsh_synced = sqlc.narg(dtsh_synced), dtsh_version = CASE WHEN sqlc.narg(dtsh_synced) THEN sqlc.narg(index_version)::bigint ELSE NULL END,
active_dtsh_key = CASE WHEN sqlc.narg(dtsh_synced) THEN NULLIF(sqlc.arg(active_dtsh_key)::text, '') ELSE NULL END,
dtsh_media_key = CASE WHEN sqlc.narg(dtsh_synced) THEN COALESCE(NULLIF(sqlc.arg(active_object_key)::text, ''), NULLIF(active_object_key, ''), sync_object_key) ELSE NULL END, dtsh_status = CASE WHEN sqlc.narg(dtsh_synced) THEN NULL ELSE dtsh_status END,
dtsh_sync_request_id = CASE WHEN sqlc.narg(dtsh_synced) THEN NULL ELSE dtsh_sync_request_id END, dtsh_sync_node_id = CASE WHEN sqlc.narg(dtsh_synced) THEN NULL ELSE dtsh_sync_node_id END,
dtsh_failure_count = CASE WHEN sqlc.narg(dtsh_synced) THEN 0 ELSE dtsh_failure_count END, size_bytes = COALESCE(NULLIF(sqlc.arg(size_bytes)::bigint, 0), size_bytes), last_sync_attempt = NOW(), sync_error = NULL,
sync_request_id = NULL, sync_node_id = NULL, updated_at = NOW() WHERE artifact_hash = sqlc.arg(artifact_hash) AND tenant_id::text = sqlc.arg(tenant_id) AND status NOT IN ('deleted', 'expired', 'aborted')
AND sync_status = 'in_progress' AND sync_request_id = sqlc.narg(sync_request_id) AND sync_node_id = sqlc.narg(sync_node_id) AND (sqlc.arg(sync_object_key)::text = '' OR sync_object_key = sqlc.arg(sync_object_key)::text);
-- name: CompleteIncrementalDtshSync :execrows
-- The index describes the media its attempt was claimed for; it is published
-- only while that media is still the current one.
UPDATE foghorn.artifacts SET dtsh_synced = true, dtsh_version = sqlc.narg(index_version)::bigint, dtsh_status = NULL, dtsh_failure_count = 0, active_dtsh_key = COALESCE(NULLIF(sqlc.arg(active_dtsh_key)::text, ''), active_dtsh_key), dtsh_sync_request_id = NULL, dtsh_sync_node_id = NULL, dtsh_media_key = dtsh_sync_media_key, dtsh_sync_media_key = NULL, updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash) AND sync_status = 'synced' AND (COALESCE(dtsh_synced, false) = false OR sqlc.narg(index_version)::bigint > COALESCE(dtsh_version, -1)) AND status NOT IN ('deleted', 'expired', 'aborted') AND dtsh_sync_request_id = sqlc.narg(dtsh_sync_request_id) AND dtsh_sync_node_id = sqlc.narg(dtsh_sync_node_id) AND tenant_id::text = sqlc.arg(tenant_id)
AND COALESCE(dtsh_sync_media_key, '') <> '' AND COALESCE(NULLIF(active_object_key, ''), sync_object_key, '') = dtsh_sync_media_key;
-- name: UpsertSyncedVODObjectKey :exec
INSERT INTO foghorn.vod_metadata(artifact_hash, s3_key, filename) VALUES($1, $2, $3) ON CONFLICT(artifact_hash) DO UPDATE SET s3_key = EXCLUDED.s3_key;
-- name: LockSyncFailureAttempt :one
SELECT COALESCE(tenant_id::text, '')::text AS tenant_id, COALESCE(sync_object_key, '')::text AS sync_object_key FROM foghorn.artifacts
WHERE artifact_hash = $1 AND tenant_id::text = $4 AND status NOT IN ('deleted', 'expired', 'aborted') AND sync_status = 'in_progress' AND sync_request_id = $2 AND sync_node_id = $3 FOR UPDATE;
-- name: CountOtherCompleteArtifactCopies :one
SELECT count(*) FROM foghorn.artifact_nodes WHERE artifact_hash = $1 AND node_id<>$2 AND is_orphaned = false AND is_complete = true;
-- name: FailMainArtifactSync :exec
UPDATE foghorn.artifacts SET storage_location = 'local', sync_status = sqlc.arg(sync_status)::text, status = CASE WHEN sqlc.arg(sync_status)::text = 'lost_local' THEN 'failed' ELSE status END,
sync_error = NULLIF(sqlc.arg(error_message)::text, ''), last_sync_attempt = NOW(), failure_count = CASE WHEN sqlc.arg(sync_status)::text = 'failed' THEN failure_count+1 ELSE failure_count END,
sync_request_id = NULL, sync_node_id = NULL, updated_at = NOW() WHERE artifact_hash = sqlc.arg(artifact_hash) AND tenant_id::text = sqlc.arg(tenant_id);
-- name: GetArtifactCatalogDurationMs :one
-- The catalog duration of an artifact's stored media, 0 when unknown.
SELECT COALESCE(duration_ms, 0)::bigint FROM foghorn.artifacts WHERE artifact_hash = $1 AND tenant_id::text = $2;
