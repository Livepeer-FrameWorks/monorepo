//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvr"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/lib/pq"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const undeleteTenant = "10000000-0000-0000-0000-0000000000a1"

type undeleteStore struct {
	S3ClientInterface
	objects map[string]int64
	err     error
}

func (s *undeleteStore) HeadObjectInfo(_ context.Context, key string) (bool, int64, string, error) {
	size, ok := s.objects[key]
	return ok, size, "", s.err
}
func (s *undeleteStore) BuildS3URL(key string) string { return "s3://bucket/" + key }
func (s *undeleteStore) BackendDescriptor() (string, string, string, string) {
	return "bucket", "", "region", ""
}

// undeleteRegistry answers like Commodore: keep forever, known playback IDs.
type undeleteRegistry struct {
	calls []*commodorepb.RestoreExpiredMediaRequest
	err   error
}

func (r *undeleteRegistry) RestoreExpiredMedia(_ context.Context, req *commodorepb.RestoreExpiredMediaRequest) (*commodorepb.RestoreExpiredMediaResponse, error) {
	r.calls = append(r.calls, req)
	if r.err != nil {
		return nil, r.err
	}
	resp := &commodorepb.RestoreExpiredMediaResponse{}
	for _, asset := range req.GetAssets() {
		resp.Assets = append(resp.Assets, &commodorepb.RestoredMedia{ArtifactHash: asset.GetArtifactHash(), PlaybackId: "play-" + asset.GetArtifactHash()[:4], PlaybackIdKept: true})
	}
	return resp, nil
}

type undeleteFixture struct {
	t        *testing.T
	db       *sql.DB
	s        *FoghornGRPCServer
	store    *undeleteStore
	registry *undeleteRegistry
	started  time.Time
	backend  string
}

func newUndeleteFixture(t *testing.T) *undeleteFixture {
	f := &undeleteFixture{t: t, db: startFoghornGRPCRealPG(t), store: &undeleteStore{objects: map[string]int64{}}, registry: &undeleteRegistry{}}
	f.s = &FoghornGRPCServer{db: f.db, logger: logging.NewLogger(), s3Client: f.store}
	f.backend = f.s.localBackendID()
	f.started = time.Now().Add(-34 * 24 * time.Hour).UTC().Truncate(time.Second)
	previous := expiredMediaRestorer
	expiredMediaRestorer = func() mediaRestorer { return f.registry }
	t.Cleanup(func() { expiredMediaRestorer = previous })
	return f
}

func (f *undeleteFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatalf("%v\n%s", err, query)
	}
}

func (f *undeleteFixture) chapterID(recording string, n int) string {
	return control.BuildChapterID(recording, control.ChapterModeWindowSized, 3600, f.started.Add(time.Duration(n)*time.Hour).UnixMilli())
}

// expire leaves a recording and its chapters the way retention does: rows
// deleted at one time, segments reclaimed, chapter rows gone.
func (f *undeleteFixture) expire(recording string, chapters int) []string {
	f.t.Helper()
	insert := `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, user_id, internal_name, stream_internal_name, status, sync_status,
			origin_cluster_id, backend_id, durable_backend_local, active_object_key, active_dtsh_key, dtsh_synced, size_bytes, started_at, ended_at, created_at, updated_at, retention_until,
			origin_type, origin_id, dvr_chapter_mode, dvr_window_seconds, duration_ms)
		VALUES ($1::text, $2::text, $3, $3, 'n-' || left($1::text, 20), 'live+s', 'deleted', 'synced', 'cell-a', $4, true,
			CASE WHEN $2::text = 'vod' THEN 'vod/' || $1::text END, CASE WHEN $2::text = 'vod' THEN 'vod/' || $1::text || '.dtsh' END, true, 7, $5, $6::timestamp, $5, $6::timestamp + INTERVAL '30 days 1 minute', $6::timestamp + INTERVAL '30 days',
			NULLIF($7::text, ''), NULLIF($8::text, ''), 'window_sized_chapters', 3600, 1000)`
	ended := f.started.Add(time.Duration(chapters)*time.Hour - 10*time.Minute)
	f.exec(insert, recording, "dvr", undeleteTenant, f.backend, f.started, ended, "", "")
	var hashes []string
	for n := range chapters {
		start := f.started.Add(time.Duration(n) * time.Hour).UnixMilli()
		f.exec(`INSERT INTO foghorn.dvr_segments (artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status)
			VALUES ($1, $2, $3, $4::bigint, $4::bigint + 6000, 6000, 'k', 'reclaimed')`, recording, fmt.Sprint(n), n+1, start)
		id := f.chapterID(recording, n)
		hash := dvr.ChapterArtifactHash(id)
		f.exec(insert, hash, "vod", undeleteTenant, f.backend, f.started, ended, "dvr_chapter", id)
		f.store.objects["vod/"+hash], f.store.objects["vod/"+hash+".dtsh"] = 7, 1
		hashes = append(hashes, hash)
	}
	return hashes
}

