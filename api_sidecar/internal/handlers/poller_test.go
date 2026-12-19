package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/gin-gonic/gin"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func newPollerContext(method, path, body string) (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(method, path, strings.NewReader(body))
	ctx.Request.Header.Set("Content-Type", "application/json")
	return ctx, rec
}

func TestHTTPPlaybackOutputOnline(t *testing.T) {
	online := map[string]any{"outputs": map[string]any{
		"HLS":  "http://HOST:8080/hls/$/index.m3u8",
		"RTMP": "rtmp://HOST/$",
	}}
	if !httpPlaybackOutputOnline(online) {
		t.Fatal("an HLS output must count as HTTP playback online")
	}
	httpOffline := map[string]any{"outputs": map[string]any{"RTMP": "rtmp://HOST/$"}}
	if httpPlaybackOutputOnline(httpOffline) {
		t.Fatal("outputs without HLS mean the HTTP connector is offline")
	}
	if httpPlaybackOutputOnline(map[string]any{}) {
		t.Fatal("missing outputs cannot count as HTTP playback online")
	}
}

// Mist keeps loaded media pages in shared memory and unloads them once no
// reader needs them, so a full page cache is load, not a node fault. Reporting
// the node unhealthy drops it from placement, and every new viewer it is asked
// to admit is answered "playback decision temporarily unavailable". The figures
// are an edge's report while one HLS viewer read a 4 GiB recording back to back.
func TestNodeReportStaysHealthyWithAFullMistPageCache(t *testing.T) {
	pm := &PrometheusMonitor{}
	report := pm.convertNodeAPIToMistTrigger("edge", map[string]any{
		"cpu":       float64(25),
		"mem_total": float64(3145728),
		"mem_used":  float64(106496),
		"shm_total": float64(2097152),
		"shm_used":  float64(1897472),
	}, logging.NewLogger()).GetNodeLifecycleUpdate()
	if used := float64(report.GetShmUsedBytes()) / float64(report.GetShmTotalBytes()); used < 0.90 {
		t.Fatalf("report carries shared memory %.4f full, want the observed 0.9048", used)
	}
	if !report.GetIsHealthy() {
		t.Fatal("a node whose Mist page cache fills shared memory is reported unhealthy")
	}
}

func TestEvaluateNodeHealth(t *testing.T) {
	tests := []struct {
		name        string
		hasMistData bool
		cpu         float64
		mem         float64
		expect      bool
	}{
		{
			name:        "no mist data",
			hasMistData: false,
			cpu:         10,
			mem:         10,
			expect:      false,
		},
		{
			name:        "cpu does not mark node down",
			hasMistData: true,
			cpu:         91,
			mem:         10,
			expect:      true,
		},
		{
			name:        "memory degraded",
			hasMistData: true,
			cpu:         10,
			mem:         95,
			expect:      false,
		},
		{
			name:        "healthy",
			hasMistData: true,
			cpu:         90,
			mem:         90,
			expect:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := evaluateNodeHealth(tt.hasMistData, tt.cpu, tt.mem)
			if got != tt.expect {
				t.Fatalf("expected %v, got %v", tt.expect, got)
			}
		})
	}
}

