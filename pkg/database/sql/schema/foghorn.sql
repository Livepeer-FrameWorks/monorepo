-- ============================================================================
-- FOGHORN SCHEMA - MEDIA PLANE & ARTIFACT ORCHESTRATION
-- ============================================================================
-- Manages artifact lifecycle, storage distribution, and node orchestration.
-- Business registry (tenant, stream, metadata) is owned by Commodore.
-- See: docs/architecture/clips-dvr.md for full architecture details.
-- ============================================================================

CREATE SCHEMA IF NOT EXISTS foghorn;

-- ============================================================================
-- EXTENSIONS
-- ============================================================================

CREATE EXTENSION IF NOT EXISTS "uuid-ossp";
CREATE EXTENSION IF NOT EXISTS "pgcrypto";

-- ============================================================================
-- UNIFIED ARTIFACT MODEL
-- ============================================================================
-- Storage model:
--   artifacts      = cold storage state (S3 is authoritative, 1 row per artifact)
--   artifact_nodes = warm storage cache (which nodes have copies, N rows per artifact)
-- ============================================================================

-- Unified artifact lifecycle table (cold storage = S3 is authoritative)
CREATE TABLE IF NOT EXISTS foghorn.artifacts (
    -- ===== IDENTITY =====
    artifact_hash VARCHAR(32) PRIMARY KEY,
    artifact_type VARCHAR(10) NOT NULL,     -- 'clip', 'dvr', 'vod', 'chapter'

    -- ===== DENORMALIZED FIELDS (authoritative source: Commodore) =====
    -- Cached here for operational efficiency (stream routing, rehydration, Decklog events)
    stream_internal_name VARCHAR(255),      -- Source stream identifier (denormalized from Commodore)
    internal_name VARCHAR(64),              -- Artifact routing name (vod+<internal_name>)
    stream_id UUID,                         -- Public stream ID (for DVR local path reconstruction)
    tenant_id UUID NOT NULL,                -- Tenant owning the artifact (required)
    user_id UUID,                           -- User who created the artifact (for Decklog events)
    origin_cluster_id VARCHAR(100),         -- Which cluster originally created the artifact (NULL = local)
    storage_cluster_id VARCHAR(100),        -- Which cluster's S3 actually holds the bytes; NULL = same as origin_cluster_id
    federated_pointer BOOLEAN NOT NULL DEFAULT false, -- Metadata-only row adopted from another cluster; no local catalog ownership
    -- A federated-pointer purge crosses an object-store call and therefore cannot
    -- hold a database lock for its whole lifetime. The token/lease pair is the
    -- durable ownership fence between the short DB claim and later settlement.
    federated_purge_token UUID,
    federated_purge_lease_until TIMESTAMPTZ,
    -- Stable age anchor for federated-pointer retirement. Ordinary metadata,
    -- inventory, and access writers intentionally never touch this value.
    federated_purge_eligible_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- STABLE billing attribution captured at WRITE time (never recomputed from mutable tenant routing at read):
    -- TRUE means the bytes are durable on THIS cell's local S3 backend and are billable by this provider. Set
    -- when a local mint is claimed/completed or a VOD is uploaded to local S3; left FALSE for playback-federation
    -- adopted-remote rows (bytes on another provider's backend). Cross-provider settlement is the RFC's scope.
    durable_backend_local BOOLEAN NOT NULL DEFAULT false,
    -- Deterministic fingerprint (BackendFingerprint over kind/bucket/endpoint/region/prefix) of the immutable local
    -- store these bytes were written to, recorded when storage is ASSIGNED (upload/artifact creation; freeze at claim).
    -- Cleanup deletes locally ONLY on an EXACT match against the cell's current store and fails closed otherwise
    -- (empty/legacy or a mismatch after a forbidden repoint → retained, never a guessed-store delete). Legacy NULL rows
    -- are adopted once at boot; a remote-owned row routes via the federation delegate, never this column.
    backend_id TEXT,

    -- ===== LIFECYCLE STATE =====
    status VARCHAR(50) DEFAULT 'requested',
        -- VOD/clip:  requested, queued, uploading, completing, processing, ready, failed, deleted
        -- DVR:       requested, starting, recording, finalizing,
        --            completed, completed_partial, failed, deleted
    error_message TEXT,
    request_id UUID,                        -- Original request tracking

    -- ===== STORAGE METRICS =====
    size_bytes BIGINT,
    manifest_path VARCHAR(500),             -- HLS/DASH manifest (DVR/clip)
    format VARCHAR(20),                     -- Container format: mp4, m3u8, webm, etc. (set at creation)

    -- ===== COLD STORAGE (S3 = AUTHORITATIVE) =====
    storage_location VARCHAR(20) DEFAULT 'pending',
        -- pending: not yet stored anywhere
        -- local: only on node(s), not synced to S3
        -- freezing: being uploaded to S3
        -- s3: frozen to S3; warm copies served via Helmsman read-through relay
    s3_url VARCHAR(500),
    sync_status VARCHAR(20) DEFAULT 'pending',
        -- pending: not synced
        -- in_progress: syncing
        -- synced: on S3
        -- failed: sync error (retryable)
        -- lost_local: local source gone before any sync; terminal tombstone, never retried
    sync_error TEXT,
    last_sync_attempt TIMESTAMP,
    -- Outstanding sync-attempt identity: the (request_id [SERVER-MINTED attempt id], node_id [authenticated connection]) of the in-flight
    -- attempt, set when a row transitions to sync_status='in_progress' (freeze permission granted /
    -- reconciler dispatch). The request_id is minted by Foghorn at permission time and echoed by the node;
    -- authentication is the authenticated node connection; this pair is a causal/idempotency binding, NOT a
    -- secret capability. A SyncComplete is applied
    -- ONLY when it matches this EXACT (request_id, node_id) attempt and the row is still in_progress, so
    -- a duplicate, stale, or wrong-attempt completion is a guarded no-op. The artifact-owner tenant_id
    -- also scopes every completion read/write as PARTITION SCOPING sourced from the locked row
    -- (satisfying the tenant-filter rule). Cleared when the attempt terminates (sync completion success
    -- or failure, stale-freeze recovery) and when the artifact is deleted (VOD DeleteVod), so a late
    -- completion for an abandoned/terminal attempt matches nothing.
    sync_request_id VARCHAR(200),
    sync_node_id VARCHAR(100),
    -- Server-derived CANONICAL descriptor selected when this attempt is claimed (freeze permission /
    -- reconciler dispatch). It is the STABLE identity from which the attempt-scoped STAGING key
    -- (sync_object_key + '.staging.' + sync_request_id) and the immutable published key are derived; the
    -- node's presigned PUT targets STAGING, never this key. Retained across attempts for key derivation.
    sync_object_key TEXT,
    -- The IMMUTABLE, attempt-versioned key of the CURRENT durable object (sync_object_key + '.att-' +
    -- <publishing attempt id>). Completion PUBLISHES by promoting the verified staging object to a fresh
    -- candidate key and then FLIPPING this pointer in the same transaction — so a promote never overwrites a
    -- served object, and a rollback leaves the previous pointer (and its object) untouched. This is the
    -- authoritative read/delete address: s3_url and vod_metadata.s3_key are kept in sync with it. NULL for
    -- legacy rows (fall back to s3_url / sync_object_key). The superseded object from a re-publish is enqueued
    -- for durable cleanup at commit.
    active_object_key TEXT,
    -- The IMMUTABLE, attempt-versioned key of the current .dtsh index (control.FreezePublishDtshKey =
    -- sync_object_key + '.dtsh.att-' + attempt). Version-addressed like the media object (NOT co-located at a
    -- fixed <media>.dtsh) so a late/duplicate attempt writes a DIFFERENT key and can never overwrite the live
    -- index before losing its CAS. Reads use this key; NULL legacy rows fall back to <active_object_key>.dtsh.
    active_dtsh_key TEXT,
    failure_count INT NOT NULL DEFAULT 0,
    frozen_at TIMESTAMP,
    dtsh_synced BOOLEAN DEFAULT FALSE,      -- True if .dtsh index was synced
    -- Version of the stored .dtsh index, as its MistServer wrote it. NULL = unknown; 0 = written before its
    -- format had a version. An index older than the cell's MistServers require is rebuilt and replaced.
    dtsh_version BIGINT,
    -- Incremental .dtsh sync attempt identity. A .dtsh sync runs on an ALREADY-SYNCED artifact
    -- (the main upload finished; the Mist index arrived after), so it can't reuse the main
    -- sync_status/sync_request_id attempt. This is its OWN attempt: set to 'in_progress' with the
    -- request/node when TriggerDtshSync dispatches, and a DtshSync completion (success OR failure)
    -- is applied ONLY when it matches this exact attempt — so a stale/duplicate/wrong-node dtsh
    -- completion can neither flip dtsh_synced nor advance chapter reclaim. Cleared on any terminal
    -- transition; a 'failed' attempt is retryable (dtsh_failure_count drives backoff).
    dtsh_status VARCHAR(20),                 -- NULL | in_progress | failed (synced is recorded on dtsh_synced)
    dtsh_sync_request_id VARCHAR(200),
    dtsh_sync_node_id VARCHAR(100),
    dtsh_last_attempt TIMESTAMP,
    dtsh_failure_count INT NOT NULL DEFAULT 0,

    -- ===== DVR-SPECIFIC TIMING =====
    started_at TIMESTAMP,
    ended_at TIMESTAMP,
    duration_seconds INTEGER,
    duration_ms BIGINT,                     -- Precise measured duration (ms) for clip/VOD from the processing output; NULL for DVR (second-granularity only, from duration_seconds)
    tracks JSONB,                           -- Finalized A/V track summary captured from the completion-validated ProcessingJobResult (the processing+<hash> job's accepted RECORDING_END); durable source for the Commodore catalog projection
    -- Commodore catalog projection revisions. catalog_revision is a source-owned monotonic
    -- revision advanced from the row's prior value by a trigger on every catalog-relevant
    -- change (distinct values even for same-millisecond updates). catalog_synced_rev is the last
    -- revision the reconciler confirmed Commodore has covered. The reconciler projects any
    -- row with catalog_revision > catalog_synced_rev (oldest revision first) and advances the
    -- watermark ONLY on confirmed coverage, so every authoritative row is eventually covered
    -- and a same-revision/not-found result never falsely marks a row synchronized.
    catalog_revision BIGINT NOT NULL DEFAULT 0,
    catalog_synced_rev BIGINT NOT NULL DEFAULT 0,
    catalog_capture_times_synced_rev BIGINT NOT NULL DEFAULT 0,
    -- Projection quarantine: when the reconciler can't build a valid snapshot for a row
    -- (unsupported type, malformed persisted tracks), it records the offending revision +
    -- reason here instead of falsely advancing catalog_synced_rev (which would claim
    -- Commodore coverage it never got). The scan skips rows at/below catalog_quarantined_rev;
    -- a later re-mutation bumps catalog_revision above it and re-enqueues the row.
    catalog_quarantined_rev BIGINT NOT NULL DEFAULT 0,
    catalog_quarantine_error TEXT,

    -- ===== THUMBNAIL STATE =====
    has_thumbnails BOOLEAN DEFAULT FALSE,   -- True after THUMBNAIL_UPDATED upload completes (DVR sprite sheets)
    -- The cluster whose Chandler serves the thumbnail — the tenant's OFFICIAL durable cluster the winning assignment
    -- projected to, NOT necessarily storage_cluster_id (bytes) or origin_cluster_id (provenance). Recorded at projection
    -- settlement alongside has_thumbnails (same catalog-revision bump). NULL = legacy/unprojected → readers COALESCE to
    -- storage/origin. Evidence-based, so a BYOC/cross-cell artifact links the correct Chandler.
    thumbnail_serving_cluster_id VARCHAR(100),

    -- ===== ACCESS TRACKING =====
    access_count INTEGER DEFAULT 0,
    last_accessed_at TIMESTAMP,

    -- ===== RETENTION =====
    retention_until TIMESTAMP,              -- When artifact should be soft-deleted; for DVR computed at FinalizeDVR as ended_at + dvr_retention_days*24h
    operator_retain_until TIMESTAMPTZ,        -- Support hold overrides automatic expiry independently of tenant retention policy.

    -- ===== DVR POLICY SNAPSHOT (DVR rows only) =====
    -- Captured at DVR start so finalize months later applies the same policy
    -- even if the tenant's tier changed during a long-running stream.
    dvr_window_seconds   INTEGER,           -- resolved live DVR window (Mist targetAge); also passed in DVRConfig
    dvr_chapter_mode     VARCHAR(32),       -- chapter mode the sweeper materializes; NULL = live rewind only, nothing kept
    dvr_chapter_interval INTEGER,           -- interval_seconds for fixed_interval mode
    dvr_retention_days   INTEGER,           -- per-class cascade snapshot (Commodore-resolved); NULL = keep forever
    dvr_chapter_backfill_complete BOOLEAN NOT NULL DEFAULT false, -- terminal chapter index materialized through ended_at
    dvr_processes_json   TEXT,              -- Tenant's live thumbnail MistProc config snapshot for the dvr+ rolling-DVR surface (resolved at StartDVR)
    -- Durable DVR start-dispatch descriptor (DVR rows only). Persisted with the 'requested'->'starting'
    -- transition: the target storage node plus every field needed to rebuild the DVRStartRequest, and a
    -- 'state' key ('pending' = start dispatched, awaiting node ack; 'stop_pending' = a compensating stop
    -- must be drained). jobs.DVRStartingRecoveryJob reads it to idempotently re-dispatch (or finalize) a
    -- recording whose node ack never arrived, so a 'starting' row is never permanently strandable.
    dvr_start_dispatch   JSONB,
    -- Ingest session (foghorn.ingest_sessions.id) this recording is bound to. A same-node
    -- reconnect is a new session id → a new recording; PUSH_INPUT_CLOSE finalizes the
    -- recording for exactly the closing session. See migration 045.
    ingest_generation    UUID,

    -- ===== ORIGIN / VISIBILITY =====
    -- origin_type identifies *how* this artifact was produced. NULL or
    -- 'upload' for ordinary VOD uploads, 'dvr_chapter' for the hidden
    -- canonical .mkv produced by chapter finalization, 'clip_source'
    -- reserved for future clip-source bookkeeping. origin_id is the
    -- domain id (e.g. chapter_id) that uniquely identifies the source
    -- when origin_type is set.
    origin_type     VARCHAR(32),
    origin_id       VARCHAR(64),
    -- Why a deleted artifact was deleted: 'retention' = its horizon passed,
    -- 'other' = somebody or another rule asked for it, NULL = nothing shows which,
    -- and the media stays.
    -- Media deleted by retention is freed only once Commodore confirmed that the
    -- horizon was the customer's choice (purge_verdict 'purge'); 'keep' means it
    -- was not, and the media waits for a restore.
    deletion_cause  VARCHAR(16),
    purge_verdict   VARCHAR(8),
    -- library_visible=false hides the artifact from user-facing library
    -- listings (e.g. chapter-origin artifacts) without affecting playback
    -- resolution through the explicit artifact path.
    library_visible BOOLEAN NOT NULL DEFAULT TRUE,

    -- ===== TIMESTAMPS =====
    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW(),

    CONSTRAINT chk_foghorn_artifacts_federated_purge_pair
        CHECK ((federated_purge_token IS NULL) = (federated_purge_lease_until IS NULL)),
    CONSTRAINT chk_foghorn_artifacts_federated_purge_scope
        CHECK (federated_purge_token IS NULL OR (federated_pointer = true AND status = 'deleted'))
);

-- ============================================================================
-- ARTIFACT INDEXES
-- ============================================================================

CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_type ON foghorn.artifacts(artifact_type);
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_status ON foghorn.artifacts(status);
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_storage ON foghorn.artifacts(storage_location);
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_sync ON foghorn.artifacts(sync_status);
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_created_range ON foghorn.artifacts(created_at ASC);
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_request_id ON foghorn.artifacts(request_id);
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_frozen_range ON foghorn.artifacts(frozen_at ASC) WHERE frozen_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_dvr_backfill_pending_range
    ON foghorn.artifacts(ended_at ASC, artifact_hash)
    WHERE artifact_type = 'dvr'
      AND status IN ('completed', 'completed_partial', 'failed', 'ready')
      AND ended_at IS NOT NULL
      AND dvr_chapter_mode IS NOT NULL
      AND dvr_chapter_mode != ''
      AND dvr_chapter_backfill_complete = false;
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_stream_internal ON foghorn.artifacts(stream_internal_name);
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_ingest_generation ON foghorn.artifacts(ingest_generation) WHERE ingest_generation IS NOT NULL;
-- Thumbnail backfill scan: published clips/VODs without a thumbnail, oldest first.
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_missing_thumbnails_range
    ON foghorn.artifacts(created_at ASC)
    WHERE status = 'ready' AND artifact_type IN ('vod', 'clip') AND has_thumbnails IS NOT TRUE;
-- Delete fan-out to relay caches: clips/VODs/chapters deleted within the window, newest first.
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_deleted_relay_cacheable_range
    ON foghorn.artifacts(updated_at ASC)
    WHERE status = 'deleted' AND artifact_type IN ('clip', 'vod', 'chapter');
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_federated_purge_recovery_range
    ON foghorn.artifacts(federated_purge_lease_until ASC)
    WHERE federated_pointer = true
      AND status = 'deleted'
      AND federated_purge_token IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_federated_purge_eligibility_range
    ON foghorn.artifacts(federated_purge_eligible_at ASC, artifact_hash)
    WHERE federated_pointer = true
      AND status IN ('ready', 'deleted');
-- Drives the catalog-projection scan. Ordered by catalog_synced_rev (projection age) so the
-- reconciler serves the LEAST-RECENTLY-PROJECTED rows first, not the least-recently-mutated:
-- a continuously-mutating cohort (e.g. active DVRs minting revisions on every segment) can't
-- stay at the head of the queue and starve rows behind it. catalog_revision provides secondary
-- ordering within a watermark cohort; correctness does not require it to be globally unique.
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_catalog_projection
    ON foghorn.artifacts(catalog_synced_rev, catalog_revision)
    WHERE catalog_revision > catalog_synced_rev;

-- catalog_next_attempt_at backs off a row the reconciler couldn't project (Commodore RPC
-- failure, or the catalog row isn't registered yet). Without it, such a row never advances its
-- watermark and — since the scan is oldest-watermark-first + LIMIT batch — a cluster of stuck
-- rows would head-of-line block newer artifacts every pass. The reconciler stamps it on a
-- non-advancing outcome and the scan skips rows still in backoff, so newer rows always get a
-- turn while stuck rows are retried periodically. A change of status clears it, so a deletion
-- does not wait for the delay of an earlier failure. It is NOT a snapshot-projected column, so
-- writing it does not advance the catalog revision.
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS catalog_next_attempt_at TIMESTAMPTZ;
-- Consecutive failed projection attempts, driving EXPONENTIAL backoff. A fixed backoff shorter
-- than the reconcile interval would leave a permanently-failing row eligible again before every
-- pass (re-filling the batch and starving newer rows); exponential growth quickly pushes a
-- genuinely-stuck row out to a long backoff so newer rows always get a turn. Reset to 0 on a
-- successful projection.
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS catalog_projection_attempts INTEGER NOT NULL DEFAULT 0;
-- Aggregate version of the artifact's domain events. Every transition that publishes a
-- clip, recording, or upload event (and a chapter event, on its parent recording)
-- increments it in the transition's transaction; the row lock it takes makes version
-- order equal commit order across Foghorn replicas. It is independent of
-- catalog_revision, which advances only on catalog-projected field changes.
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS revision BIGINT NOT NULL DEFAULT 0;
-- Media identity of the stored index: the media object key
-- (COALESCE(NULLIF(active_object_key, ''), sync_object_key)) the index at
-- active_dtsh_key was built from. Every index publish sets it, and an index
-- whose key is not the current media's is not served. NULL: stored before the
-- identity was recorded.
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS dtsh_media_key TEXT;
-- The media object key the outstanding .dtsh attempt was built from, set at
-- its claim. Its completion publishes only while that key is still the
-- current media's.
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS dtsh_sync_media_key TEXT;
-- Stored-index verification: dtsh_verified_for is the (index key, media key,
-- catalog duration) the stored index was last read against, so a changed
-- index, media or duration is read again. dtsh_problem_kind/dtsh_problem say
-- why the index does not describe its media (unreadable | duration |
-- identity), NULL when it does. dtsh_repair_attempts counts the rebuilds the
-- verifier queued for an index found bad; dtsh_repair_after holds the next one
-- back. Past the attempt limit the index is reported, never rebuilt again.
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS dtsh_verified_for TEXT;
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS dtsh_problem_kind VARCHAR(16);
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS dtsh_problem TEXT;
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS dtsh_repair_attempts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS dtsh_repair_after TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_capture_projection
    ON foghorn.artifacts(origin_cluster_id,catalog_synced_rev,catalog_revision)
    WHERE artifact_type='dvr' AND catalog_revision>catalog_capture_times_synced_rev;

-- Source-owned per-artifact catalog revision. Updates to one artifact serialize on its row,
-- so OLD+1 is the ordering domain Commodore actually compares and cannot regress across
-- Yugabyte sessions. The BEFORE UPDATE trigger skips watermark-only writes
-- (catalog_synced_rev changed) so the reconciler advancing the watermark doesn't re-dirty
-- the row (which would loop forever).
CREATE OR REPLACE FUNCTION foghorn.bump_artifact_catalog_revision() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        NEW.catalog_revision := GREATEST(COALESCE(NEW.catalog_revision, 0), 4503599627370496);
    ELSE
        NEW.catalog_revision := GREATEST(OLD.catalog_revision + 1, 4503599627370496);
        IF OLD.status IS DISTINCT FROM NEW.status THEN
            NEW.catalog_next_attempt_at := NULL;
            NEW.catalog_projection_attempts := 0;
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS artifact_catalog_revision_ins ON foghorn.artifacts;
CREATE TRIGGER artifact_catalog_revision_ins
    BEFORE INSERT ON foghorn.artifacts
    FOR EACH ROW EXECUTE FUNCTION foghorn.bump_artifact_catalog_revision();

-- Only bump when a field the catalog snapshot actually projects changes — so routine node
-- reports (which touch updated_at/access_count/last_seen for every stored artifact every
-- ~10s) do NOT re-dirty every row and starve the bounded reconciler batch. The
-- catalog_synced_rev guard also skips the reconciler's own watermark write.
DROP TRIGGER IF EXISTS artifact_catalog_revision_upd ON foghorn.artifacts;
CREATE TRIGGER artifact_catalog_revision_upd
    BEFORE UPDATE ON foghorn.artifacts
    FOR EACH ROW
    WHEN (
        OLD.catalog_synced_rev IS NOT DISTINCT FROM NEW.catalog_synced_rev
        AND (
            OLD.artifact_type IS DISTINCT FROM NEW.artifact_type
            OR OLD.status IS DISTINCT FROM NEW.status
            OR OLD.size_bytes IS DISTINCT FROM NEW.size_bytes
            OR OLD.duration_ms IS DISTINCT FROM NEW.duration_ms
            OR OLD.duration_seconds IS DISTINCT FROM NEW.duration_seconds
            OR OLD.tracks IS DISTINCT FROM NEW.tracks
            OR OLD.started_at IS DISTINCT FROM NEW.started_at
            OR OLD.ended_at IS DISTINCT FROM NEW.ended_at
            OR OLD.sync_status IS DISTINCT FROM NEW.sync_status
            OR OLD.dtsh_synced IS DISTINCT FROM NEW.dtsh_synced
            OR OLD.frozen_at IS DISTINCT FROM NEW.frozen_at
            OR OLD.storage_location IS DISTINCT FROM NEW.storage_location
            OR OLD.storage_cluster_id IS DISTINCT FROM NEW.storage_cluster_id
            OR OLD.has_thumbnails IS DISTINCT FROM NEW.has_thumbnails
            OR OLD.thumbnail_serving_cluster_id IS DISTINCT FROM NEW.thumbnail_serving_cluster_id
            OR OLD.retention_until IS DISTINCT FROM NEW.retention_until
            OR OLD.error_message IS DISTINCT FROM NEW.error_message
        )
    )
    EXECUTE FUNCTION foghorn.bump_artifact_catalog_revision();

-- Terminal-state / freeze-attempt-identity contract. When an artifact transitions to a terminal status
-- (deleted/expired/aborted) via ANY writer (VOD/clip delete, retention, DVR/chapter cascade, abort
-- recovery, purge), clear the outstanding freeze + .dtsh attempt identity so a late completion for the
-- abandoned attempt matches nothing and stale recovery can never rewrite the terminal row. sync_object_key
-- is RETAINED so the purge sweep can free an object whose PUT lands after deletion. Centralized here so
-- every terminal writer is covered without touching each site.
CREATE OR REPLACE FUNCTION foghorn.clear_sync_identity_on_terminal() RETURNS trigger AS $$
BEGIN
    -- Before clearing the attempt identity, durably enqueue the abandoned attempt's STAGING objects AND its
    -- published CANDIDATE (+ co-located .dtsh) for cleanup: once the request ids are NULL, purge can no longer
    -- DERIVE these keys, so a PUT/promote that landed for the abandoned attempt would leak. The MAIN attempt
    -- enqueues all FOUR keys it can produce (a main upload can BUNDLE a .dtsh, staged at <k>.dtsh.staging.<req>
    -- and promoted to <k>.dtsh.att-<req>), mirroring control.applySyncCompletionFailure's enqueue set:
    -- staging <k>.staging.<req>; .dtsh staging <k>.dtsh.staging.<req>; media candidate <k>.att-<req>;
    -- .dtsh candidate <k>.dtsh.att-<req>.
    -- backend_id carries the artifact's recorded owner (OLD.backend_id) onto each queued key: these staging objects
    -- live on the artifact's OWN store, so the strict cleanup worker resolves that recorded backend rather than the
    -- current store. NULL only for a legacy artifact not yet adopted (the worker then retains the row, never guesses).
    IF OLD.sync_object_key IS NOT NULL AND OLD.sync_object_key <> '' THEN
        IF OLD.sync_request_id IS NOT NULL AND OLD.sync_request_id <> '' THEN
            INSERT INTO foghorn.staging_cleanup_queue (object_key, backend_id) VALUES
                (OLD.sync_object_key || '.staging.' || OLD.sync_request_id, OLD.backend_id),
                (OLD.sync_object_key || '.dtsh.staging.' || OLD.sync_request_id, OLD.backend_id),
                (OLD.sync_object_key || '.att-' || OLD.sync_request_id, OLD.backend_id),
                (OLD.sync_object_key || '.dtsh.att-' || OLD.sync_request_id, OLD.backend_id)
            ON CONFLICT (object_key) DO NOTHING;
        END IF;
        IF OLD.dtsh_sync_request_id IS NOT NULL AND OLD.dtsh_sync_request_id <> '' THEN
            INSERT INTO foghorn.staging_cleanup_queue (object_key, backend_id) VALUES
                (OLD.sync_object_key || '.dtsh.staging.' || OLD.dtsh_sync_request_id, OLD.backend_id),
                (OLD.sync_object_key || '.dtsh.att-' || OLD.dtsh_sync_request_id, OLD.backend_id)
            ON CONFLICT (object_key) DO NOTHING;
        END IF;
    END IF;
    NEW.sync_request_id := NULL;
    NEW.sync_node_id := NULL;
    NEW.dtsh_sync_request_id := NULL;
    NEW.dtsh_sync_node_id := NULL;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS artifact_clear_sync_identity_on_terminal ON foghorn.artifacts;
-- WHEN gates on OLD identity: the production VOD/clip delete clears NEW.sync_request_id in the SAME terminal
-- UPDATE, so a NEW-gated predicate would never fire and the staging/candidate keys would be lost.
CREATE TRIGGER artifact_clear_sync_identity_on_terminal
    BEFORE UPDATE ON foghorn.artifacts
    FOR EACH ROW
    WHEN (
        NEW.status IN ('deleted', 'expired', 'aborted')
        AND OLD.status IS DISTINCT FROM NEW.status
        AND (OLD.sync_request_id IS NOT NULL OR OLD.sync_node_id IS NOT NULL
             OR OLD.dtsh_sync_request_id IS NOT NULL OR OLD.dtsh_sync_node_id IS NOT NULL)
    )
    EXECUTE FUNCTION foghorn.clear_sync_identity_on_terminal();

-- A terminal artifact has no sync running: an aborted multipart upload, a delete during a freeze, or a DVR
-- deleted while recording otherwise keeps sync_status='in_progress' (and storage_location='freezing') forever.
-- Settle it to 'failed' on the terminal transition, for every terminal writer. Retry selection only reads
-- status='ready' rows, so a settled terminal row is never retried.
CREATE OR REPLACE FUNCTION foghorn.settle_sync_status_on_terminal() RETURNS trigger AS $$
BEGIN
    NEW.sync_status := 'failed';
    NEW.sync_error := COALESCE(NULLIF(NEW.sync_error, ''), 'artifact reached ' || NEW.status || ' before sync completed');
    IF NEW.storage_location = 'freezing' THEN
        NEW.storage_location := 'local';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS artifact_settle_sync_status_on_terminal ON foghorn.artifacts;
CREATE TRIGGER artifact_settle_sync_status_on_terminal
    BEFORE UPDATE ON foghorn.artifacts
    FOR EACH ROW
    WHEN (
        NEW.status IN ('deleted', 'expired', 'aborted')
        AND OLD.status IS DISTINCT FROM NEW.status
        AND NEW.sync_status = 'in_progress'
    )
    EXECUTE FUNCTION foghorn.settle_sync_status_on_terminal();

-- Scoped invariants for the freeze-attempt state machine:
--   1. the main AND the .dtsh request_id/node_id pairs are each set/cleared TOGETHER (no half-identity).
--   2. a terminal artifact holds NO active attempt identity — ALL FOUR columns null (trigger enforces on write).
--   3. an active main freeze identity implies the freezing/in-progress state with a bound descriptor.
ALTER TABLE foghorn.artifacts
    DROP CONSTRAINT IF EXISTS chk_foghorn_artifacts_sync_identity_paired;
ALTER TABLE foghorn.artifacts
    ADD CONSTRAINT chk_foghorn_artifacts_sync_identity_paired
        CHECK ((sync_request_id IS NULL) = (sync_node_id IS NULL));
ALTER TABLE foghorn.artifacts
    DROP CONSTRAINT IF EXISTS chk_foghorn_artifacts_dtsh_identity_paired;
ALTER TABLE foghorn.artifacts
    ADD CONSTRAINT chk_foghorn_artifacts_dtsh_identity_paired
        CHECK ((dtsh_sync_request_id IS NULL) = (dtsh_sync_node_id IS NULL));
ALTER TABLE foghorn.artifacts
    DROP CONSTRAINT IF EXISTS chk_foghorn_artifacts_terminal_no_identity;
ALTER TABLE foghorn.artifacts
    ADD CONSTRAINT chk_foghorn_artifacts_terminal_no_identity
        CHECK (
            status NOT IN ('deleted', 'expired', 'aborted')
            OR (sync_request_id IS NULL AND sync_node_id IS NULL
                AND dtsh_sync_request_id IS NULL AND dtsh_sync_node_id IS NULL)
        );
-- NULL-safe: a CHECK passes on NULL, so the governing columns are compared with IS NOT DISTINCT FROM /
-- IS FALSE (never bare '=') — a NULL status/storage_location/sync_status can no longer let an
-- active identity slip through. The descriptor must be present AND non-blank (trimmed).
ALTER TABLE foghorn.artifacts
    DROP CONSTRAINT IF EXISTS chk_foghorn_artifacts_active_freeze_state;
ALTER TABLE foghorn.artifacts
    ADD CONSTRAINT chk_foghorn_artifacts_active_freeze_state
        CHECK (
            sync_request_id IS NULL
            OR (status IS NOT DISTINCT FROM 'ready'
                AND storage_location IS NOT DISTINCT FROM 'freezing'
                AND sync_status IS NOT DISTINCT FROM 'in_progress'
                AND NULLIF(BTRIM(sync_object_key), '') IS NOT NULL)
        );
-- An active .dtsh attempt runs on an already-synced CLIP or VOD. It stores the first index, or replaces an
-- older one that stays in use (dtsh_synced) until the attempt completes. Whole-DVR
-- .dtsh sync was retired (a DVR is reclaimed segment-wise; its chapters freeze as their own VOD artifacts), so
-- a DVR row may never hold an active .dtsh identity. NULL-safe: the lifecycle sub-expression is COALESCEd to
-- false so a NULL status/artifact_type cannot let a NULL/processing/failed/requested artifact hold one.
ALTER TABLE foghorn.artifacts
    DROP CONSTRAINT IF EXISTS chk_foghorn_artifacts_active_dtsh_state;
ALTER TABLE foghorn.artifacts
    ADD CONSTRAINT chk_foghorn_artifacts_active_dtsh_state
        CHECK (
            dtsh_sync_request_id IS NULL
            OR (dtsh_status IS NOT DISTINCT FROM 'in_progress'
                AND sync_status IS NOT DISTINCT FROM 'synced'
                AND COALESCE(artifact_type IN ('clip', 'vod') AND status = 'ready', false))
        );

CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_internal_name ON foghorn.artifacts(internal_name);
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_tenant ON foghorn.artifacts(tenant_id) WHERE tenant_id IS NOT NULL;
-- Tenant thumbnail export walks a tenant's artifacts that have thumbnails in hash order.
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_tenant_thumbnails
    ON foghorn.artifacts(tenant_id, artifact_hash ASC) WHERE has_thumbnails = true;
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_user ON foghorn.artifacts(user_id) WHERE user_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_retention_range ON foghorn.artifacts(retention_until ASC) WHERE retention_until IS NOT NULL;
-- The purge pages through the retention deletions it has no verdict for yet by their hash, and the retention scan
-- through what failed without a horizon by its age.
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_unconfirmed_purge_range
    ON foghorn.artifacts(artifact_hash ASC)
    WHERE status = 'deleted' AND deletion_cause = 'retention' AND purge_verdict IS NULL;
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_failed_without_horizon_range
    ON foghorn.artifacts(created_at ASC, artifact_hash ASC)
    WHERE status = 'failed' AND retention_until IS NULL;

CREATE TABLE IF NOT EXISTS foghorn.operator_retention_audit (
    audit_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    actor_user_id TEXT NOT NULL,
    artifact_hash VARCHAR(32) NOT NULL,
    root_artifact_hash VARCHAR(32) NOT NULL,
    requested_until TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS foghorn.operator_asset_restores (
    tenant_id UUID NOT NULL,
    artifact_hash VARCHAR(32) NOT NULL,
    sha256 TEXT NOT NULL,
    attempt_id UUID NOT NULL UNIQUE,
    source_size_bytes BIGINT NOT NULL CHECK (source_size_bytes > 0),
    backend_id TEXT NOT NULL,
    previous_object_key TEXT NOT NULL,
    candidate_key TEXT NOT NULL,
    actor_user_id TEXT NOT NULL,
    committed_by TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL,
    committed_at TIMESTAMPTZ,
    upload_id TEXT,
    -- The media duration a repair published and the catalog duration of the
    -- media it replaced. A probe holds stored media to the published duration
    -- while the restore is in effect.
    restored_duration_ms BIGINT,
    replaced_duration_ms BIGINT,
    -- Set on a restore that published a chapter's media rebuilt by an
    -- operator segment repair: only such a restore settles the repair's
    -- segments.
    segment_repair BOOLEAN NOT NULL DEFAULT FALSE,
    -- Set once a settle recorded in the chapter's provenance which segments
    -- the published media holds (foghorn.dvr_chapter_unrecorded_restore_ms).
    provenance_recorded BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (tenant_id, artifact_hash, sha256)
);
-- The restores whose media no settle has described yet: the operator listing
-- of unrecorded restores reads only these, each artifact's together, and
-- answers from the index alone.
CREATE INDEX IF NOT EXISTS idx_foghorn_operator_asset_restores_unrecorded
    ON foghorn.operator_asset_restores(tenant_id, artifact_hash, committed_at)
    INCLUDE (restored_duration_ms)
    WHERE committed_at IS NOT NULL AND NOT provenance_recorded;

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

CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_storage_cluster ON foghorn.artifacts(storage_cluster_id, sync_status) WHERE storage_cluster_id IS NOT NULL;
-- Idempotent chapter finalization: at most one chapter-origin artifact
-- per chapter_id. Retries reuse the existing row via ON CONFLICT.
CREATE UNIQUE INDEX IF NOT EXISTS uq_foghorn_artifacts_chapter_origin
    ON foghorn.artifacts(origin_id) WHERE origin_type = 'dvr_chapter';
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_origin
    ON foghorn.artifacts(origin_type, origin_id) WHERE origin_type IS NOT NULL;

-- ============================================================================
-- WARM STORAGE DISTRIBUTION (NODE CACHES)
-- ============================================================================

-- Tracks which nodes have local copies of artifacts
CREATE TABLE IF NOT EXISTS foghorn.artifact_nodes (
    -- ===== IDENTITY =====
    artifact_hash VARCHAR(32) NOT NULL REFERENCES foghorn.artifacts(artifact_hash) ON DELETE CASCADE,
    node_id VARCHAR(100) NOT NULL,

    -- ===== NODE-SPECIFIC STORAGE =====
    file_path VARCHAR(500),
    base_url VARCHAR(500),                  -- Node base URL for routing
    size_bytes BIGINT,                      -- Size on this node (may differ during sync)

    -- ===== DVR SEGMENT TRACKING (PER-NODE) =====
    segment_count INT DEFAULT 0,
    segment_bytes BIGINT DEFAULT 0,

    -- ===== HEALTH TRACKING =====
    access_count BIGINT DEFAULT 0,          -- Best-effort local access count
    last_accessed TIMESTAMP,                -- Last access time on this node
    last_seen_at TIMESTAMP DEFAULT NOW(),
    -- Node-clock time captured with the node observation that established this
    -- copy (inventory or SyncComplete). Server-constructed origin/discovery
    -- placements use 0 because they are not ordered against a node deletion.
    -- Kept as an integer so ArtifactDeleted never compares clocks or SQL zones.
    inventory_reported_at_ms BIGINT NOT NULL DEFAULT 0
        CONSTRAINT chk_artifact_nodes_inventory_reported_at_ms CHECK (inventory_reported_at_ms >= 0),
    is_orphaned BOOLEAN DEFAULT false,      -- Not seen in recent node reports
    cached_at TIMESTAMP,                    -- When cached locally (for warm duration tracking)

    -- ===== PRESENCE ROLE (of this node's local copy) =====
    -- 'origin' = the full file written locally by the recording/processing sidecar
    -- that produced it; eligible to serve cross-cluster peer-relay reads when
    -- is_complete=true. This is a producer/serving role, not the durable copy (that
    -- lives in object storage). 'cache' = a copy synced from S3; never authoritative
    -- for peer-relay.
    role TEXT NOT NULL DEFAULT 'cache' CHECK (role IN ('origin', 'cache')),
    -- Writer-authoritative: only flipped true by a finalizer that knows the
    -- file is fully written (clip create, processing finalize, DVR chapter
    -- finalize — each registers its own VOD artifact hash). Polling never
    -- sets this.
    is_complete BOOLEAN NOT NULL DEFAULT false,

    -- CAPTURE marker (from the per-copy version counter): the version of the last node-copy
    -- event EMITTED for this row — a present event (GAINED/UPDATED) records the live version, a
    -- LOST records 0. So 0 = "no present event emitted" (never emitted, or last event was LOST).
    -- The reconcile pass re-emits =0 present rows so every present copy gets its GAINED once —
    -- this is emission CORRECTNESS (healing rows created by non-emitting writers: DVR-start /
    -- reconciler / segment inserts), NOT loss recovery.
    --
    -- The durable, authoritative record of which nodes hold a copy is THIS table itself,
    -- re-asserted by every node's ~10s report (UPSERT) and read directly by the media plane for
    -- routing / serving / peer-relay. The ClickHouse artifact_node_copy_current table is a
    -- DERIVED ANALYTICS projection (the library "node copies" panel only) — nothing operational
    -- reads it. So a wiped projection is NOT a scenario to design around: it merely omits
    -- still-present stable copies from that analytics panel until they next transition. There is
    -- deliberately no reseed mechanism, and none is needed.
    last_emitted_version BIGINT NOT NULL DEFAULT 0,

    PRIMARY KEY (artifact_hash, node_id)
);

-- Whole-node artifact report ordering. Foghorn issues each node control connection a monotonic
-- per-node ownership fence when it registers; a report is ordered by
-- (connection_fence, report_seq), where report_seq is the sidecar's per-connection counter. Each
-- poller report persists on its own goroutine, so DB commit order is not report order; the
-- upsert/orphan paths advance the watermark via an atomic compare-and-set (DO UPDATE only when the
-- incoming pair beats the stored one) and drop any report that loses. A reconnect gets a strictly
-- higher fence and supersedes; a delayed report from a superseded connection loses. This is an
-- ownership fence, restart-safe without wall-clock ordering. The counter row is the same key at
-- which the fence is compared, avoiding Yugabyte's session-cached sequence ranges.
CREATE TABLE IF NOT EXISTS foghorn.node_control_fence_counter (
    node_id VARCHAR(100) PRIMARY KEY,
    value BIGINT NOT NULL CHECK (value >= 4503599627370496 AND value < 9007199254740992)
);

-- From when every edge that connects to this cell has a row in
-- node_control_fence_counter: the latest time counts. No row here: since the
-- database was created. infinity: an edge without a row can have connected at
-- any time.
CREATE TABLE IF NOT EXISTS foghorn.node_connection_record (
    complete_since TIMESTAMPTZ PRIMARY KEY
);

-- Per-node high-water mark of the last APPLIED (connection_fence, seq). The durable backstop for
-- the in-memory acceptance gate; an internal/eviction mutation persists unversioned and bypasses it.
CREATE TABLE IF NOT EXISTS foghorn.node_artifact_report_watermark (
    node_id VARCHAR(100) PRIMARY KEY,
    connection_fence BIGINT NOT NULL,
    seq BIGINT NOT NULL
);

-- Per-copy node-clock tombstone. Whole-inventory reports lock this row before
-- writing placement, while point deletions advance it in the same statement as
-- removing placement. This prevents an older asynchronously committed report
-- from resurrecting a copy the node has already deleted. A watermark persists
-- across legitimate reacquisition so still-older messages remain fenced; the
-- artifact foreign key is its lifecycle/retention boundary.
CREATE TABLE IF NOT EXISTS foghorn.artifact_node_deletion_watermark (
    artifact_hash VARCHAR(32) NOT NULL REFERENCES foghorn.artifacts(artifact_hash) ON DELETE CASCADE,
    node_id VARCHAR(100) NOT NULL,
    deleted_at_ms BIGINT NOT NULL DEFAULT 0
        CONSTRAINT chk_artifact_node_deletion_watermark_time CHECK (deleted_at_ms >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (artifact_hash, node_id)
);

-- ============================================================================
-- ARTIFACT NODE INDEXES
-- ============================================================================

CREATE INDEX IF NOT EXISTS idx_foghorn_artifact_nodes_node ON foghorn.artifact_nodes(node_id);

CREATE INDEX IF NOT EXISTS idx_foghorn_artifact_nodes_orphan_expiry
    ON foghorn.artifact_nodes (last_seen_at ASC)
    WHERE is_orphaned = true;

CREATE INDEX IF NOT EXISTS idx_foghorn_artifact_nodes_orphaned ON foghorn.artifact_nodes(is_orphaned) WHERE is_orphaned = true;
CREATE INDEX IF NOT EXISTS idx_foghorn_artifact_nodes_seen_range ON foghorn.artifact_nodes(last_seen_at ASC);
CREATE INDEX IF NOT EXISTS idx_foghorn_artifact_nodes_cached_range ON foghorn.artifact_nodes(cached_at ASC);
-- Peer-fallback resolver filters on (artifact_hash, role='origin',
-- is_complete=true, is_orphaned=false). Include is_orphaned in the
-- partial predicate so orphaned-but-not-cleaned rows stay out of the
-- index and don't dilute selectivity during heartbeat lulls.
CREATE INDEX IF NOT EXISTS idx_foghorn_artifact_nodes_origin_complete
    ON foghorn.artifact_nodes(artifact_hash)
    WHERE role = 'origin' AND is_complete = true AND is_orphaned = false;
-- Serves the reconcile pass that announces present copies no event has announced yet, which are few among the copies.
CREATE INDEX IF NOT EXISTS idx_foghorn_artifact_nodes_unemitted
    ON foghorn.artifact_nodes(artifact_hash, node_id)
    WHERE is_orphaned = false AND last_emitted_version = 0;
-- Serves the per-node stale-copy sweep: it reads only the node's live copies past the threshold, not its whole inventory.
CREATE INDEX IF NOT EXISTS idx_foghorn_artifact_nodes_node_live_seen
    ON foghorn.artifact_nodes(node_id, last_seen_at ASC)
    WHERE is_orphaned = false;
-- Serves the global stale-copy sweep: it walks live copies oldest first without stepping over orphaned ones.
CREATE INDEX IF NOT EXISTS idx_foghorn_artifact_nodes_live_seen
    ON foghorn.artifact_nodes(last_seen_at ASC)
    WHERE is_orphaned = false;

-- ============================================================================
-- DVR PER-SEGMENT LEDGER
-- ============================================================================
-- Durable record of every recorded segment for DVR/always-on streams.
-- Foghorn is the source of truth; sidecar reports segments via control stream.
-- Segments are recovery-source durability for chapter finalization: a chapter's
-- canonical .mkv VOD artifact is remuxed from a bounded range in this ledger,
-- then the segments reclaim once the chapter is frozen.
-- ============================================================================

CREATE TABLE IF NOT EXISTS foghorn.dvr_segments (
    artifact_hash    VARCHAR(32) NOT NULL REFERENCES foghorn.artifacts(artifact_hash) ON DELETE CASCADE,
    segment_name     TEXT NOT NULL,
    sequence         BIGINT NOT NULL,            -- Foghorn-assigned monotonic per artifact
    media_start_ms   BIGINT NOT NULL,
    media_end_ms     BIGINT NOT NULL,
    duration_ms      BIGINT NOT NULL,
    size_bytes       BIGINT,
    s3_key           TEXT NOT NULL,
    status           VARCHAR(20) NOT NULL DEFAULT 'pending',
        -- pending | uploaded | failed_upload | deleted_local | orphan_unreachable | lost_local | reclaimed
    drop_reason      VARCHAR(32),
        -- disk_pressure | retention_expired | operator_cleanup | upload_failed | upload_unfinished
        -- | node_removed | chapter_reclaim | other reasons a node reports
        -- A lost_local row with upload_unfinished is a presumed loss: its
        -- file may still be on the recording node. Every other lost_local
        -- reason is proof of loss.
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    uploaded_at      TIMESTAMPTZ,
    deleted_local_at TIMESTAMPTZ,
    dropped_at       TIMESTAMPTZ,
    node_id          TEXT,
        -- The node whose disk holds the segment: the node that recorded it,
        -- or the one that last offered it again. NULL on rows recorded
        -- before the column existed.
    PRIMARY KEY (artifact_hash, segment_name),
    CONSTRAINT chk_foghorn_dvr_segments_status CHECK (status IN (
        'pending', 'uploaded', 'failed_upload',
        'deleted_local', 'orphan_unreachable',
        'lost_local', 'reclaimed'
    ))
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_foghorn_dvr_segments_sequence
    ON foghorn.dvr_segments(artifact_hash, sequence);
CREATE INDEX IF NOT EXISTS idx_foghorn_dvr_segments_media_order
    ON foghorn.dvr_segments(artifact_hash, media_start_ms, sequence);
CREATE INDEX IF NOT EXISTS idx_foghorn_dvr_segments_evictable
    ON foghorn.dvr_segments(artifact_hash, status, media_end_ms)
    WHERE status = 'uploaded';
CREATE INDEX IF NOT EXISTS idx_foghorn_dvr_segments_pending
    ON foghorn.dvr_segments(artifact_hash, status, created_at)
    WHERE status IN ('pending', 'failed_upload');
-- Operator DVR pressure: the unuploaded backlog, and bytes uploaded and
-- segments lost within a window.
CREATE INDEX IF NOT EXISTS idx_foghorn_dvr_segments_unuploaded_range
    ON foghorn.dvr_segments(created_at ASC) INCLUDE (size_bytes)
    WHERE status IN ('pending', 'failed_upload');
CREATE INDEX IF NOT EXISTS idx_foghorn_dvr_segments_uploaded_range
    ON foghorn.dvr_segments(uploaded_at ASC) INCLUDE (size_bytes)
    WHERE uploaded_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_foghorn_dvr_segments_lost_range
    ON foghorn.dvr_segments(dropped_at ASC)
    WHERE status = 'lost_local';

-- ============================================================================
-- DVR CHAPTERS - RANGE METADATA + FINALIZATION STATE MACHINE
-- ============================================================================
-- A chapter is a (start_ms, end_ms) slice that the finalization queue
-- remuxes to a canonical .mkv VOD artifact (referenced via
-- playback_artifact_hash). The sidecar never writes chapter manifests;
-- chapter playback uses the chapter artifact's standard VOD path.
-- See: docs/architecture/dvr-continuous-archive.md
-- ============================================================================

CREATE TABLE IF NOT EXISTS foghorn.dvr_chapters (
    chapter_id             VARCHAR(32) PRIMARY KEY,
    artifact_hash          VARCHAR(32) NOT NULL REFERENCES foghorn.artifacts(artifact_hash) ON DELETE CASCADE,
    mode                   VARCHAR(32) NOT NULL,
        -- window_sized_chapters | fixed_interval
    interval_seconds       INTEGER,
    start_ms               BIGINT NOT NULL,
    end_ms                 BIGINT NOT NULL,
    is_current             BOOLEAN NOT NULL DEFAULT false,
    state                  VARCHAR(32) NOT NULL DEFAULT 'open',
        -- open | closed | finalizing | finalized | frozen | reclaimed
        -- | failed_source_missing | failed_permanent
    playback_artifact_hash VARCHAR(32) REFERENCES foghorn.artifacts(artifact_hash) ON DELETE SET NULL,
    playback_id            VARCHAR(32),
        -- Commodore-minted public playback key (cached). Authoritative
        -- mapping lives in commodore.dvr_chapter_playback; this column
        -- avoids a per-row Commodore fan-out from the chapter list resolver.
    finalize_attempts      INTEGER NOT NULL DEFAULT 0,
        -- Monotonic dispatch identity. Every progress/failure/retry/completion
        -- predicates on this value; finalize_node_id alone cannot distinguish
        -- two attempts sent to the same recording-origin node.
    frozen_at              TIMESTAMPTZ,
        -- Set when state transitions to 'frozen' (artifact + .dtsh durably
        -- on S3).
    finalize_started_at    TIMESTAMPTZ,
    finalize_node_id       VARCHAR(100),
        -- Node this finalize attempt was dispatched to. Persisted at
        -- MarkChapterFinalizing (before the node can report) so the result +
        -- progress handlers bind the reporting connection to the assignment —
        -- a chapter-finalize job is routed around processing_jobs, so this is
        -- its only reporting-node authorization anchor.
    finalize_processes_json TEXT,
        -- Token-free, fully resolved process snapshot for the current
        -- finalize_attempts value. Foghorn signs and verifies the exact
        -- Livepeer contract from this durable snapshot.
    last_failure_reason    TEXT,
    reclaim_started_at     TIMESTAMPTZ,
    segment_count          INTEGER NOT NULL DEFAULT 0,
    has_gaps               BOOLEAN NOT NULL DEFAULT false,
    actual_media_start_ms  BIGINT,
    actual_media_end_ms    BIGINT,
        -- Actual MKV span = [first_owned_segment.media_start_ms,
        -- last_owned_segment.media_end_ms). May differ from the scheduled
        -- start_ms/end_ms when chapter boundaries don't align with
        -- segment boundaries. Populated at MarkChapterFinalized; player
        -- timeline uses these so video.currentTime maps to wall-clock
        -- without drift.
    created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    finalize_attempts_at_reset INTEGER NOT NULL DEFAULT 0,
        -- finalize_attempts when an operator last reset the failed chapter
        -- to 'closed'. The finalize retry budget counts only the attempts
        -- above it, so finalize_attempts stays monotonic across resets.
    last_finalize_node_id  VARCHAR(100),
    last_finalize_ended_at TIMESTAMPTZ,
        -- Node of the finalize attempt that ended last (finalized, failed or
        -- returned to 'closed') and when it ended. finalize_node_id is cleared
        -- at that point; these keep the node's late process reports about the
        -- chapter's processing+ stream attributable to the tenant for a day.
    source_max_sequence    BIGINT,
        -- Highest ledger sequence among the segments the current finalize
        -- attempt sent. Segments insert under the parent recording's lock with
        -- the next sequence, so a segment recorded after the dispatch is above
        -- it. With the actual media span it bounds the segments the finalized
        -- artifact holds, the only ones the reclaim sweep may delete. NULL for
        -- chapters finalized before the column existed.
    source_omitted_sequences BIGINT[] NOT NULL DEFAULT '{}',
        -- Ledger sequences of the segments in the chapter's range that the
        -- current finalize attempt left out: not yet in storage, or lost. The
        -- finalized artifact lacks them even inside its media span. Reclaim
        -- keeps them; one that later reaches storage finalizes the chapter
        -- again.
    CONSTRAINT chk_foghorn_dvr_chapters_mode CHECK (mode IN (
        'window_sized_chapters', 'fixed_interval'
    )),
    CONSTRAINT chk_foghorn_dvr_chapters_state CHECK (state IN (
        'open', 'closed', 'finalizing', 'finalized', 'frozen',
        'reclaimed', 'failed_source_missing', 'failed_permanent'
    )),
    CONSTRAINT chk_foghorn_dvr_chapters_range CHECK (end_ms > start_ms),
    -- A finalize-node assignment is valid ONLY while the chapter is actively finalizing. Every transition out
    -- of 'finalizing' (finalized/closed/failed) clears finalize_node_id, so a retired node can never authorize
    -- a later transition. Encoded as an invariant, not just enforced procedurally. last_finalize_node_id
    -- authorizes no transition; it only attributes the ended attempt's late reports.
    CONSTRAINT chk_foghorn_dvr_chapters_finalize_node CHECK (finalize_node_id IS NULL OR state = 'finalizing')
);

CREATE INDEX IF NOT EXISTS idx_foghorn_dvr_chapters_artifact
    ON foghorn.dvr_chapters(artifact_hash, start_ms);
CREATE INDEX IF NOT EXISTS idx_foghorn_dvr_chapters_current
    ON foghorn.dvr_chapters(artifact_hash) WHERE is_current = true;
CREATE INDEX IF NOT EXISTS idx_foghorn_dvr_chapters_pending
    ON foghorn.dvr_chapters(state)
    WHERE state IN ('closed', 'finalizing');
CREATE INDEX IF NOT EXISTS idx_foghorn_dvr_chapters_reclaim
    ON foghorn.dvr_chapters(state, reclaim_started_at)
    WHERE state = 'frozen';
CREATE INDEX IF NOT EXISTS idx_foghorn_dvr_chapters_playback_id
    ON foghorn.dvr_chapters(playback_id) WHERE playback_id IS NOT NULL;
-- Operator chapter health: finalize failures within a window.
CREATE INDEX IF NOT EXISTS idx_foghorn_dvr_chapters_failed_range
    ON foghorn.dvr_chapters(last_finalize_ended_at ASC) INCLUDE (state)
    WHERE state IN ('failed_source_missing', 'failed_permanent');

-- Durable ingest-session identity: one publisher connection = (tenant, node, Mist
-- connector PID), fenced by the start trigger UUID/time. Minted on the accepted
-- PUSH_REWRITE (PID from the X-PID header), ended on PUSH_INPUT_CLOSE carrying the
-- same PID; each DVR recording binds to a session id so a same-node reconnect is a new
-- session. The row is the durable ingest-session authority used across reconnects.
CREATE TABLE IF NOT EXISTS foghorn.ingest_sessions (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id              UUID NOT NULL,
    node_id                VARCHAR(100) NOT NULL,
    stream_internal_name   VARCHAR(255) NOT NULL,
    connector_pid          BIGINT NOT NULL CHECK (connector_pid > 0),
    start_trigger_uuid     VARCHAR(64) NOT NULL CHECK (start_trigger_uuid <> ''),
    publisher_lease_epoch BIGINT NOT NULL DEFAULT 0 CONSTRAINT chk_ingest_publisher_lease_epoch CHECK (publisher_lease_epoch >= 0),
    started_at_unix_millis BIGINT NOT NULL CHECK (started_at_unix_millis > 0),
    started_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ended_at               TIMESTAMPTZ,
    buffer_ended_at        TIMESTAMPTZ,
    ingest_disconnected_at TIMESTAMPTZ,
    ingest_disconnect_requested_at TIMESTAMPTZ,
    ended_at_unix_millis   BIGINT,
    ended_reason           VARCHAR(64),
    -- Virtual media cluster this session was ADMITTED into, captured at mint. Placement claim,
    -- renewal, and release all replay this value rather than re-resolving the node's current
    -- cluster, so a node reassigned mid-session cannot strand the claim it was admitted under.
    ingest_cluster_id      VARCHAR(100),
    -- Signed authority generation and immutable live-process policy accepted for this publisher.
    -- The object/tenant versions fence audit and replay; the process snapshot is the durable
    -- STREAM_PROCESS answer across Foghorn restart and must never be replaced by a later bundle
    -- while this generation remains active.
    media_authority_id      VARCHAR(255),
    media_authority_version BIGINT,
    tenant_authority_version BIGINT,
    processes_json          TEXT NOT NULL DEFAULT '',
    -- Admission-time tenant cap snapshot. Zero means uncapped. Retained for audit and
    -- diagnostics; current admissions do not replay this value after the generation is created.
    capacity_max_streams     INTEGER NOT NULL DEFAULT 0,
    -- Durable DVR start intent (StartDVR inputs) for a record:true session, set at admission
    -- before the push is approved; DVRIntentRecovery replays the start if the async StartDVR
    -- was lost to a crash. NULL for a non-recording session.
    dvr_intent             JSONB,
    -- DVRIntentRecovery bookkeeping: leased-attempt counter (diagnostic; retries are UNBOUNDED while
    -- the session is active — there is no attempt cap), per-attempt HA-safe lease/backoff, and an
    -- explicit operator-visible terminal error (set ONLY for an undecodable payload).
    dvr_intent_attempts    INT NOT NULL DEFAULT 0,
    dvr_intent_lease_until TIMESTAMPTZ,
    dvr_intent_error       TEXT,
    -- Admission is not complete until the source projection wins the shared Redis revision CAS.
    -- A pending row remains the stream authority while the blocking trigger retries, then the
    -- ingest-session reaper retires it if projection never confirms.
    projection_state       VARCHAR(16) NOT NULL DEFAULT 'pending',
    source_revision        BIGINT,
    projected_at           TIMESTAMPTZ,
    -- Public stream UUID captured at admission; keys the stream.connected/live/idle domain
    -- events. NULL on sessions admitted before it was recorded, which emit none of them.
    stream_id              UUID,
    -- First playable STREAM_BUFFER from the session's own node. Set once by a compare-and-set
    -- that also enqueues stream.live, so replicas and repeated buffer triggers emit nothing.
    playable_at            TIMESTAMPTZ,
    -- First time Mist replaced this session's failed transcode process with local renditions
    -- (PROCESS_REPLACE), and the failed process's exit reason. NULL while the configured
    -- transcode is intact.
    transcode_degraded_at     TIMESTAMPTZ,
    transcode_degraded_reason TEXT,
    -- Mist event time (X-Trigger-UnixMillis) of the first playable STREAM_BUFFER, set with
    -- playable_at. The STREAM_END reaper ends only a session whose buffer was playable strictly
    -- before the end event; NULL means Mist never reported this generation live on that clock.
    playable_at_unix_millis   BIGINT,
    UNIQUE (id, tenant_id, stream_internal_name),
    CONSTRAINT ck_foghorn_ingest_sessions_projection_state
        CHECK (projection_state IN ('pending', 'active')),
    CONSTRAINT ck_foghorn_ingest_sessions_source_revision
        CHECK (source_revision IS NULL OR source_revision > 0),
    CONSTRAINT ck_foghorn_ingest_sessions_media_authority_version
        CHECK (media_authority_version IS NULL OR media_authority_version > 0),
    CONSTRAINT ck_foghorn_ingest_sessions_tenant_authority_version
        CHECK (tenant_authority_version IS NULL OR tenant_authority_version > 0),
    CONSTRAINT ck_foghorn_ingest_sessions_capacity_max_streams
        CHECK (capacity_max_streams >= 0),
    CONSTRAINT ck_foghorn_ingest_sessions_media_authority_identity
        CHECK ((media_authority_version IS NULL) = (media_authority_id IS NULL))
);
ALTER TABLE foghorn.ingest_sessions
    ADD COLUMN IF NOT EXISTS media_authority_id VARCHAR(255),
    ADD COLUMN IF NOT EXISTS media_authority_version BIGINT,
    ADD COLUMN IF NOT EXISTS tenant_authority_version BIGINT,
    ADD COLUMN IF NOT EXISTS processes_json TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS capacity_max_streams INTEGER NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_sessions_stream_history
    ON foghorn.ingest_sessions(tenant_id,stream_id,started_at DESC,id) WHERE stream_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_foghorn_ingest_sessions_active_pid
    ON foghorn.ingest_sessions(tenant_id, node_id, connector_pid)
    WHERE ended_at IS NULL;
-- HA authority: at most one ACTIVE session per (tenant, stream) across ALL nodes (admission is
-- serialized cross-replica by a (tenant, stream) advisory lock; this is the durable backstop), and
-- a Mist trigger UUID identifies one trigger EXECUTION — stable across its retries, distinct for a
-- later reconnect — so it is unique per (tenant, node). See migration
-- The uniqueness constraint makes the active ingest-session stream authoritative.
CREATE UNIQUE INDEX IF NOT EXISTS uq_foghorn_ingest_sessions_active_per_stream
    ON foghorn.ingest_sessions(tenant_id, stream_internal_name)
    WHERE ended_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_foghorn_ingest_sessions_trigger_uuid
    ON foghorn.ingest_sessions(tenant_id, node_id, start_trigger_uuid);
CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_sessions_stream
    ON foghorn.ingest_sessions(tenant_id, stream_internal_name);
CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_sessions_pending_projection_range
    ON foghorn.ingest_sessions(started_at ASC)
    WHERE ended_at IS NULL AND projection_state = 'pending';
-- Enforce the DVR generation binding in schema (same-tenant, same-stream, existing session)
-- and one active DVR per generation. Placed after ingest_sessions so the FK target exists.
ALTER TABLE foghorn.artifacts
    DROP CONSTRAINT IF EXISTS fk_foghorn_artifacts_ingest_generation;
ALTER TABLE foghorn.artifacts
    ADD CONSTRAINT fk_foghorn_artifacts_ingest_generation
    FOREIGN KEY (ingest_generation, tenant_id, stream_internal_name)
    REFERENCES foghorn.ingest_sessions(id, tenant_id, stream_internal_name);
CREATE UNIQUE INDEX IF NOT EXISTS uq_foghorn_artifacts_active_dvr_per_generation
    ON foghorn.artifacts(ingest_generation)
    WHERE ingest_generation IS NOT NULL
          AND artifact_type = 'dvr'
          AND status IN ('requested', 'starting', 'recording');

-- Durable close-before-insert evidence: a PUSH_INPUT_CLOSE observed for a connector with no ingest
-- session row yet (concurrent trigger dispatch + WAL redelivery can process a close before its own
-- PUSH_REWRITE). MintIngestSession consults this in the mint path (under the (tenant, stream)
-- advisory lock the close also takes) and denies a late rewrite whose start is at or before a recorded
-- close for the same connector, so a dead publisher is never resurrected as an active session. Swept
-- on a TTL by the ingest session reaper. See migration
-- Close tombstones make repeated or delayed close events idempotent.
CREATE TABLE IF NOT EXISTS foghorn.ingest_close_tombstones (
    tenant_id            UUID NOT NULL,
    node_id              VARCHAR(100) NOT NULL,
    connector_pid        BIGINT NOT NULL,
    stream_internal_name VARCHAR(255) NOT NULL,
    close_unix_millis    BIGINT NOT NULL,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_close_tombstones_lookup
    ON foghorn.ingest_close_tombstones(tenant_id, node_id, connector_pid, stream_internal_name, close_unix_millis);
CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_close_tombstones_created_range
    ON foghorn.ingest_close_tombstones(created_at ASC);

-- PUSH_REWRITE executions a node answered to Mist without an accept after forwarding them for
-- admission. Mist refuses the publisher on that answer and never delivers the execution again, so a
-- mint of the execution after this row is refused, and the sessions it minted before are ended.
-- Keyed by the authenticated node and Mist's trigger UUID: the node reports the execution before
-- it can know the tenant or stream. Retained for the close-tombstone TTL, far past any delivery.
CREATE TABLE IF NOT EXISTS foghorn.ingest_admission_abandonments (
    node_id            VARCHAR(100) NOT NULL,
    start_trigger_uuid VARCHAR(64) NOT NULL CHECK (start_trigger_uuid <> ''),
    connector_pid      BIGINT NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (node_id, start_trigger_uuid)
);
CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_admission_abandonments_created_range
    ON foghorn.ingest_admission_abandonments(created_at ASC);

-- Per-stream source fence. The row key matches the Redis/DB comparison domain and
-- serializes allocations across pooled Yugabyte sessions.
CREATE TABLE IF NOT EXISTS foghorn.source_projection_revision_counter (
    tenant_id UUID NOT NULL,
    stream_internal_name VARCHAR(255) NOT NULL,
    value BIGINT NOT NULL CHECK (value >= 4503599627370496 AND value < 9007199254740992),
    PRIMARY KEY (tenant_id, stream_internal_name)
);

-- Each direct upstream buffer owns one row; relay destinations do not admit pull ingest.
CREATE TABLE IF NOT EXISTS foghorn.pull_ingest_sessions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    cell_session_id UUID NOT NULL DEFAULT gen_random_uuid(),
    buffer_ended_at TIMESTAMPTZ,
    stream_id UUID NOT NULL,
    stream_internal_name VARCHAR(255) NOT NULL,
    node_id VARCHAR(100) NOT NULL,
    ingest_cluster_id VARCHAR(100) NOT NULL,
    admission_state VARCHAR(16) NOT NULL DEFAULT 'pending',
    buffer_pid BIGINT,
    start_event_id TEXT,
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    started_at_unix_millis BIGINT NOT NULL DEFAULT 0,
    playable_at TIMESTAMPTZ,
    playable_at_unix_millis BIGINT,
    ended_at TIMESTAMPTZ,
    ended_at_unix_millis BIGINT,
    ended_reason VARCHAR(100),
    CONSTRAINT ck_foghorn_pull_ingest_admission_state CHECK (admission_state IN ('pending','active')),
    CONSTRAINT ck_foghorn_pull_ingest_buffer CHECK (buffer_pid IS NULL OR buffer_pid > 0),
    CONSTRAINT ck_foghorn_pull_ingest_active_buffer CHECK (admission_state <> 'active' OR
        (buffer_pid IS NOT NULL AND start_event_id IS NOT NULL AND playable_at IS NOT NULL AND playable_at_unix_millis > 0))
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_foghorn_pull_ingest_open_buffer
    ON foghorn.pull_ingest_sessions(tenant_id,node_id,buffer_pid)
    WHERE ended_at IS NULL AND buffer_pid IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_foghorn_pull_ingest_open_node_stream
    ON foghorn.pull_ingest_sessions(tenant_id,stream_internal_name,node_id)
    WHERE ended_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_foghorn_pull_ingest_stream_history
    ON foghorn.pull_ingest_sessions(tenant_id,stream_id,started_at DESC,id);
CREATE INDEX IF NOT EXISTS idx_foghorn_pull_ingest_open_stream
    ON foghorn.pull_ingest_sessions(tenant_id,stream_internal_name)
    WHERE ended_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_foghorn_pull_ingest_node_buffer
    ON foghorn.pull_ingest_sessions(tenant_id,node_id,buffer_pid);
CREATE INDEX IF NOT EXISTS idx_foghorn_pull_ingest_node_open
    ON foghorn.pull_ingest_sessions(node_id,started_at ASC)
    WHERE ended_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_foghorn_pull_ingest_node_end
    ON foghorn.pull_ingest_sessions(tenant_id,stream_internal_name,node_id,ended_at_unix_millis DESC)
    WHERE ended_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_foghorn_pull_ingest_pending_range
    ON foghorn.pull_ingest_sessions(started_at ASC,id)
    WHERE ended_at IS NULL AND admission_state='pending';
CREATE INDEX IF NOT EXISTS idx_foghorn_pull_ingest_ended_range
    ON foghorn.pull_ingest_sessions(ended_at ASC,id)
    WHERE ended_at IS NOT NULL;

CREATE OR REPLACE FUNCTION foghorn.admit_pull_ingest_v1(
    p_tenant_id UUID, p_stream_id UUID, p_internal_name TEXT, p_node_id TEXT,
    p_cluster_id TEXT, p_max_streams INTEGER)
RETURNS JSONB LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog,foghorn AS $$
DECLARE
    existing UUID;
    occupied BIGINT;
BEGIN
    IF p_tenant_id IS NULL OR p_stream_id IS NULL OR btrim(COALESCE(p_internal_name,''))=''
       OR btrim(COALESCE(p_node_id,''))='' OR btrim(COALESCE(p_cluster_id,''))=''
       OR p_max_streams IS NULL OR p_max_streams < 0 THEN
        RAISE EXCEPTION 'pull admission scope missing' USING ERRCODE='22023';
    END IF;
    PERFORM pg_advisory_xact_lock(hashtext('tenant-capacity:'||octet_length(p_tenant_id::text)||':'||p_tenant_id::text)::bigint);
    PERFORM pg_advisory_xact_lock(hashtext(octet_length(p_tenant_id::text)||':'||p_tenant_id::text||':'||octet_length(p_internal_name)||':'||p_internal_name)::bigint);
    SELECT s.id INTO existing FROM foghorn.pull_ingest_sessions s
      WHERE s.tenant_id=p_tenant_id AND s.stream_internal_name=p_internal_name
        AND s.node_id=p_node_id AND s.ended_at IS NULL;
    IF FOUND THEN
        RETURN jsonb_build_object('admitted',true,'session_id',existing);
    END IF;
    IF p_max_streams > 0 AND NOT EXISTS (
        SELECT 1 FROM foghorn.pull_ingest_sessions s WHERE s.tenant_id=p_tenant_id
          AND s.stream_internal_name=p_internal_name AND s.ended_at IS NULL) THEN
        SELECT (SELECT count(*) FROM foghorn.ingest_sessions s WHERE s.tenant_id=p_tenant_id AND s.ended_at IS NULL)
             + (SELECT count(DISTINCT s.stream_internal_name) FROM foghorn.pull_ingest_sessions s
                 WHERE s.tenant_id=p_tenant_id AND s.ended_at IS NULL) INTO occupied;
        IF occupied >= p_max_streams THEN RETURN jsonb_build_object('admitted',false); END IF;
    END IF;
    INSERT INTO foghorn.pull_ingest_sessions(tenant_id,stream_id,stream_internal_name,node_id,ingest_cluster_id,cell_session_id)
      VALUES(p_tenant_id,p_stream_id,p_internal_name,p_node_id,p_cluster_id,
        COALESCE((SELECT s.cell_session_id FROM foghorn.pull_ingest_sessions s
          WHERE s.tenant_id=p_tenant_id AND s.stream_internal_name=p_internal_name AND s.ended_at IS NULL
          ORDER BY s.started_at,s.id LIMIT 1),gen_random_uuid())) RETURNING id INTO existing;
    RETURN jsonb_build_object('admitted',true,'session_id',existing);
END;
$$;

-- Durable, revision-fenced stream-offline work. The transition is enqueued under the same
-- (tenant, stream) advisory lock as admission; workers apply it only while no newer active session
-- exists. All effects are idempotent, so a lease loss or process crash safely retries the row.
CREATE TABLE IF NOT EXISTS foghorn.ingest_offline_effects (
    id                   BIGSERIAL PRIMARY KEY,
    tenant_id            UUID NOT NULL,
    stream_internal_name VARCHAR(255) NOT NULL,
    source_node_id       VARCHAR(100) NOT NULL,
    source_generation    UUID,
    source_revision      BIGINT NOT NULL CHECK (source_revision > 0),
    set_node_offline     BOOLEAN NOT NULL DEFAULT FALSE,
    set_node_offline_done BOOLEAN NOT NULL DEFAULT FALSE,
    teardown_stream      BOOLEAN NOT NULL DEFAULT FALSE,
    teardown_done        BOOLEAN NOT NULL DEFAULT FALSE,
    broadcast_offline    BOOLEAN NOT NULL DEFAULT FALSE,
    broadcast_offline_done BOOLEAN NOT NULL DEFAULT FALSE,
    decklog_trigger      BYTEA,
    decklog_done         BOOLEAN NOT NULL DEFAULT FALSE,
    state                VARCHAR(16) NOT NULL DEFAULT 'pending'
                             CONSTRAINT ck_foghorn_ingest_offline_effects_state
                             CHECK (state IN ('pending', 'applied', 'superseded', 'failed')),
    attempts             INTEGER NOT NULL DEFAULT 0,
    ack_wait_attempts    INTEGER NOT NULL DEFAULT 0,
    next_attempt_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    leased_until         TIMESTAMPTZ,
    lease_token          UUID,
    -- Durable authority routing: the instance owning this row's outstanding authority-bound work,
    -- recorded on deferral; the claim admits only that instance until the affinity goes stale (10s).
    claim_affinity       VARCHAR(100),
    last_error           TEXT,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    applied_at           TIMESTAMPTZ,
    drain_publisher      BOOLEAN NOT NULL DEFAULT FALSE,
    drain_done           BOOLEAN NOT NULL DEFAULT TRUE,
    drain_runtime_name   TEXT NOT NULL DEFAULT '',
    state_superseded     BOOLEAN NOT NULL DEFAULT FALSE,
    CONSTRAINT ck_foghorn_ingest_offline_effects_drain_binding
        CHECK (NOT drain_publisher OR (source_generation IS NOT NULL AND drain_runtime_name <> '')),
    CONSTRAINT ck_foghorn_ingest_offline_effects_drain_settled
        CHECK (state NOT IN ('applied', 'superseded') OR NOT drain_publisher OR drain_done),
    UNIQUE (tenant_id, stream_internal_name, source_revision)
);
CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_offline_effects_pending_range
    ON foghorn.ingest_offline_effects(next_attempt_at ASC, id)
    WHERE state = 'pending';

CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_offline_effects_terminal_range
    ON foghorn.ingest_offline_effects(updated_at ASC)
    WHERE state IN ('applied', 'superseded', 'failed');

CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_offline_effects_drain_ack
    ON foghorn.ingest_offline_effects(source_node_id, source_generation)
    WHERE drain_publisher AND NOT drain_done AND state IN ('pending', 'failed');
CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_offline_effects_teardown_ack
    ON foghorn.ingest_offline_effects(source_node_id, source_generation)
    WHERE teardown_stream AND NOT teardown_done AND state IN ('pending', 'failed');

-- Durable, leased application of the once-only ADMISSION effects (mirror of the offline outbox
-- above). The obligation row is inserted in the SAME transaction that confirms the source
-- projection (pending→active), so exactly one obligation exists per admitted generation and a
-- worker proves and settles each obligation under the stream advisory lock, with bounded push-target,
-- drain, federation, and Decklog I/O between those locked transactions. Only the obligation worker
-- executes these effects; trigger retries do not run them inline. The Decklog ingest
-- event is stamped with the deterministic event_id (the generation) so worker re-deliveries
-- deduplicate downstream.
CREATE TABLE IF NOT EXISTS foghorn.ingest_admission_effects (
    id                  BIGSERIAL PRIMARY KEY,
    tenant_id           UUID NOT NULL,
    stream_internal_name VARCHAR(255) NOT NULL,
    node_id             VARCHAR(100) NOT NULL,
    source_generation   UUID NOT NULL UNIQUE,
    source_revision     BIGINT NOT NULL CHECK (source_revision > 0),
    prior_owner_node_id VARCHAR(100) NOT NULL DEFAULT '',
    -- Receiver fence for delayed name-scoped drain commands.
    prior_owner_source_generation UUID,
    -- Serialized ipcpb.ActivatePushTargets (stream name + target specs); NULL when the stream has
    -- no configured push targets. A successfully applied row retains this exact admitted payload
    -- only while its publisher generation remains active, so a Helmsman/Mist restart can recreate
    -- the outputs without substituting a newer stream policy.
    push_targets        BYTEA,
    target_revision     BIGINT NOT NULL DEFAULT 0 CONSTRAINT ck_foghorn_ingest_admission_target_revision CHECK (target_revision >= 0),
    capacity_pending    BOOLEAN NOT NULL DEFAULT FALSE,
    -- JSON array of complete federation peer hints (cluster ID, internal Foghorn address, and
    -- lifecycle). The leader establishes stream tracking from this durable payload before the
    -- broadcast leg can settle.
    peer_clusters       TEXT,
    broadcast_live      BOOLEAN NOT NULL DEFAULT FALSE,
    -- Serialized, enriched ipcpb.MistTrigger for the admission's Decklog ingest event, stamped with
    -- the deterministic event_id (the generation). NULL when the event needs no ledgered delivery.
    decklog_trigger     BYTEA,
    -- Per-leg completion. The legs have DIFFERENT supersession rules: the Decklog event remains
    -- OWED after the admitted generation ends (the admission still happened), while the drain,
    -- activation and live broadcast become moot — a late drain destroys by runtime NAME and could
    -- kill a successor session's buffer. Remote legs (drain, activation) are completed by
    -- Helmsman's generation-correlated acknowledgements (DrainStreamResponse /
    -- ActivatePushTargetsResult), NOT by dispatch: delivery is not completion. Legs not applicable
    -- to an obligation are inserted TRUE.
    drain_done          BOOLEAN NOT NULL DEFAULT FALSE,
    activation_done     BOOLEAN NOT NULL DEFAULT FALSE,
    -- Minimum authenticated Helmsman connection fence allowed to acknowledge activation. A node
    -- reconnect advances this fence and re-arms active output obligations; a delayed ACK from the
    -- retired connection therefore cannot falsely settle work that the restarted Mist lost.
    activation_connection_fence BIGINT NOT NULL DEFAULT 0,
    broadcast_done      BOOLEAN NOT NULL DEFAULT FALSE,
    decklog_done        BOOLEAN NOT NULL DEFAULT FALSE,
    state               VARCHAR(16) NOT NULL DEFAULT 'pending'
                            CONSTRAINT ck_foghorn_ingest_admission_state
                            CHECK (state IN ('pending', 'applied', 'superseded',
                                             'pending_v2', 'applied_v2', 'superseded_v2')),
    attempts            INTEGER NOT NULL DEFAULT 0,
    next_attempt_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    leased_until        TIMESTAMPTZ,
    lease_token         UUID,
    -- Durable authority routing: the instance owning this row's outstanding authority-bound work,
    -- recorded on deferral; the claim admits only that instance until the affinity goes stale (10s).
    claim_affinity      VARCHAR(100),
    last_error          TEXT,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    applied_at          TIMESTAMPTZ,
    CONSTRAINT ck_foghorn_ingest_admission_activation_fence
        CHECK (activation_connection_fence >= 0)
);

CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_admission_effects_pending_range
    ON foghorn.ingest_admission_effects(next_attempt_at ASC, id)
    WHERE state IN ('pending', 'pending_v2');

-- Tombstone cleanup proves that no pending admission callback at or below a membership revision can
-- still restore it. Keep that bounded proof on the pending working set.
CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_admission_effects_pending_fence
    ON foghorn.ingest_admission_effects(tenant_id, stream_internal_name, source_revision)
    WHERE state IN ('pending', 'pending_v2');

-- Terminal rows are retained briefly as diagnostics; this index keeps batched retention cleanup
-- from scanning the pending working set.
CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_admission_effects_terminal_range
    ON foghorn.ingest_admission_effects(updated_at ASC)
    WHERE state IN ('applied', 'superseded', 'applied_v2', 'superseded_v2');

-- Immutable encrypted target-set snapshots keep late runtime finals
-- attributable across Foghorn restarts and live desired-state revisions.
CREATE TABLE IF NOT EXISTS foghorn.admission_push_target_revisions (
    id                   BIGSERIAL PRIMARY KEY,
    tenant_id            UUID NOT NULL,
    stream_internal_name VARCHAR(255) NOT NULL,
    node_id              VARCHAR(100) NOT NULL,
    source_generation    UUID NOT NULL,
    target_revision      BIGINT NOT NULL
        CONSTRAINT ck_foghorn_admission_push_target_revision_positive CHECK (target_revision > 0),
    activation_attempt   UUID NOT NULL DEFAULT gen_random_uuid(),
    push_targets         BYTEA NOT NULL,
    mist_push_ids        JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_foghorn_admission_push_target_revision UNIQUE (source_generation, target_revision)
);
CREATE INDEX IF NOT EXISTS idx_foghorn_admission_push_target_revisions_lookup
    ON foghorn.admission_push_target_revisions(tenant_id, source_generation, target_revision);
CREATE INDEX IF NOT EXISTS idx_foghorn_admission_push_target_revisions_created_range
    ON foghorn.admission_push_target_revisions(created_at ASC, id);

-- ============================================================================
-- NODE OUTPUT CACHING & LOAD BALANCING
-- ============================================================================

-- Cached node output configurations for load balancing decisions
CREATE TABLE IF NOT EXISTS foghorn.node_outputs (
    -- ===== IDENTITY =====
    node_id VARCHAR(100) PRIMARY KEY,

    -- ===== CACHED DATA =====
    outputs JSONB NOT NULL,     -- MistServer output configuration
    base_url VARCHAR(500),      -- Node base URL for routing
    last_updated TIMESTAMP DEFAULT NOW(),
    playback_formats JSONB      -- Typed playback format catalog (protojson); NULL when the sidecar sends none
);

CREATE INDEX IF NOT EXISTS idx_foghorn_node_outputs_updated_range ON foghorn.node_outputs(last_updated ASC);

-- Last complete node configuration sent to Helmsman. Allocation and payload
-- persistence share one row-locked transaction, so every committed version is
-- paired with the exact seed that carries it.
CREATE TABLE IF NOT EXISTS foghorn.node_config_seeds (
    node_id          VARCHAR(100) PRIMARY KEY,
    version_counter  BIGINT NOT NULL DEFAULT 0 CHECK (version_counter >= 0),
    seed_version     BIGINT CHECK (seed_version IS NULL OR seed_version > 0),
    seed_payload     BYTEA,
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ck_foghorn_node_config_seed_pair
        CHECK ((seed_version IS NULL) = (seed_payload IS NULL))
);

-- A node that Quartermaster has already authenticated may re-establish its
-- local Helmsman/Foghorn session during a control-plane outage. The stable
-- fingerprint selects the cached binding; the persisted node key proves
-- possession and the validity bound limits disconnected authority.
CREATE TABLE IF NOT EXISTS foghorn.node_admissions (
    canonical_node_id  VARCHAR(100) PRIMARY KEY,
    fingerprint_sha256 BYTEA NOT NULL UNIQUE CHECK (octet_length(fingerprint_sha256) = 32),
    public_key_ed25519  BYTEA NOT NULL,
    tenant_id          UUID NOT NULL,
    cluster_id         VARCHAR(255) NOT NULL CHECK (btrim(cluster_id) <> ''),
    validated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    valid_until        TIMESTAMPTZ NOT NULL,
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ck_foghorn_node_admissions_public_key_present
        CHECK (public_key_ed25519 IS NOT NULL),
    CONSTRAINT ck_foghorn_node_admissions_public_key_shape
        CHECK (public_key_ed25519 IS NULL OR octet_length(public_key_ed25519) = 32),
    CONSTRAINT ck_foghorn_node_admissions_valid_until_present
        CHECK (valid_until IS NOT NULL)
);

CREATE TABLE IF NOT EXISTS foghorn.node_admission_proof_nonces (
    public_key_sha256 BYTEA NOT NULL CHECK (octet_length(public_key_sha256) = 32),
    nonce             BYTEA NOT NULL CHECK (octet_length(nonce) = 32),
    proof_issued_at   TIMESTAMPTZ NOT NULL,
    expires_at        TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (public_key_sha256, nonce)
);

CREATE INDEX IF NOT EXISTS idx_foghorn_node_admission_proof_nonces_expiry_range
    ON foghorn.node_admission_proof_nonces(expires_at ASC);

CREATE TABLE IF NOT EXISTS foghorn.push_target_status_outbox (
    id BIGSERIAL PRIMARY KEY,
    target_id UUID NOT NULL UNIQUE,
    tenant_id UUID NOT NULL,
    status VARCHAR(20) NOT NULL,
    reason_code VARCHAR(32) NOT NULL DEFAULT 'unspecified',
    last_error TEXT,
    event_unix_millis BIGINT NOT NULL DEFAULT 0 CHECK (event_unix_millis >= 0),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_attempt_at TIMESTAMPTZ,
    lease_owner VARCHAR(100),
    lease_until TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ck_foghorn_push_target_status_outbox_status
        CHECK (status IN ('pending', 'pushing', 'retrying', 'stopping', 'idle', 'failed')),
    CONSTRAINT ck_foghorn_push_target_status_outbox_reason
        CHECK (reason_code IN ('unspecified', 'connected', 'completed', 'destination_rejected', 'network_error', 'process_error', 'capacity_exhausted', 'configuration_error', 'edge_upgrade_required', 'media_selection_failed', 'blocked_destination', 'stopped'))
);

CREATE INDEX IF NOT EXISTS idx_foghorn_push_target_status_outbox_due_range
    ON foghorn.push_target_status_outbox(next_attempt_at ASC, id);

-- Latest desired central placement projection for a managed/native stream.
-- The media decision is local; this outbox makes Commodore's routing column a
-- recoverable projection rather than a request-path dependency.
CREATE TABLE IF NOT EXISTS foghorn.managed_stream_active_cluster_outbox (
    id BIGSERIAL PRIMARY KEY,
    stream_id UUID NOT NULL UNIQUE,
    tenant_id UUID NOT NULL,
    cluster_id VARCHAR(100) NOT NULL,
    desired_active BOOLEAN NOT NULL,
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_attempt_at TIMESTAMPTZ,
    lease_owner VARCHAR(100),
    lease_until TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_foghorn_managed_stream_active_cluster_outbox_due_range
    ON foghorn.managed_stream_active_cluster_outbox(next_attempt_at ASC, id);

-- Latest ConfigSeed apply result accepted from each Helmsman node. Foghorn is
-- the media-local durability boundary; Navigator delivery may lag control-plane
-- outages without forcing the node's control stream to reconnect.
CREATE TABLE IF NOT EXISTS foghorn.config_seed_apply_ack_outbox (
    id BIGSERIAL PRIMARY KEY,
    node_id VARCHAR(100) NOT NULL UNIQUE,
    cluster_id VARCHAR(100) NOT NULL,
    seed_version BIGINT NOT NULL CHECK (seed_version > 0),
    request_payload BYTEA NOT NULL,
    result_signature BYTEA NOT NULL CHECK (octet_length(result_signature) = 32),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    pending BOOLEAN NOT NULL DEFAULT true,
    pending_since TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_attempt_at TIMESTAMPTZ,
    lease_owner VARCHAR(100),
    lease_until TIMESTAMPTZ,
    last_error TEXT,
    delivered_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_foghorn_config_seed_apply_ack_outbox_due_range
    ON foghorn.config_seed_apply_ack_outbox(next_attempt_at ASC, id) WHERE pending;

-- Successful local JWT verifications are media-plane facts. This outbox keeps
-- signing-key usage durable while Commodore is unavailable, then advances its
-- operator-facing last_used_at projection when connectivity returns.
CREATE TABLE IF NOT EXISTS foghorn.signing_key_use_outbox (
    id BIGSERIAL PRIMARY KEY,
    tenant_id UUID NOT NULL,
    kid VARCHAR(255) NOT NULL,
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_attempt_at TIMESTAMPTZ,
    lease_owner VARCHAR(100),
    lease_until TIMESTAMPTZ,
    observed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, kid)
);

CREATE INDEX IF NOT EXISTS idx_foghorn_signing_key_use_outbox_due_range
    ON foghorn.signing_key_use_outbox(next_attempt_at ASC, id);

-- ============================================================================
-- NODE MAINTENANCE MODES
-- ============================================================================

CREATE TABLE IF NOT EXISTS foghorn.node_maintenance (
    node_id VARCHAR(100) PRIMARY KEY,
    mode VARCHAR(20) NOT NULL DEFAULT 'normal',
    set_at TIMESTAMP DEFAULT NOW(),
    set_by VARCHAR(100),
    -- Raised by every mode write of a replica at update feature level 2 or
    -- higher; memory and Redis take only a higher version. The update flow
    -- writes only over the version it read. Older replicas leave it.
    mode_version BIGINT NOT NULL DEFAULT 0
);

-- ============================================================================
-- NODE LIFECYCLE SNAPSHOTS
-- ============================================================================
-- NOTE: This table is currently WRITTEN but NOT READ. The same NodeLifecycleUpdate
-- data is also sent to ClickHouse (node_state_current, node_metrics_samples) where
-- it IS queried. This PostgreSQL copy may be useful for:
--   - Disaster recovery (rehydrating Foghorn state if ClickHouse is unavailable)
--   - Audit trail in PostgreSQL (queryable via standard SQL tools)
--   - Future features requiring control-plane access to node state
-- Until a read path is added, this table accumulates data but serves no active purpose.
-- See: UpsertNodeLifecycle in api_balancing/internal/control/repos.go

-- Full node lifecycle snapshot storage for readiness and audit
CREATE TABLE IF NOT EXISTS foghorn.node_lifecycle (
    node_id VARCHAR(100) PRIMARY KEY,
    lifecycle JSONB NOT NULL,
    last_updated TIMESTAMP DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_foghorn_node_lifecycle_updated_range ON foghorn.node_lifecycle(last_updated ASC);

CREATE TABLE IF NOT EXISTS foghorn.node_components (
    node_id VARCHAR(100) NOT NULL,
    component VARCHAR(64) NOT NULL,
    current_version TEXT,
    last_reported_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (node_id, component)
);

CREATE INDEX IF NOT EXISTS idx_foghorn_node_components_component ON foghorn.node_components(component);
CREATE INDEX IF NOT EXISTS idx_foghorn_node_components_reported_range ON foghorn.node_components(last_reported_at ASC);

CREATE TABLE IF NOT EXISTS foghorn.node_update_state (
    node_id VARCHAR(100) PRIMARY KEY,
    target_release TEXT,
    phase VARCHAR(32) NOT NULL DEFAULT 'idle',
    started_at TIMESTAMPTZ,
    deadline TIMESTAMPTZ,
    expected_components JSONB NOT NULL DEFAULT '{}',
    last_error TEXT,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- The update this row follows, sent to Helmsman as ControlMessage.request_id
    -- and echoed on its result. NULL for an update sent without one: started by
    -- a replica below update feature level 1, or relayed through a peer replica,
    -- whose relay forwards no request ID.
    attempt_id TEXT,
    -- Whether that update included Mist. NULL when a replica below update
    -- feature level 1 started it.
    attempt_includes_mist BOOLEAN,
    cluster_id VARCHAR(100),
    -- Raised by every save of a replica at update feature level 1 or higher.
    -- Older replicas leave it, so a save also compares updated_at.
    row_version BIGINT NOT NULL DEFAULT 0,
    operator_note TEXT,
    CONSTRAINT chk_foghorn_node_update_phase CHECK (phase IN (
        'idle', 'cordoning', 'draining', 'drained', 'updating', 'updating_restore', 'warming', 'warming_restore', 'failed'
    )),
    CONSTRAINT chk_foghorn_node_update_expected_components_object CHECK (jsonb_typeof(expected_components) = 'object')
);

CREATE INDEX IF NOT EXISTS idx_foghorn_node_update_state_phase ON foghorn.node_update_state(phase);

-- Every update result a node delivered, saved before it is acknowledged, also
-- one that matched no saved update. A resend of the same outbox row is saved
-- once.
CREATE TABLE IF NOT EXISTS foghorn.node_update_results (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    node_id VARCHAR(100) NOT NULL,
    -- Helmsman's durable outbox row; NULL from a Helmsman without delivery acks.
    delivery_id TEXT,
    -- The echoed ControlMessage.request_id; NULL for an update sent without one.
    attempt_id TEXT,
    target_release TEXT NOT NULL DEFAULT '',
    components JSONB NOT NULL DEFAULT '[]',
    -- matched: it was the result of the saved update. unmatched: it was not.
    -- other_node: it named another node than the connection that delivered it.
    outcome VARCHAR(16) NOT NULL,
    replica_id VARCHAR(255) NOT NULL DEFAULT '',
    received_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- A newer result of the same node's attempt was saved after this one.
    superseded BOOLEAN NOT NULL DEFAULT false,
    CONSTRAINT chk_foghorn_node_update_results_outcome CHECK (outcome IN ('matched', 'unmatched', 'other_node')),
    CONSTRAINT chk_foghorn_node_update_results_components_array CHECK (jsonb_typeof(components) = 'array')
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_foghorn_node_update_results_delivery
    ON foghorn.node_update_results(node_id, delivery_id);
CREATE INDEX IF NOT EXISTS idx_foghorn_node_update_results_node
    ON foghorn.node_update_results(node_id, received_at DESC);
-- The history retention sweep reads the oldest superseded results first, never the kept newest of each attempt.
CREATE INDEX IF NOT EXISTS idx_foghorn_node_update_results_superseded_range
    ON foghorn.node_update_results(received_at ASC)
    WHERE superseded;

-- Every Mist package sent to a node, saved in the transaction that saves the
-- start of its update, so a package is never sent without this row.
-- unchanged_count and next_retry_at bound automatic resends of a package whose
-- result proved that nothing changed.
CREATE TABLE IF NOT EXISTS foghorn.node_mist_sends (
    node_id VARCHAR(100) NOT NULL,
    -- The package's checksum, or its artifact URL when the release names no
    -- checksum: the identity Helmsman installs it under.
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

-- ============================================================================
-- VOD UPLOAD METADATA
-- ============================================================================
-- VOD-specific fields for user-uploaded video files.
-- Core artifact tracking (status, storage_location, size_bytes, s3_url) is in foghorn.artifacts.
-- This table holds VOD-specific metadata not applicable to clips or DVR recordings.
-- ============================================================================

-- Durable retry queue for deleting garbage S3 objects that a freeze produces: STAGING objects (the node's
-- attempt-scoped upload target), superseded PUBLISHED versions (the previous active_object_key a re-publish
-- replaces), and orphaned candidate objects (a publish that then lost the CAS / rolled back). S3 deletion is
-- not transactional with Postgres, so a delete is ENQUEUED (idempotently) inside the same transaction that
-- makes the object garbage — a completion commit, a stale-recovery reset, or the terminal-clear trigger — and
-- a background worker (StagingCleanupJob) drains it with retries. This worker is the ONLY collector; a
-- failed/crashed delete is retried from the durable row instead of leaking unbilled provider storage.
CREATE TABLE IF NOT EXISTS foghorn.staging_cleanup_queue (
    object_key       TEXT PRIMARY KEY,               -- S3 key of the staging object to delete (idempotent on conflict)
    enqueued_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    next_attempt_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),  -- due time; bumped with backoff on each failed delete
    leased_until     TIMESTAMPTZ,                     -- in-flight lease; a worker claims a row past next_attempt_at and unleased, so HA replicas do not double-process
    lease_token      TEXT,                            -- fences the lease: settlement matches object_key AND this token, so a worker whose lease expired and was re-claimed cannot settle another worker's row
    attempts         INTEGER NOT NULL DEFAULT 0,
    last_error       TEXT,
    backend_id       TEXT,                           -- physical backend the object was written to; the worker deletes ONLY on an exact match to the cell's current store and fails closed otherwise (empty/legacy or repoint → retained, never a guessed-store delete). Fresh enqueues attribute it; legacy rows are adopted once at boot.
    upload_id        TEXT                             -- multipart upload to abort before the object is deleted; NULL for a plain object
);
CREATE INDEX IF NOT EXISTS idx_foghorn_staging_cleanup_due_range ON foghorn.staging_cleanup_queue(next_attempt_at ASC);

-- Durable keyset cursor for control.ReconcileBillingAttribution: it processes a BOUNDED batch of DISTINCT
-- (tenant, authoritative-cluster) pairs past the cursor each pass (bounding the external per-tenant resolver
-- calls for non-local clusters) and persists progress, so a slow/large prefix can never starve later locally
-- owned pairs. When a pass reaches the end (fewer than a batch remain) the cursor wraps to the start, so
-- pairs whose tenant access changed are eventually re-reviewed.
CREATE TABLE IF NOT EXISTS foghorn.billing_attribution_cursor (
    id           BOOLEAN PRIMARY KEY DEFAULT true CHECK (id),  -- single-row guard
    last_tenant  TEXT NOT NULL DEFAULT '',
    last_cluster TEXT NOT NULL DEFAULT ''
);
INSERT INTO foghorn.billing_attribution_cursor (id) VALUES (true) ON CONFLICT (id) DO NOTHING;

-- Durable keyset cursor for jobs.ArtifactReconciler.backfillActiveObjectKey: it processes a bounded batch of
-- LEGACY synced clip/vod rows PAST last_hash each pass (populating active_object_key prefix-aware from a
-- LOCAL-bucket s3_url) and persists progress, so an anomalous skipped row can never starve later rows; wraps
-- to the start on a short page.
CREATE TABLE IF NOT EXISTS foghorn.active_object_key_backfill_cursor (
    id        BOOLEAN PRIMARY KEY DEFAULT true CHECK (id),  -- single-row guard
    last_hash TEXT NOT NULL DEFAULT ''
);
INSERT INTO foghorn.active_object_key_backfill_cursor (id) VALUES (true) ON CONFLICT (id) DO NOTHING;

-- Durable publication-attempt ledger: records every object an in-flight freeze attempt will produce (staging,
-- guarded=false, always garbage once superseded; and its published candidate, guarded=true, garbage only when
-- not the live active_object_key/active_dtsh_key) BEFORE the object is promoted, so a completion that publishes
-- and then fails its guarded-CAS transaction cannot leak an unreferenced object. A committing completion
-- deletes its own rows; survivors are reconciled by jobs.reconcileFreezePublicationLedger, which skips any
-- attempt still on the artifact (request_id) so a retry never races the sweep into deleting a live object.
CREATE TABLE IF NOT EXISTS foghorn.freeze_publication_ledger (
    object_key    TEXT PRIMARY KEY,
    artifact_hash TEXT NOT NULL,
    tenant_id     TEXT NOT NULL,
    request_id    TEXT NOT NULL,
    guarded       BOOLEAN NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    backend_id    TEXT,                               -- physical backend the candidate/staging object was written to; carried onto the staging_cleanup_queue row when the reconciler collects an orphan, so the delete routes to (or fails closed on) the recorded store. NULL = legacy.
    upload_id     TEXT,                               -- multipart upload of a candidate too large for one PUT; NULL otherwise
    expected_size_bytes BIGINT                        -- size that upload's parts must add up to
);
CREATE INDEX IF NOT EXISTS idx_foghorn_freeze_pub_ledger_age_range ON foghorn.freeze_publication_ledger(created_at ASC);

-- Durable keyset cursor for jobs.reconcileFreezePublicationLedger: it advances by object_key past every
-- reviewed ledger row each pass (wrapping on a short page), so rows SKIPPED because their attempt is still
-- retrying never block later orphans from being inspected.
CREATE TABLE IF NOT EXISTS foghorn.freeze_publication_ledger_cursor (
    id       BOOLEAN PRIMARY KEY DEFAULT true CHECK (id),  -- single-row guard
    last_key TEXT NOT NULL DEFAULT ''
);
INSERT INTO foghorn.freeze_publication_ledger_cursor (id) VALUES (true) ON CONFLICT (id) DO NOTHING;

-- The cell's committed local S3 backend descriptor, enforced immutable at startup. Backend
-- REPOINTING (changing bucket/endpoint/region/prefix) is not supported — historical cleanup routes by
-- the object's recorded backend and this cell wires only its current store, so a silent repoint would target the wrong
-- backend. Foghorn records its descriptor here on first boot and refuses to start if it later differs (credentials are
-- NOT part of the identity, so key rotation is fine). Makes unchanged-S3 a code-enforced invariant. Single row.
CREATE TABLE IF NOT EXISTS foghorn.cell_storage_identity (
    id           BOOLEAN PRIMARY KEY DEFAULT true CHECK (id),  -- single-row guard
    backend_id   TEXT NOT NULL,                                -- BackendFingerprint(kind,bucket,endpoint,region,prefix)
    bucket       TEXT NOT NULL,
    endpoint     TEXT NOT NULL,
    region       TEXT NOT NULL,
    prefix       TEXT NOT NULL,
    committed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Crash-safe thumbnail publication. Server-minted, node-bound assignments; per-attempt staging + immutable
-- versioned objects; an active pointer (keyed by the globally-unique asset_key) switched transactionally. Live
-- streams have no artifact row and one attempt owns multiple files, so these are dedicated tables — not columns
-- on foghorn.artifacts. attempt_id is crypto-rand and echoed by the node at completion, binding a Foghorn-ASSIGNED
-- operation; a durable `publishing` state blocks a newer attempt from racing; a stuck attempt past `expiry` is
-- re-driven by the recovery reconciler. The pointer CAS advances on the server-owned strictly-monotonic
-- claim_seq (below), not created_at, so equal timestamps / cross-instance clock skew can never yield a non-total
-- order in which two attempts each replace the other.
CREATE TABLE IF NOT EXISTS foghorn.thumbnail_claim_counter (
    asset_key TEXT PRIMARY KEY,
    value BIGINT NOT NULL CHECK (value >= 4503599627370496 AND value < 9007199254740992)
);
CREATE TABLE IF NOT EXISTS foghorn.thumbnail_task_assignment (
    attempt_id          TEXT PRIMARY KEY,
    tenant_id           TEXT NOT NULL,
    asset_key           TEXT NOT NULL,             -- stream_id (live) or artifact_hash (VOD/clip/DVR)
    node_id             TEXT NOT NULL,             -- assigned (canonical) producing node
    destination_cluster TEXT NOT NULL,             -- official-durable destination cluster
    status              TEXT NOT NULL CHECK (status IN ('assigned','uploading','verifying','publishing','published','failed')),
    version             TEXT NOT NULL DEFAULT '',  -- immutable version segment once promoted
    -- Write-time backend evidence (I2): the strict resolver's StorageMintLocal verdict for this attempt's official
    -- destination cluster. Cleanup routes local when true — even for a locally-backed official ALIAS whose
    -- cluster id differs from this cell's — instead of misrouting to (disabled) federation and leaking the bytes.
    durable_backend_local BOOLEAN NOT NULL DEFAULT false,
    claim_seq           BIGINT NOT NULL,              -- per-asset monotonic pointer-CAS rank
    superseded_at       TIMESTAMPTZ,               -- set when a newer version displaces this one; GC horizon anchor
    expiry              TIMESTAMPTZ NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- HA-safe crash-recovery lease + poison backoff for re-driving lost completions (see thumbnail_recovery.go).
    -- A worker LEASES a batch of due, unleased non-terminal attempts (fencing token) so replicas never double-drive
    -- the same one, and a not-progressed attempt is BACKED OFF (recovery_next_attempt_at) instead of re-selected at
    -- the head of every pass — so a poison attempt cannot starve other lost completions.
    recovery_leased_until    TIMESTAMPTZ,          -- in-flight recovery lease; a worker skips a leased row until it expires
    recovery_lease_token     TEXT,                 -- fences settlement against a stolen/expired lease
    recovery_attempts        INTEGER NOT NULL DEFAULT 0,
    recovery_next_attempt_at TIMESTAMPTZ,          -- due time; a backed-off attempt is not re-selected until this passes
    recovery_last_error      TEXT,
    -- Publication lease: a completion acquires this BEFORE it HEAD-verifies + promotes the staging objects. It is
    -- fenced by publish_lease_token: AcquireThumbnailPublishLease mints a token, and every settlement CASes it, so a
    -- STALE holder (lease expired, peer re-acquired) matches zero rows and cannot publish. The recovery fail-sweep
    -- HONORS the live lease (publish_leased_until). The promoted object is a per-token candidate (v/{token}/…), so a
    -- stale holder can only overwrite its OWN candidate, never the winner's.
    publish_leased_until     TIMESTAMPTZ,
    publish_lease_token      TEXT,
    -- Deterministic fingerprint (BackendFingerprint) of the immutable local store this attempt's objects were written
    -- to, captured at claim. Cleanup compares THIS recorded id against the cell's current store and deletes ONLY on an
    -- exact match; an empty/legacy id or a mismatch (forbidden repoint) fails closed (retained), never a guessed store.
    backend_id               TEXT,
    -- Durable-projection marker: stamped when the winner's objects have been projected to the DETERMINISTIC served key
    -- (thumbnails/{asset}/{file}). has_thumbnails is exposed only after this is set; recovery re-drives 'published'
    -- attempts still NULL here (a crash between the pointer CAS and the deterministic copy). NULL = not yet projected.
    deterministic_projected_at TIMESTAMPTZ,
    -- Bounded-reassert clock: the deterministic copy is a non-transactional S3 op whose destination write is
    -- unconditional, so a late straggler copy from an earlier loser can overwrite the winner's bytes. Set at settle to
    -- NOW() + max-copy-window; the reassert reconciler re-copies the still-active winner once past that window (correcting
    -- any straggler) and clears it to NULL. NULL = converged / superseded. The contract is EVENTUAL, not strict.
    deterministic_reassert_at TIMESTAMPTZ,
    -- A row may only be in a token-gated state ('publishing'/'published') if it carries a nonblank lease token. The
    -- token-fenced path (EnterThumbnailPublishingToken / PublishThumbnailAttemptToken) is the only way to reach those
    -- states in code; this makes the invariant a DB fact, so no path can create tokenless publication state.
    CONSTRAINT chk_foghorn_thumbnail_publishing_requires_token
        CHECK (status NOT IN ('publishing','published') OR (publish_lease_token IS NOT NULL AND publish_lease_token <> ''))
);
CREATE INDEX IF NOT EXISTS idx_foghorn_thumb_task_resource ON foghorn.thumbnail_task_assignment(asset_key, tenant_id);
CREATE INDEX IF NOT EXISTS idx_foghorn_thumb_task_recovery ON foghorn.thumbnail_task_assignment(status, expiry);
-- Serves the expired-attempt cleanup: it reads unfinished attempts oldest expiry first and stops at its batch, with the
-- recovery backoff checked from the index.
CREATE INDEX IF NOT EXISTS idx_foghorn_thumb_expired_range
    ON foghorn.thumbnail_task_assignment(expiry ASC)
    INCLUDE (recovery_next_attempt_at)
    WHERE status IN ('assigned', 'uploading', 'verifying', 'publishing');
CREATE INDEX IF NOT EXISTS idx_foghorn_thumb_recovery_due_range
    ON foghorn.thumbnail_task_assignment(recovery_next_attempt_at ASC)
    WHERE status IN ('assigned', 'uploading', 'verifying', 'publishing');
-- Projection recovery works on attempts nothing has displaced, so these ranges hold at most the current version of each
-- asset, however many displaced versions wait for collection.
CREATE INDEX IF NOT EXISTS idx_foghorn_thumb_unprojected_current_range
    ON foghorn.thumbnail_task_assignment(updated_at ASC)
    WHERE status = 'published' AND deterministic_projected_at IS NULL AND superseded_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_foghorn_thumb_reassert_current_range
    ON foghorn.thumbnail_task_assignment(deterministic_reassert_at ASC)
    WHERE deterministic_reassert_at IS NOT NULL AND superseded_at IS NULL;
-- Finds the attempt that owns a version segment, which is its publish token.
CREATE INDEX IF NOT EXISTS idx_foghorn_thumb_publish_token
    ON foghorn.thumbnail_task_assignment(publish_lease_token)
    WHERE publish_lease_token IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_foghorn_thumb_superseded_range
    ON foghorn.thumbnail_task_assignment(superseded_at ASC)
    INCLUDE (attempt_id, asset_key, version)
    WHERE status = 'published' AND superseded_at IS NOT NULL;
-- Tenant thumbnail export walks a tenant's asset keys in order.
CREATE INDEX IF NOT EXISTS idx_foghorn_thumb_task_tenant_asset
    ON foghorn.thumbnail_task_assignment(tenant_id, asset_key ASC);

-- One row per file an attempt owns (allowlisted: poster.jpg / sprite.jpg / sprite.vtt). staging_key is the
-- per-attempt upload target; version_key is the immutable published object; etag/size are provider-observed at
-- verify. Cascades with its assignment.
CREATE TABLE IF NOT EXISTS foghorn.thumbnail_task_object (
    attempt_id  TEXT NOT NULL REFERENCES foghorn.thumbnail_task_assignment(attempt_id) ON DELETE CASCADE,
    file_name   TEXT NOT NULL,
    staging_key TEXT NOT NULL,             -- thumbnails/{asset}/.staging/{attempt}/{file}
    version_key TEXT NOT NULL DEFAULT '',  -- thumbnails/{asset}/v/{version}/{file}, set on promote
    etag        TEXT NOT NULL DEFAULT '',
    size_bytes  BIGINT NOT NULL DEFAULT 0,
    verified    BOOLEAN NOT NULL DEFAULT false,
    PRIMARY KEY (attempt_id, file_name)
);

-- The atomic active pointer: which immutable version each resource currently serves. A Foghorn-owned DB row (NOT
-- a mutable S3 object) switched by a guarded monotonic CAS, so there is no fixed mutable object to race. asset_key
-- is the GLOBALLY-UNIQUE public resource identity: a stream_id UUID or an opaque, randomly-minted clip/dvr/vod
-- hash (NOT a content hash — never recurs across tenants; Commodore enforces uniqueness and
-- foghorn.artifacts.artifact_hash is a global primary key). tenant_id is mandatory OWNERSHIP/authorization
-- attribution, never part of the identity: every mutation proves tenant ownership, but public resolution
-- (Chandler's opaque-key URL, the S3 namespace, the cache) is keyed by asset_key alone.
CREATE TABLE IF NOT EXISTS foghorn.thumbnail_active_pointer (
    asset_key      TEXT PRIMARY KEY,
    tenant_id      TEXT NOT NULL,
    -- FK to the active attempt: deleting that assignment CASCADES the pointer, so purge can never leave a
    -- dangling pointer that outlives its backing objects (the pointer and its assignment are removed together).
    active_version TEXT NOT NULL REFERENCES foghorn.thumbnail_task_assignment(attempt_id) ON DELETE CASCADE,
    -- The winning completion's per-token PRIVATE candidate segment (v/{token}/…). It is the projection SOURCE, not a
    -- served address: the winner is copied from v/{token}/… to the DETERMINISTIC served key (thumbnails/{asset}/{file})
    -- that Chandler serves; Chandler never resolves this token. A publish REQUIRES a non-empty lease token, so a
    -- published pointer ALWAYS has active_token set — the CHECK makes that a DB fact. active_version above holds the
    -- attempt_id PURELY for the FK cascade + monotonic CAS/GC anchor.
    active_token   TEXT,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_foghorn_active_token_present CHECK (active_token IS NOT NULL)
);
CREATE INDEX IF NOT EXISTS idx_foghorn_thumbnail_active_pointer_version
    ON foghorn.thumbnail_active_pointer(active_version);
CREATE INDEX IF NOT EXISTS idx_foghorn_thumbnail_active_pointer_tenant_asset
    ON foghorn.thumbnail_active_pointer(tenant_id, asset_key ASC);

-- Durable stream tombstone + thumbnail-cleanup obligation. A LIVE stream's thumbnails are keyed by
-- asset_key = stream_id, which has NO foghorn.artifacts row — so the purge job never reaches it, version GC
-- never reclaims its final version, and the terminal-status fences (which read foghorn.artifacts) never fire.
-- On stream deletion Foghorn records ONE row here inside a guarded transaction; its EXISTENCE is the durable
-- tombstone that fences claim/publish/projection for the (rowless) live stream (a projection re-check sees it and
-- skips; the delayed second sweep reclaims any straggler copy), and its drain state (status + lease/backoff) is the
-- fenced queue a background worker (StreamCleanupJob) works until the S3 bytes are confirmed gone and the control
-- rows dropped, then marks it 'cleaned'. asset_key/stream_id are globally-unique and never reused, so the tombstone
-- may persist indefinitely without colliding a future asset.
--
-- One Foghorn database belongs to ONE cell and ONE immutable S3 backend (cell_storage_identity), so an obligation has
-- a SINGLE sweep target: this cell's local store. backend_id snapshots that store's recorded fingerprint; the sweep
-- fails closed if it no longer matches the cell's current store (a forbidden repoint). Cross-cell / multi-backend
-- placement is out of scope: obligations never target another cell's store.
CREATE TABLE IF NOT EXISTS foghorn.stream_cleanup_obligation (
    asset_key            TEXT PRIMARY KEY,                         -- deleted asset's globally-unique key (live stream_id). Existence = tombstone.
    tenant_id            TEXT NOT NULL,                            -- ownership attribution: the tenant the deletion was authorized for
    backend_id           TEXT,                                     -- recorded fingerprint of the cell's immutable store; sweep deletes ONLY on an exact match and fails closed otherwise (empty/legacy or mismatch → retained). Recorded at record time; legacy rows adopted once at boot
    status               TEXT NOT NULL DEFAULT 'pending'
                         CHECK (status IN ('pending','cleaned')),  -- pending = bytes not yet swept; cleaned = bytes gone + control rows dropped. Row PERSISTS as the tombstone either way.
    enqueued_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),       -- window anchor: the delayed second sweep fires at enqueued_at + DeterministicCopyWindow
    first_swept_at       TIMESTAMPTZ,                              -- set on the first sweep; arms the delayed resurrection second sweep
    next_attempt_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),       -- drainer due time; bumped with backoff on a failed sweep, and to enqueued_at + window after the first sweep
    leased_until         TIMESTAMPTZ,                              -- in-flight lease; a worker claims a pending, due, unleased row so HA replicas do not double-sweep
    lease_token          TEXT,                                     -- fences the lease: settlement matches asset_key AND this token
    attempts             INTEGER NOT NULL DEFAULT 0,               -- capped-linear backoff counter on failing sweeps
    last_error           TEXT,
    cleaned_at           TIMESTAMPTZ                               -- set when the sweep confirmed the bytes gone + control rows dropped
);
-- Drainer scan: only pending rows are due for a sweep (cleaned rows persist purely as the tombstone).
CREATE INDEX IF NOT EXISTS idx_foghorn_stream_cleanup_due_range ON foghorn.stream_cleanup_obligation(next_attempt_at ASC) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_foghorn_stream_cleanup_tenant_pending
    ON foghorn.stream_cleanup_obligation(tenant_id, asset_key ASC) WHERE status = 'pending';

CREATE TABLE IF NOT EXISTS foghorn.vod_metadata (
    -- ===== IDENTITY =====
    artifact_hash VARCHAR(32) PRIMARY KEY REFERENCES foghorn.artifacts(artifact_hash) ON DELETE CASCADE,

    -- ===== UPLOAD METADATA =====
    filename VARCHAR(255),                  -- Original uploaded filename
    title VARCHAR(255),                     -- User-provided title
    description TEXT,                       -- User-provided description
    content_type VARCHAR(100),              -- MIME type (video/mp4, video/webm, etc.)

    -- ===== S3 MULTIPART UPLOAD TRACKING =====
    s3_upload_id TEXT,                      -- S3 multipart upload ID; its length is the storage provider's choice
    s3_key VARCHAR(500),                    -- S3 object key
    upload_expires_at TIMESTAMPTZ,          -- S3 multipart session deadline; status returns EXPIRED past this
    total_parts INTEGER,                    -- Number of parts declared at create time, used to compute missing_parts
    processes_json TEXT,                    -- Requested processing spec captured at CompleteVodUpload; read by the completing-VOD recovery job so a recovered upload reproduces the SAME requested outputs (not default processing)
    -- Full multipart completion descriptor (S3 key, upload id, ordered [{part_number, etag}]),
    -- persisted ATOMICALLY with the 'uploading'->'completing' claim in CompleteVodUpload. The
    -- completing-VOD recovery job uses it to RETRY S3 CompleteMultipartUpload (idempotent) so a crash
    -- before the client's completion call still converges a valid multipart upload to the finished
    -- object instead of failing it. A row is never 'completing' without this descriptor persisted.
    vod_completion_descriptor JSONB,
    -- Tenant-supplied http(s) source of a VOD imported from a URL; NULL for uploads. The processing
    -- node's Helmsman relay fetches it in place of an uploaded S3 object.
    source_url TEXT,

    -- ===== FILE METADATA (populated after validation) =====
    duration_ms INTEGER,                    -- Video duration in milliseconds
    resolution VARCHAR(20),                 -- e.g., "1920x1080"
    video_codec VARCHAR(50),                -- e.g., "h264", "h265", "vp9", "av1"
    audio_codec VARCHAR(50),                -- e.g., "aac", "opus", "mp3"
    bitrate_kbps INTEGER,                   -- Average bitrate in kbps
    width INTEGER,                          -- Video width in pixels
    height INTEGER,                         -- Video height in pixels
    fps REAL,                               -- Frames per second
    audio_channels INTEGER,                 -- Number of audio channels
    audio_sample_rate INTEGER,              -- Audio sample rate in Hz

    -- ===== TIMESTAMPS =====
    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW()
);

-- ============================================================================
-- VOD METADATA INDEXES
-- ============================================================================

CREATE INDEX IF NOT EXISTS idx_foghorn_vod_metadata_title ON foghorn.vod_metadata(title) WHERE title IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_foghorn_vod_metadata_s3_upload ON foghorn.vod_metadata(s3_upload_id) WHERE s3_upload_id IS NOT NULL;

-- ============================================================================
-- PROCESSING JOBS (TRANSCODING QUEUE)
-- ============================================================================
-- Tracks async transcoding jobs for VOD post-processing and live ABR generation.
-- Routing decision (Gateway vs local) is based on input codec and Gateway availability.
-- ============================================================================

CREATE TABLE IF NOT EXISTS foghorn.processing_jobs (
    -- ===== IDENTITY =====
    job_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    artifact_hash VARCHAR(32) REFERENCES foghorn.artifacts(artifact_hash) ON DELETE SET NULL,

    -- ===== JOB CONFIGURATION =====
    job_type VARCHAR(20) NOT NULL,           -- 'transcode', 'thumbnail', 'index', 'extract_audio'
    input_codec VARCHAR(20),                 -- Source codec (H264, H265, AV1, VP9)
    output_profiles JSONB,                   -- [{name, codec, bitrate, width, height}]

    -- ===== ROUTING DECISION =====
    use_gateway BOOLEAN DEFAULT FALSE,       -- Use Livepeer Gateway if true
    gateway_url VARCHAR(255),                -- Gateway URL (if use_gateway=true)
    processing_node_id VARCHAR(100),         -- Node handling the job (if use_gateway=false)
    routing_reason VARCHAR(255),             -- Human-readable reason for routing decision

    -- ===== JOB STATUS =====
    status VARCHAR(20) DEFAULT 'queued',     -- queued, dispatched, processing, completed, failed
    progress INTEGER DEFAULT 0,              -- 0-100 progress percentage
    error_message TEXT,
    retry_count INTEGER DEFAULT 0,           -- Number of retries attempted

    -- ===== OUTPUT =====
    output_artifact_hash VARCHAR(32),        -- New artifact hash for transcoded output
    output_s3_url VARCHAR(500),              -- S3 URL of transcoded output

    -- ===== TIMESTAMPS =====
    created_at TIMESTAMP DEFAULT NOW(),
    started_at TIMESTAMP,
    completed_at TIMESTAMP,
    updated_at TIMESTAMP DEFAULT NOW()
);

-- ============================================================================
-- PROCESSING JOBS INDEXES
-- ============================================================================

-- ===== DEPENDENCY TRACKING =====
ALTER TABLE foghorn.processing_jobs
  ADD COLUMN IF NOT EXISTS parent_job_id UUID REFERENCES foghorn.processing_jobs(job_id),
  ADD COLUMN IF NOT EXISTS output_metadata JSONB,
  ADD COLUMN IF NOT EXISTS processes_json TEXT,
  ADD COLUMN IF NOT EXISTS source_url TEXT,
  ADD COLUMN IF NOT EXISTS source_params JSONB,
  ADD COLUMN IF NOT EXISTS preferred_node_id VARCHAR(100),
  -- Media progress watchdog. progress_last_ms is the furthest output position reported for the
  -- current attempt; progress_advanced_at is when progress or progress_last_ms last increased,
  -- or when the attempt was dispatched. Lease heartbeats refresh updated_at but not these, so
  -- stale recovery can fail a job that heartbeats without producing output.
  ADD COLUMN IF NOT EXISTS progress_last_ms BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS progress_advanced_at TIMESTAMP,
  -- Source-stall retries. source_stalled_since starts an unbroken run of attempts
  -- whose source read stalled in storage or upstream, and clears when an attempt's
  -- media advances; next_attempt_at holds a requeued job back for its backoff.
  ADD COLUMN IF NOT EXISTS source_stalled_since TIMESTAMP,
  ADD COLUMN IF NOT EXISTS next_attempt_at TIMESTAMP;

ALTER TABLE foghorn.processing_jobs
 ADD COLUMN IF NOT EXISTS required_memory_bytes BIGINT NOT NULL DEFAULT 0,
 ADD COLUMN IF NOT EXISTS memory_floor_bytes BIGINT NOT NULL DEFAULT 0,
 ADD COLUMN IF NOT EXISTS wait_reason TEXT,
 ADD COLUMN IF NOT EXISTS wait_started_at TIMESTAMP,
 ADD COLUMN IF NOT EXISTS source_probe JSONB,
 ADD COLUMN IF NOT EXISTS memory_reserved_bytes BIGINT NOT NULL DEFAULT 0,
 ADD COLUMN IF NOT EXISTS memory_admitted_at TIMESTAMP;

ALTER TABLE foghorn.processing_jobs DROP CONSTRAINT IF EXISTS chk_processing_required_memory;
ALTER TABLE foghorn.processing_jobs ADD CONSTRAINT chk_processing_required_memory CHECK (required_memory_bytes >= 0 AND memory_reserved_bytes >= 0 AND memory_floor_bytes >= 0);
ALTER TABLE foghorn.processing_jobs DROP CONSTRAINT IF EXISTS chk_processing_wait_reason;
ALTER TABLE foghorn.processing_jobs ADD CONSTRAINT chk_processing_wait_reason CHECK (wait_reason IS NULL OR wait_reason IN ('memory', 'slots', 'fitting_node_unavailable', 'cluster_unavailable', 'dispatch_retry'));

ALTER TABLE foghorn.processing_jobs
 ADD COLUMN IF NOT EXISTS memory_wait_started_at TIMESTAMP,
 ADD COLUMN IF NOT EXISTS memory_wait_ms BIGINT NOT NULL DEFAULT 0;

CREATE SEQUENCE IF NOT EXISTS foghorn.processing_reservation_revision;
-- Node revision fences outlive jobs. History purge clears their owner and bytes
-- atomically; the fairness sweep also clears missing or terminal owners.
CREATE TABLE IF NOT EXISTS foghorn.processing_node_reservations (
 node_id VARCHAR(100) PRIMARY KEY,
 job_id UUID UNIQUE,
 tenant_id UUID,
 required_memory_bytes BIGINT NOT NULL DEFAULT 0 CHECK (required_memory_bytes >= 0),
 revision BIGINT NOT NULL DEFAULT nextval('foghorn.processing_reservation_revision'),
 created_at TIMESTAMP NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC')
);

CREATE OR REPLACE FUNCTION foghorn.reset_processing_memory_assignment() RETURNS trigger AS $$
BEGIN
 IF NEW.status IS DISTINCT FROM OLD.status AND NEW.status IN ('queued','dispatched','failed','completed') THEN
  NEW.memory_reserved_bytes := 0;
  NEW.memory_admitted_at := NULL;
 END IF;
 RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS processing_memory_assignment ON foghorn.processing_jobs;
CREATE TRIGGER processing_memory_assignment BEFORE UPDATE ON foghorn.processing_jobs
 FOR EACH ROW EXECUTE FUNCTION foghorn.reset_processing_memory_assignment();

CREATE INDEX IF NOT EXISTS idx_foghorn_processing_jobs_tenant ON foghorn.processing_jobs(tenant_id);
CREATE INDEX IF NOT EXISTS idx_foghorn_processing_jobs_status ON foghorn.processing_jobs(status);
CREATE INDEX IF NOT EXISTS idx_foghorn_processing_jobs_artifact ON foghorn.processing_jobs(artifact_hash);
CREATE INDEX IF NOT EXISTS idx_foghorn_processing_jobs_queued ON foghorn.processing_jobs(status, created_at) WHERE status = 'queued';
CREATE INDEX IF NOT EXISTS idx_foghorn_processing_jobs_queued_attempt ON foghorn.processing_jobs(status, updated_at, created_at) WHERE status = 'queued';
CREATE INDEX IF NOT EXISTS idx_foghorn_processing_jobs_node ON foghorn.processing_jobs(processing_node_id) WHERE processing_node_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_foghorn_processing_jobs_parent ON foghorn.processing_jobs(parent_job_id) WHERE parent_job_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_foghorn_processing_jobs_artifact_status ON foghorn.processing_jobs(artifact_hash, status);
-- Serves reads of all index jobs, which are few among the processing jobs.
CREATE INDEX IF NOT EXISTS idx_foghorn_processing_jobs_index_jobs_range
    ON foghorn.processing_jobs(created_at ASC)
    WHERE job_type = 'index';
-- Retention scan for terminal jobs, oldest-first by their terminal write.
CREATE INDEX IF NOT EXISTS idx_foghorn_processing_jobs_terminal_range
    ON foghorn.processing_jobs(updated_at ASC)
    WHERE status IN ('completed', 'failed');
-- Operator processing health: jobs finished within a window, per job type.
CREATE INDEX IF NOT EXISTS idx_foghorn_processing_jobs_completed_range
    ON foghorn.processing_jobs(completed_at ASC) INCLUDE (job_type, status)
    WHERE status IN ('completed', 'failed');

-- ============================================================================
-- ARTIFACT EVENT OUTBOX
-- ============================================================================
-- Per-copy monotonic revision for artifact node-copy events. The key matches the
-- ReplacingMergeTree identity so pooled Yugabyte sessions cannot regress a copy's
-- version. Allocation is inside the emitting transaction, so
-- concurrent updates converge deterministically (wall-clock ms would tie). Gaps from
-- rolled-back transactions are harmless — only strict increase matters. Counters are
-- intentionally retained beyond placement deletion because an old analytics event may remain.
CREATE TABLE IF NOT EXISTS foghorn.artifact_node_copy_version_counter (
    artifact_hash VARCHAR(32) NOT NULL,
    node_id VARCHAR(100) NOT NULL,
    value BIGINT NOT NULL CHECK (value >= 4503599627370496 AND value < 9007199254740992),
    PRIMARY KEY (artifact_hash, node_id)
);

-- Durable outbox for Foghorn artifact-lifecycle (DVR / VOD / Clip),
-- federation peer-registry, and artifact node-copy events. A drain worker
-- dispatches pending rows to Decklog with exponential backoff.

CREATE TABLE IF NOT EXISTS foghorn.artifact_event_outbox (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    -- event_kind discriminates the typed payload (clip_lifecycle,
    -- dvr_lifecycle, vod_lifecycle, federation_event, artifact_node_copy,
    -- storage_snapshot).
    event_kind   TEXT NOT NULL,
    tenant_id    UUID,
    stream_id    TEXT NOT NULL DEFAULT '',
    artifact_id  TEXT NOT NULL DEFAULT '',
    -- protojson-encoded typed payload (pb.{ClipLifecycleData,
    -- DVRLifecycleData,VodLifecycleData,FederationEventData,StorageSnapshot}).
    payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    claimed_at   TIMESTAMPTZ,
    attempts     INTEGER NOT NULL DEFAULT 0,
    last_error   TEXT,
    -- Backoff gate: a failed row is not re-eligible until NOW() >= next_retry_at. Without this
    -- a permanently-failing (poison) row resets claimed_at and is immediately re-claimed every
    -- poll, and since the claim is oldest-first + LIMIT batch, a cluster of poison rows would
    -- head-of-line starve every newer event. NULL = never failed, immediately eligible.
    next_retry_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_foghorn_artifact_event_outbox_pending_range
    ON foghorn.artifact_event_outbox(created_at ASC)
    WHERE completed_at IS NULL;

-- Retention scan for delivered rows, oldest-first by delivery.
CREATE INDEX IF NOT EXISTS idx_foghorn_artifact_event_outbox_completed_range
    ON foghorn.artifact_event_outbox(completed_at ASC)
    WHERE completed_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_foghorn_artifact_event_outbox_tenant
    ON foghorn.artifact_event_outbox(tenant_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_foghorn_artifact_event_outbox_stream
    ON foghorn.artifact_event_outbox(stream_id, created_at DESC)
    WHERE stream_id <> '';

-- Transactional outbox for Foghorn's domain events (pkg/events/outbox). Rows are
-- written in the transaction that commits the artifact or ingest-session state
-- change they describe and relayed to Decklog PublishDomainEvents. An artifact
-- event that also has a legacy artifact_event_outbox row shares its event_id with
-- that row's id. The DDL is outbox.TableDDL("foghorn") verbatim.
CREATE TABLE IF NOT EXISTS foghorn.domain_event_outbox (
    event_id          UUID PRIMARY KEY,
    event_type        TEXT NOT NULL,
    source            TEXT NOT NULL,
    aggregate_type    TEXT NOT NULL,
    aggregate_id      TEXT NOT NULL,
    aggregate_version BIGINT NOT NULL DEFAULT 0,
    scope             TEXT NOT NULL,
    tenant_id         UUID,
    actor_auth_type   TEXT NOT NULL DEFAULT '',
    actor_user_id     TEXT NOT NULL DEFAULT '',
    actor_token_hash  TEXT NOT NULL DEFAULT '',
    occurred_at       TIMESTAMPTZ NOT NULL,
    payload           BYTEA NOT NULL,
    enqueued_at       TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    next_attempt_at   TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    claimed_at        TIMESTAMPTZ,
    lease_token       UUID,
    attempts          INTEGER NOT NULL DEFAULT 0,
    last_error        TEXT,
    completed_at      TIMESTAMPTZ,
    CONSTRAINT chk_foghorn_domain_event_outbox_scope CHECK (scope IN ('tenant', 'platform')),
    CONSTRAINT chk_foghorn_domain_event_outbox_scope_tenant CHECK ((scope = 'tenant') = (tenant_id IS NOT NULL))
);

CREATE INDEX IF NOT EXISTS idx_foghorn_domain_event_outbox_pending_range
    ON foghorn.domain_event_outbox (enqueued_at ASC, event_id)
    WHERE completed_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_foghorn_domain_event_outbox_aggregate
    ON foghorn.domain_event_outbox (aggregate_type, aggregate_id, enqueued_at, event_id)
    WHERE completed_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_foghorn_domain_event_outbox_completed_range
    ON foghorn.domain_event_outbox (completed_at ASC)
    WHERE completed_at IS NOT NULL;

-- Durable command ledger for artifact creation attempts, keyed by the Commodore
-- creation-intent request_id. A create handler writes 'accepted' FIRST — before any
-- fallible precheck (storage cap, node selection, routing, idempotency probe) — so the
-- row exists the moment the RPC runs. On success 'committed' (with the artifact's
-- catalog_revision) is written atomically with the foghorn.artifacts insert; on any
-- pre-commit error exit the handler's deferred finalizer CAS-flips the still-'accepted'
-- row to 'rejected'. GetArtifactCreationStatus is a PURE READ of this ledger so
-- Commodore's convergence sweep resolves a lost/ambiguous create by the attempt's OWN
-- recorded outcome rather than inferring rejection from artifact-row absence (a
-- still-running create has no artifact row yet). The 'accepted' INSERT is idempotent on
-- request_id (ON CONFLICT DO NOTHING) so a retry never bumps updated_at, which
-- therefore marks the accept time; every terminal write bumps it. A row left stranded
-- 'accepted' (handler crashed between the accept and its terminal write) is terminalized
-- 'rejected' by the CreationCommandExpiryJob background worker past a hard deadline,
-- never from the status read path, so a read never races a concurrent commit.
CREATE TABLE IF NOT EXISTS foghorn.artifact_creation_commands (
    request_id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    kind VARCHAR(16) NOT NULL,          -- 'clip' | 'dvr' | 'vod'
    artifact_hash VARCHAR(32) NOT NULL,
    status VARCHAR(16) NOT NULL DEFAULT 'accepted', -- accepted | committed | rejected
    catalog_revision BIGINT NOT NULL DEFAULT 0,     -- foghorn.artifacts.catalog_revision at commit
    updated_at TIMESTAMP NOT NULL DEFAULT NOW(),
    -- Durable consumer ack: Commodore sets consumed_at (AckArtifactCreationCommand) once it
    -- has read this terminal (committed/rejected) outcome and terminalized its intent. The
    -- retention GC deletes a terminal row ONLY when consumed_at IS NOT NULL; an UNCONSUMED
    -- terminal outcome is NEVER time-deleted, because erasing a committed outcome Commodore
    -- has not yet read would make it read as MISSING and trip the bounded abort against a
    -- live artifact. The invariant is retention, not convergence: an unconsumed terminal row
    -- is retained until a durable ack consumes it. That ack is not guaranteed to arrive —
    -- Commodore may be unable to reach Foghorn, and a persistently-failing ack (e.g. an
    -- identity mismatch) backs off indefinitely without converging — so a stuck obligation is
    -- surfaced via the unconsumed-backlog WARN (CreationCommandExpiryJob), not silently
    -- cleared; clearing it needs operational intervention. NULL while 'accepted' or while the
    -- terminal outcome is unconsumed.
    consumed_at TIMESTAMP,
    CONSTRAINT artifact_creation_commands_kind_check CHECK (kind IN ('clip', 'dvr', 'vod')),
    CONSTRAINT artifact_creation_commands_status_check CHECK (status IN ('accepted', 'committed', 'rejected'))
);

-- Expiry-worker scan index: 'accepted' rows oldest-first by updated_at. Partial so the
-- committed/rejected terminal rows (kept for the status read + retained until the
-- retention horizon) never widen the bounded scan the CreationCommandExpiryJob runs
-- each minute.
CREATE INDEX IF NOT EXISTS idx_foghorn_creation_commands_accepted_range
    ON foghorn.artifact_creation_commands(updated_at ASC)
    WHERE status = 'accepted';

-- Retention-GC scan index: consumed terminal ('committed'/'rejected') rows oldest-first by
-- consumed_at. Partial on the exact GC predicate (terminal AND consumed_at IS NOT NULL) so
-- the bounded delete pass — which orders and range-filters on consumed_at, the retention
-- anchor — never scans the unconsumed rows it must retain, nor degrades with total
-- historical volume. The window starts at consumption, not the terminal transition, so a
-- row terminalized long ago but only just consumed survives a full horizon past its ack.
CREATE INDEX IF NOT EXISTS idx_foghorn_creation_commands_terminal_gc_range
    ON foghorn.artifact_creation_commands(consumed_at ASC)
    WHERE status IN ('committed', 'rejected') AND consumed_at IS NOT NULL;

-- Processing-job retention keeps a clip's job while its creation outcome is unconsumed; this answers that probe.
CREATE INDEX IF NOT EXISTS idx_foghorn_creation_commands_unconsumed_artifact
    ON foghorn.artifact_creation_commands(artifact_hash)
    WHERE consumed_at IS NULL;

-- ============================================================================
-- DURABLE VERIFIED MEDIA AUTHORITY
-- ============================================================================

CREATE TABLE IF NOT EXISTS foghorn.media_authorities (
    authority_kind VARCHAR(32) NOT NULL,
    authority_id VARCHAR(255) NOT NULL,
    authority_version BIGINT NOT NULL CHECK (authority_version > 0),
    signer_key_id VARCHAR(255) NOT NULL,
    audience_cell_id VARCHAR(255) NOT NULL,
    issued_at TIMESTAMPTZ NOT NULL,
    refresh_after TIMESTAMPTZ NOT NULL,
    valid_until TIMESTAMPTZ NOT NULL,
    payload_sha256 BYTEA NOT NULL CHECK (octet_length(payload_sha256) = 32),
    signed_envelope BYTEA NOT NULL,
    payload BYTEA NOT NULL,
    source_revisions JSONB NOT NULL DEFAULT '[]'::jsonb,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    confirmed_at TIMESTAMPTZ NOT NULL DEFAULT 'epoch',
    PRIMARY KEY (authority_kind, authority_id),
    CONSTRAINT chk_foghorn_media_authority_kind
        CHECK (authority_kind IN ('tenant', 'media_object')),
    CONSTRAINT chk_foghorn_media_authority_times
        CHECK (issued_at <= refresh_after AND refresh_after < valid_until),
    CONSTRAINT chk_foghorn_media_authority_audience
        CHECK (btrim(audience_cell_id) <> ''),
    CONSTRAINT chk_foghorn_media_authority_source_revisions
        CHECK (jsonb_typeof(source_revisions) = 'array')
);

CREATE INDEX IF NOT EXISTS idx_foghorn_media_authorities_refresh
    ON foghorn.media_authorities(refresh_after);

CREATE INDEX IF NOT EXISTS idx_foghorn_media_authorities_expiry_range
    ON foghorn.media_authorities(valid_until ASC);

CREATE INDEX IF NOT EXISTS idx_foghorn_media_authorities_inventory
    ON foghorn.media_authorities(authority_kind COLLATE "C" ASC, authority_id COLLATE "C" ASC)
    INCLUDE (authority_version, valid_until);

-- Present while the cell may hold media authority older than what it last
-- acknowledged: its database was restored, or the control plane found it holding
-- something other than what it acknowledged. While it is present an authority
-- is decided on only once the control plane has sent it again; the row goes
-- when the cell's summary of what it holds matches the control plane's record.
CREATE TABLE IF NOT EXISTS foghorn.media_authority_restore_fence (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    fenced_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- A restored database has lost the rows written after its backup. The time is
-- the end of the hour, so that a fence raised repeatedly adds one row an hour.
CREATE OR REPLACE FUNCTION foghorn.restart_node_connection_record() RETURNS trigger AS $$
BEGIN
    INSERT INTO foghorn.node_connection_record (complete_since)
    VALUES (date_trunc('hour', clock_timestamp()) + INTERVAL '1 hour')
    ON CONFLICT (complete_since) DO NOTHING;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS restart_node_connection_record ON foghorn.media_authority_restore_fence;
CREATE TRIGGER restart_node_connection_record
    AFTER INSERT OR UPDATE ON foghorn.media_authority_restore_fence
    FOR EACH ROW EXECUTE FUNCTION foghorn.restart_node_connection_record();

CREATE TABLE IF NOT EXISTS foghorn.tenant_authority_projection (
    tenant_id UUID PRIMARY KEY,
    authority_version BIGINT NOT NULL CHECK (authority_version > 0),
    lifecycle VARCHAR(20) NOT NULL,
    billing_decision VARCHAR(32) NOT NULL,
    billing_model VARCHAR(20) NOT NULL,
    official_cluster_id VARCHAR(255),
    allow_platform_shared_playback BOOLEAN NOT NULL DEFAULT FALSE,
    max_streams INTEGER NOT NULL DEFAULT 0 CHECK (max_streams >= 0),
    max_viewers INTEGER NOT NULL DEFAULT 0 CHECK (max_viewers >= 0),
    allowances JSONB NOT NULL DEFAULT '[]'::jsonb,
    decision_reason TEXT NOT NULL DEFAULT '',
    local_read_ready BOOLEAN NOT NULL DEFAULT FALSE,
    local_ingest_ready BOOLEAN NOT NULL DEFAULT FALSE,
    local_source_ready BOOLEAN NOT NULL DEFAULT FALSE,
    valid_until TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Set when a tenant authority brings back a tenant the cell held only past
    -- its validity, or not at all. Object copies of the tenant applied before it
    -- are withheld until the control plane sends them again: they were not
    -- corrected while the tenant was out, and nothing orders their corrections
    -- before the tenant's return.
    objects_trusted_from TIMESTAMPTZ,
    -- The tenant placement policy set this cell held before the current
    -- authority raised its placement revision, and when that happened. An
    -- object compiled against that previous revision is evaluated against it
    -- for a bounded window while its recompiled authority is still on its way.
    -- NULL when the cell held no earlier revision of the same schema.
    previous_placement_policy BYTEA,
    placement_superseded_at TIMESTAMPTZ,
    CONSTRAINT chk_tenant_authority_projection_lifecycle
        CHECK (lifecycle IN ('active', 'inactive', 'tombstone')),
    CONSTRAINT chk_tenant_authority_projection_billing
        CHECK (billing_decision IN ('allow', 'payment_required', 'suspended', 'inactive')),
    CONSTRAINT chk_tenant_authority_projection_model
        CHECK (billing_model IN ('unspecified', 'postpaid', 'prepaid')),
    CONSTRAINT chk_tenant_authority_allowances
        CHECK (jsonb_typeof(allowances) = 'array')
);

CREATE TABLE IF NOT EXISTS foghorn.tenant_authority_grants (
    tenant_id UUID NOT NULL REFERENCES foghorn.tenant_authority_projection(tenant_id) ON DELETE CASCADE,
    cluster_id VARCHAR(255) NOT NULL,
    authority_version BIGINT NOT NULL CHECK (authority_version > 0),
    access_source VARCHAR(50) NOT NULL,
    access_level VARCHAR(50) NOT NULL DEFAULT '',
    subscription_status VARCHAR(50) NOT NULL,
    cluster_class VARCHAR(50) NOT NULL DEFAULT '',
    cluster_type VARCHAR(50) NOT NULL DEFAULT '',
    deployment_model VARCHAR(50) NOT NULL DEFAULT '',
    owner_tenant_id UUID,
    expires_at TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, cluster_id),
    CONSTRAINT chk_tenant_authority_grant_source
        CHECK (access_source IN ('platform_tier', 'owner', 'private_invite', 'marketplace_subscription', 'operator_override')),
    CONSTRAINT chk_tenant_authority_grant_status
        CHECK (subscription_status = 'active')
);

-- The last trust level a billing read returned for each tenant. When billing
-- cannot be read, viewer admission holds a tenant to this level, and a tenant
-- without a row to owner preview only.
CREATE TABLE IF NOT EXISTS foghorn.tenant_trust_levels (
    tenant_id UUID PRIMARY KEY,
    account_unverified BOOLEAN NOT NULL,
    observed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_tenant_authority_grants_cluster
    ON foghorn.tenant_authority_grants(cluster_id, tenant_id);

CREATE TABLE IF NOT EXISTS foghorn.media_object_authority_projection (
    authority_id VARCHAR(255) PRIMARY KEY,
    authority_version BIGINT NOT NULL CHECK (authority_version > 0),
    object_kind VARCHAR(20) NOT NULL,
    tenant_id UUID NOT NULL,
    user_id UUID,
    internal_name VARCHAR(255) NOT NULL,
    playback_id VARCHAR(255) NOT NULL,
    lifecycle VARCHAR(20) NOT NULL,
    origin_cluster_id VARCHAR(255),
    playback_policy_kind VARCHAR(20) NOT NULL,
    playback_policy BYTEA NOT NULL,
    stream_id UUID,
    ingest_mode VARCHAR(32),
    artifact_id VARCHAR(255),
    artifact_hash VARCHAR(255),
    artifact_kind VARCHAR(20),
    -- The deleted artifact this restored one takes the place of. While this row
    -- exists, an authority for that artifact is not projected.
    supersedes_artifact_id VARCHAR(255),
    local_read_ready BOOLEAN NOT NULL DEFAULT FALSE,
    local_ingest_ready BOOLEAN NOT NULL DEFAULT FALSE,
    local_source_ready BOOLEAN NOT NULL DEFAULT FALSE,
    publishing_credential_sha256 BYTEA,
    valid_until TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_media_object_authority_kind
        CHECK (object_kind IN ('live_stream', 'artifact')),
    CONSTRAINT chk_media_object_authority_lifecycle
        CHECK (lifecycle IN ('active', 'inactive', 'tombstone')),
    CONSTRAINT chk_media_object_authority_policy
        CHECK (playback_policy_kind IN ('public', 'jwt', 'webhook', 'deny')),
    CONSTRAINT chk_media_object_authority_publishing_credential
        CHECK (publishing_credential_sha256 IS NULL OR octet_length(publishing_credential_sha256) = 32),
    CONSTRAINT chk_media_object_authority_shape
        CHECK (
            (object_kind = 'live_stream' AND stream_id IS NOT NULL AND ingest_mode IS NOT NULL AND artifact_id IS NULL AND artifact_hash IS NULL AND artifact_kind IS NULL)
            OR
            (object_kind = 'artifact' AND stream_id IS NULL AND ingest_mode IS NULL AND artifact_id IS NOT NULL AND artifact_hash IS NOT NULL AND artifact_kind IN ('vod', 'dvr', 'clip', 'chapter'))
        )
);

ALTER TABLE foghorn.tenant_authority_projection
    ADD COLUMN IF NOT EXISTS local_read_ready BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE foghorn.media_object_authority_projection
    ADD COLUMN IF NOT EXISTS local_read_ready BOOLEAN NOT NULL DEFAULT FALSE;

CREATE UNIQUE INDEX IF NOT EXISTS uq_media_object_authority_active_internal_name
    ON foghorn.media_object_authority_projection(internal_name)
    WHERE lifecycle = 'active';

CREATE UNIQUE INDEX IF NOT EXISTS uq_media_object_authority_active_playback_id
    ON foghorn.media_object_authority_projection((lower(playback_id)))
    WHERE lifecycle = 'active';

CREATE INDEX IF NOT EXISTS idx_media_object_authority_internal_name
    ON foghorn.media_object_authority_projection(internal_name);

CREATE INDEX IF NOT EXISTS idx_media_object_authority_playback_id
    ON foghorn.media_object_authority_projection((lower(playback_id)));

CREATE INDEX IF NOT EXISTS idx_media_object_authority_tenant
    ON foghorn.media_object_authority_projection(tenant_id, object_kind);

-- The managed streams of a cell, read as a whole on each pass, apart from the authorities of every other stream and
-- artifact.
CREATE INDEX IF NOT EXISTS idx_media_object_authority_mist_native
    ON foghorn.media_object_authority_projection(authority_id ASC)
    WHERE object_kind = 'live_stream' AND ingest_mode = 'mist_native';

CREATE INDEX IF NOT EXISTS idx_media_object_authority_artifact_hash
    ON foghorn.media_object_authority_projection(artifact_hash)
    WHERE artifact_hash IS NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS uq_media_object_authority_publishing_credential
    ON foghorn.media_object_authority_projection(publishing_credential_sha256)
    WHERE publishing_credential_sha256 IS NOT NULL AND lifecycle = 'active';

-- Publisher preflight must also resolve inactive and tombstoned credentials
-- so their signed authority can reject admission without a table scan.
CREATE INDEX IF NOT EXISTS idx_media_object_authority_publishing_credential_lookup
    ON foghorn.media_object_authority_projection(publishing_credential_sha256)
    WHERE publishing_credential_sha256 IS NOT NULL;

CREATE TABLE IF NOT EXISTS foghorn.media_authority_apply_audit (
    id BIGSERIAL PRIMARY KEY,
    authority_kind VARCHAR(32),
    authority_id VARCHAR(255),
    authority_version BIGINT,
    signer_key_id VARCHAR(255),
    payload_sha256 BYTEA,
    outcome VARCHAR(32) NOT NULL,
    reason TEXT NOT NULL DEFAULT '',
    observed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_media_authority_apply_outcome
        CHECK (outcome IN (
            'applied', 'duplicate', 'stale_version_rejected', 'rollback_rejected',
            'conflict_rejected', 'terminal_lifecycle_rejected', 'verification_rejected'
        ))
);

CREATE INDEX IF NOT EXISTS idx_media_authority_apply_audit_authority
    ON foghorn.media_authority_apply_audit(authority_kind, authority_id, observed_at DESC);

CREATE INDEX IF NOT EXISTS idx_media_authority_apply_audit_retention_range
    ON foghorn.media_authority_apply_audit(observed_at ASC);

-- Control-replica liveness ledger. Every Foghorn replica in a cell heartbeats its
-- own placement capability here; a cell attests schema-2 placement enforcement to
-- Commodore only when every live replica reports it.
CREATE TABLE IF NOT EXISTS foghorn.control_replicas (
    replica_id VARCHAR(255) PRIMARY KEY CHECK (btrim(replica_id) <> ''),
    release_version TEXT NOT NULL DEFAULT '',
    placement_schema_version INTEGER NOT NULL CHECK (placement_schema_version > 0),
    placement_enforced BOOLEAN NOT NULL DEFAULT FALSE,
    -- Level 1: accepts 30-day media-object authorities, fetches an authority the
    -- cell does not hold, reports the authorities it decides on. A replica that
    -- predates the column stays at 0; the cell attests the minimum.
    authority_feature_level INTEGER NOT NULL DEFAULT 0,
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Level 1: starts each edge update with an attempt ID, saves every update
    -- result before acknowledging it, records each Mist package sent and raises
    -- node_update_state.row_version. New edge updates start only while no live
    -- replica is below the level this binary requires. Level 2 also writes
    -- node modes with node_maintenance.mode_version. A replica that predates
    -- the column stays at 0.
    update_feature_level INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_foghorn_control_replicas_seen_range
    ON foghorn.control_replicas(last_seen_at ASC);

-- The cell's last Quartermaster placement membership: its clusters, their
-- active flags, and their edge nodes' admission. Replicas place from it while
-- Quartermaster is unreachable, including after a restart. A row changes only
-- when the membership revision does; observed_at is Quartermaster's read
-- instant and orders writes from replicas that received revisions at
-- different times. confirmed_at is when a replica stored this revision.
CREATE TABLE IF NOT EXISTS foghorn.placement_membership_snapshot (
    cell_id VARCHAR(100) PRIMARY KEY CHECK (btrim(cell_id) <> ''),
    revision TEXT NOT NULL CHECK (revision <> ''),
    payload BYTEA NOT NULL,
    observed_at TIMESTAMPTZ NOT NULL,
    confirmed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- How far each node has been sent the deletes of relay-cacheable artifacts
-- (clips, VODs, DVR chapters). Every such artifact deleted before
-- covered_through reached the node; the registration re-drive sends it the
-- ones after, so a node that reconnects after the fan-out window still drops
-- its relay caches of them. No row means the node has been sent none yet.
CREATE TABLE IF NOT EXISTS foghorn.node_relay_delete_cursor (
    node_id VARCHAR(100) PRIMARY KEY CHECK (btrim(node_id) <> ''),
    covered_through TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_foghorn_dvr_chapters_playback_artifact
    ON foghorn.dvr_chapters(playback_artifact_hash)
    WHERE playback_artifact_hash IS NOT NULL;

-- Open projected sessions are a small, live subset of the retained session
-- history. The included columns let the claim, reaper and node-reconcile reads
-- answer from the index without fetching each session row.
CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_sessions_projected_node_covering
    ON foghorn.ingest_sessions(node_id ASC, started_at ASC)
    INCLUDE (tenant_id, stream_internal_name, ingest_cluster_id, start_trigger_uuid)
    WHERE ended_at IS NULL AND projection_state = 'active';

CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_sessions_open_trigger
    ON foghorn.ingest_sessions(node_id, start_trigger_uuid)
    WHERE ended_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_sessions_stream_lookup
    ON foghorn.ingest_sessions(stream_internal_name);

-- Retention scan for ended generations (RetentionJob deletes them oldest-first past the horizon).
CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_sessions_ended_range
    ON foghorn.ingest_sessions(ended_at ASC)
    WHERE ended_at IS NOT NULL;

-- Existing markers precede node-bound publisher leases. New markers await
-- the global owner's acknowledgement before ordinary retention removes them.
ALTER TABLE foghorn.ingest_admission_abandonments ADD COLUMN IF NOT EXISTS publisher_lease_settled_at TIMESTAMPTZ DEFAULT NOW();
ALTER TABLE foghorn.ingest_admission_abandonments ALTER COLUMN publisher_lease_settled_at DROP DEFAULT;
ALTER TABLE foghorn.ingest_admission_abandonments ADD COLUMN IF NOT EXISTS publisher_sessions_settled_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_publisher_abandonments_sessions_unsettled
    ON foghorn.ingest_admission_abandonments(created_at ASC, node_id, start_trigger_uuid)
    WHERE publisher_sessions_settled_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_publisher_abandonments_unsettled ON foghorn.ingest_admission_abandonments(created_at ASC)
    WHERE publisher_lease_settled_at IS NULL;

ALTER TABLE foghorn.ingest_sessions ADD COLUMN IF NOT EXISTS publisher_lease_strict_owner BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE foghorn.ingest_sessions ADD COLUMN IF NOT EXISTS publisher_admission_version SMALLINT NOT NULL DEFAULT 0;
-- Node/execution identity and legacy release checks also read ended sessions.
-- Cover all protocol versions while preserving each discovered tenant owner.
CREATE INDEX IF NOT EXISTS idx_foghorn_ingest_sessions_execution_identity
    ON foghorn.ingest_sessions(node_id, start_trigger_uuid)
    INCLUDE (tenant_id, stream_internal_name, ingest_cluster_id, ended_at, connector_pid, publisher_admission_version);


ALTER TABLE foghorn.ingest_sessions ADD COLUMN IF NOT EXISTS publisher_lease_released_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_publisher_lease_release_pending ON foghorn.ingest_sessions(ended_at ASC, tenant_id, id)
    WHERE publisher_admission_version=1 AND ended_at IS NOT NULL AND publisher_lease_released_at IS NULL;

-- These operations keep publisher transaction branching beside the cell's data.
-- Redis projection is deliberately outside both transactions.
CREATE OR REPLACE FUNCTION foghorn.enqueue_publisher_event_v1(p_tenant uuid, p_stream uuid, p_event jsonb)
RETURNS void LANGUAGE plpgsql VOLATILE SET search_path = pg_catalog, foghorn AS $$
BEGIN
    IF p_stream IS NULL THEN RETURN; END IF;
    IF p_event IS NULL OR p_event->>'TenantID' IS DISTINCT FROM p_tenant::text
       OR p_event->>'AggregateID' IS DISTINCT FROM p_stream::text
       OR p_event->>'Source' IS DISTINCT FROM 'foghorn'
       OR p_event->>'Type' NOT IN ('stream.connected', 'stream.idle') THEN
        RAISE EXCEPTION 'publisher event scope mismatch' USING ERRCODE = '22023';
    END IF;
    INSERT INTO foghorn.domain_event_outbox
        (event_id, event_type, source, aggregate_type, aggregate_id, aggregate_version,
         scope, tenant_id, actor_auth_type, actor_user_id, actor_token_hash, occurred_at, payload)
    VALUES ((p_event->>'ID')::uuid, p_event->>'Type', 'foghorn', 'streams', p_stream::text,
            (p_event->>'AggregateVersion')::bigint, 'tenant', p_tenant,
            COALESCE(p_event->'Actor'->>'AuthType', ''), COALESCE(p_event->'Actor'->>'UserID', ''),
            CASE WHEN p_event->'Actor'->>'TokenHash' = '0' THEN '' ELSE COALESCE(p_event->'Actor'->>'TokenHash', '') END,
            (p_event->>'Time')::timestamptz, decode(p_event->>'Data', 'base64'));
END;
$$;

-- A session's media process name is fixed for its entire lifetime.
ALTER TABLE foghorn.ingest_sessions ADD COLUMN IF NOT EXISTS runtime_layout_version SMALLINT NOT NULL DEFAULT 0;
ALTER TABLE foghorn.ingest_sessions ADD COLUMN IF NOT EXISTS runtime_name TEXT NOT NULL DEFAULT '';
ALTER TABLE foghorn.ingest_sessions DROP CONSTRAINT IF EXISTS chk_ingest_runtime_binding;
ALTER TABLE foghorn.ingest_sessions ADD CONSTRAINT chk_ingest_runtime_binding CHECK (
 runtime_layout_version=0 OR (runtime_layout_version=1 AND publisher_lease_epoch>0 AND runtime_name='live+'||stream_internal_name||'_fw1p_'||replace(id::text,'-','') AND length(runtime_name)<=100));
CREATE OR REPLACE FUNCTION foghorn.guard_ingest_runtime_binding()
RETURNS TRIGGER LANGUAGE plpgsql SET search_path = pg_catalog, foghorn AS $$
BEGIN
 IF (OLD.runtime_layout_version=1 OR NEW.runtime_layout_version=1) AND
    ROW(NEW.runtime_layout_version,NEW.runtime_name,NEW.id,NEW.node_id,NEW.stream_internal_name,NEW.tenant_id)
    IS DISTINCT FROM ROW(OLD.runtime_layout_version,OLD.runtime_name,OLD.id,OLD.node_id,OLD.stream_internal_name,OLD.tenant_id) THEN
  RAISE EXCEPTION 'publisher runtime binding is immutable' USING ERRCODE = '23514';
 END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_ingest_runtime_binding
BEFORE UPDATE OF runtime_layout_version,runtime_name,id,node_id,stream_internal_name,tenant_id ON foghorn.ingest_sessions
FOR EACH ROW EXECUTE FUNCTION foghorn.guard_ingest_runtime_binding();

CREATE OR REPLACE FUNCTION foghorn.enqueue_publisher_session_event_v1(p_tenant uuid, p_stream uuid, p_event jsonb, p_session uuid, p_prefix text)
RETURNS void LANGUAGE plpgsql VOLATILE SET search_path = pg_catalog, foghorn AS $$
BEGIN
    -- Older replicas provide no prefix. Upgraded producers supply the generated
    -- protobuf string tag and the fixed UUID length; SQL supplies the locked UUID.
    IF p_prefix IS NOT NULL THEN
        IF p_session IS NULL OR octet_length(decode(p_prefix,'base64')) <> 2 THEN
            RAISE EXCEPTION 'publisher event session identity missing' USING ERRCODE='22023';
        END IF;
        p_event := jsonb_set(p_event,'{Data}',to_jsonb(encode(
            decode(p_event->>'Data','base64') || decode(p_prefix,'base64') || convert_to(p_session::text,'UTF8'), 'base64')));
    END IF;
    PERFORM foghorn.enqueue_publisher_event_v1(p_tenant,p_stream,p_event);
END;
$$;

-- Network address the publisher connected from, as Mist's PUSH_REWRITE reported it at
-- admission. NULL on sessions admitted before it was recorded. Abuse review and the publisher
-- blocklist read it; it is never exposed to tenants.
ALTER TABLE foghorn.ingest_sessions ADD COLUMN IF NOT EXISTS publisher_address VARCHAR(64);

CREATE OR REPLACE FUNCTION foghorn.prepare_publisher_admission_v1(p jsonb)
RETURNS jsonb LANGUAGE plpgsql VOLATILE SET search_path = pg_catalog, foghorn AS $$
DECLARE
    tid uuid := (p->>'tenant_id')::uuid;
    sid uuid := NULLIF(p->>'stream_id', '')::uuid;
    node text := p->>'node_id';
    stream text := p->>'internal_name';
    execution text := p->>'trigger_uuid';
    pid bigint := (p->>'connector_pid')::bigint;
    fired bigint := (p->>'started_at_millis')::bigint;
    cap integer := COALESCE((p->'authority'->>'CapacityMaxStreams')::integer, 0);
    lease_epoch bigint := COALESCE((p->>'publisher_lease_epoch')::bigint, 0);
    layout_version smallint := COALESCE((p->>'runtime_layout_version')::smallint,0);
    bound_runtime text := COALESCE(p->>'runtime_name','');
    current_row foghorn.ingest_sessions%ROWTYPE;
    incumbent foghorn.ingest_sessions%ROWTYPE;
    generation uuid;
    revision bigint;
    stop_claims jsonb := '[]'::jsonb;
    stale_reason text;
    result_outcome integer := 1;
BEGIN
    IF tid IS NULL OR node IS NULL OR btrim(node) = '' OR stream IS NULL OR btrim(stream) = ''
       OR execution IS NULL OR btrim(execution) = '' OR pid <= 0 OR fired <= 0 OR cap < 0 OR lease_epoch < 0 OR layout_version NOT IN (0,1) THEN
        RAISE EXCEPTION 'publisher admission identity missing' USING ERRCODE = '22023';
    END IF;
    PERFORM pg_advisory_xact_lock(hashtext('push-admission:' || octet_length(node) || ':' || node || ':' || octet_length(execution) || ':' || execution)::bigint);
    IF EXISTS (SELECT 1 FROM foghorn.ingest_admission_abandonments a WHERE a.node_id=node AND a.start_trigger_uuid=execution) THEN
        RETURN jsonb_build_object('outcome', 2);
    END IF;
    PERFORM pg_advisory_xact_lock(hashtext('tenant-capacity:' || octet_length(tid::text) || ':' || tid::text)::bigint);
    PERFORM pg_advisory_xact_lock(hashtext(octet_length(tid::text) || ':' || tid::text || ':' || octet_length(stream) || ':' || stream)::bigint);
    SELECT * INTO current_row FROM foghorn.ingest_sessions s
      WHERE s.tenant_id=tid AND s.node_id=node AND s.start_trigger_uuid=execution FOR UPDATE;
    IF FOUND THEN
        IF current_row.stream_internal_name <> stream OR current_row.connector_pid <> pid THEN
            RETURN jsonb_build_object('outcome', 3);
        END IF;
        IF current_row.ended_at IS NOT NULL OR current_row.ingest_disconnect_requested_at IS NOT NULL THEN
            RETURN jsonb_build_object('outcome', 2, 'generation', current_row.id);
        END IF;
        IF current_row.runtime_layout_version=1 AND layout_version<>1 THEN
            RETURN jsonb_build_object('outcome',6,'generation',current_row.id);
        END IF;
        IF current_row.publisher_lease_epoch > 0 AND current_row.publisher_lease_epoch <> lease_epoch THEN
            RETURN jsonb_build_object('outcome',6,'generation',current_row.id);
        END IF;
        IF current_row.projection_state='pending' AND (
             current_row.media_authority_version IS DISTINCT FROM NULLIF((p->'authority'->>'MediaAuthorityVersion')::bigint,0)
             OR current_row.tenant_authority_version IS DISTINCT FROM NULLIF((p->'authority'->>'TenantAuthorityVersion')::bigint,0)
             OR current_row.processes_json IS DISTINCT FROM COALESCE(p->'authority'->>'ProcessesJSON','')
             OR current_row.dvr_intent IS DISTINCT FROM NULLIF(p->'dvr_intent','null'::jsonb)) THEN
            RETURN jsonb_build_object('outcome',6,'generation',current_row.id);
        END IF;
        generation := current_row.id;
        UPDATE foghorn.ingest_sessions SET publisher_admission_version=1,
          publisher_lease_strict_owner=publisher_lease_strict_owner OR COALESCE((p->>'strict_lease_owner')::boolean,false)
          WHERE tenant_id=tid AND id=generation;
    ELSE
        SELECT * INTO incumbent FROM foghorn.ingest_sessions s
          WHERE s.tenant_id=tid AND s.stream_internal_name=stream AND s.ended_at IS NULL FOR UPDATE;
        IF FOUND THEN
            IF incumbent.node_id <> node THEN
                IF COALESCE(p->>'takeover_generation', '') <> incumbent.id::text THEN
                    RETURN jsonb_build_object('outcome', 5, 'incumbent_generation', incumbent.id, 'incumbent_node', incumbent.node_id,
                      'incumbent_cluster', COALESCE(incumbent.ingest_cluster_id, ''));
                END IF;
                stale_reason := 'superseded_by_new_node';
            ELSIF incumbent.connector_pid=pid AND fired > incumbent.started_at_unix_millis THEN
                stale_reason := 'superseded_pid_reuse';
            ELSIF incumbent.connector_pid <> pid AND incumbent.projection_state='pending'
                  AND incumbent.started_at < NOW() - ((p->>'admission_window_ms')::bigint * INTERVAL '1 millisecond') THEN
                stale_reason := 'admission_lapsed';
            ELSE
                RETURN jsonb_build_object('outcome', 3);
            END IF;
            -- A takeover cannot destroy its incumbent unless tombstone/capacity checks admit its successor.
            IF stale_reason <> 'superseded_by_new_node' THEN
                UPDATE foghorn.ingest_sessions SET ended_at=NOW(), ended_reason=stale_reason,
                  ended_at_unix_millis=CASE WHEN stale_reason='superseded_pid_reuse' THEN fired ELSE (EXTRACT(EPOCH FROM NOW())*1000)::bigint END
                  WHERE id=incumbent.id AND tenant_id=tid;
            END IF;
        END IF;
        IF EXISTS (SELECT 1 FROM foghorn.ingest_close_tombstones t WHERE t.tenant_id=tid AND t.node_id=node
                   AND t.connector_pid=pid AND t.stream_internal_name=stream AND t.close_unix_millis >= fired) THEN
            result_outcome := 2;
        ELSIF cap > 0 AND ((SELECT count(*) FROM foghorn.ingest_sessions s WHERE s.tenant_id=tid AND s.ended_at IS NULL)
            + (SELECT count(DISTINCT s.stream_internal_name) FROM foghorn.pull_ingest_sessions s WHERE s.tenant_id=tid AND s.ended_at IS NULL))
              - (CASE WHEN stale_reason='superseded_by_new_node' THEN 1 ELSE 0 END) >= cap THEN
            result_outcome := 4;
        END IF;
        IF stale_reason='superseded_by_new_node' AND result_outcome <> 1 THEN
            RETURN jsonb_build_object('outcome', result_outcome);
        END IF;
        IF stale_reason IS NOT NULL THEN
            IF stale_reason='superseded_by_new_node' THEN
                UPDATE foghorn.ingest_sessions SET ended_at=NOW(), ended_at_unix_millis=fired, ended_reason=stale_reason
                  WHERE id=incumbent.id AND tenant_id=tid;
                -- A confirmed incumbent wrote stream_start and its node is gone, so no Mist STREAM_END
                -- may end it. Its offline effect owes only the end the caller built for it.
                IF incumbent.projection_state='active' AND COALESCE(octet_length(decode(p->>'takeover_end','base64')),0)>0 THEN
                    INSERT INTO foghorn.source_projection_revision_counter(tenant_id,stream_internal_name,value)
                      VALUES(tid,stream,4503599627370497)
                      ON CONFLICT(tenant_id,stream_internal_name) DO UPDATE SET value=foghorn.source_projection_revision_counter.value+1
                      RETURNING value INTO revision;
                    INSERT INTO foghorn.ingest_offline_effects(tenant_id,stream_internal_name,source_node_id,source_generation,source_revision,
                        set_node_offline,set_node_offline_done,teardown_stream,teardown_done,broadcast_offline,broadcast_offline_done,
                        decklog_trigger,decklog_done)
                      VALUES(tid,stream,incumbent.node_id,incumbent.id,revision,false,true,false,true,false,true,
                        decode(p->>'takeover_end','base64'),false);
                END IF;
            END IF;
            PERFORM foghorn.enqueue_publisher_session_event_v1(tid, sid, p->'idle_event', incumbent.id, p->>'idle_session_prefix');
            WITH stopped AS (
                UPDATE foghorn.artifacts SET dvr_start_dispatch=jsonb_set(COALESCE(dvr_start_dispatch,'{}'::jsonb),'{state}','"stop_pending"'::jsonb),
                    status='stopping', updated_at=NOW()
                WHERE tenant_id=tid AND ingest_generation=incumbent.id AND artifact_type='dvr'
                  AND status IN ('requested','starting','recording')
                RETURNING artifact_hash, COALESCE(dvr_start_dispatch->>'node_id','') AS storage_node_id
            ) SELECT COALESCE(jsonb_agg(jsonb_build_object('DVRHash',artifact_hash,'StorageNodeID',storage_node_id)),'[]'::jsonb) INTO stop_claims FROM stopped;
            IF stale_reason <> 'superseded_by_new_node' AND result_outcome <> 1 THEN
                INSERT INTO foghorn.source_projection_revision_counter(tenant_id,stream_internal_name,value)
                  VALUES(tid,stream,4503599627370497)
                  ON CONFLICT(tenant_id,stream_internal_name) DO UPDATE SET value=foghorn.source_projection_revision_counter.value+1
                  RETURNING value INTO revision;
                INSERT INTO foghorn.ingest_offline_effects(tenant_id,stream_internal_name,source_node_id,source_generation,source_revision,
                    set_node_offline,set_node_offline_done,teardown_stream,teardown_done,broadcast_offline,broadcast_offline_done,decklog_done)
                  VALUES(tid,stream,incumbent.node_id,incumbent.id,revision,
                    stale_reason='superseded_pid_reuse',stale_reason<>'superseded_pid_reuse',
                    stale_reason='superseded_pid_reuse',stale_reason<>'superseded_pid_reuse',
                    stale_reason='superseded_pid_reuse',stale_reason<>'superseded_pid_reuse',true);
            END IF;
        END IF;
        IF result_outcome <> 1 THEN
            RETURN jsonb_build_object('outcome',result_outcome,'stop_claims',stop_claims);
        END IF;
        generation := (p->>'generation')::uuid;
        IF layout_version=1 AND (lease_epoch<=0 OR NOT COALESCE((p->>'strict_lease_owner')::boolean,false)
          OR bound_runtime<>'live+'||stream||'_fw1p_'||replace(generation::text,'-','') OR length(bound_runtime)>100) THEN
            RAISE EXCEPTION 'invalid isolated publisher runtime' USING ERRCODE = '22023';
        END IF;
        INSERT INTO foghorn.ingest_sessions(id,tenant_id,node_id,stream_internal_name,connector_pid,start_trigger_uuid,
          started_at_unix_millis,dvr_intent,ingest_cluster_id,stream_id,media_authority_id,media_authority_version,
          tenant_authority_version,processes_json,capacity_max_streams,publisher_admission_version,publisher_lease_strict_owner,publisher_lease_epoch,runtime_layout_version,runtime_name,
          publisher_address)
        VALUES(generation,tid,node,stream,pid,execution,fired,NULLIF(p->'dvr_intent','null'::jsonb),NULLIF(p->>'ingest_cluster_id',''),sid,
          NULLIF(p->'authority'->>'MediaAuthorityID',''),NULLIF((p->'authority'->>'MediaAuthorityVersion')::bigint,0),
          NULLIF((p->'authority'->>'TenantAuthorityVersion')::bigint,0),COALESCE(p->'authority'->>'ProcessesJSON',''),cap,1,COALESCE((p->>'strict_lease_owner')::boolean,false),lease_epoch,layout_version,bound_runtime,
          NULLIF(left(btrim(COALESCE(p->>'publisher_address','')),64),''));
        PERFORM foghorn.enqueue_publisher_session_event_v1(tid,sid,p->'connected_event', generation, p->>'connected_session_prefix');
        SELECT * INTO current_row FROM foghorn.ingest_sessions s WHERE s.id=generation AND s.tenant_id=tid;
    END IF;
    revision := current_row.source_revision;
    IF revision IS NULL THEN
        INSERT INTO foghorn.source_projection_revision_counter(tenant_id,stream_internal_name,value)
          VALUES(tid,stream,4503599627370497)
          ON CONFLICT(tenant_id,stream_internal_name) DO UPDATE SET value=foghorn.source_projection_revision_counter.value+1
          RETURNING value INTO revision;
        UPDATE foghorn.ingest_sessions SET source_revision=revision WHERE id=generation AND tenant_id=tid;
    END IF;
    IF p ? 'decision_expires_at' AND (p->>'decision_expires_at')::timestamptz <= clock_timestamp() THEN
        RAISE EXCEPTION 'publisher placement decision expired' USING ERRCODE='22023';
    END IF;
    RETURN jsonb_build_object('outcome',1,'generation',generation,'source_revision',revision,
      'publisher_lease_epoch',current_row.publisher_lease_epoch,
      'runtime_layout_version',current_row.runtime_layout_version,'runtime_name',COALESCE(NULLIF(current_row.runtime_name,''),'live+'||stream),'resumed',current_row.projection_state='active','stop_claims',stop_claims);
END;
$$;

CREATE OR REPLACE FUNCTION foghorn.confirm_publisher_admission_v1(p jsonb)
RETURNS boolean LANGUAGE plpgsql VOLATILE SET search_path = pg_catalog, foghorn AS $$
DECLARE
    tid uuid := (p->>'tenant_id')::uuid;
    generation uuid := (p->>'generation')::uuid;
    stream text := p->>'internal_name';
    node text := p->>'node_id';
    execution text := p->>'trigger_uuid';
    revision bigint := (p->>'source_revision')::bigint;
    targets bytea := decode(p->>'push_targets','base64');
    decklog bytea := decode(p->>'decklog_trigger','base64');
    v_target_revision bigint := COALESCE((p->>'target_revision')::bigint,0);
BEGIN
    PERFORM pg_advisory_xact_lock(hashtext('push-admission:' || octet_length(node) || ':' || node || ':' || octet_length(execution) || ':' || execution)::bigint);
    PERFORM pg_advisory_xact_lock(hashtext(octet_length(tid::text) || ':' || tid::text || ':' || octet_length(stream) || ':' || stream)::bigint);
    IF EXISTS(SELECT 1 FROM foghorn.ingest_admission_abandonments a WHERE a.node_id=node AND a.start_trigger_uuid=execution) THEN RETURN false; END IF;
    UPDATE foghorn.ingest_sessions SET projection_state='active',projected_at=COALESCE(projected_at,NOW())
      WHERE id=generation AND tenant_id=tid AND stream_internal_name=stream AND node_id=node
        AND start_trigger_uuid=execution AND ended_at IS NULL AND ingest_disconnect_requested_at IS NULL AND source_revision=revision;
    IF NOT FOUND THEN RETURN false; END IF;
    IF p ? 'decision_expires_at' AND (p->>'decision_expires_at')::timestamptz <= clock_timestamp() THEN
        RAISE EXCEPTION 'publisher placement decision expired' USING ERRCODE='22023';
    END IF;
    IF COALESCE((p->>'resumed')::boolean,false) THEN RETURN true; END IF;
    INSERT INTO foghorn.ingest_admission_effects(tenant_id,stream_internal_name,node_id,source_generation,source_revision,
      prior_owner_node_id,prior_owner_source_generation,push_targets,target_revision,broadcast_live,decklog_trigger,peer_clusters,
      drain_done,activation_done,broadcast_done,decklog_done,state)
    VALUES(tid,stream,node,generation,revision,COALESCE(p->>'prior_node',''),NULLIF(p->>'prior_generation','')::uuid,targets,v_target_revision,
      (p->>'broadcast_live')::boolean,decklog,NULLIF(p->>'peer_clusters',''),
      COALESCE(p->>'prior_node','') IN ('',node) OR COALESCE(p->>'prior_generation','')='',
      COALESCE(octet_length(targets),0)=0,NOT (p->>'broadcast_live')::boolean,COALESCE(octet_length(decklog),0)=0,
      CASE WHEN COALESCE(octet_length(targets),0)=0 THEN 'pending' ELSE 'pending_v2' END)
    ON CONFLICT(source_generation) DO NOTHING;
    IF COALESCE(octet_length(targets),0)>0 AND v_target_revision>0 THEN
        INSERT INTO foghorn.admission_push_target_revisions(tenant_id,stream_internal_name,node_id,source_generation,target_revision,activation_attempt,push_targets)
        VALUES(tid,stream,node,generation,v_target_revision,(p->>'activation_attempt')::uuid,targets)
        ON CONFLICT ON CONSTRAINT uq_foghorn_admission_push_target_revision DO NOTHING;
    END IF;
    IF p ? 'decision_expires_at' AND (p->>'decision_expires_at')::timestamptz <= clock_timestamp() THEN
        RAISE EXCEPTION 'publisher placement decision expired' USING ERRCODE='22023';
    END IF;
    RETURN true;
END;
$$;


CREATE OR REPLACE FUNCTION foghorn.settle_publisher_admission_v1(p jsonb)
RETURNS boolean LANGUAGE plpgsql VOLATILE SET search_path = pg_catalog, foghorn AS $$
DECLARE
    tid uuid := (p->>'tenant_id')::uuid;
    generation uuid := (p->>'generation')::uuid;
    stream text := p->>'internal_name';
    node text := p->>'node_id';
    execution text := p->>'trigger_uuid';
    reason text := p->>'reason';
    current_row foghorn.ingest_sessions%ROWTYPE;
    revision bigint;
    active boolean;
    session_end bytea;
BEGIN
    IF tid IS NULL OR generation IS NULL OR node IS NULL OR execution IS NULL OR stream IS NULL
       OR reason NOT IN ('admission_abandoned','admission_lapsed') THEN
        RAISE EXCEPTION 'publisher settlement identity or reason missing' USING ERRCODE='22023';
    END IF;
    PERFORM pg_advisory_xact_lock(hashtext('push-admission:' || octet_length(node) || ':' || node || ':' || octet_length(execution) || ':' || execution)::bigint);
    PERFORM pg_advisory_xact_lock(hashtext(octet_length(tid::text) || ':' || tid::text || ':' || octet_length(stream) || ':' || stream)::bigint);
    SELECT * INTO current_row FROM foghorn.ingest_sessions s
      WHERE s.tenant_id=tid AND s.id=generation AND s.node_id=node
        AND s.start_trigger_uuid=execution AND s.stream_internal_name=stream AND s.ended_at IS NULL FOR UPDATE;
    IF NOT FOUND THEN RETURN false; END IF;
    IF reason='admission_lapsed' AND (current_row.projection_state<>'pending'
       OR current_row.started_at >= NOW() - ((p->>'admission_window_ms')::bigint * INTERVAL '1 millisecond')) THEN RETURN false; END IF;
    IF reason='admission_abandoned' AND NOT EXISTS(SELECT 1 FROM foghorn.ingest_admission_abandonments a WHERE a.node_id=node AND a.start_trigger_uuid=execution) THEN RETURN false; END IF;
    active := current_row.projection_state='active';
    -- A confirmed session wrote stream_start, so its offline effect also owes the end the caller
    -- built for it, at the end time the caller put in that end.
    session_end := CASE WHEN active THEN decode(p->>'session_end','base64') END;
    UPDATE foghorn.ingest_sessions SET ended_at=NOW(), ended_reason=reason,
      ended_at_unix_millis=COALESCE((p->>'ended_at_millis')::bigint,(EXTRACT(EPOCH FROM NOW())*1000)::bigint)
      WHERE tenant_id=tid AND id=generation;
    PERFORM foghorn.enqueue_publisher_event_v1(tid,current_row.stream_id,p->'idle_event');
    UPDATE foghorn.artifacts SET dvr_start_dispatch=jsonb_set(COALESCE(dvr_start_dispatch,'{}'::jsonb),'{state}','"stop_pending"'::jsonb), status='stopping', updated_at=NOW()
      WHERE tenant_id=tid AND ingest_generation=generation AND artifact_type='dvr' AND status IN ('requested','starting','recording');
    INSERT INTO foghorn.source_projection_revision_counter(tenant_id,stream_internal_name,value)
      VALUES(tid,stream,4503599627370497)
      ON CONFLICT(tenant_id,stream_internal_name) DO UPDATE SET value=foghorn.source_projection_revision_counter.value+1
      RETURNING value INTO revision;
    INSERT INTO foghorn.ingest_offline_effects(tenant_id,stream_internal_name,source_node_id,source_generation,source_revision,
      set_node_offline,set_node_offline_done,teardown_stream,teardown_done,broadcast_offline,broadcast_offline_done,decklog_trigger,decklog_done)
      VALUES(tid,stream,node,generation,revision,active,NOT active,active,NOT active,active,NOT active,
        NULLIF(session_end,''::bytea),COALESCE(octet_length(session_end),0)=0);
    RETURN true;
END;
$$;

-- Schema baseline identity marker. Records that this database was created from the
-- consolidated baseline at this floor, so the migration min-version guard treats
-- below-floor migrations as folded into the baseline (not missing). An existing
-- cluster upgraded in place has no marker and is checked for ledger completeness
-- instead. The floor value is kept in sync with provisioner.schemaMigrationBaselineFloor
-- by TestBaselineMarkerFloorMatchesConst. created_release is the release that
-- created the database, set from frameworks.baseline_release when cluster init or
-- provisioning applies the baseline to a schema without tables; no code older than that release wrote
-- its rows, so provisioning does not wait for that release's or earlier data
-- migrations on it. It is NULL otherwise. See docs/standards/schema-migrations.md.
CREATE TABLE IF NOT EXISTS public._schema_baseline (
    floor TEXT NOT NULL,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_release TEXT
);
ALTER TABLE public._schema_baseline ADD COLUMN IF NOT EXISTS created_release TEXT;
INSERT INTO public._schema_baseline (floor, created_release)
    SELECT 'v0.3.0', NULLIF(current_setting('frameworks.baseline_release', true), '')
    WHERE NOT EXISTS (SELECT 1 FROM public._schema_baseline);

ALTER TABLE foghorn.vod_metadata
    ADD COLUMN IF NOT EXISTS keep_original BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS original_s3_key TEXT,
    ADD COLUMN IF NOT EXISTS original_size_bytes BIGINT;
ALTER TABLE foghorn.vod_metadata DROP CONSTRAINT IF EXISTS chk_vod_original_retention;
ALTER TABLE foghorn.vod_metadata ADD CONSTRAINT chk_vod_original_retention CHECK (
    (original_s3_key IS NULL AND original_size_bytes IS NULL) OR
    (keep_original AND original_s3_key IS NOT NULL AND original_s3_key <> ''
     AND original_size_bytes IS NOT NULL AND original_size_bytes > 0)
) NOT VALID;

ALTER TABLE foghorn.vod_metadata VALIDATE CONSTRAINT chk_vod_original_retention;

-- A clean baseline has no pre-retention workers. Upgrades activate only in postdeploy.
CREATE TABLE IF NOT EXISTS foghorn.vod_original_retention_activation (
    singleton BOOLEAN PRIMARY KEY DEFAULT true CHECK (singleton),
    activated_at TIMESTAMPTZ
);
INSERT INTO foghorn.vod_original_retention_activation (singleton, activated_at)
VALUES (true, NOW())
ON CONFLICT (singleton) DO NOTHING;

-- Serves the media recovery sweep: its tenant cursor and each tenant's artifact page.
CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_media_recovery
    ON foghorn.artifacts (tenant_id ASC, artifact_hash ASC)
    WHERE federated_pointer = false
      AND status IN ('completed', 'completed_partial', 'ready', 'failed');

CREATE INDEX IF NOT EXISTS idx_foghorn_artifacts_billable_storage
    ON foghorn.artifacts (tenant_id ASC, artifact_type ASC, artifact_hash ASC)
    INCLUDE (size_bytes, sync_status)
    WHERE tenant_id IS NOT NULL AND federated_pointer = false
      AND status <> 'deleted'
      AND (artifact_type <> 'vod' OR status NOT IN ('failed', 'expired', 'aborted'))
      AND durable_backend_local = true;

-- Whether any media of an artifact is recorded: a stored object, a finished
-- upload, a copy on a node, or the segments a recording or a chapter is
-- made from. A failed artifact with media follows the customer's retention; one
-- without is cleaned up by its age.
CREATE OR REPLACE FUNCTION foghorn.artifact_has_media(p_artifact_hash text) RETURNS boolean AS $$
    SELECT EXISTS (
        SELECT 1 FROM foghorn.artifacts a
        LEFT JOIN foghorn.vod_metadata v ON v.artifact_hash = a.artifact_hash
        WHERE a.artifact_hash = p_artifact_hash AND (
            COALESCE(a.active_object_key, '') <> '' OR COALESCE(a.s3_url, '') <> ''
            OR a.sync_status = 'synced' OR v.original_s3_key IS NOT NULL OR v.vod_completion_descriptor IS NOT NULL
            OR EXISTS (SELECT 1 FROM foghorn.artifact_nodes n WHERE n.artifact_hash = a.artifact_hash AND n.is_orphaned = false)
            OR EXISTS (SELECT 1 FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash
                       AND s.status NOT IN ('reclaimed', 'deleted_local', 'lost_local'))
            OR EXISTS (SELECT 1 FROM foghorn.dvr_chapters c
                       JOIN foghorn.dvr_segments s ON s.artifact_hash = c.artifact_hash
                            AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
                       WHERE c.playback_artifact_hash = a.artifact_hash AND s.status NOT IN ('reclaimed', 'deleted_local', 'lost_local'))
        )
    );
$$ LANGUAGE sql STABLE;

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

-- updated_at of a deleted artifact is the time it was deleted: the purge and the
-- re-drive of node deletes count from it. A late report about its copies changes
-- the row and must not move that time.
CREATE OR REPLACE FUNCTION foghorn.keep_artifact_deletion_time() RETURNS trigger AS $$
BEGIN
    NEW.updated_at := OLD.updated_at;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS artifact_keep_deletion_time ON foghorn.artifacts;
CREATE TRIGGER artifact_keep_deletion_time
    BEFORE UPDATE ON foghorn.artifacts
    FOR EACH ROW
    WHEN (OLD.status = 'deleted' AND NEW.status = 'deleted' AND NEW.updated_at > OLD.updated_at)
    EXECUTE FUNCTION foghorn.keep_artifact_deletion_time();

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
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.dvr_segment_repair_edge_requests;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.dvr_segment_repair_edge_requests
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('started');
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
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.operator_dvr_segment_repairs;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.operator_dvr_segment_repairs
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('started');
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
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.replaced_copy_drops;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.replaced_copy_drops
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.replaced_version_fanouts;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.replaced_version_fanouts
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.replaced_version_peer_notices;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.replaced_version_peer_notices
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
