package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	bosunpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// Containment capabilities, in the order they are applied. The suspension comes
// first so that nothing new is created meanwhile, and nodes come before their
// clusters because an active cluster still has a controller that can fence them.
const (
	containSuspension       = "suspension"
	containSessions         = "sessions"
	containAPITokens        = "api-tokens"
	containSigningKeys      = "signing-keys"
	containStreams          = "streams"
	containPushTargets      = "push-targets"
	containWebhooks         = "webhooks"
	containInvites          = "invites"
	containEnrollmentTokens = "enrollment-tokens"
	containNodes            = "nodes"
	containClusters         = "clusters"
	// containWallets is never part of --all.
	containWallets = "wallet-blocks"
)

var containCapabilities = []struct{ name, usage string }{
	{containSuspension, "suspend the tenant's access"},
	{containSessions, "revoke the sessions and refresh tokens of the tenant's users"},
	{containAPITokens, "revoke the tenant's developer API tokens"},
	{containSigningKeys, "revoke the tenant's playback signing keys and invalidate them on every cell"},
	{containStreams, "block ingest and playback of the tenant's streams"},
	{containPushTargets, "disable the tenant's push targets"},
	{containWebhooks, "disable the tenant's webhook endpoints and withdraw their queued deliveries"},
	{containInvites, "revoke pending cluster invites the tenant sent or received"},
	{containEnrollmentTokens, "revoke the tenant's enrollment tokens"},
	{containNodes, "evict the self-hosted nodes the tenant owns"},
	{containClusters, "deactivate the private clusters the tenant owns"},
}

type containmentCommodore interface {
	AdminGetTenantContainment(context.Context, *commodorepb.AdminGetTenantContainmentRequest) (*commodorepb.AdminGetTenantContainmentResponse, error)
	AdminListTenantEnabledPushTargets(context.Context, *commodorepb.AdminListTenantEnabledPushTargetsRequest) (*commodorepb.AdminListTenantEnabledPushTargetsResponse, error)
	AdminListTenantStreams(context.Context, *commodorepb.AdminListTenantStreamsRequest) (*commodorepb.AdminListTenantStreamsResponse, error)
	AdminListAPITokens(ctx context.Context, tenantID string, unsupportedScopesOnly bool, pagination *commonpb.CursorPaginationRequest) (*commodorepb.AdminListAPITokensResponse, error)
	AdminListTenantUsers(context.Context, *commodorepb.AdminListTenantUsersRequest) (*commodorepb.AdminListTenantUsersResponse, error)
	AdminListBlocklistEntries(context.Context, *commodorepb.AdminListBlocklistEntriesRequest) (*commodorepb.AdminListBlocklistEntriesResponse, error)

	AdminSuspendTenant(context.Context, *commodorepb.AdminSuspendTenantRequest) (*commodorepb.AdminTenantSuspensionResponse, error)
	AdminRevokeTenantSessions(context.Context, *commodorepb.AdminRevokeTenantSessionsRequest) (*commodorepb.AdminTenantContainmentResult, error)
	AdminRevokeTenantAPIToken(context.Context, *commodorepb.AdminTenantContainmentRequest) (*commodorepb.AdminTenantContainmentResult, error)
	AdminRevokeTenantSigningKey(context.Context, *commodorepb.AdminTenantContainmentRequest) (*commodorepb.AdminTenantContainmentResult, error)
	AdminDisableTenantPushTarget(context.Context, *commodorepb.AdminTenantContainmentRequest) (*commodorepb.AdminTenantContainmentResult, error)
	AdminBlockStream(context.Context, *commodorepb.AdminStreamModerationRequest) (*commodorepb.AdminStreamModerationResponse, error)
	AdminAddBlocklistEntry(context.Context, *commodorepb.AdminAddBlocklistEntryRequest) (*commodorepb.AdminAddBlocklistEntryResponse, error)
}

