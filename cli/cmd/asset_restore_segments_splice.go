package cmd

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
)

// spliceToleranceMs is how far a restored segment may overlap the published
// media's packets and still count as filling a hole: the published file holds
// the segments' own packets, so its runs end at a segment's last video packet
// plus that packet's duration, rounded to the millisecond. 100 ms is above one
// video frame at 10 fps and one AAC frame, and far below a 6 s segment.
const spliceToleranceMs = 100

// mediaSpan is a stretch of a file's media timeline, in ms.
type mediaSpan struct{ StartMs, EndMs int64 }

// lackingSegment is a stored ledger row a reclaimed chapter's media lacks, on
// the wall clock, with where its media can be read. PictureLeadMs is how far
// its first picture follows its row's start, PictureSpanMs how long its
// pictures play and FrameMs one picture's duration (probeSegmentPictures).
type lackingSegment struct {
	Name           string
	StartMs, EndMs int64
	Source         string
	PictureLeadMs  int64
	PictureSpanMs  int64
	FrameMs        int64
}

// splicePiece is one entry of the rebuilt media: a run of the published file
// (Segment empty, Run its index) or a restored segment. EntryMs is how long
// the entry lasts in the concat list: until the next piece starts, so a hole
// nothing fills stays a timestamp jump. PictureLeadMs is how far a restored
// segment's first picture follows its row's start (pictureWallMs).
type splicePiece struct {
	Segment                  string
	Run                      int
	WallStartMs, WallEndMs   int64
	PictureLeadMs            int64
	EntryMs                  int64
	Source                   string
	MediaStartMs, MediaEndMs int64
}

// chapterSplice is the rebuild of one reclaimed chapter's published media with
// the segments its media lacks. OffsetMs maps the published media to the
// wall clock (wall = media + OffsetMs).
type chapterSplice struct {
	OffsetMs                    int64
	Pieces                      []splicePiece
	Filled                      []lackingSegment
	Covered                     []string
	HolesBefore, HolesAfter     int
	MediaBeforeMs, MediaAfterMs int64
	SpanBeforeMs, SpanAfterMs   int64
}

// mediaRuns joins packets into runs of media without a timestamp jump longer
// than dvrpolicy.SegmentGapToleranceMs, the gap chapter finalization writes as
// a discontinuity.
func mediaRuns(packets []mediaSpan) []mediaSpan {
	sorted := append([]mediaSpan(nil), packets...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].StartMs < sorted[j].StartMs })
	var runs []mediaSpan
	for _, p := range sorted {
		if n := len(runs); n > 0 && p.StartMs <= runs[n-1].EndMs+dvrpolicy.SegmentGapToleranceMs {
			runs[n-1].EndMs = max(runs[n-1].EndMs, p.EndMs)
			continue
		}
		runs = append(runs, p)
	}
	return runs
}

// placedLeads is the picture lead each filled segment was spliced in at,
// by segment name: its first picture plays at its row's start plus it.
func (s chapterSplice) placedLeads() map[string]int64 {
	out := make(map[string]int64, len(s.Filled))
	for _, f := range s.Filled {
		out[f.Name] = f.PictureLeadMs
	}
	return out
}

