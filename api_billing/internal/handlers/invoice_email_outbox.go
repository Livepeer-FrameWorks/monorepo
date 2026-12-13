package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"github.com/google/uuid"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/outbox"
)

type invoiceEmailPayload struct {
	InvoiceID        string
	TenantID         string
	Recipient        string
	NotificationType string
	ReminderStage    int
}

const (
	invoiceCreatedNotification   = "invoice_created"
	overdueReminderNotification  = "overdue_reminder"
	prepaidStatementNotification = "prepaid_statement"
)

type invoiceEmailOutboxStore struct {
	db *sql.DB
}

type invoiceEmailDispatcher struct {
	jobs          *JobManager
	send          func(recipient, invoiceID string, amount, meteredAmount, grossMeteredAmount float64, currency string, dueDate time.Time, lineItems []EmailInvoiceLineItem, fx EmailFX) error
	sendReminder  func(recipient, invoiceID string, amount float64, currency string, daysPastDue int, fx EmailFX) error
	sendStatement func(recipient string, statement EmailPrepaidStatement, lineItems []EmailInvoiceLineItem) error
}

func enqueueInvoiceEmailTx(ctx context.Context, tx *sql.Tx, invoiceID, tenantID, recipient, status string) error {
	if tx == nil {
		return errors.New("enqueue invoice email: nil transaction")
	}
	if status != "pending" && status != "paid" {
		return nil
	}
	if invoiceID == "" || tenantID == "" {
		return errors.New("enqueue invoice email: invoice_id and tenant_id are required")
	}
	if strings.TrimSpace(recipient) == "" {
		return nil
	}
	err := purserdb.New(tx).EnqueueInvoiceEmail(ctx, purserdb.EnqueueInvoiceEmailParams{
		InvoiceID: invoiceID,
		TenantID:  tenantID,
		Recipient: strings.TrimSpace(recipient),
	})
	if err != nil {
		return fmt.Errorf("insert invoice email outbox: %w", err)
	}
	return nil
}

func invoiceEmailClaimID(tenantID, id string) string {
	return tenantID + "/" + id
}

func parseInvoiceEmailClaimID(claimID string) (tenantID, id string, err error) {
	parts := strings.SplitN(claimID, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("invalid invoice email claim id %q", claimID)
	}
	return parts[0], parts[1], nil
}

// invoiceEmailPreRenewalLease is the lease a Purser replica that does not
// renew its claims holds an invoice email for, measured from claimed_at. Its
// claims carry no lease end after claimed_at, and the claim query keeps them
// for this long so a rolling upgrade does not send an email such a replica may
// still be sending.
const invoiceEmailPreRenewalLease = 20 * time.Minute

func (s *invoiceEmailOutboxStore) ClaimBatch(ctx context.Context, batchSize int, lease time.Duration) (claims []outbox.Claim[invoiceEmailPayload], err error) {
	if s.db == nil {
		return nil, errors.New("claim invoice emails: nil database")
	}
	txErr := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		queries := purserdb.New(tx)
		candidates, err := queries.ClaimInvoiceEmailCandidates(ctx, purserdb.ClaimInvoiceEmailCandidatesParams{
			PreRenewalLeaseMilliseconds: invoiceEmailPreRenewalLease.Milliseconds(),
			BatchSize:                   int32(batchSize),
		})
		if err != nil {
			return fmt.Errorf("select invoice email outbox: %w", err)
		}

		claims = make([]outbox.Claim[invoiceEmailPayload], 0, len(candidates))
		for _, candidate := range candidates {
			leaseToken := uuid.New()
			affected, leaseErr := queries.LeaseInvoiceEmail(ctx, purserdb.LeaseInvoiceEmailParams{
				LeaseMilliseconds: lease.Milliseconds(),
				LeaseToken:        uuid.NullUUID{UUID: leaseToken, Valid: true},
				ID:                candidate.ID,
				TenantID:          candidate.TenantID,
			})
			if leaseErr != nil {
				return fmt.Errorf("lease invoice email outbox: %w", leaseErr)
			}
			if affected != 1 {
				return errors.New("lease invoice email outbox: selected row disappeared")
			}
			claims = append(claims, outbox.Claim[invoiceEmailPayload]{
				ID:         invoiceEmailClaimID(candidate.TenantID.String(), candidate.ID.String()),
				Attempts:   int(candidate.Attempts),
				LeaseToken: leaseToken.String(),
				Payload: invoiceEmailPayload{
					InvoiceID:        candidate.InvoiceID.String(),
					TenantID:         candidate.TenantID.String(),
					Recipient:        candidate.Recipient,
					NotificationType: candidate.NotificationType,
					ReminderStage:    int(candidate.ReminderStage),
				},
			})
		}
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	return claims, nil
}

