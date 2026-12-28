package handlers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/shopspring/decimal"

	billingmollie "frameworks/api_billing/internal/mollie"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/models"
)

type sqlArgFunc func(driver.Value) bool

func (f sqlArgFunc) Match(v driver.Value) bool {
	return f(v)
}

func TestValidateUsageRecordAllowsCustomCanonicalMeter(t *testing.T) {
	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)

	got := validateUsageRecord("ai_transcription_seconds", 180, start, end, "minute_5", "delta")
	if got != "" {
		t.Fatalf("validateUsageRecord custom meter = %q, want accepted", got)
	}
}

func TestProcessWindowCompletionRecordsReceiptAndWindowAtomically(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	start := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	summary := models.UsageSummary{
		ReportID: strings.Repeat("c", 64), ReportKind: "window_complete", SourceID: "eu-1", SourceRegion: "eu",
		Sequence: uint64(start.Add(5 * time.Minute).Unix()), TenantID: "11111111-1111-4111-8111-111111111111",
		ClusterID: "_source", PeriodStart: start, PeriodEnd: start.Add(5 * time.Minute), Complete: true,
	}
	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO purser\\.metering_sources").
		WithArgs(summary.SourceID, summary.SourceRegion, summary.PeriodStart).
		WillReturnRows(sqlmock.NewRows([]string{"region"}).AddRow(summary.SourceRegion))
	mock.ExpectExec("INSERT INTO purser\\.usage_reports").
		WithArgs(summary.ReportID, summary.ReportKind, summary.SourceID, summary.SourceRegion, summary.Sequence,
			summary.TenantID, summary.ClusterID, summary.PeriodStart, summary.PeriodEnd, true).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO purser\\.metering_windows").
		WithArgs(summary.SourceID, summary.PeriodStart, summary.PeriodEnd).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	jm := &JobManager{db: db}
	if err := jm.processWindowCompletion(context.Background(), summary); err != nil {
		t.Fatalf("process window completion: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestProcessWindowCompletionRejectsPersistedRegionMismatch(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	start := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	summary := models.UsageSummary{
		ReportID: strings.Repeat("d", 64), ReportKind: "window_complete", SourceID: "periscope-default", SourceRegion: "us-east",
		Sequence: uint64(start.Add(5 * time.Minute).Unix()), TenantID: "11111111-1111-4111-8111-111111111111",
		ClusterID: "_source", PeriodStart: start, PeriodEnd: start.Add(5 * time.Minute), Complete: true,
	}
	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO purser\\.metering_sources").
		WithArgs(summary.SourceID, summary.SourceRegion, summary.PeriodStart).
		WillReturnRows(sqlmock.NewRows([]string{"region"}).AddRow("eu-west"))
	mock.ExpectRollback()

	jm := &JobManager{db: db}
	if err := jm.processWindowCompletion(context.Background(), summary); err == nil || !strings.Contains(err.Error(), "registered in region") {
		t.Fatalf("processWindowCompletion error = %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestValidateUsageRecordRejectsMalformedMeter(t *testing.T) {
	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)

	got := validateUsageRecord("Bad-Meter", 180, start, end, "minute_5", "delta")
	if got != "invalid_meter" {
		t.Fatalf("validateUsageRecord malformed meter = %q, want invalid_meter", got)
	}
}

func TestValidateUsageRecordRequiresDeltaForPriceableMetrics(t *testing.T) {
	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)

	got := validateUsageRecord("egress_gb", 3.5, start, end, "hourly", "gauge")
	if got != "value_kind_mismatch" {
		t.Fatalf("validateUsageRecord egress gauge = %q, want value_kind_mismatch", got)
	}
}

func TestValidateUsageRecordRequiresCanonicalWindowForOperationalMeters(t *testing.T) {
	got := validateUsageRecord("max_viewers", 42, time.Time{}, time.Time{}, "hourly", "gauge")
	if got != "missing_period" {
		t.Fatalf("validateUsageRecord operational gauge = %q, want missing_period", got)
	}
}

func TestBuildUsageDataFromSummaryIncludesGenericMeters(t *testing.T) {
	got := buildUsageDataFromSummary(models.UsageSummary{
		Meters: []models.MeterQuantity{
			{Meter: "ai_detection_seconds", Unit: "second", Quantity: 42},
			{Meter: "egress_gb", Unit: "gigabyte", Quantity: 99},
			{Meter: "egress_gb", Unit: "gigabyte", Quantity: 12},
		},
	})
	if got["ai_detection_seconds"] != 42 {
		t.Fatalf("ai_detection_seconds = %v, want 42", got["ai_detection_seconds"])
	}
	if got["egress_gb"] != 111 {
		t.Fatalf("egress_gb = %v, want all dimension buckets aggregated", got["egress_gb"])
	}
}

// expectUsageReceipt expects a usage report's transaction to begin and lock
// a postpaid tenant's subscription row before its writes.
func expectUsageReceipt(mock sqlmock.Sqlmock, tenantID string) {
	mock.ExpectBegin()
	mock.ExpectQuery(`-- name: LockSubscriptionForUsage`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"billing_model", "billing_period_start", "billing_period_end"}).AddRow("postpaid", nil, nil))
}

