//go:build schema_verify

package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

// The card a Stripe top-up was paid with is stored on the top-up from the charge Stripe reports, whether the
// settlement arrives as a charge.updated webhook or is read back from the PaymentIntent. The first card recorded
// stays; a payment that is not a top-up records nothing.
func TestStripeTopupRecordsItsCardAtSettlement_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	ctx := context.Background()
	fixture, stripeClient := installStripeFixture(t)
	service := &Service{db: db, logger: logging.NewLogger(), stripeClient: stripeClient}
	settlements := newProviderSettlementQueries(db)
	tenant := uuid.NewString()
	created := time.Now().Add(-time.Hour)

	topup := func(payment string) string {
		t.Helper()
		id := uuid.NewString()
		if _, err := db.ExecContext(ctx, `INSERT INTO purser.pending_topups(id,tenant_id,provider,amount_cents,currency,status,expires_at,provider_payment_id,original_amount_cents,original_currency,eur_amount_cents,fx_units_per_eur,fx_source,fx_reference_date)
VALUES($1,$2,'stripe',1000,'EUR','completed',NOW(),$3,1000,'EUR',1000,1,'identity',CURRENT_DATE)`, id, tenant, payment); err != nil {
			t.Fatal(err)
		}
		settlements.insertPending(t, tenant, "stripe", payment, 1000, "EUR")
		return id
	}
	card := func(id string) (brand, last4 string, month, year int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(card_brand,''),COALESCE(card_last4,''),COALESCE(card_exp_month,0),COALESCE(card_exp_year,0) FROM purser.pending_topups WHERE tenant_id=$1 AND id=$2`, tenant, id).Scan(&brand, &last4, &month, &year); err != nil {
			t.Fatal(err)
		}
		return brand, last4, month, year
	}
	webhookTopup, retryTopup := topup("pi_card_webhook"), topup("pi_card_retry")
	settlements.insertPending(t, tenant, "stripe", "pi_not_a_topup", 1000, "EUR")
	if _, err := db.ExecContext(ctx, `UPDATE purser.provider_settlements SET updated_at = NOW() - INTERVAL '11 minutes' WHERE provider_payment_id = 'pi_card_retry'`); err != nil {
		t.Fatal(err)
	}
	balanceTransaction := func(payment string) map[string]any {
		return map[string]any{"id": "txn_" + payment, "object": "balance_transaction", "amount": 1000, "fee": 30, "net": 970, "currency": "eur", "created": created.Unix()}
	}
	for _, payment := range []string{"pi_card_webhook", "pi_not_a_topup"} {
		fixture.route(http.MethodGet, "/v1/balance_transactions/txn_"+payment, func(recordedProviderRequest) (int, any) {
			return http.StatusOK, balanceTransaction(payment)
		})
	}
	fixture.route(http.MethodGet, "/v1/payment_intents/pi_card_retry", func(recordedProviderRequest) (int, any) {
		return http.StatusOK, map[string]any{"id": "pi_card_retry", "object": "payment_intent", "latest_charge": map[string]any{
			"id": "ch_card_retry", "object": "charge", "balance_transaction": balanceTransaction("pi_card_retry"),
			"payment_method_details": map[string]any{"type": "card", "card": map[string]any{"brand": "mastercard", "last4": "4444", "exp_month": 3, "exp_year": 2031}},
		}}
	})
	chargeUpdated := func(payment, last4 string) {
		t.Helper()
		charge, err := json.Marshal(map[string]any{"id": "ch_" + payment, "payment_intent": payment, "balance_transaction": "txn_" + payment, "currency": "eur", "amount": 1000,
			"payment_method_details": map[string]any{"type": "card", "card": map[string]any{"brand": "visa", "last4": last4, "exp_month": 12, "exp_year": 2030}}})
		if err != nil {
			t.Fatal(err)
		}
		payload := StripeWebhookPayload{ID: "evt_" + uuid.NewString(), Type: "charge.updated"}
		payload.Data.Object = charge
		if err := service.handleStripeChargeUpdatedContext(ctx, payload); err != nil {
			t.Fatalf("charge.updated: %v", err)
		}
	}

	chargeUpdated("pi_card_webhook", "4242")
	if brand, last4, month, year := card(webhookTopup); brand != "visa" || last4 != "4242" || month != 12 || year != 2030 {
		t.Fatalf("webhook top-up card = %s %s %d/%d, want visa 4242 12/2030", brand, last4, month, year)
	}
	chargeUpdated("pi_card_webhook", "1881")
	if _, last4, _, _ := card(webhookTopup); last4 != "4242" {
		t.Fatalf("a later charge replaced the recorded card with %s", last4)
	}
	chargeUpdated("pi_not_a_topup", "0005")

	if err := service.retryStripeSettlements(ctx, time.Now()); err != nil {
		t.Fatalf("retryStripeSettlements: %v", err)
	}
	if brand, last4, month, year := card(retryTopup); brand != "mastercard" || last4 != "4444" || month != 3 || year != 2031 {
		t.Fatalf("retried top-up card = %s %s %d/%d, want mastercard 4444 3/2031", brand, last4, month, year)
	}
	var cards int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM purser.pending_topups WHERE card_last4 IS NOT NULL`).Scan(&cards); err != nil || cards != 2 {
		t.Fatalf("%d top-ups have a card (%v), want the two paid ones", cards, err)
	}
}