// planChapterSplice places the lacking segments into the published media's
// holes. The chapter's recorded media start, defaultOffsetMs, maps the
// published media to the wall clock to within its millisecond rounding; the
// offset used is the one within dvrpolicy.SegmentGapToleranceMs of it under
// which most runs of lacking segments exactly fill a hole, the nearest on a
// tie, or defaultOffsetMs when none does. The bound keeps a segment from
// moving the published media into a hole of the same length elsewhere. A segment the
// published media already holds is skipped; one that overlaps it in part is
// refused, and with it the splice.
func planChapterSplice(runs []mediaSpan, lacking []lackingSegment, defaultOffsetMs int64) (chapterSplice, error) {
	if len(runs) == 0 {
		return chapterSplice{}, fmt.Errorf("the published media has no video packets")
	}
	segments := append([]lackingSegment(nil), lacking...)
	sort.Slice(segments, func(i, j int) bool { return segments[i].StartMs < segments[j].StartMs })

	// A hole is measured between the published pictures around it, and a
	// group of segments fills it from its first segment's first picture.
	var groups []mediaSpan
	var groupLeads []int64
	var members [][]int
	for i, s := range segments {
		if n := len(groups); n > 0 && s.StartMs-groups[n-1].EndMs <= dvrpolicy.SegmentFitToleranceMs {
			groups[n-1].EndMs = s.EndMs
			members[n-1] = append(members[n-1], i)
			continue
		}
		groups = append(groups, mediaSpan{s.StartMs, s.EndMs})
		groupLeads = append(groupLeads, s.PictureLeadMs)
		members = append(members, []int{i})
	}
	votes := map[int64]int{}
	for i := 1; i < len(runs); i++ {
		hole := mediaSpan{runs[i-1].EndMs, runs[i].StartMs}
		for gi, g := range groups {
			offset := g.StartMs + groupLeads[gi] - hole.StartMs
			if abs64((g.EndMs-g.StartMs)-(hole.EndMs-hole.StartMs)) <= spliceToleranceMs && abs64(offset-defaultOffsetMs) <= dvrpolicy.SegmentGapToleranceMs {
				votes[offset]++
			}
		}
	}
	splice := chapterSplice{OffsetMs: defaultOffsetMs}
	best := 0
	for offset, count := range votes {
		if count > best || (count == best && abs64(offset-defaultOffsetMs) < abs64(splice.OffsetMs-defaultOffsetMs)) {
			splice.OffsetMs, best = offset, count
		}
	}
	// A group that fills a hole exactly plays its pictures from where the
	// hole starts, each member's right after the one before
	// (exactFillShifts): a copy encoded again has a picture lead other than
	// the segment it stands for. Any other group keeps Mist's rule, and its
	// members' pictures must meet within a frame (fillJoints).
	for gi := range groups {
		group := make([]*lackingSegment, len(members[gi]))
		for j, k := range members[gi] {
			group[j] = &segments[k]
		}
		for i := 1; i < len(runs); i++ {
			shifts, ok := exactFillShifts(group, mediaSpan{runs[i-1].EndMs + splice.OffsetMs, runs[i].StartMs + splice.OffsetMs})
			if !ok {
				continue
			}
			for j, m := range group {
				m.PictureLeadMs += shifts[j]
			}
			break
		}
	}

	// A segment is compared with the published runs where its pictures
	// play: the runs are measured by their pictures, and each segment's
	// pictures follow its row's start by its picture lead.
	var problems []string
	for gi := range groups {
		group := make([]*lackingSegment, len(members[gi]))
		for j, k := range members[gi] {
			group[j] = &segments[k]
		}
		problems = append(problems, fillJoints(group)...)
	}
	if len(problems) > 0 {
		return chapterSplice{}, fmt.Errorf("restored segments do not meet: %s", strings.Join(problems, "; "))
	}
	for _, s := range segments {
		start, end := s.StartMs+s.PictureLeadMs-splice.OffsetMs, s.EndMs+s.PictureLeadMs-splice.OffsetMs
		var covered int64
		for _, r := range runs {
			covered += max(0, min(end, r.EndMs)-max(start, r.StartMs))
		}
		switch {
		case covered >= end-start-spliceToleranceMs:
			splice.Covered = append(splice.Covered, s.Name)
		case covered <= spliceToleranceMs:
			splice.Filled = append(splice.Filled, s)
		default:
			problems = append(problems, fmt.Sprintf("%s: the published media holds %s s of its %s s", s.Name, seconds(covered), seconds(end-start)))
		}
	}
	if len(problems) > 0 {
		return chapterSplice{}, fmt.Errorf("segments overlap the published media in part: %s", strings.Join(problems, "; "))
	}

	for i, r := range runs {
		splice.Pieces = append(splice.Pieces, splicePiece{Run: i, WallStartMs: r.StartMs + splice.OffsetMs, WallEndMs: r.EndMs + splice.OffsetMs,
			MediaStartMs: r.StartMs, MediaEndMs: r.EndMs})
		splice.MediaBeforeMs += r.EndMs - r.StartMs
	}
	for _, s := range splice.Filled {
		splice.Pieces = append(splice.Pieces, splicePiece{Segment: s.Name, WallStartMs: s.StartMs, WallEndMs: s.EndMs, Source: s.Source,
			PictureLeadMs: s.PictureLeadMs})
	}
	sort.SliceStable(splice.Pieces, func(i, j int) bool { return splice.Pieces[i].WallStartMs < splice.Pieces[j].WallStartMs })
	for i := range splice.Pieces {
		p := &splice.Pieces[i]
		p.EntryMs = p.WallEndMs - p.WallStartMs
		if i+1 < len(splice.Pieces) {
			p.EntryMs = splice.Pieces[i+1].WallStartMs - p.WallStartMs
			if gap := splice.Pieces[i+1].WallStartMs - p.WallEndMs; gap > dvrpolicy.SegmentGapToleranceMs {
				splice.HolesAfter++
			}
		}
		splice.MediaAfterMs += p.WallEndMs - p.WallStartMs
	}
	splice.HolesBefore = len(runs) - 1
	splice.SpanBeforeMs = runs[len(runs)-1].EndMs - runs[0].StartMs
	last := splice.Pieces[len(splice.Pieces)-1]
	splice.SpanAfterMs = last.WallEndMs - splice.Pieces[0].WallStartMs
	return splice, nil
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// mediaProtocols are the ffmpeg protocols a source may use: local files, or
// the presigned HTTP(S) URLs Foghorn issues.
func mediaProtocols(source string) string {
	if strings.HasPrefix(source, "https://") || strings.HasPrefix(source, "http://") {
		return "http,https,tcp,tls,crypto"
	}
	return "file"
}

// mediaTarget is a source as ffmpeg opens it.
func mediaTarget(source string) (string, error) {
	if strings.HasPrefix(source, "https://") || strings.HasPrefix(source, "http://") {
		return source, nil
	}
	return filepath.Abs(source)
}

// probeMainMedia reads a source's tracks and the packets of its main video
// track. main lists the main video track's index first, then the main audio
// track's when there is one.
func probeMainMedia(ctx context.Context, source string) (tracks []assetRestoreTrack, main []int, packets []mediaSpan, err error) {
	target, err := mediaTarget(source)
	if err != nil {
		return nil, nil, nil, err
	}
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", mediaProtocols(source),
		"-format_whitelist", "matroska,webm,mov,mp4,mpegts", "-show_entries", "stream=index,codec_name,codec_type",
		"-show_entries", "packet=stream_index,pts_time,duration_time", "-of", "compact", target).Output()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("ffprobe could not read %s: %w", redactURL(source), probeFailure(err))
	}
	tracks = parseAssetRestoreTracks(string(out))
	main = mainTrackIndexes(tracks)
	if len(main) == 0 {
		return nil, nil, nil, fmt.Errorf("%s has no main video track", redactURL(source))
	}
	video := strconv.Itoa(main[0])
	for _, line := range strings.Split(string(out), "\n") {
		section, rest, _ := strings.Cut(strings.TrimSpace(line), "|")
		if section != "packet" {
			continue
		}
		fields := map[string]string{}
		for _, kv := range strings.Split(rest, "|") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				fields[k] = v
			}
		}
		if fields["stream_index"] != video {
			continue
		}
		pts, ptsErr := strconv.ParseFloat(fields["pts_time"], 64)
		if ptsErr != nil {
			continue
		}
		duration, _ := strconv.ParseFloat(fields["duration_time"], 64) //nolint:errcheck // an unknown duration counts as 0
		start := int64(pts*1000 + 0.5)
		packets = append(packets, mediaSpan{start, start + int64(max(duration, 0)*1000+0.5)})
	}
	return tracks, main, packets, nil
}

