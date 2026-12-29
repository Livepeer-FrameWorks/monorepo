package control

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

const (
	holderTenant  = "00000000-0000-4000-8000-00000000a001"
	foreignTenant = "00000000-0000-4000-8000-00000000a002"
)

// installMediaHolders registers nodes in clusters: "platform-eu" is
// platform-shared, "own" and "granted" may serve holderTenant now, "revoked"
// could before, "foreign" never could. It returns the number of access history
// reads per tenant.
func installMediaHolders(t *testing.T, nodeClusters map[string]string) map[string]int {
	t.Helper()
	sm := freshStateManager(t)
	for node, cluster := range nodeClusters {
		sm.SetNodeConnectionInfo(context.Background(), node, "n", "", cluster, nil)
	}
	stubClusterEntitlements(t, map[string][]string{holderTenant: {"own", "granted"}})
	prevConfig, prevAt, prevList := platformSharedConfig.Load(), platformSharedDerivedAt.Load(), listTenantClusterAccessFn
	t.Cleanup(func() {
		platformSharedConfig.Store(prevConfig)
		platformSharedDerivedAt.Store(prevAt)
		listTenantClusterAccessFn = prevList
	})
	platformSharedConfig.Store(&sync.Map{})
	AddPlatformSharedCluster("platform-eu")
	now := time.Now()
	platformSharedDerivedAt.Store(&now)
	reads := map[string]int{}
	listTenantClusterAccessFn = func(_ context.Context, tenantID string) (*quartermasterpb.ListTenantClusterAccessResponse, error) {
		reads[tenantID]++
		resp := &quartermasterpb.ListTenantClusterAccessResponse{}
		if tenantID == holderTenant {
			resp.Rows = []*quartermasterpb.TenantClusterAccessRow{
				{ClusterId: "own", IsActive: true, SubscriptionStatus: "active"},
				{ClusterId: "granted", IsActive: true, SubscriptionStatus: "active"},
				{ClusterId: "revoked", IsActive: false, SubscriptionStatus: "suspended"},
			}
		}
		return resp, nil
	}
	return reads
}

var holderNodes = map[string]string{
	"edge-platform": "platform-eu", "edge-own": "own", "edge-granted": "granted",
	"edge-revoked": "revoked", "edge-foreign": "foreign", "edge-unresolved": "",
}

func TestNodeMayHoldTenantMedia(t *testing.T) {
	reads := installMediaHolders(t, holderNodes)
	holders := NewTenantMediaHolders()
	for _, tc := range []struct {
		node, tenant string
		want, known  bool
	}{
		{"edge-platform", holderTenant, true, true},
		{"edge-platform", foreignTenant, true, true},
		{"edge-own", holderTenant, true, true},
		{"edge-granted", holderTenant, true, true},
		{"edge-revoked", holderTenant, true, true},
		{"edge-foreign", holderTenant, false, true},
		{"edge-own", foreignTenant, false, true},
		{"edge-unresolved", holderTenant, false, false},
		{"edge-never-seen", holderTenant, false, false},
		{"edge-own", "", false, false},
	} {
		got, err := holders.NodeMayHold(t.Context(), tc.node, tc.tenant)
		if got != tc.want || (err == nil) != tc.known {
			t.Errorf("NodeMayHold(%s, %s) = %v, %v; want %v, known=%v", tc.node, tc.tenant, got, err, tc.want, tc.known)
		}
	}
	if reads[holderTenant] != 1 || reads[foreignTenant] != 1 {
		t.Errorf("access history reads = %v, want one per tenant", reads)
	}
}

// While Quartermaster cannot answer, a node outside the tenant's clusters is
// unknown, never "holds nothing": that answer would drop a delete it may owe.
// Nodes that may serve the tenant are still known.
func TestNodeMayHoldIsUnknownWithoutQuartermaster(t *testing.T) {
	installMediaHolders(t, holderNodes)
	reads := 0
	listTenantClusterAccessFn = func(context.Context, string) (*quartermasterpb.ListTenantClusterAccessResponse, error) {
		reads++
		return nil, errors.New("quartermaster down")
	}
	holders := NewTenantMediaHolders()
	for range 3 {
		if got, err := holders.NodeMayHold(t.Context(), "edge-foreign", holderTenant); got || err == nil {
			t.Fatalf("foreign node = %v, %v; want an error", got, err)
		}
	}
	if reads != 1 {
		t.Errorf("failed history was read %d times, want 1", reads)
	}
	for _, node := range []string{"edge-platform", "edge-own"} {
		if got, err := holders.NodeMayHold(t.Context(), node, holderTenant); !got || err != nil {
			t.Errorf("%s = %v, %v; want known holder", node, got, err)
		}
	}
}

