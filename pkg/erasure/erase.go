package erasure

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
)

// Request names one erasure and the account it erases.
type Request struct {
	ID       string
	TenantID string
	// ResumeAt is ResumeAt of the last call's result, or empty.
	ResumeAt string
}

// Result is what one call of Erase did and what is left.
type Result struct {
	Deleted    int64
	Anonymised int64
	// Counted is set when the call reached its end and recounted the account.
	Counted bool
	// Counts is that recount.
	Counts []TableCount
	// Waiting says what the database still carries out, or is empty.
	Waiting string
	// ResumeAt is the table at which the call reached its limit, or empty.
	ResumeAt string
}

// Remaining is the number of rows the recount found outside keep and expires.
func (r Result) Remaining() int64 {
	var remaining int64
	for _, count := range r.Counts {
		remaining += count.Remaining()
	}
	return remaining
}

// Done reports whether a recount found nothing left to delete or anonymise
// and nothing is still being carried out.
func (r Result) Done() bool { return r.Counted && r.Remaining() == 0 && r.Waiting == "" }

var (
	// eraseTime bounds the deletions of one call. The caller repeats the call
	// until it reports that the account is erased.
	eraseTime = 20 * time.Second
	// erasePage is how many keys one search reads.
	erasePage = 10000
)

const (
	// eraseBatch bounds one transaction.
	eraseBatch = 500
	// eraseLongestPause bounds the pause after a transaction.
	eraseLongestPause = 250 * time.Millisecond
	// erasingSetting names the tenant whose rows this transaction erases. The
	// triggers that refuse deletion compare it with the row.
	erasingSetting = "frameworks.erasing_tenant"
)

// Erase deletes and anonymises rows of one account, in PostgreSQL in batches
// that commit on their own, and recounts the account when it finds no more.
// Repeating a call is safe.
//
// A row stays, and is reported as remaining, while it also leads to another
// account, or while a row that stays still points at it.
func Erase(ctx context.Context, conn *sql.DB, db *Database, request Request) (Result, error) {
	var result Result
	b, err := db.builder(ctx, conn, request.TenantID)
	if err != nil {
		return result, err
	}
	if b.clickhouse {
		return b.eraseAnalytics(ctx, conn)
	}
	if db.Log != "" {
		if _, err = conn.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s (tenant_id, request_id) VALUES ($1, $2) ON CONFLICT (tenant_id) DO NOTHING", db.Log), b.tenant, request.ID); err != nil {
			return result, fmt.Errorf("record the erasure in %s: %w", db.Log, err)
		}
	}
	for _, statement := range db.Before {
		if _, err = b.run(ctx, conn, statement, []any{b.tenant}); err != nil {
			return result, fmt.Errorf("prepare the erasure: %w", err)
		}
	}
	order := db.eraseOrder(b.catalog)
	start := max(0, slices.Index(order, request.ResumeAt))
	deadline := time.Now().Add(eraseTime)
	// A pass that changes a row can free the rows it pointed at, so passes repeat
	// until one changes nothing.
	for {
		changed := false
		for _, name := range order[start:] {
			for _, erase := range []struct {
				build func(name string, page bool) (string, []any, error)
				rows  *int64
			}{{b.deletion, &result.Deleted}, {b.anonymisation, &result.Anonymised}} {
				affected, finished, runErr := b.eraseTable(ctx, conn, name, erase.build, deadline)
				*erase.rows += affected
				changed = changed || affected > 0
				if runErr != nil {
					return result, fmt.Errorf("erase %s: %w", name, runErr)
				}
				if !finished {
					result.ResumeAt = name
					return result, nil
				}
			}
		}
		if changed {
			start = 0
			continue
		}
		if result.Counts, err = b.count(ctx, conn); err != nil {
			return result, err
		}
		if start == 0 || result.Remaining() == 0 {
			break
		}
		// The tables before the one it resumed at were not looked at again.
		start = 0
	}
	result.Counted = true
	return result, nil
}

// eraseTable deletes or anonymises the account's rows of one table. It reads the
// keys of many rows at once and changes them in batches, because a search for
// each batch would pass every row that is already done again. It reports
// finished as false when it reached the deadline.
func (b *sqlBuilder) eraseTable(ctx context.Context, conn *sql.DB, name string, build func(name string, page bool) (string, []any, error), deadline time.Time) (total int64, finished bool, err error) {
	for {
		if time.Now().After(deadline) {
			return total, false, nil
		}
		query, args, err := build(name, true)
		if err != nil || query == "" {
			return total, true, err
		}
		page := make([][]string, len(b.catalog.keyOf(name)))
		read := 0
		if err = eachRow(ctx, conn, query, func(rows *sql.Rows) error {
			key, into := make([]string, len(page)), make([]any, len(page))
			for i := range key {
				into[i] = &key[i]
			}
			if scanErr := rows.Scan(into...); scanErr != nil {
				return scanErr
			}
			for i := range key {
				page[i] = append(page[i], key[i])
			}
			read++
			return nil
		}, args...); err != nil {
			return total, true, err
		}
		if query, args, err = build(name, false); err != nil {
			return total, true, err
		}
		changed := int64(0)
		for from := 0; from < read; from += eraseBatch {
			if time.Now().After(deadline) {
				return total, false, nil
			}
			batch := slices.Clone(args)
			for _, values := range page {
				batch = append(batch, pq.Array(values[from:min(from+eraseBatch, read)]))
			}
			began := time.Now()
			affected, runErr := b.run(ctx, conn, query, batch)
			if runErr != nil {
				return total, true, runErr
			}
			total, changed = total+affected, changed+affected
			// The database serves live traffic for at least as long as it erased.
			select {
			case <-ctx.Done():
				return total, true, ctx.Err()
			case <-time.After(min(time.Since(began), eraseLongestPause)):
			}
		}
		// Without a change the same keys would come back.
		if read < erasePage || changed == 0 {
			return total, true, nil
		}
	}
}

