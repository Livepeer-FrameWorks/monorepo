package mist

import (
	"strings"
)

// FormatID is the canonical name of one playback format: one URL shape that a
// Mist output connector serves. Several formats can share a connector (EBML
// serves webm and mkv; CMAF serves llhls, dash and mss).
type FormatID string

// Transport is how a format's media reaches the viewer.
type Transport string

const (
	// TransportHTTP is an HTTP response body or HTTP-fetched manifest.
	TransportHTTP Transport = "http"
	// TransportWebSocket is media framed over a WebSocket.
	TransportWebSocket Transport = "ws"
	// TransportWebRTC is media over WebRTC; Handler says how it is signalled.
	TransportWebRTC Transport = "webrtc"
	// TransportDirect is a non-HTTP listener on its own port (rtmp, rtsp, srt, dtsc).
	TransportDirect Transport = "direct"
)

// FormatKind says what a format carries.
type FormatKind string

const (
	// KindMedia carries audio and/or video.
	KindMedia FormatKind = "media"
	// KindSubtitle carries subtitle cues only.
	KindSubtitle FormatKind = "subtitle"
	// KindMetadata carries metadata or subtitle tracks as JSON.
	KindMetadata FormatKind = "metadata"
	// KindImage carries still or motion JPEG images.
	KindImage FormatKind = "image"
	// KindPage is Mist's HTML player page.
	KindPage FormatKind = "page"
)

// Format describes one playback format. Registry entries are the only place
// a format is named; every other list derives from Formats().
type Format struct {
	// ID is the canonical format id.
	ID FormatID `json:"id"`
	// Aliases are further request names that select this format, lowercase.
	Aliases []string `json:"aliases,omitempty"`
	// Connector is the Mist output connector that serves the format and that
	// Mist names in session reports for it.
	Connector string `json:"connector"`
	// Handler is the Mist method handler for the format's URL: http, ws,
	// rtmp, rtsp, srt or dtsc. It decides the URL scheme.
	Handler string `json:"handler"`
	// Path is the Mist path template that selects the format, with "$" for the
	// stream name. Direct formats carry the connector's url_rel.
	Path string `json:"path"`
	// PathAliases are further url_match paths Mist serves as the same format.
	PathAliases []string `json:"path_aliases,omitempty"`
	// PathPrefix is the url_prefix under which Mist serves the format's
	// manifests, segments or signalling. Formats of one connector can share it.
	PathPrefix string `json:"path_prefix,omitempty"`
	// Transport is how media reaches the viewer.
	Transport Transport `json:"transport"`
	// Kind is what the format carries.
	Kind FormatKind `json:"kind"`
	// MIME is the format's true public media type. It can differ from the
	// Content-Type Mist sends. Empty when the format has no HTTP body.
	MIME string `json:"mime,omitempty"`
	// MistType is the "type" of the Mist method that lists the format in
	// json_<stream>.js. Empty for formats Mist serves only via url_match.
	MistType string `json:"mist_type,omitempty"`
	// OutputKey is the key of the format in a viewer endpoint's outputs map.
	// Keys that players already know (HLS_CMAF, MEWS, MIST_WEBRTC, SRT) keep
	// their meaning; SRT is the srt:// pull, the SubRip file is SRT_SUBTITLE.
	OutputKey string `json:"output_key"`
	// GraphQLValues are the MediaViewerProtocol values that require the
	// format; the first is the preferred one, later ones are kept for clients
	// that already send them.
	GraphQLValues []string `json:"graphql_values"`
}

// Format ids. Use these constants instead of string literals.
const (
	FormatMP4      FormatID = "mp4"
	FormatFMP4     FormatID = "fmp4"
	Format3GP      FormatID = "3gp"
	FormatWebM     FormatID = "webm"
	FormatMKV      FormatID = "mkv"
	FormatTS       FormatID = "ts"
	FormatFLV      FormatID = "flv"
	FormatAAC      FormatID = "aac"
	FormatMP3      FormatID = "mp3"
	FormatFLAC     FormatID = "flac"
	FormatWAV      FormatID = "wav"
	FormatOGG      FormatID = "ogg"
	FormatH264     FormatID = "h264"
	FormatJPG      FormatID = "jpg"
	FormatMJPG     FormatID = "mjpg"
	FormatJSON     FormatID = "json"
	FormatSRT      FormatID = "srt"
	FormatWebVTT   FormatID = "webvtt"
	FormatSDP      FormatID = "sdp"
	FormatHLS      FormatID = "hls"
	FormatLLHLS    FormatID = "llhls"
	FormatDASH     FormatID = "dash"
	FormatMSS      FormatID = "mss"
	FormatHDS      FormatID = "hds"
	FormatWSMP4    FormatID = "wsmp4"
	FormatH264WS   FormatID = "h264_ws"
	FormatRawWS    FormatID = "raw_ws"
	FormatJSONWS   FormatID = "json_ws"
	FormatWebRTC   FormatID = "webrtc"
	FormatWHEP     FormatID = "whep"
	FormatRTMP     FormatID = "rtmp"
	FormatRTSP     FormatID = "rtsp"
	FormatSRTPull  FormatID = "srt_pull"
	FormatDTSC     FormatID = "dtsc"
	FormatMistHTML FormatID = "mist_html"
)

