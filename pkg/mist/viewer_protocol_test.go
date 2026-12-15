package mist

import (
	"strings"
	"testing"
)

// mistSessionConnector is the connector name Mist reports for a session that
// plays a format: the connector's capa name, "/WS" appended after a WebSocket
// upgrade, and "Raw/WS" for WSRaw.
func mistSessionConnector(f Format) string {
	switch {
	case f.Connector == "WSRaw":
		return "Raw/WS"
	case f.Handler == "ws":
		return f.Connector + "/WS"
	}
	return f.Connector
}

// mistRequestURL is a viewer's request URL for a format, as an edge serving
// Mist under a public prefix reports it.
func mistRequestURL(f Format, prefix string) string {
	path := strings.ReplaceAll(f.Path, "$", "live+x")
	if f.Transport == TransportDirect {
		return f.Handler + "://edge.example" + path
	}
	return "https://edge.example" + prefix + path
}

// Every registry format a viewer can play is admitted as itself through the
// connector Mist reports for it, with or without a public path prefix, and is
// a viewer session; only the player page and a still snapshot are not.
func TestViewerFormatAdmitsEveryRegistryFormatThroughItsConnector(t *testing.T) {
	for _, f := range Formats() {
		if f.ID == FormatMistHTML {
			continue
		}
		connector := mistSessionConnector(f)
		for _, prefix := range []string{"", "/view"} {
			requestURL := mistRequestURL(f, prefix)
			t.Run(string(f.ID)+prefix, func(t *testing.T) {
				if got, err := ViewerFormat(connector, requestURL); err != nil || got != f.ID {
					t.Errorf("ViewerFormat(%q, %q) = %q, %v; want %s", connector, requestURL, got, err, f.ID)
				}
				if got, err := PlayRewriteFormat(connector, requestURL); err != nil || got != f.ID {
					t.Errorf("PlayRewriteFormat(%q, %q) = %q, %v; want %s", connector, requestURL, got, err, f.ID)
				}
				if got, err := ViewerFormat("HTTP, "+connector, requestURL); err != nil || got != f.ID {
					t.Errorf("HTTP companion: ViewerFormat = %q, %v; want %s", got, err, f.ID)
				}
				if got, want := IsPlaybackViewerRequest(connector, requestURL), f.ID != FormatJPG; got != want {
					t.Errorf("IsPlaybackViewerRequest(%q, %q) = %v, want %v", connector, requestURL, got, want)
				}
				if f.ID != FormatJPG && !IsPlaybackViewerRequest("HTTP", requestURL) && f.Transport != TransportDirect {
					t.Errorf("an HTTP-reported request for %s skipped viewer admission", f.ID)
				}
			})
		}
	}
}

// Without a request path that names one of its formats, a connector's session
// is its first format in registry order; a path never moves a session to a
// format of another connector.
func TestViewerFormatConnectorDecidesPathOnlyChooses(t *testing.T) {
	for _, tc := range []struct {
		connector, requestURL string
		want                  FormatID
	}{
		{"CMAF", "", FormatLLHLS},
		{"CMAF", "https://edge/view/cmaf/live+x/1/chunk_12.m4s", FormatLLHLS},
		{"CMAF", "https://edge/cmaf/live+x/index.mpd", FormatDASH},
		{"CMAF", "https://edge/cmaf/live+x/Manifest", FormatMSS},
		{"EBML", "", FormatWebM},
		{"EBML", "https://edge/view/live+x.mkv?duration=30", FormatMKV},
		{"EBML", "https://edge/view/live+x.mp4", FormatWebM},
		{"MP4", "https://edge/live+x.webm", FormatMP4},
		{"MP4/WS", "wss://edge/view/live+x.mp4", FormatWSMP4},
		{"SubRip", "https://edge/live+x.vtt", FormatWebVTT},
		{"SubRip", "https://edge/live+x.srt", FormatSRT},
		{"JPG", "https://edge/live+x.mjpeg", FormatMJPG},
		{"JPG", "https://edge/live+x.JPEG", FormatJPG},
		{"WebRTC", "https://edge/view/webrtc/live+x", FormatWHEP},
		{"WebRTC", "https://edge/whep/live+x", FormatWHEP},
		{"WebRTC/WS", "wss://edge/webrtc/live+x", FormatWebRTC},
		{"WebRTC/WS,JSON", "", FormatWebRTC},
		{"JSON", "", FormatJSON},
		{"JSON/WS", "", FormatJSONWS},
		{"WSRaw", "", FormatRawWS},
		{"HTTPTS", "https://edge/hls/live+x/1.ts", FormatTS},
		{"HLS", "https://edge/hls/live+x/720p/1.ts", FormatHLS},
		{"HDS", "https://edge/view/dynamic/live+x/manifest.f4m", FormatHDS},
		{"TSSRT", "srt://edge?streamid=live+x", FormatSRTPull},
		{"HLS,HLS", "", FormatHLS},
	} {
		if got, err := ViewerFormat(tc.connector, tc.requestURL); err != nil || got != tc.want {
			t.Errorf("ViewerFormat(%q, %q) = %q, %v; want %s", tc.connector, tc.requestURL, got, err, tc.want)
		}
	}
}

