CREATE TABLE IF NOT EXISTS periscope.api_auth_failures (
    timestamp DateTime,
    last_seen DateTime,
    ip_prefix String,
    surface LowCardinality(String),
    reason LowCardinality(String),
    failure_count UInt32,
    source_node LowCardinality(String),
    source_event_id String,
    source_region LowCardinality(String) DEFAULT '',
    ingest_id UUID,
    INDEX idx_ingest_id ingest_id TYPE bloom_filter(0.01) GRANULARITY 1
) ENGINE = ReplicatedMergeTree()
PARTITION BY toYYYYMM(timestamp)
ORDER BY (timestamp, ip_prefix, surface, reason)
TTL timestamp + INTERVAL 90 DAY;
