//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"testing"
	"time"

	"frameworks/api_billing/internal/fx"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// mollieReversalSource is one settled Mollie payment and the row its reversals lock.
type mollieReversalSource struct {
	tenant, id, payment, currency string
	// lock takes the row lock applyProviderReversal takes.
	lock string
	// link is the payment_reversals column that names id.
	link string
	// check compares every amount derived from the reversals with their total.
	check func(t *testing.T, total int64)
}

func (s mollieReversalSource) observe(reversalType string, total int64) *mollie.Payment {
	amount := &mollie.Amount{Value: decimal.New(total, -2).StringFixed(2), Currency: s.currency}
	if reversalType == "chargeback" {
		return &mollie.Payment{ID: s.payment, AmountChargedBack: amount}
	}
	return &mollie.Payment{ID: s.payment, AmountRefunded: amount}
}

func (s mollieReversalSource) recorded(t *testing.T, db *sql.DB, reversalType string) int64 {
	t.Helper()
	var total int64
	if err := db.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(amount_cents),0)::bigint FROM purser.payment_reversals
		WHERE tenant_id=$1 AND `+s.link+`=$2 AND provider='mollie' AND reversal_type=$3 AND status='succeeded'`, s.tenant, s.id, reversalType).Scan(&total); err != nil {
		t.Fatal(err)
	}
	return total
}

// mollieInvoiceSource is a paid 121.00 EUR invoice with 21.00 EUR VAT.
func mollieInvoiceSource(t *testing.T, db *sql.DB, tenant string) (source mollieReversalSource, invoice string) {
	t.Helper()
	invoice = uuid.NewString()
	s := mollieReversalSource{tenant: tenant, id: uuid.NewString(), currency: "EUR",
		lock: `SELECT id FROM purser.billing_payments WHERE id=$1 FOR UPDATE`, link: "payment_id"}
	s.payment = "tr_" + s.id
	if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.billing_invoices(id,tenant_id,status,currency,amount,base_amount,due_date,paid_at,presentment_amount_cents,presentment_currency,presentment_units_per_eur,presentment_reference_date,finalized_at,net_eur_cents,vat_eur_cents,gross_eur_cents,document_net_minor,document_vat_minor,document_gross_minor,tax_status,tax_policy_version,tax_summary,customer_snapshot,supplier_snapshot,tax_point_at,tax_decision)
		VALUES($1,$2,'paid','EUR',121,100,NOW(),NOW(),12100,'EUR',1,CURRENT_DATE,NOW(),10000,2100,12100,10000,2100,12100,'ready','test-v1','[]','{"name":"Buyer"}','{"name":"Seller"}',NOW(),'{}')`, invoice, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.billing_payments(id,invoice_id,method,amount,currency,tx_id,status,confirmed_at,original_amount_cents,original_currency,eur_amount_cents,fx_units_per_eur,fx_source,fx_reference_date)
		VALUES($1,$2,'card',121,'EUR',$3,'confirmed',NOW(),12100,'EUR',12100,1,'identity',CURRENT_DATE)`, s.id, invoice, s.payment); err != nil {
		t.Fatal(err)
	}
	s.check = func(t *testing.T, total int64) {
		t.Helper()
		var onPayment, onInvoice int64
		var status string
		if err := db.QueryRowContext(t.Context(), `SELECT p.reversed_amount_cents,i.reversed_paid_cents,i.status
			FROM purser.billing_payments p JOIN purser.billing_invoices i ON i.id=p.invoice_id WHERE p.id=$1`, s.id).Scan(&onPayment, &onInvoice, &status); err != nil {
			t.Fatal(err)
		}
		if onPayment != total || onInvoice != total || status != "pending" {
			t.Fatalf("payment reversed=%d, invoice reversed=%d, invoice status=%s; want %d, %d, pending", onPayment, onInvoice, status, total, total)
		}
	}
	return s, invoice
}

// mollieTaxedTopupSource is a credited top-up of 121.00 USD at 1.25 USD per
// EUR: 80.00 EUR of credit and 16.80 EUR of VAT.
func mollieTaxedTopupSource(t *testing.T, db *sql.DB, service *Service) mollieReversalSource {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	s := mollieReversalSource{tenant: seedPrepaidLedgerTenant(t, db), id: uuid.NewString(), currency: "USD",
		lock: `SELECT id FROM purser.pending_topups WHERE id=$1 FOR UPDATE`, link: "pending_topup_id"}
	s.payment = "tr_" + s.id
	money, cash, err := quoteAdvanceMoney(10000, 2100, fx.Rate{Currency: "USD", UnitsPerEUR: decimal.RequireFromString("1.25"), Source: "ecb", ReferenceDate: fx.Date(now)})
	if err != nil {
		t.Fatal(err)
	}
	assessment, err := json.Marshal(invoiceTaxAssessment{
		Advance: &money, DocumentKind: "full", Net: money.NetEUR, VAT: money.VATEUR, Gross: money.GrossEUR, TaxPoint: now,
		Decision: vatDecision{Country: "NL", RateBPS: 2100, Treatment: "domestic_vat", Source: "Dutch VAT", CheckedOn: now.Format(time.DateOnly), EffectiveFrom: "2026-01-01"},
		Customer: CryptoBillingProfile{CustomerType: "consumer", Name: "Buyer", Email: "buyer@example.test", Address: json.RawMessage(`{"street":"Main1","city":"Leiden","postal_code":"1234","country":"NL"}`)},
		Supplier: DocumentSupplier{Name: "Seller", Address: "Leiden, NL", VATNumber: "NL123456789B01", RegistrationNumber: "12345678"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO purser.pending_topups(id,tenant_id,provider,checkout_id,amount_cents,currency,status,expires_at,original_amount_cents,original_currency,eur_amount_cents,fx_units_per_eur,fx_source,fx_reference_date,net_eur_cents,vat_eur_cents,gross_eur_cents,tax_assessment)
		VALUES($1,$2,'mollie',$3,12100,'USD','pending',NOW()+INTERVAL '1 hour',12100,'USD',9680,1.25,'ecb',CURRENT_DATE,8000,1680,9680,$4)`, s.id, s.tenant, s.payment, assessment); err != nil {
		t.Fatal(err)
	}
	if err = service.handlePrepaidCheckoutCompleted(ctx, s.payment, s.payment, s.tenant, s.id, cash.OriginalMinor, "USD", ProviderMollie, true); err != nil {
		t.Fatal(err)
	}
	if balance := admissionBalanceCents(t, db, s.tenant); balance != 8000 {
		t.Fatalf("credited balance=%d, want 8000", balance)
	}
	s.check = func(t *testing.T, total int64) {
		t.Helper()
		// The rounded shares of the top-up's 9680 gross and 1680 VAT EUR cents.
		gross, vat := (9680*total+6050)/12100, (1680*total+6050)/12100
		net := gross - vat
		var refunded, cashEUR, noteMinor, noteNet, noteVAT, debited, revokedNet, revokedVAT int64
		if err := db.QueryRowContext(t.Context(), `SELECT t.refunded_amount_cents,
			(SELECT SUM(eur_amount_cents) FROM purser.payment_reversals WHERE tenant_id=t.tenant_id AND pending_topup_id=t.id)::bigint,
			n.minor,n.net,n.vat,
			(SELECT -SUM(amount_cents) FROM purser.balance_transactions WHERE tenant_id=t.tenant_id AND reference_type='payment_reversal')::bigint,
			l.revoked_net_eur_cents,l.revoked_vat_eur_cents
			FROM purser.pending_topups t
			JOIN purser.prepaid_funding_lots l ON l.tenant_id=t.tenant_id AND l.source_document_id=t.tax_document_id
			CROSS JOIN LATERAL (SELECT SUM(amount_cents)::bigint AS minor,SUM(net_eur_cents)::bigint AS net,SUM(vat_eur_cents)::bigint AS vat
				FROM purser.credit_notes WHERE tenant_id=t.tenant_id AND source_document_id=t.tax_document_id) n
			WHERE t.id=$1`, s.id).Scan(&refunded, &cashEUR, &noteMinor, &noteNet, &noteVAT, &debited, &revokedNet, &revokedVAT); err != nil {
			t.Fatal(err)
		}
		balance := admissionBalanceCents(t, db, s.tenant)
		if refunded != total || cashEUR != gross || noteMinor != total || noteNet != net || noteVAT != vat || debited != net || revokedNet != net || revokedVAT != vat || balance != 8000-net {
			t.Fatalf("refunded=%d cash EUR=%d credit notes=%d (net %d, VAT %d) debit=%d revoked=%d/%d balance=%d; want total %d, gross %d, net %d, VAT %d",
				refunded, cashEUR, noteMinor, noteNet, noteVAT, debited, revokedNet, revokedVAT, balance, total, gross, net, vat)
		}
	}
	return s
}

