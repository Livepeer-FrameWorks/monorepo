package relay

import (
	"os"
	"slices"
	"sync"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dtsh"
)

// processingInputHeaderSpans holds, per asset hash, the spans of the index
// MistServer last read or wrote through the relay for that processing input.
// A processing stream is a realtime feed whose stream info lists only the
// media it has played so far; the index is read from the source's header, so
// it holds the source's whole length.
var processingInputHeaderSpans sync.Map

// headerSpans are an index's spans in milliseconds: media over its audio and
// video tracks together, video over its video tracks alone (zero without
// video).
type headerSpans struct {
	media, video int64
}

// noteProcessingInputHeader records the media span of the index at path when
// it belongs to a processing input (kind upload).
func noteProcessingInputHeader(kind, assetHash, path string) {
	if kind != "upload" || assetHash == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	noteProcessingInputHeaderBytes(kind, assetHash, data)
}

// noteProcessingInputHeaderBytes records the media span of the index data
// when it belongs to a processing input (kind upload). An index that cannot
// be read or holds no audio or video span replaces nothing.
func noteProcessingInputHeaderBytes(kind, assetHash string, data []byte) {
	if kind != "upload" || assetHash == "" {
		return
	}
	spans, err := dtsh.TrackSpans(data)
	if err != nil {
		return
	}
	if media := spanMs(spans, "video", "audio"); media > 0 {
		processingInputHeaderSpans.Store(assetHash, headerSpans{media: media, video: spanMs(spans, "video")})
	}
}

// spanMs is the span from the earliest start to the latest end of an
// index's tracks of the given types.
func spanMs(spans []dtsh.TrackSpan, types ...string) int64 {
	var first, last int64
	found := false
	for _, s := range spans {
		if !slices.Contains(types, s.Type) || s.LastMs <= s.FirstMs {
			continue
		}
		if !found || s.FirstMs < first {
			first = s.FirstMs
		}
		if !found || s.LastMs > last {
			last = s.LastMs
		}
		found = true
	}
	if !found {
		return 0
	}
	return last - first
}

// ProcessingInputHeaderSpanMs returns the media span (audio and video
// together) of the index MistServer last read or wrote for assetHash's
// processing input.
func ProcessingInputHeaderSpanMs(assetHash string) (int64, bool) {
	spans, ok := processingInputHeader(assetHash)
	return spans.media, ok
}

// ProcessingInputHeaderVideoSpanMs returns the video span of the index
// MistServer last read or wrote for assetHash's processing input; ok is false
// when no index was recorded or it holds no video.
func ProcessingInputHeaderVideoSpanMs(assetHash string) (int64, bool) {
	spans, ok := processingInputHeader(assetHash)
	return spans.video, ok && spans.video > 0
}

func processingInputHeader(assetHash string) (headerSpans, bool) {
	v, ok := processingInputHeaderSpans.Load(assetHash)
	if !ok {
		return headerSpans{}, false
	}
	spans, ok := v.(headerSpans)
	return spans, ok
}

// ForgetProcessingInputHeader drops the index span recorded for assetHash's
// processing input.
func ForgetProcessingInputHeader(assetHash string) {
	processingInputHeaderSpans.Delete(assetHash)
}
