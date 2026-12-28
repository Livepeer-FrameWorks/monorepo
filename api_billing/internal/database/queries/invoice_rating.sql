-- name: UpsertInvoiceLineItems :exec
-- Every line of a document in one statement: its writer may hold the tenant's
-- subscription and balance rows. Line keys are distinct. An empty string in a
-- nullable column's array stands for NULL.
INSERT INTO purser.invoice_line_items (
    invoice_id, tenant_id, line_key, meter, unit, dimensions, description,
    quantity, included_quantity, billable_quantity,
    unit_price, amount, currency,
    cluster_id, cluster_kind, cluster_owner_tenant_id,
    pricing_source, operator_credit_cents, platform_fee_cents,
    price_version_id, created_at, updated_at
)
SELECT sqlc.arg(invoice_id)::text::uuid, sqlc.arg(tenant_id)::text::uuid,
       line.line_key, NULLIF(line.meter, ''), line.unit, line.dimensions::jsonb, line.description,
       line.quantity::numeric, line.included_quantity::numeric, line.billable_quantity::numeric,
       line.unit_price::numeric, line.amount::numeric, line.currency,
       NULLIF(line.cluster_id, ''), NULLIF(line.cluster_kind, ''), NULLIF(line.cluster_owner_tenant_id, '')::uuid,
       line.pricing_source, line.operator_credit_cents, line.platform_fee_cents,
       NULLIF(line.price_version_id, '')::uuid, NOW(), NOW()
FROM (
    SELECT unnest(sqlc.arg(line_keys)::text[]) AS line_key,
           unnest(sqlc.arg(meters)::text[]) AS meter,
           unnest(sqlc.arg(units)::text[]) AS unit,
           unnest(sqlc.arg(dimensions)::text[]) AS dimensions,
           unnest(sqlc.arg(descriptions)::text[]) AS description,
           unnest(sqlc.arg(quantities)::text[]) AS quantity,
           unnest(sqlc.arg(included_quantities)::text[]) AS included_quantity,
           unnest(sqlc.arg(billable_quantities)::text[]) AS billable_quantity,
           unnest(sqlc.arg(unit_prices)::text[]) AS unit_price,
           unnest(sqlc.arg(amounts)::text[]) AS amount,
           unnest(sqlc.arg(currencies)::text[]) AS currency,
           unnest(sqlc.arg(cluster_ids)::text[]) AS cluster_id,
           unnest(sqlc.arg(cluster_kinds)::text[]) AS cluster_kind,
           unnest(sqlc.arg(cluster_owner_tenant_ids)::text[]) AS cluster_owner_tenant_id,
           unnest(sqlc.arg(pricing_sources)::text[]) AS pricing_source,
           unnest(sqlc.arg(operator_credit_cents)::bigint[]) AS operator_credit_cents,
           unnest(sqlc.arg(platform_fee_cents)::bigint[]) AS platform_fee_cents,
           unnest(sqlc.arg(price_version_ids)::text[]) AS price_version_id
) line
ON CONFLICT (invoice_id, line_key) DO UPDATE SET
    meter = EXCLUDED.meter,
    unit = EXCLUDED.unit,
    dimensions = EXCLUDED.dimensions,
    description = EXCLUDED.description,
    quantity = EXCLUDED.quantity,
    included_quantity = EXCLUDED.included_quantity,
    billable_quantity = EXCLUDED.billable_quantity,
    unit_price = EXCLUDED.unit_price,
    amount = EXCLUDED.amount,
    currency = EXCLUDED.currency,
    cluster_id = EXCLUDED.cluster_id,
    cluster_kind = EXCLUDED.cluster_kind,
    cluster_owner_tenant_id = EXCLUDED.cluster_owner_tenant_id,
    pricing_source = EXCLUDED.pricing_source,
    operator_credit_cents = EXCLUDED.operator_credit_cents,
    platform_fee_cents = EXCLUDED.platform_fee_cents,
    price_version_id = EXCLUDED.price_version_id,
    updated_at = NOW();

-- name: DeleteOtherInvoiceLineItems :exec
DELETE FROM purser.invoice_line_items
WHERE invoice_id = sqlc.arg(invoice_id)::text::uuid
  AND tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND line_key <> ALL(sqlc.arg(line_keys)::text[]);

-- name: GetMarketplacePlatformFeeBps :one
SELECT fee_basis_points
FROM purser.platform_fee_policy
WHERE cluster_kind = 'third_party_marketplace'
  AND effective_to IS NULL
  AND (cluster_owner_tenant_id = sqlc.arg(owner_id) OR cluster_owner_tenant_id IS NULL)
  AND (pricing_source IS NULL OR pricing_source = sqlc.arg(pricing_source))
ORDER BY (cluster_owner_tenant_id = sqlc.arg(owner_id)) DESC,
         (pricing_source = sqlc.arg(pricing_source)) DESC,
         effective_from DESC
LIMIT 1;

-- name: UpsertManualReviewInvoice :one
-- An existing draft is updated without proposing an insert (UpsertInvoiceDraft).
WITH updated AS (
    UPDATE purser.billing_invoices open_draft SET
        amount = sqlc.arg(amount)::text::numeric, status = 'manual_review', due_date = sqlc.arg(due_date),
        base_amount = sqlc.arg(base_amount)::text::numeric, metered_amount = sqlc.arg(metered_amount)::text::numeric,
        period_end = sqlc.arg(period_end), gross_metered_amount = sqlc.arg(gross_metered_amount)::text::numeric, updated_at = NOW()
    WHERE open_draft.tenant_id = sqlc.arg(tenant_id)::text::uuid
      AND open_draft.period_start = sqlc.arg(period_start)
      AND open_draft.status IN ('draft', 'manual_review')
    RETURNING open_draft.id
), inserted AS (
    INSERT INTO purser.billing_invoices (
        id, tenant_id, amount, currency, status, due_date,
        base_amount, metered_amount, prepaid_credit_applied, usage_details,
        period_start, period_end, gross_metered_amount, created_at, updated_at
    )
    SELECT gen_random_uuid(), sqlc.arg(tenant_id)::text::uuid,
           sqlc.arg(amount)::text::numeric, sqlc.arg(currency), 'manual_review', sqlc.arg(due_date),
           sqlc.arg(base_amount)::text::numeric, sqlc.arg(metered_amount)::text::numeric,
           sqlc.arg(prepaid_credit_applied)::text::numeric, '{}'::jsonb,
           sqlc.arg(period_start), sqlc.arg(period_end),
           sqlc.arg(gross_metered_amount)::text::numeric, NOW(), NOW()
    WHERE NOT EXISTS (SELECT 1 FROM updated)
    ON CONFLICT (tenant_id, period_start) WHERE period_start IS NOT NULL
    DO UPDATE SET
        amount = EXCLUDED.amount,
        status = 'manual_review',
        due_date = EXCLUDED.due_date,
        base_amount = EXCLUDED.base_amount,
        metered_amount = EXCLUDED.metered_amount,
        period_end = EXCLUDED.period_end,
        gross_metered_amount = EXCLUDED.gross_metered_amount,
        updated_at = NOW()
    WHERE purser.billing_invoices.status IN ('draft', 'manual_review')
    RETURNING purser.billing_invoices.id
)
SELECT id FROM updated UNION ALL SELECT id FROM inserted;
