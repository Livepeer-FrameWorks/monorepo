package cmd

import (
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// slotTrim is what the rebuild dropped of one restored segment's audio, where
// its last kept audio frame ends, where its picture ends and where the next
// piece's picture starts (0 without one), in ms of the rebuilt file.
type slotTrim struct {
	head, tail         int
	audioEnd, videoEnd float64
	nextVideo          float64
}

// assertRestoredAudioInSlots checks the rebuilt file against its pieces: the
// video and the published runs' audio packet for packet and unmoved; of a
// restored segment's audio exactly the frames that do not overlap the
// previous piece's last or the next piece's first audio frame, each
// unchanged (time, size, key flag), the frames just before each slot end
// included; and on no track two packets at one time. It returns what was
// dropped per restored segment.
func assertRestoredAudioInSlots(t *testing.T, c spliceCase) map[string]slotTrim {
	t.Helper()
	sources := spliceCaseSources(t, c)
	got := spliceTestPackets(t, c.out)

	videoAt, shifts := 0, make([]float64, len(sources))
	for i, s := range sources {
		if videoAt+len(s.packets["video"]) > len(got["video"]) {
			t.Fatalf("video: the rebuilt file holds %d packets, fewer than its pieces", len(got["video"]))
		}
		shifts[i] = got["video"][videoAt].ptsMs - s.packets["video"][0].ptsMs
		videoAt += len(s.packets["video"])
	}
	if videoAt != len(got["video"]) {
		t.Fatalf("video: the rebuilt file holds %d packets, its pieces %d", len(got["video"]), videoAt)
	}
	assertSpliceCopiesPackets(t, c, videoOnly(sources))

	trims := map[string]slotTrim{}
	var want []spliceTestPacket
	for i, s := range sources {
		audio := make([]spliceTestPacket, len(s.packets["audio"]))
		for j, p := range s.packets["audio"] {
			audio[j] = spliceTestPacket{ptsMs: p.ptsMs + shifts[i], endMs: p.endMs + shifts[i], size: p.size, key: p.key}
		}
		if s.run {
			want = append(want, audio...)
			continue
		}
		first, end := 0, len(audio)
		if len(want) > 0 {
			for first < end && audio[first].ptsMs < want[len(want)-1].endMs-1 {
				first++
			}
		}
		if i+1 < len(sources) && len(sources[i+1].packets["audio"]) > 0 {
			next := sources[i+1].packets["audio"][0].ptsMs + shifts[i+1]
			for end > first && audio[end-1].endMs > next+1 {
				end--
			}
		}
		videoEnd := 0.0
		for _, v := range s.packets["video"] {
			videoEnd = max(videoEnd, v.endMs+shifts[i])
		}
		trim := slotTrim{head: first, tail: len(audio) - end, audioEnd: audio[end-1].endMs, videoEnd: videoEnd}
		if i+1 < len(sources) {
			trim.nextVideo = sources[i+1].packets["video"][0].ptsMs + shifts[i+1]
		}
		trims[s.name] = trim
		want = append(want, audio[first:end]...)
	}
	audio := got["audio"]
	if len(audio) != len(want) {
		t.Errorf("audio: the rebuilt file holds %d packets, want %d", len(audio), len(want))
	}
	for j := 0; j < min(len(audio), len(want)); j++ {
		g, w := audio[j], want[j]
		if g.size != w.size || g.key != w.key || math.Abs(g.ptsMs-w.ptsMs) > 2 {
			t.Errorf("audio packet %d: rebuilt pts %.1f size %d key %v, want pts %.1f size %d key %v", j, g.ptsMs, g.size, g.key, w.ptsMs, w.size, w.key)
			break
		}
	}
	for j := 1; j < len(audio); j++ {
		if audio[j].ptsMs <= audio[j-1].ptsMs {
			t.Errorf("audio packets %d and %d of the rebuilt file play at %.1f and %.1f ms", j-1, j, audio[j-1].ptsMs, audio[j].ptsMs)
			break
		}
	}
	seen := map[float64]bool{}
	for _, p := range got["video"] {
		if seen[p.ptsMs] {
			t.Errorf("two video packets of the rebuilt file play at %.1f ms", p.ptsMs)
			break
		}
		seen[p.ptsMs] = true
	}
	return trims
}

func videoOnly(sources []splicePieceSource) []splicePieceSource {
	out := make([]splicePieceSource, len(sources))
	for i, s := range sources {
		out[i] = splicePieceSource{name: s.name, run: s.run, packets: map[string][]spliceTestPacket{"video": s.packets["video"]}}
	}
	return out
}

// A restored segment's audio that runs past its video, or a published run's
// audio that runs past the cut into a restored segment's slot, would play
// over the neighbouring piece's audio, and ffmpeg would move that piece's
// frames to keep the timestamps rising. The rebuild drops only the restored
// frames that overlap the neighbouring piece's audio, compared per track: a
// published run whose audio starts after its picture keeps the restored
// frames before its first audio frame. A slot next to a hole keeps its whole
// tail, and the published runs are never changed.
func TestBuildChapterSpliceKeepsARestoredSegmentsAudioInItsSlot(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	const start = 1_796_000_000_000
	dir := t.TempDir()
	seg := sliceTestStream(t, dir, "seg", 25, 5, 6)
	media := func(name string, audioOffset, audioSeconds float64) string {
		path := filepath.Join(dir, name+".ts")
		encodeSpliceTestMedia(t, path, 25, 6, audioOffset, audioSeconds)
		return path
	}
	// Audio 150 ms longer than the video; audio that starts 50 ms after the
	// video and ends 200 ms before it; audio that starts 80 ms after the video;
	// audio that starts with the video and ends 250 ms before it.
	long3, long4 := media("long3", 0, 6.15), media("long4", 0, 6.15)
	inside4 := media("inside4", 0.05, 5.75)
	late4 := media("late4", 0.08, 5.8)
	head3 := media("head3", 0, 5.75)
	publish := func(t *testing.T, entries []string, durations []float64) string {
		published := filepath.Join(t.TempDir(), "published.mkv")
		publishSpliceTestMedia(t, published, entries, durations)
		audio := spliceTestPackets(t, published)["audio"]
		for j := 1; j < len(audio); j++ {
			if audio[j].ptsMs <= audio[j-1].ptsMs {
				t.Fatalf("the published audio repeats %.1f ms at packet %d", audio[j].ptsMs, j)
			}
		}
		return published
	}
	lacking := func(name string, at int64, source string) lackingSegment {
		return lackingSegment{Name: name, StartMs: start + at, EndMs: start + at + 6000, Source: source}
	}

	t.Run("restored tail into a published run whose audio starts after its picture", func(t *testing.T) {
		published := publish(t, []string{seg[0], seg[1], late4, seg[4]}, []float64{6, 12, 6, 6})
		c := rebuildSpliceCase(t, published, 2, []lackingSegment{lacking("long3.ts", 12000, long3)}, start)
		trims := assertRestoredAudioInSlots(t, c)
		if trim := trims["long3.ts"]; trim.tail == 0 || trim.head != 0 || trim.audioEnd < trim.nextVideo+20 {
			t.Errorf("long3.ts lost %d frames at its head and %d at its tail, its audio ending %.1f ms after the next run's picture starts; want its tail cut at the next run's first audio frame, 57 ms after that picture",
				trim.head, trim.tail, trim.audioEnd-trim.nextVideo)
		}
	})
	t.Run("published audio tail into a restored segment", func(t *testing.T) {
		published := publish(t, []string{seg[0], long3, seg[3], seg[4]}, []float64{6, 12, 6, 6})
		c := rebuildSpliceCase(t, published, 2, []lackingSegment{lacking("head3.ts", 12000, head3)}, start)
		trims := assertRestoredAudioInSlots(t, c)
		if trims["head3.ts"].head == 0 || trims["head3.ts"].tail != 0 {
			t.Errorf("the restored segment lost %d frames at its head and %d at its tail; want its head under the published tail only", trims["head3.ts"].head, trims["head3.ts"].tail)
		}
	})
	t.Run("two restored segments back to back", func(t *testing.T) {
		published := publish(t, []string{seg[0], seg[1], seg[4]}, []float64{6, 18, 6})
		c := rebuildSpliceCase(t, published, 2, []lackingSegment{lacking("long3.ts", 12000, long3), lacking("inside4.ts", 18000, inside4)}, start)
		trims := assertRestoredAudioInSlots(t, c)
		if long3, inside4 := trims["long3.ts"], trims["inside4.ts"]; long3.tail == 0 || inside4.head != 0 || inside4.tail != 0 {
			t.Errorf("long3.ts lost %d+%d frames, inside4.ts %d+%d (head+tail); want only long3.ts's tail", long3.head, long3.tail, inside4.head, inside4.tail)
		}
	})
	t.Run("restored segment before a hole keeps its tail", func(t *testing.T) {
		published := publish(t, []string{seg[0], seg[1], seg[4]}, []float64{6, 18, 6})
		c := rebuildSpliceCase(t, published, 2, []lackingSegment{lacking("long4.ts", 12000, long4)}, start)
		if trim := assertRestoredAudioInSlots(t, c)["long4.ts"]; trim.tail != 0 || trim.audioEnd < trim.videoEnd+100 {
			t.Errorf("long4.ts lost %d frames at its tail before a hole, its audio ending %.1f ms after its picture", trim.tail, trim.audioEnd-trim.videoEnd)
		}
	})
	t.Run("restored segment at 15 fps in a hole it fills in part", func(t *testing.T) {
		// At 15 fps the B-frames put each segment's first picture 133 ms
		// after its earliest packet, more than the splice's tolerance: the
		// run before the hole ends 133 ms into the restored segment's row,
		// at its first picture.
		slow := make([]string, 4)
		for i := range slow {
			slow[i] = filepath.Join(dir, fmt.Sprintf("slow_%d.ts", i))
			encodeSpliceTestMedia(t, slow[i], 15, 6, 0, 5.8)
		}
		published := publish(t, []string{slow[0], slow[1], slow[2]}, []float64{6, 18, 6})
		c := rebuildSpliceCase(t, published, 2, []lackingSegment{lacking("slow3.ts", 12000, slow[3])}, start)
		assertSpliceCopiesPackets(t, c, spliceCaseSources(t, c))
		assertRestoredAudioInSlots(t, c)
	})
	// pieceSpans is each piece's first and last picture in the rebuilt file,
	// in file order.
	pieceSpans := func(t *testing.T, c spliceCase) [][2]float64 {
		video := spliceTestPackets(t, c.out)["video"]
		var spans [][2]float64
		at := 0
		for _, src := range spliceCaseSources(t, c) {
			n := len(src.packets["video"])
			lo, hi := math.Inf(1), math.Inf(-1)
			for _, p := range video[at : at+n] {
				lo, hi = math.Min(lo, p.ptsMs), math.Max(hi, p.ptsMs)
			}
			spans = append(spans, [2]float64{lo, hi})
			at += n
		}
		return spans
	}
	t.Run("an original and a copy from another encoder side by side in one hole", func(t *testing.T) {
		// A 15 fps recording, its second and third segments lost: one
		// restored from its own file, whose pictures follow its row's start
		// by 133 ms, the other from a copy encoded again at 25 fps, by
		// 98 ms, in either order. Each member's pictures follow the one
		// before's, so every joint is one frame of the piece before it.
		rec := sliceTestStream(t, dir, "pair", 15, 5, 6)
		again := func(i int) string {
			path := filepath.Join(dir, fmt.Sprintf("again%d.ts", i+1))
			if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-copyts", "-i", rec[i], "-map", "0:v:0", "-map", "0:a:0",
				"-vf", "fps=25", "-c:v", "libx264", "-bf", "3", "-g", "50", "-c:a", "copy", "-muxdelay", "0", "-f", "mpegts", path).CombinedOutput(); err != nil {
				t.Fatalf("encode %s again: %v: %s", path, err, out)
			}
			return path
		}
		published := publish(t, []string{rec[0], rec[3], rec[4]}, []float64{18, 6, 6})
		const original, copied = 1000.0 / 15, 40.0
		for _, order := range []struct {
			name   string
			pieces []lackingSegment
			frames [3]float64
		}{
			{"original first", []lackingSegment{lacking("pair2.ts", 6000, rec[1]), lacking("again3.ts", 12000, again(2))}, [3]float64{original, original, copied}},
			{"copy first", []lackingSegment{lacking("again2.ts", 6000, again(1)), lacking("pair3.ts", 12000, rec[2])}, [3]float64{original, copied, original}},
		} {
			t.Run(order.name, func(t *testing.T) {
				c := rebuildSpliceCase(t, published, 2, order.pieces, start)
				spans := pieceSpans(t, c)
				if len(spans) != 4 {
					t.Fatalf("the rebuilt file has %d pieces, want 4", len(spans))
				}
				for j := 1; j < 4; j++ {
					if d := spans[j][0] - spans[j-1][1]; math.Abs(d-order.frames[j-1]) > 2 {
						t.Errorf("piece %d's first picture plays %.1f ms after piece %d's last at %.1f ms; want one frame of the piece before, %.1f ms", j, d, j-1, spans[j-1][1], order.frames[j-1])
					}
				}
			})
		}
	})
	t.Run("restored segment of a single picture", func(t *testing.T) {
		// One picture every two seconds, each 2 s segment a single picture:
		// a lost one has no frame duration to read, so it keeps Mist's rule
		// and the chapter is rebuilt.
		pattern := filepath.Join(dir, "slide_%d.ts")
		if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=1/2:duration=10",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=10", "-c:v", "libx264", "-g", "1", "-c:a", "aac", "-f", "segment",
			"-segment_time", "2", "-segment_format", "mpegts", "-segment_start_number", "1", pattern).CombinedOutput(); err != nil {
			t.Fatalf("encode slide segments: %v: %s", err, out)
		}
		slide := func(i int) string { return filepath.Join(dir, fmt.Sprintf("slide_%d.ts", i)) }
		// Audio frames straddle each cut, so the published audio is not
		// checked for repeats here.
		published := filepath.Join(t.TempDir(), "published.mkv")
		publishSpliceTestMedia(t, published, []string{slide(1), slide(2), slide(4), slide(5)}, []float64{2, 4, 2, 2})
		c := rebuildSpliceCase(t, published, 2, []lackingSegment{{Name: "slide3.ts", StartMs: start + 4000, EndMs: start + 6000, Source: slide(3)}}, start)
		if n := len(spliceTestPackets(t, c.out)["video"]); n != 5 {
			t.Errorf("the rebuilt file holds %d pictures, want 5", n)
		}
	})
	t.Run("restored copy from another encoder in a hole it fills exactly", func(t *testing.T) {
		// A 15 fps recording whose pictures follow each segment's earliest
		// packet by 133 ms, with two lost segments: one restored from its
		// own file, one from a copy encoded again at 25 fps, whose pictures
		// follow by 98 ms. Each hole is bounded by the published pictures,
		// so the copy's pictures fill it from the last published picture to
		// the next, whatever its own lead.
		rec := sliceTestStream(t, dir, "rec", 15, 5, 6)
		other := filepath.Join(dir, "other4.ts")
		if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-copyts", "-i", rec[3], "-map", "0:v:0", "-map", "0:a:0",
			"-vf", "fps=25", "-c:v", "libx264", "-bf", "3", "-g", "50", "-c:a", "copy", "-muxdelay", "0", "-f", "mpegts", other).CombinedOutput(); err != nil {
			t.Fatalf("encode %s again: %v: %s", other, err, out)
		}
		published := publish(t, []string{rec[0], rec[2], rec[4]}, []float64{12, 12, 6})
		c := rebuildSpliceCase(t, published, 3, []lackingSegment{lacking("rec2.ts", 6000, rec[1]), lacking("other4.ts", 18000, other)}, start)
		// Each piece's pictures, in file order: the run before the copy's
		// last one, the copy's first and last, the next run's first.
		video := spliceTestPackets(t, c.out)["video"]
		var spans [][2]float64
		at := 0
		for _, src := range spliceCaseSources(t, c) {
			n := len(src.packets["video"])
			lo, hi := math.Inf(1), math.Inf(-1)
			for _, p := range video[at : at+n] {
				lo, hi = math.Min(lo, p.ptsMs), math.Max(hi, p.ptsMs)
			}
			spans = append(spans, [2]float64{lo, hi})
			at += n
		}
		if len(spans) != 5 {
			t.Fatalf("the rebuilt file has %d pieces, want 5", len(spans))
		}
		if d := spans[3][0] - spans[2][1]; math.Abs(d-1000.0/15) > 2 {
			t.Errorf("the copy's first picture plays %.1f ms after the last published one at %.1f ms; want one published frame, 66.7 ms", d, spans[2][1])
		}
		if d := spans[4][0] - spans[3][1]; math.Abs(d-40) > 2 {
			t.Errorf("the next published picture plays %.1f ms after the copy's last one at %.1f ms; want one copy frame, 40 ms", d, spans[3][1])
		}

		// Settle compares each stored copy where the rebuild put it, so the
		// copy from another encoder is held with the original.
		row := func(name string, from, to int64, url string) *foghornpb.DVRSegmentRepairRow {
			return &foghornpb.DVRSegmentRepairRow{SegmentName: name, MediaStartMs: start + from, MediaEndMs: start + to, DownloadUrl: url, Reclaimed: url == "", Repaired: url != ""}
		}
		rows := []*foghornpb.DVRSegmentRepairRow{row("rec1.ts", 0, 6000, ""), row("rec2.ts", 6000, 12000, rec[1]), row("rec3.ts", 12000, 18000, ""),
			row("other4.ts", 18000, 24000, other), row("rec5.ts", 24000, 30000, "")}
		tracks, err := probeCoverageTracks(t.Context(), c.out)
		if err != nil {
			t.Fatal(err)
		}
		placement, err := placeRestoredFile(t.Context(), c.out, tracks, rows, c.splice.placedLeads())
		if err != nil {
			t.Fatal(err)
		}
		if placement.reason != "" || !slices.Contains(placement.covered, "rec2.ts") || !slices.Contains(placement.covered, "other4.ts") {
			t.Errorf("settle names %v held (%s); want both stored copies, the one from another encoder at the place the rebuild gave it", placement.covered, placement.reason)
		}
	})
	t.Run("restored segment whose picture runs past its slot is refused", func(t *testing.T) {
		published := publish(t, []string{seg[0], seg[1], seg[3], seg[4]}, []float64{6, 12, 6, 6})
		over := filepath.Join(dir, "over3.ts")
		encodeSpliceTestMedia(t, over, 25, 6.5, 0.05, 5.75)
		_, runs, err := probePublishedMedia(t.Context(), published)
		if err != nil {
			t.Fatal(err)
		}
		overrun := []lackingSegment{lacking("over3.ts", 12000, over)}
		if err = probePictureLeads(t.Context(), overrun); err != nil {
			t.Fatal(err)
		}
		splice, err := planChapterSplice(runs, overrun, start)
		if err != nil {
			t.Fatal(err)
		}
		_, err = buildChapterSplice(t.Context(), t.TempDir(), published, runs, splice)
		if err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Fatalf("a restored picture 500 ms past its slot: err = %v, want the overlap refused", err)
		}
		t.Log(err)
	})
}

