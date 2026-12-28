//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/yugabyte/pgx/v5"
	"github.com/yugabyte/pgx/v5/stdlib"
)

// statementTracer counts the statements a pool sends, each one round trip, and the rows they return or change.
type statementTracer struct{ statements, rows atomic.Int64 }

func (c *statementTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.statements.Add(1)
	return ctx
}

func (c *statementTracer) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	c.rows.Add(data.CommandTag.RowsAffected())
}

// openDistantPool opens a pool whose every round trip costs twice oneWay, with the statement mode of the service pools.
func openDistantPool(t *testing.T, dsn string, oneWay time.Duration) (*sql.DB, *statementTracer) {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config, err := pgx.ParseConfig(startLatencyProxy(t, u.Host, oneWay).dsn(t, dsn))
	if err != nil {
		t.Fatal(err)
	}
	config.DefaultQueryExecMode = pgx.QueryExecModeExec
	tracer := &statementTracer{}
	config.Tracer = tracer
	pool := sql.OpenDB(stdlib.GetConnector(*config))
	t.Cleanup(func() { _ = pool.Close() })
	return pool, tracer
}

// seedThumbnailHistory gives an asset superseded published attempts (one every five seconds, the newest superseded an
// hour ago), failed attempts past their settle window and one active attempt. A third of the superseded attempts never
// reached their projection; the others still carry a due reassert clock.
func seedThumbnailHistory(t *testing.T, conn *sql.DB, assetKey string, published, failed int) {
	t.Helper()
	backend := localBackendFingerprint()
	for _, statement := range []string{
		fmt.Sprintf(`INSERT INTO foghorn.thumbnail_task_assignment
   (attempt_id,tenant_id,asset_key,node_id,destination_cluster,status,version,claim_seq,expiry,updated_at,publish_lease_token,
    superseded_at,deterministic_projected_at,deterministic_reassert_at,backend_id)
   SELECT 'old-'||n,'tenant-1','%[1]s','node-1','cluster-a','published','old-'||n,4503599627370497+n,ts,ts,'token-old-'||n,
          ts, CASE WHEN n %% 3 > 0 THEN ts END, CASE WHEN n %% 3 > 0 THEN ts END,'%[2]s'
   FROM (SELECT n, NOW()-INTERVAL '1 hour'-(%[3]d-n)*INTERVAL '5 seconds' AS ts FROM generate_series(1,%[3]d) n) s`, assetKey, backend, published),
		fmt.Sprintf(`INSERT INTO foghorn.thumbnail_task_assignment
   (attempt_id,tenant_id,asset_key,node_id,destination_cluster,status,version,claim_seq,expiry,updated_at,publish_lease_token,backend_id)
   SELECT 'failed-'||n,'tenant-1','%[1]s','node-1','cluster-a','failed','failed-'||n,4503599637370497+n,ts,ts,
          CASE WHEN n %% 2 = 0 THEN 'token-failed-'||n END,'%[2]s'
   FROM (SELECT n, NOW()-INTERVAL '1 hour'-(%[3]d-n)*INTERVAL '30 seconds' AS ts FROM generate_series(1,%[3]d) n) s`, assetKey, backend, failed),
		fmt.Sprintf(`INSERT INTO foghorn.thumbnail_task_assignment
   (attempt_id,tenant_id,asset_key,node_id,destination_cluster,status,version,claim_seq,expiry,publish_lease_token,deterministic_projected_at,backend_id)
   VALUES ('head-%[1]s','tenant-1','%[1]s','node-1','cluster-a','published','head-%[1]s',4503599647370497,NOW()+INTERVAL '10 minutes','token-head',NOW(),'%[2]s')`, assetKey, backend),
		fmt.Sprintf(`INSERT INTO foghorn.thumbnail_task_object(attempt_id,file_name,staging_key,version_key,verified)
   SELECT a.attempt_id, f, 'thumbnails/%[1]s/.staging/'||a.attempt_id||'/'||f,
          CASE WHEN a.status='published' THEN 'thumbnails/%[1]s/v/'||a.publish_lease_token||'/'||f ELSE '' END, a.status='published'
   FROM foghorn.thumbnail_task_assignment a CROSS JOIN unnest(ARRAY['poster.jpg','sprite.jpg','sprite.vtt']) f
   WHERE a.asset_key='%[1]s'`, assetKey),
		fmt.Sprintf(`INSERT INTO foghorn.thumbnail_active_pointer(asset_key,tenant_id,active_version,active_token)
   VALUES ('%[1]s','tenant-1','head-%[1]s','token-head')`, assetKey),
		fmt.Sprintf(`INSERT INTO foghorn.thumbnail_claim_counter(asset_key,value) VALUES ('%s',4503599647370497)`, assetKey),
		`ANALYZE`,
	} {
		if _, err := conn.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("%.80s: %v", statement, err)
		}
	}
}

