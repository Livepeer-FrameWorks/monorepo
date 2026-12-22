-- How often each blocklist entry refused something. Services count in memory
-- and add their totals in batches. An entry without a row never refused.
CREATE TABLE IF NOT EXISTS commodore.platform_blocklist_hits (
    entry_id UUID PRIMARY KEY REFERENCES commodore.platform_blocklist(id) ON DELETE CASCADE,
    hit_count BIGINT NOT NULL CONSTRAINT ck_platform_blocklist_hits_count CHECK (hit_count > 0),
    last_hit_at TIMESTAMPTZ NOT NULL
);