// mainTrackIndexes is the first main video track and the first main audio
// track, video first; empty without a main video track.
func mainTrackIndexes(tracks []assetRestoreTrack) []int {
	video, audio := -1, -1
	for _, t := range tracks {
		if !isMainMediaTrack(t) {
			continue
		}
		if t.Type == "video" && video < 0 {
			video = t.Index
		}
		if t.Type == "audio" && audio < 0 {
			audio = t.Index
		}
	}
	if video < 0 {
		return nil
	}
	if audio < 0 {
		return []int{video}
	}
	return []int{video, audio}
}

// redactURL drops the query of every HTTP(S) URL in text, which in a
// presigned URL carries its signature: errors and ffmpeg or ffprobe output
// pass through it before they are shown.
func redactURL(text string) string {
	return urlQuery.ReplaceAllString(text, "$1")
}

// urlQuery matches an HTTP(S) URL with its query, the presigned signature of
// a storage URL, up to the next space or quote.
var urlQuery = regexp.MustCompile(`(https?://[^\s?"']+)\?[^\s"']*`)

// redactedError is err with the query of every URL in its text left out; it
// still unwraps to err.
type redactedError struct{ err error }

func (e redactedError) Error() string { return redactURL(e.err.Error()) }
func (e redactedError) Unwrap() error { return e.err }

// toolFailure is why ffmpeg or ffprobe failed: err with the tool's output,
// the query of every URL in it left out.
func toolFailure(err error, out []byte) error {
	return redactedError{fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))}
}

// probeFailure is why ffprobe or ffmpeg could not read a source: err with the
// last lines the tool wrote to stderr, every URL's query redacted from them.
func probeFailure(err error) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	lines := strings.Split(strings.TrimSpace(redactURL(string(exit.Stderr))), "\n")
	if len(lines) > 3 {
		lines = lines[len(lines)-3:]
	}
	if detail := strings.TrimSpace(strings.Join(lines, "; ")); detail != "" {
		return fmt.Errorf("%w: %s", err, detail)
	}
	return err
}

