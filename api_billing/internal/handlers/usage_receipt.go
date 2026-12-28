package handlers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/rating"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/models"
)

// usageReceipt is a usage summary validated and encoded for the transaction
// that stores it.
type usageReceipt struct {
	tenantID, source       string
	clusterID, reportID    string
	periodStart, periodEnd time.Time

	records     purserdb.InsertCanonicalUsageRecordsParams
	provider    purserdb.InsertProviderUsageRecordsParams
	adjustments purserdb.InsertUsageAdjustmentsParams
	// accepted is what the summary bills: its records, then its corrections.
	accepted []canonicalUsageDelta
}

// receiveUsageSummary stores a usage summary in one transaction that holds
// the tenant's subscription row FOR SHARE (LockSubscriptionForUsage) and
// returns the accepted usage with the billing model to process it under. A
// switch between prepaid and postpaid holds that row FOR UPDATE, so the
// report's records commit before the switch counts the usage of the phase it
// closes, or after the switch committed and dated no earlier than it: every
// record belongs to exactly one phase, and the model returned is that
// phase's. A tenant without a subscription is postpaid.
//
// A switch or plan change waits for this transaction, so the summary is checked
// and encoded before it starts and each kind of row is one statement in it.
func (jm *JobManager) receiveUsageSummary(ctx context.Context, summary models.UsageSummary, source string) ([]canonicalUsageDelta, string, error) {
	receipt, err := jm.prepareUsageReceipt(ctx, summary, source)
	if err != nil {
		return nil, "", err
	}
	var billingModel string
	txCtx, cancel := context.WithTimeout(ctx, usageWriteTimeout)
	defer cancel()
	err = database.WithRetryablePostgresTx(txCtx, jm.db, nil, func(tx *sql.Tx) error {
		var txErr error
		billingModel, txErr = receiveUsageSummaryTx(txCtx, tx, receipt)
		return txErr
	})
	if err != nil {
		return nil, "", err
	}
	if jm.billing.metrics != nil && jm.billing.metrics.UsageRecords != nil {
		for _, usageType := range receipt.records.UsageTypes {
			jm.billing.metrics.UsageRecords.WithLabelValues(usageType).Inc()
		}
	}
	return receipt.accepted, billingModel, nil
}

// receiveUsageSummaryTx is receiveUsageSummary inside the caller's
// transaction; the subscription row stays locked until it ends.
func receiveUsageSummaryTx(ctx context.Context, tx *sql.Tx, receipt *usageReceipt) (string, error) {
	billingModel := "postpaid"
	queries := purserdb.New(tx)
	subscription, err := queries.LockSubscriptionForUsage(ctx, receipt.tenantID)
	switch {
	case err == nil:
		billingModel = subscription.BillingModel
	case errors.Is(err, sql.ErrNoRows):
	default:
		return "", fmt.Errorf("lock subscription for usage: %w", err)
	}
	if receipt.source == legacyKafkaSource {
		return billingModel, receipt.writeLegacyTx(ctx, queries)
	}
	if err = receipt.writeRecordsTx(ctx, queries, receipt.records); err != nil {
		return "", err
	}
	if len(receipt.provider.UsageTypes) > 0 {
		if err = queries.InsertProviderUsageRecords(ctx, receipt.provider); err != nil {
			return "", fmt.Errorf("insert provider usage: %w", err)
		}
	}
	if err = receipt.writeAdjustmentsTx(ctx, queries); err != nil {
		return "", err
	}
	return billingModel, nil
}

func (r *usageReceipt) writeRecordsTx(ctx context.Context, queries *purserdb.Queries, records purserdb.InsertCanonicalUsageRecordsParams) error {
	if len(records.UsageTypes) == 0 {
		return nil
	}
	if err := queries.InsertCanonicalUsageRecords(ctx, records); err != nil {
		return fmt.Errorf("insert usage records: %w", err)
	}
	return nil
}

func (r *usageReceipt) writeAdjustmentsTx(ctx context.Context, queries *purserdb.Queries) error {
	if len(r.adjustments.UsageTypes) == 0 {
		return nil
	}
	if err := queries.InsertUsageAdjustments(ctx, r.adjustments); err != nil {
		return fmt.Errorf("insert usage adjustments: %w", err)
	}
	return nil
}

