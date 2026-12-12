//go:build schema_verify

package grpc

import (
	"context"
	"testing"
	"time"

	"frameworks/api_balancing/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type tenantMediaExportTestStore struct {
	assetInspectTestStore
	prefixes []string
}

func (s *tenantMediaExportTestStore) ListExportObjectsPage(_ context.Context, prefix, _ string) ([]storage.ListedObject, string, error) {
	s.prefixes = append(s.prefixes, prefix)
	return []storage.ListedObject{{Key: prefix + "fixture.jpg", SizeBytes: 123, ETag: `"test-etag"`}}, "", nil
}

func (*tenantMediaExportTestStore) PresignExportObject(context.Context, storage.ListedObject, time.Duration) (string, error) {
	return "https://store.invalid/presigned", nil
}

func TestTenantMediaExport_RealPG(t *testing.T) {
	db := startFoghornGRPCRealPG(t)
	tenant, other := uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(`INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,tenant_id,has_thumbnails)
		VALUES('asset','vod',$1,true),('foreign','vod',$2,true)`, tenant, other); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO foghorn.stream_cleanup_obligation(asset_key,tenant_id,status)
		VALUES('stream-with-media',$1,'pending'),('cleaned-stream',$1,'cleaned')`, tenant); err != nil {
		t.Fatal(err)
	}
	store := &tenantMediaExportTestStore{}
	s := &FoghornGRPCServer{db: db, logger: logging.NewLogger(), s3Client: store}
	request := &foghornpb.ListTenantMediaExportRequest{TenantId: tenant, Namespace: "thumbnails"}
	ctx := diagnoseCtx("jwt", "operator", true)
	if _, err := s.ListTenantMediaExport(t.Context(), request); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unauthenticated grant: %v", err)
	}
	for _, key := range []string{"asset", "stream-with-media"} {
		page, err := s.ListTenantMediaExport(ctx, request)
		if err != nil || len(page.GetObjects()) != 1 || page.GetObjects()[0].GetKey() != "thumbnails/"+key+"/fixture.jpg" || page.GetNextCursor() == "" {
			t.Fatalf("thumbnail export %q: %v, %v", key, page, err)
		}
		request.Cursor = page.GetNextCursor()
	}
	page, err := s.ListTenantMediaExport(ctx, request)
	if err != nil || len(page.GetObjects()) != 0 || page.GetNextCursor() != "" {
		t.Fatalf("final page: %v, %v", page, err)
	}
	if len(store.prefixes) != 2 {
		t.Fatalf("listed unexpected prefixes: %v", store.prefixes)
	}
}
