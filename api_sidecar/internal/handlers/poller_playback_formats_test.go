package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	sidecarcfg "frameworks/api_sidecar/internal/config"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/models"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"google.golang.org/protobuf/proto"
)

// capturedMistCapabilities reads the capture of a MistServer b6dfe876e
// controller with every buildable output enabled: its /json outputs and its
// {capabilities, config_backup} reply.
func capturedMistCapabilities(t *testing.T) (reported, inventory map[string]any) {
	t.Helper()
	data, err := os.ReadFile("../../../pkg/mist/testdata/mist-capabilities-b6dfe876e.json")
	if err != nil {
		t.Fatal(err)
	}
	var captured struct {
		Reported  map[string]any `json:"reported"`
		Inventory map[string]any `json:"inventory"`
	}
	if err := json.Unmarshal(data, &captured); err != nil {
		t.Fatal(err)
	}
	return captured.Reported, captured.Inventory
}

// capturedMistServer serves the capture as a Mist controller. Capabilities
// requests fail while unavailable is set.
func capturedMistServer(t *testing.T, reported, inventory map[string]any, unavailable *atomic.Bool) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics.json" {
			_ = json.NewEncoder(w).Encode(map[string]any{"outputs": reported, "streams": map[string]any{}})
			return
		}
		var command map[string]any
		_ = json.Unmarshal([]byte(r.URL.Query().Get("command")), &command)
		if command["capabilities"] == true && unavailable.Load() {
			http.Error(w, "inventory unavailable", http.StatusServiceUnavailable)
			return
		}
		reply := map[string]any{
			"authorize": map[string]any{"status": "OK"},
			"clients":   map[string]any{"fields": []string{"stream", "sessid", "tags"}, "data": []any{}},
		}
		for key, value := range inventory {
			reply[key] = value
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(server.Close)
	return server
}

func capturedMistMonitor(t *testing.T, server *httptest.Server) (*PrometheusMonitor, *mistNodeRuntime) {
	t.Helper()
	pm := newStreamWSTestMonitor(t)
	pm.edgePublicURL = "https://edge.example"
	pm.nodeID, pm.baseURL = "formats-node", server.URL
	pm.updateChannel = make(chan models.NodeUpdate, 1)
	runtime := newMistNodeRuntime(1, pm.nodeID, server.URL, "", "")
	pm.nodeRuntime = runtime
	t.Cleanup(runtime.stop)
	return pm, runtime
}

func polledNodeLifecycleUpdate(t *testing.T, pm *PrometheusMonitor, runtime *mistNodeRuntime) *ipcpb.NodeLifecycleUpdate {
	t.Helper()
	pm.emitNodeLifecycleRuntime(runtime)
	update := <-pm.updateChannel
	if update.Error != nil {
		t.Fatal(update.Error)
	}
	return pm.convertNodeAPIToMistTrigger(pm.nodeID, update.JSONData, logging.NewLogger()).GetNodeLifecycleUpdate()
}

func TestNodePollSendsPlaybackFormatCatalog(t *testing.T) {
	reported, inventory := capturedMistCapabilities(t)
	want, err := mist.BuildPlaybackFormatCatalog(reported, inventory)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := want.Lookup(mist.FormatMKV); !ok {
		t.Fatal("fixture catalog lacks MKV; the capture no longer exercises method-only formats")
	}
	var unavailable atomic.Bool
	pm, runtime := capturedMistMonitor(t, capturedMistServer(t, reported, inventory, &unavailable))

	nlu := polledNodeLifecycleUpdate(t, pm, runtime)
	if !proto.Equal(nlu.GetPlaybackFormats(), want.Proto()) {
		t.Fatalf("sent catalog = %v, want %v", nlu.GetPlaybackFormats(), want.Proto())
	}
	var outputs map[string]any
	if err := json.Unmarshal([]byte(nlu.GetOutputsJson()), &outputs); err != nil {
		t.Fatal(err)
	}
	if outputs["HLS"] != "http://HOST:56694/hls/$/index.m3u8" {
		t.Fatalf("outputs_json lost the HLS listener next to the catalog: %v", outputs["HLS"])
	}
}

