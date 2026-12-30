package triggers

import (
	"context"
	"testing"
	"time"

	"frameworks/api_balancing/internal/federation"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Mist answers json_<stream>.js and info_<stream>.js with the stream's tracks
// and source URLs and opens no viewer session for them, so USER_NEW never
// runs. Their PLAY_REWRITE is where a protected stream's playback policy
// applies: a request without a passing credential or from a disallowed origin
// gets no stream info.
func TestPlayRewriteStreamInfoFollowsPlaybackPolicy(t *testing.T) {
	priv, pubPEM := mustGeneratePlaybackAuthKey(t)
	const kid = "kid-stream-info"
	token := mintPlaybackAuthJWT(t, priv, kid)
	observed := func(origin, referer string) (*string, *string) { return &origin, &referer }
	embedOrigin, embedReferer := observed("https://embed.example", "https://embed.example/watch")
	otherOrigin, otherReferer := observed("https://other.example", "https://other.example/watch")
	emptyOrigin, emptyReferer := observed("", "")

	for _, tc := range []struct {
		name            string
		connector       string
		requestURL      string
		viewerToken     string
		origin, referer *string
		sidecarRead     bool
		requiresAuth    bool
		allowedOrigins  []string
		wantAllowed     bool
	}{
		{name: "json_ without a token", connector: "HTTP", requestURL: "http://edge/json_live+stream.js?metaeverywhere=1&fwsid=attach", origin: embedOrigin, referer: embedReferer, requiresAuth: true},
		{name: "info_ without a token", connector: "HTTP", requestURL: "http://edge/info_live+stream.js", origin: emptyOrigin, referer: emptyReferer, requiresAuth: true},
		{name: "smil without a token", connector: "HTTP", requestURL: "http://edge/live+stream.smil", origin: embedOrigin, referer: embedReferer, requiresAuth: true},
		{name: "json_ websocket upgrade without a token", connector: "HTTP", requestURL: "ws://edge/json_live+stream.js?rate=1", origin: embedOrigin, referer: emptyReferer, requiresAuth: true},
		{name: "json_ with an invalid token", connector: "HTTP", requestURL: "http://edge/json_live+stream.js?fwjwt=not.a.jwt", origin: embedOrigin, referer: embedReferer, requiresAuth: true},
		{name: "json_ with fwjwt", connector: "HTTP", requestURL: "http://edge/json_live+stream.js?fwjwt=" + token, origin: embedOrigin, referer: embedReferer, requiresAuth: true, wantAllowed: true},
		{name: "json_ with a bearer token", connector: "HTTP", requestURL: "http://edge/json_live+stream.js", viewerToken: token, origin: embedOrigin, referer: embedReferer, requiresAuth: true, wantAllowed: true},
		{name: "json_ from an allowed origin", connector: "HTTP", requestURL: "http://edge/json_live+stream.js?fwjwt=" + token, origin: embedOrigin, referer: embedReferer, requiresAuth: true, allowedOrigins: []string{"https://embed.example"}, wantAllowed: true},
		{name: "json_ from a disallowed origin", connector: "HTTP", requestURL: "http://edge/json_live+stream.js?fwjwt=" + token, origin: otherOrigin, referer: otherReferer, requiresAuth: true, allowedOrigins: []string{"https://embed.example"}},
		{name: "json_ of a public stream", connector: "HTTP", requestURL: "http://edge/json_live+stream.js", origin: embedOrigin, referer: embedReferer, wantAllowed: true},
		// A Mist build that predates header reporting sends four lines: its
		// stream info stays unchecked, as before, since it cannot report the
		// bearer token or origin a viewer's media session presents.
		{name: "json_ from a Mist without header reporting", connector: "HTTP", requestURL: "http://edge/json_live+stream.js", requiresAuth: true, allowedOrigins: []string{"https://embed.example"}, wantAllowed: true},
		// Helmsman's own boots and header generation read stream info with
		// its marker and no viewer credential.
		{name: "Helmsman's own json_ read", connector: "HTTP", requestURL: "http://localhost:8080/json_live+stream.js?metaeverywhere=1", origin: emptyOrigin, referer: emptyReferer, sidecarRead: true, requiresAuth: true, wantAllowed: true},
		{name: "JPG from an allowed origin", connector: "JPG", requestURL: "http://edge/live+stream.jpg?fwjwt=" + token, origin: embedOrigin, referer: embedReferer, requiresAuth: true, allowedOrigins: []string{"https://embed.example"}, wantAllowed: true},
		{name: "JPG from a disallowed origin", connector: "JPG", requestURL: "http://edge/live+stream.jpg?fwjwt=" + token, origin: otherOrigin, referer: otherReferer, requiresAuth: true, allowedOrigins: []string{"https://embed.example"}},
		// JPG previews were policy-checked before header reporting existed;
		// without it an origin rule cannot be checked and still refuses.
		{name: "JPG from a Mist without header reporting", connector: "JPG", requestURL: "http://edge/live+stream.jpg?fwjwt=" + token, requiresAuth: true, allowedOrigins: []string{"https://embed.example"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := resetStateTrigHandlers(t)
			p := newTestProcessor(t)
			commodoreClient, cleanup, stub := setupCommodoreClientWithStub(t, nil, nil)
			t.Cleanup(cleanup)
			stub.resolvePlaybackResponse = &commodorepb.ResolvePlaybackPolicyResponse{
				Type:           "jwt",
				TenantId:       "tenant",
				AllowedOrigins: tc.allowedOrigins,
				JwtPolicy: &commodorepb.PlaybackJwtPolicy{
					AllowedKids: []string{kid},
					ActiveKeys:  []*commodorepb.PlaybackSigningKey{{Kid: kid, PublicKeyPem: pubPEM}},
				},
			}
			p.commodoreClient = commodoreClient
			p.streamCache.Set("source:stream", streamContext{TenantID: "tenant", BillingModel: "postpaid", RequiresAuthKnown: true, RequiresAuth: tc.requiresAuth}, time.Minute)
			p.SetViewerPlacementAdmission(func(_ context.Context, connection ViewerPlacementConnection) (federation.PlacementAdmissionDecision, error) {
				format, err := connection.protocol()
				if err != nil {
					t.Fatalf("connector %s: %v", connection.Connector, err)
				}
				decision := placementDecisionForTest("tenant", "stream", "cluster", "node", format, placement.Serve)
				decision.SourceGeneration = "source"
				return decision, nil
			})
			trigger := &ipcpb.MistTrigger{NodeId: "node", TenantId: ptrTrigHandlers("tenant"), ClusterId: ptrTrigHandlers("cluster"), TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{
				PlayRewrite: &ipcpb.ViewerResolveTrigger{RequestedStream: "live+stream", OutputType: tc.connector, ViewerHost: "203.0.113.1", RequestUrl: tc.requestURL,
					ViewerToken: tc.viewerToken, Origin: tc.origin, Referer: tc.referer, SidecarRead: tc.sidecarRead}}}
			response, abort, err := p.handlePlayRewrite(trigger)
			if tc.wantAllowed {
				if err != nil || abort || response != "live+stream" {
					t.Fatalf("request refused: %q abort=%t err=%v", response, abort, err)
				}
			} else if err == nil || !abort || response != "" {
				t.Fatalf("request answered %q abort=%t err=%v, want a refusal by the playback policy", response, abort, err)
			}
			if stats := sm.GetVirtualViewerStats(); stats.Active != 0 {
				t.Fatal("a non-media request started a viewer")
			}
		})
	}
}

// Mist 4c96dd439 counts a DTSC play and an SRT play on the protocol port as
// output sessions, for which USER_NEW never runs, so their PLAY_REWRITE is
// where a protected stream's playback policy applies.
func TestPlayRewriteOutputSessionPlayFollowsPlaybackPolicy(t *testing.T) {
	priv, pubPEM := mustGeneratePlaybackAuthKey(t)
	const kid = "kid-dtsc"
	token := mintPlaybackAuthJWT(t, priv, kid)
	empty := ""
	for _, conn := range []struct {
		connector, format, base, join string
	}{
		{connector: "DTSC", format: "dtsc", base: "dtsc://edge:4200/live+stream", join: "?"},
		{connector: "TSSRT", format: "srt_pull", base: "srt://edge:8889?streamid=live+stream", join: "&"},
	} {
		for _, tc := range []struct {
			name         string
			query        string
			headers      *string
			requiresAuth bool
			wantAllowed  bool
		}{
			{name: "no token", headers: &empty, requiresAuth: true},
			{name: "no token from a Mist without header reporting", requiresAuth: true},
			{name: "a source credential no pull has", query: "token=fwpull_unknown.x", headers: &empty, requiresAuth: true},
			{name: "an invalid token", query: "fwjwt=not.a.jwt", headers: &empty, requiresAuth: true},
			{name: "a passing token", query: "fwjwt=" + token, headers: &empty, requiresAuth: true, wantAllowed: true},
			{name: "a public stream", headers: &empty, wantAllowed: true},
		} {
			t.Run(conn.connector+"/"+tc.name, func(t *testing.T) {
				requestURL := conn.base
				if tc.query != "" {
					requestURL += conn.join + tc.query
				}
				resetStateTrigHandlers(t)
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
					decision := placementDecisionForTest("tenant", "stream", "cluster", "node", conn.format, placement.Serve)
					decision.SourceGeneration = "source"
					return decision, nil
				})
				trigger := &ipcpb.MistTrigger{NodeId: "node", TenantId: ptrTrigHandlers("tenant"), ClusterId: ptrTrigHandlers("cluster"), TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{
					PlayRewrite: &ipcpb.ViewerResolveTrigger{RequestedStream: "live+stream", OutputType: conn.connector, ViewerHost: "203.0.113.1", RequestUrl: requestURL,
						Origin: tc.headers, Referer: tc.headers}}}
				response, abort, err := p.handlePlayRewrite(trigger)
				if tc.wantAllowed {
					if err != nil || abort || response != "live+stream" {
						t.Fatalf("play refused: %q abort=%t err=%v", response, abort, err)
					}
				} else if err == nil || !abort || response != "" {
					t.Fatalf("play answered %q abort=%t err=%v, want a refusal by the playback policy", response, abort, err)
				}
			})
		}
	}
}

func TestIsStreamInfoRequest(t *testing.T) {
	for _, tc := range []struct {
		connector, requestURL string
		want                  bool
	}{
		{"HTTP", "http://edge/json_live+s.js", true},
		{"http", "http://edge/info_live+s.js?x=1", true},
		{"HTTP", "ws://edge/view/json_live+s.js?rate=1#f", true},
		{"HTTP", "/JSON_live+s.js", true},
		{"HTTP", "http://edge/embed_live+s.js", false},
		{"HTTP", "http://edge/player.js?src=json_x.js", false},
		{"HTTP", "http://edge/live+s.html", false},
		{"HTTP", "http://edge/live+s.smil", true},
		{"HLS", "http://edge/json_live+s.js", false},
		{"Raw/WS", "http://edge/json_live+s.js", false},
	} {
		if got := isStreamInfoRequest(tc.connector, tc.requestURL); got != tc.want {
			t.Errorf("isStreamInfoRequest(%q, %q)=%t, want %t", tc.connector, tc.requestURL, got, tc.want)
		}
	}
}
