-- name: GetArrivedDVRSegmentParent :one
-- The recording segments arrive for, and whether it takes no more media: it
-- is deleted, expired or aborted, or its tenant is inactive or tombstoned.
SELECT a.status,
       (a.status IN ('deleted', 'expired', 'aborted')
        OR COALESCE(t.lifecycle, 'active') IN ('inactive', 'tombstone'))::boolean AS closed
FROM foghorn.artifacts a
LEFT JOIN foghorn.tenant_authority_projection t ON t.tenant_id = a.tenant_id
WHERE a.artifact_hash = sqlc.arg(artifact_hash) AND a.tenant_id = sqlc.arg(tenant_id)::uuid
  AND a.artifact_type = 'dvr' AND NOT a.federated_pointer;

-- name: ListArrivedDVRSegmentRows :many
-- The ledger rows of the named segments of a tenant's recording.
SELECT s.segment_name, s.sequence, s.status, s.media_start_ms, s.media_end_ms, s.duration_ms, s.s3_key
FROM foghorn.dvr_segments s
JOIN foghorn.artifacts a ON a.artifact_hash = s.artifact_hash AND a.tenant_id = sqlc.arg(tenant_id)::uuid
WHERE s.artifact_hash = sqlc.arg(artifact_hash) AND s.segment_name = ANY(sqlc.arg(segment_names)::text[]);

-- name: ListDVRSegmentOverlaps :many
-- Ledger rows of other names that overlap an arrived segment by more than
-- tolerance_ms, one row per arrived segment and row.
SELECT u.segment_name::text AS arrived, s.segment_name, s.media_start_ms, s.media_end_ms
FROM (SELECT unnest(sqlc.arg(segment_names)::text[]) AS segment_name,
             unnest(sqlc.arg(media_start_ms)::bigint[]) AS media_start_ms,
             unnest(sqlc.arg(media_end_ms)::bigint[]) AS media_end_ms) AS u
JOIN foghorn.dvr_segments s
  ON s.artifact_hash = sqlc.arg(artifact_hash) AND s.segment_name <> u.segment_name
 AND s.media_start_ms < u.media_end_ms - sqlc.arg(tolerance_ms)::bigint
 AND s.media_end_ms > u.media_start_ms + sqlc.arg(tolerance_ms)::bigint
JOIN foghorn.artifacts a ON a.artifact_hash = s.artifact_hash AND a.tenant_id = sqlc.arg(tenant_id)::uuid
ORDER BY u.segment_name, s.media_start_ms;

-- name: InsertArrivedDVRSegments :exec
-- One row per array position: 'uploaded' where stored[i], else 'pending'
-- awaiting its upload to s3_keys[i].
INSERT INTO foghorn.dvr_segments (
    artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms,
    size_bytes, s3_key, status, created_at, uploaded_at, node_id
)
SELECT a.artifact_hash, u.segment_name, u.sequence, u.media_start_ms, u.media_end_ms, u.duration_ms,
       CASE WHEN u.stored THEN u.size_bytes END, u.s3_key,
       CASE WHEN u.stored THEN 'uploaded' ELSE 'pending' END, NOW(),
       CASE WHEN u.stored THEN NOW() END, NULLIF(u.node_id, '')
FROM foghorn.artifacts a,
     (SELECT unnest(sqlc.arg(segment_names)::text[]) AS segment_name,
             unnest(sqlc.arg(sequences)::bigint[]) AS sequence,
             unnest(sqlc.arg(media_start_ms)::bigint[]) AS media_start_ms,
             unnest(sqlc.arg(media_end_ms)::bigint[]) AS media_end_ms,
             unnest(sqlc.arg(duration_ms)::bigint[]) AS duration_ms,
             unnest(sqlc.arg(size_bytes)::bigint[]) AS size_bytes,
             unnest(sqlc.arg(s3_keys)::text[]) AS s3_key,
             unnest(sqlc.arg(stored)::boolean[]) AS stored,
             unnest(sqlc.arg(node_ids)::text[]) AS node_id) AS u
