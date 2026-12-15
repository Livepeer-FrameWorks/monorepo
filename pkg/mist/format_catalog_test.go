package mist

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
)

const capabilitiesFixture = "testdata/mist-capabilities-b6dfe876e.json"

type capturedStream struct {
	Live   bool `json:"live"`
	Tracks []struct {
		Type    string `json:"type"`
		Codec   string `json:"codec"`
		BFrames bool   `json:"bframes"`
	} `json:"tracks"`
	Sources []struct {
		Type        string `json:"type"`
		RelURL      string `json:"relurl"`
		SimulTracks int    `json:"simul_tracks"`
	} `json:"sources"`
}

type capturedMist struct {
	Reported     map[string]any            `json:"reported"`
	Inventory    map[string]any            `json:"inventory"`
	JSONInclZero map[string]capturedStream `json:"json_inclzero"`
}

// loadCapturedMist reads the capture of a MistServer b6dfe876e controller with
// every buildable output enabled: its /json outputs, its capabilities and, for
// five streams, the json_<stream>.js?inclzero=1 source lists and tracks.
func loadCapturedMist(t *testing.T) capturedMist {
	t.Helper()
	data, err := os.ReadFile(capabilitiesFixture)
	if err != nil {
		t.Fatal(err)
	}
	var captured capturedMist
	if err := json.Unmarshal(data, &captured); err != nil {
		t.Fatal(err)
	}
	return captured
}

func (c capturedMist) connectors() map[string]any {
	return c.Inventory["capabilities"].(map[string]any)["connectors"].(map[string]any)
}

func TestPlaybackFormatCatalogFromMistCapabilities(t *testing.T) {
	captured := loadCapturedMist(t)
	catalog, err := BuildPlaybackFormatCatalog(captured.Reported, captured.Inventory)
	if err != nil {
		t.Fatal(err)
	}
	const http = "http://HOST:56694"
	want := map[FormatID]string{
		FormatHLS:      http + "/hls/$/index.m3u8",
		FormatLLHLS:    http + "/cmaf/$/index.m3u8",
		FormatDASH:     http + "/cmaf/$/index.mpd",
		FormatMSS:      http + "/cmaf/$/Manifest",
		FormatHDS:      http + "/dynamic/$/manifest.f4m",
		FormatWebRTC:   "ws://HOST:56694/webrtc/$",
		FormatWHEP:     http + "/whep/$",
		FormatMP4:      http + "/$.mp4",
		FormatFMP4:     http + "/$.fmp4",
		Format3GP:      http + "/$.3gp",
		FormatWSMP4:    "ws://HOST:56694/$.mp4",
		FormatWebM:     http + "/$.webm",
		FormatMKV:      http + "/$.mkv",
		FormatTS:       http + "/$.ts",
		FormatFLV:      http + "/$.flv",
		FormatAAC:      http + "/$.aac",
		FormatMP3:      http + "/$.mp3",
		FormatFLAC:     http + "/$.flac",
		FormatWAV:      http + "/$.wav",
		FormatOGG:      http + "/$.ogg",
		FormatH264:     http + "/$.h264",
		FormatH264WS:   "ws://HOST:56694/$.h264",
		FormatRawWS:    "ws://HOST:56694/$.raw",
		FormatSDP:      http + "/$.sdp",
		FormatJPG:      http + "/$.jpg",
		FormatMJPG:     http + "/$.mjpg",
		FormatJSON:     http + "/$.json",
		FormatJSONWS:   "ws://HOST:56694/$.json",
		FormatSRT:      http + "/$.srt",
		FormatWebVTT:   http + "/$.webvtt",
		FormatRTMP:     "rtmp://HOST:56695/play/$",
		FormatRTSP:     "rtsp://HOST:56696/$",
		FormatSRTPull:  "srt://HOST:50879/?streamid=$",
		FormatDTSC:     "dtsc://HOST:56697/$",
		FormatMistHTML: http + "/$.html",
	}
	if len(catalog) != len(want) {
		t.Errorf("catalog has %d formats, want %d: %+v", len(catalog), len(want), catalog)
	}
	for i, entry := range catalog {
		if url, ok := want[entry.Format]; !ok || entry.URL != url {
			t.Errorf("%s = %q, want %q", entry.Format, entry.URL, url)
		}
		if f, _ := LookupFormat(entry.Format); !strings.EqualFold(f.Connector, entry.Connector) {
			t.Errorf("%s: connector %s, registry says %s", entry.Format, entry.Connector, f.Connector)
		}
		if entry.NoLive != (entry.Format == FormatOGG) {
			t.Errorf("%s: NoLive = %v", entry.Format, entry.NoLive)
		}
		if entry.NoBFrames != (entry.Connector == "WebRTC") {
			t.Errorf("%s: NoBFrames = %v", entry.Format, entry.NoBFrames)
		}
		if entry.Format != FormatMistHTML && len(entry.Codecs) == 0 {
			t.Errorf("%s: codecs missing", entry.Format)
		}
		if i > 0 && formatsByID[catalog[i-1].Format] >= formatsByID[entry.Format] {
			t.Errorf("catalog is not in registry order at %s", entry.Format)
		}
		for _, excluded := range []string{"ThumbVTT", "HTTPMinimalServer", "Forward", "JSONLine", "TS"} {
			if strings.EqualFold(entry.Connector, excluded) {
				t.Errorf("%s comes from non-playback connector %s", entry.Format, excluded)
			}
		}
	}
	if got, _ := catalog.Lookup(FormatMKV); got.ResolveURL("https://edge.example/view/", "live+a b") != "https://edge.example/view/live+a%20b.mkv" {
		t.Errorf("mkv resolves to %q", got.ResolveURL("https://edge.example/view/", "live+a b"))
	}
	if got, _ := catalog.Lookup(FormatWSMP4); got.ResolveURL("https://edge.example/view/", "live+x") != "wss://edge.example/view/live+x.mp4" {
		t.Errorf("wsmp4 resolves to %q", got.ResolveURL("https://edge.example/view/", "live+x"))
	}
	if got, _ := catalog.Lookup(FormatRTMP); got.ResolveURL("https://edge.example/view/", "live+x") != "rtmp://edge.example:56695/play/live+x" {
		t.Errorf("rtmp resolves to %q", got.ResolveURL("https://edge.example/view/", "live+x"))
	}
}

