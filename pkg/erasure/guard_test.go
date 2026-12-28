package erasure

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/topology"
)

const repoRoot = "../.."

// schemaDifferences compares a registry with the tables and columns a database
// has.
func schemaDifferences(db *Database, actual map[string][]string) []string {
	var differences []string
	for name, columns := range actual {
		table := db.Tables[name]
		if table == nil {
			differences = append(differences, fmt.Sprintf("table %s has no erasure rule", name))
			continue
		}
		for _, column := range columns {
			if !table.has(column) {
				differences = append(differences, fmt.Sprintf("column %s.%s has no erasure rule", name, column))
			}
		}
		for _, column := range table.ColumnNames() {
			if !slices.Contains(columns, column) {
				differences = append(differences, fmt.Sprintf("registered column %s.%s does not exist", name, column))
			}
		}
	}
	for _, name := range db.TableNames() {
		if _, exists := actual[name]; !exists {
			differences = append(differences, fmt.Sprintf("registered table %s does not exist", name))
		}
	}
	slices.Sort(differences)
	return differences
}

func registeredColumns(db *Database) map[string][]string {
	columns := map[string][]string{}
	for name, table := range db.Tables {
		columns[name] = table.ColumnNames()
	}
	return columns
}

func TestSchemaDifferencesNamesEveryUnregisteredAndStaleEntry(t *testing.T) {
	db, err := parseDatabase([]byte(validRegistry))
	if err != nil {
		t.Fatal(err)
	}
	actual := registeredColumns(db)
	if got := schemaDifferences(db, actual); len(got) != 0 {
		t.Fatalf("matching schema differs: %v", got)
	}
	actual["shop.customers"] = []string{"id", "tenant_id", "phone"}
	actual["shop.wishes"] = []string{"id"}
	delete(actual, "shop.jobs")
	want := []string{
		"column shop.customers.phone has no erasure rule",
		"registered column shop.customers.email does not exist",
		"registered table shop.jobs does not exist",
		"table shop.wishes has no erasure rule",
	}
	if got := schemaDifferences(db, actual); !slices.Equal(got, want) {
		t.Fatalf("differences = %v, want %v", got, want)
	}
}

func loadAll(t *testing.T) map[string]*Database {
	t.Helper()
	names, err := Databases()
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]*Database{}
	for _, name := range names {
		if all[name], err = Load(name); err != nil {
			t.Fatal(err)
		}
	}
	return all
}

func TestEveryDatabaseHasARegistry(t *testing.T) {
	all := loadAll(t)
	schemas, err := fs.Glob(dbsql.Content, "schema/*.sql")
	if err != nil || len(schemas) == 0 {
		t.Fatalf("schemas: %v %v", schemas, err)
	}
	stores, err := LoadStores()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{ClickHouseDatabase}
	for _, schema := range schemas {
		name := strings.TrimSuffix(filepath.Base(schema), ".sql")
		content, readErr := dbsql.Content.ReadFile(schema)
		if readErr != nil {
			t.Fatal(readErr)
		}
		// Applications that create their own tables are registered as a whole.
		if !createTablePattern.Match(content) {
			if stores.Outside[name] == nil {
				t.Errorf("database %s creates its own tables and has no erasure rule", name)
			}
			continue
		}
		want = append(want, name)
	}
	got := sortedKeys(all)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("registry files cover %v, databases are %v", got, want)
	}
	for name, db := range all {
		for table, entry := range db.Tables {
			if entry.CopyOf == "" {
				continue
			}
			source := all[strings.Split(entry.CopyOf, ".")[0]]
			if source == nil || source.Tables[entry.CopyOf] == nil {
				t.Errorf("%s: %s is a copy of %s, which is not registered", name, table, entry.CopyOf)
			}
		}
	}
}

var (
	createTablePattern = regexp.MustCompile(`(?im)^\s*CREATE TABLE (?:IF NOT EXISTS )?([a-z0-9_.]+)`)
	alterTablePattern  = regexp.MustCompile(`(?is)ALTER TABLE (?:IF EXISTS )?(?:ONLY )?([a-z0-9_.]+)([^;]*);`)
	addColumnPattern   = regexp.MustCompile(`(?i)ADD COLUMN (?:IF NOT EXISTS )?([a-z0-9_]+)`)
)

