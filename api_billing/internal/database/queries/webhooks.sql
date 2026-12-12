-- name: GetPaymentStatusEmailDetails :one
-- The payment's original amount is what the payer was charged; the FX fields
-- state the EUR amount applied to the invoice and the rate.
SELECT invoice.tenant_id::text AS tenant_id,
       COALESCE(payment.original_amount_cents, ROUND(payment.amount * 100)::bigint)::bigint AS amount_cents,
       COALESCE(payment.original_currency, UPPER(payment.currency))::text AS currency,
       COALESCE(payment.eur_amount_cents, 0)::bigint AS eur_amount_cents,
       COALESCE(payment.fx_units_per_eur::text, '')::text AS fx_units_per_eur,
       COALESCE(payment.fx_reference_date::text, '')::text AS fx_reference_date,
       subscription.billing_email
FROM purser.billing_payments payment
JOIN purser.billing_invoices invoice ON invoice.id = payment.invoice_id
JOIN purser.tenant_subscriptions subscription ON invoice.tenant_id = subscription.tenant_id
WHERE payment.id = sqlc.arg(payment_id)::text::uuid
  AND invoice.id = sqlc.arg(invoice_id)::text::uuid;

-- name: GetPaymentEmailFX :one
SELECT COALESCE(payment.original_amount_cents, ROUND(payment.amount * 100)::bigint)::bigint AS amount_cents,
       COALESCE(payment.original_currency, UPPER(payment.currency))::text AS currency,
       COALESCE(payment.eur_amount_cents, 0)::bigint AS eur_amount_cents,
       COALESCE(payment.fx_units_per_eur::text, '')::text AS fx_units_per_eur,
       COALESCE(payment.fx_reference_date::text, '')::text AS fx_reference_date
FROM purser.billing_payments payment
WHERE payment.id = sqlc.arg(payment_id)::text::uuid;

-- name: ClaimWebhookEvent :one
WITH claimed AS (
    INSERT INTO purser.webhook_events (
        provider, event_id, event_type, status, signature_header, raw_payload, received_at
    ) VALUES (
        sqlc.arg(provider), sqlc.arg(event_id), sqlc.arg(event_type), 'claimed',
        NULLIF(sqlc.arg(signature_header), ''), sqlc.arg(raw_payload), NOW()
    )
    ON CONFLICT (provider, event_id) DO UPDATE
    SET status = 'claimed',
        retry_count = purser.webhook_events.retry_count + 1,
        received_at = NOW(),
        event_type = COALESCE(NULLIF(EXCLUDED.event_type, ''), purser.webhook_events.event_type),
        signature_header = COALESCE(EXCLUDED.signature_header, purser.webhook_events.signature_header),
        raw_payload = COALESCE(EXCLUDED.raw_payload, purser.webhook_events.raw_payload),
        last_error = NULL
    WHERE purser.webhook_events.status IN ('failed_retryable', 'blocked')
       OR (purser.webhook_events.status = 'claimed'
           AND purser.webhook_events.received_at < NOW() - (sqlc.arg(lease_seconds)::int * INTERVAL '1 second'))
    RETURNING status
)
SELECT status, TRUE AS acquired FROM claimed
UNION ALL
SELECT status, FALSE AS acquired
FROM purser.webhook_events
WHERE provider = sqlc.arg(provider) AND event_id = sqlc.arg(event_id)
  AND NOT EXISTS (SELECT 1 FROM claimed)
LIMIT 1;

-- name: MarkWebhookEventSucceeded :execrows
UPDATE purser.webhook_events
SET status = 'processed', processed_at = NOW(), last_error = NULL,
    provider_object_id = COALESCE(provider_object_id, NULLIF(sqlc.arg(provider_object_id), ''))
WHERE provider = sqlc.arg(provider) AND event_id = sqlc.arg(event_id);

-- name: CompleteClaimedWebhookEvent :execrows
-- Settles a claimed event inside the transaction of its effects. It matches
-- only a row still 'claimed', so once one delivery commits, a redelivery or a
-- claim taken over after the lease settles nothing and must record nothing.
UPDATE purser.webhook_events
SET status = 'processed', processed_at = NOW(), last_error = NULL
WHERE provider = sqlc.arg(provider) AND event_id = sqlc.arg(event_id)
  AND status = 'claimed';

-- name: MarkWebhookEventFailed :execrows
UPDATE purser.webhook_events
SET status = sqlc.arg(status)::varchar,
    last_error = sqlc.arg(last_error),
    processed_at = CASE WHEN sqlc.arg(terminal)::boolean THEN NOW() ELSE processed_at END
WHERE provider = sqlc.arg(provider) AND event_id = sqlc.arg(event_id);

-- name: GetStripeInvoiceCardPayment :one
SELECT payment.id::text AS payment_id, invoice.tenant_id::text AS tenant_id,
       (payment.amount * 100)::bigint AS amount_cents, payment.currency
FROM purser.billing_payments payment
JOIN purser.billing_invoices invoice ON payment.invoice_id = invoice.id
WHERE payment.invoice_id = sqlc.arg(invoice_id)::text::uuid
  AND payment.method = 'card'
  AND payment.tx_id = sqlc.arg(transaction_id)
ORDER BY payment.created_at DESC
LIMIT 1
FOR UPDATE OF payment;

-- name: GetTenantByStripeSubscription :one
SELECT tenant_id::text AS tenant_id
FROM purser.tenant_subscriptions
WHERE stripe_subscription_id = sqlc.arg(stripe_subscription_id)
ORDER BY created_at DESC
LIMIT 1;

-- name: GetTenantByStripeCustomer :one
SELECT tenant_id::text AS tenant_id
FROM purser.tenant_subscriptions
WHERE stripe_customer_id = sqlc.arg(stripe_customer_id)
ORDER BY created_at DESC
LIMIT 1;

-- name: MarkStripeSubscriptionIntentSucceeded :exec
UPDATE purser.payment_provider_intents
SET provider_subscription_id = COALESCE(provider_subscription_id, NULLIF(sqlc.arg(subscription_id), '')),
    status = 'succeeded', succeeded_at = COALESCE(succeeded_at, NOW()), updated_at = NOW()
WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid AND provider = 'stripe' AND provider_subscription_id = sqlc.arg(subscription_id);

