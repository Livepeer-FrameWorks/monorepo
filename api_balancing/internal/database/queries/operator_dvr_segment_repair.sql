-- name: GetDVRSegmentRepairRecording :one
-- The recording an operator segment repair applies to: a local, tenant-owned
-- recording that is not deleted. s3_url is its storage prefix.
SELECT a.status, COALESCE(a.s3_url, '')::text AS s3_url, COALESCE(a.stream_internal_name, '')::text AS stream_internal_name,
       COALESCE(a.dvr_start_dispatch->>'node_id', '')::text AS recording_node
FROM foghorn.artifacts a
WHERE a.artifact_hash = sqlc.arg(artifact_hash) AND a.tenant_id = sqlc.arg(tenant_id)::uuid
  AND a.artifact_type = 'dvr' AND a.status <> 'deleted' AND NOT a.federated_pointer;

-- name: ListDVRRecordingHolderNodes :many
-- The nodes that held the recording's segments, most segments first.
SELECT node_id::text AS node_id FROM foghorn.dvr_segments
WHERE artifact_hash = sqlc.arg(artifact_hash) AND node_id IS NOT NULL
GROUP BY node_id ORDER BY COUNT(*) DESC;

-- name: CountDVRLedgerRows :one
SELECT COUNT(*)::bigint FROM foghorn.dvr_segments WHERE artifact_hash = sqlc.arg(artifact_hash);

-- name: ListDVRLedgerGaps :many
-- The spans longer than min_gap_ms between one row's end (the furthest end of
-- the rows before it in media order) and the next row's start, in time order.
SELECT g.before_name::text AS before_name, g.covered_end::bigint AS start_ms,
       g.after_name::text AS after_name, g.media_start_ms::bigint AS end_ms
FROM (
    SELECT segment_name AS after_name, media_start_ms,
           MAX(media_end_ms) OVER w AS covered_end,
           LAG(segment_name) OVER (ORDER BY media_start_ms, sequence) AS before_name
    FROM foghorn.dvr_segments
    WHERE artifact_hash = sqlc.arg(artifact_hash)
    WINDOW w AS (ORDER BY media_start_ms, sequence ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING)
) g
WHERE g.covered_end IS NOT NULL AND g.media_start_ms - g.covered_end > sqlc.arg(min_gap_ms)::bigint
ORDER BY g.media_start_ms
LIMIT sqlc.arg(row_limit);

-- name: ListDVRSegmentRepairAnchors :many
-- Stored rows that end where a ledger gap starts or start where one ends:
-- their media ties the recording's media timeline to the wall clock.
SELECT segment_name, media_start_ms, s3_key
FROM foghorn.dvr_segments
WHERE artifact_hash = sqlc.arg(artifact_hash) AND status IN ('uploaded', 'deleted_local') AND s3_key <> ''
  AND (media_end_ms = ANY(sqlc.arg(gap_starts)::bigint[]) OR media_start_ms = ANY(sqlc.arg(gap_ends)::bigint[]))
ORDER BY media_start_ms
LIMIT sqlc.arg(row_limit);

-- name: ListDVRSegmentRepairChapters :many
-- The recording's chapters, with their playback artifact's catalog duration.
SELECT c.chapter_id, COALESCE(c.playback_id, '')::text AS playback_id,
       COALESCE(c.playback_artifact_hash, '')::text AS playback_artifact_hash, c.state,
       c.start_ms, c.end_ms, COALESCE(c.actual_media_start_ms, 0)::bigint AS actual_media_start_ms,
       COALESCE(c.actual_media_end_ms, 0)::bigint AS actual_media_end_ms,
       COALESCE(v.duration_ms, 0)::bigint AS duration_ms
FROM foghorn.dvr_chapters c
LEFT JOIN foghorn.artifacts v ON v.artifact_hash = c.playback_artifact_hash AND v.tenant_id = sqlc.arg(tenant_id)::uuid
WHERE c.artifact_hash = sqlc.arg(artifact_hash)
ORDER BY c.start_ms;

-- name: ListDVRSegmentsLackedByReclaimedChapters :many
-- Stored rows whose media starts in a reclaimed chapter's range. Reclaim took
-- every segment the chapter's media holds, so a stored one in its range was
-- added after: an operator repair whose rebuild of the chapter is pending.
SELECT c.chapter_id, s.segment_name, s.media_start_ms, s.media_end_ms, s.s3_key
FROM foghorn.dvr_chapters c
JOIN foghorn.dvr_segments s
  ON s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
WHERE c.artifact_hash = sqlc.arg(artifact_hash) AND c.state = 'reclaimed'
  AND s.status IN ('uploaded', 'deleted_local') AND s.s3_key <> ''
ORDER BY s.media_start_ms;

-- name: InsertRepairedDVRSegments :exec
-- One stored row per array position; the arrays have equal length.
INSERT INTO foghorn.dvr_segments (
    artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms,
    size_bytes, s3_key, status, created_at, uploaded_at, node_id
)
SELECT sqlc.arg(artifact_hash)::text, u.segment_name, u.sequence, u.media_start_ms, u.media_end_ms, u.duration_ms,
       u.size_bytes, u.s3_key, 'uploaded', NOW(), NOW(), NULLIF(sqlc.arg(node_id)::text, '')
FROM (SELECT unnest(sqlc.arg(segment_names)::text[]) AS segment_name,
             unnest(sqlc.arg(sequences)::bigint[]) AS sequence,
             unnest(sqlc.arg(media_start_ms)::bigint[]) AS media_start_ms,
             unnest(sqlc.arg(media_end_ms)::bigint[]) AS media_end_ms,
             unnest(sqlc.arg(duration_ms)::bigint[]) AS duration_ms,
             unnest(sqlc.arg(size_bytes)::bigint[]) AS size_bytes,
             unnest(sqlc.arg(s3_keys)::text[]) AS s3_key) AS u;

