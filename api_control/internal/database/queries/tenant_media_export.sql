-- name: ListOperatorTenantMediaCatalog :many
SELECT artifact_hash::text AS artifact_hash, artifact_type::text AS artifact_type,
       playback_id::text AS playback_id, COALESCE(dvr_hash, '')::text AS dvr_hash,
       COALESCE(chapter_id, '')::text AS chapter_id
FROM (
    SELECT c.clip_hash AS artifact_hash, 'clip' AS artifact_type,
           c.playback_id::text, NULL::text AS dvr_hash, NULL::text AS chapter_id
    FROM commodore.clips c
    WHERE c.tenant_id = sqlc.arg(tenant_id)::uuid AND c.clip_hash > sqlc.arg(after_hash)::text
    UNION ALL
    SELECT d.dvr_hash, 'dvr', d.playback_id::text, d.dvr_hash, NULL::text
    FROM commodore.dvr_recordings d
    WHERE d.tenant_id = sqlc.arg(tenant_id)::uuid AND d.dvr_hash > sqlc.arg(after_hash)::text
    UNION ALL
    SELECT v.vod_hash, CASE WHEN ch.chapter_id IS NOT NULL OR v.origin_type = 'dvr_chapter' THEN 'chapter' ELSE 'vod' END,
           COALESCE(ch.playback_id, v.playback_id)::text, ch.dvr_hash, ch.chapter_id
    FROM commodore.vod_assets v
    LEFT JOIN commodore.dvr_chapter_playback ch ON ch.artifact_hash = v.vod_hash AND ch.tenant_id = v.tenant_id
    WHERE v.tenant_id = sqlc.arg(tenant_id)::uuid AND v.vod_hash > sqlc.arg(after_hash)::text
    UNION ALL
    SELECT ch.artifact_hash, 'chapter', ch.playback_id::text, ch.dvr_hash, ch.chapter_id
    FROM commodore.dvr_chapter_playback ch
    WHERE ch.tenant_id = sqlc.arg(tenant_id)::uuid AND ch.artifact_hash > sqlc.arg(after_hash)::text
      AND NOT EXISTS (SELECT 1 FROM commodore.vod_assets v WHERE v.vod_hash = ch.artifact_hash AND v.tenant_id = ch.tenant_id)
) AS catalog
ORDER BY artifact_hash
LIMIT 501;