type containmentQuartermaster interface {
	AdminGetTenantInfrastructure(context.Context, *quartermasterpb.AdminGetTenantInfrastructureRequest) (*quartermasterpb.AdminGetTenantInfrastructureResponse, error)
	AdminRevokeTenantEnrollmentToken(context.Context, *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error)
	AdminRevokeTenantClusterInvite(context.Context, *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error)
	AdminDeactivateTenantCluster(context.Context, *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error)
	AdminAuthorizeTenantNodeEviction(context.Context, *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error)
}

type containmentBosun interface {
	DiagnoseWebhooks(ctx context.Context, tenantID string) (*bosunpb.DiagnoseWebhooksResponse, error)
	AdminDisableTenantWebhookEndpoint(context.Context, *bosunpb.AdminDisableTenantWebhookEndpointRequest) (*bosunpb.AdminDisableTenantWebhookEndpointResponse, error)
}

// containmentServices are the services that each contain their own part.
type containmentServices struct {
	commodore     containmentCommodore
	quartermaster containmentQuartermaster
	bosun         containmentBosun
	// evictNode fences the node and marks it evicted, as 'cluster nodes evict' does.
	evictNode func(ctx context.Context, clusterID, nodeID string) error
}

// containmentItem is one thing the tenant can still use.
type containmentItem struct {
	Capability string `json:"capability"`
	Service    string `json:"service"`
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	Name       string `json:"name,omitempty"`
	ClusterID  string `json:"cluster_id,omitempty"`
	State      string `json:"state"`
	Action     string `json:"action"`
	// Waiting marks work a service already does by itself. It has no call to
	// make, but the containment is incomplete until it ends.
	Waiting bool `json:"waiting,omitempty"`
}

type containmentAccess struct {
	ClusterID     string `json:"cluster_id"`
	TenantID      string `json:"tenant_id"`
	Direction     string `json:"direction"` // held or granted.
	Source        string `json:"source"`
	Status        string `json:"status,omitempty"`
	Active        bool   `json:"active"`
	PlatformOwned bool   `json:"platform_owned_cluster"`
}

// containmentInventory is what a tenant can still use, by capability, and the
// cluster access it holds and grants.
type containmentInventory struct {
	Suspended       bool                `json:"suspended"`
	Closed          bool                `json:"closed"`
	Items           []containmentItem   `json:"items"`
	Access          []containmentAccess `json:"cluster_access"`
	AccessTruncated bool                `json:"cluster_access_truncated,omitempty"`
	Errors          []string            `json:"errors,omitempty"`

	tenantName      string
	protectedReason string
	// commodoreRead is false when it is unknown whether the tenant is protected.
	commodoreRead bool
	history       []inspectHistoryEntry
}

func (inv *containmentInventory) add(item containmentItem) { inv.Items = append(inv.Items, item) }

func (inv *containmentInventory) fail(format string, args ...any) {
	inv.Errors = append(inv.Errors, fmt.Sprintf(format, args...))
}

// only returns the items of the selected capabilities in the order they are applied.
func (inv *containmentInventory) only(selected []string) []containmentItem {
	out := []containmentItem{}
	for _, capability := range selected {
		for _, item := range inv.Items {
			if item.Capability == capability {
				out = append(out, item)
			}
		}
	}
	return out
}

// collectContainment reads what the tenant can still use. A read that fails is
// recorded in Errors and the others go on. Wallets are read only on request.
func collectContainment(operator rpcContext, svc containmentServices, tenantID string, wallets bool) *containmentInventory {
	inv := &containmentInventory{Items: []containmentItem{}, Access: []containmentAccess{}}
	collectContainmentAccount(operator, svc.commodore, tenantID, inv)
	collectContainmentStreams(operator, svc.commodore, tenantID, inv)
	collectContainmentWebhooks(operator, svc.bosun, tenantID, inv)
	collectContainmentInfrastructure(operator, svc.quartermaster, tenantID, inv)
	if wallets {
		collectContainmentWallets(operator, svc.commodore, tenantID, inv)
	}
	return inv
}

