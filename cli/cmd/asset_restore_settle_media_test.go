package cmd

import (
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// TestRebuiltChapterHoldsARestoredSegmentBeforeAHole settles a chapter
// rebuilt with a restored segment in a hole it fills in part. At 15 fps the
// B-frames put each segment's first picture 133 ms after its earliest packet,
// and its audio ends that much before its last picture, so before a hole no
// other piece covers the end of its row on the audio track while its video
// runs past it. The rebuilt file holds the segment's own media at its row,
// so its stored copy is named held.
func TestRebuiltChapterHoldsARestoredSegmentBeforeAHole(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	const start = 1_796_000_000_000
	dir := t.TempDir()
	// One recording sliced into 6 s segments; the third is lost and the
	// fourth, at 18-24 s, never published, so the third's restored copy
	// fills the hole up to 18 s.
	seg := sliceTestStream(t, dir, "slow", 15, 5, 6)
	published := filepath.Join(t.TempDir(), "published.mkv")
	publishSpliceTestMedia(t, published, []string{seg[0], seg[1], seg[4]}, []float64{6, 18, 6})
	c := rebuildSpliceCase(t, published, 2, []lackingSegment{{Name: "3.ts", StartMs: start + 12000, EndMs: start + 18000, Source: seg[2]}}, start)

	row := func(name string, from, to int64) *foghornpb.DVRSegmentRepairRow {
		return &foghornpb.DVRSegmentRepairRow{SegmentName: name, MediaStartMs: start + from, MediaEndMs: start + to, Reclaimed: true}
	}
	rows := []*foghornpb.DVRSegmentRepairRow{row("0.ts", 0, 6000), row("1.ts", 6000, 12000), row("3.ts", 12000, 18000), row("4.ts", 24000, 30000)}
	rows[2].Reclaimed, rows[2].DownloadUrl, rows[2].Repaired = false, seg[2], true
	tracks, err := probeCoverageTracks(t.Context(), c.out)
	if err != nil {
		t.Fatal(err)
	}
	placement, err := placeRestoredFile(t.Context(), c.out, tracks, rows, c.splice.placedLeads())
	if err != nil {
		t.Fatal(err)
	}
	if placement.reason != "" || !slices.Contains(placement.covered, "3.ts") {
		t.Fatalf("the rebuilt file holds %v (%s); want the restored 3.ts held with the published rows", placement.covered, placement.reason)
	}
}
