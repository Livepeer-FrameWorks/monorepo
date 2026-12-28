package erasure

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

const tenantPlaceholder = "{tenant}"

// TableCount is what one table holds of an account.
type TableCount struct {
	Table string
	Rule  Rule
	Rows  int64
	// Held is the number of rows with a date in the future: rows a keep rule
	// still keeps, or rows that have not expired yet.
	Held int64
	// Until is the latest of those dates, or the zero time.
	Until time.Time
	// Anonymised lists the columns that are cleared in rows that stay.
	Anonymised []string
	Basis      string
}

// Deleted is the number of rows that erasing the account removes.
func (c TableCount) Deleted() int64 {
	switch c.Rule {
	case RuleDelete:
		return c.Rows
	case RuleKeep:
		return c.Rows - c.Held
	default:
		return 0
	}
}

// Querier is the read that counting needs from a database handle.
type Querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Count counts the rows of one account in every table that holds personal data
// of it. It only reads. Tables that cannot be traced to an account, and cached
// copies of another database, are left out.
func Count(ctx context.Context, conn Querier, db *Database, tenantID string) ([]TableCount, error) {
	id, err := uuid.Parse(tenantID)
	if err != nil {
		return nil, fmt.Errorf("tenant ID: %w", err)
	}
	var counts []TableCount
	for _, name := range db.TableNames() {
		table := db.Tables[name]
		if table.Rule == RuleNotPersonal || table.Untraceable != "" || table.CopyOf != "" {
			continue
		}
		count := TableCount{Table: name, Rule: table.Rule}
		for _, column := range table.ColumnNames() {
			if table.Columns.Rules[column] == RuleAnonymise {
				count.Anonymised = append(count.Anonymised, column)
			}
		}
		if table.Keep != nil {
			count.Basis = table.Keep.Basis
		}
		query, args := db.countQuery(name, id.String())
		var until sql.NullTime
		if err := conn.QueryRowContext(ctx, query, args...).Scan(&count.Rows, &count.Held, &until); err != nil {
			return nil, fmt.Errorf("count %s: %w", name, err)
		}
		if count.Held > 0 {
			count.Until = until.Time.UTC()
		}
		counts = append(counts, count)
	}
	return counts, nil
}

// sqlBuilder collects the arguments of one query. Every use of the tenant ID
// is its own argument, because the columns it is compared with have different
// types.
type sqlBuilder struct {
	db         *Database
	tenant     string
	args       []any
	aliases    int
	clickhouse bool
}

func (db *Database) countQuery(name, tenant string) (string, []any) {
	b := &sqlBuilder{db: db, tenant: tenant, clickhouse: db.Database == ClickHouseDatabase}
	table := db.Tables[name]
	until := b.until(name, table)
	where := b.owned(name, "t")
	from := fmt.Sprintf("FROM (SELECT %s AS until FROM %s AS t WHERE %s) AS r", until, name, where)
	if b.clickhouse {
		return "SELECT toInt64(count()), toInt64(countIf(until > now())), maxIf(until, until > now()) " + from, b.args
	}
	return "SELECT count(*), count(*) FILTER (WHERE until > now()), max(until) FILTER (WHERE until > now()) " + from, b.args
}

// until is the date after which a row of the table is gone or may go.
func (b *sqlBuilder) until(name string, table *Table) string {
	switch {
	case table.Expires != nil:
		seconds := int64(time.Duration(table.Expires.After).Seconds())
		if b.clickhouse {
			return fmt.Sprintf("toNullable(toDateTime(t.%s) + toIntervalSecond(%d))", table.Expires.From, seconds)
		}
		return fmt.Sprintf("(t.%s + interval '%d seconds')::timestamptz", table.Expires.From, seconds)
	case table.Keep != nil:
		columns, named := b.db.Dates[table.Keep.Until]
		if !named {
			return fmt.Sprintf("t.%s::timestamptz", table.Keep.Until)
		}
		latest := make([]string, 0, len(columns))
		for _, qualified := range columns {
			source, column := splitColumn(qualified)
			alias := b.alias()
			latest = append(latest, fmt.Sprintf("(SELECT max(%s.%s)::timestamptz FROM %s AS %s WHERE %s)", alias, column, source, alias, b.owned(source, alias)))
		}
		return "GREATEST(" + strings.Join(latest, ", ") + ")"
	case b.clickhouse:
		return "CAST(NULL AS Nullable(DateTime))"
	default:
		return "NULL::timestamptz"
	}
}

