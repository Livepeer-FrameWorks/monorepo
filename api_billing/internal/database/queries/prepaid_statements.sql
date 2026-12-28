-- name: CollectPhaseUsage :many
-- The usage the billing document of the phase [window_start, window_end)
-- rates. Switches between prepaid and postpaid split a period into phases,
-- and a usage record or usage correction belongs to the phase in force when
-- it reached Purser (its created_at, written under the subscription row lock
-- the switch takes, never before the last switch): a phase rates the rows of
-- its window, plus rows of earlier phases of the split period, back to
-- chain_from, that reached Purser after the phase began. A row that reached
-- Purser before window_start belonged to the phase before, which rated it.
-- received_before, when set, bounds the receipt time of a phase a switch
-- closes now; later rows go to the phase that follows. The phases of a split
-- period therefore share no row.
WITH params AS (
    SELECT sqlc.arg(tenant_id)::text::uuid AS tenant_id,
           sqlc.arg(window_start)::timestamptz AS window_start,
           sqlc.arg(window_end)::timestamptz AS window_end,
           LEAST(sqlc.arg(chain_from)::timestamptz, sqlc.arg(window_start)::timestamptz) AS chain_from,
           sqlc.narg(received_before)::timestamptz AS received_before
), usage_rows AS (
    SELECT COALESCE(ur.cluster_id, '') AS cluster_id, ur.usage_type, ur.usage_value
    FROM purser.usage_records ur CROSS JOIN params p
    WHERE ur.tenant_id = p.tenant_id
      AND ur.period_start < p.window_end
      AND ur.period_end > p.chain_from
      AND (ur.period_start >= p.window_start OR ur.created_at >= p.window_start)
      AND (p.received_before IS NULL OR ur.created_at < p.received_before)
      AND ur.usage_type NOT IN ('unique_users', 'total_streams', 'total_viewers', 'unique_users_period')
      AND ur.value_kind = 'delta'
      AND ur.granularity = 'minute_5'
    UNION ALL
    SELECT COALESCE(ua.cluster_id, '') AS cluster_id, ua.usage_type, ua.delta_value AS usage_value
    FROM purser.usage_adjustments ua CROSS JOIN params p
    WHERE ua.tenant_id = p.tenant_id
      AND ua.period_start < p.window_end
      AND ua.period_end > p.chain_from
      AND (ua.period_start >= p.window_start OR ua.created_at >= p.window_start)
      AND (p.received_before IS NULL OR ua.created_at < p.received_before)
      AND ua.status = 'applied'
      AND ua.value_kind = 'correction_delta'
      AND ua.usage_type NOT IN ('unique_users', 'total_streams', 'total_viewers', 'unique_users_period')
)
SELECT cluster_id, usage_type,
       (CASE WHEN usage_type IN ('peak_bandwidth_mbps', 'max_viewers')
             THEN MAX(usage_value) ELSE SUM(usage_value) END)::float8 AS aggregated_value
FROM usage_rows
GROUP BY cluster_id, usage_type;

-- name: CollectPhaseDimensionedUsage :many
-- CollectPhaseUsage per meter dimension.
WITH params AS (
    SELECT sqlc.arg(tenant_id)::text::uuid AS tenant_id,
           sqlc.arg(window_start)::timestamptz AS window_start,
           sqlc.arg(window_end)::timestamptz AS window_end,
           LEAST(sqlc.arg(chain_from)::timestamptz, sqlc.arg(window_start)::timestamptz) AS chain_from,
           sqlc.narg(received_before)::timestamptz AS received_before
), dimensioned_rows AS (
    SELECT ur.cluster_id, ur.usage_type, ur.unit, ur.dimensions, ur.usage_value
    FROM purser.usage_records ur CROSS JOIN params p
    WHERE ur.tenant_id = p.tenant_id
      AND ur.period_start < p.window_end
      AND ur.period_end > p.chain_from
      AND (ur.period_start >= p.window_start OR ur.created_at >= p.window_start)
      AND (p.received_before IS NULL OR ur.created_at < p.received_before)
      AND ur.value_kind = 'delta' AND ur.granularity = 'minute_5'
    UNION ALL
    SELECT ua.cluster_id, ua.usage_type, ua.unit, ua.dimensions, ua.delta_value
    FROM purser.usage_adjustments ua CROSS JOIN params p
    WHERE ua.tenant_id = p.tenant_id
      AND ua.period_start < p.window_end
      AND ua.period_end > p.chain_from
      AND (ua.period_start >= p.window_start OR ua.created_at >= p.window_start)
      AND (p.received_before IS NULL OR ua.created_at < p.received_before)
      AND ua.status = 'applied' AND ua.value_kind = 'correction_delta'
)
SELECT COALESCE(r.cluster_id, '') AS cluster_id,
       r.usage_type, r.unit, r.dimensions,
       (CASE WHEN d.aggregation = 'max' THEN MAX(r.usage_value)
             ELSE SUM(r.usage_value) END)::float8 AS quantity
