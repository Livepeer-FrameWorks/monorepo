package grpc

import (
	"context"
	"database/sql"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/lib/pq"
)

// TestParseRetentionDays_BareScalarOnly locks the canonical decoder contract:
// only a bare JSON integer is accepted. Wrapper objects are rejected. Anything
// else returns 0 so callers fall back to the system default.
func TestParseRetentionDays_BareScalarOnly(t *testing.T) {
	cases := []struct {
		name string
		raw  sql.NullString
		want int32
	}{
		{"unset null", sql.NullString{}, 0},
		{"empty string", sql.NullString{Valid: true, String: ""}, 0},
		{"bare integer", sql.NullString{Valid: true, String: "90"}, 90},
		{"days wrapper rejected", sql.NullString{Valid: true, String: `{"days":180}`}, 0},
		{"value wrapper rejected", sql.NullString{Valid: true, String: `{"value":365}`}, 0},
		{"zero integer", sql.NullString{Valid: true, String: "0"}, 0},
		{"negative integer", sql.NullString{Valid: true, String: "-5"}, 0},
		{"garbage", sql.NullString{Valid: true, String: "{not json"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseRetentionDays(tc.raw); got != tc.want {
				t.Errorf("parseRetentionDays(%+v) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

func TestGetTenantBillingStatusRetriesRetryablePostgresErrors(t *testing.T) {
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	tenantID := "tenant-1"
	retryable := &pq.Error{
		Code:    "40001",
		Message: "schema version mismatch for table x: expected 2, got 1",
	}
	mock.ExpectQuery(`FROM purser\.tenant_subscriptions`).
		WithArgs("EUR", sqlmock.AnyArg(), sqlmock.AnyArg(), tenantID).
		WillReturnError(retryable)
	mock.ExpectQuery(`FROM purser\.tenant_subscriptions ts`).
		WithArgs("EUR", sqlmock.AnyArg(), sqlmock.AnyArg(), tenantID).
		WillReturnError(sql.ErrNoRows)

	server := &PurserServer{db: mockDB, logger: logging.NewLogger()}
	resp, err := server.GetTenantBillingStatus(context.Background(), &purserpb.GetTenantBillingStatusRequest{TenantId: tenantID})
	if err != nil {
		t.Fatalf("GetTenantBillingStatus: %v", err)
	}
	if resp.GetBillingModel() != "prepaid" || resp.GetIsSuspended() || !resp.GetIsBalanceNegative() || resp.GetAvailableBalanceCents() != 0 {
		t.Fatalf("unexpected default response after retry: %+v", resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestGetSubscriptionAndTierNoActiveSubscription(t *testing.T) {
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	server := &PurserServer{db: mockDB, logger: logging.NewLogger()}
	tenantID := "tenant-without-subscription"

	mock.ExpectQuery(`FROM purser\.tenant_subscriptions`).
		WithArgs(tenantID).
		WillReturnError(sql.ErrNoRows)

	subscription, tier, err := server.getSubscriptionAndTier(context.Background(), tenantID)
	if err != nil {
		t.Fatalf("getSubscriptionAndTier: %v", err)
	}
	if subscription != nil {
		t.Fatalf("expected nil subscription when no active subscription exists, got %+v", subscription)
	}
	if tier != nil {
		t.Fatalf("expected nil tier when no active subscription exists, got %+v", tier)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestGetSubscriptionAndTierAllowsNullBillingEmail(t *testing.T) {
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	server := &PurserServer{db: mockDB, logger: logging.NewLogger()}
	tenantID := "6a5de239-6957-4989-aaed-03b32fc485fe"
	subID := "9b67c82d-fef9-46d7-b5be-9ed2311138f5"
	tierID := "b42ee494-22c1-4f61-a849-d44f874a9cfd"
	now := testTime()

	mock.ExpectQuery(`FROM purser\.tenant_subscriptions`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "tenant_id", "tier_id", "status", "billing_email",
			"started_at", "trial_ends_at", "next_billing_date", "cancelled_at",
			"billing_period_start", "billing_period_end",
			"payment_method", "payment_reference", "tax_id", "tax_rate",
			"billing_model", "custom_features", "billing_address",
			"stripe_customer_id", "stripe_subscription_id", "stripe_subscription_status", "stripe_current_period_end", "dunning_attempts",
			"mollie_subscription_id",
			"pending_tier_id", "pending_effective_at", "pending_reason",
			"created_at", "updated_at", "presentment_currency", "automatic_prepaid_usage", "plan_choice_version",
		}).AddRow(
			subID, tenantID, tierID, "active", nil,
			now, nil, nil, nil,
			nil, nil,
			nil, nil, nil, nil,
			"postpaid", []byte(`{}`), []byte(`{}`),
			nil, nil, nil, nil, nil,
			nil,
			nil, nil, nil,
			now, now, "EUR", true, int64(3),
		))
	mock.ExpectQuery(`FROM purser\.billing_tiers`).
		WithArgs(tierID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "tier_name", "display_name", "description", "base_price", "currency", "billing_period",
			"features", "support_level", "sla_level", "metering_enabled", "is_active", "tier_level", "is_enterprise",
			"created_at", "updated_at", "is_default_prepaid", "is_default_postpaid",
			"processes_live", "processes_dvr", "processes_clip", "processes_dvr_finalize", "processes_vod", "transcode_ladders", "default_transcode_ladder",
		}).AddRow(
			tierID, "free", "Free", "Free tier",
			0.0, "EUR", "monthly",
			[]byte(`{}`), "community", "none",
			false, true,
			int32(1), false, now, now,
			false, false, []byte(`[]`), []byte(`[]`), []byte(`[]`), []byte(`[]`), []byte(`[]`), []byte(`[]`), "",
		))
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT meter, model, currency`)).
		WithArgs(subID).
		WillReturnRows(sqlmock.NewRows([]string{"meter", "model", "currency", "included_quantity", "unit_price", "config"}))
	mock.ExpectQuery(`SELECT key, value::text AS value FROM purser\.subscription_entitlement_overrides`).
		WithArgs(subID).
		WillReturnRows(sqlmock.NewRows([]string{"key", "value"}))
	mock.ExpectQuery(`FROM purser\.tier_pricing_rules`).
		WithArgs(tierID).
		WillReturnRows(sqlmock.NewRows([]string{"meter", "model", "currency", "included_quantity", "unit_price", "config"}))
	mock.ExpectQuery(`SELECT key, value::text AS value FROM purser\.tier_entitlements`).
		WithArgs(tierID).
		WillReturnRows(sqlmock.NewRows([]string{"key", "value"}))

	subscription, _, err := server.getSubscriptionAndTier(context.Background(), tenantID)
	if err != nil {
		t.Fatalf("getSubscriptionAndTier: %v", err)
	}
	if subscription == nil {
		t.Fatal("nil subscription")
	}
	if subscription.BillingEmail != "" {
		t.Fatalf("BillingEmail = %q, want empty string for NULL", subscription.BillingEmail)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}
