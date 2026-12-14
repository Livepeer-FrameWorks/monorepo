package handlers

import (
	"testing"

	"frameworks/api_balancing/internal/control"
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

// normalizeProtocol is covered comprehensively in routing_helpers_test.go.

func TestFindProtocolURL(t *testing.T) {
	outputs := map[string]*sharedpb.OutputEndpoint{
		"HLS":      {Url: "https://edge/view/hls/s/index.m3u8"},
		"DASH":     {Url: "https://edge/view/dash/s/index.mpd"},
		"HLS_CMAF": {Url: "https://edge/view/cmaf/s/"},
		"WHEP":     {Url: "https://edge/webrtc/s"},
	}
	cases := map[string]string{
		"hls":  "https://edge/view/hls/s/index.m3u8", // exact-match wins over HLS_CMAF
		"dash": "https://edge/view/dash/s/index.mpd", // exact
		"cmaf": "https://edge/view/cmaf/s/",          // fuzzy: contains "cmaf"
		"whep": "https://edge/webrtc/s",              // fuzzy: contains "whep"
	}
	for proto, want := range cases {
		if got := findProtocolURL(outputs, proto); got != want {
			t.Errorf("findProtocolURL(%q) = %q, want %q", proto, got, want)
		}
	}
	if got := findProtocolURL(outputs, "bogus"); got != "" {
		t.Errorf("findProtocolURL(bogus) = %q, want empty", got)
	}

	// With no literal DASH output (Mist's default), "dash" falls back to the CMAF
	// container, which serves the .mpd manifest.
	cmafOnly := map[string]*sharedpb.OutputEndpoint{
		"HLS":      {Url: "https://edge/view/hls/s/index.m3u8"},
		"HLS_CMAF": {Url: "https://edge/view/cmaf/s/"},
	}
	if got := findProtocolURL(cmafOnly, "dash"); got != "https://edge/view/cmaf/s/" {
		t.Errorf("findProtocolURL(dash, cmaf-only) = %q, want CMAF base url", got)
	}

	// WHEP and Mist WebRTC use different signalling; when both exist, map
	// iteration order must not let one answer for the other.
	webrtcBoth := map[string]*sharedpb.OutputEndpoint{
		"WHEP":        {Url: "https://edge/webrtc/s"},
		"MIST_WEBRTC": {Url: "wss://edge/webrtc/s"},
	}
	for range 50 {
		if got := findProtocolURL(webrtcBoth, "webrtc"); got != "wss://edge/webrtc/s" {
			t.Fatalf("findProtocolURL(webrtc) = %q, want Mist WebRTC", got)
		}
		if got := findProtocolURL(webrtcBoth, "whep"); got != "https://edge/webrtc/s" {
			t.Fatalf("findProtocolURL(whep) = %q, want WHEP", got)
		}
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

// An explicit MKV request resolves only to the catalog's native Matroska
// output. Placement admits it through the EBML alias, whose listener URL is
// WebM, so the prepared primary URL must not answer for MKV.
func TestMatroskaRedirectUsesDistinctAdvertisedOutput(t *testing.T) {
	const base = "https://edge.example/view"
	for _, primary := range []struct{ protocol, url string }{
		{"hls", base + "/hls/chapter/index.m3u8"},
		{"mkv", base + "/chapter.webm"},
	} {
		endpoint := &sharedpb.ViewerEndpoint{
			Protocol: primary.protocol,
			Url:      primary.url,
			Outputs:  control.BuildAdvertisedPlaybackOutputs(base, matroskaPlaybackOutputs(t, base, true), "chapter", false),
		}
		if output := endpoint.Outputs["MKV"]; output == nil || output.GetProtocol() != "MKV" || output.GetUrl() != base+"/chapter.mkv" {
			t.Errorf("primary %s: native MKV output missing or mislabeled: %v", primary.protocol, output)
		}
		for _, protocol := range []string{"mkv", "matroska"} {
			if got := resolvedViewerProtocolURL(endpoint, protocol); got != base+"/chapter.mkv" {
				t.Errorf("primary %s: %s request redirected to %q", primary.protocol, protocol, got)
			}
		}
		for protocol, want := range map[string]string{
			"webm": base + "/chapter.webm", "mp4": base + "/chapter.mp4",
			"hls": base + "/hls/chapter/index.m3u8", "html": base + "/chapter.html",
		} {
			if got := resolvedViewerProtocolURL(endpoint, protocol); got != want {
				t.Errorf("primary %s: %s redirect = %q, want %q", primary.protocol, protocol, got, want)
			}
		}
		if output := endpoint.Outputs["MKV"]; output != nil {
			output.Url = base + "/chapter.html"
			if got := resolvedViewerProtocolURL(endpoint, "mkv"); got != "" {
				t.Errorf("primary %s: MKV request accepted a mislabeled player page: %q", primary.protocol, got)
			}
		}
		endpoint.Outputs = control.BuildAdvertisedPlaybackOutputs(base, matroskaPlaybackOutputs(t, base, false), "chapter", false)
		if got := resolvedViewerProtocolURL(endpoint, "mkv"); got != "" {
			t.Errorf("primary %s: MKV request without a native output substituted %q", primary.protocol, got)
		}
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