FROM dimensioned_rows r
JOIN purser.meter_definitions d ON d.meter = r.usage_type AND d.active = TRUE
GROUP BY r.cluster_id, r.usage_type, r.unit, r.dimensions, d.aggregation;

-- name: CountPhaseUsageReceivedSince :one
-- How many usage records and usage corrections of the split period back to
-- chain_from reached Purser from received_since on, and before received_before
-- when set. A document is rated before the transaction that writes it, which
-- compares this count under the subscription row lock with the one it rated
-- after. received_since keeps the read as small as recent usage; it lies far
-- enough back (billingBasisMargin) to cover every row written meanwhile.
SELECT ((
    SELECT COUNT(*)
    FROM purser.usage_records ur
    WHERE ur.tenant_id = sqlc.arg(tenant_id)::text::uuid
      AND ur.created_at >= (sqlc.arg(received_since)::timestamptz)::timestamp
      AND (sqlc.narg(received_before)::timestamptz IS NULL OR ur.created_at < sqlc.narg(received_before)::timestamptz)
      AND ur.period_start < sqlc.arg(window_end)::timestamptz
      AND ur.period_end > LEAST(sqlc.arg(chain_from)::timestamptz, sqlc.arg(window_start)::timestamptz)
) + (
    SELECT COUNT(*)
    FROM purser.usage_adjustments ua
    WHERE ua.tenant_id = sqlc.arg(tenant_id)::text::uuid
      AND ua.created_at >= sqlc.arg(received_since)::timestamptz
      AND (sqlc.narg(received_before)::timestamptz IS NULL OR ua.created_at < sqlc.narg(received_before)::timestamptz)
      AND ua.period_start < sqlc.arg(window_end)::timestamptz
      AND ua.period_end > LEAST(sqlc.arg(chain_from)::timestamptz, sqlc.arg(window_start)::timestamptz)
      AND ua.status = 'applied'
))::bigint AS records;

-- name: GetUsageRunningTotals :one
-- The totals counted so far for a tenant. Totals of another window are of an
-- earlier phase and do not count. updated_at identifies what was read.
SELECT counted_before, totals, updated_at,
       (window_start = sqlc.arg(window_start)::timestamptz
        AND window_end = sqlc.arg(window_end)::timestamptz
        AND chain_from = sqlc.arg(chain_from)::timestamptz)::boolean AS same_window
FROM purser.usage_running_totals
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: SaveUsageRunningTotals :exec
-- Saves totals extended from the row read at read_version (NULL: there was
-- none). A row that changed since is kept: totals counted before a stored
-- record was rewritten never replace the discard that followed it.
INSERT INTO purser.usage_running_totals (tenant_id, window_start, window_end, chain_from, counted_before, totals, updated_at)
VALUES (sqlc.arg(tenant_id)::text::uuid, sqlc.arg(window_start)::timestamptz, sqlc.arg(window_end)::timestamptz,
        sqlc.arg(chain_from)::timestamptz, sqlc.arg(counted_before)::timestamptz, sqlc.arg(totals)::jsonb, clock_timestamp())
