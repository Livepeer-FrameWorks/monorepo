package grpc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/shopspring/decimal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type capturedPaymentIDArgument struct{ paymentID *string }

func (argument capturedPaymentIDArgument) Match(value driver.Value) bool {
	actual, ok := value.(string)
	return ok && argument.paymentID != nil && *argument.paymentID != "" && actual == *argument.paymentID
}

const (
	paymentInvoiceID = "81000000-0000-4000-8000-000000000001"
	paymentTenantID  = "82000000-0000-4000-8000-000000000001"
	paymentID        = "83000000-0000-4000-8000-000000000001"
)

func configureCardOnlyPayments(t *testing.T) {
	t.Helper()
	appconfigtest.Set(t, "CRYPTO_DEPOSITS_ENABLED", "false")
	appconfigtest.Set(t, "PAYMENT_CARD_PROVIDER", "stripe")
	appconfigtest.Set(t, "WEBAPP_PUBLIC_URL", "https://app.example.test")
	appconfigtest.Set(t, "STRIPE_SECRET_KEY", "sk_test")
	appconfigtest.Set(t, "STRIPE_WEBHOOK_SECRET", "whsec_test")
	appconfigtest.Set(t, "MOLLIE_API_KEY", "")
	appconfigtest.Set(t, "GATEWAY_PUBLIC_URL", "")
}

func paymentTenantContext() context.Context {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyTenantID, paymentTenantID)
	return context.WithValue(ctx, ctxkeys.KeyUserID, "user-1")
}

func expectInvoicePaymentExpiration(mock sqlmock.Sqlmock) {
	for _, payment := range []struct {
		asset  string
		method string
	}{{asset: "ETH", method: "crypto_eth"}, {asset: "USDC", method: "crypto_usdc"}} {
		mock.ExpectBegin()
		mock.ExpectExec("-- name: FailExpiredCryptoInvoicePayments").
			WithArgs(payment.method, paymentInvoiceID, paymentTenantID, payment.asset).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("-- name: ExpireCryptoInvoiceWallets").
			WithArgs(paymentInvoiceID, paymentTenantID, payment.asset).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectCommit()
	}
	mock.ExpectExec("-- name: ExpireStaleCardInvoicePayments").
		WithArgs(paymentInvoiceID, paymentTenantID).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("-- name: ListStaleProviderCardInvoicePayments").
		WithArgs(paymentInvoiceID, paymentTenantID).
		WillReturnRows(sqlmock.NewRows([]string{"payment_id", "provider_payment_id"}))
}

func expectInvoicePaymentLockAndBalance(mock sqlmock.Sqlmock, total, paid string) {
	mock.ExpectBegin()
	mock.ExpectExec("-- name: LockInvoicePaymentCreation").WithArgs(paymentInvoiceID).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("-- name: GetPayableInvoiceBalance").WithArgs(paymentInvoiceID, paymentTenantID).
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "total_cents", "currency", "net_paid_cents"}).AddRow(
			paymentTenantID, decimal.RequireFromString(total).Shift(2).IntPart(), "EUR", decimal.RequireFromString(paid).Shift(2).IntPart()))
}

func activeInvoicePaymentRows(method, amount string, paymentURL any, count int32) *sqlmock.Rows {
	amountCents := decimal.RequireFromString(amount).Shift(2).IntPart()
	return sqlmock.NewRows([]string{"id", "method", "amount", "currency", "tx_id", "payment_url", "created_at", "active_count",
		"original_amount_cents", "original_currency", "eur_amount_cents", "fx_units_per_eur", "fx_source", "fx_reference_date"}).
		AddRow(paymentID, method, amount, "EUR", nil, paymentURL, time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC), count,
			amountCents, "EUR", amountCents, "1.0000000000", "identity", time.Date(2026, 8, 31, 0, 0, 0, 0, time.UTC))
}

