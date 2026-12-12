package handlers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/sirupsen/logrus"
)

func writeChapterSegments(t *testing.T, names ...string) {
	t.Helper()
	storage := t.TempDir()
	appconfigtest.Setenv(t, "HELMSMAN_STORAGE_LOCAL_PATH", storage)
	segDir := filepath.Join(storage, "dvr", "stream-1", "dvr-hash", "segments")
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(segDir, name), []byte("ts"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// An RTMP encoder that reconnects leaves seconds without segments inside
// one recording: Mist logs PUSH_INPUT_CLOSE, then restarts the DVR on the
// same dvr_hash about 3-4 s later. The chapter finalizes with the gap as an
// HLS discontinuity and reports it, instead of failing as LEDGER_INCONSISTENT.
func TestBuildChapterHLSWritesReconnectGapAsDiscontinuity(t *testing.T) {
	writeChapterSegments(t, "a.ts", "b.ts", "c.ts")
	base := time.Date(2026, 12, 10, 20, 0, 0, 0, time.UTC).UnixMilli()
	reconnect := base + 12000 + 3600
	req := &ipcpb.ProcessingJobRequest{
		SourceDvrHash: "dvr-hash", SourceChapterId: "chapter",
		SourceSegments: []*ipcpb.DVRChapterSegmentRef{
			{SegmentName: "c.ts", MediaStartMs: reconnect, MediaEndMs: reconnect + 6000, DurationMs: 6000},
			{SegmentName: "a.ts", MediaStartMs: base, MediaEndMs: base + 6000, DurationMs: 6000},
			{SegmentName: "b.ts", MediaStartMs: base + 6000, MediaEndMs: base + 12000, DurationMs: 6000},
		},
	}
	manifestPath := filepath.Join(t.TempDir(), "chapter.m3u8")
	h := &ProcessingJobHandler{}
	count, gaps, startMs, endMs, detail, err := h.buildChapterHLS(context.Background(), logrus.NewEntry(logrus.New()), req, manifestPath, t.TempDir())
	if err != nil || detail != "" || count != 3 {
		t.Fatalf("reconnect gap must not fail the chapter: count=%d detail=%q err=%v", count, detail, err)
	}
	if len(gaps) != 1 || gaps[0].startMs != base+12000 || gaps[0].endMs != reconnect || gaps[0].beforeIndex != 2 {
		t.Fatalf("gaps = %+v, want one gap %d..%d before segment 2", gaps, base+12000, reconnect)
	}
	if got, want := chapterGapsOutput(gaps), "1796932812000-1796932815600"; got != want {
		t.Fatalf("chapter_gap_ranges = %q, want %q", got, want)
	}
	if chapterGapsTotalMs(gaps) != 3600 {
		t.Fatalf("gap total = %d, want 3600", chapterGapsTotalMs(gaps))
	}
	if startMs != base || endMs != reconnect+6000 {
		t.Fatalf("media span = %d..%d, want %d..%d", startMs, endMs, base, reconnect+6000)
	}
	manifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(manifest)
	if strings.Count(text, "#EXT-X-DISCONTINUITY\n") != 1 {
		t.Fatalf("manifest needs exactly one discontinuity:\n%s", text)
	}
	afterGap := "#EXT-X-DISCONTINUITY\n#EXT-X-PROGRAM-DATE-TIME:" + time.UnixMilli(reconnect).UTC().Format(time.RFC3339Nano) + "\n"
	if !strings.Contains(text, afterGap) || strings.Index(text, afterGap) < strings.Index(text, "b.ts") {
		t.Fatalf("discontinuity must open the first segment after the gap at its own wall clock:\n%s", text)
	}
}

// Playlist-derived segment bounds drift by milliseconds inside one
// continuous recording; drift up to the shared tolerance is no gap.
func TestBuildChapterHLSTreatsMillisecondDriftAsContinuous(t *testing.T) {
	writeChapterSegments(t, "a.ts", "b.ts")
	req := &ipcpb.ProcessingJobRequest{
		SourceDvrHash: "dvr-hash", SourceChapterId: "chapter",
		SourceSegments: []*ipcpb.DVRChapterSegmentRef{
			{SegmentName: "a.ts", MediaStartMs: 1000, MediaEndMs: 9013, DurationMs: 8013},
			{SegmentName: "b.ts", MediaStartMs: 9013 + dvrpolicy.SegmentGapToleranceMs, MediaEndMs: 16013, DurationMs: 6000},
		},
	}
	manifestPath := filepath.Join(t.TempDir(), "chapter.m3u8")
	h := &ProcessingJobHandler{}
	count, gaps, _, _, detail, err := h.buildChapterHLS(context.Background(), logrus.NewEntry(logrus.New()), req, manifestPath, t.TempDir())
	if err != nil || detail != "" || count != 2 || len(gaps) != 0 {
		t.Fatalf("drift within tolerance: count=%d gaps=%+v detail=%q err=%v", count, gaps, detail, err)
	}
	manifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(manifest), "DISCONTINUITY") {
		t.Fatalf("continuous recording must not carry a discontinuity:\n%s", manifest)
	}
}