// Connectors that serve no playback format are refused: push-only and ingest
// connectors, ThumbVTT, prefixed automation sessions, WebSocket names of
// connectors without WebSocket support, names Mist never reports, and two
// different formats in one session.
func TestViewerFormatRefusesConnectorsWithoutAPlaybackFormat(t *testing.T) {
	for _, connector := range []string{
		"", "HTTP", "HTTPS,HTTP", "ThumbVTT", "INPUT:RTMP", "OUTPUT:HLS", "Raw/WS,info_json",
		"Forward", "TSRIST", "NDI", "TS", "JSONLine", "JPEGReceiver", "RAW", "SanityCheck",
		"EBML/WS", "HLS/WS", "HTTP/WS", "SRT", "DASH", "WHEP", "WEBM", "MKV", "HSS", "DTSCQUIC",
		"HLS,WebRTC", "HLS,unknown", "HLS,", "HLS\n", "https://edge/hls/stream", "CMAF,HLS",
	} {
		if got, err := ViewerFormat(connector, "https://edge/hls/live+x/index.m3u8"); got != "" || err == nil {
			t.Errorf("ViewerFormat(%q) = %q, %v; want a refusal", connector, got, err)
		}
	}
	for _, connector := range []string{"TS", "Forward", "JSONLine"} {
		if !IsPlaybackViewerRequest(connector, "") {
			t.Errorf("%s session skipped viewer policy and admission", connector)
		}
	}
	for _, connector := range []string{"INPUT:TS", "OUTPUT:Forward", "INPUT:JSONLine"} {
		if IsPlaybackViewerRequest(connector, "") {
			t.Errorf("%s automation session became a viewer", connector)
		}
	}
}

func TestPlayRewriteFormatSeparatesMetadataFromMedia(t *testing.T) {
	for connector, requestURL := range map[string]string{
		"HTTP": "https://edge/json_live+x.js", "HTTPS": "https://edge/live+x.html", "ThumbVTT": "https://edge/live+x.thumbvtt",
	} {
		format, err := PlayRewriteFormat(connector, requestURL)
		if err != nil || format != FormatMistHTML {
			t.Fatalf("metadata connector %q: %q %v", connector, format, err)
		}
		if format, err = ViewerFormat(connector, requestURL); err == nil || format != "" {
			t.Fatalf("metadata connector became a media session: %q %v", format, err)
		}
	}
	if format, err := PlayRewriteFormat("JPG", "https://edge/view/live+x.jpg?video=pre"); err != nil || format != FormatJPG {
		t.Fatalf("JPG preview: %q %v", format, err)
	}
	for _, connector := range []string{"HTTP\n", "UNKNOWN", "HTTP,HLS,WebRTC", "Raw/WS,info_json"} {
		if format, err := PlayRewriteFormat(connector, ""); err == nil || format != "" {
			t.Fatalf("invalid pre-source connector %q: %q %v", connector, format, err)
		}
	}
	for _, connector := range []string{"WebRTC/WS", "MP4/WS", "H264/WS", "JSON/WS", "Raw/WS"} {
		if !IsPlaybackViewerRequest(connector, "https://edge/media?metaeverywhere=1") {
			t.Fatalf("WebSocket media connector bypassed viewer admission: %q", connector)
		}
	}
}
