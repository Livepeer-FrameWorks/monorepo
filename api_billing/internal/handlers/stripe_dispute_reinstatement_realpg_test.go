//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

// stripeReversalEvent delivers one Stripe refund or dispute event for a charge through the webhook handler.
func stripeReversalEvent(t *testing.T, service *Service, chargeID, paymentIntent, kind, reversalID, status string, amountCents int64) {
	t.Helper()
	object := map[string]any{"id": reversalID, "charge": chargeID, "amount": amountCents, "currency": "usd", "reason": "general", "status": status}
	if status == "needs_response" {
		object["balance_transactions"] = []map[string]any{{"amount": -amountCents}}
	}
	if kind == "charge.refunded" {
		object = map[string]any{"id": chargeID, "payment_intent": paymentIntent, "currency": "usd",
			"refunds": map[string]any{"data": []map[string]any{{"id": reversalID, "amount": amountCents, "currency": "usd", "status": "succeeded"}}}}
	}
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	payload := StripeWebhookPayload{ID: "evt_" + uuid.NewString(), Type: kind}
	payload.Data.Object = raw
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if ok, message, code := service.processStripeWebhookPayload(t.Context(), payload, "", body); !ok {
		t.Fatalf("%s %s: %d %s", kind, reversalID, code, message)
	}
}

