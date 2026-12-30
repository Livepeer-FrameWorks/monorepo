package mist

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
	"github.com/google/uuid"
)

// TriggerType represents the type of MistServer trigger
type TriggerType string

// PublisherResponseTimeout is Helmsman's useful response ceiling inside a
// five-second Mist HTTP delivery, leaving time to persist and return its answer.
const PublisherResponseTimeout = 4 * time.Second

const (
	TriggerPushRewrite      TriggerType = "PUSH_REWRITE"
	TriggerPlayRewrite      TriggerType = "PLAY_REWRITE"
	TriggerStreamSource     TriggerType = "STREAM_SOURCE"
	TriggerPushOutStart     TriggerType = "PUSH_OUT_START"
	TriggerPushEnd          TriggerType = "PUSH_END"
	TriggerPushInputClose   TriggerType = "PUSH_INPUT_CLOSE"
	TriggerStreamBuffer     TriggerType = "STREAM_BUFFER"
	TriggerStreamEnd        TriggerType = "STREAM_END"
	TriggerUserNew          TriggerType = "USER_NEW"
	TriggerUserEnd          TriggerType = "USER_END"
	TriggerLiveTrackList    TriggerType = "LIVE_TRACK_LIST"
	TriggerRecordingEnd     TriggerType = "RECORDING_END"
	TriggerRecordingSegment TriggerType = "RECORDING_SEGMENT"
	// Processing billing triggers (from MistProcLivepeer and MistProcAV)
	TriggerLivepeerSegmentComplete  TriggerType = "LIVEPEER_SEGMENT_COMPLETE"
	TriggerProcessAVSegmentComplete TriggerType = "PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE"
	// Dynamic process configuration trigger (blocking)
	TriggerStreamProcess TriggerType = "STREAM_PROCESS"
	// Thumbnail asset triggers (from process_thumbs)
	TriggerThumbnailUpdated TriggerType = "THUMBNAIL_UPDATED"
	// Polled-from-Helmsman trigger types.
	TriggerStreamLifecycle TriggerType = "STREAM_LIFECYCLE_UPDATE"
	TriggerClientLifecycle TriggerType = "CLIENT_LIFECYCLE_UPDATE"
	TriggerNodeLifecycle   TriggerType = "NODE_LIFECYCLE_UPDATE"
	// Sanitized, target-ID-correlated final restream lifecycle fact. It is
	// produced by Helmsman after consuming a raw PUSH_END locally.
	TriggerRestreamStatus      TriggerType = "RESTREAM_STATUS"
	TriggerRestreamStatusFinal TriggerType = "RESTREAM_STATUS_FINAL"
	// Helmsman's report that it answered a forwarded PUSH_REWRITE execution to
	// Mist without an accept, so Foghorn must end whatever that execution minted.
	TriggerIngestAdmissionAbandoned TriggerType = "INGEST_ADMISSION_ABANDONED"
)

var durableTriggerTypes = map[TriggerType]struct{}{
	TriggerUserEnd:                  {},
	TriggerStreamEnd:                {},
	TriggerPushEnd:                  {},
	TriggerPushInputClose:           {},
	TriggerRecordingEnd:             {},
	TriggerRecordingSegment:         {},
	TriggerLivepeerSegmentComplete:  {},
	TriggerProcessAVSegmentComplete: {},
	TriggerRestreamStatusFinal:      {},
	TriggerIngestAdmissionAbandoned: {},
}

// IsDurableTriggerType reports whether Helmsman must persist this trigger
// locally and Foghorn must return a MistTriggerAck for it.
func IsDurableTriggerType(triggerType string) bool {
	_, ok := durableTriggerTypes[TriggerType(triggerType)]
	return ok
}

// CleanExitReasonPrefix is the namespace Mist gives every clean machine exit
// reason (mRExitReason). lib/defines.h enumerates CLEAN_EOF,
// CLEAN_INTENDED_STOP, CLEAN_REMOTE_CLOSE, etc.; any reason without this prefix
// (UNKNOWN, WRITE_FAILURE, SEGFAULT, ...) is a failure. The prefix is Mist's
// own allowlist contract, so a future CLEAN_* reason is clean by construction.
const CleanExitReasonPrefix = "CLEAN_"

// ExitReasonProcessTracksChanged is the exit reason a processing recording
// ends with when a process output track appears after its header was written
// (a producer replaced mid-job). The recording is unfinishable; a new attempt
// is not.
const ExitReasonProcessTracksChanged = "PROCESS_TRACKS_CHANGED"

// IsCleanExitReason reports whether a Mist machine exit reason indicates the
// output finished cleanly. It is the authority for output success; byte and
// duration counts are only sanity checks.
func IsCleanExitReason(reason string) bool {
	return strings.HasPrefix(strings.TrimSpace(reason), CleanExitReasonPrefix)
}

// deterministicExitReasons are the abnormal machine exit reasons (lib/defines.h
// ER_*) that Mist logs for a property of the input or of the job's settings,
// so a fresh attempt on the same input ends the same way:
//   - FORMAT_SPECIFIC: the container is malformed or uses an unsupported layout.
//   - UNSUPPORTED: the requested operation or codec is not supported.
//   - READ_START_FAILURE: the input could not be opened or its header read.
//   - PROCESS_SPECIFIC: a process (encoder) rejected the media.
//   - TRIGGER: a trigger handler refused the session or push.
//   - UNAUTHORISED: the session or push is not allowed.
var deterministicExitReasons = map[string]struct{}{
	"FORMAT_SPECIFIC":    {},
	"UNSUPPORTED":        {},
	"READ_START_FAILURE": {},
	"PROCESS_SPECIFIC":   {},
	"TRIGGER":            {},
	"UNAUTHORISED":       {},
}

