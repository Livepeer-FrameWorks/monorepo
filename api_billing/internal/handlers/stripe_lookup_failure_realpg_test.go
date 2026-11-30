//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

// failingQuery opens connections to a database on which the query named fail returns an error.
type failingQuery struct {
	db   *sql.DB
	fail string
}

type postgresConn interface {
	driver.Conn
	driver.QueryerContext
	driver.ExecerContext
	driver.ConnBeginTx
}

type failingQueryConn struct {
	postgresConn
	session *sql.Conn
	source  *failingQuery
}

func (f *failingQuery) Driver() driver.Driver { return f.db.Driver() }

func (f *failingQuery) Connect(ctx context.Context) (driver.Conn, error) {
	session, err := f.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	conn := &failingQueryConn{session: session, source: f}
	if err = session.Raw(func(raw any) error {
		var ok bool
		if conn.postgresConn, ok = raw.(postgresConn); !ok {
			return errors.New("unexpected PostgreSQL connection type")
		}
		return nil
	}); err != nil {
		_ = session.Close()
		return nil, err
	}
	return conn, nil
}

func (c *failingQueryConn) Close() error { return c.session.Close() }

func (c *failingQueryConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.source.fail != "" && strings.Contains(query, "-- name: "+c.source.fail+" ") {
		return nil, errors.New("injected lookup failure")
	}
	return c.postgresConn.QueryContext(ctx, query, args)
}

// A failed tenant lookup is not an unknown customer: the event stays open and its work runs once the lookup works.
func TestStripeTenantLookupFailureKeepsEvent_RealPG(t *testing.T) {
	admin := startPurserUsageRealPG(t)
	source := &failingQuery{db: admin}
	db := sql.OpenDB(source)
	t.Cleanup(func() { _ = db.Close() })
	service := &Service{db: db, logger: logging.NewLogger()}

	for name, tc := range map[string]struct{ event, lookup, done string }{
		"invoice failed": {"invoice.payment_failed", "GetTenantByStripeCustomer",
			`SELECT dunning_attempts = 3 FROM purser.tenant_subscriptions WHERE tenant_id = $1`},
		"invoice paid": {"invoice.paid", "GetTenantByStripeCustomer",
			`SELECT dunning_attempts = 0 FROM purser.tenant_subscriptions WHERE tenant_id = $1`},
		"payment needs authentication": {"invoice.payment_action_required", "GetTenantByStripeCustomer", ""},
		// A status event of a subscription the tenant is not bound to changes no row.
		"subscription by customer": {"customer.subscription.updated", "GetTenantByStripeCustomer", ""},
		"subscription by its ID": {"customer.subscription.updated", "GetTenantByStripeSubscription",
			`SELECT status = 'past_due' FROM purser.tenant_subscriptions WHERE tenant_id = $1`},
	} {
		t.Run(name, func(t *testing.T) {
			tenant := seedPrepaidLedgerTenant(t, admin)
			customer, subscription, event := "cus_"+tenant, "sub_"+tenant, "evt_"+uuid.NewString()
			object := map[string]any{"id": "in_" + tenant, "customer": customer, "amount_due": 2400, "amount_paid": 2400, "currency": "eur"}
			bound := sql.NullString{}
			if strings.HasPrefix(tc.event, "customer.subscription.") {
				object = map[string]any{"id": subscription, "customer": customer, "status": "past_due"}
				// Without a customer, only the subscription ID finds the tenant.
				if tc.lookup == "GetTenantByStripeSubscription" {
					customer = ""
				}
				bound = sql.NullString{String: subscription, Valid: tc.lookup == "GetTenantByStripeSubscription"}
			}
			if _, err := admin.Exec(`UPDATE purser.tenant_subscriptions SET dunning_attempts = 2, stripe_customer_id = NULLIF($2, ''), stripe_subscription_id = $3 WHERE tenant_id = $1`,
				tenant, customer, bound); err != nil {
				t.Fatal(err)
			}
			enqueueStripeEvent(t, service, event, tc.event, object)

			source.fail = tc.lookup
			webhookInboxWorker(db, service).Drain(t.Context())
			source.fail = ""
			if status, attempts, _, deferred := inboxState(t, admin, "stripe", event); status != "failed" || attempts != 1 || !deferred {
				t.Errorf("event after the failed lookup: status=%s attempts=%d deferred=%v, want failed, 1, true", status, attempts, deferred)
			}
			makeInboxDue(t, admin)
			webhookInboxWorker(db, service).Drain(t.Context())
			if status, _, _, _ := inboxState(t, admin, "stripe", event); status != "processed" {
				t.Errorf("event after the lookup worked = %s, want processed", status)
			}
			if tc.done == "" {
				return
			}
			var done bool
			if err := admin.QueryRow(tc.done, tenant).Scan(&done); err != nil {
				t.Fatal(err)
			}
			if !done {
				t.Error("the event finished but its work never ran")
			}
		})
	}
}

// A tax import that fails after the paid invoice was handled retries the whole event.
func TestStripeInvoicePaidRecordedOnceAcrossImportRetries_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	fixture, client := installStripeFixture(t)
	service := &Service{db: db, logger: logging.NewLogger(), stripeClient: client}
	tenant := seedPrepaidLedgerTenant(t, db)
	if _, err := db.Exec(`UPDATE purser.tenant_subscriptions SET dunning_attempts = 2, stripe_customer_id = 'cus_once' WHERE tenant_id = $1`, tenant); err != nil {
		t.Fatal(err)
	}
	available := false
	fixture.route(http.MethodGet, "/v1/account", func(recordedProviderRequest) (int, any) {
		if !available {
			return 503, map[string]any{"error": map[string]any{"type": "api_error", "message": "unavailable"}}
		}
		return 200, map[string]any{"id": "acct_once", "object": "account"}
	})
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = providerPDFTestTransport{next: previous, handler: fixtureRoundTripper{handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte("%PDF-1.4\nOriginal\n%%EOF"))
	})}}
	enqueueStripeEvent(t, service, "evt_once", "invoice.paid", map[string]any{"id": "in_once", "customer": "cus_once", "number": "ONCE-1", "status": "paid",
		"currency": "eur", "amount_paid": 12100, "total": 12100, "total_excluding_tax": 10000, "total_taxes": []any{map[string]any{"amount": 2100}},
		"created": time.Now().Unix(), "invoice_pdf": "https://invoice.stripe.com/in_once.pdf", "account_name": "Seller", "customer_name": "Buyer"})

	state := func() (events, dunning int) {
		t.Helper()
		if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM purser.billing_event_outbox WHERE tenant_id = $1 AND event_type = 'invoice_paid'), dunning_attempts
			FROM purser.tenant_subscriptions WHERE tenant_id = $1`, tenant).Scan(&events, &dunning); err != nil {
			t.Fatal(err)
		}
		return events, dunning
	}
	for range 2 {
		webhookInboxWorker(db, service).Drain(t.Context())
		if status, _, _, _ := inboxState(t, db, "stripe", "evt_once"); status != "failed" {
			t.Fatalf("event after a failed import = %s, want failed", status)
		}
		makeInboxDue(t, db)
	}
	available = true
	webhookInboxWorker(db, service).Drain(t.Context())
	if status, _, _, _ := inboxState(t, db, "stripe", "evt_once"); status != "processed" {
		t.Fatalf("event after the import worked = %s, want processed", status)
	}
	if events, dunning := state(); events != 1 || dunning != 0 {
		t.Errorf("invoice_paid events = %d, failed payments = %d; want 1, 0", events, dunning)
	}
}
