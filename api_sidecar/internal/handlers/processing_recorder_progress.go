package handlers

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// processingRecorderStallWindow is how long a processing recording may go
// without writing before its attempt fails as stalled.
const processingRecorderStallWindow = 3 * time.Minute

// processingRecorderProgress is one observation of a processing push's
// recording output: the position and bytes Mist's push status reports, and
// the output file's size on disk. pushSeen and fileSeen say which of the two
// this sample observed.
type processingRecorderProgress struct {
	mediaMs   int64
	bytes     uint64
	fileBytes int64
	pushSeen  bool
	fileSeen  bool
}

// sampleProcessingRecorderProgress measures the recording, not the processing
// stream's source: the source's lastms reaches the end while the buffer holds
// its feed for a recorder that is still writing. The push is matched by id,
// else by target.
func sampleProcessingRecorderProgress(client processingPushLister, streamName, targetURI string, pushID int, outputPath string) processingRecorderProgress {
	var progress processingRecorderProgress
	if pushes, err := client.PushList(); err == nil {
		for _, p := range pushes {
			if p.StreamName != streamName {
				continue
			}
			if (pushID > 0 && p.ID == pushID) || (pushID <= 0 && (p.TargetURI == targetURI || p.ActualURI == targetURI)) {
				status := mist.ParsePushProgress(p.Status)
				progress.mediaMs, progress.bytes, progress.pushSeen = status.MediaMs, status.Bytes, true
				break
			}
		}
	}
	if info, err := os.Stat(outputPath); err == nil {
		progress.fileBytes, progress.fileSeen = info.Size(), true
	}
	return progress
}

func recorderProgressFields(p processingRecorderProgress) logging.Fields {
	return logging.Fields{
		"recorder_media_ms": p.mediaMs,
		"recorder_bytes":    p.bytes,
		"output_bytes":      p.fileBytes,
	}
}

// recorderStallWatch tracks when a processing recording last advanced.
type recorderStallWatch struct {
	last        processingRecorderProgress
	lastAdvance time.Time
}

func newRecorderStallWatch(now time.Time) recorderStallWatch {
	return recorderStallWatch{lastAdvance: now}
}

// observe records a sample and returns the recording's latest known progress
// and how long it has gone without advancing. A part the sample could not
// observe (a failed push_list, the push not listed yet, no file yet) keeps its
// last known value, so a missed read neither counts as an advance on the next
// one nor resets the reported position.
func (w *recorderStallWatch) observe(now time.Time, p processingRecorderProgress) (processingRecorderProgress, time.Duration) {
	advanced := false
	if p.pushSeen {
		advanced = p.mediaMs > w.last.mediaMs || p.bytes > w.last.bytes
		w.last.mediaMs, w.last.bytes = p.mediaMs, p.bytes
	}
	if p.fileSeen {
		advanced = advanced || p.fileBytes > w.last.fileBytes
		w.last.fileBytes = p.fileBytes
	}
	if advanced {
		w.lastAdvance = now
	}
	return w.last, now.Sub(w.lastAdvance)
}

// renditionProgressWatch follows the local video renditions a processing
// stream's AV processes produce, from their per-second segment reports. A
// processing recording interleaves every selected track, so it writes nothing
// past the point its slowest rendition has produced: a recorder that does not
// advance while every rendition does is waiting on them, not stalled.
type renditionProgressWatch struct {
	rungs map[string]*renditionProgress
}

// renditionProgress is one rendition's output: the furthest media time it
// wrote, when that last advanced, and where and when it was first reported.
type renditionProgress struct {
	label       string
	firstSeen   time.Time
	firstSinkMs int64
	sinkMs      int64
	lastAdvance time.Time
	final       bool
}

// rate is the rendition's output in media milliseconds per wall-clock
// millisecond from its first report to its last advance: the pace it keeps
// while producing, which a pause the stall window still tolerates leaves as is.
func (r renditionProgress) rate() float64 {
	elapsed := r.lastAdvance.Sub(r.firstSeen).Milliseconds()
	if elapsed <= 0 {
		return 0
	}
	return float64(r.sinkMs-r.firstSinkMs) / float64(elapsed)
}

