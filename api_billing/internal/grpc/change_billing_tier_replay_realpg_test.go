//go:build schema_verify

package grpc

import (
	"testing"

	"frameworks/api_billing/internal/handlers"
	billingstripe "frameworks/api_billing/internal/stripe"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// A downgrade commits and its reply is lost; a second admin keeps the plan. A
// re-send of the downgrade must not stage it again, while an immediate re-send
// of the choice that last committed still answers.
func TestChangeBillingTierRefusesAnOlderRequestAfterANewerChoice_RealPG(t *testing.T) {
	configureRPCTaxSupplier(t)
	db := startOperatorGrantDatabase(t)
	ctx := t.Context()
	tenant, paid, low := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	exec(`INSERT INTO purser.billing_tiers (id,tier_name,display_name,tier_level,base_price,currency,metering_enabled,stripe_price_id_monthly) VALUES
		($1::text::uuid,$1::text,'Paid',4,50,'EUR',false,'paid-price'),($2::text::uuid,$2::text,'Low',3,30,'EUR',false,'low-price')`, paid, low)
	exec(`INSERT INTO purser.tenant_subscriptions (billing_customer_type,billing_company,tenant_id,tier_id,status,billing_model,payment_method,stripe_customer_id,stripe_subscription_id,
		billing_name,billing_email,billing_address,presentment_currency,billing_period_start,billing_period_end,next_billing_date)
		VALUES ('business','Fixture Ltd',$1,$2,'active','postpaid','stripe','customer','subscription','Customer','billing@example.com',
		'{"street":"Street 1","city":"Leiden","postal_code":"2332ED","country":"NL"}','EUR',NOW()-INTERVAL '10 days',NOW()+INTERVAL '20 days',NOW()+INTERVAL '20 days')`, tenant, paid)
	logger := logging.NewLogger()
	stripeClient := billingstripe.NewClient(billingstripe.Config{SecretKey: "sk_test_fixture", Logger: logger})
	server := &PurserServer{db: db, logger: logger, tierReconciler: &assignTierReconciler{}, commodoreClient: &recordingCommodoreCache{},
		billing: handlers.NewService(db, logger, nil, nil, nil, stripeClient, nil)}
	change := func(tier, requestID string, expected int64) (*purserpb.ChangeBillingTierResponse, error) {
		return server.ChangeBillingTier(ctx, &purserpb.ChangeBillingTierRequest{
			TenantId: tenant, TierId: tier, RequestId: requestID, ExpectedPlanVersion: proto.Int64(expected),
		})
	}
	pendingTier := func() string {
		t.Helper()
		var pending string
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(pending_tier_id::text,'') FROM purser.tenant_subscriptions WHERE tenant_id=$1::text::uuid`, tenant).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		return pending
	}

	downgrade, err := change(low, "request-downgrade", 0)
	if err != nil || downgrade.GetPendingTierId() != low || downgrade.GetPlanChoiceVersion() != 1 {
		t.Fatalf("stage downgrade: %+v %v, want %s pending at version 1", downgrade, err, low)
	}
	// The reply was lost: the same request again repeats the committed choice.
	if again, againErr := change(low, "request-downgrade", 0); againErr != nil || again.GetPendingTierId() != low || again.GetPlanChoiceVersion() != 1 {
		t.Fatalf("re-send of the committed downgrade: %+v %v, want it repeated at version 1", again, againErr)
	}
	exec(`UPDATE purser.provider_webhook_inbox SET status='processed',processed_at=NOW() WHERE provider='tier_downgrade' AND headers->>'tenant_id'=$1`, tenant)

	keep, err := change(paid, "request-keep", 1)
	if err != nil || keep.GetMessage() != "Scheduled downgrade cancelled" || keep.GetPlanChoiceVersion() != 2 {
		t.Fatalf("second admin keeps the plan: %+v %v, want the downgrade cancelled at version 2", keep, err)
	}

	_, err = change(low, "request-downgrade", 0)
	if status.Code(err) != codes.FailedPrecondition || refusalReason(err) != RefusalPlanChanged {
		t.Fatalf("late re-send of the older downgrade = %v, want %s", err, RefusalPlanChanged)
	}
	if pending := pendingTier(); pending != "" {
		t.Fatalf("late re-send staged the downgrade again: pending=%s", pending)
	}
	if _, err = change(low, "request-other", 1); refusalReason(err) != RefusalPlanChanged {
		t.Fatalf("a new request against version 1 = %v, want %s", err, RefusalPlanChanged)
	}

	sub, err := server.GetSubscription(ctx, &purserpb.GetSubscriptionRequest{TenantId: tenant})
	if err != nil || sub.GetSubscription().GetPlanChoiceVersion() != 2 {
		t.Fatalf("subscription plan choice version = %+v %v, want 2", sub.GetSubscription(), err)
	}
}

func refusalReason(err error) string {
	st, _ := status.FromError(err)
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok {
			return info.GetReason()
		}
	}
	return ""
}
