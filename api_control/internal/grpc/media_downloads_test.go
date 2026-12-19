package grpc

import (
	"context"
	"database/sql"
	"net"
	"testing"
	"time"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/DATA-DOG/go-sqlmock"
	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type mediaDownloadFoghorn struct {
	foghornpb.UnimplementedVodControlServiceServer
	request *sharedpb.CreateMediaDownloadRequest
	err     error
}

func (f *mediaDownloadFoghorn) CreateMediaDownload(_ context.Context, req *sharedpb.CreateMediaDownloadRequest) (*sharedpb.CreateMediaDownloadResponse, error) {
	f.request = req
	if f.err != nil {
		return nil, f.err
	}
	return &sharedpb.CreateMediaDownloadResponse{Url: "https://store/chapter.mkv", SizeBytes: 5 << 30, Filename: "Show 2026-12-18 2130-2330 UTC.mkv", ArtifactType: "chapter"}, nil
}

// routeToFakeFoghorn points the tenant's "origin" cluster at an in-process Foghorn.
func routeToFakeFoghorn(t *testing.T, server *CommodoreServer, remote foghornpb.VodControlServiceServer) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rpc := grpc.NewServer()
	foghornpb.RegisterVodControlServiceServer(rpc, remote)
	go func() { _ = rpc.Serve(listener) }()
	t.Cleanup(func() { rpc.Stop(); _ = listener.Close() })
	pool := foghornclient.NewPool(foghornclient.PoolConfig{AllowInsecure: true, Timeout: time.Second, Logger: logrus.New()})
	t.Cleanup(func() { _ = pool.Close() })
	server.foghornPool, server.routeCacheTTL = pool, time.Minute
	server.routeCache = map[string]*clusterRoute{testTenantID: {
		clusterID: "primary", foghornAddr: "unreachable.invalid:1", resolvedAt: time.Now(),
		clusterPeers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: "origin", FoghornGrpcAddr: listener.Addr().String()}},
	}}
}

func mediaDownloadTargetRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"kind", "artifact_hash", "origin_cluster_id", "title", "filename", "stream_title", "starts_at_ms", "duration_ms"})
}

