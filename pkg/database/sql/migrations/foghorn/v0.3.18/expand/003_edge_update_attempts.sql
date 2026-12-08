-- Edge update attempts. Each update a replica at update feature level 1 sends
-- carries an attempt ID in ControlMessage.request_id, which Helmsman echoes on
-- its result, so a late result of an earlier attempt never ends a later one.
-- Rows that a replica below level 1 saved keep NULL attempt columns and are
-- matched as before.
ALTER TABLE foghorn.node_update_state
    ADD COLUMN IF NOT EXISTS attempt_id TEXT,
    ADD COLUMN IF NOT EXISTS attempt_includes_mist BOOLEAN,
    ADD COLUMN IF NOT EXISTS cluster_id VARCHAR(100),
    ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS operator_note TEXT;

-- Every update result a node delivered, saved before it is acknowledged.
CREATE TABLE IF NOT EXISTS foghorn.node_update_results (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    node_id VARCHAR(100) NOT NULL,
    delivery_id TEXT,
    attempt_id TEXT,
    target_release TEXT NOT NULL DEFAULT '',
    components JSONB NOT NULL DEFAULT '[]',
    outcome VARCHAR(16) NOT NULL,
    replica_id VARCHAR(255) NOT NULL DEFAULT '',
    received_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    superseded BOOLEAN NOT NULL DEFAULT false,
    CONSTRAINT chk_foghorn_node_update_results_outcome CHECK (outcome IN ('matched', 'unmatched', 'other_node')),
    CONSTRAINT chk_foghorn_node_update_results_components_array CHECK (jsonb_typeof(components) = 'array')
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_foghorn_node_update_results_delivery
    ON foghorn.node_update_results(node_id, delivery_id);
CREATE INDEX IF NOT EXISTS idx_foghorn_node_update_results_node
    ON foghorn.node_update_results(node_id, received_at DESC);
CREATE INDEX IF NOT EXISTS idx_foghorn_node_update_results_superseded_range
    ON foghorn.node_update_results(received_at ASC)
    WHERE superseded;

-- Every Mist package sent to a node, saved with the start of its update.
CREATE TABLE IF NOT EXISTS foghorn.node_mist_sends (
    node_id VARCHAR(100) NOT NULL,
    package TEXT NOT NULL,
    mist_version TEXT NOT NULL,
    target_release TEXT NOT NULL,
    attempt_id TEXT,
    first_sent_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_sent_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    unchanged_count INTEGER NOT NULL DEFAULT 0,
    next_retry_at TIMESTAMPTZ,
    PRIMARY KEY (node_id, package),
    CONSTRAINT chk_foghorn_node_mist_sends_unchanged_count CHECK (unchanged_count >= 0)
);

-- New edge updates start only while no live replica is below level 1.
ALTER TABLE foghorn.control_replicas
    ADD COLUMN IF NOT EXISTS update_feature_level INTEGER NOT NULL DEFAULT 0;
