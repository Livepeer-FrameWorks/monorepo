//go:build schema_verify

package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
)

// startPoolRealPG starts a PostgreSQL container and returns a DSN for it.
func startPoolRealPG(t *testing.T, prefix string) string {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	name := fmt.Sprintf("fw-%s-realpg-%d", prefix, time.Now().UnixNano())
	t.Cleanup(func() { _, _ = dockerpg.CLI("rm", "-fv", name) })
	image, err := dockerpg.PostgresImage()
	if err != nil {
		t.Fatal(err)
	}
	if output, runErr := dockerpg.Run("run", "-d", "--name", name, "-P", "-e", "POSTGRES_PASSWORD=harness", image); runErr != nil {
		t.Fatalf("docker run: %v\n%s", runErr, output)
	}
	port, err := dockerpg.DiscoverPublishedHostPort(name, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("postgres://postgres:harness@127.0.0.1:%s/postgres?sslmode=disable", port)
}

// connectPoolRealPG connects with cfg, retrying while the container starts.
func connectPoolRealPG(t *testing.T, cfg Config) PostgresConn {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		db, err := Connect(cfg, logging.NewLogger())
		if err == nil {
			t.Cleanup(func() { _ = db.Close() })
			return db
		}
		if time.Now().After(deadline) {
			t.Fatalf("connect: %v", err)
		}
		time.Sleep(time.Second)
	}
}

// TestPoolDiscardsConnectionsClosedByAnExpiredQuery_RealPG runs queries whose contexts end while the server is still
// working on them. pgx closes each such connection; the pool must discard it when it comes back rather than keep it
// idle, because every later caller that receives a closed connection spends one of its three attempts on it, and a
// caller that receives three in a row fails with driver.ErrBadConn.
func TestPoolDiscardsConnectionsClosedByAnExpiredQuery_RealPG(t *testing.T) {
	const size = 3
	db := connectPoolRealPG(t, Config{URL: startPoolRealPG(t, "pool-expired"), MaxOpenConns: size, MaxIdleConns: size, ConnMaxLifetime: time.Hour})

	var expired sync.WaitGroup
	for range size {
		expired.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			if _, err := db.ExecContext(ctx, "SELECT pg_sleep(30)"); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("query outliving its context returned %v, want context.DeadlineExceeded", err)
			}
		})
	}
	expired.Wait()
	if stats := db.Stats(); stats.Idle != 0 || stats.OpenConnections != 0 {
		t.Fatalf("pool kept connections pgx closed: %d idle of %d open", stats.Idle, stats.OpenConnections)
	}
	var one int
	if err := db.QueryRowContext(context.Background(), "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("query after the expired ones: %d, %v", one, err)
	}
}

