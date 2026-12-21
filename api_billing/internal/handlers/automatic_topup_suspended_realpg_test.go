//go:build schema_verify

package handlers

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate/tenantstatetest"
)

// An attempt reserved before the suspension is dropped. One whose charge got
// no reply is looked up read-only: a capture is credited, and nothing is
// charged again.
func TestAutomaticTopupInFlightWhenTenantIsSuspended_RealPG(t *testing.T) {
	for _, tc := range []struct {
		name        string
		submitted   bool
		captured    bool
		wantStatus  string
		wantBalance int64
	}{
		{name: "reserved", wantStatus: "cancelled"},
		{name: "submitted without a payment", submitted: true, wantStatus: "needs_review"},
		{name: "submitted and captured", submitted: true, captured: true, wantStatus: "settled", wantBalance: 2000},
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
			if tc.submitted {
				if err := tenant.svc.processAutomaticTopup(ctx, tenant.id, attempt); err == nil {
					t.Fatal("a charge without a reply reported success")
				}
			}
			var listed []any
			if tc.captured {
				listed = append(listed, map[string]any{"id": "pi_suspended", "object": "payment_intent", "status": "succeeded", "amount": 2420, "amount_received": 2420, "currency": "eur", "customer": "cus_saved", "payment_method": "pm_saved",
					"metadata": map[string]string{"tenant_id": tenant.id, "topup_id": topup, "purpose": "automatic_prepaid", "automatic_topup_attempt_id": attempt}})
			}
			fixture.route("GET", "/v1/payment_intents", func(recordedProviderRequest) (int, any) {
				return 200, map[string]any{"object": "list", "url": "/v1/payment_intents", "has_more": false, "data": listed}
			})
			charges := len(fixture.matching("POST", "/v1/payment_intents"))

			tenant.svc.SetTenantStates(new(tenantstatetest.Reader).Suspend(tenant.id).Guard())
			if err := tenant.svc.processAutomaticTopup(ctx, tenant.id, attempt); err != nil {
				t.Fatalf("process after suspension: %v", err)
			}
			if again := len(fixture.matching("POST", "/v1/payment_intents")); again != charges {
				t.Fatalf("a suspended tenant was charged %d more times", again-charges)
			}
			if got := attemptStatus(t, db, tenant.id, attempt); got != tc.wantStatus {
				t.Fatalf("attempt is %q, want %q", got, tc.wantStatus)
			}
			if balance := admissionBalanceCents(t, db, tenant.id); balance != tc.wantBalance {
				t.Fatalf("balance is %d, want %d", balance, tc.wantBalance)
			}
		})
	}
}
