//go:build schema_verify

package erasure

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerch"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
)

const (
	tenantA = "11111111-1111-4111-8111-111111111111"
	tenantB = "22222222-2222-4222-8222-222222222222"
)

func openPostgres(t *testing.T, prefix, baseline string) *sql.DB {
	t.Helper()
	conn, _, ok := dockerpg.OpenNativePostgresBaseline(t, prefix, []byte(baseline))
	if !ok {
		t.Skipf("%s is not set; scripts/run-postgres-contract-fixture.sh starts a server", dockerpg.PostgresDSNEnv)
	}
	return conn
}

func appliedColumns(t *testing.T, rows *sql.Rows, err error) map[string][]string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns := map[string][]string{}
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			t.Fatal(err)
		}
		columns[table] = append(columns[table], column)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(columns) == 0 {
		t.Fatal("the applied schema has no tables")
	}
	return columns
}

func postgresColumns(t *testing.T, conn *sql.DB) map[string][]string {
	t.Helper()
	rows, err := conn.QueryContext(t.Context(), `
SELECT n.nspname || '.' || c.relname, a.attname
FROM pg_attribute a
JOIN pg_class c ON c.oid = a.attrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')`)
	return appliedColumns(t, rows, err)
}

// Every applied table and column has a rule, and the count of every table runs.
func TestAppliedSchemasHaveErasureRules_RealPG(t *testing.T) {
	names, err := Databases()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if name == ClickHouseDatabase {
			continue
		}
		t.Run(name, func(t *testing.T) {
			db, err := Load(name)
			if err != nil {
				t.Fatal(err)
			}
			baseline, err := dbsql.Content.ReadFile("schema/" + name + ".sql")
			if err != nil {
				t.Fatal(err)
			}
			conn := openPostgres(t, "erase_"+name, string(baseline))
			for _, difference := range schemaDifferences(db, postgresColumns(t, conn)) {
				t.Error(difference)
			}
			if t.Failed() {
				return
			}
			counts, err := Count(t.Context(), conn, db, tenantA)
			if err != nil {
				t.Fatal(err)
			}
			for _, count := range counts {
				if count.Rows != 0 || count.Held != 0 || !count.Until.IsZero() {
					t.Errorf("empty database counts %+v", count)
				}
			}
			if _, err := conn.ExecContext(t.Context(), "CREATE TABLE unregistered_example (id int); ALTER TABLE _schema_baseline ADD COLUMN unregistered int"); err != nil {
				t.Fatal(err)
			}
			want := []string{"column public._schema_baseline.unregistered has no erasure rule", "table public.unregistered_example has no erasure rule"}
			if got := schemaDifferences(db, postgresColumns(t, conn)); !slices.Equal(got, want) {
				t.Errorf("differences after adding a table and a column = %v, want %v", got, want)
			}
		})
	}
}

const shopSchema = `
CREATE SCHEMA shop;
CREATE TABLE shop.customers (id int, tenant_id uuid, email text);
CREATE TABLE shop.invoices (id int, tenant_id uuid, retention_until timestamptz, note text);
CREATE TABLE shop.lines (id int, invoice_id int);
CREATE TABLE shop.notes (tenant_id text, subject text, kind text, object_key text, seller_tenant_id uuid);
CREATE TABLE shop.attempts (at timestamptz, network text);
CREATE TABLE shop.jobs (name text);
INSERT INTO shop.customers VALUES (1, '%[1]s'), (2, '%[2]s');
INSERT INTO shop.invoices VALUES (1, '%[1]s', now() + interval '10 days'), (2, '%[1]s', now() - interval '1 day'), (3, '%[1]s', NULL), (4, '%[2]s', now() + interval '99 days');
INSERT INTO shop.lines VALUES (1, 1), (2, 2), (3, 2), (4, 4);
INSERT INTO shop.notes VALUES
  ('%[1]s', '', '', '', NULL), ('', 'customer:1', 'customer', '', NULL), ('', '', '', 'notes/%[1]s/a', NULL),
  ('', 'customer:1', 'other', '', NULL), ('', 'customer:2', 'customer', '', NULL), ('%[2]s', '', '', '', '%[1]s');
`

