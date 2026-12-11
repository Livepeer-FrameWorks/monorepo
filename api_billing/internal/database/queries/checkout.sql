-- name: MarkStripeIntentSucceededBySession :exec
UPDATE purser.payment_provider_intents
SET provider_subscription_id = COALESCE(provider_subscription_id, NULLIF(sqlc.arg(subscription_id)::text, '')),
    status = 'succeeded', succeeded_at = COALESCE(succeeded_at, NOW()), updated_at = NOW()
WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid AND provider = 'stripe' AND provider_session_id = sqlc.arg(session_id)::text;

-- name: ActivateTenantSubscriptionFromStripe :execrows
UPDATE purser.tenant_subscriptions
SET stripe_customer_id = COALESCE(NULLIF(sqlc.arg(customer_id)::text, ''), stripe_customer_id),
    stripe_subscription_id = COALESCE(NULLIF(sqlc.arg(subscription_id)::text, ''), stripe_subscription_id),
    stripe_subscription_status = 'active', status = 'active', billing_model = 'postpaid',
    free_fallback_provider_stopping = FALSE, free_fallback_wait_since = NULL, free_fallback_provider_ended_at = NULL,
    free_fallback_at = NULL, free_fallback_reason = NULL, free_fallback_notified_at = NULL, free_fallback_moved_at = NULL,
    tier_id = COALESCE(
        NULLIF(sqlc.arg(tier_id)::text, '')::uuid,
        CASE WHEN pending_reason = 'stripe_checkout' THEN pending_tier_id END,
        tier_id
    ),
    payment_method = 'stripe',
    pending_tier_id = CASE
        WHEN pending_reason = 'stripe_checkout'
         AND (NULLIF(sqlc.arg(tier_id)::text, '') IS NULL OR pending_tier_id = NULLIF(sqlc.arg(tier_id)::text, '')::uuid)
        THEN NULL ELSE pending_tier_id END,
    pending_effective_at = CASE
        WHEN pending_reason = 'stripe_checkout'
         AND (NULLIF(sqlc.arg(tier_id)::text, '') IS NULL OR pending_tier_id = NULLIF(sqlc.arg(tier_id)::text, '')::uuid)
        THEN NULL ELSE pending_effective_at END,
    pending_reason = CASE
        WHEN pending_reason = 'stripe_checkout'
         AND (NULLIF(sqlc.arg(tier_id)::text, '') IS NULL OR pending_tier_id = NULLIF(sqlc.arg(tier_id)::text, '')::uuid)
        THEN NULL ELSE pending_reason END,
    pending_intent_id = CASE
        WHEN pending_reason = 'stripe_checkout'
         AND (NULLIF(sqlc.arg(tier_id)::text, '') IS NULL OR pending_tier_id = NULLIF(sqlc.arg(tier_id)::text, '')::uuid)
        THEN NULL ELSE pending_intent_id END,
    stripe_current_period_end = CASE WHEN sqlc.narg(period_end)::timestamptz IS NULL THEN stripe_current_period_end WHEN sqlc.narg(period_end)::timestamptz IS NOT NULL AND (billing_period_start IS NULL OR sqlc.narg(period_start)::timestamp >= billing_period_start) THEN sqlc.narg(period_end)::timestamptz WHEN billing_period_start IS NULL OR sqlc.narg(period_end)::timestamp > billing_period_start THEN GREATEST(sqlc.narg(period_end)::timestamptz, stripe_current_period_end) ELSE stripe_current_period_end END,
    billing_period_start = CASE WHEN (stripe_subscription_id = NULLIF(sqlc.arg(subscription_id)::text, '') AND (free_fallback_at IS NOT NULL OR billing_period_start <= free_fallback_unbilled_through AT TIME ZONE 'UTC')) THEN billing_period_start ELSE GREATEST(sqlc.narg(period_start)::timestamp, billing_period_start) END,
    billing_period_end = CASE WHEN (stripe_subscription_id = NULLIF(sqlc.arg(subscription_id)::text, '') AND (free_fallback_at IS NOT NULL OR billing_period_start <= free_fallback_unbilled_through AT TIME ZONE 'UTC')) THEN billing_period_end ELSE CASE WHEN sqlc.narg(period_end)::timestamptz IS NOT NULL AND (billing_period_start IS NULL OR sqlc.narg(period_start)::timestamp >= billing_period_start) THEN sqlc.narg(period_end)::timestamp WHEN billing_period_start IS NULL OR sqlc.narg(period_end)::timestamp > billing_period_start THEN GREATEST(sqlc.narg(period_end)::timestamp, billing_period_end) ELSE billing_period_end END END,
    next_billing_date = CASE WHEN (stripe_subscription_id = NULLIF(sqlc.arg(subscription_id)::text, '') AND (free_fallback_at IS NOT NULL OR billing_period_start <= free_fallback_unbilled_through AT TIME ZONE 'UTC')) THEN next_billing_date ELSE CASE WHEN sqlc.narg(period_end)::timestamptz IS NOT NULL AND (billing_period_start IS NULL OR sqlc.narg(period_start)::timestamp >= billing_period_start) THEN sqlc.narg(period_end)::timestamp WHEN billing_period_start IS NULL OR sqlc.narg(period_end)::timestamp > billing_period_start THEN GREATEST(sqlc.narg(period_end)::timestamp, next_billing_date) ELSE next_billing_date END END,
    free_fallback_unbilled_through = CASE WHEN stripe_subscription_id = NULLIF(sqlc.arg(subscription_id)::text, '') THEN CASE WHEN (free_fallback_at IS NOT NULL OR billing_period_start <= free_fallback_unbilled_through AT TIME ZONE 'UTC') THEN GREATEST(free_fallback_unbilled_through, sqlc.narg(period_start)::timestamptz - INTERVAL '1 microsecond') ELSE free_fallback_unbilled_through END ELSE NULL END,
    updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: StageTenantSubscriptionPendingStripe :exec
