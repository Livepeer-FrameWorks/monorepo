//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// collectionSweep is a Stripe fake whose customer lookups can fail, so a charge started after an invoice's commit
// ends before it creates a payment, the way a crash or a redeploy between the commit and the charge would.
type collectionSweep struct {
	db      *sql.DB
	stripe  *providerFixture
	service *Service
	jobs    *JobManager
	down    atomic.Bool
	abort   atomic.Bool
}

func newCollectionSweep(t *testing.T, db *sql.DB) *collectionSweep {
	t.Helper()
	stripe, client := installStripeFixture(t)
	s := &collectionSweep{db: db, stripe: stripe}
	s.service = &Service{db: db, logger: logging.NewLogger(), stripeClient: client}
	s.jobs = &JobManager{db: db, logger: logging.NewLogger(), billing: s.service}
	wireAdvanceBilling(s.service, s.jobs)
	stripe.route(http.MethodPost, "/v1/payment_intents", func(r recordedProviderRequest) (int, any) {
		if s.abort.Load() {
			panic(http.ErrAbortHandler) // drops the connection, so the attempt's outcome is unknown
		}
		return http.StatusOK, map[string]any{"id": "pi_" + r.form.Get("metadata[billing_payment_id]"), "object": "payment_intent", "status": "processing"}
	})
	return s
}

// customer routes a Stripe customer whose lookup fails while the sweep is down.
func (s *collectionSweep) customer(id string) {
	s.stripe.route(http.MethodGet, "/v1/customers/"+id, func(recordedProviderRequest) (int, any) {
		if s.down.Load() {
			return http.StatusInternalServerError, map[string]any{"error": map[string]any{"type": "api_error", "message": "unavailable"}}
		}
		return http.StatusOK, map[string]any{"id": id, "object": "customer",
			"invoice_settings": map[string]any{"default_payment_method": map[string]any{"id": "pm_" + id, "object": "payment_method"}}}
	})
}

// charges returns the payment-intent creations for the invoice, in order.
func (s *collectionSweep) charges(invoice string) []recordedProviderRequest {
	var out []recordedProviderRequest
	for _, r := range s.stripe.matching(http.MethodPost, "/v1/payment_intents") {
		if strings.HasPrefix(r.idempotencyKey, "stripe-overage:"+invoice+":") {
			out = append(out, r)
		}
	}
	return out
}

func (s *collectionSweep) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

// postpaidStripeTenant subscribes a new tenant presented in USD, collected by Stripe through customer.
func (s *collectionSweep) postpaidStripeTenant(t *testing.T, customer string) string {
	t.Helper()
	tenant := uuid.NewString()
	s.customer(customer)
	s.exec(t, `INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, status, billing_model, payment_method, stripe_customer_id, presentment_currency)
VALUES ($1, $2, 'active', 'postpaid', 'stripe', $3, 'USD')`, tenant, insertTierChangeTier(t, s.db, "20.00"), customer)
	return tenant
}

func (s *collectionSweep) collectionMark(t *testing.T, invoice string) (requested bool, provider string, payments int) {
	t.Helper()
	var at sql.NullTime
	var p sql.NullString
	if err := s.db.QueryRow(`SELECT collection_requested_at, collection_provider, (SELECT count(*) FROM purser.billing_payments WHERE invoice_id = $1) FROM purser.billing_invoices WHERE id = $1`, invoice).Scan(&at, &p, &payments); err != nil {
		t.Fatal(err)
	}
	return at.Valid, p.String, payments
}

