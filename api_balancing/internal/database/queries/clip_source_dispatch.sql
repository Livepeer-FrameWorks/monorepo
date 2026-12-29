-- name: GetDVRWindowSeconds :one
SELECT dvr_window_seconds
FROM foghorn.artifacts
WHERE artifact_hash = sqlc.arg(artifact_hash);

-- name: ListDVRCoverageSegments :many
SELECT GREATEST(media_start_ms, sqlc.arg(lower_bound)::bigint)::bigint AS seg_start,
       LEAST(media_end_ms, sqlc.arg(end_ms)::bigint)::bigint AS seg_end
FROM foghorn.dvr_segments
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND status NOT IN ('reclaimed', 'deleted_local', 'lost_local')
  AND media_end_ms > sqlc.arg(lower_bound)::bigint
  AND media_start_ms < sqlc.arg(end_ms)::bigint
ORDER BY media_start_ms, media_end_ms;

-- name: FindLatestDVRForStream :one
SELECT artifact_hash,
       COALESCE(internal_name, '')::text AS internal_name,
       COALESCE(EXTRACT(EPOCH FROM started_at) * 1000, 0)::bigint AS started_at_ms,
       status
FROM foghorn.artifacts
WHERE artifact_type = 'dvr'
  AND stream_internal_name = sqlc.arg(stream_internal_name)
  AND tenant_id = sqlc.arg(tenant_id)::uuid
ORDER BY started_at DESC NULLS LAST
LIMIT 1;

-- name: ListActiveDVRRecordingNodes :many
SELECT node_id
FROM foghorn.artifact_nodes
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND is_orphaned = false;

-- name: ListDVRChapterOverlaps :many
-- The playable chapters of the stream overlapping the clip range, largest
-- overlap first: finalized, frozen or reclaimed, or closed again while the
-- previous version of their playback artifact serves. A chapter that is
-- finalizing is left out: its row describes the attempt in flight, not the
-- served version, and that version is replaced when the attempt completes.
-- Each row carries the media ranges inside the overlap that the served version
-- lacks: segments the dispatch left out or recorded after it, and the parent
-- DVR the chapter belongs to. While an operator restore replaced the served
-- media without a recorded provenance (foghorn.dvr_chapter_unrecorded_restore_ms),
-- the chapter's columns describe the version before it: the served media is
-- taken to run from the chapter's media start for the duration the restore
-- published, and no hole is known in it.
SELECT COALESCE(c.playback_artifact_hash, '')::text AS playback_artifact_hash,
       GREATEST(COALESCE(c.actual_media_start_ms, c.start_ms), sqlc.arg(clip_start_ms)::bigint)::bigint AS overlap_start,
       LEAST(m.end_ms, sqlc.arg(clip_end_ms)::bigint)::bigint AS overlap_end,
       COALESCE(c.actual_media_start_ms, 0)::bigint AS media_start_ms,
       COALESCE(l.starts, '{}')::bigint[] AS lacking_starts,
       COALESCE(l.ends, '{}')::bigint[] AS lacking_ends,
       a.artifact_hash AS dvr_artifact_hash
FROM foghorn.dvr_chapters c
JOIN foghorn.artifacts a ON a.artifact_hash = c.artifact_hash
CROSS JOIN LATERAL (SELECT foghorn.dvr_chapter_unrecorded_restore_ms(c.chapter_id) AS restored_ms) u
CROSS JOIN LATERAL (
    SELECT CASE WHEN u.restored_ms > 0 THEN COALESCE(c.actual_media_start_ms, c.start_ms) + u.restored_ms
                ELSE COALESCE(c.actual_media_end_ms, c.end_ms) END AS end_ms
) m
LEFT JOIN LATERAL (
    SELECT array_agg(s.media_start_ms ORDER BY s.media_start_ms) AS starts,
           array_agg(s.media_end_ms ORDER BY s.media_start_ms) AS ends
    FROM foghorn.dvr_segments s
    WHERE s.artifact_hash = c.artifact_hash AND u.restored_ms IS NULL
      AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
      AND s.media_end_ms > sqlc.arg(clip_start_ms)::bigint AND s.media_start_ms < sqlc.arg(clip_end_ms)::bigint
      AND (s.sequence = ANY(c.source_omitted_sequences)
        OR s.sequence > COALESCE(c.source_max_sequence, s.sequence))
) l ON true
WHERE a.artifact_type = 'dvr'
  AND a.stream_internal_name = sqlc.arg(stream_internal_name)
  AND a.tenant_id = sqlc.arg(tenant_id)::uuid
  AND c.playback_artifact_hash IS NOT NULL
  AND (c.state IN ('finalized', 'frozen', 'reclaimed')
    OR (c.state = 'closed' AND EXISTS (
          SELECT 1 FROM foghorn.artifacts v
          WHERE v.artifact_hash = c.playback_artifact_hash AND v.status = 'ready')))
  AND m.end_ms > sqlc.arg(clip_start_ms)::bigint
  AND COALESCE(c.actual_media_start_ms, c.start_ms) < sqlc.arg(clip_end_ms)::bigint
ORDER BY (LEAST(m.end_ms, sqlc.arg(clip_end_ms)::bigint)
        - GREATEST(COALESCE(c.actual_media_start_ms, c.start_ms), sqlc.arg(clip_start_ms)::bigint)) DESC
LIMIT 16;
