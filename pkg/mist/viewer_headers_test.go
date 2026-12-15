package mist

import (
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func TestViewerReferrerKeepsHostAndPathOnly(t *testing.T) {
	cases := []struct{ origin, referer, want string }{
		{"", "https://user:pw@Pirate.Example:8443/watch/live?token=abc&sid=1#frag", "pirate.example:8443/watch/live"},
		{"https://app.example", "", "app.example"},
		{"https://app.example", "https://embed.example/player", "embed.example/player"},
		{"null", "", ""},
		{"", "not a url", ""},
		{"", "android-app://com.iptv.player/", "com.iptv.player/"},
	}
	for _, tc := range cases {
		if got := ViewerReferrer(tc.origin, tc.referer); got != tc.want {
			t.Errorf("ViewerReferrer(%q, %q) = %q, want %q", tc.origin, tc.referer, got, tc.want)
		}
	}
	if got := SanitizedViewerURL("HTTPS://user:pw@Pirate.Example/watch?token=abc#x"); got != "https://pirate.example/watch" {
		t.Fatalf("sanitized URL = %q", got)
	}
	if got := ViewerReferrer("", SanitizedViewerURL("https://pirate.example/watch?token=abc")); got != "pirate.example/watch" {
		t.Fatalf("referrer of a sanitized URL = %q", got)
	}
	long := "https://a.example/" + strings.Repeat("p", 1000)
	if got := ViewerReferrer("", long); len(got) != maxViewerHeaderBytes {
		t.Fatalf("long referrer length = %d", len(got))
	}
}

func TestViewerUserAgentAsGiven(t *testing.T) {
	if got := ViewerUserAgent(" IPTVSmartersPlayer\x00/1.0 "); got != "IPTVSmartersPlayer/1.0" {
		t.Fatalf("user agent = %q", got)
	}
	if got := ViewerUserAgent(strings.Repeat("é", 400)); len(got) > maxViewerHeaderBytes {
		t.Fatalf("user agent length = %d", len(got))
	}
}

// A build that reports the User-Agent on USER_NEW line 10 yields it; a
// nine-line payload yields none, not an empty observed value.
func TestUserNewUserAgentLine(t *testing.T) {
	logger := logging.NewLogger()
	nineLines := "live+s\n203.0.113.9\n\nHLS\n/hls/s/index.m3u8\nsess\nfalse\nhttps://o.example\nhttps://o.example/p\n"
	trigger, err := ParseTriggerToProtobuf(TriggerUserNew, []byte(nineLines), "node", logger)
	if err != nil {
		t.Fatal(err)
	}
	if ua := trigger.GetViewerConnect().UserAgent; ua != nil {
		t.Fatalf("nine-line payload user agent = %q, want absent", *ua)
	}
	tenLines := strings.TrimSuffix(nineLines, "\n") + "\nVLC/3.0.20 LibVLC/3.0.20\n"
	trigger, err = ParseTriggerToProtobuf(TriggerUserNew, []byte(tenLines), "node", logger)
	if err != nil {
		t.Fatal(err)
	}
	if ua := trigger.GetViewerConnect().UserAgent; ua == nil || *ua != "VLC/3.0.20 LibVLC/3.0.20" {
		t.Fatalf("ten-line payload user agent = %v", ua)
	}
}

// These payloads are byte for byte what MistServer's Comms::userNewPayload
// writes, as asserted in mistserver test/user_new_origin_unit.cpp, and what
// builds before the User-Agent line wrote for the same request.
func TestUserNewPayloadsOfMistBuilds(t *testing.T) {
	logger := logging.NewLogger()
	cases := []struct {
		name, payload          string
		origin, referer, agent *string
	}{
		{
			name:    "with user agent",
			payload: "live+s\n203.0.113.9\ntok\nHLS\nhttp://edge/x\nsess\nfalse\nhttps://embed.example\nhttps://embed.example/watch\nMozilla/5.0 (X11; Linux x86_64) Firefox/133.0\n",
			origin:  ptr("https://embed.example"), referer: ptr("https://embed.example/watch"),
			agent: ptr("Mozilla/5.0 (X11; Linux x86_64) Firefox/133.0"),
		},
		{
			name:    "request without headers",
			payload: "live+s\nh\n\nRTMP\nu\nsess\ntrue\n\n\n\n",
			origin:  ptr(""), referer: ptr(""), agent: ptr(""),
		},
		{
			name:    "line breaks dropped from the user agent",
			payload: "live+s\nh\n\nHLS\nu\nsess\nfalse\n\n\nagentX-Injected: 1\n",
			origin:  ptr(""), referer: ptr(""), agent: ptr("agentX-Injected: 1"),
		},
		{
			name:    "build before the user agent line",
			payload: "live+s\n203.0.113.9\ntok\nHLS\nhttp://edge/x\nsess\nfalse\nhttps://embed.example\nhttps://embed.example/watch\n",
			origin:  ptr("https://embed.example"), referer: ptr("https://embed.example/watch"),
		},
	}
	for _, tc := range cases {
		trigger, err := ParseTriggerToProtobuf(TriggerUserNew, []byte(tc.payload), "node", logger)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		v := trigger.GetViewerConnect()
		if v.GetStreamName() != "live+s" || v.GetSessionId() != "sess" {
			t.Fatalf("%s: fields shifted: %+v", tc.name, v)
		}
		for _, field := range []struct {
			what      string
			got, want *string
		}{{"origin", v.Origin, tc.origin}, {"referer", v.Referer, tc.referer}, {"user agent", v.UserAgent, tc.agent}} {
			if (field.got == nil) != (field.want == nil) || (field.got != nil && *field.got != *field.want) {
				t.Fatalf("%s: %s = %v, want %v", tc.name, field.what, deref(field.got), deref(field.want))
			}
		}
	}
}

func ptr(s string) *string { return &s }

func deref(s *string) string {
	if s == nil {
		return "<absent>"
	}
	return *s
}

// These payloads are byte for byte what MistServer's Comms::playRewritePayload
// writes, as asserted in mistserver test/play_rewrite_payload_unit.cpp, and
// what builds before the User-Agent line wrote for the same request.
func TestPlayRewritePayloadsOfMistBuilds(t *testing.T) {
	logger := logging.NewLogger()
	cases := []struct {
		name, payload                 string
		origin, referer, token, agent string
		reported, agentReported       bool
	}{
		{
			name:    "with user agent",
			payload: "pb\n203.0.113.9\nHTTP\nhttp://edge/json_pb.js?x=1\nhttps://embed.example\nhttps://embed.example/watch\ntok\nMozilla/5.0 (X11; Linux x86_64) Firefox/133.0\n",
			origin:  "https://embed.example", referer: "https://embed.example/watch", token: "tok",
			agent:    "Mozilla/5.0 (X11; Linux x86_64) Firefox/133.0",
			reported: true, agentReported: true,
		},
		{
			name:     "request without headers",
			payload:  "pb\nh\nRTMP\nu\n\n\n\n\n",
			reported: true, agentReported: true,
		},
		{
			name:    "line breaks dropped from values",
			payload: "pb\nh\nHTTP\nu\no\nr\nabc\nagentX-Injected: 1\n",
			origin:  "o", referer: "r", token: "abc", agent: "agentX-Injected: 1",
			reported: true, agentReported: true,
		},
		{
			name:    "build before the user agent line",
			payload: "pb\n203.0.113.9\nHTTP\nhttp://edge/json_pb.js?x=1\nhttps://embed.example\nhttps://embed.example/watch\ntok\n",
			origin:  "https://embed.example", referer: "https://embed.example/watch", token: "tok",
			reported: true,
		},
		{
			name:    "build before the request header lines",
			payload: "pb\n203.0.113.9\nHTTP\nhttp://edge/json_pb.js?x=1",
		},
		{
			name:     "oversized user agent is bounded",
			payload:  "pb\nh\nHTTP\nu\n\n\n\n " + strings.Repeat("a", 600) + "\x00 \n",
			agent:    strings.Repeat("a", maxViewerHeaderBytes),
			reported: true, agentReported: true,
		},
	}
	for _, tc := range cases {
		trigger, err := ParseTriggerToProtobuf(TriggerPlayRewrite, []byte(tc.payload), "node", logger)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		v := trigger.GetPlayRewrite()
		if v.GetRequestedStream() != "pb" {
			t.Fatalf("%s: fields shifted: %+v", tc.name, v)
		}
		if (v.Origin != nil) != tc.reported || (v.Referer != nil) != tc.reported ||
			v.GetOrigin() != tc.origin || v.GetReferer() != tc.referer || v.GetViewerToken() != tc.token {
			t.Fatalf("%s: origin %s, referer %s, token %q", tc.name, deref(v.Origin), deref(v.Referer), v.GetViewerToken())
		}
		if (v.UserAgent != nil) != tc.agentReported || v.GetUserAgent() != tc.agent {
			t.Fatalf("%s: user agent = %s, want reported=%v %q", tc.name, deref(v.UserAgent), tc.agentReported, tc.agent)
		}
	}
}
