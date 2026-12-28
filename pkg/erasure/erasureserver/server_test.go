package erasureserver

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const tenant = "8e1ecb9a-26d2-4c52-93bf-41e8ed9acdd1"

func callerContext(authType string, operator bool) context.Context {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, authType)
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, "user")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, "8ed94dde-c992-4c6f-b1b6-16045ea67d85")
	return context.WithValue(ctx, ctxkeys.KeyPlatformOperator, operator)
}

// newServer serves the Bosun database, with one table that holds rows.
func newServer(t *testing.T) (*Server, sqlmock.Sqlmock, time.Time) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	until := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	registry, err := erasure.Load("bosun")
	if err != nil {
		t.Fatal(err)
	}
	mock.MatchExpectationsInOrder(false)
	expectCatalog(mock, registry)
	for _, name := range registry.TableNames() {
		held, date := 0, any(nil)
		rows, undated, pending := 0, 0, 0
		if name == "bosun.webhook_endpoints" {
			rows, held, date, undated, pending = 5, 3, until, 1, 2
		}
		mock.ExpectQuery("FROM " + regexp.QuoteMeta(name) + " AS t ").WillReturnRows(sqlmock.NewRows([]string{"rows", "held", "undated", "until", "pending"}).AddRow(rows, held, undated, date, pending))
	}
	return &Server{Stores: []Store{{Database: "bosun", Conn: db}}}, mock, until
}

// expectCatalog answers the reads of the database's own description.
func expectCatalog(mock sqlmock.Sqlmock, registry *erasure.Database) {
	columns := sqlmock.NewRows([]string{"table", "column", "type", "not_null"})
	for _, name := range registry.TableNames() {
		for _, column := range registry.Tables[name].ColumnNames() {
			columns.AddRow(name, column, "text", false)
		}
	}
	mock.ExpectQuery("FROM pg_attribute").WillReturnRows(columns)
	mock.ExpectQuery("FROM pg_index").WillReturnRows(sqlmock.NewRows([]string{"table", "column"}))
	mock.ExpectQuery("FROM pg_constraint").WillReturnRows(sqlmock.NewRows([]string{"id", "from", "to", "clears", "column", "target"}))
}

func TestCountTenantDataReturnsTablesWithRowsAndBlockers(t *testing.T) {
	server, _, until := newServer(t)
	server.Blockers = func(_ context.Context, id string) ([]*erasurepb.ErasureBlocker, error) {
		return []*erasurepb.ErasureBlocker{{Code: BlockerOpenBilling, Detail: id}}, nil
	}
	got, err := server.CountTenantData(callerContext("jwt", true), &erasurepb.CountTenantDataRequest{TenantId: " " + tenant + " "})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetTenantId() != tenant || len(got.GetTables()) != 1 {
		t.Fatalf("response = %v", got)
	}
	table := got.GetTables()[0]
	if table.GetDatabase() != "bosun" || table.GetTable() != "bosun.webhook_endpoints" || table.GetRule() != "delete" ||
		table.GetRows() != 5 || table.GetDeletedRows() != 2 || table.GetHeldRows() != 3 ||
		table.GetUndatedRows() != 1 || table.GetAnonymisedRows() != 2 || !table.GetHeldUntil().AsTime().Equal(until) {
		t.Fatalf("table = %v", table)
	}
	if len(got.GetBlockers()) != 1 || got.GetBlockers()[0].GetCode() != BlockerOpenBilling || got.GetBlockers()[0].GetDetail() != tenant {
		t.Fatalf("blockers = %v", got.GetBlockers())
	}
}

