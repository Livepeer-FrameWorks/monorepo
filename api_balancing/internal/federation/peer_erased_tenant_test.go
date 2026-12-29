package federation

import (
	"context"
	"errors"
	"slices"
	"testing"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// Quartermaster names an account among a peer's shared tenants until its access
// records are erased. An account that this cell erased must not come back into
// the cell's Redis with that answer.
func TestErasedTenantLeavesThePeerSet(t *testing.T) {
	cache, _ := setupTestCache(t)
	qm := &switchableQuartermaster{}
	shared := &quartermasterpb.PeerCluster{ClusterId: "shared", SharedTenantIds: []string{"erased", "open"}, FoghornAddr: "shared:18019", ControlCellId: "cell-b"}
	only := &quartermasterpb.PeerCluster{ClusterId: "only-erased", SharedTenantIds: []string{"erased"}, FoghornAddr: "only:18019", ControlCellId: "cell-c"}
	unscoped := &quartermasterpb.PeerCluster{ClusterId: "unscoped", FoghornAddr: "unscoped:18019", ControlCellId: "cell-d"}
	qm.set(false, shared, only, unscoped)
	pm := newTestPeerManager(t, "cluster-a", cache, true)
	pm.peerDiscovery = qm
	var erased []string
	var lookupErr error
	pm.erasedTenants = func(_ context.Context, tenantIDs []string) ([]string, error) {
		if lookupErr != nil {
			return nil, lookupErr
		}
		var found []string
		for _, id := range erased {
			if slices.Contains(tenantIDs, id) {
				found = append(found, id)
			}
		}
		return found, nil
	}
	stored := func() map[string]PeerHint {
		t.Helper()
		hints, _, found, err := cache.LoadQuartermasterPeerSnapshot(t.Context())
		if err != nil || !found {
			t.Fatalf("stored peer set: found=%v err=%v", found, err)
		}
		return hints
	}

	pm.refreshPeers()
	if hints := stored(); len(hints["shared"].Tenants) != 2 || len(hints["only-erased"].Tenants) != 1 {
		t.Fatalf("peer set before the erasure = %+v", hints)
	}

	erased = []string{"erased"}
	// The second refresh cannot read the erasures: the accounts known by then stay out.
	for _, lookupErr = range []error{nil, errors.New("database unavailable")} {
		pm.refreshPeers()
		hints := stored()
		if got := hints["shared"].Tenants; !slices.Equal(got, []string{"open"}) {
			t.Errorf("lookup error %v: the shared peer keeps tenants %v, want only the open account", lookupErr, got)
		}
		if _, found := hints["only-erased"]; found || hasPeer(pm, "only-erased") {
			t.Errorf("lookup error %v: a peer that shares only the erased account is kept", lookupErr)
		}
		if _, found := hints["unscoped"]; !found || !hasPeer(pm, "unscoped") || !hasPeer(pm, "shared") {
			t.Errorf("lookup error %v: another peer was dropped: %+v", lookupErr, hints)
		}
	}
}

// A replica that has never read the erasures keeps its peers when it cannot.
func TestUnreadableErasuresKeepThePeerSet(t *testing.T) {
	cache, _ := setupTestCache(t)
	qm := &switchableQuartermaster{}
	qm.set(false, &quartermasterpb.PeerCluster{ClusterId: "shared", SharedTenantIds: []string{"open"}, FoghornAddr: "shared:18019", ControlCellId: "cell-b"})
	pm := newTestPeerManager(t, "cluster-a", cache, true)
	pm.peerDiscovery = qm
	pm.erasedTenants = func(context.Context, []string) ([]string, error) { return nil, errors.New("database unavailable") }
	pm.refreshPeers()
	if !hasPeer(pm, "shared") {
		t.Fatal("the peer was dropped because the erasures could not be read")
	}
}
