//go:build schema_verify

package erasure

import (
	"testing"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
)

// A relayout copies a database by dump and restore and refuses it when a
// definition reads differently afterwards. BETWEEN joined with another
// condition does: the restored text drops the parentheses around it.
func TestChecksOfErasureTablesReadTheSameAfterARestore_RealPG(t *testing.T) {
	for name, tables := range map[string]string{
		"commodore": "^commodore\\.(account_erasure|platform_blocklist)",
		"foghorn":   "^foghorn\\.tenant_erasure",
	} {
		t.Run(name, func(t *testing.T) {
			baseline, err := dbsql.Content.ReadFile("schema/" + name + ".sql")
			if err != nil {
				t.Fatal(err)
			}
			conn := openPostgres(t, "checks_"+name, string(baseline))
			rows, err := conn.QueryContext(t.Context(), `
SELECT n.nspname || '.' || c.relname, con.conname, pg_get_constraintdef(con.oid)
FROM pg_constraint con
JOIN pg_class c ON c.oid = con.conrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE con.contype = 'c' AND n.nspname || '.' || c.relname ~ $1
ORDER BY 1, 2`, tables)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var checks [][3]string
			for rows.Next() {
				var check [3]string
				if err = rows.Scan(&check[0], &check[1], &check[2]); err != nil {
					t.Fatal(err)
				}
				checks = append(checks, check)
			}
			if err = rows.Err(); err != nil {
				t.Fatal(err)
			}
			if name == "commodore" && len(checks) == 0 {
				t.Fatal("the erasure tables have no CHECK")
			}
			for _, check := range checks {
				if _, err = conn.ExecContext(t.Context(), "ALTER TABLE "+check[0]+" ADD CONSTRAINT restored "+check[2]); err != nil {
					t.Fatal(err)
				}
				var restored string
				if err = conn.QueryRowContext(t.Context(), `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = 'restored'`).Scan(&restored); err != nil {
					t.Fatal(err)
				}
				if restored != check[2] {
					t.Errorf("%s reads %s before a restore and %s after it", check[1], check[2], restored)
				}
				if _, err = conn.ExecContext(t.Context(), "ALTER TABLE "+check[0]+" DROP CONSTRAINT restored"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
