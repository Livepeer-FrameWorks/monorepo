package mist

import (
	"strings"

	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
)

// legacyFormatProtocols maps each format the legacy outputs map describes to
// the protocol name ResolvePlaybackURL resolves it by. Formats missing here
// (mp3, flac, wav, ogg, fmp4, 3gp, json, srt) are not resolvable from a
// legacy outputs map; mkv resolves from the native Matroska key only, and jpg
// and mjpg from the HTTP listener of a node that reports the JPG connector.
var legacyFormatProtocols = map[FormatID]string{
	FormatHLS:      "hls",
	FormatLLHLS:    "cmaf",
	FormatDASH:     "dash",
	FormatMSS:      "smoothstreaming",
	FormatHDS:      "hds",
	FormatWebRTC:   "webrtc",
	FormatWHEP:     "whep",
	FormatMP4:      "mp4",
	FormatWSMP4:    "wsmp4",
	FormatWebM:     "webm",
	FormatTS:       "ts",
	FormatFLV:      "flv",
	FormatAAC:      "aac",
	FormatH264:     "h264",
	FormatH264WS:   "h264_ws",
	FormatRawWS:    "raw_ws",
	FormatJSONWS:   "json_ws",
	FormatWebVTT:   "webvtt",
	FormatSDP:      "sdp",
	FormatRTMP:     "rtmp",
	FormatRTSP:     "rtsp",
	FormatSRTPull:  "srt",
	FormatDTSC:     "dtsc",
	FormatMistHTML: "mist_html",
}

// LegacyPlaybackFormatCatalog converts the legacy outputs map of a node whose
// sidecar sends no typed catalog. Each format resolves with the alias rules
// ResolvePlaybackURL applies to that map, so such a node offers exactly what
// it offered before the typed catalog existed: mkv only from the native
// Matroska key, never from the EBML WebM listener, and no format the map
// cannot name. Codecs are unknown, so every entry is playable for any tracks.
func LegacyPlaybackFormatCatalog(outputs map[string]any) PlaybackFormatCatalog {
	catalog := PlaybackFormatCatalog{}
	for _, f := range formatRegistry {
		var template string
		if f.ID == FormatMKV {
			template = ingestTemplate(outputs, nativeMatroskaOutput)
			if !strings.HasSuffix(template, "/$.mkv") {
				continue
			}
		} else if f.Connector == legacyJPGConnector {
			template = legacyJPGTemplate(outputs, f.Path)
		} else if protocol, ok := legacyFormatProtocols[f.ID]; ok {
			template = playbackTemplate(outputs, protocol)
		}
		if template == "" {
			continue
		}
		if f.Handler == "ws" {
			template = websocketTemplate(template)
		}
		catalog = append(catalog, PlaybackFormatEntry{Format: f.ID, Connector: f.Connector, URL: template})
	}
	return catalog
}

// legacyJPGConnector is the JPG output's key in a legacy outputs map.
const legacyJPGConnector = "JPG"

// legacyJPGTemplate places a JPG format's path on the HTTP listener of a
// legacy node that reports the JPG connector. Mist reports that connector's
// URL without a stream path, and before the typed catalog its snapshots were
// admitted through the HTTP listener, so the listener stays the evidence.
func legacyJPGTemplate(outputs map[string]any, formatPath string) string {
	if !hasReportedListener(outputs, legacyJPGConnector) {
		return ""
	}
	page := playbackTemplate(outputs, "mist_html")
	if !strings.HasSuffix(page, "/$.html") {
		return ""
	}
	return strings.TrimSuffix(page, "/$.html") + formatPath
}

// NodePlaybackFormats is the catalog a node serves: its typed catalog when
// its sidecar sent one, else the legacy outputs map converted.
func NodePlaybackFormats(formats *commonpb.PlaybackFormatCatalog, outputs map[string]any) PlaybackFormatCatalog {
	if catalog, ok := PlaybackFormatCatalogFromProto(formats); ok {
		return catalog
	}
	return LegacyPlaybackFormatCatalog(outputs)
}

// FormatForLegacyProtocol maps a protocol name PlaybackProtocol returns to
// its format. mews_webm has none: Mist's EBML output serves no WebSocket.
func FormatForLegacyProtocol(protocol string) (FormatID, bool) {
	switch protocol {
	case "mkv":
		return FormatMKV, true
	case "mews_webm", "":
		return "", false
	}
	for id, legacy := range legacyFormatProtocols {
		if legacy == protocol {
			return id, true
		}
	}
	return "", false
}

func websocketTemplate(template string) string {
	switch {
	case strings.HasPrefix(template, "http://"):
		return "ws://" + strings.TrimPrefix(template, "http://")
	case strings.HasPrefix(template, "https://"):
		return "wss://" + strings.TrimPrefix(template, "https://")
	}
	return template
}
