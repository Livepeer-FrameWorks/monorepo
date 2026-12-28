CREATE SCHEMA IF NOT EXISTS navigator;

CREATE TABLE IF NOT EXISTS navigator.certificates (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID, -- Optional: NULL for platform certificates, set for tenant subdomains (platform-managed)
    domain TEXT NOT NULL,
    cert_pem TEXT NOT NULL,
    key_pem TEXT NOT NULL, -- AES-256-GCM encrypted via pkg/crypto.FieldEncryptor (enc:v1: prefix)
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ DEFAULT NOW(),
    updated_at TIMESTAMPTZ DEFAULT NOW(),
    -- Tracks which CA issued the cert ('letsencrypt' | 'google-trust').
    -- Renewals must hit the same CA the cert was originally issued under.
    issuer_ca TEXT NOT NULL DEFAULT 'letsencrypt',
    -- Unique constraint: same domain can exist for different tenants (or platform-wide if tenant_id is NULL)
    CONSTRAINT idx_certificates_tenant_domain UNIQUE (tenant_id, domain)
);

-- Idempotent: add issuer_ca for environments where the table existed
-- before this column.
ALTER TABLE navigator.certificates
    ADD COLUMN IF NOT EXISTS issuer_ca TEXT NOT NULL DEFAULT 'letsencrypt';

-- Index for efficient tenant lookups
CREATE INDEX IF NOT EXISTS idx_certificates_tenant ON navigator.certificates(tenant_id);
-- Ensure platform-wide certs are unique (NULL tenant_id does not enforce uniqueness)
CREATE UNIQUE INDEX IF NOT EXISTS idx_certificates_platform_domain
    ON navigator.certificates(domain)
    WHERE tenant_id IS NULL;

CREATE TABLE IF NOT EXISTS navigator.acme_accounts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID, -- Optional: NULL for platform accounts, set for tenant-specific ACME accounts
    email TEXT NOT NULL,
    registration_json TEXT NOT NULL, -- Serialized ACME registration (CA-specific account URL)
    private_key_pem TEXT NOT NULL, -- AES-256-GCM encrypted via pkg/crypto.FieldEncryptor (enc:v1: prefix)
    created_at TIMESTAMPTZ DEFAULT NOW(),
    ca TEXT NOT NULL DEFAULT 'letsencrypt',
    CONSTRAINT idx_acme_accounts_tenant_email_ca UNIQUE (tenant_id, email, ca)
);

-- Per-(tenant, email, ca) uniqueness. ACME registrations are CA-specific;
-- the registration JWS binds an account key to one directory URL, so
-- reusing a letsencrypt registration JSON against the google-trust
-- directory will fail. Renewals must reuse the same account at the
-- same CA. See logic/cert.go getOrCreateUser.
ALTER TABLE navigator.acme_accounts
    ADD COLUMN IF NOT EXISTS ca TEXT NOT NULL DEFAULT 'letsencrypt';

-- Index for efficient tenant lookups
CREATE INDEX IF NOT EXISTS idx_acme_accounts_tenant ON navigator.acme_accounts(tenant_id);
-- Ensure platform-wide ACME accounts are unique per (email, ca)
CREATE UNIQUE INDEX IF NOT EXISTS idx_acme_accounts_platform_email_ca
    ON navigator.acme_accounts(email, ca)
    WHERE tenant_id IS NULL;

CREATE TABLE IF NOT EXISTS navigator.tls_bundles (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    bundle_id TEXT NOT NULL UNIQUE,
    domains JSONB NOT NULL DEFAULT '[]'::jsonb,
    cert_pem TEXT NOT NULL,
    key_pem TEXT NOT NULL, -- AES-256-GCM encrypted via pkg/crypto.FieldEncryptor (enc:v1: prefix)
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ DEFAULT NOW(),
    updated_at TIMESTAMPTZ DEFAULT NOW(),
    issuer_ca TEXT NOT NULL DEFAULT 'letsencrypt',
    -- Opaque content identity echoed through ConfigSeed apply ACKs. DNS
    -- eligibility is fenced to the exact certificate revision an edge loaded.
    version TEXT NOT NULL DEFAULT ''
);

