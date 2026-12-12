//go:build schema_verify

package handlers

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/fx"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// failedCharge is an invoice whose automatic charge failed without an answer from its provider, so its attempt is due
// for a retry with the same idempotency key.
type failedCharge struct {
	db                        *sql.DB
	jobs                      *JobManager
	service                   *Service
	logs                      *logtest.Hook
	provider, tenant, invoice string
	payment                   string
	calls                     func() []recordedProviderRequest
	// sent counts the requests of the first charge. Go's HTTP client repeats a request that has an idempotency key when
	// a reused connection drops before the answer.
	sent int
}

// newFailedCharge makes the first charge through the provider's fake, which fails, and then lets the retry time pass.
func newFailedCharge(t *testing.T, db *sql.DB, provider string) *failedCharge {
	t.Helper()
	logger, logs := logtest.NewNullLogger()
	stripe, stripeClient := installStripeFixture(t)
	mollie, mollieClient := installMollieFixture(t)
	var answers atomic.Bool
	stripe.route(http.MethodGet, "/v1/customers/cus_retry", func(recordedProviderRequest) (int, any) {
		return http.StatusOK, map[string]any{"id": "cus_retry", "object": "customer",
			"invoice_settings": map[string]any{"default_payment_method": map[string]any{"id": "pm_retry", "object": "payment_method"}}}
	})
	stripe.route(http.MethodPost, "/v1/payment_intents", func(recordedProviderRequest) (int, any) {
		if !answers.Load() {
			panic(http.ErrAbortHandler) // drops the connection: an answer, even an error, would end the attempt
		}
		return http.StatusOK, map[string]any{"id": "pi_" + uuid.NewString(), "object": "payment_intent", "status": "processing"}
	})
	stripe.route(http.MethodGet, "/v1/refunds", func(recordedProviderRequest) (int, any) {
		return http.StatusOK, map[string]any{"object": "list", "data": []any{}}
	})
	mollie.route(http.MethodPost, "/v2/customers/cst_retry/payments", func(recordedProviderRequest) (int, any) {
		if !answers.Load() {
			return http.StatusServiceUnavailable, map[string]any{"status": 503, "title": "no answer"}
		}
		return http.StatusCreated, map[string]any{"resource": "payment", "id": "tr_" + uuid.NewString(), "status": "open"}
	})
	service := &Service{db: db, logger: logger, stripeClient: stripeClient, mollieClient: mollieClient}
	c := &failedCharge{db: db, service: service, jobs: &JobManager{db: db, logger: logger, billing: service}, logs: logs,
		provider: provider, tenant: uuid.NewString()}
	c.calls = func() []recordedProviderRequest {
		return append(stripe.matching(http.MethodPost, "/v1/payment_intents"), mollie.matching(http.MethodPost, "/v2/customers/cst_retry/payments")...)
	}
	// Each case uses its own provider customer rows, so drop those of the previous case.
	c.exec(t, `DELETE FROM purser.mollie_mandates`)
	c.exec(t, `DELETE FROM purser.mollie_customers`)
	c.exec(t, `UPDATE purser.tenant_subscriptions SET stripe_customer_id = NULL WHERE stripe_customer_id = 'cus_retry'`)
	c.exec(t, `UPDATE purser.billing_payment_attempts SET next_retry_at = NULL`) // earlier cases are not due
	c.exec(t, `INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, status, billing_model, payment_method, stripe_customer_id, presentment_currency)
VALUES ($1, $2, 'active', 'postpaid', $3::text, CASE WHEN $3::text = 'stripe' THEN 'cus_retry' END, 'USD')`, c.tenant, insertTierChangeTier(t, db, "20.00"), provider)
	c.exec(t, `INSERT INTO purser.mollie_customers (tenant_id, mollie_customer_id) VALUES ($1, 'cst_retry')`, c.tenant)
	c.exec(t, `INSERT INTO purser.mollie_mandates (tenant_id, mollie_customer_id, mollie_mandate_id, status, method)
VALUES ($1, 'cst_retry', 'mdt_retry', 'valid', 'creditcard')`, c.tenant)
	c.invoice = insertPresentedUSDInvoice(t, db, c.tenant, 2000, 2500, "1.25", time.Now().AddDate(0, 0, -1))

	if err := c.charge(t); err == nil || len(c.calls()) == 0 {
		t.Fatalf("the first charge = %v after %d calls, want a failed call", err, len(c.calls()))
	}
	c.sent = len(c.calls())
	answers.Store(true)
	if err := db.QueryRow(`SELECT payment.id::text FROM purser.billing_payments payment JOIN purser.billing_payment_attempts attempt ON attempt.payment_id = payment.id
WHERE payment.invoice_id = $1 AND payment.status = 'pending' AND attempt.status = 'provider_call_failed' AND attempt.next_retry_at > NOW()`, c.invoice).Scan(&c.payment); err != nil {
		t.Fatalf("the failed charge left no attempt to retry: %v", err)
	}
	c.exec(t, `UPDATE purser.billing_payment_attempts SET next_retry_at = NOW() - INTERVAL '1 minute' WHERE payment_id = $1`, c.payment)
	return c
}

