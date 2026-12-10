package middleware

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// A caller holding an IPv6 /64 can send from 2^64 addresses. Every per-IP
// throttle must count the whole /64 as one caller, or rotating the interface
// identifier makes the limit unlimited.
func TestPublicThrottlesCountAnIPv6SlashSixtyFourAsOneCaller(t *testing.T) {
	t.Run("EvaluateAccess", func(t *testing.T) {
		rl := NewRateLimiter(RateLimitConfig{Settings: onePublicRequestSettings})
		defer rl.Stop()
		allowed := 0
		for i := 1; i <= 10; i++ {
			d := EvaluateAccess(context.Background(), AccessRequest{
				ClientIP: fmt.Sprintf("2001:db8:7:9::%x", i), OperationName: "networkStatus", PublicAllowlisted: true,
			}, rl, nil, nil, nil, nil, nil, nil)
			if d.Allowed {
				allowed++
			}
		}
		if allowed != 2 {
			t.Fatalf("%d of 10 requests from one /64 allowed, want the bucket's 2", allowed)
		}
	})

	t.Run("PublicOperationRateLimitMiddlewareWithLimits", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		rl := NewRateLimiter(RateLimitConfig{})
		defer rl.Stop()
		router := gin.New()
		router.POST("/reset", PublicOperationRateLimitMiddlewareWithLimits(rl, nil, "resetPassword", 1, 1), func(c *gin.Context) {
			c.Status(http.StatusNoContent)
		})
		allowed := 0
		for i := 1; i <= 10; i++ {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/reset", nil)
			request.RemoteAddr = fmt.Sprintf("[2001:db8:7:9::%x]:443", i)
			router.ServeHTTP(recorder, request)
			if recorder.Code == http.StatusNoContent {
				allowed++
			}
		}
		if allowed != 2 {
			t.Fatalf("%d of 10 requests from one /64 allowed, want the bucket's 2", allowed)
		}
	})

	t.Run("WebSocket bucket key", func(t *testing.T) {
		if a, b := RateLimitBucketKey("", "2001:db8:7:9::1"), RateLimitBucketKey("", "2001:db8:7:9::2"); a != b {
			t.Fatalf("addresses of one /64 bucket separately: %q vs %q", a, b)
		}
	})

	t.Run("separate /64s stay separate", func(t *testing.T) {
		if a, b := RateLimitBucketKey("", "2001:db8:7:9::1"), RateLimitBucketKey("", "2001:db8:7:a::1"); a == b {
			t.Fatalf("different /64s share bucket %q", a)
		}
	})
}
