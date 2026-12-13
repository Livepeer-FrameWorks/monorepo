package grpc

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	tenantlimitspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/tenant_limits"
)

// Admission reports an unverified tenant to the media plane, and a verified
// one as not unverified.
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
