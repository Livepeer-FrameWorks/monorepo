package knowledge

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/launcher/flags"
)

// The headless browser dials through the render proxy, which refuses
// non-public addresses whatever kind of request asks for them and still
// serves a host the operator allowed.
func TestRenderProxyAppliesDestinationPolicy(t *testing.T) {
	restoreSSRFAllowlist(t)
	SetSSRFAllowedHosts(nil)
	var hits atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "page")
	})
	plain, secure := httptest.NewServer(handler), httptest.NewTLSServer(handler)
	defer plain.Close()
	defer secure.Close()
	proxy, err := startRenderProxy()
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.close()
	transport, ok := secure.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatal("unexpected transport")
	}
	transport.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: proxy.addr})
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	get := func(target string) (int, string, error) {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		resp, doErr := client.Do(req)
		if doErr != nil {
			return 0, "", doErr
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), nil
	}
	if status, _, err := get(plain.URL); err != nil || status != http.StatusBadGateway {
		t.Errorf("http to loopback = %d, %v; want 502", status, err)
	}
	if _, _, err := get(secure.URL); err == nil {
		t.Error("a tunnel to loopback was opened")
	}
	if hits.Load() != 0 {
		t.Fatalf("a loopback server got %d requests", hits.Load())
	}
	SetSSRFAllowedHosts([]string{"127.0.0.1"})
	for _, target := range []string{plain.URL, secure.URL} {
		if status, body, err := get(target); err != nil || status != http.StatusOK || body != "page" {
			t.Errorf("allowed host %s = %d %q, %v; want its page", target, status, body, err)
		}
	}
}

// Without the loopback entry Chromium connects to loopback names directly,
// and WebRTC sends UDP around an HTTP proxy.
func TestRenderBrowserUsesOnlyTheProxy(t *testing.T) {
	l := newRenderLauncher("127.0.0.1:3128")
	for flag, want := range map[string]string{
		"proxy-server":                    "127.0.0.1:3128",
		"proxy-bypass-list":               "<-loopback>",
		"force-webrtc-ip-handling-policy": "disable_non_proxied_udp",
		"webrtc-ip-handling-policy":       "disable_non_proxied_udp",
	} {
		if got := l.Get(flags.Flag(flag)); got != want {
			t.Errorf("--%s = %q, want %q", flag, got, want)
		}
	}
	if !l.Has("disable-quic") {
		t.Errorf("QUIC is not disabled: %s", strings.Join(slices.Sorted(slices.Values(l.FormatArgs())), " "))
	}
}

// A page whose source dies halfway must not reach the browser as a complete one.
func TestRenderProxyDoesNotCompleteTruncatedBody(t *testing.T) {
	restoreSSRFAllowlist(t)
	SetSSRFAllowedHosts([]string{"127.0.0.1"})
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "half")
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer source.Close()
	proxy, err := startRenderProxy()
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.close()
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: proxy.addr}), DisableKeepAlives: true},
		Timeout:   5 * time.Second,
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, source.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if body, readErr := io.ReadAll(resp.Body); readErr == nil {
		t.Errorf("truncated page read as complete: %q", body)
	}
}
