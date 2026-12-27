package grpc

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/triggers"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Viewer routing places an operator who carries a viewer grant for the asset,
// whatever its playback policy says, and only for that asset.
func TestResolveRoutesAnOperatorWithAViewerGrantForTheAsset(t *testing.T) {
	prev := control.CommodoreClient
	control.CommodoreClient = nil
	t.Cleanup(func() { control.CommodoreClient = prev })
	triggers.SetOperatorViewerGrantSecret([]byte("platform-secret"))
	t.Cleanup(func() { triggers.SetOperatorViewerGrantSecret(nil) })
	grant, _, err := triggers.IssueOperatorViewerGrant("chapterhash", "tenant-a", "operator-1")
	if err != nil {
		t.Fatal(err)
	}
	s := &FoghornGRPCServer{logger: logging.NewLogger()}
	req := &sharedpb.ViewerEndpointRequest{ContentId: "chapter-playback", ViewerToken: &grant}
	if err = s.enforceResolvePlaybackPolicy(context.Background(), req,
		&control.ContentResolution{ContentId: "chapter-playback", InternalName: "vod+chapterhash", ArtifactHash: "chapterhash"}); err != nil {
		t.Fatalf("operator with a viewer grant for the asset was refused: %v", err)
	}
	err = s.enforceResolvePlaybackPolicy(context.Background(), req,
		&control.ContentResolution{ContentId: "other-playback", InternalName: "vod+otherhash", ArtifactHash: "otherhash"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a grant for another asset was accepted: %v", err)
	}
	err = s.enforceResolvePlaybackPolicy(context.Background(), req,
		&control.ContentResolution{ContentId: "chapter-playback", InternalName: "live+chapterhash", ArtifactHash: "chapterhash", ContentType: "live"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a grant admitted a live stream: %v", err)
	}
}
