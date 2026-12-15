package handlers

import (
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/playbackformat"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

func TestAppendManifestPath(t *testing.T) {
	tests := []struct {
		name         string
		redirectURL  string
		manifestPath string
		want         string
	}{
		{
			// HLS output is already a complete manifest URL: must NOT double-append.
			name:         "hls complete url is left untouched",
			redirectURL:  "https://edge.example.com/view/hls/stream/index.m3u8",
			manifestPath: "index.m3u8",
			want:         "https://edge.example.com/view/hls/stream/index.m3u8",
		},
		{
			// CMAF output is a bare container dir: LL-HLS manifest gets appended.
			name:         "cmaf base dir gets m3u8 appended",
			redirectURL:  "https://edge.example.com/view/cmaf/stream/",
			manifestPath: "index.m3u8",
			want:         "https://edge.example.com/view/cmaf/stream/index.m3u8",
		},
		{
			// Same CMAF base dir serves DASH via the .mpd manifest path.
			name:         "cmaf base dir gets mpd appended",
			redirectURL:  "https://edge.example.com/view/cmaf/stream/",
			manifestPath: "index.mpd",
			want:         "https://edge.example.com/view/cmaf/stream/index.mpd",
		},
		{
			// Smooth Streaming manifest (no extension) under the CMAF container.
			name:         "cmaf base dir gets Manifest appended",
			redirectURL:  "https://edge.example.com/view/cmaf/stream/",
			manifestPath: "Manifest",
			want:         "https://edge.example.com/view/cmaf/stream/Manifest",
		},
		{
			// Progressive MP4 has no manifest path; URL is returned unchanged.
			name:         "no manifest path returns url unchanged",
			redirectURL:  "https://edge.example.com/view/stream.mp4",
			manifestPath: "",
			want:         "https://edge.example.com/view/stream.mp4",
		},
		{
			// Query string on the resolved output must be preserved, with the
			// manifest segment landing on the path (never after the query).
			name:         "query string preserved on bare dir",
			redirectURL:  "https://edge.example.com/view/cmaf/stream/?token=abc",
			manifestPath: "index.mpd",
			want:         "https://edge.example.com/view/cmaf/stream/index.mpd?token=abc",
		},
		{
			// Already-complete manifest with a query is left untouched.
			name:         "complete manifest with query untouched",
			redirectURL:  "https://edge.example.com/view/hls/stream/index.m3u8?token=abc",
			manifestPath: "index.m3u8",
			want:         "https://edge.example.com/view/hls/stream/index.m3u8?token=abc",
		},
		{
			// Protocol-relative output URL (no scheme) is handled.
			name:         "protocol relative base dir",
			redirectURL:  "//edge.example.com:18090/view/cmaf/live+titan/",
			manifestPath: "index.mpd",
			want:         "//edge.example.com:18090/view/cmaf/live+titan/index.mpd",
		},
		{
			// Base without trailing slash still gets a single separator.
			name:         "missing trailing slash gets single separator",
			redirectURL:  "https://edge.example.com/view/cmaf/stream",
			manifestPath: "index.mpd",
			want:         "https://edge.example.com/view/cmaf/stream/index.mpd",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := appendManifestPath(tt.redirectURL, tt.manifestPath)
			if got != tt.want {
				t.Fatalf("appendManifestPath(%q, %q) = %q, want %q", tt.redirectURL, tt.manifestPath, got, tt.want)
			}
		})
	}
}

func TestParsePlaybackPath(t *testing.T) {
	tests := []struct {
		name                             string
		path                             string
		wantKey, wantProto, wantManifest string
	}{
		{"bare viewkey", "vk", "vk", "", ""},
		{"leading slash stripped", "/vk", "vk", "", ""},
		{"dot protocol", "vk.mp4", "vk", "mp4", ""},
		{"segment protocol + manifest", "vk/hls/index.m3u8", "vk", "hls", "index.m3u8"},
		{"cmaf dash manifest", "vk/cmaf/index.mpd", "vk", "cmaf", "index.mpd"},
		{"cmaf hls manifest", "vk/cmaf/index.m3u8", "vk", "cmaf", "index.m3u8"},
		{"html embed has no manifest", "vk.html", "vk", "html", ""},
		{"empty path -> empty key", "", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, p, m := parsePlaybackPath(tt.path)
			if k != tt.wantKey || p != tt.wantProto || m != tt.wantManifest {
				t.Fatalf("parsePlaybackPath(%q) = (%q,%q,%q), want (%q,%q,%q)",
					tt.path, k, p, m, tt.wantKey, tt.wantProto, tt.wantManifest)
			}
		})
	}
}

