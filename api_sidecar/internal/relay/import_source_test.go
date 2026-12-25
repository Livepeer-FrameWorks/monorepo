package relay

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/admission"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
)

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("platform client must not fetch a tenant source")
}

func loopbackPolicy() restream.DestinationPolicy {
	return restream.DestinationPolicy{
		AllowedCIDRs: []*net.IPNet{{IP: net.ParseIP("127.0.0.1").To4(), Mask: net.CIDRMask(32, 32)}},
	}
}

func admitAllRedirects(context.Context, string) error { return nil }

// A VOD import's source is served to Mist through the upload route, fetched
// with the tenant-source client and never the platform client.
func TestImportSourceServedThroughTenantClient(t *testing.T) {
	body := bytes.Repeat([]byte("imported-video-bytes"), 64)
	up := upstreamServer(t, body)
	defer up.Close()

	const hash = "importhash01"
	resolver := &fakeResolver{out: map[string]*ResolveResult{"upload/" + hash: {
		State:           ipcpb.AssetState_ASSET_STATE_PLAYABLE,
		TenantSourceURL: up.URL + "/talk.mp4",
	}}}
	s := New(Options{
		BasePath:               t.TempDir(),
		Admitter:               &fakeAdmitter{decision: admission.CacheToDisk},
		Resolver:               resolver,
		HTTPClient:             &http.Client{Transport: failingTransport{}},
		TenantSourceHTTPClient: newTenantSourceClient(loopbackPolicy(), admitAllRedirects),
	})
	ts := mount(t, s)
	defer ts.Close()

	resp, err := doMistGet(t, ts.URL+"/internal/artifact/upload/"+hash+".mp4")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !bytes.Equal(got, body) {
		t.Fatalf("status=%d, %d bytes; want 200 and the %d-byte source", resp.StatusCode, len(got), len(body))
	}
}

// The default tenant-source client dials only public addresses: an import
// whose source is on loopback is refused before any request reaches it.
func TestImportSourceDefaultClientRefusesPrivateAddresses(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	const hash = "importhash02"
	resolver := &fakeResolver{out: map[string]*ResolveResult{"upload/" + hash: {
		State:           ipcpb.AssetState_ASSET_STATE_PLAYABLE,
		TenantSourceURL: up.URL + "/talk.mp4",
	}}}
	s := newTestServer(t, t.TempDir(), admission.CacheToDisk, resolver, nil)
	ts := mount(t, s)
	defer ts.Close()

	resp, err := doMistGet(t, ts.URL+"/internal/artifact/upload/"+hash+".mp4")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK || hits.Load() != 0 {
		t.Fatalf("status=%d, source hits=%d; a loopback import source must be refused unfetched", resp.StatusCode, hits.Load())
	}
}

// Each kind of upstream URL has its own client, also when a resolution holds
// several. Without Foghorn's decision a peer only gets public addresses.
func TestUpstreamClientSelection(t *testing.T) {
	platform, tenant, public, private := &http.Client{}, &http.Client{}, &http.Client{}, &http.Client{}
	importSource := tenantSourceClient{base: tenant, assetHash: "h"}
	s := &Server{httpc: platform, tenantHTTPC: tenant, peerClient: func(privateAllowed bool) upstreamClient {
		if privateAllowed {
			return private
		}
		return public
	}}
	for _, tc := range []struct {
		name string
		res  *ResolveResult
		want upstreamClient
	}{
		{"import source", &ResolveResult{TenantSourceURL: "https://cdn.example/v.mp4", AssetHash: "h"}, importSource},
		{"s3", &ResolveResult{MediaPresignedURL: "https://s3.example/v.mp4"}, platform},
		{"peer relay", &ResolveResult{PeerRelayURL: "https://edge.example/internal/artifact/vod/h.mp4"}, public},
		{"allowed peer relay", &ResolveResult{PeerRelayURL: "https://edge.example/internal/artifact/vod/h.mp4", PeerRelayPrivateAllowed: true}, private},
		{"peer relay beside storage", &ResolveResult{PeerRelayURL: "https://edge.example/internal/artifact/vod/h.mp4", MediaPresignedURL: "https://s3.example/v.mp4"}, public},
	} {
		if got := s.upstreamClient(tc.res); got != tc.want {
			t.Errorf("%s: wrong client", tc.name)
		}
	}
	for name, tc := range map[string]struct {
		res  *ResolveResult
		want *http.Client
	}{
		"stored index beside a peer": {&ResolveResult{PeerRelayURL: "https://edge.example/v", DtshPresignedGet: "https://s3.example/v.dtsh", PeerRelayDtshURL: "https://edge.example/v.dtsh"}, platform},
		"peer index":                 {&ResolveResult{PeerRelayDtshURL: "https://edge.example/v.dtsh"}, public},
		"allowed peer index":         {&ResolveResult{PeerRelayDtshURL: "https://edge.example/v.dtsh", PeerRelayPrivateAllowed: true}, private},
	} {
		if got := s.sidecarSource(tc.res); got.client != tc.want {
			t.Errorf("%s: wrong client", name)
		}
	}
}

// slowMissingSource answers 404 after delay, like an import source host whose
// 404 takes seconds, and counts the requests that reached it.
func slowMissingSource(t *testing.T, delay time.Duration) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-time.After(delay):
			w.WriteHeader(http.StatusNotFound)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(up.Close)
	return up, &hits
}

