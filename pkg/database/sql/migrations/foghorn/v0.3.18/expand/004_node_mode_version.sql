-- Each mode write of a replica at update feature level 2 raises mode_version;
-- memory and Redis take only a higher version, and the edge update flow writes
-- a mode only over the version it read. Rows an older replica wrote stay at 0.
ALTER TABLE foghorn.node_maintenance
    ADD COLUMN IF NOT EXISTS mode_version BIGINT NOT NULL DEFAULT 0;
