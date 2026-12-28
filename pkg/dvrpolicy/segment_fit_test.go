package dvrpolicy

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// fitRecording is a recording of 6 s segments numbered from 0, whose ledger
// starts at wall-clock ledgerStart and whose media PTS starts at mediaStart.
// Segments in missing have no ledger row; their media is returned.
type fitRecording struct {
	rows  []LedgerSpan
	media map[int]MediaSegment
}

func newFitRecording(count int, ledgerStart, mediaStart int64, missing ...int) fitRecording {
	gone := map[int]bool{}
	for _, n := range missing {
		gone[n] = true
	}
	r := fitRecording{media: map[int]MediaSegment{}}
	for n := range count {
		name := fmt.Sprintf("seg_%d.ts", n)
		start := ledgerStart + int64(n)*6000
		r.media[n] = MediaSegment{Name: name, FirstMs: mediaStart + int64(n)*6000, EndMs: mediaStart + int64(n+1)*6000}
		if !gone[n] {
			r.rows = append(r.rows, LedgerSpan{Name: name, StartMs: start, EndMs: start + 6000})
		}
	}
	return r
}

func (r fitRecording) files(numbers ...int) []MediaSegment {
	out := make([]MediaSegment, 0, len(numbers))
	for _, n := range numbers {
		out = append(out, r.media[n])
	}
	return out
}

func placedNames(result FitResult) string {
	names := make([]string, len(result.Placed))
	for i, p := range result.Placed {
		names[i] = p.Name
	}
	return strings.Join(names, ",")
}

func refusedNames(result FitResult) string {
	names := make([]string, len(result.Refused))
	for i, p := range result.Refused {
		names[i] = p.Name
	}
	return strings.Join(names, ",")
}

// Media PTS restart at the stream's start while the
// ledger holds wall-clock times, and several runs of untracked segments fill
// ledger gaps exactly.
func TestFitSegmentsPlacesRunsThatFillLedgerGaps(t *testing.T) {
	const ledgerStart, mediaStart = 1_700_000_000_000, 600_000
	r := newFitRecording(20, ledgerStart, mediaStart, 2, 3, 7, 12, 13, 14)
	result := FitSegments(r.rows, r.files(2, 3, 7, 12, 13, 14), nil)
	if len(result.Refused) != 0 {
		t.Fatalf("refused %+v, want none", result.Refused)
	}
	if got := placedNames(result); got != "seg_2.ts,seg_3.ts,seg_7.ts,seg_12.ts,seg_13.ts,seg_14.ts" {
		t.Fatalf("placed %s", got)
	}
	for _, p := range result.Placed {
		var n int
		_, _ = fmt.Sscanf(p.Name, "seg_%d.ts", &n)
		want := ledgerStart + int64(n)*6000
		if p.StartMs != want || p.EndMs != want+6000 || p.DurationMs != 6000 {
			t.Errorf("%s placed at %d-%d (%d ms), want %d-%d", p.Name, p.StartMs, p.EndMs, p.DurationMs, want, want+6000)
		}
	}
	if len(result.OffsetsMs) != 1 || result.OffsetsMs[0] != ledgerStart-mediaStart {
		t.Errorf("offsets %v, want [%d]", result.OffsetsMs, ledgerStart-mediaStart)
	}
	if len(result.FilledGaps) != 3 {
		t.Errorf("filled gaps %+v, want 3", result.FilledGaps)
	}
}

// Playlist timing is millisecond-rounded, so ledger and media disagree by a
// millisecond or two; that is still a fit.
func TestFitSegmentsToleratesMillisecondRounding(t *testing.T) {
	r := newFitRecording(12, 1_000_000_000_000, 10_000, 3, 8)
	files := r.files(3, 8)
	files[0].FirstMs += 1
	files[1].EndMs -= 2
	result := FitSegments(r.rows, files, nil)
	if len(result.Refused) != 0 || len(result.Placed) != 2 {
		t.Fatalf("placed %s, refused %+v", placedNames(result), result.Refused)
	}
}

