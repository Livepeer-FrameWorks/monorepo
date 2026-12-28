package grpc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"frameworks/api_control/internal/database/commodoredb"
	emailpkg "github.com/Livepeer-FrameWorks/monorepo/pkg/email"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Mail whose recipient is decided by the outbox worker, so the request that
// asked for it answers alike whether or not an address has an account.
const (
	accountEmailPurposePasswordReset      = "password_reset"
	accountEmailPurposeVerificationResend = "verification_resend"
	accountEmailPurposeAddressInUse       = "address_in_use"
	accountEmailPurposeEmailLink          = "email_link"

	recoveryMailCooldown = 5 * time.Minute
	addressInUseCooldown = time.Hour
	passwordResetWindow  = time.Hour
	// maxAddressLength is the longest address SMTP carries (RFC 5321).
	maxAddressLength = 254

	addressUsedToRegister = "register"
	addressUsedToLink     = "link_email"
)

// addressRequestOwner is the tenant of outbox rows keyed by an address.
var addressRequestOwner = uuid.Nil.String()

var addressRequestNamespace = uuid.MustParse("0b0f6b0c-6a0e-5b52-9b0c-3f0e6f1c7a11")

type accountMailRequest struct {
	Email  string    `json:"email,omitempty"`
	Source string    `json:"source,omitempty"`
	At     time.Time `json:"at"`
}

// requestAddressMail queues mail for whoever owns the typed address. It never
// looks the address up: the caller runs the same statement for every address.
func (s *CommodoreServer) requestAddressMail(ctx context.Context, purpose, email string) error {
	if len(email) > maxAddressLength || strings.ContainsRune(email, 0) {
		return nil // no account can have it
	}
	key, err := normalizeEmail(email)
	if err != nil {
		key = strings.ToLower(email)
	}
	requestID := uuid.NewSHA1(addressRequestNamespace, []byte(key)).String()
	err = requestAccountMail(ctx, s.dbFor(ctx), requestID, addressRequestOwner,
		purpose, accountMailRequest{Email: email}, recoveryMailCooldown)
	if err != nil {
		s.logger.WithError(err).WithField("purpose", purpose).Error("Could not queue account mail")
		return status.Error(codes.Internal, "could not queue the email")
	}
	s.kickAccountEmail(requestID, addressRequestOwner, purpose)
	return nil
}

// requestAccountMail queues one mail, unless the same one was requested within
// the cooldown.
func requestAccountMail(ctx context.Context, exec outboxExecutor, userID, tenantID, purpose string, request accountMailRequest, cooldown time.Duration) error {
	request.At = time.Now().UTC()
	payload, err := json.Marshal(request)
	if err != nil {
		return err
	}
	if _, err = commodoredb.New(exec).RequestAccountEmail(ctx, commodoredb.RequestAccountEmailParams{
		UserID: userID, TenantID: tenantID, Purpose: purpose, Payload: payload, CooldownMs: cooldown.Milliseconds(),
	}); err != nil {
		return fmt.Errorf("queue %s email: %w", purpose, err)
	}
	return nil
}

func (s *CommodoreServer) deliverRequestedAccountMail(ctx context.Context, row accountEmailOutboxRow) error {
	var request accountMailRequest
	if err := json.Unmarshal(row.payload, &request); err != nil {
		return fmt.Errorf("decode %s request: %w", row.purpose, err)
	}
	window := accountEmailOutboxWindow
	if row.purpose == accountEmailPurposePasswordReset {
		window = passwordResetWindow
	}
	if time.Since(request.At) > window {
		s.logger.WithFields(logging.Fields{"purpose": row.purpose, "attempts": row.attempts}).
			Warn("Dropped an account email that could not be delivered in time")
		return nil
	}
	switch row.purpose {
	case accountEmailPurposePasswordReset:
		return s.deliverPasswordReset(ctx, request.Email)
	case accountEmailPurposeVerificationResend:
		_, err := s.requeueVerification(ctx, request.Email)
		return err
	case accountEmailPurposeAddressInUse:
		return s.deliverAddressInUse(ctx, row, request.Source)
	case accountEmailPurposeEmailLink:
		return s.deliverEmailLink(ctx, row)
	}
	return fmt.Errorf("unsupported account email purpose %q", row.purpose)
}

