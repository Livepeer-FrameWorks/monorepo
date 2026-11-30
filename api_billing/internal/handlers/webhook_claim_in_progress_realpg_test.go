//go:build schema_verify

package handlers

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/outbox"
	"github.com/google/uuid"
)

func webhookInboxWorker(db *sql.DB, service *Service) *outbox.Worker[providerWebhookPayload] {
	return &outbox.Worker[providerWebhookPayload]{Config: providerWebhookWorkerConfig(), Store: &providerWebhookInboxStore{db: db},
		Dispatcher: &providerWebhookDispatcher{service: service}, Logger: service.logger}
}

func inboxState(t *testing.T, db *sql.DB, provider, key string) (status string, attempts, waits int, deferred bool) {
	t.Helper()
	if err := db.QueryRowContext(t.Context(), `SELECT status, attempts, wait_attempts, next_attempt_at > NOW() + INTERVAL '30 seconds'
		FROM purser.provider_webhook_inbox WHERE provider = $1 AND event_key LIKE $2 || '%'`, provider, key).Scan(&status, &attempts, &waits, &deferred); err != nil {
		t.Fatal(err)
	}
	return status, attempts, waits, deferred
}

// makeInboxDue lets the backoff of every unfinished inbox item pass.
func makeInboxDue(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `UPDATE purser.provider_webhook_inbox SET next_attempt_at = NOW() WHERE status <> 'processed'`); err != nil {
		t.Fatal(err)
	}
}

func enqueueStripeEvent(t *testing.T, service *Service, id, kind string, object map[string]any) StripeWebhookPayload {
	t.Helper()
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	payload := StripeWebhookPayload{ID: id, Type: kind}
	payload.Data.Object = raw
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if ok, message, code := service.enqueueProviderWebhook(t.Context(), "stripe", id, nil, body); !ok {
		t.Fatalf("enqueue %s: %d %s", id, code, message)
	}
	return payload
}