func collectContainmentAccount(operator rpcContext, commodore containmentCommodore, tenantID string, inv *containmentInventory) {
	cctx, cancel := operator()
	account, err := commodore.AdminGetTenantContainment(cctx, &commodorepb.AdminGetTenantContainmentRequest{TenantId: tenantID})
	cancel()
	if err != nil {
		inv.fail("read account containment: %v", err)
	} else {
		inv.commodoreRead = true
		inv.protectedReason = account.GetProtectedReason()
		inv.Suspended, inv.Closed = account.GetSuspended(), account.GetClosed()
		if account.GetHasAccount() && !inv.Suspended && !inv.Closed {
			inv.add(containmentItem{Capability: containSuspension, Service: "commodore", Kind: "tenant", ID: tenantID, State: "not suspended", Action: "suspend"})
		}
		if account.GetLiveSessions()+account.GetLiveRefreshTokens() > 0 {
			inv.add(containmentItem{Capability: containSessions, Service: "commodore", Kind: "sessions", ID: tenantID,
				State: fmt.Sprintf("%d live sessions, %d live refresh tokens", account.GetLiveSessions(), account.GetLiveRefreshTokens()), Action: "revoke"})
		}
		for _, key := range account.GetActiveSigningKeys() {
			inv.add(containmentItem{Capability: containSigningKeys, Service: "commodore", Kind: "signing key", ID: key.GetId(), Name: key.GetName(), State: "active", Action: "revoke and invalidate"})
		}
		if pending := account.GetPendingKeyInvalidations(); pending > 0 {
			inv.add(containmentItem{Capability: containSigningKeys, Service: "commodore", Kind: "signing key invalidation", ID: tenantID,
				State: fmt.Sprintf("%d not confirmed by every cell", pending), Action: "retried by Commodore", Waiting: true})
		}
	}

	err = collectPages(context.Background(), "", func(_ context.Context, page *commonpb.CursorPaginationRequest) (*commonpb.CursorPaginationResponse, error) {
		cctx, cancel := operator()
		defer cancel()
		resp, listErr := commodore.AdminListAPITokens(cctx, tenantID, false, page)
		if listErr != nil {
			return nil, listErr
		}
		for _, token := range resp.GetTokens() {
			if token.GetStatus() == "active" {
				inv.add(containmentItem{Capability: containAPITokens, Service: "commodore", Kind: "API token", ID: token.GetId(), Name: token.GetTokenName(), State: "active", Action: "revoke"})
			}
		}
		return resp.GetPagination(), nil
	})
	if err != nil {
		inv.fail("list API tokens: %v", err)
	}
}

// eachContainmentPage walks a listing ordered by ID. fetch returns the last ID
// of its page and whether more follow.
func eachContainmentPage(operator rpcContext, fetch func(ctx context.Context, after string) (last string, more bool, err error)) error {
	after := ""
	for {
		cctx, cancel := operator()
		last, more, err := fetch(cctx, after)
		cancel()
		if err != nil || !more {
			return err
		}
		if last <= after {
			return fmt.Errorf("listing did not advance past %q", after)
		}
		after = last
	}
}

