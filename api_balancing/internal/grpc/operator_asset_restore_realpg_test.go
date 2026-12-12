//go:build schema_verify

package grpc

import (
	"context"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type restoreTestStore struct {
	assetInspectTestStore
	candidate string
	created   int
	size      int64
	completed bool
}

func (s *restoreTestStore) CreateMultipartUpload(_ context.Context, key, _ string) (string, error) {
	s.candidate = key
	s.created++
	return "multipart-id", nil
}

func (*restoreTestStore) GeneratePresignedUploadParts(_ string, _ string, count int, _ time.Duration) ([]storage.UploadPart, error) {
	return make([]storage.UploadPart, count), nil
}

func (s *restoreTestStore) HeadObjectInfo(context.Context, string) (bool, int64, string, error) {
	return s.completed, s.size, `"restored"`, nil
}

func (s *restoreTestStore) ListUploadedParts(context.Context, string, string) ([]storage.UploadedPart, error) {
	size, count, _ := storage.PlanServerMultipart(s.size)
	parts := make([]storage.UploadedPart, count)
	for i := range parts {
		parts[i] = storage.UploadedPart{PartNumber: i + 1, ETag: `"part"`, SizeBytes: min(size, s.size-int64(i)*size)}
	}
	return parts, nil
}

func (s *restoreTestStore) CompleteMultipartUpload(context.Context, string, string, []storage.CompletedPart) error {
	s.completed = true
	return nil
}

func (*restoreTestStore) BuildS3URL(key string) string { return "s3://test-bucket/prod/" + key }

func TestOperatorRestorePublishesImmutableLargeAsset_RealPG(t *testing.T) {
	db := startFoghornGRPCRealPG(t)
	store := &restoreTestStore{size: (5 << 30) + 99}
	s := &FoghornGRPCServer{db: db, s3Client: store, logger: logging.NewLogger()}
	tenant := uuid.NewString()
	canonical := "vod/" + tenant + "/asset/asset.mkv"
	previous, previousIndex := canonical+".att-old", canonical+".dtsh.att-old"
	if _, err := db.Exec(`INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,tenant_id,active_object_key,active_dtsh_key,backend_id,
			status,sync_status,format,size_bytes,dtsh_synced,dtsh_version,sync_object_key)
		VALUES ('asset','vod',$1,$2,$3,$4,'ready','synced','mkv',$5,true,9,$6)`, tenant, previous, previousIndex, s.localBackendID(), store.size, canonical); err != nil {
		t.Fatal(err)
	}
	ctx := diagnoseCtx("jwt", "operator", true)
	request := &foghornpb.BeginAssetRestoreRequest{TenantId: tenant, ArtifactHash: "asset", Sha256: strings.Repeat("a", 64), SizeBytes: store.size, Container: "mkv"}
	if _, err := s.BeginAssetRestore(t.Context(), request); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unauthenticated restore: %v", err)
	}
	plan, err := s.BeginAssetRestore(ctx, request)
	if err != nil || len(plan.GetPartUrls()) <= 64 || !strings.HasPrefix(store.candidate, canonical+".att-") {
		t.Fatalf("invalid multipart plan: %v, %v", plan, err)
	}
	if again, retryErr := s.BeginAssetRestore(ctx, request); retryErr != nil || store.created != 1 || again.GetAttemptId() != plan.GetAttemptId() {
		t.Fatalf("restore did not resume: %v, %v", again, retryErr)
	}
	finish := &foghornpb.CompleteAssetRestoreRequest{TenantId: tenant, ArtifactHash: "asset", AttemptId: plan.GetAttemptId()}
	if _, nodeErr := db.Exec(`INSERT INTO foghorn.artifact_nodes(artifact_hash,node_id,is_complete,is_orphaned) VALUES('asset','edge',true,false)`); nodeErr != nil {
		t.Fatal(nodeErr)
	}
	if _, finishErr := s.CompleteAssetRestore(ctx, finish); status.Code(finishErr) != codes.Aborted {
		t.Fatalf("published across an edge-copy race: %v", finishErr)
	}
	if _, nodeErr := db.Exec(`DELETE FROM foghorn.artifact_nodes WHERE artifact_hash='asset' AND node_id='edge'`); nodeErr != nil {
		t.Fatal(nodeErr)
	}
	for range 2 {
		result, finishErr := s.CompleteAssetRestore(ctx, finish)
		if finishErr != nil || result.GetActiveObjectKey() != store.candidate || result.GetSizeBytes() != store.size {
			t.Fatalf("restore publication: %v, %v", result, finishErr)
		}
	}
	var queued int
	if err = db.QueryRow(`SELECT COUNT(*) FROM foghorn.staging_cleanup_queue WHERE object_key IN ($1,$2)`, previous, previousIndex).Scan(&queued); err != nil || queued != 2 {
		t.Fatalf("cleanup for displaced media and index = %d, %v", queued, err)
	}
	var active string
	var indexVersion int64
	if err = db.QueryRow(`SELECT s3_key,(SELECT COALESCE(dtsh_version,0) FROM foghorn.artifacts WHERE artifact_hash='asset')
		FROM foghorn.vod_metadata WHERE artifact_hash='asset'`).Scan(&active, &indexVersion); err != nil || active != store.candidate || indexVersion != 0 {
		t.Fatalf("restored media %q index %d (%v)", active, indexVersion, err)
	}
}
