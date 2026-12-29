-- The deposit addresses whose native balance is due for a check: never-checked
-- addresses first, then the longest unchecked. skip_addresses are the ones whose
-- check failed a short while ago.
-- name: ListCryptoNativeBalanceTargets :many
SELECT wallet_id::text AS wallet_id, address, block_number,
       COALESCE(balance_base_units::text, '')::text AS balance_base_units,
       nonce, checked_at
FROM purser.crypto_native_balance_checks
WHERE network = sqlc.arg(network)
  AND address <> ALL(sqlc.arg(skip_addresses)::text[])
ORDER BY checked_at ASC NULLS FIRST
LIMIT sqlc.arg(row_limit);

-- Registers a newly issued deposit address for native balance checks.
-- name: EnsureCryptoNativeBalanceCheck :exec
INSERT INTO purser.crypto_native_balance_checks (network, address, wallet_id)
VALUES (sqlc.arg(network), LOWER(sqlc.arg(address)), sqlc.arg(wallet_id)::text::uuid)
ON CONFLICT (network, address) DO NOTHING;

-- Native value recorded as arriving at an address after one block up to and
-- including another: observed top-level transfers and earlier balance-check
-- review records.
-- name: SumCryptoNativeDepositsToAddress :one
SELECT COALESCE(SUM(amount_base_units), 0)::text AS amount
FROM purser.crypto_deposit_events
WHERE network = sqlc.arg(network)
  AND to_address = sqlc.arg(address)
  AND status IN ('observed', 'confirmed', 'allocated', 'review_required')
  AND canonical AND asset = 'ETH'
  AND block_number > sqlc.arg(after_block)::bigint
  AND block_number <= sqlc.arg(through_block)::bigint;

-- Native value an address sent in its own sweep transactions with nonces in
-- [from_nonce, to_nonce).
-- name: SumCryptoNativeSweepsFromAddress :one
SELECT COALESCE(SUM(amount_base_units), 0)::text AS amount
FROM purser.crypto_sweep_items
WHERE network = sqlc.arg(network)
  AND source_address = sqlc.arg(address)
  AND asset = 'ETH'
  AND status IN ('broadcast', 'confirmed')
  AND source_nonce >= sqlc.arg(from_nonce)::bigint
  AND source_nonce < sqlc.arg(to_nonce)::bigint;

-- name: InsertCryptoNativeBalanceReview :exec
INSERT INTO purser.crypto_deposit_events (
    network, asset, tx_hash, log_index, block_number, block_hash,
    to_address, amount_base_units, status, wallet_id, allocation_error,
    confirmations, confirmed_at
) VALUES (
    sqlc.arg(network), 'ETH', sqlc.arg(tx_hash), -2, sqlc.arg(block_number),
    sqlc.arg(block_hash), sqlc.arg(to_address), sqlc.arg(amount_base_units)::text::numeric,
    'review_required', sqlc.arg(wallet_id)::text::uuid, sqlc.arg(allocation_error), 1, NOW()
)
ON CONFLICT (network, tx_hash, log_index) DO NOTHING;

-- name: UpsertCryptoNativeBalanceCheck :exec
INSERT INTO purser.crypto_native_balance_checks (
    network, address, wallet_id, block_number, block_hash, balance_base_units, nonce, checked_at
) VALUES (
    sqlc.arg(network), sqlc.arg(address), sqlc.arg(wallet_id)::text::uuid, sqlc.arg(block_number),
    sqlc.arg(block_hash), sqlc.arg(balance_base_units)::text::numeric, sqlc.arg(nonce), NOW()
)
ON CONFLICT (network, address) DO UPDATE
SET block_number = EXCLUDED.block_number, block_hash = EXCLUDED.block_hash,
    balance_base_units = EXCLUDED.balance_base_units, nonce = EXCLUDED.nonce,
    checked_at = NOW();

-- A rewound scan cursor invalidates balance checks at or after the rewind
-- block; the next check reconciles those addresses from their full history.
-- name: ResetCryptoNativeBalanceChecksFromBlock :exec
UPDATE purser.crypto_native_balance_checks
SET block_number = NULL, block_hash = NULL, balance_base_units = NULL,
    nonce = NULL, checked_at = NULL
WHERE network = sqlc.arg(network) AND block_number >= sqlc.arg(block_number);
