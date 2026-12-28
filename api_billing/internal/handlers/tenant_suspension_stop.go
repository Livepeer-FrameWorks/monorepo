package handlers

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/subscriptions"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
)

// stopSuspendedTenantStreams skips a subscription that already resumed. The
// short state-read transaction ends before fanout so slow cells cannot hold
// the subscription lock. An already dispatched stop can race resumption.
func (jm *JobManager) stopSuspendedTenantStreams(ctx context.Context, tenantID string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	suspended := false
	err := database.WithRetryablePostgresTx(ctx, jm.db, nil, func(tx *sql.Tx) error {
		suspended = false
		locked, err := subscriptions.LockChange(ctx, tx, tenantID, subscriptions.PreservePricing)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		suspended = locked.Current.Status == "suspended"
		return nil
	})
	if err != nil || !suspended {
		return err
	}
	if jm.commodoreClient == nil {
		return errors.New("stream suspension delivery is not configured")
	}
	_, err = jm.commodoreClient.TerminateTenantStreams(ctx, tenantID, "insufficient_balance")
	return err
}

// sendSuspensionNotice emails a suspended tenant once per suspension, whatever
// charge or reversal caused it. A subscription that already resumed gets none.
// Without any address the suspension shows only in the account.
func (jm *JobManager) sendSuspensionNotice(ctx context.Context, tenantID string) error {
	notice, err := purserdb.New(jm.db).GetSuspensionNotice(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if notice.Status != "suspended" {
		return nil
	}
	recipient, err := billingRecipient(ctx, jm.commodoreClient, tenantID, notice.Recipient)
	if errors.Is(err, errNoBillingRecipient) {
		jm.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Suspension notice not sent")
		return nil
	}
	if err != nil {
		return err
	}
	tenantName := ""
	if tenant, infoErr := jm.billing.getTenantInfo(tenantID); infoErr == nil && tenant != nil {
		tenantName = tenant.Name
	}
	return jm.emailService.SendAccountSuspendedEmail(recipient, tenantName, float64(notice.BalanceCents)/100, billing.LedgerCurrency)
}
