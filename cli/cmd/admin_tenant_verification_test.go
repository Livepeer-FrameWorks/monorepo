package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

type fakeTenantVerificationClient struct {
	set *purserpb.AdminSetTenantVerificationRequest
}

func (f *fakeTenantVerificationClient) GetTenantVerification(context.Context, *purserpb.GetTenantVerificationRequest) (*purserpb.TenantVerification, error) {
	return &purserpb.TenantVerification{}, nil
}

func (f *fakeTenantVerificationClient) AdminSetTenantVerification(_ context.Context, req *purserpb.AdminSetTenantVerificationRequest) (*purserpb.TenantVerification, error) {
	f.set = req
	return &purserpb.TenantVerification{TenantId: req.GetTenantId(), Verified: req.GetVerified(), Method: "operator", OperatorHold: !req.GetVerified(),
		History: []*purserpb.TenantVerificationEvent{{Outcome: "verified", Method: "operator", ActorKind: "operator", ActorId: "op-1", Reason: req.GetReason()}}}, nil
}

// An operator verify sends the reason to Purser and prints the audit.
func TestRunSetTenantVerificationRecordsReason(t *testing.T) {
	client := &fakeTenantVerificationClient{}
	var out bytes.Buffer
	if err := runSetTenantVerification(context.Background(), &out, client, "7b6f2d2e-3c1a-4f55-9f0e-8a1d2b3c4d5e", true, "known customer", false); err != nil {
		t.Fatal(err)
	}
	if !client.set.GetVerified() || client.set.GetReason() != "known customer" {
		t.Fatalf("request = %+v", client.set)
	}
	for _, want := range []string{"Tenant verified", "Verification: verified by operator", "known customer"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestRunSetTenantVerificationUnverifyHolds(t *testing.T) {
	client := &fakeTenantVerificationClient{}
	var out bytes.Buffer
	if err := runSetTenantVerification(context.Background(), &out, client, "7b6f2d2e-3c1a-4f55-9f0e-8a1d2b3c4d5e", false, "abuse report", false); err != nil {
		t.Fatal(err)
	}
	if client.set.GetVerified() || !strings.Contains(out.String(), "Operator hold: yes") {
		t.Fatalf("unverify output:\n%s", out.String())
	}
}
