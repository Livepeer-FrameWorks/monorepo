package grpc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"frameworks/api_billing/internal/database/purserdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
)

// customerEraser deletes one customer at a payment provider. It reports false
// when the provider no longer had it.
type customerEraser func(ctx context.Context, customerID string) (bool, error)

func (s *PurserServer) outsideErasers() map[string]erasureserver.OutsideEraser {
	return map[string]erasureserver.OutsideEraser{
		"stripe": func(ctx context.Context, request erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
			const kept = "payments, invoices and refunds with the details they were made with, which Stripe keeps"
			client := s.stripeCustomers
			if client == nil {
				return s.eraseProviderCustomers(ctx, "stripe", kept, request.TenantID, nil, nil)
			}
			found, err := client.TenantCustomers(ctx, request.TenantID)
			if err != nil {
				return erasureserver.OutsideResult{}, err
			}
			return s.eraseProviderCustomers(ctx, "stripe", kept, request.TenantID, found, func(ctx context.Context, id string) (bool, error) {
				return client.EraseCustomer(ctx, request.TenantID, id)
			})
		},
		"mollie": func(ctx context.Context, request erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
			const kept = "payments and refunds with the details they were made with, which Mollie keeps"
			if s.mollieCustomers == nil {
				return s.eraseProviderCustomers(ctx, "mollie", kept, request.TenantID, nil, nil)
			}
			return s.eraseProviderCustomers(ctx, "mollie", kept, request.TenantID, nil, s.mollieCustomers.EraseCustomer)
		},
	}
}

// eraseProviderCustomers deletes the account's customers at one provider: those
// that Purser recorded and those the provider found. Purser's own rows stay.
func (s *PurserServer) eraseProviderCustomers(ctx context.Context, provider, kept, tenantID string, found []string, erase customerEraser) (erasureserver.OutsideResult, error) {
	var result erasureserver.OutsideResult
	recorded, err := purserdb.New(s.db).ListTenantProviderCustomers(ctx, purserdb.ListTenantProviderCustomersParams{TenantID: tenantID, Provider: provider, Found: found})
	if err != nil {
		return result, fmt.Errorf("list the customers at %s: %w", provider, err)
	}
	own, shared := found, []string{}
	for _, customer := range recorded {
		if customer.Shared {
			shared = append(shared, customer.CustomerID)
			continue
		}
		own = append(own, customer.CustomerID)
	}
	slices.Sort(own)
	own = slices.DeleteFunc(slices.Compact(own), func(id string) bool { return slices.Contains(shared, id) })
	if len(shared) > 0 {
		result.Unconfirmed = append(result.Unconfirmed, fmt.Sprintf("%s customers that another account also uses: %s", provider, strings.Join(shared, ", ")))
	}
	if erase == nil {
		if len(own) > 0 {
			result.NeedsConfirmation = true
			result.Unconfirmed = append(result.Unconfirmed, fmt.Sprintf("%s is no longer configured and may still hold the customers %s", provider, strings.Join(own, ", ")))
		}
		result.NotApplicable = len(recorded) == 0
		return result, nil
	}
	if len(recorded)+len(found) > 0 {
		result.Kept = []string{kept}
	}
	var failures []error
	for _, id := range own {
		deleted, eraseErr := erase(ctx, id)
		if eraseErr != nil {
			failures = append(failures, eraseErr)
		} else if deleted {
			result.Deleted++
		}
	}
	return result, errors.Join(failures...)
}

// billingAddresses names the addresses that Purser holds for the account, and
// which of them and of the candidates it holds for another one.
func (s *PurserServer) billingAddresses(ctx context.Context, tenantID string, candidates []string) (held, elsewhere []string, err error) {
	queries := purserdb.New(s.db)
	if held, err = queries.ListTenantBillingAddresses(ctx, purserdb.ListTenantBillingAddressesParams{TenantID: tenantID, Candidates: []string{}}); err != nil {
		return nil, nil, err
	}
	elsewhere, err = queries.ListTenantBillingAddresses(ctx, purserdb.ListTenantBillingAddressesParams{TenantID: tenantID, Elsewhere: true, Candidates: slices.Concat(held, candidates)})
	return held, elsewhere, err
}