// buildChapterSplice writes the spliced media of one chapter into dir and
// returns its path: the published file is cut at the middle of each hole into
// its runs, each restored segment is copied, both with the main video and
// audio tracks only, and the pieces are joined in wall-clock order with each
// entry lasting until the next starts. The result is checked to hold the
// planned media and holes.
func buildChapterSplice(ctx context.Context, dir, published string, runs []mediaSpan, splice chapterSplice) (string, error) {
	_, publishedMain, _, err := probeMainMedia(ctx, published)
	if err != nil {
		return "", err
	}
	publishedTarget, err := mediaTarget(published)
	if err != nil {
		return "", err
	}
	runPath := func(i int) string { return filepath.Join(dir, fmt.Sprintf("run_%04d.ts", i)) }
	runStarts, err := cutPublishedRuns(ctx, published, publishedTarget, publishedMain, runs, runPath)
	if err != nil {
		return "", err
	}
	for i, r := range runs {
		_, _, packets, probeErr := probeMainMedia(ctx, runPath(i))
		got := mediaRuns(packets)
		if probeErr != nil || len(got) != 1 || abs64((got[0].EndMs-got[0].StartMs)-(r.EndMs-r.StartMs)) > spliceToleranceMs {
			return "", fmt.Errorf("run %d of the published media did not cut at its hole (want %s s of media)", i, seconds(r.EndMs-r.StartMs))
		}
	}

	// The concat demuxer starts each entry at the sum of the durations before
	// it, less the entry's start time, its earliest packet of any track. An
	// entry's picture then starts lead ms later, where lead is how far its
	// first video packet follows that start (audio priming, mostly), so each
	// entry's place is moved back by its lead to put its picture on the wall
	// clock.
	keep, err := restoredAudioInSlots(ctx, splice.Pieces, runPath)
	if err != nil {
		return "", err
	}
	paths := make([]string, len(splice.Pieces))
	leads := make([]int64, len(splice.Pieces))
	for i, p := range splice.Pieces {
		paths[i] = runPath(p.Run)
		if p.Segment != "" {
			paths[i] = filepath.Join(dir, fmt.Sprintf("segment_%04d.ts", i))
			if err = copyMainTracks(ctx, p.Source, paths[i], len(publishedMain), keep[i]); err != nil {
				return "", fmt.Errorf("segment %s: %w", p.Segment, err)
			}
		}
		lead, leadErr := pieceVideoLead(ctx, paths[i])
		if leadErr != nil {
			return "", fmt.Errorf("piece %d of the splice: %w", i, leadErr)
		}
		leads[i] = lead
	}
	var list strings.Builder
	list.WriteString("ffconcat version 1.0\n")
	origin := splice.Pieces[0].pictureWallMs() - leads[0]
	for i, p := range splice.Pieces {
		place := p.pictureWallMs() - leads[i] - origin
		next := place + p.EntryMs
		if i+1 < len(splice.Pieces) {
			next = splice.Pieces[i+1].pictureWallMs() - leads[i+1] - origin
		}
		if next <= place {
			return "", fmt.Errorf("piece %d of the splice has no room on the timeline", i)
		}
		fmt.Fprintf(&list, "file '%s'\nduration %s\n", paths[i], strconv.FormatFloat(float64(next-place)/1000, 'f', 3, 64))
	}
	listPath := filepath.Join(dir, "splice.ffconcat")
	if err = os.WriteFile(listPath, []byte(list.String()), 0o600); err != nil {
		return "", err
	}
	// The joined file starts at the first entry's earliest packet. Moving it
	// to that packet's place on the published timeline keeps the published
	// media's timestamps, so the rebuilt file starts where the finalize's
	// did and its runs keep their times.
	firstAt := float64(splice.Pieces[0].pictureWallMs() - splice.OffsetMs - leads[0])
	if splice.Pieces[0].Segment == "" {
		firstAt = runStarts[splice.Pieces[0].Run]
	}
	outPath := filepath.Join(dir, "spliced.mkv")
	if out, runErr := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "concat", "-safe", "0", "-protocol_whitelist", "file",
		"-i", listPath, "-map", "0", "-c", "copy", "-output_ts_offset", strconv.FormatFloat(firstAt/1000, 'f', 3, 64),
		"-f", "matroska", outPath).CombinedOutput(); runErr != nil {
		return "", fmt.Errorf("ffmpeg could not join the spliced media: %w", toolFailure(runErr, out))
	}
	if err = checkSplicePlacement(ctx, splice.Pieces, paths, outPath); err != nil {
		return "", err
	}
	_, _, packets, err := probeMainMedia(ctx, outPath)
	if err != nil {
		return "", err
	}
	got := mediaRuns(packets)
	var media int64
	for _, r := range got {
		media += r.EndMs - r.StartMs
	}
	if len(got)-1 != splice.HolesAfter || abs64(media-splice.MediaAfterMs) > spliceToleranceMs*int64(len(splice.Pieces)) {
		return "", fmt.Errorf("the spliced media holds %s s in %d runs, planned %s s with %d holes", seconds(media), len(got), seconds(splice.MediaAfterMs), splice.HolesAfter)
	}
	return outPath, nil
}