// writeLegacyTx stores a report in the legacy envelope: a record a migration
// already stored under its old identity is adopted, the others are inserted.
// The subscription row is locked, so the number of statements does not depend
// on the number of records.
func (r *usageReceipt) writeLegacyTx(ctx context.Context, queries *purserdb.Queries) error {
	adopted, err := r.adoptLegacyRecordsTx(ctx, queries)
	if err != nil {
		return err
	}
	fresh := r.records
	fresh.UsageTypes, fresh.Units, fresh.Dimensions = nil, nil, nil
	fresh.DimensionKeys, fresh.UsageValues, fresh.UsageDetails = nil, nil, nil
	for i, usageType := range r.records.UsageTypes {
		if adopted[usageType] {
			continue
		}
		fresh.UsageTypes = append(fresh.UsageTypes, usageType)
		fresh.Units = append(fresh.Units, r.records.Units[i])
		fresh.Dimensions = append(fresh.Dimensions, r.records.Dimensions[i])
		fresh.DimensionKeys = append(fresh.DimensionKeys, r.records.DimensionKeys[i])
		fresh.UsageValues = append(fresh.UsageValues, r.records.UsageValues[i])
		fresh.UsageDetails = append(fresh.UsageDetails, r.records.UsageDetails[i])
	}
	if err = r.writeRecordsTx(ctx, queries, fresh); err != nil {
		return err
	}
	if err = r.upsertLegacyProviderUsageTx(ctx, queries); err != nil {
		return err
	}
	return r.writeAdjustmentsTx(ctx, queries)
}

// adoptLegacyRecordsTx returns the usage types whose stored record was adopted.
// The old identity has no dimensions, so the last record of a type is the one
// that counts.
func (r *usageReceipt) adoptLegacyRecordsTx(ctx context.Context, queries *purserdb.Queries) (map[string]bool, error) {
	if len(r.records.UsageTypes) == 0 {
		return nil, nil
	}
	params := purserdb.AdoptLegacyUsageRecordsParams{
		ReportID: r.reportID, TenantID: r.tenantID, ClusterID: r.clusterID,
		PeriodStart: r.periodStart, PeriodEnd: r.periodEnd,
	}
	position := map[string]int{}
	for i, usageType := range r.records.UsageTypes {
		at, seen := position[usageType]
		if !seen {
			position[usageType] = len(params.UsageTypes)
			params.UsageTypes = append(params.UsageTypes, usageType)
			params.Units = append(params.Units, r.records.Units[i])
			params.UsageDetails = append(params.UsageDetails, r.records.UsageDetails[i])
			continue
		}
		params.Units[at], params.UsageDetails[at] = r.records.Units[i], r.records.UsageDetails[i]
	}
	types, err := queries.AdoptLegacyUsageRecords(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("adopt migrated legacy usage: %w", err)
	}
	if len(types) == 0 {
		return nil, nil
	}
	// Adoption rewrites stored records, which running totals may have counted.
	if err = queries.DiscardUsageRunningTotals(ctx, r.tenantID); err != nil {
		return nil, fmt.Errorf("discard running usage totals: %w", err)
	}
	adopted := make(map[string]bool, len(types))
	for _, usageType := range types {
		adopted[usageType] = true
	}
	return adopted, nil
}