// IsRetryableExitReason reports whether an abnormal Mist machine exit reason
// can be avoided by a fresh attempt. Every non-clean reason outside
// deterministicExitReasons is: SHM_LOST (the stream buffer or its data pages
// went away), WRITE_FAILURE, EXEC_FAILURE, OUT_OF_MEMORY, INTERNAL_ERROR, the
// crash signals (SEGFAULT, SIGABRT, SIGBUS, SIGFPE, SIGILL, SIGTRAP),
// PROCESS_TRACKS_CHANGED and TRACK_CUT_SHORT (a processing recording whose
// rendition process stopped before its source ended) end on the node's state,
// not on the media. SOURCE_STALLED (the source stopped sending before its end,
// as in a storage outage) ends on the source's availability, and DEVICE_BUSY (a
// hardware encoder without room for the process) on the device's current load.
//
// UNKNOWN, an empty reason and any reason this list does not name are
// retryable too. Mist uses UNKNOWN both as the default for an exit that never
// logged a reason and for most connection and stream-availability failures,
// and a crashed output that sends no reason at all is already retried; the
// caller's retry budget bounds a deterministic failure hidden among them. A
// clean reason is not a failure and is never retryable.
func IsRetryableExitReason(reason string) bool {
	reason = strings.TrimSpace(reason)
	if strings.HasPrefix(reason, CleanExitReasonPrefix) {
		return false
	}
	_, deterministic := deterministicExitReasons[reason]
	return !deterministic
}

// IsPlaybackViewerConnector reports whether a Mist connector represents an
// actual viewer session: one of its connector names serves only viewer
// formats of the registry, or is a push-only or ingest connector reading the
// stream outside INPUT:/OUTPUT: (refused later by admission). JPG serves a
// viewer format (mjpg) and a preview (jpg), so only its request path decides.
func IsPlaybackViewerConnector(connector string) bool {
	connector = strings.TrimSpace(connector)
	if connector == "" {
		return false
	}

	parts := strings.Split(connector, ",")
	for _, part := range parts {
		if strings.EqualFold(strings.TrimSpace(part), "info_json") {
			return false
		}
	}

	for _, part := range parts {
		part = strings.TrimSpace(part)
		lower := strings.ToLower(part)
		if part == "" || strings.HasPrefix(lower, "input:") || strings.HasPrefix(lower, "output:") {
			continue
		}
		for _, name := range nonPlaybackConnectors {
			if strings.EqualFold(part, name) {
				return true
			}
		}
		formats := connectorFormats(part)
		viewer := len(formats) > 0
		for _, f := range formats {
			viewer = viewer && isViewerFormat(f)
		}
		if viewer {
			return true
		}
	}

	return false
}

// PlayRewriteDecidesPlayback reports whether PLAY_REWRITE is the only trigger
// that can refuse a play of this connector. Mist counts every DTSC play, and
// up to 4c96dd439 every SRT play on the TSSRT protocol port, as an output
// session, and USER_NEW runs only for viewer sessions, so the stream's
// playback policy has to be applied when the play is resolved. A Mist that
// counts the SRT play as a viewer session runs USER_NEW for it as well, which
// applies the same policy to the same credential.
func PlayRewriteDecidesPlayback(connector string) bool {
	connector = strings.TrimSpace(connector)
	return strings.EqualFold(connector, "DTSC") || strings.EqualFold(connector, "TSSRT")
}

// IsPlaybackViewerRequest filters Mist viewer/session triggers down to actual playback media.
func IsPlaybackViewerRequest(connector, requestURL string) bool {
	playbackConnector := IsPlaybackViewerConnector(connector)
	paths := requestPathCandidates(requestURL)
	if len(paths) == 0 {
		return playbackConnector
	}
	// Query strings, hostnames and stream-name substrings cannot turn a media
	// session into an asset and bypass USER_NEW authentication/admission.
	base := strings.ToLower(path.Base(paths[0]))
	metadataJSON := strings.HasPrefix(base, "json_") && (strings.HasSuffix(base, ".js") || strings.HasSuffix(base, ".json"))
	if metadataJSON && (!playbackConnector || strings.EqualFold(strings.TrimSpace(connector), "Raw/WS")) {
		return false
	}
	if playbackConnector {
		return true
	}
	if isNonPlaybackAssetConnector(connector) {
		return false
	}
	for _, candidate := range paths {
		for _, f := range FormatsForRequestPath(candidate) {
			if isViewerFormat(f) {
				return true
			}
		}
	}
	return false
}

// IsPlaybackViewerDisconnect reports whether a USER_END ends a viewer. It carries no request URL to
// tell motion JPEG from a still by, but Mist opens no session for a still, so a JPG session is a
// motion JPEG viewer's.
func IsPlaybackViewerDisconnect(connector string) bool {
	if IsPlaybackViewerRequest(connector, "") {
		return true
	}
	for part := range strings.SplitSeq(connector, ",") {
		if strings.EqualFold(strings.TrimSpace(part), "JPG") {
			return true
		}
	}
	return false
}

// isViewerFormat reports whether a session playing a format is a viewer. The
// player page and a still JPG snapshot are not: the page is answered by the
// HTTP connector, and a snapshot is a preview PLAY_REWRITE already checks.
func isViewerFormat(f Format) bool {
	return f.Kind != KindPage && f.ID != FormatJPG
}

// ProcessingReadSessionPrefix begins the Mist session token (tkn) a processing job reads its source
// under. Mist bundles the read's connections under that token and repeats it as USER_END's first
// field, so the end of a processing read is told apart from a viewer's without remembered state.
const ProcessingReadSessionPrefix = "fwproc-"

