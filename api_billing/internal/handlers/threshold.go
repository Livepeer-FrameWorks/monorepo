package handlers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"frameworks/api_billing/internal/database/purserdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const suspensionThresholdCents int64 = -1000

// ThresholdEnforcer ensures prepaid balance thresholds trigger enforcement actions.
type ThresholdEnforcer struct {
	db              *sql.DB
	logger          logging.Logger
	commodoreClient CommodoreClient
	emailService    *EmailService
	billing         *Service
	dnsRevoker      DNSEntitlementRevoker
}

type DNSEntitlementRevoker interface {
	RevokeDNSEntitlements(ctx context.Context, tenantID string) error
}

func NewThresholdEnforcer(db *sql.DB, logger logging.Logger, commodoreClient CommodoreClient, emailService *EmailService, billing *Service, dnsRevoker DNSEntitlementRevoker) *ThresholdEnforcer {
	return &ThresholdEnforcer{
		db:              db,
		logger:          logger,
		commodoreClient: commodoreClient,
		emailService:    emailService,
		billing:         billing,
		dnsRevoker:      dnsRevoker,
	}
}

// EnforcePrepaidThresholds enforces zero-crossing and suspension thresholds for prepaid tenants.
func (e *ThresholdEnforcer) EnforcePrepaidThresholds(ctx context.Context, tenantID string, previousBalance, newBalance int64) error {
	if tenantID == "" {
		return nil
	}

	isPrepaid, err := e.isPrepaidTenant(ctx, tenantID)
	if err != nil {
		e.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"error":     err,
		}).Warn("Failed to resolve billing model for threshold enforcement")
		return err
	}
	if !isPrepaid {
		return nil
	}

	if previousBalance > 0 && newBalance <= 0 {
		e.invalidateTenantCache(ctx, tenantID, "balance_crossed_zero")
	}

	if newBalance <= 0 && e.billing != nil {
		if err := e.billing.ConvergeTenantEntitlements(ctx, tenantID); err != nil {
			e.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Payment grace reconciliation awaits retry")
		}
	}

	if newBalance <= 0 && e.billing != nil {
		stillPrepaid, modelErr := e.isPrepaidTenant(ctx, tenantID)
		if modelErr != nil {
			return modelErr
		}
		if !stillPrepaid {
			return nil
		}
	}
	if newBalance < suspensionThresholdCents {
		if err := e.suspendTenantForBalance(ctx, tenantID, newBalance); err != nil {
			return err
		}
	}

	return nil
}

func (e *ThresholdEnforcer) isPrepaidTenant(ctx context.Context, tenantID string) (bool, error) {
	billingModel, err := purserdb.New(e.db).GetActiveTenantBillingModel(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return billingModel == "prepaid", nil
}

func (e *ThresholdEnforcer) invalidateTenantCache(ctx context.Context, tenantID, reason string) {
	if e.commodoreClient == nil {
		return
	}
	invalidateCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := e.commodoreClient.InvalidateTenantCache(invalidateCtx, tenantID, reason)
	if err != nil {
		e.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"reason":    reason,
			"error":     err,
		}).Warn("Failed to invalidate tenant cache after balance change")
	}
}

// suspendTenantForBalance sets the tenant's status from the balance it has
// when the subscription lock is held, not from balanceCents: a credit that
// committed after the debit that reported it keeps a funded tenant active.
// A suspension commits account.suspended with it, and every external call runs
// after that commit.
func (e *ThresholdEnforcer) suspendTenantForBalance(ctx context.Context, tenantID string, balanceCents int64) error {
	var (
		change    PrepaidStandingChange
		suspended bool
	)
	err := database.WithRetryablePostgresTx(ctx, e.db, nil, func(tx *sql.Tx) error {
		standing, err := LockPrepaidStandingTx(ctx, tx, tenantID)
		if err != nil {
			return err
		}
		if change, err = standing.SettleTx(ctx, tx); err != nil {
			return err
		}
		suspended = standing.Suspended()
		if change != PrepaidStandingUnchanged {
			balanceCents = standing.BalanceCents()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if change == PrepaidStandingReactivated {
		if e.billing != nil {
			if err := e.billing.ConvergeTenantEntitlements(ctx, tenantID); err != nil {
				e.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Reactivated tenant entitlement repair awaits retry")
			}
		}
		e.invalidateTenantCache(ctx, tenantID, "balance_topped_up")
		return nil
	}
	if !suspended {
		return nil
	}

	// Revoke on every observation, even when the subscription was already
	// suspended. That makes a retry repair a prior Quartermaster outage instead
	// of waiting for the hourly sweep.
	if e.dnsRevoker != nil {
		if err := e.dnsRevoker.RevokeDNSEntitlements(ctx, tenantID); err != nil {
			return fmt.Errorf("revoke DNS entitlements after suspension: %w", err)
		}
	}

	if change != PrepaidStandingSuspended {
		return nil
	}

	e.logger.WithFields(logging.Fields{
		"tenant_id":     tenantID,
		"balance_cents": balanceCents,
	}).Warn("Suspended tenant due to negative prepaid balance")

	if e.commodoreClient != nil {
		terminateCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		resp, err := e.commodoreClient.TerminateTenantStreams(terminateCtx, tenantID, "insufficient_balance")
		if err != nil {
			e.logger.WithError(err).WithFields(logging.Fields{"tenant_id": tenantID, "streams_terminated": resp.GetStreamsTerminated(), "sessions_terminated": resp.GetSessionsTerminated(), "stream_names": resp.GetStreamNames()}).Warn("Tenant suspension stream termination incomplete; durable retry remains queued")
		} else {
			e.logger.WithFields(logging.Fields{
				"tenant_id":           tenantID,
				"streams_terminated":  resp.StreamsTerminated,
				"sessions_terminated": resp.SessionsTerminated,
				"stream_names":        resp.StreamNames,
			}).Info("Terminated tenant streams due to insufficient balance")
		}

		e.invalidateTenantCache(ctx, tenantID, "suspended")
	}

	e.notifyTenantSuspended(tenantID, balanceCents)
	return nil
}

func (e *ThresholdEnforcer) notifyTenantSuspended(tenantID string, balanceCents int64) {
	if e.emailService == nil {
		return
	}

	billingEmail, err := purserdb.New(e.db).GetTenantBillingEmail(context.Background(), tenantID)
	if err != nil {
		e.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"error":     err,
		}).Warn("Failed to load billing email for suspension notification")
		return
	}
	recipient, err := billingRecipient(context.Background(), e.commodoreClient, tenantID, billingEmail.String)
	if err != nil {
		e.logger.WithError(err).WithField("tenant_id", tenantID).Warn("No recipient for suspension notification")
		return
	}

	tenantName := ""
	if tenantInfo, err := e.billing.getTenantInfo(tenantID); err == nil && tenantInfo != nil {
		tenantName = tenantInfo.Name
	}

	balance := float64(balanceCents) / 100
	if err := e.emailService.SendAccountSuspendedEmail(recipient, tenantName, balance, billing.LedgerCurrency); err != nil {
		e.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"error":     err,
		}).Warn("Failed to send suspension notification email")
	}
}
