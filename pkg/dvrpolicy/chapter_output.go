package dvrpolicy

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// ChapterOutputShortfallMs is how much shorter than the chapter's recorded
// media a track of its remux may be: an encoder that sends audio for a few
// seconds before its first video keyframe, the last frame's duration and the
// rounding of segment bounds. A remux that lost a track misses far more.
const ChapterOutputShortfallMs = 10000

// IsMediaTrack reports whether a recorded track carries continuous video or
// audio. Thumbnail sprites, previews and cover art are video-typed still
// images, whichever image codec Mist names them by (mist.IsImageVideoCodec);
// the thumbnail VTT index and other metadata are not media either.
func IsMediaTrack(t *ipcpb.StreamTrack) bool {
	if t == nil {
		return false
	}
	switch t.GetTrackType() {
	case "audio":
		return true
	case "video":
		return !mist.IsImageVideoCodec(t.GetCodec())
	default:
		return false
	}
}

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
// skips the span check. inputAbsenceMs, from InputKindAbsenceMs, is how much
// of the input's media span each kind does not cover there: a source whose
// video starts after its audio, or stops before it, is complete with a video
// track that much shorter, so each kind is held to contentMs less its own
// absence. A kind it does not name is held to all of contentMs. When the
// summary reports written spans, a track without one was selected but never
// written and does not count; from a Mist that reports no spans, every track
// counts for presence only. Only IsMediaTrack tracks are media.
func ChapterOutputCoverageError(tracks []*ipcpb.StreamTrack, inputVideo, inputAudio bool, contentMs int64, inputAbsenceMs map[string]int64) error {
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
			if !IsMediaTrack(t) || t.GetTrackType() != kind || (reportsSpans && !written(t)) {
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
		wantMs := contentMs - max(inputAbsenceMs[kind], 0)
		if contentMs > 0 && longest >= 0 && wantMs-longest > ChapterOutputShortfallMs {
			if wantMs < contentMs {
				return fmt.Errorf("output %s covers %dms of the %dms its input holds of %dms recorded media", kind, longest, wantMs, contentMs)
			}
			return fmt.Errorf("output %s covers %dms of %dms recorded media", kind, longest, contentMs)
		}
	}
	return nil
}

// InputSpanOutputKeys names the processing-job outputs that carry the media
// span a kind ("video" or "audio") has in the processing input: the earliest
// firstms and the latest lastms over its media tracks, in the input's media
// timeline.
func InputSpanOutputKeys(kind string) (firstKey, lastKey string) {
	return "source_" + kind + "_first_ms", "source_" + kind + "_last_ms"
}

// InputKindAbsenceMs reads the per-kind input spans from processing-job
// outputs (InputSpanOutputKeys) and returns, for each kind, how much of the
// input's media span (the union over the kinds) that kind does not cover. It
// returns nil when no kind carries a valid span, so the coverage check holds
// every kind to the whole chapter.
func InputKindAbsenceMs(outputs map[string]string) map[string]int64 {
	type span struct{ first, last int64 }
	spans := make(map[string]span, 2)
	var union span
	for _, kind := range []string{"video", "audio"} {
		firstKey, lastKey := InputSpanOutputKeys(kind)
		first, firstErr := strconv.ParseInt(outputs[firstKey], 10, 64)
		last, lastErr := strconv.ParseInt(outputs[lastKey], 10, 64)
		if firstErr != nil || lastErr != nil || first < 0 || last <= first {
			continue
		}
		if len(spans) == 0 {
			union = span{first, last}
		} else {
			union = span{min(union.first, first), max(union.last, last)}
		}
		spans[kind] = span{first, last}
	}
	if len(spans) == 0 {
		return nil
	}
	absence := make(map[string]int64, len(spans))
	for kind, s := range spans {
		absence[kind] = (union.last - union.first) - (s.last - s.first)
	}
	return absence
}

// ClipOutputSpanError reports a written media track of a clip that does not
// cover the clip's span within ChapterOutputShortfallMs. A clip is cut from
// one live buffer, so its tracks are of one length, and a clip is the only
// stored copy of media the buffer no longer holds: an output whose audio or a
// rendition stopped early keeps the full duration of its longest track. spanMs
// is the media the cut holds; zero skips the check. Tracks without a written
// span (selected but never written, or from a Mist that reports no spans) are
// left to ChapterOutputCoverageError.
func ClipOutputSpanError(tracks []*ipcpb.StreamTrack, spanMs int64) error {
	if spanMs <= 0 {
		return nil
	}
	for _, t := range tracks {
		if !IsMediaTrack(t) || t.WrittenFirstMs == nil || t.WrittenLastMs == nil {
			continue
		}
		if covered := t.GetWrittenLastMs() - t.GetWrittenFirstMs(); spanMs-covered > ChapterOutputShortfallMs {
			return fmt.Errorf("output %s track covers %dms of the %dms clip", t.GetTrackType(), covered, spanMs)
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
