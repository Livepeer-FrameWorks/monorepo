package triggers

import (
	"context"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"
)

// Any edge can ask for any stream's grant by internal name. The grant carries
// the tenant's playback policy and subscribes the edge to its updates, so an
// edge in a cluster the tenant does not use, such as another tenant's
// self-hosted private cluster in the same cell, gets nothing. An edge in the
// tenant's own cluster still gets the grant.
func TestPlaybackGrantForStreamRefusesEdgeOutsideTenantClusters(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeConnectionInfo(context.Background(), "foreign-edge", "foreign-edge:18090", "", "other-tenant-private", nil)
	sm.SetNodeConnectionInfo(context.Background(), "tenant-edge", "tenant-edge:18090", "", "cluster-a", nil)

	for _, c := range []struct {
		node    string
		granted bool
	}{{"foreign-edge", false}, {"tenant-edge", true}} {
		t.Run(c.node, func(t *testing.T) {
			p, mock, closeDB, tenantBytes, objectBytes := localAuthorityFixture(t)
			defer closeDB()
			until := time.Now().Add(time.Hour)
			expectLocalPair(mock, objectBytes, tenantBytes, until, until, true)

			grant, err := p.PlaybackGrantForStream(context.Background(), c.node, "live+stream-internal")
			if c.granted && (err != nil || grant.GetTenantId() == "") {
				t.Fatalf("edge in the tenant's cluster was refused its grant: %+v, %v", grant, err)
			}
			if !c.granted && (err == nil || grant != nil) {
				t.Fatalf("edge outside the tenant's clusters received the grant: %+v", grant)
			}
		})
	}
}
