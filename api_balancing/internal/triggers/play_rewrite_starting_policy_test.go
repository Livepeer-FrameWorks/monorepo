package triggers

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/federation"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/golang-jwt/jwt/v5"
)

// A media request for a stream whose source is starting is answered as
// unavailable, which Helmsman turns into a 503 that players retry every
// second. A request the stream's playback policy refuses is denied instead,
// whatever the source's state: an expired viewer token on an HLS playlist
// request (Mist reports the URL's jwt as the session token) is never told to
// retry. The policy decides only where Mist reports the request's headers;
// without them a viewer's origin cannot be checked, so the starting answer
// stands and USER_NEW decides once the source is live.
func TestPlayRewriteOfStartingStreamAppliesPlaybackPolicy(t *testing.T) {
	priv, pubPEM := mustGeneratePlaybackAuthKey(t)
	const kid = "kid-starting"
	valid := mintPlaybackAuthJWT(t, priv, kid)
	expiredJWT := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{"sub": "stack-expired-viewer", "exp": time.Now().Add(-10 * time.Minute).Unix()})
	expiredJWT.Header["kid"] = kid
	expired, err := expiredJWT.SignedString(priv)
	if err != nil {
		t.Fatalf("sign expired token: %v", err)
	}
	reported := func(s string) *string { return &s }

	for _, tc := range []struct {
		name         string
		token        string
		origin       *string
		requiresAuth bool
		wantRefusal  bool
	}{
		{name: "expired token", token: expired, origin: reported(""), requiresAuth: true, wantRefusal: true},
		{name: "no token", origin: reported(""), requiresAuth: true, wantRefusal: true},
		{name: "valid token", token: valid, origin: reported(""), requiresAuth: true},
		{name: "public stream", origin: reported("")},
		{name: "expired token from a Mist without header reporting", token: expired, requiresAuth: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := resetStateTrigHandlers(t)
			p := newTestProcessor(t)
			commodoreClient, cleanup, stub := setupCommodoreClientWithStub(t, nil, nil)
			t.Cleanup(cleanup)
			stub.resolvePlaybackResponse = &commodorepb.ResolvePlaybackPolicyResponse{
				Type:     "jwt",
				TenantId: "tenant",
				JwtPolicy: &commodorepb.PlaybackJwtPolicy{
					AllowedKids: []string{kid},
					ActiveKeys:  []*commodorepb.PlaybackSigningKey{{Kid: kid, PublicKeyPem: pubPEM}},
				},
			}
			p.commodoreClient = commodoreClient
			p.streamCache.Set("source:stream", streamContext{TenantID: "tenant", BillingModel: "postpaid", RequiresAuthKnown: true, RequiresAuth: tc.requiresAuth}, time.Minute)
			p.SetViewerPlacementAdmission(func(context.Context, ViewerPlacementConnection) (federation.PlacementAdmissionDecision, error) {
				return federation.PlacementAdmissionDecision{}, fmt.Errorf("resolve source: %w", control.ErrLiveSourceStarting)
			})
			requestURL := "http://edge/hls/live+stream/index.m3u8"
			if tc.token != "" {
				requestURL += "?jwt=" + tc.token
			}
			trigger := &ipcpb.MistTrigger{NodeId: "node", TenantId: ptrTrigHandlers("tenant"), ClusterId: ptrTrigHandlers("cluster"), TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{
				PlayRewrite: &ipcpb.ViewerResolveTrigger{RequestedStream: "live+stream", OutputType: "HLS", ViewerHost: "203.0.113.1", RequestUrl: requestURL,
					ViewerToken: tc.token, Origin: tc.origin, Referer: tc.origin}}}
			response, abort, err := p.handlePlayRewrite(trigger)
			if response != "" {
				t.Fatalf("response = %q, want no stream for a starting source", response)
			}
			var refusal *control.PlaybackRefusal
			if tc.wantRefusal {
				if !abort || !errors.As(err, &refusal) || errors.Is(err, control.ErrLiveSourceStarting) {
					t.Fatalf("abort=%t err=%v, want a refusal by the playback policy", abort, err)
				}
			} else if abort || errors.As(err, &refusal) || !errors.Is(err, control.ErrLiveSourceStarting) {
				t.Fatalf("abort=%t err=%v, want the retryable starting answer", abort, err)
			}
			if stats := sm.GetVirtualViewerStats(); stats.Active != 0 {
				t.Fatal("a request for a starting source started a viewer")
			}
		})
	}
}
