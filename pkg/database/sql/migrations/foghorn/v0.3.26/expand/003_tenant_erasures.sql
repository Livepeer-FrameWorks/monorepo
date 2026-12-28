-- Erasing a closed account from this cell. A row fences the tenant: from
-- started_at no media, session or job row of it can be inserted, and from
-- closed_at no row of it at all, whoever the writer is.
CREATE TABLE IF NOT EXISTS foghorn.tenant_erasures (
    tenant_id        UUID PRIMARY KEY,
    started_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- When every artifact of the tenant in this cell was first seen deleted. A
    -- node's report that it dropped a copy counts from here, and so does the
    -- time in which an upload that was already authorized can still arrive.
    media_deleted_at TIMESTAMPTZ,
    -- When its media was gone and the deletion of its other rows began.
    closed_at        TIMESTAMPTZ
);

-- The assets of erased tenants by their opaque key. Thumbnail paths carry no
-- tenant, so the key is recorded before the row that names the tenant goes,
-- and a node that reports an old copy later is told to delete it.
CREATE TABLE IF NOT EXISTS foghorn.tenant_erasure_assets (
    asset_key     TEXT PRIMARY KEY,
    tenant_id     UUID NOT NULL,
    artifact_type TEXT NOT NULL,       -- clip, dvr, vod, chapter, or stream for a live stream
    swept_at      TIMESTAMPTZ          -- when its thumbnail directory was found empty for good
);
CREATE INDEX IF NOT EXISTS idx_foghorn_tenant_erasure_assets_tenant
    ON foghorn.tenant_erasure_assets(tenant_id, asset_key ASC);

-- What was written off when the media of an erased tenant was deleted: files on
-- a node that left the platform, and old object versions in a bucket whose
-- store does not list them.
CREATE TABLE IF NOT EXISTS foghorn.tenant_erasure_unconfirmed (
    tenant_id   UUID NOT NULL,
    kind        TEXT NOT NULL,          -- edge_copy, object_versions or thumbnail_versions
    name        TEXT NOT NULL,          -- the node or the bucket
    copies      BIGINT NOT NULL,
    detail      TEXT NOT NULL,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, kind, name)
);

-- Drops the insert of a row whose tenant is being erased (argument started) or
-- has no media left (argument closed).
CREATE OR REPLACE FUNCTION foghorn.skip_erased_tenant_row() RETURNS trigger AS $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM foghorn.tenant_erasures e
        WHERE e.tenant_id::text = NEW.tenant_id::text
          AND (TG_ARGV[0] = 'started' OR e.closed_at IS NOT NULL)
    ) THEN
        RETURN NULL;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- The same for a row that names only the asset.
CREATE OR REPLACE FUNCTION foghorn.skip_erased_asset_row() RETURNS trigger AS $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM foghorn.tenant_erasure_assets a
        JOIN foghorn.tenant_erasures e ON e.tenant_id = a.tenant_id
        WHERE a.asset_key = NEW.asset_key AND e.closed_at IS NOT NULL
    ) THEN
        RETURN NULL;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.admission_push_target_revisions;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.admission_push_target_revisions
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('started');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.artifact_creation_commands;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.artifact_creation_commands
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('started');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.artifact_event_outbox;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.artifact_event_outbox
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.artifacts;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.artifacts
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('started');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.domain_event_outbox;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.domain_event_outbox
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.freeze_publication_ledger;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.freeze_publication_ledger
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.ingest_admission_effects;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.ingest_admission_effects
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('started');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.ingest_close_tombstones;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.ingest_close_tombstones
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.ingest_offline_effects;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.ingest_offline_effects
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.ingest_sessions;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.ingest_sessions
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('started');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.managed_stream_active_cluster_outbox;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.managed_stream_active_cluster_outbox
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.media_object_authority_projection;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.media_object_authority_projection
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.node_admissions;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.node_admissions
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.operator_asset_restores;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.operator_asset_restores
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.processing_jobs;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.processing_jobs
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('started');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.processing_node_reservations;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.processing_node_reservations
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.pull_ingest_sessions;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.pull_ingest_sessions
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('started');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.push_target_status_outbox;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.push_target_status_outbox
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.signing_key_use_outbox;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.signing_key_use_outbox
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.source_projection_revision_counter;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.source_projection_revision_counter
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.stream_cleanup_obligation;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.stream_cleanup_obligation
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.tenant_authority_grants;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.tenant_authority_grants
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.tenant_authority_projection;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.tenant_authority_projection
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.tenant_trust_levels;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.tenant_trust_levels
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.thumbnail_active_pointer;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.thumbnail_active_pointer
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.thumbnail_task_assignment;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.thumbnail_task_assignment
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_asset ON foghorn.thumbnail_claim_counter;
CREATE TRIGGER skip_erased_asset BEFORE INSERT ON foghorn.thumbnail_claim_counter
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_asset_row();
