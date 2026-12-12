//go:build schema_verify

package handlers

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

// refundedOperatorClawback is an invoice whose cluster operator accrual a full Stripe refund clawed back.
type refundedOperatorClawback struct {
	charge                        *failedCharge
	chargeID, reference, refund   string
	reversalID, accrual, clawback string
}

// seedRefundedOperatorClawback accrues the operator's share of a settled invoice with accrualStatus and books a full
// refund of the invoice, which claws the whole accrual back.
func seedRefundedOperatorClawback(t *testing.T, db *sql.DB, refundID, accrualStatus string) refundedOperatorClawback {
	t.Helper()
	storeRate(t, db, "USD", time.Now().AddDate(0, 0, -1), "1.2500")
	c := newFailedCharge(t, db, "stripe")
	reference := c.customerStartsPayment(t)
	c.settle(t, "stripe", reference)
	chargeID := "ch_" + reference
	mapStripeCharge(t, db, chargeID, c.tenant, reference)
	s := refundedOperatorClawback{charge: c, chargeID: chargeID, reference: reference, refund: refundID}
	if err := db.QueryRow(`INSERT INTO purser.operator_credit_ledger(source_type,stripe_invoice_id,entry_type,cluster_owner_tenant_id,cluster_id,invoice_id,period_start,period_end,currency,gross_cents,platform_fee_cents,payable_cents,status)
VALUES('stripe_subscription',$1,'accrual',$2,'operator-cluster',$3,NOW()-INTERVAL '1 month',NOW(),'EUR',1000,100,900,$4) RETURNING id::text`,
		"in_"+uuid.NewString(), uuid.NewString(), c.invoice, accrualStatus).Scan(&s.accrual); err != nil {
		t.Fatal(err)
	}
	stripeReversalEvent(t, c.service, chargeID, reference, "charge.refunded", refundID, "", 2500)
	if err := db.QueryRow(`SELECT reversal.id::text, link.operator_credit_ledger_id::text
FROM purser.payment_reversals reversal JOIN purser.operator_credit_clawback_reversals link ON link.payment_reversal_id = reversal.id
WHERE reversal.provider = 'stripe' AND reversal.provider_reversal_id = $1`, refundID).Scan(&s.reversalID, &s.clawback); err != nil {
		t.Fatalf("the refund booked no operator clawback: %v", err)
	}
	return s
}

func clawbackAdjustments(t *testing.T, db *sql.DB, clawbackID string) int {
	t.Helper()
	var adjustments int
	if err := db.QueryRow(`SELECT COUNT(*) FROM purser.operator_credit_ledger WHERE entry_type = 'adjustment' AND reverses_ledger_id = $1`, clawbackID).Scan(&adjustments); err != nil {
		t.Fatal(err)
	}
	return adjustments
}

// Two returns of the same reversal that run at once cancel its clawback with one adjustment: the second waits on the
// first and inserts nothing, and a second adjustment of the clawback cannot be written at all.
func TestReturnOperatorCreditClawbacksCancelsEachClawbackOnce_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	ctx := t.Context()
	s := seedRefundedOperatorClawback(t, db, "re_concurrent_return", "eligible")

	first, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Rollback() }()
	if returned, returnErr := purserdb.New(first).ReturnOperatorCreditClawbacks(ctx, s.reversalID); returnErr != nil || returned != 1 {
		t.Fatalf("first return = %d (%v), want 1", returned, returnErr)
	}
	type outcome struct {
		returned int64
		err      error
	}
	second := make(chan outcome, 1)
	go func() {
		tx, beginErr := db.BeginTx(ctx, nil)
		if beginErr != nil {
			second <- outcome{err: beginErr}
			return
		}
		returned, returnErr := purserdb.New(tx).ReturnOperatorCreditClawbacks(ctx, s.reversalID)
		if returnErr != nil {
			_ = tx.Rollback()
			second <- outcome{err: returnErr}
			return
		}
		second <- outcome{returned: returned, err: tx.Commit()}
	}()
	// Let the second return take its snapshot and reach the insert before the first commits.
	time.Sleep(500 * time.Millisecond)
	if err = first.Commit(); err != nil {
		t.Fatal(err)
	}
	got := <-second
	if got.err != nil || got.returned != 0 {
		t.Fatalf("concurrent second return = %d (%v), want 0", got.returned, got.err)
	}
	if adjustments := clawbackAdjustments(t, db, s.clawback); adjustments != 1 {
		t.Fatalf("clawback has %d adjustments, want 1", adjustments)
	}

	_, err = db.Exec(`INSERT INTO purser.operator_credit_ledger(source_type,stripe_invoice_id,entry_type,reverses_ledger_id,cluster_owner_tenant_id,cluster_id,period_start,period_end,currency,payable_cents,status)
SELECT source_type, stripe_invoice_id, 'adjustment', id, cluster_owner_tenant_id, cluster_id, period_start, period_end, currency, -payable_cents, status
FROM purser.operator_credit_ledger WHERE id = $1`, s.clawback)
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "23505" {
		t.Fatalf("a second adjustment of the clawback = %v, want a unique violation", err)
	}
}
