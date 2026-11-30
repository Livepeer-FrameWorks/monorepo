package control

import (
	"testing"
	"time"

	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ClusterAllowsPrivatePulls fails closed: a missing cluster, tenant, peer or
// current access reports no private-pull capability.
func TestClusterAllowsPrivatePulls(t *testing.T) {
	peer := func(id, owner, class string, flag bool) *clusterpeerpb.TenantClusterPeer {
		return &clusterpeerpb.TenantClusterPeer{ClusterId: id, OwnerTenantId: owner, ClusterClass: class,
			AllowPrivatePullSources: flag, AccessActive: true, SubscriptionStatus: "active"}
	}
	expired := peer("expired", "tenant-a", "tenant_private", true)
	expired.AccessExpiresAt = timestamppb.New(time.Now().Add(-time.Second))
	inactive := peer("inactive", "tenant-a", "tenant_private", true)
	inactive.AccessActive = false
	pending := peer("pending", "tenant-a", "tenant_private", true)
	pending.SubscriptionStatus = "pending_approval"
	peers := []*clusterpeerpb.TenantClusterPeer{
		peer("own", "Tenant-A", "tenant_private", true),
		peer("own-unflagged", "tenant-a", "tenant_private", false),
		peer("shared", "tenant-b", "tenant_private", true),
		peer("platform", "system", "platform_official", true),
		peer("ownerless", "", "tenant_private", true),
		expired, inactive, pending,
	}
	for _, tc := range []struct {
		tenant, cluster string
		want            bool
	}{
		{"tenant-a", "own", true},
		{"tenant-a", "own-unflagged", false},
		{"tenant-a", "shared", true},
		{"tenant-a", "platform", false},
		{"system", "platform", true},
		{"tenant-a", "ownerless", false},
		{"tenant-a", "expired", false},
		{"tenant-a", "inactive", false},
		{"tenant-a", "pending", false},
		{"tenant-a", "unknown", false},
		{"tenant-a", "", false},
		{"", "own", false},
	} {
		if got := ClusterAllowsPrivatePulls(peers, tc.tenant, tc.cluster); got != tc.want {
			t.Errorf("tenant %q on cluster %q = %v, want %v", tc.tenant, tc.cluster, got, tc.want)
		}
	}
	if ClusterAllowsPrivatePulls(nil, "tenant-a", "own") {
		t.Fatal("no peers must fail closed")
	}
}
