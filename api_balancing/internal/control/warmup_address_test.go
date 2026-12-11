package control

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// Foghorn itself connects to the address that a node reports. No decision
// allows one on Foghorn's host.
func TestWarmupNeverConnectsToThisHost(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer target.Close()
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeInfo("edge", target.URL, true, nil, nil, "", "", nil)
	sm.TouchNode("edge", true)
	mock, _ := installUpdateWarmupDoubles(t)
	mock.ExpectQuery("GetNodeComponentVersion").WillReturnRows(sqlmock.NewRows([]string{"current_version"}).AddRow("v2"))
	if ready, reason := nodeWarmupReady("edge", "attempt-1", "rc:v2", map[string]string{"mist": "v2"}, time.Now().Add(-time.Minute)); ready || hits.Load() != 0 {
		t.Fatalf("ready = %v (%s) after %d requests, want not ready and none", ready, reason, hits.Load())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestWarmupPrivateAddressesNeedTheSameOwner(t *testing.T) {
	cluster := func(id, owner, class string, official bool) *quartermasterpb.InfrastructureCluster {
		return &quartermasterpb.InfrastructureCluster{ClusterId: id, OwnerTenantId: &owner, ClusterClass: class, IsPlatformOfficial: official, IsActive: true}
	}
	const platform = "platform_official"
	inactive := cluster("edge", "", platform, true)
	inactive.IsActive = false
	for name, test := range map[string]struct {
		listed []*quartermasterpb.InfrastructureCluster
		asked  map[string]*quartermasterpb.InfrastructureCluster
		want   bool
	}{
		"both listed": {
			listed: []*quartermasterpb.InfrastructureCluster{cluster("own", "", platform, true), cluster("edge", "", platform, true)}, want: true},
		"customer's edge": {
			listed: []*quartermasterpb.InfrastructureCluster{cluster("own", "", platform, true)},
			asked:  map[string]*quartermasterpb.InfrastructureCluster{"edge": cluster("edge", "customer", "tenant_private", false)}},
		"same owner, no list": {
			asked: map[string]*quartermasterpb.InfrastructureCluster{
				"own": cluster("own", "owner", "tenant_private", false), "edge": cluster("edge", "owner", "tenant_private", false)}, want: true},
		"platform, no list": {
			asked: map[string]*quartermasterpb.InfrastructureCluster{
				"own": cluster("own", "", platform, true), "edge": cluster("edge", "", platform, true)}, want: true},
		"inactive": {
			asked: map[string]*quartermasterpb.InfrastructureCluster{"own": cluster("own", "", platform, true), "edge": inactive}},
		"not on the fresh list": {
			listed: []*quartermasterpb.InfrastructureCluster{cluster("own", "", platform, true)},
			asked:  map[string]*quartermasterpb.InfrastructureCluster{"edge": cluster("edge", "", platform, true)}},
		"listed under another class": {
			listed: []*quartermasterpb.InfrastructureCluster{cluster("own", "", platform, true), cluster("edge", "", "tenant_private", true)}},
		"unavailable": {},
	} {
		t.Run(name, func(t *testing.T) {
			previousID, previousGet, previousList := localClusterID, getClusterFn, relayOfficial.Load()
			t.Cleanup(func() {
				localClusterID, getClusterFn = previousID, previousGet
				relayOfficial.Store(previousList)
			})
			localClusterID = "own"
			relayOfficial.Store(nil)
			if test.listed != nil {
				storeRelayOfficialClusters(test.listed)
			}
			getClusterFn = func(_ context.Context, id string) (*quartermasterpb.InfrastructureCluster, error) {
				if found := test.asked[id]; found != nil {
					return found, nil
				}
				return nil, errors.New("unavailable")
			}
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			sm.SetNodeConnectionInfo(t.Context(), "node", "", "", "edge", nil)
			var got bool
			t.Cleanup(SetupTestWarmupProbe(func(_ *http.Request, privateAllowed bool) (*http.Response, error) {
				got = privateAllowed
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			}))
			if err := probeWarmupEndpoint("node", "https://edge.example/view"); err != nil || got != test.want {
				t.Fatalf("private allowed = %v (%v), want %v", got, err, test.want)
			}
		})
	}
}
