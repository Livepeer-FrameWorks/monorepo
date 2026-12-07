package stripe

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	api "github.com/stripe/stripe-go/v85"
)

func TestFindAutomaticTopupPaymentOnlyReadsAndMatchesTheAttempt(t *testing.T) {
	created := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	in := AutomaticTopupCharge{TenantID: "tenant-1", TopupID: "topup-1", AttemptID: "attempt-1", CustomerID: "cus_saved", PaymentMethodID: "pm_saved", Currency: "EUR", AmountMinor: 2420, CreatedAt: created}
	intent := func(id, attempt, status string, amount int64) map[string]any {
		return map[string]any{"id": id, "object": "payment_intent", "status": status, "amount": amount, "amount_received": amount, "currency": "eur", "customer": "cus_saved", "payment_method": "pm_saved",
			"metadata": map[string]string{"tenant_id": "tenant-1", "topup_id": "topup-1", "automatic_topup_attempt_id": attempt}}
	}
	for _, tc := range []struct {
		name    string
		listed  []any
		want    *OffSessionChargeResult
		wantErr bool
	}{
		{name: "none", listed: []any{intent("pi_other", "attempt-2", "succeeded", 2420)}},
		{name: "captured", listed: []any{intent("pi_other", "attempt-2", "succeeded", 2420), intent("pi_found", "attempt-1", "succeeded", 2420)}, want: &OffSessionChargeResult{PaymentIntentID: "pi_found", Status: "succeeded", AmountReceived: 2420}},
		{name: "cancelled", listed: []any{intent("pi_found", "attempt-1", "canceled", 2420)}, want: &OffSessionChargeResult{PaymentIntentID: "pi_found", Status: "failed", AmountReceived: 2420}},
		{name: "different amount", listed: []any{intent("pi_found", "attempt-1", "succeeded", 9999)}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var methods []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				methods = append(methods, r.Method+" "+r.URL.Path)
				if r.URL.Query().Get("customer") != "cus_saved" || r.URL.Query().Get("created[gte]") != "1796634000" {
					t.Errorf("lookup query = %v, want the saved customer from an hour before the attempt", r.URL.Query())
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "url": "/v1/payment_intents", "has_more": false, "data": tc.listed})
			}))
			defer server.Close()
			previous := api.GetBackend(api.APIBackend)
			api.SetBackend(api.APIBackend, api.GetBackendWithConfig(api.APIBackend, &api.BackendConfig{URL: api.String(server.URL), MaxNetworkRetries: api.Int64(0)}))
			defer api.SetBackend(api.APIBackend, previous)

			client := NewClient(Config{SecretKey: "sk_test_lookup", Logger: logging.NewLogger()})
			got, err := client.FindAutomaticTopupPayment(context.Background(), in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %t", err, tc.wantErr)
			}
			if tc.want == nil && got != nil || tc.want != nil && (got == nil || *got != *tc.want) {
				t.Fatalf("found %+v, want %+v", got, tc.want)
			}
			for _, m := range methods {
				if m != "GET /v1/payment_intents" {
					t.Fatalf("lookup sent %s; it may only list payment intents", m)
				}
			}
		})
	}
}
