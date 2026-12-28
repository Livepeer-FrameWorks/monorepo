package grpc

import (
	"context"
	"fmt"
	"slices"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
)

// TenantOutsideEraser erases one account in one system outside the services.
// The addresses belong to that account only. Repeating it is always safe.
type TenantOutsideEraser func(ctx context.Context, requestID, tenantID string, addresses []string) (*erasurepb.EraseTenantDataResponse, error)

// TenantAddressSource names the e-mail addresses a service holds for an account
// and no other, and counts those that another account also has.
type TenantAddressSource interface {
	ListTenantAddresses(ctx context.Context, tenantID string) (own []string, shared int64, err error)
}

// OutsideSystemNotInUse is the eraser of a system that is not configured.
func OutsideSystemNotInUse(_ context.Context, _, tenantID string, _ []string) (*erasurepb.EraseTenantDataResponse, error) {
	return erasureserver.OutsideResult{NotApplicable: true}.Response(tenantID), nil
}

// OutsideSystem is the eraser of a system that Commodore itself has access to.
func OutsideSystem(erase erasureserver.OutsideEraser) TenantOutsideEraser {
	return func(ctx context.Context, _, tenantID string, addresses []string) (*erasurepb.EraseTenantDataResponse, error) {
		result, err := erase(ctx, erasureserver.OutsideRequest{TenantID: tenantID, Emails: addresses})
		if err != nil {
			return nil, err
		}
		return result.Response(tenantID), nil
	}
}

// eraseTenantOutside erases the account in one outside system, unless something
// blocks the erasure as a whole.
func (s *CommodoreServer) eraseTenantOutside(ctx context.Context, claim tenantErasureClaim, erase TenantOutsideEraser) (*erasurepb.EraseTenantDataResponse, error) {
	blockers, err := s.erasureBlockers(ctx, claim.TenantID)
	if err != nil {
		return nil, fmt.Errorf("check what blocks the erasure: %w", err)
	}
	if len(blockers) > 0 {
		return &erasurepb.EraseTenantDataResponse{TenantId: claim.TenantID, WaitingFor: blockers}, nil
	}
	addresses, shared, err := s.tenantAddresses(ctx, claim.TenantID)
	if err != nil {
		return nil, err
	}
	result, err := erase(ctx, claim.RequestID, claim.TenantID, addresses)
	if err != nil {
		return nil, err
	}
	if shared > 0 && !result.GetNotApplicable() && slices.Contains(erasuresByAddress, claim.Service) {
		result.Unconfirmed = append(result.Unconfirmed, fmt.Sprintf("entries of e-mail addresses that another account also uses: %d", shared))
	}
	return result, nil
}

// tenantAddresses lists the sign-in and billing addresses of the account, and
// counts those that stay because another account uses them as well.
func (s *CommodoreServer) tenantAddresses(ctx context.Context, tenantID string) ([]string, int64, error) {
	queries := commodoredb.New(s.db)
	addresses, err := queries.ListTenantUserAddresses(ctx, tenantID)
	if err != nil {
		return nil, 0, fmt.Errorf("list the account's addresses: %w", err)
	}
	if s.billingAddresses == nil {
		return nil, 0, fmt.Errorf("purser must name the account's billing addresses")
	}
	billing, shared, err := s.billingAddresses.ListTenantAddresses(ctx, tenantID)
	if err != nil {
		return nil, 0, fmt.Errorf("ask purser for the account's billing addresses: %w", err)
	}
	addresses = append(addresses, billing...)
	slices.Sort(addresses)
	addresses = slices.Compact(addresses)
	others, err := queries.ListAddressesOfOtherTenants(ctx, commodoredb.ListAddressesOfOtherTenantsParams{TenantID: tenantID, Addresses: addresses})
	if err != nil {
		return nil, 0, fmt.Errorf("compare the account's addresses with other accounts: %w", err)
	}
	return slices.DeleteFunc(addresses, func(address string) bool { return slices.Contains(others, address) }), shared + int64(len(others)), nil
}
