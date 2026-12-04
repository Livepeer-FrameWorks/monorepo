package triggers

import (
	"errors"
	"testing"

	"frameworks/api_balancing/internal/control"
)

// A viewer of a stream whose owner is suspended, out of balance or otherwise
// denied is refused with that reason. A plain error is answered to MistServer
// as an unavailable handler, which players retry every second.
func TestBillingRefusalOfAViewerNamesItsReason(t *testing.T) {
	for name, tc := range map[string]struct {
		billing BillingStatus
		reason  string
	}{
		"owner suspended":      {BillingStatus{IsSuspended: true}, "owner_suspended"},
		"prepaid balance gone": {BillingStatus{BillingModel: "prepaid", IsBalanceNegative: true}, "payment_required"},
		"denied by authority":  {BillingStatus{State: BillingStatusDenied, DeniedReason: "operator_grant_expired"}, "operator_grant_expired"},
		"denied without cause": {BillingStatus{State: BillingStatusDenied}, "billing_denied"},
	} {
		t.Run(name, func(t *testing.T) {
			err := viewerBillingRefusal(tc.billing)
			var refusal *control.PlaybackRefusal
			if !errors.As(err, &refusal) || refusal.Reason != tc.reason {
				t.Fatalf("refusal = %v, want reason %q", err, tc.reason)
			}
		})
	}
	if err := viewerBillingRefusal(BillingStatus{BillingModel: "postpaid", IsBalanceNegative: true}); err != nil {
		t.Fatalf("postpaid owner refused: %v", err)
	}
	if err := viewerBillingRefusal(BillingStatus{}); err != nil {
		t.Fatalf("owner in good standing refused: %v", err)
	}
}
