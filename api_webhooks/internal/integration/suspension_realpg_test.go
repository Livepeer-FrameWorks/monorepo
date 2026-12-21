//go:build schema_verify

package integration

import (
	"context"
	"testing"
	"time"

	"frameworks/api_webhooks/internal/consumer"
	"frameworks/api_webhooks/internal/delivery"
	"frameworks/api_webhooks/internal/ledger"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate/tenantstatetest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/topology"
)

// A suspended tenant's queue holds a due delivery, a later retry on another
// endpoint, and one another worker is sending. The first two are skipped and
// stay skipped after the tenant is unsuspended; the leased one keeps its
// lease. Another tenant's delivery still goes out.
func TestBosunSuspendedTenantBacklogIsSkipped_RealPG(t *testing.T) {
	db := startPostgres(t)
	ctx := context.Background()
	store := newStore(t, db)
	recv := newReceiver(t)
	handler := &consumer.Handler{Recorder: store}
	suspended, active := newTenant(), newTenant()
	due := createEndpoint(t, store, suspended, recv.server.URL+"/due")
	later := createEndpoint(t, store, suspended, recv.server.URL+"/later")
	leased := createEndpoint(t, store, suspended, recv.server.URL+"/leased")
	other := createEndpoint(t, store, active, recv.server.URL+"/other")
	backdateEndpoints(t, db)
	for _, tenant := range []string{suspended, active} {
		_, msg := streamLiveRecord(t, tenant, topology.TopicDomainEvents)
		if err := handler.Handle(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE bosun.webhook_deliveries SET next_attempt_at = now() + interval '1 hour' WHERE endpoint_id = $1`, later.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE bosun.webhook_deliveries SET lease_token = gen_random_uuid(), leased_until = now() + interval '1 hour' WHERE endpoint_id = $1`, leased.ID); err != nil {
		t.Fatal(err)
	}

	send := func(states *tenantstatetest.Reader) {
		t.Helper()
		worker := &delivery.Worker{Store: store, Tenants: states.Guard(), Sender: &delivery.Sender{HTTP: recv.testClient(t)}, Jitter: fixedJitter}
		claims, err := store.Claim(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range claims {
			worker.Process(c, time.Now().Add(ledger.Lease))
		}
	}
	send(new(tenantstatetest.Reader).Suspend(suspended))

	statusOf := func(endpointID, status string) int {
		return countRows(t, db, `SELECT count(*) FROM bosun.webhook_deliveries WHERE endpoint_id = $1 AND status = $2`, endpointID, status)
	}
	if statusOf(due.ID, "skipped") != 1 || statusOf(later.ID, "skipped") != 1 {
		t.Fatal("the suspended tenant's backlog was not skipped")
	}
	if statusOf(leased.ID, "pending") != 1 {
		t.Fatal("a delivery leased by another worker was taken from it")
	}
	if statusOf(other.ID, "succeeded") != 1 || recv.hits.Load() != 1 {
		t.Fatalf("receiver got %d requests, want only the active tenant's", recv.hits.Load())
	}

	if _, err := db.Exec(`UPDATE bosun.webhook_deliveries SET next_attempt_at = now() WHERE endpoint_id = $1`, later.ID); err != nil {
		t.Fatal(err)
	}
	send(new(tenantstatetest.Reader))
	if recv.hits.Load() != 1 {
		t.Fatalf("receiver got %d requests after the tenant was unsuspended, want no backlog", recv.hits.Load())
	}
}
