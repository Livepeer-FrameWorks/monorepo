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
