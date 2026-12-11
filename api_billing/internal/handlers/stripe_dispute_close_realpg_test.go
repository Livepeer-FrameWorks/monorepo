//go:build schema_verify

package handlers

import (
	"testing"
	"time"
)

// Stripe closes a dispute as won, lost or warning_closed, and delivers its events in any order. A closed event reverses
// the payment only when the dispute is lost and its balance transactions show that the money left the account.
func TestStripeDisputeCloseReversesOnlyWithdrawnFunds_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	storeRate(t, db, "USD", time.Now().AddDate(0, 0, -1), "1.2500")
	for name, tc := range map[string]struct {
		events          []string
		invoice, ledger string
		reversed        int64
	}{
		"won without a withdrawal event":           {[]string{"charge.dispute.closed:won"}, "paid", "", 0},
		"inquiry that closed":                      {[]string{"charge.dispute.created:warning_needs_response", "charge.dispute.closed:warning_closed"}, "paid", "pending", 0},
		"prevented dispute":                        {[]string{"charge.dispute.closed:prevented"}, "paid", "", 0},
		"lost without a withdrawal":                {[]string{"charge.dispute.closed:lost_no_withdrawal"}, "paid", "", 0},
		"lost and refunded by Stripe in full":      {[]string{"charge.dispute.closed:lost_reinstated"}, "paid", "", 0},
		"lost before its withdrawal arrives":       {[]string{"charge.dispute.closed:lost", "charge.dispute.funds_withdrawn:needs_response"}, "pending", "succeeded", 2500},
		"lost after its withdrawal":                {[]string{"charge.dispute.created:needs_response", "charge.dispute.funds_withdrawn:needs_response", "charge.dispute.closed:lost"}, "pending", "succeeded", 2500},
		"won before its withdrawal arrives":        {[]string{"charge.dispute.closed:won", "charge.dispute.funds_withdrawn:needs_response"}, "pending", "succeeded", 2500},
		"won after its withdrawal":                 {[]string{"charge.dispute.funds_withdrawn:needs_response", "charge.dispute.closed:won"}, "pending", "succeeded", 2500},
		"reinstated after its withdrawal":          {[]string{"charge.dispute.funds_withdrawn:needs_response", "charge.dispute.funds_reinstated:won", "charge.dispute.closed:won"}, "paid", "reinstated", 0},
		"reinstated before its withdrawal arrives": {[]string{"charge.dispute.created:needs_response", "charge.dispute.funds_reinstated:won", "charge.dispute.closed:won", "charge.dispute.funds_withdrawn:needs_response"}, "paid", "reinstated", 0},
		"reinstated before any other event":        {[]string{"charge.dispute.funds_reinstated:won", "charge.dispute.funds_withdrawn:needs_response"}, "paid", "reinstated", 0},
	} {
		t.Run(name, func(t *testing.T) {
			c := newFailedCharge(t, db, "stripe")
			reference := c.customerStartsPayment(t)
			c.settle(t, "stripe", reference)
			c.reverse(t, reference, tc.events...)
			var reversed int64
			var ledger string
			if err := db.QueryRow(`SELECT reversed_amount_cents, COALESCE((SELECT string_agg(status, ',') FROM purser.payment_reversals WHERE payment_id = payment.id), '')
				FROM purser.billing_payments payment WHERE tx_id = $1`, reference).Scan(&reversed, &ledger); err != nil {
				t.Fatal(err)
			}
			if invoice := invoiceStatus(t, db, c.invoice); invoice != tc.invoice || ledger != tc.ledger || reversed != tc.reversed {
				t.Errorf("invoice=%s ledger=%q reversed=%d; want %s, %q, %d", invoice, ledger, reversed, tc.invoice, tc.ledger, tc.reversed)
			}
			c.jobs.retryProviderPaymentAttempts(t.Context())
			if calls := len(c.calls()); calls != c.sent {
				t.Errorf("the provider got %d charge requests, want %d", calls, c.sent)
			}
		})
	}
}
