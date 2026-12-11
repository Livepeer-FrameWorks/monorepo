package handlers

import (
	"context"
	"database/sql"
	"errors"

	"frameworks/api_billing/internal/billingevents"
	"frameworks/api_billing/internal/database/purserdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/events"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
)

// PrepaidStandingChange is what setting a prepaid subscription's status from its balance changed.
type PrepaidStandingChange int

const (
	PrepaidStandingUnchanged PrepaidStandingChange = iota
	PrepaidStandingSuspended
	PrepaidStandingReactivated
)

// PrepaidStanding holds a tenant's subscription row lock. A transaction takes it before it locks or writes the prepaid
// balance, the order usage settlement and period close take the two locks in, and settles it once the balance moved.
type PrepaidStanding struct {
	tenantID     string
	found        bool
	status       string
	billingModel string
	balanceCents int64
}

func LockPrepaidStandingTx(ctx context.Context, tx *sql.Tx, tenantID string) (*PrepaidStanding, error) {
	standing := &PrepaidStanding{tenantID: tenantID}
	row, err := purserdb.New(tx).LockSubscriptionForPrepaidStanding(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return standing, nil
	}
	if err != nil {
		return nil, err
	}
	standing.found, standing.status, standing.billingModel = true, row.Status, row.BillingModel
	return standing, nil
}

// CrossedSuspensionThreshold reports whether a credit moved a balance from below the suspension threshold to at or
// above it, the move that reactivates a suspended prepaid subscription.
func CrossedSuspensionThreshold(beforeCents, afterCents int64) bool {
	return beforeCents < suspensionThresholdCents && afterCents >= suspensionThresholdCents
}

// Suspended reports whether the subscription is suspended as this transaction leaves it.
func (p *PrepaidStanding) Suspended() bool { return p != nil && p.status == "suspended" }

// BalanceCents is the ledger balance SettleTx read under its lock.
func (p *PrepaidStanding) BalanceCents() int64 {
	if p == nil {
		return 0
	}
	return p.balanceCents
}

// SettleTx sets a prepaid subscription's status from the ledger balance it has now: suspended below the suspension
// threshold, active at or above it. A balance computed before this lock was taken can be stale, because a credit or
// a debit may have committed since; this one cannot. Only active and suspended prepaid subscriptions change.
func (p *PrepaidStanding) SettleTx(ctx context.Context, tx *sql.Tx) (PrepaidStandingChange, error) {
	if p == nil || !p.found || p.billingModel != "prepaid" {
		return PrepaidStandingUnchanged, nil
	}
	queries := purserdb.New(tx)
	balance, err := queries.LockPrepaidBalanceCents(ctx, purserdb.LockPrepaidBalanceCentsParams{TenantID: p.tenantID, Currency: billing.LedgerCurrency})
	if errors.Is(err, sql.ErrNoRows) {
		return PrepaidStandingUnchanged, nil
	}
	if err != nil {
		return PrepaidStandingUnchanged, err
	}
	p.balanceCents = balance
	switch {
	case p.status == "active" && balance < suspensionThresholdCents:
		rows, err := queries.SuspendActiveTenantSubscriptions(ctx, p.tenantID)
		if err != nil || rows == 0 {
			return PrepaidStandingUnchanged, err
		}
		if err := queries.EnqueueSuspendedTenantStop(ctx, p.tenantID); err != nil {
			return PrepaidStandingUnchanged, err
		}
		if err := billingevents.NewAndEnqueue(ctx, tx, p.tenantID, p.tenantID, &publicv1.AccountSuspended{
			Reason: publicv1.SuspensionReason_SUSPENSION_REASON_BALANCE_EXHAUSTED,
		}, events.Actor{}); err != nil {
			return PrepaidStandingUnchanged, err
		}
		p.status = "suspended"
		return PrepaidStandingSuspended, nil
	case p.status == "suspended" && balance >= suspensionThresholdCents:
		rows, err := queries.ReactivateFundedSubscription(ctx, p.tenantID)
		if err != nil || rows == 0 {
			return PrepaidStandingUnchanged, err
		}
		p.status = "active"
		return PrepaidStandingReactivated, nil
	}
	return PrepaidStandingUnchanged, nil
}
