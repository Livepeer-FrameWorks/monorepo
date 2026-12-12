package cmd

import (
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/periscope"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
)

func TestPlaybackQoeReportsEdgeSampleWithoutViewerData(t *testing.T) {
	privateURL := "https://edge.example/watch?token=redacted-secret"
	data := &periscopepb.GetSessionQoeDetailResponse{
		Sessions: []*periscopepb.SessionQoeDetail{
			{NodeId: "edge-a", ServingClusterId: "us", ClientSessionId: "redacted-id", RequestUrl: &privateURL, FatalError: true},
			{NodeId: "edge-a", ServingClusterId: "us", FirstFrame: true, PlayedMs: 800, SeekWaitMs: 100},
			{NodeId: "edge-b", ServingClusterId: "us", FirstFrame: true, PlayedMs: 10_000, FatalError: true},
			{},
		},
		Pagination: &commonpb.CursorPaginationResponse{TotalCount: 15, HasNextPage: true},
	}
	stats := playbackQoeFromSessions("saved-media", periscope.TimeRangeOpts{}, data)
	if stats.SampledSessions != 4 || stats.TotalSessions != 15 || !stats.Truncated || len(stats.Edges) != 3 || stats.Edges[0].NodeID != "" {
		t.Fatalf("sample did not preserve coverage: %+v", stats)
	}
	if a, b := stats.Edges[1], stats.Edges[2]; a.StartupFailures != 1 || a.SeekWaitMS != 100 || a.PlayedUnderTen != 1 ||
		b.PlaybackFailures != 1 || b.PlayedUnderTen != 0 {
		t.Fatalf("wrong edge counters: %+v %+v", a, b)
	}
	for _, jsonOutput := range []bool{false, true} {
		var report strings.Builder
		if err := writePlaybackQoe(&report, stats, jsonOutput); err != nil || !strings.Contains(report.String(), "edge-a") || strings.Contains(report.String(), "redacted-") {
			t.Fatalf("QoE report leaked data or omitted edge: %s (%v)", report.String(), err)
		}
	}
}