func TestNodePollOmitsPlaybackFormatCatalogWhenCapabilitiesFail(t *testing.T) {
	reported, inventory := capturedMistCapabilities(t)
	var unavailable atomic.Bool
	pm, runtime := capturedMistMonitor(t, capturedMistServer(t, reported, inventory, &unavailable))
	if nlu := polledNodeLifecycleUpdate(t, pm, runtime); len(nlu.GetPlaybackFormats().GetFormats()) == 0 {
		t.Fatal("healthy capabilities read sent no catalog")
	}

	unavailable.Store(true)
	nlu := polledNodeLifecycleUpdate(t, pm, runtime)
	if nlu.PlaybackFormats != nil {
		t.Fatalf("failed capabilities read sent a catalog instead of none: %v", nlu.PlaybackFormats)
	}
	if nlu.GetOutputsJson() == "" || nlu.GetOutputsJson() == "{}" {
		t.Fatalf("failed capabilities read dropped the observed listeners: %q", nlu.GetOutputsJson())
	}
}

func TestNodeReportSendsEmptyCatalogForNodeWithoutFormats(t *testing.T) {
	pm := &PrometheusMonitor{edgePublicURL: "https://edge.example"}
	jsonData := map[string]any{"outputs": map[string]any{}, playbackFormatsKey: mist.PlaybackFormatCatalog{}}
	nlu := pm.convertNodeAPIToMistTrigger("node", jsonData, logging.NewLogger()).GetNodeLifecycleUpdate()
	if nlu.PlaybackFormats == nil || len(nlu.PlaybackFormats.GetFormats()) != 0 {
		t.Fatalf("node without playable formats sent %v, want an empty catalog", nlu.PlaybackFormats)
	}
}

func TestConnectionReportSendsPlaybackFormatCatalog(t *testing.T) {
	reported, inventory := capturedMistCapabilities(t)
	want, err := mist.BuildPlaybackFormatCatalog(reported, inventory)
	if err != nil {
		t.Fatal(err)
	}
	var unavailable atomic.Bool
	pm, _ := capturedMistMonitor(t, capturedMistServer(t, reported, inventory, &unavailable))
	report, err := pm.connectionNodeLifecycleReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := report.GetNodeLifecycleUpdate().GetPlaybackFormats(); !proto.Equal(got, want.Proto()) {
		t.Fatalf("reconnect report catalog = %v, want %v", got, want.Proto())
	}
}

// Mist leaves out a TSSRT port that equals its scheme default; the catalog's
// srt_pull entry gets the configured port as outputs_json does.
func TestNodeReportCompletesSRTPullPort(t *testing.T) {
	reported, inventory := capturedMistCapabilities(t)
	reported["TSSRT"] = "srt://HOST/?streamid=$"
	sidecarcfg.RecordMistListenerPorts(map[string]any{"config": map[string]any{"protocols": []any{
		map[string]any{"connector": "TSSRT", "port": float64(8889)},
	}}})
	t.Cleanup(func() { sidecarcfg.RecordMistListenerPorts(nil) })
	var unavailable atomic.Bool
	pm, runtime := capturedMistMonitor(t, capturedMistServer(t, reported, inventory, &unavailable))

	nlu := polledNodeLifecycleUpdate(t, pm, runtime)
	var outputs map[string]any
	if err := json.Unmarshal([]byte(nlu.GetOutputsJson()), &outputs); err != nil {
		t.Fatal(err)
	}
	if outputs["TSSRT"] != "srt://HOST:8889/?streamid=$" {
		t.Fatalf("outputs_json TSSRT = %v, want the configured port", outputs["TSSRT"])
	}
	if got := sentFormatURL(nlu, mist.FormatSRTPull); got != "srt://HOST:8889/?streamid=$" {
		t.Fatalf("srt_pull = %q, want the configured port filled in", got)
	}
	if got := sentFormatURL(nlu, mist.FormatRTMP); got != "rtmp://HOST:56695/play/$" {
		t.Fatalf("rtmp changed: %q", got)
	}

	sidecarcfg.RecordMistListenerPorts(nil)
	nlu = polledNodeLifecycleUpdate(t, pm, runtime)
	if got := sentFormatURL(nlu, mist.FormatSRTPull); got != "" {
		t.Fatalf("port-less srt_pull without a configured port was sent: %q", got)
	}
	if got := sentFormatURL(nlu, mist.FormatHLS); got == "" {
		t.Fatal("dropping srt_pull dropped other formats")
	}
}

func sentFormatURL(nlu *ipcpb.NodeLifecycleUpdate, id mist.FormatID) string {
	for _, format := range nlu.GetPlaybackFormats().GetFormats() {
		if format.GetFormat() == string(id) {
			return format.GetUrl()
		}
	}
	return ""
}
