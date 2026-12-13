package grpc

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/triggers"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/sirupsen/logrus"
)

// An unverified account's live stream is refused to a public viewer as
// STREAM_NOT_PUBLIC with reason tenant_unverified, while the owner's preview
// token admits the owner and rides on every resolved URL to the media node.
func TestResolveViewerEndpointHoldsUnverifiedAccountToOwnerPreview(t *testing.T) {
	t.Cleanup(control.SetupTestRegistry("", nil))
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	control.SetOwnerPreviewTrust(sharedauthority.TrustSet{"key-1": public})
	t.Cleanup(func() { control.SetOwnerPreviewTrust(nil) })

	sm, lb := newViewerHappyManager(t)
	seedLiveEdgeViewerHappy(t, sm, "edge-unv-1", "https://u.example.com", "unvstream", "tenant-unv")
	startViewerHappyCommodoreFake(t, &commodoreViewerHappyFake{
		artifactPlayback: func(context.Context, *commodorepb.ResolveArtifactPlaybackIDRequest) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
			return &commodorepb.ResolveArtifactPlaybackIDResponse{Found: false}, nil
		},
		playbackID: func(context.Context, *commodorepb.ResolvePlaybackIDRequest) (*commodorepb.ResolvePlaybackIDResponse, error) {
			return &commodorepb.ResolvePlaybackIDResponse{InternalName: "live+unvstream", TenantId: "tenant-unv", StreamId: "stream-unv"}, nil
		},
	})
	newServer := func() *FoghornGRPCServer {
		billing := &billingCacheViewerHappy{status: &triggers.BillingStatus{TenantID: "tenant-unv", BillingModel: "postpaid", AccountUnverified: true}}
		s := &FoghornGRPCServer{logger: logrus.New(), lb: lb, cacheInvalidator: billing}
		s.SetViewerPlacementPreparer(viewerPlacementFunc(prepareViewerFromNodeState))
		return s
	}

	_, err = newServer().ResolveViewerEndpoint(context.Background(), &sharedpb.ViewerEndpointRequest{ContentId: "live-pid"})
	if reason, _, ok := grpcutil.PlaybackStreamState(err); !ok || reason != grpcutil.StreamNotPublicReason {
		t.Fatalf("public viewer of an unverified account: err = %v, want STREAM_NOT_PUBLIC", err)
	}

	foreign, err := sharedauthority.SignOwnerPreview(private, "key-1", "tenant-other", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, foreignErr := newServer().ResolveViewerEndpoint(context.Background(), &sharedpb.ViewerEndpointRequest{ContentId: "live-pid", OwnerPreviewToken: &foreign}); foreignErr == nil {
		t.Fatal("another tenant's owner token admitted playback")
	}

	owner, err := sharedauthority.SignOwnerPreview(private, "key-1", "tenant-unv", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := newServer().ResolveViewerEndpoint(context.Background(), &sharedpb.ViewerEndpointRequest{ContentId: "live-pid", OwnerPreviewToken: &owner})
	if err != nil {
		t.Fatalf("owner preview refused: %v", err)
	}
	if got := mist.OwnerPreviewToken(resp.GetPrimary().GetUrl()); got != owner {
		t.Fatalf("primary URL %q does not carry the owner preview token", resp.GetPrimary().GetUrl())
	}
	for _, output := range resp.GetPrimary().GetOutputs() {
		if output.GetUrl() != "" && !strings.Contains(output.GetUrl(), mist.OwnerPreviewParam+"=") {
			t.Fatalf("output URL %q does not carry the owner preview token", output.GetUrl())
		}
	}
}

// A verified account's viewers resolve without any preview token, and none is
// stamped on their URLs.
func TestResolveViewerEndpointVerifiedAccountNeedsNoPreview(t *testing.T) {
	t.Cleanup(control.SetupTestRegistry("", nil))
	sm, lb := newViewerHappyManager(t)
	seedLiveEdgeViewerHappy(t, sm, "edge-ver-1", "https://v.example.com", "verstream", "tenant-ver")
	startViewerHappyCommodoreFake(t, &commodoreViewerHappyFake{
		artifactPlayback: func(context.Context, *commodorepb.ResolveArtifactPlaybackIDRequest) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
			return &commodorepb.ResolveArtifactPlaybackIDResponse{Found: false}, nil
		},
		playbackID: func(context.Context, *commodorepb.ResolvePlaybackIDRequest) (*commodorepb.ResolvePlaybackIDResponse, error) {
			return &commodorepb.ResolvePlaybackIDResponse{InternalName: "live+verstream", TenantId: "tenant-ver", StreamId: "stream-ver"}, nil
		},
	})
	billing := &billingCacheViewerHappy{status: &triggers.BillingStatus{TenantID: "tenant-ver", BillingModel: "postpaid"}}
	s := &FoghornGRPCServer{logger: logrus.New(), lb: lb, cacheInvalidator: billing}
	s.SetViewerPlacementPreparer(viewerPlacementFunc(prepareViewerFromNodeState))
	resp, err := s.ResolveViewerEndpoint(context.Background(), &sharedpb.ViewerEndpointRequest{ContentId: "live-pid"})
	if err != nil {
		t.Fatal(err)
	}
	if mist.OwnerPreviewToken(resp.GetPrimary().GetUrl()) != "" {
		t.Fatal("a verified account's URL carries an owner preview token")
	}
}
