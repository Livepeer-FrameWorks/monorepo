package relay

import (
	"os"
	"sync"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dtsh"
)

// processingInputHeaderSpans holds, per asset hash, the spans of the index
// MistServer last read or wrote through the relay for that processing input.
// A processing stream is a realtime feed whose stream info lists only the
// media it has played so far; the index is read from the source's header, so
// it holds the source's whole length.
var processingInputHeaderSpans sync.Map

// headerSpans are an index's spans in milliseconds: video from the earliest
// video start to the latest video end (zero without video), and audio the
// span of its shortest audio track (zero without audio).
type headerSpans struct {
	video, audio int64
}

// noteProcessingInputHeader records the spans of the index at path when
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

// noteProcessingInputHeaderBytes records the spans of the index data when it
// belongs to a processing input (kind upload). An index that cannot be read
// or holds no audio or video span replaces nothing.
func noteProcessingInputHeaderBytes(kind, assetHash string, data []byte) {
	if kind != "upload" || assetHash == "" {
		return
	}
	spans, err := dtsh.TrackSpans(data)
	if err != nil {
		return
	}
	header := headerSpans{video: videoSpanMs(spans), audio: shortestAudioSpanMs(spans)}
	if header.video > 0 || header.audio > 0 {
		processingInputHeaderSpans.Store(assetHash, header)
	}
}

// shortestAudioSpanMs is the span of an index's shortest audio track.
func shortestAudioSpanMs(spans []dtsh.TrackSpan) int64 {
	var shortest int64
	for _, s := range spans {
		if s.Type != "audio" || s.LastMs <= s.FirstMs {
			continue
		}
		if span := s.LastMs - s.FirstMs; shortest == 0 || span < shortest {
			shortest = span
		}
	}
	return shortest
}

// videoSpanMs is the span from the earliest start to the latest end of an
// index's video tracks.
func videoSpanMs(spans []dtsh.TrackSpan) int64 {
	var first, last int64
	found := false
	for _, s := range spans {
		if s.Type != "video" || s.LastMs <= s.FirstMs {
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

// ProcessingInputHeaderSpanMs returns the span every recording of assetHash's
// processing input must cover, from the index MistServer last read or wrote
// for it: its video span, or for a source without video its shortest audio
// track's. A recording carries the source's video but not necessarily every
// audio track, so a longer audio track bounds nothing.
func ProcessingInputHeaderSpanMs(assetHash string) (int64, bool) {
	spans, ok := processingInputHeader(assetHash)
	if spans.video > 0 {
		return spans.video, ok
	}
	return spans.audio, ok && spans.audio > 0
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