var formatRegistry = []Format{
	{ID: FormatHLS, Aliases: []string{"m3u8"}, Connector: "HLS", Handler: "http", Path: "/hls/$/index.m3u8", PathPrefix: "/hls/$/", Transport: TransportHTTP, Kind: KindMedia, MIME: "application/vnd.apple.mpegurl", MistType: "html5/application/vnd.apple.mpegurl", OutputKey: "HLS", GraphQLValues: []string{"HLS"}},
	{ID: FormatLLHLS, Aliases: []string{"ll-hls", "cmaf", "hls_cmaf"}, Connector: "CMAF", Handler: "http", Path: "/cmaf/$/index.m3u8", PathPrefix: "/cmaf/$/", Transport: TransportHTTP, Kind: KindMedia, MIME: "application/vnd.apple.mpegurl", MistType: "html5/application/vnd.apple.mpegurl;version=7", OutputKey: "HLS_CMAF", GraphQLValues: []string{"LLHLS", "HLS_CMAF"}},
	{ID: FormatDASH, Aliases: []string{"mpd"}, Connector: "CMAF", Handler: "http", Path: "/cmaf/$/index.mpd", PathPrefix: "/cmaf/$/", Transport: TransportHTTP, Kind: KindMedia, MIME: "application/dash+xml", MistType: "dash/video/mp4", OutputKey: "DASH", GraphQLValues: []string{"DASH"}},
	{ID: FormatMSS, Aliases: []string{"smoothstreaming", "smooth", "hss"}, Connector: "CMAF", Handler: "http", Path: "/cmaf/$/Manifest", PathPrefix: "/cmaf/$/", Transport: TransportHTTP, Kind: KindMedia, MIME: "application/vnd.ms-sstr+xml", MistType: "html5/application/vnd.ms-sstr+xml", OutputKey: "SMOOTHSTREAMING", GraphQLValues: []string{"MSS", "SMOOTHSTREAMING"}},
	{ID: FormatHDS, Aliases: []string{"f4m"}, Connector: "HDS", Handler: "http", Path: "/dynamic/$/manifest.f4m", PathPrefix: "/dynamic/$/", Transport: TransportHTTP, Kind: KindMedia, MIME: "application/f4m+xml", MistType: "flash/11", OutputKey: "HDS", GraphQLValues: []string{"HDS"}},
	{ID: FormatWebRTC, Aliases: []string{"mist_webrtc", "wswebrtc"}, Connector: "WebRTC", Handler: "ws", Path: "/webrtc/$", PathPrefix: "/webrtc/$", Transport: TransportWebRTC, Kind: KindMedia, MistType: "webrtc", OutputKey: "MIST_WEBRTC", GraphQLValues: []string{"WEBRTC"}},
	{ID: FormatWHEP, Connector: "WebRTC", Handler: "http", Path: "/whep/$", PathPrefix: "/whep/$", Transport: TransportWebRTC, Kind: KindMedia, MIME: "application/sdp", MistType: "whep", OutputKey: "WHEP", GraphQLValues: []string{"WHEP"}},
	{ID: FormatMP4, Connector: "MP4", Handler: "http", Path: "/$.mp4", Transport: TransportHTTP, Kind: KindMedia, MIME: "video/mp4", MistType: "html5/video/mp4", OutputKey: "MP4", GraphQLValues: []string{"MP4"}},
	{ID: FormatFMP4, Connector: "MP4", Handler: "http", Path: "/$.fmp4", Transport: TransportHTTP, Kind: KindMedia, MIME: "video/mp4", OutputKey: "FMP4", GraphQLValues: []string{"FMP4"}},
	{ID: Format3GP, Connector: "MP4", Handler: "http", Path: "/$.3gp", Transport: TransportHTTP, Kind: KindMedia, MIME: "video/3gpp", OutputKey: "THREEGP", GraphQLValues: []string{"THREEGP"}},
	{ID: FormatWSMP4, Aliases: []string{"mews"}, Connector: "MP4", Handler: "ws", Path: "/$.mp4", Transport: TransportWebSocket, Kind: KindMedia, MIME: "video/mp4", MistType: "ws/video/mp4", OutputKey: "MEWS", GraphQLValues: []string{"MEWS"}},
	{ID: FormatWebM, Connector: "EBML", Handler: "http", Path: "/$.webm", Transport: TransportHTTP, Kind: KindMedia, MIME: "video/webm", MistType: "html5/video/webm", OutputKey: "WEBM", GraphQLValues: []string{"WEBM"}},
	{ID: FormatMKV, Aliases: []string{"matroska"}, Connector: "EBML", Handler: "http", Path: "/$.mkv", Transport: TransportHTTP, Kind: KindMedia, MIME: "video/x-matroska", OutputKey: "MKV", GraphQLValues: []string{"MKV"}},
	{ID: FormatTS, Aliases: []string{"mpegts", "mpeg-ts"}, Connector: "HTTPTS", Handler: "http", Path: "/$.ts", Transport: TransportHTTP, Kind: KindMedia, MIME: "video/mp2t", MistType: "html5/video/mpeg", OutputKey: "TS", GraphQLValues: []string{"TS"}},
	{ID: FormatFLV, Connector: "FLV", Handler: "http", Path: "/$.flv", Transport: TransportHTTP, Kind: KindMedia, MIME: "video/x-flv", MistType: "flash/7", OutputKey: "FLV", GraphQLValues: []string{"FLV"}},
	{ID: FormatAAC, Connector: "AAC", Handler: "http", Path: "/$.aac", Transport: TransportHTTP, Kind: KindMedia, MIME: "audio/aac", MistType: "html5/audio/aac", OutputKey: "AAC", GraphQLValues: []string{"AAC"}},
	{ID: FormatMP3, Connector: "MP3", Handler: "http", Path: "/$.mp3", Transport: TransportHTTP, Kind: KindMedia, MIME: "audio/mpeg", MistType: "html5/audio/mp3", OutputKey: "MP3", GraphQLValues: []string{"MP3"}},
	{ID: FormatFLAC, Connector: "FLAC", Handler: "http", Path: "/$.flac", Transport: TransportHTTP, Kind: KindMedia, MIME: "audio/flac", MistType: "html5/audio/flac", OutputKey: "FLAC", GraphQLValues: []string{"FLAC"}},
	{ID: FormatWAV, Connector: "WAV", Handler: "http", Path: "/$.wav", Transport: TransportHTTP, Kind: KindMedia, MIME: "audio/wav", MistType: "html5/audio/wav", OutputKey: "WAV", GraphQLValues: []string{"WAV"}},
	{ID: FormatOGG, Connector: "OGG", Handler: "http", Path: "/$.ogg", Transport: TransportHTTP, Kind: KindMedia, MIME: "video/ogg", MistType: "html5/video/ogg", OutputKey: "OGG", GraphQLValues: []string{"OGG"}},
	{ID: FormatH264, Connector: "H264", Handler: "http", Path: "/$.h264", Transport: TransportHTTP, Kind: KindMedia, MIME: "video/h264", MistType: "html5/video/h264", OutputKey: "H264", GraphQLValues: []string{"H264"}},
	{ID: FormatH264WS, Connector: "H264", Handler: "ws", Path: "/$.h264", Transport: TransportWebSocket, Kind: KindMedia, MIME: "video/h264", MistType: "ws/video/h264", OutputKey: "H264_WS", GraphQLValues: []string{"H264_WS"}},
	{ID: FormatRawWS, Connector: "WSRaw", Handler: "ws", Path: "/$.raw", Transport: TransportWebSocket, Kind: KindMedia, MistType: "ws/video/raw", OutputKey: "RAW_WS", GraphQLValues: []string{"RAW_WS"}},
	{ID: FormatSDP, Connector: "SDP", Handler: "http", Path: "/$.sdp", Transport: TransportHTTP, Kind: KindMedia, MIME: "application/sdp", MistType: "html5/application/sdp", OutputKey: "SDP", GraphQLValues: []string{"SDP"}},
	{ID: FormatJPG, Aliases: []string{"jpeg"}, Connector: "JPG", Handler: "http", Path: "/$.jpg", PathAliases: []string{"/$.jpeg"}, Transport: TransportHTTP, Kind: KindImage, MIME: "image/jpeg", MistType: "html5/image/jpeg", OutputKey: "JPG", GraphQLValues: []string{"JPG"}},
	{ID: FormatMJPG, Aliases: []string{"mjpeg"}, Connector: "JPG", Handler: "http", Path: "/$.mjpg", PathAliases: []string{"/$.mjpeg"}, Transport: TransportHTTP, Kind: KindImage, MIME: "multipart/x-mixed-replace", MistType: "html5/image/jpeg", OutputKey: "MJPG", GraphQLValues: []string{"MJPG"}},
	{ID: FormatJSON, Connector: "JSON", Handler: "http", Path: "/$.json", Transport: TransportHTTP, Kind: KindMetadata, MIME: "application/json", MistType: "html5/text/javascript", OutputKey: "JSON", GraphQLValues: []string{"JSON"}},
	{ID: FormatJSONWS, Connector: "JSON", Handler: "ws", Path: "/$.json", Transport: TransportWebSocket, Kind: KindMetadata, MIME: "application/json", MistType: "html5/text/javascript", OutputKey: "JSON_WS", GraphQLValues: []string{"JSON_WS"}},
	{ID: FormatSRT, Aliases: []string{"subrip"}, Connector: "SubRip", Handler: "http", Path: "/$.srt", Transport: TransportHTTP, Kind: KindSubtitle, MIME: "application/x-subrip", MistType: "html5/text/plain", OutputKey: "SRT_SUBTITLE", GraphQLValues: []string{"SRT_SUBTITLE"}},
	{ID: FormatWebVTT, Aliases: []string{"vtt"}, Connector: "SubRip", Handler: "http", Path: "/$.webvtt", PathAliases: []string{"/$.vtt"}, Transport: TransportHTTP, Kind: KindSubtitle, MIME: "text/vtt", MistType: "html5/text/vtt", OutputKey: "WEBVTT", GraphQLValues: []string{"WEBVTT"}},
	{ID: FormatRTMP, Connector: "RTMP", Handler: "rtmp", Path: "/play/$", Transport: TransportDirect, Kind: KindMedia, MistType: "flash/10", OutputKey: "RTMP", GraphQLValues: []string{"RTMP"}},
	{ID: FormatRTSP, Connector: "RTSP", Handler: "rtsp", Path: "/$", Transport: TransportDirect, Kind: KindMedia, MistType: "rtsp", OutputKey: "RTSP", GraphQLValues: []string{"RTSP"}},
	{ID: FormatSRTPull, Connector: "TSSRT", Handler: "srt", Path: "?streamid=$", Transport: TransportDirect, Kind: KindMedia, MistType: "srt", OutputKey: "SRT", GraphQLValues: []string{"SRT"}},
	{ID: FormatDTSC, Connector: "DTSC", Handler: "dtsc", Path: "/$", Transport: TransportDirect, Kind: KindMedia, MistType: "dtsc", OutputKey: "DTSC", GraphQLValues: []string{"DTSC"}},
	{ID: FormatMistHTML, Aliases: []string{"html", "http"}, Connector: "HTTP", Handler: "http", Path: "/$.html", Transport: TransportHTTP, Kind: KindPage, MIME: "text/html", OutputKey: "MIST_HTML", GraphQLValues: []string{"MIST_HTML"}},
}