// upsertLegacyProviderUsageTx stores the last record of each identity: one
// statement cannot update the same row twice.
func (r *usageReceipt) upsertLegacyProviderUsageTx(ctx context.Context, queries *purserdb.Queries) error {
	if len(r.provider.UsageTypes) == 0 {
		return nil
	}
	params := purserdb.UpsertLegacyProviderUsageRecordsParams{
		UsageTenantID: r.tenantID, WorkClusterID: r.clusterID, ReportID: r.reportID,
		PeriodStart: r.periodStart, PeriodEnd: r.periodEnd, Source: r.source,
	}
	last := map[[4]string]int{}
	identity := func(i int) [4]string {
		return [4]string{r.provider.ProviderTenantIds[i], r.provider.ProviderClusterIds[i], r.provider.UsageTypes[i], r.provider.DimensionKeys[i]}
	}
	for i := range r.provider.UsageTypes {
		last[identity(i)] = i
	}
	for i, usageType := range r.provider.UsageTypes {
		if last[identity(i)] != i {
			continue
		}
		params.ProviderTenantIds = append(params.ProviderTenantIds, r.provider.ProviderTenantIds[i])
		params.ProviderClusterIds = append(params.ProviderClusterIds, r.provider.ProviderClusterIds[i])
		params.UsageTypes = append(params.UsageTypes, usageType)
		params.Units = append(params.Units, r.provider.Units[i])
		params.UsageValues = append(params.UsageValues, r.provider.UsageValues[i])
		params.Dimensions = append(params.Dimensions, r.provider.Dimensions[i])
		params.UsageDetails = append(params.UsageDetails, r.provider.UsageDetails[i])
	}
	if err := queries.UpsertLegacyProviderUsageRecords(ctx, params); err != nil {
		return fmt.Errorf("upsert legacy provider usage: %w", err)
	}
	return nil
}

// prepareUsageReceipt validates a usage summary and encodes its rows. Records
// failing validation go to quarantine here, outside the receipt's transaction,
// so a failed quarantine write does not abort it.
func (jm *JobManager) prepareUsageReceipt(ctx context.Context, summary models.UsageSummary, source string) (*usageReceipt, error) {
	periodStart, periodEnd, granularity, err := parseUsageSummaryPeriod(summary)
	if err != nil {
		return nil, err
	}
	receipt := &usageReceipt{
		tenantID: summary.TenantID, source: source, clusterID: summary.ClusterID, reportID: summary.ReportID,
		periodStart: periodStart, periodEnd: periodEnd, accepted: []canonicalUsageDelta{},
	}
	if err = jm.prepareUsageRecords(ctx, receipt, summary, granularity); err != nil {
		return nil, err
	}
	if err = receipt.prepareProviderUsage(summary, granularity); err != nil {
		return nil, err
	}
	if err = receipt.prepareAdjustments(ctx, purserdb.New(jm.db), summary); err != nil {
		return nil, err
	}
	return receipt, nil
}

func (jm *JobManager) prepareUsageRecords(ctx context.Context, receipt *usageReceipt, summary models.UsageSummary, granularity string) error {
	// Rated meters must come in as 5-minute delta rows on aligned period
	// boundaries. Mismatches go to purser.usage_records_quarantine with the
	// rejection reason so operators can inspect; the bad row is NOT written to
	// usage_records and therefore never billed. See
	// docs/architecture/meter-contracts.md.
	const valueKind = "delta"
	records := &receipt.records
	*records = purserdb.InsertCanonicalUsageRecordsParams{
		TenantID: summary.TenantID, ClusterID: summary.ClusterID, SourceID: summary.SourceID, ReportID: summary.ReportID,
		PeriodStart: receipt.periodStart, PeriodEnd: receipt.periodEnd, Granularity: granularity, ValueKind: valueKind,
	}
	for _, meter := range summary.Meters {
		if meter.Quantity <= 0 {
			continue
		}
		dimensions := normalizedUsageDimensions(meter.Dimensions)
		dimensionJSON, err := json.Marshal(dimensions)
		if err != nil {
			return fmt.Errorf("marshal dimensions for %s: %w", meter.Meter, err)
		}
		usageDetails := models.JSONB{
			"source":        receipt.source,
			"source_id":     summary.SourceID,
			"report_id":     summary.ReportID,
			"unit":          meter.Unit,
			"dimensions":    dimensions,
			"source_region": summary.SourceRegion,
		}
		usageDetailsJSON, err := json.Marshal(usageDetails)
		if err != nil {
			return fmt.Errorf("marshal usage details for %s: %w", meter.Meter, err)
		}
		rejection := validateUsageRecord(meter.Meter, meter.Quantity, receipt.periodStart, receipt.periodEnd, granularity, valueKind)
		if rejection == "" && summary.ClusterID == "" {
			rejection = "missing_cluster_id"
		}
		if rejection != "" {
			jm.quarantineUsageRecord(ctx, receipt, meter, granularity, valueKind, rejection, usageDetailsJSON)
			continue
		}
		records.UsageTypes = append(records.UsageTypes, meter.Meter)
		records.Units = append(records.Units, meter.Unit)
		records.Dimensions = append(records.Dimensions, string(dimensionJSON))
		records.DimensionKeys = append(records.DimensionKeys, usageDimensionKey(dimensionJSON))
		records.UsageValues = append(records.UsageValues, meter.Quantity)
		records.UsageDetails = append(records.UsageDetails, string(usageDetailsJSON))
		receipt.accepted = append(receipt.accepted, canonicalUsageDelta{
			clusterID: summary.ClusterID, usageType: meter.Meter, unit: meter.Unit,
			dimensions: dimensions, usageValue: meter.Quantity, usageDetails: usageDetails,
		})
	}
	return nil
}

