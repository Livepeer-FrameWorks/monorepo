//go:build schema_verify

package grpc

import (
	"slices"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/google/uuid"
)

// Only settled money counts: a pending payment, granted credit and an operator
// verification leave a tenant unpaid.
func TestAdminListPaidTenants_RealPG(t *testing.T) {
	db := startPurserTransitionRealPG(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	balance := func(kind string) string {
		tenant := uuid.NewString()
		exec(`INSERT INTO purser.balance_transactions (tenant_id, amount_cents, balance_after_cents, transaction_type, description) VALUES ($1, 500, 500, $2, 'x')`, tenant, kind)
		return tenant
	}
	invoicePayment := func(status string) string {
		tenant, invoice := uuid.NewString(), uuid.NewString()
		exec(`INSERT INTO purser.billing_invoices (id, tenant_id, amount, currency, status, due_date, base_amount, metered_amount) VALUES ($1, $2, 5, 'EUR', 'pending', NOW(), 5, 0)`, invoice, tenant)
		exec(`INSERT INTO purser.billing_payments (tenant_id, invoice_id, method, amount, currency, tx_id, status,
				original_amount_cents, original_currency, eur_amount_cents, fx_units_per_eur, fx_source, fx_reference_date)
			VALUES ($1, $2, 'card', 5, 'EUR', $3, $4, 500, 'EUR', 500, 1, 'identity', CURRENT_DATE)`, tenant, invoice, "pi_"+tenant, status)
		return tenant
	}
	toppedUp, confirmed := balance("topup"), invoicePayment("confirmed")
	unlisted := balance("topup")
	asked := []string{toppedUp, confirmed, balance("credit"), invoicePayment("pending"), uuid.NewString()}

	server := &PurserServer{db: db, logger: logging.NewLogger()}
	resp, err := server.AdminListPaidTenants(paidTenantsOperator(), &purserpb.AdminListPaidTenantsRequest{TenantIds: asked})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{toppedUp, confirmed}
	slices.Sort(want)
	if !slices.Equal(resp.GetPaidTenantIds(), want) || slices.Contains(resp.GetPaidTenantIds(), unlisted) {
		t.Fatalf("paid = %v, want %v", resp.GetPaidTenantIds(), want)
	}
}
