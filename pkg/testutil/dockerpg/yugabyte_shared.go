package dockerpg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	// SharedYugabyteBaselinesEnv names the directory the contract fixture renders service baselines into:
	// <database>.sql holds the baseline with the database's layout applied, exactly as the release applies it to a
	// schema without tables (its indexes built non-concurrently), and
	// <database>.layout holds "colocated" or "distributed", the placement the release creates the database with.
	SharedYugabyteBaselinesEnv = "FRAMEWORKS_YUGABYTE_TEST_BASELINES"

	// SharedYugabyteLayoutEnv set to "distributed" creates every baseline database distributed, the shape a production
	// database keeps until it is relaid out, while it still receives the baseline with the declared layout applied, as
	// migrations reach such a database. Unset, each database is created in its declared layout.
	SharedYugabyteLayoutEnv = "FRAMEWORKS_YUGABYTE_TEST_LAYOUT"

	// SharedYugabyteBaselineApplyEnv names the path, inside the suite-owned engine container, of the yugabyte role's
	// yugabyte-apply-baseline.sh, which the fixture copies there so tests load baselines as the release applies them.
	SharedYugabyteBaselineApplyEnv = "FRAMEWORKS_YUGABYTE_TEST_BASELINE_APPLY"
)

// execSharedYugabyteAdmin runs one statement in the suite-owned engine's maintenance database.
func execSharedYugabyteAdmin(ctx context.Context, adminDSN, statement string) error {
	admin, err := sql.Open("postgres", adminDSN)
	if err != nil {
		return fmt.Errorf("open shared Yugabyte admin connection: %w", err)
	}
	defer admin.Close()
	_, err = admin.ExecContext(ctx, statement)
	return err
}

// OpenSharedYugabyteBaseline returns a database on the suite-owned Yugabyte engine holding the rendered baseline of
// database, created in its declared layout or as SharedYugabyteLayoutEnv selects. The boolean is false when the caller should retain its standalone-container
// fallback.
//
// A test process loads each baseline into a database once and hands it to its tests one at a time. Before a test
// receives a database that an earlier test used, the database's schema is compared with the one it had right after
// the load, every row is deleted with triggers disabled, and the rows and sequence positions the baseline itself left
// are restored. A database whose schema changed (DDL, ownership, grants) or whose test failed is never handed out
// again, so every test starts from the schema and data the baseline produces; it is dropped instead, because every
// tablet it keeps counts against the engine's tablet replica limit (a distributed baseline holds one per table and
// index). The databases a process still holds for reuse when it exits are dropped by run-go-contract-test.sh.
func OpenSharedYugabyteBaseline(t testing.TB, prefix, database string) (*sql.DB, bool) {
	t.Helper()
	db, _, ok := OpenSharedYugabyteBaselineWithDSN(t, prefix, database)
	return db, ok
}

// OpenSharedYugabyteBaselineWithDSN is OpenSharedYugabyteBaseline that also returns the database's DSN, for a test
// that opens its own connections to the same database.
func OpenSharedYugabyteBaselineWithDSN(t testing.TB, prefix, database string) (*sql.DB, string, bool) {
	t.Helper()
	return openSharedYugabyteBaseline(t, prefix, database, false)
}

// OpenSharedYugabyteColocatedBaseline is OpenSharedYugabyteBaseline for a colocated database in which every table of
// the baseline is colocated: the rendered baseline without its colocation opt-outs. A table the layout declares
// distributed can be moved into the parent tablet by a later layout, and a query whose answer depends on how the
// engine scans a colocated table is proven on that table here.
func OpenSharedYugabyteColocatedBaseline(t testing.TB, prefix, database string) (*sql.DB, bool) {
	t.Helper()
	db, _, ok := openSharedYugabyteBaseline(t, prefix, database, true)
	return db, ok
}