// A platform edge whose cluster is not known to be platform-shared yet must not
// be taken for a customer's edge.
func TestNodeMayHoldIsUnknownWithoutPlatformClusterList(t *testing.T) {
	installMediaHolders(t, holderNodes)
	platformSharedDerivedAt.Store(nil)
	if got, err := NewTenantMediaHolders().NodeMayHold(t.Context(), "edge-foreign", holderTenant); got || err == nil {
		t.Fatalf("NodeMayHold = %v, %v; want an error", got, err)
	}
}

// A deleted artifact's hash reaches only nodes that can hold the tenant's
// media, including those whose access has ended.
func TestSendArtifactDeleteToClusterNodesSkipsClustersThatNeverServedTheTenant(t *testing.T) {
	installMediaHolders(t, holderNodes)
	nodes := []string{"edge-platform", "edge-own", "edge-granted", "edge-revoked", "edge-foreign", "edge-unresolved"}
	rec := installFanOutSeams(t, &nodes)

	failures := SendArtifactDeleteToClusterNodes(t.Context(), NewTenantMediaHolders(), "vod", "vodhash", holderTenant, fanOutDeletedAt, nil)
	if len(failures) != 1 || failures["edge-unresolved"] == nil {
		t.Errorf("failures = %v, want only the node without a known cluster", failures)
	}
	for _, node := range nodes[:4] {
		if len(rec.vod[node]) != 1 {
			t.Errorf("%s got deletes %v, want one", node, rec.vod[node])
		}
	}
	for _, node := range nodes[4:] {
		if len(rec.vod[node]) != 0 {
			t.Errorf("%s was sent another tenant's artifact hash: %v", node, rec.vod[node])
		}
	}
}

// The replaced chapter is live, so its hash must not reach another customer's
// edge either.
func TestSendReplacedChapterToClusterNodesSkipsClustersThatNeverServedTheTenant(t *testing.T) {
	installMediaHolders(t, holderNodes)
	nodes := []string{"edge-platform", "edge-own", "edge-revoked", "edge-foreign"}
	rec := installFanOutSeams(t, &nodes)
	fanOutSendVod = func(nodeID string, req *ipcpb.VodDeleteRequest) error {
		rec.vod[nodeID] = append(rec.vod[nodeID], req.GetVodHash())
		return nil
	}
	if failures := SendReplacedChapterToClusterNodes(t.Context(), "chapterhash", holderTenant, "edge-own", 8192, ""); len(failures) != 0 {
		t.Fatalf("failures = %v", failures)
	}
	if len(rec.vod["edge-platform"]) != 1 || len(rec.vod["edge-revoked"]) != 1 {
		t.Errorf("deletes = %v, want the platform and formerly entitled edges told", rec.vod)
	}
	if len(rec.vod["edge-own"]) != 0 || len(rec.vod["edge-foreign"]) != 0 {
		t.Errorf("deletes = %v, want the new version's node and the foreign edge left alone", rec.vod)
	}
}

// A node whose inventory lists the chapter holds it, whatever the tenant's
// access history says or whether it can be read: the drop goes to it.
func TestSendReplacedChapterToClusterNodesTellsEveryNodeThatReportsACopy(t *testing.T) {
	installMediaHolders(t, holderNodes)
	listTenantClusterAccessFn = func(context.Context, string) (*quartermasterpb.ListTenantClusterAccessResponse, error) {
		return nil, errors.New("rpc error: code = PermissionDenied")
	}
	state.DefaultManager().AddNodeArtifact("edge-revoked", &ipcpb.StoredArtifact{ClipHash: "chapterhash", SizeBytes: 4096,
		ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD})
	nodes := []string{"edge-revoked", "edge-foreign"}
	rec := installFanOutSeams(t, &nodes)
	failures := SendReplacedChapterToClusterNodes(t.Context(), "chapterhash", holderTenant, "", 8192, "")
	if len(rec.vod["edge-revoked"]) != 1 {
		t.Fatalf("deletes = %v, failures = %v: the node that reports a copy was not told to drop it", rec.vod, failures)
	}
	if _, ok := failures["edge-revoked"]; ok {
		t.Errorf("failures = %v, want none for the node that reports a copy", failures)
	}
}
