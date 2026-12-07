-- name: UpsertControlReplicaHeartbeat :exec
INSERT INTO foghorn.control_replicas (
    replica_id, release_version, placement_schema_version, placement_enforced,
    authority_feature_level, started_at, last_seen_at, update_feature_level
) VALUES (
    sqlc.arg(replica_id), sqlc.arg(release_version), sqlc.arg(placement_schema_version), sqlc.arg(placement_enforced),
    sqlc.arg(authority_feature_level), NOW(), NOW(), sqlc.arg(update_feature_level)
)
ON CONFLICT (replica_id) DO UPDATE SET
    release_version = EXCLUDED.release_version,
    placement_schema_version = EXCLUDED.placement_schema_version,
    placement_enforced = EXCLUDED.placement_enforced,
    authority_feature_level = EXCLUDED.authority_feature_level,
    update_feature_level = EXCLUDED.update_feature_level,
    last_seen_at = NOW();

-- The live replicas below an edge update feature level. New edge updates start
-- only when there is none.
-- name: CountLiveReplicasBelowUpdateFeatureLevel :one
SELECT COUNT(*)::bigint AS below
FROM foghorn.control_replicas
WHERE last_seen_at > NOW() - (sqlc.arg(liveness_seconds)::integer * INTERVAL '1 second')
  AND update_feature_level < sqlc.arg(level)::integer;

-- name: ReadControlCellPlacementCapability :one
SELECT COUNT(*)::bigint AS live_replicas,
       COALESCE(MIN(placement_schema_version), 0)::integer AS min_schema_version,
       COALESCE(BOOL_AND(placement_enforced), FALSE)::boolean AS all_enforced,
       COALESCE(MIN(authority_feature_level), 0)::integer AS min_authority_feature_level
FROM foghorn.control_replicas
WHERE last_seen_at > NOW() - (sqlc.arg(liveness_seconds)::integer * INTERVAL '1 second');

-- name: DeleteStaleControlReplicas :execrows
DELETE FROM foghorn.control_replicas
WHERE last_seen_at < NOW() - (sqlc.arg(retention_seconds)::integer * INTERVAL '1 second');
