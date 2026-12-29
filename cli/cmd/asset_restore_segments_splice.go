package cmd

import (
	"context"
	"errors"
	"fmt"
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
// the wall clock, with where its media can be read.
type lackingSegment struct {
	Name           string
	StartMs, EndMs int64
	Source         string
}

// splicePiece is one entry of the rebuilt media: a run of the published file
// (Segment empty, Run its index) or a restored segment. EntryMs is how long
// the entry lasts in the concat list: until the next piece starts, so a hole
// nothing fills stays a timestamp jump.
type splicePiece struct {
	Segment                  string
	Run                      int
	WallStartMs, WallEndMs   int64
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

	var groups []mediaSpan
	for _, s := range segments {
		if n := len(groups); n > 0 && s.StartMs-groups[n-1].EndMs <= dvrpolicy.SegmentFitToleranceMs {
			groups[n-1].EndMs = s.EndMs
			continue
		}
		groups = append(groups, mediaSpan{s.StartMs, s.EndMs})
	}
	votes := map[int64]int{}
	for i := 1; i < len(runs); i++ {
		hole := mediaSpan{runs[i-1].EndMs, runs[i].StartMs}
		for _, g := range groups {
			offset := g.StartMs - hole.StartMs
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

	var problems []string
	for _, s := range segments {
		start, end := s.StartMs-splice.OffsetMs, s.EndMs-splice.OffsetMs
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
		splice.Pieces = append(splice.Pieces, splicePiece{Segment: s.Name, WallStartMs: s.StartMs, WallEndMs: s.EndMs, Source: s.Source})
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
	args := []string{"-v", "error", "-protocol_whitelist", mediaProtocols(published), "-i", publishedTarget}
	for _, index := range publishedMain {
		args = append(args, "-map", "0:"+strconv.Itoa(index))
	}
	// Each audio frame goes into its own PES packet with its own timestamp:
	// MPEG-TS gives the frames of one PES consecutive times, which would close
	// a timestamp gap in the audio and move it to the next PES start.
	args = append(args, "-c", "copy")
	runPath := func(i int) string { return filepath.Join(dir, fmt.Sprintf("run_%04d.ts", i)) }
	if len(runs) == 1 {
		args = append(args, "-pes_payload_size", "0", "-f", "mpegts", runPath(0))
	} else {
		cuts := make([]string, 0, len(runs)-1)
		for i := 1; i < len(runs); i++ {
			cuts = append(cuts, strconv.FormatFloat(float64(runs[i-1].EndMs+runs[i].StartMs)/2000, 'f', 3, 64))
		}
		args = append(args, "-f", "segment", "-segment_format", "mpegts", "-segment_format_options", "pes_payload_size=0",
			"-segment_times", strings.Join(cuts, ","),
			"-reset_timestamps", "1", filepath.Join(dir, "run_%04d.ts"))
	}
	if out, runErr := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); runErr != nil {
		return "", fmt.Errorf("ffmpeg could not cut the published media into its runs: %w", toolFailure(runErr, out))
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
	paths := make([]string, len(splice.Pieces))
	leads := make([]int64, len(splice.Pieces))
	for i, p := range splice.Pieces {
		paths[i] = runPath(p.Run)
		if p.Segment != "" {
			paths[i] = filepath.Join(dir, fmt.Sprintf("segment_%04d.ts", i))
			if err = copyMainTracks(ctx, p.Source, paths[i], len(publishedMain)); err != nil {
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
	origin := splice.Pieces[0].WallStartMs - leads[0]
	for i, p := range splice.Pieces {
		place := p.WallStartMs - leads[i] - origin
		next := place + p.EntryMs
		if i+1 < len(splice.Pieces) {
			next = splice.Pieces[i+1].WallStartMs - leads[i+1] - origin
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
	outPath := filepath.Join(dir, "spliced.mkv")
	if out, runErr := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "concat", "-safe", "0", "-protocol_whitelist", "file",
		"-i", listPath, "-map", "0", "-c", "copy", "-f", "matroska", outPath).CombinedOutput(); runErr != nil {
		return "", fmt.Errorf("ffmpeg could not join the spliced media: %w", toolFailure(runErr, out))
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

// copyMainTracks copies a segment's main video and audio tracks into an
// MPEG-TS file, refusing one whose track count differs from the published
// media's.
func copyMainTracks(ctx context.Context, source, path string, want int) error {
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
	// One PES per audio frame keeps every frame's timestamp, as in the cut.
	args = append(args, "-c", "copy", "-pes_payload_size", "0", "-f", "mpegts", path)
	if out, runErr := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); runErr != nil {
		return fmt.Errorf("ffmpeg could not copy it: %w", toolFailure(runErr, out))
	}
	return nil
}
