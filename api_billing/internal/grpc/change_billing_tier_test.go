package grpc

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/lib/pq"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	currentTierID  = "11111111-1111-1111-1111-111111111111"
	freeTierID     = "22222222-2222-2222-2222-222222222222"
	paygTierID     = "33333333-3333-3333-3333-333333333333"
	prodTierID     = "44444444-4444-4444-4444-444444444444"
	inactiveTierID = "55555555-5555-5555-5555-555555555555"
	tenantID       = "tenant-aaa"
)

// expectLoadSubscription stubs the SELECT for the current subscription row.
func expectLoadSubscription(mock sqlmock.Sqlmock, tenantID, tierID string, tierLevel int32, billingModel string, periodStart, periodEnd time.Time) {
	mock.ExpectBegin()
	expectLockPlanChoice(mock)
	expectProviderSubscriptionLock(mock, tenantID)
	mock.ExpectQuery("GetSubscriptionOperatorGrant").WithArgs(tenantID).WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("HasPendingTierUpgrade").WillReturnRows(sqlmock.NewRows([]string{"pending"}).AddRow(false))
	cols := []string{"tier_id", "tier_level", "billing_model", "billing_period_start", "billing_period_end", "stripe_current_period_end"}
	rows := sqlmock.NewRows(cols).AddRow(tierID, tierLevel, billingModel, periodStart, periodEnd, nil)
	mock.ExpectQuery(`(?s)SELECT subscription\.tier_id::text AS tier_id, tier\.tier_level,\s+subscription\.billing_model.*FOR UPDATE OF subscription`).
		WithArgs(tenantID).
		WillReturnRows(rows)
}

func expectLockPlanChoice(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("LockTenantPlanChoice").WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"plan_choice_version", "plan_choice_request_id"}).AddRow(int64(0), ""))
}

func expectRecordPlanChoice(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("RecordTenantPlanChoice").WillReturnRows(sqlmock.NewRows([]string{"plan_choice_version"}).AddRow(int64(1)))
}

// expectLoadTargetTier stubs the SELECT against billing_tiers for the target.
func expectLoadTargetTier(mock sqlmock.Sqlmock, tierID string, tierLevel int32, isDefaultPrepaid, isActive bool) {
	cols := []string{"tier_level", "tier_name", "is_default_prepaid", "is_active", "is_enterprise"}
	tierName := "target-tier"
	if tierID == freeTierID {
		tierName = "free"
	}
	rows := sqlmock.NewRows(cols).AddRow(tierLevel, tierName, isDefaultPrepaid, isActive, false)
	mock.ExpectQuery(`GetTierForBillingChange`).
		WithArgs(tierID).
		WillReturnRows(rows)
}

func expectSettledOnFree(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("TenantOwesInvoicesOnFree").WillReturnRows(sqlmock.NewRows([]string{"owes"}).AddRow(false))
}

func expectCollectionReady(mock sqlmock.Sqlmock) {
	expectSettledOnFree(mock)
	mock.ExpectQuery(`SELECT payment_method, stripe_subscription_id, mollie_subscription_id,`).
		WithArgs(sqlmock.AnyArg(), tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"payment_method", "stripe_subscription_id", "mollie_subscription_id", "billing_email", "billing_name", "billing_address", "stripe_customer_id", "has_valid_mollie_mandate", "grant_collection", "grant_waive_usage", "effective_base_price"}).
			AddRow("stripe", "sub_confirmed", nil, "billing@example.com", "Customer Name", []byte(`{"street":"Main 1","city":"Leiden","postal_code":"2332 ED","country":"NL"}`), nil, false, nil, false, "0.00"))
}

