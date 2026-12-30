package cmd

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type spliceTestPacket struct {
	ptsMs, endMs float64
	size         int
	key          bool
}

// spliceTestPackets is every packet of path per track type, in file order.
// Matroska stores no decoding timestamp: the block order is the decoding
// order and a block's time its presentation time, so pts and order are what
// a copy must keep.
func spliceTestPackets(t *testing.T, path string) map[string][]spliceTestPacket {
	t.Helper()
	streams, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=index,codec_type", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe streams of %s: %v", path, err)
	}
	kind := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(streams)), "\n") {
		if index, codec, ok := strings.Cut(line, ","); ok {
			kind[index] = codec
		}
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "packet=stream_index,pts_time,duration_time,size,flags",
		"-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe packets of %s: %v", path, err)
	}
	packets := map[string][]spliceTestPacket{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, ",")
		if len(f) < 5 {
			continue
		}
		pts, err := strconv.ParseFloat(f[1], 64)
		if err != nil {
			continue
		}
		duration, _ := strconv.ParseFloat(f[2], 64) //nolint:errcheck // an unknown duration counts as 0
		size, _ := strconv.Atoi(f[3])               //nolint:errcheck // ffprobe always states a size
		packets[kind[f[0]]] = append(packets[kind[f[0]]], spliceTestPacket{
			ptsMs: pts * 1000, endMs: (pts + duration) * 1000, size: size, key: strings.Contains(f[4], "K")})
	}
	return packets
}

// remuxToMatroska copies path into Matroska as the join does, so packet sizes
// compare in the container the join writes (length-prefixed H.264, raw AAC).
func remuxToMatroska(t *testing.T, path string) string {
	t.Helper()
	out := path + ".mkv"
	if res, err := exec.Command("ffmpeg", "-v", "error", "-y", "-i", path, "-map", "0", "-c", "copy", "-f", "matroska", out).CombinedOutput(); err != nil {
		t.Fatalf("remux %s: %v: %s", path, err, res)
	}
	return out
}

// encodeSpliceTestMedia encodes seconds of 320x180 H.264 with B-frames at
// rate and audioSeconds of AAC starting audioOffset seconds after the video
// into an MPEG-TS file.
func encodeSpliceTestMedia(t *testing.T, path string, rate int, seconds, audioOffset, audioSeconds float64) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x180:rate=%d:duration=%g", rate, seconds),
		"-itsoffset", strconv.FormatFloat(audioOffset, 'f', -1, 64), "-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=660:duration=%g", audioSeconds),
		"-c:v", "libx264", "-bf", "3", "-g", strconv.Itoa(2*rate), "-c:a", "aac", "-f", "mpegts", path).CombinedOutput(); err != nil {
		t.Fatalf("encode %s: %v: %s", path, err, out)
	}
}

// concatSpliceTestMedia joins entries into out, each lasting its duration on
// the timeline as a chapter finalize joins a node's segments. Joining
// separately encoded segments leaves a timestamp gap in the audio at each
// joint. extra are output options.
func concatSpliceTestMedia(t *testing.T, out string, entries []string, durations []float64, extra ...string) {
	t.Helper()
	var list strings.Builder
	list.WriteString("ffconcat version 1.0\n")
	for i, path := range entries {
		fmt.Fprintf(&list, "file '%s'\nduration %g\n", path, durations[i])
	}
	listPath := out + ".ffconcat"
	if err := os.WriteFile(listPath, []byte(list.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"-v", "error", "-y", "-f", "concat", "-safe", "0", "-i", listPath, "-map", "0", "-c", "copy"}, extra...)
	if res, err := exec.Command("ffmpeg", append(args, out)...).CombinedOutput(); err != nil {
		t.Fatalf("join %s: %v: %s", out, err, res)
	}
}

