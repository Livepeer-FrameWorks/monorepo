package federation

import (
	"context"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"

	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"google.golang.org/grpc"
)

type noopClipCreator struct{}

func (noopClipCreator) CreateClip(context.Context, *sharedpb.CreateClipRequest) (*sharedpb.CreateClipResponse, error) {
	return &sharedpb.CreateClipResponse{}, nil
}

// unknownPeers is a peer authority with no knowledge of any peer: it excludes no
// tenant and places no peer in a control cell, the state of a peer manager
// before discovery.
type unknownPeers struct{}

func (unknownPeers) GetPeerAddr(string) string              { return "" }
func (unknownPeers) PeerExcludesTenant(string, string) bool { return false }
func (unknownPeers) PeerControlCell(string) (string, bool)  { return "", false }
func (unknownPeers) PeerKnown(string) bool                  { return false }

// knownPeers is a peer authority after discovery: the listed clusters are
// peers, in the given control cells, with tenant scope not yet populated.
type knownPeers map[string]string

func (knownPeers) GetPeerAddr(string) string              { return "" }
func (knownPeers) PeerExcludesTenant(string, string) bool { return false }
func (k knownPeers) PeerControlCell(clusterID string) (string, bool) {
	cell, ok := k[clusterID]
	return cell, ok && cell != ""
}
func (k knownPeers) PeerKnown(clusterID string) bool { _, ok := k[clusterID]; return ok }

func TestHandleStreamLifecycle_RevisionFencesChannelReordering(t *testing.T) {
	cache, _ := setupTestCache(t)
	srv := NewFederationServer(FederationServerConfig{Logger: testLogger(), ClusterID: "cluster-a", Cache: cache, PeerManager: knownPeers{"authenticated-peer": ""}})
	event := func(stream string, revision int64, live bool) *foghornfederationpb.StreamLifecycleEvent {
		return &foghornfederationpb.StreamLifecycleEvent{
			InternalName: stream, TenantId: "tenant-a", ClusterId: "authenticated-peer",
			IsLive: live, SourceRevision: revision,
		}
	}

	srv.handleStreamLifecycle(context.Background(), "authenticated-peer", event("new-live", 20, true))
	srv.handleStreamLifecycle(context.Background(), "authenticated-peer", event("new-live", 19, false))
	srv.handleStreamLifecycle(context.Background(), "authenticated-peer", event("new-offline", 30, false))
	srv.handleStreamLifecycle(context.Background(), "authenticated-peer", event("new-offline", 29, true))
	mismatch := event("spoofed", 999, true)
	mismatch.ClusterId = "other-cluster"
	srv.handleStreamLifecycle(context.Background(), "authenticated-peer", mismatch)

	if live, err := cache.GetRemoteLiveStream(context.Background(), "tenant-a", "new-live"); err != nil || live == nil || live.ClusterID != "authenticated-peer" {
		t.Fatalf("stale offline removed newer live event: live=%+v err=%v", live, err)
	}
	if live, err := cache.GetRemoteLiveStream(context.Background(), "tenant-a", "new-offline"); err != nil || live != nil {
		t.Fatalf("stale live resurrected newer offline event: live=%+v err=%v", live, err)
	}
	if live, err := cache.GetRemoteLiveStream(context.Background(), "tenant-a", "spoofed"); err != nil || live != nil {
		t.Fatalf("mismatched payload identity was accepted: live=%+v err=%v", live, err)
	}
}

