package triggers

import (
	"context"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A Mist that counts an SRT play on the protocol port as a viewer session runs
// PLAY_REWRITE and then USER_NEW for it. Both apply the stream's playback
// policy to the token in the stream id; the play holds one viewer slot, one
// placement reservation and ends in one reported viewer session.
func TestSRTPlayAdmittedByPlayRewriteAndUserNewCountsOnce(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	state.ResetDefaultTenantCapacityForTests()
	t.Cleanup(func() { state.ResetDefaultTenantCapacityForTests() })

	priv, pubPEM := mustGeneratePlaybackAuthKey(t)
	const kid = "kid-srt"
	token := mintPlaybackAuthJWT(t, priv, kid)
	const (
		tenantID = "tenant-srt"
		nodeID   = "node-srt"
		cluster  = "test-cluster"
		internal = "stream-srt"
		clientIP = "192.0.2.60"
		session  = "mist-srt-session"
	)
	requestURL := "srt://edge.example:8889?fwjwt=" + token + "&streamid=live+" + internal

	p := newTestProcessor(t)
	capture, client := startDecklogCapture(t)
	p.decklogClient = client
	commodoreClient, cleanup, stub := setupCommodoreClientWithStub(t, nil, nil)
	t.Cleanup(cleanup)
	stub.resolvePlaybackResponse = &commodorepb.ResolvePlaybackPolicyResponse{
		Type:     "jwt",
		TenantId: tenantID,
		JwtPolicy: &commodorepb.PlaybackJwtPolicy{
			AllowedKids: []string{kid},
			ActiveKeys:  []*commodorepb.PlaybackSigningKey{{Kid: kid, PublicKeyPem: pubPEM}},
		},
	}
	p.commodoreClient = commodoreClient
	sm.SetNodeConnectionInfo(context.Background(), nodeID, nodeID+":18090", "", cluster, nil)
	admitViewerPlacementForTest(t, p)
	p.streamCache.Set(streamContextCacheKey("live+"+internal), streamContext{
		TenantID: tenantID, BillingModel: "postpaid", MaxViewers: 1, RequiresAuthKnown: true, RequiresAuth: true,
	}, time.Minute)

	resp, abort, err := p.handlePlayRewrite(&ipcpb.MistTrigger{NodeId: nodeID, TenantId: ptrTrigHandlers(tenantID), ClusterId: ptrTrigHandlers(cluster),
		TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{PlayRewrite: &ipcpb.ViewerResolveTrigger{
			RequestedStream: "live+" + internal, ViewerHost: clientIP, OutputType: "TSSRT", RequestUrl: requestURL,
		}}})
	if err != nil || abort || resp != "live+"+internal {
		t.Fatalf("PLAY_REWRITE = %q abort=%t err=%v, want the stream", resp, abort, err)
	}
	if active := sm.GetVirtualViewerStats().Active; active != 1 {
		t.Fatalf("PLAY_REWRITE reserved %d viewers, want 1", active)
	}

	userNew := func(sessionID string) string {
		t.Helper()
		resp, abort, err := p.handleUserNew(&ipcpb.MistTrigger{NodeId: nodeID, TenantId: ptrTrigHandlers(tenantID), ClusterId: ptrTrigHandlers(cluster),
			TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{ViewerConnect: &ipcpb.ViewerConnectTrigger{
				StreamName: "live+" + internal, Host: clientIP, Connector: "TSSRT", RequestUrl: requestURL, SessionId: sessionID,
			}}})
		if err != nil || abort {
			t.Fatalf("USER_NEW %s: abort=%t err=%v", sessionID, abort, err)
		}
		return resp
	}
	if resp := userNew(session); resp != "true" {
		t.Fatalf("USER_NEW after the admitted PLAY_REWRITE = %q, want true", resp)
	}
	if got := state.DefaultTenantCapacity().CountViewers(tenantID); got != 1 {
		t.Fatalf("viewer slots after PLAY_REWRITE and USER_NEW = %d, want 1", got)
	}
	if active := sm.GetVirtualViewerStats().Active; active != 1 {
		t.Fatalf("placement reservations after PLAY_REWRITE and USER_NEW = %d, want 1", active)
	}
	// The stream allows one viewer, and this play is that viewer.
	if resp := userNew("mist-srt-other"); resp == "true" {
		t.Fatal("a second SRT viewer was admitted past a one-viewer limit")
	}

	if _, _, err := p.handleUserEnd(&ipcpb.MistTrigger{NodeId: nodeID, TenantId: ptrTrigHandlers(tenantID),
		TriggerPayload: &ipcpb.MistTrigger_ViewerDisconnect{ViewerDisconnect: &ipcpb.ViewerDisconnectTrigger{
			SessionId: session, StreamName: "live+" + internal, Connector: "TSSRT", Host: clientIP, Duration: 30,
		}}}); err != nil {
		t.Fatalf("USER_END: %v", err)
	}
	if got := state.DefaultTenantCapacity().CountViewers(tenantID); got != 0 {
		t.Fatalf("viewer slots after USER_END = %d, want 0", got)
	}
	if active := sm.GetVirtualViewerStats().Active; active != 0 {
		t.Fatalf("placement reservations after USER_END = %d, want 0", active)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		var ends []*ipcpb.ViewerDisconnectTrigger
		for _, sent := range capture.received() {
			if end := sent.GetViewerDisconnect(); end != nil {
				ends = append(ends, end)
			}
		}
		if len(ends) == 1 {
			if ends[0].GetSessionId() != session || ends[0].GetDuration() != 30 {
				t.Fatalf("reported viewer session %s of %ds, want %s of 30s", ends[0].GetSessionId(), ends[0].GetDuration(), session)
			}
			break
		}
		if len(ends) > 1 || time.Now().After(deadline) {
			t.Fatalf("reported %d viewer session ends, want 1", len(ends))
		}
		time.Sleep(20 * time.Millisecond)
	}
}
