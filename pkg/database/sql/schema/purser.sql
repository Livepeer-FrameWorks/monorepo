-- ============================================================================
-- PURSER SCHEMA - BILLING & PAYMENT PROCESSING
-- ============================================================================
-- Manages billing invoices, payments, crypto wallets, tiers, and usage tracking
-- Core financial operations for tenant subscription and metered billing
-- ============================================================================

CREATE SCHEMA IF NOT EXISTS purser;

CREATE TABLE IF NOT EXISTS purser.delegated_jwt_replays (
    jti TEXT PRIMARY KEY,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_purser_delegated_jwt_replays_expires_at_range
    ON purser.delegated_jwt_replays (expires_at ASC);

-- ============================================================================
-- EXTENSIONS
-- ============================================================================

CREATE EXTENSION IF NOT EXISTS "uuid-ossp";
CREATE EXTENSION IF NOT EXISTS "pgcrypto";

-- ============================================================================
-- BILLING & INVOICING
-- ============================================================================

CREATE SEQUENCE IF NOT EXISTS purser.billing_invoice_number_seq;

CREATE OR REPLACE FUNCTION purser.next_billing_document_number(prefix TEXT)
RETURNS TEXT LANGUAGE plpgsql VOLATILE AS $$
DECLARE sequence_name TEXT;
BEGIN
 IF prefix NOT IN ('INV','STM','CN') THEN RAISE EXCEPTION 'unsupported billing document prefix'; END IF;
 IF current_setting('frameworks.billing_preview',true)='true' THEN
  RETURN 'PREVIEW-'||prefix||'-'||gen_random_uuid()::text;
 END IF;
 sequence_name:=CASE WHEN prefix='CN' THEN 'purser.credit_note_number_seq' ELSE 'purser.billing_invoice_number_seq' END;
 RETURN prefix||'-'||lpad(nextval(sequence_name::regclass)::text,10,'0');
END;
$$;


-- Invoice generation and payment tracking
CREATE TABLE IF NOT EXISTS purser.billing_invoices (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    invoice_number VARCHAR(50) NOT NULL DEFAULT (
        purser.next_billing_document_number('INV')
    ),

    -- ===== FINANCIAL DETAILS =====
    -- manual_review is a hard hold: no payment, no Stripe meter push, no
    -- operator credit ledger insertion, no period advance until ops resolves
    -- and re-finalizes.
    status VARCHAR(50) NOT NULL DEFAULT 'pending',
    currency VARCHAR(3) NOT NULL DEFAULT 'EUR',
    amount DECIMAL(10,2) NOT NULL DEFAULT 0,

    -- ===== BILLING PERIOD =====
    period_start TIMESTAMP WITH TIME ZONE,
    period_end TIMESTAMP WITH TIME ZONE,

    -- ===== PAYMENT TIMELINE =====
    due_date TIMESTAMP WITH TIME ZONE NOT NULL,
    paid_at TIMESTAMP WITH TIME ZONE,

    -- ===== AMOUNT BREAKDOWN =====
    base_amount DECIMAL(10,2) NOT NULL DEFAULT 0,    -- Subscription base fee
    metered_amount DECIMAL(10,2) NOT NULL DEFAULT 0, -- Usage-based charges (net; 0 when usage is waived)
    -- Unwaived metered total: what usage would have rated to. Equals metered_amount
    -- when WAIVE_USAGE_CHARGES is off; the would-have-cost figure when on. Display
    -- only, never charged. Wider precision than other money columns so a metering
    -- bug producing garbage usage cannot overflow it and abort invoice generation.
    gross_metered_amount DECIMAL(20,2) NOT NULL DEFAULT 0,
    prepaid_credit_applied DECIMAL(10,2) NOT NULL DEFAULT 0, -- Credit applied from prepaid balance
    usage_details JSONB NOT NULL DEFAULT '{}',       -- Raw usage breakdown for debug/audit; presentation surfaces (email, dashboard) read invoice_line_items.

    created_at TIMESTAMP WITH TIME ZONE DEFAULT NOW(),
    updated_at TIMESTAMP WITH TIME ZONE DEFAULT NOW(),
    retention_until TIMESTAMPTZ NOT NULL DEFAULT (NOW() + INTERVAL '10 years'),

    CONSTRAINT chk_billing_invoices_status_refunds CHECK (status IN (
        'draft', 'pending', 'paid', 'overdue', 'failed', 'cancelled', 'manual_review', 'refunded'
    ))
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_billing_invoices_number
    ON purser.billing_invoices(invoice_number);

-- Small provider-collected postpaid balances are retained until the economic
-- collection floor is reached. Entries provide per-invoice reconciliation;
-- the balance row is the lockable current state.
CREATE TABLE IF NOT EXISTS purser.billing_collection_balances (
    tenant_id UUID NOT NULL,
    currency CHAR(3) NOT NULL,
    balance_cents BIGINT NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, currency),
    CONSTRAINT chk_billing_collection_balance_nonnegative CHECK (balance_cents >= 0)
);

CREATE TABLE IF NOT EXISTS purser.billing_collection_entries (
    invoice_id UUID PRIMARY KEY REFERENCES purser.billing_invoices(id) ON DELETE RESTRICT,
    tenant_id UUID NOT NULL,
    provider VARCHAR(32) NOT NULL,
    currency CHAR(3) NOT NULL,
    minimum_cents BIGINT NOT NULL,
    opening_balance_cents BIGINT NOT NULL,
    current_charge_cents BIGINT NOT NULL,
    collected_cents BIGINT NOT NULL,
    closing_balance_cents BIGINT NOT NULL,
    outcome VARCHAR(16) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_billing_collection_minimum_positive CHECK (minimum_cents > 0),
    CONSTRAINT chk_billing_collection_entry_amounts CHECK (
        opening_balance_cents >= 0 AND current_charge_cents >= 0 AND
        collected_cents >= 0 AND closing_balance_cents >= 0
    ),
    CONSTRAINT chk_billing_collection_entry_outcome CHECK (outcome IN ('deferred', 'collected', 'none')),
    CONSTRAINT chk_billing_collection_entry_math CHECK (
        opening_balance_cents + current_charge_cents = collected_cents + closing_balance_cents
    )
);

CREATE INDEX IF NOT EXISTS idx_billing_collection_entries_tenant_created
    ON purser.billing_collection_entries(tenant_id, created_at DESC);

CREATE TABLE IF NOT EXISTS purser.billing_collection_writeoffs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    currency CHAR(3) NOT NULL,
    amount_cents BIGINT NOT NULL,
    reason VARCHAR(32) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_billing_collection_writeoff_positive CHECK (amount_cents > 0),
    CONSTRAINT chk_billing_collection_writeoff_reason CHECK (reason IN ('account_closed', 'moved_to_free', 'operator_approved'))
);

CREATE INDEX IF NOT EXISTS idx_billing_collection_writeoffs_tenant_created
    ON purser.billing_collection_writeoffs(tenant_id, created_at DESC);

-- Payment transactions against invoices
CREATE TABLE IF NOT EXISTS purser.billing_payments (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    invoice_id UUID NOT NULL REFERENCES purser.billing_invoices(id) ON DELETE CASCADE,
    
    -- ===== PAYMENT DETAILS =====
    method VARCHAR(50) NOT NULL, -- card, crypto_eth, crypto_usdc, bank_transfer
    amount DECIMAL(10,2) NOT NULL,
    currency VARCHAR(3) NOT NULL DEFAULT 'EUR',
    tx_id VARCHAR(255), -- External transaction ID
    payment_url TEXT,
    actual_tx_amount DECIMAL(30,18),
    asset_type VARCHAR(10),
    network VARCHAR(20),
    block_number BIGINT,
    
    -- ===== STATUS =====
    status VARCHAR(50) NOT NULL DEFAULT 'pending', -- pending, confirmed, failed
    confirmed_at TIMESTAMP WITH TIME ZONE,
    CONSTRAINT chk_billing_payments_method CHECK (method IN ('card', 'crypto_eth', 'crypto_usdc', 'bank_transfer')),
    
    created_at TIMESTAMP WITH TIME ZONE DEFAULT NOW(),
    updated_at TIMESTAMP WITH TIME ZONE DEFAULT NOW(),
    retention_until TIMESTAMPTZ NOT NULL DEFAULT (NOW() + INTERVAL '10 years')
);

-- ============================================================================
-- CRYPTOCURRENCY PAYMENT INFRASTRUCTURE
-- ============================================================================
-- Unified deposit wallet system for both invoice payments and prepaid top-ups.
-- ETH-network only (ETH, USDC, LPT) for simplicity - same sweep infrastructure.
-- Uses HD wallet derivation from xpub - private keys never touch the server.