// run executes one batch in its own transaction. A batch that lost a conflict to
// live traffic runs again; rows it already changed no longer match.
func (b *sqlBuilder) run(ctx context.Context, conn *sql.DB, statement string, args []any) (affected int64, err error) {
	settings := map[string]string{erasingSetting: b.tenant}
	for name, value := range b.db.Settings {
		settings[name] = value
	}
	err = database.WithRetryablePostgresTx(ctx, conn, nil, func(tx *sql.Tx) error {
		for _, name := range sortedKeys(settings) {
			if _, settingErr := tx.ExecContext(ctx, "SELECT set_config($1, $2, true)", name, settings[name]); settingErr != nil {
				return settingErr
			}
		}
		done, runErr := tx.ExecContext(ctx, statement, args...)
		if runErr != nil {
			return runErr
		}
		affected, runErr = done.RowsAffected()
		return runErr
	})
	if err != nil {
		return 0, err
	}
	return affected, nil
}

// eraseOrder lists the tables that are erased, each before the tables its rows
// are found through and before the tables they point at. Foreign keys can form
// a circle; tenant paths cannot, so a path is never given up for a key.
func (db *Database) eraseOrder(c *catalog) []string {
	paths, keys := map[string][]string{}, map[string][]string{}
	var open []string
	for _, name := range db.TableNames() {
		table := db.Tables[name]
		if !table.erasable() || table.Rule == RuleExpires {
			continue
		}
		open = append(open, name)
		for _, path := range table.Tenant {
			if path.Table != "" {
				paths[path.Table] = append(paths[path.Table], name)
			}
		}
	}
	for target, references := range c.references {
		for _, reference := range references {
			if reference.From != target {
				keys[target] = append(keys[target], reference.From)
			}
		}
	}
	free := func(name string, waits map[string][]string) bool {
		return !slices.ContainsFunc(waits[name], func(child string) bool { return slices.Contains(open, child) })
	}
	var order []string
	for len(open) > 0 {
		next := slices.IndexFunc(open, func(name string) bool { return free(name, paths) && free(name, keys) })
		if next < 0 {
			next = slices.IndexFunc(open, func(name string) bool { return free(name, paths) })
		}
		order = append(order, open[next])
		open = slices.Delete(open, next, next+1)
	}
	return order
}

// deletion builds the search for keys to delete, or the statement that deletes a
// batch of them.
func (b *sqlBuilder) deletion(name string, page bool) (string, []any, error) {
	b.args, b.aliases = nil, 0
	table := b.db.Tables[name]
	due := "true"
	switch table.Rule {
	case RuleKeep:
		due = "NOT " + b.held(table, "("+b.until(name, table)+")")
	case RuleDelete:
	default:
		return "", nil, nil
	}
	chosen, err := b.chosen(name, due+b.unreferenced(name, "t"), page)
	if page {
		return chosen, b.args, err
	}
	return fmt.Sprintf("DELETE FROM %s WHERE %s", name, chosen), b.args, err
}

func (b *sqlBuilder) anonymisation(name string, page bool) (string, []any, error) {
	b.args, b.aliases = nil, 0
	assignments, pending, err := b.catalog.toClear(name, "t", b.db.Tables[name], b.tenant)
	if err != nil || len(assignments) == 0 {
		return "", nil, err
	}
	chosen, err := b.chosen(name, pending, page)
	if page {
		return chosen, b.args, err
	}
	return fmt.Sprintf("UPDATE %s SET %s WHERE %s", name, strings.Join(assignments, ", "), chosen), b.args, err
}

