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

-- name: CountLostDVRSegments :one
-- The recording's rows that hold timing but no media (lost_local) and their
-- total duration.
SELECT COUNT(*)::bigint AS rows, COALESCE(SUM(s.duration_ms), 0)::bigint AS duration_ms
FROM foghorn.dvr_segments s
JOIN foghorn.artifacts a ON a.artifact_hash = s.artifact_hash AND a.tenant_id = sqlc.arg(tenant_id)::uuid
WHERE s.artifact_hash = sqlc.arg(artifact_hash) AND s.status = 'lost_local';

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
-- Stored rows that end where a ledger gap starts or start where one ends, or
-- with no gap the recording's first stored rows: their media ties the
-- recording's media timeline to the wall clock.
SELECT segment_name, media_start_ms, s3_key
FROM foghorn.dvr_segments
WHERE artifact_hash = sqlc.arg(artifact_hash) AND status IN ('uploaded', 'deleted_local') AND s3_key <> ''
  AND (COALESCE(cardinality(sqlc.arg(gap_starts)::bigint[]), 0) = 0
    OR media_end_ms = ANY(sqlc.arg(gap_starts)::bigint[]) OR media_start_ms = ANY(sqlc.arg(gap_ends)::bigint[]))
ORDER BY media_start_ms
LIMIT sqlc.arg(row_limit);

-- name: ListDVRSegmentRepairChapters :many
-- The recording's chapters, with the duration their published media holds:
-- the duration the last operator restore published, or the catalog's.
SELECT c.chapter_id, COALESCE(c.playback_id, '')::text AS playback_id,
       COALESCE(c.playback_artifact_hash, '')::text AS playback_artifact_hash, c.state,
       c.start_ms, c.end_ms, COALESCE(c.actual_media_start_ms, 0)::bigint AS actual_media_start_ms,
       COALESCE(c.actual_media_end_ms, 0)::bigint AS actual_media_end_ms,
       COALESCE((SELECT o.restored_duration_ms FROM foghorn.operator_asset_restores o
                 WHERE o.tenant_id = sqlc.arg(tenant_id)::uuid AND o.artifact_hash = c.playback_artifact_hash
                   AND o.committed_at IS NOT NULL AND o.restored_duration_ms IS NOT NULL
                 ORDER BY o.committed_at DESC LIMIT 1), v.duration_ms, 0)::bigint AS duration_ms
FROM foghorn.dvr_chapters c
LEFT JOIN foghorn.artifacts v ON v.artifact_hash = c.playback_artifact_hash AND v.tenant_id = sqlc.arg(tenant_id)::uuid
WHERE c.artifact_hash = sqlc.arg(artifact_hash)
ORDER BY c.start_ms;

-- name: ListDVRSegmentsLackedByPublishedChapters :many
-- Stored rows whose media starts in the range of a chapter with published
-- media that its media may not hold: recorded after its finalize attempt
-- read the ledger, left out by it, or outside its media span, or every stored
-- row while an operator restore replaced the media after its last finalize
-- and no settle recorded what it holds (foghorn.dvr_chapter_unrecorded_restore_ms).
SELECT c.chapter_id, s.segment_name, s.media_start_ms, s.media_end_ms, s.s3_key,
       EXISTS (SELECT 1 FROM foghorn.operator_dvr_segment_repairs d
               WHERE d.tenant_id = p.tenant_id AND d.artifact_hash = c.artifact_hash
                 AND s.segment_name = ANY(d.segment_names))::boolean AS repaired
FROM foghorn.dvr_chapters c
JOIN foghorn.artifacts p ON p.artifact_hash = c.artifact_hash AND p.tenant_id = sqlc.arg(tenant_id)::uuid
JOIN foghorn.dvr_segments s
  ON s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
