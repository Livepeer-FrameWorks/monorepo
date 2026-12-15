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
	"sync"
	"sync/atomic"
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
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

// A request whose User-Agent was not reported (a pre-playback check, or an
// edge whose Mist predates the USER_NEW User-Agent line) carries no userAgent
// key, so the customer can tell it apart from a viewer that sent none.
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
