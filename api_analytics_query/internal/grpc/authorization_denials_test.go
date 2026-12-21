package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const denialsTenant = "5eed0001-7a11-4e5e-8001-5eed0000000a"

func denialsServer(t *testing.T) (*PeriscopeServer, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		_ = db.Close()
	})
	return &PeriscopeServer{clickhouse: db, logger: logging.NewLoggerWithService("authorization-denials-test")}, mock
}

func denialsCaller(t *testing.T, authType string, operator bool) context.Context {
	ctx := context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, authType), ctxkeys.KeyUserID, "user-1")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, denialsTenant)
	return context.WithValue(ctx, ctxkeys.KeyPlatformOperator, operator)
}

// The read spans every tenant: a tenant's own session or token, and a cursor
// that did not come from this read, never reach ClickHouse.
func TestListAuthorizationDenialsAdmitsOnlyServiceAndOperators(t *testing.T) {
	server, _ := denialsServer(t)
	for name, ctx := range map[string]context.Context{
		"no auth": t.Context(), "tenant session": denialsCaller(t, "jwt", false), "api token": denialsCaller(t, "api_token", false),
	} {
		if _, err := server.ListAuthorizationDenials(ctx, &periscopepb.ListAuthorizationDenialsRequest{}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: err = %v, want PermissionDenied", name, err)
		}
	}
	now := time.Now()
	lastPage, err := authorizationDenialsCursor{Since: 1, Until: 2, Limit: 10, Page: 2, PageCount: 2, AfterID: denialsTenant}.encode()
	if err != nil {
		t.Fatal(err)
	}
	for name, req := range map[string]*periscopepb.ListAuthorizationDenialsRequest{
		"inverted window": {Since: timestamppb.New(now), Until: timestamppb.New(now.Add(-time.Hour))},
		"window too long": {Since: timestamppb.New(now.Add(-91 * 24 * time.Hour)), Until: timestamppb.New(now)},
		"broken cursor":   {Cursor: "not-a-cursor"},
		"cursor past end": {Cursor: lastPage},
	} {
		if _, err := server.ListAuthorizationDenials(denialsCaller(t, "jwt", true), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
}

// Every page keeps the first page's window, size and row set, and only the
// last one has no cursor.
func TestListAuthorizationDenialsPagesOneWindow(t *testing.T) {
	server, mock := denialsServer(t)
	ctx := denialsCaller(t, "jwt", true)
	until := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	since := until.Add(-time.Hour)
	ids := []string{"0193a6b4-8f00-7000-8000-000000000001", "0193a6b4-8f00-7000-8000-000000000002", "0193a6b4-8f00-7000-8000-000000000003"}
	columns := []string{"at", "e", "t", "pt", "pr", "a", "r", "c", "ref"}
	rows := func(from, to int) *sqlmock.Rows {
		out := sqlmock.NewRows(columns)
		for i := from; i < to; i++ {
			out.AddRow(since.UnixMilli()+int64(i), ids[i], denialsTenant, "api_token", "p", "setNodeMode", "denied", "other_tenant", "ref")
		}
		return out
	}
	mock.ExpectQuery("countIf").WithArgs(since.UnixMilli(), until.UnixMilli(), sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"n", "d"}).AddRow(uint64(3), uint64(4)))
	mock.ExpectQuery("FROM periscope.authorization_denials").
		WithArgs(since.UnixMilli(), until.UnixMilli(), sqlmock.AnyArg(), int64(0), "00000000-0000-0000-0000-000000000000", 2).WillReturnRows(rows(0, 2))
	first, err := server.ListAuthorizationDenials(ctx, &periscopepb.ListAuthorizationDenialsRequest{Since: timestamppb.New(since), Until: timestamppb.New(until), Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if first.GetPage() != 1 || first.GetPageCount() != 2 || len(first.GetDenials()) != 2 || first.GetNextCursor() == "" || first.GetDropped() != 4 || first.GetSettling() {
		t.Fatalf("first page = %v", first)
	}
	mock.ExpectQuery("FROM periscope.authorization_denials").
		WithArgs(since.UnixMilli(), until.UnixMilli(), sqlmock.AnyArg(), since.UnixMilli()+1, ids[1], 2).WillReturnRows(rows(2, 3))
	second, err := server.ListAuthorizationDenials(ctx, &periscopepb.ListAuthorizationDenialsRequest{Cursor: first.GetNextCursor(), Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	if second.GetPage() != 2 || second.GetPageCount() != 2 || len(second.GetDenials()) != 1 || second.GetNextCursor() != "" || second.GetDropped() != 4 ||
		!second.GetSince().AsTime().Equal(since) || !second.GetUntil().AsTime().Equal(until) || second.GetDenials()[0].GetEventId() != ids[2] {
		t.Fatalf("second page = %v", second)
	}
}

func TestListAuthorizationDenialsMarksAnOpenWindow(t *testing.T) {
	server, mock := denialsServer(t)
	mock.ExpectQuery("countIf").WillReturnRows(sqlmock.NewRows([]string{"n", "d"}).AddRow(uint64(0), uint64(0)))
	mock.ExpectQuery("FROM periscope.authorization_denials").WillReturnRows(sqlmock.NewRows([]string{"at", "e", "t", "pt", "pr", "a", "r", "c", "ref"}))
	resp, err := server.ListAuthorizationDenials(denialsCaller(t, "service", false), &periscopepb.ListAuthorizationDenialsRequest{Until: timestamppb.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetSettling() || resp.GetPage() != 1 || resp.GetPageCount() != 1 || resp.GetNextCursor() != "" {
		t.Fatalf("empty open window = %v", resp)
	}
}
