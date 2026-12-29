-- One row per applied operator repair that added segments whose media still
-- existed to a recording's segment ledger: who ran it, where the media came
-- from, and the rows it inserted. chapter_ids lists the chapters whose media
-- was rebuilt with those segments, settled_restore_attempts the operator
-- restores that published that media.
CREATE TABLE IF NOT EXISTS foghorn.operator_dvr_segment_repairs (
    repair_id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    artifact_hash VARCHAR(32) NOT NULL,
    actor_user_id TEXT NOT NULL,
    source TEXT NOT NULL CHECK (source IN ('edge', 'folder')),
    source_node_id TEXT,
    segment_names TEXT[] NOT NULL,
    segment_sequences BIGINT[] NOT NULL,
    filled_ms BIGINT NOT NULL,
    chapter_ids TEXT[] NOT NULL DEFAULT '{}',
    settled_restore_attempts UUID[] NOT NULL DEFAULT '{}',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_foghorn_operator_dvr_segment_repairs_artifact
    ON foghorn.operator_dvr_segment_repairs(tenant_id, artifact_hash, created_at);

-- Set on an operator restore that published a chapter's media rebuilt by an
-- operator segment repair: only such a restore settles the repair's segments.
ALTER TABLE foghorn.operator_asset_restores
    ADD COLUMN IF NOT EXISTS segment_repair BOOLEAN NOT NULL DEFAULT FALSE;

-- An operator's request that a recording's node list the segment files it
-- holds and upload those without a ledger row to their storage keys. Any
-- Foghorn replica may receive the node's report; the replica serving the
-- operator reads it here.
CREATE TABLE IF NOT EXISTS foghorn.dvr_segment_repair_edge_requests (
    request_id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    artifact_hash VARCHAR(32) NOT NULL,
    node_id TEXT NOT NULL,
    files JSONB NOT NULL DEFAULT '[]',
    error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    reported_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_foghorn_dvr_segment_repair_edge_requests_created
    ON foghorn.dvr_segment_repair_edge_requests(created_at ASC);