func TestPeerChannel_StoresIncomingPayloadsInCache(t *testing.T) {
	cache, _ := setupTestCache(t)
	// Stream-ad + playback-index now live on the unified registry.
	prior := control.StreamRegistryInstance
	registry := control.NewStreamRegistry(nil, "cluster-a", time.Minute)
	control.SetStreamRegistry(registry)
	t.Cleanup(func() { control.SetStreamRegistry(prior) })
	// Loop prevention is scoped to streams this cell knows.
	registry.UpsertLocalSource(control.StreamEntry{TenantID: "tenant-a", InternalName: "stream-rep"})
	srv := NewFederationServer(FederationServerConfig{
		Logger:                   testLogger(),
		ClusterID:                "cluster-a",
		Cache:                    cache,
		PeerManager:              knownPeers{"cluster-b": ""},
		AllowFederationMutations: true,
	})

	peerCluster := "cluster-b"
	stream := &testPeerChannelServerStream{
		ctx: federationFixtureIdentity(t, srv, peerCluster),
		messages: []*foghornfederationpb.PeerMessage{
			{
				ClusterId: peerCluster,
				Payload: &foghornfederationpb.PeerMessage_EdgeTelemetry{EdgeTelemetry: &foghornfederationpb.EdgeTelemetry{
					StreamName:  "stream-1",
					NodeId:      "node-1",
					BaseUrl:     "edge-1.example.com",
					BwAvailable: 1000,
					ViewerCount: 7,
					CpuPercent:  22.0,
					RamUsed:     128,
					RamMax:      1024,
					GeoLat:      1.1,
					GeoLon:      2.2,
				}},
			},
			{
				ClusterId: peerCluster,
				Payload: &foghornfederationpb.PeerMessage_ReplicationEvent{ReplicationEvent: &foghornfederationpb.ReplicationEvent{
					StreamName: "stream-rep",
					NodeId:     "node-rep",
					BaseUrl:    "edge-2.example.com",
					DtscUrl:    "dtsc://edge-2.example.com/stream-rep",
					Available:  true,
				}},
			},
			{
				ClusterId: peerCluster,
				Payload: &foghornfederationpb.PeerMessage_ClusterSummary{ClusterSummary: &foghornfederationpb.ClusterEdgeSummary{
					Edges: []*foghornfederationpb.EdgeSnapshot{{
						NodeId:         "node-summary",
						BaseUrl:        "edge-summary.example.com",
						GeoLat:         3.3,
						GeoLon:         4.4,
						BwAvailableAvg: 2000,
						CpuPercentAvg:  20.5,
						RamUsed:        256,
						RamMax:         2048,
						TotalViewers:   10,
						Roles:          []string{"edge"},
					}},
					Timestamp: time.Now().Unix(),
				}},
			},
			{
				ClusterId: peerCluster,
				Payload: &foghornfederationpb.PeerMessage_StreamLifecycle{StreamLifecycle: &foghornfederationpb.StreamLifecycleEvent{
					InternalName:   "stream-live",
					TenantId:       "tenant-a",
					ClusterId:      peerCluster,
					IsLive:         true,
					SourceRevision: 1,
				}},
			},
			{
				ClusterId: peerCluster,
				Payload: &foghornfederationpb.PeerMessage_StreamLifecycle{StreamLifecycle: &foghornfederationpb.StreamLifecycleEvent{
					InternalName:   "stream-live",
					TenantId:       "tenant-a",
					ClusterId:      peerCluster,
					IsLive:         false,
					SourceRevision: 2,
				}},
			},
			{
				ClusterId: peerCluster,
				Payload: &foghornfederationpb.PeerMessage_StreamAd{StreamAd: &foghornfederationpb.StreamAdvertisement{
					InternalName:  "stream-ad",
					TenantId:      "tenant-a",
					PlaybackId:    "play-1",
					ControlCellId: peerCluster,
					IsLive:        true,
					Edges: []*foghornfederationpb.PeerStreamEdge{{
						NodeId:      "node-ad",
						BaseUrl:     "edge-ad.example.com",
						DtscUrl:     "dtsc://edge-ad.example.com/stream-ad",
						IsOrigin:    true,
						CpuPercent:  15.5,
						ViewerCount: 3,
						GeoLat:      5.5,
						GeoLon:      6.6,
						BufferState: "FULL",
						Playable:    true,
					}},
					Timestamp: time.Now().Unix(),
				}},
			},
			{
				ClusterId: peerCluster,
				Payload: &foghornfederationpb.PeerMessage_ArtifactAd{ArtifactAd: &foghornfederationpb.ArtifactAdvertisement{
					Artifacts: []*foghornfederationpb.ArtifactLocation{{
						ArtifactHash: "artifact-1",
						ArtifactType: "clip",
						TenantId:     "tenant-a",
						NodeId:       "node-art",
						BaseUrl:      "edge-art.example.com",
						SizeBytes:    2048,
						AccessCount:  2,
						LastAccessed: time.Now().Unix(),
						GeoLat:       7.7,
						GeoLon:       8.8,
					}},
					Timestamp: time.Now().Unix(),
				}},
			},
			{
				ClusterId: peerCluster,
				Payload: &foghornfederationpb.PeerMessage_PeerHeartbeat{PeerHeartbeat: &foghornfederationpb.PeerHeartbeat{
					ProtocolVersion:  1,
					StreamCount:      5,
					TotalBwAvailable: 9999,
					EdgeCount:        3,
					UptimeSeconds:    123,
					Capabilities:     []string{"stream_ad"},
				}},
			},
			{
				ClusterId: peerCluster,
				Payload: &foghornfederationpb.PeerMessage_CapacitySummary{CapacitySummary: &foghornfederationpb.CapacitySummary{
					AvailableBandwidth: 900,
					TotalEdges:         2,
					AvailableEdges:     1,
					TotalStorage:       10000,
					AvailableStorage:   5000,
					Timestamp:          time.Now().Unix(),
				}},
			},
		},
	}

	if err := srv.PeerChannel(stream); err != nil {
		t.Fatalf("PeerChannel returned error: %v", err)
	}

	ctx := context.Background()

	reps, err := cache.GetRemoteReplications(ctx, "stream-rep")
	if err != nil || len(reps) == 0 {
		t.Fatalf("expected replication event cached, reps=%v err=%v", reps, err)
	}

	live, err := cache.GetRemoteLiveStream(ctx, "tenant-a", "stream-live")
	if err != nil {
		t.Fatalf("GetRemoteLiveStream: %v", err)
	}
	if live != nil {
		t.Fatalf("expected stream-live to be deleted on offline event, got %+v", live)
	}

	// Stream ad + playback-id reverse index now land on the registry, not
	// the federation cache. Verify both via registry lookups.
	entry, lookupErr := registry.ResolveSourceByInternalName(ctx, "stream-ad")
	if lookupErr != nil {
		t.Fatalf("expected stream ad in registry: %v", lookupErr)
	}
	peerLoc, ok := entry.Locations[peerCluster]
	if !ok {
		t.Fatalf("expected Locations[%q], got %v", peerCluster, entry.Locations)
	}
	if len(peerLoc.EdgeCandidates) == 0 {
		t.Errorf("peer Location carried no edges: %+v", peerLoc)
	}
	if entry.PlaybackID != "play-1" {
		t.Errorf("registry PlaybackID = %q, want play-1", entry.PlaybackID)
	}
	byPlayback, lookupErr := registry.ResolveSourceByPlaybackID(ctx, "play-1")
	if lookupErr != nil || byPlayback.InternalName != "stream-ad" {
		t.Fatalf("expected playback-id resolve to stream-ad, got %q err=%v", byPlayback.InternalName, lookupErr)
	}

	artifacts, err := cache.GetRemoteArtifacts(ctx, "artifact-1")
	if err != nil || len(artifacts) == 0 {
		t.Fatalf("expected artifact ad cached, artifacts=%v err=%v", artifacts, err)
	}

}

func TestPeerChannel_HandlerNilPayloadsNoop(t *testing.T) {
	cache, _ := setupTestCache(t)
	srv := NewFederationServer(FederationServerConfig{
		Logger:                   testLogger(),
		ClusterID:                "cluster-a",
		Cache:                    cache,
		AllowFederationMutations: true,
	})

	ctx := context.Background()
	srv.handleArtifactAdvertisement(ctx, "cluster-b", nil)
	channelCell := ""
	srv.handleStreamAdvertisement(ctx, "cluster-b", nil, &channelCell)
	srv.handleStreamLifecycle(ctx, "cluster-b", nil)
	srv.handleReplicationEvent(ctx, "cluster-b", nil)
}

func TestFederationServer_DelegatesAndRegisterServices(t *testing.T) {
	srv := NewFederationServer(FederationServerConfig{
		Logger:      testLogger(),
		ClusterID:   "cluster-a",
		ClipCreator: noopClipCreator{},
	})
	if srv.clipCreator == nil {
		t.Fatal("expected clip creator to be set")
	}

	grpcServer := grpc.NewServer()
	srv.RegisterServices(grpcServer)
}
