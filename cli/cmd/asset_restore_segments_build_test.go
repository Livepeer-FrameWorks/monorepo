package cmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// writeTestSegments encodes 6 s MPEG-TS segments of one continuous stream,
// as a recording's node writes them, with a JPEG-free H.264 and AAC layout.
func writeTestSegments(t *testing.T, dir string, count int) []string {
	t.Helper()
	pattern := filepath.Join(dir, "seg_%d.ts")
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x180:rate=25:duration=%d", count*6),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=%d", count*6), "-c:v", "libx264", "-g", "50", "-keyint_min", "50",
		"-sc_threshold", "0", "-force_key_frames", "expr:gte(t,n_forced*6)", "-c:a", "aac", "-f", "segment", "-segment_time", "6",
		"-segment_format", "mpegts", "-segment_start_number", "1", pattern)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("encode segments: %v: %s", err, out)
	}
	paths := make([]string, count)
	for i := range paths {
		paths[i] = filepath.Join(dir, fmt.Sprintf("seg_%d.ts", i+1))
	}
	return paths
}

// The rebuilt chapter holds the published media's runs and the restored
// segments in their holes, and keeps a hole nothing fills as a jump.
func TestBuildChapterSpliceFillsHolesWithRealMedia(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	dir := t.TempDir()
	segments := writeTestSegments(t, dir, 8)
	// The published chapter lacks segments 3 and 6-7: its media jumps from
	// 12 s to 18 s and from 30 s to 42 s, as a chapter built without them does.
	var list strings.Builder
	list.WriteString("ffconcat version 1.0\n")
	for i, path := range segments {
		n := i + 1
		if n == 3 || n == 6 || n == 7 {
			continue
		}
		next := n + 1
		for next == 3 || next == 6 || next == 7 {
			next++
		}
		fmt.Fprintf(&list, "file '%s'\nduration %d\n", path, (next-n)*6)
	}
	listPath := filepath.Join(dir, "published.ffconcat")
	if err := os.WriteFile(listPath, []byte(list.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	published := filepath.Join(dir, "published.mkv")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "concat", "-safe", "0", "-i", listPath, "-c", "copy", published).CombinedOutput(); err != nil {
		t.Fatalf("build published chapter: %v: %s", err, out)
	}
	ctx := context.Background()
	_, runs, err := probePublishedMedia(ctx, published)
	if err != nil || len(runs) != 3 {
		t.Fatalf("published runs %v, %v", runs, err)
	}
	const start = 1_796_000_000_000
	lacking := []lackingSegment{
		{Name: "seg_3.ts", StartMs: start + 12000, EndMs: start + 18000, Source: segments[2]},
		{Name: "seg_6.ts", StartMs: start + 30000, EndMs: start + 36000, Source: segments[5]},
	}
	if err = probePictureLeads(ctx, lacking); err != nil {
		t.Fatal(err)
	}
	splice, err := planChapterSplice(runs, lacking, start)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	out, err := buildChapterSplice(ctx, work, published, runs, splice)
	if err != nil {
		t.Fatal(err)
	}
	_, got, err := probePublishedMedia(ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	// The published runs keep their place to the millisecond; the restored
	// segments close the 12-18 s and 30-36 s holes and 36-42 s stays one.
	if len(got) != 2 || abs64(got[0].StartMs-runs[0].StartMs) > 2 || abs64(got[1].StartMs-runs[2].StartMs) > 2 ||
		abs64(got[0].EndMs-(runs[1].EndMs+6000)) > spliceToleranceMs {
		t.Fatalf("rebuilt runs %v from published runs %v", got, runs)
	}
	if err = checkAssetRestoreTracks(mustTracks(t, out), nil, false); err != nil {
		t.Fatal(err)
	}
	// Each restored segment's pictures are in the rebuilt file at its place;
	// another segment's copy is not.
	if missing, lackErr := spliceLacks(ctx, out, splice); lackErr != nil || len(missing) != 0 {
		t.Fatalf("the rebuilt file lacks %v (%v)", missing, lackErr)
	}
	swapped := splice
	swapped.Filled = []lackingSegment{{Name: "seg_3.ts", StartMs: start + 12000, EndMs: start + 18000, Source: segments[5]}}
	if missing, lackErr := spliceLacks(ctx, out, swapped); lackErr != nil || len(missing) != 1 {
		t.Fatalf("another segment's copy passed as seg_3.ts: missing %v (%v)", missing, lackErr)
	}
}

func mustTracks(t *testing.T, path string) []assetRestoreTrack {
	t.Helper()
	tracks, err := probeAssetRestoreTracks(context.Background(), path, true)
	if err != nil {
		t.Fatal(err)
	}
	return tracks
}
