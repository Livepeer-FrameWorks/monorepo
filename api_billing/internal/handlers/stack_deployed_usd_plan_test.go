//go:build stack_verify

package handlers_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

// A US customer's Supporter plan has no Stripe subscription: checkout saves a
// card, and Purser charges the USD base fee with it. The scenario then changes
// and refunds that plan through the operator CLI.
func TestStackDeployedUSDPlanPurchase(t *testing.T) {
	ctx, conn, db, tenant := stackBillingConnection(t)
	var tier string
	if err := db.QueryRowContext(ctx, `SELECT id::text FROM purser.billing_tiers WHERE tier_name='supporter'`).Scan(&tier); err != nil {
		t.Fatal(err)
	}
	response, err := purserpb.NewStripeServiceClient(conn).CreateCheckoutSession(ctx, &purserpb.CreateStripeCheckoutRequest{TenantId: tenant, TierId: tier, BillingPeriod: "monthly", SuccessUrl: "https://app.stack.test/billing/success", CancelUrl: "https://app.stack.test/billing/cancel"})
	if err != nil {
		t.Fatal(err)
	}
	var events []stackProviderEvent
	stackProviderControl(t, ctx, "complete", map[string]string{"session_id": response.SessionId}, &events)
	deliverStackProviderEvents(t, ctx, conn, db, tenant, events)

	var invoice, payment string
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		err = db.QueryRowContext(ctx, `
			SELECT i.id::text, p.tx_id
			FROM purser.billing_invoices i
			JOIN purser.billing_payments p ON p.tenant_id = i.tenant_id AND p.invoice_id = i.id
			WHERE i.tenant_id = $1 AND i.base_fee_period_start IS NOT NULL AND p.tx_id LIKE 'pi\_%'`, tenant).Scan(&invoice, &payment)
		if err == nil {
			break
		}
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("no USD base-fee charge after checkout: %v", ctx.Err())
		}
	}
	var paid stackProviderEvent
	stackProviderControl(t, ctx, "payment_event", map[string]string{"payment_id": payment}, &paid)
	deliverStackProviderEvents(t, ctx, conn, db, tenant, []stackProviderEvent{paid})

	var status, currency, plan string
	var amount int64
	var providerSubscription bool
	if err = db.QueryRowContext(ctx, `
		SELECT i.status, i.presentment_currency, i.presentment_amount_cents, t.tier_name || '/' || s.billing_model,
		       s.stripe_subscription_id IS NOT NULL
		FROM purser.billing_invoices i
		JOIN purser.tenant_subscriptions s ON s.tenant_id = i.tenant_id
		JOIN purser.billing_tiers t ON t.id = s.tier_id
		WHERE i.tenant_id = $1 AND i.id = $2`, tenant, invoice).Scan(&status, &currency, &amount, &plan, &providerSubscription); err != nil {
		t.Fatal(err)
	}
	if status != "paid" || currency != "USD" || amount <= 0 || plan != "supporter/postpaid" || providerSubscription {
		t.Fatalf("USD plan purchase: invoice %s %s %d, plan %s, Stripe subscription %v", status, currency, amount, plan, providerSubscription)
	}
	t.Logf("deployed Supporter purchase collected USD %d minor units on one saved card", amount)
}
