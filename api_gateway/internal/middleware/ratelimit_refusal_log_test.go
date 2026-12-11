package middleware

import (
	"context"
	"net/http"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// Every 503 refusal of rated work names its reason in the log, so an operator
// can tell which check refused it.
func TestBillingStatusRefusalsAreLogged(t *testing.T) {
	rl := NewRateLimiter(RateLimitConfig{})
	defer rl.Stop()
	for name, tc := range map[string]struct {
		billing   fakeBillingChecker
		operation string
	}{
		"postpaid answer without a tier":                  {fakeBillingChecker{billingModel: "postpaid"}, "createClip"},
		"negative prepaid balance, unclassified mutation": {fakeBillingChecker{billingModel: "prepaid", isBalanceNegative: true}, "notARealOperation"},
	} {
		t.Run(name, func(t *testing.T) {
			logger, logs := logtest.NewNullLogger()
			decision := EvaluateAccess(context.Background(), AccessRequest{
				TenantID: "tenant-1", ClientIP: "10.0.0.1", Path: "/graphql",
				OperationName: tc.operation, OperationType: "mutation",
			}, rl, func(string) (int, int) { return 10, 2 }, tc.billing, nil, nil, nil, logger)
			if decision.Allowed || decision.Status != http.StatusServiceUnavailable {
				t.Fatalf("decision = %+v, want a 503 refusal", decision)
			}
			for _, entry := range logs.AllEntries() {
				if entry.Level <= logrus.WarnLevel && entry.Data["tenant_id"] == "tenant-1" && entry.Data["operation"] == tc.operation {
					return
				}
			}
			t.Fatalf("refusal %v logged nothing naming the tenant and operation", decision.Body["code"])
		})
	}
}
