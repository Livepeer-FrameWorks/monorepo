package relay

import (
	"net"
	"net/http"
	"strings"
	"sync"
)

// maxCallerAuthorizations bounds the grant questions one caller may have open.
// A peer asks once per grant and path and then uses the cached answer, so only
// a caller that sends many unknown grants at once reaches it.
const maxCallerAuthorizations = 32

// callerSlots counts the open grant questions per caller address.
type callerSlots struct {
	mu   sync.Mutex
	open map[string]int
}

func (s *callerSlots) acquire(caller string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open[caller] >= maxCallerAuthorizations {
		return false
	}
	if s.open == nil {
		s.open = make(map[string]int)
	}
	s.open[caller]++
	return true
}

func (s *callerSlots) release(caller string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open[caller]--; s.open[caller] <= 0 {
		delete(s.open, caller)
	}
}

// CallerAddress returns the address a request came from. Behind the local proxy
// that is the last X-Forwarded-For entry, the one the proxy wrote; the entries
// before it are the caller's own claim.
func CallerAddress(r *http.Request) string {
	return callerAddress(r, isLoopbackRemoteAddr(r.RemoteAddr))
}

func callerAddress(r *http.Request, proxied bool) string {
	if proxied {
		if hops := r.Header.Values("X-Forwarded-For"); len(hops) > 0 {
			last := hops[len(hops)-1]
			return strings.TrimSpace(last[strings.LastIndex(last, ",")+1:])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// relayCaller returns the caller that a peer request is counted against. An
// IPv6 caller counts as its /64, the smallest network one host is given.
func (s *Server) relayCaller(r *http.Request) string {
	host := callerAddress(r, isLoopbackRemoteAddr(r.RemoteAddr) || s.inTrustedCIDR(r.RemoteAddr))
	ip := net.ParseIP(host)
	if ip == nil {
		return host
	}
	if ip.To4() == nil {
		return ip.Mask(net.CIDRMask(64, 128)).String()
	}
	return ip.String()
}