// RenewLease moves the lease end of an unsent row the token still owns to
// lease from now.
func (s *invoiceEmailOutboxStore) RenewLease(ctx context.Context, claimID, leaseToken string, lease time.Duration) (bool, error) {
	tenantID, id, err := parseInvoiceEmailClaimID(claimID)
	if err != nil {
		return false, err
	}
	affected, err := purserdb.New(s.db).RenewInvoiceEmailLease(ctx, purserdb.RenewInvoiceEmailLeaseParams{
		LeaseMilliseconds: lease.Milliseconds(), ID: id, TenantID: tenantID, LeaseToken: leaseToken,
	})
	if err != nil {
		return false, fmt.Errorf("renew invoice email lease: %w", err)
	}
	return affected == 1, nil
}

func (s *invoiceEmailOutboxStore) MarkCompleted(ctx context.Context, claimID string) error {
	tenantID, id, err := parseInvoiceEmailClaimID(claimID)
	if err != nil {
		return err
	}
	affected, err := purserdb.New(s.db).CompleteInvoiceEmail(ctx, purserdb.CompleteInvoiceEmailParams{ID: id, TenantID: tenantID})
	return requireInvoiceEmailOutboxUpdate(affected, err)
}

func (s *invoiceEmailOutboxStore) MarkCompletedToken(ctx context.Context, claimID, leaseToken string) error {
	tenantID, id, err := parseInvoiceEmailClaimID(claimID)
	if err != nil {
		return err
	}
	affected, err := purserdb.New(s.db).CompleteInvoiceEmailWithLease(ctx, purserdb.CompleteInvoiceEmailWithLeaseParams{
		ID: id, TenantID: tenantID, LeaseToken: leaseToken,
	})
	return requireInvoiceEmailOutboxUpdate(affected, err)
}

func requireInvoiceEmailOutboxUpdate(affected int64, err error) error {
	if err != nil {
		return err
	}
	if affected == 0 {
		return errors.New("invoice email lease no longer owned")
	}
	return nil
}

func (s *invoiceEmailOutboxStore) RecordFailure(ctx context.Context, claimID string, _ int, _ []string, cause error, backoff time.Duration) error {
	return s.recordFailure(ctx, claimID, cause, backoff, "")
}

func (s *invoiceEmailOutboxStore) RecordFailureToken(ctx context.Context, claimID string, _ int, _ []string, cause error, backoff time.Duration, leaseToken string) error {
	return s.recordFailure(ctx, claimID, cause, backoff, leaseToken)
}

func (s *invoiceEmailOutboxStore) recordFailure(ctx context.Context, claimID string, cause error, backoff time.Duration, leaseToken string) error {
	tenantID, id, err := parseInvoiceEmailClaimID(claimID)
	if err != nil {
		return err
	}
	message := "invoice email dispatch failed"
	if cause != nil {
		message = cause.Error()
	}
	queries := purserdb.New(s.db)
	var affected int64
	if leaseToken == "" {
		affected, err = queries.FailInvoiceEmail(ctx, purserdb.FailInvoiceEmailParams{
			BackoffMilliseconds: backoff.Milliseconds(),
			LastError:           sql.NullString{String: message, Valid: true},
			ID:                  id,
			TenantID:            tenantID,
		})
	} else {
		affected, err = queries.FailInvoiceEmailWithLease(ctx, purserdb.FailInvoiceEmailWithLeaseParams{
			BackoffMilliseconds: backoff.Milliseconds(),
			LastError:           sql.NullString{String: message, Valid: true},
			ID:                  id,
			TenantID:            tenantID,
			LeaseToken:          leaseToken,
		})
	}
	return requireInvoiceEmailOutboxUpdate(affected, err)
}

