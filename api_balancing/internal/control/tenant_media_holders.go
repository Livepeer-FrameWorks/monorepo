package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"frameworks/api_balancing/internal/state"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

const tenantClusterHistoryTimeout = 5 * time.Second

// listTenantClusterAccessFn lists every cluster access row of a tenant,
// including the rows of access that has ended. Which nodes a message about a
// tenant's artifact reaches is Foghorn's own decision, whoever triggered it,
// so it reads the history as Foghorn: an operator's session in ctx may not
// read it. Seam for tests.
var listTenantClusterAccessFn = func(ctx context.Context, tenantID string) (*quartermasterpb.ListTenantClusterAccessResponse, error) {
	client := servedClustersClient.Load()
	if client == nil {
		return nil, errors.New("quartermaster client not configured")
	}
	return client.ListTenantClusterAccess(qmclient.AsService(ctx), tenantID)
}

// TenantMediaHolders answers which nodes can hold bytes of a tenant's
// artifacts. A message that names an artifact goes only to those nodes: a node
// in another customer's cluster never received the artifact and must not learn
// its hash.
//
// It reads each tenant's access history once and remembers the answer, or the
// failure. Create it after the artifacts it is asked about were read, so access
// granted while one of them could still be fetched is in the history. Not safe
// for concurrent use.
type TenantMediaHolders struct {
	history map[string]tenantClusterHistory
}

type tenantClusterHistory struct {
	clusters map[string]struct{}
	err      error
}

// NewTenantMediaHolders returns an empty TenantMediaHolders.
func NewTenantMediaHolders() *TenantMediaHolders {
	return &TenantMediaHolders{history: map[string]tenantClusterHistory{}}
}

// NodeMayHold reports whether nodeID can hold bytes of tenantID's artifacts: its
// cluster is platform-shared, may serve the tenant now, or had access to the
// tenant before. A node keeps its relay caches when the access ends, so past
// access counts. An error means the answer is unknown; the caller must keep the
// message owed rather than treat the node as holding nothing.
func (h *TenantMediaHolders) NodeMayHold(ctx context.Context, nodeID, tenantID string) (bool, error) {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return false, errors.New("artifact tenant unknown")
	}
	node := state.DefaultManager().GetNodeState(nodeID)
	if node == nil || strings.TrimSpace(node.ClusterID) == "" {
		return false, fmt.Errorf("cluster of node %s unknown", nodeID)
	}
	return h.ClusterMayHold(ctx, node.ClusterID, tenantID)
}

// ClusterMayHold is NodeMayHold for any node of the cluster, connected or not.
func (h *TenantMediaHolders) ClusterMayHold(ctx context.Context, clusterID, tenantID string) (bool, error) {
	clusterID, tenantID = strings.TrimSpace(clusterID), strings.TrimSpace(tenantID)
	if clusterID == "" || tenantID == "" {
		return false, errors.New("cluster or artifact tenant unknown")
	}
	if IsPlatformSharedCluster(clusterID) || ClusterAccessibleForTenantContext(ctx, clusterID, tenantID) {
		return true, nil
	}
	history := h.tenantHistory(ctx, tenantID)
	if history.err != nil {
		return false, fmt.Errorf("read cluster access history of tenant %s: %w", tenantID, history.err)
	}
	if _, ok := history.clusters[clusterID]; ok {
		return true, nil
	}
	// Without a fresh list of the platform-shared clusters this one may be among them.
	if !platformSharedSnapshotFresh() {
		return false, errors.New("platform-shared cluster list unavailable")
	}
	return false, nil
}

func (h *TenantMediaHolders) tenantHistory(ctx context.Context, tenantID string) tenantClusterHistory {
	if known, ok := h.history[tenantID]; ok {
		return known
	}
	readCtx, cancel := context.WithTimeout(ctx, tenantClusterHistoryTimeout)
	defer cancel()
	history := tenantClusterHistory{clusters: map[string]struct{}{}}
	resp, err := listTenantClusterAccessFn(readCtx, tenantID)
	if err != nil {
		history.err = err
	}
	for _, row := range resp.GetRows() {
		history.clusters[strings.TrimSpace(row.GetClusterId())] = struct{}{}
	}
	h.history[tenantID] = history
	return history
}
