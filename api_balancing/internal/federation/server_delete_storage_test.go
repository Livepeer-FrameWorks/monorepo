package federation

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
)

// fakeDeleteS3Client captures Delete/DeletePrefix calls and lets a test
// inject errors. Only the methods used by DeleteStorageObjects need
// real behavior; everything else satisfies FederationS3Client with
// no-op stubs.
type fakeDeleteS3Client struct {
	fakeMintS3Client
	deleteCalls       []string
	deletePrefixCalls []string
	deleteErr         error
	deletePrefixErr   error
}

func (f *fakeDeleteS3Client) Delete(_ context.Context, key string) error {
	f.deleteCalls = append(f.deleteCalls, key)
	return f.deleteErr
}
func (f *fakeDeleteS3Client) DeletePrefix(_ context.Context, prefix string) (int, error) {
	f.deletePrefixCalls = append(f.deletePrefixCalls, prefix)
	return 0, f.deletePrefixErr
}

func newDeleteServer(t *testing.T, fake *fakeDeleteS3Client) (*FederationServer, sqlmock.Sqlmock) {
	t.Helper()
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { mockDB.Close() })
	cfg := FederationServerConfig{
		Logger:                   logging.NewLogger(),
		ClusterID:                "platform-eu",
		DB:                       mockDB,
		S3Client:                 fake,
		AllowFederationMutations: true, // exercise the enabled provider-federation path
		LocalS3Backing: S3Backing{
			Bucket:   "frameworks",
			Endpoint: "https://s3.example.com",
			Region:   "us-east-1",
		},
		IsServedCluster: func(id string) bool { return id == "platform-eu" },
		AdvertisedBacking: func(_ context.Context, _, clusterID string) (S3Backing, BackingState) {
			if clusterID == "platform-eu" {
				return S3Backing{Bucket: "frameworks", Endpoint: "https://s3.example.com", Region: "us-east-1"}, BackingDedicated
			}
			return S3Backing{}, BackingNone
		},
	}
	return NewFederationServer(cfg), mock
}

// expectTenantMatch queues the fail-closed tenant cross-check DeleteStorageObjects runs before deleting.
func expectTenantMatch(mock sqlmock.Sqlmock, hash, tenant string) {
	mock.ExpectQuery(`SELECT tenant_id FROM foghorn.artifacts WHERE artifact_hash = \$1`).
		WithArgs(hash).
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow(tenant))
}

// The zero-value gate fails closed before tenant, shape, or S3 work when federation is disabled.
func TestDeleteStorageObjects_DisabledByDefault(t *testing.T) {
	fake := &fakeDeleteS3Client{}
	mockDB, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { mockDB.Close() })
	srv := NewFederationServer(FederationServerConfig{
		Logger: logging.NewLogger(), ClusterID: "platform-eu", DB: mockDB, S3Client: fake,
		IsServedCluster: func(id string) bool { return id == "platform-eu" },
		// AllowFederationMutations omitted → false.
	})
	resp, err := srv.DeleteStorageObjects(serviceAuthContext(), &foghornfederationpb.DeleteStorageObjectsRequest{
		TenantId: "tenant-a", TargetClusterId: "platform-eu", ArtifactType: "vod", ArtifactHash: "v1",
		Target: &foghornfederationpb.DeleteStorageObjectsRequest_S3Key{S3Key: "vod/tenant-a/v1/m.mp4"},
	})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if resp.GetAccepted() {
		t.Fatal("cross-cluster delete must be rejected when disabled")
	}
	if resp.GetReason() != "federation_mutations_disabled" {
		t.Errorf("reason = %q, want federation_mutations_disabled", resp.GetReason())
	}
	if len(fake.deleteCalls) != 0 {
		t.Error("no S3 deletion may occur when disabled")
	}
}