// The card of a Stripe top-up is written in the transaction that records its settlement: a settlement write that
// fails leaves no card behind, a card write that fails leaves the settlement pending, and the next delivery records
// both.
func TestStripeTopupCardCommitsWithItsSettlement_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	ctx := context.Background()
	fixture, stripeClient := installStripeFixture(t)
	service := &Service{db: db, logger: logging.NewLogger(), stripeClient: stripeClient}
	settlements := newProviderSettlementQueries(db)
	tenant := uuid.NewString()
	topup := uuid.NewString()
	const payment = "pi_card_atomic"
	if _, err := db.ExecContext(ctx, `INSERT INTO purser.pending_topups(id,tenant_id,provider,amount_cents,currency,status,expires_at,provider_payment_id,original_amount_cents,original_currency,eur_amount_cents,fx_units_per_eur,fx_source,fx_reference_date)
VALUES($1,$2,'stripe',1000,'EUR','completed',NOW(),$3,1000,'EUR',1000,1,'identity',CURRENT_DATE)`, topup, tenant, payment); err != nil {
		t.Fatal(err)
	}
	settlements.insertPending(t, tenant, "stripe", payment, 1000, "EUR")
	fixture.route(http.MethodGet, "/v1/balance_transactions/txn_"+payment, func(recordedProviderRequest) (int, any) {
		return http.StatusOK, map[string]any{"id": "txn_" + payment, "object": "balance_transaction", "amount": 1000, "fee": 30, "net": 970, "currency": "eur", "created": time.Now().Add(-time.Hour).Unix()}
	})
	chargeUpdated := func() error {
		t.Helper()
		charge, err := json.Marshal(map[string]any{"id": "ch_" + payment, "payment_intent": payment, "balance_transaction": "txn_" + payment, "currency": "eur", "amount": 1000,
			"payment_method_details": map[string]any{"type": "card", "card": map[string]any{"brand": "visa", "last4": "4242", "exp_month": 12, "exp_year": 2030}}})
		if err != nil {
			t.Fatal(err)
		}
		payload := StripeWebhookPayload{ID: "evt_" + uuid.NewString(), Type: "charge.updated"}
		payload.Data.Object = charge
		return service.handleStripeChargeUpdatedContext(ctx, payload)
	}
	state := func() (settlement, last4 string) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT s.status, COALESCE(p.card_last4,'') FROM purser.provider_settlements s JOIN purser.pending_topups p ON p.provider_payment_id = s.provider_payment_id
WHERE s.provider = 'stripe' AND s.provider_payment_id = $1`, payment).Scan(&settlement, &last4); err != nil {
			t.Fatal(err)
		}
		return settlement, last4
	}
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE FUNCTION purser.test_injected_write_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected write failure'; END $$`)

	exec(`CREATE TRIGGER test_fail_settlement BEFORE UPDATE ON purser.provider_settlements FOR EACH ROW WHEN (NEW.status = 'recorded') EXECUTE FUNCTION purser.test_injected_write_failure()`)
	if err := chargeUpdated(); err == nil {
		t.Fatal("charge.updated succeeded although its settlement write failed")
	}
	if settlement, last4 := state(); settlement != "pending" || last4 != "" {
		t.Fatalf("after a failed settlement write: settlement %s, card %q; want pending and no card", settlement, last4)
	}
	exec(`DROP TRIGGER test_fail_settlement ON purser.provider_settlements`)

	exec(`CREATE TRIGGER test_fail_card BEFORE UPDATE ON purser.pending_topups FOR EACH ROW WHEN (NEW.card_last4 IS NOT NULL) EXECUTE FUNCTION purser.test_injected_write_failure()`)
	if err := chargeUpdated(); err == nil {
		t.Fatal("charge.updated succeeded although its card write failed")
	}
	if settlement, last4 := state(); settlement != "pending" || last4 != "" {
		t.Fatalf("after a failed card write: settlement %s, card %q; want pending and no card", settlement, last4)
	}
	exec(`DROP TRIGGER test_fail_card ON purser.pending_topups`)

	if err := chargeUpdated(); err != nil {
		t.Fatalf("charge.updated: %v", err)
	}
	if settlement, last4 := state(); settlement == "pending" || last4 != "4242" {
		t.Fatalf("after a clean delivery: settlement %s, card %q; want it recorded with card 4242", settlement, last4)
	}
}
