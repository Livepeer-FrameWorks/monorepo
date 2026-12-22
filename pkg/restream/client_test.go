package restream

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func loopbackClientPolicy() DestinationPolicy {
	return DestinationPolicy{AllowedCIDRs: []*net.IPNet{{IP: net.ParseIP("127.0.0.1").To4(), Mask: net.CIDRMask(32, 32)}}}
}

func clientGet(t *testing.T, client *http.Client, url string, header http.Header) (int, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range header {
		req.Header[name] = values
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	return resp.StatusCode, resp.Body.Close()
}

// A proxy in the environment would dial in the policy's place.
func TestHTTPClientIgnoresProxyEnvironment(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxied.Add(1) }))
	defer proxy.Close()
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		t.Setenv(name, proxy.URL)
	}
	client := DestinationPolicy{}.HTTPClient(ClientOptions{Timeout: time.Second})
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.Proxy != nil {
		t.Fatal("the client uses a proxy")
	}
	if _, err := clientGet(t, client, "http://10.255.255.1/x", nil); !errors.Is(err, ErrDialBlocked) || proxied.Load() != 0 {
		t.Fatalf("err = %v, proxy requests = %d; want ErrDialBlocked and none", err, proxied.Load())
	}
}

// Every redirect hop is judged: a public-looking first hop cannot lead to a
// refused address, a metadata name or another scheme.
func TestHTTPClientChecksEveryRedirect(t *testing.T) {
	var target atomic.Value
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		location, _ := target.Load().(string)
		http.Redirect(w, r, location, http.StatusFound)
	}))
	defer srv.Close()
	following := loopbackClientPolicy().HTTPClient(ClientOptions{Timeout: 5 * time.Second, MaxRedirects: 3})
	for _, location := range []string{
		"http://169.254.169.254/latest/meta-data", "http://[::ffff:10.0.0.1]/", "http://[64:ff9b::a00:1]/",
		"http://127.0.0.2:1/", "http://metadata.google.internal/", "http://2130706433/",
	} {
		target.Store(location)
		if _, err := clientGet(t, following, srv.URL, nil); !errors.Is(err, ErrDialBlocked) {
			t.Errorf("redirect to %s = %v, want ErrDialBlocked", location, err)
		}
	}
	target.Store("gopher://example.com/")
	if _, err := clientGet(t, following, srv.URL, nil); err == nil || !strings.Contains(err.Error(), "scheme refused") {
		t.Errorf("redirect to gopher = %v, want a scheme refusal", err)
	}
	target.Store("/again")
	hits.Store(0)
	if _, err := clientGet(t, following, srv.URL, nil); err == nil || hits.Load() != 4 {
		t.Errorf("redirect loop: err = %v after %d requests, want an error after 4", err, hits.Load())
	}
	hits.Store(0)
	status, err := clientGet(t, loopbackClientPolicy().HTTPClient(ClientOptions{Timeout: 5 * time.Second}), srv.URL, nil)
	if err != nil || status != http.StatusFound || hits.Load() != 1 {
		t.Errorf("without MaxRedirects: %d, %v, %d requests; want the 302 itself", status, err, hits.Load())
	}
}

