package updater

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"frameworks/api_sidecar/internal/appconfig"
)

// s6Controller drives the peer services inside the single-image edge
// container. Helmsman runs unprivileged there, so it cannot use the
// root-owned s6-svc control FIFOs: Caddy is restarted by asking it to exit
// via its own admin API (s6-supervise relaunches it), and MistController is
// signaled directly (same uid).
type s6Controller struct{}

var (
	caddyRestartGrace   = time.Second
	caddyRestartTimeout = 30 * time.Second
	caddyReadyPollEvery = 500 * time.Millisecond
)

// SignalMistUSR1 signals each controller of this container through a process
// handle. With none signaled, the error says that nothing was: matching by name
// with pkill could reach a MistController that is not this container's.
func (s6Controller) SignalMistUSR1(context.Context) error {
	signaled, errs := signalMistControllerProcesses()
	// With a failure for another process, it is unclear which of them reload.
	if signaled {
		return errors.Join(errs...)
	}
	return errors.Join(append(errs, errMistNotSignaled)...)
}

// RestartMist stops the MistController processes; s6-supervise starts a new one.
func (s6Controller) RestartMist(ctx context.Context) error {
	return restartMistControllerProcesses(ctx)
}

func (s6Controller) RestartCaddy(ctx context.Context) error {
	client, baseURL := caddyAdminHTTPClient()
	if err := requestCaddyStop(ctx, client, baseURL); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(caddyRestartGrace):
	}
	return waitCaddyAdminReady(ctx, client, baseURL, nil)
}

// requestCaddyStop asks Caddy to exit through its admin API, so that its
// supervisor starts it again. A transport error means Caddy is already down and
// being relaunched, which is the state /stop drives at anyway; only the
// readiness wait that follows decides success.
func requestCaddyStop(ctx context.Context, client *http.Client, baseURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/stop", nil)
	if err != nil {
		return err
	}
	if resp, stopErr := client.Do(req); stopErr == nil {
		_ = resp.Body.Close()
	}
	return nil
}

// waitCaddyAdminReady waits until Caddy's admin API answers. With
// restarted set, the answer counts only once restarted reports no error.
func waitCaddyAdminReady(ctx context.Context, client *http.Client, baseURL string, restarted func(context.Context) error) error {
	deadline := time.Now().Add(caddyRestartTimeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if restarted != nil {
			if err := restarted(ctx); err != nil {
				lastErr = err
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(caddyReadyPollEvery):
				}
				continue
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/config/", nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			return nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(caddyReadyPollEvery):
		}
	}
	return fmt.Errorf("caddy admin endpoint did not come back after restart: %w", lastErr)
}

// caddyAdminHTTPClient mirrors the admin endpoint resolution used by the
// config manager: CADDY_ADMIN_SOCKET (unix socket) wins over CADDY_ADMIN_URL,
// with the Caddy default TCP admin address as fallback.
func caddyAdminHTTPClient() (*http.Client, string) {
	rt := appconfig.Runtime()
	if socketPath := rt.CaddyAdminSocket; socketPath != "" {
		client := &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
				},
				DisableKeepAlives: true,
			},
		}
		return client, "http://caddy"
	}
	baseURL := "http://localhost:2019"
	if adminURL := rt.CaddyAdminURL; adminURL != "" {
		baseURL = strings.TrimRight(adminURL, "/")
	}
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}, baseURL
}