// cutPublishedRuns copies each run of the published media's main tracks into
// its own MPEG-TS file in one read. A packet goes to the run its presentation
// time falls in, the runs split at the middle of each hole: a muxer that
// splits at the first key frame after a cut interleaves by decoding time,
// which Matroska does not store and its reader guesses, and so puts audio
// frames from before a hole into the run after it, where they would play
// behind the restored segment in the hole. Each run keeps the published
// timestamps' spacing. Each audio frame goes into its own PES packet with its
// own timestamp: MPEG-TS gives the frames of one PES consecutive times, which
// would close a timestamp gap in the audio and move it to the next PES start.
// It returns where each run's earliest packet plays in the published media,
// in ms.
func cutPublishedRuns(ctx context.Context, published, target string, main []int, runs []mediaSpan, runPath func(int) string) ([]float64, error) {
	pts, err := probeStreamPts(ctx, published, target, main)
	if err != nil {
		return nil, err
	}
	starts := make([]float64, len(runs))
	for i := range starts {
		starts[i] = math.Inf(1)
	}
	args := []string{"-v", "error", "-protocol_whitelist", mediaProtocols(published), "-i", target}
	for i := range runs {
		from, to := math.Inf(-1), math.Inf(1)
		if i > 0 {
			from = float64(runs[i-1].EndMs+runs[i].StartMs) / 2
		}
		if i+1 < len(runs) {
			to = float64(runs[i].EndMs+runs[i+1].StartMs) / 2
		}
		for _, index := range main {
			args = append(args, "-map", "0:"+strconv.Itoa(index))
		}
		// -copyinkf keeps every packet in front of the filter, so n counts
		// them in file order as ffprobe listed them.
		args = append(args, "-c", "copy", "-copyinkf")
		for track, index := range main {
			first, end := -1, -1
			for n, t := range pts[index] {
				if t < from || t >= to {
					continue
				}
				if end >= 0 && n != end {
					return nil, fmt.Errorf("run %d of the published media is not one stretch of its track %d in file order", i, index)
				}
				if first < 0 {
					first = n
				}
				starts[i] = math.Min(starts[i], t)
				end = n + 1
			}
			if first < 0 {
				if track == 0 {
					return nil, fmt.Errorf("run %d of the published media has no video packets", i)
				}
				first, end = 0, 0
			}
			if first > 0 || end < len(pts[index]) {
				args = append(args, "-bsf:"+strconv.Itoa(track), fmt.Sprintf("noise=drop=lt(n\\,%d)+gte(n\\,%d)", first, end))
			}
		}
		args = append(args, "-pes_payload_size", "0", "-f", "mpegts", runPath(i))
	}
	if out, runErr := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); runErr != nil {
		return nil, fmt.Errorf("ffmpeg could not cut the published media into its runs: %w", toolFailure(runErr, out))
	}
	return starts, nil
}

// probeStreamPts is the presentation time of every packet of the given
// streams in file order, in ms.
func probeStreamPts(ctx context.Context, source, target string, streams []int) (map[int][]float64, error) {
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", mediaProtocols(source),
		"-format_whitelist", "matroska,webm,mov,mp4,mpegts", "-show_entries", "packet=stream_index,pts_time", "-of", "csv=p=0", target).Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe could not read %s: %w", redactURL(source), probeFailure(err))
	}
	pts := map[int][]float64{}
	for _, index := range streams {
		pts[index] = nil
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		index, value, _ := strings.Cut(line, ",")
		stream, indexErr := strconv.Atoi(index)
		if _, wanted := pts[stream]; indexErr != nil || !wanted {
			continue
		}
		t, parseErr := strconv.ParseFloat(strings.TrimSuffix(value, ","), 64)
		if parseErr != nil {
			return nil, fmt.Errorf("%s has a packet of track %d without a timestamp", redactURL(source), stream)
		}
		pts[stream] = append(pts[stream], t*1000)
	}
	return pts, nil
}

// pictureWallMs is where the piece's first picture belongs on the wall
// clock. A run's place is its pictures'. A restored segment is placed as the
// chapter finalize places a segment: Mist's HLS input puts the earliest
// decoding time of any track at the row's start (the playlist's program date
// time), so its first picture follows by its picture lead, two frames of
// B-frame reordering for a usual encode.
func (p splicePiece) pictureWallMs() int64 { return p.WallStartMs + p.PictureLeadMs }

// exactFillShifts reports whether a group of adjacent restored segments, in
// ledger order, fills a hole between published pictures (hole, on the wall
// clock) exactly, and how far each member's pictures move from Mist's rule
// (its row's start plus its picture lead): the first member's to where the
// hole starts, each next one's to where the one before ends, so the
// members' pictures abut whatever each one's own lead. It is exact only
// when every member's move stays within spliceToleranceMs, the tolerance
// settle compares content with, the group's pictures under Mist's rule end
// within it of the hole's end, and the members, so placed, end within half a
// frame of the hole's end, the picture start the hole's end gives agreeing
// with the one its start gives. A member whose frame duration is unknown (a
// single picture) leaves the group to Mist's rule. The rebuild places by it,
// and settle compares each copy at that place (chapterSplice.placedLeads).
func exactFillShifts(group []*lackingSegment, hole mediaSpan) ([]int64, bool) {
	if len(group) == 0 {
		return nil, false
	}
	var frame int64
	for _, m := range group {
		if m.FrameMs <= 0 {
			return nil, false
		}
		frame = max(frame, m.FrameMs)
	}
	last := group[len(group)-1]
	if abs64(last.StartMs+last.PictureLeadMs+last.PictureSpanMs-hole.EndMs) > spliceToleranceMs {
		return nil, false
	}
	shifts := make([]int64, len(group))
	at := hole.StartMs
	for j, m := range group {
		shifts[j] = at - (m.StartMs + m.PictureLeadMs)
		if abs64(shifts[j]) > spliceToleranceMs {
			return nil, false
		}
		at += m.PictureSpanMs
	}
	if 2*abs64(at-hole.EndMs) > frame {
		return nil, false
	}
	return shifts, true
}

