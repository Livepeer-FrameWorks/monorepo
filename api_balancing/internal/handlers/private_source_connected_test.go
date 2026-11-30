package handlers

import (
	"context"
	"net"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	commodorecli "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc"
)

type connectedPullCommodore struct {
	commodorepb.UnimplementedInternalServiceServer
	source *commodorepb.ResolvePullSourceByInternalNameResponse
	peers  []*clusterpeerpb.TenantClusterPeer
}

func (f *connectedPullCommodore) ResolvePullSourceByInternalName(context.Context, *commodorepb.ResolvePullSourceByInternalNameRequest) (*commodorepb.ResolvePullSourceByInternalNameResponse, error) {
	return f.source, nil
}

func (f *connectedPullCommodore) ResolveStreamContext(context.Context, *commodorepb.ResolveStreamContextRequest) (*commodorepb.ResolveStreamContextResponse, error) {
	return &commodorepb.ResolveStreamContextResponse{Admitted: true, TenantId: f.source.GetTenantId(), AuthorityClusterPeers: f.peers}, nil
}

func startConnectedPullCommodore(t *testing.T, fake *connectedPullCommodore) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	commodorepb.RegisterInternalServiceServer(server, fake)
	go func() { _ = server.Serve(listener) }()
	client, err := commodorecli.NewGRPCClient(commodorecli.GRPCConfig{GRPCAddr: listener.Addr().String(), AllowInsecure: true,
		ServiceToken: "test-service-token", Logger: logging.NewLogger(), Timeout: 5 * time.Second})
	if err != nil {
		server.Stop()
		t.Fatal(err)
	}
	previous := control.CommodoreClient
	control.CommodoreClient = client
	t.Cleanup(func() {
		control.CommodoreClient = previous
		_ = client.Close()
		server.Stop()
	})
}

// Before a cell's signed authority is in use, the connected stream context
// decides with the same rule, and only for a tenant with current access.
func TestConnectedPullFollowsPrivateSourceRule(t *testing.T) {
	const literal, name = "rtsp://10.1.2.3/live", "rtsp://camera.example.com/live"
	for _, tc := range privateSourceCases {
		t.Run(tc.name, func(t *testing.T) {
			privateSourceSetup(t)
			fake := &connectedPullCommodore{}
			startConnectedPullCommodore(t, fake)
			lookup := func(upstream, owner string, active bool) (string, string) {
				fake.source = &commodorepb.ResolvePullSourceByInternalNameResponse{Found: true, Enabled: true, SourceUri: upstream,
					TenantId: tc.tenant, StreamId: "stream-1", AllowedClusterIds: []string{"cluster-local"}}
				fake.peers = []*clusterpeerpb.TenantClusterPeer{{ClusterId: "cluster-local", OwnerTenantId: owner, ClusterClass: tc.class,
					AllowPrivatePullSources: tc.flag, AccessActive: active, SubscriptionStatus: "active"}}
				return servePrivateSource(t, resolvePullSourceForSource(context.Background(), "pull+cam1"), "edgeA")
			}
			if body, header := lookup(literal, tc.owner, true); tc.allowed != (body == literal) || tc.allowed != (header == "1") {
				t.Fatalf("literal: body=%q header=%q, allowed=%v", body, header, tc.allowed)
			}
			if body, header := lookup(name, tc.owner, true); body != name || tc.allowed != (header == "1") {
				t.Fatalf("hostname: body=%q header=%q, allowed=%v", body, header, tc.allowed)
			}
			if body, header := lookup(literal, tc.owner, false); body == literal || header != "" {
				t.Fatalf("removed access: body=%q header=%q", body, header)
			}
			// The cluster moves to another tenant: only a class that can be shared still allows this one.
			shared := tc.flag && (tc.class == "tenant_private" || tc.class == "third_party_marketplace")
			if body, header := lookup(literal, "new-owner", true); shared != (body == literal) || shared != (header == "1") {
				t.Fatalf("moved cluster: body=%q header=%q, shared=%v", body, header, shared)
			}
		})
	}
}