ON CONFLICT (tenant_id) DO UPDATE SET
    window_start = EXCLUDED.window_start, window_end = EXCLUDED.window_end, chain_from = EXCLUDED.chain_from,
    counted_before = EXCLUDED.counted_before, totals = EXCLUDED.totals, updated_at = EXCLUDED.updated_at
WHERE purser.usage_running_totals.updated_at = sqlc.narg(read_version)::timestamptz;

-- name: DiscardUsageRunningTotals :exec
-- Leaves a row that belongs to no window, so a read that started before cannot
-- save its totals.
INSERT INTO purser.usage_running_totals (tenant_id, window_start, window_end, chain_from, counted_before, totals, updated_at)
VALUES (sqlc.arg(tenant_id)::text::uuid, 'epoch', 'epoch', 'epoch', 'epoch', '[]'::jsonb, clock_timestamp())
ON CONFLICT (tenant_id) DO UPDATE SET
    window_start = EXCLUDED.window_start, window_end = EXCLUDED.window_end, chain_from = EXCLUDED.chain_from,
    counted_before = EXCLUDED.counted_before, totals = EXCLUDED.totals, updated_at = EXCLUDED.updated_at;

-- name: SumPhaseUsageReceivedBetween :many
-- The usage of CollectPhaseUsage that reached Purser in [received_from,
-- received_before), by every column its two forms group on. Sum and maximum
-- come as text, so totals of consecutive ranges combine without rounding.
SELECT r.cluster_id::text AS cluster_id, r.usage_type::text AS usage_type, r.unit::text AS unit,
       r.dimensions::text AS dimensions,
       SUM(r.usage_value)::text AS total, MAX(r.usage_value)::text AS peak
FROM (
    SELECT ur.cluster_id, ur.usage_type, ur.unit, ur.dimensions, ur.usage_value
    FROM purser.usage_records ur
    WHERE ur.tenant_id = sqlc.arg(tenant_id)::text::uuid
      AND ur.created_at >= (sqlc.arg(received_from)::timestamptz)::timestamp
      AND ur.created_at < COALESCE(sqlc.narg(received_before)::timestamptz, 'infinity'::timestamptz)::timestamp
      AND ur.period_start < sqlc.arg(window_end)::timestamptz
      AND ur.period_end > LEAST(sqlc.arg(chain_from)::timestamptz, sqlc.arg(window_start)::timestamptz)
      AND (ur.period_start >= sqlc.arg(window_start)::timestamptz OR ur.created_at >= sqlc.arg(window_start)::timestamptz)
      AND ur.value_kind = 'delta' AND ur.granularity = 'minute_5'
    UNION ALL
    SELECT COALESCE(ua.cluster_id, ''), ua.usage_type, ua.unit, ua.dimensions, ua.delta_value
    FROM purser.usage_adjustments ua
    WHERE ua.tenant_id = sqlc.arg(tenant_id)::text::uuid
      AND ua.created_at >= sqlc.arg(received_from)::timestamptz
      AND ua.created_at < COALESCE(sqlc.narg(received_before)::timestamptz, 'infinity'::timestamptz)
      AND ua.period_start < sqlc.arg(window_end)::timestamptz
      AND ua.period_end > LEAST(sqlc.arg(chain_from)::timestamptz, sqlc.arg(window_start)::timestamptz)
      AND (ua.period_start >= sqlc.arg(window_start)::timestamptz OR ua.created_at >= sqlc.arg(window_start)::timestamptz)
      AND ua.status = 'applied' AND ua.value_kind = 'correction_delta'
) r
GROUP BY r.cluster_id, r.usage_type, r.unit, r.dimensions;

-- name: ListActiveMeterAggregations :many
SELECT meter, aggregation FROM purser.meter_definitions WHERE active = TRUE;

