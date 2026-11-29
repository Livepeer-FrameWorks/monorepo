package main

import (
	"context"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type tenantPrimaryUserReader interface {
	GetTenantPrimaryUser(ctx context.Context, tenantID string) (*commodorepb.GetTenantPrimaryUserResponse, error)
}

// tenantFreeTierEligible reports whether the tenant has a verified identity
// that may hold a Free account. Commodore answers NotFound for a tenant
// without users, which has no such identity; any other error means the lookup
// did not complete.
func tenantFreeTierEligible(ctx context.Context, users tenantPrimaryUserReader, tenantID string) (bool, error) {
	proof, err := users.GetTenantPrimaryUser(ctx, tenantID)
	if status.Code(err) == codes.NotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return proof.GetFreeTierEligible(), nil
}
