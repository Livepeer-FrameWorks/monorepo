package grpc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type hashOnly struct{ seen *string }

func (h hashOnly) Match(value driver.Value) bool {
	*h.seen, _ = value.(string)
	return len(*h.seen) == 64 && !strings.HasPrefix(*h.seen, operatorReadTokenPrefix)
}

func TestOperatorReadTokenIsRevealedOnceAndStoredHashed(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	var stored string
	mock.ExpectBegin()
	mock.ExpectQuery("CreateOperatorReadToken").
		WithArgs(hashOnly{&stored}, sqlmock.AnyArg(), "watcher", "activity:read", "op-user", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow(blockedEntryID, time.Now()))
	expectOperatorAction(mock, "operator_read_token", blockedEntryID, "read_token_created", operatorReadTokenPrefix)
	mock.ExpectCommit()
	resp, err := s.AdminCreateOperatorReadToken(operatorJWTCtx(), &commodorepb.AdminCreateOperatorReadTokenRequest{
		Name: " watcher ", ExpiresAt: timestamppb.New(time.Now().Add(24 * time.Hour)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resp.GetValue(), operatorReadTokenPrefix) || hashToken(resp.GetValue()) != stored || resp.GetToken().GetScope() != "activity:read" {
		t.Fatalf("created %v", resp)
	}
	if prefix := resp.GetToken().GetPrefix(); !strings.HasPrefix(resp.GetValue(), prefix) || len(prefix) > 12 {
		t.Fatalf("prefix = %q", prefix)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestOperatorReadTokenAdministrationNeedsAnOperatorSession(t *testing.T) {
	s, _, done := newMockServer(t)
	defer done()
	expires := timestamppb.New(time.Now().Add(time.Hour))
	for name, ctx := range map[string]context.Context{"nobody": context.Background(), "account owner": ctxAs("user-1", testTenantID, "owner")} {
		if _, err := s.AdminCreateOperatorReadToken(ctx, &commodorepb.AdminCreateOperatorReadTokenRequest{Name: "w", ExpiresAt: expires}); err == nil {
			t.Errorf("%s created a token", name)
		}
		if _, err := s.AdminListOperatorReadTokens(ctx, &commodorepb.AdminListOperatorReadTokensRequest{}); err == nil {
			t.Errorf("%s listed tokens", name)
		}
		if _, err := s.AdminRevokeOperatorReadToken(ctx, &commodorepb.AdminRevokeOperatorReadTokenRequest{Id: blockedEntryID}); err == nil {
			t.Errorf("%s revoked a token", name)
		}
	}
	for name, req := range map[string]*commodorepb.AdminCreateOperatorReadTokenRequest{
		"no name": {ExpiresAt: expires}, "no expiry": {Name: "w"},
		"past expiry": {Name: "w", ExpiresAt: timestamppb.New(time.Now().Add(-time.Hour))},
		"long expiry": {Name: "w", ExpiresAt: timestamppb.New(time.Now().Add(91 * 24 * time.Hour))},
	} {
		_, err := s.AdminCreateOperatorReadToken(operatorJWTCtx(), req)
		if err == nil {
			t.Errorf("%s accepted", name)
			continue
		}
		wantCode(t, err, codes.InvalidArgument)
	}
}

func TestValidateOperatorReadToken(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	token := operatorReadTokenPrefix + strings.Repeat("a", 64)
	columns := []string{"id", "touch_due"}
	mock.ExpectQuery("FindUsableOperatorReadToken").WithArgs(hashToken(token), "activity:read").
		WillReturnRows(sqlmock.NewRows(columns).AddRow(blockedEntryID, true))
	mock.ExpectExec("TouchOperatorReadToken").WithArgs(blockedEntryID).WillReturnResult(sqlmock.NewResult(0, 1))
	resp, err := s.ValidateOperatorReadToken(context.Background(), &commodorepb.ValidateOperatorReadTokenRequest{Token: token, Scope: "activity:read"})
	if err != nil || !resp.GetValid() || resp.GetTokenId() != blockedEntryID {
		t.Fatalf("usable token = %v, %v", resp, err)
	}
	// An unknown, expired or revoked token has no row; an API token is not even looked up.
	mock.ExpectQuery("FindUsableOperatorReadToken").WillReturnError(sql.ErrNoRows)
	for _, presented := range []string{token, "fw_" + strings.Repeat("a", 64), ""} {
		resp, err = s.ValidateOperatorReadToken(context.Background(), &commodorepb.ValidateOperatorReadTokenRequest{Token: presented, Scope: "activity:read"})
		if err != nil || resp.GetValid() || resp.GetTokenId() != "" {
			t.Errorf("%.8q = %v, %v; want not valid", presented, resp, err)
		}
	}
	mock.ExpectQuery("FindUsableOperatorReadToken").WillReturnError(context.DeadlineExceeded)
	_, err = s.ValidateOperatorReadToken(context.Background(), &commodorepb.ValidateOperatorReadTokenRequest{Token: token, Scope: "activity:read"})
	wantCode(t, err, codes.Unavailable)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminRevokeOperatorReadTokenOnce(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectBegin()
	mock.ExpectQuery("RevokeOperatorReadToken").WithArgs("op-user", blockedEntryID).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(blockedEntryID))
	expectOperatorAction(mock, "operator_read_token", blockedEntryID, "read_token_revoked")
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectQuery("RevokeOperatorReadToken").WillReturnError(sql.ErrNoRows)
	mock.ExpectCommit()
	for _, want := range []bool{true, false} {
		resp, err := s.AdminRevokeOperatorReadToken(operatorJWTCtx(), &commodorepb.AdminRevokeOperatorReadTokenRequest{Id: blockedEntryID})
		if err != nil || resp.GetChanged() != want {
			t.Fatalf("revoke = %v, %v; want changed=%v", resp, err, want)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
