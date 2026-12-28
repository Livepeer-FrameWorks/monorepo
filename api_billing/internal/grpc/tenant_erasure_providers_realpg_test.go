//go:build schema_verify

package grpc

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	"github.com/google/uuid"
)

type fakeProviderCustomers struct {
	found  []string
	gone   map[string]bool
	err    error
	erased []string
}

func (f *fakeProviderCustomers) erase(id string) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	f.erased = append(f.erased, id)
	return !f.gone[id], nil
}

type fakeStripeCustomers struct{ fakeProviderCustomers }

func (f *fakeStripeCustomers) TenantCustomers(context.Context, string) ([]string, error) {
	return f.found, nil
}

func (f *fakeStripeCustomers) EraseCustomer(_ context.Context, _, id string) (bool, error) {
	return f.erase(id)
}

type fakeMollieCustomers struct{ fakeProviderCustomers }

func (f *fakeMollieCustomers) EraseCustomer(_ context.Context, id string) (bool, error) {
	return f.erase(id)
}

func TestEraseProviderCustomers_RealPG(t *testing.T) {
	server := &PurserServer{db: openErasurePurser(t)}
	tenantID, otherTenant, tierID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := server.db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	call := func(system, tenant string) (erasureserver.OutsideResult, error) {
		return server.outsideErasers()[system](t.Context(), erasureserver.OutsideRequest{TenantID: tenant})
	}
	exec(`INSERT INTO purser.billing_tiers(id,tier_name,display_name) VALUES($1,'provider-erasure','Provider erasure')`, tierID)
	exec(`INSERT INTO purser.tenant_subscriptions(tenant_id,tier_id,status,stripe_customer_id) VALUES($1,$3,'cancelled','cus_own'),($2,$3,'active','cus_shared')`, tenantID, otherTenant, tierID)
	exec(`INSERT INTO purser.provider_payment_objects(provider,object_type,provider_object_id,tenant_id) VALUES
		('stripe','customer','cus_shared',$1),('stripe','customer','cus_gone',$1),('stripe','payment_intent','pi_1',$1),('mollie','customer','cst_own',$1)`, tenantID)

	// No key was ever set for an account without a customer: nothing to do.
	for _, system := range []string{"stripe", "mollie"} {
		if got, err := call(system, uuid.NewString()); err != nil || !got.NotApplicable || len(got.Unconfirmed)+len(got.Kept) != 0 {
			t.Errorf("%s without configuration = %+v, %v", system, got, err)
		}
	}
	// The key was removed while customers are still recorded.
	if got, err := call("mollie", tenantID); err != nil || got.NotApplicable || len(got.Unconfirmed) != 1 || !strings.Contains(got.Unconfirmed[0], "cst_own") {
		t.Errorf("mollie after its key was removed = %+v, %v", got, err)
	}

	stripe := &fakeStripeCustomers{fakeProviderCustomers{found: []string{"cus_found", "cus_own"}, gone: map[string]bool{"cus_gone": true}}}
	mollie := &fakeMollieCustomers{}
	server.stripeCustomers, server.mollieCustomers = stripe, mollie
	got, err := call("stripe", tenantID)
	if err != nil || got.Deleted != 2 || got.NotApplicable || len(got.Kept) != 1 {
		t.Fatalf("stripe = %+v, %v", got, err)
	}
	if !slices.Equal(stripe.erased, []string{"cus_found", "cus_gone", "cus_own"}) {
		t.Fatalf("erased = %v; the customer of another account must stay", stripe.erased)
	}
	if len(got.Unconfirmed) != 1 || !strings.Contains(got.Unconfirmed[0], "cus_shared") {
		t.Fatalf("unconfirmed = %v", got.Unconfirmed)
	}
	if got, err = call("mollie", tenantID); err != nil || got.Deleted != 1 || !slices.Equal(mollie.erased, []string{"cst_own"}) {
		t.Fatalf("mollie = %+v, %v, erased %v", got, err, mollie.erased)
	}
	mollie.err = errors.New("mollie status 429: too many requests")
	if _, err = call("mollie", tenantID); err == nil {
		t.Fatal("a rate limit counted as erased")
	}
}
