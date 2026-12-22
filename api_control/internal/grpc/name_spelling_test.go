package grpc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/lib/pq"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// blockedAddressSpellings all deliver to user@blocked.example.
var blockedAddressSpellings = []string{
	"user@blocked\u3002example", "user@blocked\uff0eexample", "user@blocked\uff61example", "User@blocked.example.",
	"user@\uff42\uff4cocked.example", "user@blo\u00adcked.example", "user@blo\u200bcked.example", "us\u2060er@blocked.example",
	"\uff55ser@blocked.example",
}

var blockedEmailColumns = []string{"id", "entry_type", "value", "mailbox"}

func expectBlockedEmailLookup(mock sqlmock.Sqlmock, address, domains string) *sqlmock.ExpectedQuery {
	return mock.ExpectQuery("FindBlockedEmailEntries").WithArgs(address, domains)
}

func TestSignUpAndLinkRefuseEverySpellingOfABlockedDomain(t *testing.T) {
	for _, address := range blockedAddressSpellings {
		s, mock, done := newMockServer(t)
		for range 2 {
			expectBlockedEmailLookup(mock, "user@blocked.example", `{"blocked.example","example"}`).
				WillReturnRows(sqlmock.NewRows(blockedEmailColumns).AddRow(blockedEntryID, "email_domain", "blocked.example", "user@blocked.example"))
		}
		resp, err := s.Register(context.Background(), registerRequest(address))
		if err != nil || resp.GetMessage() != grpcutil.SignupRefusedMessage {
			t.Errorf("Register(%+q) = %v, %v; want the blocklist refusal", address, resp, err)
		}
		if _, err = s.LinkEmail(sessionContext(authSessionTestID), &commodorepb.LinkEmailRequest{Email: address, Password: "new-password"}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("LinkEmail(%+q) = %v, want PermissionDenied", address, err)
		}
		done()
	}
}

func TestSignUpAndLinkRefuseEverySpellingOfADisposableDomain(t *testing.T) {
	for _, address := range []string{"user@mailinator\u3002com", "user@\uff4dailinator.com", "user@mail\u00adinator.com"} {
		s, _, done := newMockServer(t)
		resp, err := s.Register(context.Background(), registerRequest(address))
		if err != nil || resp.GetMessage() != "disposable email addresses are not accepted" {
			t.Errorf("Register(%+q) = %v, %v; want the disposable refusal", address, resp, err)
		}
		_, err = s.LinkEmail(sessionContext(authSessionTestID), &commodorepb.LinkEmailRequest{Email: address, Password: "new-password"})
		wantCode(t, err, codes.InvalidArgument)
		done()
	}
}

