//go:build schema_verify

package handlers

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
)

// stripeRefundFailed delivers a refund.failed event through the webhook handler.
func stripeRefundFailed(t *testing.T, service *Service, chargeID, paymentIntent, refundID string, amountCents int64) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"id": refundID, "object": "refund", "charge": chargeID, "payment_intent": paymentIntent,
		"amount": amountCents, "currency": "usd", "status": "failed", "failure_reason": "expired_or_canceled_card"})
	if err != nil {
		t.Fatal(err)
	}
	payload := StripeWebhookPayload{ID: "evt_" + uuid.NewString(), Type: "refund.failed"}
	payload.Data.Object = raw
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if ok, message, code := service.processStripeWebhookPayload(t.Context(), payload, "", body); !ok {
		t.Fatalf("refund.failed %s: %d %s", refundID, code, message)
	}
}

// refundFailedAnomalies counts the open refund_failed operator anomalies of a refund.
func refundFailedAnomalies(t *testing.T, db *sql.DB, refundID string) int {
	t.Helper()
	var open int
	if err := db.QueryRow(`SELECT COUNT(*) FROM purser.crypto_accounting_anomalies
WHERE kind = 'refund_failed' AND reference_type = 'payment_reversal' AND reference_id = $1 AND status = 'open'`, refundID).Scan(&open); err != nil {
		t.Fatal(err)
	}
	return open
}

// A refund that fails after Purser booked it never paid the customer: the invoice payment counts again and the
// invoice is paid again, once however often the failure is delivered. The reversal ends failed and flagged, an
// operator anomaly opens, and a late succeeded delivery of the same refund moves no money.
func TestStripeRefundFailedRestoresInvoicePayment_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	storeRate(t, db, "USD", time.Now().AddDate(0, 0, -1), "1.2500")
	c := newFailedCharge(t, db, "stripe")
	reference := c.customerStartsPayment(t)
	c.settle(t, "stripe", reference)
	chargeID := "ch_" + reference
	mapStripeCharge(t, db, chargeID, c.tenant, reference)

	stripeReversalEvent(t, c.service, chargeID, reference, "charge.refunded", "re_fails", "", 2500)
	if payment, _ := reversedCents(t, db, reference); payment != 2500 || invoiceStatus(t, db, c.invoice) != "pending" {
		t.Fatalf("after the refund: reversed %d, invoice %s; want 2500 and pending", payment, invoiceStatus(t, db, c.invoice))
	}
	for range 2 {
		stripeRefundFailed(t, c.service, chargeID, reference, "re_fails", 2500)
		payment, invoice := reversedCents(t, db, reference)
		if payment != 0 || invoice != 0 || invoiceStatus(t, db, c.invoice) != "paid" {
			t.Fatalf("after the refund failed: reversed %d/%d, invoice %s; want 0/0 and paid", payment, invoice, invoiceStatus(t, db, c.invoice))
		}
		if row := readReversal(t, db, "re_fails"); row.status != "failed" || !row.flagged {
			t.Fatalf("failed refund = %+v, want failed and flagged", row)
		}
		if open := refundFailedAnomalies(t, db, "re_fails"); open != 1 {
			t.Fatalf("open refund_failed anomalies = %d, want 1", open)
		}
	}

	stripeReversalEvent(t, c.service, chargeID, reference, "charge.refunded", "re_fails", "", 2500)
	if payment, invoice := reversedCents(t, db, reference); payment != 0 || invoice != 0 || invoiceStatus(t, db, c.invoice) != "paid" {
		t.Fatalf("a late succeeded delivery moved money: reversed %d/%d, invoice %s", payment, invoice, invoiceStatus(t, db, c.invoice))
	}
}

// A refund that fails before Purser saw it succeed records a failed row and an anomaly, so its late succeeded
// delivery reverses nothing.
func TestStripeRefundFailedBeforeItWasBookedMovesNoMoney_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	storeRate(t, db, "USD", time.Now().AddDate(0, 0, -1), "1.2500")
	c := newFailedCharge(t, db, "stripe")
	reference := c.customerStartsPayment(t)
	c.settle(t, "stripe", reference)
	chargeID := "ch_" + reference
	mapStripeCharge(t, db, chargeID, c.tenant, reference)

	stripeRefundFailed(t, c.service, chargeID, reference, "re_early_failure", 2500)
	if row := readReversal(t, db, "re_early_failure"); row.status != "failed" || !row.flagged {
		t.Fatalf("early failed refund = %+v, want failed and flagged", row)
	}
	if open := refundFailedAnomalies(t, db, "re_early_failure"); open != 1 {
		t.Fatalf("open refund_failed anomalies = %d, want 1", open)
	}
	stripeReversalEvent(t, c.service, chargeID, reference, "charge.refunded", "re_early_failure", "", 2500)
	if payment, invoice := reversedCents(t, db, reference); payment != 0 || invoice != 0 || invoiceStatus(t, db, c.invoice) != "paid" {
		t.Fatalf("late succeeded delivery after the failure: reversed %d/%d, invoice %s; want 0/0 and paid", payment, invoice, invoiceStatus(t, db, c.invoice))
	}
}

// A failed refund of a top-up that carried VAT returns the net credit to the wallet and invoices the advance again,
// as a won dispute does.
func TestStripeTaxedTopupRefundFailedReturnsCreditAndAdvance_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	service, tenant, _, pi, charge := seedTaxedStripeTopup(t, db)

	stripeReversalEvent(t, service, charge, pi, "charge.refunded", "re_taxed_fails", "", 12100)
	if got := admissionBalanceCents(t, db, tenant); got != 0 {
		t.Fatalf("balance after the refund = %d, want 0", got)
	}
	for range 2 {
		stripeRefundFailed(t, service, charge, pi, "re_taxed_fails", 12100)
	}
	if got := admissionBalanceCents(t, db, tenant); got != 8000 {
		t.Fatalf("balance after the refund failed = %d, want 8000", got)
	}
	if row := readReversal(t, db, "re_taxed_fails"); row.status != "failed" || !row.flagged {
		t.Fatalf("failed taxed refund = %+v, want failed and flagged", row)
	}
	invoice := readReturnedAdvanceInvoice(t, db, tenant, "re_taxed_fails")
	if invoice.count != 1 || invoice.net != 8000 || invoice.vat != 1680 || invoice.lotCount != 1 {
		t.Fatalf("advance issued again = %+v, want one invoice of 8000+1680 with one funding lot", invoice)
	}
	if net, vat := fundingInventory(t, db, tenant); net != 8000 || vat != 1680 {
		t.Fatalf("funding inventory = %d/%d, want 8000/1680", net, vat)
	}
	var credit string
	if err := db.QueryRow(`SELECT reason FROM purser.balance_transactions
WHERE tenant_id = $1 AND reference_type = 'payment_reversal_reinstated'`, tenant).Scan(&credit); err != nil || credit != "refund_failed" {
		t.Fatalf("balance credit reason = %q (%v), want refund_failed", credit, err)
	}
}
