//go:build schema_verify

package grpc

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"frameworks/api_billing/internal/handlers"
	billingstripe "frameworks/api_billing/internal/stripe"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	stripeapi "github.com/stripe/stripe-go/v85"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Unsubscribing while a monthly cluster checkout is still open expires the
// Stripe session, so it can no longer be paid, and records the checkout as
// withdrawn; a repeat finds nothing left to bill.
func TestCancelClusterSubscriptionExpiresPendingCheckout_RealPG(t *testing.T) {
	configureRPCTaxSupplier(t)
	db := startOperatorGrantDatabase(t)
	tenant, cluster, qm := seedMonthlyClusterCheckout(t, db)
	logger := logging.NewLogger()
	server := &PurserServer{db: db, logger: logger, quartermasterClient: qm, stripeClient: newCheckoutPriceRecorder()}
	success, cancel := "https://example.com/ok", "https://example.com/cancel"
	created, err := server.CreateClusterSubscription(t.Context(), &purserpb.CreateClusterSubscriptionRequest{TenantId: tenant, ClusterId: cluster, SuccessUrl: &success, CancelUrl: &cancel})
	if err != nil || created.GetStatus() != "pending_payment" {
		t.Fatalf("checkout = %+v %v, want pending_payment", created, err)
	}

	var mu sync.Mutex
	var calls []string
	sessionStatus := "open"
	stripeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/checkout/sessions/checkout":
		case "POST /v1/checkout/sessions/checkout/expire":
			sessionStatus = "expired"
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "unexpected " + r.URL.Path}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "checkout", "object": "checkout.session", "status": sessionStatus})
	}))
	t.Cleanup(stripeServer.Close)
	previous := stripeapi.GetBackend(stripeapi.APIBackend)
	stripeapi.SetBackend(stripeapi.APIBackend, stripeapi.GetBackendWithConfig(stripeapi.APIBackend, &stripeapi.BackendConfig{URL: stripeapi.String(stripeServer.URL), HTTPClient: stripeServer.Client(), MaxNetworkRetries: stripeapi.Int64(0)}))
	t.Cleanup(func() { stripeapi.SetBackend(stripeapi.APIBackend, previous) })
	server.billing = handlers.NewService(db, logger, nil, nil, nil, billingstripe.NewClient(billingstripe.Config{SecretKey: "sk_test_fixture", Logger: logger}), nil)

	if _, err = server.CancelClusterSubscription(t.Context(), &purserpb.CancelClusterSubscriptionRequest{TenantId: tenant, ClusterId: cluster}); err != nil {
		t.Fatalf("unsubscribe with an open checkout: %v", err)
	}
	if sessionStatus != "expired" {
		t.Fatalf("Stripe calls %v: the checkout session is still %s", calls, sessionStatus)
	}
	var rowStatus, intentStatus string
	if err = db.QueryRowContext(t.Context(), `SELECT cs.status, i.status FROM purser.cluster_subscriptions cs JOIN purser.payment_provider_intents i ON i.id = cs.intent_id
		WHERE cs.tenant_id=$1 AND cs.cluster_id=$2`, tenant, cluster).Scan(&rowStatus, &intentStatus); err != nil {
		t.Fatal(err)
	}
	if rowStatus != "cancelled" || intentStatus != "cancelled" {
		t.Fatalf("after unsubscribe: subscription %s, checkout intent %s; want both cancelled", rowStatus, intentStatus)
	}

	calls = nil
	if _, err = server.CancelClusterSubscription(t.Context(), &purserpb.CancelClusterSubscriptionRequest{TenantId: tenant, ClusterId: cluster}); status.Code(err) != codes.NotFound {
		t.Fatalf("repeat unsubscribe = %v, want NotFound (nothing billed)", err)
	}
	if len(calls) != 0 {
		t.Fatalf("repeat unsubscribe called Stripe: %v", calls)
	}
}
