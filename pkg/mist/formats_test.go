package mist

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

const formatRegistryExport = "formats.json"

func TestFormatRegistryConsistency(t *testing.T) {
	transports := map[Transport][]string{
		TransportHTTP:      {"http"},
		TransportWebSocket: {"ws"},
		TransportWebRTC:    {"ws", "http"},
		TransportDirect:    {"rtmp", "rtsp", "srt", "dtsc"},
	}
	kinds := []FormatKind{KindMedia, KindSubtitle, KindMetadata, KindImage, KindPage}
	names := map[string]FormatID{}
	for _, f := range Formats() {
		if f.ID == "" || string(f.ID) != strings.ToLower(string(f.ID)) {
			t.Errorf("format id %q must be non-empty lowercase", f.ID)
		}
		for _, name := range append([]string{string(f.ID)}, f.Aliases...) {
			if name != strings.ToLower(strings.TrimSpace(name)) || name == "" {
				t.Errorf("%s: name %q must be trimmed lowercase", f.ID, name)
			}
			if owner, taken := names[name]; taken {
				t.Errorf("name %q names both %s and %s", name, owner, f.ID)
			}
			names[name] = f.ID
			if got, ok := ParseFormat(strings.ToUpper(name)); !ok || got != f.ID {
				t.Errorf("ParseFormat(%q) = %q, %v; want %s", strings.ToUpper(name), got, ok, f.ID)
			}
		}
		if got, ok := LookupFormat(f.ID); !ok || got.ID != f.ID {
			t.Errorf("LookupFormat(%s) failed", f.ID)
		}
		if !slices.Contains(transports[f.Transport], f.Handler) {
			t.Errorf("%s: handler %q does not fit transport %q", f.ID, f.Handler, f.Transport)
		}
		if !slices.Contains(kinds, f.Kind) {
			t.Errorf("%s: unknown kind %q", f.ID, f.Kind)
		}
		if f.Connector == "" {
			t.Errorf("%s: no connector", f.ID)
		}
		for _, path := range append([]string{f.Path}, f.PathAliases...) {
			if strings.Count(path, "$") != 1 {
				t.Errorf("%s: path %q must hold one $", f.ID, path)
			}
			if f.Transport != TransportDirect && !strings.HasPrefix(path, "/") {
				t.Errorf("%s: path %q must be absolute", f.ID, path)
			}
		}
		if f.Transport == TransportDirect {
			if len(f.PathAliases) != 0 || f.PathPrefix != "" || f.MIME != "" {
				t.Errorf("%s: a direct format has no HTTP paths or MIME type", f.ID)
			}
			continue
		}
		request := strings.Replace(f.Path, "$", "live+abc", 1)
		if f.PathPrefix != "" && !matchMistPrefix(f.PathPrefix, request) {
			t.Errorf("%s: path %q is outside its prefix %q", f.ID, f.Path, f.PathPrefix)
		}
		found := FormatsForRequestPath(request)
		if !slices.ContainsFunc(found, func(other Format) bool { return other.ID == f.ID }) {
			t.Errorf("%s: FormatsForRequestPath(%q) misses it: %v", f.ID, request, found)
		}
		for _, other := range found {
			if other.Connector != f.Connector {
				t.Errorf("%s: path %q also selects %s of connector %s", f.ID, request, other.ID, other.Connector)
			}
		}
		if (f.Handler == "ws" || f.Transport == TransportWebRTC) && f.MistType == "" {
			t.Errorf("%s: the catalog finds ws and WebRTC formats by their Mist method, so it needs a Mist type", f.ID)
		}
	}
	if len(Formats()) != len(formatsByID) {
		t.Fatal("duplicate format ids")
	}
	apiNames := map[string]FormatID{}
	for _, f := range Formats() {
		if f.OutputKey == "" || f.OutputKey != strings.ToUpper(f.OutputKey) {
			t.Errorf("%s: output key %q must be non-empty uppercase", f.ID, f.OutputKey)
		}
		if owner, taken := apiNames["output:"+f.OutputKey]; taken {
			t.Errorf("output key %q names both %s and %s", f.OutputKey, owner, f.ID)
		}
		apiNames["output:"+f.OutputKey] = f.ID
		if got, ok := FormatForOutputKey(f.OutputKey); !ok || got.ID != f.ID {
			t.Errorf("FormatForOutputKey(%q) = %q, %v; want %s", f.OutputKey, got.ID, ok, f.ID)
		}
		if len(f.GraphQLValues) == 0 {
			t.Errorf("%s: no MediaViewerProtocol value", f.ID)
		}
		for _, value := range f.GraphQLValues {
			if value == "" || value != strings.ToUpper(value) {
				t.Errorf("%s: MediaViewerProtocol value %q must be non-empty uppercase", f.ID, value)
			}
			if owner, taken := apiNames["graphql:"+value]; taken {
				t.Errorf("MediaViewerProtocol value %q names both %s and %s", value, owner, f.ID)
			}
			apiNames["graphql:"+value] = f.ID
			if got, ok := FormatForGraphQLValue(value); !ok || got.ID != f.ID {
				t.Errorf("FormatForGraphQLValue(%q) = %q, %v; want %s", value, got.ID, ok, f.ID)
			}
		}
	}
	if f, _ := FormatForOutputKey("SRT"); f.ID != FormatSRTPull {
		t.Fatalf("output key SRT = %q; players read it as the srt:// pull", f.ID)
	}
	if _, ok := FormatForOutputKey("PLAYER_JS"); ok {
		t.Fatal("PLAYER_JS is a player asset, not a format")
	}
	if _, ok := ParseFormat("mews_webm"); ok {
		t.Fatal("mews_webm must not parse: Mist's EBML output serves no WebSocket")
	}
}

