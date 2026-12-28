package erasure

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"github.com/google/uuid"
)

// DeleteTenantRows deletes the rows of one account from every table whose rule
// is delete, each table before the tables its rows are found through and before
// the tables they point at. Every table is its own statement; a repeated call
// goes on where an earlier one failed.
func DeleteTenantRows(ctx context.Context, conn *sql.DB, db *Database, tenantID string) (int64, error) {
	id, err := uuid.Parse(tenantID)
	if err != nil {
		return 0, fmt.Errorf("tenant ID: %w", err)
	}
	waits, err := db.deletedBefore(ctx, conn)
	if err != nil {
		return 0, err
	}
	var open []string
	for _, name := range db.TableNames() {
		if table := db.Tables[name]; table.Rule == RuleDelete && table.CopyOf == "" && table.Untraceable == "" {
			open = append(open, name)
		}
	}
	var deleted int64
	for len(open) > 0 {
		next := slices.IndexFunc(open, func(name string) bool {
			return !slices.ContainsFunc(waits[name], func(child string) bool { return slices.Contains(open, child) })
		})
		if next < 0 {
			return deleted, fmt.Errorf("the tables %v point at each other", open)
		}
		b := &sqlBuilder{db: db, tenant: id.String()}
		where := b.owned(open[next], "t")
		done, err := conn.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s AS t WHERE %s", open[next], where), b.args...)
		if err != nil {
			return deleted, fmt.Errorf("delete from %s: %w", open[next], err)
		}
		rows, err := done.RowsAffected()
		if err != nil {
			return deleted, err
		}
		deleted += rows
		open = slices.Delete(open, next, next+1)
	}
	return deleted, nil
}

// deletedBefore lists, for each table, the tables whose rows go first.
func (db *Database) deletedBefore(ctx context.Context, conn *sql.DB) (map[string][]string, error) {
	waits := map[string][]string{}
	for _, name := range db.TableNames() {
		for _, path := range db.Tables[name].Tenant {
			if path.Table != "" {
				waits[path.Table] = append(waits[path.Table], name)
			}
		}
	}
	rows, err := conn.QueryContext(ctx, `
SELECT cn.nspname || '.' || c.relname, pn.nspname || '.' || p.relname
FROM pg_constraint k
JOIN pg_class c ON c.oid = k.conrelid
JOIN pg_namespace cn ON cn.oid = c.relnamespace
JOIN pg_class p ON p.oid = k.confrelid
JOIN pg_namespace pn ON pn.oid = p.relnamespace
WHERE k.contype = 'f' AND k.conrelid <> k.confrelid`)
	if err != nil {
		return nil, fmt.Errorf("read foreign keys: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var child, parent string
		if err := rows.Scan(&child, &parent); err != nil {
			return nil, err
		}
		waits[parent] = append(waits[parent], child)
	}
	return waits, rows.Err()
}
