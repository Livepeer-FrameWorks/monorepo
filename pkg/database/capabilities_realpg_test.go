//go:build schema_verify

package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
)

// The periscope-ingest PostgreSQL contract is a single executing probe that
// needs no schema, so an empty engine shows whether startup verification runs
// it: PostgreSQL grants the advisory lock, a Yugabyte cluster with advisory
// locks disabled refuses it.
const advisoryLockCapabilityService = "periscope-ingest"

func TestVerifyPostgresCapabilitiesExecutesProbes_RealPG(t *testing.T) {
	dsn := startPoolRealPG(t, "capability-probes")
	waitCapabilityEngine(t, dsn)
	db, err := Connect(Config{URL: dsn, ServiceName: advisoryLockCapabilityService}, logging.NewLogger())
	if err != nil {
		t.Fatalf("Connect with %s capabilities on PostgreSQL: %v", advisoryLockCapabilityService, err)
	}
	_ = db.Close()
}

// TestVerifyPostgresCapabilitiesExecutesProbes_RealYugabyte starts a dedicated
// engine, because the shared contract fixture runs with advisory locks enabled.
func TestVerifyPostgresCapabilitiesExecutesProbes_RealYugabyte(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	image, err := dockerpg.YugabyteImage()
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("fw-capability-probes-yb-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = dockerpg.CLI("rm", "-fv", name) })
	if output, runErr := dockerpg.Run("run", "-d", "--name", name, "--hostname", name, "-P", image,
		"bash", "-c", `exec bin/yugabyted start --background=false --ui=false --callhome=false --advertise_address="$(hostname -i)" --tserver_flags=ysql_yb_enable_advisory_locks=false`,
	); runErr != nil {
		t.Fatalf("docker run: %v\n%s", runErr, output)
	}
	deadline := time.Now().Add(3 * time.Minute)
	var port string
	for {
		port, err = dockerpg.DiscoverPublishedHostPort(name, "5433/tcp")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("discover YSQL port: %v", err)
		}
		time.Sleep(time.Second)
	}
	dsn := fmt.Sprintf("postgres://yugabyte@127.0.0.1:%s/yugabyte?sslmode=disable", port)
	waitCapabilityEngine(t, dsn)

	direct, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	var granted bool
	if err := direct.QueryRowContext(context.Background(), "SELECT pg_try_advisory_xact_lock(1)").Scan(&granted); err == nil {
		t.Fatalf("engine granted an advisory lock (%v); the fixture must run with advisory locks disabled", granted)
	}

	db, err := Connect(Config{URL: dsn, ServiceName: advisoryLockCapabilityService, PingTimeout: 30 * time.Second}, logging.NewLogger())
	if err == nil {
		_ = db.Close()
		t.Fatalf("Connect with %s capabilities accepted a Yugabyte cluster with advisory locks disabled", advisoryLockCapabilityService)
	}
	var capabilityErr *CapabilityError
	if !errors.As(err, &capabilityErr) || capabilityErr.Capability != "distributed ledger-worker locking" {
		t.Fatalf("Connect error = %v, want the distributed ledger-worker locking capability", err)
	}
}

// waitCapabilityEngine waits until the engine answers queries, without a
// service contract, so the verified connect that follows sees a ready engine.
func waitCapabilityEngine(t *testing.T, dsn string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		db, err := Connect(Config{URL: dsn, PingTimeout: 10 * time.Second}, logging.NewLogger())
		if err == nil {
			var one int
			err = db.QueryRowContext(context.Background(), "SELECT 1").Scan(&one)
			_ = db.Close()
			if err == nil {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("engine at %s never became ready: %v", strings.SplitN(dsn, "@", 2)[1], err)
		}
		time.Sleep(time.Second)
	}
}
