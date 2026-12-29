//go:build schema_verify

package grpc

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type assetInspectTestStore struct {
	S3ClientInterface
	objects []storage.ListedObject
}

func (s assetInspectTestStore) ListObjectsPage(context.Context, string, string) ([]storage.ListedObject, string, error) {
	return s.objects, "", nil
}

func (assetInspectTestStore) ParseLocalS3URL(url string) (string, error) { return url, nil }
func (assetInspectTestStore) BackendDescriptor() (string, string, string, string) {
	return "test-bucket", "https://store.invalid", "test-region", "prod"
}

func TestInspectAsset_RealPG(t *testing.T) {
	db := startFoghornGRPCRealPG(t)
	tenant := uuid.NewString()
	prefix := "vod/" + tenant + "/asset/asset.mkv"
	objects := []storage.ListedObject{
		{Key: prefix + ".att-live", SizeBytes: 5 << 30}, {Key: prefix + ".dtsh.att-live"},
		{Key: prefix + ".att-orphan"}, {Key: prefix + ".staging.ongoing"},
		{Key: prefix + ".att-ledger"}, {Key: prefix + ".att-queued"},
	}
	s := &FoghornGRPCServer{db: db, logger: logging.NewLogger(), s3Client: assetInspectTestStore{objects: objects}}
	backend := s.localBackendID()
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := db.Exec(statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,tenant_id) VALUES('parent','dvr',$1)`, tenant)
	exec(`INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,tenant_id,backend_id,
		durable_backend_local,active_object_key,active_dtsh_key,dtsh_version,size_bytes,sync_object_key,dtsh_synced,duration_ms)
		VALUES('asset','vod',$1,$2,true,$3,$4,3,$5,$6,true,46800)`, tenant, backend, objects[0].Key, objects[1].Key, objects[0].SizeBytes, prefix)
	previousIndex := inspectStoredIndex
	inspectStoredIndex = func(_ context.Context, key, _, _ string, catalogMs int64) (int64, string, error) {
		if key != objects[1].Key || catalogMs != 46800 {
			t.Errorf("read index %q against %d ms", key, catalogMs)
		}
		return 12778, "stored index tracks end at 12778 ms, the media lasts 46800 ms", nil
	}
	t.Cleanup(func() { inspectStoredIndex = previousIndex })
	exec(`INSERT INTO foghorn.dvr_chapters(chapter_id,artifact_hash,mode,start_ms,end_ms,
		state,playback_id,playback_artifact_hash)
		VALUES('chapter','parent','fixed_interval',0,1000,'frozen','public-chapter','asset')`)
	exec(`INSERT INTO foghorn.artifact_nodes(artifact_hash,node_id,is_complete,is_orphaned)
		VALUES('asset','edge-complete',true,false),('asset','edge-orphan',true,true),('asset','edge-incomplete',false,false)`)
	exec(`INSERT INTO foghorn.freeze_publication_ledger(object_key,artifact_hash,tenant_id,request_id,guarded,backend_id)
		VALUES($1,'asset',$2,'other',true,$3)`, objects[4].Key, tenant, backend)
	exec(`INSERT INTO foghorn.staging_cleanup_queue(object_key,backend_id) VALUES($1,$2)`, objects[5].Key, backend)
	exec(`INSERT INTO foghorn.node_relay_caches(node_id,artifact_hash,asset_type,total_size_bytes,cached_bytes)
		VALUES('edge-cache','asset','vod',4096,64),('edge-cache','asset','upload',1,1)`)
	exec(`INSERT INTO foghorn.replaced_copy_drops(artifact_hash,node_id,tenant_id,current_size_bytes,request_id,outcome,reason,tell_count,relay_cache_bytes)
		VALUES('asset','edge-cache',$1,$2,'req','refused','lease held',3,64)`, tenant, objects[0].SizeBytes)
	previousOnline := inspectOnlineNodeIDs
	inspectOnlineNodeIDs = func() []string { return []string{"edge-cache"} }
	t.Cleanup(func() { inspectOnlineNodeIDs = previousOnline })
	ctx := diagnoseCtx("jwt", "operator", true)
	resp, err := s.InspectAsset(ctx, &foghornpb.InspectAssetRequest{TenantId: tenant, ArtifactHash: "asset", ChapterId: "chapter"})
	if err != nil || resp.GetArtifactType() != "chapter" || resp.GetDvrHash() != "parent" || resp.GetSizeBytes() != 5<<30 || resp.GetInventoryStatus() != "listed" {
		t.Fatalf("report %v, %v", resp, err)
	}
	if len(resp.GetChapters()) != 1 || resp.GetChapters()[0].GetPlaybackId() != "public-chapter" || len(resp.GetCachedNodes()) != 1 || resp.GetCachedNodes()[0] != "edge-complete" {
		t.Fatalf("relations %v", resp)
	}
	// Every listed node copy shows, with its size; the stored index is read
	// and judged against the media's duration.
	if len(resp.GetNodeCopies()) != 2 || resp.GetNodeCopies()[1].GetNodeId() != "edge-incomplete" || resp.GetNodeCopies()[1].GetComplete() {
		t.Fatalf("node copies %v", resp.GetNodeCopies())
	}
	// Relay caches and each node's answer to the drop of a previous version
	// show per node.
	if c := resp.GetRelayCaches(); len(c) != 1 || c[0].GetNodeId() != "edge-cache" || c[0].GetTotalSizeBytes() != 4096 || c[0].GetCachedBytes() != 64 {
		t.Fatalf("relay caches %v", c)
	}
	if d := resp.GetVersionDrops(); len(d) != 1 || d[0].GetNodeId() != "edge-cache" || d[0].GetOutcome() != "refused" || d[0].GetReason() != "lease held" ||
		d[0].GetTellCount() != 3 || !d[0].GetNodeOnline() || d[0].GetAnsweredAt() != nil {
		t.Fatalf("version drops %v", d)
	}
	if resp.GetDurationMs() != 46800 || resp.GetIndexEndMs() != 12778 || resp.GetIndexProblem() == "" {
		t.Fatalf("stored index end=%d problem=%q duration=%d; want the mismatch reported", resp.GetIndexEndMs(), resp.GetIndexProblem(), resp.GetDurationMs())
	}
	want := []string{"active", "index", "orphan", "staging", "in_flight", "queued"}
	if len(resp.GetObjects()) != len(want) {
		t.Fatalf("storage inventory %v", resp.GetObjects())
	}
	for i, obj := range resp.GetObjects() {
		if obj.GetRole() != want[i] {
			t.Fatalf("role for %q = %q, want %q", obj.GetKey(), obj.GetRole(), want[i])
		}
	}
	_, err = s.InspectAsset(ctx, &foghornpb.InspectAssetRequest{TenantId: uuid.NewString(), ArtifactHash: "asset"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("wrong tenant: %v", err)
	}
}
