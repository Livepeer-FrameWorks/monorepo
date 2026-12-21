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
-- whether any other tenant holds this card's fingerprint. An active holder with
-- evidence of its own (purser.tenant_verification_evidence) does not block; one
-- that only saved the card does, on Free and on zero-priced pay as you go
-- alike, and so does a suspended or closed holder, so a closed account's card
-- cannot verify a new one.
SELECT EXISTS (
    SELECT 1 FROM purser.tenant_verifications holder
    WHERE holder.card_fingerprint = sqlc.arg(card_fingerprint)
      AND holder.tenant_id <> sqlc.arg(tenant_id)::text::uuid
      AND NOT EXISTS (
          SELECT 1 FROM purser.tenant_subscriptions ts
          WHERE ts.tenant_id = holder.tenant_id AND ts.status = 'active'
            AND NOT EXISTS (SELECT 1 FROM purser.tenant_billing_closures c WHERE c.tenant_id = holder.tenant_id)
            AND purser.tenant_verification_evidence(holder.tenant_id) <> ''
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
-- verifies the tenant again until an operator verifies it. An operator verify
-- of a tenant a paid tier verified records the operator's decision, which takes
-- it off ListTenantVerificationsWithoutEvidence.
UPDATE purser.tenant_verifications
SET status = CASE WHEN sqlc.arg(verified)::boolean THEN 'verified' ELSE 'unverified' END,
    method = 'operator',
    verified_at = CASE WHEN sqlc.arg(verified)::boolean THEN NOW() ELSE NULL END,
    operator_hold = NOT sqlc.arg(verified)::boolean,
    last_refusal = NULL, last_refusal_at = NULL, updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND (status <> CASE WHEN sqlc.arg(verified)::boolean THEN 'verified' ELSE 'unverified' END
       OR operator_hold IS DISTINCT FROM NOT sqlc.arg(verified)::boolean
       OR (sqlc.arg(verified)::boolean AND method = 'paid_tier'));

-- name: InsertTenantVerificationEvent :exec
INSERT INTO purser.tenant_verification_events (tenant_id, outcome, method, actor_kind, actor_id, reason, card_fingerprint)
VALUES (sqlc.arg(tenant_id)::text::uuid, sqlc.arg(outcome), NULLIF(sqlc.arg(method)::text, ''), sqlc.arg(actor_kind),
        NULLIF(sqlc.arg(actor_id)::text, ''), NULLIF(sqlc.arg(reason)::text, ''), NULLIF(sqlc.arg(card_fingerprint)::text, ''));

-- name: EnqueueTenantVerificationRefresh :exec
SELECT purser.enqueue_media_authority_refresh(sqlc.arg(tenant_id)::text::uuid, 'tenant_verification_changed');

-- name: ListVerificationReminderPage :many
-- One page of the sign-up window (one to fourteen days ago, not cancelled)
-- after the cursor, in sign-up order, each row marked due when the tenant is
-- still unverified, has ingested (any usage record) and was not reminded yet.
-- The sweep spans tenants by design; each claim below is per tenant. The page
-- walks idx_tenant_subscriptions_reminder_window and reads at most the page,
-- whether or not its tenants are due, so the caller pages through the window.
-- A tenant without a row is due only without payment evidence, which
-- purser.tenant_verification_evidence answers after every cheaper check passed.
-- The cursor is a scalar bound on created_at plus a tie filter, not a row
-- comparison: on a colocated Yugabyte database (2026.1) a row comparison that
-- is the scan's lower bound in index order returns no rows.
WITH page AS (
    SELECT ts.tenant_id, ts.created_at
    FROM purser.tenant_subscriptions ts
    WHERE ts.created_at <= NOW() - INTERVAL '24 hours'
      AND ts.created_at > NOW() - INTERVAL '14 days'
      AND ts.status <> 'cancelled'
      AND ts.created_at >= sqlc.arg(after_created_at)::timestamptz
      AND (ts.created_at > sqlc.arg(after_created_at)::timestamptz OR ts.tenant_id > sqlc.arg(after_tenant_id)::uuid)
    ORDER BY ts.created_at ASC, ts.tenant_id ASC
    LIMIT 50
)
SELECT p.tenant_id::text AS tenant_id, p.created_at,
       (CASE
           WHEN tv.tenant_id IS NOT NULL
                AND NOT (tv.status = 'unverified' AND tv.reminder_sent_at IS NULL AND NOT tv.operator_hold) THEN FALSE
           WHEN NOT EXISTS (SELECT 1 FROM purser.usage_records ur WHERE ur.tenant_id = p.tenant_id) THEN FALSE
           WHEN tv.tenant_id IS NOT NULL THEN TRUE
           ELSE purser.tenant_verification_evidence(p.tenant_id) = ''
       END)::boolean AS due
FROM page p
LEFT JOIN purser.tenant_verifications tv ON tv.tenant_id = p.tenant_id
ORDER BY p.created_at ASC, p.tenant_id ASC;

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

-- name: ListTenantVerificationsWithoutEvidence :many
-- The tenants verified by a paid tier that have no accepted evidence now, in
-- verification order, with how many there are before the limit. An operator
-- reviews every tenant, so the list spans tenants by design; it changes none.
SELECT tv.tenant_id::text AS tenant_id, tv.verified_at,
       COALESCE(held.tier_name, '')::text AS tier_name,
       COALESCE(held.billing_model, '')::text AS billing_model,
       COALESCE(held.status, '')::text AS subscription_status,
       COALESCE((SELECT pb.balance_cents FROM purser.prepaid_balances pb
                 WHERE pb.tenant_id = tv.tenant_id AND pb.currency = 'EUR'), 0)::bigint AS balance_cents,
       EXISTS (SELECT 1 FROM purser.tenant_billing_closures c WHERE c.tenant_id = tv.tenant_id)::boolean AS closed,
       COUNT(*) OVER ()::bigint AS total
FROM purser.tenant_verifications tv
LEFT JOIN LATERAL (
    SELECT bt.tier_name, ts.billing_model, ts.status
    FROM purser.tenant_subscriptions ts
    JOIN purser.billing_tiers bt ON bt.id = ts.tier_id
    WHERE ts.tenant_id = tv.tenant_id
    ORDER BY (ts.status <> 'cancelled') DESC, ts.created_at DESC
    LIMIT 1
) held ON TRUE
WHERE tv.status = 'verified' AND tv.method = 'paid_tier'
  AND purser.tenant_verification_evidence(tv.tenant_id) = ''
ORDER BY tv.verified_at ASC, tv.tenant_id ASC
LIMIT sqlc.arg(result_limit);