-- An unpaid attempt must not replace an established subscription's identity or status.
-- Its prospective subscription lives on the provider intent until activation.
UPDATE purser.tenant_subscriptions
SET stripe_customer_id=COALESCE(NULLIF(sqlc.arg(customer_id)::text,''),stripe_customer_id),updated_at=NOW()
WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid;

-- name: ResolveClusterSubscriptionByStripeID :one
SELECT tenant_id::text AS tenant_id, cluster_id,
       COALESCE(stripe_customer_id, '')::text AS stripe_customer_id
FROM purser.cluster_subscriptions
WHERE stripe_subscription_id = sqlc.arg(subscription_id)::text;

-- name: GetClusterSubscriptionStatus :one
SELECT status
FROM purser.cluster_subscriptions
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid AND cluster_id = sqlc.arg(cluster_id);

-- name: UpsertActiveStripeClusterSubscription :exec
INSERT INTO purser.cluster_subscriptions (
    tenant_id, cluster_id, status, stripe_customer_id, stripe_subscription_id,
    stripe_subscription_status, checkout_session_id, intent_id, created_at, updated_at
) VALUES (
    sqlc.arg(tenant_id)::text::uuid, sqlc.arg(cluster_id), 'active',
    NULLIF(sqlc.arg(customer_id)::text, ''), NULLIF(sqlc.arg(subscription_id)::text, ''),
    'active', NULLIF(sqlc.arg(session_id)::text, ''),
    (SELECT id FROM purser.payment_provider_intents
     WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
       AND provider = 'stripe' AND provider_session_id = sqlc.arg(session_id)::text LIMIT 1),
    NOW(), NOW()
)
ON CONFLICT (tenant_id, cluster_id) DO UPDATE SET
    status = 'active',
    stripe_customer_id = COALESCE(EXCLUDED.stripe_customer_id, purser.cluster_subscriptions.stripe_customer_id),
    stripe_subscription_id = COALESCE(EXCLUDED.stripe_subscription_id, purser.cluster_subscriptions.stripe_subscription_id),
    stripe_subscription_status = 'active',
    checkout_session_id = COALESCE(EXCLUDED.checkout_session_id, purser.cluster_subscriptions.checkout_session_id),
    intent_id = COALESCE(purser.cluster_subscriptions.intent_id, EXCLUDED.intent_id),
    updated_at = NOW();