WHERE c.artifact_hash = sqlc.arg(artifact_hash) AND c.state IN ('finalized', 'frozen', 'reclaimed')
  AND s.status IN ('uploaded', 'deleted_local') AND s.s3_key <> ''
  AND (s.sequence = ANY(c.source_omitted_sequences)
    OR s.sequence > COALESCE(c.source_max_sequence, s.sequence)
    OR s.media_start_ms < COALESCE(c.actual_media_start_ms, s.media_start_ms)
    OR s.media_end_ms > COALESCE(c.actual_media_end_ms, s.media_end_ms)
    OR foghorn.dvr_chapter_unrecorded_restore_ms(c.chapter_id) IS NOT NULL)
ORDER BY s.media_start_ms;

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
-- The chapter, and the operator restore that last published its playback
-- artifact's media, when, and whether a segment repair published it, or an
-- empty attempt and a zero time.
SELECT c.state, c.start_ms, c.end_ms, COALESCE(c.playback_artifact_hash, '')::text AS playback_artifact_hash,
       COALESCE(r.committed_at, 'epoch'::timestamptz)::timestamptz AS published_at,
       COALESCE(r.attempt_id::text, '')::text AS restore_attempt_id,
       COALESCE(r.segment_repair, false)::boolean AS restore_segment_repair
FROM foghorn.dvr_chapters c
JOIN foghorn.artifacts p ON p.artifact_hash = c.artifact_hash AND p.tenant_id = sqlc.arg(tenant_id)::uuid
LEFT JOIN LATERAL (
    SELECT o.committed_at, o.attempt_id, o.segment_repair FROM foghorn.operator_asset_restores o
    WHERE o.tenant_id = p.tenant_id AND o.artifact_hash = c.playback_artifact_hash AND o.committed_at IS NOT NULL
    ORDER BY o.committed_at DESC LIMIT 1) r ON true
WHERE c.artifact_hash = sqlc.arg(artifact_hash) AND c.chapter_id = sqlc.arg(chapter_id);

-- name: LockDVRChapterPlaybackArtifact :one
-- Takes the row lock a restore commit takes on the artifact whose media it
-- publishes, so no restore of it commits while the caller holds it.
SELECT artifact_hash::text FROM foghorn.artifacts
WHERE artifact_hash = sqlc.arg(artifact_hash) AND tenant_id = sqlc.arg(tenant_id)::uuid AND NOT federated_pointer
FOR UPDATE;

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

