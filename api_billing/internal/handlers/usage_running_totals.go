package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/rating"

	"github.com/shopspring/decimal"
)

// runningTotalsStep is how much usage a draft re-reads at most before it is
// counted into the running totals, on top of billingBasisMargin.
const runningTotalsStep = time.Hour

// usageTotalKey is one group of a phase's usage. Dimensions is PostgreSQL's
// text of the jsonb value, which is the same for equal values.
type usageTotalKey struct {
	ClusterID  string `json:"cluster_id"`
	UsageType  string `json:"usage_type"`
	Unit       string `json:"unit"`
	Dimensions string `json:"dimensions"`
}

// usageTotal carries both ways a meter can aggregate, as exact decimals.
type usageTotal struct {
	usageTotalKey
	Sum  decimal.Decimal `json:"sum"`
	Peak decimal.Decimal `json:"peak"`
}

type usageTotals map[usageTotalKey]usageTotal

func (t usageTotals) add(rows []purserdb.SumPhaseUsageReceivedBetweenRow) error {
	for _, row := range rows {
		key := usageTotalKey{ClusterID: row.ClusterID, UsageType: row.UsageType, Unit: row.Unit, Dimensions: row.Dimensions}
		sum, err := decimal.NewFromString(row.Total)
		if err != nil {
			return fmt.Errorf("decode %s total: %w", row.UsageType, err)
		}
		peak, err := decimal.NewFromString(row.Peak)
		if err != nil {
			return fmt.Errorf("decode %s peak: %w", row.UsageType, err)
		}
		if held, ok := t[key]; ok {
			sum, peak = held.Sum.Add(sum), decimal.Max(held.Peak, peak)
		}
		t[key] = usageTotal{usageTotalKey: key, Sum: sum, Peak: peak}
	}
	return nil
}

// collectRunningPhaseUsage returns what collectPhaseUsage returns for the open
// phase of a tenant, reading only recent usage. Usage records and corrections
// never change once written and are dated when their transaction began, so the
// ones dated before now less billingBasisMargin are complete; their totals are
// kept in usage_running_totals and extended as time passes. The totals are
// sums and maxima of exact decimals, so counting in steps changes nothing.
// Closing invoices read the whole phase and do not depend on these totals.
func collectRunningPhaseUsage(ctx context.Context, db purserdb.DBTX, tenantID string, phase usagePhase, now time.Time) (map[string]map[string]float64, map[string][]rating.DimensionedQuantity, error) {
	queries := purserdb.New(db)
	totals := usageTotals{}
	countedBefore := time.Unix(0, 0).UTC()
	saved, err := queries.GetUsageRunningTotals(ctx, purserdb.GetUsageRunningTotalsParams{
		TenantID: tenantID, WindowStart: phase.start, WindowEnd: phase.end, ChainFrom: phase.splitStart(),
	})
	var readVersion sql.NullTime
	switch {
	case err == nil:
		readVersion = sql.NullTime{Time: saved.UpdatedAt, Valid: true}
		if !saved.SameWindow {
			break
		}
		var held []usageTotal
		if err = json.Unmarshal(saved.Totals, &held); err != nil {
			return nil, nil, fmt.Errorf("decode running usage totals: %w", err)
		}
		for _, total := range held {
			totals[total.usageTotalKey] = total
		}
		countedBefore = saved.CountedBefore
	case !errors.Is(err, sql.ErrNoRows):
		return nil, nil, fmt.Errorf("read running usage totals: %w", err)
	}
	read := func(from time.Time, before sql.NullTime) error {
		rows, readErr := queries.SumPhaseUsageReceivedBetween(ctx, purserdb.SumPhaseUsageReceivedBetweenParams{
			TenantID: tenantID, WindowStart: phase.start, WindowEnd: phase.end, ChainFrom: phase.splitStart(),
			ReceivedFrom: from, ReceivedBefore: before,
		})
		if readErr != nil {
			return fmt.Errorf("sum recent usage: %w", readErr)
		}
		return totals.add(rows)
	}
	if complete := now.Add(-billingBasisMargin); complete.Sub(countedBefore) >= runningTotalsStep {
		if err = read(countedBefore, sql.NullTime{Time: complete, Valid: true}); err != nil {
			return nil, nil, err
		}
		encoded, encodeErr := json.Marshal(slices.Collect(maps.Values(totals)))
		if encodeErr != nil {
			return nil, nil, fmt.Errorf("encode running usage totals: %w", encodeErr)
		}
		if encoded == nil || len(totals) == 0 {
			encoded = []byte("[]")
		}
		if err = queries.SaveUsageRunningTotals(ctx, purserdb.SaveUsageRunningTotalsParams{
			TenantID: tenantID, WindowStart: phase.start, WindowEnd: phase.end, ChainFrom: phase.splitStart(),
			CountedBefore: complete, Totals: encoded, ReadVersion: readVersion,
		}); err != nil {
			return nil, nil, fmt.Errorf("save running usage totals: %w", err)
		}
		countedBefore = complete
	}
	if err = read(countedBefore, sql.NullTime{}); err != nil {
		return nil, nil, err
	}
	meters, err := queries.ListActiveMeterAggregations(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list meter aggregations: %w", err)
	}
	aggregations := make(map[string]string, len(meters))
	for _, meter := range meters {
		aggregations[meter.Meter] = meter.Aggregation
	}
	return totals.aggregate(aggregations)
}