// IsProcessingReadDisconnect reports whether a USER_END ends a processing read rather than a
// viewer session. USER_END carries the session token as SessionIdentifier when Mist also reports
// a session ID, and as SessionId when it does not.
func IsProcessingReadDisconnect(disconnect *ipcpb.ViewerDisconnectTrigger) bool {
	return strings.HasPrefix(disconnect.GetSessionIdentifier(), ProcessingReadSessionPrefix) ||
		strings.HasPrefix(disconnect.GetSessionId(), ProcessingReadSessionPrefix)
}

// isNonPlaybackAssetConnector reports connectors that serve stream previews,
// never media: their requests are not viewers whatever path they carry.
func isNonPlaybackAssetConnector(connector string) bool {
	for part := range strings.SplitSeq(connector, ",") {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "thumbvtt", "png", "spritesheet", "sprite":
			return true
		}
	}
	return false
}

// ParseTriggerToProtobuf parses raw MistServer trigger payload and returns a protobuf MistTrigger
func ParseTriggerToProtobuf(triggerType TriggerType, rawPayload []byte, nodeID string, logger logging.Logger) (*ipcpb.MistTrigger, error) {
	return ParseTriggerToProtobufWithHeaders(triggerType, rawPayload, nil, nodeID, logger)
}

// userNewOriginFields is the USER_NEW line count of a Mist build that reports
// the viewer's Origin and Referer (lines 8 and 9).
const userNewOriginFields = 9

// userNewUserAgentFields is the USER_NEW field count, including the empty
// field after Mist's terminating newline, of a build that also reports the
// viewer's User-Agent on line 10.
const userNewUserAgentFields = 11

// playRewriteViewerFields is the PLAY_REWRITE line count of a Mist build that
// reports the viewer's Origin, Referer (lines 5 and 6) and session token (line 7).
const playRewriteViewerFields = 7

// playRewriteUserAgentFields is the PLAY_REWRITE field count, including the
// empty field after Mist's terminating newline, of a build that also reports
// the viewer's User-Agent on line 8.
const playRewriteUserAgentFields = 9

// TriggerFields splits a trigger payload into its newline-separated fields,
// keeping empty ones. Mist joins fields with newlines, so a payload ending in
// a newline has an empty last field (PUSH_END with no push status); trimming
// the payload would drop that field and the trigger would look truncated.
// Triggers Mist terminates with a newline (USER_NEW) get one extra empty field.
func TriggerFields(rawPayload []byte) []string {
	payload := strings.ReplaceAll(string(rawPayload), "\r\n", "\n")
	payload = strings.ReplaceAll(payload, "\r", "\n")
	if payload == "" {
		return nil
	}
	return strings.Split(payload, "\n")
}

