package handlers

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/models"
)

// processPrepaidUsage gates deduction behind LoadEffectiveTier. These tests pin
// the orchestration short-circuits (no active sub, metering off, zero rated
// usage) without re-mocking the deduct transaction — that money-path is already
// covered by prepaid_credit_tx_test.go. With summary.ClusterID empty, the
// cluster-pricing resolver is skipped and tier rules apply directly.

var usagePeriodStart = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

func prepaidSummary(tenant string) models.UsageSummary {
	return models.UsageSummary{TenantID: tenant, PeriodStart: usagePeriodStart, PeriodEnd: usagePeriodStart.Add(5 * time.Minute)}
}

func newPrepaidJM(t *testing.T) (*JobManager, sqlmock.Sqlmock, func()) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	jm := &JobManager{db: db, logger: logging.NewLogger(), billing: &Service{}}
	return jm, mock, func() { _ = db.Close() }
}

// expectPrepaidBasis mocks the read that starts a settlement's computation.
func expectPrepaidBasis(mock sqlmock.Sqlmock, tenant string) {
	mock.ExpectQuery(`-- name: ReadPrepaidBasis`).
		WithArgs(nil, tenant).
		WillReturnRows(sqlmock.NewRows([]string{"billing_model", "billing_period_start", "billing_period_end", "observed_since", "settlements", "prices"}).
			AddRow("prepaid", nil, nil, usagePeriodStart, int64(0), "prices"))
}

// expectEffectiveTier mocks the generated effective-tier query pack. A real
// subscription always has a non-NULL id, so both override tables are queried.
func expectEffectiveTier(mock sqlmock.Sqlmock, tenant, tierID string, metering bool, withRule bool) {
	const subscriptionID = "62000000-0000-4000-8000-000000000001"
	mock.ExpectQuery(`FROM purser\.tenant_subscriptions ts\s+JOIN purser\.billing_tiers bt`).
		WithArgs(tenant).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_name", "base_price", "currency", "metering_enabled", "sub_id", "waive_usage", "granted_base_price"}).
			AddRow(tierID, "Pro", "79.00", billing.LedgerCurrency, metering, subscriptionID, false, nil))

	rules := sqlmock.NewRows([]string{"meter", "model", "currency", "included_quantity", "unit_price", "config"})
	if withRule {
		rules.AddRow("egress_gb", "all_usage", billing.LedgerCurrency, "0", "0.010000", "{}")
	}
	mock.ExpectQuery(`FROM purser\.tier_pricing_rules WHERE tier_id`).
		WithArgs(tierID).
		WillReturnRows(rules)
	mock.ExpectQuery(`FROM purser\.subscription_pricing_overrides`).
		WithArgs(subscriptionID).
		WillReturnRows(sqlmock.NewRows([]string{"meter", "model", "currency", "included_quantity", "unit_price", "config"}))

	mock.ExpectQuery(`FROM purser\.tier_entitlements WHERE tier_id`).
		WithArgs(tierID).
		WillReturnRows(sqlmock.NewRows([]string{"key", "value"}))
	mock.ExpectQuery(`FROM purser\.subscription_entitlement_overrides`).
		WithArgs(subscriptionID).
		WillReturnRows(sqlmock.NewRows([]string{"key", "value"}))
}

func TestProcessPrepaidUsage_NoActiveSubscription(t *testing.T) {
	jm, mock, done := newPrepaidJM(t)
	defer done()
	const tenant = "tenant-1"

	// LoadEffectiveTier's header query returns no row → treated as "no active
	// subscription" → skip silently (no deduction).
	expectPrepaidBasis(mock, tenant)
	mock.ExpectQuery(`FROM purser\.tenant_subscriptions ts\s+JOIN purser\.billing_tiers bt`).
		WithArgs(tenant).
		WillReturnError(sql.ErrNoRows)

	err := jm.processPrepaidUsage(context.Background(),
		prepaidSummary(tenant), nil)
	if err != nil {
		t.Fatalf("expected nil (skip), got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessPrepaidUsage_MeteringDisabled(t *testing.T) {
	jm, mock, done := newPrepaidJM(t)
	defer done()
	const tenant, tier = "tenant-1", "61000000-0000-4000-8000-000000000001"

	// Tier loads with metering disabled → returns before rating/deduction.
	expectPrepaidBasis(mock, tenant)
	expectEffectiveTier(mock, tenant, tier, false, false)

	err := jm.processPrepaidUsage(context.Background(),
		prepaidSummary(tenant), nil)
	if err != nil {
		t.Fatalf("expected nil (metering off), got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessPrepaidUsage_ZeroRatedUsageSkipsDeduction(t *testing.T) {
	jm, mock, done := newPrepaidJM(t)
	defer done()
	const tenant, tier = "tenant-1", "61000000-0000-4000-8000-000000000001"

	// Metering on with a valid rule, but no accepted usage → rated UsageAmount
	// is zero → no deduction (no balance transaction queries expected).
	expectPrepaidBasis(mock, tenant)
	expectEffectiveTier(mock, tenant, tier, true, true)

	err := jm.processPrepaidUsage(context.Background(),
		prepaidSummary(tenant), nil)
	if err != nil {
		t.Fatalf("expected nil (zero usage), got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessPrepaidUsage_InvalidPeriod(t *testing.T) {
	jm, _, done := newPrepaidJM(t)
	defer done()
	// Malformed period fails before any DB access.
	err := jm.processPrepaidUsage(context.Background(),
		models.UsageSummary{TenantID: "tenant-1"}, nil)
	if err == nil {
		t.Fatal("expected error for malformed usage period")
	}
}
