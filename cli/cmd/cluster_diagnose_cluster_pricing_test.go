package cmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

type fakeClusterPricingDiagnosis struct {
	req *purserpb.AdminDiagnoseClusterPricingRequest
	jwt string
	err error
}

func (f *fakeClusterPricingDiagnosis) AdminDiagnoseClusterPricing(ctx context.Context, req *purserpb.AdminDiagnoseClusterPricingRequest) (*purserpb.AdminDiagnoseClusterPricingResponse, error) {
	f.req, f.jwt = req, ctxkeys.GetJWTToken(ctx)
	if f.err != nil {
		return nil, f.err
	}
	return &purserpb.AdminDiagnoseClusterPricingResponse{Truncated: true, Clusters: []*purserpb.ClusterPricingDiagnosis{
		{ClusterId: "monthly-eu", PricingModel: "monthly", Currency: "EUR", BasePrice: "15.00", HasStripePriceId: true, StripePriceId: "price_20", StripePriceCheck: "mismatch", StripeUnitAmountCents: 2000, StripeCurrency: "EUR", StripeCheckDetail: "Stripe price bills 2000 cents, base price is 1500 cents"},
		{ClusterId: "metered-us", PricingModel: "metered", Currency: "EUR", BasePrice: "0.00", StripePriceCheck: "not_checked", CurrencyChanges: 1, CurrencyChangesKeepingRates: 1, Rates: []*purserpb.ClusterPricingRateDiagnosis{{Meter: "delivered_minutes", UnitPrice: "0.0005", Currency: "EUR"}}},
	}}, nil
}

func TestClusterPricingDiagnoseShowsStripeMismatchAndRelabelledRates(t *testing.T) {
	client := &fakeClusterPricingDiagnosis{}
	var out bytes.Buffer
	if err := runClusterPricingDiagnose(t.Context(), &out, client, "operator-jwt", " monthly-eu ", 0, false); err != nil {
		t.Fatal(err)
	}
	if client.req.GetClusterId() != "monthly-eu" || client.jwt != "operator-jwt" {
		t.Fatalf("sent %+v with %q", client.req, client.jwt)
	}
	for _, want := range []string{
		"monthly-eu", "model=monthly", "currency=EUR", "base_price=15.00",
		"stripe_price=price_20", "check=mismatch", "stripe_amount_cents=2000", "Stripe price bills 2000 cents",
		"metered-us", "stripe_price=-", "currency_changes=1", "kept_rates=1", "delivered_minutes=0.0005 EUR",
		"--limit",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := runClusterPricingDiagnose(t.Context(), &out, client, "operator-jwt", "", 0, true); err != nil || !strings.Contains(out.String(), `"stripe_price_check": "mismatch"`) {
		t.Fatalf("json output %v:\n%s", err, out.String())
	}
	out.Reset()
	if err := runClusterPricingDiagnose(t.Context(), &out, client, "operator-jwt", "", -1, false); err == nil {
		t.Fatal("negative limit accepted")
	}
	client.err = errors.New("unavailable")
	if err := runClusterPricingDiagnose(t.Context(), &out, client, "operator-jwt", "", 0, false); err == nil || out.Len() != 0 {
		t.Fatalf("error produced output: %v %s", err, out.String())
	}
}

func TestClusterDiagnoseHasClusterPricingSubcommand(t *testing.T) {
	cmd, _, err := newClusterDiagnoseCmd().Find([]string{"cluster-pricing"})
	if err != nil || cmd.Name() != "cluster-pricing" {
		t.Fatalf("cluster-pricing subcommand missing: %v %v", cmd, err)
	}
}
