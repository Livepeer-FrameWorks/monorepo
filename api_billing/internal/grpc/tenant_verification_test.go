package grpc

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
	"frameworks/api_billing/internal/stripe"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	stripelib "github.com/stripe/stripe-go/v85"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	tenantlimitspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/tenant_limits"
)

// Admission reports an unverified tenant to the media plane, and a verified
// one as not unverified.
// A suspension that a top-up cannot lift is marked as such.
func TestAdmissionStatusNamesAnEndedGrant(t *testing.T) {
	ended := mapTenantAdmissionStatus(tenantAdmissionData{BillingModel: "postpaid", GrantExpiresAt: sql.NullTime{Time: time.Now().Add(-time.Minute), Valid: true}})
	if !ended.GetIsSuspended() || !ended.GetGrantExpired() {
		t.Errorf("ended grant = %+v, want suspended and grant_expired", ended)
	}
	unpaid := mapTenantAdmissionStatus(tenantAdmissionData{BillingModel: "prepaid", SubscriptionStatus: "suspended"})
	if !unpaid.GetIsSuspended() || unpaid.GetGrantExpired() {
		t.Errorf("unpaid account = %+v, want suspended only", unpaid)
	}
}

func TestAdmissionStatusCarriesTrustLevel(t *testing.T) {
	if !mapTenantAdmissionStatus(tenantAdmissionData{BillingModel: "postpaid", TierName: "free"}).GetAccountUnverified() {
		t.Fatal("a tenant without verification is reported verified")
	}
	if mapTenantAdmissionStatus(tenantAdmissionData{BillingModel: "postpaid", TierName: "free", AccountVerified: true}).GetAccountUnverified() {
		t.Fatal("a verified tenant is reported unverified")
	}
	if !defaultTenantAdmissionStatus().GetAccountUnverified() {
		t.Fatal("a tenant without billing provisioning is reported verified")
	}
}

// An unverified tenant's viewers are capped to owner previews; a verified
// tenant keeps the full free tier.
func TestUnverifiedTenantViewerCap(t *testing.T) {
	free := &tenantlimitspb.TenantResourceLimits{MaxStreams: 3, MaxViewers: 200}
	if got := trustedTenantResourceLimits(free, false); got != free {
		t.Fatalf("verified limits changed to %v", got)
	}
	got := trustedTenantResourceLimits(free, true)
	if got.GetMaxStreams() != 3 || got.GetMaxViewers() != unverifiedPreviewViewers {
		t.Fatalf("unverified limits = %v, want 3 streams and %d viewers", got, unverifiedPreviewViewers)
	}
	if got := trustedTenantResourceLimits(nil, true); got.GetMaxViewers() != unverifiedPreviewViewers || got.GetMaxStreams() != 0 {
		t.Fatalf("unverified limits without a plan cap = %v", got)
	}
}

func TestVerificationReturnURLs(t *testing.T) {
	success, cancel, err := verificationReturnURLs("https://app.example.com", "", "")
	if err != nil || success != "https://app.example.com/account/verify?card=success" || cancel != "https://app.example.com/account/verify?card=cancelled" {
		t.Fatalf("default return URLs = %q %q %v", success, cancel, err)
	}
	if _, _, foreignErr := verificationReturnURLs("https://app.example.com", "https://evil.example.net/x", ""); foreignErr == nil {
		t.Fatal("a foreign return URL was accepted")
	}
	if _, _, relativeErr := verificationReturnURLs("https://app.example.com", "//evil.example.net/x", ""); relativeErr == nil {
		t.Fatal("a scheme-relative return URL was accepted")
	}
	success, _, err = verificationReturnURLs("https://app.example.com", "/streams?verified=1", "")
	if err != nil || success != "https://app.example.com/streams?verified=1" {
		t.Fatalf("root-relative return URL = %q %v", success, err)
	}
}

