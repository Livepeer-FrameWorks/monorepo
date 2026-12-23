package mcp

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"frameworks/api_gateway/internal/clients/clientstest"
	"frameworks/api_gateway/internal/mcp/mcperrors"
	"frameworks/api_gateway/internal/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

// A rejected credential must not continue as an anonymous session: the client
// would not learn that it has to sign in again, and a guess would cost nothing.
func TestHTTPHandlerRefusesACredentialThatDoesNotAuthenticate(t *testing.T) {
	mcperrors.UseGatewayURL(func() string { return "https://bridge.example.net" })
	t.Cleanup(func() { mcperrors.UseGatewayURL(nil) })
	s := newSessionGuardTestServer(t)
	unavailable := false
	s.serviceClients.Commodore = &clientstest.FakeCommodore{
		ValidateAPITokenFn: func(context.Context, string) (*commodorepb.ValidateAPITokenResponse, error) {
			if unavailable {
				return nil, errors.New("down")
			}
			return &commodorepb.ValidateAPITokenResponse{}, nil
		},
	}
	c := mcpHTTPCaller{t: t, handler: s.HTTPHandler()}

	rec := c.do(http.MethodPost, "203.0.113.20:4000", "", "not-a-token", initializeBody)
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("Mcp-Session-Id") != "" {
		t.Fatalf("invalid token: status %d session %q, want 401 and no session", rec.Code, rec.Header().Get("Mcp-Session-Id"))
	}
	if challenge := rec.Header().Get("WWW-Authenticate"); !strings.Contains(challenge, `error="invalid_token"`) || !strings.Contains(challenge, `resource_metadata="https://bridge.example.net/.well-known/oauth-protected-resource"`) {
		t.Fatalf("invalid token: WWW-Authenticate = %q", challenge)
	}

	unavailable = true
	rec = c.do(http.MethodPost, "203.0.113.20:4000", "", "not-a-token", initializeBody)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("unchecked token: status %d Retry-After %q, want 503 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}

	if id, code := c.initialize("203.0.113.20:4000", ""); id == "" || code != http.StatusOK {
		t.Fatalf("no credential: status %d session %q, want an anonymous session", code, id)
	}
	if id, code := c.initialize("203.0.113.20:4000", sessionGuardToken(t, "tenant-a")); id == "" || code != http.StatusOK {
		t.Fatalf("valid credential: status %d session %q, want a session", code, id)
	}
}

// The guard in front of the endpoint slows a network that guesses. Skipper
// forwards every user's token from one address, so a session that has lapsed
// must not count, or one user would lock the assistant for all.
func TestMCPChargesGuessedCredentialsButNotLapsedSessions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := newSessionGuardTestServer(t)
	s.serviceClients.Commodore = &clientstest.FakeCommodore{
		ValidateAPITokenFn: func(context.Context, string) (*commodorepb.ValidateAPITokenResponse, error) {
			return &commodorepb.ValidateAPITokenResponse{}, nil
		},
	}
	limiter := middleware.NewRateLimiter(middleware.RateLimitConfig{Logger: logging.NewLogger()})
	t.Cleanup(limiter.Stop)
	engine := gin.New()
	engine.Any("/mcp", middleware.AuthFailureGuard(limiter, nil, nil), gin.WrapH(s.HTTPHandler()))
	c := mcpHTTPCaller{t: t, handler: engine}

	expired, err := jwt.NewWithClaims(jwt.SigningMethodHS256, &auth.Claims{
		UserID: "user-a", TenantID: "tenant-a", Role: "owner",
		RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Hour))},
	}).SignedString([]byte(sessionGuardTestSecret))
	if err != nil {
		t.Fatal(err)
	}
	const skipper, guesser = "203.0.113.30:4000", "203.0.113.31:4000"
	for range 60 {
		if rec := c.do(http.MethodPost, skipper, "", expired, initializeBody); rec.Code != http.StatusUnauthorized {
			t.Fatalf("expired session: status %d, want 401", rec.Code)
		}
	}
	if id, code := c.initialize(skipper, sessionGuardToken(t, "tenant-b")); id == "" || code != http.StatusOK {
		t.Fatalf("another user behind the same address: status %d, want a session", code)
	}

	limited := false
	for range 60 {
		limited = limited || c.do(http.MethodPost, guesser, "", "guess", initializeBody).Code == http.StatusTooManyRequests
	}
	if !limited {
		t.Fatal("60 guessed credentials from one address were never limited")
	}
}