// publishSpliceTestMedia writes the published chapter of entries as a
// chapter finalize does, each entry's slot starting at the sum of the
// durations before it. Mist's HLS input puts the first packet it reads of
// each segment, the earliest decoding time of any track, at the segment's
// program date time and keeps the rest of the segment's timing, so each
// entry is moved to put its earliest decoding time on its slot start.
func publishSpliceTestMedia(t *testing.T, out string, entries []string, durations []float64) {
	t.Helper()
	joined := out + ".ts"
	var all []byte
	slot := 0.0
	for i, path := range entries {
		probe, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "packet=dts_time", "-of", "csv=p=0", path).Output()
		if err != nil {
			t.Fatalf("ffprobe %s: %v", path, err)
		}
		first := math.Inf(1)
		for _, line := range strings.Fields(string(probe)) {
			if v, parseErr := strconv.ParseFloat(strings.TrimSuffix(line, ","), 64); parseErr == nil {
				first = math.Min(first, v)
			}
		}
		placed := fmt.Sprintf("%s.%d.ts", out, i)
		if res, placeErr := exec.Command("ffmpeg", "-v", "error", "-y", "-copyts", "-i", path, "-map", "0", "-c", "copy",
			"-output_ts_offset", strconv.FormatFloat(slot-first, 'f', 6, 64), "-muxdelay", "0", "-muxpreload", "0",
			"-f", "mpegts", placed).CombinedOutput(); placeErr != nil {
			t.Fatalf("place %s: %v: %s", path, placeErr, res)
		}
		data, err := os.ReadFile(placed) //nolint:gosec // the test's own file
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, data...)
		slot += durations[i]
	}
	if err := os.WriteFile(joined, all, 0o600); err != nil {
		t.Fatal(err)
	}
	// -copyts keeps a hole: ffmpeg otherwise closes a timestamp jump of
	// over 10 s in MPEG-TS input as a discontinuity.
	if res, err := exec.Command("ffmpeg", "-v", "error", "-y", "-copyts", "-i", joined, "-map", "0", "-c", "copy", "-f", "matroska", out).CombinedOutput(); err != nil {
		t.Fatalf("publish %s: %v: %s", out, err, res)
	}
}

// audioGaps counts the audio timestamp gaps over 40 ms between consecutive
// frames.
func audioGaps(packets []spliceTestPacket) int {
	gaps := 0
	for i := 1; i < len(packets); i++ {
		if packets[i].ptsMs-packets[i-1].ptsMs > 40 {
			gaps++
		}
	}
	return gaps
}

// spliceCase is a published chapter, the segments its rebuild fills in, and
// the rebuilt file.
type spliceCase struct {
	published string
	runs      []mediaSpan
	splice    chapterSplice
	work, out string
}

