//go:build schema_verify

package handlers

import (
	"net/http"
	"strconv"
	"testing"

	"frameworks/api_billing/internal/appconfig/appconfigtest"

	"github.com/google/uuid"
)

// Moving a paid USD plan to PAYG forfeits its unused base fee. The base-fee
// invoice stays refundable in full, in the currency the card paid, but only
// from a preview made after the move. The refund adds no wallet credit.
func TestOperatorRefundAfterMoveToPrepaid_RealPG(t *testing.T) {
	appconfigtest.Set(t, "WAIVE_USAGE_CHARGES", "false")
	f := newTierChangeFixture(t, "79.00", firstBaseFeePaid)
	ctx := t.Context()
	first := f.firstBaseFee(t)
	var pi string
	if err := f.db.QueryRowContext(ctx, `SELECT tx_id FROM purser.billing_payments WHERE tenant_id=$1 AND invoice_id=$2`, f.tenantID, first.id).Scan(&pi); err != nil {
		t.Fatal(err)
	}
	request := uuid.NewString()
	f.stripe.route(http.MethodGet, "/v1/payment_intents/"+pi, func(recordedProviderRequest) (int, any) {
		return http.StatusOK, map[string]any{
			"id": pi, "status": "succeeded", "amount": first.presentmentCents, "amount_received": first.presentmentCents, "currency": "usd",
			"customer": "cus_change", "metadata": map[string]string{"tenant_id": f.tenantID, "invoice_id": first.id},
			"latest_charge": map[string]any{"id": "ch_change", "amount": first.presentmentCents, "amount_refunded": 0},
		}
	})
	f.stripe.route(http.MethodGet, "/v1/refunds", func(recordedProviderRequest) (int, any) {
		return http.StatusOK, map[string]any{"object": "list", "data": []any{}}
	})
	refund := map[string]any{
		"id": "re_change", "status": "pending", "amount": first.presentmentCents, "currency": "usd",
		"payment_intent": pi, "metadata": map[string]string{"frameworks_operator_refund": request},
	}
	f.stripe.route(http.MethodPost, "/v1/refunds", func(r recordedProviderRequest) (int, any) {
		if r.form.Get("amount") != strconv.FormatInt(first.presentmentCents, 10) {
			t.Errorf("refund amount = %s, want %d", r.form.Get("amount"), first.presentmentCents)
		}
		return http.StatusOK, refund
	})
	f.stripe.route(http.MethodGet, "/v1/refunds/re_change", func(recordedProviderRequest) (int, any) { return http.StatusOK, refund })
	review := func(confirmed bool, fingerprint string) (InvoiceRefundOutcome, error) {
		return f.service.ReviewInvoiceRefund(ctx, f.tenantID, first.id, request, "return the paid month", "operator", confirmed, fingerprint)
	}

	before, err := review(false, "")
	if err != nil || before.Currency != "USD" || before.AmountMinor != first.presentmentCents {
		t.Fatalf("refund preview before the move = %+v, %v; want USD %d", before, err, first.presentmentCents)
	}
	paygID := uuid.NewString()
	if _, err = f.db.ExecContext(ctx, `
		INSERT INTO purser.billing_tiers (id, tier_name, display_name, base_price, currency, tier_level, is_default_prepaid, metering_enabled)
		VALUES ($1, 'payg', 'Pay As You Go', 0, 'EUR', 0, true, true)`, paygID); err != nil {
		t.Fatal(err)
	}
	closing, err := PreparePostpaidPhaseClose(ctx, f.db, f.jobs.logger, f.service, f.tenantID)
	if err != nil {
		t.Fatalf("PreparePostpaidPhaseClose: %v", err)
	}
	if closed, commitErr := commitSwitchToPrepaid(ctx, f.db, closing, f.tenantID, paygID); commitErr != nil || !closed {
		t.Fatalf("switch = closed %v err %v", closed, commitErr)
	}

	if out, staleErr := review(true, before.Fingerprint); staleErr == nil {
		t.Fatalf("a refund preview made before the move queued a refund: %+v", out)
	}
	after, err := review(false, "")
	if err != nil || after.Currency != "USD" || after.AmountMinor != first.presentmentCents {
		t.Fatalf("refund preview after the move = %+v, %v; want USD %d", after, err, first.presentmentCents)
	}
	if calls := len(f.stripe.matching(http.MethodPost, "/v1/refunds")); calls != 0 {
		t.Fatalf("previews sent %d refunds", calls)
	}
	if _, err = review(true, after.Fingerprint); err != nil {
		t.Fatalf("confirm the refund: %v", err)
	}
	if job := runProviderQueueJob(t, f.db, f.service, "operator_refund", request); job != (providerQueueJob{status: "pending"}) {
		t.Fatalf("job while the refund is pending at Stripe = %+v; want it pending, with no failed attempt", job)
	}
	refund["status"] = "succeeded"
	// A finished refund that stays queued is retried forever and raises the
	// stuck-payment alert.
	if job := runProviderQueueJob(t, f.db, f.service, "operator_refund", request); job != (providerQueueJob{status: "processed"}) {
		t.Fatalf("job after the refund succeeded = %+v; want it processed, with no failed attempt", job)
	}
	reads := len(f.stripe.matching(http.MethodGet, "/v1/refunds/re_change"))
	if err = f.service.processOperatorInvoiceRefund(ctx, f.tenantID, request); err != nil {
		t.Fatalf("replay the refund: %v", err)
	}
	if again := len(f.stripe.matching(http.MethodGet, "/v1/refunds/re_change")); again != reads {
		t.Fatalf("a finished refund read Stripe again: %d calls, then %d", reads, again)
	}

	if calls := len(f.stripe.matching(http.MethodPost, "/v1/refunds")); calls != 1 {
		t.Fatalf("refund calls = %d, want 1", calls)
	}
	if state := f.firstBaseFee(t).status; state != "refunded" {
		t.Fatalf("base-fee invoice status = %s, want refunded", state)
	}
	if balance := admissionBalanceCents(t, f.db, f.tenantID); balance != 0 {
		t.Fatalf("wallet balance after the card refund = %d, want 0", balance)
	}
	var model string
	if err = f.db.QueryRowContext(ctx, `SELECT billing_model FROM purser.tenant_subscriptions WHERE tenant_id=$1`, f.tenantID).Scan(&model); err != nil || model != "prepaid" {
		t.Fatalf("billing model after the refund = %q, %v; want prepaid", model, err)
	}
}