// One run of segments in one gap gives no proof of the media's wall-clock
// time: any gap of the same length would take it.
func TestFitSegmentsRefusesASingleRunWithoutAnAnchor(t *testing.T) {
	r := newFitRecording(12, 1_000_000_000_000, 10_000, 3, 8)
	result := FitSegments(r.rows, r.files(3), nil)
	if len(result.Placed) != 0 || refusedNames(result) != "seg_3.ts" {
		t.Fatalf("placed %s, refused %+v", placedNames(result), result.Refused)
	}
	if !strings.Contains(result.Refused[0].Reason, "wall-clock") {
		t.Errorf("reason %q does not say the wall-clock time is unproven", result.Refused[0].Reason)
	}
}

// A stored neighbour's media anchors the timeline, so one run fits.
func TestFitSegmentsPlacesASingleRunWithAnAnchor(t *testing.T) {
	r := newFitRecording(12, 1_000_000_000_000, 10_000, 3, 8)
	anchor := Anchor{Name: "seg_2.ts", LedgerStartMs: 1_000_000_000_000 + 2*6000, MediaFirstMs: 10_000 + 2*6000}
	result := FitSegments(r.rows, r.files(3), []Anchor{anchor})
	if placedNames(result) != "seg_3.ts" || len(result.Refused) != 0 {
		t.Fatalf("placed %s, refused %+v", placedNames(result), result.Refused)
	}
}

// A segment whose timing lands on ledger rows, or leaves part of a gap empty,
// is refused with the reason, and the segments that fit are still placed.
func TestFitSegmentsRefusesSegmentsThatDoNotFit(t *testing.T) {
	const ledgerStart, mediaStart = 1_000_000_000_000, 10_000
	r := newFitRecording(30, ledgerStart, mediaStart, 3, 8, 15, 16, 22)
	files := r.files(3, 8, 15)
	// The media of a tracked segment: its timing is that of a ledger row.
	files = append(files, MediaSegment{Name: "stray.ts", FirstMs: mediaStart + 5*6000, EndMs: mediaStart + 6*6000})
	// A segment shifted by half its length overlaps the row after its gap.
	files = append(files, MediaSegment{Name: "shifted.ts", FirstMs: mediaStart + 22*6000 + 3000, EndMs: mediaStart + 23*6000 + 3000})
	result := FitSegments(r.rows, files, nil)
	if placedNames(result) != "seg_3.ts,seg_8.ts" {
		t.Fatalf("placed %s, want seg_3.ts,seg_8.ts", placedNames(result))
	}
	reasons := map[string]string{}
	for _, refusal := range result.Refused {
		reasons[refusal.Name] = refusal.Reason
	}
	if !strings.Contains(reasons["seg_15.ts"], "gap") {
		t.Errorf("seg_15.ts (half of a 12 s gap): reason %q", reasons["seg_15.ts"])
	}
	if !strings.Contains(reasons["stray.ts"], "overlaps") {
		t.Errorf("stray.ts: reason %q", reasons["stray.ts"])
	}
	if !strings.Contains(reasons["shifted.ts"], "overlaps") {
		t.Errorf("shifted.ts: reason %q", reasons["shifted.ts"])
	}
}

func TestFitSegmentsSkipsSegmentsTheLedgerHolds(t *testing.T) {
	r := newFitRecording(12, 1_000_000_000_000, 10_000, 3, 8)
	result := FitSegments(r.rows, r.files(3, 5, 8), nil)
	if placedNames(result) != "seg_3.ts,seg_8.ts" || strings.Join(result.InLedger, ",") != "seg_5.ts" {
		t.Fatalf("placed %s, in ledger %v, refused %+v", placedNames(result), result.InLedger, result.Refused)
	}
}