func openSharedYugabyteBaseline(t testing.TB, prefix, database string, everyTableColocated bool) (*sql.DB, string, bool) {
	t.Helper()
	baseDSN := strings.TrimSpace(os.Getenv(SharedYugabyteDSNEnv))
	if baseDSN == "" {
		return nil, "", false
	}
	poolKey := database
	if everyTableColocated {
		poolKey += "/every-table-colocated"
	}
	pool := sharedBaselinePool(poolKey)
	var entry *sharedBaselineDatabase
	for entry == nil {
		entry = pool.take()
		if entry == nil {
			entry = createSharedBaselineDatabase(t, baseDSN, prefix, database, everyTableColocated)
			break
		}
		if err := entry.reset(baseDSN); err != nil {
			t.Logf("dropping shared Yugabyte %s baseline database %s instead of reusing it: %v", database, entry.name, err)
			if dropErr := dropSharedYugabyteDatabase(baseDSN, entry.name); dropErr != nil {
				t.Errorf("drop shared Yugabyte test database %s: %v", entry.name, dropErr)
			}
			entry = nil
		}
	}
	db, err := sql.Open("postgres", entry.dsn)
	if err != nil {
		t.Fatalf("open shared Yugabyte test database %s: %v", entry.name, err)
	}
	if err := WaitReadyFor(db, strings.TrimSpace(os.Getenv(SharedYugabyteContainerEnv)), 90*time.Second); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close shared Yugabyte test database %s: %v", entry.name, err)
		}
		reusable, err := entry.unchanged(baseDSN)
		if err != nil {
			t.Errorf("inspect shared Yugabyte test database %s: %v", entry.name, err)
		}
		if reusable && !t.Failed() {
			pool.put(entry)
			return
		}
		if !t.Failed() {
			t.Logf("dropping shared Yugabyte %s baseline database %s: its schema changed during the test; the next test loads the baseline again", database, entry.name)
		}
		if err := dropSharedYugabyteDatabase(baseDSN, entry.name); err != nil {
			t.Errorf("drop shared Yugabyte test database %s: %v", entry.name, err)
		}
	})
	return db, entry.dsn, true
}

// dropSharedYugabyteDatabase ends every session on a database that will not be handed out again and drops it.
func dropSharedYugabyteDatabase(adminDSN, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin, err := sql.Open("postgres", adminDSN)
	if err != nil {
		return fmt.Errorf("open shared Yugabyte admin connection: %w", err)
	}
	defer admin.Close()
	if err = endSessions(ctx, admin, name); err != nil {
		return err
	}
	_, err = admin.ExecContext(ctx, "DROP DATABASE IF EXISTS "+name)
	return err
}

type sharedBaselineDatabasePool struct {
	mu   sync.Mutex
	idle []*sharedBaselineDatabase
}

var (
	sharedBaselinePoolsMu sync.Mutex
	sharedBaselinePools   = map[string]*sharedBaselineDatabasePool{}
)

func sharedBaselinePool(database string) *sharedBaselineDatabasePool {
	sharedBaselinePoolsMu.Lock()
	defer sharedBaselinePoolsMu.Unlock()
	pool := sharedBaselinePools[database]
	if pool == nil {
		pool = &sharedBaselineDatabasePool{}
		sharedBaselinePools[database] = pool
	}
	return pool
}

func (p *sharedBaselineDatabasePool) take() *sharedBaselineDatabase {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.idle) == 0 {
		return nil
	}
	entry := p.idle[len(p.idle)-1]
	p.idle = p.idle[:len(p.idle)-1]
	return entry
}

func (p *sharedBaselineDatabasePool) put(entry *sharedBaselineDatabase) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.idle = append(p.idle, entry)
}

// sharedBaselineDatabase is one loaded baseline database and what its baseline left in it.
type sharedBaselineDatabase struct {
	name           string
	dsn            string
	catalogVersion int64
	// schema fingerprints the definitions, ownership and grants the baseline load left (sharedBaselineSchemaQuery).
	schema string
	// tables lists every non-partition table; deleting from a partitioned parent empties its partitions.
	tables []string
	// restore reinserts the rows the baseline inserted and sets every sequence back to where the baseline left it.
	restore string
}

// renderedBaseline reads the layout-rewritten baseline and declared placement the fixture rendered for database.
func renderedBaseline(t testing.TB, database string) (string, bool) {
	t.Helper()
	dir := strings.TrimSpace(os.Getenv(SharedYugabyteBaselinesEnv))
	if dir == "" {
		t.Fatalf("%s is set without %s; run Yugabyte contracts through their make target so the fixture renders the release baselines", SharedYugabyteDSNEnv, SharedYugabyteBaselinesEnv)
	}
	baseline, err := os.ReadFile(filepath.Join(dir, database+".sql"))
	if err != nil {
		t.Fatalf("read rendered %s baseline: %v", database, err)
	}
	layout, err := os.ReadFile(filepath.Join(dir, database+".layout"))
	if err != nil {
		t.Fatalf("read rendered %s layout: %v", database, err)
	}
	switch placement := strings.TrimSpace(string(layout)); placement {
	case "colocated":
		return string(baseline), true
	case "distributed":
		return string(baseline), false
	default:
		t.Fatalf("rendered %s layout is %q, want colocated or distributed", database, placement)
		return "", false
	}
}

