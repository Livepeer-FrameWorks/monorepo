package triggers

import (
	"context"
	"net"
	"strings"
	"testing"

	"frameworks/api_balancing/internal/appconfig"
	"frameworks/api_balancing/internal/control"
	localauthority "frameworks/api_balancing/internal/mediaauthority"
	"frameworks/api_balancing/internal/state"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
)

type privateSourceQuartermaster struct {
	quartermasterpb.UnimplementedClusterServiceServer
	cluster *quartermasterpb.InfrastructureCluster
}

func (q *privateSourceQuartermaster) GetCluster(context.Context, *quartermasterpb.GetClusterRequest) (*quartermasterpb.ClusterResponse, error) {
	return &quartermasterpb.ClusterResponse{Cluster: q.cluster}, nil
}

func privateSourceQuartermasterClient(t *testing.T, server *privateSourceQuartermaster) *qmclient.GRPCClient {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	quartermasterpb.RegisterClusterServiceServer(grpcServer, server)
	go func() { _ = grpcServer.Serve(listener) }()
	client, err := qmclient.NewGRPCClient(qmclient.GRPCConfig{GRPCAddr: listener.Addr().String(), Logger: logging.Logger(logrus.New()),
		AllowInsecure: true, ServiceToken: "test-quartermaster-service-token"})
	if err != nil {
		grpcServer.Stop()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = client.Close()
		grpcServer.Stop()
	})
	return client
}

// STREAM_SOURCE applies the private-source rule on the signed and the connected
// path, and its answer is only ever the balance: template or a delegation to
// /source: never the customer's own URI.
func TestStreamSourceFollowsPrivateSourceRule(t *testing.T) {
	useBalancerBase(t)
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeConnectionInfo(context.Background(), "edge-a", "edge-a.example", "", "cluster-a", nil)
	previousCommodore := control.CommodoreClient
	control.CommodoreClient = nil
	t.Cleanup(func() { control.CommodoreClient = previousCommodore })

	for _, tc := range []struct {
		name, tenant, owner, class string
		official, flag, allowed    bool
	}{
		{"owner with the flag", "tenant-a", "TENANT-A", "tenant_private", false, true, true},
		{"owner without the flag", "tenant-a", "tenant-a", "tenant_private", false, false, false},
		{"guest with the flag", "tenant-a", "tenant-b", "tenant_private", false, true, true},
		{"guest without the flag", "tenant-a", "tenant-b", "tenant_private", false, false, false},
		{"customer on a flagged platform cluster", "tenant-a", "system", "platform_official", true, true, false},
		{"system tenant on a flagged platform cluster", "system", "system", "platform_official", true, true, true},
		{"no owner", "tenant-a", "", "tenant_private", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := tc.owner
			quartermaster := &privateSourceQuartermaster{cluster: &quartermasterpb.InfrastructureCluster{ClusterId: "cluster-a",
				OwnerTenantId: &owner, ClusterClass: tc.class, IsPlatformOfficial: tc.official, AllowPrivatePullSources: tc.flag}}
			p := NewProcessor(testLogger(), nil, nil, nil, nil)
			p.SetQuartermasterClient(privateSourceQuartermasterClient(t, quartermaster))
			snapshot := nodePolicyPullSnapshot("edge-a")
			snapshot.Tenant.Authority.TenantId, snapshot.Object.Authority.TenantId = tc.tenant, tc.tenant
			grant := snapshot.Tenant.Authority.EffectiveClusterGrants[0]
			grant.OwnerTenantId, grant.ClusterClass, grant.AllowPrivatePullSources = tc.owner, tc.class, tc.flag

			for _, uri := range []string{"rtsp://10.1.2.3/live", "tsudp://feed.example.com:9000"} {
				place := func(snapshot localauthority.SourceSnapshot, usedLocal bool, pins []string, node string) string {
					t.Helper()
					resp := &commodorepb.ResolvePullSourceByInternalNameResponse{Found: true, Enabled: true, SourceUri: uri,
						TenantId: tc.tenant, StreamId: "stream-1", AllowedClusterIds: pins}
					response, abort, err := p.placeResolvedPullSource(context.Background(), "pull+cam1", "cam1", &ipcpb.MistTrigger{NodeId: node}, resp, snapshot, usedLocal)
					if err != nil || abort {
						t.Fatalf("abort=%v err=%v", abort, err)
					}
					if strings.Contains(response, "10.1.2.3") || strings.Contains(response, "feed.example.com") {
						t.Fatalf("answer contains the customer's URI: %q", response)
					}
					return response
				}
				for _, usedLocal := range []bool{true, false} {
					if got := place(snapshot, usedLocal, []string{"cluster-a"}, "edge-a"); tc.allowed != strings.HasPrefix(got, "balance:") {
						t.Fatalf("%s signed=%v: answer %q, allowed=%v", uri, usedLocal, got, tc.allowed)
					}
					for _, refused := range []string{place(snapshot, usedLocal, nil, "edge-a"), place(snapshot, usedLocal, []string{"cluster-a"}, "unknown-node")} {
						if strings.HasPrefix(refused, "balance:") {
							t.Fatalf("%s signed=%v: unrestricted source or unknown caller was placed", uri, usedLocal)
						}
					}
				}
			}
		})
	}
}

