package mistdiag

import (
	"testing"
)

func TestParseActiveStreams_List(t *testing.T) {
	body := `{"node_id":"edge-1","count":2,"streams":[{"name":"live+abc","source":"push://"},{"name":"live+def"}]}`

	streams, err := parseActiveStreams(body)
	if err != nil {
		t.Fatalf("parseActiveStreams() error = %v", err)
	}

	if len(streams) != 2 {
		t.Fatalf("expected 2 streams, got %d", len(streams))
	}

	names := map[string]bool{}
	for _, s := range streams {
		names[s.Name] = true
		if s.HLSURL == "" {
			t.Errorf("stream %s should have HLSURL", s.Name)
		}
	}

	if !names["live+abc"] || !names["live+def"] {
		t.Errorf("missing expected stream names, got %v", names)
	}
	if streams[0].Source != "push://" {
		t.Errorf("source = %q, want push://", streams[0].Source)
	}
}

func TestParseActiveStreams_Empty(t *testing.T) {
	body := `{"count":0,"streams":[]}`

	streams, err := parseActiveStreams(body)
	if err != nil {
		t.Fatalf("parseActiveStreams() error = %v", err)
	}

	if len(streams) != 0 {
		t.Errorf("expected 0 streams, got %d", len(streams))
	}
}

func TestStreamHLSURL(t *testing.T) {
	got := StreamHLSURL("live+abc123")
	want := "http://localhost:8080/hls/live+abc123/index.m3u8"
	if got != want {
		t.Errorf("StreamHLSURL() = %q, want %q", got, want)
	}
}