// fillJoints names each joint between two adjacent members of a group of
// restored segments, placed as the rebuild plays them, where the later
// one's first picture does not follow the earlier one's last within a frame
// of the two. A member whose frame duration is unknown is not measured.
func fillJoints(group []*lackingSegment) []string {
	var out []string
	for j := 1; j < len(group); j++ {
		a, b := group[j-1], group[j]
		if a.FrameMs <= 0 || b.FrameMs <= 0 {
			continue
		}
		gap := (b.StartMs + b.PictureLeadMs) - (a.StartMs + a.PictureLeadMs + a.PictureSpanMs)
		if abs64(gap) > max(a.FrameMs, b.FrameMs) {
			out = append(out, fmt.Sprintf("%s plays its first picture %d ms from where %s's last ends, more than a frame", b.Name, gap, a.Name))
		}
	}
	return out
}

// pictureLayout is how a segment's main-video pictures sit in its file:
// LeadMs how far the first follows the earliest decoding time of its main
// tracks, SpanMs from the first picture's start to the last one's end, and
// FrameMs one picture's duration, all in ms; SpanMs and FrameMs are 0 for
// a single picture.
type pictureLayout struct{ LeadMs, SpanMs, FrameMs int64 }

// probeSegmentPictures reads a segment's pictureLayout.
var probeSegmentPictures = func(ctx context.Context, source string) (pictureLayout, error) {
	target, err := mediaTarget(source)
	if err != nil {
		return pictureLayout{}, err
	}
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", mediaProtocols(source),
		"-format_whitelist", "matroska,webm,mov,mp4,mpegts", "-show_entries", "stream=index,codec_name,codec_type",
		"-show_entries", "packet=stream_index,pts_time,dts_time", "-of", "compact", target).Output()
	if err != nil {
		return pictureLayout{}, fmt.Errorf("ffprobe could not read %s: %w", redactURL(source), probeFailure(err))
	}
	main := mainTrackIndexes(parseAssetRestoreTracks(string(out)))
	if len(main) == 0 {
		return pictureLayout{}, fmt.Errorf("%s has no main video track", redactURL(source))
	}
	video := strconv.Itoa(main[0])
	tracks := map[string]bool{}
	for _, index := range main {
		tracks[strconv.Itoa(index)] = true
	}
	decode := math.Inf(1)
	var pictures []float64
	for _, line := range strings.Split(string(out), "\n") {
		section, rest, _ := strings.Cut(strings.TrimSpace(line), "|")
		if section != "packet" {
			continue
		}
		fields := map[string]string{}
		for _, kv := range strings.Split(rest, "|") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				fields[k] = v
			}
		}
		if !tracks[fields["stream_index"]] {
			continue
		}
		pts, ptsErr := strconv.ParseFloat(fields["pts_time"], 64)
		dts, dtsErr := strconv.ParseFloat(fields["dts_time"], 64)
		if dtsErr != nil {
			dts, dtsErr = pts, ptsErr
		}
		if dtsErr == nil {
			decode = math.Min(decode, dts)
		}
		if ptsErr == nil && fields["stream_index"] == video {
			pictures = append(pictures, pts)
		}
	}
	if len(pictures) == 0 || math.IsInf(decode, 1) {
		return pictureLayout{}, fmt.Errorf("%s has no timed video packets", redactURL(source))
	}
	sort.Float64s(pictures)
	// One picture lasts the smallest step between two in display order.
	frame := math.Inf(1)
	for i := 1; i < len(pictures); i++ {
		if d := pictures[i] - pictures[i-1]; d > 0 {
			frame = math.Min(frame, d)
		}
	}
	first := pictures[0]
	// A single picture has no duration to read: its span and frame stay
	// unknown (0), and the rebuild places it by Mist's rule.
	if math.IsInf(frame, 1) {
		return pictureLayout{LeadMs: int64(math.Round((first - decode) * 1000))}, nil
	}
	end := pictures[len(pictures)-1] + frame
	return pictureLayout{
		LeadMs:  int64(math.Round((first - decode) * 1000)),
		SpanMs:  int64(math.Round((end - first) * 1000)),
		FrameMs: int64(math.Round(frame * 1000)),
	}, nil
}

// probePictureLeads sets each lacking segment's picture lead from its stored
// copy.
func probePictureLeads(ctx context.Context, lacking []lackingSegment) error {
	for i := range lacking {
		if lacking[i].Source == "" {
			continue
		}
		pictures, err := probeSegmentPictures(ctx, lacking[i].Source)
		if err != nil {
			return fmt.Errorf("segment %s: %w", lacking[i].Name, err)
		}
		lacking[i].PictureLeadMs, lacking[i].PictureSpanMs, lacking[i].FrameMs = pictures.LeadMs, pictures.SpanMs, pictures.FrameMs
	}
	return nil
}