var (
	formatsByID           = make(map[FormatID]int, len(formatRegistry))
	formatsByAlias        = make(map[string]int, 2*len(formatRegistry))
	formatsByOutputKey    = make(map[string]int, len(formatRegistry))
	formatsByGraphQLValue = make(map[string]int, len(formatRegistry))
)

func init() {
	for i, f := range formatRegistry {
		formatsByID[f.ID] = i
		formatsByAlias[string(f.ID)] = i
		formatsByOutputKey[f.OutputKey] = i
		for _, value := range f.GraphQLValues {
			formatsByGraphQLValue[value] = i
		}
	}
	for i, f := range formatRegistry {
		for _, alias := range f.Aliases {
			if _, taken := formatsByAlias[alias]; !taken {
				formatsByAlias[alias] = i
			}
		}
	}
}

// Formats returns a copy of the registry in its fixed order.
func Formats() []Format {
	out := make([]Format, len(formatRegistry))
	for i, f := range formatRegistry {
		out[i] = f.clone()
	}
	return out
}

// LookupFormat returns the registry entry for a canonical id.
func LookupFormat(id FormatID) (Format, bool) {
	i, ok := formatsByID[id]
	if !ok {
		return Format{}, false
	}
	return formatRegistry[i].clone(), true
}

// ParseFormat maps a requested format name (canonical id or alias, any case)
// to its canonical id. An unknown name returns false; nothing is guessed.
func ParseFormat(requested string) (FormatID, bool) {
	i, ok := formatsByAlias[strings.ToLower(strings.TrimSpace(requested))]
	if !ok {
		return "", false
	}
	return formatRegistry[i].ID, true
}

