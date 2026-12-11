//go:build schema_verify

package handlers_test

import (
	"strings"
	"testing"
	"time"

	"frameworks/api_billing/internal/handlers"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ageAll makes every payment of the invoice a day and an hour old, the age at which Purser used to fail them.
func (g *checkoutGuard) ageAll(t *testing.T) {
	t.Helper()
	g.exec(t, `UPDATE purser.billing_payments SET created_at = NOW() - INTERVAL '25 hours' WHERE invoice_id = $1`, g.invoice)
}

// failAll is what Purser did to a day-old card payment without asking its provider.
func (g *checkoutGuard) failAll(t *testing.T) {
	t.Helper()
	g.exec(t, `UPDATE purser.billing_payments SET status = 'failed' WHERE invoice_id = $1`, g.invoice)
}

func (g *checkoutGuard) excessReview(t *testing.T, paymentID string) (cents int64, currency, reviewStatus string) {
	t.Helper()
	err := g.db.QueryRow(`SELECT amount_cents, currency, status FROM purser.crypto_accounting_anomalies
WHERE kind = 'card_payment_excess' AND reference_type = 'billing_payment' AND reference_id = $1`, paymentID).Scan(&cents, &currency, &reviewStatus)
	if err != nil {
		return 0, "", ""
	}
	return cents, currency, reviewStatus
}

func (g *checkoutGuard) singleCheckout(t *testing.T) string {
	t.Helper()
	return g.provider.only(t, g.provider.checkouts)
}

func TestPayNeverReplacesAPaymentTheProviderStillHolds_RealPG(t *testing.T) { //nolint:funlen // One database serves every case.
	db := handlers.StartPaymentDatabase(t)
	handlers.StorePaymentRates(t, db, time.Now().UTC(), map[string]string{"USD": "1.2500"})

	for _, name := range []string{"stripe", "mollie"} {
		// A slow bank debit is still pending at the provider a day after the automatic charge.
		t.Run(name+"/automatic charge still settling a day later", func(t *testing.T) {
			g := newCheckoutGuard(t, db, name)
			if err := g.jobs.ChargeAdvanceBaseFee(t.Context(), g.tenant); err != nil {
				t.Fatal(err)
			}
			g.loadInvoice(t)
			g.ageAll(t)
			g.requireProcessing(t)
		})

		// Without a provider ID there is no provider to ask; the charge job retries such a call with its own key.
		t.Run(name+"/automatic charge whose provider call never answered", func(t *testing.T) {
			g := newCheckoutGuard(t, db, name)
			g.provider.onCharge = func() providerAnswer { return answerLost }
			if err := g.jobs.ChargeAdvanceBaseFee(t.Context(), g.tenant); err == nil {
				t.Fatal("the lost answer was no error")
			}
			g.loadInvoice(t)
			g.ageAll(t)
			if paymentURL, err := g.pay("/account/billing"); err != nil || paymentURL == "" {
				t.Errorf("a click a day later = %q, %v; want a checkout", paymentURL, err)
			}
		})

		t.Run(name+"/automatic charge took the money without a webhook", func(t *testing.T) {
			g := newCheckoutGuard(t, db, name)
			if err := g.jobs.ChargeAdvanceBaseFee(t.Context(), g.tenant); err != nil {
				t.Fatal(err)
			}
			g.loadInvoice(t)
			g.provider.succeed(g.provider.only(t, g.provider.charges))
			g.ageAll(t)
			paymentURL, err := g.pay("/account/billing")
			if paymentURL != "" || status.Code(err) != codes.NotFound {
				t.Errorf("pay = %q, %v; want no checkout for an invoice the charge paid", paymentURL, err)
			}
			payments := g.payments(t)
			if g.invoiceStatus(t) != "paid" || len(payments) != 1 || payments[0].Status != "confirmed" {
				t.Errorf("the invoice is %s with %+v, want it paid by the charge", g.invoiceStatus(t), payments)
			}
			if _, checkouts, requests := g.provider.counts(); checkouts != 0 || requests != 0 {
				t.Errorf("the provider has %d checkouts after %d requests, want none", checkouts, requests)
			}
		})
	}

	t.Run("stripe/checkout paid by a debit that settles later", func(t *testing.T) {
		g := newCheckoutGuard(t, db, "stripe")
		g.issueUnpaid(t)
		if paymentURL, err := g.pay("/account/billing"); err != nil || paymentURL == "" {
			t.Fatalf("first click = %q, %v", paymentURL, err)
		}
		checkout := g.singleCheckout(t)
		g.provider.mu.Lock()
		g.provider.asyncDebit[checkout] = true
		g.provider.mu.Unlock()
		g.ageAll(t)
		before := g.pending(t)
		// The completed checkout only shows the customer that the debit is on its way.
		paymentURL, err := g.pay("/account/billing")
		if paymentURL != before.URL || err != nil {
			t.Errorf("a click a day later = %q, %v; want the checkout whose debit settles, %q", paymentURL, err, before.URL)
		}
		if _, checkouts, requests := g.provider.counts(); checkouts != 1 || requests != 1 {
			t.Errorf("the provider has %d checkouts after %d requests, want only the first", checkouts, requests)
		}
		if payment := g.pending(t); payment.TxID != "pi_of_"+checkout {
			t.Errorf("the pending payment is %+v, want it kept with the debit's PaymentIntent", payment)
		}
	})

	t.Run("mollie/checkout Mollie does not let Purser cancel", func(t *testing.T) {
		g := newCheckoutGuard(t, db, "mollie")
		g.issueUnpaid(t)
		if paymentURL, err := g.pay("/account/billing"); err != nil || paymentURL == "" {
			t.Fatalf("first click = %q, %v", paymentURL, err)
		}
		checkout := g.singleCheckout(t)
		g.provider.mu.Lock()
		g.provider.uncancelable[checkout] = true
		g.provider.mu.Unlock()
		g.ageAll(t)
		before := g.pending(t)
		paymentURL, err := g.pay("/account/billing")
		if paymentURL != before.URL || err != nil {
			t.Errorf("a click a day later = %q, %v; want the checkout that can still be paid, %q", paymentURL, err, before.URL)
		}
		if _, checkouts, requests := g.provider.counts(); checkouts != 1 || requests != 1 {
			t.Errorf("the provider has %d checkouts after %d requests, want only the first", checkouts, requests)
		}
		if after := g.pending(t); after != before {
			t.Errorf("the pending payment became %+v, want %+v", after, before)
		}
	})
}

func TestLateProviderConfirmationOfAFailedPaymentIsRecorded_RealPG(t *testing.T) { //nolint:funlen // One database serves every case.
	db := handlers.StartPaymentDatabase(t)
	handlers.StorePaymentRates(t, db, time.Now().UTC(), map[string]string{"USD": "1.2500"})

	for _, name := range []string{"stripe", "mollie"} {
		t.Run(name+"/automatic charge", func(t *testing.T) {
			g := newCheckoutGuard(t, db, name)
			if err := g.jobs.ChargeAdvanceBaseFee(t.Context(), g.tenant); err != nil {
				t.Fatal(err)
			}
			g.loadInvoice(t)
			g.failAll(t)
			charge := g.provider.only(t, g.provider.charges)
			g.provider.succeed(charge)
			answer := g.webhook(t, charge)
			payments := g.payments(t)
			if !strings.Contains(answer, ": true ") || g.invoiceStatus(t) != "paid" || len(payments) != 1 || payments[0].Status != "confirmed" {
				t.Errorf("webhook %s left the invoice %s with %+v, want the late payment recorded and the invoice paid", answer, g.invoiceStatus(t), payments)
			}
			if cents, _, _ := g.excessReview(t, payments[0].ID); cents != 0 {
				t.Errorf("the only payment of the invoice was held for review: %d", cents)
			}
		})
	}

	t.Run("stripe/checkout", func(t *testing.T) {
		g := newCheckoutGuard(t, db, "stripe")
		g.issueUnpaid(t)
		if paymentURL, err := g.pay("/account/billing"); err != nil || paymentURL == "" {
			t.Fatalf("pay = %q, %v", paymentURL, err)
		}
		checkout := g.singleCheckout(t)
		g.failAll(t)
		g.provider.succeed(checkout)
		answer := g.webhook(t, checkout)
		var confirmed []storedPayment
		for _, payment := range g.payments(t) {
			if payment.Status == "confirmed" {
				confirmed = append(confirmed, payment)
			}
		}
		if !strings.Contains(answer, ": true ") || g.invoiceStatus(t) != "paid" || len(confirmed) != 1 || confirmed[0].TxID != "pi_of_"+checkout {
			t.Errorf("webhook %s left the invoice %s with %+v, want the checkout's payment confirmed", answer, g.invoiceStatus(t), g.payments(t))
		}
	})

	// The automatic charge was failed a day later, the customer paid a checkout, and then the charge took the money too.
	t.Run("stripe/after another payment paid the invoice", func(t *testing.T) {
		g := newCheckoutGuard(t, db, "stripe")
		if err := g.jobs.ChargeAdvanceBaseFee(t.Context(), g.tenant); err != nil {
			t.Fatal(err)
		}
		g.loadInvoice(t)
		g.failAll(t)
		charge := g.provider.only(t, g.provider.charges)
		if paymentURL, err := g.pay("/account/billing"); err != nil || paymentURL == "" {
			t.Fatalf("pay = %q, %v", paymentURL, err)
		}
		checkout := g.singleCheckout(t)
		g.provider.succeed(checkout)
		t.Logf("checkout webhook %s", g.webhook(t, checkout))
		if g.invoiceStatus(t) != "paid" {
			t.Fatalf("the checkout left the invoice %s", g.invoiceStatus(t))
		}
		g.provider.succeed(charge)
		answer := g.webhook(t, charge)
		var late storedPayment
		for _, payment := range g.payments(t) {
			if payment.TxID == charge {
				late = payment
			}
		}
		if !strings.Contains(answer, ": true ") || late.Status != "confirmed" {
			t.Errorf("webhook %s left the charge %+v, want it recorded", answer, late)
		}
		if cents, currency, reviewStatus := g.excessReview(t, late.ID); cents != 12500 || currency != "USD" || reviewStatus != "open" {
			t.Errorf("the excess review is %d %s %q, want 12500 USD open", cents, currency, reviewStatus)
		}
		if again := g.webhook(t, charge); !strings.Contains(again, ": true ") {
			t.Errorf("the redelivered webhook = %s", again)
		}
	})
}
