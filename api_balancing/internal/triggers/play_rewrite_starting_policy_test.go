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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A placement that fails for any reason (capacity, policy evidence that moved,
// an unavailable dependency, a placement denial) never answers before the
// stream's playback policy: a viewer the policy refuses is refused, and is not
// told to retry nor shown what placement found. Staging served "Playback
// temporarily unavailable" to a valid token from another site while placement
// briefly reported capacity exhausted.
func TestPlayRewritePolicyRefusalPrecedesEveryPlacementFailure(t *testing.T) {
	priv, pubPEM := mustGeneratePlaybackAuthKey(t)
	const kid = "kid-placement"
	valid := mintPlaybackAuthJWT(t, priv, kid)
	reported := func(s string) *string { return &s }

	failures := map[string]error{
		"capacity exhausted": status.Error(codes.FailedPrecondition, "selected destination no longer satisfies placement policy (PREPARATION_OUTCOME_CAPACITY_EXHAUSTED)"),
		"evidence moved":     status.Error(codes.FailedPrecondition, "placement outcome no longer matches current policy evidence"),
		"unavailable":        status.Error(codes.Unavailable, "selected destination source evidence is unavailable"),
		"placement denied":   status.Error(codes.PermissionDenied, "placement authority denied"),
		"source starting":    fmt.Errorf("resolve source: %w", control.ErrLiveSourceStarting),
	}
	for failureName, failure := range failures {
		for _, tc := range []struct {
			name        string
			token       string
			origin      *string
			wantPolicy  bool
			allowedSite bool
		}{
			{name: "valid token from another site", token: valid, origin: reported("https://other.example"), wantPolicy: true},
			{name: "valid token without origin", token: valid, origin: reported(""), wantPolicy: true},
			{name: "no token", origin: reported("https://allowed.example"), wantPolicy: true},
			{name: "valid token from the allowed site", token: valid, origin: reported("https://allowed.example"), allowedSite: true},
		} {
			t.Run(failureName+"/"+tc.name, func(t *testing.T) {
				resetStateTrigHandlers(t)
				p := newTestProcessor(t)
				commodoreClient, cleanup, stub := setupCommodoreClientWithStub(t, nil, nil)
				t.Cleanup(cleanup)
				stub.resolvePlaybackResponse = &commodorepb.ResolvePlaybackPolicyResponse{
					Type:           "jwt",
					TenantId:       "tenant",
					AllowedOrigins: []string{"https://allowed.example"},
					JwtPolicy: &commodorepb.PlaybackJwtPolicy{
						AllowedKids: []string{kid},
						ActiveKeys:  []*commodorepb.PlaybackSigningKey{{Kid: kid, PublicKeyPem: pubPEM}},
					},
				}
				p.commodoreClient = commodoreClient
				p.streamCache.Set("source:stream", streamContext{TenantID: "tenant", BillingModel: "postpaid", RequiresAuthKnown: true, RequiresAuth: true}, time.Minute)
				p.SetViewerPlacementAdmission(func(context.Context, ViewerPlacementConnection) (federation.PlacementAdmissionDecision, error) {
					return federation.PlacementAdmissionDecision{}, failure
				})
				requestURL := "http://edge/json_live+stream.js"
				if tc.token != "" {
					requestURL += "?fwjwt=" + tc.token
				}
				trigger := &ipcpb.MistTrigger{NodeId: "node", TenantId: ptrTrigHandlers("tenant"), ClusterId: ptrTrigHandlers("cluster"), TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{
					PlayRewrite: &ipcpb.ViewerResolveTrigger{RequestedStream: "live+stream", OutputType: "HTTP", ViewerHost: "203.0.113.1", RequestUrl: requestURL,
						ViewerToken: tc.token, Origin: tc.origin, Referer: tc.origin}}}
				response, abort, err := p.handlePlayRewrite(trigger)
				if response != "" {
					t.Fatalf("response = %q, want no stream when placement failed", response)
				}
				var refusal *control.PlaybackRefusal
				if !errors.As(err, &refusal) {
					if tc.wantPolicy || failureName == "placement denied" {
						t.Fatalf("abort=%t err=%v, want a refusal", abort, err)
					}
					return
				}
				if !abort {
					t.Fatalf("a refusal was not aborted: %v", err)
				}
				if tc.wantPolicy && refusal.Reason != "policy_denied" {
					t.Fatalf("refusal reason = %q (%v), want policy_denied before placement's answer", refusal.Reason, err)
				}
				if tc.allowedSite && refusal.Reason == "policy_denied" {
					t.Fatalf("the policy refused a valid token from the allowed site: %v", err)
				}
			})
		}
	}
}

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
