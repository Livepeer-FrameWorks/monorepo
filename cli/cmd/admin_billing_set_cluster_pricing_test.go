package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type singleAttemptPricingClient struct {
	fakeAdminBillingClient
	singleAttempt bool
	err           error
}

func (f *singleAttemptPricingClient) SetClusterPricing(ctx context.Context, _ *purserpb.SetClusterPricingRequest) (*purserpb.ClusterPricing, error) {
	f.singleAttempt = clients.IsSingleAttempt(ctx)
	if f.err != nil {
		return nil, f.err
	}
	return &purserpb.ClusterPricing{PricingModel: "monthly"}, nil
}

func TestRunBillingSetClusterPricingSendsOnceAndSaysWhenTheResultIsUnknown(t *testing.T) {
	req := &purserpb.SetClusterPricingRequest{ClusterId: "c-1", PricingModel: "monthly"}
	client := &singleAttemptPricingClient{}
	if err := runBillingSetClusterPricing(context.Background(), &bytes.Buffer{}, client, "", "c-1", req, false); err != nil {
		t.Fatal(err)
	}
	if !client.singleAttempt {
		t.Fatal("a pricing edit whose reply was lost may be re-sent after a newer edit; it must run once")
	}

	for _, code := range []codes.Code{codes.Unavailable, codes.DeadlineExceeded} {
		client.err = status.Error(code, "no answer")
		err := runBillingSetClusterPricing(context.Background(), &bytes.Buffer{}, client, "", "c-1", req, false)
		if err == nil || !strings.Contains(err.Error(), "may have been saved, but Purser did not confirm it; run `frameworks cluster diagnose cluster-pricing` or read the pricing back before retrying") {
			t.Fatalf("%v: unknown result reported as %v", code, err)
		}
	}

	client.err = status.Error(codes.FailedPrecondition, "cluster has metered rates in USD")
	if err := runBillingSetClusterPricing(context.Background(), &bytes.Buffer{}, client, "", "c-1", req, false); err == nil || strings.Contains(err.Error(), "may have been saved") {
		t.Fatalf("a refusal is reported as an unknown result: %v", err)
	}
}
