package mcp

import (
	"context"
	"encoding/json"
	"strings"

	"frameworks/api_gateway/internal/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/accesspolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpResourcePolicy struct {
	Scope       string
	AccessClass accesspolicy.Class
	Public      bool
}

var mcpResourcePrefixes = []struct {
	Prefix string
	Scope  string
}{
	{Prefix: "analytics://", Scope: "analytics:read"},
	{Prefix: "billing://invoices/", Scope: "billing:read"},
	{Prefix: "billing://payments/", Scope: "billing:read"},
	{Prefix: "billing://documents/", Scope: "billing:read"},
	{Prefix: "clusters://", Scope: "infrastructure:read"},
	{Prefix: "nodes://", Scope: "infrastructure:read"},
	{Prefix: "streams://", Scope: "streams:read"},
	{Prefix: "support://conversations/", Scope: "support:read"},
	{Prefix: "vod://", Scope: "streams:read"},
}

func resourcePolicyForURI(uri string) (mcpResourcePolicy, bool) {
	if policy, ok := fixedResourcePolicy(uri); ok {
		return policy, true
	}
	for _, candidate := range mcpResourcePrefixes {
		if strings.HasPrefix(uri, candidate.Prefix) && len(uri) > len(candidate.Prefix) {
			return mcpResourcePolicy{Scope: candidate.Scope, AccessClass: accesspolicy.Read}, true
		}
	}
	return mcpResourcePolicy{}, false
}

// mcpResourceTarget splits a resource URI into the name of its registered
// resource, and the kind and ID of the object it reads. An unregistered URI
// has no name.
func mcpResourceTarget(uri string) (name, kind, id string) {
	if _, ok := fixedResourcePolicy(uri); ok {
		return uri, "", ""
	}
	for _, candidate := range mcpResourcePrefixes {
		rest, ok := strings.CutPrefix(uri, candidate.Prefix)
		if !ok || rest == "" {
			continue
		}
		id, _, _ = strings.Cut(rest, "/")
		switch candidate.Prefix {
		case "nodes://":
			kind = "node"
		case "clusters://":
			kind = "cluster"
		case "streams://", "vod://":
			kind = "media"
		case "analytics://":
			return candidate.Prefix, "", ""
		case "billing://documents/":
			// The path is the document's kind, then its ID.
			kind, id = "other", rest[strings.LastIndex(rest, "/")+1:]
		default:
			kind = "other"
		}
		if id == "list" {
			return candidate.Prefix, "", ""
		}
		return candidate.Prefix, kind, id
	}
	return "", "", ""
}

// fixedResourcePolicy is the policy of a resource whose URI names no object.
func fixedResourcePolicy(uri string) (mcpResourcePolicy, bool) {
	switch uri {
	case "account://status":
		return mcpResourcePolicy{Scope: "account:read", AccessClass: accesspolicy.Read, Public: true}, true
	case "billing://pricing":
		return mcpResourcePolicy{Scope: "billing:read", AccessClass: accesspolicy.Read, Public: true}, true
	case "clusters://marketplace":
		return mcpResourcePolicy{Scope: "infrastructure:read", AccessClass: accesspolicy.Read, Public: true}, true
	case "billing://balance", "billing://transactions", "billing://invoices", "billing://payments", "billing://documents":
		return mcpResourcePolicy{Scope: "billing:read", AccessClass: accesspolicy.Read}, true
	case "clusters://list":
		return mcpResourcePolicy{Scope: "infrastructure:read", AccessClass: accesspolicy.Read}, true
	case "knowledge://sources":
		return mcpResourcePolicy{Scope: "consultant:use", AccessClass: accesspolicy.Read}, true
	case "schema://catalog":
		return mcpResourcePolicy{Scope: "developer:read", AccessClass: accesspolicy.Read}, true
	case "streams://list", "vod://list":
		return mcpResourcePolicy{Scope: "streams:read", AccessClass: accesspolicy.Read}, true
	case "support://conversations":
		return mcpResourcePolicy{Scope: "support:read", AccessClass: accesspolicy.Read}, true
	}
	return mcpResourcePolicy{}, false
}

func authorizeMCPResource(ctx context.Context, uri string) error {
	policy, ok := resourcePolicyForURI(uri)
	if !ok {
		mcpResourceDenialsTotal.WithLabelValues("unknown", "policy").Inc()
		return &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "resource security policy missing"}
	}
	if policy.Public && ctxkeys.GetAuthType(ctx) != "api_token" {
		return nil
	}
	if err := middleware.RequirePermission(ctx, policy.Scope); err != nil {
		mcpResourceDenialsTotal.WithLabelValues(policy.Scope, "scope").Inc()
		data, marshalErr := json.Marshal(map[string]any{"code": "INSUFFICIENT_SCOPE", "required_scope": policy.Scope})
		if marshalErr != nil {
			return &jsonrpc.Error{Code: -32003, Message: "insufficient permissions"}
		}
		return &jsonrpc.Error{Code: -32003, Message: "insufficient permissions", Data: data}
	}
	return nil
}

func canReadMCPResource(ctx context.Context, uri string) bool {
	policy, ok := resourcePolicyForURI(uri)
	if !ok {
		return false
	}
	return (policy.Public && ctxkeys.GetAuthType(ctx) != "api_token") || middleware.HasPermission(ctx, policy.Scope)
}

func filterResourcesByPolicy(ctx context.Context, result mcp.Result) mcp.Result {
	list, ok := result.(*mcp.ListResourcesResult)
	if !ok || list == nil {
		return result
	}
	filtered := make([]*mcp.Resource, 0, len(list.Resources))
	for _, resource := range list.Resources {
		if resource != nil && canReadMCPResource(ctx, resource.URI) {
			filtered = append(filtered, resource)
		}
	}
	list.Resources = filtered
	return list
}

func filterResourceTemplatesByPolicy(ctx context.Context, result mcp.Result) mcp.Result {
	list, ok := result.(*mcp.ListResourceTemplatesResult)
	if !ok || list == nil {
		return result
	}
	filtered := make([]*mcp.ResourceTemplate, 0, len(list.ResourceTemplates))
	for _, resource := range list.ResourceTemplates {
		if resource != nil && canReadMCPResource(ctx, resource.URITemplate) {
			filtered = append(filtered, resource)
		}
	}
	list.ResourceTemplates = filtered
	return list
}
