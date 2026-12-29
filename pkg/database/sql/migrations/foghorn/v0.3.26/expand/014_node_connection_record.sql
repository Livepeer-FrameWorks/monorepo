-- From when every edge that connects to this cell has a row in
-- node_control_fence_counter: the latest time counts. No row here: since the
-- database was created. infinity: an edge without a row can have connected at
-- any time.
CREATE TABLE IF NOT EXISTS foghorn.node_connection_record (
    complete_since TIMESTAMPTZ PRIMARY KEY
);

-- Releases before v0.3.0 wrote no row in node_control_fence_counter for an edge
-- that connected. A database that a CLI created carries created_release and never
-- ran one of them. Any other is complete from now on, once the sequence that
-- those releases register with is gone.
DO $$
BEGIN
    IF to_regclass('public._schema_baseline') IS NOT NULL
       AND EXISTS (SELECT 1 FROM public._schema_baseline b
                   WHERE b.floor = 'v0.3.0' AND to_jsonb(b)->>'created_release' IS NOT NULL)
       AND NOT EXISTS (SELECT 1 FROM foghorn.media_authority_restore_fence)
       OR EXISTS (SELECT 1 FROM foghorn.node_connection_record) THEN
        RETURN;
    END IF;
    INSERT INTO foghorn.node_connection_record (complete_since)
    VALUES (CASE WHEN to_regclass('foghorn.node_control_fence_seq') IS NULL THEN clock_timestamp() ELSE 'infinity' END)
    ON CONFLICT (complete_since) DO NOTHING;
END $$;

-- A restored database has lost the rows written after its backup. The time is
-- the end of the hour, so that a fence raised repeatedly adds one row an hour.
CREATE OR REPLACE FUNCTION foghorn.restart_node_connection_record() RETURNS trigger AS $$
BEGIN
    INSERT INTO foghorn.node_connection_record (complete_since)
    VALUES (date_trunc('hour', clock_timestamp()) + INTERVAL '1 hour')
    ON CONFLICT (complete_since) DO NOTHING;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS restart_node_connection_record ON foghorn.media_authority_restore_fence;
CREATE TRIGGER restart_node_connection_record
    AFTER INSERT OR UPDATE ON foghorn.media_authority_restore_fence
    FOR EACH ROW EXECUTE FUNCTION foghorn.restart_node_connection_record();
