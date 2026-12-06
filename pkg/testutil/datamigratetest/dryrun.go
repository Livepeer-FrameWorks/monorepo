// Package datamigratetest checks a service's registered data migrations
// against the dry-run contract: `data-migrations run <id> --dry-run` runs each
// migration inside a read-only PostgreSQL transaction, so a preview must
// neither lock nor write rows and must still report the work it found.
package datamigratetest

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"testing"
	"time"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/lib/pq"
)

// Expectation states what a migration's dry run must report for the fixture
// the calling test seeded.
type Expectation int

const (
	// ExpectChanged means the fixture holds rows the migration would change,
	// so the dry run must report changed > 0.
	ExpectChanged Expectation = iota + 1
	// ExpectScanned means the migration previews pending rows as scanned
	// without counting changes, so the dry run must report scanned > 0.
	ExpectScanned
	// ExpectReadOnly means the migration never writes; its dry run only has
	// to succeed.
	ExpectReadOnly
)

// StartPostgres starts a disposable PostgreSQL container and applies the
// service baseline schema/<service>.sql. It skips the test without Docker.
func StartPostgres(t *testing.T, service string) *sql.DB {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	name := fmt.Sprintf("fw-%s-dry-run-realpg-%d", service, time.Now().UnixNano())
	t.Cleanup(func() {
		if output, rmErr := dockerpg.CLI("rm", "-fv", name); rmErr != nil {
			t.Logf("remove PostgreSQL container %s: %v\n%s", name, rmErr, output)
		}
	})
	image, err := dockerpg.PostgresImage()
	if err != nil {
		t.Fatal(err)
	}
	if output, runErr := dockerpg.Run("run", "-d", "--name", name, "-P", "-e", "POSTGRES_PASSWORD=harness", image); runErr != nil {
		t.Fatalf("start PostgreSQL: %v\n%s", runErr, output)
	}
	port, err := dockerpg.DiscoverPublishedHostPort(name, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("postgres", fmt.Sprintf("postgres://postgres:harness@127.0.0.1:%s/postgres?sslmode=disable", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if readyErr := dockerpg.WaitReady(db, name); readyErr != nil {
		t.Fatal(readyErr)
	}
	schema, err := dbsql.Content.ReadFile("schema/" + service + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, applyErr := db.ExecContext(t.Context(), string(schema)); applyErr != nil {
		t.Fatalf("apply %s baseline: %v", service, applyErr)
	}
	return db
}

var dryRunLine = regexp.MustCompile(`(?m)^(\S+)/\S* dry-run: scanned=(\d+) changed=(\d+) `)

// AssertEveryDryRunReadOnly drives the dry-run subcommand for every migration
// registered for service. It fails when a dry run errors, when a migration
// has no expectation (its test must seed a row it would migrate), when the
// reported counts miss the expectation, or when any table in schemas differs
// afterwards.
func AssertEveryDryRunReadOnly(ctx context.Context, t *testing.T, db *sql.DB, service string, schemas []string, expect map[string]Expectation) {
	t.Helper()
	migrations := datamigrate.ByService(service)
	if len(migrations) == 0 {
		t.Fatalf("no data migrations registered for %s", service)
	}
	registered := map[string]bool{}
	for _, migration := range migrations {
		registered[migration.ID] = true
	}
	for id := range expect {
		if !registered[id] {
			t.Errorf("expectation for %s, which %s does not register", id, service)
		}
	}
	before := snapshotTables(ctx, t, db, schemas)
	openDB := func() (*sql.DB, error) { return db, nil }
	for _, migration := range migrations {
		want, ok := expect[migration.ID]
		if !ok {
			t.Errorf("%s has no dry-run expectation; seed a row it would migrate and declare it", migration.ID)
		}
		var out bytes.Buffer
		if err := datamigrate.HandleRun(ctx, openDB, &out, []string{migration.ID, "--dry-run"}); err != nil {
			t.Errorf("%s dry run: %v\n%s", migration.ID, err, out.String())
			continue
		}
		var scanned, changed int64
		matches := dryRunLine.FindAllStringSubmatch(out.String(), -1)
		for _, match := range matches {
			s, scannedErr := strconv.ParseInt(match[2], 10, 64)
			c, changedErr := strconv.ParseInt(match[3], 10, 64)
			if scannedErr != nil || changedErr != nil {
				t.Errorf("%s dry run counts %q: %v", migration.ID, match[0], errors.Join(scannedErr, changedErr))
			}
			scanned += s
			changed += c
		}
		if len(matches) == 0 {
			t.Errorf("%s dry run printed no progress line:\n%s", migration.ID, out.String())
			continue
		}
		switch want {
		case ExpectChanged:
			if changed == 0 {
				t.Errorf("%s dry run reported changed=0 for a seeded row it would migrate:\n%s", migration.ID, out.String())
			}
		case ExpectScanned:
			if scanned == 0 {
				t.Errorf("%s dry run reported scanned=0 for a seeded row it would migrate:\n%s", migration.ID, out.String())
			}
		}
	}
	after := snapshotTables(ctx, t, db, schemas)
	for table, digest := range before {
		if after[table] != digest {
			t.Errorf("dry runs changed %s", table)
		}
	}
	for table := range after {
		if _, ok := before[table]; !ok {
			t.Errorf("dry runs created %s", table)
		}
	}
}

// snapshotTables digests every row of every table in schemas.
func snapshotTables(ctx context.Context, t *testing.T, db *sql.DB, schemas []string) map[string]string {
	t.Helper()
	tables, err := listTables(ctx, db, schemas)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	if len(tables) == 0 {
		t.Fatalf("no tables in schemas %v", schemas)
	}
	out := make(map[string]string, len(tables))
	for _, table := range tables {
		name := pq.QuoteIdentifier(table[0]) + "." + pq.QuoteIdentifier(table[1])
		var count int64
		var digest string
		query := fmt.Sprintf(`SELECT COUNT(*), md5(COALESCE(string_agg(row_value::text, E'\n' ORDER BY row_value::text), '')) FROM %s AS row_value`, name)
		if digestErr := db.QueryRowContext(ctx, query).Scan(&count, &digest); digestErr != nil {
			t.Fatalf("digest %s: %v", name, digestErr)
		}
		out[name] = fmt.Sprintf("%d:%s", count, digest)
	}
	return out
}

func listTables(ctx context.Context, db *sql.DB, schemas []string) ([][2]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT schemaname, tablename FROM pg_tables WHERE schemaname = ANY($1) ORDER BY 1, 2`, pq.Array(schemas))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var tables [][2]string
	for rows.Next() {
		var schema, table string
		if err := rows.Scan(&schema, &table); err != nil {
			return nil, err
		}
		tables = append(tables, [2]string{schema, table})
	}
	return tables, rows.Err()
}