// matroskaPlaybackOutputs is the Helmsman catalog of an edge whose Mist EBML
// connector declares the url_match list Mist sends; native adds "/$.mkv".
func matroskaPlaybackOutputs(t *testing.T, base string, native bool) map[string]any {
	t.Helper()
	reported := map[string]any{
		"HTTP": base + "/$.html", "EBML": base + "/$.webm",
		"HLS": base + "/hls/$/index.m3u8", "MP4": base + "/$.mp4",
	}
	matches := []any{"/$.webm"}
	if native {
		matches = append(matches, "/$.mkv")
	}
	inventory := map[string]any{
		"config_backup": map[string]any{"config": map[string]any{
			"protocols": []any{map[string]any{"connector": "HTTP"}, map[string]any{"connector": "EBML"}},
		}},
		"capabilities": map[string]any{"connectors": map[string]any{
			"HTTP": map[string]any{},
			"EBML": map[string]any{"deps": "HTTP", "url_rel": "/$.webm", "url_match": matches},
		}},
	}
	catalog, err := mist.PlaybackOutputCatalog(reported, inventory)
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

// An explicit MKV request resolves only to the node's native Matroska output,
// never to the EBML WebM URL, and a node without one answers no MKV.
func TestMatroskaRedirectUsesDistinctAdvertisedOutput(t *testing.T) {
	const base = "https://edge.example/view"
	advertise := func(native bool) map[string]*sharedpb.OutputEndpoint {
		return playbackformat.Advertise(mist.NodePlaybackFormats(nil, matroskaPlaybackOutputs(t, base, native)), base, "chapter", nil, false)
	}
	for _, primary := range []struct{ protocol, url string }{
		{"hls", base + "/hls/chapter/index.m3u8"},
		{"mkv", base + "/chapter.mkv"},
	} {
		endpoint := &sharedpb.ViewerEndpoint{Protocol: primary.protocol, Url: primary.url, Outputs: advertise(true)}
		if output := endpoint.Outputs["MKV"]; output == nil || output.GetProtocol() != "MKV" || output.GetUrl() != base+"/chapter.mkv" {
			t.Errorf("primary %s: native MKV output missing or mislabeled: %v", primary.protocol, output)
		}
		for format, want := range map[mist.FormatID]string{
			mist.FormatMKV: base + "/chapter.mkv", mist.FormatWebM: base + "/chapter.webm", mist.FormatMP4: base + "/chapter.mp4",
			mist.FormatHLS: base + "/hls/chapter/index.m3u8", mist.FormatMistHTML: base + "/chapter.html",
		} {
			if got := resolvedViewerProtocolURL(endpoint, format); got != want {
				t.Errorf("primary %s: %s redirect = %q, want %q", primary.protocol, format, got, want)
			}
		}
	}
	endpoint := &sharedpb.ViewerEndpoint{Protocol: "hls", Url: base + "/hls/chapter/index.m3u8", Outputs: advertise(false)}
	if got := resolvedViewerProtocolURL(endpoint, mist.FormatMKV); got != "" {
		t.Errorf("MKV request without a native output substituted %q", got)
	}
}

// An endpoint already carries its playback session when the redirect handler appends
// the manifest path, so the manifest segment must land on the path and the
// session stay in the query.
func TestManifestPathKeepsViewerSession(t *testing.T) {
	url := control.AppendViewerSessionParam("https://edge/view/cmaf/s/", "viewer-123")
	url = appendManifestPath(url, "index.mpd")
	want := "https://edge/view/cmaf/s/index.mpd?tkn=viewer-123"
	if url != want {
		t.Fatalf("ordering = %q, want %q", url, want)
	}
}

func TestIsManifestPath(t *testing.T) {
	manifest := []string{
		"/view/hls/stream/index.m3u8",
		"/view/cmaf/stream/index.mpd",
		"/view/dynamic/manifest.f4m",
		"/view/cmaf/stream/Manifest",
	}
	for _, p := range manifest {
		if !isManifestPath(p) {
			t.Errorf("isManifestPath(%q) = false, want true", p)
		}
	}

	base := []string{
		"/view/cmaf/stream/",
		"/view/cmaf/stream",
		"",
		"/view/stream.mp4",
	}
	for _, p := range base {
		if isManifestPath(p) {
			t.Errorf("isManifestPath(%q) = true, want false", p)
		}
	}
}
