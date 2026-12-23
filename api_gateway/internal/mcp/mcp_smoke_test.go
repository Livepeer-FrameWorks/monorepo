package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/deckhand"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	navclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/navigator"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/periscope"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/signalman"
	skipperclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/skipper"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"frameworks/api_gateway/internal/clients"
	mcpTools "frameworks/api_gateway/internal/mcp/tools"
	"frameworks/api_gateway/internal/middleware"
	"frameworks/api_gateway/internal/resolvers"
)

// stubGRPCAddr starts an in-process gRPC server that answers every method with an
// empty response, so the real clients pointed at it return zero-value protos and
// MCP tool/resource handlers run their full bodies without a live backend.
func stubGRPCAddr(t *testing.T) string {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		_ = stream.RecvMsg(&emptypb.Empty{})
		return stream.SendMsg(&emptypb.Empty{})
	}))
	// Real services serve the standard health service, which the replica-aware
	// clients watch; without it the catch-all answers the watch as not serving.
	grpc_health_v1.RegisterHealthServer(srv, health.NewServer())
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

func stubClients(t *testing.T, addr string) *clients.ServiceClients {
	t.Helper()
	log := logging.NewLogger()
	const to = 5 * time.Second
	mk := func(err error) {
		if err != nil {
			t.Fatalf("build client: %v", err)
		}
	}
	commo, err := commodore.NewGRPCClient(commodore.GRPCConfig{GRPCAddr: addr, AllowInsecure: true, Timeout: to})
	mk(err)
	purs, err := purser.NewGRPCClient(purser.GRPCConfig{GRPCAddr: addr, AllowInsecure: true, Timeout: to})
	mk(err)
	qm, err := quartermaster.NewGRPCClient(quartermaster.GRPCConfig{GRPCAddr: addr, AllowInsecure: true, Timeout: to})
	mk(err)
	peri, err := periscope.NewGRPCClient(periscope.GRPCConfig{GRPCAddr: addr, AllowInsecure: true, Timeout: to})
	mk(err)
	deck, err := deckhand.NewGRPCClient(deckhand.GRPCConfig{GRPCAddr: addr, AllowInsecure: true, Timeout: to})
	mk(err)
	dlog, err := decklog.NewBatchedClient(decklog.BatchedClientConfig{Target: addr, AllowInsecure: true, Source: "test", Timeout: to}, log)
	mk(err)
	nav, err := navclient.NewClient(navclient.Config{Addr: addr, AllowInsecure: true, Logger: log, Timeout: to})
	mk(err)
	sig, err := signalman.NewGRPCClient(signalman.GRPCConfig{GRPCAddr: addr, AllowInsecure: true, Timeout: to})
	mk(err)
	skip, err := skipperclient.NewGRPCClient(skipperclient.GRPCConfig{GRPCAddr: addr, AllowInsecure: true, Timeout: to})
	mk(err)
	return &clients.ServiceClients{
		Commodore: commo, Purser: purs, Quartermaster: qm, Periscope: peri,
		Deckhand: deck, Decklog: dlog, Navigator: nav, Signalman: sig, Skipper: skip,
	}
}

func mcpAuthCtx() context.Context {
	user := &middleware.UserContext{
		UserID: "u1", TenantID: "t1", Email: "m@example.test", Role: "owner",
		Permissions: []string{"streams:read", "streams:write", "analytics:read", "billing:read", "billing:write", "infrastructure:read", "infrastructure:write"},
	}
	ctx := context.Background()
	ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyUser, user)
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, user.UserID)
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, user.TenantID)
	ctx = context.WithValue(ctx, ctxkeys.KeyRole, user.Role)
	ctx = context.WithValue(ctx, ctxkeys.KeyPermissions, user.Permissions)
	return ctx
}

