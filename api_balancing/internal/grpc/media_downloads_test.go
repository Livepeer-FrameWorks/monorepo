package grpc

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"frameworks/api_balancing/internal/storage"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const downloadTenant = "4f1c2e1a-0000-4000-8000-000000000001"

type downloadStore struct {
	fakeVodS3Client
	present       bool
	size          int64
	headKey       string
	key, filename string
	expiry        time.Duration
	signed        bool
}

func (s *downloadStore) HeadObjectInfo(_ context.Context, key string) (bool, int64, string, error) {
	s.headKey = key
	return s.present, s.size, "etag", nil
}
func (s *downloadStore) GeneratePresignedGETAttachment(_ context.Context, key, filename string, expiry time.Duration) (string, error) {
	s.key, s.filename, s.expiry, s.signed = key, filename, expiry, true
	return "https://store.example/media?signature=private", nil
}
func (s *downloadStore) ListObjectsPage(context.Context, string, string) ([]storage.ListedObject, string, error) {
	return nil, "", nil
}
func (s *downloadStore) ParseLocalS3URL(string) (string, error) { return "", sql.ErrNoRows }

type inspectedAsset struct {
	hash, kind, stream, status, sync, backend, key string
	retention, operatorRetain                      any
	federated                                      bool
}

func (a inspectedAsset) rows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"artifact_hash", "artifact_type", "stream_id", "format", "stream_internal_name", "origin_cluster_id",
		"storage_cluster_id", "status", "sync_status", "sync_error", "failure_count", "last_sync_attempt", "size_bytes", "retention_until", "operator_retain_until", "dtsh_version", "dtsh_synced",
		"durable_backend_local", "federated_pointer", "backend_id", "active_object_key", "active_dtsh_key", "sync_object_key", "sync_request_id",
		"dtsh_sync_request_id", "s3_url", "vod_key", "original_key", "duration_ms",
		"origin_type", "origin_id", "deletion_cause", "purge_verdict", "updated_at", "dtsh_media_key"}).
		AddRow(a.hash, a.kind, "", "mkv", a.stream, "", "", a.status, a.sync, "", int32(0), nil, int64(5<<30), a.retention, a.operatorRetain, nil, true,
			true, a.federated, a.backend, a.key, "", "", "", "", "", "", "", int64(0), "", "", "", "", nil, "")
}

func readyChapter(backend string) inspectedAsset {
	return inspectedAsset{hash: "chapterhash", kind: "chapter", status: "ready", sync: "synced", backend: backend,
		key: "vod/" + downloadTenant + "/chapterhash/chapterhash.mkv.att-2"}
}

