-- name: ListFinalizedChaptersMissingDTSH :many
-- A node copy of another size is a previous version of the chapter, whose
-- index describes other bytes; it is never asked for the index. Only a chapter
-- whose media is stored is listed: the index is stored beside the media's
-- object, and a chapter whose media is not stored yet gets its index with the
-- media's freeze. A copy of unknown size, or media of unknown size, names no
-- version and is not asked either.
SELECT c.playback_artifact_hash, COALESCE(an.node_id, '')::text AS node_id,
       COALESCE(NULLIF(a.active_object_key, ''), a.sync_object_key, '')::text AS media_key
FROM foghorn.dvr_chapters AS c
JOIN foghorn.artifacts AS a ON a.artifact_hash = c.playback_artifact_hash
LEFT JOIN foghorn.artifact_nodes AS an
  ON an.artifact_hash = c.playback_artifact_hash
 AND an.is_orphaned = false
 AND an.size_bytes = a.size_bytes
WHERE c.state = 'finalized'
  AND c.finalize_started_at IS NOT NULL
  AND c.finalize_started_at < NOW() - INTERVAL '5 minutes'
  AND a.origin_type = 'dvr_chapter'
  AND a.sync_status = 'synced'
  AND COALESCE(a.sync_object_key, '') <> ''
  AND COALESCE(a.dtsh_synced, false) = false
LIMIT 50;

-- name: ListReclaimableDVRSegments :many
-- The segments overlapping the range in the given statuses, each with the
-- node that holds it (empty for a row recorded before segments carried their
-- node), whether every chapter it overlaps is frozen or reclaimed, and the
-- chapter that owns it: the one whose range holds its media start. The caller
-- deletes a segment only when that chapter's finalized artifact holds it,
-- which no segment is while an operator restore replaced the chapter's media
-- without a recorded provenance (owner_media_unrecorded).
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
       (foghorn.dvr_chapter_unrecorded_restore_ms(o.chapter_id) IS NOT NULL)::boolean AS owner_media_unrecorded,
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
-- Only rows whose local copy is known gone are reclaimed: the node
-- acknowledged the delete (deleted_local), the node left its cluster
-- (orphan_unreachable), or the node reported the file lost or was removed
-- (lost_local with a proof reason). A lost_local row Foghorn only presumed
-- lost (upload_unfinished) or settled by retention (retention_expired) may
-- still be on its node, and a row a re-offer healed meanwhile has a local file
-- again: Phase A deletes those first.
UPDATE foghorn.dvr_segments
SET status = 'reclaimed',
    deleted_local_at = COALESCE(deleted_local_at, NOW())
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND segment_name = ANY(sqlc.arg(segment_names)::text[])
  AND (status IN ('deleted_local', 'orphan_unreachable')
    OR (status = 'lost_local' AND COALESCE(drop_reason, '') NOT IN ('upload_unfinished', 'retention_expired')));

-- name: MarkDVRSegmentOrphanUnreachable :exec
-- A segment presumed lost because its upload had not finished is on the
-- removed node too; it is recorded as lost there.
UPDATE foghorn.dvr_segments
SET status = 'orphan_unreachable', deleted_local_at = NOW(),
    drop_reason = CASE WHEN status = 'lost_local' THEN 'node_removed' ELSE drop_reason END
WHERE artifact_hash = $1
  AND segment_name = $2
  AND (status IN ('pending', 'uploaded', 'failed_upload')
    OR (status = 'lost_local' AND drop_reason = 'upload_unfinished'));

-- name: ListDVRsWithReclaimedSegmentsAfter :many
-- One page of the retained, local recordings that hold reclaimed segments,
-- after the given hash in hash order. The repair pass walks every recording
-- page by page and checks their reclaimed segments against storage.
SELECT a.artifact_hash, a.tenant_id::text AS tenant_id
FROM foghorn.artifacts AS a
WHERE a.artifact_hash > sqlc.arg(after_hash)::text
  AND a.artifact_type = 'dvr' AND a.status <> 'deleted' AND NOT a.federated_pointer
  AND a.tenant_id IS NOT NULL
  AND EXISTS (SELECT 1 FROM foghorn.dvr_segments AS s
              WHERE s.artifact_hash = a.artifact_hash AND s.status = 'reclaimed')
ORDER BY a.artifact_hash
LIMIT sqlc.arg(page_size);

-- name: ListReclaimedDVRSegmentsFrom :many
-- One page of a recording's reclaimed segments in sequence order. A recording
-- can hold hundreds of thousands, so the repair pass never lists it whole.
SELECT segment_name, s3_key, sequence, media_start_ms, media_end_ms,
       COALESCE(drop_reason, '')::text AS drop_reason
FROM foghorn.dvr_segments
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND sequence >= sqlc.arg(from_sequence)
  AND status = 'reclaimed'
ORDER BY sequence
LIMIT sqlc.arg(page_size);

-- name: ListDVRChapterArtifactsBetween :many
-- The chapters whose range holds a moment between two media starts, with what
-- each one's finalized artifact holds. The repair pass reads them once for a
-- page of segments instead of looking the owner up for every segment.
SELECT start_ms, end_ms, state, actual_media_start_ms, actual_media_end_ms,
       source_max_sequence, source_omitted_sequences,
       (foghorn.dvr_chapter_unrecorded_restore_ms(chapter_id) IS NOT NULL)::boolean AS media_unrecorded
FROM foghorn.dvr_chapters
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND start_ms <= sqlc.arg(last_media_start_ms)
  AND end_ms > sqlc.arg(first_media_start_ms)
ORDER BY start_ms;

-- name: RestoreReclaimedDVRSegmentsStored :execrows
-- Reclaimed segments whose storage object exists are stored: Phase B never
-- deleted the object, or a late upload wrote it again.
UPDATE foghorn.dvr_segments
SET status = 'uploaded', drop_reason = NULL, dropped_at = NULL, deleted_local_at = NULL,
    uploaded_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND segment_name = ANY(sqlc.arg(segment_names)::text[])
  AND status = 'reclaimed';

-- name: RestoreReclaimedDVRSegmentsLost :execrows
-- Reclaimed segments that have no storage object and that the chapter
-- artifact does not hold, or whose local copy was never deleted, return to
-- lost_local with the reason they were lost for. A row presumed lost because
-- its upload had not finished stays awaited: its node may still hold the file.
-- A row the reclaim of a removed node took is lost with that node.
UPDATE foghorn.dvr_segments
SET status = 'lost_local', drop_reason = COALESCE(drop_reason, 'node_removed'),
    dropped_at = COALESCE(dropped_at, NOW())
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND segment_name = ANY(sqlc.arg(segment_names)::text[])
  AND status = 'reclaimed';