func TestChangeBillingTier_RejectsPrepaid(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	server := &PurserServer{db: db, logger: logging.NewLogger()}

	now := time.Now()
	expectLoadSubscription(mock, tenantID, currentTierID, 0, "prepaid", now, now.Add(time.Hour))

	resp, err := server.ChangeBillingTier(context.Background(), &purserpb.ChangeBillingTierRequest{
		TenantId: tenantID,
		TierId:   prodTierID,
	})
	if err == nil {
		t.Fatalf("expected error for prepaid tenant, got resp=%+v", resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestChangeBillingTier_RejectsPrepaidDefaultTier(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	server := &PurserServer{db: db, logger: logging.NewLogger()}

	now := time.Now()
	expectLoadSubscription(mock, tenantID, currentTierID, 4, "postpaid", now, now.Add(time.Hour))
	expectLoadTargetTier(mock, paygTierID, 0, true, true) // is_default_prepaid=true

	_, err = server.ChangeBillingTier(context.Background(), &purserpb.ChangeBillingTierRequest{
		TenantId: tenantID,
		TierId:   paygTierID,
	})
	if err == nil {
		t.Fatalf("expected error for prepaid-default target, got nil")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestChangeBillingTier_RejectsInactiveTarget(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	server := &PurserServer{db: db, logger: logging.NewLogger()}

	now := time.Now()
	expectLoadSubscription(mock, tenantID, currentTierID, 4, "postpaid", now, now.Add(time.Hour))
	expectLoadTargetTier(mock, inactiveTierID, 3, false, false)

	_, err = server.ChangeBillingTier(context.Background(), &purserpb.ChangeBillingTierRequest{
		TenantId: tenantID,
		TierId:   inactiveTierID,
	})
	if err == nil {
		t.Fatalf("expected error for inactive target, got nil")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestChangeBillingTier_UpgradeRequiresBillingTransitionService(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := &PurserServer{db: db, logger: logging.NewLogger()}
	start := time.Now().Add(-time.Hour)
	expectLoadSubscription(mock, tenantID, freeTierID, 1, "postpaid", start, start.AddDate(0, 1, 0))
	expectLoadTargetTier(mock, prodTierID, 4, false, true)
	expectCollectionReady(mock)
	mock.ExpectRollback()
	_, err = server.ChangeBillingTier(context.Background(), &purserpb.ChangeBillingTierRequest{TenantId: tenantID, TierId: prodTierID})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("upgrade without its billing boundary returned %v", err)
	}
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestChangeBillingTier_DowngradePathStagesPending(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	server := &PurserServer{db: db, logger: logging.NewLogger()}

	periodEnd := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	periodStart := periodEnd.AddDate(0, -1, 0)
	// Current: production (4); Target: free (1) → downgrade.
	expectLoadSubscription(mock, tenantID, prodTierID, 4, "postpaid", periodStart, periodEnd)
	expectLoadTargetTier(mock, freeTierID, 1, false, true)
	mock.ExpectExec(`UPDATE purser\.tenant_subscriptions\s+SET pending_tier_id = \$1`).
		WithArgs(freeTierID, periodEnd, periodStart, periodEnd, tenantID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectRecordPlanChoice(mock)
	mock.ExpectCommit()

	resp, err := server.ChangeBillingTier(context.Background(), &purserpb.ChangeBillingTierRequest{
		TenantId: tenantID,
		TierId:   freeTierID,
	})
	if err != nil {
		t.Fatalf("ChangeBillingTier: %v", err)
	}
	if resp.GetPendingTierId() != freeTierID {
		t.Errorf("PendingTierId = %q, want %q", resp.GetPendingTierId(), freeTierID)
	}
	if resp.GetAppliedTierId() != "" {
		t.Errorf("AppliedTierId = %q, want empty", resp.GetAppliedTierId())
	}
	if !resp.GetEffectiveAt().AsTime().Equal(periodEnd) {
		t.Errorf("EffectiveAt = %v, want %v", resp.GetEffectiveAt().AsTime(), periodEnd)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestChangeBillingTier_DowngradeWithoutSubscriptionPeriodUsesOpenDraftPeriod(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	server := &PurserServer{db: db, logger: logging.NewLogger()}

	periodStart := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := periodStart.AddDate(0, 1, 0)
	rows := sqlmock.NewRows([]string{"tier_id", "tier_level", "billing_model", "billing_period_start", "billing_period_end", "stripe_current_period_end"}).
		AddRow(prodTierID, int32(4), "postpaid", nil, nil, nil)
	mock.ExpectBegin()
	expectLockPlanChoice(mock)
	expectProviderSubscriptionLock(mock, tenantID)
	mock.ExpectQuery("GetSubscriptionOperatorGrant").WithArgs(tenantID).WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("HasPendingTierUpgrade").WillReturnRows(sqlmock.NewRows([]string{"pending"}).AddRow(false))
	mock.ExpectQuery(`(?s)SELECT subscription\.tier_id::text AS tier_id, tier\.tier_level,\s+subscription\.billing_model.*FOR UPDATE OF subscription`).
		WithArgs(tenantID).
		WillReturnRows(rows)
	expectLoadTargetTier(mock, freeTierID, 1, false, true)
	mock.ExpectQuery(`SELECT period_start, period_end\s+FROM purser\.billing_invoices`).
		WithArgs(tenantID, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"period_start", "period_end"}).AddRow(periodStart, periodEnd))
	mock.ExpectExec(`UPDATE purser\.tenant_subscriptions\s+SET pending_tier_id = \$1`).
		WithArgs(freeTierID, periodEnd, periodStart, periodEnd, tenantID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectRecordPlanChoice(mock)
	mock.ExpectCommit()

	resp, err := server.ChangeBillingTier(context.Background(), &purserpb.ChangeBillingTierRequest{
		TenantId: tenantID,
		TierId:   freeTierID,
	})
	if err != nil {
		t.Fatalf("ChangeBillingTier: %v", err)
	}
	if !resp.GetEffectiveAt().AsTime().Equal(periodEnd) {
		t.Errorf("EffectiveAt = %v, want %v", resp.GetEffectiveAt().AsTime(), periodEnd)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

// Keeping the current tier reads neither the settlement state nor the
// billing profile and collection setup: a tenant without them can still
// cancel a staged downgrade.
func TestChangeBillingTier_SameTierNoOp(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	server := &PurserServer{db: db, logger: logging.NewLogger()}

	now := time.Now()
	expectLoadSubscription(mock, tenantID, prodTierID, 4, "postpaid", now, now.Add(time.Hour))
	expectLoadTargetTier(mock, prodTierID, 4, false, true)
	mock.ExpectExec(`UPDATE purser\.tenant_subscriptions\s+SET billing_period_start = COALESCE`).
		WithArgs(now, now.Add(time.Hour), tenantID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectRecordPlanChoice(mock)
	mock.ExpectCommit()

	resp, err := server.ChangeBillingTier(context.Background(), &purserpb.ChangeBillingTierRequest{
		TenantId: tenantID,
		TierId:   prodTierID,
	})
	if err != nil {
		t.Fatalf("ChangeBillingTier: %v", err)
	}
	if resp.GetAppliedTierId() != prodTierID {
		t.Errorf("AppliedTierId = %q, want %q", resp.GetAppliedTierId(), prodTierID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestChangeBillingTier_FreeCannotActivatePaidTierWithoutCollection(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	server := &PurserServer{db: db, logger: logging.NewLogger()}

	now := time.Now()
	expectLoadSubscription(mock, tenantID, freeTierID, 1, "postpaid", now, now.Add(time.Hour))
	expectLoadTargetTier(mock, prodTierID, 4, false, true)
	expectSettledOnFree(mock)
	mock.ExpectQuery(`SELECT payment_method, stripe_subscription_id, mollie_subscription_id,`).
		WithArgs(sqlmock.AnyArg(), tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"payment_method", "stripe_subscription_id", "mollie_subscription_id", "billing_email", "billing_name", "billing_address", "stripe_customer_id", "has_valid_mollie_mandate", "grant_collection", "grant_waive_usage", "effective_base_price"}).
			AddRow(nil, nil, nil, nil, nil, []byte(`{}`), nil, false, nil, false, "0.00"))

	_, err = server.ChangeBillingTier(context.Background(), &purserpb.ChangeBillingTierRequest{
		TenantId: tenantID,
		TierId:   prodTierID,
	})
	if err == nil {
		t.Fatal("expected paid tier activation to require confirmed collection")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

// A serialization retry can observe a different canonical tier. An unchanged
// replay must not report the downgrade staged by the rolled-back attempt.
func TestChangeBillingTier_ReplayReportsOnlyTheCommittedOutcome(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	server := &PurserServer{db: db, logger: logging.NewLogger()}

	periodEnd := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	periodStart := periodEnd.AddDate(0, -1, 0)
	expectLoadSubscription(mock, tenantID, prodTierID, 4, "postpaid", periodStart, periodEnd)
	expectLoadTargetTier(mock, paygTierID, 2, false, true)
	expectCollectionReady(mock)
	mock.ExpectExec(`UPDATE purser\.tenant_subscriptions\s+SET pending_tier_id = \$1`).
		WithArgs(paygTierID, periodEnd, periodStart, periodEnd, tenantID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectRecordPlanChoice(mock)
	mock.ExpectCommit().WillReturnError(&pq.Error{Code: "40001", Message: "could not serialize access"})

	expectLoadSubscription(mock, tenantID, paygTierID, 2, "postpaid", periodStart, periodEnd)
	expectLoadTargetTier(mock, paygTierID, 2, false, true)
	mock.ExpectExec(`UPDATE purser\.tenant_subscriptions\s+SET billing_period_start = COALESCE`).
		WithArgs(periodStart, periodEnd, tenantID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectRecordPlanChoice(mock)
	mock.ExpectCommit()

	resp, err := server.ChangeBillingTier(context.Background(), &purserpb.ChangeBillingTierRequest{
		TenantId: tenantID,
		TierId:   paygTierID,
	})
	if err != nil {
		t.Fatalf("ChangeBillingTier: %v", err)
	}
	if resp.GetAppliedTierId() != paygTierID || resp.GetPendingTierId() != "" {
		t.Fatalf("applied=%q pending=%q, want the committed unchanged result only", resp.GetAppliedTierId(), resp.GetPendingTierId())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}
