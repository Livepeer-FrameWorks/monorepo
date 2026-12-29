//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type repairFixture struct {
	db     *sql.DB
	server *FoghornGRPCServer
	store  *restoreTestStore
	tenant string
}

func newRepairFixture(t *testing.T, repairedSize int64) *repairFixture {
	t.Helper()
	db := startFoghornGRPCRealPG(t)
	store := &restoreTestStore{size: repairedSize}
	return &repairFixture{db: db, server: &FoghornGRPCServer{db: db, s3Client: store, logger: logging.NewLogger()}, store: store, tenant: uuid.NewString()}
}

func (f *repairFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
}

// insertStoredVOD stores a ready, indexed VOD of storedSize. A chapter state
// makes it the playback artifact of a chapter whose last finalize ran on
// finalizeNode.
func (f *repairFixture) insertStoredVOD(t *testing.T, hash, artifactType string, storedSize int64, chapterState, finalizeNode string) string {
	t.Helper()
	canonical := "vod/" + f.tenant + "/" + hash + "/" + hash + ".mkv"
	if artifactType == "clip" {
		canonical = "clips/" + f.tenant + "/" + hash + "/" + hash + ".mkv"
	}
	origin := sql.NullString{}
	if chapterState != "" {
		origin = sql.NullString{String: "dvr_chapter", Valid: true}
	}
	f.exec(t, `INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,tenant_id,active_object_key,active_dtsh_key,backend_id,
			status,sync_status,format,size_bytes,duration_ms,duration_seconds,dtsh_synced,dtsh_version,sync_object_key,
			durable_backend_local,origin_type,internal_name)
		VALUES ($1,$2,$3,$4,$5,$6,'ready','synced','mkv',$7,600000,600,true,9,$8,true,$9,$1)`,
		hash, artifactType, f.tenant, canonical+".att-old", canonical+".dtsh.att-old", f.server.localBackendID(), storedSize, canonical, origin)
	if artifactType == "vod" {
		f.exec(t, `INSERT INTO foghorn.vod_metadata(artifact_hash,s3_key,duration_ms) VALUES ($1,$2,600000)`, hash, canonical+".att-old")
	}
	if chapterState != "" {
		parent := hash + "-dvr"
		f.exec(t, `INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,tenant_id,status) VALUES ($1,'dvr',$2,'completed')`, parent, f.tenant)
		f.exec(t, `INSERT INTO foghorn.dvr_chapters(chapter_id,artifact_hash,mode,start_ms,end_ms,state,playback_artifact_hash,
				last_finalize_node_id,last_finalize_ended_at)
			VALUES ($1,$2,'fixed_interval',0,600000,$3,$4,NULLIF($5,''),NOW() - INTERVAL '1 day')`,
			hash+"-ch", parent, chapterState, hash, finalizeNode)
	}
	return canonical
}

