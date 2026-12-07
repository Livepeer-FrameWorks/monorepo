package middleware

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// The bootstrap set is Cloudflare's published list. A successful refresh replaces
// both families together; failed refreshes retain the last known good set.
const cloudflareBootstrap = "173.245.48.0/20,103.21.244.0/22,103.22.200.0/22,103.31.4.0/22,141.101.64.0/18,108.162.192.0/18,190.93.240.0/20,188.114.96.0/20,197.234.240.0/22,198.41.128.0/17,162.158.0.0/15,104.16.0.0/13,104.24.0.0/14,172.64.0.0/13,131.0.72.0/22,2400:cb00::/32,2606:4700::/32,2803:f800::/32,2405:b500::/32,2405:8100::/32,2a06:98c0::/29,2c0f:f248::/32"

var cloudflareTrust = newCloudflareTrust()

type cloudflareRanges struct {
	mu       sync.RWMutex
	cidrs    []*net.IPNet
	next     time.Time
	fetching bool
	url      string
	client   *http.Client
	// A test binary keeps the embedded ranges and never fetches, so unit tests
	// in every package that send CF-Connecting-IP stay off api.cloudflare.com.
	// Tests of the refresh itself set fetchInTests on their own instance.
	fetchInTests bool
}

func newCloudflareTrust() *cloudflareRanges {
	parsed, _ := ParseTrustedProxies(cloudflareBootstrap)
	// The list is fetched at most once a day, so the connection is closed after
	// each fetch instead of idling in the pool with its read loop running.
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 5 * time.Second,
		DisableKeepAlives:   true,
	}
	return &cloudflareRanges{
		cidrs:  parsed.cidrs,
		url:    "https://api.cloudflare.com/client/v4/ips",
		client: &http.Client{Timeout: 5 * time.Second, Transport: transport},
	}
}

func (c *cloudflareRanges) contains(ip string) bool {
	c.maybeRefresh()
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, prefix := range c.cidrs {
		if prefix.Contains(parsed) {
			return true
		}
	}
	return false
}

func (c *cloudflareRanges) maybeRefresh() {
	if testing.Testing() && !c.fetchInTests {
		return
	}
	c.mu.Lock()
	if c.fetching || time.Now().Before(c.next) {
		c.mu.Unlock()
		return
	}
	c.fetching = true
	c.next = time.Now().Add(time.Hour)
	c.mu.Unlock()
	go c.refresh()
}

func (c *cloudflareRanges) refresh() {
	defer func() { c.mu.Lock(); c.fetching = false; c.mu.Unlock() }()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, c.url, nil)
	if err != nil {
		return
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	var payload struct {
		Success bool `json:"success"`
		Result  struct {
			V4 []string `json:"ipv4_cidrs"`
			V6 []string `json:"ipv6_cidrs"`
		} `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&payload); err != nil || !payload.Success || len(payload.Result.V4) == 0 || len(payload.Result.V6) == 0 {
		return
	}
	values := append(payload.Result.V4, payload.Result.V6...)
	parsed, invalid := ParseTrustedProxies(strings.Join(values, ","))
	if parsed == nil || len(invalid) != 0 || len(parsed.cidrs) != len(values) {
		return
	}
	c.mu.Lock()
	c.cidrs = parsed.cidrs
	c.next = time.Now().Add(24 * time.Hour)
	c.mu.Unlock()
}
