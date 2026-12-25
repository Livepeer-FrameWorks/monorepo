package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
)

// Every customer sees what a cluster costs. Only the cluster's owner, a
// platform operator and services see which Stripe objects charge for it.
func TestClusterPricingStripeIDsStayWithTheOwner(t *testing.T) {
	caller := func(authType, tenantID string, operator bool) context.Context {
		ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, authType)
		ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, tenantID)
		return context.WithValue(ctx, ctxkeys.KeyPlatformOperator, operator)
	}
	owned := &commercialQuartermasterStub{cluster: &quartermasterpb.InfrastructureCluster{ClusterId: "cluster-1", OwnerTenantId: strPtr(methodaccess.TenantB)}}
	for _, tc := range []struct {
		name          string
		ctx           context.Context
		quartermaster commercialQuartermasterClient
		want          bool
	}{
		{"service", caller("service", "", false), owned, true},
		{"operator session", caller("jwt", methodaccess.TenantA, true), owned, true},
		{"owner", caller("jwt", methodaccess.TenantB, false), owned, true},
		{"other customer", caller("jwt", methodaccess.TenantA, false), owned, false},
		{"other customer's API token", caller("api_token", methodaccess.TenantA, true), owned, false},
		{"owner while ownership cannot be read", caller("jwt", methodaccess.TenantB, false), nil, false},
	} {
		for method, read := range map[string]func(*PurserServer) (*purserpb.ClusterPricing, error){
			"GetClusterPricing": func(s *PurserServer) (*purserpb.ClusterPricing, error) {
				return s.GetClusterPricing(tc.ctx, &purserpb.GetClusterPricingRequest{ClusterId: "cluster-1"})
			},
			"GetClustersPricingBatch": func(s *PurserServer) (*purserpb.ClusterPricing, error) {
				resp, err := s.GetClustersPricingBatch(tc.ctx, &purserpb.GetClustersPricingBatchRequest{ClusterIds: []string{"cluster-1"}})
				return resp.GetPricings()["cluster-1"], err
			},
		} {
			t.Run(tc.name+"/"+method, func(t *testing.T) {
				s, mock := newReadServer(t, true)
				s.quartermasterClient = tc.quartermaster
				mock.ExpectQuery(`FROM purser\.cluster_pricing`).WillReturnRows(sqlmock.NewRows([]string{
					"id", "cluster_id", "pricing_model",
					"stripe_product_id", "stripe_price_id_monthly", "stripe_meter_event_name",
					"base_price", "currency", "metered_rates",
					"required_tier_level", "allow_free_tier",
					"default_quotas", "created_at", "updated_at",
				}).AddRow("cp1", "cluster-1", "monthly", "prod_1", "price_1", "meter_1",
					"20.00", "EUR", []byte(`{}`), int32(0), true, []byte(`{}`), time.Now(), time.Now()))
				got, err := read(s)
				if err != nil {
					t.Fatal(err)
				}
				if got.GetBasePrice() != "20.00" {
					t.Errorf("base price = %q, want the price for every caller", got.GetBasePrice())
				}
				product, price, meter := got.StripeProductId != nil, got.StripePriceIdMonthly != nil, got.StripeMeterEventName != nil
				if product != tc.want || price != tc.want || meter != tc.want {
					t.Errorf("Stripe product, price and meter shown = %v, %v, %v; want %v", product, price, meter, tc.want)
				}
			})
		}
	}
}
