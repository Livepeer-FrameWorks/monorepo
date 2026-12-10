package federation

import (
	"context"
	"slices"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"

	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
)

// scopedPeers knows each peer's tenant scope, as the peer manager does once
// Quartermaster has listed the tenants a peer cell carries.
type scopedPeers struct {
	knownPeers
	tenants map[string][]string
}

func (s scopedPeers) PeerExcludesTenant(clusterID, tenantID string) bool {
	tenants, ok := s.tenants[clusterID]
	return ok && !slices.Contains(tenants, tenantID)
}

// A stream advertisement files a routable location, and for an unknown stream it
// creates the registry entry and its playback-ID index. A peer may therefore not
// advertise a stream for a tenant it does not carry, nor one with no tenant, just
// as it may not announce such a stream live.
func TestHandleStreamAdvertisement_RefusesTenantOutsidePeerScope(t *testing.T) {
	cache, _ := setupTestCache(t)
	srv := NewFederationServer(FederationServerConfig{
		Logger:      testLogger(),
		ClusterID:   "cluster-a",
		Cache:       cache,
		PeerManager: scopedPeers{knownPeers: knownPeers{"cluster-b": "cell-b"}, tenants: map[string][]string{"cluster-b": {"tenant-b"}}},
	})

	prev := control.StreamRegistryInstance
	control.StreamRegistryInstance = control.NewStreamRegistry(nil, "cluster-a", time.Minute)
	t.Cleanup(func() { control.StreamRegistryInstance = prev })

	advertise := func(internalName, tenantID, playbackID string) {
		channelCell := ""
		srv.handleStreamAdvertisement(context.Background(), "cluster-b", &foghornfederationpb.StreamAdvertisement{
			InternalName: internalName, TenantId: tenantID, PlaybackId: playbackID, ControlCellId: "cell-b",
			IsLive: true, Timestamp: time.Now().Unix(),
			Edges: []*foghornfederationpb.PeerStreamEdge{{NodeId: "edge-b", BaseUrl: "https://peer-edge", DtscUrl: "dtsc://peer-edge/live+x", IsOrigin: true, Playable: true}},
		}, &channelCell)
	}

	advertise("victim-stream", "tenant-victim", "victim-playback")
	advertise("unattributed-stream", "", "unattributed-playback")
	for _, name := range []string{"victim-stream", "unattributed-stream"} {
		if _, err := control.StreamRegistryInstance.ResolveSourceByInternalName(context.Background(), name); err == nil {
			t.Errorf("advertisement for %s outside the peer's tenant scope reached the registry", name)
		}
	}
	for _, playbackID := range []string{"victim-playback", "unattributed-playback"} {
		if _, err := control.StreamRegistryInstance.ResolveSourceByPlaybackID(context.Background(), playbackID); err == nil {
			t.Errorf("advertisement indexed playback ID %s for a tenant outside the peer's scope", playbackID)
		}
	}

	advertise("own-stream", "tenant-b", "own-playback")
	if _, err := control.StreamRegistryInstance.ResolveSourceByInternalName(context.Background(), "own-stream"); err != nil {
		t.Fatalf("advertisement for a tenant the peer carries was refused: %v", err)
	}
}
