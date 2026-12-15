-- name: GetClusterPricingConfig :one
SELECT id::text AS id, cluster_id, pricing_model,
       stripe_product_id, stripe_price_id_monthly, stripe_meter_event_name,
       COALESCE(base_price::text, '')::text AS base_price, currency,
       COALESCE(metered_rates, '{}'::jsonb) AS metered_rates,
       required_tier_level, allow_free_tier,
       COALESCE(default_quotas, '{}'::jsonb) AS default_quotas,
       COALESCE(created_at, TIMESTAMP 'epoch') AS created_at,
       COALESCE(updated_at, TIMESTAMP 'epoch') AS updated_at
FROM purser.cluster_pricing
WHERE cluster_id = sqlc.arg(cluster_id);

-- name: GetActiveTenantTierLevel :one
SELECT COALESCE(tier.tier_level, 0)::int AS tier_level
FROM purser.tenant_subscriptions subscription
JOIN purser.billing_tiers tier ON subscription.tier_id = tier.id
WHERE subscription.tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND subscription.status = 'active';

-- name: ListClusterPricingConfigs :many
SELECT id::text AS id, cluster_id, pricing_model,
       stripe_product_id, stripe_price_id_monthly, stripe_meter_event_name,
       COALESCE(base_price::text, '')::text AS base_price, currency,
       COALESCE(metered_rates, '{}'::jsonb) AS metered_rates,
       required_tier_level, allow_free_tier,
       COALESCE(default_quotas, '{}'::jsonb) AS default_quotas,
       COALESCE(created_at, TIMESTAMP 'epoch') AS created_at,
       COALESCE(updated_at, TIMESTAMP 'epoch') AS updated_at
FROM purser.cluster_pricing
WHERE NOT sqlc.arg(filter_clusters)::boolean
   OR cluster_id = ANY(sqlc.arg(cluster_ids)::text[])
ORDER BY created_at DESC
LIMIT sqlc.arg(result_limit);

-- name: UpsertStripeClusterCheckoutIntent :one
INSERT INTO purser.payment_provider_intents (
    tenant_id, provider, purpose, local_reference_type, local_reference_id,
    status, currency, idempotency_key
) VALUES (
    sqlc.arg(tenant_id)::text::uuid, 'stripe', 'cluster_subscription_checkout',
    'cluster', NULL, 'pending', sqlc.arg(currency), sqlc.arg(idempotency_key)
)
ON CONFLICT (provider, idempotency_key) DO UPDATE SET
    attempt_count = purser.payment_provider_intents.attempt_count + 1,
    updated_at = NOW()
RETURNING id::text AS id;

-- name: UpsertPendingClusterCheckoutSubscription :one
INSERT INTO purser.cluster_subscriptions (
    tenant_id, cluster_id, status, stripe_customer_id, checkout_session_id,
    intent_id, created_at, updated_at
) VALUES (
    sqlc.arg(tenant_id)::text::uuid, sqlc.arg(cluster_id), 'pending_payment',
    sqlc.arg(customer_id), sqlc.arg(session_id), sqlc.arg(intent_id)::text::uuid,
    NOW(), NOW()
)
ON CONFLICT (tenant_id, cluster_id) DO UPDATE SET
    status = EXCLUDED.status,
    stripe_customer_id = EXCLUDED.stripe_customer_id,
    checkout_session_id = EXCLUDED.checkout_session_id,
    intent_id = EXCLUDED.intent_id,
    updated_at = NOW()
WHERE purser.cluster_subscriptions.status NOT IN ('active', 'past_due', 'pending_cancellation')
RETURNING id::text AS id;

-- A subscription the tenant still holds for the cluster; a second checkout
-- would start a second Stripe subscription.
-- name: GetLiveClusterSubscriptionStatus :one
SELECT status
FROM purser.cluster_subscriptions
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND cluster_id = sqlc.arg(cluster_id)
  AND status IN ('active', 'past_due', 'pending_cancellation');