func (jm *JobManager) quarantineUsageRecord(ctx context.Context, receipt *usageReceipt, meter models.MeterQuantity, granularity, valueKind, rejection string, details []byte) {
	if err := purserdb.New(jm.db).InsertUsageRecordQuarantine(ctx, purserdb.InsertUsageRecordQuarantineParams{
		TenantID:       receipt.tenantID,
		ClusterID:      receipt.clusterID,
		UsageType:      meter.Meter,
		UsageValue:     meter.Quantity,
		UsageDetails:   json.RawMessage(details),
		PeriodStart:    sql.NullTime{Time: receipt.periodStart, Valid: true},
		PeriodEnd:      sql.NullTime{Time: receipt.periodEnd, Valid: true},
		Granularity:    granularity,
		ValueKind:      sql.NullString{String: valueKind, Valid: true},
		RejectedReason: rejection,
		Source:         receipt.source,
		RawPayload:     json.RawMessage(details),
	}); err != nil {
		jm.logger.WithError(err).WithFields(logging.Fields{
			"tenant_id":  receipt.tenantID,
			"usage_type": meter.Meter,
		}).Warn("Failed to write usage_records_quarantine row")
	}
	if jm.billing.metrics != nil && jm.billing.metrics.UsageQuarantine != nil {
		jm.billing.metrics.UsageQuarantine.WithLabelValues(meter.Meter, rejection).Inc()
	}
}

func usageDimensionKey(dimensionJSON []byte) string {
	dimensionHash := sha256.Sum256(dimensionJSON)
	return fmt.Sprintf("%x", dimensionHash[:])
}

func (r *usageReceipt) prepareProviderUsage(summary models.UsageSummary, granularity string) error {
	if rejection := validateCanonicalUsageWindow(r.periodStart, r.periodEnd, granularity, "delta"); rejection != "" {
		return fmt.Errorf("reject storage provider usage for non-canonical period: %s", rejection)
	}
	provider := &r.provider
	*provider = purserdb.InsertProviderUsageRecordsParams{
		UsageTenantID: summary.TenantID, WorkClusterID: summary.ClusterID, SourceID: summary.SourceID, ReportID: summary.ReportID,
		PeriodStart: r.periodStart, PeriodEnd: r.periodEnd, Source: r.source,
	}
	for _, rec := range summary.ProviderUsage {
		if rec.Meter.Quantity <= 0 {
			continue
		}
		if !rating.ValidMeter(rating.Meter(rec.Meter.Meter)) {
			return fmt.Errorf("invalid provider usage_type %q", rec.Meter.Meter)
		}
		dimensions := normalizedUsageDimensions(rec.Meter.Dimensions)
		dimensionJSON, err := json.Marshal(dimensions)
		if err != nil {
			return fmt.Errorf("marshal provider dimensions: %w", err)
		}
		detailsJSON, err := json.Marshal(models.JSONB{
			"source":              r.source,
			"source_id":           summary.SourceID,
			"report_id":           summary.ReportID,
			"provider_tenant_id":  rec.ProviderTenantID,
			"provider_cluster_id": rec.ProviderClusterID,
			"dimensions":          dimensions,
		})
		if err != nil {
			return fmt.Errorf("marshal provider usage details: %w", err)
		}
		provider.ProviderTenantIds = append(provider.ProviderTenantIds, rec.ProviderTenantID)
		provider.ProviderClusterIds = append(provider.ProviderClusterIds, rec.ProviderClusterID)
		provider.UsageTypes = append(provider.UsageTypes, rec.Meter.Meter)
		provider.Units = append(provider.Units, rec.Meter.Unit)
		provider.UsageValues = append(provider.UsageValues, rec.Meter.Quantity)
		provider.Dimensions = append(provider.Dimensions, string(dimensionJSON))
		provider.DimensionKeys = append(provider.DimensionKeys, usageDimensionKey(dimensionJSON))
		provider.UsageDetails = append(provider.UsageDetails, string(detailsJSON))
	}
	return nil
}

