//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"frameworks/api_billing/internal/database/purserdb"
	billingmollie "frameworks/api_billing/internal/mollie"

	"github.com/google/uuid"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// Only Mollie's own answer that a payment does not exist finishes its notification. Any other failed lookup keeps the
// notification, which then records the refund it announced, and leaves later Stripe events alone.
func TestMollieLookupFailureKeepsNotification_RealPG(t *testing.T) { //nolint:funlen // Every lookup failure runs the same recovery.
	db := startPurserUsageRealPG(t)
	const apiKey, bodyText = "test_secretkeymustnotbelogged", "bodymustnotbelogged"
	mollieBody := func(status, title string) string {
		return `{"status":` + status + `,"title":"` + title + `","detail":"` + bodyText + `"}`
	}
	notFound := mollieBody("404", "Not Found")
	type answer struct {
		status  int
		body    string
		chunked bool
		err     error
	}
	newService := func(t *testing.T, current *answer) (*Service, *logtest.Hook) {
		t.Helper()
		logger, logs := logtest.NewNullLogger()
		transport := testRoundTripFunc(func(*http.Request) (*http.Response, error) {
			if current.err != nil {
				return nil, current.err
			}
			response := &http.Response{StatusCode: current.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(current.body)), ContentLength: int64(len(current.body))}
			if current.chunked {
				response.ContentLength = -1
			}
			return response, nil
		})
		client, err := billingmollie.NewClient(billingmollie.Config{APIKey: apiKey, Logger: logger, HTTPClient: &http.Client{Transport: transport}})
		if err != nil {
			t.Fatal(err)
		}
		return &Service{db: db, logger: logger, mollieClient: client}, logs
	}

	for name, tc := range map[string]struct {
		answer
		reason string
	}{
		"network error":             {answer{err: errors.New("connection reset by peer")}, "connection reset by peer"},
		"timeout":                   {answer{err: context.DeadlineExceeded}, "context deadline exceeded"},
		"unauthorized":              {answer{status: 401, body: mollieBody("401", "Unauthorized Request")}, "401"},
		"forbidden":                 {answer{status: 403, body: mollieBody("403", "Forbidden")}, "403"},
		"rate limit":                {answer{status: 429, body: mollieBody("429", "Too Many Requests"), chunked: true}, "429"},
		"server error":              {answer{status: 500, body: bodyText, chunked: true}, "500"},
		"unavailable":               {answer{status: 503, body: mollieBody("503", "Service Unavailable")}, "503"},
		"404 page of a proxy":       {answer{status: 404, body: "<html>" + bodyText + "</html>"}, "404"},
		"chunked 404 of a proxy":    {answer{status: 404, body: "<html>" + bodyText + "</html>", chunked: true}, "404"},
		"bad gateway with 404 body": {answer{status: 502, body: notFound}, "502"},
	} {
		t.Run(name, func(t *testing.T) {
			current := tc.answer
			service, logs := newService(t, &current)
			source, _ := mollieInvoiceSource(t, db, seedPrepaidLedgerTenant(t, db))
			if ok, message, code := service.ProcessMollieWebhookGRPC([]byte("id="+source.payment), nil); !ok {
				t.Fatalf("enqueue: %d %s", code, message)
			}
			stripeEvent := "evt_" + uuid.NewString()
			enqueueStripeEvent(t, service, stripeEvent, "customer.created", map[string]any{"id": "cus_other"})

			webhookInboxWorker(db, service).Drain(t.Context())
			if status, attempts, _, deferred := inboxState(t, db, "mollie", source.payment); status != "failed" || attempts != 1 || !deferred {
				t.Errorf("notification after the failed lookup: status=%s attempts=%d deferred=%v, want failed, 1, true", status, attempts, deferred)
			}
			if status, _, _, _ := inboxState(t, db, "stripe", stripeEvent); status != "processed" {
				t.Errorf("the Stripe event behind it is %s, want processed in the same pass", status)
			}
			logged := ""
			for _, entry := range logs.AllEntries() {
				line, err := entry.String()
				if err != nil {
					t.Fatal(err)
				}
				logged += line
			}
			if !strings.Contains(logged, tc.reason) || strings.Contains(logged, bodyText) || strings.Contains(logged, apiKey) {
				t.Errorf("want the reason %q and no body or key in the log:\n%s", tc.reason, logged)
			}

			current = answer{status: 200, body: `{"id":"` + source.payment + `","status":"authorized","amountRefunded":{"currency":"EUR","value":"21.00"}}`}
			makeInboxDue(t, db)
			webhookInboxWorker(db, service).Drain(t.Context())
			if status, _, _, _ := inboxState(t, db, "mollie", source.payment); status != "processed" {
				t.Errorf("notification after Mollie recovered = %s, want processed", status)
			}
			if total := source.recorded(t, db, "refund"); total != 2100 {
				t.Errorf("recorded refunds = %d, want 2100", total)
			}
		})
	}

	for name, chunked := range map[string]bool{"404 from Mollie": false, "chunked 404 from Mollie": true} {
		t.Run(name, func(t *testing.T) {
			service, _ := newService(t, &answer{status: 404, body: notFound, chunked: chunked})
			id := "tr_" + uuid.NewString()
			if ok, message, code := service.ProcessMollieWebhookGRPC([]byte("id="+id), nil); !ok {
				t.Fatalf("enqueue: %d %s", code, message)
			}
			webhookInboxWorker(db, service).Drain(t.Context())
			if status, attempts, _, _ := inboxState(t, db, "mollie", id); status != "processed" || attempts != 0 {
				t.Errorf("unknown payment: status=%s attempts=%d, want processed, 0", status, attempts)
			}
		})
	}

	// Checkout recovery calls the handler directly and must see why the lookup failed.
	t.Run("checkout recovery", func(t *testing.T) {
		service, _ := newService(t, &answer{status: 503, body: mollieBody("503", "Service Unavailable")})
		tenant, intent := uuid.NewString(), uuid.NewString()
		if _, err := db.Exec(`INSERT INTO purser.payment_provider_intents(id,tenant_id,provider,purpose,status,currency,idempotency_key) VALUES($1::uuid,$2,'mollie','mollie_first_payment','provider_open','EUR',$1::text)`, intent, tenant); err != nil {
			t.Fatal(err)
		}
		row, err := purserdb.New(db).GetProviderCheckoutReservation(t.Context(), purserdb.GetProviderCheckoutReservationParams{TenantID: tenant, IntentID: intent})
		if err != nil {
			t.Fatal(err)
		}
		err = service.reconcileRecoveredMollieCheckout(t.Context(), row, "tr_recovered")
		if err == nil || errors.Is(err, errMollieUnknownPayment) || errors.Is(err, sql.ErrNoRows) || !strings.Contains(err.Error(), "503") || strings.Contains(err.Error(), bodyText) {
			t.Fatalf("recovery error = %v, want the 503 without its body", err)
		}
	})
}
