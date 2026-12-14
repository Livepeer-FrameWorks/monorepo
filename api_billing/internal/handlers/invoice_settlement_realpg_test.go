//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// seedHalfPaidInvoice creates an invoice whose two pending payments together
// cover it exactly, and neither covers it alone — so the invoice settles only
// once both are confirmed, which is what makes the ordering matter.
func seedHalfPaidInvoice(t *testing.T, db *sql.DB) (invoiceID string, txIDs [2]string) {
	t.Helper()
	ctx := context.Background()
	invoiceID = uuid.NewString()
	tenantID := uuid.NewString()

	if _, err := db.ExecContext(ctx, `
		INSERT INTO purser.billing_invoices (id, tenant_id, status, currency, amount, due_date)
		VALUES ($1::uuid, $2::uuid, 'pending', 'EUR', 100.00, NOW() + INTERVAL '14 days')`, invoiceID, tenantID); err != nil {
		t.Fatalf("seed invoice: %v", err)
	}
	for i := range txIDs {
		txIDs[i] = uuid.NewString()
		if _, err := db.ExecContext(ctx, `
			INSERT INTO purser.billing_payments (invoice_id, method, amount, currency, tx_id, status,
			    original_amount_cents, original_currency, eur_amount_cents, fx_units_per_eur, fx_source, fx_reference_date)
			VALUES ($1::uuid, 'card', 50.00, 'EUR', $2, 'pending', 5000, 'EUR', 5000, 1, 'identity', CURRENT_DATE)`, invoiceID, txIDs[i]); err != nil {
			t.Fatalf("seed payment %d: %v", i, err)
		}
	}
	return invoiceID, txIDs
}

func invoiceStatus(t *testing.T, db *sql.DB, invoiceID string) string {
	t.Helper()
	var status string
	if err := db.QueryRow(`SELECT status FROM purser.billing_invoices WHERE id=$1::uuid`, invoiceID).Scan(&status); err != nil {
		t.Fatalf("read invoice status: %v", err)
	}
	return status
}