func (r *usageReceipt) prepareAdjustments(ctx context.Context, queries *purserdb.Queries, summary models.UsageSummary) error {
	adjustments := &r.adjustments
	adjustments.TenantID = summary.TenantID
	for _, adj := range summary.UsageAdjustments {
		if adj.DeltaValue == 0 {
			continue
		}
		if !rating.ValidMeter(rating.Meter(adj.UsageType)) {
			return fmt.Errorf("invalid usage adjustment usage_type %q", adj.UsageType)
		}
		if adj.SourceSystem == "" || adj.SourceID == "" {
			return fmt.Errorf("usage adjustment missing source identity for %s", adj.UsageType)
		}
		if adj.ClusterID == "" {
			adj.ClusterID = summary.ClusterID
		}
		if adj.ClusterID == "" {
			return fmt.Errorf("usage adjustment %s missing cluster_id", adj.SourceID)
		}
		if adj.PeriodStart.IsZero() || adj.PeriodEnd.IsZero() || !adj.PeriodEnd.After(adj.PeriodStart) {
			return fmt.Errorf("usage adjustment %s has invalid period", adj.SourceID)
		}
		if adj.Details == nil {
			adj.Details = models.JSONB{}
		}
		if adj.Unit == "" {
			unit, err := queries.GetMeterUnitForAdjustment(ctx, adj.UsageType)
			if err != nil {
				return fmt.Errorf("resolve adjustment unit for %s: %w", adj.UsageType, err)
			}
			adj.Unit = unit
		}
		adj.Dimensions = normalizedUsageDimensions(adj.Dimensions)
		dimensionJSON, err := json.Marshal(adj.Dimensions)
		if err != nil {
			return fmt.Errorf("marshal adjustment dimensions: %w", err)
		}
		adj.Details["source"] = r.source
		detailsJSON, err := json.Marshal(adj.Details)
		if err != nil {
			return fmt.Errorf("marshal adjustment details: %w", err)
		}
		adjustments.ClusterIds = append(adjustments.ClusterIds, adj.ClusterID)
		adjustments.UsageTypes = append(adjustments.UsageTypes, adj.UsageType)
		adjustments.Units = append(adjustments.Units, adj.Unit)
		adjustments.Dimensions = append(adjustments.Dimensions, string(dimensionJSON))
		adjustments.DimensionKeys = append(adjustments.DimensionKeys, usageDimensionKey(dimensionJSON))
		adjustments.DeltaValues = append(adjustments.DeltaValues, adj.DeltaValue)
		adjustments.PeriodStarts = append(adjustments.PeriodStarts, adj.PeriodStart.UTC().Format(time.RFC3339Nano))
		adjustments.PeriodEnds = append(adjustments.PeriodEnds, adj.PeriodEnd.UTC().Format(time.RFC3339Nano))
		adjustments.SourceSystems = append(adjustments.SourceSystems, adj.SourceSystem)
		adjustments.SourceIds = append(adjustments.SourceIds, adj.SourceID)
		adjustments.Reasons = append(adjustments.Reasons, adj.Reason)
		adjustments.Details = append(adjustments.Details, string(detailsJSON))
		r.accepted = append(r.accepted, canonicalUsageDelta{
			clusterID: adj.ClusterID, usageType: adj.UsageType, unit: adj.Unit,
			dimensions: adj.Dimensions, usageValue: adj.DeltaValue, usageDetails: adj.Details,
		})
	}
	return nil
}
