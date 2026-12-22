-- name: WatchTenant :one
-- An unexpired watch keeps its start, so activity since it was added stays
-- comparable. NOW() is fixed within the transaction, so created is true only
-- for a watch this statement started.
INSERT INTO commodore.tenant_watches AS watch (tenant_id, reason, added_by, expires_at)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(reason)::text, sqlc.arg(added_by)::text, sqlc.arg(expires_at)::timestamptz)
ON CONFLICT (tenant_id) DO UPDATE
SET reason = EXCLUDED.reason, expires_at = EXCLUDED.expires_at,
    added_by = CASE WHEN watch.expires_at > NOW() THEN watch.added_by ELSE EXCLUDED.added_by END,
    added_at = CASE WHEN watch.expires_at > NOW() THEN watch.added_at ELSE NOW() END
RETURNING tenant_id::text AS tenant_id, reason, added_by, added_at, expires_at, (added_at = NOW())::boolean AS created;

-- name: ListWatchedTenants :many
-- The qualified ORDER BY sorts by the UUID key; the bare name is the text
-- output column, which no index orders.
SELECT tenant_id::text AS tenant_id, reason, added_by, added_at, expires_at
FROM commodore.tenant_watches
WHERE tenant_id > sqlc.arg(after_tenant_id)::uuid
  AND (sqlc.arg(include_expired)::boolean OR expires_at > NOW())
ORDER BY tenant_watches.tenant_id
LIMIT sqlc.arg(row_limit)::integer;

-- name: UnwatchTenant :one
DELETE FROM commodore.tenant_watches
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
RETURNING tenant_id::text AS tenant_id, reason, added_by, added_at, expires_at;