func (f *undeleteFixture) undelete(hash string, apply bool) (*foghornpb.UndeleteAssetResponse, error) {
	return f.s.UndeleteAsset(diagnoseCtx("jwt", "operator", true), &foghornpb.UndeleteAssetRequest{TenantId: undeleteTenant, ArtifactHash: hash, Apply: apply})
}

func (f *undeleteFixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.db.QueryRowContext(f.t.Context(), query, args...).Scan(&n); err != nil {
		f.t.Fatalf("%v\n%s", err, query)
	}
	return n
}

const recordingHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestUndeleteRecordingWithChapters_RealPG(t *testing.T) {
	f := newUndeleteFixture(t)
	hashes := f.expire(recordingHash, 3)
	f.exec(`UPDATE foghorn.artifacts SET operator_retain_until = '2027-03-01', purge_verdict = 'keep', deletion_cause = 'retention' WHERE artifact_hash = $1`, hashes[0])
	f.exec(`INSERT INTO foghorn.media_object_authority_projection (authority_id, authority_version, object_kind, tenant_id, internal_name, playback_id, lifecycle,
			playback_policy_kind, playback_policy, artifact_id, artifact_hash, artifact_kind, valid_until)
		VALUES ('artifact:old', 2, 'artifact', $1, 'n', 'p', 'tombstone', 'deny', '', 'old', $2, 'chapter', NOW())`, undeleteTenant, hashes[1])
	delete(f.store.objects, "vod/"+hashes[1]+".dtsh")
	missing := "vod/" + hashes[2]
	delete(f.store.objects, missing)

	// A dry run changes nothing and names the object that has to come back.
	report, err := f.undelete(recordingHash, false)
	if err != nil || report.GetApplied() || len(report.GetMedia()) != 3 || !f.registry.calls[0].GetDryRun() {
		t.Fatalf("dry run = %v, %v", report, err)
	}
	if len(report.GetRefused()) != 1 {
		t.Fatalf("refused %v, want the chapter without an object", report.GetRefused())
	}
	if r := report.GetRefused()[0]; !r.GetNeedsReupload() || r.GetArtifactHash() != hashes[2] || r.GetObjectKey() != missing || r.GetObjectUrl() != "s3://bucket/"+missing || r.GetExpectedSizeBytes() != 7 {
		t.Fatalf("refusal %v does not say what to put back", r)
	}
	if n := f.count(`SELECT COUNT(*) FROM foghorn.artifacts WHERE status <> 'deleted'`); n != 0 {
		t.Fatalf("a dry run restored %d artifacts", n)
	}

	// The registry failing leaves the rows for the next run.
	f.registry.err = status.Error(codes.Unavailable, "down")
	if _, err = f.undelete(recordingHash, true); status.Code(err) != codes.Unavailable {
		t.Fatalf("undelete without Commodore = %v", err)
	}
	f.registry.err = nil

	// Naming a chapter restores its recording.
	report, err = f.undelete(hashes[0], true)
	if err != nil || !report.GetApplied() || report.GetArtifactHash() != recordingHash || len(report.GetMedia()) != 3 {
		t.Fatalf("undelete = %v, %v", report, err)
	}
	call := f.registry.calls[len(f.registry.calls)-1]
	if call.GetAssets()[0].GetArtifactType() != "dvr" || call.GetAssets()[2].GetArtifactId() != "old" || call.GetAssets()[1].GetRecordingHash() != recordingHash ||
		call.GetRetention().GetAnchorAt().AsTime().Before(f.started) || call.GetSourceClusterId() != "cell-a" {
		t.Fatalf("registered %v", call)
	}
	if n := f.count(`SELECT COUNT(*) FROM foghorn.artifacts WHERE retention_until IS NULL AND deletion_cause IS NULL AND purge_verdict IS NULL
		AND ((artifact_type = 'dvr' AND status = 'completed') OR (artifact_type = 'vod' AND status = 'ready'))`); n != 3 {
		t.Fatalf("%d artifacts are back with the customer's retention, want 3", n)
	}
	if n := f.count(`SELECT COUNT(*) FROM foghorn.artifacts WHERE status = 'deleted' AND artifact_hash = $1`, hashes[2]); n != 1 {
		t.Fatal("a chapter without its object was marked ready")
	}
	if n := f.count(`SELECT COUNT(*) FROM foghorn.dvr_chapters WHERE artifact_hash = $1 AND state = 'reclaimed' AND playback_id = 'play-' || left(playback_artifact_hash, 4)
		AND actual_media_start_ms = start_ms AND actual_media_end_ms = start_ms + 6000 AND segment_count = 1 AND NOT has_gaps`, recordingHash); n != 2 {
		t.Fatalf("%d chapter rows rebuilt, want 2", n)
	}
	if n := f.count(`SELECT COUNT(*) FROM foghorn.artifacts WHERE artifact_hash = $1 AND operator_retain_until = '2027-03-01'`, hashes[0]); n != 1 {
		t.Fatal("the operator hold changed")
	}
	if n := f.count(`SELECT COUNT(*) FROM foghorn.artifacts WHERE artifact_hash = $1 AND NOT dtsh_synced`, hashes[1]); n != 1 {
		t.Fatal("a missing index is not built again")
	}

	// A file of another size is not the original; the original completes it.
	f.store.objects[missing] = 6
	if report, err = f.undelete(recordingHash, true); err != nil || len(report.GetMedia()) != 0 || !report.GetRefused()[0].GetNeedsReupload() {
		t.Fatalf("undelete with a wrong file = %v, %v", report, err)
	}
	f.store.objects[missing] = 7
	if report, err = f.undelete(recordingHash, true); err != nil || len(report.GetMedia()) != 1 || report.GetMedia()[0].GetArtifactHash() != hashes[2] {
		t.Fatalf("undelete after the re-upload = %v, %v", report, err)
	}
	if n := f.count(`SELECT COUNT(*) FROM foghorn.dvr_chapters`); n != 3 {
		t.Fatalf("%d chapters, want 3", n)
	}
	if report, err = f.undelete(recordingHash, true); err != nil || report.GetApplied() || len(report.GetMedia())+len(report.GetRefused()) != 0 {
		t.Fatalf("a finished undelete repeated = %v, %v", report, err)
	}
}

