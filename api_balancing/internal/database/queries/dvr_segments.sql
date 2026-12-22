-- name: LockDVRSegmentParent :one
SELECT status FROM foghorn.artifacts
WHERE artifact_hash = $1 AND artifact_type = 'dvr' AND tenant_id::text = $2
FOR UPDATE;

-- name: ListExistingDVRSegments :many
-- The ledger rows of the named segments, read by a segment record batch under
-- its parent lock. node_id is the node holding the segment, empty for a row
-- recorded before segments carried their node.
SELECT sequence, status, media_start_ms, media_end_ms, duration_ms, segment_name,
       COALESCE(node_id, '')::text AS node_id
FROM foghorn.dvr_segments
WHERE artifact_hash = sqlc.arg(artifact_hash) AND segment_name = ANY(sqlc.arg(segment_names)::text[]);

-- name: HealLostDVRSegments :exec
-- The node offering the segment again holds its file. A row another node
-- holds does not change; an empty node_id is a caller that reports for no node.
UPDATE foghorn.dvr_segments SET status = 'pending', drop_reason = NULL, dropped_at = NULL,
    node_id = COALESCE(NULLIF(sqlc.arg(node_id)::text, ''), node_id)
WHERE artifact_hash = sqlc.arg(artifact_hash) AND segment_name = ANY(sqlc.arg(segment_names)::text[]) AND status = 'lost_local'
  AND (node_id IS NULL OR sqlc.arg(node_id)::text IN ('', node_id));

-- name: AnchorDVRStartAtFirstMedia :exec
-- The first recorded segment's wall-clock start anchors the chapter grid.
-- Millisecond arithmetic on an interval keeps the value exact.
UPDATE foghorn.artifacts
SET started_at = TIMESTAMPTZ 'epoch' + sqlc.arg(media_start_ms)::bigint * INTERVAL '1 millisecond',
    updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND tenant_id::text = sqlc.arg(tenant_id)::text
  AND artifact_type = 'dvr'
  AND started_at IS NULL;

-- name: GetNextDVRSegmentSequence :one
SELECT (COALESCE(MAX(sequence), -1) + 1)::bigint FROM foghorn.dvr_segments WHERE artifact_hash = $1;

-- name: InsertPendingDVRSegments :exec
-- One 'pending' row per array position; the arrays have equal length. node_id
-- is the recording node that reported them.
INSERT INTO foghorn.dvr_segments (
    artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms,
    s3_key, status, created_at, node_id
)
SELECT sqlc.arg(artifact_hash)::text, u.segment_name, u.sequence, u.media_start_ms, u.media_end_ms, u.duration_ms,
       u.s3_key, 'pending', NOW(), NULLIF(sqlc.arg(node_id)::text, '')
FROM (SELECT unnest(sqlc.arg(segment_names)::text[]) AS segment_name,
             unnest(sqlc.arg(sequences)::bigint[]) AS sequence,
             unnest(sqlc.arg(media_start_ms)::bigint[]) AS media_start_ms,
             unnest(sqlc.arg(media_end_ms)::bigint[]) AS media_end_ms,
             unnest(sqlc.arg(duration_ms)::bigint[]) AS duration_ms,
             unnest(sqlc.arg(s3_keys)::text[]) AS s3_key) AS u;

-- name: MarkDVRSegmentUploaded :exec
-- The first uploaded segment moves the recording's parent row from pending to
-- 's3'/'in_progress' and records where its bytes live: the local cluster and
-- this cell's backend, since segments upload through this cell's S3 client.
-- Finalization later settles sync_status to 'synced' or 'lost_local'. A row
-- FinalizeDVR presumed lost because its upload had not finished
-- (upload_unfinished) is still awaited, so its upload report stores it. A
-- reclaimed row whose upload is reported again has an object in storage once
-- more, so it is stored too.
WITH marked AS (
    UPDATE foghorn.dvr_segments
    SET status = 'uploaded', size_bytes = sqlc.narg(size_bytes), uploaded_at = NOW(),
        drop_reason = NULL, dropped_at = NULL,
        deleted_local_at = CASE WHEN status = 'reclaimed' THEN NULL ELSE deleted_local_at END
    WHERE foghorn.dvr_segments.artifact_hash = sqlc.arg(artifact_hash) AND segment_name = sqlc.arg(segment_name)
      AND (status IN ('pending', 'failed_upload', 'reclaimed') OR (status = 'lost_local' AND drop_reason = 'upload_unfinished'))
      AND EXISTS (
          SELECT 1 FROM foghorn.artifacts a
          WHERE a.artifact_hash = foghorn.dvr_segments.artifact_hash
            AND a.artifact_type = 'dvr' AND a.tenant_id = sqlc.arg(tenant_id)
      )
    RETURNING foghorn.dvr_segments.artifact_hash
)
UPDATE foghorn.artifacts AS parent
SET storage_location = 's3', sync_status = 'in_progress',
    storage_cluster_id = COALESCE(parent.storage_cluster_id, NULLIF(sqlc.arg(storage_cluster_id)::text, '')),
    backend_id = COALESCE(parent.backend_id, NULLIF(sqlc.arg(backend_id)::text, '')),
    durable_backend_local = true, updated_at = NOW()