func textProblems(db *Database, defaultSchema, source, content string, complete bool) []string {
	var problems []string
	created := map[string]bool{}
	qualify := func(name string) string {
		if strings.Contains(name, ".") {
			return name
		}
		return defaultSchema + "." + name
	}
	for _, match := range createTablePattern.FindAllStringSubmatch(content, -1) {
		name := qualify(match[1])
		created[name] = true
		if db.Tables[name] == nil {
			problems = append(problems, fmt.Sprintf("%s creates %s, which has no erasure rule", source, name))
		}
	}
	for _, match := range alterTablePattern.FindAllStringSubmatch(content, -1) {
		name := qualify(match[1])
		for _, added := range addColumnPattern.FindAllStringSubmatch(match[2], -1) {
			if table := db.Tables[name]; table == nil || !table.has(added[1]) {
				problems = append(problems, fmt.Sprintf("%s adds %s.%s, which has no erasure rule", source, name, added[1]))
			}
		}
	}
	if complete {
		for _, name := range db.TableNames() {
			if !created[name] && db.Tables[name].CopyOf == "" {
				problems = append(problems, fmt.Sprintf("registered table %s is not in %s", name, source))
			}
		}
	}
	return problems
}

func TestSchemaTextFindsUnregisteredTablesAndColumns(t *testing.T) {
	db, err := parseDatabase([]byte(validRegistry))
	if err != nil {
		t.Fatal(err)
	}
	got := textProblems(db, "public", "x.sql", "CREATE TABLE IF NOT EXISTS shop.wishes (id int);\nALTER TABLE shop.customers\n  ADD COLUMN IF NOT EXISTS phone text,\n  ADD COLUMN email text;", false)
	want := []string{"x.sql creates shop.wishes, which has no erasure rule", "x.sql adds shop.customers.phone, which has no erasure rule"}
	if !slices.Equal(got, want) {
		t.Fatalf("problems = %v, want %v", got, want)
	}
}

// The column check against the applied schema needs a database engine; this
// part reports a new table without one.
func TestBaselineTablesHaveErasureRules(t *testing.T) {
	for name, db := range loadAll(t) {
		file, schema := "schema/"+name+".sql", "public"
		if name == ClickHouseDatabase {
			file, schema = "clickhouse/periscope.sql", "periscope"
		}
		content, err := dbsql.Content.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, problem := range textProblems(db, schema, file, string(content), true) {
			t.Error(problem)
		}
	}
}

func TestKafkaTopicsHaveErasureRules(t *testing.T) {
	stores, err := LoadStores()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, spec := range topology.CanonicalTopics() {
		seen[spec.Name] = true
		store := stores.Kafka[spec.Name]
		if store == nil {
			t.Errorf("topic %s has no erasure rule", spec.Name)
			continue
		}
		if store.Rule != RuleExpires || time.Duration(store.After) != spec.Retention {
			t.Errorf("topic %s keeps records %v, its rule is %s after %v", spec.Name, spec.Retention, store.Rule, time.Duration(store.After))
		}
	}
	for name := range stores.Kafka {
		if !seen[name] {
			t.Errorf("registered topic %s does not exist", name)
		}
	}
}

