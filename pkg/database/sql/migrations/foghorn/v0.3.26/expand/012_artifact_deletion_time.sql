-- updated_at of a deleted artifact is the time it was deleted: the purge and the
-- re-drive of node deletes count from it. A late report about its copies changes
-- the row and must not move that time.
CREATE OR REPLACE FUNCTION foghorn.keep_artifact_deletion_time() RETURNS trigger AS $$
BEGIN
    NEW.updated_at := OLD.updated_at;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS artifact_keep_deletion_time ON foghorn.artifacts;
CREATE TRIGGER artifact_keep_deletion_time
    BEFORE UPDATE ON foghorn.artifacts
    FOR EACH ROW
    WHEN (OLD.status = 'deleted' AND NEW.status = 'deleted' AND NEW.updated_at > OLD.updated_at)
    EXECUTE FUNCTION foghorn.keep_artifact_deletion_time();