WHERE parent.artifact_hash IN (SELECT marked.artifact_hash FROM marked)
  AND parent.artifact_type = 'dvr'
  AND COALESCE(parent.sync_status, 'pending') = 'pending';

-- name: MarkDVRSegmentsUploaded :one
-- MarkDVRSegmentUploaded for several segments of one recording in one statement:
-- segment_sizes[i] is the size of segment_names[i]. Returns how many segment
-- rows changed and the recording's status, which the statement leaves as is.
-- A row whose holder is another node than reporting_node does not change. A
-- row presumed lost with upload_unfinished, or reclaimed, is stored, as in
-- MarkDVRSegmentUploaded.
WITH marked AS (
    UPDATE foghorn.dvr_segments
    SET status = 'uploaded',
        size_bytes = (sqlc.arg(segment_sizes)::bigint[])[array_position(sqlc.arg(segment_names)::text[], foghorn.dvr_segments.segment_name)],
        uploaded_at = NOW(), drop_reason = NULL, dropped_at = NULL,
        deleted_local_at = CASE WHEN status = 'reclaimed' THEN NULL ELSE deleted_local_at END
    WHERE foghorn.dvr_segments.artifact_hash = sqlc.arg(artifact_hash)
      AND segment_name = ANY(sqlc.arg(segment_names)::text[])
      AND (status IN ('pending', 'failed_upload', 'reclaimed') OR (status = 'lost_local' AND drop_reason = 'upload_unfinished'))
      AND (node_id IS NULL OR node_id = sqlc.arg(reporting_node)::text)
      AND EXISTS (
          SELECT 1 FROM foghorn.artifacts a
          WHERE a.artifact_hash = foghorn.dvr_segments.artifact_hash
            AND a.artifact_type = 'dvr' AND a.tenant_id = sqlc.arg(tenant_id)
      )
    RETURNING foghorn.dvr_segments.artifact_hash
), parent_storage AS (
    UPDATE foghorn.artifacts AS parent
    SET storage_location = 's3', sync_status = 'in_progress',
        storage_cluster_id = COALESCE(parent.storage_cluster_id, NULLIF(sqlc.arg(storage_cluster_id)::text, '')),
        backend_id = COALESCE(parent.backend_id, NULLIF(sqlc.arg(backend_id)::text, '')),
        durable_backend_local = true, updated_at = NOW()
    WHERE parent.artifact_hash IN (SELECT DISTINCT marked.artifact_hash FROM marked)
      AND parent.artifact_type = 'dvr'
      AND COALESCE(parent.sync_status, 'pending') = 'pending'
)
SELECT (SELECT COUNT(*) FROM marked)::bigint AS marked_segments,
       COALESCE((SELECT a.status FROM foghorn.artifacts a
                 WHERE a.artifact_hash = sqlc.arg(artifact_hash) AND a.artifact_type = 'dvr'
                   AND a.tenant_id = sqlc.arg(tenant_id)), '')::text AS parent_status;

-- name: GetDVRSegmentProgress :one
SELECT COUNT(*)::bigint AS segment_count, COALESCE(SUM(size_bytes), 0)::bigint AS size_bytes
FROM foghorn.dvr_segments
WHERE foghorn.dvr_segments.artifact_hash = $1 AND status NOT IN ('lost_local', 'reclaimed')
  AND EXISTS (
      SELECT 1 FROM foghorn.artifacts a
      WHERE a.artifact_hash = foghorn.dvr_segments.artifact_hash
        AND a.artifact_type = 'dvr' AND a.tenant_id = $2
  );

