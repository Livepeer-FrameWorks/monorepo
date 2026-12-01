package control

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/noderelay"
)

const warmupProbeTimeout = 3 * time.Second

var (
	warmupClients = noderelay.NewHTTPClients(noderelay.HTTPTimeouts{ResponseHeader: warmupProbeTimeout, ReadStall: warmupProbeTimeout})

	doWarmupRequest = func(req *http.Request, privateAllowed bool) (*http.Response, error) {
		return warmupClients.For(privateAllowed).Do(req)
	}
)

// probeWarmupEndpoint connects to the address that a node reports. The address
// is checked when connecting, and a redirect fails the check.
func probeWarmupEndpoint(nodeID, baseURL string) error {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return fmt.Errorf("node base URL missing")
	}
	privateAllowed := warmupPrivateAllowed(nodeID)
	ctx, cancel := context.WithTimeout(context.Background(), warmupProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL, nil)
	if err != nil {
		return fmt.Errorf("build warmup probe: %w", err)
	}
	resp, err := doWarmupRequest(req, privateAllowed)
	if err != nil {
		return fmt.Errorf("warmup endpoint probe failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusInternalServerError {
		return fmt.Errorf("warmup endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// warmupPrivateAllowed compares the clusters that this Foghorn and the node are
// registered in.
func warmupPrivateAllowed(nodeID string) bool {
	own, node := strings.TrimSpace(localClusterID), registeredCluster(nodeID)
	if own == "" || node == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), warmupProbeTimeout)
	defer cancel()
	ownFacts := currentClusterFacts(ctx, own)
	nodeFacts := ownFacts
	if node != own {
		nodeFacts = currentClusterFacts(ctx, node)
	}
	return noderelay.PrivateAddressesAllowed(ownFacts, nodeFacts)
}

// currentClusterFacts uses the fresh list of official clusters, or else asks
// Quartermaster. Missing, inactive or conflicting facts allow nothing.
func currentClusterFacts(ctx context.Context, clusterID string) noderelay.ClusterFacts {
	official, now := relayOfficial.Load(), time.Now()
	fresh := official.fresh(now)
	if fresh {
		if listed, ok := official.clusters[clusterID]; ok {
			return official.facts(clusterID, listed.ownerTenantID, listed.class, now)
		}
	}
	if getClusterFn == nil {
		return noderelay.ClusterFacts{}
	}
	cluster, err := getClusterFn(ctx, clusterID)
	if err != nil || cluster.GetClusterId() != clusterID || !cluster.GetIsActive() ||
		(fresh && cluster.GetIsPlatformOfficial()) {
		return noderelay.ClusterFacts{}
	}
	return noderelay.ClusterFacts{
		ID: clusterID, OwnerTenantID: cluster.GetOwnerTenantId(), Class: cluster.GetClusterClass(),
		Official: cluster.GetIsPlatformOfficial(), OfficialKnown: true,
	}
}
