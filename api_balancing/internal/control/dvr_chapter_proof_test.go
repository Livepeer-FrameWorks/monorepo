package control

import "testing"

// A rebuilt chapter row has the range its row had: the stop truncated the last
// chapter at the recording's end, also when the media's own clock runs past it.
func TestProvenChaptersEndWhereTheStopTruncatedThem(t *testing.T) {
	policy := DVRChapterPolicy{Mode: ChapterModeFixedInterval, IntervalSeconds: 60, StartedAtMs: 10_000, EndedAtMs: 175_000}
	ends := map[int64]int64{}
	for _, chapter := range provenChapters("rec", policy, 178_000) {
		ends[chapter.StartMs] = chapter.EndMs
		if chapter.ChapterID != BuildChapterID("rec", ChapterModeFixedInterval, 60, chapter.StartMs) {
			t.Errorf("chapter at %d has ID %s", chapter.StartMs, chapter.ChapterID)
		}
	}
	want := map[int64]int64{0: 60_000, 60_000: 120_000, 120_000: 175_000}
	if len(ends) != len(want) {
		t.Fatalf("chapters %v, want %v", ends, want)
	}
	for start, end := range want {
		if ends[start] != end {
			t.Errorf("chapter at %d ends at %d, want %d", start, ends[start], end)
		}
	}
	// A recording that outlived its last full window keeps the full window.
	policy.EndedAtMs = 185_000
	if got := provenChapters("rec", policy, 178_000)[BuildChapterID("rec", ChapterModeFixedInterval, 60, 120_000)].EndMs; got != 180_000 {
		t.Errorf("a whole last window ends at %d, want 180000", got)
	}
	// Media that starts a window after the recording's end runs to its own end.
	policy.EndedAtMs = 175_000
	if got := provenChapters("rec", policy, 190_000)[BuildChapterID("rec", ChapterModeFixedInterval, 60, 180_000)].EndMs; got != 190_000 {
		t.Errorf("a window past the recording's end ends at %d, want 190000", got)
	}
}
