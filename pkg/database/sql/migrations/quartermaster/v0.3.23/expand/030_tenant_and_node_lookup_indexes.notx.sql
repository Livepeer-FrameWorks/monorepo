-- A tenant suspension or containment reads the enrollment tokens issued to the
-- tenant and those of the clusters it owns; a node eviction updates the
-- instances of one node.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_qm_bootstrap_tokens_tenant
    ON quartermaster.bootstrap_tokens(tenant_id);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_qm_bootstrap_tokens_cluster
    ON quartermaster.bootstrap_tokens(cluster_id);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_qm_service_instances_node_id
    ON quartermaster.service_instances(node_id);
