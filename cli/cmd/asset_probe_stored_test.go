package cmd

import (
	"testing"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// A chapter's window can reach past the recording, before its first segment
// or after its last; the media it should hold is only the overlap.
func TestChapterExpectedSecondsIsTheRecordedPartOfItsWindow(t *testing.T) {
	diagnosis := &foghornpb.DiagnoseDVRResponse{
		Segments: &foghornpb.DVRSegmentSummary{FirstMediaStartMs: 10_000, LastMediaEndMs: 5_000_000},
		Chapters: []*foghornpb.DVRChapterDiagnosis{
			{ChapterId: "first", StartMs: 0, EndMs: 1_810_000},
			{ChapterId: "middle", StartMs: 1_810_000, EndMs: 3_610_000},
			{ChapterId: "last", StartMs: 3_610_000, EndMs: 5_410_000},
		},
	}
	for id, want := range map[string]float64{"first": 1800, "middle": 1800, "last": 1390, "absent": 0} {
		if got := chapterExpectedSeconds(diagnosis, id); got != want {
			t.Errorf("chapter %s: got %.1fs, want %.1fs", id, got, want)
		}
	}
	if got := chapterExpectedSeconds(&foghornpb.DiagnoseDVRResponse{Chapters: diagnosis.Chapters}, "first"); got != 0 {
		t.Errorf("a recording without segment times has no expected duration, got %.1fs", got)
	}
}
