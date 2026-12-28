//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"net"
	"testing"
	"time"

	"frameworks/api_tenants/internal/handlers"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// Every watched instance has its own writer, so a stalled instance table lets
// the health watches hold a whole pool. A request keeps its own connections and
// is answered meanwhile.
func TestStalledHealthWatchesLeaveRequestsTheirConnections_RealPG(t *testing.T) {
	seed, dsn := startQuartermasterDomainEventsRealPGWithDSN(t)
	ctx := t.Context()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	instances := grpc.NewServer()
	healthpb.RegisterHealthServer(instances, health.NewServer())
	go func() { _ = instances.Serve(listener) }()
	t.Cleanup(instances.Stop)
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatal("listener has no TCP address")
	}
	tenant := uuid.NewString()
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO quartermaster.tenants (id, name) VALUES ($1::uuid, 'Pool tenant')`, []any{tenant}},
		{`INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url) VALUES ('pool', 'Pool', 'edge', 'https://pool.example')`, nil},
		{`INSERT INTO quartermaster.services (service_id, name, plane, type, protocol) VALUES ('pool-service', 'Pool service', 'control', 'pool-service', 'grpc')`, nil},
		{`INSERT INTO quartermaster.service_instances (instance_id, cluster_id, service_id, protocol, advertise_host, port, status, health_status)
			SELECT 'pool-' || n, 'pool', 'pool-service', 'grpc', '127.0.0.' || n, $1, 'running', 'unknown' FROM generate_series(1, 40) AS n`, []any{address.Port}},
		{`UPDATE quartermaster.service_instances SET advertise_host = '127.0.0.1'`, nil},
	} {
		if _, err := seed.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatalf("%s: %v", statement.query, err)
		}
	}
	stall, err := seed.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stall.Rollback() }()
	if _, err = stall.ExecContext(ctx, `SELECT 1 FROM quartermaster.service_instances FOR UPDATE`); err != nil {
		t.Fatal(err)
	}

	foregroundCfg, backgroundCfg := database.TwoPoolConfigs()
	open := func(cfg database.Config) *sql.DB {
		db, openErr := sql.Open("postgres", dsn)
		if openErr != nil {
			t.Fatal(openErr)
		}
		t.Cleanup(func() { _ = db.Close() })
		db.SetMaxOpenConns(cfg.MaxOpenConns)
		return db
	}
	requests, workerPool := open(foregroundCfg), open(backgroundCfg)
	handlers.Init(requests, logging.NewLogger())
	handlers.SetBackgroundDB(workerPool)
	workers := fwserver.NewWorkers()
	t.Cleanup(func() {
		_ = stall.Rollback()
		stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		workers.Stop(stopCtx)
		handlers.SetBackgroundDB(nil)
	})
	handlers.StartHealthPoller(workers, handlers.HealthPollerConfig{
		PollIntervalSeconds: 3600, TimeoutMS: 1000, GRPCWatch: true, WatchRefreshSeconds: 1, WatchBackoffSeconds: 1, WatchDialTimeoutMS: 1000,
		TLS: func(string) handlers.HealthWatchTLS { return handlers.HealthWatchTLS{AllowInsecure: true} },
	})
	full := func() bool {
		return workerPool.Stats().InUse == backgroundCfg.MaxOpenConns || requests.Stats().InUse == foregroundCfg.MaxOpenConns
	}
	for deadline := time.Now().Add(20 * time.Second); !full(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the stalled watches hold %d request and %d worker connections; want a full pool", requests.Stats().InUse, workerPool.Stats().InUse)
		}
	}
	requestCtx, cancel := context.WithTimeout(context.WithValue(ctx, ctxkeys.KeyAuthType, "service"), 2*time.Second)
	defer cancel()
	server := NewQuartermasterServer(requests, logging.NewLogger(), nil, nil, nil, nil, nil)
	if _, err := server.GetTenant(requestCtx, &quartermasterpb.GetTenantRequest{TenantId: tenant}); err != nil {
		t.Fatalf("a request waited for a connection the health watches hold: %v", err)
	}
}
