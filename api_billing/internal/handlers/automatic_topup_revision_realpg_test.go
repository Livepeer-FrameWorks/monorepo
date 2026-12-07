//go:build schema_verify

package handlers

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestSetAutomaticTopupReplayedEnableDoesNotOverrideDisable_RealPG re-sends an enable whose reply was lost after the
// customer disabled top-ups. The re-sent enable carries the revision the customer reviewed before enabling, so it
// must be refused and the newer disable must stand.
func TestSetAutomaticTopupReplayedEnableDoesNotOverrideDisable_RealPG(t *testing.T) {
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

	initial, err := tenant.svc.GetAutomaticTopup(ctx, tenant.id)
	if err != nil {
		t.Fatal(err)
	}
	if initial.Revision != "" {
		t.Fatalf("a tenant without saved settings reports revision %q", initial.Revision)
	}
	enable := AutomaticTopupPolicy{Enabled: true, NetAmountMinor: 2000, MonthlyGrossLimitMinor: 2420, Currency: "EUR", Actor: "account-owner", ConsentVersion: AutomaticTopupConsentVersion, ExpectedRevision: initial.Revision}
	enabled, err := tenant.svc.SetAutomaticTopup(ctx, tenant.id, enable)
	if err != nil {
		t.Fatal(err)
	}
	if !enabled.Enabled || enabled.Revision == "" {
		t.Fatalf("enable returned enabled=%t revision=%q", enabled.Enabled, enabled.Revision)
	}
	disabled, err := tenant.svc.SetAutomaticTopup(ctx, tenant.id, AutomaticTopupPolicy{Enabled: false, Actor: "account-owner", ExpectedRevision: "a-stale-revision"})
	if err != nil {
		t.Fatalf("a disable with any expected revision must apply: %v", err)
	}
	if disabled.Enabled || disabled.Revision == enabled.Revision {
		t.Fatalf("disable returned enabled=%t revision=%q (enable revision %q)", disabled.Enabled, disabled.Revision, enabled.Revision)
	}

	for _, stale := range []string{initial.Revision, enabled.Revision} {
		replay := enable
		replay.ExpectedRevision = stale
		if _, err := tenant.svc.SetAutomaticTopup(ctx, tenant.id, replay); err == nil {
			t.Fatalf("an enable reviewed at revision %q overrode the newer disable", stale)
		}
		current, err := tenant.svc.GetAutomaticTopup(ctx, tenant.id)
		if err != nil {
			t.Fatal(err)
		}
		if current.Enabled || current.Revision != disabled.Revision {
			t.Fatalf("after a refused replay: enabled=%t revision=%q, want the disable at %q", current.Enabled, current.Revision, disabled.Revision)
		}
	}

	fresh := enable
	fresh.ExpectedRevision = disabled.Revision
	if _, err := tenant.svc.SetAutomaticTopup(ctx, tenant.id, fresh); err != nil {
		t.Fatalf("an enable reviewed at the current revision was refused: %v", err)
	}
}
