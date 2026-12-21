package grpc

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	paidTenant   = "5eed0014-0000-4000-8000-000000000001"
	unpaidTenant = "5eed0014-0000-4000-8000-000000000002"
)

func paidTenantsOperator() context.Context {
	ctx := context.WithValue(context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "operator")
	return context.WithValue(ctx, ctxkeys.KeyPlatformOperator, true)
}

// The answer covers other tenants' payments, so neither a tenant asking about
// itself nor a malformed list reaches the database.
func TestAdminListPaidTenantsAdmitsOnlyOperators(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	server := &PurserServer{db: db, logger: logging.NewLogger()}
	tenantCtx := context.WithValue(context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyTenantID, paidTenant)
	for name, ctx := range map[string]context.Context{"no auth": context.Background(), "tenant": tenantCtx} {
		if _, denied := server.AdminListPaidTenants(ctx, &purserpb.AdminListPaidTenantsRequest{TenantIds: []string{paidTenant}}); status.Code(denied) != codes.PermissionDenied {
			t.Errorf("%s: call = %v, want PermissionDenied", name, denied)
		}
	}
	for name, ids := range map[string][]string{"none": nil, "not a UUID": {"x"}, "too many": make([]string, 1001)} {
		if _, invalid := server.AdminListPaidTenants(paidTenantsOperator(), &purserpb.AdminListPaidTenantsRequest{TenantIds: ids}); status.Code(invalid) != codes.InvalidArgument {
			t.Errorf("%s: call = %v, want InvalidArgument", name, invalid)
		}
	}
	mock.ExpectQuery("ListPaidTenants").WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow(paidTenant))
	resp, err := server.AdminListPaidTenants(paidTenantsOperator(), &purserpb.AdminListPaidTenantsRequest{TenantIds: []string{paidTenant, unpaidTenant, paidTenant}})
	if err != nil || len(resp.GetPaidTenantIds()) != 1 || resp.GetPaidTenantIds()[0] != paidTenant {
		t.Fatalf("paid tenants = %+v, %v", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
