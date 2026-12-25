package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
)

const publicErrorsRequestID = "3b1f0a52-6f0e-4a53-8d1e-0c6d5e4f3a2b"

var errDial = &url.Error{Op: "Post", URL: "http://purser.internal:9003", Err: errors.New("dial tcp 10.0.0.7:9003: connection refused")}

func publicErrorsHarness(t *testing.T, failure error) (*mcp.ClientSession, *bytes.Buffer) {
	t.Helper()
	h := newAccessMiddlewareHarness(t, nil)
	logs := &bytes.Buffer{}
	h.srv.logger.SetOutput(logs)
	type input struct {
		Count int `json:"count"`
	}
	mcp.AddTool(h.srv.mcpServer, &mcp.Tool{Name: "list_push_targets"},
		func(context.Context, *mcp.CallToolRequest, input) (*mcp.CallToolResult, any, error) {
			return nil, nil, failure
		})
	h.srv.mcpServer.AddResource(&mcp.Resource{URI: "streams://list", Name: "streams"},
		func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) { return nil, failure })
	ctx := context.WithValue(callerCtx("caller-tenant", "caller-user", []string{"streams:read"}), ctxkeys.KeyRequestID, publicErrorsRequestID)
	return h.connect(t, ctx), logs
}

func TestMCPPlatformFaultShowsAReferenceInsteadOfItsCause(t *testing.T) {
	session, logs := publicErrorsHarness(t, fmt.Errorf("failed to list streams: %w", errDial))

	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_push_targets", Arguments: map[string]any{"count": 1}})
	if err != nil || !result.IsError {
		t.Fatalf("tool call = %v, %v", result, err)
	}
	if text := mcpTextResult(result); text != "failed to list streams (reference: "+publicErrorsRequestID+")" {
		t.Fatalf("tool answer = %q", text)
	}

	_, err = session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "streams://list"})
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeInternalError || strings.Contains(rpcErr.Message, "10.0.0.7") ||
		!strings.Contains(string(rpcErr.Data), `"request_id":"`+publicErrorsRequestID+`"`) {
		t.Fatalf("resource error = %#v", err)
	}
	for _, operation := range []string{"mcp:tools/call:list_push_targets", "mcp:resources/read"} {
		logged := false
		for line := range strings.Lines(logs.String()) {
			logged = logged || strings.Contains(line, operation) && strings.Contains(line, publicErrorsRequestID) && strings.Contains(line, "10.0.0.7")
		}
		if !logged {
			t.Fatalf("no log line links %s to its cause:\n%s", operation, logs)
		}
	}
}

func TestMCPCallerFaultStaysReadable(t *testing.T) {
	session, _ := publicErrorsHarness(t, fmt.Errorf("failed to list streams: %w", status.Error(codes.InvalidArgument, "count must be positive")))

	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_push_targets", Arguments: map[string]any{"count": -1}})
	if err != nil || mcpTextResult(result) != "failed to list streams: count must be positive" {
		t.Fatalf("tool answer = %q, %v", mcpTextResult(result), err)
	}
	result, err = session.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_push_targets", Arguments: map[string]any{"count": "many"}})
	if err != nil || !strings.Contains(mcpTextResult(result), "count") || strings.Contains(mcpTextResult(result), "reference") {
		t.Fatalf("argument problem = %q, %v", mcpTextResult(result), err)
	}
	_, err = session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "streams://list"})
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeInvalidParams || rpcErr.Message != "failed to list streams: count must be positive" {
		t.Fatalf("resource error = %#v", err)
	}
}

func TestStoredMutationResultKeepsAProtocolRefusal(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"written for the caller": {&jsonrpc.Error{Code: -32001, Message: "not authenticated"}, "not authenticated"},
		"library failure":        {errDial, "internal error"},
	} {
		t.Run(name, func(t *testing.T) {
			encoded, err := encodeDurableMCPResult(nil, tc.err)
			if err != nil {
				t.Fatal(err)
			}
			if _, replayed := decodeDurableMCPResult(encoded); replayed == nil || replayed.Error() != tc.want {
				t.Fatalf("replayed error = %v, want %q", replayed, tc.want)
			}
		})
	}
}