-- name: UpdateTenantStripeSubscriptionStatus :execrows
UPDATE purser.tenant_subscriptions
SET stripe_subscription_status = sqlc.narg(stripe_status)::text,
    status = sqlc.arg(status),
    stripe_current_period_end = CASE WHEN sqlc.narg(period_end)::timestamptz IS NULL THEN stripe_current_period_end WHEN sqlc.narg(period_end)::timestamptz IS NOT NULL AND (billing_period_start IS NULL OR sqlc.narg(period_start)::timestamp >= billing_period_start) THEN sqlc.narg(period_end)::timestamptz WHEN billing_period_start IS NULL OR sqlc.narg(period_end)::timestamp > billing_period_start THEN GREATEST(sqlc.narg(period_end)::timestamptz, stripe_current_period_end) ELSE stripe_current_period_end END,
    billing_period_start = CASE WHEN ((free_fallback_at IS NOT NULL OR billing_period_start <= free_fallback_unbilled_through AT TIME ZONE 'UTC') OR sqlc.narg(stripe_status)::text IN ('past_due', 'unpaid', 'canceled')) THEN billing_period_start ELSE GREATEST(sqlc.narg(period_start)::timestamp, billing_period_start) END,
    billing_period_end = CASE WHEN ((free_fallback_at IS NOT NULL OR billing_period_start <= free_fallback_unbilled_through AT TIME ZONE 'UTC') OR sqlc.narg(stripe_status)::text IN ('past_due', 'unpaid', 'canceled')) THEN billing_period_end ELSE CASE WHEN sqlc.narg(period_end)::timestamptz IS NOT NULL AND (billing_period_start IS NULL OR sqlc.narg(period_start)::timestamp >= billing_period_start) THEN sqlc.narg(period_end)::timestamp WHEN billing_period_start IS NULL OR sqlc.narg(period_end)::timestamp > billing_period_start THEN GREATEST(sqlc.narg(period_end)::timestamp, billing_period_end) ELSE billing_period_end END END,
    next_billing_date = CASE WHEN ((free_fallback_at IS NOT NULL OR billing_period_start <= free_fallback_unbilled_through AT TIME ZONE 'UTC') OR sqlc.narg(stripe_status)::text IN ('past_due', 'unpaid', 'canceled')) THEN next_billing_date ELSE CASE WHEN sqlc.narg(period_end)::timestamptz IS NOT NULL AND (billing_period_start IS NULL OR sqlc.narg(period_start)::timestamp >= billing_period_start) THEN sqlc.narg(period_end)::timestamp WHEN billing_period_start IS NULL OR sqlc.narg(period_end)::timestamp > billing_period_start THEN GREATEST(sqlc.narg(period_end)::timestamp, next_billing_date) ELSE next_billing_date END END,
    free_fallback_unbilled_through = CASE WHEN sqlc.narg(stripe_status)::text IN ('past_due', 'unpaid', 'canceled') THEN GREATEST(free_fallback_unbilled_through, NOW(), sqlc.narg(period_start)::timestamptz - INTERVAL '1 microsecond') WHEN (free_fallback_at IS NOT NULL OR billing_period_start <= free_fallback_unbilled_through AT TIME ZONE 'UTC') THEN GREATEST(free_fallback_unbilled_through, sqlc.narg(period_start)::timestamptz - INTERVAL '1 microsecond') ELSE free_fallback_unbilled_through END,
    updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
 AND stripe_subscription_id=sqlc.arg(subscription_id)::text
  AND NOT EXISTS (SELECT 1 FROM purser.tenant_billing_closures closure WHERE closure.tenant_id = tenant_subscriptions.tenant_id);

-- name: GetInternalSubscriptionID :one
SELECT id::text AS id
FROM purser.tenant_subscriptions
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
ORDER BY created_at DESC
LIMIT 1;

-- name: ResetTenantDunningAttempts :exec
UPDATE purser.tenant_subscriptions
SET dunning_attempts = 0, updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: IncrementTenantDunningAttempts :exec
UPDATE purser.tenant_subscriptions
SET dunning_attempts = dunning_attempts + 1, updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: GetClusterSubscriptionByStripeID :one
SELECT cluster_id, tenant_id::text AS tenant_id
FROM purser.cluster_subscriptions
WHERE stripe_subscription_id = sqlc.arg(stripe_subscription_id);

-- name: UpdateClusterStripeSubscriptionStatus :execrows
UPDATE purser.cluster_subscriptions
SET stripe_subscription_status = sqlc.arg(stripe_status),
    status = sqlc.arg(status),
    stripe_current_period_end = sqlc.narg(period_end),
    updated_at = NOW()
WHERE stripe_subscription_id = sqlc.arg(stripe_subscription_id)
  AND NOT EXISTS (SELECT 1 FROM purser.tenant_billing_closures closure WHERE closure.tenant_id = cluster_subscriptions.tenant_id);

-- name: AttachAndUpdateClusterStripeSubscription :execrows
UPDATE purser.cluster_subscriptions
SET stripe_subscription_id = sqlc.arg(stripe_subscription_id),
    stripe_subscription_status = sqlc.arg(stripe_status),
    status = sqlc.arg(status),
    stripe_current_period_end = sqlc.narg(period_end),
    updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND cluster_id = sqlc.arg(cluster_id)
  AND NOT EXISTS (SELECT 1 FROM purser.tenant_billing_closures closure WHERE closure.tenant_id = cluster_subscriptions.tenant_id);

-- name: UpsertMollieCustomer :exec
INSERT INTO purser.mollie_customers (tenant_id, mollie_customer_id)
VALUES (sqlc.arg(tenant_id)::text::uuid, sqlc.arg(mollie_customer_id))
ON CONFLICT (tenant_id) DO UPDATE
SET mollie_customer_id = EXCLUDED.mollie_customer_id;

-- name: GetTenantByMollieSubscription :one
SELECT tenant_id::text AS tenant_id
FROM purser.tenant_subscriptions
WHERE mollie_subscription_id = sqlc.arg(mollie_subscription_id)
ORDER BY created_at DESC
LIMIT 1;

-- name: InsertMollieSubscriptionPayment :exec
INSERT INTO purser.billing_payments (
    invoice_id, method, amount, currency, tx_id, status, created_at, updated_at,
    original_amount_cents, original_currency, eur_amount_cents,
    fx_units_per_eur, fx_source, fx_reference_date
) VALUES (
    sqlc.arg(invoice_id)::text::uuid, 'card', sqlc.arg(amount)::numeric,
    sqlc.arg(currency)::text, sqlc.arg(transaction_id), 'pending', NOW(), NOW(),
    sqlc.arg(original_amount_cents)::bigint, sqlc.arg(currency)::text, sqlc.arg(eur_amount_cents)::bigint,
    sqlc.arg(fx_units_per_eur)::text::numeric, sqlc.arg(fx_source)::text,
    sqlc.arg(fx_reference_date)::date
)
ON CONFLICT DO NOTHING;

-- name: UpdateMollieNextPaymentDate :exec
UPDATE purser.tenant_subscriptions
SET mollie_next_payment_date = CASE WHEN (free_fallback_at IS NOT NULL OR billing_period_start <= free_fallback_unbilled_through AT TIME ZONE 'UTC') THEN mollie_next_payment_date ELSE sqlc.arg(next_payment_date)::text::date END, updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND mollie_subscription_id = sqlc.arg(mollie_subscription_id)
  AND NOT EXISTS (SELECT 1 FROM purser.tenant_billing_closures closure WHERE closure.tenant_id = tenant_subscriptions.tenant_id);

-- name: AttachMollieBillingPayment :execrows
UPDATE purser.billing_payments
SET tx_id = sqlc.arg(transaction_id), updated_at = NOW()
WHERE id = sqlc.arg(payment_id)::text::uuid
  AND status = 'pending'
  AND (tx_id IS NULL OR tx_id = sqlc.arg(transaction_id) OR tx_id LIKE 'mollie-overage-intent:%');

