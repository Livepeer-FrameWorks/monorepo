//go:build schema_verify

package handlers

import (
	"testing"
	"time"
)

// A provider callback for a cluster checkout the customer withdrew, delivered
// after the unsubscribe, leaves the cluster cancelled; a later checkout of the
// same cluster still activates.
func TestWithdrawnClusterCheckoutNeverActivates_RealPG(t *testing.T) {
	db := startProviderReservationDatabase(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenant := newPhaseTenant(t, db, "postpaid", now.Add(-time.Hour), now.AddDate(0, 1, 0), 0)
	ctx := t.Context()
	var intent string
	if err := db.QueryRowContext(ctx, `INSERT INTO purser.payment_provider_intents (tenant_id,provider,purpose,local_reference_type,status,currency,idempotency_key,provider_session_id)
		VALUES ($1,'stripe','cluster_subscription_checkout','cluster','cancelled','EUR','withdrawn-cluster-checkout','cs_withdrawn') RETURNING id::text`, tenant.id).Scan(&intent); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO purser.cluster_subscriptions (tenant_id,cluster_id,status,stripe_customer_id,checkout_session_id,intent_id,stripe_subscription_status,cancelled_at)
		VALUES ($1,'marketplace','cancelled','customer','cs_withdrawn',$2::uuid,'incomplete_expired',NOW())`, tenant.id, intent); err != nil {
		t.Fatal(err)
	}
	clusterStatus := func() string {
		t.Helper()
		var state string
		if err := db.QueryRowContext(ctx, `SELECT status FROM purser.cluster_subscriptions WHERE tenant_id=$1 AND cluster_id='marketplace'`, tenant.id).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}

	if err := tenant.svc.activateClusterSubscriptionFromStripe(ctx, tenant.id, "marketplace", "customer", "sub_late", "cs_withdrawn"); err != nil {
		t.Fatalf("late activation: %v", err)
	}
	if state := clusterStatus(); state != "cancelled" {
		t.Fatalf("a withdrawn checkout activated the cluster: status %s", state)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO purser.payment_provider_intents (tenant_id,provider,purpose,local_reference_type,status,currency,idempotency_key,provider_session_id)
		VALUES ($1,'stripe','cluster_subscription_checkout','cluster','pending','EUR','new-cluster-checkout','cs_new')`, tenant.id); err != nil {
		t.Fatal(err)
	}
	if err := tenant.svc.activateClusterSubscriptionFromStripe(ctx, tenant.id, "marketplace", "customer", "sub_new", "cs_new"); err != nil {
		t.Fatalf("new checkout activation: %v", err)
	}
	if state := clusterStatus(); state != "active" {
		t.Fatalf("a new checkout after the withdrawal did not activate: status %s", state)
	}
}