func TestSignUpAndLinkRefuseAddressesWithoutACanonicalForm(t *testing.T) {
	for _, address := range []string{"user@blo\u200dcked.example", "user@a..example", "us\u202eer@blocked.example", "user"} {
		s, mock, done := newMockServer(t)
		resp, err := s.Register(context.Background(), registerRequest(address))
		if err != nil || resp.GetSuccess() || resp.GetMessage() != "enter a valid email address" {
			t.Errorf("Register(%+q) = %v, %v; want refused as invalid", address, resp, err)
		}
		if _, err = s.LinkEmail(sessionContext(authSessionTestID), &commodorepb.LinkEmailRequest{Email: address, Password: "new-password"}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("LinkEmail(%+q) = %v, want InvalidArgument", address, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		done()
	}
}

// Entries stored before names were normalized match in Go; another entry of
// that kind does not refuse an unrelated address.
func TestStoredBlocklistSpellingsMatchNormalizedAddresses(t *testing.T) {
	for _, tc := range []struct {
		entryType, value string
		blocked          bool
	}{
		{"email_domain", "\uff42locked\u3002example", true},
		{"email", "user@blocked\u3002example", true},
		{"email_domain", "m\u00fcnchen.example", false},
		{"email", "other@blocked\u3002example", false},
	} {
		s, mock, done := newMockServer(t)
		expectBlockedEmailLookup(mock, "user@blocked.example", `{"blocked.example","example"}`).
			WillReturnRows(sqlmock.NewRows(blockedEmailColumns).AddRow(blockedEntryID, tc.entryType, tc.value, "user@blocked.example"))
		err := s.refuseBlockedSignupEmail(context.Background(), "user@blocked.example")
		if (err != nil) != tc.blocked {
			t.Errorf("entry %s %+q: refusal = %v, want blocked %v", tc.entryType, tc.value, err, tc.blocked)
		}
		done()
	}
}

type listContaining []string

func (want listContaining) Match(value driver.Value) bool {
	list, ok := value.(string)
	if !ok {
		return false
	}
	var got []string
	if err := (*pq.StringArray)(&got).Scan(list); err != nil {
		return false
	}
	for _, entry := range want {
		found := false
		for _, candidate := range got {
			found = found || candidate == entry
		}
		if !found {
			return false
		}
	}
	return true
}

// An internationalized address is stored in punycode, and an account stored in
// another spelling of it is the same account.
func TestRegisterStoresPunycodeAndFindsOlderSpellings(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	expectEmailNotBlocked(mock)
	expectSignupsPaused(mock, "email", false)
	mock.ExpectQuery("FindUserIDByCanonicalEmail").
		WithArgs(listContaining{"user@xn--mnchen-3ya.example", "user@m\u00fcnchen.example", "user@m\u00fcnchen\u3002example"}).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("CountUsersForTenant").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO commodore.users").
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "user@xn--mnchen-3ya.example", sqlmock.AnyArg(), "", "", "owner",
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO commodore.account_email_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	expectLegacyEventInsert(mock, eventAuthRegistered)
	mock.ExpectCommit()
	resp, err := s.Register(context.Background(), registerRequest("User@M\u00fcnchen.example"))
	if err != nil || !resp.GetSuccess() {
		t.Fatalf("Register = %v, %v", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An account keeps signing in with the spelling it was created with, also one
// that a new account would not get, and is found by the other form of its name.
func TestAccountLookupTriesTheStoredSpellings(t *testing.T) {
	for _, tc := range []struct {
		typed  string
		lookup []string
	}{
		{"User@Example.com", []string{"user@example.com"}},
		{"user@M\u00fcnchen.example", []string{"user@m\u00fcnchen.example", "user@xn--mnchen-3ya.example"}},
		{"user@xn--mnchen-3ya.example", []string{"user@xn--mnchen-3ya.example", "user@m\u00fcnchen.example"}},
		{"user@blocked\u3002example", []string{"user@blocked\u3002example", "user@blocked.example"}},
		{"user@blo\u200dcked.example", []string{"user@blo\u200dcked.example"}},
	} {
		s, mock, done := newMockServer(t)
		for i, address := range tc.lookup {
			query := mock.ExpectQuery("FindUserIDByEmail").WithArgs(address)
			if i < len(tc.lookup)-1 {
				query.WillReturnError(sql.ErrNoRows)
			} else {
				query.WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("user-1"))
			}
		}
		mock.ExpectExec("SetPasswordResetTokenIfAllowed").WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "user-1", sqlmock.AnyArg()).
			WillReturnResult(sqlmock.NewResult(0, 0))
		if _, err := s.ForgotPassword(context.Background(), &commodorepb.ForgotPasswordRequest{Email: tc.typed}); err != nil {
			t.Errorf("ForgotPassword(%+q) = %v", tc.typed, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("%+q: %v", tc.typed, err)
		}
		done()
	}
}

func TestAdminAddBlocklistEntryStoresTheNormalizedName(t *testing.T) {
	ctx := context.WithValue(ctxAsOperator("op-user", testTenantID, "owner"), ctxkeys.KeyAuthType, "jwt")
	for _, tc := range []struct{ entryType, value, stored string }{
		{"email_domain", "blocked\u3002example", "blocked.example"},
		{"target_host", "M\u00fcnchen.example", "xn--mnchen-3ya.example"},
		{"referrer_host", "\uff42lo\u00adcked.example", "blocked.example"},
		{"email", "user@M\u00fcnchen\uff0eexample", "user@xn--mnchen-3ya.example"},
	} {
		s, mock, done := newMockServer(t)
		mock.ExpectBegin()
		mock.ExpectQuery("InsertBlocklistEntry").WithArgs(tc.entryType, tc.stored, "abuse", "op-user", nil, nil).
			WillReturnRows(sqlmock.NewRows(blocklistEntryColumns).AddRow(blockedEntryID, tc.entryType, tc.stored, "abuse", "op-user", time.Now(), nil, nil))
		mock.ExpectExec("RecordBlocklistAudit").WillReturnResult(sqlmock.NewResult(0, 1))
		expectOperatorAction(mock, "blocklist_entry", blockedEntryID, "blocklist_entry_added", tc.stored)
		mock.ExpectCommit()
		if _, err := s.AdminAddBlocklistEntry(ctx, &commodorepb.AdminAddBlocklistEntryRequest{EntryType: tc.entryType, Value: tc.value, Reason: "abuse"}); err != nil {
			t.Errorf("add %s %+q: %v", tc.entryType, tc.value, err)
		}
		_, err := s.AdminAddBlocklistEntry(ctx, &commodorepb.AdminAddBlocklistEntryRequest{EntryType: tc.entryType, Value: "user@blo\u200dcked.example", Reason: "abuse"})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("add %s without a canonical form = %v, want InvalidArgument", tc.entryType, err)
		}
		done()
	}
}

func TestDestinationsRefuseEverySpellingOfABlockedHost(t *testing.T) {
	for _, host := range []string{"blocked\u3002example", "cdn.blocked\uff0eexample", "\uff42locked.example", "blo\u200bcked.example"} {
		s, mock, _, done := newPushTargetTestServer(t)
		for range 3 {
			expectBlockedValue(mock, "target_host", "blocked.example")
		}
		ctx := ctxAs("u1", testTenantID, "owner")
		uri := "rtmp://" + host + "/live/key"
		if _, err := s.CreatePushTarget(ctx, &commodorepb.CreatePushTargetRequest{StreamId: "s1", Name: "n", TargetUri: uri}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("CreatePushTarget on %+q = %v, want PermissionDenied", host, err)
		}
		if _, err := s.UpdatePushTarget(ctx, &commodorepb.UpdatePushTargetRequest{Id: "pt1", TargetUri: &uri}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("UpdatePushTarget on %+q = %v, want PermissionDenied", host, err)
		}
		_, err := s.CreateStream(ctx, &commodorepb.CreateStreamRequest{
			Title: "pull", IngestMode: "pull", PullSource: &commodorepb.PullSourceInput{SourceUri: "https://" + host + "/live/index.m3u8"},
		})
		if status.Code(err) != codes.PermissionDenied {
			t.Errorf("pull source on %+q = %v, want PermissionDenied", host, err)
		}
		done()
	}
	s, _, done := newMockServer(t)
	defer done()
	if err := s.refuseBlockedTargetURI(context.Background(), blocklistPointPullSource, "rtmp://blo\u200dcked.example/live"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("host without a canonical form = %v, want InvalidArgument", err)
	}
}
