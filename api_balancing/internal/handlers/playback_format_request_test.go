package handlers

import (
	"strings"
	"testing"

	"frameworks/api_balancing/internal/playbackformat"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

// redirectFor runs a /play request's format through the handler's path:
// ParseRequest, then the exact redirect.
func redirectFor(t *testing.T, endpoint *sharedpb.ViewerEndpoint, name, manifest string) (string, bool) {
	t.Helper()
	format, ok := playbackformat.ParseRequest(name, manifest)
	if !ok {
		return "", false
	}
	return resolvedViewerProtocolURL(endpoint, format), true
}

func outputsOf(urls map[string]string) map[string]*sharedpb.OutputEndpoint {
	out := make(map[string]*sharedpb.OutputEndpoint, len(urls))
	for key, url := range urls {
		out[key] = &sharedpb.OutputEndpoint{Protocol: key, Url: url}
	}
	return out
}

// /play/<artifact>/whep redirected to Mist's WebSocket WebRTC because the
// artifact path folded whep into webrtc.
func TestWHEPRequestRedirectsToWHEPWhenBothWebRTCOutputsExist(t *testing.T) {
	endpoint := &sharedpb.ViewerEndpoint{Protocol: "mist_html", Url: "https://e/view/x.html", Outputs: outputsOf(map[string]string{
		"MIST_WEBRTC": "wss://e/view/webrtc/x", "WHEP": "https://e/view/whep/x"})}
	for range 20 {
		if got, _ := redirectFor(t, endpoint, "whep", ""); got != "https://e/view/whep/x" {
			t.Fatalf("whep redirect = %q", got)
		}
		if got, _ := redirectFor(t, endpoint, "webrtc", ""); got != "wss://e/view/webrtc/x" {
			t.Fatalf("webrtc redirect = %q", got)
		}
	}
}

// /play/x.ts on a node without TS matched RTSP by substring.
func TestTSRequestNeverLandsOnAnotherFormat(t *testing.T) {
	endpoint := &sharedpb.ViewerEndpoint{Protocol: "hls", Url: "https://e/view/hls/x/index.m3u8", Outputs: outputsOf(map[string]string{
		"RTSP": "rtsp://e:5554/x", "DTSC": "dtsc://e:4200/x", "HLS": "https://e/view/hls/x/index.m3u8"})}
	for _, name := range []string{"ts", "mpegts"} {
		if got, ok := redirectFor(t, endpoint, name, ""); !ok || got != "" {
			t.Fatalf("%s redirect = %q (known %v), want 404", name, got, ok)
		}
	}
}

// MP3, FLAC, WAV and OGG were refused as unknown request names.
func TestAudioFormatsAreRequestable(t *testing.T) {
	endpoint := &sharedpb.ViewerEndpoint{Protocol: "hls", Url: "https://e/view/hls/x/index.m3u8", Outputs: outputsOf(map[string]string{
		"MP3": "https://e/view/x.mp3", "FLAC": "https://e/view/x.flac", "WAV": "https://e/view/x.wav", "OGG": "https://e/view/x.ogg"})}
	for name, want := range map[string]string{"mp3": "https://e/view/x.mp3", "flac": "https://e/view/x.flac", "wav": "https://e/view/x.wav", "ogg": "https://e/view/x.ogg"} {
		if got, ok := redirectFor(t, endpoint, name, ""); !ok || got != want {
			t.Errorf("%s redirect = %q (known %v), want %q", name, got, ok, want)
		}
	}
}

// Manifest-path requests pick the format by the manifest under the Mist
// path prefix the request names.
func TestManifestRequestsRedirectToTheirOwnManifest(t *testing.T) {
	endpoint := &sharedpb.ViewerEndpoint{Protocol: "hls", Url: "https://e/view/hls/x/index.m3u8", Outputs: outputsOf(map[string]string{
		"HLS": "https://e/view/hls/x/index.m3u8", "HLS_CMAF": "https://e/view/cmaf/x/index.m3u8", "DASH": "https://e/view/cmaf/x/index.mpd",
		"SMOOTHSTREAMING": "https://e/view/cmaf/x/Manifest", "HDS": "https://e/view/dynamic/x/manifest.f4m"})}
	for request, want := range map[[2]string]string{
		{"cmaf", "index.mpd"}: "https://e/view/cmaf/x/index.mpd", {"cmaf", "index.m3u8"}: "https://e/view/cmaf/x/index.m3u8",
		{"cmaf", "Manifest"}: "https://e/view/cmaf/x/Manifest", {"hls", "index.m3u8"}: "https://e/view/hls/x/index.m3u8",
		{"dynamic", "manifest.f4m"}: "https://e/view/dynamic/x/manifest.f4m",
	} {
		got, ok := redirectFor(t, endpoint, request[0], request[1])
		if !ok || appendManifestPath(got, request[1]) != want {
			t.Errorf("%v redirect = %q (known %v), want %q", request, got, ok, want)
		}
	}
	if _, ok := redirectFor(t, endpoint, "hls", "index.mpd"); ok {
		t.Error("an HLS request for a DASH manifest was accepted")
	}
}

// The dashboard links /play/<id>.<ext> for Mist paths /$.<ext> and
// /play/<id>/<dir><rest> for /<dir>/$<rest>. Each such link redirects to the
// format the path names, on a node that serves every format.
func TestDashboardPlayPathsRedirectToTheirFormat(t *testing.T) {
	outputs := map[string]*sharedpb.OutputEndpoint{}
	for _, f := range mist.Formats() {
		outputs[f.OutputKey] = &sharedpb.OutputEndpoint{Protocol: f.OutputKey, Url: "https://e/view/" + string(f.ID)}
	}
	endpoint := &sharedpb.ViewerEndpoint{Protocol: "hls", Url: outputs["HLS"].Url, Outputs: outputs}
	for _, f := range mist.Formats() {
		if f.Handler != "http" {
			continue
		}
		var path string
		switch {
		case strings.HasPrefix(f.Path, "/$."):
			path = "vid" + strings.TrimPrefix(f.Path, "/$")
		default:
			dir, rest, ok := strings.Cut(f.Path, "/$")
			if !ok {
				t.Fatalf("%s path %s has no stream placeholder", f.ID, f.Path)
			}
			path = "vid" + dir + rest
		}
		key, name, manifest := parsePlaybackPath(path)
		if key != "vid" {
			t.Errorf("%s: %s parsed view key %q", f.ID, path, key)
			continue
		}
		got, ok := redirectFor(t, endpoint, name, manifest)
		if !ok || got != outputs[f.OutputKey].Url {
			t.Errorf("%s: %s (name %q manifest %q) redirected to %q (known %v)", f.ID, path, name, manifest, got, ok)
		}
	}
}
