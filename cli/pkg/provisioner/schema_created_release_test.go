package provisioner

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func builtSchemaItem(t *testing.T, database SchemaDatabase, engine SQLEngine) string {
	t.Helper()
	items, cleanup, err := BuildSchemaItemsForEngine([]SchemaDatabase{database}, engine)
	t.Cleanup(cleanup)
	if err != nil {
		t.Fatalf("build schema item: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("got %d items, want 1", len(items))
	}
	body, err := os.ReadFile(fmt.Sprint(items[0]["src"]))
	if err != nil {
		t.Fatalf("read schema item: %v", err)
	}
	return string(body)
}

// TestBuildSchemaItemsCarriesCreatedRelease pins that the file the schema role applies to a database without tables
// opens with the setting its marker insert reads, and that a reapplied baseline never carries one.
func TestBuildSchemaItemsCarriesCreatedRelease(t *testing.T) {
	const want = "SET frameworks.baseline_release = 'v0.3.18';\n"
	for _, engine := range []SQLEngine{SQLEnginePostgres, SQLEngineYugabyte} {
		created := builtSchemaItem(t, SchemaDatabase{Name: "commodore", CreatedRelease: "v0.3.18"}, engine)
		if !strings.HasPrefix(created, want) {
			t.Fatalf("%s: schema item for a new database does not start with %q", engine, want)
		}
		reapplied := builtSchemaItem(t, SchemaDatabase{Name: "commodore", CreatedRelease: "v0.3.18", ReapplyBaseline: true}, engine)
		if strings.Contains(reapplied, "frameworks.baseline_release =") {
			t.Fatalf("%s: a reapplied baseline records a creating release", engine)
		}
		plain := builtSchemaItem(t, SchemaDatabase{Name: "commodore"}, engine)
		if strings.Contains(plain, "frameworks.baseline_release =") {
			t.Fatalf("%s: a database without a release records one", engine)
		}
	}
	if _, _, err := BuildSchemaItemsForEngine([]SchemaDatabase{{Name: "commodore", CreatedRelease: "v0.3.18'; DROP TABLE x; --"}}, SQLEnginePostgres); err == nil {
		t.Fatal("a release that is not a version must be refused")
	}
}
