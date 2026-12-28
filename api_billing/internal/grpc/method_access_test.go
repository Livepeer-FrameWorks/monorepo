package grpc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate/tenantstatetest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	grpcpkg "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestPurserMethodsKeepCustomersApart(t *testing.T) {
	recorder := &methodaccess.Recorder{}
	server := grpcpkg.NewServer(grpcpkg.ChainUnaryInterceptor(append(purserUnaryInterceptors(GRPCServerConfig{
		DB: recorder.DB(), Logger: logging.NewLogger(), ServiceToken: methodaccess.ServiceToken(), JWTSecret: methodaccess.JWTSecret(),
		ValidateSession: methodaccess.ValidateSession, TenantStates: new(tenantstatetest.Reader).Guard(),
	}), methodaccess.Recover)...))
	registerPurserServices(server, &PurserServer{db: recorder.DB(), logger: logging.NewLogger()})

	methodaccess.Run(t, methodaccess.Check{
		Server: server, Audience: "purser", Recorder: recorder, MaxListed: 73,
		Requests: map[string]proto.Message{
			purserpb.PrepaidService_GetPendingTopup_FullMethodName: &purserpb.GetPendingTopupRequest{Lookup: &purserpb.GetPendingTopupRequest_TopupId{TopupId: methodaccess.ObjectID}},
		},
		Proofs: map[string]func(*testing.T){
			erasurepb.TenantErasureService_EraseTenantData_FullMethodName:     TestEraseTenantDataRefusesEveryCustomer,
			purserpb.BillingService_GetTenantAdmissionStatus_FullMethodName:   TestAdmissionStatusForAPayingViewer,
			purserpb.PaymentService_CreatePayment_FullMethodName:              TestCreatePaymentRejectsSettledAndForeignInvoices,
			purserpb.ClusterPricingService_SetClusterPricing_FullMethodName:   TestSetClusterPricingAuthorizationOverWire,
			purserpb.ClusterPricingService_ListClusterPricings_FullMethodName: TestListClusterPricingsStaysWithTheCallersClusters,
		},
		Listed: []methodaccess.Listed{
			{Kind: methodaccess.ServiceOnly, Reason: "calls of Commodore while it carries an account erasure out", Methods: []string{
				erasurepb.TenantErasureService_EraseOutsideSystem_FullMethodName,
				erasurepb.TenantErasureService_ListTenantAddresses_FullMethodName,
			}},
			{Kind: methodaccess.ServiceOnly, Reason: "called by other services with the service token; purserServiceOnlyMethods refuses every user token", Methods: purserServiceOnlyMethods()},
			{Kind: methodaccess.OperatorOnly, Reason: "platform billing administration and ledger changes for any tenant", Methods: []string{
				erasurepb.TenantErasureService_CountTenantData_FullMethodName,
				"/purser.BillingService/AdminAcknowledgeBillingTaxReview",
				"/purser.BillingService/AdminFinancialAuditPage",
				"/purser.BillingService/AdminListBillingTaxReviews",
				"/purser.BillingService/CommitMediaRecoveryExpiry",
				"/purser.BillingService/CreateBillingTier",
				"/purser.BillingService/DiagnoseBilling",
				"/purser.BillingService/DiagnoseWallets",
				"/purser.BillingService/DiagnoseX402",
				"/purser.BillingService/GetMediaRecoveryStatus",
				"/purser.BillingService/ListTenantBillingSnapshots",
				"/purser.BillingService/UpdateBillingTier",
				"/purser.ClusterPricingService/AdminDiagnoseClusterPricing",
				"/purser.ClusterPricingService/AdminListUnsubscribedClusterBilling",
				"/purser.CryptoSweepService/BroadcastCryptoSweep",
				"/purser.CryptoSweepService/GetCryptoReadiness",
				"/purser.CryptoSweepService/PlanCryptoSweep",
				"/purser.CryptoSweepService/ReconcileCryptoSweep",
				"/purser.CryptoSweepService/ReleaseCryptoSweep",
				"/purser.CryptoSweepService/ResolveX402MutationResult",
				"/purser.CryptoSweepService/RotateCryptoDepositKey",
				"/purser.PrepaidService/AdjustBalance",
				"/purser.PrepaidService/AdminAssignTier",
				"/purser.PrepaidService/AdminAssignTierWithReview",
				"/purser.PrepaidService/AdminDisableAutomaticTopup",
				"/purser.PrepaidService/AdminGetBillingGrant",
				"/purser.PrepaidService/AdminGetInvoiceRefund",
				"/purser.PrepaidService/AdminListBillingGrants",
				"/purser.PrepaidService/AdminListCheckoutRecovery",
				"/purser.PrepaidService/AdminListPaidTenants",
				"/purser.PrepaidService/AdminListPrepaidDoubleCharges",
				"/purser.PrepaidService/AdminListTenantCardFingerprints",
				"/purser.PrepaidService/AdminListTenantVerificationsWithoutEvidence",
				"/purser.PrepaidService/AdminRecordInvoicePayment",
				"/purser.PrepaidService/AdminRecoverCheckout",
				"/purser.PrepaidService/AdminRecoverTierDowngrade",
				"/purser.PrepaidService/AdminRecoverTierUpgrade",
				"/purser.PrepaidService/AdminRefundInvoice",
				"/purser.PrepaidService/AdminResendFreeFallbackNotice",
				"/purser.PrepaidService/AdminResendOperatorGrantNotice",
				"/purser.PrepaidService/AdminResolveAutomaticTopup",
				"/purser.PrepaidService/AdminRetainDeliveredCheckout",
				"/purser.PrepaidService/AdminRetryProviderWebhook",
				"/purser.PrepaidService/AdminRevokeBillingGrant",
				"/purser.PrepaidService/AdminSetBillingGrant",
				"/purser.PrepaidService/AdminSetTenantVerification",
				"/purser.PrepaidService/DeductBalance",
				"/purser.PrepaidService/EnsureFreeAccount",
				"/purser.PrepaidService/InitializePostpaidAccount",
				"/purser.PrepaidService/InitializePrepaidAccount",
				"/purser.PrepaidService/InitializePrepaidBalance",
				"/purser.PrepaidService/PreviewAdminAssignTier",
				"/purser.PrepaidService/TopupBalance",
				"/purser.StripeService/SyncSubscription",
				"/purser.SubscriptionService/CreateSubscription",
				"/purser.SubscriptionService/UpdateSubscriptionWithEntitlementReview",
			}},
			{Kind: methodaccess.Public, Reason: "the platform's price list", Methods: []string{
				purserpb.BillingService_GetBillingTier_FullMethodName,
				purserpb.BillingService_GetBillingTiers_FullMethodName,
				purserpb.BillingService_ListMeterDefinitions_FullMethodName,
			}},
			{Kind: methodaccess.Public, Reason: "the payment methods the platform accepts, the same for every tenant", Methods: []string{
				purserpb.PaymentService_GetPaymentMethods_FullMethodName,
			}},
			{Kind: methodaccess.Public, Reason: "the price a cluster asks of every tenant that considers it, without the Stripe IDs of another owner", Methods: []string{
				purserpb.ClusterPricingService_GetClusterPricing_FullMethodName,
				purserpb.ClusterPricingService_GetClustersPricingBatch_FullMethodName,
				purserpb.ClusterPricingService_ListMarketplaceClusterPricings_FullMethodName,
			}},
		},
	})
}

