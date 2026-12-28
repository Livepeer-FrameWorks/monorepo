-- name: GetInvoiceTaxProfile :one
SELECT purser.billing_customer_snapshot(tenant_id)::jsonb AS customer_snapshot,
       COALESCE(billing_email,'')::text AS email, COALESCE(billing_name,'')::text AS name,
       COALESCE(billing_company,'')::text AS company, COALESCE(tax_id,'')::text AS vat_number,
       COALESCE(billing_address,'{}'::jsonb)::jsonb AS address, billing_customer_type::text AS customer_type
FROM purser.tenant_subscriptions
WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid FOR SHARE;

-- name: FreezeInvoiceTax :execrows
UPDATE purser.billing_invoices SET
 net_eur_cents=sqlc.arg(net_eur_cents),vat_eur_cents=sqlc.arg(vat_eur_cents),gross_eur_cents=sqlc.arg(gross_eur_cents),
 document_net_minor=sqlc.arg(document_net_minor),document_vat_minor=sqlc.arg(document_vat_minor),document_gross_minor=sqlc.arg(document_gross_minor),
 tax_status=sqlc.arg(tax_status),tax_policy_version=sqlc.arg(tax_policy_version),
 tax_decision=sqlc.arg(tax_decision)::jsonb,tax_summary=sqlc.arg(tax_summary)::jsonb,tax_point_at=sqlc.arg(tax_point_at),
 customer_snapshot=sqlc.arg(customer_snapshot)::jsonb,supplier_snapshot=sqlc.arg(supplier_snapshot)::jsonb
WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid AND id=sqlc.arg(invoice_id)::text::uuid
 AND document_kind='invoice' AND tax_status NOT IN ('ready','no_supply');

-- name: ListInvoiceTaxLines :many
SELECT id::text AS id,line_key,ROUND(amount*100)::bigint AS net_eur_cents
FROM purser.invoice_line_items WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid AND invoice_id=sqlc.arg(invoice_id)::text::uuid
ORDER BY line_key,id;

-- name: FreezeInvoiceLinesTax :execrows
UPDATE purser.invoice_line_items item SET net_eur_cents=line.net,vat_eur_cents=line.vat,
 gross_eur_cents=line.net+line.vat,vat_rate_bps=line.rate_bps,tax_treatment=line.treatment,tax_point_at=sqlc.arg(tax_point_at)
FROM (
    SELECT unnest(sqlc.arg(ids)::text[])::uuid AS id,
           unnest(sqlc.arg(net_eur_cents)::bigint[]) AS net,
           unnest(sqlc.arg(vat_eur_cents)::bigint[]) AS vat,
           unnest(sqlc.arg(vat_rate_bps)::integer[]) AS rate_bps,
           unnest(sqlc.arg(tax_treatments)::text[]) AS treatment
) line
WHERE item.tenant_id=sqlc.arg(tenant_id)::text::uuid AND item.invoice_id=sqlc.arg(invoice_id)::text::uuid AND item.id=line.id;

-- name: ResolveInvoiceTaxReview :execrows
UPDATE purser.crypto_accounting_anomalies
SET status='resolved',resolved_at=NOW(),resolution_note='Invoice tax assessment completed'
WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid
  AND kind='invoice_tax_review' AND reference_type='invoice'
  AND reference_id=sqlc.arg(invoice_id)::text AND status='open';

-- name: ResolveBillingPhaseTaxReview :execrows
UPDATE purser.crypto_accounting_anomalies
SET status='resolved',resolved_at=NOW(),resolution_note='Billing phase invoice tax assessment completed'
WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid
  AND kind='invoice_tax_review' AND reference_type='billing_phase'
  AND reference_id=sqlc.arg(reference_id)::text AND status='open';