// colocationOptOut is the clause the layout rewrite appends to every CREATE TABLE of a distributed table
// (cli/pkg/provisioner RewriteDDLForLayout).
const colocationOptOut = " WITH (COLOCATION = false)"

func sharedBaselineLayout(t testing.TB, database string, everyTableColocated bool) (string, bool) {
	t.Helper()
	baseline, colocated := renderedBaseline(t, database)
	if everyTableColocated {
		if !colocated {
			t.Fatalf("the %s baseline is not rendered for a colocated database; its tables cannot all be colocated", database)
		}
		return strings.ReplaceAll(baseline, colocationOptOut, ""), true
	}
	switch override := strings.TrimSpace(os.Getenv(SharedYugabyteLayoutEnv)); override {
	case "":
		return baseline, colocated
	case "distributed":
		return baseline, false
	default:
		t.Fatalf("%s is %q, want distributed or unset", SharedYugabyteLayoutEnv, override)
		return "", false
	}
}

func createSharedBaselineDatabase(t testing.TB, baseDSN, prefix, database string, everyTableColocated bool) *sharedBaselineDatabase {
	t.Helper()
	baseline, colocated := sharedBaselineLayout(t, database, everyTableColocated)
	parsed, err := url.Parse(baseDSN)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		t.Fatalf("parse %s: %v", SharedYugabyteDSNEnv, err)
	}
	name := sharedYugabyteDatabaseName(prefix, os.Getpid(), sharedYugabyteDatabaseSequence.Add(1))
	statement := "CREATE DATABASE " + name
	if colocated {
		statement += " WITH COLOCATION = true"
	}
	started := time.Now()
	createCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if createErr := execSharedYugabyteAdmin(createCtx, baseDSN, statement); createErr != nil {
		t.Fatalf("create shared Yugabyte %s baseline database %s: %v", database, name, createErr)
	}
	parsed.Path = "/" + name
	entry := &sharedBaselineDatabase{name: name, dsn: parsed.String()}
	db, err := sql.Open("postgres", entry.dsn)
	if err != nil {
		t.Fatalf("open shared Yugabyte test database %s: %v", name, err)
	}
	defer db.Close()
	if err := WaitReadyFor(db, strings.TrimSpace(os.Getenv(SharedYugabyteContainerEnv)), 90*time.Second); err != nil {
		t.Fatal(err)
	}
	// The role's apply script sends the baseline one statement at a time and runs the file again when a statement
	// fails with 40001 or 40P01. As one multi-statement query the baseline runs in a single implicit transaction that
	// YugabyteDB cannot retry, and the colocated foghorn baseline sent that way failed with 40001 on every attempt on
	// the pinned engine.
	container := strings.TrimSpace(os.Getenv(SharedYugabyteContainerEnv))
	applyScript := strings.TrimSpace(os.Getenv(SharedYugabyteBaselineApplyEnv))
	if applyScript == "" {
		t.Fatalf("%s is set without %s; run Yugabyte contracts through their make target", SharedYugabyteDSNEnv, SharedYugabyteBaselineApplyEnv)
	}
	const stageAndApply = `file="/tmp/frameworks-baseline-$1.sql"; cat >"$file" || exit 1; sh "$0" ysqlsh "$file" -h "$2" -U yugabyte -d "$1"; status=$?; rm -f "$file"; exit $status`
	replayStarted := time.Now()
	replayCtx, cancelReplay := context.WithTimeout(t.Context(), 5*time.Minute)
	out, replayErr := runDockerStdin(replayCtx, baseline, "exec", "-i", container, "sh", "-c", stageAndApply, applyScript, name, container)
	replayTimeout := replayCtx.Err()
	cancelReplay()
	replayDuration := time.Since(replayStarted).Round(time.Millisecond)
	if replayErr != nil {
		t.Fatalf("apply rendered %s baseline to %s after %s: %v\n%s", database, name, replayDuration, errors.Join(replayErr, replayTimeout), out)
	}
	t.Logf("applied rendered %s baseline in %s", database, replayDuration)
	// The engine's auto-analyze service, on as in production, would otherwise spend the next minutes analyzing every
	// table and catalog the load wrote, conflicting with the resets between tests (16 s each instead of 1 s for the
	// purser baseline) and raising the catalog version as each pass lands.
	if _, err := db.ExecContext(context.Background(), "ANALYZE"); err != nil {
		t.Fatalf("analyze %s baseline in %s: %v", database, name, err)
	}
	if err := entry.capture(db); err != nil {
		t.Fatalf("record %s baseline state in %s: %v", database, name, err)
	}
	t.Logf("loaded the %s baseline into shared Yugabyte database %s in %s", database, name, time.Since(started).Round(time.Millisecond))
	return entry
}

