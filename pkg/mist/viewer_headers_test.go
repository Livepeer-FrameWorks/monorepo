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

// A build that reports the User-Agent on USER_NEW line 10 yields it; the
// current nine-line payload yields none, not an empty observed value.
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
