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
	// Held is the number of rows that stay for now: rows a keep rule still keeps,
	// rows that have not expired yet, or analytics that also name another account.
	Held int64
	// Undated is the number of held rows that are kept without an end.
	Undated int64
	// Until is the latest date of the other held rows, or the zero time.
	Until time.Time
	// Next is the first date on which one of the other held rows goes.
	Next time.Time
	// Pending is the number of rows that stay and still need to be anonymised.
	Pending int64
	// Anonymised lists the columns that are cleared in rows that stay.
	Anonymised []string
	Basis      string
}

// Deleted is the number of rows that erasing the account removes.
func (c TableCount) Deleted() int64 {
	switch c.Rule {
	case RuleDelete, RuleKeep:
		return c.Rows - c.Held
	default:
		return 0
	}
}

// Remaining is the number of rows that erasing the account still has to delete
// or anonymise.
func (c TableCount) Remaining() int64 { return c.Deleted() + c.Pending }

// Querier is the read that counting needs from a database handle.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Count counts the rows of one account in every table that holds personal data
// of it. It only reads. Tables that cannot be traced to an account, and cached
// copies of another database, are left out.
func Count(ctx context.Context, conn Querier, db *Database, tenantID string) ([]TableCount, error) {
	b, err := db.builder(ctx, conn, tenantID)
	if err != nil {
		return nil, err
	}
	return b.count(ctx, conn)
}

// builder prepares the statements for one account.
func (db *Database) builder(ctx context.Context, conn Querier, tenantID string) (*sqlBuilder, error) {
	id, err := uuid.Parse(tenantID)
	if err != nil {
		return nil, fmt.Errorf("tenant ID: %w", err)
	}
	b := &sqlBuilder{db: db, tenant: id.String(), clickhouse: db.Database == ClickHouseDatabase}
	if !b.clickhouse {
		if b.catalog, err = readCatalog(ctx, conn); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func (b *sqlBuilder) count(ctx context.Context, conn Querier) ([]TableCount, error) {
	var counts []TableCount
	for _, name := range b.db.TableNames() {
		table := b.db.Tables[name]
		if !table.erasable() {
			continue
		}
		count := TableCount{Table: name, Rule: table.Rule}
		for _, column := range table.ColumnNames() {
			if table.Columns.Rules[column] == RuleAnonymise || table.blanks(column) {
				count.Anonymised = append(count.Anonymised, column)
			}
		}
		if table.Keep != nil {
			count.Basis = table.Keep.Basis
		}
		query, args, err := b.countQuery(name)
		if err != nil {
			return nil, err
		}
		var until, next sql.NullTime
		if err := conn.QueryRowContext(ctx, query, args...).Scan(&count.Rows, &count.Held, &count.Undated, &until, &next, &count.Pending); err != nil {
			return nil, fmt.Errorf("count %s: %w", name, err)
		}
		if count.Held > count.Undated {
			count.Until, count.Next = until.Time.UTC(), next.Time.UTC()
		}
		counts = append(counts, count)
	}
	return counts, nil
}

// erasable reports whether the table holds rows that are found by account.
func (t *Table) erasable() bool {
	return t.Rule != RuleNotPersonal && t.Untraceable == "" && t.CopyOf == ""
}

// blanks reports whether a row that stays loses this column.
func (t *Table) blanks(column string) bool {
	for tenantColumn, blanks := range t.Blank {
		if column == tenantColumn || slices.ContainsFunc(blanks, func(blank string) bool {
			name, _, _ := strings.Cut(blank, "=")
			return name == column
		}) {
			return true
		}
	}
	return false
}

// sqlBuilder collects the arguments of one query. Every use of the tenant ID
// is its own argument, because the columns it is compared with have different
// types.
type sqlBuilder struct {
	db         *Database
	catalog    *catalog // Nil for ClickHouse.
	tenant     string
	args       []any
	aliases    int
	clickhouse bool
}

func (b *sqlBuilder) countQuery(name string) (string, []any, error) {
	b.args, b.aliases = nil, 0
	table := b.db.Tables[name]
	until := b.until(name, table)
	held := b.held(table, "until")
	if b.clickhouse {
		pending := "0"
		if table.Blank != nil {
			pending, held = b.foreign(name, "t"), "pending"
		}
		from := fmt.Sprintf("FROM (SELECT %s AS until, %s AS pending FROM %s AS t WHERE %s) AS r", until, pending, name, b.owned(name, "t"))
		return fmt.Sprintf("SELECT toInt64(count()), toInt64(countIf(%s)), toInt64(0), maxIf(until, until > now()), minIf(until, until > now()), toInt64(countIf(pending)) %s", held, from), b.args, nil
	}
	_, pending, err := b.catalog.toClear(name, "t", table, b.tenant)
	if err != nil {
		return "", nil, err
	}
	stays := "true"
	if table.Rule == RuleKeep {
		stays = held
	}
	from := fmt.Sprintf("FROM (SELECT %s AS until, %s AS pending FROM %s AS t WHERE %s) AS r", until, pending, name, b.owned(name, "t"))
	return fmt.Sprintf("SELECT count(*), count(*) FILTER (WHERE %[1]s), count(*) FILTER (WHERE %[1]s AND until IS NULL), max(until) FILTER (WHERE until > now()), min(until) FILTER (WHERE until > now()), count(*) FILTER (WHERE pending AND %[2]s) %[3]s", held, stays, from), b.args, nil
}

// held is the condition under which a row with this end date stays for now.
func (b *sqlBuilder) held(table *Table, until string) string {
	if table.Keep != nil && table.Keep.Undated {
		return fmt.Sprintf("COALESCE(%s > now(), true)", until)
	}
	return fmt.Sprintf("COALESCE(%s > now(), false)", until)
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