func (c *failedCharge) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := c.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (c *failedCharge) charge(t *testing.T) error {
	t.Helper()
	if c.provider == "stripe" {
		return c.jobs.chargeStripeOverage(t.Context(), c.tenant, c.invoice, decimal.RequireFromString("25.00"), "USD")
	}
	return c.jobs.chargeMollieOverage(t.Context(), c.tenant, c.invoice, decimal.RequireFromString("25.00"), "USD")
}

// customerStartsPayment runs the statements CreatePayment runs a day later: it expires the old payment, and reserves
// another one, here with its provider payment already attached.
func (c *failedCharge) customerStartsPayment(t *testing.T) (reference string) {
	t.Helper()
	c.expire(t)
	return c.addCustomerPayment(t)
}

// expire fails the old payment the way Purser does once its provider reports that it ended.
func (c *failedCharge) expire(t *testing.T) {
	t.Helper()
	c.exec(t, `UPDATE purser.billing_payments SET status = 'failed', updated_at = NOW() WHERE id = $1 AND status = 'pending'`, c.payment)
	if status := c.paymentStatus(t); status != "failed" {
		t.Fatalf("the old payment is %s, want failed", status)
	}
}

func (c *failedCharge) addCustomerPayment(t *testing.T) string {
	t.Helper()
	reference := "pi_customer_" + uuid.NewString()
	now := time.Now()
	if err := purserdb.New(c.db).CreatePendingInvoicePayment(t.Context(), purserdb.CreatePendingInvoicePaymentParams{
		PaymentID: uuid.NewString(), InvoiceID: c.invoice, Method: "card", Amount: "25.00", Currency: "USD", TxID: reference,
		CreatedAt: sql.NullTime{Time: now, Valid: true}, OriginalAmountCents: 2500, EurAmountCents: 2000,
		FxUnitsPerEur: "1.25", FxSource: fx.SourceECB, FxReferenceDate: fx.Date(now.AddDate(0, 0, -1)),
	}); err != nil {
		t.Fatal(err)
	}
	return reference
}