// The next STREAM_SOURCE after signed access is removed, or after the cluster
// moves to another tenant, uses the new grant.
func TestSignedStreamSourceFollowsAccessAndOwnerChanges(t *testing.T) {
	useBalancerBase(t)
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeConnectionInfo(context.Background(), "edge-a", "edge-a.example", "", "cluster-a", nil)
	previousCommodore := control.CommodoreClient
	control.CommodoreClient = nil
	t.Cleanup(func() { control.CommodoreClient = previousCommodore })
	p := NewProcessor(testLogger(), nil, nil, nil, nil)
	for _, uri := range []string{"rtsp://10.1.2.3/live", "srt://feed.example.com:9000?mode=listener"} {
		place := func(owner, class string, flag, access bool) bool {
			t.Helper()
			snapshot := nodePolicyPullSnapshot("edge-a")
			authority := snapshot.Tenant.Authority
			grant := authority.EffectiveClusterGrants[0]
			grant.OwnerTenantId, grant.ClusterClass, grant.AllowPrivatePullSources = owner, class, flag
			if !access {
				authority.EffectiveClusterGrants = nil
			}
			resp := &commodorepb.ResolvePullSourceByInternalNameResponse{Found: true, Enabled: true, SourceUri: uri,
				TenantId: "tenant-a", StreamId: "stream-1", AllowedClusterIds: []string{"cluster-a"}}
			got, _, err := p.placeResolvedPullSource(context.Background(), "pull+cam1", "cam1", &ipcpb.MistTrigger{NodeId: "edge-a"}, resp, snapshot, true)
			if err != nil {
				t.Fatal(err)
			}
			return strings.HasPrefix(got, "balance:")
		}
		for _, step := range []struct {
			name, owner, class string
			flag, access, want bool
		}{
			{"owner", "tenant-a", "tenant_private", true, true, true},
			{"transferred within tenant_private", "tenant-b", "tenant_private", true, true, true},
			{"transferred into the marketplace with the flag cleared", "tenant-b", "third_party_marketplace", false, true, false},
			{"flag turned on in the marketplace", "tenant-b", "third_party_marketplace", true, true, true},
			{"transferred to the platform", "system", "platform_official", true, true, false},
			{"access removed", "tenant-a", "tenant_private", true, false, false},
		} {
			if got := place(step.owner, step.class, step.flag, step.access); got != step.want {
				t.Fatalf("%s, %s: placed=%v, want %v", uri, step.name, got, step.want)
			}
		}
	}
}

func useBalancerBase(t *testing.T) {
	t.Helper()
	settings := &appconfig.Foghorn{BalancerCapabilitySecret: "capability-test-secret"}
	settings.PublicBaseURL = "https://foghorn.example"
	useFoghornConfig(t, settings)
}

func TestConnectedStreamSourceRefusesContradictingCluster(t *testing.T) {
	useBalancerBase(t)
	owner := "tenant-a"
	quartermaster := &privateSourceQuartermaster{cluster: &quartermasterpb.InfrastructureCluster{ClusterId: "cluster-a",
		OwnerTenantId: &owner, ClusterClass: "tenant_private", IsPlatformOfficial: true, AllowPrivatePullSources: true}}
	p := NewProcessor(testLogger(), nil, nil, nil, nil)
	p.SetQuartermasterClient(privateSourceQuartermasterClient(t, quartermaster))
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeConnectionInfo(context.Background(), "edge-a", "edge-a.example", "", "cluster-a", nil)
	previousCommodore := control.CommodoreClient
	control.CommodoreClient = nil
	t.Cleanup(func() { control.CommodoreClient = previousCommodore })
	resp := &commodorepb.ResolvePullSourceByInternalNameResponse{Found: true, Enabled: true, SourceUri: "rtsp://10.1.2.3/live",
		TenantId: owner, StreamId: "stream-1", AllowedClusterIds: []string{"cluster-a"}}
	if got, _, err := p.placeResolvedPullSource(context.Background(), "pull+cam1", "cam1", &ipcpb.MistTrigger{NodeId: "edge-a"}, resp, localauthority.SourceSnapshot{}, false); err != nil || got != "" {
		t.Fatalf("platform-official cluster with a customer class = %q, %v; want a refusal", got, err)
	}
}
