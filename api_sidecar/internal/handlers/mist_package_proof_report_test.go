package handlers

import (
	"testing"

	"frameworks/api_sidecar/internal/updater"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Every node report carries the newest check of the installed MistServer, and
// none before the first check.
func TestNodeReportCarriesTheNewestMistPackageProof(t *testing.T) {
	pm := &PrometheusMonitor{}
	t.Cleanup(updater.SetMistPackageProofForTest(nil))
	report := pm.convertNodeAPIToMistTrigger("edge", map[string]any{}, logging.NewLogger()).GetNodeLifecycleUpdate()
	if report.GetMistPackageProof() != nil {
		t.Fatalf("report before any check carries %+v", report.GetMistPackageProof())
	}
	updater.SetMistPackageProofForTest(&ipcpb.MistPackageProof{State: updater.MistProofMismatch, RequestId: "attempt-1", FilesFailed: 1})
	report = pm.convertNodeAPIToMistTrigger("edge", map[string]any{}, logging.NewLogger()).GetNodeLifecycleUpdate()
	if proof := report.GetMistPackageProof(); proof.GetState() != updater.MistProofMismatch || proof.GetRequestId() != "attempt-1" {
		t.Fatalf("report carries %+v, want the mismatch of attempt-1", proof)
	}
}