// pieceVideoLead is how far a piece's first video packet follows its start
// time as the concat demuxer reads it, in ms.
func pieceVideoLead(ctx context.Context, path string) (int64, error) {
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file", "-show_entries",
		"format=start_time:stream=codec_type,start_time", "-of", "compact", path).Output()
	if err != nil {
		return 0, fmt.Errorf("ffprobe could not read it: %w", probeFailure(err))
	}
	formatStart, videoStart := -1.0, -1.0
	for _, line := range strings.Split(string(out), "\n") {
		section, rest, _ := strings.Cut(strings.TrimSpace(line), "|")
		fields := map[string]string{}
		for _, kv := range strings.Split(rest, "|") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				fields[k] = v
			}
		}
		value, parseErr := strconv.ParseFloat(fields["start_time"], 64)
		if parseErr != nil {
			continue
		}
		switch {
		case section == "format":
			formatStart = value
		case section == "stream" && fields["codec_type"] == "video" && videoStart < 0:
			videoStart = value
		}
	}
	if formatStart < 0 || videoStart < formatStart {
		return 0, fmt.Errorf("it states no video start time")
	}
	return int64((videoStart-formatStart)*1000 + 0.5), nil
}

// spliceJoinToleranceMs is how far the join may place a piece from its
// planned time: the concat list states each entry's length in whole ms and
// each piece's video lead is rounded to the ms.
const spliceJoinToleranceMs = 1.0

// audioKeep is the run of a restored segment's main audio packets, by index
// in file order, the rebuilt media keeps: [First, End).
type audioKeep struct{ First, End, Total int }

// pieceTimes is a piece's main video start and the start and end of each of
// its main audio packets in file order, in ms of the piece's own file.
type pieceTimes struct {
	videoStartMs float64
	video        []float64
	audio        [][2]float64
}

func probePieceTimes(ctx context.Context, source string) (pieceTimes, error) {
	target, err := mediaTarget(source)
	if err != nil {
		return pieceTimes{}, err
	}
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", mediaProtocols(source),
		"-format_whitelist", "matroska,webm,mov,mp4,mpegts", "-show_entries", "stream=index,codec_name,codec_type,start_time",
		"-show_entries", "packet=stream_index,pts_time,duration_time", "-of", "compact", target).Output()
	if err != nil {
		return pieceTimes{}, fmt.Errorf("ffprobe could not read %s: %w", redactURL(source), probeFailure(err))
	}
	main := mainTrackIndexes(parseAssetRestoreTracks(string(out)))
	if len(main) == 0 {
		return pieceTimes{}, fmt.Errorf("%s has no main video track", redactURL(source))
	}
	video, audio := strconv.Itoa(main[0]), ""
	if len(main) > 1 {
		audio = strconv.Itoa(main[1])
	}
	times := pieceTimes{videoStartMs: math.NaN()}
	for _, line := range strings.Split(string(out), "\n") {
		section, rest, _ := strings.Cut(strings.TrimSpace(line), "|")
		fields := map[string]string{}
		for _, kv := range strings.Split(rest, "|") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				fields[k] = v
			}
		}
		switch {
		case section == "stream" && fields["index"] == video:
			if start, parseErr := strconv.ParseFloat(fields["start_time"], 64); parseErr == nil {
				times.videoStartMs = start * 1000
			}
		case section == "packet" && fields["stream_index"] == video:
			pts, parseErr := strconv.ParseFloat(fields["pts_time"], 64)
			if parseErr != nil {
				return pieceTimes{}, fmt.Errorf("%s has a video packet without a timestamp", redactURL(source))
			}
			times.video = append(times.video, pts*1000)
		case section == "packet" && audio != "" && fields["stream_index"] == audio:
			pts, parseErr := strconv.ParseFloat(fields["pts_time"], 64)
			if parseErr != nil {
				return pieceTimes{}, fmt.Errorf("%s has an audio packet without a timestamp", redactURL(source))
			}
			duration, _ := strconv.ParseFloat(fields["duration_time"], 64) //nolint:errcheck // an unknown duration counts as 0
			times.audio = append(times.audio, [2]float64{pts * 1000, (pts + max(duration, 0)) * 1000})
		}
	}
	if math.IsNaN(times.videoStartMs) {
		return pieceTimes{}, fmt.Errorf("%s states no video start time", redactURL(source))
	}
	return times, nil
}

