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
)

type storageAuditTestStore struct{ assetInspectTestStore }

func (s storageAuditTestStore) ListExportObjectsPage(context.Context, string, string) ([]storage.ListedObject, string, error) {
	return s.objects, "", nil
}

func TestOperatorStorageAuditOnlyEnqueuesProvenOrphans_RealPG(t *testing.T) {
	db := startFoghornGRPCRealPG(t)
	tenant := uuid.NewString()
	prefix := "vod/" + tenant + "/asset/asset.mkv"
	old := time.Now().Add(-30 * time.Hour)
	active, orphan, flight, young := prefix+".att-active", prefix+".att-orphan", prefix+".dtsh.att-flight", prefix+".att-young"
	unknown := "vod/" + tenant + "/missing/missing.mkv.att-unknown"
	store := storageAuditTestStore{assetInspectTestStore{objects: []storage.ListedObject{
		{Key: active, LastModified: old}, {Key: orphan, LastModified: old}, {Key: flight, LastModified: old},
		{Key: unknown, LastModified: old}, {Key: young, LastModified: time.Now()},
	}}}
	s := &FoghornGRPCServer{db: db, s3Client: store, logger: logging.NewLogger()}
	backend := s.localBackendID()
	if _, err := db.Exec(`INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,tenant_id,active_object_key,backend_id,status)
		VALUES ('asset','vod',$1,$2,$3,'ready')`, tenant, active, backend); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO foghorn.freeze_publication_ledger(object_key,artifact_hash,tenant_id,request_id,guarded,backend_id)
		VALUES($1,'asset',$2,'flight',true,$3)`, flight, tenant, backend); err != nil {
		t.Fatal(err)
	}
	ctx := diagnoseCtx("jwt", "operator", true)
	request := &foghornpb.AuditStorageAttemptsRequest{TenantId: tenant, Namespace: "vod"}
	for _, want := range []string{"orphan", "enqueued", "queued"} {
		page, err := s.AuditStorageAttempts(ctx, request)
		if err != nil || len(page.GetAttempts()) != 3 {
			t.Fatalf("audit: %v, %v", page, err)
		}
		roles := make(map[string]string)
		for _, attempt := range page.GetAttempts() {
			roles[attempt.GetObject().GetKey()] = attempt.GetObject().GetRole()
		}
		if roles[orphan] != want || roles[young] != "orphan" || roles[unknown] != "unattributed" {
			t.Fatalf("audit roles %v, wanted %s for the old orphan", roles, want)
		}
		request.Reclaim = true
	}
	var queued int
	if err := db.QueryRow(`SELECT COUNT(*) FROM foghorn.staging_cleanup_queue WHERE backend_id=$1`, backend).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("cleanup queue has %d entries, expected one (%v)", queued, err)
	}
}
