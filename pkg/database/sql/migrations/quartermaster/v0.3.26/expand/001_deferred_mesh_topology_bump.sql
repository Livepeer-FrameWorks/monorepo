-- A transaction that sets quartermaster.mesh_topology_bump to 'deferred' bumps
-- the revision itself, once, as its last statement when this function has
-- turned the setting into 'changed'. The revision is one row that every
-- topology change updates, so a long transaction must not hold it.
CREATE OR REPLACE FUNCTION quartermaster.bump_mesh_topology_state()
RETURNS TRIGGER AS $$
BEGIN
    IF COALESCE(current_setting('quartermaster.mesh_topology_bump', true), '') IN ('deferred', 'changed') THEN
        PERFORM set_config('quartermaster.mesh_topology_bump', 'changed', true);
    ELSE
        INSERT INTO quartermaster.mesh_topology_state (id, revision, updated_at)
        VALUES (TRUE, 1, NOW())
        ON CONFLICT (id)
        DO UPDATE SET revision = quartermaster.mesh_topology_state.revision + 1,
                      updated_at = NOW();
    END IF;

    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
