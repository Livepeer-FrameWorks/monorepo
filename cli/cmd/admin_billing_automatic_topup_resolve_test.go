package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

type automaticTopupResolveClient struct {
	fakeAdminBillingClient
	req *purserpb.AdminResolveAutomaticTopupRequest
}

func (f *automaticTopupResolveClient) AdminResolveAutomaticTopup(_ context.Context, req *purserpb.AdminResolveAutomaticTopupRequest) (*purserpb.AdminResolveAutomaticTopupResponse, error) {
	f.req = req
	return &purserpb.AdminResolveAutomaticTopupResponse{AttemptId: "attempt-1", Outcome: "held", ProviderPaymentId: "pi_held", Detail: "Stripe reports the payment as processing."}, nil
}

func TestAutomaticTopupResolveSendsTheReasonAndPrintsStripesAnswer(t *testing.T) {
	target := billingTenantTarget{TenantID: "7b6f2d2e-3c1a-4f55-9f0e-8a1d2b3c4d5e"}
	client := &automaticTopupResolveClient{}
	if err := runAutomaticTopupResolve(context.Background(), &bytes.Buffer{}, client, nil, "", target, " ", false); err == nil || client.req != nil {
		t.Fatalf("a resolution without a reason was sent (err %v)", err)
	}
	if err := runAutomaticTopupResolve(context.Background(), &bytes.Buffer{}, client, nil, "", target, strings.Repeat("é", 1025), false); err == nil || client.req != nil {
		t.Fatalf("a resolution with a 1025-character reason was sent (err %v)", err)
	}
	var out bytes.Buffer
	if err := runAutomaticTopupResolve(context.Background(), &out, client, nil, "", target, "customer confirmed", false); err != nil {
		t.Fatal(err)
	}
	if client.req.GetTenantId() != target.TenantID || client.req.GetReason() != "customer confirmed" {
		t.Fatalf("sent %+v", client.req)
	}
	for _, want := range []string{"Attempt: attempt-1", "Outcome: held", "Stripe payment: pi_held", "Stripe reports the payment as processing."} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}
