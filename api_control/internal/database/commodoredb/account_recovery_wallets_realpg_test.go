//go:build schema_verify

package commodoredb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestAccountRecoveryWalletRepository_RealPG(t *testing.T) {
	db := startCommodoreQueryCatalogRealPG(t)
	q := New(db)
	ctx := context.Background()
	const (
		tenantID      = "10000000-0000-4000-8000-000000000061"
		otherTenantID = "10000000-0000-4000-8000-000000000062"
		userID        = "20000000-0000-4000-8000-000000000061"
		walletUserID  = "20000000-0000-4000-8000-000000000062"
	)
	verificationHash := "verification-hash"
	if err := q.InsertRegisteredUser(ctx, InsertRegisteredUserParams{
		ID: userID, TenantID: tenantID,
		Email:             sql.NullString{String: "recover@example.com", Valid: true},
		PasswordHash:      sql.NullString{String: "old-password", Valid: true},
		FirstName:         sql.NullString{String: "Before", Valid: true},
		LastName:          sql.NullString{String: "Recovery", Valid: true},
		Role:              "owner",
		Permissions:       []string{"streams:read"},
		VerificationToken: sql.NullString{String: verificationHash, Valid: true},
		TokenExpiresAt:    sql.NullTime{Time: time.Now().Add(time.Hour), Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	verification, err := q.GetVerificationUser(ctx, sql.NullString{String: verificationHash, Valid: true})
	if err != nil || verification.ID != userID || verification.TenantID != tenantID {
		t.Fatalf("verification lookup=%#v err=%v", verification, err)
	}
	verifiedRows, err := q.VerifyUserEmail(ctx, VerifyUserEmailParams{
		ID:                userID,
		TenantID:          otherTenantID,
		VerificationToken: sql.NullString{String: verificationHash, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if verifiedRows != 0 {
		t.Fatal("cross-tenant verification updated the user")
	}
	verifiedRows, err = q.VerifyUserEmail(ctx, VerifyUserEmailParams{
		ID:                userID,
		TenantID:          tenantID,
		VerificationToken: sql.NullString{String: "rotated-verification-hash", Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if verifiedRows != 0 {
		t.Fatal("stale verification token updated the user")
	}
	resend, err := q.GetVerificationResendUser(ctx, sql.NullString{String: "recover@example.com", Valid: true})
	if err != nil || resend.Verified {
		t.Fatalf("cross-tenant verification changed user: %#v err=%v", resend, err)
	}
	verifiedRows, err = q.VerifyUserEmail(ctx, VerifyUserEmailParams{
		ID:                userID,
		TenantID:          tenantID,
		VerificationToken: sql.NullString{String: verificationHash, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if verifiedRows != 1 {
		t.Fatalf("verified rows = %d, want 1", verifiedRows)
	}
	resend, err = q.GetVerificationResendUser(ctx, sql.NullString{String: "recover@example.com", Valid: true})
	if err != nil || !resend.Verified || resend.TokenExpiresAt.Valid {
		t.Fatalf("verified user=%#v err=%v", resend, err)
	}
	// The used link no longer verifies, but reads as already verified; any
	// other token does not.
	if _, err := q.GetVerificationUser(ctx, sql.NullString{String: verificationHash, Valid: true}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("used verification token still matched a pending user: %v", err)
	}
	if used, err := q.IsVerificationTokenOfVerifiedUser(ctx, verificationHash); err != nil || !used {
		t.Fatalf("used verification token of a verified user = %v, %v; want true", used, err)
	}
	if used, err := q.IsVerificationTokenOfVerifiedUser(ctx, "rotated-verification-hash"); err != nil || used {
		t.Fatalf("unknown verification token = %v, %v; want false", used, err)
	}

	newVerificationHash := "new-verification-hash"
	updated, err := q.UpdateVerificationTokenIfAllowed(ctx, UpdateVerificationTokenIfAllowedParams{
		VerificationToken: sql.NullString{String: newVerificationHash, Valid: true},
		TokenExpiresAt:    sql.NullTime{Time: time.Now().Add(time.Hour), Valid: true},
		ID:                userID,
		CooldownCutoff:    sql.NullTime{Time: time.Now(), Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated != 0 {
		t.Fatal("verified user accepted a replacement verification token")
	}
	resetHash := "reset-hash"
	if err := q.SetPasswordResetToken(ctx, SetPasswordResetTokenParams{
		ResetToken: sql.NullString{String: resetHash, Valid: true},
		ResetTokenExpires: sql.NullTime{
			Time: time.Now().Add(time.Hour), Valid: true,
		},
		ID: userID,
	}); err != nil {
		t.Fatal(err)
	}
	if found, err := q.FindUserByResetToken(ctx, sql.NullString{String: resetHash, Valid: true}); err != nil || found != userID {
		t.Fatalf("reset lookup=%q err=%v", found, err)
	}
	resetTenant, err := q.ResetUserPassword(ctx, ResetUserPasswordParams{
		PasswordHash: sql.NullString{String: "new-password", Valid: true},
		ID:           userID,
		ResetToken:   sql.NullString{String: resetHash, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resetTenant != tenantID {
		t.Fatalf("reset returned tenant %q, want %q", resetTenant, tenantID)
	}
	if _, err = q.ResetUserPassword(ctx, ResetUserPasswordParams{
		PasswordHash: sql.NullString{String: "second-password", Valid: true},
		ID:           userID,
		ResetToken:   sql.NullString{String: resetHash, Valid: true},
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("consumed reset token changed the password a second time (err=%v)", err)
	}
	if _, err := q.FindUserByResetToken(ctx, sql.NullString{String: resetHash, Valid: true}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("consumed reset token err=%v", err)
	}

	state, err := q.GetUserSessionState(ctx, GetUserSessionStateParams{ID: userID, TenantID: tenantID})
	if err != nil || state.SessionsRevokedAt.Valid {
		t.Fatalf("session state before revocation = %+v, err=%v; want never revoked", state, err)
	}
	revokedAt, err := q.RevokeUserSessions(ctx, RevokeUserSessionsParams{ID: userID, TenantID: tenantID})
	if err != nil || !revokedAt.Valid {
		t.Fatalf("revoke sessions = %+v, err=%v", revokedAt, err)
	}
	state, err = q.GetUserSessionState(ctx, GetUserSessionStateParams{ID: userID, TenantID: tenantID})
	if err != nil || !state.SessionsRevokedAt.Valid || !state.SessionsRevokedAt.Time.Equal(revokedAt.Time) {
		t.Fatalf("session state after revocation = %+v, err=%v; want revoked at %s", state, err, revokedAt.Time)
	}
	if _, err := q.RevokeUserSessions(ctx, RevokeUserSessionsParams{ID: userID, TenantID: otherTenantID}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("revoking the user's sessions in another tenant err=%v, want no rows", err)
	}

	if err := q.UpdateUserFirstName(ctx, UpdateUserFirstNameParams{
		FirstName: sql.NullString{String: "First", Valid: true}, ID: userID, TenantID: tenantID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := q.UpdateUserLastName(ctx, UpdateUserLastNameParams{
		LastName: sql.NullString{String: "Last", Valid: true}, ID: userID, TenantID: tenantID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := q.UpdateUserName(ctx, UpdateUserNameParams{
		FirstName: sql.NullString{String: "Both", Valid: true},
		LastName:  sql.NullString{String: "Names", Valid: true},
		ID:        userID, TenantID: tenantID,
	}); err != nil {
		t.Fatal(err)
	}
	newsletter, err := q.GetNewsletterUser(ctx, GetNewsletterUserParams{ID: userID, TenantID: tenantID})
	if err != nil || newsletter.FirstName.String != "Both" || newsletter.LastName.String != "Names" {
		t.Fatalf("newsletter user=%#v err=%v", newsletter, err)
	}

	messageHash := sha256.Sum256([]byte("wallet challenge"))
	if err := q.InsertWalletChallenge(ctx, InsertWalletChallengeParams{
		WalletAddress: "0xchallenge", ChainID: 1, MessageHash: messageHash[:], ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.ConsumeWalletChallenge(ctx, ConsumeWalletChallengeParams{
		WalletAddress: "0xchallenge", MessageHash: messageHash[:],
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.ConsumeWalletChallenge(ctx, ConsumeWalletChallengeParams{
		WalletAddress: "0xchallenge", MessageHash: messageHash[:],
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("wallet challenge replay err=%v", err)
	}

	if err := q.InsertWalletUser(ctx, InsertWalletUserParams{
		ID: walletUserID, TenantID: tenantID,
		FirstName: sql.NullString{String: "Wallet", Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	linked, err := q.InsertLinkedWallet(ctx, InsertLinkedWalletParams{
		TenantID: tenantID, UserID: walletUserID, WalletAddress: "0xlinked",
	})
	if err != nil || !linked.CreatedAt.Valid {
		t.Fatalf("linked wallet=%#v err=%v", linked, err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	txq := New(tx)
	hasPassword, err := txq.LockUserAuthenticationMethods(ctx, LockUserAuthenticationMethodsParams{
		ID: walletUserID, TenantID: tenantID,
	})
	if err != nil || !hasPassword.Valid || hasPassword.Bool {
		_ = tx.Rollback()
		t.Fatalf("wallet-only auth methods=%#v err=%v", hasPassword, err)
	}
	owned, err := txq.UserOwnsWallet(ctx, UserOwnsWalletParams{
		ID: linked.ID, UserID: walletUserID, TenantID: tenantID,
	})
	if err != nil || !owned {
		_ = tx.Rollback()
		t.Fatalf("wallet ownership=%v err=%v", owned, err)
	}
	count, err := txq.CountUserWallets(ctx, CountUserWalletsParams{UserID: walletUserID, TenantID: tenantID})
	if err != nil || count != 1 {
		_ = tx.Rollback()
		t.Fatalf("wallet count=%d err=%v", count, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	linkedEmailHash := "linked-email-verification-hash"
	if err := q.LinkUserEmail(ctx, LinkUserEmailParams{
		Email:             sql.NullString{String: "linked@example.com", Valid: true},
		PasswordHash:      sql.NullString{String: "linked-password", Valid: true},
		VerificationToken: sql.NullString{String: linkedEmailHash, Valid: true},
		TokenExpiresAt:    sql.NullTime{Time: time.Now().Add(time.Hour), Valid: true},
		ID:                walletUserID,
		TenantID:          tenantID,
	}); err != nil {
		t.Fatal(err)
	}
	if found, err := q.GetVerificationUser(ctx, sql.NullString{String: linkedEmailHash, Valid: true}); err != nil || found.ID != walletUserID {
		t.Fatalf("linked-email verification lookup=%#v err=%v", found, err)
	}
	if _, err := q.FindOtherUserIDByEmail(ctx, FindOtherUserIDByEmailParams{
		Email: sql.NullString{String: "linked@example.com", Valid: true}, ID: userID,
	}); err != nil {
		t.Fatalf("other-user email lookup: %v", err)
	}
	if _, err := q.DeleteUserWallet(ctx, DeleteUserWalletParams{
		ID: linked.ID, UserID: walletUserID, TenantID: otherTenantID,
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("cross-tenant wallet delete err=%v", err)
	}
	if _, err := q.DeleteUserWallet(ctx, DeleteUserWalletParams{
		ID: linked.ID, UserID: walletUserID, TenantID: tenantID,
	}); err != nil {
		t.Fatal(err)
	}
}
