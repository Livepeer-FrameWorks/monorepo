package cmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeUnsubscribedClusterBilling struct {
	req  *purserpb.AdminListUnsubscribedClusterBillingRequest
	jwt  string
	resp *purserpb.AdminListUnsubscribedClusterBillingResponse
	err  error
}

func (f *fakeUnsubscribedClusterBilling) AdminListUnsubscribedClusterBilling(ctx context.Context, req *purserpb.AdminListUnsubscribedClusterBillingRequest) (*purserpb.AdminListUnsubscribedClusterBillingResponse, error) {
	f.req, f.jwt = req, ctxkeys.GetJWTToken(ctx)
	return f.resp, f.err
}

func TestUnsubscribedClusterBillingDiagnoseListsBillingWithoutAccess(t *testing.T) {
	activated := timestamppb.New(time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC))
	client := &fakeUnsubscribedClusterBilling{resp: &purserpb.AdminListUnsubscribedClusterBillingResponse{
		Checked: 7, Truncated: true, UncheckedTenantIds: []string{"tenant-unread"},
		Subscriptions: []*purserpb.UnsubscribedClusterBilling{
			{TenantId: "tenant-a", ClusterId: "left-early", SubscriptionStatus: "active", AccessState: "inactive", StripeSubscriptionId: "sub_1", ActivatedAt: activated},
			{TenantId: "tenant-b", ClusterId: "never-granted", SubscriptionStatus: "past_due", AccessState: "no_access"},
		},
	}}
	var out bytes.Buffer
	if err := runUnsubscribedClusterBillingDiagnose(t.Context(), &out, client, "operator-jwt", 25, false); err != nil {
		t.Fatal(err)
	}
	if client.req.GetLimit() != 25 || client.jwt != "operator-jwt" {
		t.Fatalf("sent %+v with %q", client.req, client.jwt)
	}
	for _, want := range []string{
		"2 of 7 checked",
		"tenant=tenant-a cluster=left-early status=active access=inactive stripe_subscription=sub_1",
		"tenant=tenant-b cluster=never-granted status=past_due access=none stripe_subscription=-",
		"not checked (1)", "tenant=tenant-unread", "--limit",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	if err := runUnsubscribedClusterBillingDiagnose(t.Context(), &out, client, "operator-jwt", 0, true); err != nil || !strings.Contains(out.String(), `"access_state": "no_access"`) {
		t.Fatalf("json output %v:\n%s", err, out.String())
	}

	out.Reset()
	client.resp = &purserpb.AdminListUnsubscribedClusterBillingResponse{Checked: 3}
	if err := runUnsubscribedClusterBillingDiagnose(t.Context(), &out, client, "operator-jwt", 0, false); err != nil || !strings.Contains(out.String(), "3 checked") || strings.Contains(out.String(), "tenant=") {
		t.Fatalf("clean report %v:\n%s", err, out.String())
	}

	if err := runUnsubscribedClusterBillingDiagnose(t.Context(), &out, client, "operator-jwt", -1, false); err == nil {
		t.Fatal("negative limit accepted")
	}
	out.Reset()
	client.err = errors.New("unavailable")
	if err := runUnsubscribedClusterBillingDiagnose(t.Context(), &out, client, "operator-jwt", 0, false); err == nil || out.Len() != 0 {
		t.Fatalf("error produced output: %v %s", err, out.String())
	}
}
