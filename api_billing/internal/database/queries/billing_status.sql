-- name: GetTenantAdmissionStatus :one
-- grant_expires_at bounds admission only for a grant that recorded its assigned
-- tier, which the expiry sweep must restore. A row without that assignment has
-- nothing to restore once expired: collection readiness alone decides, and the
-- sweep closing it cannot hold admission.
SELECT
    ts.billing_model,
    CASE WHEN EXISTS (SELECT 1 FROM purser.tenant_billing_closures closure WHERE closure.tenant_id = ts.tenant_id) THEN 'suspended' ELSE ts.status END::text AS subscription_status,
    pb.balance_cents,
    reservations.reserved_balance_cents,
    ts.payment_method,
    ts.stripe_subscription_id,
    ts.mollie_subscription_id,
    bt.tier_name,
    COALESCE(bt.tier_level, 0)::integer AS tier_level,
    ts.stripe_customer_id,
    EXISTS (
        SELECT 1 FROM purser.mollie_mandates mm
        WHERE mm.tenant_id = ts.tenant_id AND mm.status = 'valid'
    )::boolean AS has_valid_mollie_mandate,
    og.collection AS grant_collection,
    COALESCE(og.waive_usage, false)::boolean AS grant_waive_usage,
    COALESCE(og.base_price, bt.base_price)::text AS effective_base_price,
    (SELECT grant_deadline.expires_at FROM purser.subscription_operator_grants grant_deadline
     WHERE grant_deadline.subscription_id = ts.id
       AND (grant_deadline.assigned_tier_id IS NOT NULL OR grant_deadline.expires_at > NOW())) AS grant_expires_at,
    pb.grace_ends_at, COALESCE(pb.grace_credit_cents,0)::bigint AS grace_credit_cents, pb.free_recovery_until,
    -- The verification row decides, an operator unverify included; a tenant
    -- without one reads the payment evidence the classification verifies by.
    COALESCE(
        (SELECT tv.status = 'verified' FROM purser.tenant_verifications tv WHERE tv.tenant_id = ts.tenant_id),
        purser.tenant_verification_evidence(ts.tenant_id) <> ''
    )::boolean AS account_verified
FROM purser.tenant_subscriptions ts
JOIN purser.billing_tiers bt ON bt.id = ts.tier_id
LEFT JOIN purser.subscription_operator_grants og
    ON og.subscription_id = ts.id AND (og.expires_at IS NULL OR og.expires_at > NOW())
LEFT JOIN purser.prepaid_balances pb
    ON pb.tenant_id = ts.tenant_id AND pb.currency = sqlc.arg(currency)
LEFT JOIN LATERAL (
    SELECT CEIL(COALESCE(SUM(reserved_amount_micro), 0)::numeric / 10000)::bigint
        AS reserved_balance_cents
    FROM purser.usage_reservations
    WHERE tenant_id = ts.tenant_id
      AND currency = sqlc.arg(currency)::bpchar
      AND updated_at >= NOW() - INTERVAL '3 minutes'
) reservations ON TRUE
WHERE ts.tenant_id = sqlc.arg(tenant_id)::text::uuid AND ts.status != 'cancelled'
ORDER BY ts.created_at DESC
LIMIT 1;

-- name: ReadTenantVerificationEvidence :one
SELECT purser.tenant_verification_evidence(sqlc.arg(tenant_id)::uuid)::text AS evidence;

