package grpc

import (
	"testing"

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
