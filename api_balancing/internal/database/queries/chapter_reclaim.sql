-- name: ListFinalizedChaptersMissingDTSH :many
-- A node copy of another size is a previous version of the chapter, whose
-- index describes other bytes; it is never asked for the index.
SELECT c.playback_artifact_hash, COALESCE(an.node_id, '')::text AS node_id
FROM foghorn.dvr_chapters AS c
JOIN foghorn.artifacts AS a ON a.artifact_hash = c.playback_artifact_hash
LEFT JOIN foghorn.artifact_nodes AS an
  ON an.artifact_hash = c.playback_artifact_hash
 AND an.is_orphaned = false
 AND (a.size_bytes IS NULL OR an.size_bytes = a.size_bytes)
WHERE c.state = 'finalized'
  AND c.finalize_started_at IS NOT NULL
  AND c.finalize_started_at < NOW() - INTERVAL '5 minutes'
  AND a.origin_type = 'dvr_chapter'
  AND COALESCE(a.dtsh_synced, false) = false
LIMIT 50;

-- name: ListReclaimableDVRSegments :many
-- The segments overlapping the range in the given statuses, each with the
-- node that holds it (empty for a row recorded before segments carried their
-- node), whether every chapter it overlaps is frozen or reclaimed, and the
-- chapter that owns it: the one whose range holds its media start. The caller
-- deletes a segment only when that chapter's finalized artifact holds it.
SELECT s.segment_name, COALESCE(s.s3_key, '')::text AS s3_key, s.sequence,
       s.media_start_ms, s.media_end_ms, s.created_at,
       s.status, COALESCE(s.drop_reason, '')::text AS drop_reason,
       NOT EXISTS (
           SELECT 1 FROM foghorn.dvr_chapters AS c
           WHERE c.artifact_hash = s.artifact_hash
             AND c.start_ms < s.media_end_ms
             AND c.end_ms > s.media_start_ms
             AND c.state NOT IN ('frozen', 'reclaimed')
       )::boolean AS overlapping_chapters_done,
       COALESCE(o.chapter_id, '')::text AS owner_chapter_id,
       COALESCE(o.state, '')::text AS owner_state,
       o.actual_media_start_ms AS owner_media_start_ms,
       o.actual_media_end_ms AS owner_media_end_ms,
       o.source_max_sequence AS owner_source_max_sequence,
       COALESCE(o.source_omitted_sequences, '{}')::bigint[] AS owner_source_omitted_sequences,
       o.finalize_started_at AS owner_finalize_started_at,
       COALESCE(s.node_id, '')::text AS node_id
FROM foghorn.dvr_segments AS s
LEFT JOIN LATERAL (
    SELECT c.chapter_id, c.state, c.actual_media_start_ms, c.actual_media_end_ms, c.source_max_sequence,
           c.source_omitted_sequences, c.finalize_started_at
    FROM foghorn.dvr_chapters AS c
    WHERE c.artifact_hash = s.artifact_hash
      AND c.start_ms <= s.media_start_ms
      AND c.end_ms > s.media_start_ms
    ORDER BY c.start_ms DESC
    LIMIT 1
) AS o ON true
WHERE s.artifact_hash = sqlc.arg(artifact_hash)
  AND s.media_start_ms < sqlc.arg(range_end_ms)
  AND s.media_end_ms > sqlc.arg(range_start_ms)
  AND s.status = ANY(sqlc.arg(statuses)::text[])
ORDER BY s.media_start_ms, s.sequence;

-- name: MarkDVRSegmentsReclaimed :exec
-- Only rows still in a status Phase B lists are reclaimed: a lost_local row a
-- re-offer healed meanwhile has a local file again, which Phase A deletes on
-- a later pass before the row is reclaimed.
UPDATE foghorn.dvr_segments
SET status = 'reclaimed',
    deleted_local_at = COALESCE(deleted_local_at, NOW())
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND segment_name = ANY(sqlc.arg(segment_names)::text[])
  AND status IN ('deleted_local', 'orphan_unreachable', 'lost_local');

-- name: MarkDVRSegmentOrphanUnreachable :exec
UPDATE foghorn.dvr_segments
SET status = 'orphan_unreachable', deleted_local_at = NOW()
WHERE artifact_hash = $1
  AND segment_name = $2
  AND status IN ('pending', 'uploaded', 'failed_upload');
