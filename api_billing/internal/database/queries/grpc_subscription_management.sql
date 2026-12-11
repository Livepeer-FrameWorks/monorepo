-- name: LockTenantSubscriptionForPromotion :one
SELECT id::text AS id, billing_model, tier_id::text AS tier_id, payment_method,
       stripe_subscription_id, mollie_subscription_id, billing_email, billing_name,
       COALESCE(billing_address, '{}'::jsonb) AS billing_address
FROM purser.tenant_subscriptions
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
FOR UPDATE;

-- name: GetPostpaidPromotionTier :one
SELECT id::text AS id, tier_level, tier_name, is_default_prepaid, is_active
FROM purser.billing_tiers
WHERE (
    sqlc.arg(has_requested_tier)::boolean
    AND id = sqlc.arg(requested_tier_id)::text::uuid
) OR (
    NOT sqlc.arg(has_requested_tier)::boolean
    AND is_default_postpaid = true AND is_active = true
)
ORDER BY CASE WHEN id = NULLIF(sqlc.arg(requested_tier_id)::text, '')::uuid THEN 0 ELSE 1 END, id
LIMIT 1;

-- name: PromotePrepaidTenantSubscription :one
UPDATE purser.tenant_subscriptions
SET billing_model = 'postpaid', tier_id = sqlc.arg(tier_id)::text::uuid,
    automatic_prepaid_usage = CASE WHEN (SELECT tier_name FROM purser.billing_tiers WHERE id=sqlc.arg(tier_id)::text::uuid)='free' THEN FALSE ELSE automatic_prepaid_usage END,
    status = 'active', updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid AND billing_model = 'prepaid'
RETURNING id::text AS id;

-- name: GetCanonicalPromotedSubscription :one
SELECT subscription.id::text AS subscription_id, subscription.billing_model,
       subscription.tier_id::text AS tier_id, tier.tier_level, tier.tier_name,
       COALESCE(balance.balance_cents, 0)::bigint AS balance_cents
FROM purser.tenant_subscriptions subscription
JOIN purser.billing_tiers tier ON tier.id = subscription.tier_id
LEFT JOIN purser.prepaid_balances balance
  ON balance.tenant_id = subscription.tenant_id
 AND balance.currency = sqlc.arg(currency)
WHERE subscription.tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: LockTenantSubscriptionForTierChange :one
SELECT subscription.tier_id::text AS tier_id, tier.tier_level,
       subscription.billing_model, subscription.billing_period_start,
       subscription.billing_period_end, subscription.stripe_current_period_end
FROM purser.tenant_subscriptions subscription
JOIN purser.billing_tiers tier ON tier.id = subscription.tier_id
WHERE subscription.tenant_id = sqlc.arg(tenant_id)::text::uuid
FOR UPDATE OF subscription;

-- name: GetTierForBillingChange :one
SELECT tier_level, tier_name, is_default_prepaid, is_active, COALESCE(is_enterprise, false)::boolean AS is_enterprise
FROM purser.billing_tiers
WHERE id = sqlc.arg(tier_id)::text::uuid;

-- name: GetPostpaidCollectionSetup :one
SELECT payment_method, stripe_subscription_id, mollie_subscription_id,
       billing_email, billing_name, COALESCE(billing_address, '{}'::jsonb) AS billing_address,
       ts.stripe_customer_id,
       EXISTS (
           SELECT 1 FROM purser.mollie_mandates mm
           WHERE mm.tenant_id = ts.tenant_id AND mm.status = 'valid'
       )::boolean AS has_valid_mollie_mandate,
       og.collection AS grant_collection,
       COALESCE(og.waive_usage, false)::boolean AS grant_waive_usage,
       COALESCE(og.base_price, target.base_price)::text AS effective_base_price
FROM purser.tenant_subscriptions ts
JOIN purser.billing_tiers target ON target.id = sqlc.arg(target_tier_id)::text::uuid
LEFT JOIN purser.subscription_operator_grants og
    ON og.subscription_id = ts.id AND (og.expires_at IS NULL OR og.expires_at > NOW())
WHERE ts.tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: GetOpenInvoiceBillingPeriod :one
SELECT period_start, period_end
FROM purser.billing_invoices
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND period_start IS NOT NULL AND period_end IS NOT NULL
  AND status IN ('draft', 'manual_review')
  AND period_end > sqlc.arg(now)
ORDER BY period_end ASC
LIMIT 1;

