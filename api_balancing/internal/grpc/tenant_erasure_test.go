package grpc

import (
	"context"
	"errors"
	"testing"

	"frameworks/api_balancing/internal/tenanterasure"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// No customer's session starts an erasure, not even of its own account, and the
// platform's own call reads only the account it names before it refuses an open
// one.
func TestEraseTenantMediaKeepsCustomersApart(t *testing.T) {
	const tenantA, tenantB = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := &FoghornGRPCServer{db: db, logger: logging.NewLogger()}
	request, unconfirmed := "33333333-3333-3333-3333-333333333333", error(nil)
	server.SetTenantEraser(&tenanterasure.Eraser{DB: db, Logger: server.logger, Confirm: func(_ context.Context, requestID, tenantID string) ([]*erasurepb.ErasureBlocker, error) {
		if requestID != request || tenantID != tenantA {
			t.Errorf("asked to confirm %s for %s", requestID, tenantID)
		}
		return nil, unconfirmed
	}})

	customer := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "user-b"), ctxkeys.KeyTenantID, tenantB)
	for _, tenant := range []string{tenantA, tenantB} {
		if _, err := server.EraseTenantMedia(customer, &foghornpb.EraseTenantMediaRequest{TenantId: tenant}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("customer B's session for %s: %v, want PermissionDenied", tenant, err)
		}
	}
	service := context.WithValue(t.Context(), ctxkeys.KeyAuthType, "service")
	// Without a row here the cell knows nothing of the account; Commodore does.
	for failure, want := range map[error]codes.Code{status.Error(codes.FailedPrecondition, "no request"): codes.FailedPrecondition, errors.New("offline"): codes.Unavailable} {
		unconfirmed = failure
		if _, err := server.EraseTenantMedia(service, &foghornpb.EraseTenantMediaRequest{RequestId: request, TenantId: tenantA}); status.Code(err) != want {
			t.Errorf("Commodore answers %v: %v, want %s", failure, err, want)
		}
	}
	unconfirmed = nil
	mock.ExpectQuery("GetTenantAuthorityForErasure").WithArgs(tenantA).
		WillReturnRows(sqlmock.NewRows([]string{"decision_reason", "expired"}).AddRow("", false))
	if _, err := server.EraseTenantMedia(service, &foghornpb.EraseTenantMediaRequest{RequestId: request, TenantId: tenantA}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("open account: %v, want FailedPrecondition", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// No customer's session erases an account, not even its own. The mock refuses
// every query, so a refusal that came after a read would show another code.
func TestEraseTenantDataRefusesEveryCustomer(t *testing.T) {
	const tenantA, tenantB = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := (&FoghornGRPCServer{db: db, logger: logging.NewLogger()}).tenantErasure()
	customer := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "user-b"), ctxkeys.KeyTenantID, tenantB)
	for _, tenant := range []string{tenantA, tenantB} {
		if _, err := server.EraseTenantData(customer, &erasurepb.EraseTenantDataRequest{TenantId: tenant, RequestId: tenantA}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("customer B's session for %s: %v, want PermissionDenied", tenant, err)
		}
	}
}
