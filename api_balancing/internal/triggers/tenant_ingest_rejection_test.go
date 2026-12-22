package triggers

import (
	"testing"

	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"
)

// An inactive tenant is a suspended or closed account, not a deactivated user,
// and its publisher reads the shared notice.
func TestTenantIngestRejectionNamesTheAccountState(t *testing.T) {
	const suspended = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_TENANT_SUSPENDED
	for name, tc := range map[string]struct {
		tenant  *mediaauthoritypb.TenantAuthority
		reason  commodorepb.StreamKeyRejectionReason
		message string
	}{
		"operator suspended": {&mediaauthoritypb.TenantAuthority{Lifecycle: mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_INACTIVE,
			BillingDecision: mediaauthoritypb.TenantBillingDecision_TENANT_BILLING_DECISION_INACTIVE, DecisionReason: tenantInactiveReason}, suspended, refusal.Suspended().Message},
		"billing suspended": {&mediaauthoritypb.TenantAuthority{Lifecycle: mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE,
			BillingDecision: mediaauthoritypb.TenantBillingDecision_TENANT_BILLING_DECISION_SUSPENDED, DecisionReason: "tenant_suspended"}, suspended, "tenant_suspended"},
		"ended grant": {&mediaauthoritypb.TenantAuthority{Lifecycle: mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE,
			BillingDecision: mediaauthoritypb.TenantBillingDecision_TENANT_BILLING_DECISION_PAYMENT_REQUIRED, DecisionReason: sharedauthority.ReasonOperatorGrantExpired},
			commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_GRANT_EXPIRED, sharedauthority.ReasonOperatorGrantExpired},
	} {
		if reason, message := tenantIngestRejection(tc.tenant); reason != tc.reason || message != tc.message {
			t.Errorf("%s = %s %q, want %s %q", name, reason, message, tc.reason, tc.message)
		}
	}
}
