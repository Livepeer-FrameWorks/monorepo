package grpc

import (
	"context"
	"database/sql/driver"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"

	"github.com/DATA-DOG/go-sqlmock"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// These tests pin the dvrChapter contract: a range is retrievable exactly
// when ListDVRChapters lists it with the same boundaries, and every other
// range is NotFound.

const hourMs = int64(3600) * 1000

const chapterTenant = "tenant-owner"

// expectChapterTenant expects the ownership check for chapterTenant and
// answers that the recording is its own.
func expectChapterTenant(mock sqlmock.Sqlmock, artifactID string) {
	mock.ExpectQuery("GetDVRArtifactTenantID").
		WithArgs(artifactID, chapterTenant).
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow(chapterTenant))
}

func expectChapterPolicy(mock sqlmock.Sqlmock, artifactID, mode string, interval int32, startedAtMs, endedAtMs int64, windowSeconds int32) {
	mock.ExpectQuery(`FROM foghorn\.artifacts`).
		WithArgs(artifactID).
		WillReturnRows(sqlmock.NewRows([]string{
			"dvr_chapter_mode", "dvr_chapter_interval", "started_at_ms", "ended_at_ms", "dvr_window_seconds",
		}).AddRow(mode, interval, startedAtMs, endedAtMs, windowSeconds))
}

func expectRecordingStatus(mock sqlmock.Sqlmock, artifactID, st string) {
	mock.ExpectQuery(`SELECT status FROM foghorn\.artifacts`).
		WithArgs(artifactID).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow(st))
}

func expectChaptersByStart(mock sqlmock.Sqlmock, artifactID, mode string, interval int32, rows ...[]driver.Value) {
	result := sqlmock.NewRows(chapterRowColsRpcMore())
	for _, row := range rows {
		result.AddRow(row...)
	}
	mock.ExpectQuery(`FROM foghorn\.dvr_chapters`).
		WithArgs(artifactID, mode, interval, sqlmock.AnyArg()).
		WillReturnRows(result)
}

func storedChapterRow(chapterID, artifactID, mode string, interval int32, startMs, endMs int64, state, playbackID string) []driver.Value {
	return []driver.Value{
		chapterID, artifactID, mode, interval,
		startMs, endMs, false,
		state, "playback-" + chapterID, playbackID, int32(1),
		nil, nil, nil, nil,
		nil, nil,
		int32(3), false,
		startMs, endMs,
		time.Now(), int32(0), nil, nil, nil, "{}",
	}
}

func TestRetrieveDVRChapterOffPolicyGridNotFound(t *testing.T) {
	nowMs := time.Now().UnixMilli()
	prevHour := (nowMs/hourMs)*hourMs - hourMs
	startedAtMs := prevHour - 2*hourMs + 1234

	cases := []struct {
		name           string
		policyMode     string
		policyInterval int32
		windowSeconds  int32
		reqInterval    int32
		reqEndMs       int64
	}{
		{
			name:       "fixed interval on a window-sized recording",
			policyMode: control.ChapterModeWindowSized, windowSeconds: 3600,
			reqInterval: 3600, reqEndMs: prevHour + hourMs,
		},
		{
			name:       "fixed interval other than the recording's",
			policyMode: control.ChapterModeFixedInterval, policyInterval: 3600, windowSeconds: 3600,
			reqInterval: 7200, reqEndMs: prevHour + 2*hourMs,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, mock := withControlDBRpcMore(t)
			const artifactID = "dvr-off-policy"
			expectChapterTenant(mock, artifactID)
			expectChaptersByStart(mock, artifactID, control.ChapterModeFixedInterval, tc.reqInterval)
			expectChapterPolicy(mock, artifactID, tc.policyMode, tc.policyInterval, startedAtMs, 0, tc.windowSeconds)
			expectRecordingStatus(mock, artifactID, "recording")
			expectChaptersByStart(mock, artifactID, control.ChapterModeFixedInterval, tc.reqInterval)

			resp, err := srv.RetrieveDVRChapter(context.Background(), &foghorncontrolpb.RetrieveDVRChapterRequest{
				TenantId:      chapterTenant,
				DvrArtifactId: artifactID, Mode: control.ChapterModeFixedInterval,
				IntervalSeconds: tc.reqInterval, StartMs: prevHour, EndMs: tc.reqEndMs,
			})
			if status.Code(err) != codes.NotFound {
				t.Fatalf("off-policy range must be NotFound; got resp=%+v err=%v", resp, err)
			}
		})
	}
}

