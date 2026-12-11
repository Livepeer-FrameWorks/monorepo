-- name: LockInvoicePaymentCreation :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(invoice_id)::text, 0));

-- name: GetPayableInvoiceBalance :one
-- The balance is due in the currency the invoice was presented in, net of the
-- original amounts of confirmed payments in that currency.
SELECT invoice.tenant_id::text AS tenant_id,
       COALESCE(invoice.presentment_amount_cents, ROUND(invoice.amount * 100)::bigint)::bigint AS total_cents,
       COALESCE(invoice.presentment_currency, UPPER(invoice.currency))::text AS currency,
       COALESCE((
           SELECT SUM(COALESCE(payment.original_amount_cents, ROUND(payment.amount * 100)::bigint)
                      - COALESCE(payment.reversed_amount_cents, 0))
           FROM purser.billing_payments payment
           WHERE payment.invoice_id = invoice.id
             AND payment.status = 'confirmed'
             AND COALESCE(payment.original_currency, UPPER(payment.currency))
                 = COALESCE(invoice.presentment_currency, UPPER(invoice.currency))
       ), 0)::bigint AS net_paid_cents
FROM purser.billing_invoices invoice
WHERE invoice.id = sqlc.arg(invoice_id)::text::uuid
  AND invoice.tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND invoice.status IN ('pending', 'overdue')
FOR UPDATE;

-- name: GetActiveInvoicePayment :one
SELECT payment.id::text AS id, payment.method, payment.amount::text AS amount,
       payment.currency, payment.tx_id, payment.payment_url,
       COALESCE(payment.created_at, TIMESTAMPTZ 'epoch') AS created_at,
       COUNT(*) OVER ()::int AS active_count,
       payment.original_amount_cents,
       payment.original_currency::text AS original_currency,
       payment.eur_amount_cents,
       payment.fx_units_per_eur::text AS fx_units_per_eur,
       payment.fx_source,
       payment.fx_reference_date
FROM purser.billing_payments payment
JOIN purser.billing_invoices invoice ON invoice.id = payment.invoice_id
WHERE payment.invoice_id = sqlc.arg(invoice_id)::text::uuid
  AND invoice.tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND payment.status = 'pending'
ORDER BY payment.created_at DESC
LIMIT 1;

-- name: CreatePendingInvoicePayment :exec
INSERT INTO purser.billing_payments (
    id, invoice_id, method, amount, currency, tx_id, status, created_at, updated_at,
    original_amount_cents, original_currency, eur_amount_cents,
    fx_units_per_eur, fx_source, fx_reference_date
) VALUES (
    sqlc.arg(payment_id)::text::uuid,
    sqlc.arg(invoice_id)::text::uuid,
    sqlc.arg(method),
    sqlc.arg(amount)::text::numeric,
    sqlc.arg(currency)::text,
    NULLIF(sqlc.arg(tx_id)::text, ''),
    'pending',
    sqlc.arg(created_at),
    sqlc.arg(created_at),
    sqlc.arg(original_amount_cents)::bigint,
    sqlc.arg(currency)::text,
    sqlc.arg(eur_amount_cents)::bigint,
    sqlc.arg(fx_units_per_eur)::text::numeric,
    sqlc.arg(fx_source)::text,
    sqlc.arg(fx_reference_date)::date
);

-- name: GetCryptoScannerReadiness :one
SELECT scanned_at, last_error, lag_blocks
FROM purser.crypto_scan_cursors
WHERE network = sqlc.arg(network);

-- name: AttachCardCheckoutToPendingPayment :execrows
-- Another ID belongs to an automatic charge, or to the PaymentIntent of a
-- checkout that is already saved, and settles only if it is kept.
UPDATE purser.billing_payments
SET tx_id = sqlc.arg(provider_id), payment_url = sqlc.arg(payment_url), updated_at = NOW()
WHERE id = sqlc.arg(payment_id)::text::uuid AND status = 'pending'
  AND (tx_id IS NULL OR tx_id = sqlc.arg(provider_id));

