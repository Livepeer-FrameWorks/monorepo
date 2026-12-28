-- A restored artifact has an authority of its own, which names the deleted one it
-- takes the place of.
ALTER TABLE foghorn.media_object_authority_projection
    ADD COLUMN IF NOT EXISTS supersedes_artifact_id VARCHAR(255);
