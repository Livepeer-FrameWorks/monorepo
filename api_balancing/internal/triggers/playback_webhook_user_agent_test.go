package triggers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/federation"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"google.golang.org/protobuf/proto"
)

const webhookUserAgentSecret = "shh"

type webhookUserAgentReceiver struct {
	p      *Processor
	policy *commodorepb.PlaybackWebhookPolicy
	calls  atomic.Int32
	mu     sync.Mutex
	bodies [][]byte
	sigs   []string
}

func newWebhookUserAgentReceiver(t *testing.T, status int) *webhookUserAgentReceiver {
	t.Helper()
	r := &webhookUserAgentReceiver{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.bodies = append(r.bodies, body)
		r.sigs = append(r.sigs, req.Header.Get("X-Frameworks-Signature"))
		r.mu.Unlock()
		r.calls.Add(1)
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	r.p = newTestProcessor(t)
	r.p.playbackWebhookDestinations = &restream.DestinationPolicy{
		AllowedCIDRs: []*net.IPNet{{IP: net.ParseIP("127.0.0.1").To4(), Mask: net.CIDRMask(32, 32)}},
	}
	r.policy = &commodorepb.PlaybackWebhookPolicy{Url: srv.URL + "/access", SecretPt: webhookUserAgentSecret, TimeoutMs: 2000}
	return r
}

func webhookUserAgentViewer(userAgent *string) *ipcpb.ViewerConnectTrigger {
	origin := "https://site.example"
	return &ipcpb.ViewerConnectTrigger{StreamName: "live+stream", SessionId: "sess", Host: "203.0.113.1",
		Connector: "HLS", RequestUrl: "http://edge/hls/live+stream/index.m3u8", Origin: &origin, Referer: &origin, UserAgent: userAgent}
}

// The viewer's User-Agent travels in the signed body next to origin and
// referer, so the signature the customer verifies covers it.
func TestPlaybackWebhookSignedBodyCarriesViewerUserAgent(t *testing.T) {
	r := newWebhookUserAgentReceiver(t, http.StatusNoContent)
	ua := "Mozilla/5.0 (SmartTV; Tizen 6.0) ExamplePlayer/2.1"
	d := r.p.enforceWebhookPolicy(context.Background(), "stream", webhookUserAgentViewer(&ua), r.policy)
	if !d.Allowed {
		t.Fatalf("decision = %+v, want allow", d)
	}
	if len(r.bodies) != 1 {
		t.Fatalf("webhook calls = %d, want 1", len(r.bodies))
	}
	mac := hmac.New(sha256.New, []byte(webhookUserAgentSecret))
	mac.Write(r.bodies[0])
	if want := "sha256=" + hex.EncodeToString(mac.Sum(nil)); r.sigs[0] != want {
		t.Fatalf("signature = %q, want %q over the body received", r.sigs[0], want)
	}
	var payload map[string]any
	if err := json.Unmarshal(r.bodies[0], &payload); err != nil {
		t.Fatal(err)
	}
	if got := payload["userAgent"]; got != ua {
		t.Fatalf("payload userAgent = %#v, want %q; body %s", got, ua, r.bodies[0])
	}
	if payload["origin"] != "https://site.example" || payload["referer"] != "https://site.example" {
		t.Fatalf("payload origin/referer changed: %s", r.bodies[0])
	}
}

// A request whose User-Agent was not reported (a resolve from a backend, or an
// edge whose Mist predates the User-Agent line) carries no userAgent key, so the
// customer can tell it apart from a viewer that sent none.
func TestPlaybackWebhookBodyOmitsUnreportedUserAgent(t *testing.T) {
	r := newWebhookUserAgentReceiver(t, http.StatusNoContent)
	empty := ""
	for _, ua := range []*string{nil, &empty} {
		r.p.enforceWebhookPolicy(context.Background(), "stream", webhookUserAgentViewer(ua), r.policy)
	}
	if len(r.bodies) != 2 {
		t.Fatalf("webhook calls = %d, want 2", len(r.bodies))
	}
	var unreported, reportedEmpty map[string]any
	if err := json.Unmarshal(r.bodies[0], &unreported); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(r.bodies[1], &reportedEmpty); err != nil {
		t.Fatal(err)
	}
	if _, ok := unreported["userAgent"]; ok {
		t.Fatalf("unreported User-Agent body carries userAgent: %s", r.bodies[0])
	}
	if got, ok := reportedEmpty["userAgent"]; !ok || got != "" {
		t.Fatalf("empty reported User-Agent body userAgent = %#v (present %v), want \"\"", got, ok)
	}
}

// A reused webhook answer is keyed on the User-Agent: a deny for one client
// must not answer a viewer presenting another, nor one whose User-Agent was
// not reported.
func TestPlaybackWebhookDecisionIsPerUserAgent(t *testing.T) {
	r := newWebhookUserAgentReceiver(t, http.StatusForbidden)
	ctx := withPlaybackWebhookDecisionReuse(context.Background())
	first, second, empty := "BadBot/1.0", "Mozilla/5.0 GoodBrowser", ""
	for _, ua := range []*string{&first, &first, &second, &empty, nil} {
		if d := r.p.enforceWebhookPolicy(ctx, "stream", webhookUserAgentViewer(ua), r.policy); d.Allowed {
			t.Fatalf("decision = %+v, want the customer's deny", d)
		}
	}
	if got := r.calls.Load(); got != 4 {
		t.Fatalf("webhook calls = %d, want 4: one per distinct User-Agent, the repeat reused", got)
	}
}

// A PLAY_REWRITE whose request the policy decides (here a playlist of a
// starting source) carries the User-Agent Mist reports on line 8 in the signed
// body; one from an edge whose Mist predates that line carries no userAgent.
func TestPlayRewriteWebhookBodyCarriesViewerUserAgent(t *testing.T) {
	r := newWebhookUserAgentReceiver(t, http.StatusNoContent)
	resetStateTrigHandlers(t)
	commodoreClient, cleanup, stub := setupCommodoreClientWithStub(t, nil, nil)
	t.Cleanup(cleanup)
	stub.resolvePlaybackResponse = &commodorepb.ResolvePlaybackPolicyResponse{Type: "webhook", TenantId: "tenant", WebhookPolicy: r.policy}
	r.p.commodoreClient = commodoreClient
	r.p.streamCache.Set("source:stream", streamContext{TenantID: "tenant", BillingModel: "postpaid", RequiresAuthKnown: true, RequiresAuth: true}, time.Minute)
	r.p.SetViewerPlacementAdmission(func(context.Context, ViewerPlacementConnection) (federation.PlacementAdmissionDecision, error) {
		return federation.PlacementAdmissionDecision{}, control.ErrLiveSourceStarting
	})
	ua := "Mozilla/5.0 (X11; Linux x86_64) Firefox/133.0"
	origin := "https://site.example"
	for _, viewer := range []struct {
		ip    string
		agent *string
	}{{"203.0.113.1", &ua}, {"203.0.113.2", nil}} {
		trigger := &ipcpb.MistTrigger{NodeId: "node", TenantId: ptrTrigHandlers("tenant"), ClusterId: ptrTrigHandlers("cluster"), TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{
			PlayRewrite: &ipcpb.ViewerResolveTrigger{RequestedStream: "live+stream", OutputType: "HLS", ViewerHost: viewer.ip,
				RequestUrl: "http://edge/hls/live+stream/index.m3u8", Origin: &origin, Referer: &origin, UserAgent: viewer.agent}}}
		r.p.handlePlayRewrite(trigger)
	}
	if len(r.bodies) != 2 {
		t.Fatalf("webhook calls = %d, want 2", len(r.bodies))
	}
	var reported, unreported map[string]any
	if err := json.Unmarshal(r.bodies[0], &reported); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(r.bodies[1], &unreported); err != nil {
		t.Fatal(err)
	}
	if got := reported["userAgent"]; got != ua {
		t.Fatalf("PLAY_REWRITE body userAgent = %#v, want %q; body %s", got, ua, r.bodies[0])
	}
	if _, ok := unreported["userAgent"]; ok {
		t.Fatalf("PLAY_REWRITE from an older Mist carries userAgent: %s", r.bodies[1])
	}
}

// The viewer a resolve request is evaluated as carries the request's reported
// User-Agent into the signed webhook body, cleaned and bounded like the
// edge's; a resolve whose caller reported none carries no userAgent key.
func TestResolveViewerUserAgentSignedIntoWebhookBody(t *testing.T) {
	r := newWebhookUserAgentReceiver(t, http.StatusNoContent)
	reported := " Mozilla/5.0 (X11)\x07 Player/1 " + strings.Repeat("x", 600)
	empty := ""
	for _, ua := range []*string{&reported, &empty, nil} {
		req := &sharedpb.ViewerEndpointRequest{ContentId: "pid", ViewerIp: proto.String("203.0.113.9"), ViewerUserAgent: ua}
		viewer := ResolveViewerTrigger(req, "stream", ResolveHTTPConnector)
		if d := r.p.enforceWebhookPolicy(context.Background(), "stream", viewer, r.policy); !d.Allowed {
			t.Fatalf("decision = %+v, want allow", d)
		}
	}
	if len(r.bodies) != 3 {
		t.Fatalf("webhook calls = %d, want 3", len(r.bodies))
	}
	payloads := make([]map[string]any, len(r.bodies))
	for i, body := range r.bodies {
		if err := json.Unmarshal(body, &payloads[i]); err != nil {
			t.Fatal(err)
		}
	}
	want := mist.ViewerUserAgent(reported)
	if got := payloads[0]["userAgent"]; got != want || len(want) != 512 || strings.ContainsRune(want, '\x07') {
		t.Fatalf("resolve body userAgent = %#v, want the cleaned %q; body %s", got, want, r.bodies[0])
	}
	if got, ok := payloads[1]["userAgent"]; !ok || got != "" {
		t.Fatalf("resolve with an empty reported User-Agent: userAgent = %#v (present %v), want \"\"", got, ok)
	}
	if _, ok := payloads[2]["userAgent"]; ok {
		t.Fatalf("resolve without a reported User-Agent carries userAgent: %s", r.bodies[2])
	}
}
