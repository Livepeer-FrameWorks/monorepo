//go:build schema_verify

package grpc

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

func openSizedPool(t *testing.T, dsn string, cfg database.Config) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	return db
}

// The media authority workers have more compile slots than the service has
// connections, so a stalled table lets them hold a whole pool. A person's
// request keeps its own connections and is answered meanwhile.
func TestStalledWorkersLeaveRequestsTheirConnections_RealPG(t *testing.T) {
	seed, dsn := startCommodoreRealPGWithDSN(t)
	ctx := t.Context()
	for _, lane := range []string{"event", "bulk", "ingest_revocation", "object_deadline", "tenant_deadline"} {
		for range 10 {
			tenant := uuid.NewString()
			if _, err := seed.ExecContext(ctx, `INSERT INTO commodore.media_authority_refresh_obligations
				(target_key, lane, tenant_id, target_kind, next_attempt_at, expires_at, last_reason, last_source_service, last_source_event_id)
				VALUES ('tenant:' || $1::text, $2, $1::uuid, 'tenant', NOW() - INTERVAL '1 minute', NOW() + INTERVAL '1 hour', 'test', 'commodore', $1::text)`, tenant, lane); err != nil {
				t.Fatal(err)
			}
		}
	}
	stall, err := seed.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stall.Rollback() }()
	if _, err = stall.ExecContext(ctx, `LOCK TABLE commodore.tenant_account_states IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}

	foregroundCfg, backgroundCfg := database.TwoPoolConfigs()
	requests, workerPool := openSizedPool(t, dsn, foregroundCfg), openSizedPool(t, dsn, backgroundCfg)
	owner := &tenantPlacementOwnerFixture{}
	server := &CommodoreServer{
		db: requests, backgroundDB: workerPool, logger: logrus.New(), authorityTenantSource: owner, authorityBillingSource: owner,
		mediaAuthorityKeyID: "pool", mediaAuthorityPrivateKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)),
		accountEmailKickFn: func() {},
	}
	workers := fwserver.NewWorkers()
	goBackground(workers, server.runMediaAuthorityWorkers)
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		workers.Stop(stopCtx)
	})
	full := func() bool {
		return workerPool.Stats().InUse == backgroundCfg.MaxOpenConns || requests.Stats().InUse == foregroundCfg.MaxOpenConns
	}
	for deadline := time.Now().Add(20 * time.Second); !full(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the stalled workers hold %d request and %d worker connections; want a full pool", requests.Stats().InUse, workerPool.Stats().InUse)
		}
	}
	requestCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := server.ForgotPassword(requestCtx, &commodorepb.ForgotPasswordRequest{Email: "someone@example.test"}); err != nil {
		t.Fatalf("a request waited for a connection the workers hold: %v", err)
	}
	if held := requests.Stats().InUse; held != 0 {
		t.Fatalf("the workers hold %d of the requests' connections", held)
	}
}
