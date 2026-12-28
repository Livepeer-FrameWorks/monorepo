-- ============================================================================
-- COMMODORE SCHEMA - CONTROL PLANE & USER MANAGEMENT
-- ============================================================================
-- Manages users, streams, recordings, sessions, and API tokens
-- Core control plane for tenant business operations and content management
-- ============================================================================

CREATE SCHEMA IF NOT EXISTS commodore;

CREATE TABLE IF NOT EXISTS commodore.delegated_jwt_replays (
    jti TEXT PRIMARY KEY,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_commodore_delegated_jwt_replays_expires_at_range
    ON commodore.delegated_jwt_replays (expires_at ASC);

-- ============================================================================
-- EXTENSIONS
-- ============================================================================

CREATE EXTENSION IF NOT EXISTS "uuid-ossp";
CREATE EXTENSION IF NOT EXISTS "pgcrypto";
CREATE EXTENSION IF NOT EXISTS "citext";

-- ============================================================================
-- USER MANAGEMENT & AUTHENTICATION
-- ============================================================================

-- User accounts with authentication and profile information
-- Supports both email/password and wallet-based authentication
CREATE TABLE IF NOT EXISTS commodore.users (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    email CITEXT,                                 -- NULL for wallet-only accounts

    -- ===== AUTHENTICATION =====
    password_hash VARCHAR(255),                   -- NULL for wallet-only accounts
    verified BOOLEAN DEFAULT FALSE,
    verification_token VARCHAR(255),
    token_expires_at TIMESTAMP,
    reset_token VARCHAR(255),
    reset_token_expires TIMESTAMP,
    -- Access tokens issued at or before this instant (whole seconds) no longer
    -- hold realtime connections; set when every session of the user ends.
    sessions_revoked_at TIMESTAMPTZ,

    -- ===== PROFILE =====
    first_name VARCHAR(100),
    last_name VARCHAR(100),

    -- ===== AUTHORIZATION =====
    role VARCHAR(50) DEFAULT 'member',
    permissions TEXT[] DEFAULT ARRAY['streams:read'],
    platform_operator BOOLEAN NOT NULL DEFAULT FALSE, -- platform staff grant (RFC 9068 platform_operator role)

    -- ===== LEGAL =====
    -- Terms of Service / Acceptable Use Policy version accepted at email
    -- sign-up, and when. NULL for wallet sign-ups and for users who signed up
    -- before acceptance was recorded.
    terms_version TEXT,
    terms_accepted_at TIMESTAMPTZ,

    -- ===== STATUS & ACTIVITY =====
    is_active BOOLEAN DEFAULT TRUE,
    last_login_at TIMESTAMP,
    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_users_session_cap_cursor
    ON commodore.users (id ASC) INCLUDE (tenant_id);

CREATE TABLE IF NOT EXISTS commodore.auth_sessions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    user_id UUID NOT NULL,
    auth_method TEXT NOT NULL,
    client_id TEXT NOT NULL,
    device_label VARCHAR(200) NOT NULL DEFAULT '',
    client_version VARCHAR(100) NOT NULL DEFAULT '',
    created_ip VARCHAR(45) NOT NULL DEFAULT '',
    last_ip VARCHAR(45) NOT NULL DEFAULT '',
    user_agent VARCHAR(1024) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    idle_expires_at TIMESTAMPTZ NOT NULL,
    absolute_expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ,
    revoke_reason TEXT,
    device_key TEXT NOT NULL DEFAULT '',
    CONSTRAINT auth_sessions_owner_identity UNIQUE (tenant_id, user_id, id),
    CONSTRAINT auth_sessions_client_id_check CHECK (client_id IN ('web', 'cli', 'tray-mac', 'unknown')),
    CONSTRAINT auth_sessions_auth_method_check CHECK (auth_method IN ('password', 'wallet', 'pkce', 'device_code', 'unknown')),
    CONSTRAINT auth_sessions_expiry_check CHECK (idle_expires_at <= absolute_expires_at),
    CONSTRAINT auth_sessions_revoke_reason_check CHECK (revoke_reason IN ('user', 'logout', 'password_change', 'password_reset', 'reuse_detected', 'operator', 'expired')),
    CONSTRAINT auth_sessions_revocation_check CHECK ((revoked_at IS NULL) = (revoke_reason IS NULL))
);
CREATE INDEX IF NOT EXISTS idx_auth_sessions_owner_created
    ON commodore.auth_sessions (tenant_id, user_id, created_at DESC, id DESC);
-- Operator lookups of tenants that signed in from the same address.
CREATE INDEX IF NOT EXISTS idx_auth_sessions_created_ip
    ON commodore.auth_sessions (created_ip ASC, tenant_id ASC)
    WHERE created_ip <> '';
CREATE INDEX IF NOT EXISTS idx_auth_sessions_idle_expires_range
    ON commodore.auth_sessions (idle_expires_at ASC);
CREATE INDEX IF NOT EXISTS idx_auth_sessions_absolute_expires_range
    ON commodore.auth_sessions (absolute_expires_at ASC);
CREATE INDEX IF NOT EXISTS idx_auth_sessions_revoked_range
    ON commodore.auth_sessions (revoked_at ASC) WHERE revoked_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_auth_sessions_retention_idle
    ON commodore.auth_sessions (idle_expires_at ASC, id ASC);
CREATE INDEX IF NOT EXISTS idx_auth_sessions_retention_revoked
    ON commodore.auth_sessions (revoked_at ASC, id ASC) WHERE revoked_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_auth_sessions_owner_active
    ON commodore.auth_sessions (tenant_id, user_id, idle_expires_at ASC, id ASC) WHERE revoked_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_auth_sessions_owner_oldest
    ON commodore.auth_sessions (tenant_id, user_id, last_seen_at ASC, created_at ASC, id ASC) WHERE revoked_at IS NULL;

-- Device familiarity survives ended-session retention and display-label edits.
CREATE TABLE IF NOT EXISTS commodore.auth_session_devices (
    tenant_id UUID NOT NULL,
    user_id UUID NOT NULL,
    device_key TEXT NOT NULL,
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, user_id, device_key)
);
CREATE INDEX IF NOT EXISTS idx_auth_session_devices_retention
    ON commodore.auth_session_devices (last_seen_at ASC, tenant_id ASC, user_id ASC, device_key ASC);

-- Secure refresh tokens for session management
CREATE TABLE IF NOT EXISTS commodore.refresh_tokens (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    user_id UUID NOT NULL,
    session_id UUID,
    token_hash VARCHAR(64) NOT NULL, -- SHA256 hash of the actual token

    -- ===== LIFECYCLE =====
    expires_at TIMESTAMP NOT NULL,
    created_at TIMESTAMP DEFAULT NOW(),
    rotated_at TIMESTAMP,
    revoked BOOLEAN DEFAULT FALSE,
    replaced_by UUID, -- successor issued by rotation; reuse with an unused successor = lost response, not theft
    CONSTRAINT refresh_tokens_auth_session_owner_fk FOREIGN KEY (tenant_id, user_id, session_id)
        REFERENCES commodore.auth_sessions (tenant_id, user_id, id)
);

CREATE INDEX IF NOT EXISTS idx_refresh_tokens_predecessor ON commodore.refresh_tokens (tenant_id, user_id, replaced_by);
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_session_owner ON commodore.refresh_tokens (tenant_id, user_id, session_id);
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_expires_range ON commodore.refresh_tokens (expires_at ASC);
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_pending_session_range ON commodore.refresh_tokens (expires_at ASC, tenant_id ASC, id ASC)
    WHERE session_id IS NULL AND COALESCE(revoked, false) = false;
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_pending_session_owner_range ON commodore.refresh_tokens (tenant_id, expires_at ASC, id ASC)
    WHERE session_id IS NULL AND COALESCE(revoked, false) = false;
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_user_id ON commodore.refresh_tokens(user_id);
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_token_hash ON commodore.refresh_tokens(token_hash);
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_retention_session
    ON commodore.refresh_tokens (tenant_id, user_id, session_id, id ASC);
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_retention_unassigned
    ON commodore.refresh_tokens (expires_at ASC, id ASC) WHERE session_id IS NULL;
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_retention_assigned
    ON commodore.refresh_tokens (expires_at ASC, id ASC) WHERE session_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_live_legacy_owner
    ON commodore.refresh_tokens (tenant_id, user_id, expires_at ASC)
    WHERE session_id IS NULL AND COALESCE(revoked, false) = false;

