package triggers

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
)

// The access tester returns the decision's detail to the tenant, so a failed
// call says what kind of failure it was, never which address was dialed.
func TestPlaybackWebhookFailureDetailNamesNoAddress(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, closedPort, _ := net.SplitHostPort(listener.Addr().String())
	_ = listener.Close()
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer plain.Close()
	_, plainPort, _ := net.SplitHostPort(plain.Listener.Addr().String())

	_, loopback4, _ := net.ParseCIDR("127.0.0.0/8")
	_, loopback6, _ := net.ParseCIDR("::1/128")
	local := restream.DestinationPolicy{AllowedCIDRs: []*net.IPNet{loopback4, loopback6}}
	for _, tc := range []struct {
		name, url, reason, detail string
		policy                    restream.DestinationPolicy
	}{
		{"refused destination", "https://localhost:" + closedPort + "/", "webhook-blocked-ssrf", "refused by the destination policy: private or non-public destinations require an explicit operator policy", restream.DestinationPolicy{}},
		{"closed port", "https://localhost:" + closedPort + "/", "webhook-network", "the connection failed", local},
		{"unknown host", "https://receiver.invalid/", "webhook-network", "the host name could not be resolved", local},
		{"no TLS", "https://localhost:" + plainPort + "/", "webhook-network", "the TLS handshake failed", local},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newWebhookUserAgentReceiver(t, http.StatusNoContent)
			r.p.playbackWebhookDestinations = &tc.policy
			r.policy.Url = tc.url
			d := r.p.enforceWebhookPolicy(t.Context(), "stream", webhookUserAgentViewer(nil), r.policy)
			if d.Allowed || d.Reason != tc.reason || d.Detail != tc.detail {
				t.Fatalf("decision = %+v, want reason %q and detail %q", d, tc.reason, tc.detail)
			}
			if strings.ContainsAny(d.Detail, "0123456789") {
				t.Fatalf("detail %q names an address", d.Detail)
			}
		})
	}
}
