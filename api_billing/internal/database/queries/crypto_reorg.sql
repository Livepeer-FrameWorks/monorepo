-- Credited deposits whose block is due for a check: never checked, or last
-- checked longer ago than the interval for their age. skip_ids are the ones
-- whose block could not be read a short while ago.
-- name: ListAllocatedDepositsForCanonicalityCheck :many
SELECT id::text AS id, block_number, block_hash,
       COALESCE(allocated_at > NOW() - make_interval(secs => sqlc.arg(recent_seconds)::float8), FALSE)::boolean AS recent
FROM purser.crypto_deposit_events
WHERE network = sqlc.arg(network) AND canonical AND status = 'allocated'
  AND (last_canonical_checked_at IS NULL OR last_canonical_checked_at < NOW() - make_interval(secs =>
        CASE WHEN allocated_at > NOW() - make_interval(secs => sqlc.arg(recent_seconds)::float8)
             THEN sqlc.arg(recent_interval_seconds)::float8
             ELSE sqlc.arg(interval_seconds)::float8
        END))
  AND id <> ALL(sqlc.arg(skip_ids)::text[]::uuid[])
ORDER BY last_canonical_checked_at ASC NULLS FIRST, block_number DESC
LIMIT sqlc.arg(row_limit);

-- name: TouchAllocatedDepositCanonicality :exec
UPDATE purser.crypto_deposit_events
SET last_canonical_checked_at = NOW()
WHERE id = sqlc.arg(event_id)::text::uuid
  AND canonical AND status = 'allocated'
  AND block_hash = sqlc.arg(block_hash);

-- name: LockAllocatedDepositReversal :one
SELECT event.status AS event_status, event.canonical, wallet.network,
       wallet.tenant_id::text AS tenant_id, wallet.purpose,
       COALESCE(wallet.invoice_id::text, '')::text AS invoice_id, wallet.credited_amount_cents,
       wallet.credited_amount_currency, wallet.id::text AS wallet_id, wallet.tx_hash
FROM purser.crypto_deposit_events event
JOIN purser.crypto_wallets wallet ON wallet.id = event.wallet_id
WHERE event.id = sqlc.arg(event_id)::text::uuid
FOR UPDATE OF event, wallet;

-- name: MarkAllocatedDepositReorged :execrows
UPDATE purser.crypto_deposit_events
SET canonical = FALSE, status = 'reorged', reorged_at = NOW(),
    last_canonical_checked_at = NOW(),
    allocation_error = 'allocated deposit block is no longer canonical'
WHERE id = sqlc.arg(event_id)::text::uuid AND canonical AND status = 'allocated';

-- name: MarkReorgedCryptoWalletForReview :exec
UPDATE purser.crypto_wallets
SET status = 'review_required', updated_at = NOW()
WHERE id = sqlc.arg(wallet_id)::text::uuid
  AND tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: LockCryptoTopupBalanceTransaction :one
SELECT id::text AS id, amount_cents
FROM purser.balance_transactions
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND reference_type = sqlc.arg(reference_type)
  AND reference_id = sqlc.arg(reference_id)::text::uuid
  AND transaction_type = 'topup'
FOR UPDATE;

-- name: CryptoReversalBalanceTransactionExists :one
SELECT EXISTS(
    SELECT 1 FROM purser.balance_transactions
    WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
      AND reference_type = sqlc.arg(reference_type)
      AND reference_id = sqlc.arg(reference_id)::text::uuid
);

-- name: InsertCryptoReversalBalanceTransaction :exec
INSERT INTO purser.balance_transactions (
    id, tenant_id, amount_cents, balance_after_cents, transaction_type,
    description, reference_id, reference_type, actor_kind, reason,
    evidence_ref, reverses_transaction_id, created_at
) VALUES (
    sqlc.arg(id)::text::uuid, sqlc.arg(tenant_id)::text::uuid,
    sqlc.arg(amount_cents), sqlc.arg(balance_after_cents), 'reversal',
    sqlc.arg(description), sqlc.arg(reference_id)::text::uuid,
    sqlc.arg(reference_type), 'job', sqlc.arg(reason),
    sqlc.arg(evidence_ref), sqlc.arg(reverses_transaction_id)::text::uuid, NOW()
);

-- name: InsertReorgedCryptoTopupCreditNote :exec
INSERT INTO purser.credit_notes (
    credit_note_number, tenant_id, source_document_type, source_document_id,
    reversal_reference_type, reversal_reference_id, amount_cents, currency,
    reason, evidence_json, customer_snapshot, supplier_snapshot
)
SELECT purser.next_billing_document_number('CN'),
       invoice.tenant_id, invoice.source_type, invoice.id,
       'crypto_reorg', sqlc.arg(event_id)::text, invoice.gross_amount_cents, invoice.currency,
       'confirmed direct crypto top-up reversed after canonicality failure',
       jsonb_build_object('transaction_hash', sqlc.arg(tx_hash)::text, 'event_id', sqlc.arg(event_id)::text),
       purser.billing_customer_snapshot(invoice.tenant_id),
       NULLIF(sqlc.arg(supplier_snapshot)::text, '')::jsonb