// Chapters that never had a horizon come back with their recording, also after a
// late node report moved the recording's time, and next to another recording of
// the stream that has the chapters' time and was deleted on request.
func TestUndeleteChaptersWithoutAHorizon_RealPG(t *testing.T) {
	const neighbour = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	f := newUndeleteFixture(t)
	hashes := f.expire(recordingHash, 3)
	others := f.expire(neighbour, 2)
	f.exec(`UPDATE foghorn.artifacts SET retention_until = NULL, ended_at = NULL WHERE origin_type = 'dvr_chapter' AND artifact_hash <> $1`, hashes[0])
	f.exec(`UPDATE foghorn.artifacts c SET updated_at = n.updated_at FROM foghorn.artifacts n WHERE n.artifact_hash = $1 AND c.artifact_hash = ANY($2)`, neighbour, pq.Array(hashes))
	f.exec(`UPDATE foghorn.artifacts SET updated_at = updated_at - INTERVAL '1829 seconds' WHERE artifact_hash = ANY($1)`, pq.Array(append(others, hashes...)))
	f.exec(`UPDATE foghorn.artifacts SET updated_at = updated_at - INTERVAL '1829 seconds', retention_until = NOW() + INTERVAL '20 days' WHERE artifact_hash = $1`, neighbour)

	if report, err := f.undelete(neighbour, false); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a recording deleted on request = %v, %v", report, err)
	}
	report, err := f.undelete(recordingHash, true)
	if err != nil || len(report.GetMedia()) != 4 || len(report.GetRefused()) != 0 {
		t.Fatalf("undelete = %v, %v", report, err)
	}
	if n := f.count(`SELECT COUNT(*) FROM foghorn.artifacts WHERE status = 'ready' AND artifact_hash = ANY($1)`, pq.Array(hashes)); n != 3 {
		t.Fatalf("%d of 3 chapters are back", n)
	}
	if n := f.count(`SELECT COUNT(*) FROM foghorn.artifacts WHERE deletion_cause = 'other' AND artifact_hash = ANY($1)`, pq.Array(append(others, neighbour))); n != 3 {
		t.Fatalf("%d of 3 rows of the other recording count as deleted on request", n)
	}
}

