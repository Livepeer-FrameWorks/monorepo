package graph

import (
	"context"
	"slices"
	"testing"

	"google.golang.org/grpc/codes"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/vektah/gqlparser/v2/ast"

	"frameworks/api_gateway/internal/middleware"
)

// matrixPrincipal authenticates as a user of tenant B with the given role and,
// for an API token, only the given scopes.
func matrixPrincipal(name, authType, role string, scopes ...string) idorAuthMode {
	return idorAuthMode{name: name, context: func(t *testing.T, ctx context.Context) context.Context {
		user := &middleware.UserContext{UserID: idorUserB, TenantID: idorTenantB, Role: role, Permissions: scopes}
		ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, authType)
		ctx = context.WithValue(ctx, ctxkeys.KeyUser, user)
		ctx = context.WithValue(ctx, ctxkeys.KeyUserID, user.UserID)
		ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, user.TenantID)
		ctx = context.WithValue(ctx, ctxkeys.KeyRole, role)
		ctx = context.WithValue(ctx, ctxkeys.KeyPermissions, scopes)
		if authType == "api_token" {
			return context.WithValue(ctx, ctxkeys.KeyAPITokenID, idorTokenIDB)
		}
		token, err := auth.GenerateJWT(idorUserB, idorTenantB, "b@example.test", role, idorJWTSecret)
		if err != nil {
			t.Fatalf("sign session: %v", err)
		}
		ctx = context.WithValue(ctx, ctxkeys.KeySessionID, "bbbbbbbb-6666-4666-8666-bbbbbbbbbbbb")
		return context.WithValue(ctx, ctxkeys.KeyJWTToken, token)
	}}
}

// Every mutation below is refused in Bridge, before any owning service is
// called, for each principal its class excludes, and reaches its service for
// the principal the class admits.
func TestMutationAuthorizationMatrix(t *testing.T) {
	allScopes := []string{
		"billing:read", "billing:write", "developer:read", "developer:write", "infrastructure:read", "infrastructure:write",
		"mcp:high-risk", "placement:read", "placement:write", "security:read", "security:write", "settings:write", "streams:read", "streams:write",
	}
	without := func(scope string) []string {
		return slices.DeleteFunc(slices.Clone(allScopes), func(s string) bool { return s == scope })
	}
	owner := matrixPrincipal("owner session", "jwt", "owner")
	member := matrixPrincipal("member session", "jwt", "member")
	wallet := matrixPrincipal("member wallet", "wallet", "member")
	ownerToken := matrixPrincipal("owner token with every scope", "api_token", "owner", allScopes...)
	memberToken := matrixPrincipal("member token with every scope", "api_token", "member", allScopes...)
	anonymous := idorAuthMode{name: "anonymous", context: func(_ *testing.T, ctx context.Context) context.Context { return ctx }}

	ownerOnly := func(scope string) []idorAuthMode {
		return []idorAuthMode{anonymous, member, wallet, memberToken, matrixPrincipal("owner token without "+scope, "api_token", "owner", without(scope)...)}
	}
	operatorOnly := []idorAuthMode{anonymous, owner, member, wallet, ownerToken, memberToken}
	classes := map[string]struct {
		mutations []string
		denied    []idorAuthMode
		admitted  *idorAuthMode
	}{
		"platform operator": {
			mutations: []string{
				"platformAdjustBalance", "platformAssignBillingTier", "platformPreviewBillingTier", "platformAssignBillingTierWithReview",
				"platformRefundInvoice", "platformDisableAutomaticTopup", "platformRecoverCheckout", "updateSubscriptionCustomTerms",
			},
			denied: operatorOnly,
		},
		"service token": {
			mutations: []string{"createBootstrapToken", "revokeBootstrapToken"},
			denied:    operatorOnly,
		},
		"billing": {
			mutations: []string{
				"createPayment", "changeBillingTier", "updateBillingDetails", "createStripeCheckout", "createMollieFirstPayment",
				"createMollieSubscription", "createStripeBillingPortal", "createCardTopup", "createCryptoTopup", "promoteToPaid", "enablePrepaidUsage",
				"setAutomaticTopup", "startCardVerification", "confirmFreeCancellation", "setMediaRetentionPolicy", "setVodOriginalPolicy",
			},
			denied: ownerOnly("billing:write"), admitted: &owner,
		},
		"infrastructure": {
			mutations: []string{
				"createEdgeCluster", "createEnrollmentToken", "updateClusterMarketplace", "createClusterInvite", "revokeClusterInvite",
				"approveClusterSubscription", "rejectClusterSubscription", "setNodeMode", "setNodeCapacity", "openMistAdminSession",
			},
			denied: ownerOnly("infrastructure:write"), admitted: &owner,
		},
		"tenant settings": {
			mutations: []string{"updateTenant", "setPreferredCluster"},
			denied:    ownerOnly("settings:write"), admitted: &owner,
		},
		"webhooks": {
			mutations: []string{
				"createWebhookEndpoint", "updateWebhookEndpoint", "deleteWebhookEndpoint", "enableWebhookEndpoint", "disableWebhookEndpoint",
				"rotateWebhookEndpointSecret", "testWebhookEndpoint", "replayWebhookDelivery", "replayWebhookDeliveries",
			},
			denied: ownerOnly("developer:write"), admitted: &owner,
		},
		"playback authorization": {
			mutations: []string{"createSigningKey", "revokeSigningKey", "setPlaybackPolicy", "testPlaybackAccess"},
			denied:    []idorAuthMode{anonymous, matrixPrincipal("owner token without streams:write", "api_token", "owner", without("streams:write")...)},
			admitted:  &member,
		},
		"credentials": {
			mutations: []string{"createDeveloperToken", "revokeDeveloperToken", "linkWallet", "unlinkWallet", "linkEmail"},
			denied:    []idorAuthMode{anonymous, ownerToken, memberToken},
			admitted:  &member,
		},
	}

	addr, rec := startIDORBackend(t)
	srv := newRealPathTestServer(idorServiceClients(t, addr))
	run := func(t *testing.T, field *ast.FieldDefinition, principal idorAuthMode) (answered bool, calls []string) {
		t.Helper()
		query, vars := idorFieldQuery(srv.schema, "mutation", field)
		if field.Name == "replayWebhookDeliveries" {
			vars["createdAfter"], vars["createdBefore"] = "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"
		}
		rec.reset(codes.NotFound)
		resp, _ := idorExecute(t, srv, principal, query, vars)
		for _, call := range rec.take() {
			calls = append(calls, call.method)
		}
		return idorAnswered(resp, field.Name), calls
	}
	for class, tc := range classes {
		for _, name := range tc.mutations {
			field := srv.schema.Mutation.Fields.ForName(name)
			if field == nil {
				t.Errorf("%s: schema has no mutation %s", class, name)
				continue
			}
			t.Run(class+"/"+name, func(t *testing.T) {
				for _, principal := range tc.denied {
					if answered, calls := run(t, field, principal); answered || len(calls) > 0 {
						t.Errorf("%s: answered = %t, downstream calls = %v; want a refusal without calls", principal.name, answered, calls)
					}
				}
				if tc.admitted != nil {
					if _, calls := run(t, field, *tc.admitted); len(calls) == 0 {
						t.Errorf("%s made no downstream call, so the refusals above prove nothing", tc.admitted.name)
					}
				}
			})
		}
	}
}
