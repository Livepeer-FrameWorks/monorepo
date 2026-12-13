package triggers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/federation"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
)

type startingWebhookFixture struct {
	p      *Processor
	calls  atomic.Int32
	status atomic.Int32
}

// newStartingWebhookFixture returns a processor whose stream is protected by a
// webhook policy pointing at a local receiver and whose source is starting.
func newStartingWebhookFixture(t *testing.T) *startingWebhookFixture {
	t.Helper()
	f := &startingWebhookFixture{}
	f.status.Store(http.StatusForbidden)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.calls.Add(1)
		w.WriteHeader(int(f.status.Load()))
	}))
	t.Cleanup(receiver.Close)

	resetStateTrigHandlers(t)
	f.p = newTestProcessor(t)
	f.p.playbackWebhookDestinations = &restream.DestinationPolicy{
		AllowedCIDRs: []*net.IPNet{{IP: net.ParseIP("127.0.0.1").To4(), Mask: net.CIDRMask(32, 32)}},
	}
	commodoreClient, cleanup, stub := setupCommodoreClientWithStub(t, nil, nil)
	t.Cleanup(cleanup)
	stub.resolvePlaybackResponse = &commodorepb.ResolvePlaybackPolicyResponse{
		Type:          "webhook",
		TenantId:      "tenant",
		WebhookPolicy: &commodorepb.PlaybackWebhookPolicy{Url: receiver.URL + "/access", SecretPt: "shh", TimeoutMs: 2000},
	}
	f.p.commodoreClient = commodoreClient
	f.p.streamCache.Set("source:stream", streamContext{TenantID: "tenant", BillingModel: "postpaid", RequiresAuthKnown: true, RequiresAuth: true}, time.Minute)
	f.p.SetViewerPlacementAdmission(func(context.Context, ViewerPlacementConnection) (federation.PlacementAdmissionDecision, error) {
		return federation.PlacementAdmissionDecision{}, fmt.Errorf("resolve source: %w", control.ErrLiveSourceStarting)
	})
	return f
}

// retry sends one playlist request from the viewer at ip, as a player waiting
// on a starting source does about once a second.
func (f *startingWebhookFixture) retry(t *testing.T, ip string) error {
	t.Helper()
	origin := "https://site.example"
	trigger := &ipcpb.MistTrigger{NodeId: "node", TenantId: ptrTrigHandlers("tenant"), ClusterId: ptrTrigHandlers("cluster"), TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{
		PlayRewrite: &ipcpb.ViewerResolveTrigger{RequestedStream: "live+stream", OutputType: "HLS", ViewerHost: ip,
			RequestUrl: "http://edge/hls/live+stream/index.m3u8", Origin: &origin, Referer: &origin}}}
	response, _, err := f.p.handlePlayRewrite(trigger)
	if response != "" {
		t.Fatalf("response = %q, want no stream for a starting source", response)
	}
	return err
}

func requirePolicyRefusal(t *testing.T, err error) {
	t.Helper()
	var refusal *control.PlaybackRefusal
	if !errors.As(err, &refusal) || refusal.Reason != "policy_denied" || errors.Is(err, control.ErrLiveSourceStarting) {
		t.Fatalf("err = %v, want a policy_denied refusal", err)
	}
}

// A viewer waiting on a starting source retries about once a second, and each
// retry is evaluated against the stream's playback policy. The customer's
// webhook decides once per viewer per window, not once per retry, and its
// deny stays a deny for every retry.
func TestStartingStreamRetriesCallPlaybackWebhookOncePerViewer(t *testing.T) {
	f := newStartingWebhookFixture(t)
	for range 10 {
		requirePolicyRefusal(t, f.retry(t, "203.0.113.1"))
	}
	if got := f.calls.Load(); got != 1 {
		t.Fatalf("webhook calls for 10 retries of one viewer = %d, want 1", got)
	}
}

// Another viewer's request is its own decision.
func TestStartingStreamWebhookDecisionIsPerViewer(t *testing.T) {
	f := newStartingWebhookFixture(t)
	requirePolicyRefusal(t, f.retry(t, "203.0.113.1"))
	requirePolicyRefusal(t, f.retry(t, "203.0.113.2"))
	if got := f.calls.Load(); got != 2 {
		t.Fatalf("webhook calls for two viewers = %d, want 2", got)
	}
}