// restoredAudioInSlots is, per piece, the audio packets of a restored segment
// the rebuilt media keeps. The join puts each piece's video at its wall-clock
// start, so a packet at ts of piece i plays at WallStartMs + ts - its video
// start. A restored segment's audio often runs past its video, or starts
// before it, and would then play over the neighbouring piece's audio, whose
// frames ffmpeg would move to keep the timestamps rising. So a restored
// segment's audio frame is dropped when it overlaps the previous piece's last
// audio frame or the next piece's first audio frame, compared per track and
// not with the video, where the published audio may start a little later
// than its picture. A slot next to a hole keeps its audio, which overlaps
// nothing. The published runs are never changed: their audio is the
// recording as published. Pieces are taken in order, so of two restored
// segments back to back the first one's tail gives way.
func restoredAudioInSlots(ctx context.Context, pieces []splicePiece, runPath func(int) string) ([]audioKeep, error) {
	times := make([]pieceTimes, len(pieces))
	for i, p := range pieces {
		source := runPath(p.Run)
		if p.Segment != "" {
			source = p.Source
		}
		t, err := probePieceTimes(ctx, source)
		if err != nil {
			return nil, fmt.Errorf("piece %d of the splice: %w", i, err)
		}
		times[i] = t
	}
	at := func(i int, ts float64) float64 {
		return float64(pieces[i].pictureWallMs()-pieces[0].pictureWallMs()) + ts - times[i].videoStartMs
	}
	keep := make([]audioKeep, len(pieces))
	for i := range pieces {
		keep[i] = audioKeep{End: len(times[i].audio), Total: len(times[i].audio)}
	}
	for i, p := range pieces {
		audio := times[i].audio
		if p.Segment == "" || len(audio) == 0 {
			continue
		}
		k := &keep[i]
		if i > 0 && keep[i-1].End > keep[i-1].First {
			prevEnd := at(i-1, times[i-1].audio[keep[i-1].End-1][1])
			for k.First < k.End && at(i, audio[k.First][0]) < prevEnd-spliceJoinToleranceMs {
				k.First++
			}
		}
		if i+1 < len(pieces) && len(times[i+1].audio) > 0 {
			nextStart := at(i+1, times[i+1].audio[0][0])
			for k.End > k.First && at(i, audio[k.End-1][1]) > nextStart+spliceJoinToleranceMs {
				k.End--
			}
		}
		if k.End == k.First {
			return nil, fmt.Errorf("segment %s: all its audio lies under the audio of the pieces next to it", p.Segment)
		}
	}
	return keep, nil
}

// checkSplicePlacement refuses a joined file in which a packet does not play
// where its piece puts it: each piece's video at its wall-clock start, every
// packet at its own time in the piece after that, in the pieces' order and
// none lost. When two pieces overlap, ffmpeg moves the later packets'
// timestamps up to keep them rising and only warns, so the file would play
// those frames at moved times. A B-frame piece decodes from before its first
// picture, and the decode times ffmpeg moves there are not kept by Matroska,
// so only presentation times are compared.
func checkSplicePlacement(ctx context.Context, pieces []splicePiece, paths []string, outPath string) error {
	got, err := probePieceTimes(ctx, outPath)
	if err != nil {
		return err
	}
	var video, audio []float64
	for i, path := range paths {
		t, probeErr := probePieceTimes(ctx, path)
		if probeErr != nil {
			return fmt.Errorf("piece %d of the splice: %w", i, probeErr)
		}
		at := func(ts float64) float64 {
			return float64(pieces[i].pictureWallMs()-pieces[0].pictureWallMs()) + ts - t.videoStartMs
		}
		for _, pts := range t.video {
			video = append(video, at(pts))
		}
		for _, a := range t.audio {
			audio = append(audio, at(a[0]))
		}
	}
	if len(got.video) != len(video) || len(got.audio) != len(audio) || len(video) == 0 {
		return fmt.Errorf("the spliced media holds %d video and %d audio packets, its pieces %d and %d", len(got.video), len(got.audio), len(video), len(audio))
	}
	gotAudio := make([]float64, len(got.audio))
	for j, a := range got.audio {
		gotAudio[j] = a[0]
	}
	shift := got.video[0] - video[0]
	for _, track := range []struct {
		name      string
		got, want []float64
	}{{"video", got.video, video}, {"audio", gotAudio, audio}} {
		for j, want := range track.want {
			if math.Abs(track.got[j]-shift-want) > 2*spliceJoinToleranceMs {
				return fmt.Errorf("the spliced pieces overlap: %s packet %d plays at %s s, its piece puts it at %s s",
					track.name, j, strconv.FormatFloat((track.got[j]-shift)/1000, 'f', 3, 64), strconv.FormatFloat(want/1000, 'f', 3, 64))
			}
		}
	}
	return nil
}

// copyMainTracks copies a segment's main video and audio tracks into an
// MPEG-TS file, keeping the audio packets keep names, refusing one whose
// track count differs from the published media's.
func copyMainTracks(ctx context.Context, source, path string, want int, keep audioKeep) error {
	tracks, _, _, err := probeMainMedia(ctx, source)
	if err != nil {
		return err
	}
	main := mainTrackIndexes(tracks)
	if len(main) != want {
		return fmt.Errorf("it has %d main tracks, the published media %d", len(main), want)
	}
	target, err := mediaTarget(source)
	if err != nil {
		return err
	}
	args := []string{"-v", "error", "-protocol_whitelist", mediaProtocols(source), "-i", target}
	for _, index := range main {
		args = append(args, "-map", "0:"+strconv.Itoa(index))
	}
	args = append(args, "-c", "copy")
	if keep.First > 0 || keep.End < keep.Total {
		// n counts the audio packets in file order, as ffprobe listed them.
		args = append(args, "-bsf:a", fmt.Sprintf("noise=drop=lt(n\\,%d)+gte(n\\,%d)", keep.First, keep.End))
	}
	// One PES per audio frame keeps every frame's timestamp, as in the cut.
	args = append(args, "-pes_payload_size", "0", "-f", "mpegts", path)
	if out, runErr := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); runErr != nil {
		return fmt.Errorf("ffmpeg could not copy it: %w", toolFailure(runErr, out))
	}
	return nil
}
