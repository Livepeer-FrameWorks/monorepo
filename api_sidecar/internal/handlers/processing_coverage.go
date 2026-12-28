package handlers

import (
	"fmt"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/sirupsen/logrus"
)

// processingResultRetryable is the ProcessingJobResult status for an attempt
// that failed in a way a fresh attempt can succeed at. Foghorn requeues the
// job within its retry budget and fails it once the budget is spent.
const processingResultRetryable = "retryable"

// recordingEndRetryable reports whether a RECORDING_END exit reason names a
// failure that a new attempt avoids (mist.IsRetryableExitReason): an ending
// caused by the node, such as a lost stream buffer (SHM_LOST) or a producer
// replaced after the recording header froze its track list
// (PROCESS_TRACKS_CHANGED), rather than by the media. This matches a recording
// output that ends without reporting its end, which is retryable as well.
func recordingEndRetryable(evt ProcessingRecordingEndEvent) bool {
	return mist.IsRetryableExitReason(evt.ExitReason)
}

// renditionStartToleranceMs is how far a rendition may start after its
// source: one key interval of the source, with this as the floor when the
// source reports none.
const renditionStartToleranceMs = 2000

// renditionCoverageError checks every recorded video rendition against the
// source video, by the span the recording wrote on each track: the derived
// renditions and the original tracks that retain a rung (every recorded
// original besides the reference, since masked originals are not recorded).
// A rendition that starts later than one source key interval after the
// source, or ends more than the rendition shortfall allowance before it, is
// missing media: publishing it as READY
// would serve a ladder whose rungs disagree about what the video holds.
// Only media tracks (dvrpolicy.IsMediaTrack) are judged or referenced: still
// images such as thumbnails, previews and cover art are not renditions. Tracks
// without a written span (a Mist that does not report one) are not judged.
//
// A job whose processes hide the source video from the recording still records
// the source audio, so the longest recorded original media track is the
// reference then; without one, renditions are not judged here.
func renditionCoverageError(tracks []*ipcpb.StreamTrack) error {
	written := func(t *ipcpb.StreamTrack) bool { return t.WrittenFirstMs != nil && t.WrittenLastMs != nil }
	span := func(t *ipcpb.StreamTrack) int64 { return t.GetWrittenLastMs() - t.GetWrittenFirstMs() }
	var source, original *ipcpb.StreamTrack
	for _, t := range tracks {
		if t.GetSourceTrack() != "" || !dvrpolicy.IsMediaTrack(t) || !written(t) {
			continue
		}
		if t.GetTrackType() == "video" && (source == nil || span(t) > span(source)) {
			source = t
		}
		if original == nil || span(t) > span(original) {
			original = t
		}
	}
	if source == nil {
		source = original
	}
	if source == nil {
		return nil
	}
	startTolerance := int64(renditionStartToleranceMs)
	if k := int64(source.GetKeyframeMsMax()); k > startTolerance {
		startTolerance = k
	}
	for _, t := range tracks {
		if t == source || t.GetTrackType() != "video" || !dvrpolicy.IsMediaTrack(t) || !written(t) {
			continue
		}
		if late := t.GetWrittenFirstMs() - source.GetWrittenFirstMs(); late > startTolerance {
			return fmt.Errorf("rendition %s starts %dms after the source (tolerance %dms)", t.GetTrackName(), late, startTolerance)
		}
		if early := source.GetWrittenLastMs() - t.GetWrittenLastMs(); early > maxRenditionSpanShortfallMs {
			return fmt.Errorf("rendition %s ends %dms before the source", t.GetTrackName(), early)
		}
	}
	return nil
}

// recordingDurationError rejects a recording shorter than the source by more
// than the rendition shortfall allowance. sourceDurationMs is the longer of
// what the processing stream played and the span the source's header bounds
// every recording by (processingSourceDurationMs); neither overstates what a
// full recording holds, so it never rejects one. Unknown durations (zero) are not judged.
func recordingDurationError(mediaDurationMs, sourceDurationMs int64) error {
	if mediaDurationMs <= 0 || sourceDurationMs <= 0 {
		return nil
	}
	if short := sourceDurationMs - mediaDurationMs; short > maxRenditionSpanShortfallMs {
		return fmt.Errorf("recording holds %dms of a %dms source", mediaDurationMs, sourceDurationMs)
	}
	return nil
}

// vodOutputError is the gate a processed VOD recording passes before it is
// published: every recorded rendition covers its source and the recording
// covers the source duration (recordingDurationError). inputOutputs are
// the readiness outputs, which describe the processing input.
func vodOutputError(recordingEnd ProcessingRecordingEndEvent, inputOutputs map[string]string, sourceDurationMs int64) error {
	err := renditionCoverageError(recordingEnd.FullTracks)
	if err == nil {
		err = recordingDurationError(recordingEnd.MediaDurationMs, sourceDurationMs)
	}
	if err != nil {
		return fmt.Errorf("rendition coverage: %w", err)
	}
	return outputMediaError(recordingEnd, inputOutputs)
}

