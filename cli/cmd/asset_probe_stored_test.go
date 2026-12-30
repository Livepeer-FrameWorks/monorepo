package cmd

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"frameworks/cli/pkg/assetprobe"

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

// Segments meet at a chapter's edges, so a chapter can hold less media than
// its window: the stored file is held to the media range the chapter recorded.
// A file shorter than that range still fails.
func TestStoredChapterMediaIsHeldToItsRecordedMediaRange(t *testing.T) {
	start, end := int64(316_242), int64(364_242)
	diagnosis := &foghornpb.DiagnoseDVRResponse{
		Segments: &foghornpb.DVRSegmentSummary{FirstMediaStartMs: 260_000, LastMediaEndMs: 420_000},
		Chapters: []*foghornpb.DVRChapterDiagnosis{
			{ChapterId: "middle", StartMs: 300_000, EndMs: 360_000, ActualMediaStartMs: &start, ActualMediaEndMs: &end},
		},
	}
	expected := chapterExpectedSeconds(diagnosis, "middle")
	if expected != 48 {
		t.Fatalf("a chapter whose segments recorded 48 s expects %.2f s", expected)
	}
	if problem := chapterLeftOutProblem(diagnosis, "middle"); problem != "" {
		t.Fatalf("a chapter that lacks no recorded segment is reported: %s", problem)
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required for generating fixture media")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is required for reading fixture timestamps")
	}
	dir := t.TempDir()
	for name, seconds := range map[string]string{"chapter.mkv": "48", "truncated.mkv": "30"} {
		out, runErr := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25",
			"-t", seconds, "-g", "50", "-c:v", "libx264", "-preset", "ultrafast", filepath.Join(dir, name)).CombinedOutput()
		if runErr != nil {
			t.Fatalf("ffmpeg %s: %v: %s", name, runErr, out)
		}
	}
	server := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer server.Close()
	probe := func(name string) assetprobe.Step {
		info, statErr := os.Stat(filepath.Join(dir, name))
		if statErr != nil {
			t.Fatal(statErr)
		}
		return assetprobe.StoredMediaEnd(t.Context(), server.URL+"/"+name, info.Size(), expected, nil, ffprobe)
	}
	if step := probe("chapter.mkv"); step.Error != "" {
		t.Errorf("the chapter's whole recorded media failed: %+v", step)
	}
	if step := probe("truncated.mkv"); !strings.Contains(step.Error, "ends at") {
		t.Errorf("a file shorter than the recorded media passed: %+v", step)
	}

	// A chapter that lacks a recorded segment and whose file is truncated as
	// well: the step names both, with the times it compared.
	diagnosis.Chapters[0].LeftOutSegments = []*foghornpb.DVRChapterLeftOutSegment{{Sequence: 9, SegmentName: "seg9", MediaStartMs: 340_242, MediaEndMs: 364_242, Status: "uploaded"}}
	diagnosis.Chapters[0].LeftOutCount = 1
	both := withLeftOutSegments(probe("truncated.mkv"), chapterLeftOutProblem(diagnosis, "middle"), nil)
	if !strings.Contains(both.Error, "stored media ends at") || !strings.Contains(both.Error, "sequence 9 seg9") ||
		both.ObservedSeconds == nil || both.RequestedSeconds == nil || *both.RequestedSeconds != 48 {
		t.Errorf("a truncated chapter that lacks a segment does not name both: %+v", both)
	}
}