// The --output json report names where each piece's picture starts in the
// rebuilt file, which is where a reader of the published chapter finds it.
func TestChapterRebuildReportPlacesEachPieceWhereTheFileHoldsIt(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	const start = 1_796_000_000_000
	dir := t.TempDir()
	seg := sliceTestStream(t, dir, "seg", 25, 5, 6)
	restored := filepath.Join(dir, "r3.ts")
	encodeSpliceTestMedia(t, restored, 30, 6, 0.05, 5.75)
	published := filepath.Join(dir, "published.mkv")
	publishSpliceTestMedia(t, published, []string{seg[0], seg[1], seg[3], seg[4]}, []float64{6, 12, 6, 6})
	c := rebuildSpliceCase(t, published, 2, []lackingSegment{{Name: "r3.ts", StartMs: start + 12000, EndMs: start + 18000, Source: restored}}, start)
	report, err := chapterRebuildReport(t.Context(), "chapter", c.out, c.splice)
	if err != nil {
		t.Fatal(err)
	}
	if sum, _ := fileSHA256(c.out); report.SHA256 != sum || len(report.Pieces) != 3 || report.Pieces[1].Segment != "r3.ts" {
		t.Fatalf("report %+v", report)
	}
	sources := spliceCaseSources(t, c)
	got := spliceTestPackets(t, c.out)["video"]
	at := 0
	for i, s := range sources {
		first := got[at].ptsMs
		for _, p := range got[at : at+len(s.packets["video"])] {
			first = math.Min(first, p.ptsMs)
		}
		if piece := report.Pieces[i]; math.Abs(float64(piece.PictureStartMs)-first) > 2 || piece.WallStartMs-piece.FileStartMs != report.OffsetMs {
			t.Errorf("piece %d (%s): reported at %d ms of the file, its picture at %d (wall %d, offset %d), its picture starts at %.1f ms",
				i, s.name, piece.FileStartMs, piece.PictureStartMs, piece.WallStartMs, report.OffsetMs, first)
		}
		at += len(s.packets["video"])
	}
}