func (d *invoiceEmailDispatcher) Dispatch(ctx context.Context, payload invoiceEmailPayload) ([]string, error) {
	if d.jobs == nil || d.jobs.db == nil {
		return []string{"smtp"}, errors.New("invoice email dispatcher is not configured")
	}
	if payload.NotificationType == overdueReminderNotification {
		return d.dispatchOverdueReminder(ctx, payload)
	}
	if payload.NotificationType == prepaidStatementNotification {
		return d.dispatchPrepaidStatement(ctx, payload)
	}
	if payload.NotificationType != "" && payload.NotificationType != invoiceCreatedNotification {
		return []string{"smtp"}, fmt.Errorf("unsupported invoice notification type %q", payload.NotificationType)
	}
	send := d.send
	if send == nil {
		if d.jobs.emailService == nil || !d.jobs.emailService.IsConfigured() {
			return []string{"smtp"}, errors.New("invoice email SMTP is not configured")
		}
		send = func(recipient, invoiceID string, amount, meteredAmount, grossMeteredAmount float64, currency string, dueDate time.Time, lineItems []EmailInvoiceLineItem, fx EmailFX) error {
			return d.jobs.emailService.SendInvoiceCreatedEmail(recipient, "", invoiceID, amount, meteredAmount, grossMeteredAmount, currency, dueDate, lineItems, fx)
		}
	}

	header, err := purserdb.New(d.jobs.db).GetInvoiceEmailHeader(ctx, purserdb.GetInvoiceEmailHeaderParams{
		InvoiceID: payload.InvoiceID,
		TenantID:  payload.TenantID,
	})
	if err != nil {
		return []string{"smtp"}, fmt.Errorf("load permanent invoice for email: %w", err)
	}
	if header.Status == "draft" || header.Status == "manual_review" {
		return []string{"smtp"}, fmt.Errorf("invoice %s is not permanent: status %s", payload.InvoiceID, header.Status)
	}
	lineItems, err := d.jobs.loadEmailLineItems(ctx, payload.InvoiceID, payload.TenantID)
	if err != nil {
		return []string{"smtp"}, err
	}
	if len(lineItems) == 0 {
		return []string{"smtp"}, fmt.Errorf("invoice %s has no permanent line-item snapshot", payload.InvoiceID)
	}
	// A finalized invoice is charged in its presentment currency; the EUR
	// total it converts is stated next to it.
	amount, currency, invoiceFX := header.Amount, header.Currency, EmailFX{}
	if header.PresentmentAmountCents.Valid && header.PresentmentCurrency != "" {
		amount = float64(header.PresentmentAmountCents.Int64) / 100
		currency = header.PresentmentCurrency
		invoiceFX = NewEmailFX(currency, int64(math.Round(header.Amount*100)), header.PresentmentUnitsPerEur, header.PresentmentReferenceDate)
	}
	if header.NetEurCents.Valid && header.VatEurCents.Valid && header.GrossEurCents.Valid {
		var groups []struct {
			Wording string `json:"wording"`
		}
		if err = json.Unmarshal(header.TaxSummary, &groups); err != nil {
			return []string{"smtp"}, fmt.Errorf("invalid retained invoice tax summary: %w", err)
		}
		words := []string{}
		for _, group := range groups {
			if group.Wording != "" {
				words = append(words, group.Wording)
			}
		}
		invoiceFX.Tax = &EmailTaxTotals{Net: fmt.Sprintf("%d.%02d", header.NetEurCents.Int64/100, header.NetEurCents.Int64%100), VAT: fmt.Sprintf("%d.%02d", header.VatEurCents.Int64/100, header.VatEurCents.Int64%100), Gross: fmt.Sprintf("%d.%02d", header.GrossEurCents.Int64/100, header.GrossEurCents.Int64%100), Wording: strings.Join(words, "; ")}
	}
	if err := send(payload.Recipient, payload.InvoiceID, amount, header.MeteredAmount,
		header.GrossMeteredAmount, currency, header.DueDate, lineItems, invoiceFX); err != nil {
		return []string{"smtp"}, err
	}
	return nil, nil
}