-- HD wallet state: tracks next derivation index for address generation
-- Single row table - one xpub, monotonically increasing index
CREATE TABLE IF NOT EXISTS purser.hd_wallet_state (
    id INTEGER PRIMARY KEY DEFAULT 1,
    -- Extended public key (xpub) - derived from master seed offline
    -- Format: xpub... (BIP32 serialized)
    -- Server can derive child addresses but NOT sign transactions
    xpub TEXT NOT NULL,

    -- Next derivation index to use (BIP44: m/44'/60'/0'/0/{index})
    -- Incremented atomically when generating new addresses
    next_index INTEGER NOT NULL DEFAULT 0,

    -- Network: mainnet or testnet (affects derivation path)
    network VARCHAR(20) NOT NULL DEFAULT 'mainnet',
    CONSTRAINT chk_network CHECK (network IN ('mainnet', 'testnet')),

    created_at TIMESTAMP WITH TIME ZONE DEFAULT NOW(),
    updated_at TIMESTAMP WITH TIME ZONE DEFAULT NOW(),

    -- Ensure single row
    CONSTRAINT single_row CHECK (id = 1)
);

CREATE TABLE IF NOT EXISTS purser.crypto_wallets (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,

    -- ===== PURPOSE: invoice payment OR prepaid top-up =====
    purpose VARCHAR(20) NOT NULL DEFAULT 'invoice',
    CONSTRAINT chk_wallet_purpose CHECK (purpose IN ('invoice', 'prepaid')),

    -- For invoice payments (NULL for prepaid)
    invoice_id UUID REFERENCES purser.billing_invoices(id) ON DELETE CASCADE,

    -- For prepaid top-ups: expected amount in the tenant's prepaid currency
    -- (EUR or USD cents). NULL for invoice — amount comes from the invoice.
    expected_amount_cents BIGINT,

    -- ===== WALLET DETAILS =====
    -- Asset type: ETH (native), USDC (ERC-20), LPT (ERC-20)
    asset VARCHAR(10) NOT NULL,
    CONSTRAINT chk_wallet_asset CHECK (asset IN ('ETH', 'USDC', 'LPT')),

    -- Network: must be persisted explicitly by the writer (no default — the
    -- caller picks per asset / request).
    network VARCHAR(20) NOT NULL,
    CONSTRAINT chk_wallet_network CHECK (network IN ('ethereum', 'base', 'arbitrum', 'base-sepolia', 'arbitrum-sepolia')),

    wallet_address VARCHAR(255) NOT NULL,

    -- HD wallet derivation index (from xpub) - enables address regeneration
    derivation_index INTEGER NOT NULL,
	derivation_xpub TEXT NOT NULL,

    -- ===== STATUS & LIFECYCLE =====
    -- pending:    address issued, no on-chain payment seen
    -- confirming: payment detected, awaiting required confirmations
    -- review_required: confirmed funds need explicit operator allocation
    -- completed:  confirmations met, balance credited (sweepable)
    -- swept:      funds moved to cold storage
    -- expired:    no payment received before expires_at
    status VARCHAR(50) NOT NULL DEFAULT 'pending',
    CONSTRAINT chk_wallet_status CHECK (status IN ('pending', 'confirming', 'review_required', 'completed', 'swept', 'expired')),

    expires_at TIMESTAMP WITH TIME ZONE NOT NULL,

    -- ===== QUOTE (locked at CreateCryptoTopup time) =====
    -- For non-USDC assets: USD price per whole token, read from a Chainlink
    -- aggregator and persisted so the credit at confirm time uses the same
    -- price the user was quoted. For USDC: 1.0 with quote_source='one_to_one'.
    expected_amount_base_units NUMERIC(78,0),  -- token base units (wei for 18-dec, 1e6 for USDC)
    quoted_price_usd           NUMERIC(28,18), -- USD per 1 whole token
    quoted_at                  TIMESTAMP WITH TIME ZONE,
    quote_source               VARCHAR(20),    -- 'chainlink' | 'one_to_one'

    -- ===== ON-CHAIN RESULT =====
    tx_hash                    VARCHAR(66),
    block_number               BIGINT,
    confirmations              INTEGER NOT NULL DEFAULT 0,
    received_amount_base_units NUMERIC(78,0),
    detected_at                TIMESTAMP WITH TIME ZONE,
    completed_at               TIMESTAMP WITH TIME ZONE,

    -- ===== CREDIT =====
    -- Amount credited to the tenant's EUR prepaid balance. The quote's FX
    -- fields hold the EUR amount the expected receipt credits.
    credited_amount_cents      BIGINT,
    credited_amount_currency   VARCHAR(3),
    client_ip                  VARCHAR(64),       -- Trusted request-time tax-location evidence
	tax_document_kind          VARCHAR(16) NOT NULL DEFAULT 'simplified' CHECK (tax_document_kind IN ('simplified', 'full')),
	tax_profile_snapshot       JSONB NOT NULL DEFAULT '{}'::jsonb,

    created_at TIMESTAMP WITH TIME ZONE DEFAULT NOW(),
    updated_at TIMESTAMP WITH TIME ZONE DEFAULT NOW(),

    -- Constraints:
    -- 1. Invoice wallets must have invoice_id
    -- 2. Prepaid wallets must have expected_amount_cents
    CONSTRAINT chk_invoice_wallet CHECK (
        purpose != 'invoice' OR invoice_id IS NOT NULL
    ),
    CONSTRAINT chk_prepaid_wallet CHECK (
        purpose != 'prepaid' OR expected_amount_cents IS NOT NULL
    ),
    CONSTRAINT chk_wallet_quote_source CHECK (
        quote_source IS NULL OR quote_source IN ('chainlink', 'one_to_one')
    ),
    CONSTRAINT chk_wallet_credited_currency CHECK (
        credited_amount_currency IS NULL OR credited_amount_currency ~ '^[A-Z]{3}$'
    ),

    -- Unique constraints:
    -- Prepaid and invoice wallets share one global derivation index pool.
	UNIQUE(derivation_xpub, derivation_index)
);

CREATE INDEX IF NOT EXISTS idx_purser_crypto_wallets_active ON purser.crypto_wallets(status, expires_at);
CREATE INDEX IF NOT EXISTS idx_purser_crypto_wallets_tenant ON purser.crypto_wallets(tenant_id, purpose);
CREATE INDEX IF NOT EXISTS idx_purser_crypto_wallets_address ON purser.crypto_wallets(wallet_address);
CREATE UNIQUE INDEX IF NOT EXISTS idx_purser_crypto_wallets_active_invoice_asset
    ON purser.crypto_wallets(invoice_id, asset)
    WHERE purpose = 'invoice' AND status IN ('pending', 'confirming');
CREATE UNIQUE INDEX IF NOT EXISTS idx_purser_crypto_wallets_tx
    ON purser.crypto_wallets(network, tx_hash)
    WHERE tx_hash IS NOT NULL;

-- Restart-safe JSON-RPC observation. Cursor advancement and event inserts are
-- committed together; block hashes permit deterministic rewind on reorg.
CREATE TABLE IF NOT EXISTS purser.crypto_scan_cursors (
    network VARCHAR(20) PRIMARY KEY,
    next_block BIGINT NOT NULL CHECK (next_block >= 0),
    last_scanned_block BIGINT,
    last_scanned_block_hash VARCHAR(66),
    safe_head_block BIGINT,
    lag_blocks BIGINT,
    last_error TEXT,
    error_count INTEGER NOT NULL DEFAULT 0,
    scanned_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS purser.crypto_deposit_events (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    network VARCHAR(20) NOT NULL,
    asset VARCHAR(10) NOT NULL CHECK (asset IN ('ETH', 'USDC')),
    tx_hash VARCHAR(66) NOT NULL,
    log_index BIGINT NOT NULL DEFAULT -1,
    block_number BIGINT NOT NULL,
    block_hash VARCHAR(66) NOT NULL,
    from_address VARCHAR(42),
    to_address VARCHAR(42) NOT NULL,
    amount_base_units NUMERIC(78, 0) NOT NULL CHECK (amount_base_units > 0),
    canonical BOOLEAN NOT NULL DEFAULT TRUE,
    status VARCHAR(24) NOT NULL DEFAULT 'observed' CHECK (
        status IN ('observed', 'confirmed', 'allocated', 'review_required', 'reorged')
    ),
    wallet_id UUID REFERENCES purser.crypto_wallets(id),
    confirmations INTEGER NOT NULL DEFAULT 0,
    observed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    confirmed_at TIMESTAMPTZ,
    allocated_at TIMESTAMPTZ,
    reorged_at TIMESTAMPTZ,
    last_canonical_checked_at TIMESTAMPTZ,
    allocation_error TEXT,
    UNIQUE(network, tx_hash, log_index)
);

CREATE INDEX IF NOT EXISTS idx_crypto_deposit_events_destination
    ON purser.crypto_deposit_events(network, to_address, status);
CREATE INDEX IF NOT EXISTS idx_crypto_deposit_events_allocation
    ON purser.crypto_deposit_events(status, block_number)
    WHERE canonical AND status IN ('observed', 'confirmed', 'review_required');
-- Operator x402 diagnostics count unallocated deposits per asset, network and status.
CREATE INDEX IF NOT EXISTS idx_crypto_deposit_events_unallocated_counts
    ON purser.crypto_deposit_events(asset, network, status)
    WHERE canonical AND status IN ('observed', 'confirmed', 'review_required');

-- One row per deposit address, written when the address is issued. The
-- baseline columns hold the last finalized native balance the deposit scanner
-- reconciled; they are all NULL until the first check. The next check explains
-- the change since that block with recorded transfers and the address's own
-- sweeps; anything left is recorded for review.
CREATE TABLE IF NOT EXISTS purser.crypto_native_balance_checks (
    network VARCHAR(20) NOT NULL,
    address VARCHAR(42) NOT NULL,
    wallet_id UUID NOT NULL,
    block_number BIGINT,
    block_hash VARCHAR(66),
    balance_base_units NUMERIC(78, 0) CHECK (balance_base_units >= 0),
    nonce BIGINT CHECK (nonce >= 0),
    checked_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (network, address),
    CONSTRAINT chk_crypto_native_balance_checks_baseline CHECK (
        (block_number IS NULL AND block_hash IS NULL AND balance_base_units IS NULL AND nonce IS NULL AND checked_at IS NULL)
        OR (block_number IS NOT NULL AND block_hash IS NOT NULL AND balance_base_units IS NOT NULL AND nonce IS NOT NULL AND checked_at IS NOT NULL)
    )
);

-- Serves the scanner's bounded pick of due addresses: never-checked first,
-- then the longest unchecked.
CREATE INDEX IF NOT EXISTS idx_crypto_native_balance_checks_due
    ON purser.crypto_native_balance_checks(network ASC, checked_at ASC NULLS FIRST);

CREATE TABLE IF NOT EXISTS purser.crypto_custody_addresses (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    source_kind VARCHAR(20) NOT NULL CHECK (source_kind IN ('direct_deposit', 'x402')),
    source_ref UUID,
    network VARCHAR(20) NOT NULL,
    asset VARCHAR(10) NOT NULL CHECK (asset IN ('ETH', 'USDC')),
    address VARCHAR(42) NOT NULL,
    derivation_index INTEGER NOT NULL,
	derivation_xpub TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(network, asset, address),
    UNIQUE(source_kind, source_ref, network, asset)
);

-- Manual sweep ceremony inventory. The online service never stores a seed,
-- xprv, child key, or unencrypted signing material.
CREATE TABLE IF NOT EXISTS purser.crypto_sweep_batches (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    manifest_version INTEGER NOT NULL,
    network VARCHAR(20) NOT NULL,
    treasury_address VARCHAR(42) NOT NULL,
    snapshot_block BIGINT NOT NULL,
    snapshot_block_hash VARCHAR(66) NOT NULL,
    manifest_checksum VARCHAR(64) NOT NULL UNIQUE,
    status VARCHAR(24) NOT NULL DEFAULT 'planned' CHECK (
	    status IN ('planned', 'signed', 'broadcast', 'partially_confirmed', 'confirmed', 'failed', 'expired', 'quarantined')
    ),
    expires_at TIMESTAMPTZ NOT NULL,
    created_by UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS purser.crypto_sweep_items (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    batch_id UUID NOT NULL REFERENCES purser.crypto_sweep_batches(id),
    custody_address_id UUID NOT NULL REFERENCES purser.crypto_custody_addresses(id),
    wallet_id UUID REFERENCES purser.crypto_wallets(id),
    network VARCHAR(20) NOT NULL,
    asset VARCHAR(10) NOT NULL CHECK (asset IN ('ETH', 'USDC')),
    source_address VARCHAR(42) NOT NULL,
    derivation_index INTEGER NOT NULL,
    destination_address VARCHAR(42) NOT NULL,
    amount_base_units NUMERIC(78, 0) NOT NULL CHECK (amount_base_units > 0),
    chain_id BIGINT NOT NULL,
    asset_contract VARCHAR(42),
    source_nonce BIGINT,
    max_fee_per_gas NUMERIC(78, 0),
    max_priority_fee_per_gas NUMERIC(78, 0),
	gas_limit BIGINT,
	authorization_nonce VARCHAR(66),
	authorization_after BIGINT,
	authorization_before BIGINT,
	signed_payload TEXT,
    relay_transaction TEXT,
    tx_hash VARCHAR(66),
    status VARCHAR(24) NOT NULL DEFAULT 'planned' CHECK (
	    status IN ('planned', 'signed', 'broadcast', 'confirmed', 'failed', 'expired', 'quarantined')
    ),
    failure_reason TEXT,
    broadcast_at TIMESTAMPTZ,
    confirmed_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(batch_id, custody_address_id)
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_crypto_sweep_items_tx
    ON purser.crypto_sweep_items(network, tx_hash)
    WHERE tx_hash IS NOT NULL;
-- Serves the native balance check's sum of the ETH an address sent in its own
-- sweeps over a nonce range.
CREATE INDEX IF NOT EXISTS idx_crypto_sweep_items_native_source
    ON purser.crypto_sweep_items(network ASC, source_address ASC, source_nonce ASC)
    WHERE asset = 'ETH';

CREATE TABLE IF NOT EXISTS purser.crypto_sweep_sources (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	item_id UUID NOT NULL REFERENCES purser.crypto_sweep_items(id),
	source_type VARCHAR(20) NOT NULL CHECK (source_type IN ('direct_wallet', 'x402_quote')),
	source_id UUID NOT NULL,
	amount_base_units NUMERIC(78, 0) NOT NULL CHECK (amount_base_units > 0),
	claim_status VARCHAR(20) NOT NULL DEFAULT 'claimed' CHECK (
	    claim_status IN ('claimed', 'released', 'consumed', 'quarantined')
	),
	claimed_by UUID,
	claim_reason TEXT NOT NULL DEFAULT 'sweep plan',
	claimed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	released_by UUID,
	release_reason TEXT,
	released_at TIMESTAMPTZ,
	consumed_at TIMESTAMPTZ,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_crypto_sweep_sources_active
	ON purser.crypto_sweep_sources(source_type, source_id)
	WHERE claim_status IN ('claimed', 'consumed', 'quarantined');

CREATE TABLE IF NOT EXISTS purser.crypto_sweep_events (
    id BIGSERIAL PRIMARY KEY,
    batch_id UUID NOT NULL REFERENCES purser.crypto_sweep_batches(id),
    item_id UUID REFERENCES purser.crypto_sweep_items(id),
    event_type VARCHAR(40) NOT NULL,
    actor_id UUID,
    payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS purser.crypto_sweep_relayer_nonces (
    network VARCHAR(20) PRIMARY KEY,
    next_nonce BIGINT NOT NULL CHECK (next_nonce >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- ============================================================================
-- BILLING TIERS & SUBSCRIPTION PLANS
-- ============================================================================

-- Service tier definitions. Metered pricing and non-billing entitlements live in
-- tier_pricing_rules and tier_entitlements.
CREATE TABLE IF NOT EXISTS purser.billing_tiers (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tier_name VARCHAR(100) NOT NULL UNIQUE,
    display_name VARCHAR(255) NOT NULL,
    description TEXT,
    
    -- ===== PRICING =====
    base_price DECIMAL(10,2) NOT NULL DEFAULT 0.00,
    currency VARCHAR(3) NOT NULL DEFAULT 'EUR',
    billing_period VARCHAR(20) NOT NULL DEFAULT 'monthly',
    
    -- ===== FEATURES & SUPPORT =====
    -- Pricing rules live in purser.tier_pricing_rules; entitlements (e.g.
    -- recording_retention_days) live in purser.tier_entitlements.
    features JSONB NOT NULL DEFAULT '{}',    -- models.BillingFeatures: support_level, sla, processing_customizable
    support_level VARCHAR(50) DEFAULT 'community',
    sla_level VARCHAR(50) DEFAULT 'none',

    -- ===== METERING =====
    metering_enabled BOOLEAN DEFAULT false,


    -- ===== STATUS & TIER LEVEL =====
    is_active BOOLEAN DEFAULT true,
    tier_level INTEGER DEFAULT 0,
    is_enterprise BOOLEAN DEFAULT false,

    -- ===== STRIPE INTEGRATION =====
    stripe_price_id_monthly VARCHAR(255),
    stripe_price_id_yearly VARCHAR(255),
    stripe_product_id VARCHAR(255),

    -- ===== DEFAULT TIER FLAGS =====
    is_default_prepaid BOOLEAN DEFAULT false,
    is_default_postpaid BOOLEAN DEFAULT false,

    -- ===== MISTSERVER PROCESS DEFINITIONS =====
    -- Raw JSON arrays of MistServer process objects per lifecycle.
    -- Livepeer entries omit hardcoded_broadcasters; Foghorn fills the
    -- broadcaster list from its cluster's gateway instances at dispatch time.
    processes_live JSONB DEFAULT '[]',
    processes_dvr JSONB DEFAULT '[]',
    processes_clip JSONB DEFAULT '[]',
    processes_dvr_finalize JSONB DEFAULT '[]',
    processes_vod JSONB DEFAULT '[]',

    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW(),
    -- Internal MVCC fence for fallback retirement; catalog timestamps stay unchanged.
    operator_grant_fallback_revision BIGINT NOT NULL DEFAULT 0
);

-- ============================================================================
-- TIER ENTITLEMENTS & PRICING RULES
-- ============================================================================
-- The rating engine in api_billing/internal/rating consumes pricing rules to
-- turn metered usage into invoice line items. Entitlements are non-billing
-- grants. recording_retention_days is the per-tier cap on customer-set
-- retention; the per-class system defaults and the resolution cascade live
-- in Commodore (see api_control/internal/grpc/media_retention.go).

-- Non-pricing grants attached to a tier. Values are JSON-encoded scalars.
-- Canonical shape: the bare YAML scalar (e.g. value=90, value="basic"). The
-- bootstrap reconciler, migration backfill, and parseRetentionDays all agree
-- on this; do not introduce wrapper objects.
CREATE TABLE IF NOT EXISTS purser.tier_entitlements (
    tier_id UUID NOT NULL REFERENCES purser.billing_tiers(id) ON DELETE CASCADE,
    key VARCHAR(64) NOT NULL,
    value JSONB NOT NULL,
    PRIMARY KEY (tier_id, key)
);

-- One row per (tier, meter). model is one of:
--   tiered_graduated  -- (qty - included_quantity) * unit_price
--   all_usage         -- qty * unit_price
--   dimensioned       -- per-bounded-dimension selector rates
CREATE TABLE IF NOT EXISTS purser.meter_definitions (
    meter VARCHAR(64) PRIMARY KEY,
    unit VARCHAR(32) NOT NULL,
    aggregation VARCHAR(16) NOT NULL DEFAULT 'sum',
    display_name VARCHAR(100) NOT NULL,
    allowed_dimensions TEXT[] NOT NULL DEFAULT '{}',
    default_priceable BOOLEAN NOT NULL DEFAULT FALSE,
    active BOOLEAN NOT NULL DEFAULT TRUE,
    CONSTRAINT chk_meter_definition_name CHECK (meter ~ '^[a-z][a-z0-9_]{0,63}$'),
    CONSTRAINT chk_meter_definition_aggregation CHECK (aggregation IN ('sum', 'max', 'last'))
);

INSERT INTO purser.meter_definitions
    (meter, unit, aggregation, display_name, allowed_dimensions, default_priceable)
VALUES
    ('delivered_minutes', 'minute', 'sum', 'Delivered minutes', '{delivery_kind,platform}', TRUE),
    ('ingress_gb', 'gibibyte', 'sum', 'Ingress bandwidth', '{}', FALSE),
    ('egress_gb', 'gibibyte', 'sum', 'Egress bandwidth', '{delivery_kind,platform}', TRUE),
    ('stream_runtime_seconds', 'second', 'sum', 'Stream runtime', '{}', FALSE),
    ('storage_gb_seconds_hot', 'gibibyte_second', 'sum', 'Hot storage', '{storage_backend,storage_scope}', FALSE),
    ('storage_gb_seconds_cold', 'gibibyte_second', 'sum', 'Cold storage', '{storage_backend,storage_scope}', TRUE),
    ('api_requests', 'request', 'sum', 'API requests', '{auth_type,operation_type,service}', FALSE),
    ('api_errors', 'request', 'sum', 'API errors', '{auth_type,operation_type,service}', FALSE),
    ('api_duration_ms', 'millisecond', 'sum', 'API duration', '{auth_type,operation_type,service}', FALSE),
    ('api_complexity', 'point', 'sum', 'API complexity', '{auth_type,operation_type,service}', FALSE),
    ('llm_input_tokens', 'token', 'sum', 'LLM input tokens', '{model,provider,service}', FALSE),
    ('llm_output_tokens', 'token', 'sum', 'LLM output tokens', '{model,provider,service}', FALSE),
    ('embedding_tokens', 'token', 'sum', 'Embedding tokens', '{model,service}', FALSE),
    ('embedding_requests', 'request', 'sum', 'Embedding requests', '{model,provider,service}', FALSE),
    ('search_requests', 'request', 'sum', 'Search requests', '{provider,service}', FALSE),
    ('transcode_input_seconds', 'second', 'sum', 'Transcode input', '{execution_backend,input_codec,output_codec,track_type,rendition_profile,resolution_class}', FALSE),
    ('transcode_rendition_seconds', 'second', 'sum', 'Transcode renditions', '{execution_backend,input_codec,output_codec,track_type,rendition_profile,resolution_class}', TRUE),
    ('remux_seconds', 'second', 'sum', 'Remux processing', '{execution_backend,output_codec,container}', FALSE),
    ('transcription_seconds', 'second', 'sum', 'Transcription', '{execution_backend,model,language}', FALSE),
    ('inference_frames', 'frame', 'sum', 'Inference frames', '{execution_backend,model}', FALSE),
    ('inference_input_tokens', 'token', 'sum', 'Inference input tokens', '{execution_backend,model}', FALSE),
    ('inference_output_tokens', 'token', 'sum', 'Inference output tokens', '{execution_backend,model}', FALSE),
    ('inference_invocations', 'invocation', 'sum', 'Inference invocations', '{execution_backend,model}', FALSE),
    ('peak_bandwidth_mbps', 'megabit_per_second', 'max', 'Peak bandwidth', '{}', FALSE),
    ('max_viewers', 'viewer', 'max', 'Peak viewers', '{}', FALSE),
    ('total_streams', 'stream', 'sum', 'Streams', '{}', FALSE),
    ('total_viewers', 'viewer', 'sum', 'Viewers', '{}', FALSE),
    ('unique_users', 'user', 'max', 'Unique users', '{}', FALSE),
    ('media_seconds', 'second', 'sum', 'Historical media processing', '{execution_backend,output_codec,track_type}', FALSE)
ON CONFLICT (meter) DO NOTHING;

CREATE TABLE IF NOT EXISTS purser.tier_pricing_rules (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tier_id UUID NOT NULL REFERENCES purser.billing_tiers(id) ON DELETE CASCADE,
    meter VARCHAR(64) NOT NULL,
    model VARCHAR(32) NOT NULL,
    currency CHAR(3) NOT NULL,
    included_quantity NUMERIC(20,6) NOT NULL DEFAULT 0,
    unit_price NUMERIC(20,9) NOT NULL DEFAULT 0,
    config JSONB NOT NULL DEFAULT '{}',
    CONSTRAINT chk_tier_pricing_meter CHECK (meter ~ '^[a-z][a-z0-9_]{0,63}$'),
    CONSTRAINT chk_tier_pricing_model CHECK (model IN ('tiered_graduated', 'all_usage', 'dimensioned')),
    UNIQUE (tier_id, meter)
);

CREATE INDEX IF NOT EXISTS idx_tier_pricing_rules_tier ON purser.tier_pricing_rules(tier_id);

-- ============================================================================
-- TENANT SUBSCRIPTIONS
-- ============================================================================

-- Active subscriptions linking tenants to billing tiers
CREATE TABLE IF NOT EXISTS purser.tenant_subscriptions (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    tier_id UUID NOT NULL REFERENCES purser.billing_tiers(id),

    -- ===== SUBSCRIPTION STATUS =====
    status VARCHAR(50) NOT NULL DEFAULT 'active', -- active, cancelled, suspended
    billing_email VARCHAR(255),

    -- ===== BILLING MODEL =====
    -- postpaid: Traditional invoicing (use resources, pay later)
    -- prepaid: Balance-based (pay first, deduct on usage)
    -- Wallet-only accounts MUST use prepaid (enforced at account creation)
    billing_model VARCHAR(20) NOT NULL DEFAULT 'postpaid',
    -- An explicit choice of Free retains wallet credit without enabling paid usage.
    automatic_prepaid_usage BOOLEAN NOT NULL DEFAULT TRUE,

    -- ===== SUBSCRIPTION LIFECYCLE =====
    started_at TIMESTAMP NOT NULL DEFAULT NOW(),
    trial_ends_at TIMESTAMP,
    next_billing_date TIMESTAMP,
    billing_period_start TIMESTAMP,
    billing_period_end TIMESTAMP,
    cancelled_at TIMESTAMP,

    -- ===== CUSTOMIZATION =====
    -- Per-tenant pricing/entitlement overrides live in
    -- purser.subscription_pricing_overrides and
    -- purser.subscription_entitlement_overrides.
    custom_features JSONB DEFAULT '{}',      -- models.BillingFeatures overrides for this tenant

    -- ===== SCHEDULED TIER CHANGE =====
    -- Set by ChangeBillingTier when a downgrade is requested; the post-commit
    -- applier in api_billing/internal/handlers/jobs.go flips tier_id after the
    -- current invoice closes (status NOT IN ('draft','manual_review')) and
    -- clears these columns once cluster-access reconciliation succeeds.
    pending_tier_id UUID REFERENCES purser.billing_tiers(id),
    pending_effective_at TIMESTAMPTZ,
    pending_reason VARCHAR(50),
    -- The downgrade target the recurring provider subscription has confirmed.
    -- A provider-billed downgrade flips tier_id only once this matches.
    pending_provider_tier_id UUID,
    -- When Purser last confirmed a tier on the provider subscription. Stripe
    -- events at or before it cannot move tier_id.
    provider_tier_changed_at TIMESTAMPTZ,

    -- ===== MOVE TO FREE =====
    -- Set when a provider subscription ends: a payment failure gets a grace
    -- period, a voluntary cancellation moves at period end. The sweep in
    -- api_billing/internal/grpc/free_fallback.go issues the final invoice, moves
    -- the tenant to Free, sends the notices, and clears these columns.
    free_fallback_at TIMESTAMPTZ,
    free_fallback_reason VARCHAR(24)
        CONSTRAINT chk_subscription_free_fallback_reason CHECK (free_fallback_reason IN ('payment_failed', 'cancelled')),
    free_fallback_notified_at TIMESTAMPTZ,
    free_fallback_moved_at TIMESTAMPTZ,
    free_fallback_provider_stopping BOOLEAN NOT NULL DEFAULT FALSE,
    free_fallback_wait_since TIMESTAMPTZ,
    free_fallback_unbilled_through TIMESTAMPTZ,
    free_fallback_provider_ended_at TIMESTAMPTZ,
    free_fallback_attempted_at TIMESTAMPTZ,
    free_fallback_failures INTEGER NOT NULL DEFAULT 0,
    free_fallback_error TEXT,
    free_fallback_notice_attempted_at TIMESTAMPTZ,
    free_fallback_notice_failures INTEGER NOT NULL DEFAULT 0,
    free_fallback_notice_error TEXT,
    free_fallback_notice_abandoned_at TIMESTAMPTZ,

    -- ===== PAYMENT & BILLING =====
    payment_method VARCHAR(50),
    payment_reference VARCHAR(255),
	billing_name VARCHAR(255),            -- Customer legal/person name for invoices
    billing_company VARCHAR(255),         -- Company name for invoices
    billing_address JSONB,                -- Structured: {line1, line2, city, postalCode, country}
    tax_id VARCHAR(100),                  -- VAT number (EU format: XX123456789)
    tax_rate DECIMAL(5,4) DEFAULT 0.0000,

    -- ===== STRIPE INTEGRATION =====
    stripe_customer_id VARCHAR(255),
    stripe_subscription_id VARCHAR(255),
    stripe_subscription_status VARCHAR(50),
    stripe_current_period_end TIMESTAMPTZ,
    dunning_attempts INT DEFAULT 0,

    -- ===== MOLLIE INTEGRATION =====
    mollie_subscription_id VARCHAR(50),
    -- Mollie's authoritative next-payment date; the invoice job uses this as
    -- the period anchor so internal billing periods do not drift from Mollie.
    mollie_next_payment_date DATE,

    -- ===== X402 PROTOCOL =====
    x402_address_index INTEGER,
	x402_address_xpub TEXT,

    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW(),

	CONSTRAINT chk_billing_model CHECK (billing_model IN ('postpaid', 'prepaid')),
	CONSTRAINT chk_x402_address_derivation CHECK (
		(x402_address_index IS NULL) = (x402_address_xpub IS NULL)
	),
    UNIQUE(tenant_id)
);

CREATE INDEX IF NOT EXISTS idx_tenant_subscriptions_pending_due_range
    ON purser.tenant_subscriptions(pending_effective_at ASC)
    WHERE pending_tier_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_tenant_subscriptions_free_fallback
    ON purser.tenant_subscriptions(free_fallback_at ASC)
    WHERE free_fallback_at IS NOT NULL;

-- ============================================================================
-- SUBSCRIPTION OVERRIDES
-- ============================================================================
-- Per-subscription overlays on top of the tier catalog. The rating engine
-- merges tier_pricing_rules + subscription_pricing_overrides at rate time;
-- entitlement overrides shadow tier_entitlements similarly.

CREATE TABLE IF NOT EXISTS purser.subscription_pricing_overrides (
    subscription_id UUID NOT NULL REFERENCES purser.tenant_subscriptions(id) ON DELETE CASCADE,
    meter VARCHAR(64) NOT NULL,
    model VARCHAR(32),
    currency CHAR(3),
    included_quantity NUMERIC(20,6),
    unit_price NUMERIC(20,9),
    config JSONB DEFAULT '{}',
    CONSTRAINT chk_subscription_pricing_meter CHECK (meter ~ '^[a-z][a-z0-9_]{0,63}$'),
    CONSTRAINT chk_subscription_pricing_model CHECK (model IS NULL OR model IN ('tiered_graduated', 'all_usage', 'dimensioned')),
    PRIMARY KEY (subscription_id, meter)
);

CREATE TABLE IF NOT EXISTS purser.subscription_entitlement_overrides (
    subscription_id UUID NOT NULL REFERENCES purser.tenant_subscriptions(id) ON DELETE CASCADE,
    key VARCHAR(64) NOT NULL,
    value JSONB NOT NULL,
    PRIMARY KEY (subscription_id, key)
);

-- An operator's billing arrangement for one subscription. It replaces the
-- self-serve rule that a paid postpaid tier needs Stripe or Mollie collection:
-- base_price overrides the tier's base fee (NULL keeps the tier price),
-- waive_usage rates metered usage at zero, and collection 'invoice' means the
-- operator collects invoices by hand. A grant past expires_at no longer
-- applies to admission; the expiry sweep closes its phase, restores its fallback
-- and archives it in subscription_operator_grant_history.
CREATE TABLE IF NOT EXISTS purser.subscription_operator_grants (
    subscription_id UUID PRIMARY KEY REFERENCES purser.tenant_subscriptions(id) ON DELETE CASCADE,
    base_price NUMERIC(10,2),
    waive_usage BOOLEAN NOT NULL DEFAULT false,
    collection VARCHAR(16) NOT NULL DEFAULT 'provider',
    expires_at TIMESTAMPTZ,
    reason TEXT NOT NULL,
    granted_by TEXT,
    granted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    fallback_tier_id UUID REFERENCES purser.billing_tiers(id),
    assigned_tier_id UUID REFERENCES purser.billing_tiers(id),
    expiry_attempted_at TIMESTAMPTZ,
    expiry_error TEXT,
    expiry_failures INTEGER NOT NULL DEFAULT 0,
    CONSTRAINT chk_subscription_operator_grant_collection CHECK (collection IN ('provider', 'invoice')),
    CONSTRAINT chk_subscription_operator_grant_base_price CHECK (base_price IS NULL OR base_price >= 0)
);

-- ============================================================================
-- INVOICE LINE ITEMS
-- ============================================================================
-- One row per priced behavior on an invoice. Generated by rating.Rate and
-- upserted on (invoice_id, line_key). Drafts refresh as usage accumulates;
-- finalized invoices are application-layer-guarded against further writes.

CREATE TABLE IF NOT EXISTS purser.invoice_line_items (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    invoice_id UUID NOT NULL REFERENCES purser.billing_invoices(id) ON DELETE CASCADE,
    -- Denormalized tenant_id so financial-audit reads can filter by tenant
    -- without a join. Required by the cross-service tenant-filter rule.
    tenant_id UUID NOT NULL,
    line_key VARCHAR(128) NOT NULL,
    meter VARCHAR(64),
    unit VARCHAR(32) NOT NULL DEFAULT '',
    dimensions JSONB NOT NULL DEFAULT '{}',
    description TEXT NOT NULL,
    quantity NUMERIC(20,6) NOT NULL,
    included_quantity NUMERIC(20,6) NOT NULL DEFAULT 0,
    billable_quantity NUMERIC(20,6) NOT NULL,
    unit_price NUMERIC(20,9) NOT NULL,
    amount NUMERIC(20,2) NOT NULL,
    currency CHAR(3) NOT NULL,
    -- Cluster attribution: NULL for tenant-scoped lines (base_subscription).
    -- Set for cluster usage lines.
    cluster_id VARCHAR(100),
    cluster_kind VARCHAR(32),
    cluster_owner_tenant_id UUID,
    -- Why the line was priced the way it was. Stamped at rating time.
    pricing_source VARCHAR(32) NOT NULL DEFAULT 'tier',
    -- Per-line operator credit and platform fee. Non-zero only for
    -- third_party_marketplace lines.
    operator_credit_cents BIGINT NOT NULL DEFAULT 0,
    platform_fee_cents BIGINT NOT NULL DEFAULT 0,
    -- Snapshot of cluster_pricing_history.version_id at rating time, so
    -- a later mid-period repricing remains auditable per-line.
    price_version_id UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (invoice_id, line_key),
    CONSTRAINT chk_invoice_line_items_pricing_source CHECK (pricing_source IN (
        'tier', 'cluster_metered', 'cluster_monthly', 'cluster_custom',
        'free_unmetered', 'self_hosted', 'included_subscription', 'beta_free', 'grant_waived'
    )),
    CONSTRAINT chk_invoice_line_items_cluster_kind CHECK (cluster_kind IS NULL OR cluster_kind IN (
        'platform_official', 'tenant_private', 'third_party_marketplace'
    ))
);

CREATE INDEX IF NOT EXISTS idx_invoice_line_items_invoice ON purser.invoice_line_items(invoice_id);
CREATE INDEX IF NOT EXISTS idx_invoice_line_items_tenant ON purser.invoice_line_items(tenant_id);
CREATE INDEX IF NOT EXISTS idx_invoice_line_items_cluster ON purser.invoice_line_items(cluster_id) WHERE cluster_id IS NOT NULL;

-- Operator credit ledger: one accrual per priced third_party_marketplace
-- line; clawbacks/adjustments reference the original via reverses_ledger_id.
-- payable_cents is signed so SUM aggregates net.
-- A ledger row is sourced from a usage-priced invoice line, provider-keyed
-- storage usage, provider-keyed storage corrections, or a Stripe subscription
-- invoice for a monthly cluster. Monthly cluster revenue is collected entirely
-- on the Stripe side and never produces a row in purser.invoice_line_items.
--
-- Default status is 'held' so credits accumulate as a complete audit
-- trail without auto-promoting to payable. Operator vetting flips the
-- relevant rows to 'accruing' (or the writer can default to 'accruing'
-- when cluster_owners.status='approved' AND payout_eligible).
CREATE TABLE IF NOT EXISTS purser.operator_credit_ledger (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    source_type VARCHAR(32) NOT NULL DEFAULT 'invoice_line',
    invoice_line_item_id UUID REFERENCES purser.invoice_line_items(id) ON DELETE CASCADE,
    provider_usage_record_id UUID,
    usage_adjustment_id UUID,
    stripe_invoice_id VARCHAR(255),
    entry_type VARCHAR(16) NOT NULL,
    reverses_ledger_id UUID REFERENCES purser.operator_credit_ledger(id),
    cluster_owner_tenant_id UUID NOT NULL,
    cluster_id VARCHAR(100) NOT NULL,
    invoice_id UUID REFERENCES purser.billing_invoices(id) ON DELETE CASCADE,
    period_start TIMESTAMPTZ NOT NULL,
    period_end TIMESTAMPTZ NOT NULL,
    currency CHAR(3) NOT NULL,
    gross_cents BIGINT NOT NULL DEFAULT 0,
    platform_fee_cents BIGINT NOT NULL DEFAULT 0,
    payable_cents BIGINT NOT NULL DEFAULT 0,
    status VARCHAR(20) NOT NULL DEFAULT 'held',
    payout_batch_id UUID,
    notes JSONB NOT NULL DEFAULT '{}',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_op_credit_entry_type CHECK (entry_type IN ('accrual', 'clawback', 'adjustment')),
    CONSTRAINT chk_op_credit_status CHECK (status IN ('accruing', 'eligible', 'paid_out', 'clawed_back', 'held')),
    CONSTRAINT chk_op_credit_source CHECK (
        (source_type = 'invoice_line'            AND invoice_line_item_id IS NOT NULL) OR
        (source_type = 'provider_usage'          AND provider_usage_record_id IS NOT NULL) OR
        (source_type = 'usage_adjustment'        AND usage_adjustment_id IS NOT NULL) OR
        (source_type = 'stripe_subscription'     AND stripe_invoice_id    IS NOT NULL)
    ),
    CONSTRAINT chk_op_credit_reverses CHECK (
        (entry_type = 'accrual' AND reverses_ledger_id IS NULL) OR
        (entry_type IN ('clawback', 'adjustment') AND reverses_ledger_id IS NOT NULL)
    )
);

-- One accrual per priced invoice line.
CREATE UNIQUE INDEX IF NOT EXISTS uq_op_credit_accrual_invoice_line
    ON purser.operator_credit_ledger(invoice_line_item_id)
    WHERE entry_type = 'accrual' AND source_type = 'invoice_line';
-- One accrual per provider-attributed storage usage slice.
CREATE UNIQUE INDEX IF NOT EXISTS uq_op_credit_accrual_provider_usage
    ON purser.operator_credit_ledger(provider_usage_record_id)
    WHERE entry_type = 'accrual' AND source_type = 'provider_usage';
-- One accrual per provider-attributed storage correction.
CREATE UNIQUE INDEX IF NOT EXISTS uq_op_credit_accrual_usage_adjustment
    ON purser.operator_credit_ledger(usage_adjustment_id)
    WHERE entry_type = 'accrual' AND source_type = 'usage_adjustment';
-- One accrual per Stripe subscription invoice (Stripe enforces uniqueness on
-- invoice_id; this index makes our writer idempotent on retry too).
CREATE UNIQUE INDEX IF NOT EXISTS uq_op_credit_accrual_stripe_invoice
    ON purser.operator_credit_ledger(stripe_invoice_id)
    WHERE entry_type = 'accrual' AND source_type = 'stripe_subscription';
-- One adjustment cancels a clawback: a returned reversal processed twice
-- cannot return the same clawback again.
CREATE UNIQUE INDEX IF NOT EXISTS uq_op_credit_adjustment_reverses
    ON purser.operator_credit_ledger (
        reverses_ledger_id ASC
    )
    WHERE entry_type = 'adjustment';

CREATE INDEX IF NOT EXISTS idx_op_credit_owner_status
    ON purser.operator_credit_ledger(cluster_owner_tenant_id, status);
CREATE INDEX IF NOT EXISTS idx_op_credit_invoice
    ON purser.operator_credit_ledger(invoice_id) WHERE invoice_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_op_credit_payout_batch
    ON purser.operator_credit_ledger(payout_batch_id) WHERE payout_batch_id IS NOT NULL;

-- Per-tenant operator vetting / KYC / payout-eligibility state. Keyed by
-- the owning tenant_id (Quartermaster's infrastructure_clusters.owner_tenant_id
-- joins here). Marketplace listings, CreateClusterSubscription, and the
-- credit ledger use status='approved' AND payout_eligible to decide whether
-- operator revenue is payable or held.
CREATE TABLE IF NOT EXISTS purser.cluster_owners (
    tenant_id UUID PRIMARY KEY,
    -- draft: row exists, KYC not started
    -- pending_review: KYC submitted, awaiting ops decision
    -- approved: vetted; marketplace clusters can be public + payouts eligible
    -- suspended: paused (TOS violation, payout dispute, etc.)
    status VARCHAR(32) NOT NULL DEFAULT 'draft',
    payout_eligible BOOLEAN NOT NULL DEFAULT FALSE,
    legal_entity_name VARCHAR(255),
    contact_email VARCHAR(255),
    -- ISO 3166-1 alpha-2 country code for tax routing.
    tax_country CHAR(2),
    tax_id VARCHAR(64),
    -- Free-form metadata for the KYC provider (Stripe Connect account id,
    -- Persona inquiry id, etc.). Schema-less by design — the provider
    -- contract dictates the fields.
    kyc_metadata JSONB NOT NULL DEFAULT '{}',
    payout_method VARCHAR(32),                -- bank_transfer | stripe_connect | manual | ...
    payout_metadata JSONB NOT NULL DEFAULT '{}',
    notes TEXT,
    approved_at TIMESTAMPTZ,
    approved_by UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_cluster_owners_status CHECK (status IN ('draft', 'pending_review', 'approved', 'suspended'))
);

CREATE INDEX IF NOT EXISTS idx_cluster_owners_status
    ON purser.cluster_owners(status);
CREATE INDEX IF NOT EXISTS idx_cluster_owners_payout_eligible
    ON purser.cluster_owners(tenant_id) WHERE payout_eligible = TRUE;

-- Operator payout batches. Billing records accruals in operator_credit_ledger;
-- settlement tooling inserts payout batches and advances ledger rows through
-- eligible / paid_out status when funds are released.
CREATE TABLE IF NOT EXISTS purser.operator_payouts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cluster_owner_tenant_id UUID NOT NULL,
    currency CHAR(3) NOT NULL,
    total_cents BIGINT NOT NULL DEFAULT 0,
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    method VARCHAR(32),
    external_reference VARCHAR(255),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    paid_at TIMESTAMPTZ,
    CONSTRAINT chk_op_payout_status CHECK (status IN ('pending', 'processing', 'paid', 'failed', 'cancelled'))
);

CREATE INDEX IF NOT EXISTS idx_op_payouts_owner_status
    ON purser.operator_payouts(cluster_owner_tenant_id, status);

-- Platform fee policy: effective-dated, optionally per-owner. NULL
-- cluster_owner_tenant_id is the global default for the kind.
CREATE TABLE IF NOT EXISTS purser.platform_fee_policy (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cluster_kind VARCHAR(32) NOT NULL,
    cluster_owner_tenant_id UUID,
    pricing_source VARCHAR(32),
    fee_basis_points INT NOT NULL DEFAULT 0,
    effective_from TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    effective_to TIMESTAMPTZ,
    notes TEXT,
    CONSTRAINT chk_platform_fee_kind CHECK (cluster_kind IN (
        'platform_official', 'tenant_private', 'third_party_marketplace'
    )),
    CONSTRAINT chk_platform_fee_window CHECK (effective_to IS NULL OR effective_to > effective_from),
    CONSTRAINT chk_platform_fee_bps CHECK (fee_basis_points >= 0 AND fee_basis_points <= 10000)
);

CREATE INDEX IF NOT EXISTS idx_platform_fee_lookup
    ON purser.platform_fee_policy(cluster_kind, cluster_owner_tenant_id, effective_from DESC)
    WHERE effective_to IS NULL;

-- ============================================================================
-- PREPAID BALANCE SYSTEM
-- ============================================================================
-- Balance-based billing for wallet accounts and agents
-- Supports pay-first, use-later model with crypto top-ups
-- ============================================================================

-- Current balance per tenant (one row per tenant/currency pair)
CREATE TABLE IF NOT EXISTS purser.prepaid_balances (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,

    -- ===== BALANCE STATE =====
    balance_cents BIGINT NOT NULL DEFAULT 0,          -- Current balance in cents
    -- Sub-cent residual from rated micro-events. Each prepaid deduction
    -- accumulates fractional cents here until they cross a whole-cent boundary,
    -- so per-event usage under €0.01 doesn't structurally leak revenue.
    -- Unit is 10^-6 of a unit currency (10,000 per cent), kept in [0, 10000).
    balance_remainder_micro BIGINT NOT NULL DEFAULT 0,
    -- Uppercase ISO 4217 code; readers match it exactly.
    currency VARCHAR(3) NOT NULL DEFAULT 'EUR',

    -- ===== ALERTS =====
    low_balance_threshold_cents BIGINT DEFAULT 500,   -- Alert when below €5

    created_at TIMESTAMPTZ DEFAULT NOW(),
    updated_at TIMESTAMPTZ DEFAULT NOW(),

    UNIQUE(tenant_id, currency),
    CONSTRAINT chk_prepaid_balances_currency_iso CHECK (currency ~ '^[A-Z]{3}$')
);

-- Transaction history for audit trail and debugging
CREATE TABLE IF NOT EXISTS purser.balance_transactions (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,

    -- ===== TRANSACTION DETAILS =====
    amount_cents BIGINT NOT NULL,                     -- Positive = top-up, negative = usage
    balance_after_cents BIGINT NOT NULL,              -- Balance after this transaction
    transaction_type VARCHAR(20) NOT NULL,            -- topup, usage, refund, adjustment
    description TEXT,

    -- ===== REFERENCES =====
    reference_id UUID,                                -- Links to crypto payment, usage record, etc.
    reference_type VARCHAR(50),                       -- crypto_payment, usage_record, manual_adjustment

    created_at TIMESTAMPTZ DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_prepaid_balances_tenant ON purser.prepaid_balances(tenant_id);
CREATE INDEX IF NOT EXISTS idx_balance_transactions_tenant ON purser.balance_transactions(tenant_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_balance_transactions_type ON purser.balance_transactions(transaction_type, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_balance_transactions_idempotency
    ON purser.balance_transactions(tenant_id, reference_type, reference_id)
    WHERE reference_type IS NOT NULL AND reference_id IS NOT NULL;

-- ============================================================================
-- PENDING TOP-UPS (Card Payments)
-- ============================================================================
-- Tracks checkout sessions for card-based prepaid balance top-ups.
-- Flow: User requests top-up → Stripe/Mollie checkout session created →
--       User pays → Webhook fires → Balance credited → Top-up marked complete.
-- ============================================================================

CREATE TABLE IF NOT EXISTS purser.pending_topups (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,

    -- ===== PAYMENT PROVIDER =====
    provider VARCHAR(20) NOT NULL,                -- stripe, mollie
    CONSTRAINT chk_topup_provider CHECK (provider IN ('stripe', 'mollie')),

    -- Provider-specific checkout/payment session ID
    -- Stripe: checkout session ID (cs_xxx)
    -- Mollie: payment ID (tr_xxx)
    checkout_id VARCHAR(255),

    -- ===== AMOUNT =====
    amount_cents BIGINT NOT NULL,                 -- Amount to credit on success
    currency VARCHAR(3) NOT NULL DEFAULT 'EUR',

    -- ===== STATUS & LIFECYCLE =====
    -- pending: checkout created, awaiting payment
    -- completed: payment received, balance credited
    -- failed: payment failed or cancelled by user
    -- expired: checkout session expired without payment
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    CONSTRAINT chk_topup_status CHECK (status IN ('pending', 'completed', 'failed', 'expired')),

    -- When the checkout session expires (Stripe: 24h default, Mollie: configurable)
    expires_at TIMESTAMPTZ NOT NULL,

    -- When the payment was completed (NULL until status = completed)
    completed_at TIMESTAMPTZ,

    -- Reference to balance_transaction created on completion
    balance_transaction_id UUID REFERENCES purser.balance_transactions(id),

    -- ===== BILLING DETAILS (optional) =====
    -- Captured from checkout for invoice generation
    billing_email VARCHAR(255),
    billing_name VARCHAR(255),
    billing_company VARCHAR(255),
    billing_vat_number VARCHAR(50),
    billing_address JSONB,

    created_at TIMESTAMPTZ DEFAULT NOW(),
    updated_at TIMESTAMPTZ DEFAULT NOW(),

    -- Unique constraint: one pending checkout per provider session
    UNIQUE(provider, checkout_id)
);

CREATE INDEX IF NOT EXISTS idx_pending_topups_tenant ON purser.pending_topups(tenant_id, status);
CREATE INDEX IF NOT EXISTS idx_pending_topups_checkout ON purser.pending_topups(provider, checkout_id);
CREATE INDEX IF NOT EXISTS idx_pending_topups_status ON purser.pending_topups(status, expires_at);

-- ============================================================================
-- USAGE TRACKING & METERING
-- ============================================================================

-- Canonical usage records for billing calculations and usage APIs
CREATE TABLE IF NOT EXISTS purser.usage_records (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    cluster_id VARCHAR(100) NOT NULL,
    
    -- ===== USAGE METRICS =====
    usage_type VARCHAR(64) NOT NULL,         -- canonical meter key or operational metric key
    unit VARCHAR(32) NOT NULL,
    dimensions JSONB NOT NULL DEFAULT '{}',
    dimension_key CHAR(64) NOT NULL,
    source_id VARCHAR(128) NOT NULL,
    report_id VARCHAR(64) NOT NULL,
    usage_value DECIMAL(20,6) NOT NULL DEFAULT 0,
    usage_details JSONB DEFAULT '{}',        -- Additional usage metadata
    -- value_kind labels the shape of usage_value. Rated billing rows are
    -- canonical 5-minute deltas; the writer must explicitly set 'delta'
    -- after passing the rated-meter validator. The fail-closed default
    -- catches any writer that bypasses validateUsageRecord — the row
    -- still lands (so debugging is possible) but billing excludes it
    -- because invoice aggregation requires value_kind = 'delta'.
    value_kind VARCHAR(20) NOT NULL DEFAULT 'ignored',
    
    -- ===== BILLING PERIOD =====
    period_start TIMESTAMP WITH TIME ZONE,   -- Granular start time
    period_end TIMESTAMP WITH TIME ZONE,     -- Granular end time
    granularity VARCHAR(20) NOT NULL DEFAULT 'minute_5',

    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW(),
    CONSTRAINT usage_records_dimensioned_window_key UNIQUE
        (tenant_id, cluster_id, source_id, usage_type, dimension_key, period_start, period_end)
);

CREATE TABLE IF NOT EXISTS purser.provider_usage_records (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    usage_tenant_id UUID NOT NULL,
    work_cluster_id VARCHAR(100) NOT NULL,
    provider_tenant_id VARCHAR(100) NOT NULL DEFAULT '',
    provider_cluster_id VARCHAR(100) NOT NULL DEFAULT '',
    usage_type VARCHAR(64) NOT NULL,
    unit VARCHAR(32) NOT NULL,
    usage_value DECIMAL(20,6) NOT NULL,
    dimensions JSONB NOT NULL DEFAULT '{}',
    dimension_key CHAR(64) NOT NULL,
    source_id VARCHAR(128) NOT NULL,
    report_id VARCHAR(64) NOT NULL,
    period_start TIMESTAMPTZ NOT NULL,
    period_end TIMESTAMPTZ NOT NULL,
    granularity VARCHAR(20) NOT NULL DEFAULT 'minute_5',
    value_kind VARCHAR(20) NOT NULL DEFAULT 'delta',
    source VARCHAR(64) NOT NULL DEFAULT 'kafka',
    usage_details JSONB NOT NULL DEFAULT '{}',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (
        usage_tenant_id, work_cluster_id,
        provider_tenant_id, provider_cluster_id,
        source_id, usage_type, dimension_key,
        period_start, period_end
    )
);

CREATE TABLE IF NOT EXISTS purser.usage_reports (
    report_id VARCHAR(64) PRIMARY KEY,
    report_kind VARCHAR(20) NOT NULL,
    source_id VARCHAR(128) NOT NULL,
    source_region VARCHAR(64) NOT NULL DEFAULT '',
    sequence BIGINT NOT NULL,
    tenant_id UUID NOT NULL,
    cluster_id VARCHAR(100) NOT NULL,
    period_start TIMESTAMPTZ NOT NULL,
    period_end TIMESTAMPTZ NOT NULL,
    complete BOOLEAN NOT NULL,
    received_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	CONSTRAINT chk_usage_reports_kind CHECK (report_kind IN ('finalized', 'reservation', 'window_complete')),
    UNIQUE (source_id, tenant_id, cluster_id, report_kind, sequence)
);

CREATE TABLE IF NOT EXISTS purser.usage_report_quarantine (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    report_id VARCHAR(64),
    source_id VARCHAR(128) NOT NULL DEFAULT '',
    tenant_id UUID,
    rejected_reason VARCHAR(100) NOT NULL,
    source_topic TEXT NOT NULL DEFAULT '',
    source_partition INTEGER,
    source_offset BIGINT,
    raw_payload JSONB NOT NULL DEFAULT '{}',
    rejected_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS purser.usage_reservations (
    tenant_id UUID NOT NULL,
    source_id VARCHAR(128) NOT NULL,
    cluster_id VARCHAR(100) NOT NULL,
    sequence BIGINT NOT NULL,
    report_id VARCHAR(64) NOT NULL,
    period_start TIMESTAMPTZ NOT NULL,
    period_end TIMESTAMPTZ NOT NULL,
    meters JSONB NOT NULL,
    reserved_amount_micro BIGINT NOT NULL DEFAULT 0,
    currency CHAR(3) NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, source_id, cluster_id)
);

CREATE INDEX IF NOT EXISTS idx_usage_reservations_tenant_currency_recent
    ON purser.usage_reservations (tenant_id, currency, updated_at DESC)
    INCLUDE (reserved_amount_micro);

-- Marginal prepaid settlements against a billing-period cumulative rating.
-- The report key makes retries idempotent; amount_micro preserves sub-cent
-- precision and may be negative when an explicit correction creates credit.
CREATE TABLE IF NOT EXISTS purser.prepaid_usage_settlements (
    report_id VARCHAR(64) PRIMARY KEY,
    tenant_id UUID NOT NULL,
    billing_period_start TIMESTAMPTZ NOT NULL,
    billing_period_end TIMESTAMPTZ NOT NULL,
    amount_micro BIGINT NOT NULL,
    cumulative_amount_micro BIGINT NOT NULL,
    currency CHAR(3) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_prepaid_usage_settlements_tenant_period
    ON purser.prepaid_usage_settlements (tenant_id, billing_period_start, billing_period_end);
CREATE INDEX IF NOT EXISTS idx_prepaid_usage_settlements_recent
    ON purser.prepaid_usage_settlements (tenant_id, created_at ASC);

CREATE TABLE IF NOT EXISTS purser.metering_sources (
    source_id VARCHAR(128) PRIMARY KEY,
    region VARCHAR(64) NOT NULL DEFAULT '',
    active_from TIMESTAMPTZ NOT NULL,
    active_until TIMESTAMPTZ,
    required BOOLEAN NOT NULL DEFAULT TRUE,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS purser.metering_windows (
    source_id VARCHAR(128) NOT NULL REFERENCES purser.metering_sources(source_id),
    period_start TIMESTAMPTZ NOT NULL,
    period_end TIMESTAMPTZ NOT NULL,
    complete BOOLEAN NOT NULL,
    report_count BIGINT NOT NULL DEFAULT 0,
    observed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (source_id, period_start, period_end)
);

CREATE TABLE IF NOT EXISTS purser.metering_anomalies (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    source_id VARCHAR(128) NOT NULL,
    tenant_id UUID,
    cluster_id VARCHAR(100),
    anomaly_type VARCHAR(64) NOT NULL,
    source_event_id VARCHAR(255) NOT NULL,
    details JSONB NOT NULL DEFAULT '{}',
    status VARCHAR(20) NOT NULL DEFAULT 'open',
    resolution_reason TEXT,
    resolved_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (source_id, anomaly_type, source_event_id),
    CONSTRAINT chk_metering_anomalies_status CHECK (status IN ('open', 'resolved', 'ignored'))
);

CREATE TABLE IF NOT EXISTS purser.usage_adjustments (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    cluster_id VARCHAR(100) NOT NULL DEFAULT '',
    usage_type VARCHAR(64) NOT NULL,
    unit VARCHAR(32) NOT NULL DEFAULT 'unit',
    dimensions JSONB NOT NULL DEFAULT '{}',
    dimension_key CHAR(64) NOT NULL DEFAULT repeat('0', 64),
    delta_value DECIMAL(20,6) NOT NULL,
    period_start TIMESTAMPTZ NOT NULL,
    period_end TIMESTAMPTZ NOT NULL,
    value_kind VARCHAR(20) NOT NULL DEFAULT 'correction_delta',
    status VARCHAR(20) NOT NULL DEFAULT 'applied',
    source_system VARCHAR(64) NOT NULL,
    source_id VARCHAR(255) NOT NULL,
    reason VARCHAR(255),
    details JSONB NOT NULL DEFAULT '{}',
    applied_invoice_id UUID REFERENCES purser.billing_invoices(id) ON DELETE SET NULL,
    balance_transaction_id UUID REFERENCES purser.balance_transactions(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (source_system, source_id),
    CONSTRAINT chk_usage_adjustments_status CHECK (status IN ('applied', 'ignored', 'pending')),
    CONSTRAINT chk_usage_adjustments_value_kind CHECK (value_kind = 'correction_delta')
);

-- What a tenant's open billing phase used so far, by meter and dimension,
-- counting the usage and corrections that reached Purser before
-- counted_before. Derived from usage_records and usage_adjustments: drafts add
-- only later usage to it, and a missing row is counted again from the start.
CREATE TABLE IF NOT EXISTS purser.usage_running_totals (
    tenant_id UUID PRIMARY KEY,
    window_start TIMESTAMPTZ NOT NULL,
    window_end TIMESTAMPTZ NOT NULL,
    chain_from TIMESTAMPTZ NOT NULL,
    counted_before TIMESTAMPTZ NOT NULL,
    totals JSONB NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- ============================================================================
-- USAGE TRACKING INDEXES
-- ============================================================================

CREATE INDEX IF NOT EXISTS idx_purser_usage_records_lookup ON purser.usage_records(tenant_id, cluster_id, usage_type);
CREATE INDEX IF NOT EXISTS idx_purser_usage_records_created_at_range ON purser.usage_records(created_at ASC);
CREATE INDEX IF NOT EXISTS idx_purser_usage_records_period ON purser.usage_records(tenant_id, period_start, period_end);
-- A document or settlement is rated without a lock; its writing transaction reads
-- only what reached Purser recently, through this index and its siblings on
-- usage_adjustments and prepaid_usage_settlements.
CREATE INDEX IF NOT EXISTS idx_purser_usage_records_received ON purser.usage_records(tenant_id, created_at ASC);
CREATE INDEX IF NOT EXISTS idx_purser_usage_records_granularity_period ON purser.usage_records(tenant_id, granularity, period_start, period_end);
CREATE INDEX IF NOT EXISTS idx_purser_usage_records_allowance
    ON purser.usage_records(tenant_id, usage_type, value_kind, granularity, period_start, period_end);
CREATE INDEX IF NOT EXISTS idx_provider_usage_provider_period
    ON purser.provider_usage_records(provider_tenant_id, period_start, period_end);
CREATE INDEX IF NOT EXISTS idx_provider_usage_tenant_period
    ON purser.provider_usage_records(usage_tenant_id, period_start, period_end);
CREATE INDEX IF NOT EXISTS idx_provider_usage_provider_cluster
    ON purser.provider_usage_records(provider_cluster_id, usage_type, period_start);
CREATE INDEX IF NOT EXISTS idx_usage_reports_source_period
    ON purser.usage_reports(source_id, period_start, period_end);
CREATE INDEX IF NOT EXISTS idx_usage_report_quarantine_source
    ON purser.usage_report_quarantine(source_id, rejected_at DESC);
CREATE INDEX IF NOT EXISTS idx_metering_anomalies_open
    ON purser.metering_anomalies(source_id, tenant_id, created_at)
    WHERE status = 'open';
CREATE INDEX IF NOT EXISTS idx_usage_adjustments_invoice_lookup
    ON purser.usage_adjustments(tenant_id, period_start, period_end, status);
CREATE INDEX IF NOT EXISTS idx_usage_adjustments_received
    ON purser.usage_adjustments(tenant_id, created_at ASC);
CREATE INDEX IF NOT EXISTS idx_usage_adjustments_allowance
    ON purser.usage_adjustments(tenant_id, usage_type, value_kind, status, period_start, period_end);
CREATE INDEX IF NOT EXISTS idx_usage_adjustments_source
    ON purser.usage_adjustments(source_system, source_id);
CREATE INDEX IF NOT EXISTS idx_purser_billing_invoices_period ON purser.billing_invoices(tenant_id, status, period_start);
CREATE INDEX IF NOT EXISTS idx_purser_billing_invoices_tenant_status_due ON purser.billing_invoices(tenant_id, status, due_date);
CREATE UNIQUE INDEX IF NOT EXISTS idx_purser_billing_invoices_tenant_period_unique
    ON purser.billing_invoices(tenant_id, period_start)
    WHERE period_start IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_purser_billing_payments_invoice_id ON purser.billing_payments(invoice_id);
CREATE INDEX IF NOT EXISTS idx_purser_billing_payments_tx_id ON purser.billing_payments(tx_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_purser_billing_payments_tx_unique
    ON purser.billing_payments(tx_id)
    WHERE tx_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_purser_billing_payments_pending_invoice_method
    ON purser.billing_payments(invoice_id, method)
    WHERE status = 'pending' AND tx_id IS NULL;

-- ============================================================================
-- BILLING & SUBSCRIPTION INDEXES
-- ============================================================================

CREATE INDEX IF NOT EXISTS idx_purser_billing_tiers_active ON purser.billing_tiers(is_active, tier_level);
CREATE INDEX IF NOT EXISTS idx_purser_billing_tiers_enterprise ON purser.billing_tiers(is_enterprise);
CREATE UNIQUE INDEX IF NOT EXISTS idx_purser_billing_tiers_default_prepaid ON purser.billing_tiers((1)) WHERE is_default_prepaid = true;
CREATE UNIQUE INDEX IF NOT EXISTS idx_purser_billing_tiers_default_postpaid ON purser.billing_tiers((1)) WHERE is_default_postpaid = true;
CREATE INDEX IF NOT EXISTS idx_purser_tenant_subscriptions_tenant ON purser.tenant_subscriptions(tenant_id);
CREATE INDEX IF NOT EXISTS idx_purser_tenant_subscriptions_tier ON purser.tenant_subscriptions(tier_id);
CREATE INDEX IF NOT EXISTS idx_purser_tenant_subscriptions_status ON purser.tenant_subscriptions(status);
CREATE INDEX IF NOT EXISTS idx_purser_tenant_subscriptions_billing_date_range ON purser.tenant_subscriptions(next_billing_date ASC);
-- The verification reminder sweep reads recent sign-ups in sign-up order.
CREATE INDEX IF NOT EXISTS idx_tenant_subscriptions_reminder_window
    ON purser.tenant_subscriptions(created_at ASC, tenant_id ASC) INCLUDE (tier_id)
    WHERE status <> 'cancelled';

-- ============================================================================
-- CLUSTER MARKETPLACE PRICING
-- ============================================================================
-- Per-cluster pricing configuration for marketplace clusters
-- Supports independent pricing models, Stripe integration, and tier requirements
-- ============================================================================

CREATE TABLE IF NOT EXISTS purser.cluster_pricing (
    -- ===== IDENTITY =====
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cluster_id VARCHAR(100) NOT NULL UNIQUE,

    -- ===== PRICING MODEL =====
    -- Determines how this cluster bills subscribers:
    --   'free_unmetered'  - No charge, quota enforcement only
    --   'metered'         - Usage-based billing (bandwidth/minutes/storage)
    --   'monthly'         - Fixed monthly subscription fee
    --   'tier_inherit'    - Inherits pricing from subscriber's billing tier (default)
    --   'custom'          - Per-agreement enterprise pricing
    pricing_model VARCHAR(20) NOT NULL DEFAULT 'tier_inherit',

    -- ===== STRIPE INTEGRATION =====
    stripe_product_id VARCHAR(255),        -- Stripe Product ID for this cluster
    stripe_price_id_monthly VARCHAR(255),  -- Stripe Price ID for monthly model
    -- Stripe meter event_name (NOT the mtr_xxx ID). This is the value
    -- passed as BillingMeterEventParams.EventName when firing meter
    -- events. The Stripe Billing Meter has both an id (mtr_xxx) and an
    -- event_name (the customer-facing string); usage events route by
    -- event_name. Setting the wrong value here drops the events on the
    -- floor.
    stripe_meter_event_name VARCHAR(255),

    -- ===== BASE PRICING (for 'monthly' model) =====
    base_price DECIMAL(10,2) DEFAULT 0.00,
    currency VARCHAR(3) DEFAULT 'EUR',

    -- ===== METERED RATES (override tenant tier rates) =====
    -- Format: per-meter object with model and unit_price required, plus
    -- optional included_quantity and config. Meter names
    -- are canonical usage_type keys, not a fixed enum:
    --   {
    --     "delivered_minutes":        {"unit_price": "0.0005", "model": "tiered_graduated", "included_quantity": "0"},
    --     "storage_gb_seconds_cold":  {"unit_price": "0.030", "model": "all_usage"},
    --     "ai_transcription_minutes": {"unit_price": "0.02", "model": "all_usage"}
    --   }
    -- Validated at write time by Purser's shared pricing validator.
    metered_rates JSONB DEFAULT '{}',

    -- ===== VISIBILITY & ACCESS RULES =====
    -- Minimum tier level required to see/subscribe to this cluster
    -- 0=no subscription required, 1=free, 2=supporter, 3=developer, 4=production, 5=enterprise
    required_tier_level INT DEFAULT 0,
    -- is_platform_official moved to Quartermaster (infrastructure_clusters.is_platform_official)
    allow_free_tier BOOLEAN DEFAULT FALSE,       -- If platform_official, allow free tier access

    -- ===== DEFAULT QUOTAS (billing metadata only) =====
    -- Format: {"retention_days": 7}
    default_quotas JSONB DEFAULT '{}',

    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW(),

    CONSTRAINT chk_cluster_pricing_model CHECK (pricing_model IN ('free_unmetered', 'metered', 'monthly', 'tier_inherit', 'custom'))
);

CREATE INDEX IF NOT EXISTS idx_purser_cluster_pricing_model ON purser.cluster_pricing(pricing_model);
CREATE INDEX IF NOT EXISTS idx_purser_cluster_pricing_tier_level ON purser.cluster_pricing(required_tier_level);
-- A Stripe meter is owned by exactly one cluster; collisions would mis-route
-- usage events. Partial index permits NULLs (clusters with no metered model).
CREATE UNIQUE INDEX IF NOT EXISTS idx_cluster_pricing_stripe_meter
    ON purser.cluster_pricing(stripe_meter_event_name)
    WHERE stripe_meter_event_name IS NOT NULL;

-- At-least-once delivery surface for Stripe meter events. Rows are written
-- inside the invoice finalization tx; an async flusher reads pending rows
-- (sent_at IS NULL) and pushes to Stripe. UNIQUE (tenant, cluster, meter,
-- period) makes re-running finalization a no-op.
CREATE TABLE IF NOT EXISTS purser.stripe_meter_events_outbox (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    cluster_id VARCHAR(100) NOT NULL DEFAULT '',
    meter VARCHAR(64) NOT NULL,
    stripe_meter_event_name VARCHAR(255) NOT NULL,
    quantity NUMERIC(20,6) NOT NULL,
    dimensions JSONB NOT NULL DEFAULT '{}',
    period_start TIMESTAMPTZ NOT NULL,
    period_end TIMESTAMPTZ NOT NULL,
    invoice_id UUID REFERENCES purser.billing_invoices(id) ON DELETE SET NULL,
    -- Nullable only for v0.2 outbox rows carried across the v0.3 upgrade;
    -- every v0.3 writer supplies the permanent invoice line identity.
    invoice_line_item_id UUID REFERENCES purser.invoice_line_items(id) ON DELETE CASCADE,
    sent_at TIMESTAMPTZ,
    attempt_count INT NOT NULL DEFAULT 0,
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_stripe_meter_events_outbox_invoice_line
    ON purser.stripe_meter_events_outbox(invoice_line_item_id, stripe_meter_event_name);
CREATE INDEX IF NOT EXISTS idx_stripe_meter_events_outbox_pending_range
    ON purser.stripe_meter_events_outbox(created_at ASC)
    WHERE sent_at IS NULL;

-- Customer invoice notifications are part of invoice finalization, not an
-- ephemeral post-commit side effect. The outbox row is created in the same
-- transaction as the permanent invoice and line-item snapshot. Purser workers
-- lease and retry delivery; drafts and manual-review holds never enter it.
CREATE TABLE IF NOT EXISTS purser.invoice_email_outbox (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    invoice_id UUID NOT NULL REFERENCES purser.billing_invoices(id) ON DELETE CASCADE,
    tenant_id UUID NOT NULL,
    recipient TEXT NOT NULL,
    notification_type VARCHAR(32) NOT NULL DEFAULT 'invoice_created',
    reminder_stage INT NOT NULL DEFAULT 0,
    claimed_at TIMESTAMPTZ,
    lease_token UUID,
    attempts INT NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_error TEXT,
    sent_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_invoice_email_outbox_notification
    ON purser.invoice_email_outbox(invoice_id, notification_type, reminder_stage);
CREATE INDEX IF NOT EXISTS idx_invoice_email_outbox_pending_range
    ON purser.invoice_email_outbox(next_attempt_at ASC, created_at)
    WHERE sent_at IS NULL;

-- Effective-dated audit trail of cluster pricing config. Rating reads the row
-- effective at period_start so a mid-period repricing remains visible
-- per-version on the invoice. The trigger below maintains the timeline.
CREATE TABLE IF NOT EXISTS purser.cluster_pricing_history (
    version_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cluster_id VARCHAR(100) NOT NULL,
    pricing_model VARCHAR(20) NOT NULL,
    stripe_product_id VARCHAR(255),
    stripe_price_id_monthly VARCHAR(255),
    stripe_meter_event_name VARCHAR(255),
    base_price DECIMAL(10,2) NOT NULL DEFAULT 0,
    currency VARCHAR(3) NOT NULL DEFAULT 'EUR',
    metered_rates JSONB NOT NULL DEFAULT '{}',
    required_tier_level INT NOT NULL DEFAULT 0,
    allow_free_tier BOOLEAN NOT NULL DEFAULT FALSE,
    default_quotas JSONB NOT NULL DEFAULT '{}',
    effective_from TIMESTAMPTZ NOT NULL,
    effective_to TIMESTAMPTZ,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_cluster_pricing_history_model
        CHECK (pricing_model IN ('free_unmetered', 'metered', 'monthly', 'tier_inherit', 'custom')),
    CONSTRAINT chk_cluster_pricing_history_window
        CHECK (effective_to IS NULL OR effective_to > effective_from)
);

CREATE INDEX IF NOT EXISTS idx_cluster_pricing_history_cluster_open
    ON purser.cluster_pricing_history(cluster_id)
    WHERE effective_to IS NULL;
CREATE INDEX IF NOT EXISTS idx_cluster_pricing_history_cluster_window
    ON purser.cluster_pricing_history(cluster_id, effective_from DESC);

CREATE OR REPLACE FUNCTION purser.cluster_pricing_history_record()
RETURNS TRIGGER AS $$
BEGIN
    UPDATE purser.cluster_pricing_history
        SET effective_to = NOW()
        WHERE cluster_id = NEW.cluster_id
          AND effective_to IS NULL;
    INSERT INTO purser.cluster_pricing_history (
        cluster_id, pricing_model,
        stripe_product_id, stripe_price_id_monthly, stripe_meter_event_name,
        base_price, currency, metered_rates,
        required_tier_level, allow_free_tier, default_quotas,
        effective_from
    ) VALUES (
        NEW.cluster_id, NEW.pricing_model,
        NEW.stripe_product_id, NEW.stripe_price_id_monthly, NEW.stripe_meter_event_name,
        NEW.base_price, NEW.currency, NEW.metered_rates,
        NEW.required_tier_level, NEW.allow_free_tier, NEW.default_quotas,
        NOW()
    );
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_cluster_pricing_history ON purser.cluster_pricing;
CREATE TRIGGER trg_cluster_pricing_history
    AFTER INSERT OR UPDATE ON purser.cluster_pricing
    FOR EACH ROW EXECUTE FUNCTION purser.cluster_pricing_history_record();

CREATE INDEX IF NOT EXISTS idx_purser_tenant_subscriptions_stripe_customer ON purser.tenant_subscriptions(stripe_customer_id);
CREATE INDEX IF NOT EXISTS idx_purser_tenant_subscriptions_stripe_subscription ON purser.tenant_subscriptions(stripe_subscription_id);

-- ============================================================================
-- MOLLIE PAYMENT INFRASTRUCTURE
-- ============================================================================

-- Mollie customer mapping (one Mollie customer per tenant)
CREATE TABLE IF NOT EXISTS purser.mollie_customers (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL UNIQUE,
    mollie_customer_id VARCHAR(50) NOT NULL UNIQUE,
    created_at TIMESTAMPTZ DEFAULT NOW()
);

-- Mollie mandates (payment authorization for recurring charges)
CREATE TABLE IF NOT EXISTS purser.mollie_mandates (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    mollie_customer_id VARCHAR(50) NOT NULL,
    mollie_mandate_id VARCHAR(50) NOT NULL UNIQUE,
    status VARCHAR(20) NOT NULL DEFAULT 'pending',  -- pending, valid, invalid, revoked
    method VARCHAR(50) NOT NULL,                     -- directdebit, creditcard, ideal (first payment only)
    details JSONB DEFAULT '{}',                      -- Bank account/card details from Mollie
    created_at TIMESTAMPTZ DEFAULT NOW(),
    updated_at TIMESTAMPTZ DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_purser_mollie_customers_tenant ON purser.mollie_customers(tenant_id);
CREATE INDEX IF NOT EXISTS idx_purser_mollie_mandates_tenant ON purser.mollie_mandates(tenant_id);
CREATE INDEX IF NOT EXISTS idx_purser_mollie_mandates_customer ON purser.mollie_mandates(mollie_customer_id);
CREATE INDEX IF NOT EXISTS idx_purser_mollie_mandates_status ON purser.mollie_mandates(status);
CREATE INDEX IF NOT EXISTS idx_purser_tenant_subscriptions_mollie ON purser.tenant_subscriptions(mollie_subscription_id);

-- ============================================================================
-- CLUSTER SUBSCRIPTION TRACKING (PAID CLUSTERS)
-- ============================================================================
-- Tracks Stripe subscriptions for paid cluster access.
-- ============================================================================ 

CREATE TABLE IF NOT EXISTS purser.cluster_subscriptions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    cluster_id VARCHAR(100) NOT NULL,
    status VARCHAR(50) NOT NULL DEFAULT 'pending_payment', -- active, pending_payment, cancelled, past_due, suspended
    stripe_customer_id VARCHAR(255),
    stripe_subscription_id VARCHAR(255),
    stripe_subscription_status VARCHAR(50),
    stripe_current_period_end TIMESTAMPTZ,
    checkout_session_id VARCHAR(255),
    created_at TIMESTAMPTZ DEFAULT NOW(),
    updated_at TIMESTAMPTZ DEFAULT NOW(),
    cancelled_at TIMESTAMPTZ,
    -- Last activation of a Purser-invoiced monthly subscription; its fee is
    -- prorated over the active time from here. NULL means created_at.
    activated_at TIMESTAMPTZ,
    UNIQUE(tenant_id, cluster_id)
);

CREATE INDEX IF NOT EXISTS idx_purser_cluster_subscriptions_tenant ON purser.cluster_subscriptions(tenant_id);
CREATE INDEX IF NOT EXISTS idx_purser_cluster_subscriptions_cluster ON purser.cluster_subscriptions(cluster_id);
CREATE INDEX IF NOT EXISTS idx_purser_cluster_subscriptions_stripe_sub ON purser.cluster_subscriptions(stripe_subscription_id);
-- Operator check of billed cluster subscriptions, read in (tenant, cluster) order.
CREATE INDEX IF NOT EXISTS idx_purser_cluster_subscriptions_billed_range
    ON purser.cluster_subscriptions(tenant_id ASC, cluster_id ASC)
    INCLUDE (status, stripe_subscription_id, activated_at, created_at, updated_at)
    WHERE status IN ('active', 'past_due');

-- Closed active spans remain billable after the current subscription is reactivated.
CREATE TABLE IF NOT EXISTS purser.cluster_subscription_active_periods (
    tenant_id UUID NOT NULL,
    cluster_id VARCHAR(100) NOT NULL,
    active_from TIMESTAMPTZ NOT NULL,
    active_until TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, cluster_id, active_from),
    CHECK (active_until >= active_from)
);

CREATE OR REPLACE FUNCTION purser.preserve_cluster_subscription_active_period()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.stripe_subscription_id IS NULL AND OLD.status = 'cancelled'
       AND NEW.status = 'active' AND OLD.cancelled_at IS NOT NULL THEN
        INSERT INTO purser.cluster_subscription_active_periods (tenant_id, cluster_id, active_from, active_until)
        VALUES (OLD.tenant_id, OLD.cluster_id, COALESCE(OLD.activated_at, OLD.created_at), OLD.cancelled_at)
        ON CONFLICT (tenant_id, cluster_id, active_from) DO NOTHING;
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_cluster_subscription_active_period ON purser.cluster_subscriptions;
CREATE TRIGGER trg_cluster_subscription_active_period
    BEFORE UPDATE OF status ON purser.cluster_subscriptions
    FOR EACH ROW EXECUTE FUNCTION purser.preserve_cluster_subscription_active_period();

-- ============================================================================
-- WEBHOOK IDEMPOTENCY
-- ============================================================================
-- Prevents duplicate processing of webhooks (Stripe/Mollie may retry).
-- Each webhook event is recorded by provider + event_id (e.g., Stripe evt_xxx).
-- ============================================================================

CREATE TABLE IF NOT EXISTS purser.webhook_events (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    provider VARCHAR(50) NOT NULL,           -- stripe, mollie
    event_id VARCHAR(255) NOT NULL,          -- Provider's unique event identifier
    event_type VARCHAR(100),                 -- checkout.session.completed, etc.
    processed_at TIMESTAMPTZ DEFAULT NOW(),
    UNIQUE(provider, event_id)
);

CREATE INDEX IF NOT EXISTS idx_purser_webhook_events_provider ON purser.webhook_events(provider, processed_at DESC);

-- ============================================================================
-- X402 PROTOCOL SUPPORT
-- ============================================================================
-- EIP-3009 "Transfer With Authorization" for programmatic USDC payments.
-- Enables AI agents to top up balance without human intervention.
-- Only USDC/EURC supported (EIP-3009 tokens). ETH/LPT use deposit flow.
-- ============================================================================

CREATE UNIQUE INDEX IF NOT EXISTS idx_tenant_subscriptions_x402_address_index
    ON purser.tenant_subscriptions(x402_address_xpub, x402_address_index)
    WHERE x402_address_index IS NOT NULL;

-- Nonce tracking to prevent replay attacks
-- Each EIP-3009 authorization has a unique nonce that can only be used once
CREATE TABLE IF NOT EXISTS purser.x402_nonces (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),

    -- Network + payer address + nonce = unique authorization
    network VARCHAR(20) NOT NULL,                 -- base, base-sepolia
    payer_address VARCHAR(42) NOT NULL,           -- 0x-prefixed address that signed
    nonce VARCHAR(78) NOT NULL,                   -- uint256 as hex string

    -- Embedded settlement hashes are computed and stored before broadcast;
    -- status advances to pending only after eth_sendRawTransaction acknowledges.
    tx_hash VARCHAR(66),                          -- Transaction hash (0x + 64 hex)
    tenant_id UUID NOT NULL,                      -- Tenant that received credit
    amount_cents BIGINT NOT NULL,                 -- Amount credited in cents
    settled_at TIMESTAMPTZ DEFAULT NOW(),         -- Row created at; pre-dates broadcast for 'submitting'
    submitted_at TIMESTAMPTZ,                     -- Set when eth_sendRawTransaction returns ok
    last_submit_attempt_at TIMESTAMPTZ,           -- Lease/timestamp for submit or resubmit attempts

    -- Durable signed payload (X402PaymentPayload as JSON). Used to verify
    -- idempotent retries and to resubmit a still-unused authorization if an
    -- earlier broadcast attempt failed before tx_hash was recorded.
    auth_payload JSONB,

    -- Reconciliation: track on-chain confirmation
    -- submitting: durable intent written; chain broadcast not yet acknowledged
    -- pending: tx submitted; no balance credit exists yet
    -- confirmed: receipt succeeded at required depth and balance credit committed
    -- failed: tx reverted or timed out without creating spendable credit
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    confirmed_at TIMESTAMPTZ,
    block_number BIGINT,
    gas_used BIGINT,
    failure_reason TEXT,
    client_ip INET,
    rollup_applied_at TIMESTAMPTZ,
    rollup_reversed_at TIMESTAMPTZ,

    UNIQUE(network, payer_address, nonce)
);

CREATE INDEX IF NOT EXISTS idx_x402_nonces_tenant ON purser.x402_nonces(tenant_id);
CREATE INDEX IF NOT EXISTS idx_x402_nonces_payer ON purser.x402_nonces(payer_address, network);
CREATE INDEX IF NOT EXISTS idx_x402_nonces_pending ON purser.x402_nonces(status, settled_at) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_x402_nonces_submitting_range ON purser.x402_nonces(settled_at ASC) WHERE status = 'submitting';
-- Operator x402 diagnostics count payments created within a window.
CREATE INDEX IF NOT EXISTS idx_x402_nonces_settled_range
    ON purser.x402_nonces(settled_at ASC) INCLUDE (network, status, amount_cents);

-- Immutable x402 v2 offers. A signed EIP-3009 authorization does not carry a
-- FrameWorks tenant ID, so the quote binds the accepted requirements to the
-- tenant, resource, receiving address, amount, asset, chain, FX rate and
-- expiry before a facilitator is allowed to submit it.
CREATE TABLE IF NOT EXISTS purser.x402_payment_quotes (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    resource TEXT NOT NULL,
    resource_class VARCHAR(32) NOT NULL,
    network VARCHAR(64) NOT NULL,
    asset VARCHAR(42) NOT NULL,
    pay_to VARCHAR(42) NOT NULL,
    amount_atomic NUMERIC(78, 0) NOT NULL CHECK (amount_atomic > 0),
    credit_amount_cents BIGINT NOT NULL CHECK (credit_amount_cents > 0),
    credit_currency CHAR(3) NOT NULL DEFAULT 'EUR',
    requirements_json JSONB NOT NULL,
    status VARCHAR(24) NOT NULL DEFAULT 'offered' CHECK (
        status IN ('offered', 'claiming', 'settling', 'unknown', 'confirmed', 'expired', 'failed')
    ),
    claim_token UUID,
    claim_expires_at TIMESTAMPTZ,
    payment_fingerprint VARCHAR(64),
    provider VARCHAR(32),
    provider_transaction_id VARCHAR(255),
    failure_reason TEXT,
    expires_at TIMESTAMPTZ NOT NULL,
	tax_document_kind VARCHAR(16) NOT NULL DEFAULT 'simplified' CHECK (tax_document_kind IN ('simplified', 'full')),
	tax_profile_snapshot JSONB NOT NULL DEFAULT '{}'::jsonb,
    confirmed_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_x402_quotes_tenant_created
    ON purser.x402_payment_quotes(tenant_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_x402_quotes_reconcile
    ON purser.x402_payment_quotes(status, updated_at)
    WHERE status IN ('claiming', 'settling', 'unknown');
CREATE UNIQUE INDEX IF NOT EXISTS idx_x402_quotes_payment_fingerprint
    ON purser.x402_payment_quotes(payment_fingerprint)
    WHERE payment_fingerprint IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_x402_quotes_provider_transaction
    ON purser.x402_payment_quotes(provider, provider_transaction_id)
    WHERE provider IS NOT NULL AND provider_transaction_id IS NOT NULL;

ALTER TABLE purser.x402_nonces
    ADD COLUMN IF NOT EXISTS quote_id UUID REFERENCES purser.x402_payment_quotes(id),
    ADD COLUMN IF NOT EXISTS settlement_provider VARCHAR(32),
    ADD COLUMN IF NOT EXISTS provider_transaction_id VARCHAR(255);

CREATE UNIQUE INDEX IF NOT EXISTS idx_x402_nonces_quote
    ON purser.x402_nonces(quote_id)
    WHERE quote_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS purser.x402_settlement_attempts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    settlement_id UUID NOT NULL REFERENCES purser.x402_nonces(id),
    attempt_number INTEGER NOT NULL DEFAULT 1 CHECK (attempt_number > 0),
    network VARCHAR(20) NOT NULL,
    chain_id BIGINT NOT NULL CHECK (chain_id > 0),
    relayer_address VARCHAR(42) NOT NULL,
    relayer_nonce BIGINT NOT NULL CHECK (relayer_nonce >= 0),
    signed_raw_transaction BYTEA NOT NULL,
    transaction_hash VARCHAR(66) NOT NULL,
    gas_limit BIGINT NOT NULL CHECK (gas_limit > 0),
    max_fee_per_gas NUMERIC(78,0) NOT NULL CHECK (max_fee_per_gas > 0),
    max_priority_fee_per_gas NUMERIC(78,0) NOT NULL CHECK (max_priority_fee_per_gas >= 0),
    state VARCHAR(24) NOT NULL DEFAULT 'prepared' CHECK (
        state IN ('prepared', 'broadcast_unknown', 'broadcast', 'confirmed', 'reverted', 'replaced')
    ),
    broadcast_attempts INTEGER NOT NULL DEFAULT 0 CHECK (broadcast_attempts >= 0),
    last_error TEXT,
    prepared_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    first_broadcast_at TIMESTAMPTZ,
    last_broadcast_at TIMESTAMPTZ,
    confirmed_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (settlement_id, attempt_number),
    UNIQUE (network, relayer_address, relayer_nonce),
    UNIQUE (transaction_hash)
);

CREATE INDEX IF NOT EXISTS idx_x402_settlement_attempts_reconcile
    ON purser.x402_settlement_attempts(state, updated_at)
    WHERE state IN ('prepared', 'broadcast_unknown', 'broadcast');

-- Conditions such as a consumed authorization without a recoverable
-- transaction hash require durable operator action rather than log scraping.
CREATE TABLE IF NOT EXISTS purser.crypto_accounting_anomalies (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    kind VARCHAR(64) NOT NULL,
    network VARCHAR(64) NOT NULL,
    reference_type VARCHAR(64) NOT NULL,
    reference_id VARCHAR(255) NOT NULL,
    amount_cents BIGINT NOT NULL DEFAULT 0,
    currency CHAR(3) NOT NULL DEFAULT 'EUR',
    detail TEXT NOT NULL,
    evidence_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    status VARCHAR(16) NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'resolved')),
    occurrences INTEGER NOT NULL DEFAULT 1 CHECK (occurrences > 0),
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    resolved_at TIMESTAMPTZ,
    resolved_by UUID,
    resolution_note TEXT,
    UNIQUE(kind, reference_type, reference_id)
);

CREATE INDEX IF NOT EXISTS idx_crypto_accounting_anomalies_open_range
    ON purser.crypto_accounting_anomalies(last_seen_at ASC, tenant_id)
    WHERE status = 'open';

CREATE TABLE IF NOT EXISTS purser.x402_rate_limit_windows (
    scope VARCHAR(32) NOT NULL,
    identity_hash BYTEA NOT NULL,
    window_started_at TIMESTAMPTZ NOT NULL,
    request_count INTEGER NOT NULL CHECK (request_count > 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY(scope, identity_hash, window_started_at)
);

CREATE INDEX IF NOT EXISTS idx_x402_rate_limit_windows_expiry_range
    ON purser.x402_rate_limit_windows(window_started_at ASC);

CREATE TABLE IF NOT EXISTS purser.x402_mutation_results (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    quote_id UUID NOT NULL REFERENCES purser.x402_payment_quotes(id),
    idempotency_key VARCHAR(255) NOT NULL,
    request_fingerprint VARCHAR(64) NOT NULL CHECK (request_fingerprint ~ '^[0-9a-f]{64}$'),
    protocol VARCHAR(12) NOT NULL CHECK (protocol IN ('http', 'mcp')),
    operation VARCHAR(255) NOT NULL,
	status VARCHAR(24) NOT NULL DEFAULT 'claimed' CHECK (status IN ('claimed', 'completion_pending', 'completed', 'operator_review')),
	result BYTEA,
	content_type VARCHAR(255),
	status_code INTEGER,
	attempt_count INTEGER NOT NULL DEFAULT 1 CHECK (attempt_count > 0),
	last_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	review_reason TEXT,
	resolved_by UUID,
	resolved_at TIMESTAMPTZ,
    claimed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(tenant_id, idempotency_key),
    UNIQUE(quote_id)
);

CREATE INDEX IF NOT EXISTS idx_x402_mutation_results_unknown_range
    ON purser.x402_mutation_results(claimed_at ASC)
	WHERE status IN ('claimed', 'completion_pending', 'operator_review');

-- ============================================================================
-- SIMPLIFIED INVOICES (EU VAT COMPLIANCE)
-- ============================================================================
-- For payments under €100, EU law allows simplified invoices without
-- customer details. We store these for 10-year retention requirement.
-- ============================================================================

CREATE SEQUENCE IF NOT EXISTS purser.simplified_invoice_number_seq;
CREATE SEQUENCE IF NOT EXISTS purser.credit_note_number_seq;

CREATE TABLE IF NOT EXISTS purser.vat_rate_periods (
    country_code CHAR(2) NOT NULL,
    rate_bps INTEGER NOT NULL CHECK (rate_bps >= 0 AND rate_bps <= 10000),
    effective_from DATE NOT NULL,
    effective_until DATE,
    source VARCHAR(255) NOT NULL,
    source_reference TEXT NOT NULL,
    source_checked_on DATE NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY(country_code, effective_from),
    CHECK (effective_until IS NULL OR effective_until > effective_from)
);

INSERT INTO purser.vat_rate_periods
    (country_code, rate_bps, effective_from, source, source_reference, source_checked_on)
SELECT country_code, rate_bps, DATE '2026-01-01',
       'EU Your Europe standard VAT rates',
       'https://europa.eu/youreurope/business/taxation/vat/vat-rules-rates/index_en.htm',
       DATE '2026-07-13'
FROM (VALUES
    ('AT',2000),('BE',2100),('BG',2000),('HR',2500),('CY',1900),
    ('CZ',2100),('DK',2500),('EE',2400),('FI',2550),('FR',2000),
    ('DE',1900),('GR',2400),('HU',2700),('IE',2300),('IT',2200),
    ('LV',2100),('LT',2100),('LU',1700),('MT',1800),('NL',2100),
    ('PL',2300),('PT',2300),('RO',2100),('SK',2300),('SI',2200),
    ('ES',2100),('SE',2500)
) AS rates(country_code, rate_bps)
ON CONFLICT (country_code, effective_from) DO NOTHING;

CREATE TABLE IF NOT EXISTS purser.simplified_invoices (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),

    -- Invoice reference
    invoice_number VARCHAR(50) NOT NULL UNIQUE,   -- Sequential: SI-2024-000001

    -- Tenant (internal reference only, not on invoice)
    tenant_id UUID NOT NULL,

    -- Transaction reference
    reference_type VARCHAR(20) NOT NULL,          -- x402, crypto, card
    reference_id VARCHAR(255) NOT NULL,           -- tx_hash or payment ID

    -- Amounts (all in cents)
    gross_amount_cents BIGINT NOT NULL,           -- Total including VAT
    net_amount_cents BIGINT NOT NULL,             -- Amount before VAT
    vat_amount_cents BIGINT NOT NULL,             -- VAT portion
    vat_rate_bps INTEGER NOT NULL,                -- VAT rate in basis points (2100 = 21%)
    vat_rate_source VARCHAR(255),
    vat_rate_table_checked_on DATE,
    vat_rate_effective_from DATE,
    tax_validation_status VARCHAR(32) NOT NULL DEFAULT 'not_validated',
    currency VARCHAR(3) NOT NULL DEFAULT 'EUR',

    -- EUR equivalent (for threshold tracking)
    amount_eur_cents BIGINT NOT NULL,             -- Converted at ECB rate
    fx_rate_source VARCHAR(255),
    fx_rate_observed_at TIMESTAMPTZ,

    -- Location evidence (2 pieces required for EU VAT)
    evidence_ip_country VARCHAR(2),               -- ISO country from IP
    evidence_wallet_network VARCHAR(20),          -- Blockchain network
    evidence_billing_country VARCHAR(2),
    evidence_status VARCHAR(24) NOT NULL DEFAULT 'missing' CONSTRAINT chk_simplified_invoice_evidence_status CHECK (
        evidence_status IN ('complete', 'single_source', 'conflict', 'missing')
    ),
    evidence_conflict BOOLEAN NOT NULL DEFAULT FALSE,
    tax_policy_ref VARCHAR(255),

    -- Supplier details (us - static but stored for audit)
    supplier_name VARCHAR(255) NOT NULL,
    supplier_address TEXT NOT NULL,
    supplier_vat_number VARCHAR(50) NOT NULL,
	supplier_registration_number VARCHAR(100),
	service_description TEXT,
	service_quantity INTEGER CONSTRAINT chk_simplified_invoice_service_quantity CHECK (service_quantity > 0),
	service_date DATE,

    -- Invoice date
    issued_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    created_at TIMESTAMPTZ DEFAULT NOW(),
    retention_until TIMESTAMPTZ NOT NULL DEFAULT (NOW() + INTERVAL '10 years')
);

CREATE SEQUENCE IF NOT EXISTS purser.crypto_invoice_number_seq;

CREATE TABLE IF NOT EXISTS purser.crypto_invoices (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    invoice_number VARCHAR(50) NOT NULL UNIQUE,
    tenant_id UUID NOT NULL,
    reference_type VARCHAR(20) NOT NULL,
    reference_id VARCHAR(255) NOT NULL,
    gross_amount_cents BIGINT NOT NULL,
    net_amount_cents BIGINT NOT NULL,
    vat_amount_cents BIGINT NOT NULL,
    vat_rate_bps INTEGER NOT NULL,
    vat_rate_source VARCHAR(255),
    vat_rate_table_checked_on DATE,
    vat_rate_effective_from DATE,
    tax_validation_status VARCHAR(32) NOT NULL,
    currency VARCHAR(3) NOT NULL DEFAULT 'EUR',
    amount_eur_cents BIGINT NOT NULL,
    fx_rate_source VARCHAR(255),
    fx_rate_observed_at TIMESTAMPTZ,
    evidence_ip_country VARCHAR(2),
    evidence_wallet_network VARCHAR(20),
    evidence_billing_country VARCHAR(2),
    evidence_status VARCHAR(24) NOT NULL CONSTRAINT chk_crypto_invoice_evidence_status CHECK (
        evidence_status IN ('complete', 'single_source', 'conflict', 'missing')
    ),
    evidence_conflict BOOLEAN NOT NULL DEFAULT FALSE,
    tax_policy_ref VARCHAR(255),
    supplier_name VARCHAR(255) NOT NULL,
    supplier_address TEXT NOT NULL,
    supplier_vat_number VARCHAR(50) NOT NULL,
	supplier_registration_number VARCHAR(100) NOT NULL,
	service_description TEXT NOT NULL,
	service_quantity INTEGER NOT NULL CHECK (service_quantity > 0),
	service_date DATE NOT NULL,
    customer_email VARCHAR(255) NOT NULL,
	customer_name VARCHAR(255) NOT NULL,
    customer_company VARCHAR(255),
    customer_address JSONB NOT NULL,
    customer_vat_number VARCHAR(100),
    customer_vat_validated BOOLEAN NOT NULL DEFAULT FALSE,
    issued_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    retention_until TIMESTAMPTZ NOT NULL DEFAULT (NOW() + INTERVAL '10 years'),
    UNIQUE (tenant_id, reference_type, reference_id)
);

CREATE TABLE IF NOT EXISTS purser.credit_notes (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    credit_note_number VARCHAR(50) NOT NULL UNIQUE,
    tenant_id UUID NOT NULL,
    source_document_type VARCHAR(32) NOT NULL CHECK (source_document_type IN ('invoice', 'simplified_invoice', 'crypto_invoice')),
    source_document_id UUID NOT NULL,
    reversal_reference_type VARCHAR(64) NOT NULL,
    reversal_reference_id VARCHAR(255) NOT NULL,
    amount_cents BIGINT NOT NULL CHECK (amount_cents > 0),
    currency CHAR(3) NOT NULL,
    reason TEXT NOT NULL,
    evidence_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    issued_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    retention_until TIMESTAMPTZ NOT NULL DEFAULT (NOW() + INTERVAL '10 years'),
    UNIQUE(source_document_type, source_document_id, reversal_reference_type, reversal_reference_id)
);

-- One row per account that is erased, written by the eraser before it changes
-- anything. It is the record of why rows of append-only tables are gone.
CREATE TABLE IF NOT EXISTS purser.tenant_erasures (
    tenant_id UUID PRIMARY KEY,
    request_id UUID NOT NULL,
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Reports whether this transaction erases the tenant: the eraser names it in a
-- transaction-local setting, and the account is recorded as being erased. The
-- append-only and retention triggers let only such a transaction through, and
-- only for rows of that tenant.
CREATE OR REPLACE FUNCTION purser.erasing_tenant(p_tenant_id UUID)
RETURNS BOOLEAN LANGUAGE plpgsql STABLE AS $$
BEGIN
    IF COALESCE(current_setting('frameworks.erasing_tenant', true), '') <> p_tenant_id::text THEN
        RETURN false;
    END IF;
    RETURN EXISTS (SELECT 1 FROM purser.tenant_erasures WHERE tenant_id = p_tenant_id);
END;
$$;

CREATE OR REPLACE FUNCTION purser.prevent_billing_document_early_delete()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.retention_until > NOW() THEN
        RAISE EXCEPTION 'billing document % is retained until %', OLD.id, OLD.retention_until;
    END IF;
    RETURN OLD;
END;
$$;

CREATE OR REPLACE TRIGGER billing_invoices_retention_guard
    BEFORE DELETE ON purser.billing_invoices
    FOR EACH ROW EXECUTE FUNCTION purser.prevent_billing_document_early_delete();
CREATE OR REPLACE TRIGGER billing_payments_retention_guard
    BEFORE DELETE ON purser.billing_payments
    FOR EACH ROW EXECUTE FUNCTION purser.prevent_billing_document_early_delete();
CREATE OR REPLACE TRIGGER simplified_invoices_retention_guard
    BEFORE DELETE ON purser.simplified_invoices
    FOR EACH ROW EXECUTE FUNCTION purser.prevent_billing_document_early_delete();

CREATE OR REPLACE TRIGGER crypto_invoices_retention_guard
    BEFORE DELETE ON purser.crypto_invoices
    FOR EACH ROW EXECUTE FUNCTION purser.prevent_billing_document_early_delete();
CREATE OR REPLACE TRIGGER credit_notes_retention_guard
    BEFORE DELETE ON purser.credit_notes
    FOR EACH ROW EXECUTE FUNCTION purser.prevent_billing_document_early_delete();

CREATE INDEX IF NOT EXISTS idx_credit_notes_tenant_issued
    ON purser.credit_notes(tenant_id, issued_at DESC);

CREATE INDEX IF NOT EXISTS idx_simplified_invoices_tenant ON purser.simplified_invoices(tenant_id);
CREATE INDEX IF NOT EXISTS idx_simplified_invoices_issued_range ON purser.simplified_invoices(issued_at ASC);
CREATE INDEX IF NOT EXISTS idx_simplified_invoices_reference ON purser.simplified_invoices(reference_type, reference_id);
CREATE INDEX IF NOT EXISTS idx_crypto_invoices_tenant ON purser.crypto_invoices(tenant_id, issued_at DESC);
CREATE INDEX IF NOT EXISTS idx_crypto_invoices_reference ON purser.crypto_invoices(reference_type, reference_id);

CREATE TABLE IF NOT EXISTS purser.vat_validation_evidence (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    country_code VARCHAR(2) NOT NULL,
    vat_number_hash VARCHAR(64) NOT NULL,
    vat_number_masked VARCHAR(32) NOT NULL,
    provider VARCHAR(16) NOT NULL DEFAULT 'VIES',
    valid BOOLEAN NOT NULL,
    request_date DATE NOT NULL,
    trader_name TEXT,
    trader_address TEXT,
    checked_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL,
    raw_response JSONB NOT NULL,
    UNIQUE(tenant_id, vat_number_hash, request_date)
);

CREATE INDEX IF NOT EXISTS idx_vat_validation_evidence_current
    ON purser.vat_validation_evidence(tenant_id, expires_at DESC);

-- ============================================================================
-- TENANT BALANCE ROLLUPS (STATISTICS)
-- ============================================================================
-- Pre-aggregated lifetime stats per tenant for instant queries.
-- Updated atomically on each balance transaction.
-- ============================================================================

CREATE TABLE IF NOT EXISTS purser.tenant_balance_rollups (
    tenant_id UUID PRIMARY KEY,

    -- Lifetime totals
    total_topup_cents BIGINT NOT NULL DEFAULT 0,       -- All-time top-ups (original currency)
    total_topup_eur_cents BIGINT NOT NULL DEFAULT 0,   -- All-time top-ups (EUR equivalent)
    total_usage_cents BIGINT NOT NULL DEFAULT 0,       -- All-time usage deductions

    -- Counts
    topup_count INTEGER NOT NULL DEFAULT 0,

    -- Timestamps
    first_topup_at TIMESTAMPTZ,
    last_topup_at TIMESTAMPTZ,

    created_at TIMESTAMPTZ DEFAULT NOW(),
    updated_at TIMESTAMPTZ DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_tenant_balance_rollups_last_topup_range ON purser.tenant_balance_rollups(last_topup_at ASC);

-- ============================================================================
-- MIGRATIONS (idempotent column additions for existing databases)
-- ============================================================================

ALTER TABLE purser.billing_tiers
  ADD COLUMN IF NOT EXISTS processes_live JSONB DEFAULT '[]',
  ADD COLUMN IF NOT EXISTS processes_dvr JSONB DEFAULT '[]',
  ADD COLUMN IF NOT EXISTS processes_clip JSONB DEFAULT '[]',
  ADD COLUMN IF NOT EXISTS processes_dvr_finalize JSONB DEFAULT '[]',
  ADD COLUMN IF NOT EXISTS processes_vod JSONB DEFAULT '[]';

-- ============================================================================
-- PAYMENT PROVIDER INTENTS & RECONCILIATION
-- ============================================================================
-- Durable pre-provider-call intent rows, attempt history, provider object
-- mapping, and reversal ledger that underpin Stripe/Mollie correctness.
-- Inserted before every external side effect so a crash never leaves an
-- orphan provider object.

CREATE TABLE IF NOT EXISTS purser.payment_provider_intents (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    provider VARCHAR(20) NOT NULL,
    purpose VARCHAR(40) NOT NULL,
    local_reference_type VARCHAR(40),
    local_reference_id UUID,
    provider_customer_id VARCHAR(255),
    provider_session_id VARCHAR(255),
    provider_subscription_id VARCHAR(255),
    provider_payment_id VARCHAR(255),
    status VARCHAR(40) NOT NULL DEFAULT 'pending',
    currency CHAR(3) NOT NULL,
    amount_cents BIGINT NOT NULL DEFAULT 0,
    idempotency_key VARCHAR(128) NOT NULL,
    last_error TEXT,
    attempt_count INT NOT NULL DEFAULT 0,
    succeeded_at TIMESTAMPTZ,
    activated_at TIMESTAMPTZ,
    funding_intent_id UUID,
    provider_mandate_id TEXT,
    expires_at TIMESTAMPTZ,
    checkout_completed_at TIMESTAMPTZ,
    recovery_started_at TIMESTAMPTZ,
    recovery_outcome TEXT,
    provider_request BYTEA,
    submission_state VARCHAR(12) NOT NULL DEFAULT 'unknown',
    reconciled_references JSONB,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_payment_intent_provider CHECK (provider IN ('stripe', 'mollie')),
    CONSTRAINT chk_payment_intent_purpose CHECK (purpose IN (
        'tenant_subscription_checkout',
        'cluster_subscription_checkout',
        'mollie_first_payment',
        'mollie_subscription_create',
        'stripe_overage_charge',
        'mollie_overage_charge',
        'prepaid_topup'
    )),
    CONSTRAINT chk_payment_intent_status CHECK (status IN (
        'pending', 'provider_open', 'sca_required',
        'succeeded', 'expired', 'cancelled',
        'provider_call_failed', 'terminal_failed'
    ))
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_payment_provider_intents_idem
    ON purser.payment_provider_intents(provider, idempotency_key);
CREATE INDEX IF NOT EXISTS idx_payment_provider_intents_tenant
    ON purser.payment_provider_intents(tenant_id, purpose, status);
CREATE UNIQUE INDEX IF NOT EXISTS uq_payment_provider_intents_session
    ON purser.payment_provider_intents(provider, provider_session_id)
    WHERE provider_session_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_payment_provider_intents_payment
    ON purser.payment_provider_intents(provider, provider_payment_id)
    WHERE provider_payment_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_payment_provider_intents_subscription
    ON purser.payment_provider_intents(provider, provider_subscription_id)
    WHERE provider_subscription_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_payment_provider_intents_local_ref
    ON purser.payment_provider_intents(local_reference_type, local_reference_id)
    WHERE local_reference_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS purser.provider_payment_objects (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    provider VARCHAR(20) NOT NULL,
    object_type VARCHAR(40) NOT NULL,
    provider_object_id VARCHAR(255) NOT NULL,
    tenant_id UUID,
    local_reference_type VARCHAR(40),
    local_reference_id UUID,
    intent_id UUID REFERENCES purser.payment_provider_intents(id),
    metadata JSONB NOT NULL DEFAULT '{}',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_provider_payment_object_provider CHECK (provider IN ('stripe', 'mollie')),
    CONSTRAINT chk_provider_payment_object_type CHECK (object_type IN (
        'customer', 'subscription', 'invoice',
        'payment_intent', 'charge', 'refund', 'dispute',
        'payment', 'mandate', 'chargeback'
    ))
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_provider_payment_objects
    ON purser.provider_payment_objects(provider, object_type, provider_object_id);
CREATE INDEX IF NOT EXISTS idx_provider_payment_objects_tenant
    ON purser.provider_payment_objects(tenant_id, object_type)
    WHERE tenant_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_provider_payment_objects_local_ref
    ON purser.provider_payment_objects(local_reference_type, local_reference_id)
    WHERE local_reference_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_provider_payment_objects_intent
    ON purser.provider_payment_objects(intent_id)
    WHERE intent_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS purser.billing_payment_attempts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    payment_id UUID NOT NULL REFERENCES purser.billing_payments(id) ON DELETE CASCADE,
    intent_id UUID REFERENCES purser.payment_provider_intents(id),
    attempt_number INT NOT NULL,
    idempotency_key VARCHAR(128) NOT NULL,
    provider VARCHAR(20) NOT NULL,
    provider_payment_id VARCHAR(255),
    status VARCHAR(40) NOT NULL DEFAULT 'pending',
    failure_code VARCHAR(100),
    failure_message TEXT,
    next_retry_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_billing_payment_attempt_provider CHECK (provider IN ('stripe', 'mollie')),
    CONSTRAINT chk_billing_payment_attempt_status CHECK (status IN (
        'pending', 'provider_open', 'sca_required',
        'succeeded', 'failed', 'expired', 'cancelled',
        'provider_call_failed'
    ))
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_billing_payment_attempts_seq
    ON purser.billing_payment_attempts(payment_id, attempt_number);
CREATE UNIQUE INDEX IF NOT EXISTS uq_billing_payment_attempts_idem
    ON purser.billing_payment_attempts(provider, idempotency_key);
CREATE INDEX IF NOT EXISTS idx_billing_payment_attempts_next_retry_range
    ON purser.billing_payment_attempts(next_retry_at ASC, status)
    WHERE next_retry_at IS NOT NULL AND status = 'provider_call_failed';
CREATE INDEX IF NOT EXISTS idx_billing_payment_attempts_provider_id
    ON purser.billing_payment_attempts(provider, provider_payment_id)
    WHERE provider_payment_id IS NOT NULL;
-- Serves the stuck provider call sweep: it reads only attempts still pending past the cutoff, not every attempt.
CREATE INDEX IF NOT EXISTS idx_billing_payment_attempts_pending_range
    ON purser.billing_payment_attempts(updated_at ASC)
    WHERE status = 'pending';

CREATE TABLE IF NOT EXISTS purser.payment_reversals (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    payment_id UUID REFERENCES purser.billing_payments(id) ON DELETE SET NULL,
    pending_topup_id UUID REFERENCES purser.pending_topups(id) ON DELETE SET NULL,
    invoice_id UUID REFERENCES purser.billing_invoices(id) ON DELETE SET NULL,
    balance_transaction_id UUID REFERENCES purser.balance_transactions(id) ON DELETE SET NULL,
    operator_credit_ledger_id UUID REFERENCES purser.operator_credit_ledger(id) ON DELETE SET NULL,
    provider VARCHAR(20) NOT NULL,
    reversal_type VARCHAR(20) NOT NULL,
    provider_reversal_id VARCHAR(255) NOT NULL,
    provider_charge_id VARCHAR(255),
    amount_cents BIGINT NOT NULL,
    currency CHAR(3) NOT NULL,
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    reason TEXT,
    operator_review_required BOOLEAN NOT NULL DEFAULT FALSE,
    actor_id UUID,
    actor_kind VARCHAR(20),
    evidence_ref TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_payment_reversal_provider CHECK (provider IN ('stripe', 'mollie', 'manual')),
    CONSTRAINT chk_payment_reversal_type CHECK (reversal_type IN ('refund', 'dispute', 'chargeback', 'manual')),
    CONSTRAINT chk_payment_reversal_status CHECK (status IN ('pending', 'succeeded', 'failed', 'needs_review', 'reinstated'))
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_payment_reversals_provider_id
    ON purser.payment_reversals(provider, provider_reversal_id);
CREATE INDEX IF NOT EXISTS idx_payment_reversals_tenant
    ON purser.payment_reversals(tenant_id, status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_payment_reversals_invoice
    ON purser.payment_reversals(invoice_id) WHERE invoice_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_payment_reversals_review
    ON purser.payment_reversals(tenant_id) WHERE operator_review_required;

CREATE TABLE IF NOT EXISTS purser.operator_credit_clawback_reversals (
    payment_reversal_id UUID NOT NULL REFERENCES purser.payment_reversals(id) ON DELETE CASCADE,
    operator_credit_ledger_id UUID NOT NULL REFERENCES purser.operator_credit_ledger(id) ON DELETE CASCADE,
    accrual_ledger_id UUID NOT NULL REFERENCES purser.operator_credit_ledger(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (payment_reversal_id, accrual_ledger_id),
    UNIQUE (operator_credit_ledger_id)
);

CREATE TABLE IF NOT EXISTS purser.mollie_payment_observations (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    mollie_payment_id VARCHAR(50) NOT NULL,
    mollie_subscription_id VARCHAR(50),
    mollie_mandate_id VARCHAR(50),
    sequence_type VARCHAR(20),
    status VARCHAR(20) NOT NULL,
    amount_cents BIGINT NOT NULL,
    currency CHAR(3) NOT NULL,
    paid_at TIMESTAMPTZ,
    invoice_id UUID REFERENCES purser.billing_invoices(id),
    payment_id UUID REFERENCES purser.billing_payments(id),
    resolved_at TIMESTAMPTZ,
    resolution VARCHAR(40),
    attempt_count INT NOT NULL DEFAULT 0,
    last_error TEXT,
    raw_payload BYTEA,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_mollie_obs_status CHECK (status IN (
        'open', 'pending', 'paid', 'failed', 'expired', 'cancelled', 'authorized'
    )),
    CONSTRAINT chk_mollie_obs_resolution CHECK (resolution IS NULL OR resolution IN (
        'attached', 'no_local_invoice', 'mandate_revoked', 'ignored', 'failed'
    ))
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_mollie_observations_payment
    ON purser.mollie_payment_observations(mollie_payment_id);
CREATE INDEX IF NOT EXISTS idx_mollie_observations_unresolved
    ON purser.mollie_payment_observations(tenant_id, mollie_subscription_id)
    WHERE resolved_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_mollie_observations_invoice
    ON purser.mollie_payment_observations(invoice_id)
    WHERE invoice_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_mollie_observations_attached_subscription
    ON purser.mollie_payment_observations (tenant_id ASC, mollie_subscription_id ASC)
    INCLUDE (invoice_id, resolved_at)
    WHERE resolution = 'attached' AND resolved_at IS NOT NULL;

-- ============================================================================
-- IDEMPOTENT EXTENSIONS for existing payment tables
-- ============================================================================

ALTER TABLE purser.webhook_events
    ADD COLUMN IF NOT EXISTS status VARCHAR(20) NOT NULL DEFAULT 'processed',
    ADD COLUMN IF NOT EXISTS raw_payload BYTEA,
    ADD COLUMN IF NOT EXISTS signature_header TEXT,
    ADD COLUMN IF NOT EXISTS received_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS retry_count INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS last_error TEXT,
    ADD COLUMN IF NOT EXISTS provider_object_id VARCHAR(255);

ALTER TABLE purser.webhook_events
    DROP CONSTRAINT IF EXISTS chk_webhook_events_status;
ALTER TABLE purser.webhook_events
    ADD CONSTRAINT chk_webhook_events_status CHECK (status IN (
        'claimed', 'processed', 'failed_retryable', 'failed_terminal', 'blocked'
    )) NOT VALID;

CREATE INDEX IF NOT EXISTS idx_webhook_events_status_received
    ON purser.webhook_events(status, received_at)
    WHERE status IN ('claimed', 'failed_retryable', 'blocked');
CREATE INDEX IF NOT EXISTS idx_webhook_events_provider_object
    ON purser.webhook_events(provider, provider_object_id)
    WHERE provider_object_id IS NOT NULL;

-- Provider ingress is acknowledged after validation and this durable insert.
-- Reconciliation workers lease rows independently of the HTTP/gRPC request.
CREATE TABLE IF NOT EXISTS purser.provider_webhook_inbox (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    provider VARCHAR(50) NOT NULL,
    tenant_id UUID,
    provider_payment_id TEXT,
    event_key VARCHAR(320) NOT NULL,
    headers JSONB NOT NULL DEFAULT '{}',
    raw_payload BYTEA NOT NULL,
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    attempts INT NOT NULL DEFAULT 0,
    wait_attempts INTEGER NOT NULL DEFAULT 0,
    unresolved_since TIMESTAMPTZ,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    claimed_at TIMESTAMPTZ,
    lease_token UUID,
    wake_requested BOOLEAN NOT NULL DEFAULT FALSE,
    last_error TEXT,
    last_error_code VARCHAR(64),
    processed_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(provider, event_key),
    CONSTRAINT chk_provider_webhook_inbox_status
        CHECK (status IN ('pending', 'processing', 'failed', 'processed', 'blocked'))
);

CREATE INDEX IF NOT EXISTS idx_provider_webhook_inbox_pending_range
    ON purser.provider_webhook_inbox(next_attempt_at ASC, created_at)
    WHERE status IN ('pending', 'failed', 'processing');

ALTER TABLE purser.billing_invoices
    ADD COLUMN IF NOT EXISTS reopened_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS confirmed_paid_cents BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS reversed_paid_cents BIGINT NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_billing_invoices_reopened
    ON purser.billing_invoices(tenant_id, reopened_at)
    WHERE reopened_at IS NOT NULL;

ALTER TABLE purser.billing_payments
    ADD COLUMN IF NOT EXISTS intent_id UUID REFERENCES purser.payment_provider_intents(id),
    ADD COLUMN IF NOT EXISTS reversed_amount_cents BIGINT NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_billing_payments_intent
    ON purser.billing_payments(intent_id)
    WHERE intent_id IS NOT NULL;

ALTER TABLE purser.balance_transactions
    ADD COLUMN IF NOT EXISTS actor_id UUID,
    ADD COLUMN IF NOT EXISTS actor_kind VARCHAR(20),
    ADD COLUMN IF NOT EXISTS reason TEXT,
    ADD COLUMN IF NOT EXISTS evidence_ref TEXT,
    ADD COLUMN IF NOT EXISTS reverses_transaction_id UUID REFERENCES purser.balance_transactions(id);

ALTER TABLE purser.balance_transactions
    DROP CONSTRAINT IF EXISTS chk_balance_transactions_actor_kind;
ALTER TABLE purser.balance_transactions
    ADD CONSTRAINT chk_balance_transactions_actor_kind CHECK (
        actor_kind IS NULL OR actor_kind IN ('user', 'system', 'webhook', 'job')
    ) NOT VALID;

CREATE INDEX IF NOT EXISTS idx_balance_transactions_reverses
    ON purser.balance_transactions(reverses_transaction_id)
    WHERE reverses_transaction_id IS NOT NULL;

ALTER TABLE purser.pending_topups
    ADD COLUMN IF NOT EXISTS provider_payment_id VARCHAR(255),
    ADD COLUMN IF NOT EXISTS provider_charge_id VARCHAR(255),
    ADD COLUMN IF NOT EXISTS refunded_amount_cents BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS intent_id UUID REFERENCES purser.payment_provider_intents(id);

ALTER TABLE purser.pending_topups
    ALTER COLUMN checkout_id DROP NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS uq_pending_topups_provider_payment
    ON purser.pending_topups(provider, provider_payment_id)
    WHERE provider_payment_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_pending_topups_intent
    ON purser.pending_topups(intent_id)
    WHERE intent_id IS NOT NULL;

ALTER TABLE purser.tenant_subscriptions
    ADD COLUMN IF NOT EXISTS pending_intent_id UUID REFERENCES purser.payment_provider_intents(id);

CREATE INDEX IF NOT EXISTS idx_tenant_subscriptions_pending_intent
    ON purser.tenant_subscriptions(pending_intent_id)
    WHERE pending_intent_id IS NOT NULL;

ALTER TABLE purser.cluster_subscriptions
    ADD COLUMN IF NOT EXISTS intent_id UUID REFERENCES purser.payment_provider_intents(id);

CREATE INDEX IF NOT EXISTS idx_cluster_subscriptions_intent
    ON purser.cluster_subscriptions(intent_id)
    WHERE intent_id IS NOT NULL;

-- ============================================================================
-- EUR LEDGER, FX RATES & PRESENTMENT CURRENCY
-- ============================================================================
-- EUR is the only price list and ledger currency. Each tenant is presented
-- and charged in its presentment currency; every money row records the
-- original amount and currency, the EUR amount, the rate, and its source and
-- reference date.

-- ECB euro foreign exchange reference rates. units_per_eur is the ECB quote:
-- units of the currency that one euro buys on reference_date.
CREATE TABLE IF NOT EXISTS purser.fx_rates (
    currency CHAR(3) NOT NULL,
    reference_date DATE NOT NULL,
    units_per_eur NUMERIC(20, 10) NOT NULL,
    source VARCHAR(16) NOT NULL,
    fetched_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (currency, reference_date),
    CONSTRAINT chk_fx_rates_currency CHECK (currency IN ('USD', 'GBP')),
    CONSTRAINT chk_fx_rates_units_per_eur CHECK (units_per_eur > 0),
    CONSTRAINT chk_fx_rates_source CHECK (source = 'ecb')
);

-- Tenants without a billing country present in USD; the billing country sets
-- it through PresentmentCurrencyForCountry.
ALTER TABLE purser.tenant_subscriptions
    ADD COLUMN IF NOT EXISTS presentment_currency CHAR(3) NOT NULL DEFAULT 'USD';
ALTER TABLE purser.tenant_subscriptions
    DROP CONSTRAINT IF EXISTS chk_tenant_subscriptions_presentment_currency,
    ADD CONSTRAINT chk_tenant_subscriptions_presentment_currency
    CHECK (presentment_currency IN ('EUR', 'USD', 'GBP'));

-- A tenant's presentment currency is fixed while a provider subscription, a
-- finalized unpaid invoice, or an open provider subscription checkout exists: Stripe
-- customers and subscriptions are single-currency, an open invoice was
-- presented in the current currency, and the checkout was created in it.
-- The one-day bound releases abandoned intents even if their expiry webhook
-- never arrives.
CREATE OR REPLACE FUNCTION purser.tenant_presentment_currency_locked(p_tenant_id UUID)
RETURNS BOOLEAN
LANGUAGE sql
STABLE
AS $$
    SELECT EXISTS (
        SELECT 1
        FROM purser.tenant_subscriptions
        WHERE tenant_id = p_tenant_id
          AND (stripe_subscription_id IS NOT NULL OR mollie_subscription_id IS NOT NULL)
    ) OR EXISTS (
        SELECT 1
        FROM purser.cluster_subscriptions
        WHERE tenant_id = p_tenant_id
          AND stripe_subscription_id IS NOT NULL
          AND status <> 'cancelled'
    ) OR EXISTS (
        SELECT 1
        FROM purser.billing_invoices
        WHERE tenant_id = p_tenant_id
          AND status IN ('pending', 'overdue', 'failed')
    ) OR EXISTS (
        SELECT 1
        FROM purser.payment_provider_intents
        WHERE tenant_id = p_tenant_id
          AND ((provider = 'mollie' AND purpose = 'mollie_first_payment')
               OR (provider = 'stripe' AND purpose IN ('tenant_subscription_checkout', 'cluster_subscription_checkout')))
          AND status IN ('pending', 'provider_open')
          AND updated_at > NOW() - INTERVAL '1 day'
    );
$$;

CREATE OR REPLACE FUNCTION purser.guard_presentment_currency_change()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.presentment_currency IS DISTINCT FROM OLD.presentment_currency
       AND (OLD.stripe_subscription_id IS NOT NULL
            OR OLD.mollie_subscription_id IS NOT NULL
            OR NEW.stripe_subscription_id IS NOT NULL
            OR NEW.mollie_subscription_id IS NOT NULL
            OR purser.tenant_presentment_currency_locked(OLD.tenant_id)) THEN
        RAISE EXCEPTION 'PRESENTMENT_CURRENCY_LOCKED: tenant % has a provider subscription, an open invoice, or a pending first payment', OLD.tenant_id;
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_tenant_subscriptions_presentment_currency_lock ON purser.tenant_subscriptions;
CREATE TRIGGER trg_tenant_subscriptions_presentment_currency_lock
    BEFORE UPDATE OF presentment_currency ON purser.tenant_subscriptions
    FOR EACH ROW EXECUTE FUNCTION purser.guard_presentment_currency_change();

-- FX fields: identity is an EUR amount at rate 1; ecb is an ECB reference
-- rate; legacy_quote is a USD rate quoted before ECB reference rates were
-- stored. fx_units_per_eur is units of the original currency per euro.
ALTER TABLE purser.pending_topups
    ADD COLUMN IF NOT EXISTS original_amount_cents BIGINT,
    ADD COLUMN IF NOT EXISTS original_currency CHAR(3),
    ADD COLUMN IF NOT EXISTS eur_amount_cents BIGINT,
    ADD COLUMN IF NOT EXISTS fx_units_per_eur NUMERIC(20, 10),
    ADD COLUMN IF NOT EXISTS fx_source VARCHAR(16),
    ADD COLUMN IF NOT EXISTS fx_reference_date DATE;
ALTER TABLE purser.pending_topups
    DROP CONSTRAINT IF EXISTS chk_pending_topups_fx,
    ADD CONSTRAINT chk_pending_topups_fx CHECK (
        (original_amount_cents IS NULL AND original_currency IS NULL AND eur_amount_cents IS NULL
            AND fx_units_per_eur IS NULL AND fx_source IS NULL AND fx_reference_date IS NULL)
        OR (original_amount_cents IS NOT NULL AND original_currency IS NOT NULL AND eur_amount_cents IS NOT NULL
            AND fx_units_per_eur IS NOT NULL AND fx_units_per_eur > 0
            AND fx_source IS NOT NULL AND fx_reference_date IS NOT NULL
            AND ((fx_source = 'identity' AND original_currency = 'EUR' AND fx_units_per_eur = 1
                    AND eur_amount_cents = original_amount_cents)
                 OR (fx_source = 'ecb' AND original_currency IN ('USD', 'GBP'))
                 OR (fx_source = 'legacy_quote' AND original_currency = 'USD')))
    );
ALTER TABLE purser.pending_topups
    ALTER COLUMN original_amount_cents SET NOT NULL,
    ALTER COLUMN original_currency SET NOT NULL,
    ALTER COLUMN eur_amount_cents SET NOT NULL,
    ALTER COLUMN fx_units_per_eur SET NOT NULL,
    ALTER COLUMN fx_source SET NOT NULL,
    ALTER COLUMN fx_reference_date SET NOT NULL;

ALTER TABLE purser.crypto_wallets
    ADD COLUMN IF NOT EXISTS original_amount_cents BIGINT,
    ADD COLUMN IF NOT EXISTS original_currency CHAR(3),
    ADD COLUMN IF NOT EXISTS eur_amount_cents BIGINT,
    ADD COLUMN IF NOT EXISTS fx_units_per_eur NUMERIC(20, 10),
    ADD COLUMN IF NOT EXISTS fx_source VARCHAR(16),
    ADD COLUMN IF NOT EXISTS fx_reference_date DATE;
ALTER TABLE purser.crypto_wallets
    DROP CONSTRAINT IF EXISTS chk_crypto_wallets_fx,
    ADD CONSTRAINT chk_crypto_wallets_fx CHECK (
        (original_amount_cents IS NULL AND original_currency IS NULL AND eur_amount_cents IS NULL
            AND fx_units_per_eur IS NULL AND fx_source IS NULL AND fx_reference_date IS NULL)
        OR (original_amount_cents IS NOT NULL AND original_currency IS NOT NULL AND eur_amount_cents IS NOT NULL
            AND fx_units_per_eur IS NOT NULL AND fx_units_per_eur > 0
            AND fx_source IS NOT NULL AND fx_reference_date IS NOT NULL
            AND ((fx_source = 'identity' AND original_currency = 'EUR' AND fx_units_per_eur = 1
                    AND eur_amount_cents = original_amount_cents)
                 OR (fx_source = 'ecb' AND original_currency IN ('USD', 'GBP'))
                 OR (fx_source = 'legacy_quote' AND original_currency = 'USD')))
    );
-- Invoice crypto wallets are priced by their invoice payment row; prepaid
-- wallets carry the FX fields of the credit they quote.
ALTER TABLE purser.crypto_wallets
    DROP CONSTRAINT IF EXISTS chk_crypto_wallets_prepaid_fx,
    ADD CONSTRAINT chk_crypto_wallets_prepaid_fx CHECK (purpose <> 'prepaid' OR fx_source IS NOT NULL);

ALTER TABLE purser.x402_payment_quotes
    ADD COLUMN IF NOT EXISTS original_amount_cents BIGINT,
    ADD COLUMN IF NOT EXISTS original_currency CHAR(3),
    ADD COLUMN IF NOT EXISTS eur_amount_cents BIGINT,
    ADD COLUMN IF NOT EXISTS fx_units_per_eur NUMERIC(20, 10),
    ADD COLUMN IF NOT EXISTS fx_source VARCHAR(16),
    ADD COLUMN IF NOT EXISTS fx_reference_date DATE;
ALTER TABLE purser.x402_payment_quotes
    DROP CONSTRAINT IF EXISTS chk_x402_payment_quotes_fx,
    ADD CONSTRAINT chk_x402_payment_quotes_fx CHECK (
        (original_amount_cents IS NULL AND original_currency IS NULL AND eur_amount_cents IS NULL
            AND fx_units_per_eur IS NULL AND fx_source IS NULL AND fx_reference_date IS NULL)
        OR (original_amount_cents IS NOT NULL AND original_currency IS NOT NULL AND eur_amount_cents IS NOT NULL
            AND fx_units_per_eur IS NOT NULL AND fx_units_per_eur > 0
            AND fx_source IS NOT NULL AND fx_reference_date IS NOT NULL
            AND ((fx_source = 'identity' AND original_currency = 'EUR' AND fx_units_per_eur = 1
                    AND eur_amount_cents = original_amount_cents)
                 OR (fx_source = 'ecb' AND original_currency IN ('USD', 'GBP'))
                 OR (fx_source = 'legacy_quote' AND original_currency = 'USD')))
    );
ALTER TABLE purser.x402_payment_quotes
    ALTER COLUMN original_amount_cents SET NOT NULL,
    ALTER COLUMN original_currency SET NOT NULL,
    ALTER COLUMN eur_amount_cents SET NOT NULL,
    ALTER COLUMN fx_units_per_eur SET NOT NULL,
    ALTER COLUMN fx_source SET NOT NULL,
    ALTER COLUMN fx_reference_date SET NOT NULL;

ALTER TABLE purser.payment_reversals
    ADD COLUMN IF NOT EXISTS original_amount_cents BIGINT,
    ADD COLUMN IF NOT EXISTS original_currency CHAR(3),
    ADD COLUMN IF NOT EXISTS eur_amount_cents BIGINT,
    ADD COLUMN IF NOT EXISTS fx_units_per_eur NUMERIC(20, 10),
    ADD COLUMN IF NOT EXISTS fx_source VARCHAR(16),
    ADD COLUMN IF NOT EXISTS fx_reference_date DATE;
ALTER TABLE purser.payment_reversals
    DROP CONSTRAINT IF EXISTS chk_payment_reversals_fx,
    ADD CONSTRAINT chk_payment_reversals_fx CHECK (
        (original_amount_cents IS NULL AND original_currency IS NULL AND eur_amount_cents IS NULL
            AND fx_units_per_eur IS NULL AND fx_source IS NULL AND fx_reference_date IS NULL)
        OR (original_amount_cents IS NOT NULL AND original_currency IS NOT NULL AND eur_amount_cents IS NOT NULL
            AND fx_units_per_eur IS NOT NULL AND fx_units_per_eur > 0
            AND fx_source IS NOT NULL AND fx_reference_date IS NOT NULL
            AND ((fx_source = 'identity' AND original_currency = 'EUR' AND fx_units_per_eur = 1
                    AND eur_amount_cents = original_amount_cents)
                 OR (fx_source = 'ecb' AND original_currency IN ('USD', 'GBP'))
                 OR (fx_source = 'legacy_quote' AND original_currency = 'USD')))
    );
ALTER TABLE purser.payment_reversals
    ALTER COLUMN original_amount_cents SET NOT NULL,
    ALTER COLUMN original_currency SET NOT NULL,
    ALTER COLUMN eur_amount_cents SET NOT NULL,
    ALTER COLUMN fx_units_per_eur SET NOT NULL,
    ALTER COLUMN fx_source SET NOT NULL,
    ALTER COLUMN fx_reference_date SET NOT NULL;

ALTER TABLE purser.billing_payments
    ADD COLUMN IF NOT EXISTS original_amount_cents BIGINT,
    ADD COLUMN IF NOT EXISTS original_currency CHAR(3),
    ADD COLUMN IF NOT EXISTS eur_amount_cents BIGINT,
    ADD COLUMN IF NOT EXISTS fx_units_per_eur NUMERIC(20, 10),
    ADD COLUMN IF NOT EXISTS fx_source VARCHAR(16),
    ADD COLUMN IF NOT EXISTS fx_reference_date DATE;
ALTER TABLE purser.billing_payments
    DROP CONSTRAINT IF EXISTS chk_billing_payments_fx,
    ADD CONSTRAINT chk_billing_payments_fx CHECK (
        (original_amount_cents IS NULL AND original_currency IS NULL AND eur_amount_cents IS NULL
            AND fx_units_per_eur IS NULL AND fx_source IS NULL AND fx_reference_date IS NULL)
        OR (original_amount_cents IS NOT NULL AND original_currency IS NOT NULL AND eur_amount_cents IS NOT NULL
            AND fx_units_per_eur IS NOT NULL AND fx_units_per_eur > 0
            AND fx_source IS NOT NULL AND fx_reference_date IS NOT NULL
            AND ((fx_source = 'identity' AND original_currency = 'EUR' AND fx_units_per_eur = 1
                    AND eur_amount_cents = original_amount_cents)
                 OR (fx_source = 'ecb' AND original_currency IN ('USD', 'GBP'))
                 OR (fx_source = 'legacy_quote' AND original_currency = 'USD')))
    );
ALTER TABLE purser.billing_payments
    ALTER COLUMN original_amount_cents SET NOT NULL,
    ALTER COLUMN original_currency SET NOT NULL,
    ALTER COLUMN eur_amount_cents SET NOT NULL,
    ALTER COLUMN fx_units_per_eur SET NOT NULL,
    ALTER COLUMN fx_source SET NOT NULL,
    ALTER COLUMN fx_reference_date SET NOT NULL;

-- Invoices are computed in EUR and presented in the tenant's presentment
-- currency at the ECB rate of the finalization date.
ALTER TABLE purser.billing_invoices
    ADD COLUMN IF NOT EXISTS presentment_amount_cents BIGINT,
    ADD COLUMN IF NOT EXISTS presentment_currency CHAR(3),
    ADD COLUMN IF NOT EXISTS presentment_units_per_eur NUMERIC(20, 10),
    ADD COLUMN IF NOT EXISTS presentment_reference_date DATE,
    ADD COLUMN IF NOT EXISTS finalized_at TIMESTAMPTZ;
ALTER TABLE purser.billing_invoices
    DROP CONSTRAINT IF EXISTS chk_billing_invoices_presentment,
    ADD CONSTRAINT chk_billing_invoices_presentment CHECK (
        (presentment_amount_cents IS NULL AND presentment_currency IS NULL
            AND presentment_units_per_eur IS NULL AND presentment_reference_date IS NULL)
        OR (presentment_amount_cents IS NOT NULL AND presentment_currency IS NOT NULL
            AND presentment_units_per_eur IS NOT NULL AND presentment_units_per_eur > 0
            AND presentment_reference_date IS NOT NULL
            AND ((presentment_currency = 'EUR' AND presentment_units_per_eur = 1)
                 OR presentment_currency IN ('USD', 'GBP')))
    );

-- A tenant without a provider subscription and a presentment currency other
-- than EUR pays its tier base fee in advance on a base-fee invoice. The invoice
-- carries the period the fee covers here instead of period_start, which stays
-- reserved for the period's usage invoice.
ALTER TABLE purser.billing_invoices
    ADD COLUMN IF NOT EXISTS base_fee_period_start TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS base_fee_period_end TIMESTAMPTZ;
CREATE UNIQUE INDEX IF NOT EXISTS idx_billing_invoices_base_fee_period
    ON purser.billing_invoices(tenant_id, base_fee_period_start)
    WHERE base_fee_period_start IS NOT NULL;

-- A prepaid statement states a prepaid period: its usage at rated prices, what
-- the prepaid balance paid for it, top-ups and balances. The balance already
-- paid for it, so a statement is never payable and never holds invoice credit.
ALTER TABLE purser.billing_invoices
    ADD COLUMN IF NOT EXISTS document_kind VARCHAR(20) NOT NULL DEFAULT 'invoice';
ALTER TABLE purser.billing_invoices
    DROP CONSTRAINT IF EXISTS chk_billing_invoices_document_kind,
    ADD CONSTRAINT chk_billing_invoices_document_kind CHECK (
        document_kind = 'invoice'
        OR (document_kind = 'prepaid_statement' AND amount = 0 AND prepaid_credit_applied = 0)
    );

-- Tax documents state net and VAT in EUR whatever currency they were paid in,
-- with the rate and reference date of the conversion.
ALTER TABLE purser.simplified_invoices
    ADD COLUMN IF NOT EXISTS net_eur_cents BIGINT,
    ADD COLUMN IF NOT EXISTS vat_eur_cents BIGINT;
ALTER TABLE purser.simplified_invoices
    DROP CONSTRAINT IF EXISTS chk_simplified_invoices_eur_amounts,
    ADD CONSTRAINT chk_simplified_invoices_eur_amounts CHECK (
        (net_eur_cents IS NULL AND vat_eur_cents IS NULL)
        OR (net_eur_cents IS NOT NULL AND vat_eur_cents IS NOT NULL
            AND net_eur_cents >= 0 AND vat_eur_cents >= 0)
    );
ALTER TABLE purser.simplified_invoices
    ADD COLUMN IF NOT EXISTS fx_units_per_eur NUMERIC(20, 10),
    ADD COLUMN IF NOT EXISTS fx_reference_date DATE;
ALTER TABLE purser.simplified_invoices
    DROP CONSTRAINT IF EXISTS chk_simplified_invoices_fx,
    ADD CONSTRAINT chk_simplified_invoices_fx CHECK (
        (fx_units_per_eur IS NULL AND fx_reference_date IS NULL)
        OR (fx_units_per_eur IS NOT NULL AND fx_units_per_eur > 0 AND fx_reference_date IS NOT NULL)
    );
ALTER TABLE purser.simplified_invoices
    ALTER COLUMN net_eur_cents SET NOT NULL,
    ALTER COLUMN vat_eur_cents SET NOT NULL,
    ALTER COLUMN fx_units_per_eur SET NOT NULL,
    ALTER COLUMN fx_reference_date SET NOT NULL;

ALTER TABLE purser.crypto_invoices
    ADD COLUMN IF NOT EXISTS net_eur_cents BIGINT,
    ADD COLUMN IF NOT EXISTS vat_eur_cents BIGINT;
ALTER TABLE purser.crypto_invoices
    DROP CONSTRAINT IF EXISTS chk_crypto_invoices_eur_amounts,
    ADD CONSTRAINT chk_crypto_invoices_eur_amounts CHECK (
        (net_eur_cents IS NULL AND vat_eur_cents IS NULL)
        OR (net_eur_cents IS NOT NULL AND vat_eur_cents IS NOT NULL
            AND net_eur_cents >= 0 AND vat_eur_cents >= 0)
    );
ALTER TABLE purser.crypto_invoices
    ADD COLUMN IF NOT EXISTS fx_units_per_eur NUMERIC(20, 10),
    ADD COLUMN IF NOT EXISTS fx_reference_date DATE;
ALTER TABLE purser.crypto_invoices
    DROP CONSTRAINT IF EXISTS chk_crypto_invoices_fx,
    ADD CONSTRAINT chk_crypto_invoices_fx CHECK (
        (fx_units_per_eur IS NULL AND fx_reference_date IS NULL)
        OR (fx_units_per_eur IS NOT NULL AND fx_units_per_eur > 0 AND fx_reference_date IS NOT NULL)
    );
ALTER TABLE purser.crypto_invoices
    ALTER COLUMN net_eur_cents SET NOT NULL,
    ALTER COLUMN vat_eur_cents SET NOT NULL,
    ALTER COLUMN fx_units_per_eur SET NOT NULL,
    ALTER COLUMN fx_reference_date SET NOT NULL;

-- The prepaid ledger and invoice totals are EUR only, spelled in uppercase.
ALTER TABLE purser.prepaid_balances
    DROP CONSTRAINT IF EXISTS chk_prepaid_balances_ledger_currency,
    ADD CONSTRAINT chk_prepaid_balances_ledger_currency CHECK (currency = 'EUR');

ALTER TABLE purser.billing_invoices
    DROP CONSTRAINT IF EXISTS chk_billing_invoices_ledger_currency,
    ADD CONSTRAINT chk_billing_invoices_ledger_currency CHECK (currency = 'EUR');

-- Native provider evidence is immutable once recorded. EUR reference valuation
-- is separate from provider conversion and can wait for an available FX rate.
CREATE TABLE IF NOT EXISTS purser.provider_settlements (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    provider VARCHAR(20) NOT NULL,
    provider_payment_id VARCHAR(255) NOT NULL,
    provider_balance_transaction_id VARCHAR(255),
    pending_topup_id UUID REFERENCES purser.pending_topups(id) ON DELETE SET NULL,
    payment_id UUID REFERENCES purser.billing_payments(id) ON DELETE SET NULL,
    charge_amount_cents BIGINT NOT NULL,
    charge_currency CHAR(3) NOT NULL,
    settled_amount_cents BIGINT,
    fee_cents BIGINT,
    net_cents BIGINT,
    settlement_currency CHAR(3),
    exchange_rate NUMERIC(20, 10),
    settled_eur_cents BIGINT,
    fee_eur_cents BIGINT,
    net_eur_cents BIGINT,
    valuation_units_per_eur NUMERIC(20, 10),
    valuation_reference_date DATE,
    valuation_source VARCHAR(16),
    last_error_code VARCHAR(64),
    last_error TEXT,
    status VARCHAR(16) NOT NULL DEFAULT 'pending',
    settled_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (provider, provider_payment_id),
    CONSTRAINT chk_provider_settlements_provider CHECK (provider IN ('stripe', 'mollie')),
    CONSTRAINT chk_provider_settlements_charge CHECK (
        charge_amount_cents > 0 AND charge_currency IN ('EUR', 'USD', 'GBP')
    ),
    CONSTRAINT chk_provider_settlements_state CHECK (
        status IN ('pending', 'recorded', 'blocked', 'settled')
        AND CASE WHEN status = 'pending' THEN
            provider_balance_transaction_id IS NULL AND settled_amount_cents IS NULL
            AND fee_cents IS NULL AND net_cents IS NULL AND settlement_currency IS NULL
            AND exchange_rate IS NULL AND settled_at IS NULL
        ELSE
            provider_balance_transaction_id IS NOT NULL AND btrim(provider_balance_transaction_id) <> ''
            AND settled_amount_cents IS NOT NULL AND fee_cents IS NOT NULL AND fee_cents >= 0
            AND net_cents IS NOT NULL AND net_cents = settled_amount_cents - fee_cents
            AND settlement_currency IS NOT NULL AND settlement_currency ~ '^[A-Z]{3}$'
            AND settled_at IS NOT NULL
            AND ((exchange_rate IS NOT NULL AND exchange_rate > 0)
                 OR (exchange_rate IS NULL AND charge_currency = settlement_currency))
        END
        AND CASE WHEN status = 'settled' THEN
            settled_eur_cents IS NOT NULL AND fee_eur_cents IS NOT NULL AND fee_eur_cents >= 0
            AND net_eur_cents IS NOT NULL AND net_eur_cents = settled_eur_cents - fee_eur_cents
            AND valuation_units_per_eur IS NOT NULL AND valuation_units_per_eur > 0
            AND valuation_reference_date IS NOT NULL AND valuation_source IS NOT NULL
            AND valuation_reference_date <= (settled_at AT TIME ZONE 'UTC')::date
            AND valuation_reference_date >= (settled_at AT TIME ZONE 'UTC')::date - 5
            AND ((settlement_currency = 'EUR' AND valuation_source = 'identity'
                  AND valuation_units_per_eur = 1 AND settled_eur_cents = settled_amount_cents
                  AND fee_eur_cents = fee_cents AND net_eur_cents = net_cents)
                 OR (settlement_currency IN ('USD', 'GBP') AND valuation_source = 'ecb'))
            AND last_error_code IS NULL AND last_error IS NULL
        ELSE
            settled_eur_cents IS NULL AND fee_eur_cents IS NULL AND net_eur_cents IS NULL
            AND valuation_units_per_eur IS NULL AND valuation_reference_date IS NULL AND valuation_source IS NULL
        END
        AND (status <> 'blocked' OR COALESCE(last_error_code, '') <> '')
    )
);


-- An EUR provider settlement already is its EUR valuation. Populate the full
-- identity record atomically for writers that supply only native EUR fields.
CREATE OR REPLACE FUNCTION purser.ensure_provider_settlement_identity_valuation()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status = 'settled' AND NEW.settlement_currency = 'EUR'
       AND NEW.settled_eur_cents IS NULL AND NEW.fee_eur_cents IS NULL AND NEW.net_eur_cents IS NULL
       AND NEW.valuation_units_per_eur IS NULL AND NEW.valuation_reference_date IS NULL AND NEW.valuation_source IS NULL THEN
        NEW.settled_eur_cents := NEW.settled_amount_cents;
        NEW.fee_eur_cents := NEW.fee_cents;
        NEW.net_eur_cents := NEW.net_cents;
        NEW.valuation_units_per_eur := 1;
        NEW.valuation_reference_date := (NEW.settled_at AT TIME ZONE 'UTC')::date;
        NEW.valuation_source := 'identity';
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_provider_settlement_identity_valuation ON purser.provider_settlements;
CREATE TRIGGER trg_provider_settlement_identity_valuation
BEFORE INSERT OR UPDATE ON purser.provider_settlements
FOR EACH ROW EXECUTE FUNCTION purser.ensure_provider_settlement_identity_valuation();

CREATE UNIQUE INDEX IF NOT EXISTS uq_provider_settlements_balance_transaction
    ON purser.provider_settlements(provider, provider_balance_transaction_id)
    WHERE provider_balance_transaction_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_provider_settlements_pending
    ON purser.provider_settlements(provider, updated_at)
    WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_provider_settlements_tenant
    ON purser.provider_settlements(tenant_id, created_at DESC);

-- Position of the Mollie balance transaction reader per Mollie balance.
CREATE TABLE IF NOT EXISTS purser.mollie_balance_cursors (
    balance_id VARCHAR(64) PRIMARY KEY,
    last_transaction_id VARCHAR(64),
    last_transaction_created_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Read-only reconciliation views for payment-state drift checks.
CREATE OR REPLACE VIEW purser.payment_report_provider_objects_without_local_rows AS
SELECT ppo.id,
       ppo.provider,
       ppo.object_type,
       ppo.provider_object_id,
       ppo.tenant_id,
       ppo.local_reference_type,
       ppo.local_reference_id,
       ppo.intent_id,
       ppo.metadata,
       ppo.created_at,
       ppo.updated_at
FROM purser.provider_payment_objects ppo
LEFT JOIN purser.billing_payments bp
    ON ppo.local_reference_type = 'payment'
   AND ppo.local_reference_id = bp.id
LEFT JOIN purser.pending_topups pt
    ON ppo.local_reference_type = 'topup'
   AND ppo.local_reference_id = pt.id
LEFT JOIN purser.payment_provider_intents ppi
    ON ppo.local_reference_type = 'intent'
   AND ppo.local_reference_id = ppi.id
WHERE ppo.local_reference_id IS NOT NULL
  AND (
      (ppo.local_reference_type = 'payment' AND bp.id IS NULL)
      OR (ppo.local_reference_type = 'topup' AND pt.id IS NULL)
      OR (ppo.local_reference_type = 'intent' AND ppi.id IS NULL)
      OR (ppo.local_reference_type NOT IN ('payment', 'topup', 'intent'))
  );

CREATE OR REPLACE VIEW purser.payment_report_pending_failed_intents AS
SELECT id,
       tenant_id,
       provider,
       purpose,
       local_reference_type,
       local_reference_id,
       provider_customer_id,
       provider_session_id,
       provider_subscription_id,
       provider_payment_id,
       status,
       currency,
       amount_cents,
       idempotency_key,
       last_error,
       attempt_count,
       succeeded_at,
       expires_at,
       created_at,
       updated_at
FROM purser.payment_provider_intents
WHERE status IN ('pending', 'provider_open', 'sca_required', 'provider_call_failed', 'terminal_failed')
  AND updated_at < NOW() - INTERVAL '15 minutes';

-- Payments and reversals are compared with the amount the invoice was
-- presented in, in the original currency the payer was charged in.
CREATE OR REPLACE VIEW purser.payment_report_paid_invoice_amount_mismatch AS
WITH confirmed AS (
    SELECT invoice_id,
           COALESCE(original_currency, UPPER(currency)) AS currency,
           SUM(COALESCE(original_amount_cents, (amount * 100)::bigint)) AS confirmed_payment_cents
    FROM purser.billing_payments
    WHERE status = 'confirmed'
    GROUP BY invoice_id, COALESCE(original_currency, UPPER(currency))
),
reversed AS (
    SELECT invoice_id,
           UPPER(currency) AS currency,
           SUM(amount_cents) AS reversed_payment_cents
    FROM purser.payment_reversals
    WHERE status = 'succeeded'
    GROUP BY invoice_id, UPPER(currency)
)
SELECT bi.id AS invoice_id,
       bi.tenant_id,
       COALESCE(bi.presentment_currency, UPPER(bi.currency))::varchar(3) AS currency,
       COALESCE(bi.presentment_amount_cents, (bi.amount * 100)::bigint) AS invoice_amount_cents,
       COALESCE(c.confirmed_payment_cents, 0) AS confirmed_payment_cents,
       COALESCE(r.reversed_payment_cents, 0) AS reversed_payment_cents
FROM purser.billing_invoices bi
LEFT JOIN confirmed c
    ON c.invoice_id = bi.id AND c.currency = COALESCE(bi.presentment_currency, UPPER(bi.currency))
LEFT JOIN reversed r
    ON r.invoice_id = bi.id AND r.currency = COALESCE(bi.presentment_currency, UPPER(bi.currency))
WHERE bi.status = 'paid'
  AND COALESCE(c.confirmed_payment_cents, 0) - COALESCE(r.reversed_payment_cents, 0)
      <> COALESCE(bi.presentment_amount_cents, (bi.amount * 100)::bigint);

CREATE OR REPLACE VIEW purser.payment_report_reversals_without_payment_rows AS
SELECT pr.id,
       pr.tenant_id,
       pr.payment_id,
       pr.pending_topup_id,
       pr.invoice_id,
       pr.balance_transaction_id,
       pr.operator_credit_ledger_id,
       pr.provider,
       pr.reversal_type,
       pr.provider_reversal_id,
       pr.provider_charge_id,
       pr.amount_cents,
       pr.currency,
       pr.status,
       pr.reason,
       pr.operator_review_required,
       pr.actor_id,
       pr.actor_kind,
       pr.evidence_ref,
       pr.created_at,
       pr.updated_at
FROM purser.payment_reversals pr
LEFT JOIN purser.billing_payments bp ON pr.payment_id = bp.id
LEFT JOIN purser.pending_topups pt ON pr.pending_topup_id = pt.id
WHERE (pr.payment_id IS NOT NULL AND bp.id IS NULL)
   OR (pr.pending_topup_id IS NOT NULL AND pt.id IS NULL)
   OR (pr.payment_id IS NULL AND pr.pending_topup_id IS NULL);

CREATE OR REPLACE VIEW purser.payment_report_prepaid_negative_balances AS
SELECT id,
       tenant_id,
       balance_cents,
       balance_remainder_micro,
       currency,
       low_balance_threshold_cents,
       created_at,
       updated_at
FROM purser.prepaid_balances
WHERE balance_cents < 0;

CREATE OR REPLACE VIEW purser.payment_report_operator_credits_without_clawback AS
SELECT
    accrual.id,
    accrual.source_type,
    accrual.invoice_line_item_id,
    accrual.provider_usage_record_id,
    accrual.usage_adjustment_id,
    accrual.stripe_invoice_id,
    accrual.entry_type,
    accrual.reverses_ledger_id,
    accrual.cluster_owner_tenant_id,
    accrual.cluster_id,
    accrual.invoice_id,
    accrual.period_start,
    accrual.period_end,
    accrual.currency,
    accrual.gross_cents,
    accrual.platform_fee_cents,
    accrual.payable_cents,
    accrual.status,
    accrual.payout_batch_id,
    accrual.notes,
    accrual.created_at,
    accrual.updated_at
FROM purser.operator_credit_ledger accrual
JOIN purser.payment_reversals pr
    ON pr.invoice_id = accrual.invoice_id
   AND pr.status = 'succeeded'
LEFT JOIN purser.operator_credit_ledger clawback
    ON clawback.reverses_ledger_id = accrual.id
   AND clawback.entry_type = 'clawback'
WHERE accrual.entry_type = 'accrual'
  AND clawback.id IS NULL;

CREATE OR REPLACE VIEW purser.payment_report_stripe_meter_outbox_stuck AS
SELECT
    id,
    tenant_id,
    cluster_id,
    meter,
    stripe_meter_event_name,
    quantity,
    dimensions,
    period_start,
    period_end,
    invoice_id,
    invoice_line_item_id,
    sent_at,
    attempt_count,
    last_error,
    created_at,
    updated_at
FROM purser.stripe_meter_events_outbox
WHERE sent_at IS NULL
  AND attempt_count >= 5;

CREATE OR REPLACE VIEW purser.payment_report_invoice_email_outbox_stuck AS
SELECT id, invoice_id, tenant_id, recipient, attempts, next_attempt_at,
       last_error, created_at, updated_at, notification_type, reminder_stage
FROM purser.invoice_email_outbox
WHERE sent_at IS NULL
  AND attempts >= 5;

CREATE OR REPLACE VIEW purser.payment_report_webhook_inbox_stuck AS
SELECT id, provider, event_key, status, attempts, next_attempt_at,
       last_error, created_at, updated_at
FROM purser.provider_webhook_inbox
WHERE status <> 'processed'
  AND attempts >= 5;

-- ============================================================================
-- BILLING EVENT OUTBOX
-- ============================================================================
-- Durable outbox for Purser-emitted service events to Decklog. Producers
-- write a row in the same DB transaction as the billing mutation; a drain
-- worker dispatches with exponential backoff.

CREATE TABLE IF NOT EXISTS purser.billing_event_outbox (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    event_type    TEXT NOT NULL,
    tenant_id     UUID NOT NULL,
    user_id       TEXT NOT NULL DEFAULT '',
    resource_type TEXT NOT NULL DEFAULT '',
    resource_id   TEXT NOT NULL DEFAULT '',
    billing_event JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    claimed_at   TIMESTAMPTZ,
    lease_token  UUID,
    attempts     INTEGER NOT NULL DEFAULT 0,
    last_error   TEXT,
    completed_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_purser_billing_event_outbox_pending_range
    ON purser.billing_event_outbox(created_at ASC)
    WHERE completed_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_purser_billing_event_outbox_tenant
    ON purser.billing_event_outbox(tenant_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_purser_billing_event_outbox_completed_range
    ON purser.billing_event_outbox (completed_at ASC)
    WHERE completed_at IS NOT NULL;

-- ============================================================================
-- DOMAIN EVENT OUTBOX
-- pkg/events/outbox.TableDDL("purser"), verbatim. Billing, subscription,
-- payment, top-up, and suspension domain events commit here in the state
-- change's transaction; the relay delivers them to Decklog
-- PublishDomainEvents. A billing_event_outbox row written for the same fact
-- carries the domain event's ID as its id.

CREATE TABLE IF NOT EXISTS purser.domain_event_outbox (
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
    CONSTRAINT chk_purser_domain_event_outbox_scope CHECK (scope IN ('tenant', 'platform')),
    CONSTRAINT chk_purser_domain_event_outbox_scope_tenant CHECK ((scope = 'tenant') = (tenant_id IS NOT NULL))
);

CREATE INDEX IF NOT EXISTS idx_purser_domain_event_outbox_pending_range
    ON purser.domain_event_outbox (enqueued_at ASC, event_id)
    WHERE completed_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_purser_domain_event_outbox_aggregate
    ON purser.domain_event_outbox (aggregate_type, aggregate_id, enqueued_at, event_id)
    WHERE completed_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_purser_domain_event_outbox_completed_range
    ON purser.domain_event_outbox (completed_at ASC)
    WHERE completed_at IS NOT NULL;

-- ============================================================================
-- Meter validation surface
-- ----------------------------------------------------------------------------
-- The canonical billing path stamps every usage_records row with value_kind
-- and runs per-record validation; mismatched submissions land in
-- purser.usage_records_quarantine instead of usage_records.
-- See docs/architecture/meter-contracts.md.
-- ============================================================================

-- value_kind labels what shape of value a usage_records row carries. Fail
-- closed for fresh and upgraded schemas: producers must explicitly stamp
-- 'delta' before a rated row can enter invoice aggregation.
ALTER TABLE purser.usage_records
    ADD COLUMN IF NOT EXISTS value_kind VARCHAR(20) NOT NULL DEFAULT 'ignored';

-- Quarantine for rated submissions that fail the validator. Rows here
-- are not billed; operators inspect via /admin/billing/quarantine.
CREATE TABLE IF NOT EXISTS purser.usage_records_quarantine (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    cluster_id VARCHAR(100) NOT NULL DEFAULT '',
    usage_type VARCHAR(64) NOT NULL,
    usage_value DECIMAL(20,6) NOT NULL DEFAULT 0,
    usage_details JSONB DEFAULT '{}',
    period_start TIMESTAMP WITH TIME ZONE,
    period_end TIMESTAMP WITH TIME ZONE,
    granularity VARCHAR(20) NOT NULL DEFAULT '',
    value_kind VARCHAR(20),
    rejected_reason VARCHAR(100) NOT NULL,     -- 'unknown_meter' | 'granularity_mismatch' | 'value_kind_mismatch' | 'period_misaligned'
    rejected_at TIMESTAMP NOT NULL DEFAULT NOW(),
    source TEXT NOT NULL DEFAULT '',           -- 'kafka' | 'http' | etc.
    raw_payload JSONB DEFAULT '{}'             -- original submission for forensic replay
);

CREATE INDEX IF NOT EXISTS idx_purser_usage_records_quarantine_tenant
    ON purser.usage_records_quarantine(tenant_id, rejected_at DESC);

CREATE INDEX IF NOT EXISTS idx_purser_usage_records_quarantine_reason
    ON purser.usage_records_quarantine(rejected_reason, rejected_at DESC);

-- ============================================================================
-- Canonical-meter constraints
-- ----------------------------------------------------------------------------
-- Runs idempotently every schema-init. Pricing rule meter names are data, not
-- enum values: marketplace operators and future advanced jobs can add
-- canonical meter keys without widening a database CHECK constraint.
-- ============================================================================

-- Replace any older meter-name CHECK constraints with the canonical key shape.
ALTER TABLE purser.tier_pricing_rules
    DROP CONSTRAINT IF EXISTS chk_tier_pricing_meter;
ALTER TABLE purser.tier_pricing_rules
    ADD CONSTRAINT chk_tier_pricing_meter
    CHECK (meter ~ '^[a-z][a-z0-9_]{0,63}$');

ALTER TABLE purser.subscription_pricing_overrides
    DROP CONSTRAINT IF EXISTS chk_subscription_pricing_meter;
ALTER TABLE purser.subscription_pricing_overrides
    ADD CONSTRAINT chk_subscription_pricing_meter
    CHECK (meter ~ '^[a-z][a-z0-9_]{0,63}$');

-- Durable owner-transaction obligations for recompiling media authority.
CREATE TABLE IF NOT EXISTS purser.media_authority_refresh_outbox (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    source_event_id VARCHAR(255) NOT NULL UNIQUE,
    tenant_id UUID NOT NULL,
    reason VARCHAR(255) NOT NULL,
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    lease_expires_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    last_error TEXT,
    pending_since TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_purser_media_authority_refresh_status
        CHECK (status IN ('pending', 'delivering', 'completed')),
    CONSTRAINT chk_purser_media_authority_refresh_reason
        CHECK (btrim(reason) <> '')
);

CREATE INDEX IF NOT EXISTS idx_purser_media_authority_refresh_due_v2
    ON purser.media_authority_refresh_outbox(next_attempt_at ASC, created_at ASC)
    WHERE status <> 'completed';

CREATE INDEX IF NOT EXISTS idx_purser_media_authority_refresh_tenant
    ON purser.media_authority_refresh_outbox(tenant_id, created_at DESC);

CREATE UNIQUE INDEX IF NOT EXISTS idx_purser_media_authority_refresh_coalesced
    ON purser.media_authority_refresh_outbox(tenant_id, reason)
    WHERE status <> 'completed';

CREATE OR REPLACE FUNCTION purser.enqueue_media_authority_refresh(
    p_tenant_id UUID,
    p_reason TEXT
) RETURNS VOID
LANGUAGE plpgsql
AS $$
BEGIN
    IF p_tenant_id IS NULL THEN
        RETURN;
    END IF;
    INSERT INTO purser.media_authority_refresh_outbox(source_event_id, tenant_id, reason)
    VALUES (p_reason || ':' || gen_random_uuid()::text, p_tenant_id, p_reason)
    ON CONFLICT (tenant_id, reason) WHERE status <> 'completed'
    DO UPDATE SET
        revision = purser.media_authority_refresh_outbox.revision + 1,
        status = 'pending',
        next_attempt_at = NOW(),
        completed_at = NULL,
        last_error = NULL,
        -- This is the age of the oldest still-unfinished obligation, not the
        -- latest enqueue. Superseding revisions must not make a stuck queue look
        -- young again.
        pending_since = LEAST(
            purser.media_authority_refresh_outbox.pending_since,
            EXCLUDED.pending_since
        ),
        -- Keep an active delivery lease as a short serialization fence. The
        -- claimed revision can no longer complete this row, and the replacement
        -- revision becomes claimable as soon as that lease ends.
        lease_expires_at = CASE
            WHEN purser.media_authority_refresh_outbox.status = 'delivering'
            THEN purser.media_authority_refresh_outbox.lease_expires_at
            ELSE NULL
        END,
        updated_at = NOW();
END;
$$;

CREATE OR REPLACE FUNCTION purser.media_authority_subscription_changed()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    affected_tenant UUID;
BEGIN
    IF TG_OP = 'UPDATE'
       AND OLD.tier_id IS NOT DISTINCT FROM NEW.tier_id
       AND OLD.status IS NOT DISTINCT FROM NEW.status
       AND OLD.billing_model IS NOT DISTINCT FROM NEW.billing_model
       AND OLD.payment_method IS NOT DISTINCT FROM NEW.payment_method
       AND OLD.stripe_subscription_id IS NOT DISTINCT FROM NEW.stripe_subscription_id
       AND OLD.mollie_subscription_id IS NOT DISTINCT FROM NEW.mollie_subscription_id
       AND OLD.billing_period_start IS NOT DISTINCT FROM NEW.billing_period_start
       AND OLD.billing_period_end IS NOT DISTINCT FROM NEW.billing_period_end THEN
        RETURN NEW;
    END IF;
    affected_tenant := CASE WHEN TG_OP = 'DELETE' THEN OLD.tenant_id ELSE NEW.tenant_id END;
    PERFORM purser.enqueue_media_authority_refresh(affected_tenant, 'subscription_authority_changed');
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END;
$$;
CREATE OR REPLACE TRIGGER trg_tenant_subscription_media_authority
AFTER INSERT OR DELETE OR UPDATE OF tier_id, status, billing_model, payment_method,
    stripe_subscription_id, mollie_subscription_id, billing_period_start, billing_period_end
ON purser.tenant_subscriptions
FOR EACH ROW EXECUTE FUNCTION purser.media_authority_subscription_changed();

CREATE OR REPLACE FUNCTION purser.media_authority_prepaid_gate_changed()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    affected_tenant UUID;
BEGIN
    IF TG_OP = 'UPDATE' AND ((OLD.balance_cents <= 0) = (NEW.balance_cents <= 0)) THEN
        RETURN NEW;
    END IF;
    affected_tenant := CASE WHEN TG_OP = 'DELETE' THEN OLD.tenant_id ELSE NEW.tenant_id END;
    PERFORM purser.enqueue_media_authority_refresh(affected_tenant, 'prepaid_admission_gate_changed');
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END;
$$;
CREATE OR REPLACE TRIGGER trg_prepaid_balance_media_authority
AFTER INSERT OR DELETE OR UPDATE OF balance_cents
ON purser.prepaid_balances
FOR EACH ROW EXECUTE FUNCTION purser.media_authority_prepaid_gate_changed();

CREATE OR REPLACE FUNCTION purser.media_authority_subscription_entitlement_changed()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    affected_subscription UUID;
    affected_tenant UUID;
BEGIN
    -- An UPDATE that rewrites a row with its own values changes no authority.
    IF TG_OP = 'UPDATE' AND to_jsonb(OLD) - 'updated_at' = to_jsonb(NEW) - 'updated_at' THEN
        RETURN NEW;
    END IF;
    affected_subscription := CASE WHEN TG_OP = 'DELETE' THEN OLD.subscription_id ELSE NEW.subscription_id END;
    SELECT tenant_id INTO affected_tenant
    FROM purser.tenant_subscriptions
    WHERE id = affected_subscription;
    PERFORM purser.enqueue_media_authority_refresh(affected_tenant, 'subscription_entitlement_changed');
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END;
$$;
CREATE OR REPLACE TRIGGER trg_subscription_entitlement_media_authority
AFTER INSERT OR UPDATE OR DELETE
ON purser.subscription_entitlement_overrides
FOR EACH ROW EXECUTE FUNCTION purser.media_authority_subscription_entitlement_changed();

CREATE OR REPLACE FUNCTION purser.media_authority_tier_changed()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    old_tier UUID;
    new_tier UUID;
    change_reason TEXT;
BEGIN
    -- An UPDATE that rewrites a row with its own values changes no authority.
    IF TG_OP = 'UPDATE' AND to_jsonb(OLD) - 'updated_at' = to_jsonb(NEW) - 'updated_at' THEN
        RETURN NEW;
    END IF;
    old_tier := CASE WHEN TG_OP IN ('UPDATE', 'DELETE') THEN OLD.tier_id ELSE NULL END;
    new_tier := CASE WHEN TG_OP IN ('INSERT', 'UPDATE') THEN NEW.tier_id ELSE NULL END;
    change_reason := CASE TG_TABLE_NAME
        WHEN 'tier_entitlements' THEN 'tier_entitlement_changed'
        ELSE 'tier_allowance_changed'
    END;
    INSERT INTO purser.media_authority_refresh_outbox(source_event_id, tenant_id, reason)
    SELECT change_reason || ':' || gen_random_uuid()::text, affected.tenant_id, change_reason
    FROM (
        SELECT DISTINCT subscriptions.tenant_id
        FROM purser.tenant_subscriptions AS subscriptions
        WHERE subscriptions.tier_id IN (old_tier, new_tier)
          AND subscriptions.status <> 'cancelled'
    ) AS affected
    ON CONFLICT (tenant_id, reason) WHERE status <> 'completed'
    DO UPDATE SET
        revision = purser.media_authority_refresh_outbox.revision + 1,
        status = 'pending', next_attempt_at = NOW(), completed_at = NULL,
        last_error = NULL,
        lease_expires_at = CASE WHEN purser.media_authority_refresh_outbox.status = 'delivering'
            THEN purser.media_authority_refresh_outbox.lease_expires_at ELSE NULL END,
        updated_at = NOW();
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END;
$$;
CREATE OR REPLACE TRIGGER trg_tier_entitlement_media_authority
AFTER INSERT OR UPDATE OR DELETE
ON purser.tier_entitlements
FOR EACH ROW EXECUTE FUNCTION purser.media_authority_tier_changed();
CREATE OR REPLACE TRIGGER trg_tier_pricing_media_authority
AFTER INSERT OR UPDATE OR DELETE
ON purser.tier_pricing_rules
FOR EACH ROW EXECUTE FUNCTION purser.media_authority_tier_changed();

CREATE OR REPLACE FUNCTION purser.media_authority_billing_tier_changed()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    affected_tier UUID;
BEGIN
    -- An UPDATE that rewrites a row with its own values changes no authority.
    IF TG_OP = 'UPDATE' AND to_jsonb(OLD) - 'updated_at' = to_jsonb(NEW) - 'updated_at' THEN
        RETURN NEW;
    END IF;
    affected_tier := CASE WHEN TG_OP = 'DELETE' THEN OLD.id ELSE NEW.id END;
    INSERT INTO purser.media_authority_refresh_outbox(source_event_id, tenant_id, reason)
    SELECT 'billing_tier_authority_changed:' || gen_random_uuid()::text,
           affected.tenant_id, 'billing_tier_authority_changed'
    FROM (
        SELECT DISTINCT subscriptions.tenant_id
        FROM purser.tenant_subscriptions AS subscriptions
        WHERE subscriptions.tier_id = affected_tier
          AND subscriptions.status <> 'cancelled'
    ) AS affected
    ON CONFLICT (tenant_id, reason) WHERE status <> 'completed'
    DO UPDATE SET
        revision = purser.media_authority_refresh_outbox.revision + 1,
        status = 'pending', next_attempt_at = NOW(), completed_at = NULL,
        last_error = NULL,
        lease_expires_at = CASE WHEN purser.media_authority_refresh_outbox.status = 'delivering'
            THEN purser.media_authority_refresh_outbox.lease_expires_at ELSE NULL END,
        updated_at = NOW();
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END;
$$;

CREATE OR REPLACE TRIGGER trg_billing_tier_media_authority
AFTER INSERT OR DELETE OR UPDATE OF tier_name, tier_level, is_active, features,
    processes_live, processes_dvr, processes_clip, processes_dvr_finalize, processes_vod
ON purser.billing_tiers
FOR EACH ROW EXECUTE FUNCTION purser.media_authority_billing_tier_changed();

CREATE OR REPLACE FUNCTION purser.media_authority_usage_changed()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    affected_tenant UUID;
    affected_meter TEXT;
BEGIN
    -- A redelivered usage report upserts the same values and changes no allowance.
    IF TG_OP = 'UPDATE' AND to_jsonb(OLD) - 'updated_at' = to_jsonb(NEW) - 'updated_at' THEN
        RETURN NEW;
    END IF;
    affected_tenant := CASE WHEN TG_OP = 'DELETE' THEN OLD.tenant_id ELSE NEW.tenant_id END;
    affected_meter := CASE WHEN TG_OP = 'DELETE' THEN OLD.usage_type ELSE NEW.usage_type END;
    IF affected_meter = 'delivered_minutes' THEN
        PERFORM purser.enqueue_media_authority_refresh(affected_tenant, 'allowance_usage_changed');
    END IF;
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END;
$$;

CREATE OR REPLACE TRIGGER trg_usage_record_media_authority
AFTER INSERT OR DELETE OR UPDATE OF usage_type, usage_value, value_kind, granularity, period_start, period_end
ON purser.usage_records
FOR EACH ROW EXECUTE FUNCTION purser.media_authority_usage_changed();

CREATE OR REPLACE TRIGGER trg_usage_adjustment_media_authority
AFTER INSERT OR DELETE OR UPDATE OF usage_type, delta_value, status, period_start, period_end
ON purser.usage_adjustments
FOR EACH ROW EXECUTE FUNCTION purser.media_authority_usage_changed();


CREATE TABLE IF NOT EXISTS purser.livepeer_funding_attempts (
    id BIGSERIAL PRIMARY KEY,
    gateway_address VARCHAR(42) NOT NULL,
    funding_day DATE NOT NULL DEFAULT (CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date,
    amount_wei NUMERIC(78, 0) NOT NULL CHECK (amount_wei > 0),
    deposit_wei NUMERIC(78, 0) NOT NULL CHECK (deposit_wei >= 0),
    reserve_wei NUMERIC(78, 0) NOT NULL CHECK (reserve_wei >= 0),
    tx_hash TEXT,
    error_message TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_livepeer_funding_attempts_day
    ON purser.livepeer_funding_attempts(funding_day, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_livepeer_funding_attempts_gateway
    ON purser.livepeer_funding_attempts(gateway_address, created_at DESC);

-- A billing document states its customer and supplier as they were when it
-- was issued. customer_snapshot is the tenant's billing name, company,
-- address, VAT number and billing email at issue; supplier_snapshot is the
-- supplier identity Purser was configured with at issue. Crypto invoices carry
-- both parties in their own columns, and simplified invoices their supplier.
-- A document without a snapshot renders the current details instead.
ALTER TABLE purser.billing_invoices
    ADD COLUMN IF NOT EXISTS customer_snapshot JSONB,
    ADD COLUMN IF NOT EXISTS supplier_snapshot JSONB;
ALTER TABLE purser.billing_payments
    ADD COLUMN IF NOT EXISTS customer_snapshot JSONB,
    ADD COLUMN IF NOT EXISTS supplier_snapshot JSONB;
ALTER TABLE purser.credit_notes
    ADD COLUMN IF NOT EXISTS customer_snapshot JSONB,
    ADD COLUMN IF NOT EXISTS supplier_snapshot JSONB;
ALTER TABLE purser.simplified_invoices
    ADD COLUMN IF NOT EXISTS customer_snapshot JSONB;

-- The tenant's billing details as a document records them when it is issued.
-- A tenant without a subscription row has empty details, so the document
-- states that it had none rather than reading later ones.
CREATE OR REPLACE FUNCTION purser.billing_customer_snapshot(document_tenant_id UUID)
RETURNS JSONB
LANGUAGE sql
STABLE
AS $$
    SELECT jsonb_build_object(
        'name', COALESCE(subscription.billing_name, ''),
        'company', COALESCE(subscription.billing_company, ''),
        'address', COALESCE(subscription.billing_address, '{}'::jsonb),
        'vat_number', COALESCE(subscription.tax_id, ''),
        'email', COALESCE(subscription.billing_email, '')
    )
    FROM (SELECT 1) AS document
    LEFT JOIN purser.tenant_subscriptions AS subscription ON subscription.tenant_id = document_tenant_id
    LIMIT 1;
$$;

-- Immutable pricing phases preserve the arrangement used to rate past usage.
CREATE TABLE IF NOT EXISTS purser.subscription_operator_grant_history (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    subscription_id UUID NOT NULL REFERENCES purser.tenant_subscriptions(id) ON DELETE CASCADE,
    tier_id UUID NOT NULL REFERENCES purser.billing_tiers(id),
    fallback_tier_id UUID REFERENCES purser.billing_tiers(id),
    base_price NUMERIC(10,2),
    waive_usage BOOLEAN NOT NULL,
    collection VARCHAR(16) NOT NULL,
    expires_at TIMESTAMPTZ,
    reason TEXT NOT NULL,
    granted_by TEXT,
    granted_at TIMESTAMPTZ NOT NULL,
    ended_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_operator_grant_history_tenant_time
ON purser.subscription_operator_grant_history(tenant_id, granted_at, ended_at);
CREATE INDEX IF NOT EXISTS idx_operator_grants_expiry
ON purser.subscription_operator_grants(expires_at ASC) WHERE expires_at IS NOT NULL;

-- The transaction-local frameworks.operator_grant_boundary carries a late expiry
-- deadline to this trigger so historical prices end at the deadline, not sweep time.
CREATE OR REPLACE FUNCTION purser.archive_operator_grant()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO purser.subscription_operator_grant_history
        (tenant_id, subscription_id, tier_id, fallback_tier_id, base_price, waive_usage,
         collection, expires_at, reason, granted_by, granted_at, ended_at)
    SELECT ts.tenant_id, OLD.subscription_id, ts.tier_id,
           OLD.fallback_tier_id, OLD.base_price, OLD.waive_usage, OLD.collection,
           OLD.expires_at, OLD.reason, OLD.granted_by, OLD.granted_at,
           LEAST(COALESCE(OLD.expires_at, 'infinity'::timestamptz),
               CASE WHEN TG_OP = 'UPDATE' THEN NEW.granted_at
               ELSE COALESCE(NULLIF(current_setting('frameworks.operator_grant_boundary', true), '')::timestamptz, NOW()) END)
    FROM purser.tenant_subscriptions ts WHERE ts.id = OLD.subscription_id;
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END;
$$;
CREATE OR REPLACE TRIGGER trg_operator_grant_history
BEFORE UPDATE OF base_price, waive_usage, collection, expires_at, reason, granted_by, granted_at, fallback_tier_id, assigned_tier_id OR DELETE ON purser.subscription_operator_grants
FOR EACH ROW EXECUTE FUNCTION purser.archive_operator_grant();

CREATE OR REPLACE FUNCTION purser.operator_grant_authority_changed()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE affected UUID;
BEGIN
    SELECT tenant_id INTO affected FROM purser.tenant_subscriptions
    WHERE id = CASE WHEN TG_OP = 'DELETE' THEN OLD.subscription_id ELSE NEW.subscription_id END;
    IF affected IS NOT NULL THEN
        PERFORM purser.enqueue_media_authority_refresh(affected, 'subscription_authority_changed');
    END IF;
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END;
$$;
CREATE OR REPLACE TRIGGER trg_operator_grant_authority
AFTER INSERT OR UPDATE OF base_price, waive_usage, collection, expires_at, reason, granted_by, granted_at, fallback_tier_id, assigned_tier_id OR DELETE ON purser.subscription_operator_grants
FOR EACH ROW EXECUTE FUNCTION purser.operator_grant_authority_changed();


CREATE INDEX IF NOT EXISTS idx_operator_grant_history_listing
ON purser.subscription_operator_grant_history(granted_at DESC, subscription_id, ended_at ASC);
CREATE INDEX IF NOT EXISTS idx_operator_grants_listing
ON purser.subscription_operator_grants(granted_at DESC, subscription_id);

CREATE INDEX IF NOT EXISTS idx_operator_grant_history_expiry
ON purser.subscription_operator_grant_history(expires_at ASC) WHERE expires_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_operator_grants_expiry_retry
ON purser.subscription_operator_grants(expiry_attempted_at ASC NULLS FIRST, expires_at ASC)
WHERE expires_at IS NOT NULL;

-- Emails telling a tenant its operator grant ends soon ('ending', seven days
-- before expires_at) or has ended ('ended'). One row per subscription, kind
-- and end time, so an extended grant is announced again for its new end.
CREATE TABLE IF NOT EXISTS purser.operator_grant_notices (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    subscription_id UUID NOT NULL REFERENCES purser.tenant_subscriptions(id) ON DELETE CASCADE,
    kind VARCHAR(16) NOT NULL,
    ends_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    attempted_at TIMESTAMPTZ,
    failures INTEGER NOT NULL DEFAULT 0,
    error TEXT,
    notified_at TIMESTAMPTZ,
    abandoned_at TIMESTAMPTZ,
    CONSTRAINT chk_operator_grant_notice_kind CHECK (kind IN ('ending', 'ended')),
    CONSTRAINT uq_operator_grant_notice UNIQUE (subscription_id, kind, ends_at)
);

CREATE INDEX IF NOT EXISTS idx_operator_grant_notices_pending
ON purser.operator_grant_notices(attempted_at ASC, ends_at)
WHERE notified_at IS NULL AND abandoned_at IS NULL;

-- Unsent ending notices, for the platform-wide stale-notice discard.
CREATE INDEX IF NOT EXISTS idx_operator_grant_notices_unsent_ending
ON purser.operator_grant_notices(ends_at ASC)
WHERE kind = 'ending' AND notified_at IS NULL;

-- A tenant's notices by kind and end time, for the operator resend flow.
CREATE INDEX IF NOT EXISTS idx_operator_grant_notices_tenant
ON purser.operator_grant_notices(tenant_id ASC, kind ASC, ends_at ASC);

-- Binding a fallback writes its parent row as well as locking it. Yugabyte's
-- Read Committed retirement statement must restart its snapshot after waiting
-- on a concurrent binding, so its guard sees the newly committed grant.
CREATE OR REPLACE FUNCTION purser.fence_operator_grant_fallback_binding()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.fallback_tier_id IS NOT NULL AND
       (TG_OP = 'INSERT' OR NEW.fallback_tier_id IS DISTINCT FROM OLD.fallback_tier_id) THEN
        UPDATE purser.billing_tiers SET operator_grant_fallback_revision = operator_grant_fallback_revision + 1
        WHERE id = NEW.fallback_tier_id;
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_fence_operator_grant_fallback_binding
BEFORE INSERT OR UPDATE OF fallback_tier_id ON purser.subscription_operator_grants
FOR EACH ROW EXECUTE FUNCTION purser.fence_operator_grant_fallback_binding();

CREATE OR REPLACE FUNCTION purser.guard_operator_grant_fallback_retirement()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF COALESCE(OLD.is_active, true) AND NOT COALESCE(NEW.is_active, true)
       AND EXISTS (SELECT 1 FROM purser.subscription_operator_grants grant_row
                   WHERE grant_row.fallback_tier_id=OLD.id) THEN
        RAISE EXCEPTION 'billing tier is the fallback of an outstanding operator grant' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_guard_operator_grant_fallback_retirement
BEFORE UPDATE OF is_active ON purser.billing_tiers
FOR EACH ROW EXECUTE FUNCTION purser.guard_operator_grant_fallback_retirement();

CREATE TABLE IF NOT EXISTS purser.checkout_recovery_audit (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    intent_id UUID NOT NULL REFERENCES purser.payment_provider_intents(id),
    actor_id TEXT NOT NULL,
    reason TEXT NOT NULL,
    outcome TEXT NOT NULL DEFAULT 'requested',
    detail TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_checkout_recovery_audit_tenant
    ON purser.checkout_recovery_audit(tenant_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_provider_checkout_unresolved
ON purser.payment_provider_intents(created_at ASC, id ASC)
WHERE purpose IN ('tenant_subscription_checkout', 'mollie_first_payment', 'mollie_subscription_create')
  AND status IN ('pending', 'provider_open', 'provider_call_failed');

CREATE TABLE IF NOT EXISTS purser.tenant_billing_closures (
    tenant_id UUID PRIMARY KEY,
    closed_at TIMESTAMPTZ NOT NULL,
    source_event_id TEXT NOT NULL,
    provider_subscriptions JSONB NOT NULL DEFAULT '[]'::jsonb,
    providers_cancelled_at TIMESTAMPTZ,
    finalized_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS purser.subscription_tier_upgrades (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    old_tier_id UUID NOT NULL,
    tier_id UUID NOT NULL,
    actor_id TEXT NOT NULL,
    old_period_start TIMESTAMPTZ NOT NULL,
    old_period_end TIMESTAMPTZ NOT NULL,
    requested_at TIMESTAMPTZ NOT NULL,
    provider TEXT NOT NULL,
    collection_provider TEXT NOT NULL,
    customer_id TEXT NOT NULL,
    provider_subscription_id TEXT NOT NULL,
    stripe_price_id TEXT NOT NULL,
    old_base_cents BIGINT NOT NULL,
    base_cents BIGINT NOT NULL,
    state TEXT NOT NULL DEFAULT 'requested',
    provider_receipt JSONB NOT NULL DEFAULT '{}',
    recovery_requested_at TIMESTAMPTZ,
    recovery_actor_id TEXT,
    recovery_reason TEXT,
    -- Set by an explicit operator waiver on a provider-applied purchase.
    metering_waived_at TIMESTAMPTZ,
    metering_waiver_actor_id TEXT,
    metering_waiver_reason TEXT,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- The process that is asking the provider about this upgrade, and until
    -- when its request can still take effect.
    provider_call_id UUID,
    provider_call_until TIMESTAMPTZ,
    CONSTRAINT chk_tier_upgrade_state CHECK (state IN ('requested','provider_applied','pricing_applied','completed','cancelled')),
    CONSTRAINT chk_tier_upgrade_provider CHECK (provider IN ('stripe','mollie','advance','invoice')),
    CONSTRAINT chk_tier_upgrade_period CHECK (old_period_end > old_period_start)
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_subscription_tier_upgrade_pending
    ON purser.subscription_tier_upgrades (tenant_id)
    WHERE state IN ('requested','provider_applied','pricing_applied');
CREATE INDEX IF NOT EXISTS idx_subscription_tier_upgrades_tenant
    ON purser.subscription_tier_upgrades (tenant_id ASC, provider_subscription_id ASC, requested_at DESC);

CREATE INDEX IF NOT EXISTS idx_provider_refund_settlement_payment
    ON purser.provider_webhook_inbox ((headers->>'provider') ASC, (headers->>'provider_payment_id') ASC)
    WHERE provider = 'refund_settlement';

-- Recovery inventories use failure cohorts and ordered queue heads.
CREATE INDEX IF NOT EXISTS idx_operator_credit_clawback_origin
    ON purser.operator_credit_ledger (
        reverses_ledger_id ASC
    )
    INCLUDE (gross_cents, platform_fee_cents)
    WHERE entry_type = 'clawback';

CREATE INDEX IF NOT EXISTS idx_operator_grants_failed
    ON purser.subscription_operator_grants (
        expiry_failures ASC,
        subscription_id ASC
    )
    WHERE expiry_error IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_subscription_fallback_due_retry
    ON purser.tenant_subscriptions (
        free_fallback_at ASC,
        tenant_id ASC
    )
    INCLUDE (id, free_fallback_attempted_at)
    WHERE free_fallback_at IS NOT NULL
      AND free_fallback_moved_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_subscription_fallback_notice_retry
    ON purser.tenant_subscriptions (
        free_fallback_notice_attempted_at ASC NULLS FIRST,
        free_fallback_at ASC,
        tenant_id ASC
    )
    INCLUDE (id, free_fallback_notice_failures)
    WHERE free_fallback_at IS NOT NULL
      AND (free_fallback_moved_at IS NOT NULL OR free_fallback_notified_at IS NULL)
      AND free_fallback_notice_abandoned_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_subscription_fallback_failed
    ON purser.tenant_subscriptions (
        free_fallback_failures ASC,
        tenant_id ASC
    )
    INCLUDE (id)
    WHERE free_fallback_at IS NOT NULL
      AND free_fallback_moved_at IS NULL
      AND free_fallback_error IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_subscription_fallback_wait
    ON purser.tenant_subscriptions (
        free_fallback_wait_since ASC,
        tenant_id ASC
    )
    INCLUDE (id)
    WHERE free_fallback_at IS NOT NULL
      AND free_fallback_moved_at IS NULL
      AND free_fallback_wait_since IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_subscription_fallback_notice_failed
    ON purser.tenant_subscriptions (
        free_fallback_notice_failures ASC,
        tenant_id ASC
    )
    INCLUDE (id)
    WHERE free_fallback_at IS NOT NULL
      AND free_fallback_notice_error IS NOT NULL
      AND free_fallback_notice_abandoned_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_provider_inbox_failed_attempts
    ON purser.provider_webhook_inbox (
        attempts ASC,
        id ASC
    )
    WHERE status IN ('pending', 'failed', 'processing');

CREATE INDEX IF NOT EXISTS idx_provider_inbox_unresolved_age
    ON purser.provider_webhook_inbox (
        unresolved_since ASC,
        id ASC
    )
    WHERE status IN ('pending', 'failed', 'processing')
      AND unresolved_since IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_provider_inbox_recovery_listing
    ON purser.provider_webhook_inbox (
        created_at ASC,
        id ASC
    )
    WHERE status <> 'processed';

CREATE INDEX IF NOT EXISTS idx_provider_inbox_recovery_tenant
    ON purser.provider_webhook_inbox (
        (headers->>'tenant_id') ASC,
        created_at ASC,
        id ASC
    )
    WHERE status <> 'processed';

CREATE INDEX IF NOT EXISTS idx_subscription_stripe_customer_latest
    ON purser.tenant_subscriptions (
        stripe_customer_id ASC,
        created_at DESC
    )
    INCLUDE (tenant_id)
    WHERE stripe_customer_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_mollie_unbound_funding_listing
ON purser.payment_provider_intents (created_at ASC, id ASC)
WHERE provider = 'mollie' AND purpose = 'mollie_first_payment'
  AND status = 'succeeded' AND amount_cents > 0
  AND provider_payment_id IS NOT NULL AND provider_mandate_id IS NULL
  AND activated_at IS NULL AND recovery_started_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_mollie_unbound_funding_tenant
ON purser.payment_provider_intents (tenant_id ASC, created_at ASC, id ASC)
WHERE provider = 'mollie' AND purpose = 'mollie_first_payment'
  AND status = 'succeeded' AND amount_cents > 0
  AND provider_payment_id IS NOT NULL AND provider_mandate_id IS NULL
  AND activated_at IS NULL AND recovery_started_at IS NULL;

ALTER TABLE purser.tenant_subscriptions
    ADD COLUMN IF NOT EXISTS billing_customer_type VARCHAR(16) NOT NULL DEFAULT 'unspecified';
ALTER TABLE purser.tenant_subscriptions
    DROP CONSTRAINT IF EXISTS chk_billing_customer_type;
ALTER TABLE purser.tenant_subscriptions
    ADD CONSTRAINT chk_billing_customer_type
    CHECK (billing_customer_type IN ('unspecified', 'consumer', 'business'));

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

CREATE INDEX IF NOT EXISTS idx_billing_invoices_financial_audit
ON purser.billing_invoices(tenant_id, id);

CREATE INDEX IF NOT EXISTS idx_billing_payments_financial_audit
ON purser.billing_payments(invoice_id, id);

CREATE INDEX IF NOT EXISTS idx_simplified_invoices_financial_audit
ON purser.simplified_invoices(tenant_id, id);

CREATE INDEX IF NOT EXISTS idx_crypto_invoices_financial_audit
ON purser.crypto_invoices(tenant_id, id);

CREATE INDEX IF NOT EXISTS idx_credit_notes_financial_audit
ON purser.credit_notes(tenant_id, id);

CREATE INDEX IF NOT EXISTS idx_provider_settlements_financial_audit
ON purser.provider_settlements(tenant_id, id);

CREATE INDEX IF NOT EXISTS idx_pending_topups_financial_audit
ON purser.pending_topups(tenant_id, id);

CREATE INDEX IF NOT EXISTS idx_balance_transactions_financial_audit
ON purser.balance_transactions(tenant_id, id);

ALTER TABLE purser.simplified_invoices
    ADD COLUMN IF NOT EXISTS tax_assessment JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE purser.simplified_invoices
    DROP CONSTRAINT IF EXISTS chk_simplified_invoices_tax_assessment;
ALTER TABLE purser.simplified_invoices
    ADD CONSTRAINT chk_simplified_invoices_tax_assessment CHECK (jsonb_typeof(tax_assessment) = 'object');

ALTER TABLE purser.crypto_invoices
    ADD COLUMN IF NOT EXISTS tax_assessment JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE purser.crypto_invoices
    DROP CONSTRAINT IF EXISTS chk_crypto_invoices_tax_assessment;
ALTER TABLE purser.crypto_invoices
    ADD CONSTRAINT chk_crypto_invoices_tax_assessment CHECK (jsonb_typeof(tax_assessment) = 'object');

CREATE OR REPLACE FUNCTION purser.prevent_crypto_tax_assessment_change()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.tax_assessment IS DISTINCT FROM OLD.tax_assessment THEN
        RAISE EXCEPTION 'issued crypto tax assessment is immutable; issue a correction document';
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER simplified_invoices_tax_assessment_guard
    BEFORE UPDATE ON purser.simplified_invoices
    FOR EACH ROW EXECUTE FUNCTION purser.prevent_crypto_tax_assessment_change();
CREATE OR REPLACE TRIGGER crypto_invoices_tax_assessment_guard
    BEFORE UPDATE ON purser.crypto_invoices
    FOR EACH ROW EXECUTE FUNCTION purser.prevent_crypto_tax_assessment_change();

ALTER TABLE purser.billing_payments ADD COLUMN IF NOT EXISTS tenant_id UUID;

CREATE OR REPLACE FUNCTION purser.set_payment_tenant()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE owner UUID;
BEGIN
    SELECT tenant_id INTO STRICT owner FROM purser.billing_invoices WHERE id=NEW.invoice_id;
    IF NEW.tenant_id IS NOT NULL AND NEW.tenant_id IS DISTINCT FROM owner THEN
        RAISE EXCEPTION 'payment tenant does not own the invoice';
    END IF;
    NEW.tenant_id := owner;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER billing_payment_tenant_guard
BEFORE INSERT OR UPDATE ON purser.billing_payments
FOR EACH ROW EXECUTE FUNCTION purser.set_payment_tenant();

ALTER TABLE purser.billing_payments DROP CONSTRAINT IF EXISTS billing_payment_tenant_required;
ALTER TABLE purser.billing_payments ADD CONSTRAINT billing_payment_tenant_required CHECK(tenant_id IS NOT NULL);

CREATE INDEX IF NOT EXISTS idx_billing_payments_tenant_id_uuid ON purser.billing_payments(tenant_id,id);

ALTER TABLE purser.billing_invoices
ADD COLUMN IF NOT EXISTS net_eur_cents BIGINT,
ADD COLUMN IF NOT EXISTS vat_eur_cents BIGINT,
ADD COLUMN IF NOT EXISTS gross_eur_cents BIGINT,
ADD COLUMN IF NOT EXISTS document_net_minor BIGINT,
ADD COLUMN IF NOT EXISTS document_vat_minor BIGINT,
ADD COLUMN IF NOT EXISTS document_gross_minor BIGINT,
ADD COLUMN IF NOT EXISTS tax_status TEXT NOT NULL DEFAULT 'legacy_unknown',
ADD COLUMN IF NOT EXISTS tax_policy_version TEXT,
ADD COLUMN IF NOT EXISTS tax_decision JSONB,
ADD COLUMN IF NOT EXISTS tax_summary JSONB,
ADD COLUMN IF NOT EXISTS tax_point_at TIMESTAMPTZ;
ALTER TABLE purser.invoice_line_items
ADD COLUMN IF NOT EXISTS net_eur_cents BIGINT,
ADD COLUMN IF NOT EXISTS vat_eur_cents BIGINT,
ADD COLUMN IF NOT EXISTS gross_eur_cents BIGINT,
ADD COLUMN IF NOT EXISTS vat_rate_bps INTEGER,
ADD COLUMN IF NOT EXISTS tax_treatment TEXT,
ADD COLUMN IF NOT EXISTS tax_point_at TIMESTAMPTZ;
ALTER TABLE purser.credit_notes
ADD COLUMN IF NOT EXISTS net_eur_cents BIGINT,
ADD COLUMN IF NOT EXISTS vat_eur_cents BIGINT,
ADD COLUMN IF NOT EXISTS gross_eur_cents BIGINT,
ADD COLUMN IF NOT EXISTS document_net_minor BIGINT,
ADD COLUMN IF NOT EXISTS document_vat_minor BIGINT,
ADD COLUMN IF NOT EXISTS document_gross_minor BIGINT,
ADD COLUMN IF NOT EXISTS tax_policy_version TEXT,
ADD COLUMN IF NOT EXISTS tax_summary JSONB;
ALTER TABLE purser.billing_invoices DROP CONSTRAINT IF EXISTS invoice_tax_amounts;
ALTER TABLE purser.billing_invoices ADD CONSTRAINT invoice_tax_amounts CHECK((
 (tax_status IN ('legacy_unknown','review') AND net_eur_cents IS NULL AND vat_eur_cents IS NULL AND gross_eur_cents IS NULL)
 OR (tax_status IN ('ready','no_supply') AND net_eur_cents>=0 AND vat_eur_cents>=0 AND gross_eur_cents=net_eur_cents+vat_eur_cents
 AND document_net_minor>=0 AND document_vat_minor>=0 AND document_gross_minor=document_net_minor+document_vat_minor
 AND tax_point_at IS NOT NULL AND tax_policy_version IS NOT NULL AND tax_decision IS NOT NULL AND tax_summary IS NOT NULL AND jsonb_typeof(tax_decision)='object' AND jsonb_typeof(tax_summary)='array')) IS TRUE);
CREATE OR REPLACE FUNCTION purser.retain_issued_invoice_tax()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 -- An erasure records the recipient that the document shows until then.
 IF OLD.customer_snapshot IS NULL AND NEW.customer_snapshot IS NOT NULL AND purser.erasing_tenant(OLD.tenant_id)
     AND to_jsonb(NEW) - 'customer_snapshot' = to_jsonb(OLD) - 'customer_snapshot' THEN
     RETURN NEW;
 END IF;
 IF OLD.tax_status IN ('ready','no_supply') AND
 ROW(NEW.net_eur_cents,NEW.vat_eur_cents,NEW.gross_eur_cents,NEW.document_net_minor,NEW.document_vat_minor,NEW.document_gross_minor,NEW.tax_status,NEW.tax_policy_version,NEW.tax_decision,NEW.tax_summary,NEW.tax_point_at,NEW.customer_snapshot,NEW.supplier_snapshot)
 IS DISTINCT FROM ROW(OLD.net_eur_cents,OLD.vat_eur_cents,OLD.gross_eur_cents,OLD.document_net_minor,OLD.document_vat_minor,OLD.document_gross_minor,OLD.tax_status,OLD.tax_policy_version,OLD.tax_decision,OLD.tax_summary,OLD.tax_point_at,OLD.customer_snapshot,OLD.supplier_snapshot)
 THEN RAISE EXCEPTION 'issued invoice tax facts are immutable; issue a credit note'; END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER billing_invoice_tax_guard BEFORE UPDATE ON purser.billing_invoices FOR EACH ROW EXECUTE FUNCTION purser.retain_issued_invoice_tax();

CREATE OR REPLACE FUNCTION purser.freeze_credit_note_tax()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE original_net BIGINT; original_vat BIGINT; original_gross BIGINT;
        original_doc_net BIGINT; original_doc_vat BIGINT; original_doc_gross BIGINT;
        original_currency TEXT; original_policy TEXT; original_summary JSONB;
        original_customer JSONB; original_supplier JSONB;
        previous_gross BIGINT; cumulative_gross BIGINT;
BEGIN
    IF NEW.source_document_type='invoice' THEN
        SELECT net_eur_cents,vat_eur_cents,gross_eur_cents,document_net_minor,document_vat_minor,document_gross_minor,
               COALESCE(presentment_currency,currency),tax_policy_version,tax_summary,customer_snapshot,supplier_snapshot
        INTO original_net,original_vat,original_gross,original_doc_net,original_doc_vat,original_doc_gross,original_currency,original_policy,original_summary,original_customer,original_supplier
        FROM purser.billing_invoices WHERE tenant_id=NEW.tenant_id AND id=NEW.source_document_id FOR UPDATE;
    ELSIF NEW.source_document_type='simplified_invoice' THEN
        SELECT net_eur_cents,vat_eur_cents,amount_eur_cents,net_amount_cents,vat_amount_cents,gross_amount_cents,
               currency,tax_policy_ref,jsonb_build_array(jsonb_build_object('rate_bps',vat_rate_bps,'treatment',tax_validation_status)),tax_assessment->'customer_profile',jsonb_build_object('name',supplier_name,'address',supplier_address,'vat_number',supplier_vat_number,'registration_number',supplier_registration_number)
        INTO original_net,original_vat,original_gross,original_doc_net,original_doc_vat,original_doc_gross,original_currency,original_policy,original_summary,original_customer,original_supplier
        FROM purser.simplified_invoices WHERE tenant_id=NEW.tenant_id AND id=NEW.source_document_id FOR UPDATE;
    ELSIF NEW.source_document_type='crypto_invoice' THEN
        SELECT net_eur_cents,vat_eur_cents,amount_eur_cents,net_amount_cents,vat_amount_cents,gross_amount_cents,
               currency,tax_policy_ref,jsonb_build_array(jsonb_build_object('rate_bps',vat_rate_bps,'treatment',tax_validation_status)),tax_assessment->'customer_profile',jsonb_build_object('name',supplier_name,'address',supplier_address,'vat_number',supplier_vat_number,'registration_number',supplier_registration_number)
        INTO original_net,original_vat,original_gross,original_doc_net,original_doc_vat,original_doc_gross,original_currency,original_policy,original_summary,original_customer,original_supplier
        FROM purser.crypto_invoices WHERE tenant_id=NEW.tenant_id AND id=NEW.source_document_id FOR UPDATE;
    END IF;
    IF NOT FOUND THEN RAISE EXCEPTION 'credit source does not belong to tenant'; END IF;
    IF EXISTS(SELECT 1 FROM purser.credit_notes WHERE tenant_id=NEW.tenant_id AND source_document_type=NEW.source_document_type AND source_document_id=NEW.source_document_id AND reversal_reference_type=NEW.reversal_reference_type AND reversal_reference_id=NEW.reversal_reference_id AND amount_cents=NEW.amount_cents AND currency=NEW.currency) THEN RETURN NEW; END IF;
    IF original_customer IS NOT NULL THEN NEW.customer_snapshot:=original_customer; END IF;
    IF original_supplier IS NOT NULL THEN NEW.supplier_snapshot:=original_supplier; END IF;
    IF original_gross IS NULL OR original_doc_gross IS NULL THEN
        NEW.evidence_json:=NEW.evidence_json||jsonb_build_object('tax_status','legacy_unknown');
        RETURN NEW;
    END IF;
    IF NEW.currency<>original_currency THEN RAISE EXCEPTION 'credit currency differs from source'; END IF;
    SELECT COALESCE(SUM(amount_cents),0) INTO previous_gross FROM purser.credit_notes
    WHERE tenant_id=NEW.tenant_id AND source_document_type=NEW.source_document_type AND source_document_id=NEW.source_document_id;
    cumulative_gross:=previous_gross+NEW.amount_cents;
    IF cumulative_gross>original_doc_gross OR original_doc_gross<=0 THEN RAISE EXCEPTION 'cumulative credits exceed original supply'; END IF;
    NEW.document_gross_minor:=NEW.amount_cents;
    NEW.document_vat_minor:=ROUND(original_doc_vat::numeric*cumulative_gross/original_doc_gross)-ROUND(original_doc_vat::numeric*previous_gross/original_doc_gross);
    NEW.document_net_minor:=NEW.document_gross_minor-NEW.document_vat_minor;
    NEW.gross_eur_cents:=ROUND(original_gross::numeric*cumulative_gross/original_doc_gross)-ROUND(original_gross::numeric*previous_gross/original_doc_gross);
    NEW.vat_eur_cents:=ROUND(original_vat::numeric*cumulative_gross/original_doc_gross)-ROUND(original_vat::numeric*previous_gross/original_doc_gross);
    NEW.net_eur_cents:=NEW.gross_eur_cents-NEW.vat_eur_cents;
    NEW.tax_policy_version:=original_policy;
    NEW.tax_summary:=jsonb_build_object('source_tax_groups',original_summary,'net_eur_cents',NEW.net_eur_cents,'vat_eur_cents',NEW.vat_eur_cents,'gross_eur_cents',NEW.gross_eur_cents);
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER credit_note_tax_snapshot BEFORE INSERT ON purser.credit_notes FOR EACH ROW EXECUTE FUNCTION purser.freeze_credit_note_tax();

CREATE OR REPLACE FUNCTION purser.retain_issued_invoice_line()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE issued BOOLEAN;
BEGIN
 IF TG_OP='INSERT' THEN
 SELECT tax_status IN ('ready','no_supply') INTO issued FROM purser.billing_invoices WHERE tenant_id=NEW.tenant_id AND id=NEW.invoice_id;
 ELSE
 SELECT tax_status IN ('ready','no_supply') INTO issued FROM purser.billing_invoices WHERE tenant_id=OLD.tenant_id AND id=OLD.invoice_id;
 END IF;
 IF issued THEN
  -- An erased account's lines go with their invoice, once its retention ended.
  IF TG_OP='DELETE' AND purser.erasing_tenant(OLD.tenant_id) AND EXISTS (
   SELECT 1 FROM purser.billing_invoices WHERE id=OLD.invoice_id AND retention_until<=NOW()
  ) THEN RETURN OLD; END IF;
  IF TG_OP IN ('DELETE','INSERT') THEN RAISE EXCEPTION 'issued invoice lines are immutable'; END IF;
  IF ROW(NEW.tenant_id,NEW.invoice_id,NEW.line_key,NEW.amount,NEW.quantity,NEW.unit_price,NEW.description,NEW.currency,NEW.net_eur_cents,NEW.vat_eur_cents,NEW.gross_eur_cents,NEW.vat_rate_bps,NEW.tax_treatment,NEW.tax_point_at)
  IS DISTINCT FROM ROW(OLD.tenant_id,OLD.invoice_id,OLD.line_key,OLD.amount,OLD.quantity,OLD.unit_price,OLD.description,OLD.currency,OLD.net_eur_cents,OLD.vat_eur_cents,OLD.gross_eur_cents,OLD.vat_rate_bps,OLD.tax_treatment,OLD.tax_point_at)
  THEN RAISE EXCEPTION 'issued invoice lines are immutable'; END IF;
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER invoice_line_tax_guard BEFORE INSERT OR UPDATE OR DELETE ON purser.invoice_line_items FOR EACH ROW EXECUTE FUNCTION purser.retain_issued_invoice_line();

ALTER TABLE purser.pending_topups
ADD COLUMN IF NOT EXISTS net_eur_cents BIGINT,
ADD COLUMN IF NOT EXISTS vat_eur_cents BIGINT,
ADD COLUMN IF NOT EXISTS gross_eur_cents BIGINT,
ADD COLUMN IF NOT EXISTS tax_assessment JSONB,
ADD COLUMN IF NOT EXISTS tax_document_id UUID;
ALTER TABLE purser.billing_invoices
ADD COLUMN IF NOT EXISTS source_reference_type TEXT,
ADD COLUMN IF NOT EXISTS source_reference_id TEXT,
ADD COLUMN IF NOT EXISTS prepaid_financial_credit_eur_cents BIGINT NOT NULL DEFAULT 0,
ADD COLUMN IF NOT EXISTS absorbed_vat_eur_cents BIGINT NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX IF NOT EXISTS idx_billing_invoice_source_reference ON purser.billing_invoices(tenant_id,source_reference_type,source_reference_id) WHERE source_reference_id IS NOT NULL;
CREATE TABLE IF NOT EXISTS purser.prepaid_funding_lots(
 id UUID PRIMARY KEY DEFAULT gen_random_uuid(),tenant_id UUID NOT NULL,
 source_reference_type TEXT NOT NULL,source_reference_id TEXT NOT NULL,
 source_document_id UUID,
 funding_balance_transaction_id UUID,
 classification TEXT NOT NULL CHECK(classification IN ('taxed_advance','legacy_unknown')),
 net_credit_eur_cents BIGINT NOT NULL CHECK(net_credit_eur_cents>=0),
 remaining_net_eur_cents BIGINT NOT NULL CHECK(remaining_net_eur_cents>=0 AND remaining_net_eur_cents<=net_credit_eur_cents),
 vat_eur_cents BIGINT, gross_eur_cents BIGINT,tax_assessment JSONB,
 remaining_vat_eur_cents BIGINT NOT NULL DEFAULT 0,
 revoked_net_eur_cents BIGINT NOT NULL DEFAULT 0,revoked_vat_eur_cents BIGINT NOT NULL DEFAULT 0,
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),retention_until TIMESTAMPTZ NOT NULL DEFAULT NOW()+INTERVAL '10 years',
 UNIQUE(tenant_id,source_reference_type,source_reference_id)
);
CREATE INDEX IF NOT EXISTS idx_prepaid_funding_lots_tenant_fifo ON purser.prepaid_funding_lots(tenant_id,created_at,id);
CREATE TABLE IF NOT EXISTS purser.prepaid_funding_allocations(
 tenant_id UUID NOT NULL, lot_id UUID NOT NULL,
 reference_type TEXT NOT NULL,reference_id TEXT NOT NULL,net_eur_cents BIGINT NOT NULL CHECK(net_eur_cents>0),
 vat_eur_cents BIGINT NOT NULL,returned_net_eur_cents BIGINT NOT NULL DEFAULT 0,returned_vat_eur_cents BIGINT NOT NULL DEFAULT 0, created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 PRIMARY KEY(tenant_id,reference_type,reference_id,lot_id)
);

CREATE TABLE IF NOT EXISTS purser.provider_billing_documents (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    provider TEXT NOT NULL CHECK(provider='stripe'),
    provider_account_id TEXT NOT NULL,
    livemode BOOLEAN NOT NULL,
    document_kind TEXT NOT NULL CHECK(document_kind IN ('provider_invoice','provider_credit_note')),
    provider_document_id TEXT NOT NULL,
    original_number TEXT NOT NULL,
    source_invoice_id TEXT,
    status TEXT NOT NULL,
    currency CHAR(3) NOT NULL,
    net_minor BIGINT,
    vat_minor BIGINT,
    gross_minor BIGINT NOT NULL,
    tax_status TEXT NOT NULL CHECK(tax_status IN ('ready','legacy_unknown')),
    tax_groups JSONB NOT NULL,
    supplier_snapshot JSONB NOT NULL,
    customer_snapshot JSONB NOT NULL,
    raw_facts JSONB NOT NULL,
    original_pdf_url TEXT,
    original_pdf BYTEA,
    pdf_sha256 TEXT,
    issued_at TIMESTAMPTZ NOT NULL,
    captured_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    retention_until TIMESTAMPTZ NOT NULL DEFAULT NOW()+INTERVAL '10 years',
    UNIQUE(provider,provider_account_id,livemode,document_kind,provider_document_id),
    CONSTRAINT provider_document_tax_math CHECK(tax_status<>'ready' OR (net_minor IS NOT NULL AND vat_minor IS NOT NULL AND net_minor+vat_minor=gross_minor)),
    CONSTRAINT provider_document_pdf_hash CHECK((original_pdf IS NULL AND pdf_sha256 IS NULL) OR (original_pdf IS NOT NULL AND length(pdf_sha256)=64))
);
CREATE INDEX IF NOT EXISTS idx_provider_billing_documents_tenant_issued ON purser.provider_billing_documents(tenant_id,issued_at DESC,id DESC);
CREATE OR REPLACE FUNCTION purser.retain_provider_document_facts()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF ROW(NEW.tenant_id,NEW.provider,NEW.provider_account_id,NEW.livemode,NEW.document_kind,NEW.provider_document_id,NEW.original_number,NEW.source_invoice_id,NEW.currency,NEW.net_minor,NEW.vat_minor,NEW.gross_minor,NEW.tax_status,NEW.tax_groups,NEW.supplier_snapshot,NEW.customer_snapshot,NEW.raw_facts,NEW.issued_at)
 IS DISTINCT FROM ROW(OLD.tenant_id,OLD.provider,OLD.provider_account_id,OLD.livemode,OLD.document_kind,OLD.provider_document_id,OLD.original_number,OLD.source_invoice_id,OLD.currency,OLD.net_minor,OLD.vat_minor,OLD.gross_minor,OLD.tax_status,OLD.tax_groups,OLD.supplier_snapshot,OLD.customer_snapshot,OLD.raw_facts,OLD.issued_at)
 THEN RAISE EXCEPTION 'original provider document facts are immutable'; END IF;
 IF OLD.original_pdf IS NOT NULL AND ROW(NEW.original_pdf,NEW.pdf_sha256) IS DISTINCT FROM ROW(OLD.original_pdf,OLD.pdf_sha256)
 THEN RAISE EXCEPTION 'original provider PDF is immutable'; END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER provider_document_facts_guard BEFORE UPDATE ON purser.provider_billing_documents FOR EACH ROW EXECUTE FUNCTION purser.retain_provider_document_facts();
CREATE OR REPLACE TRIGGER provider_document_retention_guard BEFORE DELETE ON purser.provider_billing_documents FOR EACH ROW EXECUTE FUNCTION purser.prevent_billing_document_early_delete();

ALTER TABLE purser.provider_billing_documents ADD COLUMN IF NOT EXISTS tax_assessment JSONB NOT NULL DEFAULT '{}'::jsonb;
CREATE OR REPLACE FUNCTION purser.retain_provider_document_facts()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF ROW(NEW.tenant_id,NEW.provider,NEW.provider_account_id,NEW.livemode,NEW.document_kind,NEW.provider_document_id,NEW.original_number,NEW.source_invoice_id,NEW.currency,NEW.net_minor,NEW.vat_minor,NEW.gross_minor,NEW.tax_status,NEW.tax_groups,NEW.supplier_snapshot,NEW.customer_snapshot,NEW.raw_facts,NEW.tax_assessment,NEW.issued_at)
 IS DISTINCT FROM ROW(OLD.tenant_id,OLD.provider,OLD.provider_account_id,OLD.livemode,OLD.document_kind,OLD.provider_document_id,OLD.original_number,OLD.source_invoice_id,OLD.currency,OLD.net_minor,OLD.vat_minor,OLD.gross_minor,OLD.tax_status,OLD.tax_groups,OLD.supplier_snapshot,OLD.customer_snapshot,OLD.raw_facts,OLD.tax_assessment,OLD.issued_at)
 THEN RAISE EXCEPTION 'original provider document facts are immutable'; END IF;
 IF OLD.original_pdf IS NOT NULL AND ROW(NEW.original_pdf,NEW.pdf_sha256) IS DISTINCT FROM ROW(OLD.original_pdf,OLD.pdf_sha256)
 THEN RAISE EXCEPTION 'original provider PDF is immutable'; END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER provider_document_facts_guard BEFORE UPDATE ON purser.provider_billing_documents FOR EACH ROW EXECUTE FUNCTION purser.retain_provider_document_facts();
CREATE OR REPLACE TRIGGER provider_document_retention_guard BEFORE DELETE ON purser.provider_billing_documents FOR EACH ROW EXECUTE FUNCTION purser.prevent_billing_document_early_delete();
CREATE TABLE IF NOT EXISTS purser.provider_tax_profiles (
 tenant_id UUID NOT NULL,
 profile_sha256 TEXT NOT NULL CHECK(length(profile_sha256)=64),
 profile JSONB NOT NULL,
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 retention_until TIMESTAMPTZ NOT NULL DEFAULT NOW()+INTERVAL '10 years',
 PRIMARY KEY(tenant_id,profile_sha256)
);
CREATE OR REPLACE FUNCTION purser.retain_provider_tax_profile() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'provider tax assessments are immutable'; END;
$$;
CREATE OR REPLACE TRIGGER provider_tax_profile_guard BEFORE UPDATE ON purser.provider_tax_profiles FOR EACH ROW EXECUTE FUNCTION purser.retain_provider_tax_profile();
CREATE OR REPLACE TRIGGER provider_tax_profile_retention_guard BEFORE DELETE ON purser.provider_tax_profiles FOR EACH ROW EXECUTE FUNCTION purser.prevent_billing_document_early_delete();

ALTER TABLE purser.pending_topups DROP CONSTRAINT IF EXISTS pending_topups_tax_document_id_fkey;
ALTER TABLE purser.pending_topups ADD CONSTRAINT pending_topups_tax_document_id_fkey FOREIGN KEY (tax_document_id) REFERENCES purser.billing_invoices(id);
ALTER TABLE purser.prepaid_funding_lots DROP CONSTRAINT IF EXISTS prepaid_funding_lots_source_document_id_fkey;
ALTER TABLE purser.prepaid_funding_lots ADD CONSTRAINT prepaid_funding_lots_source_document_id_fkey FOREIGN KEY (source_document_id) REFERENCES purser.billing_invoices(id);
ALTER TABLE purser.prepaid_funding_lots DROP CONSTRAINT IF EXISTS prepaid_funding_lots_funding_balance_transaction_id_fkey;
ALTER TABLE purser.prepaid_funding_lots ADD CONSTRAINT prepaid_funding_lots_funding_balance_transaction_id_fkey FOREIGN KEY (funding_balance_transaction_id) REFERENCES purser.balance_transactions(id);
ALTER TABLE purser.prepaid_funding_allocations DROP CONSTRAINT IF EXISTS prepaid_funding_allocations_lot_id_fkey;
ALTER TABLE purser.prepaid_funding_allocations ADD CONSTRAINT prepaid_funding_allocations_lot_id_fkey FOREIGN KEY (lot_id) REFERENCES purser.prepaid_funding_lots(id);

CREATE OR REPLACE FUNCTION purser.allocate_prepaid_funding_inventory()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE before_balance BIGINT; remaining BIGINT; gap BIGINT; required BIGINT; take BIGINT; tax_take BIGINT; restore BIGINT; tax_restore BIGINT;
        lot RECORD; allocation RECORD; applied_description TEXT;
BEGIN
 IF NEW.amount_cents=0 THEN RETURN NEW; END IF;
 IF NEW.reference_type IN ('payment_reversal','x402_failed','crypto_reorg','x402_reorg') THEN RETURN NEW; END IF;
 IF NEW.amount_cents>0 THEN
  IF NEW.reference_type IS DISTINCT FROM 'invoice_credit' OR NEW.description NOT LIKE 'Invoice credit returned: %' THEN RETURN NEW; END IF;
  required:=NEW.amount_cents;
  applied_description:=REPLACE(NEW.description,'Invoice credit returned: ','Invoice credit: ');
  FOR allocation IN
   SELECT a.lot_id,a.net_eur_cents,a.returned_net_eur_cents,a.vat_eur_cents,a.returned_vat_eur_cents,a.reference_type,a.reference_id
   FROM purser.prepaid_funding_allocations a JOIN purser.prepaid_funding_lots l ON l.id=a.lot_id AND l.tenant_id=a.tenant_id
   JOIN purser.balance_transactions b ON b.tenant_id=a.tenant_id AND b.id::text=a.reference_id
   WHERE a.tenant_id=NEW.tenant_id AND a.reference_type='balance_transaction' AND b.reference_type='invoice_credit'
   AND b.description=applied_description AND a.returned_net_eur_cents<a.net_eur_cents
   ORDER BY b.created_at DESC,b.id DESC,l.created_at DESC,l.id DESC FOR UPDATE OF a,l
  LOOP
   EXIT WHEN required<=0;
   SELECT id,net_credit_eur_cents,vat_eur_cents,remaining_net_eur_cents,remaining_vat_eur_cents,revoked_net_eur_cents,revoked_vat_eur_cents INTO lot FROM purser.prepaid_funding_lots WHERE tenant_id=NEW.tenant_id AND id=allocation.lot_id FOR UPDATE;
   take:=LEAST(required,allocation.net_eur_cents-allocation.returned_net_eur_cents);
   tax_take:=ROUND(allocation.vat_eur_cents::numeric*(allocation.returned_net_eur_cents+take)/allocation.net_eur_cents)-allocation.returned_vat_eur_cents;
   restore:=LEAST(take,GREATEST(lot.net_credit_eur_cents-lot.revoked_net_eur_cents-lot.remaining_net_eur_cents,0));
   tax_restore:=LEAST(tax_take,GREATEST(COALESCE(lot.vat_eur_cents,0)-lot.revoked_vat_eur_cents-lot.remaining_vat_eur_cents,0));
   UPDATE purser.prepaid_funding_lots SET remaining_net_eur_cents=remaining_net_eur_cents+restore,remaining_vat_eur_cents=remaining_vat_eur_cents+tax_restore WHERE tenant_id=NEW.tenant_id AND id=allocation.lot_id;
   UPDATE purser.prepaid_funding_allocations SET returned_net_eur_cents=returned_net_eur_cents+take,returned_vat_eur_cents=returned_vat_eur_cents+tax_take WHERE tenant_id=NEW.tenant_id AND lot_id=allocation.lot_id AND reference_type=allocation.reference_type AND reference_id=allocation.reference_id;
   required:=required-take;
  END LOOP;
  RETURN NEW;
 END IF;
 before_balance:=GREATEST(NEW.balance_after_cents-NEW.amount_cents,0);
 SELECT COALESCE(SUM(remaining_net_eur_cents),0) INTO remaining FROM purser.prepaid_funding_lots WHERE tenant_id=NEW.tenant_id;
 gap:=before_balance-remaining;
 IF gap>0 THEN
  INSERT INTO purser.prepaid_funding_lots(tenant_id,source_reference_type,source_reference_id,classification,net_credit_eur_cents,remaining_net_eur_cents,tax_assessment)
  VALUES(NEW.tenant_id,'unclassified_balance',NEW.id::text,'legacy_unknown',gap,gap,'{"tax_status":"legacy_unknown"}') ON CONFLICT(tenant_id,source_reference_type,source_reference_id) DO NOTHING;
 END IF;
 required:=LEAST(-NEW.amount_cents,before_balance);
 FOR lot IN SELECT id,net_credit_eur_cents,vat_eur_cents,remaining_net_eur_cents,remaining_vat_eur_cents,revoked_net_eur_cents,revoked_vat_eur_cents FROM purser.prepaid_funding_lots WHERE tenant_id=NEW.tenant_id AND remaining_net_eur_cents>0 ORDER BY created_at,id FOR UPDATE
 LOOP
  EXIT WHEN required<=0;
  take:=LEAST(required,lot.remaining_net_eur_cents);
  tax_take:=CASE WHEN take=lot.remaining_net_eur_cents THEN lot.remaining_vat_eur_cents ELSE ROUND(lot.remaining_vat_eur_cents::numeric*take/lot.remaining_net_eur_cents) END;
  UPDATE purser.prepaid_funding_lots SET remaining_net_eur_cents=remaining_net_eur_cents-take,remaining_vat_eur_cents=remaining_vat_eur_cents-tax_take WHERE tenant_id=NEW.tenant_id AND id=lot.id;
  INSERT INTO purser.prepaid_funding_allocations(tenant_id,lot_id,reference_type,reference_id,net_eur_cents,vat_eur_cents)
  VALUES(NEW.tenant_id,lot.id,'balance_transaction',NEW.id::text,take,tax_take);
  required:=required-take;
 END LOOP;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER prepaid_funding_inventory AFTER INSERT ON purser.balance_transactions FOR EACH ROW EXECUTE FUNCTION purser.allocate_prepaid_funding_inventory();

ALTER TABLE purser.provider_tax_profiles ADD COLUMN IF NOT EXISTS id UUID NOT NULL DEFAULT gen_random_uuid() UNIQUE;
CREATE INDEX IF NOT EXISTS idx_provider_documents_tenant_id ON purser.provider_billing_documents(tenant_id,id);
CREATE INDEX IF NOT EXISTS idx_provider_tax_profiles_tenant_id ON purser.provider_tax_profiles(tenant_id,id);


CREATE OR REPLACE FUNCTION purser.retain_issued_credit_note()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 -- An erasure records the recipient that the document shows until then.
 IF OLD.customer_snapshot IS NULL AND NEW.customer_snapshot IS NOT NULL AND purser.erasing_tenant(OLD.tenant_id)
     AND to_jsonb(NEW) - 'customer_snapshot' = to_jsonb(OLD) - 'customer_snapshot' THEN
     RETURN NEW;
 END IF;
 IF ROW(NEW.tenant_id,NEW.credit_note_number,NEW.source_document_type,NEW.source_document_id,NEW.reversal_reference_type,NEW.reversal_reference_id,NEW.amount_cents,NEW.currency,NEW.reason,NEW.issued_at,NEW.customer_snapshot,NEW.supplier_snapshot,NEW.net_eur_cents,NEW.vat_eur_cents,NEW.gross_eur_cents,NEW.document_net_minor,NEW.document_vat_minor,NEW.document_gross_minor,NEW.tax_policy_version,NEW.tax_summary)
 IS DISTINCT FROM ROW(OLD.tenant_id,OLD.credit_note_number,OLD.source_document_type,OLD.source_document_id,OLD.reversal_reference_type,OLD.reversal_reference_id,OLD.amount_cents,OLD.currency,OLD.reason,OLD.issued_at,OLD.customer_snapshot,OLD.supplier_snapshot,OLD.net_eur_cents,OLD.vat_eur_cents,OLD.gross_eur_cents,OLD.document_net_minor,OLD.document_vat_minor,OLD.document_gross_minor,OLD.tax_policy_version,OLD.tax_summary)
 THEN RAISE EXCEPTION 'issued credit note facts are immutable'; END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER issued_credit_note_guard BEFORE UPDATE ON purser.credit_notes FOR EACH ROW EXECUTE FUNCTION purser.retain_issued_credit_note();

CREATE INDEX IF NOT EXISTS idx_prepaid_funding_lots_tenant_source_document
ON purser.prepaid_funding_lots(tenant_id,source_document_id);
CREATE INDEX IF NOT EXISTS idx_prepaid_funding_lots_active_remaining
ON purser.prepaid_funding_lots(tenant_id) INCLUDE(remaining_net_eur_cents)
WHERE remaining_net_eur_cents>0;
CREATE INDEX IF NOT EXISTS idx_balance_transactions_invoice_credit_key
ON purser.balance_transactions(tenant_id,description,id)
WHERE reference_type='invoice_credit';
CREATE INDEX IF NOT EXISTS idx_billing_invoice_phase_close_latest
ON purser.billing_invoices(tenant_id,period_end DESC NULLS LAST)
WHERE (document_kind='prepaid_statement' AND usage_details->'statement'->>'closes_prepaid_phase'='true')
 OR (document_kind='invoice' AND usage_details->>'closes_postpaid_phase'='true');
CREATE INDEX IF NOT EXISTS idx_simplified_invoice_tenant_reference_lower
ON purser.simplified_invoices(tenant_id,reference_type,LOWER(reference_id));
CREATE INDEX IF NOT EXISTS idx_crypto_invoice_tenant_reference_lower
ON purser.crypto_invoices(tenant_id,reference_type,LOWER(reference_id));
CREATE INDEX IF NOT EXISTS idx_billing_invoice_tenant_reference_lower
ON purser.billing_invoices(tenant_id,source_reference_type,LOWER(source_reference_id))
WHERE tax_status='ready';
CREATE INDEX IF NOT EXISTS idx_provider_usage_credit_allocation
ON purser.provider_usage_records(usage_tenant_id,work_cluster_id,usage_type,period_start,period_end)
WHERE value_kind='delta' AND granularity='minute_5' AND usage_value<>0;
CREATE INDEX IF NOT EXISTS idx_usage_adjustment_credit_allocation
ON purser.usage_adjustments(tenant_id,cluster_id,usage_type,period_start,period_end)
WHERE value_kind='correction_delta' AND status='applied' AND delta_value<>0;
CREATE INDEX IF NOT EXISTS idx_cluster_subscription_stripe_owner
ON purser.cluster_subscriptions(stripe_customer_id ASC,tenant_id ASC)
WHERE stripe_customer_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_tenant_subscription_stripe_owner
ON purser.tenant_subscriptions(stripe_customer_id ASC,tenant_id ASC)
WHERE stripe_customer_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_provider_intent_stripe_owner
ON purser.payment_provider_intents(provider_customer_id ASC,tenant_id ASC)
WHERE provider='stripe' AND provider_customer_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_billing_payments_confirmed_invoice
ON purser.billing_payments(invoice_id,currency)
INCLUDE(amount,reversed_amount_cents,tenant_id)
WHERE status='confirmed';
CREATE INDEX IF NOT EXISTS idx_billing_payments_owner_verification_range
ON purser.billing_payments(id ASC) INCLUDE(invoice_id,tenant_id);
CREATE INDEX IF NOT EXISTS idx_billing_invoices_overlap_end
ON purser.billing_invoices(tenant_id,base_fee_period_end,base_fee_period_start DESC,id)
WHERE base_fee_period_start IS NOT NULL AND base_fee_period_end IS NOT NULL
 AND usage_details->'unused_share_returned' IS NULL;
CREATE INDEX IF NOT EXISTS idx_billing_invoices_document_time
ON purser.billing_invoices(tenant_id,COALESCE(finalized_at,created_at) DESC,id DESC)
WHERE status<>'draft' AND COALESCE(finalized_at,created_at) IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_billing_invoices_document_unknown_time
ON purser.billing_invoices(tenant_id,id DESC)
WHERE status<>'draft' AND finalized_at IS NULL AND created_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_billing_payments_document_time
ON purser.billing_payments(tenant_id,COALESCE(confirmed_at,created_at) DESC,id DESC)
WHERE status='confirmed' AND COALESCE(confirmed_at,created_at) IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_billing_payments_document_unknown_time
ON purser.billing_payments(tenant_id,id DESC)
WHERE status='confirmed' AND confirmed_at IS NULL AND created_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_simplified_invoices_document_time
ON purser.simplified_invoices(tenant_id,issued_at DESC,id DESC)
WHERE tax_validation_status<>'location_review';
CREATE INDEX IF NOT EXISTS idx_crypto_invoices_document_time
ON purser.crypto_invoices(tenant_id,issued_at DESC,id DESC)
WHERE tax_validation_status<>'location_review';
CREATE INDEX IF NOT EXISTS idx_credit_notes_document_time
ON purser.credit_notes(tenant_id,issued_at DESC,id DESC);

CREATE INDEX IF NOT EXISTS idx_billing_tax_reviews_tenant_id ON purser.crypto_accounting_anomalies(tenant_id,id);

CREATE INDEX IF NOT EXISTS idx_billing_invoices_tenant_created
ON purser.billing_invoices(tenant_id,created_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS idx_payment_provider_intents_tenant_created
ON purser.payment_provider_intents(tenant_id,created_at DESC,id DESC);

-- Accepted recurring terms are retained before provider synchronization. An
-- append-only history distinguishes a return to an earlier profile from its
-- first use and fixes which expected terms existed when a renewal was issued.
CREATE TABLE IF NOT EXISTS purser.provider_tax_assessments (
 id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
 tenant_id UUID NOT NULL,
 profile_sha256 TEXT NOT NULL CHECK(length(profile_sha256)=64),
 assessed_at TIMESTAMPTZ NOT NULL,
 assessment JSONB NOT NULL CHECK(jsonb_typeof(assessment)='object'),
 retention_until TIMESTAMPTZ NOT NULL DEFAULT NOW()+INTERVAL '10 years'
);
CREATE INDEX IF NOT EXISTS idx_provider_tax_assessments_at_point
 ON purser.provider_tax_assessments(tenant_id,assessed_at DESC,id DESC);
CREATE OR REPLACE TRIGGER provider_tax_assessment_guard
 BEFORE UPDATE ON purser.provider_tax_assessments
 FOR EACH ROW EXECUTE FUNCTION purser.retain_provider_tax_profile();
CREATE OR REPLACE TRIGGER provider_tax_assessment_retention_guard
 BEFORE DELETE ON purser.provider_tax_assessments
 FOR EACH ROW EXECUTE FUNCTION purser.prevent_billing_document_early_delete();

CREATE INDEX IF NOT EXISTS idx_provider_tax_assessments_audit ON purser.provider_tax_assessments(tenant_id,id);

-- tax_assessed_since is NULL for a billing relationship that keeps the untaxed
-- treatment it was sold under. Rows present when this column is added keep NULL;
-- rows created afterwards start assessed tax handling when they are created.
ALTER TABLE purser.tenant_subscriptions
    ADD COLUMN IF NOT EXISTS tax_assessed_since TIMESTAMPTZ;
ALTER TABLE purser.tenant_subscriptions
    ALTER COLUMN tax_assessed_since SET DEFAULT NOW();


CREATE INDEX IF NOT EXISTS idx_provider_inbox_blocked
    ON purser.provider_webhook_inbox(id ASC) WHERE status = 'blocked';
CREATE INDEX IF NOT EXISTS idx_provider_inbox_bound_recovery_tenant
    ON purser.provider_webhook_inbox((COALESCE(tenant_id::text, headers->>'tenant_id')) ASC, created_at ASC, id ASC)
    WHERE status <> 'processed';
CREATE INDEX IF NOT EXISTS idx_provider_settlements_valuation_queue
    ON purser.provider_settlements(updated_at ASC, id ASC) WHERE status = 'recorded';
CREATE INDEX IF NOT EXISTS idx_provider_settlements_supported_queue
    ON purser.provider_settlements(settlement_currency ASC, updated_at ASC, id ASC)
    WHERE status = 'blocked' AND last_error_code = 'unsupported_currency';

CREATE INDEX IF NOT EXISTS idx_provider_inbox_blocked_payment
 ON purser.provider_webhook_inbox(provider ASC, tenant_id ASC, provider_payment_id ASC) WHERE status='blocked';


-- Service and operator diagnostics share the same failure and ownership rules.
CREATE OR REPLACE VIEW purser.provider_webhook_failures AS
SELECT id, COALESCE(tenant_id::text, NULLIF(headers->>'tenant_id', ''), 'unbound') AS tenant_id
FROM (
 SELECT id, tenant_id, headers FROM purser.provider_webhook_inbox
 WHERE status IN ('pending', 'failed', 'processing') AND attempts > 1
 UNION
 SELECT id, tenant_id, headers FROM purser.provider_webhook_inbox
 WHERE status IN ('pending', 'failed', 'processing') AND unresolved_since < NOW() - INTERVAL '14 days'
 UNION
 SELECT id, tenant_id, headers FROM purser.provider_webhook_inbox WHERE status='blocked'
) failures;


CREATE INDEX IF NOT EXISTS idx_provider_settlements_recovery_listing
 ON purser.provider_settlements(created_at ASC,id ASC) WHERE status IN ('recorded','blocked');
CREATE INDEX IF NOT EXISTS idx_provider_settlements_recovery_tenant
 ON purser.provider_settlements(tenant_id ASC,created_at ASC,id ASC) WHERE status IN ('recorded','blocked');
CREATE INDEX IF NOT EXISTS idx_provider_settlements_recovery_state
 ON purser.provider_settlements(status ASC,settled_at ASC,id ASC) WHERE status IN ('recorded','blocked');

CREATE OR REPLACE VIEW purser.provider_settlement_failures AS
 SELECT id,tenant_id::text AS tenant_id FROM purser.provider_settlements WHERE status='blocked'
 UNION
 SELECT id,tenant_id::text AS tenant_id FROM purser.provider_settlements
 WHERE status='recorded' AND settled_at < NOW()-INTERVAL '14 days';

CREATE OR REPLACE VIEW purser.billing_recovery_failures AS
 SELECT 'webhook:'||id::text AS id,tenant_id FROM purser.provider_webhook_failures
 UNION ALL
 SELECT 'settlement:'||id::text AS id,tenant_id FROM purser.provider_settlement_failures;

CREATE INDEX IF NOT EXISTS idx_provider_settlements_identity_backfill
 ON purser.provider_settlements(tenant_id ASC, id ASC)
 WHERE status='settled' AND settlement_currency='EUR' AND settled_eur_cents IS NULL;

CREATE TABLE IF NOT EXISTS purser.provider_webhook_retry_audit (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    webhook_id UUID NOT NULL,
    provider VARCHAR(50) NOT NULL,
    provider_payment_id TEXT NOT NULL,
    previous_error_code VARCHAR(64) NOT NULL,
    expected_state TEXT NOT NULL,
    actor_id UUID NOT NULL,
    reason TEXT NOT NULL CHECK (length(btrim(reason)) BETWEEN 1 AND 1024),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, webhook_id, expected_state)
);
CREATE INDEX IF NOT EXISTS idx_provider_webhook_retry_audit_tenant
    ON purser.provider_webhook_retry_audit(tenant_id, created_at, id);

CREATE OR REPLACE FUNCTION purser.reject_provider_webhook_retry_audit_mutation()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND purser.erasing_tenant(OLD.tenant_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'provider webhook retry audit is append-only' USING ERRCODE = '23514';
END;
$$;
DROP TRIGGER IF EXISTS provider_webhook_retry_audit_append_only ON purser.provider_webhook_retry_audit;
CREATE TRIGGER provider_webhook_retry_audit_append_only
    BEFORE UPDATE OR DELETE ON purser.provider_webhook_retry_audit
    FOR EACH ROW EXECUTE FUNCTION purser.reject_provider_webhook_retry_audit_mutation();

-- The named transcode ladders a tier allows (each with its video renditions)
-- and the one its tenants get unless they pick another. purser bootstrap
-- reconciles both from the embedded tier catalog. A ladder's renditions are
-- part of every stream's process config, so a change to either refreshes the
-- media authority of the tier's tenants like a change to processes_*.
ALTER TABLE purser.billing_tiers
    ADD COLUMN IF NOT EXISTS transcode_ladders JSONB NOT NULL DEFAULT '[]',
    ADD COLUMN IF NOT EXISTS default_transcode_ladder VARCHAR(64) NOT NULL DEFAULT '';

CREATE OR REPLACE TRIGGER trg_billing_tier_media_authority
AFTER INSERT OR DELETE OR UPDATE OF tier_name, tier_level, is_active, features,
    processes_live, processes_dvr, processes_clip, processes_dvr_finalize, processes_vod,
    transcode_ladders, default_transcode_ladder
ON purser.billing_tiers
FOR EACH ROW EXECUTE FUNCTION purser.media_authority_billing_tier_changed();

ALTER TABLE purser.prepaid_balances
 ADD COLUMN IF NOT EXISTS grace_started_at TIMESTAMPTZ,
 ADD COLUMN IF NOT EXISTS grace_ends_at TIMESTAMPTZ,
 ADD COLUMN IF NOT EXISTS grace_credit_cents BIGINT NOT NULL DEFAULT 0,
 ADD COLUMN IF NOT EXISTS grace_recovered_at TIMESTAMPTZ,
 ADD COLUMN IF NOT EXISTS grace_duration_seconds INTEGER NOT NULL DEFAULT 259200,
 ADD COLUMN IF NOT EXISTS grace_limit_cents BIGINT NOT NULL DEFAULT 1000,
 ADD COLUMN IF NOT EXISTS grace_rearm_seconds INTEGER NOT NULL DEFAULT 2592000,
 ADD COLUMN IF NOT EXISTS free_recovery_started_at TIMESTAMPTZ,
 ADD COLUMN IF NOT EXISTS free_recovery_until TIMESTAMPTZ;
ALTER TABLE purser.prepaid_balances DROP CONSTRAINT IF EXISTS prepaid_grace_policy_valid;
ALTER TABLE purser.prepaid_balances ADD CONSTRAINT prepaid_grace_policy_valid CHECK (
 grace_duration_seconds >= 0 AND grace_duration_seconds <= 604800
 AND grace_limit_cents >= 0 AND grace_limit_cents <= 1000
 AND grace_rearm_seconds >= 2592000 AND grace_rearm_seconds <= 31536000 AND grace_credit_cents >= 0
 AND ((grace_started_at IS NULL AND grace_ends_at IS NULL) OR
      (grace_started_at IS NOT NULL AND grace_ends_at >= grace_started_at)));

CREATE OR REPLACE FUNCTION purser.prepaid_grace_policy_value(p_tenant UUID,p_key TEXT,p_default BIGINT,p_min BIGINT,p_max BIGINT)
RETURNS BIGINT LANGUAGE sql STABLE AS $$
 SELECT COALESCE((SELECT CASE WHEN jsonb_typeof(o.value)='number' AND o.value::text ~ '^[0-9]{1,10}$'
       THEN CASE WHEN o.value::text::bigint BETWEEN p_min AND p_max THEN o.value::text::bigint ELSE 0 END ELSE 0 END
   FROM purser.subscription_entitlement_overrides o JOIN purser.tenant_subscriptions s ON s.id=o.subscription_id
   WHERE s.tenant_id=p_tenant AND o.key=p_key LIMIT 1),p_default);
$$;


ALTER TABLE purser.prepaid_balances
 ADD COLUMN IF NOT EXISTS low_notice_at TIMESTAMPTZ,
 ADD COLUMN IF NOT EXISTS grace_notice_at TIMESTAMPTZ,
 ADD COLUMN IF NOT EXISTS grace_reminder_at TIMESTAMPTZ,
 ADD COLUMN IF NOT EXISTS recovery_notice_at TIMESTAMPTZ,
 ADD COLUMN IF NOT EXISTS recovery_reminder_at TIMESTAMPTZ,
 ADD COLUMN IF NOT EXISTS payment_notice_attempt_at TIMESTAMPTZ,
 ADD COLUMN IF NOT EXISTS payment_notice_error TEXT;
CREATE INDEX IF NOT EXISTS idx_prepaid_payment_notice_attempt ON purser.prepaid_balances(payment_notice_attempt_at ASC NULLS FIRST,tenant_id);
CREATE OR REPLACE VIEW purser.prepaid_payment_notice_candidates AS
SELECT b.tenant_id,b.currency,b.balance_cents,b.grace_ends_at,b.grace_credit_cents,b.free_recovery_until,
       b.payment_notice_attempt_at,COALESCE(s.billing_email,'')::text AS recipient,COALESCE(s.billing_name,'')::text AS tenant_name,
 CASE
 WHEN t.tier_name='free' AND b.free_recovery_until IS NOT NULL AND b.recovery_notice_at IS NULL THEN 'recovery'
 WHEN t.tier_name='free' AND b.free_recovery_until <= NOW()+INTERVAL '7 days' AND b.recovery_reminder_at IS NULL THEN 'recovery_reminder'
 WHEN s.billing_model='prepaid' AND b.balance_cents<=0 AND b.balance_cents > -b.grace_credit_cents AND b.grace_ends_at>NOW() AND b.grace_notice_at IS NULL THEN 'grace'
 WHEN s.billing_model='prepaid' AND b.balance_cents<=0 AND b.balance_cents > -b.grace_credit_cents AND b.grace_ends_at BETWEEN NOW() AND NOW()+INTERVAL '24 hours' AND b.grace_reminder_at IS NULL THEN 'grace_reminder'
 WHEN s.billing_model='prepaid' AND b.balance_cents>0 AND b.balance_cents<=COALESCE(b.low_balance_threshold_cents,500) AND b.low_notice_at IS NULL THEN 'low'
 ELSE '' END::text AS kind
FROM purser.prepaid_balances b JOIN purser.tenant_subscriptions s ON s.tenant_id=b.tenant_id
JOIN purser.billing_tiers t ON t.id=s.tier_id
WHERE b.currency='EUR' AND s.status='active';


ALTER TABLE purser.prepaid_balances ADD COLUMN IF NOT EXISTS free_recovery_media_cutoff_at TIMESTAMPTZ;
-- Durable expiry decisions serialize with funding; an already-expired asset is not revived by a later deposit.
CREATE TABLE IF NOT EXISTS purser.media_recovery_expiries (
 tenant_id UUID NOT NULL,
 cutoff_at TIMESTAMPTZ NOT NULL,
 recovery_until TIMESTAMPTZ NOT NULL,
 committed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 PRIMARY KEY(tenant_id,cutoff_at)
);
CREATE OR REPLACE FUNCTION purser.reject_media_recovery_expiry_mutation()
RETURNS TRIGGER LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'media recovery expiry receipts are append-only' USING ERRCODE='23514'; END; $$;
CREATE OR REPLACE TRIGGER media_recovery_expiries_append_only BEFORE UPDATE OR DELETE ON purser.media_recovery_expiries
 FOR EACH ROW EXECUTE FUNCTION purser.reject_media_recovery_expiry_mutation();

-- Snapshot one exhaustion episode under the same wallet lock as its debit.
-- Funding and reconnects cannot renew it; sustained solvency rearms grace.
CREATE OR REPLACE FUNCTION purser.track_prepaid_payment_grace()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE paid_credit BIGINT;
BEGIN
 IF NEW.currency <> 'EUR' THEN RETURN NEW; END IF;
 NEW.grace_duration_seconds := purser.prepaid_grace_policy_value(NEW.tenant_id,'billing_prepaid_grace_seconds',259200,0,604800);
 NEW.grace_limit_cents := purser.prepaid_grace_policy_value(NEW.tenant_id,'billing_prepaid_grace_credit_cents',1000,0,1000);
 NEW.grace_rearm_seconds := purser.prepaid_grace_policy_value(NEW.tenant_id,'billing_prepaid_grace_rearm_seconds',2592000,2592000,31536000);
 IF NEW.balance_cents > COALESCE(NEW.low_balance_threshold_cents,500) THEN NEW.low_notice_at:=NULL; END IF;
 IF NEW.balance_cents > 0 THEN
  IF OLD.balance_cents <= 0 THEN NEW.grace_recovered_at := NOW(); END IF;
  RETURN NEW;
 END IF;
 IF NOT EXISTS (SELECT 1 FROM purser.tenant_subscriptions s JOIN purser.billing_tiers t ON t.id=s.tier_id
                WHERE s.tenant_id=NEW.tenant_id AND s.billing_model='prepaid' AND s.status='active'
                  AND t.is_default_prepaid AND t.is_active AND t.base_price=0) THEN RETURN NEW; END IF;
 IF NEW.grace_started_at IS NULL OR
    (OLD.grace_recovered_at IS NOT NULL AND OLD.grace_recovered_at <= NOW()-NEW.grace_rearm_seconds*INTERVAL '1 second') THEN
  SELECT COALESCE(MAX(amount_cents),0) INTO paid_credit FROM purser.balance_transactions
   WHERE tenant_id=NEW.tenant_id AND transaction_type='topup' AND amount_cents>0;
  IF paid_credit>0 AND NEW.grace_duration_seconds>0 AND NEW.grace_limit_cents>0 THEN
   NEW.grace_notice_at := NULL; NEW.grace_reminder_at := NULL;
   NEW.recovery_notice_at := NULL; NEW.recovery_reminder_at := NULL;
   NEW.payment_notice_attempt_at := NULL; NEW.payment_notice_error := NULL;
   NEW.grace_started_at := NOW();
   NEW.grace_ends_at := NOW()+NEW.grace_duration_seconds*INTERVAL '1 second';
   NEW.grace_credit_cents := LEAST(NEW.grace_limit_cents,paid_credit);
   NEW.free_recovery_media_cutoff_at := NULL;
   NEW.free_recovery_started_at := NULL;
   NEW.free_recovery_until := NULL;
  END IF;
 END IF;
 NEW.grace_recovered_at := NULL;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_prepaid_payment_grace BEFORE UPDATE OF balance_cents ON purser.prepaid_balances
 FOR EACH ROW EXECUTE FUNCTION purser.track_prepaid_payment_grace();

CREATE OR REPLACE FUNCTION purser.refresh_prepaid_grace_authority()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.grace_ends_at IS DISTINCT FROM OLD.grace_ends_at OR
    (OLD.balance_cents > -OLD.grace_credit_cents) IS DISTINCT FROM (NEW.balance_cents > -NEW.grace_credit_cents) THEN
  PERFORM purser.enqueue_media_authority_refresh(NEW.tenant_id,'prepaid_payment_grace_changed');
 END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_prepaid_grace_authority AFTER UPDATE OF balance_cents ON purser.prepaid_balances
 FOR EACH ROW EXECUTE FUNCTION purser.refresh_prepaid_grace_authority();


CREATE OR REPLACE FUNCTION purser.begin_free_media_recovery_on_tier_change()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.tier_id IS DISTINCT FROM NEW.tier_id AND EXISTS(SELECT 1 FROM purser.billing_tiers WHERE id=NEW.tier_id AND tier_name='free') THEN
  UPDATE purser.prepaid_balances
  SET free_recovery_media_cutoff_at=NOW(),
      free_recovery_started_at=COALESCE(free_recovery_started_at,NOW()),
      free_recovery_until=COALESCE(free_recovery_until,NOW()+INTERVAL '30 days')
  WHERE tenant_id=NEW.tenant_id AND currency='EUR';
 END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_free_media_recovery_tier_change AFTER UPDATE OF tier_id ON purser.tenant_subscriptions
 FOR EACH ROW EXECUTE FUNCTION purser.begin_free_media_recovery_on_tier_change();

CREATE INDEX IF NOT EXISTS idx_prepaid_grace_settled_topup ON purser.balance_transactions(tenant_id,amount_cents DESC) WHERE transaction_type='topup' AND amount_cents>0;

CREATE TABLE IF NOT EXISTS purser.operator_invoice_refunds (
 id UUID PRIMARY KEY,
 tenant_id UUID NOT NULL,
 invoice_id UUID NOT NULL REFERENCES purser.billing_invoices(id),
 payment_id UUID NOT NULL REFERENCES purser.billing_payments(id),
 provider TEXT NOT NULL CHECK(provider IN ('stripe','mollie')),
 provider_payment_id TEXT NOT NULL,
 amount_minor BIGINT NOT NULL CHECK(amount_minor>0),
 currency CHAR(3) NOT NULL CHECK(currency IN ('EUR','USD','GBP')),
 reason TEXT NOT NULL CHECK(length(btrim(reason))>0),
 actor_id TEXT NOT NULL,
 source_snapshot JSONB NOT NULL,
 review_fingerprint TEXT NOT NULL,
 status TEXT NOT NULL DEFAULT 'queued' CHECK(status IN ('queued','submitted','succeeded','needs_review')),
 provider_refund_id TEXT,
 last_error TEXT,
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 UNIQUE(tenant_id,invoice_id),
 UNIQUE(provider,provider_payment_id)
);
CREATE INDEX IF NOT EXISTS idx_operator_invoice_refunds_tenant ON purser.operator_invoice_refunds(tenant_id,created_at DESC);

CREATE OR REPLACE FUNCTION purser.fence_operator_invoice_refund_collection()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE refund_state TEXT;
BEGIN
 SELECT status INTO refund_state FROM purser.operator_invoice_refunds WHERE tenant_id=NEW.tenant_id AND invoice_id=NEW.id;
 IF refund_state='succeeded' THEN NEW.status:='refunded';
 ELSIF refund_state IS NOT NULL THEN NEW.status:='manual_review';
 END IF;
 RETURN NEW;
END;
$$;
-- A refund is only recorded against a paid invoice (HoldOperatorRefundInvoice), so only rows leaving
-- paid, manual_review or refunded can carry one; bulk collection updates of other rows skip the lookup.
CREATE OR REPLACE TRIGGER operator_invoice_refund_collection_fence BEFORE UPDATE ON purser.billing_invoices FOR EACH ROW WHEN (OLD.status IN ('paid','manual_review','refunded')) EXECUTE FUNCTION purser.fence_operator_invoice_refund_collection();

CREATE OR REPLACE FUNCTION purser.fence_operator_invoice_refund_credit()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.source_document_type='invoice' AND NEW.reversal_reference_type<>'operator_cash_refund'
 AND EXISTS(SELECT 1 FROM purser.operator_invoice_refunds WHERE tenant_id=NEW.tenant_id AND invoice_id=NEW.source_document_id) THEN
 RAISE EXCEPTION 'invoice has an approved full cash refund; reconcile its refund before issuing another credit';
 END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER operator_invoice_refund_credit_fence BEFORE INSERT ON purser.credit_notes FOR EACH ROW EXECUTE FUNCTION purser.fence_operator_invoice_refund_credit();

CREATE TABLE IF NOT EXISTS purser.automatic_topup_settings (
 tenant_id UUID PRIMARY KEY,
 enabled BOOLEAN NOT NULL DEFAULT FALSE,
 threshold_eur_cents BIGINT NOT NULL CHECK(threshold_eur_cents BETWEEN 0 AND 100000),
 net_amount_minor BIGINT NOT NULL CHECK(net_amount_minor BETWEEN 500 AND 10000000),
 currency CHAR(3) NOT NULL CHECK(currency IN ('EUR','USD','GBP')),
 monthly_gross_limit_minor BIGINT NOT NULL CHECK(monthly_gross_limit_minor BETWEEN 500 AND 10000000),
 consent_version TEXT NOT NULL,
 consent_actor TEXT NOT NULL,
 consent_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 revision UUID NOT NULL,
 stripe_customer_id TEXT NOT NULL,
 stripe_payment_method_id TEXT NOT NULL,
 profile_snapshot JSONB NOT NULL,
 paused_reason TEXT,
 last_attempt_at TIMESTAMPTZ,
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_automatic_topups_enabled ON purser.automatic_topup_settings(last_attempt_at ASC NULLS FIRST,tenant_id) WHERE enabled AND paused_reason IS NULL;
CREATE TABLE IF NOT EXISTS purser.automatic_topup_attempts (
 id UUID PRIMARY KEY,
 tenant_id UUID NOT NULL,
 settings_revision UUID NOT NULL,
 topup_id UUID NOT NULL REFERENCES purser.pending_topups(id),
 gross_amount_minor BIGINT NOT NULL CHECK(gross_amount_minor>0),
 currency CHAR(3) NOT NULL,
 budget_month DATE NOT NULL,
 customer_id TEXT NOT NULL,
 payment_method_id TEXT NOT NULL,
 profile_snapshot JSONB NOT NULL,
 consent_snapshot JSONB NOT NULL,
 status TEXT NOT NULL DEFAULT 'reserved' CHECK(status IN ('reserved','submitted','settled','failed','cancelled','needs_review')),
 provider_payment_id TEXT,
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 UNIQUE(tenant_id,topup_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_automatic_topup_inflight ON purser.automatic_topup_attempts(tenant_id) WHERE status IN ('reserved','submitted','needs_review');
CREATE INDEX IF NOT EXISTS idx_automatic_topup_month ON purser.automatic_topup_attempts(tenant_id,budget_month,status);

-- Each staff resolution of an automatic top-up held for review is its own
-- append-only record: who resolved it, why, and what Stripe's answer made of it.
CREATE TABLE IF NOT EXISTS purser.automatic_topup_resolutions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    attempt_id UUID NOT NULL REFERENCES purser.automatic_topup_attempts(id),
    actor_id UUID,
    reason TEXT NOT NULL CHECK (length(btrim(reason)) BETWEEN 1 AND 1024),
    outcome TEXT NOT NULL CHECK (outcome IN ('settled', 'failed', 'held')),
    provider_payment_id TEXT,
    detail TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_automatic_topup_resolutions_attempt
    ON purser.automatic_topup_resolutions(tenant_id, attempt_id, created_at);

CREATE OR REPLACE FUNCTION purser.reject_automatic_topup_resolution_mutation()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND purser.erasing_tenant(OLD.tenant_id) THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'UPDATE' AND purser.erasing_tenant(OLD.tenant_id)
        AND to_jsonb(NEW) - ARRAY['reason', 'detail'] = to_jsonb(OLD) - ARRAY['reason', 'detail'] THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'automatic top-up resolutions are append-only' USING ERRCODE = '23514';
END;
$$;
DROP TRIGGER IF EXISTS automatic_topup_resolutions_append_only ON purser.automatic_topup_resolutions;
CREATE TRIGGER automatic_topup_resolutions_append_only
    BEFORE UPDATE OR DELETE ON purser.automatic_topup_resolutions
    FOR EACH ROW EXECUTE FUNCTION purser.reject_automatic_topup_resolution_mutation();

CREATE OR REPLACE FUNCTION purser.retain_operator_invoice_refund_facts()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND purser.erasing_tenant(OLD.tenant_id)
     AND to_jsonb(NEW) - ARRAY['reason', 'source_snapshot', 'last_error'] = to_jsonb(OLD) - ARRAY['reason', 'source_snapshot', 'last_error'] THEN
     RETURN NEW;
 END IF;
 IF ROW(NEW.id,NEW.tenant_id,NEW.invoice_id,NEW.payment_id,NEW.provider,NEW.provider_payment_id,NEW.amount_minor,NEW.currency,NEW.reason,NEW.actor_id,NEW.source_snapshot,NEW.review_fingerprint)
 IS DISTINCT FROM ROW(OLD.id,OLD.tenant_id,OLD.invoice_id,OLD.payment_id,OLD.provider,OLD.provider_payment_id,OLD.amount_minor,OLD.currency,OLD.reason,OLD.actor_id,OLD.source_snapshot,OLD.review_fingerprint)
 THEN RAISE EXCEPTION 'approved refund facts are immutable'; END IF;
 IF OLD.status='succeeded' AND NEW.status<>'succeeded' THEN RAISE EXCEPTION 'settled refund cannot reopen'; END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER operator_invoice_refund_facts_guard BEFORE UPDATE ON purser.operator_invoice_refunds FOR EACH ROW EXECUTE FUNCTION purser.retain_operator_invoice_refund_facts();

CREATE OR REPLACE FUNCTION purser.retain_automatic_topup_attempt_facts()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND purser.erasing_tenant(OLD.tenant_id)
     AND to_jsonb(NEW) - ARRAY['profile_snapshot', 'consent_snapshot'] = to_jsonb(OLD) - ARRAY['profile_snapshot', 'consent_snapshot'] THEN
     RETURN NEW;
 END IF;
 IF ROW(NEW.id,NEW.tenant_id,NEW.settings_revision,NEW.topup_id,NEW.gross_amount_minor,NEW.currency,NEW.budget_month,NEW.customer_id,NEW.payment_method_id,NEW.profile_snapshot,NEW.consent_snapshot)
 IS DISTINCT FROM ROW(OLD.id,OLD.tenant_id,OLD.settings_revision,OLD.topup_id,OLD.gross_amount_minor,OLD.currency,OLD.budget_month,OLD.customer_id,OLD.payment_method_id,OLD.profile_snapshot,OLD.consent_snapshot)
 THEN RAISE EXCEPTION 'automatic payment consent and reserved money are immutable'; END IF;
 IF OLD.provider_payment_id IS NOT NULL AND NEW.provider_payment_id IS DISTINCT FROM OLD.provider_payment_id THEN RAISE EXCEPTION 'automatic payment identity cannot change'; END IF;
 IF OLD.status='settled' AND NEW.status<>'settled' THEN RAISE EXCEPTION 'settled automatic funding cannot reopen'; END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER automatic_topup_attempt_facts_guard BEFORE UPDATE ON purser.automatic_topup_attempts FOR EACH ROW EXECUTE FUNCTION purser.retain_automatic_topup_attempt_facts();

-- Automatic top-up writer fence. Purser code that re-checks consent before every charge marks its transaction with
-- purser.automatic_topup_writer; a transaction without the marker cannot start an attempt, move a reserved attempt
-- to submitted, or enable automatic top-ups. Disabling, pausing, cancelling and settling stay open to every writer,
-- so a capture is always recorded and a customer can always turn top-ups off.
CREATE OR REPLACE FUNCTION purser.fence_automatic_topup_attempt_writes()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF COALESCE(current_setting('purser.automatic_topup_writer', true), '') = 'fenced' THEN RETURN NEW; END IF;
 IF TG_OP = 'INSERT' OR (OLD.status = 'reserved' AND NEW.status = 'submitted') THEN
  RAISE EXCEPTION 'automatic top-up fence: this Purser cannot start or submit automatic top-ups';
 END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER automatic_topup_attempt_writer_fence BEFORE INSERT OR UPDATE ON purser.automatic_topup_attempts FOR EACH ROW EXECUTE FUNCTION purser.fence_automatic_topup_attempt_writes();

CREATE OR REPLACE FUNCTION purser.fence_automatic_topup_settings_writes()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF COALESCE(current_setting('purser.automatic_topup_writer', true), '') = 'fenced' THEN RETURN NEW; END IF;
 IF NEW.enabled AND (TG_OP = 'INSERT' OR NOT OLD.enabled OR NEW.revision IS DISTINCT FROM OLD.revision) THEN
  RAISE EXCEPTION 'automatic top-up fence: this Purser cannot enable automatic top-ups';
 END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER automatic_topup_settings_writer_fence BEFORE INSERT OR UPDATE ON purser.automatic_topup_settings FOR EACH ROW EXECUTE FUNCTION purser.fence_automatic_topup_settings_writes();

-- An invoice Purser collects off session records, in the transaction that saves it, that its charge was requested
-- and through which provider. The payment retry job charges a marked invoice that still has no payment, so a charge
-- that never started after the commit is not lost. Invoices saved before this column existed stay unmarked.
ALTER TABLE purser.billing_invoices
    ADD COLUMN IF NOT EXISTS collection_requested_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS collection_provider VARCHAR(20);
CREATE INDEX IF NOT EXISTS idx_billing_invoices_collection_sweep ON purser.billing_invoices(collection_requested_at ASC) WHERE collection_requested_at IS NOT NULL AND status IN ('pending','overdue') AND reopened_at IS NULL AND presentment_amount_cents > 0;

-- Counts plan choices committed through ChangeBillingTier, and the request ID of
-- the last one. A choice made against an older version is refused, so a late
-- re-send cannot undo a newer choice.
ALTER TABLE purser.tenant_subscriptions
    ADD COLUMN IF NOT EXISTS plan_choice_version BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS plan_choice_request_id TEXT;

-- The card a top-up was paid with, as the provider's charge reports it: brand,
-- last four digits and expiry. Empty for top-ups paid otherwise or settled
-- before the card was recorded.
ALTER TABLE purser.pending_topups
    ADD COLUMN IF NOT EXISTS card_brand TEXT,
    ADD COLUMN IF NOT EXISTS card_last4 TEXT,
    ADD COLUMN IF NOT EXISTS card_exp_month SMALLINT,
    ADD COLUMN IF NOT EXISTS card_exp_year SMALLINT;

-- When the claim of an invoice email or provider webhook runs out. A claim
-- sets it one lease ahead of claimed_at and each renewal moves both on, so
-- leased_until > claimed_at marks a claim whose worker renews it. A worker
-- that does not renew records only claimed_at, and the claim queries hold its
-- row for that worker's longer lease from claimed_at instead.
ALTER TABLE purser.invoice_email_outbox
    ADD COLUMN IF NOT EXISTS leased_until TIMESTAMPTZ;
ALTER TABLE purser.provider_webhook_inbox
    ADD COLUMN IF NOT EXISTS leased_until TIMESTAMPTZ;

-- Tenant trust level. A tenant without a row reads the trust level its evidence
-- gives it (purser.tenant_verification_evidence), and is otherwise unverified.
-- An unverified tenant may ingest and preview its own streams, and the media
-- plane refuses public playback, restreaming and pull sources for it. A tenant
-- becomes verified by a card saved through Stripe card verification, by a
-- settled payment, by a tier it committed to pay for or an operator granted
-- ('paid_tier'), or by an operator. operator_hold is set when an operator
-- unverifies a tenant and stops payments and cards from verifying it again
-- until an operator verifies it.
CREATE TABLE IF NOT EXISTS purser.tenant_verifications (
    tenant_id UUID PRIMARY KEY,
    status TEXT NOT NULL DEFAULT 'unverified' CHECK (status IN ('unverified', 'verified')),
    method TEXT CHECK (method IS NULL OR method IN ('card', 'payment', 'paid_tier', 'operator')),
    verified_at TIMESTAMPTZ,
    -- Stripe's card fingerprint of the card that verified the tenant. It stays
    -- recorded after suspension, closure or an operator unverify, so the same
    -- card cannot verify another free account.
    card_fingerprint TEXT,
    card_brand TEXT,
    card_last4 TEXT,
    stripe_setup_intent_id TEXT,
    operator_hold BOOLEAN NOT NULL DEFAULT FALSE,
    -- The last card verification attempt that did not verify the tenant.
    last_refusal TEXT CHECK (last_refusal IS NULL OR last_refusal IN ('duplicate_card', 'operator_hold', 'card_unavailable')),
    last_refusal_at TIMESTAMPTZ,
    -- When the one reminder to verify was sent to an unverified tenant that
    -- had ingested by its first day.
    reminder_sent_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_tenant_verifications_card_fingerprint
    ON purser.tenant_verifications(card_fingerprint) WHERE card_fingerprint IS NOT NULL;

-- Append-only audit of every verification change and refused attempt.
CREATE TABLE IF NOT EXISTS purser.tenant_verification_events (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN ('verified', 'unverified', 'refused')),
    method TEXT,
    actor_kind TEXT NOT NULL CHECK (actor_kind IN ('system', 'tenant', 'operator')),
    actor_id TEXT,
    reason TEXT,
    card_fingerprint TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_tenant_verification_events_tenant
    ON purser.tenant_verification_events(tenant_id, created_at DESC);

CREATE OR REPLACE FUNCTION purser.reject_tenant_verification_event_mutation()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND purser.erasing_tenant(OLD.tenant_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'tenant verification events are append-only' USING ERRCODE = '23514';
END;
$$;
CREATE OR REPLACE TRIGGER tenant_verification_events_append_only
    BEFORE UPDATE OR DELETE ON purser.tenant_verification_events
    FOR EACH ROW EXECUTE FUNCTION purser.reject_tenant_verification_event_mutation();

-- Verifies a tenant from payment evidence. A verified tenant and an operator
-- hold are left unchanged. p_queue_refresh queues the tenant_verification_changed media
-- authority refresh; a caller whose own change already queues a refresh that
-- invalidates the tenant cache and recompiles the tenant authority passes FALSE.
CREATE OR REPLACE FUNCTION purser.verify_tenant_from_evidence(
    p_tenant_id UUID, p_method TEXT, p_reason TEXT, p_queue_refresh BOOLEAN
)
RETURNS VOID LANGUAGE plpgsql AS $$
DECLARE
    changed INTEGER;
BEGIN
    IF p_tenant_id IS NULL THEN
        RETURN;
    END IF;
    INSERT INTO purser.tenant_verifications AS v (tenant_id, status, method, verified_at, updated_at)
    VALUES (p_tenant_id, 'verified', p_method, NOW(), NOW())
    ON CONFLICT (tenant_id) DO UPDATE
        SET status = 'verified', method = EXCLUDED.method, verified_at = NOW(), updated_at = NOW(),
            last_refusal = NULL, last_refusal_at = NULL
        WHERE v.status = 'unverified' AND NOT v.operator_hold;
    GET DIAGNOSTICS changed = ROW_COUNT;
    IF changed > 0 THEN
        INSERT INTO purser.tenant_verification_events (tenant_id, outcome, method, actor_kind, reason)
        VALUES (p_tenant_id, 'verified', p_method, 'system', p_reason);
        IF p_queue_refresh THEN
            PERFORM purser.enqueue_media_authority_refresh(p_tenant_id, 'tenant_verification_changed');
        END IF;
    END IF;
END;
$$;

-- Verifies a tenant from payment evidence in the transaction that records the
-- payment, so no payment path can miss it.
CREATE OR REPLACE FUNCTION purser.verify_tenant_from_payment(p_tenant_id UUID, p_method TEXT, p_reason TEXT)
RETURNS VOID LANGUAGE plpgsql AS $$
BEGIN
    PERFORM purser.verify_tenant_from_evidence(p_tenant_id, p_method, p_reason, TRUE);
END;
$$;

CREATE OR REPLACE FUNCTION purser.verify_tenant_from_balance_topup()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.transaction_type = 'topup' AND NEW.amount_cents > 0 THEN
        PERFORM purser.verify_tenant_from_payment(NEW.tenant_id, 'payment', 'balance top-up');
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_balance_topup_verifies_tenant
    AFTER INSERT ON purser.balance_transactions
    FOR EACH ROW EXECUTE FUNCTION purser.verify_tenant_from_balance_topup();

CREATE OR REPLACE FUNCTION purser.verify_tenant_from_invoice_payment()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status = 'confirmed' AND NEW.amount > 0
       AND (TG_OP = 'INSERT' OR OLD.status IS DISTINCT FROM 'confirmed') THEN
        PERFORM purser.verify_tenant_from_payment(NEW.tenant_id, 'payment', 'invoice payment');
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_invoice_payment_verifies_tenant
    AFTER INSERT OR UPDATE OF status ON purser.billing_payments
    FOR EACH ROW EXECUTE FUNCTION purser.verify_tenant_from_invoice_payment();

CREATE OR REPLACE FUNCTION purser.verify_tenant_from_provider_invoice()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.document_kind = 'provider_invoice' AND NEW.status = 'paid' AND NEW.gross_minor > 0
       AND (TG_OP = 'INSERT' OR OLD.status IS DISTINCT FROM 'paid') THEN
        PERFORM purser.verify_tenant_from_payment(NEW.tenant_id, 'payment', 'provider invoice payment');
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_provider_invoice_verifies_tenant
    AFTER INSERT OR UPDATE OF status ON purser.provider_billing_documents
    FOR EACH ROW EXECUTE FUNCTION purser.verify_tenant_from_provider_invoice();

-- A subscription inserted, or moved to another tier, status or payment method,
-- also fires trg_tenant_subscription_media_authority, whose
-- subscription_authority_changed refresh invalidates the tenant cache and
-- recompiles the tenant authority, so the verification it causes queues no
-- second refresh. Any other UPDATE that reaches this trigger can queue none
-- there, so the verification queues its own.
CREATE OR REPLACE FUNCTION purser.verify_tenant_from_paid_tier()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status <> 'cancelled' AND purser.tenant_verification_evidence(NEW.tenant_id) = 'paid_tier' THEN
        PERFORM purser.verify_tenant_from_evidence(NEW.tenant_id, 'paid_tier', 'paid tier',
            TG_OP = 'UPDATE' AND OLD.tier_id IS NOT DISTINCT FROM NEW.tier_id
                AND OLD.status IS NOT DISTINCT FROM NEW.status
                AND OLD.payment_method IS NOT DISTINCT FROM NEW.payment_method);
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_paid_tier_verifies_tenant
    AFTER INSERT OR UPDATE OF tier_id, status, payment_method, trial_ends_at ON purser.tenant_subscriptions
    FOR EACH ROW EXECUTE FUNCTION purser.verify_tenant_from_paid_tier();

-- trg_operator_grant_authority queues the authority refresh of every grant
-- change, so the verification it causes queues no second one.
CREATE OR REPLACE FUNCTION purser.verify_tenant_from_operator_grant()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE
    granted_tenant UUID;
BEGIN
    SELECT ts.tenant_id INTO granted_tenant FROM purser.tenant_subscriptions ts
    WHERE ts.id = NEW.subscription_id AND ts.status <> 'cancelled';
    IF granted_tenant IS NOT NULL AND purser.tenant_verification_evidence(granted_tenant) = 'paid_tier' THEN
        PERFORM purser.verify_tenant_from_evidence(granted_tenant, 'paid_tier', 'operator grant', FALSE);
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_operator_grant_verifies_tenant
    AFTER INSERT ON purser.subscription_operator_grants
    FOR EACH ROW EXECUTE FUNCTION purser.verify_tenant_from_operator_grant();

-- The evidence that verifies a tenant: somebody paid, or an operator arranged
-- the account. '' means there is none. A subscription on a zero-priced tier is
-- not evidence, whatever the tier is called, because a tenant can hold one
-- without paying.
--
-- 'paid_tier', for a subscription that is not cancelled:
--   * on a tier with a base price or an enterprise contract, which only a
--     provider activation, an upgrade with a payment method on file or an
--     operator assigns. A trial counts once a payment method is bound;
--   * with an operator grant on a tier other than Free, in force or ended.
-- 'payment', for money that was settled and not fully returned:
--   * a balance top-up. Operator and promotional credit is no top-up;
--   * a confirmed invoice payment above zero;
--   * a paid Stripe invoice above zero, which is how a cluster subscription
--     billed by Stripe is paid. The cluster's own price is no evidence: its
--     owner sets it.
--
-- The classification data migration verifies existing tenants by this, and
-- every trust-level read answers it for a tenant without a verification row. A
-- row, once written, always wins, so evidence that is later returned leaves a
-- verified tenant verified until an operator decides otherwise.
CREATE OR REPLACE FUNCTION purser.tenant_verification_evidence(p_tenant_id UUID)
RETURNS TEXT LANGUAGE sql STABLE AS $$
    SELECT CASE
        WHEN EXISTS (
            SELECT 1 FROM purser.tenant_subscriptions ts
            JOIN purser.billing_tiers bt ON bt.id = ts.tier_id
            WHERE ts.tenant_id = p_tenant_id AND ts.status <> 'cancelled'
              AND (
                  ((bt.base_price > 0 OR bt.is_enterprise)
                      AND (ts.trial_ends_at IS NULL OR COALESCE(ts.payment_method, '') <> ''))
                  OR (bt.tier_name <> 'free' AND EXISTS (
                      SELECT 1 FROM purser.subscription_operator_grants og WHERE og.subscription_id = ts.id
                  ))
                  OR EXISTS (
                      SELECT 1 FROM purser.subscription_operator_grant_history gh
                      JOIN purser.billing_tiers granted ON granted.id = gh.tier_id
                      WHERE gh.tenant_id = p_tenant_id AND gh.subscription_id = ts.id AND granted.tier_name <> 'free'
                  )
              )
        ) THEN 'paid_tier'
        WHEN EXISTS (
            SELECT 1 FROM purser.balance_transactions tx
            WHERE tx.tenant_id = p_tenant_id AND tx.transaction_type = 'topup' AND tx.amount_cents > 0
              AND NOT EXISTS (
                  SELECT 1 FROM purser.balance_transactions reversal
                  WHERE reversal.reverses_transaction_id = tx.id AND reversal.tenant_id = p_tenant_id
                    AND reversal.transaction_type = 'reversal'
              )
              AND NOT (tx.reference_type = 'x402_payment' AND EXISTS (
                  SELECT 1 FROM purser.balance_transactions failed
                  WHERE failed.tenant_id = p_tenant_id AND failed.reference_type = 'x402_failed'
                    AND failed.reference_id = tx.reference_id
              ))
              AND NOT (tx.reference_type = 'topup' AND EXISTS (
                  SELECT 1 FROM purser.pending_topups returned
                  WHERE returned.tenant_id = p_tenant_id AND returned.id = tx.reference_id
                    AND returned.refunded_amount_cents >= returned.amount_cents
              ))
        ) OR EXISTS (
            SELECT 1 FROM purser.billing_payments bp
            WHERE bp.tenant_id = p_tenant_id AND bp.status = 'confirmed'
              AND bp.amount * 100 > COALESCE(bp.reversed_amount_cents, 0)
        ) OR EXISTS (
            SELECT 1 FROM purser.provider_billing_documents paid
            WHERE paid.tenant_id = p_tenant_id AND paid.document_kind = 'provider_invoice'
              AND paid.status = 'paid'
              AND paid.gross_minor > COALESCE((
                  SELECT SUM(note.gross_minor) FROM purser.provider_billing_documents note
                  WHERE note.tenant_id = p_tenant_id AND note.document_kind = 'provider_credit_note'
                    AND note.source_invoice_id = paid.provider_document_id
              ), 0)
        ) THEN 'payment'
        ELSE ''
    END
$$;
