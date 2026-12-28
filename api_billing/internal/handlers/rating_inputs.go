package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"frameworks/api_billing/internal/appconfig"
	"frameworks/api_billing/internal/billing"
	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/pricing"
	"frameworks/api_billing/internal/rating"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/models"
)

// buildRatingInputFromSummary turns a single UsageSummary into a rating.Input.
// Used by the per-event prepaid deduction path. BasePrice is zero; per-event
// deductions never re-charge the monthly base fee.
//
// rules is the rule set the rating engine should apply. For tenant-tier
// pricing it is tier.Rules; for cluster-aware pricing it is the result of
// pricing.ResolveClusterPricing for summary.ClusterID. The usage map is seeded
// from the summary fields Purser currently understands; rating itself stays
// rule-driven so new persisted usage_records can be priced without changing
// this helper.
func buildRatingInputFromSummary(summary models.UsageSummary, currency string, rules []rating.Rule) rating.Input {
	usage := map[rating.Meter]decimal.Decimal{}
	quantities := make([]rating.DimensionedQuantity, 0, len(summary.Meters)+len(summary.UsageAdjustments))
	for _, meter := range summary.Meters {
		dimensions := make(map[string]string, len(meter.Dimensions))
		for key, raw := range meter.Dimensions {
			if value, ok := raw.(string); ok {
				dimensions[key] = value
			}
		}
		quantities = append(quantities, rating.DimensionedQuantity{
			Meter: rating.Meter(meter.Meter), Unit: meter.Unit,
			Dimensions: dimensions, Quantity: decimal.NewFromFloat(meter.Quantity),
		})
	}
	for meter, value := range buildUsageDataFromSummary(summary) {
		m := rating.Meter(meter)
		if !rating.ValidMeter(m) {
			continue
		}
		usage[m] = decimal.NewFromFloat(value)
	}
	for _, adj := range summary.UsageAdjustments {
		m := rating.Meter(adj.UsageType)
		if !rating.ValidMeter(m) {
			continue
		}
		delta := decimal.NewFromFloat(adj.DeltaValue)
		usage[m] = usage[m].Add(delta)
		dimensions := make(map[string]string, len(adj.Dimensions))
		for key, raw := range adj.Dimensions {
			if value, ok := raw.(string); ok {
				dimensions[key] = value
			}
		}
		quantities = append(quantities, rating.DimensionedQuantity{
			Meter: m, Unit: adj.Unit, Dimensions: dimensions, Quantity: delta,
		})
	}

	return rating.Input{
		Currency:          currency,
		BasePrice:         decimal.Zero,
		Rules:             rules,
		Usage:             usage,
		Quantities:        quantities,
		WaiveUsageCharges: appconfig.Runtime().WaiveUsageCharges,
	}
}

func buildRatingInputFromCanonicalUsage(rows []canonicalUsageDelta, currency string, rules []rating.Rule) rating.Input {
	usage := map[rating.Meter]decimal.Decimal{}
	quantities := make([]rating.DimensionedQuantity, 0, len(rows))
	for _, row := range rows {
		m := rating.Meter(row.usageType)
		if !rating.ValidMeter(m) {
			continue
		}
		delta := decimal.NewFromFloat(row.usageValue)
		usage[m] = usage[m].Add(delta)
		dimensions := make(map[string]string, len(row.dimensions))
		for key, raw := range row.dimensions {
			if value, ok := raw.(string); ok {
				dimensions[key] = value
			}
		}
		quantities = append(quantities, rating.DimensionedQuantity{
			Meter: m, Unit: row.unit, Dimensions: dimensions, Quantity: delta,
		})
	}
	return rating.Input{
		Currency:          currency,
		BasePrice:         decimal.Zero,
		Rules:             rules,
		Usage:             usage,
		Quantities:        quantities,
		WaiveUsageCharges: appconfig.Runtime().WaiveUsageCharges,
	}
}

// persistInvoiceLineItems upserts every line in result onto the invoice. Each
// row is keyed by (invoice_id, line_key); the UNIQUE index makes re-rating a
// draft idempotent. tenantID is denormalized into every row so financial-audit
// reads can filter by tenant per the cross-service tenant rule. Finalized
// invoices are guarded at the call site.
//
// Cluster context (cluster_id, cluster_kind, cluster_owner_tenant_id,
// pricing_source, operator_credit_cents, platform_fee_cents,
// price_version_id) is written from the pricedLine fields. Tenant-scoped
// lines (base_subscription) write NULLs for the cluster columns.
func persistInvoiceLineItems(ctx context.Context, db purserdb.DBTX, invoiceID, tenantID string, result *clusterRatingResult) error {
	if invoiceID == "" {
		return errors.New("persistInvoiceLineItems: empty invoice_id")
	}
	if tenantID == "" {
		return errors.New("persistInvoiceLineItems: empty tenant_id")
	}
	if result == nil {
		return errors.New("persistInvoiceLineItems: nil result")
	}
	keys, err := writeInvoiceLineItems(ctx, db, invoiceID, tenantID, append([]pricedLine{result.BaseLine}, result.UsageLines...))
	if err != nil {
		return err
	}
	if err = purserdb.New(db).DeleteOtherInvoiceLineItems(ctx, purserdb.DeleteOtherInvoiceLineItemsParams{
		InvoiceID: invoiceID, TenantID: tenantID, LineKeys: keys,
	}); err != nil {
		return fmt.Errorf("delete stale invoice lines: %w", err)
	}
	return nil
}

