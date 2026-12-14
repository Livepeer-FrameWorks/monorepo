-- name: GetTenantVerification :one
SELECT tenant_id::text AS tenant_id, status, COALESCE(method, '')::text AS method, verified_at,
       COALESCE(card_brand, '')::text AS card_brand, COALESCE(card_last4, '')::text AS card_last4,
       operator_hold, COALESCE(last_refusal, '')::text AS last_refusal, last_refusal_at, updated_at
FROM purser.tenant_verifications
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: GetTenantVerificationEvidence :one
-- The verification method a tenant without a row reads by, or an empty
-- string for none.
SELECT purser.tenant_verification_evidence(sqlc.arg(tenant_id)::text::uuid)::text AS method;

-- name: LockTenantVerification :one
-- Serializes the verification decisions of one tenant. A tenant without a row
-- gets one carrying the trust level the billing reads already answer for it:
-- verified by its payment evidence, or unverified without any. Creating the
-- row changes no tenant's trust level, so it is not audited.
INSERT INTO purser.tenant_verifications (tenant_id, status, method, verified_at)
SELECT evidence.tenant_id,
       CASE WHEN evidence.method = '' THEN 'unverified' ELSE 'verified' END,
       NULLIF(evidence.method, ''),
       CASE WHEN evidence.method = '' THEN NULL ELSE NOW() END
FROM (
    SELECT sqlc.arg(tenant_id)::text::uuid AS tenant_id,
           purser.tenant_verification_evidence(sqlc.arg(tenant_id)::text::uuid) AS method
) evidence
ON CONFLICT (tenant_id) DO UPDATE SET updated_at = purser.tenant_verifications.updated_at
RETURNING status, operator_hold, COALESCE(card_fingerprint, '')::text AS card_fingerprint;

-- name: ListTenantVerificationEvents :many
SELECT id::text AS id, outcome, COALESCE(method, '')::text AS method, actor_kind,
       COALESCE(actor_id, '')::text AS actor_id, COALESCE(reason, '')::text AS reason, created_at
FROM purser.tenant_verification_events
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
ORDER BY created_at DESC
LIMIT sqlc.arg(row_limit);

-- name: LockCardFingerprintClaim :exec
-- Serializes the card verifications of one card across tenants until the
-- transaction ends, so two tenants verifying the same card at once cannot both
-- pass the duplicate-card check: the second reads the first's committed claim.
SELECT pg_advisory_xact_lock(hashtextextended('purser-card-fingerprint:' || sqlc.arg(card_fingerprint)::text, 0));

-- name: CardFingerprintVerifiesAnotherFreeTenant :one
-- One free account per card. The lookup spans tenants by design: it asks
-- whether any other tenant holds this card's fingerprint. A holder that is now
-- an active paid tenant does not block; a free, suspended or closed holder
-- does, so a closed account's card cannot verify a new one.
SELECT EXISTS (
    SELECT 1 FROM purser.tenant_verifications holder
    WHERE holder.card_fingerprint = sqlc.arg(card_fingerprint)
      AND holder.tenant_id <> sqlc.arg(tenant_id)::text::uuid
      AND NOT EXISTS (
          SELECT 1 FROM purser.tenant_subscriptions ts
          JOIN purser.billing_tiers bt ON bt.id = ts.tier_id
          WHERE ts.tenant_id = holder.tenant_id AND ts.status = 'active' AND bt.tier_name <> 'free'
            AND NOT EXISTS (SELECT 1 FROM purser.tenant_billing_closures c WHERE c.tenant_id = holder.tenant_id)
      )
)::boolean AS blocked;

-- name: MarkTenantCardVerified :execrows
UPDATE purser.tenant_verifications
SET status = 'verified', method = 'card', verified_at = NOW(), updated_at = NOW(),
    card_fingerprint = sqlc.arg(card_fingerprint), card_brand = NULLIF(sqlc.arg(card_brand)::text, ''),
    card_last4 = NULLIF(sqlc.arg(card_last4)::text, ''), stripe_setup_intent_id = sqlc.arg(setup_intent_id),
    last_refusal = NULL, last_refusal_at = NULL
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid AND status = 'unverified' AND NOT operator_hold;

-- name: RecordTenantVerificationRefusal :exec
UPDATE purser.tenant_verifications
SET last_refusal = sqlc.arg(refusal), last_refusal_at = NOW(), updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: SetTenantVerificationByOperator :execrows
-- An operator unverify sets operator_hold, so neither a payment nor a card
-- verifies the tenant again until an operator verifies it.
UPDATE purser.tenant_verifications
SET status = CASE WHEN sqlc.arg(verified)::boolean THEN 'verified' ELSE 'unverified' END,
    method = 'operator',
    verified_at = CASE WHEN sqlc.arg(verified)::boolean THEN NOW() ELSE NULL END,
    operator_hold = NOT sqlc.arg(verified)::boolean,
    last_refusal = NULL, last_refusal_at = NULL, updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND (status <> CASE WHEN sqlc.arg(verified)::boolean THEN 'verified' ELSE 'unverified' END
       OR operator_hold IS DISTINCT FROM NOT sqlc.arg(verified)::boolean);

