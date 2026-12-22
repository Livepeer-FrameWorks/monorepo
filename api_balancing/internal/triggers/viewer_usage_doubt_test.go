package triggers

import (
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func TestHandleUserEndCountsDoubtedDuration(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	processor := newTestProcessor(t)
	counter := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "doubted"}, []string{"reason"})
	processor.SetMetrics(&ProcessorMetrics{DoubtedViewerReports: counter})
	tenantID := "tenant-1"
	processor.streamCache.Set(streamContextCacheKey("live+stream-1"), streamContext{TenantID: tenantID}, time.Minute)
	for session, duration := range map[string]int64{"honest": 10, "inflated": 86400} {
		viewerID := sm.CreateVirtualViewer("node-1", "stream-1", "192.0.2.11")
		if !sm.ConfirmVirtualViewerByID(viewerID, "node-1", "stream-1", "192.0.2.11", session) {
			t.Fatal("viewer not confirmed")
		}
		if _, _, err := processor.handleUserEnd(&ipcpb.MistTrigger{NodeId: "node-1", TenantId: &tenantID,
			TriggerPayload: &ipcpb.MistTrigger_ViewerDisconnect{ViewerDisconnect: &ipcpb.ViewerDisconnectTrigger{
				SessionId: session, StreamName: "live+stream-1", Connector: "HLS", Host: "192.0.2.11", Duration: duration,
			}}}); err != nil {
			t.Fatalf("%s: a doubted report must still be accepted: %v", session, err)
		}
	}
	if got := testutil.ToFloat64(counter.WithLabelValues("duration")); got != 1 {
		t.Errorf("doubted durations = %v, want only the inflated one", got)
	}
}
