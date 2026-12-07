//go:build schema_verify

package handlers

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestAutomaticTopupSubmittedWithoutPaymentStopsAfterDisable_RealPG submits an attempt whose Stripe call fails
// without a reply, then disables top-ups the way a Purser without the disable-time closing does. The queue's retry
// must not charge the card: it looks the payment up read-only and holds the attempt for review, crediting a capture
// it finds.
func TestAutomaticTopupSubmittedWithoutPaymentStopsAfterDisable_RealPG(t *testing.T) {
	for _, tc := range []struct {
		name        string
		found       string
		wantStatus  string
		wantBalance int64
	}{
		{name: "no payment at the provider", wantStatus: "needs_review"},
		{name: "a capture at the provider", found: "succeeded", wantStatus: "settled", wantBalance: 2000},
		{name: "a payment still processing", found: "processing", wantStatus: "needs_review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := startProviderReservationDatabase(t)
			ctx := t.Context()
			now := time.Now().UTC()
			tenant := newPhaseTenant(t, db, "prepaid", now.Add(-time.Hour), now.AddDate(0, 1, 0), 0)
			fixture, client := installStripeFixture(t)
			tenant.svc.stripeClient = client
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`UPDATE purser.tenant_subscriptions SET stripe_customer_id='cus_saved',billing_customer_type='consumer',billing_company=NULL,billing_address='{"street":"Main1","city":"Leiden","postal_code":"1234AB","country":"NL"}' WHERE tenant_id=$1`, tenant.id)
			exec(`INSERT INTO purser.pending_topups(id,tenant_id,provider,amount_cents,currency,status,expires_at,original_amount_cents,original_currency,eur_amount_cents,fx_units_per_eur,fx_source,fx_reference_date)VALUES($1,$2,'stripe',1000,'EUR','completed',NOW(),1000,'EUR',1000,1,'identity',CURRENT_DATE)`, uuid.NewString(), tenant.id)
			fixture.route("GET", "/v1/customers/cus_saved", func(recordedProviderRequest) (int, any) {
				return 200, map[string]any{"id": "cus_saved", "invoice_settings": map[string]any{"default_payment_method": "pm_saved"}}
			})
			if _, err := tenant.svc.SetAutomaticTopup(ctx, tenant.id, AutomaticTopupPolicy{Enabled: true, NetAmountMinor: 2000, MonthlyGrossLimitMinor: 2420, Currency: "EUR", Actor: "account-owner", ConsentVersion: AutomaticTopupConsentVersion}); err != nil {
				t.Fatal(err)
			}
			if err := tenant.svc.reserveAutomaticTopup(ctx, tenant.id); err != nil {
				t.Fatal(err)
			}
			var attempt, topup string
			if err := db.QueryRowContext(ctx, `SELECT id::text,topup_id::text FROM purser.automatic_topup_attempts WHERE tenant_id=$1 AND status='reserved'`, tenant.id).Scan(&attempt, &topup); err != nil {
				t.Fatal(err)
			}
			fixture.route("POST", "/v1/payment_intents", func(recordedProviderRequest) (int, any) {
				return 500, map[string]any{"error": map[string]any{"type": "api_error", "message": "connection reset"}}
			})
			if err := tenant.svc.processAutomaticTopup(ctx, tenant.id, attempt); err == nil {
				t.Fatal("a charge without a reply reported success")
			}
			if got := attemptStatus(t, db, tenant.id, attempt); got != "submitted" {
				t.Fatalf("attempt is %q after a charge without a reply, want submitted", got)
			}

			exec(v0317AutomaticTopup.disable, tenant.id, "owner")
			var listed []any
			if tc.found != "" {
				received := int64(0)
				if tc.found == "succeeded" {
					received = 2420
				}
				listed = append(listed, map[string]any{"id": "pi_withdrawn", "object": "payment_intent", "status": tc.found, "amount": 2420, "amount_received": received, "currency": "eur", "customer": "cus_saved", "payment_method": "pm_saved",
					"metadata": map[string]string{"tenant_id": tenant.id, "topup_id": topup, "purpose": "automatic_prepaid", "automatic_topup_attempt_id": attempt}})
			}
			fixture.route("GET", "/v1/payment_intents", func(r recordedProviderRequest) (int, any) {
				if r.query.Get("customer") != "cus_saved" {
					t.Errorf("payment lookup is not scoped to the saved customer: %v", r.query)
				}
				return 200, map[string]any{"object": "list", "url": "/v1/payment_intents", "has_more": false, "data": listed}
			})
			charges := len(fixture.matching("POST", "/v1/payment_intents"))

			if err := tenant.svc.processAutomaticTopup(ctx, tenant.id, attempt); err != nil {
				t.Fatalf("the retry after disable: %v", err)
			}
			if again := len(fixture.matching("POST", "/v1/payment_intents")); again != charges {
				t.Fatalf("the retry after disable sent %d more charge requests", again-charges)
			}
			if len(fixture.matching("GET", "/v1/payment_intents")) == 0 {
				t.Fatal("the retry after disable did not look the payment up")
			}
			if got := attemptStatus(t, db, tenant.id, attempt); got != tc.wantStatus {
				t.Fatalf("attempt is %q after the retry, want %q", got, tc.wantStatus)
			}
			if balance := admissionBalanceCents(t, db, tenant.id); balance != tc.wantBalance {
				t.Fatalf("balance is %d after the retry, want %d", balance, tc.wantBalance)
			}
		})
	}
}