func TestRetrieveDVRChapterFutureStartNotFound(t *testing.T) {
	srv, mock := withControlDBRpcMore(t)
	const artifactID = "dvr-future"
	nowMs := time.Now().UnixMilli()
	nextHour := (nowMs/hourMs)*hourMs + hourMs
	startedAtMs := nextHour - 4*hourMs

	expectChapterTenant(mock, artifactID)
	expectChaptersByStart(mock, artifactID, control.ChapterModeFixedInterval, 3600)
	expectChapterPolicy(mock, artifactID, control.ChapterModeFixedInterval, 3600, startedAtMs, 0, 3600)
	expectRecordingStatus(mock, artifactID, "recording")
	expectChaptersByStart(mock, artifactID, control.ChapterModeFixedInterval, 3600)

	resp, err := srv.RetrieveDVRChapter(context.Background(), &foghorncontrolpb.RetrieveDVRChapterRequest{
		TenantId:      chapterTenant,
		DvrArtifactId: artifactID, Mode: control.ChapterModeFixedInterval,
		IntervalSeconds: 3600, StartMs: nextHour, EndMs: nextHour + hourMs,
	})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("a chapter that has not started must be NotFound; got resp=%+v err=%v", resp, err)
	}
}

func TestListDVRChaptersStopsAtNow(t *testing.T) {
	srv, mock := withControlDBRpcMore(t)
	const artifactID = "dvr-list-future"
	nowMs := time.Now().UnixMilli()
	currentHour := (nowMs / hourMs) * hourMs
	startedAtMs := currentHour - 3*hourMs

	expectChapterTenant(mock, artifactID)
	expectChapterPolicy(mock, artifactID, control.ChapterModeFixedInterval, 3600, startedAtMs, 0, 3600)
	expectRecordingStatus(mock, artifactID, "recording")
	expectChaptersByStart(mock, artifactID, control.ChapterModeFixedInterval, 3600)

	resp, err := srv.ListDVRChapters(context.Background(), &foghorncontrolpb.ListDVRChaptersRequest{
		TenantId:      chapterTenant,
		DvrArtifactId: artifactID,
		RangeStartMs:  currentHour - hourMs,
		RangeEndMs:    currentHour + 3*hourMs,
	})
	if err != nil {
		t.Fatalf("ListDVRChapters: %v", err)
	}
	var starts []int64
	for _, c := range resp.GetChapters() {
		starts = append(starts, c.GetStartMs())
	}
	if len(starts) != 2 || starts[0] != currentHour-hourMs || starts[1] != currentHour {
		t.Fatalf("listed chapter starts = %v, want [%d %d] (none after now)", starts, currentHour-hourMs, currentHour)
	}
	if !resp.GetChapters()[1].GetIsCurrent() {
		t.Fatal("the chapter containing now must be current")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestListedDVRChaptersAreRetrievable lists a live window-sized recording
// whose first chapter has a stored row and whose current chapter is still
// virtual, then retrieves every listed range and expects the listed answer.
func TestListedDVRChaptersAreRetrievable(t *testing.T) {
	srv, mock := withControlDBRpcMore(t)
	const artifactID = "dvr-roundtrip"
	const window = int32(3600)
	startedAtMs := time.Now().UnixMilli() - 90*60*1000
	storedID := "stored-chapter-1"
	stored := storedChapterRow(storedID, artifactID, control.ChapterModeWindowSized, window,
		startedAtMs, startedAtMs+hourMs, control.ChapterStateFinalized, "pb-stored")

	expectChapterTenant(mock, artifactID)
	expectChapterPolicy(mock, artifactID, control.ChapterModeWindowSized, 0, startedAtMs, 0, window)
	expectRecordingStatus(mock, artifactID, "recording")
	expectChaptersByStart(mock, artifactID, control.ChapterModeWindowSized, window, stored)

	listed, err := srv.ListDVRChapters(context.Background(), &foghorncontrolpb.ListDVRChaptersRequest{TenantId: chapterTenant, DvrArtifactId: artifactID})
	if err != nil {
		t.Fatalf("ListDVRChapters: %v", err)
	}
	if len(listed.GetChapters()) != 2 {
		t.Fatalf("listed %d chapters, want stored + current", len(listed.GetChapters()))
	}

	// Stored row: found by start with the listed end.
	expectChapterTenant(mock, artifactID)
	expectChapterPolicy(mock, artifactID, control.ChapterModeWindowSized, 0, startedAtMs, 0, window)
	expectChaptersByStart(mock, artifactID, control.ChapterModeWindowSized, window, stored)
	// Virtual current chapter: no row yet, resolved through the listing.
	expectChapterTenant(mock, artifactID)
	expectChapterPolicy(mock, artifactID, control.ChapterModeWindowSized, 0, startedAtMs, 0, window)
	expectChaptersByStart(mock, artifactID, control.ChapterModeWindowSized, window)
	expectChapterPolicy(mock, artifactID, control.ChapterModeWindowSized, 0, startedAtMs, 0, window)
	expectRecordingStatus(mock, artifactID, "recording")
	expectChaptersByStart(mock, artifactID, control.ChapterModeWindowSized, window)

	for _, ref := range listed.GetChapters() {
		got, err := srv.RetrieveDVRChapter(context.Background(), &foghorncontrolpb.RetrieveDVRChapterRequest{
			TenantId:      chapterTenant,
			DvrArtifactId: artifactID, StartMs: ref.GetStartMs(), EndMs: ref.GetEndMs(),
		})
		if err != nil {
			t.Fatalf("listed range [%d,%d) not retrievable: %v", ref.GetStartMs(), ref.GetEndMs(), err)
		}
		if got.GetChapterId() != ref.GetChapterId() || got.GetState() != ref.GetState() ||
			got.GetStartMs() != ref.GetStartMs() || got.GetEndMs() != ref.GetEndMs() ||
			got.GetIsCurrent() != ref.GetIsCurrent() || got.GetPlaybackId() != ref.GetPlaybackId() {
			t.Fatalf("retrieve answer %+v differs from listed %+v", got, ref)
		}
	}
	if listed.GetChapters()[0].GetChapterId() != storedID || listed.GetChapters()[0].GetPlaybackId() != "pb-stored" {
		t.Fatalf("stored row not listed: %+v", listed.GetChapters()[0])
	}
	if !listed.GetChapters()[1].GetIsCurrent() || listed.GetChapters()[1].GetState() != control.ChapterStateOpen {
		t.Fatalf("current virtual chapter = %+v, want open and current", listed.GetChapters()[1])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestRetrieveDVRChapterStaleEndNotFound covers a chapter whose stored row
// ends before its scheduled end because the recording stopped. The listing
// returns the stored end, so only that range is retrievable; the scheduled
// end names a range the API never lists.
func TestRetrieveDVRChapterStaleEndNotFound(t *testing.T) {
	srv, mock := withControlDBRpcMore(t)
	const artifactID = "dvr-truncated"
	startMs := (time.Now().UnixMilli()/hourMs)*hourMs - 5*hourMs
	stoppedAtMs := startMs + 30*60*1000
	stored := storedChapterRow("truncated-1", artifactID, control.ChapterModeFixedInterval, 3600,
		startMs, stoppedAtMs, control.ChapterStateClosed, "")

	expectChapterTenant(mock, artifactID)
	expectChapterPolicy(mock, artifactID, control.ChapterModeFixedInterval, 3600, startMs, stoppedAtMs, 3600)
	mock.ExpectQuery(`MAX\(media_start_ms\)`).
		WithArgs(artifactID).
		WillReturnRows(sqlmock.NewRows([]string{"last_start_ms"}).AddRow(stoppedAtMs - 6000))
	expectRecordingStatus(mock, artifactID, "completed")
	expectChaptersByStart(mock, artifactID, control.ChapterModeFixedInterval, 3600, stored)
	listed, err := srv.ListDVRChapters(context.Background(), &foghorncontrolpb.ListDVRChaptersRequest{
		TenantId:      chapterTenant,
		DvrArtifactId: artifactID, RangeStartMs: startMs, RangeEndMs: startMs + hourMs,
	})
	if err != nil {
		t.Fatalf("ListDVRChapters: %v", err)
	}
	if len(listed.GetChapters()) != 1 || listed.GetChapters()[0].GetEndMs() != stoppedAtMs {
		t.Fatalf("listing = %+v, want the stored truncated range only", listed.GetChapters())
	}

	expectChapterTenant(mock, artifactID)
	expectChaptersByStart(mock, artifactID, control.ChapterModeFixedInterval, 3600, stored)
	_, err = srv.RetrieveDVRChapter(context.Background(), &foghorncontrolpb.RetrieveDVRChapterRequest{
		TenantId:      chapterTenant,
		DvrArtifactId: artifactID, Mode: control.ChapterModeFixedInterval, IntervalSeconds: 3600,
		StartMs: startMs, EndMs: startMs + hourMs,
	})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("scheduled end of a truncated chapter must be NotFound, got %v", err)
	}

	expectChapterTenant(mock, artifactID)
	expectChaptersByStart(mock, artifactID, control.ChapterModeFixedInterval, 3600, stored)
	got, err := srv.RetrieveDVRChapter(context.Background(), &foghorncontrolpb.RetrieveDVRChapterRequest{
		TenantId:      chapterTenant,
		DvrArtifactId: artifactID, Mode: control.ChapterModeFixedInterval, IntervalSeconds: 3600,
		StartMs: startMs, EndMs: stoppedAtMs,
	})
	if err != nil || got.GetChapterId() != "truncated-1" || got.GetEndMs() != stoppedAtMs {
		t.Fatalf("listed truncated range not retrievable: %+v, %v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