-- name: GetStripePaymentMappingByIntent :one
SELECT invoice.tenant_id::text AS tenant_id, payment.id::text AS payment_id
FROM purser.billing_payments payment
JOIN purser.billing_invoices invoice ON invoice.id = payment.invoice_id
WHERE payment.tx_id = sqlc.arg(payment_intent_id)
  AND payment.method = 'card'
ORDER BY payment.created_at DESC
LIMIT 1
FOR UPDATE OF payment;

-- name: GetStripePaymentIntentForCharge :one
SELECT COALESCE(MAX(metadata->>'payment_intent_id'), '')::text AS payment_intent_id
FROM purser.provider_payment_objects
WHERE provider = 'stripe'
  AND object_type = 'charge'
  AND provider_object_id = sqlc.arg(charge_id);

-- name: InsertPendingStripeDispute :exec
-- The pending row takes the disputed share of the payment's EUR amount at the
-- payment's rate, so the later funds_withdrawn transition moves the same EUR.
INSERT INTO purser.payment_reversals (
    tenant_id, payment_id, provider, reversal_type,
    provider_reversal_id, provider_charge_id,
    amount_cents, currency, status, reason,
    original_amount_cents, original_currency, eur_amount_cents,
    fx_units_per_eur, fx_source, fx_reference_date
)
SELECT invoice.tenant_id, payment.id, 'stripe', 'dispute',
       sqlc.arg(dispute_id), sqlc.arg(charge_id), sqlc.arg(amount_cents)::bigint,
       sqlc.arg(currency)::text, 'pending', sqlc.arg(reason),
       sqlc.arg(amount_cents)::bigint, sqlc.arg(currency)::text,
       CASE WHEN payment.fx_source = 'identity' THEN sqlc.arg(amount_cents)::bigint
            ELSE ROUND(payment.eur_amount_cents::numeric * sqlc.arg(amount_cents)::bigint
                       / payment.original_amount_cents)::bigint END,
       payment.fx_units_per_eur, payment.fx_source, payment.fx_reference_date
FROM purser.billing_payments payment
JOIN purser.billing_invoices invoice ON payment.invoice_id = invoice.id
WHERE payment.tx_id = sqlc.arg(payment_intent_id)
  AND payment.method = 'card'
ORDER BY payment.created_at DESC
LIMIT 1
ON CONFLICT (provider, provider_reversal_id) DO NOTHING;

-- name: LockProviderPaymentReversal :one
-- The caller holds the payment or top-up row lock first, the order the reversal
-- path takes, so reinstatement and a new reversal of one payment serialize.
SELECT id::text AS id, status, amount_cents, eur_amount_cents,
       COALESCE(payment_id::text, '')::text AS payment_id,
       COALESCE(invoice_id::text, '')::text AS invoice_id,
       COALESCE(pending_topup_id::text, '')::text AS pending_topup_id
FROM purser.payment_reversals
WHERE provider = sqlc.arg(provider) AND provider_reversal_id = sqlc.arg(provider_reversal_id)
FOR UPDATE;

-- name: InsertReturnedPaymentReversal :exec
-- Records a provider returning a reversal before its money-moving event
-- arrived (a won dispute before its withdrawal: reinstated; a refund that
-- failed before it was seen succeeding: failed), so the late event finds a
-- terminal row and moves no money.
INSERT INTO purser.payment_reversals (
    tenant_id, payment_id, pending_topup_id, invoice_id,
    provider, reversal_type, provider_reversal_id, provider_charge_id,
    amount_cents, currency, status, reason, operator_review_required,
    original_amount_cents, original_currency, eur_amount_cents,
    fx_units_per_eur, fx_source, fx_reference_date
) VALUES (
    sqlc.arg(tenant_id)::text::uuid, sqlc.narg(payment_id)::text::uuid,
    sqlc.narg(pending_topup_id)::text::uuid, sqlc.narg(invoice_id)::text::uuid,
    sqlc.arg(provider), sqlc.arg(reversal_type), sqlc.arg(provider_reversal_id),
    sqlc.narg(provider_charge_id), sqlc.arg(amount_cents)::bigint, sqlc.arg(currency)::text,
    sqlc.arg(status)::text, sqlc.narg(reason), TRUE,
    sqlc.arg(amount_cents)::bigint, sqlc.arg(currency)::text, sqlc.arg(eur_amount_cents)::bigint,
    sqlc.arg(fx_units_per_eur)::text::numeric, sqlc.arg(fx_source)::text,
    sqlc.arg(fx_reference_date)::date
)
ON CONFLICT (provider, provider_reversal_id) DO NOTHING;

-- name: SetPaymentReversalReviewStatus :exec
-- Ends a reversal the provider returned: reinstated when its money movement was
-- undone, needs_review when it must be undone by hand. Both stay flagged.
UPDATE purser.payment_reversals
SET status = sqlc.arg(status)::text, operator_review_required = TRUE, updated_at = NOW()
WHERE id = sqlc.arg(reversal_id)::text::uuid;

-- name: GetPaymentReversalDebit :one
-- The prepaid balance debit a top-up reversal wrote, keyed by the reversal row.
SELECT id::text AS id, amount_cents
FROM purser.balance_transactions
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND reference_type = 'payment_reversal'
  AND reference_id = sqlc.arg(reversal_id)::text::uuid;

-- name: InsertPaymentReversalReinstatementCredit :one
-- Returns the debit of a reversal the provider returned (a won dispute or a
-- failed refund) to the prepaid balance, once per reversal row. A replay
-- inserts nothing and returns no row.
INSERT INTO purser.balance_transactions (
    tenant_id, amount_cents, balance_after_cents, transaction_type,
    description, reference_id, reference_type, actor_kind, reason, reverses_transaction_id
)
SELECT sqlc.arg(tenant_id)::text::uuid, sqlc.arg(amount_cents)::bigint,
       COALESCE((
           SELECT balance_cents FROM purser.prepaid_balances
           WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid AND currency = sqlc.arg(currency)
       ), 0) + sqlc.arg(amount_cents)::bigint,
       'adjustment', sqlc.arg(description)::text, sqlc.arg(reversal_id)::text::uuid,
       'payment_reversal_reinstated', 'webhook', sqlc.arg(reason)::text, sqlc.arg(debit_id)::text::uuid
ON CONFLICT (tenant_id, reference_type, reference_id)
WHERE reference_type IS NOT NULL AND reference_id IS NOT NULL
DO NOTHING
RETURNING id::text AS id;

-- name: GetPaymentReversalCreditNote :one
-- The credit note a reversal of a taxed prepaid advance issued, keyed by the
-- reversal row. Its EUR and document amounts are NULL for a legacy source.
SELECT net_eur_cents, vat_eur_cents, gross_eur_cents,
       document_net_minor, document_vat_minor, document_gross_minor, currency::text AS currency
FROM purser.credit_notes
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND reversal_reference_type = 'payment_reversal'
  AND reversal_reference_id = sqlc.arg(reversal_id)::text;

