// Package playbackformat is Foghorn's one resolver for playback formats.
// Placement, advertising, prepared-endpoint binding and /play redirects all
// read a node's catalog (mist.NodePlaybackFormats) through it, so a URL that
// placement prepares is always a URL the node advertises.
package playbackformat

import (
	"net/url"
	"path"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

// Auto requests any browser playback format; it does not pin one.
const Auto = mist.AutoPlaybackProtocol

// PlayerJSKey is the outputs key of Mist's player script, which belongs to
// the node's HTML page and is not a format.
const PlayerJSKey = "PLAYER_JS"

// autoFormats is the order in which an unpinned request takes the formats a
// node serves.
var autoFormats = []mist.FormatID{
	mist.FormatHLS, mist.FormatWHEP, mist.FormatWebRTC, mist.FormatDASH,
	mist.FormatLLHLS, mist.FormatMP4, mist.FormatWSMP4, mist.FormatWebM,
}

// outputKeys names each format in ViewerEndpoint.outputs. Keys that predate
// the registry keep their names because released players and the GraphQL
// outputs JSON read them.
var outputKeys = map[mist.FormatID]string{
	mist.FormatHLS:      "HLS",
	mist.FormatLLHLS:    "HLS_CMAF",
	mist.FormatDASH:     "DASH",
	mist.FormatMSS:      "SMOOTHSTREAMING",
	mist.FormatHDS:      "HDS",
	mist.FormatWebRTC:   "MIST_WEBRTC",
	mist.FormatWHEP:     "WHEP",
	mist.FormatMP4:      "MP4",
	mist.FormatFMP4:     "FMP4",
	mist.Format3GP:      "THREEGP",
	mist.FormatWSMP4:    "MEWS",
	mist.FormatWebM:     "WEBM",
	mist.FormatMKV:      "MKV",
	mist.FormatTS:       "TS",
	mist.FormatFLV:      "FLV",
	mist.FormatAAC:      "AAC",
	mist.FormatMP3:      "MP3",
	mist.FormatFLAC:     "FLAC",
	mist.FormatWAV:      "WAV",
	mist.FormatOGG:      "OGG",
	mist.FormatH264:     "H264",
	mist.FormatH264WS:   "H264_WS",
	mist.FormatRawWS:    "RAW_WS",
	mist.FormatSDP:      "SDP",
	mist.FormatJPG:      "JPG",
	mist.FormatMJPG:     "MJPG",
	mist.FormatJSON:     "JSON",
	mist.FormatJSONWS:   "JSON_WS",
	mist.FormatSRT:      "SRT_SUBTITLE",
	mist.FormatWebVTT:   "WEBVTT",
	mist.FormatRTMP:     "RTMP",
	mist.FormatRTSP:     "RTSP",
	mist.FormatSRTPull:  "SRT",
	mist.FormatDTSC:     "DTSC",
	mist.FormatMistHTML: "MIST_HTML",
}

var formatsByOutputKey = func() map[string]mist.FormatID {
	out := make(map[string]mist.FormatID, len(outputKeys))
	for id, key := range outputKeys {
		out[key] = id
	}
	return out
}()

// OutputKey is the ViewerEndpoint.outputs key of a format, "" for an id the
// registry does not know.
func OutputKey(id mist.FormatID) string { return outputKeys[id] }

// FormatForOutputKey maps an outputs key back to its format; keys compare
// case-insensitively.
func FormatForOutputKey(key string) (mist.FormatID, bool) {
	id, ok := formatsByOutputKey[strings.ToUpper(strings.TrimSpace(key))]
	return id, ok
}

// EndpointProtocol is the ViewerEndpoint.protocol of a URL of this format:
// its outputs key in lower case, which players map like the key itself.
func EndpointProtocol(id mist.FormatID) string { return strings.ToLower(OutputKey(id)) }

// ParseProtocol maps a requested placement protocol to the format it names.
// It accepts format ids and registry aliases, which cover the names
// mist.PlaybackProtocol returns; Auto maps to ("", true). mews_webm and other
// names the registry does not know are refused.
func ParseProtocol(protocol string) (mist.FormatID, bool) {
	if strings.EqualFold(strings.TrimSpace(protocol), Auto) {
		return "", true
	}
	return mist.ParseFormat(protocol)
}

// WireProtocol is the placement protocol a request for this format carries
// between cells. LL-HLS and MSS keep the names Foghorn sent before the
// registry (cmaf, smoothstreaming), which both older and current cells
// resolve; every other format travels as its id.
func WireProtocol(id mist.FormatID) string {
	switch id {
	case mist.FormatLLHLS:
		return "cmaf"
	case mist.FormatMSS:
		return "smoothstreaming"
	}
	return string(id)
}

// AutoPrimary is the first auto format among advertised outputs: the primary
// of an unpinned request whose prepared format is not advertised for the
// stream's tracks.
func AutoPrimary(outputs map[string]*sharedpb.OutputEndpoint) (mist.FormatID, bool) {
	for _, candidate := range autoFormats {
		if outputs[OutputKey(candidate)] != nil {
			return candidate, true
		}
	}
	return "", false
}

// Resolve resolves a requested placement protocol on a node: the URL of the
// format it names, or for Auto of the first auto format the node serves. It
// returns "" when the node does not serve it or the protocol is unknown.
func Resolve(catalog mist.PlaybackFormatCatalog, publicBase, protocol, streamName string) string {
	id, ok := ParseProtocol(protocol)
	if !ok {
		return ""
	}
	if id != "" {
		return ResolveFormat(catalog, publicBase, id, streamName)
	}
	for _, candidate := range autoFormats {
		if endpoint := ResolveFormat(catalog, publicBase, candidate, streamName); endpoint != "" {
			return endpoint
		}
	}
	return ""
}

// ResolveFormat resolves one format on a node, or "" when the node does not
// serve it.
func ResolveFormat(catalog mist.PlaybackFormatCatalog, publicBase string, id mist.FormatID, streamName string) string {
	entry, ok := catalog.Lookup(id)
	if !ok {
		return ""
	}
	return entry.ResolveURL(publicBase, streamName)
}

// Advertise lists the formats a node serves that Mist would play for these
// tracks, each resolved for the stream. nil tracks are unknown and keep every
// format; live leaves out VoD-only formats. The node's player script is listed
// next to its HTML page.
func Advertise(catalog mist.PlaybackFormatCatalog, publicBase, streamName string, tracks []mist.PlaybackTrack, live bool) map[string]*sharedpb.OutputEndpoint {
	outputs := make(map[string]*sharedpb.OutputEndpoint, len(catalog)+1)
	for _, entry := range catalog {
		key := OutputKey(entry.Format)
		if key == "" || !entry.Playable(tracks, live) {
			continue
		}
		endpoint := entry.ResolveURL(publicBase, streamName)
		if endpoint == "" {
			continue
		}
		outputs[key] = &sharedpb.OutputEndpoint{Protocol: key, Url: endpoint, Capabilities: Capabilities(entry.Format, live)}
	}
	if html := outputs[OutputKey(mist.FormatMistHTML)]; html != nil {
		if page, err := url.Parse(html.Url); err == nil {
			outputs[PlayerJSKey] = &sharedpb.OutputEndpoint{
				Protocol: PlayerJSKey, Url: page.ResolveReference(&url.URL{Path: "player.js"}).String(),
				Capabilities: Capabilities(mist.FormatMistHTML, live),
			}
		}
	}
	return outputs
}

// Capabilities describes what a player can do with a format's output.
func Capabilities(id mist.FormatID, live bool) *sharedpb.OutputCapability {
	caps := &sharedpb.OutputCapability{SupportsSeek: !live, SupportsQualitySwitch: true, HasAudio: true, HasVideo: true}
	format, _ := mist.LookupFormat(id)
	switch {
	case id == mist.FormatWHEP:
		caps.SupportsQualitySwitch, caps.SupportsSeek = false, false
	case id == mist.FormatMP4 || id == mist.FormatFMP4 || id == mist.Format3GP || id == mist.FormatWebM || id == mist.FormatMKV:
		caps.SupportsQualitySwitch, caps.SupportsSeek = false, true
	case strings.HasPrefix(format.MIME, "audio/"):
		caps.SupportsQualitySwitch, caps.HasVideo = false, false
	case id == mist.FormatOGG:
		caps.SupportsQualitySwitch = false
	case id == mist.FormatH264 || id == mist.FormatH264WS:
		caps.SupportsQualitySwitch, caps.HasAudio = false, false
	case format.Kind == mist.KindImage:
		caps.SupportsQualitySwitch, caps.SupportsSeek, caps.HasAudio = false, false, false
	case format.Kind == mist.KindMetadata || format.Kind == mist.KindSubtitle:
		caps.SupportsQualitySwitch, caps.SupportsSeek, caps.HasAudio, caps.HasVideo = false, false, false, false
	}
	return caps
}

// ParseRequest maps a /play format name, and in the "<id>/<name>/<manifest>"
// form its manifest, to the requested format. The name is a format id or
// registry alias, or the first segment of a registry path prefix ("cmaf",
// "dynamic"), which the manifest then decides between. An empty name, "any"
// or "all" without a manifest requests no format (""). ok is false when the
// request names no registry format or the manifest belongs to another.
func ParseRequest(name, manifest string) (id mist.FormatID, ok bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "any" || name == "all" {
		name = ""
	}
	if manifest == "" {
		if name == "" {
			return "", true
		}
		return mist.ParseFormat(name)
	}
	if strings.ContainsAny(manifest, "\\?#") || strings.HasPrefix(manifest, "/") {
		return "", false
	}
	for _, segment := range strings.Split(manifest, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", false
		}
	}
	named, namedOK := mist.ParseFormat(name)
	for _, f := range mist.Formats() {
		if !manifestSelects(f, manifest) {
			continue
		}
		switch {
		case name == "",
			namedOK && named == f.ID,
			prefixSegment(f.PathPrefix) == name:
			return f.ID, true
		}
	}
	return "", false
}

