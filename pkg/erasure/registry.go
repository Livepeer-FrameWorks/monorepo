// Package erasure holds the registry of every place that stores data of a
// customer account and what erasing that account does there. Services count
// with it, and its tests refuse a store that has no rule.
package erasure

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
)

// Rule is what erasing an account does with a row, a column or a store.
type Rule string

const (
	// RuleDelete removes the row or the object.
	RuleDelete Rule = "delete"
	// RuleAnonymise keeps the row and clears its anonymised columns.
	RuleAnonymise Rule = "anonymise"
	// RuleKeep keeps the row until a date, for a stated reason. A row past that
	// date is deleted, and so is one without a date unless the rule keeps it.
	RuleKeep Rule = "keep"
	// RuleExpires leaves the data to an expiry that already runs.
	RuleExpires Rule = "expires"
	// RuleNotPersonal marks data that says nothing about a customer beyond
	// opaque identifiers.
	RuleNotPersonal Rule = "not_personal"
)

// columnRules lists the column rules each row rule allows.
var columnRules = map[Rule][]Rule{
	RuleDelete:      {RuleDelete},
	RuleAnonymise:   {RuleAnonymise, RuleNotPersonal},
	RuleKeep:        {RuleKeep, RuleAnonymise, RuleNotPersonal},
	RuleExpires:     {RuleExpires},
	RuleNotPersonal: {RuleNotPersonal},
}

// Database is the registry file of one database.
type Database struct {
	Database string `yaml:"database"`
	// Dates names the columns that hold the date a keep rule refers to. The
	// date of an account is the latest value over the account's rows.
	Dates map[string][]string `yaml:"dates"`
	// Log is the table that names the accounts being erased from this database.
	// The triggers that refuse deletion admit it only for a tenant listed there,
	// in a session that names the same tenant.
	Log string `yaml:"log"`
	// Settings are session settings for the statements that erase.
	Settings map[string]string `yaml:"settings"`
	// Before lists updates and deletions of the account's rows, found by a tenant
	// column = $1, that run before anything else is deleted or cleared. They must
	// be safe to repeat.
	Before []string          `yaml:"before"`
	Tables map[string]*Table `yaml:"tables"`
}

// Table is the rule of one table.
type Table struct {
	Rule Rule `yaml:"rule"`
	// Tenant lists how the rows of an account are found. A row that any path
	// finds belongs to the account.
	Tenant Paths `yaml:"tenant"`
	// Untraceable says why personal rows cannot be linked to an account. Only
	// rows that expire may be untraceable.
	Untraceable string `yaml:"untraceable"`
	// CopyOf names the table of another database that the rows are a cached copy
	// of. They follow the rule of that table when the copy is refreshed.
	CopyOf string `yaml:"copy_of"`
	// Counterparty lists columns that name another party's tenant: the row is
	// not data of that tenant's account.
	Counterparty []string `yaml:"counterparty"`
	// Shared says why a row that also leads to another account goes with either
	// of them. Without it such a row stays and is reported as remaining.
	Shared string `yaml:"shared"`
	// Replace gives the value an anonymised column gets. Without it the column
	// becomes NULL, or empty where NULL is refused.
	Replace map[string]string `yaml:"replace"`
	Keep    *Keep             `yaml:"keep"`
	// Expires is when the rows of an expiring table are gone.
	Expires *Expiry `yaml:"expires"`
	// Blank is for analytics whose rows can name two accounts. A row that also
	// names another account stays, because it is part of that account's totals,
	// and loses what it says about the erased one: for each tenant column, that
	// column and the ones listed here. "a=b" empties a where it equals b.
	Blank map[string]Blanks `yaml:"blank"`
	// Once names the column that tells one row from every other. Such a row is
	// written once even when an interrupted erasure repeats.
	Once    string  `yaml:"once"`
	Columns Columns `yaml:"columns"`
}

// Keep is the end date and the reason of a keep rule. Until is a column of the
// table or a name from the file's dates.
type Keep struct {
	Until string `yaml:"until"`
	// Undated keeps a row without a date for good. Otherwise it is deleted.
	Undated bool   `yaml:"undated"`
	Basis   string `yaml:"basis"`
}

// Expiry is a time from which the data is gone: From plus After.
type Expiry struct {
	From  string   `yaml:"from"`
	After Duration `yaml:"after"`
}

// Duration is a time.Duration that is written with days, such as 90d or 24h.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	parsed, err := ParseDuration(node.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", node.Line, err)
	}
	*d = Duration(parsed)
	return nil
}

