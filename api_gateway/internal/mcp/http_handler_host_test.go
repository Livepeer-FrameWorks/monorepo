package mcp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"frameworks/api_gateway/internal/clients"
	"frameworks/api_gateway/internal/clients/clientstest"
	"frameworks/api_gateway/internal/mcp/preflight"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Staging: nginx proxies the public MCP endpoint to Bridge on 127.0.0.1 with
// the public Host. The SDK's localhost guard answered every such request with
// 403 "invalid Host header".
func TestHTTPHandlerAcceptsProxiedHostOnLoopback(t *testing.T) {
	s := &Server{
		mcpServer: mcpsdk.NewServer(&mcpsdk.Implementation{Name: "test", Version: "0"}, nil),
		logger:    logging.NewLogger(),
	}
	srv := httptest.NewServer(s.HTTPHandler())
	defer srv.Close()

	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "bridge.staging.frameworks.network"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusForbidden || strings.Contains(string(got), "invalid Host header") {
		t.Fatalf("proxied request refused: %d %s", resp.StatusCode, got)
	}
}

// A streamable MCP session keeps the context of the request that opened it.
// Every later request must run as the credential it carries: a caller holding
// only the session ID (no credential, or another tenant's) must never act as
// the session's opener.
func TestHTTPHandlerRunsEachRequestAsItsOwnCredential(t *testing.T) {
	secret := []byte("mcp-session-identity")
	sdkServer := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "test", Version: "0"}, nil)
	sdkServer.AddTool(&mcpsdk.Tool{Name: "whoami", InputSchema: map[string]any{"type": "object"}},
		func(ctx context.Context, _ *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			tenant := ctxkeys.GetTenantID(ctx)
			if tenant == "" {
				tenant = "anonymous"
			}
			return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "tenant=" + tenant}}}, nil
		})
	serviceClients := &clients.ServiceClients{Purser: &clientstest.FakePurser{
		GetTenantAdmissionStatusFn: func(context.Context, string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
			return &purserpb.GetTenantAdmissionStatusResponse{}, nil
		},
	}}
	s := &Server{
		mcpServer: sdkServer, logger: logging.NewLogger(), jwtSecret: secret,
		serviceClients: serviceClients, preflightCheck: preflight.NewChecker(serviceClients, logging.NewLogger()),
	}
	srv := httptest.NewServer(s.HTTPHandler())
	defer srv.Close()

	token := func(tenant string) string {
		t.Helper()
		signed, err := auth.GenerateSessionJWT("user-"+tenant, tenant, tenant+"@example.test", "owner", nil, time.Time{}, secret)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	post := func(sessionID, bearer, body string) (http.Header, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if sessionID != "" {
			req.Header.Set("Mcp-Session-Id", sessionID)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		got, _ := io.ReadAll(resp.Body)
		return resp.Header, string(got)
	}

	opener := token("tenant-a")
	header, initBody := post("", opener, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	sessionID := header.Get("Mcp-Session-Id")
	if sessionID == "" {
		t.Fatalf("initialize returned no session: %s", initBody)
	}
	post(sessionID, opener, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"whoami","arguments":{}}}`

	if _, body := post(sessionID, opener, call); !strings.Contains(body, "tenant=tenant-a") {
		t.Fatalf("opener lost its own identity: %s", body)
	}
	if _, body := post(sessionID, "", call); strings.Contains(body, "tenant=tenant-a") {
		t.Fatalf("request without a credential ran as the session opener: %s", body)
	}
	if _, body := post(sessionID, token("tenant-b"), call); strings.Contains(body, "tenant=tenant-a") || !strings.Contains(body, "tenant=tenant-b") {
		t.Fatalf("request with tenant-b's credential did not run as tenant-b: %s", body)
	}
}
