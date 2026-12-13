//go:build schema_verify

package datamigrations

import (
	"context"
	"fmt"
	"testing"
	"time"

	"frameworks/api_billing/internal/fx"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/datamigratetest"
)

// Every migration the Purser binary registers previews inside the read-only
// transaction of `data-migrations run <id> --dry-run`, reports the seeded work,
// and leaves every Purser row as it was. The fixture is the pre-contract schema
// an upgraded cluster runs these migrations against.
func TestEveryPurserDataMigrationDryRunIsReadOnly_RealPG(t *testing.T) {
	db := startPreContractPurserRealPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	f := ledgerFixture{t: t, db: db}
	const (
		conversionTenant = "12000000-0000-4000-8000-0000000000a1"
		paymentTenant    = "12000000-0000-4000-8000-0000000000a2"
		settlementTenant = "12000000-0000-4000-8000-0000000000a3"
		invoiceID        = "22000000-0000-4000-8000-0000000000a2"
	)
	// purser_eur_ledger_conversion_v0_3_11: a USD balance explained by a USD top-up.
	f.tenant(conversionTenant)
	f.creditedTopup(conversionTenant, "USD", 2500, time.Date(2026, 3, 31, 14, 0, 0, 0, time.UTC))
	f.exec(`INSERT INTO purser.prepaid_balances (tenant_id, balance_cents, currency) VALUES ($1, 2500, 'USD')`, conversionTenant)
	// purser_payment_tenant_backfill_v0_3_14: a payment written before it carried its tenant.
	f.exec(`INSERT INTO purser.billing_invoices (id, tenant_id, status, currency, amount, due_date) VALUES ($1, $2, 'pending', 'EUR', 10, NOW())`, invoiceID, paymentTenant)
	f.exec(`INSERT INTO purser.billing_payments (invoice_id, method, amount, currency, status) VALUES ($1, 'card', 10, 'EUR', 'failed')`, invoiceID)
	f.exec(`ALTER TABLE purser.billing_payments DROP CONSTRAINT billing_payment_tenant_required;
ALTER TABLE purser.billing_payments DISABLE TRIGGER billing_payment_tenant_guard;
UPDATE purser.billing_payments SET tenant_id = NULL;
ALTER TABLE purser.billing_payments ENABLE TRIGGER billing_payment_tenant_guard`)
	// purser_settlement_identity_backfill_v0_3_15: a settled EUR settlement without its EUR valuation.
	f.exec(`ALTER TABLE purser.provider_settlements DROP CONSTRAINT chk_provider_settlements_state;
DROP TRIGGER trg_provider_settlement_identity_valuation ON purser.provider_settlements`)
	f.exec(`INSERT INTO purser.provider_settlements (tenant_id, provider, provider_payment_id, provider_balance_transaction_id,
    charge_amount_cents, charge_currency, settled_amount_cents, fee_cents, net_cents, settlement_currency, status, settled_at)
VALUES ($1, 'stripe', 'dry-run-payment', 'dry-run-transaction', 100, 'EUR', 100, 5, 95, 'EUR', 'settled', NOW())`, settlementTenant)

	t.Cleanup(datamigrate.ReplaceRegistryForTest())
	// A dry run reads only the rates already saved; a fetch is a write it must not make.
	Register(Settings{Fetch: func(context.Context, fx.Feed) ([]byte, error) {
		return nil, fmt.Errorf("a dry run fetched ECB rates")
	}})

	datamigratetest.AssertEveryDryRunReadOnly(ctx, t, db, "purser", []string{"purser"}, map[string]datamigratetest.Expectation{
		EURLedgerConversionID:                datamigratetest.ExpectChanged,
		PaymentTenantBackfillID:              datamigratetest.ExpectChanged,
		ProviderSettlementIdentityBackfillID: datamigratetest.ExpectChanged,
		TenantVerificationClassificationID:   datamigratetest.ExpectChanged,
	})
}