// TestExactFillShifts decides when restored segments fill a hole exactly,
// each member's pictures placed right after the one before, and when they
// keep Mist's rule.
func TestExactFillShifts(t *testing.T) {
	hole := mediaSpan{StartMs: 18067, EndMs: 24133}
	seg := func(start, lead, span, frame int64) *lackingSegment {
		return &lackingSegment{Name: fmt.Sprintf("%d.ts", start), StartMs: start, PictureLeadMs: lead, PictureSpanMs: span, FrameMs: frame}
	}
	cases := []struct {
		name   string
		group  []*lackingSegment
		shifts []int64
		ok     bool
	}{
		{"pictures that fill the hole from another encoder's lead", []*lackingSegment{seg(18000, 102, 6066, 40)}, []int64{-35}, true},
		{"pictures already where the hole is", []*lackingSegment{seg(18000, 67, 6066, 67)}, []int64{0}, true},
		{"pictures a third of a second off the hole keep Mist's rule", []*lackingSegment{seg(18000, 400, 6066, 200)}, nil, false},
		{"start edge past the tolerance", []*lackingSegment{seg(18000, 200, 6066, 67)}, nil, false},
		{"end edge past the tolerance", []*lackingSegment{seg(18000, 67, 6233, 67)}, nil, false},
		{"edges that give picture starts more than half a frame apart", []*lackingSegment{seg(18000, 100, 6000, 40)}, nil, false},
		{"edges within half a frame of each other", []*lackingSegment{seg(18000, 100, 6050, 40)}, []int64{-33}, true},
		{"a single picture leaves the group to Mist's rule", []*lackingSegment{seg(18000, 67, 3000, 67), seg(21000, 67, 0, 0)}, nil, false},
		{"an original then a copy from another encoder", []*lackingSegment{seg(18000, 67, 3000, 67), seg(21000, 98, 3066, 40)}, []int64{0, -31}, true},
		{"a copy from another encoder then an original", []*lackingSegment{seg(18000, 98, 3000, 40), seg(21000, 67, 3066, 67)}, []int64{-31, 0}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			shifts, ok := exactFillShifts(c.group, hole)
			if ok != c.ok || !slices.Equal(shifts, c.shifts) {
				t.Errorf("exactFillShifts = %v, %v; want %v, %v", shifts, ok, c.shifts, c.ok)
			}
		})
	}
}