-- name: ReadPrepaidBasis :one
-- What a prepaid amount is computed from besides usage: the subscription's
-- model and period, the tier prices, overrides and operator grant in force, and
-- how many settlements were written from observed_since on (two hours before now
-- when unset). An amount is computed outside the transaction that charges it;
-- that transaction reads this again under its locks and charges only when
-- nothing changed. Every settlement inserts a row, so an equal count means the
-- settled total is still the one the amount was reduced by.
SELECT (CASE WHEN ts.status = 'active' THEN COALESCE(ts.billing_model, 'postpaid') ELSE 'postpaid' END)::text AS billing_model,
       ts.billing_period_start, ts.billing_period_end,
       basis.observed_since::timestamptz AS observed_since,
       (SELECT COUNT(*) FROM purser.prepaid_usage_settlements settlement
        WHERE settlement.tenant_id = ts.tenant_id AND settlement.created_at >= basis.observed_since)::bigint AS settlements,
       md5(concat_ws('|', ts.id, ts.tier_id, tier.tier_name, tier.base_price, tier.currency, tier.metering_enabled,
           (SELECT concat_ws(':', COALESCE(og.base_price::text, '-'), og.waive_usage) FROM purser.subscription_operator_grants og
            WHERE og.subscription_id = ts.id AND (og.expires_at IS NULL OR og.expires_at > NOW())),
           (SELECT string_agg(concat_ws(':', r.meter, r.model, r.currency, r.included_quantity, r.unit_price, r.config::text), ',' ORDER BY r.meter)
            FROM purser.tier_pricing_rules r WHERE r.tier_id = ts.tier_id),
           'overrides',
           (SELECT string_agg(concat_ws(':', o.meter, COALESCE(o.model, '-'), COALESCE(o.currency, '-'),
                   COALESCE(o.included_quantity::text, '-'), COALESCE(o.unit_price::text, '-'), o.config::text), ',' ORDER BY o.meter)
            FROM purser.subscription_pricing_overrides o WHERE o.subscription_id = ts.id)))::text AS prices
FROM purser.tenant_subscriptions ts
JOIN purser.billing_tiers tier ON tier.id = ts.tier_id
CROSS JOIN LATERAL (SELECT COALESCE(sqlc.narg(observed_since)::timestamptz, NOW() - INTERVAL '2 hours') AS observed_since) basis
WHERE ts.tenant_id = sqlc.arg(tenant_id)::text::uuid
ORDER BY ts.created_at DESC
LIMIT 1;

-- name: ReadClusterPriceVersions :one
-- The price versions of the clusters in force at as_of, as one comparable text.
SELECT COALESCE(string_agg(concat_ws(':', history.cluster_id, history.version_id), ',' ORDER BY history.cluster_id, history.version_id), '')::text AS versions
FROM purser.cluster_pricing_history history
WHERE history.cluster_id = ANY(sqlc.arg(cluster_ids)::text[])
  AND history.effective_from <= sqlc.arg(as_of)::timestamptz
  AND (history.effective_to IS NULL OR history.effective_to > sqlc.arg(as_of)::timestamptz);

-- name: GetOpenUsageDraftForPhase :one
-- The open usage invoice (draft or held for manual review) that a switch
-- closing the phase [phase_start, phase_end) turns into the phase's closing
-- document: the one starting at the phase, else the latest one whose period
-- overlaps it, such as a draft written for a provider-anchored period start.
SELECT id::text AS id, period_start::timestamptz AS period_start
FROM purser.billing_invoices
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND document_kind = 'invoice'
  AND base_fee_period_start IS NULL
  AND status IN ('draft', 'manual_review')
  AND period_start IS NOT NULL
  AND period_start < sqlc.arg(phase_end)::timestamptz
  AND COALESCE(period_end, 'infinity'::timestamptz) > sqlc.arg(phase_start)::timestamptz
ORDER BY (period_start = sqlc.arg(phase_start)::timestamptz) DESC, period_start DESC
LIMIT 1;