-- name: GetPrepaidAdvanceCreditSource :one
-- The newest advance invoice of a top-up with room left for a credit of
-- amount_cents: the original advance, or one issued again when a provider
-- returned a reversal of the top-up.
SELECT invoice.id::text AS id
FROM purser.billing_invoices invoice
WHERE invoice.tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND invoice.tax_status = 'ready'
  AND (invoice.id = sqlc.arg(original_invoice_id)::text::uuid
       OR (invoice.source_reference_type = 'payment_reversal_returned'
           AND invoice.source_reference_id IN (
               SELECT reversal.id::text FROM purser.payment_reversals reversal
               WHERE reversal.tenant_id = sqlc.arg(tenant_id)::text::uuid
                 AND reversal.pending_topup_id = sqlc.arg(topup_id)::text::uuid)))
  AND invoice.document_gross_minor - COALESCE((
        SELECT SUM(note.amount_cents) FROM purser.credit_notes note
        WHERE note.tenant_id = invoice.tenant_id AND note.source_document_type = 'invoice'
          AND note.source_document_id = invoice.id), 0) >= sqlc.arg(amount_cents)::bigint
ORDER BY invoice.created_at DESC, invoice.id DESC
LIMIT 1;

-- name: CountPaymentReversalsNeedingReview :one
SELECT COUNT(*)::bigint AS reversals
FROM purser.payment_reversals
WHERE operator_review_required;

-- name: ListPaymentReversalsNeedingReview :many
-- Platform listing across tenants, or one tenant's rows when tenant_id is set.
SELECT id::text AS id, tenant_id::text AS tenant_id, provider, reversal_type, provider_reversal_id,
       COALESCE(provider_charge_id, '')::text AS provider_charge_id,
       COALESCE(invoice_id::text, '')::text AS invoice_id,
       COALESCE(pending_topup_id::text, '')::text AS pending_topup_id,
       status, amount_cents, currency, updated_at
FROM purser.payment_reversals
WHERE operator_review_required
  AND (sqlc.arg(tenant_id)::text = '' OR tenant_id = NULLIF(sqlc.arg(tenant_id)::text, '')::uuid)
ORDER BY updated_at DESC, id
LIMIT sqlc.arg(row_limit);

-- name: GetInvoicePaymentForReversal :one
SELECT payment.id::text AS payment_id, payment.invoice_id::text AS invoice_id,
       invoice.tenant_id::text AS tenant_id, payment.currency,
       ROUND(payment.amount * 100)::bigint AS amount_cents,
       payment.reversed_amount_cents,
       COALESCE(payment.original_amount_cents, 0)::bigint AS original_amount_cents,
       COALESCE(payment.original_currency, '')::text AS original_currency,
       COALESCE(payment.eur_amount_cents, 0)::bigint AS eur_amount_cents,
       COALESCE(payment.fx_units_per_eur::text, '')::text AS fx_units_per_eur,
       COALESCE(payment.fx_source, '')::text AS fx_source,
       COALESCE(payment.fx_reference_date, DATE '1970-01-01')::date AS fx_reference_date
FROM purser.billing_payments payment
JOIN purser.billing_invoices invoice ON payment.invoice_id = invoice.id
WHERE payment.method = 'card' AND payment.tx_id = sqlc.arg(provider_payment_id)
ORDER BY payment.created_at DESC
LIMIT 1
FOR UPDATE OF payment;

-- name: GetPriorReversalTotals :one
-- The original and EUR amounts already reversed from one payment or top-up by
-- succeeded reversals other than provider_reversal_id, and whether the provider
-- returned an earlier reversal of it (a won dispute). The caller holds the
-- payment or top-up row lock, so concurrent reversals see each other.
SELECT COALESCE(SUM(amount_cents) FILTER (WHERE status = 'succeeded'), 0)::bigint AS original_cents,
       COALESCE(SUM(eur_amount_cents) FILTER (WHERE status = 'succeeded'), 0)::bigint AS eur_cents,
       COUNT(*) FILTER (WHERE status = 'reinstated') > 0 AS reinstated
FROM purser.payment_reversals
WHERE NOT (provider = sqlc.arg(provider) AND provider_reversal_id = sqlc.arg(provider_reversal_id))
  AND (payment_id = sqlc.narg(payment_id)::text::uuid OR pending_topup_id = sqlc.narg(pending_topup_id)::text::uuid);

-- name: GetPendingTopupForReversal :one
-- Locks the top-up so a reversal and the checkout credit path serialize.
-- Credit state is read by GetPendingTopupCreditState in a later statement,
-- which sees a credit committed while this lock was waited on.
SELECT net_eur_cents,vat_eur_cents,gross_eur_cents,tax_document_id,
       COALESCE(tax_assessment,'{}'::jsonb)::jsonb AS tax_assessment,
       id::text AS topup_id, tenant_id::text AS tenant_id, currency, status, amount_cents,
       refunded_amount_cents,
       COALESCE(original_amount_cents, 0)::bigint AS original_amount_cents,
       COALESCE(original_currency, '')::text AS original_currency,
       COALESCE(eur_amount_cents, 0)::bigint AS eur_amount_cents,
       COALESCE(fx_units_per_eur::text, '')::text AS fx_units_per_eur,
       COALESCE(fx_source, '')::text AS fx_source,
       COALESCE(fx_reference_date, DATE '1970-01-01')::date AS fx_reference_date
FROM purser.pending_topups
WHERE provider_payment_id = sqlc.arg(provider_payment_id)
   OR checkout_id = sqlc.arg(provider_payment_id)
ORDER BY created_at DESC
LIMIT 1
FOR UPDATE;

-- name: GetPendingTopupCreditState :one
-- The positive balance transaction keyed by the top-up is the authority for
-- whether the top-up was credited to a balance.
SELECT EXISTS (
    SELECT 1 FROM purser.balance_transactions credit
    WHERE credit.tenant_id = sqlc.arg(tenant_id)::text::uuid
      AND credit.reference_type = 'topup'
      AND credit.reference_id = sqlc.arg(topup_id)::text::uuid
      AND credit.amount_cents > 0
)::boolean AS credited;

-- name: ResolvePendingTopupReviewHolds :execrows
-- Closes the operator review holds of an uncredited top-up whose paid amount
-- the provider has fully returned; evidence_ref names the closing reversal.
UPDATE purser.payment_reversals
SET status = 'succeeded', operator_review_required = FALSE,
    evidence_ref = sqlc.arg(evidence_ref), updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND pending_topup_id = sqlc.arg(topup_id)::text::uuid
  AND reversal_type = 'manual'
  AND status = 'needs_review';

