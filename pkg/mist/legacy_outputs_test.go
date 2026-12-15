package mist

import (
	"strings"
	"testing"
)

// The legacy adapter must offer exactly what ResolvePlaybackURL resolves from
// the same outputs map, under the same URL, and nothing it cannot resolve.
func TestLegacyPlaybackFormatCatalogMatchesResolvePlaybackURL(t *testing.T) {
	production, productionInventory := productionOutputFixture(t)
	productionCatalog, err := PlaybackOutputCatalog(production, productionInventory)
	if err != nil {
		t.Fatal(err)
	}
	captured := loadCapturedMist(t)
	capturedCatalog, err := PlaybackOutputCatalog(captured.Reported, captured.Inventory)
	if err != nil {
		t.Fatal(err)
	}
	maps := map[string]map[string]any{
		"production metrics only": production,
		"production catalog":      productionCatalog,
		"b6dfe876e catalog":       capturedCatalog,
		"pre-native-matroska": {
			"HTTP": "http://HOST:8080/$.html",
			"EBML": "http://HOST:8080/$.webm",
			"HLS":  "http://HOST:8080/hls/$/index.m3u8",
		},
		"webm and mkv aliases disagree": {
			"WEBM": "http://HOST:8080/$.webm",
			"MKV":  "http://HOST:8080/$.mkv",
		},
		"empty": {},
	}
	for name, outputs := range maps {
		t.Run(name, func(t *testing.T) {
			catalog := LegacyPlaybackFormatCatalog(outputs)
			for _, base := range []string{"https://edge.example/view/", "http://192.0.2.7:8080"} {
				for _, stream := range []string{"live+abc", "vod+a b"} {
					for _, f := range Formats() {
						var want string
						if f.ID == FormatMKV {
							want = ResolveNativeMatroskaPlaybackURL(outputs, base, stream)
						} else if f.Connector == "JPG" {
							if page := ResolvePlaybackURL(outputs, base, "mist_html", stream); hasReportedListener(outputs, "JPG") && strings.HasSuffix(page, ".html") {
								want = strings.TrimSuffix(page, ".html") + strings.TrimPrefix(f.Path, "/$")
							}
						} else if protocol, ok := legacyFormatProtocols[f.ID]; ok {
							want = ResolvePlaybackURL(outputs, base, protocol, stream)
						}
						entry, offered := catalog.Lookup(f.ID)
						got := ""
						if offered {
							got = entry.ResolveURL(base, stream)
						}
						if got != want {
							t.Errorf("%s at %s for %q: adapter %q (offered %v), ResolvePlaybackURL %q", f.ID, base, stream, got, offered, want)
						}
						if offered && entry.Connector != f.Connector {
							t.Errorf("%s: connector %s, want %s", f.ID, entry.Connector, f.Connector)
						}
					}
				}
			}
			for _, entry := range catalog {
				if entry.Codecs != nil || entry.NoLive {
					t.Errorf("%s: a legacy map carries no codecs or VoD-only flag", entry.Format)
				}
			}
		})
	}
	for _, id := range []FormatID{FormatMP3, FormatFLAC, FormatWAV, FormatOGG, FormatFMP4, Format3GP, FormatJSON, FormatSRT} {
		if _, ok := LegacyPlaybackFormatCatalog(capturedCatalog).Lookup(id); ok {
			t.Errorf("%s is not resolvable from a legacy outputs map and must not be offered", id)
		}
	}
	// JPG snapshots were admitted through the HTTP listener before the typed
	// catalog; a legacy node reporting the JPG connector keeps offering them.
	for id, want := range map[FormatID]string{FormatJPG: "https://edge.example/view/live+x.jpg", FormatMJPG: "https://edge.example/view/live+x.mjpg"} {
		entry, ok := LegacyPlaybackFormatCatalog(production).Lookup(id)
		if got := entry.ResolveURL("https://edge.example/view/", "live+x"); !ok || got != want {
			t.Errorf("legacy %s: %q (offered %v), want %q", id, got, ok, want)
		}
		if _, ok := LegacyPlaybackFormatCatalog(maps["pre-native-matroska"]).Lookup(id); ok {
			t.Errorf("a node that never reported JPG must not offer %s", id)
		}
	}
	if _, ok := LegacyPlaybackFormatCatalog(maps["pre-native-matroska"]).Lookup(FormatMKV); ok {
		t.Error("a node that never reported native Matroska must not offer mkv")
	}
}