func TestInvoiceWithoutPaymentAttemptIsChargedByRetryJob_RealPG(t *testing.T) {
	s := newCollectionSweep(t, startProviderReservationDatabase(t))
	ctx := t.Context()
	marked := func(tenant string, requestedAgo time.Duration) string {
		invoice := insertPresentedUSDInvoice(t, s.db, tenant, 2000, 2500, "1.25", time.Now().AddDate(0, 0, -1))
		s.exec(t, `UPDATE purser.billing_invoices SET collection_requested_at = NOW() - $2::int * INTERVAL '1 second', collection_provider = 'stripe' WHERE id = $1`, invoice, int(requestedAgo.Seconds()))
		return invoice
	}
	due := marked(s.postpaidStripeTenant(t, "cus_sweep_due"), time.Hour)
	fresh := marked(s.postpaidStripeTenant(t, "cus_sweep_fresh"), 0)
	unmarked := insertPresentedUSDInvoice(t, s.db, s.postpaidStripeTenant(t, "cus_sweep_old"), 2000, 2500, "1.25", time.Now().AddDate(0, 0, -1))

	stuck := marked(s.postpaidStripeTenant(t, "cus_sweep_stuck"), 2*time.Hour)
	stuckTenant := ""
	if err := s.db.QueryRow(`SELECT tenant_id::text FROM purser.billing_invoices WHERE id = $1`, stuck).Scan(&stuckTenant); err != nil {
		t.Fatal(err)
	}
	s.abort.Store(true)
	if err := s.jobs.chargeStripeOverage(ctx, stuckTenant, stuck, decimal.RequireFromString("25.00"), "USD"); err == nil {
		t.Fatal("a dropped connection reported a charge")
	}
	s.abort.Store(false)
	// A crash during the provider call leaves the attempt pending with no retry scheduled.
	s.exec(t, `UPDATE purser.billing_payment_attempts attempt SET status = 'pending', next_retry_at = NULL, updated_at = NOW() - INTERVAL '2 hours'
FROM purser.billing_payments payment WHERE payment.id = attempt.payment_id AND payment.invoice_id = $1`, stuck)
	stuckBefore := len(s.charges(stuck))

	s.jobs.retryProviderPaymentAttempts(ctx)
	s.jobs.retryProviderPaymentAttempts(ctx)

	if got := s.charges(due); len(got) != 1 || got[0].idempotencyKey != "stripe-overage:"+due+":1" || got[0].form.Get("amount") != "2500" || got[0].form.Get("currency") != "usd" {
		t.Fatalf("a marked invoice without a payment was charged %d times (%+v), want once for 2500 usd", len(got), got)
	}
	if got := len(s.charges(fresh)); got != 0 {
		t.Fatalf("an invoice marked moments ago was charged %d times before its own charge had time to start", got)
	}
	if got := len(s.charges(unmarked)); got != 0 {
		t.Fatalf("an unmarked invoice was charged %d times", got)
	}
	got := s.charges(stuck)
	if len(got) <= stuckBefore || got[len(got)-1].idempotencyKey != "stripe-overage:"+stuck+":1" {
		t.Fatalf("an attempt stuck pending was not retried with its idempotency key: %d calls before, %+v after", stuckBefore, got)
	}
}

