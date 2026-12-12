//go:build schema_verify

package dockerpg

import (
	"database/sql"
	"os"
	"strings"
	"testing"

	_ "github.com/lib/pq"
)

// TestSharedYugabyteBaselineReuse_RealYugabyte hands out one loaded baseline database after another and checks which
// ones come back. A loaded baseline arrives analyzed. A raised catalog version without a schema change, which ANALYZE
// by the engine's auto-analyze service and CREATE DATABASE elsewhere on the engine both cause, leaves the schema as the
// baseline produced it, so the next test receives the same database. A table a test creates changes the schema, so the
// next test receives a fresh load.
func TestSharedYugabyteBaselineReuse_RealYugabyte(t *testing.T) {
	if strings.TrimSpace(os.Getenv(SharedYugabyteDSNEnv)) == "" {
		t.Fatal("requires the shared Yugabyte fixture")
	}
	for _, database := range []string{"network_observer", "lookout"} {
		t.Run(database, func(t *testing.T) {
			open := func(t *testing.T, change func(*testing.T, *sql.DB)) string {
				var name string
				passed := t.Run("test", func(t *testing.T) {
					db, ok := OpenSharedYugabyteBaseline(t, "baseline_reuse", database)
					if !ok {
						t.Fatal("requires the shared Yugabyte fixture")
					}
					if err := db.QueryRow(`SELECT current_database()`).Scan(&name); err != nil {
						t.Fatal(err)
					}
					if change != nil {
						change(t, db)
					}
				})
				if !passed {
					t.FailNow()
				}
				return name
			}
			catalogVersion := func(t *testing.T, db *sql.DB) int64 {
				var version int64
				if err := db.QueryRow(`SELECT v.current_version FROM pg_yb_catalog_version v JOIN pg_database d ON d.oid = v.db_oid WHERE d.datname = current_database()`).Scan(&version); err != nil {
					t.Fatal(err)
				}
				return version
			}

			raised := open(t, func(t *testing.T, db *sql.DB) {
				// A loaded baseline is analyzed, so the auto-analyze service has no backlog to work through while
				// tests reset and reuse the database.
				var unanalyzed int
				if err := db.QueryRow(`SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p') AND c.reltuples < 0 AND n.nspname NOT IN ('pg_catalog', 'information_schema')`).Scan(&unanalyzed); err != nil {
					t.Fatal(err)
				}
				if unanalyzed != 0 {
					t.Fatalf("%d tables of the loaded baseline were never analyzed", unanalyzed)
				}
				// CREATE DATABASE raises the catalog version of every database on the engine, as ANALYZE with new
				// statistics raises the version of its own, while neither changes this database's schema.
				admin, err := sql.Open("postgres", strings.TrimSpace(os.Getenv(SharedYugabyteDSNEnv)))
				if err != nil {
					t.Fatal(err)
				}
				defer admin.Close()
				before := catalogVersion(t, db)
				bystander := sharedYugabyteDatabaseName("baseline_reuse_bystander", os.Getpid(), sharedYugabyteDatabaseSequence.Add(1))
				if _, err := admin.Exec(`CREATE DATABASE ` + bystander); err != nil {
					t.Fatal(err)
				}
				if _, err := admin.Exec(`DROP DATABASE ` + bystander); err != nil {
					t.Fatal(err)
				}
				if after := catalogVersion(t, db); after == before {
					t.Fatalf("CREATE DATABASE left catalog version %d unchanged; the test no longer covers a raised version", before)
				}
			})
			if reused := open(t, nil); reused != raised {
				t.Fatalf("database %s, whose catalog version rose without a schema change, was dropped and %s loaded instead", raised, reused)
			}

			changed := open(t, func(t *testing.T, db *sql.DB) {
				if _, err := db.Exec(`CREATE TABLE public.baseline_reuse_probe (id int PRIMARY KEY)`); err != nil {
					t.Fatal(err)
				}
			})
			if fresh := open(t, nil); fresh == changed {
				t.Fatalf("database %s, whose schema the previous test changed, was handed out again", changed)
			}
		})
	}
}