func TestCountFindsOnlyTheRowsOfTheAccount_RealPG(t *testing.T) {
	db, err := parseDatabase([]byte(validRegistry))
	if err != nil {
		t.Fatal(err)
	}
	conn := openPostgres(t, "erase_count", fmt.Sprintf(shopSchema, tenantA, tenantB))
	counts, err := Count(t.Context(), conn, db, tenantA)
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct{ rows, deleted, held int64 }
	got := map[string]outcome{}
	for _, count := range counts {
		got[count.Table] = outcome{count.Rows, count.Deleted(), count.Held}
		if count.Held > 0 {
			if days := time.Until(count.Until).Hours() / 24; days < 9 || days > 10 {
				t.Errorf("%s is kept %f days, want 10", count.Table, days)
			}
		}
	}
	want := map[string]outcome{
		"shop.customers": {1, 0, 0},
		"shop.invoices":  {3, 2, 1},
		// Lines have no date of their own: they stay as long as the last invoice.
		"shop.lines": {3, 0, 3},
		"shop.notes": {3, 3, 0},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("counts = %v, want %v", got, want)
	}
}

func TestAppliedAnalyticsSchemaHasErasureRules_RealClickHouse(t *testing.T) {
	checkClickHouse(t, dockerch.StartCurrent(t, repoRoot, "fw-erasure-registry").SQL)
}

func checkClickHouse(t *testing.T, conn *sql.DB) {
	t.Helper()
	db, err := Load(ClickHouseDatabase)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	// Views store nothing, and every materialized view writes to a table that is listed itself.
	rows, err := conn.QueryContext(ctx, `
SELECT database || '.' || table, name FROM system.columns
WHERE database = 'periscope' AND (database, table) IN (
    SELECT database, name FROM system.tables WHERE engine NOT IN ('View', 'MaterializedView'))`)
	for _, difference := range schemaDifferences(db, appliedColumns(t, rows, err)) {
		t.Error(difference)
	}
	var inner uint64
	if err := conn.QueryRowContext(ctx, "SELECT count() FROM system.tables WHERE database = 'periscope' AND engine = 'MaterializedView' AND create_table_query NOT LIKE '% TO periscope.%'").Scan(&inner); err != nil || inner != 0 {
		t.Errorf("%d materialized views store rows of their own (%v)", inner, err)
	}
	for _, name := range db.TableNames() {
		expires := db.Tables[name].Expires
		if expires == nil {
			continue
		}
		var create string
		if err := conn.QueryRowContext(ctx, "SELECT create_table_query FROM system.tables WHERE database || '.' || name = ?", name).Scan(&create); err != nil {
			t.Fatal(err)
		}
		_, ttl, _ := strings.Cut(create, " TTL ")
		interval := fmt.Sprintf("toIntervalDay(%d)", int(time.Duration(expires.After).Hours()/24))
		if !strings.Contains(ttl, expires.From) || !strings.Contains(ttl, interval) {
			t.Errorf("%s has TTL %q, its rule says %s after %s", name, ttl, interval, expires.From)
		}
	}
	if t.Failed() {
		return
	}
	tenant := uuid.NewString()
	if _, err := conn.ExecContext(ctx, "INSERT INTO periscope.api_events (tenant_id, timestamp) SELECT arrayJoin([toUUID(?), toUUID(?)]), now()", tenant, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	counts, err := Count(ctx, conn, db, tenant)
	if err != nil {
		t.Fatal(err)
	}
	for _, count := range counts {
		if want := count.Table == "periscope.api_events"; (count.Rows == 1) != want || count.Rows > 1 {
			t.Errorf("%s counts %d rows of a tenant with one API event", count.Table, count.Rows)
		}
	}
}