// ParseTriggerToProtobufWithHeaders parses a trigger and captures Mist's retry-stable identity headers.
func ParseTriggerToProtobufWithHeaders(triggerType TriggerType, rawPayload []byte, headers http.Header, nodeID string, logger logging.Logger) (*ipcpb.MistTrigger, error) {
	params := TriggerFields(rawPayload)

	mistTrigger := &ipcpb.MistTrigger{
		TriggerType: string(triggerType),
		NodeId:      nodeID,
		Timestamp:   time.Now().UnixMilli(),
		Blocking:    triggerType.IsBlocking(),
		RequestId:   uuid.NewString(),
	}
	if headers != nil {
		mistTrigger.TriggerUuid = strings.TrimSpace(headers.Get("X-Trigger-UUID"))
		if rawMillis := strings.TrimSpace(headers.Get("X-Trigger-UnixMillis")); rawMillis != "" {
			if millis, err := strconv.ParseInt(rawMillis, 10, 64); err == nil {
				mistTrigger.TriggerUnixMillis = millis
			}
		}
	}

	switch triggerType {
	case TriggerPushRewrite:
		if len(params) < 3 {
			return nil, fmt.Errorf("PUSH_REWRITE requires 3 parameters, got %d", len(params))
		}
		pushRewrite := &ipcpb.PushRewriteTrigger{
			PushUrl:    params[0],
			Hostname:   params[1],
			StreamName: params[2],
		}
		// The 4th line is Mist's own connector name (capa["name"]); older Mist
		// releases send three lines and leave it empty. It is bounded here so a
		// forged oversized line cannot reach admission as a protocol claim.
		if len(params) >= 4 {
			connector := strings.TrimSpace(params[3])
			if len(connector) > 64 || strings.IndexFunc(connector, unicode.IsControl) >= 0 {
				return nil, errors.New("PUSH_REWRITE contains an invalid connector name")
			}
			pushRewrite.ObservedConnector = connector
		}
		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_PushRewrite{PushRewrite: pushRewrite}

	case TriggerPlayRewrite:
		if len(params) < 4 {
			return nil, fmt.Errorf("PLAY_REWRITE requires at least 4 parameters, got %d", len(params))
		}
		// Map to ViewerResolveTrigger (viewer-side resolve)
		// PLAY_REWRITE params: stream_name, ip, connector, request_url, and
		// from builds that report them origin, referer, session token and
		// User-Agent.
		trigger := &ipcpb.ViewerResolveTrigger{
			RequestedStream: params[0],
			ViewerHost:      canonicalViewerHost(params[1]),
			OutputType:      params[2],
			RequestUrl:      params[3],
		}
		// Mist writes all three lines, often empty, so a request without
		// headers still reports them; a four-line payload reports none.
		if len(params) >= playRewriteViewerFields {
			origin, referer := params[4], params[5]
			trigger.Origin, trigger.Referer = &origin, &referer
			trigger.ViewerToken = params[6]
		}
		// Line 8 is the viewer request's User-Agent from builds that report
		// it. The payload ends in a newline, so such a build yields 9 fields;
		// the 8th field of an older build is that empty terminator.
		if len(params) >= playRewriteUserAgentFields {
			userAgent := ViewerUserAgent(params[7])
			trigger.UserAgent = &userAgent
		}
		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_PlayRewrite{
			PlayRewrite: trigger,
		}

	case TriggerStreamSource:
		if len(params) < 1 {
			return nil, fmt.Errorf("STREAM_SOURCE requires at least 1 parameter, got %d", len(params))
		}
		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_StreamSource{
			StreamSource: &ipcpb.StreamSourceTrigger{
				StreamName: params[0],
			},
		}

	case TriggerStreamProcess:
		if len(params) < 1 {
			return nil, fmt.Errorf("STREAM_PROCESS requires at least 1 parameter, got %d", len(params))
		}
		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_StreamProcess{
			StreamProcess: &ipcpb.StreamProcessTrigger{
				StreamName: params[0],
			},
		}

	case TriggerPushOutStart:
		if len(params) < 2 {
			return nil, fmt.Errorf("PUSH_OUT_START requires 2 parameters, got %d", len(params))
		}
		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_PushOutStart{
			PushOutStart: &ipcpb.PushOutStartTrigger{
				StreamName: params[0],
				PushTarget: params[1],
			},
		}

	case TriggerPushEnd:
		if len(params) < 6 {
			return nil, fmt.Errorf("PUSH_END requires 6 parameters, got %d", len(params))
		}
		trigger := &ipcpb.PushEndTrigger{
			StreamName:      params[1],
			TargetUriBefore: params[2],
			TargetUriAfter:  params[3],
			LogMessages:     params[4],
			PushStatus:      params[5],
		}
		if pushID, err := strconv.ParseInt(params[0], 10, 64); err == nil {
			trigger.PushId = pushID
		}
		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_PushEnd{
			PushEnd: trigger,
		}

	case TriggerPushInputClose:
		// PUSH_INPUT_CLOSE payload (MistServer
		// src/controller/controller_capabilities.cpp:457):
		// stream_name, remote_host, binary_name, pid,
		// machine_reason, human_reason, tracks_json.
		if len(params) < 7 {
			return nil, fmt.Errorf("PUSH_INPUT_CLOSE requires 7 parameters, got %d", len(params))
		}
		trigger := &ipcpb.PushInputCloseTrigger{
			StreamName:    params[0],
			RemoteHost:    params[1],
			BinaryName:    params[2],
			MachineReason: params[4],
			HumanReason:   params[5],
			TracksJson:    params[6],
		}
		if pid, err := strconv.ParseInt(params[3], 10, 64); err == nil {
			trigger.Pid = pid
		}
		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_PushInputClose{
			PushInputClose: trigger,
		}

	case TriggerUserNew:
		if len(params) < 6 {
			return nil, fmt.Errorf("USER_NEW requires 6 parameters, got %d", len(params))
		}
		viewer := &ipcpb.ViewerConnectTrigger{
			StreamName:  params[0],
			Host:        canonicalViewerHost(params[1]),
			ViewerToken: params[2],
			Connector:   params[3],
			RequestUrl:  params[4],
			SessionId:   params[5],
		}
		// Lines 8 and 9 are the viewer request's Origin and Referer. Mist always
		// writes both, often empty, so a request without headers still has them.
		if len(params) >= userNewOriginFields {
			origin, referer := params[7], params[8]
			viewer.Origin, viewer.Referer = &origin, &referer
		}
		// Line 10 is the viewer request's User-Agent from builds that report
		// it. The payload ends in a newline, so such a build yields 11 fields;
		// the 10th field of an older build is that empty terminator.
		if len(params) >= userNewUserAgentFields {
			userAgent := ViewerUserAgent(params[9])
			viewer.UserAgent = &userAgent
		}
		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_ViewerConnect{ViewerConnect: viewer}

	case TriggerUserEnd:
		if len(params) < 8 {
			return nil, fmt.Errorf("USER_END requires 8 parameters, got %d", len(params))
		}
		sessionID := params[0]
		if len(params) > 11 && params[11] != "" {
			sessionID = params[11]
		}
		trigger := &ipcpb.ViewerDisconnectTrigger{
			SessionId:  sessionID,
			StreamName: params[1],
			Connector:  params[2],
			Host:       canonicalViewerHost(params[3]),
		}
		if params[0] != "" && params[0] != sessionID {
			trigger.SessionIdentifier = &params[0]
		}

		if duration, err := strconv.ParseInt(params[4], 10, 64); err == nil {
			trigger.Duration = duration
		}
		if upBytes, err := strconv.ParseInt(params[5], 10, 64); err == nil {
			trigger.UpBytes = upBytes
		}
		if downBytes, err := strconv.ParseInt(params[6], 10, 64); err == nil {
			trigger.DownBytes = downBytes
		}
		if len(params) > 7 {
			trigger.Tags = params[7]
		}
		// MistServer src/session.cpp emits parallel comma-separated
		// name and seconds arrays after `tags` for sessions that
		// touched multiple streams/connectors/hosts. params[1..3]
		// already carry the joined name list (verbatim from
		// streamSummary/connectorSummary/hostSummary); params[8..10]
		// carry the matching seconds-per-element. Pair them up so
		// downstream can do per-element attribution. If lengths
		// don't agree we drop the breakdown rather than mis-pair.
		if len(params) > 8 && params[8] != "" {
			trigger.HostTimes = pairSessionShares(params[3], params[8])
		}
		if len(params) > 9 && params[9] != "" {
			trigger.ConnectorTimes = pairSessionShares(params[2], params[9])
		}
		if len(params) > 10 && params[10] != "" {
			trigger.StreamTimes = pairSessionShares(params[1], params[10])
		}
		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_ViewerDisconnect{
			ViewerDisconnect: trigger,
		}

	case TriggerStreamBuffer:
		if len(params) < 2 {
			return nil, fmt.Errorf("STREAM_BUFFER requires at least 2 parameters, got %d", len(params))
		}
		trigger := &ipcpb.StreamBufferTrigger{
			StreamName:  params[0],
			BufferState: params[1],
		}

		// Parse JSON health data if present (params[2])
		// Mist sends: {"health": {buffer, jitter, issues, maxkeepaway, tracks[], video_..., audio_...}}
		if len(params) > 2 && params[2] != "" {
			var healthValue any
			if err := json.Unmarshal([]byte(params[2]), &healthValue); err != nil {
				logger.WithFields(logging.Fields{
					"error": err.Error(),
					"json":  params[2],
				}).Warn("Failed to parse STREAM_BUFFER health JSON")
			} else if healthData, ok := healthValue.(map[string]any); ok {
				// Check if wrapped in "health" key (Mist sends {"health": {...}})
				if health, ok := healthData["health"].(map[string]any); ok {
					healthData = health
				}

				// Extract top-level summary fields from health wrapper
				if buffer, ok := healthData["buffer"].(float64); ok {
					bufferMs := int32(buffer)
					trigger.StreamBufferMs = &bufferMs
				}
				if jitter, ok := healthData["jitter"].(float64); ok {
					jitterMs := int32(jitter)
					trigger.StreamJitterMs = &jitterMs
				}
				if issues, ok := healthData["issues"].(string); ok && issues != "" {
					trigger.MistIssues = &issues
				}
				if maxKeepaway, ok := healthData["maxkeepaway"].(float64); ok {
					maxKeepawayMs := int32(maxKeepaway)
					trigger.MaxKeepawayMs = &maxKeepawayMs
				}

				// Parse per-track data (entries with "codec" field)
				trigger.Tracks = parseTracksFromJSON(healthData)
			} else {
				logger.WithFields(logging.Fields{
					"json_type": fmt.Sprintf("%T", healthValue),
				}).Debug("Ignoring non-object STREAM_BUFFER health JSON")
			}
		}

		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_StreamBuffer{
			StreamBuffer: trigger,
		}

	case TriggerStreamEnd:
		if len(params) < 1 {
			return nil, fmt.Errorf("STREAM_END requires at least 1 parameter, got %d", len(params))
		}
		trigger := &ipcpb.StreamEndTrigger{
			StreamName: params[0],
		}

		if len(params) >= 7 {
			if downloadedBytes, err := strconv.ParseInt(params[1], 10, 64); err == nil {
				trigger.DownloadedBytes = &downloadedBytes
			}
			if uploadedBytes, err := strconv.ParseInt(params[2], 10, 64); err == nil {
				trigger.UploadedBytes = &uploadedBytes
			}
			if totalViewers, err := strconv.ParseInt(params[3], 10, 64); err == nil {
				trigger.TotalViewers = &totalViewers
			}
			if totalInputs, err := strconv.ParseInt(params[4], 10, 64); err == nil {
				trigger.TotalInputs = &totalInputs
			}
			if totalOutputs, err := strconv.ParseInt(params[5], 10, 64); err == nil {
				trigger.TotalOutputs = &totalOutputs
			}
			if viewerSeconds, err := strconv.ParseInt(params[6], 10, 64); err == nil {
				trigger.ViewerSeconds = &viewerSeconds
			}
		}
		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_StreamEnd{
			StreamEnd: trigger,
		}

	case TriggerLiveTrackList:
		if len(params) < 2 {
			return nil, fmt.Errorf("LIVE_TRACK_LIST requires 2 parameters, got %d", len(params))
		}
		trigger := &ipcpb.StreamTrackListTrigger{
			StreamName: params[0],
		}

		// Parse JSON track list if present (params[1])
		if len(params) > 1 && params[1] != "" {
			var tracksData map[string]any
			if err := json.Unmarshal([]byte(params[1]), &tracksData); err != nil {
				logger.WithFields(logging.Fields{
					"error": err.Error(),
					"json":  params[1],
				}).Warn("Failed to parse LIVE_TRACK_LIST JSON")
			} else {
				trigger.Tracks = parseTracksFromJSON(tracksData)
			}
		}

		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_TrackList{
			TrackList: trigger,
		}

	case TriggerRecordingEnd:
		if len(params) < 13 {
			return nil, fmt.Errorf("RECORDING_END requires 13 parameters including track summary, got %d", len(params))
		}
		trigger := &ipcpb.RecordingCompleteTrigger{
			StreamName:     params[0],
			FilePath:       params[1],
			OutputProtocol: params[2],
		}

		if bytesWritten, err := strconv.ParseInt(params[3], 10, 64); err == nil {
			trigger.BytesWritten = bytesWritten
		}
		if secondsWriting, err := strconv.ParseInt(params[4], 10, 64); err == nil {
			trigger.SecondsWriting = secondsWriting
		}
		if timeStarted, err := strconv.ParseInt(params[5], 10, 64); err == nil {
			trigger.TimeStarted = timeStarted
		}
		if timeEnded, err := strconv.ParseInt(params[6], 10, 64); err == nil {
			trigger.TimeEnded = timeEnded
		}
		if len(params) > 7 {
			if mediaDurationMs, err := strconv.ParseInt(params[7], 10, 64); err == nil {
				trigger.MediaDurationMs = mediaDurationMs
			}
		}
		// params[8]=firstPacketTime, [9]=lastPacketTime, [10]=machine exit
		// reason (mRExitReason), [11]=human exit reason. The machine reason is
		// the authority for output success (CLEAN_* = clean).
		if len(params) > 10 {
			exitReason := strings.TrimSpace(params[10])
			trigger.ExitReason = &exitReason
		}
		humanParts := params[11:]
		// Mist terminates this payload with a newline after the summary.
		if last := len(humanParts) - 1; last > 0 && humanParts[last] == "" {
			humanParts = humanParts[:last]
		}
		summaryJSON := strings.TrimSpace(humanParts[len(humanParts)-1])
		if !strings.HasPrefix(summaryJSON, "{") {
			return nil, fmt.Errorf("RECORDING_END missing final track summary JSON")
		}
		var summary map[string]any
		if err := json.Unmarshal([]byte(summaryJSON), &summary); err != nil {
			return nil, fmt.Errorf("RECORDING_END track summary JSON: %w", err)
		}
		// An output that ends before it selected any track (e.g. it attached to
		// a buffer whose meta was not live yet) reports an empty summary. That
		// is still the authoritative signal that the writer is gone; consumers
		// judge success from the exit reason, bytes and duration.
		trigger.Tracks = parseRecordingTrackSummary(summary)
		trigger.ProcessingSpeed = parseRecordingSpeedStats(summary)
		humanParts = humanParts[:len(humanParts)-1]
		humanExitReason := strings.TrimSpace(strings.Join(humanParts, "\n"))
		trigger.HumanExitReason = &humanExitReason
		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_RecordingComplete{
			RecordingComplete: trigger,
		}

	case TriggerRecordingSegment:
		if len(params) < 5 {
			return nil, fmt.Errorf("RECORDING_SEGMENT requires 5 parameters, got %d", len(params))
		}
		trigger := &ipcpb.RecordingSegmentTrigger{
			StreamName: params[0],
			FilePath:   params[1],
		}

		if duration, err := strconv.ParseInt(params[2], 10, 64); err == nil {
			trigger.DurationMs = duration
		}
		if start, err := strconv.ParseInt(params[3], 10, 64); err == nil {
			trigger.TimeStarted = start
		}
		if end, err := strconv.ParseInt(params[4], 10, 64); err == nil {
			trigger.TimeEnded = end
		}

		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_RecordingSegment{
			RecordingSegment: trigger,
		}

	case TriggerStreamLifecycle:
		// For analytics triggers, directly unmarshal JSON to protobuf
		var trigger ipcpb.StreamLifecycleUpdate
		if err := json.Unmarshal(rawPayload, &trigger); err != nil {
			return nil, fmt.Errorf("failed to parse STREAM_LIFECYCLE_UPDATE JSON: %w", err)
		}
		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_StreamLifecycleUpdate{
			StreamLifecycleUpdate: &trigger,
		}

	case TriggerClientLifecycle:
		var trigger ipcpb.ClientLifecycleUpdate
		if err := json.Unmarshal(rawPayload, &trigger); err != nil {
			return nil, fmt.Errorf("failed to parse CLIENT_LIFECYCLE_UPDATE JSON: %w", err)
		}
		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_ClientLifecycleUpdate{
			ClientLifecycleUpdate: &trigger,
		}

	case TriggerNodeLifecycle:
		var trigger ipcpb.NodeLifecycleUpdate
		if err := json.Unmarshal(rawPayload, &trigger); err != nil {
			return nil, fmt.Errorf("failed to parse NODE_LIFECYCLE_UPDATE JSON: %w", err)
		}
		mistTrigger.TriggerPayload = &ipcpb.MistTrigger_NodeLifecycleUpdate{
			NodeLifecycleUpdate: &trigger,
		}

	default:
		return nil, fmt.Errorf("unknown trigger type: %s", triggerType)
	}

	if push := mistTrigger.GetPushRewrite(); push != nil {
		push.TriggerUuid = mistTrigger.GetTriggerUuid()
		push.TriggerUnixMillis = mistTrigger.GetTriggerUnixMillis()
		if rawPID := strings.TrimSpace(headers.Get("X-PID")); rawPID != "" {
			if pid, err := strconv.ParseInt(rawPID, 10, 64); err == nil {
				push.Pid = pid
			}
		}
	}
	if buffer := mistTrigger.GetStreamBuffer(); buffer != nil {
		if pid, parseErr := strconv.ParseInt(strings.TrimSpace(headers.Get("X-PID")), 10, 64); parseErr == nil && pid > 0 {
			buffer.BufferPid = &pid
		}
	}
	if closeTrigger := mistTrigger.GetPushInputClose(); closeTrigger != nil {
		closeTrigger.TriggerUuid = mistTrigger.GetTriggerUuid()
		closeTrigger.TriggerUnixMillis = mistTrigger.GetTriggerUnixMillis()
	}
	if streamEnd := mistTrigger.GetStreamEnd(); streamEnd != nil {
		streamEnd.TriggerUuid = mistTrigger.GetTriggerUuid()
		streamEnd.TriggerUnixMillis = mistTrigger.GetTriggerUnixMillis()
	}

	return mistTrigger, nil
}

