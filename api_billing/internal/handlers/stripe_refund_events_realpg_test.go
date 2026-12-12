//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

// stripeRefundEvent delivers one refund.* event through the webhook handler. An empty paymentIntent leaves the refund
// to be resolved through its charge.
func stripeRefundEvent(t *testing.T, service *Service, kind, chargeID, paymentIntent, refundID, status, currency string, amountCents int64) {
	t.Helper()
	object := map[string]any{"id": refundID, "object": "refund", "charge": chargeID, "amount": amountCents, "currency": currency,
		"status": status, "reason": "requested_by_customer"}
	if paymentIntent != "" {
		object["payment_intent"] = paymentIntent
	}
	if status == "failed" {
		object["failure_reason"] = "expired_or_canceled_card"
	}
	deliverStripeEvent(t, service, kind, object)
}

// stripeChargeRefundedEvent delivers charge.refunded as current Stripe API versions send it: without a refunds list.
func stripeChargeRefundedEvent(t *testing.T, service *Service, chargeID, paymentIntent, currency string, refundedCents int64) {
	t.Helper()
	deliverStripeEvent(t, service, "charge.refunded", map[string]any{"id": chargeID, "object": "charge", "payment_intent": paymentIntent,
		"currency": currency, "amount_refunded": refundedCents, "refunded": true})
}

func deliverStripeEvent(t *testing.T, service *Service, kind string, object map[string]any) {
	t.Helper()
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
		t.Fatalf("%s %v: %d %s", kind, object["id"], code, message)
	}
}

// stripeRefundsAPI serves the Stripe Refunds API list of one charge from the refunds the test sets.
type stripeRefundsAPI struct {
	mu      sync.Mutex
	refunds []map[string]any
}

func installStripeRefundsAPI(t *testing.T, service *Service, chargeID string) (*stripeRefundsAPI, *providerFixture) {
	t.Helper()
	fixture, client := installStripeFixture(t)
	service.stripeClient = client
	api := &stripeRefundsAPI{}
	fixture.route(http.MethodGet, "/v1/refunds", func(request recordedProviderRequest) (int, any) {
		if request.query.Get("charge") != chargeID {
			return http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "refunds listed without the charge"}}
		}
		api.mu.Lock()
		defer api.mu.Unlock()
		return http.StatusOK, map[string]any{"object": "list", "has_more": false, "data": api.refunds}
	})
	return api, fixture
}

func (a *stripeRefundsAPI) set(refunds ...map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refunds = refunds
}

func listedRefund(id, chargeID, paymentIntent, status, currency string, amountCents int64) map[string]any {
	return map[string]any{"id": id, "object": "refund", "charge": chargeID, "payment_intent": paymentIntent, "status": status,
		"currency": currency, "amount": amountCents, "reason": "requested_by_customer"}
}