func TestPlaybackFormatCatalogExclusions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(capturedMist)
		absent  []FormatID
		present []FormatID
	}{
		{
			name: "disabled connector",
			mutate: func(c capturedMist) {
				protocols := c.Inventory["config_backup"].(map[string]any)["config"].(map[string]any)["protocols"].([]any)
				for _, raw := range protocols {
					if p := raw.(map[string]any); p["connector"] == "EBML" {
						p["enabled"] = false
					}
				}
			},
			absent:  []FormatID{FormatWebM, FormatMKV},
			present: []FormatID{FormatMP4},
		},
		{
			name:    "push-only connector",
			mutate:  func(c capturedMist) { c.connectors()["MP4"].(map[string]any)["PUSHONLY"] = true },
			absent:  []FormatID{FormatMP4, FormatFMP4, Format3GP, FormatWSMP4},
			present: []FormatID{FormatWebM},
		},
		{
			name:    "NODEFAULT connector",
			mutate:  func(c capturedMist) { c.connectors()["FLV"].(map[string]any)["NODEFAULT"] = true },
			absent:  []FormatID{FormatFLV},
			present: []FormatID{FormatTS},
		},
		{
			name: "no ws method",
			mutate: func(c capturedMist) {
				mp4 := c.connectors()["MP4"].(map[string]any)
				mp4["methods"] = mp4["methods"].([]any)[:1]
			},
			absent:  []FormatID{FormatWSMP4},
			present: []FormatID{FormatMP4, FormatFMP4},
		},
		{
			name: "undeclared path",
			mutate: func(c capturedMist) {
				c.connectors()["EBML"].(map[string]any)["url_match"] = []any{"/$.webm"}
			},
			absent:  []FormatID{FormatMKV},
			present: []FormatID{FormatWebM},
		},
		{
			name: "no WHEP method",
			mutate: func(c capturedMist) {
				webrtc := c.connectors()["WebRTC"].(map[string]any)
				webrtc["methods"] = webrtc["methods"].([]any)[:1]
			},
			absent:  []FormatID{FormatWHEP},
			present: []FormatID{FormatWebRTC},
		},
		{
			name:    "no HTTP listener",
			mutate:  func(c capturedMist) { delete(c.Reported, "HTTP") },
			absent:  []FormatID{FormatHLS, FormatMP4, FormatWebRTC, FormatMistHTML},
			present: []FormatID{FormatRTMP, FormatRTSP, FormatSRTPull, FormatDTSC},
		},
		{
			name:    "no direct listener",
			mutate:  func(c capturedMist) { delete(c.Reported, "RTMP") },
			absent:  []FormatID{FormatRTMP},
			present: []FormatID{FormatRTSP},
		},
		{
			name:    "direct listener with a foreign scheme",
			mutate:  func(c capturedMist) { c.Reported["RTSP"] = "http://HOST:56696/$" },
			absent:  []FormatID{FormatRTSP},
			present: []FormatID{FormatRTMP},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captured := loadCapturedMist(t)
			tc.mutate(captured)
			catalog, err := BuildPlaybackFormatCatalog(captured.Reported, captured.Inventory)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range tc.absent {
				if _, ok := catalog.Lookup(id); ok {
					t.Errorf("%s must be absent", id)
				}
			}
			for _, id := range tc.present {
				if _, ok := catalog.Lookup(id); !ok {
					t.Errorf("%s must be present", id)
				}
			}
		})
	}
	if _, err := BuildPlaybackFormatCatalog(map[string]any{}, map[string]any{}); err == nil {
		t.Fatal("an inventory without capabilities must fail")
	}
}