// ExtractInternalName strips the Mist wildcard prefix from a stream
// name. The returned bare token is what playback-policy / capacity /
// streamContext lookups key on — every Mist namespace FrameWorks uses
// must appear here or its tokens will leak the prefix into Commodore
// lookups and miss the registered policy.
//
// dvr+ is the rolling-DVR surface for an actively-recording stream;
// its bare token is the DVR artifact's internal_name. Chapter
// playback uses the chapter VOD artifact's playback_id (resolved
// through Commodore) and never produces a dvr+ token.
func ExtractInternalName(streamName string) string {
	if binding, ok := streamident.ParseRuntimeBinding(streamName); ok {
		return binding.InternalName
	}
	for _, prefix := range wildcardPrefixes {
		if rest, ok := strings.CutPrefix(streamName, prefix); ok {
			return rest
		}
	}
	return streamName
}

// ProcessSourceStream returns the source stream of a Mist process stream label.
// Processes name themselves "<source>→<sink>" (for example
// "live+abc→live+abc"), and their triggers carry that label as the stream
// name; any other name is returned unchanged.
func ProcessSourceStream(streamName string) string {
	source, _, _ := strings.Cut(streamName, "→")
	return source
}

// wildcardPrefixes contains the internal namespaces accepted by Mist and the
// artifact resolvers.
var wildcardPrefixes = []string{"live+", "pull+", "vod+", "dvr+", "processing+"}

