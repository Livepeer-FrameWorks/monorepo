package grpc

import (
	"context"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate"

	grpcpkg "google.golang.org/grpc"
)

// suspensionGuardedMethods start a payment, a checkout or a verification for a
// tenant, or give it a tier, a balance account or cluster access. An operator
// suspension refuses them for every caller, services included.
//
// Methods left out on purpose: reads, invoices and billing documents; paying
// an existing invoice (CreatePayment, CreateBillingPortalSession); cancelling;
// ledger entries for usage and settled payments; operator Admin methods.
// SettleX402Payment checks the suspension itself, after it has looked for a
// settlement made earlier.
var suspensionGuardedMethods = map[string]struct{}{
	purserpb.SubscriptionService_CreateSubscription_FullMethodName:                      {},
	purserpb.SubscriptionService_UpdateSubscription_FullMethodName:                      {},
	purserpb.SubscriptionService_UpdateSubscriptionWithEntitlementReview_FullMethodName: {},
	purserpb.ClusterPricingService_CreateClusterSubscription_FullMethodName:             {},
	purserpb.ClusterPricingService_SetClusterPricing_FullMethodName:                     {},
	purserpb.PrepaidService_InitializePrepaidAccount_FullMethodName:                     {},
	purserpb.PrepaidService_InitializePostpaidAccount_FullMethodName:                    {},
	purserpb.PrepaidService_EnsureFreeAccount_FullMethodName:                            {},
	purserpb.PrepaidService_EnablePrepaidUsage_FullMethodName:                           {},
	purserpb.PrepaidService_CreateCardTopup_FullMethodName:                              {},
	purserpb.PrepaidService_CreateCryptoTopup_FullMethodName:                            {},
	purserpb.PrepaidService_PromoteToPaid_FullMethodName:                                {},
	purserpb.PrepaidService_ChangeBillingTier_FullMethodName:                            {},
	purserpb.PrepaidService_StartCardVerification_FullMethodName:                        {},
	purserpb.PrepaidService_SetAutomaticTopup_FullMethodName:                            {},
	purserpb.StripeService_CreateCheckoutSession_FullMethodName:                         {},
	purserpb.MollieService_CreateFirstPayment_FullMethodName:                            {},
	purserpb.MollieService_CreateMollieSubscription_FullMethodName:                      {},
	purserpb.X402Service_GetPaymentRequirements_FullMethodName:                          {},
	purserpb.X402Service_VerifyX402Payment_FullMethodName:                               {},
	purserpb.X402Service_GetTenantX402Address_FullMethodName:                            {},
}

// tenantSuspensionInterceptor refuses suspensionGuardedMethods for a suspended
// tenant, and while the tenant's state cannot be read. A request that names no
// tenant is checked against the tenant of the call; one without either is left
// to its handler.
func tenantSuspensionInterceptor(tenants *tenantstate.Guard) grpcpkg.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpcpkg.UnaryServerInfo, handler grpcpkg.UnaryHandler) (any, error) {
		if _, guarded := suspensionGuardedMethods[info.FullMethod]; !guarded {
			return handler(ctx, req)
		}
		if topup, ok := req.(*purserpb.SetAutomaticTopupRequest); ok && !topup.GetEnabled() {
			return handler(ctx, req)
		}
		tenantID := ""
		if bound, ok := req.(tenantBoundRequest); ok {
			tenantID = strings.TrimSpace(bound.GetTenantId())
		}
		if tenantID == "" {
			tenantID = strings.TrimSpace(ctxkeys.GetTenantID(ctx))
		}
		if tenantID == "" {
			return handler(ctx, req)
		}
		if err := tenants.Require(ctx, tenantID); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}
