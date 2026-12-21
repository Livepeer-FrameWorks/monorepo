package knowledge

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
)

// crawlDestinations is the policy for every host outside ssrfAllowedHosts.
// Platform addresses are not refused separately: the platform's own public
// documentation is crawled and can be served from the crawling host.
var crawlDestinations = restream.PublicDestinationPolicy()

// ssrfAllowedHosts holds hostnames that bypass the private-IP SSRF check.
// Set once at startup via SetSSRFAllowedHosts; read concurrently.
var ssrfAllowedHosts atomic.Value

// SetSSRFAllowedHosts registers hostnames that are allowed to resolve to
// private/reserved addresses (e.g. Docker-internal services in dev).
func SetSSRFAllowedHosts(hosts []string) {
	m := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		if h = strings.TrimSpace(h); h != "" {
			m[strings.ToLower(h)] = true
		}
	}
	ssrfAllowedHosts.Store(m)
}

func isSSRFAllowedHost(host string) bool {
	hosts, ok := ssrfAllowedHosts.Load().(map[string]bool)
	return ok && hosts[strings.ToLower(host)]
}

const dnsLookupTimeout = 5 * time.Second

// validateCrawlURLWithContext performs the same SSRF guard with a bounded DNS lookup.
func validateCrawlURLWithContext(ctx context.Context, rawURL string) (*url.URL, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
	default:
		return nil, fmt.Errorf("unsupported scheme %q (only http/https allowed)", parsed.Scheme)
	}

	host := parsed.Hostname()
	if host == "" {
		return nil, fmt.Errorf("missing hostname in url")
	}

	if ctx == nil {
		ctx = context.Background()
	}
	lookupCtx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	defer cancel()
	ips, err := net.DefaultResolver.LookupHost(lookupCtx, host)
	if err != nil {
		return nil, fmt.Errorf("dns lookup failed for %s: %w", host, err)
	}
	if !isSSRFAllowedHost(host) {
		for _, ipStr := range ips {
			ip := net.ParseIP(ipStr)
			if ip == nil {
				continue
			}
			if isPrivateIP(ip) {
				return nil, fmt.Errorf("url resolves to private/reserved address %s", ipStr)
			}
		}
	}

	return parsed, nil
}

func isPrivateIP(ip net.IP) bool {
	return crawlDestinations.ValidateIP(ip) != nil
}

// dialCrawlAddress connects to addr for the crawler. The destination policy is
// applied to the address being connected after DNS resolution, so a name that
// resolves differently than when it was validated is refused.
func dialCrawlAddress(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("ssrf dialer: invalid address %q: %w", addr, err)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if !isSSRFAllowedHost(host) {
		dialer.Control = crawlDestinations.DialControl()
	}
	conn, err := dialer.DialContext(ctx, network, addr)
	if errors.Is(err, restream.ErrDialBlocked) {
		return nil, fmt.Errorf("ssrf dialer: %s resolves to a private address: %w", host, err)
	}
	return conn, err
}

// NewSSRFSafeTransport returns an http.Transport that connects through
// dialCrawlAddress and uses no proxy.
func NewSSRFSafeTransport() *http.Transport {
	return &http.Transport{
		DialContext:            dialCrawlAddress,
		MaxIdleConns:           100,
		IdleConnTimeout:        90 * time.Second,
		TLSHandshakeTimeout:    10 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
	}
}
