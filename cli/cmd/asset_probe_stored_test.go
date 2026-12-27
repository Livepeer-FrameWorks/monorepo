package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/protobuf/types/known/timestamppb"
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

// The restore in effect carries what the media covered before it: the
// recording's span for a chapter, the replaced media's duration otherwise.
func TestStoredMediaRestoreNamesWhatTheRestoreReplaced(t *testing.T) {
	if storedMediaRestore(nil, true, 45) != nil {
		t.Fatal("an asset without a restore in effect reported one")
	}
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	marker := &foghornpb.InspectedRestore{CommittedAt: timestamppb.New(at), OperatorId: "op-1", RestoredDurationMs: 12_000, ReplacedDurationMs: 30_000}
	chapter := storedMediaRestore(marker, true, 45)
	if chapter == nil || !chapter.CommittedAt.Equal(at) || chapter.OperatorID != "op-1" || chapter.RestoredSeconds != 12 || chapter.OriginalSeconds != 45 {
		t.Fatalf("chapter restore: %+v", chapter)
	}
	if vod := storedMediaRestore(marker, false, 12); vod == nil || vod.RestoredSeconds != 12 || vod.OriginalSeconds != 30 {
		t.Fatalf("VOD restore: %+v", vod)
	}
}

// Inspection shows the restore whose file is the stored media.
func TestAssetInspectShowsTheOperatorRestore(t *testing.T) {
	var out bytes.Buffer
	err := writeAssetInspect(&out, "foghorn-us", &commodorepb.AdminResolveAssetResponse{PlaybackId: "chapter-play"},
		&foghornpb.InspectAssetResponse{ArtifactHash: "asset", OperatorRestore: &foghornpb.InspectedRestore{
			CommittedAt: timestamppb.New(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)), OperatorId: "op-1",
			RestoredDurationMs: 12_000, ReplacedDurationMs: 45_000, SizeBytes: 1500,
		}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if want := "Operator restore 2026-12-28T10:00:00Z by op-1: 1500 bytes, 12000 ms (replaced 45000 ms)"; !strings.Contains(out.String(), want) {
		t.Fatalf("text missing %q in %s", want, out.String())
	}
}