func TestFormatsForRequestPath(t *testing.T) {
	for path, want := range map[string][]FormatID{
		"/live+x.mkv":                    {FormatMKV},
		"/live+x.webm":                   {FormatWebM},
		"/live+x.mp4":                    {FormatMP4, FormatWSMP4},
		"/live+x.3gp":                    {Format3GP},
		"/live+x.jpeg":                   {FormatJPG},
		"/live+x.vtt":                    {FormatWebVTT},
		"/hls/live+x/index.m3u8":         {FormatHLS},
		"/hls/live+x/720p/12.ts":         {FormatHLS},
		"/cmaf/live+x/index.mpd":         {FormatDASH, FormatLLHLS, FormatMSS},
		"/cmaf/live+x/1/chunk_0.m4s":     {FormatLLHLS, FormatDASH, FormatMSS},
		"/dynamic/live+x/manifest.f4m":   {FormatHDS},
		"/webrtc/live+x":                 {FormatWebRTC},
		"/whep/live+x":                   {FormatWHEP},
		"/live+x.html":                   {FormatMistHTML},
		"/json_live+x.js":                nil,
		"/player.js":                     nil,
		"/live+x.thumbvtt":               nil,
		"/static/live+x.mp4":             nil,
		"/hls/live+x":                    nil,
		"/a/live+x.mp4":                  nil,
		"/.well-known/acme-challenge/ab": nil,
	} {
		var got []FormatID
		for _, f := range FormatsForRequestPath(path) {
			got = append(got, f.ID)
		}
		if !slices.Equal(got, want) {
			t.Errorf("FormatsForRequestPath(%q) = %v, want %v", path, got, want)
		}
	}
}

// formats.json is the registry for consumers outside Go (player, docs, stack
// scenarios). UPDATE_FORMAT_REGISTRY=1 rewrites it.
func TestFormatRegistryExportIsCurrent(t *testing.T) {
	want, err := json.MarshalIndent(Formats(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	if os.Getenv("UPDATE_FORMAT_REGISTRY") == "1" {
		if writeErr := os.WriteFile(formatRegistryExport, want, 0o644); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	got, err := os.ReadFile(formatRegistryExport)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s differs from the registry; run the test with UPDATE_FORMAT_REGISTRY=1", formatRegistryExport)
	}
}