-- Idempotent column add for environments that pre-date per-CA renewal pinning.
ALTER TABLE navigator.tls_bundles
    ADD COLUMN IF NOT EXISTS issuer_ca TEXT NOT NULL DEFAULT 'letsencrypt';

CREATE INDEX IF NOT EXISTS idx_tls_bundles_expires_at_range ON navigator.tls_bundles(expires_at ASC);

-- Certificates that a newer one replaced. The certificate and its key are kept
-- until revocation or expiry, because revoking for keyCompromise is signed with
-- the certificate's own key.
CREATE TABLE IF NOT EXISTS navigator.superseded_certificates (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    subject_kind TEXT NOT NULL CHECK (subject_kind IN ('certificate', 'tls_bundle')),
    subject TEXT NOT NULL, -- domain of a certificate, bundle_id of a TLS bundle
    tenant_id UUID, -- set only for a tenant's certificate row; a tenant bundle is named by its subject
    domains JSONB NOT NULL DEFAULT '[]'::jsonb,
    cert_pem TEXT NOT NULL,
    key_pem TEXT NOT NULL, -- encrypted like tls_bundles.key_pem; emptied once the certificate is revoked
    expires_at TIMESTAMPTZ NOT NULL,
    issuer_ca TEXT NOT NULL,
    superseded_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_superseded_certificates_subject
    ON navigator.superseded_certificates(subject_kind, subject);

-- Cross-replica ACME issuance lease. The lease is deliberately time-bounded:
-- a crashed Navigator cannot strand renewal, and no database connection or
-- transaction is held across the external ACME operation.
CREATE TABLE IF NOT EXISTS navigator.certificate_issuance_leases (
    lease_key TEXT PRIMARY KEY,
    lease_owner TEXT NOT NULL,
    lease_until TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- When the next certificate order may be placed after a failed one. The key
-- names the exact set of domains, or a CA account whose order limit is
-- reached. Every replica reads it, so a restart does not order again early.
CREATE TABLE IF NOT EXISTS navigator.certificate_order_retries (
    order_key TEXT PRIMARY KEY,
    failures INTEGER NOT NULL DEFAULT 0
        CONSTRAINT ck_navigator_certificate_order_retries_failures CHECK (failures >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS navigator.internal_ca (
    role TEXT PRIMARY KEY,
    cert_pem TEXT NOT NULL,
    key_pem TEXT,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ DEFAULT NOW(),
    updated_at TIMESTAMPTZ DEFAULT NOW(),
    CONSTRAINT chk_internal_ca_role CHECK (role IN ('root_cert_only', 'intermediate'))
);

CREATE TABLE IF NOT EXISTS navigator.internal_certificates (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    node_id TEXT NOT NULL,
    cluster_id TEXT NOT NULL,
    service_type TEXT NOT NULL,
    cert_pem TEXT NOT NULL,
    key_pem TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ DEFAULT NOW(),
    updated_at TIMESTAMPTZ DEFAULT NOW(),
    CONSTRAINT uq_internal_certificates_node_service UNIQUE (node_id, service_type)
);

CREATE INDEX IF NOT EXISTS idx_internal_certificates_expires_at_range ON navigator.internal_certificates(expires_at ASC);

-- Tenant alias intent. Quartermaster signals via Navigator.EnsureTenantAlias
-- on paid tier activation; Navigator persists the row and works the alias
-- asynchronously (ACME issuance + DNS publish).
CREATE TABLE IF NOT EXISTS navigator.tenant_aliases (
    tenant_id UUID PRIMARY KEY,
    -- Subdomain label inside the tenant-alias zone (e.g. "acme" → acme.cdn.frameworks.network)
    subdomain TEXT NOT NULL,
    -- Lifecycle: cert_issuing | cert_issued | cert_failed | tearing_down
    status TEXT NOT NULL DEFAULT 'cert_issuing',
    -- Monotonic intent generation. Rename, teardown, and reactivation advance
    -- it so delayed ACME completions cannot cross an a→b→a ABA transition.
    authority_version BIGINT NOT NULL DEFAULT 1
        CONSTRAINT ck_navigator_tenant_alias_authority_version CHECK (authority_version > 0),
    cert_issued_at TIMESTAMPTZ,
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_tenant_aliases_subdomain UNIQUE (subdomain)
);

CREATE INDEX IF NOT EXISTS idx_tenant_aliases_status ON navigator.tenant_aliases(status);

-- Quartermaster-owned tenant/cluster alias authority. Edge ConfigSeed ACKs are
-- observations beneath this projection and can never create authority. The
-- per-tenant alias-outbox sequence orders grants and revocations across retries
-- and replicas; revoked rows are durable tombstones until a newer grant lands.
CREATE TABLE IF NOT EXISTS navigator.tenant_alias_cluster_authority (
    tenant_id UUID NOT NULL
        REFERENCES navigator.tenant_aliases(tenant_id) ON DELETE CASCADE,
    cluster_id TEXT NOT NULL,
    state TEXT NOT NULL
        CONSTRAINT ck_navigator_tenant_alias_cluster_authority_state
        CHECK (state IN ('active', 'revoked')),
    authority_sequence BIGINT NOT NULL DEFAULT 0
        CONSTRAINT ck_navigator_tenant_alias_cluster_authority_sequence
        CHECK (authority_sequence >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, cluster_id)
);

-- Retired alias labels awaiting Bunny record cleanup. tenant_aliases is
-- keyed by tenant_id and overwrites subdomain in place on a rename, so it
-- has no memory of the old label. Quartermaster enqueues a retirement via
-- Navigator.RemoveTenantAliasSubdomain for the old label; the alias worker
-- clears that label's apex + per-service records and deletes the row.
-- requested_at lets the worker drop a stale retirement when the label was
-- re-pointed back to the tenant (the a -> b -> a case).
CREATE TABLE IF NOT EXISTS navigator.tenant_alias_retirements (
    tenant_id    UUID NOT NULL,
    subdomain    TEXT NOT NULL,
    requested_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    attempts     INTEGER NOT NULL DEFAULT 0,
    last_error   TEXT,
    PRIMARY KEY (tenant_id, subdomain)
);

-- Per-edge bundle apply state. Drives DNS membership decisions: only
-- edges with acknowledged tenant TLS bundles are added to a tenant's
-- Bunny smart record set in cdn.{root}. Populated from Foghorn's
-- ConfigSeedApplyResult reports.
CREATE TABLE IF NOT EXISTS navigator.tenant_edge_apply_state (
    tenant_id UUID NOT NULL
        CONSTRAINT fk_navigator_tenant_edge_apply_alias
        REFERENCES navigator.tenant_aliases(tenant_id) ON DELETE CASCADE,
    cluster_id TEXT NOT NULL,
    node_id TEXT NOT NULL,
    -- e.g. "tenant:{tenant_id}"; matches the bundle_id Foghorn pushed.
    bundle_id TEXT NOT NULL,
    -- Exact tls_bundles.version applied by this edge. A stable bundle_id alone
    -- cannot distinguish the old and replacement certificate during a rename.
    bundle_version TEXT NOT NULL DEFAULT '',
    -- Lifecycle: pending_distribute | pending_apply | applied | in_dns
    state TEXT NOT NULL DEFAULT 'pending_distribute'
        CONSTRAINT ck_navigator_tenant_edge_apply_state_state
        CHECK (state IN ('pending_distribute', 'pending_apply', 'applied', 'in_dns')),
    last_seed_version BIGINT,
    last_delivery_sequence BIGINT NOT NULL DEFAULT 0
        CONSTRAINT ck_navigator_tenant_edge_apply_delivery_sequence CHECK (last_delivery_sequence >= 0),
    last_ack_at TIMESTAMPTZ,
    in_dns_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, node_id, bundle_id)
);

CREATE INDEX IF NOT EXISTS idx_tenant_edge_apply_state_tenant
    ON navigator.tenant_edge_apply_state(tenant_id, state);
CREATE INDEX IF NOT EXISTS idx_tenant_edge_apply_state_cluster
    ON navigator.tenant_edge_apply_state(cluster_id);

-- Tenant-owned custom domain (`media.acme-inc.com`). Quartermaster signals
-- via Navigator.EnsureCustomDomain when tenants.custom_domain changes on a
-- paid tenant. Navigator runs the verification + cert-issuance state machine
-- through ACME-DNS-01 delegation: the customer points
-- `media.acme-inc.com` CNAME at `{tenant_subdomain}.cdn.{root}` for traffic,
-- and `_acme-challenge.media.acme-inc.com` CNAME at
-- `{acme_dns_subdomain}.acme-dns.{root}` so lego can write the challenge
-- TXT into a Navigator-owned zone (no need for Navigator to touch the
-- customer's DNS).
CREATE TABLE IF NOT EXISTS navigator.tenant_custom_domains (
    tenant_id UUID NOT NULL,
    -- Customer-owned FQDN, e.g. "media.acme-inc.com". Lowercased + DNS-safe.
    domain TEXT NOT NULL,
    -- Lifecycle. The domain is served only as a SAN of the tenant bundle
    -- (tls_bundles.bundle_id = 'tenant:{tenant_id}'); no per-domain
    -- certificate exists.
    --   pending_verification   waiting for customer CNAMEs to point at platform
    --   verified               CNAMEs verified; tenant bundle order queued
    --   pending_alias          CNAMEs verified; waiting for the tenant alias bundle to be cert_issued
    --   cert_issuing           tenant bundle order including this SAN in flight
    --   cert_issued            SAN served by the tenant bundle
    --   cert_failed            bundle order failed; retried after next_attempt_at
    --   verification_failed    CNAMEs did not verify within 7 days of verification_started_at;
    --                          terminal until the tenant requests the domain again
    --   tearing_down           remove requested; worker clearing state
    -- Only cert_issuing and cert_issued join the tenant bundle SAN set.
    status TEXT NOT NULL DEFAULT 'pending_verification',
    -- Stable Navigator-owned subdomain for ACME-DNS-01 delegation. The
    -- customer CNAMEs _acme-challenge.{domain} → {acme_dns_subdomain}.acme-dns.{root}
    -- once and never has to touch it again. Each tenant_custom_domain gets
    -- a fresh random slug so revoking one domain doesn't strand a shared
    -- challenge path.
    acme_dns_subdomain TEXT NOT NULL,
    -- CA and expiry of the tenant bundle currently serving this SAN.
    issuer_id TEXT,
    last_verified_at TIMESTAMPTZ,
    cert_issued_at TIMESTAMPTZ,
    cert_expires_at TIMESTAMPTZ,
    -- Verification or initial issuance failure for the current status.
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Failed tenant bundle renewal while the SAN keeps serving the previous
    -- still-valid bundle; cleared by the next successful bundle.
    last_renewal_error TEXT,
    last_renewal_error_at TIMESTAMPTZ,
    -- Earliest retry of a cert_failed domain.
    next_attempt_at TIMESTAMPTZ,
    -- Start of the current verification attempt; set on insert and on
    -- reactivation. Verification that has not succeeded 7 days later fails.
    verification_started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- When custom_domain.failed was committed for the current failure. Retry
    -- cycles through cert_failed emit no further event; a successful
    -- issuance or a reactivation clears it.
    failure_reported_at TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, domain),
    CONSTRAINT uq_tenant_custom_domains_domain UNIQUE (domain)
);

CREATE INDEX IF NOT EXISTS idx_tenant_custom_domains_status
    ON navigator.tenant_custom_domains(status);

-- ============================================================================
-- DOMAIN EVENT OUTBOX
-- pkg/events/outbox.TableDDL("navigator"), verbatim. custom_domain.verified
-- and custom_domain.failed commit here in the transaction of the status change
-- they report; the relay delivers them to Decklog PublishDomainEvents.

CREATE TABLE IF NOT EXISTS navigator.domain_event_outbox (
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
    CONSTRAINT chk_navigator_domain_event_outbox_scope CHECK (scope IN ('tenant', 'platform')),
    CONSTRAINT chk_navigator_domain_event_outbox_scope_tenant CHECK ((scope = 'tenant') = (tenant_id IS NOT NULL))
);

CREATE INDEX IF NOT EXISTS idx_navigator_domain_event_outbox_pending_range
    ON navigator.domain_event_outbox (enqueued_at ASC, event_id)
    WHERE completed_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_navigator_domain_event_outbox_aggregate
    ON navigator.domain_event_outbox (aggregate_type, aggregate_id, enqueued_at, event_id)
    WHERE completed_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_navigator_domain_event_outbox_completed_range
    ON navigator.domain_event_outbox (completed_at ASC)
    WHERE completed_at IS NOT NULL;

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
