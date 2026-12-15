package control

import (
	"testing"

	"frameworks/api_balancing/internal/playbackformat"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

var formatsTestOutputs = map[string]any{
	"HTTP": "http://HOST:8080/$.html", "HLS": "http://HOST:8080/hls/$/index.m3u8", "EBML": "http://HOST:8080/$.webm",
	"frameworks:native-matroska": "http://HOST:8080/$.mkv", "MP3": "http://HOST:8080/$.mp3",
	"SubRip": "http://HOST:8080/$.srt", "MP4 progressive": "http://HOST:8080/$.mp4",
}

// The advertised catalog lists what the node serves (MP3, WebVTT, SubRip)
// and nothing Mist never serves (MEWS_WEBM).
func TestAdvertisedCatalogListsServedFormatsOnly(t *testing.T) {
	typed := mist.PlaybackFormatCatalog{
		{Format: mist.FormatMP3, Connector: "MP3", URL: "http://HOST:8080/$.mp3"},
		{Format: mist.FormatSRT, Connector: "SubRip", URL: "http://HOST:8080/$.srt"},
		{Format: mist.FormatWebVTT, Connector: "SubRip", URL: "http://HOST:8080/$.webvtt"},
		{Format: mist.FormatWebM, Connector: "EBML", URL: "http://HOST:8080/$.webm"},
	}
	got := playbackformat.Advertise(mist.NodePlaybackFormats(typed.Proto(), formatsTestOutputs), "https://edge.example/view/", "live+x", nil, true)
	for _, key := range []string{"MP3", "WEBVTT", "SRT_SUBTITLE"} {
		if got[key] == nil {
			t.Errorf("%s not advertised", key)
		}
	}
	if got["MEWS_WEBM"] != nil {
		t.Errorf("MEWS_WEBM advertised: %s", got["MEWS_WEBM"].Url)
	}
}

// A pinned MKV placement prepares the .mkv URL, not the EBML .webm one.
func TestMKVPlacementEndpointIsNativeMatroska(t *testing.T) {
	catalog := mist.NodePlaybackFormats(nil, formatsTestOutputs)
	if got := playbackformat.Resolve(catalog, "https://edge.example/view/", "mkv", "live+x"); got != "https://edge.example/view/live+x.mkv" {
		t.Fatalf("mkv placement endpoint = %q", got)
	}
}

// An artifact's primary is the requested format when pinned, else its stored
// format, else the auto order, else the player page.
func TestArtifactPrimaryFollowsRequestThenStoredFormat(t *testing.T) {
	outputs := playbackformat.Advertise(mist.NodePlaybackFormats(nil, formatsTestOutputs), "https://edge.example/view/", "vod+x", nil, false)
	cases := []struct {
		requested mist.FormatID
		stored    string
		want      mist.FormatID
		ok        bool
	}{
		{"", "mp4", mist.FormatMP4, true},
		{"", "mkv", mist.FormatMKV, true},
		{"", "", mist.FormatHLS, true},
		{"", "flv", mist.FormatHLS, true},
		{mist.FormatWebM, "mp4", mist.FormatWebM, true},
		{mist.FormatDASH, "mp4", "", false},
		{mist.FormatMP3, "mp4", "", false},
	}
	for _, tc := range cases {
		got, ok := selectPrimaryArtifactFormat(outputs, tc.requested, tc.stored)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("requested %q stored %q: (%q, %v), want (%q, %v)", tc.requested, tc.stored, got, ok, tc.want, tc.ok)
		}
	}
	page := playbackformat.Advertise(mist.NodePlaybackFormats(nil, map[string]any{"HTTP": "http://HOST:8080/$.html"}), "https://edge.example/view/", "vod+x", nil, false)
	if got, ok := selectPrimaryArtifactFormat(page, "", "mp4"); !ok || got != mist.FormatMistHTML {
		t.Errorf("page-only node primary = (%q, %v)", got, ok)
	}
}
