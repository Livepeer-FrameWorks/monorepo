//go:build schema_verify

package integration

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"frameworks/api_webhooks/internal/consumer"
	"frameworks/api_webhooks/internal/delivery"
	"frameworks/api_webhooks/internal/ledger"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/topology"
)

// The delivery worker sends more webhooks at once than the service has
// connections, so a stalled table lets it hold a whole pool. A request keeps its
// own connections and is answered meanwhile.
func TestBosunStalledDeliveriesLeaveRequestsTheirConnections_RealPG(t *testing.T) {
	seed, dsn := startPostgresWithDSN(t)
	ctx := t.Context()
	recv := newReceiver(t)
	seedStore := newStore(t, seed)
	tenant := newTenant()
	// One endpoint has at most ledger.MaxInFlightPerEndpoint sends at once.
	const endpointCount = 7
	for range endpointCount {
		createEndpoint(t, seedStore, tenant, recv.server.URL)
	}
	backdateEndpoints(t, seed)
	handler := &consumer.Handler{Recorder: seedStore}
	for range ledger.MaxInFlightPerEndpoint {
		_, msg := streamLiveRecord(t, tenant, topology.TopicDomainEvents)
		if err := handler.Handle(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	stall, err := seed.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stall.Rollback() }()
	if _, err = stall.ExecContext(ctx, `LOCK TABLE bosun.webhook_endpoint_secrets IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}

	foregroundCfg, backgroundCfg := database.TwoPoolConfigs()
	open := func(cfg database.Config) *sql.DB {
		db, openErr := sql.Open("pgx", dsn)
		if openErr != nil {
			t.Fatal(openErr)
		}
		t.Cleanup(func() { _ = db.Close() })
		db.SetMaxOpenConns(cfg.MaxOpenConns)
		return db
	}
	requests, workerPool := open(foregroundCfg), open(backgroundCfg)
	workerCtx, stopWorker := context.WithCancel(ctx)
	worker := &delivery.Worker{Store: newStore(t, workerPool), Tenants: activeTenants(), Sender: &delivery.Sender{HTTP: recv.testClient(t)}, Jitter: fixedJitter}
	done := make(chan struct{})
	go func() { defer close(done); worker.Run(workerCtx) }()
	defer func() {
		_ = stall.Rollback()
		stopWorker()
		<-done
	}()
	for deadline := time.Now().Add(20 * time.Second); workerPool.Stats().InUse != backgroundCfg.MaxOpenConns; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the stalled deliveries hold %d connections; want a full pool of %d", workerPool.Stats().InUse, backgroundCfg.MaxOpenConns)
		}
	}
	requestCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	pending, err := newStore(t, requests).PendingDeliveries(requestCtx, tenant)
	if err != nil || len(pending) != endpointCount {
		t.Fatalf("a request waited for a connection the deliveries hold: %d endpoints, %v", len(pending), err)
	}
}
