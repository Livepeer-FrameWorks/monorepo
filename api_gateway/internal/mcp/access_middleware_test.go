package mcp

import (
	"context"
	"net"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"frameworks/api_gateway/internal/mcp/tools"
	"frameworks/api_gateway/internal/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// scriptedGRPCAddr starts an in-process gRPC server that answers the methods in
// replies with the given message and every other method with an empty response.
func scriptedGRPCAddr(t *testing.T, replies map[string]proto.Message) string {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		_ = stream.RecvMsg(&emptypb.Empty{})
		method, _ := grpc.MethodFromServerStream(stream)
		if reply, ok := replies[method]; ok {
			return stream.SendMsg(reply)
		}
		return stream.SendMsg(&emptypb.Empty{})
	}))
	grpc_health_v1.RegisterHealthServer(srv, health.NewServer())
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

// accessMiddlewareHarness is a Server carrying the real access middleware in
// front of capture handlers, so a test observes the context a tool handler
// receives after the middleware ran.
type accessMiddlewareHarness struct {
	srv *Server

	mu       sync.Mutex
	captured []context.Context
}

func newAccessMiddlewareHarness(t *testing.T, replies map[string]proto.Message) *accessMiddlewareHarness {
	t.Helper()
	sc := stubClients(t, scriptedGRPCAddr(t, replies))
	logger := logging.NewLogger()
	rl := middleware.NewRateLimiter(middleware.RateLimitConfig{Logger: logger})
	t.Cleanup(rl.Stop)
	h := &accessMiddlewareHarness{}
	h.srv = &Server{
		mcpServer:      mcp.NewServer(&mcp.Implementation{Name: "harness", Version: "0"}, nil),
		serviceClients: sc,
		logger:         logger,
		rateLimiter:    rl,
		tenantCache:    middleware.NewTenantCache(sc.Quartermaster, logger),
	}
	mcp.AddTool(h.srv.mcpServer, &mcp.Tool{Name: "resolve_playback_endpoint"},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ tools.ResolvePlaybackInput) (*mcp.CallToolResult, any, error) {
			h.mu.Lock()
			h.captured = append(h.captured, ctx)
			h.mu.Unlock()
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
		})
	h.srv.registerAccessMiddleware()
	return h
}

func (h *accessMiddlewareHarness) connect(t *testing.T, ctx context.Context) *mcp.ClientSession {
	t.Helper()
	clientT, serverT := mcp.NewInMemoryTransports()
	ss, err := h.srv.mcpServer.Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func (h *accessMiddlewareHarness) lastContext(t *testing.T) context.Context {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.captured) == 0 {
		t.Fatal("tool handler never ran")
	}
	return h.captured[len(h.captured)-1]
}

func callerCtx(tenantID, userID string, permissions []string) context.Context {
	user := &middleware.UserContext{UserID: userID, TenantID: tenantID, Role: "member", Permissions: permissions}
	ctx := context.Background()
	ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyUser, user)
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, userID)
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, tenantID)
	ctx = context.WithValue(ctx, ctxkeys.KeyRole, user.Role)
	ctx = context.WithValue(ctx, ctxkeys.KeyPermissions, permissions)
	ctx = context.WithValue(ctx, ctxkeys.KeyClientIP, "198.51.100.7")
	return ctx
}

// A playback resolve bills the content owner, but the handler and every
// downstream call it makes act for the caller: the caller's user and
// permissions must never travel with the owner's tenant.
func TestResolvePlaybackHandlerSeesCallerTenantNotContentOwner(t *testing.T) {
	h := newAccessMiddlewareHarness(t, map[string]proto.Message{
		commodorepb.InternalService_ResolvePlaybackID_FullMethodName: &commodorepb.ResolvePlaybackIDResponse{
			TenantId: "owner-tenant", PlaybackId: "pb-owned",
		},
	})

	for _, tc := range []struct {
		name       string
		ctx        context.Context
		wantTenant string
	}{
		{name: "authenticated other tenant", ctx: callerCtx("caller-tenant", "caller-user", []string{"streams:read"}), wantTenant: "caller-tenant"},
		{name: "anonymous viewer", ctx: context.WithValue(context.Background(), ctxkeys.KeyClientIP, "198.51.100.8"), wantTenant: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := h.connect(t, tc.ctx)
			res, err := cs.CallTool(tc.ctx, &mcp.CallToolParams{
				Name:      "resolve_playback_endpoint",
				Arguments: map[string]any{"content_id": "pb-owned"},
			})
			if err != nil {
				t.Fatalf("call: %v", err)
			}
			if res.IsError {
				t.Fatalf("tool error: %+v", res.Content)
			}
			got := h.lastContext(t)
			if tenant := ctxkeys.GetTenantID(got); tenant != tc.wantTenant {
				t.Fatalf("handler tenant = %q, want caller tenant %q", tenant, tc.wantTenant)
			}
			if pb := ctxkeys.GetPlaybackContentID(got); pb != "pb-owned" {
				t.Fatalf("handler playback id = %q, want pb-owned", pb)
			}
		})
	}
}