// goStrings returns every string literal of the non-test Go files below the
// given directories, with the file it is in.
func goStrings(t *testing.T, include func(path string, file *ast.File) bool, roots ...string) map[string]string {
	t.Helper()
	literals := map[string]string{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if name := entry.Name(); name == "node_modules" || name == "testdata" || name == "testutil" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, ".pb.go") {
				return nil
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			if include != nil && !include(path, file) {
				return nil
			}
			ast.Inspect(file, func(node ast.Node) bool {
				if literal, ok := node.(*ast.BasicLit); ok && literal.Kind == token.STRING {
					if value, err := strconv.Unquote(literal.Value); err == nil {
						literals[value] = path
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return literals
}

func serviceRoots(t *testing.T) []string {
	t.Helper()
	roots, err := filepath.Glob(filepath.Join(repoRoot, "api_*"))
	if err != nil || len(roots) < 10 {
		t.Fatalf("services: %v %v", roots, err)
	}
	return append(roots, filepath.Join(repoRoot, "pkg"))
}

var (
	cellKeyPattern  = regexp.MustCompile(`^(?:\{%s)?\}:([a-z][a-z0-9_:]*)`)
	plainKeyPattern = regexp.MustCompile(`^:?([a-z][a-z0-9_]*(?::[a-z0-9_]+)*):(?:%[a-z]|$)`)
	variablePattern = regexp.MustCompile(`\{[a-z]+\}`)
)

// keyName reduces a registered pattern or a literal in the code to the fixed
// part that names a kind of key.
func keyName(literal string) string {
	if match := cellKeyPattern.FindStringSubmatch(literal); match != nil {
		return strings.TrimSuffix(match[1], ":")
	}
	if match := plainKeyPattern.FindStringSubmatch(literal); match != nil {
		return match[1]
	}
	return ""
}

func registeredKeyNames(pattern string) []string {
	var names []string
	for _, part := range variablePattern.Split(pattern, -1) {
		if name := strings.Trim(part, ":"); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func TestKeyNameReadsEveryKeyForm(t *testing.T) {
	for literal, want := range map[string]string{
		"{%s}:streams:%s":                        "streams",
		"{%s}:remote_live_streams:v3:origins:%s": "remote_live_streams:v3:origins",
		"}:registry:source:*":                    "registry:source",
		"deckhand:webhooks:chatwoot:%s:%d":       "deckhand:webhooks:chatwoot",
		":relaygrant:":                           "relaygrant",
		"http://%s:%d":                           "",
		"/nodes/:node_id":                        "",
	} {
		if got := keyName(literal); got != want {
			t.Errorf("keyName(%q) = %q, want %q", literal, got, want)
		}
	}
}

func TestRedisKeysHaveErasureRules(t *testing.T) {
	stores, err := LoadStores()
	if err != nil {
		t.Fatal(err)
	}
	registered := map[string]string{}
	for pattern := range stores.Redis {
		for _, name := range registeredKeyNames(pattern) {
			registered[name] = pattern
		}
	}
	importsRedis := func(file *ast.File) bool {
		return slices.ContainsFunc(file.Imports, func(spec *ast.ImportSpec) bool {
			return strings.Contains(spec.Path.Value, "redis/go-redis") || strings.HasSuffix(spec.Path.Value, `/pkg/redis"`)
		})
	}
	used := map[string]bool{}
	check := func(literals map[string]string) {
		for literal, path := range literals {
			name := keyName(literal)
			if name == "" {
				continue
			}
			if registered[name] == "" {
				t.Errorf("%s uses Redis key %q, which has no erasure rule", path, literal)
			}
			used[name] = true
		}
	}
	check(goStrings(t, func(_ string, file *ast.File) bool { return importsRedis(file) }, serviceRoots(t)...))
	cellKeys := goStrings(t, nil, serviceRoots(t)...)
	for literal := range cellKeys {
		if !strings.HasPrefix(literal, "{%s}:") {
			delete(cellKeys, literal)
		}
	}
	check(cellKeys)
	for name, pattern := range registered {
		if !used[name] {
			t.Errorf("registered Redis key %s: no code uses %q", pattern, name)
		}
	}
}

// objectPathPattern matches the start of a storage key in the packages that
// build them.
var objectPathPattern = regexp.MustCompile(`^([a-z_]+)/(?:$|%s|\.[a-z]+$)`)

func TestObjectStoragePrefixesHaveErasureRules(t *testing.T) {
	stores, err := LoadStores()
	if err != nil {
		t.Fatal(err)
	}
	registered := map[string]bool{}
	for prefix := range stores.ObjectStorage {
		registered[strings.Split(prefix, "/")[0]] = false
	}
	notStorage := []string{
		"audio", // MIME type
		"edge",  // certificate subject of a node
	}
	for literal, path := range goStrings(t, nil,
		filepath.Join(repoRoot, "api_balancing"), filepath.Join(repoRoot, "api_assets"),
		filepath.Join(repoRoot, "pkg", "clips"), filepath.Join(repoRoot, "pkg", "mediakeys")) {
		match := objectPathPattern.FindStringSubmatch(literal)
		if match == nil || slices.Contains(notStorage, match[1]) {
			continue
		}
		if _, ok := registered[match[1]]; !ok {
			t.Errorf("%s builds storage path %q, which has no erasure rule", path, literal)
			continue
		}
		registered[match[1]] = true
	}
	for prefix, used := range registered {
		if !used {
			t.Errorf("registered storage prefix %s/ is not used", prefix)
		}
	}
}

var apiHostPattern = regexp.MustCompile(`https://(api\.[a-z0-9.-]+)`)

func TestOutsideSystemsHaveErasureRules(t *testing.T) {
	stores, err := LoadStores()
	if err != nil {
		t.Fatal(err)
	}
	owner := map[string]string{}
	for name, store := range stores.Outside {
		for _, path := range store.Code {
			if _, err := os.Stat(filepath.Join(repoRoot, path)); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
		for _, host := range store.Hosts {
			owner[host] = name
		}
	}
	used := map[string]bool{}
	for literal, path := range goStrings(t, nil, serviceRoots(t)...) {
		for _, match := range apiHostPattern.FindAllStringSubmatch(literal, -1) {
			if strings.HasSuffix(match[1], "frameworks.dev") {
				continue
			}
			used[match[1]] = true
			if owner[match[1]] == "" {
				t.Errorf("%s calls %s, which has no erasure rule", path, match[1])
			}
		}
	}
	for host, name := range owner {
		if !used[host] {
			t.Errorf("%s: no code calls %s", name, host)
		}
	}
}
