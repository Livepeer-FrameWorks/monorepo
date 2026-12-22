package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"frameworks/api_gateway/internal/clients/clientstest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"

	"github.com/gin-gonic/gin"
)

func refusedBody(t *testing.T, handler gin.HandlerFunc, payload string) (int, map[string]string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/auth", strings.NewReader(payload))
	c.Request.Header.Set("Content-Type", "application/json")
	handler(c)
	body := map[string]string{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	return rec.Code, body
}

func TestRefusedSignupAndWalletShowTheNotice(t *testing.T) {
	const signup = `{"email":"new@example.com","password":"long-enough"}`
	const wallet = `{"address":"0x1","message":"m","signature":"s"}`
	for name, tc := range map[string]struct {
		network bool
		err     error
		message string
	}{
		"blocked": {false, grpcutil.SignupRefusedError(), grpcutil.SignupRefusedMessage},
		"network": {true, grpcutil.NetworkRefusedError(), grpcutil.NetworkRefusedMessage},
	} {
		h := &AuthHandlers{logger: logging.NewLogger(), commodore: &clientstest.FakeCommodore{
			RegisterFn: func(context.Context, *commodorepb.RegisterRequest) (*commodorepb.RegisterResponse, error) {
				return &commodorepb.RegisterResponse{Message: tc.message}, nil
			},
			WalletLoginFn: func(context.Context, string, string, string, *commonpb.SignupAttribution) (*commodorepb.AuthResponse, error) {
				return nil, grpcutil.SanitizeError(tc.err)
			},
		}}
		check := func(step string, want refusal.Notice) {
			t.Helper()
			for path, answer := range map[string]struct {
				handler gin.HandlerFunc
				payload string
				status  int
			}{"register": {h.Register(), signup, http.StatusBadRequest}, "wallet": {h.WalletLogin(), wallet, http.StatusUnauthorized}} {
				code, body := refusedBody(t, answer.handler, answer.payload)
				if code != answer.status || body["error"] != want.Message || body["error_code"] != "SIGNUP_REFUSED" ||
					body["support_email"] != want.SupportEmail || body["security_policy_url"] != want.SecurityPolicyURL {
					t.Errorf("%s %s (%s) = %d %v, want %d %q", name, path, step, code, body, answer.status, want.Message)
				}
			}
		}
		check("built-in", refusal.Signup())
		refusal.Use(func() refusal.Settings {
			return refusal.Settings{SupportEmail: "help@example.test", NetworkText: "network text"}
		})
		t.Cleanup(func() { refusal.Use(nil) })
		if tc.network {
			check("configured", refusal.Network())
		} else {
			check("configured", refusal.Signup())
		}
		refusal.Use(nil)
	}
}
