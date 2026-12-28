package stripe

import (
	"context"
	"fmt"

	"github.com/stripe/stripe-go/v85"
	"github.com/stripe/stripe-go/v85/customer"
	"github.com/stripe/stripe-go/v85/subscription"
)

// TenantCustomers returns the customers whose metadata names the tenant. A
// deleted customer is not among them.
func (c *Client) TenantCustomers(ctx context.Context, tenantID string) ([]string, error) {
	params := &stripe.CustomerSearchParams{}
	params.Context = ctx
	params.Query = fmt.Sprintf("metadata['tenant_id']:'%s'", tenantID)
	iter := customer.Search(params)
	var ids []string
	for iter.Next() {
		ids = append(ids, iter.Customer().ID)
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("search Stripe customers: %w", err)
	}
	return ids, nil
}

// EraseCustomer cancels the customer's subscriptions and deletes the customer
// with its payment methods. It reports false when Stripe no longer had it.
// Stripe keeps the payments and invoices.
func (c *Client) EraseCustomer(ctx context.Context, tenantID, id string) (bool, error) {
	get := &stripe.CustomerParams{}
	get.Context = ctx
	found, err := customer.Get(id, get)
	if stripeObjectMissing(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read Stripe customer %s: %w", id, err)
	}
	if found.Deleted {
		return false, nil
	}
	if owner := found.Metadata["tenant_id"]; owner != "" && owner != tenantID {
		return false, fmt.Errorf("stripe customer %s belongs to another account", id)
	}
	// Without a status the list leaves out cancelled subscriptions.
	list := &stripe.SubscriptionListParams{Customer: stripe.String(id)}
	list.Context = ctx
	iter := subscription.List(list)
	for iter.Next() {
		if err = c.CancelEstablishedSubscription(ctx, iter.Subscription().ID); err != nil {
			return false, err
		}
	}
	if err = iter.Err(); err != nil {
		return false, fmt.Errorf("list subscriptions of Stripe customer %s: %w", id, err)
	}
	del := &stripe.CustomerParams{}
	del.Context = ctx
	deleted, err := customer.Del(id, del)
	if stripeObjectMissing(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("delete Stripe customer %s: %w", id, err)
	}
	if !deleted.Deleted {
		return false, fmt.Errorf("stripe did not confirm that customer %s is deleted", id)
	}
	return true, nil
}