func collectContainmentStreams(operator rpcContext, commodore containmentCommodore, tenantID string, inv *containmentInventory) {
	err := eachContainmentPage(operator, func(ctx context.Context, after string) (string, bool, error) {
		page, err := commodore.AdminListTenantStreams(ctx, &commodorepb.AdminListTenantStreamsRequest{TenantId: tenantID, Limit: operatorListPageSize, AfterStreamId: after})
		last := ""
		for _, stream := range page.GetStreams() {
			last = stream.GetStreamId()
			if !stream.GetOperatorBlocked() {
				inv.add(containmentItem{Capability: containStreams, Service: "commodore", Kind: "stream", ID: last, Name: stream.GetTitle(), State: "not blocked", Action: "block"})
			}
		}
		return last, page.GetHasMore(), err
	})
	if err != nil {
		inv.fail("list streams: %v", err)
	}
	err = eachContainmentPage(operator, func(ctx context.Context, after string) (string, bool, error) {
		page, listErr := commodore.AdminListTenantEnabledPushTargets(ctx, &commodorepb.AdminListTenantEnabledPushTargetsRequest{TenantId: tenantID, Limit: operatorListPageSize, AfterId: after})
		last := ""
		for _, target := range page.GetPushTargets() {
			last = target.GetId()
			name := target.GetScheme() + "://" + target.GetHost()
			if target.GetUnreadable() != "" {
				name = "(" + target.GetUnreadable() + ")"
			}
			inv.add(containmentItem{Capability: containPushTargets, Service: "commodore", Kind: "push target", ID: last, Name: name, State: "enabled", Action: "disable"})
		}
		return last, page.GetHasMore(), listErr
	})
	if err != nil {
		inv.fail("list push targets: %v", err)
	}
}

func collectContainmentWebhooks(operator rpcContext, bosun containmentBosun, tenantID string, inv *containmentInventory) {
	cctx, cancel := operator()
	defer cancel()
	hooks, err := bosun.DiagnoseWebhooks(cctx, tenantID)
	if err != nil {
		inv.fail("read webhooks: %v", err)
		return
	}
	for _, hook := range hooks.GetEndpoints() {
		endpoint, state := hook.GetEndpoint(), "disabled"
		if endpoint.GetStatus() != bosunpb.WebhookEndpointStatus_WEBHOOK_ENDPOINT_STATUS_DISABLED {
			state = "enabled"
		} else if hook.GetPendingDeliveries() == 0 {
			continue
		}
		inv.add(containmentItem{Capability: containWebhooks, Service: "bosun", Kind: "webhook endpoint", ID: endpoint.GetId(), Name: endpoint.GetUrl(),
			State: fmt.Sprintf("%s, %d queued deliveries", state, hook.GetPendingDeliveries()), Action: "disable and withdraw queued deliveries"})
	}
	for _, e := range hooks.GetOperatorHistory() {
		inv.history = append(inv.history, inspectHistoryEntry{At: inspectTime(e.GetCreatedAt()), Action: e.GetAction(), TargetID: e.GetEndpointId(), ActorID: e.GetActorUserId(), Reason: e.GetReason()})
	}
}

