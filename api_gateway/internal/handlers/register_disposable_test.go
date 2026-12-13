package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"frameworks/api_gateway/internal/clients/clientstest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"

	"github.com/gin-gonic/gin"
)

// Commodore's disposable-domain refusal reaches the signup form so the person
// knows to use another address, instead of a generic failure.
func TestRegisterShowsDisposableEmailRefusal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &AuthHandlers{logger: logging.NewLogger(), commodore: &clientstest.FakeCommodore{
		RegisterFn: func(context.Context, *commodorepb.RegisterRequest) (*commodorepb.RegisterResponse, error) {
			return &commodorepb.RegisterResponse{Success: false, Message: "disposable email addresses are not accepted"}, nil
		},
	}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/auth/register",
		strings.NewReader(`{"email":"someone@mailinator.com","password":"long-enough-password"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	h.Register()(c)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "disposable email addresses are not accepted") {
		t.Fatalf("register = %d %s, want the disposable refusal", rec.Code, rec.Body.String())
	}
}

// The register form's terms acceptance reaches Commodore, and Commodore's
// refusal of a sign-up without it reaches the form.
func TestRegisterForwardsTermsAcceptanceAndShowsRefusal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var forwarded string
	h := &AuthHandlers{logger: logging.NewLogger(), commodore: &clientstest.FakeCommodore{
		RegisterFn: func(_ context.Context, req *commodorepb.RegisterRequest) (*commodorepb.RegisterResponse, error) {
			forwarded = req.GetTermsVersion()
			return &commodorepb.RegisterResponse{Success: false, Message: "You must accept the Terms of Service and Acceptable Use Policy to create an account."}, nil
		},
	}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/auth/register",
		strings.NewReader(`{"email":"someone@example.com","password":"long-enough-password","terms_version":"2026-12-13"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	h.Register()(c)
	if forwarded != "2026-12-13" {
		t.Fatalf("forwarded terms_version = %q, want the submitted version", forwarded)
	}
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "You must accept the Terms of Service") {
		t.Fatalf("register = %d %s, want the terms refusal", rec.Code, rec.Body.String())
	}
}
