package mcperrors

import (
	"encoding/json"
	"strings"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

var gatewayURL atomic.Pointer[func() string]

// UseGatewayURL sets where the deployment's public Bridge URL is read from, so
// a configuration reload takes effect.
func UseGatewayURL(read func() string) {
	gatewayURL.Store(&read)
}

// ResourceMetadataURL returns the address of this deployment's protected
// resource metadata, or "" when its public Bridge URL is not configured.
func ResourceMetadataURL() string {
	read := gatewayURL.Load()
	if read == nil || *read == nil {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace((*read)()), "/")
	if base == "" {
		return ""
	}
	return base + "/.well-known/oauth-protected-resource"
}

func AuthRequired() error {
	payload := map[string]any{}
	if metadata := ResourceMetadataURL(); metadata != "" {
		payload["resource_metadata"] = metadata
	}
	data, err := json.Marshal(payload)
	if err != nil {
		data = nil
	}
	return &jsonrpc.Error{
		Code:    -32001,
		Message: "not authenticated",
		Data:    data,
	}
}