-- name: GetSplitPeriodStart :one
-- Where the period began that switches between prepaid and postpaid split up
-- to period_start: the start of the earliest of the contiguous documents that
-- closed a phase at a switch, the last of them ending at period_start. A
-- switch from prepaid closes its phase with a prepaid statement flagged
-- closes_prepaid_phase, a switch from postpaid with an invoice flagged
-- closes_postpaid_phase; each switch adds one document to the chain.
WITH RECURSIVE closed_phases AS (
    SELECT period_start::timestamptz AS phase_start, 1 AS depth
    FROM purser.billing_invoices
    WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
      AND period_end = sqlc.arg(period_start)::timestamptz
      AND period_start < sqlc.arg(period_start)::timestamptz
      AND ((document_kind = 'prepaid_statement' AND usage_details->'statement'->>'closes_prepaid_phase' = 'true')
        OR (document_kind = 'invoice' AND usage_details->>'closes_postpaid_phase' = 'true'))
    UNION
    SELECT earlier.period_start::timestamptz, closed_phases.depth + 1
    FROM purser.billing_invoices earlier
    JOIN closed_phases ON earlier.period_end = closed_phases.phase_start
    WHERE earlier.tenant_id = sqlc.arg(tenant_id)::text::uuid
      AND earlier.period_start < closed_phases.phase_start
      AND ((earlier.document_kind = 'prepaid_statement' AND earlier.usage_details->'statement'->>'closes_prepaid_phase' = 'true')
        OR (earlier.document_kind = 'invoice' AND earlier.usage_details->>'closes_postpaid_phase' = 'true'))
      AND closed_phases.depth < 100
)
SELECT phase_start
FROM closed_phases
ORDER BY phase_start
LIMIT 1;

-- name: InsertPrepaidStatement :one
-- A statement is finalized when it is written: nothing is due, so it is paid.
-- It is stated in EUR, the currency of the prepaid balance.
INSERT INTO purser.billing_invoices (
    tenant_id, invoice_number, document_kind, status, currency, amount, due_date, paid_at,
    base_amount, metered_amount, gross_metered_amount, prepaid_credit_applied,
    usage_details, period_start, period_end,
    presentment_amount_cents, presentment_currency, presentment_units_per_eur,
    presentment_reference_date, finalized_at, customer_snapshot, supplier_snapshot, created_at, updated_at
) VALUES (
    sqlc.arg(tenant_id)::text::uuid,
    purser.next_billing_document_number('STM'),
    'prepaid_statement', 'paid', 'EUR', 0,
    sqlc.arg(finalized_at)::timestamptz, sqlc.arg(finalized_at)::timestamptz,
    sqlc.arg(base_amount)::text::numeric, sqlc.arg(metered_amount)::text::numeric,
    sqlc.arg(gross_metered_amount)::text::numeric, 0,
    sqlc.arg(usage_details)::jsonb, sqlc.arg(period_start)::timestamptz, sqlc.arg(period_end)::timestamptz,
    0, 'EUR', 1, sqlc.arg(finalized_at)::date, sqlc.arg(finalized_at)::timestamptz,
    purser.billing_customer_snapshot(sqlc.arg(tenant_id)::text::uuid),
    NULLIF(sqlc.arg(supplier_snapshot)::text, '')::jsonb, NOW(), NOW()
)
ON CONFLICT (tenant_id, period_start) WHERE period_start IS NOT NULL
DO NOTHING
RETURNING id::text AS id, invoice_number;

