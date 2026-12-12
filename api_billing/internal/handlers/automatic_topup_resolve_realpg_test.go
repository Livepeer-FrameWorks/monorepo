//go:build schema_verify

package handlers

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestResolveHeldAutomaticTopupSettlesOnlyWithProviderEvidence_RealPG resolves held attempts against what a
// read-only Stripe lookup returns. Only a capture credits the wallet; a recent attempt without a payment stays held
// because its request may still be in flight; an older one without a payment releases its reservation.
func TestResolveHeldAutomaticTopupSettlesOnlyWithProviderEvidence_RealPG(t *testing.T) {
	const resolveStaff = "5d6f7a8b-1c2d-4e3f-9a0b-c1d2e3f4a5b6"
	for _, tc := range []struct {
		name        string
		age         time.Duration
		found       string
		wantOutcome string
		wantStatus  string
		wantTopup   string
		wantBalance int64
	}{
		{name: "captured", age: 2 * time.Hour, found: "succeeded", wantOutcome: "settled", wantStatus: "settled", wantTopup: "completed", wantBalance: 2000},
		{name: "still processing", age: 2 * time.Hour, found: "processing", wantOutcome: "held", wantStatus: "needs_review", wantTopup: "pending"},
		{name: "cancelled at Stripe", age: 2 * time.Hour, found: "canceled", wantOutcome: "failed", wantStatus: "failed", wantTopup: "failed"},
		{name: "no payment, old", age: 2 * time.Hour, wantOutcome: "failed", wantStatus: "failed", wantTopup: "failed"},
		{name: "no payment, recent", age: time.Minute, wantOutcome: "held", wantStatus: "needs_review", wantTopup: "pending"},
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
			fencedTopupTx(t, db, func(tx *sql.Tx) {
				if _, err := tx.Exec(`UPDATE purser.automatic_topup_attempts SET status='needs_review',created_at=NOW()-$3::int*INTERVAL '1 second' WHERE tenant_id=$1 AND id=$2`, tenant.id, attempt, int(tc.age.Seconds())); err != nil {
					t.Fatal(err)
				}
			})
			var listed []any
			if tc.found != "" {
				received := int64(0)
				if tc.found == "succeeded" {
					received = 2420
				}
				listed = append(listed, map[string]any{"id": "pi_held", "object": "payment_intent", "status": tc.found, "amount": 2420, "amount_received": received, "currency": "eur", "customer": "cus_saved", "payment_method": "pm_saved",
					"metadata": map[string]string{"tenant_id": tenant.id, "topup_id": topup, "purpose": "automatic_prepaid", "automatic_topup_attempt_id": attempt}})
			}
			fixture.route("GET", "/v1/payment_intents", func(recordedProviderRequest) (int, any) {
				return 200, map[string]any{"object": "list", "url": "/v1/payment_intents", "has_more": false, "data": listed}
			})

			// A resolution whose record the database refuses changes nothing: the record is written in the same
			// transaction as the attempt, the top-up and the wallet.
			if _, err := tenant.svc.ResolveHeldAutomaticTopup(ctx, tenant.id, resolveStaff, strings.Repeat("x", 1025)); err == nil {
				t.Fatal("a resolution whose record was refused reported success")
			}
			var unchangedStatus, unchangedPayment, unchangedTopup string
			if err := db.QueryRowContext(ctx, `SELECT a.status, COALESCE(a.provider_payment_id,''), t.status FROM purser.automatic_topup_attempts a JOIN purser.pending_topups t ON t.id=a.topup_id WHERE a.tenant_id=$1 AND a.id=$2`, tenant.id, attempt).Scan(&unchangedStatus, &unchangedPayment, &unchangedTopup); err != nil {
				t.Fatal(err)
			}
			if unchangedStatus != "needs_review" || unchangedPayment != "" || unchangedTopup != "pending" {
				t.Fatalf("refused record left attempt %q payment %q top-up %q, want needs_review, no payment, pending", unchangedStatus, unchangedPayment, unchangedTopup)
			}
			if balance := admissionBalanceCents(t, db, tenant.id); balance != 0 {
				t.Fatalf("refused record credited the wallet: balance %d", balance)
			}

			got, err := tenant.svc.ResolveHeldAutomaticTopup(ctx, tenant.id, resolveStaff, "checked with the customer")
			if err != nil {
				t.Fatal(err)
			}
			if got.AttemptID != attempt || got.Outcome != tc.wantOutcome {
				t.Fatalf("resolution = %+v, want outcome %q for attempt %s", got, tc.wantOutcome, attempt)
			}
			for _, r := range fixture.requests {
				if r.method != "GET" {
					t.Fatalf("resolution sent %s %s to Stripe; it may only read", r.method, r.path)
				}
			}
			if status := attemptStatus(t, db, tenant.id, attempt); status != tc.wantStatus {
				t.Fatalf("attempt is %q, want %q", status, tc.wantStatus)
			}
			var topupStatus string
			if err := db.QueryRowContext(ctx, `SELECT status FROM purser.pending_topups WHERE tenant_id=$1 AND id=$2`, tenant.id, topup).Scan(&topupStatus); err != nil {
				t.Fatal(err)
			}
			if topupStatus != tc.wantTopup {
				t.Fatalf("top-up is %q, want %q", topupStatus, tc.wantTopup)
			}
			if balance := admissionBalanceCents(t, db, tenant.id); balance != tc.wantBalance {
				t.Fatalf("balance is %d, want %d", balance, tc.wantBalance)
			}
			// Each staff resolution is its own record: who resolved it, why, and what it did.
			var records int
			var outcome, actor, reason, payment, detail string
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) OVER (), outcome, COALESCE(actor_id::text,''), reason, COALESCE(provider_payment_id,''), detail
FROM purser.automatic_topup_resolutions WHERE tenant_id=$1 AND attempt_id=$2`, tenant.id, attempt).Scan(&records, &outcome, &actor, &reason, &payment, &detail); err != nil {
				t.Fatalf("read the staff resolution record: %v", err)
			}
			if records != 1 || outcome != tc.wantOutcome || actor != resolveStaff || reason != "checked with the customer" || payment != got.ProviderPaymentID || detail != got.Detail {
				t.Fatalf("resolution record = %d rows, %s by %q for %q, payment %q, detail %q; want one %s by %s", records, outcome, actor, reason, payment, detail, tc.wantOutcome, resolveStaff)
			}

			none, err := tenant.svc.ResolveHeldAutomaticTopup(ctx, uuid.NewString(), resolveStaff, "nothing held")
			if err != nil || none.Outcome != "none" {
				t.Fatalf("a tenant with nothing held resolved to %+v, %v", none, err)
			}
		})
	}
}