// TestPoolRetiresConnectionsAtTheirOwnLifetime_RealPG keeps one pooled connection busy through Connect and proves the
// pool replaces it at the connection's own jittered lifetime, before ConnMaxLifetime, without failing a query.
func TestPoolRetiresConnectionsAtTheirOwnLifetime_RealPG(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	name := fmt.Sprintf("fw-pool-lifetime-realpg-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = dockerpg.CLI("rm", "-fv", name) })
	image, err := dockerpg.PostgresImage()
	if err != nil {
		t.Fatal(err)
	}
	if output, runErr := dockerpg.Run("run", "-d", "--name", name, "-P", "-e", "POSTGRES_PASSWORD=harness", image); runErr != nil {
		t.Fatalf("docker run: %v\n%s", runErr, output)
	}
	port, err := dockerpg.DiscoverPublishedHostPort(name, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	dsn := fmt.Sprintf("postgres://postgres:harness@127.0.0.1:%s/postgres?sslmode=disable&TimeZone=Europe%%2FAmsterdam", port)

	const maxLifetime = 8 * time.Second
	// The largest jitter retires the connection just after three quarters of ConnMaxLifetime.
	connectionLifetimeJitter = func() float64 { return 0.999 }
	t.Cleanup(func() { connectionLifetimeJitter = rand.Float64 })
	var db PostgresConn
	deadline := time.Now().Add(2 * time.Minute)
	for {
		db, err = Connect(Config{URL: dsn, MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: maxLifetime}, logging.NewLogger())
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("connect: %v", err)
		}
		time.Sleep(time.Second)
	}
	t.Cleanup(func() { _ = db.Close() })

	// Each physical connection must use UTC even when the DSN asks for a local
	// timezone; timestamp/timestamptz conversions represent UTC ledger instants.
	db.SetMaxOpenConns(2)
	firstConn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer firstConn.Close()
	secondConn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer secondConn.Close()
	for _, conn := range []*sql.Conn{firstConn, secondConn} {
		var zone string
		if err := conn.QueryRowContext(context.Background(), "SHOW TimeZone").Scan(&zone); err != nil {
			t.Fatal(err)
		}
		if zone != "UTC" {
			t.Fatalf("physical connection timezone=%s, want UTC", zone)
		}
	}
	if err := firstConn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := secondConn.Close(); err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)

	backend := func() int {
		t.Helper()
		var pid int
		if queryErr := db.QueryRowContext(context.Background(), "SELECT pg_backend_pid()").Scan(&pid); queryErr != nil {
			t.Fatalf("query on the pooled connection failed: %v", queryErr)
		}
		return pid
	}
	first := backend()
	opened := time.Now()
	for {
		time.Sleep(100 * time.Millisecond)
		if backend() != first {
			break
		}
		if time.Since(opened) > 2*maxLifetime {
			t.Fatalf("connection %d still served after %s", first, time.Since(opened))
		}
	}
	retiredAfter := time.Since(opened)
	want := maxLifetime * 3 / 4
	if retiredAfter < want-time.Second || retiredAfter >= maxLifetime-500*time.Millisecond {
		t.Fatalf("connection retired after %s, want about %s, before ConnMaxLifetime %s", retiredAfter, want, maxLifetime)
	}
}

// TestConnectionHoldsNameTheRoutineAndCaller_RealPG holds a pooled connection
// in a transaction from a goroutine twice: once on a connection the pool opens
// for it and once on that connection reused. Both holds are attributed to the
// goroutine's function, past the retry helper in this package, with their
// duration.
func TestConnectionHoldsNameTheRoutineAndCaller_RealPG(t *testing.T) {
	db := connectPoolRealPG(t, Config{URL: startPoolRealPG(t, "pool-holds"), MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: time.Hour})
	// Connect's probes have returned the only connection to the pool; close it
	// so the first hold opens a new one.
	db.SetMaxIdleConns(0)
	db.SetMaxIdleConns(1)

	const sleep = 1200 * time.Millisecond
	for range 2 {
		done := make(chan error, 1)
		go holdConnectionInTransaction(db, sleep, done)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}

	const site = "database.holdConnectionInTransaction"
	var got *ConnectionHold
	for _, hold := range ConnectionHolds(db) {
		if hold.Routine == site && hold.Caller == site {
			got = &hold
		}
	}
	if got == nil {
		t.Fatalf("no hold attributed to routine and caller %s; holds: %+v", site, ConnectionHolds(db))
	}
	if got.Holds != 2 || got.LongHolds != 2 {
		t.Fatalf("holds = %d, long holds = %d, want 2 and 2", got.Holds, got.LongHolds)
	}
	if got.Seconds < 2*sleep.Seconds() || got.Seconds > 2*sleep.Seconds()+2 {
		t.Fatalf("held for %.2f s, want about %.1f s", got.Seconds, 2*sleep.Seconds())
	}

	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	exposed := false
	for _, family := range families {
		if family.GetName() != "frameworks_database_connection_holds_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["routine"] == site && labels["caller"] == site && labels["pool"] == PoolPrimary {
				exposed = metric.GetCounter().GetValue() >= 2
			}
		}
	}
	if !exposed {
		t.Fatalf("frameworks_database_connection_holds_total does not expose the holds of %s", site)
	}
}

func holdConnectionInTransaction(db *sql.DB, sleep time.Duration, done chan<- error) {
	done <- WithRetryablePostgresTx(context.Background(), db, nil, func(tx *sql.Tx) error {
		_, err := tx.Exec("SELECT pg_sleep($1)", sleep.Seconds())
		return err
	})
}