// observe records one segment report. Reports for audio and those that name
// no output codec or geometry yet (MistProcAV reports before its encoder opens)
// identify no rendition. A restarted process reports under the same rendition
// and counts as advancing only past what the rendition already wrote.
func (w *renditionProgressWatch) observe(now time.Time, evt ProcessAVSegmentCompleteEvent) {
	codec := strings.ToLower(evt.OutputCodec)
	if evt.TrackType != "video" || evt.OutputWidth <= 0 || evt.OutputHeight <= 0 || codec == "" || codec == "none" {
		return
	}
	label := fmt.Sprintf("%s %dx%d", evt.OutputCodec, evt.OutputWidth, evt.OutputHeight)
	if w.rungs == nil {
		w.rungs = map[string]*renditionProgress{}
	}
	r, ok := w.rungs[label]
	if !ok {
		w.rungs[label] = &renditionProgress{label: label, firstSeen: now, firstSinkMs: evt.SinkMs, sinkMs: evt.SinkMs, lastAdvance: now, final: evt.IsFinal}
		return
	}
	if evt.SinkMs > r.sinkMs {
		r.sinkMs = evt.SinkMs
		r.lastAdvance = now
	}
	r.final = r.final || evt.IsFinal
}

// slowest returns the unfinished rendition that went longest without
// advancing, and false when no unfinished rendition has reported.
func (w *renditionProgressWatch) slowest() (renditionProgress, bool) {
	var slowest *renditionProgress
	for _, r := range w.rungs {
		if r.final {
			continue
		}
		if slowest == nil || r.lastAdvance.Before(slowest.lastAdvance) || (r.lastAdvance.Equal(slowest.lastAdvance) && r.sinkMs < slowest.sinkMs) {
			slowest = r
		}
	}
	if slowest == nil {
		return renditionProgress{}, false
	}
	return *slowest, true
}

// behind returns the unfinished rendition with the least output, and false
// when no unfinished rendition has reported.
func (w *renditionProgressWatch) behind() (renditionProgress, bool) {
	var behind *renditionProgress
	for _, r := range w.rungs {
		if !r.final && (behind == nil || r.sinkMs < behind.sinkMs) {
			behind = r
		}
	}
	if behind == nil {
		return renditionProgress{}, false
	}
	return *behind, true
}

// describe names the rendition furthest behind and its output rate, for a
// stall's error.
func (w *renditionProgressWatch) describe() string {
	r, ok := w.behind()
	if !ok {
		return ""
	}
	return fmt.Sprintf("rendition %s wrote up to %dms at %.3fx real time", r.label, r.sinkMs, r.rate())
}

// processingStallVerdict decides what a processing attempt whose recorder went
// recorderStalledFor without advancing does next. A recorder within the stall
// window keeps going. Past it, a recording whose local renditions all still
// advance within the window is waiting on them and keeps going while the
// rendition furthest behind can still reach sourceEndMs by deadline at the
// rate it has kept; one that cannot returns tooSlow naming that projection.
// Otherwise the attempt has stalled.
func processingStallVerdict(now time.Time, recorderStalledFor time.Duration, renditions *renditionProgressWatch, sourceEndMs float64, deadline time.Time) (stalled bool, tooSlow error) {
	if recorderStalledFor < processingRecorderStallWindow {
		return false, nil
	}
	if slowest, ok := renditions.slowest(); ok && now.Sub(slowest.lastAdvance) < processingRecorderStallWindow {
		behind, _ := renditions.behind()
		remainingMs := sourceEndMs - float64(behind.sinkMs)
		if rate := behind.rate(); remainingMs > 0 && rate > 0 && now.Add(time.Duration(remainingMs/rate)*time.Millisecond).After(deadline) {
			return false, fmt.Errorf("local transcode cannot finish before the job deadline: %s, %.0fms of source left", renditions.describe(), remainingMs)
		}
		return false, nil
	}
	return true, nil
}
