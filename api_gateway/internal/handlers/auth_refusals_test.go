package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"frameworks/api_gateway/internal/clients/clientstest"
	"frameworks/api_gateway/internal/middleware"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"

	"github.com/gin-gonic/gin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// refusingCommodore answers every credential exchange with err, sanitized as
// Commodore's interceptor does.
type refusingCommodore struct {
	*clientstest.FakeCommodore
	err error
}

func (c *refusingCommodore) PollDeviceAuthorization(context.Context, *commodorepb.PollDeviceAuthorizationRequest) (*commodorepb.AuthResponse, error) {
	c.Calls++
	return nil, grpcutil.SanitizeError(c.err)
}

func (c *refusingCommodore) RefreshToken(context.Context, string) (*commodorepb.AuthResponse, error) {
	return nil, grpcutil.SanitizeError(c.err)
}

func (c *refusingCommodore) ExchangeAuthorizationCode(context.Context, *commodorepb.ExchangeAuthorizationCodeRequest) (*commodorepb.AuthResponse, error) {
	return nil, grpcutil.SanitizeError(c.err)
}

func TestOAuthTokenRefusalsAreLoggedWithoutCredentials(t *testing.T) {
	const refresh = `{"grant_type":"refresh_token","refresh_token":"presented-secret"}`
	const exchange = `{"grant_type":"authorization_code","code":"presented-secret","code_verifier":"presented-verifier","client_id":"cli","redirect_uri":"http://127.0.0.1/cb"}`
	for name, tc := range map[string]struct {
		body   string
		code   codes.Code
		reason string
	}{
		"refresh token": {refresh, codes.Unauthenticated, "invalid or expired refresh token"},
		"unknown code":  {exchange, codes.Unauthenticated, "invalid authorization code"},
		"used code":     {exchange, codes.AlreadyExists, "authorization code already used"},
		"outage":        {refresh, codes.Unavailable, "OAuth token refresh failed"},
	} {
		t.Run(name, func(t *testing.T) {
			router, logs := refusalRouter(t, &refusingCommodore{FakeCommodore: &clientstest.FakeCommodore{}, err: status.Error(tc.code, "refused")})
			if got := postFrom(router, "203.0.113.9:443", "/auth/oauth/token", tc.body); got.Code < 400 {
				t.Fatalf("got %d, want a refusal", got.Code)
			}
			if got := logs.String(); !strings.Contains(got, "203.0.113.9") || !strings.Contains(got, tc.reason) || strings.Contains(got, "presented-") {
				t.Fatalf("log needs the client address and %q and no credential: %s", tc.reason, got)
			}
		})
	}
}

// refusalRouter mounts the native-client credential routes behind the failure
// guard, logging at the default level into the returned buffer.
func refusalRouter(t *testing.T, commodore *refusingCommodore) (*gin.Engine, *bytes.Buffer) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rl := middleware.NewRateLimiter(middleware.RateLimitConfig{})
	t.Cleanup(rl.Stop)
	logs := &bytes.Buffer{}
	logger := logging.NewLogger()
	logger.SetOutput(logs)
	h := NewAuthHandlers(commodore, logger, AuthConfig{})
	router := gin.New()
	router.Use(middleware.CaptureAuthClientMetadata(nil), middleware.AuthFailureGuard(rl, nil, nil))
	router.POST("/auth/device/poll", h.DevicePoll())
	router.POST("/auth/oauth/token", h.OAuthToken())
	return router, logs
}

func postFrom(router *gin.Engine, remote, path, body string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.RemoteAddr = remote
	router.ServeHTTP(recorder, request)
	return recorder
}

const devicePollBody = `{"device_code":"presented-device-code","client_id":"cli"}`

func TestDevicePollRefusesUnknownCodesAsInvalidGrant(t *testing.T) {
	for name, refusal := range map[string]error{
		"current Commodore": status.Error(codes.NotFound, "INVALID_GRANT"),
		"earlier Commodore": status.Error(codes.PermissionDenied, "ACCESS_DENIED"),
	} {
		t.Run(name, func(t *testing.T) {
			commodore := &refusingCommodore{FakeCommodore: &clientstest.FakeCommodore{}, err: refusal}
			router, logs := refusalRouter(t, commodore)
			first := postFrom(router, "203.0.113.9:443", "/auth/device/poll", devicePollBody)
			var body map[string]string
			if err := json.Unmarshal(first.Body.Bytes(), &body); err != nil || first.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
				t.Fatalf("unknown device code got %d %s, want 400 invalid_grant", first.Code, first.Body)
			}
			if !strings.Contains(logs.String(), "203.0.113.9") || strings.Contains(logs.String(), "presented-device-code") {
				t.Fatalf("the refusal log needs the client address and no code: %s", logs)
			}
			for i := 0; i < 60; i++ {
				postFrom(router, "203.0.113.9:443", "/auth/device/poll", devicePollBody)
			}
			if commodore.Calls > 30 {
				t.Fatalf("%d of 61 guessed device codes reached Commodore, want at most the failure budget", commodore.Calls)
			}
		})
	}
}

// A device waits for its approval for minutes. Its polls are not failures.
func TestDevicePollDoesNotChargePendingDevices(t *testing.T) {
	for _, marker := range []string{"AUTHORIZATION_PENDING", "SLOW_DOWN", "EXPIRED_TOKEN", "ACCESS_DENIED"} {
		commodore := &refusingCommodore{FakeCommodore: &clientstest.FakeCommodore{}, err: status.Error(codes.FailedPrecondition, marker)}
		router, _ := refusalRouter(t, commodore)
		for i := 0; i < 180; i++ {
			if got := postFrom(router, "203.0.113.9:443", "/auth/device/poll", devicePollBody); !strings.Contains(got.Body.String(), strings.ToLower(marker)) {
				t.Fatalf("poll %d answered %d %s, want %s", i, got.Code, got.Body, marker)
			}
		}
	}
}
