package grpc

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const signupsPausedRefusal = "new accounts are temporarily paused; try again later or contact support"

func expectSignupsPaused(mock sqlmock.Sqlmock, method string, paused bool) {
	mock.ExpectQuery("SignupsPaused").WithArgs(method).WillReturnRows(sqlmock.NewRows([]string{"paused"}).AddRow(paused))
}

// A paused method creates nothing: the refusal comes before Quartermaster and
// before any write.
func TestNewWalletRefusedWhileWalletSignupsArePaused(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	expectWalletNotBlocked(mock)
	mock.ExpectQuery("FROM commodore.wallet_identities").WillReturnError(sql.ErrNoRows)
	expectSignupsPaused(mock, "wallet", true)
	_, err := s.GetOrCreateWalletUser(context.Background(), &commodorepb.GetOrCreateWalletUserRequest{
		ChainType: string(auth.ChainEthereum), WalletAddress: ethAddr,
	})
	if status.Code(err) != codes.PermissionDenied || status.Convert(err).Message() != signupsPausedRefusal {
		t.Fatalf("new wallet during a pause = %v; want %q", err, signupsPausedRefusal)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRegisterRefusedWhileEmailSignupsArePaused(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	expectEmailNotBlocked(mock)
	expectSignupsPaused(mock, "email", true)
	resp, err := s.Register(context.Background(), registerRequest("new@example.com"))
	if err != nil || resp.GetSuccess() || resp.GetMessage() != signupsPausedRefusal {
		t.Fatalf("registration during a pause = %+v, %v; want %q", resp, err, signupsPausedRefusal)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An existing wallet signs in without the pause ever being read: sqlmock fails
// on a query that was not expected.
func TestExistingWalletSignsInWhileSignupsArePaused(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	expectWalletNotBlocked(mock)
	mock.ExpectQuery("FROM commodore.wallet_identities").WillReturnRows(
		sqlmock.NewRows([]string{"tenant_id", "user_id"}).AddRow(hotPathTenant, "70000000-0000-4000-8000-0000000000c1"))
	mock.ExpectExec("UPDATE commodore.wallet_identities").WillReturnResult(sqlmock.NewResult(0, 1))
	resp, err := s.getOrCreateWalletUser(context.Background(), &commodorepb.GetOrCreateWalletUserRequest{
		ChainType: string(auth.ChainEthereum), WalletAddress: ethAddr,
	})
	if err != nil || resp.GetTenantId() != hotPathTenant || resp.GetIsNew() {
		t.Fatalf("existing wallet = %+v, %v; want its own tenant", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSignupPauseUnreadableFailsClosed(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectQuery("SignupsPaused").WillReturnError(context.DeadlineExceeded)
	wantCode(t, s.refuseNewAccount(context.Background(), signupMethodWallet, ""), codes.Unavailable)
}

func TestUnpausedMethodStillChecksTheNetwork(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	expectSignupsPaused(mock, "wallet", false)
	expectNoBlockedValues(mock, "signup_cidr")
	expectSignupNetwork(mock, "192.0.2.9", "shared-exits")
	wantCode(t, s.refuseNewAccount(context.Background(), signupMethodWallet, "192.0.2.9"), codes.PermissionDenied)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminSignupPausesRequireOperatorReasonAndShortExpiry(t *testing.T) {
	s, _, done := newMockServer(t)
	defer done()
	valid := func() *commodorepb.AdminPauseSignupsRequest {
		return &commodorepb.AdminPauseSignupsRequest{Methods: []string{"wallet"}, Reason: "wave", ExpiresAt: timestamppb.New(time.Now().Add(time.Hour))}
	}
	for name, ctx := range map[string]context.Context{"no auth": context.Background(), "tenant user": ctxAs("user-1", hotPathTenant, "owner")} {
		if _, err := s.AdminPauseSignups(ctx, valid()); err == nil || status.Code(err) == codes.Internal {
			t.Errorf("%s: pause = %v, want a refusal", name, err)
		}
		if _, err := s.AdminListSignupPauses(ctx, &commodorepb.AdminListSignupPausesRequest{}); err == nil || status.Code(err) == codes.Internal {
			t.Errorf("%s: list = %v, want a refusal", name, err)
		}
		if _, err := s.AdminResumeSignups(ctx, &commodorepb.AdminResumeSignupsRequest{Methods: []string{"wallet"}, Reason: "over"}); err == nil || status.Code(err) == codes.Internal {
			t.Errorf("%s: resume = %v, want a refusal", name, err)
		}
	}
	for name, change := range map[string]func(*commodorepb.AdminPauseSignupsRequest){
		"no method":      func(r *commodorepb.AdminPauseSignupsRequest) { r.Methods = nil },
		"unknown method": func(r *commodorepb.AdminPauseSignupsRequest) { r.Methods = []string{"card"} },
		"no reason":      func(r *commodorepb.AdminPauseSignupsRequest) { r.Reason = " " },
		"no expiry":      func(r *commodorepb.AdminPauseSignupsRequest) { r.ExpiresAt = nil },
		"past expiry": func(r *commodorepb.AdminPauseSignupsRequest) {
			r.ExpiresAt = timestamppb.New(time.Now().Add(-time.Minute))
		},
		"long expiry": func(r *commodorepb.AdminPauseSignupsRequest) {
			r.ExpiresAt = timestamppb.New(time.Now().Add(25 * time.Hour))
		},
	} {
		request := valid()
		change(request)
		if _, err := s.AdminPauseSignups(operatorJWTCtx(), request); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
}

var signupPauseColumns = []string{"id", "method", "reason", "paused_by", "paused_at", "expires_at"}

func TestAdminPauseSignupsAuditsEachMethod(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	now, expires := time.Now().UTC(), time.Now().Add(time.Hour).UTC()
	mock.ExpectBegin()
	active := sqlmock.NewRows(signupPauseColumns)
	for _, method := range []string{"email", "wallet"} {
		mock.ExpectQuery("PauseSignups").WithArgs(method, "wave", "op-user", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows(signupPauseColumns).AddRow(blockedEntryID, method, "wave", "op-user", now, expires))
		mock.ExpectExec("INSERT INTO commodore.platform_blocklist_audit").
			WithArgs(blockedEntryID, signupPauseAuditType, method, "added", "op-user", "wave", sqlmock.AnyArg(), nil, "abuse").
			WillReturnResult(sqlmock.NewResult(0, 1))
		active.AddRow(blockedEntryID, method, "wave", "op-user", now, expires)
	}
	expectOperatorAction(mock, "signups", "", "signups_paused", "wave")
	mock.ExpectQuery("ListSignupPauses").WillReturnRows(active)
	mock.ExpectCommit()
	resp, err := s.AdminPauseSignups(operatorJWTCtx(), &commodorepb.AdminPauseSignupsRequest{
		Methods: []string{"wallet", "email", "wallet"}, Reason: "wave", ExpiresAt: timestamppb.New(expires),
	})
	if err != nil || len(resp.GetPauses()) != 2 || len(resp.GetChangedMethods()) != 2 {
		t.Fatalf("pause = %+v, %v", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminResumeSignupsLeavesAnUnpausedMethodUnaudited(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	now := time.Now().UTC()
	mock.ExpectBegin()
	mock.ExpectQuery("ResumeSignups").WithArgs("email").WillReturnRows(sqlmock.NewRows(signupPauseColumns))
	mock.ExpectQuery("ResumeSignups").WithArgs("wallet").
		WillReturnRows(sqlmock.NewRows(signupPauseColumns).AddRow(blockedEntryID, "wallet", "wave", "op-user", now, now.Add(time.Hour)))
	mock.ExpectExec("INSERT INTO commodore.platform_blocklist_audit").
		WithArgs(blockedEntryID, signupPauseAuditType, "wallet", "removed", "op-user", "over", sqlmock.AnyArg(), nil, "abuse").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectOperatorAction(mock, "signups", "", "signups_resumed", "over")
	mock.ExpectQuery("ListSignupPauses").WillReturnRows(sqlmock.NewRows(signupPauseColumns))
	mock.ExpectCommit()
	resp, err := s.AdminResumeSignups(operatorJWTCtx(), &commodorepb.AdminResumeSignupsRequest{Methods: []string{"wallet", "email"}, Reason: "over"})
	if err != nil || len(resp.GetPauses()) != 0 || len(resp.GetChangedMethods()) != 1 || resp.GetChangedMethods()[0] != "wallet" {
		t.Fatalf("resume = %+v, %v; want only wallet changed", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