// pairSessionShares pairs MistServer's parallel comma-separated USER_END
// arrays (e.g. streamSummary="live+a,live+b" with streamTimes="120,45")
// into typed SessionTimeShare entries. Returns nil if the two lists
// disagree on length or any seconds entry fails to parse — the safer
// default than misattributing time to the wrong element.
func pairSessionShares(namesCSV, secondsCSV string) []*ipcpb.SessionTimeShare {
	names := strings.Split(namesCSV, ",")
	secs := strings.Split(secondsCSV, ",")
	if len(names) != len(secs) || len(names) == 0 {
		return nil
	}
	out := make([]*ipcpb.SessionTimeShare, 0, len(names))
	for i, name := range names {
		s, err := strconv.ParseUint(strings.TrimSpace(secs[i]), 10, 32)
		if err != nil {
			return nil
		}
		out = append(out, &ipcpb.SessionTimeShare{
			Name:    strings.TrimSpace(name),
			Seconds: uint32(s),
		})
	}
	return out
}

// IsBlocking returns whether the trigger type requires a blocking response
func (t TriggerType) IsBlocking() bool {
	switch t {
	case TriggerPushRewrite, TriggerPlayRewrite, TriggerStreamSource, TriggerStreamProcess, TriggerPushOutStart, TriggerUserNew:
		return true
	default:
		return false
	}
}

