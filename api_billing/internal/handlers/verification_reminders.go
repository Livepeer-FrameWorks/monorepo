package handlers

import (
	"context"
	"time"

	"frameworks/api_billing/internal/database/purserdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

// verificationReminderInterval is how often due verification reminders are
// looked for. A tenant becomes due one day after signing up.
const verificationReminderInterval = 15 * time.Minute

// runVerificationReminders sends each unverified tenant that ingested by its
// first day one reminder that its streams are previews until it verifies.
func (jm *JobManager) runVerificationReminders(ctx context.Context) {
	ticker := time.NewTicker(verificationReminderInterval)
	defer ticker.Stop()
	for {
		jm.verificationReminderTick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-jm.stopCh:
			return
		case <-ticker.C:
		}
	}
}

func (jm *JobManager) verificationReminderTick(ctx context.Context) {
	if jm.emailService == nil || !jm.emailService.IsConfigured() {
		return
	}
	jm.sendDueVerificationReminders(ctx, jm.emailService.SendVerificationReminderEmail)
}

// sendDueVerificationReminders claims each due tenant's reminder before
// sending it, so a crash between the two never sends it twice.
func (jm *JobManager) sendDueVerificationReminders(ctx context.Context, send func(email, name string) error) {
	if jm.commodoreClient == nil {
		return
	}
	q := purserdb.New(jm.db)
	due, err := q.ListVerificationRemindersDue(ctx)
	if err != nil {
		jm.logger.WithError(err).Warn("Verification reminder discovery unavailable")
		return
	}
	for _, tenantID := range due {
		if ctx.Err() != nil {
			return
		}
		identityCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		owner, ownerErr := jm.commodoreClient.GetTenantPrimaryUser(identityCtx, tenantID)
		cancel()
		if ownerErr != nil || owner.GetEmail() == "" {
			// Wallet-only owners have no email to remind; the dashboard
			// banner still shows them how to verify.
			continue
		}
		tenantUUID, parseErr := uuid.Parse(tenantID)
		if parseErr != nil {
			continue
		}
		claimed, claimErr := q.ClaimVerificationReminder(ctx, tenantUUID)
		if claimErr != nil || claimed == 0 {
			continue
		}
		if sendErr := send(owner.GetEmail(), owner.GetName()); sendErr != nil {
			jm.logger.WithError(sendErr).WithField("tenant_id", tenantID).Warn("Verification reminder was not delivered")
			continue
		}
		jm.logger.WithFields(logging.Fields{"tenant_id": tenantID}).Info("Sent verification reminder")
	}
}
