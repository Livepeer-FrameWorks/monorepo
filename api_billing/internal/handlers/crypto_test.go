package handlers

import (
	"context"
	"database/sql"
	"math/big"
	"testing"
	"time"

	"frameworks/api_billing/internal/fx"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/shopspring/decimal"
	"github.com/sirupsen/logrus"
)

func TestConfirmPrepaidTopupCreatesBalanceAndTransaction(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	mock.ExpectBegin()
	tx, err := mockDB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("failed to begin transaction: %v", err)
	}

	// The quote locked USD 25.00 at EUR 20.00.
	quote := fx.Record{
		OriginalMinor: 2500, OriginalCurrency: "USD", EURMinor: 2000,
		UnitsPerEUR: decimal.RequireFromString("1.25"), Source: fx.SourceECB,
		ReferenceDate: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC),
	}
	wallet := PendingWallet{
		ID:                      "wallet-1",
		TenantID:                "tenant-1",
		Purpose:                 "prepaid",
		ExpectedAmountCents:     int64Ptr(2500),
		Asset:                   "USDC",
		ExpectedAmountBaseUnits: big.NewInt(25_000_000),
		FX:                      &quote,
		CreditedAmountCurrency:  "EUR",
	}

	currency := "EUR"

	mock.ExpectQuery("-- name: LockSubscriptionForPrepaidStanding").WillReturnError(sql.ErrNoRows)
	mock.ExpectExec("INSERT INTO purser.prepaid_balances").
		WithArgs("tenant-1", currency).
		WillReturnResult(sqlmock.NewResult(0, 0))

	mock.ExpectQuery("UPDATE purser.prepaid_balances").
		WithArgs(int64(2000), "tenant-1", currency).
		WillReturnRows(sqlmock.NewRows([]string{"balance_cents"}).AddRow(int64(2000)))

	mock.ExpectExec("INSERT INTO purser.balance_transactions").
		WithArgs(sqlmock.AnyArg(), "tenant-1", int64(2000), int64(2000), "topup",
			"Crypto top-up via USDC (0xabc)", "wallet-1", "crypto_payment",
			nil, nil, nil, nil, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))

	mock.ExpectExec("UPDATE purser.crypto_wallets").
		WithArgs(int64(2000), "EUR", "wallet-1", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 1))

	mock.ExpectRollback()

	cm := &CryptoMonitor{db: mockDB, logger: logrus.New()}
	// USDC at 6 decimals: 25.00 USDC = 25_000_000 base units, credits the
	// quote's EUR 20.00.
	txBaseUnits := new(big.Int).SetInt64(25_000_000)
	creditedCents, creditedCurrency, err := cm.confirmPrepaidTopup(context.Background(), tx, wallet, CryptoTransaction{
		Hash: "0xabc",
	}, txBaseUnits, time.Now())
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if creditedCents != 2000 {
		t.Fatalf("creditedCents = %d, want 2000", creditedCents)
	}
	if creditedCurrency != "EUR" {
		t.Fatalf("creditedCurrency = %q, want EUR", creditedCurrency)
	}

	if err := tx.Rollback(); err != nil {
		t.Fatalf("failed to rollback: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestConfirmInvoicePaymentUpdatesPendingIntent(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer mockDB.Close()

	mock.ExpectBegin()
	dbTx, err := mockDB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("failed to begin transaction: %v", err)
	}

	invoiceID := "invoice-1"
	wallet := PendingWallet{
		ID:            "wallet-1",
		TenantID:      "tenant-1",
		Purpose:       "invoice",
		InvoiceID:     &invoiceID,
		Asset:         "USDC",
		Network:       "base",
		WalletAddress: "0xwallet",
	}
	chainTx := CryptoTransaction{Hash: "0xtx", BlockNumber: 123}

	mock.ExpectQuery("UPDATE purser.billing_payments payment").
		WithArgs("0xtx", sqlmock.AnyArg(), "42.5", "USDC", "base", int64(123), sqlmock.AnyArg(), "invoice-1", "tenant-1", "crypto_usdc", "0xwallet").
		WillReturnRows(sqlmock.NewRows([]string{"id", "amount", "currency"}).AddRow("payment-1", 42.50, "EUR"))
	mock.ExpectExec("UPDATE purser.billing_invoices").
		WithArgs(sqlmock.AnyArg(), "invoice-1", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("FROM purser.invoice_line_items li").
		WithArgs("invoice-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "cluster_id", "cluster_owner_tenant_id", "operator_credit_cents", "platform_fee_cents", "currency", "period_start", "period_end",
		}))
	mock.ExpectQuery(`WITH provider_lines`).
		WithArgs("invoice-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "storage_provider_tenant_id", "storage_provider_cluster_id", "storage_backend",
			"usage_type", "currency", "period_start", "period_end", "allocated_gross_cents",
		}))
	mock.ExpectRollback()

	cm := &CryptoMonitor{db: mockDB, logger: logrus.New()}
	payment, err := cm.confirmInvoicePayment(context.Background(), dbTx, wallet, chainTx, 42.5, time.Now())
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if payment.PaymentID != "payment-1" || payment.Amount != 42.50 || payment.Currency != "EUR" {
		t.Fatalf("unexpected payment result: %+v", payment)
	}

	if err := dbTx.Rollback(); err != nil {
		t.Fatalf("failed to rollback: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestEvaluatePayment_DetectsAndConfirms(t *testing.T) {
	cm := &CryptoMonitor{logger: logrus.New()}
	network := NetworkConfig{Confirmations: 2}
	wallet := PendingWallet{Asset: "USDC", Purpose: "prepaid"}

	// 1.0 USDC = 1_000_000 base units; expected 1.0 USDC equivalent.
	tx := CryptoTransaction{Value: "1000000", Confirmations: 1}
	match := cm.evaluatePayment(tx, wallet, 1.0, network)
	if !match.amountSeen {
		t.Fatalf("expected amount to match")
	}
	if match.confirmed {
		t.Fatalf("expected NOT confirmed at 1/2 confirmations")
	}

	tx.Confirmations = 2
	match = cm.evaluatePayment(tx, wallet, 1.0, network)
	if !match.amountSeen || !match.confirmed {
		t.Fatalf("expected amount seen + confirmed, got %+v", match)
	}
}

func TestEvaluatePayment_PrepaidETHComparesBaseUnits(t *testing.T) {
	cm := &CryptoMonitor{logger: logrus.New()}
	network := NetworkConfig{Confirmations: 1}
	// Quote: 0.015 ETH = 15_000_000_000_000_000 wei. Locked at $3300/ETH.
	expectedBaseUnits, _ := new(big.Int).SetString("15000000000000000", 10)
	wallet := PendingWallet{
		Asset:                   "ETH",
		Purpose:                 "prepaid",
		ExpectedAmountBaseUnits: expectedBaseUnits,
		QuotedPriceUSD:          decimal.NewFromInt(3300),
	}

	// Exactly the quoted amount → seen.
	tx := CryptoTransaction{Value: "15000000000000000", Confirmations: 1}
	match := cm.evaluatePayment(tx, wallet, 0, network)
	if !match.amountSeen {
		t.Fatalf("expected amountSeen for exact match")
	}

	// 1% under (below 0.5% tolerance) → not seen.
	tx.Value = "14850000000000000"
	match = cm.evaluatePayment(tx, wallet, 0, network)
	if match.amountSeen {
		t.Fatalf("expected amountSeen=false for 1%% underpay")
	}
}

func TestEvaluatePayment_InvoiceETHComparesQuotedBaseUnits(t *testing.T) {
	cm := &CryptoMonitor{logger: logrus.New()}
	network := NetworkConfig{Confirmations: 3}
	expectedBaseUnits, _ := new(big.Int).SetString("15000000000000000", 10)
	wallet := PendingWallet{
		Asset:                   "ETH",
		Purpose:                 "invoice",
		ExpectedAmountBaseUnits: expectedBaseUnits,
		QuotedPriceUSD:          decimal.NewFromInt(3300),
	}

	tx := CryptoTransaction{Value: "15000000000000000", Confirmations: 2}
	match := cm.evaluatePayment(tx, wallet, 0, network)
	if !match.amountSeen {
		t.Fatalf("expected amountSeen for exact invoice quote")
	}
	if match.confirmed {
		t.Fatalf("expected invoice quote to wait for required confirmations")
	}

	tx.Confirmations = 3
	match = cm.evaluatePayment(tx, wallet, 0, network)
	if !match.amountSeen || !match.confirmed {
		t.Fatalf("expected invoice quote seen + confirmed, got %+v", match)
	}
}

func TestCreditInvoiceOverpaymentUsesLockedQuoteAndAtomicLedger(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.ExpectBegin()
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// The quote priced 10 USDC (USD 10.00) at EUR 9.00; a 1.5 USDC surplus
	// credits the same EUR per base unit.
	quote := fx.Record{
		OriginalMinor: 1000, OriginalCurrency: "USD", EURMinor: 900,
		UnitsPerEUR: decimal.RequireFromString("1.1111111111"), Source: fx.SourceECB,
		ReferenceDate: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC),
	}
	wallet := PendingWallet{
		ID: "wallet-overpay", TenantID: "tenant-overpay", Purpose: "invoice", Asset: "USDC",
		ExpectedAmountBaseUnits: big.NewInt(10_000_000), QuotedPriceUSD: decimal.NewFromInt(1),
		FX: &quote, InvoiceCurrency: stringPtr("EUR"),
	}
	mock.ExpectQuery("-- name: LockSubscriptionForPrepaidStanding").WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(`INSERT INTO purser\.prepaid_balances`).
		WithArgs("tenant-overpay", "EUR").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`UPDATE purser\.prepaid_balances`).
		WithArgs(int64(135), "tenant-overpay", "EUR").
		WillReturnRows(sqlmock.NewRows([]string{"balance_cents"}).AddRow(int64(335)))
	mock.ExpectExec(`INSERT INTO purser\.balance_transactions`).
		WithArgs(sqlmock.AnyArg(), "tenant-overpay", int64(135), int64(335),
			"topup", "Crypto invoice overpayment via USDC", "wallet-overpay",
			"crypto_invoice_overpayment", "system", nil,
			"confirmed receipt exceeded exact invoice quote", nil, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE purser\.crypto_wallets`).
		WithArgs(int64(135), "EUR", "wallet-overpay", "tenant-overpay").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectRollback()

	monitor := &CryptoMonitor{db: db, logger: logrus.New()}
	cents, currency, err := monitor.creditInvoiceOverpaymentTx(
		context.Background(), tx, wallet, big.NewInt(11_500_000), time.Now(),
	)
	if err != nil {
		t.Fatalf("creditInvoiceOverpaymentTx: %v", err)
	}
	if cents != 135 || currency != "EUR" {
		t.Fatalf("unexpected overpayment allocation: %d %s", cents, currency)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestQuotedEURCentsScalesTheLockedQuote(t *testing.T) {
	quote := fx.Record{
		OriginalMinor: 1087, OriginalCurrency: "USD", EURMinor: 1000,
		UnitsPerEUR: decimal.RequireFromString("1.0870"), Source: fx.SourceECB,
		ReferenceDate: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC),
	}
	wallet := PendingWallet{ID: "wallet", ExpectedAmountBaseUnits: big.NewInt(10_870_000), FX: &quote}
	if got, err := quotedEURCents(wallet, big.NewInt(10_870_000)); err != nil || got != 1000 {
		t.Fatalf("exact receipt credit = %d, %v; want the quoted EUR 1000", got, err)
	}
	if got, err := quotedEURCents(wallet, big.NewInt(21_740_000)); err != nil || got != 2000 {
		t.Fatalf("double receipt credit = %d, %v; want 2000", got, err)
	}
	if _, err := quotedEURCents(PendingWallet{ID: "legacy", ExpectedAmountBaseUnits: big.NewInt(1)}, big.NewInt(1)); err == nil {
		t.Fatal("a wallet without FX fields must not be credited")
	}
}

func int64Ptr(val int64) *int64 {
	return &val
}
