package resolvers

import (
	"context"
	"strings"
	"testing"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/clients/clientstest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDoUpdateClusterMarketplaceSendsPricingOnce(t *testing.T) {
	singleAttempt := false
	p := &clientstest.FakePurser{
		SetClusterPricingFn: func(ctx context.Context, _ *purserpb.SetClusterPricingRequest) (*purserpb.ClusterPricing, error) {
			singleAttempt = clients.IsSingleAttempt(ctx)
			return nil, status.Error(codes.DeadlineExceeded, "context deadline exceeded")
		},
	}
	qm := &clientstest.FakeQuartermaster{}
	cents := 1500
	res, err := qmPurserR(qm, p).DoUpdateClusterMarketplace(qmUserCtx("t1"), "c1", model.UpdateClusterMarketplaceInput{MonthlyPriceCents: &cents})
	if err != nil {
		t.Fatal(err)
	}
	if !singleAttempt {
		t.Fatal("a price edit whose reply was lost may be re-sent after a newer edit; it must run once")
	}
	verr, ok := res.(*model.ValidationError)
	if !ok {
		t.Fatalf("result = %T, want *model.ValidationError", res)
	}
	if !strings.Contains(verr.Message, "may have been saved") || strings.Contains(verr.Message, "Failed to update") {
		t.Fatalf("an unknown result is reported as a failure: %q", verr.Message)
	}
	if qm.Calls != 0 {
		t.Fatalf("unknown pricing result went on to Quartermaster: Calls=%d", qm.Calls)
	}
}

func TestDoUpdateClusterMarketplaceReportsAPricingRefusal(t *testing.T) {
	p := &clientstest.FakePurser{
		SetClusterPricingFn: func(context.Context, *purserpb.SetClusterPricingRequest) (*purserpb.ClusterPricing, error) {
			return nil, status.Error(codes.FailedPrecondition, "cluster has metered rates in USD; send the rates in EUR with the currency change")
		},
	}
	cents := 1500
	res, err := qmPurserR(&clientstest.FakeQuartermaster{}, p).DoUpdateClusterMarketplace(qmUserCtx("t1"), "c1", model.UpdateClusterMarketplaceInput{MonthlyPriceCents: &cents})
	if err != nil {
		t.Fatal(err)
	}
	verr, ok := res.(*model.ValidationError)
	if !ok || verr.Message != "Failed to update pricing: cluster has metered rates in USD; send the rates in EUR with the currency change" {
		t.Fatalf("refusal result = %T %+v", res, res)
	}
}
