//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/handlers"
	billingstripe "frameworks/api_billing/internal/stripe"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/google/uuid"
	stripeapi "github.com/stripe/stripe-go/v85"
)

// tenantFree reports whether a top-up or plan change could lock the tenant's
// subscription now.
func tenantFree(db *sql.DB, tenant string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var one int
	return db.QueryRowContext(ctx, `SELECT 1 FROM purser.tenant_subscriptions WHERE tenant_id=$1 FOR UPDATE NOWAIT`, tenant).Scan(&one)
}

// heldUpgrade is a paid Stripe upgrade whose purchase waits at the provider
// until release.
type heldUpgrade struct {
	db               *sql.DB
	service          *handlers.Service
	server           *PurserServer
	fixture          *upgradeProviderFixture
	tenant, newTier  string
	entered, release chan struct{}
	mu               sync.Mutex
	refunds          int
}

func newHeldUpgrade(t *testing.T) *heldUpgrade {
	t.Helper()
	configureRPCTaxSupplier(t)
	h := &heldUpgrade{db: startOperatorGrantDatabase(t), tenant: uuid.NewString(), newTier: uuid.NewString(), entered: make(chan struct{}), release: make(chan struct{})}
	oldTier := uuid.NewString()
	start := time.Now().UTC().Add(-15 * 24 * time.Hour).Truncate(time.Second)
	end := start.Add(30 * 24 * time.Hour)
	h.fixture = &upgradeProviderFixture{tenant: h.tenant, oldTier: oldTier, start: start, end: end, stripeMetadata: map[string]string{"tenant_id": h.tenant, "tier_id": oldTier}}
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/refunds" {
			w.Header().Set("Content-Type", "application/json")
			body := map[string]any{"object": "list", "data": []any{}, "has_more": false}
			if r.Method == http.MethodPost {
				h.mu.Lock()
				h.refunds++
				h.mu.Unlock()
				body = map[string]any{"id": "refund", "status": "pending", "amount": 5000, "currency": "eur"}
			}
			_ = json.NewEncoder(w).Encode(body)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1/subscriptions/sub" {
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			if r.Form.Get("billing_cycle_anchor") == "now" {
				once.Do(func() { close(h.entered); <-h.release })
			}
		}
		h.fixture.serve(t, w, r)
	}))
	t.Cleanup(server.Close)
	oldBackend := stripeapi.GetBackend(stripeapi.APIBackend)
	stripeapi.SetBackend(stripeapi.APIBackend, stripeapi.GetBackendWithConfig(stripeapi.APIBackend, &stripeapi.BackendConfig{URL: stripeapi.String(server.URL), HTTPClient: server.Client(), MaxNetworkRetries: stripeapi.Int64(0)}))
	t.Cleanup(func() { stripeapi.SetBackend(stripeapi.APIBackend, oldBackend) })
	h.exec(t, `INSERT INTO purser.billing_tiers (id,tier_name,display_name,tier_level,base_price,currency,metering_enabled,stripe_price_id_monthly)
VALUES ($1::uuid,$1::text,'Old',2,20,'EUR',false,'old-price'),($2::uuid,$2::text,'New',3,50,'EUR',false,'new-price')`, oldTier, h.newTier)
	h.exec(t, `INSERT INTO purser.tenant_subscriptions (tenant_id,tier_id,status,billing_model,payment_method,stripe_customer_id,stripe_subscription_id,
billing_name,billing_email,billing_address,presentment_currency,billing_period_start,billing_period_end,next_billing_date)
VALUES ($1,$2,'active','postpaid','stripe','customer','sub','Customer','billing@example.com',
'{"street":"Street 1","city":"Leiden","postal_code":"2332ED","country":"NL"}','EUR',$3,$4,$4)`, h.tenant, oldTier, start, end)
	logger := logging.NewLogger()
	h.service = handlers.NewService(h.db, logger, nil, nil, nil, billingstripe.NewClient(billingstripe.Config{SecretKey: "sk_test_fixture", Logger: logger}), nil)
	handlers.NewJobManager(h.db, logger, nil, nil, nil, nil, h.service, nil, nil)
	h.server = &PurserServer{db: h.db, logger: logger, billing: h.service}
	return h
}

