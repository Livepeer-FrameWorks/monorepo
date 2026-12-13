package triggers

import (
	"context"
	"errors"
	"testing"
	"time"

	"frameworks/api_balancing/internal/abuse"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/federation"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// A viewer whose Referer or Origin host is a blocklisted referrer host, or a
// subdomain of one, is refused by USER_NEW even on a public stream, and the
// refusal is counted for the stream's tenant. Other viewers are admitted.
func TestUserNewRefusesBlockedReferrerHost(t *testing.T) {
	for _, tc := range []struct {
		name            string
		origin, referer string
		want            string
	}{
		{name: "referer on the blocked host", referer: "https://pirate-embed.example/watch?id=1", want: "false"},
		{name: "referer on a subdomain", referer: "https://www.pirate-embed.example/watch", want: "false"},
		{name: "origin only", origin: "https://pirate-embed.example", want: "false"},
		{name: "origin blocked behind an allowed referer", origin: "https://cdn.pirate-embed.example", referer: "https://fan.example/watch", want: "false"},
		{name: "another host", origin: "https://fan.example", referer: "https://fan.example/watch", want: "true"},
		{name: "a host that only ends in the blocked name", referer: "https://notpirate-embed.example/watch", want: "true"},
		{name: "no headers", want: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := testPlaybackAuthProcessor()
			p.SetBlocklist(blocklistWith(t, blocklist.Entry{ID: "entry-1", Type: blocklist.ReferrerHost, Value: "pirate-embed.example"}))
			refusals := abuseRefusals(t)
			viewer := &ipcpb.ViewerConnectTrigger{}
			if tc.origin != "" {
				viewer.Origin = &tc.origin
			}
			if tc.referer != "" {
				viewer.Referer = &tc.referer
			}
			got, err := p.enforcePlaybackPolicy(context.Background(), "stream-a", streamContext{TenantID: "tenant-1", RequiresAuthKnown: true}, viewer)
			if err != nil || got != tc.want {
				t.Fatalf("decision = %q err=%v, want %q", got, err, tc.want)
			}
			wantCount := 0.0
			if tc.want == "false" {
				wantCount = 1
			}
			if count := testutil.ToFloat64(refusals.WithLabelValues("tenant-1", abuse.ReasonBlocklistedTarget)); count != wantCount {
				t.Fatalf("blocklist refusals = %v, want %v", count, wantCount)
			}
		})
	}
}

// PLAY_REWRITE refuses a blocked referrer's stream info request as a policy
// denial. A retryable unavailable answer would tell the embed to try again.
func TestPlayRewriteRefusesBlockedReferrerAsPolicyDenial(t *testing.T) {
	resetStateTrigHandlers(t)
	p := newTestProcessor(t)
	p.SetBlocklist(blocklistWith(t, blocklist.Entry{ID: "entry-1", Type: blocklist.ReferrerHost, Value: "pirate-embed.example"}))
	commodoreClient, cleanup, stub := setupCommodoreClientWithStub(t, nil, nil)
	t.Cleanup(cleanup)
	stub.resolvePlaybackResponse = &commodorepb.ResolvePlaybackPolicyResponse{Type: "public", TenantId: "tenant"}
	p.commodoreClient = commodoreClient
	p.streamCache.Set("source:stream", streamContext{TenantID: "tenant", BillingModel: "postpaid", RequiresAuthKnown: true}, time.Minute)
	p.SetViewerPlacementAdmission(func(context.Context, ViewerPlacementConnection) (federation.PlacementAdmissionDecision, error) {
		decision := placementDecisionForTest("tenant", "stream", "cluster", "node", "mist_html", placement.Serve)
		decision.SourceGeneration = "source"
		return decision, nil
	})
	refusals := abuseRefusals(t)
	origin, referer := "https://pirate-embed.example", "https://pirate-embed.example/watch"
	trigger := &ipcpb.MistTrigger{NodeId: "node", TenantId: ptrTrigHandlers("tenant"), ClusterId: ptrTrigHandlers("cluster"), TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{
		PlayRewrite: &ipcpb.ViewerResolveTrigger{RequestedStream: "live+stream", OutputType: "HTTP", ViewerHost: "203.0.113.1",
			RequestUrl: "http://edge/json_live+stream.js", Origin: &origin, Referer: &referer}}}
	response, abort, err := p.handlePlayRewrite(trigger)
	refusal, ok := errors.AsType[*control.PlaybackRefusal](err)
	if !ok || !abort || response != "" || refusal.Reason != "policy_denied" {
		t.Fatalf("blocked referrer = %q abort=%t err=%v, want a policy_denied refusal", response, abort, err)
	}
	if count := testutil.ToFloat64(refusals.WithLabelValues("tenant", abuse.ReasonBlocklistedTarget)); count != 1 {
		t.Fatalf("blocklist refusals = %v, want 1", count)
	}
}
