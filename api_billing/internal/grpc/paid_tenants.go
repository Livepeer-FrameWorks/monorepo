package grpc

import (
	"context"

	"frameworks/api_billing/internal/database/purserdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const paidTenantsMaxAsked = 1000

// AdminListPaidTenants answers which of the given tenants ever completed a
// payment. Only platform-operator JWTs may call it.
func (s *PurserServer) AdminListPaidTenants(ctx context.Context, req *purserpb.AdminListPaidTenantsRequest) (*purserpb.AdminListPaidTenantsResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	if n := len(req.GetTenantIds()); n == 0 || n > paidTenantsMaxAsked {
		return nil, status.Errorf(codes.InvalidArgument, "tenant_ids must have 1..%d entries", paidTenantsMaxAsked)
	}
	ids := make([]uuid.UUID, 0, len(req.GetTenantIds()))
	seen := make(map[uuid.UUID]bool, len(req.GetTenantIds()))
	for _, raw := range req.GetTenantIds() {
		id, err := uuid.Parse(raw)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "tenant_ids must be UUIDs")
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	paid, err := purserdb.New(s.db).ListPaidTenants(ctx, ids)
	if err != nil {
		s.logger.WithError(err).Error("Reading paid tenants failed")
		return nil, status.Error(codes.Internal, "paid tenants could not be read")
	}
	return &purserpb.AdminListPaidTenantsResponse{PaidTenantIds: paid}, nil
}