// Mist reports whole-system CPU in per-mille regardless of core count;
// the forwarded tenths-of-a-percent value uses the same scale.
func TestMistCPUTenthsIsPerMille(t *testing.T) {
	cases := []struct {
		raw  float64
		want uint32
	}{
		{0, 0},
		{-3, 0},
		{45, 45},
		{450, 450},
		{999.6, 1000},
		{1000, 1000},
		{4000, 1000},
	}
	for _, tc := range cases {
		if got := mistCPUTenths(tc.raw); got != tc.want {
			t.Errorf("mistCPUTenths(%v) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestAddPrometheusNode_BindsInlineRequestAndFallsBackEdgeURL(t *testing.T) {
	oldMonitor := prometheusMonitor
	oldLogger := monitorLogger
	t.Cleanup(func() {
		prometheusMonitor = oldMonitor
		monitorLogger = oldLogger
	})

	prometheusMonitor = &PrometheusMonitor{}
	t.Cleanup(prometheusMonitor.Stop)
	monitorLogger = logging.NewLogger()

	ctx, rec := newPollerContext(http.MethodPost, "/prometheus/nodes", `{
		"node_id":"node-1",
		"base_url":"http://mist.internal:4242"
	}`)
	AddPrometheusNode(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d; body: %s", rec.Code, rec.Body.String())
	}
	if prometheusMonitor.nodeID != "node-1" {
		t.Fatalf("node_id: got %q", prometheusMonitor.nodeID)
	}
	if prometheusMonitor.baseURL != "http://mist.internal:4242" {
		t.Fatalf("base_url: got %q", prometheusMonitor.baseURL)
	}
	if prometheusMonitor.edgePublicURL != "http://mist.internal:4242" {
		t.Fatalf("expected edge_public_url fallback to base_url, got %q", prometheusMonitor.edgePublicURL)
	}
}

func TestInitPrometheusMonitorIsIdempotent(t *testing.T) {
	oldMonitor := prometheusMonitor
	oldLogger := monitorLogger
	t.Cleanup(func() {
		prometheusMonitor = oldMonitor
		monitorLogger = oldLogger
	})

	existing := &PrometheusMonitor{
		artifactIndex: map[string]*ClipInfo{
			"trusted-hash": {FilePath: "/storage/trusted-hash.mp4"},
		},
		artifactIndexTrusted: true,
		artifactScanHealthy:  true,
		lastScanGen:          42,
	}
	prometheusMonitor = existing

	InitPrometheusMonitor(logging.NewLogger())

	if prometheusMonitor != existing {
		t.Fatal("repeated initialization replaced the live monitor")
	}
	if !prometheusMonitor.artifactIndexTrusted || !prometheusMonitor.artifactScanHealthy {
		t.Fatal("repeated initialization cleared artifact trust")
	}
	if prometheusMonitor.lastScanGen != 42 || prometheusMonitor.artifactIndex["trusted-hash"] == nil {
		t.Fatalf("repeated initialization changed scan state: %#v", prometheusMonitor)
	}
}

func TestAddPrometheusNode_UsesProvidedEdgePublicURL(t *testing.T) {
	oldMonitor := prometheusMonitor
	oldLogger := monitorLogger
	t.Cleanup(func() {
		prometheusMonitor = oldMonitor
		monitorLogger = oldLogger
	})

	prometheusMonitor = &PrometheusMonitor{}
	t.Cleanup(prometheusMonitor.Stop)
	monitorLogger = logging.NewLogger()

	ctx, rec := newPollerContext(http.MethodPost, "/prometheus/nodes", `{
		"node_id":"node-2",
		"base_url":"http://mist.internal:4242",
		"edge_public_url":"https://edge.example.com"
	}`)
	AddPrometheusNode(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d; body: %s", rec.Code, rec.Body.String())
	}
	if prometheusMonitor.edgePublicURL != "https://edge.example.com" {
		t.Fatalf("expected explicit edge_public_url, got %q", prometheusMonitor.edgePublicURL)
	}
}

func TestAddPrometheusNode_InvalidJSONReturnsBadRequest(t *testing.T) {
	oldMonitor := prometheusMonitor
	oldLogger := monitorLogger
	t.Cleanup(func() {
		prometheusMonitor = oldMonitor
		monitorLogger = oldLogger
	})

	prometheusMonitor = &PrometheusMonitor{}
	monitorLogger = logging.NewLogger()

	ctx, rec := newPollerContext(http.MethodPost, "/prometheus/nodes", `{"node_id":`)
	AddPrometheusNode(ctx)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d; body: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if _, ok := resp["error"]; !ok {
		t.Fatalf("expected error field, got %v", resp)
	}
}