-- name: UpsertSucceededPaymentReversal :one
INSERT INTO purser.payment_reversals (
    tenant_id, payment_id, pending_topup_id, invoice_id,
    provider, reversal_type, provider_reversal_id, provider_charge_id,
    amount_cents, currency, status, reason,
    original_amount_cents, original_currency, eur_amount_cents,
    fx_units_per_eur, fx_source, fx_reference_date
) VALUES (
    sqlc.arg(tenant_id)::text::uuid, sqlc.narg(payment_id)::text::uuid,
    sqlc.narg(pending_topup_id)::text::uuid, sqlc.narg(invoice_id)::text::uuid,
    sqlc.arg(provider), sqlc.arg(reversal_type), sqlc.arg(provider_reversal_id),
    sqlc.narg(provider_charge_id), sqlc.arg(amount_cents)::bigint, sqlc.arg(currency)::text,
    'succeeded', sqlc.narg(reason),
    sqlc.arg(amount_cents)::bigint, sqlc.arg(currency)::text, sqlc.arg(eur_amount_cents)::bigint,
    sqlc.arg(fx_units_per_eur)::text::numeric, sqlc.arg(fx_source)::text,
    sqlc.arg(fx_reference_date)::date
)
ON CONFLICT (provider, provider_reversal_id) DO UPDATE SET
    payment_id = COALESCE(purser.payment_reversals.payment_id, EXCLUDED.payment_id),
    pending_topup_id = COALESCE(purser.payment_reversals.pending_topup_id, EXCLUDED.pending_topup_id),
    invoice_id = COALESCE(purser.payment_reversals.invoice_id, EXCLUDED.invoice_id),
    provider_charge_id = COALESCE(purser.payment_reversals.provider_charge_id, EXCLUDED.provider_charge_id),
    original_amount_cents = COALESCE(purser.payment_reversals.original_amount_cents, EXCLUDED.original_amount_cents),
    original_currency = COALESCE(purser.payment_reversals.original_currency, EXCLUDED.original_currency),
    eur_amount_cents = COALESCE(purser.payment_reversals.eur_amount_cents, EXCLUDED.eur_amount_cents),
    fx_units_per_eur = COALESCE(purser.payment_reversals.fx_units_per_eur, EXCLUDED.fx_units_per_eur),
    fx_source = COALESCE(purser.payment_reversals.fx_source, EXCLUDED.fx_source),
    fx_reference_date = COALESCE(purser.payment_reversals.fx_reference_date, EXCLUDED.fx_reference_date),
    status = 'succeeded', updated_at = NOW()
WHERE purser.payment_reversals.status = 'pending'
RETURNING id::text AS id;

-- name: AddBillingPaymentReversedAmount :exec
UPDATE purser.billing_payments
SET reversed_amount_cents = reversed_amount_cents + sqlc.arg(amount_cents), updated_at = NOW()
WHERE id = sqlc.arg(payment_id)::text::uuid;

-- name: AddBillingInvoiceReversedAmount :exec
UPDATE purser.billing_invoices
SET reversed_paid_cents = reversed_paid_cents + sqlc.arg(amount_cents), updated_at = NOW()
WHERE id = sqlc.arg(invoice_id)::text::uuid;

-- name: ReopenUnderpaidBillingInvoice :execrows
-- Coverage is measured in the currency the invoice was presented in: the
-- original amounts of confirmed payments in that currency, net of reversals.
UPDATE purser.billing_invoices invoice
SET status = 'pending', reopened_at = NOW(), updated_at = NOW()
WHERE invoice.id = sqlc.arg(invoice_id)::text::uuid
  AND invoice.status = 'paid'
  AND COALESCE(invoice.presentment_currency, UPPER(invoice.currency)) = UPPER(sqlc.arg(currency)::text)
  AND (
      SELECT COALESCE(SUM(COALESCE(payment.original_amount_cents, ROUND(payment.amount * 100)::bigint)
                          - COALESCE(payment.reversed_amount_cents, 0)), 0)
      FROM purser.billing_payments payment
      WHERE payment.invoice_id = invoice.id
        AND payment.status = 'confirmed'
        AND COALESCE(payment.original_currency, UPPER(payment.currency))
            = COALESCE(invoice.presentment_currency, UPPER(invoice.currency))
  ) < COALESCE(invoice.presentment_amount_cents, ROUND(invoice.amount * 100)::bigint);

-- name: GetBillingInvoiceAmountCents :one
SELECT (amount * 100)::bigint AS amount_cents
FROM purser.billing_invoices
WHERE id = sqlc.arg(invoice_id)::text::uuid;

-- name: ListOperatorAccrualsForInvoice :many
SELECT id::text AS id, cluster_owner_tenant_id::text AS owner_tenant_id,
       cluster_id, currency, gross_cents, platform_fee_cents, payable_cents,
       period_start, period_end
FROM purser.operator_credit_ledger
WHERE invoice_id = sqlc.arg(invoice_id)::text::uuid
  AND entry_type = 'accrual';

-- name: UpsertOperatorCreditClawback :one
WITH existing AS (
    SELECT operator_credit_ledger_id AS id
    FROM purser.operator_credit_clawback_reversals
    WHERE payment_reversal_id = sqlc.arg(payment_reversal_id)::text::uuid
      AND accrual_ledger_id = sqlc.arg(accrual_ledger_id)::text::uuid
), inserted AS (
    INSERT INTO purser.operator_credit_ledger (
        source_type, invoice_line_item_id, provider_usage_record_id, usage_adjustment_id,
        stripe_invoice_id, entry_type, reverses_ledger_id, cluster_owner_tenant_id,
        cluster_id, invoice_id, period_start, period_end, currency, gross_cents,
        platform_fee_cents, payable_cents, status, notes
    )
    SELECT ledger.source_type, ledger.invoice_line_item_id, ledger.provider_usage_record_id,
           ledger.usage_adjustment_id, ledger.stripe_invoice_id, 'clawback', ledger.id,
           ledger.cluster_owner_tenant_id, ledger.cluster_id, ledger.invoice_id,
           ledger.period_start, ledger.period_end, ledger.currency,
           -(sqlc.arg(gross_cents)::bigint), -(sqlc.arg(fee_cents)::bigint),
           -(sqlc.arg(payable_cents)::bigint),
           'clawed_back', jsonb_build_object('payment_reversal_id', sqlc.arg(payment_reversal_id)::text,
                                             'accrual_status', ledger.status)
    FROM purser.operator_credit_ledger ledger
    WHERE ledger.id = sqlc.arg(accrual_ledger_id)::text::uuid
      AND NOT EXISTS (SELECT 1 FROM existing)
    RETURNING id
), chosen AS (
    SELECT id FROM existing UNION ALL SELECT id FROM inserted LIMIT 1
), mapped AS (
    INSERT INTO purser.operator_credit_clawback_reversals (
        payment_reversal_id, operator_credit_ledger_id, accrual_ledger_id
    )
    SELECT sqlc.arg(payment_reversal_id)::text::uuid, id,
           sqlc.arg(accrual_ledger_id)::text::uuid
    FROM chosen
    ON CONFLICT (payment_reversal_id, accrual_ledger_id) DO UPDATE
    SET operator_credit_ledger_id = EXCLUDED.operator_credit_ledger_id
    RETURNING operator_credit_ledger_id
)
SELECT operator_credit_ledger_id::text AS operator_credit_ledger_id FROM mapped;

