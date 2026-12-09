package control

import (
	"context"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// publicURL is the base URL an edge reports under a name that resolves
// nowhere, on the port of server: a check that reaches server went to this
// box's loopback address, never to the name.
func publicURL(t *testing.T, scheme, host string, server *httptest.Server) string {
	t.Helper()
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return scheme + "://" + net.JoinHostPort(host, u.Port()) + "/view"
}

// The check sends Foghorn's probe to this box: the reported URL's path, host
// name and TLS server name, on the loopback address, and passes on the
// probe's rule only. An endpoint that answers 5xx, redirects or does not
// answer fails the check.
func TestLocalWarmupCheckRequestsTheReportedURLOnThisBox(t *testing.T) {
	var gotHost, gotPath string
	answer := http.StatusOK
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotPath = r.Host, r.URL.Path
		if answer == http.StatusFound {
			w.Header().Set("Location", "https://elsewhere.invalid/")
		}
		w.WriteHeader(answer)
	})
	plain := httptest.NewServer(handler)
	t.Cleanup(plain.Close)
	secure := httptest.NewTLSServer(handler)
	t.Cleanup(secure.Close)
	roots := x509.NewCertPool()
	roots.AddCert(secure.Certificate())
	previousRoots := localWarmupRoots
	localWarmupRoots = roots
	t.Cleanup(func() { localWarmupRoots = previousRoots })

	closed := httptest.NewServer(handler)
	closedURL := publicURL(t, "http", "edge.invalid", closed)
	closed.Close()

	for name, tc := range map[string]struct {
		baseURL    string
		answer     int
		wantReady  bool
		wantStatus int32
		wantDetail string
	}{
		"http endpoint answers":            {baseURL: publicURL(t, "http", "edge.invalid", plain), answer: http.StatusOK, wantReady: true, wantStatus: 200},
		"https endpoint answers":           {baseURL: publicURL(t, "https", "example.com", secure), answer: http.StatusOK, wantReady: true, wantStatus: 200},
		"a 404 is an answer":               {baseURL: publicURL(t, "http", "edge.invalid", plain), answer: http.StatusNotFound, wantReady: true, wantStatus: 404},
		"endpoint answers 503":             {baseURL: publicURL(t, "http", "edge.invalid", plain), answer: http.StatusServiceUnavailable, wantStatus: 503, wantDetail: "HTTP 503"},
		"endpoint answers 500":             {baseURL: publicURL(t, "https", "example.com", secure), answer: http.StatusInternalServerError, wantStatus: 500, wantDetail: "HTTP 500"},
		"endpoint redirects":               {baseURL: publicURL(t, "http", "edge.invalid", plain), answer: http.StatusFound, wantStatus: 302, wantDetail: "redirected"},
		"nothing listens":                  {baseURL: closedURL, wantDetail: "local endpoint request failed"},
		"certificate for another name":     {baseURL: publicURL(t, "https", "edge.invalid", secure), answer: http.StatusOK, wantDetail: "local endpoint request failed"},
		"reported base URL is not http(s)": {baseURL: "rtmp://edge.invalid/view", wantDetail: "not an http(s) URL"},
	} {
		t.Run(name, func(t *testing.T) {
			answer, gotHost, gotPath = tc.answer, "", ""
			check := checkLocalWarmup(context.Background(), tc.baseURL, "attempt-1", "stable:v2")
			if check.GetReady() != tc.wantReady || check.GetStatusCode() != tc.wantStatus || !strings.Contains(check.GetDetail(), tc.wantDetail) {
				t.Fatalf("check %+v; want ready=%t status=%d detail containing %q", check, tc.wantReady, tc.wantStatus, tc.wantDetail)
			}
			if check.GetRequestId() != "attempt-1" || check.GetTargetRelease() != "stable:v2" || check.GetCheckedAtUnix() == 0 {
				t.Fatalf("check %+v does not name the request", check)
			}
			if tc.wantStatus != 0 {
				want, _ := url.Parse(tc.baseURL)
				if gotPath != "/view" || gotHost != want.Host {
					t.Fatalf("request reached the endpoint as Host %q path %q, want %q /view", gotHost, gotPath, want.Host)
				}
			}
		})
	}
}

// An endpoint that never answers fails the check within the probe's timeout.
func TestLocalWarmupCheckFailsAnEndpointThatDoesNotAnswer(t *testing.T) {
	release := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(stalled.Close)
	t.Cleanup(func() { close(release) })
	started := time.Now()
	check := checkLocalWarmup(context.Background(), publicURL(t, "http", "edge.invalid", stalled), "attempt-1", "stable:v2")
	if check.GetReady() || check.GetDetail() == "" {
		t.Fatalf("check %+v; want a failed check", check)
	}
	if elapsed := time.Since(started); elapsed > localWarmupTimeout+2*time.Second {
		t.Fatalf("check took %s, want about %s", elapsed, localWarmupTimeout)
	}
}

// Foghorn's request is answered with a check of the reported base URL that
// names the request, which the next node report carries.
func TestLocalWarmupCheckRequestKeepsTheNewestCheck(t *testing.T) {
	t.Cleanup(SetLocalWarmupCheckForTest(nil))
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	t.Cleanup(failing.Close)
	previous := localWarmupBaseURL
	localWarmupBaseURL = func() string { return publicURL(t, "http", "edge.invalid", failing) }
	t.Cleanup(func() { localWarmupBaseURL = previous })

	handleLocalWarmupCheckRequest(logging.NewLogger(), "attempt-1", &ipcpb.LocalWarmupCheckRequest{TargetRelease: "stable:v2"})
	deadline := time.Now().Add(10 * time.Second)
	for LatestLocalWarmupCheck() == nil {
		if time.Now().After(deadline) {
			t.Fatal("no check after the request")
		}
		time.Sleep(10 * time.Millisecond)
	}
	check := LatestLocalWarmupCheck()
	if check.GetReady() || check.GetStatusCode() != http.StatusBadGateway || check.GetRequestId() != "attempt-1" || check.GetTargetRelease() != "stable:v2" {
		t.Fatalf("newest check %+v; want the failed check of attempt-1 at stable:v2", check)
	}
}
