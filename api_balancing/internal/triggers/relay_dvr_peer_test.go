package triggers

import (
	"context"
	"testing"
	"time"

	"frameworks/api_balancing/internal/appconfig"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/federation"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

type recordingPeerCell struct{ answer string }

func (c recordingPeerCell) NotifyOriginPull(_ context.Context, _, _ string, req *foghornfederationpb.OriginPullNotification) (*foghornfederationpb.OriginPullAck, error) {
	ack := &foghornfederationpb.OriginPullAck{
		Accepted: true, DtscUrl: c.answer, AttemptId: req.GetAttemptId(), SourceNodeId: req.GetSourceNodeId(),
		TenantId: req.GetTenantId(), DestClusterId: req.GetDestClusterId(), DestNodeId: req.GetDestNodeId(),
	}
	if req.GetSourceClusterId() != "" {
		ack.SourceCellId, ack.SourceClusterId = req.GetSourceCellId(), req.GetSourceClusterId()
	}
	return ack, nil
}

func (recordingPeerCell) GetPeerAddr(string) string { return "peer.example:18019" }

// An older cell does not name the recorder's cluster. The cluster of the same
// node's edge is used then, but never the cluster of another edge.
func TestRecordingFromAnotherCellChecksAddress(t *testing.T) {
	useFoghornConfig(t, &appconfig.Foghorn{BalancerCapabilitySecret: "dvr-source-test-secret"})
	for name, test := range map[string]struct {
		owner, cluster, edge string
		want                 bool
	}{
		"same owner":                      {"owner", "media-origin", "", true},
		"different owner":                 {"other", "media-origin", "", false},
		"unknown owner":                   {"", "media-origin", "", false},
		"older cell, the recorder's edge": {"owner", "", "recorder", true},
		"older cell, another edge":        {"owner", "", "another", false},
	} {
		t.Run(name, func(t *testing.T) {
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			sm.SetNodeConnectionInfo(t.Context(), "viewer-edge", "viewer.example", "", "cluster-local", nil)
			previous := control.StreamRegistryInstance
			registry := control.NewStreamRegistry(nil, "cluster-local", time.Minute)
			control.SetStreamRegistry(registry)
			t.Cleanup(func() { control.SetStreamRegistry(previous) })
			location := control.Location{IsLiveNow: true, RecordingNodeID: "recorder", RecordingClusterID: test.cluster, AdTimestamp: time.Now().Unix()}
			if test.edge != "" {
				location.EdgeCandidates = []control.EdgeCandidate{{NodeID: test.edge, ClusterID: "media-origin"}}
			}
			registry.UpsertFederatedSource("cluster-origin", control.StreamEntry{TenantID: "tenant", InternalName: "show"}, location)
			redis := goredis.NewClient(&goredis.Options{Addr: miniredis.RunT(t).Addr()})
			t.Cleanup(func() { _ = redis.Close() })
			peer := recordingPeerCell{"dtsc://10.1.2.3:4200/dvr+recording"}
			federation.SetDefaultArrangeDeps(&federation.ArrangeOriginPullDeps{
				Cache: federation.NewRemoteEdgeCache(redis, "cluster-local", logging.NewLogger()), Registry: registry,
				PeerResolver: peer, FedClient: peer, InstanceID: "test", Logger: logging.NewLogger(), Now: time.Now,
			})
			t.Cleanup(func() { federation.SetDefaultArrangeDeps(nil) })
			t.Cleanup(control.SetupTestRelayAddresses(relayTestAuthority(test.owner, "owner"), relayTestLookup()))
			got, ok := newTestProcessor(t).tryArrangeDVRCrossCluster(t.Context(), "dvr+recording", &control.DVRArtifactDispatch{
				TenantID: "tenant", InternalName: "recording", StreamInternalName: "show",
				ClusterPeers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: "media-origin"}, {ClusterId: "cluster-origin"}},
			}, "viewer-edge")
			if ok != test.want || (got != "") != test.want {
				t.Fatalf("source = %q, want one: %v", control.SourcePullBaseURL(got), test.want)
			}
			if pull, found := registry.InboundPullForNode("dvr+recording", "viewer-edge"); !found {
				t.Fatalf("no pull was arranged, so no address was decided about: %+v", pull)
			}
		})
	}
}
