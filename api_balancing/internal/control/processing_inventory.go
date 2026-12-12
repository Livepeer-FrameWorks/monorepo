package control

import (
	"context"
	"fmt"
	"time"

	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// RegisteredProcessingNodes includes disconnected edges. A missing runtime report
// is unknown capacity, rather than evidence that the cluster can never fit a job.
func RegisteredProcessingNodes(ctx context.Context, clusterID string) ([]string, error) {
	edges, err := RegisteredEdges(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(edges))
	for _, edge := range edges {
		ids = append(ids, edge.NodeID)
	}
	return ids, nil
}

// RegisteredEdge is an edge Quartermaster has in a cluster, with the tenant
// that owns the cluster (empty for a platform cluster).
type RegisteredEdge struct {
	NodeID        string
	OwnerTenantID string
}

// RegisteredEdges lists the edges Quartermaster has in a cluster that are not
// retired or evicted, also those no Foghorn has a connection for.
func RegisteredEdges(ctx context.Context, clusterID string) ([]RegisteredEdge, error) {
	if quartermasterClient == nil {
		return nil, fmt.Errorf("processing inventory unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	page := &commonpb.CursorPaginationRequest{First: 100}
	var edges []RegisteredEdge
	for {
		response, listErr := quartermasterClient.ListNodes(ctx, clusterID, "edge", "", page)
		if listErr != nil {
			return nil, listErr
		}
		for _, node := range response.GetNodes() {
			if node.GetClusterId() == clusterID && node.GetNodeId() != "" && node.GetStatus() != quartermasterpb.NodeStatusRetired && node.GetStatus() != quartermasterpb.NodeStatusEvicted {
				edges = append(edges, RegisteredEdge{NodeID: node.GetNodeId(), OwnerTenantID: node.GetOwnerTenantId()})
			}
		}
		pagination := response.GetPagination()
		if !pagination.GetHasNextPage() {
			return edges, nil
		}
		cursor := pagination.GetEndCursor()
		if cursor == "" || cursor == page.GetAfter() {
			return nil, fmt.Errorf("processing inventory pagination did not advance")
		}
		page.After = &cursor
	}
}
