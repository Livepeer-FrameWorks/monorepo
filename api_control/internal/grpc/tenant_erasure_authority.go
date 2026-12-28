package grpc

import (
	"context"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// confirmErasure confirms that this very request to erase the account is open,
// and returns what stands against it, for example that the account is open.
func (s *CommodoreServer) confirmErasure(ctx context.Context, requestID, tenantID string) ([]*erasurepb.ErasureBlocker, error) {
	open, err := commodoredb.New(s.dbFor(ctx)).IsAccountErasureOpen(ctx, commodoredb.IsAccountErasureOpenParams{TenantID: tenantID, ID: requestID})
	if err != nil {
		return nil, err
	}
	if !open {
		return nil, status.Error(codes.FailedPrecondition, "no such request to erase the account is open")
	}
	return s.erasureBlockers(ctx, tenantID)
}

// erasureAuthority tells the other services what Commodore owns: the closed
// state of accounts and the erasure requests.
type erasureAuthority struct {
	erasurepb.UnimplementedTenantErasureAuthorityServiceServer
	server *CommodoreServer
}

func (a erasureAuthority) ConfirmErasure(ctx context.Context, req *erasurepb.ConfirmErasureRequest) (*erasurepb.ConfirmErasureResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "service token required")
	}
	tenant, tenantErr := uuid.Parse(req.GetTenantId())
	request, requestErr := uuid.Parse(req.GetRequestId())
	if tenantErr != nil || requestErr != nil || tenant == uuid.Nil || request == uuid.Nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and request_id must be UUIDs")
	}
	blockers, err := a.server.confirmErasure(ctx, request.String(), tenant.String())
	if status.Code(err) == codes.FailedPrecondition {
		return nil, err
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read the erasure request: %v", err)
	}
	return &erasurepb.ConfirmErasureResponse{Blockers: blockers}, nil
}

func (a erasureAuthority) ListErasedTenants(ctx context.Context, _ *erasurepb.ListErasedTenantsRequest) (*erasurepb.ListErasedTenantsResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "service token required")
	}
	tenants, err := commodoredb.New(a.server.dbFor(ctx)).ListErasedTenants(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list the erased accounts: %v", err)
	}
	return &erasurepb.ListErasedTenantsResponse{TenantIds: tenants}, nil
}
