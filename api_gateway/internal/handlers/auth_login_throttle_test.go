package handlers

import (
	"context"
	"fmt"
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

func postLogin(router *gin.Engine, remote, email, password string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/auth/login",
		strings.NewReader(fmt.Sprintf(`{"email":%q,"password":%q}`, email, password)))
	request.Header.Set("Content-Type", "application/json")
	request.RemoteAddr = remote
	router.ServeHTTP(recorder, request)
	return recorder
}

// Commodore answers every wrong password the same way and Turnstile is the
// only brake, so a guesser spreading attempts over many networks could try
// one account's password without limit. The account's failure budget is
// spent across all networks; once spent, Bridge answers 429 without asking
// Commodore, and the owner's own network is no exception.
func TestLoginRefusesAnAccountAfterItsFailureBudgetFromAnyNetwork(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rl := middleware.NewRateLimiter(middleware.RateLimitConfig{})
	defer rl.Stop()
	fake := &clientstest.FakeCommodore{
		LoginFn: func(_ context.Context, req *commodorepb.LoginRequest) (*commodorepb.AuthResponse, error) {
			return nil, status.Error(codes.Unauthenticated, "invalid credentials")
		},
	}
	h := NewAuthHandlers(fake, logging.NewLogger(), AuthConfig{LoginThrottle: middleware.NewLoginThrottle(rl)})
	router := gin.New()
	router.POST("/auth/login", h.Login())

	for i := 0; i < 100; i++ {
		_ = postLogin(router, fmt.Sprintf("198.51.%d.%d:443", i/200, i%200+1), "Victim@Example.com", fmt.Sprintf("guess-%d", i))
	}
	if fake.Calls > 11 {
		t.Fatalf("%d of 100 distributed guesses reached Commodore, want at most the account's 10-failure budget", fake.Calls)
	}
	refused := postLogin(router, "203.0.113.9:443", "victim@example.com", "another")
	if refused.Code != http.StatusTooManyRequests || refused.Header().Get("Retry-After") == "" {
		t.Fatalf("spent account got %d (Retry-After %q), want 429", refused.Code, refused.Header().Get("Retry-After"))
	}

	// Another account is unaffected.
	callsBefore := fake.Calls
	if other := postLogin(router, "203.0.113.9:443", "someone@example.com", "x"); other.Code != http.StatusUnauthorized || fake.Calls != callsBefore+1 {
		t.Fatalf("unrelated account got %d", other.Code)
	}
}

// A correct password for a deactivated account is not a guess.
func TestLoginDoesNotChargeDeactivatedAccountAnswers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rl := middleware.NewRateLimiter(middleware.RateLimitConfig{})
	defer rl.Stop()
	fake := &clientstest.FakeCommodore{
		LoginFn: func(_ context.Context, _ *commodorepb.LoginRequest) (*commodorepb.AuthResponse, error) {
			return nil, grpcutil.SanitizeError(grpcutil.AccountDeactivatedError())
		},
	}
	h := NewAuthHandlers(fake, logging.NewLogger(), AuthConfig{LoginThrottle: middleware.NewLoginThrottle(rl)})
	router := gin.New()
	router.POST("/auth/login", h.Login())
	for i := 0; i < 30; i++ {
		_ = postLogin(router, "203.0.113.9:443", "gone@example.com", "right")
	}
	if fake.Calls != 30 {
		t.Fatalf("deactivated answers were charged: %d of 30 reached Commodore", fake.Calls)
	}
}

// Commodore finds an account by any spelling of its address, so every spelling
// spends the same failure budget.
func TestLoginBudgetIsSharedBySpellingsOfAnAddress(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rl := middleware.NewRateLimiter(middleware.RateLimitConfig{})
	defer rl.Stop()
	fake := &clientstest.FakeCommodore{
		LoginFn: func(_ context.Context, _ *commodorepb.LoginRequest) (*commodorepb.AuthResponse, error) {
			return nil, status.Error(codes.Unauthenticated, "invalid credentials")
		},
	}
	h := NewAuthHandlers(fake, logging.NewLogger(), AuthConfig{LoginThrottle: middleware.NewLoginThrottle(rl)})
	router := gin.New()
	router.POST("/auth/login", h.Login())
	spellings := []string{"user@m\u00fcnchen.example", "user@xn--mnchen-3ya.example", "user@m\u00fcnchen\u3002example", "us\u00ader@m\u00fcnchen.example"}
	for i := 0; i < 80; i++ {
		_ = postLogin(router, fmt.Sprintf("198.51.100.%d:443", i+1), spellings[i%len(spellings)], fmt.Sprintf("guess-%d", i))
	}
	if fake.Calls > 11 {
		t.Fatalf("%d of 80 guesses over four spellings reached Commodore, want at most the account's 10-failure budget", fake.Calls)
	}
}
