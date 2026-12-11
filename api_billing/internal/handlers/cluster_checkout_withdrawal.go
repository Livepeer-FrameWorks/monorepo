package handlers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/subscriptions"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// WithdrawPendingClusterCheckout cancels a monthly cluster checkout that has not
// activated. An open Stripe session is expired so it cannot be paid; a completed
// one has its unactivated subscription cancelled and its checkout invoice
// refunded. A first payment still settling returns
// billing.ErrCheckoutSettlementPending and leaves the checkout in place. It
// reports false when the cluster has no pending checkout.
func (s *Service) WithdrawPendingClusterCheckout(ctx context.Context, tenantID, clusterID string) (bool, error) {
	pending, err := purserdb.New(s.db).GetPendingClusterCheckout(ctx, purserdb.GetPendingClusterCheckoutParams{TenantID: tenantID, ClusterID: clusterID})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read pending cluster checkout: %w", err)
	}
	if pending.SessionID != "" || (pending.CustomerID != "" && pending.IntentID != "") {
		if s.stripeClient == nil {
			return true, errors.New("stripe is not configured")
		}
		result, recoverErr := s.stripeClient.RecoverReservedCheckout(ctx, pending.CustomerID, pending.IntentID, pending.SessionID)
		if len(result.RefundSettlements) > 0 {
			queueErr := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
				if _, lockErr := subscriptions.LockChange(ctx, tx, tenantID, subscriptions.PreservePricing); lockErr != nil {
					return lockErr
				}
				return enqueueRefundSettlements(ctx, purserdb.New(tx), tenantID, result.RefundSettlements)
			})
			if queueErr != nil {
				return true, errors.Join(recoverErr, queueErr)
			}
		}
		if recoverErr != nil {
			return true, fmt.Errorf("withdraw cluster checkout at Stripe: %w", recoverErr)
		}
	}
	err = database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		if _, lockErr := subscriptions.LockChange(ctx, tx, tenantID, subscriptions.PreservePricing); lockErr != nil {
			return lockErr
		}
		q := purserdb.New(tx)
		if _, withdrawErr := q.WithdrawPendingClusterCheckout(ctx, purserdb.WithdrawPendingClusterCheckoutParams{
			TenantID: tenantID, ClusterID: clusterID, IntentID: pending.IntentID,
		}); withdrawErr != nil {
			return withdrawErr
		}
		return q.CancelClusterCheckoutIntent(ctx, purserdb.CancelClusterCheckoutIntentParams{TenantID: tenantID, IntentID: pending.IntentID})
	})
	if err != nil {
		return true, fmt.Errorf("record withdrawn cluster checkout: %w", err)
	}
	s.logger.WithFields(logging.Fields{"tenant_id": tenantID, "cluster_id": clusterID, "intent_id": pending.IntentID}).Info("Withdrew pending cluster checkout")
	return true, nil
}