-- Records the Stripe monthly price a checkout found or created, only while
-- the cluster still has the price, currency and saved price ID the checkout
-- read.
-- name: RecordClusterStripeMonthlyPrice :execrows
UPDATE purser.cluster_pricing
SET stripe_product_id = sqlc.arg(product_id),
    stripe_price_id_monthly = sqlc.arg(price_id),
    updated_at = NOW()
WHERE cluster_id = sqlc.arg(cluster_id)
  AND COALESCE(base_price, 0) = sqlc.arg(base_price)::text::numeric
  AND COALESCE(currency, 'EUR') = sqlc.arg(currency)::text
  AND stripe_price_id_monthly IS NOT DISTINCT FROM sqlc.narg(read_price_id);

-- name: GetClusterStripeSubscriptionID :one
SELECT stripe_subscription_id
FROM purser.cluster_subscriptions
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND cluster_id = sqlc.arg(cluster_id);

-- name: UpdateCancelledClusterSubscription :exec
UPDATE purser.cluster_subscriptions
SET status = sqlc.arg(status)::varchar(50),
    stripe_subscription_status = sqlc.arg(stripe_status),
    stripe_current_period_end = sqlc.narg(period_end),
    cancelled_at = CASE WHEN sqlc.arg(status)::varchar(50) = 'cancelled' THEN NOW() ELSE cancelled_at END,
    updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND cluster_id = sqlc.arg(cluster_id);

-- name: GetMarketplaceOwnerApproval :one
SELECT status, payout_eligible
FROM purser.cluster_owners
WHERE tenant_id = sqlc.arg(owner_id)::text::uuid;

-- The whole row, locked, so an edit merges its fields into what is stored.
-- name: GetClusterPricingForUpdate :one
SELECT pricing_model,
       COALESCE(base_price::text, '')::text AS base_price,
       currency,
       COALESCE(metered_rates, '{}'::jsonb) AS metered_rates,
       required_tier_level, allow_free_tier,
       COALESCE(default_quotas, '{}'::jsonb) AS default_quotas,
       stripe_product_id, stripe_price_id_monthly, stripe_meter_event_name
FROM purser.cluster_pricing
WHERE cluster_id = sqlc.arg(cluster_id)
FOR UPDATE;

-- Adds a cluster's first pricing row. A row another edit added first is left
-- alone and affects no row; the caller then locks and merges into it.
-- name: InsertClusterPricingConfig :execrows
INSERT INTO purser.cluster_pricing (
    cluster_id, pricing_model, base_price, currency,
    required_tier_level, allow_free_tier, metered_rates, default_quotas,
    stripe_product_id, stripe_price_id_monthly, stripe_meter_event_name,
    updated_at
) VALUES (
    sqlc.arg(cluster_id), sqlc.arg(pricing_model), sqlc.narg(base_price)::text::numeric,
    sqlc.narg(currency), sqlc.narg(required_tier_level), sqlc.narg(allow_free_tier),
    sqlc.arg(metered_rates), sqlc.arg(default_quotas),
    sqlc.narg(stripe_product_id), sqlc.narg(stripe_price_id_monthly),
    sqlc.narg(stripe_meter_event_name), NOW()
)
ON CONFLICT (cluster_id) DO NOTHING;

-- Writes the merged row the caller read under lock.
-- name: UpdateClusterPricingConfig :exec
UPDATE purser.cluster_pricing
SET pricing_model = sqlc.arg(pricing_model),
    base_price = sqlc.narg(base_price)::text::numeric,
    currency = sqlc.narg(currency),
    required_tier_level = sqlc.narg(required_tier_level),
    allow_free_tier = sqlc.narg(allow_free_tier),
    metered_rates = sqlc.arg(metered_rates),
    default_quotas = sqlc.arg(default_quotas),
    stripe_product_id = sqlc.narg(stripe_product_id),
    stripe_price_id_monthly = sqlc.narg(stripe_price_id_monthly),
    stripe_meter_event_name = sqlc.narg(stripe_meter_event_name),
    updated_at = NOW()
WHERE cluster_id = sqlc.arg(cluster_id);

