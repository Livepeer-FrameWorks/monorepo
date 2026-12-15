package playbackformat

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

const testBase = "https://edge.example/view/"

// legacyOutputs is a sidecar's outputs map before Mist 820d4ef7e: WebRTC on its
// own UDP port, WSRaw as http, no JPG path.
var legacyOutputs = map[string]any{
	"HTTP": "http://HOST:8080/$.html", "HLS": "http://HOST:8080/hls/$/index.m3u8", "CMAF": "http://HOST:8080/cmaf/$/",
	"EBML": "http://HOST:8080/$.webm", "frameworks:native-matroska": "http://HOST:8080/$.mkv",
	"MP4 progressive": "http://HOST:8080/$.mp4", "MP4 WebSocket": "ws://HOST:8080/$.mp4", "HTTPTS": "http://HOST:8080/$.ts",
	"MP3": "http://HOST:8080/$.mp3", "SubRip": "http://HOST:8080/$.srt", "WSRaw": "http://HOST:8080/$.raw",
	"WebRTC": "ws://HOST:18203/webrtc/$", "RTSP": "rtsp://HOST:5554/$", "DTSC": "dtsc://HOST/$", "TSSRT": "srt://HOST:8889?streamid=$",
}

// currentOutputs is the same node after Mist 820d4ef7e: WebRTC and WSRaw on
// the HTTP port as ws, JPG under its first url_rel.
func currentOutputs() map[string]any {
	out := map[string]any{}
	for key, value := range legacyOutputs {
		out[key] = value
	}
	out["WebRTC"] = "ws://HOST:8080/webrtc/$"
	out["WSRaw"] = "ws://HOST:8080/$.raw"
	out["JPG"] = "http://HOST:8080/$.jpg"
	return out
}

// Old and new Mist outputs map values must advertise the same URLs for every
// format a legacy node offered, so a mixed fleet behaves the same.
func TestLegacyNodesAdvertiseSameURLsAcrossMistOutputsMapVersions(t *testing.T) {
	old := Advertise(mist.NodePlaybackFormats(nil, legacyOutputs), testBase, "live+x", nil, true)
	current := Advertise(mist.NodePlaybackFormats(nil, currentOutputs()), testBase, "live+x", nil, true)
	want := map[string]string{
		"MIST_HTML":   "https://edge.example/view/live+x.html",
		"HLS":         "https://edge.example/view/hls/live+x/index.m3u8",
		"HLS_CMAF":    "https://edge.example/view/cmaf/live+x/index.m3u8",
		"DASH":        "https://edge.example/view/cmaf/live+x/index.mpd",
		"WEBM":        "https://edge.example/view/live+x.webm",
		"MKV":         "https://edge.example/view/live+x.mkv",
		"MP4":         "https://edge.example/view/live+x.mp4",
		"MEWS":        "wss://edge.example/view/live+x.mp4",
		"TS":          "https://edge.example/view/live+x.ts",
		"RAW_WS":      "wss://edge.example/view/live+x.raw",
		"MIST_WEBRTC": "wss://edge.example/view/webrtc/live+x",
		"WHEP":        "https://edge.example/view/whep/live+x",
		"WEBVTT":      "https://edge.example/view/live+x.webvtt",
		"RTSP":        "rtsp://edge.example:5554/live+x",
		"DTSC":        "dtsc://edge.example:4200/live+x",
	}
	for name, got := range map[string]map[string]*sharedpb.OutputEndpoint{"pre-820d4ef7e": old, "820d4ef7e": current} {
		for key, url := range want {
			if got[key].GetUrl() != url {
				t.Errorf("%s %s = %q, want %q", name, key, got[key].GetUrl(), url)
			}
		}
		if got["MEWS_WEBM"] != nil {
			t.Errorf("%s advertises MEWS_WEBM, which Mist never serves", name)
		}
	}
}