// An upload that failed and was deleted by its age comes back as failed, with its
// original, not as playable media.
func TestUndeleteFailedUpload_RealPG(t *testing.T) {
	f := newUndeleteFixture(t)
	f.exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, user_id, status, error_message, sync_status, origin_cluster_id, backend_id, size_bytes, active_object_key, created_at, updated_at)
		VALUES ($1::text, 'vod', $2, $2, 'deleted', 'processing did not start', 'synced', 'cell-a', $3, 7, 'vod/original', NOW() - INTERVAL '40 days', NOW() - INTERVAL '9 days')`, recordingHash, undeleteTenant, f.backend)
	f.store.objects["vod/original"] = 7
	report, err := f.undelete(recordingHash, true)
	if err != nil || len(report.GetMedia()) != 1 || report.GetMedia()[0].GetProcessingError() != "processing did not start" {
		t.Fatalf("undelete = %v, %v", report, err)
	}
	if n := f.count(`SELECT COUNT(*) FROM foghorn.artifacts WHERE status = 'failed' AND error_message <> '' AND active_object_key = 'vod/original' AND deletion_cause IS NULL`); n != 1 {
		t.Fatal("the failed upload is not back as failed with its original")
	}
}

func TestUndeleteRefusals_RealPG(t *testing.T) {
	const requested, foreign = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccccccccc"
	f := newUndeleteFixture(t)
	hashes := f.expire(recordingHash, 1)
	f.exec(`UPDATE foghorn.artifacts SET stream_internal_name = 'live+other'`)
	f.expire(requested, 1)
	f.exec(`INSERT INTO foghorn.artifact_event_outbox (event_kind, tenant_id, artifact_id) VALUES ('artifact_deleted', $1, $2)`, undeleteTenant, requested)
	f.exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, stream_internal_name, status, origin_type, origin_id, retention_until, updated_at)
		VALUES ($1, 'vod', $2, 'live+other', 'deleted', 'dvr_chapter', 'not-derived', NOW() - INTERVAL '2 days', NOW() - INTERVAL '1 day')`, foreign, undeleteTenant)

	if _, err := f.undelete(requested, true); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("media deleted on request = %v", err)
	}
	if _, err := f.undelete(foreign, true); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("a chapter without a provable recording = %v", err)
	}
	f.store.err = context.DeadlineExceeded
	if _, err := f.undelete(recordingHash, true); status.Code(err) != codes.Unavailable {
		t.Errorf("undelete with storage unreachable = %v", err)
	}
	f.store.err = nil
	f.exec(`UPDATE foghorn.artifacts SET size_bytes = NULL WHERE artifact_hash = $1`, hashes[0])
	if report, err := f.undelete(recordingHash, true); err != nil || len(report.GetMedia()) != 0 || len(report.GetRefused()) != 2 {
		t.Errorf("media without a recorded size = %v, %v", report, err)
	}
	if _, err := f.s.UndeleteAsset(t.Context(), &foghornpb.UndeleteAssetRequest{TenantId: undeleteTenant, ArtifactHash: recordingHash}); status.Code(err) != codes.PermissionDenied && status.Code(err) != codes.Unauthenticated {
		t.Errorf("undelete without an operator session = %v", err)
	}
	if n := f.count(`SELECT COUNT(*) FROM foghorn.artifacts WHERE status <> 'deleted'`); n != 0 || len(f.registry.calls) != 0 {
		t.Fatalf("%d artifacts restored, %d registrations", n, len(f.registry.calls))
	}
}

