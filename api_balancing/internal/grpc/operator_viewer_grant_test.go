package grpc

import (
	"context"
	"database/sql"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/triggers"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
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

// IssueOperatorViewerGrant keeps customers apart: only a platform operator
// gets a grant; the asset is looked up under the tenant the request names, so
// customer A's asset named under customer B is not found; and a grant for A's
// asset admits no asset of B.
func TestIssueOperatorViewerGrantKeepsCustomersApart(t *testing.T) {
	const tenantA, tenantB = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	triggers.SetOperatorViewerGrantSecret([]byte("platform-secret"))
	t.Cleanup(func() { triggers.SetOperatorViewerGrantSecret(nil) })
	server, mock, done := newStatusServer(t, &fakeVodS3Client{})
	defer done()

	customer := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "user-b"), ctxkeys.KeyTenantID, tenantB)
	if _, err := server.IssueOperatorViewerGrant(customer, &foghornpb.IssueOperatorViewerGrantRequest{TenantId: tenantA, ArtifactHash: "hasha"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("customer B's session got a grant for customer A's asset: %v", err)
	}

	operator := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "op"), ctxkeys.KeyPlatformOperator, true)
	mock.ExpectQuery("GetInspectedAsset").WithArgs(tenantB, "hasha").WillReturnError(sql.ErrNoRows)
	if _, err := server.IssueOperatorViewerGrant(operator, &foghornpb.IssueOperatorViewerGrantRequest{TenantId: tenantB, ArtifactHash: "hasha"}); status.Code(err) != codes.NotFound {
		t.Fatalf("customer A's asset named under customer B: %v, want NotFound", err)
	}
	asset := readyChapter(server.localBackendID())
	asset.hash = "hasha"
	mock.ExpectQuery("GetInspectedAsset").WithArgs(tenantA, "hasha").WillReturnRows(asset.rows())
	resp, err := server.IssueOperatorViewerGrant(operator, &foghornpb.IssueOperatorViewerGrantRequest{TenantId: tenantA, ArtifactHash: "hasha"})
	if err != nil {
		t.Fatalf("operator grant for customer A's asset: %v", err)
	}
	if !triggers.OperatorViewerGrantAllows(nil, resp.GetToken(), "hasha", "s") {
		t.Fatal("the grant does not admit the asset it names")
	}
	if triggers.OperatorViewerGrantAllows(nil, resp.GetToken(), "hashb", "s") {
		t.Fatal("a grant for customer A's asset admitted customer B's asset")
	}
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
