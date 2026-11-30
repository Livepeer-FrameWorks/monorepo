//go:build schema_verify

package grpc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
	"frameworks/api_billing/internal/handlers"
	billingmollie "frameworks/api_billing/internal/mollie"
	billingstripe "frameworks/api_billing/internal/stripe"
	"frameworks/api_billing/internal/subscriptions"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/google/uuid"
	stripelib "github.com/stripe/stripe-go/v85"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The move to Free issues a final invoice and charges it. When that charge has an unknown result, the customer is told
// that a payment is being processed, and neither their click nor their plan change alters the account.
func TestUnknownFinalChargeOnFreeKeepsTheAccountUnchanged_RealPG(t *testing.T) { //nolint:funlen // One account is followed from its move to its plan change.
	for _, provider := range []string{"stripe", "mollie"} {
		t.Run(provider, func(t *testing.T) {
			configureCardOnlyPayments(t)
			configureRPCTaxSupplier(t)
			appconfigtest.Set(t, "WAIVE_USAGE_CHARGES", "false")
			appconfigtest.Set(t, "PAYMENT_CARD_PROVIDER", provider)
			appconfigtest.Set(t, "MOLLIE_API_KEY", "test_final")
			appconfigtest.Set(t, "GATEWAY_PUBLIC_URL", "https://gateway.example.test")
			db := startOperatorGrantDatabase(t)
			ctx := t.Context()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatalf("%v\n%s", err, query)
				}
			}

			var charges, checkouts atomic.Int32
			web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/customers/"):
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "cus_final", "object": "customer",
						"invoice_settings": map[string]any{"default_payment_method": map[string]any{"id": "pm_final", "object": "payment_method"}}})
				case r.URL.Path == "/v1/payment_intents" || r.URL.Path == "/v2/customers/cst_final/payments":
					charges.Add(1)
					panic(http.ErrAbortHandler) // the provider may have taken the money, and its answer is lost
				case r.URL.Path == "/v1/checkout/sessions" || r.URL.Path == "/v2/payments":
					checkouts.Add(1)
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "checkout_final", "url": "https://checkout.example/final",
						"_links": map[string]any{"checkout": map[string]any{"href": "https://checkout.example/final"}}})
				default:
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":{"message":"unexpected request"}}`))
				}
			}))
			t.Cleanup(web.Close)
			endpoint, err := url.Parse(web.URL)
			if err != nil {
				t.Fatal(err)
			}
			transport := upgradeMollieTransport{base: &http.Transport{DisableKeepAlives: true}, endpoint: endpoint}
			previousTransport := http.DefaultTransport
			http.DefaultTransport = transport
			t.Cleanup(func() { http.DefaultTransport = previousTransport })
			previous := stripelib.GetBackend(stripelib.APIBackend)
			stripelib.SetBackend(stripelib.APIBackend, stripelib.GetBackendWithConfig(stripelib.APIBackend, &stripelib.BackendConfig{
				URL: stripelib.String(web.URL), MaxNetworkRetries: stripelib.Int64(0), HTTPClient: &http.Client{Transport: transport},
			}))
			t.Cleanup(func() { stripelib.SetBackend(stripelib.APIBackend, previous) })
			logger := logging.NewLogger()
			mollieClient, err := billingmollie.NewClient(billingmollie.Config{APIKey: "test_final", Logger: logger, HTTPClient: &http.Client{Transport: transport}})
			if err != nil {
				t.Fatal(err)
			}
			service := handlers.NewService(db, logger, nil, nil, mollieClient, billingstripe.NewClient(billingstripe.Config{SecretKey: "sk_test", Logger: logger}), nil)

			tenant, free, paid := uuid.NewString(), uuid.NewString(), uuid.NewString()
			start := time.Now().UTC().Truncate(time.Hour).Add(-20 * 24 * time.Hour)
			end := start.AddDate(0, 1, 0)
			exec(`INSERT INTO purser.billing_tiers (id, tier_name, display_name, base_price, currency, tier_level, is_default_postpaid, metering_enabled)
VALUES ($1, 'free', 'Free', 0, 'EUR', 1, true, true), ($2, 'supporter', 'Supporter', 79.00, 'EUR', 2, false, true)`, free, paid)
			exec(`UPDATE purser.billing_tiers SET is_default_postpaid = true WHERE tier_name = 'free'`)
			exec(`INSERT INTO purser.tier_pricing_rules (tier_id, meter, model, currency, included_quantity, unit_price, config)
VALUES ($1, 'egress_gb', 'all_usage', 'EUR', 0, 0.02, '{}')`, paid)
			exec(`INSERT INTO purser.tenant_subscriptions (billing_customer_type, billing_name, billing_company, billing_address, tenant_id, tier_id, status,
billing_model, billing_email, billing_period_start, billing_period_end, presentment_currency, payment_method, stripe_customer_id, free_fallback_reason, free_fallback_at)
VALUES ('business', 'Fixture Buyer', 'Fixture Ltd', '{"street":"1 Main Street","city":"Toronto","postal_code":"M5V1J1","country":"CA"}', $1, $2, 'past_due',
'postpaid', 'billing@example.com', $3, $4, 'EUR', $5::text, CASE WHEN $5::text = 'stripe' THEN 'cus_final' END, $6, NOW() - INTERVAL '1 minute')`,
				tenant, paid, start, end, provider, subscriptions.FallbackPaymentFailed)
			if provider == "mollie" {
				exec(`INSERT INTO purser.mollie_customers (tenant_id, mollie_customer_id) VALUES ($1, 'cst_final')`, tenant)
				exec(`INSERT INTO purser.mollie_mandates (tenant_id, mollie_customer_id, mollie_mandate_id, status, method)
VALUES ($1, 'cst_final', 'mdt_final', 'valid', 'directdebit')`, tenant)
			}
			exec(`INSERT INTO purser.metering_sources (source_id, region, active_from, required) VALUES ('periscope-default', '', $1, TRUE)`, start.AddDate(0, -1, 0))
			exec(`INSERT INTO purser.metering_windows (source_id, period_start, period_end, complete)
SELECT 'periscope-default', at, at + INTERVAL '5 minutes', TRUE
FROM generate_series($1::timestamptz, $2::timestamptz, INTERVAL '5 minutes') AS at`, start.AddDate(0, -1, 0), end.AddDate(0, 1, 0))
			exec(`INSERT INTO purser.usage_records (tenant_id, cluster_id, usage_type, unit, dimensions, dimension_key, source_id, report_id, usage_value,
usage_details, period_start, period_end, granularity, value_kind)
VALUES ($1, '', 'egress_gb', 'gibibyte', '{}', $2, 'periscope-default', $3, 5000, '{}', $4, $5, 'minute_5', 'delta')`,
				tenant, fmt.Sprintf("%x", sha256.Sum256([]byte("{}"))), strings.Repeat("9", 64), start.Add(2*time.Hour), start.Add(2*time.Hour+5*time.Minute))

			server := &PurserServer{db: db, logger: logger, billing: service, stripeClient: &fallbackUnpaidStripe{}, tierReconciler: &assignTierReconciler{},
				commodoreClient: &recordingCommodoreCache{}, freeFallbackNoticeSender: func(handlers.FreeFallbackNotice) error { return nil }}
			server.sweepFreeFallbacksOnce(ctx)

			var invoice, tier, payment, attempt string
			if err := db.QueryRowContext(ctx, `SELECT i.id::text, t.tier_name, p.status, a.status
FROM purser.billing_invoices i
JOIN purser.tenant_subscriptions s ON s.tenant_id = i.tenant_id JOIN purser.billing_tiers t ON t.id = s.tier_id
JOIN purser.billing_payments p ON p.invoice_id = i.id JOIN purser.billing_payment_attempts a ON a.payment_id = p.id
WHERE i.tenant_id = $1`, tenant).Scan(&invoice, &tier, &payment, &attempt); err != nil {
				t.Fatalf("the move left no charged final invoice after %d charges: %v", charges.Load(), err)
			}
			if tier != "free" || payment != "pending" || attempt != "provider_call_failed" || charges.Load() != 1 {
				t.Fatalf("after the move: tier %s, payment %s, attempt %s, %d charges; want Free with one unknown charge", tier, payment, attempt, charges.Load())
			}

			before := freeAccountState(t, db, tenant)
			tenantCtx := context.WithValue(context.WithValue(ctx, ctxkeys.KeyTenantID, tenant), ctxkeys.KeyUserID, uuid.NewString())
			paymentResponse, err := server.CreatePayment(tenantCtx, &purserpb.PaymentRequest{InvoiceId: invoice, Method: "card"})
			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "already being processed") || checkouts.Load() != 0 {
				t.Errorf("pay = %q, %v with %d checkouts; want a refusal and none", paymentResponse.GetPaymentUrl(), err, checkouts.Load())
			}
			_, err = server.ChangeBillingTier(tenantCtx, &purserpb.ChangeBillingTierRequest{TenantId: tenant, TierId: paid})
			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "outstanding invoices") {
				t.Errorf("plan change = %v, want it to wait for the invoice", err)
			}
			if after := freeAccountState(t, db, tenant); after != before {
				t.Errorf("the account changed:\n%s\nwant:\n%s", after, before)
			}
		})
	}
}