// deliverPasswordReset mails a fresh link on every attempt, so only the most
// recent mail works and its hour starts when it is sent.
func (s *CommodoreServer) deliverPasswordReset(ctx context.Context, address string) error {
	queries := commodoredb.New(s.dbFor(ctx))
	user, err := findByStoredEmail(address, func(stored sql.NullString) (commodoredb.GetVerificationResendUserRow, error) {
		return queries.GetVerificationResendUser(ctx, stored)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find account: %w", err)
	}
	recipient, err := queries.GetAccountEmailRecipient(ctx, commodoredb.GetAccountEmailRecipientParams{UserID: user.ID, TenantID: user.TenantID})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load recipient: %w", err)
	}
	token, err := generateSecureToken(32)
	if err != nil {
		return fmt.Errorf("generate reset token: %w", err)
	}
	if err = queries.SetPasswordResetToken(ctx, commodoredb.SetPasswordResetTokenParams{
		ResetToken:        sql.NullString{String: s.hashTokenWithSecret(token), Valid: true},
		ResetTokenExpires: sql.NullTime{Time: time.Now().Add(passwordResetWindow), Valid: true},
		ID:                user.ID,
		TenantID:          user.TenantID,
	}); err != nil {
		return fmt.Errorf("store reset token: %w", err)
	}
	if err = s.sendAccountMail(ctx, recipient.Email, func(settings RuntimeSettings, baseURL string) (emailpkg.Message, error) {
		return settings.renderPasswordResetEmail(baseURL, token)
	}); err != nil {
		return fmt.Errorf("send password reset email: %w", err)
	}
	s.logger.WithField("user_id", user.ID).Info("Password reset email sent")
	return nil
}

// requeueVerification queues a new verification mail for an unverified account
// whose last link is older than the cooldown, and reports whether it did.
func (s *CommodoreServer) requeueVerification(ctx context.Context, address string) (bool, error) {
	queries := commodoredb.New(s.dbFor(ctx))
	user, err := findByStoredEmail(address, func(stored sql.NullString) (commodoredb.GetVerificationResendUserRow, error) {
		return queries.GetVerificationResendUser(ctx, stored)
	})
	if errors.Is(err, sql.ErrNoRows) || err == nil && user.Verified {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find account: %w", err)
	}
	// The stamped hash only opens the new window; the outbox mints the token
	// that is emailed.
	placeholder, err := generateSecureToken(32)
	if err != nil {
		return false, fmt.Errorf("generate verification token: %w", err)
	}
	var updated int64
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		updated, txErr = commodoredb.New(tx).UpdateVerificationTokenIfAllowed(ctx, commodoredb.UpdateVerificationTokenIfAllowedParams{
			VerificationToken: sql.NullString{String: hashToken(placeholder), Valid: true},
			TokenExpiresAt:    sql.NullTime{Time: time.Now().Add(accountEmailOutboxWindow), Valid: true},
			ID:                user.ID,
			CooldownCutoff:    sql.NullTime{Time: time.Now().Add(accountEmailOutboxWindow - recoveryMailCooldown), Valid: true},
		})
		if txErr != nil || updated == 0 {
			return txErr
		}
		return enqueueAccountEmailTx(ctx, tx, user.ID, user.TenantID, accountEmailPurposeVerification)
	})
	if err != nil {
		return false, fmt.Errorf("queue verification email: %w", err)
	}
	if updated > 0 {
		s.logger.WithField("user_id", user.ID).Info("Verification email queued for resend")
		s.kickAccountEmail(user.ID, user.TenantID, accountEmailPurposeVerification)
	}
	return updated > 0, nil
}

// deliverAddressInUse tells the owner of an address that someone tried to use
// it again. An owner who never verified also gets a new verification link, and
// only that link's mail when the last one is recent.
func (s *CommodoreServer) deliverAddressInUse(ctx context.Context, row accountEmailOutboxRow, source string) error {
	recipient, err := commodoredb.New(s.dbFor(ctx)).GetAccountEmailRecipient(ctx, commodoredb.GetAccountEmailRecipientParams{UserID: row.userID, TenantID: row.tenantID})
	if errors.Is(err, sql.ErrNoRows) || err == nil && strings.TrimSpace(recipient.Email) == "" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load recipient: %w", err)
	}
	if !recipient.Verified {
		if queued, queueErr := s.requeueVerification(ctx, recipient.Email); queueErr != nil || !queued {
			return queueErr
		}
	}
	if err = s.sendAccountMail(ctx, recipient.Email, func(settings RuntimeSettings, baseURL string) (emailpkg.Message, error) {
		return settings.renderAddressInUseEmail(baseURL, source, recipient.Verified)
	}); err != nil {
		return fmt.Errorf("send address in use email: %w", err)
	}
	return nil
}

// sendAccountMail renders one message against the web application's address and
// sends it. Without an SMTP server the message is skipped.
func (s *CommodoreServer) sendAccountMail(ctx context.Context, to string, render func(RuntimeSettings, string) (emailpkg.Message, error)) error {
	settings := s.settings()
	if s.securityEmailSendFn == nil && settings.SMTPHost == "" {
		s.logger.Warn("SMTP not configured, skipping account email")
		return nil
	}
	baseURL, err := validatedAccountEmailBaseURL(settings.Branding.WebAppURL, settings.Development)
	if err != nil {
		return err
	}
	message, err := render(settings, baseURL)
	if err != nil {
		return err
	}
	message.To = to
	if s.securityEmailSendFn != nil {
		return s.securityEmailSendFn(ctx, message)
	}
	return settings.sendMailContext(ctx, message)
}
