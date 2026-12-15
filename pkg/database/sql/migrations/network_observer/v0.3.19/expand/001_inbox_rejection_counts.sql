-- Durable count of inbox observations each observer had rejected, by rejection
-- code. Inbox processing increments it when it records a rejection, so the
-- metrics scrape reads one row per observer and code instead of counting the
-- retained inbox rows.
CREATE TABLE IF NOT EXISTS network_observer.inbox_rejections (
 tenant_id UUID NOT NULL,
 observer_id TEXT NOT NULL,
 error_code TEXT NOT NULL,
 records BIGINT NOT NULL DEFAULT 0 CHECK (records >= 0),
 PRIMARY KEY (tenant_id,observer_id,error_code)
);
