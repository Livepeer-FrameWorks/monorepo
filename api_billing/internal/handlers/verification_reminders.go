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
	cursor := purserdb.ListVerificationReminderPageParams{AfterCreatedAt: time.Unix(0, 0).UTC()}
	for ctx.Err() == nil {
		page, err := q.ListVerificationReminderPage(ctx, cursor)
		if err != nil {
			jm.logger.WithError(err).Warn("Verification reminder discovery unavailable")
			return
		}
		for _, row := range page {
			if row.Due {
				jm.sendVerificationReminder(ctx, q, row.TenantID, send)
			}
		}
		if len(page) < verificationReminderPageSize {
			return
		}
		last := page[len(page)-1]
		next, parseErr := uuid.Parse(last.TenantID)
		if parseErr != nil || !last.CreatedAt.Valid {
			return
		}
		cursor = purserdb.ListVerificationReminderPageParams{AfterCreatedAt: last.CreatedAt.Time, AfterTenantID: next}
	}
}

// verificationReminderPageSize is the LIMIT of ListVerificationReminderPage;
// a shorter page is the end of the sign-up window.
const verificationReminderPageSize = 50

func (jm *JobManager) sendVerificationReminder(ctx context.Context, q *purserdb.Queries, tenantID string, send func(email, name string) error) {
	if ctx.Err() != nil {
		return
	}
	identityCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	owner, ownerErr := jm.commodoreClient.GetTenantPrimaryUser(identityCtx, tenantID)
	cancel()
	if ownerErr != nil || owner.GetEmail() == "" {
		// Wallet-only owners have no email to remind; the dashboard
		// banner still shows them how to verify.
		return
	}
	tenantUUID, parseErr := uuid.Parse(tenantID)
	if parseErr != nil {
		return
	}
	claimed, claimErr := q.ClaimVerificationReminder(ctx, tenantUUID)
	if claimErr != nil || claimed == 0 {
		return
	}
	if sendErr := send(owner.GetEmail(), owner.GetName()); sendErr != nil {
		jm.logger.WithError(sendErr).WithField("tenant_id", tenantID).Warn("Verification reminder was not delivered")
		return
	}
	jm.logger.WithFields(logging.Fields{"tenant_id": tenantID}).Info("Sent verification reminder")
}