-- name: GetTenantBillingStatus :one
-- grant_expires_at follows GetTenantAdmissionStatus.
SELECT
    ts.billing_model,
    CASE WHEN EXISTS (SELECT 1 FROM purser.tenant_billing_closures closure WHERE closure.tenant_id = ts.tenant_id) THEN 'suspended' ELSE ts.status END::text AS subscription_status,
    pb.balance_cents,
    reservations.reserved_balance_cents,
    COALESCE(te.value::text, '')::text AS retention_value,
    COALESCE(dvr.entitlements::text, '')::text AS dvr_entitlements,
    ts.tier_id::text AS tier_id,
    ts.billing_period_start,
    ts.billing_period_end,
    COALESCE(slg.value::text, '')::text AS storage_limit_value,
    COALESCE(caps.entitlements::text, '')::text AS resource_limits,
    ts.payment_method,
    ts.stripe_subscription_id,
    ts.mollie_subscription_id,
    bt.tier_name,
    ts.stripe_customer_id,
    EXISTS (
        SELECT 1 FROM purser.mollie_mandates mm
        WHERE mm.tenant_id = ts.tenant_id AND mm.status = 'valid'
    )::boolean AS has_valid_mollie_mandate,
    og.collection AS grant_collection,
    COALESCE(og.waive_usage, false)::boolean AS grant_waive_usage,
    COALESCE(og.base_price, bt.base_price)::text AS effective_base_price,
    (SELECT grant_deadline.expires_at FROM purser.subscription_operator_grants grant_deadline
     WHERE grant_deadline.subscription_id = ts.id
       AND (grant_deadline.assigned_tier_id IS NOT NULL OR grant_deadline.expires_at > NOW())) AS grant_expires_at,
    pb.grace_ends_at, COALESCE(pb.grace_credit_cents,0)::bigint AS grace_credit_cents, pb.free_recovery_until,
    -- The verification row decides, an operator unverify included; a tenant
    -- without one reads the payment evidence the classification verifies by.
    COALESCE(
        (SELECT tv.status = 'verified' FROM purser.tenant_verifications tv WHERE tv.tenant_id = ts.tenant_id),
        purser.tenant_verification_evidence(ts.tenant_id) <> ''
    )::boolean AS account_verified
FROM purser.tenant_subscriptions ts
JOIN purser.billing_tiers bt ON bt.id = ts.tier_id
LEFT JOIN purser.subscription_operator_grants og
    ON og.subscription_id = ts.id AND (og.expires_at IS NULL OR og.expires_at > NOW())
LEFT JOIN purser.prepaid_balances pb
    ON pb.tenant_id = ts.tenant_id AND pb.currency = sqlc.arg(currency)
LEFT JOIN LATERAL (
    SELECT CEIL(COALESCE(SUM(reserved_amount_micro), 0)::numeric / 10000)::bigint
        AS reserved_balance_cents
    FROM purser.usage_reservations
    WHERE tenant_id = ts.tenant_id
      AND currency = sqlc.arg(currency)::bpchar
      AND updated_at >= NOW() - INTERVAL '3 minutes'
) reservations ON TRUE
LEFT JOIN LATERAL (
    SELECT value FROM (
        SELECT value, 1 AS priority FROM purser.subscription_entitlement_overrides
        WHERE subscription_id = ts.id AND key = 'recording_retention_days'
        UNION ALL
        SELECT value, 2 AS priority FROM purser.tier_entitlements
        WHERE tier_id = ts.tier_id AND key = 'recording_retention_days'
    ) src
    ORDER BY priority
    LIMIT 1
) te ON TRUE
LEFT JOIN LATERAL (
    SELECT jsonb_object_agg(key, value) AS entitlements
    FROM (
        SELECT DISTINCT ON (key) key, value
        FROM (
            SELECT key, value, 1 AS priority
            FROM purser.subscription_entitlement_overrides
            WHERE subscription_id = ts.id AND key = ANY(sqlc.arg(dvr_keys)::text[])
            UNION ALL
            SELECT key, value, 2 AS priority
            FROM purser.tier_entitlements
            WHERE tier_id = ts.tier_id AND key = ANY(sqlc.arg(dvr_keys)::text[])
        ) all_entitlements
        ORDER BY key, priority
    ) merged
) dvr ON TRUE
LEFT JOIN LATERAL (
    SELECT value FROM (
        SELECT value, 1 AS priority FROM purser.subscription_entitlement_overrides
        WHERE subscription_id = ts.id AND key = 'storage_limit_gb'
        UNION ALL
        SELECT value, 2 AS priority FROM purser.tier_entitlements
        WHERE tier_id = ts.tier_id AND key = 'storage_limit_gb'
    ) src
    ORDER BY priority
    LIMIT 1
) slg ON TRUE
LEFT JOIN LATERAL (
    SELECT jsonb_object_agg(key, value) AS entitlements
    FROM (
        SELECT DISTINCT ON (key) key, value
        FROM (
            SELECT key, value, 1 AS priority
            FROM purser.subscription_entitlement_overrides
            WHERE subscription_id = ts.id AND key = ANY(sqlc.arg(resource_keys)::text[])
            UNION ALL
            SELECT key, value, 2 AS priority
            FROM purser.tier_entitlements
            WHERE tier_id = ts.tier_id AND key = ANY(sqlc.arg(resource_keys)::text[])
        ) all_entitlements
        ORDER BY key, priority
    ) merged
) caps ON TRUE
WHERE ts.tenant_id = sqlc.arg(tenant_id)::text::uuid AND ts.status != 'cancelled'
ORDER BY ts.created_at DESC
LIMIT 1;

