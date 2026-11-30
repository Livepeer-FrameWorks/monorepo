//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"frameworks/api_billing/internal/handlers"
	billingstripe "frameworks/api_billing/internal/stripe"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// creditRefundFixture is a tenant with one paid EUR 121.00 card invoice. Its
// credits and refunds go through the RPCs the operator CLI and the platform
// page call. Purser only queues a confirmed refund here; no worker runs.
type creditRefundFixture struct {
	db              *sql.DB
	server          *PurserServer
	operator        context.Context
	tenant, invoice string
}

func newCreditRefundFixture(t *testing.T) *creditRefundFixture {
	t.Helper()
	db := startPurserTransitionRealPG(t)
	logger := logging.NewLogger()
	// Previewing and queueing a refund need a configured provider but send it nothing.
	stripe := billingstripe.NewClient(billingstripe.Config{SecretKey: "sk_test_fixture", Logger: logger})
	f := &creditRefundFixture{
		db:       db,
		server:   &PurserServer{db: db, logger: logger, billing: handlers.NewService(db, logger, nil, nil, nil, stripe, nil)},
		operator: operatorAssignCtx(uuid.NewString()),
		tenant:   uuid.NewString(), invoice: uuid.NewString(),
	}
	tier, payment := uuid.NewString(), uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	exec(`INSERT INTO purser.billing_tiers (id, tier_name, display_name, tier_level, base_price, currency)
		VALUES ($1, 'supporter', 'Supporter', 2, 79, 'EUR')`, tier)
	exec(`INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, status, billing_model, billing_period_start, billing_period_end)
		VALUES ($1, $2, 'active', 'postpaid', NOW() - INTERVAL '1 day', NOW() + INTERVAL '1 month')`, f.tenant, tier)
	exec(`INSERT INTO purser.billing_invoices (
			id, tenant_id, status, currency, amount, base_amount, due_date, paid_at,
			presentment_amount_cents, presentment_currency, presentment_units_per_eur, presentment_reference_date, finalized_at,
			net_eur_cents, vat_eur_cents, gross_eur_cents, document_net_minor, document_vat_minor, document_gross_minor,
			tax_status, tax_policy_version, tax_summary, customer_snapshot, supplier_snapshot, tax_point_at, tax_decision
		) VALUES ($1, $2, 'paid', 'EUR', 121, 100, NOW(), NOW(), 12100, 'EUR', 1, CURRENT_DATE, NOW(),
			10000, 2100, 12100, 10000, 2100, 12100, 'ready', 'test-v1', '[]', '{"name":"Buyer"}', '{"name":"Seller"}', NOW(), '{}')`, f.invoice, f.tenant)
	exec(`INSERT INTO purser.billing_payments (
			id, invoice_id, method, amount, currency, tx_id, status, confirmed_at,
			original_amount_cents, original_currency, eur_amount_cents, fx_units_per_eur, fx_source, fx_reference_date
		) VALUES ($1, $2, 'card', 121, 'EUR', $3, 'confirmed', NOW(), 12100, 'EUR', 12100, 1, 'identity', CURRENT_DATE)`, payment, f.invoice, "pi_"+payment)
	return f
}

func (f *creditRefundFixture) refund(request string, confirm string) (*purserpb.AdminRefundInvoiceResponse, error) {
	return f.server.AdminRefundInvoice(f.operator, &purserpb.AdminRefundInvoiceRequest{
		TenantId: f.tenant, InvoiceId: f.invoice, RequestId: request, Reason: "return the purchase",
		Confirmed: confirm != "", ExpectedFingerprint: confirm,
	})
}

func (f *creditRefundFixture) adjust(reference string, amountCents int64, description string) (*purserpb.BalanceTransaction, error) {
	kind := "operator_adjustment"
	return f.server.AdjustBalance(f.operator, &purserpb.AdjustBalanceRequest{
		TenantId: f.tenant, AmountCents: amountCents, Description: description, ReferenceId: &reference, ReferenceType: &kind,
	})
}

