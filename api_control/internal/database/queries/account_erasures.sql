-- name: GetAccountErasure :one
SELECT state, reference, verification_method, requested_by, requested_at, started_at, completed_at
FROM commodore.account_erasures
WHERE tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ListAccountErasureServices :many
SELECT service, cell_id, state, rows_deleted, rows_anonymised, rows_kept, kept_until, failures,
    COALESCE(last_error, '')::text AS last_error, completed_at
FROM commodore.account_erasure_services
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
ORDER BY service, cell_id;