-- name: MarkDVRSegmentsDropped :execrows
UPDATE foghorn.dvr_segments
SET status = sqlc.arg(target_status)::text, drop_reason = sqlc.arg(drop_reason)::text,
    deleted_local_at = CASE WHEN sqlc.arg(was_uploaded)::boolean THEN NOW() ELSE deleted_local_at END,
    dropped_at = NOW()
WHERE foghorn.dvr_segments.artifact_hash = sqlc.arg(artifact_hash)
  AND segment_name = ANY(sqlc.arg(segment_names)::text[])
  AND (status NOT IN ('deleted_local', 'lost_local', 'reclaimed')
    OR (status = 'lost_local' AND drop_reason = 'upload_unfinished'))
  AND (sqlc.arg(was_uploaded)::boolean OR status <> 'uploaded')
  AND (node_id IS NULL OR node_id = sqlc.arg(reporting_node)::text)
  AND EXISTS (
      SELECT 1 FROM foghorn.artifacts a
      WHERE a.artifact_hash = foghorn.dvr_segments.artifact_hash
        AND a.artifact_type = 'dvr' AND a.tenant_id = sqlc.arg(tenant_id)
  );

-- name: UpsertLostDVRSegment :execrows
INSERT INTO foghorn.dvr_segments (
    artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms,
    size_bytes, s3_key, status, drop_reason, created_at, dropped_at, node_id
) VALUES (sqlc.arg(artifact_hash), sqlc.arg(segment_name), sqlc.arg(sequence),
          sqlc.arg(media_start_ms), sqlc.arg(media_end_ms), sqlc.arg(duration_ms),
          sqlc.narg(size_bytes), '', 'lost_local', sqlc.arg(drop_reason), NOW(), NOW(),
          NULLIF(sqlc.arg(node_id)::text, ''))
ON CONFLICT (artifact_hash, segment_name) DO UPDATE SET
    status = 'lost_local', drop_reason = EXCLUDED.drop_reason, dropped_at = NOW()
WHERE (foghorn.dvr_segments.status NOT IN ('uploaded', 'deleted_local', 'lost_local', 'reclaimed')
       OR (foghorn.dvr_segments.status = 'lost_local' AND foghorn.dvr_segments.drop_reason = 'upload_unfinished'))
  AND (foghorn.dvr_segments.node_id IS NULL OR foghorn.dvr_segments.node_id = EXCLUDED.node_id);

-- name: ListDVRSegmentHolders :many
-- The node holding each named segment of the recording; '' stands for a row
-- recorded before segments carried their node. Names without a ledger row are
-- absent. s3_key is where the segment's upload writes its object.
SELECT segment_name, COALESCE(node_id, '')::text AS node_id, s3_key
FROM foghorn.dvr_segments
WHERE foghorn.dvr_segments.artifact_hash = sqlc.arg(artifact_hash)
  AND segment_name = ANY(sqlc.arg(segment_names)::text[])
  AND EXISTS (
      SELECT 1 FROM foghorn.artifacts a
      WHERE a.artifact_hash = foghorn.dvr_segments.artifact_hash
        AND a.artifact_type = 'dvr' AND a.tenant_id = sqlc.arg(tenant_id)
  );

-- name: ListEvictableDVRSegments :many
SELECT s.segment_name FROM foghorn.dvr_segments s
WHERE s.artifact_hash = $1 AND s.status = 'uploaded'
  AND s.media_end_ms < $2
  AND EXISTS (
      SELECT 1 FROM foghorn.artifacts a
      WHERE a.artifact_hash = s.artifact_hash AND a.artifact_type = 'dvr'
        AND a.tenant_id = $4
  )
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.dvr_chapters c
      WHERE c.artifact_hash = s.artifact_hash AND c.start_ms < s.media_end_ms
        AND c.end_ms > s.media_start_ms AND c.state NOT IN ('frozen', 'reclaimed')
  )
ORDER BY s.sequence ASC
LIMIT $3;

-- name: ListPendingDVRSegments :many
SELECT artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms,
       size_bytes, s3_key, status, drop_reason, created_at, uploaded_at, deleted_local_at, dropped_at, node_id
FROM foghorn.dvr_segments
WHERE artifact_hash = sqlc.arg(artifact_hash) AND status IN ('pending', 'failed_upload')
  AND created_at <= sqlc.arg(cutoff)
ORDER BY sequence ASC LIMIT sqlc.arg(row_limit);

-- name: ListDVRSegmentsOwnedByChapter :many
SELECT artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms,
       size_bytes, s3_key, status, drop_reason, created_at, uploaded_at, deleted_local_at, dropped_at, node_id