-- name: ConvertDraftToPrepaidStatement :one
-- An open draft of the period, left by postpaid billing earlier in the period,
-- becomes the period's statement, for the statement's period.
UPDATE purser.billing_invoices
SET invoice_number = purser.next_billing_document_number('STM'),
    document_kind = 'prepaid_statement',
    status = 'paid',
    currency = 'EUR',
    amount = 0,
    due_date = sqlc.arg(finalized_at)::timestamptz,
    paid_at = sqlc.arg(finalized_at)::timestamptz,
    base_amount = sqlc.arg(base_amount)::text::numeric,
    metered_amount = sqlc.arg(metered_amount)::text::numeric,
    gross_metered_amount = sqlc.arg(gross_metered_amount)::text::numeric,
    prepaid_credit_applied = 0,
    usage_details = sqlc.arg(usage_details)::jsonb,
    period_start = sqlc.arg(period_start)::timestamptz,
    period_end = sqlc.arg(period_end)::timestamptz,
    presentment_amount_cents = 0,
    presentment_currency = 'EUR',
    presentment_units_per_eur = 1,
    presentment_reference_date = sqlc.arg(finalized_at)::date,
    finalized_at = sqlc.arg(finalized_at)::timestamptz,
    customer_snapshot = purser.billing_customer_snapshot(tenant_id),
    supplier_snapshot = NULLIF(sqlc.arg(supplier_snapshot)::text, '')::jsonb,
    updated_at = NOW()
WHERE id = sqlc.arg(invoice_id)::text::uuid
  AND tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND status IN ('draft', 'manual_review')
RETURNING id::text AS id, invoice_number;

-- name: SumPrepaidUsageSettlementsForStatement :one
-- What prepaid usage settlements took from the balance for usage of billing
-- periods starting inside [period_start, period_end), of the settlements written
-- from settled_from on and before settled_before when set.
SELECT COALESCE(SUM(amount_micro), 0)::bigint AS amount_micro,
       COUNT(*)::bigint AS settlements
FROM purser.prepaid_usage_settlements
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND billing_period_start >= sqlc.arg(period_start)::timestamptz
  AND billing_period_start < sqlc.arg(period_end)::timestamptz
  AND (sqlc.narg(settled_from)::timestamptz IS NULL OR created_at >= sqlc.narg(settled_from)::timestamptz)
  AND (sqlc.narg(settled_before)::timestamptz IS NULL OR created_at < sqlc.narg(settled_before)::timestamptz);

-- name: GetPrepaidStatementLedger :one
-- Balance movements a statement states: everything posted since the period
-- start and since its end, and the top-ups and usage deductions posted inside
-- the period. posted_from and posted_before split the read: the movements
-- before a time no open transaction can still post at are read ahead, and only
-- the later ones under the prepaid balance lock.
SELECT COALESCE(SUM(amount_cents), 0)::bigint AS since_period_start_cents,
       COALESCE(SUM(amount_cents) FILTER (WHERE created_at >= sqlc.arg(period_end)::timestamptz), 0)::bigint AS since_period_end_cents,
       COALESCE(SUM(amount_cents) FILTER (
           WHERE created_at < sqlc.arg(period_end)::timestamptz AND transaction_type = 'topup'
       ), 0)::bigint AS topup_cents,
       COUNT(*) FILTER (
           WHERE created_at < sqlc.arg(period_end)::timestamptz AND transaction_type = 'topup'
       )::bigint AS topups,
       COALESCE(SUM(amount_cents) FILTER (
           WHERE created_at < sqlc.arg(period_end)::timestamptz AND reference_type = 'usage_summary'
       ), 0)::bigint AS usage_cents
FROM purser.balance_transactions
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND created_at >= GREATEST(sqlc.arg(period_start)::timestamptz, sqlc.narg(posted_from)::timestamptz)
  AND (sqlc.narg(posted_before)::timestamptz IS NULL OR created_at < sqlc.narg(posted_before)::timestamptz);

-- name: InsertPrepaidStatementFeeTransaction :exec
-- The period's monthly fees a prepaid statement charged to the balance; the
-- statement is the reference, so the charge is written once.
INSERT INTO purser.balance_transactions (
    tenant_id, amount_cents, balance_after_cents, transaction_type, description,
    reference_id, reference_type, actor_kind, created_at
) VALUES (
    sqlc.arg(tenant_id)::text::uuid, sqlc.arg(amount_cents), sqlc.arg(balance_after_cents),
    'usage', sqlc.arg(description), sqlc.arg(statement_id)::text::uuid, 'prepaid_statement_fees',
    'system', NOW()
);

-- name: EnqueuePrepaidStatementEmail :exec
INSERT INTO purser.invoice_email_outbox
    (invoice_id, tenant_id, recipient, notification_type, reminder_stage)
