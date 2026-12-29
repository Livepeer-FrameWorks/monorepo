package mcp

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
)

// Every request of a signed-in caller leaves a line naming the operation, the
// account and the address it came from.
func TestSignedInMCPRequestsAreLogged(t *testing.T) {
	h := newAccessMiddlewareHarness(t, nil)
	logs := &bytes.Buffer{}
	h.srv.logger.SetOutput(logs)
	type input struct{}
	mcp.AddTool(h.srv.mcpServer, &mcp.Tool{Name: "list_push_targets"},
		func(context.Context, *mcp.CallToolRequest, input) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "[]"}}}, nil, nil
		})
	h.srv.mcpServer.AddResource(&mcp.Resource{URI: "streams://list", Name: "streams"},
		func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "streams://list", Text: "[]"}}}, nil
		})
	h.srv.mcpServer.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: "streams://{id}", Name: "stream"},
		func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return nil, errors.New("stream not found")
		})
	ctx := context.WithValue(callerCtx("caller-tenant", "caller-user", []string{"streams:read"}), ctxkeys.KeyClientIP, "192.0.2.7")
	session := h.connect(t, ctx)

	if _, err := session.ListTools(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := session.ListResources(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "streams://list"}); err != nil {
		t.Fatal(err)
	}
	if _, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "streams://caller-chosen-text"}); err == nil {
		t.Fatal("a missing stream was read")
	}
	if _, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_push_targets"}); err != nil {
		t.Fatal(err)
	}

	for _, want := range []struct {
		operation string
		failed    string
	}{
		{"mcp:initialize", "false"},
		{"mcp:tools/list", "false"},
		{"mcp:resources/list", "false"},
		{"mcp:resources/read:streams://list", "false"},
		{"mcp:resources/read:streams://", "true"},
		{"mcp:tools/call:list_push_targets", ""},
	} {
		if !hasRequestLine(logs.String(), want.operation, want.failed) {
			t.Errorf("no line names %s (failed=%s) with the account and address:\n%s", want.operation, want.failed, logs)
		}
	}
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, `"client_ip"`) && strings.Contains(line, "caller-chosen-text") {
			t.Errorf("a request line repeats the caller's own text: %s", line)
		}
	}
}

func hasRequestLine(logs, operation, failed string) bool {
	for line := range strings.Lines(logs) {
		if strings.Contains(line, `"operation":"`+operation+`"`) && strings.Contains(line, `"tenant_id":"caller-tenant"`) &&
			strings.Contains(line, `"client_ip":"192.0.2.7"`) && (failed == "" || strings.Contains(line, `"failed":`+failed)) {
			return true
		}
	}
	return false
}
