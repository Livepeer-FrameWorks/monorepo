package resolvers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/clients/clientstest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

func TestViewerProtocolForwarding(t *testing.T) {
	for input, canonical := range map[string]string{
		"WEBVTT": "webvtt", "WEBRTC": "webrtc", "WHEP": "whep", "HLS": "hls", "DASH": "dash", "MEWS": "wsmp4", "RAW_WS": "raw_ws", "MIST_HTML": "mist_html", "RTMP": "rtmp",
		// Older values and their preferred names select the same format.
		"HLS_CMAF": "llhls", "LLHLS": "llhls", "SMOOTHSTREAMING": "mss", "MSS": "mss",
		// SRT is the srt:// pull; the registry's "srt" is the SubRip file.
		"SRT": "srt_pull", "SRT_SUBTITLE": "srt",
		"MKV": "mkv", "MP3": "mp3", "FLAC": "flac", "WAV": "wav", "OGG": "ogg", "FMP4": "fmp4", "THREEGP": "3gp", "JPG": "jpg", "MJPG": "mjpg", "JSON": "json",
	} {
		t.Run(input, func(t *testing.T) {
			fake := &clientstest.FakeCommodore{ResolveViewerFn: func(_ context.Context, req *sharedpb.ViewerEndpointRequest) (*sharedpb.ViewerEndpointResponse, error) {
				if req.GetContentId() != "public" || req.GetViewerIp() != "192.0.2.1" || req.GetViewerToken() != "" || req.GetProtocol() != canonical {
					t.Fatalf("viewer context or protocol changed: %+v", req)
				}
				return &sharedpb.ViewerEndpointResponse{}, nil
			}}
			r := &Resolver{Clients: clientstest.Clients(clientstest.WithCommodore(fake))}
			ip := "192.0.2.1"
			if _, err := r.DoResolveViewerEndpointForProtocol(t.Context(), "public", &ip, input); err != nil || fake.Calls != 1 {
				t.Fatalf("protocol forwarding: calls=%d err=%v", fake.Calls, err)
			}
		})
	}
}

// A browser's Origin and Referer reach Commodore for the policy's allowed
// origins; a call with no HTTP request forwards neither.
func TestViewerResolveForwardsBrowserOrigin(t *testing.T) {
	var got *sharedpb.ViewerEndpointRequest
	fake := &clientstest.FakeCommodore{ResolveViewerFn: func(_ context.Context, req *sharedpb.ViewerEndpointRequest) (*sharedpb.ViewerEndpointResponse, error) {
		got = req
		return &sharedpb.ViewerEndpointResponse{}, nil
	}}
	r := &Resolver{Clients: clientstest.Clients(clientstest.WithCommodore(fake))}

	httpReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/graphql", nil)
	httpReq.Header.Set("Origin", "https://embed.example")
	httpReq.Header.Set("Referer", "https://embed.example/watch")
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Request = httpReq
	ctx := context.WithValue(t.Context(), ctxkeys.KeyGinContext, ginCtx)
	if _, err := r.DoResolveViewerEndpoint(ctx, "public", nil); err != nil {
		t.Fatal(err)
	}
	if got.GetViewerOrigin() != "https://embed.example" || got.GetViewerReferer() != "https://embed.example/watch" {
		t.Fatalf("forwarded origin/referer = %q/%q", got.GetViewerOrigin(), got.GetViewerReferer())
	}

	if _, err := r.DoResolveViewerEndpoint(t.Context(), "public", nil); err != nil {
		t.Fatal(err)
	}
	if got.ViewerOrigin != nil || got.ViewerReferer != nil {
		t.Fatalf("a call without an HTTP request forwarded headers: %+v", got)
	}
}

// A browser's GraphQL resolve carries an Origin, and its User-Agent is the
// viewer's, so it reaches Commodore for the webhook policy. A request without
// an Origin may come from a customer's backend, whose User-Agent is not the
// viewer's, so none is forwarded and the viewer's stays unknown.
func TestViewerResolveForwardsBrowserUserAgentOnly(t *testing.T) {
	var got *sharedpb.ViewerEndpointRequest
	fake := &clientstest.FakeCommodore{ResolveViewerFn: func(_ context.Context, req *sharedpb.ViewerEndpointRequest) (*sharedpb.ViewerEndpointResponse, error) {
		got = req
		return &sharedpb.ViewerEndpointResponse{}, nil
	}}
	r := &Resolver{Clients: clientstest.Clients(clientstest.WithCommodore(fake))}
	resolve := func(origin, userAgent string) *sharedpb.ViewerEndpointRequest {
		t.Helper()
		httpReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/graphql", nil)
		if origin != "" {
			httpReq.Header.Set("Origin", origin)
		}
		httpReq.Header.Set("User-Agent", userAgent)
		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ginCtx.Request = httpReq
		got = nil
		if _, err := r.DoResolveViewerEndpoint(context.WithValue(t.Context(), ctxkeys.KeyGinContext, ginCtx), "public", nil); err != nil {
			t.Fatal(err)
		}
		return got
	}

	browser := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/131.0"
	if req := resolve("https://embed.example", browser); req.ViewerUserAgent == nil || req.GetViewerUserAgent() != browser {
		t.Fatalf("browser resolve forwarded User-Agent %v, want %q", req.ViewerUserAgent, browser)
	}
	if req := resolve("", "Go-http-client/1.1"); req.ViewerUserAgent != nil {
		t.Fatalf("resolve without an Origin forwarded its caller's User-Agent %q as the viewer's", req.GetViewerUserAgent())
	}
	if _, err := r.DoResolveViewerEndpoint(t.Context(), "public", nil); err != nil {
		t.Fatal(err)
	}
	if got.ViewerUserAgent != nil {
		t.Fatalf("a call without an HTTP request forwarded a User-Agent: %+v", got)
	}
}