FROM foghorn.dvr_segments
WHERE artifact_hash = $1 AND media_start_ms >= $2 AND media_start_ms < $3
ORDER BY media_start_ms ASC, sequence ASC;

-- name: ListAllDVRSegmentsForArtifact :many
SELECT artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms,
       size_bytes, s3_key, status, drop_reason, created_at, uploaded_at, deleted_local_at, dropped_at, node_id
FROM foghorn.dvr_segments
WHERE artifact_hash = $1
ORDER BY media_start_ms ASC, sequence ASC;

-- name: ListDVRSegmentsForRange :many
SELECT artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms,
       size_bytes, s3_key, status, drop_reason, created_at, uploaded_at, deleted_local_at, dropped_at, node_id
FROM foghorn.dvr_segments
WHERE artifact_hash = $1 AND media_start_ms < $3 AND media_end_ms > $2
ORDER BY media_start_ms ASC, sequence ASC;

-- name: LookupDVRSegmentsByName :many
SELECT artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms,
       size_bytes, s3_key, status, drop_reason, created_at, uploaded_at, deleted_local_at, dropped_at, node_id
FROM foghorn.dvr_segments
WHERE foghorn.dvr_segments.artifact_hash = sqlc.arg(artifact_hash)
  AND segment_name = ANY(sqlc.arg(segment_names)::text[])
  AND EXISTS (
      SELECT 1 FROM foghorn.artifacts a
      WHERE a.artifact_hash = foghorn.dvr_segments.artifact_hash
        AND a.artifact_type = 'dvr' AND a.tenant_id = sqlc.arg(tenant_id)
  );

-- name: MarkAwaitedDVRSegmentsLost :execrows
-- Records as lost every segment of the recording that has not reached storage
-- and could still have: pending, failed_upload, or presumed lost because its
-- upload had not finished. The caller holds proof that none of them can arrive.
UPDATE foghorn.dvr_segments
SET status = 'lost_local', drop_reason = sqlc.arg(drop_reason)::text, dropped_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND (status IN ('pending', 'failed_upload') OR (status = 'lost_local' AND drop_reason = 'upload_unfinished'));

-- name: HasDVRSegmentStartingFrom :one
-- Whether the ledger holds media of the recording that starts at or after
-- from_ms.
SELECT EXISTS (
    SELECT 1 FROM foghorn.dvr_segments
    WHERE artifact_hash = sqlc.arg(artifact_hash) AND media_start_ms >= sqlc.arg(from_ms)::bigint
)::boolean AS recorded;

-- name: ListStoredDVRSegmentKeys :many
-- The object keys of the recording's segments the ledger records as stored.
SELECT s3_key
FROM foghorn.dvr_segments
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND status IN ('uploaded', 'deleted_local')
ORDER BY s3_key;

-- name: ListAwaitedDVRSegmentHolders :many
-- The nodes holding the recording's segments that have not reached storage and
-- could still: '' stands for rows recorded before segments carried their node.
SELECT DISTINCT COALESCE(node_id, '')::text AS node_id
FROM foghorn.dvr_segments
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND (status IN ('pending', 'failed_upload') OR (status = 'lost_local' AND drop_reason = 'upload_unfinished'));

-- name: MarkAwaitedDVRSegmentsLostOnNode :execrows
-- MarkAwaitedDVRSegmentsLost for the segments one node holds; an empty node_id
-- names the rows recorded before segments carried their node. The caller holds
-- proof that this node can no longer deliver them.
UPDATE foghorn.dvr_segments
SET status = 'lost_local', drop_reason = sqlc.arg(drop_reason)::text, dropped_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND node_id IS NOT DISTINCT FROM NULLIF(sqlc.arg(node_id)::text, '')
  AND (status IN ('pending', 'failed_upload') OR (status = 'lost_local' AND drop_reason = 'upload_unfinished'));

-- name: ListDVRRecordingNodeIDs :many
-- Every node that has held the recording's files.
SELECT DISTINCT node_id FROM foghorn.artifact_nodes WHERE artifact_hash = sqlc.arg(artifact_hash);

-- name: MarkRemainingDVRSegmentsLost :execrows
UPDATE foghorn.dvr_segments
SET status = 'lost_local', drop_reason = $2, dropped_at = NOW()
WHERE artifact_hash = $1 AND status IN ('pending', 'failed_upload');