// balance returns the wallet balance and the number of ledger rows.
func (f *creditRefundFixture) balance(t *testing.T) (cents, rows int64) {
	t.Helper()
	if err := f.db.QueryRowContext(t.Context(), `
		SELECT COALESCE((SELECT sum(balance_cents) FROM purser.prepaid_balances WHERE tenant_id = $1::uuid), 0),
		       (SELECT count(*) FROM purser.balance_transactions WHERE tenant_id = $1::uuid)`, f.tenant).Scan(&cents, &rows); err != nil {
		t.Fatal(err)
	}
	return cents, rows
}

// A wallet credit granted after a purchase may already reimburse it, so the
// full card refund of that purchase needs manual reconciliation.
func TestOperatorCreditBlocksCardRefundOfEarlierInvoice_RealPG(t *testing.T) {
	f := newCreditRefundFixture(t)
	if quote, err := f.refund(uuid.NewString(), ""); err != nil || quote.GetStatus() != "preview" || quote.GetAmountMinor() != 12100 {
		t.Fatalf("refund preview before any credit = %+v, %v; want a 12100 preview", quote, err)
	}
	if _, err := f.adjust(uuid.NewString(), -100, "operator debit: correction"); err != nil {
		t.Fatal(err)
	}
	if quote, err := f.refund(uuid.NewString(), ""); err != nil || quote.GetStatus() != "preview" {
		t.Fatalf("refund preview after a debit = %+v, %v; a debit reimburses nothing", quote, err)
	}
	if _, err := f.adjust(uuid.NewString(), 7900, "operator credit: reimburse the purchase"); err != nil {
		t.Fatal(err)
	}
	quote, err := f.refund(uuid.NewString(), "")
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "subsequent operator credit") {
		t.Fatalf("refund preview after a wallet credit = %+v, %v; want a refusal, because the customer could get the credit and the full card refund", quote, err)
	}
}

// A wallet credit after a card refund may reimburse the same purchase again.
// It is refused from the moment the refund is queued, before the money moves.
func TestCardRefundBlocksLaterOperatorCredit_RealPG(t *testing.T) {
	f := newCreditRefundFixture(t)
	// This credit predates the invoice, so it doesn't block the refund.
	earlier := uuid.NewString()
	original, err := f.adjust(earlier, 500, "operator credit: earlier incident")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.ExecContext(t.Context(), `
		UPDATE purser.balance_transactions SET created_at = NOW() - INTERVAL '1 day' WHERE tenant_id = $1`, f.tenant); err != nil {
		t.Fatal(err)
	}
	request := uuid.NewString()
	quote, err := f.refund(request, "")
	if err != nil {
		t.Fatal(err)
	}
	if queued, confirmErr := f.refund(request, quote.GetFingerprint()); confirmErr != nil || queued.GetStatus() != "queued" {
		t.Fatalf("confirm the refund = %+v, %v; want it queued", queued, confirmErr)
	}

	credit, err := f.adjust(uuid.NewString(), 7900, "operator credit: reimburse the purchase")
	if named, refused := grpcutil.BalanceRefundConflict(err); !refused || named != request {
		t.Fatalf("wallet credit after a card refund = %+v, %v; want a refusal naming refund %s, because the customer could get both", credit, err, request)
	}
	if strings.Contains(err.Error(), request) {
		t.Fatalf("refusal text %q carries the refund ID; it belongs only in the structured detail", err)
	}
	if cents, rows := f.balance(t); cents != 500 || rows != 1 {
		t.Fatalf("refused credit changed the wallet: balance %d, ledger rows %d; want 500 and 1", cents, rows)
	}
	if repeated, repeatErr := f.adjust(earlier, 500, "operator credit: earlier incident"); repeatErr != nil || repeated.GetId() != original.GetId() {
		t.Fatalf("retry of the earlier credit = %+v, %v; want its original receipt", repeated, repeatErr)
	}
	if _, err = f.adjust(uuid.NewString(), -100, "operator debit: correction"); err != nil {
		t.Fatalf("a debit after a refund was refused: %v", err)
	}
	if cents, rows := f.balance(t); cents != 400 || rows != 2 {
		t.Fatalf("balance %d, ledger rows %d after the retry and debit; want 400 and 2", cents, rows)
	}

	separate := func(reference, refund string) (*purserpb.BalanceTransaction, error) {
		kind := "operator_adjustment"
		return f.server.AdjustBalance(f.operator, &purserpb.AdjustBalanceRequest{
			TenantId: f.tenant, AmountCents: 250, Description: "operator credit: another incident",
			ReferenceId: &reference, ReferenceType: &kind, SeparateFromRefundId: &refund,
		})
	}
	if credit, err = separate(uuid.NewString(), uuid.NewString()); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("credit naming another refund = %+v, %v; want a refusal", credit, err)
	}
	reference := uuid.NewString()
	credit, err = separate(reference, request)
	if err != nil {
		t.Fatalf("credit confirmed as separate from the refund: %v", err)
	}
	if repeated, repeatErr := separate(reference, request); repeatErr != nil || repeated.GetId() != credit.GetId() {
		t.Fatalf("retry of the separate credit = %+v, %v; want its original receipt", repeated, repeatErr)
	}
	var reason string
	if err = f.db.QueryRowContext(t.Context(), `SELECT reason FROM purser.balance_transactions WHERE id = $1::uuid`, credit.GetId()).Scan(&reason); err != nil || !strings.Contains(reason, request) {
		t.Fatalf("separate credit's reason = %q, %v; want it to name refund %s", reason, err, request)
	}
	if cents, rows := f.balance(t); cents != 650 || rows != 3 {
		t.Fatalf("balance %d, ledger rows %d after the separate credit; want 650 and 3", cents, rows)
	}
}