// mediaKey is the asset's current media object key, which an index claim names.
func (f *repairFixture) mediaKey(t *testing.T, hash string) string {
	t.Helper()
	var key string
	if err := f.db.QueryRowContext(t.Context(), `SELECT COALESCE(NULLIF(active_object_key, ''), sync_object_key, '') FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&key); err != nil {
		t.Fatal(err)
	}
	return key
}

func (f *repairFixture) addEdgeCopy(t *testing.T, hash, node string, size int64) {
	t.Helper()
	f.exec(t, `INSERT INTO foghorn.artifact_nodes(artifact_hash,node_id,file_path,size_bytes,is_complete,is_orphaned,role)
		VALUES ($1,$2,$3,$4,true,false,'cache')`, hash, node, "/data/vod/"+hash+".mkv", size)
}

func (f *repairFixture) begin(hash string, size int64, repair bool) (*foghornpb.BeginAssetRestoreResponse, error) {
	return f.server.BeginAssetRestore(diagnoseCtx("jwt", "operator", true), &foghornpb.BeginAssetRestoreRequest{
		TenantId: f.tenant, ArtifactHash: hash, Sha256: strings.Repeat("b", 64), SizeBytes: size, Container: "mkv", Repair: repair,
	})
}

// A chapter whose stored media is truncated takes a repaired file of another
// size while an edge still holds the truncated copy. The published asset
// carries the repaired size and duration, every view of it follows, and
// neither the edge's truncated copy nor an index built from the previous
// media can be paired with the repaired media.
func TestOperatorRepairPublishesResizedChapterOverEdgeCopy_RealPG(t *testing.T) {
	const stored, repaired = int64(1000), int64(1500)
	f := newRepairFixture(t, repaired)
	f.insertStoredVOD(t, "chapter", "vod", stored, "frozen", "edge-a")
	f.addEdgeCopy(t, "chapter", "edge-a", stored)
	previousKey := f.mediaKey(t, "chapter")

	if _, err := f.begin("chapter", repaired, false); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a restore of another size without repair: %v", err)
	}
	plan, err := f.begin("chapter", repaired, true)
	if err != nil {
		t.Fatalf("repair of a different size was refused: %v", err)
	}
	result, err := f.server.CompleteAssetRestore(diagnoseCtx("jwt", "operator", true), &foghornpb.CompleteAssetRestoreRequest{
		TenantId: f.tenant, ArtifactHash: "chapter", AttemptId: plan.GetAttemptId(), DurationMs: 900000,
	})
	if err != nil || result.GetSizeBytes() != repaired {
		t.Fatalf("repair publication: %v, %v", result, err)
	}

	var size, durationMs, metaDurationMs int64
	var durationSeconds int
	var activeIndex sql.NullString
	var indexed bool
	if err = f.db.QueryRowContext(t.Context(), `SELECT a.size_bytes, a.duration_ms, a.duration_seconds, v.duration_ms, a.active_dtsh_key, COALESCE(a.dtsh_synced,false)
		FROM foghorn.artifacts a JOIN foghorn.vod_metadata v ON v.artifact_hash = a.artifact_hash WHERE a.artifact_hash = 'chapter'`).
		Scan(&size, &durationMs, &durationSeconds, &metaDurationMs, &activeIndex, &indexed); err != nil {
		t.Fatal(err)
	}
	if size != repaired || durationMs != 900000 || durationSeconds != 900 || metaDurationMs != 900000 || activeIndex.Valid || indexed {
		t.Fatalf("published asset size %d duration %d/%ds metadata duration %d index %v synced %t",
			size, durationMs, durationSeconds, metaDurationMs, activeIndex, indexed)
	}
	var lifecycleSize string
	if err = f.db.QueryRowContext(t.Context(), `SELECT payload->>'sizeBytes' FROM foghorn.artifact_event_outbox
		WHERE event_kind = 'vod_lifecycle' AND artifact_id = 'chapter'`).Scan(&lifecycleSize); err != nil || lifecycleSize != "1500" {
		t.Fatalf("lifecycle with the repaired size = %q, %v", lifecycleSize, err)
	}

	q := foghorndb.New(f.db)
	superseded, err := q.ListSupersededChapterCopies(t.Context(), foghorndb.ListSupersededChapterCopiesParams{
		NodeID: "edge-a", ArtifactHashes: []string{"chapter"}, ReportedSizes: []int64{stored},
	})
	if err != nil || len(superseded) != 1 || superseded[0].CurrentSizeBytes != repaired {
		t.Fatalf("the finalize node's truncated copy is not a previous version: %v, %v", superseded, err)
	}
	reported, err := q.GetReportedMediaIndex(t.Context(), foghorndb.GetReportedMediaIndexParams{ArtifactHash: "chapter", NodeID: "edge-a"})
	if err != nil || reported.NodeHasMedia {
		t.Fatalf("a copy of the previous size counts as the media an index describes: %+v, %v", reported, err)
	}
	claim := func(node, request string) bool {
		t.Helper()
		_, claimErr := q.ClaimDtshAttempt(t.Context(), foghorndb.ClaimDtshAttemptParams{
			ArtifactHash: "chapter", TenantID: f.tenant, MediaKey: f.mediaKey(t, "chapter"),
			DtshSyncRequestID: sql.NullString{String: request, Valid: true}, DtshSyncNodeID: sql.NullString{String: node, Valid: true},
		})
		if claimErr != nil && !errors.Is(claimErr, sql.ErrNoRows) {
			t.Fatal(claimErr)
		}
		// Each claim is judged alone: a granted one is released again.
		f.exec(t, `UPDATE foghorn.artifacts SET dtsh_status = NULL, dtsh_sync_request_id = NULL, dtsh_sync_node_id = NULL
			WHERE artifact_hash = 'chapter'`)
		return claimErr == nil
	}
	if claim("edge-a", "dtsh-old-copy") {
		t.Fatal("the node holding the truncated copy may upload its index for the repaired media")
	}
	f.exec(t, `INSERT INTO foghorn.processing_jobs(job_id,tenant_id,artifact_hash,job_type,status,processing_node_id,created_at,completed_at,source_params)
		VALUES (gen_random_uuid(),$1,'chapter','index','completed','proc-before',NOW() - INTERVAL '10 minutes',NOW(),jsonb_build_object('index_media_key',$2::text))`, f.tenant, previousKey)
	if claim("proc-before", "dtsh-before") {
		t.Fatal("an index job queued before the repair may upload the previous media's index")
	}
	f.exec(t, `INSERT INTO foghorn.processing_jobs(job_id,tenant_id,artifact_hash,job_type,status,processing_node_id,created_at,completed_at,source_params)
		VALUES (gen_random_uuid(),$1,'chapter','index','completed','proc-after',NOW() + INTERVAL '1 second',NOW(),jsonb_build_object('index_media_key',$2::text))`, f.tenant, f.mediaKey(t, "chapter"))
	if !claim("proc-after", "dtsh-after") {
		t.Fatal("an index job queued after the repair cannot store the repaired media's index")
	}
}

// Repair only replaces media whose previous copies the platform can drop:
// a chapter's whose every copy has a known size. The drop names the published
// object, so a copy of the repaired or the stored size is dropped like any
// other. Otherwise repair waits and says for what.
func TestOperatorRepairRefusesWhatEdgesCannotTellApart_RealPG(t *testing.T) {
	const stored, repaired = int64(1000), int64(1500)
	f := newRepairFixture(t, repaired)
	f.insertStoredVOD(t, "upload", "vod", stored, "", "")
	f.addEdgeCopy(t, "upload", "edge-a", stored)
	f.insertStoredVOD(t, "clip", "clip", stored, "", "")
	f.insertStoredVOD(t, "refinalizing", "vod", stored, "closed", "edge-a")
	f.insertStoredVOD(t, "unknownsize", "vod", stored, "frozen", "edge-a")
	f.addEdgeCopy(t, "unknownsize", "edge-b", 0)
	f.insertStoredVOD(t, "samesize", "vod", stored, "frozen", "edge-a")
	f.addEdgeCopy(t, "samesize", "edge-b", repaired)
	f.insertStoredVOD(t, "storedsize", "vod", stored, "frozen", "edge-a")
	f.addEdgeCopy(t, "storedsize", "edge-b", stored)

	for _, tc := range []struct {
		hash, message string
	}{
		{"upload", "until no edge holds a complete copy"},
		{"clip", "not clips"},
		{"refinalizing", "being finalized again"},
		{"unknownsize", "until no edge holds a complete copy of unknown size"},
	} {
		if _, err := f.begin(tc.hash, repaired, true); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), tc.message) {
			t.Fatalf("repair of %s: %v, want %q", tc.hash, err, tc.message)
		}
	}
	var dropSize uint64
	var dropVersion string
	previousDrop := replaceNodeArtifactVersion
	replaceNodeArtifactVersion = func(_ context.Context, _, _ string, size uint64, objectVersion string) map[string]error {
		dropSize, dropVersion = size, objectVersion
		return nil
	}
	t.Cleanup(func() { replaceNodeArtifactVersion = previousDrop })
	previousVersion := control.ObjectVersion(f.mediaKey(t, "samesize"))
	sameSize, err := f.begin("samesize", repaired, true)
	if err != nil {
		t.Fatalf("repair of a chapter with an edge copy of the repaired size: %v", err)
	}
	if _, err = f.server.CompleteAssetRestore(diagnoseCtx("jwt", "operator", true), &foghornpb.CompleteAssetRestoreRequest{
		TenantId: f.tenant, ArtifactHash: "samesize", AttemptId: sameSize.GetAttemptId()}); err != nil {
		t.Fatalf("publish of a repair of the size an edge copy has: %v", err)
	}
	// The edge copy has the repaired size; the drop tells it apart by the
	// published object.
	if published := control.ObjectVersion(f.mediaKey(t, "samesize")); dropSize != uint64(repaired) || dropVersion != published || published == previousVersion {
		t.Fatalf("drop named size %d version %q, want %d and the published object %q replacing %q", dropSize, dropVersion, repaired, published, previousVersion)
	}
	if _, err := f.begin("storedsize", stored, true); err != nil {
		t.Fatalf("repair of a chapter at its stored size over an edge copy: %v", err)
	}

	f.exec(t, `DELETE FROM foghorn.artifact_nodes WHERE artifact_hash = 'upload'`)
	plan, err := f.begin("upload", repaired, true)
	if err != nil {
		t.Fatalf("repair of a storage-only VOD: %v", err)
	}
	f.addEdgeCopy(t, "upload", "edge-a", stored)
	finish := &foghornpb.CompleteAssetRestoreRequest{TenantId: f.tenant, ArtifactHash: "upload", AttemptId: plan.GetAttemptId()}
	if _, err = f.server.CompleteAssetRestore(diagnoseCtx("jwt", "operator", true), finish); status.Code(err) != codes.Aborted {
		t.Fatalf("a VOD repair published across an edge copy gained during upload: %v", err)
	}
	f.exec(t, `DELETE FROM foghorn.artifact_nodes WHERE artifact_hash = 'upload'`)
	if result, finishErr := f.server.CompleteAssetRestore(diagnoseCtx("jwt", "operator", true), finish); finishErr != nil || result.GetSizeBytes() != repaired {
		t.Fatalf("storage-only VOD repair: %v, %v", result, finishErr)
	}
}

// A published repair records the repaired file's size and duration wherever
// the catalog, metadata and lifecycle views read them.
func TestOperatorRepairPublishesRepairedSizeAndDuration_RealPG(t *testing.T) {
	const stored, repaired = int64(1000), int64(1500)
	f := newRepairFixture(t, repaired)
	canonical := f.insertStoredVOD(t, "chapter", "vod", stored, "frozen", "edge-a")
	attempt := uuid.NewString()
	reservation := foghorndb.ReserveOperatorAssetRestoreParams{
		TenantID: f.tenant, ArtifactHash: "chapter", Sha256: strings.Repeat("c", 64), AttemptID: attempt,
		SourceSizeBytes: repaired, BackendID: f.server.localBackendID(), PreviousObjectKey: canonical + ".att-old",
		CandidateKey: canonical + ".att-" + attempt, ActorUserID: "operator", ExpiresAt: time.Now().Add(time.Hour),
	}
	if err := f.server.startOperatorRestore(t.Context(), reservation, "mkv"); err != nil {
		t.Fatal(err)
	}
	result, err := f.server.CompleteAssetRestore(diagnoseCtx("jwt", "operator", true), &foghornpb.CompleteAssetRestoreRequest{
		TenantId: f.tenant, ArtifactHash: "chapter", AttemptId: attempt, DurationMs: 900000,
	})
	if err != nil || result.GetSizeBytes() != repaired {
		t.Fatalf("repair publication: %v, %v", result, err)
	}
	var size, durationMs, metaDurationMs int64
	if err = f.db.QueryRowContext(t.Context(), `SELECT a.size_bytes, a.duration_ms, v.duration_ms FROM foghorn.artifacts a
		JOIN foghorn.vod_metadata v ON v.artifact_hash = a.artifact_hash WHERE a.artifact_hash = 'chapter'`).
		Scan(&size, &durationMs, &metaDurationMs); err != nil {
		t.Fatal(err)
	}
	if size != repaired || durationMs != 900000 || metaDurationMs != 900000 {
		t.Fatalf("published size %d duration %d metadata duration %d", size, durationMs, metaDurationMs)
	}
	var lifecycleSize string
	if err = f.db.QueryRowContext(t.Context(), `SELECT payload->>'sizeBytes' FROM foghorn.artifact_event_outbox
		WHERE event_kind = 'vod_lifecycle' AND artifact_id = 'chapter'`).Scan(&lifecycleSize); err != nil || lifecycleSize != "1500" {
		t.Fatalf("lifecycle with the repaired size = %q, %v", lifecycleSize, err)
	}
}

// Once a restore has published media of another size, a node copy of the
// previous size is a previous version even on the node that finalized the
// chapter, and no index built from the previous media can be stored for the
// new media: not from such a copy, and not from an index job queued before
// the publish.
func TestRepairedMediaFencesPreviousIndexAndCopies_RealPG(t *testing.T) {
	const stored, repaired = int64(1000), int64(1500)
	f := newRepairFixture(t, repaired)
	f.insertStoredVOD(t, "chapter", "vod", repaired, "frozen", "edge-a")
	f.addEdgeCopy(t, "chapter", "edge-a", stored)
	f.exec(t, `UPDATE foghorn.artifacts SET dtsh_synced = false, dtsh_version = NULL, active_dtsh_key = NULL WHERE artifact_hash = 'chapter'`)
	previousKey := "vod/" + f.tenant + "/chapter/chapter.mkv.att-before-restore"
	f.exec(t, `INSERT INTO foghorn.processing_jobs(job_id,tenant_id,artifact_hash,job_type,status,processing_node_id,created_at,completed_at,source_params)
		VALUES (gen_random_uuid(),$1,'chapter','index','completed','proc-before',NOW() - INTERVAL '10 minutes',NOW(),jsonb_build_object('index_media_key',$2::text))`, f.tenant, previousKey)
	f.exec(t, `INSERT INTO foghorn.operator_asset_restores(tenant_id,artifact_hash,sha256,attempt_id,source_size_bytes,backend_id,
			previous_object_key,candidate_key,actor_user_id,committed_by,expires_at,committed_at)
		VALUES ($1,'chapter',$2,gen_random_uuid(),$3,$4,'old','new','operator','operator',NOW() + INTERVAL '1 hour',NOW() - INTERVAL '5 minutes')`,
		f.tenant, strings.Repeat("d", 64), repaired, f.server.localBackendID())
	f.exec(t, `INSERT INTO foghorn.processing_jobs(job_id,tenant_id,artifact_hash,job_type,status,processing_node_id,created_at,completed_at,source_params)
		VALUES (gen_random_uuid(),$1,'chapter','index','completed','proc-after',NOW() - INTERVAL '1 minute',NOW(),jsonb_build_object('index_media_key',$2::text))`, f.tenant, f.mediaKey(t, "chapter"))

	q := foghorndb.New(f.db)
	superseded, err := q.ListSupersededChapterCopies(t.Context(), foghorndb.ListSupersededChapterCopiesParams{
		NodeID: "edge-a", ArtifactHashes: []string{"chapter"}, ReportedSizes: []int64{stored},
	})
	if err != nil || len(superseded) != 1 || superseded[0].CurrentSizeBytes != repaired {
		t.Errorf("the finalize node's copy of the previous size is not a previous version: %v, %v", superseded, err)
	}
	reported, err := q.GetReportedMediaIndex(t.Context(), foghorndb.GetReportedMediaIndexParams{ArtifactHash: "chapter", NodeID: "edge-a"})
	if err != nil || reported.NodeHasMedia {
		t.Errorf("a copy of the previous size counts as the media an index describes: %+v, %v", reported, err)
	}
	claim := func(node, request string) bool {
		t.Helper()
		_, claimErr := q.ClaimDtshAttempt(t.Context(), foghorndb.ClaimDtshAttemptParams{
			ArtifactHash: "chapter", TenantID: f.tenant, MediaKey: f.mediaKey(t, "chapter"),
			DtshSyncRequestID: sql.NullString{String: request, Valid: true}, DtshSyncNodeID: sql.NullString{String: node, Valid: true},
		})
		if claimErr != nil && !errors.Is(claimErr, sql.ErrNoRows) {
			t.Fatal(claimErr)
		}
		// Each claim is judged alone: a granted one is released again.
		f.exec(t, `UPDATE foghorn.artifacts SET dtsh_status = NULL, dtsh_sync_request_id = NULL, dtsh_sync_node_id = NULL
			WHERE artifact_hash = 'chapter'`)
		return claimErr == nil
	}
	if claim("edge-a", "dtsh-old-copy") {
		t.Error("the node holding the previous version may upload its index for the new media")
	}
	if claim("proc-before", "dtsh-before") {
		t.Error("an index job queued before the restore may upload the previous media's index")
	}
	if !claim("proc-after", "dtsh-after") {
		t.Error("an index job queued after the restore cannot store the new media's index")
	}
	// A node that still holds a copy of the previous size serves that copy to
	// its own MistServer, so an index job it ran after the restore indexed the
	// previous media.
	f.addEdgeCopy(t, "chapter", "edge-b", stored)
	f.exec(t, `INSERT INTO foghorn.processing_jobs(job_id,tenant_id,artifact_hash,job_type,status,processing_node_id,created_at,completed_at,source_params)
		VALUES (gen_random_uuid(),$1,'chapter','index','completed','edge-b',NOW() - INTERVAL '1 minute',NOW(),jsonb_build_object('index_media_key',$2::text))`, f.tenant, f.mediaKey(t, "chapter"))
	if claim("edge-b", "dtsh-job-on-old-copy") {
		t.Error("an index job run on a node holding the previous version may upload that version's index")
	}
}

// Inspection reports the operator restore whose file is the stored media:
// when it was published, by which operator, and the duration it published
// against the duration of the media it replaced. Another tenant's restore of
// the same hash is never reported, and once other media replaces the
// restored file the restore is no longer in effect.
func TestInspectAssetReportsTheRestoreInEffect_RealPG(t *testing.T) {
	const stored, repaired = int64(1000), int64(1500)
	f := newRepairFixture(t, repaired)
	f.insertStoredVOD(t, "chapter", "vod", stored, "frozen", "edge-a")
	inspect := func() *foghornpb.InspectAssetResponse {
		t.Helper()
		report, err := f.server.InspectAsset(diagnoseCtx("jwt", "operator", true), &foghornpb.InspectAssetRequest{TenantId: f.tenant, ArtifactHash: "chapter"})
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	if r := inspect().GetOperatorRestore(); r != nil {
		t.Fatalf("media no restore published reports one: %v", r)
	}
	plan, err := f.begin("chapter", repaired, true)
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(-time.Minute)
	if _, err = f.server.CompleteAssetRestore(diagnoseCtx("jwt", "operator", true), &foghornpb.CompleteAssetRestoreRequest{
		TenantId: f.tenant, ArtifactHash: "chapter", AttemptId: plan.GetAttemptId(), DurationMs: 120000,
	}); err != nil {
		t.Fatal(err)
	}
	r := inspect().GetOperatorRestore()
	if r == nil || r.GetOperatorId() != "operator" || r.GetRestoredDurationMs() != 120000 || r.GetReplacedDurationMs() != 600000 ||
		r.GetSizeBytes() != repaired || r.GetCommittedAt().AsTime().Before(before) {
		t.Fatalf("restore in effect = %v", r)
	}
	f.exec(t, `INSERT INTO foghorn.operator_asset_restores(tenant_id,artifact_hash,sha256,attempt_id,source_size_bytes,backend_id,
			previous_object_key,candidate_key,actor_user_id,committed_by,expires_at,committed_at,restored_duration_ms)
		SELECT $1,'chapter',$2,gen_random_uuid(),7,backend_id,'x',active_object_key,'other-op','other-op',NOW(),NOW() + INTERVAL '1 hour',1
		FROM foghorn.artifacts WHERE artifact_hash = 'chapter'`, uuid.NewString(), strings.Repeat("d", 64))
	if r = inspect().GetOperatorRestore(); r.GetOperatorId() != "operator" || r.GetRestoredDurationMs() != 120000 {
		t.Fatalf("another tenant's restore was reported: %v", r)
	}
	f.exec(t, `UPDATE foghorn.artifacts SET active_object_key = active_object_key || '.refrozen' WHERE artifact_hash = 'chapter'`)
	if r = inspect().GetOperatorRestore(); r != nil {
		t.Fatalf("a restore whose file was replaced is reported in effect: %v", r)
	}
}