// outputMediaError requires the recording to hold every media kind its input
// held. Uploaded sources can carry tracks of different lengths, so only
// presence is judged; the duration and rendition checks cover the length.
func outputMediaError(recordingEnd ProcessingRecordingEndEvent, inputOutputs map[string]string) error {
	if err := dvrpolicy.ChapterOutputCoverageError(recordingEnd.FullTracks,
		inputOutputs["video_codec"] != "", inputOutputs["audio_codec"] != "", 0, nil); err != nil {
		return fmt.Errorf("output validation failed: %w", err)
	}
	return nil
}

// clipOutputError is the gate a clip recording passes before it is published:
// the push consumed the whole staged cut, the output holds every media kind of
// the cut, and every written media track covers the clip span
// (dvrpolicy.ClipOutputSpanError). A cut shorter than the requested range (a
// live buffer that did not reach back that far) is a partial clip, not an
// error, so clipSpanMs is the cut's span. inputOutputs are the readiness
// outputs of the staged cut.
func clipOutputError(recordingEnd ProcessingRecordingEndEvent, inputOutputs map[string]string, clipSpanMs float64) error {
	if clipSpanMs > 0 && clipSpanMs-float64(recordingEnd.MediaDurationMs) > maxRenditionSpanShortfallMs {
		return fmt.Errorf("output duration %dms short of cut source %dms", recordingEnd.MediaDurationMs, int64(clipSpanMs))
	}
	if err := outputMediaError(recordingEnd, inputOutputs); err != nil {
		return err
	}
	if err := dvrpolicy.ClipOutputSpanError(recordingEnd.FullTracks, int64(clipSpanMs)); err != nil {
		return fmt.Errorf("output validation failed: %w", err)
	}
	return nil
}

// processingStreamStopTimeout bounds how long a retryable failure waits for
// its processing stream to shut down before reporting. A retry dispatched to
// this node reuses the stream name; reported early, it attaches to the old
// buffer while that buffer is still stopping and is killed with it.
const processingStreamStopTimeout = 30 * time.Second

// failedRecordingStatus is the ProcessingJobResult status for a recording that
// failed validation and whose processing stream cleanupFailedProcessing has
// already been told to stop. Every job kind that records through a processing
// stream (VOD, clip, chapter) reports a retryable exit reason as retryable, and
// reports it only once the stream has stopped.
func failedRecordingStatus(log *logrus.Entry, mistClient *mist.Client, streamName string, evt ProcessingRecordingEndEvent) string {
	if !recordingEndRetryable(evt) {
		return "failed"
	}
	if !waitProcessingStreamStopped(mistClient, streamName, processingStreamStopTimeout) {
		log.Warn("Processing stream still active after cleanup; the retry may attach to it")
	}
	return processingResultRetryable
}

// processingStreamPresence distinguishes a confirmed stop from a missing or
// invalid controller snapshot. Only null or map membership supplies evidence.
func processingStreamPresence(resp map[string]interface{}, streamName string) (known, active bool) {
	streams, known := activeStreamsFromResponse(resp)
	if !known {
		return false, false
	}
	entry, listed := streams[streamName]
	if !listed {
		return true, false
	}
	data, isObject := entry.(map[string]interface{})
	return true, !isObject || !processingStreamEntryStopped(data)
}

// processingStreamEntryStopped reports a listed stream whose generation has
// ended. Mist lists a stream in active_streams until its sessions' statistics
// expire, about 17 s after its processes exit. MistUtilNuke holds the state
// page at "shutting down" until it has killed the stream's inputs and users,
// and an input removes its state and PID pages when it exits, so an "Offline"
// state with no input or pull PID page means no process of the stream runs.
func processingStreamEntryStopped(data map[string]interface{}) bool {
	status, ok := streamAPIStatus(data["status"])
	if !ok || (status != 0 && status != 6) {
		return false
	}
	pids, listed := data["pid"]
	if !listed {
		return false
	}
	switch typed := pids.(type) {
	case nil:
		return true
	case []interface{}:
		return len(typed) == 0
	default:
		return false
	}
}

// waitProcessingStreamStopped polls Mist until the stream is no longer active
// or the timeout passes, and reports whether it stopped.
func waitProcessingStreamStopped(mistClient *mist.Client, streamName string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		resp, err := mistClient.GetActiveStreamsFiltered([]string{streamName})
		if known, active := processingStreamPresence(resp, streamName); err == nil && known && !active {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// writtenRecordingTracks drops tracks the recorder selected but never wrote.
// RECORDING_END lists the selection, so a rendition that never arrived would
// otherwise count as present in the completeness check and be published in
// the catalog. A Mist that reports no written spans at all is taken as is.
func writtenRecordingTracks(tracks []*ipcpb.StreamTrack) []*ipcpb.StreamTrack {
	written := func(t *ipcpb.StreamTrack) bool { return t.WrittenFirstMs != nil && t.WrittenLastMs != nil }
	reportsSpans := false
	for _, t := range tracks {
		if t != nil && written(t) {
			reportsSpans = true
			break
		}
	}
	if !reportsSpans {
		return tracks
	}
	out := make([]*ipcpb.StreamTrack, 0, len(tracks))
	for _, t := range tracks {
		if t != nil && written(t) {
			out = append(out, t)
		}
	}
	return out
}
