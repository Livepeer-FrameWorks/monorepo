package grpc

import (
	"context"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/storage"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type recordAuditStore struct {
	S3ClientInterface
	objects []storage.ListedObject
	listed  []string
}

func (s *recordAuditStore) ListObjectsPage(_ context.Context, prefix, _ string) ([]storage.ListedObject, string, error) {
	s.listed = append(s.listed, prefix)
	var out []storage.ListedObject
	for _, o := range s.objects {
		if strings.HasPrefix(o.Key, prefix) {
			out = append(out, o)
		}
	}
	return out, "", nil
}

func (s *recordAuditStore) ListExportObjectsPage(ctx context.Context, prefix, cursor string) ([]storage.ListedObject, string, error) {
	return s.ListObjectsPage(ctx, prefix, cursor)
}

func (*recordAuditStore) ParseLocalS3URL(url string) (string, error) { return url, nil }
func (*recordAuditStore) BackendDescriptor() (string, string, string, string) {
	return "bucket", "https://store.invalid", "region", "prod"
}

func auditAssets(t *testing.T, s *FoghornGRPCServer, namespace, tenant string) map[string]*foghornpb.AuditedStorageAsset {
	t.Helper()
	page, err := s.AuditStorageAttempts(diagnoseCtx("jwt", "operator", true), &foghornpb.AuditStorageAttemptsRequest{
		TenantId: tenant, Namespace: namespace, Records: true,
	})
	if err != nil {
		t.Fatalf("records audit of %s: %v", namespace, err)
	}
	if len(page.GetAttempts()) != 0 {
		t.Fatalf("records audit returned attempts %v", page.GetAttempts())
	}
	out := map[string]*foghornpb.AuditedStorageAsset{}
	for _, a := range page.GetAssets() {
		if a.GetNamespace() != namespace {
			t.Fatalf("asset %s reported under namespace %q, want %q", a.GetAssetKey(), a.GetNamespace(), namespace)
		}
		out[a.GetAssetKey()] = a
	}
	return out
}

