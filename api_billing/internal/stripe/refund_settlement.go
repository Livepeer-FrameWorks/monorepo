package stripe

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	api "github.com/stripe/stripe-go/v85"
	"github.com/stripe/stripe-go/v85/charge"
	"github.com/stripe/stripe-go/v85/dispute"
	"github.com/stripe/stripe-go/v85/refund"
)

// InspectRefundSettlement reads bank outcomes and retries a confirmed failed
// refund through the original purchase compensation and its idempotency keys.
func (c *Client) InspectRefundSettlement(ctx context.Context, plan billing.RefundSettlement) ([]billing.SettledRefund, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	params := &api.RefundListParams{Charge: api.String(plan.ChargeID)}
	params.Context = ctx
	iter := refund.List(params)
	var receipts []billing.SettledRefund
	get := &api.ChargeParams{}
	get.Context = ctx
	ch, err := charge.Get(plan.ChargeID, get)
	if err != nil {
		return receipts, err
	}
	if ch.Disputed {
		lost, _, err := lostDisputeReceipts(ctx, plan.ChargeID)
		if err != nil {
			return receipts, err
		}
		for i := range lost {
			lost[i].PaymentID = plan.PaymentID
		}
		receipts = append(receipts, lost...)
	}
	waiting := false
	var total int64
	for _, receipt := range receipts {
		total += receipt.AmountCents
	}
	failed := false
	for iter.Next() {
		r := iter.Refund()
		if !strings.EqualFold(string(r.Currency), plan.Currency) {
			return receipts, fmt.Errorf("refund %s has a different currency from its purchase", r.ID)
		}
		switch r.Status {
		case api.RefundStatusSucceeded:
			if r.Amount > 0 {
				total += r.Amount
				receipts = append(receipts, billing.SettledRefund{ObjectType: "refund", ID: r.ID, PaymentID: plan.PaymentID, ChargeID: plan.ChargeID, AmountCents: r.Amount, Currency: strings.ToUpper(string(r.Currency))})
			}
		case api.RefundStatusFailed, api.RefundStatusCanceled:
			failed = true
		default:
			waiting = true
		}
	}
	if err := iter.Err(); err != nil {
		return receipts, err
	}
	if total >= plan.AmountCents {
		return receipts, nil
	}
	if waiting {
		return receipts, billing.ErrRefundSettling
	}
	if failed {
		key := ""
		switch plan.ReferenceKind {
		case "checkout":
			key = "checkout-expiry-refund:" + plan.ReferenceID
		case "tier_upgrade":
			key = "unapplied-upgrade-refund:" + plan.ReferenceID
		}
		if key == "" || plan.InvoiceID == "" {
			return receipts, fmt.Errorf("failed refund for charge %s has no original purchase invoice", plan.ChargeID)
		}
		var retried billing.CheckoutRecoveryResult
		if err := c.refundInvoicePaymentsForCharge(ctx, plan.InvoiceID, key, &retried, plan.ReferenceKind, plan.ReferenceID, plan.ChargeID); err != nil {
			return receipts, err
		}
		return receipts, fmt.Errorf(
			"refund for charge %s failed at the bank; compensation retried and its return still needs confirmation",
			plan.ChargeID,
		)
	}

	return receipts, fmt.Errorf("purchase %s has no bank return in progress; inspect the provider and issue its missing refund", plan.ReferenceID)
}

// ChargeRefund is one refund of a charge as the Stripe Refunds API reports it.
type ChargeRefund struct {
	ID, PaymentIntentID, Currency, Status, Reason string
	Amount                                        int64
}

// ListChargeRefunds lists every refund of a charge, in every status. Webhook
// charge objects stopped carrying their refunds list in API version
// 2022-11-15, so the list is read from the Refunds API.
func (c *Client) ListChargeRefunds(ctx context.Context, chargeID string) ([]ChargeRefund, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	params := &api.RefundListParams{Charge: api.String(chargeID)}
	params.Context = ctx
	iter := refund.List(params)
	var refunds []ChargeRefund
	for iter.Next() {
		r := iter.Refund()
		listed := ChargeRefund{ID: r.ID, Currency: string(r.Currency), Status: string(r.Status), Reason: string(r.Reason), Amount: r.Amount}
		if r.PaymentIntent != nil {
			listed.PaymentIntentID = r.PaymentIntent.ID
		}
		refunds = append(refunds, listed)
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("list refunds of charge %s: %w", chargeID, err)
	}
	return refunds, nil
}

func lostDisputeReceipts(ctx context.Context, chargeID string) ([]billing.SettledRefund, bool, error) {
	p := &api.DisputeListParams{Charge: api.String(chargeID)}
	p.Context = ctx
	iter := dispute.List(p)
	var receipts []billing.SettledRefund
	open := false
	found := false
	closedInquiry := false
	for iter.Next() {
		d := iter.Dispute()
		found = true
		switch d.Status {
		case api.DisputeStatusLost:
			receipts = append(receipts, billing.SettledRefund{ObjectType: "dispute", ID: d.ID, ChargeID: chargeID, AmountCents: d.Amount, Currency: strings.ToUpper(string(d.Currency))})
		case api.DisputeStatusWon:
		case api.DisputeStatusWarningClosed:
			// An inquiry that closed without becoming a dispute returned no money.
			closedInquiry = true
		default:
			// Includes prevented disputes: Stripe does not say whether the customer already has that money.
			open = true
		}
	}
	// A closed inquiry next to a lost dispute needs a person before any more money is returned.
	open = open || closedInquiry && len(receipts) > 0
	if err := iter.Err(); err != nil {
		return nil, false, err
	}
	if !found {
		return nil, false, fmt.Errorf("disputed charge %s has no dispute evidence", chargeID)
	}
	return receipts, open, nil
}
