package relay

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/admission"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
)

// redirectAnswers is Foghorn's answer per redirect host, with the questions it
// got.
type redirectAnswers struct {
	mu      sync.Mutex
	asked   []string
	allowed bool
	err     error
}

func (a *redirectAnswers) ask(_ context.Context, assetHash, host string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, assetHash+" "+host)
	return a.allowed, a.err
}

// redirectedImport mounts a relay whose import source redirects to store.
func redirectedImport(t *testing.T, hash string, store http.HandlerFunc, answers *redirectAnswers) *httptest.Server {
	t.Helper()
	target := httptest.NewServer(store)
	t.Cleanup(target.Close)
	source := httptest.NewServer(http.RedirectHandler(target.URL+"/v.mp4?signature=secret", http.StatusFound))
	t.Cleanup(source.Close)
	redirects := &importHosts{ask: answers.ask}
	s := New(Options{
		BasePath: t.TempDir(),
		Admitter: &fakeAdmitter{decision: admission.CacheToDisk},
		Resolver: &fakeResolver{out: map[string]*ResolveResult{"upload/" + hash: {
			State: ipcpb.AssetState_ASSET_STATE_PLAYABLE, TenantSourceURL: source.URL + "/v.mp4", AssetHash: hash,
		}}},
		HTTPClient:             &http.Client{Transport: failingTransport{}},
		TenantSourceHTTPClient: newTenantSourceClient(loopbackPolicy(), redirects.admit),
		BlockSize:              64,
	})
	ts := mount(t, s)
	t.Cleanup(ts.Close)
	return ts
}

func TestImportRedirectAsksFoghornOnce(t *testing.T) {
	body := bytes.Repeat([]byte("imported-video-bytes"), 64)
	answers := &redirectAnswers{allowed: true}
	const hash = "importredirect1"
	ts := redirectedImport(t, hash, func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "v.mp4", time.Time{}, bytes.NewReader(body))
	}, answers)
	resp, err := doMistGet(t, ts.URL+"/internal/artifact/upload/"+hash+".mp4")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("status %d, %d bytes, %v; want the redirected source", resp.StatusCode, len(got), err)
	}
	// Every block is a request through the redirect.
	if len(answers.asked) != 1 || answers.asked[0] != hash+" 127.0.0.1" {
		t.Fatalf("Foghorn was asked %q, want one question about the redirect host", answers.asked)
	}
}

// A refused redirect host gets no request and ends the import; a check that
// got no answer ends only the attempt.
func TestImportRedirectRefusal(t *testing.T) {
	for _, tc := range []struct {
		name            string
		answers         *redirectAnswers
		wantUnavailable string
		wantTransient   string
	}{
		{name: "refused", answers: &redirectAnswers{}, wantUnavailable: "the source is not allowed"},
		{name: "unanswered", answers: &redirectAnswers{err: errors.New("stream to 10.0.0.7 lost")}, wantTransient: "the source could not be checked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			hash := "importredirect-" + tc.name
			t.Cleanup(func() { TakeProcessingInputUnavailable(hash); TakeProcessingInputFailure(hash) })
			ts := redirectedImport(t, hash, func(http.ResponseWriter, *http.Request) { hits.Add(1) }, tc.answers)
			resp, err := doMistGet(t, ts.URL+"/internal/artifact/upload/"+hash+".mp4")
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if hits.Load() != 0 || resp.StatusCode != http.StatusInternalServerError {
				t.Errorf("status %d after %d requests to the redirect host, want 500 after none", resp.StatusCode, hits.Load())
			}
			unavailable, _ := TakeProcessingInputUnavailable(hash)
			transient, _ := TakeProcessingInputFailure(hash)
			if unavailable != tc.wantUnavailable || !strings.HasSuffix(transient, tc.wantTransient) || (transient == "") != (tc.wantTransient == "") {
				t.Errorf("unavailable = %q, transient = %q; want %q and %q", unavailable, transient, tc.wantUnavailable, tc.wantTransient)
			}
		})
	}
}

// An allowed host name does not lead an import to a blocked address: Foghorn is
// asked about the address the connection is made to.
func TestImportFromBlockedAddressIsRefused(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer target.Close()
	byName := strings.Replace(target.URL, "127.0.0.1", "localhost", 1) + "/v.mp4"
	const hash = "importblockedaddress1"
	t.Cleanup(func() { TakeProcessingInputUnavailable(hash) })
	var asked []string
	asker := &importHosts{ask: func(_ context.Context, assetHash, host string) (bool, error) {
		asked = append(asked, assetHash+" "+host)
		return host != "127.0.0.1", nil
	}}
	s := New(Options{
		BasePath: t.TempDir(),
		Admitter: &fakeAdmitter{decision: admission.CacheToDisk},
		Resolver: &fakeResolver{out: map[string]*ResolveResult{"upload/" + hash: {
			State: ipcpb.AssetState_ASSET_STATE_PLAYABLE, TenantSourceURL: byName, AssetHash: hash,
		}}},
		HTTPClient:             &http.Client{Transport: failingTransport{}},
		TenantSourceHTTPClient: newTenantSourceClient(loopbackPolicy(), asker.admit),
		BlockSize:              64,
	})
	ts := mount(t, s)
	defer ts.Close()
	resp, err := doMistGet(t, ts.URL+"/internal/artifact/upload/"+hash+".mp4")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	reason, _ := TakeProcessingInputUnavailable(hash)
	if hits.Load() != 0 || reason != "the source is not allowed" {
		t.Fatalf("%d requests reached the blocked address, reason %q; want none and the refusal", hits.Load(), reason)
	}
	if !slices.Contains(asked, hash+" 127.0.0.1") {
		t.Fatalf("Foghorn was asked %q, want the address", asked)
	}
}