-- name: GetTenantBillingLifecycle :one
-- The plan lifecycle a tenant sees on its billing page: the base fee after any
-- grant in force, the scheduled move to Free, and how far a staged downgrade
-- has progressed. A provider stop that started or finished makes a downgrade final.
SELECT
    COALESCE(og.base_price, bt.base_price)::text AS effective_base_price,
    ts.free_fallback_at,
    COALESCE(ts.free_fallback_reason, '')::text AS free_fallback_reason,
    (ts.free_fallback_moved_at IS NOT NULL)::boolean AS free_fallback_moved,
    (ts.free_fallback_provider_ended_at IS NOT NULL)::boolean AS provider_cancelled,
    (ts.free_fallback_provider_stopping OR ts.free_fallback_provider_ended_at IS NOT NULL)::boolean AS provider_stop_started,
    COALESCE(ts.pending_reason, '')::text AS pending_reason,
    ts.pending_effective_at,
    COALESCE(pending.display_name, '')::text AS pending_tier_display_name,
    COALESCE(fallback.display_name, '')::text AS fallback_tier_display_name,
    -- ChangeBillingTier stages a downgrade for this time.
    COALESCE(ts.stripe_current_period_end, ts.billing_period_end::timestamptz) AS downgrade_effective_at,
    -- A move to Free has a provider subscription to stop only while one exists.
    (COALESCE(ts.stripe_subscription_id, '') <> '' OR COALESCE(ts.mollie_subscription_id, '') <> '')::boolean AS has_provider_subscription
FROM purser.tenant_subscriptions ts
JOIN purser.billing_tiers bt ON bt.id = ts.tier_id
LEFT JOIN purser.billing_tiers pending ON pending.id = ts.pending_tier_id
LEFT JOIN purser.subscription_operator_grants og
    ON og.subscription_id = ts.id AND (og.expires_at IS NULL OR og.expires_at > NOW())
LEFT JOIN purser.billing_tiers fallback ON fallback.id = og.fallback_tier_id
WHERE ts.tenant_id = sqlc.arg(tenant_id)::text::uuid AND ts.status != 'cancelled'
ORDER BY ts.created_at DESC
LIMIT 1;

-- name: GetStoragePricing :one
SELECT
    COALESCE(tpr.included_quantity, 0)::double precision AS included_quantity,
    COALESCE(tpr.unit_price, 0)::double precision AS unit_price,
    COALESCE(tpr.model, '') AS model,
    COALESCE(bt.currency, '') AS currency,
    COALESCE(tpr.config, '{}'::jsonb) AS config
FROM purser.tier_pricing_rules tpr
JOIN purser.billing_tiers bt ON bt.id = tpr.tier_id
WHERE tpr.tier_id = sqlc.arg(tier_id)::text::uuid AND tpr.meter = sqlc.arg(meter);

-- name: GetAllowancePricing :one
SELECT
    tpr.included_quantity::double precision AS included_quantity,
    tpr.unit_price::double precision AS unit_price,
    bt.tier_name
FROM purser.tier_pricing_rules tpr
JOIN purser.billing_tiers bt ON bt.id = tpr.tier_id
WHERE tpr.tier_id = sqlc.arg(tier_id)::text::uuid AND tpr.meter = sqlc.arg(meter);

