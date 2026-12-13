-- name: ResolveOperatorAssetIdentity :many
-- Every read is an index lookup on the identifier or on keys already matched:
-- the VOD rows are fetched through vod_hash = ANY(...) instead of a join, which
-- a planner may otherwise serve by scanning vod_assets.
WITH matching_chapters AS (
    SELECT chapter_id, tenant_id, artifact_hash, playback_id, dvr_hash
    FROM commodore.dvr_chapter_playback
    WHERE chapter_id = sqlc.arg(identifier)::text OR artifact_hash = sqlc.arg(identifier)::text
       OR lower(playback_id::text) = lower(sqlc.arg(identifier)::text)
), matching_vods AS (
    SELECT tenant_id, vod_hash FROM commodore.vod_assets
    WHERE vod_hash = sqlc.arg(identifier)::text OR lower(playback_id::text) = lower(sqlc.arg(identifier)::text)
    UNION
    SELECT tenant_id, artifact_hash FROM matching_chapters
), vods AS MATERIALIZED (
    SELECT tenant_id, vod_hash, origin_type, origin_cluster_id, playback_id
    FROM commodore.vod_assets
    WHERE vod_hash = ANY (ARRAY(SELECT vod_hash FROM matching_vods))
)
SELECT tenant_id::text, artifact_hash::text, artifact_type::text,
       COALESCE(origin_cluster_id, '')::text AS origin_cluster_id,
       COALESCE(playback_id, '')::text AS playback_id,
       COALESCE(dvr_hash, '')::text AS dvr_hash, COALESCE(chapter_id, '')::text AS chapter_id
FROM (
    SELECT c.tenant_id, c.clip_hash AS artifact_hash, 'clip' AS artifact_type,
           c.origin_cluster_id, c.playback_id::text, NULL::text AS dvr_hash, NULL::text AS chapter_id
    FROM commodore.clips c
    WHERE c.clip_hash = sqlc.arg(identifier)::text OR lower(c.playback_id::text) = lower(sqlc.arg(identifier)::text)
    UNION ALL
    SELECT d.tenant_id, d.dvr_hash, 'dvr', d.origin_cluster_id, d.playback_id::text, d.dvr_hash, NULL::text
    FROM commodore.dvr_recordings d
    WHERE d.dvr_hash = sqlc.arg(identifier)::text OR lower(d.playback_id::text) = lower(sqlc.arg(identifier)::text)
    UNION ALL
    SELECT v.tenant_id, v.vod_hash,
           CASE WHEN ch.chapter_id IS NOT NULL OR v.origin_type = 'dvr_chapter' THEN 'chapter' ELSE 'vod' END,
           COALESCE(NULLIF(v.origin_cluster_id, ''), d.origin_cluster_id),
           COALESCE(ch.playback_id, v.playback_id)::text, ch.dvr_hash, ch.chapter_id
    FROM matching_vods m
    JOIN vods v ON v.vod_hash = m.vod_hash AND v.tenant_id = m.tenant_id
    LEFT JOIN commodore.dvr_chapter_playback ch ON ch.artifact_hash = v.vod_hash AND ch.tenant_id = v.tenant_id
    LEFT JOIN commodore.dvr_recordings d ON d.dvr_hash = ch.dvr_hash AND d.tenant_id = ch.tenant_id
    UNION ALL
    SELECT ch.tenant_id, ch.artifact_hash, 'chapter', d.origin_cluster_id,
           ch.playback_id::text, ch.dvr_hash, ch.chapter_id
    FROM matching_chapters ch
    LEFT JOIN commodore.dvr_recordings d ON d.dvr_hash = ch.dvr_hash AND d.tenant_id = ch.tenant_id
    WHERE NOT EXISTS (SELECT 1 FROM vods v WHERE v.vod_hash = ch.artifact_hash AND v.tenant_id = ch.tenant_id)
) AS candidates
LIMIT 2;
