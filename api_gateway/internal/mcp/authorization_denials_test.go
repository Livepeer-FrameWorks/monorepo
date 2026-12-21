package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_gateway/internal/middleware"

	pkgclients "github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

type mcpDenialSink struct {
	decklog.Interface
	mu     sync.Mutex
	events []*ipcpb.ServiceEvent
}

func (s *mcpDenialSink) SendServiceEvent(event *ipcpb.ServiceEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
	return nil
}

func (s *mcpDenialSink) SendServiceEventContext(_ context.Context, event *ipcpb.ServiceEvent) error {
	return s.SendServiceEvent(event)
}

// A tool call or resource read refused by the MCP gate, or by the service
// behind the tool, is recorded under the registered name. Names and URIs the
// server does not know are caller input and leave no record.
func TestMCPRefusalsAreRecorded(t *testing.T) {
	const tenant, node = "5eed0005-7a11-4e5e-8001-5eed0000000a", "edge-named-by-the-caller"
	h := newAccessMiddlewareHarness(t, nil)
	sink := &mcpDenialSink{}
	h.srv.usageTracker = middleware.NewUsageTracker(middleware.UsageTrackerConfig{Decklog: sink, FlushInterval: time.Hour, ServiceTenantID: tenant, DenialRefKey: []byte("k")})
	intercept := pkgclients.FailsafeUnaryInterceptor("mcp-denial-test", logging.NewLogger())
	mcp.AddTool(h.srv.mcpServer, &mcp.Tool{Name: "manage_node"},
		func(ctx context.Context, _ *mcp.CallToolRequest, args map[string]any) (*mcp.CallToolResult, any, error) {
			err := intercept(ctx, "/quartermaster.NodeService/GetNode", nil, nil, nil, func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
				if args["node_id"] == "edge-own" {
					return nil
				}
				return status.Error(codes.PermissionDenied, "private infrastructure access denied")
			})
			result := &mcp.CallToolResult{IsError: err != nil, Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}
			return result, nil, nil
		})

	call := func(ctx context.Context, name string, args map[string]any) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = h.connect(t, ctx).CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: json.RawMessage(raw)})
	}
	session := context.WithValue(callerCtx(tenant, "5eed0005-7a11-4e5e-8001-5eed000000aa", nil), ctxkeys.KeyRole, "owner")
	session = context.WithValue(session, ctxkeys.KeyUser, &middleware.UserContext{UserID: ctxkeys.GetUserID(session), TenantID: tenant, Role: "owner"})
	token := context.WithValue(callerCtx(tenant, "5eed0005-7a11-4e5e-8001-5eed000000aa", []string{"account:read"}), ctxkeys.KeyAuthType, "api_token")
	call(session, "manage_node", map[string]any{"node_id": "edge-own"})
	call(session, "manage_node", map[string]any{"node_id": node})
	call(token, "manage_node", map[string]any{"node_id": node})
	call(token, "tool-named-by-the-caller", nil)
	_, _ = h.connect(t, token).ReadResource(token, &mcp.ReadResourceParams{URI: "nodes://" + node})
	_, _ = h.connect(t, token).ReadResource(token, &mcp.ReadResourceParams{URI: "named-by-the-caller://x"})
	h.srv.usageTracker.Stop()

	var got []string
	for _, event := range sink.events {
		batch := event.GetAuthorizationDenialBatch()
		raw, err := protojson.Marshal(batch)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "named-by-the-caller") {
			t.Errorf("caller input recorded: %s", raw)
		}
		refs := map[string]bool{}
		for _, d := range batch.GetDenials() {
			got = append(got, d.GetPrincipalType()+" "+d.GetAction()+" "+d.GetResult())
			refs[d.GetTargetRef()] = true
		}
		if len(batch.GetDenials()) > 0 && (len(refs) != 1 || refs[""]) {
			t.Errorf("one node has references %v", refs)
		}
	}
	want := []string{"user_session mcp:tools/call:manage_node denied", "api_token mcp:tools/call:manage_node denied", "api_token mcp:resources/read:nodes:// denied"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("recorded %q, want %q", got, want)
	}
}

func TestMCPResourceTarget(t *testing.T) {
	for uri, want := range map[string][3]string{
		"clusters://list":               {"clusters://list", "", ""},
		"nodes://list":                  {"nodes://", "", ""},
		"nodes://edge-1":                {"nodes://", "node", "edge-1"},
		"streams://abc/health":          {"streams://", "media", "abc"},
		"billing://documents/invoice/7": {"billing://documents/", "other", "7"},
		"analytics://usage":             {"analytics://", "", ""},
		"elsewhere://x":                 {"", "", ""},
	} {
		name, kind, id := mcpResourceTarget(uri)
		if got := [3]string{name, kind, id}; got != want {
			t.Errorf("%s: %q, want %q", uri, got, want)
		}
	}
}