func TestMediaDownloadRefusesAnonymousForeignAndAbsentMedia(t *testing.T) {
	server, mock, done := newMockServer(t)
	defer done()
	remote := &mediaDownloadFoghorn{}
	routeToFakeFoghorn(t, server, remote)
	if _, err := server.CreateMediaDownload(context.Background(), &sharedpb.CreateMediaDownloadRequest{ArtifactHash: "chapter"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("anonymous download: %v", err)
	}
	owner := ctxAs("u1", testTenantID, "owner")
	if _, err := server.CreateMediaDownload(owner, &sharedpb.CreateMediaDownloadRequest{TenantId: "other-tenant", ArtifactHash: "chapter"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-tenant request: %v", err)
	}
	if _, err := server.CreateMediaDownload(owner, &sharedpb.CreateMediaDownloadRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty identifier: %v", err)
	}
	// Another tenant's chapter is invisible to the tenant-scoped lookup: no grant is consumed and no cell is asked.
	mock.ExpectQuery("ResolveMediaDownloadTarget").WithArgs("foreign-chapter", testTenantID).WillReturnError(sql.ErrNoRows)
	if _, err := server.CreateMediaDownload(owner, &sharedpb.CreateMediaDownloadRequest{ArtifactHash: "foreign-chapter"}); status.Code(err) != codes.NotFound {
		t.Fatalf("foreign chapter disclosed: %v", err)
	}
	if remote.request != nil {
		t.Fatalf("Foghorn asked for a foreign chapter: %v", remote.request)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMediaDownloadRoutesChapterToOwnerWithNameAndRecordsGrant(t *testing.T) {
	server, mock, done := newMockServer(t)
	defer done()
	remote := &mediaDownloadFoghorn{}
	routeToFakeFoghorn(t, server, remote)
	mock.ExpectQuery("ResolveMediaDownloadTarget").WithArgs("ChapterPlayback", testTenantID).
		WillReturnRows(mediaDownloadTargetRows().AddRow("chapter", "chapter-hash", "origin", "", "", "Friday Show", int64(0), int64(0)))
	mock.ExpectQuery("ConsumeVodOriginalDownloadGrant").WithArgs(testTenantID, int32(3), int32(12)).
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow(testTenantID))
	mock.ExpectBegin()
	expectLegacyEventInsert(mock, "media.download_issued")
	mock.ExpectCommit()
	resp, err := server.CreateMediaDownload(ctxAs("u1", testTenantID, "owner"), &sharedpb.CreateMediaDownloadRequest{
		ArtifactHash: "ChapterPlayback", Name: &sharedpb.MediaDownloadName{Title: "caller-chosen"},
	})
	if err != nil || resp.GetUrl() != "https://store/chapter.mkv" || resp.GetFilename() == "" {
		t.Fatalf("download=%v error=%v", resp, err)
	}
	got := remote.request
	if got.GetTenantId() != testTenantID || got.GetArtifactHash() != "chapter-hash" || got.GetActor() == nil {
		t.Fatalf("owner did not receive the tenant-scoped artifact: %v", got)
	}
	if got.GetName().GetTitle() != "Friday Show" || got.GetName().GetStartsAt() != nil {
		t.Fatalf("chapter name must come from the catalog, not the caller: %v", got.GetName())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMediaDownloadSharesTheOriginalDownloadBucket(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		code codes.Code
	}{{"exhausted", sql.ErrNoRows, codes.ResourceExhausted}, {"unavailable", sql.ErrConnDone, codes.Unavailable}} {
		t.Run(test.name, func(t *testing.T) {
			server, mock, done := newMockServer(t)
			defer done()
			remote := &mediaDownloadFoghorn{}
			routeToFakeFoghorn(t, server, remote)
			mock.ExpectQuery("ResolveMediaDownloadTarget").WithArgs("clip-hash", testTenantID).
				WillReturnRows(mediaDownloadTargetRows().AddRow("clip", "clip-hash", "origin", "Goal", "", "Match", int64(0), int64(0)))
			mock.ExpectQuery("ConsumeVodOriginalDownloadGrant").WithArgs(testTenantID, int32(3), int32(12)).WillReturnError(test.err)
			_, err := server.CreateMediaDownload(ctxAs("u1", testTenantID, "owner"), &sharedpb.CreateMediaDownloadRequest{ArtifactHash: "clip-hash"})
			if status.Code(err) != test.code {
				t.Fatalf("bucket returned %v, want %v", err, test.code)
			}
			if remote.request != nil {
				t.Fatal("Foghorn issued a grant past the tenant limit")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMediaDownloadPassesOwnerRefusalsThroughWithoutRecordingAGrant(t *testing.T) {
	server, mock, done := newMockServer(t)
	defer done()
	remote := &mediaDownloadFoghorn{err: status.Error(codes.FailedPrecondition, "This recording is still being saved to storage; try again shortly")}
	routeToFakeFoghorn(t, server, remote)
	mock.ExpectQuery("ResolveMediaDownloadTarget").WithArgs("chapter-hash", testTenantID).
		WillReturnRows(mediaDownloadTargetRows().AddRow("chapter", "chapter-hash", "origin", "", "", "Show", int64(0), int64(0)))
	mock.ExpectQuery("ConsumeVodOriginalDownloadGrant").WithArgs(testTenantID, int32(3), int32(12)).
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow(testTenantID))
	_, err := server.CreateMediaDownload(ctxAs("u1", testTenantID, "owner"), &sharedpb.CreateMediaDownloadRequest{ArtifactHash: "chapter-hash"})
	if status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != "This recording is still being saved to storage; try again shortly" {
		t.Fatalf("unsynced refusal = %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMediaDownloadNameFollowsTheCatalog(t *testing.T) {
	start := time.Date(2026, 12, 18, 21, 30, 0, 0, time.UTC)
	for _, test := range []struct {
		name      string
		row       commodoredb.ResolveMediaDownloadTargetRow
		title     string
		withRange bool
	}{
		{"titled clip", commodoredb.ResolveMediaDownloadTargetRow{Kind: "clip", Title: "Goal", StreamTitle: "Match", StartsAtMs: start.UnixMilli(), DurationMs: 90_000}, "Goal", true},
		{"untitled clip", commodoredb.ResolveMediaDownloadTargetRow{Kind: "clip", StreamTitle: "Match", StartsAtMs: start.UnixMilli(), DurationMs: 90_000}, "Match", true},
		{"chapter", commodoredb.ResolveMediaDownloadTargetRow{Kind: "chapter", StreamTitle: "Friday Show"}, "Friday Show", false},
		{"titled upload", commodoredb.ResolveMediaDownloadTargetRow{Kind: "vod", Title: "Keynote", Filename: "phone.mov"}, "Keynote", false},
		{"untitled upload", commodoredb.ResolveMediaDownloadTargetRow{Kind: "vod", Filename: "phone.mov"}, "phone", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			name := mediaDownloadName(test.row)
			if name.GetTitle() != test.title {
				t.Fatalf("title %q, want %q", name.GetTitle(), test.title)
			}
			if test.withRange && (!name.GetStartsAt().AsTime().Equal(start) || !name.GetEndsAt().AsTime().Equal(start.Add(90*time.Second))) {
				t.Fatalf("clip span = %v .. %v", name.GetStartsAt(), name.GetEndsAt())
			}
			if !test.withRange && (name.GetStartsAt() != nil || name.GetEndsAt() != nil) {
				t.Fatalf("unexpected span %v", name)
			}
		})
	}
}