-- name: RecordOperatorDVRSegmentRepair :exec
INSERT INTO foghorn.operator_dvr_segment_repairs (
    repair_id, tenant_id, artifact_hash, actor_user_id, source, source_node_id,
    segment_names, segment_sequences, filled_ms
) VALUES (
    sqlc.arg(repair_id)::uuid, sqlc.arg(tenant_id)::uuid, sqlc.arg(artifact_hash), sqlc.arg(actor_user_id),
    sqlc.arg(source), NULLIF(sqlc.arg(source_node_id)::text, ''), sqlc.arg(segment_names)::text[],
    sqlc.arg(segment_sequences)::bigint[], sqlc.arg(filled_ms)
);

-- name: GetChapterRepairPublication :one
-- The chapter, and when an operator restore last published its playback
-- artifact's media, or a zero time.
SELECT c.state, c.start_ms, c.end_ms, COALESCE(c.playback_artifact_hash, '')::text AS playback_artifact_hash,
       COALESCE((SELECT MAX(r.committed_at) FROM foghorn.operator_asset_restores r
                 WHERE r.tenant_id = sqlc.arg(tenant_id)::uuid AND r.artifact_hash = c.playback_artifact_hash),
                'epoch'::timestamptz)::timestamptz AS published_at
FROM foghorn.dvr_chapters c
JOIN foghorn.artifacts p ON p.artifact_hash = c.artifact_hash AND p.tenant_id = sqlc.arg(tenant_id)::uuid
WHERE c.artifact_hash = sqlc.arg(artifact_hash) AND c.chapter_id = sqlc.arg(chapter_id);

-- name: ListStoredDVRSegmentsInRange :many
-- The named stored rows whose media starts in [start_ms, end_ms).
SELECT segment_name, s3_key, uploaded_at
FROM foghorn.dvr_segments
WHERE artifact_hash = sqlc.arg(artifact_hash) AND segment_name = ANY(sqlc.arg(segment_names)::text[])
  AND media_start_ms >= sqlc.arg(start_ms) AND media_start_ms < sqlc.arg(end_ms)
  AND status IN ('uploaded', 'deleted_local') AND s3_key <> '';

-- name: MarkRepairedDVRSegmentsReclaimed :execrows
UPDATE foghorn.dvr_segments
SET status = 'reclaimed', drop_reason = 'chapter_reclaim', deleted_local_at = NOW(), dropped_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash) AND segment_name = ANY(sqlc.arg(segment_names)::text[])
  AND status IN ('uploaded', 'deleted_local');

-- name: RecordRepairedChapterRebuilt :exec
-- The chapter's media now holds the repaired segments.
UPDATE foghorn.dvr_chapters
SET segment_count = segment_count + sqlc.arg(added)::int, has_gaps = sqlc.arg(has_gaps)::boolean
WHERE artifact_hash = sqlc.arg(artifact_hash) AND chapter_id = sqlc.arg(chapter_id);

-- name: RecordOperatorDVRSegmentRepairChapter :exec
UPDATE foghorn.operator_dvr_segment_repairs
SET chapter_ids = array_append(chapter_ids, sqlc.arg(chapter_id)::text)
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND artifact_hash = sqlc.arg(artifact_hash)
  AND segment_names && sqlc.arg(segment_names)::text[]
  AND NOT (sqlc.arg(chapter_id)::text = ANY(chapter_ids));

-- name: CreateDVRSegmentRepairEdgeRequest :exec
INSERT INTO foghorn.dvr_segment_repair_edge_requests (request_id, tenant_id, artifact_hash, node_id)
VALUES (sqlc.arg(request_id)::uuid, sqlc.arg(tenant_id)::uuid, sqlc.arg(artifact_hash), sqlc.arg(node_id));

-- name: GetDVRSegmentRepairEdgeRequest :one
SELECT request_id, tenant_id::text AS tenant_id, artifact_hash, node_id, files, COALESCE(error, '')::text AS error,
       reported_at, created_at
FROM foghorn.dvr_segment_repair_edge_requests
WHERE request_id = sqlc.arg(request_id)::uuid;

-- name: SetDVRSegmentRepairEdgeFiles :execrows
-- The node's listing, with each file's state: in_ledger, stored, uploading.
-- reported is set when no upload remains.
UPDATE foghorn.dvr_segment_repair_edge_requests
SET files = sqlc.arg(files)::jsonb, error = NULLIF(sqlc.arg(error)::text, ''),
    reported_at = CASE WHEN sqlc.arg(reported)::boolean THEN NOW() ELSE NULL END
WHERE request_id = sqlc.arg(request_id)::uuid AND artifact_hash = sqlc.arg(artifact_hash)
  AND node_id = sqlc.arg(node_id) AND reported_at IS NULL;

-- name: SetDVRSegmentRepairEdgeUploads :execrows
UPDATE foghorn.dvr_segment_repair_edge_requests
SET files = sqlc.arg(files)::jsonb, reported_at = NOW()
WHERE request_id = sqlc.arg(request_id)::uuid AND artifact_hash = sqlc.arg(artifact_hash)
  AND node_id = sqlc.arg(node_id) AND reported_at IS NULL;

-- name: DeleteExpiredDVRSegmentRepairEdgeRequests :execrows
DELETE FROM foghorn.dvr_segment_repair_edge_requests WHERE created_at < NOW() - INTERVAL '7 days';
