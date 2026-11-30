//go:build schema_verify

package grpc

import (
	"strings"
	"testing"

	"frameworks/api_billing/internal/handlers"
	billingstripe "frameworks/api_billing/internal/stripe"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A wallet credit granted after a purchase may already reimburse it, so the
// full card refund of that purchase needs manual reconciliation. The credit is
// recorded through the RPC the operator CLI and the platform page call.
func TestOperatorCreditBlocksCardRefundOfEarlierInvoice_RealPG(t *testing.T) {
	db := startPurserTransitionRealPG(t)
	logger := logging.NewLogger()
	// A refund preview needs a configured provider but sends it nothing.
	stripe := billingstripe.NewClient(billingstripe.Config{SecretKey: "sk_test_fixture", Logger: logger})
	server := &PurserServer{db: db, logger: logger, billing: handlers.NewService(db, logger, nil, nil, nil, stripe, nil)}
	operator := operatorAssignCtx(uuid.NewString())
	tenant, tier, invoice, payment := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	exec(`INSERT INTO purser.billing_tiers (id, tier_name, display_name, tier_level, base_price, currency)
		VALUES ($1, 'supporter', 'Supporter', 2, 79, 'EUR')`, tier)
	exec(`INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, status, billing_model, billing_period_start, billing_period_end)
		VALUES ($1, $2, 'active', 'postpaid', NOW() - INTERVAL '1 day', NOW() + INTERVAL '1 month')`, tenant, tier)
	exec(`INSERT INTO purser.billing_invoices (
			id, tenant_id, status, currency, amount, base_amount, due_date, paid_at,
			presentment_amount_cents, presentment_currency, presentment_units_per_eur, presentment_reference_date, finalized_at,
			net_eur_cents, vat_eur_cents, gross_eur_cents, document_net_minor, document_vat_minor, document_gross_minor,
			tax_status, tax_policy_version, tax_summary, customer_snapshot, supplier_snapshot, tax_point_at, tax_decision
		) VALUES ($1, $2, 'paid', 'EUR', 121, 100, NOW(), NOW(), 12100, 'EUR', 1, CURRENT_DATE, NOW(),
			10000, 2100, 12100, 10000, 2100, 12100, 'ready', 'test-v1', '[]', '{"name":"Buyer"}', '{"name":"Seller"}', NOW(), '{}')`, invoice, tenant)
	exec(`INSERT INTO purser.billing_payments (
			id, invoice_id, method, amount, currency, tx_id, status, confirmed_at,
			original_amount_cents, original_currency, eur_amount_cents, fx_units_per_eur, fx_source, fx_reference_date
		) VALUES ($1, $2, 'card', 121, 'EUR', $3, 'confirmed', NOW(), 12100, 'EUR', 12100, 1, 'identity', CURRENT_DATE)`, payment, invoice, "pi_"+payment)

	preview := func() (*purserpb.AdminRefundInvoiceResponse, error) {
		return server.AdminRefundInvoice(operator, &purserpb.AdminRefundInvoiceRequest{
			TenantId: tenant, InvoiceId: invoice, RequestId: uuid.NewString(), Reason: "return the purchase",
		})
	}
	adjust := func(amountCents int64, description string) {
		t.Helper()
		reference, kind := uuid.NewString(), "operator_adjustment"
		if _, err := server.AdjustBalance(operator, &purserpb.AdjustBalanceRequest{
			TenantId: tenant, AmountCents: amountCents, Description: description, ReferenceId: &reference, ReferenceType: &kind,
		}); err != nil {
			t.Fatalf("AdjustBalance(%d): %v", amountCents, err)
		}
	}

	if quote, err := preview(); err != nil || quote.GetStatus() != "preview" || quote.GetAmountMinor() != 12100 {
		t.Fatalf("refund preview before any credit = %+v, %v; want a 12100 preview", quote, err)
	}
	adjust(-100, "operator debit: correction")
	if quote, err := preview(); err != nil || quote.GetStatus() != "preview" {
		t.Fatalf("refund preview after a debit = %+v, %v; a debit reimburses nothing", quote, err)
	}
	adjust(7900, "operator credit: reimburse the purchase")
	quote, err := preview()
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "subsequent operator credit") {
		t.Fatalf("refund preview after a wallet credit = %+v, %v; want a refusal, because the customer could get the credit and the full card refund", quote, err)
	}
}
