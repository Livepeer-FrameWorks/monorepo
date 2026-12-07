package provisioner

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"testing"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
)

// The placement table in docs/architecture/database-ha.md names every
// database that has a layout, with the counts its layout and baseline give:
// for a colocated database the colocated and distributed tables its layout
// lists, apart from retired ones; for a distributed one every table its
// baseline creates.
func TestDatabaseHADocTableCountsMatchTheLayouts(t *testing.T) {
	doc := readRepoFile(t, "docs/architecture/database-ha.md")
	rowPattern := regexp.MustCompile(`(?m)^\|\s*([a-z_]+)\s*\|\s*(colocated|distributed)\s*\|\s*([^|]+?)\s*\|\s*([^|]+?)\s*\|\s*$`)
	documented := map[string]string{}
	for _, m := range rowPattern.FindAllStringSubmatch(doc, -1) {
		documented[m[1]] = fmt.Sprintf("%s %s %s", m[2], m[3], m[4])
	}

	entries, err := fs.ReadDir(dbsql.Content, "layout")
	if err != nil {
		t.Fatal(err)
	}
	var databases []string
	for _, entry := range entries {
		if name, ok := strings.CutSuffix(entry.Name(), ".yaml"); ok {
			databases = append(databases, name)
		}
	}
	sort.Strings(databases)
	for _, database := range databases {
		layout, err := LoadDatabaseLayout(database)
		if err != nil {
			t.Fatal(err)
		}
		var want string
		if layout.Colocated() {
			retired := map[string]bool{}
			for _, table := range layout.RetiredTables {
				retired[table] = true
			}
			count := func(tables []string) (live, gone int) {
				for _, table := range tables {
					if retired[table] {
						gone++
					} else {
						live++
					}
				}
				return live, gone
			}
			colocated, colocatedRetired := count(layout.ColocatedTables)
			distributed, distributedRetired := count(layout.DistributedTables)
			want = fmt.Sprintf("colocated %s %s", withRetired(colocated, colocatedRetired), withRetired(distributed, distributedRetired))
		} else {
			baseline, err := dbsql.Content.ReadFile(path.Join("schema", database+".sql"))
			if err != nil {
				t.Fatal(err)
			}
			created, err := scanTableCreations(string(baseline))
			if err != nil {
				t.Fatal(err)
			}
			want = fmt.Sprintf("distributed 0 %d", len(created))
		}
		if got := documented[database]; got != want {
			t.Errorf("database-ha.md row for %s = %q, want %q", database, got, want)
		}
		delete(documented, database)
	}
	for database := range documented {
		t.Errorf("database-ha.md lists %s, which has no layout", database)
	}
}

func withRetired(live, retired int) string {
	if retired == 0 {
		return fmt.Sprint(live)
	}
	return fmt.Sprintf("%d, plus %d retired", live, retired)
}
