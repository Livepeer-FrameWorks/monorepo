package dvrpolicy

import (
	"fmt"
	"strconv"
	"strings"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// ChapterOutputShortfallMs is how much shorter than the chapter's recorded
// media a track of its remux may be: an encoder that sends audio for a few
// seconds before its first video keyframe, the last frame's duration and the
// rounding of segment bounds. A remux that lost a track misses far more.
const ChapterOutputShortfallMs = 10000

// ChapterOutputCoverageError reports why a chapter remux does not hold the
// media of the segments it was built from. The chapter's recorded media range
// is what the reclaim sweep deletes the source segments by, so a remux is
// published only when every media kind of its input is in the output and each
// covers the recorded media: a remux that kept only the audio, or video that
// stopped early, keeps its full duration and would pass a duration check.
// Processed VODs and clips are held to the same presence rule (contentMs
// zero): a published VOD output replaces the uploaded original, and a clip is
// the only stored copy of media a live buffer no longer holds.
//
// tracks is the track summary the recording wrote (RECORDING_END). inputVideo
// and inputAudio name the media kinds the remux input held. contentMs is the
// recorded media the chapter holds, its span without the recording gaps; zero
// skips the span check. When the summary reports written spans, a track
// without one was selected but never written and does not count; from a Mist
// that reports no spans, every track counts for presence only. Thumbnail
// (JPEG) tracks are not media.
func ChapterOutputCoverageError(tracks []*ipcpb.StreamTrack, inputVideo, inputAudio bool, contentMs int64) error {
	written := func(t *ipcpb.StreamTrack) bool { return t != nil && t.WrittenFirstMs != nil && t.WrittenLastMs != nil }
	reportsSpans := false
	for _, t := range tracks {
		reportsSpans = reportsSpans || written(t)
	}
	kinds := make([]string, 0, 2)
	if inputVideo {
		kinds = append(kinds, "video")
	}
	if inputAudio {
		kinds = append(kinds, "audio")
	}
	for _, kind := range kinds {
		present := false
		longest := int64(-1)
		for _, t := range tracks {
			if t == nil || t.GetTrackType() != kind || strings.EqualFold(t.GetCodec(), "JPEG") || (reportsSpans && !written(t)) {
				continue
			}
			present = true
			if written(t) {
				longest = max(longest, t.GetWrittenLastMs()-t.GetWrittenFirstMs())
			}
		}
		if !present {
			return fmt.Errorf("output holds no %s track of its input", kind)
		}
		if contentMs > 0 && longest >= 0 && contentMs-longest > ChapterOutputShortfallMs {
			return fmt.Errorf("output %s covers %dms of %dms recorded media", kind, longest, contentMs)
		}
	}
	return nil
}

// ChapterGapRangesTotalMs sums the chapter_gap_ranges output, comma-separated
// "startMs-endMs" ranges. A malformed range counts as no gap, which only makes
// a coverage check stricter.
func ChapterGapRangesTotalMs(ranges string) int64 {
	var total int64
	for _, r := range strings.Split(ranges, ",") {
		start, end, ok := strings.Cut(strings.TrimSpace(r), "-")
		if !ok {
			continue
		}
		s, sErr := strconv.ParseInt(start, 10, 64)
		e, eErr := strconv.ParseInt(end, 10, 64)
		if sErr != nil || eErr != nil || e <= s {
			continue
		}
		total += e - s
	}
	return total
}