// slowMissingImport mounts a relay whose upload hash resolves to an import
// source on up.
func slowMissingImport(t *testing.T, up *httptest.Server, hash string) *httptest.Server {
	t.Helper()
	resolver := &fakeResolver{out: map[string]*ResolveResult{"upload/" + hash: {
		State:           ipcpb.AssetState_ASSET_STATE_PLAYABLE,
		TenantSourceURL: up.URL + "/missing.mp4",
	}}}
	s := New(Options{
		BasePath:               t.TempDir(),
		Admitter:               &fakeAdmitter{decision: admission.CacheToDisk},
		Resolver:               resolver,
		HTTPClient:             &http.Client{Transport: failingTransport{}},
		TenantSourceHTTPClient: newTenantSourceClient(loopbackPolicy(), admitAllRedirects),
	})
	ts := mount(t, s)
	t.Cleanup(ts.Close)
	return ts
}

// mistRead is one Mist read of url with Mist's 5 s source read timeout. It
// returns 0 when the read timed out.
func mistRead(t *testing.T, url string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "MistServer/Unknown")
	resp, err := (&http.Client{Timeout: mistSourceReadTimeout}).Do(req)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// An import whose source answers 404 only after 12 s, read by Mist with its
// 5 s source read timeout: the size probe outlives each reader, so the 404 is
// learned once, from one upstream request, and the retry that arrives after
// it is answered 404 instead of starting another probe that Mist abandons.
func TestImportSourceSlowMissingAnswerOutlivesReaders(t *testing.T) {
	up, hits := slowMissingSource(t, 12*time.Second)
	const hash = "importslow404"
	ts := slowMissingImport(t, up, hash)

	started := time.Now()
	status := 0
	for status == 0 && time.Since(started) < 25*time.Second {
		status = mistRead(t, ts.URL+"/internal/artifact/upload/"+hash+".mp4")
	}
	elapsed := time.Since(started)
	if status != http.StatusNotFound || elapsed > 14*time.Second {
		t.Fatalf("status %d after %s; want 404 within ~12 s", status, elapsed.Round(time.Second))
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("source got %d requests; want one probe shared by every reader", n)
	}
}

// The node that processes an import fetches its source, so an address of that
// node must be refused like every other platform address: a public address
// assigned to the node reaches its own services over the local path, past any
// firewall in front of it.
func TestTenantSourcePolicyRefusesThisHostsAddresses(t *testing.T) {
	policy := tenantSourcePolicy()
	if policy.PlatformAddress == nil {
		t.Fatal("the import source policy does not refuse platform addresses")
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range addrs {
		prefix, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		if policy.ValidateIP(prefix.IP) == nil {
			t.Errorf("the import source policy admits this host's address %s", prefix.IP)
		}
	}
	if err := policy.ValidateIP(net.ParseIP("1.1.1.1")); err != nil {
		t.Errorf("the import source policy refuses a public address: %v", err)
	}
}

// A redirect may not leave http(s).
func TestTenantSourceClientRefusesNonHTTPRedirect(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
	}))
	defer up.Close()
	client := newTenantSourceClient(loopbackPolicy(), admitAllRedirects)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, up.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("a redirect to a file: URL must be refused")
	}
}

// A source that sends headers and then nothing may not hold the read, and the
// goroutine and connection behind it, for as long as it likes.
func TestTenantSourceClientEndsSilentBody(t *testing.T) {
	previous := tenantSourceReadStall
	tenantSourceReadStall = 200 * time.Millisecond
	t.Cleanup(func() { tenantSourceReadStall = previous })
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte("x"))
		_ = http.NewResponseController(w).Flush()
		<-release
	}))
	defer up.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, up.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := newTenantSourceClient(loopbackPolicy(), admitAllRedirects).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !errors.Is(readErr, errUpstreamStalled) {
		t.Fatalf("read error = %v, want errUpstreamStalled", readErr)
	}
}

// A source answers a range request only after its headers are ready; waiting
// for them is bounded by the header timeout alone and is not retried.
func TestTenantSourceClientSendsOneRangeRequest(t *testing.T) {
	previous := tenantSourceReadStall
	tenantSourceReadStall = 200 * time.Millisecond
	t.Cleanup(func() { tenantSourceReadStall = previous })
	up, hits := slowMissingSource(t, 500*time.Millisecond)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, up.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-9")
	resp, err := newTenantSourceClient(loopbackPolicy(), admitAllRedirects).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || hits.Load() != 1 {
		t.Fatalf("status %d after %d requests, want 404 after 1", resp.StatusCode, hits.Load())
	}
}

// The import URL can be a presigned link; the host it redirects to does not
// get to see it.
func TestTenantSourceRedirectHidesSourceURL(t *testing.T) {
	var referer atomic.Value
	target := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { referer.Store(r.Referer()) }))
	defer target.Close()
	up := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusFound))
	defer up.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, up.URL+"/v.mp4?signature=secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := newTenantSourceClient(loopbackPolicy(), admitAllRedirects).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := referer.Load(); got != "" {
		t.Fatalf("the redirect target received Referer %q", got)
	}
}