// Once the window has passed the customer is asked again, and its new answer
// decides: a viewer it now admits is told the source is starting.
func TestStartingStreamWebhookDecisionExpires(t *testing.T) {
	f := newStartingWebhookFixture(t)
	now := time.Unix(1_800_000_000, 0)
	f.p.webhookDecisions.now = func() time.Time { return now }
	requirePolicyRefusal(t, f.retry(t, "203.0.113.1"))
	f.status.Store(http.StatusNoContent)
	now = now.Add(playbackWebhookDecisionTTL - time.Second)
	requirePolicyRefusal(t, f.retry(t, "203.0.113.1"))
	if got := f.calls.Load(); got != 1 {
		t.Fatalf("webhook calls within the window = %d, want 1", got)
	}
	now = now.Add(time.Second)
	if err := f.retry(t, "203.0.113.1"); !errors.Is(err, control.ErrLiveSourceStarting) {
		t.Fatalf("err = %v, want the starting answer once the webhook admits", err)
	}
	if got := f.calls.Load(); got != 2 {
		t.Fatalf("webhook calls after the window = %d, want 2", got)
	}
}

// Only the customer's 2xx or 403 is reused. An error status is asked again on
// every request and still refuses the viewer, never answering it as starting.
func TestStartingStreamWebhookErrorsAreNotReused(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusTooManyRequests, http.StatusFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			f := newStartingWebhookFixture(t)
			f.status.Store(int32(status))
			for range 3 {
				requirePolicyRefusal(t, f.retry(t, "203.0.113.1"))
			}
			if got := f.calls.Load(); got != 3 {
				t.Fatalf("webhook calls for 3 requests answered %d = %d, want 3", status, got)
			}
		})
	}
}

// A webhook that cannot be reached is not reused either.
func TestStartingStreamWebhookUnreachableIsNotReused(t *testing.T) {
	f := newStartingWebhookFixture(t)
	f.p.playbackWebhookDestinations = &restream.DestinationPolicy{}
	for range 3 {
		requirePolicyRefusal(t, f.retry(t, "203.0.113.1"))
	}
	if got := len(f.p.webhookDecisions.entries); got != 0 {
		t.Fatalf("decision cache holds %d entries after blocked calls, want 0", got)
	}
}

// An allow is reused for the window too, but USER_NEW, which admits the media
// session, always asks the customer itself.
func TestStartingStreamWebhookAllowIsNotReusedByUserNew(t *testing.T) {
	f := newStartingWebhookFixture(t)
	f.status.Store(http.StatusOK)
	for range 3 {
		if err := f.retry(t, "203.0.113.1"); !errors.Is(err, control.ErrLiveSourceStarting) {
			t.Fatalf("err = %v, want the starting answer for an admitted viewer", err)
		}
	}
	if got := f.calls.Load(); got != 1 {
		t.Fatalf("webhook calls for 3 admitted retries = %d, want 1", got)
	}
	origin := "https://site.example"
	viewer := &ipcpb.ViewerConnectTrigger{StreamName: "stream", SessionId: "sess", Host: "203.0.113.1", Connector: "HLS",
		RequestUrl: "http://edge/hls/live+stream/index.m3u8", Origin: &origin, Referer: &origin}
	info := streamContext{TenantID: "tenant", RequiresAuthKnown: true, RequiresAuth: true}
	if decision, err := f.p.enforcePlaybackPolicy(context.Background(), "stream", info, viewer); err != nil || decision != "true" {
		t.Fatalf("USER_NEW decision = %q, %v; want true", decision, err)
	}
	if got := f.calls.Load(); got != 2 {
		t.Fatalf("webhook calls after USER_NEW = %d, want 2", got)
	}
}

// The cache never holds more than its bound, dropping the oldest first.
func TestPlaybackWebhookDecisionCacheIsBounded(t *testing.T) {
	c := newPlaybackWebhookDecisionCache()
	c.max = 3
	for i := range 5 {
		c.put(fmt.Sprint(i), playbackWebhookDecision{allowed: true})
	}
	if len(c.entries) != 3 || len(c.order) != 3 {
		t.Fatalf("entries=%d order=%d, want 3 each", len(c.entries), len(c.order))
	}
	for i, want := range []bool{false, false, true, true, true} {
		if _, ok := c.get(fmt.Sprint(i)); ok != want {
			t.Fatalf("entry %d present = %t, want %t", i, ok, want)
		}
	}
}