func (d *invoiceEmailDispatcher) dispatchPrepaidStatement(ctx context.Context, payload invoiceEmailPayload) ([]string, error) {
	row, err := purserdb.New(d.jobs.db).GetPrepaidStatement(ctx, purserdb.GetPrepaidStatementParams{
		InvoiceID: payload.InvoiceID, TenantID: payload.TenantID,
	})
	if err != nil {
		return []string{"smtp"}, fmt.Errorf("load prepaid statement for email: %w", err)
	}
	var usageDetails struct {
		Statement PrepaidStatementDetails `json:"statement"`
	}
	if err = json.Unmarshal(row.UsageDetails, &usageDetails); err != nil {
		return []string{"smtp"}, fmt.Errorf("decode prepaid statement %s: %w", payload.InvoiceID, err)
	}
	lineItems, err := d.jobs.loadEmailLineItems(ctx, payload.InvoiceID, payload.TenantID)
	if err != nil {
		return []string{"smtp"}, err
	}
	send := d.sendStatement
	if send == nil {
		if d.jobs.emailService == nil || !d.jobs.emailService.IsConfigured() {
			return []string{"smtp"}, errors.New("invoice email SMTP is not configured")
		}
		send = func(recipient string, statement EmailPrepaidStatement, lineItems []EmailInvoiceLineItem) error {
			return d.jobs.emailService.SendPrepaidStatementEmail(recipient, "", statement, lineItems)
		}
	}
	statement := NewEmailPrepaidStatement(payload.InvoiceID, row.InvoiceNumber, row.PeriodStart.Time, row.PeriodEnd.Time, usageDetails.Statement)
	if err := send(payload.Recipient, statement, lineItems); err != nil {
		return []string{"smtp"}, err
	}
	return nil, nil
}

func (d *invoiceEmailDispatcher) dispatchOverdueReminder(ctx context.Context, payload invoiceEmailPayload) ([]string, error) {
	reminder, err := purserdb.New(d.jobs.db).GetOverdueInvoiceReminder(ctx, purserdb.GetOverdueInvoiceReminderParams{
		InvoiceID: payload.InvoiceID,
		TenantID:  payload.TenantID,
	})
	if err != nil {
		return []string{"smtp"}, fmt.Errorf("load overdue invoice for reminder: %w", err)
	}
	if reminder.AmountDueCents <= 0 || (reminder.Status != "pending" && reminder.Status != "overdue") || !reminder.DueDate.Before(time.Now()) {
		return nil, nil
	}
	daysPastDue := int(time.Since(reminder.DueDate).Hours() / 24)
	if daysPastDue < payload.ReminderStage || payload.ReminderStage != int(reminder.LatestReminderStage) {
		return nil, nil
	}
	send := d.sendReminder
	if send == nil {
		if d.jobs.emailService == nil || !d.jobs.emailService.IsConfigured() {
			return []string{"smtp"}, errors.New("invoice email SMTP is not configured")
		}
		send = func(recipient, invoiceID string, amount float64, currency string, daysPastDue int, fx EmailFX) error {
			return d.jobs.emailService.SendOverdueReminderEmail(recipient, "", invoiceID, amount, currency, daysPastDue, fx)
		}
	}
	reminderFX := NewEmailFX(reminder.Currency, reminder.EurAmountCents, reminder.PresentmentUnitsPerEur, reminder.PresentmentReferenceDate)
	if err := send(payload.Recipient, payload.InvoiceID, float64(reminder.AmountDueCents)/100, reminder.Currency, daysPastDue, reminderFX); err != nil {
		return []string{"smtp"}, err
	}
	return nil, nil
}

// Every Purser replica drains the invoice email outbox. A claimed batch is sent
// one email at a time, and each send can take up to a minute (SMTP dial plus
// session deadline, pkg/email) before its settlement. The store renews the
// leases of the batch while it is sent, so another replica re-claims a row
// only from a replica that stopped renewing, within a lease of its last
// renewal; the worker stops sending once it cannot prove its lease.
const (
	invoiceEmailOutboxBatchSize     = 10
	invoiceEmailOutboxSettleTimeout = 30 * time.Second
	invoiceEmailOutboxLease         = time.Minute
)

func invoiceEmailOutboxConfig() outbox.Config {
	return outbox.Config{
		BaseBackoff:        time.Minute,
		MaxBackoff:         6 * time.Hour,
		BatchSize:          invoiceEmailOutboxBatchSize,
		PollPeriod:         30 * time.Second,
		Lease:              invoiceEmailOutboxLease,
		SettleTimeout:      invoiceEmailOutboxSettleTimeout,
		AlertAfterAttempts: 5,
	}
}

func (jm *JobManager) runInvoiceEmailOutbox(ctx context.Context) {
	worker := &outbox.Worker[invoiceEmailPayload]{
		Config:     invoiceEmailOutboxConfig(),
		Store:      &invoiceEmailOutboxStore{db: jm.db},
		Dispatcher: &invoiceEmailDispatcher{jobs: jm},
		Logger:     jm.logger,
		AlertLabel: "invoice email outbox",
	}
	worker.Run(ctx)
}
