package grpc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	emailpkg "github.com/Livepeer-FrameWorks/monorepo/pkg/email"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
)

// jsonContaining matches a JSON argument that contains the text.
type jsonContaining string

func (want jsonContaining) Match(value driver.Value) bool {
	switch got := value.(type) {
	case []byte:
		return strings.Contains(string(got), string(want))
	case string:
		return strings.Contains(got, string(want))
	}
	return false
}

// expectAddressRequest expects the one statement a recovery request runs. The
// row is keyed by the typed address, so nothing about an account is read.
func expectAddressRequest(mock sqlmock.Sqlmock, purpose, email string) {
	mock.ExpectExec("INSERT INTO commodore.account_email_outbox").
		WithArgs(sqlmock.AnyArg(), "00000000-0000-0000-0000-000000000000", purpose, jsonContaining(email), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
}

// expectAddressInUse expects the notice to the owner of an address.
func expectAddressInUse(mock sqlmock.Sqlmock, userID, tenantID, source string) {
	mock.ExpectExec("INSERT INTO commodore.account_email_outbox").
		WithArgs(userID, tenantID, accountEmailPurposeAddressInUse, jsonContaining(source), addressInUseCooldown.Milliseconds()).
		WillReturnResult(sqlmock.NewResult(0, 1))
}

// Whether an address has an account is found out by the mail queue, after the
// answer.
func TestRecoveryRequestsAnswerWithoutReadingAnAccount(t *testing.T) {
	for name, tc := range map[string]struct {
		purpose string
		call    func(*CommodoreServer) error
	}{
		"ForgotPassword": {"password_reset", func(s *CommodoreServer) error {
			_, err := s.ForgotPassword(context.Background(), &commodorepb.ForgotPasswordRequest{Email: "User@Example.com"})
			return err
		}},
		"ResendVerification": {"verification_resend", func(s *CommodoreServer) error {
			_, err := s.ResendVerification(context.Background(), &commodorepb.ResendVerificationRequest{Email: "User@Example.com"})
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s, mock, done := newMockServer(t)
			defer done()
			kicked := false
			s.accountEmailKickFn = func() { kicked = true }
			expectAddressRequest(mock, tc.purpose, "User@Example.com")
			if err := tc.call(s); err != nil {
				t.Fatal(err)
			}
			if !kicked {
				t.Error("the queued mail was not handed to the outbox for immediate delivery")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestForgotPasswordDoesNotWaitForTheMailServer(t *testing.T) {
	relay, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	host, port, err := net.SplitHostPort(relay.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s, mock, done := newMockServer(t)
	defer done()
	s.accountEmailKickFn = func() {}
	s.runtimeSettings = func() RuntimeSettings {
		settings := RuntimeSettings{SMTPHost: host, SMTPPort: port, FromEmail: "noreply@example.test", SMTPAllowInsecure: true, Development: true}
		settings.Branding.WebAppURL = "https://app.example.test"
		return settings
	}
	mock.ExpectExec("INSERT INTO commodore.account_email_outbox").WillReturnResult(sqlmock.NewResult(0, 1))

	answered := make(chan error, 1)
	go func() {
		_, callErr := s.ForgotPassword(context.Background(), &commodorepb.ForgotPasswordRequest{Email: "user@example.com"})
		answered <- callErr
	}()
	select {
	case err := <-answered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the answer for an existing account waited for a mail server that does not reply")
	}
}

func TestRegisterAnswersAlikeForNewAndExistingAddresses(t *testing.T) {
	register := func(t *testing.T, expect func(sqlmock.Sqlmock)) *commodorepb.RegisterResponse {
		t.Helper()
		s, mock, done := newMockServer(t)
		defer done()
		s.accountEmailKickFn = func() {}
		expectEmailNotBlocked(mock)
		expectSignupsPaused(mock, "email", false)
		expect(mock)
		resp, err := s.Register(context.Background(), registerRequest("someone@example.com"))
		if err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		return resp
	}
	created := register(t, func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery("FindUserIDByCanonicalEmail").WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery("COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO commodore.users").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO commodore.account_email_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
		expectLegacyEventInsert(mock, eventAuthRegistered)
		mock.ExpectCommit()
	})
	existing := register(t, func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery("FindUserIDByCanonicalEmail").
			WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id"}).AddRow(sessionTestUserID, testTenantID))
		mock.ExpectExec("INSERT INTO commodore.account_email_outbox").
			WithArgs(sessionTestUserID, testTenantID, "address_in_use", sqlmock.AnyArg(), sqlmock.AnyArg()).
			WillReturnResult(sqlmock.NewResult(0, 1))
	})
	if !existing.GetSuccess() || existing.GetSuccess() != created.GetSuccess() || existing.GetMessage() != created.GetMessage() {
		t.Fatalf("an address with an account answers %v, a new one %v", existing, created)
	}
}

// mailServer is a server whose mail ends up in the returned slice.
func mailServer(t *testing.T) (*CommodoreServer, sqlmock.Sqlmock, *[]emailpkg.Message) {
	t.Helper()
	s, mock, done := newMockServer(t)
	t.Cleanup(done)
	s.runtimeSettings = func() RuntimeSettings {
		var settings RuntimeSettings
		settings.Branding.WebAppURL = "https://app.example.test"
		return settings
	}
	sent := &[]emailpkg.Message{}
	s.securityEmailSendFn = func(_ context.Context, message emailpkg.Message) error {
		*sent = append(*sent, message)
		return nil
	}
	return s, mock, sent
}

func requestedMail(t *testing.T, purpose string, request accountMailRequest) accountEmailOutboxRow {
	t.Helper()
	if request.At.IsZero() {
		request.At = time.Now()
	}
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return accountEmailOutboxRow{userID: sessionTestUserID, tenantID: testTenantID, purpose: purpose, payload: payload}
}

func expectAccountByEmail(mock sqlmock.Sqlmock, verified bool, linkExpires any) {
	mock.ExpectQuery("GetVerificationResendUser").WithArgs("user@example.com").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "verified", "token_expires_at"}).AddRow(sessionTestUserID, testTenantID, verified, linkExpires))
}

func expectRecipient(mock sqlmock.Sqlmock, verified bool) {
	mock.ExpectQuery("GetAccountEmailRecipient").WithArgs(sessionTestUserID, testTenantID).
		WillReturnRows(sqlmock.NewRows([]string{"email", "verified"}).AddRow("user@example.com", verified))
}

func expectVerificationQueued(mock sqlmock.Sqlmock, allowed bool) {
	mock.ExpectBegin()
	update := mock.ExpectExec("UPDATE commodore.users.*token_expires_at <=").WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sessionTestUserID, sqlmock.AnyArg())
	if !allowed {
		update.WillReturnResult(sqlmock.NewResult(0, 0))
	} else {
		update.WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO commodore.account_email_outbox").
			WithArgs(sessionTestUserID, testTenantID, accountEmailPurposeVerification).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	mock.ExpectCommit()
}

func TestRequestedAccountMailDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, purpose string
		request       accountMailRequest
		expect        func(sqlmock.Sqlmock)
		subject, body string
	}{
		{"password reset", accountEmailPurposePasswordReset, accountMailRequest{Email: "User@Example.com"}, func(mock sqlmock.Sqlmock) {
			expectAccountByEmail(mock, true, nil)
			expectRecipient(mock, true)
			mock.ExpectExec("SetPasswordResetToken").WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sessionTestUserID, testTenantID).WillReturnResult(sqlmock.NewResult(0, 1))
		}, "Reset your FrameWorks password", "/reset-password#token="},
		{"password reset without account", accountEmailPurposePasswordReset, accountMailRequest{Email: "User@Example.com"}, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery("GetVerificationResendUser").WillReturnError(sql.ErrNoRows)
		}, "", ""},
		{"password reset past its hour", accountEmailPurposePasswordReset, accountMailRequest{Email: "user@example.com", At: time.Now().Add(-61 * time.Minute)}, func(sqlmock.Sqlmock) {}, "", ""},
		{"resend", accountEmailPurposeVerificationResend, accountMailRequest{Email: "user@example.com"}, func(mock sqlmock.Sqlmock) {
			expectAccountByEmail(mock, false, time.Now().Add(-time.Hour))
			expectVerificationQueued(mock, true)
		}, "", ""},
		{"resend of a verified account", accountEmailPurposeVerificationResend, accountMailRequest{Email: "user@example.com"}, func(mock sqlmock.Sqlmock) {
			expectAccountByEmail(mock, true, nil)
		}, "", ""},
		{"registered again", accountEmailPurposeAddressInUse, accountMailRequest{Source: addressUsedToRegister}, func(mock sqlmock.Sqlmock) {
			expectRecipient(mock, true)
		}, "You already have a FrameWorks account", "/forgot-password"},
		{"registered again before verifying", accountEmailPurposeAddressInUse, accountMailRequest{Source: addressUsedToRegister}, func(mock sqlmock.Sqlmock) {
			expectRecipient(mock, false)
			expectAccountByEmail(mock, false, time.Now().Add(-time.Hour))
			expectVerificationQueued(mock, true)
		}, "You already have a FrameWorks account", "verification link is on its way"},
		{"registered twice in a row", accountEmailPurposeAddressInUse, accountMailRequest{Source: addressUsedToRegister}, func(mock sqlmock.Sqlmock) {
			expectRecipient(mock, false)
			expectAccountByEmail(mock, false, time.Now().Add(24*time.Hour))
			expectVerificationQueued(mock, false)
		}, "", ""},
		{"address linked elsewhere", accountEmailPurposeAddressInUse, accountMailRequest{Source: addressUsedToLink}, func(mock sqlmock.Sqlmock) {
			expectRecipient(mock, true)
		}, "You already have a FrameWorks account", "another FrameWorks account"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, mock, sent := mailServer(t)
			tc.expect(mock)
			if err := s.deliverAccountEmail(context.Background(), requestedMail(t, tc.purpose, tc.request)); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
			if tc.subject == "" {
				if len(*sent) != 0 {
					t.Fatalf("sent %+v, want nothing", *sent)
				}
				return
			}
			if len(*sent) != 1 || (*sent)[0].To != "user@example.com" || (*sent)[0].Subject != tc.subject ||
				!strings.Contains((*sent)[0].TextBody, tc.body) || !strings.Contains((*sent)[0].HTMLBody, tc.body) {
				t.Fatalf("sent %+v, want one %q to the stored address containing %q", *sent, tc.subject, tc.body)
			}
		})
	}
}

