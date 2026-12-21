package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func containManyID(n int) string { return fmt.Sprintf("7e570000-0000-4000-8000-%012d", n) }

// containManyFakes runs the real plan and apply against one fake per tenant.
func containManyFakes(jwt string, tenants ...*fakeContainment) tenantContainer {
	find := func(id string) tenantContainer {
		for _, tenant := range tenants {
			if tenant.tenant == id {
				return newTenantContainer(tenant.services(), jwt)
			}
		}
		panic("unnamed tenant " + id)
	}
	return tenantContainer{
		plan: func(ctx context.Context, scope tenantContainmentScope) (*containmentReport, error) {
			return find(scope.TenantID).plan(ctx, scope)
		},
		apply: func(ctx context.Context, scope tenantContainmentScope, report *containmentReport) error {
			return find(scope.TenantID).apply(ctx, scope, report)
		},
	}
}

func containManyOpts(apply bool, answer string, ids ...string) containManyOptions {
	return containManyOptions{TenantIDs: ids, Reason: "review", Selected: containSelection(true, false, nil), Apply: apply, In: strings.NewReader(answer), ErrOut: &bytes.Buffer{}}
}

func TestContainManyPreviewChangesNothing(t *testing.T) {
	a, b := newFakeContainment(containManyID(1)), newFakeContainment(containManyID(2))
	var out bytes.Buffer
	if err := runTenantsContainMany(t.Context(), &out, containManyFakes("jwt", a, b), containManyOpts(false, "", a.tenant, b.tenant)); err != nil {
		t.Fatal(err)
	}
	if len(a.changes)+len(b.changes) != 0 {
		t.Fatalf("preview changed %v %v", a.changes, b.changes)
	}
	if !strings.Contains(out.String(), b.tenant+" planned") || !strings.Contains(out.String(), "nothing was changed") {
		t.Fatalf("output:\n%s", out.String())
	}
}

// A protected tenant and a failed item are reported per tenant, and the tenant
// after them is still contained.
func TestContainManyContinuesPastFailures(t *testing.T) {
	protected, partial, last := newFakeContainment(containManyID(1)), newFakeContainment(containManyID(2)), newFakeContainment(containManyID(3))
	protected.protected = "it has an active platform operator"
	partial.failures[containAPITokens+"/token-1"] = errors.New("unavailable")
	opts := containManyOpts(true, "contain 2 tenants\n", protected.tenant, partial.tenant, last.tenant)
	opts.JSON = true
	var out bytes.Buffer
	err := runTenantsContainMany(t.Context(), &out, containManyFakes("jwt", protected, partial, last), opts)
	if err == nil || !strings.Contains(err.Error(), "2 of 3 tenants not finished") {
		t.Fatalf("err = %v, want two unfinished tenants", err)
	}
	var report containManyReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, out.String())
	}
	var results []string
	for _, tenant := range report.Tenants {
		results = append(results, tenant.Result)
	}
	if !slices.Equal(results, []string{containManyFailed, containManyIncomplete, containManyComplete}) || report.Complete {
		t.Fatalf("results = %v complete=%t", results, report.Complete)
	}
	if len(protected.changes) != 0 || !last.suspended || len(last.usable[containAPITokens]) != 0 {
		t.Fatalf("protected changes = %v, last suspended = %t with %v", protected.changes, last.suspended, last.usable[containAPITokens])
	}
}

func TestContainManyNeedsTheTypedCountAndASession(t *testing.T) {
	for name, answer := range map[string]string{"wrong count": "contain 3 tenants\n", "yes": "y\n", "no input": ""} {
		a, b := newFakeContainment(containManyID(1)), newFakeContainment(containManyID(2))
		if err := runTenantsContainMany(t.Context(), &bytes.Buffer{}, containManyFakes("jwt", a, b), containManyOpts(true, answer, a.tenant, b.tenant)); err == nil || len(a.changes)+len(b.changes) != 0 {
			t.Errorf("%s: err = %v, changes %v %v", name, err, a.changes, b.changes)
		}
	}
	a := newFakeContainment(containManyID(1))
	opts := containManyOpts(true, "", a.tenant)
	opts.Yes = true
	if err := runTenantsContainMany(t.Context(), &bytes.Buffer{}, containManyFakes("", a), opts); err == nil || len(a.changes) != 0 {
		t.Errorf("without a session: err = %v, changes %v", err, a.changes)
	}
}

func TestContainManyStopsBeforeTheNextTenantWhenInterrupted(t *testing.T) {
	a, b := newFakeContainment(containManyID(1)), newFakeContainment(containManyID(2))
	ctx, cancel := context.WithCancel(t.Context())
	a.onSuspend = cancel
	opts := containManyOpts(true, "", a.tenant, b.tenant)
	opts.Yes = true
	var out bytes.Buffer
	if err := runTenantsContainMany(ctx, &out, containManyFakes("jwt", a, b), opts); err == nil || len(b.changes) != 0 || !strings.Contains(out.String(), b.tenant+" "+containManyNotAttempted) {
		t.Fatalf("err = %v, second tenant's changes %v, output:\n%s", err, b.changes, out.String())
	}
}

func TestContainManyTenantsAreNamedExplicitly(t *testing.T) {
	ids, err := readTenantIDs(strings.NewReader("# list\n" + containManyID(1) + " # first\n\n" + containManyID(2) + "\n"))
	if err != nil || len(ids) != 2 {
		t.Fatalf("ids = %v, %v", ids, err)
	}
	if got, err := containManyTenants(append(ids, strings.ToUpper(containManyID(1)))); err != nil || !slices.Equal(got, ids) {
		t.Errorf("tenants = %v, %v; want each once", got, err)
	}
	if _, err := readTenantIDs(strings.NewReader(containManyID(1) + "\nAcme Co\n")); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("a name in the file = %v", err)
	}
	tooMany := make([]string, 0, containManyMaxTenants+1)
	for n := range containManyMaxTenants + 1 {
		tooMany = append(tooMany, containManyID(n+1))
	}
	for name, list := range map[string][]string{"none": nil, "pattern": {"7e57*"}, "too many": tooMany} {
		if _, err := containManyTenants(list); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
