package triggers

import (
	"context"
	"errors"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// A queued import starts unless the account is known to be unverified,
// suspended or closed. An account whose state cannot be read was admitted when
// it asked for the import.
func TestTenantMayImport(t *testing.T) {
	account := func(change func(*quartermasterpb.ValidateTenantResponse)) trustTenantAdmission {
		resp := &quartermasterpb.ValidateTenantResponse{Valid: true, IsActive: true, BillingModel: "prepaid"}
		change(resp)
		return trustTenantAdmission{response: resp}
	}
	for _, tc := range []struct {
		name  string
		admit trustTenantAdmission
		want  bool
	}{
		{"verified", account(func(*quartermasterpb.ValidateTenantResponse) {}), true},
		{"unverified", account(func(r *quartermasterpb.ValidateTenantResponse) { r.AccountUnverified = true }), false},
		{"suspended", account(func(r *quartermasterpb.ValidateTenantResponse) { r.IsSuspended = true }), false},
		{"closed", account(func(r *quartermasterpb.ValidateTenantResponse) { r.IsActive = false }), false},
		{"negative balance", account(func(r *quartermasterpb.ValidateTenantResponse) { r.IsBalanceNegative = true }), true},
		{"unreadable", trustTenantAdmission{err: errors.New("quartermaster down")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewProcessor(logging.NewLogger(), nil, nil, nil, nil)
			p.tenantAdmission = tc.admit
			if got := p.TenantMayImport(context.Background(), "tenant-1"); got != tc.want {
				t.Fatalf("may import = %v, want %v", got, tc.want)
			}
		})
	}
}