func (c *failedCharge) paymentStatus(t *testing.T) (status string) {
	t.Helper()
	if err := c.db.QueryRow(`SELECT status FROM purser.billing_payments WHERE id = $1`, c.payment).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func (c *failedCharge) paymentAndAttempt(t *testing.T) (rows string) {
	t.Helper()
	if err := c.db.QueryRow(`SELECT jsonb_build_array(to_jsonb(payment), to_jsonb(attempt))::text
FROM purser.billing_payments payment JOIN purser.billing_payment_attempts attempt ON attempt.payment_id = payment.id
WHERE payment.id = $1`, c.payment).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// settle confirms the customer's payment, which pays the invoice.
func (c *failedCharge) settle(t *testing.T, provider, reference string) {
	t.Helper()
	if updated, err := c.service.updateInvoicePaymentStatus(provider, reference, c.invoice, "confirmed", nil,
		providerSettlementEvidence{TenantID: c.tenant, AmountCents: 2500, Currency: "USD"}); err != nil || !updated {
		t.Fatalf("settle the customer's payment: %v, %v", updated, err)
	}
	if status := invoiceStatus(t, c.db, c.invoice); status != "paid" {
		t.Fatalf("the invoice is %s, want paid", status)
	}
}

// reverse delivers Stripe refund and dispute events for the customer's payment through the webhook handler.
func (c *failedCharge) reverse(t *testing.T, reference string, events ...string) {
	t.Helper()
	chargeID, id := "ch_"+reference, "reversal_"+reference
	c.exec(t, `INSERT INTO purser.provider_payment_objects (provider, object_type, provider_object_id, tenant_id, metadata)
VALUES ('stripe', 'charge', $1, $2, jsonb_build_object('payment_intent_id', $3::text))`, chargeID, c.tenant, reference)
	for _, event := range events {
		kind, status, _ := strings.Cut(event, ":")
		// balance_transactions lists what the dispute took and returned. The two lost_ values are lost disputes whose
		// balance transactions differ; Stripe has no such statuses.
		var moved []map[string]any
		switch status {
		case "needs_response", "lost":
			moved = []map[string]any{{"amount": -2500}}
		case "lost_reinstated":
			status, moved = "lost", []map[string]any{{"amount": -2500}, {"amount": 2500}}
		case "lost_no_withdrawal":
			status = "lost"
		}
		object := map[string]any{"id": id, "charge": chargeID, "amount": 2500, "currency": "usd", "reason": "general", "status": status, "balance_transactions": moved}
		if kind == "charge.refunded" {
			object = map[string]any{"id": chargeID, "payment_intent": reference, "currency": "usd",
				"refunds": map[string]any{"data": []map[string]any{{"id": id, "amount": 2500, "currency": "usd", "status": "succeeded"}}}}
		}
		raw, err := json.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		payload := StripeWebhookPayload{ID: "evt_" + uuid.NewString(), Type: kind}
		payload.Data.Object = raw
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if ok, message, code := c.service.processStripeWebhookPayload(t.Context(), payload, "", body); !ok {
			t.Fatalf("%s: %d %s", event, code, message)
		}
	}
}

func (c *failedCharge) due(t *testing.T) (due bool) {
	t.Helper()
	if err := c.db.QueryRow(`SELECT status = 'provider_call_failed' AND next_retry_at <= NOW() FROM purser.billing_payment_attempts WHERE payment_id = $1`, c.payment).Scan(&due); err != nil {
		t.Fatal(err)
	}
	return due
}

// TestPaymentRetryNeverChargesAnOldPayment_RealPG runs the hourly retry for a charge whose outcome is unknown, after
// the customer paid, or started to pay, the invoice another way. By then the provider may have dropped the old
// idempotency key and would charge the customer again.
func TestPaymentRetryNeverChargesAnOldPayment_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	storeRate(t, db, "USD", time.Now().AddDate(0, 0, -1), "1.2500")
	for _, provider := range []string{"stripe", "mollie"} {
		requireNoCall := func(t *testing.T, c *failedCharge) {
			t.Helper()
			c.jobs.retryProviderPaymentAttempts(t.Context())
			if calls := c.calls(); len(calls) != c.sent {
				t.Errorf("the retry called the provider again, with key %s", calls[len(calls)-1].idempotencyKey)
			}
		}
		for name, tc := range map[string]struct {
			invoice string
			events  []string
		}{
			"refund":                         {"pending", []string{"charge.refunded"}},
			"withdrawn dispute":              {"pending", []string{"charge.dispute.funds_withdrawn:needs_response"}},
			"lost dispute":                   {"pending", []string{"charge.dispute.closed:lost"}},
			"won dispute":                    {"paid", []string{"charge.dispute.closed:won"}},
			"won dispute after a withdrawal": {"pending", []string{"charge.dispute.funds_withdrawn:needs_response", "charge.dispute.closed:won"}},
			"reinstated dispute":             {"paid", []string{"charge.dispute.funds_withdrawn:needs_response", "charge.dispute.funds_reinstated:won"}},
		} {
			t.Run(provider+"/invoice after a "+name, func(t *testing.T) {
				c := newFailedCharge(t, db, provider)
				reference := c.customerStartsPayment(t)
				c.settle(t, "stripe", reference)
				c.reverse(t, reference, tc.events...)
				if status := invoiceStatus(t, db, c.invoice); status != tc.invoice {
					t.Errorf("the invoice is %s, want %s", status, tc.invoice)
				}
				requireNoCall(t, c)
			})
		}

		t.Run(provider+"/invoice reopened by a refund of a Mollie payment", func(t *testing.T) {
			c := newFailedCharge(t, db, provider)
			reference := c.customerStartsPayment(t)
			c.settle(t, "mollie", reference)
			if applied, err := c.service.applyProviderReversal(t.Context(), providerReversalInput{provider: "mollie", reversalType: "refund",
				providerReversalID: "mollie-refund:" + reference, providerPaymentID: reference, amountCents: 2500, currency: "USD"}); err != nil || !applied {
				t.Fatalf("refund the Mollie payment: %v, %v", applied, err)
			}
			if status := invoiceStatus(t, db, c.invoice); status != "pending" {
				t.Fatalf("the invoice is %s, want pending", status)
			}
			requireNoCall(t, c)
		})

		t.Run(provider+"/failed checkout leaves an automatic payment alone", func(t *testing.T) {
			c := newFailedCharge(t, db, provider)
			before := c.paymentAndAttempt(t)
			if released, err := purserdb.New(db).MarkPendingInvoicePaymentFailed(t.Context(), c.payment); err != nil || released != 0 {
				t.Errorf("release the payment: %d, %v, want 0 rows", released, err)
			}
			if after := c.paymentAndAttempt(t); after != before {
				t.Errorf("the payment and attempt are\n%s\nwant\n%s", after, before)
			}
			if calls := len(c.calls()); calls != c.sent {
				t.Errorf("the provider got %d requests, want %d", calls, c.sent)
			}
		})

		// Only SQL can release the payment here: the release query leaves every payment with an ID alone. A replica
		// without that condition, or one before an upgrade, can have released it and left its attempt due.
		t.Run(provider+"/customer is paying after a failed checkout released the payment", func(t *testing.T) {
			c := newFailedCharge(t, db, provider)
			c.exec(t, `UPDATE purser.billing_payments SET status = 'failed', updated_at = NOW() WHERE id = $1`, c.payment)
			c.addCustomerPayment(t)
			if !c.due(t) {
				t.Fatal("the attempt is not due any more")
			}
			requireNoCall(t, c)
		})

		// The old payment cannot normally stay pending here, so this inserts the customer's payment next to it. It
		// shows that a reopened invoice alone stops the retry.
		t.Run(provider+"/reopened invoice whose old payment is still pending", func(t *testing.T) {
			c := newFailedCharge(t, db, provider)
			reference := c.addCustomerPayment(t)
			c.settle(t, "stripe", reference)
			c.reverse(t, reference, "charge.refunded")
			if status, old := invoiceStatus(t, db, c.invoice), c.paymentStatus(t); status != "pending" || old != "pending" {
				t.Fatalf("the invoice is %s and its old payment %s, want both pending", status, old)
			}
			requireNoCall(t, c)
		})

		// No reversal: collection was impossible for a day, and works again while the customer's payment is open.
		for name, block := range map[string]func(*testing.T, *failedCharge) (restore func()){
			"the subscription is inactive": func(t *testing.T, c *failedCharge) func() {
				c.exec(t, `UPDATE purser.tenant_subscriptions SET status = 'past_due' WHERE tenant_id = $1`, c.tenant)
				return func() {
					c.exec(t, `UPDATE purser.tenant_subscriptions SET status = 'active' WHERE tenant_id = $1`, c.tenant)
				}
			},
			"there is no saved card or mandate": func(t *testing.T, c *failedCharge) func() {
				c.exec(t, `UPDATE purser.mollie_mandates SET status = 'pending' WHERE tenant_id = $1`, c.tenant)
				c.exec(t, `UPDATE purser.tenant_subscriptions SET stripe_customer_id = NULL WHERE tenant_id = $1`, c.tenant)
				return func() {
					c.exec(t, `UPDATE purser.mollie_mandates SET status = 'valid' WHERE tenant_id = $1`, c.tenant)
					c.exec(t, `UPDATE purser.tenant_subscriptions SET stripe_customer_id = 'cus_retry' WHERE tenant_id = $1 AND payment_method = 'stripe'`, c.tenant)
				}
			},
			"the provider is not configured": func(_ *testing.T, c *failedCharge) func() {
				stripeClient, mollieClient := c.service.stripeClient, c.service.mollieClient
				c.service.stripeClient, c.service.mollieClient = nil, nil
				return func() { c.service.stripeClient, c.service.mollieClient = stripeClient, mollieClient }
			},
			"Purser was down": func(*testing.T, *failedCharge) func() { return func() {} },
		} {
			t.Run(provider+"/customer is paying after "+name, func(t *testing.T) {
				c := newFailedCharge(t, db, provider)
				restore := block(t, c)
				if name != "Purser was down" {
					requireNoCall(t, c)
					if !c.due(t) {
						t.Fatal("the attempt is not due any more")
					}
				}
				c.customerStartsPayment(t)
				restore()
				requireNoCall(t, c)
			})
		}

		// The job selects its attempts before it reads any subscription, so a lock on that table stops it between the
		// selection and the charge. Only the check in the charge function can notice the payment that expires there.
		t.Run(provider+"/payment expires between its selection and its charge", func(t *testing.T) {
			c := newFailedCharge(t, db, provider)
			lock, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = lock.Rollback() }()
			if _, err = lock.ExecContext(t.Context(), `LOCK TABLE purser.tenant_subscriptions IN ACCESS EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.jobs.retryProviderPaymentAttempts(t.Context())
			}()
			for waiting, deadline := false, time.Now().Add(10*time.Second); !waiting; time.Sleep(10 * time.Millisecond) {
				if err = db.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND relation = 'purser.tenant_subscriptions'::regclass)`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if time.Now().After(deadline) {
					t.Fatal("the retry did not select the attempt and wait to charge it")
				}
			}
			c.expire(t)
			if err = lock.Rollback(); err != nil {
				t.Fatal(err)
			}
			<-done
			if len(c.calls()) != c.sent {
				t.Error("charged a payment that expired after its attempt was selected")
			}
		})

		for _, status := range []string{"failed", "confirmed"} {
			t.Run(provider+"/direct charge of a "+status+" payment", func(t *testing.T) {
				c := newFailedCharge(t, db, provider)
				c.exec(t, `UPDATE purser.billing_payments SET status = $2 WHERE id = $1`, c.payment, status)
				// A confirmed payment would leave nothing to pay, which InvoicePaymentFX refuses before this guard.
				c.exec(t, `UPDATE purser.billing_invoices SET amount = 40, presentment_amount_cents = 5000 WHERE id = $1`, c.invoice)
				state := func() (text string) {
					t.Helper()
					if err := db.QueryRow(`SELECT concat_ws('|', payment.status, attempt.status, attempt.next_retry_at, attempt.updated_at, intent.status, intent.attempt_count)
FROM purser.billing_payments payment JOIN purser.billing_payment_attempts attempt ON attempt.payment_id = payment.id
JOIN purser.payment_provider_intents intent ON intent.id = attempt.intent_id WHERE payment.id = $1`, c.payment).Scan(&text); err != nil {
						t.Fatal(err)
					}
					return text
				}
				before := state()
				c.logs.Reset()
				if err := c.charge(t); err != nil {
					t.Error(err)
				}
				if len(c.calls()) != c.sent {
					t.Error("charged a payment that is no longer pending")
				}
				if after := state(); after != before {
					t.Errorf("the payment, attempt and intent changed from %s to %s", before, after)
				}
				warned := 0
				for _, entry := range c.logs.AllEntries() {
					if entry.Level == logrus.WarnLevel && entry.Data["payment_id"] == c.payment && entry.Data["status"] == status {
						warned++
						if line, err := entry.String(); err != nil || strings.Contains(line, c.tenant) {
							t.Errorf("the warning names the customer: %s (%v)", line, err)
						}
					}
				}
				if warned != 1 {
					t.Errorf("%d warnings, want 1", warned)
				}
			})
		}

		t.Run(provider+"/a pending payment of an invoice that was never reopened is retried once", func(t *testing.T) {
			c := newFailedCharge(t, db, provider)
			c.jobs.retryProviderPaymentAttempts(t.Context())
			c.jobs.retryProviderPaymentAttempts(t.Context())
			calls := c.calls()
			if len(calls) != c.sent+1 || calls[c.sent].idempotencyKey != calls[0].idempotencyKey || calls[0].idempotencyKey == "" || string(calls[c.sent].body) != string(calls[0].body) || calls[c.sent].form.Encode() != calls[0].form.Encode() {
				t.Fatalf("%d calls: %+v; want the first charge and one identical retry", len(calls), calls)
			}
		})
	}
}
