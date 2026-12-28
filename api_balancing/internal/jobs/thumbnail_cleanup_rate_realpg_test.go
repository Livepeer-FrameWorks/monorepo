//go:build schema_verify

package jobs

import (
	"context"
	"database/sql"
	"net/url"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/latencyproxy"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
)

// openDistantCleanupDB opens the baseline directly and through a proxy that costs roundTrip per statement.
func openDistantCleanupDB(t *testing.T, roundTrip time.Duration) (direct, distant *sql.DB) {
	t.Helper()
	schema, err := dbsql.Content.ReadFile("schema/foghorn.sql")
	if err != nil {
		t.Fatal(err)
	}
	direct, dsn, ok := dockerpg.OpenNativePostgresBaseline(t, "jobs", schema)
	if !ok {
		t.Skip("needs the native PostgreSQL fixture")
	}
	target, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := latencyproxy.Start(context.Background(), target.Host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	proxy.SetRoundTrip(roundTrip)
	target.Host = proxy.Address()
	cfg := database.DefaultConfig()
	cfg.URL = target.String()
	distant, err = database.Connect(cfg, logging.NewLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = distant.Close() })
	return direct, distant
}

// One replica 150 ms from its database clears a backlog of 350,000 attempts well within a day beside the versions live
// streams keep adding, and the storage cleanup worker deletes what that enqueues within the same day. Neither run logs
// a failure.
func TestThumbnailCleanupOutrunsLiveVersions_RealPG(t *testing.T) {
	const (
		roundTrip = 150 * time.Millisecond
		seeded    = 6_000
		// The backlog and one busy day: 350,000 attempts, and 30,000 new versions a day.
		backlog, inflowPerDay = 350_000, 30_000
		runsPerDay            = 24 * 60
	)
	direct, distant := openDistantCleanupDB(t, roundTrip)
	for _, statement := range []string{
		`INSERT INTO foghorn.thumbnail_task_assignment
   (attempt_id,tenant_id,asset_key,node_id,destination_cluster,status,version,claim_seq,expiry,publish_lease_token,superseded_at,deterministic_projected_at,backend_id)
   SELECT 'old-'||n,'tenant-1','asset-'||n%7,'node-1','cluster-a','published','old-'||n,4503599627370497+n,ts,'token-old-'||n,ts,ts,$1
   FROM (SELECT n, NOW()-INTERVAL '1 day'+n*INTERVAL '5 seconds' AS ts FROM generate_series(1,$2::int) n) s`,
		`INSERT INTO foghorn.thumbnail_task_assignment
   (attempt_id,tenant_id,asset_key,node_id,destination_cluster,status,version,claim_seq,expiry,publish_lease_token,backend_id)
   SELECT 'failed-'||n,'tenant-1','asset-'||n%7,'node-1','cluster-a','failed','failed-'||n,4503599637370497+n,NOW()-INTERVAL '1 day','token-failed-'||n,$1
   FROM generate_series(1,$2::int) n`,
	} {
		if _, err := direct.ExecContext(t.Context(), statement, testCellBackendID, seeded); err != nil {
			t.Fatal(err)
		}
	}
	for _, statement := range []string{
		`INSERT INTO foghorn.thumbnail_task_assignment
   (attempt_id,tenant_id,asset_key,node_id,destination_cluster,status,version,claim_seq,expiry,publish_lease_token,deterministic_projected_at,backend_id)
   SELECT DISTINCT 'head-'||asset_key,'tenant-1',asset_key,'node-1','cluster-a','published','head-'||asset_key,4503599647370497,
          NOW()+INTERVAL '10 minutes','token-head-'||asset_key,NOW(),backend_id
   FROM foghorn.thumbnail_task_assignment`,
		`INSERT INTO foghorn.thumbnail_active_pointer(asset_key,tenant_id,active_version,active_token)
   SELECT asset_key,tenant_id,attempt_id,publish_lease_token FROM foghorn.thumbnail_task_assignment WHERE attempt_id LIKE 'head-%'`,
		`INSERT INTO foghorn.thumbnail_task_object(attempt_id,file_name,staging_key,version_key,verified)
   SELECT a.attempt_id, f, 'thumbnails/'||a.asset_key||'/.staging/'||a.attempt_id||'/'||f,
          CASE WHEN a.status='published' THEN 'thumbnails/'||a.asset_key||'/v/'||a.publish_lease_token||'/'||f ELSE '' END, a.status='published'
   FROM foghorn.thumbnail_task_assignment a CROSS JOIN unnest(ARRAY['poster.jpg','sprite.jpg','sprite.vtt']) f`,
		`ANALYZE`,
	} {
		if _, err := direct.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	count := func(query string) (n int) {
		t.Helper()
		if err := direct.QueryRowContext(t.Context(), query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	logger, logged := logrustest.NewNullLogger()
	job := NewThumbnailRecoveryJob(ThumbnailRecoveryConfig{DB: distant, Logger: logger})
	started := time.Now()
	job.cleanup()
	elapsed := time.Since(started)
	superseded := seeded - count(`SELECT COUNT(*) FROM foghorn.thumbnail_task_assignment WHERE status='published' AND superseded_at IS NOT NULL`)
	failed := seeded - count(`SELECT COUNT(*) FROM foghorn.thumbnail_task_assignment WHERE status='failed'`)
	enqueued := count(`SELECT COUNT(*) FROM foghorn.staging_cleanup_queue`)

	if active := count(`SELECT COUNT(*) FROM foghorn.thumbnail_active_pointer p JOIN foghorn.thumbnail_task_object o ON o.attempt_id = p.active_version
		WHERE NOT EXISTS (SELECT 1 FROM foghorn.staging_cleanup_queue q WHERE q.object_key = o.version_key)`); active != 7*3 {
		t.Errorf("%d objects of active versions are kept, want all 21", active)
	}

	deleter := newCountingStagingDeleter()
	storageJob := NewStagingCleanupJob(StagingCleanupConfig{DB: distant, S3: deleter, Logger: logger, LocalBackendID: testCellBackendID})
	storageStarted := time.Now()
	storageJob.drain()
	storageElapsed := time.Since(storageStarted)
	deletedKeys := enqueued - count(`SELECT COUNT(*) FROM foghorn.staging_cleanup_queue`)
	t.Logf("one cleanup run took %s: %d superseded and %d failed attempts, %d objects enqueued; one storage run deleted %d in %s",
		elapsed.Round(time.Millisecond), superseded, failed, enqueued, deletedKeys, storageElapsed.Round(time.Millisecond))

	if elapsed > 30*time.Second {
		t.Errorf("a cleanup run took %s, want it well inside its interval", elapsed)
	}
	if perDay := superseded * runsPerDay; perDay < 2*(backlog+inflowPerDay) {
		t.Errorf("superseded attempts drain at %d a day, want at least twice a backlog of %d plus %d new ones", perDay, backlog, inflowPerDay)
	}
	if failed < 500 {
		t.Errorf("one run collected %d failed attempts, want the phases to share it", failed)
	}
	// Three objects a superseded version, and up to twelve keys for each of a tenth as many failed attempts.
	storageInterval := time.Minute + storageElapsed
	keysPerDay := deletedKeys * int(24*time.Hour/storageInterval)
	if keysToDelete := 3*(backlog+inflowPerDay) + 12*backlog/10; keysPerDay < 2*keysToDelete {
		t.Errorf("the storage worker deletes %d objects a day, want at least twice the %d a drained backlog enqueues", keysPerDay, keysToDelete)
	}
	for _, entry := range logged.AllEntries() {
		if entry.Level <= logrus.WarnLevel {
			t.Errorf("logged %s: %s %v", entry.Level, entry.Message, entry.Data)
		}
	}
}

// A cleanup pass that reaches its time budget with attempts left logs no failure; a statement the database refuses does.
func TestThumbnailCleanupLogsOnlyRealFailures_RealPG(t *testing.T) {
	direct, distant := openDistantCleanupDB(t, 300*time.Millisecond)
	if _, err := direct.ExecContext(t.Context(), `INSERT INTO foghorn.thumbnail_task_assignment
   (attempt_id,tenant_id,asset_key,node_id,destination_cluster,status,version,claim_seq,expiry,publish_lease_token,superseded_at,backend_id)
   SELECT 'old-'||n,'tenant-1','asset','node-1','cluster-a','published','old-'||n,4503599627370497+n,NOW(),'token-old-'||n,NOW()-INTERVAL '1 hour',$1
   FROM generate_series(1,500) n`, testCellBackendID); err != nil {
		t.Fatal(err)
	}
	logger, logged := logrustest.NewNullLogger()
	job := NewThumbnailRecoveryJob(ThumbnailRecoveryConfig{DB: distant, Logger: logger})
	job.recoverPass = func(ctx context.Context, db *sql.DB, now time.Time, limit int) (control.ThumbnailRecoveryPass, error) {
		short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		return control.RecoverStuckThumbnailAttemptsPass(short, db, now, limit)
	}
	warnings := func() (n int) {
		for _, entry := range logged.AllEntries() {
			if entry.Level <= logrus.WarnLevel {
				n++
			}
		}
		return n
	}
	job.cleanup()
	if n := warnings(); n != 0 {
		t.Fatalf("a pass that ran out of time logged %d failures: %v", n, logged.LastEntry().Data)
	}
	if _, err := direct.ExecContext(t.Context(), `ALTER TABLE foghorn.staging_cleanup_queue RENAME TO staging_cleanup_queue_gone`); err != nil {
		t.Fatal(err)
	}
	job.recoverPass, job.db = nil, direct
	job.cleanup()
	if warnings() == 0 {
		t.Fatal("a statement the database refuses was not logged")
	}
}
