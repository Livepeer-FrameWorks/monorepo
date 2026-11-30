-- The version of the stored .dtsh index, so one that MistServer no longer
-- accepts can be found and replaced. NULL means unknown.
ALTER TABLE foghorn.artifacts
    ADD COLUMN IF NOT EXISTS dtsh_version BIGINT;

-- Replacing a stored index runs an attempt while that index stays in use, so
-- an active attempt no longer requires dtsh_synced to be false.
ALTER TABLE foghorn.artifacts
    DROP CONSTRAINT IF EXISTS chk_foghorn_artifacts_active_dtsh_state;
ALTER TABLE foghorn.artifacts
    ADD CONSTRAINT chk_foghorn_artifacts_active_dtsh_state
        CHECK (
            dtsh_sync_request_id IS NULL
            OR (dtsh_status IS NOT DISTINCT FROM 'in_progress'
                AND sync_status IS NOT DISTINCT FROM 'synced'
                AND COALESCE(artifact_type IN ('clip', 'vod') AND status = 'ready', false))
        ) NOT VALID;