// A refund and a credit approved at the same time can't both pass: each
// checks for the other while it holds the subscription lock.
func TestOperatorCreditWaitsForARefundInProgress_RealPG(t *testing.T) {
	f := newCreditRefundFixture(t)
	request := uuid.NewString()
	quote, err := f.refund(request, "")
	if err != nil {
		t.Fatal(err)
	}
	// Holding the subscription lock queues the refund first, then the credit.
	hold, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback() }()
	if _, err = hold.ExecContext(t.Context(), `SELECT 1 FROM purser.tenant_subscriptions WHERE tenant_id = $1 FOR UPDATE`, f.tenant); err != nil {
		t.Fatal(err)
	}
	waiting := func(want int) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			var blocked int
			if scanErr := f.db.QueryRowContext(t.Context(), `
				SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&blocked); scanErr != nil {
				t.Fatal(scanErr)
			}
			if blocked >= want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d requests wait for the subscription lock, want %d", blocked, want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	refunded, credited := make(chan error, 1), make(chan error, 1)
	go func() {
		_, refundErr := f.refund(request, quote.GetFingerprint())
		refunded <- refundErr
	}()
	waiting(1)
	go func() {
		_, creditErr := f.adjust(uuid.NewString(), 7900, "operator credit: reimburse the purchase")
		credited <- creditErr
	}()
	waiting(2)
	if err = hold.Commit(); err != nil {
		t.Fatal(err)
	}
	refundErr, creditErr := <-refunded, <-credited
	if (refundErr == nil) == (creditErr == nil) {
		t.Fatalf("refund error %v, credit error %v; want exactly one to succeed", refundErr, creditErr)
	}
	if cents, _ := f.balance(t); (creditErr == nil) != (cents == 7900) {
		t.Fatalf("balance %d with credit error %v", cents, creditErr)
	}
}

// Naming a refund that doesn't exist is a mistake, so nothing is credited.
func TestOperatorCreditRefusesUnknownRefund_RealPG(t *testing.T) {
	f := newCreditRefundFixture(t)
	reference, kind, refund := uuid.NewString(), "operator_adjustment", uuid.NewString()
	_, err := f.server.AdjustBalance(f.operator, &purserpb.AdjustBalanceRequest{
		TenantId: f.tenant, AmountCents: 250, Description: "operator credit: incident",
		ReferenceId: &reference, ReferenceType: &kind, SeparateFromRefundId: &refund,
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "no staff card refund") {
		t.Fatalf("credit naming a missing refund = %v; want a refusal", err)
	}
	if cents, rows := f.balance(t); cents != 0 || rows != 0 {
		t.Fatalf("refused credit changed the wallet: balance %d, ledger rows %d", cents, rows)
	}
}