func TestCountTenantDataRefusesOtherCallersBeforeReading(t *testing.T) {
	for name, tc := range map[string]struct {
		ctx         context.Context
		serviceOnly bool
		tenant      string
		want        codes.Code
	}{
		"customer":                        {callerContext("jwt", false), false, tenant, codes.PermissionDenied},
		"API token of an operator":        {callerContext("api_token", true), false, tenant, codes.PermissionDenied},
		"service token":                   {callerContext("service", false), false, tenant, codes.PermissionDenied},
		"customer without user sessions":  {callerContext("jwt", false), true, tenant, codes.PermissionDenied},
		"operator with an invalid tenant": {callerContext("jwt", true), false, "all", codes.InvalidArgument},
	} {
		t.Run(name, func(t *testing.T) {
			db, _, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			server := &Server{Stores: []Store{{Database: "bosun", Conn: db}}, ServiceTokenOnly: tc.serviceOnly}
			// sqlmock refuses every query, so a read would answer Internal.
			if _, err = server.CountTenantData(tc.ctx, &erasurepb.CountTenantDataRequest{TenantId: tc.tenant}); status.Code(err) != tc.want {
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
		})
	}
}

func TestCountTenantDataAcceptsTheServiceTokenWhereNoSessionIsAccepted(t *testing.T) {
	server, _, _ := newServer(t)
	server.ServiceTokenOnly = true
	if _, err := server.CountTenantData(callerContext("service", false), &erasurepb.CountTenantDataRequest{TenantId: tenant}); err != nil {
		t.Fatal(err)
	}
}

func TestCountTenantDataReportsFailedBlockerCheck(t *testing.T) {
	server, _, _ := newServer(t)
	server.Blockers = func(context.Context, string) ([]*erasurepb.ErasureBlocker, error) { return nil, errors.New("offline") }
	if _, err := server.CountTenantData(callerContext("jwt", true), &erasurepb.CountTenantDataRequest{TenantId: tenant}); status.Code(err) != codes.Internal {
		t.Fatalf("err = %v, want Internal", err)
	}
}

func TestCountTenantDataChecksOnlyTheBlockersWhenAsked(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := &Server{Stores: []Store{{Database: "bosun", Conn: db}}, Blockers: blocked}
	// sqlmock refuses every query, so a count would answer Internal.
	got, err := server.CountTenantData(callerContext("jwt", true), &erasurepb.CountTenantDataRequest{TenantId: tenant, BlockersOnly: true})
	if err != nil || len(got.GetBlockers()) != 1 {
		t.Fatalf("response = %v, %v", got, err)
	}
}

func blocked(context.Context, string) ([]*erasurepb.ErasureBlocker, error) {
	return []*erasurepb.ErasureBlocker{{Code: BlockerOpenBilling}}, nil
}

const request = "4a8b7a4e-5f10-4f0e-9a0c-0d8f2f6f2d11"

func TestEraseTenantDataRefusesOtherCallersAndInvalidIDsBeforeReading(t *testing.T) {
	for name, tc := range map[string]struct {
		ctx             context.Context
		request, tenant string
		want            codes.Code
	}{
		"operator session": {callerContext("jwt", true), request, tenant, codes.PermissionDenied},
		"customer":         {callerContext("jwt", false), request, tenant, codes.PermissionDenied},
		"no tenant":        {callerContext("service", false), request, "", codes.InvalidArgument},
		"no request":       {callerContext("service", false), "", tenant, codes.InvalidArgument},
	} {
		t.Run(name, func(t *testing.T) {
			db, _, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			server := &Server{Stores: []Store{{Database: "bosun", Conn: db}}}
			if _, err = server.EraseTenantData(tc.ctx, &erasurepb.EraseTenantDataRequest{RequestId: tc.request, TenantId: tc.tenant}); status.Code(err) != tc.want {
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
		})
	}
}

// A blocker, or a service that has no eraser, stops the call before it reads or
// changes anything.
func TestEraseTenantDataWaitsWithoutTouchingRows(t *testing.T) {
	for name, server := range map[string]*Server{
		"blocked":   {Blockers: blocked},
		"no eraser": {NotErased: &erasurepb.ErasureBlocker{Code: WaitingMedia}},
	} {
		t.Run(name, func(t *testing.T) {
			db, _, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			server.Stores = []Store{{Database: "bosun", Conn: db}}
			got, err := server.EraseTenantData(callerContext("service", false), &erasurepb.EraseTenantDataRequest{RequestId: request, TenantId: tenant})
			if err != nil || got.GetDone() || got.RowsRemaining != nil || len(got.GetWaitingFor()) != 1 {
				t.Fatalf("response = %v, %v; want an unfinished one that names its reason", got, err)
			}
		})
	}
}

func TestEraseTenantDataFailsWhenTheDatabaseDoes(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := &Server{Stores: []Store{{Database: "bosun", Conn: db}}}
	if got, err := server.EraseTenantData(callerContext("service", false), &erasurepb.EraseTenantDataRequest{RequestId: request, TenantId: tenant}); status.Code(err) != codes.Internal {
		t.Fatalf("response = %v, %v; want Internal", got, err)
	}
}