-- name: MarkStripeClusterIntentSucceeded :exec
UPDATE purser.payment_provider_intents
SET provider_subscription_id = COALESCE(provider_subscription_id, NULLIF(sqlc.arg(subscription_id)::text, '')),
    status = 'succeeded', succeeded_at = COALESCE(succeeded_at, NOW()), updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid AND provider = 'stripe'
  AND (provider_session_id = NULLIF(sqlc.arg(session_id)::text, '')
       OR provider_subscription_id = NULLIF(sqlc.arg(subscription_id)::text, ''));

-- name: UpsertPendingStripeClusterSubscription :exec
INSERT INTO purser.cluster_subscriptions (
    tenant_id, cluster_id, status, stripe_customer_id, stripe_subscription_id,
    stripe_subscription_status, checkout_session_id, intent_id, created_at, updated_at
) VALUES (
    sqlc.arg(tenant_id)::text::uuid, sqlc.arg(cluster_id), 'pending_payment',
    NULLIF(sqlc.arg(customer_id)::text, ''), NULLIF(sqlc.arg(subscription_id)::text, ''),
    'incomplete', NULLIF(sqlc.arg(session_id)::text, ''),
    (SELECT id FROM purser.payment_provider_intents
     WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
       AND provider = 'stripe' AND provider_session_id = sqlc.arg(session_id)::text LIMIT 1),
    NOW(), NOW()
)
ON CONFLICT (tenant_id, cluster_id) DO UPDATE SET
    stripe_customer_id = COALESCE(EXCLUDED.stripe_customer_id, purser.cluster_subscriptions.stripe_customer_id),
    stripe_subscription_id = COALESCE(EXCLUDED.stripe_subscription_id, purser.cluster_subscriptions.stripe_subscription_id),
    stripe_subscription_status = CASE
        WHEN purser.cluster_subscriptions.status = 'active'
        THEN purser.cluster_subscriptions.stripe_subscription_status ELSE 'incomplete' END,
    checkout_session_id = COALESCE(EXCLUDED.checkout_session_id, purser.cluster_subscriptions.checkout_session_id),
    intent_id = COALESCE(purser.cluster_subscriptions.intent_id, EXCLUDED.intent_id),
    updated_at = NOW();

-- name: ExpireStripeIntentBySubscription :exec
UPDATE purser.payment_provider_intents
SET status = 'expired', updated_at = NOW()
WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid AND provider = 'stripe' AND provider_subscription_id = sqlc.arg(subscription_id)::text
  AND status NOT IN ('succeeded', 'cancelled', 'expired', 'terminal_failed');

-- name: ClearTenantStripeCheckoutPending :exec
UPDATE purser.tenant_subscriptions
SET pending_tier_id = NULL, pending_effective_at = NULL,
    pending_reason = NULL, pending_intent_id = NULL, updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid AND pending_reason = 'stripe_checkout'
 AND pending_intent_id IN(SELECT id FROM purser.payment_provider_intents
 WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid AND provider='stripe'
 AND (provider_session_id=NULLIF(sqlc.arg(session_id)::text,'')
 OR provider_subscription_id=NULLIF(sqlc.arg(subscription_id)::text,'')));

-- name: MarkPendingTopupTerminal :exec
UPDATE purser.pending_topups
SET status = sqlc.arg(status), updated_at = NOW()
WHERE id = sqlc.arg(topup_id)::text::uuid AND status = 'pending';

-- name: LinkStripeIntentSubscription :exec
UPDATE purser.payment_provider_intents
SET provider_subscription_id = COALESCE(provider_subscription_id, sqlc.arg(subscription_id)::text), updated_at = NOW()
WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid AND provider = 'stripe' AND provider_session_id = sqlc.arg(session_id)::text;