// For every format both catalogs offer, a node's typed catalog resolves to
// the URL its legacy outputs map resolved to, so switching a node to the
// typed catalog moves no viewer. On the real b6dfe876e capture the typed
// catalog also offers every format the legacy map offered; the production
// fixture's capabilities are trimmed (no WebRTC method types or url_prefix),
// so only its URLs are compared.
func TestPlaybackFormatCatalogKeepsLegacyURLs(t *testing.T) {
	captured := loadCapturedMist(t)
	production, productionInventory := productionOutputFixture(t)
	for _, tc := range []struct {
		name                string
		reported, inventory map[string]any
		complete            bool
	}{
		{"b6dfe876e", captured.Reported, captured.Inventory, true},
		{"production", production, productionInventory, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outputs, err := PlaybackOutputCatalog(tc.reported, tc.inventory)
			if err != nil {
				t.Fatal(err)
			}
			typed, err := BuildPlaybackFormatCatalog(tc.reported, tc.inventory)
			if err != nil {
				t.Fatal(err)
			}
			compared := 0
			for _, old := range LegacyPlaybackFormatCatalog(outputs) {
				entry, ok := typed.Lookup(old.Format)
				if !ok {
					if tc.complete {
						t.Errorf("%s: offered by the legacy map, missing from the typed catalog", old.Format)
					}
					continue
				}
				compared++
				const base = "https://edge.example/view/"
				if got, want := entry.ResolveURL(base, "live+x"), old.ResolveURL(base, "live+x"); got != want {
					t.Errorf("%s: typed %q, legacy %q", old.Format, got, want)
				}
			}
			if compared < 10 {
				t.Fatalf("only %d formats compared", compared)
			}
		})
	}
}

func TestNodePlaybackFormatsPrefersTypedCatalog(t *testing.T) {
	outputs := map[string]any{"HTTP": "http://HOST:8080/$.html", "HLS": "http://HOST:8080/hls/$/index.m3u8"}
	if got := NodePlaybackFormats(nil, outputs); len(got) != 2 {
		t.Fatalf("legacy node: %+v", got)
	}
	typed := PlaybackFormatCatalog{{Format: FormatMKV, Connector: "EBML", URL: "http://HOST:8080/$.mkv"}}
	got := NodePlaybackFormats(typed.Proto(), outputs)
	if len(got) != 1 || got[0].Format != FormatMKV {
		t.Fatalf("typed node: %+v", got)
	}
	if got := NodePlaybackFormats(PlaybackFormatCatalog{}.Proto(), outputs); len(got) != 0 {
		t.Fatalf("a typed empty catalog must win over the legacy map: %+v", got)
	}
}

func TestFormatForLegacyProtocol(t *testing.T) {
	for protocol, want := range map[string]FormatID{
		"hls": FormatHLS, "cmaf": FormatLLHLS, "dash": FormatDASH, "smoothstreaming": FormatMSS,
		"srt": FormatSRTPull, "wsmp4": FormatWSMP4, "mkv": FormatMKV, "webm": FormatWebM,
		"webvtt": FormatWebVTT, "mist_html": FormatMistHTML, "whep": FormatWHEP, "webrtc": FormatWebRTC,
	} {
		if got, ok := FormatForLegacyProtocol(protocol); !ok || got != want {
			t.Errorf("FormatForLegacyProtocol(%q) = %q, %v; want %s", protocol, got, ok, want)
		}
	}
	for _, protocol := range []string{"mews_webm", "", "mp3", "auto"} {
		if got, ok := FormatForLegacyProtocol(protocol); ok {
			t.Errorf("FormatForLegacyProtocol(%q) = %q, want none", protocol, got)
		}
	}
	// Every protocol PlaybackProtocol accepts maps to a format, except the
	// invented mews_webm.
	for _, requested := range []string{"webvtt", "hls", "dash", "whep", "rtmp", "rtsp", "dtsc", "srt", "mp4", "webm", "mkv", "ts", "aac", "h264", "h264_ws", "raw_ws", "json_ws", "flv", "hds", "sdp", "webrtc", "wsmp4", "cmaf", "smoothstreaming", "mist_html"} {
		if _, ok := FormatForLegacyProtocol(PlaybackProtocol(requested)); !ok {
			t.Errorf("PlaybackProtocol(%q) has no format", requested)
		}
	}
}