-- name: SumAllowanceUsage :one
SELECT COALESCE(SUM(value), 0)::double precision AS used
FROM (
    SELECT usage_value::double precision AS value
    FROM purser.usage_records ur
    WHERE ur.tenant_id = sqlc.arg(tenant_id)::text::uuid
      AND ur.usage_type = sqlc.arg(meter)
      AND ur.value_kind = 'delta'
      AND ur.granularity = 'minute_5'
      AND ur.period_start < sqlc.arg(period_end)
      AND ur.period_end > sqlc.arg(period_start)

    UNION ALL

    SELECT delta_value::double precision AS value
    FROM purser.usage_adjustments ua
    WHERE ua.tenant_id = sqlc.arg(tenant_id)::text::uuid
      AND ua.usage_type = sqlc.arg(meter)
      AND ua.value_kind = 'correction_delta'
      AND ua.status = 'applied'
      AND ua.period_start < sqlc.arg(period_end)
      AND ua.period_end > sqlc.arg(period_start)
) allowance_usage;

-- name: GetPrepaidBalance :one
SELECT pb.id, pb.tenant_id, pb.balance_cents, pb.currency,
       COALESCE(pb.low_balance_threshold_cents, 0)::bigint AS low_balance_threshold_cents,
       COALESCE(pb.created_at, TIMESTAMPTZ 'epoch') AS created_at,
       COALESCE(pb.updated_at, TIMESTAMPTZ 'epoch') AS updated_at,
       CEIL(COALESCE(SUM(r.reserved_amount_micro), 0)::numeric / 10000)::bigint
           AS reserved_balance_cents,
       pb.grace_ends_at,pb.grace_credit_cents,pb.free_recovery_until,
       COALESCE(s.billing_model,'')::text AS billing_model,COALESCE(s.status,'')::text AS subscription_status,COALESCE(t.tier_name,'')::text AS tier_name
FROM purser.prepaid_balances pb
LEFT JOIN purser.tenant_subscriptions s ON s.tenant_id=pb.tenant_id
LEFT JOIN purser.billing_tiers t ON t.id=s.tier_id
LEFT JOIN purser.usage_reservations r
    ON r.tenant_id = pb.tenant_id
    AND r.currency = pb.currency
    AND r.updated_at >= NOW() - INTERVAL '3 minutes'
WHERE pb.tenant_id = sqlc.arg(tenant_id)::text::uuid AND pb.currency = sqlc.arg(currency)
GROUP BY pb.id, pb.tenant_id, pb.balance_cents, pb.currency,
         pb.low_balance_threshold_cents, pb.created_at, pb.updated_at,
         pb.grace_ends_at,pb.grace_credit_cents,pb.free_recovery_until,s.billing_model,s.status,t.tier_name;

-- name: GetPrepaidDrainRate :one
SELECT COALESCE(SUM(ABS(amount_cents)), 0)::bigint AS usage_last_hour
FROM purser.balance_transactions
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND transaction_type = 'usage'
  AND amount_cents < 0
  AND created_at >= NOW() - INTERVAL '1 hour';

-- name: ListTenantBillingSnapshots :many
SELECT ts.tenant_id, ts.billing_model, ts.status, ts.tier_id, bt.tier_name,
       ts.trial_ends_at, ts.next_billing_date, ts.created_at,
       COALESCE(pb.balance_cents, 0)::bigint AS prepaid_balance_cents,
       COALESCE(inv.outstanding, 0)::float8 AS outstanding_amount,
       COALESCE(inv.overdue_count, 0)::integer AS overdue_invoices
FROM purser.tenant_subscriptions ts
JOIN purser.billing_tiers bt ON bt.id = ts.tier_id
LEFT JOIN purser.prepaid_balances pb
  ON pb.tenant_id = ts.tenant_id AND pb.currency = sqlc.arg(currency)::text
LEFT JOIN LATERAL (
  SELECT SUM(i.amount) AS outstanding,
         COUNT(*) FILTER (WHERE i.status = 'overdue') AS overdue_count
  FROM purser.billing_invoices i
  WHERE i.tenant_id = ts.tenant_id AND i.status IN ('pending', 'overdue')
) inv ON TRUE
WHERE (cardinality(sqlc.arg(tenant_ids)::text[]) = 0 OR ts.tenant_id::text = ANY(sqlc.arg(tenant_ids)::text[]))
ORDER BY ts.created_at, ts.tenant_id
LIMIT sqlc.arg(row_limit)::int;