// FormatForOutputKey returns the format a viewer endpoint's outputs map
// lists under key. Keys compare exactly: "SRT" is the srt:// pull, never the
// SubRip file. Keys that name no format (PLAYER_JS) return false.
func FormatForOutputKey(key string) (Format, bool) {
	i, ok := formatsByOutputKey[key]
	if !ok {
		return Format{}, false
	}
	return formatRegistry[i].clone(), true
}

// FormatForGraphQLValue returns the format a MediaViewerProtocol value
// requires. Values compare exactly, as GraphQL enum values do.
func FormatForGraphQLValue(value string) (Format, bool) {
	i, ok := formatsByGraphQLValue[value]
	if !ok {
		return Format{}, false
	}
	return formatRegistry[i].clone(), true
}

// FormatsForConnector returns the formats a Mist connector serves, in
// registry order. Connector names compare case-insensitively.
func FormatsForConnector(connector string) []Format {
	var out []Format
	for _, f := range formatRegistry {
		if strings.EqualFold(f.Connector, connector) {
			out = append(out, f.clone())
		}
	}
	return out
}

// FormatsForRequestPath returns the formats whose Mist path, path alias or
// path prefix matches an HTTP request path ("/live+x.mkv",
// "/hls/live+x/720p/12.ts"). Exact path matches come first, then formats that
// own a matching prefix, each group in registry order. A prefix can be shared
// (CMAF's /cmaf/$/ serves llhls, dash and mss), and a path can be shared by an
// http and a ws format (/$.mp4); the connector is the same in both cases.
func FormatsForRequestPath(requestPath string) []Format {
	var exact, prefixed []Format
	for _, f := range formatRegistry {
		if f.Transport == TransportDirect {
			continue
		}
		matched := matchMistPath(f.Path, requestPath)
		for _, alias := range f.PathAliases {
			matched = matched || matchMistPath(alias, requestPath)
		}
		switch {
		case matched:
			exact = append(exact, f.clone())
		case f.PathPrefix != "" && matchMistPrefix(f.PathPrefix, requestPath):
			prefixed = append(prefixed, f.clone())
		}
	}
	return append(exact, prefixed...)
}

