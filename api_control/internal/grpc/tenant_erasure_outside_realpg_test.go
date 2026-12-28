//go:build schema_verify

package grpc

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"github.com/google/uuid"
)

// fakeAddresses is a service that holds addresses for the account and for others.
type fakeAddresses struct {
	held, elsewhere []string
	err             error
}

func (f *fakeAddresses) ListTenantAddresses(_ context.Context, requestID, _ string, candidates []string) ([]string, []string, error) {
	if _, err := uuid.Parse(requestID); err != nil {
		return nil, nil, err
	}
	var elsewhere []string
	for _, address := range candidates {
		if slices.Contains(f.elsewhere, address) {
			elsewhere = append(elsewhere, address)
		}
	}
	return slices.Clone(f.held), elsewhere, f.err
}

// scriptOutside replaces the eraser of an outside system and records the
// addresses it was given.
func (f *erasureFixture) scriptOutside(system string, erase erasureserver.OutsideEraser) *[][]string {
	var seen [][]string
	delete(f.server.erasers, system)
	f.server.outsideErasers[system] = func(ctx context.Context, requestID, tenantID string, addresses []string) (*erasurepb.EraseTenantDataResponse, error) {
		f.mu.Lock()
		f.calls = append(f.calls, system)
		seen = append(seen, addresses)
		f.mu.Unlock()
		return OutsideSystem(erase)(ctx, requestID, tenantID, addresses)
	}
	return &seen
}

func TestTenantErasureErasesOutsideSystemsByTheAccountsOwnAddresses_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	other := uuid.NewString()
	f.exec(`INSERT INTO commodore.users(tenant_id,email,is_active,verified) VALUES($1,'accountant@erasure.test',true,true)`, other)
	f.server.addressSources["purser"] = &fakeAddresses{held: []string{"accountant@erasure.test", "billing@erasure.test", "agency@erasure.test"}, elsewhere: []string{"agency@erasure.test"}}
	customers := int64(1)
	stripe := f.scriptOutside("stripe", func(context.Context, erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
		deleted := customers
		customers = 0
		return erasureserver.OutsideResult{Deleted: deleted, Kept: []string{"payments and invoices"}}, nil
	})
	mail := f.scriptOutside("email provider", func(context.Context, erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
		return erasureserver.OutsideResult{Unconfirmed: []string{"copies of sent mail"}}, nil
	})
	delete(f.server.erasers, "chatwoot")
	f.server.outsideErasers["chatwoot"] = OutsideSystemNotInUse
	f.mustRequest()
	f.run()

	if want := []string{"billing@erasure.test", "owner@erasure.test"}; !slices.Equal((*mail)[0], want) {
		t.Errorf("addresses = %v, want %v without the one of another account", (*mail)[0], want)
	}
	if got := f.service("email provider"); got.GetState() != "completed" || !strings.Contains(got.GetUnconfirmed(), "copies of sent mail") || !strings.Contains(got.GetUnconfirmed(), "another account also uses: 2") {
		t.Errorf("email provider = %v", got)
	}
	if got := f.service("stripe"); got.GetState() != "completed" || got.GetKeptOutside() != "payments and invoices" || got.GetUnconfirmed() != "" || got.GetRowsDeleted() != 1 {
		t.Errorf("stripe = %v", got)
	}
	if got := f.service("chatwoot"); got.GetState() != "completed" || !got.GetNotApplicable() || got.GetUnconfirmed() != "" {
		t.Errorf("chatwoot = %v, want not applicable", got)
	}
	// The recount asks once more, when the services know no address any more.
	if last := (*stripe)[len(*stripe)-1]; len(*stripe) < 2 || slices.Contains(last, "owner@erasure.test") {
		t.Errorf("stripe was asked with %v", *stripe)
	}
	if got := f.state(); got.GetState() != "completed" {
		t.Errorf("state = %s", got.GetState())
	}
	if n := f.count(`SELECT count(*) FROM commodore.account_erasure_services WHERE tenant_id=$1 AND (service||coalesce(unconfirmed,'')||coalesce(kept_outside,'')||coalesce(last_error,'')) LIKE '%@%'`, f.tenant); n != 0 {
		t.Errorf("%d results contain an address", n)
	}
}

// Purser and Navigator hold the IDs and names that find the account outside, so
// they keep them until the outside systems answered.
func TestTenantErasureKeepsTheIDsUntilTheOutsideSystemsAnswered_RealPG(t *testing.T) {
	for system, holder := range map[string]string{"stripe": "purser", "mollie": "purser", "dns providers": "navigator", "certificate authorities": "navigator"} {
		t.Run(system, func(t *testing.T) {
			f := newErasureFixture(t)
			fails := true
			f.scriptOutside(system, func(context.Context, erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
				if fails {
					return erasureserver.OutsideResult{}, errors.New("status 429")
				}
				return erasureserver.OutsideResult{}, nil
			})
			f.mustRequest()
			for range 2 {
				f.server.continueTenantErasuresOnce(t.Context())
				f.due()
			}
			if got := f.service(system); got.GetState() == "completed" || got.GetFailures() == 0 || !strings.Contains(got.GetLastError(), "429") {
				t.Errorf("%s = %v", system, got)
			}
			if slices.Contains(f.calls, holder) {
				t.Fatalf("%s was erased first: %v", holder, f.calls)
			}
			fails = false
			f.run()
			if got := f.state(); got.GetState() != "completed" {
				t.Fatalf("state = %s", got.GetState())
			}
		})
	}
}

// A provider can list for a while what it already deleted.
func TestTenantErasureDoesNotHammerASystemThatListsDeletedEntries_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	calls := f.scriptOutside("stripe", func(context.Context, erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
		return erasureserver.OutsideResult{Deleted: 1}, nil
	})
	f.mustRequest()
	f.run()
	if len(*calls) > 3 {
		t.Fatalf("stripe was called %d times in one round", len(*calls))
	}
	if got := f.state(); got.GetState() != "erasing" {
		t.Fatalf("state = %s", got.GetState())
	}
}

func TestTenantErasureCallsNoOutsideSystemWhileSomethingBlocks_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	seen := f.scriptOutside("listmonk", func(context.Context, erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
		return erasureserver.OutsideResult{}, nil
	})
	if _, err := f.request(func(*commodorepb.AdminEraseTenantRequest) {}); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE commodore.tenant_account_states SET closed_at=NULL WHERE tenant_id=$1`, f.tenant)
	f.server.continueTenantErasuresOnce(t.Context())
	if len(*seen) != 0 || f.service("listmonk").GetState() != "waiting" {
		t.Fatalf("calls = %v, step = %v", *seen, f.service("listmonk"))
	}
	f.exec(`UPDATE commodore.tenant_account_states SET closed_at=NOW() WHERE tenant_id=$1`, f.tenant)
	f.server.addressSources["quartermaster"] = &fakeAddresses{err: errors.New("offline")}
	f.due()
	f.server.continueTenantErasuresOnce(t.Context())
	if got := f.service("listmonk"); len(*seen) != 0 || got.GetFailures() == 0 {
		t.Fatalf("calls = %v, step = %v; without an answer of every service nothing may be deleted outside", *seen, got)
	}
}