func (b *sqlBuilder) alias() string {
	b.aliases++
	return fmt.Sprintf("p%d", b.aliases)
}

func (b *sqlBuilder) arg(value any) string {
	b.args = append(b.args, value)
	if b.clickhouse {
		return "?"
	}
	return fmt.Sprintf("$%d", len(b.args))
}

// owned is the condition under which the row alias of a table belongs to the
// tenant.
func (b *sqlBuilder) owned(name, alias string) string {
	var any []string
	for _, p := range b.db.Tables[name].Tenant {
		any = append(any, b.path(p, alias))
	}
	return "(" + strings.Join(any, " OR ") + ")"
}

func (b *sqlBuilder) path(p Path, alias string) string {
	var all []string
	for _, column := range sortedKeys(p.Where) {
		all = append(all, fmt.Sprintf("%s = %s", b.text(alias, column), quoteLiteral(p.Where[column])))
	}
	switch {
	case p.Column != "":
		all = append(all, fmt.Sprintf("%s.%s = %s", alias, p.Column, b.arg(b.tenant)))
	case p.Table != "":
		parent := b.alias()
		var own, theirs []string
		for _, column := range sortedKeys(p.Match) {
			left, right := column, p.Match[column]
			if strings.Contains(left+right, "{") {
				own, theirs = append(own, b.template(alias, left)), append(theirs, b.template(parent, right))
			} else {
				own, theirs = append(own, alias+"."+left), append(theirs, parent+"."+right)
			}
		}
		all = append(all, fmt.Sprintf("(%s) IN (SELECT %s FROM %s AS %s WHERE %s)",
			strings.Join(own, ", "), strings.Join(theirs, ", "), p.Table, parent, b.owned(p.Table, parent)))
	default:
		for _, column := range sortedKeys(p.Prefix) {
			var starts []string
			for _, prefix := range p.Prefix[column] {
				starts = append(starts, fmt.Sprintf("starts_with(%s.%s, %s)", alias, column, b.arg(strings.ReplaceAll(prefix, tenantPlaceholder, b.tenant))))
			}
			all = append(all, "("+strings.Join(starts, " OR ")+")")
		}
	}
	return strings.Join(all, " AND ")
}

func (b *sqlBuilder) text(alias, column string) string {
	if b.clickhouse {
		return fmt.Sprintf("toString(%s.%s)", alias, column)
	}
	return fmt.Sprintf("%s.%s::text", alias, column)
}

// template renders "live_stream:{id}" as a text expression.
func (b *sqlBuilder) template(alias, expression string) string {
	if !strings.Contains(expression, "{") {
		return b.text(alias, expression)
	}
	var parts []string
	for rest := expression; rest != ""; {
		before, after, found := strings.Cut(rest, "{")
		if before != "" {
			parts = append(parts, quoteLiteral(before))
		}
		if !found {
			break
		}
		var column string
		column, rest, _ = strings.Cut(after, "}")
		parts = append(parts, b.text(alias, column))
	}
	return "(" + strings.Join(parts, " || ") + ")"
}

// templateColumns lists the columns an expression reads: itself, or the names
// in braces.
func templateColumns(expression string) []string {
	if !strings.Contains(expression, "{") {
		return []string{expression}
	}
	var columns []string
	for _, part := range strings.Split(expression, "{")[1:] {
		column, _, _ := strings.Cut(part, "}")
		columns = append(columns, column)
	}
	return columns
}

func quoteLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