func countRows(t *testing.T, conn *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := conn.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// A cleanup pass costs the same few round trips and rows whatever the asset's history holds, and an upload of the same
// asset is neither dropped nor delayed by it.
func TestThumbnailCleanupCostIsIndependentOfHistory_RealPG(t *testing.T) {
	const (
		stream    = "thumb-history"
		published = 200_000
		failed    = 5_000
		batch     = 100
	)
	assetKey := liveTestStreamID(stream)
	conn, dsn := startRealPGWithDSN(t)
	setupLiveThumbnailNode(t, stream)
	seedThumbnailHistory(t, conn, assetKey, published, failed)

	cleaner, cost := openDistantPool(t, dsn, 75*time.Millisecond)
	if err := cleaner.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	cost.statements.Store(0)
	cost.rows.Store(0)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	started := time.Now()
	pass, err := RecoverStuckThumbnailAttemptsPass(ctx, cleaner, time.Now(), batch)
	t.Logf("pass took %s: %+v in %d round trips and %d rows, err=%.200v", time.Since(started).Round(time.Millisecond), pass, cost.statements.Load(), cost.rows.Load(), err)
	if err != nil {
		t.Errorf("a pass that leaves work for the next one reported an error: %.300v", err)
	}
	if pass.Collected != batch || pass.Discarded != batch || !pass.Backlog {
		t.Errorf("pass = %+v, want a full batch of superseded and of failed attempts", pass)
	}
	if n := cost.statements.Load(); n > 8 {
		t.Errorf("pass took %d round trips, want at most 8", n)
	}
	if n := cost.rows.Load(); n > 10 {
		t.Errorf("pass transferred %d rows, want at most 10", n)
	}

	// Live uploads of the same asset, on production-sized pools at the same distance, while cleanup runs without pause.
	foregroundCfg, backgroundCfg, _ := database.BulkheadConfigs()
	foreground, _ := openDistantPool(t, dsn, 75*time.Millisecond)
	background, _ := openDistantPool(t, dsn, 75*time.Millisecond)
	live, _ := openDistantPool(t, dsn, 75*time.Millisecond)
	foreground.SetMaxOpenConns(foregroundCfg.MaxOpenConns)
	background.SetMaxOpenConns(backgroundCfg.MaxOpenConns)
	live.SetMaxOpenConns(database.LivePoolConfig().MaxOpenConns)
	previousDB, previousBG, previousLive := db, bgDB, livePool
	SetDB(foreground)
	SetBackgroundDB(background)
	SetLiveDB(live)
	t.Cleanup(func() { SetDB(previousDB); SetBackgroundDB(previousBG); SetLiveDB(previousLive) })
	stop := make(chan struct{})
	var cleaning sync.WaitGroup
	cleaning.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			passCtx, passCancel := context.WithTimeout(context.Background(), 30*time.Second)
			if _, passErr := RecoverStuckThumbnailAttemptsPass(passCtx, background, time.Now(), batch); passErr != nil {
				t.Errorf("cleanup beside uploads: %.300v", passErr)
			}
			passCancel()
		}
	})
	const uploads = 5
	assigned := 0
	var slowest time.Duration
	for range uploads {
		uploadStarted := time.Now()
		if publishLiveThumbnails(stream, quietLogger()) {
			assigned++
		}
		slowest = max(slowest, time.Since(uploadStarted))
	}
	close(stop)
	cleaning.Wait()
	t.Logf("%d of %d uploads assigned beside cleanup, slowest publication %s", assigned, uploads, slowest.Round(time.Millisecond))
	if assigned != uploads {
		t.Errorf("%d of %d uploads were dropped while cleanup ran", uploads-assigned, uploads)
	}
	if slowest > 8*time.Second {
		t.Errorf("a publication took %s beside cleanup, want no wait on it", slowest)
	}
	if n := countRows(t, conn, `SELECT COUNT(*) FROM foghorn.thumbnail_task_assignment a JOIN foghorn.thumbnail_active_pointer p
		ON p.active_version = a.attempt_id WHERE a.asset_key = $1 AND a.attempt_id NOT LIKE 'head-%' AND a.deterministic_projected_at IS NOT NULL`, assetKey); n != 1 {
		t.Errorf("the last upload is not the projected active version")
	}

	// Every removed superseded version has its objects queued, and no object of the active version is.
	if missing := countRows(t, conn, `SELECT COUNT(*) FROM generate_series(1,$1::int) n CROSS JOIN unnest(ARRAY['poster.jpg','sprite.jpg','sprite.vtt']) f
		WHERE NOT EXISTS (SELECT 1 FROM foghorn.thumbnail_task_assignment a WHERE a.attempt_id = 'old-'||n)
		  AND NOT EXISTS (SELECT 1 FROM foghorn.staging_cleanup_queue q WHERE q.object_key = 'thumbnails/'||$2||'/v/token-old-'||n||'/'||f AND q.backend_id = $3)`,
		published, assetKey, localBackendFingerprint()); missing != 0 {
		t.Errorf("%d objects of removed versions were not queued for deletion", missing)
	}
	if live := countRows(t, conn, `SELECT COUNT(*) FROM foghorn.staging_cleanup_queue q JOIN foghorn.thumbnail_task_object o ON o.version_key = q.object_key
		JOIN foghorn.thumbnail_active_pointer p ON p.active_version = o.attempt_id`); live != 0 {
		t.Errorf("%d objects of the active version are queued for deletion", live)
	}
}

