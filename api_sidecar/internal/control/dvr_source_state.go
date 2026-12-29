package control

import (
	"context"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

const dvrSourceStateTimeout = 3 * time.Second

// Mist's active_streams "status" values (controller_statistics.cpp) that decide a source state.
const (
	mistStreamStatusOnline       = "Online"
	mistStreamStatusShuttingDown = "Shutting down"
	mistStreamStatusOffline      = "Offline"
)

// dvrSourceActiveStreamsReader is the Mist API read the source state is taken from.
type dvrSourceActiveStreamsReader interface {
	GetActiveStreamsFilteredContext(ctx context.Context, streams []string) (map[string]interface{}, error)
}

// mistDVRSourceState reads a recording's source stream from Mist's active_streams when its
// stop is reported. Mist's buffer ends its recordings when it shuts down, so by the time a
// writer that ended with its source is reported, the buffer already reads shutting down or
// the stream is gone from the list.
func mistDVRSourceState(client dvrSourceActiveStreamsReader) func(streamName string) ipcpb.DVRSourceState {
	return func(streamName string) ipcpb.DVRSourceState {
		if streamName == "" {
			return ipcpb.DVRSourceState_DVR_SOURCE_STATE_UNSPECIFIED
		}
		ctx, cancel := context.WithTimeout(context.Background(), dvrSourceStateTimeout)
		defer cancel()
		response, err := client.GetActiveStreamsFilteredContext(ctx, []string{streamName})
		if err != nil {
			return ipcpb.DVRSourceState_DVR_SOURCE_STATE_UNSPECIFIED
		}
		return classifyDVRSourceState(response, streamName)
	}
}

// dvrSourceMedia is whether a recording's source holds media the recording reads.
type dvrSourceMedia int

const (
	// dvrSourceMediaUnknown: Mist's answer does not say: the API call failed, the buffer is
	// still initializing, booting or waiting for data, or the answer lacks the stream's state.
	dvrSourceMediaUnknown dvrSourceMedia = iota
	// dvrSourceMediaPresent: the buffer is online and holds a source audio or video track.
	dvrSourceMediaPresent
	// dvrSourceMediaPaused: the buffer is online but holds no source audio or video track.
	// Mist erases a publisher's tracks once they go unfed for its input timeout while the
	// publisher's connection, and any metadata or derived track, keeps the buffer up.
	dvrSourceMediaPaused
	// dvrSourceMediaEnded: Mist reports the source ended: its buffer is shutting down or
	// offline, or no active stream is listed for it.
	dvrSourceMediaEnded
)

// mistDVRSourceMedia reads whether a recording's source stream holds source media.
func mistDVRSourceMedia(client dvrSourceActiveStreamsReader) func(streamName string) dvrSourceMedia {
	return func(streamName string) dvrSourceMedia {
		if streamName == "" {
			return dvrSourceMediaUnknown
		}
		ctx, cancel := context.WithTimeout(context.Background(), dvrSourceStateTimeout)
		defer cancel()
		response, err := client.GetActiveStreamsFilteredContext(ctx, []string{streamName})
		if err != nil {
			return dvrSourceMediaUnknown
		}
		return classifyDVRSourceMedia(response, streamName)
	}
}

// classifyDVRSourceMedia reads an online buffer's track health; a source Mist reports ended is
// dvrSourceMediaEnded. The recording selects
// audio=source and video=source: tracks Mist lists without a "source" field (derived
// process outputs carry one), with video geometry or audio parameters. Thumbnail JPEG
// tracks are not linked as derived tracks and are never recorded, so they do not count.
func classifyDVRSourceMedia(response map[string]interface{}, streamName string) dvrSourceMedia {
	switch classifyDVRSourceState(response, streamName) {
	case ipcpb.DVRSourceState_DVR_SOURCE_STATE_LIVE:
	case ipcpb.DVRSourceState_DVR_SOURCE_STATE_ENDED:
		return dvrSourceMediaEnded
	default:
		return dvrSourceMediaUnknown
	}
	streams, ok := response["active_streams"].(map[string]interface{})
	if !ok {
		return dvrSourceMediaUnknown
	}
	info, ok := streams[streamName].(map[string]interface{})
	if !ok {
		return dvrSourceMediaUnknown
	}
	health, ok := info["health"].(map[string]interface{})
	if !ok {
		return dvrSourceMediaUnknown
	}
	// Mist writes "tracks" as null when the buffer holds no valid track.
	tracks, listed := health["tracks"].([]interface{})
	if !listed {
		return dvrSourceMediaPaused
	}
	for _, raw := range tracks {
		ident, isName := raw.(string)
		if !isName {
			continue
		}
		track, isTrack := health[ident].(map[string]interface{})
		if !isTrack {
			continue
		}
		if _, derived := track["source"]; derived {
			continue
		}
		if codec, hasCodec := track["codec"].(string); hasCodec && codec == "JPEG" {
			continue
		}
		_, video := track["width"]
		_, audio := track["channels"]
		if video || audio {
			return dvrSourceMediaPresent
		}
	}
	return dvrSourceMediaPaused
}

// classifyDVRSourceState maps Mist's active_streams answer for one stream to the source state.
// Mist answers null when no active stream matched, so a present but empty answer means the
// stream is not active. Only Mist's definitive states decide: an online buffer is LIVE; a
// buffer that is shutting down or offline, or no active stream, is ENDED. A buffer that is
// still initializing, booting or waiting for data, and an answer without the stream's status,
// are UNSPECIFIED.
func classifyDVRSourceState(response map[string]interface{}, streamName string) ipcpb.DVRSourceState {
	raw, ok := response["active_streams"]
	if !ok {
		return ipcpb.DVRSourceState_DVR_SOURCE_STATE_UNSPECIFIED
	}
	if raw == nil {
		return ipcpb.DVRSourceState_DVR_SOURCE_STATE_ENDED
	}
	streams, ok := raw.(map[string]interface{})
	if !ok {
		return ipcpb.DVRSourceState_DVR_SOURCE_STATE_UNSPECIFIED
	}
	entry, listed := streams[streamName]
	if !listed {
		return ipcpb.DVRSourceState_DVR_SOURCE_STATE_ENDED
	}
	info, ok := entry.(map[string]interface{})
	if !ok {
		return ipcpb.DVRSourceState_DVR_SOURCE_STATE_UNSPECIFIED
	}
	status, ok := info["status"].(string)
	if !ok {
		return ipcpb.DVRSourceState_DVR_SOURCE_STATE_UNSPECIFIED
	}
	switch status {
	case mistStreamStatusOnline:
		return ipcpb.DVRSourceState_DVR_SOURCE_STATE_LIVE
	case mistStreamStatusShuttingDown, mistStreamStatusOffline:
		return ipcpb.DVRSourceState_DVR_SOURCE_STATE_ENDED
	default:
		return ipcpb.DVRSourceState_DVR_SOURCE_STATE_UNSPECIFIED
	}
}
