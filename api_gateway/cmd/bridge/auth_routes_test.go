package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"frameworks/api_gateway/internal/handlers"
	"frameworks/api_gateway/internal/middleware"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/gin-gonic/gin"
)

// Each email registration creates a tenant before verification, so one client
// address must not be able to submit registrations without bound.
func TestRegisterIsRateLimitedPerClientIP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rateLimiter := middleware.NewRateLimiter(middleware.RateLimitConfig{Logger: logging.NewLogger()})
	t.Cleanup(rateLimiter.Stop)
	app := gin.New()
	mountPublicAuthRoutes(app.Group("/auth"), handlers.NewAuthHandlers(nil, logging.NewLogger(), handlers.AuthConfig{}), rateLimiter, nil)

	register := func(remoteAddr string) int {
		req := httptest.NewRequest(http.MethodPost, "/auth/register", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = remoteAddr
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec.Code
	}

	limited := false
	for attempt := 0; attempt < 20; attempt++ {
		if register("203.0.113.7:4000") == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("20 registrations from one client address were never rate limited")
	}
	if code := register("198.51.100.9:4000"); code == http.StatusTooManyRequests {
		t.Fatalf("another client address shared the exhausted registration bucket: status %d", code)
	}
}