// Mist's HTTP budget for one blocking trigger execution (HTTP::Downloader::post in the FrameWorks
// Mist fork): each attempt waits BlockingTriggerAttemptTimeout for a response, an attempt that
// gets none is retried after a 100 ms pause, and every attempt carries the same X-Trigger-UUID.
// Any HTTP response ends the loop, so a retry follows only silence or a dropped connection. The
// handler is Helmsman on the same node, so connecting takes no measurable part of the budget.
const (
	BlockingTriggerAttempts       = 5
	BlockingTriggerAttemptTimeout = 5 * time.Second
	blockingTriggerRetryPause     = 100 * time.Millisecond
)

// BlockingTriggerLifetime bounds how long after Mist fires a blocking trigger any answer can still
// reach it. Past it, Mist has applied the trigger's onfail action; for PUSH_REWRITE that is deny,
// so the connector that asked no longer exists.
const BlockingTriggerLifetime = BlockingTriggerAttempts * (BlockingTriggerAttemptTimeout + blockingTriggerRetryPause)

// parseTracksFromJSON converts MistServer track JSON data to protobuf StreamTrack messages
func parseTracksFromJSON(tracksData map[string]any) []*ipcpb.StreamTrack {
	var tracks []*ipcpb.StreamTrack

	for trackName, trackData := range tracksData {
		trackMap, ok := trackData.(map[string]any)
		if !ok {
			continue
		}

		// Check if this looks like a track (has codec field)
		codec, hasCodec := trackMap["codec"].(string)
		if !hasCodec {
			continue
		}

		track := &ipcpb.StreamTrack{
			TrackName: trackName,
			Codec:     codec,
		}
		if idx, ok := int64FromAny(trackMap["idx"]); ok {
			trackIndex := int32(idx)
			track.TrackIndex = &trackIndex
		}
		if id, ok := int64FromAny(trackMap["id"]); ok {
			track.TrackId = &id
		}
		if firstMs, ok := int64FromAny(trackMap["firstms"]); ok {
			track.FirstMs = &firstMs
		}
		if lastMs, ok := int64FromAny(trackMap["lastms"]); ok {
			track.LastMs = &lastMs
		}
		if v, ok := int64FromAny(trackMap["written_firstms"]); ok {
			track.WrittenFirstMs = &v
		}
		if v, ok := int64FromAny(trackMap["written_lastms"]); ok {
			track.WrittenLastMs = &v
		}
		if selected, ok := trackMap["selected"].(bool); ok {
			track.Selected = &selected
		}
		if source, ok := trackMap["source"].(string); ok && source != "" {
			track.SourceTrack = &source
		}

		// Health maps carry kbits, stream/track-list/recording maps carry bps
		// (bytes/s); both are stored as bits/s and decimal kbit/s.
		bitsPerSecond, hasBitrate := int64(0), false
		if kbits, ok := trackMap["kbits"].(float64); ok {
			bitsPerSecond, hasBitrate = TrackBitsPerSecondFromMistKbits(kbits), true
		}
		if bps, ok := int64FromAny(trackMap["bps"]); ok {
			bitsPerSecond, hasBitrate = TrackBitsPerSecondFromMistBps(bps), true
		}
		if hasBitrate {
			kbps := TrackKbpsFromBitsPerSecond(bitsPerSecond)
			track.BitrateBps = &bitsPerSecond
			track.BitrateKbps = &kbps
		}

		// Extract buffer and jitter
		if buffer, ok := trackMap["buffer"].(float64); ok {
			bufferInt := int32(buffer)
			track.Buffer = &bufferInt
		}
		if jitter, ok := trackMap["jitter"].(float64); ok {
			jitterInt := int32(jitter)
			track.Jitter = &jitterInt
		}

		if typ, ok := trackMap["type"].(string); ok {
			track.TrackType = typ
		}

		// Determine track type and extract type-specific fields
		if track.TrackType == "video" || strings.Contains(trackName, "video_") || codec == "H264" || codec == "H265" || codec == "AV1" {
			track.TrackType = "video"

			// Extract video-specific fields
			if width, ok := trackMap["width"].(float64); ok {
				widthInt := int32(width)
				track.Width = &widthInt
			}
			if height, ok := trackMap["height"].(float64); ok {
				heightInt := int32(height)
				track.Height = &heightInt
			}
			if fpks, ok := trackMap["fpks"].(float64); ok {
				fps := fpks / 1000 // fpks is frames per kilosecond
				track.Fps = &fps
			}
			if bframes, ok := ParseTrackBFrames(trackMap["bframes"]); ok {
				track.HasBframes = &bframes
			}

			// Create resolution string
			if track.Width != nil && track.Height != nil {
				resolution := fmt.Sprintf("%dx%d", *track.Width, *track.Height)
				track.Resolution = &resolution
			}

		} else if track.TrackType == "audio" || strings.Contains(trackName, "audio_") || codec == "AAC" || codec == "opus" || codec == "MP3" {
			track.TrackType = "audio"

			// Extract audio-specific fields
			if channels, ok := trackMap["channels"].(float64); ok {
				channelsInt := int32(channels)
				track.Channels = &channelsInt
			}
			if rate, ok := trackMap["rate"].(float64); ok {
				sampleRate := int32(rate)
				track.SampleRate = &sampleRate
			}

		} else if track.TrackType == "meta" || strings.Contains(trackName, "meta_") || codec == "JSON" {
			track.TrackType = "meta"
		} else {
			track.TrackType = "unknown"
		}

		// Extract frame timing info from keys if available
		if keys, ok := trackMap["keys"].(map[string]any); ok {
			if frameMax, ok := keys["frames_max"].(float64); ok {
				framesMax := int32(frameMax)
				track.FramesMax = &framesMax
			}
			if frameMin, ok := keys["frames_min"].(float64); ok {
				framesMin := int32(frameMin)
				track.FramesMin = &framesMin
			}
			if frameMsMax, ok := keys["frame_ms_max"].(float64); ok {
				track.FrameMsMax = &frameMsMax
			}
			if frameMsMin, ok := keys["frame_ms_min"].(float64); ok {
				track.FrameMsMin = &frameMsMin
			}
			if keyframeMsMax, ok := keys["ms_max"].(float64); ok {
				track.KeyframeMsMax = &keyframeMsMax
			}
			if keyframeMsMin, ok := keys["ms_min"].(float64); ok {
				track.KeyframeMsMin = &keyframeMsMin
			}
		}

		tracks = append(tracks, track)
	}

	return tracks
}