// A node with a typed catalog is resolved from that catalog, never from its
// outputs map, and every registry id D's admission sends resolves by lookup.
func TestTypedCatalogResolvesRegistryIDsByLookup(t *testing.T) {
	typed := &commonpb.PlaybackFormatCatalog{}
	for _, f := range mist.Formats() {
		url := "http://HOST:8080" + f.Path
		switch f.Handler {
		case "ws":
			url = "ws://HOST:8080" + f.Path
		case "rtmp", "rtsp", "dtsc":
			url = f.Handler + "://HOST:9000" + f.Path
		case "srt":
			url = "srt://HOST:8889" + f.Path
		}
		typed.Formats = append(typed.Formats, &commonpb.PlaybackFormat{Format: string(f.ID), Connector: f.Connector, Url: url})
	}
	catalog := mist.NodePlaybackFormats(typed, map[string]any{"HLS": "http://HOST:1/unrelated/$/x.m3u8"})
	for _, f := range mist.Formats() {
		if Resolve(catalog, testBase, string(f.ID), "live+x") == "" {
			t.Errorf("registry id %s does not resolve on a node that serves it", f.ID)
		}
	}
	if got := Resolve(catalog, testBase, "srt", "live+x"); got != "https://edge.example/view/live+x.srt" {
		t.Errorf("srt resolves to %q, want SubRip subtitles", got)
	}
	if got := Resolve(catalog, testBase, "srt_pull", "live+x"); got != "srt://edge.example:8889?streamid=live%2Bx" {
		t.Errorf("srt_pull resolves to %q", got)
	}
	for _, unknown := range []string{"mews_webm", "bogus", ""} {
		if got := Resolve(catalog, testBase, unknown, "live+x"); got != "" {
			t.Errorf("%q resolves to %q", unknown, got)
		}
	}
	if got := Resolve(catalog, testBase, Auto, "live+x"); got != "https://edge.example/view/hls/live+x/index.m3u8" {
		t.Errorf("auto resolves to %q, want HLS first", got)
	}
}

// Placement and advertising read one catalog: every format placement
// resolves is advertised under the same URL (WEBVTT was resolvable but
// unadvertised, so its prepared endpoint never bound).
func TestEveryPlaceableFormatIsAdvertisedUnderTheSameURL(t *testing.T) {
	catalog := mist.NodePlaybackFormats(nil, currentOutputs())
	outputs := Advertise(catalog, testBase, "live+x", nil, true)
	for _, f := range mist.Formats() {
		placed := ResolveFormat(catalog, testBase, f.ID, "live+x")
		if placed == "" {
			continue
		}
		if outputs[OutputKey(f.ID)].GetUrl() != placed {
			t.Errorf("%s placed at %q but advertised %q", f.ID, placed, outputs[OutputKey(f.ID)].GetUrl())
		}
	}
	if outputs[PlayerJSKey].GetUrl() != "https://edge.example/view/player.js" {
		t.Errorf("player.js = %q", outputs[PlayerJSKey].GetUrl())
	}
}

// Advertising never invents formats the node did not report.
func TestAdvertiseDoesNotInventProgressiveSupport(t *testing.T) {
	outputs := Advertise(mist.NodePlaybackFormats(nil, map[string]any{
		"HTTP": "https://edge/view/$.html", "HLS": "https://edge/view/hls/$/index.m3u8",
	}), "https://edge/view", "live+source", nil, true)
	for _, key := range []string{"MP4", "MEWS", "WEBM", "DASH", "MKV"} {
		if outputs[key] != nil {
			t.Errorf("HTTP listener invented %s", key)
		}
	}
	if outputs["HLS"] == nil || outputs[PlayerJSKey] == nil {
		t.Fatalf("observed HLS and player script must stay: %v", outputs)
	}
}

func typedEntry(id mist.FormatID, codecs mist.CodecSets, noLive bool) *commonpb.PlaybackFormat {
	f, _ := mist.LookupFormat(id)
	entry := mist.PlaybackFormatCatalog{{Format: id, Connector: f.Connector, URL: "http://HOST:8080" + f.Path, Codecs: codecs, NoLive: noLive}}
	return entry.Proto().Formats[0]
}