func collectContainmentInfrastructure(operator rpcContext, quartermaster containmentQuartermaster, tenantID string, inv *containmentInventory) {
	cctx, cancel := operator()
	defer cancel()
	infra, err := quartermaster.AdminGetTenantInfrastructure(cctx, &quartermasterpb.AdminGetTenantInfrastructureRequest{TenantId: tenantID})
	if err != nil {
		inv.fail("read clusters, nodes, invites and enrollment tokens: %v", err)
		return
	}
	inv.tenantName = infra.GetTenantName()
	if inv.protectedReason == "" {
		inv.protectedReason = infra.GetProtectedReason()
	}
	for _, invite := range infra.GetPendingInvites() {
		peer := invite.GetInvitedTenantId()
		if invite.GetDirection() == "received" {
			peer = invite.GetOwnerTenantId()
		}
		inv.add(containmentItem{Capability: containInvites, Service: "quartermaster", Kind: "cluster invite", ID: invite.GetId(), Name: invite.GetDirection() + ", other tenant " + dashIfEmpty(peer),
			ClusterID: invite.GetClusterId(), State: "pending", Action: "revoke"})
	}
	for _, token := range infra.GetEnrollmentTokens() {
		limit := "1"
		if token.UsageLimit != nil {
			limit = fmt.Sprint(token.GetUsageLimit())
		}
		inv.add(containmentItem{Capability: containEnrollmentTokens, Service: "quartermaster", Kind: "enrollment token", ID: token.GetId(), Name: token.GetName(), ClusterID: token.GetClusterId(),
			State: fmt.Sprintf("%s, used %d of %s, expires %s", token.GetKind(), token.GetUsageCount(), limit, dashIfEmpty(inspectTime(token.GetExpiresAt()))), Action: "revoke"})
	}
	for _, node := range infra.GetNodes() {
		if node.GetStatus() == quartermasterpb.NodeStatusEvicted || node.GetStatus() == quartermasterpb.NodeStatusRetired {
			continue
		}
		inv.add(containmentItem{Capability: containNodes, Service: "quartermaster", Kind: "self-hosted node", ID: node.GetNodeId(), Name: node.GetNodeName(), ClusterID: node.GetClusterId(),
			State: fmt.Sprintf("%s, last heartbeat %s", dashIfEmpty(node.GetStatus()), dashIfEmpty(inspectTime(node.GetLastHeartbeat()))), Action: "evict"})
	}
	for _, cluster := range infra.GetClusters() {
		if !cluster.GetIsActive() {
			continue
		}
		inv.add(containmentItem{Capability: containClusters, Service: "quartermaster", Kind: "private cluster", ID: cluster.GetClusterId(), Name: cluster.GetClusterName(), ClusterID: cluster.GetClusterId(),
			State: fmt.Sprintf("active, %s, used by %d other tenants", dashIfEmpty(cluster.GetDeploymentModel()), cluster.GetOtherTenants()), Action: "deactivate"})
	}
	for _, access := range infra.GetAccess() {
		inv.Access = append(inv.Access, containmentAccess{ClusterID: access.GetClusterId(), TenantID: access.GetTenantId(), Direction: access.GetDirection(), Source: access.GetAccessSource(),
			Status: access.GetSubscriptionStatus(), Active: access.GetIsActive(), PlatformOwned: access.GetPlatformOwnedCluster()})
	}
	inv.AccessTruncated = infra.GetAccessTruncated()
	for _, e := range infra.GetOperatorHistory() {
		inv.history = append(inv.history, inspectHistoryEntry{At: inspectTime(e.GetCreatedAt()), Action: e.GetAction(), TargetID: e.GetTargetId(), ActorID: e.GetActorUserId(), Reason: e.GetReason()})
	}
}

// collectContainmentWallets lists the tenant's wallets that have no blocklist
// entry. An existing entry keeps its reason and expiry.
func collectContainmentWallets(operator rpcContext, commodore containmentCommodore, tenantID string, inv *containmentInventory) {
	blocked := map[string]bool{}
	before := ""
	for {
		cctx, cancel := operator()
		page, err := commodore.AdminListBlocklistEntries(cctx, &commodorepb.AdminListBlocklistEntriesRequest{EntryType: string(blocklist.WalletAddress), Limit: operatorListPageSize, Before: before})
		cancel()
		if err != nil {
			inv.fail("list blocked wallets: %v", err)
			return
		}
		for _, entry := range page.GetEntries() {
			blocked[entry.GetValue()] = true
		}
		if !page.GetHasMore() {
			break
		}
		if next := page.GetNextCursor(); next == "" || next == before {
			inv.fail("list blocked wallets: listing did not advance past %q", before)
			return
		}
		before = page.GetNextCursor()
	}
	var addresses []string
	err := eachContainmentPage(operator, func(ctx context.Context, after string) (string, bool, error) {
		page, err := commodore.AdminListTenantUsers(ctx, &commodorepb.AdminListTenantUsersRequest{TenantId: tenantID, Limit: operatorListPageSize, AfterUserId: after})
		last := ""
		for _, user := range page.GetUsers() {
			last = user.GetUserId()
			for _, wallet := range user.GetWallets() {
				address, normErr := blocklist.Normalize(blocklist.WalletAddress, wallet.GetAddress())
				if normErr != nil {
					inv.fail("wallet of user %s: %v", last, normErr)
				} else if !blocked[address] && !slices.Contains(addresses, address) {
					addresses = append(addresses, address)
				}
			}
		}
		return last, page.GetHasMore(), err
	})
	if err != nil {
		inv.fail("list users: %v", err)
	}
	for _, address := range addresses {
		inv.add(containmentItem{Capability: containWallets, Service: "commodore", Kind: "wallet", ID: address, State: "not blocked", Action: "add to the platform blocklist"})
	}
}

