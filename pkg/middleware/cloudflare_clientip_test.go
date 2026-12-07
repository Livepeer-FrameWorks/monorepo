package middleware

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCloudflareClientIdentity(t *testing.T) {
	tp, _ := ParseTrustedProxies("127.0.0.1/32")
	cases := []struct{ name, peer, xff, cf, want string }{
		{"cloudflare ipv4", "127.0.0.1:5000", "198.51.100.9, 173.245.48.5", "198.51.100.9", "198.51.100.9"},
		{"cloudflare ipv6", "127.0.0.1:5000", "2001:db8::9, 2400:cb00::5", "2001:db8::9", "2001:db8::9"},
		{"cloudflare direct", "173.245.48.5:5000", "", "2001:db8::9", "2001:db8::9"},
		{"spoofed direct", "127.0.0.1:5000", "203.0.113.7", "198.51.100.9", "203.0.113.7"},
		{"spoofed cf header", "127.0.0.1:5000", "173.245.48.5, 203.0.113.7", "198.51.100.9", "203.0.113.7"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := requestFrom(t, tc.peer, tc.xff)
			req.Header.Set("CF-Connecting-IP", tc.cf)
			if got := ClientIPFromRequestWithTrust(req, tp); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// Every request asks for a client address, so consulting the Cloudflare ranges
// on requests Cloudflare did not proxy would start the background fetch for
// services that never sit behind it, unit tests included.
func TestClientIPWithoutCloudflareHeaderLeavesRangesUnfetched(t *testing.T) {
	saved := cloudflareTrust
	t.Cleanup(func() { cloudflareTrust = saved })
	fresh := newCloudflareTrust()
	fresh.fetchInTests = true
	fresh.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("fetched Cloudflare ranges for a request without CF-Connecting-IP")
		return nil, errors.New("unexpected fetch")
	})
	cloudflareTrust = fresh

	tp, _ := ParseTrustedProxies("127.0.0.1/32")
	cases := []struct{ peer, xff, want string }{
		{"173.245.48.5:5000", "198.51.100.9", "173.245.48.5"},
		{"127.0.0.1:5000", "198.51.100.9, 173.245.48.5", "173.245.48.5"},
		{"203.0.113.7:5000", "", "203.0.113.7"},
	}
	for _, tc := range cases {
		if got := ClientIPFromRequestWithTrust(requestFrom(t, tc.peer, tc.xff), tp); got != tc.want {
			t.Errorf("peer %s xff %q: got %q, want %q", tc.peer, tc.xff, got, tc.want)
		}
	}
	fresh.mu.RLock()
	scheduled := !fresh.next.IsZero() || fresh.fetching
	fresh.mu.RUnlock()
	if scheduled {
		t.Fatal("a refresh of the Cloudflare ranges was scheduled")
	}
}

// Unit tests in any package that send CF-Connecting-IP must not reach
// api.cloudflare.com: the fetch's connection goroutines outlive the test and
// trip goroutine-leak checks elsewhere in the same process.
func TestCloudflareRangesStayEmbeddedInTestBinaries(t *testing.T) {
	saved := cloudflareTrust
	t.Cleanup(func() { cloudflareTrust = saved })
	fresh := newCloudflareTrust()
	var fetches atomic.Int32
	fresh.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		fetches.Add(1)
		return nil, errors.New("unexpected fetch")
	})
	cloudflareTrust = fresh

	req := requestFrom(t, "173.245.48.5:5000", "")
	req.Header.Set("CF-Connecting-IP", "198.51.100.9")
	if got := ClientIPFromRequestWithTrust(req, nil); got != "198.51.100.9" {
		t.Fatalf("embedded ranges did not recognise the Cloudflare hop: got %q", got)
	}
	fresh.mu.RLock()
	scheduled := !fresh.next.IsZero() || fresh.fetching
	fresh.mu.RUnlock()
	if scheduled || fetches.Load() != 0 {
		t.Fatal("a test binary scheduled a fetch of the published Cloudflare ranges")
	}
}

// Outside test binaries the first Cloudflare-proxied request schedules the fetch;
// fetchInTests runs that same path here.
func TestCloudflareRequestSchedulesRefreshWhenFetchingIsEnabled(t *testing.T) {
	saved := cloudflareTrust
	t.Cleanup(func() { cloudflareTrust = saved })
	fresh := newCloudflareTrust()
	fresh.fetchInTests = true
	fetched := make(chan struct{}, 1)
	fresh.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://api.cloudflare.com/client/v4/ips" {
			t.Errorf("fetched %s", r.URL)
		}
		fetched <- struct{}{}
		return nil, errors.New("fake transport")
	})
	cloudflareTrust = fresh

	req := requestFrom(t, "173.245.48.5:5000", "")
	req.Header.Set("CF-Connecting-IP", "198.51.100.9")
	if got := ClientIPFromRequestWithTrust(req, nil); got != "198.51.100.9" {
		t.Fatalf("got %q", got)
	}
	select {
	case <-fetched:
	case <-time.After(3 * time.Second):
		t.Fatal("a Cloudflare-proxied request did not schedule the refresh")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		fresh.mu.RLock()
		done := !fresh.fetching
		fresh.mu.RUnlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("refresh did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The ranges are fetched once a day; a pooled HTTP/2 connection would keep its
// read loop and socket open for the life of the process in between.
func TestCloudflareRefreshClosesItsConnection(t *testing.T) {
	closed := make(chan struct{})
	var once sync.Once
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"result":{"ipv4_cidrs":["198.18.0.0/15"],"ipv6_cidrs":["2001:db8::/32"]}}`))
	}))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			once.Do(func() { close(closed) })
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	c := newCloudflareTrust()
	c.url = srv.URL
	transport, ok := c.client.Transport.(*http.Transport)
	serverTransport, serverOK := srv.Client().Transport.(*http.Transport)
	if !ok || !serverOK {
		t.Fatal("expected *http.Transport clients")
	}
	transport.TLSClientConfig = serverTransport.TLSClientConfig.Clone()
	c.refresh()

	if !c.contains("198.18.0.1") || c.contains("173.245.48.5") {
		t.Fatal("refresh did not replace the ranges with the fetched list")
	}
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("the fetch left its connection open")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
