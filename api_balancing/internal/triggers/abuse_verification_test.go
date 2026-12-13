package triggers

import (
	"context"
	"errors"
	"testing"

	"frameworks/api_balancing/internal/abuse"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

type trustTenantAdmission struct {
	response *quartermasterpb.ValidateTenantResponse
	err      error
}

func (f trustTenantAdmission) ValidateTenant(context.Context, string, string) (*quartermasterpb.ValidateTenantResponse, error) {
	return f.response, f.err
}

// The abuse evaluator sees the tenant's trust level through the bound
// processor: unverified, verified, or unknown when billing cannot be read.
// Before the binding every tenant was unknown, so young_account_audience
// could not tell a verified tenant from an unverified one.
func TestAbuseVerificationFollowsTrustLevel(t *testing.T) {
	cases := []struct {
		name  string
		admit trustTenantAdmission
		want  abuse.Verification
	}{
		{"unverified", trustTenantAdmission{response: &quartermasterpb.ValidateTenantResponse{Valid: true, IsActive: true, BillingModel: "postpaid", AccountUnverified: true}}, abuse.VerificationUnverified},
		{"verified", trustTenantAdmission{response: &quartermasterpb.ValidateTenantResponse{Valid: true, IsActive: true, BillingModel: "postpaid"}}, abuse.VerificationVerified},
		{"billing unreadable", trustTenantAdmission{err: errors.New("quartermaster down")}, abuse.VerificationUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewProcessor(logging.NewLogger(), nil, nil, nil, nil)
			p.tenantAdmission = tc.admit
			directory := &abuse.DeferredVerification{}
			if got := directory.TenantVerification(context.Background(), "tenant-1"); got != abuse.VerificationUnknown {
				t.Fatalf("unbound directory = %v, want unknown", got)
			}
			directory.Bind(p)
			if got := directory.TenantVerification(context.Background(), "tenant-1"); got != tc.want {
				t.Fatalf("verification = %v, want %v", got, tc.want)
			}
		})
	}
}
