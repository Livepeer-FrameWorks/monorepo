-- name: ListCertificateOrderRetries :many
SELECT order_key, failures, next_attempt_at, (next_attempt_at > NOW())::boolean AS waiting
FROM navigator.certificate_order_retries
WHERE order_key = ANY(sqlc.arg(order_keys)::text[]);

-- name: SaveCertificateOrderRetry :exec
INSERT INTO navigator.certificate_order_retries (order_key, failures, next_attempt_at, updated_at)
VALUES (
    sqlc.arg(order_key), sqlc.arg(failures),
    NOW() + sqlc.arg(delay_seconds)::bigint * INTERVAL '1 second', NOW()
)
ON CONFLICT (order_key) DO UPDATE SET
    failures = EXCLUDED.failures,
    next_attempt_at = EXCLUDED.next_attempt_at,
    updated_at = NOW();

-- name: DeleteCertificateOrderRetry :exec
DELETE FROM navigator.certificate_order_retries
WHERE order_key = sqlc.arg(order_key);

-- name: DeleteStaleCertificateOrderRetries :execrows
DELETE FROM navigator.certificate_order_retries
WHERE next_attempt_at < NOW() - INTERVAL '7 days';
