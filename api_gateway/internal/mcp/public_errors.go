package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	gatewayerrors "frameworks/api_gateway/internal/errors"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// cleanToolErrors is the last step before a tool's answer: a tool that failed
// with an error shows only what the caller may read of it, and a platform fault
// also shows the request ID that its log line carries.
func (s *Server) cleanToolErrors(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		result, err := next(ctx, method, req)
		toolResult, ok := result.(*mcp.CallToolResult)
		if err != nil || !ok || toolResult == nil || !toolResult.IsError {
			return result, err
		}
		cause := toolResult.GetError()
		if cause == nil || invalidToolArguments(cause) {
			return result, nil
		}
		s.logPublicError(ctx, mcpOperationName(method, req.GetParams()), cause)

		text := mcpTextResult(toolResult)
		if text == cause.Error() {
			text = gatewayerrors.PublicMessage(cause)
		}
		reference := gatewayerrors.Reference(ctx, cause)
		cleaned := &mcp.CallToolResult{Meta: toolResult.Meta, IsError: true, StructuredContent: toolResult.StructuredContent}
		if details, structured := toolResult.StructuredContent.(map[string]any); structured {
			if reference != "" {
				details = maps.Clone(details)
				details["request_id"] = reference
				if encoded, marshalErr := json.Marshal(details); marshalErr == nil {
					text, cleaned.StructuredContent = string(encoded), details
				}
			}
		} else {
			text = gatewayerrors.WithReference(text, reference)
		}
		cleaned.Content = []mcp.Content{&mcp.TextContent{Text: text}}
		return cleaned, nil
	}
}

// invalidToolArguments recognizes the SDK's schema check of a tool call, which
// names the caller's wrong argument and has no error type of its own.
func invalidToolArguments(err error) bool {
	return strings.HasPrefix(err.Error(), `validating "arguments": `)
}

// publicProtocolError cleans an error that is answered as a JSON-RPC error. One
// that already is a JSON-RPC error was written for the caller.
func (s *Server) publicProtocolError(ctx context.Context, method string, err error) error {
	var rpcErr *jsonrpc.Error
	if err == nil || errors.As(err, &rpcErr) {
		return err
	}
	s.logPublicError(ctx, "mcp:"+method, err)
	message, details, typed := gatewayerrors.PublicGRPCError(err)
	if !typed {
		message, details = gatewayerrors.PublicMessage(err), map[string]any{"code": gatewayerrors.ErrorCode(err)}
	}
	details["message"] = message
	public := &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: message}
	if gatewayerrors.LogLevel(err) == logging.ErrorLevel {
		public.Code = jsonrpc.CodeInternalError
	}
	if reference := gatewayerrors.Reference(ctx, err); reference != "" {
		details["request_id"] = reference
	}
	if data, marshalErr := json.Marshal(details); marshalErr == nil {
		public.Data = data
	}
	return public
}

func (s *Server) logPublicError(ctx context.Context, operation string, err error) {
	if s.logger == nil {
		return
	}
	s.logger.WithError(err).WithFields(logging.Fields{
		"operation": operation, "tenant_id": ctxkeys.GetTenantID(ctx), "request_id": ctxkeys.GetRequestID(ctx),
	}).Log(gatewayerrors.LogLevel(err), "MCP request answered with an error")
}
