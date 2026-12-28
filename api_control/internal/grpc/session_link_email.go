package grpc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	fwdb "github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	emailpkg "github.com/Livepeer-FrameWorks/monorepo/pkg/email"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/hostname"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/internalv1"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// emailLinksPerDay bounds how many addresses one account can have mailed.
const emailLinksPerDay = 5

// errEmailLinkRefused ends the confirmation of a link that can no longer be
// used. The reason is only logged.
var errEmailLinkRefused = errors.New("email link refused")

// LinkEmail records the address and password a wallet account wants to sign in
// with and has a confirmation mailed to that address. The account changes when
// the mailed link is opened (confirmEmailLink). Whether the address belongs to
// another account is found out by the outbox worker, not answered here.
func (s *CommodoreServer) LinkEmail(ctx context.Context, req *commodorepb.LinkEmailRequest) (*commodorepb.LinkEmailResponse, error) {
	userID, tenantID, err := sessionOwner(ctx)
	if err != nil {
		return nil, err
	}
	currentID := ctxkeys.GetSessionID(ctx)
	if _, idErr := uuid.Parse(currentID); idErr != nil {
		return nil, status.Error(codes.FailedPrecondition, "renew this session before linking email")
	}
	password := req.GetPassword()
	if strings.TrimSpace(req.GetEmail()) == "" || len(password) < 8 || len(password) > 72 {
		return nil, status.Error(codes.InvalidArgument, "email and password of 8 to 72 bytes required")
	}
	email, err := normalizeEmail(req.GetEmail())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "enter a valid email address")
	}
	if s.isDisposableEmail(ctx, email) {
		return nil, status.Error(codes.InvalidArgument, "disposable email addresses are not accepted")
	}
	if blockedErr := s.refuseBlockedSignupEmail(ctx, email); blockedErr != nil {
		return nil, blockedErr
	}
	passwordHash, err := auth.HashPassword(password)
	if err != nil {
		return nil, status.Error(codes.Internal, "could not hash password")
	}
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		queries := commodoredb.New(tx)
		if _, txErr := queries.LockAuthSessionUser(ctx, commodoredb.LockAuthSessionUserParams{TenantID: tenantID, ID: userID}); txErr != nil {
			return txErr
		}
		current, txErr := queries.LockAuthSession(ctx, commodoredb.LockAuthSessionParams{TenantID: tenantID, UserID: userID, ID: currentID})
		if errors.Is(txErr, sql.ErrNoRows) || txErr == nil && (current.RevokedAt.Valid || !sessionDeadline(current).After(time.Now())) {
			return status.Error(codes.Unauthenticated, "current session expired or revoked")
		}
		if txErr != nil {
			return txErr
		}
		state, txErr := queries.GetUserSessionState(ctx, commodoredb.GetUserSessionStateParams{ID: userID, TenantID: tenantID})
		if txErr != nil {
			return txErr
		}
		if !state.IsActive {
			return status.Error(codes.Unauthenticated, "current session expired or revoked")
		}
		existing, txErr := queries.GetUserEmail(ctx, commodoredb.GetUserEmailParams{ID: userID, TenantID: tenantID})
		if txErr != nil {
			return txErr
		}
		if existing.Valid && existing.String != "" {
			return status.Error(codes.AlreadyExists, "email already linked to your account")
		}
		saved, txErr := queries.SaveEmailLinkRequest(ctx, commodoredb.SaveEmailLinkRequestParams{
			UserID: userID, TenantID: tenantID, SessionID: currentID, Email: email, PasswordHash: passwordHash, DailyLimit: emailLinksPerDay,
		})
		if txErr != nil {
			return txErr
		}
		if saved == 0 {
			return status.Error(codes.ResourceExhausted, "too many email link requests; try again tomorrow")
		}
		return requestAccountMail(ctx, tx, userID, tenantID, accountEmailPurposeEmailLink, accountMailRequest{}, 0)
	})
	if err != nil {
		return nil, sessionIssueError(err)
	}
	s.kickAccountEmail(userID, tenantID, accountEmailPurposeEmailLink)
	return &commodorepb.LinkEmailResponse{
		Success:          true,
		Message:          "Check your inbox. You can sign in with this address once you open the link in the email.",
		VerificationSent: true,
	}, nil
}

// deliverEmailLink mails the confirmation of a pending link request, or tells
// the owner of the address that someone else tried to use it.
func (s *CommodoreServer) deliverEmailLink(ctx context.Context, row accountEmailOutboxRow) error {
	queries := commodoredb.New(s.dbFor(ctx))
	email, err := queries.GetEmailLinkRequestAddress(ctx, commodoredb.GetEmailLinkRequestAddressParams{UserID: row.userID, TenantID: row.tenantID})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load email link request: %w", err)
	}
	owner, err := queries.FindOtherUserIDByEmail(ctx, commodoredb.FindOtherUserIDByEmailParams{Spellings: hostname.AddressVariants(email), ID: row.userID})
	if err == nil {
		if err = requestAccountMail(ctx, s.dbFor(ctx), owner.ID, owner.TenantID, accountEmailPurposeAddressInUse,
			accountMailRequest{Source: addressUsedToLink}, addressInUseCooldown); err != nil {
			return err
		}
		s.kickAccountEmail(owner.ID, owner.TenantID, accountEmailPurposeAddressInUse)
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("find owner of the address: %w", err)
	}
	token, err := generateSecureToken(32)
	if err != nil {
		return fmt.Errorf("generate confirmation token: %w", err)
	}
	updated, err := queries.SetEmailLinkRequestToken(ctx, commodoredb.SetEmailLinkRequestTokenParams{
		TokenHash: hashToken(token), UserID: row.userID, TenantID: row.tenantID, Email: email,
	})
	if err != nil {
		return fmt.Errorf("store confirmation token: %w", err)
	}
	if updated == 0 {
		return nil
	}
	if err = s.sendAccountMail(ctx, email, func(settings RuntimeSettings, baseURL string) (emailpkg.Message, error) {
		return settings.renderEmailLinkEmail(baseURL, token)
	}); err != nil {
		return fmt.Errorf("send email link confirmation: %w", err)
	}
	return nil
}

