package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/federation"
	"frameworks/api_balancing/internal/storage"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type countingRouting struct {
	calls atomic.Int32
	resp  *quartermasterpb.ClusterRoutingResponse
}

func (r *countingRouting) GetClusterRouting(ctx context.Context, _ *quartermasterpb.GetClusterRoutingRequest) (*quartermasterpb.ClusterRoutingResponse, error) {
	r.calls.Add(1)
	ctxkeys.ObserveMediaRequestRPC(ctx, "quartermaster", "GetClusterRouting")
	return r.resp, nil
}

func membershipWithClusters(t *testing.T, clusters ...*quartermasterpb.PlacementMembershipCluster) *balancer.PlacementMembership {
	t.Helper()
	membership := balancer.NewPlacementMembership(balancer.PlacementMembershipConfig{CellID: "cell-a"})
	if err := membership.Apply(context.Background(), &quartermasterpb.PlacementMembership{
		ControlCellId: "cell-a", Revision: "rev", Clusters: clusters, ObservedAt: timestamppb.New(time.Now()), Complete: true,
	}); err != nil {
		t.Fatal(err)
	}
	return membership
}

func mediaRequestContext(observed *atomic.Int32) context.Context {
	return ctxkeys.WithMediaRequestRPCObserver(context.Background(), "peer_prepare_artifact", func(_, _, _ string) { observed.Add(1) })
}

var cellBacking = federation.S3Backing{Bucket: "media", Endpoint: "https://s3.example", Region: "eu-west-1", Prefix: "cell-a/"}

func cellRouting() *countingRouting {
	return &countingRouting{resp: &quartermasterpb.ClusterRoutingResponse{ClusterPeers: []*clusterpeerpb.TenantClusterPeer{{
		ClusterId: "cluster-a", S3Bucket: cellBacking.Bucket, S3Endpoint: cellBacking.Endpoint, S3Region: cellBacking.Region, S3Prefix: cellBacking.Prefix, S3PrefixPresent: true,
	}}}}
}

func TestClusterBackingAnswersFromMembershipWithoutQuartermaster(t *testing.T) {
	membership := membershipWithClusters(t,
		&quartermasterpb.PlacementMembershipCluster{
			ClusterId: "cluster-a", IsActive: true,
			StorageBacking: &quartermasterpb.ClusterStorageBacking{
				S3Bucket: cellBacking.Bucket, S3Endpoint: cellBacking.Endpoint, S3Region: cellBacking.Region, S3Prefix: cellBacking.Prefix, S3PrefixPresent: true,
			},
		},
		&quartermasterpb.PlacementMembershipCluster{ClusterId: "pooled", IsActive: true, StorageBacking: &quartermasterpb.ClusterStorageBacking{}},
		&quartermasterpb.PlacementMembershipCluster{ClusterId: "unadopted", IsActive: true, StorageBacking: &quartermasterpb.ClusterStorageBacking{S3Bucket: "media"}},
	)
	for _, tc := range []struct {
		cluster string
		want    federation.S3Backing
		state   federation.BackingState
		storage storage.StorageMintMode
	}{
		{cluster: "cluster-a", want: cellBacking, state: federation.BackingDedicated, storage: storage.StorageMintLocal},
		{cluster: "pooled", state: federation.BackingNone, storage: storage.StorageMintLocal},
		{cluster: "unadopted", state: federation.BackingNone, storage: storage.StorageMintLocal},
		{cluster: "unlisted", state: federation.BackingUnknown, storage: storage.StorageUnavailable},
	} {
		t.Run(tc.cluster, func(t *testing.T) {
			routing := cellRouting()
			var observed atomic.Int32
			ctx := mediaRequestContext(&observed)
			resolver := newClusterBackingResolver(membership, routing)

			backing, state := resolver.Backing(ctx, "tenant-a", tc.cluster)
			if state != tc.state || backing != tc.want {
				t.Fatalf("backing = %+v, %v; want %+v, %v", backing, state, tc.want, tc.state)
			}
			durable := &storage.ClusterResolver{
				LocalClusterID: "cluster-a", LocalClusterServed: func(string) bool { return true },
				LocalS3Backing:       storage.S3Backing{Bucket: cellBacking.Bucket, Endpoint: cellBacking.Endpoint, Region: cellBacking.Region, Prefix: cellBacking.Prefix},
				LocalS3ClientPresent: true, AdvertisedBacking: resolver.StorageBacking(ctx, "tenant-a"),
			}
			if _, mode := durable.ResolveOriginDurable(tc.cluster); mode != tc.storage {
				t.Fatalf("storage verdict = %s, want %s", mode, tc.storage)
			}
			if calls := routing.calls.Load(); calls != 0 {
				t.Fatalf("GetClusterRouting calls beneath a media request = %d (observed %d), want 0: the membership snapshot carries the backing", calls, observed.Load())
			}
		})
	}
}

func TestClusterBackingReadsQuartermasterOnlyWithoutPublishedBackings(t *testing.T) {
	for name, membership := range map[string]clusterBackingSnapshot{
		"no snapshot received":                           balancer.NewPlacementMembership(balancer.PlacementMembershipConfig{CellID: "cell-a"}),
		"snapshot from a Quartermaster without backings": membershipWithClusters(t, &quartermasterpb.PlacementMembershipCluster{ClusterId: "cluster-a", IsActive: true}),
		"no membership":                                  (*balancer.PlacementMembership)(nil),
	} {
		t.Run(name, func(t *testing.T) {
			routing := cellRouting()
			resolver := newClusterBackingResolver(membership, routing)
			backing, state := resolver.Backing(context.Background(), "tenant-a", "cluster-a")
			if state != federation.BackingDedicated || backing != cellBacking {
				t.Fatalf("backing = %+v, %v; want the routed %+v", backing, state, cellBacking)
			}
			if routing.calls.Load() != 1 {
				t.Fatalf("GetClusterRouting calls = %d, want 1", routing.calls.Load())
			}
			if _, state := resolver.Backing(context.Background(), "tenant-a", "other"); state != federation.BackingNone {
				t.Fatalf("a cluster outside the tenant's routing = %v, want BackingNone as before membership carried backings", state)
			}
		})
	}
}