WHERE a.artifact_hash = sqlc.arg(artifact_hash) AND a.tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: RestoreArrivedLostDVRSegments :execrows
-- Gives lost_local rows their media again, one per array position: the row
-- keeps its sequence and timing and becomes 'uploaded' where stored[i], else
-- 'pending' awaiting its upload to s3_keys[i]. A row that is no longer
-- lost_local does not change.
UPDATE foghorn.dvr_segments s
SET status = CASE WHEN u.stored THEN 'uploaded' ELSE 'pending' END,
    s3_key = u.s3_key,
    size_bytes = CASE WHEN u.stored THEN u.size_bytes ELSE s.size_bytes END,
    uploaded_at = CASE WHEN u.stored THEN NOW() ELSE s.uploaded_at END,
    drop_reason = NULL, dropped_at = NULL,
    node_id = COALESCE(NULLIF(u.node_id, ''), s.node_id)
FROM (SELECT unnest(sqlc.arg(segment_names)::text[]) AS segment_name,
             unnest(sqlc.arg(size_bytes)::bigint[]) AS size_bytes,
             unnest(sqlc.arg(s3_keys)::text[]) AS s3_key,
             unnest(sqlc.arg(stored)::boolean[]) AS stored,
             unnest(sqlc.arg(node_ids)::text[]) AS node_id) AS u,
     foghorn.artifacts a
WHERE s.artifact_hash = sqlc.arg(artifact_hash) AND s.segment_name = u.segment_name AND s.status = 'lost_local'
  AND a.artifact_hash = s.artifact_hash AND a.tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ExtendDVREndToStoredMedia :execrows
-- Moves an ended recording's ended_at to end_ms when that is later, and its
-- retention_until with it only while that is ended_at + dvr_retention_days:
-- a NULL, held or customer-set retention stays. The terminal chapter backfill
-- then gives the media past the old end a chapter.
UPDATE foghorn.artifacts a
SET retention_until = CASE
        WHEN a.retention_until IS NOT NULL AND a.dvr_retention_days IS NOT NULL
         AND a.retention_until = a.ended_at + make_interval(days => a.dvr_retention_days)
        THEN (TIMESTAMP 'epoch' + sqlc.arg(end_ms)::bigint * INTERVAL '1 millisecond') + make_interval(days => a.dvr_retention_days)
        ELSE a.retention_until END,
    ended_at = TIMESTAMP 'epoch' + sqlc.arg(end_ms)::bigint * INTERVAL '1 millisecond',
    dvr_chapter_backfill_complete = false,
    updated_at = NOW()
WHERE a.artifact_hash = sqlc.arg(artifact_hash) AND a.tenant_id = sqlc.arg(tenant_id)::uuid
  AND a.artifact_type = 'dvr' AND a.ended_at IS NOT NULL
  AND a.ended_at < TIMESTAMP 'epoch' + sqlc.arg(end_ms)::bigint * INTERVAL '1 millisecond';

-- name: GetDVRTerminalChapterBackfill :one
-- Whether a recording's terminal chapters must be materialized again through
-- its ended_at, as BackfillTerminalChapters selects them.
SELECT (status IN ('completed', 'completed_partial', 'failed', 'ready') AND ended_at IS NOT NULL
        AND COALESCE(dvr_chapter_mode, '') <> '' AND NOT dvr_chapter_backfill_complete)::boolean AS pending,
       COALESCE(FLOOR(EXTRACT(EPOCH FROM ended_at) * 1000), 0)::bigint AS ended_at_ms
FROM foghorn.artifacts
WHERE artifact_hash = sqlc.arg(artifact_hash) AND tenant_id = sqlc.arg(tenant_id)::uuid AND artifact_type = 'dvr';

-- name: ExtendTerminalDVRChapterEnd :execrows
-- Moves the end of the recording's last chapter that is not open to
-- through_ms, at most to the end of its interval, when it ends earlier:
-- segments that arrived after the recording ended belong to it.
UPDATE foghorn.dvr_chapters c
SET end_ms = LEAST(c.start_ms + sqlc.arg(interval_ms)::bigint, sqlc.arg(through_ms)::bigint)
WHERE c.chapter_id = (
        SELECT l.chapter_id FROM foghorn.dvr_chapters l
        WHERE l.artifact_hash = sqlc.arg(artifact_hash) AND l.state <> 'open'
        ORDER BY l.start_ms DESC LIMIT 1)
  AND c.end_ms < LEAST(c.start_ms + sqlc.arg(interval_ms)::bigint, sqlc.arg(through_ms)::bigint)
  AND EXISTS (SELECT 1 FROM foghorn.artifacts a
              WHERE a.artifact_hash = c.artifact_hash AND a.tenant_id = sqlc.arg(tenant_id)::uuid);

