-- The activation sweep pages across tenants. Explicit ASC avoids hashing the
-- first key on distributed Yugabyte tables.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_media_placement_changes_activation
    ON commodore.media_placement_changes(tenant_id ASC, created_at ASC)
    WHERE rollout_status IN ('pending', 'blocked');