// applyContainment performs one item and describes what the service did.
func applyContainment(ctx context.Context, svc containmentServices, tenantID, reason string, item containmentItem) (string, error) {
	account := &commodorepb.AdminTenantContainmentRequest{TenantId: tenantID, TargetId: item.ID, Reason: reason}
	infra := &quartermasterpb.AdminTenantInfrastructureChangeRequest{TenantId: tenantID, TargetId: item.ID, Reason: reason}
	changed := func(done string, result interface{ GetChanged() bool }, err error) (string, error) {
		if err != nil {
			return "", err
		}
		if !result.GetChanged() {
			return "already done", nil
		}
		return done, nil
	}
	switch item.Capability {
	case containSuspension:
		result, err := svc.commodore.AdminSuspendTenant(ctx, &commodorepb.AdminSuspendTenantRequest{TenantId: tenantID, Reason: reason})
		return changed("suspended", result, err)
	case containSessions:
		result, err := svc.commodore.AdminRevokeTenantSessions(ctx, &commodorepb.AdminRevokeTenantSessionsRequest{TenantId: tenantID, Reason: reason})
		return changed("revoked", result, err)
	case containAPITokens:
		result, err := svc.commodore.AdminRevokeTenantAPIToken(ctx, account)
		return changed("revoked", result, err)
	case containSigningKeys:
		result, err := svc.commodore.AdminRevokeTenantSigningKey(ctx, account)
		return changed("revoked, invalidation queued", result, err)
	case containStreams:
		result, err := svc.commodore.AdminBlockStream(ctx, &commodorepb.AdminStreamModerationRequest{Stream: item.ID, Reason: reason})
		return changed("blocked", result, err)
	case containPushTargets:
		result, err := svc.commodore.AdminDisableTenantPushTarget(ctx, account)
		return changed("disabled", result, err)
	case containWebhooks:
		result, err := svc.bosun.AdminDisableTenantWebhookEndpoint(ctx, &bosunpb.AdminDisableTenantWebhookEndpointRequest{TenantId: tenantID, EndpointId: item.ID, Reason: reason})
		return changed(fmt.Sprintf("disabled, %d queued deliveries withdrawn", result.GetSkippedDeliveries()), result, err)
	case containInvites:
		result, err := svc.quartermaster.AdminRevokeTenantClusterInvite(ctx, infra)
		return changed("revoked", result, err)
	case containEnrollmentTokens:
		result, err := svc.quartermaster.AdminRevokeTenantEnrollmentToken(ctx, infra)
		return changed("revoked", result, err)
	case containNodes:
		result, err := svc.quartermaster.AdminAuthorizeTenantNodeEviction(ctx, infra)
		if err != nil || !result.GetChanged() {
			return changed("", result, err)
		}
		if err = svc.evictNode(ctx, item.ClusterID, item.ID); err != nil {
			return "", err
		}
		return "evicted", nil
	case containClusters:
		result, err := svc.quartermaster.AdminDeactivateTenantCluster(ctx, infra)
		return changed("deactivated", result, err)
	case containWallets:
		_, err := svc.commodore.AdminAddBlocklistEntry(ctx, &commodorepb.AdminAddBlocklistEntryRequest{EntryType: string(blocklist.WalletAddress), Value: item.ID, Reason: reason, SourceTenantId: tenantID})
		if err != nil {
			return "", err
		}
		return "blocked", nil
	}
	return "", fmt.Errorf("unknown capability %q", strings.TrimSpace(item.Capability))
}
