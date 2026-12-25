package tools

import (
	"encoding/json"
	"fmt"

	gatewayerrors "frameworks/api_gateway/internal/errors"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// toolRPCError answers a failed call with what the caller may read of err,
// after operation when it is not empty. The server logs err and adds the
// request reference to a platform fault.
func toolRPCError(err error, operation string) (*mcp.CallToolResult, any, error) {
	if used, additional, limit, ok := grpcutil.StorageLimitState(err); ok {
		return toolFailureDetails(err, map[string]any{"code": grpcutil.StorageLimitReachedReason, "message": "storage limit reached", "used_bytes": used, "additional_bytes": additional, "limit_bytes": limit})
	}
	if message, details, ok := gatewayerrors.PublicGRPCError(err); ok {
		details["message"] = message
		return toolFailureDetails(err, details)
	}
	message := gatewayerrors.PublicMessage(err)
	if operation != "" {
		message = fmt.Sprintf("%s: %s", operation, message)
	}
	return toolFailure(err, message)
}

// toolAddressError is toolRPCError for a call that checks an address the
// customer supplied: the answer names the kind of refusal, not the service's
// message.
func toolAddressError(err error, operation string) (*mcp.CallToolResult, any, error) {
	return toolRPCError(gatewayerrors.WithPublicMessage(gatewayerrors.SanitizeErrorMessage(err, "request failed"), err), operation)
}

// toolFailure answers with message and keeps err for the server's log.
func toolFailure(err error, message string) (*mcp.CallToolResult, any, error) {
	result := &mcp.CallToolResult{}
	result.SetError(err)
	result.Content = []mcp.Content{&mcp.TextContent{Text: message}}
	return result, nil, nil
}

func toolFailureDetails(err error, details map[string]any) (*mcp.CallToolResult, any, error) {
	encoded, marshalErr := json.Marshal(details)
	if marshalErr != nil {
		return toolFailure(err, gatewayerrors.PublicMessage(err))
	}
	result, output, failure := toolFailure(err, string(encoded))
	result.StructuredContent = details
	return result, output, failure
}
