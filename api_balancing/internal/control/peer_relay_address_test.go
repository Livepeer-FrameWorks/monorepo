package control

import (
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
)

// A Helmsman that cannot check addresses gets no peer that is limited to
// public ones. Until storage has a copy, the artifact then has no source there.
func TestPeerRelayDecision(t *testing.T) {
	const old, current = 15, 16
	for name, test := range map[string]struct {
		owner    string
		protocol int32
		peer     bool
		allowed  bool
	}{
		"same owner":                    {"owner", current, true, true},
		"same owner, old Helmsman":      {"owner", old, true, true},
		"different owner":               {"other", current, true, false},
		"different owner, old Helmsman": {"other", old, false, false},
		"unknown owner":                 {"", current, true, false},
		"unknown owner, old Helmsman":   {"", old, false, false},
	} {
		setup := func(t *testing.T) sqlmock.Sqlmock {
			mock, _, _ := setupArtifactTestDeps(t)
			sm := freshStateManager(t)
			t.Cleanup(sm.Shutdown)
			sm.SetNodeConnectionInfo(t.Context(), "requester", "", "", "dest-cluster", nil)
			sm.SetNodeConnectionInfo(t.Context(), "origin", "", "", "source-cluster", nil)
			t.Cleanup(SetupTestClusterEntitlements(map[string][]string{"tenant": {"source-cluster", "dest-cluster"}}))
			t.Cleanup(SetupTestRegistry("requester", &dvrSourceStream{}, test.protocol))
			t.Cleanup(SetupTestRelayAddresses(func(string) *mediaauthoritypb.TenantAuthority {
				return &mediaauthoritypb.TenantAuthority{EffectiveClusterGrants: []*mediaauthoritypb.TenantClusterGrant{
					relayTestGrant("source-cluster", test.owner, "tenant_private", "there"),
					relayTestGrant("another-of-there", "someone", "tenant_private", "there"),
					relayTestGrant("dest-cluster", "owner", "tenant_private", "here"),
				}}
			}, nil))
			return mock
		}
		check := func(t *testing.T, resp *ipcpb.RelayResolveResponse, allowed bool) {
			t.Helper()
			if got := resp.GetPeerRelayUrl() != ""; got != test.peer {
				t.Fatalf("peer = %q, want one: %v", resp.GetPeerRelayUrl(), test.peer)
			}
			if !test.peer {
				if resp.GetPeerRelayDtshUrl() != "" || resp.GetPeerRelayGrantId() != "" || resp.GetState() == ipcpb.AssetState_ASSET_STATE_PLAYABLE {
					t.Fatalf("answer without a peer = %v", resp)
				}
				return
			}
			if resp.GetPeerRelayPrivateAllowed() != allowed {
				t.Fatalf("private allowed = %v, want %v", resp.GetPeerRelayPrivateAllowed(), allowed)
			}
		}
		t.Run("same cell, "+name, func(t *testing.T) {
			mock := setup(t)
			mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("h", "requester").
				WillReturnRows(sqlmock.NewRows([]string{"node_id", "base_url"}).AddRow("origin", "https://10.1.2.3/view"))
			mock.ExpectQuery(`FROM foghorn.node_config_seeds`).WithArgs("origin").WillReturnError(sql.ErrNoRows)
			resp := &ipcpb.RelayResolveResponse{}
			fillPeerRelayFromLocalOrigin(t.Context(), &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod", Ext: ".mp4"}, resp,
				"requester", "tenant", sql.NullInt64{}, sql.NullString{}, sql.NullString{}, logging.NewLogger())
			check(t, resp, test.allowed)
		})
		for responder, trusted := range map[string]bool{"there": true, "another-of-there": true, "elsewhere": false} {
			for _, named := range []bool{true, false} {
				// Only a cell that owns the cluster it names can allow anything.
				allowed := test.allowed && trusted && named
				if !allowed && test.allowed && test.protocol == old {
					continue
				}
				t.Run("cell "+responder+", "+name, func(t *testing.T) {
					mock := setup(t)
					mock.MatchExpectationsInOrder(false)
					mock.ExpectQuery(`FROM foghorn.node_outputs`).WillReturnError(sql.ErrNoRows)
					mock.ExpectQuery(`FROM foghorn.node_config_seeds`).WillReturnError(sql.ErrNoRows)
					previous := crossClusterDeps
					t.Cleanup(func() { SetCrossClusterArtifactDeps(previous) })
					answer := &foghornfederationpb.PrepareArtifactResponse{
						Ready: true, Format: "mp4", PeerRelayUrl: "https://10.1.2.3/h.mp4", PeerRelayDtshUrl: "https://10.1.2.3/h.mp4.dtsh", PeerRelayGrantId: "grant",
					}
					if named {
						answer.PeerRelaySourceClusterId = "source-cluster"
					}
					SetCrossClusterArtifactDeps(makeCCDeps(&fakeCrossClusterFedClient{responses: []*foghornfederationpb.PrepareArtifactResponse{answer}},
						map[string]string{responder: "foghorn:18019"}))
					resp := &ipcpb.RelayResolveResponse{}
					fillCrossClusterArtifact(t.Context(), &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod", Ext: ".mp4"}, resp,
						logging.NewLogger(), "requester", responder, "tenant", "vod", nil)
					check(t, resp, allowed)
				})
			}
		}
	}
}