// manifestSelects reports whether a requested manifest names a manifest of
// this format: the same file name or extension as the last segment of its
// path, for a format whose path lies under its path prefix.
func manifestSelects(f mist.Format, manifest string) bool {
	if f.PathPrefix == "" || f.Transport != mist.TransportHTTP || !strings.HasPrefix(f.Path, f.PathPrefix) {
		return false
	}
	want := path.Base(f.Path)
	got := path.Base(manifest)
	if ext := path.Ext(want); ext != "" {
		return path.Ext(got) == ext
	}
	return got == want
}

// prefixSegment is the first segment of a Mist path prefix: "cmaf" for
// "/cmaf/$/".
func prefixSegment(prefix string) string {
	segment, _, _ := strings.Cut(strings.TrimPrefix(prefix, "/"), "/")
	if segment == "$" {
		return ""
	}
	return segment
}

// Tracks converts a stream's known tracks for playability. It returns nil,
// which means unknown, when no track has a codec.
func Tracks[T any](in []T, codecType func(T) (codec, trackType string)) []mist.PlaybackTrack {
	var out []mist.PlaybackTrack
	for _, track := range in {
		codec, trackType := codecType(track)
		if codec == "" {
			continue
		}
		switch strings.ToLower(trackType) {
		case "video", "audio", "meta":
			trackType = strings.ToLower(trackType)
		default:
			trackType = "meta"
		}
		out = append(out, mist.PlaybackTrack{Type: trackType, Codec: codec})
	}
	return out
}