func TestCreatePaymentReplaysExistingCardIntentWithoutDuplicatingMoneyMovement(t *testing.T) {
	configureCardOnlyPayments(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expectInvoicePaymentExpiration(mock)
	expectInvoicePaymentLockAndBalance(mock, "20.00", "5.00")
	mock.ExpectQuery("-- name: GetActiveInvoicePayment").WithArgs(paymentInvoiceID, paymentTenantID).
		WillReturnRows(activeInvoicePaymentRows("card", "15.00", "https://checkout.example.test/session", 1))
	mock.ExpectCommit()

	server := &PurserServer{db: db, logger: logging.NewLogger()}
	response, err := server.CreatePayment(paymentTenantContext(), &purserpb.PaymentRequest{InvoiceId: paymentInvoiceID, Method: "CARD"})
	if err != nil {
		t.Fatal(err)
	}
	if response.GetId() != paymentID || response.GetAmount() != 15 || response.GetCurrency() != "EUR" || response.GetStatus() != "pending" || response.GetPaymentUrl() != "https://checkout.example.test/session" {
		t.Fatalf("replayed payment = %+v", response)
	}
	if response.GetExpiresAt().AsTime().Sub(response.GetCreatedAt().AsTime()) != 24*time.Hour {
		t.Fatalf("card intent expiry = %v", response.GetExpiresAt().AsTime().Sub(response.GetCreatedAt().AsTime()))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// expectInvoicePaymentFXBasis serves the EUR invoice of expectInvoicePaymentLockAndBalance
// with its 5.00 already paid.
func expectInvoicePaymentFXBasis(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("-- name: GetInvoicePaymentFXBasis").WithArgs(paymentInvoiceID, paymentTenantID).
		WillReturnRows(sqlmock.NewRows([]string{"amount_cents", "currency", "presentment_amount_cents", "presentment_currency",
			"presentment_units_per_eur", "presentment_reference_date", "paid_original_cents", "paid_eur_cents"}).
			AddRow(int64(2000), "EUR", int64(2000), "EUR", "1.0000000000", time.Date(2026, 8, 31, 0, 0, 0, 0, time.UTC), int64(500), int64(500)))
}

func expectNewPendingCardPayment(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("-- name: GetActiveInvoicePayment").WithArgs(paymentInvoiceID, paymentTenantID).WillReturnError(sql.ErrNoRows)
	expectInvoicePaymentFXBasis(mock)
	mock.ExpectExec("-- name: CreatePendingInvoicePayment").
		WithArgs(sqlmock.AnyArg(), paymentInvoiceID, "card", "15.00", "EUR", "", sqlmock.AnyArg(),
			int64(1500), int64(1500), "1", "identity", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	created := expectDomainEvent(mock, "billing.payment_created", paymentTenantID)
	mock.ExpectQuery("-- name: EnqueueBillingEventOutbox").
		WithArgs(sameEventID{created}, "payment_created", paymentTenantID, "user-1", "payment", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("84000000-0000-4000-8000-000000000001"))
	mock.ExpectCommit()
}

func TestCreatePaymentPersistsIntentAndAuditEventBeforeProviderCall(t *testing.T) {
	configureCardOnlyPayments(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expectInvoicePaymentExpiration(mock)
	expectInvoicePaymentLockAndBalance(mock, "20.00", "5.00")
	expectNewPendingCardPayment(mock)

	var providerPaymentID string
	server := &PurserServer{
		db: db, logger: logging.NewLogger(),
		invoiceCardCheckout: func(_ context.Context, paymentID, invoiceID, tenantID string, amount decimal.Decimal, currency, returnURL string) (string, string, error) {
			providerPaymentID = paymentID
			if invoiceID != paymentInvoiceID || tenantID != paymentTenantID || !amount.Equal(decimal.RequireFromString("15.00")) || currency != "EUR" || returnURL != "/account/billing/return" {
				t.Fatalf("provider checkout arguments = %q/%q/%s/%s/%q", invoiceID, tenantID, amount, currency, returnURL)
			}
			return "https://checkout.example.test/new", "cs_new", nil
		},
	}
	mock.ExpectExec("-- name: AttachCardCheckoutToPendingPayment").
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), capturedPaymentIDArgument{paymentID: &providerPaymentID}).
		WillReturnResult(sqlmock.NewResult(0, 1))

	response, err := server.CreatePayment(paymentTenantContext(), &purserpb.PaymentRequest{InvoiceId: paymentInvoiceID, Method: "card", ReturnUrl: "/account/billing/return"})
	if err != nil {
		t.Fatal(err)
	}
	if providerPaymentID == "" || response.GetId() != providerPaymentID || response.GetPaymentUrl() != "https://checkout.example.test/new" || response.GetAmount() != 15 || response.GetMethod() != "card" {
		t.Fatalf("created payment = %+v, provider id=%q", response, providerPaymentID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestCreatePaymentProviderFailureReleasesDurableReservation(t *testing.T) {
	configureCardOnlyPayments(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expectInvoicePaymentExpiration(mock)
	expectInvoicePaymentLockAndBalance(mock, "20.00", "5.00")
	expectNewPendingCardPayment(mock)

	var providerPaymentID string
	server := &PurserServer{
		db: db, logger: logging.NewLogger(),
		invoiceCardCheckout: func(_ context.Context, paymentID, _, _ string, _ decimal.Decimal, _, _ string) (string, string, error) {
			providerPaymentID = paymentID
			return "", "", errors.New("provider unavailable")
		},
	}
	mock.ExpectExec("-- name: MarkPendingInvoicePaymentFailed").
		WithArgs(capturedPaymentIDArgument{paymentID: &providerPaymentID}).
		WillReturnResult(sqlmock.NewResult(0, 1))

	_, err = server.CreatePayment(paymentTenantContext(), &purserpb.PaymentRequest{InvoiceId: paymentInvoiceID, Method: "card"})
	if status.Code(err) != codes.Internal || providerPaymentID == "" {
		t.Fatalf("provider failure = %v, payment id=%q", err, providerPaymentID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestCreatePaymentRejectsAmbiguousOrStalePendingIntents(t *testing.T) {
	tests := []struct {
		name     string
		method   string
		amount   string
		count    int32
		wantCode codes.Code
	}{
		{name: "multiple active intents", method: "card", amount: "15.00", count: 2, wantCode: codes.FailedPrecondition},
		{name: "different method already reserved", method: "crypto_eth", amount: "15.00", count: 1, wantCode: codes.FailedPrecondition},
		{name: "reserved amount is stale", method: "card", amount: "14.99", count: 1, wantCode: codes.FailedPrecondition},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configureCardOnlyPayments(t)
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			expectInvoicePaymentExpiration(mock)
			expectInvoicePaymentLockAndBalance(mock, "20.00", "5.00")
			mock.ExpectQuery("-- name: GetActiveInvoicePayment").WithArgs(paymentInvoiceID, paymentTenantID).
				WillReturnRows(activeInvoicePaymentRows(test.method, test.amount, nil, test.count))
			mock.ExpectRollback()

			_, err = (&PurserServer{db: db, logger: logging.NewLogger()}).CreatePayment(paymentTenantContext(), &purserpb.PaymentRequest{InvoiceId: paymentInvoiceID, Method: "card"})
			if status.Code(err) != test.wantCode {
				t.Fatalf("code = %v, want %v (err=%v)", status.Code(err), test.wantCode, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A pending crypto payment has its wallet as ID and no URL. It is resumed; only a card payment in that state is not.
func TestCreatePaymentResumesCryptoAndKeepsItApartFromCard(t *testing.T) {
	const wallet = "0x00000000000000000000000000000000000000c7"
	for _, pending := range []string{"crypto_usdc", "card"} {
		t.Run("pending "+pending, func(t *testing.T) {
			configureCardOnlyPayments(t)
			appconfigtest.Set(t, "CRYPTO_DEPOSITS_ENABLED", "true")
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectQuery("-- name: GetHDWalletXpub").WillReturnRows(sqlmock.NewRows([]string{"xpub"}).AddRow("xpub-test"))
			expectInvoicePaymentExpiration(mock)
			expectInvoicePaymentLockAndBalance(mock, "20.00", "5.00")
			quoted := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
			mock.ExpectQuery("-- name: GetActiveInvoicePayment").WithArgs(paymentInvoiceID, paymentTenantID).
				WillReturnRows(sqlmock.NewRows([]string{"id", "method", "amount", "currency", "tx_id", "payment_url", "created_at", "active_count",
					"original_amount_cents", "original_currency", "eur_amount_cents", "fx_units_per_eur", "fx_source", "fx_reference_date"}).
					AddRow(paymentID, pending, "15.00", "EUR", wallet, nil, quoted, 1, int64(1500), "EUR", int64(1500), "1.0000000000", "identity", quoted))
			if pending == "card" {
				mock.ExpectRollback()
			} else {
				mock.ExpectCommit()
				mock.ExpectQuery("-- name: GetActiveInvoiceCryptoPaymentQuote").WithArgs(paymentInvoiceID, paymentTenantID, "USDC").
					WillReturnRows(sqlmock.NewRows([]string{"wallet_address", "expected_amount_base_units", "quoted_price_usd", "quote_source",
						"asset", "network", "quoted_at", "expires_at"}).
						AddRow(wallet, "17000000", "1.00", "test", "USDC", "base", quoted, quoted.Add(30*time.Minute)))
			}

			response, err := (&PurserServer{db: db, logger: logging.NewLogger()}).CreatePayment(paymentTenantContext(),
				&purserpb.PaymentRequest{InvoiceId: paymentInvoiceID, Method: "crypto_usdc"})
			if pending == "card" {
				// The mock allows no other statement, so no wallet or quote is created.
				if status.Code(err) != codes.FailedPrecondition {
					t.Errorf("crypto beside a pending card payment = %v, want FailedPrecondition", err)
				}
			} else if err != nil || response.GetId() != paymentID || response.GetWalletAddress() != wallet {
				t.Errorf("resumed crypto payment = %+v, %v; want %s to %s", response, err, paymentID, wallet)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCreatePaymentRejectsSettledAndForeignInvoices(t *testing.T) {
	t.Run("no outstanding balance", func(t *testing.T) {
		configureCardOnlyPayments(t)
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		expectInvoicePaymentExpiration(mock)
		expectInvoicePaymentLockAndBalance(mock, "10.00", "10.00")
		mock.ExpectQuery("-- name: GetActiveInvoicePayment").WithArgs(paymentInvoiceID, paymentTenantID).WillReturnError(sql.ErrNoRows)
		mock.ExpectRollback()
		_, err = (&PurserServer{db: db, logger: logging.NewLogger()}).CreatePayment(paymentTenantContext(), &purserpb.PaymentRequest{InvoiceId: paymentInvoiceID, Method: "card"})
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("code = %v (err=%v)", status.Code(err), err)
		}
	})

	t.Run("invoice not tenant payable", func(t *testing.T) {
		configureCardOnlyPayments(t)
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		expectInvoicePaymentExpiration(mock)
		mock.ExpectBegin()
		mock.ExpectExec("-- name: LockInvoicePaymentCreation").WithArgs(paymentInvoiceID).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery("-- name: GetPayableInvoiceBalance").WithArgs(paymentInvoiceID, paymentTenantID).WillReturnError(sql.ErrNoRows)
		mock.ExpectRollback()
		_, err = (&PurserServer{db: db, logger: logging.NewLogger()}).CreatePayment(paymentTenantContext(), &purserpb.PaymentRequest{InvoiceId: paymentInvoiceID, Method: "card"})
		if status.Code(err) != codes.NotFound {
			t.Fatalf("code = %v (err=%v)", status.Code(err), err)
		}
	})
}

func TestCreatePaymentRequiresAuthenticatedTenantAndAvailableMethod(t *testing.T) {
	configureCardOnlyPayments(t)
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := &PurserServer{db: db, logger: logging.NewLogger()}
	_, err = server.CreatePayment(context.Background(), &purserpb.PaymentRequest{InvoiceId: paymentInvoiceID, Method: "card"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("missing tenant code = %v", status.Code(err))
	}
	_, err = server.CreatePayment(paymentTenantContext(), &purserpb.PaymentRequest{InvoiceId: paymentInvoiceID, Method: "bank_transfer"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unavailable method code = %v", status.Code(err))
	}
}
