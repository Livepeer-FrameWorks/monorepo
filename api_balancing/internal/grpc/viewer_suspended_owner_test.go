package grpc

import (
	"context"
	"encoding/base64"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/triggers"

	purserclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type countingX402Purser struct {
	purserpb.UnimplementedX402ServiceServer
	calls atomic.Int32
}

func (p *countingX402Purser) VerifyX402Payment(context.Context, *purserpb.VerifyX402PaymentRequest) (*purserpb.VerifyX402PaymentResponse, error) {
	p.calls.Add(1)
	return &purserpb.VerifyX402PaymentResponse{Valid: true}, nil
}

func (p *countingX402Purser) SettleX402Payment(context.Context, *purserpb.SettleX402PaymentRequest) (*purserpb.SettleX402PaymentResponse, error) {
	p.calls.Add(1)
	return &purserpb.SettleX402PaymentResponse{Success: true}, nil
}

func startCountingX402Purser(t *testing.T) (*countingX402Purser, *purserclient.GRPCClient) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fake := &countingX402Purser{}
	server := grpc.NewServer()
	purserpb.RegisterX402ServiceServer(server, fake)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client, err := purserclient.NewGRPCClient(purserclient.GRPCConfig{
		GRPCAddr: listener.Addr().String(), AllowInsecure: true, ServiceToken: "test-service-token",
		Logger: logging.NewLogger(), Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return fake, client
}

// A viewer's payment for content whose owner is not active, or whose state
// cannot be read, is refused before Purser is asked to verify or settle it.
func TestResolveViewerEndpointTakesNoPaymentForAnUnservableOwner(t *testing.T) {
	payment := base64.StdEncoding.EncodeToString([]byte(
		`{"x402Version":1,"scheme":"exact","network":"base-sepolia","payload":{"signature":"0x1","authorization":{"from":"0xfrom","to":"0xto","value":"10"}}}`))
	for _, tc := range []struct {
		name      string
		status    *triggers.BillingStatus
		wantCode  codes.Code
		wantCalls bool
	}{
		{"active owner", &triggers.BillingStatus{BillingModel: "prepaid"}, codes.OK, true},
		{"inactive owner", &triggers.BillingStatus{State: triggers.BillingStatusDenied, DeniedReason: "tenant_inactive"}, codes.PermissionDenied, false},
		{"unreadable owner", &triggers.BillingStatus{State: triggers.BillingStatusUnavailable}, codes.Unavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(control.SetupTestRegistry("", nil))
			sm, lb := newViewerHappyManager(t)
			seedLiveEdgeViewerHappy(t, sm, "edge-owner-1", "https://o.example.com", "ownerstream", "tenant-owner")
			startViewerHappyCommodoreFake(t, &commodoreViewerHappyFake{
				artifactPlayback: func(context.Context, *commodorepb.ResolveArtifactPlaybackIDRequest) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
					return &commodorepb.ResolveArtifactPlaybackIDResponse{Found: false}, nil
				},
				playbackID: func(context.Context, *commodorepb.ResolvePlaybackIDRequest) (*commodorepb.ResolvePlaybackIDResponse, error) {
					return &commodorepb.ResolvePlaybackIDResponse{InternalName: "live+ownerstream", TenantId: "tenant-owner", StreamId: "stream-owner"}, nil
				},
			})
			fake, purser := startCountingX402Purser(t)
			s := &FoghornGRPCServer{logger: logrus.New(), lb: lb, purserClient: purser, cacheInvalidator: &billingCacheViewerHappy{status: tc.status}}
			s.SetViewerPlacementPreparer(viewerPlacementFunc(prepareViewerFromNodeState))
			ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs("x-payment", payment))
			_, err := s.ResolveViewerEndpoint(ctx, &sharedpb.ViewerEndpointRequest{ContentId: "live-pid"})
			if status.Code(err) != tc.wantCode {
				t.Fatalf("resolve = %v, want %s", err, tc.wantCode)
			}
			if got := fake.calls.Load(); (got > 0) != tc.wantCalls {
				t.Fatalf("Purser payment calls = %d, want any = %v", got, tc.wantCalls)
			}
		})
	}
}
