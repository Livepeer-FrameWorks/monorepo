package handlers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"frameworks/api_billing/internal/appconfig"
	"frameworks/api_billing/internal/database/purserdb"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// errNoBillingRecipient marks a tenant without any address for billing mail.
// Its text is stored as the notice's error, where ListPrepaidPaymentNotices
// and the operator's billing diagnosis read it.
var errNoBillingRecipient = errors.New("no billing email and no verified admin email")

// billingRecipient returns the address for a tenant's billing mail: its billing
// email, or else the primary user's address once an admin has verified theirs.
// A failed lookup is an error of its own, because an address may exist.
func billingRecipient(ctx context.Context, commodore CommodoreClient, tenantID, billingEmail string) (string, error) {
	if email := strings.TrimSpace(billingEmail); email != "" {
		return email, nil
	}
	if commodore == nil {
		return "", errNoBillingRecipient
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	identity, err := commodore.GetTenantPrimaryUser(ctx, tenantID)
	if err != nil && status.Code(err) != codes.NotFound {
		return "", fmt.Errorf("look up the tenant's admin email: %w", err)
	}
	if email := strings.TrimSpace(identity.GetEmail()); identity.GetFreeTierEligible() && email != "" {
		return email, nil
	}
	return "", errNoBillingRecipient
}

func (jm *JobManager) runPrepaidPaymentNotices(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		jm.prepaidPaymentNoticeTick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-jm.stopCh:
			return
		case <-ticker.C:
		}
	}
}
func (jm *JobManager) prepaidPaymentNoticeTick(ctx context.Context) {
	if jm.billing == nil {
		return
	}
	q := purserdb.New(jm.db)
	notices, err := q.ListPrepaidPaymentNotices(ctx, errNoBillingRecipient.Error())
	if err != nil {
		jm.logger.WithError(err).Warn("Payment notice discovery unavailable")
		return
	}
	for _, n := range notices {
		if ctx.Err() != nil {
			return
		}
		claimed, claimErr := q.ClaimPrepaidPaymentNotice(ctx, purserdb.ClaimPrepaidPaymentNoticeParams{TenantID: n.TenantID, Kind: n.Kind, GraceEndsAt: n.GraceEndsAt, FreeRecoveryUntil: n.FreeRecoveryUntil})
		if claimErr != nil || claimed == 0 {
			continue
		}
		recipient, sendErr := billingRecipient(ctx, jm.commodoreClient, n.TenantID, n.Recipient)
		if sendErr == nil {
			n.Recipient = recipient
			sendErr = jm.billing.sendPrepaidPaymentNotice(n)
		}
		lastError := sql.NullString{}
		if sendErr != nil {
			lastError = sql.NullString{String: sendErr.Error(), Valid: true}
			log := jm.logger.WithError(sendErr).WithField("tenant_id", n.TenantID).WithField("notice", n.Kind)
			if !errors.Is(sendErr, errNoBillingRecipient) {
				log.Warn("Payment notice awaits retry")
			} else if n.LastError != errNoBillingRecipient.Error() {
				log.Warn("Payment notice waits for a billing email")
			}
		}
		if _, finishErr := q.FinishPrepaidPaymentNotice(ctx, purserdb.FinishPrepaidPaymentNoticeParams{TenantID: n.TenantID, Kind: n.Kind, GraceEndsAt: n.GraceEndsAt, FreeRecoveryUntil: n.FreeRecoveryUntil, Sent: sendErr == nil, LastError: lastError}); finishErr != nil {
			jm.logger.WithError(finishErr).Warn("Payment notice delivery receipt unavailable")
		}
	}
}
func (s *Service) sendPrepaidPaymentNotice(n purserdb.ListPrepaidPaymentNoticesRow) error {
	if s.emailService == nil || !s.emailService.IsConfigured() {
		return fmt.Errorf("email service not configured")
	}
	if strings.TrimSpace(appconfig.Runtime().WebAppURL) == "" {
		return fmt.Errorf("web app URL not configured")
	}
	templateName := "prepaid_payment_grace"
	deadline := n.GraceEndsAt.Time
	subject := "Your prepaid payment grace"
	if n.Kind == "low" {
		templateName = "prepaid_low_balance"
		subject = "Your prepaid balance is running low"
	}
	if n.Kind == "recovery" || n.Kind == "recovery_reminder" {
		templateName = "prepaid_media_recovery"
		subject = "Your media recovery window"
		deadline = n.FreeRecoveryUntil.Time
	}
	body, err := s.emailService.renderBillingTemplate(templateName, EmailData{TenantName: n.TenantName, DueDate: deadline, Amount: float64(n.GraceCreditCents) / 100, Balance: float64(n.BalanceCents) / 100, Currency: "EUR", LoginURL: strings.TrimRight(appconfig.Runtime().WebAppURL, "/") + "/account/balance"})
	if err != nil {
		return err
	}
	return s.emailService.sendEmail(n.Recipient, subject, body)
}