// writeInvoiceLineItems adds or replaces lines of a document in one statement
// and returns their keys.
func writeInvoiceLineItems(ctx context.Context, db purserdb.DBTX, invoiceID, tenantID string, priced []pricedLine) ([]string, error) {
	// A line key names one row; the last line of a key is the one that stands.
	byKey := make(map[string]int, len(priced))
	var all []pricedLine
	for _, pl := range priced {
		if at, repeated := byKey[pl.LineKey]; repeated {
			all[at] = pl
			continue
		}
		byKey[pl.LineKey] = len(all)
		all = append(all, pl)
	}
	lines := purserdb.UpsertInvoiceLineItemsParams{InvoiceID: invoiceID, TenantID: tenantID}
	optionalUUID := func(id *uuid.UUID) string {
		if id == nil {
			return ""
		}
		return id.String()
	}
	optionalText := func(value *string) string {
		if value == nil {
			return ""
		}
		return *value
	}
	for _, pl := range all {
		pricingSource := string(pl.PricingSource)
		if pricingSource == "" {
			pricingSource = string(pricing.SourceTier)
		}
		dimensions := pl.Dimensions
		if dimensions == nil {
			dimensions = map[string]string{}
		}
		dimensionsJSON, err := json.Marshal(dimensions)
		if err != nil {
			return nil, fmt.Errorf("marshal line dimensions %q: %w", pl.LineKey, err)
		}
		lines.LineKeys = append(lines.LineKeys, pl.LineKey)
		lines.Meters = append(lines.Meters, string(pl.Meter))
		lines.Units = append(lines.Units, pl.Unit)
		lines.Dimensions = append(lines.Dimensions, string(dimensionsJSON))
		lines.Descriptions = append(lines.Descriptions, pl.Description)
		lines.Quantities = append(lines.Quantities, pl.Quantity.String())
		lines.IncludedQuantities = append(lines.IncludedQuantities, pl.IncludedQuantity.String())
		lines.BillableQuantities = append(lines.BillableQuantities, pl.BillableQuantity.String())
		lines.UnitPrices = append(lines.UnitPrices, pl.UnitPrice.String())
		lines.Amounts = append(lines.Amounts, pl.Amount.Round(2).String())
		lines.Currencies = append(lines.Currencies, pl.Currency)
		lines.ClusterIds = append(lines.ClusterIds, optionalText(pl.ClusterID))
		lines.ClusterKinds = append(lines.ClusterKinds, optionalText(pl.ClusterKind))
		lines.ClusterOwnerTenantIds = append(lines.ClusterOwnerTenantIds, optionalUUID(pl.ClusterOwnerTenantID))
		lines.PricingSources = append(lines.PricingSources, pricingSource)
		lines.OperatorCreditCents = append(lines.OperatorCreditCents, pl.OperatorCreditCents)
		lines.PlatformFeeCents = append(lines.PlatformFeeCents, pl.PlatformFeeCents)
		lines.PriceVersionIds = append(lines.PriceVersionIds, optionalUUID(pl.PriceVersionID))
	}
	if err := purserdb.New(db).UpsertInvoiceLineItems(ctx, lines); err != nil {
		return nil, fmt.Errorf("upsert invoice lines: %w", err)
	}
	return lines.LineKeys, nil
}

// withTx runs fn inside a single SQL transaction, committing on nil error and
// rolling back otherwise. Used by invoice writes so totals and line items move
// together. The whole transaction is replayed on serialization, deadlock, and
// Yugabyte schema-version conflicts, so fn must be safe to run more than once
// and must keep effects outside the database until withTx returns.
func withTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	return database.WithRetryablePostgresTx(ctx, db, nil, fn)
}

// errTxReadOnlyExit ends a retryable transaction closure on an early exit that
// wrote nothing, so the helper rolls back instead of committing. Callers clear
// it with errors.Is after the helper returns.
var errTxReadOnlyExit = errors.New("transaction closure exited without writes")

// _ exists only to keep the billing import alive when build tags excise the
// rest of the file. Refer to billing.EffectiveTier for the resolver context.
var _ = billing.EffectiveTier{}
