-- name: GetTenantErasureBlockers :one
-- The billing work that still needs the tenant's billing data. An account
-- without a subscription has no closure to wait for.
SELECT
  (SELECT COUNT(*) FROM purser.billing_invoices i
   WHERE i.tenant_id = sqlc.arg(tenant_id)::text::uuid
     AND i.status IN ('draft', 'pending', 'overdue', 'failed', 'manual_review'))::bigint AS open_invoices,
  (SELECT COUNT(*) FROM purser.tenant_subscriptions s
   WHERE s.tenant_id = sqlc.arg(tenant_id)::text::uuid AND s.status <> 'cancelled')::bigint
  + (SELECT COUNT(*) FROM purser.cluster_subscriptions c
     WHERE c.tenant_id = sqlc.arg(tenant_id)::text::uuid AND c.status <> 'cancelled')::bigint AS open_subscriptions,
  (SELECT COUNT(*) FROM purser.pending_topups t
   WHERE t.tenant_id = sqlc.arg(tenant_id)::text::uuid AND t.status = 'pending')::bigint
  + (SELECT COUNT(*) FROM purser.crypto_wallets w
     WHERE w.tenant_id = sqlc.arg(tenant_id)::text::uuid
       AND w.status IN ('pending', 'confirming', 'review_required', 'completed'))::bigint AS open_payments,
  (EXISTS (SELECT 1 FROM purser.tenant_subscriptions s WHERE s.tenant_id = sqlc.arg(tenant_id)::text::uuid)
   AND NOT EXISTS (
     SELECT 1 FROM purser.tenant_billing_closures c
     WHERE c.tenant_id = sqlc.arg(tenant_id)::text::uuid
       AND c.finalized_at IS NOT NULL AND c.providers_cancelled_at IS NOT NULL
   ))::boolean AS closure_unfinished,
  (SELECT COUNT(*) FROM purser.operator_credit_ledger l
   WHERE l.cluster_owner_tenant_id = sqlc.arg(tenant_id)::text::uuid AND l.status IN ('accruing', 'eligible', 'held'))::bigint AS open_credits,
  (SELECT COUNT(*) FROM purser.operator_payouts p
   WHERE p.cluster_owner_tenant_id = sqlc.arg(tenant_id)::text::uuid AND p.status IN ('pending', 'processing', 'failed'))::bigint AS open_payouts;

-- name: ListTenantNonZeroBalances :many
SELECT currency::text AS currency, balance_cents
FROM purser.prepaid_balances
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid AND balance_cents <> 0
ORDER BY currency;

-- name: ListTenantProviderCustomers :many
-- Every customer the tenant has or had at a payment provider, and those of the
-- found ones that another tenant has. A customer of another tenant is shared and
-- must stay.
WITH customers AS (
  SELECT 'stripe' AS provider, stripe_customer_id::text AS customer_id, tenant_id FROM purser.tenant_subscriptions
  UNION SELECT 'stripe', stripe_customer_id::text, tenant_id FROM purser.cluster_subscriptions
  UNION SELECT 'stripe', stripe_customer_id::text, tenant_id FROM purser.automatic_topup_settings
  UNION SELECT 'stripe', customer_id::text, tenant_id FROM purser.automatic_topup_attempts
  UNION SELECT 'mollie', mollie_customer_id::text, tenant_id FROM purser.mollie_customers
  UNION SELECT 'mollie', mollie_customer_id::text, tenant_id FROM purser.mollie_mandates
  UNION SELECT provider::text, provider_customer_id::text, tenant_id FROM purser.payment_provider_intents
  UNION SELECT provider::text, provider_object_id::text, tenant_id FROM purser.provider_payment_objects WHERE object_type = 'customer'
)
SELECT c.customer_id::text AS customer_id, bool_or(c.tenant_id <> sqlc.arg(tenant_id)::text::uuid)::boolean AS shared
FROM customers c
WHERE c.provider = sqlc.arg(provider)::text AND COALESCE(c.customer_id, '') <> ''
  AND (c.customer_id = ANY(sqlc.arg(found)::text[])
       OR c.customer_id IN (SELECT own.customer_id FROM customers own WHERE own.provider = sqlc.arg(provider)::text AND own.tenant_id = sqlc.arg(tenant_id)::text::uuid))
GROUP BY c.customer_id
ORDER BY c.customer_id;

-- name: ListTenantBillingAddresses :many
-- Every address that Purser holds for the tenant or, when elsewhere is set, those
-- of the candidates that it holds for another tenant.
WITH addresses AS (
  SELECT billing_email AS address, tenant_id FROM purser.tenant_subscriptions
  UNION ALL SELECT billing_email, tenant_id FROM purser.pending_topups
  UNION ALL SELECT customer_email, tenant_id FROM purser.crypto_invoices
  UNION ALL SELECT recipient, tenant_id FROM purser.invoice_email_outbox
  UNION ALL SELECT contact_email, tenant_id FROM purser.cluster_owners
)
SELECT DISTINCT lower(btrim(a.address))::text AS address
FROM addresses a
WHERE COALESCE(btrim(a.address), '') <> ''
  AND CASE WHEN sqlc.arg(elsewhere)::boolean
           THEN a.tenant_id <> sqlc.arg(tenant_id)::text::uuid AND lower(btrim(a.address)) = ANY(sqlc.arg(candidates)::text[])
           ELSE a.tenant_id = sqlc.arg(tenant_id)::text::uuid END
ORDER BY address;
