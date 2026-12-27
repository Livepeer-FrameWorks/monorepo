package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"frameworks/cli/pkg/assetprobe"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAssetProbeRegistration(t *testing.T) {
	cmd, _, err := NewRootCmd().Find([]string{"asset", "probe", "playback-id"})
	if err != nil || cmd.Name() != "probe" || cmd.Flags().Lookup("edge") == nil || cmd.Flags().Lookup("viewer-token-file") == nil {
		t.Fatalf("asset probe command: %v, %v", cmd, err)
	}
}

func TestAssetProbeRendersFirstFailureInTextAndJSON(t *testing.T) {
	report := assetProbeReport{PlaybackID: "asset", Edge: "edge-a", Steps: []assetprobe.Step{
		{Name: "stream info"}, {Name: "HLS middle", Error: "HTTP 503"}, {Name: "MP4 end", Error: "seek timed out"},
	}}
	var out bytes.Buffer
	err := writeAssetProbe(&out, report, true)
	if err == nil || !strings.Contains(err.Error(), "HLS middle") {
		t.Fatalf("expected a failing command result, got %v", err)
	}
	var wire assetProbeReport
	if err = json.Unmarshal(out.Bytes(), &wire); err != nil || wire.FirstFailure != "HLS middle" || wire.Edge != "edge-a" {
		t.Fatalf("report %s, err %v", &out, err)
	}
	out.Reset()
	err = writeAssetProbe(&out, report, false)
	if err == nil || !strings.Contains(out.String(), "FAIL  HLS middle  HTTP 503") || !strings.Contains(out.String(), "PASS  stream info") {
		t.Fatalf("report %s, err %v", &out, err)
	}
}

// The recording's segment gaps inside a chapter become gaps of the chapter's
// own timeline, counted from its first media.
func TestChapterGapsAreRelativeToTheChapterMedia(t *testing.T) {
	diagnosis := &foghornpb.DiagnoseDVRResponse{
		Segments: &foghornpb.DVRSegmentSummary{FirstMediaStartMs: 1_000_000, LastMediaEndMs: 1_100_000, Gaps: []*foghornpb.DVRSegmentGap{
			{StartMs: 1_012_800, EndMs: 1_025_600}, {StartMs: 1_090_000, EndMs: 1_095_000},
		}},
		Chapters: []*foghornpb.DVRChapterDiagnosis{{ChapterId: "c1", StartMs: 990_000, EndMs: 1_050_000}},
	}
	gaps := chapterGaps(diagnosis, "c1")
	if len(gaps) != 1 || gaps[0].StartSeconds != 12.8 || gaps[0].EndSeconds != 25.6 {
		t.Fatalf("gaps = %+v, want 12.8-25.6 s", gaps)
	}
}

// A refusal by the content's playback policy says how to probe such content,
// without repeating the edge's message.
func TestViewerRoutingRefusalNamesThePlaybackPolicy(t *testing.T) {
	err := assetProbeViewerError(status.Error(codes.PermissionDenied, "playback access denied: https://edge.example/secret"))
	if !strings.Contains(err.Error(), "PermissionDenied") || !strings.Contains(err.Error(), "--viewer-token-file") || strings.Contains(err.Error(), "edge.example") {
		t.Fatalf("err = %v", err)
	}
	if err = assetProbeViewerError(status.Error(codes.Unavailable, "x")); err.Error() != "viewer resolution failed (Unavailable)" {
		t.Fatalf("err = %v", err)
	}
}