// ParseDuration parses a Go duration or a number of days with the unit d.
func ParseDuration(value string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(value, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid number of days %q", value)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, err
	}
	if parsed <= 0 {
		return 0, fmt.Errorf("duration %q is not positive", value)
	}
	return parsed, nil
}

// Path finds the rows of an account in one of three ways: Column holds the
// tenant ID, Match joins to a table whose own rows are found, or Prefix says how
// the value of a column starts.
type Path struct {
	Column string `yaml:"column"`
	Table  string `yaml:"table"`
	// Match maps a column of this table to a column of Table. Either side may
	// be a template such as "live_stream:{id}", which compares as text.
	Match map[string]string `yaml:"match"`
	// Prefix maps a text column to the start of its values, with {tenant} for
	// the tenant ID.
	Prefix map[string][]string `yaml:"prefix"`
	// Where limits the path to rows whose column holds this text.
	Where map[string]string `yaml:"where"`
}

// Paths accepts a column name, one path, or a list of either.
type Paths []Path

func (p *Paths) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	nodes := []*yaml.Node{node}
	if node.Kind == yaml.SequenceNode {
		nodes = node.Content
	}
	for _, item := range nodes {
		if item.Kind == yaml.ScalarNode {
			*p = append(*p, Path{Column: item.Value})
			continue
		}
		var parsed Path
		if err := item.Decode(&parsed); err != nil {
			return err
		}
		*p = append(*p, parsed)
	}
	return nil
}

// Blanks are the columns to empty, separated by spaces in the file.
type Blanks []string

func (b *Blanks) UnmarshalYAML(node *yaml.Node) error {
	*b = strings.Fields(node.Value)
	return nil
}

// Columns maps each column to its rule. The file writes column names separated
// by spaces; without rules they all have the rule of their table.
type Columns struct {
	list    []string
	Rules   map[string]Rule
	doubled []string
}

func (c *Columns) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		c.list = strings.Fields(node.Value)
		return nil
	}
	groups := map[Rule]string{}
	if err := node.Decode(&groups); err != nil {
		return err
	}
	c.Rules = map[string]Rule{}
	for rule, names := range groups {
		for name := range strings.FieldsSeq(names) {
			c.add(name, rule)
		}
	}
	return nil
}

func (c *Columns) add(name string, rule Rule) {
	if _, exists := c.Rules[name]; exists {
		c.doubled = append(c.doubled, name)
	}
	c.Rules[name] = rule
}

// ClickHouseDatabase is the registry entry of the analytics database.
const ClickHouseDatabase = "clickhouse"

const (
	registryDir = "erasure"
	storesFile  = "stores.yaml"
)

// Load reads and validates the registry of one PostgreSQL database, or of
// ClickHouse for ClickHouseDatabase.
func Load(database string) (*Database, error) {
	content, err := dbsql.Content.ReadFile(path.Join(registryDir, database+".yaml"))
	if err != nil {
		return nil, err
	}
	parsed, err := parseDatabase(content)
	if err != nil {
		return nil, fmt.Errorf("erasure registry of %s: %w", database, err)
	}
	if parsed.Database != database {
		return nil, fmt.Errorf("erasure registry of %s names database %q", database, parsed.Database)
	}
	return parsed, nil
}

// Databases lists the databases that have a registry file.
func Databases() ([]string, error) {
	entries, err := dbsql.Content.ReadDir(registryDir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if name, ok := strings.CutSuffix(entry.Name(), ".yaml"); ok && entry.Name() != storesFile {
			names = append(names, name)
		}
	}
	return names, nil
}

func parseDatabase(content []byte) (*Database, error) {
	var db Database
	if err := decodeStrict(content, &db); err != nil {
		return nil, err
	}
	for _, table := range db.Tables {
		if table == nil || table.Columns.Rules != nil {
			continue
		}
		table.Columns.Rules = make(map[string]Rule, len(table.Columns.list))
		for _, name := range table.Columns.list {
			table.Columns.add(name, table.Rule)
		}
	}
	if err := db.validate(); err != nil {
		return nil, err
	}
	return &db, nil
}

func decodeStrict(content []byte, out any) error {
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	decoder.KnownFields(true)
	if err := decoder.Decode(out); err != nil {
		return err
	}
	if err := decoder.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return errors.New("more than one YAML document")
	}
	return nil
}