-- name: ListDVRChapterLedgerSupply :many
-- Per chapter of a tenant's recording whose media is published: what the
-- ledger can supply of the media its artifact holds, as
-- RequeueDVRChaptersForStoredSegments reads it. held_unstored counts held
-- segments that are not in storage (reclaimed, lost, or gone off their node
-- after reclaim started); ledger_rows counts the rows of the media it holds,
-- against the segment_count its playlist holds. restored_at is when an
-- operator restore last replaced the published media after the chapter's last
-- finalize, restore_attempt_id its attempt, restore_segment_repair whether a
-- segment repair published it, restored_duration_ms the duration it
-- published, and restore_settled whether a segment repair settled it. Unless settled, the
-- chapter's span, source_max_sequence and omitted list describe the version
-- before it, so lacking lists every stored segment in its range. Otherwise
-- lacking lists the stored segments the artifact lacks.
SELECT c.chapter_id, c.state, c.segment_count,
       r.committed_at AS restored_at, COALESCE(r.settled, false)::boolean AS restore_settled,
       COALESCE(r.attempt_id::text, '')::text AS restore_attempt_id,
       COALESCE(r.segment_repair, false)::boolean AS restore_segment_repair,
       COALESCE(r.restored_duration_ms, 0)::bigint AS restored_duration_ms,
       (SELECT COUNT(*) FROM foghorn.dvr_segments s
        WHERE s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
          AND (s.s3_key = '' OR s.status NOT IN ('uploaded', 'deleted_local')
            OR (c.reclaim_started_at IS NOT NULL AND s.status <> 'uploaded'))
          AND NOT (s.sequence = ANY(c.source_omitted_sequences)
            OR s.sequence > COALESCE(c.source_max_sequence, s.sequence)
            OR s.media_start_ms < COALESCE(c.actual_media_start_ms, s.media_start_ms)
            OR s.media_end_ms > COALESCE(c.actual_media_end_ms, s.media_end_ms)))::bigint AS held_unstored,
       (SELECT COUNT(*) FROM foghorn.dvr_segments s
        WHERE s.artifact_hash = c.artifact_hash
          AND s.media_end_ms > COALESCE(c.actual_media_start_ms, c.start_ms) + 20
          AND s.media_start_ms < COALESCE(c.actual_media_end_ms, c.end_ms) - 20
          AND NOT (s.sequence = ANY(c.source_omitted_sequences)
            OR s.sequence > COALESCE(c.source_max_sequence, s.sequence)))::bigint AS ledger_rows,
       COALESCE((SELECT array_agg(s.segment_name ORDER BY s.media_start_ms)
                 FROM foghorn.dvr_segments s
                 WHERE s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
                   AND s.status IN ('uploaded', 'deleted_local') AND s.s3_key <> ''
                   AND ((r.committed_at IS NOT NULL AND NOT r.settled)
                     OR s.sequence = ANY(c.source_omitted_sequences)
                     OR s.sequence > COALESCE(c.source_max_sequence, s.sequence)
                     OR s.media_start_ms < COALESCE(c.actual_media_start_ms, s.media_start_ms)
                     OR s.media_end_ms > COALESCE(c.actual_media_end_ms, s.media_end_ms))), '{}')::text[] AS lacking
FROM foghorn.dvr_chapters c
JOIN foghorn.artifacts p ON p.artifact_hash = c.artifact_hash AND p.tenant_id = sqlc.arg(tenant_id)::uuid
LEFT JOIN LATERAL (
    SELECT o.committed_at, o.restored_duration_ms, o.attempt_id, o.segment_repair,
           EXISTS (SELECT 1 FROM foghorn.operator_dvr_segment_repairs d
                   WHERE d.tenant_id = p.tenant_id AND d.artifact_hash = c.artifact_hash
                     AND o.attempt_id = ANY(d.settled_restore_attempts)) AS settled
    FROM foghorn.operator_asset_restores o
    WHERE o.tenant_id = p.tenant_id AND o.artifact_hash = c.playback_artifact_hash AND o.committed_at IS NOT NULL
      AND o.committed_at > COALESCE(c.finalize_started_at, 'epoch'::timestamptz)
    ORDER BY o.committed_at DESC LIMIT 1) r ON true