-- name: RecordRepairedChapterProvenance :exec
-- The chapter's published media now holds the settled segments: its
-- provenance says so, as for segments its dispatch read, and it says every
-- other segment of the chapter that its media lacked before the settle is
-- still lacking. Before any column changes, every row whose media starts in
-- the chapter's range is judged as the splice listing judges it: lacking when
-- omitted, above source_max_sequence, outside the media span, or when an
-- operator restore replaced the media after the chapter's last finalize with
-- no recorded provenance, other than the segment repair's restore being
-- settled (a plain restore, the settled one included, says nothing of what its
-- file holds). The settled rows are the stored ones the restore's media filled
-- (segment_names) and those the CLI's probe found the media holding
-- (covered_names) that are stored, whose content the CLI compared, or
-- reclaimed, whose copies are gone for good. A covered row that is pending,
-- failed or lost at this moment stays lacking: a copy that arrives later was
-- never compared with the media. Then source_max_sequence
-- rises to the highest settled sequence (it stays NULL when unset), the media
-- span widens to the settled media, and source_omitted_sequences becomes
-- exactly the lacking rows the settle did not name, whatever their status.
-- A settle of a plain restore passes the span its probe measured of the file
-- (media_start_ms, media_end_ms), which replaces the recorded one.
-- Readers that decide which segments the chapter's artifact holds (the
-- reclaim sweep and its repair pass, clip dispatch, the requeue and the
-- splice listing) then count the settled segments as held and no others.
WITH ch AS (
    SELECT c.artifact_hash, c.start_ms, c.end_ms, c.source_max_sequence, c.source_omitted_sequences,
           c.actual_media_start_ms, c.actual_media_end_ms,
           EXISTS (
               SELECT 1 FROM foghorn.operator_asset_restores o
               WHERE o.tenant_id = sqlc.arg(tenant_id)::uuid AND o.artifact_hash = c.playback_artifact_hash
                 AND o.committed_at IS NOT NULL
                 AND (o.attempt_id <> sqlc.arg(restore_attempt_id)::uuid OR NOT o.segment_repair)
                 AND o.committed_at > COALESCE(c.finalize_started_at, 'epoch'::timestamptz)
                 AND NOT o.provenance_recorded) AS restored
    FROM foghorn.dvr_chapters c
    WHERE c.artifact_hash = sqlc.arg(artifact_hash)::text AND c.chapter_id = sqlc.arg(chapter_id)::text
), judged AS (
    SELECT s.sequence, s.media_start_ms, s.media_end_ms,
           COALESCE(s.segment_name = ANY(sqlc.arg(segment_names)::text[])
                    OR (s.segment_name = ANY(sqlc.arg(covered_names)::text[])
                        AND s.status IN ('uploaded', 'deleted_local', 'reclaimed')), false) AS settled,
           (ch.restored
            OR s.sequence = ANY(ch.source_omitted_sequences)
            OR s.sequence > COALESCE(ch.source_max_sequence, s.sequence)
            OR s.media_start_ms < COALESCE(ch.actual_media_start_ms, s.media_start_ms)
            OR s.media_end_ms > COALESCE(ch.actual_media_end_ms, s.media_end_ms)) AS lacking
    FROM foghorn.dvr_segments s, ch
    WHERE s.artifact_hash = ch.artifact_hash AND s.media_start_ms >= ch.start_ms AND s.media_start_ms < ch.end_ms
), bounds AS (
    SELECT MAX(sequence) FILTER (WHERE settled) AS max_seq,
           MIN(media_start_ms) FILTER (WHERE settled) AS lo,
           MAX(media_end_ms) FILTER (WHERE settled) AS hi
    FROM judged
)
UPDATE foghorn.dvr_chapters d
SET source_max_sequence = CASE WHEN d.source_max_sequence IS NULL THEN NULL
                               ELSE GREATEST(d.source_max_sequence, b.max_seq) END,
    source_omitted_sequences = ARRAY(SELECT j.sequence FROM judged j WHERE j.lacking AND NOT j.settled ORDER BY 1),
    actual_media_start_ms = COALESCE(sqlc.narg(media_start_ms)::bigint, LEAST(COALESCE(d.actual_media_start_ms, b.lo), b.lo)),
    actual_media_end_ms = COALESCE(sqlc.narg(media_end_ms)::bigint, GREATEST(COALESCE(d.actual_media_end_ms, b.hi), b.hi))
FROM bounds b
WHERE d.artifact_hash = sqlc.arg(artifact_hash)::text AND d.chapter_id = sqlc.arg(chapter_id)::text;

-- name: ListDVRChapterLedgerRows :many
-- Every row of the recording whose media starts in a chapter's range, with
-- that chapter, for the CLI to name the rows a published file holds. stored_key
-- is the object of a row whose stored copy exists, '' otherwise: the CLI
-- compares such a copy's content with the file before naming the row.
-- reclaimed marks a row whose copies are gone for good, the only kind the CLI
-- may name by the file's timestamps.
SELECT c.chapter_id, s.segment_name, s.media_start_ms, s.media_end_ms,
       (CASE WHEN s.status IN ('uploaded', 'deleted_local') THEN s.s3_key ELSE '' END)::text AS stored_key,
       (s.status = 'reclaimed')::boolean AS reclaimed
FROM foghorn.dvr_chapters c
JOIN foghorn.artifacts p ON p.artifact_hash = c.artifact_hash AND p.tenant_id = sqlc.arg(tenant_id)::uuid
JOIN foghorn.dvr_segments s
  ON s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
WHERE c.artifact_hash = sqlc.arg(artifact_hash) AND c.chapter_id = ANY(sqlc.arg(chapter_ids)::text[])
ORDER BY s.media_start_ms;

