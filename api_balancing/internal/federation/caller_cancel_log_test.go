package federation

import (
	"context"
	"net"
	"testing"
	"time"

	"frameworks/api_balancing/internal/balancer"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	placementpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_placement"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/grpc"
)

// A calling cell that gives up on a preparation (its viewer left, or a
// hedged attempt on another replica answered first) cancels the call. The
// serving cell's resulting failure says nothing about its own health and is
// logged at debug, not as a warning.
func TestPlacementServerLogsCallerCancellationAtDebug(t *testing.T) {
	f := newDiscoveryFixture(t)
	entered := make(chan struct{}, 1)
	destination := placementRPCFixture{
		query: f.discovery.QueryPlacementCandidates,
		prepare: func(ctx context.Context, _ *placementpb.PreparePlacementRequest) (*placementpb.Preparation, error) {
			entered <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	serverLog, hook := logtest.NewNullLogger()
	serverLog.SetLevel(logrus.DebugLevel)
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.UnaryInterceptor(middleware.GRPCAuthInterceptor(middleware.GRPCAuthConfig{
		ServiceToken: "placement-test-service", MetadataPolicy: middleware.MetadataPolicyDeny,
	})))
	NewFederationServer(FederationServerConfig{ClusterID: "us-registry-cluster", ControlCellID: "us-cell", Placement: destination, AllowFederationMutations: true, Logger: serverLog}).RegisterServices(server)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close() })

	pool := &replicaPool{t: t, clients: make(map[string]*foghorn.GRPCClient)}
	transport := PlacementTransport{LocalCellID: "eu-cell", Client: NewFederationClient(FederationClientConfig{Pool: pool}),
		CellAddresses: func(string) []string { return []string{listener.Addr().String()} }}
	cell := balancer.PlacementCell{ID: "us-cell", ClusterIDs: []string{"empty", "us"}}
	route := balancer.PlacementRouteRequest{TenantID: f.query.TenantId, ObjectID: f.query.ObjectId, InternalName: f.query.InternalName,
		Verb: placement.Serve, Protocol: "hls", PolicyDigest: f.query.PolicyDigest, PolicyRevision: f.query.PolicyRevision,
		ParentRevision: f.query.ParentRevision, SourceGeneration: f.query.SourceGeneration}
	attempt := balancer.PlacementPreparationRequest{Route: route, Choice: placement.Choice{ClusterID: "us", NodeID: "node-02"},
		AttemptID: testPreparationAttempt(t), ExpiresAt: time.Now().Add(5 * time.Second)}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-entered
		cancel()
	}()
	if _, err := transport.Prepare(ctx, cell, attempt); err == nil {
		t.Fatal("cancelled preparation succeeded")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		for _, entry := range hook.AllEntries() {
			if entry.Message == "Federation placement request failed" {
				if entry.Level != logrus.DebugLevel {
					t.Fatalf("caller cancellation logged at %s, want debug", entry.Level)
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the serving cell never recorded the cancelled preparation")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