VALUES (
    sqlc.arg(invoice_id)::text::uuid,
    sqlc.arg(tenant_id)::text::uuid,
    sqlc.arg(recipient),
    'prepaid_statement',
    0
)
ON CONFLICT (invoice_id, notification_type, reminder_stage) DO NOTHING;

-- name: GetPrepaidStatement :one
SELECT invoice_number, status, period_start, period_end,
       metered_amount::float8 AS metered_amount,
       usage_details
FROM purser.billing_invoices
WHERE id = sqlc.arg(invoice_id)::text::uuid
  AND tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND document_kind = 'prepaid_statement';

-- name: GetPrepaidStatementDocument :one
-- A statement is issued when it is finalized; a statement converted from a
-- draft keeps the draft's created_at. It states the parties recorded when it
-- was finalized; a statement finalized without them states the current ones.
SELECT invoice.invoice_number, invoice.status,
       COALESCE(invoice.finalized_at, invoice.created_at, NOW()) AS issued_at, invoice.retention_until,
       invoice.period_start, invoice.period_end,
       invoice.usage_details,
       COALESCE(invoice.customer_snapshot->>'email', subscription.billing_email, '')::text AS customer_email,
       COALESCE(invoice.customer_snapshot->>'name', subscription.billing_name, '')::text AS customer_name,
       COALESCE(invoice.customer_snapshot->>'company', subscription.billing_company, '')::text AS customer_company,
       COALESCE(invoice.customer_snapshot->>'address', subscription.billing_address::text, '')::text AS customer_address,
       COALESCE(invoice.customer_snapshot->>'vat_number', subscription.tax_id, '')::text AS customer_vat,
       (invoice.supplier_snapshot IS NOT NULL)::boolean AS has_supplier_snapshot,
       COALESCE(invoice.supplier_snapshot->>'name', '')::text AS supplier_name,
       COALESCE(invoice.supplier_snapshot->>'address', '')::text AS supplier_address,
       COALESCE(invoice.supplier_snapshot->>'vat_number', '')::text AS supplier_vat_number,
       COALESCE(invoice.supplier_snapshot->>'registration_number', '')::text AS supplier_registration_number
FROM purser.billing_invoices invoice
LEFT JOIN purser.tenant_subscriptions subscription ON subscription.tenant_id = invoice.tenant_id
WHERE invoice.id = sqlc.arg(document_id)::text::uuid
  AND invoice.tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND invoice.document_kind = 'prepaid_statement';

-- name: GetSubscriptionPrepaidPhase :one
-- The subscription facts that decide a prepaid phase and its statement, and
-- the database clock that usage record receipt times are written with.
SELECT billing_model, status, billing_email,
       billing_period_start, billing_period_end, mollie_next_payment_date,
       stripe_subscription_id, mollie_subscription_id,
       NOW()::timestamptz AS database_now
FROM purser.tenant_subscriptions
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: StartBillingPhase :execrows
-- A switch between prepaid and postpaid closed the current phase at
-- period_start: the next phase's period runs from there.
UPDATE purser.tenant_subscriptions
SET billing_period_start = sqlc.arg(period_start)::timestamp,
    billing_period_end = sqlc.arg(period_end)::timestamp,
    next_billing_date = sqlc.arg(period_end)::timestamp,
    updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: InsertCollectionCarryBalanceTransaction :exec
-- Postpaid charges left below the collection minimum when a switch to
-- prepaid closed the postpaid phase, charged to the prepaid balance; the
-- closing invoice is the reference, so the charge is written once.
INSERT INTO purser.balance_transactions (
    tenant_id, amount_cents, balance_after_cents, transaction_type, description,
    reference_id, reference_type, actor_kind, created_at
) VALUES (
    sqlc.arg(tenant_id)::text::uuid, sqlc.arg(amount_cents), sqlc.arg(balance_after_cents),
    'usage', sqlc.arg(description), sqlc.arg(invoice_id)::text::uuid, 'collection_carry',
    'system', NOW()
);