func TestMediaDownloadSignsTheStoredChapterWithAReadableName(t *testing.T) {
	server, mock, done := newStatusServer(t, &fakeVodS3Client{})
	defer done()
	store := &downloadStore{present: true, size: 5 << 30}
	server.s3Client = store
	start := time.Date(2026, 12, 18, 21, 30, 0, 0, time.UTC)
	mock.ExpectQuery("GetInspectedAsset").WithArgs(downloadTenant, "chapterhash").WillReturnRows(readyChapter(server.localBackendID()).rows())
	mock.ExpectQuery("GetChapterDownloadSpan").WithArgs("chapterhash", downloadTenant).
		WillReturnRows(sqlmock.NewRows([]string{"start_ms", "end_ms", "actual_media_start_ms", "actual_media_end_ms"}).
			AddRow(start.Add(-time.Minute).UnixMilli(), start.Add(3*time.Hour).UnixMilli(), start.UnixMilli(), start.Add(2*time.Hour).UnixMilli()))
	resp, err := server.CreateMediaDownload(context.Background(), &sharedpb.CreateMediaDownloadRequest{
		TenantId: downloadTenant, ArtifactHash: "chapterhash", Name: &sharedpb.MediaDownloadName{Title: "Friday Show"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetFilename() != "Friday Show 2026-12-18 2130-2330 UTC.mkv" || store.filename != resp.GetFilename() {
		t.Fatalf("filename %q (signed %q)", resp.GetFilename(), store.filename)
	}
	if store.key != "vod/"+downloadTenant+"/chapterhash/chapterhash.mkv.att-2" || store.headKey != store.key {
		t.Fatalf("signed %q after verifying %q", store.key, store.headKey)
	}
	if store.expiry != 15*time.Minute || resp.GetSizeBytes() != 5<<30 || resp.GetArtifactType() != "chapter" {
		t.Fatalf("grant %+v expiry %s", resp, store.expiry)
	}
	if remaining := time.Until(resp.GetExpiresAt().AsTime()); remaining <= 14*time.Minute || remaining > 15*time.Minute {
		t.Fatalf("expires in %s", remaining)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMediaDownloadNamesAClipFromTheCallerSpan(t *testing.T) {
	server, mock, done := newStatusServer(t, &fakeVodS3Client{})
	defer done()
	store := &downloadStore{present: true, size: 1024}
	server.s3Client = store
	start := time.Date(2026, 12, 18, 21, 30, 0, 0, time.UTC)
	clip := inspectedAsset{hash: "cliphash", kind: "clip", stream: "live-internal", status: "ready", sync: "synced",
		backend: server.localBackendID(), key: "clips/" + downloadTenant + "/live-internal/cliphash.mp4"}
	mock.ExpectQuery("GetInspectedAsset").WithArgs(downloadTenant, "cliphash").WillReturnRows(clip.rows())
	resp, err := server.CreateMediaDownload(context.Background(), &sharedpb.CreateMediaDownloadRequest{
		TenantId: downloadTenant, ArtifactHash: "cliphash",
		Name: &sharedpb.MediaDownloadName{Title: "Goal!", StartsAt: timestamppb.New(start), EndsAt: timestamppb.New(start.Add(90 * time.Second))},
	})
	if err != nil || resp.GetFilename() != "Goal! 2026-12-18 2130-2131 UTC.mp4" {
		t.Fatalf("clip grant %v, %v", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMediaDownloadRefusesWhatCannotBeDownloaded(t *testing.T) {
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	for _, test := range []struct {
		name    string
		asset   func(backend string) inspectedAsset
		missing bool
		absent  bool
		want    codes.Code
		message string
	}{
		{name: "another tenant's chapter", missing: true, want: codes.NotFound, message: "media not found"},
		{name: "not synced yet", asset: func(b string) inspectedAsset { a := readyChapter(b); a.sync = "in_progress"; return a },
			want: codes.FailedPrecondition, message: "This media is still being saved to storage; try again shortly"},
		{name: "still processing", asset: func(b string) inspectedAsset { a := readyChapter(b); a.status = "processing"; return a },
			want: codes.FailedPrecondition, message: "This media is still being processed; try again once it is ready"},
		{name: "deleted", asset: func(b string) inspectedAsset { a := readyChapter(b); a.status = "deleted"; return a },
			want: codes.FailedPrecondition, message: "This media was deleted"},
		{name: "failed", asset: func(b string) inspectedAsset { a := readyChapter(b); a.status = "failed"; return a },
			want: codes.FailedPrecondition, message: "This media failed and has no file to download"},
		{name: "expired", asset: func(b string) inspectedAsset { a := readyChapter(b); a.retention = past; return a },
			want: codes.FailedPrecondition, message: "This media has expired"},
		{name: "a recording window", asset: func(b string) inspectedAsset { a := readyChapter(b); a.kind = "dvr"; return a },
			want: codes.FailedPrecondition, message: "Only clips, recording chapters, and videos can be downloaded"},
		{name: "federated pointer", asset: func(b string) inspectedAsset { a := readyChapter(b); a.federated = true; return a },
			want: codes.FailedPrecondition},
		{name: "other backend", asset: func(string) inspectedAsset { return readyChapter("foreign-backend") }, want: codes.FailedPrecondition},
		{name: "object missing", asset: readyChapter, absent: true, want: codes.FailedPrecondition},
		{name: "held past retention by an operator", asset: func(b string) inspectedAsset {
			a := readyChapter(b)
			a.retention, a.operatorRetain = past, future
			return a
		}, want: codes.OK},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, mock, done := newStatusServer(t, &fakeVodS3Client{})
			defer done()
			store := &downloadStore{present: !test.absent, size: 5 << 30}
			server.s3Client = store
			query := mock.ExpectQuery("GetInspectedAsset").WithArgs(downloadTenant, "chapterhash")
			if test.missing {
				query.WillReturnError(sql.ErrNoRows)
			} else {
				query.WillReturnRows(test.asset(server.localBackendID()).rows())
			}
			if test.want == codes.OK {
				mock.ExpectQuery("GetChapterDownloadSpan").WillReturnError(sql.ErrNoRows)
			}
			_, err := server.CreateMediaDownload(context.Background(), &sharedpb.CreateMediaDownloadRequest{TenantId: downloadTenant, ArtifactHash: "chapterhash"})
			if status.Code(err) != test.want || (test.message != "" && status.Convert(err).Message() != test.message) {
				t.Fatalf("got %v, want %s %q", err, test.want, test.message)
			}
			if test.want != codes.OK && store.signed {
				t.Fatal("signed a download that was refused")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
	server, _, done := newStatusServer(t, &fakeVodS3Client{})
	defer done()
	for _, req := range []*sharedpb.CreateMediaDownloadRequest{{ArtifactHash: "chapterhash"}, {TenantId: downloadTenant}, {TenantId: downloadTenant, ArtifactHash: "../x"}} {
		if _, err := server.CreateMediaDownload(context.Background(), req); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%v accepted: %v", req, err)
		}
	}
}

func TestOperatorShareUsesTheOwnerDownloadName(t *testing.T) {
	server, mock, done := newStatusServer(t, &fakeVodS3Client{})
	defer done()
	store := &downloadStore{present: true, size: 5 << 30}
	server.s3Client = store
	operator := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "op"), ctxkeys.KeyPlatformOperator, true)
	// An operator may share media held past its retention; the hold is the support case.
	held := readyChapter(server.localBackendID())
	held.retention = time.Now().Add(-time.Hour)
	mock.ExpectQuery("GetInspectedAsset").WithArgs(downloadTenant, "chapterhash").WillReturnRows(held.rows())
	mock.ExpectQuery("GetChapterDownloadSpan").WithArgs("chapterhash", downloadTenant).
		WillReturnRows(sqlmock.NewRows([]string{"start_ms", "end_ms", "actual_media_start_ms", "actual_media_end_ms"}).
			AddRow(time.Date(2026, 12, 18, 21, 30, 0, 0, time.UTC).UnixMilli(), time.Date(2026, 12, 18, 23, 30, 0, 0, time.UTC).UnixMilli(), nil, nil))
	resp, err := server.ShareAsset(operator, &foghornpb.ShareAssetRequest{
		TenantId: downloadTenant, ArtifactHash: "chapterhash", ExpiresSeconds: 7 * 24 * 3600, Name: &sharedpb.MediaDownloadName{Title: "Friday Show"},
	})
	if err != nil || resp.GetFilename() != "Friday Show 2026-12-18 2130-2330 UTC.mkv" || store.expiry != 7*24*time.Hour {
		t.Fatalf("share %v, %v (expiry %s)", resp, err, store.expiry)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if _, err := server.ShareAsset(context.Background(), &foghornpb.ShareAssetRequest{TenantId: downloadTenant, ArtifactHash: "chapterhash", ExpiresSeconds: 60}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("share without an operator session: %v", err)
	}
}
