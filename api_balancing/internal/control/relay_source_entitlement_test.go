package control

import (
	"context"
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// registerNodesOnClusters gives each node its registered cluster, makes
// "platform-eu" a platform-shared cluster and grants each tenant its clusters.
func registerNodesOnClusters(t *testing.T, clusterByNode map[string]string, grants map[string][]string) {
	t.Helper()
	sm := freshStateManager(t)
	for nodeID, clusterID := range clusterByNode {
		sm.SetNodeConnectionInfo(t.Context(), nodeID, "", "", clusterID, nil)
	}
	AddPlatformSharedCluster("platform-eu")
	stubClusterEntitlements(t, grants)
}

// registerPlatformNodes puts nodes on a platform-shared cluster, whose reports
// may place every tenant's artifacts.
func registerPlatformNodes(t *testing.T, nodeIDs ...string) {
	t.Helper()
	AddPlatformSharedCluster("platform-eu")
	for _, nodeID := range nodeIDs {
		state.DefaultManager().SetNodeConnectionInfo(t.Context(), nodeID, "", "", "platform-eu", nil)
	}
}

// The node of tenant A is never the peer that another node reads tenant B's
// artifact from, whichever node reads and however recent its row is.
func TestPeerRelaySourceMustBeEntitledToTheArtifactsTenant(t *testing.T) {
	nodes := map[string]string{
		"hostile-a": "cluster-a", "private-b": "cluster-b", "platform-1": "platform-eu", "platform-2": "platform-eu", "no-cluster": "",
	}
	grants := map[string][]string{
		"tenant-a": {"cluster-a"},
		"tenant-b": {"cluster-b"},
		// tenant-c was invited to tenant A's cluster.
		"tenant-c": {"cluster-a"},
	}
	for _, tc := range []struct {
		name, tenant, requester string
		origins                 []string
		want                    string
	}{
		{name: "hostile node alone, platform reader", tenant: "tenant-b", requester: "platform-1", origins: []string{"hostile-a"}},
		{name: "hostile node alone, tenant B's reader", tenant: "tenant-b", requester: "private-b", origins: []string{"hostile-a"}},
		{name: "hostile node reported last, real origin follows", tenant: "tenant-b", requester: "platform-1", origins: []string{"hostile-a", "platform-2"}, want: "platform-2"},
		{name: "node without a cluster", tenant: "tenant-b", requester: "platform-1", origins: []string{"no-cluster"}},
		{name: "tenant's own node", tenant: "tenant-b", requester: "platform-1", origins: []string{"private-b"}, want: "private-b"},
		{name: "invited tenant's artifact on the inviting cluster", tenant: "tenant-c", requester: "platform-1", origins: []string{"hostile-a"}, want: "hostile-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock, _, _ := setupArtifactTestDeps(t)
			t.Cleanup(SetupTestRegistry(tc.requester, &dvrSourceStream{}, NodeFetchPolicyProtocolMin))
			registerNodesOnClusters(t, nodes, grants)
			rows := sqlmock.NewRows([]string{"node_id", "base_url"})
			for _, origin := range tc.origins {
				rows.AddRow(origin, "https://"+origin+".example.com/view")
			}
			mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("h", tc.requester).WillReturnRows(rows)
			mock.ExpectQuery(`FROM foghorn.node_config_seeds`).WillReturnError(sql.ErrNoRows)

			resp := &ipcpb.RelayResolveResponse{}
			req := &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod", Ext: ".mp4"}
			ok := fillPeerRelayFromLocalOrigin(context.Background(), req, resp, tc.requester, tc.tenant, sql.NullInt64{}, sql.NullString{}, sql.NullString{}, logging.NewLogger())
			want := ""
			if tc.want != "" {
				want = "https://" + tc.want + ".example.com/internal/artifact/vod/h.mp4"
			}
			if ok != (want != "") || resp.GetPeerRelayUrl() != want {
				t.Fatalf("peer relay = %v %q, want %q", ok, resp.GetPeerRelayUrl(), want)
			}
			if want == "" && resp.GetPeerRelayGrantId() != "" {
				t.Fatal("a refused source still received a grant")
			}
		})
	}
}

// A report from a node of tenant A cannot place tenant B's artifact there. It
// changes nothing about copies the node already had, or about artifacts of
// tenants that may use its cluster.
func TestInventoryReportPlacesOnlyArtifactsOfEntitledTenants(t *testing.T) {
	for _, tc := range []struct {
		name, cluster string
		grants        map[string][]string
		prior         []priorCopy
		placed        bool
	}{
		{name: "tenant A's node", cluster: "cluster-a", grants: map[string][]string{mockTenantUUID: {"cluster-b"}}},
		{name: "node without a cluster", cluster: "", grants: map[string][]string{mockTenantUUID: {"cluster-b"}}},
		{name: "invited tenant", cluster: "cluster-a", grants: map[string][]string{mockTenantUUID: {"cluster-a"}}, placed: true},
		{name: "platform node", cluster: "platform-eu", placed: true},
		{name: "copy the node already had", cluster: "cluster-a", prior: []priorCopy{{hash: "hash-1", role: "cache", orphaned: true}}, placed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, mock := setupRepoTest(t)
			registerNodesOnClusters(t, map[string]string{"node-1": tc.cluster}, tc.grants)

			if tc.cluster != "platform-eu" {
				mock.ExpectQuery("SELECT artifact_hash, tenant_id::text AS tenant_id FROM foghorn.artifacts").
					WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "tenant_id"}).AddRow("hash-1", mockTenantUUID))
			}
			mock.ExpectBegin()
			expectUnchangedCopyRefresh(mock)
			expectReportedParents(mock, "hash-1")
			expectReportedPriorCopies(mock, tc.prior...)
			if tc.placed {
				expectReportedUpsert(mock, "hash-1")
				expectNodeCopyEmit(mock, "hash-1", 1)
			}
			mock.ExpectQuery("UPDATE foghorn.artifact_nodes.*SET is_orphaned = true.*RETURNING artifact_hash, role").
				WithArgs("node-1").
				WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "role"}))
			mock.ExpectCommit()
			if tc.placed {
				expectReportStats(mock)
			}

			result, err := repo.WriteNodeInventory(context.Background(), "node-1", []state.ArtifactRecord{{ArtifactHash: "hash-1", FilePath: "/d/hash-1.mp4", SizeBytes: 1}})
			if err != nil {
				t.Fatal(err)
			}
			if placed := result.Present == 1 && len(result.Missing) == 0; placed != tc.placed {
				t.Fatalf("write result = %+v, want placed = %v", result, tc.placed)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
