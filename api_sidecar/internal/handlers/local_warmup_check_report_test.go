package handlers

import (
	"testing"

	"frameworks/api_sidecar/internal/control"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Every node report carries the newest check of the edge's own endpoint, and
// none before the first request.
func TestNodeReportCarriesTheNewestLocalWarmupCheck(t *testing.T) {
	pm := &PrometheusMonitor{}
	t.Cleanup(control.SetLocalWarmupCheckForTest(nil))
	report := pm.convertNodeAPIToMistTrigger("edge", map[string]any{}, logging.NewLogger()).GetNodeLifecycleUpdate()
	if report.GetLocalWarmupCheck() != nil {
		t.Fatalf("report before any check carries %+v", report.GetLocalWarmupCheck())
	}
	control.SetLocalWarmupCheckForTest(&ipcpb.LocalWarmupCheck{RequestId: "attempt-1", TargetRelease: "stable:v2", Ready: true, StatusCode: 200})
	report = pm.convertNodeAPIToMistTrigger("edge", map[string]any{}, logging.NewLogger()).GetNodeLifecycleUpdate()
	if check := report.GetLocalWarmupCheck(); !check.GetReady() || check.GetRequestId() != "attempt-1" || check.GetTargetRelease() != "stable:v2" {
		t.Fatalf("report carries %+v, want the passing check of attempt-1", check)
	}
}
