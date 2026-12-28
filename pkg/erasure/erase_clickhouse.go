package erasure

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

var (
	// analyticsTime bounds how long one call waits for the analytics servers.
	analyticsTime = eraseTime
	// analyticsPoll is the time between two looks at their progress.
	analyticsPoll = 250 * time.Millisecond
	// analyticsAtOnce bounds the tables that are rewritten at the same time.
	analyticsAtOnce = 2
)

// eraseAnalytics deletes rows of one account in ClickHouse, empties what rows of
// another account say about it, and recounts it. Both rewrite files on every
// server in the background. The data is gone only when each server has done
// that, and a view that began to refresh before then can still write rows it had
// read.
func (b *sqlBuilder) eraseAnalytics(ctx context.Context, conn *sql.DB) (Result, error) {
	var result Result
	var tables []string
	for _, name := range b.db.TableNames() {
		if table := b.db.Tables[name]; table.erasable() && table.Rule == RuleDelete {
			tables = append(tables, name)
		}
	}
	pending, err := b.pendingMutations(ctx, conn)
	if err != nil {
		return result, err
	}
	var left []string
	for i, name := range tables {
		// Each one rewrites every part of its table that holds a row, on every server.
		if len(pending) >= analyticsAtOnce {
			left = tables[i:]
			break
		}
		if _, running := pending[name]; running {
			continue
		}
		condition := b.analyticsDue(name)
		var rows int64
		if err = conn.QueryRowContext(ctx, fmt.Sprintf("SELECT toInt64(count()) FROM %s WHERE %s", name, condition)).Scan(&rows); err != nil {
			return result, fmt.Errorf("count %s: %w", name, err)
		}
		if rows > 0 {
			if _, err = conn.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s DELETE WHERE %s SETTINGS mutations_sync = 0", name, condition)); err != nil {
				return result, fmt.Errorf("erase %s: %w", name, err)
			}
			result.Deleted += rows
		}
		blanked, blankErr := b.blankAnalytics(ctx, conn, name)
		if blankErr != nil {
			return result, fmt.Errorf("blank %s: %w", name, blankErr)
		}
		result.Anonymised += blanked
		if rows+blanked > 0 {
			pending[name] = nil
		}
	}
	for deadline := time.Now().Add(analyticsTime); ; {
		if result.Waiting, err = b.analyticsWaiting(ctx, conn); err != nil {
			return result, err
		}
		if result.Waiting == "" {
			break
		}
		if len(left) > 0 {
			result.Waiting += fmt.Sprintf("; tables that follow after it: %d", len(left))
			return result, nil
		}
		if time.Now().After(deadline) {
			return result, nil
		}
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(analyticsPoll):
		}
	}
	if len(left) > 0 {
		result.Waiting = fmt.Sprintf("tables that follow: %d", len(left))
		return result, nil
	}
	// Rows that another server took in count too.
	for _, name := range tables {
		if _, err = conn.ExecContext(ctx, "SYSTEM SYNC REPLICA "+name+" LIGHTWEIGHT"); err != nil {
			return result, fmt.Errorf("catch up %s: %w", name, err)
		}
	}
	if result.Counts, err = b.count(ctx, conn); err != nil {
		return result, err
	}
	result.Counted = true
	return result, nil
}

// analyticsDue is the condition of the rows to delete, written without
// arguments and aliases, which a mutation does not take.
func (b *sqlBuilder) analyticsDue(name string) string {
	table := b.db.Tables[name]
	var own, foreign []string
	for _, p := range table.Tenant {
		own = append(own, fmt.Sprintf("%s = %s", p.Column, quoteLiteral(b.tenant)))
		foreign = append(foreign, fmt.Sprintf("ifNull(toString(%s), '') NOT IN ('', '%s', '%s')", p.Column, noTenant, b.tenant))
	}
	due := "(" + strings.Join(own, " OR ") + ")"
	if len(table.Tenant) > 1 {
		due += " AND NOT (" + strings.Join(foreign, " OR ") + ")"
	}
	return due
}

// foreignAnalytics is the condition under which a row names the account in one
// tenant column and another account in a different one.
func (b *sqlBuilder) foreignAnalytics(name, column string) string {
	var foreign []string
	for _, p := range b.db.Tables[name].Tenant {
		if p.Column != column {
			foreign = append(foreign, fmt.Sprintf("ifNull(toString(%s), '') NOT IN ('', '%s', '%s')", p.Column, noTenant, b.tenant))
		}
	}
	return fmt.Sprintf("%s = %s AND (%s)", column, quoteLiteral(b.tenant), strings.Join(foreign, " OR "))
}

