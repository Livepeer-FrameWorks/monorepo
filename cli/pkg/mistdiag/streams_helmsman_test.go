package mistdiag

import (
	"context"
	"strings"
	"testing"
)

// An answer that does not list streams is not "no streams": the CLI would
// report an edge as idle while it serves.
func TestParseActiveStreamsRejectsAnswerWithoutStreams(t *testing.T) {
	for name, body := range map[string]string{
		"missing key": `{"some_other_key":true}`,
		"null":        `{"streams":null}`,
		"not a list":  `{"streams":"live+abc"}`,
		"not JSON":    `<html>login required</html>`,
	} {
		if streams, err := parseActiveStreams(body); err == nil {
			t.Errorf("%s: parsed %v, want an error", name, streams)
		}
	}
	streams, err := parseActiveStreams(`{"count":0,"streams":[]}`)
	if err != nil || len(streams) != 0 {
		t.Fatalf("explicit empty list = %v, %v; want no streams and no error", streams, err)
	}
}

// Mist's API needs a login the CLI does not hold; Helmsman's loopback
// management listener has it.
func TestDiscoverStreamsAsksHelmsmanNotMist(t *testing.T) {
	runner := &recordingRunner{mockRunner: mockRunner{stdout: `{"streams":[{"name":"live+abc","source":"push://"}]}` + "\n200"}}
	streams, err := DiscoverStreams(context.Background(), runner, "native")
	if err != nil {
		t.Fatalf("DiscoverStreams: %v", err)
	}
	if len(runner.commands) != 1 || !strings.Contains(runner.commands[0], "http://localhost:18017/mist/streams") || strings.Contains(runner.commands[0], "api2") {
		t.Fatalf("commands = %q, want one request to Helmsman's /mist/streams", runner.commands)
	}
	if len(streams) != 1 || streams[0].Name != "live+abc" || streams[0].Source != "push://" || streams[0].HLSURL != "http://localhost:8080/hls/live+abc/index.m3u8" {
		t.Fatalf("streams = %+v", streams)
	}
}

// An older Helmsman has no route and answers 404; that is reported as such,
// not as an idle edge.
func TestDiscoverStreamsReportsHelmsmanWithoutTheRoute(t *testing.T) {
	for status, want := range map[string]string{"404": "too old", "503": "503"} {
		runner := &mockRunner{stdout: `{"error":"x"}` + "\n" + status}
		_, err := DiscoverStreams(context.Background(), runner, "native")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("HTTP %s = %v, want an error naming %q", status, err, want)
		}
	}
}
