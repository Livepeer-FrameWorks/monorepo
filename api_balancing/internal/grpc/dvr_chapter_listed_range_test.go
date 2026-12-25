package grpc

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"

	"github.com/DATA-DOG/go-sqlmock"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A fixed interval is valid when positive and within the platform's longest DVR
// horizon, whatever the recording's live rewind window: ten-minute chapters and
// daily chapters on a one-hour window both list from the recording's policy.
func TestListDVRChaptersAcceptsIntervalsIndependentOfTheLiveWindow(t *testing.T) {
	const artifactID = "dvr-short-window"
	for _, interval := range []int32{600, 86400} {
		srv, mock := withControlDBRpcMore(t)
		// A recording that has not started yet lists no chapters, which keeps
		// the enumeration out of this test.
		expectChapterTenant(mock, artifactID)
		expectChapterPolicy(mock, artifactID, control.ChapterModeFixedInterval, interval, 0, 0, 3600)
		resp, err := srv.ListDVRChapters(context.Background(), &foghorncontrolpb.ListDVRChaptersRequest{
			TenantId:      chapterTenant,
			DvrArtifactId: artifactID, Mode: control.ChapterModeFixedInterval, IntervalSeconds: interval,
		})
		if err != nil || len(resp.GetChapters()) != 0 {
			t.Fatalf("interval %d on a 3600 s window: resp=%v err=%v", interval, resp, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}

// A chapter list reports a finalized chapter by the media it holds, which
// rarely equals its scheduled range. A chapter is retrieved by the range the
// list reported for it, and still by its scheduled range. Any other range that
// starts at the chapter is a different range.
func TestRetrieveDVRChapterByItsListedRange(t *testing.T) {
	const (
		artifactID     = "dvr-listed"
		interval       = int32(3600)
		scheduledStart = int64(1_000_000_800_000)
		scheduledEnd   = scheduledStart + 3_600_000
		mediaStart     = scheduledStart + 40
		mediaEnd       = scheduledEnd - 2_500
	)
	for name, tc := range map[string]struct {
		startMs, endMs int64
		want           codes.Code
	}{
		"the range the list reported":        {mediaStart, mediaEnd, codes.OK},
		"the scheduled range":                {scheduledStart, scheduledEnd, codes.OK},
		"media start with the scheduled end": {mediaStart, scheduledEnd, codes.NotFound},
		"scheduled start with the media end": {scheduledStart, mediaEnd, codes.NotFound},
	} {
		t.Run(name, func(t *testing.T) {
			srv, mock := withControlDBRpcMore(t)
			expectChapterTenant(mock, artifactID)
			mock.ExpectQuery(`FROM foghorn\.dvr_chapters`).
				WithArgs(artifactID, control.ChapterModeFixedInterval, interval, tc.startMs).
				WillReturnRows(sqlmock.NewRows(chapterRowColsRpcMore()).AddRow(
					"chapter-listed", artifactID, control.ChapterModeFixedInterval, sql.NullInt32{Int32: interval, Valid: true},
					scheduledStart, scheduledEnd, false,
					"finalized", sql.NullString{String: "playback-art-hash", Valid: true}, sql.NullString{String: "pb-1", Valid: true}, int32(0),
					sql.NullTime{}, sql.NullTime{},
					sql.NullString{}, sql.NullString{}, sql.NullString{}, sql.NullTime{},
					int32(7), false,
					sql.NullInt64{Int64: mediaStart, Valid: true}, sql.NullInt64{Int64: mediaEnd, Valid: true},
					time.Unix(0, 0), int32(0), sql.NullString{}, sql.NullTime{}, sql.NullInt64{}, "{}",
				))
			resp, err := srv.RetrieveDVRChapter(context.Background(), &foghorncontrolpb.RetrieveDVRChapterRequest{
				TenantId:      chapterTenant,
				DvrArtifactId: artifactID, Mode: control.ChapterModeFixedInterval, IntervalSeconds: interval,
				StartMs: tc.startMs, EndMs: tc.endMs,
			})
			if status.Code(err) != tc.want {
				t.Fatalf("code = %s (%v), want %s", status.Code(err), err, tc.want)
			}
			if tc.want == codes.OK && (resp.GetChapterId() != "chapter-listed" || resp.GetStartMs() != scheduledStart ||
				resp.GetEndMs() != scheduledEnd || resp.GetActualMediaStartMs() != mediaStart || resp.GetActualMediaEndMs() != mediaEnd) {
				t.Errorf("response = %v, want the chapter with its scheduled and media ranges", resp)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
