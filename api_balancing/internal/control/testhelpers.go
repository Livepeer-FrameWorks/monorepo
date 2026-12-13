package control

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"net/http"
	"net/netip"
	"time"

	localauthority "frameworks/api_balancing/internal/mediaauthority"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/noderelay"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"github.com/google/uuid"
)

// SetupTestRegistry creates a temporary connection registry with an optional
// fake stream for the given nodeID. Returns a cleanup function that restores
// the previous registry. Exported for cross-package tests (grpc package).
func SetupTestRegistry(nodeID string, stream ipcpb.HelmsmanControl_ConnectServer, protocol ...int32) func() {
	streams := make(map[string]ipcpb.HelmsmanControl_ConnectServer)
	if nodeID != "" && stream != nil {
		streams[nodeID] = stream
	}
	cleanup := SetupTestRegistryNodes(streams)
	if len(protocol) > 0 && registry.conns[nodeID] != nil {
		registry.conns[nodeID].protocolVersion = protocol[0]
	}
	return cleanup
}

// SetupTestRegistryNodes installs current-protocol streams for multi-node RPC tests.
func SetupTestRegistryNodes(streams map[string]ipcpb.HelmsmanControl_ConnectServer) func() {
	prev := registry
	registry = &Registry{conns: make(map[string]*conn), log: logging.NewLogger()}
	for nodeID, stream := range streams {
		// Register the fake connection as a CURRENT-protocol sidecar so freeze dispatch (gated at the
		// final owning send) is delivered; tests exercising an old sidecar set protocolVersion explicitly.
		registry.conns[nodeID] = &conn{stream: stream, rawNodeID: nodeID, protocolVersion: max(ClaimedPublisherStopProtocolMin, ProcessingTenantEchoProtocolMin, MultipartFreezeProtocolMin)}
	}
	return func() { registry = prev }
}

// CompleteTestStopSessions delivers the edge result through the same correlation
// and connection fences as a registered control stream, for cross-package tests.
func CompleteTestStopSessions(nodeID string, req *ipcpb.StopSessionsRequest, resultError string) bool {
	session, ok := currentNodeSession(nodeID)
	if !ok {
		return false
	}
	if req.GetAuthorizationNonce() == "" && req.GetRemainingTimeoutMs() > 0 {
		return acceptStopSessionsResult(&ipcpb.StopSessionsResult{RequestId: req.GetRequestId(), TenantId: req.GetTenantId(), StreamNames: req.GetStreamNames(), AuthorizationNonce: uuid.NewString()}, session)
	}
	return acceptStopSessionsResult(&ipcpb.StopSessionsResult{RequestId: req.GetRequestId(), TenantId: req.GetTenantId(), StreamNames: req.GetStreamNames(), Error: resultError}, session)
}

// SetupTestRelayAddresses replaces what relay decisions read: the signed
// authority of tenants, where nil means that there is none, and the host name
// lookups of those decisions. Other lookups stay as they are.
func SetupTestRelayAddresses(authority func(tenantID string) *mediaauthoritypb.TenantAuthority, lookup func(host string) ([]netip.Addr, error)) func() {
	previousAuthority, previousDTSC := relayTenantAuthority, relayDTSC.Load()
	relayTenantAuthority = func(_ context.Context, tenantID string) (*mediaauthoritypb.TenantAuthority, time.Time, error) {
		if authority != nil {
			if found := authority(tenantID); found != nil {
				return found, time.Now().Add(time.Hour), nil
			}
		}
		return nil, time.Time{}, errRelayFactsUnavailable
	}
	relayDTSC.Store(noderelay.NewDTSCWithLookup(func(_ context.Context, host string) ([]netip.Addr, error) {
		return lookup(host)
	}))
	return func() {
		relayTenantAuthority = previousAuthority
		relayDTSC.Store(previousDTSC)
	}
}

// SetupTestWarmupProbe answers update warm-up checks without a connection.
func SetupTestWarmupProbe(do func(req *http.Request, privateAllowed bool) (*http.Response, error)) func() {
	previous := doWarmupRequest
	doWarmupRequest = do
	return func() { doWarmupRequest = previous }
}

// SetupTestRelayAuthorityDB makes relay decisions read signed authority from
// database with the real store. Call it after SetupTestRelayAddresses.
func SetupTestRelayAuthorityDB(database *sql.DB) func() {
	store, err := localauthority.NewStore(database, "cell", sharedauthority.TrustSet{"test": make(ed25519.PublicKey, ed25519.PublicKeySize)})
	if err != nil {
		panic(err)
	}
	previousStore, previousRead := LocalMediaAuthorityStore(), relayTenantAuthority
	SetLocalMediaAuthorityStore(store)
	relayTenantAuthority = readRelayTenantAuthority
	return func() {
		SetLocalMediaAuthorityStore(previousStore)
		relayTenantAuthority = previousRead
	}
}

// SetupTestClusterEntitlements answers the Quartermaster cluster entitlement
// read with each tenant's granted clusters, behind a fresh cache. A tenant
// absent from the map resolves with no entitlement.
func SetupTestClusterEntitlements(byTenant map[string][]string) func() {
	previousCache, previousRouting := clusterAccessCache, tenantStorageRoutingFn
	clusterAccessCache = newClusterAccessCache(100)
	tenantStorageRoutingFn = func(_ context.Context, tenantID string) (tenantStorageRouting, bool, error) {
		peers := make([]*clusterpeerpb.TenantClusterPeer, 0, len(byTenant[tenantID]))
		for _, clusterID := range byTenant[tenantID] {
			peers = append(peers, &clusterpeerpb.TenantClusterPeer{ClusterId: clusterID})
		}
		return tenantStorageRouting{peers: peers}, true, nil
	}
	return func() {
		clusterAccessCache = previousCache
		tenantStorageRoutingFn = previousRouting
	}
}
