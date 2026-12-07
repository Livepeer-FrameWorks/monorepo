package stripe

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/stripe/stripe-go/v85"
)

func TestFindOrCreateClusterProductUsesTheRecordedProductOrCreatesOne(t *testing.T) {
	backend := &productBackend{products: map[string]stripe.Product{
		"prod_cluster": {ID: "prod_cluster", Active: true, Metadata: map[string]string{"cluster_id": "cluster-1"}},
	}}
	installBackend(t, backend)
	c := &Client{logger: logging.NewLogger()}

	prod, err := c.FindOrCreateClusterProduct(context.Background(), "prod_cluster", "cluster-1")
	if err != nil || prod.ID != "prod_cluster" || len(backend.calls) != 1 {
		t.Fatalf("recorded product: %v %v calls %v", prod, err, backend.calls)
	}

	backend.calls = nil
	prod, err = c.FindOrCreateClusterProduct(context.Background(), "", "cluster-2")
	if err != nil || prod.ID != "prod_created" {
		t.Fatalf("new cluster product: %v %v", prod, err)
	}
	want := []string{"GET /v1/products/search", "POST /v1/products"}
	if len(backend.calls) != len(want) || backend.calls[0] != want[0] || backend.calls[1] != want[1] {
		t.Fatalf("Stripe calls = %v, want %v", backend.calls, want)
	}
}