-- name: MarkPendingInvoicePaymentFailed :execrows
-- Releases a payment whose checkout could not be opened. One with an ID or a
-- URL has a provider payment, or a checkout that another request opened.
UPDATE purser.billing_payments
SET status = 'failed', updated_at = NOW()
WHERE id = sqlc.arg(payment_id)::text::uuid AND status = 'pending'
  AND tx_id IS NULL AND payment_url IS NULL;

-- name: GetInvoicePaymentCheckout :one
SELECT payment.status, payment.payment_url,
       COALESCE(payment.created_at, TIMESTAMPTZ 'epoch') AS created_at
FROM purser.billing_payments payment
JOIN purser.billing_invoices invoice ON invoice.id = payment.invoice_id
WHERE payment.id = sqlc.arg(payment_id)::text::uuid
  AND payment.invoice_id = sqlc.arg(invoice_id)::text::uuid
  AND invoice.tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: ExpireStaleCardInvoicePayments :exec
-- Fails a day-old card payment without a provider ID: one that never reached a
-- provider, or an automatic charge whose provider call never answered, which
-- the charge job retries with the same idempotency key. One with a provider ID
-- or a checkout fails only once its provider says it ended.
UPDATE purser.billing_payments payment
SET status = 'failed', updated_at = NOW()
FROM purser.billing_invoices invoice
WHERE payment.invoice_id = invoice.id
  AND payment.invoice_id = sqlc.arg(invoice_id)::text::uuid
  AND invoice.tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND payment.method = 'card'
  AND payment.status = 'pending'
  AND payment.payment_url IS NULL
  AND (payment.tx_id IS NULL
       OR payment.tx_id LIKE 'stripe-overage-intent:%'
       OR payment.tx_id LIKE 'mollie-overage-intent:%')
  AND payment.created_at <= NOW() - INTERVAL '24 hours';

-- name: ListStaleProviderCardInvoicePayments :many
SELECT payment.id::text AS payment_id, COALESCE(payment.tx_id, '')::text AS provider_payment_id
FROM purser.billing_payments payment
JOIN purser.billing_invoices invoice ON invoice.id = payment.invoice_id
WHERE payment.invoice_id = sqlc.arg(invoice_id)::text::uuid
  AND invoice.tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND payment.method = 'card'
  AND payment.status = 'pending'
  AND (payment.payment_url IS NOT NULL
       OR (payment.tx_id IS NOT NULL
           AND payment.tx_id NOT LIKE 'stripe-overage-intent:%'
           AND payment.tx_id NOT LIKE 'mollie-overage-intent:%'))
  AND payment.created_at <= NOW() - INTERVAL '24 hours'
ORDER BY payment.created_at, payment.id;

-- name: FailExpiredCryptoInvoicePayments :exec
UPDATE purser.billing_payments payment
SET status = 'failed', updated_at = NOW()
FROM purser.crypto_wallets wallet
WHERE payment.invoice_id = wallet.invoice_id
  AND payment.tx_id = wallet.wallet_address
  AND payment.method = sqlc.arg(method)
  AND payment.status = 'pending'
  AND wallet.invoice_id = sqlc.arg(invoice_id)::text::uuid
  AND wallet.tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND wallet.asset = sqlc.arg(asset)
  AND wallet.purpose = 'invoice'
  AND wallet.status IN ('pending', 'confirming')
  AND wallet.expires_at <= NOW();

-- name: ExpireCryptoInvoiceWallets :exec
UPDATE purser.crypto_wallets
SET status = 'expired', updated_at = NOW()
WHERE invoice_id = sqlc.arg(invoice_id)::text::uuid
  AND tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND asset = sqlc.arg(asset)
  AND purpose = 'invoice'
  AND status IN ('pending', 'confirming')
  AND expires_at <= NOW();

-- name: GetActiveInvoiceCryptoPaymentQuote :one
SELECT wallet_address, expected_amount_base_units::text AS expected_amount_base_units,
       quoted_price_usd::text AS quoted_price_usd, quote_source, asset, network,
       quoted_at, expires_at
FROM purser.crypto_wallets
WHERE invoice_id = sqlc.arg(invoice_id)::text::uuid
  AND tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND asset = sqlc.arg(asset)
  AND purpose = 'invoice'
  AND status IN ('pending', 'confirming')
  AND expires_at > NOW()
ORDER BY created_at DESC
LIMIT 1;
