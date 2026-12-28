//go:build schema_verify

package jobs

import (
	"database/sql"
	"fmt"
	"os/exec"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	_ "github.com/lib/pq"
)

func startRealPGForCleanup(t *testing.T) *sql.DB {
	t.Helper()
	conn, _ := startRealPGForCleanupWithDSN(t)
	return conn
}

// startRealPGForCleanupWithDSN is startRealPGForCleanup that also returns the database's DSN, for a test that opens
// its own connections to it.
func startRealPGForCleanupWithDSN(t *testing.T) (*sql.DB, string) {
	t.Helper()
	schema, err := dbsql.Content.ReadFile("schema/foghorn.sql")
	if err != nil {
		t.Fatalf("read foghorn.sql: %v", err)
	}
	if conn, dsn, ok := dockerpg.OpenNativePostgresBaseline(t, "jobs", schema); ok {
		return conn, dsn
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	name := fmt.Sprintf("fw-cleanup-realpg-%d", time.Now().UnixNano())
	run := dockerpg.CLI
	// Register cleanup BEFORE `docker run`: the name is fixed, and a run that times out (e.g. a slow image pull) may
	// still have created the container, so cleanup must be armed even if run returns an error. -v also removes the
	// container's anonymous data volume (the postgres image declares /var/lib/postgresql/data as a VOLUME); `rm -f`
	// alone leaks it until the Docker VM hits ENOSPC.
	t.Cleanup(func() { _, _ = run("rm", "-fv", name) })
	image, err := dockerpg.PostgresImage()
	if err != nil {
		t.Fatalf("resolve PostgreSQL test image: %v", err)
	}
	if out, err := dockerpg.Run("run", "-d", "--name", name, "-P", "-e", "POSTGRES_PASSWORD=harness", image); err != nil {
		t.Fatalf("docker run: %v\n%s", err, out)
	}
	port, err := dockerpg.DiscoverPublishedHostPort(name, "5432/tcp")
	if err != nil {
		t.Fatalf("%v", err)
	}
	dsn := fmt.Sprintf("postgres://postgres:harness@127.0.0.1:%s/postgres?sslmode=disable", port)
	conn, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := dockerpg.WaitReady(conn, name); err != nil {
		t.Fatalf("%v", err)
	}
	if _, err := conn.Exec(string(schema)); err != nil {
		t.Fatalf("apply foghorn.sql: %v", err)
	}
	return conn, dsn
}

// TestStaleFreezeCleanup_RealPG drives the ACTUAL production StaleFreezeCleanupJob.cleanup() against the
// real foghorn.sql schema and proves the multipart-vs-cleanup separation: a live multipart VOD ingest
// (in_progress, storage_location='pending', NO freeze identity) is NEVER touched, while a timed-out real
// freeze attempt (freezing + identity) is recovered to retryable 'failed' with its identity cleared.
func TestStaleFreezeCleanup_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	const tid = "11111111-1111-1111-1111-111111111111"

	// A multipart VOD upload: exactly the state CreateVodUpload writes, aged well past the stale window.
	if _, err := conn.Exec(`INSERT INTO foghorn.artifacts
		(artifact_hash, artifact_type, tenant_id, status, sync_status, storage_location, last_sync_attempt)
		VALUES ('mp', 'vod', $1::uuid, 'uploading', 'in_progress', 'pending', NOW() - INTERVAL '2 hours')`, tid); err != nil {
		t.Fatalf("seed multipart: %v", err)
	}
	// A real, timed-out freeze attempt (ready + freezing + identity + bound descriptor).
	if _, err := conn.Exec(`INSERT INTO foghorn.artifacts
		(artifact_hash, artifact_type, tenant_id, status, sync_status, storage_location, sync_request_id, sync_node_id, sync_object_key, last_sync_attempt)
		VALUES ('fz', 'vod', $1::uuid, 'ready', 'in_progress', 'freezing', 'reqF', 'nodeF', 'vod/tenant/fz/fz.mp4', NOW() - INTERVAL '2 hours')`, tid); err != nil {
		t.Fatalf("seed freeze: %v", err)
	}

	// Run the PRODUCTION cleanup with a 30-minute stale window.
	j := NewStaleFreezeCleanupJob(StaleFreezeCleanupConfig{DB: conn, Logger: logging.NewLogger(), StaleAfter: 30 * time.Minute})
	j.cleanup()

	scalar := func(q string) string {
		var s sql.NullString
		if err := conn.QueryRow(q).Scan(&s); err != nil {
			t.Fatalf("scalar %q: %v", q, err)
		}
		return s.String
	}
	if got := scalar(`SELECT sync_status||'/'||storage_location FROM foghorn.artifacts WHERE artifact_hash='mp'`); got != "in_progress/pending" {
		t.Fatalf("multipart upload must be untouched, got %q", got)
	}
	if got := scalar(`SELECT sync_status||'/'||storage_location||'/'||COALESCE(sync_request_id,'<null>') FROM foghorn.artifacts WHERE artifact_hash='fz'`); got != "failed/local/<null>" {
		t.Fatalf("timed-out freeze must be recovered to failed/local with cleared identity, got %q", got)
	}
	if got := scalar(`SELECT sync_object_key FROM foghorn.artifacts WHERE artifact_hash='fz'`); got != "vod/tenant/fz/fz.mp4" {
		t.Fatalf("recovered freeze must retain its descriptor for the next attempt, got %q", got)
	}
	// The abandoned attempt's staging object was DURABLY enqueued for deletion in the SAME transaction as
	// the reset (the StagingCleanupJob drains it) — recovery no longer leaks staging on a best-effort delete.
	wantKey := control.FreezeStagingKey("vod/tenant/fz/fz.mp4", "reqF")
	if got := scalar("SELECT object_key FROM foghorn.staging_cleanup_queue WHERE object_key = '" + wantKey + "'"); got != wantKey {
		t.Fatalf("recovery must enqueue the abandoned attempt's staging object %q, got %q", wantKey, got)
	}
}

