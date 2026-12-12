//go:build schema_verify

package datamigrations

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/datamigratetest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerch"
)

// Every migration the periscope-metering binary registers previews inside the
// read-only PostgreSQL transaction of `data-migrations run <id> --dry-run`,
// reports the seeded work, and leaves every Periscope row as it was: the
// PostgreSQL ledger database and the ClickHouse tables the migrations write.
func TestEveryPeriscopeDataMigrationDryRunIsReadOnly_RealPG(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	pg := datamigratetest.StartPostgres(t, "periscope")
	ch := dockerch.StartCurrent(t, root, "fw-periscope-dry-run").SQL
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	const (
		tenant = "5eed0005-7a11-4e5e-8001-5eed000000d1"
		stream = "5eed0005-7a11-4e5e-8001-5eed000000d2"
	)
	// periscope_viewer_serving_attribution_v0_3_15: an open viewer lifecycle
	// whose serving cluster was recorded before the attribution view existed.
	if _, err = ch.ExecContext(ctx, "DROP TABLE periscope.viewer_lifecycle_serving_attribution_mv"); err != nil {
		t.Fatal(err)
	}
	if _, err = ch.ExecContext(ctx, `INSERT INTO periscope.viewer_connection_events
  (event_id,timestamp,tenant_id,stream_id,internal_name,session_id,node_id,cluster_id,event_type)
  VALUES(generateUUIDv4(),?,?,?,'dry-run','dry-run-session','edge-dry-run','serving-eu','connect')`,
		time.Now().UTC().Add(-time.Hour).Truncate(time.Second), tenant, stream); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(datamigrate.ReplaceRegistryForTest())
	RegisterViewerServingAttribution("metering-eu", func() (database.ClickHouseConn, error) { return ch, nil })

	before := clickHouseRowCounts(ctx, t, ch)
	datamigratetest.AssertEveryDryRunReadOnly(ctx, t, pg, "periscope-metering", []string{"periscope"}, map[string]datamigratetest.Expectation{
		ViewerServingAttributionID: datamigratetest.ExpectScanned,
	})
	after := clickHouseRowCounts(ctx, t, ch)
	for table, count := range before {
		if after[table] != count {
			t.Errorf("dry runs changed ClickHouse %s: %d rows before, %d after", table, count, after[table])
		}
	}
}

// clickHouseRowCounts counts the rows of every Periscope ClickHouse table that
// stores data itself (the MergeTree family); views and tables backed by
// another engine, such as PostgreSQL dimensions, hold none of their own.
func clickHouseRowCounts(ctx context.Context, t *testing.T, ch database.ClickHouseConn) map[string]uint64 {
	t.Helper()
	tables, err := periscopeDataTables(ctx, ch)
	if err != nil {
		t.Fatal(err)
	}
	if len(tables) == 0 {
		t.Fatal("no Periscope ClickHouse tables")
	}
	counts := make(map[string]uint64, len(tables))
	for _, table := range tables {
		var count uint64
		if err := ch.QueryRowContext(ctx, fmt.Sprintf("SELECT count() FROM periscope.`%s`", table)).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		counts[table] = count
	}
	return counts
}

func periscopeDataTables(ctx context.Context, ch database.ClickHouseConn) ([]string, error) {
	rows, err := ch.QueryContext(ctx, `SELECT name FROM system.tables WHERE database='periscope' AND engine LIKE '%MergeTree' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		tables = append(tables, name)
	}
	return tables, rows.Err()
}