// MEWS_WEBM stays in the enum for clients that send it, but no node serves
// WebM over WebSocket, so it is refused before Foghorn is asked.
func TestViewerProtocolMewsWebMIsNotAvailable(t *testing.T) {
	fake := &clientstest.FakeCommodore{}
	r := &Resolver{Clients: clientstest.Clients(clientstest.WithCommodore(fake))}
	if _, err := r.DoResolveViewerEndpointForProtocol(t.Context(), "public", nil, "MEWS_WEBM"); err == nil || err.Error() != "requested viewer protocol is not available" || fake.Calls != 0 {
		t.Fatalf("MEWS_WEBM = %v, calls=%d", err, fake.Calls)
	}
}

func TestViewerEndpointFormatsFollowRegistry(t *testing.T) {
	endpoint := &sharedpb.ViewerEndpoint{Outputs: map[string]*sharedpb.OutputEndpoint{
		"MKV":          {Protocol: "MKV", Url: "https://edge.example/view/live+x.mkv"},
		"SRT":          {Protocol: "SRT", Url: "srt://edge.example:8889?streamid=live+x"},
		"SRT_SUBTITLE": {Protocol: "SRT_SUBTITLE", Url: "https://edge.example/view/live+x.srt"},
		"HLS_CMAF":     {Protocol: "HLS_CMAF", Url: "https://edge.example/view/cmaf/live+x/index.m3u8"},
		"MIST_WEBRTC":  {Protocol: "MIST_WEBRTC", Url: "wss://edge.example/view/webrtc/live+x"},
		"PLAYER_JS":    {Protocol: "PLAYER_JS", Url: "https://edge.example/view/player.js"},
		"HLS":          {Protocol: "HLS", Url: "https://edge.example/view/hls/live+x/index.m3u8"},
		"MP3":          nil,
	}}
	got := ViewerEndpointFormats(endpoint)
	type row struct {
		key, protocol, format, mime string
		transport                   model.PlaybackFormatTransport
		kind                        model.PlaybackFormatKind
	}
	want := []row{
		{"HLS", "HLS", "hls", "application/vnd.apple.mpegurl", model.PlaybackFormatTransportHTTP, model.PlaybackFormatKindMedia},
		{"HLS_CMAF", "LLHLS", "llhls", "application/vnd.apple.mpegurl", model.PlaybackFormatTransportHTTP, model.PlaybackFormatKindMedia},
		{"MIST_WEBRTC", "WEBRTC", "webrtc", "", model.PlaybackFormatTransportWebrtc, model.PlaybackFormatKindMedia},
		{"MKV", "MKV", "mkv", "video/x-matroska", model.PlaybackFormatTransportHTTP, model.PlaybackFormatKindMedia},
		{"SRT_SUBTITLE", "SRT_SUBTITLE", "srt", "application/x-subrip", model.PlaybackFormatTransportHTTP, model.PlaybackFormatKindSubtitle},
		{"SRT", "SRT", "srt_pull", "", model.PlaybackFormatTransportDirect, model.PlaybackFormatKindMedia},
	}
	if len(got) != len(want) {
		t.Fatalf("formats = %d entries, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		mime := ""
		if g.MimeType != nil {
			mime = *g.MimeType
		}
		if g.OutputKey != w.key || string(g.Protocol) != w.protocol || g.Format != w.format || mime != w.mime || g.Transport != w.transport || g.Kind != w.kind || g.URL != endpoint.Outputs[w.key].Url {
			t.Errorf("formats[%d] = %+v (mime %q), want %+v", i, g, mime, w)
		}
	}
	if formats := ViewerEndpointFormats(nil); formats == nil || len(formats) != 0 {
		t.Fatalf("nil endpoint = %v, want an empty list", formats)
	}
}

func TestViewerProtocolValidationPrecedesAuthority(t *testing.T) {
	for _, value := range []string{"whep", " WHEP", "HTTP", "WEBRTC\n", "unknown"} {
		if _, err := (&Resolver{}).DoResolveViewerEndpointForProtocol(t.Context(), "public", nil, value); err == nil || err.Error() != "unsupported viewer protocol" {
			t.Fatalf("protocol %q = %v", value, err)
		}
	}
}

func TestViewerProtocolDemoDoesNotSubstituteFormatOrCallServices(t *testing.T) {
	ctx := context.WithValue(t.Context(), ctxkeys.KeyDemoMode, true)
	r := &Resolver{}
	for _, requested := range []string{"HLS", "WHEP"} {
		response, err := r.DoResolveViewerEndpointForProtocol(ctx, "demo_live_stream_001", nil, requested)
		if err != nil || response.GetPrimary().GetOutputs()[requested] == nil || len(response.Primary.Outputs) != 1 || response.Primary.Url != response.Primary.Outputs[requested].Url {
			t.Fatalf("demo format %s: %+v, %v", requested, response, err)
		}
	}
	if response, err := r.DoResolveViewerEndpointForProtocol(ctx, "demo_live_stream_001", nil, "WEBRTC"); err == nil || response != nil {
		t.Fatal("demo substituted WHEP for WebSocket WebRTC")
	}
}
