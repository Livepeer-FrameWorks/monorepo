//go:build schema_verify

package erasure

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerch"
	"github.com/google/uuid"
)

func openAnalytics(t *testing.T) (*sql.DB, *Database) {
	t.Helper()
	db, err := Load(ClickHouseDatabase)
	if err != nil {
		t.Fatal(err)
	}
	return dockerch.StartCurrent(t, repoRoot, "fw-erase-analytics").SQL, db
}

func execAnalytics(t *testing.T, conn *sql.DB, statement string) {
	t.Helper()
	if _, err := conn.ExecContext(t.Context(), statement); err != nil {
		t.Fatalf("%v\n%.300s", err, statement)
	}
}

func countAnalytics(t *testing.T, conn *sql.DB, query string) int64 {
	t.Helper()
	var n int64
	if err := conn.QueryRowContext(t.Context(), "SELECT toInt64(count()) FROM "+query).Scan(&n); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
	return n
}

// seedAnalytics writes one row that names each given tenant column, with the
// time columns set to now and the numbers to one, because older rows expire on
// arrival and a summing table drops rows of zeroes, and with keys of its own,
// because a replacing table keeps one row for each key.
func seedAnalytics(t *testing.T, conn *sql.DB, table string, tenants map[string]string) {
	t.Helper()
	columns, values := []string{}, []string{}
	for _, column := range sortedKeys(tenants) {
		columns, values = append(columns, column), append(values, quoteLiteral(tenants[column]))
	}
	if err := eachRow(t.Context(), conn, "SELECT name, type LIKE '%Date%', type LIKE '%String%' FROM system.columns WHERE database || '.' || table = "+quoteLiteral(table)+" AND (match(type, '^(Nullable\\\\()?Date') OR match(type, '^U?Int') OR (match(type, '[^d]String') OR type = 'String') AND is_in_sorting_key AND name NOT LIKE '%tenant_id') AND default_kind != 'MATERIALIZED'", func(rows *sql.Rows) error {
		var name string
		var date, text bool
		err := rows.Scan(&name, &date, &text)
		value := "now()"
		switch {
		case strings.HasSuffix(name, "_ms"):
			value = "toUnixTimestamp64Milli(now64(3))"
		case text:
			value = quoteLiteral(uuid.NewString())
		case !date:
			value = "1"
		}
		columns, values = append(columns, name), append(values, value)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	execAnalytics(t, conn, fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", table, strings.Join(columns, ", "), strings.Join(values, ", ")))
}

func erasedAnalyticsTables(db *Database) []string {
	return slices.DeleteFunc(db.TableNames(), func(name string) bool {
		return !db.Tables[name].erasable() || db.Tables[name].Rule == RuleExpires
	})
}

func eraseAnalytics(t *testing.T, conn *sql.DB, db *Database, tenant string) Result {
	t.Helper()
	for range 10 {
		result, err := Erase(t.Context(), conn, db, Request{ID: uuid.NewString(), TenantID: tenant})
		if err != nil {
			t.Fatal(err)
		}
		if result.Done() {
			return result
		}
		t.Logf("not done: waiting %q, %d remaining", result.Waiting, result.Remaining())
	}
	t.Fatal("the account is not erased")
	return Result{}
}

func TestEraseAnalyticsOfOneAccount_RealClickHouse(t *testing.T) {
	conn, db := openAnalytics(t)
	erased, other := uuid.NewString(), uuid.NewString()
	tables := erasedAnalyticsTables(db)
	for _, tenant := range []string{erased, other} {
		for _, table := range tables {
			tenants := map[string]string{}
			for _, path := range db.Tables[table].Tenant {
				tenants[path.Column] = tenant
			}
			seedAnalytics(t, conn, table, tenants)
		}
	}
	before := map[string]int64{}
	for _, table := range tables {
		before[table] = countAnalytics(t, conn, fmt.Sprintf("%s WHERE toString(%s) = '%s'", table, db.Tables[table].Tenant[0].Column, other))
		if before[table] == 0 {
			t.Fatalf("%s holds no row of the other account", table)
		}
	}

	result := eraseAnalytics(t, conn, db, erased)
	for _, count := range result.Counts {
		if count.Rows != 0 {
			t.Errorf("%s still holds %d rows", count.Table, count.Rows)
		}
	}
	// A refresh reads what is left, so it must find nothing to write again.
	var views []string
	if err := eachRow(t.Context(), conn, "SELECT database || '.' || view FROM system.view_refreshes WHERE database = 'periscope'", func(rows *sql.Rows) error {
		var view string
		err := rows.Scan(&view)
		views = append(views, view)
		return err
	}); err != nil || len(views) == 0 {
		t.Fatalf("views = %v, %v", views, err)
	}
	for _, view := range views {
		execAnalytics(t, conn, "SYSTEM REFRESH VIEW "+view)
	}
	for _, view := range views {
		execAnalytics(t, conn, "SYSTEM WAIT VIEW "+view)
	}
	for _, table := range tables {
		column := db.Tables[table].Tenant[0].Column
		if n := countAnalytics(t, conn, fmt.Sprintf("%s WHERE toString(%s) = '%s'", table, column, erased)); n != 0 {
			t.Errorf("a refresh brought %d rows back into %s", n, table)
		}
		if n := countAnalytics(t, conn, fmt.Sprintf("%s WHERE toString(%s) = '%s'", table, column, other)); n < before[table] {
			t.Errorf("%s holds %d rows of the other account, had %d", table, n, before[table])
		}
	}
	if again := eraseAnalytics(t, conn, db, erased); again.Deleted != 0 {
		t.Errorf("a repeated call deleted %d rows", again.Deleted)
	}
}

// A row that names two accounts is evidence of both. It stays until it expires
// by itself, and is reported as held until then.
func TestEraseKeepsAnalyticsThatNameAnotherAccount_RealClickHouse(t *testing.T) {
	conn, db := openAnalytics(t)
	for _, table := range erasedAnalyticsTables(db) {
		paths := db.Tables[table].Tenant
		if len(paths) < 2 {
			continue
		}
		erased, other := uuid.NewString(), uuid.NewString()
		seedAnalytics(t, conn, table, map[string]string{paths[0].Column: erased, paths[1].Column: other})
		seedAnalytics(t, conn, table, map[string]string{paths[0].Column: other, paths[1].Column: erased})
		seedAnalytics(t, conn, table, map[string]string{paths[0].Column: erased, paths[1].Column: noTenant})
		result := eraseAnalytics(t, conn, db, erased)
		if n := countAnalytics(t, conn, fmt.Sprintf("%s WHERE toString(%s) = '%s' OR toString(%s) = '%[3]s'", table, paths[0].Column, other, paths[1].Column)); n != 2 {
			t.Errorf("%s holds %d rows that name the other account, want 2", table, n)
		}
		for _, count := range result.Counts {
			if count.Table == table && (count.Rows != 2 || count.Held != 2 || count.Until.Before(time.Now().Add(24*time.Hour))) {
				t.Errorf("count = %+v, want two rows held until they expire", count)
			}
		}
	}
}

// The erasure is not done while a server still has to rewrite its files, even
// though the deletion was accepted.
func TestEraseWaitsForTheAnalyticsMutation_RealClickHouse(t *testing.T) {
	conn, db := openAnalytics(t)
	conn.SetMaxOpenConns(4)
	defer func(d time.Duration) { analyticsTime = d }(analyticsTime)
	analyticsTime = time.Second
	tenant := uuid.NewString()
	seedAnalytics(t, conn, "periscope.api_events", map[string]string{"tenant_id": tenant})
	execAnalytics(t, conn, "SYSTEM STOP MERGES periscope.api_events")
	resumed := false
	resume := func() {
		if !resumed {
			execAnalytics(t, conn, "SYSTEM START MERGES periscope.api_events")
			resumed = true
		}
	}
	defer resume()
	for range 2 {
		result, err := Erase(t.Context(), conn, db, Request{ID: uuid.NewString(), TenantID: tenant})
		if err != nil {
			t.Fatal(err)
		}
		if result.Done() || !strings.Contains(result.Waiting, "api_events") {
			t.Fatalf("result = %+v, want it to wait for api_events", result)
		}
	}
	if n := countAnalytics(t, conn, "system.mutations WHERE table = 'api_events' AND position(command, '"+tenant+"') > 0"); n != 1 {
		t.Errorf("repeating the call queued %d deletions, want 1", n)
	}
	resume()
	analyticsTime = 20 * time.Second
	eraseAnalytics(t, conn, db, tenant)
}