// chosen finds the account's own rows that meet the condition: a page of their
// keys, or, among the keys of a batch, those that still do. The batch follows
// the other arguments as one array for each column of the key.
func (b *sqlBuilder) chosen(name, condition string, page bool) (string, error) {
	keys := b.catalog.keyOf(name)
	if len(keys) == 0 {
		return "", errors.New("the table has no primary key and a column that can be NULL, so its rows cannot be told apart")
	}
	aliased := make([]string, len(keys))
	for i, key := range keys {
		aliased[i] = "t." + key
	}
	own := b.owned(name, "t")
	if b.db.Tables[name].Shared == "" {
		if foreign := b.foreign(name, "t"); foreign != "" {
			own += " AND NOT " + foreign
		}
	}
	if page {
		return fmt.Sprintf("SELECT %s FROM %s AS t WHERE %s AND %s LIMIT %d", strings.Join(aliased, "::text, ")+"::text", name, own, condition, erasePage), nil
	}
	arrays := make([]string, len(keys))
	for i, key := range keys {
		kind := b.catalog.columns[name][key].name
		if kind == "character" {
			kind = "bpchar" // Without a length, character means one character.
		}
		arrays[i] = fmt.Sprintf("$%d::%s[]", len(b.args)+i+1, kind)
	}
	batch := aliased[0] + " = ANY (" + arrays[0] + ")"
	if len(keys) > 1 {
		batch = fmt.Sprintf("(%s) IN (SELECT * FROM unnest(%s))", strings.Join(aliased, ", "), strings.Join(arrays, ", "))
	}
	return fmt.Sprintf("(%s) IN (SELECT %s FROM %s AS t WHERE %s AND %s AND %s)",
		strings.Join(keys, ", "), strings.Join(aliased, ", "), name, batch, own, condition), nil
}

// foreign is the condition under which the row also leads to another tenant, or
// "" for a table with one way to a tenant, which leads to one tenant only.
func (b *sqlBuilder) foreign(name, alias string) string {
	if !b.db.canBeShared(name) {
		return ""
	}
	var ways []string
	for _, p := range b.db.Tables[name].Tenant {
		var all []string
		for _, column := range sortedKeys(p.Where) {
			all = append(all, fmt.Sprintf("%s = %s", b.text(alias, column), quoteLiteral(p.Where[column])))
		}
		switch {
		case p.Column != "":
			all = append(all, fmt.Sprintf("COALESCE(%s, '') NOT IN ('', '%s', '%s')", b.text(alias, p.Column), noTenant, b.tenant))
		case p.Table != "":
			parent := b.alias()
			elsewhere := b.foreign(p.Table, parent)
			if elsewhere == "" {
				elsewhere = "NOT " + b.owned(p.Table, parent)
			}
			all = append(all, fmt.Sprintf("EXISTS (SELECT 1 FROM %s AS %s WHERE %s AND %s)", p.Table, parent, b.matches(p.Match, alias, parent), elsewhere))
		default:
			continue
		}
		ways = append(ways, "("+strings.Join(all, " AND ")+")")
	}
	if len(ways) == 0 {
		return ""
	}
	return "(" + strings.Join(ways, " OR ") + ")"
}

const noTenant = "00000000-0000-0000-0000-000000000000"

// canBeShared reports whether one row of the table can lead to two tenants.
func (db *Database) canBeShared(name string) bool {
	table := db.Tables[name]
	return len(table.Tenant) > 1 || len(table.Tenant) == 1 && table.Tenant[0].Table != "" && db.canBeShared(table.Tenant[0].Table)
}

// matches is the condition that joins a row to a row of another table.
func (b *sqlBuilder) matches(match map[string]string, alias, other string) string {
	var all []string
	for _, column := range sortedKeys(match) {
		left, right := column, match[column]
		if strings.Contains(left+right, "{") {
			all = append(all, b.template(alias, left)+" = "+b.template(other, right))
		} else {
			all = append(all, alias+"."+left+" = "+other+"."+right)
		}
	}
	return strings.Join(all, " AND ")
}

// unreferenced requires that no row points at this one by a foreign key, and
// that no row is still found through it. A cascading key would delete rows that
// are kept or belong to another account, and a row whose way to its tenant is
// gone would never be counted again.
func (b *sqlBuilder) unreferenced(name, alias string) string {
	var all []string
	absent := func(from string, condition func(child string) string) {
		child := b.alias()
		all = append(all, fmt.Sprintf(" AND NOT EXISTS (SELECT 1 FROM %s AS %s WHERE %s)", from, child, condition(child)))
	}
	for _, reference := range b.catalog.references[name] {
		// Rows that say nothing about a customer may go with their parent.
		if reference.Clears || b.db.Tables[reference.From] != nil && b.db.Tables[reference.From].Rule == RuleNotPersonal {
			continue
		}
		absent(reference.From, func(child string) string { return b.matches(reference.Match, child, alias) })
	}
	for _, from := range b.db.TableNames() {
		if !b.db.Tables[from].erasable() {
			continue
		}
		for _, p := range b.db.Tables[from].Tenant {
			if p.Table != name {
				continue
			}
			absent(from, func(child string) string {
				condition := b.matches(p.Match, child, alias)
				for _, column := range sortedKeys(p.Where) {
					condition += fmt.Sprintf(" AND %s = %s", b.text(child, column), quoteLiteral(p.Where[column]))
				}
				return condition
			})
		}
	}
	return strings.Join(all, "")
}
