package stripe

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	api "github.com/stripe/stripe-go/v85"
)

// disputedUpgradeBackend is a successful upgrade whose previous fee has disputes.
type disputedUpgradeBackend struct {
	*tierUpgradeBackend
	disputes []*api.Dispute
}

func (b *disputedUpgradeBackend) CallRaw(method, path, key string, body []byte, params *api.Params, out api.LastResponseSetter) error {
	if list, ok := out.(*api.DisputeList); ok {
		list.Data = b.disputes
		return nil
	}
	return b.tierUpgradeBackend.CallRaw(method, path, key, body, params, out)
}

// TestDisputeStatusDecidesRefundsAndUpgrades covers every dispute status Stripe documents, through both callers that
// stop for an open dispute. Only a won dispute and an inquiry that closed without becoming a dispute are over without
// returning money. The charge is 2000 and a lost dispute returned lost of it.
func TestDisputeStatusDecidesRefundsAndUpgrades(t *testing.T) {
	const lost = 500
	for _, tt := range []struct {
		statuses   []api.DisputeStatus
		wantRefund int64 // 0: checkout recovery refuses
		upgrades   bool
	}{
		{[]api.DisputeStatus{api.DisputeStatusWarningClosed}, 2000, true},
		{[]api.DisputeStatus{api.DisputeStatusWarningClosed, api.DisputeStatusWarningClosed}, 2000, true},
		{[]api.DisputeStatus{api.DisputeStatusWon}, 2000, true},
		{[]api.DisputeStatus{api.DisputeStatusWarningClosed, api.DisputeStatusWon}, 2000, true},
		{[]api.DisputeStatus{api.DisputeStatusLost}, 2000 - lost, false},

		// A closed inquiry never hides another dispute. Next to a lost one, a refund still needs a person.
		{[]api.DisputeStatus{api.DisputeStatusWarningClosed, api.DisputeStatusNeedsResponse}, 0, false},
		{[]api.DisputeStatus{api.DisputeStatusUnderReview, api.DisputeStatusWarningClosed}, 0, false},
		{[]api.DisputeStatus{api.DisputeStatusWarningClosed, api.DisputeStatusLost}, 0, false},
		{[]api.DisputeStatus{api.DisputeStatusLost, api.DisputeStatusWarningClosed}, 0, false},

		{[]api.DisputeStatus{api.DisputeStatusWarningNeedsResponse}, 0, false},
		{[]api.DisputeStatus{api.DisputeStatusWarningUnderReview}, 0, false},
		{[]api.DisputeStatus{api.DisputeStatusNeedsResponse}, 0, false},
		{[]api.DisputeStatus{api.DisputeStatusUnderReview}, 0, false},
		// Stripe does not say whether the customer already has the money of a prevented dispute.
		{[]api.DisputeStatus{api.DisputeStatusPrevented}, 0, false},
		// The SDK has no constants for these.
		{[]api.DisputeStatus{"appeal_needs_response"}, 0, false},
		{[]api.DisputeStatus{"appeal_under_review"}, 0, false},
		{[]api.DisputeStatus{"a_status_added_later"}, 0, false},
	} {
		names := make([]string, 0, len(tt.statuses))
		disputes := make([]*api.Dispute, 0, len(tt.statuses))
		for i, status := range tt.statuses {
			names = append(names, string(status))
			d := &api.Dispute{ID: "dispute-" + string(rune('a'+i)), Status: status, Amount: 2000, Currency: api.CurrencyEUR}
			if status == api.DisputeStatusLost {
				d.Amount = lost
			}
			disputes = append(disputes, d)
		}
		name := strings.Join(names, " and ")
		t.Run("refund/"+name, func(t *testing.T) {
			b := &checkoutRecoveryBackend{
				chargeOverride: &api.Charge{ID: "ch_reserved", Currency: api.CurrencyEUR, Amount: 2000, Disputed: true},
				disputes:       disputes,
			}
			installBackend(t, b)
			var result billing.CheckoutRecoveryResult
			err := NewClient(Config{SecretKey: "sk_test", Logger: logging.NewLogger()}).refundInvoicePayments(t.Context(), "in_reserved", "reservation", &result, "checkout", "intent")
			if tt.wantRefund == 0 {
				if err == nil || len(b.refundParams) != 0 {
					t.Fatalf("sent %d refunds with error %v, want none and a refusal", len(b.refundParams), err)
				}
				return
			}
			if err != nil || len(b.refundParams) != 1 || *b.refundParams[0].Amount != tt.wantRefund {
				t.Fatalf("sent %d refunds with error %v, want one of %d", len(b.refundParams), err, tt.wantRefund)
			}
			if result.ReturnedByChargeback {
				t.Fatal("counted the charge as returned by a chargeback")
			}
		})
		t.Run("upgrade/"+name, func(t *testing.T) {
			start, end := time.Now().Add(-15*24*time.Hour).Unix(), time.Now().Add(15*24*time.Hour).Unix()
			line := &api.InvoiceLineItem{
				ID: "paid-base", Amount: 2000, Currency: api.CurrencyEUR, Quantity: 1,
				Pricing: &api.InvoiceLineItemPricing{PriceDetails: &api.InvoiceLineItemPricingPriceDetails{Price: &api.Price{ID: "old"}}},
				Parent:  &api.InvoiceLineItemParent{SubscriptionItemDetails: &api.InvoiceLineItemParentSubscriptionItemDetails{Subscription: "sub", SubscriptionItem: "item"}},
				Period:  &api.Period{Start: start, End: end},
			}
			item := &api.SubscriptionItem{
				ID: "item", Quantity: 1, CurrentPeriodStart: start, CurrentPeriodEnd: end,
				Price: &api.Price{ID: "old", UnitAmount: 2000, Currency: api.CurrencyEUR, Product: &api.Product{ID: "prod_base"},
					Recurring: &api.PriceRecurring{Interval: api.PriceRecurringIntervalMonth, IntervalCount: 1}},
			}
			b := &disputedUpgradeBackend{disputes: disputes, tierUpgradeBackend: &tierUpgradeBackend{
				feeDisputed: true, basisLines: []*api.InvoiceLineItem{line},
				current: &api.Subscription{
					ID: "sub", Customer: &api.Customer{ID: "customer"}, Status: api.SubscriptionStatusActive,
					Metadata:      map[string]string{"tenant_id": "tenant"},
					LatestInvoice: &api.Invoice{ID: "paid-old", Status: api.InvoiceStatusPaid, AmountPaid: 2000},
					Items:         &api.SubscriptionItemList{Data: []*api.SubscriptionItem{item}},
				},
			}}
			installBackend(t, b)
			_, err := newStripeClient().UpgradeMonthlySubscription(t.Context(), billing.TierUpgradeRequest{
				ID: "upgrade", TenantID: "tenant", CustomerID: "customer", SubscriptionID: "sub", PriceID: "new-price",
				BaseCents: 5000, RequestedAt: time.Unix((start+end)/2, 0), OldPeriodEnd: time.Unix(end, 0),
			})
			if tt.upgrades {
				if err != nil || b.updates != 1 {
					t.Fatalf("made %d updates with error %v, want one", b.updates, err)
				}
			} else if !errors.Is(err, billing.ErrTierUpgradeRejected) || b.updates != 0 {
				t.Fatalf("made %d updates with error %v, want none and a rejection", b.updates, err)
			}
		})
	}
}