-- name: ExpireStripeIntentBySession :exec
UPDATE purser.payment_provider_intents
SET status = 'expired', updated_at = NOW()
WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid AND provider = 'stripe' AND provider_session_id = sqlc.arg(session_id)::text
  AND status NOT IN ('succeeded', 'cancelled', 'expired', 'terminal_failed');

-- name: ClearStagedStripeClusterSubscription :exec
UPDATE purser.cluster_subscriptions
SET status = 'cancelled', stripe_subscription_status = 'incomplete_expired', updated_at = NOW()
WHERE status = 'pending_payment'
  AND (checkout_session_id = NULLIF(sqlc.arg(session_id)::text, '')
       OR stripe_subscription_id = NULLIF(sqlc.arg(subscription_id)::text, ''));

-- name: AttachStripeIntentToInvoicePayment :execrows
-- A failed payment of the same checkout takes the ID too: a confirmation that
-- arrives after Purser failed it is still recorded against it.
UPDATE purser.billing_payments payment
SET tx_id = sqlc.arg(payment_intent_id)::text, updated_at = NOW()
FROM purser.billing_invoices invoice
WHERE payment.invoice_id = invoice.id
  AND payment.invoice_id = sqlc.arg(invoice_id)::text::uuid
  AND invoice.tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND payment.method = 'card' AND payment.status IN ('pending', 'failed')
  AND payment.tx_id IN (sqlc.arg(session_id)::text, sqlc.arg(payment_intent_id)::text);

-- name: LockPendingTopupForCheckout :one
SELECT net_eur_cents,vat_eur_cents,gross_eur_cents,COALESCE(tax_assessment,'{}'::jsonb)::jsonb AS tax_assessment,tax_document_id,status, tenant_id::text AS tenant_id, provider, amount_cents, currency,
       checkout_id, provider_payment_id, refunded_amount_cents,
       COALESCE(original_amount_cents, 0)::bigint AS original_amount_cents,
       COALESCE(original_currency, '')::text AS original_currency,
       COALESCE(eur_amount_cents, 0)::bigint AS eur_amount_cents,
       COALESCE(fx_units_per_eur::text, '')::text AS fx_units_per_eur,
       COALESCE(fx_source, '')::text AS fx_source,
       COALESCE(fx_reference_date, DATE '1970-01-01')::date AS fx_reference_date
FROM purser.pending_topups
WHERE id = sqlc.arg(topup_id)::text::uuid
FOR UPDATE;

-- name: AttachProviderPaymentToPendingTopup :execrows
UPDATE purser.pending_topups
SET provider_payment_id = COALESCE(provider_payment_id, NULLIF(sqlc.arg(provider_payment_id)::text, '')),
    checkout_id = COALESCE(checkout_id, NULLIF(sqlc.arg(session_id)::text, '')), updated_at = NOW()
WHERE id = sqlc.arg(topup_id)::text::uuid
  AND status = 'pending'
  AND tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND provider = sqlc.arg(provider)::text
  AND amount_cents = sqlc.arg(amount_cents)::bigint
  AND UPPER(currency) = UPPER(sqlc.arg(currency)::text)
  AND (checkout_id IS NULL OR checkout_id = NULLIF(sqlc.arg(session_id)::text, ''))
  AND (provider_payment_id IS NULL OR provider_payment_id = NULLIF(sqlc.arg(provider_payment_id)::text, ''));

-- name: HoldPendingTopupForOperatorReview :exec
-- A settled top-up that cannot be credited stays pending with a needs_review
-- reversal row, so an operator resolves the paid amount (refund or converted
-- credit) instead of the ledger absorbing it.
INSERT INTO purser.payment_reversals (
    tenant_id, pending_topup_id, provider, reversal_type, provider_reversal_id,
    provider_charge_id, amount_cents, currency, status, reason,
    operator_review_required, actor_kind, evidence_ref,
    original_amount_cents, original_currency, eur_amount_cents,
    fx_units_per_eur, fx_source, fx_reference_date
) VALUES (
    sqlc.arg(tenant_id)::text::uuid, sqlc.arg(topup_id)::text::uuid, sqlc.arg(provider),
    'manual', sqlc.arg(review_key), NULLIF(sqlc.arg(provider_payment_id)::text, ''),
    sqlc.arg(amount_cents)::bigint, sqlc.arg(currency)::text, 'needs_review', sqlc.arg(reason),
    TRUE, 'webhook', sqlc.arg(evidence_ref),
    CASE WHEN sqlc.narg(fx_source)::text IS NULL THEN NULL ELSE sqlc.arg(amount_cents)::bigint END,
    CASE WHEN sqlc.narg(fx_source)::text IS NULL THEN NULL ELSE sqlc.arg(currency)::text END,
    sqlc.narg(eur_amount_cents)::bigint,
    sqlc.narg(fx_units_per_eur)::text::numeric, sqlc.narg(fx_source)::text,
    sqlc.narg(fx_reference_date)::date
)
ON CONFLICT (provider, provider_reversal_id) DO NOTHING;