// Only formats Mist would play for the stream's tracks are advertised;
// VoD-only formats are left out live; unknown tracks keep everything.
func TestAdvertiseFiltersByPlayability(t *testing.T) {
	typed := &commonpb.PlaybackFormatCatalog{Formats: []*commonpb.PlaybackFormat{
		typedEntry(mist.FormatHLS, mist.CodecSets{{{"H264", "HEVC"}, {"AAC", "MP3"}}}, false),
		typedEntry(mist.FormatMP3, mist.CodecSets{{{"MP3"}}}, false),
		typedEntry(mist.FormatJPG, mist.CodecSets{{{"JPEG", "H264"}}}, false),
		typedEntry(mist.FormatOGG, mist.CodecSets{{{"theora"}, {"vorbis", "opus"}}}, true),
	}}
	catalog := mist.NodePlaybackFormats(typed, nil)
	audioOnly := []mist.PlaybackTrack{{Type: "audio", Codec: "AAC"}}
	got := Advertise(catalog, testBase, "live+x", audioOnly, true)
	if got["HLS"] == nil {
		t.Error("HLS plays AAC and must be advertised")
	}
	for _, key := range []string{"MP3", "JPG", "OGG"} {
		if got[key] != nil {
			t.Errorf("%s advertised for an AAC-only live stream", key)
		}
	}
	vod := Advertise(catalog, testBase, "vod+x", []mist.PlaybackTrack{{Type: "audio", Codec: "opus"}}, false)
	if vod["OGG"] == nil {
		t.Error("OGG plays opus VoD and must be advertised")
	}
	unknown := Advertise(catalog, testBase, "live+x", nil, true)
	for _, key := range []string{"HLS", "MP3", "JPG"} {
		if unknown[key] == nil {
			t.Errorf("%s dropped though the tracks are unknown", key)
		}
	}
	if unknown["OGG"] != nil {
		t.Error("VoD-only OGG advertised live")
	}
}

func TestParseRequest(t *testing.T) {
	cases := []struct {
		name, manifest string
		want           mist.FormatID
		ok             bool
	}{
		{"", "", "", true},
		{"any", "", "", true},
		{"m3u8", "", mist.FormatHLS, true},
		{"whep", "", mist.FormatWHEP, true},
		{"webrtc", "", mist.FormatWebRTC, true},
		{"mkv", "", mist.FormatMKV, true},
		{"mp3", "", mist.FormatMP3, true},
		{"srt", "", mist.FormatSRT, true},
		{"srt_pull", "", mist.FormatSRTPull, true},
		{"html", "", mist.FormatMistHTML, true},
		{"mews_webm", "", "", false},
		{"progressive", "", "", false},
		{"hls", "index.m3u8", mist.FormatHLS, true},
		{"cmaf", "index.m3u8", mist.FormatLLHLS, true},
		{"cmaf", "index.mpd", mist.FormatDASH, true},
		{"cmaf", "Manifest", mist.FormatMSS, true},
		{"dynamic", "manifest.f4m", mist.FormatHDS, true},
		{"", "index.mpd", mist.FormatDASH, true},
		{"hls", "index.mpd", "", false},
		{"hls", "../index.m3u8", "", false},
		{"hls", "/index.m3u8", "", false},
		{"mp4", "index.m3u8", "", false},
	}
	for _, tc := range cases {
		got, ok := ParseRequest(tc.name, tc.manifest)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseRequest(%q, %q) = (%q, %v), want (%q, %v)", tc.name, tc.manifest, got, ok, tc.want, tc.ok)
		}
	}
}

func TestOutputKeysCoverTheRegistryOnce(t *testing.T) {
	seen := map[string]mist.FormatID{}
	for _, f := range mist.Formats() {
		key := OutputKey(f.ID)
		if key == "" {
			t.Errorf("%s has no outputs key", f.ID)
			continue
		}
		if other, dup := seen[key]; dup {
			t.Errorf("%s and %s share key %s", f.ID, other, key)
		}
		seen[key] = f.ID
		if back, ok := FormatForOutputKey(key); !ok || back != f.ID {
			t.Errorf("key %s maps back to %s", key, back)
		}
		if id, ok := ParseProtocol(WireProtocol(f.ID)); !ok || id != f.ID {
			t.Errorf("wire protocol %s of %s parses as %s", WireProtocol(f.ID), f.ID, id)
		}
	}
}
