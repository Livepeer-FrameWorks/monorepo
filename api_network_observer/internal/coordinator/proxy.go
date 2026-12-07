package coordinator

import (
	"net"
	"net/http"
	"net/netip"
	"strings"

	sharedmw "github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
)

func (a *API) proberIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return ""
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return ""
	}
	prefixes := make([]string, 0, len(a.TrustedProxies))
	for _, prefix := range a.TrustedProxies {
		prefixes = append(prefixes, prefix.String())
	}
	trusted, _ := sharedmw.ParseTrustedProxies(strings.Join(prefixes, ","))
	if trusted == nil || !trusted.IsTrusted(peer.String()) {
		trusted = nil
	}
	forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-For"))
	hops := []string{}
	if forwarded != "" {
		hops = strings.Split(forwarded, ",")
	}
	if len(hops) > 32 {
		return peer.String()
	}
	for _, raw := range hops {
		if _, err := netip.ParseAddr(strings.TrimSpace(raw)); err != nil {
			return peer.String()
		}
	}
	return sharedmw.ClientIPFromRequestWithTrust(r, trusted)
}