// confirmEmailLink completes the link request a mailed token belongs to: the
// address and password become the account's, and its other sessions end. A
// token of no request is answered by verifyEmailTokenNotPending.
func (s *CommodoreServer) confirmEmailLink(ctx context.Context, queries *commodoredb.Queries, tokenHash string) (*commodorepb.VerifyEmailResponse, error) {
	request, err := queries.FindEmailLinkRequest(ctx, tokenHash)
	if errors.Is(err, sql.ErrNoRows) {
		return s.verifyEmailTokenNotPending(ctx, queries, tokenHash)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if err = s.ensureFreeAccountForVerification(ctx, request.TenantID); err != nil {
		return nil, err
	}
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		return s.applyEmailLinkTx(ctx, tx, request.UserID, request.TenantID, tokenHash)
	})
	if errors.Is(err, errEmailLinkRefused) || fwdb.SQLState(err) == "23505" {
		s.logger.WithError(err).WithField("user_id", request.UserID).Warn("Email link confirmation refused")
		// A concurrent click on the same link may have completed it.
		return s.verifyEmailTokenNotPending(ctx, queries, tokenHash)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to link email: %v", err)
	}
	return &commodorepb.VerifyEmailResponse{Success: true, Message: "email verified successfully"}, nil
}

func (s *CommodoreServer) applyEmailLinkTx(ctx context.Context, tx *sql.Tx, userID, tenantID, tokenHash string) error {
	refused := func(reason string) error { return fmt.Errorf("%w: %s", errEmailLinkRefused, reason) }
	queries := commodoredb.New(tx)
	if _, err := queries.LockAuthSessionUser(ctx, commodoredb.LockAuthSessionUserParams{TenantID: tenantID, ID: userID}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return refused("account is gone")
		}
		return err
	}
	request, err := queries.TakeEmailLinkRequest(ctx, commodoredb.TakeEmailLinkRequestParams{UserID: userID, TenantID: tenantID, TokenHash: tokenHash})
	if errors.Is(err, sql.ErrNoRows) {
		return refused("request was completed or replaced")
	}
	if err != nil {
		return err
	}
	state, err := queries.GetUserSessionState(ctx, commodoredb.GetUserSessionStateParams{ID: userID, TenantID: tenantID})
	if err != nil {
		return err
	}
	if !state.IsActive {
		return refused("account is not active")
	}
	// Signing out or letting the session expire keeps the request. A session the
	// owner or an operator ended takes what was started from it along.
	session, err := queries.LockAuthSession(ctx, commodoredb.LockAuthSessionParams{TenantID: tenantID, UserID: userID, ID: request.SessionID})
	if errors.Is(err, sql.ErrNoRows) {
		return refused("requesting session is gone")
	}
	if err != nil {
		return err
	}
	if session.RevokedAt.Valid && session.RevokeReason.String != "logout" && session.RevokeReason.String != "expired" {
		return refused("requesting session was revoked")
	}
	_, err = queries.FindOtherUserIDByEmail(ctx, commodoredb.FindOtherUserIDByEmailParams{Spellings: hostname.AddressVariants(request.Email), ID: userID})
	if err == nil {
		return refused("address belongs to another account")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	linked, err := queries.ConfirmUserEmail(ctx, commodoredb.ConfirmUserEmailParams{
		Email: request.Email, PasswordHash: request.PasswordHash, VerificationToken: tokenHash, ID: userID, TenantID: tenantID,
	})
	if err != nil {
		return err
	}
	if linked == 0 {
		return refused("account already has an address")
	}
	rows, err := queries.RevokeOtherAuthSessions(ctx, commodoredb.RevokeOtherAuthSessionsParams{
		TenantID: tenantID, UserID: userID, ID: request.SessionID, RevokeReason: sql.NullString{String: "password_change", Valid: true},
	})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err = s.finishAuthSessionRevocationTx(ctx, tx, row, internalv1.SessionRevocationReason_SESSION_REVOCATION_REASON_PASSWORD_CHANGE); err != nil {
			return err
		}
	}
	if err = lockUserRefreshTokensTx(ctx, tx, userID, tenantID); err != nil {
		return err
	}
	if err = queries.DeleteOtherLegacyRefreshTokens(ctx, commodoredb.DeleteOtherLegacyRefreshTokensParams{
		TenantID: tenantID, UserID: userID, SessionID: sql.NullString{String: request.SessionID, Valid: true},
	}); err != nil {
		return err
	}
	return s.enqueueAuthEventTx(ctx, tx, "auth_password_changed", userID, tenantID, "wallet", "")
}
