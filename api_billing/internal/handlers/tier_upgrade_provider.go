package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/subscriptions"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/google/uuid"
)

const (
	// tierUpgradeWorkTime bounds one round of provider work. A claim
	// (ClaimTierUpgradeCall) outlasts it and the write of its result.
	tierUpgradeWorkTime = 30 * time.Second
	// tierUpgradeRecordTime bounds the write of a provider's answer, which
	// goes on when the caller has left.
	tierUpgradeRecordTime = 10 * time.Second
	tierUpgradeClaimPoll  = 250 * time.Millisecond
)

// errTierUpgradeClaimed means another process has the provider call of this
// upgrade, or its answer never came and the claim has not run out yet.
var errTierUpgradeClaimed = errors.New("the provider call of this upgrade is still outstanding")

// tierUpgradeAttempt is one upgrade as its last transaction left it.
type tierUpgradeAttempt struct {
	row           purserdb.GetTierUpgradeRow
	receipt       billing.TierUpgradeReceipt
	rejected      error
	accountClosed bool
	// call identifies the claim on the provider call that has to follow.
	call string
	// refund asks the provider to return a purchase that starts after the
	// account closed, instead of making or locating one.
	refund bool
}

// beginTierUpgrade settles what needs no provider and otherwise claims the
// provider call. It waits, without a lock or a connection, while another
// process has the claim.
func (s *Service) beginTierUpgrade(ctx context.Context, tenantID, id string) (*tierUpgradeAttempt, error) {
	for {
		attempt, err := s.claimTierUpgrade(ctx, tenantID, id)
		if !errors.Is(err, errTierUpgradeClaimed) {
			return attempt, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(tierUpgradeClaimPoll):
		}
	}
}

func (s *Service) claimTierUpgrade(ctx context.Context, tenantID, id string) (*tierUpgradeAttempt, error) {
	var attempt *tierUpgradeAttempt
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		attempt = &tierUpgradeAttempt{}
		locked, err := subscriptions.LockChange(ctx, tx, tenantID, subscriptions.PreservePricing)
		if err != nil {
			return err
		}
		q := purserdb.New(tx)
		attempt.row, err = q.GetTierUpgrade(ctx, purserdb.GetTierUpgradeParams{TenantID: tenantID, ID: id})
		row := &attempt.row
		if err != nil || row.State == "completed" || row.State == "cancelled" {
			return err
		}
		if row.ProviderCallOutstanding {
			return errTierUpgradeClaimed
		}
		if err = json.Unmarshal(row.ProviderReceipt, &attempt.receipt); err != nil {
			return err
		}
		attempt.accountClosed = locked.AccountClosed
		if cancelled, cancelErr := attempt.cancelUnaccepted(ctx, q, locked); cancelled || cancelErr != nil {
			return cancelErr
		}
		if row.State == "provider_applied" && locked.AccountClosed {
			closure, closureErr := q.GetTenantBillingClosure(ctx, tenantID)
			if closureErr != nil {
				return closureErr
			}
			// A purchase confirmed before closure keeps its paid month and is
			// applied up to the cutoff. One that starts at or after it never
			// delivered its month, so only that purchase's receipt is refunded.
			attempt.refund = !attempt.receipt.PeriodStart.Before(closure.ClosedAt)
		}
		if row.State != "requested" && !attempt.refund {
			return nil
		}
		attempt.call = uuid.NewString()
		return q.ClaimTierUpgradeCall(ctx, purserdb.ClaimTierUpgradeCallParams{TenantID: tenantID, ID: id, CallID: attempt.call})
	})
	if err != nil {
		return nil, err
	}
	return attempt, nil
}

// cancelUnaccepted ends a local receipt that never became a purchase: it does
// only when pricing and its invoice commit together.
func (a *tierUpgradeAttempt) cancelUnaccepted(ctx context.Context, q *purserdb.Queries, locked subscriptions.LockedSubscription) (bool, error) {
	if !shouldCancelUnacceptedUpgrade(a.row, locked) {
		return false, nil
	}
	if !locked.AccountClosed && locked.Current.Status != "active" {
		a.rejected = fmt.Errorf("%w: subscription no longer active; the unapplied upgrade was cancelled", billing.ErrTierUpgradeRejected)
	}
	return true, a.cancel(ctx, q)
}

func (a *tierUpgradeAttempt) cancel(ctx context.Context, q *purserdb.Queries) error {
	a.row.State = "cancelled"
	if err := q.ClearCancelledTierUpgrade(ctx, a.row.TenantID); err != nil {
		return err
	}
	return setTierUpgradeProgress(ctx, q, a.row, a.receipt)
}