// Mist's json_<stream>.js?inclzero=1 lists, per method, how many tracks
// wouldSelect picks (simul_tracks), and omits a connector that can play none
// of the stream's tracks. The port must agree for every captured stream.
func TestSelectPlaybackTracksMatchesMistSourceLists(t *testing.T) {
	captured := loadCapturedMist(t)
	catalog, err := BuildPlaybackFormatCatalog(captured.Reported, captured.Inventory)
	if err != nil {
		t.Fatal(err)
	}
	for name, stream := range captured.JSONInclZero {
		tracks := make([]PlaybackTrack, 0, len(stream.Tracks))
		for _, track := range stream.Tracks {
			tracks = append(tracks, PlaybackTrack{Type: track.Type, Codec: track.Codec, BFrames: track.BFrames})
		}
		listed := map[FormatID]int{}
		for _, source := range stream.Sources {
			path := "/" + strings.Replace(source.RelURL, name, "$", 1)
			matched := false
			for _, entry := range catalog {
				f, _ := LookupFormat(entry.Format)
				if f.MistType != source.Type || (f.Path != path && f.Transport != TransportWebRTC) {
					continue
				}
				matched = true
				listed[entry.Format] = source.SimulTracks
			}
			// ThumbVTT is a preview asset the registry deliberately leaves out.
			if !matched && path != "/$.thumbvtt" {
				t.Errorf("%s: source %s %s matches no catalog format", name, source.Type, path)
			}
		}
		for _, entry := range catalog {
			f, _ := LookupFormat(entry.Format)
			if f.MistType == "" || f.Transport == TransportDirect {
				continue
			}
			selected := len(SelectPlaybackTracks(entry.Codecs, entry.NoBFrames, tracks))
			simul, isListed := listed[entry.Format]
			switch {
			case stream.Live && entry.NoLive:
				if isListed {
					t.Errorf("%s: VoD-only %s listed live", name, entry.Format)
				}
			case isListed && selected != simul:
				t.Errorf("%s: %s selects %d tracks, Mist lists simul_tracks %d", name, entry.Format, selected, simul)
			case !isListed && selected != 0:
				t.Errorf("%s: %s selects %d tracks, Mist does not list it", name, entry.Format, selected)
			}
			if playable := entry.Playable(tracks, stream.Live); playable != (isListed && simul > 0) {
				t.Errorf("%s: %s Playable = %v, Mist listed %v with simul_tracks %d", name, entry.Format, playable, isListed, simul)
			}
		}
	}
}

func TestPlaybackFormatCatalogProtoRoundTrip(t *testing.T) {
	captured := loadCapturedMist(t)
	catalog, err := BuildPlaybackFormatCatalog(captured.Reported, captured.Inventory)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := proto.Marshal(catalog.Proto())
	if err != nil {
		t.Fatal(err)
	}
	msg := catalog.Proto()
	msg.Reset()
	if err := proto.Unmarshal(wire, msg); err != nil {
		t.Fatal(err)
	}
	got, ok := PlaybackFormatCatalogFromProto(msg)
	if !ok || len(got) != len(catalog) {
		t.Fatalf("round trip = %d entries (%v), want %d", len(got), ok, len(catalog))
	}
	for i := range catalog {
		a, _ := json.Marshal(catalog[i])
		b, _ := json.Marshal(got[i])
		if string(a) != string(b) {
			t.Errorf("entry %d: %s != %s", i, b, a)
		}
	}
	if _, present := PlaybackFormatCatalogFromProto(nil); present {
		t.Fatal("an absent catalog must report false")
	}
	empty, ok := PlaybackFormatCatalogFromProto(PlaybackFormatCatalog{}.Proto())
	if !ok || len(empty) != 0 {
		t.Fatal("an empty catalog is present and empty")
	}
	msg = catalog.Proto()
	msg.Formats[0].Format = "future_format"
	msg.Formats = append(msg.Formats, msg.Formats[1])
	got, _ = PlaybackFormatCatalogFromProto(msg)
	if len(got) != len(catalog)-1 {
		t.Fatalf("unknown and repeated formats must be dropped: %d entries", len(got))
	}
}
