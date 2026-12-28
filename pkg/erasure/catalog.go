package erasure

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// catalog is what a PostgreSQL database says about its own tables: how to name
// a row, which values a column takes, and which rows point at which.
type catalog struct {
	keys    map[string][]string
	columns map[string]map[string]columnType
	// references lists the foreign keys by the table they point at.
	references map[string][]reference
}

type columnType struct {
	name    string // For example text, uuid or jsonb.
	notNull bool
}

// reference is a foreign key from rows of From.
type reference struct {
	From string
	// Match maps a column of From to the column it points at.
	Match map[string]string
	// Clears is set when deleting the target only empties the column.
	Clears bool
}

const (
	catalogColumns = `
SELECT n.nspname || '.' || c.relname, a.attname, format_type(a.atttypid, NULL), a.attnotnull
FROM pg_attribute a
JOIN pg_class c ON c.oid = a.attrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')`
	catalogKeys = `
SELECT n.nspname || '.' || c.relname, a.attname
FROM pg_index i
JOIN pg_class c ON c.oid = i.indrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = ANY (i.indkey)
WHERE i.indisprimary AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
ORDER BY 1, a.attnum`
	catalogReferences = `
SELECT k.oid::bigint, sn.nspname || '.' || s.relname, tn.nspname || '.' || t.relname, k.confdeltype IN ('n', 'd'), sa.attname, ta.attname
FROM pg_constraint k
JOIN pg_class s ON s.oid = k.conrelid
JOIN pg_namespace sn ON sn.oid = s.relnamespace
JOIN pg_class t ON t.oid = k.confrelid
JOIN pg_namespace tn ON tn.oid = t.relnamespace
CROSS JOIN LATERAL generate_subscripts(k.conkey, 1) AS part
JOIN pg_attribute sa ON sa.attrelid = s.oid AND sa.attnum = k.conkey[part]
JOIN pg_attribute ta ON ta.attrelid = t.oid AND ta.attnum = k.confkey[part]
WHERE k.contype = 'f'
ORDER BY 1, part`
)

func readCatalog(ctx context.Context, conn Querier) (*catalog, error) {
	c := &catalog{keys: map[string][]string{}, columns: map[string]map[string]columnType{}, references: map[string][]reference{}}
	err := eachRow(ctx, conn, catalogColumns, func(rows *sql.Rows) error {
		var table, column string
		var kind columnType
		if err := rows.Scan(&table, &column, &kind.name, &kind.notNull); err != nil {
			return err
		}
		if c.columns[table] == nil {
			c.columns[table] = map[string]columnType{}
		}
		c.columns[table][column] = kind
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read columns: %w", err)
	}
	err = eachRow(ctx, conn, catalogKeys, func(rows *sql.Rows) error {
		var table, column string
		if scanErr := rows.Scan(&table, &column); scanErr != nil {
			return scanErr
		}
		c.keys[table] = append(c.keys[table], column)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read primary keys: %w", err)
	}
	last := int64(0)
	err = eachRow(ctx, conn, catalogReferences, func(rows *sql.Rows) error {
		var id int64
		var target, column, targetColumn string
		var found reference
		if scanErr := rows.Scan(&id, &found.From, &target, &found.Clears, &column, &targetColumn); scanErr != nil {
			return scanErr
		}
		if id != last {
			found.Match = map[string]string{}
			c.references[target] = append(c.references[target], found)
			last = id
		}
		known := c.references[target]
		known[len(known)-1].Match[column] = targetColumn
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read foreign keys: %w", err)
	}
	return c, nil
}

// keyOf lists the columns that name a row: the primary key, or every column of
// a table without one. Rows that are equal in every column are erased
// together. NULL equals nothing, so a nullable column cannot be part of it.
func (c *catalog) keyOf(name string) []string {
	if keys := c.keys[name]; len(keys) > 0 {
		return keys
	}
	columns := sortedKeys(c.columns[name])
	for _, column := range columns {
		if !c.columns[name][column].notNull {
			return nil
		}
	}
	return columns
}

func eachRow(ctx context.Context, conn Querier, query string, read func(*sql.Rows) error, args ...any) error {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err = read(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// cleared is the value an anonymised column gets, as an SQL expression.
func (c *catalog) cleared(name, column string, table *Table, tenant string) (string, error) {
	kind, known := c.columns[name][column]
	if !known {
		return "", fmt.Errorf("%s has no column %s", name, column)
	}
	if replacement, declared := table.Replace[column]; declared {
		replacement = strings.NewReplacer(tenantPlaceholder, tenant, "{short}", tenant[:8]).Replace(replacement)
		return quoteLiteral(replacement) + "::" + kind.name, nil
	}
	if !kind.notNull {
		return "NULL::" + kind.name, nil
	}
	switch kind.name {
	case "text", "character varying", "citext":
		return "''::" + kind.name, nil
	case "jsonb", "json":
		return "'{}'::" + kind.name, nil
	}
	return "", fmt.Errorf("%s.%s is %s NOT NULL and needs a declared replacement", name, column, kind.name)
}

// toClear lists the assignments that anonymise a row and the condition under
// which one of them still changes it.
func (c *catalog) toClear(name, alias string, table *Table, tenant string) (assignments []string, pending string, err error) {
	var differs []string
	for _, column := range table.ColumnNames() {
		if table.Columns.Rules[column] != RuleAnonymise {
			continue
		}
		value, valueErr := c.cleared(name, column, table, tenant)
		if valueErr != nil {
			return nil, "", valueErr
		}
		assignments = append(assignments, column+" = "+value)
		// JSON has no equality of its own.
		differs = append(differs, fmt.Sprintf("%s.%s::text IS DISTINCT FROM (%s)::text", alias, column, value))
	}
	if len(differs) == 0 {
		return nil, "false", nil
	}
	return assignments, "(" + strings.Join(differs, " OR ") + ")", nil
}
