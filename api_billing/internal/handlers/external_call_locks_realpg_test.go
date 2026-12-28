//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/subscriptions"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/google/uuid"
)

// tenantFree reports whether a top-up or plan change could lock the tenant's
// subscription now.
func tenantFree(db *sql.DB, tenant string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var one int
	return db.QueryRowContext(ctx, `SELECT 1 FROM purser.tenant_subscriptions WHERE tenant_id=$1 FOR UPDATE NOWAIT`, tenant).Scan(&one)
}

// During an outage of the VAT service an upgrade rates the period it closes on
// retained evidence, and asks the service again. The tenant is free meanwhile.
func TestTierUpgradeAsksTheVATServiceWithoutHoldingTheTenant_RealPG(t *testing.T) {
	appconfigtest.Set(t, "WAIVE_USAGE_CHARGES", "false")
	db := startPurserUsageRealPG(t)
	ctx := t.Context()
	now := time.Now().UTC()
	start, end := now.Truncate(time.Hour).Add(-15*24*time.Hour), now.Truncate(time.Hour).Add(15*24*time.Hour)
	seedCompleteMetering(t, db, start, now.Truncate(5*time.Minute).Add(time.Hour))
	tenant := newPhaseTenant(t, db, "postpaid", start, end, 5000)
	wireAdvanceBilling(tenant.svc, tenant.jobs)
	tenant.receive(t, egressReport(tenant.id, uuid.NewString()+uuid.NewString()[:28], start.Add(2*time.Hour), 200))
	target := insertTierChangeTier(t, db, "200")
	payg, _ := splitTiers(t, db)
	country, _, hash, err := vatClaimKey("DE", "DE123456789")
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`UPDATE purser.tenant_subscriptions SET tier_id=$2 WHERE tenant_id=$1::uuid`, []any{tenant.id, payg}},
		{`UPDATE purser.tenant_subscriptions SET billing_customer_type='business', tax_id='DE123456789',
			billing_address='{"street":"Main1","city":"Berlin","postal_code":"10115","country":"DE"}' WHERE tenant_id=$1::uuid`, []any{tenant.id}},
		{`INSERT INTO purser.vat_validation_evidence(tenant_id,country_code,vat_number_hash,vat_number_masked,valid,request_date,checked_at,expires_at,raw_response)
			VALUES($1::uuid,$2,$3,'DE*',true,CURRENT_DATE-1,NOW()-INTERVAL '26 hours',NOW()-INTERVAL '2 hours','{}')`, []any{tenant.id, country, hash}},
	} {
		if _, err = db.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	var asked, held atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		asked.Add(1)
		if probeErr := tenantFree(db, tenant.id); probeErr != nil {
			held.Add(1)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(service.Close)
	appconfigtest.Set(t, "VIES_ENDPOINT", service.URL)

	var id string
	if err = database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		if _, lockErr := subscriptions.LockChange(ctx, tx, tenant.id, subscriptions.ChangePricing); lockErr != nil {
			return lockErr
		}
		var stageErr error
		id, stageErr = tenant.svc.StageTierUpgradeTx(ctx, tx, tenant.id, target, start, end)
		return stageErr
	}); err != nil {
		t.Fatal(err)
	}
	_, err = tenant.svc.ProcessTierUpgrade(ctx, tenant.id, id)
	t.Logf("upgrade: %v", err)
	if asked.Load() < 2 {
		t.Fatalf("the VAT service was asked %d times, want for the upgrade and for the period it closes", asked.Load())
	}
	if held.Load() != 0 {
		t.Fatalf("%d of %d questions to the VAT service held the tenant's subscription", held.Load(), asked.Load())
	}
}

type probingQuartermaster struct {
	phaseQuartermaster
	during  func()
	revoked int
}

func (q *probingQuartermaster) MaterializeClusterAccess(context.Context, *quartermasterpb.MaterializeClusterAccessRequest) error {
	q.during()
	return nil
}

func (q *probingQuartermaster) RevokeMaterializedClusterAccess(context.Context, *quartermasterpb.RevokeMaterializedClusterAccessRequest) error {
	q.revoked++
	return nil
}

// Quartermaster grants a paid cluster while the tenant's billing goes on. A
// checkout the customer withdrew meanwhile leaves neither subscription nor
// access, also when the callback is delivered again.
func TestClusterActivationGrantLeavesTheTenantFree_RealPG(t *testing.T) {
	for name, withdraw := range map[string]bool{"paid": false, "withdrawn meanwhile": true} {
		t.Run(name, func(t *testing.T) {
			db := startProviderReservationDatabase(t)
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Microsecond)
			tenant := newPhaseTenant(t, db, "postpaid", now.Add(-time.Hour), now.AddDate(0, 1, 0), 0)
			var intent string
			if err := db.QueryRowContext(ctx, `INSERT INTO purser.payment_provider_intents (tenant_id,provider,purpose,local_reference_type,status,currency,idempotency_key,provider_session_id)
				VALUES ($1,'stripe','cluster_subscription_checkout','cluster','pending','EUR','cluster-checkout','cs_1') RETURNING id::text`, tenant.id).Scan(&intent); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO purser.cluster_subscriptions (tenant_id,cluster_id,status,stripe_customer_id,checkout_session_id,intent_id)
				VALUES ($1,'marketplace','pending_payment','customer','cs_1',$2::uuid)`, tenant.id, intent); err != nil {
				t.Fatal(err)
			}
			qm := &probingQuartermaster{}
			qm.during = func() {
				if err := tenantFree(db, tenant.id); err != nil {
					t.Errorf("the tenant's billing waits for Quartermaster: %v", err)
				}
				if withdraw {
					q := purserdb.New(db)
					if rows, err := q.WithdrawPendingClusterCheckout(ctx, purserdb.WithdrawPendingClusterCheckoutParams{TenantID: tenant.id, ClusterID: "marketplace", IntentID: intent}); err != nil || rows != 1 {
						t.Errorf("withdraw: %d %v", rows, err)
					}
					if err := q.CancelClusterCheckoutIntent(ctx, purserdb.CancelClusterCheckoutIntentParams{TenantID: tenant.id, IntentID: intent}); err != nil {
						t.Error(err)
					}
				}
			}
			tenant.svc.qmClient = qm
			for range 2 {
				if err := tenant.svc.activateClusterSubscriptionFromStripe(ctx, tenant.id, "marketplace", "customer", "sub_1", "cs_1"); err != nil {
					t.Fatal(err)
				}
			}
			var state string
			if err := db.QueryRowContext(ctx, `SELECT status FROM purser.cluster_subscriptions WHERE tenant_id=$1`, tenant.id).Scan(&state); err != nil {
				t.Fatal(err)
			}
			if !withdraw && (state != "active" || qm.revoked != 0) {
				t.Fatalf("status=%s revoked=%d", state, qm.revoked)
			}
			if withdraw && (state != "cancelled" || qm.revoked != 2) {
				t.Fatalf("status=%s revoked=%d, want the withdrawn checkout cancelled without access", state, qm.revoked)
			}
		})
	}
}
