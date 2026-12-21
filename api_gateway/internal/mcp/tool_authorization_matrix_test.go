package mcp

import (
	"context"
	"testing"

	"frameworks/api_gateway/internal/mcp/tools"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
)

// toolPrincipal is a caller of tenant-a.
func toolPrincipal(authType, role string, permissions ...string) context.Context {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, authType)
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, "tenant-a")
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, "user-a")
	ctx = context.WithValue(ctx, ctxkeys.KeyRole, role)
	return context.WithValue(ctx, ctxkeys.KeyPermissions, permissions)
}

// Each tool is refused at the gate for every principal the equivalent GraphQL
// operation refuses.
func TestMCPToolAuthorizationMatrix(t *testing.T) {
	const (
		member      = "member session"
		owner       = "owner session"
		wallet      = "owner wallet"
		readToken   = "owner token, read scopes"
		scopedToken = "owner token, every scope but high-risk"
		fullToken   = "owner token, every scope"
		memberToken = "member token, every scope"
		anonymous   = "anonymous"
	)
	reads := []string{
		"account:read", "analytics:read", "billing:read", "developer:read", "infrastructure:read",
		"placement:read", "security:read", "streams:read", "support:read",
	}
	writes := append([]string{
		"billing:write", "developer:write", "infrastructure:write", "placement:write", "security:write", "settings:write", "streams:write",
	}, reads...)
	full := append([]string{"mcp:high-risk"}, writes...)
	principals := map[string]context.Context{
		member:      toolPrincipal("jwt", "member"),
		owner:       toolPrincipal("jwt", "owner"),
		wallet:      toolPrincipal("wallet", "owner"),
		readToken:   toolPrincipal("api_token", "owner", reads...),
		scopedToken: toolPrincipal("api_token", "owner", writes...),
		fullToken:   toolPrincipal("api_token", "owner", full...),
		memberToken: toolPrincipal("api_token", "member", full...),
		anonymous:   context.Background(),
	}
	// Owner or admin; API tokens also need the high-risk grant.
	privilegedHighRisk := []string{owner, wallet, fullToken}
	privileged := []string{owner, wallet, fullToken, scopedToken}
	// The tool changes who may sign in to the account.
	interactive := []string{member, owner, wallet}
	anyMemberHighRisk := []string{member, owner, wallet, fullToken, memberToken}
	allowed := map[string][]string{
		"change_billing_tier":            privilegedHighRisk,
		"pay_invoice":                    privilegedHighRisk,
		"topup_balance":                  privilegedHighRisk,
		"start_postpaid_setup":           privilegedHighRisk,
		"complete_mollie_postpaid_setup": privilegedHighRisk,
		"update_billing_details":         privilegedHighRisk,
		"enable_prepaid_usage":           privilegedHighRisk,
		"activate_free_tier":             privileged,
		"set_retention_policy":           privileged,
		"create_edge_cluster":            privileged,
		"create_enrollment_token":        privileged,
		"create_cluster_invite":          privileged,
		"revoke_cluster_invite":          privilegedHighRisk,
		"update_cluster_marketplace":     privilegedHighRisk,
		"set_node_mode":                  privileged,
		"set_node_capacity":              privileged,
		"manage_node":                    privilegedHighRisk,
		"get_node_info":                  {owner, wallet, fullToken, scopedToken, readToken},
		"link_wallet":                    interactive,
		"unlink_wallet":                  interactive,
		"link_email":                     interactive,
		"set_playback_policy":            anyMemberHighRisk,
		"clear_playback_policy":          anyMemberHighRisk,
		"create_signing_key":             anyMemberHighRisk,
		"revoke_signing_key":             anyMemberHighRisk,
		"execute_query":                  anyMemberHighRisk,
		"create_webhook_endpoint":        anyMemberHighRisk,
		"test_playback_access":           {member, owner, wallet, fullToken, scopedToken, memberToken},
	}
	for tool, names := range allowed {
		policy, ok := tools.ToolPolicyForName(tool)
		if !ok {
			t.Errorf("%s is not a registered tool", tool)
			continue
		}
		admitted := map[string]bool{}
		for _, name := range names {
			admitted[name] = true
		}
		for name, ctx := range principals {
			if err := authorizeMCPTool(ctx, tool); (err == nil) != admitted[name] {
				t.Errorf("%s called by %s: error = %v, want admitted = %t", tool, name, err, admitted[name])
			}
			if canUseMCPTool(ctx, tool, policy) != admitted[name] {
				t.Errorf("%s listed for %s, want listed = %t", tool, name, admitted[name])
			}
		}
	}
}
