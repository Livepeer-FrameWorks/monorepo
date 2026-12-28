//go:build schema_verify

package grpc

import (
	"context"
	"slices"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
)

// An address can be the sign-in of one account and the billing address of
// another. Each service sees one half of that.
func TestTenantErasureKeepsAnAddressThatAnotherServiceKnowsFromAnotherAccount_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	f.exec(`INSERT INTO commodore.users(tenant_id,email,is_active,verified) VALUES($1,'desk@agency.test',false,true)`, f.tenant)
	f.server.addressSources["purser"] = &fakeAddresses{elsewhere: []string{"desk@agency.test"}}
	seen := f.scriptOutside("listmonk", func(context.Context, erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
		return erasureserver.OutsideResult{}, nil
	})
	f.mustRequest()
	f.server.continueTenantErasuresOnce(t.Context())
	if len(*seen) == 0 || !slices.Equal((*seen)[0], []string{"owner@erasure.test"}) {
		t.Fatalf("listmonk was asked to delete %v, want only the address no other account uses", *seen)
	}
}

// A decision about abuse that comes after the request stops every service.
func TestTenantErasureStopsForAnAbuseDecisionAfterTheRequest_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	f.mustRequest()
	f.exec(`UPDATE commodore.tenant_account_states SET suspended_at=NOW(),suspended_by='op',suspension_reason='abuse',suspension_revision=suspension_revision+1 WHERE tenant_id=$1`, f.tenant)
	f.server.continueTenantErasuresOnce(t.Context())
	if len(f.calls) != 0 {
		t.Fatalf("a suspended account was erased by %v", f.calls)
	}
	if got := f.service("bosun"); got.GetState() != "waiting" {
		t.Fatalf("bosun = %v, want it waiting for the decision", got)
	}
}

// A settlement ends the decision that was made, not the next one of its kind.
func TestTenantErasureSettlementDoesNotCoverALaterDecision_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	suspend := func() {
		f.exec(`UPDATE commodore.tenant_account_states SET suspended_at=NOW(),suspended_by='op',suspension_reason='abuse',suspension_revision=suspension_revision+1 WHERE tenant_id=$1`, f.tenant)
	}
	suspend()
	blockers, err := f.server.erasureBlockers(t.Context(), f.tenant)
	if err != nil || len(blockers) != 1 {
		t.Fatalf("blockers = %v, %v", blockers, err)
	}
	if _, err = f.request(func(req *commodorepb.AdminEraseTenantRequest) {
		req.Settlements = []*commodorepb.ErasureSettlement{{Blocker: blockers[0].GetName(), Reason: "case closed"}}
	}); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE commodore.tenant_account_states SET suspended_at=NULL,suspended_by=NULL,suspension_reason=NULL,suspension_revision=suspension_revision+1 WHERE tenant_id=$1`, f.tenant)
	suspend()
	if blockers, err = f.server.erasureBlockers(t.Context(), f.tenant); err != nil || len(blockers) != 1 {
		t.Fatalf("blockers = %v, %v; the new suspension was never settled", blockers, err)
	}
}
