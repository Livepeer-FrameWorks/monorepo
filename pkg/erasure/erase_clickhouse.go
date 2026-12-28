package erasure

import (
	"context"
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
)

// eraseAnalytics deletes rows of one account in ClickHouse and recounts it. A
// deletion rewrites files on every server in the background. The rows are gone
// only when each server has done that, and a view that began to refresh before
// then can still write rows it had read.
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
	for _, name := range tables {
		if _, running := pending[name]; running {
			continue
		}
		condition := b.analyticsDue(name)
		var rows int64
		if err = conn.QueryRowContext(ctx, fmt.Sprintf("SELECT toInt64(count()) FROM %s WHERE %s", name, condition)).Scan(&rows); err != nil {
			return result, fmt.Errorf("count %s: %w", name, err)
		}
		if rows == 0 {
			continue
		}
		if _, err = conn.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s DELETE WHERE %s SETTINGS mutations_sync = 0", name, condition)); err != nil {
			return result, fmt.Errorf("erase %s: %w", name, err)
		}
		result.Deleted += rows
	}
	for deadline := time.Now().Add(analyticsTime); ; {
		if result.Waiting, err = b.analyticsWaiting(ctx, conn); err != nil {
			return result, err
		}
		if result.Waiting == "" {
			break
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
// newest deletion, by table. Each server records in Keeper the last mutation it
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