func TestBaseFeeInvoiceChargeStartsAfterALandedCommit_RealPG(t *testing.T) {
	for key, value := range map[string]string{"SUPPLIER_NAME": "DDVTech B.V.", "SUPPLIER_ADDRESS": "Leiden NL", "SUPPLIER_VAT_NUMBER": "NL853319145B01", "SUPPLIER_REGISTRATION_NUMBER": "59104694", "SUPPLIER_COUNTRY": "NL"} {
		appconfigtest.Set(t, key, value)
	}
	s := newCollectionSweep(t, startProviderReservationDatabase(t))
	ctx := context.Background()
	now := time.Now().UTC()
	start := now.Add(-15 * 24 * time.Hour).Truncate(time.Second)
	tenant := uuid.NewString()
	s.customer("cus_base_fee_sweep")
	s.exec(t, `INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, status, billing_model, billing_email, payment_method, stripe_customer_id,
	billing_period_start, billing_period_end, next_billing_date, presentment_currency)
VALUES ($1, $2, 'active', 'postpaid', 'billing@example.com', 'stripe', 'cus_base_fee_sweep', $3, $4, $4, 'USD')`, tenant, insertTierChangeTier(t, s.db, "100.00"), start, start.Add(30*24*time.Hour))
	s.exec(t, `UPDATE purser.tenant_subscriptions SET billing_customer_type='consumer',billing_name='Original Buyer',billing_address=jsonb_build_object('street','Main1','city','City','postal_code','1000','country','CA') WHERE tenant_id=$1::uuid`, tenant)
	storeRate(t, s.db, "USD", now, "1.2500")

	s.down.Store(true)
	if err := s.jobs.chargeAdvanceBaseFee(ctx, tenant, now); err == nil {
		t.Fatal("the base-fee charge reported success without reaching Stripe")
	}
	var invoice string
	var presented int64
	if err := s.db.QueryRow(`SELECT id::text, presentment_amount_cents FROM purser.billing_invoices WHERE tenant_id = $1 AND base_fee_period_start IS NOT NULL`, tenant).Scan(&invoice, &presented); err != nil {
		t.Fatalf("the base-fee invoice was not saved: %v", err)
	}
	if requested, provider, payments := s.collectionMark(t, invoice); !requested || provider != "stripe" || payments != 0 {
		t.Fatalf("saved base-fee invoice: marked=%t provider=%q payments=%d, want marked for stripe with no payment", requested, provider, payments)
	}

	s.down.Store(false)
	s.exec(t, `UPDATE purser.billing_invoices SET collection_requested_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, invoice)
	s.jobs.retryProviderPaymentAttempts(ctx)
	if got := s.charges(invoice); len(got) != 1 || got[0].form.Get("amount") != decimal.NewFromInt(presented).String() {
		t.Fatalf("the base-fee invoice whose charge never started was charged %d times (%+v), want once for %d", len(got), got, presented)
	}
}

func TestPostpaidInvoiceChargeStartsAfterReplay_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	s := newCollectionSweep(t, db)
	ctx := context.Background()
	tenant, tier := uuid.NewString(), uuid.NewString()
	periodStart := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	s.customer("cus_postpaid_sweep")
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO purser.billing_tiers (id, tier_name, display_name, base_price, currency, metering_enabled)
			VALUES ($1, $2, 'Collection sweep', 20.00, 'EUR', false)`, []any{tier, "collection-sweep-" + tier}},
		{`INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, status, billing_model, billing_email, payment_method, stripe_customer_id, billing_period_start, billing_period_end, presentment_currency)
			VALUES ($1, $2, 'active', 'postpaid', 'billing@example.com', 'stripe', 'cus_postpaid_sweep', $3, $4, 'USD')`, []any{tenant, tier, periodStart, periodStart.AddDate(0, 1, 0)}},
		// nextval survives the rollback, so the fault fires on the first attempt only and the replay proceeds.
		{`CREATE SEQUENCE public.collection_sweep_fault`, nil},
		{`CREATE FUNCTION public.collection_sweep_fault() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF nextval('public.collection_sweep_fault') = 1 THEN
					RAISE EXCEPTION 'injected serialization failure' USING ERRCODE = '40001';
				END IF;
				RETURN NEW;
			END $$`, nil},
		{`CREATE TRIGGER collection_sweep_fault AFTER UPDATE OF billing_period_end ON purser.tenant_subscriptions
			FOR EACH ROW EXECUTE FUNCTION public.collection_sweep_fault()`, nil},
	} {
		if _, err := db.ExecContext(ctx, statement.sql, statement.args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, statement.sql)
		}
	}
	seedContractBillingIdentity(t, db, tenant)
	storeRate(t, db, "USD", time.Now().UTC(), "1.2500")

	s.down.Store(true)
	s.jobs.generateMonthlyInvoices(ctx)
	var invoice string
	var presented int64
	if err := db.QueryRow(`SELECT id::text, presentment_amount_cents FROM purser.billing_invoices WHERE tenant_id = $1 AND status = 'pending'`, tenant).Scan(&invoice, &presented); err != nil {
		t.Fatalf("the replayed postpaid invoice was not saved: %v", err)
	}
	if requested, provider, payments := s.collectionMark(t, invoice); !requested || provider != "stripe" || payments != 0 {
		t.Fatalf("replayed postpaid invoice: marked=%t provider=%q payments=%d, want marked for stripe with no payment", requested, provider, payments)
	}

	s.down.Store(false)
	s.exec(t, `UPDATE purser.billing_invoices SET collection_requested_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, invoice)
	s.jobs.retryProviderPaymentAttempts(ctx)
	if got := s.charges(invoice); len(got) != 1 || got[0].form.Get("amount") != decimal.NewFromInt(presented).String() {
		t.Fatalf("the postpaid invoice whose charge never started was charged %d times (%+v), want once for %d", len(got), got, presented)
	}
}