// A backlog of abandoned uploads larger than one transaction can hold is recovered in one pass with the database far
// away, and an artifact another transaction holds is left for the next pass instead of being waited for.
func TestStaleFreezeCleanupRecoversALargeBacklog_RealPG(t *testing.T) {
	const backlog = 90
	conn := useDistantDatabase(t, 120*time.Millisecond)
	useControlS3Client(t, controlS3Stub{})
	if _, err := conn.Exec(`INSERT INTO foghorn.artifacts
		(artifact_hash, artifact_type, tenant_id, status, sync_status, storage_location, sync_request_id, sync_node_id, sync_object_key, last_sync_attempt)
		SELECT 'backlog-' || n, 'vod', $1::uuid, 'ready', 'in_progress', 'freezing', 'req-' || n, 'node', 'vod/tenant/' || n || '.mp4', NOW() - INTERVAL '2 hours'
		FROM generate_series(1, $2::int) AS n`, admissionJobTenant, backlog); err != nil {
		t.Fatalf("seed backlog: %v", err)
	}
	holder, err := conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.Exec(`SELECT 1 FROM foghorn.artifacts WHERE artifact_hash = 'backlog-1' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}

	job := NewStaleFreezeCleanupJob(StaleFreezeCleanupConfig{DB: control.GetDB(), Logger: logging.NewLogger()})
	started := time.Now()
	job.cleanup()
	elapsed := time.Since(started)

	var recovered, queued int
	if err := conn.QueryRow(`SELECT count(*) FROM foghorn.artifacts WHERE sync_status = 'failed' AND storage_location = 'local' AND sync_request_id IS NULL`).Scan(&recovered); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(`SELECT count(*) FROM foghorn.staging_cleanup_queue`).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if recovered != backlog-1 || queued != 4*(backlog-1) {
		t.Fatalf("one pass of %s recovered %d uploads and queued %d abandoned objects, want %d and %d", elapsed, recovered, queued, backlog-1, 4*(backlog-1))
	}
	t.Logf("recovered %d uploads in %s", recovered, elapsed.Round(time.Millisecond))
}