// freeAccountState is the subscription, with any pending plan change, and every invoice, payment, attempt, balance and
// queued stop of an account.
func freeAccountState(t *testing.T, db *sql.DB, tenant string) (state string) {
	t.Helper()
	if err := db.QueryRowContext(t.Context(), `SELECT jsonb_build_object(
'subscription', (SELECT jsonb_agg(to_jsonb(s)) FROM purser.tenant_subscriptions s WHERE s.tenant_id = $1::uuid),
'upgrades', (SELECT jsonb_agg(to_jsonb(u) ORDER BY u.id) FROM purser.subscription_tier_upgrades u WHERE u.tenant_id = $1::uuid),
'invoices', (SELECT jsonb_agg(to_jsonb(i) ORDER BY i.id) FROM purser.billing_invoices i WHERE i.tenant_id = $1::uuid),
'payments', (SELECT jsonb_agg(to_jsonb(p) ORDER BY p.id) FROM purser.billing_payments p WHERE p.tenant_id = $1::uuid),
'attempts', (SELECT jsonb_agg(to_jsonb(a) ORDER BY a.id) FROM purser.billing_payment_attempts a
  JOIN purser.billing_payments p ON p.id = a.payment_id WHERE p.tenant_id = $1::uuid),
'balances', (SELECT jsonb_agg(to_jsonb(b)) FROM purser.prepaid_balances b WHERE b.tenant_id = $1::uuid),
'inbox', (SELECT count(*) FROM purser.provider_webhook_inbox WHERE headers ->> 'tenant_id' = $1::text)
)::text`, tenant).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}
