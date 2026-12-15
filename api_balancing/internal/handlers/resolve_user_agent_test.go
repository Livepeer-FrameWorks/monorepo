package handlers

import (
	"context"
	"net/http"
	"testing"

	"frameworks/api_balancing/internal/triggers"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// The viewer's player calls the HTTP resolve itself, so the request's own
// User-Agent header is the viewer's: the webhook policy is evaluated with it,
// cleaned, and a request that sent none is evaluated with an empty one.
func TestHTTPResolveWebhookPolicySeesRequestUserAgent(t *testing.T) {
	webhook := &commodorepb.ResolvePlaybackPolicyResponse{Type: "webhook", TenantId: "owner",
		WebhookPolicy: &commodorepb.PlaybackWebhookPolicy{Url: "https://hooks.example/access", SecretPt: "shh"}}
	for _, tc := range []struct {
		name      string
		userAgent string
		want      string
	}{
		{"reported", "Mozilla/5.0 (SmartTV; Tizen 6.0)\x07 ExamplePlayer/2.1", "Mozilla/5.0 (SmartTV; Tizen 6.0) ExamplePlayer/2.1"},
		{"sent none", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupPreparedViewerHTTP(t, false, &commodoreBalancingFake{
				playbackID: func(context.Context, *commodorepb.ResolvePlaybackIDRequest) (*commodorepb.ResolvePlaybackIDResponse, error) {
					return &commodorepb.ResolvePlaybackIDResponse{InternalName: "live+internal", TenantId: "owner", StreamId: "stream", RequiresAuth: true}, nil
				},
				playbackPolicy: func(context.Context, *commodorepb.ResolvePlaybackPolicyRequest) (*commodorepb.ResolvePlaybackPolicyResponse, error) {
					return webhook, nil
				},
			})
			var seen []*ipcpb.ViewerConnectTrigger
			previous := evaluateHTTPResolvePlaybackPolicy
			evaluateHTTPResolvePlaybackPolicy = func(_ context.Context, _ logging.Logger, _ string, viewer *ipcpb.ViewerConnectTrigger, policy *commodorepb.ResolvePlaybackPolicyResponse, _ triggers.SigningKeyUseRecorder) string {
				if policy.GetType() != "webhook" {
					t.Fatalf("policy = %+v, want the webhook policy", policy)
				}
				seen = append(seen, viewer)
				return "false"
			}
			t.Cleanup(func() { evaluateHTTPResolvePlaybackPolicy = previous })

			c, w := playbackCtxArms(t, "public/hls/index.m3u8")
			c.Request.Header.Del("User-Agent")
			if tc.userAgent != "" {
				c.Request.Header.Set("User-Agent", tc.userAgent)
			}
			HandleGenericViewerPlayback(c)
			if w.Code != http.StatusForbidden || len(seen) != 1 {
				t.Fatalf("status=%d evaluations=%d body=%s", w.Code, len(seen), w.Body.String())
			}
			viewer := seen[0]
			if viewer.UserAgent == nil || viewer.GetUserAgent() != tc.want {
				t.Fatalf("webhook viewer User-Agent = %v, want %q", viewer.UserAgent, tc.want)
			}
			if viewer.GetConnector() != triggers.ResolveHTTPConnector {
				t.Fatalf("connector = %q", viewer.GetConnector())
			}
		})
	}
}