func (h *heldUpgrade) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := h.db.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// change requests the upgrade and returns once the provider has the purchase.
func (h *heldUpgrade) change(t *testing.T) (id string, answered chan error) {
	t.Helper()
	answered = make(chan error, 1)
	go func() {
		_, err := h.server.ChangeBillingTier(context.Background(), &purserpb.ChangeBillingTierRequest{TenantId: h.tenant, TierId: h.newTier})
		answered <- err
	}()
	select {
	case <-h.entered:
	case err := <-answered:
		t.Fatalf("the upgrade ended before the purchase: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the upgrade never reached the provider")
	}
	if err := h.db.QueryRowContext(t.Context(), `SELECT id::text FROM purser.subscription_tier_upgrades WHERE tenant_id=$1`, h.tenant).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id, answered
}

func (h *heldUpgrade) outcome(t *testing.T, id string) (state string, updates, refunds int) {
	t.Helper()
	row, err := purserdb.New(h.db).GetTierUpgrade(t.Context(), purserdb.GetTierUpgradeParams{TenantID: h.tenant, ID: id})
	if err != nil {
		t.Fatal(err)
	}
	h.fixture.mu.Lock()
	defer h.fixture.mu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	return row.State, h.fixture.updates, h.refunds
}

// While the provider works on an upgrade the tenant can top up and change its
// plan, and a second process does not buy the upgrade again.
func TestTierUpgradePurchaseLeavesTheTenantFree_RealPG(t *testing.T) {
	h := newHeldUpgrade(t)
	id, answered := h.change(t)
	if err := tenantFree(h.db, h.tenant); err != nil {
		t.Errorf("the tenant's billing waits for the provider: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	done, err := h.service.ProcessTierUpgrade(ctx, h.tenant, id)
	cancel()
	if done || err == nil {
		t.Errorf("a second process finished an upgrade whose purchase is under way: %v %v", done, err)
	}
	close(h.release)
	if err = <-answered; err != nil {
		t.Fatal(err)
	}
	if done, err = h.service.ProcessTierUpgrade(t.Context(), h.tenant, id); err != nil || !done {
		t.Fatalf("a finished upgrade answered %v %v", done, err)
	}
	if state, updates, refunds := h.outcome(t, id); state != "completed" || updates != 1 || refunds != 0 {
		t.Fatalf("state=%s purchases=%d refunds=%d, want one completed purchase", state, updates, refunds)
	}
}

// A process that ends between the purchase and its record leaves a purchase
// the next process finds and records, once the claim of the first has run out.
func TestTierUpgradePurchaseOutlivesItsProcess_RealPG(t *testing.T) {
	h := newHeldUpgrade(t)
	close(h.release)
	h.exec(t, `CREATE FUNCTION purser.lose_upgrade_receipt() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.state='provider_applied' THEN RAISE EXCEPTION 'process ended' USING ERRCODE='58000'; END IF;
 RETURN NEW;
END $$`)
	h.exec(t, `CREATE TRIGGER lose_upgrade_receipt BEFORE UPDATE ON purser.subscription_tier_upgrades FOR EACH ROW EXECUTE FUNCTION purser.lose_upgrade_receipt()`)
	id, answered := h.change(t)
	<-answered
	if state, updates, _ := h.outcome(t, id); state != "requested" || updates != 1 {
		t.Fatalf("state=%s purchases=%d, want an unrecorded purchase", state, updates)
	}
	h.exec(t, `DROP TRIGGER lose_upgrade_receipt ON purser.subscription_tier_upgrades`)
	h.exec(t, `UPDATE purser.subscription_tier_upgrades SET provider_call_id=gen_random_uuid(),provider_call_until=clock_timestamp()+INTERVAL '2 seconds' WHERE id=$1`, id)
	started := time.Now()
	done, err := h.service.ProcessTierUpgrade(t.Context(), h.tenant, id)
	if err != nil || !done {
		t.Fatalf("the next process answered %v %v", done, err)
	}
	if waited := time.Since(started); waited < time.Second {
		t.Errorf("the next process went on after %s, while the first could still be buying", waited)
	}
	if state, updates, refunds := h.outcome(t, id); state != "completed" || updates != 1 || refunds != 0 {
		t.Fatalf("state=%s purchases=%d refunds=%d, want the one purchase recorded", state, updates, refunds)
	}
}

// An account that closes during the purchase gets the money of a month it
// never received back, once.
func TestTierUpgradeBoughtWhileTheAccountClosesIsRefunded_RealPG(t *testing.T) {
	h := newHeldUpgrade(t)
	id, answered := h.change(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := purserdb.New(h.db).RecordTenantBillingClosure(ctx, purserdb.RecordTenantBillingClosureParams{TenantID: h.tenant, ClosedAt: time.Now().UTC(), EventID: uuid.NewString()}); err != nil {
		t.Errorf("the closure waited for the provider: %v", err)
	}
	time.Sleep(1100 * time.Millisecond) // The provider dates the new period in whole seconds.
	close(h.release)
	<-answered
	for range 2 {
		if done, err := h.service.ProcessTierUpgrade(t.Context(), h.tenant, id); done || err != nil {
			t.Fatalf("the upgrade of a closed account answered %v %v", done, err)
		}
	}
	if state, updates, refunds := h.outcome(t, id); state != "cancelled" || updates != 1 || refunds != 1 {
		t.Fatalf("state=%s purchases=%d refunds=%d, want one refunded purchase", state, updates, refunds)
	}
}

type probingQuartermaster struct {
	*commercialQuartermasterStub
	during  func()
	revoked int
}

func (q *probingQuartermaster) MaterializeClusterAccess(ctx context.Context, req *quartermasterpb.MaterializeClusterAccessRequest) error {
	q.during()
	return q.commercialQuartermasterStub.MaterializeClusterAccess(ctx, req)
}

func (q *probingQuartermaster) RevokeMaterializedClusterAccess(context.Context, *quartermasterpb.RevokeMaterializedClusterAccessRequest) error {
	q.revoked++
	return nil
}

// Quartermaster grants a cluster while the tenant's billing goes on. An account
// that closes meanwhile keeps neither the access nor a fee.
func TestClusterSubscriptionGrantLeavesTheTenantFree_RealPG(t *testing.T) {
	for _, closes := range []bool{false, true} {
		t.Run(fmt.Sprintf("closes=%v", closes), func(t *testing.T) {
			configureRPCTaxSupplier(t)
			db := startOperatorGrantDatabase(t)
			tenant, cluster, stub := seedMonthlyClusterCheckout(t, db)
			if _, err := db.ExecContext(t.Context(), `UPDATE purser.tenant_subscriptions SET presentment_currency='USD' WHERE tenant_id=$1`, tenant); err != nil {
				t.Fatal(err)
			}
			qm := &probingQuartermaster{commercialQuartermasterStub: stub}
			qm.during = func() {
				if err := tenantFree(db, tenant); err != nil {
					t.Errorf("the tenant's billing waits for Quartermaster: %v", err)
					return
				}
				if closes {
					if err := purserdb.New(db).RecordTenantBillingClosure(context.Background(), purserdb.RecordTenantBillingClosureParams{TenantID: tenant, ClosedAt: time.Now().UTC(), EventID: uuid.NewString()}); err != nil {
						t.Error(err)
					}
				}
			}
			server := &PurserServer{db: db, logger: logging.NewLogger(), quartermasterClient: qm}
			_, err := server.CreateClusterSubscription(t.Context(), &purserpb.CreateClusterSubscriptionRequest{TenantId: tenant, ClusterId: cluster})
			var subscriptions int
			if countErr := db.QueryRowContext(t.Context(), `SELECT count(*) FROM purser.cluster_subscriptions WHERE tenant_id=$1 AND status='active'`, tenant).Scan(&subscriptions); countErr != nil {
				t.Fatal(countErr)
			}
			if !closes && (err != nil || subscriptions != 1 || qm.revoked != 0) {
				t.Fatalf("subscribe: %v, active=%d revoked=%d", err, subscriptions, qm.revoked)
			}
			if closes {
				assertTenantRefusal(t, err, RefusalAccountClosed)
				if subscriptions != 0 || qm.revoked != 1 {
					t.Fatalf("a closed account has active=%d revoked=%d", subscriptions, qm.revoked)
				}
			}
		})
	}
}
