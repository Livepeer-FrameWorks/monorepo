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

-- Set once a settle recorded in the chapter's provenance which segments the
-- published media holds (foghorn.dvr_chapter_unrecorded_restore_ms).
ALTER TABLE foghorn.operator_asset_restores
    ADD COLUMN IF NOT EXISTS provenance_recorded BOOLEAN NOT NULL DEFAULT FALSE;
-- The restores whose media no settle has described yet: the operator listing
-- of unrecorded restores reads only these, each artifact's together, and
-- answers from the index alone.
CREATE INDEX IF NOT EXISTS idx_foghorn_operator_asset_restores_unrecorded
    ON foghorn.operator_asset_restores(tenant_id, artifact_hash, committed_at)
    INCLUDE (restored_duration_ms)
    WHERE committed_at IS NOT NULL AND NOT provenance_recorded;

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

-- Neither a repair nor a node's report is written for a tenant whose media
-- is being erased.
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.operator_dvr_segment_repairs;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.operator_dvr_segment_repairs
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('started');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.dvr_segment_repair_edge_requests;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.dvr_segment_repair_edge_requests
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('started');

-- The media duration the latest operator restore of a chapter's published
-- media after the chapter's last finalize published, while the chapter's
-- provenance does not describe that media; NULL when it does. A plain restore
-- cannot say which segments its file holds, so until a settle records them
-- (provenance_recorded) the chapter's span, source_max_sequence and omitted
-- list describe the version before it: no reader counts a segment as held by
-- the chapter's artifact.
CREATE OR REPLACE FUNCTION foghorn.dvr_chapter_unrecorded_restore_ms(p_chapter_id text) RETURNS bigint AS $$
    SELECT CASE WHEN o.provenance_recorded THEN NULL ELSE COALESCE(o.restored_duration_ms, 0) END
    FROM foghorn.dvr_chapters c
    JOIN foghorn.artifacts p ON p.artifact_hash = c.artifact_hash
    JOIN foghorn.operator_asset_restores o
      ON o.tenant_id = p.tenant_id AND o.artifact_hash = c.playback_artifact_hash AND o.committed_at IS NOT NULL
     AND o.committed_at > COALESCE(c.finalize_started_at, 'epoch'::timestamptz)
    WHERE c.chapter_id = p_chapter_id
    ORDER BY o.committed_at DESC
    LIMIT 1;
$$ LANGUAGE sql STABLE;
