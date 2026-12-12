-- name: ListOperatorX402Payments :many
SELECT network, status, COUNT(*)::bigint AS payment_count, COALESCE(SUM(amount_cents), 0)::bigint AS amount_cents
FROM purser.x402_nonces WHERE settled_at >= sqlc.arg(since_at)::timestamptz
GROUP BY network, status ORDER BY network, status;

-- name: ListOperatorPendingNativeDeposits :many
SELECT network, status, COUNT(*)::bigint AS deposit_count
FROM purser.crypto_deposit_events WHERE asset = 'ETH' AND canonical AND status IN ('observed', 'confirmed', 'review_required')
GROUP BY network, status ORDER BY network, status;