// A source Foghorn refuses ends the import with a text that names no rule. The
// answer is one the source probe leaves to the job, so that text is the one the
// asset shows.
func TestRefusedImportSourceFailsTheImport(t *testing.T) {
	const hash = "importrefused1"
	t.Cleanup(func() { TakeProcessingInputUnavailable(hash) })
	s := New(Options{
		BasePath: t.TempDir(),
		Admitter: &fakeAdmitter{decision: admission.CacheToDisk},
		Resolver: &fakeResolver{out: map[string]*ResolveResult{"upload/" + hash: resolveResult(
			ResolveContext{AssetKind: "upload", AssetHash: hash},
			&ipcpb.RelayResolveResponse{State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING, SourceRefused: true},
		)}},
		HTTPClient: &http.Client{Transport: failingTransport{}},
		BlockSize:  64,
	})
	ts := mount(t, s)
	defer ts.Close()
	resp, err := doMistGet(t, ts.URL+"/internal/artifact/upload/"+hash+".mp4")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	reason, _ := TakeProcessingInputUnavailable(hash)
	if resp.StatusCode != http.StatusInternalServerError || reason != "the source is not allowed" {
		t.Fatalf("status %d with reason %q, want 500 with the refusal", resp.StatusCode, reason)
	}
}

// Foghorn's answer is per import, so a redirect whose import is unknown is not
// followed.
func TestImportRedirectWithoutImportIsRefused(t *testing.T) {
	answers := &redirectAnswers{allowed: true}
	if err := (&importHosts{ask: answers.ask}).admit(t.Context(), "store.example"); err == nil || len(answers.asked) != 0 {
		t.Fatalf("admit = %v after %q, want a refusal without a question", err, answers.asked)
	}
}

type brokenTransport struct{ err error }

func (t brokenTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, t.err }

type brokenBody struct{ err error }

func (b brokenBody) Read([]byte) (int, error) { return 0, b.err }
func (brokenBody) Close() error               { return nil }

type brokenBodyTransport struct{ err error }

func (t brokenBodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: brokenBody(t), Request: req}, nil
}

// The error of a source read becomes the import's error message, so it names
// neither this node, its resolver, nor the query of the source URL.
func TestTenantSourceErrorsNameNoInternals(t *testing.T) {
	const source = "https://cdn.example/v.mp4?signature=secret"
	reset := &net.OpError{Op: "read", Net: "tcp", Source: &net.TCPAddr{IP: net.ParseIP("10.0.0.9"), Port: 41000}, Addr: &net.TCPAddr{IP: net.ParseIP("93.184.216.34"), Port: 443}, Err: errors.New("connection reset by peer")}
	for name, tc := range map[string]struct {
		cause error
		want  string
	}{
		"dns":     {&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "cdn.example", Server: "10.0.0.53:53", IsNotFound: true}}, "the host name could not be resolved"},
		"reset":   {reset, "the connection failed"},
		"stalled": {errUpstreamStalled, errUpstreamStalled.Error()},
		"loop":    {restream.ErrTooManyRedirects, restream.ErrTooManyRedirects.Error()},
		"refused": {&restream.DialBlockedError{Reason: restream.ErrBlockedHost}, "the source is not allowed"},
	} {
		check := func(t *testing.T, err error) {
			t.Helper()
			if err == nil || err.Error() != "import source: "+tc.want || !errors.Is(err, tc.cause) {
				t.Errorf("err = %v, want %q that still is the cause", err, tc.want)
			}
		}
		request := func(t *testing.T, transport http.RoundTripper) (*http.Response, error) {
			t.Helper()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, source, nil)
			if err != nil {
				t.Fatal(err)
			}
			return tenantSourceClient{base: &http.Client{Transport: transport}, assetHash: "h"}.Do(req)
		}
		t.Run(name+"/request", func(t *testing.T) {
			resp, err := request(t, brokenTransport{err: tc.cause})
			if err == nil {
				_ = resp.Body.Close()
			}
			check(t, err)
		})
		t.Run(name+"/body", func(t *testing.T) {
			resp, err := request(t, brokenBodyTransport{err: tc.cause})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			_, err = io.ReadAll(resp.Body)
			check(t, err)
		})
	}
	// A reader that left is told apart by the cancellation itself.
	resp, err := tenantSourceClient{base: &http.Client{Transport: brokenTransport{err: context.Canceled}}}.Do(&http.Request{Method: http.MethodGet, URL: &url.URL{Scheme: "https", Host: "cdn.example"}})
	if err == nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancellation = %v", err)
	}
}

// Readers of one import share its size probe although each holds its own
// resolution.
func TestImportReadersShareClientKey(t *testing.T) {
	s := &Server{tenantHTTPC: &http.Client{}}
	first := s.upstreamClient(&ResolveResult{TenantSourceURL: "https://cdn.example/v.mp4", AssetHash: "a"})
	second := s.upstreamClient(&ResolveResult{TenantSourceURL: "https://cdn.example/v.mp4", AssetHash: "a"})
	other := s.upstreamClient(&ResolveResult{TenantSourceURL: "https://cdn.example/v.mp4", AssetHash: "b"})
	if clientKey(first) != clientKey(second) || clientKey(first) == clientKey(other) {
		t.Fatalf("keys = %q, %q, %q; want one per import", clientKey(first), clientKey(second), clientKey(other))
	}
}

func TestControlResolverNamesTheAsset(t *testing.T) {
	res := resolveResult(ResolveContext{AssetKind: "upload", AssetHash: "h"}, &ipcpb.RelayResolveResponse{TenantSourceUrl: "https://cdn.example/v.mp4"})
	if res.AssetHash != "h" || res.TenantSourceURL == "" {
		t.Fatalf("result = %+v, want the asset hash of the request", res)
	}
}
