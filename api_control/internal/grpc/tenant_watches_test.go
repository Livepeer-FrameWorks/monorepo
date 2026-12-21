package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const watchedTenantID = "5eed0010-0000-4000-8000-000000000001"

var tenantWatchColumns = []string{"tenant_id", "reason", "added_by", "added_at", "expires_at"}

func watchRequest() *commodorepb.AdminWatchTenantRequest {
	return &commodorepb.AdminWatchTenantRequest{TenantId: watchedTenantID, Reason: "new account under review", ExpiresAt: timestamppb.New(time.Now().Add(72 * time.Hour))}
}

// A watch writes its own row and the private operator history, and nothing
// else: sqlmock fails on any other statement, such as one that would touch the
// tenant's access or enqueue an event.
func TestAdminWatchTenantOnlyRecordsAndAudits(t *testing.T) {
	for _, created := range []bool{true, false} {
		s, mock, done := newMockServer(t)
		action := "tenant_watch_updated"
		if created {
			action = "tenant_watch_added"
		}
		now := time.Now().UTC()
		mock.ExpectBegin()
		mock.ExpectQuery("TenantHasLocalAccount").WithArgs(watchedTenantID).WillReturnRows(sqlmock.NewRows([]string{"known"}).AddRow(true))
		mock.ExpectQuery("WatchTenant").WithArgs(watchedTenantID, "new account under review", "op-user", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows(append(append([]string{}, tenantWatchColumns...), "created")).
				AddRow(watchedTenantID, "new account under review", "op-user", now, now.Add(72*time.Hour), created))
		mock.ExpectExec("INSERT INTO commodore.operator_account_audit").
			WithArgs(watchedTenantID, "op-user", watchedTenantID, action, "new account under review").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
		resp, err := s.AdminWatchTenant(operatorJWTCtx(), watchRequest())
		if err != nil || resp.GetCreated() != created || resp.GetWatch().GetTenantId() != watchedTenantID {
			t.Errorf("created=%t: watch = %+v, %v", created, resp, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		done()
	}
}

func TestTenantWatchesRefuseNonOperatorsAndBadInput(t *testing.T) {
	s, _, done := newMockServer(t)
	defer done()
	for name, ctx := range map[string]context.Context{"no auth": context.Background(), "the watched tenant's owner": ctxAs("user-1", watchedTenantID, "owner")} {
		if _, err := s.AdminWatchTenant(ctx, watchRequest()); err == nil || status.Code(err) == codes.Internal {
			t.Errorf("%s: watch = %v, want a refusal", name, err)
		}
		if _, err := s.AdminListWatchedTenants(ctx, &commodorepb.AdminListWatchedTenantsRequest{}); err == nil || status.Code(err) == codes.Internal {
			t.Errorf("%s: list = %v, want a refusal", name, err)
		}
		if _, err := s.AdminUnwatchTenant(ctx, &commodorepb.AdminUnwatchTenantRequest{TenantId: watchedTenantID, Reason: "over"}); err == nil || status.Code(err) == codes.Internal {
			t.Errorf("%s: unwatch = %v, want a refusal", name, err)
		}
	}
	for name, change := range map[string]func(*commodorepb.AdminWatchTenantRequest){
		"no tenant": func(r *commodorepb.AdminWatchTenantRequest) { r.TenantId = "" },
		"no reason": func(r *commodorepb.AdminWatchTenantRequest) { r.Reason = " " },
		"no expiry": func(r *commodorepb.AdminWatchTenantRequest) { r.ExpiresAt = nil },
		"long expiry": func(r *commodorepb.AdminWatchTenantRequest) {
			r.ExpiresAt = timestamppb.New(time.Now().Add(91 * 24 * time.Hour))
		},
	} {
		request := watchRequest()
		change(request)
		if _, err := s.AdminWatchTenant(operatorJWTCtx(), request); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
}

func TestAdminListWatchedTenantsMarksMorePages(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	now := time.Now().UTC()
	mock.ExpectQuery("ListWatchedTenants").WithArgs(nilTenant, false, 2).
		WillReturnRows(sqlmock.NewRows(tenantWatchColumns).
			AddRow(watchedTenantID, "a", "op-user", now, now.Add(time.Hour)).
			AddRow("5eed0010-0000-4000-8000-000000000002", "b", "op-user", now, now.Add(time.Hour)))
	resp, err := s.AdminListWatchedTenants(operatorJWTCtx(), &commodorepb.AdminListWatchedTenantsRequest{Limit: 1})
	if err != nil || len(resp.GetTenants()) != 1 || !resp.GetHasMore() {
		t.Fatalf("list = %+v, %v; want one tenant and has_more", resp, err)
	}
}

func TestAdminUnwatchTenantThatIsNotWatched(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectBegin()
	mock.ExpectQuery("UnwatchTenant").WithArgs(watchedTenantID).WillReturnRows(sqlmock.NewRows(tenantWatchColumns))
	mock.ExpectRollback()
	_, err := s.AdminUnwatchTenant(operatorJWTCtx(), &commodorepb.AdminUnwatchTenantRequest{TenantId: watchedTenantID, Reason: "over"})
	wantCode(t, err, codes.NotFound)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
