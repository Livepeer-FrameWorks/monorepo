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
	for _, name := range registry.TableNames() {
		held, date := 0, any(nil)
		rows := 0
		if name == "bosun.webhook_endpoints" {
			rows, held, date = 3, 1, until
		}
		mock.ExpectQuery("FROM " + regexp.QuoteMeta(name) + " AS t ").WillReturnRows(sqlmock.NewRows([]string{"rows", "held", "until"}).AddRow(rows, held, date))
	}
	return &Server{Stores: []Store{{Database: "bosun", Conn: db}}}, mock, until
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
		table.GetRows() != 3 || table.GetDeletedRows() != 3 || table.GetHeldRows() != 1 || !table.GetHeldUntil().AsTime().Equal(until) {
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