// Credentials meant for one host, and the previous URL with its query, do not
// reach the host it redirects to; the request's own shape does.
func TestHTTPClientDropsHeadersAcrossHosts(t *testing.T) {
	var got http.Header
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer other.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusFound)
	}))
	defer first.Close()
	client := loopbackClientPolicy().HTTPClient(ClientOptions{Timeout: 5 * time.Second, MaxRedirects: 1})
	_, err := clientGet(t, client, first.URL+"/v.mp4?signature=secret", http.Header{
		"Authorization": {"Bearer x"}, "Cookie": {"a=b"}, "X-Api-Key": {"k"}, "Range": {"bytes=0-1"}, "User-Agent": {"ua"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Authorization", "Cookie", "X-Api-Key", "Referer"} {
		if got.Get(name) != "" {
			t.Errorf("%s = %q reached the other host", name, got.Get(name))
		}
	}
	if got.Get("Range") != "bytes=0-1" || got.Get("User-Agent") != "ua" {
		t.Errorf("request headers were lost: %v", got)
	}
}

func TestHTTPClientBoundsResponseHeaders(t *testing.T) {
	size := 1 << 10
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Fill", strings.Repeat("a", size))
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()
	client := loopbackClientPolicy().HTTPClient(ClientOptions{Timeout: 5 * time.Second})
	if status, err := clientGet(t, client, srv.URL, nil); err != nil || status != http.StatusOK {
		t.Fatalf("an ordinary response failed: %d, %v", status, err)
	}
	size = 256 << 10
	if _, err := clientGet(t, client, srv.URL, nil); err == nil {
		t.Fatal("256 KiB of response headers were accepted")
	}
}

func TestRequestErrorClass(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer secure.Close()
	hold := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hold }))
	defer slow.Close()
	defer close(hold)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	_ = listener.Close()

	client := loopbackClientPolicy().HTTPClient(ClientOptions{Timeout: 300 * time.Millisecond})
	for url, want := range map[string]string{
		"http://127.0.0.2/": RequestErrorBlocked,
		secure.URL:          RequestErrorTLS,
		strings.Replace(plain.URL, "http://", "https://", 1): RequestErrorTLS,
		slow.URL:           RequestErrorTimeout,
		"http://" + closed: RequestErrorConnection,
	} {
		if _, err := clientGet(t, client, url, nil); err == nil || RequestErrorClass(err) != want {
			t.Errorf("%s: class of %v, want %s", url, err, want)
		}
	}
	if got := RequestErrorClass(&net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "x.example", Server: "10.0.0.2:53", IsNotFound: true}}); got != RequestErrorDNS {
		t.Errorf("DNS error class = %s", got)
	}
}

// A blocked host is refused at save time and on every connection, by its name
// and by the address it resolves to, on redirect hops too.
func TestBlockedHostIsRefusedEverywhere(t *testing.T) {
	var location atomic.Value
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if to, _ := location.Load().(string); to != "" {
			http.Redirect(w, r, to, http.StatusTemporaryRedirect)
		}
	}))
	defer srv.Close()
	policy := loopbackClientPolicy()
	policy.LookupIP = webhookResolverPolicy("93.184.216.34").LookupIP
	blocked := ""
	policy.BlockedHost = func(host string) bool { return host == blocked }
	client := policy.HTTPClient(ClientOptions{Timeout: 5 * time.Second, MaxRedirects: 2})

	if status, err := clientGet(t, client, srv.URL, nil); err != nil || status != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("allowed host: %d, %v", status, err)
	}
	blocked = "127.0.0.1"
	_, err := clientGet(t, client, strings.Replace(srv.URL, "127.0.0.1", "localhost", 1), nil)
	if !errors.Is(err, ErrDialBlocked) || hits.Load() != 1 {
		t.Errorf("a name that resolves to a blocked address = %v after %d requests, want ErrDialBlocked", err, hits.Load())
	}
	blocked = "blocked.invalid"
	if _, err = clientGet(t, client, "http://blocked.invalid/", nil); !errors.Is(err, ErrDialBlocked) ||
		RequestErrorText(err) != "refused by the destination policy: destination host is not allowed on this platform" {
		t.Errorf("a blocked name = %v, want it refused before it is resolved", err)
	}
	location.Store("http://blocked.invalid/next")
	if _, err = clientGet(t, client, srv.URL, nil); !errors.Is(err, ErrDialBlocked) {
		t.Errorf("a redirect to a blocked name = %v, want ErrDialBlocked", err)
	}
	if _, err = ValidateWebhookURL(t.Context(), policy, "https://blocked.invalid/hook"); !errors.Is(err, ErrInvalidWebhookURL) {
		t.Errorf("saving a blocked name = %v, want ErrInvalidWebhookURL", err)
	}
	blocked = "93.184.216.34"
	if _, err = ValidateWebhookURL(t.Context(), policy, "https://hooks.example.com/hook"); !errors.Is(err, ErrInvalidWebhookURL) {
		t.Errorf("saving a name on a blocked address = %v, want ErrInvalidWebhookURL", err)
	}
}
