package main

import (
	"context"
	"time"

	"frameworks/api_balancing/internal/federation"
	"frameworks/api_balancing/internal/storage"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

type clusterRoutingReader interface {
	GetClusterRouting(ctx context.Context, req *quartermasterpb.GetClusterRoutingRequest) (*quartermasterpb.ClusterRoutingResponse, error)
}

type clusterBackingSnapshot interface {
	StorageBacking(clusterID string) (*quartermasterpb.ClusterStorageBacking, bool, error)
}

// clusterBackingResolver answers the S3 backing of a storage cluster for the
// storage resolvers and the federation ownership gate. The backing is a
// per-cluster fact that Quartermaster publishes in the cell's placement
// membership, so a media request reads it from the held snapshot and makes no
// Quartermaster call. Only while no membership carrying backings was ever
// received or loaded does it read the tenant's cluster routing from
// Quartermaster, as a Foghorn did before membership carried backings.
type clusterBackingResolver struct {
	membership clusterBackingSnapshot
	routing    clusterRoutingReader
	cache      *cache.Cache
}

func newClusterBackingResolver(membership clusterBackingSnapshot, routing clusterRoutingReader) *clusterBackingResolver {
	return &clusterBackingResolver{
		membership: membership,
		routing:    routing,
		cache: cache.New(cache.Options{
			TTL:                  60 * time.Second,
			StaleWhileRevalidate: 0,
			NegativeTTL:          5 * time.Second,
			MaxEntries:           10000,
		}, cache.MetricsHooks{}),
	}
}

func (r *clusterBackingResolver) tenantRouting(ctx context.Context, tenantID string) *quartermasterpb.ClusterRoutingResponse {
	if r.routing == nil || tenantID == "" {
		return nil
	}
	v, ok, cacheErr := r.cache.Get(ctx, "tenant:"+tenantID, func(loadCtx context.Context, _ string) (any, bool, error) {
		rctx, cancel := context.WithTimeout(loadCtx, 1*time.Second)
		defer cancel()
		resp, qErr := r.routing.GetClusterRouting(rctx, &quartermasterpb.GetClusterRoutingRequest{TenantId: tenantID})
		if qErr != nil {
			return nil, false, qErr
		}
		return resp, true, nil
	})
	if cacheErr != nil || !ok {
		return nil
	}
	routing, ok := v.(*quartermasterpb.ClusterRoutingResponse)
	if !ok {
		return nil
	}
	return routing
}

// Backing is the federation server's AdvertisedBackingFunc. A cluster the
// membership does not list is unknown, so no pool mints locally for it.
func (r *clusterBackingResolver) Backing(ctx context.Context, tenantID, clusterID string) (federation.S3Backing, federation.BackingState) {
	if r.membership != nil {
		descriptor, listed, err := r.membership.StorageBacking(clusterID)
		switch {
		case err == nil && !listed:
			return federation.S3Backing{}, federation.BackingUnknown
		case err == nil:
			return backingState(descriptor)
		}
	}
	// The snapshot cannot answer (balancer.ErrPlacementMembershipUnavailable).
	return r.routedBacking(ctx, tenantID, clusterID)
}

// routedBacking reads the backing from the tenant's cluster routing. An
// unreachable Quartermaster and a cluster missing from the tenant's peers
// both answer BackingNone.
func (r *clusterBackingResolver) routedBacking(ctx context.Context, tenantID, clusterID string) (federation.S3Backing, federation.BackingState) {
	routing := r.tenantRouting(ctx, tenantID)
	if routing == nil {
		return federation.S3Backing{}, federation.BackingNone
	}
	for _, peer := range routing.GetClusterPeers() {
		if peer.GetClusterId() == clusterID {
			return backingState(peer)
		}
	}
	return federation.S3Backing{}, federation.BackingNone
}

// backingState classifies a descriptor as backingFromPeer does: only a
// fully adopted descriptor is a dedicated backing.
func backingState(descriptor clusterPeerBacking) (federation.S3Backing, federation.BackingState) {
	if backing, ok := backingFromPeer(descriptor); ok {
		return backing, federation.BackingDedicated
	}
	return federation.S3Backing{}, federation.BackingNone
}

// StorageBacking binds Backing to one request for a storage.ClusterResolver.
func (r *clusterBackingResolver) StorageBacking(ctx context.Context, tenantID string) func(clusterID string) (storage.S3Backing, storage.BackingState) {
	return func(clusterID string) (storage.S3Backing, storage.BackingState) {
		b, state := r.Backing(ctx, tenantID, clusterID)
		switch state {
		case federation.BackingDedicated:
			return storage.S3Backing{Bucket: b.Bucket, Endpoint: b.Endpoint, Region: b.Region, Prefix: b.Prefix}, storage.BackingDedicated
		case federation.BackingNone:
			return storage.S3Backing{}, storage.BackingNone
		default:
			return storage.S3Backing{}, storage.BackingUnknown
		}
	}
}
