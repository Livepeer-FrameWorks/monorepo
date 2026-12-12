package federation

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	placementpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_placement"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// sourceNotServingArrangeError is what a destination cell's origin-pull
// arrangement returns when the source cell answers that its node no longer
// serves the stream, as it does once the publisher has ended.
func sourceNotServingArrangeError(t *testing.T) error {
	t.Helper()
	freshRegistry(t)
	fed := &fakeNotifyFedClient{acks: []*foghornfederationpb.OriginPullAck{{Accepted: false, Reason: "source node is not serving this stream"}}}
	_, err := makeDeps(t, fed, map[string]string{"cluster-peer": "peer:443"}).ArrangeOriginPull(context.Background(), makeReq())
	if err == nil {
		t.Fatal("arrangement against a source that stopped serving succeeded")
	}
	return err
}

func TestArrangeReportsSourceThatStoppedServingAsOffline(t *testing.T) {
	if err := sourceNotServingArrangeError(t); !errors.Is(err, control.ErrLiveSourceOffline) {
		t.Fatalf("arrangement error = %v, want the stream-offline state", err)
	}
}

// A viewer of a stream whose publisher just ended must learn the stream is
// offline, across the cell boundary too, and not be told to retry an outage.
func TestRemotePreparationReportsEndedSourceAsOffline(t *testing.T) {
	arrangeErr := sourceNotServingArrangeError(t)
	f := newDiscoveryFixture(t)
	destination := placementRPCFixture{
		query: f.discovery.QueryPlacementCandidates,
		prepare: func(context.Context, *placementpb.PreparePlacementRequest) (*placementpb.Preparation, error) {
			return nil, arrangeErr
		},
	}
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.ChainUnaryInterceptor(middleware.GRPCAuthInterceptor(middleware.GRPCAuthConfig{
		ServiceToken: "placement-test-service", MetadataPolicy: middleware.MetadataPolicyDeny,
	}), grpcutil.SanitizeUnaryServerInterceptor()))
	NewFederationServer(FederationServerConfig{ClusterID: "us-registry-cluster", ControlCellID: "us-cell", Placement: destination, AllowFederationMutations: true}).RegisterServices(server)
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

	_, err = transport.Prepare(context.Background(), cell, attempt)
	if !errors.Is(err, control.ErrLiveSourceOffline) || !errors.Is(err, balancer.ErrPlacementSourceOffline) {
		t.Fatalf("remote preparation against an ended source = %v (code %s), want the stream-offline state", err, status.Code(err))
	}
}

func TestPlacementRPCErrorCarriesStreamOffline(t *testing.T) {
	err := (&FederationServer{}).placementRPCError(context.Background(), "prepare", "tenant", "stream", "cluster", "node", sourceNotServingArrangeError(t))
	reason, _, ok := grpcutil.PlaybackStreamState(err)
	if status.Code(err) != codes.FailedPrecondition || !ok || reason != grpcutil.StreamOfflineReason {
		t.Fatalf("placement refusal = %v, want FailedPrecondition STREAM_OFFLINE", err)
	}
}