// Under an operator restore the stored media is the restored file, and the
// segment ledger can still list rows the repair did not compare: they are
// reported without failing the chapter. Without a restore they fail it.
func TestLeftOutSegmentsUnderAnOperatorRestoreAreReportedNotFailed(t *testing.T) {
	observed, requested := 30.0, 30.0
	stored := assetprobe.Step{Name: "stored media end", ObservedSeconds: &observed, RequestedSeconds: &requested, Detail: "media ends at 30.00s of 30.00s"}
	const leftOut = "chapter c holds media 0-30000 ms but lacks 1 recorded segments inside its window 0-60000 ms: sequence 3 seg3 (30000-54000 ms, reclaimed)"

	restored := withLeftOutSegments(stored, leftOut, &assetprobe.Restore{RestoredSeconds: 30, OriginalSeconds: 60})
	if restored.Error != "" || !strings.Contains(restored.Detail, "media ends at 30.00s of 30.00s") ||
		!strings.Contains(restored.Detail, "does not confirm these under the operator restore: "+leftOut) {
		t.Errorf("a restored chapter's unconfirmed segments: %+v", restored)
	}
	unrestored := withLeftOutSegments(stored, leftOut, nil)
	if unrestored.Error != leftOut || unrestored.ObservedSeconds == nil || unrestored.RequestedSeconds == nil {
		t.Errorf("a chapter without a restore that lacks a segment: %+v", unrestored)
	}
	if clean := withLeftOutSegments(stored, "", nil); clean.Error != "" || clean.Detail != stored.Detail {
		t.Errorf("a chapter that lacks nothing changed: %+v", clean)
	}
}

// Foghorn lists at most a limit of a chapter's left-out segments and sends
// the chapter's total; the message counts the total.
func TestLeftOutSegmentsCountTheChaptersTotal(t *testing.T) {
	var listed []*foghornpb.DVRChapterLeftOutSegment
	for seq := range int64(100) {
		listed = append(listed, &foghornpb.DVRChapterLeftOutSegment{Sequence: seq, SegmentName: "s", MediaStartMs: seq * 1000, MediaEndMs: seq*1000 + 1000, Status: "uploaded"})
	}
	diagnosis := &foghornpb.DiagnoseDVRResponse{Chapters: []*foghornpb.DVRChapterDiagnosis{
		{ChapterId: "long", StartMs: 0, EndMs: 3_600_000, LeftOutSegments: listed, LeftOutCount: 150},
	}}
	problem := chapterLeftOutProblem(diagnosis, "long")
	if !strings.Contains(problem, "lacks 150 recorded segments") || !strings.HasSuffix(problem, ", and 140 more") {
		t.Errorf("a chapter with 150 left-out segments, 100 listed: %s", problem)
	}
}

// A chapter finalized without its last segments has a short media range and a
// file of the same length; the segments its window holds outside that range
// are what fail it, each named.
func TestStoredChapterMissingItsLastSegmentsFails(t *testing.T) {
	start, end := int64(364_242), int64(388_242)
	diagnosis := &foghornpb.DiagnoseDVRResponse{
		Segments: &foghornpb.DVRSegmentSummary{FirstMediaStartMs: 260_000, LastMediaEndMs: 436_242},
		Chapters: []*foghornpb.DVRChapterDiagnosis{{
			ChapterId: "last", StartMs: 360_000, EndMs: 420_000, ActualMediaStartMs: &start, ActualMediaEndMs: &end,
			LeftOutSegments: []*foghornpb.DVRChapterLeftOutSegment{
				{Sequence: 5, SegmentName: "seg5", MediaStartMs: 388_242, MediaEndMs: 412_242, Status: "uploaded"},
				{Sequence: 6, SegmentName: "seg6", MediaStartMs: 412_242, MediaEndMs: 436_242, Status: "pending"},
			},
		}},
	}
	if expected := chapterExpectedSeconds(diagnosis, "last"); expected != 24 {
		t.Fatalf("expected %.2f s, want the 24 s actual range", expected)
	}
	problem := chapterLeftOutProblem(diagnosis, "last")
	for _, want := range []string{
		"chapter last holds media 364242-388242 ms but lacks 2 recorded segments inside its window 360000-420000 ms",
		"sequence 5 seg5 (388242-412242 ms, uploaded)",
		"sequence 6 seg6 (412242-436242 ms, pending)",
	} {
		if !strings.Contains(problem, want) {
			t.Errorf("a chapter missing its last segments: %q lacks %q", problem, want)
		}
	}
}