func rebuildSpliceCase(t *testing.T, published string, wantRuns int, lacking []lackingSegment, start int64) spliceCase {
	t.Helper()
	ctx := context.Background()
	_, runs, err := probePublishedMedia(ctx, published)
	if err != nil || len(runs) != wantRuns {
		t.Fatalf("published runs %v, %v; want %d", runs, err, wantRuns)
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
	return spliceCase{published: published, runs: runs, splice: splice, work: work, out: out}
}

// splicePieceSource is the packets a piece of the rebuilt file must hold: a
// published run's are the published file's, counted by the run cut from it;
// a restored segment's are its source's.
type splicePieceSource struct {
	name    string
	run     bool
	packets map[string][]spliceTestPacket
}

func spliceCaseSources(t *testing.T, c spliceCase) []splicePieceSource {
	t.Helper()
	published := spliceTestPackets(t, c.published)
	at := map[string]int{}
	runPackets := map[int]map[string][]spliceTestPacket{}
	for run := range c.runs {
		runPackets[run] = map[string][]spliceTestPacket{}
		cut := spliceTestPackets(t, remuxToMatroska(t, filepath.Join(c.work, fmt.Sprintf("run_%04d.ts", run))))
		for _, kind := range []string{"video", "audio"} {
			from := at[kind]
			if from+len(cut[kind]) > len(published[kind]) {
				t.Fatalf("%s: run %d holds %d packets past the published media's %d", kind, run, len(cut[kind]), len(published[kind]))
			}
			runPackets[run][kind] = published[kind][from : from+len(cut[kind])]
			at[kind] = from + len(cut[kind])
		}
	}
	for _, kind := range []string{"video", "audio"} {
		if at[kind] != len(published[kind]) {
			t.Fatalf("%s: the cut runs hold %d packets, the published media %d", kind, at[kind], len(published[kind]))
		}
	}
	sources := make([]splicePieceSource, 0, len(c.splice.Pieces))
	for _, p := range c.splice.Pieces {
		if p.Segment == "" {
			sources = append(sources, splicePieceSource{name: fmt.Sprintf("run %d", p.Run), run: true, packets: runPackets[p.Run]})
			continue
		}
		sources = append(sources, splicePieceSource{name: p.Segment, packets: spliceTestPackets(t, remuxToMatroska(t, p.Source))})
	}
	return sources
}

// assertSpliceCopiesPackets checks that each track of the rebuilt file holds
// the pieces' packets in order, none dropped or added, each piece moved by
// one offset with every packet's size and key flag, and the published runs
// not moved. A mismatch is reported once per piece and track.
func assertSpliceCopiesPackets(t *testing.T, c spliceCase, sources []splicePieceSource) {
	t.Helper()
	got := spliceTestPackets(t, c.out)
	for _, kind := range []string{"video", "audio"} {
		if _, ok := sources[0].packets[kind]; !ok {
			continue
		}
		total := 0
		for _, s := range sources {
			total += len(s.packets[kind])
		}
		if total != len(got[kind]) {
			t.Errorf("%s: the rebuilt file holds %d packets, its pieces %d", kind, len(got[kind]), total)
			continue
		}
		at := 0
		for _, s := range sources {
			src := s.packets[kind]
			shift := got[kind][at].ptsMs - src[0].ptsMs
			if s.run && math.Abs(shift) > 2 {
				t.Errorf("%s: %s moved by %.0f ms", kind, s.name, shift)
			}
			// Matroska stores whole ms, and the published file and the
			// rebuilt one may round the same frame time to neighbouring ms.
			for i, p := range src {
				g := got[kind][at+i]
				if g.size != p.size || g.key != p.key || math.Abs(g.ptsMs-p.ptsMs-shift) > 1.5 {
					t.Errorf("%s packet %d of %s: rebuilt pts %.0f size %d key %v, source pts %.0f size %d key %v, piece moved by %.0f ms",
						kind, i, s.name, g.ptsMs, g.size, g.key, p.ptsMs, p.size, p.key, shift)
					break
				}
			}
			at += len(src)
		}
	}
}

// sliceTestStream encodes one continuous stream with B-frames and slices it
// into count MPEG-TS segments of seconds each, as a node writes a
// recording. AAC frames straddle each cut, so joining the segments by their
// durations leaves an audio timestamp gap at each joint.
func sliceTestStream(t *testing.T, dir, prefix string, rate, count, seconds int) []string {
	t.Helper()
	pattern := filepath.Join(dir, prefix+"_%d.ts")
	total := count * seconds
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x180:rate=%d:duration=%d", rate, total),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=%d", total), "-c:v", "libx264", "-bf", "3", "-g", strconv.Itoa(rate),
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", seconds), "-c:a", "aac", "-f", "segment",
		"-segment_time", strconv.Itoa(seconds), "-segment_format", "mpegts", "-segment_start_number", "1", pattern).CombinedOutput(); err != nil {
		t.Fatalf("encode %s segments: %v: %s", prefix, err, out)
	}
	paths := make([]string, count)
	for i := range paths {
		paths[i] = filepath.Join(dir, fmt.Sprintf("%s_%d.ts", prefix, i+1))
	}
	return paths
}

