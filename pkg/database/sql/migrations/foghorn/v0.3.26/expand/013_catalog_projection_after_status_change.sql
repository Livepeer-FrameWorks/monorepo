-- A change of status (a deletion, a finished recording) is projected to the
-- catalog with the next pass: the delay that earlier failed projections of the
-- artifact left does not apply to it.
CREATE OR REPLACE FUNCTION foghorn.bump_artifact_catalog_revision() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        NEW.catalog_revision := GREATEST(COALESCE(NEW.catalog_revision, 0), 4503599627370496);
    ELSE
        NEW.catalog_revision := GREATEST(OLD.catalog_revision + 1, 4503599627370496);
        IF OLD.status IS DISTINCT FROM NEW.status THEN
            NEW.catalog_next_attempt_at := NULL;
            NEW.catalog_projection_attempts := 0;
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