-- name: RecordRepairedChapterRebuilt :exec
-- The chapter's media now holds the repaired segments.
UPDATE foghorn.dvr_chapters
SET segment_count = segment_count + sqlc.arg(added)::int, has_gaps = sqlc.arg(has_gaps)::boolean
WHERE artifact_hash = sqlc.arg(artifact_hash) AND chapter_id = sqlc.arg(chapter_id);

-- name: RecordRestoreProvenance :exec
-- The settle recorded in the chapter's provenance which segments the
-- restore's media holds. The restores of the artifact committed before it are
-- recorded with it: their media was replaced, and what the settled media
-- holds is all the chapter's provenance describes.
UPDATE foghorn.operator_asset_restores o
SET provenance_recorded = TRUE
FROM foghorn.operator_asset_restores n
WHERE n.tenant_id = sqlc.arg(tenant_id)::uuid AND n.artifact_hash = sqlc.arg(playback_artifact_hash)
  AND n.attempt_id = sqlc.arg(attempt_id)::uuid AND n.committed_at IS NOT NULL
  AND o.tenant_id = n.tenant_id AND o.artifact_hash = n.artifact_hash
  AND o.committed_at IS NOT NULL AND o.committed_at <= n.committed_at AND NOT o.provenance_recorded;

-- name: ListUnrecordedRestoreChapters :many
-- The cell's DVR chapters whose media an operator restore replaced with no
-- recorded provenance, newest restore first: the latest committed restore of
-- the chapter's playback artifact, after the chapter's last finalize, not yet
-- recorded (as foghorn.dvr_chapter_unrecorded_restore_ms decides per
-- chapter). Operator listing across tenants.
-- RecordRestoreProvenance records every restore of the artifact committed up
-- to the recorded one, so a restore committed after an unrecorded one is
-- itself unrecorded: comparing with the unrecorded restores alone finds the
-- latest, and the listing reads only the unrecorded restores' index.
SELECT p.tenant_id::text AS tenant_id, c.artifact_hash AS dvr_hash, c.chapter_id,
       COALESCE(c.playback_artifact_hash, '')::text AS playback_artifact_hash,
       o.committed_at::timestamptz AS restored_at, COALESCE(o.restored_duration_ms, 0)::bigint AS restored_duration_ms
FROM foghorn.operator_asset_restores o
JOIN foghorn.dvr_chapters c ON c.playback_artifact_hash = o.artifact_hash
JOIN foghorn.artifacts p ON p.artifact_hash = c.artifact_hash AND p.tenant_id = o.tenant_id
WHERE o.committed_at IS NOT NULL AND NOT o.provenance_recorded
  AND o.committed_at > COALESCE(c.finalize_started_at, 'epoch'::timestamptz)
  AND NOT EXISTS (SELECT 1 FROM foghorn.operator_asset_restores l
                  WHERE l.tenant_id = o.tenant_id AND l.artifact_hash = o.artifact_hash
                    AND l.committed_at IS NOT NULL AND NOT l.provenance_recorded AND l.committed_at > o.committed_at)
ORDER BY o.committed_at DESC, c.chapter_id
LIMIT sqlc.arg(row_limit);

-- name: RecordRepairSettledRestore :exec
-- Audit: the repairs whose segments the restore's media settled.
UPDATE foghorn.operator_dvr_segment_repairs
SET settled_restore_attempts = array_append(settled_restore_attempts, sqlc.arg(attempt_id)::uuid)
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND artifact_hash = sqlc.arg(artifact_hash)
  AND segment_names && sqlc.arg(segment_names)::text[]
  AND NOT (sqlc.arg(attempt_id)::uuid = ANY(settled_restore_attempts));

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
-- At most 100 requests older than 7 days per call, oldest first through the
-- created_at index; every from-edge plan creates one request and calls this.
DELETE FROM foghorn.dvr_segment_repair_edge_requests
WHERE request_id IN (
    SELECT r.request_id FROM foghorn.dvr_segment_repair_edge_requests r
    WHERE r.created_at < NOW() - INTERVAL '7 days'
    ORDER BY r.created_at
    LIMIT 100);
