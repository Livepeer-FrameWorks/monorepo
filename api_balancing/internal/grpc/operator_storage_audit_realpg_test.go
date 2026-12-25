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

// The records audit reads each asset's Foghorn rows on the real schema: an artifact row's status, retain hold and
// purge anchor, a catalog tombstone, a stream's thumbnail cleanup obligation and an unfinished thumbnail attempt.
// It writes nothing.
func TestOperatorStorageAuditRecordsReadsFoghornRows_RealPG(t *testing.T) {
	db := startFoghornGRPCRealPG(t)
	tenant := uuid.NewString()
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := db.Exec(statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	exec(`INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,tenant_id,status,updated_at) VALUES
		('rec-live','dvr',$1,'completed',NOW()), ('rec-deleted','dvr',$1,'deleted',TIMESTAMP '2026-11-01 12:00:00'),
		('rec-now','dvr',$1,'recording',NOW())`, tenant)
	exec(`INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,tenant_id,status,operator_retain_until) VALUES
		('rec-held','dvr',$1,'completed',NOW() + INTERVAL '10 days')`, tenant)
	exec(`INSERT INTO foghorn.media_object_authority_projection(authority_id,authority_version,object_kind,tenant_id,internal_name,
		playback_id,lifecycle,playback_policy_kind,playback_policy,artifact_id,artifact_hash,artifact_kind,valid_until)
		VALUES ('auth-tomb',1,'artifact',$1,'tomb-internal','tomb-playback','tombstone','public','\x00','art-tomb','rec-tomb','dvr',NOW())`, tenant)
	exec(`INSERT INTO foghorn.stream_cleanup_obligation(asset_key,tenant_id,status) VALUES ('stream-deleted',$1,'pending'),('stream-cleaned',$1,'cleaned')`, tenant)
	exec(`INSERT INTO foghorn.thumbnail_task_assignment(attempt_id,tenant_id,asset_key,node_id,destination_cluster,status,claim_seq,expiry)
		VALUES ('att-flight',$1,'stream-flight','node','cluster','uploading',4503599627370500,NOW() + INTERVAL '1 hour')`, tenant)
	exec(`DELETE FROM foghorn.staging_cleanup_queue`)

	dvr := "dvr/" + tenant + "/stream/"
	ctx := diagnoseCtx("jwt", "operator", true)
	audit := func(namespace, filter string, objects ...string) map[string]*foghornpb.AuditedStorageAsset {
		t.Helper()
		listed := make([]storage.ListedObject, len(objects))
		for i, key := range objects {
			listed[i] = storage.ListedObject{Key: key, SizeBytes: 1}
		}
		s := &FoghornGRPCServer{db: db, s3Client: storageAuditTestStore{assetInspectTestStore{objects: listed}}, logger: logging.NewLogger()}
		page, err := s.AuditStorageAttempts(ctx, &foghornpb.AuditStorageAttemptsRequest{TenantId: filter, Namespace: namespace, Records: true})
		if err != nil {
			t.Fatalf("records audit of %s: %v", namespace, err)
		}
		out := map[string]*foghornpb.AuditedStorageAsset{}
		for _, a := range page.GetAssets() {
			out[a.GetAssetKey()] = a
		}
		return out
	}
	got := audit("dvr", tenant, dvr+"rec-live/a.ts", dvr+"rec-deleted/a.ts", dvr+"rec-now/a.ts", dvr+"rec-held/a.ts", dvr+"rec-tomb/a.ts", dvr+"rec-gone/a.ts")
	for asset, record := range map[string]string{
		"rec-live": "live", "rec-deleted": "deleted_awaiting_purge", "rec-now": "in_progress", "rec-held": "retained",
		"rec-tomb": "catalog_tombstone", "rec-gone": "no_record",
	} {
		if got[asset].GetRecord() != record {
			t.Fatalf("%s record = %q, want %q", asset, got[asset].GetRecord(), record)
		}
	}
	if eligible := got["rec-deleted"].GetPurgeEligibleAt(); eligible == nil || eligible.AsTime().Year() != 2026 || eligible.AsTime().Month() != time.December {
		t.Fatalf("deleted recording purge eligible at %v, want 30 days after 2026-11-01", eligible)
	}
	if got["rec-held"].GetRetainUntil() == nil {
		t.Fatal("held recording must report its retain hold")
	}
	thumbs := audit("thumbnails", tenant, "thumbnails/stream-deleted/poster.jpg", "thumbnails/stream-cleaned/poster.jpg",
		"thumbnails/stream-flight/.staging/att-flight/poster.jpg", "thumbnails/rec-live/poster.jpg", "thumbnails/nothing/poster.jpg")
	for asset, record := range map[string]string{
		"stream-deleted": "deleted_awaiting_purge", "stream-cleaned": "catalog_tombstone", "stream-flight": "in_progress", "rec-live": "live",
	} {
		if thumbs[asset].GetRecord() != record {
			t.Fatalf("thumbnail %s record = %q, want %q", asset, thumbs[asset].GetRecord(), record)
		}
	}
	if _, ok := thumbs["nothing"]; ok {
		t.Fatal("a thumbnail asset without a record names no tenant and must be left out of a tenant audit")
	}
	var queued int
	if err := db.QueryRow(`SELECT COUNT(*) FROM foghorn.staging_cleanup_queue`).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("the records audit enqueued %d objects (%v), want none", queued, err)
	}
}
