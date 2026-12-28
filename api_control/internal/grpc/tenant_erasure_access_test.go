package grpc

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// No customer's session erases an account, not even its own. The mock refuses
// every query, so a refusal that came after a read would show another code.
func TestEraseTenantDataRefusesEveryCustomer(t *testing.T) {
	const tenantA, tenantB = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := (&CommodoreServer{db: db, logger: logging.NewLogger()}).tenantErasure(db)
	customer := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "user-b"), ctxkeys.KeyTenantID, tenantB)
	for _, tenant := range []string{tenantA, tenantB} {
		if _, err := server.EraseTenantData(customer, &erasurepb.EraseTenantDataRequest{TenantId: tenant, RequestId: tenantA}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("customer B's session for %s: %v, want PermissionDenied", tenant, err)
		}
	}
}

// Only an operator's session requests an erasure.
func TestAdminEraseTenantRefusesEveryCustomer(t *testing.T) {
	const tenantA, tenantB = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := &CommodoreServer{db: db, logger: logging.NewLogger()}
	customer := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "user-b"), ctxkeys.KeyTenantID, tenantB)
	for _, tenant := range []string{tenantA, tenantB} {
		if _, err := server.AdminEraseTenant(customer, &commodorepb.AdminEraseTenantRequest{TenantId: tenant, TenantName: "B", Reference: "T-1", VerificationMethod: "letter"}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("customer B's session for %s: %v, want PermissionDenied", tenant, err)
		}
	}
}

// Only a service learns whether an account is being erased, and which accounts
// are gone. Neither a customer nor an operator does, and nothing is read.
func TestErasureAuthorityRefusesEveryUserSession(t *testing.T) {
	const tenantA, tenantB = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	authority := erasureAuthority{server: &CommodoreServer{db: db, logger: logging.NewLogger()}}
	customer := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "user-b"), ctxkeys.KeyTenantID, tenantB)
	for name, caller := range map[string]context.Context{"customer B": customer, "an operator": context.WithValue(customer, ctxkeys.KeyPlatformOperator, true)} {
		for _, tenant := range []string{tenantA, tenantB} {
			if _, err := authority.ConfirmErasure(caller, &erasurepb.ConfirmErasureRequest{TenantId: tenant, RequestId: tenantA}); status.Code(err) != codes.PermissionDenied {
				t.Errorf("%s asks about %s: %v, want PermissionDenied", name, tenant, err)
			}
		}
		if _, err := authority.ListErasedTenants(caller, &erasurepb.ListErasedTenantsRequest{}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s lists the erased accounts: %v, want PermissionDenied", name, err)
		}
	}
}