func TestDeleteStorageObjects_RequiresServiceAuth(t *testing.T) {
	srv, _ := newDeleteServer(t, &fakeDeleteS3Client{})
	_, err := srv.DeleteStorageObjects(context.Background(), &foghornfederationpb.DeleteStorageObjectsRequest{
		TenantId:        "tenant-a",
		TargetClusterId: "platform-eu",
		ArtifactType:    "vod",
		ArtifactHash:    "v1",
		Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Key{S3Key: "vod/tenant-a/v1/m.mp4"},
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied, got %v", err)
	}
}

func TestDeleteStorageObjects_RejectsTargetWeDoNotOwn(t *testing.T) {
	srv, _ := newDeleteServer(t, &fakeDeleteS3Client{})
	resp, err := srv.DeleteStorageObjects(serviceAuthContext(), &foghornfederationpb.DeleteStorageObjectsRequest{
		TenantId:        "tenant-a",
		TargetClusterId: "selfhost-x",
		ArtifactType:    "vod",
		ArtifactHash:    "v1",
		Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Key{S3Key: "vod/tenant-a/v1/m.mp4"},
	})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if resp.GetAccepted() {
		t.Fatalf("expected accepted=false for unowned cluster")
	}
	if resp.GetReason() != "storage_not_owned_here" {
		t.Errorf("reason = %q", resp.GetReason())
	}
}

func TestDeleteStorageObjects_VODSuccess(t *testing.T) {
	fake := &fakeDeleteS3Client{}
	srv, mock := newDeleteServer(t, fake)
	expectTenantMatch(mock, "v1", "tenant-a")
	resp, err := srv.DeleteStorageObjects(serviceAuthContext(), &foghornfederationpb.DeleteStorageObjectsRequest{
		TenantId:        "tenant-a",
		TargetClusterId: "platform-eu",
		ArtifactType:    "vod",
		ArtifactHash:    "v1",
		Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Key{S3Key: "vod/tenant-a/v1/m.mp4"},
	})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if !resp.GetAccepted() {
		t.Fatalf("expected accepted=true, got reason=%q", resp.GetReason())
	}
	if got := fake.deleteCalls; len(got) != 1 || got[0] != "vod/tenant-a/v1/m.mp4" {
		t.Errorf("deleteCalls = %v", got)
	}
}

func TestDeleteStorageObjects_DVRSuccess(t *testing.T) {
	fake := &fakeDeleteS3Client{}
	srv, mock := newDeleteServer(t, fake)
	expectTenantMatch(mock, "d1", "tenant-a")
	resp, err := srv.DeleteStorageObjects(serviceAuthContext(), &foghornfederationpb.DeleteStorageObjectsRequest{
		TenantId:        "tenant-a",
		TargetClusterId: "platform-eu",
		ArtifactType:    "dvr",
		ArtifactHash:    "d1",
		Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Prefix{S3Prefix: "dvr/tenant-a/stream-x/d1"},
	})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if !resp.GetAccepted() {
		t.Fatalf("expected accepted=true, got reason=%q", resp.GetReason())
	}
	if got := fake.deletePrefixCalls; len(got) != 1 || got[0] != "dvr/tenant-a/stream-x/d1" {
		t.Errorf("deletePrefixCalls = %v", got)
	}
}

func TestDeleteStorageObjects_ThumbnailSuccess(t *testing.T) {
	fake := &fakeDeleteS3Client{}
	srv, mock := newDeleteServer(t, fake)
	expectTenantMatch(mock, "asset-1", "tenant-a")
	resp, err := srv.DeleteStorageObjects(serviceAuthContext(), &foghornfederationpb.DeleteStorageObjectsRequest{
		TenantId:        "tenant-a",
		TargetClusterId: "platform-eu",
		ArtifactType:    "thumbnail",
		ArtifactHash:    "asset-1",
		Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Prefix{S3Prefix: "thumbnails/asset-1/"},
	})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if !resp.GetAccepted() {
		t.Fatalf("expected accepted=true, got reason=%q", resp.GetReason())
	}
	if got := fake.deletePrefixCalls; len(got) != 1 || got[0] != "thumbnails/asset-1/" {
		t.Errorf("deletePrefixCalls = %v", got)
	}
}

func TestDeleteStorageObjects_InvalidTargetShape(t *testing.T) {
	cases := []struct {
		name string
		req  *foghornfederationpb.DeleteStorageObjectsRequest
	}{
		{
			"clip key in different tenant namespace",
			&foghornfederationpb.DeleteStorageObjectsRequest{
				TenantId:        "tenant-a",
				TargetClusterId: "platform-eu",
				ArtifactType:    "clip",
				ArtifactHash:    "c1",
				Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Key{S3Key: "clips/tenant-b/stream/c1.mp4"},
			},
		},
		{
			"vod key not under vod/<tenant>/",
			&foghornfederationpb.DeleteStorageObjectsRequest{
				TenantId:        "tenant-a",
				TargetClusterId: "platform-eu",
				ArtifactType:    "vod",
				ArtifactHash:    "v1",
				Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Key{S3Key: "garbage/key"},
			},
		},
		{
			"dvr prefix in different tenant namespace",
			&foghornfederationpb.DeleteStorageObjectsRequest{
				TenantId:        "tenant-a",
				TargetClusterId: "platform-eu",
				ArtifactType:    "dvr",
				ArtifactHash:    "d1",
				Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Prefix{S3Prefix: "dvr/tenant-b/stream/d1"},
			},
		},
		{
			"clip key targets a different artifact in same tenant",
			&foghornfederationpb.DeleteStorageObjectsRequest{
				TenantId:        "tenant-a",
				TargetClusterId: "platform-eu",
				ArtifactType:    "clip",
				ArtifactHash:    "c1",
				Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Key{S3Key: "clips/tenant-a/stream/c2.mp4"},
			},
		},
		{
			"clip key without extension",
			&foghornfederationpb.DeleteStorageObjectsRequest{
				TenantId:        "tenant-a",
				TargetClusterId: "platform-eu",
				ArtifactType:    "clip",
				ArtifactHash:    "c1",
				Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Key{S3Key: "clips/tenant-a/stream/c1"},
			},
		},
		{
			"vod key targets a different artifact in same tenant",
			&foghornfederationpb.DeleteStorageObjectsRequest{
				TenantId:        "tenant-a",
				TargetClusterId: "platform-eu",
				ArtifactType:    "vod",
				ArtifactHash:    "v1",
				Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Key{S3Key: "vod/tenant-a/v2/movie.mp4"},
			},
		},
		{
			"vod key without filename component (tenant-wide attempt)",
			&foghornfederationpb.DeleteStorageObjectsRequest{
				TenantId:        "tenant-a",
				TargetClusterId: "platform-eu",
				ArtifactType:    "vod",
				ArtifactHash:    "v1",
				Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Key{S3Key: "vod/tenant-a/v1"},
			},
		},
		{
			"dvr prefix targets a different artifact in same tenant",
			&foghornfederationpb.DeleteStorageObjectsRequest{
				TenantId:        "tenant-a",
				TargetClusterId: "platform-eu",
				ArtifactType:    "dvr",
				ArtifactHash:    "d1",
				Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Prefix{S3Prefix: "dvr/tenant-a/stream/d2"},
			},
		},
		{
			"thumbnail prefix targets a different artifact",
			&foghornfederationpb.DeleteStorageObjectsRequest{
				TenantId:        "tenant-a",
				TargetClusterId: "platform-eu",
				ArtifactType:    "thumbnail",
				ArtifactHash:    "asset-1",
				Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Prefix{S3Prefix: "thumbnails/asset-2/"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeDeleteS3Client{}
			srv, _ := newDeleteServer(t, fake)
			resp, err := srv.DeleteStorageObjects(serviceAuthContext(), tc.req)
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if resp.GetAccepted() {
				t.Fatalf("expected accepted=false")
			}
			if resp.GetReason() != "invalid_target_shape" {
				t.Errorf("reason = %q, want invalid_target_shape", resp.GetReason())
			}
			if len(fake.deleteCalls)+len(fake.deletePrefixCalls) != 0 {
				t.Errorf("S3 must not be touched on shape rejection")
			}
		})
	}
}

func TestDeleteStorageObjects_MissingTarget(t *testing.T) {
	srv, _ := newDeleteServer(t, &fakeDeleteS3Client{})
	resp, err := srv.DeleteStorageObjects(serviceAuthContext(), &foghornfederationpb.DeleteStorageObjectsRequest{
		TenantId:        "tenant-a",
		TargetClusterId: "platform-eu",
		ArtifactType:    "vod",
		ArtifactHash:    "v1",
		// no Target oneof set
	})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if resp.GetAccepted() {
		t.Fatalf("expected accepted=false")
	}
	if resp.GetReason() != "missing_target" {
		t.Errorf("reason = %q", resp.GetReason())
	}
}

func TestDeleteStorageObjects_TenantMismatchAgainstLocalRow(t *testing.T) {
	fake := &fakeDeleteS3Client{}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	cfg := FederationServerConfig{
		Logger:    logging.NewLogger(),
		ClusterID: "platform-eu",
		DB:        db,
		S3Client:  fake,
		LocalS3Backing: S3Backing{
			Bucket: "frameworks", Endpoint: "https://s3.example.com", Region: "us-east-1",
		},
		IsServedCluster: func(id string) bool { return id == "platform-eu" },
		AdvertisedBacking: func(_ context.Context, _, clusterID string) (S3Backing, BackingState) {
			if clusterID == "platform-eu" {
				return S3Backing{Bucket: "frameworks", Endpoint: "https://s3.example.com", Region: "us-east-1"}, BackingDedicated
			}
			return S3Backing{}, BackingNone
		},
		AllowFederationMutations: true, // exercise the enabled path's tenant cross-check
	}
	srv := NewFederationServer(cfg)

	rows := sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-other")
	mock.ExpectQuery("FROM foghorn.artifacts WHERE artifact_hash").WillReturnRows(rows)

	resp, err := srv.DeleteStorageObjects(serviceAuthContext(), &foghornfederationpb.DeleteStorageObjectsRequest{
		TenantId:        "tenant-a",
		TargetClusterId: "platform-eu",
		ArtifactType:    "vod",
		ArtifactHash:    "v1",
		Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Key{S3Key: "vod/tenant-a/v1/m.mp4"},
	})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if resp.GetAccepted() {
		t.Fatalf("expected accepted=false")
	}
	if resp.GetReason() != "tenant_mismatch" {
		t.Errorf("reason = %q", resp.GetReason())
	}
	if len(fake.deleteCalls) != 0 {
		t.Errorf("S3 must not be deleted on tenant mismatch")
	}
}

func TestDeleteStorageObjects_S3ErrorPropagates(t *testing.T) {
	fake := &fakeDeleteS3Client{deleteErr: errors.New("503 throttled")}
	srv, mock := newDeleteServer(t, fake)
	expectTenantMatch(mock, "v1", "tenant-a")
	resp, err := srv.DeleteStorageObjects(serviceAuthContext(), &foghornfederationpb.DeleteStorageObjectsRequest{
		TenantId:        "tenant-a",
		TargetClusterId: "platform-eu",
		ArtifactType:    "vod",
		ArtifactHash:    "v1",
		Target:          &foghornfederationpb.DeleteStorageObjectsRequest_S3Key{S3Key: "vod/tenant-a/v1/m.mp4"},
	})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if resp.GetAccepted() {
		t.Fatalf("expected accepted=false on s3 error")
	}
	if resp.GetReason() != "s3_error" {
		t.Errorf("reason = %q", resp.GetReason())
	}
}
