package triggers

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/federation"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
)

// A Mist that counts an SRT play on the protocol port as a viewer session runs
// PLAY_REWRITE and then USER_NEW for the one play. The customer's webhook is
// asked once for it, at PLAY_REWRITE, and USER_NEW takes that answer: an
// endpoint that admits a token only once still admits the play.
func TestSRTPlayAsksThePlaybackWebhookOnce(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	var calls atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(receiver.Close)

	resetStateTrigHandlers(t)
	p := newTestProcessor(t)
	p.playbackWebhookDestinations = &restream.DestinationPolicy{
		AllowedCIDRs: []*net.IPNet{{IP: net.ParseIP("127.0.0.1").To4(), Mask: net.CIDRMask(32, 32)}},
	}
	commodoreClient, cleanup, stub := setupCommodoreClientWithStub(t, nil, nil)
	t.Cleanup(cleanup)
	stub.resolvePlaybackResponse = &commodorepb.ResolvePlaybackPolicyResponse{
		Type:          "webhook",
		TenantId:      "tenant",
		WebhookPolicy: &commodorepb.PlaybackWebhookPolicy{Url: receiver.URL + "/access", SecretPt: "shh", TimeoutMs: 2000},
	}
	p.commodoreClient = commodoreClient
	sm.SetNodeConnectionInfo(context.Background(), "node", "node:18090", "", "cluster", nil)
	p.streamCache.Set("source:stream", streamContext{TenantID: "tenant", BillingModel: "postpaid", RequiresAuthKnown: true, RequiresAuth: true}, time.Minute)
	p.SetViewerPlacementAdmission(func(_ context.Context, connection ViewerPlacementConnection) (federation.PlacementAdmissionDecision, error) {
		decision := placementDecisionForTest("tenant", "stream", "cluster", "node", "srt_pull", placement.Serve)
		decision.SourceGeneration = "source"
		return decision, nil
	})
	rememberVerifiedForTest(p, "tenant")
	const url = "srt://edge:8889?fwjwt=once&streamid=live+stream"
	empty := ""

	response, abort, err := p.handlePlayRewrite(&ipcpb.MistTrigger{NodeId: "node", TenantId: ptrTrigHandlers("tenant"), ClusterId: ptrTrigHandlers("cluster"),
		TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{PlayRewrite: &ipcpb.ViewerResolveTrigger{
			RequestedStream: "live+stream", OutputType: "TSSRT", ViewerHost: "203.0.113.1", RequestUrl: url, Origin: &empty, Referer: &empty,
		}}})
	if err != nil || abort || response != "live+stream" {
		t.Fatalf("PLAY_REWRITE = %q abort=%t err=%v, want the stream", response, abort, err)
	}
	response, abort, err = p.handleUserNew(&ipcpb.MistTrigger{NodeId: "node", TenantId: ptrTrigHandlers("tenant"), ClusterId: ptrTrigHandlers("cluster"),
		TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{ViewerConnect: &ipcpb.ViewerConnectTrigger{
			StreamName: "live+stream", Host: "203.0.113.1", Connector: "TSSRT", RequestUrl: url, SessionId: "mist-srt-1",
			Origin: &empty, Referer: &empty,
		}}})
	if err != nil || abort || response != "true" {
		t.Fatalf("USER_NEW after the admitted PLAY_REWRITE = %q abort=%t err=%v, want true", response, abort, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("webhook calls for one SRT play = %d, want 1", got)
	}
}