// confirmAndSettle confirms one payment and settles its invoice, and returns with
// the transaction still open so the test can hold it across another one, which
// is how two concurrent webhook handlers interleave. It takes its locks in the
// order updateInvoicePaymentStatus takes them: the invoice's payment lock before
// the payment row. Confirming a payment also verifies its tenant, which holds
// the tenant's verification row until commit, so a second confirmation taken
// before the invoice lock waits on that row instead.
func confirmAndSettle(ctx context.Context, svc *Service, db *sql.DB, invoiceID, txID string) (commit func() error, err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	queries := purserdb.New(tx)
	if err = queries.LockInvoicePaymentCreation(ctx, invoiceID); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("lock invoice: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `
		UPDATE purser.billing_payments SET status='confirmed', confirmed_at=NOW(), updated_at=NOW()
		WHERE invoice_id=$1::uuid AND tx_id=$2`, invoiceID, txID); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("confirm payment: %w", err)
	}
	if err = svc.settleInvoiceIfCovered(ctx, tx, queries, invoiceID, time.Now()); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("settle invoice: %w", err)
	}
	return tx.Commit, nil
}

// waitForAdvisoryLockWaiter waits until a session waits on an advisory lock,
// which here is the invoice lock a second confirmation queues behind.
func waitForAdvisoryLockWaiter(ctx context.Context, t *testing.T, db *sql.DB) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatalf("read lock waiters: %v", err)
		}
		if waiting {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the second confirmation never waited on the invoice lock")
}

// Two payment confirmations for the same invoice land concurrently, each in its
// own READ COMMITTED transaction — the ordinary case, because provider webhooks
// are separate HTTP handlers and Purser is multi-replica.
//
// Settlement asks an aggregate question over sibling payment rows. Unserialized,
// each transaction sees the other still pending, each concludes the invoice is
// short, the UPDATE's subselect guard matches zero rows so neither even takes a
// row lock, and both commit. The customer has paid in full and the invoice stays
// pending, then overdue, with nothing scheduled to look again and no error
// anywhere. This asserts it settles.
func TestInvoiceSettlementSurvivesConcurrentConfirmations_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	svc := &Service{db: db, logger: logrus.New()}
	invoiceID, txIDs := seedHalfPaidInvoice(t, db)
	// Cancelling rolls back a transaction a failed assertion left open.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	// A settles first and keeps its transaction open, so it still holds the
	// invoice lock. At this point only half the invoice is confirmed.
	commitA, err := confirmAndSettle(ctx, svc, db, invoiceID, txIDs[0])
	if err != nil {
		t.Fatalf("first confirmation: %v", err)
	}

	type outcome struct {
		commit func() error
		err    error
	}
	settledB := make(chan outcome, 1)
	go func() {
		commit, settleErr := confirmAndSettle(ctx, svc, db, invoiceID, txIDs[1])
		settledB <- outcome{commit, settleErr}
	}()

	// B must not settle while A is mid-flight; if it can, both are reading a
	// partial picture and both will conclude the invoice is short.
	waitForAdvisoryLockWaiter(ctx, t, db)
	select {
	case got := <-settledB:
		t.Fatalf("second confirmation settled concurrently with the first (err=%v)", got.err)
	default:
	}

	if err = commitA(); err != nil {
		t.Fatalf("commit first confirmation: %v", err)
	}
	var b outcome
	select {
	case b = <-settledB:
	case <-time.After(10 * time.Second):
		t.Fatal("second settlement never unblocked after the first committed")
	}
	if b.err != nil {
		t.Fatalf("second confirmation: %v", b.err)
	}
	if err = b.commit(); err != nil {
		t.Fatalf("commit second confirmation: %v", err)
	}

	if status := invoiceStatus(t, db, invoiceID); status != "paid" {
		t.Fatalf("invoice status = %q after both payments confirmed; the customer paid in full", status)
	}
}

// A partially paid invoice must not settle. Without this the test above would
// also pass if settlement simply marked everything paid.
func TestInvoiceSettlementWaitsForFullCoverage_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	svc := &Service{db: db, logger: logrus.New()}
	invoiceID, txIDs := seedHalfPaidInvoice(t, db)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	commitA, err := confirmAndSettle(ctx, svc, db, invoiceID, txIDs[0])
	if err != nil {
		t.Fatalf("first confirmation: %v", err)
	}
	if err = commitA(); err != nil {
		t.Fatalf("commit first confirmation: %v", err)
	}
	if status := invoiceStatus(t, db, invoiceID); status != "pending" {
		t.Fatalf("invoice settled on half payment: status=%q", status)
	}

	commitB, err := confirmAndSettle(ctx, svc, db, invoiceID, txIDs[1])
	if err != nil {
		t.Fatalf("second confirmation: %v", err)
	}
	if err = commitB(); err != nil {
		t.Fatalf("commit second confirmation: %v", err)
	}
	if status := invoiceStatus(t, db, invoiceID); status != "paid" {
		t.Fatalf("invoice did not settle once fully covered: status=%q", status)
	}
}

// An invoice left unpaid by a lost settlement is rescued by the next redelivery
// of a webhook for a payment that is already confirmed — the only event that
// recurs for a settled invoice. Before, that path returned early without
// recomputing, so redelivery could not heal anything.
func TestInvoiceSettlementRecomputesOnAlreadyConfirmedReplay_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	svc := &Service{db: db, logger: logrus.New()}
	invoiceID, txIDs := seedHalfPaidInvoice(t, db)
	ctx := context.Background()

	// Both payments confirmed, invoice never settled: the stranded state.
	for _, txID := range txIDs {
		if _, err := db.ExecContext(ctx, `
			UPDATE purser.billing_payments SET status='confirmed', confirmed_at=NOW()
			WHERE invoice_id=$1::uuid AND tx_id=$2`, invoiceID, txID); err != nil {
			t.Fatalf("confirm payment: %v", err)
		}
	}
	if status := invoiceStatus(t, db, invoiceID); status != "pending" {
		t.Fatalf("fixture is not stranded: status=%q", status)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	queries := purserdb.New(tx)
	if err := queries.LockInvoicePaymentCreation(ctx, invoiceID); err != nil {
		t.Fatalf("lock invoice: %v", err)
	}
	if err := svc.settleInvoiceIfCovered(ctx, tx, queries, invoiceID, time.Now()); err != nil {
		t.Fatalf("recompute: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	if status := invoiceStatus(t, db, invoiceID); status != "paid" {
		t.Fatalf("replay did not rescue the stranded invoice: status=%q", status)
	}
}
