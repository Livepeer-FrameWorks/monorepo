//go:build schema_verify

package handlers

import (
	"database/sql"
	"net/http"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/outbox"
	"github.com/google/uuid"
)

type providerQueueJob struct {
	status   string
	attempts int
	// stuck counts the job in the view behind PurserProviderWebhookInboxStuck.
	stuck int
}

// runProviderQueueJob makes one queued job due, runs the real worker and
// returns what it saved for that job.
func runProviderQueueJob(t *testing.T, db *sql.DB, service *Service, provider, key string) providerQueueJob {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `
		UPDATE purser.provider_webhook_inbox SET next_attempt_at = NOW()
		WHERE provider = $1 AND event_key = $2 AND status <> 'processed'`, provider, key); err != nil {
		t.Fatal(err)
	}
	worker := &outbox.Worker[providerWebhookPayload]{
		Config: providerWebhookWorkerConfig(), Store: &providerWebhookInboxStore{db: db},
		Dispatcher: &providerWebhookDispatcher{service: service}, Logger: service.logger,
	}
	// A batch claims one job. Other due jobs of the fixture can come first.
	for range 5 {
		worker.ProcessBatch(t.Context())
	}
	var job providerQueueJob
	if err := db.QueryRowContext(t.Context(), `
		SELECT status, attempts,
		       (SELECT count(*) FROM purser.billing_recovery_failures WHERE id = 'webhook:' || inbox.id::text)
		FROM purser.provider_webhook_inbox inbox
		WHERE provider = $1 AND event_key = $2`, provider, key).Scan(&job.status, &job.attempts, &job.stuck); err != nil {
		t.Fatal(err)
	}
	return job
}

// A queued automatic top-up retries while Stripe is still processing its
// charge and leaves the queue once the charge is credited.
func TestAutomaticTopupQueueJobCompletes_RealPG(t *testing.T) {
	db := startProviderReservationDatabase(t)
	ctx := t.Context()
	now := time.Now().UTC()
	tenant := newPhaseTenant(t, db, "prepaid", now.Add(-time.Hour), now.AddDate(0, 1, 0), 0)
	fixture, client := installStripeFixture(t)
	tenant.svc.stripeClient = client
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE purser.tenant_subscriptions SET stripe_customer_id='cus_saved',billing_customer_type='consumer',billing_company=NULL,
		billing_address='{"street":"Main1","city":"Leiden","postal_code":"1234AB","country":"NL"}' WHERE tenant_id=$1`, tenant.id)
	exec(`INSERT INTO purser.pending_topups(id,tenant_id,provider,amount_cents,currency,status,expires_at,
			original_amount_cents,original_currency,eur_amount_cents,fx_units_per_eur,fx_source,fx_reference_date)
		VALUES($1,$2,'stripe',1000,'EUR','completed',NOW(),1000,'EUR',1000,1,'identity',CURRENT_DATE)`, uuid.NewString(), tenant.id)
	fixture.route(http.MethodGet, "/v1/customers/cus_saved", func(recordedProviderRequest) (int, any) {
		return http.StatusOK, map[string]any{"id": "cus_saved", "invoice_settings": map[string]any{"default_payment_method": "pm_saved"}}
	})
	if _, err := tenant.svc.SetAutomaticTopup(ctx, tenant.id, AutomaticTopupPolicy{
		Enabled: true, NetAmountMinor: 2000, MonthlyGrossLimitMinor: 2420, Currency: "EUR",
		Actor: "account-owner", ConsentVersion: AutomaticTopupConsentVersion,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tenant.svc.reserveAutomaticTopup(ctx, tenant.id); err != nil {
		t.Fatal(err)
	}
	var attempt, topup string
	if err := db.QueryRowContext(ctx, `
		SELECT id::text, topup_id::text FROM purser.automatic_topup_attempts
		WHERE tenant_id = $1 AND status = 'reserved'`, tenant.id).Scan(&attempt, &topup); err != nil {
		t.Fatal(err)
	}
	state, received := "processing", 0
	pi := "pi_" + attempt
	receipt := func(recordedProviderRequest) (int, any) {
		return http.StatusOK, map[string]any{
			"id": pi, "status": state, "amount": 2420, "amount_received": received, "currency": "eur",
			"customer": "cus_saved", "payment_method": "pm_saved",
			"metadata": map[string]string{"tenant_id": tenant.id, "topup_id": topup, "purpose": "automatic_prepaid", "automatic_topup_attempt_id": attempt},
		}
	}
	fixture.route(http.MethodPost, "/v1/payment_intents", receipt)
	fixture.route(http.MethodGet, "/v1/payment_intents/"+pi, receipt)

	if job := runProviderQueueJob(t, db, tenant.svc, "automatic_topup", attempt); job != (providerQueueJob{status: "pending"}) {
		t.Fatalf("job while Stripe processes the charge = %+v; want it pending, with no failed attempt", job)
	}
	if balance := admissionBalanceCents(t, db, tenant.id); balance != 0 {
		t.Fatalf("a charge still processing credited %d", balance)
	}
	state, received = "succeeded", 2420
	if job := runProviderQueueJob(t, db, tenant.svc, "automatic_topup", attempt); job != (providerQueueJob{status: "processed"}) {
		t.Fatalf("job after the charge was credited = %+v; want it processed, with no failed attempt", job)
	}
	calls := len(fixture.matching(http.MethodGet, "/v1/payment_intents/"+pi))
	if err := tenant.svc.processAutomaticTopup(ctx, tenant.id, attempt); err != nil {
		t.Fatalf("replay the finished top-up: %v", err)
	}
	if again := len(fixture.matching(http.MethodGet, "/v1/payment_intents/"+pi)); again != calls {
		t.Fatalf("a finished top-up read Stripe again: %d calls, then %d", calls, again)
	}
	if charges := len(fixture.matching(http.MethodPost, "/v1/payment_intents")); charges != 1 {
		t.Fatalf("charges = %d, want 1", charges)
	}
	if balance := admissionBalanceCents(t, db, tenant.id); balance != 2000 {
		t.Fatalf("wallet balance = %d, want 2000", balance)
	}
}