// A failed send is returned to the outbox, which tries again with a new link.
func TestPasswordResetSendFailureIsRetried(t *testing.T) {
	s, mock, _ := mailServer(t)
	s.securityEmailSendFn = func(context.Context, emailpkg.Message) error { return errors.New("relay down") }
	expectAccountByEmail(mock, true, nil)
	expectRecipient(mock, true)
	mock.ExpectExec("SetPasswordResetToken").WillReturnResult(sqlmock.NewResult(0, 1))
	if err := s.deliverAccountEmail(context.Background(), requestedMail(t, accountEmailPurposePasswordReset, accountMailRequest{Email: "user@example.com"})); err == nil {
		t.Fatal("a failed send was reported as delivered")
	}
}

func TestRegisterWaitsForTheSharedAnswerTime(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	s.registerAnswerTime = 300 * time.Millisecond
	expectEmailNotBlocked(mock)
	expectSignupsPaused(mock, "email", false)
	var lookedUp time.Time
	mock.ExpectQuery("FindUserIDByCanonicalEmail").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id"}).AddRow(sessionTestUserID, testTenantID))
	expectAddressInUse(mock, sessionTestUserID, testTenantID, addressUsedToRegister)
	s.accountEmailKickFn = func() { lookedUp = time.Now() }
	if _, err := s.Register(context.Background(), registerRequest("someone@example.com")); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(lookedUp); waited < 200*time.Millisecond {
		t.Fatalf("answered %v after the lookup, want the shared answer time", waited)
	}
}

