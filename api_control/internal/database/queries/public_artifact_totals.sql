-- name: GetPublicArtifactTotals :many
-- Platform-wide artifact totals per holding cluster for the public network
-- summary. Only callers authenticated as a platform service reach this, and
-- only with public-topology cluster ids; it returns counts and bytes, never a
-- tenant or artifact. An artifact counts once, in the cluster that holds its
-- bytes, while it is playable, unexpired and not lost. DVR chapters are files
-- cut from a DVR recording, not library VODs, so they are not counted.
-- It reads each artifact table once in full (one read request per table):
-- public clusters hold nearly every artifact, so an index on the holding
-- cluster would not shrink the scan. Bridge caches the answer for 60 seconds.
SELECT 'vod'::text AS artifact_type,
       COALESCE(v.storage_cluster_id, v.origin_cluster_id)::text AS cluster_id,
       COUNT(*)::bigint AS artifact_count,
       COALESCE(SUM(v.size_bytes), 0)::bigint AS total_bytes
FROM commodore.vod_assets v
WHERE COALESCE(v.storage_cluster_id, v.origin_cluster_id) = ANY(sqlc.arg(cluster_ids)::text[])
  AND v.library_visible
  AND v.lifecycle_status IN ('ready', 'completed', 'completed_partial')
  AND (v.retention_until IS NULL OR v.retention_until > NOW())
  AND COALESCE(v.sync_status, '') NOT IN ('failed', 'lost_local')
GROUP BY COALESCE(v.storage_cluster_id, v.origin_cluster_id)
UNION ALL
SELECT 'clip'::text,
       COALESCE(c.storage_cluster_id, c.origin_cluster_id)::text,
       COUNT(*)::bigint,
       COALESCE(SUM(c.size_bytes), 0)::bigint
FROM commodore.clips c
WHERE COALESCE(c.storage_cluster_id, c.origin_cluster_id) = ANY(sqlc.arg(cluster_ids)::text[])
  AND c.lifecycle_status IN ('ready', 'completed', 'completed_partial')
  AND (c.retention_until IS NULL OR c.retention_until > NOW())
  AND COALESCE(c.sync_status, '') NOT IN ('failed', 'lost_local')
GROUP BY COALESCE(c.storage_cluster_id, c.origin_cluster_id)
UNION ALL
SELECT 'dvr'::text,
       COALESCE(d.storage_cluster_id, d.origin_cluster_id)::text,
       COUNT(*)::bigint,
       COALESCE(SUM(d.size_bytes), 0)::bigint
FROM commodore.dvr_recordings d
WHERE COALESCE(d.storage_cluster_id, d.origin_cluster_id) = ANY(sqlc.arg(cluster_ids)::text[])
  AND d.lifecycle_status IN ('ready', 'completed', 'completed_partial')
  AND (d.retention_until IS NULL OR d.retention_until > NOW())
  AND COALESCE(d.sync_status, '') NOT IN ('failed', 'lost_local')
GROUP BY COALESCE(d.storage_cluster_id, d.origin_cluster_id);