const sharedBaselineTablesQuery = `SELECT format('%I.%I', n.nspname, c.relname)
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p')
  AND NOT c.relispartition
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND n.nspname NOT LIKE 'pg_toast%'
  AND n.nspname NOT LIKE 'pg_temp%'
ORDER BY 1`

const sharedBaselineColumnsQuery = `SELECT quote_ident(attname)
FROM pg_attribute
WHERE attrelid = $1::regclass AND attnum > 0 AND NOT attisdropped AND attgenerated = ''
ORDER BY attnum`

const sharedBaselineSequencesQuery = `SELECT format('%I.%I', schemaname, sequencename) FROM pg_sequences ORDER BY 1`

const sharedBaselineCatalogVersionQuery = `SELECT v.current_version
FROM pg_yb_catalog_version v
JOIN pg_database d ON d.oid = v.db_oid
WHERE d.datname = $1`

// sharedBaselineSchemaQuery fingerprints what a test could change in a database's schema: namespaces, relations,
// columns and their defaults, constraints, indexes, triggers, rules, views, policies, routines, types, sequence
// definitions, inheritance, ownership, grants and default privileges. It leaves out what ANALYZE writes (pg_statistic,
// reltuples, relpages) and every object identifier, so statistics and catalog version churn read as unchanged.
const sharedBaselineSchemaQuery = `WITH ns AS (
  SELECT oid FROM pg_namespace
  WHERE nspname NOT IN ('pg_catalog', 'information_schema') AND nspname NOT LIKE 'pg_toast%' AND nspname NOT LIKE 'pg_temp%'
), rel AS (
  SELECT oid FROM pg_class WHERE relnamespace IN (SELECT oid FROM ns)
), items(item) AS (
  SELECT concat_ws('|', 'n', nspname, pg_get_userbyid(nspowner), nspacl) FROM pg_namespace WHERE oid IN (SELECT oid FROM ns)
  UNION ALL
  SELECT concat_ws('|', 'c', oid::regclass, relkind, relpersistence, pg_get_userbyid(relowner), relacl, reloptions,
    relrowsecurity, relforcerowsecurity, relispartition, pg_get_expr(relpartbound, oid),
    CASE WHEN relkind = 'p' THEN pg_get_partkeydef(oid) END, CASE WHEN relkind IN ('v', 'm') THEN pg_get_viewdef(oid) END)
  FROM pg_class WHERE oid IN (SELECT oid FROM rel)
  UNION ALL
  SELECT concat_ws('|', 'a', a.attrelid::regclass, a.attnum, a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull,
    a.attisdropped, a.attidentity, a.attgenerated, a.attcollation::regcollation, a.attacl, pg_get_expr(d.adbin, d.adrelid))
  FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
  WHERE a.attnum > 0 AND a.attrelid IN (SELECT oid FROM rel)
  UNION ALL
  SELECT concat_ws('|', 'k', conrelid::regclass, contypid::regtype, conname, condeferrable, condeferred, convalidated,
    pg_get_constraintdef(oid))
  FROM pg_constraint WHERE connamespace IN (SELECT oid FROM ns)
  UNION ALL
  SELECT concat_ws('|', 'i', indexrelid::regclass, pg_get_indexdef(indexrelid), indisvalid, indisready)
  FROM pg_index WHERE indrelid IN (SELECT oid FROM rel)
  UNION ALL
  SELECT concat_ws('|', 't', tgrelid::regclass, tgname, tgenabled, pg_get_triggerdef(oid))
  FROM pg_trigger WHERE NOT tgisinternal AND tgrelid IN (SELECT oid FROM rel)
  UNION ALL
  SELECT concat_ws('|', 'r', ev_class::regclass, rulename, ev_enabled, pg_get_ruledef(oid))
  FROM pg_rewrite WHERE rulename <> '_RETURN' AND ev_class IN (SELECT oid FROM rel)
  UNION ALL
  SELECT concat_ws('|', 'pol', polrelid::regclass, polname, polcmd, polpermissive, polroles::regrole[],
    pg_get_expr(polqual, polrelid), pg_get_expr(polwithcheck, polrelid))
  FROM pg_policy WHERE polrelid IN (SELECT oid FROM rel)
  UNION ALL
  SELECT concat_ws('|', 'p', oid::regprocedure, prokind, pg_get_userbyid(proowner), proacl, prosecdef, provolatile,
    proisstrict, proparallel, proconfig, prorettype::regtype, md5(prosrc))
  FROM pg_proc WHERE pronamespace IN (SELECT oid FROM ns)
  UNION ALL
  SELECT concat_ws('|', 'y', oid::regtype, typtype, pg_get_userbyid(typowner), typacl, typbasetype::regtype, typnotnull,
    typdefault)
  FROM pg_type WHERE typnamespace IN (SELECT oid FROM ns)
  UNION ALL
  SELECT concat_ws('|', 'e', enumtypid::regtype, enumsortorder, enumlabel)
  FROM pg_enum WHERE enumtypid IN (SELECT oid FROM pg_type WHERE typnamespace IN (SELECT oid FROM ns))
  UNION ALL
  SELECT concat_ws('|', 's', seqrelid::regclass, seqtypid::regtype, seqstart, seqincrement, seqmax, seqmin, seqcache, seqcycle)
  FROM pg_sequence WHERE seqrelid IN (SELECT oid FROM rel)
  UNION ALL
  SELECT concat_ws('|', 'h', inhrelid::regclass, inhparent::regclass, inhseqno)
  FROM pg_inherits WHERE inhrelid IN (SELECT oid FROM rel)
  UNION ALL
  SELECT concat_ws('|', 'd', pg_get_userbyid(defaclrole), defaclnamespace::regnamespace, defaclobjtype, defaclacl)
  FROM pg_default_acl
  UNION ALL
  SELECT concat_ws('|', 'x', extname, extversion, extnamespace::regnamespace) FROM pg_extension
  UNION ALL
  SELECT concat_ws('|', 'db', datacl) FROM pg_database WHERE datname = current_database()
)
SELECT md5(coalesce(string_agg(item, E'\n' ORDER BY item), '')) FROM items`