-- name: GetSubscriptionForPhaseClose :one
-- The columns ListSubscriptionsDueForInvoice returns, for a tenant whose
-- postpaid phase a switch to prepaid closes, in any subscription status.
SELECT ts.tenant_id::text AS tenant_id,
       ts.billing_email,
       ts.tier_id,
       CASE WHEN EXISTS (SELECT 1 FROM purser.tenant_billing_closures closure WHERE closure.tenant_id=ts.tenant_id) THEN 'suspended' ELSE ts.status END::text AS status,
       ts.billing_period_start,
       ts.billing_period_end,
       ts.mollie_next_payment_date,
       ts.stripe_subscription_id,
       ts.mollie_subscription_id,
       ts.payment_method,
       ts.stripe_customer_id,
       ts.presentment_currency::text AS presentment_currency,
       EXISTS (
           SELECT 1 FROM purser.mollie_customers mc WHERE mc.tenant_id = ts.tenant_id
       )::boolean AS has_mollie_customer,
       bt.tier_name,
       bt.display_name,
       bt.billing_period,
       ts.billing_model
FROM purser.tenant_subscriptions ts
JOIN purser.billing_tiers bt ON ts.tier_id = bt.id
WHERE ts.tenant_id = sqlc.arg(tenant_id)::text::uuid;

-- name: ListPrepaidDoubleCharges :many
-- Finalized usage invoices whose period holds prepaid usage settlements: the
-- tenant was prepaid during the period, and usage its prepaid balance had
-- already paid was rated again on the invoice. Invoices that leave
-- prepaid-settled usage out record prepaid_settled_usage_excluded and are not
-- listed. usage_amount is the invoice's usage lines without base and monthly
-- cluster fees.
SELECT invoice.id::text AS invoice_id,
       invoice.tenant_id::text AS tenant_id,
       invoice.invoice_number,
       invoice.status,
       invoice.period_start::timestamptz AS period_start,
       invoice.period_end::timestamptz AS period_end,
       invoice.amount::text AS amount,
       invoice.prepaid_credit_applied::text AS prepaid_credit_applied,
       COALESCE(invoice.presentment_currency, invoice.currency)::text AS presentment_currency,
       COALESCE(invoice.presentment_amount_cents, ROUND(invoice.amount * 100)::bigint)::bigint AS presentment_amount_cents,
       settled.amount_micro::bigint AS settled_micro,
       COALESCE(lines.usage_amount, 0)::text AS usage_amount
FROM purser.billing_invoices invoice
JOIN LATERAL (
    SELECT SUM(settlement.amount_micro) AS amount_micro
    FROM purser.prepaid_usage_settlements settlement
    WHERE settlement.tenant_id = invoice.tenant_id
      AND settlement.billing_period_start >= invoice.period_start
      AND settlement.billing_period_start < invoice.period_end
) settled ON settled.amount_micro IS NOT NULL
LEFT JOIN LATERAL (
    SELECT SUM(line.amount) AS usage_amount
    FROM purser.invoice_line_items line
    WHERE line.invoice_id = invoice.id
      AND line.line_key <> 'base_subscription'
      AND line.pricing_source <> 'cluster_monthly'
) lines ON TRUE
WHERE invoice.document_kind = 'invoice'
  AND invoice.period_start IS NOT NULL
  AND invoice.period_end IS NOT NULL
  AND invoice.base_fee_period_start IS NULL
  AND invoice.status NOT IN ('draft', 'manual_review', 'cancelled')
  AND invoice.usage_details->>'prepaid_settled_usage_excluded' IS NULL
  AND (NOT sqlc.arg(filter_tenant)::boolean OR invoice.tenant_id = sqlc.arg(tenant_id)::text::uuid)
ORDER BY invoice.period_start, invoice.tenant_id, invoice.id
LIMIT sqlc.arg(result_limit)::integer;

-- name: ReadDatabaseClock :one
SELECT NOW()::timestamptz AS now;
