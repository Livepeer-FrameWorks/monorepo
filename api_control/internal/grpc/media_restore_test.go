package grpc

import (
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"github.com/lib/pq"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const restoreTenantA, restoreTenantB = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"

// The retention answer reads only rows of the tenant the service names: customer
// A's recording asked about under B has no row. A customer's session is refused.
func TestResolveMediaRetentionKeepsCustomersApart(t *testing.T) {
	s, mock, done := placementServer(t)
	defer done()
	req := &commodorepb.ResolveMediaRetentionRequest{TenantId: restoreTenantB, Assets: []*commodorepb.MediaRetentionQuestion{
		{ArtifactHash: "hash-a", ArtifactType: "dvr", AnchorAt: timestamppb.Now()},
	}}
	if _, err := s.ResolveMediaRetention(ctxAs("user-b", restoreTenantB, "owner"), req); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a customer's session got a retention answer: %v", err)
	}
	mock.ExpectQuery("ListRetentionChoiceDVRs").WithArgs(restoreTenantB, pq.Array([]string{"hash-a"})).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	resp, err := s.ResolveMediaRetention(serviceCtx(), req)
	if err != nil || len(resp.GetAnswers()) != 1 || resp.GetAnswers()[0].GetRetentionUntil() != nil {
		t.Fatalf("answer = %v, %v", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A restore registers nothing for customer B from customer A's asset: the catalog
// is read under B, and the previous identity is refused because it is A's.
func TestRestoreExpiredMediaKeepsCustomersApart(t *testing.T) {
	s, mock, done := placementServer(t)
	defer done()
	req := &commodorepb.RestoreExpiredMediaRequest{
		TenantId: restoreTenantB, SourceClusterId: "cell-a",
		Retention: &commodorepb.MediaRetentionQuestion{ArtifactHash: "hash-a", ArtifactType: "dvr", AnchorAt: timestamppb.Now()},
		Assets:    []*commodorepb.ExpiredMedia{{ArtifactHash: "hash-a", ArtifactType: "dvr", ArtifactId: "id-a", CreatedAt: timestamppb.Now()}},
	}
	if _, err := s.RestoreExpiredMedia(ctxAs("user-b", restoreTenantB, "owner"), req); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a customer's session restored media: %v", err)
	}
	payload, err := proto.Marshal(&mediaauthoritypb.MediaObjectAuthority{TenantId: restoreTenantA, PlaybackId: "play-a", Object: &mediaauthoritypb.MediaObjectAuthority_Artifact{
		Artifact: &mediaauthoritypb.ArtifactAuthority{ArtifactId: "id-a", ArtifactHash: "hash-a"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("ListRetentionChoiceDVRs").WithArgs(restoreTenantB, pq.Array([]string{"hash-a"})).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectBegin()
	mock.ExpectExec("EnsureTenantAccountState").WithArgs(restoreTenantB).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("LockTenantAccountState").WithArgs(restoreTenantB).WillReturnRows(sqlmock.NewRows([]string{"closed_at"}).AddRow(nil))
	mock.ExpectExec("LockArtifactCreationIdentity").WithArgs(restoreTenantB + ":dvr:hash-a").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("GetRegisteredMediaPlaybackID").WithArgs(restoreTenantB, "hash-a").WillReturnRows(sqlmock.NewRows([]string{"playback_id"}))
	mock.ExpectQuery("ListMediaAuthorityPayloads").WithArgs("artifact:id-a").WillReturnRows(sqlmock.NewRows([]string{"payload"}).AddRow(payload))
	mock.ExpectRollback()
	if _, err := s.RestoreExpiredMedia(serviceCtx(), req); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("customer A's asset restored for customer B: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The deletions of a hash are named to a service only: they cross tenants. A
// stream's UUID is longer than any artifact hash and has no deletion.
func TestResolveDeletedArtifactAnswersServicesOnly(t *testing.T) {
	s, mock, done := placementServer(t)
	defer done()
	req := &commodorepb.ResolveDeletedArtifactRequest{ArtifactHash: "hash-a"}
	if _, err := s.ResolveDeletedArtifact(ctxAs("user-b", restoreTenantB, "owner"), req); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a customer's session got the deletions of a hash: %v", err)
	}
	deletedAt := time.Date(2026, 6, 3, 10, 0, 0, 0, time.UTC)
	if _, err := s.ResolveDeletedArtifact(serviceCtx(), &commodorepb.ResolveDeletedArtifactRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("deletions were read without a hash: %v", err)
	}
	streamKey := "0f6c5e1a-3d2b-4c8e-9f7a-1b2c3d4e5f60"
	if resp, err := s.ResolveDeletedArtifact(serviceCtx(), &commodorepb.ResolveDeletedArtifactRequest{ArtifactHash: streamKey}); err != nil || len(resp.GetDeleted()) != 0 {
		t.Fatalf("a stream's thumbnail key got %v, %v; want no deletion", resp, err)
	}
	mock.ExpectQuery("ListArtifactCatalogTombstonesByHash").WithArgs("hash-a").WillReturnRows(
		sqlmock.NewRows([]string{"tenant_id", "kind", "origin_cluster_id", "deleted_at"}).AddRow(restoreTenantA, "vod", "us-media", deletedAt))
	resp, err := s.ResolveDeletedArtifact(serviceCtx(), req)
	if err != nil || len(resp.GetDeleted()) != 1 {
		t.Fatalf("deletions = %v, %v", resp, err)
	}
	if got := resp.GetDeleted()[0]; got.GetTenantId() != restoreTenantA || got.GetKind() != "vod" || got.GetOriginClusterId() != "us-media" || !got.GetDeletedAt().AsTime().Equal(deletedAt) {
		t.Fatalf("deletion = %v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
