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

// TenantAddressSource names the e-mail addresses a service holds for an account,
// and which of them and of the candidates it holds for another one.
type TenantAddressSource interface {
	ListTenantAddresses(ctx context.Context, requestID, tenantID string, candidates []string) (held, elsewhere []string, err error)
}

// tenantAddressServices are the services besides Commodore that store addresses.
// An address can be a sign-in here and belong to another account there, so an
// outside system is called only after each of them answered.
var tenantAddressServices = []string{"navigator", "purser", "quartermaster"}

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

// eraseTenantOutside erases the account in one outside system.
func (s *CommodoreServer) eraseTenantOutside(ctx context.Context, claim tenantErasureClaim, erase TenantOutsideEraser) (*erasurepb.EraseTenantDataResponse, error) {
	addresses, shared, err := s.tenantAddresses(ctx, claim)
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

// tenantAddresses lists the addresses of the account that nobody else uses, and
// counts the others, which stay. It first collects what every service holds for
// the account, and then asks each about all of them.
func (s *CommodoreServer) tenantAddresses(ctx context.Context, claim tenantErasureClaim) (own []string, shared int, err error) {
	queries := commodoredb.New(s.dbFor(ctx))
	addresses, err := queries.ListTenantUserAddresses(ctx, claim.TenantID)
	if err != nil {
		return nil, 0, fmt.Errorf("list the account's addresses: %w", err)
	}
	ask := func(service string, candidates []string) (held, elsewhere []string, askErr error) {
		source := s.addressSources[service]
		if source == nil {
			return nil, nil, fmt.Errorf("%s must say which accounts use the addresses, and Commodore has no connection to it", service)
		}
		if held, elsewhere, askErr = source.ListTenantAddresses(ctx, claim.RequestID, claim.TenantID, candidates); askErr != nil {
			return nil, nil, fmt.Errorf("ask %s which accounts use the addresses: %w", service, askErr)
		}
		return held, elsewhere, nil
	}
	for _, service := range tenantAddressServices {
		held, _, askErr := ask(service, nil)
		if askErr != nil {
			return nil, 0, askErr
		}
		addresses = append(addresses, held...)
	}
	slices.Sort(addresses)
	addresses = slices.Compact(addresses)
	if len(addresses) == 0 {
		return nil, 0, nil
	}
	others, err := queries.ListAddressesOfOtherTenants(ctx, commodoredb.ListAddressesOfOtherTenantsParams{TenantID: claim.TenantID, Addresses: addresses})
	if err != nil {
		return nil, 0, fmt.Errorf("compare the account's addresses with other accounts: %w", err)
	}
	for _, service := range tenantAddressServices {
		_, elsewhere, askErr := ask(service, addresses)
		if askErr != nil {
			return nil, 0, askErr
		}
		others = append(others, elsewhere...)
	}
	own = slices.DeleteFunc(slices.Clone(addresses), func(address string) bool { return slices.Contains(others, address) })
	return own, len(addresses) - len(own), nil
}