type analyticsColumn struct {
	name, kind string
	key        bool
}

// analyticsColumns lists the stored columns of a table.
func analyticsColumns(ctx context.Context, conn Querier, name string) ([]analyticsColumn, error) {
	var columns []analyticsColumn
	err := eachRow(ctx, conn, "SELECT name, type, toBool(is_in_sorting_key OR is_in_partition_key) FROM system.columns WHERE database || '.' || table = "+quoteLiteral(name)+" AND default_kind NOT IN ('MATERIALIZED', 'ALIAS') ORDER BY position", func(rows *sql.Rows) error {
		var column analyticsColumn
		scanErr := rows.Scan(&column.name, &column.kind, &column.key)
		columns = append(columns, column)
		return scanErr
	})
	return columns, err
}

// blankAnalytics empties what rows of another account say about this one. A
// column of the sorting key cannot be updated, so a row that has to lose one is
// written again without it and the original is deleted.
func (b *sqlBuilder) blankAnalytics(ctx context.Context, conn *sql.DB, name string) (int64, error) {
	table := b.db.Tables[name]
	if table.Blank == nil {
		return 0, nil
	}
	// One server must have every row, or a repeated copy would not see the first.
	server, err := conn.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = server.Close() }()
	if _, err = server.ExecContext(ctx, "SYSTEM SYNC REPLICA "+name+" LIGHTWEIGHT"); err != nil {
		return 0, err
	}
	columns, err := analyticsColumns(ctx, server, name)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, p := range table.Tenant {
		condition := b.foreignAnalytics(name, p.Column)
		var rows int64
		if err = server.QueryRowContext(ctx, fmt.Sprintf("SELECT toInt64(count()) FROM %s WHERE %s", name, condition)).Scan(&rows); err != nil {
			return total, err
		}
		if rows == 0 {
			continue
		}
		statements, buildErr := b.blankStatements(ctx, server, name, p.Column, condition, columns)
		if buildErr != nil {
			return total, buildErr
		}
		for _, statement := range statements {
			if _, err = server.ExecContext(ctx, statement); err != nil {
				return total, err
			}
		}
		total += rows
	}
	return total, nil
}

// blankStatements empties the account's columns in the rows of a condition, by
// an update or, when a key column is among them, by a copy and a deletion.
func (b *sqlBuilder) blankStatements(ctx context.Context, conn Querier, name, tenantColumn, condition string, columns []analyticsColumn) ([]string, error) {
	table := b.db.Tables[name]
	blanks := map[string]string{tenantColumn: ""}
	for _, blank := range table.Blank[tenantColumn] {
		column, equal, _ := strings.Cut(blank, "=")
		blanks[column] = equal
	}
	var names, values, updates []string
	key := false
	for _, column := range columns {
		value := column.name
		if equal, blanked := blanks[column.name]; blanked {
			value = "defaultValueOfTypeName(" + quoteLiteral(column.kind) + ")"
			if equal != "" {
				value = fmt.Sprintf("if(%s = %s, %s, %s)", column.name, equal, value, column.name)
			}
			updates = append(updates, column.name+" = "+value)
			key = key || column.key
		}
		names, values = append(names, column.name), append(values, value)
	}
	if !key {
		return []string{fmt.Sprintf("ALTER TABLE %s UPDATE %s WHERE %s SETTINGS mutations_sync = 0", name, strings.Join(updates, ", "), condition)}, nil
	}
	// The deletion carries a mark that finds the last one of this kind again.
	mark := "copied_" + tenantColumn
	insert := fmt.Sprintf("INSERT INTO %s (%s) SELECT %s FROM %s WHERE %s", name, strings.Join(names, ", "), strings.Join(values, ", "), name, condition)
	if table.Once != "" {
		insert += fmt.Sprintf(" AND %[1]s NOT IN (SELECT %[1]s FROM %[2]s WHERE toString(%[3]s) = '%[4]s')", table.Once, name, tenantColumn, noTenant)
	} else {
		// The rows are totals, and nothing tells a copy from another row of the same
		// key. ClickHouse drops a repeated insert that has the same token and the same
		// blocks. The token changes with every deletion that follows a copy.
		var newest string
		if err := conn.QueryRowContext(ctx, fmt.Sprintf("SELECT max(name) FROM system.zookeeper WHERE path IN (SELECT concat(zookeeper_path, '/mutations') FROM system.replicas WHERE database || '.' || table = %s) AND position(value, %s) > 0 AND position(value, %s) > 0",
			quoteLiteral(name), quoteLiteral(mark), quoteLiteral(b.tenant))).Scan(&newest); err != nil {
			return nil, fmt.Errorf("read the last deletion: %w", err)
		}
		token := sha256.Sum256([]byte(name + tenantColumn + b.tenant + newest))
		insert += fmt.Sprintf(" ORDER BY ALL SETTINGS max_threads = 1, max_insert_threads = 1, insert_deduplicate = 1, insert_deduplication_token = '%x'", token)
	}
	return []string{insert, fmt.Sprintf("ALTER TABLE %s DELETE WHERE %s AND notEmpty(%s) SETTINGS mutations_sync = 0", name, condition, quoteLiteral(mark))}, nil
}

