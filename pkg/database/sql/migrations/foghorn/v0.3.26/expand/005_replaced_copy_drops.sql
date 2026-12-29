-- The read-through relay block caches each node last reported. They are not
-- node copies and no routing reads them; a replace of an artifact tells every
-- node listed here to drop its blocks, and asset inspect lists them.
CREATE TABLE IF NOT EXISTS foghorn.node_relay_caches (
    node_id VARCHAR(100) NOT NULL,
    artifact_hash VARCHAR(32) NOT NULL,
    asset_type VARCHAR(10) NOT NULL,
    total_size_bytes BIGINT NOT NULL DEFAULT 0 CHECK (total_size_bytes >= 0),
    cached_bytes BIGINT NOT NULL DEFAULT 0 CHECK (cached_bytes >= 0),
    reported_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (node_id, artifact_hash, asset_type)
);
CREATE INDEX IF NOT EXISTS idx_foghorn_node_relay_caches_artifact ON foghorn.node_relay_caches(artifact_hash);

-- Per artifact and node, the latest request to drop what the node holds of a
-- previous version of the artifact, replaced under its hash, and the node's
-- answer. 'told' has no answer yet; a told or refused request is sent again
-- until the node answers dropped or not_held, or the artifact's current
-- version changes.
CREATE TABLE IF NOT EXISTS foghorn.replaced_copy_drops (
    artifact_hash VARCHAR(32) NOT NULL REFERENCES foghorn.artifacts(artifact_hash) ON DELETE CASCADE,
    node_id VARCHAR(100) NOT NULL,
    tenant_id UUID NOT NULL,
    current_size_bytes BIGINT NOT NULL CHECK (current_size_bytes > 0),
    -- Token of the current version's stored object (ObjectVersion); '' when
    -- the request named only the size.
    current_object_version TEXT NOT NULL DEFAULT '',
    request_id TEXT NOT NULL DEFAULT '',
    outcome TEXT NOT NULL DEFAULT 'told' CHECK (outcome IN ('told', 'dropped', 'not_held', 'refused')),
    reason TEXT NOT NULL DEFAULT '',
    held_size_bytes BIGINT NOT NULL DEFAULT 0,
    relay_cache_bytes BIGINT NOT NULL DEFAULT 0,
    tell_count INT NOT NULL DEFAULT 0,
    told_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    answered_at TIMESTAMPTZ,
    PRIMARY KEY (artifact_hash, node_id)
);
CREATE INDEX IF NOT EXISTS idx_foghorn_replaced_copy_drops_open
    ON foghorn.replaced_copy_drops(node_id, told_at) WHERE outcome IN ('told', 'refused');

-- Per artifact and peer cell, the latest replaced version this origin cell
-- told the peer about. The peer's own nodes relay the media from this cell's
-- storage and only the peer can tell them to drop the previous version. A
-- pending notice is sent again until the peer answers it.
CREATE TABLE IF NOT EXISTS foghorn.replaced_version_peer_notices (
    artifact_hash VARCHAR(32) NOT NULL REFERENCES foghorn.artifacts(artifact_hash) ON DELETE CASCADE,
    peer_cluster_id VARCHAR(100) NOT NULL,
    tenant_id UUID NOT NULL,
    current_size_bytes BIGINT NOT NULL CHECK (current_size_bytes > 0),
    current_object_version TEXT NOT NULL DEFAULT '',
    outcome TEXT NOT NULL DEFAULT 'pending' CHECK (outcome IN ('pending', 'answered')),
    last_error TEXT NOT NULL DEFAULT '',
    tell_count INT NOT NULL DEFAULT 0,
    told_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    answered_at TIMESTAMPTZ,
    PRIMARY KEY (artifact_hash, peer_cluster_id)
);
CREATE INDEX IF NOT EXISTS idx_foghorn_replaced_version_peer_notices_pending
    ON foghorn.replaced_version_peer_notices(told_at ASC) WHERE outcome = 'pending';

-- A replaced version of an artifact's media that this cell's nodes and its
-- peer cells are still to be told of. Written in the transaction that makes
-- the version current, so a restart before the telling loses nothing; a chapter
-- finalized again waits here ('awaiting_key') until its new object is stored
-- and the version is known.
CREATE TABLE IF NOT EXISTS foghorn.replaced_version_fanouts (
    artifact_hash VARCHAR(32) PRIMARY KEY REFERENCES foghorn.artifacts(artifact_hash) ON DELETE CASCADE,
    tenant_id UUID NOT NULL,
    keep_node_id VARCHAR(100) NOT NULL DEFAULT '',
    current_size_bytes BIGINT NOT NULL CHECK (current_size_bytes > 0),
    current_object_version TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK (state IN ('awaiting_key', 'pending', 'done')),
    nodes_told BOOLEAN NOT NULL DEFAULT false,
    last_error TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_foghorn_replaced_version_fanouts_pending
    ON foghorn.replaced_version_fanouts(updated_at ASC) WHERE state = 'pending';
