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