// bounded reports whether a statement of Before changes the rows of one account
// in one registered table: its first condition is a tenant column of the table.
func (db *Database) bounded(statement string) bool {
	fields := strings.Fields(strings.Replace(statement, "DELETE FROM ", "DELETE ", 1))
	if len(fields) < 2 || fields[0] != "UPDATE" && fields[0] != "DELETE" || db.Tables[fields[1]] == nil {
		return false
	}
	return slices.ContainsFunc(db.Tables[fields[1]].Tenant, func(p Path) bool {
		return p.Column != "" && strings.Contains(statement, "WHERE "+p.Column+" = $1")
	})
}

func (db *Database) validate() error {
	var problems []error
	for name, columns := range db.Dates {
		if len(columns) == 0 {
			problems = append(problems, fmt.Errorf("date %s names no column", name))
		}
		for _, qualified := range columns {
			table, column := splitColumn(qualified)
			if source := db.Tables[table]; source == nil || !source.has(column) || len(source.Tenant) == 0 {
				problems = append(problems, fmt.Errorf("date %s: %s is not a column of a table that is traced to a tenant", name, qualified))
			}
		}
	}
	if db.Log != "" && db.Tables[db.Log] == nil {
		problems = append(problems, fmt.Errorf("log %s is not registered", db.Log))
	}
	for _, statement := range db.Before {
		if !db.bounded(statement) {
			problems = append(problems, fmt.Errorf("before: %q does not change a registered table by its tenant column = $1", statement))
		}
	}
	for _, name := range db.TableNames() {
		for _, problem := range db.tableProblems(name) {
			problems = append(problems, fmt.Errorf("%s: %s", name, problem))
		}
	}
	return errors.Join(problems...)
}

