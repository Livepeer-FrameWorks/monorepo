-- Erasing an account writes federation events that also name another account
-- again without the erased one. The hourly totals already count them.
ALTER TABLE periscope.federation_hourly_v2_mv MODIFY QUERY
SELECT
    toStartOfHour(timestamp) AS hour,
    tenant_id,
    ifNull(stream_tenant_id, toUUIDOrZero('')) AS content_tenant_id,
    local_cluster,
    remote_cluster,
    event_type,
    count() AS event_count,
    sum(ifNull(latency_ms, 0)) AS sum_latency_ms,
    sum(ifNull(time_to_live_ms, 0)) AS sum_time_to_live_ms,
    countIf(event_type LIKE '%failed' OR (failure_reason != '' AND failure_reason IS NOT NULL)) AS failure_count
FROM periscope.federation_events
-- A row that lost an erased account's cluster was counted when it arrived.
WHERE NOT (tenant_id = toUUIDOrZero('') AND local_cluster = '')
GROUP BY hour, tenant_id, content_tenant_id, local_cluster, remote_cluster, event_type;