// After a repair the gaps are filled, so the same files find nothing to add.
func TestFitSegmentsIsANoOpAfterTheRepair(t *testing.T) {
	r := newFitRecording(12, 1_000_000_000_000, 10_000, 3, 8)
	first := FitSegments(r.rows, r.files(3, 8), nil)
	rows := append([]LedgerSpan(nil), r.rows...)
	for _, p := range first.Placed {
		rows = append(rows, LedgerSpan{Name: p.Name, StartMs: p.StartMs, EndMs: p.EndMs})
	}
	second := FitSegments(rows, r.files(3, 8), nil)
	if len(second.Placed) != 0 || len(second.Refused) != 0 || len(second.InLedger) != 2 {
		t.Fatalf("second run placed %s, refused %+v, in ledger %v", placedNames(second), second.Refused, second.InLedger)
	}
}

// Two media timelines (the encoder reconnected and PTS restarted) are each
// placed by their own offset when each has two runs that fit.
func TestFitSegmentsPlacesTwoMediaTimelines(t *testing.T) {
	const ledgerStart = 1_000_000_000_000
	r := newFitRecording(40, ledgerStart, 10_000, 3, 8, 25, 31)
	files := r.files(3, 8)
	for _, n := range []int{25, 31} {
		files = append(files, MediaSegment{Name: fmt.Sprintf("seg_%d.ts", n), FirstMs: int64(n-20) * 6000, EndMs: int64(n-19) * 6000})
	}
	result := FitSegments(r.rows, files, nil)
	if placedNames(result) != "seg_3.ts,seg_8.ts,seg_25.ts,seg_31.ts" || len(result.OffsetsMs) != 2 {
		t.Fatalf("placed %s, offsets %v, refused %+v", placedNames(result), result.OffsetsMs, result.Refused)
	}
}

func TestCheckPlacementsRefusesOverlapsAndPartialFills(t *testing.T) {
	rows := []LedgerSpan{{Name: "a", StartMs: 0, EndMs: 6000}, {Name: "d", StartMs: 18000, EndMs: 24000}}
	ok := []LedgerSpan{{Name: "b", StartMs: 6000, EndMs: 12000}, {Name: "c", StartMs: 12001, EndMs: 18000}}
	if refused := CheckPlacements(rows, ok); len(refused) != 0 {
		t.Fatalf("a filled gap was refused: %+v", refused)
	}
	partial := []LedgerSpan{{Name: "b", StartMs: 6000, EndMs: 12000}}
	if refused := CheckPlacements(rows, partial); len(refused) != 1 || !strings.Contains(refused[0].Reason, "gap") {
		t.Fatalf("a partial fill: %+v", refused)
	}
	overlap := []LedgerSpan{{Name: "x", StartMs: 3000, EndMs: 9000}}
	if refused := CheckPlacements(rows, overlap); len(refused) != 1 || !strings.Contains(refused[0].Reason, "overlaps") {
		t.Fatalf("an overlap: %+v", refused)
	}
	tail := []LedgerSpan{{Name: "t", StartMs: 24000, EndMs: 30000}}
	if refused := CheckPlacements(rows, tail); len(refused) != 1 {
		t.Fatalf("a segment after the last row is not inside a gap: %+v", refused)
	}
}

// Two runs that each fit their gap within the tolerance at both ends can fit
// none under the median of their offsets: the start is then exact and the
// whole difference lands on the end. The fit keeps the offset both runs fit
// under and returns.
func TestFitReturnsWhenTheRefinedOffsetFitsFewerRuns(t *testing.T) {
	rows := []LedgerSpan{{Name: "a.ts", StartMs: 0, EndMs: 1000}, {Name: "b.ts", StartMs: 2000, EndMs: 5000}, {Name: "c.ts", StartMs: 6000, EndMs: 7000}}
	media := []MediaSegment{{Name: "x.ts", FirstMs: 0, EndMs: 1010}, {Name: "y.ts", FirstMs: 3980, EndMs: 5005}}
	done := make(chan FitResult, 1)
	go func() { done <- FitSegments(rows, media, nil) }()
	select {
	case result := <-done:
		if len(result.Placed) != 2 || len(result.OffsetsMs) != 1 {
			t.Fatalf("placed %+v offsets %v refused %+v, want both runs placed under one offset", result.Placed, result.OffsetsMs, result.Refused)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the fit did not return")
	}
}