-- name: MarkOperatorAccrualClawedBack :exec
UPDATE purser.operator_credit_ledger
SET status = 'clawed_back', updated_at = NOW()
WHERE id = sqlc.arg(accrual_ledger_id)::text::uuid
  AND status IN ('held', 'accruing', 'eligible');

-- name: ReturnOperatorCreditClawbacks :execrows
-- A returned reversal (won dispute, failed refund) cancels each clawback it
-- booked with an adjustment of the opposite sign and the clawback's status, so
-- every status-filtered sum nets to zero. A clawback a payout already settled
-- (paid_out) is cancelled by money the operator is owed again, not paid: its
-- adjustment takes the status RestoreReturnedOperatorAccruals gives the
-- accrual, and eligible for an accrual that was itself paid out. Replays find
-- the adjustment, and uq_op_credit_adjustment_reverses makes a concurrent
-- second insert a no-op.
INSERT INTO purser.operator_credit_ledger (
    source_type, invoice_line_item_id, provider_usage_record_id, usage_adjustment_id,
    stripe_invoice_id, entry_type, reverses_ledger_id, cluster_owner_tenant_id,
    cluster_id, invoice_id, period_start, period_end, currency, gross_cents,
    platform_fee_cents, payable_cents, status, notes
)
SELECT clawback.source_type, clawback.invoice_line_item_id, clawback.provider_usage_record_id,
       clawback.usage_adjustment_id, clawback.stripe_invoice_id, 'adjustment', clawback.id,
       clawback.cluster_owner_tenant_id, clawback.cluster_id, clawback.invoice_id,
       clawback.period_start, clawback.period_end, clawback.currency,
       -clawback.gross_cents, -clawback.platform_fee_cents, -clawback.payable_cents,
       CASE
           WHEN clawback.status <> 'paid_out' THEN clawback.status
           WHEN accrual.status = 'paid_out' THEN 'eligible'
           WHEN accrual.status <> 'clawed_back' THEN accrual.status
           WHEN clawback.notes->>'accrual_status' IN ('held', 'accruing', 'eligible') THEN clawback.notes->>'accrual_status'
           ELSE 'held'
       END,
       jsonb_build_object('payment_reversal_id', sqlc.arg(payment_reversal_id)::text, 'reason', 'reversal_returned')
FROM purser.operator_credit_clawback_reversals link
JOIN purser.operator_credit_ledger clawback ON clawback.id = link.operator_credit_ledger_id
JOIN purser.operator_credit_ledger accrual ON accrual.id = link.accrual_ledger_id
WHERE link.payment_reversal_id = sqlc.arg(payment_reversal_id)::text::uuid
  AND NOT EXISTS (
      SELECT 1 FROM purser.operator_credit_ledger returned
      WHERE returned.reverses_ledger_id = clawback.id AND returned.entry_type = 'adjustment'
  )
ON CONFLICT (reverses_ledger_id) WHERE entry_type = 'adjustment'
DO NOTHING;

-- name: RestoreReturnedOperatorAccruals :execrows
-- Gives an accrual back the status a returned clawback took from it, once no
-- clawback of that accrual is left uncancelled. A clawback booked before its
-- notes carried accrual_status does not say which status that was, so the
-- accrual becomes held: an operator reviews it before any payout.
UPDATE purser.operator_credit_ledger accrual
SET status = CASE
        WHEN clawback.notes->>'accrual_status' IN ('held', 'accruing', 'eligible') THEN clawback.notes->>'accrual_status'
        ELSE 'held'
    END,
    updated_at = NOW()
FROM purser.operator_credit_clawback_reversals link
JOIN purser.operator_credit_ledger clawback ON clawback.id = link.operator_credit_ledger_id
WHERE link.payment_reversal_id = sqlc.arg(payment_reversal_id)::text::uuid
  AND accrual.id = link.accrual_ledger_id
  AND accrual.status = 'clawed_back'
  AND NOT EXISTS (
      SELECT 1 FROM purser.operator_credit_ledger open_clawback
      WHERE open_clawback.reverses_ledger_id = accrual.id AND open_clawback.entry_type = 'clawback'
        AND NOT EXISTS (
            SELECT 1 FROM purser.operator_credit_ledger returned
            WHERE returned.reverses_ledger_id = open_clawback.id AND returned.entry_type = 'adjustment'
        )
  );

-- name: LinkPaymentReversalToOperatorCredit :exec
UPDATE purser.payment_reversals
SET operator_credit_ledger_id = sqlc.arg(operator_credit_ledger_id)::text::uuid, updated_at = NOW()
WHERE id = sqlc.arg(payment_reversal_id)::text::uuid;

-- name: AddPendingTopupRefundedAmount :one
UPDATE purser.pending_topups
SET refunded_amount_cents = refunded_amount_cents + sqlc.arg(amount_cents), updated_at = NOW()
WHERE id = sqlc.arg(topup_id)::text::uuid
RETURNING refunded_amount_cents, amount_cents;

-- name: InsertPrepaidTopupReversalTransaction :exec
INSERT INTO purser.balance_transactions (
    tenant_id, amount_cents, balance_after_cents, transaction_type,
    description, reference_id, reference_type, actor_kind, reason
)
SELECT sqlc.arg(tenant_id)::text::uuid, -(sqlc.arg(amount_cents)::bigint),
       COALESCE((
           SELECT balance_cents FROM purser.prepaid_balances
           WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid AND currency = sqlc.arg(currency)
       ), 0) - sqlc.arg(amount_cents),
       'refund', sqlc.arg(description), sqlc.arg(reversal_id)::text::uuid,
       'payment_reversal', 'webhook', sqlc.arg(reason)
ON CONFLICT (tenant_id, reference_type, reference_id)
WHERE reference_type IS NOT NULL AND reference_id IS NOT NULL
DO NOTHING;

-- name: SubtractPrepaidBalance :execrows
UPDATE purser.prepaid_balances
SET balance_cents = balance_cents - sqlc.arg(amount_cents), updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid AND currency = sqlc.arg(currency);

-- name: MarkPaymentReversalForReview :exec
UPDATE purser.payment_reversals
SET operator_review_required = TRUE, updated_at = NOW()
WHERE id = sqlc.arg(reversal_id)::text::uuid;

-- name: UpsertProviderPaymentObject :exec
INSERT INTO purser.provider_payment_objects (
    provider, object_type, provider_object_id, tenant_id,
    local_reference_type, local_reference_id, intent_id, metadata,
    created_at, updated_at
) VALUES (
    sqlc.arg(provider), sqlc.arg(object_type), sqlc.arg(provider_object_id),
    sqlc.narg(tenant_id)::text::uuid, sqlc.narg(local_reference_type),
    sqlc.narg(local_reference_id)::text::uuid, sqlc.narg(intent_id)::text::uuid,
    sqlc.arg(metadata)::jsonb, NOW(), NOW()
)
ON CONFLICT (provider, object_type, provider_object_id) DO UPDATE SET
    tenant_id = COALESCE(EXCLUDED.tenant_id, purser.provider_payment_objects.tenant_id),
    local_reference_type = COALESCE(EXCLUDED.local_reference_type, purser.provider_payment_objects.local_reference_type),
    local_reference_id = COALESCE(EXCLUDED.local_reference_id, purser.provider_payment_objects.local_reference_id),
    intent_id = COALESCE(EXCLUDED.intent_id, purser.provider_payment_objects.intent_id),
    metadata = purser.provider_payment_objects.metadata || EXCLUDED.metadata,
    updated_at = NOW();