// Input the database would refuse is refused before the account lookup, so the
// refusal says nothing about the address.
func TestRegisterRefusesUnstorableNamesBeforeTheLookup(t *testing.T) {
	for _, name := range []string{strings.Repeat("x", 101), "a\x00b"} {
		s, mock, done := newMockServer(t)
		expectEmailNotBlocked(mock)
		expectSignupsPaused(mock, "email", false)
		req := registerRequest("someone@example.com")
		req.FirstName = name
		resp, err := s.Register(context.Background(), req)
		if err != nil || resp.GetSuccess() {
			t.Errorf("name of %d bytes: %v, %v, want refused", len(name), resp, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		done()
	}
}

func TestEmailLinkMailGoesToTheAddressOrItsOwner(t *testing.T) {
	const address = "linked@example.test"
	t.Run("free address", func(t *testing.T) {
		s, mock, sent := mailServer(t)
		mock.ExpectQuery("GetEmailLinkRequestAddress").WithArgs(sessionTestUserID, testTenantID).WillReturnRows(sqlmock.NewRows([]string{"email"}).AddRow(address))
		mock.ExpectQuery("FindOtherUserIDByEmail").WithArgs(listContaining{address}, sessionTestUserID).WillReturnError(sql.ErrNoRows)
		mock.ExpectExec("SetEmailLinkRequestToken").WithArgs(sqlmock.AnyArg(), sessionTestUserID, testTenantID, address).WillReturnResult(sqlmock.NewResult(0, 1))
		if err := s.deliverAccountEmail(context.Background(), requestedMail(t, accountEmailPurposeEmailLink, accountMailRequest{})); err != nil {
			t.Fatal(err)
		}
		if len(*sent) != 1 || (*sent)[0].To != address || !strings.Contains((*sent)[0].TextBody, "/verify-email#token=") {
			t.Fatalf("sent %+v, want one confirmation to the address", *sent)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("address of another account", func(t *testing.T) {
		s, mock, sent := mailServer(t)
		mock.ExpectQuery("GetEmailLinkRequestAddress").WillReturnRows(sqlmock.NewRows([]string{"email"}).AddRow(address))
		mock.ExpectQuery("FindOtherUserIDByEmail").WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id"}).AddRow("owner", "owner-tenant"))
		expectAddressInUse(mock, "owner", "owner-tenant", addressUsedToLink)
		if err := s.deliverAccountEmail(context.Background(), requestedMail(t, accountEmailPurposeEmailLink, accountMailRequest{})); err != nil {
			t.Fatal(err)
		}
		if len(*sent) != 0 {
			t.Fatalf("sent %+v, want no confirmation for a used address", *sent)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

// Opening a link changes nothing until the Free account exists.
func TestEmailLinkStaysPendingUntilFreeSetupSucceeds(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectQuery("GetVerificationUser").WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("FindEmailLinkRequest").WithArgs(hashToken("link")).
		WillReturnRows(sqlmock.NewRows([]string{"user_id", "tenant_id"}).AddRow(sessionTestUserID, testTenantID))
	_, err := s.VerifyEmail(context.Background(), &commodorepb.VerifyEmailRequest{Token: "link"})
	wantCode(t, err, codes.Unavailable)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
