-- name: ListSupersededChapterCopies :many
-- The chapter copies a node reports whose size is not the size of the
-- chapter's current version. A chapter finalized again on another node
-- replaces its media under the same hash; a node that missed that replacement
-- still holds the previous version. The node that produced the current
-- version is never named: its scan can report the replaced file's size for a
-- moment after the new file took its place, unless an operator restore
-- published the current version after that node's finalize ended: then that
-- node's copy is a previous version too. A chapter that is being finalized
-- again still serves its current version and names no copy.
SELECT r.artifact_hash::text AS artifact_hash, a.size_bytes::bigint AS current_size_bytes
FROM (
    SELECT unnest(sqlc.arg(artifact_hashes)::text[]) AS artifact_hash,
           unnest(sqlc.arg(reported_sizes)::bigint[]) AS size_bytes
) AS r
JOIN foghorn.artifacts a ON a.artifact_hash = r.artifact_hash
JOIN foghorn.dvr_chapters c ON c.playback_artifact_hash = a.artifact_hash
WHERE a.origin_type = 'dvr_chapter'
  AND a.status = 'ready'
  AND a.size_bytes > 0
  AND r.size_bytes > 0
  AND r.size_bytes <> a.size_bytes
  AND c.state IN ('finalized', 'frozen', 'reclaimed')
  AND (c.last_finalize_node_id IS DISTINCT FROM sqlc.arg(node_id)::text
       OR EXISTS (
           SELECT 1 FROM foghorn.operator_asset_restores r
           WHERE r.tenant_id = a.tenant_id AND r.artifact_hash = a.artifact_hash
             AND r.committed_at > COALESCE(c.last_finalize_ended_at, '-infinity'::timestamptz)
       ));
