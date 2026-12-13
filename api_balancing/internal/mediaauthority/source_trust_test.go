package mediaauthority

import (
	"testing"

	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
)

// A cell fetches no pull source for an unverified account, even when its
// signed authority is otherwise active and allowed.
func TestSourceDecisionHoldsUnverifiedAccountPullSource(t *testing.T) {
	snapshot := func(unverified bool) SourceSnapshot {
		return SourceSnapshot{
			Object: MediaObjectSnapshot{Authority: &mediaauthoritypb.MediaObjectAuthority{Lifecycle: mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE}},
			Tenant: TenantSnapshot{Authority: &mediaauthoritypb.TenantAuthority{
				Lifecycle:         mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE,
				BillingDecision:   mediaauthoritypb.TenantBillingDecision_TENANT_BILLING_DECISION_ALLOW,
				AccountUnverified: unverified,
			}},
			Secret: &mediaauthoritypb.LiveStreamSecret{SourceEnabled: true, SourceUri: "rtmp://source.example.com/live/a"},
		}
	}
	if !SourceDecisionAllows(snapshot(false)) {
		t.Fatal("a verified account's pull source was held")
	}
	if SourceDecisionAllows(snapshot(true)) {
		t.Fatal("an unverified account's pull source was allowed")
	}
}
