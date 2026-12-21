package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"frameworks/api_gateway/internal/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"

	"github.com/gin-gonic/gin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestWalletHeadersReportSignupLimitAndOutage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := newFakeCommodoreService(nil, nil)
	address, cleanup := startCommodoreService(t, server, server)
	defer cleanup()
	client, err := commodore.NewGRPCClient(commodore.GRPCConfig{GRPCAddr: address, AllowInsecure: true, ServiceToken: "service"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	router := gin.New()
	router.Use(AuthFailureGuard(rl, nil, nil), PublicOrJWTAuth([]byte("secret"), &clients.ServiceClients{Commodore: client}))
	router.POST("/graphql", func(c *gin.Context) { c.Status(http.StatusOK) })
	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql", strings.NewReader(`{"query":"{ me { id } }"}`))
		req.Header.Set("X-Wallet-Address", "0xabc")
		req.Header.Set("X-Wallet-Message", "message")
		req.Header.Set("X-Wallet-Signature", "signature")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	server.walletErr = grpcutil.SignupRateLimitedError(90 * time.Second)
	// More often than a network may present wrong credentials: the signature
	// was valid, so none of these is one.
	for range 2 * (authFailurePerMinute + authFailureBurst) {
		w := send()
		if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "90" || !strings.Contains(w.Body.String(), `"code":"SIGNUP_RATE_LIMITED"`) {
			t.Fatalf("limited sign-up = %d Retry-After %q %s, want 429 after 90 s", w.Code, w.Header().Get("Retry-After"), w.Body)
		}
	}
	server.walletErr = status.Error(codes.Unavailable, "sign-up limit unavailable")
	if w := send(); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable sign-up check = %d, want 503", w.Code)
	}
	server.walletErr = status.Error(codes.Unauthenticated, "bad signature")
	if w := send(); w.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature = %d, want 401", w.Code)
	}
}