// lockedAttempt runs write with the subscription locked and the upgrade read
// again, provided this attempt still has the claim.
func (s *Service) lockedAttempt(ctx context.Context, a *tierUpgradeAttempt, write func(*sql.Tx, *purserdb.Queries, subscriptions.LockedSubscription) error) error {
	receipt := a.receipt
	return database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		a.rejected, a.receipt = nil, receipt
		locked, err := subscriptions.LockChange(ctx, tx, a.row.TenantID, subscriptions.PreservePricing)
		if err != nil {
			return err
		}
		q := purserdb.New(tx)
		current, err := q.GetTierUpgrade(ctx, purserdb.GetTierUpgradeParams{TenantID: a.row.TenantID, ID: a.row.ID})
		if err != nil {
			return err
		}
		if current.ProviderCallID != a.call {
			return errTierUpgradeClaimed
		}
		a.row, a.accountClosed = current, locked.AccountClosed
		return write(tx, q, locked)
	})
}

// reconcileTierUpgradeProvider makes the claimed provider call and records its
// answer. No transaction is open while a provider or another service is asked,
// so the tenant's billing goes on meanwhile. Every outcome is defined:
//   - the subscription changed before the purchase: the recheck under the lock
//     cancels the upgrade, and the provider was never asked to charge;
//   - it changed during the purchase: the receipt is recorded, and the next
//     round applies, cancels or refunds it against the changed state;
//   - the process ended, or the answer never came: the claim runs out, and the
//     next process finds the purchase by its metadata before anything else.
func (s *Service) reconcileTierUpgradeProvider(ctx context.Context, a *tierUpgradeAttempt) error {
	answered := true
	defer func() {
		if answered {
			s.releaseTierUpgradeCall(ctx, a)
		}
	}()
	if a.refund {
		return s.refundClosedTierUpgrade(ctx, a)
	}
	request := billing.TierUpgradeRequest{ID: a.row.ID, TenantID: a.row.TenantID, OldTierID: a.row.OldTierID, TierID: a.row.TierID, CustomerID: a.row.CustomerID,
		SubscriptionID: a.row.ProviderSubscriptionID, PriceID: a.row.StripePriceID, RequestedAt: a.row.RequestedAt,
		OldPeriodStart: a.row.OldPeriodStart, OldPeriodEnd: a.row.OldPeriodEnd, BaseCents: a.row.BaseCents, OldBaseCents: a.row.OldBaseCents,
	}
	// Resolve a possibly committed purchase before applying eligibility
	// checks that may have changed while its response was lost.
	native := a.row.Provider == "stripe" || a.row.Provider == "mollie"
	if native {
		locate := request
		locate.LocateOnly = true
		receipt, err := s.providerTierUpgrade(ctx, a.row, locate)
		if err == nil {
			return s.recordTierUpgradeReceipt(ctx, a, receipt)
		}
		if !errors.Is(err, billing.ErrTierUpgradeRejected) {
			return err
		}
	}
	buy, err := s.checkTierUpgradePurchase(ctx, a, native)
	if err != nil || !buy {
		return err
	}
	receipt, err := s.providerTierUpgrade(ctx, a.row, request)
	if errors.Is(err, billing.ErrTierUpgradeRejected) {
		return s.recordTierUpgradeRefusal(ctx, a, err)
	}
	if err != nil {
		// Without an answer the provider may still be working on the request.
		var netErr net.Error
		answered = ctx.Err() == nil && (!errors.As(err, &netErr) || !netErr.Timeout())
		return err
	}
	return s.recordTierUpgradeReceipt(ctx, a, receipt)
}

