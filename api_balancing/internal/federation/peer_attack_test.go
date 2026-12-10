package federation

import (
	"context"
	"math"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"

	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	"google.golang.org/protobuf/proto"
)

// attackPeers is the receiving cell's peer authority: the listed clusters are
// peers in the given control cells, carrying the given tenants.
type attackPeers struct {
	cells   map[string]string
	tenants map[string][]string
}

func (attackPeers) GetPeerAddr(string) string { return "" }
func (a attackPeers) PeerExcludesTenant(clusterID, tenantID string) bool {
	tenants, ok := a.tenants[clusterID]
	if !ok {
		return false
	}
	for _, t := range tenants {
		if t == tenantID {
			return false
		}
	}
	return true
}
func (a attackPeers) PeerControlCell(clusterID string) (string, bool) {
	cell, ok := a.cells[clusterID]
	return cell, ok
}
func (a attackPeers) PeerKnown(clusterID string) bool { _, ok := a.cells[clusterID]; return ok }

func attackServer(t *testing.T) (*FederationServer, *RemoteEdgeCache, *control.StreamRegistry) {
	t.Helper()
	cache, _ := setupTestCache(t)
	prior := control.StreamRegistryInstance
	registry := control.NewStreamRegistry(nil, "cluster-a", time.Minute)
	control.SetStreamRegistry(registry)
	t.Cleanup(func() { control.SetStreamRegistry(prior) })
	srv := NewFederationServer(FederationServerConfig{
		Logger:    testLogger(),
		ClusterID: "cluster-a",
		Cache:     cache,
		PeerManager: attackPeers{
			cells:   map[string]string{"peer-b": "cell-b", "peer-c": "cell-c", "media-c": "cell-c"},
			tenants: map[string][]string{"peer-b": {"tenant-a"}, "peer-c": {"tenant-a"}},
		},
		AllowFederationMutations: true,
	})
	return srv, cache, registry
}

// A live lifecycle record refuses the tenant's publisher on this cell. A
// cluster no Quartermaster or membership record names as a peer must not be
// able to create one, whatever tenant it names.
func TestAttack_UnknownPeerLifecycleCannotBlockPublisher(t *testing.T) {
	srv, cache, _ := attackServer(t)
	srv.handleStreamLifecycle(context.Background(), "intruder", &foghornfederationpb.StreamLifecycleEvent{
		InternalName: "victim-stream", TenantId: "tenant-a", ClusterId: "intruder", IsLive: true, SourceRevision: 1,
	})
	if live, err := cache.GetRemoteLiveStream(context.Background(), "tenant-a", "victim-stream"); err != nil || live != nil {
		t.Fatalf("unknown peer recorded the stream live on itself: live=%+v err=%v", live, err)
	}

	// Positive control: the same event from a known peer carrying the tenant
	// is recorded, so the refusal above is about the sender.
	srv.handleStreamLifecycle(context.Background(), "peer-b", &foghornfederationpb.StreamLifecycleEvent{
		InternalName: "victim-stream", TenantId: "tenant-a", ClusterId: "peer-b", IsLive: true, SourceRevision: 1,
	})
	if live, err := cache.GetRemoteLiveStream(context.Background(), "tenant-a", "victim-stream"); err != nil || live == nil {
		t.Fatalf("known peer's lifecycle was not recorded: live=%+v err=%v", live, err)
	}
}

// Loop prevention refuses a pull from any cluster or cell a cached replication
// event names. Each event is checked before it is cached: the sender must be a
// known peer, every name in it must be the sender's own, and the stream must be
// one this cell knows for a tenant the sender carries.
func TestAttack_ReplicationEventsAreValidatedBeforeCaching(t *testing.T) {
	server := func(t *testing.T) (*FederationServer, *RemoteEdgeCache) {
		srv, cache, registry := attackServer(t)
		registry.UpsertLocalSource(control.StreamEntry{TenantID: "tenant-a", InternalName: "stream-a"})
		registry.UpsertLocalSource(control.StreamEntry{TenantID: "tenant-z", InternalName: "stream-z"})
		return srv, cache
	}

	refused := map[string]struct {
		peer string
		ev   *foghornfederationpb.ReplicationEvent
	}{
		"unknown sender": {"intruder", &foghornfederationpb.ReplicationEvent{StreamName: "stream-a", ClusterId: "intruder", Available: true}},
		"another cell's control cell": {"peer-b", &foghornfederationpb.ReplicationEvent{
			StreamName: "stream-a", ClusterId: "peer-b", ControlCellId: "cell-c", Available: true}},
		"another cell's media cluster": {"peer-b", &foghornfederationpb.ReplicationEvent{
			StreamName: "stream-a", ClusterId: "media-c", ControlCellId: "cell-b", Available: true}},
		"this cell's own cluster": {"peer-b", &foghornfederationpb.ReplicationEvent{
			StreamName: "stream-a", ClusterId: "cluster-a", ControlCellId: "cell-b", Available: true}},
		"stream this cell does not know": {"peer-b", &foghornfederationpb.ReplicationEvent{
			StreamName: "stream-unknown", ClusterId: "peer-b", ControlCellId: "cell-b", Available: true}},
		"tenant the sender does not carry": {"peer-b", &foghornfederationpb.ReplicationEvent{
			StreamName: "stream-z", ClusterId: "peer-b", ControlCellId: "cell-b", Available: true}},
	}
	for name, tc := range refused {
		t.Run(name, func(t *testing.T) {
			srv, cache := server(t)
			srv.handleReplicationEvent(context.Background(), tc.peer, tc.ev)
			reps, err := cache.GetRemoteReplications(context.Background(), tc.ev.GetStreamName())
			if err != nil || len(reps) != 0 {
				t.Fatalf("replication event was cached: %+v err=%v", reps, err)
			}
		})
	}

	srv, cache := server(t)
	// Positive control: a known peer naming only itself and its own cell, for a
	// stream and tenant it carries, is cached; so is one naming a media cluster
	// Quartermaster places in its cell.
	srv.handleReplicationEvent(context.Background(), "peer-c", &foghornfederationpb.ReplicationEvent{
		StreamName: "stream-a", ClusterId: "media-c", ControlCellId: "cell-c", Available: true,
	})
	reps, err := cache.GetRemoteReplications(context.Background(), "stream-a")
	if err != nil || len(reps) != 1 || reps[0].ClusterID != "peer-c" || reps[0].MediaClusterID != "media-c" {
		t.Fatalf("valid replication event not cached as sent: %+v err=%v", reps, err)
	}
}

