package handlers

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"frameworks/api_sidecar/internal/control"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Helmsman's own stream info reads carry its marker, and its PLAY_REWRITE
// reaches Foghorn as a sidecar read with the viewer's headers and token
// forwarded and the marker removed from the request URL.
func TestHandlePlayRewriteForwardsSidecarReadAndViewerHeaders(t *testing.T) {
	setupTriggerTest(t, "tenant-sidecar-read")
	own := mistJSONURL("http://localhost:4242", "vod+asset", "metaeverywhere=1")
	parsed, err := url.Parse(own)
	if err != nil || parsed.Query().Get(sidecarReadParam) != sidecarReadMarker || parsed.Query().Get("metaeverywhere") != "1" {
		t.Fatalf("Helmsman's own json_ URL lacks its marker: %q", own)
	}
	forgedParsed, _ := url.Parse(own)
	forgedQuery := forgedParsed.Query()
	forgedQuery.Set(sidecarReadParam, strings.Repeat("0", len(sidecarReadMarker)))
	forgedParsed.RawQuery = forgedQuery.Encode()
	duplicated := own + "&" + sidecarReadParam + "=" + sidecarReadMarker

	for _, tc := range []struct {
		name, payload string
		wantSidecar   bool
		wantOrigin    *string
		wantToken     string
	}{
		{name: "own read", payload: "vod+asset\n::1\nHTTP\n" + own + "\n\n\n\n", wantSidecar: true, wantOrigin: ptr("")},
		{name: "own read from a Mist without header reporting", payload: "vod+asset\n::1\nHTTP\n" + own, wantSidecar: true},
		{name: "guessed marker", payload: "vod+asset\n203.0.113.4\nHTTP\n" + forgedParsed.String() + "\nhttps://embed.example\n\n\n", wantOrigin: ptr("https://embed.example")},
		{name: "marker given twice", payload: "vod+asset\n203.0.113.4\nHTTP\n" + duplicated + "\n\n\n\n", wantOrigin: ptr("")},
		{name: "viewer with a bearer token", payload: "live+s\n203.0.113.4\nHTTP\nhttp://edge/json_live+s.js?fwsid=a\nhttps://embed.example\nhttps://embed.example/w\nheader.token.sig\n", wantOrigin: ptr("https://embed.example"), wantToken: "header.token.sig"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var forwarded *ipcpb.ViewerResolveTrigger
			stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
				forwarded = trigger.GetPlayRewrite()
				return &control.MistTriggerResult{Response: "vod+asset"}, nil
			})
			ctx, recorder := newWebhookContext(tc.payload)
			HandlePlayRewrite(ctx)
			if recorder.Code != http.StatusOK || forwarded == nil {
				t.Fatalf("PLAY_REWRITE not forwarded: %d %q", recorder.Code, recorder.Body.String())
			}
			if forwarded.GetSidecarRead() != tc.wantSidecar {
				t.Fatalf("sidecar_read=%t, want %t", forwarded.GetSidecarRead(), tc.wantSidecar)
			}
			if strings.Contains(forwarded.GetRequestUrl(), sidecarReadParam) {
				t.Fatalf("the read marker was forwarded: %q", forwarded.GetRequestUrl())
			}
			if (forwarded.Origin == nil) != (tc.wantOrigin == nil) || (tc.wantOrigin != nil && forwarded.GetOrigin() != *tc.wantOrigin) {
				t.Fatalf("origin=%v, want %v", forwarded.Origin, tc.wantOrigin)
			}
			if forwarded.GetViewerToken() != tc.wantToken {
				t.Fatalf("viewer token=%q, want %q", forwarded.GetViewerToken(), tc.wantToken)
			}
		})
	}
}

func ptr(s string) *string { return &s }
