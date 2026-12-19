-- name: GetChapterDownloadSpan :one
SELECT ch.start_ms, ch.end_ms, ch.actual_media_start_ms, ch.actual_media_end_ms
FROM foghorn.dvr_chapters ch
JOIN foghorn.artifacts a ON a.artifact_hash = ch.playback_artifact_hash
WHERE ch.playback_artifact_hash = sqlc.arg(artifact_hash)::text
  AND a.tenant_id = sqlc.arg(tenant_id)::uuid
LIMIT 1;
