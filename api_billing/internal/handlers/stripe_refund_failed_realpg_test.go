//go:build schema_verify

package handlers

import (
	"database/sql"
	"encoding/json"
	"strings"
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

// refundFailedAnomalyDetail is the operator text of a refund's refund_failed anomaly.
func refundFailedAnomalyDetail(t *testing.T, db *sql.DB, refundID string) string {
	t.Helper()
	var detail string
	if err := db.QueryRow(`SELECT detail FROM purser.crypto_accounting_anomalies
WHERE kind = 'refund_failed' AND reference_type = 'payment_reversal' AND reference_id = $1`, refundID).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	return detail
}

// A failed refund of a full operator cash refund of an invoice leaves the invoice and its refund record refunded:
// the anomaly says the operator refund failed, the customer has no cash and both records still show refunded.
func TestStripeOperatorInvoiceRefundFailedNamesTheRefundedRecords_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	storeRate(t, db, "USD", time.Now().AddDate(0, 0, -1), "1.2500")
	c := newFailedCharge(t, db, "stripe")
	reference := c.customerStartsPayment(t)
	c.settle(t, "stripe", reference)
	chargeID := "ch_" + reference
	mapStripeCharge(t, db, chargeID, c.tenant, reference)
	if _, err := db.Exec(`INSERT INTO purser.operator_invoice_refunds(id,tenant_id,invoice_id,payment_id,provider,provider_payment_id,amount_minor,currency,reason,actor_id,source_snapshot,review_fingerprint,status,provider_refund_id)
SELECT gen_random_uuid(), $1::uuid, $2::uuid, payment.id, 'stripe', $3, 2500, 'USD', 'customer asked', 'operator', '{}'::jsonb, 'fingerprint', 'succeeded', 're_operator'
FROM purser.billing_payments payment WHERE payment.tx_id = $3`, c.tenant, c.invoice, reference); err != nil {
		t.Fatal(err)
	}

	stripeReversalEvent(t, c.service, chargeID, reference, "charge.refunded", "re_operator", "", 2500)
	if status := invoiceStatus(t, db, c.invoice); status != "refunded" {
		t.Fatalf("operator-refunded invoice is %s, want refunded", status)
	}
	stripeRefundFailed(t, c.service, chargeID, reference, "re_operator", 2500)
	if status := invoiceStatus(t, db, c.invoice); status != "refunded" {
		t.Fatalf("invoice after the operator refund failed is %s, want refunded", status)
	}
	detail := refundFailedAnomalyDetail(t, db, "re_operator")
	for _, want := range []string{"Operator invoice refund failed", "did not receive the cash", "still show refunded"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("anomaly %q lacks %q", detail, want)
		}
	}
	if strings.Contains(detail, "was returned") {
		t.Fatalf("anomaly %q claims the payment was returned", detail)
	}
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
		if detail := refundFailedAnomalyDetail(t, db, "re_fails"); !strings.Contains(detail, "after Purser booked it") {
			t.Fatalf("anomaly for a booked refund that failed = %q", detail)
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
	// Purser cannot tell here whether a refund total recorded under another key already counted this refund, so the
	// anomaly does not claim that nothing was booked.
	if detail := refundFailedAnomalyDetail(t, db, "re_early_failure"); !strings.Contains(detail, "had not booked it under its own refund ID") ||
		strings.Contains(detail, "before Purser booked it") {
		t.Fatalf("anomaly for a refund failed before it was booked = %q", detail)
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

// A refund that clawed back the cluster operator's share of the invoice and then failed returns that share: every
// clawback the refund booked is matched by an adjustment that cancels it, the accrual gets back the status the
// clawback took from it, and a repeated failure delivery returns nothing twice.
func TestStripeRefundFailedReturnsOperatorClawback_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	storeRate(t, db, "USD", time.Now().AddDate(0, 0, -1), "1.2500")
	c := newFailedCharge(t, db, "stripe")
	reference := c.customerStartsPayment(t)
	c.settle(t, "stripe", reference)
	chargeID := "ch_" + reference
	mapStripeCharge(t, db, chargeID, c.tenant, reference)
	if _, err := db.Exec(`INSERT INTO purser.operator_credit_ledger(source_type,stripe_invoice_id,entry_type,cluster_owner_tenant_id,cluster_id,invoice_id,period_start,period_end,currency,gross_cents,platform_fee_cents,payable_cents,status)
VALUES('stripe_subscription',$1,'accrual',$2,'operator-cluster',$3,NOW()-INTERVAL '1 month',NOW(),'EUR',1000,100,900,'eligible')`, "in_"+uuid.NewString(), uuid.NewString(), c.invoice); err != nil {
		t.Fatal(err)
	}
	ledger := func() (payable int64, status string, clawbacks, adjustments int) {
		t.Helper()
		if err := db.QueryRow(`SELECT COALESCE(SUM(payable_cents) FILTER (WHERE status IN ('accruing','eligible','paid_out','clawed_back')),0)::bigint,
       COALESCE(MAX(status) FILTER (WHERE entry_type='accrual'),''),
       COUNT(*) FILTER (WHERE entry_type='clawback'), COUNT(*) FILTER (WHERE entry_type='adjustment')
FROM purser.operator_credit_ledger WHERE invoice_id = $1`, c.invoice).Scan(&payable, &status, &clawbacks, &adjustments); err != nil {
			t.Fatal(err)
		}
		return payable, status, clawbacks, adjustments
	}

	stripeReversalEvent(t, c.service, chargeID, reference, "charge.refunded", "re_claws", "", 2500)
	clawedPayable, clawedStatus, clawbacks, _ := ledger()
	if clawedPayable >= 900 || clawbacks != 1 {
		t.Fatalf("after the refund: payable %d, accrual %s, %d clawbacks; want less than 900 and one clawback", clawedPayable, clawedStatus, clawbacks)
	}
	for range 2 {
		stripeRefundFailed(t, c.service, chargeID, reference, "re_claws", 2500)
		if payable, status, clawbacks, adjustments := ledger(); payable != 900 || status != "eligible" || clawbacks != 1 || adjustments != 1 {
			t.Fatalf("after the refund failed: payable %d, accrual %s, %d clawbacks, %d adjustments; want 900, eligible, 1, 1", payable, status, clawbacks, adjustments)
		}
	}
}
