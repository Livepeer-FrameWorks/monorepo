-- Serves the reconcile pass that announces present copies no event has announced yet, which are few among the copies.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_artifact_nodes_unemitted
    ON foghorn.artifact_nodes(artifact_hash, node_id)
    WHERE is_orphaned = false AND last_emitted_version = 0;
