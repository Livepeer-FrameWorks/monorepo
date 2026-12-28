-- name: GetChapterParentDVR :one
SELECT a.tenant_id::text AS tenant_id,
       COALESCE(a.user_id::text, '')::text AS user_id,
       COALESCE(a.stream_id::text, '')::text AS stream_id,
       COALESCE(a.stream_internal_name, '')::text AS stream_internal_name,
       COALESCE(a.origin_cluster_id, '')::text AS origin_cluster_id,
       COALESCE(a.storage_cluster_id, '')::text AS storage_cluster_id,
       a.retention_until,
       COALESCE((SELECT node_id FROM foghorn.artifact_nodes
                 WHERE artifact_hash = a.artifact_hash AND is_orphaned = false
                 ORDER BY last_seen_at DESC NULLS LAST LIMIT 1), '')::text AS recording_node,
       -- The recording still accepts segments into its ledger.
       (a.status IN ('requested', 'starting', 'recording', 'stopping'))::boolean AS recording_active,
       COALESCE(FLOOR(EXTRACT(EPOCH FROM a.started_at) * 1000), 0)::bigint AS started_at_ms
FROM foghorn.artifacts a
WHERE a.artifact_hash = $1 AND a.artifact_type = 'dvr';

-- name: ListChapterFinalizeSlotDemand :many
-- The recording origins, as GetChapterParentDVR names them, of the chapters
-- that wait for their finalize ('closed'), with the number of those chapters.
-- A chapter's finalize runs on its recording origin. The chapters are read
-- from idx_foghorn_dvr_chapters_pending.
SELECT n.node_id::text AS node_id, COUNT(*)::int AS closed_chapters
FROM foghorn.dvr_chapters c
JOIN foghorn.artifacts p ON p.artifact_hash = c.artifact_hash AND p.artifact_type = 'dvr'
  AND p.federated_pointer = false AND p.status <> 'deleted'
CROSS JOIN LATERAL (
  SELECT an.node_id FROM foghorn.artifact_nodes an
  WHERE an.artifact_hash = p.artifact_hash AND an.is_orphaned = false
  ORDER BY an.last_seen_at DESC NULLS LAST LIMIT 1) n
WHERE c.state = 'closed'
GROUP BY n.node_id;

-- name: EnsureChapterPlaybackArtifact :exec
-- The chapter takes its recording's retention as committed when the row is written, not as the caller read it.
-- FOR SHARE orders the insert against FinalizeDVR, which updates the recording row and then copies its retention
-- to the chapters: an insert that locks first commits before FinalizeDVR's copy runs (and is found by it); one
-- that waits reads the retention FinalizeDVR committed. A row an earlier allocation left without a retention
-- takes the recording's; chapters have no retention of their own (Commodore refuses chapter overrides).
WITH parent AS (
    SELECT p.retention_until
    FROM foghorn.artifacts p
    WHERE p.artifact_hash = sqlc.arg(dvr_hash) AND p.artifact_type = 'dvr'
      AND p.tenant_id = sqlc.arg(tenant_id)::uuid
    FOR SHARE
)
INSERT INTO foghorn.artifacts (
    artifact_hash, artifact_type, tenant_id, user_id, internal_name, stream_internal_name,
    origin_type, origin_id, library_visible, status, storage_location, sync_status, format,
    origin_cluster_id, retention_until, created_at, updated_at
)
SELECT
    sqlc.arg(artifact_hash), 'vod', sqlc.arg(tenant_id)::uuid, NULLIF(sqlc.arg(user_id)::text, '')::uuid,
    sqlc.arg(internal_name), sqlc.arg(stream_internal_name), 'dvr_chapter', sqlc.arg(chapter_id), false,
    'finalizing', 'pending', 'pending', 'mkv', NULLIF(sqlc.arg(origin_cluster_id)::text, ''),
    (SELECT retention_until FROM parent), NOW(), NOW()
ON CONFLICT (artifact_hash) DO UPDATE SET retention_until = EXCLUDED.retention_until, updated_at = NOW()
WHERE foghorn.artifacts.origin_type = 'dvr_chapter'
  AND foghorn.artifacts.retention_until IS NULL
  AND EXCLUDED.retention_until IS NOT NULL
  AND foghorn.artifacts.status <> 'deleted';
