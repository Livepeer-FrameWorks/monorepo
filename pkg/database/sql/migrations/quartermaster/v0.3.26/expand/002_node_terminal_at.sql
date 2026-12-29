-- When the node was retired or evicted. NULL for a terminal node means unknown.
ALTER TABLE quartermaster.infrastructure_nodes
    ADD COLUMN IF NOT EXISTS terminal_at TIMESTAMPTZ;

-- terminal_at follows status: set when the node becomes retired or evicted, kept
-- while it stays either, cleared when it returns.
CREATE OR REPLACE FUNCTION quartermaster.set_node_terminal_at() RETURNS trigger AS $$
BEGIN
    IF COALESCE(NEW.status, '') NOT IN ('retired', 'evicted') THEN
        NEW.terminal_at := NULL;
    ELSIF TG_OP = 'INSERT' THEN
        NEW.terminal_at := COALESCE(NEW.terminal_at, clock_timestamp());
    ELSIF COALESCE(OLD.status, '') NOT IN ('retired', 'evicted') THEN
        NEW.terminal_at := clock_timestamp();
    ELSE
        NEW.terminal_at := OLD.terminal_at;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_qm_node_terminal_at ON quartermaster.infrastructure_nodes;
CREATE TRIGGER trg_qm_node_terminal_at
    BEFORE INSERT OR UPDATE OF status ON quartermaster.infrastructure_nodes
    FOR EACH ROW EXECUTE FUNCTION quartermaster.set_node_terminal_at();
