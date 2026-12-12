package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"
)

func TestGetStreamSourceDoesNotPromoteReplicaThroughBufferFallback(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	previousDB := db
	db = nil
	t.Cleanup(func() { db = previousDB })
	sm.SetNodeInfo("edge", "http://edge:8080", true, nil, nil, "", "", nil)
	if err := sm.UpdateStreamFromBuffer("live+stream", "stream", "edge", "tenant", "FULL", ""); err != nil {
		t.Fatal(err)
	}
	sm.UpdateNodeStats("stream", "edge", 1, 0, 0, 0, true)
	if node, _, ok := GetStreamSource("stream"); ok {
		t.Fatalf("replica selected as recording source: %s", node)
	}
	sm.UpdateNodeStats("stream", "edge", 0, 0, 0, 0, false)
	if node, _, ok := GetStreamSource("stream"); !ok || node != "edge" {
		t.Fatalf("early buffer source rejected: node=%s ok=%v", node, ok)
	}
	sm.UpdateNodeStats("stream", "edge", 1, 0, 0, 0, false)
	if node, _, ok := GetStreamSource("stream"); !ok || node != "edge" {
		t.Fatalf("real source rejected: node=%s ok=%v", node, ok)
	}
}

// Every node reports the streams it holds by bare internal name, so a node in
// another tenant's self-hosted cluster can claim a fresher input for a victim's
// stream. A DVR start picks its recording source from these reports; it must
// only pick a node in a cluster the stream's tenant may run on.
func TestGetStreamSourceForTenantIgnoresNodesOutsideTenantClusters(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	previousDB := db
	db = nil
	t.Cleanup(func() { db = previousDB })
	stubClusterEntitlements(t, map[string][]string{"tenant": {"tenant-cluster"}})

	sm.SetNodeConnectionInfo(t.Context(), "foreign-edge", "http://foreign:8080", "", "other-tenant-private", nil)
	sm.SetNodeInfo("foreign-edge", "http://foreign:8080", true, nil, nil, "", "", nil)
	if err := sm.UpdateStreamFromBuffer("live+stream", "stream", "foreign-edge", "", "FULL", ""); err != nil {
		t.Fatal(err)
	}
	sm.UpdateNodeStats("stream", "foreign-edge", 1, 0, 0, 0, false)
	if node, _, ok := GetStreamSourceForTenant("tenant", "stream"); ok {
		t.Fatalf("node outside the tenant's clusters chosen as source: %q", node)
	}

	sm.SetNodeConnectionInfo(t.Context(), "publisher-edge", "http://publisher:8080", "", "tenant-cluster", nil)
	sm.SetNodeInfo("publisher-edge", "http://publisher:8080", true, nil, nil, "", "", nil)
	if err := sm.UpdateStreamFromBuffer("live+stream", "stream", "publisher-edge", "tenant", "FULL", ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	sm.UpdateNodeStats("stream", "publisher-edge", 1, 0, 0, 0, false)
	time.Sleep(2 * time.Millisecond)
	sm.UpdateNodeStats("stream", "foreign-edge", 1, 0, 0, 0, false)
	if node, _, ok := GetStreamSourceForTenant("tenant", "stream"); !ok || node != "publisher-edge" {
		t.Fatalf("source = %q (ok=%v), want the publisher in the tenant's cluster", node, ok)
	}
}

// A DVR start that finds no source answers its caller with a sanitized
// Unavailable, so the log line is the only place that says which gate refused
// each node. A failed entitlement lookup and a cluster outside the tenant's set
// must read differently there.
func TestDescribeStreamSourceCandidatesNamesTheRefusingGate(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	previousDB := db
	db = nil
	t.Cleanup(func() { db = previousDB })
	stubClusterEntitlements(t, map[string][]string{"tenant": {"tenant-cluster"}})

	sm.SetNodeConnectionInfo(t.Context(), "publisher-edge", "http://publisher:8080", "", "tenant-cluster", nil)
	sm.SetNodeInfo("publisher-edge", "http://publisher:8080", true, nil, nil, "", "", nil)
	if err := sm.UpdateStreamFromBuffer("pull+stream", "stream", "publisher-edge", "tenant", "FULL", ""); err != nil {
		t.Fatal(err)
	}
	sm.UpdateNodeStats("stream", "publisher-edge", 1, 1, 0, 0, true)
	sm.SetNodeConnectionInfo(t.Context(), "foreign-edge", "http://foreign:8080", "", "other-cluster", nil)
	sm.SetNodeInfo("foreign-edge", "http://foreign:8080", true, nil, nil, "", "", nil)
	sm.UpdateNodeStats("stream", "foreign-edge", 1, 1, 0, 0, false)

	got := strings.Join(DescribeStreamSourceCandidates("tenant", "stream"), "\n")
	for _, want := range []string{
		"state foreign-edge inputs=1 replicated=false status=live runtime= entitlement=not_entitled cluster=other-cluster",
		"state publisher-edge inputs=1 replicated=true",
		"entitlement=entitled cluster=tenant-cluster",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("candidates %q lack %q", got, want)
		}
	}

	freshClusterAccessCache(t)
	tenantStorageRoutingFn = func(context.Context, string) (tenantStorageRouting, bool, error) {
		return tenantStorageRouting{}, false, nil
	}
	got = strings.Join(DescribeStreamSourceCandidates("tenant", "stream"), "\n")
	if !strings.Contains(got, "publisher-edge inputs=1 replicated=true status=live runtime= entitlement=lookup_failed cluster=tenant-cluster") {
		t.Fatalf("candidates %q do not name the failed entitlement lookup", got)
	}
}