// waitForSessions returns once want other sessions wait on a lock. It fails
// when a watched call ends first.
func waitForSessions(t *testing.T, ctx context.Context, gate *sql.Conn, want int, ended <-chan error) {
	t.Helper()
	for {
		var blocked int
		if err := gate.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event_type='Lock'`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked >= want {
			return
		}
		select {
		case err := <-ended:
			t.Fatalf("a call ended before %d sessions waited on a lock: %v", want, err)
		default:
		}
	}
}

// overlap runs the calls at the same time. It holds the source row's lock until
// each of them waits for it, so they queue in order.
func (s mollieReversalSource) overlap(t *testing.T, db *sql.DB, calls ...func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	held, err := gate.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback() }()
	if _, err = held.ExecContext(ctx, s.lock, s.id); err != nil {
		t.Fatal(err)
	}
	watch, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	ended := make(chan error, len(calls))
	for index, call := range calls {
		go func() { ended <- call(ctx) }()
		waitForSessions(t, ctx, watch, index+1, ended)
	}
	if err = held.Rollback(); err != nil {
		t.Fatal(err)
	}
	for range calls {
		if err = <-ended; err != nil {
			t.Errorf("overlapping call: %v", err)
		}
	}
}

func testMollieReversalTotals(t *testing.T, db *sql.DB) {
	service := &Service{db: db, logger: logging.NewLogger()}
	observe := func(s mollieReversalSource, reversalType string, total int64) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := service.applyMolliePaymentReversalsIfAny(ctx, s.observe(reversalType, total))
			return err
		}
	}
	requireTotal := func(t *testing.T, s mollieReversalSource, reversalType string, want int64) {
		t.Helper()
		if got := s.recorded(t, db, reversalType); got != want {
			t.Fatalf("recorded %s total = %d, want Mollie's newest total %d", reversalType, got, want)
		}
	}
	sources := map[string]func(t *testing.T) mollieReversalSource{
		"invoice payment": func(t *testing.T) mollieReversalSource {
			source, _ := mollieInvoiceSource(t, db, seedPrepaidLedgerTenant(t, db))
			return source
		},
		"taxed top-up": func(t *testing.T) mollieReversalSource { return mollieTaxedTopupSource(t, db, service) },
	}
	for name, newSource := range sources {
		for _, reversalType := range []string{"refund", "chargeback"} {
			for _, totals := range [][]int64{{500, 800}, {800, 500}} {
				t.Run(fmt.Sprintf("%s/overlapping %s totals %v", name, reversalType, totals), func(t *testing.T) {
					s := newSource(t)
					s.overlap(t, db, observe(s, reversalType, totals[0]), observe(s, reversalType, totals[1]))
					requireTotal(t, s, reversalType, 800)
					s.check(t, 800)

					for _, total := range []int64{0, 500, 800} {
						if applied, err := service.applyMolliePaymentReversalsIfAny(t.Context(), s.observe(reversalType, total)); err != nil || applied {
							t.Fatalf("repeating total %d: applied=%t, %v; want nothing new", total, applied, err)
						}
					}
					requireTotal(t, s, reversalType, 800)
					s.check(t, 800)

					if applied, err := service.applyMolliePaymentReversalsIfAny(t.Context(), s.observe(reversalType, 1200)); err != nil || !applied {
						t.Fatalf("newer total 1200: applied=%t, %v", applied, err)
					}
					requireTotal(t, s, reversalType, 1200)
					s.check(t, 1200)
				})
			}
		}

		t.Run(name+"/overlapping refund and chargeback", func(t *testing.T) {
			s := newSource(t)
			s.overlap(t, db, observe(s, "refund", 500), observe(s, "chargeback", 800))
			requireTotal(t, s, "refund", 500)
			requireTotal(t, s, "chargeback", 800)
			s.check(t, 1300)
		})

		t.Run(name+"/replayed transaction", func(t *testing.T) {
			s := newSource(t)
			replayAfterOtherTotal(t, db, s, observe(s, "refund", 800), observe(s, "refund", 500))
			requireTotal(t, s, "refund", 800)
			s.check(t, 800)
		})
	}

	t.Run("total observed before its payment is recorded", func(t *testing.T) {
		missing := mollieReversalSource{payment: "tr_" + uuid.NewString(), currency: "EUR"}
		if _, err := service.applyMolliePaymentReversalsIfAny(t.Context(), missing.observe("refund", 500)); !errors.Is(err, errWebhookMissingLocalReference) {
			t.Fatalf("unknown payment: %v, want %v", err, errWebhookMissingLocalReference)
		}
		s, _ := mollieInvoiceSource(t, db, seedPrepaidLedgerTenant(t, db))
		if _, err := db.ExecContext(t.Context(), `UPDATE purser.billing_payments SET tx_id=$1 WHERE id=$2`, missing.payment, s.id); err != nil {
			t.Fatal(err)
		}
		s.payment = missing.payment
		for _, total := range []int64{500, 800} {
			if err := observe(s, "refund", total)(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		requireTotal(t, s, "refund", 800)
		s.check(t, 800)
	})

	for _, order := range []string{"operator refund first", "Mollie total first", "overlapping"} {
		t.Run("operator refund/"+order, func(t *testing.T) {
			testMollieOperatorRefundTotal(t, db, order)
		})
	}
}

// replayAfterOtherTotal fails replayed's first attempt with a serialization
// error after it has calculated its amount, and commits other before its next
// attempt can begin. Both attempts need a pool connection: the test queues for
// the first attempt's connection before that attempt ends, so the next attempt
// queues behind it.
func replayAfterOtherTotal(t *testing.T, db *sql.DB, s mollieReversalSource, replayed, other func(context.Context) error) {
	t.Helper()
	const attemptGate = 731906
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, statement := range []string{
		`CREATE SEQUENCE purser.mollie_reversal_attempts`,
		`CREATE FUNCTION purser.fail_first_mollie_reversal() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.provider_reversal_id = TG_ARGV[0] AND nextval('purser.mollie_reversal_attempts') = 1 THEN
    PERFORM pg_advisory_xact_lock(731906);
    RAISE EXCEPTION 'injected serialization failure' USING ERRCODE = '40001';
  END IF;
  RETURN NEW;
END $$`,
		`CREATE TRIGGER fail_first_mollie_reversal BEFORE INSERT ON purser.payment_reversals
FOR EACH ROW EXECUTE FUNCTION purser.fail_first_mollie_reversal('mollie-refund:` + s.payment + `:800')`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		db.SetMaxOpenConns(0)
		db.SetMaxIdleConns(2)
		if _, err := db.ExecContext(context.Background(), `DROP TRIGGER fail_first_mollie_reversal ON purser.payment_reversals;
			DROP FUNCTION purser.fail_first_mollie_reversal(); DROP SEQUENCE purser.mollie_reversal_attempts`); err != nil {
			t.Error(err)
		}
	}()

	db.SetMaxIdleConns(0)
	gate, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	if _, err = gate.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, attemptGate); err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(2)
	ended := make(chan error, 1)
	waitForQueued := func(want int64) {
		t.Helper()
		for db.Stats().WaitCount < want {
			select {
			case callErr := <-ended:
				t.Fatalf("the replayed call ended early: %v", callErr)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			default:
			}
		}
	}
	go func() { ended <- replayed(ctx) }()
	waitForSessions(t, ctx, gate, 1, ended)

	queued := db.Stats().WaitCount
	type connection struct {
		conn *sql.Conn
		err  error
	}
	released := make(chan connection, 1)
	go func() {
		conn, connErr := db.Conn(ctx)
		released <- connection{conn, connErr}
	}()
	waitForQueued(queued + 1)
	if _, err = gate.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, attemptGate); err != nil {
		t.Fatal(err)
	}
	first := <-released
	if first.err != nil {
		t.Fatal(first.err)
	}
	defer first.conn.Close()
	waitForQueued(queued + 2)
	// The raised limit opens a connection for other. The queued attempt gets one
	// only when another is returned, which other does after its commit.
	db.SetMaxOpenConns(3)
	if err = other(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-ended; err != nil {
		t.Fatalf("replayed call: %v", err)
	}
	var attempts int64
	if err = gate.QueryRowContext(ctx, `SELECT last_value FROM purser.mollie_reversal_attempts`).Scan(&attempts); err != nil || attempts != 2 {
		t.Fatalf("the replayed call reached its insert %d times (%v), want 2", attempts, err)
	}
}

func testMollieOperatorRefundTotal(t *testing.T, db *sql.DB, order string) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	tenant := newPhaseTenant(t, db, "postpaid", now.Add(-time.Hour), now.AddDate(0, 1, 0), 0)
	fixture, client := installMollieFixture(t)
	tenant.svc.mollieClient = client
	s, invoice := mollieInvoiceSource(t, db, tenant.id)
	request := uuid.NewString()
	amount := map[string]string{"currency": "EUR", "value": "121.00"}
	refund := map[string]any{
		"id": "re_" + request, "status": "refunded", "paymentId": s.payment, "amount": amount,
		"metadata": map[string]string{"frameworks_operator_refund": request},
	}
	path := "/v2/payments/" + s.payment
	fixture.route(http.MethodGet, path, func(recordedProviderRequest) (int, any) {
		return http.StatusOK, map[string]any{
			"resource": "payment", "id": s.payment, "status": "paid", "amount": amount,
			"metadata": map[string]string{"tenant_id": tenant.id, "invoice_id": invoice},
		}
	})
	fixture.route(http.MethodGet, path+"/refunds", func(recordedProviderRequest) (int, any) {
		return http.StatusOK, map[string]any{"_embedded": map[string]any{"refunds": []any{}}}
	})
	fixture.route(http.MethodPost, path+"/refunds", func(recordedProviderRequest) (int, any) {
		return http.StatusCreated, maps.Clone(refund)
	})

	preview, err := tenant.svc.ReviewInvoiceRefund(ctx, tenant.id, invoice, request, "return the purchase", "operator", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tenant.svc.ReviewInvoiceRefund(ctx, tenant.id, invoice, request, "return the purchase", "operator", true, preview.Fingerprint); err != nil {
		t.Fatal(err)
	}
	operator := func(ctx context.Context) error {
		return tenant.svc.processOperatorInvoiceRefund(ctx, tenant.id, request)
	}
	webhook := func(ctx context.Context) error {
		_, webhookErr := tenant.svc.applyMolliePaymentReversalsIfAny(ctx, s.observe("refund", 12100))
		return webhookErr
	}
	calls := []func(context.Context) error{operator, webhook}
	if order == "Mollie total first" {
		calls = []func(context.Context) error{webhook, operator}
	}
	if order == "overlapping" {
		s.overlap(t, db, calls...)
	} else {
		for _, call := range calls {
			if err = call(ctx); err != nil {
				t.Errorf("%v", err)
			}
		}
	}
	if got := s.recorded(t, db, "refund"); got != 12100 {
		t.Fatalf("recorded refund total = %d, want 12100", got)
	}
	var reversed, credited int64
	var status, refundStatus string
	if err = db.QueryRowContext(ctx, `SELECT p.reversed_amount_cents,i.status,r.status,
		(SELECT COALESCE(SUM(amount_cents),0)::bigint FROM purser.credit_notes WHERE tenant_id=i.tenant_id AND source_document_id=i.id)
		FROM purser.operator_invoice_refunds r
		JOIN purser.billing_invoices i ON i.id=r.invoice_id
		JOIN purser.billing_payments p ON p.id=r.payment_id
		WHERE r.tenant_id=$1 AND r.id=$2`, tenant.id, request).Scan(&reversed, &status, &refundStatus, &credited); err != nil {
		t.Fatal(err)
	}
	if reversed != 12100 || status != "refunded" || refundStatus != "succeeded" || credited != 12100 {
		t.Fatalf("payment reversed=%d, invoice=%s, refund=%s, credit notes=%d; want 12100, refunded, succeeded, 12100", reversed, status, refundStatus, credited)
	}
}
