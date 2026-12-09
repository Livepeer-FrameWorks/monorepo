package control

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"frameworks/api_sidecar/internal/appconfig"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/proto"
)

// localWarmupTimeout is Foghorn's warm-up probe timeout, which a check
// replaces.
const localWarmupTimeout = 3 * time.Second

var (
	// localWarmupHosts are the addresses a check connects to, in order.
	localWarmupHosts = []string{"127.0.0.1", "::1"}
	// localWarmupRoots verifies the endpoint's certificate; nil uses the
	// system roots. Replaced in tests.
	localWarmupRoots *x509.CertPool
	// localWarmupBaseURL is the base URL this Helmsman reports to Foghorn,
	// which Foghorn's probe connects to. Replaced in tests.
	localWarmupBaseURL = reportedBaseURL

	latestLocalWarmupMu sync.Mutex
	latestLocalWarmup   *ipcpb.LocalWarmupCheck
)

// reportedBaseURL is the node report's base_url: the public edge URL, or the
// MistServer URL without one.
func reportedBaseURL() string {
	if public := strings.TrimSpace(appconfig.EdgePublicURL()); public != "" {
		return public
	}
	return appconfig.MistServerURL()
}

// checkLocalWarmup sends the request Foghorn's warm-up probe sends to
// baseURL, to the same port and path on this box's loopback address with
// baseURL's host name as Host and TLS server name, so it never leaves the box
// whatever the name resolves to. It passes on the probe's rule: an answer
// below HTTP 500 that is no redirect, within localWarmupTimeout.
func checkLocalWarmup(ctx context.Context, baseURL, requestID, targetRelease string) *ipcpb.LocalWarmupCheck {
	check := &ipcpb.LocalWarmupCheck{RequestId: requestID, TargetRelease: targetRelease}
	defer func() { check.CheckedAtUnix = time.Now().Unix() }()
	status, err := localWarmupStatus(ctx, baseURL)
	check.StatusCode = int32(status)
	switch {
	case err != nil:
		check.Detail = err.Error()
	case status >= http.StatusInternalServerError:
		check.Detail = fmt.Sprintf("endpoint returned HTTP %d", status)
	case isRedirect(status):
		check.Detail = fmt.Sprintf("endpoint redirected with HTTP %d", status)
	default:
		check.Ready = true
	}
	return check
}

func localWarmupStatus(ctx context.Context, baseURL string) (int, error) {
	target, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || target.Hostname() == "" || (target.Scheme != "http" && target.Scheme != "https") {
		return 0, errors.New("reported base URL is not an http(s) URL")
	}
	port := target.Port()
	if port == "" {
		port = "80"
		if target.Scheme == "https" {
			port = "443"
		}
	}
	dialer := &net.Dialer{Timeout: localWarmupTimeout}
	transport := &http.Transport{
		Proxy: nil,
		// Every connection goes to this box, whatever address the request names.
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var errs []error
			for _, host := range localWarmupHosts {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(host, port))
				if dialErr == nil {
					return conn, nil
				}
				errs = append(errs, dialErr)
			}
			return nil, errors.Join(errs...)
		},
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, ServerName: target.Hostname(), RootCAs: localWarmupRoots},
		TLSHandshakeTimeout:   localWarmupTimeout,
		ResponseHeaderTimeout: localWarmupTimeout,
		DisableKeepAlives:     true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ctx, cancel := context.WithTimeout(ctx, localWarmupTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return 0, fmt.Errorf("build request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return 0, fmt.Errorf("local endpoint request failed: %w", err)
	}
	_ = resp.Body.Close() //nolint:errcheck // Only the status is used.
	return resp.StatusCode, nil
}

// isRedirect lists the statuses Foghorn's probe refuses as redirects.
func isRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// LatestLocalWarmupCheck returns a copy of the newest check, nil before the
// first request of this process. Every node report carries it.
func LatestLocalWarmupCheck() *ipcpb.LocalWarmupCheck {
	latestLocalWarmupMu.Lock()
	defer latestLocalWarmupMu.Unlock()
	if latestLocalWarmup == nil {
		return nil
	}
	return proto.CloneOf(latestLocalWarmup)
}

// SetLocalWarmupCheckForTest makes check the newest; the returned function
// undoes it.
func SetLocalWarmupCheckForTest(check *ipcpb.LocalWarmupCheck) func() {
	latestLocalWarmupMu.Lock()
	previous := latestLocalWarmup
	latestLocalWarmup = nil
	if check != nil {
		latestLocalWarmup = proto.CloneOf(check)
	}
	latestLocalWarmupMu.Unlock()
	return func() {
		latestLocalWarmupMu.Lock()
		latestLocalWarmup = previous
		latestLocalWarmupMu.Unlock()
	}
}

// handleLocalWarmupCheckRequest answers Foghorn's request with a new check
// of this box's endpoint; the next node report carries it with the request's
// ID and release.
func handleLocalWarmupCheckRequest(logger logging.Logger, requestID string, req *ipcpb.LocalWarmupCheckRequest) {
	go func() {
		check := checkLocalWarmup(context.Background(), localWarmupBaseURL(), requestID, req.GetTargetRelease())
		latestLocalWarmupMu.Lock()
		latestLocalWarmup = proto.CloneOf(check)
		latestLocalWarmupMu.Unlock()
		logWithoutWaiting(logger, func() {
			logger.WithFields(logging.Fields{
				"request_id": requestID, "target_release": check.GetTargetRelease(), "ready": check.GetReady(),
				"status_code": check.GetStatusCode(), "detail": check.GetDetail(),
			}).Info("Checked this edge's own endpoint for Foghorn's update warmup")
		})
	}()
}