-- name: GetMollieAppliedReversalCents :one
-- Every recorded reversal of one type counts towards Mollie's total for the
-- payment, including an operator refund, which is recorded under Mollie's
-- refund ID. The caller holds the payment or top-up row lock.
SELECT COALESCE(SUM(amount_cents), 0)::bigint AS amount_cents
FROM purser.payment_reversals
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND provider = 'mollie' AND reversal_type = sqlc.arg(reversal_type)
  AND status = 'succeeded'
  AND (payment_id = sqlc.narg(payment_id)::text::uuid OR pending_topup_id = sqlc.narg(pending_topup_id)::text::uuid);

-- name: UpsertMolliePaymentObservation :exec
INSERT INTO purser.mollie_payment_observations (
    tenant_id, mollie_payment_id, mollie_subscription_id, mollie_mandate_id,
    sequence_type, status, amount_cents, currency, paid_at, raw_payload
) VALUES (
    sqlc.arg(tenant_id)::text::uuid, sqlc.arg(mollie_payment_id),
    sqlc.arg(mollie_subscription_id), sqlc.arg(mollie_mandate_id),
    sqlc.arg(sequence_type), sqlc.arg(status), sqlc.arg(amount_cents),
    sqlc.arg(currency), sqlc.narg(paid_at), sqlc.arg(raw_payload)
)
ON CONFLICT (mollie_payment_id) DO UPDATE SET
    status = EXCLUDED.status, amount_cents = EXCLUDED.amount_cents,
    currency = EXCLUDED.currency, paid_at = EXCLUDED.paid_at,
    attempt_count = purser.mollie_payment_observations.attempt_count + 1,
    updated_at = NOW();

-- name: GetMollieObservationDrainInvoice :one
SELECT invoice.tenant_id::text AS tenant_id,
       COALESCE(subscription.mollie_subscription_id, '')::text AS mollie_subscription_id,
       invoice.currency, invoice.period_start, invoice.period_end
FROM purser.billing_invoices invoice
JOIN purser.tenant_subscriptions subscription ON subscription.tenant_id = invoice.tenant_id
WHERE invoice.id = sqlc.arg(invoice_id)::text::uuid;

-- name: ListMolliePaymentObservationsForInvoice :many
SELECT mollie_payment_id, status, amount_cents, currency, paid_at
FROM purser.mollie_payment_observations
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND mollie_subscription_id = sqlc.arg(mollie_subscription_id)
  AND resolved_at IS NULL
  AND (sqlc.narg(period_start)::timestamptz IS NULL OR paid_at IS NULL OR paid_at >= sqlc.narg(period_start))
  AND (sqlc.narg(period_end)::timestamptz IS NULL OR paid_at IS NULL OR paid_at <= sqlc.narg(period_end))
ORDER BY created_at ASC;

-- name: ResolveMolliePaymentObservation :exec
UPDATE purser.mollie_payment_observations
SET resolved_at = NOW(), resolution = 'attached',
    invoice_id = sqlc.arg(invoice_id)::text::uuid, updated_at = NOW()
WHERE mollie_payment_id = sqlc.arg(mollie_payment_id);

-- name: ResolveMollieSubscriptionInvoice :one
WITH owners AS MATERIALIZED (
    SELECT tenant_id FROM purser.tenant_subscriptions
    WHERE mollie_subscription_id = sqlc.arg(mollie_subscription_id)
)
SELECT invoice.id::text AS invoice_id
FROM purser.billing_invoices invoice
WHERE invoice.tenant_id = ANY (ARRAY(SELECT tenant_id FROM owners))
  AND invoice.period_start < (sqlc.arg(payment_created_at)::timestamptz::date + 1)::timestamptz
  AND invoice.period_end >= sqlc.arg(payment_created_at)::timestamptz::date::timestamptz
  AND invoice.status IN ('pending', 'overdue')
ORDER BY invoice.created_at DESC
LIMIT 1;

-- name: GetBillingPaymentByProviderTransaction :one
SELECT payment.id::text AS payment_id, payment.invoice_id::text AS invoice_id,
       invoice.tenant_id::text AS tenant_id, payment.amount::text AS amount,
       payment.currency, payment.status
FROM purser.billing_payments payment
JOIN purser.billing_invoices invoice ON invoice.id = payment.invoice_id
WHERE payment.tx_id = sqlc.arg(transaction_id) AND payment.method = sqlc.arg(method)
ORDER BY payment.created_at DESC
LIMIT 1;

-- name: GetPendingBillingPaymentForInvoice :one
SELECT payment.id::text AS payment_id, payment.invoice_id::text AS invoice_id,
       invoice.tenant_id::text AS tenant_id, payment.amount::text AS amount,
       payment.currency, payment.status
FROM purser.billing_payments payment
JOIN purser.billing_invoices invoice ON invoice.id = payment.invoice_id
WHERE payment.invoice_id = sqlc.arg(invoice_id)::text::uuid
  AND payment.method = sqlc.arg(method) AND payment.status = 'pending' AND payment.tx_id IS NULL
ORDER BY payment.created_at DESC
LIMIT 1;

-- name: UpdateBillingPaymentProviderStatus :exec
-- A payment that becomes confirmed issues its receipt, which records the
-- invoice's tenant and the supplier as they are at confirmation.
UPDATE purser.billing_payments
SET status = sqlc.arg(status)::text, confirmed_at = sqlc.narg(confirmed_at),
    tx_id = COALESCE(NULLIF(tx_id, ''), sqlc.arg(transaction_id)), updated_at = NOW(),
    customer_snapshot = CASE
        WHEN sqlc.arg(status)::text = 'confirmed' AND status <> 'confirmed' THEN purser.billing_customer_snapshot((
            SELECT invoice.tenant_id FROM purser.billing_invoices invoice WHERE invoice.id = purser.billing_payments.invoice_id
        ))
        ELSE customer_snapshot
    END,
    supplier_snapshot = CASE
        WHEN sqlc.arg(status)::text = 'confirmed' AND status <> 'confirmed' THEN NULLIF(sqlc.arg(supplier_snapshot)::text, '')::jsonb
        ELSE supplier_snapshot
    END
WHERE id = sqlc.arg(payment_id)::text::uuid;

-- name: LockBillingPaymentStatus :one
SELECT payment.status
FROM purser.billing_payments payment
JOIN purser.billing_invoices invoice ON invoice.id = payment.invoice_id
WHERE payment.id = sqlc.arg(payment_id)::text::uuid
  AND invoice.tenant_id = sqlc.arg(tenant_id)::text::uuid
FOR UPDATE OF payment;

