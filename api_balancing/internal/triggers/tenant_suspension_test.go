package triggers

import (
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// USER_NEW refuses a viewer of a stream whose owner Quartermaster answers is
// not active, when neither signed authority nor the stream's ingest context
// holds a billing answer.
func TestHandleUserNewRefusesViewersOfASuspendedOwner(t *testing.T) {
	for _, tc := range []struct {
		name      string
		admission trustTenantAdmission
		want      string
	}{
		{"active", trustTenantAdmission{response: &quartermasterpb.ValidateTenantResponse{Valid: true, IsActive: true, BillingModel: "postpaid"}}, "true"},
		{"suspended", trustTenantAdmission{response: &quartermasterpb.ValidateTenantResponse{OperatorSuspended: true}}, "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetStateTrigHandlers(t)
			p := minimalProcessorTrigHandlers(t)
			admitViewerPlacementForTest(t, p)
			p.tenantAdmission = tc.admission
			const internal = "owned-stream"
			p.streamCache.Set(streamContextCacheKey("live+"+internal), streamContext{
				TenantID: "tenant-owner", OriginClusterID: "cluster-origin", MaxViewers: 3,
				RequiresAuthKnown: true,
			}, time.Minute)
			resp, abort, err := p.handleUserNew(&ipcpb.MistTrigger{
				NodeId: "node-owner", ClusterId: ptrTrigHandlers("test-cluster"), TenantId: ptrTrigHandlers("tenant-owner"),
				TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{ViewerConnect: &ipcpb.ViewerConnectTrigger{
					StreamName: "live+" + internal, Connector: "HLS", SessionId: "sess-" + tc.name,
					RequestUrl: "https://edge.example/hls/" + internal + "/index.m3u8",
				}},
			})
			if err != nil || abort || resp != tc.want {
				t.Fatalf("USER_NEW = %q abort=%v err=%v, want %q", resp, abort, err, tc.want)
			}
		})
	}
}
