//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"frameworks/api_billing/internal/fx"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

// prepaidTenant makes a prepaid tenant with the given subscription status and EUR ledger balance.
func prepaidTenant(t *testing.T, db *sql.DB, status string, balanceCents int64) string {
	t.Helper()
	tenantID, tierID := uuid.NewString(), uuid.NewString()
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO purser.billing_tiers (id, tier_name, display_name) VALUES ($1, $2, 'Prepaid standing tier')`, []any{tierID, "standing-" + tierID}},
		{`INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, status, billing_model, billing_email)
		  VALUES ($1, $2, $3, 'prepaid', 'billing@example.test')`, []any{tenantID, tierID, status}},
		{`INSERT INTO purser.prepaid_balances (tenant_id, currency, balance_cents) VALUES ($1, 'EUR', $2)`, []any{tenantID, balanceCents}},
	} {
		if _, err := db.Exec(statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	return tenantID
}

func subscriptionStatusOf(t *testing.T, db *sql.DB, tenantID string) (status string) {
	t.Helper()
	if err := db.QueryRow(`SELECT status FROM purser.tenant_subscriptions WHERE tenant_id = $1`, tenantID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func balanceOf(t *testing.T, db *sql.DB, tenantID string) (balance int64) {
	t.Helper()
	if err := db.QueryRow(`SELECT balance_cents FROM purser.prepaid_balances WHERE tenant_id = $1 AND currency = 'EUR'`, tenantID).Scan(&balance); err != nil {
		t.Fatal(err)
	}
	return balance
}

// Usage takes a tenant to -11 EUR, and the enforcer is told so. Before it suspends, a 50 EUR top-up commits; the top-up
// found an active tenant and changed nothing. The suspension must not write the balance it was told.
func TestSuspensionIgnoresABalanceThatWasCreditedSince_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	ctx := context.Background()
	enforcer := NewThresholdEnforcer(db, logging.NewLogger(), nil, nil, nil)

	tenantID := prepaidTenant(t, db, "active", -1100)
	if _, err := db.Exec(`UPDATE purser.prepaid_balances SET balance_cents = balance_cents + 5000 WHERE tenant_id = $1`, tenantID); err != nil {
		t.Fatal(err)
	}
	if err := enforcer.EnforcePrepaidThresholds(ctx, tenantID, 0, -1100); err != nil {
		t.Fatal(err)
	}
	if status := subscriptionStatusOf(t, db, tenantID); status != "active" {
		t.Errorf("a tenant with %d EUR cents is %s after a suspension computed from -1100, want active", balanceOf(t, db, tenantID), status)
	}

	// A suspension written before a top-up committed is undone by the enforcer that next looks at the balance.
	suspended := prepaidTenant(t, db, "suspended", 3900)
	if err := enforcer.EnforcePrepaidThresholds(ctx, suspended, 0, -1100); err != nil {
		t.Fatal(err)
	}
	if status := subscriptionStatusOf(t, db, suspended); status != "active" {
		t.Errorf("a suspended tenant with 3900 EUR cents is %s, want active", status)
	}

	// The balance it has now still suspends.
	unfunded := prepaidTenant(t, db, "active", -1100)
	if err := enforcer.EnforcePrepaidThresholds(ctx, unfunded, 0, -1100); err != nil {
		t.Fatal(err)
	}
	if status := subscriptionStatusOf(t, db, unfunded); status != "suspended" {
		t.Errorf("a tenant at -1100 EUR cents is %s, want suspended", status)
	}
}

// A suspended prepaid tenant pays a USDC deposit that lifts its balance over the suspension threshold.
func TestCryptoDepositReactivatesSuspendedTenant_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	ctx := context.Background()
	now := time.Now().UTC()
	tenantID := prepaidTenant(t, db, "suspended", -2000)
	walletID := uuid.NewString()
	address := "0x00000000000000000000000000000000000000d8"
	// 15 USDC is quoted at 1250 EUR cents.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO purser.crypto_wallets (
			id, tenant_id, purpose, expected_amount_cents, asset, network, wallet_address,
			derivation_index, derivation_xpub, status, expires_at, expected_amount_base_units,
			quoted_price_usd, quoted_at, quote_source, credited_amount_currency, tax_document_kind,
			tax_profile_snapshot,
			original_amount_cents, original_currency, eur_amount_cents, fx_units_per_eur, fx_source, fx_reference_date
		) VALUES ($1, $2, 'prepaid', 1000, 'USDC', 'arbitrum', $3, 12, 'xpub-standing', 'pending',
		          NOW() + INTERVAL '1 hour', 15000000, 1, $4, 'one_to_one', 'EUR', 'simplified', '{}',
		          1000, 'GBP', 1250, 0.8, 'ecb', $5)
	`, walletID, tenantID, address, now.Add(-time.Hour), fx.Date(now.AddDate(0, 0, -1))); err != nil {
		t.Fatalf("insert wallet: %v", err)
	}
	storeRates(t, db, now, map[string]string{"USD": "1.0000", "GBP": "0.8000"})
	if _, err := db.ExecContext(ctx, `
		INSERT INTO purser.crypto_deposit_events (
			network, asset, tx_hash, log_index, block_number, block_hash, to_address,
			amount_base_units, status, confirmations, confirmed_at
		) VALUES ('arbitrum', 'USDC', $1, 0, 100, $2, $3, 15000000, 'confirmed', 100, NOW())
	`, "0x"+strings.Repeat("9", 64), "0x"+strings.Repeat("a", 64), address); err != nil {
		t.Fatalf("insert deposit event: %v", err)
	}

	monitor := &CryptoMonitor{
		db: db, logger: logging.NewLogger(), priceFeed: NewPriceFeed(nil, logging.NewLogger()),
		taxInvoices: &X402Handler{
			db: db, logger: logging.NewLogger(), supplierName: "FrameWorks B.V.", supplierAddress: "Amsterdam, NL",
			supplierVAT: "NL000000000B01", supplierRegistration: "12345678", supplierCountry: "NL",
			countryFromIP: func(string) string { return "" },
		},
	}
	monitor.allocateConfirmedDepositEvents(ctx, "arbitrum")

	if balance := balanceOf(t, db, tenantID); balance != -750 {
		t.Fatalf("balance = %d EUR cents, want -750 after the 1250 deposit", balance)
	}
	if status := subscriptionStatusOf(t, db, tenantID); status != "active" {
		t.Errorf("the tenant is %s with -750 EUR cents after its deposit, want active", status)
	}
}

// A suspended prepaid tenant gets back an x402 credit that was reversed when its settlement looked failed.
func TestX402ReconcilerCreditReactivatesSuspendedTenant_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	ctx := context.Background()
	tenantID := prepaidTenant(t, db, "suspended", -2500)
	reconciler := &X402Reconciler{db: db, logger: logging.NewLogger()}
	if err := reconciler.recoverReversedBalance(ctx, tenantID, 3000, uuid.NewString(), "0x"+strings.Repeat("b", 64), "base"); err != nil {
		t.Fatal(err)
	}
	if balance := balanceOf(t, db, tenantID); balance != 500 {
		t.Fatalf("balance = %d EUR cents, want 500 after the recovered credit", balance)
	}
	if status := subscriptionStatusOf(t, db, tenantID); status != "active" {
		t.Errorf("the tenant is %s with 500 EUR cents after the recovered credit, want active", status)
	}
}
