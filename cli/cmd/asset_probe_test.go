package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"frameworks/cli/pkg/assetprobe"
)

func TestAssetProbeRegistration(t *testing.T) {
	cmd, _, err := NewRootCmd().Find([]string{"asset", "probe", "playback-id"})
	if err != nil || cmd.Name() != "probe" || cmd.Flags().Lookup("edge") == nil || cmd.Flags().Lookup("viewer-token-file") == nil {
		t.Fatalf("asset probe command: %v, %v", cmd, err)
	}
}

func TestAssetProbeRendersFirstFailureInTextAndJSON(t *testing.T) {
	report := assetProbeReport{PlaybackID: "asset", Edge: "edge-a", Steps: []assetprobe.Step{
		{Name: "stream info"}, {Name: "HLS middle", Error: "HTTP 503"}, {Name: "MP4 end", Error: "seek timed out"},
	}}
	var out bytes.Buffer
	err := writeAssetProbe(&out, report, true)
	if err == nil || !strings.Contains(err.Error(), "HLS middle") {
		t.Fatalf("expected a failing command result, got %v", err)
	}
	var wire assetProbeReport
	if err = json.Unmarshal(out.Bytes(), &wire); err != nil || wire.FirstFailure != "HLS middle" || wire.Edge != "edge-a" {
		t.Fatalf("report %s, err %v", &out, err)
	}
	out.Reset()
	err = writeAssetProbe(&out, report, false)
	if err == nil || !strings.Contains(out.String(), "FAIL  HLS middle  HTTP 503") || !strings.Contains(out.String(), "PASS  stream info") {
		t.Fatalf("report %s, err %v", &out, err)
	}
}
