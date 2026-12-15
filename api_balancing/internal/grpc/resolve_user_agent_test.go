package grpc

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/triggers"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// viewerCapturingPolicy is a localPlaybackPolicyEvaluator that records the
// viewer each protected resolve is evaluated as and denies it.
type viewerCapturingPolicy struct {
	viewers []*ipcpb.ViewerConnectTrigger
}

func (p *viewerCapturingPolicy) EvaluateLocalPlaybackPolicy(_ context.Context, _, _ string, viewer *ipcpb.ViewerConnectTrigger) (string, bool) {
	p.viewers = append(p.viewers, viewer)
	return "false", true
}

func (p *viewerCapturingPolicy) RefuseBlockedReferrer(context.Context, string, string, *ipcpb.ViewerConnectTrigger) bool {
	return false
}

// The viewer User-Agent a resolve caller reports reaches playback policy,
// cleaned like the edge's; a request that reports none is evaluated with no
// User-Agent, so the webhook body has no userAgent key.
func TestResolveViewerEndpointPolicySeesReportedUserAgent(t *testing.T) {
	t.Cleanup(control.SetupTestRegistry("", nil))
	sm, lb := newViewerHappyManager(t)
	seedLiveEdgeViewerHappy(t, sm, "edge-live-1", "https://edge1.example.com", "demo_stream", "tenant-live")
	startViewerHappyCommodoreFake(t, &commodoreViewerHappyFake{
		playbackID: func(context.Context, *commodorepb.ResolvePlaybackIDRequest) (*commodorepb.ResolvePlaybackIDResponse, error) {
			return &commodorepb.ResolvePlaybackIDResponse{InternalName: "live+demo_stream", TenantId: "tenant-live", StreamId: "stream-77", RequiresAuth: true}, nil
		},
	})
	policy := &viewerCapturingPolicy{}
	s := &FoghornGRPCServer{logger: logrus.New(), lb: lb,
		cacheInvalidator: &billingCacheViewerHappy{status: &triggers.BillingStatus{TenantID: "tenant-live", BillingModel: "postpaid"}}}
	s.SetViewerPlacementPreparer(viewerPlacementFunc(prepareViewerFromNodeState))
	s.SetLocalPlaybackPolicyEvaluator(policy)

	reported := "Mozilla/5.0 (Macintosh)\x00 Safari/605.1.15"
	for _, ua := range []*string{&reported, nil} {
		_, err := s.ResolveViewerEndpoint(context.Background(), &sharedpb.ViewerEndpointRequest{ContentId: "live-pid", ViewerUserAgent: ua})
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("protected resolve: want PermissionDenied from the policy, got %v", err)
		}
	}
	if len(policy.viewers) != 2 {
		t.Fatalf("policy evaluations = %d, want 2", len(policy.viewers))
	}
	if got := policy.viewers[0]; got.UserAgent == nil || got.GetUserAgent() != "Mozilla/5.0 (Macintosh) Safari/605.1.15" || got.GetConnector() != triggers.ResolveConnector {
		t.Fatalf("reported User-Agent reached policy as %v (connector %q)", got.UserAgent, got.GetConnector())
	}
	if got := policy.viewers[1]; got.UserAgent != nil {
		t.Fatalf("resolve without a reported User-Agent reached policy with %q", got.GetUserAgent())
	}
}