func fencedAd(cell string, epoch, revision int64, live bool) *foghornfederationpb.StreamAdvertisement {
	return &foghornfederationpb.StreamAdvertisement{
		InternalName: "contested", TenantId: "tenant-a", ControlCellId: cell, IsLive: live, Timestamp: time.Now().Unix(),
		SourceLeaseEpoch: epoch, SourceRevision: revision, SourceGeneration: "generation", SourceNodeId: "node-b",
		SourceClusterId: "peer-b", SourceActive: live,
	}
}

// One advertisement with a maximal lease epoch would outrank every later real
// one and lock the cell's real publisher out of its registry slot. Epochs past
// the bound are refused, and a held record that is already past it, or
// implausibly ahead of the owner's, yields to the owner's next advertisement.
func TestAttack_MaximalEpochCannotLockOutTheRealOwner(t *testing.T) {
	_, _, registry := attackServer(t)
	srvCell := "cell-b"

	applyRegistryStreamAdvertisement(fencedAd(srvCell, math.MaxInt64, 4503599627370500, true))
	applyRegistryStreamAdvertisement(fencedAd(srvCell, 7, 4503599627370501, true))
	entry, err := registry.ResolveSourceByInternalName(context.Background(), "contested")
	if err != nil {
		t.Fatalf("real owner's advertisement did not reach the registry: %v", err)
	}
	if got := entry.Locations[srvCell].SourceLeaseEpoch; got != 7 {
		t.Fatalf("held lease epoch = %d, want the real owner's 7", got)
	}

	// A record poisoned before the bound existed heals at the next real ad.
	registry.UpsertFederatedSource(srvCell, control.StreamEntry{TenantID: "tenant-a", InternalName: "poisoned"}, control.Location{
		IsLiveNow: true, SourceActive: true, AdvertisedSource: true, OwnerNodeID: "node-b", SourceClusterID: "peer-b",
		SourceGeneration: "generation", SourceLeaseEpoch: 1 << 39, SourceRevision: 4503599627370500,
	})
	ad := fencedAd(srvCell, 8, 4503599627370502, true)
	ad.InternalName = "poisoned"
	applyRegistryStreamAdvertisement(ad)
	entry, err = registry.ResolveSourceByInternalName(context.Background(), "poisoned")
	if err != nil || entry.Locations[srvCell].SourceLeaseEpoch != 8 {
		t.Fatalf("implausibly advanced held epoch did not yield to the owner: %+v err=%v", entry.Locations[srvCell], err)
	}
}

// An outage-admitted (epoch 0) owner is ordered only by its revision. A legacy
// withdrawal older than that owner — a replayed or reordered frame — must not
// erase it.
func TestAttack_ReplayedLegacyWithdrawalCannotEraseANewerOwner(t *testing.T) {
	_, _, registry := attackServer(t)
	cell := "cell-b"
	registry.UpsertFederatedSource(cell, control.StreamEntry{TenantID: "tenant-a", InternalName: "legacy"}, control.Location{
		IsLiveNow: true, SourceActive: true, AdvertisedSource: true, OwnerNodeID: "node-b", SourceClusterID: "peer-b",
		SourceGeneration: "outage-generation", SourceRevision: 4503599627370600,
	})
	replayed := &foghornfederationpb.StreamAdvertisement{
		InternalName: "legacy", TenantId: "tenant-a", ControlCellId: cell, IsLive: false, Timestamp: time.Now().Unix(),
		SourceRevision: 4503599627370599, SourceGeneration: "older-generation", SourceNodeId: "node-b", SourceClusterId: "peer-b",
	}
	applyRegistryStreamAdvertisement(replayed)
	entry, err := registry.ResolveSourceByInternalName(context.Background(), "legacy")
	if err != nil {
		t.Fatalf("replayed legacy withdrawal erased the stream: %v", err)
	}
	if _, ok := entry.Locations[cell]; !ok {
		t.Fatalf("replayed legacy withdrawal erased the newer owner's location: %+v", entry.Locations)
	}

	// Positive control: the owner's own withdrawal, at its revision, applies.
	current := proto.Clone(replayed).(*foghornfederationpb.StreamAdvertisement)
	current.SourceRevision, current.SourceGeneration = 4503599627370600, "outage-generation"
	applyRegistryStreamAdvertisement(current)
	if entry, err := registry.ResolveSourceByInternalName(context.Background(), "legacy"); err == nil {
		if _, ok := entry.Locations[cell]; ok {
			t.Fatalf("the owner's own withdrawal did not apply: %+v", entry.Locations)
		}
	}
}
