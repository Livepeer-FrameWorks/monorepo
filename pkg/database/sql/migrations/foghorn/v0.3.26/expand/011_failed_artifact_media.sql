-- Whether any media of an artifact is recorded: a stored object, a finished
-- upload, a copy on a node, or the segments a recording or a chapter is
-- made from. A failed artifact with media follows the customer's retention; one
-- without is cleaned up by its age.
CREATE OR REPLACE FUNCTION foghorn.artifact_has_media(p_artifact_hash text) RETURNS boolean AS $$
    SELECT EXISTS (
        SELECT 1 FROM foghorn.artifacts a
        LEFT JOIN foghorn.vod_metadata v ON v.artifact_hash = a.artifact_hash
        WHERE a.artifact_hash = p_artifact_hash AND (
            COALESCE(a.active_object_key, '') <> '' OR COALESCE(a.s3_url, '') <> ''
            OR a.sync_status = 'synced' OR v.original_s3_key IS NOT NULL OR v.vod_completion_descriptor IS NOT NULL
            OR EXISTS (SELECT 1 FROM foghorn.artifact_nodes n WHERE n.artifact_hash = a.artifact_hash AND n.is_orphaned = false)
            OR EXISTS (SELECT 1 FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash
                       AND s.status NOT IN ('reclaimed', 'deleted_local', 'lost_local'))
            OR EXISTS (SELECT 1 FROM foghorn.dvr_chapters c
                       JOIN foghorn.dvr_segments s ON s.artifact_hash = c.artifact_hash
                            AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
                       WHERE c.playback_artifact_hash = a.artifact_hash AND s.status NOT IN ('reclaimed', 'deleted_local', 'lost_local'))
        )
    );
$$ LANGUAGE sql STABLE;
