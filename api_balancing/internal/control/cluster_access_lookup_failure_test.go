package control

import (
	"context"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func resetEntitlementLookupLog(t *testing.T) {
	t.Helper()
	entitlementLookupLogged.mu.Lock()
	clear(entitlementLookupLogged.last)
	entitlementLookupLogged.mu.Unlock()
	t.Cleanup(func() {
		entitlementLookupLogged.mu.Lock()
		clear(entitlementLookupLogged.last)
		entitlementLookupLogged.mu.Unlock()
	})
}

// A failed Quartermaster read fails the gate closed exactly like a cluster the
// tenant is not entitled to, so it must leave a warn line naming the tenant,
// the cluster and the gRPC code, once per tenant per interval.
func TestEntitlementLookupFailureIsLoggedPerTenantRateLimited(t *testing.T) {
	ensureRegistry(t)
	logger, hook := logrustest.NewNullLogger()
	registry.log = logger
	resetEntitlementLookupLog(t)
	prev := tenantStorageRoutingFn
	t.Cleanup(func() { tenantStorageRoutingFn = prev })
	tenantStorageRoutingFn = func(context.Context, string) (tenantStorageRouting, bool, error) {
		return tenantStorageRouting{}, false, status.Error(codes.DeadlineExceeded, "quartermaster slow")
	}

	for _, tenant := range []string{"tenant-a", "tenant-a", "tenant-b"} {
		freshClusterAccessCache(t)
		if ClusterAccessibleForTenant("cluster-x", tenant) {
			t.Fatal("failed entitlement lookup granted access")
		}
	}
	var warned []*logrus.Entry
	for _, entry := range hook.AllEntries() {
		if entry.Level == logrus.WarnLevel {
			warned = append(warned, entry)
		}
	}
	if len(warned) != 2 {
		t.Fatalf("warn lines = %d, want one per tenant within the interval", len(warned))
	}
	first := warned[0]
	if first.Data["tenant_id"] != "tenant-a" || first.Data["cluster_id"] != "cluster-x" || first.Data["grpc_code"] != codes.DeadlineExceeded.String() {
		t.Fatalf("entitlement failure log lost its fields: %v", first.Data)
	}
	if !entitlementLookupLogDue("tenant-a", time.Now().Add(entitlementLookupLogInterval)) {
		t.Fatal("rate limit never re-arms for a tenant")
	}
}
