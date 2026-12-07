-- While edge_update_hold_until lies in the future, no Foghorn starts an edge
-- update for the cluster. The control-cell move sets it before it checks the
-- current cell for open updates, and the move or the refusal clears it; it
-- ends by itself when neither happens.
ALTER TABLE quartermaster.infrastructure_clusters
    ADD COLUMN IF NOT EXISTS edge_update_hold_until TIMESTAMPTZ;
