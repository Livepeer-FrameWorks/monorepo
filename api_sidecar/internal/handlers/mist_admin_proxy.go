package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"frameworks/api_sidecar/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/gin-gonic/gin"
)

// mistAdminBodyLimit bounds a request body, which is kept in memory so that the
// request can be sent again after a challenge.
const mistAdminBodyLimit = 16 << 20

// MistAdminCookieName is the cookie carrying the operator's mint-issued
// session token after the /_mist-session POST exchange. Scoped to
// Path=/_mist so it never leaks to /view or any tenant origin.
const MistAdminCookieName = "fw_mist_admin"

// MistAdminCookiePath constrains the cookie to the admin proxy mount.
const MistAdminCookiePath = "/_mist"

// Indirection so tests can supply fake validators without standing up a
// gRPC stream to Foghorn. Production code uses the control package's
// real implementations.
var (
	validateMistAdminSession = control.ValidateMistAdminSession
)

// MistAdminProxy returns a gin handler that reverse-proxies the request to
// the local Mist controller.
//
// The proxy is the auth boundary: requests are forwarded without platform
// credentials or forwarded-IP headers, and with the login that the login
// function returns at that moment, so Mist never sees the operator's session
// and the browser never sees Mist's login.
//
// Only loopback upstreams are supported — which covers every deployment:
// native hosts and the edge container, dev compose included, reach Mist on
// 127.0.0.1. A non-loopback upstream returns 501 because the login must not
// cross a network.
func MistAdminProxy(mistURL string, login func() mist.ClientConfig, logger logging.Logger) gin.HandlerFunc {
	target, err := url.Parse(mistURL)
	if err != nil || target.Host == "" || target.Scheme == "" {
		logger.WithError(err).WithField("mist_url", mistURL).
			Error("mist admin proxy: invalid MISTSERVER_URL")
		return func(c *gin.Context) {
			c.String(http.StatusInternalServerError, "mist admin proxy misconfigured")
		}
	}

	if !isLoopbackHost(target.Hostname()) {
		logger.WithField("mist_host", target.Hostname()).
			Info("mist admin proxy disabled: upstream is non-loopback")
		return func(c *gin.Context) {
			c.String(http.StatusNotImplemented,
				"mist admin proxy is unsupported on this edge: upstream is non-loopback")
		}
	}

	proxy := newMistAdminReverseProxy(target, login, logger)

	return func(c *gin.Context) {
		proxy.ServeHTTP(c.Writer, c.Request)
	}
}

// newMistAdminReverseProxy is split out so tests can exercise the rewrite
// rules against an arbitrary loopback upstream without going through the
// loopback gate in MistAdminProxy.
func newMistAdminReverseProxy(target *url.URL, login func() mist.ClientConfig, logger logging.Logger) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport: &mistAdminTransport{
			login: login,
			base:  &http.Transport{DisableKeepAlives: true},
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if errors.Is(err, errMistAdminBodyTooLarge) {
				http.Error(w, "request body is too large", http.StatusRequestEntityTooLarge)
				return
			}
			logger.WithError(err).Warn("mist admin proxy request failed")
			http.Error(w, "MistServer is unavailable", http.StatusBadGateway)
		},
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)

			// Strip the /_mist mount prefix. The LSP frontend derives its
			// API base from window.location and expects to reach the
			// controller at /api, /api2, /ws — so Helmsman owns the strip
			// (Caddy preserves /_mist intentionally).
			stripped := strings.TrimPrefix(pr.In.URL.Path, "/_mist")
			if stripped == "" {
				stripped = "/"
			}
			pr.Out.URL.Path = stripped
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery

			// The proxy is the auth boundary — operator-platform JWTs and
			// session cookies must not reach Mist. The transport adds Mist's
			// own login.
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")

			// The operator's address must not reach Mist. A Mist that trusts
			// local clients also takes a request with X-Forwarded-For or
			// X-Real-IP for a remote one.
			pr.Out.Header.Del("Forwarded")
			pr.Out.Header.Del("X-Forwarded-For")
			pr.Out.Header.Del("X-Forwarded-Host")
			pr.Out.Header.Del("X-Forwarded-Proto")
			pr.Out.Header.Del("X-Real-IP")
		},
		ModifyResponse: func(resp *http.Response) error {
			// Mist's controller sets its own session cookie on the same
			// eTLD+1 as the platform — strip it so it cannot collide with
			// platform cookies in the browser jar.
			resp.Header.Del("Set-Cookie")
			// Mist's login is the proxy's, so its challenges are too.
			resp.Header.Del("WWW-Authenticate")
			return nil
		},
	}
}

// maxMistAdminSends bounds how often a request is sent to follow a challenge
// that changes.
const maxMistAdminSends = 3

var (
	errMistAdminBodyTooLarge = errors.New("request body is too large")
	errMistAdminLogin        = errors.New("request not run: MistServer refused the login")
)

// mistAdminTransport adds Mist's login to every request, WebSocket upgrades
// included. Mist authorizes a connection, and every request has its own: that
// also keeps net/http from resending a request when a reused connection fails.
// The base transport has no proxy, so the login only goes to Mist.
type mistAdminTransport struct {
	login func() mist.ClientConfig
	base  http.RoundTripper

	mu        sync.Mutex
	challenge string
}

