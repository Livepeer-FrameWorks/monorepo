//go:build schema_verify

package handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestAutomaticTopupReplayDecidesAgain_RealPG fails the first COMMIT of a top-up attempt with SQLSTATE 40001, raised
// by a deferred trigger, after another session changed whether the tenant is eligible. Only the replay's decision
// commits, so only that decision may choose between charging the saved card and cancelling.
func TestAutomaticTopupReplayDecidesAgain_RealPG(t *testing.T) {
	const commitGate = 731_904
	for _, tt := range []struct {
		name                   string
		firstEligible          bool
		replayEligible         bool
		wantStatus             string
		wantCharges            int
		wantAwaitingSettlement bool
	}{
		{"ineligible, then eligible", false, true, "submitted", 1, true},
		{"ineligible twice", false, false, "cancelled", 0, false},
		{"eligible, then ineligible", true, false, "cancelled", 0, false},
		{"eligible twice", true, true, "submitted", 1, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := startProviderReservationDatabase(t)
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC()
			tenant := newPhaseTenant(t, db, "prepaid", now.Add(-time.Hour), now.AddDate(0, 1, 0), 0)
			fixture, client := installStripeFixture(t)
			tenant.svc.stripeClient = client
			addTopup := func(id, status string) {
				t.Helper()
				exec(`INSERT INTO purser.pending_topups(id,tenant_id,provider,amount_cents,currency,status,expires_at,original_amount_cents,original_currency,eur_amount_cents,fx_units_per_eur,fx_source,fx_reference_date)
VALUES($1,$2,'stripe',1000,'EUR',$3,NOW(),1000,'EUR',1000,1,'identity',CURRENT_DATE)`, id, tenant.id, status)
			}
			exec(`UPDATE purser.tenant_subscriptions SET stripe_customer_id='cus_saved',billing_customer_type='consumer',billing_company=NULL,billing_address='{"street":"Main1","city":"Leiden","postal_code":"1234AB","country":"NL"}' WHERE tenant_id=$1`, tenant.id)
			addTopup(uuid.NewString(), "completed")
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
			if err := db.QueryRowContext(ctx, `SELECT id::text, topup_id::text FROM purser.automatic_topup_attempts WHERE tenant_id=$1 AND status='reserved'`, tenant.id).Scan(&attempt, &topup); err != nil {
				t.Fatal(err)
			}
			fixture.route("POST", "/v1/payment_intents", func(r recordedProviderRequest) (int, any) {
				if r.idempotencyKey != "automatic-prepaid-topup:"+attempt {
					t.Errorf("charge used key %q", r.idempotencyKey)
				}
				return 200, map[string]any{"id": "pi_replay", "status": "processing", "amount": 2420, "amount_received": 0, "currency": "eur", "customer": "cus_saved", "payment_method": "pm_saved",
					"metadata": map[string]string{"tenant_id": tenant.id, "topup_id": topup, "purpose": "automatic_prepaid", "automatic_topup_attempt_id": attempt}}
			})

			// A top-up the customer started by hand makes the tenant ineligible until it ends.
			manual := uuid.NewString()
			if !tt.firstEligible {
				addTopup(manual, "pending")
			}
			// The sequence keeps its value across the rollback, so only the first COMMIT waits and fails.
			exec(`CREATE SEQUENCE purser.topup_commits`)
			exec(`CREATE FUNCTION purser.fail_first_topup_commit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF nextval('purser.topup_commits') = 1 THEN
    PERFORM pg_advisory_xact_lock(731904);
    RAISE EXCEPTION 'injected serialization failure' USING ERRCODE = '40001';
  END IF;
  RETURN NULL;
END $$`)
			exec(`CREATE CONSTRAINT TRIGGER fail_first_topup_commit AFTER UPDATE ON purser.automatic_topup_attempts
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION purser.fail_first_topup_commit()`)
			gate, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer gate.Close()
			if _, err = gate.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, commitGate); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- tenant.svc.processAutomaticTopup(ctx, tenant.id, attempt) }()
			for waiting := false; !waiting; {
				if err = gate.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND objid=$1 AND NOT granted)`, commitGate).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				select {
				case err = <-done:
					t.Fatalf("processing ended before its first COMMIT: %v", err)
				case <-time.After(10 * time.Millisecond):
				}
			}
			switch {
			case !tt.firstEligible && tt.replayEligible:
				// The Stripe webhook for an expired checkout takes neither the subscription nor the settings lock.
				if err = tenant.svc.markPendingTopupTerminal(ctx, manual, "expired"); err != nil {
					t.Fatal(err)
				}
			case tt.firstEligible && !tt.replayEligible:
				addTopup(manual, "pending")
			}
			if _, err = gate.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, commitGate); err != nil {
				t.Fatal(err)
			}
			err = <-done
			if got := errors.Is(err, ErrAwaitingProviderSettlement); got != tt.wantAwaitingSettlement || (!got && err != nil) {
				t.Errorf("processing returned %v, want awaiting settlement = %v", err, tt.wantAwaitingSettlement)
			}
			var status string
			var commits int64
			if err = db.QueryRowContext(ctx, `SELECT status, (SELECT last_value FROM purser.topup_commits) FROM purser.automatic_topup_attempts WHERE tenant_id=$1 AND id=$2`, tenant.id, attempt).Scan(&status, &commits); err != nil {
				t.Fatal(err)
			}
			if charges := len(fixture.matching("POST", "/v1/payment_intents")); status != tt.wantStatus || charges != tt.wantCharges {
				t.Errorf("attempt is %s after %d charges, want %s after %d", status, charges, tt.wantStatus, tt.wantCharges)
			}
			if commits < 2 {
				t.Errorf("the body committed without a replay (%d trigger runs)", commits)
			}
		})
	}
}