// A timestamp gap inside an audio track survives the rebuild, in a published
// run cut into several pieces, in a published chapter kept as one run, and
// inside a restored segment's own audio. MPEG-TS stores one timestamp per
// PES packet and gives the other frames of a PES consecutive times, so with
// several frames per PES a 79 ms gap between two frames reads back as the
// usual 23 ms: the frames after it, up to the next PES start, play up to
// 56 ms early, and the gap moves to that next PES start.
func TestBuildChapterSpliceKeepsEveryAudioTimestamp(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	const start = 1_796_000_000_000
	dir := t.TempDir()
	// Published segments whose audio starts 0 or 100 ms after the picture and
	// ends before it, as a publisher's reconnects leave them: the finalize
	// places each by its earliest decoding time, so the audio has a gap at
	// every joint.
	seg := make([]string, 5)
	for i := range seg {
		seg[i] = filepath.Join(dir, fmt.Sprintf("seg_%d.ts", i+1))
		encodeSpliceTestMedia(t, seg[i], 25, 6, float64(i%2)*0.1, 5.8)
	}
	// A restored segment's audio starts 50 ms after its video and stops
	// 200 ms before it, so no piece's audio overlaps the next piece's.
	restored := func(name string) string {
		path := filepath.Join(dir, name+".ts")
		encodeSpliceTestMedia(t, path, 25, 6, 0.05, 5.75)
		return path
	}

	t.Run("published run cut into pieces", func(t *testing.T) {
		published := filepath.Join(t.TempDir(), "published.mkv")
		publishSpliceTestMedia(t, published, []string{seg[0], seg[1], seg[3], seg[4]}, []float64{6, 12, 6, 6})
		if gaps := audioGaps(spliceTestPackets(t, published)["audio"]); gaps < 2 {
			t.Fatalf("the published audio has %d timestamp gaps, want the hole's and a joint's", gaps)
		}
		c := rebuildSpliceCase(t, published, 2, []lackingSegment{{Name: "seg_3.ts", StartMs: start + 12000, EndMs: start + 18000, Source: restored("r3")}}, start)
		assertSpliceCopiesPackets(t, c, spliceCaseSources(t, c))
	})
	t.Run("published chapter kept as one run", func(t *testing.T) {
		published := filepath.Join(t.TempDir(), "published.mkv")
		publishSpliceTestMedia(t, published, []string{seg[0], seg[1], seg[2]}, []float64{6, 6, 6})
		if gaps := audioGaps(spliceTestPackets(t, published)["audio"]); gaps < 1 {
			t.Fatalf("the published audio has no timestamp gap at a joint")
		}
		c := rebuildSpliceCase(t, published, 1, []lackingSegment{{Name: "seg_4.ts", StartMs: start + 18000, EndMs: start + 24000, Source: restored("r4")}}, start)
		assertSpliceCopiesPackets(t, c, spliceCaseSources(t, c))
	})
	t.Run("restored segment with a gap in its own audio", func(t *testing.T) {
		tmp := t.TempDir()
		// The first half's audio starts 100 ms after its video and ends 60 ms
		// before it; the second half's ends 200 ms early. So the restored
		// segment's audio neither starts under the published run before it
		// nor reaches past its end, and has one gap of its own.
		halves := []string{filepath.Join(tmp, "half_a.ts"), filepath.Join(tmp, "half_b.ts")}
		for i, audio := range []struct{ offset, seconds string }{{"0.1", "2.84"}, {"0", "2.8"}} {
			if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25:duration=3",
				"-itsoffset", audio.offset, "-f", "lavfi", "-i", "sine=frequency=550:duration="+audio.seconds,
				"-c:v", "libx264", "-bf", "3", "-g", "25", "-c:a", "aac", "-f", "mpegts", halves[i]).CombinedOutput(); err != nil {
				t.Fatalf("encode %s: %v: %s", halves[i], err, out)
			}
		}
		// One PES per audio frame keeps the joint's gap in the restored copy
		// itself, as a node writes a segment across a publisher's reconnect.
		gapped := filepath.Join(tmp, "gapped.ts")
		concatSpliceTestMedia(t, gapped, halves, []float64{3, 3}, "-pes_payload_size", "0", "-f", "mpegts")
		if gaps := audioGaps(spliceTestPackets(t, gapped)["audio"]); gaps != 1 {
			t.Fatalf("the restored segment's audio has %d timestamp gaps, want 1", gaps)
		}
		published := filepath.Join(tmp, "published.mkv")
		publishSpliceTestMedia(t, published, []string{seg[0], seg[1]}, []float64{6, 6})
		c := rebuildSpliceCase(t, published, 1, []lackingSegment{{Name: "gapped.ts", StartMs: start + 12000, EndMs: start + 18000, Source: gapped}}, start)
		assertSpliceCopiesPackets(t, c, spliceCaseSources(t, c))
	})
}