FROM (
    SELECT id, tenant_id, reference_type, reference_id, gross_amount_cents, currency,
           'simplified_invoice'::text AS source_type
    FROM purser.simplified_invoices
    WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid
      AND reference_type='crypto_payment' AND reference_id=sqlc.arg(tx_hash)::text
    UNION ALL
    SELECT id, tenant_id, reference_type, reference_id, gross_amount_cents, currency,
           'crypto_invoice'::text AS source_type
    FROM purser.crypto_invoices
    WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid
      AND reference_type='crypto_payment' AND reference_id=sqlc.arg(tx_hash)::text
    UNION ALL
    SELECT id,tenant_id,source_reference_type,source_reference_id,document_gross_minor,presentment_currency,'invoice'::text AS source_type
    FROM purser.billing_invoices WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid
      AND source_reference_type='crypto_payment' AND source_reference_id=sqlc.arg(tx_hash)::text AND tax_status='ready'
) invoice
ON CONFLICT (source_document_type, source_document_id, reversal_reference_type, reversal_reference_id)
DO NOTHING;

-- name: LockConfirmedCryptoInvoicePayment :one
SELECT id::text AS id, (amount * 100)::bigint AS amount_cents, currency,
       COALESCE(eur_amount_cents, (amount * 100)::bigint)::bigint AS eur_amount_cents
FROM purser.billing_payments
WHERE invoice_id = sqlc.arg(invoice_id)::text::uuid
  AND tx_id = sqlc.arg(tx_hash)
  AND method IN ('crypto_eth', 'crypto_usdc') AND status = 'confirmed'
FOR UPDATE;

-- name: InsertCryptoReorgPaymentReversal :one
-- A reorg reverses the whole payment, so the reversal carries the payment's FX
-- fields unchanged.
INSERT INTO purser.payment_reversals (
    tenant_id, payment_id, invoice_id, provider, reversal_type,
    provider_reversal_id, amount_cents, currency, status, reason,
    operator_review_required, actor_kind, evidence_ref,
    original_amount_cents, original_currency, eur_amount_cents,
    fx_units_per_eur, fx_source, fx_reference_date
)
SELECT sqlc.arg(tenant_id)::text::uuid, payment.id,
       sqlc.arg(invoice_id)::text::uuid, 'manual', 'manual',
       sqlc.arg(provider_reversal_id), sqlc.arg(amount_cents), sqlc.arg(currency),
       'succeeded', sqlc.arg(reason), TRUE, 'job', sqlc.arg(evidence_ref),
       payment.original_amount_cents, payment.original_currency, payment.eur_amount_cents,
       payment.fx_units_per_eur, payment.fx_source, payment.fx_reference_date
FROM purser.billing_payments payment
WHERE payment.id = sqlc.arg(payment_id)::text::uuid
ON CONFLICT (provider, provider_reversal_id) DO NOTHING
RETURNING id::text AS id;

-- name: InsertReorgedCryptoInvoiceCreditNote :exec
INSERT INTO purser.credit_notes (
    credit_note_number, tenant_id, source_document_type, source_document_id,
    reversal_reference_type, reversal_reference_id, amount_cents, currency,
    reason, evidence_json, customer_snapshot, supplier_snapshot
) SELECT
    purser.next_billing_document_number('CN'),
    sqlc.arg(tenant_id)::text::uuid, 'invoice', sqlc.arg(invoice_id)::text::uuid,
    'crypto_reorg', sqlc.arg(event_id), sqlc.arg(amount_cents), sqlc.arg(currency),
    'confirmed crypto invoice payment reversed after canonicality failure',
    jsonb_build_object('payment_id', sqlc.arg(payment_id)::text, 'transaction_hash', sqlc.arg(tx_hash)::text),
    purser.billing_customer_snapshot(sqlc.arg(tenant_id)::text::uuid),
    NULLIF(sqlc.arg(supplier_snapshot)::text, '')::jsonb
FROM purser.billing_invoices source_invoice
WHERE source_invoice.tenant_id=sqlc.arg(tenant_id)::text::uuid AND source_invoice.id=sqlc.arg(invoice_id)::text::uuid
  AND (source_invoice.tax_status NOT IN ('ready','no_supply') OR source_invoice.source_reference_type IN ('crypto_payment','x402_payment'))
ON CONFLICT (source_document_type, source_document_id, reversal_reference_type, reversal_reference_id)
DO NOTHING;

-- name: RevokeCryptoAdvanceFundingLot :exec
UPDATE purser.prepaid_funding_lots SET remaining_net_eur_cents=0, remaining_vat_eur_cents=0, revoked_net_eur_cents=net_credit_eur_cents, revoked_vat_eur_cents=COALESCE(vat_eur_cents,0)
WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid
 AND source_reference_type=sqlc.arg(source_reference_type)
 AND source_reference_id=sqlc.arg(source_reference_id);
