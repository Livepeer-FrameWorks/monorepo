package handlers

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/shopspring/decimal"
	"github.com/sirupsen/logrus"
)

// An ETH quote locks the price for the life of the deposit address. Crediting
// any larger receipt at that price lets a tenant buy unlimited credit at a
// stale rate after the market moves, so a receipt beyond the quote's tolerance
// is retained for review instead of credited.
func TestAllocateObservedDepositRetainsPriceLockedOverpaymentForReview(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cm := &CryptoMonitor{db: db, logger: logrus.New()}
	expected, _ := new(big.Int).SetString("15000000000000000", 10)
	quotedCents := int64(5000)
	wallet := PendingWallet{
		ID: "11111111-1111-4111-8111-111111111111", TenantID: "22222222-2222-4222-8222-222222222222",
		Purpose: "prepaid", Asset: "ETH", Network: "arbitrum", WalletAddress: "0x3333333333333333333333333333333333333333",
		ExpiresAt: time.Now().Add(time.Hour), ExpectedAmountBaseUnits: expected, ExpectedAmountCents: &quotedCents,
		QuotedPriceUSD: decimal.NewFromInt(3300), QuoteSource: "chainlink",
	}
	const eventID = "44444444-4444-4444-8444-444444444444"
	mock.ExpectExec(`UPDATE purser.crypto_wallets\s+SET status = 'review_required'`).
		WithArgs(sqlmock.AnyArg(), "150000000000000000", sqlmock.AnyArg(), sqlmock.AnyArg(), wallet.ID, wallet.TenantID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE purser.crypto_deposit_events`).
		WithArgs(wallet.ID, cryptoPriceLockedOverpaymentReviewReason, eventID).
		WillReturnResult(sqlmock.NewResult(0, 1))

	cm.allocateObservedDeposit(context.Background(), eventID, "0xoverpay", 100, "150000000000000000", wallet)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("10x ETH receipt at a locked price was not retained for review: %v", err)
	}
}

func TestExceedsPriceLockedQuoteToleratesSmallSurplusAndOneToOneAssets(t *testing.T) {
	expected := big.NewInt(1_000_000)
	eth := PendingWallet{QuoteSource: "chainlink", ExpectedAmountBaseUnits: expected}
	usdc := PendingWallet{QuoteSource: "one_to_one", ExpectedAmountBaseUnits: expected}
	for _, tc := range []struct {
		name     string
		wallet   PendingWallet
		received int64
		want     bool
	}{
		{"exact ETH", eth, 1_000_000, false},
		{"ETH within 1%", eth, 1_010_000, false},
		{"ETH beyond 1%", eth, 1_010_001, true},
		{"USDC overpayment", usdc, 10_000_000, false},
	} {
		if got := exceedsPriceLockedQuote(tc.wallet, big.NewInt(tc.received)); got != tc.want {
			t.Errorf("%s: exceeds=%v, want %v", tc.name, got, tc.want)
		}
	}
}