// RoundTrip sends a request again only when Mist answers its login with a new
// challenge, which Mist does before it runs the request.
func (t *mistAdminTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(io.LimitReader(req.Body, mistAdminBodyLimit+1))
		_ = req.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("read request body: %w", err)
		}
		if len(body) > mistAdminBodyLimit {
			return nil, errMistAdminBodyTooLarge
		}
	}
	login := t.login()
	t.mu.Lock()
	challenge := t.challenge
	t.mu.Unlock()

	for range maxMistAdminSends {
		authorization, err := mistAdminAuthorization(login, challenge)
		if err != nil {
			return nil, err
		}
		out := req.Clone(req.Context())
		out.Header.Set("Authorization", authorization)
		out.Body, out.GetBody = http.NoBody, nil
		out.ContentLength, out.TransferEncoding = int64(len(body)), nil
		if len(body) > 0 {
			out.Body = io.NopCloser(bytes.NewReader(body))
		}
		resp, err := t.base.RoundTrip(out)
		if err != nil {
			return nil, err
		}
		next := mistAdminChallenge(resp)
		if next == "" {
			return resp, nil
		}
		_ = resp.Body.Close()
		if next == challenge {
			return nil, errMistAdminLogin
		}
		challenge = next
		t.mu.Lock()
		t.challenge = challenge
		t.mu.Unlock()
	}
	return nil, errMistAdminLogin
}

// mistAdminAuthorization returns the Authorization header that answers
// challenge. Without a challenge its password is empty, which makes a Mist that
// wants a login send one.
func mistAdminAuthorization(login mist.ClientConfig, challenge string) (string, error) {
	password := ""
	if challenge != "" {
		password = mist.ControllerPasswordHash(login.Password, challenge)
	}
	header, err := json.Marshal(map[string]string{"username": login.Username, "password": password})
	if err != nil {
		return "", fmt.Errorf("encode MistServer login: %w", err)
	}
	return "json " + string(header), nil
}

// mistAdminChallenge returns the challenge of a response that refuses a login,
// or "" for any other response.
func mistAdminChallenge(resp *http.Response) string {
	if resp.StatusCode != http.StatusForbidden {
		return ""
	}
	value, ok := strings.CutPrefix(resp.Header.Get("WWW-Authenticate"), "json ")
	if !ok {
		return ""
	}
	var refusal struct {
		Status    string `json:"status"`
		Challenge string `json:"challenge"`
	}
	if json.Unmarshal([]byte(value), &refusal) != nil || refusal.Status != "CHALL" {
		return ""
	}
	return refusal.Challenge
}

// isLoopbackHost reports whether the host portion of a URL is loopback.
// Accepts "localhost", any IP in 127.0.0.0/8, and ::1.
func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// RequireMistAdmin gates the /_mist proxy. It accepts only the
// Commodore-minted cookie from /_mist-session; direct bearer/API tokens
// are intentionally not accepted because they are not bound to this node.
func RequireMistAdmin(logger logging.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		if cookie, err := c.Cookie(MistAdminCookieName); err == nil && cookie != "" {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
			defer cancel()
			resp, err := validateMistAdminSession(ctx, cookie)
			if err != nil {
				logger.WithError(err).Info("mist admin cookie validation unavailable")
				c.String(http.StatusServiceUnavailable, "session validation unavailable")
				c.Abort()
				return
			}
			if resp != nil && resp.GetValid() && resp.GetExpiresAt() > time.Now().Unix() {
				c.Set("mist_admin_user_id", resp.GetUserId())
				c.Set("mist_admin_tenant_id", resp.GetTenantId())
				c.Set("mist_admin_role", resp.GetRole())
				c.Next()
				return
			}
			logger.Debug("mist admin cookie rejected")
		}

		c.String(http.StatusUnauthorized, "unauthorized")
		c.Abort()
	}
}

// MistAdminSessionHandler is the POST /_mist-session endpoint that
// exchanges a short-lived session token (minted by the Gateway resolver
// via Commodore.MintMistAdminSession) for a cookie scoped to /_mist.
// Tokens arrive in the POST body — never query string — so they don't
// land in URL bars, referrers, or access logs.
//
// On success: sets fw_mist_admin (HttpOnly; Secure; SameSite=Lax;
// Path=/_mist; Max-Age aligned with the token's JWT exp) and 302s to
// /_mist/ where the LSP UI lives.
func MistAdminSessionHandler(logger logging.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodPost {
			c.Header("Allow", http.MethodPost)
			c.String(http.StatusMethodNotAllowed, "POST only")
			return
		}
		if err := c.Request.ParseForm(); err != nil {
			c.String(http.StatusBadRequest, "invalid form")
			return
		}
		token := strings.TrimSpace(c.Request.PostForm.Get("session_token"))
		if token == "" {
			c.String(http.StatusBadRequest, "session_token required")
			return
		}

		ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		defer cancel()
		resp, err := validateMistAdminSession(ctx, token)
		if err != nil {
			logger.WithError(err).Info("mist admin session validation unavailable")
			c.String(http.StatusServiceUnavailable, "session validation unavailable")
			return
		}
		if resp == nil || !resp.GetValid() {
			logger.Info("mist admin session exchange rejected")
			c.String(http.StatusUnauthorized, "invalid or expired session token")
			return
		}

		maxAge := 0
		if exp := resp.GetExpiresAt(); exp > 0 {
			if remaining := exp - time.Now().Unix(); remaining > 0 {
				maxAge = int(remaining)
			}
		}
		if maxAge <= 0 {
			c.String(http.StatusUnauthorized, "session already expired")
			return
		}

		// secure=true is honored by browsers only over HTTPS — in dev with
		// the bootstrap Caddy "tls internal" cert, browsers still treat
		// the connection as secure. In tests the value is asserted directly.
		c.SetSameSite(http.SameSiteLaxMode)
		c.SetCookie(MistAdminCookieName, token, maxAge, MistAdminCookiePath, "", true, true)
		c.Redirect(http.StatusFound, MistAdminCookiePath+"/")
	}
}