-- API tokens for programmatic access
CREATE TABLE IF NOT EXISTS commodore.api_tokens (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    user_id UUID NOT NULL,
    token_value VARCHAR(100) UNIQUE NOT NULL,  -- SHA-256 hash of token ("fw_" + 64 hex chars input)
    token_name VARCHAR(255) NOT NULL,

    -- ===== AUTHORIZATION =====
    permissions TEXT[] DEFAULT ARRAY['streams:read'],

    -- ===== STATUS =====
    is_active BOOLEAN DEFAULT TRUE,
    last_used_at TIMESTAMP,
    expires_at TIMESTAMP,
    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_commodore_users_tenant_id ON commodore.users(tenant_id);
CREATE INDEX IF NOT EXISTS idx_commodore_refresh_tokens_tenant_id ON commodore.refresh_tokens(tenant_id);
CREATE INDEX IF NOT EXISTS idx_commodore_api_tokens_tenant_id ON commodore.api_tokens(tenant_id);
CREATE INDEX IF NOT EXISTS idx_commodore_users_reset_token ON commodore.users(reset_token) WHERE reset_token IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_commodore_users_email_ci
    ON commodore.users((lower(email::text)))
    WHERE email IS NOT NULL;

-- The mailbox an address delivers to, for duplicate signup detection: lowercase,
-- Gmail's ignored dots and googlemail.com alias, and the +tag of providers that
-- deliver every +tag to the base mailbox. NULL for a value without a domain.
CREATE OR REPLACE FUNCTION commodore.canonical_email(address TEXT) RETURNS TEXT
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE
        WHEN parts.domain = '' THEN NULL
        WHEN parts.domain IN ('gmail.com', 'googlemail.com')
            THEN replace(split_part(parts.local, '+', 1), '.', '') || '@gmail.com'
        WHEN parts.domain IN ('outlook.com', 'hotmail.com', 'live.com', 'msn.com', 'icloud.com', 'me.com', 'mac.com',
                              'fastmail.com', 'fastmail.fm', 'proton.me', 'protonmail.com', 'protonmail.ch', 'pm.me')
            THEN split_part(parts.local, '+', 1) || '@' || parts.domain
        ELSE parts.local || '@' || parts.domain
    END
    FROM (SELECT lower(split_part(btrim(address), '@', 1)) AS local,
                 lower(split_part(btrim(address), '@', 2)) AS domain) AS parts
$$;
CREATE INDEX IF NOT EXISTS idx_commodore_users_canonical_email
    ON commodore.users((commodore.canonical_email(email::text)))
    WHERE email IS NOT NULL;
-- The mail domain with its characters reversed, so a domain and its subdomains
-- are one index range.
CREATE INDEX IF NOT EXISTS idx_commodore_users_email_domain
    ON commodore.users((reverse(lower(split_part(email::text, '@', 2))) COLLATE "C") ASC, tenant_id ASC)
    WHERE email IS NOT NULL;

-- ============================================================================
-- BROWSER-HANDOFF + DEVICE LOGIN (Tray / CLI)
-- ============================================================================
-- Replaces native email/password forms in non-browser clients (the macOS tray
-- and the CLI) so Cloudflare Turnstile keeps protecting the password surface.
-- Tray uses OAuth 2.0 Authorization Code with PKCE over a loopback redirect
-- (RFC 8252 + RFC 7636). CLI uses the Device Authorization Grant (RFC 8628).
-- Existing commodore.api_tokens remain the automation escape hatch.

-- PKCE authorization codes. Single-use; hashed at rest. consumed_at is set
-- in the same transaction that issues the JWT.
CREATE TABLE IF NOT EXISTS commodore.auth_authorization_codes (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id             UUID NOT NULL,
    user_id               UUID NOT NULL,
    client_id             VARCHAR(64) NOT NULL,
    device_label          VARCHAR(200) NOT NULL DEFAULT '',
    client_version        VARCHAR(100) NOT NULL DEFAULT '',
    request_ip            VARCHAR(45) NOT NULL DEFAULT '',
    user_agent            VARCHAR(1024) NOT NULL DEFAULT '',
    code_hash             VARCHAR(64) NOT NULL,  -- SHA-256 hex of raw code
    code_challenge        VARCHAR(128) NOT NULL,
    code_challenge_method VARCHAR(16) NOT NULL,
    redirect_uri          TEXT NOT NULL,
    scope                 VARCHAR(64) NOT NULL DEFAULT 'account',
    state                 TEXT,
    expires_at            TIMESTAMP NOT NULL,
    consumed_at           TIMESTAMP,
    created_at            TIMESTAMP NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_commodore_auth_authz_codes_hash
    ON commodore.auth_authorization_codes(code_hash);
CREATE INDEX IF NOT EXISTS idx_commodore_auth_authz_codes_tenant
    ON commodore.auth_authorization_codes(tenant_id);
CREATE INDEX IF NOT EXISTS idx_commodore_auth_authz_codes_expires_range
    ON commodore.auth_authorization_codes(expires_at ASC)
    WHERE consumed_at IS NULL;

-- Device Authorization Grant state. user_id/tenant_id stay NULL until the
-- user confirms the user_code in a browser.
CREATE TABLE IF NOT EXISTS commodore.auth_device_codes (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id             UUID,
    user_id               UUID,
    client_id             VARCHAR(64) NOT NULL,
    device_label          VARCHAR(200) NOT NULL DEFAULT '',
    client_version        VARCHAR(100) NOT NULL DEFAULT '',
    request_ip            VARCHAR(45) NOT NULL DEFAULT '',
    user_agent            VARCHAR(1024) NOT NULL DEFAULT '',
    device_code_hash      VARCHAR(64) NOT NULL,  -- SHA-256 hex of raw device_code
    user_code             VARCHAR(32) NOT NULL,
    scope                 VARCHAR(64) NOT NULL DEFAULT 'account',
    status                VARCHAR(16) NOT NULL DEFAULT 'pending'
                          CHECK (status IN ('pending', 'approved', 'denied', 'expired')),
    poll_interval_seconds INTEGER NOT NULL DEFAULT 5,
    last_polled_at        TIMESTAMP,
    expires_at            TIMESTAMP NOT NULL,
    approved_at           TIMESTAMP,
    created_at            TIMESTAMP NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_commodore_auth_device_codes_device_hash
    ON commodore.auth_device_codes(device_code_hash);
CREATE UNIQUE INDEX IF NOT EXISTS idx_commodore_auth_device_codes_user_code
    ON commodore.auth_device_codes(user_code);
CREATE INDEX IF NOT EXISTS idx_commodore_auth_device_codes_user
    ON commodore.auth_device_codes(user_id)
    WHERE user_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_commodore_auth_device_codes_expires_range
    ON commodore.auth_device_codes(expires_at ASC)
    WHERE status = 'pending';

CREATE INDEX IF NOT EXISTS idx_commodore_auth_authz_codes_cleanup_range
    ON commodore.auth_authorization_codes (expires_at ASC);
CREATE INDEX IF NOT EXISTS idx_commodore_auth_authz_codes_consumed_range
    ON commodore.auth_authorization_codes (consumed_at ASC) WHERE consumed_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_commodore_auth_device_codes_cleanup_range
    ON commodore.auth_device_codes (expires_at ASC);

-- ============================================================================
-- WALLET-BASED IDENTITY (Agent Access / x402)
-- ============================================================================
-- Enables wallet-based authentication as alternative to email/password.
-- Supports multiple blockchain types (Ethereum, Solana, Bitcoin, etc.)
-- See: docs/rfcs/agent-access.md
-- ============================================================================

-- Wallet identities linked to users (chain-agnostic design)
CREATE TABLE IF NOT EXISTS commodore.wallet_auth_challenges (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    wallet_address VARCHAR(128) NOT NULL,
    chain_id BIGINT NOT NULL,
    message_hash BYTEA NOT NULL UNIQUE,
    expires_at TIMESTAMP NOT NULL,
    consumed_at TIMESTAMP,
    created_at TIMESTAMP NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_commodore_wallet_auth_challenges_lookup
    ON commodore.wallet_auth_challenges(wallet_address, message_hash)
    WHERE consumed_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_commodore_wallet_auth_challenges_expiry_range
    ON commodore.wallet_auth_challenges(expires_at ASC)
    WHERE consumed_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_commodore_wallet_auth_challenges_consumed_range
    ON commodore.wallet_auth_challenges (consumed_at ASC) WHERE consumed_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS commodore.wallet_identities (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    wallet_address VARCHAR(128) NOT NULL,        -- Chain-specific format (e.g., 0x... for Ethereum)
    chain_type VARCHAR(20) NOT NULL,             -- 'ethereum', 'solana', 'bitcoin', etc.

    -- ===== OWNERSHIP =====
    tenant_id UUID NOT NULL,
    user_id UUID NOT NULL REFERENCES commodore.users(id) ON DELETE CASCADE,

    -- ===== LIFECYCLE =====
    created_at TIMESTAMP DEFAULT NOW(),
    last_auth_at TIMESTAMP,

    -- Composite unique: same address can exist on different chains
    UNIQUE(chain_type, wallet_address)
);

CREATE INDEX IF NOT EXISTS idx_commodore_wallet_chain_address
    ON commodore.wallet_identities(chain_type, wallet_address);
CREATE INDEX IF NOT EXISTS idx_commodore_wallet_tenant
    ON commodore.wallet_identities(tenant_id);
CREATE INDEX IF NOT EXISTS idx_commodore_wallet_user
    ON commodore.wallet_identities(user_id);

-- ============================================================================
-- STREAM MANAGEMENT
-- ============================================================================

-- Live streams with metadata, settings, and current status
CREATE TABLE IF NOT EXISTS commodore.streams (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    user_id UUID NOT NULL,
    
    -- ===== STREAM IDENTIFIERS =====
    stream_key CITEXT NOT NULL,                 -- For RTMP ingest
    playback_id CITEXT NOT NULL,                -- For HLS/DASH playback
    internal_name VARCHAR(255) UNIQUE NOT NULL, -- MistServer internal reference
    
    -- ===== CONTENT METADATA =====
    title VARCHAR(255) NOT NULL,
    description TEXT,
    
    -- ===== DVR RECORDING =====
    is_recording_enabled BOOLEAN DEFAULT FALSE,
    live_video_abr VARCHAR(16) NOT NULL DEFAULT 'INHERIT'
        CONSTRAINT chk_streams_live_video_abr CHECK (live_video_abr IN ('INHERIT', 'OFF')),

    -- ===== SKIPPER MONITORING =====
    -- Per-stream override for Skipper AI health monitoring. Tri-state:
    --   NULL  = INHERIT (follow the tenant's tier entitlement) -- default
    --   TRUE  = ON  (monitor regardless of billing tier)
    --   FALSE = OFF (never monitor, even if the tenant is entitled)
    monitoring_enabled BOOLEAN,

    -- ===== DVR CHAPTER POLICY =====
    -- Snapshotted onto foghorn.artifacts at StartDVR. NULL = NONE: live
    -- rewind only, nothing is kept after the broadcast. The interval is set
    -- only for fixed_interval. Changes take effect on the next recording.
    -- A fixed interval lies within pkg/dvrpolicy's chapter bounds: at least
    -- 24 s, the longest segment a recording is cut into, and at most 259200 s,
    -- the platform's 72 h DVR horizon.
    dvr_chapter_mode             VARCHAR(32) DEFAULT 'window_sized_chapters'
        CONSTRAINT chk_streams_chapter_mode CHECK (
            dvr_chapter_mode IS NULL
            OR dvr_chapter_mode IN ('window_sized_chapters', 'fixed_interval')
        ),
    dvr_chapter_interval_seconds INTEGER
        CONSTRAINT chk_streams_chapter_interval CHECK (
            dvr_chapter_mode IS DISTINCT FROM 'fixed_interval'
            OR (dvr_chapter_interval_seconds IS NOT NULL
                AND dvr_chapter_interval_seconds >= 24
                AND dvr_chapter_interval_seconds <= 259200)
        ),

    -- ===== INGEST MODE =====
    -- 'push':        encoder pushes via RTMP/WHIP/SRT (default).
    -- 'pull':        MistServer pulls from a configured upstream URI; see commodore.stream_pull_sources.
    -- 'mist_native': MistServer generates the source via a literal config
    --                (ts-exec:..., file://..., playlist:...); see commodore.stream_mist_sources.
    --                Concrete config, no wildcard prefix in Mist stream name.
    ingest_mode TEXT NOT NULL DEFAULT 'push'
        CONSTRAINT streams_ingest_mode_chk CHECK (ingest_mode IN ('push', 'pull', 'mist_native')),

    -- ===== ALWAYS-ON =====
    -- When true, Foghorn keeps the stream's input running on the elected
    -- edge regardless of viewer demand.
    always_on BOOLEAN NOT NULL DEFAULT FALSE,

    -- ===== PER-STREAM RETENTION OVERRIDES =====
    -- NULL = inherit tenant default; 0 = no auto-expire (infinite).
    -- VOD uploads aren't stream-bound, so no override here for VOD.
    dvr_retention_days_override  INTEGER,
    clip_retention_days_override INTEGER,

    -- ===== CLUSTER TRACKING =====
    -- Cluster currently sinking the stream's ingest, recorded by Foghorn:
    --   * push streams      → claimed by ValidateStreamKey on PUSH_REWRITE,
    --                          then re-asserted by SyncActiveIngestPlacement
    --                          from Foghorn's live source-presence state:
    --                          renewed on a cadence inside the lease window,
    --                          released when that publisher's close flips the
    --                          source inactive
    --   * mist_native       → set by RecordStreamActiveCluster after the
    --                          managed-stream Apply is verified by the
    --                          sidecar's Heartbeat-borne applied set
    --                          (cleared by ClearStreamActiveCluster on
    --                          verified retract)
    -- Every writer shares the 30 s contended-update guard, so a stale claim
    -- cannot overwrite a fresh one from a different cluster; release is
    -- additionally fenced on the caller still holding the claim, so a late
    -- close cannot unpin a publisher that has moved on.
    -- A lapsed timestamp means renewal stopped: either the publisher left or
    -- the cluster serving it can no longer reach Commodore. It is a lease,
    -- not a liveness record, and routing treats it as one.
    -- Consumed by Commodore to route stream-scoped commands (CreateClip,
    -- etc.) and by ResolvePlaybackID/ResolveInternalName to override the
    -- tenant default origin when set.
    active_ingest_cluster_id VARCHAR(100),
    active_ingest_cluster_updated_at TIMESTAMP,
    -- Owner of the current claim: the Mist trigger UUID of the publisher connection that took it
    -- (unique per connection for its lifetime, and the identity foghorn.ingest_sessions keys a
    -- session by). Stamped by every writer that acquires or refreshes the claim. Release matches on
    -- it, so an attempt that took no claim — or a different node in the same cluster — cannot clear
    -- a live publisher's placement. NULL when nothing holds the claim.
    active_ingest_claim_id VARCHAR(64),
    -- The cluster this stream last ingested on. Set from active_ingest_cluster_id by
    -- trg_streams_last_ingest_cluster whenever that column is written non-empty, and never
    -- cleared, so it outlives the claim. The signed stream origin and outage ingest owner are
    -- COALESCE(active, last ingest, tenant preferred cluster): a publisher that stops and
    -- reconnects to the same cluster leaves the signed authority unchanged.
    last_ingest_cluster_id VARCHAR(100),
    -- Durable, append-only set of every media cluster that has served this stream's live thumbnails. SOLE writer:
    -- RegisterStreamThumbnailServingCell (the service-fenced register-before-mint call), so a cell is here iff it
    -- registered before minting any object. active_ingest_cluster_id is NOT a writer (it names only the current ingest
    -- cell and is cleared when ingest stops). Never cleared, so the stream-cleanup outbox dispatches the thumbnail-
    -- cleanup obligation to EVERY owning cell (per-cell Foghorn databases) and finalizes only after all acknowledge.
    thumbnail_serving_cluster_ids TEXT[] NOT NULL DEFAULT '{}',

    -- Two-phase deletion: set when DeleteStream soft-deletes the stream (phase 1). The stream is excluded from all
    -- user-facing + serving/resolve reads while non-NULL, and HARD-deleted (finalized) only after Foghorn acks the
    -- thumbnail-cleanup obligation — so a caller is never told "deleted" before the serving authority holds the
    -- tombstone. A NULL value is a live stream. See DeleteStream + the stream-cleanup outbox worker.
    deleted_at TIMESTAMPTZ,

    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_commodore_streams_deleting_range ON commodore.streams(deleted_at ASC) WHERE deleted_at IS NOT NULL;

-- ============================================================================
-- STREAM INDEXES
-- ============================================================================

CREATE INDEX IF NOT EXISTS idx_commodore_streams_tenant_id ON commodore.streams(tenant_id);
CREATE INDEX IF NOT EXISTS idx_commodore_streams_internal_name ON commodore.streams(internal_name);
CREATE INDEX IF NOT EXISTS idx_commodore_streams_tenant_user_created_internal
    ON commodore.streams(tenant_id, user_id, created_at, internal_name);
CREATE UNIQUE INDEX IF NOT EXISTS idx_commodore_streams_stream_key_ci
    ON commodore.streams((lower(stream_key::text)));
CREATE UNIQUE INDEX IF NOT EXISTS idx_commodore_streams_playback_id_ci
    ON commodore.streams((lower(playback_id::text)));
CREATE INDEX IF NOT EXISTS idx_commodore_streams_ingest_mode
    ON commodore.streams(ingest_mode) WHERE ingest_mode <> 'push';
CREATE INDEX IF NOT EXISTS idx_commodore_streams_always_on
    ON commodore.streams(ingest_mode) WHERE always_on = TRUE;

-- ============================================================================
-- PULL STREAMS — upstream source config for ingest_mode='pull' streams
-- ============================================================================
-- One row per pull stream. Foghorn's STREAM_SOURCE handler and /source resolver
-- look this up via Commodore's ResolvePullSourceByInternalName RPC. source_uri_enc
-- is application-encrypted (same convention as push_targets.target_uri /
-- playback_webhook_secret_enc) because pull URIs may carry credentials in-URI
-- (e.g. rtsp://user:pass@host).
-- ============================================================================

CREATE TABLE IF NOT EXISTS commodore.stream_pull_sources (
    stream_id UUID PRIMARY KEY REFERENCES commodore.streams(id) ON DELETE CASCADE,

    source_uri_enc TEXT NOT NULL,                -- encrypted upstream URI
    enabled BOOLEAN NOT NULL DEFAULT TRUE,

    -- Per-source placement pin. Empty = "any media (edge) cluster" for public
    -- sources; required (non-empty) for private/multicast sources. Distinct
    -- from quartermaster.infrastructure_clusters.allow_private_pull_sources,
    -- which is the cluster-side capability flag. Placement is enforced at
    -- render, bootstrap apply, CreateStream/UpdateStream, viewer routing,
    -- /source, and the STREAM_SOURCE trigger via pkg/pullsource.FilterPlacementClusters.
    allowed_cluster_ids TEXT[] NOT NULL DEFAULT '{}',

    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW()
);

-- ============================================================================
-- MIST-NATIVE STREAMS — concrete source config for ingest_mode='mist_native'
-- ============================================================================
-- One row per Mist-native stream. Foghorn reads these on its managed-stream
-- reconciler tick, runs deterministic-hash placement against
-- allowed_cluster_ids, and sends an ApplyManagedStream command on the
-- control channel to the elected node. Sidecar issues mist.AddStreams with
-- the literal source; MistServer's controller spawns the input immediately
-- when always_on is true.
--
-- source_kind discriminates safe input forms. Bootstrap render restricts
-- mist_native streams of every source_kind to the operator/system tenant.
-- ============================================================================

CREATE TABLE IF NOT EXISTS commodore.stream_mist_sources (
    stream_id UUID PRIMARY KEY REFERENCES commodore.streams(id) ON DELETE CASCADE,

    source_spec TEXT NOT NULL,                    -- literal Mist source string
    source_kind TEXT NOT NULL
        CONSTRAINT stream_mist_sources_kind_chk CHECK (source_kind IN ('file', 'playlist', 'exec')),

    placement_count INTEGER NOT NULL DEFAULT 1
        CONSTRAINT stream_mist_sources_placement_chk CHECK (placement_count >= 1),
    -- allowed_cluster_ids currently names exactly one source cluster.
    -- Foghorn elects an edge inside that cluster and records it in
    -- commodore.streams.active_ingest_cluster_id; federation routes viewers
    -- cross-cluster from that elected source. The array shape is retained for
    -- pull-stream symmetry, but the table contract matches the current runtime.
    allowed_cluster_ids TEXT[] NOT NULL
        CONSTRAINT stream_mist_sources_allowed_clusters_chk
            CHECK (cardinality(allowed_cluster_ids) = 1),

    -- Informational: bootstrap declares expected on-disk asset paths; Ansible
    -- places the actual files. Reconcilers do not validate file presence;
    -- per-feedback Ansible owns proof.
    local_asset_paths JSONB NOT NULL DEFAULT '[]'::JSONB,

    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW()
);

-- ============================================================================
-- MULTISTREAM PUSH TARGETS
-- ============================================================================
-- External RTMP/SRT destinations for simultaneous restreaming.
-- When a stream goes live, Foghorn activates enabled push targets on the
-- origin node via Helmsman → MistServer push API.
-- target_uri stores an application-encrypted payload because it contains
-- third-party platform stream keys.
-- ============================================================================

-- Push targets for multistreaming to external platforms
CREATE TABLE IF NOT EXISTS commodore.push_targets (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    stream_id UUID NOT NULL REFERENCES commodore.streams(id) ON DELETE CASCADE,

    -- ===== TARGET CONFIG =====
    platform VARCHAR(50),                         -- 'twitch', 'youtube', 'facebook', 'kick', 'x', 'custom'
    name VARCHAR(255) NOT NULL,                   -- User-friendly label ("My Twitch")
    target_uri TEXT NOT NULL,                     -- versioned encrypted rtmp://live.twitch.tv/app/{stream_key}
    is_enabled BOOLEAN DEFAULT TRUE,
    video_choice VARCHAR(24) NOT NULL DEFAULT 'AUTO'
        CONSTRAINT chk_push_targets_video_choice CHECK (video_choice IN ('AUTO', 'SOURCE_VIDEO', 'PROCESSED_VIDEO')),

    -- ===== RUNTIME STATE =====
    -- Updated by Foghorn when PUSH_OUT_START / PUSH_END triggers fire
    status VARCHAR(50) DEFAULT 'idle',            -- pending | pushing | retrying | stopping | idle | failed
    reason_code VARCHAR(50) NOT NULL DEFAULT 'unspecified',
    last_error TEXT,
    last_pushed_at TIMESTAMP,

    -- ===== LIFECYCLE =====
    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_commodore_push_targets_tenant ON commodore.push_targets(tenant_id);
CREATE INDEX IF NOT EXISTS idx_commodore_push_targets_stream ON commodore.push_targets(tenant_id, stream_id);
-- FK cascades look up stream_id without the tenant-leading application predicate.
CREATE INDEX IF NOT EXISTS idx_commodore_push_targets_stream_fk ON commodore.push_targets(stream_id);

ALTER TABLE commodore.push_targets
    DROP CONSTRAINT IF EXISTS ck_commodore_push_targets_platform;
ALTER TABLE commodore.push_targets
    ADD CONSTRAINT ck_commodore_push_targets_platform
    CHECK (platform IN ('twitch', 'youtube', 'facebook', 'kick', 'x', 'custom'));
ALTER TABLE commodore.push_targets
    DROP CONSTRAINT IF EXISTS ck_commodore_push_targets_status;
ALTER TABLE commodore.push_targets
    ADD CONSTRAINT ck_commodore_push_targets_status
    CHECK (status IN ('pending', 'pushing', 'retrying', 'stopping', 'idle', 'failed'));
ALTER TABLE commodore.push_targets
    DROP CONSTRAINT IF EXISTS ck_commodore_push_targets_reason_code;
ALTER TABLE commodore.push_targets
    ADD CONSTRAINT ck_commodore_push_targets_reason_code
    CHECK (reason_code IN (
        'unspecified', 'connected', 'completed', 'destination_rejected',
        'network_error', 'process_error', 'capacity_exhausted',
        'configuration_error', 'edge_upgrade_required', 'media_selection_failed',
        'blocked_destination', 'stopped'
    ));

-- Rows whose ciphertext cannot be decrypted are isolated by exact ciphertext
-- fingerprint so one corrupt secret cannot block migration of healthy rows.
-- No ciphertext, plaintext, or customer-provided error text is stored here.
CREATE TABLE IF NOT EXISTS commodore.field_encryption_quarantine (
    table_name TEXT NOT NULL,
    column_name TEXT NOT NULL,
    row_id TEXT NOT NULL,
    ciphertext_fingerprint TEXT NOT NULL,
    purpose TEXT NOT NULL,
    error_code TEXT NOT NULL DEFAULT 'decrypt_failed',
    attempts BIGINT NOT NULL DEFAULT 1,
    first_observed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_observed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (table_name, column_name, row_id, ciphertext_fingerprint)
);

-- ============================================================================
-- UTILITY FUNCTIONS
-- ============================================================================

-- Generate random alphanumeric strings for keys and tokens (uses pgcrypto for CSPRNG)
CREATE OR REPLACE FUNCTION commodore.generate_random_string(length INTEGER) RETURNS TEXT AS $$
DECLARE
    chars TEXT := 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789';
    chars_len INTEGER := 62;
    rand_bytes BYTEA;
    result TEXT := '';
    i INTEGER := 0;
BEGIN
    rand_bytes := gen_random_bytes(length);
    FOR i IN 0..length-1 LOOP
        result := result || substr(chars, (get_byte(rand_bytes, i) % chars_len) + 1, 1);
    END LOOP;
    RETURN result;
END;
$$ LANGUAGE plpgsql;

-- Create a new stream with generated keys and identifiers
CREATE OR REPLACE FUNCTION commodore.create_user_stream(p_tenant_id UUID, p_user_id UUID, p_title VARCHAR DEFAULT 'My Stream')
RETURNS TABLE(stream_id UUID, stream_key VARCHAR, playback_id VARCHAR, internal_name VARCHAR) AS $$
DECLARE
    new_stream_id UUID;
    new_stream_key VARCHAR(32);
    new_playback_id VARCHAR(16);
    new_internal_name VARCHAR(64);
BEGIN
    -- Generate unique identifiers
    new_stream_id := gen_random_uuid();
    new_stream_key := 'sk_' || commodore.generate_random_string(28);
    new_playback_id := commodore.generate_random_string(16);
    new_internal_name := commodore.generate_random_string(32);  -- Independent random string (not derivable from stream_id)

    -- Create stream record
    INSERT INTO commodore.streams (id, tenant_id, user_id, stream_key, playback_id, internal_name, title)
    VALUES (new_stream_id, p_tenant_id, p_user_id, new_stream_key, new_playback_id, new_internal_name, p_title);

    RETURN QUERY SELECT new_stream_id, new_stream_key, new_playback_id, new_internal_name;
END;
$$ LANGUAGE plpgsql;

-- ============================================================================
-- CLIP & DVR REGISTRY (BUSINESS METADATA)
-- ============================================================================
-- Business registry for clips and DVR recordings.
-- Lifecycle/storage state is managed by Foghorn (foghorn.artifacts).
-- See: docs/architecture/clips-dvr.md
-- ============================================================================

-- Clip business registry (metadata only, lifecycle in Foghorn)
CREATE TABLE IF NOT EXISTS commodore.clips (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    user_id UUID NOT NULL,
    stream_id UUID NOT NULL,
    clip_hash VARCHAR(32) UNIQUE NOT NULL,  -- Generated by Commodore
    internal_name VARCHAR(64) UNIQUE NOT NULL, -- MistServer routing name (vod+<internal_name>)
    playback_id CITEXT NOT NULL,            -- Public view key (artifact playback ID)

    -- ===== METADATA =====
    title VARCHAR(255),
    description TEXT,

    -- ===== CLIP DEFINITION =====
    start_time BIGINT NOT NULL,             -- Unix timestamp (ms)
    duration BIGINT NOT NULL,               -- Duration (ms)
    clip_mode VARCHAR(20) DEFAULT 'absolute', -- absolute, relative, duration, clip_now
    requested_params JSONB,                 -- Original request for audit

    -- ===== CLUSTER ORIGIN / STORAGE =====
    origin_cluster_id VARCHAR(100),
    storage_cluster_id VARCHAR(100),

    -- ===== SIZE PROJECTION =====
    size_bytes BIGINT,

    -- Finalized A/V track summary (array of {type,codec,width,height,fps,resolution,
    -- bitrateKbps,channels,sampleRate,sourceTrack}), captured from the completion-validated
    -- ProcessingJobResult and projected onto the catalog by the artifact reconciler.
    tracks JSONB,

    -- ===== THUMBNAIL PROJECTION =====
    has_thumbnails BOOLEAN NOT NULL DEFAULT FALSE,
    -- Authoritative thumbnail serving cluster (projected from foghorn.artifacts): the OFFICIAL durable cluster the
    -- thumbnail was written to, NOT necessarily storage_cluster_id (bytes) or origin (provenance). URL builders prefer
    -- COALESCE(thumbnail_serving_cluster_id, storage_cluster_id, origin_cluster_id). NULL = legacy → fall back.
    thumbnail_serving_cluster_id VARCHAR(100),

    -- ===== S3 LIFECYCLE (projected from foghorn.artifacts; durable, reconciler-repaired) =====
    sync_status VARCHAR(20),
    is_synced BOOLEAN,
    is_finalized BOOLEAN,
    storage_location VARCHAR(20),
    -- Monotonic source revision of the last applied catalog snapshot. Foghorn advances this
    -- per artifact from the row's prior revision whenever catalog-relevant state changes — it
    -- is NOT a timestamp or a globally ordered sequence. The projection RPC applies only if
    -- the incoming revision is newer for this artifact, so a stale reconciler snapshot or a
    -- non-authoritative cluster can't regress newer state.
    catalog_revision BIGINT,
    -- Authoritative artifact lifecycle status, projected from foghorn.artifacts.status
    -- (processing/ready/completed/completed_partial/failed/aborted). The library display status
    -- derives from this (playable terminal states → "ready", failed/aborted → "failed"),
    -- SEPARATELY from durable S3 sync (is_synced). Playback readiness happens before S3 upload,
    -- and DVR terminal states are completed/completed_partial (not "ready"), so a boolean was
    -- insufficient.
    lifecycle_status VARCHAR(20),
    -- Processing failure detail, projected from foghorn.artifacts.error_message (whole-state).
    error_message TEXT,

    -- ===== LIFECYCLE =====
    retention_until TIMESTAMP,
    -- Per-asset retention overrides resolved at UpdateAssetRetention before
    -- the value is propagated into foghorn.artifacts.retention_until.
    retention_override_days INTEGER,
    retention_override_until TIMESTAMP,
    retention_source VARCHAR(32),       -- 'tenant_default' | 'per_asset_override' | NULL
    -- The retention the customer chose, as resolved when the asset was created:
    -- days after the recording ended (dvr) or the asset was created, 0 = keep
    -- forever, NULL = not recorded. retention_unresolved marks an asset created
    -- while the choice or the plan cap could not be read. The retention sweep
    -- settles an asset whose retention_settled_at is NULL with its media cell.
    retention_choice_days INTEGER,
    retention_unresolved BOOLEAN NOT NULL DEFAULT FALSE,
    retention_settled_at TIMESTAMPTZ,
    -- A row brought back after retention deleted it: the ID of the deleted row it
    -- takes the place of, and when. The media authority names both identities.
    supersedes_id UUID,
    restored_at TIMESTAMPTZ,
    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_commodore_clips_tenant ON commodore.clips(tenant_id);
CREATE INDEX IF NOT EXISTS idx_commodore_clips_retention_override
    ON commodore.clips(tenant_id, retention_override_until)
    WHERE retention_override_until IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_commodore_clips_stream ON commodore.clips(stream_id);
CREATE INDEX IF NOT EXISTS idx_commodore_clips_user ON commodore.clips(user_id);
CREATE INDEX IF NOT EXISTS idx_commodore_clips_hash ON commodore.clips(clip_hash);
CREATE INDEX IF NOT EXISTS idx_commodore_clips_internal ON commodore.clips(internal_name);
-- YugabyteDB cannot index CITEXT directly. Match playback lookup queries to this expression so the
-- portable functional index provides both case-insensitive uniqueness and indexed resolution.
CREATE UNIQUE INDEX IF NOT EXISTS idx_commodore_clips_playback_ci
    ON commodore.clips((lower(playback_id::text)));
CREATE INDEX IF NOT EXISTS idx_commodore_clips_created_range ON commodore.clips(created_at ASC);

-- DVR recording business registry (metadata only, lifecycle in Foghorn)
CREATE TABLE IF NOT EXISTS commodore.dvr_recordings (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    user_id UUID NOT NULL,
    stream_id UUID,
    dvr_hash VARCHAR(32) UNIQUE NOT NULL,   -- Generated by Commodore
    internal_name VARCHAR(64) UNIQUE NOT NULL, -- MistServer routing name (vod+<internal_name>)
    playback_id CITEXT NOT NULL,            -- Public view key (artifact playback ID)

    -- ===== METADATA =====
    stream_internal_name VARCHAR(255) NOT NULL, -- Source stream's MistServer routing name

    -- ===== CLUSTER ORIGIN / STORAGE =====
    origin_cluster_id VARCHAR(100),
    storage_cluster_id VARCHAR(100),

    -- ===== SIZE PROJECTION =====
    size_bytes BIGINT,
    started_at TIMESTAMPTZ,
    ended_at TIMESTAMPTZ,

    -- Measured media duration (ms), projected by Foghorn at FinalizeDVR from the
    -- recording's media length. NULL until the recording finalizes.
    duration BIGINT,

    -- A/V track summary (array of {type,codec,width,height,fps,resolution,bitrateKbps,
    -- channels,sampleRate,sourceTrack}). The parent DVR is a segment LEDGER, never muxed into one file
    -- and never processed, so it receives no ProcessingJobResult: this stays NULL. The
    -- finalized per-file track summary lives on the chapter vod_assets rows (each chapter IS
    -- processed).
    tracks JSONB,

    -- ===== THUMBNAIL PROJECTION =====
    has_thumbnails BOOLEAN NOT NULL DEFAULT FALSE,
    -- Authoritative thumbnail serving cluster (projected from foghorn.artifacts): the OFFICIAL durable cluster the
    -- thumbnail was written to, NOT necessarily storage_cluster_id (bytes) or origin (provenance). URL builders prefer
    -- COALESCE(thumbnail_serving_cluster_id, storage_cluster_id, origin_cluster_id). NULL = legacy → fall back.
    thumbnail_serving_cluster_id VARCHAR(100),

    -- ===== S3 LIFECYCLE (projected from foghorn.artifacts; durable, reconciler-repaired) =====
    sync_status VARCHAR(20),
    is_synced BOOLEAN,
    is_finalized BOOLEAN,
    storage_location VARCHAR(20),
    -- Monotonic source revision of the last applied catalog snapshot. Foghorn advances this
    -- per artifact from the row's prior revision whenever catalog-relevant state changes — it
    -- is NOT a timestamp or a globally ordered sequence. The projection RPC applies only if
    -- the incoming revision is newer for this artifact, so a stale reconciler snapshot or a
    -- non-authoritative cluster can't regress newer state.
    catalog_revision BIGINT,
    -- Authoritative artifact lifecycle status, projected from foghorn.artifacts.status
    -- (processing/ready/completed/completed_partial/failed/aborted). The library display status
    -- derives from this (playable terminal states → "ready", failed/aborted → "failed"),
    -- SEPARATELY from durable S3 sync (is_synced). Playback readiness happens before S3 upload,
    -- and DVR terminal states are completed/completed_partial (not "ready"), so a boolean was
    -- insufficient.
    lifecycle_status VARCHAR(20),
    -- Processing failure detail, projected from foghorn.artifacts.error_message (whole-state).
    error_message TEXT,

    -- ===== LIFECYCLE =====
    retention_until TIMESTAMP,
    -- Per-asset retention overrides resolved at Commodore.StartDVR before
    -- the value is snapshotted into foghorn.artifacts.dvr_retention_days.
    retention_override_days INTEGER,
    retention_override_until TIMESTAMP,
    retention_source VARCHAR(32),       -- 'tenant_default' | 'per_asset_override' | NULL
    -- The retention the customer chose, as resolved when the asset was created:
    -- days after the recording ended (dvr) or the asset was created, 0 = keep
    -- forever, NULL = not recorded. retention_unresolved marks an asset created
    -- while the choice or the plan cap could not be read. The retention sweep
    -- settles an asset whose retention_settled_at is NULL with its media cell.
    retention_choice_days INTEGER,
    retention_unresolved BOOLEAN NOT NULL DEFAULT FALSE,
    retention_settled_at TIMESTAMPTZ,
    -- A row brought back after retention deleted it: the ID of the deleted row it
    -- takes the place of, and when. The media authority names both identities.
    supersedes_id UUID,
    restored_at TIMESTAMPTZ,
    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_commodore_dvr_tenant ON commodore.dvr_recordings(tenant_id);
CREATE INDEX IF NOT EXISTS idx_commodore_dvr_retention_override
    ON commodore.dvr_recordings(tenant_id, retention_override_until)
    WHERE retention_override_until IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_commodore_dvr_stream ON commodore.dvr_recordings(stream_id);
CREATE INDEX IF NOT EXISTS idx_commodore_dvr_user ON commodore.dvr_recordings(user_id);
CREATE INDEX IF NOT EXISTS idx_commodore_dvr_hash ON commodore.dvr_recordings(dvr_hash);
CREATE INDEX IF NOT EXISTS idx_commodore_dvr_stream_internal ON commodore.dvr_recordings(stream_internal_name);
CREATE INDEX IF NOT EXISTS idx_commodore_dvr_internal ON commodore.dvr_recordings(internal_name);
-- YugabyteDB cannot index CITEXT directly; playback lookup queries use this same expression.
CREATE UNIQUE INDEX IF NOT EXISTS idx_commodore_dvr_playback_ci
    ON commodore.dvr_recordings((lower(playback_id::text)));
CREATE INDEX IF NOT EXISTS idx_commodore_dvr_created_range ON commodore.dvr_recordings(created_at ASC);

-- Generate clip hash (deterministic based on stream + timing)
CREATE OR REPLACE FUNCTION commodore.generate_clip_hash(
    p_stream_id UUID,
    p_start_time BIGINT,
    p_duration BIGINT
) RETURNS VARCHAR(32) AS $$
BEGIN
    RETURN encode(
        digest(
            p_stream_id::TEXT || ':' || p_start_time::TEXT || ':' || p_duration::TEXT || ':' || extract(epoch from now())::TEXT,
            'md5'
        ),
        'hex'
    );
END;
$$ LANGUAGE plpgsql;

-- Generate DVR hash (deterministic based on stream + timestamp)
CREATE OR REPLACE FUNCTION commodore.generate_dvr_hash(
    p_stream_id UUID,
    p_internal_name VARCHAR
) RETURNS VARCHAR(32) AS $$
BEGIN
    RETURN encode(
        digest(
            COALESCE(p_stream_id::TEXT, '') || ':' || p_internal_name || ':' || extract(epoch from now())::TEXT,
            'md5'
        ),
        'hex'
    );
END;
$$ LANGUAGE plpgsql;

-- ============================================================================
-- VOD ASSET REGISTRY (BUSINESS METADATA)
-- ============================================================================
-- Business registry for user-uploaded video files (VOD).
-- Unlike clips/DVR, VOD assets are user-initiated uploads, not stream-derived.
-- Lifecycle/storage state is managed by Foghorn (foghorn.artifacts + foghorn.vod_metadata).
-- ============================================================================

-- VOD business registry (metadata only, lifecycle/upload state in Foghorn)
CREATE TABLE IF NOT EXISTS commodore.vod_assets (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    user_id UUID NOT NULL,
    stream_id UUID,
    vod_hash VARCHAR(32) UNIQUE NOT NULL,   -- Generated by Commodore
    internal_name VARCHAR(64) UNIQUE NOT NULL, -- MistServer routing name (vod+<internal_name>)
    playback_id CITEXT NOT NULL,            -- Public view key (artifact playback ID)

    -- ===== METADATA =====
    title VARCHAR(255),
    description TEXT,
    filename VARCHAR(255) NOT NULL,         -- Original uploaded filename
    content_type VARCHAR(100),              -- MIME type (video/mp4, etc.)

    -- ===== SIZE =====
    size_bytes BIGINT,                      -- Expected file size

    -- Measured media duration (ms), projected by Foghorn when processing
    -- finalizes the output. NULL until finalized.
    duration BIGINT,

    -- Finalized A/V track summary (array of {type,codec,width,height,fps,resolution,
    -- bitrateKbps,channels,sampleRate,sourceTrack}), captured from the completion-validated
    -- ProcessingJobResult and projected onto the catalog by the artifact reconciler.
    tracks JSONB,

    -- ===== CLUSTER ORIGIN / STORAGE =====
    origin_cluster_id VARCHAR(100),
    storage_cluster_id VARCHAR(100),

    -- ===== THUMBNAIL PROJECTION =====
    has_thumbnails BOOLEAN NOT NULL DEFAULT FALSE,
    -- Authoritative thumbnail serving cluster (projected from foghorn.artifacts): the OFFICIAL durable cluster the
    -- thumbnail was written to, NOT necessarily storage_cluster_id (bytes) or origin (provenance). URL builders prefer
    -- COALESCE(thumbnail_serving_cluster_id, storage_cluster_id, origin_cluster_id). NULL = legacy → fall back.
    thumbnail_serving_cluster_id VARCHAR(100),
    library_visible BOOLEAN NOT NULL DEFAULT TRUE,
    origin_type VARCHAR(32),
    origin_id VARCHAR(64),

    -- ===== S3 LIFECYCLE (projected from foghorn.artifacts; durable, reconciler-repaired) =====
    sync_status VARCHAR(20),
    is_synced BOOLEAN,
    is_finalized BOOLEAN,
    storage_location VARCHAR(20),
    -- Monotonic source revision of the last applied catalog snapshot. Foghorn advances this
    -- per artifact from the row's prior revision whenever catalog-relevant state changes — it
    -- is NOT a timestamp or a globally ordered sequence. The projection RPC applies only if
    -- the incoming revision is newer for this artifact, so a stale reconciler snapshot or a
    -- non-authoritative cluster can't regress newer state.
    catalog_revision BIGINT,
    -- Authoritative artifact lifecycle status, projected from foghorn.artifacts.status
    -- (processing/ready/completed/completed_partial/failed/aborted). The library display status
    -- derives from this (playable terminal states → "ready", failed/aborted → "failed"),
    -- SEPARATELY from durable S3 sync (is_synced). Playback readiness happens before S3 upload,
    -- and DVR terminal states are completed/completed_partial (not "ready"), so a boolean was
    -- insufficient.
    lifecycle_status VARCHAR(20),
    -- Processing failure detail, projected from foghorn.artifacts.error_message (whole-state).
    error_message TEXT,

    -- ===== LIFECYCLE =====
    retention_until TIMESTAMP,
    retention_override_days INTEGER,
    retention_override_until TIMESTAMP,
    retention_source VARCHAR(32),
    -- The retention the customer chose, as resolved when the asset was created:
    -- days after the recording ended (dvr) or the asset was created, 0 = keep
    -- forever, NULL = not recorded. retention_unresolved marks an asset created
    -- while the choice or the plan cap could not be read. The retention sweep
    -- settles an asset whose retention_settled_at is NULL with its media cell.
    retention_choice_days INTEGER,
    retention_unresolved BOOLEAN NOT NULL DEFAULT FALSE,
    retention_settled_at TIMESTAMPTZ,
    -- A row brought back after retention deleted it: the ID of the deleted row it
    -- takes the place of, and when. The media authority names both identities.
    supersedes_id UUID,
    restored_at TIMESTAMPTZ,
    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_commodore_vod_retention_override
    ON commodore.vod_assets(tenant_id, retention_override_until)
    WHERE retention_override_until IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_commodore_vod_tenant ON commodore.vod_assets(tenant_id);
CREATE INDEX IF NOT EXISTS idx_commodore_vod_user ON commodore.vod_assets(user_id);
CREATE INDEX IF NOT EXISTS idx_commodore_vod_stream ON commodore.vod_assets(stream_id)
    WHERE stream_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_commodore_vod_hash ON commodore.vod_assets(vod_hash);
CREATE INDEX IF NOT EXISTS idx_commodore_vod_internal ON commodore.vod_assets(internal_name);
-- YugabyteDB cannot index CITEXT directly; playback lookup queries use this same expression.
CREATE UNIQUE INDEX IF NOT EXISTS idx_commodore_vod_playback_ci
    ON commodore.vod_assets((lower(playback_id::text)));
CREATE INDEX IF NOT EXISTS idx_commodore_vod_created_range ON commodore.vod_assets(created_at ASC);
CREATE INDEX IF NOT EXISTS idx_commodore_vod_origin
    ON commodore.vod_assets(origin_type, origin_id)
    WHERE origin_type IS NOT NULL;

-- ============================================================================
-- DVR CHAPTER PLAYBACK ID REGISTRY
-- ============================================================================
-- Hidden chapter artifacts (origin_type='dvr_chapter', library_visible=false)
-- get real Commodore-minted public playback IDs so chapter playback uses the
-- same public-ID boundary as VOD. Keyed by chapter_id; artifact_hash is
-- denormalized for the resolver hot path.

CREATE TABLE IF NOT EXISTS commodore.dvr_chapter_playback (
    chapter_id    VARCHAR(32) PRIMARY KEY,
    tenant_id     UUID NOT NULL,
    playback_id   CITEXT NOT NULL,
    artifact_hash VARCHAR(32) NOT NULL,
    dvr_hash      VARCHAR(32),            -- parent DVR artifact_hash; lets DeleteDVR cascade the
                                          -- chapter catalog by parent (atomic + retryable)
    created_at    TIMESTAMP DEFAULT NOW(),
    updated_at    TIMESTAMP DEFAULT NOW()
);

-- YugabyteDB cannot index CITEXT directly; the chapter resolver uses this same expression.
CREATE UNIQUE INDEX IF NOT EXISTS idx_commodore_dvr_chapter_playback_pid_ci
    ON commodore.dvr_chapter_playback((lower(playback_id::text)));
CREATE INDEX IF NOT EXISTS idx_commodore_dvr_chapter_playback_tenant
    ON commodore.dvr_chapter_playback(tenant_id);
CREATE INDEX IF NOT EXISTS idx_commodore_dvr_chapter_playback_artifact
    ON commodore.dvr_chapter_playback(artifact_hash);
CREATE INDEX IF NOT EXISTS idx_commodore_dvr_chapter_playback_dvr
    ON commodore.dvr_chapter_playback(dvr_hash) WHERE dvr_hash IS NOT NULL;

-- ============================================================================
-- ARTIFACT CATALOG TOMBSTONES (durable, revisioned deletion markers)
-- ============================================================================
-- The sole durable record of an artifact catalog deletion. A deletion removes the business row
-- (clips / dvr_recordings / vod_assets) and writes a marker here; ordinary readers query only the
-- business tables, so an absent business row already reads as not-live and no per-row flag is kept.
-- The marker is compact (no business metadata) and carries Foghorn's AUTHORITATIVE deletion_revision,
-- advanced per artifact and delivered by the reconciler's delete projection — the single writer for
-- that artifact's revision. It exists INDEPENDENTLY of the business row, so a delete that lands before
-- registration is representable. deletion_revision advances only to a STRICTLY-GREATER authoritative
-- revision (monotonic upsert): a delayed/stale writer at a revision <= the marker cannot resurrect
-- the asset. MintChapterPlaybackID and the snapshot revive path consult this marker inside their
-- transaction (serialized with the delete projection by a per-artifact advisory lock) so a
-- re-registration reusing the artifact_hash cannot revive a deleted asset. Markers are permanent: the
-- marker must outlive the business row so a late lower-revision writer (or a re-registration reusing the
-- hash) can never resurrect a deleted asset. kind is the artifact class ('clip' | 'dvr' | 'vod'); DVR
-- chapters are vod-kind, keyed by
-- their vod_hash. The PK is the hot lookup for every reader/mutator and the reconciler.
CREATE TABLE IF NOT EXISTS commodore.artifact_catalog_tombstones (
    tenant_id UUID NOT NULL,
    kind VARCHAR(16) NOT NULL,
    artifact_hash VARCHAR(32) NOT NULL,
    -- origin_cluster_id is the authoritative deleting cluster. NOT NULL and non-empty: the revive
    -- path rejects a snapshot whose source cluster differs (revisions are cluster-local and
    -- incomparable), so a foreign cluster can never clear another origin's tombstone. A snapshot
    -- always carries a required source_cluster_id, so every marker is attributed.
    origin_cluster_id VARCHAR(100) NOT NULL,
    deletion_revision BIGINT NOT NULL,
    deleted_at TIMESTAMP NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, kind, artifact_hash)
);
-- Operator lookup of a deleted asset by its hash alone.
CREATE INDEX IF NOT EXISTS idx_commodore_artifact_tombstones_hash
    ON commodore.artifact_catalog_tombstones(artifact_hash ASC);

-- Durable, idempotent artifact CREATION intents. Written BEFORE the cross-service
-- Foghorn create so a crash or a lost/ambiguous create response leaves a
-- recoverable record instead of one plane silently missing. Keyed by the same
-- identity Foghorn dedups on — (tenant_id, kind, artifact_hash) — so re-inserting
-- the same intent is a no-op and a retried create cannot fork a second saga.
-- status: 'pending' (create in flight / response unknown), 'committed' (Foghorn
-- durably holds the artifact and the business row is written), 'aborted' (Foghorn
-- definitively rejected the create; the catalog-only business row, if any, is
-- removed and the intent terminalized — no tombstone marker, since an aborted
-- create never had a Foghorn artifact/revision to protect against resurrection).
-- The convergence sweep drains 'pending' rows: it asks Foghorn
-- (ArtifactCreationStatusService, keyed by request_id) for the recorded outcome and
-- never treats an ambiguous RPC error or a missing answer as rejection. request_id
-- is the ledger key Foghorn matches; payload carries what the sweep needs to finish
-- the catalog write for a lost success.
--
-- lease_token / leased_until let multiple Commodore replicas run the sweep safely:
-- a replica CLAIMS a batch of pending rows by stamping a fresh lease_token +
-- leased_until, and every terminal transition CAS-checks that token so two sweepers
-- never both terminalize the same intent (the loser's guarded update matches 0 rows
-- and does nothing destructive).
--
-- command_ack_pending / command_acked_at / command_ack_attempts / command_ack_next_at /
-- command_ack_leased_until carry the DURABLE ack obligation to Foghorn: an intent that
-- terminalized from a KNOWN Foghorn command (a commit, or a definitive rejection) sets
-- command_ack_pending=TRUE in the SAME transaction as the terminal transition, seeding
-- command_ack_attempts=0 and command_ack_next_at=NOW() (due immediately). The ack-drain
-- worker claims DUE obligations under FOR UPDATE SKIP LOCKED, stamping command_ack_leased_until
-- = NOW() + a fixed lease that EXCLUDES the row until it passes (so a claimed row cannot be
-- reclaimed by another replica while its ack RPC is in flight) AND a fresh command_ack_lease_token
-- the claimant owns; every settlement (clear/backoff) CAS-matches that token, so a stale worker
-- whose lease was reclaimed mutates zero rows even if it resumes after its lease expired. The
-- claimed batch is processed CONCURRENTLY so it finishes well within the lease. The lease is a SEPARATE axis from the
-- retry schedule: only a NON-discharging outcome pushes command_ack_next_at forward by a capped
-- exponential of command_ack_attempts (incremented in the same statement), so a poison
-- obligation backs off without occupying the batch. A terminal-consumed outcome (COMMITTED or
-- REJECTED), or a MISSING (the command was consumed+GC'd past Foghorn's retention horizon —
-- nothing left to converge), clears the flag (command_acked_at set); the MISSING discharge is
-- an operationally notable anomaly logged by the drain. The obligation survives a restart (it
-- is column state, not in-memory), so Foghorn's GC only reclaims a command row after this ack
-- consumes it. A MISSING-*abort* during convergence (no Foghorn command ever existed) leaves
-- the flag FALSE and the schedule NULL.
-- kind/status are closed by CHECK constraints and request_id is UNIQUE: the
-- convergence sweep keys Foghorn's command ledger on request_id, so a duplicated
-- request_id minting two local intents (only one of which matches the ledger) is
-- rejected at the database rather than silently forked. The PRIMARY KEY on the
-- (tenant_id, kind, artifact_hash) identity is the ON CONFLICT target upsertCreationIntent
-- dedups on; UNIQUE(request_id) is an orthogonal guard on the ledger key.
CREATE TABLE IF NOT EXISTS commodore.artifact_creation_intents (
    tenant_id UUID NOT NULL,
    kind VARCHAR(16) NOT NULL,
    artifact_hash VARCHAR(32) NOT NULL,
    request_id UUID NOT NULL,
    origin_cluster_id VARCHAR(100),
    status VARCHAR(16) NOT NULL DEFAULT 'pending',
    attempts INT NOT NULL DEFAULT 0,
    last_error TEXT,
    payload JSONB,
    lease_token UUID,
    leased_until TIMESTAMP,
    command_ack_pending BOOLEAN NOT NULL DEFAULT FALSE,
    command_acked_at TIMESTAMP,
    command_ack_attempts INT NOT NULL DEFAULT 0,
    command_ack_next_at TIMESTAMP,
    command_ack_leased_until TIMESTAMP,
    command_ack_lease_token UUID,
    created_at TIMESTAMP NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMP NOT NULL DEFAULT NOW(),
    CONSTRAINT artifact_creation_intents_kind_check CHECK (kind IN ('clip', 'dvr', 'vod')),
    CONSTRAINT artifact_creation_intents_status_check CHECK (status IN ('pending', 'committed', 'aborted')),
    CONSTRAINT artifact_creation_intents_origin_cluster_check CHECK (origin_cluster_id IS NOT NULL AND origin_cluster_id <> ''),
    CONSTRAINT artifact_creation_intents_request_id_key UNIQUE (request_id),
    PRIMARY KEY (tenant_id, kind, artifact_hash)
);

-- Sweep scan index: pending intents oldest-first. Partial so committed/aborted
-- terminal rows (kept as an idempotency ledger) never widen the hot scan.
CREATE INDEX IF NOT EXISTS idx_commodore_creation_intents_pending_range
    ON commodore.artifact_creation_intents(updated_at ASC)
    WHERE status = 'pending';

-- Ack-drain claim index: outstanding ack obligations ordered by their next-due schedule,
-- so the drain claims DUE rows (command_ack_next_at past) soonest-first. Partial so it
-- touches only outstanding obligations, not the terminal rows already acked.
CREATE INDEX IF NOT EXISTS idx_commodore_creation_intents_ack_pending_range
    ON commodore.artifact_creation_intents(command_ack_next_at ASC)
    WHERE command_ack_pending = TRUE;

-- Generate VOD hash (includes tenant + user + filename + timestamp for uniqueness)
CREATE OR REPLACE FUNCTION commodore.generate_vod_hash(
    p_tenant_id UUID,
    p_user_id UUID,
    p_filename VARCHAR
) RETURNS VARCHAR(32) AS $$
BEGIN
    RETURN encode(
        digest(
            p_tenant_id::TEXT || ':' || p_user_id::TEXT || ':' || p_filename || ':' || extract(epoch from now())::TEXT,
            'md5'
        ),
        'hex'
    );
END;
$$ LANGUAGE plpgsql;

-- ============================================================================
-- TENANT PROCESSING CONFIG (Enterprise Overrides)
-- ============================================================================
-- Per-tenant overrides for MistServer process definitions.
-- Only applied when the tenant's billing tier has processing_customizable = true.
-- NULL columns mean "use tier defaults".

CREATE TABLE IF NOT EXISTS commodore.tenant_processing_config (
    tenant_id UUID PRIMARY KEY,
    processes_live JSONB,           -- Override for live STREAM_PROCESS (NULL = use tier default)
    processes_dvr JSONB,            -- Override for rolling DVR STREAM_PROCESS
    processes_clip JSONB,           -- Override for clip materialization
    processes_dvr_finalize JSONB,   -- Override for DVR chapter/finalization materialization
    processes_vod JSONB,            -- Override for uploaded VOD processing
    updated_at TIMESTAMP DEFAULT NOW()
);

-- Per-stream override layer. Resolution order in resolveProcessesJSON is:
--   stream override (this table)
--   tenant override (commodore.tenant_processing_config)
--   tier default (purser.billing_tiers.processes_live/_vod)
-- Sibling to tenant_processing_config rather than a column on commodore.streams
-- so the processing-policy authority stays in one place.
CREATE TABLE IF NOT EXISTS commodore.stream_processing_config (
    stream_id UUID PRIMARY KEY REFERENCES commodore.streams(id) ON DELETE CASCADE,
    processes_live JSONB,
    processes_dvr JSONB,
    processes_clip JSONB,
    processes_dvr_finalize JSONB,
    processes_vod  JSONB,
    updated_at TIMESTAMP DEFAULT NOW()
);

-- ============================================================================
-- TENANT MEDIA RETENTION POLICY (Customer-Tunable Storage Cost Control)
-- ============================================================================
-- Tenant-wide retention defaults, one row per tenant, one column per asset
-- class. NULL means "inherit the per-class system default" (VOD: keep
-- forever, DVR/clip: 30d), then clamp by the Purser recording_retention_days
-- tier cap (Free has a finite cap; paid tiers carry 0 = no cap). 0 in a
-- column means "no auto-expire" (only meaningful on uncapped tiers; Free
-- clamps 0 up to its cap at write time). Resolution cascade at artifact
-- create / Commodore.StartDVR is:
--   per-asset override → per-stream override (DVR/clip) → this row → system
--     default → tier cap.
-- The resolved value is snapshotted onto the artifact (foghorn) at start;
-- the enforcement loop in Foghorn is unchanged.

-- Assets the retention sweep still has to settle, paged by id.
CREATE INDEX IF NOT EXISTS idx_commodore_clips_retention_unsettled
    ON commodore.clips(id ASC) WHERE retention_settled_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_commodore_dvr_retention_unsettled
    ON commodore.dvr_recordings(id ASC) WHERE retention_settled_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_commodore_vods_retention_unsettled
    ON commodore.vod_assets(id ASC) WHERE retention_settled_at IS NULL AND COALESCE(origin_type, '') <> 'dvr_chapter';

CREATE TABLE IF NOT EXISTS commodore.tenant_media_retention_policies (
    tenant_id UUID PRIMARY KEY,
    default_vod_retention_days  INTEGER,
    default_dvr_retention_days  INTEGER,
    default_clip_retention_days INTEGER,
    updated_by UUID,
    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW()
);

-- ============================================================================
-- PULL SOURCE LIFECYCLE EVENTS (Resolution stage)
-- ============================================================================
-- Append-only audit of Foghorn STREAM_SOURCE resolutions against pull+
-- streams. Captures the customer-facing resolution outcome — Mist's
-- downstream dial result is NOT yet captured here (separate trigger work).

CREATE TABLE IF NOT EXISTS commodore.pull_source_events (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    stream_id UUID,
    internal_name VARCHAR(255) NOT NULL,
    event_kind VARCHAR(32) NOT NULL,
    detail TEXT,
    created_at TIMESTAMP DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_commodore_pull_source_events_tenant
    ON commodore.pull_source_events(tenant_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_commodore_pull_source_events_stream
    ON commodore.pull_source_events(stream_id, created_at DESC)
    WHERE stream_id IS NOT NULL;

-- ============================================================================
-- PLAYBACK ACCESS CONTROL
-- ============================================================================
-- Customer-managed signing keys + per-stream/asset/clip playback policies.
-- Foghorn enforces in the USER_NEW (MistTrigger_ViewerConnect) handler.

-- Customer-supplied ES256 public keys. Private key never stored.
CREATE TABLE IF NOT EXISTS commodore.signing_keys (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    kid VARCHAR(64) NOT NULL,                    -- Short ID embedded in JWT header
    name VARCHAR(255) NOT NULL,
    public_key_pem TEXT NOT NULL,                -- ES256 public key, PEM-encoded
    algorithm VARCHAR(16) NOT NULL DEFAULT 'ES256',
    status VARCHAR(16) NOT NULL DEFAULT 'active', -- active | revoked
    created_at TIMESTAMP DEFAULT NOW(),
    last_used_at TIMESTAMP,
    revoked_at TIMESTAMP,
    UNIQUE (tenant_id, kid)
);

CREATE INDEX IF NOT EXISTS idx_commodore_signing_keys_tenant_status
    ON commodore.signing_keys(tenant_id, status);

-- Per-playback-object policy + local-marker for fail-closed enforcement.
-- requires_auth flips automatically with setPlaybackPolicy:
--   public  -> false
--   jwt     -> true
--   webhook -> true
-- Webhook secret is encrypted via pkg/crypto/fieldcrypt (not in JSONB).

ALTER TABLE commodore.streams
    ADD COLUMN IF NOT EXISTS requires_auth BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS playback_policy JSONB,
    ADD COLUMN IF NOT EXISTS playback_webhook_secret_enc TEXT;

ALTER TABLE commodore.vod_assets
    ADD COLUMN IF NOT EXISTS requires_auth BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN IF NOT EXISTS playback_policy JSONB,
    ADD COLUMN IF NOT EXISTS playback_webhook_secret_enc TEXT;

ALTER TABLE commodore.vod_assets ALTER COLUMN requires_auth SET DEFAULT TRUE;

-- Clips snapshot policy at creation; independent of source stream after.
ALTER TABLE commodore.clips
    ADD COLUMN IF NOT EXISTS requires_auth BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS playback_policy JSONB,
    ADD COLUMN IF NOT EXISTS playback_webhook_secret_enc TEXT;

-- DVRs snapshot their parent stream policy so playback authority remains
-- resolvable after the live stream is deleted or the control plane is offline.
ALTER TABLE commodore.dvr_recordings
    ADD COLUMN IF NOT EXISTS requires_auth BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN IF NOT EXISTS playback_policy JSONB,
    ADD COLUMN IF NOT EXISTS playback_webhook_secret_enc TEXT,
    ADD COLUMN IF NOT EXISTS playback_authority_ready BOOLEAN NOT NULL DEFAULT FALSE;

CREATE INDEX IF NOT EXISTS idx_commodore_streams_requires_auth
    ON commodore.streams(requires_auth) WHERE requires_auth;
CREATE INDEX IF NOT EXISTS idx_commodore_vod_assets_requires_auth
    ON commodore.vod_assets(requires_auth) WHERE requires_auth;
CREATE INDEX IF NOT EXISTS idx_commodore_clips_requires_auth
    ON commodore.clips(requires_auth) WHERE requires_auth;

-- ============================================================================
-- PLAYBACK POLICY INVALIDATION OUTBOX
-- ============================================================================
-- Durable per-mutation record. Commodore writes one row per signing-key revoke
-- or policy mutation, inside the same transaction as the underlying UPDATE so
-- the mutation cannot succeed without a retry record. A worker re-resolves the
-- tenant's cluster footprint each pass and fans out to every cluster whose
-- Foghorn has not yet acknowledged the invalidation. There is no terminal
-- abandon state — backoff caps at invalidationOutboxMaxBackoff and a stuck
-- row triggers an Error log line for alerting, but retry continues
-- indefinitely so a long-partitioned cluster catches up when it returns.

CREATE TABLE IF NOT EXISTS commodore.playback_policy_invalidation_outbox (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    reason TEXT NOT NULL,
    internal_names JSONB NOT NULL DEFAULT '[]'::jsonb,
    status TEXT NOT NULL DEFAULT 'pending',
    attempts INT NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMP NOT NULL DEFAULT NOW(),
    last_error TEXT,
    -- Slugs (e.g. "demo-media", "peer-media"). Cluster IDs are VARCHAR(100)
    -- strings everywhere else in this codebase, never UUIDs.
    last_failed_clusters JSONB,
    -- Signed-policy-bundle watermark. Set only when reason='bundle_revoke';
    -- carries the minimum-acceptable bundle_version after which Foghorn must
    -- drop cached bundles. Identifies the (tenant_id, stream_id) pair via
    -- stream_id below. NULL for tenant+internal_names-scoped invalidations.
    bundle_min_version BIGINT,
    -- Bundle revocation target. Together with bundle_min_version this lets
    -- Foghorn BumpWatermark(tenantID, streamID, minVersion) on receipt. NULL
    -- when the row is a tenant+internal_names-scoped invalidation.
    stream_id UUID,
    created_at TIMESTAMP NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_commodore_invalidation_outbox_pending_range
    ON commodore.playback_policy_invalidation_outbox(next_attempt_at ASC)
    WHERE status = 'pending';

CREATE INDEX IF NOT EXISTS idx_commodore_invalidation_outbox_tenant
    ON commodore.playback_policy_invalidation_outbox(tenant_id, status);

-- ============================================================================
-- SERVICE EVENT OUTBOX
-- ============================================================================
-- Durable outbox for Commodore service events emitted to Decklog. Producers
-- write a row in the same DB transaction as the state mutation; a drain
-- worker dispatches with exponential backoff. Payload is the full
-- pb.ServiceEvent serialized as protojson (StreamChangeEvent / AuthEvent /
-- other oneof variants ride inside the payload). event_id is the ID every
-- dispatch sends, shared with the domain_event_outbox row of the same fact;
-- rows without one dispatch under their row ID.

CREATE TABLE IF NOT EXISTS commodore.service_event_outbox (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    event_type    TEXT NOT NULL,
    tenant_id     UUID NOT NULL,
    user_id       TEXT NOT NULL DEFAULT '',
    resource_type TEXT NOT NULL DEFAULT '',
    resource_id   TEXT NOT NULL DEFAULT '',
    payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    claimed_at   TIMESTAMPTZ,
    attempts     INTEGER NOT NULL DEFAULT 0,
    last_error   TEXT,
    completed_at TIMESTAMPTZ,
    event_id     UUID,
    -- Issued per claim; settlement only applies while the token still matches,
    -- so a worker whose lease lapsed cannot settle a row a peer re-claimed.
    lease_token  UUID
);

CREATE INDEX IF NOT EXISTS idx_commodore_service_event_outbox_pending_range
    ON commodore.service_event_outbox(created_at ASC)
    WHERE completed_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_commodore_service_event_outbox_tenant
    ON commodore.service_event_outbox(tenant_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_commodore_service_event_outbox_completed_range
    ON commodore.service_event_outbox (completed_at ASC)
    WHERE completed_at IS NOT NULL;

-- ============================================================================
-- DOMAIN EVENT OUTBOX
-- ============================================================================
-- pkg/events/outbox.TableDDL("commodore"), verbatim. Domain events commit with
-- the state change they describe and a relay publishes them to Decklog's
-- PublishDomainEvents under their stored event_id.

CREATE TABLE IF NOT EXISTS commodore.domain_event_outbox (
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
    CONSTRAINT chk_commodore_domain_event_outbox_scope CHECK (scope IN ('tenant', 'platform')),
    CONSTRAINT chk_commodore_domain_event_outbox_scope_tenant CHECK ((scope = 'tenant') = (tenant_id IS NOT NULL))
);

CREATE INDEX IF NOT EXISTS idx_commodore_domain_event_outbox_pending_range
    ON commodore.domain_event_outbox (enqueued_at ASC, event_id)
    WHERE completed_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_commodore_domain_event_outbox_aggregate
    ON commodore.domain_event_outbox (aggregate_type, aggregate_id, enqueued_at, event_id)
    WHERE completed_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_commodore_domain_event_outbox_completed_range
    ON commodore.domain_event_outbox (completed_at ASC)
    WHERE completed_at IS NOT NULL;

-- ============================================================================
-- STREAM CLEANUP OUTBOX
-- ============================================================================
-- Durable delivery of a deleted stream's thumbnail-cleanup obligation to Foghorn. Commodore owns the stream row
-- but not the thumbnail bytes; on DeleteStream it inserts ONE row here inside the SAME transaction that deletes
-- the stream, so the cleanup obligation is atomic with the deletion. A background worker drains it: it calls
-- Foghorn's DeleteStreamThumbnails (which durably records the tombstone + cleanup obligation on its side) and
-- marks the row completed only on a positive ack, retrying with backoff otherwise — closing the previous
-- best-effort, unretried after-commit RPC that leaked a live stream's thumbnails on any transport/partial failure.
CREATE TABLE IF NOT EXISTS commodore.stream_cleanup_outbox (
    stream_id       UUID PRIMARY KEY,                       -- deleted stream (asset_key); idempotent on re-delete
    tenant_id       UUID NOT NULL,                          -- ownership attribution the deletion was authorized for
    status          TEXT NOT NULL DEFAULT 'pending',        -- 'pending' | 'completed' (Foghorn acked the obligation)
    attempts        INT NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMP NOT NULL DEFAULT NOW(),       -- due time; bumped with exponential backoff on failure
    last_error      TEXT,
    created_at      TIMESTAMP NOT NULL DEFAULT NOW(),
    completed_at    TIMESTAMP,
    lease_token     TEXT,                                   -- fences settlement: the claim stamps a fresh token, every settlement CAS-checks it so a stale worker can't settle a row a peer re-claimed
    thumbnail_cleanup_acked_at TIMESTAMP                    -- durable phase-1 marker: once Foghorn ACKED the thumbnail-cleanup obligation for every owning cell (tombstone held; NOT proof bytes are gone), the worker skips the phase and gives the whole item budget to the child cascade (so a slow thumbnail cell can't starve child cleanup every retry). NULL = not yet acked
);
CREATE INDEX IF NOT EXISTS idx_commodore_stream_cleanup_outbox_pending_range
    ON commodore.stream_cleanup_outbox(next_attempt_at ASC)
    WHERE status = 'pending';

-- Account emails commit with their identity/session change. Verification rows
-- expire after 24 hours; mandatory security alerts retry without that deadline.
-- security_pending keeps alerts invisible to older verification-only workers.
CREATE TABLE IF NOT EXISTS commodore.account_email_outbox (
    user_id         UUID NOT NULL,                          -- derived from the address for password_reset and verification_resend
    tenant_id       UUID NOT NULL,
    purpose         TEXT NOT NULL,                          -- mail kind; security kinds end in the session ID
    status          TEXT NOT NULL DEFAULT 'pending',        -- verification pending, security_pending, or terminal
    attempts        INT NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMP NOT NULL DEFAULT NOW(),
    last_error      TEXT,
    lease_token     TEXT,                                   -- fences settlement against a peer that re-claimed the row
    created_at      TIMESTAMP NOT NULL DEFAULT NOW(),       -- start of the delivery window; reset by resend
    updated_at      TIMESTAMP NOT NULL DEFAULT NOW(),
    completed_at    TIMESTAMP,
    payload         JSONB,
    PRIMARY KEY (user_id, purpose),
    CONSTRAINT chk_commodore_account_email_outbox_purpose CHECK (purpose IN ('verification', 'password_reset', 'verification_resend', 'address_in_use', 'email_link')
        OR purpose ~ '^security_(sign_in|reuse):[0-9a-f-]{36}$'),
    CONSTRAINT chk_commodore_account_email_outbox_status CHECK (status IN ('pending', 'security_pending', 'completed', 'abandoned')),
    CONSTRAINT chk_commodore_account_email_outbox_security CHECK (
        (purpose = 'verification' AND status <> 'security_pending') OR
        (purpose <> 'verification' AND status <> 'pending' AND payload IS NOT NULL AND jsonb_typeof(payload) = 'object'))
);
CREATE INDEX IF NOT EXISTS idx_commodore_account_email_outbox_pending_range
    ON commodore.account_email_outbox(next_attempt_at ASC)
    WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_account_email_outbox_due
    ON commodore.account_email_outbox (next_attempt_at ASC) WHERE status IN ('pending', 'security_pending');
-- The order in which mail is claimed, so a claim reads the mail it takes and not all that is due.
CREATE INDEX IF NOT EXISTS idx_account_email_outbox_claim
    ON commodore.account_email_outbox ((purpose = 'password_reset') DESC, attempts ASC, next_attempt_at ASC) WHERE status IN ('pending', 'security_pending');
CREATE INDEX IF NOT EXISTS idx_account_email_outbox_terminal
    ON commodore.account_email_outbox (updated_at ASC, tenant_id ASC, user_id ASC, purpose ASC) WHERE status IN ('completed', 'abandoned');

-- An address and password a wallet account asked to sign in with. Neither
-- belongs to the account until the link mailed to that address is opened, so a
-- row reserves nothing and the address stays free for its owner. request_count
-- limits how many addresses one account may name per day.
CREATE TABLE IF NOT EXISTS commodore.email_link_requests (
    user_id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    session_id UUID NOT NULL,
    email TEXT NOT NULL,
    password_hash TEXT NOT NULL,
    token_hash TEXT CONSTRAINT uq_email_link_requests_token UNIQUE,
    expires_at TIMESTAMPTZ NOT NULL,
    request_count INT NOT NULL DEFAULT 1,
    window_started_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_email_link_requests_expires_at ON commodore.email_link_requests (expires_at ASC);

-- ============================================================================
-- SIGNING-KEY AUDIT LOG
-- ============================================================================
-- Per-action audit trail for customer signing-key lifecycle events.
-- Holds metadata + actor identity only — no key material.
-- Runtime JWT verification updates signing_keys.last_used_at only; it does not
-- append per-viewer rows here. Per-use observability lives in the last_used_at
-- timestamp + Foghorn metrics.

CREATE TABLE IF NOT EXISTS commodore.signing_key_audit (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    kid VARCHAR(64) NOT NULL,
    action TEXT NOT NULL,                 -- create | revoke
    actor_user_id UUID,
    actor_ip TEXT,
    detail TEXT,
    at TIMESTAMP NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_commodore_signing_key_audit_tenant_at
    ON commodore.signing_key_audit(tenant_id, at DESC);

CREATE INDEX IF NOT EXISTS idx_commodore_signing_key_audit_kid_at
    ON commodore.signing_key_audit(kid, at DESC);

-- ============================================================================
-- STREAM CLUSTER PINS
-- ============================================================================
-- Enterprise stream pinning: lock a specific stream to a constrained set of
-- clusters regardless of tenant-wide tenant_cluster_access. Resolver joins
-- LEFT to apply pins when present; absence (no row) means policy-derived
-- placement applies normally. Empty for ~all rows in production, so the
-- side-table shape avoids a perpetually-NULL TEXT[] on commodore.streams.

CREATE TABLE IF NOT EXISTS commodore.stream_cluster_pins (
    stream_id UUID PRIMARY KEY REFERENCES commodore.streams(id) ON DELETE CASCADE,
    allowed_cluster_ids TEXT[] NOT NULL,
    pinned_by UUID,
    pin_reason TEXT,
    pinned_at TIMESTAMP NOT NULL DEFAULT NOW()
);

-- ============================================================================
-- PLAYBACK POLICY BUNDLE VERSIONS
-- ============================================================================
-- Commodore mints a signed policy bundle per (tenant_id, stream_id) carrying
-- the tenant's plan, allowed cluster set, JWT verification keys, webhook
-- config, and a monotonic bundle_version. Foghorn caches by version with a
-- soft TTL (background refresh) and a hard TTL (refuse stale past the cap).
-- Revocation rides the existing playback_policy_invalidation_outbox with a
-- 'bundle_revoke' entry carrying the new minimum-acceptable bundle_version;
-- Foghorn invalidates cached entries below the watermark. This survives a
-- central Commodore outage for the hard-TTL window without serving stale
-- policy past plan downgrades.

CREATE TABLE IF NOT EXISTS commodore.policy_bundle_versions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    stream_id UUID REFERENCES commodore.streams(id) ON DELETE CASCADE,
    bundle_version BIGINT NOT NULL,
    bundle_jwt TEXT NOT NULL,
    issued_at TIMESTAMP NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMP NOT NULL,
    revoked_at TIMESTAMP,
    UNIQUE (tenant_id, stream_id, bundle_version)
);

CREATE INDEX IF NOT EXISTS idx_commodore_policy_bundle_versions_active
    ON commodore.policy_bundle_versions(tenant_id, stream_id, bundle_version DESC)
    WHERE revoked_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_commodore_policy_bundle_versions_stream_fk
    ON commodore.policy_bundle_versions(stream_id);

-- ============================================================================
-- DURABLE MEDIA AUTHORITY
-- ============================================================================

-- Scoped media placement intent and durable apply receipts.
CREATE TABLE IF NOT EXISTS commodore.media_placement_policies (
    tenant_id UUID NOT NULL,
    scope_kind VARCHAR(16) NOT NULL,
    scope_id UUID NOT NULL,
    revision BIGINT NOT NULL DEFAULT 0 CHECK (revision >= 0),
    parent_revision BIGINT NOT NULL DEFAULT 0 CHECK (parent_revision >= 0),
    policy_payload BYTEA NOT NULL DEFAULT '\x'::bytea CHECK (octet_length(policy_payload) <= 1048576),
    active_revision BIGINT NOT NULL DEFAULT 0 CHECK (active_revision >= 0 AND active_revision <= revision),
    active_parent_revision BIGINT NOT NULL DEFAULT 0 CHECK (active_parent_revision >= 0),
    active_policy_payload BYTEA NOT NULL DEFAULT '\x'::bytea CHECK (octet_length(active_policy_payload) <= 1048576),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, scope_kind, scope_id),
    CONSTRAINT chk_media_placement_scope
        CHECK (scope_kind IN ('tenant', 'stream') AND (scope_kind <> 'tenant' OR scope_id = tenant_id))
);

CREATE TABLE IF NOT EXISTS commodore.media_placement_changes (
    tenant_id UUID NOT NULL,
    scope_kind VARCHAR(16) NOT NULL,
    scope_id UUID NOT NULL,
    idempotency_key VARCHAR(128) NOT NULL CHECK (btrim(idempotency_key) <> ''),
    request_sha256 BYTEA NOT NULL CHECK (octet_length(request_sha256) = 32),
    revision BIGINT NOT NULL CHECK (revision > 0),
    parent_revision BIGINT NOT NULL CHECK (parent_revision >= 0),
    policy_digest VARCHAR(64) NOT NULL CHECK (length(policy_digest) = 64),
    review_digest VARCHAR(64) NOT NULL CHECK (review_digest ~ '^[0-9a-f]{64}$'),
    previous_policy_payload BYTEA NOT NULL CHECK (octet_length(previous_policy_payload) <= 1048576),
    policy_payload BYTEA NOT NULL CHECK (octet_length(policy_payload) BETWEEN 1 AND 1048576),
    actor_id VARCHAR(255) NOT NULL CHECK (btrim(actor_id) <> ''),
    rollout_status VARCHAR(16) NOT NULL DEFAULT 'pending',
    rollout_reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, scope_kind, scope_id, idempotency_key),
    UNIQUE (tenant_id, scope_kind, scope_id, revision),
    CONSTRAINT fk_media_placement_change_scope
        FOREIGN KEY (tenant_id, scope_kind, scope_id)
        REFERENCES commodore.media_placement_policies(tenant_id, scope_kind, scope_id),
    CONSTRAINT chk_media_placement_rollout_status
        CHECK (rollout_status IN ('pending', 'effective', 'blocked', 'superseded'))
);

CREATE INDEX IF NOT EXISTS idx_media_placement_changes_pending
    ON commodore.media_placement_changes(tenant_id, created_at)
    WHERE rollout_status IN ('pending', 'blocked');

-- The activation sweep pages across tenants. Explicit ASC avoids hashing the
-- first key on distributed Yugabyte tables.
CREATE INDEX IF NOT EXISTS idx_media_placement_changes_activation
    ON commodore.media_placement_changes(tenant_id ASC, created_at ASC)
    WHERE rollout_status IN ('pending', 'blocked');

CREATE TABLE IF NOT EXISTS commodore.media_authority_counters (
    authority_kind VARCHAR(32) NOT NULL,
    authority_id VARCHAR(255) NOT NULL,
    last_version BIGINT NOT NULL DEFAULT 0 CHECK (last_version >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (authority_kind, authority_id),
    CONSTRAINT chk_media_authority_counter_kind
        CHECK (authority_kind IN ('tenant', 'media_object'))
);

CREATE TABLE IF NOT EXISTS commodore.media_authority_compile_fences (
    scope_key VARCHAR(320) PRIMARY KEY,
    generation BIGINT NOT NULL CHECK (generation > 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS commodore.media_authority_versions (
    authority_kind VARCHAR(32) NOT NULL,
    authority_id VARCHAR(255) NOT NULL,
    authority_version BIGINT NOT NULL CHECK (authority_version > 0),
    payload_schema_version INTEGER NOT NULL CHECK (payload_schema_version > 0),
    payload BYTEA NOT NULL,
    payload_sha256 BYTEA NOT NULL CHECK (octet_length(payload_sha256) = 32),
    -- content_digest identifies what the authority says independent of per-compile
    -- entropy (fresh seal keys and nonces), so an unchanged recompile publishes
    -- nothing. dependents_digest covers only the tenant fields media objects are
    -- derived from and decides whether a tenant publication fans out to them.
    -- NULL means no digest was recorded for the version; NULL never matches.
    content_digest BYTEA,
    dependents_digest BYTEA,
    -- A tombstone is terminal; renewal continues only while older valid copies
    -- still require correction. Workers inspect this without decoding payloads.
    tombstone BOOLEAN NOT NULL DEFAULT FALSE,
    source_revisions JSONB NOT NULL DEFAULT '[]'::jsonb,
    issued_at TIMESTAMPTZ NOT NULL,
    refresh_after TIMESTAMPTZ NOT NULL,
    valid_until TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (authority_kind, authority_id, authority_version),
    CONSTRAINT chk_media_authority_version_kind
        CHECK (authority_kind IN ('tenant', 'media_object')),
    CONSTRAINT chk_media_authority_version_times
        CHECK (issued_at <= refresh_after AND refresh_after < valid_until),
    CONSTRAINT chk_media_authority_source_revisions_array
        CHECK (jsonb_typeof(source_revisions) = 'array')
);

CREATE TABLE IF NOT EXISTS commodore.media_authority_current (
    authority_kind VARCHAR(32) NOT NULL,
    authority_id VARCHAR(255) NOT NULL,
    authority_version BIGINT NOT NULL CHECK (authority_version > 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (authority_kind, authority_id),
    CONSTRAINT fk_media_authority_current_version
        FOREIGN KEY (authority_kind, authority_id, authority_version)
        REFERENCES commodore.media_authority_versions(authority_kind, authority_id, authority_version),
    CONSTRAINT chk_media_authority_current_kind
        CHECK (authority_kind IN ('tenant', 'media_object'))
);

CREATE TABLE IF NOT EXISTS commodore.media_authority_deliveries (
    authority_kind VARCHAR(32) NOT NULL,
    authority_id VARCHAR(255) NOT NULL,
    authority_version BIGINT NOT NULL CHECK (authority_version > 0),
    cell_id VARCHAR(255) NOT NULL,
    signed_envelope BYTEA NOT NULL,
    -- NULL inherits version validity; corrections carry their recipient's
    -- immutable ceiling, even if that cell is subsequently granted access again.
    correction_until TIMESTAMPTZ,
    -- TRUE for an envelope valid for a minute or less. Those are delivered by
    -- their own worker within a one-second claim budget, so the property is
    -- stored on the queue row instead of derived from the version history.
    short_lease BOOLEAN NOT NULL DEFAULT FALSE,
    -- TRUE for a delivery a cell asked to have repeated. Within a cell, replayed
    -- rows are served after fresh ones, so a cell that lost its database cannot
    -- hold back a change or a revocation behind its own catch-up.
    replay BOOLEAN NOT NULL DEFAULT FALSE,
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    lease_expires_at TIMESTAMPTZ,
    acknowledged_at TIMESTAMPTZ,
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (authority_kind, authority_id, authority_version, cell_id),
    CONSTRAINT fk_media_authority_delivery_version
        FOREIGN KEY (authority_kind, authority_id, authority_version)
        REFERENCES commodore.media_authority_versions(authority_kind, authority_id, authority_version),
    CONSTRAINT chk_media_authority_delivery_kind
        CHECK (authority_kind IN ('tenant', 'media_object')),
    CONSTRAINT chk_media_authority_delivery_status
        CHECK (status IN ('pending', 'delivering', 'acknowledged', 'superseded', 'rejected')),
    CONSTRAINT chk_media_authority_delivery_cell
        CHECK (btrim(cell_id) <> '')
);

CREATE INDEX IF NOT EXISTS idx_media_authority_deliveries_due_v2
    ON commodore.media_authority_deliveries(next_attempt_at ASC, created_at ASC)
    WHERE status IN ('pending', 'delivering');

CREATE INDEX IF NOT EXISTS idx_media_authority_deliveries_short_lease_due
    ON commodore.media_authority_deliveries(cell_id ASC, next_attempt_at ASC, created_at ASC)
    WHERE short_lease AND status IN ('pending', 'delivering');

-- Ordinary deliveries are claimed one cell at a time, so a cell that is slow or
-- down cannot take the workers another cell needs.
CREATE INDEX IF NOT EXISTS idx_media_authority_deliveries_cell_due
    ON commodore.media_authority_deliveries(cell_id ASC, replay ASC, next_attempt_at ASC, created_at ASC)
    WHERE NOT short_lease AND status IN ('pending', 'delivering');

-- A delivery a cell refused is rare and is counted on a timer.
CREATE INDEX IF NOT EXISTS idx_media_authority_deliveries_rejected
    ON commodore.media_authority_deliveries(authority_kind ASC, authority_id ASC)
    WHERE status = 'rejected';

CREATE INDEX IF NOT EXISTS idx_media_authority_versions_expiry_v2
    ON commodore.media_authority_versions(valid_until ASC, authority_kind ASC, authority_id ASC, authority_version ASC);

CREATE TABLE IF NOT EXISTS commodore.media_authority_targets (
    authority_kind VARCHAR(32) NOT NULL,
    authority_id VARCHAR(255) NOT NULL,
    cell_id VARCHAR(255) NOT NULL,
    highest_targeted_version BIGINT NOT NULL CHECK (highest_targeted_version > 0),
    first_targeted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_targeted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    correction_until TIMESTAMPTZ,
    PRIMARY KEY (authority_kind, authority_id, cell_id),
    CONSTRAINT chk_media_authority_target_kind
        CHECK (authority_kind IN ('tenant', 'media_object')),
    CONSTRAINT chk_media_authority_target_cell CHECK (btrim(cell_id) <> '')
);

CREATE INDEX IF NOT EXISTS idx_media_authority_targets_retired
    ON commodore.media_authority_targets(correction_until ASC, authority_kind ASC, authority_id ASC, cell_id ASC)
    WHERE correction_until IS NOT NULL;

CREATE TABLE IF NOT EXISTS commodore.media_authority_distribution (
    authority_kind VARCHAR(32) NOT NULL,
    authority_id VARCHAR(255) NOT NULL,
    cell_id VARCHAR(255) NOT NULL,
    highest_acknowledged_version BIGINT NOT NULL CHECK (highest_acknowledged_version > 0),
    first_acknowledged_at TIMESTAMPTZ NOT NULL,
    last_acknowledged_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (authority_kind, authority_id, cell_id),
    CONSTRAINT chk_media_authority_distribution_kind
        CHECK (authority_kind IN ('tenant', 'media_object')),
    CONSTRAINT chk_media_authority_distribution_cell
        CHECK (btrim(cell_id) <> ''),
    CONSTRAINT chk_media_authority_distribution_times
        CHECK (first_acknowledged_at <= last_acknowledged_at)
);

CREATE INDEX IF NOT EXISTS idx_media_authority_distribution_cell_ack
    ON commodore.media_authority_distribution(cell_id ASC, authority_kind COLLATE "C" ASC, authority_id COLLATE "C" ASC)
    INCLUDE (highest_acknowledged_version, last_acknowledged_at);

-- Per-cell placement capability as attested by that cell's Foghorn in media
-- authority acknowledgements. The compiler issues the first schema-2 tenant
-- authority only when every target cell has attested enforcement readiness.
CREATE TABLE IF NOT EXISTS commodore.media_cell_placement_capabilities (
    cell_id VARCHAR(255) PRIMARY KEY CHECK (btrim(cell_id) <> ''),
    max_schema_version INTEGER NOT NULL CHECK (max_schema_version > 0),
    enforcement_ready BOOLEAN NOT NULL DEFAULT FALSE,
    live_replicas INTEGER NOT NULL DEFAULT 0 CHECK (live_replicas >= 0),
    first_ready_at TIMESTAMPTZ,
    activation_schema_version INTEGER NOT NULL DEFAULT 0,
    attested_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Every live replica of the cell accepts 30-day media-object authorities /
    -- reports the authorities it decides on. FALSE until the cell attests it.
    long_validity_ready BOOLEAN NOT NULL DEFAULT FALSE,
    use_reports_ready BOOLEAN NOT NULL DEFAULT FALSE
);

-- When an authority was last decided on in any cell, to the day. An object is
-- kept in cells and renewed only while it is in use; one nobody uses stops being
-- renewed and its copies expire. A tenant row is advanced by every use of one
-- of its objects, so a tenant is never colder than its objects.
CREATE TABLE IF NOT EXISTS commodore.media_authority_use (
    authority_kind VARCHAR(32) NOT NULL,
    authority_id VARCHAR(255) NOT NULL,
    tenant_id UUID NOT NULL,
    last_used_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (authority_kind, authority_id),
    CONSTRAINT chk_media_authority_use_kind
        CHECK (authority_kind IN ('tenant', 'media_object'))
);

CREATE INDEX IF NOT EXISTS idx_media_authority_use_tenant
    ON commodore.media_authority_use(tenant_id);

-- When a cell last reported holding something other than what it acknowledged
-- (its database was restored, or deliveries were lost). Acknowledgements made
-- before then no longer bound which versions the cell may hold.
CREATE TABLE IF NOT EXISTS commodore.media_authority_cell_ack_resets (
    cell_id VARCHAR(255) PRIMARY KEY,
    reset_at TIMESTAMPTZ NOT NULL
);

-- The recently used set, read on a timer to find renewals of authorities in use
-- that were left dormant, without reading the authorities nobody uses.
CREATE INDEX IF NOT EXISTS idx_media_authority_use_recent
    ON commodore.media_authority_use(last_used_at ASC);

-- When use started being recorded. An authority with no use row counts as used
-- at this instant, so an authority that predates the record is not mistaken for
-- one nobody uses.
CREATE TABLE IF NOT EXISTS commodore.media_authority_use_epoch (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

INSERT INTO commodore.media_authority_use_epoch (singleton) VALUES (TRUE)
ON CONFLICT (singleton) DO NOTHING;

-- What the running compiler signs with and how it shapes payloads. A change
-- means every published authority has to be issued again, which is otherwise
-- never due: an unchanged compile publishes nothing.
CREATE TABLE IF NOT EXISTS commodore.media_authority_compiler_state (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    fingerprint VARCHAR(512) NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS commodore.media_authority_refresh_inbox (
    source_service VARCHAR(64) NOT NULL,
    source_event_id VARCHAR(255) NOT NULL,
    tenant_id UUID NOT NULL,
    reason VARCHAR(255) NOT NULL,
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    lease_expires_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (source_service, source_event_id),
    CONSTRAINT chk_media_authority_refresh_source
        CHECK (source_service IN ('purser', 'quartermaster', 'commodore')),
    CONSTRAINT chk_media_authority_refresh_status
        CHECK (status IN ('pending', 'processing', 'completed'))
);

CREATE INDEX IF NOT EXISTS idx_media_authority_refresh_inbox_due_v2
    ON commodore.media_authority_refresh_inbox(next_attempt_at ASC, created_at ASC)
    WHERE status <> 'completed';

CREATE INDEX IF NOT EXISTS idx_media_authority_refresh_inbox_completed_v2
    ON commodore.media_authority_refresh_inbox(completed_at ASC, source_service ASC, source_event_id ASC)
    WHERE status = 'completed';

-- One refresh obligation per (target, lane). Any number of change events for a
-- target fold into its single row, so refresh work is bounded by the number of
-- authorities rather than by event volume or by how long a target has been
-- failing. target_key leads the primary key so rows hash by target.
CREATE TABLE IF NOT EXISTS commodore.media_authority_refresh_obligations (
    target_key VARCHAR(320) NOT NULL,
    lane VARCHAR(20) NOT NULL,
    tenant_id UUID NOT NULL,
    target_kind VARCHAR(24) NOT NULL,
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    bound_version BIGINT CHECK (bound_version IS NULL OR bound_version > 0),
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    lease_expires_at TIMESTAMPTZ,
    -- Names the claim that holds the lease. Settling requires it, so a worker
    -- whose lease lapsed cannot settle the attempt that replaced it.
    claim_token UUID,
    pending_since TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Renewal lanes only: when the version this renewal is bound to stops being
    -- valid. A live renewal past it is an authority in use that expired.
    expires_at TIMESTAMPTZ,
    park_reason VARCHAR(64),
    last_reason VARCHAR(255) NOT NULL,
    last_source_service VARCHAR(64) NOT NULL,
    last_source_event_id VARCHAR(255) NOT NULL,
    last_error TEXT,
    ingest_stop_payload JSONB,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (target_key, lane),
    CONSTRAINT chk_media_authority_obligation_lane
        CHECK (lane IN ('event', 'bulk', 'ingest_revocation', 'ingest_stop', 'object_deadline', 'tenant_deadline')),
    CONSTRAINT chk_media_authority_obligation_kind
        CHECK (target_kind IN ('tenant', 'live_stream', 'artifact', 'tenant_media_objects')),
    CONSTRAINT chk_media_authority_obligation_status
        CHECK (status IN ('pending', 'processing', 'completed', 'parked', 'dormant')),
    CONSTRAINT chk_media_authority_obligation_parked
        CHECK ((status = 'parked') = (park_reason IS NOT NULL)),
    CONSTRAINT chk_media_authority_obligation_reason
        CHECK (btrim(last_reason) <> '')
);

CREATE INDEX IF NOT EXISTS idx_commodore_ingest_stop_completed
 ON commodore.media_authority_refresh_obligations(updated_at ASC,tenant_id,target_key)
 WHERE lane='ingest_stop' AND status='completed';

CREATE INDEX IF NOT EXISTS idx_media_authority_refresh_obligations_due
    ON commodore.media_authority_refresh_obligations(lane ASC, next_attempt_at ASC, pending_since ASC)
    WHERE status IN ('pending', 'processing');

CREATE INDEX IF NOT EXISTS idx_media_authority_refresh_obligations_tenant
    ON commodore.media_authority_refresh_obligations(tenant_id, status);

-- Which lane is compiling a target. Every claim writes this row, which is what
-- keeps two lanes from compiling the same target at once: a lease check on
-- another lane's obligation reads a snapshot and cannot. Deleted when the
-- compile settles; lease_expires_at covers a worker that never settles.
CREATE TABLE IF NOT EXISTS commodore.media_authority_target_claims (
    target_key VARCHAR(320) PRIMARY KEY,
    lane VARCHAR(20) NOT NULL,
    lease_expires_at TIMESTAMPTZ NOT NULL,
    claim_token UUID NOT NULL
);

-- Parked targets are few and are counted on a timer; the table is not read to
-- find them.
CREATE INDEX IF NOT EXISTS idx_media_authority_refresh_obligations_parked
    ON commodore.media_authority_refresh_obligations(target_kind)
    WHERE status = 'parked';

-- Counts authorities in use that ran past their validity without scanning the
-- catalog: a dormant renewal belongs to an object nobody uses and is expected
-- to expire.
CREATE INDEX IF NOT EXISTS idx_media_authority_refresh_obligations_expiry
    ON commodore.media_authority_refresh_obligations(expires_at ASC)
    WHERE lane IN ('object_deadline', 'tenant_deadline') AND status IN ('pending', 'processing', 'parked');

-- The only writer of refresh obligations. A fold bumps the revision so a worker
-- that claimed the previous revision cannot complete away the newer change; it
-- keeps an active lease as a short serialization fence and re-arms a parked
-- target, because new source state may now compile. A dormant renewal (its
-- object went unused) is revived the same way by the next publication.
CREATE OR REPLACE FUNCTION commodore.enqueue_media_authority_obligation(
    p_lane TEXT,
    p_target_key TEXT,
    p_target_kind TEXT,
    p_tenant_id UUID,
    p_reason TEXT,
    p_source_service TEXT,
    p_source_event_id TEXT,
    p_next_attempt_at TIMESTAMPTZ,
    p_bound_version BIGINT
) RETURNS VOID
LANGUAGE plpgsql
AS $$
DECLARE
    bound_expires_at TIMESTAMPTZ;
BEGIN
    IF p_tenant_id IS NULL OR btrim(COALESCE(p_target_key, '')) = '' THEN
        RETURN;
    END IF;
    -- A renewal's target key is "<authority_kind>:<authority_id>", and it is
    -- scheduled in the transaction that published the version it is bound to.
    IF p_lane IN ('object_deadline', 'tenant_deadline') AND p_bound_version IS NOT NULL THEN
        SELECT versions.valid_until INTO bound_expires_at
        FROM commodore.media_authority_versions AS versions
        WHERE versions.authority_kind = split_part(p_target_key, ':', 1)
          AND versions.authority_id = substr(p_target_key, strpos(p_target_key, ':') + 1)
          AND versions.authority_version = p_bound_version;
    END IF;
    INSERT INTO commodore.media_authority_refresh_obligations AS obligation (
        target_key, lane, tenant_id, target_kind, bound_version, next_attempt_at, expires_at,
        last_reason, last_source_service, last_source_event_id
    ) VALUES (
        p_target_key, p_lane, p_tenant_id, p_target_kind, p_bound_version,
        COALESCE(p_next_attempt_at, NOW()), bound_expires_at, p_reason, p_source_service, p_source_event_id
    )
    ON CONFLICT (target_key, lane) DO UPDATE SET
        revision = obligation.revision + 1,
        status = 'pending',
        attempts = 0,
        tenant_id = EXCLUDED.tenant_id,
        target_kind = EXCLUDED.target_kind,
        bound_version = EXCLUDED.bound_version,
        expires_at = EXCLUDED.expires_at,
        -- A renewal lane's schedule is replaced by each publication. An event
        -- that is already waiting keeps its place: the claim orders by due time,
        -- so taking the new one would send a target that keeps changing to the
        -- back of a backlog every time it changed.
        next_attempt_at = CASE
            WHEN obligation.lane IN ('event', 'bulk') AND obligation.status = 'pending'
            THEN LEAST(obligation.next_attempt_at, EXCLUDED.next_attempt_at)
            ELSE EXCLUDED.next_attempt_at
        END,
        pending_since = CASE
            WHEN obligation.status IN ('pending', 'processing') THEN obligation.pending_since
            ELSE NOW()
        END,
        -- A live lease marks a compile in flight whatever the status reads: an
        -- earlier fold during the same compile has already flipped it to pending.
        lease_expires_at = CASE
            WHEN obligation.lease_expires_at > NOW() THEN obligation.lease_expires_at
            ELSE NULL
        END,
        park_reason = NULL,
        last_error = NULL,
        last_reason = EXCLUDED.last_reason,
        last_source_service = EXCLUDED.last_source_service,
        last_source_event_id = EXCLUDED.last_source_event_id,
        updated_at = NOW();
END;
$$;

CREATE OR REPLACE FUNCTION commodore.enqueue_live_stream_media_authority_refresh(
    p_stream_id UUID,
    p_tenant_id UUID,
    p_reason TEXT
) RETURNS VOID
LANGUAGE plpgsql
AS $$
BEGIN
    IF p_stream_id IS NULL OR p_tenant_id IS NULL THEN
        RETURN;
    END IF;
    PERFORM commodore.enqueue_media_authority_obligation(
        'event', 'media_object:live_stream:' || p_stream_id::text, 'live_stream', p_tenant_id,
        'media_object:live_stream:' || p_stream_id::text || ':' || p_reason,
        'commodore', 'live_stream:' || p_stream_id::text, NOW(), NULL
    );
END;
$$;

CREATE OR REPLACE FUNCTION commodore.live_stream_media_authority_changed()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    stream_id UUID;
    tenant_id UUID;
BEGIN
    IF current_setting('frameworks.suppress_media_authority_refresh', true) = 'on' THEN
        RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
    END IF;

    IF TG_OP = 'UPDATE'
       AND OLD.tenant_id IS NOT DISTINCT FROM NEW.tenant_id
       AND OLD.user_id IS NOT DISTINCT FROM NEW.user_id
       AND OLD.internal_name IS NOT DISTINCT FROM NEW.internal_name
       AND OLD.playback_id IS NOT DISTINCT FROM NEW.playback_id
       AND OLD.stream_key IS NOT DISTINCT FROM NEW.stream_key
       AND OLD.ingest_mode IS NOT DISTINCT FROM NEW.ingest_mode
       AND OLD.live_video_abr IS NOT DISTINCT FROM NEW.live_video_abr
       AND OLD.always_on IS NOT DISTINCT FROM NEW.always_on
       AND OLD.is_recording_enabled IS NOT DISTINCT FROM NEW.is_recording_enabled
       AND OLD.dvr_chapter_mode IS NOT DISTINCT FROM NEW.dvr_chapter_mode
       AND OLD.dvr_chapter_interval_seconds IS NOT DISTINCT FROM NEW.dvr_chapter_interval_seconds
       AND OLD.requires_auth IS NOT DISTINCT FROM NEW.requires_auth
       AND OLD.playback_policy IS NOT DISTINCT FROM NEW.playback_policy
       AND OLD.playback_webhook_secret_enc IS NOT DISTINCT FROM NEW.playback_webhook_secret_enc
       -- The authority carries the effective origin, not the claim: an ingest
       -- starting or stopping on the cluster the stream last ingested on
       -- changes nothing a cell holds.
       AND COALESCE(NULLIF(OLD.active_ingest_cluster_id, ''), NULLIF(OLD.last_ingest_cluster_id, ''))
           IS NOT DISTINCT FROM COALESCE(NULLIF(NEW.active_ingest_cluster_id, ''), NULLIF(NEW.last_ingest_cluster_id, ''))
       AND OLD.deleted_at IS NOT DISTINCT FROM NEW.deleted_at THEN
        RETURN NEW;
    END IF;
    stream_id := CASE WHEN TG_OP = 'DELETE' THEN OLD.id ELSE NEW.id END;
    tenant_id := CASE WHEN TG_OP = 'DELETE' THEN OLD.tenant_id ELSE NEW.tenant_id END;
    PERFORM commodore.enqueue_live_stream_media_authority_refresh(stream_id, tenant_id, 'stream_changed');
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END;
$$;

CREATE OR REPLACE TRIGGER trg_live_stream_media_authority
AFTER INSERT OR DELETE OR UPDATE OF tenant_id, user_id, internal_name, playback_id, stream_key,
    ingest_mode, live_video_abr, always_on, is_recording_enabled, dvr_chapter_mode, dvr_chapter_interval_seconds,
    requires_auth, playback_policy,
    playback_webhook_secret_enc, active_ingest_cluster_id, last_ingest_cluster_id, deleted_at
ON commodore.streams
FOR EACH ROW EXECUTE FUNCTION commodore.live_stream_media_authority_changed();

-- Every writer of active_ingest_cluster_id (push claims, managed and pull
-- placement, and Commodore replicas of any version) records the cluster here
-- in the same row write, so last_ingest_cluster_id cannot fall behind a claim.
CREATE OR REPLACE FUNCTION commodore.streams_track_last_ingest_cluster()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF NULLIF(NEW.active_ingest_cluster_id, '') IS NOT NULL THEN
        NEW.last_ingest_cluster_id := NEW.active_ingest_cluster_id;
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE TRIGGER trg_streams_last_ingest_cluster
BEFORE INSERT OR UPDATE OF active_ingest_cluster_id
ON commodore.streams
FOR EACH ROW EXECUTE FUNCTION commodore.streams_track_last_ingest_cluster();

CREATE OR REPLACE FUNCTION commodore.live_stream_child_media_authority_changed()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    affected_stream UUID;
    affected_tenant UUID;
BEGIN
    IF current_setting('frameworks.suppress_media_authority_refresh', true) = 'on' THEN
        RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
    END IF;

    affected_stream := CASE WHEN TG_OP = 'DELETE' THEN OLD.stream_id ELSE NEW.stream_id END;
    SELECT tenant_id INTO affected_tenant FROM commodore.streams WHERE id = affected_stream;
    PERFORM commodore.enqueue_live_stream_media_authority_refresh(affected_stream, affected_tenant, TG_ARGV[0]);
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END;
$$;

CREATE OR REPLACE TRIGGER trg_pull_source_media_authority
AFTER INSERT OR DELETE OR UPDATE OF source_uri_enc, enabled, allowed_cluster_ids
ON commodore.stream_pull_sources
FOR EACH ROW EXECUTE FUNCTION commodore.live_stream_child_media_authority_changed('pull_source_changed');

CREATE OR REPLACE TRIGGER trg_native_source_media_authority
AFTER INSERT OR DELETE OR UPDATE OF source_spec, source_kind, placement_count, allowed_cluster_ids
ON commodore.stream_mist_sources
FOR EACH ROW EXECUTE FUNCTION commodore.live_stream_child_media_authority_changed('native_source_changed');

CREATE OR REPLACE TRIGGER trg_push_target_media_authority
AFTER INSERT OR DELETE OR UPDATE OF tenant_id, stream_id, platform, name, target_uri, is_enabled, video_choice
ON commodore.push_targets
FOR EACH ROW EXECUTE FUNCTION commodore.live_stream_child_media_authority_changed('push_target_changed');

CREATE OR REPLACE TRIGGER trg_stream_processing_media_authority
AFTER INSERT OR DELETE OR UPDATE OF processes_live, processes_dvr, processes_clip,
    processes_dvr_finalize, processes_vod
ON commodore.stream_processing_config
FOR EACH ROW EXECUTE FUNCTION commodore.live_stream_child_media_authority_changed('stream_processing_changed');

-- One obligation for the tenant's objects, not one per stream: the worker that
-- takes it refreshes only the objects cells still hold.
CREATE OR REPLACE FUNCTION commodore.tenant_processing_media_authority_changed()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    affected_tenant UUID;
BEGIN
    affected_tenant := CASE WHEN TG_OP = 'DELETE' THEN OLD.tenant_id ELSE NEW.tenant_id END;
    PERFORM commodore.enqueue_media_authority_obligation(
        'event', 'tenant_media_objects:' || affected_tenant::text, 'tenant_media_objects', affected_tenant,
        'tenant_media_objects:tenant_processing_changed', 'commodore', 'tenant_processing:' || affected_tenant::text,
        NOW(), NULL
    );
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END;
$$;

CREATE OR REPLACE TRIGGER trg_tenant_processing_media_authority
AFTER INSERT OR UPDATE OR DELETE ON commodore.tenant_processing_config
FOR EACH ROW EXECUTE FUNCTION commodore.tenant_processing_media_authority_changed();

CREATE OR REPLACE FUNCTION commodore.signing_key_media_authority_changed()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    affected_tenant UUID;
BEGIN
    affected_tenant := CASE WHEN TG_OP = 'DELETE' THEN OLD.tenant_id ELSE NEW.tenant_id END;
    PERFORM commodore.enqueue_media_authority_obligation(
        'event', 'tenant_media_objects:' || affected_tenant::text, 'tenant_media_objects', affected_tenant,
        'tenant_media_objects:signing_key_changed', 'commodore', 'signing_key:' || affected_tenant::text,
        NOW(), NULL
    );
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END;
$$;

CREATE OR REPLACE TRIGGER trg_signing_key_media_authority
AFTER INSERT OR DELETE OR UPDATE OF kid, public_key_pem, algorithm, status, revoked_at
ON commodore.signing_keys
FOR EACH ROW EXECUTE FUNCTION commodore.signing_key_media_authority_changed();

CREATE OR REPLACE FUNCTION commodore.enqueue_artifact_media_authority_refresh(
    p_artifact_id UUID,
    p_tenant_id UUID,
    p_kind TEXT,
    p_reason TEXT
) RETURNS VOID
LANGUAGE plpgsql
AS $$
BEGIN
    IF p_artifact_id IS NULL OR p_tenant_id IS NULL THEN
        RETURN;
    END IF;
    -- The target is the artifact authority, not the kind: a chapter and the VOD
    -- row that backs it name the same authority and must share one obligation.
    PERFORM commodore.enqueue_media_authority_obligation(
        'event', 'media_object:artifact:' || p_artifact_id::text, 'artifact', p_tenant_id,
        'media_object:' || p_kind || ':' || p_artifact_id::text || ':' || p_reason,
        'commodore', p_kind || ':' || p_artifact_id::text, NOW(), NULL
    );
END;
$$;

CREATE OR REPLACE FUNCTION commodore.artifact_media_authority_changed()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    artifact_id UUID;
    tenant_id UUID;
    old_authority JSONB;
    new_authority JSONB;
BEGIN
    IF current_setting('frameworks.suppress_media_authority_refresh', true) = 'on' THEN
        RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
    END IF;

    IF TG_OP = 'UPDATE' THEN
        old_authority := jsonb_build_object(
            'tenant_id', to_jsonb(OLD)->'tenant_id', 'user_id', to_jsonb(OLD)->'user_id',
            'stream_id', to_jsonb(OLD)->'stream_id', 'internal_name', to_jsonb(OLD)->'internal_name',
            'playback_id', to_jsonb(OLD)->'playback_id', 'origin_cluster_id', to_jsonb(OLD)->'origin_cluster_id',
            'requires_auth', to_jsonb(OLD)->'requires_auth', 'playback_policy', to_jsonb(OLD)->'playback_policy',
            'playback_webhook_secret_enc', to_jsonb(OLD)->'playback_webhook_secret_enc',
            'artifact_hash', COALESCE(to_jsonb(OLD)->'clip_hash', to_jsonb(OLD)->'dvr_hash', to_jsonb(OLD)->'vod_hash'),
            'origin_type', to_jsonb(OLD)->'origin_type'
        );
        new_authority := jsonb_build_object(
            'tenant_id', to_jsonb(NEW)->'tenant_id', 'user_id', to_jsonb(NEW)->'user_id',
            'stream_id', to_jsonb(NEW)->'stream_id', 'internal_name', to_jsonb(NEW)->'internal_name',
            'playback_id', to_jsonb(NEW)->'playback_id', 'origin_cluster_id', to_jsonb(NEW)->'origin_cluster_id',
            'requires_auth', to_jsonb(NEW)->'requires_auth', 'playback_policy', to_jsonb(NEW)->'playback_policy',
            'playback_webhook_secret_enc', to_jsonb(NEW)->'playback_webhook_secret_enc',
            'artifact_hash', COALESCE(to_jsonb(NEW)->'clip_hash', to_jsonb(NEW)->'dvr_hash', to_jsonb(NEW)->'vod_hash'),
            'origin_type', to_jsonb(NEW)->'origin_type'
        );
        IF old_authority = new_authority THEN
            RETURN NEW;
        END IF;
    END IF;
    artifact_id := CASE WHEN TG_OP = 'DELETE' THEN OLD.id ELSE NEW.id END;
    tenant_id := CASE WHEN TG_OP = 'DELETE' THEN OLD.tenant_id ELSE NEW.tenant_id END;
    PERFORM commodore.enqueue_artifact_media_authority_refresh(artifact_id, tenant_id, TG_ARGV[0], 'artifact_changed');
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END;
$$;

CREATE OR REPLACE TRIGGER trg_clip_media_authority
AFTER INSERT OR DELETE OR UPDATE OF tenant_id, user_id, stream_id, clip_hash, internal_name,
    playback_id, origin_cluster_id, requires_auth, playback_policy, playback_webhook_secret_enc
ON commodore.clips
FOR EACH ROW EXECUTE FUNCTION commodore.artifact_media_authority_changed('clip');

CREATE OR REPLACE TRIGGER trg_dvr_media_authority
AFTER INSERT OR DELETE OR UPDATE OF tenant_id, user_id, stream_id, dvr_hash, internal_name,
    playback_id, origin_cluster_id, requires_auth, playback_policy, playback_webhook_secret_enc
ON commodore.dvr_recordings
FOR EACH ROW EXECUTE FUNCTION commodore.artifact_media_authority_changed('dvr');

CREATE OR REPLACE TRIGGER trg_vod_media_authority
AFTER INSERT OR DELETE OR UPDATE OF tenant_id, user_id, stream_id, vod_hash, internal_name,
    playback_id, origin_cluster_id, origin_type, requires_auth, playback_policy, playback_webhook_secret_enc
ON commodore.vod_assets
FOR EACH ROW EXECUTE FUNCTION commodore.artifact_media_authority_changed('vod');

-- A rejected current delivery needs intervention only while it, or an older
-- copy this cell could still hold, can authorize a decision.
--
-- Every rejected delivery is first resolved to the versions its cell could
-- still hold, with one batched key lookup per table for the whole set, so only
-- the search for a copy is made per rejected current delivery. Looking each
-- table up per delivery costs YugabyteDB a storage round trip per table and row.
CREATE OR REPLACE VIEW commodore.media_authority_actionable_rejections AS
WITH rejected AS MATERIALIZED (
    SELECT delivery.authority_kind, delivery.authority_id, delivery.authority_version, delivery.cell_id,
           target.highest_targeted_version,
           CASE
               WHEN distribution.last_acknowledged_at > COALESCE(reset.reset_at, '-infinity'::timestamptz)
               THEN distribution.highest_acknowledged_version ELSE 0
           END AS lowest_held_version
    FROM commodore.media_authority_deliveries AS delivery
    LEFT JOIN commodore.media_authority_targets AS target
      ON target.authority_kind = delivery.authority_kind
     AND target.authority_id = delivery.authority_id
     AND target.cell_id = delivery.cell_id
    LEFT JOIN commodore.media_authority_distribution AS distribution
      ON distribution.authority_kind = delivery.authority_kind
     AND distribution.authority_id = delivery.authority_id
     AND distribution.cell_id = delivery.cell_id
    LEFT JOIN commodore.media_authority_cell_ack_resets AS reset
      ON reset.cell_id = delivery.cell_id
    WHERE delivery.status = 'rejected'
)
SELECT rejected.authority_kind, rejected.authority_id, rejected.authority_version, rejected.cell_id
FROM rejected
JOIN commodore.media_authority_current AS current
  ON current.authority_kind = rejected.authority_kind
 AND current.authority_id = rejected.authority_id
 AND current.authority_version = rejected.authority_version
WHERE EXISTS (
    SELECT 1 FROM commodore.media_authority_versions AS versions
    JOIN commodore.media_authority_deliveries AS copy USING (authority_kind, authority_id, authority_version)
    WHERE versions.authority_kind = rejected.authority_kind
      AND versions.authority_id = rejected.authority_id
      AND copy.cell_id = rejected.cell_id
      AND LEAST(versions.valid_until, copy.correction_until) > NOW()
      AND (versions.authority_version = rejected.authority_version OR (
          versions.authority_version <= rejected.highest_targeted_version
          AND versions.authority_version >= rejected.lowest_held_version))
);

CREATE INDEX IF NOT EXISTS idx_commodore_users_verification_token
    ON commodore.users(verification_token)
    WHERE verification_token IS NOT NULL AND verified = false;
-- A verified row keeps the hash of the link that verified it, so a repeated
-- click on that link reads as already verified instead of invalid.
CREATE INDEX IF NOT EXISTS idx_commodore_users_verified_verification_token
    ON commodore.users(verification_token)
    WHERE verification_token IS NOT NULL AND verified = true;

-- Gateway replicas backfill recent sign-outs across tenants by this column.
CREATE INDEX IF NOT EXISTS idx_commodore_users_sessions_revoked_at
    ON commodore.users(sessions_revoked_at ASC)
    WHERE sessions_revoked_at IS NOT NULL;

-- Private operator explanations are isolated from tenant-visible domain events.
CREATE TABLE IF NOT EXISTS commodore.operator_account_audit (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    actor_user_id TEXT NOT NULL,
    target_id TEXT NOT NULL,
    action TEXT NOT NULL,
    reason TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_operator_account_audit_tenant_time
ON commodore.operator_account_audit(tenant_id, created_at ASC, id ASC);

-- One tenant guard serializes account closure with user activation and creation.
-- Closure retry state persists independently of Quartermaster availability.
-- A suspended tenant keeps its users, wallets and API tokens; suspended_at alone
-- decides whether the tenant's access is refused.
CREATE TABLE IF NOT EXISTS commodore.tenant_account_states (
    tenant_id UUID PRIMARY KEY,
    closed_at TIMESTAMPTZ,
    reason TEXT NOT NULL DEFAULT '',
    closed_by TEXT NOT NULL DEFAULT '',
    quartermaster_closed_at TIMESTAMPTZ,
    closure_attempted_at TIMESTAMPTZ,
    closure_retry_after TIMESTAMPTZ,
    closure_error TEXT,
    closure_failures INTEGER NOT NULL DEFAULT 0,
    suspended_at TIMESTAMPTZ,
    suspended_by TEXT,
    suspension_reason TEXT,
    -- suspension_revision numbers the changes of suspended_at. Quartermaster has
    -- the current state once quartermaster_suspension_revision equals it, so a
    -- suspension recorded without a delivery is pending.
    suspension_revision BIGINT NOT NULL DEFAULT 1,
    quartermaster_suspension_revision BIGINT NOT NULL DEFAULT 0,
    suspension_sync_attempted_at TIMESTAMPTZ,
    suspension_sync_retry_after TIMESTAMPTZ,
    suspension_sync_failures INTEGER NOT NULL DEFAULT 0,
    suspension_sync_error TEXT
);
CREATE OR REPLACE FUNCTION commodore.guard_active_tenant_user()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE closed TIMESTAMPTZ;
BEGIN
    -- Hold the tenant guard row through commit so closure and user writes serialize.
    INSERT INTO commodore.tenant_account_states(tenant_id)
    VALUES(NEW.tenant_id) ON CONFLICT (tenant_id) DO NOTHING;
    SELECT closed_at INTO closed FROM commodore.tenant_account_states
    WHERE tenant_id=NEW.tenant_id FOR UPDATE;
    IF COALESCE(NEW.is_active, false) AND closed IS NOT NULL THEN
        RAISE EXCEPTION 'tenant account is permanently closed' USING ERRCODE = '23514', CONSTRAINT = 'tenant_account_closed';
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_guard_active_tenant_user
BEFORE INSERT OR UPDATE OF is_active, tenant_id ON commodore.users
FOR EACH ROW EXECUTE FUNCTION commodore.guard_active_tenant_user();

CREATE INDEX IF NOT EXISTS idx_tenant_account_states_closures_pending
ON commodore.tenant_account_states(closure_attempted_at ASC NULLS FIRST, closed_at ASC, tenant_id)
WHERE closed_at IS NOT NULL AND quartermaster_closed_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_tenant_account_states_closure_failures
ON commodore.tenant_account_states(closure_failures ASC, tenant_id ASC)
WHERE quartermaster_closed_at IS NULL AND closure_error IS NOT NULL;

-- Holds the suspension changes Quartermaster has not confirmed.
CREATE INDEX IF NOT EXISTS idx_tenant_account_states_suspension_pending
    ON commodore.tenant_account_states(suspension_sync_attempted_at ASC NULLS FIRST, tenant_id ASC)
    WHERE quartermaster_suspension_revision < suspension_revision AND (suspended_at IS NOT NULL OR suspension_revision > 1);

-- One request to erase a closed account. The row stays after the erasure as its
-- record: it names the tenant only by ID, and the reference must identify the
-- request without naming the person.
CREATE TABLE IF NOT EXISTS commodore.account_erasures (
    tenant_id UUID PRIMARY KEY,
    id UUID NOT NULL DEFAULT gen_random_uuid(),
    state TEXT NOT NULL DEFAULT 'requested'
        CONSTRAINT ck_account_erasures_state CHECK (state IN ('requested', 'erasing', 'completed')),
    reference TEXT NOT NULL
        CONSTRAINT ck_account_erasures_reference CHECK (length(btrim(reference)) BETWEEN 1 AND 128)
        CONSTRAINT ck_account_erasures_reference_address CHECK (position('@' in reference) = 0),
    verification_method TEXT NOT NULL
        CONSTRAINT ck_account_erasures_verification CHECK (length(btrim(verification_method)) BETWEEN 1 AND 128),
    requested_by TEXT NOT NULL,
    requested_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Every media cell that can hold something of the account, read before the
    -- erasure deletes the rows that name them.
    media_cells TEXT[] NOT NULL DEFAULT '{}',
    -- Decisions about abuse that an operator settled for this erasure, and what an
    -- operator confirmed by the name of a service below: one object with blocker,
    -- reason, settled_by and settled_at for each. superseded_at ends a
    -- confirmation when the account is erased again.
    settled_blockers JSONB NOT NULL DEFAULT '[]'
        CONSTRAINT ck_account_erasures_settled CHECK (jsonb_typeof(settled_blockers) = 'array'),
    started_at TIMESTAMPTZ,
    -- When a service last erased rows of the account or finished.
    progressed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ,
    -- From when consumers refuse events of the account. Set when every service
    -- has erased it; the recount waits until each consumer had time to read it.
    fenced_at TIMESTAMPTZ,
    -- When and by whom the account was last erased again.
    repeated_at TIMESTAMPTZ,
    repeated_by TEXT,
    CONSTRAINT ck_account_erasures_progress CHECK (
        (state = 'requested' AND started_at IS NULL AND completed_at IS NULL)
        OR (state = 'erasing' AND started_at IS NOT NULL AND completed_at IS NULL)
        OR (state = 'completed' AND started_at IS NOT NULL AND completed_at IS NOT NULL)
    )
);

-- The result of one erasure in one service. A service that runs once per cell
-- has one row per cell; cell_id is empty for the others.
CREATE TABLE IF NOT EXISTS commodore.account_erasure_services (
    tenant_id UUID NOT NULL REFERENCES commodore.account_erasures(tenant_id),
    service TEXT NOT NULL CONSTRAINT ck_account_erasure_services_service CHECK (btrim(service) <> ''),
    cell_id TEXT NOT NULL DEFAULT '',
    -- A service starts when every service of a lower stage has completed.
    stage SMALLINT NOT NULL,
    state TEXT NOT NULL DEFAULT 'pending'
        CONSTRAINT ck_account_erasure_services_state CHECK (state IN ('pending', 'waiting', 'completed')),
    rows_deleted BIGINT NOT NULL DEFAULT 0,
    rows_anonymised BIGINT NOT NULL DEFAULT 0,
    -- What the last recount still found to erase; NULL before the first one.
    rows_remaining BIGINT,
    rows_kept BIGINT NOT NULL DEFAULT 0,
    -- The latest end date of the kept rows; NULL when all of them are kept
    -- without an end.
    kept_until TIMESTAMPTZ,
    attempted_at TIMESTAMPTZ,
    retry_after TIMESTAMPTZ,
    failures INTEGER NOT NULL DEFAULT 0,
    last_error TEXT,
    -- What the service waits for, while its state is waiting.
    waiting_for TEXT,
    -- What was written off, because nobody can confirm any more that it is
    -- deleted. Stays after the service completed.
    unconfirmed TEXT,
    -- What an outside system must keep or gives no way to delete.
    kept_outside TEXT,
    -- The outside system is not in use here, so it holds nothing of the account.
    not_applicable BOOLEAN NOT NULL DEFAULT false,
    -- Only a person can confirm that nothing is left. The request then stays open
    -- until settled_blockers names the service.
    needs_confirmation BOOLEAN NOT NULL DEFAULT false,
    -- Where the service continues; empty for its first table.
    resume_at TEXT NOT NULL DEFAULT '',
    -- When the first of the kept rows can be deleted, also after the request
    -- was completed.
    kept_next TIMESTAMPTZ,
    -- When a completed request asks the service once more, because a consumer with
    -- an old list of erased accounts, or one that reads old events again, can
    -- store something of the account later.
    recheck_at TIMESTAMPTZ,
    -- Set from the recheck that found something until one that finds nothing.
    found_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, service, cell_id),
    CONSTRAINT ck_account_erasure_services_counts CHECK (
        rows_deleted >= 0 AND rows_anonymised >= 0 AND rows_kept >= 0 AND failures >= 0
        AND (rows_kept > 0 OR kept_until IS NULL)
        AND (kept_until IS NOT NULL OR kept_next IS NULL)
        AND (state <> 'completed' OR COALESCE(rows_remaining = 0, false))
    ),
    CONSTRAINT ck_account_erasure_services_completed CHECK ((state = 'completed') = (completed_at IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS idx_account_erasure_services_pending
    ON commodore.account_erasure_services(attempted_at ASC NULLS FIRST, tenant_id ASC, service ASC, cell_id ASC)
    WHERE state <> 'completed';
-- Kept rows are deleted when their date passes, also in a completed request.
CREATE INDEX IF NOT EXISTS idx_account_erasure_services_kept
    ON commodore.account_erasure_services(kept_next ASC, tenant_id ASC, service ASC, cell_id ASC)
    WHERE state = 'completed' AND kept_next IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_account_erasure_services_recheck
    ON commodore.account_erasure_services(recheck_at ASC, tenant_id ASC, service ASC, cell_id ASC)
    WHERE recheck_at IS NOT NULL;

-- Cells an operator recorded as permanently removed. A session stop that cannot
-- reach a retired cell counts as delivered there; a retired cell that answers
-- still receives the stop.
CREATE TABLE IF NOT EXISTS commodore.retired_ingest_cells (
    cell_id TEXT PRIMARY KEY CHECK (btrim(cell_id) <> ''),
    retired_by TEXT NOT NULL,
    reason TEXT NOT NULL CHECK (btrim(reason) <> ''),
    retired_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- A lease's node execution survives a lost reply before cell-side preparation.
ALTER TABLE commodore.streams ADD COLUMN IF NOT EXISTS active_ingest_node_id VARCHAR(100);
ALTER TABLE commodore.streams ADD COLUMN IF NOT EXISTS active_ingest_control_cell_id VARCHAR(255);
CREATE INDEX IF NOT EXISTS idx_publisher_lease_execution ON commodore.streams
    (active_ingest_control_cell_id, active_ingest_node_id, active_ingest_claim_id)
    WHERE active_ingest_claim_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS commodore.publisher_lease_abandonments (
    control_cell_id VARCHAR(255) NOT NULL CHECK (btrim(control_cell_id) <> ''),
    node_id VARCHAR(100) NOT NULL CHECK (btrim(node_id) <> ''),
    execution_token VARCHAR(64) NOT NULL CHECK (btrim(execution_token) <> ''),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (control_cell_id, node_id, execution_token)
);
CREATE INDEX IF NOT EXISTS idx_publisher_lease_abandonments_created_range
    ON commodore.publisher_lease_abandonments(created_at ASC);

-- The counter survives release and is serialized by the existing stream row.
ALTER TABLE commodore.streams ADD COLUMN IF NOT EXISTS publisher_lease_epoch BIGINT NOT NULL DEFAULT 0;
ALTER TABLE commodore.streams DROP CONSTRAINT IF EXISTS chk_stream_publisher_lease_epoch;
ALTER TABLE commodore.streams ADD CONSTRAINT chk_stream_publisher_lease_epoch CHECK (publisher_lease_epoch >= 0);

CREATE OR REPLACE FUNCTION commodore.streams_fence_publisher_lease()
RETURNS TRIGGER LANGUAGE plpgsql SET search_path = pg_catalog, commodore AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        NEW.publisher_lease_epoch := 0;
        IF NULLIF(NEW.active_ingest_cluster_id, '') IS NOT NULL
           AND NULLIF(NEW.active_ingest_claim_id, '') IS NOT NULL THEN
            NEW.publisher_lease_epoch := 1;
        END IF;
    ELSE
        NEW.publisher_lease_epoch := OLD.publisher_lease_epoch;
        IF NULLIF(NEW.active_ingest_cluster_id, '') IS NOT NULL
           AND NULLIF(NEW.active_ingest_claim_id, '') IS NOT NULL
           AND (OLD.publisher_lease_epoch = 0 OR
                ROW(NEW.active_ingest_cluster_id, NEW.active_ingest_claim_id, NEW.active_ingest_node_id, NEW.active_ingest_control_cell_id)
                IS DISTINCT FROM
                ROW(OLD.active_ingest_cluster_id, OLD.active_ingest_claim_id, OLD.active_ingest_node_id, OLD.active_ingest_control_cell_id)) THEN
            NEW.publisher_lease_epoch := OLD.publisher_lease_epoch + 1;
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_streams_publisher_lease_epoch ON commodore.streams;
CREATE TRIGGER trg_streams_publisher_lease_epoch
BEFORE INSERT OR UPDATE OF active_ingest_cluster_id, active_ingest_claim_id,
    active_ingest_node_id, active_ingest_control_cell_id, publisher_lease_epoch
ON commodore.streams FOR EACH ROW EXECUTE FUNCTION commodore.streams_fence_publisher_lease();

-- The latest holder of each elected job's lease: who it is, when it last
-- recorded that it holds the lease and when it last finished work. Every
-- replica reads the table to export the job's leader and progress, so the job
-- stays observable when its leader cannot be scraped (pkg/electedjob). Times
-- are the database clock's. One row per job of this service, no tenant data.
CREATE TABLE IF NOT EXISTS commodore.elected_jobs (
    job_name VARCHAR(128) PRIMARY KEY,
    holder VARCHAR(255) NOT NULL,
    heartbeat_at TIMESTAMPTZ NOT NULL,
    progress_at TIMESTAMPTZ
);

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

-- A stream's and a tenant's transcode ladder, by name from the purser tier
-- catalog. Empty (stream) or NULL (tenant) inherits the next level: stream,
-- then tenant, then the tier default. The ladder decides the stream's process
-- config, so a stream's ladder change refreshes its media authority like
-- live_video_abr; tenant_processing_config already refreshes its tenant's
-- objects on any change.
ALTER TABLE commodore.streams
    ADD COLUMN IF NOT EXISTS transcode_ladder VARCHAR(64) NOT NULL DEFAULT '';

ALTER TABLE commodore.tenant_processing_config
    ADD COLUMN IF NOT EXISTS transcode_ladder VARCHAR(64);

CREATE OR REPLACE FUNCTION commodore.live_stream_media_authority_changed()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    stream_id UUID;
    tenant_id UUID;
BEGIN
    IF current_setting('frameworks.suppress_media_authority_refresh', true) = 'on' THEN
        RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
    END IF;

    IF TG_OP = 'UPDATE'
       AND OLD.tenant_id IS NOT DISTINCT FROM NEW.tenant_id
       AND OLD.user_id IS NOT DISTINCT FROM NEW.user_id
       AND OLD.internal_name IS NOT DISTINCT FROM NEW.internal_name
       AND OLD.playback_id IS NOT DISTINCT FROM NEW.playback_id
       AND OLD.stream_key IS NOT DISTINCT FROM NEW.stream_key
       AND OLD.ingest_mode IS NOT DISTINCT FROM NEW.ingest_mode
       AND OLD.live_video_abr IS NOT DISTINCT FROM NEW.live_video_abr
       AND OLD.transcode_ladder IS NOT DISTINCT FROM NEW.transcode_ladder
       AND OLD.always_on IS NOT DISTINCT FROM NEW.always_on
       AND OLD.is_recording_enabled IS NOT DISTINCT FROM NEW.is_recording_enabled
       AND OLD.dvr_chapter_mode IS NOT DISTINCT FROM NEW.dvr_chapter_mode
       AND OLD.dvr_chapter_interval_seconds IS NOT DISTINCT FROM NEW.dvr_chapter_interval_seconds
       AND OLD.requires_auth IS NOT DISTINCT FROM NEW.requires_auth
       AND OLD.playback_policy IS NOT DISTINCT FROM NEW.playback_policy
       AND OLD.playback_webhook_secret_enc IS NOT DISTINCT FROM NEW.playback_webhook_secret_enc
       -- The authority carries the effective origin, not the claim: an ingest
       -- starting or stopping on the cluster the stream last ingested on
       -- changes nothing a cell holds.
       AND COALESCE(NULLIF(OLD.active_ingest_cluster_id, ''), NULLIF(OLD.last_ingest_cluster_id, ''))
           IS NOT DISTINCT FROM COALESCE(NULLIF(NEW.active_ingest_cluster_id, ''), NULLIF(NEW.last_ingest_cluster_id, ''))
       AND OLD.deleted_at IS NOT DISTINCT FROM NEW.deleted_at THEN
        RETURN NEW;
    END IF;
    stream_id := CASE WHEN TG_OP = 'DELETE' THEN OLD.id ELSE NEW.id END;
    tenant_id := CASE WHEN TG_OP = 'DELETE' THEN OLD.tenant_id ELSE NEW.tenant_id END;
    PERFORM commodore.enqueue_live_stream_media_authority_refresh(stream_id, tenant_id, 'stream_changed');
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END;
$$;

DROP TRIGGER IF EXISTS trg_live_stream_media_authority ON commodore.streams;
CREATE TRIGGER trg_live_stream_media_authority
AFTER INSERT OR DELETE OR UPDATE OF tenant_id, user_id, internal_name, playback_id, stream_key,
    ingest_mode, live_video_abr, transcode_ladder, always_on, is_recording_enabled, dvr_chapter_mode, dvr_chapter_interval_seconds,
    requires_auth, playback_policy,
    playback_webhook_secret_enc, active_ingest_cluster_id, last_ingest_cluster_id, deleted_at
ON commodore.streams
FOR EACH ROW EXECUTE FUNCTION commodore.live_stream_media_authority_changed();

ALTER TABLE commodore.vod_assets
    ADD COLUMN IF NOT EXISTS transcode_ladder VARCHAR(64) NOT NULL DEFAULT '';

ALTER TABLE commodore.tenant_media_retention_policies
    ADD COLUMN IF NOT EXISTS keep_vod_originals BOOLEAN;
ALTER TABLE commodore.vod_assets
    ADD COLUMN IF NOT EXISTS original_size_bytes BIGINT;

CREATE TABLE IF NOT EXISTS commodore.vod_original_download_limits (
    tenant_id UUID PRIMARY KEY,
    next_grant_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_commodore_dvr_stream_history
    ON commodore.dvr_recordings(tenant_id,stream_id,created_at DESC,id DESC) WHERE stream_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_commodore_clips_stream_history
    ON commodore.clips(tenant_id,stream_id,created_at DESC,id DESC) WHERE stream_id IS NOT NULL;

ALTER TABLE commodore.clips ADD COLUMN IF NOT EXISTS processing_wait_reason TEXT;
ALTER TABLE commodore.vod_assets ADD COLUMN IF NOT EXISTS processing_wait_reason TEXT;
ALTER TABLE commodore.dvr_recordings ADD COLUMN IF NOT EXISTS processing_wait_reason TEXT;

-- Platform blocklist: identifiers an operator refuses across every tenant.
-- (entry_type, value) is unique; value is the canonical form pkg/blocklist
-- writes. expires_at NULL never expires.
CREATE TABLE IF NOT EXISTS commodore.platform_blocklist (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    entry_type TEXT NOT NULL CONSTRAINT ck_platform_blocklist_type CHECK (entry_type IN (
        'publisher_cidr', 'signup_cidr', 'email_domain', 'email', 'wallet_address',
        'card_fingerprint', 'target_host', 'referrer_host')),
    value TEXT NOT NULL CONSTRAINT ck_platform_blocklist_value CHECK (length(btrim(value)) BETWEEN 1 AND 320),
    reason TEXT NOT NULL CONSTRAINT ck_platform_blocklist_reason CHECK (length(btrim(reason)) BETWEEN 1 AND 1024),
    created_by TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ,
    source_tenant_id UUID,
    -- abuse: an operator decided it. closure: closing the account placed it, so
    -- the same wallet cannot sign up again. Read it through blocklist_cause.
    cause TEXT CONSTRAINT ck_platform_blocklist_cause CHECK (cause IN ('abuse', 'closure')),
    CONSTRAINT uq_platform_blocklist_entry UNIQUE (entry_type, value)
);

-- How often each blocklist entry refused something. Services count in memory
-- and add their totals in batches. An entry without a row never refused.
CREATE TABLE IF NOT EXISTS commodore.platform_blocklist_hits (
    entry_id UUID PRIMARY KEY REFERENCES commodore.platform_blocklist(id) ON DELETE CASCADE,
    hit_count BIGINT NOT NULL CONSTRAINT ck_platform_blocklist_hits_count CHECK (hit_count > 0),
    last_hit_at TIMESTAMPTZ NOT NULL
);

-- Read-only credentials an operator hands to an external watcher. A row names
-- one scope, always expires, and is kept after revocation as the record of who
-- created and revoked it. Only the SHA-256 hash of a token is stored.
CREATE TABLE IF NOT EXISTS commodore.operator_read_tokens (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    token_hash TEXT NOT NULL CONSTRAINT uq_operator_read_tokens_hash UNIQUE,
    token_prefix TEXT NOT NULL,
    name TEXT NOT NULL,
    scope TEXT NOT NULL CONSTRAINT ck_operator_read_tokens_scope CHECK (scope IN ('activity:read')),
    created_by UUID NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ,
    revoked_by TEXT,
    last_used_at TIMESTAMPTZ
);

-- Every add, change and removal of a blocklist entry, append-only.
CREATE TABLE IF NOT EXISTS commodore.platform_blocklist_audit (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    entry_id UUID NOT NULL,
    entry_type TEXT NOT NULL,
    value TEXT NOT NULL,
    action TEXT NOT NULL CONSTRAINT ck_platform_blocklist_audit_action CHECK (action IN ('added', 'updated', 'removed')),
    actor TEXT NOT NULL,
    reason TEXT NOT NULL,
    expires_at TIMESTAMPTZ,
    source_tenant_id UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    cause TEXT CONSTRAINT ck_platform_blocklist_audit_cause CHECK (cause IN ('abuse', 'closure'))
);
CREATE INDEX IF NOT EXISTS idx_platform_blocklist_audit_time
    ON commodore.platform_blocklist_audit(created_at ASC, id ASC);

-- Reports whether this transaction erases the tenant: the eraser names it in a
-- transaction-local setting, and the account has an erasure request.
CREATE OR REPLACE FUNCTION commodore.erasing_tenant(p_tenant_id UUID)
RETURNS BOOLEAN LANGUAGE plpgsql STABLE AS $$
BEGIN
    IF COALESCE(current_setting('frameworks.erasing_tenant', true), '') <> p_tenant_id::text THEN
        RETURN false;
    END IF;
    RETURN EXISTS (SELECT 1 FROM commodore.account_erasures WHERE tenant_id = p_tenant_id);
END;
$$;

-- Why an identifier is blocked. An entry without a recorded cause comes from a
-- release that did not write one; closing an account then marked its reason.
CREATE OR REPLACE FUNCTION commodore.blocklist_cause(p_cause TEXT, p_entry_type TEXT, p_reason TEXT)
RETURNS TEXT LANGUAGE sql IMMUTABLE AS $$
    SELECT COALESCE(p_cause, CASE WHEN p_entry_type = 'wallet_address' AND p_reason LIKE 'account closed: %' THEN 'closure' ELSE 'abuse' END);
$$;

CREATE OR REPLACE FUNCTION commodore.reject_platform_blocklist_audit_mutation()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    -- The history of a block that ended goes with the account it came from, and so
    -- does the history of a block that closing the account placed.
    IF TG_OP = 'DELETE' AND (OLD.expires_at <= NOW() OR commodore.blocklist_cause(OLD.cause, OLD.entry_type, OLD.reason) = 'closure') AND commodore.erasing_tenant(OLD.source_tenant_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'platform blocklist audit is append-only' USING ERRCODE = '23514';
END;
$$;
DROP TRIGGER IF EXISTS platform_blocklist_audit_append_only ON commodore.platform_blocklist_audit;
CREATE TRIGGER platform_blocklist_audit_append_only
    BEFORE UPDATE OR DELETE ON commodore.platform_blocklist_audit
    FOR EACH ROW EXECUTE FUNCTION commodore.reject_platform_blocklist_audit_mutation();

-- A named set of networks that may not create accounts, replaced as a whole by
-- an operator. Every list expires, so a list nobody refreshes stops refusing
-- sign-ups. Sign-in, API access and playback never read it.
CREATE TABLE IF NOT EXISTS commodore.signup_network_lists (
    id UUID NOT NULL DEFAULT gen_random_uuid(),
    name TEXT PRIMARY KEY CONSTRAINT ck_signup_network_lists_name CHECK (name ~ '^[a-z0-9][a-z0-9-]{0,62}$'),
    networks TEXT[] NOT NULL CONSTRAINT ck_signup_network_lists_networks CHECK (cardinality(networks) BETWEEN 1 AND 20000),
    reason TEXT NOT NULL CONSTRAINT ck_signup_network_lists_reason CHECK (length(btrim(reason)) BETWEEN 1 AND 1024),
    updated_by TEXT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL
);

-- How many wallet accounts a client network may still create. full_at is when
-- its whole budget is available again; a network without a row, or with
-- full_at in the past, has all of it. network is an IPv4 address, an IPv6 /64,
-- or 'unknown'. Signing in with an existing wallet never reads it.
CREATE TABLE IF NOT EXISTS commodore.wallet_signup_budgets (
    network TEXT PRIMARY KEY,
    full_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_wallet_signup_budgets_full_at ON commodore.wallet_signup_budgets (full_at ASC);

-- An operator's pause of new accounts, one row per sign-up method. A pause
-- always expires. Sign-in, linking, API access and playback never read it.
CREATE TABLE IF NOT EXISTS commodore.signup_pauses (
    id UUID NOT NULL DEFAULT gen_random_uuid(),
    method TEXT PRIMARY KEY CONSTRAINT ck_signup_pauses_method CHECK (method IN ('wallet', 'email')),
    reason TEXT NOT NULL CONSTRAINT ck_signup_pauses_reason CHECK (length(btrim(reason)) BETWEEN 1 AND 1024),
    paused_by TEXT NOT NULL,
    paused_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL
);

-- Tenants an operator observes. Nothing enforces or shows a watch to the
-- tenant; every change is audited in operator_account_audit.
CREATE TABLE IF NOT EXISTS commodore.tenant_watches (
    tenant_id UUID PRIMARY KEY,
    reason TEXT NOT NULL CONSTRAINT ck_tenant_watches_reason CHECK (length(btrim(reason)) BETWEEN 1 AND 1024),
    added_by TEXT NOT NULL,
    added_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL
);

-- A stream an operator refused without suspending its tenant. The stream's
-- signed authority is compiled inactive while a row exists, so ingest and
-- playback are refused on every cell.
CREATE TABLE IF NOT EXISTS commodore.stream_operator_blocks (
    stream_id UUID PRIMARY KEY REFERENCES commodore.streams(id) ON DELETE CASCADE,
    tenant_id UUID NOT NULL,
    reason TEXT NOT NULL CONSTRAINT ck_stream_operator_blocks_reason CHECK (length(btrim(reason)) BETWEEN 1 AND 1024),
    blocked_by TEXT NOT NULL,
    blocked_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Chandler's withheld-asset read starts from suspended tenants.
CREATE INDEX IF NOT EXISTS idx_tenant_account_states_suspended
    ON commodore.tenant_account_states(tenant_id)
    WHERE suspended_at IS NOT NULL;