func reversalRows(t *testing.T, db *sql.DB, reversalID string) int {
	t.Helper()
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM purser.payment_reversals WHERE provider = 'stripe' AND provider_reversal_id = $1`, reversalID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// A charge.refunded event without a refunds list, as Stripe sends it since API version 2022-11-15, books the
// charge's succeeded refunds from the Refunds API once, however often it is delivered. A pending refund is not booked.
func TestStripeChargeRefundedBooksRefundsFromTheRefundsAPI_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	storeRate(t, db, "USD", time.Now().AddDate(0, 0, -1), "1.2500")
	c := newFailedCharge(t, db, "stripe")
	reference := c.customerStartsPayment(t)
	c.settle(t, "stripe", reference)
	chargeID := "ch_" + reference
	mapStripeCharge(t, db, chargeID, c.tenant, reference)
	refunds, fixture := installStripeRefundsAPI(t, c.service, chargeID)
	refunds.set(listedRefund("re_listed", chargeID, reference, "succeeded", "usd", 1000), listedRefund("re_listed_pending", chargeID, reference, "pending", "usd", 500))

	for range 2 {
		stripeChargeRefundedEvent(t, c.service, chargeID, reference, "usd", 1500)
		if payment, invoice := reversedCents(t, db, reference); payment != 1000 || invoice != 1000 || invoiceStatus(t, db, c.invoice) != "pending" {
			t.Fatalf("after charge.refunded: reversed %d/%d, invoice %s; want 1000/1000 and pending", payment, invoice, invoiceStatus(t, db, c.invoice))
		}
	}
	if row := readReversal(t, db, "re_listed"); row.status != "succeeded" || row.amount != 1000 {
		t.Fatalf("listed refund = %+v, want 1000 succeeded", row)
	}
	if rows := reversalRows(t, db, "re_listed_pending"); rows != 0 {
		t.Fatalf("the pending refund has %d reversal rows, want none", rows)
	}
	if listed := fixture.matching(http.MethodGet, "/v1/refunds"); len(listed) != 2 {
		t.Fatalf("Refunds API called %d times, want once per delivery", len(listed))
	}

	// The pending refund succeeds: the next delivery books it too, and nothing twice.
	refunds.set(listedRefund("re_listed", chargeID, reference, "succeeded", "usd", 1000), listedRefund("re_listed_pending", chargeID, reference, "succeeded", "usd", 500))
	stripeChargeRefundedEvent(t, c.service, chargeID, reference, "usd", 1500)
	stripeRefundEvent(t, c.service, "refund.updated", chargeID, reference, "re_listed_pending", "succeeded", "usd", 500)
	if payment, invoice := reversedCents(t, db, reference); payment != 1500 || invoice != 1500 {
		t.Fatalf("after the pending refund succeeded: reversed %d/%d, want 1500/1500", payment, invoice)
	}
}

// A refund that is pending when it is created is booked once its refund.updated reports it succeeded, once however
// often that and any charge.refunded is delivered. Its later failure returns the money once, and a succeeded delivery
// after the failure moves nothing.
func TestStripeRefundPendingThenSucceededBooksOnce_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	storeRate(t, db, "USD", time.Now().AddDate(0, 0, -1), "1.2500")
	c := newFailedCharge(t, db, "stripe")
	reference := c.customerStartsPayment(t)
	c.settle(t, "stripe", reference)
	chargeID := "ch_" + reference
	mapStripeCharge(t, db, chargeID, c.tenant, reference)
	refunds, _ := installStripeRefundsAPI(t, c.service, chargeID)
	refunds.set(listedRefund("re_pending", chargeID, reference, "pending", "usd", 2500))

	stripeRefundEvent(t, c.service, "refund.created", chargeID, "", "re_pending", "pending", "usd", 2500)
	stripeChargeRefundedEvent(t, c.service, chargeID, reference, "usd", 2500)
	if payment, _ := reversedCents(t, db, reference); payment != 0 || reversalRows(t, db, "re_pending") != 0 {
		t.Fatalf("a pending refund moved money: reversed %d, %d rows", payment, reversalRows(t, db, "re_pending"))
	}

	refunds.set(listedRefund("re_pending", chargeID, reference, "succeeded", "usd", 2500))
	for range 2 {
		stripeRefundEvent(t, c.service, "refund.updated", chargeID, "", "re_pending", "succeeded", "usd", 2500)
		if payment, invoice := reversedCents(t, db, reference); payment != 2500 || invoice != 2500 || invoiceStatus(t, db, c.invoice) != "pending" {
			t.Fatalf("after refund.updated succeeded: reversed %d/%d, invoice %s; want 2500/2500 and pending", payment, invoice, invoiceStatus(t, db, c.invoice))
		}
	}
	stripeChargeRefundedEvent(t, c.service, chargeID, reference, "usd", 2500)
	stripeReversalEvent(t, c.service, chargeID, reference, "charge.refunded", "re_pending", "", 2500)
	if payment, invoice := reversedCents(t, db, reference); payment != 2500 || invoice != 2500 {
		t.Fatalf("charge.refunded replays booked the refund again: reversed %d/%d", payment, invoice)
	}
	if row := readReversal(t, db, "re_pending"); row.status != "succeeded" || row.amount != 2500 {
		t.Fatalf("refund = %+v, want 2500 succeeded", row)
	}

	stripeRefundEvent(t, c.service, "refund.failed", chargeID, reference, "re_pending", "failed", "usd", 2500)
	stripeRefundEvent(t, c.service, "refund.updated", chargeID, reference, "re_pending", "succeeded", "usd", 2500)
	if payment, invoice := reversedCents(t, db, reference); payment != 0 || invoice != 0 || invoiceStatus(t, db, c.invoice) != "paid" {
		t.Fatalf("after the refund failed: reversed %d/%d, invoice %s; want 0/0 and paid", payment, invoice, invoiceStatus(t, db, c.invoice))
	}
	if row := readReversal(t, db, "re_pending"); row.status != "failed" || !row.flagged {
		t.Fatalf("failed refund = %+v, want failed and flagged", row)
	}
}

// Stripe does not order its events: a failure that arrives before the refund's succeeded refund.created,
// refund.updated or charge.refunded leaves no money moved.
func TestStripeRefundFailureBeforeItsSuccessMovesNoMoney_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	storeRate(t, db, "USD", time.Now().AddDate(0, 0, -1), "1.2500")
	c := newFailedCharge(t, db, "stripe")
	reference := c.customerStartsPayment(t)
	c.settle(t, "stripe", reference)
	chargeID := "ch_" + reference
	mapStripeCharge(t, db, chargeID, c.tenant, reference)
	refunds, _ := installStripeRefundsAPI(t, c.service, chargeID)
	refunds.set(listedRefund("re_out_of_order", chargeID, reference, "succeeded", "usd", 2500))

	stripeRefundEvent(t, c.service, "refund.failed", chargeID, "", "re_out_of_order", "failed", "usd", 2500)
	stripeRefundEvent(t, c.service, "refund.updated", chargeID, "", "re_out_of_order", "succeeded", "usd", 2500)
	stripeRefundEvent(t, c.service, "refund.created", chargeID, reference, "re_out_of_order", "succeeded", "usd", 2500)
	stripeChargeRefundedEvent(t, c.service, chargeID, reference, "usd", 2500)
	if payment, invoice := reversedCents(t, db, reference); payment != 0 || invoice != 0 || invoiceStatus(t, db, c.invoice) != "paid" {
		t.Fatalf("succeeded deliveries after the failure: reversed %d/%d, invoice %s; want 0/0 and paid", payment, invoice, invoiceStatus(t, db, c.invoice))
	}
	if row := readReversal(t, db, "re_out_of_order"); row.status != "failed" || !row.flagged {
		t.Fatalf("refund = %+v, want failed and flagged", row)
	}
	if open := refundFailedAnomalies(t, db, "re_out_of_order"); open != 1 {
		t.Fatalf("open refund_failed anomalies = %d, want 1", open)
	}
}

// Refunds of a prepaid top-up booked from refund events and from the Refunds API each debit the wallet once; a
// failed refund returns its debit.
func TestStripeTopupRefundEventsDebitTheWalletOnce_RealPG(t *testing.T) {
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
	refunds, _ := installStripeRefundsAPI(t, service, chargeID)

	for range 2 {
		stripeRefundEvent(t, service, "refund.created", chargeID, pi, "re_topup_event", "succeeded", "eur", 1000)
	}
	if got := admissionBalanceCents(t, db, tenantID); got != 1500 {
		t.Fatalf("balance after a 1000 refund = %d, want 1500", got)
	}
	refunds.set(listedRefund("re_topup_event", chargeID, pi, "succeeded", "eur", 1000), listedRefund("re_topup_listed", chargeID, pi, "succeeded", "eur", 500))
	for range 2 {
		stripeChargeRefundedEvent(t, service, chargeID, pi, "eur", 1500)
	}
	if got := admissionBalanceCents(t, db, tenantID); got != 1000 {
		t.Fatalf("balance after a further listed 500 refund = %d, want 1000", got)
	}
	stripeRefundEvent(t, service, "refund.failed", chargeID, pi, "re_topup_listed", "failed", "eur", 500)
	if got := admissionBalanceCents(t, db, tenantID); got != 1500 {
		t.Fatalf("balance after the 500 refund failed = %d, want 1500", got)
	}
}

// A refund of a top-up that carried VAT, booked from its refund.updated, debits the net credit once; its failure
// returns the credit and invoices the advance again.
func TestStripeTaxedTopupRefundEventBooksOnce_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	service, tenant, _, pi, charge := seedTaxedStripeTopup(t, db)

	stripeRefundEvent(t, service, "refund.created", charge, pi, "re_taxed_event", "pending", "usd", 12100)
	if got := admissionBalanceCents(t, db, tenant); got != 8000 {
		t.Fatalf("balance after a pending refund = %d, want 8000", got)
	}
	for range 2 {
		stripeRefundEvent(t, service, "refund.updated", charge, pi, "re_taxed_event", "succeeded", "usd", 12100)
	}
	if got := admissionBalanceCents(t, db, tenant); got != 0 {
		t.Fatalf("balance after the refund succeeded = %d, want 0", got)
	}
	for range 2 {
		stripeRefundEvent(t, service, "refund.failed", charge, pi, "re_taxed_event", "failed", "usd", 12100)
	}
	if got := admissionBalanceCents(t, db, tenant); got != 8000 {
		t.Fatalf("balance after the refund failed = %d, want 8000", got)
	}
	if invoice := readReturnedAdvanceInvoice(t, db, tenant, "re_taxed_event"); invoice.count != 1 || invoice.net != 8000 || invoice.vat != 1680 {
		t.Fatalf("advance issued again = %+v, want one invoice of 8000+1680", invoice)
	}
}