-- Operator report of every cluster's pricing with the currency changes its
-- history holds. A change that keeps the previous non-empty metered rates
-- rates the same numbers in the new currency.
-- name: ListClusterPricingDiagnoses :many
WITH versions AS (
    SELECT h.cluster_id, h.currency, h.metered_rates,
           LAG(h.currency) OVER w AS previous_currency,
           LAG(h.metered_rates) OVER w AS previous_rates
    FROM purser.cluster_pricing_history h
    WHERE NOT sqlc.arg(filter_cluster)::boolean OR h.cluster_id = sqlc.arg(cluster_id)::text
    WINDOW w AS (PARTITION BY h.cluster_id ORDER BY h.effective_from, h.recorded_at, h.version_id)
), changes AS (
    SELECT cluster_id,
           COUNT(*)::int AS currency_changes,
           COUNT(*) FILTER (
               WHERE previous_rates IS NOT NULL
                 AND previous_rates <> '{}'::jsonb
                 AND previous_rates = metered_rates
           )::int AS currency_changes_keeping_rates
    FROM versions
    WHERE previous_currency IS NOT NULL AND previous_currency <> currency
    GROUP BY cluster_id
)
SELECT cp.cluster_id, cp.pricing_model,
       COALESCE(cp.base_price::text, '')::text AS base_price,
       COALESCE(cp.currency, '')::text AS currency,
       COALESCE(cp.metered_rates, '{}'::jsonb) AS metered_rates,
       COALESCE(cp.stripe_price_id_monthly, '')::text AS stripe_price_id_monthly,
       COALESCE(changes.currency_changes, 0)::int AS currency_changes,
       COALESCE(changes.currency_changes_keeping_rates, 0)::int AS currency_changes_keeping_rates
FROM purser.cluster_pricing cp
LEFT JOIN changes ON changes.cluster_id = cp.cluster_id
WHERE NOT sqlc.arg(filter_cluster)::boolean OR cp.cluster_id = sqlc.arg(cluster_id)::text
ORDER BY cp.cluster_id
LIMIT sqlc.arg(result_limit);

-- name: CountMarketplaceClusterPricings :one
SELECT COUNT(*)
FROM purser.cluster_pricing
WHERE required_tier_level <= sqlc.arg(tier_level)::int;

-- name: ListMarketplaceClusterPricingPage :many
SELECT cluster_id, pricing_model, COALESCE(base_price::text, '')::text AS base_price, currency,
       required_tier_level, COALESCE(created_at, TIMESTAMP 'epoch') AS created_at
FROM purser.cluster_pricing
WHERE required_tier_level <= sqlc.arg(tier_level)::int
  AND (
      NOT sqlc.arg(has_cursor)::boolean
      OR (sqlc.arg(backward)::boolean AND created_at >= sqlc.narg(cursor_at)::timestamp
          AND (created_at > sqlc.narg(cursor_at)::timestamp OR cluster_id > sqlc.arg(cursor_id)::text))
      OR (NOT sqlc.arg(backward)::boolean AND created_at <= sqlc.narg(cursor_at)::timestamp
          AND (created_at < sqlc.narg(cursor_at)::timestamp OR cluster_id < sqlc.arg(cursor_id)::text))
  )
ORDER BY
    CASE WHEN sqlc.arg(backward)::boolean THEN created_at END ASC,
    CASE WHEN sqlc.arg(backward)::boolean THEN cluster_id END ASC,
    CASE WHEN NOT sqlc.arg(backward)::boolean THEN created_at END DESC,
    CASE WHEN NOT sqlc.arg(backward)::boolean THEN cluster_id END DESC
LIMIT sqlc.arg(result_limit);

-- name: ListBilledClusterSubscriptions :many
-- Every cluster subscription Purser bills, across tenants, oldest first, for
-- the operator check against Quartermaster access.
SELECT tenant_id::text AS tenant_id, cluster_id, status,
       COALESCE(stripe_subscription_id, '')::text AS stripe_subscription_id,
       COALESCE(activated_at, created_at, NOW())::timestamptz AS activated_at,
       COALESCE(updated_at, created_at, NOW())::timestamptz AS updated_at
FROM purser.cluster_subscriptions
WHERE status IN ('active', 'past_due')
ORDER BY tenant_id, cluster_id
LIMIT sqlc.arg(result_limit);
