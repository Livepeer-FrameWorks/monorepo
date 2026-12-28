package cmd

import (
	"strings"
	"testing"
)

// A 60 s chapter whose published media lacks 12-18 s and 36-48 s.
func publishedWithHoles() []mediaSpan {
	return []mediaSpan{{0, 12000}, {18000, 36000}, {48000, 60000}}
}

func TestMediaRunsSplitsAtTimestampJumps(t *testing.T) {
	var packets []mediaSpan
	for _, run := range publishedWithHoles() {
		for at := run.StartMs; at < run.EndMs; at += 40 {
			packets = append(packets, mediaSpan{at, at + 40})
		}
	}
	// Decode order puts a B-frame's later timestamp first.
	packets[1], packets[2] = packets[2], packets[1]
	runs := mediaRuns(packets)
	if len(runs) != 3 || runs[0] != (mediaSpan{0, 12000}) || runs[1] != (mediaSpan{18000, 36000}) || runs[2] != (mediaSpan{48000, 60000}) {
		t.Fatalf("runs %v", runs)
	}
}

func TestPlanChapterSpliceFillsHolesOnTheWallClock(t *testing.T) {
	const chapterStart = 1_796_000_000_000
	lacking := []lackingSegment{
		{Name: "s3", StartMs: chapterStart + 12000, EndMs: chapterStart + 18000},
		{Name: "s7", StartMs: chapterStart + 36000, EndMs: chapterStart + 42000},
		{Name: "s8", StartMs: chapterStart + 42000, EndMs: chapterStart + 48000},
	}
	// The chapter's recorded start is off by 7 ms; the holes decide.
	splice, err := planChapterSplice(publishedWithHoles(), lacking, chapterStart+7)
	if err != nil {
		t.Fatal(err)
	}
	if splice.OffsetMs != chapterStart {
		t.Fatalf("offset %d, want %d", splice.OffsetMs, int64(chapterStart))
	}
	if len(splice.Filled) != 3 || len(splice.Covered) != 0 {
		t.Fatalf("filled %v covered %v", splice.Filled, splice.Covered)
	}
	if splice.HolesBefore != 2 || splice.HolesAfter != 0 || splice.MediaBeforeMs != 42000 || splice.MediaAfterMs != 60000 || splice.SpanAfterMs != 60000 {
		t.Fatalf("holes %d->%d media %d->%d span %d", splice.HolesBefore, splice.HolesAfter, splice.MediaBeforeMs, splice.MediaAfterMs, splice.SpanAfterMs)
	}
	var order []string
	for _, piece := range splice.Pieces {
		name := piece.Segment
		if name == "" {
			name = "run"
		}
		order = append(order, name)
	}
	if got := strings.Join(order, ","); got != "run,s3,run,s7,s8,run" {
		t.Fatalf("pieces %s", got)
	}
	if d := splice.Pieces[0].EntryMs; d != 12000 {
		t.Fatalf("first entry lasts %d ms", d)
	}
}

func TestPlanChapterSpliceKeepsHolesItCannotFill(t *testing.T) {
	const chapterStart = 1_796_000_000_000
	lacking := []lackingSegment{{Name: "s3", StartMs: chapterStart + 12000, EndMs: chapterStart + 18000}}
	splice, err := planChapterSplice(publishedWithHoles(), lacking, chapterStart)
	if err != nil {
		t.Fatal(err)
	}
	if splice.HolesAfter != 1 || splice.MediaAfterMs != 48000 {
		t.Fatalf("holes after %d media after %d", splice.HolesAfter, splice.MediaAfterMs)
	}
	// The entry before the unfilled hole spans it, so the hole stays a jump.
	for _, piece := range splice.Pieces {
		if piece.Run == 1 && piece.Segment == "" && piece.EntryMs != 30000 {
			t.Fatalf("run before the 36-48 s hole lasts %d ms in the concat list, want 30000", piece.EntryMs)
		}
	}
}

func TestPlanChapterSpliceSkipsMediaThePublishedFileHolds(t *testing.T) {
	const chapterStart = 1_796_000_000_000
	lacking := []lackingSegment{
		{Name: "s3", StartMs: chapterStart + 12000, EndMs: chapterStart + 18000},
		{Name: "s1", StartMs: chapterStart + 0, EndMs: chapterStart + 6000},
	}
	splice, err := planChapterSplice(publishedWithHoles(), lacking, chapterStart)
	if err != nil {
		t.Fatal(err)
	}
	if len(splice.Covered) != 1 || splice.Covered[0] != "s1" || len(splice.Filled) != 1 {
		t.Fatalf("covered %v filled %v", splice.Covered, splice.Filled)
	}
}

func TestPlanChapterSpliceRefusesSegmentsThatOverlapThePublishedMedia(t *testing.T) {
	const chapterStart = 1_796_000_000_000
	lacking := []lackingSegment{{Name: "s3", StartMs: chapterStart + 9000, EndMs: chapterStart + 15000}}
	if _, err := planChapterSplice(publishedWithHoles(), lacking, chapterStart); err == nil || !strings.Contains(err.Error(), "s3") {
		t.Fatalf("err %v, want a refusal naming s3", err)
	}
}
