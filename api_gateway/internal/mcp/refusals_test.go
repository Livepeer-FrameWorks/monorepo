package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"frameworks/api_gateway/internal/clients"
	"frameworks/api_gateway/internal/clients/clientstest"
	sharedclients "github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
)

// addCallingTool registers a tool that makes one service call answered with
// code and reports the failure as an in-band tool error.
func (h *accessMiddlewareHarness) addCallingTool(name string, code codes.Code) {
	interceptor := sharedclients.FailsafeUnaryInterceptor("mcp-refusals-test", logging.NewLogger())
	mcp.AddTool(h.srv.mcpServer, &mcp.Tool{Name: name},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			err := interceptor(sharedclients.WithSingleAttempt(ctx), "/svc/Method", nil, nil, nil,
				func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
					return status.Error(code, "answer")
				})
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil, nil
		})
}

func throttledMCPCalls(t *testing.T, cs *mcp.ClientSession, tool string) (throttled int) {
	t.Helper()
	for range 80 {
		_, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: map[string]any{}})
		var rpcErr *jsonrpc.Error
		if errors.As(err, &rpcErr) && rpcErr.Code == -32029 {
			throttled++
			if !strings.Contains(string(rpcErr.Data), "Retry-After") || !strings.Contains(string(rpcErr.Data), `"retry_after":`) {
				t.Fatalf("429 without a retry delay: %s", rpcErr.Data)
			}
		}
	}
	return throttled
}

func TestRepeatedlyRefusedMCPCallerIsSlowed(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		code       codes.Code
		want       bool
	}{
		{"validation", "list_push_targets", codes.InvalidArgument, true},
		{"authorization", "list_push_targets", codes.PermissionDenied, true},
		{"unknown_tool", "no_such_tool", codes.OK, true},
		{"outage", "list_push_targets", codes.Unavailable, false},
		{"internal", "list_push_targets", codes.Internal, false},
		{"not_found", "list_push_targets", codes.NotFound, false},
		{"resource_limit", "list_push_targets", codes.ResourceExhausted, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAccessMiddlewareHarness(t, nil)
			h.addCallingTool("list_push_targets", tc.code)
			ctx := callerCtx("caller-tenant", "caller-user", []string{"streams:read"})
			throttled := throttledMCPCalls(t, h.connect(t, ctx), tc.tool)
			if (throttled > 0) != tc.want {
				t.Fatalf("%d of 80 calls slowed, want slowed=%v", throttled, tc.want)
			}
		})
	}
}

type signupLimitedCommodore struct{ *clientstest.FakeCommodore }

func (signupLimitedCommodore) VerifyWalletAuth(context.Context, string, string, string, *commonpb.SignupAttribution) (*commodorepb.WalletAuthResponse, error) {
	return nil, grpcutil.SignupRateLimitedError(time.Minute)
}

func TestMCPReportsSignupLimit(t *testing.T) {
	s := &Server{
		mcpServer:      mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil),
		logger:         logging.NewLogger(),
		serviceClients: &clients.ServiceClients{Commodore: signupLimitedCommodore{&clientstest.FakeCommodore{}}},
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("X-Wallet-Address", "0xabc")
	req.Header.Set("X-Wallet-Message", "message")
	req.Header.Set("X-Wallet-Signature", "signature")
	w := httptest.NewRecorder()
	s.HTTPHandler().ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "60" || !strings.Contains(w.Body.String(), "SIGNUP_RATE_LIMITED") {
		t.Fatalf("limited sign-up = %d Retry-After %q %s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
}
