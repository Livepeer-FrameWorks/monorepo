package resources

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"frameworks/api_gateway/internal/clients/clientstest"
	"frameworks/api_gateway/internal/mcp/untrusted/untrustedtest"
	"frameworks/api_gateway/internal/resolvers"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// analytics://network-topology serves the caller's visible topology (public,
// subscribed and owned clusters) from the same source as the networkStatus
// query, never a fixed sample network.
func TestNetworkTopologyResourceServesTheCallersVisibleTopology(t *testing.T) {
	owner := "operator-tenant"
	now := timestamppb.New(time.Now())
	qm := &clientstest.FakeQuartermaster{
		ListPublicTopologyClustersFn: func(context.Context) (*quartermasterpb.ListClustersResponse, error) {
			return &quartermasterpb.ListClustersResponse{}, nil
		},
		ListMySubscriptionsFn: func(_ context.Context, req *quartermasterpb.ListMySubscriptionsRequest) (*quartermasterpb.ListClustersResponse, error) {
			if req.GetTenantId() != "tenant-a" {
				t.Errorf("subscriptions read for tenant %q, want tenant-a", req.GetTenantId())
			}
			return &quartermasterpb.ListClustersResponse{Clusters: []*quartermasterpb.InfrastructureCluster{{
				Id: "row-a", ClusterId: "cluster-a", ClusterName: "cluster " + injected, ClusterType: "edge",
				OwnerTenantId: &owner, IsActive: true, HealthStatus: "healthy",
			}}}, nil
		},
		ListClustersByOwnerFn: func(context.Context, string, *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClustersResponse, error) {
			return &quartermasterpb.ListClustersResponse{}, nil
		},
		ListNodesFn: func(_ context.Context, clusterID, _, _ string, _ *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error) {
			return &quartermasterpb.ListNodesResponse{Nodes: []*quartermasterpb.InfrastructureNode{{
				NodeId: "edge-1", ClusterId: clusterID, NodeType: "media", LastHeartbeat: now,
			}}}, nil
		},
		ListServiceInstancesFn: func(context.Context, string, string, string, *commonpb.CursorPaginationRequest) (*quartermasterpb.ListServiceInstancesResponse, error) {
			return &quartermasterpb.ListServiceInstancesResponse{}, nil
		},
		GetServicePoolStatusFn: func(context.Context, string) (*quartermasterpb.GetServicePoolStatusResponse, error) {
			return &quartermasterpb.GetServicePoolStatusResponse{}, nil
		},
	}
	periscope := &clientstest.FakePeriscope{
		GetNetworkLiveStatsFn: func(context.Context) (*periscopepb.GetNetworkLiveStatsResponse, error) {
			return &periscopepb.GetNetworkLiveStatsResponse{}, nil
		},
	}
	sc := clientstest.Clients(clientstest.WithQuartermaster(qm), clientstest.WithPeriscope(periscope))
	resolver := &resolvers.Resolver{Clients: sc, Logger: clientstest.DiscardLogger()}

	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	RegisterAnalyticsResources(server, sc, resolver, clientstest.DiscardLogger())
	ctx := clientstest.AuthedCtx("tenant-a")
	clientT, serverT := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	result, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "analytics://network-topology"})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	text := result.Contents[0].Text
	var topology struct {
		Clusters []struct {
			ClusterID string `json:"cluster_id"`
		} `json:"clusters"`
	}
	if err := json.Unmarshal([]byte(text), &topology); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(topology.Clusters) != 1 || topology.Clusters[0].ClusterID != "cluster-a" || strings.Contains(text, "central-primary") {
		t.Fatalf("topology = %s, want only the caller's subscribed cluster-a", text)
	}
	untrustedtest.AssertMarked(t, "analytics://network-topology", json.RawMessage(text), injected)
}