type ownedClustersQuartermaster struct {
	commercialQuartermasterStub
	owners []string
}

func (s *ownedClustersQuartermaster) ListClustersByOwner(_ context.Context, ownerTenantID string, _ *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClustersResponse, error) {
	s.owners = append(s.owners, ownerTenantID)
	return &quartermasterpb.ListClustersResponse{}, nil
}

func TestListClusterPricingsStaysWithTheCallersClusters(t *testing.T) {
	call := func(authType, requested string, operator bool) ([]string, *methodaccess.Recorder, error) {
		quartermaster, recorder := &ownedClustersQuartermaster{}, &methodaccess.Recorder{}
		ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, authType)
		ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, methodaccess.TenantA)
		ctx = context.WithValue(ctx, ctxkeys.KeyPlatformOperator, operator)
		server := &PurserServer{db: recorder.DB(), logger: logging.NewLogger(), quartermasterClient: quartermaster}
		_, err := server.ListClusterPricings(ctx, &purserpb.ListClusterPricingsRequest{OwnerTenantId: requested})
		return quartermaster.owners, recorder, err
	}

	if owners, _, err := call("jwt", "", false); err != nil || len(owners) != 1 || owners[0] != methodaccess.TenantA {
		t.Errorf("customer without an owner listed clusters of %q, err %v; want its own", owners, err)
	}
	if owners, _, err := call("jwt", methodaccess.TenantB, false); status.Code(err) != codes.PermissionDenied || len(owners) != 0 {
		t.Errorf("customer A for owner B: clusters of %q, err %v; want PermissionDenied", owners, err)
	}
	for name, operator := range map[string]bool{"service": false, "jwt": true} {
		if _, recorder, _ := call(name, "", operator); recorder.Statements() != 1 {
			t.Errorf("%s call without an owner no longer lists every cluster", name)
		}
	}
}

func TestGetPendingTopupIsLimitedToTheCallersTenant(t *testing.T) {
	requests := map[string]*purserpb.GetPendingTopupRequest{
		"GetPendingTopupByID":       {Lookup: &purserpb.GetPendingTopupRequest_TopupId{TopupId: methodaccess.ObjectID}},
		"GetPendingTopupByCheckout": {Lookup: &purserpb.GetPendingTopupRequest_CheckoutId{CheckoutId: "cs_1"}, Provider: "stripe"},
	}
	lookups := map[string][]driver.Value{
		"GetPendingTopupByID":       {methodaccess.ObjectID},
		"GetPendingTopupByCheckout": {"stripe", "cs_1"},
	}
	callers := map[string]struct {
		authType string
		operator bool
		enforce  bool
		tenant   string
	}{
		"customer":  {authType: "jwt", enforce: true, tenant: methodaccess.TenantA},
		"API token": {authType: "api_token", operator: true, enforce: true, tenant: methodaccess.TenantA},
		"operator":  {authType: "jwt", operator: true},
		"service":   {authType: "service"},
	}
	for query, request := range requests {
		for name, caller := range callers {
			t.Run(query+"/"+name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				mock.ExpectQuery("-- name: " + query + " ").WithArgs(append(slices.Clone(lookups[query]), caller.enforce, caller.tenant)...).WillReturnError(sql.ErrNoRows)
				ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, caller.authType)
				ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, methodaccess.TenantA)
				ctx = context.WithValue(ctx, ctxkeys.KeyPlatformOperator, caller.operator)
				_, err = (&PurserServer{db: db, logger: logging.NewLogger()}).GetPendingTopup(ctx, request)
				if status.Code(err) != codes.NotFound {
					t.Fatalf("err = %v, want NotFound", err)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
