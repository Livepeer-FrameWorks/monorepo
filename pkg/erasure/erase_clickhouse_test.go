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

// eraseAnalytics repeats the call until the account is erased, as Commodore's
// worker does, and returns the last result with the rows of all calls added up.
func eraseAnalytics(t *testing.T, conn *sql.DB, db *Database, tenant string) Result {
	t.Helper()
	var deleted, anonymised int64
	// A call starts at most analyticsAtOnce tables, and starts none while it waits for a refresh.
	limit := 2 * len(db.Tables)
	for range limit {
		result, err := Erase(t.Context(), conn, db, Request{ID: uuid.NewString(), TenantID: tenant})
		if err != nil {
			t.Fatal(err)
		}
		deleted, anonymised = deleted+result.Deleted, anonymised+result.Anonymised
		if result.Done() {
			result.Deleted, result.Anonymised = deleted, anonymised
			return result
		}
		t.Logf("not done: waiting %q, %d remaining", result.Waiting, result.Remaining())
	}
	t.Fatalf("the account is not erased after %d calls", limit)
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

// analyticsTotals sums every measure of the rows that name an account in one
// column: everything numeric that is neither blanked nor a time.
func analyticsTotals(t *testing.T, conn *sql.DB, db *Database, table, column, tenant string) string {
	t.Helper()
	sums := []string{"toString(count())"}
	if err := eachRow(t.Context(), conn, "SELECT name FROM system.columns WHERE database || '.' || table = "+quoteLiteral(table)+" AND match(type, '^(Nullable\\\\()?(U?Int|Float|Decimal)')", func(rows *sql.Rows) error {
		var name string
		err := rows.Scan(&name)
		if !db.Tables[table].blanks(name) {
			sums = append(sums, "toString(sum("+name+"))")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	final := ""
	if table == "periscope.network_observations" {
		final = " FINAL"
	}
	if strings.Contains(table, "hourly") {
		sums[0] = "'summed'" // Rows of one key merge whenever ClickHouse likes.
	}
	var totals string
	if err := conn.QueryRowContext(t.Context(), fmt.Sprintf("SELECT concat(%s, '') FROM %s%s WHERE toString(%s) = '%s'", strings.Join(sums, ", '|', "), table, final, column, tenant)).Scan(&totals); err != nil {
		t.Fatal(err)
	}
	return totals
}

// seedFull writes a row whose text, addresses and places are all set.
func seedFull(t *testing.T, conn *sql.DB, table string, tenants map[string]string) {
	t.Helper()
	columns, values := []string{}, []string{}
	if err := eachRow(t.Context(), conn, "SELECT name, type FROM system.columns WHERE database || '.' || table = "+quoteLiteral(table)+" AND default_kind NOT IN ('MATERIALIZED', 'ALIAS')", func(rows *sql.Rows) error {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return err
		}
		value := "toString(generateUUIDv4())"
		switch {
		case tenants[name] != "":
			value = quoteLiteral(tenants[name])
		case strings.Contains(kind, "Date"):
			value = "now()"
		case strings.Contains(kind, "UUID"):
			value = "generateUUIDv4()"
		case strings.Contains(kind, "FixedString"):
			value = "'NL'"
		case !strings.Contains(kind, "String"):
			value = "7"
		case strings.HasSuffix(name, "cluster_id"):
			value = "'cluster-of-the-owner'"
		}
		columns, values = append(columns, name), append(values, value)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	execAnalytics(t, conn, fmt.Sprintf("INSERT INTO %s (%s) SELECT %s", table, strings.Join(columns, ", "), strings.Join(values, ", ")))
}

func sharedAnalyticsTables(db *Database) []string {
	return slices.DeleteFunc(erasedAnalyticsTables(db), func(name string) bool { return len(db.Tables[name].Tenant) < 2 })
}

// A row that names two accounts is part of the totals of both. Erasing one
// empties what the row says about it and leaves the other account's figures.
func TestEraseBlanksAnalyticsThatNameAnotherAccount_RealClickHouse(t *testing.T) {
	conn, db := openAnalytics(t)
	tables := sharedAnalyticsTables(db)
	if len(tables) != 4 {
		t.Fatalf("tables = %v", tables)
	}
	erased, other := uuid.NewString(), uuid.NewString()
	for _, table := range tables {
		first, second := db.Tables[table].Tenant[0].Column, db.Tables[table].Tenant[1].Column
		for range 3 {
			seedFull(t, conn, table, map[string]string{first: erased, second: other})
			seedFull(t, conn, table, map[string]string{first: other, second: erased})
			seedFull(t, conn, table, map[string]string{first: other, second: other})
			seedFull(t, conn, table, map[string]string{first: erased, second: erased})
		}
	}
	// The hourly tables that views fill count as the other account's figures too.
	views := map[string]string{"periscope.routing_cluster_hourly": "tenant_id", "periscope.federation_hourly": "tenant_id"}
	totals := func() map[string]string {
		found := map[string]string{}
		for _, table := range tables {
			for _, path := range db.Tables[table].Tenant {
				found[table+" "+path.Column] = analyticsTotals(t, conn, db, table, path.Column, other)
			}
		}
		for table, column := range views {
			found[table] = analyticsTotals(t, conn, db, table, column, other)
		}
		return found
	}
	before := totals()
	result := eraseAnalytics(t, conn, db, erased)
	if result.Anonymised == 0 {
		t.Error("no row was blanked")
	}
	for _, count := range result.Counts {
		if count.Rows != 0 {
			t.Errorf("%s still names the account in %d rows", count.Table, count.Rows)
		}
	}
	for name, now := range totals() {
		if now != before[name] {
			t.Errorf("%s: the other account's totals were %s and are %s", name, before[name], now)
		}
	}
	for _, table := range tables {
		for _, path := range db.Tables[table].Tenant {
			filled := []string{"0"}
			for _, blank := range db.Tables[table].Blank[path.Column] {
				column, _, _ := strings.Cut(blank, "=")
				filled = append(filled, fmt.Sprintf("ifNull(toString(%s), '') NOT IN ('', '0', '\\0\\0')", column))
			}
			rest := db.Tables[table].Tenant[0].Column
			if rest == path.Column {
				rest = db.Tables[table].Tenant[1].Column
			}
			where := fmt.Sprintf("%s WHERE toString(%s) = '%s' AND ifNull(toString(%s), '%s') = '%s'", table, rest, other, path.Column, noTenant, noTenant)
			if n := countAnalytics(t, conn, where); n == 0 {
				t.Errorf("%s holds no blanked row of %s", table, path.Column)
			}
			if n := countAnalytics(t, conn, where+" AND ("+strings.Join(filled, " OR ")+")"); n != 0 {
				t.Errorf("%s: %d blanked rows still say something about the account in %s", table, n, path.Column)
			}
		}
	}
	if again := eraseAnalytics(t, conn, db, erased); again.Deleted != 0 || again.Anonymised != 0 {
		t.Errorf("a repeated call changed %d and %d rows", again.Deleted, again.Anonymised)
	}
	// A later erasure of the other account finds its rows by its own column.
	eraseAnalytics(t, conn, db, other)
}

// An erasure that stops between the copy and the deletion writes no row twice.
func TestEraseCopiesAnalyticsOnce_RealClickHouse(t *testing.T) {
	conn, db := openAnalytics(t)
	for _, table := range sharedAnalyticsTables(db) {
		erased, other := uuid.NewString(), uuid.NewString()
		first, second := db.Tables[table].Tenant[0].Column, db.Tables[table].Tenant[1].Column
		for range 3 {
			seedFull(t, conn, table, map[string]string{first: erased, second: other})
		}
		before := analyticsTotals(t, conn, db, table, second, other)
		b, err := db.builder(t.Context(), conn, erased)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := analyticsColumns(t.Context(), conn, table)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			statements, buildErr := b.blankStatements(t.Context(), conn, table, first, b.foreignAnalytics(table, first), columns)
			if buildErr != nil || len(statements) != 2 {
				t.Fatalf("%s: statements = %q, %v", table, statements, buildErr)
			}
			execAnalytics(t, conn, statements[0])
		}
		eraseAnalytics(t, conn, db, erased)
		if after := analyticsTotals(t, conn, db, table, second, other); after != before {
			t.Errorf("%s: the other account's totals were %s and are %s", table, before, after)
		}
		// Rows that arrive after the first pass are copied as well.
		seedFull(t, conn, table, map[string]string{first: erased, second: other})
		before = analyticsTotals(t, conn, db, table, second, other)
		eraseAnalytics(t, conn, db, erased)
		if after := analyticsTotals(t, conn, db, table, second, other); after != before {
			t.Errorf("%s, a late row: the other account's totals were %s and are %s", table, before, after)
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