// checkTierUpgradePurchase decides under the subscription lock whether an
// upgrade the provider does not have yet may still be bought.
func (s *Service) checkTierUpgradePurchase(ctx context.Context, a *tierUpgradeAttempt, native bool) (bool, error) {
	var boundaryErr error
	if !a.accountClosed && !a.row.RecoveryRequestedAt.Valid {
		_, boundaryErr = PrepareProviderBillingBoundary(ctx, s.db, s.logger, s, a.row.TenantID, a.row.RequestedAt)
	}
	answered, err := gatherInvoiceVATEvidence(ctx, s.db, a.row.TenantID)
	if err != nil {
		return false, err
	}
	buy := false
	err = s.lockedAttempt(ctx, a, func(tx *sql.Tx, q *purserdb.Queries, locked subscriptions.LockedSubscription) error {
		buy = false
		a.receipt = billing.TierUpgradeReceipt{}
		row := a.row
		if cancelled, cancelErr := a.cancelUnaccepted(ctx, q, locked); cancelled || cancelErr != nil {
			return cancelErr
		}
		if native && (locked.AccountClosed || row.RecoveryRequestedAt.Valid) {
			return a.cancel(ctx, q)
		}
		if locked.HasGrant {
			return subscriptions.ErrOutstandingGrant
		}
		if locked.Current.TierID != row.OldTierID || locked.Current.BillingModel != "postpaid" || locked.Current.Status != "active" {
			a.rejected = fmt.Errorf("%w: the subscription changed before its accepted upgrade was reconciled", billing.ErrTierUpgradeRejected)
			return a.cancel(ctx, q)
		}
		if _, taxErr := assessInvoiceTaxTx(ctx, tx, row.TenantID, max(row.BaseCents, 0), time.Now().UTC(), answered); taxErr != nil {
			review := permanentInvoiceTaxReview(taxErr)
			if review == nil {
				return taxErr
			}
			if recordErr := recordTierUpgradeTaxReview(ctx, q, row, review); recordErr != nil {
				return recordErr
			}
			a.rejected = errors.Join(billing.ErrTierUpgradeRejected, taxErr)
			a.row.State = "cancelled"
			if progressErr := setTierUpgradeProgress(ctx, q, a.row, a.receipt); progressErr != nil {
				return progressErr
			}
			return q.ClearRejectedTierUpgrade(ctx, purserdb.ClearRejectedTierUpgradeParams{TenantID: row.TenantID, ID: row.ID})
		}
		if startErr := StartAssessedTaxHandling(ctx, tx, row.TenantID); startErr != nil {
			return startErr
		}
		if boundaryErr != nil {
			return boundaryErr
		}
		var refusal error
		if row.Provider == "advance" || row.Provider == "mollie" {
			if _, planErr := planPreviousBaseFee(ctx, q, row.TenantID, row.RequestedAt); planErr != nil {
				if !errors.Is(planErr, ErrBaseFeePaymentPending) {
					return planErr
				}
				refusal = fmt.Errorf("%w: %w", billing.ErrTierUpgradeRejected, planErr)
			}
		}
		// Leave the bounded provider request inside the old monthly period.
		// A located, already-committed purchase reconciles before this check.
		if refusal == nil && !time.Now().Add(tierUpgradeWorkTime).Before(row.OldPeriodEnd) {
			refusal = fmt.Errorf("%w: the previous billing period is ending; wait for renewal before purchasing an upgrade", billing.ErrTierUpgradeRejected)
		}
		if refusal != nil {
			a.rejected = refusal
			return a.cancel(ctx, q)
		}
		buy = true
		// The claim lasts its full time from here on.
		return q.ClaimTierUpgradeCall(ctx, purserdb.ClaimTierUpgradeCallParams{TenantID: row.TenantID, ID: row.ID, CallID: a.call})
	})
	return buy, err
}

func (s *Service) recordTierUpgradeReceipt(ctx context.Context, a *tierUpgradeAttempt, receipt billing.TierUpgradeReceipt) error {
	if _, err := tierUpgradeBillingStart(a.row, receipt); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tierUpgradeRecordTime)
	defer cancel()
	return s.lockedAttempt(ctx, a, func(_ *sql.Tx, q *purserdb.Queries, _ subscriptions.LockedSubscription) error {
		a.receipt, a.row.State = receipt, "provider_applied"
		return setTierUpgradeProgress(ctx, q, a.row, a.receipt)
	})
}

func (s *Service) recordTierUpgradeRefusal(ctx context.Context, a *tierUpgradeAttempt, refusal error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tierUpgradeRecordTime)
	defer cancel()
	return s.lockedAttempt(ctx, a, func(_ *sql.Tx, q *purserdb.Queries, locked subscriptions.LockedSubscription) error {
		if !locked.AccountClosed && !a.row.RecoveryRequestedAt.Valid {
			a.rejected = refusal
		}
		return a.cancel(ctx, q)
	})
}

// refundClosedTierUpgrade returns a purchase that starts after the account
// closed. The refund has its own idempotency key and the provider lists it, so
// a repeat after a lost record finds the same refund.
func (s *Service) refundClosedTierUpgrade(ctx context.Context, a *tierUpgradeAttempt) error {
	if s.stripeClient == nil {
		return errors.New("stripe upgrade compensation is not configured")
	}
	result, err := s.stripeClient.RefundUnappliedTierUpgrade(ctx, a.row.ID, a.receipt.PaidReceiptID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tierUpgradeRecordTime)
	defer cancel()
	return s.lockedAttempt(ctx, a, func(_ *sql.Tx, q *purserdb.Queries, _ subscriptions.LockedSubscription) error {
		if err := enqueueRefundSettlements(ctx, q, a.row.TenantID, result.RefundSettlements); err != nil {
			return err
		}
		return a.cancel(ctx, q)
	})
}

// releaseTierUpgradeCall lets the next attempt start at once. A claim that
// cannot be released runs out by itself.
func (s *Service) releaseTierUpgradeCall(ctx context.Context, a *tierUpgradeAttempt) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tierUpgradeRecordTime)
	defer cancel()
	if err := purserdb.New(s.db).ReleaseTierUpgradeCall(ctx, purserdb.ReleaseTierUpgradeCallParams{TenantID: a.row.TenantID, ID: a.row.ID, CallID: a.call}); err != nil {
		s.logger.WithError(err).WithField("tenant_id", a.row.TenantID).WithField("upgrade_id", a.row.ID).Warn("Tier upgrade claim stays until it runs out")
	}
}
