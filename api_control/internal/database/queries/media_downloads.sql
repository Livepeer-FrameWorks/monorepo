-- name: ResolveMediaDownloadTarget :one
-- Every branch is scoped to the tenant and reads by an indexed key: the clip or
-- VOD hash, or the chapter playback-ID expression.
WITH chapter AS (
    SELECT cp.artifact_hash
    FROM commodore.dvr_chapter_playback cp
    WHERE lower(cp.playback_id::text) = lower(sqlc.arg(identifier)::text)
      AND cp.tenant_id = sqlc.arg(tenant_id)::uuid
)
SELECT target.kind::text AS kind, target.artifact_hash::text AS artifact_hash,
       target.origin_cluster_id::text AS origin_cluster_id, target.title::text AS title,
       target.filename::text AS filename, target.stream_title::text AS stream_title,
       target.starts_at_ms::bigint AS starts_at_ms, target.duration_ms::bigint AS duration_ms
FROM (
    SELECT 'clip' AS kind, c.clip_hash AS artifact_hash, COALESCE(c.origin_cluster_id, '') AS origin_cluster_id,
           COALESCE(c.title, '') AS title, '' AS filename, COALESCE(st.title, '') AS stream_title,
           c.start_time AS starts_at_ms, c.duration AS duration_ms
    FROM commodore.clips c
    LEFT JOIN commodore.streams st ON st.id = c.stream_id AND st.tenant_id = c.tenant_id
    WHERE c.clip_hash = sqlc.arg(identifier)::text
      AND c.tenant_id = sqlc.arg(tenant_id)::uuid
    UNION ALL
    SELECT CASE WHEN COALESCE(v.origin_type, '') = 'dvr_chapter' THEN 'chapter' ELSE 'vod' END,
           v.vod_hash, COALESCE(v.origin_cluster_id, ''),
           CASE WHEN COALESCE(v.origin_type, '') = 'dvr_chapter' THEN '' ELSE COALESCE(v.title, '') END,
           CASE WHEN COALESCE(v.origin_type, '') = 'dvr_chapter' THEN '' ELSE COALESCE(v.filename, '') END,
           COALESCE(st.title, ''), 0::bigint, 0::bigint
    FROM commodore.vod_assets v
    LEFT JOIN commodore.streams st ON st.id = v.stream_id AND st.tenant_id = v.tenant_id
    WHERE v.vod_hash = ANY (ARRAY(SELECT sqlc.arg(identifier)::text UNION ALL SELECT artifact_hash FROM chapter))
      AND v.tenant_id = sqlc.arg(tenant_id)::uuid
) target
LIMIT 1;
