package cmd

import (
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
	seg := sliceTestStream(t, dir, "seg", 5, 6)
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
	late4 := media("late4", 0.08, 5.9)
	head3 := media("head3", 0, 5.75)
	publish := func(t *testing.T, entries []string, durations []float64) string {
		published := filepath.Join(t.TempDir(), "published.mkv")
		concatSpliceTestMedia(t, published, entries, durations)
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
	t.Run("restored segment whose picture runs past its slot is refused", func(t *testing.T) {
		published := publish(t, []string{seg[0], seg[1], seg[3], seg[4]}, []float64{6, 12, 6, 6})
		over := filepath.Join(dir, "over3.ts")
		encodeSpliceTestMedia(t, over, 25, 6.5, 0.05, 5.75)
		_, runs, err := probePublishedMedia(t.Context(), published)
		if err != nil {
			t.Fatal(err)
		}
		splice, err := planChapterSplice(runs, []lackingSegment{lacking("over3.ts", 12000, over)}, start)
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
	seg := sliceTestStream(t, dir, "seg", 5, 6)
	restored := filepath.Join(dir, "r3.ts")
	encodeSpliceTestMedia(t, restored, 30, 6, 0.05, 5.75)
	published := filepath.Join(dir, "published.mkv")
	concatSpliceTestMedia(t, published, []string{seg[0], seg[1], seg[3], seg[4]}, []float64{6, 12, 6, 6})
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
		if piece := report.Pieces[i]; math.Abs(float64(piece.FileStartMs)-first) > 2 || piece.WallStartMs-piece.FileStartMs != report.OffsetMs {
			t.Errorf("piece %d (%s): reported at %d ms of the file (wall %d, offset %d), its picture starts at %.1f ms",
				i, s.name, piece.FileStartMs, piece.WallStartMs, report.OffsetMs, first)
		}
		at += len(s.packets["video"])
	}
}