// capture records the catalog version, the schema fingerprint, the tables, and the rows and sequence positions the baseline left. Rows are
// kept in their composite text form, which every column type reads back exactly.
func (d *sharedBaselineDatabase) capture(db *sql.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := db.QueryRowContext(ctx, sharedBaselineCatalogVersionQuery, d.name).Scan(&d.catalogVersion); err != nil {
		return fmt.Errorf("read catalog version: %w", err)
	}
	if err := db.QueryRowContext(ctx, sharedBaselineSchemaQuery).Scan(&d.schema); err != nil {
		return fmt.Errorf("read schema fingerprint: %w", err)
	}
	tables, err := queryStrings(ctx, db, sharedBaselineTablesQuery)
	if err != nil {
		return fmt.Errorf("list tables: %w", err)
	}
	d.tables = tables
	var restore strings.Builder
	for _, table := range tables {
		rows, readErr := queryStrings(ctx, db, "SELECT r::text FROM "+table+" AS r")
		if readErr != nil {
			return fmt.Errorf("read %s: %w", table, readErr)
		}
		if len(rows) == 0 {
			continue
		}
		columns, columnsErr := queryStrings(ctx, db, sharedBaselineColumnsQuery, table)
		if columnsErr != nil {
			return fmt.Errorf("list %s columns: %w", table, columnsErr)
		}
		selected := make([]string, len(columns))
		for i, column := range columns {
			selected[i] = "(v.r)." + column
		}
		values := make([]string, len(rows))
		for i, row := range rows {
			values[i] = "(" + quoteLiteral(row) + "::" + table + ")"
		}
		fmt.Fprintf(&restore, "INSERT INTO %s (%s) OVERRIDING SYSTEM VALUE SELECT %s FROM (VALUES %s) AS v(r);\n",
			table, strings.Join(columns, ", "), strings.Join(selected, ", "), strings.Join(values, ", "))
	}
	sequences, err := queryStrings(ctx, db, sharedBaselineSequencesQuery)
	if err != nil {
		return fmt.Errorf("list sequences: %w", err)
	}
	for _, sequence := range sequences {
		var lastValue int64
		var called bool
		if err := db.QueryRowContext(ctx, "SELECT last_value, is_called FROM "+sequence).Scan(&lastValue, &called); err != nil {
			return fmt.Errorf("read sequence %s: %w", sequence, err)
		}
		fmt.Fprintf(&restore, "SELECT setval(%s, %d, %t);\n", quoteLiteral(sequence), lastValue, called)
	}
	d.restore = restore.String()
	return nil
}

