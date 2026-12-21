package grpc

import (
	"context"
	"errors"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate/tenantstatetest"

	grpcpkg "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSuspendedTenantPurserMatrix(t *testing.T) {
	const tenant = "tenant-1"
	refused := []struct {
		method string
		req    any
	}{
		{purserpb.SubscriptionService_CreateSubscription_FullMethodName, &purserpb.CreateSubscriptionRequest{TenantId: tenant}},
		{purserpb.SubscriptionService_UpdateSubscription_FullMethodName, &purserpb.UpdateSubscriptionRequest{TenantId: tenant}},
		{purserpb.SubscriptionService_UpdateSubscriptionWithEntitlementReview_FullMethodName, &purserpb.UpdateSubscriptionRequest{TenantId: tenant}},
		{purserpb.ClusterPricingService_CreateClusterSubscription_FullMethodName, &purserpb.CreateClusterSubscriptionRequest{TenantId: tenant}},
		{purserpb.ClusterPricingService_SetClusterPricing_FullMethodName, &purserpb.SetClusterPricingRequest{}},
		{purserpb.PrepaidService_InitializePrepaidAccount_FullMethodName, &purserpb.InitializePrepaidAccountRequest{TenantId: tenant}},
		{purserpb.PrepaidService_InitializePostpaidAccount_FullMethodName, &purserpb.InitializePostpaidAccountRequest{TenantId: tenant}},
		{purserpb.PrepaidService_EnsureFreeAccount_FullMethodName, &purserpb.InitializePostpaidAccountRequest{TenantId: tenant}},
		{purserpb.PrepaidService_EnablePrepaidUsage_FullMethodName, &purserpb.EnablePrepaidUsageRequest{TenantId: tenant}},
		{purserpb.PrepaidService_CreateCardTopup_FullMethodName, &purserpb.CreateCardTopupRequest{TenantId: tenant}},
		{purserpb.PrepaidService_CreateCryptoTopup_FullMethodName, &purserpb.CreateCryptoTopupRequest{TenantId: tenant}},
		{purserpb.PrepaidService_PromoteToPaid_FullMethodName, &purserpb.PromoteToPaidRequest{TenantId: tenant}},
		{purserpb.PrepaidService_ChangeBillingTier_FullMethodName, &purserpb.ChangeBillingTierRequest{TenantId: tenant}},
		{purserpb.PrepaidService_StartCardVerification_FullMethodName, &purserpb.StartCardVerificationRequest{TenantId: tenant}},
		{purserpb.PrepaidService_SetAutomaticTopup_FullMethodName, &purserpb.SetAutomaticTopupRequest{TenantId: tenant, Enabled: true}},
		{purserpb.StripeService_CreateCheckoutSession_FullMethodName, &purserpb.CreateStripeCheckoutRequest{TenantId: tenant}},
		{purserpb.MollieService_CreateFirstPayment_FullMethodName, &purserpb.CreateMollieFirstPaymentRequest{TenantId: tenant}},
		{purserpb.MollieService_CreateMollieSubscription_FullMethodName, &purserpb.CreateMollieSubscriptionRequest{TenantId: tenant}},
		{purserpb.X402Service_GetPaymentRequirements_FullMethodName, &purserpb.GetPaymentRequirementsRequest{TenantId: tenant}},
		{purserpb.X402Service_VerifyX402Payment_FullMethodName, &purserpb.VerifyX402PaymentRequest{TenantId: tenant}},
		{purserpb.X402Service_GetTenantX402Address_FullMethodName, &purserpb.GetTenantX402AddressRequest{TenantId: tenant}},
	}
	allowed := []struct {
		method string
		req    any
	}{
		{purserpb.InvoiceService_ListInvoices_FullMethodName, &purserpb.ListInvoicesRequest{TenantId: tenant}},
		{purserpb.InvoiceService_GetBillingDocument_FullMethodName, &purserpb.GetBillingDocumentRequest{TenantId: tenant}},
		{purserpb.BillingService_GetTenantAdmissionStatus_FullMethodName, &purserpb.GetTenantAdmissionStatusRequest{TenantId: tenant}},
		{purserpb.PaymentService_CreatePayment_FullMethodName, &purserpb.PaymentRequest{InvoiceId: "invoice-1"}},
		{purserpb.StripeService_CreateBillingPortalSession_FullMethodName, &purserpb.CreateBillingPortalRequest{TenantId: tenant}},
		{purserpb.PrepaidService_SetAutomaticTopup_FullMethodName, &purserpb.SetAutomaticTopupRequest{TenantId: tenant}},
		{purserpb.PrepaidService_ConfirmFreeCancellation_FullMethodName, &purserpb.ConfirmFreeCancellationRequest{TenantId: tenant}},
		{purserpb.PrepaidService_DeductBalance_FullMethodName, &purserpb.DeductBalanceRequest{TenantId: tenant}},
		// The handler decides: it reports a settlement made before the suspension.
		{purserpb.X402Service_SettleX402Payment_FullMethodName, &purserpb.SettleX402PaymentRequest{TenantId: tenant}},
		{purserpb.X402Service_CompleteX402MutationResult_FullMethodName, &purserpb.CompleteX402MutationResultRequest{TenantId: tenant}},
		// Another tenant is unaffected.
		{purserpb.StripeService_CreateCheckoutSession_FullMethodName, &purserpb.CreateStripeCheckoutRequest{TenantId: "tenant-2"}},
	}
	call := func(states *tenantstatetest.Reader, method string, req any) (bool, error) {
		ran := false
		ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
		ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, tenant)
		_, err := tenantSuspensionInterceptor(states.Guard())(ctx, req, &grpcpkg.UnaryServerInfo{FullMethod: method},
			func(context.Context, any) (any, error) { ran = true; return nil, nil })
		return ran, err
	}
	for _, tc := range refused {
		t.Run("refused"+tc.method, func(t *testing.T) {
			if ran, err := call(new(tenantstatetest.Reader).Suspend(tenant), tc.method, tc.req); ran || !grpcutil.IsAccountSuspended(err) {
				t.Fatalf("suspended tenant: handler ran = %v, err = %v; want ACCOUNT_SUSPENDED", ran, err)
			}
			if ran, err := call(new(tenantstatetest.Reader).Fail(errors.New("down")), tc.method, tc.req); ran || status.Code(err) != codes.Unavailable {
				t.Fatalf("unreadable state: handler ran = %v, err = %v; want Unavailable", ran, err)
			}
			if ran, err := call(new(tenantstatetest.Reader), tc.method, tc.req); !ran || err != nil {
				t.Fatalf("active tenant: handler ran = %v, err = %v", ran, err)
			}
		})
	}
	for _, tc := range allowed {
		t.Run("allowed"+tc.method, func(t *testing.T) {
			if ran, err := call(new(tenantstatetest.Reader).Suspend(tenant), tc.method, tc.req); !ran || err != nil {
				t.Fatalf("handler ran = %v, err = %v; want the call served", ran, err)
			}
		})
	}
}
