package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLinkEmailRequiresInteractiveNamedSession(t *testing.T) {
	for _, tc := range []struct {
		name, kind, sid, password string
		want                      codes.Code
	}{
		{"wallet bearer", "wallet", authSessionTestID, "new-password", codes.PermissionDenied},
		{"service", "service", authSessionTestID, "new-password", codes.PermissionDenied},
		{"API token", "api_token", authSessionTestID, "new-password", codes.PermissionDenied},
		{"legacy session", "jwt", "", "new-password", codes.FailedPrecondition},
		{"bcrypt limit", "jwt", authSessionTestID, strings.Repeat("x", 73), codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, mock, done := newMockServer(t)
			defer done()
			ctx := context.WithValue(sessionContext(tc.sid), ctxkeys.KeyAuthType, tc.kind)
			_, err := s.LinkEmail(ctx, &commodorepb.LinkEmailRequest{Email: "linked@example.test", Password: tc.password})
			if status.Code(err) != tc.want {
				t.Fatalf("LinkEmail returned %v, want %s", err, tc.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// expectLinkEmailSession expects the checks of LinkEmail on the caller itself.
func expectLinkEmailSession(mock sqlmock.Sqlmock, ownEmail any) {
	expectEmailNotBlocked(mock)
	mock.ExpectBegin()
	expectSessionUserLock(mock)
	mock.ExpectQuery(`FROM commodore.auth_sessions\s+WHERE tenant_id = \$1 AND user_id = \$2 AND id = \$3 FOR UPDATE`).
		WithArgs(testTenantID, sessionTestUserID, authSessionTestID).
		WillReturnRows(sqlmock.NewRows(authSessionColumns).AddRow(sessionValues(authSessionTestID, nil)...))
	mock.ExpectQuery(`GetUserSessionState`).WithArgs(sessionTestUserID, testTenantID).
		WillReturnRows(sqlmock.NewRows([]string{"is_active", "sessions_revoked_at"}).AddRow(true, nil))
	mock.ExpectQuery(`GetUserEmail`).WithArgs(sessionTestUserID, testTenantID).
		WillReturnRows(sqlmock.NewRows([]string{"email"}).AddRow(ownEmail))
}

// LinkEmail stores a request and queues its mail together. It neither looks the
// address up nor changes the account.
func TestLinkEmailQueuesAConfirmationWithoutLookingUpTheAddress(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ownEmail any
		saved    int64
		mailErr  error
		want     codes.Code
	}{
		{"queued", nil, 1, nil, codes.OK},
		{"mail not stored", nil, 1, errors.New("email persistence failed"), codes.Unavailable},
		{"daily limit", nil, 0, nil, codes.ResourceExhausted},
		{"own address linked", "own@example.test", 0, nil, codes.AlreadyExists},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, mock, done := newMockServer(t)
			defer done()
			kicked := false
			s.accountEmailKickFn = func() { kicked = true }
			expectLinkEmailSession(mock, tc.ownEmail)
			if tc.ownEmail == nil {
				mock.ExpectExec("INSERT INTO commodore.email_link_requests").
					WithArgs(sessionTestUserID, testTenantID, authSessionTestID, "linked@example.test", sqlmock.AnyArg(), emailLinksPerDay).
					WillReturnResult(sqlmock.NewResult(0, tc.saved))
				if tc.saved > 0 {
					queue := mock.ExpectExec("INSERT INTO commodore.account_email_outbox").
						WithArgs(sessionTestUserID, testTenantID, accountEmailPurposeEmailLink, sqlmock.AnyArg(), 0)
					if tc.mailErr != nil {
						queue.WillReturnError(tc.mailErr)
					} else {
						queue.WillReturnResult(sqlmock.NewResult(0, 1))
					}
				}
			}
			if tc.want == codes.OK {
				mock.ExpectCommit()
			} else {
				mock.ExpectRollback()
			}
			response, err := s.LinkEmail(sessionContext(authSessionTestID), &commodorepb.LinkEmailRequest{Email: "Linked@Example.Test", Password: "new-password"})
			if status.Code(err) != tc.want || kicked != (tc.want == codes.OK) {
				t.Fatalf("response=%v err=%v mailKick=%t, want %s", response, err, kicked, tc.want)
			}
			if tc.want == codes.OK && (!response.GetSuccess() || !response.GetVerificationSent()) {
				t.Fatalf("response = %v", response)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Opening the mailed link sets the address and password, ends the other
// sessions and removes the request in one transaction, or does nothing.
func TestConfirmedEmailLinkCommitsCredentialsAndRevocationTogether(t *testing.T) {
	const tokenHash = "token-hash"
	for _, tc := range []struct {
		name          string
		revoked       string
		taken, linked bool
		eventErr      error
		refused       bool
	}{
		{name: "confirmed"},
		{name: "after signing out", revoked: "logout"},
		{name: "session revoked by its owner", revoked: "user", refused: true},
		{name: "address taken meanwhile", taken: true, refused: true},
		{name: "account linked another address", linked: true, refused: true},
		{name: "revocation event", eventErr: errors.New("event persistence failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, mock, done := newMockServer(t)
			defer done()
			mock.ExpectBegin()
			expectSessionUserLock(mock)
			mock.ExpectQuery("DELETE FROM commodore.email_link_requests").WithArgs(sessionTestUserID, testTenantID, tokenHash).
				WillReturnRows(sqlmock.NewRows([]string{"session_id", "email", "password_hash"}).AddRow(authSessionTestID, "linked@example.test", "bcrypt-hash"))
			mock.ExpectQuery(`GetUserSessionState`).WillReturnRows(sqlmock.NewRows([]string{"is_active", "sessions_revoked_at"}).AddRow(true, nil))
			session := sessionValues(authSessionTestID, nil)
			if tc.revoked != "" {
				session = sessionValues(authSessionTestID, time.Now())
				session[15] = tc.revoked
			}
			mock.ExpectQuery(`FROM commodore.auth_sessions`).WithArgs(testTenantID, sessionTestUserID, authSessionTestID).
				WillReturnRows(sqlmock.NewRows(authSessionColumns).AddRow(session...))
			if tc.revoked != "user" {
				other := mock.ExpectQuery("FindOtherUserIDByEmail").WithArgs(listContaining{"linked@example.test"}, sessionTestUserID)
				if tc.taken {
					other.WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id"}).AddRow("owner", "owner-tenant"))
				} else {
					other.WillReturnError(sql.ErrNoRows)
					changed := int64(1)
					if tc.linked {
						changed = 0
					}
					mock.ExpectExec("ConfirmUserEmail").WithArgs("linked@example.test", "bcrypt-hash", tokenHash, sessionTestUserID, testTenantID).
						WillReturnResult(sqlmock.NewResult(0, changed))
				}
			}
			if !tc.refused {
				otherID := "50000000-0000-4000-8000-000000000082"
				mock.ExpectQuery(`UPDATE commodore.auth_sessions SET revoked_at = clock_timestamp\(\), revoke_reason = \$4`).
					WithArgs(testTenantID, sessionTestUserID, authSessionTestID, "password_change").
					WillReturnRows(sqlmock.NewRows(authSessionColumns).AddRow(sessionValues(otherID, time.Now())...))
				expectRefreshFamilyDeletion(mock, otherID)
				if tc.eventErr != nil {
					mock.ExpectExec(`INSERT INTO commodore.domain_event_outbox`).WillReturnError(tc.eventErr)
				} else {
					expectNamedSessionEvent(mock)
					mock.ExpectQuery(`SELECT id FROM commodore.refresh_tokens\s+WHERE tenant_id = \$1 AND user_id = \$2 ORDER BY id FOR UPDATE`).
						WithArgs(testTenantID, sessionTestUserID).WillReturnRows(sqlmock.NewRows([]string{"id"}))
					mock.ExpectExec(`WITH RECURSIVE current_family AS`).WithArgs(testTenantID, sessionTestUserID, authSessionTestID).
						WillReturnResult(sqlmock.NewResult(0, 1))
					expectLegacyEventInsert(mock, "auth_password_changed")
				}
			}
			if tc.refused || tc.eventErr != nil {
				mock.ExpectRollback()
			} else {
				mock.ExpectCommit()
			}
			err := s.withEventTx(t.Context(), func(tx *sql.Tx) error {
				return s.applyEmailLinkTx(t.Context(), tx, sessionTestUserID, testTenantID, tokenHash)
			})
			if errors.Is(err, errEmailLinkRefused) != tc.refused || (err == nil) != (!tc.refused && tc.eventErr == nil) {
				t.Fatalf("applyEmailLinkTx = %v, want refused=%t", err, tc.refused)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
