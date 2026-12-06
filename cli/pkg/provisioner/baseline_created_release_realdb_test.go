//go:build schema_verify

package provisioner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const createdReleaseForTest = "v0.3.18"

// markedBaselineSources are the service baselines that write the _schema_baseline marker.
func markedBaselineSources(t *testing.T) []string {
	t.Helper()
	var sources []string
	for _, file := range pgBaselineFiles(t) {
		source := strings.TrimSuffix(filepath.Base(file), ".sql")
		if strings.Contains(embeddedBaselineForTest(t, source), "_schema_baseline") {
			sources = append(sources, source)
		}
	}
	if len(sources) == 0 {
		t.Fatal("no service baseline writes the _schema_baseline marker")
	}
	return sources
}

// schemaItemSQL is the file BuildSchemaItemsForEngine hands the schema role for one database.
func schemaItemSQL(t *testing.T, database SchemaDatabase, engine SQLEngine) string {
	t.Helper()
	items, cleanup, err := BuildSchemaItemsForEngine([]SchemaDatabase{database}, engine)
	t.Cleanup(cleanup)
	if err != nil {
		t.Fatalf("build schema item for %s: %v", database.Name, err)
	}
	if len(items) != 1 {
		t.Fatalf("build schema item for %s: got %d items, want 1", database.Name, len(items))
	}
	body, err := os.ReadFile(fmt.Sprint(items[0]["src"]))
	if err != nil {
		t.Fatalf("read schema item for %s: %v", database.Name, err)
	}
	return string(body)
}

func baselineValues(t *testing.T, probe dockerSQLProbe, database string) (floor, created string) {
	t.Helper()
	ctx := context.Background()
	floor, err := probe.scalarText(ctx, database, baselineMarkerQuery)
	if err != nil {
		t.Fatalf("read %s floor: %v", database, err)
	}
	created, err = probe.scalarText(ctx, database, baselineCreatedReleaseQuery)
	if err != nil {
		t.Fatalf("read %s created release: %v", database, err)
	}
	return floor, created
}

// TestBaselineRecordsCreatedRelease_RealPG applies each service baseline the way the schema role receives it and
// checks the marker row: a database created from it records the release, a reapplied baseline and a baseline applied
// without the setting record none, and a marker table from before the column reads as no release.
func TestBaselineRecordsCreatedRelease_RealPG(t *testing.T) {
	requireDocker(t)
	name := uniqueContainerName("fw-sv-pg-created-release")
	pgStart(t, name)
	probe := dockerSQLProbe{t: t, container: name}

	for _, source := range markedBaselineSources(t) {
		t.Run(source, func(t *testing.T) {
			probe := probe
			probe.t = t

			created := source + "_created"
			probe.createDatabase(created)
			database := serviceDatabaseForTest(created, source)
			database.CreatedRelease = createdReleaseForTest
			probe.apply(created, schemaItemSQL(t, database, SQLEnginePostgres))
			if floor, release := baselineValues(t, probe, created); floor != schemaMigrationBaselineFloor || release != createdReleaseForTest {
				t.Fatalf("created database: floor=%q created_release=%q, want floor=%q created_release=%q", floor, release, schemaMigrationBaselineFloor, createdReleaseForTest)
			}

			reapplied := source + "_reapplied"
			probe.createDatabase(reapplied)
			database = serviceDatabaseForTest(reapplied, source)
			database.CreatedRelease = createdReleaseForTest
			database.ReapplyBaseline = true
			probe.apply(reapplied, schemaItemSQL(t, database, SQLEnginePostgres))
			if _, release := baselineValues(t, probe, reapplied); release != "" {
				t.Fatalf("reapplied baseline recorded created_release=%q, want none", release)
			}

			plain := source + "_plain"
			probe.createDatabase(plain)
			probe.apply(plain, embeddedBaselineForTest(t, source))
			if _, release := baselineValues(t, probe, plain); release != "" {
				t.Fatalf("baseline applied without the setting recorded created_release=%q, want none", release)
			}

			older := source + "_older"
			probe.createDatabase(older)
			probe.apply(older, "CREATE TABLE public._schema_baseline (floor TEXT NOT NULL, applied_at TIMESTAMPTZ NOT NULL DEFAULT now()); INSERT INTO public._schema_baseline (floor) VALUES ('v0.3.0')")
			if floor, release := baselineValues(t, probe, older); floor != "v0.3.0" || release != "" {
				t.Fatalf("marker table without the column: floor=%q created_release=%q, want floor=v0.3.0 and no release", floor, release)
			}
			database = serviceDatabaseForTest(older, source)
			database.CreatedRelease = createdReleaseForTest
			database.ReapplyBaseline = true
			probe.apply(older, schemaItemSQL(t, database, SQLEnginePostgres))
			if floor, release := baselineValues(t, probe, older); floor != "v0.3.0" || release != "" {
				t.Fatalf("baseline reapplied over an older marker: floor=%q created_release=%q, want the marker unchanged", floor, release)
			}
		})
	}
}

// TestBaselineRecordsCreatedRelease_RealYugabyte is the YugabyteDB counterpart: each baseline, rendered with its
// declared layout for a schema without tables, records the release that created the database.
func TestBaselineRecordsCreatedRelease_RealYugabyte(t *testing.T) {
	requireDocker(t)
	name := ybStart(t, fmt.Sprintf("fw-sv-yb-created-release-%d", time.Now().UnixNano()))
	probe := dockerSQLProbe{t: t, container: name, yb: true}
	services, _ := yugabyteServiceDatabases(t)
	marked := map[string]bool{}
	for _, source := range markedBaselineSources(t) {
		marked[source] = true
	}

	for _, source := range services {
		if !marked[source] {
			continue
		}
		t.Run(source, func(t *testing.T) {
			probe := probe
			probe.t = t
			databaseName := source + "_created"
			ybCreateDatabase(t, name, databaseName, ybDatabaseLayout(t, source))
			t.Cleanup(func() { ybDropDatabase(t, name, databaseName) })
			database := serviceDatabaseForTest(databaseName, source)
			database.CreatedRelease = createdReleaseForTest
			probe.apply(databaseName, schemaItemSQL(t, database, SQLEngineYugabyte))
			if floor, release := baselineValues(t, probe, databaseName); floor != schemaMigrationBaselineFloor || release != createdReleaseForTest {
				t.Fatalf("created database: floor=%q created_release=%q, want floor=%q created_release=%q", floor, release, schemaMigrationBaselineFloor, createdReleaseForTest)
			}
		})
	}
}
