package control

import (
	"context"
	"testing"

	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A slow or unreachable Quartermaster says nothing about the tenant's
// entitlement. Caching it as a denial would block every DVR start and
// placement for that tenant for the negative TTL, so the next check retries.
func TestTransientEntitlementLookupFailureIsNotCachedAsDenial(t *testing.T) {
	for _, code := range []codes.Code{codes.DeadlineExceeded, codes.Unavailable, codes.Canceled, codes.ResourceExhausted, codes.Aborted} {
		t.Run(code.String(), func(t *testing.T) {
			freshClusterAccessCache(t)
			ensureRegistry(t)
			resetEntitlementLookupLog(t)
			prev := tenantStorageRoutingFn
			t.Cleanup(func() { tenantStorageRoutingFn = prev })
			calls := 0
			tenantStorageRoutingFn = func(context.Context, string) (tenantStorageRouting, bool, error) {
				calls++
				if calls == 1 {
					return tenantStorageRouting{}, false, status.Error(code, "quartermaster busy")
				}
				return tenantStorageRouting{peers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: "cluster-x"}}}, true, nil
			}
			if ClusterAccessibleForTenant("cluster-x", "tenant-a") {
				t.Fatal("failed lookup granted access")
			}
			if !ClusterAccessibleForTenant("cluster-x", "tenant-a") {
				t.Fatalf("transient %s was cached as a denial; lookups = %d", code, calls)
			}
		})
	}
}

// A definitive answer is still cached for the negative TTL, so an unknown
// tenant cannot drive one Quartermaster call per placement.
func TestDefinitiveEntitlementLookupFailureStaysNegativelyCached(t *testing.T) {
	freshClusterAccessCache(t)
	ensureRegistry(t)
	resetEntitlementLookupLog(t)
	prev := tenantStorageRoutingFn
	t.Cleanup(func() { tenantStorageRoutingFn = prev })
	calls := 0
	tenantStorageRoutingFn = func(context.Context, string) (tenantStorageRouting, bool, error) {
		calls++
		return tenantStorageRouting{}, false, status.Error(codes.NotFound, "tenant not found")
	}
	for range 3 {
		if ClusterAccessibleForTenant("cluster-x", "tenant-gone") {
			t.Fatal("unknown tenant granted access")
		}
	}
	if calls != 1 {
		t.Fatalf("definitive denial reloaded %d times, want one cached lookup", calls)
	}
}
