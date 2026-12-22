package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"frameworks/api_gateway/internal/clients"
	"frameworks/api_gateway/internal/clients/clientstest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"
)

// A suspended tenant's token must not continue as an anonymous caller.
func TestHTTPHandlerRefusesSuspendedAccount(t *testing.T) {
	s := newSessionGuardTestServer(t)
	s.serviceClients = &clients.ServiceClients{Commodore: &clientstest.FakeCommodore{
		ValidateAPITokenFn: func(context.Context, string) (*commodorepb.ValidateAPITokenResponse, error) {
			return &commodorepb.ValidateAPITokenResponse{AccountDeactivated: true}, nil
		},
	}}
	c := mcpHTTPCaller{t: t, handler: s.HTTPHandler()}
	rec := c.do(http.MethodPost, "203.0.113.7:1000", "", "fw_suspended", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"ACCOUNT_SUSPENDED"`) {
		t.Fatalf("answer = %d %s, want 403 ACCOUNT_SUSPENDED", rec.Code, rec.Body.String())
	}
}

func TestHTTPHandlerRefusesABlockedWallet(t *testing.T) {
	s := newSessionGuardTestServer(t)
	s.serviceClients = &clients.ServiceClients{Commodore: &clientstest.FakeCommodore{
		VerifyWalletAuthFn: func(context.Context, string, string, string, *commonpb.SignupAttribution) (*commodorepb.WalletAuthResponse, error) {
			return nil, grpcutil.SanitizeError(grpcutil.SignupRefusedError())
		},
	}}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("X-Wallet-Address", "0x1")
	req.Header.Set("X-Wallet-Signature", "0x2")
	req.Header.Set("X-Wallet-Message", "m")
	rec := httptest.NewRecorder()
	s.HTTPHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), refusal.Signup().Message) || !strings.Contains(rec.Body.String(), `"SIGNUP_REFUSED"`) {
		t.Fatalf("answer = %d %s, want 403 SIGNUP_REFUSED", rec.Code, rec.Body.String())
	}
}