// TableNames returns the registered tables in order.
func (db *Database) TableNames() []string {
	names := make([]string, 0, len(db.Tables))
	for name := range db.Tables {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (t *Table) has(column string) bool {
	_, ok := t.Columns.Rules[column]
	return ok
}

func splitColumn(qualified string) (table, column string) {
	at := strings.LastIndexByte(qualified, '.')
	if at < 0 {
		return "", qualified
	}
	return qualified[:at], qualified[at+1:]
}

func (db *Database) tableProblems(name string) []string {
	var problems []string
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	table := db.Tables[name]
	if table == nil {
		return []string{"has no rule"}
	}
	allowed, known := columnRules[table.Rule]
	if !known {
		return []string{fmt.Sprintf("unknown rule %q", table.Rule)}
	}
	if len(table.Columns.Rules) == 0 {
		fail("lists no columns")
	}
	for _, column := range table.Columns.doubled {
		fail("column %s has two rules", column)
	}
	anonymised := false
	for _, column := range table.ColumnNames() {
		rule := table.Columns.Rules[column]
		if !slices.Contains(allowed, rule) {
			fail("column %s cannot be %q in a table with rule %s", column, rule, table.Rule)
		}
		anonymised = anonymised || rule == RuleAnonymise
	}
	if table.Rule == RuleAnonymise && !anonymised {
		fail("rule anonymise clears no column")
	}

	for _, column := range sortedKeys(table.Replace) {
		if table.Columns.Rules[column] != RuleAnonymise {
			fail("replace %s: the column is not anonymised", column)
		}
	}
	if table.Shared != "" && len(table.Tenant)+len(table.Counterparty) < 2 {
		fail("only a row with more than one tenant path can be shared")
	}

	if table.CopyOf != "" && table.Rule != RuleAnonymise {
		fail("a copy is refreshed from its source, so its rule is anonymise")
	}
	if (table.Rule == RuleKeep) != (table.Keep != nil) {
		fail("rule keep and the keep entry belong together")
	} else if keep := table.Keep; keep != nil {
		if keep.Until == "" || strings.TrimSpace(keep.Basis) == "" {
			fail("rule keep needs a date (until) and a basis")
		} else if _, named := db.Dates[keep.Until]; !named && !table.has(keep.Until) {
			fail("keep until %s is neither a column nor a named date", keep.Until)
		}
	}
	if (table.Rule == RuleExpires) != (table.Expires != nil) {
		fail("rule expires and the expires entry belong together")
	} else if table.Expires != nil && !table.has(table.Expires.From) {
		fail("expiry starts from %q, which is not a column", table.Expires.From)
	}

	shared := db.Database == ClickHouseDatabase && table.Rule == RuleDelete && len(table.Tenant) > 1
	if !shared && (table.Blank != nil || table.Once != "") {
		fail("only analytics that can name two accounts are blanked")
	}
	if table.Once != "" && !table.has(table.Once) {
		fail("once %s is not a column", table.Once)
	}
	for _, p := range table.Tenant {
		if _, blanked := table.Blank[p.Column]; shared && !blanked {
			fail("blank does not say what a row that also names another account loses with %s", p.Column)
		}
	}
	for _, tenantColumn := range sortedKeys(table.Blank) {
		if !slices.ContainsFunc(table.Tenant, func(p Path) bool { return p.Column == tenantColumn }) {
			fail("blank %s is not a tenant column", tenantColumn)
		}
		for _, blank := range table.Blank[tenantColumn] {
			for _, column := range strings.SplitN(blank, "=", 2) {
				if !table.has(column) || strings.HasSuffix(column, "tenant_id") || column == table.Once {
					fail("blank %s cannot empty %s", tenantColumn, blank)
				}
			}
		}
	}

	switch {
	case table.Untraceable != "" && (table.Rule != RuleExpires || len(table.Tenant) > 0):
		fail("only an expiring table without a tenant path can be untraceable")
	case len(table.Tenant) == 0 && table.Untraceable == "" && table.Rule != RuleNotPersonal:
		fail("cannot be traced to a tenant")
	}
	for i := range table.Tenant {
		if db.Database == ClickHouseDatabase && (table.Tenant[i].Column == "" || len(table.Tenant[i].Where) > 0) {
			fail("a row of analytics is traced to a tenant by a column of its own")
		}
		if err := db.checkPath(name, &table.Tenant[i], nil); err != nil {
			fail("%v", err)
		}
	}
	for _, column := range table.Counterparty {
		if !table.has(column) {
			fail("counterparty %s is not a column", column)
		}
	}
	for _, column := range table.ColumnNames() {
		if !strings.HasSuffix(column, "tenant_id") || slices.Contains(table.Counterparty, column) {
			continue
		}
		if !slices.ContainsFunc(table.Tenant, func(p Path) bool { return p.Column == column }) {
			fail("column %s is neither a tenant path nor a counterparty", column)
		}
	}
	return problems
}

// ColumnNames returns the registered columns in order.
func (t *Table) ColumnNames() []string {
	names := make([]string, 0, len(t.Columns.Rules))
	for name := range t.Columns.Rules {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (db *Database) checkPath(name string, p *Path, visited []string) error {
	if slices.Contains(visited, name) {
		return fmt.Errorf("tenant path loops through %s", name)
	}
	table := db.Tables[name]
	columns := func(owner string, expressions ...string) error {
		for _, expression := range expressions {
			for _, column := range templateColumns(expression) {
				if !db.Tables[owner].has(column) {
					return fmt.Errorf("tenant path uses %s.%s, which is not a registered column", owner, column)
				}
			}
		}
		return nil
	}
	for column := range p.Where {
		if err := columns(name, column); err != nil {
			return err
		}
	}
	kinds := 0
	for _, used := range []bool{p.Column != "", p.Table != "", len(p.Prefix) > 0} {
		if used {
			kinds++
		}
	}
	switch {
	case kinds != 1 || (p.Table == "") != (len(p.Match) == 0):
		return errors.New("a tenant path is exactly one of a column, a table with match, or a prefix")
	case p.Column != "":
		return columns(name, p.Column)
	case len(p.Prefix) > 0:
		for column, prefixes := range p.Prefix {
			if err := columns(name, column); err != nil {
				return err
			}
			if len(prefixes) == 0 || slices.ContainsFunc(prefixes, func(prefix string) bool { return !strings.Contains(prefix, tenantPlaceholder) }) {
				return fmt.Errorf("prefix of %s does not contain the tenant", column)
			}
		}
		return nil
	}
	parent := db.Tables[p.Table]
	if parent == nil || table == nil {
		return fmt.Errorf("tenant path joins %s, which is not registered", p.Table)
	}
	if len(parent.Tenant) == 0 {
		return fmt.Errorf("tenant path joins %s, which cannot be traced to a tenant", p.Table)
	}
	for own, theirs := range p.Match {
		if err := columns(name, own); err != nil {
			return err
		}
		if err := columns(p.Table, theirs); err != nil {
			return err
		}
	}
	for i := range parent.Tenant {
		if err := db.checkPath(p.Table, &parent.Tenant[i], append(slices.Clone(visited), name)); err != nil {
			return err
		}
	}
	return nil
}