// The records audit reports every dvr/, thumbnails/ and non-attempt vod/ object under the Foghorn record of its asset,
// with the purge-eligible date of a deleted row and the end of a retain hold, and never writes anything.
func TestStorageAuditClassifiesObjectsByTheirFoghornRecord(t *testing.T) {
	tenant := "6f1c1d1e-8a33-4b0c-9a4e-2f1d6c3b7a10"
	old := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	future := time.Now().Add(240 * time.Hour).UTC().Truncate(time.Second)
	dvr := "dvr/" + tenant + "/stream/"
	store := &recordAuditStore{objects: []storage.ListedObject{
		{Key: dvr + "rec-live/seg-1.ts", SizeBytes: 100, LastModified: old},
		{Key: dvr + "rec-live/seg-2.ts", SizeBytes: 50, LastModified: old.Add(time.Hour)},
		{Key: dvr + "rec-deleted/seg-1.ts", SizeBytes: 7},
		{Key: dvr + "rec-tomb/seg-1.ts", SizeBytes: 1},
		{Key: dvr + "rec-gone/seg-1.ts", SizeBytes: 1},
		{Key: dvr + "rec-held/seg-1.ts", SizeBytes: 1},
		{Key: dvr + "rec-now/seg-1.ts", SizeBytes: 1},
		{Key: dvr + "rec-other/seg-1.ts", SizeBytes: 1},
		{Key: "dvr/" + tenant + "/stray.bin", SizeBytes: 3},
		{Key: "thumbnails/stream-live/poster.jpg", SizeBytes: 10},
		{Key: "thumbnails/stream-live/.staging/att-1/poster.jpg", SizeBytes: 4},
		{Key: "thumbnails/stream-deleted/poster.jpg", SizeBytes: 1},
		{Key: "thumbnails/stream-cleaned/poster.jpg", SizeBytes: 1},
		{Key: "thumbnails/stream-flight/.staging/att-2/poster.jpg", SizeBytes: 1},
		{Key: "thumbnails/nothing/poster.jpg", SizeBytes: 1},
		{Key: "thumbnails/rec-live/sprite.jpg", SizeBytes: 2},
		{Key: "vod/" + tenant + "/vod-legacy/vod-legacy.mp4", SizeBytes: 9},
		{Key: "vod/" + tenant + "/vod-legacy/vod-legacy.mp4.att-1", SizeBytes: 9},
		{Key: "vod/" + tenant + "/vod-live/vod-live.mp4", SizeBytes: 9},
	}}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	artifactCols := []string{"artifact_hash", "tenant_id", "status", "sync_status", "operator_retain_until", "updated_at", "has_updated_at"}
	mock.ExpectQuery("FROM foghorn.artifacts a").WithArgs(sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows(artifactCols).
		AddRow("rec-live", tenant, "completed", "synced", nil, old, true).
		AddRow("rec-deleted", tenant, "deleted", "synced", nil, old, true).
		AddRow("rec-held", tenant, "completed", "synced", future, old, true).
		AddRow("rec-now", tenant, "recording", "pending", nil, old, true).
		AddRow("rec-other", "11111111-2222-4333-8444-555555555555", "completed", "synced", nil, old, true))
	mock.ExpectQuery("FROM foghorn.media_object_authority_projection").WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash"}).AddRow("rec-tomb"))
	mock.ExpectQuery("FROM foghorn.artifacts a").WithArgs(sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows(artifactCols).
		AddRow("rec-live", tenant, "completed", "synced", nil, old, true))
	mock.ExpectQuery("FROM foghorn.media_object_authority_projection").WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash"}))
	mock.ExpectQuery("FROM foghorn.thumbnail_active_pointer").WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"asset_key", "tenant_id"}).AddRow("stream-live", tenant).AddRow("stream-deleted", tenant))
	mock.ExpectQuery("FROM foghorn.thumbnail_task_assignment").WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"asset_key", "tenant_id"}).AddRow("stream-flight", tenant))
	mock.ExpectQuery("FROM foghorn.stream_cleanup_obligation").WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"asset_key", "tenant_id", "status", "next_attempt_at"}).
			AddRow("stream-deleted", tenant, "pending", old).AddRow("stream-cleaned", tenant, "cleaned", old))
	mock.ExpectQuery("FROM foghorn.artifacts a").WithArgs(sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows(artifactCols).
		AddRow("vod-live", tenant, "ready", "synced", nil, old, true))
	mock.ExpectQuery("FROM foghorn.media_object_authority_projection").WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash"}))
	mock.ExpectQuery("name: ListStoredIndexProblems").WithArgs(tenant, storedIndexAuditLimit).WillReturnRows(sqlmock.NewRows(storedIndexProblemCols))
	mock.ExpectQuery("name: CountUnverifiedStoredIndexes").WithArgs(tenant).
		WillReturnRows(sqlmock.NewRows([]string{"unverified", "unbound"}).AddRow(int64(0), int64(0)))
	s := &FoghornGRPCServer{db: db, s3Client: store, logger: logging.NewLogger()}

	dvrAssets := auditAssets(t, s, "dvr", tenant)
	want := map[string]string{
		"rec-live": "live", "rec-deleted": "deleted_awaiting_purge", "rec-tomb": "catalog_tombstone", "rec-gone": "no_record",
		"rec-held": "retained", "rec-now": "in_progress", "rec-other": "no_record", "": "unattributed",
	}
	for asset, record := range want {
		if got := dvrAssets[asset].GetRecord(); got != record {
			t.Fatalf("dvr asset %q record = %q, want %q (assets %v)", asset, got, record, dvrAssets)
		}
	}
	if live := dvrAssets["rec-live"]; live.GetObjectCount() != 2 || live.GetSizeBytes() != 150 || !live.GetNewestModifiedAt().AsTime().Equal(old.Add(time.Hour)) || live.GetTenantId() != tenant {
		t.Fatalf("live recording = %+v, want 2 objects of 150 bytes", live)
	}
	if got := dvrAssets["rec-deleted"].GetPurgeEligibleAt().AsTime(); !got.Equal(old.Add(30 * 24 * time.Hour)) {
		t.Fatalf("purge eligible at %s, want 30 days after the row's last update", got)
	}
	if got := dvrAssets["rec-held"].GetRetainUntil().AsTime(); !got.Equal(future) {
		t.Fatalf("retain until %s, want %s", got, future)
	}
	if store.listed[0] != "dvr/"+tenant+"/" {
		t.Fatalf("listed %q, want the tenant's DVR directory", store.listed[0])
	}

	thumbs := auditAssets(t, s, "thumbnails", "")
	for asset, record := range map[string]string{
		"stream-live": "live", "stream-deleted": "deleted_awaiting_purge", "stream-cleaned": "catalog_tombstone",
		"stream-flight": "in_progress", "nothing": "no_record", "rec-live": "live",
	} {
		if got := thumbs[asset].GetRecord(); got != record {
			t.Fatalf("thumbnail asset %q record = %q, want %q", asset, got, record)
		}
	}
	if live := thumbs["stream-live"]; live.GetObjectCount() != 2 || live.GetStagingObjectCount() != 1 || live.GetStagingSizeBytes() != 4 || live.GetTenantId() != tenant {
		t.Fatalf("live stream thumbnails = %+v, want 2 objects of which 1 staged", live)
	}
	if got := thumbs["stream-deleted"].GetPurgeEligibleAt().AsTime(); !got.Equal(old) {
		t.Fatalf("deleted stream thumbnails purge eligible at %s, want the obligation's due time", got)
	}

	vods := auditAssets(t, s, "vod", tenant)
	if len(vods) != 2 || vods["vod-legacy"].GetRecord() != "no_record" || vods["vod-legacy"].GetObjectCount() != 1 || vods["vod-live"].GetRecord() != "live" {
		t.Fatalf("vod assets = %v, want the legacy object without record and the live one, attempts left out", vods)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The records audit only reports: it refuses reclaim and namespaces it does not classify.
func TestStorageAuditRecordsRefusesReclaimAndUnknownNamespaces(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &FoghornGRPCServer{db: db, s3Client: &recordAuditStore{}, logger: logging.NewLogger()}
	for _, req := range []*foghornpb.AuditStorageAttemptsRequest{
		{Namespace: "dvr", Records: true, Reclaim: true},
		{Namespace: "clips", Records: true},
		{Namespace: "dvr"},
	} {
		if _, err := s.AuditStorageAttempts(diagnoseCtx("jwt", "operator", true), req); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("request %+v: err = %v, want InvalidArgument", req, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

var storedIndexProblemCols = []string{"artifact_hash", "tenant_id", "artifact_type", "problem_kind", "problem", "index_key", "index_media_key",
	"media_key", "index_served", "dtsh_repair_attempts", "dtsh_repair_after"}

// The first vod/ page of a records audit lists every stored index that does
// not describe its asset's media with the state of its rebuild, and how many
// served indexes are not verified yet or name no media they were built from.
func TestStorageAuditRecordsListsIndexesThatDoNotDescribeTheirMedia(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tenant := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	next := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	mock.ExpectQuery("name: ListStoredIndexProblems").WithArgs("", storedIndexAuditLimit).WillReturnRows(sqlmock.NewRows(storedIndexProblemCols).
		AddRow("found", tenant, "vod", "duration", "stored index tracks end at 12778 ms, the media lasts 46800 ms", "k.dtsh.att-1", "k.att-1", "k.att-1", true, int32(0), nil).
		AddRow("rebuilding", tenant, "vod", "identity", "stored index was built from media k.att-1, the asset's media is k.att-2", "r.dtsh.att-1", "k.att-1", "k.att-2", false, int32(1), next).
		AddRow("given-up", tenant, "clip", "unreadable", "stored index is not valid: truncated", "g.dtsh.att-3", "g.att-1", "g.att-1", true, int32(3), nil))
	mock.ExpectQuery("name: CountUnverifiedStoredIndexes").WithArgs("").
		WillReturnRows(sqlmock.NewRows([]string{"unverified", "unbound"}).AddRow(int64(40), int64(47)))
	s := &FoghornGRPCServer{db: db, s3Client: &recordAuditStore{}, logger: logging.NewLogger()}
	page, err := s.AuditStorageAttempts(diagnoseCtx("jwt", "operator", true), &foghornpb.AuditStorageAttemptsRequest{Namespace: "vod", Records: true})
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	for _, p := range page.GetIndexProblems() {
		states[p.GetArtifactHash()] = p.GetKind() + "/" + p.GetRepairState()
	}
	want := map[string]string{"found": "duration/unrepaired", "rebuilding": "identity/repairing", "given-up": "unreadable/unrepairable"}
	if len(states) != len(want) || page.GetUnverifiedIndexes() != 40 || page.GetUnboundIndexes() != 47 {
		t.Fatalf("index findings %v, unverified %d, unbound %d; want %v, 40 and 47", states, page.GetUnverifiedIndexes(), page.GetUnboundIndexes(), want)
	}
	for hash, state := range want {
		if states[hash] != state {
			t.Errorf("%s: %q, want %q", hash, states[hash], state)
		}
	}
	if got := page.GetIndexProblems()[1].GetNextRepairAt().AsTime(); !got.Equal(next) {
		t.Errorf("next rebuild at %s, want %s", got, next)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