// A fresh claim on a webhook event says only that a worker started on it. The worker can have stopped before it settled
// the event, so an inbox item that meets the claim waits for it to settle or expire.
func TestWebhookClaimInProgressKeepsInboxItem_RealPG(t *testing.T) {
	expire := func(t *testing.T, db *sql.DB) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), `UPDATE purser.webhook_events SET received_at = NOW() - INTERVAL '3 minutes' WHERE status = 'claimed'`); err != nil {
			t.Fatal(err)
		}
		makeInboxDue(t, db)
	}
	eventStatus := func(t *testing.T, db *sql.DB) (status string) {
		t.Helper()
		if err := db.QueryRowContext(t.Context(), `SELECT status FROM purser.webhook_events`).Scan(&status); err != nil {
			t.Fatal(err)
		}
		return status
	}

	t.Run("stripe", func(t *testing.T) {
		db := startPurserUsageRealPG(t)
		service := &Service{db: db, logger: logging.NewLogger()}
		tenant := seedPrepaidLedgerTenant(t, db)
		if _, err := db.Exec(`UPDATE purser.tenant_subscriptions SET stripe_customer_id = 'cus_claim' WHERE tenant_id = $1`, tenant); err != nil {
			t.Fatal(err)
		}
		payload := enqueueStripeEvent(t, service, "evt_claim", "invoice.payment_failed",
			map[string]any{"id": "in_claim", "customer": "cus_claim", "amount_due": 2400, "currency": "eur"})
		// The worker that claimed the event stopped before it settled it.
		if claim, err := service.claimWebhookEvent(t.Context(), "stripe", payload.ID, payload.Type, "", []byte(`{}`)); err != nil || !claim.claimed {
			t.Fatalf("claim = %+v, %v", claim, err)
		}
		webhookInboxWorker(db, service).Drain(t.Context())
		if status, attempts, waits, deferred := inboxState(t, db, "stripe", "evt_claim"); status != "pending" || attempts != 0 || waits != 1 || !deferred {
			t.Errorf("inbox during the claim: status=%s attempts=%d waits=%d deferred=%v, want pending, 0, 1, true", status, attempts, waits, deferred)
		}
		if status := eventStatus(t, db); status != "claimed" {
			t.Errorf("the event is %s, want the other worker's claim untouched", status)
		}
		expire(t, db)
		webhookInboxWorker(db, service).Drain(t.Context())
		var dunning int
		if err := db.QueryRow(`SELECT dunning_attempts FROM purser.tenant_subscriptions WHERE tenant_id = $1`, tenant).Scan(&dunning); err != nil {
			t.Fatal(err)
		}
		if status, _, _, _ := inboxState(t, db, "stripe", "evt_claim"); status != "processed" || dunning != 1 {
			t.Errorf("after the claim expired: inbox=%s failed payments=%d, want processed, 1", status, dunning)
		}
	})

	t.Run("mollie", func(t *testing.T) {
		db := startPurserUsageRealPG(t)
		fixture, client := installMollieFixture(t)
		service := &Service{db: db, logger: logging.NewLogger(), mollieClient: client}
		source, _ := mollieInvoiceSource(t, db, seedPrepaidLedgerTenant(t, db))
		fixture.route(http.MethodGet, "/v2/payments/"+source.payment, func(recordedProviderRequest) (int, any) {
			return 200, map[string]any{"id": source.payment, "status": "authorized", "amountRefunded": map[string]string{"currency": "EUR", "value": "21.00"}}
		})
		if ok, message, code := service.ProcessMollieWebhookGRPC([]byte("id="+source.payment), nil); !ok {
			t.Fatalf("enqueue: %d %s", code, message)
		}
		payment, err := client.GetPayment(t.Context(), source.payment)
		if err != nil {
			t.Fatal(err)
		}
		if claim, claimErr := service.claimWebhookEvent(t.Context(), "mollie", mollieEventIDForPayment(payment, "authorized"), "payment", "", nil); claimErr != nil || !claim.claimed {
			t.Fatalf("claim = %+v, %v", claim, claimErr)
		}
		webhookInboxWorker(db, service).Drain(t.Context())
		if status, attempts, waits, deferred := inboxState(t, db, "mollie", source.payment); status != "pending" || attempts != 0 || waits != 1 || !deferred {
			t.Errorf("inbox during the claim: status=%s attempts=%d waits=%d deferred=%v, want pending, 0, 1, true", status, attempts, waits, deferred)
		}
		if status := eventStatus(t, db); status != "claimed" {
			t.Errorf("the event is %s, want the other worker's claim untouched", status)
		}
		expire(t, db)
		webhookInboxWorker(db, service).Drain(t.Context())
		if total := source.recorded(t, db, "refund"); total != 2100 {
			t.Errorf("recorded refunds after the claim expired = %d, want 2100", total)
		}
	})

	// Checkout recovery processes the event directly. Its wait must not count as a failure.
	t.Run("stripe checkout recovery", func(t *testing.T) {
		db := startPurserUsageRealPG(t)
		service := &Service{db: db, logger: logging.NewLogger()}
		row := purserdb.GetProviderCheckoutReservationRow{ID: uuid.NewString(), TenantID: uuid.NewString()}
		if _, err := db.Exec(`INSERT INTO purser.payment_provider_intents(id,tenant_id,provider,purpose,status,currency,idempotency_key) VALUES($1::uuid,$2,'stripe','tenant_subscription_checkout','provider_open','EUR',$1::text)`, row.ID, row.TenantID); err != nil {
			t.Fatal(err)
		}
		key := "recovered-checkout:" + row.ID + ":paid"
		if claim, err := service.claimWebhookEvent(t.Context(), "stripe", key, "checkout.session.completed", "", []byte(`{}`)); err != nil || !claim.claimed {
			t.Fatalf("claim = %+v, %v", claim, err)
		}
		session := []byte(`{"metadata":{"tenant_id":"` + row.TenantID + `"}}`)
		if err := service.reconcileRecoveredStripeCheckout(t.Context(), row, session, time.Now(), "paid"); settlementOutcome(err) != "waiting" {
			t.Fatalf("recovery during the claim = %v, want a wait", err)
		}
	})

	// A failed prepaid credit returns no event ID, so the handler's own claim stays fresh during the first retry.
	t.Run("mollie failure after its own claim", func(t *testing.T) {
		db := startPurserUsageRealPG(t)
		fixture, client := installMollieFixture(t)
		service := &Service{db: db, logger: logging.NewLogger(), mollieClient: client}
		fixture.route(http.MethodGet, "/v2/payments/tr_prepaid", func(recordedProviderRequest) (int, any) {
			return 200, map[string]any{"id": "tr_prepaid", "status": "paid", "metadata": map[string]string{
				"purpose": "prepaid", "tenant_id": uuid.NewString(), "topup_id": uuid.NewString()}}
		})
		if ok, message, code := service.ProcessMollieWebhookGRPC([]byte("id=tr_prepaid"), nil); !ok {
			t.Fatalf("enqueue: %d %s", code, message)
		}
		webhookInboxWorker(db, service).Drain(t.Context())
		if status, _, _, _ := inboxState(t, db, "mollie", "tr_prepaid"); status != "failed" {
			t.Fatalf("inbox after the failure = %s, want failed", status)
		}
		makeInboxDue(t, db)
		webhookInboxWorker(db, service).Drain(t.Context())
		if status, _, _, _ := inboxState(t, db, "mollie", "tr_prepaid"); status == "processed" {
			t.Error("the first retry finished a top-up that was never credited")
		}
	})
}
