package mcp

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"frameworks/api_gateway/internal/clients"
	"frameworks/api_gateway/internal/clients/clientstest"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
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