func TestInspectDeletedRecording_RealPG(t *testing.T) {
	f := newUndeleteFixture(t)
	hashes := f.expire(recordingHash, 2)
	f.exec(`UPDATE foghorn.artifacts SET deletion_cause = 'retention', purge_verdict = 'keep'`)
	delete(f.store.objects, "vod/"+hashes[1])
	report, err := f.s.InspectAsset(diagnoseCtx("jwt", "operator", true), &foghornpb.InspectAssetRequest{TenantId: undeleteTenant, ArtifactHash: recordingHash})
	if err != nil {
		t.Fatal(err)
	}
	if report.GetStatus() != "deleted" || report.GetDeletionCause() != "retention" || report.GetPurgeVerdict() != "keep" || report.GetDeletedAt() == nil || len(report.GetChapters()) != 2 {
		t.Fatalf("report %v", report)
	}
	found := map[string]bool{}
	for _, head := range report.GetObjectHeads() {
		found[head.GetKey()] = head.GetExists()
	}
	if len(found) != 4 || !found["vod/"+hashes[0]] || found["vod/"+hashes[1]] || !found["vod/"+hashes[1]+".dtsh"] {
		t.Fatalf("object lookups %v", found)
	}
}

func TestUndeleteRefusesAClosedAccount_RealPG(t *testing.T) {
	for name, statement := range map[string]string{
		"erasure on record": `INSERT INTO foghorn.tenant_erasures (tenant_id) VALUES ($1)`,
		"account closed": `INSERT INTO foghorn.tenant_authority_projection (tenant_id, authority_version, lifecycle, billing_decision, billing_model, decision_reason, valid_until)
			VALUES ($1, 1, 'inactive', 'inactive', 'postpaid', 'tenant_inactive', NOW() - INTERVAL '1 day')`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newUndeleteFixture(t)
			f.expire(recordingHash, 1)
			f.exec(statement, undeleteTenant)
			for _, apply := range []bool{false, true} {
				if _, err := f.undelete(recordingHash, apply); status.Code(err) != codes.FailedPrecondition {
					t.Errorf("apply %v: err = %v, want FailedPrecondition", apply, err)
				}
			}
			if n := f.count(`SELECT COUNT(*) FROM foghorn.artifacts WHERE status <> 'deleted'`); n != 0 || len(f.registry.calls) != 0 {
				t.Errorf("%d artifacts restored, %d registrations", n, len(f.registry.calls))
			}
		})
	}
}
