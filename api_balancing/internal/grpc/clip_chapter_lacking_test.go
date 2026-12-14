package grpc

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// A chapter's served version lacks the segments its dispatch left out. A clip
// cut from it would hold a hole, so its coverage is the longest part of the
// overlap the version holds, and a chapter that holds the clip range whole
// wins over a longer overlap with a hole.
func TestChapterArtifactBestOverlap_SubtractsSegmentsTheVersionLacks(t *testing.T) {
	srv, mock := newDispatchServer(t)
	rows := sqlmock.NewRows(chapterOverlapColumns).
		AddRow("chap-gap", int64(0), int64(60000), int64(0), "{10000,25000}", "{25000,40000}", "dvr-gap").
		AddRow("chap-whole", int64(30000), int64(60000), int64(30000), "{}", "{}", "dvr-whole")
	mock.ExpectQuery(`SELECT COALESCE\(c.playback_artifact_hash, ''\)`).
		WithArgs(int64(0), int64(60000), "stream-1", testTenantID).
		WillReturnRows(rows)

	got, err := srv.chapterArtifactBestOverlap(context.Background(), testTenantID, "stream-1", 0, 60000)
	if err != nil {
		t.Fatal(err)
	}
	if got.PlaybackArtifactHash != "chap-whole" || got.OverlapStart != 30000 || got.OverlapEnd != 60000 || got.DVRArtifactHash != "dvr-whole" {
		t.Fatalf("best = %+v, want chap-whole [30000,60000): chap-gap holds only [40000,60000)", got)
	}
}

func TestLongestRunWithout(t *testing.T) {
	cases := []struct {
		name               string
		holeStart, holeEnd []int64
		wantStart, wantEnd int64
	}{
		{"no holes", nil, nil, 0, 100},
		{"hole in the middle keeps the longer side", []int64{30}, []int64{40}, 40, 100},
		{"holes past the range are ignored", []int64{150}, []int64{160}, 0, 100},
		{"hole overlapping the start", []int64{-10}, []int64{20}, 20, 100},
		{"range wholly lacking", []int64{0}, []int64{100}, 0, 0},
	}
	for _, tc := range cases {
		s, e := longestRunWithout(0, 100, tc.holeStart, tc.holeEnd)
		if s != tc.wantStart || e != tc.wantEnd {
			t.Errorf("%s: got [%d,%d), want [%d,%d)", tc.name, s, e, tc.wantStart, tc.wantEnd)
		}
	}
}
