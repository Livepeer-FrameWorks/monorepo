package handlers

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sirupsen/logrus"
)

func TestHandlePrepaidCheckoutCompletedRejectsTenantMismatch(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	s := &Service{db: mockDB, logger: logrus.New()}

	mock.ExpectBegin()
	mock.ExpectQuery(`(?s)-- name: LockPendingTopupForCheckout.*FROM purser.pending_topups.*FOR UPDATE`).
		WithArgs("topup-123").
		WillReturnRows(pendingTopupRows("pending", checkoutTenantID, "stripe", 1500, "EUR", "sess-1", ""))
	mock.ExpectRollback()

	if err := s.handlePrepaidCheckoutCompleted(context.Background(), "sess-1", "pi-1", "tenant-b", "topup-123", 1500, "EUR", ProviderStripe, true); err == nil {
		t.Fatal("expected error")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestHandlePrepaidCheckoutCompletedRejectsSettlementEvidenceMismatch(t *testing.T) {
	tests := []struct {
		name             string
		storedProvider   string
		storedAmount     int64
		storedCurrency   string
		storedCheckoutID string
		storedPaymentID  string
		sessionID        string
		paymentID        string
		amount           int64
		currency         string
		provider         CheckoutProvider
	}{
		{name: "provider", storedProvider: "mollie", storedAmount: 1500, storedCurrency: "EUR", storedCheckoutID: "sess-1", sessionID: "sess-1", paymentID: "pi-1", amount: 1500, currency: "EUR", provider: ProviderStripe},
		{name: "amount", storedProvider: "stripe", storedAmount: 1500, storedCurrency: "EUR", storedCheckoutID: "sess-1", sessionID: "sess-1", paymentID: "pi-1", amount: 1400, currency: "EUR", provider: ProviderStripe},
		{name: "currency", storedProvider: "stripe", storedAmount: 1500, storedCurrency: "EUR", storedCheckoutID: "sess-1", sessionID: "sess-1", paymentID: "pi-1", amount: 1500, currency: "USD", provider: ProviderStripe},
		{name: "session", storedProvider: "stripe", storedAmount: 1500, storedCurrency: "EUR", storedCheckoutID: "sess-real", sessionID: "sess-forged", paymentID: "pi-1", amount: 1500, currency: "EUR", provider: ProviderStripe},
		{name: "payment", storedProvider: "stripe", storedAmount: 1500, storedCurrency: "EUR", storedCheckoutID: "sess-1", storedPaymentID: "pi-real", sessionID: "sess-1", paymentID: "pi-forged", amount: 1500, currency: "EUR", provider: ProviderStripe},
		{name: "missing settled payment", storedProvider: "stripe", storedAmount: 1500, storedCurrency: "EUR", storedCheckoutID: "sess-1", sessionID: "sess-1", amount: 1500, currency: "EUR", provider: ProviderStripe},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockDB, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("failed to create sqlmock: %v", err)
			}
			defer mockDB.Close()

			s := &Service{db: mockDB, logger: logrus.New()}
			mock.ExpectBegin()
			mock.ExpectQuery(`(?s)-- name: LockPendingTopupForCheckout.*FROM purser.pending_topups.*FOR UPDATE`).
				WithArgs("topup-1").
				WillReturnRows(pendingTopupRows("pending", checkoutTenantID, tc.storedProvider, tc.storedAmount, tc.storedCurrency, tc.storedCheckoutID, tc.storedPaymentID))
			mock.ExpectRollback()

			err = s.handlePrepaidCheckoutCompleted(context.Background(), tc.sessionID, tc.paymentID, checkoutTenantID, "topup-1", tc.amount, tc.currency, tc.provider, true)
			if err == nil {
				t.Fatal("expected settlement evidence mismatch")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestHandlePrepaidCheckoutCompletedSkipsAlreadyProcessed(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	converged := 0
	s := &Service{
		db:     mockDB,
		logger: logrus.New(),
		convergeTenantEntitlements: func(_ context.Context, tenantID string) error {
			if tenantID != checkoutTenantID {
				t.Fatalf("converged tenant = %q", tenantID)
			}
			converged++
			return nil
		},
	}

	mock.ExpectBegin()
	mock.ExpectQuery(`(?s)-- name: LockPendingTopupForCheckout.*FROM purser.pending_topups.*FOR UPDATE`).
		WithArgs("topup-456").
		WillReturnRows(pendingTopupRows("completed", checkoutTenantID, "stripe", 1500, "USD", "sess-2", "pi-2"))
	mock.ExpectRollback()

	if err := s.handlePrepaidCheckoutCompleted(context.Background(), "sess-2", "pi-2", checkoutTenantID, "topup-456", 1500, "USD", ProviderStripe, true); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if converged != 1 {
		t.Fatalf("entitlement convergence calls = %d, want 1", converged)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestHandlePrepaidCheckoutCompletedCreditsBalanceWithIdempotencyKey(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	s := &Service{db: mockDB, logger: logrus.New()}

	expectPrepaidTopupCreditMutations(mock)
	credited := expectDomainEvent(mock, "billing.topup_credited", checkoutTenantID)
	mock.ExpectExec(`INSERT INTO purser\.billing_event_outbox`).
		WithArgs(sameEventID{credited}, eventTopupCredited, checkoutTenantID, "", "topup", "topup-789", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if err := s.handlePrepaidCheckoutCompleted(context.Background(), "sess-3", "pay-3", checkoutTenantID, "topup-789", 1500, "EUR", ProviderMollie, true); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// The topup_credited outbox row shares the credit transaction: a failed insert
// rolls back the balance credit and surfaces the error so the webhook retries.
func TestHandlePrepaidCheckoutCompletedRollsBackCreditWhenOutboxInsertFails(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	s := &Service{db: mockDB, logger: logrus.New()}

	expectPrepaidTopupCreditMutations(mock)
	credited := expectDomainEvent(mock, "billing.topup_credited", checkoutTenantID)
	mock.ExpectExec(`INSERT INTO purser\.billing_event_outbox`).
		WithArgs(sameEventID{credited}, eventTopupCredited, checkoutTenantID, "", "topup", "topup-789", sqlmock.AnyArg()).
		WillReturnError(errors.New("outbox unavailable"))
	mock.ExpectRollback()

	err = s.handlePrepaidCheckoutCompleted(context.Background(), "sess-3", "pay-3", checkoutTenantID, "topup-789", 1500, "EUR", ProviderMollie, true)
	if err == nil || !strings.Contains(err.Error(), "outbox unavailable") {
		t.Fatalf("expected outbox insert error, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func expectPrepaidTopupCreditMutations(mock sqlmock.Sqlmock) {
	mock.ExpectBegin()
	mock.ExpectQuery(`(?s)-- name: LockPendingTopupForCheckout.*FROM purser.pending_topups.*FOR UPDATE`).
		WithArgs("topup-789").
		WillReturnRows(pendingTopupRows("pending", checkoutTenantID, "mollie", 1500, "EUR", "sess-3", ""))
	mock.ExpectExec("UPDATE purser.pending_topups").
		WithArgs("pay-3", "sess-3", "topup-789", checkoutTenantID, "mollie", int64(1500), "EUR").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("-- name: LockSubscriptionForPrepaidStanding").
		WithArgs(checkoutTenantID).
		WillReturnRows(sqlmock.NewRows([]string{"status", "billing_model"}).AddRow("suspended", "prepaid"))
	mock.ExpectExec("INSERT INTO purser.prepaid_balances").
		WithArgs(checkoutTenantID, "EUR").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("UPDATE purser.prepaid_balances").
		WithArgs(int64(1500), checkoutTenantID, "EUR").
		WillReturnRows(sqlmock.NewRows([]string{"balance_cents"}).AddRow(int64(2000)))
	mock.ExpectExec(`INSERT INTO purser.provider_settlements`).
		WithArgs(checkoutTenantID, "mollie", "pay-3", "topup-789", nil, int64(1500), "EUR").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO purser.balance_transactions`).
		WithArgs(sqlmock.AnyArg(), checkoutTenantID, int64(1500), int64(2000), "topup", "Card top-up via mollie", "topup-789", "topup", "webhook", nil, "mollie checkout completed", "sess-3", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE purser.pending_topups").
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "topup-789").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE purser.payment_provider_intents").
		WithArgs("pay-3", "sess-3", sqlmock.AnyArg(), "topup-789").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("-- name: LockPrepaidBalanceCents").
		WithArgs(checkoutTenantID, "EUR").
		WillReturnRows(sqlmock.NewRows([]string{"balance_cents"}).AddRow(int64(2000)))
	mock.ExpectExec("UPDATE purser.tenant_subscriptions").
		WithArgs(checkoutTenantID).
		WillReturnResult(sqlmock.NewResult(0, 1))
}

func TestHandlePrepaidCheckoutCompletedRequiresTenantAndTopup(t *testing.T) {
	s := &Service{logger: logrus.New()}

	if err := s.handlePrepaidCheckoutCompleted(context.Background(), "sess-3", "", "", "", 1500, "USD", ProviderStripe, true); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
}

func TestMakeMollieAPICall_InlineDecodeErrors(t *testing.T) {
	withDefaultTransport(t, testRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return newJSONResponse(http.StatusOK, `{"id":`), nil
	}))

	_, err := makeMollieAPICall(context.Background(), http.MethodPost, "https://mollie.test/v2/payments", []byte(`{}`), "test-key", "")
	if err == nil || !strings.Contains(err.Error(), "failed to parse Mollie response") {
		t.Fatalf("expected parse error, got %v", err)
	}
}

func TestMakeMollieAPICall_MapsInlineResponse(t *testing.T) {
	expiresAt := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	withDefaultTransport(t, testRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if got := req.Header.Get("Idempotency-Key"); got != "idem-123" {
			t.Fatalf("expected idempotency key header, got %q", got)
		}
		return newJSONResponse(http.StatusOK, `{
			"id":"tr_123",
			"status":"open",
			"expiresAt":"`+expiresAt.Format(time.RFC3339)+`",
			"_links":{"checkout":{"href":"https://checkout.mollie.test/pay/tr_123"}}
		}`), nil
	}))

	resp, err := makeMollieAPICall(context.Background(), http.MethodPost, "https://mollie.test/v2/payments", []byte(`{}`), "test-key", "idem-123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resp.ID != "tr_123" {
		t.Fatalf("unexpected ID: %q", resp.ID)
	}
	if resp.Status != "open" {
		t.Fatalf("unexpected status: %q", resp.Status)
	}
	if resp.CheckoutURL != "https://checkout.mollie.test/pay/tr_123" {
		t.Fatalf("unexpected checkout URL: %q", resp.CheckoutURL)
	}
	if !resp.ExpiresAt.Equal(expiresAt) {
		t.Fatalf("unexpected expires_at: got %v, want %v", resp.ExpiresAt, expiresAt)
	}
}

func TestMinorUnitsDecimalStringUsesCurrencyExponent(t *testing.T) {
	for _, tc := range []struct {
		amount   int64
		currency string
		want     string
	}{
		{amount: 1234, currency: "EUR", want: "12.34"},
		{amount: 1234, currency: "JPY", want: "1234"},
		{amount: 1234, currency: "BHD", want: "1.234"},
	} {
		if got := minorUnitsDecimalString(tc.amount, tc.currency); got != tc.want {
			t.Errorf("minorUnitsDecimalString(%d, %q) = %q, want %q", tc.amount, tc.currency, got, tc.want)
		}
	}
}

func TestDispatchStripeCheckoutCompleted_MalformedJSON(t *testing.T) {
	s := &Service{logger: logrus.New()}
	err := s.DispatchStripeCheckoutCompleted(context.Background(), []byte(`{"id":`))
	if err == nil || !strings.Contains(err.Error(), "failed to parse checkout session") {
		t.Fatalf("expected checkout session parse error, got %v", err)
	}
}

func TestHandleSubscriptionCheckoutCompletedPersistsTierAndPaymentMethod(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	s := &Service{db: mockDB, logger: logrus.New()}

	mock.ExpectQuery("CheckoutAlreadySettled").WillReturnRows(sqlmock.NewRows([]string{"succeeded"}).AddRow(false))
	mock.ExpectQuery("CheckoutReceiptBound").WillReturnRows(sqlmock.NewRows([]string{"bound"}).AddRow(true))
	mock.ExpectBegin()
	expectProviderSubscriptionLock(mock, checkoutTenantID)
	mock.ExpectQuery("HasPendingTierUpgrade").WillReturnRows(sqlmock.NewRows([]string{"pending"}).AddRow(false))
	mock.ExpectQuery("GetTierForBillingChange").WithArgs("tier-pro").WillReturnRows(sqlmock.NewRows([]string{"tier_level", "tier_name", "is_default_prepaid", "is_active", "is_enterprise"}).AddRow(2, "pro", false, true, false))
	mock.ExpectQuery("SelfServiceAdvanceTierChange").WithArgs(checkoutTenantID, "tier-pro").WillReturnRows(sqlmock.NewRows([]string{"changing"}).AddRow(false))
	mock.ExpectQuery("GetSelfServiceNativeSubscriptions").WithArgs(checkoutTenantID).WillReturnRows(sqlmock.NewRows([]string{"stripe_id", "mollie_id", "paid_cancellation_term"}).AddRow("", "", false))
	mock.ExpectExec(subscriptionCheckoutUpdatePattern()).
		WithArgs("cus_123", "sub_456", "tier-pro", nil, nil, checkoutTenantID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectExec(`UPDATE purser\.payment_provider_intents\s+SET provider_subscription_id`).
		WithArgs("sub_456", checkoutTenantID, "cs_test_session").
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := s.handleSubscriptionCheckoutCompleted(
		context.Background(),
		"cs_test_session",
		checkoutTenantID,
		"tier-pro",
		"cus_123",
		"sub_456",
		true,
		"",
	); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestHandleSubscriptionCheckoutCompletedErrorsOnMissingRow(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	s := &Service{db: mockDB, logger: logrus.New()}

	mock.ExpectQuery("CheckoutAlreadySettled").WillReturnRows(sqlmock.NewRows([]string{"succeeded"}).AddRow(false))
	mock.ExpectQuery("CheckoutReceiptBound").WillReturnRows(sqlmock.NewRows([]string{"bound"}).AddRow(true))
	mock.ExpectBegin()
	mock.ExpectQuery("LockTenantSubscriptionForProviderChange").WithArgs("tenant-missing").WillReturnError(sql.ErrNoRows)
	mock.ExpectCommit()

	err = s.handleSubscriptionCheckoutCompleted(
		context.Background(),
		"cs_test_session",
		"tenant-missing",
		"tier-pro",
		"cus_123",
		"sub_456",
		true,
		"",
	)
	if err == nil || !strings.Contains(err.Error(), "no tenant_subscriptions row") {
		t.Fatalf("expected missing-row error, got %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestHandleSubscriptionCheckoutCompletedSkipsWhenTenantMissing(t *testing.T) {
	s := &Service{logger: logrus.New()}

	if err := s.handleSubscriptionCheckoutCompleted(
		context.Background(),
		"cs_test_session",
		"",
		"tier-pro",
		"cus_123",
		"sub_456",
		true,
		"",
	); err != nil {
		t.Fatalf("expected nil error when tenant_id empty, got %v", err)
	}
}

// TestHandleSubscriptionCheckoutCompletedStagesWhenUnpaid asserts that an async
// (unpaid) subscription checkout records the Stripe linkage without activating
// the tier — activation must wait for customer.subscription.updated.
func TestHandleSubscriptionCheckoutCompletedStagesWhenUnpaid(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	s := &Service{db: mockDB, logger: logrus.New()}

	mock.ExpectQuery("CheckoutAlreadySettled").WillReturnRows(sqlmock.NewRows([]string{"succeeded"}).AddRow(false))
	mock.ExpectQuery("CheckoutReceiptBound").WillReturnRows(sqlmock.NewRows([]string{"bound"}).AddRow(true))

	mock.ExpectBegin()
	expectProviderSubscriptionLock(mock, checkoutTenantID)
	mock.ExpectQuery("HasPendingTierUpgrade").WillReturnRows(sqlmock.NewRows([]string{"pending"}).AddRow(false))
	mock.ExpectQuery("GetTierForBillingChange").WithArgs("tier-pro").WillReturnRows(sqlmock.NewRows([]string{"tier_level", "tier_name", "is_default_prepaid", "is_active", "is_enterprise"}).AddRow(2, "pro", false, true, false))
	mock.ExpectQuery("SelfServiceAdvanceTierChange").WithArgs(checkoutTenantID, "tier-pro").WillReturnRows(sqlmock.NewRows([]string{"changing"}).AddRow(false))
	mock.ExpectQuery("GetSelfServiceNativeSubscriptions").WithArgs(checkoutTenantID).WillReturnRows(sqlmock.NewRows([]string{"stripe_id", "mollie_id", "paid_cancellation_term"}).AddRow("", "", false))
	mock.ExpectExec("StageTenantSubscriptionPendingStripe").WithArgs("cus_123", checkoutTenantID).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("LinkStripeIntentSubscription").WithArgs("sub_456", checkoutTenantID, "cs_test_session").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if err := s.handleSubscriptionCheckoutCompleted(
		context.Background(),
		"cs_test_session",
		checkoutTenantID,
		"tier-pro",
		"cus_123",
		"sub_456",
		false,
		"",
	); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestHandleInvoiceCheckoutCompletedPendingWhenUnsettled asserts that an async
// invoice checkout attaches the payment_intent but does not confirm the invoice
// until funds settle.
func TestHandleInvoiceCheckoutCompletedPendingWhenUnsettled(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	s := &Service{db: mockDB, logger: logrus.New()}

	// Only the payment_intent attach runs; no updateInvoicePaymentStatus.
	mock.ExpectExec(`UPDATE purser\.billing_payments`).
		WithArgs("pi_1", "inv-1", checkoutTenantID, "cs_test_session").
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := s.handleInvoiceCheckoutCompleted(
		context.Background(),
		"cs_test_session",
		"pi_1",
		checkoutTenantID,
		"inv-1",
		1500,
		"EUR",
		false,
	); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestHandlePrepaidCheckoutCompletedPendingWhenUnsettled asserts that an async
// top-up persists the provider linkage and commits without crediting the
// balance until funds settle.
func TestHandlePrepaidCheckoutCompletedPendingWhenUnsettled(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	s := &Service{db: mockDB, logger: logrus.New()}

	mock.ExpectBegin()
	mock.ExpectQuery(`(?s)-- name: LockPendingTopupForCheckout.*FROM purser.pending_topups.*FOR UPDATE`).
		WithArgs("topup-1").
		WillReturnRows(pendingTopupRows("pending", checkoutTenantID, "stripe", 1500, "EUR", "cs_test_session", ""))
	mock.ExpectExec("UPDATE purser.pending_topups").
		WithArgs("pi_1", "cs_test_session", "topup-1", checkoutTenantID, "stripe", int64(1500), "EUR").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if err := s.handlePrepaidCheckoutCompleted(
		context.Background(),
		"cs_test_session",
		"pi_1",
		checkoutTenantID,
		"topup-1",
		1500,
		"EUR",
		ProviderStripe,
		false,
	); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func pendingTopupRows(status, tenantID, provider string, amountCents int64, currency, checkoutID, paymentID string) *sqlmock.Rows {
	var checkoutValue any
	if checkoutID != "" {
		checkoutValue = checkoutID
	}
	var paymentValue any
	if paymentID != "" {
		paymentValue = paymentID
	}
	// The stored EUR amount is the identity conversion for EUR and a fixed
	// ECB conversion at 1.25 units per euro otherwise.
	eurAmount, units, source := amountCents, "1", "identity"
	if !strings.EqualFold(currency, "EUR") {
		eurAmount, units, source = amountCents*4/5, "1.25", "ecb"
	}
	return sqlmock.NewRows([]string{
		"net_eur_cents", "vat_eur_cents", "gross_eur_cents", "tax_assessment", "tax_document_id",
		"status", "tenant_id", "provider", "amount_cents", "currency", "checkout_id", "provider_payment_id", "refunded_amount_cents",
		"original_amount_cents", "original_currency", "eur_amount_cents", "fx_units_per_eur", "fx_source", "fx_reference_date",
	}).AddRow(nil, nil, nil, []byte(`{}`), nil, status, tenantID, provider, amountCents, currency, checkoutValue, paymentValue, int64(0),
		amountCents, strings.ToUpper(currency), eurAmount, units, source, time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC))
}

func subscriptionCheckoutUpdatePattern() string {
	return `(?s)UPDATE purser\.tenant_subscriptions.*` +
		`tier_id = COALESCE\(\s*NULLIF\(\$3::text, ''\)::uuid,\s*CASE WHEN pending_reason = 'stripe_checkout' THEN pending_tier_id END,\s*tier_id\s*\).*` +
		`pending_tier_id = CASE.*pending_reason = 'stripe_checkout'.*pending_tier_id = NULLIF\(\$3::text, ''\)::uuid.*` +
		`pending_effective_at = CASE.*pending_reason = 'stripe_checkout'.*pending_tier_id = NULLIF\(\$3::text, ''\)::uuid.*` +
		`pending_reason = CASE.*pending_reason = 'stripe_checkout'.*pending_tier_id = NULLIF\(\$3::text, ''\)::uuid.*` +
		`pending_intent_id = CASE.*pending_reason = 'stripe_checkout'.*pending_tier_id = NULLIF\(\$3::text, ''\)::uuid.*` +
		`WHERE tenant_id = \$6::text::uuid`
}

func withDefaultTransport(t *testing.T, transport http.RoundTripper) {
	t.Helper()
	old := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = old })
}

func expectProviderSubscriptionLock(mock sqlmock.Sqlmock, tenant string) {
	mock.ExpectQuery("LockTenantSubscriptionForProviderChange").WithArgs(tenant).WillReturnRows(sqlmock.NewRows([]string{"subscription_id", "tier_id", "status", "billing_model", "stripe_subscription_id", "mollie_subscription_id", "pending_reason", "free_fallback_provider_stopping", "free_fallback_provider_ended_at"}).AddRow("sub-local-1", "tier", "active", "postpaid", nil, nil, nil, false, nil))
	mock.ExpectQuery("IsTenantBillingClosed").WillReturnRows(sqlmock.NewRows([]string{"closed"}).AddRow(false))
	mock.ExpectQuery("GetSubscriptionOperatorGrant").WithArgs(tenant).WillReturnError(sql.ErrNoRows)
}
