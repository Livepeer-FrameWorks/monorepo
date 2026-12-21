package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

type fakeVerificationReviewClient struct {
	req  *purserpb.AdminListTenantVerificationsWithoutEvidenceRequest
	resp *purserpb.AdminListTenantVerificationsWithoutEvidenceResponse
}

func (f *fakeVerificationReviewClient) AdminListTenantVerificationsWithoutEvidence(_ context.Context, req *purserpb.AdminListTenantVerificationsWithoutEvidenceRequest) (*purserpb.AdminListTenantVerificationsWithoutEvidenceResponse, error) {
	f.req = req
	return f.resp, nil
}

func TestRunTenantVerificationReviewCountsAndLists(t *testing.T) {
	client := &fakeVerificationReviewClient{resp: &purserpb.AdminListTenantVerificationsWithoutEvidenceResponse{
		Total: 3,
		Tenants: []*purserpb.TenantVerificationWithoutEvidence{
			{TenantId: "7b6f2d2e-3c1a-4f55-9f0e-8a1d2b3c4d5e", TierName: "payg", BillingModel: "prepaid", SubscriptionStatus: "active"},
			{TenantId: "7b6f2d2e-3c1a-4f55-9f0e-8a1d2b3c4d5f", Closed: true},
		},
	}}
	var out bytes.Buffer
	if err := runTenantVerificationReview(context.Background(), &out, client, "", 2, false); err != nil {
		t.Fatal(err)
	}
	if client.req.GetLimit() != 2 {
		t.Fatalf("limit = %d, want 2", client.req.GetLimit())
	}
	for _, want := range []string{"grant (3)", "tenant=7b6f2d2e-3c1a-4f55-9f0e-8a1d2b3c4d5e", "plan=payg/prepaid (active) balance=EUR 0.00", "plan=none balance=EUR 0.00 closed", "Showing 2 of 3"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	if err := runTenantVerificationReview(context.Background(), &out, client, "", 0, true); err != nil || !strings.Contains(out.String(), `"total"`) {
		t.Fatalf("JSON output = %v\n%s", err, out.String())
	}
	if err := runTenantVerificationReview(context.Background(), &out, client, "", -1, false); err == nil {
		t.Fatal("a negative limit was accepted")
	}
}

func TestRunTenantVerificationReviewWithoutTenants(t *testing.T) {
	var out bytes.Buffer
	client := &fakeVerificationReviewClient{resp: &purserpb.AdminListTenantVerificationsWithoutEvidenceResponse{}}
	if err := runTenantVerificationReview(context.Background(), &out, client, "", 0, false); err != nil || !strings.Contains(out.String(), "Every tenant verified by a paid tier") {
		t.Fatalf("empty review = %v\n%s", err, out.String())
	}
}