-- name: UpdateBillingPaymentAttemptProviderStatus :exec
UPDATE purser.billing_payment_attempts
SET status = sqlc.arg(status),
    provider_payment_id = COALESCE(provider_payment_id, NULLIF(sqlc.arg(provider_payment_id), '')),
    next_retry_at = NULL, updated_at = NOW()
WHERE payment_id = sqlc.arg(payment_id)::text::uuid AND provider = sqlc.arg(provider);

-- name: MarkFullySettledBillingInvoicePaid :execrows
-- Coverage is measured in the currency the invoice was presented in: the
-- original amounts of confirmed payments in that currency, net of reversals.
UPDATE purser.billing_invoices invoice
SET status = 'paid', paid_at = COALESCE(invoice.paid_at, sqlc.arg(paid_at)), updated_at = NOW()
WHERE invoice.id = sqlc.arg(invoice_id)::text::uuid
  AND invoice.status IN ('pending', 'overdue')
  AND (
      SELECT COALESCE(SUM(COALESCE(payment.original_amount_cents, ROUND(payment.amount * 100)::bigint)
                          - COALESCE(payment.reversed_amount_cents, 0)), 0)
      FROM purser.billing_payments payment
      WHERE payment.invoice_id = invoice.id
        AND payment.status = 'confirmed'
        AND COALESCE(payment.original_currency, UPPER(payment.currency))
            = COALESCE(invoice.presentment_currency, UPPER(invoice.currency))
  ) >= COALESCE(invoice.presentment_amount_cents, ROUND(invoice.amount * 100)::bigint);

-- name: GetMollieFirstPaymentIntentCurrency :one
-- The currency a Mollie first payment was created in. CreateFirstPayment
-- creates it in the tenant's presentment currency: the EUR base fee for an EUR
-- tenant, a zero-amount mandate payment otherwise.
SELECT currency::text AS currency
FROM purser.payment_provider_intents
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND provider = 'mollie'
  AND purpose = 'mollie_first_payment'
  AND provider_payment_id = sqlc.arg(provider_payment_id);

-- name: ResolveMollieFirstPaymentIntent :exec
-- Records the outcome of a Mollie first payment on its intent, which ends the
-- presentment-currency lock the open intent holds.
UPDATE purser.payment_provider_intents
SET status = sqlc.arg(status)::text,
    provider_mandate_id = COALESCE(sqlc.narg(mandate_id)::text, provider_mandate_id),
    succeeded_at = CASE WHEN sqlc.arg(status)::text = 'succeeded' THEN COALESCE(succeeded_at, NOW()) ELSE succeeded_at END,
    updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND provider = 'mollie'
  AND purpose = 'mollie_first_payment'
  AND provider_payment_id = sqlc.arg(provider_payment_id)
  AND status IN ('pending', 'provider_open');

-- name: UpsertMollieMandate :exec
INSERT INTO purser.mollie_mandates (
    tenant_id, mollie_customer_id, mollie_mandate_id,
    status, method, details, created_at, updated_at
) VALUES (
    sqlc.arg(tenant_id)::text::uuid, sqlc.arg(mollie_customer_id),
    sqlc.arg(mollie_mandate_id), sqlc.arg(status), sqlc.arg(method),
    sqlc.arg(details)::jsonb, sqlc.arg(created_at), NOW()
)
ON CONFLICT (mollie_mandate_id) DO UPDATE SET
    status = EXCLUDED.status, method = EXCLUDED.method,
    details = EXCLUDED.details, updated_at = NOW();

-- name: InsertPrepaidAdvanceRefundCreditNote :one
INSERT INTO purser.credit_notes(credit_note_number,tenant_id,source_document_type,source_document_id,
 reversal_reference_type,reversal_reference_id,amount_cents,currency,reason,evidence_json)
SELECT purser.next_billing_document_number('CN'),invoice.tenant_id,'invoice',invoice.id,
 'payment_reversal',sqlc.arg(reversal_id)::text,sqlc.arg(amount_cents)::bigint,sqlc.arg(currency)::text,
 'Prepaid advance refunded',jsonb_build_object('provider_reversal_id',sqlc.arg(provider_reversal_id)::text)
FROM purser.billing_invoices invoice
WHERE invoice.tenant_id=sqlc.arg(tenant_id)::text::uuid AND invoice.id=sqlc.arg(invoice_id)::text::uuid
 AND invoice.tax_status='ready' AND invoice.source_reference_type IN ('prepaid_topup','payment_reversal_returned')
RETURNING net_eur_cents::bigint AS net_eur_cents,vat_eur_cents::bigint AS vat_eur_cents,gross_eur_cents::bigint AS gross_eur_cents;

-- name: RevokePrepaidAdvanceFundingLot :execrows
UPDATE purser.prepaid_funding_lots
SET remaining_net_eur_cents=GREATEST(remaining_net_eur_cents-sqlc.arg(net_eur_cents)::bigint,0),
 remaining_vat_eur_cents=GREATEST(remaining_vat_eur_cents-sqlc.arg(vat_eur_cents)::bigint,0),
 revoked_net_eur_cents=revoked_net_eur_cents+sqlc.arg(net_eur_cents)::bigint,
 revoked_vat_eur_cents=revoked_vat_eur_cents+sqlc.arg(vat_eur_cents)::bigint
WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid AND source_document_id=sqlc.arg(invoice_id)::text::uuid;

-- name: RecordCardPaymentExcessReview :exec
-- Holds the part of a confirmed card payment its invoice did not need for an
-- operator to refund or credit. A redelivered confirmation leaves the review as
-- the operator left it.
INSERT INTO purser.crypto_accounting_anomalies (
    tenant_id, kind, network, reference_type, reference_id,
    amount_cents, currency, detail, evidence_json
) VALUES (
    sqlc.arg(tenant_id)::text::uuid, 'card_payment_excess', sqlc.arg(provider)::text,
    'billing_payment', sqlc.arg(payment_id)::text, sqlc.arg(excess_cents)::bigint,
    UPPER(sqlc.arg(currency)::text), sqlc.arg(detail)::text, sqlc.arg(evidence_json)::jsonb
)
ON CONFLICT (kind, reference_type, reference_id) DO NOTHING;

-- name: RecordProviderRefundFailedAnomaly :exec
-- Opens an operator anomaly for a provider refund that failed: the customer
-- did not get the money back, and Purser returned what the refund had booked
-- under its own id. A redelivered failure leaves the anomaly as the operator
-- left it.
INSERT INTO purser.crypto_accounting_anomalies (
    tenant_id, kind, network, reference_type, reference_id,
    amount_cents, currency, detail, evidence_json
) VALUES (
    sqlc.arg(tenant_id)::text::uuid, 'refund_failed', sqlc.arg(provider)::text,
    'payment_reversal', sqlc.arg(provider_reversal_id)::text, sqlc.arg(amount_cents)::bigint,
    UPPER(sqlc.arg(currency)::text), sqlc.arg(detail)::text, sqlc.arg(evidence_json)::jsonb
)
ON CONFLICT (kind, reference_type, reference_id) DO NOTHING;
