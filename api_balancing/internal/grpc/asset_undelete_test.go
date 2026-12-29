package grpc

import (
	"context"
	"database/sql"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type refusingRestorer struct{ t *testing.T }

func (r refusingRestorer) RestoreExpiredMedia(context.Context, *commodorepb.RestoreExpiredMediaRequest) (*commodorepb.RestoreExpiredMediaResponse, error) {
	r.t.Error("media was registered")
	return nil, status.Error(codes.Internal, "unexpected")
}

// Only a platform operator undeletes, and the asset is looked up under the
// tenant the request names: customer A's asset named under B is not found.
func TestUndeleteAssetKeepsCustomersApart(t *testing.T) {
	const tenantA, tenantB = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	server, mock, done := newStatusServer(t, &fakeVodS3Client{})
	defer done()
	previous := expiredMediaRestorer
	expiredMediaRestorer = func() mediaRestorer { return refusingRestorer{t} }
	t.Cleanup(func() { expiredMediaRestorer = previous })

	customer := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "user-b"), ctxkeys.KeyTenantID, tenantB)
	if _, err := server.UndeleteAsset(customer, &foghornpb.UndeleteAssetRequest{TenantId: tenantA, ArtifactHash: "hasha", Apply: true}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("customer B's session undeleted customer A's asset: %v", err)
	}
	operator := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "op"), ctxkeys.KeyPlatformOperator, true)
	mock.ExpectQuery("IsTenantInactiveInCell").WithArgs(tenantB).WillReturnRows(sqlmock.NewRows([]string{"inactive"}).AddRow(false))
	mock.ExpectExec("ClassifyDeletedArtifacts").WithArgs(tenantB).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("ListUnattributedDeletions").WithArgs(tenantB, "", sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows([]string{"artifact_hash"}))
	mock.ExpectQuery("GetUndeleteCandidate").WithArgs(tenantB, "hasha").WillReturnError(sql.ErrNoRows)
	if _, err := server.UndeleteAsset(operator, &foghornpb.UndeleteAssetRequest{TenantId: tenantB, ArtifactHash: "hasha", Apply: true}); status.Code(err) != codes.NotFound {
		t.Fatalf("customer A's asset named under customer B: %v, want NotFound", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