-- name: InsertTenantVerificationEvent :exec
INSERT INTO purser.tenant_verification_events (tenant_id, outcome, method, actor_kind, actor_id, reason, card_fingerprint)
VALUES (sqlc.arg(tenant_id)::text::uuid, sqlc.arg(outcome), NULLIF(sqlc.arg(method)::text, ''), sqlc.arg(actor_kind),
        NULLIF(sqlc.arg(actor_id)::text, ''), NULLIF(sqlc.arg(reason)::text, ''), NULLIF(sqlc.arg(card_fingerprint)::text, ''));

-- name: EnqueueTenantVerificationRefresh :exec
SELECT purser.enqueue_media_authority_refresh(sqlc.arg(tenant_id)::text::uuid, 'tenant_verification_changed');

-- name: ListVerificationRemindersDue :many
-- Tenants that signed up between one and fourteen days ago, are still
-- unverified, have ingested (any usage record), and were not reminded yet.
-- The sweep spans tenants by design; each claim below is per tenant.
-- Candidates walk idx_tenant_subscriptions_reminder_window in sign-up order
-- and stop at the batch, so a sweep reads one batch rather than the window.
-- A candidate without a row is then dropped when it has payment evidence; one
-- whose own subscription is on a paid tier has it by definition, so only the
-- others call purser.tenant_verification_evidence. A paying tenant has a
-- verified row once a payment trigger or the classification data migration
-- wrote it, so this drops candidates only before the classification finishes.
WITH candidates AS (
    SELECT ts.tenant_id, ts.created_at, tv.tenant_id IS NULL AS without_row,
           COALESCE(bt.tier_name <> 'free', FALSE) AS on_paid_tier
    FROM purser.tenant_subscriptions ts
    LEFT JOIN purser.tenant_verifications tv ON tv.tenant_id = ts.tenant_id
    LEFT JOIN purser.billing_tiers bt ON bt.id = ts.tier_id
    WHERE ts.created_at <= NOW() - INTERVAL '24 hours'
      AND ts.created_at > NOW() - INTERVAL '14 days'
      AND ts.status <> 'cancelled'
      AND (tv.tenant_id IS NULL
           OR (tv.status = 'unverified' AND tv.reminder_sent_at IS NULL AND NOT tv.operator_hold))
      AND EXISTS (SELECT 1 FROM purser.usage_records ur WHERE ur.tenant_id = ts.tenant_id)
    ORDER BY ts.created_at ASC, ts.tenant_id ASC
    LIMIT 50
)
SELECT c.tenant_id::text AS tenant_id
FROM candidates c
WHERE NOT c.without_row
   OR (NOT c.on_paid_tier AND purser.tenant_verification_evidence(c.tenant_id) = '')
ORDER BY c.created_at ASC, c.tenant_id ASC;

-- name: ClaimVerificationReminder :execrows
-- Claims the tenant's one reminder before it is sent, so a crash never sends
-- it twice. A tenant without a row is claimed only without payment evidence,
-- so the claim never writes an unverified row for a paying tenant.
INSERT INTO purser.tenant_verifications (tenant_id, reminder_sent_at)
SELECT sqlc.arg(tenant_id)::uuid, NOW()
WHERE purser.tenant_verification_evidence(sqlc.arg(tenant_id)::uuid) = ''
ON CONFLICT (tenant_id) DO UPDATE
SET reminder_sent_at = NOW(), updated_at = NOW()
WHERE purser.tenant_verifications.tenant_id = sqlc.arg(tenant_id)::uuid
  AND purser.tenant_verifications.status = 'unverified'
  AND purser.tenant_verifications.reminder_sent_at IS NULL
  AND NOT purser.tenant_verifications.operator_hold;

-- name: ListTenantVerifiedCardFingerprints :many
-- The card fingerprints that verify or ever verified the tenant.
SELECT fingerprint::text AS fingerprint FROM (
    SELECT tv.card_fingerprint AS fingerprint
    FROM purser.tenant_verifications tv
    WHERE tv.tenant_id = sqlc.arg(tenant_id)::text::uuid AND tv.card_fingerprint IS NOT NULL
    UNION
    SELECT e.card_fingerprint AS fingerprint
    FROM purser.tenant_verification_events e
    WHERE e.tenant_id = sqlc.arg(tenant_id)::text::uuid AND e.outcome = 'verified' AND e.card_fingerprint IS NOT NULL
) fingerprints
ORDER BY fingerprint;
