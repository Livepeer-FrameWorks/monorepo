-- name: BackfillChapterRetentionBatch :one
-- Gives a chapter that an allocation racing its recording's stop left without a retention the retention of its
-- recording. Only a recording with a retention counts: a recording kept forever keeps its chapters forever too.
-- Chapters have no retention of their own (Commodore refuses chapter overrides), so a chapter without one beside a
-- recording with one is always that race. operator_retain_until is a separate column and stays as it is.
WITH batch AS (
    SELECT chapter.artifact_hash, recording.retention_until
    FROM foghorn.artifacts AS chapter
    JOIN foghorn.dvr_chapters AS c ON c.chapter_id = chapter.origin_id
    JOIN foghorn.artifacts AS recording
      ON recording.artifact_hash = c.artifact_hash AND recording.artifact_type = 'dvr'
     AND recording.tenant_id = chapter.tenant_id
    WHERE chapter.origin_type = 'dvr_chapter'
      AND chapter.federated_pointer = false
      AND chapter.status <> 'deleted'
      AND chapter.retention_until IS NULL
      AND recording.retention_until IS NOT NULL
    ORDER BY chapter.artifact_hash
    LIMIT sqlc.arg(batch_size)::integer
    FOR UPDATE OF chapter SKIP LOCKED
), updated AS (
    UPDATE foghorn.artifacts AS artifact
    SET retention_until = batch.retention_until, updated_at = NOW()
    FROM batch
    WHERE artifact.artifact_hash = batch.artifact_hash
      AND artifact.retention_until IS NULL
    RETURNING artifact.artifact_hash
)
SELECT (SELECT COUNT(*) FROM batch)::bigint AS scanned_count,
       (SELECT COUNT(*) FROM updated)::bigint AS changed_count;

-- Counts the rows the next BackfillChapterRetentionBatch would select, without locking them, for a dry run's
-- read-only transaction.
-- name: CountChapterRetentionBatch :one
SELECT COUNT(*)::bigint
FROM (
    SELECT chapter.artifact_hash
    FROM foghorn.artifacts AS chapter
    JOIN foghorn.dvr_chapters AS c ON c.chapter_id = chapter.origin_id
    JOIN foghorn.artifacts AS recording
      ON recording.artifact_hash = c.artifact_hash AND recording.artifact_type = 'dvr'
     AND recording.tenant_id = chapter.tenant_id
    WHERE chapter.origin_type = 'dvr_chapter'
      AND chapter.federated_pointer = false
      AND chapter.status <> 'deleted'
      AND chapter.retention_until IS NULL
      AND recording.retention_until IS NOT NULL
    ORDER BY chapter.artifact_hash
    LIMIT sqlc.arg(batch_size)::integer
) AS batch;

-- name: CountChaptersMissingRecordingRetention :one
SELECT COUNT(*)::bigint
FROM foghorn.artifacts AS chapter
JOIN foghorn.dvr_chapters AS c ON c.chapter_id = chapter.origin_id
JOIN foghorn.artifacts AS recording
  ON recording.artifact_hash = c.artifact_hash AND recording.artifact_type = 'dvr'
 AND recording.tenant_id = chapter.tenant_id
WHERE chapter.origin_type = 'dvr_chapter'
  AND chapter.federated_pointer = false
  AND chapter.status <> 'deleted'
  AND chapter.retention_until IS NULL
  AND recording.retention_until IS NOT NULL;