// aggregate shapes the totals the way CollectPhaseUsage and
// CollectPhaseDimensionedUsage do: per cluster and meter, and per meter
// dimension for the active meters.
func (t usageTotals) aggregate(aggregations map[string]string) (map[string]map[string]float64, map[string][]rating.DimensionedQuantity, error) {
	type meterKey struct{ clusterID, usageType string }
	exact := map[meterKey]decimal.Decimal{}
	dimensioned := map[string][]rating.DimensionedQuantity{}
	for key, total := range t {
		if aggregation, active := aggregations[key.UsageType]; active {
			value := total.Sum
			if aggregation == "max" {
				value = total.Peak
			}
			quantity, err := dimensionedQuantity(key.UsageType, key.Unit, json.RawMessage(key.Dimensions), value.InexactFloat64())
			if err != nil {
				return nil, nil, err
			}
			dimensioned[key.ClusterID] = append(dimensioned[key.ClusterID], quantity)
		}
		meter := meterKey{key.ClusterID, key.UsageType}
		held, counted := exact[meter]
		switch key.UsageType {
		case "unique_users", "total_streams", "total_viewers", "unique_users_period":
		case "peak_bandwidth_mbps", "max_viewers":
			if !counted {
				held = total.Peak
			}
			exact[meter] = decimal.Max(held, total.Peak)
		default:
			exact[meter] = held.Add(total.Sum)
		}
	}
	perCluster := map[string]map[string]float64{}
	for meter, value := range exact {
		if perCluster[meter.clusterID] == nil {
			perCluster[meter.clusterID] = map[string]float64{}
		}
		perCluster[meter.clusterID][meter.usageType] = value.InexactFloat64()
	}
	return perCluster, dimensioned, nil
}

// returnDraftInvoiceCreditTx returns the credit an open draft still holds. A
// draft normally holds none, which is read without the balance row's lock, so
// a top-up never waits for a draft. Only the invoice that closes the period
// takes credit, and it replaces the draft in the same transaction.
func returnDraftInvoiceCreditTx(ctx context.Context, tx *sql.Tx, tenantID string, periodStart time.Time) (invoiceCreditChange, error) {
	queries := purserdb.New(tx)
	key, err := documentInvoiceCreditKey(ctx, queries, tenantID, periodStart)
	if err != nil {
		return invoiceCreditChange{}, err
	}
	held, err := queries.SumAppliedInvoiceCredit(ctx, purserdb.SumAppliedInvoiceCreditParams{
		TenantID: tenantID, AppliedDescription: key.applied, ReturnedDescription: key.returned,
	})
	if err != nil {
		return invoiceCreditChange{}, fmt.Errorf("lookup applied invoice credit: %w", err)
	}
	if held.AppliedCents == 0 {
		return invoiceCreditChange{}, nil
	}
	return reconcileInvoicePrepaidCreditTx(ctx, tx, tenantID, periodStart, 0)
}
