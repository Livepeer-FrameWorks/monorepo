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
   ))::boolean AS closure_unfinished;

-- name: ListTenantNonZeroBalances :many
SELECT currency::text AS currency, balance_cents
FROM purser.prepaid_balances
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid AND balance_cents <> 0
ORDER BY currency;

-- name: ListTenantProviderCustomers :many
-- Every customer the tenant has or had at a payment provider. A customer that
-- another tenant also uses is shared and must stay.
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
SELECT c.customer_id::text AS customer_id,
  EXISTS (SELECT 1 FROM customers o WHERE o.provider = c.provider AND o.customer_id = c.customer_id AND o.tenant_id <> c.tenant_id)::boolean AS shared
FROM customers c
WHERE c.tenant_id = sqlc.arg(tenant_id)::text::uuid AND c.provider = sqlc.arg(provider)::text AND COALESCE(c.customer_id, '') <> ''
ORDER BY c.customer_id;

-- name: ListTenantBillingAddresses :many
-- The addresses that billing mail of the tenant went to.
WITH addresses AS (
  SELECT lower(btrim(billing_email)) AS address, tenant_id FROM purser.tenant_subscriptions WHERE COALESCE(btrim(billing_email), '') <> ''
  UNION SELECT lower(btrim(customer_email)), tenant_id FROM purser.crypto_invoices WHERE btrim(customer_email) <> ''
)
SELECT a.address::text AS address,
  EXISTS (SELECT 1 FROM addresses o WHERE o.address = a.address AND o.tenant_id <> a.tenant_id)::boolean AS shared
FROM addresses a
WHERE a.tenant_id = sqlc.arg(tenant_id)::text::uuid
ORDER BY a.address;