// TestFillJointsNamesMembersThatDoNotMeet refuses a group under Mist's rule
// whose members' pictures meet more than a frame apart.
func TestFillJointsNamesMembersThatDoNotMeet(t *testing.T) {
	a := &lackingSegment{Name: "a.ts", StartMs: 0, PictureLeadMs: 133, PictureSpanMs: 6000, FrameMs: 67}
	near := &lackingSegment{Name: "b.ts", StartMs: 6000, PictureLeadMs: 84, PictureSpanMs: 6000, FrameMs: 40}
	far := &lackingSegment{Name: "c.ts", StartMs: 6000, PictureLeadMs: 400, PictureSpanMs: 6000, FrameMs: 200}
	single := &lackingSegment{Name: "d.ts", StartMs: 6000, PictureLeadMs: 400}
	if got := fillJoints([]*lackingSegment{a, near}); len(got) != 0 {
		t.Errorf("a 49 ms joint at 15 fps is named: %v", got)
	}
	if got := fillJoints([]*lackingSegment{a, far}); len(got) != 1 || !strings.Contains(got[0], "c.ts plays its first picture 267 ms from where a.ts's last ends") {
		t.Errorf("a 267 ms joint names %v", got)
	}
	if got := fillJoints([]*lackingSegment{a, single}); len(got) != 0 {
		t.Errorf("a single picture's joint is measured: %v", got)
	}
}