func newTestMCPSession(t *testing.T, configure ...func(*Config)) (context.Context, *mcp.ClientSession) {
	t.Helper()
	addr := stubGRPCAddr(t)
	sc := stubClients(t, addr)
	logger := logging.NewLogger()

	rl := middleware.NewRateLimiter(middleware.RateLimitConfig{Logger: logger})
	t.Cleanup(rl.Stop)
	cfg := Config{
		ServiceClients: sc,
		Resolver:       &resolvers.Resolver{Clients: sc, Logger: logger},
		Logger:         logger,
		JWTSecret:      []byte("test-secret"),
		RateLimiter:    rl,
		TenantCache:    middleware.NewTenantCache(sc.Quartermaster, logger),
	}
	for _, apply := range configure {
		apply(&cfg)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ctx := mcpAuthCtx()
	clientT, serverT := mcp.NewInMemoryTransports()
	ss, err := srv.mcpServer.Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return ctx, cs
}

// TestMCPSmokeSweep is the MCP analogue of the GraphQL smoke sweep: it stands up
// the real MCP server with stub-backed clients, lists every tool and resource,
// and invokes each. Coverage of the tool/resource handler bodies comes en masse;
// the assertion is that no handler crashes the server.
func TestMCPSmokeSweep(t *testing.T) {
	ctx, cs := newTestMCPSession(t)

	toolList, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if len(toolList.Tools) == 0 {
		t.Fatal("no tools registered")
	}
	calledTools := 0
	for _, tool := range toolList.Tools {
		if _, callErr := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool.Name, Arguments: map[string]any{}}); callErr != nil {
			// transport/protocol error (not a tool-level error result) — log, continue
			t.Logf("tool %q transport error: %v", tool.Name, callErr)
			continue
		}
		calledTools++
	}

	resList, err := cs.ListResources(ctx, nil)
	if err != nil {
		t.Fatalf("list resources: %v", err)
	}
	readResources := 0
	for _, r := range resList.Resources {
		if _, readErr := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: r.URI}); readErr != nil {
			t.Logf("resource %q error: %v", r.URI, readErr)
			continue
		}
		readResources++
	}

	t.Logf("MCP smoke: %d/%d tools called, %d/%d resources read",
		calledTools, len(toolList.Tools), readResources, len(resList.Resources))
	if calledTools == 0 && readResources == 0 {
		t.Error("MCP smoke swept nothing")
	}
}

func TestMCPPublishedInputSchemasHaveUsefulDescriptions(t *testing.T) {
	ctx, cs := newTestMCPSession(t)
	toolList, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}

	for _, tool := range toolList.Tools {
		if strings.TrimSpace(tool.Title) == "" {
			t.Errorf("tool %s has no title", tool.Name)
		}
		if tool.Annotations == nil {
			t.Errorf("tool %s has no annotations", tool.Name)
		}
		if _, ok := mcpTools.ToolPolicyForName(tool.Name); !ok {
			t.Errorf("tool %s has no authoritative policy", tool.Name)
		}
		encoded, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("marshal %s input schema: %v", tool.Name, err)
		}
		var schema map[string]any
		if err := json.Unmarshal(encoded, &schema); err != nil {
			t.Fatalf("decode %s input schema: %v", tool.Name, err)
		}
		if additional, exists := schema["additionalProperties"]; !exists || additional != false {
			t.Errorf("tool %s input schema does not reject unknown properties", tool.Name)
		}
		assertSchemaPropertyDescriptions(t, tool.Name, "input", schema)
	}
	if got, want := len(toolList.Tools), len(mcpTools.ToolPolicies()); got != want {
		t.Errorf("published tools = %d, policies = %d", got, want)
	}
}

func assertSchemaPropertyDescriptions(t *testing.T, toolName, path string, schema map[string]any) {
	t.Helper()
	if properties, ok := schema["properties"].(map[string]any); ok {
		for name, raw := range properties {
			property, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			description, _ := property["description"].(string)
			if strings.TrimSpace(description) == "" || description == "required" {
				t.Errorf("tool %s property %s.%s has unusable description %q", toolName, path, name, description)
			}
			assertSchemaPropertyDescriptions(t, toolName, path+"."+name, property)
		}
	}
	for _, keyword := range []string{"$defs", "definitions"} {
		if definitions, ok := schema[keyword].(map[string]any); ok {
			for name, raw := range definitions {
				if definition, ok := raw.(map[string]any); ok {
					assertSchemaPropertyDescriptions(t, toolName, path+"."+name, definition)
				}
			}
		}
	}
	for _, keyword := range []string{"items", "additionalItems", "contains", "unevaluatedItems", "propertyNames", "unevaluatedProperties", "not", "if", "then", "else", "contentSchema"} {
		if child, ok := schema[keyword].(map[string]any); ok {
			assertSchemaPropertyDescriptions(t, toolName, path+"."+keyword, child)
		}
	}
	for _, keyword := range []string{"prefixItems", "allOf", "anyOf", "oneOf"} {
		if children, ok := schema[keyword].([]any); ok {
			for i, raw := range children {
				if child, ok := raw.(map[string]any); ok {
					assertSchemaPropertyDescriptions(t, toolName, fmt.Sprintf("%s.%s[%d]", path, keyword, i), child)
				}
			}
		}
	}
	for _, keyword := range []string{"patternProperties", "dependentSchemas"} {
		if children, ok := schema[keyword].(map[string]any); ok {
			for name, raw := range children {
				if child, ok := raw.(map[string]any); ok {
					assertSchemaPropertyDescriptions(t, toolName, path+"."+keyword+"."+name, child)
				}
			}
		}
	}
}
