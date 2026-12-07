package resolvers

import (
	"context"
	"testing"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/clients/clientstest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

func TestDoSetAutomaticTopupSendsExpectedRevisionAndSingleAttempt(t *testing.T) {
	var got *purserpb.SetAutomaticTopupRequest
	singleAttempt := false
	r := purserResolver(&clientstest.FakePurser{SetAutomaticTopupFn: func(ctx context.Context, req *purserpb.SetAutomaticTopupRequest) (*purserpb.AutomaticTopupSettings, error) {
		got, singleAttempt = req, clients.IsSingleAttempt(ctx)
		return &purserpb.AutomaticTopupSettings{Enabled: true, Revision: "rev-2"}, nil
	}})
	_, err := r.DoSetAutomaticTopup(billingAPITokenContext("billing:write"), model.SetAutomaticTopupInput{
		Enabled: true, ThresholdEurCents: 500, NetAmountMinor: 2000, MonthlyGrossLimitMinor: 2420, Currency: "EUR",
		ConsentVersion: "prepaid_auto_topup_v1", ExpectedRevision: "rev-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.GetExpectedRevision() != "rev-1" {
		t.Fatalf("Purser received expected revision %q, want rev-1", got.GetExpectedRevision())
	}
	if !singleAttempt {
		t.Fatal("the settings write may be re-sent by the client retry policy; it must run once")
	}
}