// parseRecordingSpeedStats extracts the feeder speed aggregates Mist attaches
// to RECORDING_END for process-controlled recordings ("speed" object +
// "drain_ms" in the track summary JSON). Returns nil when absent.
func parseRecordingSpeedStats(summary map[string]any) *ipcpb.ProcessingSpeedStats {
	rawSpeed, ok := summary["speed"].(map[string]any)
	if !ok {
		return nil
	}
	num := func(key string) float64 {
		v, ok := rawSpeed[key].(float64)
		if !ok {
			return 0
		}
		return v
	}
	stats := &ipcpb.ProcessingSpeedStats{
		Ticks:            uint32(num("ticks")),
		SpeedMin:         num("min"),
		SpeedAvg:         num("avg"),
		SpeedMax:         num("max"),
		HardSlowTicks:    uint32(num("hard_slow_ticks")),
		RegularSlowTicks: uint32(num("regular_slow_ticks")),
		RampUps:          uint32(num("ramp_ups")),
		LockoutTicks:     uint32(num("lockout_ticks")),
		StaleHoldTicks:   uint32(num("stale_hold_ticks")),
	}
	if drain, ok := summary["drain_ms"].(float64); ok {
		drainMs := int64(drain)
		stats.DrainMs = &drainMs
	}
	return stats
}

func parseRecordingTrackSummary(summary map[string]any) []*ipcpb.StreamTrack {
	rawTracks, ok := summary["tracks"].([]any)
	if !ok {
		return nil
	}
	tracksData := make(map[string]any, len(rawTracks))
	for i, raw := range rawTracks {
		trackMap, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name := fmt.Sprintf("track_%d", i)
		if idx, ok := int64FromAny(trackMap["idx"]); ok {
			name = fmt.Sprintf("track_%d", idx)
		}
		tracksData[name] = trackMap
	}
	return parseTracksFromJSON(tracksData)
}

// ParseTrackBFrames accepts the boolean health-map flag and the numeric 0/1
// emitted by Mist's track metadata. Other values leave the flag unknown.
func ParseTrackBFrames(value any) (bool, bool) {
	switch flag := value.(type) {
	case bool:
		return flag, true
	case float64:
		return flag == 1, flag == 0 || flag == 1
	case json.Number:
		number, err := flag.Float64()
		return number == 1, err == nil && (number == 0 || number == 1)
	default:
		return false, false
	}
}

func int64FromAny(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}

func canonicalViewerHost(host string) string {
	address, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	return address.Unmap().String()
}
