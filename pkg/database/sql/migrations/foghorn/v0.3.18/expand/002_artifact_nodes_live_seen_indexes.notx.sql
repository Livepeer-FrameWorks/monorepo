-- Serves the per-node stale-copy sweep: it reads only the node's live copies past the threshold, not its whole inventory.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_artifact_nodes_node_live_seen
    ON foghorn.artifact_nodes(node_id, last_seen_at ASC)
    WHERE is_orphaned = false;
-- Serves the global stale-copy sweep: it walks live copies oldest first without stepping over orphaned ones.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_artifact_nodes_live_seen
    ON foghorn.artifact_nodes(last_seen_at ASC)
    WHERE is_orphaned = false;