// The leased recovery phases and their backlog counts neither select displaced attempts nor read past them.
func TestThumbnailRecoverySelectionsLeaveDisplacedAttemptsUnread_RealPG(t *testing.T) {
	const assetKey = "thumb-displaced"
	conn, _ := startRealPGWithDSN(t)
	seedThumbnailHistory(t, conn, assetKey, 60_000, 10)
	// One connection, so its counters are flushed before they are read.
	conn.SetMaxOpenConns(1)
	read := func() int {
		if _, err := conn.ExecContext(t.Context(), `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatal(err)
		}
		return countRows(t, conn, `SELECT (SELECT SUM(seq_tup_read) FROM pg_stat_user_tables WHERE relname LIKE 'thumbnail_%')::bigint
			+ (SELECT SUM(idx_tup_read) FROM pg_stat_user_indexes WHERE relname LIKE 'thumbnail_%')::bigint`)
	}
	stale := time.Now().Add(-2 * time.Minute)
	for name, claim := range map[string]func(context.Context, *sql.DB, time.Time, time.Duration, int) ([]ClaimedRecoveryAttempt, error){
		"complete": ClaimStuckIncompleteThumbnailAttempts, "reproject": ClaimUnprojectedPublishedThumbnailAttempts, "reassert": ClaimDueReassertThumbnailAttempts,
	} {
		before := read()
		claimed, err := claim(t.Context(), conn, stale, time.Minute, 20)
		if err != nil {
			t.Fatal(err)
		}
		if rows := read() - before; rows > 200 {
			t.Errorf("%s claim read %d rows, want at most 200", name, rows)
		}
		if len(claimed) != 0 {
			t.Errorf("%s claimed %d displaced attempts", name, len(claimed))
		}
	}
	for name, count := range map[string]func(context.Context, *sql.DB, time.Time) (int, error){
		"incomplete": ThumbnailRecoveryBacklog, "unprojected": UnprojectedThumbnailRecoveryBacklog,
	} {
		before := read()
		if n, err := count(t.Context(), conn, stale); err != nil || n != 0 {
			t.Errorf("%s backlog = %d err=%v, want none", name, n, err)
		}
		if rows := read() - before; rows > 200 {
			t.Errorf("%s backlog count read %d rows, want at most 200", name, rows)
		}
	}
}