func TestProcessUsageSummaryPersistsProviderUsageAndAdjustments(t *testing.T) {
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	jm := &JobManager{db: mockDB, logger: logging.NewLogger(), billing: &Service{}}
	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)
	summary := models.UsageSummary{
		TenantID:    "00000000-0000-0000-0000-000000000001",
		ClusterID:   "cluster-a",
		SourceID:    "periscope-eu",
		ReportID:    "report-1",
		PeriodStart: start,
		PeriodEnd:   end,
		ProviderUsage: []models.ProviderUsage{{
			ProviderTenantID:  "provider-tenant",
			ProviderClusterID: "provider-cluster",
			Meter: models.MeterQuantity{Meter: "storage_gb_seconds_hot", Unit: "gibibyte_second", Quantity: 300,
				Dimensions: models.JSONB{"storage_backend": "edge_disk", "storage_scope": "hot"}},
		}},
		UsageAdjustments: []models.UsageAdjustment{{
			SourceSystem: "periscope.projection_divergences",
			SourceID:     "storage-correction-1",
			UsageType:    "storage_gb_seconds_hot",
			Unit:         "gibibyte_second",
			Dimensions:   models.JSONB{"storage_backend": "edge_disk", "storage_scope": "hot"},
			ClusterID:    "cluster-a",
			DeltaValue:   -60,
			PeriodStart:  start,
			PeriodEnd:    end,
			Reason:       "projection_divergence",
			Details:      models.JSONB{"window_start": start.Format(time.RFC3339)},
		}},
	}

	expectUsageReceipt(mock, summary.TenantID)
	mock.ExpectExec(`INSERT INTO purser\.provider_usage_records`).
		WithArgs(summary.TenantID, "cluster-a", "periscope-eu", "report-1", start, end, "kafka-test",
			pq.Array([]string{"provider-tenant"}), pq.Array([]string{"provider-cluster"}), pq.Array([]string{"storage_gb_seconds_hot"}),
			pq.Array([]string{"gibibyte_second"}), pq.Array([]float64{300}), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO purser\.usage_adjustments`).
		WithArgs(summary.TenantID, pq.Array([]string{"cluster-a"}), pq.Array([]string{"storage_gb_seconds_hot"}), pq.Array([]string{"gibibyte_second"}),
			sqlmock.AnyArg(), sqlmock.AnyArg(), pq.Array([]float64{-60}),
			pq.Array([]string{start.Format(time.RFC3339Nano)}), pq.Array([]string{end.Format(time.RFC3339Nano)}),
			pq.Array([]string{"periscope.projection_divergences"}), pq.Array([]string{"storage-correction-1"}), pq.Array([]string{"projection_divergence"}), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if _, err := jm.processUsageSummary(context.Background(), summary, "kafka-test"); err != nil {
		t.Fatalf("processUsageSummary: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestProcessUsageSummaryPersistsCanonicalDeltaMeters(t *testing.T) {
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()
	mock.MatchExpectationsInOrder(false)

	jm := &JobManager{db: mockDB, logger: logging.NewLogger(), billing: &Service{}}
	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)
	summary := models.UsageSummary{
		TenantID:    "00000000-0000-0000-0000-000000000001",
		ClusterID:   "cluster-a",
		SourceID:    "periscope-eu",
		ReportID:    "report-2",
		PeriodStart: start,
		PeriodEnd:   end,
		Meters: []models.MeterQuantity{
			{Meter: "delivered_minutes", Unit: "minute", Quantity: 1},
			{Meter: "egress_gb", Unit: "gigabyte", Quantity: 2.5},
			{Meter: "storage_gb_seconds_cold", Unit: "gibibyte_second", Quantity: 300},
			{Meter: "media_seconds", Unit: "second", Quantity: 60, Dimensions: models.JSONB{"output_codec": "aac"}},
		},
	}

	expectUsageReceipt(mock, summary.TenantID)
	mock.ExpectExec(`INSERT INTO purser\.usage_records`).
		WithArgs(summary.TenantID, "cluster-a", "periscope-eu", "report-2", start, end, "minute_5", "delta",
			pq.Array([]string{"delivered_minutes", "egress_gb", "storage_gb_seconds_cold", "media_seconds"}),
			pq.Array([]string{"minute", "gigabyte", "gibibyte_second", "second"}),
			sqlmock.AnyArg(), sqlmock.AnyArg(), pq.Array([]float64{1, 2.5, 300, 60}), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 4))
	mock.ExpectCommit()

	if _, err := jm.processUsageSummary(context.Background(), summary, "kafka-test"); err != nil {
		t.Fatalf("processUsageSummary: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestProcessUsageSummaryPersistsAbsentDimensionsAsEmptyObject(t *testing.T) {
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	jm := &JobManager{db: mockDB, logger: logging.NewLogger(), billing: &Service{}}
	start := time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)
	summary := models.UsageSummary{
		TenantID: "00000000-0000-0000-0000-000000000001", ClusterID: "demo-media",
		SourceID: "periscope-local", ReportID: strings.Repeat("a", 64),
		PeriodStart: start, PeriodEnd: end,
		Meters: []models.MeterQuantity{{
			Meter: "peak_bandwidth_mbps", Unit: "megabit_per_second", Quantity: 0.058208,
		}},
	}
	dimensionHash := sha256.Sum256([]byte("{}"))
	expectUsageReceipt(mock, summary.TenantID)
	mock.ExpectExec(`INSERT INTO purser\.usage_records`).
		WithArgs(summary.TenantID, summary.ClusterID, summary.SourceID, summary.ReportID, start, end, "minute_5", "delta",
			pq.Array([]string{"peak_bandwidth_mbps"}), pq.Array([]string{"megabit_per_second"}),
			pq.Array([]string{"{}"}), pq.Array([]string{fmt.Sprintf("%x", dimensionHash[:])}),
			pq.Array([]float64{0.058208}), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	accepted, processErr := jm.processUsageSummary(context.Background(), summary, "kafka-test")
	if processErr != nil {
		t.Fatalf("processUsageSummary: %v", processErr)
	}
	if len(accepted) != 1 || accepted[0].dimensions == nil || len(accepted[0].dimensions) != 0 {
		t.Fatalf("accepted dimensions = %#v, want non-nil empty object", accepted)
	}
	if expectationsErr := mock.ExpectationsWereMet(); expectationsErr != nil {
		t.Fatal(expectationsErr)
	}
}

func TestProcessUsageSummaryQuarantinesMissingClusterID(t *testing.T) {
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	jm := &JobManager{db: mockDB, logger: logging.NewLogger(), billing: &Service{}}
	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)
	summary := models.UsageSummary{
		TenantID:    "00000000-0000-0000-0000-000000000001",
		SourceID:    "periscope-eu",
		ReportID:    "report-3",
		PeriodStart: start,
		PeriodEnd:   end,
		Meters:      []models.MeterQuantity{{Meter: "delivered_minutes", Unit: "minute", Quantity: 1}},
	}

	mock.ExpectExec(`INSERT INTO purser\.usage_records_quarantine`).
		WithArgs(summary.TenantID, "", "delivered_minutes", 1.0, sqlmock.AnyArg(), start, end, "minute_5", "delta", "missing_cluster_id", "kafka-test", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectUsageReceipt(mock, summary.TenantID)
	mock.ExpectCommit()

	accepted, err := jm.processUsageSummary(context.Background(), summary, "kafka-test")
	if err != nil {
		t.Fatalf("processUsageSummary: %v", err)
	}
	if len(accepted) != 0 {
		t.Fatalf("expected no accepted usage rows, got %#v", accepted)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestBuildRatingInputFromCanonicalUsageUsesAcceptedRowsOnly(t *testing.T) {
	rows := []canonicalUsageDelta{
		{
			usageType:  "delivered_minutes",
			usageValue: 2,
		},
		{
			usageType: "transcode_rendition_seconds", unit: "second", usageValue: 60,
			dimensions: models.JSONB{"execution_backend": "native", "output_codec": "opus"},
		},
	}

	got := buildRatingInputFromCanonicalUsage(rows, "EUR", nil)
	if got.Usage["delivered_minutes"].String() != "2" {
		t.Fatalf("delivered_minutes = %s, want 2", got.Usage["delivered_minutes"])
	}
	if got.Usage["transcode_rendition_seconds"].String() != "60" {
		t.Fatalf("transcode_rendition_seconds = %s, want 60", got.Usage["transcode_rendition_seconds"])
	}
	if len(got.Quantities) != 2 || got.Quantities[1].Dimensions["output_codec"] != "opus" {
		t.Fatalf("dimensioned quantity not preserved: %#v", got.Quantities)
	}
}

func TestCollectPhaseUsageAggregatesRows(t *testing.T) {
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)

	// Rows carry cluster_id; unattributed rows arrive as "".
	// Two distinct clusters split the same meter to verify partitioning.
	mock.ExpectQuery(`FROM purser\.usage_records`).
		WithArgs("tenant-1", start, end, start, nil).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "usage_type", "aggregated_value"}).
			AddRow("", "storage_gb_seconds_hot", 2.5).
			AddRow("cluster-a", "delivered_minutes", 180.0).
			AddRow("cluster-b", "delivered_minutes", 90.0))
	mock.ExpectQuery(`dimensioned_rows AS`).
		WithArgs("tenant-1", start, end, start, nil).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "usage_type", "unit", "dimensions", "quantity"}))

	got, _, err := collectPhaseUsage(context.Background(), mockDB, "tenant-1", usagePhase{start: start, end: end, chainFrom: start})
	if err != nil {
		t.Fatalf("collectPhaseUsage: %v", err)
	}
	if got[""]["storage_gb_seconds_hot"] != 2.5 {
		t.Errorf("unattributed bucket missing storage_gb_seconds_hot: %v", got[""])
	}
	if got["cluster-a"]["delivered_minutes"] != 180.0 {
		t.Errorf("cluster-a delivered_minutes = %v, want 180.0", got["cluster-a"]["delivered_minutes"])
	}
	if got["cluster-b"]["delivered_minutes"] != 90.0 {
		t.Errorf("cluster-b delivered_minutes = %v, want 90.0", got["cluster-b"]["delivered_minutes"])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestCollectPhaseUsageRowsErrorFailsClosed(t *testing.T) {
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)

	mock.ExpectQuery(`FROM purser\.usage_records`).
		WithArgs("tenant-1", start, end, start, nil).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "usage_type", "aggregated_value"}).
			AddRow("", "delivered_minutes", 180.0).
			RowError(0, errors.New("cursor failed")))

	_, _, err = collectPhaseUsage(context.Background(), mockDB, "tenant-1", usagePhase{start: start, end: end, chainFrom: start})
	if err == nil {
		t.Fatalf("collectPhaseUsage err = nil, want cursor failure")
	}
	if !strings.Contains(err.Error(), "usage row") && !strings.Contains(err.Error(), "usage rows") {
		t.Fatalf("collectPhaseUsage err = %v, want usage row context", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestUpdateInvoiceDraftWritesRatedLineItemsTransactionally(t *testing.T) {
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	jm := &JobManager{db: mockDB, logger: logging.NewLogger(), billing: &Service{}}
	tenantID := "tenant-1"
	tierID := "51000000-0000-4000-8000-000000000001"
	subscriptionID := "52000000-0000-4000-8000-000000000001"
	periodStart := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := periodStart.AddDate(0, 1, 0)
	clock := periodStart.AddDate(0, 0, 14)
	currency := billing.LedgerCurrency

	mock.ExpectQuery(`SELECT bt\.id AS tier_id, bt\.tier_name, bt\.base_price::text AS base_price`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_name", "base_price", "currency", "metering_enabled", "subscription_id", "waive_usage", "granted_base_price"}).
			AddRow(tierID, "supporter", "100.00", currency, true, subscriptionID, false, nil))
	mock.ExpectQuery(`FROM purser\.tier_pricing_rules`).
		WithArgs(tierID).
		WillReturnRows(sqlmock.NewRows([]string{"meter", "model", "currency", "included_quantity", "unit_price", "config"}).
			AddRow("storage_gb_seconds_hot", "all_usage", currency, "0", "1.00", `{"rated_quantity_divisor":2628000,"rated_unit":"gibibyte_month"}`))
	mock.ExpectQuery(`FROM purser\.subscription_pricing_overrides`).
		WithArgs(subscriptionID).
		WillReturnRows(sqlmock.NewRows([]string{"meter", "model", "currency", "included_quantity", "unit_price", "config"}))
	mock.ExpectQuery(`FROM purser\.tier_entitlements`).
		WithArgs(tierID).
		WillReturnRows(sqlmock.NewRows([]string{"key", "value"}))
	mock.ExpectQuery(`FROM purser\.subscription_entitlement_overrides`).
		WithArgs(subscriptionID).
		WillReturnRows(sqlmock.NewRows([]string{"key", "value"}))

	mock.ExpectQuery(`-- name: ReadDatabaseClock`).
		WillReturnRows(sqlmock.NewRows([]string{"now"}).AddRow(clock))
	mock.ExpectQuery(`SELECT billing_period_start, billing_period_end`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"billing_period_start", "billing_period_end", "mollie_next_payment_date"}).
			AddRow(periodStart, periodEnd, nil))
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM purser\.billing_invoices`).
		WithArgs(tenantID, periodStart).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`-- name: GetSplitPeriodStart`).
		WithArgs(tenantID, periodStart).
		WillReturnError(sql.ErrNoRows)
		// New per-cluster shape: rows carry cluster_id. Empty cluster_id
		// resolves through platform-official tier pricing.
	// 5,256,000 GiB-seconds = 2 GiB-months under the GiB-seconds→GiB-month
	// rating conversion. The tier prices hot at $1/GiB-month, so the
	// resulting metered line is $2.00.
	mock.ExpectQuery(`-- name: GetUsageRunningTotals`).
		WithArgs(periodStart, periodEnd, periodStart, tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"counted_before", "totals", "updated_at", "same_window"}).
			AddRow(clock.Add(-billingBasisMargin), []byte(`[{"cluster_id":"","usage_type":"storage_gb_seconds_hot","unit":"gibibyte_second","dimensions":"{}","sum":"5000000","peak":"5000000"}]`), clock, true))
	mock.ExpectQuery(`-- name: SumPhaseUsageReceivedBetween`).
		WithArgs(tenantID, clock.Add(-billingBasisMargin), nil, periodEnd, periodStart, periodStart).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "usage_type", "unit", "dimensions", "total", "peak"}).
			AddRow("", "storage_gb_seconds_hot", "gibibyte_second", "{}", "256000.000000", "256000.000000"))
	mock.ExpectQuery(`-- name: ListActiveMeterAggregations`).
		WillReturnRows(sqlmock.NewRows([]string{"meter", "aggregation"}))
	mock.ExpectQuery(`SELECT stripe_subscription_id, mollie_subscription_id\s+FROM purser\.tenant_subscriptions`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"stripe_subscription_id", "mollie_subscription_id"}).
			AddRow(nil, nil))
	mock.ExpectQuery(`-- name: BaseFeeInvoiceExistsForPeriod`).
		WithArgs(tenantID, periodStart).
		WillReturnRows(sqlmock.NewRows([]string{"present"}).AddRow(false))
	mock.ExpectQuery(`-- name: ListPurserInvoicedClusterSubscriptionsForPeriod`).
		WithArgs(tenantID, periodEnd, periodStart).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id"}))
	mock.ExpectBegin()
	// A draft without credit leaves the balance row alone.
	mock.ExpectQuery(`-- name: UsageDocumentStartsEarlierInMonth`).
		WithArgs(tenantID, periodStart, periodStart).
		WillReturnRows(sqlmock.NewRows([]string{"earlier"}).AddRow(false))
	mock.ExpectQuery(`SELECT COALESCE\(SUM\(-amount_cents\), 0\)`).
		WithArgs(tenantID, "Invoice credit: 2026-04", "Invoice credit returned: 2026-04").
		WillReturnRows(sqlmock.NewRows([]string{"applied_cents", "entries"}).AddRow(int64(0), int64(0)))
	// gross_metered_amount ($9) equals metered_amount ("2") with the waiver off.
	mock.ExpectQuery(`INSERT INTO purser\.billing_invoices`).
		WithArgs("102", currency, sqlmock.AnyArg(), "100", "2", "0", sqlmock.AnyArg(), periodEnd, "2", tenantID, periodStart).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("invoice-1"))
	mock.ExpectExec(`INSERT INTO purser\.invoice_line_items`).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(`DELETE FROM purser\.invoice_line_items[\s\S]+WHERE invoice_id = \$1::text::uuid[\s\S]+AND tenant_id = \$2::text::uuid[\s\S]+AND line_key <> ALL\(\$3::text\[\]\)`).
		WithArgs("invoice-1", tenantID, `{"base_subscription","meter:storage_gb_seconds_hot"}`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`UPDATE purser\.tenant_subscriptions\s+SET billing_period_start = COALESCE`).
		WithArgs(periodStart, periodEnd, tenantID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if err := jm.updateInvoiceDraft(context.Background(), tenantID); err != nil {
		t.Fatalf("updateInvoiceDraft: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestUpdateInvoiceDraftReturnsPrepaidCreditTheDraftHolds(t *testing.T) {
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	jm := &JobManager{db: mockDB, logger: logging.NewLogger(), billing: &Service{}}
	tenantID := "tenant-1"
	tierID := "51000000-0000-4000-8000-000000000001"
	subscriptionID := "52000000-0000-4000-8000-000000000001"
	periodStart := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := periodStart.AddDate(0, 1, 0)
	clock := periodStart.AddDate(0, 0, 14)
	currency := billing.LedgerCurrency

	mock.ExpectQuery(`SELECT bt\.id AS tier_id, bt\.tier_name, bt\.base_price::text AS base_price`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_name", "base_price", "currency", "metering_enabled", "subscription_id", "waive_usage", "granted_base_price"}).
			AddRow(tierID, "supporter", "100.00", currency, true, subscriptionID, false, nil))
	mock.ExpectQuery(`FROM purser\.tier_pricing_rules`).
		WithArgs(tierID).
		WillReturnRows(sqlmock.NewRows([]string{"meter", "model", "currency", "included_quantity", "unit_price", "config"}).
			AddRow("storage_gb_seconds_hot", "all_usage", currency, "0", "1.00", `{"rated_quantity_divisor":2628000,"rated_unit":"gibibyte_month"}`))
	mock.ExpectQuery(`FROM purser\.subscription_pricing_overrides`).
		WithArgs(subscriptionID).
		WillReturnRows(sqlmock.NewRows([]string{"meter", "model", "currency", "included_quantity", "unit_price", "config"}))
	mock.ExpectQuery(`FROM purser\.tier_entitlements`).
		WithArgs(tierID).
		WillReturnRows(sqlmock.NewRows([]string{"key", "value"}))
	mock.ExpectQuery(`FROM purser\.subscription_entitlement_overrides`).
		WithArgs(subscriptionID).
		WillReturnRows(sqlmock.NewRows([]string{"key", "value"}))

	mock.ExpectQuery(`-- name: ReadDatabaseClock`).
		WillReturnRows(sqlmock.NewRows([]string{"now"}).AddRow(clock))
	mock.ExpectQuery(`SELECT billing_period_start, billing_period_end`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"billing_period_start", "billing_period_end", "mollie_next_payment_date"}).
			AddRow(periodStart, periodEnd, nil))
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM purser\.billing_invoices`).
		WithArgs(tenantID, periodStart).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`-- name: GetSplitPeriodStart`).
		WithArgs(tenantID, periodStart).
		WillReturnError(sql.ErrNoRows)
	// 5,256,000 GiB-seconds = 2 GiB-months under the GiB-seconds→GiB-month
	// rating conversion. Tier prices hot at $1/GiB-month → $2 metered.
	mock.ExpectQuery(`-- name: GetUsageRunningTotals`).
		WithArgs(periodStart, periodEnd, periodStart, tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"counted_before", "totals", "updated_at", "same_window"}).
			AddRow(clock.Add(-billingBasisMargin), []byte(`[{"cluster_id":"","usage_type":"storage_gb_seconds_hot","unit":"gibibyte_second","dimensions":"{}","sum":"5000000","peak":"5000000"}]`), clock, true))
	mock.ExpectQuery(`-- name: SumPhaseUsageReceivedBetween`).
		WithArgs(tenantID, clock.Add(-billingBasisMargin), nil, periodEnd, periodStart, periodStart).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "usage_type", "unit", "dimensions", "total", "peak"}).
			AddRow("", "storage_gb_seconds_hot", "gibibyte_second", "{}", "256000.000000", "256000.000000"))
	mock.ExpectQuery(`-- name: ListActiveMeterAggregations`).
		WillReturnRows(sqlmock.NewRows([]string{"meter", "aggregation"}))
	mock.ExpectQuery(`SELECT stripe_subscription_id, mollie_subscription_id\s+FROM purser\.tenant_subscriptions`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"stripe_subscription_id", "mollie_subscription_id"}).
			AddRow(nil, nil))
	mock.ExpectQuery(`-- name: BaseFeeInvoiceExistsForPeriod`).
		WithArgs(tenantID, periodStart).
		WillReturnRows(sqlmock.NewRows([]string{"present"}).AddRow(false))
	mock.ExpectQuery(`-- name: ListPurserInvoicedClusterSubscriptionsForPeriod`).
		WithArgs(tenantID, periodEnd, periodStart).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id"}))
	mock.ExpectBegin()
	mock.ExpectQuery(`-- name: UsageDocumentStartsEarlierInMonth`).
		WithArgs(tenantID, periodStart, periodStart).
		WillReturnRows(sqlmock.NewRows([]string{"earlier"}).AddRow(false))
	mock.ExpectQuery(`SELECT COALESCE\(SUM\(-amount_cents\), 0\)`).
		WithArgs(tenantID, "Invoice credit: 2026-04", "Invoice credit returned: 2026-04").
		WillReturnRows(sqlmock.NewRows([]string{"applied_cents", "entries"}).AddRow(int64(20_000), int64(1)))
	mock.ExpectQuery(`SELECT balance_cents FROM purser\.prepaid_balances`).
		WithArgs(tenantID, currency).
		WillReturnRows(sqlmock.NewRows([]string{"balance_cents"}).AddRow(int64(0)))
	mock.ExpectQuery(`-- name: UsageDocumentStartsEarlierInMonth`).
		WithArgs(tenantID, periodStart, periodStart).
		WillReturnRows(sqlmock.NewRows([]string{"earlier"}).AddRow(false))
	mock.ExpectQuery(`SELECT COALESCE\(SUM\(-amount_cents\), 0\)`).
		WithArgs(tenantID, "Invoice credit: 2026-04", "Invoice credit returned: 2026-04").
		WillReturnRows(sqlmock.NewRows([]string{"applied_cents", "entries"}).AddRow(int64(20_000), int64(1)))
	// A draft holds no credit: all 200.00 the draft's key held return to the
	// balance.
	mock.ExpectExec(`INSERT INTO purser\.balance_transactions`).
		WithArgs(tenantID, int64(20_000), int64(20_000), "Invoice credit returned: 2026-04", sqlmock.AnyArg(), "invoice_credit").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE purser\.prepaid_balances SET balance_cents`).
		WithArgs(int64(20_000), tenantID, currency).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// gross_metered_amount ($9) equals metered_amount ("2") with the waiver off;
	// the draft states the 102.00 gross without credit.
	mock.ExpectQuery(`INSERT INTO purser\.billing_invoices`).
		WithArgs("102", currency, sqlmock.AnyArg(), "100", "2", "0", sqlmock.AnyArg(), periodEnd, "2", tenantID, periodStart).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("invoice-1"))
	mock.ExpectExec(`INSERT INTO purser\.invoice_line_items`).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(`DELETE FROM purser\.invoice_line_items[\s\S]+WHERE invoice_id = \$1::text::uuid[\s\S]+AND tenant_id = \$2::text::uuid[\s\S]+AND line_key <> ALL\(\$3::text\[\]\)`).
		WithArgs("invoice-1", tenantID, `{"base_subscription","meter:storage_gb_seconds_hot"}`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`UPDATE purser\.tenant_subscriptions\s+SET billing_period_start = COALESCE`).
		WithArgs(periodStart, periodEnd, tenantID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if err := jm.updateInvoiceDraft(context.Background(), tenantID); err != nil {
		t.Fatalf("updateInvoiceDraft: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestChargeMollieOverageCreatesLocalPaymentBeforeProviderCharge(t *testing.T) {
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	jm := &JobManager{db: mockDB, logger: logging.NewLogger(), billing: &Service{}}
	mc, err := billingmollie.NewClient(billingmollie.Config{APIKey: "test_unused", Logger: logging.NewLogger()})
	if err != nil {
		t.Fatalf("mollie client: %v", err)
	}
	jm.billing = &Service{logger: logging.NewLogger(), mollieClient: mc}

	var inserted bool
	var localPaymentID string
	withDefaultTransport(t, testRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if !inserted {
			t.Fatal("provider charge happened before local billing_payment insert")
		}
		if req.Method != http.MethodPost {
			t.Fatalf("method = %s, want POST", req.Method)
		}
		if !strings.Contains(req.URL.Path, "/v2/customers/cst_123/payments") {
			t.Fatalf("unexpected path: %s", req.URL.Path)
		}
		if got := req.Header.Get("Idempotency-Key"); got != "mollie-overage:invoice-1:1" {
			t.Fatalf("idempotency key = %q, want mollie-overage:invoice-1:1", got)
		}

		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if got := body["sequenceType"]; got != "recurring" {
			t.Fatalf("sequenceType = %v, want recurring", got)
		}
		if got := body["mandateId"]; got != "mdt_123" {
			t.Fatalf("mandateId = %v, want mdt_123", got)
		}
		metadata, ok := body["metadata"].(map[string]any)
		if !ok {
			t.Fatalf("metadata missing or wrong type: %#v", body["metadata"])
		}
		if got := metadata["invoice_id"]; got != "invoice-1" {
			t.Fatalf("invoice_id = %v, want invoice-1", got)
		}
		if got := metadata["billing_payment_id"]; got != localPaymentID {
			t.Fatalf("billing_payment_id = %v, want %s", got, localPaymentID)
		}

		return newJSONResponse(http.StatusCreated, `{
			"resource":"payment",
			"id":"tr_overage",
			"mode":"test",
			"createdAt":"2026-05-12T10:00:00+00:00",
			"amount":{"value":"12.34","currency":"EUR"},
			"description":"Usage overage for invoice invoice-1",
			"method":"creditcard",
			"metadata":{},
			"status":"open",
			"sequenceType":"recurring",
			"_links":{"self":{"href":"https://api.mollie.com/v2/payments/tr_overage","type":"application/hal+json"}}
		}`), nil
	}))

	mock.ExpectQuery(`SELECT mc\.mollie_customer_id`).
		WithArgs("tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"mollie_customer_id", "mollie_mandate_id", "mollie_mandate_status"}).
			AddRow("cst_123", "mdt_123", "valid"))
	mock.ExpectQuery(`SELECT bpa\.attempt_number, bpa\.status\s+FROM purser\.billing_payment_attempts bpa`).
		WithArgs("mollie", "invoice-1").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`SELECT ROUND\(invoice\.amount \* 100\)::bigint AS amount_cents`).
		WithArgs("invoice-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"amount_cents", "currency", "presentment_amount_cents", "presentment_currency",
			"presentment_units_per_eur", "presentment_reference_date", "paid_original_cents", "paid_eur_cents"}).
			AddRow(int64(1234), "EUR", int64(1234), "EUR", "1.0000000000", time.Date(2026, 5, 12, 0, 0, 0, 0, time.UTC), int64(0), int64(0)))
	mock.ExpectQuery(`INSERT INTO purser\.billing_payments`).
		WithArgs(
			sqlArgFunc(func(v driver.Value) bool {
				localPaymentID, _ = v.(string)
				return localPaymentID != ""
			}),
			"invoice-1",
			"12.34",
			"EUR",
			sqlArgFunc(func(v driver.Value) bool {
				inserted = true
				intentID, _ := v.(string)
				return intentID == "mollie-overage-intent:"+localPaymentID
			}),
			int64(1234), int64(1234), "1", "identity", sqlmock.AnyArg(),
		).
		WillReturnRows(sqlmock.NewRows([]string{"tx_id", "status"}).AddRow("", "pending"))
	mock.ExpectQuery(`INSERT INTO purser\.payment_provider_intents`).
		WithArgs("tenant-1", "mollie", "mollie_overage_charge", "invoice-1", "cst_123", "EUR", int64(1234), "mollie-overage:invoice-1:1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "attempt_count"}).AddRow("00000000-0000-0000-0000-000000000111", 1))
	mock.ExpectExec(`UPDATE purser\.billing_payments SET intent_id`).
		WithArgs("00000000-0000-0000-0000-000000000111", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO purser\.billing_payment_attempts`).
		WithArgs(sqlmock.AnyArg(), "00000000-0000-0000-0000-000000000111", 1, "mollie-overage:invoice-1:1", "mollie").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE purser\.billing_payment_attempts`).
		WithArgs(sqlmock.AnyArg(), 1).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`UPDATE purser\.billing_payments\s+SET tx_id`).
		WithArgs("tr_overage", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE purser\.payment_provider_intents`).
		WithArgs("tr_overage", "00000000-0000-0000-0000-000000000111").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE purser\.billing_payment_attempts`).
		WithArgs("tr_overage", sqlmock.AnyArg(), 1).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := jm.chargeMollieOverage(context.Background(), "tenant-1", "invoice-1", decimal.NewFromFloat(12.34), "EUR"); err != nil {
		t.Fatalf("chargeMollieOverage: %v", err)
	}
	if !inserted {
		t.Fatal("billing_payment insert did not run")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}
