//go:build schema_verify

package grpc

import (
	"slices"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	"github.com/google/uuid"
)

// Money that the platform owes a cluster operator needs the payout details that
// an erasure clears.
func TestTenantErasureWaitsForMoneyOwedToAClusterOperator_RealPG(t *testing.T) {
	server := &PurserServer{db: openErasurePurser(t)}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := server.db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	blocked := func(tenant string) bool {
		t.Helper()
		blockers, err := server.erasureBlockers(t.Context(), tenant)
		if err != nil {
			t.Fatal(err)
		}
		return len(blockers) == 1 && blockers[0].GetCode() == "open_billing" && strings.Contains(blockers[0].GetDetail(), "cluster operator")
	}
	for status, want := range map[string]bool{"accruing": true, "eligible": true, "held": true, "paid_out": false, "clawed_back": false} {
		tenant := uuid.NewString()
		exec(`INSERT INTO purser.operator_credit_ledger(source_type,stripe_invoice_id,entry_type,cluster_owner_tenant_id,cluster_id,period_start,period_end,currency,payable_cents,status)
			VALUES('stripe_subscription',$2,'accrual',$1,'c',NOW()-INTERVAL '1 day',NOW(),'EUR',100,$3)`, tenant, "in_"+status, status)
		if got := blocked(tenant); got != want {
			t.Errorf("credit %s: blocked = %v, want %v", status, got, want)
		}
	}
	for status, want := range map[string]bool{"pending": true, "processing": true, "failed": true, "paid": false, "cancelled": false} {
		tenant := uuid.NewString()
		exec(`INSERT INTO purser.operator_payouts(cluster_owner_tenant_id,currency,total_cents,status) VALUES($1,'EUR',100,$2)`, tenant, status)
		if got := blocked(tenant); got != want {
			t.Errorf("payout %s: blocked = %v, want %v", status, got, want)
		}
	}
}

// Stripe can name this account on a customer that Purser knows from another one.
func TestEraseProviderCustomersKeepsACustomerRecordedForAnotherAccount_RealPG(t *testing.T) {
	server := &PurserServer{db: openErasurePurser(t)}
	tenant, other := uuid.NewString(), uuid.NewString()
	if _, err := server.db.ExecContext(t.Context(), `INSERT INTO purser.provider_payment_objects(provider,object_type,provider_object_id,tenant_id) VALUES('stripe','customer','cus_theirs',$1)`, other); err != nil {
		t.Fatal(err)
	}
	stripe := &fakeStripeCustomers{fakeProviderCustomers{found: []string{"cus_mine", "cus_theirs"}}}
	server.stripeCustomers = stripe
	got, err := server.outsideErasers()["stripe"](t.Context(), erasureserver.OutsideRequest{TenantID: tenant})
	if err != nil || !slices.Equal(stripe.erased, []string{"cus_mine"}) || len(got.Unconfirmed) != 1 || !strings.Contains(got.Unconfirmed[0], "cus_theirs") {
		t.Fatalf("erased %v, result %+v, %v; want cus_theirs kept and named", stripe.erased, got, err)
	}
}

// Purser tells the account's own addresses apart from those that it also holds
// for another account, whoever named them.
func TestBillingAddressesNameWhatAnotherAccountUses_RealPG(t *testing.T) {
	server := &PurserServer{db: openErasurePurser(t)}
	tenant, other := uuid.NewString(), uuid.NewString()
	for owner, address := range map[string]string{tenant: "Billing@Studio.test", other: " desk@agency.test"} {
		if _, err := server.db.ExecContext(t.Context(), `INSERT INTO purser.cluster_owners(tenant_id,contact_email) VALUES($1,$2)`, owner, address); err != nil {
			t.Fatal(err)
		}
	}
	held, elsewhere, err := server.billingAddresses(t.Context(), tenant, []string{"desk@agency.test", "billing@studio.test", "unknown@studio.test"})
	if err != nil || !slices.Equal(held, []string{"billing@studio.test"}) || !slices.Equal(elsewhere, []string{"desk@agency.test"}) {
		t.Fatalf("held = %v, elsewhere = %v, %v", held, elsewhere, err)
	}
}
