CREATE TABLE IF NOT EXISTS periscope.authorization_denials (
    timestamp DateTime64(3),
    event_id UUID,
    tenant_id UUID,
    principal_type LowCardinality(String),
    principal_ref String,
    action LowCardinality(String),
    result LowCardinality(String),
    target_class LowCardinality(String),
    target_ref String,
    dropped_count UInt32,
    source_node LowCardinality(String),
    source_event_id String,
    source_region LowCardinality(String) DEFAULT '',
    recorded_at DateTime64(3) DEFAULT now64(3),
    ingest_id UUID,
    INDEX idx_ingest_id ingest_id TYPE bloom_filter(0.01) GRANULARITY 1
) ENGINE = ReplicatedMergeTree()
PARTITION BY toYYYYMM(timestamp)
ORDER BY (timestamp, event_id)
TTL toDateTime(timestamp) + INTERVAL 90 DAY;