// Schemes returns the URL schemes a resolved URL of this format may carry.
func (f Format) Schemes() []string {
	switch f.Handler {
	case "http":
		return []string{"http", "https"}
	case "ws":
		return []string{"ws", "wss"}
	case "rtmp":
		return []string{"rtmp", "rtmps"}
	default:
		return []string{f.Handler}
	}
}

func (f Format) clone() Format {
	f.Aliases = append([]string(nil), f.Aliases...)
	f.PathAliases = append([]string(nil), f.PathAliases...)
	f.GraphQLValues = append([]string(nil), f.GraphQLValues...)
	return f
}

// matchMistPath reports whether a request path matches a Mist path template
// in which "$" stands for one non-empty path segment, as Mist's url_match does.
func matchMistPath(pattern, requestPath string) bool {
	before, after, ok := strings.Cut(pattern, "$")
	if !ok {
		return pattern == requestPath
	}
	if !strings.HasPrefix(requestPath, before) || !strings.HasSuffix(requestPath, after) || len(requestPath) <= len(before)+len(after) {
		return false
	}
	name := requestPath[len(before) : len(requestPath)-len(after)]
	return !strings.Contains(name, "/")
}

// matchMistPrefix reports whether a request path falls under a Mist
// url_prefix template whose "$" stands for one non-empty path segment.
func matchMistPrefix(prefix, requestPath string) bool {
	before, after, ok := strings.Cut(prefix, "$")
	if !ok {
		return strings.HasPrefix(requestPath, prefix)
	}
	if !strings.HasPrefix(requestPath, before) {
		return false
	}
	rest := requestPath[len(before):]
	slash := strings.IndexByte(rest, '/')
	name := rest
	if slash >= 0 {
		name = rest[:slash]
	}
	return name != "" && strings.HasPrefix(rest[len(name):], after)
}