-- name: BackfillTenantBillingPeriod :exec
UPDATE purser.tenant_subscriptions
SET billing_period_start = COALESCE(billing_period_start, sqlc.arg(period_start)),
    billing_period_end = COALESCE(billing_period_end, sqlc.arg(period_end)),
    next_billing_date = COALESCE(next_billing_date, sqlc.arg(period_end)),
    updated_at = CASE
        WHEN billing_period_start IS NULL OR billing_period_end IS NULL OR next_billing_date IS NULL
        THEN NOW() ELSE updated_at
    END
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: ScheduleTenantTierDowngrade :exec
UPDATE purser.tenant_subscriptions
SET pending_tier_id = sqlc.arg(tier_id)::text::uuid,
    pending_effective_at = sqlc.arg(effective_at), pending_reason = 'downgrade',
    pending_provider_tier_id = NULL,
    billing_period_start = COALESCE(billing_period_start, sqlc.arg(period_start)),
    billing_period_end = COALESCE(billing_period_end, sqlc.arg(period_end)),
    next_billing_date = COALESCE(next_billing_date, sqlc.arg(period_end)),
    updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: LockTenantSubscriptionForOperatorAssignment :one
SELECT subscription.id::text AS subscription_id, subscription.tier_id::text AS tier_id,
       tier.tier_name, COALESCE(tier.tier_level, 0)::integer AS tier_level,
       subscription.billing_model, subscription.status,
       (subscription.pending_tier_id IS NOT NULL)::boolean AS has_pending_tier,
       subscription.billing_period_start, subscription.billing_period_end
FROM purser.tenant_subscriptions subscription
JOIN purser.billing_tiers tier ON tier.id = subscription.tier_id
WHERE subscription.tenant_id = sqlc.arg(tenant_id)::text::uuid
FOR UPDATE OF subscription;

-- name: GetTierByNameForOperatorAssignment :one
SELECT id::text AS id, tier_name, COALESCE(tier_level, 0)::integer AS tier_level,
       COALESCE(is_active, true)::boolean AS is_active,
       COALESCE(is_default_prepaid, false)::boolean AS is_default_prepaid
FROM purser.billing_tiers
WHERE tier_name = sqlc.arg(tier_name)
FOR SHARE;

-- name: GetFallbackTierForOperatorGrant :one
SELECT id::text AS id, tier_name, COALESCE(tier_level, 0)::integer AS tier_level,
       COALESCE(is_active, true)::boolean AS is_active,
       COALESCE(is_default_prepaid, false)::boolean AS is_default_prepaid
FROM purser.billing_tiers
WHERE tier_name = sqlc.arg(tier_name)
FOR NO KEY UPDATE;

-- name: AssignTenantSubscriptionTier :execrows
UPDATE purser.tenant_subscriptions
SET tier_id = sqlc.arg(tier_id)::text::uuid,
    automatic_prepaid_usage = CASE
        WHEN (SELECT tier_name FROM purser.billing_tiers WHERE id=sqlc.arg(tier_id)::text::uuid)='free' THEN FALSE
        WHEN sqlc.arg(billing_model)::text='prepaid' THEN TRUE
        ELSE automatic_prepaid_usage END,
    status = CASE
        WHEN billing_model = 'prepaid' AND sqlc.arg(billing_model)::text = 'postpaid' THEN 'active'
        ELSE status
    END,
    billing_model = sqlc.arg(billing_model)::text,
    pending_tier_id = NULL, pending_effective_at = NULL, pending_reason = NULL,
    updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: LockTenantSubscriptionForGrantExpiry :one
SELECT subscription.id::text AS subscription_id, subscription.tier_id::text AS tier_id,
       tier.tier_name, COALESCE(tier.tier_level, 0)::integer AS tier_level,
       subscription.billing_model, subscription.status,
       (subscription.pending_tier_id IS NOT NULL)::boolean AS has_pending_tier,
       subscription.billing_period_start, subscription.billing_period_end
FROM purser.tenant_subscriptions subscription
JOIN purser.billing_tiers tier ON tier.id = subscription.tier_id
WHERE subscription.tenant_id = sqlc.arg(tenant_id)::text::uuid
FOR UPDATE OF subscription SKIP LOCKED;

-- name: LockTenantPlanChoice :one
-- Locks the subscription row first, as LockChange does, so plan choices of one
-- tenant serialize.
SELECT plan_choice_version, COALESCE(plan_choice_request_id, '')::text AS plan_choice_request_id
FROM purser.tenant_subscriptions
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
FOR UPDATE;

-- name: RecordTenantPlanChoice :one
UPDATE purser.tenant_subscriptions
SET plan_choice_version = plan_choice_version + 1,
    plan_choice_request_id = NULLIF(sqlc.arg(request_id)::text, ''),
    updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
RETURNING plan_choice_version;