// analyticsWaiting says what still has to end before a recount is final.
func (b *sqlBuilder) analyticsWaiting(ctx context.Context, conn *sql.DB) (string, error) {
	pending, err := b.pendingMutations(ctx, conn)
	if err != nil {
		return "", err
	}
	if len(pending) > 0 {
		var parts []string
		for _, name := range slices.Sorted(maps.Keys(pending)) {
			parts = append(parts, name+" on "+strings.Join(pending[name], ", "))
		}
		return "the deletion still runs in " + strings.Join(parts, "; "), nil
	}
	var views []string
	err = eachRow(ctx, conn, "SELECT view FROM system.view_refreshes WHERE database = 'periscope' AND startsWith(toString(status), 'Running') ORDER BY view", func(rows *sql.Rows) error {
		var view string
		scanErr := rows.Scan(&view)
		views = append(views, view)
		return scanErr
	})
	if err != nil {
		return "", fmt.Errorf("read the refreshing views: %w", err)
	}
	if len(views) > 0 {
		return "a refresh that may have read deleted rows still runs: " + strings.Join(views, ", "), nil
	}
	return "", nil
}

// pendingMutations returns the servers that have not carried out the account's
// newest deletion or update, by table. Each server records in Keeper the last mutation it
// finished; system.mutations knows this server only.
func (b *sqlBuilder) pendingMutations(ctx context.Context, conn *sql.DB) (map[string][]string, error) {
	paths := map[string]string{}
	if err := eachRow(ctx, conn, "SELECT zookeeper_path, database || '.' || table FROM system.replicas WHERE database = 'periscope'", func(rows *sql.Rows) error {
		var path, name string
		err := rows.Scan(&path, &name)
		paths[path] = name
		return err
	}); err != nil {
		return nil, fmt.Errorf("read the analytics servers: %w", err)
	}
	newest := map[string]string{}
	if err := eachRow(ctx, conn, "SELECT path, max(name) FROM system.zookeeper WHERE path IN (SELECT concat(zookeeper_path, '/mutations') FROM system.replicas WHERE database = 'periscope') AND position(value, "+quoteLiteral(b.tenant)+") > 0 GROUP BY path", func(rows *sql.Rows) error {
		var path, mutation string
		err := rows.Scan(&path, &mutation)
		newest[strings.TrimSuffix(path, "/mutations")] = mutation
		return err
	}); err != nil {
		return nil, fmt.Errorf("read the deletions in progress: %w", err)
	}
	pending := map[string][]string{}
	if len(newest) == 0 {
		return pending, nil
	}
	for _, path := range slices.Sorted(maps.Keys(newest)) {
		replicas := quoteLiteral(path + "/replicas")
		// Mutation names are numbers padded to one length.
		err := eachRow(ctx, conn, fmt.Sprintf("SELECT path FROM system.zookeeper WHERE path IN (SELECT concat(%[1]s, '/', name) FROM system.zookeeper WHERE path = %[1]s) AND name = 'mutation_pointer' AND value < %[2]s ORDER BY path", replicas, quoteLiteral(newest[path])), func(rows *sql.Rows) error {
			var replica string
			scanErr := rows.Scan(&replica)
			pending[paths[path]] = append(pending[paths[path]], strings.TrimPrefix(replica, path+"/replicas/"))
			return scanErr
		})
		if err != nil {
			return nil, fmt.Errorf("read the progress of %s: %w", paths[path], err)
		}
	}
	return pending, nil
}