// mapStripeCharge records the charge-to-PaymentIntent mapping dispute events are resolved through.
func mapStripeCharge(t *testing.T, db *sql.DB, chargeID, tenantID, paymentIntent string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO purser.provider_payment_objects (provider, object_type, provider_object_id, tenant_id, metadata)
VALUES ('stripe', 'charge', $1, $2, jsonb_build_object('payment_intent_id', $3::text))`, chargeID, tenantID, paymentIntent); err != nil {
		t.Fatal(err)
	}
}

type reversalRow struct {
	status  string
	amount  int64
	flagged bool
}

func readReversal(t *testing.T, db *sql.DB, reversalID string) reversalRow {
	t.Helper()
	var row reversalRow
	if err := db.QueryRow(`SELECT status, amount_cents, operator_review_required FROM purser.payment_reversals
WHERE provider = 'stripe' AND provider_reversal_id = $1`, reversalID).Scan(&row.status, &row.amount, &row.flagged); err != nil {
		t.Fatalf("read reversal %s: %v", reversalID, err)
	}
	return row
}

func reversedCents(t *testing.T, db *sql.DB, paymentIntent string) (payment, invoice int64) {
	t.Helper()
	if err := db.QueryRow(`SELECT payment.reversed_amount_cents, invoice.reversed_paid_cents
FROM purser.billing_payments payment JOIN purser.billing_invoices invoice ON invoice.id = payment.invoice_id
WHERE payment.tx_id = $1`, paymentIntent).Scan(&payment, &invoice); err != nil {
		t.Fatal(err)
	}
	return payment, invoice
}

// A won dispute gives the money back: the reversal is undone once, the invoice is paid again, and the dispute stays
// flagged for operators. A refund and a second dispute after that reverse the payment once in total; the part of the
// second dispute that exceeds the payment is recorded as zero and flagged.
func TestSecondDisputeAfterReinstatementReversesOnce_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	storeRate(t, db, "USD", time.Now().AddDate(0, 0, -1), "1.2500")
	c := newFailedCharge(t, db, "stripe")
	reference := c.customerStartsPayment(t)
	c.settle(t, "stripe", reference)
	chargeID := "ch_" + reference
	mapStripeCharge(t, db, chargeID, c.tenant, reference)

	stripeReversalEvent(t, c.service, chargeID, reference, "charge.dispute.funds_withdrawn", "dp_first", "needs_response", 2500)
	if payment, _ := reversedCents(t, db, reference); payment != 2500 || invoiceStatus(t, db, c.invoice) != "pending" {
		t.Fatalf("after the withdrawal: reversed %d, invoice %s; want 2500 and pending", payment, invoiceStatus(t, db, c.invoice))
	}
	for range 2 {
		stripeReversalEvent(t, c.service, chargeID, reference, "charge.dispute.funds_reinstated", "dp_first", "won", 2500)
		payment, invoice := reversedCents(t, db, reference)
		if payment != 0 || invoice != 0 || invoiceStatus(t, db, c.invoice) != "paid" {
			t.Fatalf("after the win: reversed %d/%d, invoice %s; want 0/0 and paid", payment, invoice, invoiceStatus(t, db, c.invoice))
		}
		if row := readReversal(t, db, "dp_first"); row.status != "reinstated" || !row.flagged {
			t.Fatalf("won dispute = %+v, want reinstated and flagged", row)
		}
	}

	stripeReversalEvent(t, c.service, chargeID, reference, "charge.refunded", "re_after_win", "", 2500)
	if row := readReversal(t, db, "re_after_win"); row.status != "succeeded" || row.amount != 2500 || !row.flagged {
		t.Fatalf("refund after the win = %+v, want 2500 succeeded and flagged", row)
	}
	stripeReversalEvent(t, c.service, chargeID, reference, "charge.dispute.funds_withdrawn", "dp_second", "needs_response", 2500)
	if payment, invoice := reversedCents(t, db, reference); payment != 2500 || invoice != 2500 {
		t.Fatalf("after a refund and a second dispute: reversed %d/%d, want 2500 once", payment, invoice)
	}
	if row := readReversal(t, db, "dp_second"); row.amount != 0 || !row.flagged {
		t.Fatalf("second dispute = %+v, want 0 recorded and flagged", row)
	}
	if invoiceStatus(t, db, c.invoice) != "pending" {
		t.Fatalf("invoice = %s, want pending", invoiceStatus(t, db, c.invoice))
	}
}

// A dispute over the whole charge after a partial refund records the part the refund left and flags the rest,
// instead of failing on every delivery.
func TestDisputeAfterPartialRefundRecordsRemainder_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	storeRate(t, db, "USD", time.Now().AddDate(0, 0, -1), "1.2500")
	c := newFailedCharge(t, db, "stripe")
	reference := c.customerStartsPayment(t)
	c.settle(t, "stripe", reference)
	chargeID := "ch_" + reference
	mapStripeCharge(t, db, chargeID, c.tenant, reference)

	stripeReversalEvent(t, c.service, chargeID, reference, "charge.refunded", "re_partial", "", 1000)
	stripeReversalEvent(t, c.service, chargeID, reference, "charge.dispute.funds_withdrawn", "dp_whole", "needs_response", 2500)
	if payment, invoice := reversedCents(t, db, reference); payment != 2500 || invoice != 2500 {
		t.Fatalf("reversed %d/%d, want the whole 2500 once", payment, invoice)
	}
	if row := readReversal(t, db, "dp_whole"); row.status != "succeeded" || row.amount != 1500 || !row.flagged {
		t.Fatalf("dispute = %+v, want 1500 succeeded and flagged", row)
	}
	if row := readReversal(t, db, "re_partial"); row.amount != 1000 || row.flagged {
		t.Fatalf("refund = %+v, want 1000 and not flagged", row)
	}
	listed, err := c.service.ListPaymentReversalsNeedingReview(t.Context(), c.tenant, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ProviderReversalID != "dp_whole" || listed[0].AmountCents != 1500 {
		t.Fatalf("reversals needing review = %+v, want only dp_whole", listed)
	}
}

// A won dispute of a credited top-up returns the debited EUR to the wallet once.
func TestStripeTopupDisputeReinstatedRestoresWallet_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	ctx := context.Background()
	service := &Service{db: db, logger: logging.NewLogger()}
	tenantID := seedPrepaidLedgerTenant(t, db)
	topupID := uuid.NewString()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO purser.pending_topups (id, tenant_id, provider, amount_cents, currency, status, expires_at,
		    original_amount_cents, original_currency, eur_amount_cents, fx_units_per_eur, fx_source, fx_reference_date)
		VALUES ($1, $2, 'stripe', 2500, 'EUR', 'pending', NOW() + INTERVAL '1 hour', 2500, 'EUR', 2500, 1, 'identity', CURRENT_DATE)
	`, topupID, tenantID); err != nil {
		t.Fatal(err)
	}
	pi := "pi_topup_" + topupID
	if err := service.handlePrepaidCheckoutCompleted(ctx, "cs_"+topupID, pi, tenantID, topupID, 2500, "eur", ProviderStripe, true); err != nil {
		t.Fatal(err)
	}
	chargeID := "ch_topup_" + topupID
	mapStripeCharge(t, db, chargeID, tenantID, pi)

	withdraw := func(id string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"id": id, "charge": chargeID, "amount": 2500, "currency": "eur", "status": "needs_response"})
		payload := StripeWebhookPayload{Type: "charge.dispute.funds_withdrawn"}
		payload.Data.Object = raw
		if err := service.handleStripeChargeDispute(payload); err != nil {
			t.Fatal(err)
		}
	}
	reinstate := func(id string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"id": id, "charge": chargeID, "amount": 2500, "currency": "eur", "status": "won"})
		payload := StripeWebhookPayload{Type: "charge.dispute.funds_reinstated"}
		payload.Data.Object = raw
		if err := service.handleStripeChargeDispute(payload); err != nil {
			t.Fatal(err)
		}
	}
	withdraw("dp_topup")
	if got := admissionBalanceCents(t, db, tenantID); got != 0 {
		t.Fatalf("balance after the withdrawal = %d, want 0", got)
	}
	reinstate("dp_topup")
	reinstate("dp_topup")
	if got := admissionBalanceCents(t, db, tenantID); got != 2500 {
		t.Fatalf("balance after the win = %d, want 2500", got)
	}
	var refunded int64
	if err := db.QueryRow(`SELECT refunded_amount_cents FROM purser.pending_topups WHERE id = $1`, topupID).Scan(&refunded); err != nil {
		t.Fatal(err)
	}
	if row := readReversal(t, db, "dp_topup"); row.status != "reinstated" || !row.flagged || refunded != 0 {
		t.Fatalf("won top-up dispute = %+v with %d refunded, want reinstated, flagged and 0", row, refunded)
	}

	withdraw("dp_topup_again")
	if got := admissionBalanceCents(t, db, tenantID); got != 0 {
		t.Fatalf("balance after a second dispute = %d, want 0", got)
	}
	if row := readReversal(t, db, "dp_topup_again"); row.amount != 2500 || !row.flagged {
		t.Fatalf("second top-up dispute = %+v, want 2500 and flagged", row)
	}
}