// An operator reads every card fingerprint that verified a tenant, so a
// --block suspension can blocklist them; a tenant never gets them.
func TestAdminListTenantCardFingerprints(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	server := &PurserServer{db: db, logger: logging.NewLogger()}
	const tenantID = "7b6f2d2e-3c1a-4f55-9f0e-8a1d2b3c4d5e"

	tenantCtx := context.WithValue(context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyTenantID, tenantID)
	if _, denied := server.AdminListTenantCardFingerprints(tenantCtx, &purserpb.AdminListTenantCardFingerprintsRequest{TenantId: tenantID}); status.Code(denied) != codes.PermissionDenied {
		t.Fatalf("tenant call = %v, want PermissionDenied", denied)
	}

	mock.ExpectQuery(`ListTenantVerifiedCardFingerprints`).WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"fingerprint"}).AddRow("fp_current").AddRow("fp_earlier"))
	operator := context.WithValue(context.WithValue(context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "operator"), ctxkeys.KeyPlatformOperator, true)
	response, err := server.AdminListTenantCardFingerprints(operator, &purserpb.AdminListTenantCardFingerprintsRequest{TenantId: tenantID})
	if err != nil {
		t.Fatal(err)
	}
	if got := response.GetCardFingerprints(); len(got) != 2 || got[0] != "fp_current" || got[1] != "fp_earlier" {
		t.Fatalf("fingerprints = %v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

type walletOwnerCommodore struct{ *recordingCommodoreCache }

func (walletOwnerCommodore) GetTenantPrimaryUser(context.Context, string) (*commodorepb.GetTenantPrimaryUserResponse, error) {
	return nil, status.Error(codes.NotFound, "no users found for tenant")
}

type cardVerificationStripe struct {
	clusterPriceStripeClient
	customer stripe.CustomerInfo
}

func (c *cardVerificationStripe) CreateOrGetCustomer(_ context.Context, info stripe.CustomerInfo) (*stripelib.Customer, error) {
	c.customer = info
	return &stripelib.Customer{ID: "cus_wallet"}, nil
}

func (*cardVerificationStripe) CreateVerificationCheckoutSession(context.Context, stripe.VerificationCheckoutParams) (*stripelib.CheckoutSession, error) {
	return &stripelib.CheckoutSession{ID: "cs_wallet", URL: "https://checkout.example/cs_wallet"}, nil
}

// A wallet account has no user with an email. It verifies by card like any
// other account: Stripe gets a customer named after the tenant, without one.
func TestStartCardVerificationForWalletOwnerWithoutEmail(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	appconfigtest.Set(t, "WEBAPP_PUBLIC_URL", "https://app.example.test")
	const tenantID = "7b6f2d2e-3c1a-4f55-9f0e-8a1d2b3c4d5e"
	client := &cardVerificationStripe{}
	server := &PurserServer{db: db, logger: logging.NewLogger(), stripeClient: client, commodoreClient: walletOwnerCommodore{}}
	mock.ExpectQuery(`GetTenantVerification`).WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}))
	mock.ExpectQuery(`GetTenantVerificationEvidence`).WillReturnRows(sqlmock.NewRows([]string{"method"}).AddRow(""))

	response, err := server.StartCardVerification(context.Background(), &purserpb.StartCardVerificationRequest{TenantId: tenantID})
	if err != nil {
		t.Fatalf("StartCardVerification = %v, want a checkout for a wallet owner without email", err)
	}
	if response.GetCheckoutUrl() == "" || client.customer.TenantID != tenantID || client.customer.Email != "" || client.customer.Name == "" {
		t.Fatalf("checkout %q for customer %+v", response.GetCheckoutUrl(), client.customer)
	}
}

// The review of verifications without evidence is for operators, and its total
// also counts the tenants past the limit.
func TestAdminListTenantVerificationsWithoutEvidence(t *testing.T) {
	server, mock := newReadServer(t, true)
	const tenantID = "7b6f2d2e-3c1a-4f55-9f0e-8a1d2b3c4d5e"
	req := &purserpb.AdminListTenantVerificationsWithoutEvidenceRequest{Limit: 1}
	tenantCtx := context.WithValue(context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyTenantID, tenantID)
	if _, denied := server.AdminListTenantVerificationsWithoutEvidence(tenantCtx, req); status.Code(denied) != codes.PermissionDenied {
		t.Fatalf("tenant call = %v, want PermissionDenied", denied)
	}
	operator := context.WithValue(context.WithValue(context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "operator"), ctxkeys.KeyPlatformOperator, true)
	if _, err := server.AdminListTenantVerificationsWithoutEvidence(operator, &purserpb.AdminListTenantVerificationsWithoutEvidenceRequest{Limit: -1}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("negative limit = %v, want InvalidArgument", err)
	}
	mock.ExpectQuery(`ListTenantVerificationsWithoutEvidence`).WithArgs(int32(1)).
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "verified_at", "tier_name", "billing_model", "subscription_status", "balance_cents", "closed", "total"}).
			AddRow(tenantID, time.Unix(1700000000, 0), "payg", "prepaid", "active", int64(0), false, int64(4)))
	resp, err := server.AdminListTenantVerificationsWithoutEvidence(operator, req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetTotal() != 4 || len(resp.GetTenants()) != 1 || resp.GetTenants()[0].GetTenantId() != tenantID || resp.GetTenants()[0].GetTierName() != "payg" {
		t.Fatalf("review = %+v", resp)
	}
}