WHERE c.artifact_hash = sqlc.arg(artifact_hash) AND c.state IN ('finalized', 'frozen', 'reclaimed')
ORDER BY c.start_ms;

-- name: ListRequeuableDVRChapters :many
-- Finalized or frozen chapters that lack a stored segment while the ledger
-- supplies every segment their artifact holds: the chapters
-- RequeueDVRChaptersForStoredSegments returns to the queue, under the same
-- conditions on the recording, its tenant and the playback artifact, so a
-- listed chapter is requeued and a batch never fills with ones that are not. Chapters that
-- need their published media spliced instead are left out, so a pass over
-- them does not pick the same ones again, as are chapters whose published
-- media an operator restore replaced. A segment counts as lacking here
-- only when the dispatch did not read it (left out, or recorded after it): a
-- built file whose media span is a few ms narrower than its segments would
-- otherwise be picked again after every version.
SELECT p.tenant_id::text AS tenant_id, c.artifact_hash, c.chapter_id
FROM foghorn.dvr_chapters c
JOIN foghorn.artifacts p ON p.artifact_hash = c.artifact_hash AND p.artifact_type = 'dvr'
 AND p.status NOT IN ('deleted', 'expired', 'aborted') AND NOT p.federated_pointer
WHERE c.state IN ('finalized', 'frozen')
  AND NOT EXISTS (SELECT 1 FROM foghorn.tenant_authority_projection t
                  WHERE t.tenant_id = p.tenant_id AND t.lifecycle IN ('inactive', 'tombstone'))
  AND EXISTS (
        SELECT 1 FROM foghorn.artifacts v WHERE v.artifact_hash = c.playback_artifact_hash
          AND v.tenant_id = p.tenant_id AND v.origin_type = 'dvr_chapter' AND NOT v.federated_pointer
          AND v.status = 'ready')
  AND (c.reclaim_started_at IS NULL
    OR c.reclaim_started_at < NOW() - make_interval(secs => sqlc.arg(reclaim_stale_seconds)::double precision))
  AND EXISTS (
        SELECT 1 FROM foghorn.dvr_segments s
        WHERE s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
          AND s.status IN ('uploaded', 'deleted_local') AND s.s3_key <> ''
          AND (s.sequence = ANY(c.source_omitted_sequences) OR s.sequence > c.source_max_sequence))
  AND NOT EXISTS (
        SELECT 1 FROM foghorn.dvr_segments s
        WHERE s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
          AND (s.s3_key = '' OR s.status NOT IN ('uploaded', 'deleted_local')
            OR (c.reclaim_started_at IS NOT NULL AND s.status <> 'uploaded'))
          AND NOT (s.sequence = ANY(c.source_omitted_sequences)
            OR s.sequence > COALESCE(c.source_max_sequence, s.sequence)
            OR s.media_start_ms < COALESCE(c.actual_media_start_ms, s.media_start_ms)
            OR s.media_end_ms > COALESCE(c.actual_media_end_ms, s.media_end_ms)))
  AND (SELECT COUNT(*) FROM foghorn.dvr_segments s
       WHERE s.artifact_hash = c.artifact_hash
         AND s.media_end_ms > COALESCE(c.actual_media_start_ms, c.start_ms) + 20
         AND s.media_start_ms < COALESCE(c.actual_media_end_ms, c.end_ms) - 20
         AND NOT (s.sequence = ANY(c.source_omitted_sequences)
           OR s.sequence > COALESCE(c.source_max_sequence, s.sequence))) >= c.segment_count
  AND NOT EXISTS (
        SELECT 1 FROM foghorn.operator_asset_restores o
        WHERE o.tenant_id = p.tenant_id AND o.artifact_hash = c.playback_artifact_hash AND o.committed_at IS NOT NULL
          AND o.committed_at > COALESCE(c.finalize_started_at, 'epoch'::timestamptz))
ORDER BY c.artifact_hash, c.start_ms
LIMIT sqlc.arg(row_limit);