// unchanged reports whether the database still has the schema its baseline load produced, after ending every session
// a test left on it. An unchanged catalog version answers at once. A raised one is not proof of a schema change: the
// engine's auto-analyze service runs ANALYZE on tables a test wrote to, and CREATE DATABASE raises the version of
// every database, so the schema fingerprint decides, and the version it was read at becomes the one to compare with.
func (d *sharedBaselineDatabase) unchanged(adminDSN string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	admin, err := sql.Open("postgres", adminDSN)
	if err != nil {
		return false, err
	}
	defer admin.Close()
	if err = endSessions(ctx, admin, d.name); err != nil {
		return false, err
	}
	var version int64
	if err = admin.QueryRowContext(ctx, sharedBaselineCatalogVersionQuery, d.name).Scan(&version); err != nil {
		return false, fmt.Errorf("read catalog version: %w", err)
	}
	if version == d.catalogVersion {
		return true, nil
	}
	db, err := sql.Open("postgres", d.dsn)
	if err != nil {
		return false, err
	}
	defer db.Close()
	var schema string
	if err = db.QueryRowContext(ctx, sharedBaselineSchemaQuery).Scan(&schema); err != nil {
		return false, fmt.Errorf("read schema fingerprint: %w", err)
	}
	if err = db.Close(); err != nil {
		return false, err
	}
	if schema != d.schema {
		return false, nil
	}
	d.catalogVersion = version
	return true, nil
}

// reset returns the database to the rows and sequence positions its baseline load left. Triggers and foreign-key
// checks are off for the transaction so ledger guards and constraint order cannot refuse the cleanup.
func (d *sharedBaselineDatabase) reset(adminDSN string) error {
	unchanged, err := d.unchanged(adminDSN)
	if err != nil {
		return err
	}
	if !unchanged {
		return errors.New("its schema changed since the baseline load")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	db, err := sql.Open("postgres", d.dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	var script strings.Builder
	script.WriteString("BEGIN;\nSET LOCAL session_replication_role = replica;\n")
	for _, table := range d.tables {
		script.WriteString("DELETE FROM " + table + ";\n")
	}
	script.WriteString(d.restore)
	script.WriteString("COMMIT;\n")
	if _, err := db.ExecContext(ctx, script.String()); err != nil {
		return err
	}
	return db.Close()
}

// endSessions terminates every session on database except the caller's and waits until none remain.
func endSessions(ctx context.Context, admin *sql.DB, database string) error {
	for {
		var remaining int
		if err := admin.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, database).Scan(&remaining); err != nil {
			return fmt.Errorf("count sessions on %s: %w", database, err)
		}
		if remaining == 0 {
			return nil
		}
		if _, err := admin.ExecContext(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, database); err != nil {
			return fmt.Errorf("end sessions on %s: %w", database, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("sessions on %s did not end: %w", database, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func queryStrings(ctx context.Context, db *sql.DB, query string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}

func runDockerStdin(ctx context.Context, stdin string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, "docker", args...)
	command.Stdin = strings.NewReader(stdin)
	out, err := command.CombinedOutput()
	return string(out), err
}

// quoteLiteral quotes a string as a standard-conforming SQL literal.
func quoteLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
