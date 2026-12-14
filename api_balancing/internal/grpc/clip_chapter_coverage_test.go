package grpc

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestFindClipChapterCoverage(t *testing.T) {
	serviceCtx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	jwtCtx := context.WithValue(context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyTenantID, testTenantID)
	valid := func() *foghornpb.FindClipChapterCoverageRequest {
		return &foghornpb.FindClipChapterCoverageRequest{
			TenantId: testTenantID, StreamInternalName: "stream-1", RangeStartMs: 30000, RangeEndMs: 60000,
		}
	}

	t.Run("rejects callers without service authentication", func(t *testing.T) {
		srv, mock := newDispatchServer(t)
		if _, err := srv.FindClipChapterCoverage(jwtCtx, valid()); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("tenant JWT caller = %v, want PermissionDenied", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("rejects requests without a tenant or a positive range", func(t *testing.T) {
		srv, _ := newDispatchServer(t)
		for name, mutate := range map[string]func(*foghornpb.FindClipChapterCoverageRequest){
			"no tenant":     func(r *foghornpb.FindClipChapterCoverageRequest) { r.TenantId = "" },
			"no stream":     func(r *foghornpb.FindClipChapterCoverageRequest) { r.StreamInternalName = " " },
			"empty range":   func(r *foghornpb.FindClipChapterCoverageRequest) { r.RangeEndMs = r.RangeStartMs },
			"no wall clock": func(r *foghornpb.FindClipChapterCoverageRequest) { r.RangeStartMs = 0 },
		} {
			req := valid()
			mutate(req)
			if _, err := srv.FindClipChapterCoverage(serviceCtx, req); status.Code(err) != codes.InvalidArgument {
				t.Errorf("%s = %v, want InvalidArgument", name, err)
			}
		}
	})

	t.Run("reports the held run and parent of the chapter CreateClip would use", func(t *testing.T) {
		srv, mock := newDispatchServer(t)
		mock.ExpectQuery(`SELECT COALESCE\(c.playback_artifact_hash, ''\)`).
			WithArgs(int64(30000), int64(60000), "stream-1", testTenantID).
			WillReturnRows(sqlmock.NewRows(chapterOverlapColumns).
				AddRow("chap-gap", int64(30000), int64(60000), int64(0), "{40000}", "{45000}", "dvr-a"))
		resp, err := srv.FindClipChapterCoverage(serviceCtx, valid())
		if err != nil {
			t.Fatal(err)
		}
		if resp.GetPlaybackArtifactHash() != "chap-gap" || resp.GetDvrArtifactHash() != "dvr-a" ||
			resp.GetCoveredStartMs() != 45000 || resp.GetCoveredEndMs() != 60000 {
			t.Fatalf("coverage = %v, want chap-gap of dvr-a holding [45000,60000)", resp)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("no overlapping chapter is an empty answer", func(t *testing.T) {
		srv, mock := newDispatchServer(t)
		mock.ExpectQuery(`SELECT COALESCE\(c.playback_artifact_hash, ''\)`).
			WithArgs(int64(30000), int64(60000), "stream-1", testTenantID).
			WillReturnRows(sqlmock.NewRows(chapterOverlapColumns))
		resp, err := srv.FindClipChapterCoverage(serviceCtx, valid())
		if err != nil || resp.GetPlaybackArtifactHash() != "" {
			t.Fatalf("coverage = %v, %v; want an empty answer", resp, err)
		}
	})

	t.Run("a ledger read failure is an error, never an empty answer", func(t *testing.T) {
		srv, mock := newDispatchServer(t)
		mock.ExpectQuery(`SELECT COALESCE\(c.playback_artifact_hash, ''\)`).
			WillReturnError(errors.New("connection reset"))
		if _, err := srv.FindClipChapterCoverage(serviceCtx, valid()); status.Code(err) != codes.Unavailable {
			t.Fatalf("ledger failure = %v, want Unavailable", err)
		}
	})
}