-- name: CompletePendingTopup :exec
UPDATE purser.pending_topups
SET status = 'completed', completed_at = sqlc.arg(completed_at),
    balance_transaction_id = sqlc.arg(balance_transaction_id)::text::uuid, updated_at = NOW()
WHERE id = sqlc.arg(topup_id)::text::uuid;

-- name: CompletePendingTopupProviderIntent :exec
UPDATE purser.payment_provider_intents intent
SET provider_payment_id = COALESCE(intent.provider_payment_id, NULLIF(sqlc.arg(provider_payment_id)::text, '')),
    provider_session_id = COALESCE(intent.provider_session_id, NULLIF(sqlc.arg(session_id)::text, '')),
    status = 'succeeded', succeeded_at = COALESCE(intent.succeeded_at, sqlc.arg(completed_at)), updated_at = NOW()
FROM purser.pending_topups topup
WHERE topup.intent_id = intent.id AND topup.id = sqlc.arg(topup_id)::text::uuid;

-- name: GetPendingClusterCheckout :one
-- A monthly cluster checkout that has not activated: its session may still be
-- open, or its first payment may still be settling.
SELECT COALESCE(intent_id::text, '')::text AS intent_id,
       COALESCE(checkout_session_id, '')::text AS session_id,
       COALESCE(stripe_customer_id, '')::text AS customer_id
FROM purser.cluster_subscriptions
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND cluster_id = sqlc.arg(cluster_id)
  AND status = 'pending_payment';

-- name: WithdrawPendingClusterCheckout :execrows
UPDATE purser.cluster_subscriptions
SET status = 'cancelled',
    stripe_subscription_status = CASE WHEN stripe_subscription_id IS NULL THEN 'incomplete_expired' ELSE 'canceled' END,
    cancelled_at = NOW(),
    updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND cluster_id = sqlc.arg(cluster_id)
  AND status = 'pending_payment'
  AND COALESCE(intent_id::text, '') = sqlc.arg(intent_id)::text;

-- name: CancelClusterCheckoutIntent :exec
UPDATE purser.payment_provider_intents
SET status = 'cancelled', updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND id = NULLIF(sqlc.arg(intent_id)::text, '')::uuid
  AND status NOT IN ('succeeded', 'cancelled', 'expired', 'terminal_failed');

-- name: IsWithdrawnClusterCheckout :one
-- True when the customer unsubscribed while this checkout was pending, so a
-- late provider callback for it must not activate the cluster.
SELECT EXISTS (
    SELECT 1
    FROM purser.cluster_subscriptions cs
    JOIN purser.payment_provider_intents i ON i.id = cs.intent_id AND i.tenant_id = cs.tenant_id
    WHERE cs.tenant_id = sqlc.arg(tenant_id)::text::uuid
      AND cs.cluster_id = sqlc.arg(cluster_id)
      AND cs.status = 'cancelled'
      AND i.status = 'cancelled'
      AND (i.provider_session_id = NULLIF(sqlc.arg(session_id)::text, '')
           OR i.provider_subscription_id = NULLIF(sqlc.arg(subscription_id)::text, '')
           OR cs.stripe_subscription_id = NULLIF(sqlc.arg(subscription_id)::text, ''))
)::boolean AS withdrawn;
